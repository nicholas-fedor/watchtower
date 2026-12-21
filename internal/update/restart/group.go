package restart

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/rs/zerolog"

	cerrdefs "github.com/containerd/errdefs"

	"github.com/nicholas-fedor/watchtower/internal/container"
	updateParams "github.com/nicholas-fedor/watchtower/internal/update/params"
)

// Errors for replacing a container that others join.
var (
	// errRebindNotStopped indicates that Watchtower could not stop a container that needs another container to start.
	errRebindNotStopped = errors.New("could not stop a container that needs it")
	// errGroupKept indicates that Watchtower left a rebound container in place because a container it needs stays in
	// place.
	errGroupKept = errors.New("left in place with the container it needs")
)

// networkGroups splits containers in restart order into groups.
//
// Each group starts with a container and runs through the last rebound
// container that joins its network namespace or that of another member. A
// rebound container placed after a container it waits for keeps its group,
// which then also holds the containers in between. A rebound container whose
// network container is not in the list starts a group of its own. So does a
// rebound Watchtower container, which its self-update replaces after the
// others.
//
// Parameters:
//   - containers: Containers in restart order.
//
// Returns:
//   - [][]*container.Container: The groups, in restart order.
func networkGroups(containers []*container.Container) [][]*container.Container {
	// starts holds the index of each group's first container.
	starts := make([]int, 0, len(containers))

	for i, c := range containers {
		joined := -1
		if c.IsRebinding() && !c.IsWatchtower() {
			joined = slices.IndexFunc(containers[:i], c.JoinsNetworkOf)
		}

		if joined < 0 {
			starts = append(starts, i)

			continue
		}

		// The groups after the one holding the joined container merge into it.
		for starts[len(starts)-1] > joined {
			starts = starts[:len(starts)-1]
		}
	}

	groups := make([][]*container.Container, len(starts))

	for i, start := range starts {
		end := len(containers)
		if i+1 < len(starts) {
			end = starts[i+1]
		}

		groups[i] = containers[start:end]
	}

	return groups
}

// rollingSpans splits containers in restart order into the spans a rolling
// restart replaces together.
//
// Each span starts with a network group and runs through the last later
// group with a container that can't start without a container in the span,
// together with the groups between them. Such a container joins that
// container's network namespace or has a legacy link to it. It then stops
// before Watchtower removes the container it needs, while each group still
// gets a replacement of its own. Watchtower's own containers never extend a
// span, since they restart last.
//
// Parameters:
//   - containers: Containers in restart order.
//
// Returns:
//   - [][]*container.Container: The spans, in restart order.
func rollingSpans(containers []*container.Container) [][]*container.Container {
	groups := networkGroups(containers)
	spans := make([][]*container.Container, 0, len(groups))

	for first, start := 0, 0; first < len(groups); {
		end := start + len(groups[first])
		next := first + 1

		// A later group extends the span through itself when one of its
		// containers needs a container already in the span.
		for i, groupEnd := next, end; i < len(groups); i++ {
			groupEnd += len(groups[i])

			needs := slices.ContainsFunc(groups[i], func(c *container.Container) bool {
				return !c.IsWatchtower() && slices.ContainsFunc(containers[start:end], c.NeedsRunning)
			})
			if needs {
				end, next = groupEnd, i+1
			}
		}

		spans = append(spans, containers[start:end])
		first, start = next, end
	}

	return spans
}

// stopGroup stops a container and the containers after it in its group and
// records the outcomes.
//
// A container that others join gets its replacement before they stop, unless
// its host config refers to one of the earlier containers. Watchtower
// recreates that container after the group stops, since a replacement created
// now would stay bound to the old earlier container. Otherwise each member
// stops on its own, in reverse order, until Watchtower cannot stop a member
// that joins another member. Watchtower then skips the members before it and
// leaves them untouched, and a running member it could not stop starts again.
//
// Parameters:
//   - log: Session logger.
//   - ctx: Context for cancellation and timeouts.
//   - group: The container, followed by the rest of its group.
//   - containers: The containers in restart order, which hold the group.
//   - client: Container client for Docker operations.
//   - config: Update options specifying stop timeout and other behaviors.
//   - failed: Receives the error of each container that failed.
//   - stepped: Receives the replacement of each container that stopped and
//     stepped aside.
func stopGroup(
	log *zerolog.Logger,
	ctx context.Context,
	group, containers []*container.Container,
	client Client,
	config updateParams.Params,
	failed map[container.ContainerID]error,
	stepped map[container.ContainerID]*containerReplacement,
) {
	head := group[0]

	if len(group) > 1 && head.ToRestart() && !head.IsWatchtower() && createsEarly(head, containers) {
		stopNetworkGroup(log, ctx, group, containers, client, config, failed, stepped)

		return
	}

	// The container comes last in reverse order, and it joins no member, so
	// it never keeps the group in place.
	stopMembers(log, ctx, group, group, containers, client, config, failed, stepped)
}

// stopNetworkGroup gives a container its replacement and stops the rest of
// its group.
//
// The members that do not reach the container only through rebound
// containers stop first, in reverse order, each right after its pre-update
// command. Watchtower recreates them in any case, so they stop as they would
// without the replacement. The container's own pre-update command runs after
// them. Watchtower then creates its replacement while it still runs, and
// after that stops the rebound containers that reach it, in reverse order,
// followed by the container itself. From then on each stop runs to its end
// even when a stop signal cancels the update, since Docker finishes a stop it
// has begun. Watchtower skips a container that disappears before its
// replacement exists.
//
// When the create fails, Watchtower leaves the container and the rebound
// members that reach it untouched. It does the same when a member that joins
// another member does not stop, after it removes the replacement. That
// member starts again if it ran before the update, and Watchtower skips the
// members it has not stopped yet. When the container itself cannot step aside, it starts again
// and Watchtower recreates the members already stopped against it.
//
// Parameters:
//   - log: Session logger.
//   - ctx: Context for cancellation and timeouts.
//   - group: The container, followed by the rest of its group.
//   - containers: The containers in restart order, which hold the group.
//   - client: Container client for Docker operations.
//   - config: Update options specifying stop timeout and other behaviors.
//   - failed: Receives the error of each container that failed.
//   - stepped: Receives the replacement of each container that stopped and
//     stepped aside.
func stopNetworkGroup(
	log *zerolog.Logger,
	ctx context.Context,
	group, containers []*container.Container,
	client Client,
	config updateParams.Params,
	failed map[container.ContainerID]error,
	stepped map[container.ContainerID]*containerReplacement,
) {
	head := group[0]
	reaching, others := splitReaching(group)

	clogVal := log.With().
		Str("container", head.Name()).
		Str("image", head.ImageName()).
		Logger()
	clog := &clogVal

	if !stopMembers(log, ctx, group, others, containers, client, config, failed, stepped) {
		return
	}

	// Watchtower creates the replacement while the update still runs, since
	// a stop signal cancels none of the steps after that point.
	if ctx.Err() != nil {
		skipCanceled(log, ctx, group, failed, stepped)

		return
	}

	replacement, err := prepareReplacement(log, ctx, head, containers, client, config, stepped)
	if err != nil {
		failed[head.ID()] = err
		keepMembers(group, failed, stepped)

		return
	}

	for _, member := range slices.Backward(reaching) {
		// A container still joined to the old namespace would lose its
		// network with it, and Watchtower drops the replacement instead. Once
		// the replacement exists, Watchtower finishes the group or leaves it
		// untouched even when a stop signal cancels the update. The stop
		// bounds itself, and this bound covers the steps before it, such as
		// the copy-file snapshot.
		prepareCtx, cancelPrepare := context.WithTimeout(context.WithoutCancel(ctx), config.DetachedTimeout())
		err = stopOne(log, prepareCtx, group, member, containers, client, config, failed, stepped)

		cancelPrepare()

		if !holdsMember(group, member, err) {
			continue
		}

		heldBy(group, member, err, failed, stepped)

		// The head has not stepped aside yet, which leaves the discard no
		// rename back that could fail.
		_ = replacement.discard(clog, ctx, client, config)

		// The member starts again in the namespace it still joins.
		startErr := startAgain(ctx, member, client, config)
		if startErr != nil {
			failed[member.ID()] = errors.Join(err, startErr)
		}

		return
	}

	err = replacement.stepAside(clog, ctx, client, config)
	if err != nil {
		failed[head.ID()] = err

		if !isSkip(err) {
			startErr := startAgain(ctx, head, client, config)
			if startErr != nil {
				failed[head.ID()] = errors.Join(err, startErr)
			}
		}

		return
	}

	stepped[head.ID()] = replacement

	clog.Debug().Msg("Stopped container")
}

// stopMembers stops members of a group in reverse order.
//
// A member that joins another member and cannot be stopped keeps the group in
// place. The group's first container then fails and the members not stopped
// yet are skipped. The member starts again if it was running. Once the update
// is canceled, no further member is stopped, and the group's containers not
// stopped yet are skipped.
//
// Parameters:
//   - log: Session logger.
//   - ctx: Context for cancellation and timeouts.
//   - group: The container, followed by the rest of its group.
//   - members: The members to stop, in group order.
//   - containers: The containers in restart order, which hold the group.
//   - client: Container client for Docker operations.
//   - config: Update options specifying stop timeout and other behaviors.
//   - failed: Receives the error of each container that failed or was
//     skipped.
//   - stepped: Receives the replacement of each member that stopped and
//     stepped aside.
//
// Returns:
//   - bool: False when a member kept the group in place.
func stopMembers(
	log *zerolog.Logger,
	ctx context.Context,
	group, members, containers []*container.Container,
	client Client,
	config updateParams.Params,
	failed map[container.ContainerID]error,
	stepped map[container.ContainerID]*containerReplacement,
) bool {
	for _, member := range slices.Backward(members) {
		if ctx.Err() != nil {
			skipCanceled(log, ctx, group, failed, stepped)

			return false
		}

		err := stopOne(log, ctx, group, member, containers, client, config, failed, stepped)
		if holdsMember(group, member, err) {
			heldBy(group, member, err, failed, stepped)

			startErr := startAgain(ctx, member, client, config)
			if startErr != nil {
				failed[member.ID()] = errors.Join(err, startErr)
			}

			return false
		}
	}

	return true
}

// needingReplaced returns the containers that need a replaced container,
// directly or through another of the returned containers.
//
// Parameters:
//   - containers: The containers to restart.
//   - replaced: Containers the session replaced before the restart phase.
//
// Returns:
//   - map[container.ContainerID]struct{}: IDs of the containers, nil when
//     the session replaced none.
func needingReplaced(containers, replaced []*container.Container) map[container.ContainerID]struct{} {
	if len(replaced) == 0 {
		return nil
	}

	needing := make(map[container.ContainerID]struct{})

	// The queue starts with the replaced containers. Each container found to
	// need one of them joins the queue's end.
	providers := slices.Clone(replaced)

	for i := 0; i < len(providers); i++ {
		for _, c := range containers {
			if _, found := needing[c.ID()]; found || !c.NeedsRunning(providers[i]) {
				continue
			}

			needing[c.ID()] = struct{}{}
			providers = append(providers, c)
		}
	}

	return needing
}

// groupContext returns the context for the steps of one group of the
// restart.
//
// A group with a repair among its containers gets a context that ignores the
// end of ctx, since one of its containers still uses an instance the session
// removed. Any other group gets ctx, and the restart skips it once ctx has
// ended.
//
// Parameters:
//   - ctx: The update's context.
//   - group: The group's containers.
//   - repairs: IDs of the containers whose group runs to its end.
//
// Returns:
//   - context.Context: The context for the group's steps.
//   - bool: False when the restart skips the group.
func groupContext(
	ctx context.Context,
	group []*container.Container,
	repairs map[container.ContainerID]struct{},
) (context.Context, bool) {
	if slices.ContainsFunc(group, func(c *container.Container) bool {
		_, repair := repairs[c.ID()]

		return repair
	}) {
		return context.WithoutCancel(ctx), true
	}

	return ctx, ctx.Err() == nil
}

// skipCanceled skips the containers a canceled update did not stop.
//
// Parameters:
//   - log: Session logger.
//   - ctx: The canceled context.
//   - containers: The containers to skip.
//   - failed: Receives the skip of each container.
//   - stepped: The containers stopped and stepped aside so far.
func skipCanceled(
	log *zerolog.Logger,
	ctx context.Context,
	containers []*container.Container,
	failed map[container.ContainerID]error,
	stepped map[container.ContainerID]*containerReplacement,
) {
	for _, c := range containers {
		if settled(c, failed, stepped) {
			continue
		}

		log.Info().
			Str("container", c.Name()).
			Str("image", c.ImageName()).
			Str("container_id", c.ID().ShortID()).
			Msg("Skipped container stop due to context cancellation")

		failed[c.ID()] = skipped(fmt.Errorf("stop skipped: %w", ctx.Err()))
	}
}

// stopOne stops a single container, without the rest of its group, and
// records the outcome.
//
// Watchtower containers and containers not marked for restart keep running,
// and the restart phase replaces Watchtower containers itself. A running
// container whose stop fails starts again, since nothing recreates it.
// Starting one that still runs does nothing. A container that joins another
// container of the group starts with the group, once the group knows whether
// the namespace it joins stays.
//
// Parameters:
//   - log: Session logger.
//   - ctx: Context for cancellation and timeouts.
//   - group: The containers stopped together with this one. When it joins one
//     of them, the group decides when it starts again.
//   - c: Container to stop.
//   - containers: The containers in restart order, including the one to stop.
//   - client: Container client for Docker operations.
//   - config: Update options specifying stop timeout and other behaviors.
//   - failed: Receives the error when the stop fails.
//   - stepped: Receives the container's replacement when it stepped aside.
//
// Returns:
//   - error: The error recorded in failed, nil when none was.
func stopOne(
	log *zerolog.Logger,
	ctx context.Context,
	group []*container.Container,
	c *container.Container,
	containers []*container.Container,
	client Client,
	config updateParams.Params,
	failed map[container.ContainerID]error,
	stepped map[container.ContainerID]*containerReplacement,
) error {
	if c.IsWatchtower() {
		log.Debug().
			Str("container", c.Name()).
			Str("image", c.ImageName()).
			Msg("Skipping Watchtower container")

		return nil
	}

	if !c.ToRestart() {
		return nil
	}

	replacement, err := stopStaleContainer(log, ctx, c, containers, client, config, stepped)
	if err != nil {
		failed[c.ID()] = err

		// A skipped or missing container is left as it is, and a member that
		// joins another member is started by its group.
		if !isSkip(err) && !holdsMember(group, c, err) {
			startErr := startAgain(ctx, c, client, config)
			if startErr != nil {
				failed[c.ID()] = errors.Join(err, startErr)
			}
		}

		return failed[c.ID()]
	}

	stepped[c.ID()] = replacement

	log.Debug().
		Str("container", c.Name()).
		Str("image", c.ImageName()).
		Msg("Stopped container")

	return nil
}

// holdsMember reports whether a container still keeps a member of group in
// place after its stop returned err.
//
// A container Watchtower could not stop keeps running against the containers
// whose network it joins or that it has a legacy link to. One already gone
// keeps none in place.
//
// Parameters:
//   - group: The members whose namespaces count.
//   - c: The container that was to be stopped.
//   - err: The stop's error, nil when it succeeded.
//
// Returns:
//   - bool: True when the container was not stopped and needs a member of
//     the group.
func holdsMember(group []*container.Container, c *container.Container, err error) bool {
	return err != nil && !errors.Is(err, errContainerGone) && slices.ContainsFunc(group, c.NeedsRunning)
}

// heldBy records that a member which could not be stopped keeps the rest of
// its group in place.
//
// The member keeps running against the group's containers. The group's
// first container fails with the member's error. Watchtower skips a rebound
// member, since it keeps running unchanged and that failure reports its
// error. It also skips the members it hasn't stopped yet.
//
// Parameters:
//   - group: The container, followed by the rest of its group.
//   - member: The member that could not be stopped.
//   - err: The member's stop error.
//   - failed: Receives the error of each container that failed or was
//     skipped.
//   - stepped: The containers stopped and stepped aside so far.
func heldBy(
	group []*container.Container,
	member *container.Container,
	err error,
	failed map[container.ContainerID]error,
	stepped map[container.ContainerID]*containerReplacement,
) {
	// The member's error is kept as text, so a skip of the member cannot
	// make the container's failure read as a skip.
	failed[group[0].ID()] = fmt.Errorf("%w: %s: %s", errRebindNotStopped, member.Name(), err.Error())

	if member.IsRebinding() {
		failed[member.ID()] = skipped(fmt.Errorf("%w: %w", errGroupKept, err))
	}

	keepMembers(group, failed, stepped)
}

// keepMembers skips the members of a group that were left as they were.
//
// Parameters:
//   - group: The container, followed by the rest of its group.
//   - failed: Receives the skip of each member left as it was.
//   - stepped: The containers stopped and stepped aside so far.
func keepMembers(
	group []*container.Container,
	failed map[container.ContainerID]error,
	stepped map[container.ContainerID]*containerReplacement,
) {
	for _, member := range group[1:] {
		if !settled(member, failed, stepped) && member.ToRestart() {
			failed[member.ID()] = skipped(errGroupKept)
		}
	}
}

// settled reports whether a container needs no skip for the rest of its group.
//
// Watchtower recreates a container that stopped and stepped aside already,
// and one with an outcome keeps it.
//
// Parameters:
//   - c: The container.
//   - failed: The error of each container that failed or was skipped.
//   - stepped: The containers stopped and stepped aside so far.
//
// Returns:
//   - bool: True when the container stepped aside or has an outcome.
func settled(
	c *container.Container,
	failed map[container.ContainerID]error,
	stepped map[container.ContainerID]*containerReplacement,
) bool {
	_, aside := stepped[c.ID()]
	_, recorded := failed[c.ID()]

	return aside || recorded
}

// splitReaching splits the members of a group by how they reach its first
// container.
//
// A rebound member that joins the first container, or another member that
// does, reaches it. The other members include the containers placed in the
// group between them and the rebound containers that join one of those.
//
// Parameters:
//   - group: The container, followed by the rest of its group.
//
// Returns:
//   - []*container.Container: The rebound members that reach the first
//     container, in group order.
//   - []*container.Container: The other members, in group order.
//
//nolint:nonamedreturns // Same-type returns need names.
func splitReaching(group []*container.Container) (reaching, others []*container.Container) {
	reaching = joiningNetworkOf(group[0], group[1:], (*container.Container).IsRebinding)

	for _, member := range group[1:] {
		if !slices.Contains(reaching, member) {
			others = append(others, member)
		}
	}

	return reaching, others
}

// joiningNetworkOf returns the candidates that join the network namespace of
// a container itself or of another returned candidate.
//
// Each candidate must come after the container whose namespace it joins, as
// in restart order.
//
// Parameters:
//   - c: The container whose network namespace counts.
//   - candidates: The containers that may join it, in restart order.
//   - eligible: Reports whether to consider a candidate.
//
// Returns:
//   - []*container.Container: The eligible candidates that join it, in
//     candidate order.
func joiningNetworkOf(
	c *container.Container,
	candidates []*container.Container,
	eligible func(*container.Container) bool,
) []*container.Container {
	reached := []*container.Container{c}

	for _, candidate := range candidates {
		if eligible(candidate) && slices.ContainsFunc(reached, candidate.JoinsNetworkOf) {
			reached = append(reached, candidate)
		}
	}

	return reached[1:]
}

// startAgain starts a container that could not step aside for its
// replacement if it ran before the update.
//
// It may have stopped before a later step failed. Starting one that still
// runs does nothing. Watchtower inspects a paused container again, since
// Docker stops a paused container while Podman refuses to. Watchtower leaves
// one still paused, since neither starts a paused container, and one gone
// stays gone. The inspect and the start keep the values of the update's
// context but not its cancellation and get the stop timeout plus 30 seconds.
//
// Parameters:
//   - ctx: The update's context.
//   - c: The container that could not step aside.
//   - client: Container client for Docker operations.
//   - config: Update options holding the stop timeout.
//
// Returns:
//   - error: The client's error when the start fails, nil otherwise.
func startAgain(
	ctx context.Context,
	c *container.Container,
	client Client,
	config updateParams.Params,
) error {
	if !c.IsRunning() {
		return nil
	}

	startCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), config.DetachedTimeout())
	defer cancel()

	if c.IsPaused() {
		current, err := client.GetContainer(startCtx, c.ID())
		if cerrdefs.IsNotFound(err) || (err == nil && current.IsPaused()) {
			return nil
		}
	}

	return client.StartContainerByID(startCtx, c.ID()) //nolint:wrapcheck // The client's error already names the failed start.
}
