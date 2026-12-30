package restart

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/rs/zerolog"

	cerrdefs "github.com/containerd/errdefs"

	"github.com/nicholas-fedor/watchtower/internal/container"
	"github.com/nicholas-fedor/watchtower/internal/container/hooks"
	"github.com/nicholas-fedor/watchtower/internal/observability/logging"
	"github.com/nicholas-fedor/watchtower/internal/update/cleanup"
	updateParams "github.com/nicholas-fedor/watchtower/internal/update/params"
	"github.com/nicholas-fedor/watchtower/internal/update/selfupdate"
	"github.com/nicholas-fedor/watchtower/internal/update/state"
)

// Client recreates containers. It also covers what the lifecycle hooks and the
// self-update need.
type Client interface {
	hooks.Client
	selfupdate.OrchestratorCreator
	selfupdate.PredecessorClient

	// StopContainer stops the container. The stop waits up to timeout.
	StopContainer(ctx context.Context, target *container.Container, timeout time.Duration) error
	// StopAndRemoveContainer stops the container and removes it. The stop
	// waits up to timeout.
	StopAndRemoveContainer(ctx context.Context, target *container.Container, timeout time.Duration) error
	// RemoveContainer removes the container with force.
	RemoveContainer(ctx context.Context, target *container.Container) error
	// RemoveStoppedContainer removes the container unless it runs. A
	// container already gone counts as removed.
	RemoveStoppedContainer(ctx context.Context, target *container.Container) error
	// CreateContainer creates a container from the target's configuration
	// and gives it the name passed in, without starting it. It returns the
	// new container's ID.
	CreateContainer(ctx context.Context, target *container.Container, name string) (container.ContainerID, error)
	// ListContainersNamed returns the containers whose name matches the
	// pattern, in any state except one the daemon is removing or failed to
	// remove.
	ListContainersNamed(ctx context.Context, pattern string) ([]*container.Container, error)
	// StartContainerByID starts an existing container.
	StartContainerByID(ctx context.Context, containerID container.ContainerID) error
	// WaitForContainerHealthy waits until the container is healthy, for up to
	// timeout. A timeout of zero or less waits without a limit.
	WaitForContainerHealthy(ctx context.Context, containerID container.ContainerID, timeout time.Duration) error
	// SnapshotCopyFiles stores the container's labeled copy files, so they
	// can be written into its replacement.
	SnapshotCopyFiles(ctx context.Context, source *container.Container) error
	// DiscardCopyFiles drops the stored copy files of a container that is not
	// replaced.
	DiscardCopyFiles(containerID container.ContainerID)
}

// Errors for restarting containers.
var (
	// errVerifyConfigFailed indicates a failure to verify container configuration for recreation.
	errVerifyConfigFailed = errors.New("failed to verify container configuration")
	// errSkipUpdate signals that a container update should be skipped due to a specific condition (e.g., EX_TEMPFAIL).
	errSkipUpdate = errors.New(
		"skipping container due to pre-update command exit code 75 (EX_TEMPFAIL)",
	)
	// errContainerGone indicates a container no longer existed when the update tried to stop it.
	errContainerGone = errors.New("container no longer exists")
)

const (
	// defaultHealthCheckTimeout defines the default timeout for waiting for container health checks.
	defaultHealthCheckTimeout = 5 * time.Minute
)

// Run stops and recreates the containers an update session restarts, and
// records in progress each container that it did not replace.
//
// The containers must be in dependency order. With rolling restarts,
// Watchtower stops and recreates each container before the next one.
// Otherwise it marks every stale container for update and stops every
// container in reverse order before it recreates any of them in order.
// Watchtower creates each replacement before its container stops, unless the
// replacement refers to a container recreated before it. A container keeps
// its name until it stops and then steps aside under a temporary name.
// Watchtower removes it after its replacement has started. When a replacement
// fails, Watchtower removes it, and the container takes its name back and
// starts again if it ran before. Docker deletes a running container with the
// AutoRemove option when it stops, so a replacement that fails after that
// stays as the last copy of its configuration.
//
// A container that needs a replaced container still uses the removed
// instance, and so does a container that needs such a container. That covers
// the containers the session replaced before the restart phase and those Run
// has replaced by the time ctx ends. Run finishes the group or rolling span
// that holds such a container on a context that ignores the end of ctx, where
// a timeout still bounds each step. Once ctx ends, Run skips every other
// container it has not stopped yet.
//
// Run records a container the session left untouched on purpose as skipped,
// such as one whose pre-update hook asked to skip it, and any other failure
// as failed. It adds the old images of replaced containers to
// cleanupImageInfos.
//
// Parameters:
//   - log: Session logger.
//   - ctx: Context for cancellation and timeouts.
//   - containers: Containers to restart, in dependency order.
//   - replaced: Containers the session replaced or started again before the
//     restart phase, such as through a Compose apply.
//   - client: Container client for Docker operations.
//   - config: Update options controlling restart behavior.
//   - cleanupImageInfos: Images to remove after the session, extended with the
//     old images of replaced containers.
//   - progress: Session progress to update.
//
// Returns:
//   - error: Wraps the error of ctx when its end left a container unreplaced.
func Run(
	log *zerolog.Logger,
	ctx context.Context,
	containers, replaced []*container.Container,
	client Client,
	config updateParams.Params,
	cleanupImageInfos *[]cleanup.RemovedImageInfo,
	progress *state.Progress,
) error {
	// Each restart loop adds the containers that need a replacement it
	// started, as soon as that replacement runs.
	repairs := needingReplaced(containers, replaced)

	// The session already replaced these containers, so no restart adds their old
	// images. One that only started again still uses its image, which the cleanup
	// then leaves alone.
	for _, c := range replaced {
		cleanup.AddImage(cleanupImageInfos, c.ImageID(), c.ScannedImageName(), c.Name(), c.ID())
	}

	if config.RollingRestart {
		failed := performRollingRestart(
			log,
			ctx,
			containers,
			repairs,
			client,
			config,
			cleanupImageInfos,
			progress,
		)
		recordRestartOutcomes(log, progress, containers, failed, config)

		return endedEarly(ctx, failed)
	}

	for _, c := range containers {
		if c.IsStale() {
			progress.MarkForUpdate(log, c.ID())
		}
	}

	failedStop, stepped := stopContainersInReversedOrder(
		log,
		ctx,
		containers,
		repairs,
		client,
		config,
	)
	recordRestartOutcomes(log, progress, containers, failedStop, config)

	failedStart := restartContainersInSortedOrder(
		log,
		ctx,
		containers,
		repairs,
		client,
		config,
		stepped,
		cleanupImageInfos,
		progress,
	)
	recordRestartOutcomes(log, progress, containers, failedStart, config)

	commitAll(log, ctx, containers, stepped, client, config)

	return endedEarly(ctx, failedStop, failedStart)
}

// endedEarly returns an error when the end of ctx left a container unreplaced.
//
// That covers a container the restart skipped and one with a step the end
// interrupted. A container that failed at its own time limit doesn't count.
//
// Parameters:
//   - ctx: The update's context.
//   - outcomes: The errors of the containers that each phase did not stop or
//     restart.
//
// Returns:
//   - error: Wraps the error of ctx, nil when its end didn't affect any
//     container.
func endedEarly(ctx context.Context, outcomes ...map[container.ContainerID]error) error {
	if ctx.Err() == nil {
		return nil
	}

	for _, phase := range outcomes {
		for _, err := range phase {
			if _, ended := errors.AsType[endedError](err); ended {
				return fmt.Errorf("restarts ended early: %w", ctx.Err())
			}
		}
	}

	return nil
}

// performRollingRestart updates containers with rolling restarts.
//
// It processes containers sequentially in forward order, stopping and restarting each as needed,
// collecting cleaned image info for stale containers only to ensure proper cleanup.
// Watchtower stops and recreates each container together with the rest of
// its span. A span also takes in the later containers that need one of its
// containers, with the containers placed between them. It stops the way a
// restart that isn't rolling does, each container before the containers it
// needs. Watchtower removes the old containers of a span after every
// replacement in the span has started and finished its health wait. A
// canceled update leaves each member of a span either replaced or untouched.
// Once the context ends, it finishes a span with a container that needs a
// replaced container and skips the others.
//
// Parameters:
//   - ctx: Context for cancellation and timeouts.
//   - containers: List of containers to update or restart.
//   - repairs: IDs of the containers that need a replaced container. It
//     receives those that need a replacement started here once it runs.
//   - client: Container client for Docker operations.
//   - config: Update options controlling restart behavior.
//   - cleanupImageInfos: Pointer to slice to collect cleaned image info for deferred cleanup.
//   - progress: Progress tracker to update with new container IDs.
//
// Returns:
//   - map[container.ContainerID]error: Map of container IDs to errors for failed updates.
func performRollingRestart(
	log *zerolog.Logger,
	ctx context.Context,
	containers []*container.Container,
	repairs map[container.ContainerID]struct{},
	client Client,
	config updateParams.Params,
	cleanupImageInfos *[]cleanup.RemovedImageInfo,
	progress *state.Progress,
) map[container.ContainerID]error {
	failed := make(map[container.ContainerID]error, len(containers))

	containerNames := make([]string, len(containers))
	for i, c := range containers {
		containerNames[i] = c.Name()
	}

	log.Debug().
		Strs("processing_order", containerNames).
		Msg("Starting performRollingRestart")

	spans := rollingSpans(containers)

	var restarted []*container.Container

	// Process containers in forward order to respect dependency chains.
	for _, span := range spans {
		spanCtx, proceed := groupContext(ctx, span, repairs)
		if !proceed {
			for _, untouched := range span {
				log.Info().
					Str("container", untouched.Name()).
					Str("image", untouched.ImageName()).
					Str("container_id", untouched.ID().ShortID()).
					Msg("Skipped container restart due to context cancellation")
				failed[untouched.ID()] = skipped(markEnded(ctx, fmt.Errorf("restart skipped: %w", ctx.Err())))
			}

			continue
		}

		for _, c := range span {
			if c.IsStale() && progress != nil {
				progress.MarkForUpdate(log, c.ID())
			}
		}

		// The spans before this one are recreated already, so none can hold
		// a container this span's create configs name.
		spanFailed, stepped := stopContainersInReversedOrder(log, spanCtx, span, repairs, client, config)
		maps.Copy(failed, spanFailed)

		for _, c := range span {
			replacement, wasStopped := stepped[c.ID()]
			if !c.ToRestart() || !shouldRecreate(c, wasStopped, containers, restarted) {
				continue
			}

			// The update can end after the span began. Watchtower's own
			// container never stopped, so its self-update doesn't start then.
			if !wasStopped && spanCtx.Err() != nil {
				skipCanceled(log, spanCtx, []*container.Container{c}, failed, stepped)

				continue
			}

			err := replaceContainer(log, spanCtx, c, replacement, client, config, cleanupImageInfos, progress)
			if replacementRuns(c, config, err) {
				c.SetLeftStopped(false)

				restarted = append(restarted, c)
				maps.Copy(repairs, needingReplaced(containers, []*container.Container{c}))
			}

			if err != nil {
				failed[c.ID()] = err
			}
		}

		commitAll(log, spanCtx, span, stepped, client, config)
	}

	return failed
}

// replaceContainer recreates and starts one container of a rolling restart,
// then waits for it to become healthy.
//
// When its replacement fails and Watchtower recreates it against the
// replacement of a container it needs, the rolling restart waits for the
// recreated container in the same way.
//
// Parameters:
//   - log: Process logger.
//   - ctx: Context for cancellation and timeouts.
//   - c: Container to replace, already stopped unless it is Watchtower's own.
//   - replacement: The container's replacement, nil for Watchtower's own container.
//   - client: Container client for Docker operations.
//   - config: Update options controlling restart behavior.
//   - cleanupImageInfos: Collects the image of an updated container for cleanup.
//   - progress: Progress tracker to update with new container IDs.
//
// Returns:
//   - error: Non-nil when the container's update failed, also when
//     Watchtower recreated the container against the replacement of a
//     container it needs.
func replaceContainer(
	log *zerolog.Logger,
	ctx context.Context,
	c *container.Container,
	replacement *containerReplacement,
	client Client,
	config updateParams.Params,
	cleanupImageInfos *[]cleanup.RemovedImageInfo,
	progress *state.Progress,
) error {
	fields := map[string]any{
		"container": c.Name(),
		"image":     c.ImageName(),
	}

	log.Debug().
		Fields(fields).
		Msg("Processing container for rolling restart")

	newContainerID, renamed, err := restartStaleContainer(log,
		ctx,
		c,
		replacement,
		client,
		config,
	)

	switch {
	case err == nil:
		recordReplacement(log, c, newContainerID, renamed, cleanupImageInfos, progress)
	case errors.Is(err, errRebound):
		newContainerID = replacement.newID
	default:
		return err
	}

	// Wait for the container to become healthy if it has a health check.
	// An ephemeral self-update returns no container ID, because the
	// orchestrator creates the new container later. Docker doesn't check the
	// health of a replacement left stopped.
	if newContainerID != "" && replacementStarts(c, config) {
		waitErr := client.WaitForContainerHealthy(
			ctx,
			newContainerID,
			defaultHealthCheckTimeout,
		)
		if waitErr != nil {
			log.Warn().
				Err(waitErr).
				Fields(fields).
				Msg("Failed to wait for container to become healthy")

			// Don't fail the update, just log the warning
		}
	}

	return err
}

// recordReplacement records a container's replacement in progress and adds
// the old image of an updated container to the images to remove.
//
// A Watchtower container left under its old name keeps its image, because the
// new instance removes that container and its image itself.
//
// Parameters:
//   - log: Session logger.
//   - c: The container that was replaced.
//   - newContainerID: ID of the replacement, empty after an ephemeral
//     self-update handoff.
//   - renamed: Whether c is a Watchtower container left under its old name.
//   - cleanupImageInfos: Images to remove after the session.
//   - progress: Session progress, nil to record nothing.
func recordReplacement(
	log *zerolog.Logger,
	c *container.Container,
	newContainerID container.ContainerID,
	renamed bool,
	cleanupImageInfos *[]cleanup.RemovedImageInfo,
	progress *state.Progress,
) {
	if progress != nil {
		progress.RecordRestart(log, c, newContainerID)
	}

	log.Debug().
		Str("container", c.Name()).
		Str("image", c.ImageName()).
		Msg("Restarted container")

	if c.IsStale() && !renamed {
		cleanup.AddImage(cleanupImageInfos, c.ImageID(), c.ScannedImageName(), c.Name(), c.ID())
	}
}

// stopContainersInReversedOrder stops containers in reverse order.
//
// It stops each container, tracking the stopped containers and errors, to prepare for restarts while
// respecting dependency order. Each stopped container steps aside for its
// replacement. A container followed by the rebound containers that join its
// network namespace gets its replacement before they stop, which leaves them
// in place when that replacement fails. A container whose host config refers
// to a container earlier in the list stops after its rebound containers
// instead. When a container that Watchtower could not stop still needs a
// member of a group, Watchtower leaves the group untouched. Its first
// container fails and Watchtower skips the rest. Once ctx ends, it skips each
// group without a repair.
//
// Parameters:
//   - ctx: Context for cancellation and timeouts.
//   - containers: List of containers to stop.
//   - repairs: IDs of the containers that need a replaced container.
//   - client: Container client for Docker operations.
//   - config: Update options specifying stop timeout and other behaviors.
//
// Returns:
//   - map[container.ContainerID]error: Map of container IDs to errors for failed stops.
//   - map[container.ContainerID]*containerReplacement: The replacement of each
//     container that stopped and stepped aside.
func stopContainersInReversedOrder(
	log *zerolog.Logger,
	ctx context.Context,
	containers []*container.Container,
	repairs map[container.ContainerID]struct{},
	client Client,
	config updateParams.Params,
) (map[container.ContainerID]error, map[container.ContainerID]*containerReplacement) {
	failed := make(map[container.ContainerID]error, len(containers))
	stepped := make(map[container.ContainerID]*containerReplacement, len(containers))

	groups := networkGroups(containers)

	// Stop containers in reverse order to avoid breaking dependencies. The
	// groups are contiguous, so the containers before a group end where it
	// starts.
	start := len(containers)

	for _, group := range slices.Backward(groups) {
		start -= len(group)

		groupCtx, proceed := groupContext(ctx, group, repairs)
		if !proceed {
			skipCanceled(log, ctx, group, failed, stepped)

			continue
		}

		// A container after the group that Watchtower could not stop still
		// needs a member. Replacing that member would leave it bound to the
		// removed copy. Watchtower leaves the group unchanged, and its head
		// keeps the containers it needs in place too.
		later := containers[start+len(group):]

		held := slices.IndexFunc(later, func(c *container.Container) bool {
			return holdsMember(group, c, failed[c.ID()])
		})
		if held >= 0 {
			heldBy(group, later[held], failed[later[held].ID()], failed, stepped)

			continue
		}

		stopGroup(log, groupCtx, group, containers, client, config, failed, stepped)
	}

	return failed, stepped
}

// recordRestartOutcomes records each container whose stop or restart did not succeed.
//
// A container the update deliberately left untouched is recorded as skipped
// and any other as failed. A container that failed in an earlier phase stays
// failed when a later phase skips it. Each failure is logged once at error
// level with the container, its image and the error. That line is the
// failure's only report to notifications. It is "Could not update container"
// for a container the update recreates. A rebound container, monitored or
// not, logs "Could not reconnect container to a recreated container" instead.
//
// Parameters:
//   - log: Process logger.
//   - progress: Session progress to update.
//   - containers: The containers being restarted, which name the failures.
//   - outcomes: The error of each container that was not stopped or restarted.
//   - config: Update options, read for the status of a rebound container the
//     session does not hold.
func recordRestartOutcomes(
	log *zerolog.Logger,
	progress *state.Progress,
	containers []*container.Container,
	outcomes map[container.ContainerID]error,
	config updateParams.Params,
) {
	byID := make(map[container.ContainerID]*container.Container, len(containers))
	for _, c := range containers {
		byID[c.ID()] = c
	}

	failed := make(map[container.ContainerID]error, len(outcomes))
	skips := make(map[container.ContainerID]error)
	rebound := make(map[container.ContainerID]*container.Container)

	for containerID, err := range outcomes {
		if isSkip(err) {
			skips[containerID] = err

			continue
		}

		failed[containerID] = err

		c, ok := byID[containerID]
		if !ok || !c.IsRebinding() {
			continue
		}

		rebound[containerID] = c

		// A failed rebound container that the session does not hold, such
		// as an unmonitored one, is added so that the report, the metrics
		// and every notification count it.
		if progress.StatusOf(containerID) == nil {
			progress.AddFailed(log, c, err, config)
		}
	}

	progress.UpdateSkipped(log, skips)
	progress.UpdateFailed(log, failed)

	// The restart steps log their own failures at debug. This line reports
	// each failure, in container ID order so notifications list them the same
	// way every time.
	for _, containerID := range slices.Sorted(maps.Keys(failed)) {
		if c, ok := rebound[containerID]; ok {
			log.Error().
				Err(failed[containerID]).
				Str("container", c.Name()).
				Str("image", c.ImageName()).
				Str("network_container", c.NetworkContainer()).
				Msg(logging.ContainerRebindFailed)

			continue
		}

		status, ok := (*progress)[containerID]
		if !ok {
			continue
		}

		log.Error().
			Err(failed[containerID]).
			Str("container", status.Name()).
			Str("image", status.ImageName()).
			Msg(logging.ContainerUpdateFailed)
	}
}

// stopStaleContainer stops a container marked for restart and puts it aside
// for its replacement.
//
// Watchtower skips a container that no longer exists rather than recreate it
// from the scan's inspect data. Before a container that Docker deletes on
// stop steps aside, Watchtower removes the containers that stepped aside
// while they join it.
//
// Parameters:
//   - log: Logger for stop diagnostics.
//   - ctx: Context for cancellation and timeouts.
//   - c: Container to stop.
//   - containers: The containers in restart order, including the one to stop.
//   - client: Container client for Docker operations.
//   - config: Update options specifying stop timeout and lifecycle hooks.
//   - stepped: The replacement of each container that stepped aside before
//     this one.
//
// Returns:
//   - *containerReplacement: The container's replacement once it stepped
//     aside.
//   - error: Nil on success. A failed step returns its error, which counts as
//     a skip when the pre-update hook skips the container or it no longer
//     exists.
func stopStaleContainer(
	log *zerolog.Logger,
	ctx context.Context,
	c *container.Container,
	containers []*container.Container,
	client Client,
	config updateParams.Params,
	stepped map[container.ContainerID]*containerReplacement,
) (*containerReplacement, error) {
	replacement, err := prepareReplacement(log, ctx, c, containers, client, config, stepped)
	if err != nil {
		return nil, err
	}

	clogVal := log.With().Str("container", c.Name()).Str("image", c.ImageName()).Logger()

	err = replacement.stepAside(&clogVal, ctx, client, config)
	if err != nil {
		return nil, err
	}

	return replacement, nil
}

// prepareReplacement readies a container marked for restart for its
// replacement while it still runs.
//
// With lifecycle hooks on, the pre-update hook runs first and can skip the
// container. Watchtower then creates the replacement while the container
// still runs, unless the replacement refers to a container recreated before
// this one. A failed create leaves the container untouched.
//
// Parameters:
//   - log: Logger for stop diagnostics.
//   - ctx: Context for cancellation and timeouts.
//   - c: Container to replace.
//   - containers: The containers in restart order, including the one to replace.
//   - client: Container client for Docker operations.
//   - config: Update options specifying lifecycle hooks.
//   - stepped: The replacement of each container that steps aside in the same
//     stop phase.
//
// Returns:
//   - *containerReplacement: The container's replacement, created when it
//     does not wait for another container's replacement.
//   - error: Nil on success. A failed step returns its error, which counts as
//     a skip when the pre-update hook skips the container.
func prepareReplacement(
	log *zerolog.Logger,
	ctx context.Context,
	c *container.Container,
	containers []*container.Container,
	client Client,
	config updateParams.Params,
	stepped map[container.ContainerID]*containerReplacement,
) (*containerReplacement, error) {
	clogVal := log.With().Str("container", c.Name()).Str("image", c.ImageName()).Logger()
	clog := &clogVal

	clog.Debug().Msg("Stopping container for restart")

	err := prepareStop(log, ctx, c, client, config)
	if err != nil {
		return nil, err
	}

	replacement := newContainerReplacement(c, containers, stepped)

	if createsEarly(c, containers) {
		err = replacement.create(clog, ctx, client, config, c.ReplacementName())
		if err != nil {
			return nil, err
		}
	}

	return replacement, nil
}

// prepareStop readies a container to be stopped and recreated.
//
// It checks that the container can be recreated and runs its pre-update hook.
// It then stores the container's copy files.
//
// Parameters:
//   - log: Session logger.
//   - ctx: Context for cancellation and timeouts.
//   - c: Container to stop.
//   - client: Container client for Docker operations.
//   - config: Update options specifying lifecycle hooks.
//
// Returns:
//   - error: A skip when the pre-update hook skips the container, another
//     error when a step fails, and nil otherwise.
func prepareStop(
	log *zerolog.Logger,
	ctx context.Context,
	c *container.Container,
	client Client,
	config updateParams.Params,
) error {
	fields := map[string]any{
		"container": c.Name(),
		"image":     c.ImageName(),
	}

	// Verify configuration for linked and rebound containers to ensure restart compatibility.
	if c.RestartsForAnother() {
		err := c.VerifyConfiguration()
		if err != nil {
			log.Debug().
				Err(err).
				Fields(fields).
				Msg("Failed to verify container configuration")

			return fmt.Errorf("%w: %w", errVerifyConfigFailed, err)
		}
	}

	// Execute pre-update lifecycle hooks if enabled, checking for skip conditions.
	if runsUpdateHooks(c, config) {
		// A hook without a time limit on a context without an end, such as a
		// repair's, gets the bound of the post-update hook. That bound is the
		// longer of 5 minutes and the stop timeout plus 30 seconds.
		skipUpdate, err := hooks.ExecutePreUpdateCommand(log,
			ctx,
			client,
			c,
			config.LifecycleUID,
			config.LifecycleGID,
			config.CreateStartTimeout(),
		)
		if err != nil {
			log.Debug().
				Err(err).
				Fields(fields).
				Msg("Pre-update command execution failed")

			return markEnded(ctx, err)
		}

		if skipUpdate {
			log.Debug().
				Fields(fields).
				Msg("Skipping container due to pre-update exit code 75")

			return skipped(errSkipUpdate)
		}
	}

	// The snapshot gets the stop timeout plus 30 seconds, since a repair runs
	// it on a context that never ends.
	snapshotCtx, cancelSnapshot := context.WithTimeout(ctx, config.DetachedTimeout())
	err := client.SnapshotCopyFiles(snapshotCtx, c)

	cancelSnapshot()

	if err != nil {
		log.Debug().
			Err(err).
			Fields(fields).
			Msg("Failed to snapshot copy-file paths")

		return markEnded(ctx, fmt.Errorf("snapshot copy-file paths: %w", err))
	}

	return nil
}

// abandonStop handles a step that failed before a container stepped aside.
//
// Nothing recreates the container, so its stored copy files are dropped. A
// container the daemon no longer has was removed after the scan and is
// skipped, since recreating it from the scan's inspect data would bring back
// a removed container.
//
// Parameters:
//   - log: Logger with fields for the container.
//   - client: Container client for Docker operations.
//   - c: The container whose step failed.
//   - err: The client's error.
//   - failure: The debug message for any failure other than a missing
//     container.
//
// Returns:
//   - error: A skip when c no longer exists, err otherwise.
func abandonStop(log *zerolog.Logger, client Client, c *container.Container, err error, failure string) error {
	client.DiscardCopyFiles(c.ID())

	event := log.Debug().Err(err)

	if cerrdefs.IsNotFound(err) {
		event.Msg("Container no longer exists, skipping it")

		return skipped(fmt.Errorf("%w: %w", errContainerGone, err))
	}

	event.Msg(failure)

	return err
}

// restartContainersInSortedOrder restarts stopped containers.
//
// It restarts containers in dependency order, collecting cleaned image info
// for stale containers that were not renamed during a self-update, and
// tracking any restart failures. Once ctx ends, it skips Watchtower's
// self-update, unless Watchtower's container needs a replaced container.
//
// Parameters:
//   - ctx: Context for cancellation and timeouts.
//   - containers: List of containers to restart.
//   - repairs: IDs of the containers that need a replaced container. It
//     receives those that need a replacement started here once it runs.
//   - client: Container client for Docker operations.
//   - config: Update options controlling restart behavior.
//   - stepped: The replacement of each container that stopped and stepped
//     aside.
//   - cleanupImageInfos: Pointer to slice to collect cleaned image info for deferred cleanup.
//   - progress: Progress tracker to update with new container IDs.
//
// Returns:
//   - map[container.ContainerID]error: Map of container IDs to errors for failed restarts.
func restartContainersInSortedOrder(
	log *zerolog.Logger,
	ctx context.Context,
	containers []*container.Container,
	repairs map[container.ContainerID]struct{},
	client Client,
	config updateParams.Params,
	stepped map[container.ContainerID]*containerReplacement,
	cleanupImageInfos *[]cleanup.RemovedImageInfo,
	progress *state.Progress,
) map[container.ContainerID]error {
	failed := make(map[container.ContainerID]error, len(containers))

	var restarted []*container.Container

	// Restart containers in sorted order to respect dependency chains.
	for i := range containers {
		c := containers[i]

		if !c.ToRestart() {
			continue
		}

		replacement, wasStopped := stepped[c.ID()]
		if !wasStopped && !config.AllowsRecreate(c) {
			continue
		}

		// The stop phase has recorded why any other container didn't stop.
		if !shouldRecreate(c, wasStopped, containers, restarted) {
			continue
		}

		// The end of the update must not leave a stopped container without its
		// replacement. Watchtower's own container never stopped, so it keeps
		// running instead.
		_, proceed := groupContext(ctx, []*container.Container{c}, repairs)
		if !proceed && !wasStopped {
			skipCanceled(log, ctx, []*container.Container{c}, failed, stepped)

			continue
		}

		if !proceed {
			log.Info().
				Str("container", c.Name()).
				Str("image", c.ImageName()).
				Str("container_id", c.ID().ShortID()).
				Msg("Parent context canceled. Continuing restart of stopped container")
		}

		// Each step of the restart ignores the end of ctx.
		newContainerID, renamed, err := restartStaleContainer(log, ctx, c, replacement, client, config)
		if replacementRuns(c, config, err) {
			c.SetLeftStopped(false)

			restarted = append(restarted, c)
			maps.Copy(repairs, needingReplaced(containers, []*container.Container{c}))
		}

		if err != nil {
			failed[c.ID()] = err

			continue
		}

		recordReplacement(log, c, newContainerID, renamed, cleanupImageInfos, progress)
	}

	return failed
}

// restartStaleContainer restarts a stale container.
//
// It renames Watchtower containers if applicable, starts a new container,
// and runs post-update hooks. Watchtower undoes a failed replacement of any
// other container. That container takes its name back and starts again if it
// ran before the update.
//
// Parameters:
//   - ctx: Context for cancellation and timeouts.
//   - sourceContainer: Container to restart.
//   - replacement: The replacement of sourceContainer, which stepped aside for it.
//     Watchtower's own container keeps running and has none.
//   - client: Container client for Docker operations.
//   - config: Update options controlling restart and lifecycle hooks.
//
// Returns:
//   - container.ContainerID: ID of the new container, or empty when a step fails or the ephemeral
//     orchestrator takes over.
//   - bool: True if the Watchtower container is left under its "watchtower-old-" name, false otherwise.
//   - error: Non-nil if restart fails, nil on success.
func restartStaleContainer(
	log *zerolog.Logger,
	ctx context.Context,
	sourceContainer *container.Container,
	replacement *containerReplacement,
	client Client,
	config updateParams.Params,
) (container.ContainerID, bool, error) {
	fields := map[string]any{
		"container": sourceContainer.Name(),
		"image":     sourceContainer.ImageName(),
	}

	if sourceContainer.IsWatchtower() {
		return replaceWatchtower(log, ctx, sourceContainer, client, config, fields)
	}

	clogVal := log.With().Fields(fields).Logger()
	clog := &clogVal

	// The create waits until now unless the replacement already exists from
	// before the source container stopped.
	if replacement.newID == "" {
		err := replacement.create(clog, ctx, client, config, sourceContainer.Name())
		if err != nil {
			return "", false, replacement.restore(clog, ctx, client, config, err)
		}
	}

	if replacementStarts(sourceContainer, config) {
		// The start and the post-update hook run on a detached context and
		// finish even when a stop signal cancels the update.
		detachedCtx, cancelDetached := context.WithTimeout(context.WithoutCancel(ctx), config.CreateStartTimeout())
		defer cancelDetached()

		err := startReplacement(log, detachedCtx, client, sourceContainer, replacement.newID, config, fields)
		if err != nil {
			return "", false, replacement.restore(clog, ctx, client, config, err)
		}
	}

	return replacement.newID, false, nil
}

// replaceWatchtower replaces Watchtower's own container, which keeps running
// while its replacement starts.
//
// Its self-update hands over to an orchestrator or frees the container's name
// for the replacement, whatever the no-restart configuration option says. It
// runs to its end even when ctx ends. The caller decides whether it starts.
//
// Parameters:
//   - log: Process logger.
//   - ctx: The update's context. Its values carry over to each step.
//   - sourceContainer: Watchtower's own container.
//   - client: Container client for Docker operations.
//   - config: Update options controlling restart and lifecycle hooks.
//   - fields: Log fields that name the container and image.
//
// Returns:
//   - container.ContainerID: ID of the new container, or empty when a step fails or the ephemeral
//     orchestrator takes over.
//   - bool: True when the Watchtower container keeps its "watchtower-old-" name, false otherwise.
//   - error: Non-nil if the self-update fails, nil on success.
func replaceWatchtower(
	log *zerolog.Logger,
	ctx context.Context,
	sourceContainer *container.Container,
	client Client,
	config updateParams.Params,
	fields map[string]any,
) (container.ContainerID, bool, error) {
	// The opt-in ephemeral self-update hands the replacement to a short-lived
	// orchestrator container. StartOrchestrator returns once the orchestrator
	// has started, and the orchestrator then stops this process and replaces
	// its container.
	if config.EphemeralSelfUpdate {
		log.Debug().
			Fields(fields).
			Msg("Using ephemeral self-update")

		_, renamed, err := selfupdate.StartOrchestrator(log,
			ctx,
			client,
			sourceContainer,
			config,
		)
		if err != nil {
			return "", false, err //nolint:wrapcheck // The orchestrator's error already names the step that failed.
		}

		// The health check and the post-update hook need the new container's
		// ID, which this process never learns before the orchestrator stops
		// it. The new Watchtower instance handles its own lifecycle.
		return "", renamed, nil
	}

	predecessor, err := selfupdate.NewPredecessor(log, ctx, client, sourceContainer, config)
	if err != nil {
		return "", false, err //nolint:wrapcheck // The client's error already names the failed rename.
	}

	// The create and the start run on a detached context and finish even when
	// a stop signal cancels the update.
	detachedCtx, cancelDetached := context.WithTimeout(context.WithoutCancel(ctx), config.CreateStartTimeout())
	defer cancelDetached()

	newContainerID, err := client.CreateContainer(detachedCtx, sourceContainer, sourceContainer.Name())
	if err != nil {
		log.Debug().
			Err(err).
			Fields(fields).
			Msg("Failed to create container")

		err = predecessor.Abort(ctx, client, "", config, err)

		return "", predecessor.HasOldName(), err
	}

	if replacementStarts(sourceContainer, config) {
		err := startReplacement(log, detachedCtx, client, sourceContainer, newContainerID, config, fields)
		if err != nil {
			// A Watchtower container renamed for this self-update still runs
			// this process, and it takes its original name back.
			err = predecessor.Abort(ctx, client, newContainerID, config, err)

			return "", predecessor.HasOldName(), err
		}
	}

	predecessor.Retire(ctx, client, config)

	return newContainerID, predecessor.HasOldName(), nil
}

// shouldRecreate reports whether the restart phase should recreate a container.
//
// A container that stepped aside in the stop phase needs recreating. So does
// Watchtower's own container, which the stop phase leaves running for its
// self-update to replace. A rebound Watchtower container that needs a
// container in the restart list should wait until that container's
// replacement runs. One that needs a container Compose already recreated
// should not.
//
// Parameters:
//   - c: A container marked for restart.
//   - wasStopped: Whether the container stepped aside in the stop phase.
//   - containers: The containers being restarted.
//   - restarted: The containers whose replacement the restart phase has
//     started so far.
//
// Returns:
//   - bool: True when the restart phase should recreate the container.
func shouldRecreate(c *container.Container, wasStopped bool, containers, restarted []*container.Container) bool {
	if wasStopped {
		return true
	}

	if !c.IsWatchtower() {
		return false
	}

	if !c.IsRebinding() {
		return true
	}

	// The self-update of a rebound Watchtower container whose network
	// container or link target did not restart would bind to the old
	// container or fail to find it.
	return slices.ContainsFunc(restarted, c.NeedsRunning) || !slices.ContainsFunc(containers, c.NeedsRunning)
}

// replacementRuns reports whether a container the restart phase recreated
// still runs afterward.
//
// When the replacement of a container fails after the replacement of a
// container it needs took over, Watchtower recreates it against that
// replacement. The recreated container runs although the update failed,
// so the containers that join it follow it as they follow a replacement that
// started.
//
// Parameters:
//   - c: The container the restart phase recreated.
//   - config: Update options controlling restart behavior.
//   - err: The error the recreation returned.
//
// Returns:
//   - bool: True when the replacement or its recreation started.
func replacementRuns(c *container.Container, config updateParams.Params, err error) bool {
	return (err == nil || errors.Is(err, errRebound)) && replacementStarts(c, config)
}

// runsUpdateHooks reports whether a container's pre- and post-update hooks
// run.
//
// Watchtower recreates a rebound container against a container it needs
// without changing it, so its hooks do not run. A container linked to a
// restarting one runs them, since a container it depends on changed.
//
// Parameters:
//   - c: The container being restarted.
//   - config: Update options controlling lifecycle hooks.
//
// Returns:
//   - bool: True when lifecycle hooks are enabled and c is not rebound.
func runsUpdateHooks(c *container.Container, config updateParams.Params) bool {
	return config.LifecycleHooks && !c.IsRebinding()
}

// replacementStarts reports whether a container's replacement is started.
//
// A replacement starts when its container was running, when an earlier session
// left the container stopped, or when the revive-stopped configuration option
// or label applies to the container. A container recreated because of another
// container keeps its state, since revive-stopped applies to containers with an
// update of their own. The no-restart configuration option leaves every
// replacement stopped except Watchtower's own.
//
// Parameters:
//   - c: The container the replacement is created from.
//   - config: Update options controlling restart behavior.
//
// Returns:
//   - bool: True when the replacement is started.
func replacementStarts(c *container.Container, config updateParams.Params) bool {
	if config.NoRestart && !c.IsWatchtower() {
		return false
	}

	return c.IsRunning() || c.IsLeftStopped() ||
		(!c.RestartsForAnother() && c.IsRevivedWhenStopped(config.ReviveStopped, config.LabelPrecedence))
}

// startReplacement starts the replacement container and runs its post-update
// hook.
//
// Parameters:
//   - log: Process logger.
//   - detachedCtx: Context for the start and the post-update hook, which
//     survives the update's cancellation.
//   - client: Container client for Docker operations.
//   - sourceContainer: The container the replacement was created from.
//   - newContainerID: ID of the replacement.
//   - config: Update options controlling lifecycle hooks.
//   - fields: Log fields that name the container and image.
//
// Returns:
//   - error: The client's error when the start fails.
func startReplacement(
	log *zerolog.Logger,
	detachedCtx context.Context,
	client Client,
	sourceContainer *container.Container,
	newContainerID container.ContainerID,
	config updateParams.Params,
	fields map[string]any,
) error {
	log.Debug().
		Fields(fields).
		Msg("Starting container with updated configuration")

	err := client.StartContainerByID(detachedCtx, newContainerID)
	if err != nil {
		log.Debug().
			Err(err).
			Fields(fields).
			Msg("Failed to start container")

		return err //nolint:wrapcheck // The client's error already names the failed start.
	}

	log.Info().
		Fields(fields).
		Str("new_id", newContainerID.ShortID()).
		Msg(logging.StartedNewContainer)

	// Run post-update lifecycle hooks for restarting containers if enabled.
	if sourceContainer.ToRestart() && runsUpdateHooks(sourceContainer, config) {
		log.Debug().
			Fields(fields).
			Msg("Executing post-update command")
		hooks.ExecutePostUpdateCommand(log,
			detachedCtx,
			client,
			newContainerID,
			config.LifecycleUID,
			config.LifecycleGID,
		)
	}

	return nil
}
