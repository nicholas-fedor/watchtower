package implicitrestart

import (
	"maps"
	"slices"

	"github.com/rs/zerolog"

	"github.com/nicholas-fedor/watchtower/internal/container"
	updateParams "github.com/nicholas-fedor/watchtower/internal/update/params"
	"github.com/nicholas-fedor/watchtower/internal/update/sorter"
)

// Held is a container kept in place for a dependent that is not recreated.
type Held struct {
	// Container is the held container.
	Container *container.Container
	// Dependent is the dependent that is not recreated.
	Dependent *container.Container
}

// markImplicitRestarts marks each container that depends on a restarting
// container, directly or through other marked containers, as linked to a
// restarting container.
//
// Dependencies are the links of the scan's dependency graph, so a link names
// the same container here as when the containers are sorted. A container that
// is already restarting is not marked again.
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

	queue := make([]*container.Container, 0, len(allContainers))

	for _, c := range allContainers {
		if _, skip := excluded[c.ID()]; !skip && c.ToRestart() {
			queue = append(queue, c)
		}
	}

	for len(queue) > 0 {
		restarting := queue[0]
		queue = queue[1:]

		for _, dependent := range graph.Dependents(restarting) {
			if !eligible[dependent.ID()] || dependent.ToRestart() {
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

// Rebind marks the containers that join the network namespace of a container
// in plan as rebinding and returns plan with them placed in it. A container of
// plan that joins another's namespace moves behind that container too.
//
// A container is rebound whether it is running or stopped, including one that
// is monitor-only or not monitored. So is a container that joins a rebound
// container. Runs of Docker Engine jobs, excluded containers, and containers
// already in plan are never rebound. The only Watchtower container rebound is
// the one the session's self-update replaces, when the session connects to the
// Docker daemon through a local socket. A container that joins a
// Watchtower container is never rebound, since the self-update replaces that
// container after this process hands over. [sorter.DependencyGraph.PlaceRebound]
// describes where the containers go.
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
	joiners, rebound := markRebound(log, plan, candidates, params, excluded)

	return graph.PlaceRebound(plan, rebound, joiners)
}

// ExcludeHeld separates the held containers from the restart plan and returns
// both.
//
// A container is held while a running container outside the plan joins its
// network namespace. A paused or restarting joiner counts as running. A
// container that leaves the plan counts as outside it and also holds the
// containers it depends on, since it would keep using their removed
// instances.
//
// Parameters:
//   - graph: The scan's dependency graph.
//   - plan: Containers to restart, in restart order.
//   - candidates: Containers that may join one in the plan, including the
//     plan's own.
//
// Returns:
//   - []*container.Container: The plan without the held containers, in
//     restart order.
//   - []Held: Each held container that was not rebinding, with the dependent
//     that holds it.
func ExcludeHeld(
	graph *sorter.DependencyGraph,
	plan, candidates []*container.Container,
) ([]*container.Container, []Held) {
	inPlan := make(map[container.ContainerID]bool, len(plan))
	for _, c := range plan {
		inPlan[c.ID()] = true
	}

	// The queue holds the running joiners outside the plan, then each
	// container that leaves the plan.
	var queue []*container.Container

	for _, c := range candidates {
		if !inPlan[c.ID()] && c.NetworkContainer() != "" && (c.IsRunning() || c.IsRestarting()) {
			queue = append(queue, c)
		}
	}

	outside := len(queue)

	var held []Held

	for i := 0; i < len(queue); i++ {
		out := queue[i]
		left := i >= outside
		holds := !left || out.IsRunning() || out.IsRestarting()

		for _, c := range plan {
			if !inPlan[c.ID()] {
				continue
			}

			switch {
			case holds && out.JoinsNetworkOf(c),
				left && graph.DependsOn(out, c):
				if !c.IsRebinding() {
					held = append(held, Held{Container: c, Dependent: out})
				}
			case left && c.IsRebinding() && c.JoinsNetworkOf(out):
				// A rebinding container leaves with the container it joins,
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

// Hold returns the containers that must stay in place this session, each with
// a dependent that is not recreated.
//
// The caller works out its restarts again without the held containers.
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
//   - candidates: Containers that may join one that restarts, including
//     those that restart.
//
// Returns:
//   - []Held: The containers to keep in place, each with a dependent that is
//     not recreated.
func Hold(
	log *zerolog.Logger,
	graph *sorter.DependencyGraph,
	allContainers, containers []*container.Container,
	params updateParams.Params,
	excluded, notRecreated map[container.ContainerID]struct{},
	candidates []*container.Container,
) []Held {
	heldIDs := make(map[container.ContainerID]struct{})

	var held []Held

	// Each pass plans the restarts and rebinds without the containers held so
	// far, then holds any that a joiner outside the plan keeps in place. The
	// loop ends when a pass holds nothing new.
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

		plan := Reconcile(log, graph, allContainers, containers, params, noRestart)
		plan = Rebind(log, graph, plan, candidates, params, stay)
		kept, found := ExcludeHeld(graph, plan, candidates)
		held = append(held, found...)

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

		for _, c := range candidates {
			c.SetRebinding(false)
		}

		if !added {
			return held
		}
	}
}

// markRebound marks the candidates that join the network namespace of a
// container in plan, directly or through other marked candidates, as
// rebinding.
//
// Every container of plan and every marked candidate that joins one of these
// containers names it by name in its network mode afterwards.
//
// Each marked candidate's network mode is set to name the container it joins,
// so that its replacement joins that container's replacement.
//
// Parameters:
//   - log: Process logger.
//   - plan: Containers to restart.
//   - candidates: Containers that may be rebound, in the order to consider them.
//   - params: Update parameters.
//   - excluded: Container IDs that must not be rebound.
//
// Returns:
//   - map[container.ContainerID][]*container.Container: For each container,
//     the marked candidates that join its namespace, in candidate order.
//   - []*container.Container: The marked candidates.
func markRebound(
	log *zerolog.Logger,
	plan, candidates []*container.Container,
	params updateParams.Params,
	excluded map[container.ContainerID]struct{},
) (map[container.ContainerID][]*container.Container, []*container.Container) {
	// The plan's containers are never marked.
	seen := make(map[container.ContainerID]bool, len(plan))
	for _, c := range plan {
		seen[c.ID()] = true
	}

	joiners := make(map[container.ContainerID][]*container.Container)

	// Docker stores a network mode that names another container by that
	// container's ID. A container that joins a recreated container's
	// namespace keeps the removed ID and loses its network unless it is
	// recreated after it, naming the container by name. The scan replaces the
	// ID with the name, unless it could not inspect the container.
	// The queue holds the plan, followed by each marked candidate in turn.
	providers := slices.Clone(plan)

	// This process has no network once the container its own container joins
	// goes away. It finishes the session only when it connects to the daemon
	// through a local socket.
	rebindsOwn := params.Docker.LocalSocket()

	for i := 0; i < len(providers); i++ {
		provider := providers[i]

		// The self-update replaces Watchtower's container after this process
		// hands over, too late to recreate a container against it.
		if provider.IsWatchtower() {
			continue
		}

		// A container of plan that joins the provider is recreated after it
		// too, so its network mode must name the provider rather than the
		// ID the replacement makes stale.
		for _, c := range plan {
			if c.JoinsNetworkOf(provider) {
				c.SetNetworkContainer(provider.Name())
			}
		}

		// The session never recreates another Watchtower instance. It
		// rebinds its own container only through the self-update, which
		// replaces that container after the others.
		for _, c := range candidates {
			_, skip := excluded[c.ID()]
			if skip || seen[c.ID()] || (c.IsWatchtower() && (!rebindsOwn || !params.SelfUpdates(c))) || c.IsJobRun() ||
				!c.JoinsNetworkOf(provider) {
				continue
			}

			seen[c.ID()] = true
			c.SetRebinding(true)

			c.SetNetworkContainer(provider.Name())

			log.Debug().
				Str("container", c.Name()).
				Str("network_container", provider.Name()).
				Msg("Marked container for rebinding to a recreated network container")

			joiners[provider.ID()] = append(joiners[provider.ID()], c)
			providers = append(providers, c)
		}
	}

	return joiners, providers[len(plan):]
}
