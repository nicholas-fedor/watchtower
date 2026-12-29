package restart

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/rs/zerolog"

	cerrdefs "github.com/containerd/errdefs"

	"github.com/nicholas-fedor/watchtower/internal/container"
	"github.com/nicholas-fedor/watchtower/internal/container/hooks"
	"github.com/nicholas-fedor/watchtower/internal/container/labels"
	"github.com/nicholas-fedor/watchtower/internal/container/provenance"
	"github.com/nicholas-fedor/watchtower/internal/observability/logging"
	"github.com/nicholas-fedor/watchtower/internal/update/cleanup"
	updateParams "github.com/nicholas-fedor/watchtower/internal/update/params"
	"github.com/nicholas-fedor/watchtower/internal/update/selfupdate"
)

// containerReplacement is the replacement of one container during an update.
//
// The container keeps its name and keeps running until it stops. It then
// steps aside under its temporary name, and Watchtower removes it once its
// replacement has started. Until that point, Watchtower undoes a failed
// replacement and gives the container its name back. Docker deletes a running
// container with the AutoRemove option when it stops, so Watchtower cannot
// bring that one back.
type containerReplacement struct {
	// source is the container to replace.
	source *container.Container
	// stepped holds the replacement of each container that stepped aside in
	// the same stop phase as the source.
	stepped map[container.ContainerID]*containerReplacement
	// newID is the replacement, empty while none exists.
	newID container.ContainerID
	// aside is the source's rename to its temporary name.
	aside selfupdate.TemporaryRename
	// containers lists, in restart order, the containers the update may recreate
	// against the source.
	containers []*container.Container
}

// Errors for replacing a container.
var (
	// errNotRestored indicates that Watchtower could not restore a container after its replacement failed.
	errNotRestored = errors.New("could not restore the container")
	// errNameTaken indicates that the name of a container left under its temporary name belongs to a container
	// that recovery leaves in place.
	errNameTaken = errors.New("another container holds the name")
	// errReplacementKept indicates that Watchtower kept a replacement because Docker may still be removing the
	// container whose stop failed.
	errReplacementKept = errors.New("kept the replacement, since Docker may still be removing the container")
	// errRebound indicates that Watchtower recreated a container from its running image after its replacement failed,
	// since another replacement took over a container it needs to run.
	errRebound = errors.New("recreated the container from its running image against the replacement of a container it needs")
	// errNameInOtherScope indicates that the name of a container left under its temporary name belongs to a
	// container in another scope.
	errNameInOtherScope = errors.New("the name belongs to a container in another scope")
)

// RecoverReplaced finishes or undoes what an interrupted update left behind
// while it replaced containers.
//
// It lists the containers under a temporary name in every state, since a
// container that steps aside has stopped. A container left under its
// temporary name takes its name back when no container has that name or a
// replacement that never started has it, which recovery removes first. A
// stopped container that ran before the update then starts again before it
// takes the name back, while its temporary name still records that it ran.
// One that cannot start keeps its temporary name for the next session.
// Recovery removes a stopped container whose name a started replacement has
// and collects its image for the session's image cleanup, as the update would
// have done next. A replacement that never started counts as one that took
// over when the update leaves it stopped: under the no-restart option, and for
// a container that was not running unless the revive-stopped option or label
// applies to it and the replacement runs another image. A replacement on the
// container's own image was recreated because of another container, which
// revive-stopped leaves stopped.
// Recovery also removes a replacement that never started and still waits
// under its own temporary name, while the container it replaces exists and
// Docker is not removing it.
//
// Recovery skips containers outside the instance's scope. It also runs under
// the monitor-only option, since it undoes a state Watchtower itself left.
// It never forces a removal. The daemon then refuses to remove a container
// that started after the listing or the inspect. Each later session tries
// again what recovery leaves.
//
// Parameters:
//   - log: Session logger.
//   - ctx: Context for the listing and the inspects.
//   - client: Container client for Docker operations.
//   - config: Update options holding the scope, the stop timeout and the
//     cleanup option.
//   - cleanupImageInfos: Images to remove after the session. It receives the
//     image of each container that recovery removed, unless one of them that
//     ran the image has image cleanup off.
//
// Returns:
//   - []*container.Container: The containers that recovery removed because
//     their replacements took over.
//   - bool: True when recovery removed a replacement that had a container's
//     name or tried to give a container its name back. The caller then lists
//     the containers again, since its listing may show the removed
//     replacement or the container's dependents still bound to it under the
//     temporary name.
func RecoverReplaced(
	log *zerolog.Logger,
	ctx context.Context,
	client Client,
	config updateParams.Params,
	cleanupImageInfos *[]cleanup.RemovedImageInfo,
) ([]*container.Container, bool) {
	leftovers, err := client.ListContainersNamed(ctx, container.TemporaryNamePattern)
	if err != nil {
		log.Debug().Err(err).Msg("Failed to list containers an interrupted update may have left")

		return nil, false
	}

	var replaced []*container.Container

	scope := labels.NormalizeScope(config.Scope)
	recovered := false

	for _, c := range leftovers {
		if c.NormalizedScope() != scope {
			continue
		}

		if name, found := c.NameBeforeReplacement(); found {
			removed, changed := recoverSource(log, ctx, client, c, name, config)
			recovered = recovered || changed

			// The update that replaced the container couldn't remove its image
			// while the container still used it.
			if removed {
				replaced = append(replaced, c)
				cleanup.AddImage(cleanupImageInfos, c.ImageID(), c.ImageName(), name, c.ID())
			}

			continue
		}

		if name, shortID, found := c.ReplacementOf(); found {
			removeUnplacedReplacement(log, ctx, client, c, name, shortID)
		}
	}

	*cleanupImageInfos = cleanup.RemovableImages(*cleanupImageInfos, replaced, config.Policy)

	return replaced, recovered
}

// newContainerReplacement returns the replacement of a container that still
// has its own name.
//
// Parameters:
//   - source: The container to replace.
//   - containers: The containers in restart order, which the update may
//     recreate against the source.
//   - stepped: The replacement of each container that steps aside in the same
//     stop phase, which gains the source's own once it steps aside.
//
// Returns:
//   - *containerReplacement: The replacement, with nothing created yet.
func newContainerReplacement(
	source *container.Container,
	containers []*container.Container,
	stepped map[container.ContainerID]*containerReplacement,
) *containerReplacement {
	return &containerReplacement{
		source:     source,
		aside:      selfupdate.NewTemporaryRename(source),
		containers: containers,
		stepped:    stepped,
	}
}

// create creates the source's replacement under the name passed in.
//
// The create keeps the values of the update's context but not its
// cancellation, since a create cut short could leave a container with the
// name. Its bound matches the start of a replacement.
//
// Parameters:
//   - log: Logger with fields for the source.
//   - ctx: The update's context.
//   - client: Container client for Docker operations.
//   - config: Update options holding the bound.
//   - name: The replacement's name.
//
// Returns:
//   - error: The client's error when the create fails.
func (r *containerReplacement) create(
	log *zerolog.Logger,
	ctx context.Context,
	client Client,
	config updateParams.Params,
	name string,
) error {
	createCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), config.CreateStartTimeout())
	defer cancel()

	newID, err := client.CreateContainer(createCtx, r.source, name)
	if err != nil {
		log.Debug().Err(err).Msg("Failed to create container")

		return err //nolint:wrapcheck // The client's error already names the failed create.
	}

	r.newID = newID

	return nil
}

// stepAside stops the source and frees its name for the replacement.
//
// Docker deletes a running source with the AutoRemove option when it stops.
// Before that stop, Watchtower confirms the source still exists and removes
// the containers that stepped aside while they join it. Any other source
// takes its temporary name after it stops, which keeps its name resolving to
// it while it runs. A replacement created before the stop then takes the name.
// The stop and the renames run to their end even when a stop signal cancels
// the update, since Docker finishes a stop it has begun. The stop keeps the
// values of the update's context and gets the longer of the configured and
// the source's stop timeout, plus 30 seconds. The renames share a bound of the
// stop timeout plus 30 seconds.
//
// On failure Watchtower removes the replacement and gives the source its name
// back where it can. The caller then starts the source again. When Docker
// deleted a source with the AutoRemove option during a failed stop, the
// replacement takes over. When Docker may still be removing it, Watchtower
// keeps the replacement under its temporary name.
//
// Parameters:
//   - log: Logger with fields for the source.
//   - ctx: The update's context.
//   - client: Container client for Docker operations.
//   - config: Update options holding the stop timeout.
//
// Returns:
//   - error: Nil on success. A failed step returns the client's error, which
//     counts as a skip when the source no longer exists.
func (r *containerReplacement) stepAside(
	log *zerolog.Logger,
	ctx context.Context,
	client Client,
	config updateParams.Params,
) error {
	gone := r.source.RemovedOnStop()

	var err error
	if gone {
		err = r.stopAndRemove(log, ctx, client, config)
	} else {
		stopCtx, cancelStop := context.WithTimeout(context.WithoutCancel(ctx), config.DetachedStopTimeout(r.source))
		err = client.StopContainer(stopCtx, r.source, config.Timeout)

		cancelStop()
	}

	if err != nil {
		// The source kept its name, which leaves the discard no rename back
		// to fail.
		if !errors.Is(err, errReplacementKept) {
			_ = r.discard(log, ctx, client, config)
		}

		return abandonStop(log, client, r.source, err, "Failed to stop container")
	}

	renameCtx, cancelRename := context.WithTimeout(context.WithoutCancel(ctx), config.DetachedTimeout())
	defer cancelRename()

	if !gone {
		err = r.aside.Rename(renameCtx, client, r.source.ReplacedName())
		if err != nil {
			_ = r.discard(log, ctx, client, config)

			return abandonStop(log, client, r.source, err, "Failed to rename container aside for its replacement")
		}
	}

	if r.newID == "" {
		return nil
	}

	err = client.RenameContainer(renameCtx, r.newID, r.source.Name())
	if err != nil {
		log.Debug().Err(err).Msg("Failed to give the replacement the container's name")

		// A source the daemon removed leaves its replacement as the last copy
		// of its configuration.
		if !gone {
			err = errors.Join(err, r.discard(log, ctx, client, config))
		}

		return err
	}

	return nil
}

// restore undoes a failed replacement and gives the source back its name and
// its running state.
//
// Watchtower removes the replacement and the source takes its name back. A
// source that ran before the update starts again, under its temporary name when
// the rename back fails. When the source can't start without a container whose
// replacement took over, Watchtower recreates it against that replacement
// instead. These steps keep the values of the update's context but not its
// cancellation. The rename and the start each get the stop timeout plus 30
// seconds. A source without its temporary name no longer exists, since Docker
// deleted it when it stopped or Watchtower removed it before stopping such a
// container whose network namespace it joins. Any replacement of it stays as
// the last copy of its configuration.
//
// Parameters:
//   - log: Logger with fields for the source.
//   - ctx: The update's context.
//   - client: Container client for Docker operations.
//   - config: Update options. The removal waits up to the stop timeout.
//   - cause: The error that failed the replacement.
//
// Returns:
//   - error: cause, joined with the failed steps when Watchtower could not
//     restore the source.
func (r *containerReplacement) restore(
	log *zerolog.Logger,
	ctx context.Context,
	client Client,
	config updateParams.Params,
	cause error,
) error {
	if !r.aside.HasTemporaryName() {
		return cause
	}

	if r.needsReplacement() {
		err := r.rebind(log, ctx, client, config)
		if err == nil {
			return fmt.Errorf("%w, and %w", cause, errRebound)
		}

		log.Debug().Err(err).Msg("Failed to recreate container against the replacement of a container it needs")
	}

	restoreErr := errors.Join(
		r.discard(log, ctx, client, config),
		startAgain(ctx, r.source, client, config),
	)
	if restoreErr != nil {
		return fmt.Errorf("%w, and %w: %w", cause, errNotRestored, restoreErr)
	}

	log.Debug().Msg("Restored container after its replacement failed")

	return cause
}

// discard removes the replacement and gives the source its name back, without
// starting it.
//
// When the rename back fails, the containers that join the source's network
// join it by ID instead. Their replacements then find it under its temporary
// name.
//
// Parameters:
//   - log: Logger with fields for the source.
//   - ctx: The update's context.
//   - client: Container client for Docker operations.
//   - config: Update options. The removal waits up to the stop timeout.
//
// Returns:
//   - error: The client's error when the rename back fails.
func (r *containerReplacement) discard(
	log *zerolog.Logger,
	ctx context.Context,
	client Client,
	config updateParams.Params,
) error {
	newID := r.newID
	r.newID = ""

	err := r.aside.Rollback(log, ctx, client, newID, config)
	if err != nil {
		for _, c := range r.containers {
			if c.JoinsNetworkOf(r.source) {
				c.SetNetworkContainer(string(r.source.ID()))
			}
		}
	}

	return err //nolint:wrapcheck // The client's error already names the failed rename.
}

// commit removes the source once its replacement has taken over.
//
// A source left after a failed removal keeps its temporary name, and a later
// session removes it.
//
// Parameters:
//   - log: Session logger.
//   - ctx: The update's context.
//   - client: Container client for Docker operations.
//   - config: Update options holding the stop timeout.
func (r *containerReplacement) commit(
	log *zerolog.Logger,
	ctx context.Context,
	client Client,
	config updateParams.Params,
) {
	if r.newID == "" || !r.aside.HasTemporaryName() {
		return
	}

	_ = r.remove(log, ctx, client, config, "Failed to remove container after its replacement took over")
}

// release removes the source after it stepped aside and before its
// replacement takes over.
//
// The source then has no temporary name, which the restore and the commit
// read as a source that no longer exists. A replacement created later comes
// from the configuration the scan read.
//
// Parameters:
//   - log: Session logger.
//   - ctx: The update's context.
//   - client: Container client for Docker operations.
//   - config: Update options holding the stop timeout.
func (r *containerReplacement) release(
	log *zerolog.Logger,
	ctx context.Context,
	client Client,
	config updateParams.Params,
) {
	err := r.remove(log, ctx, client, config, "Failed to remove container that joins a container removed on stop")
	if err != nil {
		return
	}

	r.aside = selfupdate.NewTemporaryRename(r.source)
}

// needsReplacement reports whether the source can't start without a
// container whose replacement took over in this update.
//
// Returns:
//   - bool: True when the source joins the network of such a container or
//     has a legacy link to it.
func (r *containerReplacement) needsReplacement() bool {
	for _, provider := range r.stepped {
		if provider.newID != "" && r.source.NeedsRunning(provider.source) {
			return true
		}
	}

	return false
}

// rebind replaces a failed replacement with one recreated from the source's
// running image against the replacements of the containers the source needs.
//
// The source cannot run again, since Docker binds its network container and
// legacy links to the old containers, which the restart removes. The source
// keeps its temporary name for that removal. The new replacement mounts the
// source's anonymous volumes and gets its copy files again. It starts when the
// source was running, without update hooks. The steps keep the values of the
// update's context but not its cancellation. The snapshot gets the stop
// timeout plus 30 seconds. The create and the start each get the longer of 5
// minutes and that bound.
//
// Parameters:
//   - log: Logger with fields for the source.
//   - ctx: The update's context.
//   - client: Container client for Docker operations.
//   - config: Update options holding the bounds.
//
// Returns:
//   - error: The client's error when a step fails. Any container the failed
//     start left is the replacement, for the restore to remove.
func (r *containerReplacement) rebind(
	log *zerolog.Logger,
	ctx context.Context,
	client Client,
	config updateParams.Params,
) error {
	// The rollback removes the failed replacement and leaves the source under
	// its temporary name.
	failed := selfupdate.ResumeRename(r.source, "")
	_ = failed.Rollback(log, ctx, client, r.newID, config)
	r.newID = ""

	snapshotCtx, cancelSnapshot := context.WithTimeout(context.WithoutCancel(ctx), config.DetachedTimeout())
	err := client.SnapshotCopyFiles(snapshotCtx, r.source)

	cancelSnapshot()

	if err != nil {
		return err //nolint:wrapcheck // The client's error already names the failed snapshot.
	}

	// The marker keeps the running image and the anonymous volumes for the
	// create, and keeps those volumes when the restart removes the source.
	linked := r.source.IsLinkedToRestarting()
	r.source.SetLinkedToRestarting(true)

	// The running image doesn't match the labels and image name that the
	// update set for its new image.
	commit, _ := provenance.LastStamp(r.source)
	r.source.DiscardUpdate()

	// An update to a registry image leaves the container without a Git commit
	// label. With that label, a container created from an image ID counts as
	// pinned to its Git build and gets no more registry updates.
	if commit == "" {
		provenance.ApplyGitStamp(r.source, "", "")
	}

	err = r.create(log, ctx, client, config, r.source.Name())
	if err == nil && replacementStarts(r.source, config) {
		startCtx, cancelStart := context.WithTimeout(context.WithoutCancel(ctx), config.CreateStartTimeout())
		err = client.StartContainerByID(startCtx, r.newID)

		cancelStart()
	}

	// The restore then gives the source back as the scan found it.
	if err != nil {
		r.source.SetLinkedToRestarting(linked)
	}

	return err //nolint:wrapcheck // The client's error already names the failed create or start.
}

// remove removes the source with force.
//
// The removal keeps the values of the update's context but not its
// cancellation and gets the stop timeout plus 30 seconds. A failed removal
// logs the message passed in at debug level.
//
// Parameters:
//   - log: Session logger.
//   - ctx: The update's context.
//   - client: Container client for Docker operations.
//   - config: Update options holding the stop timeout.
//   - failure: The debug message for a failed removal.
//
// Returns:
//   - error: The client's error when the removal fails.
func (r *containerReplacement) remove(
	log *zerolog.Logger,
	ctx context.Context,
	client Client,
	config updateParams.Params,
	failure string,
) error {
	removeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), config.DetachedTimeout())
	defer cancel()

	err := client.RemoveContainer(removeCtx, r.source)
	if err != nil {
		log.Debug().
			Err(err).
			Str("container", r.source.Name()).
			Str("image", r.source.ImageName()).
			Msg(failure)
	}

	return err //nolint:wrapcheck // The client's error already names the failed removal.
}

// stopAndRemove lets a source with the AutoRemove option go.
//
// Watchtower first removes the containers that stepped aside while they join
// the source, innermost first. Their old copies cannot run once Docker deletes
// the source, and Podman refuses to delete a container that another one joins.
// Their replacements come from the configuration the scan read. Before
// that removal, Watchtower confirms the source still exists, since a source
// already gone leaves nothing to replace. The stop keeps the values of the
// update's context and gets the longer of the configured and the source's
// stop timeout, plus 30 seconds.
//
// Parameters:
//   - log: Logger with fields for the source.
//   - ctx: The update's context.
//   - client: Container client for Docker operations.
//   - config: Update options holding the stop timeout.
//
// Returns:
//   - error: Nil once Docker deleted the source, also when it disappeared
//     after Watchtower removed the containers that join its network
//     namespace. A source gone before the stop returns the client's not-found
//     error. A failed stop of a source that can start again returns the
//     client's error. When Docker may still be removing the source, the error
//     wraps errReplacementKept and the replacement stays.
func (r *containerReplacement) stopAndRemove(
	log *zerolog.Logger,
	ctx context.Context,
	client Client,
	config updateParams.Params,
) error {
	steppedAside := func(member *container.Container) bool {
		_, ok := r.stepped[member.ID()]

		return ok
	}

	joining := joiningNetworkOf(r.source, r.containers, steppedAside)
	if len(joining) > 0 {
		_, err := inspectDetached(ctx, client, config, r.source.ID())
		if err != nil {
			return err
		}

		for _, c := range slices.Backward(joining) {
			r.stepped[c.ID()].release(log, ctx, client, config)
		}
	}

	stopCtx, cancelStop := context.WithTimeout(context.WithoutCancel(ctx), config.DetachedStopTimeout(r.source))
	defer cancelStop()

	err := client.StopAndRemoveContainer(stopCtx, r.source, config.Timeout)

	// A source that disappeared after Watchtower removed the containers that
	// join its network namespace still leaves its replacement to take over,
	// which gives them a container to join again.
	if err == nil || (cerrdefs.IsNotFound(err) && len(joining) > 0) {
		return nil
	}

	if cerrdefs.IsNotFound(err) {
		return err //nolint:wrapcheck // The client's error already names the missing container.
	}

	// Docker may delete the source although its stop failed, or still be
	// removing it.
	current, inspectErr := inspectDetached(ctx, client, config, r.source.ID())

	switch {
	case cerrdefs.IsNotFound(inspectErr):
		return nil
	case inspectErr != nil:
		return fmt.Errorf("%w: %w", errReplacementKept, errors.Join(err, inspectErr))
	case current.IsBeingRemoved():
		return fmt.Errorf("%w: %w", errReplacementKept, err)
	default:
		return err //nolint:wrapcheck // The client's error already names the failed stop.
	}
}

// inspectDetached reads a container's current state.
//
// The inspect keeps the values of the update's context but not its
// cancellation and gets the stop timeout plus 30 seconds, since a stop that
// ran out of time has used up its own bound.
//
// Parameters:
//   - ctx: The update's context.
//   - client: Container client for Docker operations.
//   - config: Update options holding the stop timeout.
//   - containerID: ID of the container.
//
// Returns:
//   - *container.Container: The container as the daemon reports it.
//   - error: The client's error when the inspect fails.
func inspectDetached(
	ctx context.Context,
	client hooks.Client,
	config updateParams.Params,
	containerID container.ContainerID,
) (*container.Container, error) {
	inspectCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), config.DetachedTimeout())
	defer cancel()

	return client.GetContainer(inspectCtx, containerID) //nolint:wrapcheck // The client's error already names the failed inspect.
}

// createsEarly reports whether Watchtower can create a container's
// replacement while the container still runs.
//
// The daemon binds a replacement to the containers its configuration refers
// to when it creates it. A replacement that refers to a container recreated
// before it waits until that container's replacement exists.
//
// Parameters:
//   - c: The container to replace.
//   - containers: The containers in restart order, including the one to replace.
//
// Returns:
//   - bool: True unless the replacement refers to a container recreated
//     before it.
func createsEarly(c *container.Container, containers []*container.Container) bool {
	before := containers[:max(slices.Index(containers, c), 0)]

	return !slices.ContainsFunc(c.CreateConfigTargets(before), (*container.Container).ToRestart)
}

// commitAll removes each container whose replacement took over, in reverse
// restart order. A container that joins another container's network then goes
// before that container, as Podman requires.
//
// Parameters:
//   - log: Session logger.
//   - ctx: The update's context.
//   - containers: The containers in restart order.
//   - stepped: The replacement of each container that stepped aside.
//   - client: Container client for Docker operations.
//   - config: Update options holding the stop timeout.
func commitAll(
	log *zerolog.Logger,
	ctx context.Context,
	containers []*container.Container,
	stepped map[container.ContainerID]*containerReplacement,
	client Client,
	config updateParams.Params,
) {
	for _, c := range slices.Backward(containers) {
		if r, ok := stepped[c.ID()]; ok {
			r.commit(log, ctx, client, config)
		}
	}
}

// recoverSource settles a container an interrupted update left under its
// temporary name.
//
// Parameters:
//   - log: Session logger.
//   - ctx: Context for the lookups.
//   - client: Container client for Docker operations.
//   - c: The container under its temporary name.
//   - name: The container's own name.
//   - config: Update options holding the stop timeout and the no-restart
//     option.
//
// Returns:
//   - removed: True when recovery removed the container because its
//     replacement took over.
//   - changed: True when recovery removed the replacement that had the
//     container's name or tried to give the container its name back.
//
//nolint:nonamedreturns // Same-type returns need names.
func recoverSource(
	log *zerolog.Logger,
	ctx context.Context,
	client Client,
	c *container.Container,
	name string,
	config updateParams.Params,
) (removed, changed bool) {
	clogVal := log.With().
		Str("container", name).
		Str("id", c.ID().ShortID()).
		Logger()
	clog := &clogVal

	holder, err := leftReplacement(ctx, client, c, name)

	// A replacement the update meant to leave stopped took over although it
	// never started. The update leaves every replacement stopped under the
	// no-restart option. It also leaves the replacement of a container that
	// was not running stopped, unless revive-stopped applies to the container
	// and the container had an update of its own. A replacement on the image
	// the container ran was recreated because of another container. A
	// replacement with the wrong image never took over.
	if err == nil && holder != nil && !holder.HasWrongImage() {
		revived := c.IsRevivedWhenStopped(config.ReviveStopped, config.LabelPrecedence) && !holder.RunsImageOf(c)

		if config.NoRestart || (c.StoppedBeforeReplacement() && !revived) {
			err = errNameTaken
		}
	}

	switch {
	case errors.Is(err, errNameTaken) && !c.IsRunning():
		err = client.RemoveStoppedContainer(ctx, c)
		if err != nil {
			clog.Debug().Err(err).Msg("Failed to remove container whose replacement took over")

			return false, false
		}

		clog.Debug().Msg("Removed container whose replacement took over")

		return true, false
	case err != nil:
		clog.Debug().Err(err).Msg("Leaving container under its temporary name")

		return false, false
	}

	// A replacement started since the lookup keeps the name. Recovery then
	// leaves the container alone rather than start a second copy of it.
	if holder != nil {
		err = client.RemoveStoppedContainer(ctx, holder)
		if err != nil {
			clog.Warn().Err(err).Msg(logging.ReplacedNameNotRestored)

			return false, false
		}
	}

	// A container that ran before the update starts before it takes its name
	// back. After a failed start it keeps its temporary name, and the next
	// session tries again.
	if !c.IsRunning() && !c.StoppedBeforeReplacement() {
		startCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), config.DetachedTimeout())
		defer cancel()

		err = client.StartContainerByID(startCtx, c.ID())
		if err != nil {
			clog.Warn().Err(err).Msg(logging.RestoredContainerNotStarted)

			return false, holder != nil
		}
	}

	rename := selfupdate.ResumeRename(c, name)

	err = rename.Rollback(clog, ctx, client, "", config)
	if err != nil {
		clog.Warn().Err(err).Msg(logging.ReplacedNameNotRestored)

		return false, true
	}

	clog.Info().Msg(logging.ReplacedNameRestored)

	return false, true
}

// removeUnplacedReplacement removes a replacement that an interrupted update
// created and never started, while the container it replaces exists.
//
// Recovery keeps a replacement whose container no longer exists or that
// Docker is removing, since it may be the last copy of that container's
// configuration.
//
// Parameters:
//   - log: Session logger.
//   - ctx: Context for the inspect and the removal.
//   - client: Container client for Docker operations.
//   - c: The replacement under its temporary name.
//   - name: The replaced container's own name.
//   - shortID: The replaced container's short ID.
func removeUnplacedReplacement(
	log *zerolog.Logger,
	ctx context.Context,
	client Client,
	c *container.Container,
	name, shortID string,
) {
	clogVal := log.With().
		Str("container", name).
		Str("new_id", c.ID().ShortID()).
		Logger()
	clog := &clogVal

	if !c.IsCreated() {
		clog.Debug().Msg("Leaving a replacement that has started")

		return
	}

	source, err := client.GetContainer(ctx, container.ContainerID(shortID))
	if err != nil {
		clog.Debug().Err(err).Msg("Leaving a replacement whose container cannot be inspected")

		return
	}

	ownName, _ := source.NameBeforeReplacement()

	if source.ID().ShortID() != shortID || ownName != name || source.IsBeingRemoved() {
		clog.Debug().Msg("Leaving a replacement whose container is gone")

		return
	}

	err = client.RemoveStoppedContainer(ctx, c)
	if err != nil {
		clog.Debug().Err(err).Msg("Failed to remove replacement an interrupted update left")

		return
	}

	clog.Debug().Msg("Removed replacement an interrupted update left")
}

// leftReplacement returns the replacement that took the name of a container
// an interrupted update left under its temporary name.
//
// Any container in the created state that has the name counts as the
// replacement. A container in another scope that has the name belongs to
// another Watchtower instance, so recovery leaves both containers alone. A
// container Docker is removing or failed to remove does not count. The old
// container takes the name back in the first session after Docker deletes
// that container.
//
// Parameters:
//   - ctx: Context for the listing.
//   - client: Container client for Docker operations.
//   - c: The container under its temporary name.
//   - name: The container's own name.
//
// Returns:
//   - *container.Container: The replacement that never started, or nil when
//     no container has the name.
//   - error: errNameTaken when a container in another state has the name and
//     errNameInOtherScope when a container in another scope has it. A failed
//     listing returns its own error.
func leftReplacement(
	ctx context.Context,
	client Client,
	c *container.Container,
	name string,
) (*container.Container, error) {
	// An inspect by name falls back to an ID prefix, which fails for a free
	// name of hex characters that more than one ID starts with.
	holders, err := client.ListContainersNamed(ctx, container.NamePattern(name))
	if err != nil {
		return nil, err //nolint:wrapcheck // The client's error already names the failed listing.
	}

	// Container names are unique. A container renamed between the list and
	// its inspect has another name.
	found := slices.IndexFunc(holders, func(holder *container.Container) bool {
		return holder.Name() == name
	})
	if found < 0 {
		return nil, nil //nolint:nilnil // No container has the name.
	}

	holder := holders[found]

	switch {
	case holder.NormalizedScope() != c.NormalizedScope():
		return nil, errNameInOtherScope
	case !holder.IsCreated():
		return nil, errNameTaken
	default:
		// The replacement's image and settings differ from the old
		// container's where the update changed them, so they cannot confirm
		// it.
		return holder, nil
	}
}
