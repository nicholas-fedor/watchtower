package implicitrestart

import (
	"maps"
	"slices"

	"github.com/rs/zerolog"

	"github.com/nicholas-fedor/watchtower/internal/container"
	updateParams "github.com/nicholas-fedor/watchtower/internal/update/params"
	"github.com/nicholas-fedor/watchtower/internal/update/sorter"
)

// Held is a container kept in place, either for a dependent that is not
// recreated or because its replacement couldn't start.
type Held struct {
	// Container is the held container.
	Container *container.Container
	// Dependent is the dependent that is not recreated. Nil when the
	// container's replacement couldn't start.
	Dependent *container.Container
	// Replica is the replica of the container's Compose service that the
	// dependent keeps in place. Nil when the dependent needs the container
	// itself.
	Replica *container.Container
	// Missing is the name or ID of the container that the replacement needs to
	// start and that doesn't run. Empty when a dependent keeps the container in place.
	Missing string
}

// MayRebind reports whether the container may follow a container it needs to its
// replacement, although it has to wait for another one.
//
// A rebind leaves a stopped container stopped. Any other container has to start
// again afterward, which fails without the missing one if its current
// configuration needs that one too.
//
// Returns:
//   - bool: True for a waiting container that a rebind leaves stopped, and for
//     one whose replacement alone needs the missing container. False for the
//     latter if it joins an IPC or PID namespace.
func (h Held) MayRebind() bool {
	if h.Missing == "" {
		return false
	}

	if !h.Container.IsRunning() && !h.Container.IsLeftStopped() {
		return true
	}

	// Docker stores an IPC or PID namespace by container ID, while the missing
	// container can have a name here.
	return len(h.Container.IPCAndPIDContainers()) == 0 &&
		!slices.Contains(h.Container.MissingToStart(nil), h.Missing)
}

// markImplicitRestarts marks each container that depends on a restarting
// container, directly or through other marked containers, as linked to a
// restarting container.
//
// Dependencies are the links of the scan's dependency graph, so a link names
// the same container here as when the containers are sorted. A container that
// is already restarting is not marked again. A container that an earlier session
// left stopped is not marked either, since [Rebind] starts it. The marking goes on
// to its dependents when it can start in this session.
//
// Parameters:
//   - log: Process logger.
//   - graph: The scan's dependency graph.
//   - allContainers: Every listed container. Those restarting start the marking.
//   - containers: Containers that may be marked.
//   - excluded: Containers that are neither marked nor treated as restarting.
//
// This function mutates the LinkedToRestarting state of containers in place.
func markImplicitRestarts(
	log *zerolog.Logger,
	graph *sorter.DependencyGraph,
	allContainers, containers []*container.Container,
	excluded map[container.ContainerID]struct{},
) {
	eligible := make(map[container.ContainerID]bool, len(containers))

	for _, c := range containers {
		if _, skip := excluded[c.ID()]; !skip {
			eligible[c.ID()] = true
		}
	}

	// The queue starts with the restarting containers, and each container that
	// restarts because of them joins it.
	queue := make([]*container.Container, 0, len(allContainers))

	for _, c := range allContainers {
		if _, skip := excluded[c.ID()]; !skip && c.ToRestart() {
			queue = append(queue, c)
		}
	}

	for i := 0; i < len(queue); i++ {
		restarting := queue[i]

		for _, dependent := range graph.Dependents(restarting) {
			if !eligible[dependent.ID()] || dependent.ToRestart() {
				continue
			}

			// Such a container has no mark that shows it joined the queue.
			if dependent.IsLeftStopped() {
				if !slices.Contains(queue, dependent) && canRecover(dependent, allContainers, queue) {
					queue = append(queue, dependent)
				}

				continue
			}

			dependent.SetLinkedToRestarting(true)
			queue = append(queue, dependent)

			log.Debug().
				Str("container", dependent.Name()).
				Str("restarting", restarting.Name()).
				Msg("Marked container as linked to restarting")
		}
	}
}

// Reconcile returns every container that should restart and marks those that
// restart because a container they depend on restarts.
//
// Each call clears the marks of the previous one, which lets a caller run it
// again after the set of restarting containers changes. Excluded containers
// are neither marked nor treated as restarting. The result leaves out
// monitor-only containers and the Watchtower containers the session may not
// recreate.
//
// Parameters:
//   - log: Process logger.
//   - graph: The scan's dependency graph.
//   - allContainers: Full list of containers being managed.
//   - containers: Containers eligible for this session.
//   - params: Update parameters.
//   - excluded: Container IDs that must not propagate or receive implicit restarts.
//
// Returns:
//   - []*container.Container: Containers that should restart.
func Reconcile(
	log *zerolog.Logger,
	graph *sorter.DependencyGraph,
	allContainers, containers []*container.Container,
	params updateParams.Params,
	excluded map[container.ContainerID]struct{},
) []*container.Container {
	for _, c := range containers {
		c.SetLinkedToRestarting(false)
	}

	markImplicitRestarts(log, graph, allContainers, containers, excluded)

	restart := make([]*container.Container, 0, len(containers))
	for _, c := range containers {
		if _, skip := excluded[c.ID()]; skip {
			continue
		}

		if c.ToRestart() && !c.IsMonitorOnly(params.Policy) && params.AllowsRecreate(c) {
			restart = append(restart, c)
		}
	}

	return restart
}

// Rebind marks the containers that can't start without a container of the
// plan as rebinding and returns the plan with them placed in it. Such a
// container joins the other's network namespace or has a legacy link to it. A
// container of the plan that joins another's namespace moves behind that
// container too.
//
// Rebind also marks a container that an earlier session left stopped once every
// container that it needs runs, even when none of them is in plan. It leaves the
// container alone until then, even when plan has one of them.
//
// A container is rebound whether it is running or stopped, including one that
// is monitor-only or not monitored. So is a container that needs a rebound
// container. One-off containers, excluded containers, and containers already in
// plan are never rebound. The only Watchtower container rebound is the one the
// session's self-update replaces, when the session connects to the Docker
// daemon through a local socket. A container that needs a Watchtower container
// is never rebound, since the self-update replaces that container after this
// process hands over. [sorter.DependencyGraph.PlaceRebound] describes where the
// containers go.
//
// Parameters:
//   - log: Process logger.
//   - graph: The scan's dependency graph.
//   - plan: Containers to restart, in restart order.
//   - candidates: Containers that may be rebound, in the order to consider them.
//   - params: Update parameters.
//   - excluded: Container IDs that must not be rebound.
//
// Returns:
//   - []*container.Container: plan with the rebound containers placed in it,
//     in restart order.
func Rebind(
	log *zerolog.Logger,
	graph *sorter.DependencyGraph,
	plan, candidates []*container.Container,
	params updateParams.Params,
	excluded map[container.ContainerID]struct{},
) []*container.Container {
	rebound := markRebound(log, plan, candidates, params, excluded)

	return graph.PlaceRebound(plan, rebound)
}

// ExcludeHeld separates the held containers from the restart plan and returns
// both.
//
// A container is held while a running container outside the plan joins its
// network namespace or has a legacy link to it. A paused or restarting
// dependent counts as running. A container that leaves the plan counts as
// outside it and also holds the containers it depends on, since it would keep
// using their removed instances. It doesn't hold a container left stopped unless
// it mounts that container's volumes.
//
// A container is also held once a replica that Compose would recreate with it
// leaves the plan.
//
// Parameters:
//   - graph: The scan's dependency graph.
//   - plan: Containers to restart, in restart order.
//   - candidates: Containers that may join one in the plan, including the
//     plan's own.
//   - started: Containers that count as running whatever their inspect data
//     says. While one of them has no host config, the containers it needs aren't
//     known and the plan keeps the rebinding containers alone.
//   - replicas: The other replicas that Compose recreates with a container, by
//     its ID.
//
// Returns:
//   - []*container.Container: The plan without the held containers, in
//     restart order.
//   - []Held: Each held container that was not rebinding, with the dependent
//     that holds it.
func ExcludeHeld(
	graph *sorter.DependencyGraph,
	plan, candidates, started []*container.Container,
	replicas map[container.ContainerID][]*container.Container,
) ([]*container.Container, []Held) {
	inPlan := make(map[container.ContainerID]bool, len(plan))
	for _, c := range plan {
		inPlan[c.ID()] = true
	}

	// The queue starts with the running containers outside the plan, and
	// each container that leaves the plan joins it.
	var queue []*container.Container

	for _, c := range candidates {
		if !inPlan[c.ID()] && c.NeedsOthersRunning() && (c.IsRunning() || c.IsRestarting()) {
			queue = append(queue, c)
		}
	}

	queue = append(queue, slices.DeleteFunc(slices.Clone(started), func(c *container.Container) bool {
		return inPlan[c.ID()]
	})...)

	outside := len(queue)

	var held []Held

	// heldFor maps the ID of a held container to the dependent it waits for.
	heldFor := make(map[container.ContainerID]*container.Container)

	for i := 0; i < len(queue); i++ {
		out := queue[i]
		left := i >= outside
		holds := !left || out.IsRunning() || out.IsRestarting()

		info := out.ContainerInfo()
		unknown := !left && (info == nil || info.HostConfig == nil)

		for _, c := range plan {
			if !inPlan[c.ID()] {
				continue
			}

			switch {
			case holds && out.NeedsRunning(c),
				unknown && !c.IsRebinding(),
				left && keepsUsing(graph, out, c):
				if !c.IsRebinding() {
					held = append(held, Held{Container: c, Dependent: out, Replica: nil, Missing: ""})
					heldFor[c.ID()] = out
				}
			case left && slices.Contains(replicas[c.ID()], out):
				dependent := heldFor[out.ID()]
				held = append(held, Held{Container: c, Dependent: dependent, Replica: out, Missing: ""})
				heldFor[c.ID()] = dependent
			case left && c.IsRebinding() && c.NeedsRunning(out):
				// A rebinding container leaves with the container it needs,
				// since it rebinds only to that container.
			default:
				continue
			}

			c.SetRebinding(false)
			inPlan[c.ID()] = false
			queue = append(queue, c)
		}
	}

	kept := slices.DeleteFunc(slices.Clone(plan), func(c *container.Container) bool {
		return !inPlan[c.ID()]
	})

	return kept, held
}

// keepsUsing reports whether a container that Watchtower leaves in place would
// keep using the removed instance of one that it recreates.
//
// Parameters:
//   - graph: The scan's dependency graph.
//   - out: The container that Watchtower leaves in place.
//   - c: The container that Watchtower recreates.
//
// Returns:
//   - bool: True when out depends on c. For a container left stopped, the host
//     config of out must also name it, such as in volumes-from.
func keepsUsing(graph *sorter.DependencyGraph, out, c *container.Container) bool {
	return graph.DependsOn(out, c) &&
		(!c.IsLeftStopped() || len(out.CreateConfigTargets([]*container.Container{c})) > 0)
}

// KeepRunning returns the containers that must not restart, because a running
// container that needs one of them can't be rebound afterward.
//
// A container that one of these needs must not restart either.
//
// Parameters:
//   - candidates: Running and stopped containers that may need each other.
//   - params: Update parameters.
//   - excluded: Container IDs that must not be rebound.
//
// Returns:
//   - map[container.ContainerID]struct{}: The IDs of the containers.
func KeepRunning(
	candidates []*container.Container,
	params updateParams.Params,
	excluded map[container.ContainerID]struct{},
) map[container.ContainerID]struct{} {
	// The queue starts with the running containers that can't be rebound, and
	// each container that they need joins it.
	var queue []*container.Container

	for _, c := range candidates {
		if (c.IsRunning() || c.IsRestarting()) && !canRebind(c, params, excluded) {
			queue = append(queue, c)
		}
	}

	keep := make(map[container.ContainerID]struct{})

	for i := 0; i < len(queue); i++ {
		for _, c := range candidates {
			if _, kept := keep[c.ID()]; !kept && queue[i].NeedsRunning(c) {
				keep[c.ID()] = struct{}{}
				queue = append(queue, c)
			}
		}
	}

	return keep
}

// KeepNamespaces returns the containers that must not be rebound to a container
// that started again, because a running one uses their IPC or PID namespace.
//
// Watchtower doesn't rebind the user of such a namespace, so the user would lose
// it. The result leaves out a container that needs a recreated one, directly or
// through others, because Docker couldn't start it again without the rebind.
//
// Parameters:
//   - recreated: Containers that Watchtower or Compose recreates.
//   - candidates: Containers that may be rebound or use a namespace.
//
// Returns:
//   - map[container.ContainerID]struct{}: The IDs of the containers.
func KeepNamespaces(recreated, candidates []*container.Container) map[container.ContainerID]struct{} {
	needRebind := make(map[container.ContainerID]struct{})

	queue := slices.Clone(recreated)
	for i := 0; i < len(queue); i++ {
		for _, c := range candidates {
			if _, seen := needRebind[c.ID()]; !seen && c.NeedsRunning(queue[i]) {
				needRebind[c.ID()] = struct{}{}
				queue = append(queue, c)
			}
		}
	}

	keep := make(map[container.ContainerID]struct{})

	for _, user := range candidates {
		if !user.IsRunning() {
			continue
		}

		for _, c := range candidates {
			if _, needed := needRebind[c.ID()]; !needed && user.JoinsIPCOrPIDOf(c) {
				keep[c.ID()] = struct{}{}
			}
		}
	}

	return keep
}

// Hold returns the containers that must stay in place this session, each with
// a dependent that is not recreated or a container that it needs and that
// doesn't run.
//
// The caller works out its restarts again without the held containers.
// [Held.MayRebind] tells which of them it may still rebind.
//
// Parameters:
//   - log: Process logger.
//   - graph: The scan's dependency graph.
//   - allContainers: Every listed container.
//   - containers: Containers eligible for this session.
//   - params: Update parameters.
//   - excluded: Container IDs that must not restart, such as cycle members.
//   - notRecreated: Container IDs that are neither recreated nor rebound,
//     such as the session's no-restart builds.
//   - candidates: Containers that may need one that restarts, including
//     those that restart.
//   - running: Every container that runs, whatever its state in candidates.
//   - applied: Candidates that Compose already replaced or started again in this
//     session. They are never held, although the containers that need them
//     are rebound.
//   - replicas: The other replicas that Compose recreates with a container, by
//     its ID. It has an entry for every container that Compose recreates.
//
// Returns:
//   - []Held: The containers to keep in place. It leaves out a replica that
//     wouldn't restart on its own. It includes a container without an update
//     that couldn't start after a rebind.
func Hold(
	log *zerolog.Logger,
	graph *sorter.DependencyGraph,
	allContainers, containers []*container.Container,
	params updateParams.Params,
	excluded, notRecreated map[container.ContainerID]struct{},
	candidates, running, applied []*container.Container,
	replicas map[container.ContainerID][]*container.Container,
) []Held {
	heldIDs := make(map[container.ContainerID]struct{})

	// waitingIDs lists the stopped containers whose update has to wait.
	waitingIDs := make(map[container.ContainerID]struct{})

	isApplied := func(c *container.Container) bool { return slices.Contains(applied, c) }
	holdable := slices.DeleteFunc(slices.Clone(candidates), isApplied)

	clearRebinding := func() {
		for _, c := range candidates {
			c.SetRebinding(false)
		}
	}

	var held []Held

	// Each pass plans the restarts and rebinds without the containers held so
	// far. It then adds the containers that couldn't start again or, when there
	// are none, those that a dependent outside the plan keeps in place. The loop
	// ends when a pass adds none.
	for {
		// Held containers and those not recreated are neither restarted nor
		// rebound. Cycle members are rebound but do not restart.
		stay := maps.Clone(notRecreated)
		if stay == nil {
			stay = make(map[container.ContainerID]struct{})
		}

		maps.Copy(stay, heldIDs)

		noRestart := maps.Clone(stay)
		maps.Copy(noRestart, excluded)
		maps.Copy(noRestart, waitingIDs)

		plan := Reconcile(log, graph, allContainers, containers, params, noRestart)

		// Compose recreates every replica of a service it applies, including
		// ones that the plan lacks, such as an unmonitored replica.
		var unplanned []*container.Container

		byCompose := make(map[container.ContainerID]bool)

		for _, c := range plan {
			others, recreated := replicas[c.ID()]
			if recreated {
				byCompose[c.ID()] = true
			}

			for _, replica := range others {
				byCompose[replica.ID()] = true

				if !slices.Contains(plan, replica) && !slices.Contains(unplanned, replica) {
					unplanned = append(unplanned, replica)
				}
			}
		}

		for _, c := range applied {
			if !slices.Contains(plan, c) && !slices.Contains(unplanned, c) {
				unplanned = append(unplanned, c)
			}
		}

		// The applied containers join the plan to find what needs a rebind. They
		// leave it again because Compose already recreated them.
		plan = Rebind(log, graph, slices.Concat(plan, unplanned), candidates, params, stay)
		plan = slices.DeleteFunc(plan, isApplied)

		waiting := waitingToStart(plan, running, params, byCompose)
		for _, hold := range waiting {
			if hold.MayRebind() {
				waitingIDs[hold.Container.ID()] = struct{}{}
			} else {
				heldIDs[hold.Container.ID()] = struct{}{}
			}
		}

		held = append(held, waiting...)

		if len(waiting) > 0 {
			clearRebinding()

			continue
		}

		kept, found := ExcludeHeld(graph, plan, holdable, nil, replicas)

		for _, h := range found {
			if !slices.Contains(unplanned, h.Container) {
				held = append(held, h)
			}
		}

		// Every container that left the plan is held. Only those that were not
		// rebinding are reported.
		inKept := make(map[container.ContainerID]bool, len(kept))
		for _, c := range kept {
			inKept[c.ID()] = true
		}

		added := false

		for _, c := range plan {
			if !inKept[c.ID()] {
				heldIDs[c.ID()] = struct{}{}
				added = true
			}
		}

		clearRebinding()

		if !added {
			return held
		}
	}
}

// waitingToStart returns the containers of a plan that the session would start
// again but that couldn't start, because a container that they need doesn't run.
//
// Stopping such a container would take it down, since Docker couldn't start the
// old one again either. The result leaves out the containers that Compose
// recreates, because the Compose apply checks what their replacements need. It
// also leaves out a container that needs a waiting one.
//
// Parameters:
//   - plan: Containers to restart.
//   - running: Every container that runs, whatever its inspect data says.
//   - params: Update parameters.
//   - byCompose: The IDs of the containers that Compose recreates.
//
// Returns:
//   - []Held: The containers, each with the first container that it lacks.
func waitingToStart(
	plan, running []*container.Container,
	params updateParams.Params,
	byCompose map[container.ContainerID]bool,
) []Held {
	starting := slices.DeleteFunc(slices.Clone(plan), func(c *container.Container) bool {
		return !byCompose[c.ID()] && !params.StartsReplacement(c)
	})

	available := slices.Concat(starting, running)

	var waiting []Held

	for _, c := range starting {
		if byCompose[c.ID()] {
			continue
		}

		if missing := c.MissingToStart(available); len(missing) > 0 {
			waiting = append(waiting, Held{Container: c, Dependent: nil, Replica: nil, Missing: missing[0]})
		}
	}

	return waiting
}

// markRebound marks the candidates that can't start without a container in
// plan, directly or through other marked candidates, as rebinding. It also marks
// the candidates that an earlier session left stopped when every container that
// they need runs. A container in plan or an earlier marked candidate counts as
// running, unless its replacement doesn't start.
//
// Every container of plan and every marked candidate that joins one of these
// containers names it by name in its network mode afterwards.
//
// Each marked candidate that joins a container's namespace has its network
// mode set to name that container, so that its replacement joins that
// container's replacement. Docker stores a legacy link by name already.
//
// Parameters:
//   - log: Process logger.
//   - plan: Containers to restart.
//   - candidates: Containers that may be rebound, in the order to consider them.
//   - params: Update parameters.
//   - excluded: Container IDs that must not be rebound.
//
// Returns:
//   - []*container.Container: The marked candidates.
func markRebound(
	log *zerolog.Logger,
	plan, candidates []*container.Container,
	params updateParams.Params,
	excluded map[container.ContainerID]struct{},
) []*container.Container {
	// The plan's containers are never marked.
	seen := make(map[container.ContainerID]bool, len(plan))
	for _, c := range plan {
		seen[c.ID()] = true
	}

	// Docker stores a network mode that names another container by that
	// container's ID. A container that joins a recreated container's
	// namespace keeps the removed ID and loses its network unless it is
	// recreated after it, naming the container by name. The scan replaces the
	// ID with the name, unless it could not inspect the container.
	// The queue holds the plan, followed by each marked candidate in turn.
	providers := slices.Clone(plan)

	for _, c := range candidates {
		if !seen[c.ID()] && c.IsLeftStopped() && canRecover(c, candidates, nil) && canRebind(c, params, excluded) {
			seen[c.ID()] = true
			c.SetRebinding(true)

			providers = append(providers, c)

			log.Debug().
				Str("container", c.Name()).
				Msg("Marked container left stopped for rebinding, since the containers it needs run")
		}
	}

	for i := 0; i < len(providers); i++ {
		provider := providers[i]

		// The self-update replaces Watchtower's container after this process
		// hands over, too late to recreate a container against it.
		if provider.IsWatchtower() {
			continue
		}

		// The session never recreates another Watchtower instance. It
		// rebinds its own container only through the self-update, which
		// replaces that container after the others.
		for _, c := range candidates {
			if seen[c.ID()] || !c.NeedsRunning(provider) || !canRebind(c, params, excluded) {
				continue
			}

			// The loop returns to the container when another one that it needs
			// joins the queue.
			if c.IsLeftStopped() && !canRecover(c, candidates, providers) {
				continue
			}

			seen[c.ID()] = true
			c.SetRebinding(true)

			log.Debug().
				Str("container", c.Name()).
				Str("needs", provider.Name()).
				Msg("Marked container for rebinding to a recreated container")

			providers = append(providers, c)
		}

		// Watchtower recreates a container of the plan or a marked candidate
		// that joins the provider after the provider. Its network mode then
		// refers to the provider by name, because the replacement makes the
		// provider's ID stale. A candidate marked earlier through a legacy
		// link can join the provider too.
		for _, c := range providers {
			if c.JoinsNetworkOf(provider) {
				c.SetNetworkContainer(provider.Name())
			}
		}
	}

	return providers[len(plan):]
}

// canRecover reports whether a container left stopped can start in this session.
//
// Parameters:
//   - c: The container left stopped.
//   - others: Containers that may already run.
//   - restarting: Containers that the session recreates before c.
//
// Returns:
//   - bool: True when every container that c needs runs or starts before it.
//     False when c needs a Watchtower container.
func canRecover(c *container.Container, others, restarting []*container.Container) bool {
	running := slices.DeleteFunc(slices.Clone(others), func(other *container.Container) bool {
		return other.IsWatchtower() || !other.IsRunning() || other.IsRestarting()
	})

	// The self-update replaces Watchtower's container too late for c. Recreating
	// a stopped container because of another one doesn't start it.
	starting := slices.DeleteFunc(slices.Clone(restarting), func(other *container.Container) bool {
		return other.IsWatchtower() || (other.RestartsForAnother() && !other.IsRunning() && !other.IsLeftStopped())
	})

	return len(c.MissingToStart(slices.Concat(running, starting))) == 0
}

// canRebind reports whether the session can rebind a container to another
// container that it recreates.
//
// Parameters:
//   - c: The container to check.
//   - params: Update parameters.
//   - excluded: Container IDs that must not be rebound.
//
// Returns:
//   - bool: False when the container is excluded or a one-off container.
//     A Watchtower container can be rebound only when the session's self-update
//     replaces it and connects to Docker through a local socket.
func canRebind(
	c *container.Container,
	params updateParams.Params,
	excluded map[container.ContainerID]struct{},
) bool {
	if _, skip := excluded[c.ID()]; skip || c.IsOneOff() {
		return false
	}

	// This process has no network once the container its own container joins
	// goes away. It finishes the session only when it connects to the daemon
	// through a local socket.
	return !c.IsWatchtower() || (params.Docker.LocalSocket() && params.AllowsRecreate(c))
}
