package selfupdate

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strconv"
	"time"

	"github.com/rs/zerolog"

	cerrdefs "github.com/containerd/errdefs"

	"github.com/nicholas-fedor/watchtower/internal/container"
	"github.com/nicholas-fedor/watchtower/internal/container/ephemeral"
	containerImage "github.com/nicholas-fedor/watchtower/internal/container/image"
	"github.com/nicholas-fedor/watchtower/internal/container/labels"
	"github.com/nicholas-fedor/watchtower/internal/container/provenance"
	"github.com/nicholas-fedor/watchtower/internal/observability/logging"
	updateParams "github.com/nicholas-fedor/watchtower/internal/update/params"
)

// OrchestratorCreator starts the container that carries out a self-update.
type OrchestratorCreator interface {
	// CreateEphemeralOrchestrator creates and starts a short-lived container
	// that replaces the source container with one running the new image.
	CreateEphemeralOrchestrator(
		ctx context.Context,
		sourceContainer *container.Container,
		containerChain string,
		cleanup bool,
	) (container.ContainerID, error)
}

// OrchestratorWaitClient finds the orchestrator of a self-update that has
// started and removes a stuck one.
type OrchestratorWaitClient interface {
	// ListLabeledContainers returns the containers whose label is set to
	// "true", stopped or not, except those being removed or left dead.
	ListLabeledContainers(ctx context.Context, label string) ([]*container.Container, error)
	// RemoveContainer removes the container with force. A container already
	// gone counts as removed.
	RemoveContainer(ctx context.Context, target *container.Container) error
}

// HandoffClient replaces the old Watchtower container with its successor.
type HandoffClient interface {
	RollbackClient
	RetireClient

	// StopContainer stops the container. The stop waits up to timeout.
	StopContainer(ctx context.Context, target *container.Container, timeout time.Duration) error
	// CreateContainer creates a container from the target's configuration
	// under the name passed in, without starting it, and returns the new
	// container's ID.
	CreateContainer(ctx context.Context, target *container.Container, name string) (container.ContainerID, error)
	// StartContainerByID starts an existing container.
	StartContainerByID(ctx context.Context, containerID container.ContainerID) error
	// RemoveContainer removes the container.
	RemoveContainer(ctx context.Context, target *container.Container) error
	// RemoveImageByID removes the image, unless a container or a tag that
	// Watchtower doesn't manage keeps it. The names are the image names of the
	// containers that used it.
	RemoveImageByID(ctx context.Context, imageID container.ImageID, imageNames []string) error
}

// orchestratorEnv holds what the old Watchtower passes to its orchestrator
// through the environment.
type orchestratorEnv struct {
	// oldID is the old container's full ID.
	oldID string
	// newImage is the image reference the replacement is created from.
	newImage string
	// newImageID is the ID of the exact image the replacement must run, empty
	// when it runs the one newImage refers to.
	newImageID container.ImageID
	// gitCommit is the commit for the Git labels of a replacement that runs a
	// new image, empty when it gets none.
	gitCommit string
	// gitTag is the Git tag of gitCommit, empty when it has none.
	gitTag string
	// originalName is the name the replacement takes over.
	originalName string
	// networkContainer is the name or ID of the container whose network
	// namespace the old container joins, empty when it has a network of its
	// own.
	networkContainer string
	// cleanup reports whether the old image is removed after the handoff.
	cleanup bool
}

// orchestratorTimeout bounds the steps before the old container's stop, from its
// inspection to the replacement's creation. The stop has a bound of its own,
// which follows the old container's stop timeout.
//
// [ephemeral.IsReplacing] treats an orchestrator as stuck after 20 minutes plus
// its stops, so the bounds of all steps must add up to less than that.
const orchestratorTimeout = 5 * time.Minute

// orchestratorStopTimeout defines the timeout for stopping the old container.
const orchestratorStopTimeout = 30 * time.Second

// orchestratorReplacementTimeout bounds the steps after the old container has
// stopped, from the replacement's start to the old container's removal. They
// run detached from the orchestration context.
const orchestratorReplacementTimeout = 2 * time.Minute

// orchestratorPollInterval is how often a session checks whether an
// orchestrator still replaces its container.
const orchestratorPollInterval = time.Second

// orchestratorCreateTimeout is the timeout for the detached context used when
// creating the ephemeral orchestrator container.
const orchestratorCreateTimeout = 60 * time.Second

// predecessorImageRemovalTimeout bounds the removal of the old Watchtower image
// after a handoff, which runs detached from the session context.
const predecessorImageRemovalTimeout = 30 * time.Second

// Errors for ephemeral self-update operations in ephemeral.go.
var (
	// errOrchestratorMissingEnv indicates a required environment variable is missing.
	errOrchestratorMissingEnv = errors.New("missing orchestrator environment variable")
	// errOrchestratorInvalidEnv indicates an environment variable holds a value Watchtower never writes.
	errOrchestratorInvalidEnv = errors.New("invalid orchestrator environment variable")
	// errOrchestratorOldContainerNotFound indicates the old container was not found.
	errOrchestratorOldContainerNotFound = errors.New("old container not found")
	// errNewContainerNotRunning indicates the new container is not running after start.
	errNewContainerNotRunning = errors.New("new container is not running after start")
)

// Patterns for the container references the orchestrator reads.
var (
	// fullContainerIDPattern matches a full container ID, the form the old
	// instance writes for its own ID and the form Docker stores for a network
	// container.
	fullContainerIDPattern = regexp.MustCompile(`^[a-f0-9]{64}$`)
	// containerNamePattern matches a container name without its leading
	// slash. It follows Podman's rule, which also accepts the single-character
	// names Docker rejects. A full container ID matches too.
	containerNamePattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]*$`)
)

// StartOrchestrator performs a self-update using an ephemeral orchestrator container.
//
// The orchestrator is a short-lived container that runs [RunOrchestrator] from
// the new image and is deleted when it exits. It stops the current Watchtower
// process shortly after this function returns.
//
// Parameters:
//   - log: Process logger. Required and must be non-nil. A nil logger panics on the first log call.
//   - ctx: Parent context. Its values carry over to the orchestrator creation, but its
//     cancellation does not.
//   - client: Container client for Docker operations.
//   - sourceContainer: Current Watchtower container being replaced.
//   - config: Update parameters.
//
// Returns:
//   - container.ContainerID: Empty string (the new container's ID is not known to the caller).
//   - bool: True so the dying process skips image cleanup. The orchestrator
//     removes the old container and, when cleanup is enabled, the old image.
//   - error: Non-nil if orchestrator creation fails.
func StartOrchestrator(log *zerolog.Logger, ctx context.Context,
	client OrchestratorCreator,
	sourceContainer *container.Container,
	config updateParams.Params,
) (container.ContainerID, bool, error) {
	clogVal := log.With().
		Str("container", sourceContainer.Name()).
		Str("image", sourceContainer.ImageName()).
		Logger()
	clog := &clogVal

	clog.Debug().Msg("Initiating ephemeral self-update for Watchtower")

	// Detach the orchestrator creation from the parent's cancellation so it survives a
	// canceled update. The timeout prevents indefinite hangs during orchestrator creation.
	detachedCtx, cancelDetached := context.WithTimeout(
		context.WithoutCancel(ctx),
		orchestratorCreateTimeout,
	)
	defer cancelDetached()

	// An orchestrator from v1.26.0 or older sets this chain on the replacement's
	// label. A later one computes the same chain itself.
	newChain := sourceContainer.SuccessorChain()

	clog.Debug().
		Str("container_chain", newChain).
		Msg("Computed container chain for ephemeral self-update")

	orchestratorID, err := client.CreateEphemeralOrchestrator(
		detachedCtx,
		sourceContainer,
		newChain,
		config.Cleanup,
	)
	if err != nil {
		return "", false, err //nolint:wrapcheck // The orchestrator's error already names the step that failed.
	}

	// The orchestrator stops and replaces this container after this process
	// returns. The line comes only once the orchestrator has started, so a
	// failed handoff does not report it.
	clog.Info().
		Str("orchestrator_id", orchestratorID.ShortID()).
		Msg(logging.EphemeralSelfUpdateStarting)

	// Return an empty container ID because the orchestrator creates the new
	// container after this function returns. Callers must handle the ephemeral case
	// specially (skip health checks and post-update hooks since the old process exits
	// before the new container starts).
	//
	// Return true for "renamed" so the dying process does not collect the old
	// image for cleanup. This process is about to be stopped and still uses that
	// image. The orchestrator removes the old container and, when cleanup is
	// enabled, the old image after the replacement is running.
	return "", true, nil
}

// WaitForOrchestrator waits while an orchestrator is replacing the container.
//
// The container keeps running until the orchestrator has created its
// replacement. The wait ends with ctx when the orchestrator stops this process.
// It also ends when the orchestrator exits after a failed self-update, which
// leaves the container running. A stuck orchestrator, such as a paused one,
// holds up the wait until its time limit and is then removed. After a wait
// without an error, no orchestrator can change the container anymore.
//
// Parameters:
//   - log: Process logger.
//   - ctx: Context that ends the wait.
//   - client: Container client for the listing and the removal.
//   - containerID: The running Watchtower container.
//
// Returns:
//   - error: The client's error when the listing or the removal fails, or the
//     context error when ctx ends first.
func WaitForOrchestrator(
	log *zerolog.Logger,
	ctx context.Context,
	client OrchestratorWaitClient,
	containerID container.ContainerID,
) error {
	for waiting := false; ; waiting = true {
		orchestrators, err := client.ListLabeledContainers(ctx, labels.EphemeralOrchestrator)
		if err != nil {
			return err //nolint:wrapcheck // The client's error already names the failed listing.
		}

		i := slices.IndexFunc(orchestrators, func(c *container.Container) bool {
			return c.IsEphemeralOrchestrator() && c.IsRunning() && c.Name() == container.OrchestratorName(containerID)
		})
		if i < 0 {
			return nil
		}

		if !ephemeral.IsReplacing(orchestrators[i], containerID) {
			log.Debug().
				Str("orchestrator_id", orchestrators[i].ID().ShortID()).
				Msg("Removing the stuck orchestrator that was replacing this Watchtower container")

			err = client.RemoveContainer(ctx, orchestrators[i])
			if err != nil {
				return fmt.Errorf("remove the stuck self-update orchestrator: %w", err)
			}

			return nil
		}

		if !waiting {
			log.Debug().Msg("Waiting for the orchestrator that is replacing this Watchtower container")
		}

		select {
		case <-ctx.Done():
			return fmt.Errorf("wait for the self-update to finish: %w", ctx.Err())
		case <-time.After(orchestratorPollInterval):
		}
	}
}

// RunOrchestrator executes the orchestrator mode for self-update.
//
// This is the entry point when Watchtower is started with --self-update-orchestrator.
// It replaces the old container that the environment variables name with one
// running the new image. When a step fails, the old container keeps running or
// starts again. Docker deletes an old container with the AutoRemove option when
// it stops, so a replacement that then fails leaves no Watchtower running.
//
// RunOrchestrator logs each failure before returning it, at error level, or at
// debug level when a stop signal that canceled ctx caused it.
//
// Parameters:
//   - log: Process logger. Required and must be non-nil. A nil logger panics on the first log call.
//   - ctx: Context for cancellation and timeouts.
//   - client: Container client for Docker operations.
//
// Returns:
//   - error: Non-nil when the environment variables are invalid or the handoff fails.
func RunOrchestrator(log *zerolog.Logger, ctx context.Context, client HandoffClient) error {
	clogVal := log.With().
		Str("mode", "orchestrator").
		Logger()
	clog := &clogVal

	clog.Debug().Msg("Starting Watchtower self-update orchestrator")

	// Read environment variables.
	env, err := readOrchestratorEnv()
	if err != nil {
		clog.Error().
			Err(err).
			Msg("Failed to read orchestrator environment variables")

		return err
	}

	clog.Debug().
		Str("old_id", env.oldID).
		Str("new_image", env.newImage).
		Str("original_name", env.originalName).
		Str("network_container", env.networkContainer).
		Bool("cleanup", env.cleanup).
		Msg("Read orchestrator environment variables")

	// Bound the steps before the old container's stop.
	orchCtx, orchCancel := context.WithTimeout(
		ctx,
		orchestratorTimeout,
	)
	defer orchCancel()

	// Execute the orchestration sequence.
	err = orchestrateSelfUpdate(clog, orchCtx, client, env)
	if err != nil {
		// The steps log their failures at debug. This line reports the failure,
		// unless a stop signal ended the handoff on purpose and the old
		// container runs under its own name again. The handoff's own deadline
		// ends it with a different error, which is still reported.
		level, msg := zerolog.ErrorLevel, "Orchestration failed"
		if ctx.Err() != nil && errors.Is(err, context.Canceled) &&
			!errors.Is(err, errNameNotRestored) && !errors.Is(err, errNotRestarted) {
			level, msg = zerolog.DebugLevel, "Orchestration stopped by a signal"
		}

		clog.WithLevel(level).
			Err(err).
			Str("old_id", env.oldID).
			Str("new_image", env.newImage).
			Str("original_name", env.originalName).
			Msg(msg)

		return err
	}

	clog.Debug().Msg("Self-update orchestration completed successfully")

	return nil
}

// readOrchestratorEnv reads and validates the environment variables required
// by the orchestrator.
//
// The new image's name and ID, its Git commit and tag, and the network container
// are optional. An empty cleanup value means false.
//
// Returns:
//   - orchestratorEnv: The values the old instance passed.
//   - error: Non-nil if a required variable is missing, the old ID is not a
//     full container ID, the network container is not a container name or ID,
//     or the cleanup value is not a boolean.
func readOrchestratorEnv() (orchestratorEnv, error) {
	oldID := os.Getenv(ephemeral.OrchestratorOldIDEnv)
	if oldID == "" {
		return orchestratorEnv{}, fmt.Errorf("%w: %s", errOrchestratorMissingEnv, ephemeral.OrchestratorOldIDEnv)
	}

	if !fullContainerIDPattern.MatchString(oldID) {
		return orchestratorEnv{}, fmt.Errorf(
			"%w: %s %q is not a full container ID",
			errOrchestratorInvalidEnv,
			ephemeral.OrchestratorOldIDEnv,
			oldID,
		)
	}

	newImage := os.Getenv(ephemeral.OrchestratorNewImageEnv)
	if newImage == "" {
		return orchestratorEnv{}, fmt.Errorf("%w: %s", errOrchestratorMissingEnv, ephemeral.OrchestratorNewImageEnv)
	}

	originalName := os.Getenv(ephemeral.OrchestratorOriginalNameEnv)
	if originalName == "" {
		return orchestratorEnv{}, fmt.Errorf("%w: %s", errOrchestratorMissingEnv, ephemeral.OrchestratorOriginalNameEnv)
	}

	networkContainer := os.Getenv(ephemeral.OrchestratorNetworkContainerEnv)
	if networkContainer != "" && !containerNamePattern.MatchString(networkContainer) {
		return orchestratorEnv{}, fmt.Errorf(
			"%w: %s %q is not a container name or ID",
			errOrchestratorInvalidEnv,
			ephemeral.OrchestratorNetworkContainerEnv,
			networkContainer,
		)
	}

	cleanup := false

	if rawCleanup := os.Getenv(ephemeral.OrchestratorCleanupEnv); rawCleanup != "" {
		parsed, err := strconv.ParseBool(rawCleanup)
		if err != nil {
			return orchestratorEnv{}, fmt.Errorf("%w: %s: %w", errOrchestratorInvalidEnv, ephemeral.OrchestratorCleanupEnv, err)
		}

		cleanup = parsed
	}

	return orchestratorEnv{
		oldID:            oldID,
		newImage:         cmp.Or(os.Getenv(ephemeral.OrchestratorNewImageNameEnv), newImage),
		newImageID:       container.ImageID(os.Getenv(ephemeral.OrchestratorNewImageIDEnv)),
		gitCommit:        os.Getenv(ephemeral.OrchestratorGitCommitEnv),
		gitTag:           os.Getenv(ephemeral.OrchestratorGitTagEnv),
		originalName:     originalName,
		networkContainer: networkContainer,
		cleanup:          cleanup,
	}, nil
}

// orchestrateSelfUpdate performs the container replacement sequence for a
// Watchtower self-update.
//
// Sequence:
//  1. Inspect the old container.
//  2. Pin Config.Image to newImage and its exact image, when one is given, for
//     create, or keep the image the old container runs when newImageID is its
//     ID. Give a replacement on a new image that image's Git labels. Point
//     the replacement at the network container by name when its ID names a
//     removed container.
//  3. Rename the running old container off the original name and add it to
//     the replacement's container chain.
//  4. Create the new container under the original name.
//  5. Change an "unless-stopped" restart policy of the old container to
//     "always" and stop the container, which frees its host ports.
//  6. Start the new container and verify that it runs.
//  7. Remove the renamed predecessor, or retire it when the removal fails.
//  8. When cleanup is enabled, remove the unused predecessor image.
//
// A failed rename or create leaves the predecessor running, since it stops only
// once its replacement exists. A later failure removes the replacement and
// starts the predecessor again under its original name.
//
// When Docker or the host stops during the handoff, the "always" or
// "unless-stopped" restart policy makes Docker start the predecessor again.
// [SettleOldInstance] then starts the replacement or, when that fails, gives
// the predecessor its name back.
//
// Once the predecessor has stopped, neither a stop signal nor the handoff's
// deadline ends the handoff. Docker deletes a predecessor with the AutoRemove
// option when it stops, so a replacement that then fails leaves no Watchtower
// running.
//
// Parameters:
//   - ctx: Context for cancellation and timeouts.
//   - client: Container client for Docker operations.
//   - env: The values the old instance passed.
//
// Returns:
//   - error: Non-nil if any step in the orchestration fails.
func orchestrateSelfUpdate(log *zerolog.Logger, ctx context.Context,
	client HandoffClient,
	env orchestratorEnv,
) error {
	clogVal := log.With().
		Str("old_id", env.oldID).
		Str("new_image", env.newImage).
		Str("original_name", env.originalName).
		Logger()
	clog := &clogVal

	oldContainer, err := inspectOldContainer(ctx, client, clog, env.oldID)
	if err != nil {
		return err
	}

	// Capture before pinContainerCreateImage overwrites the cached image name.
	oldImageID := oldContainer.ImageID()
	oldImageName := oldContainer.ImageName()

	// A new image that is the one the old container runs means another container
	// caused the recreation. Marking the old container as linked to a restarting
	// container makes its replacement keep that image.
	if info := oldContainer.ContainerInfo(); info != nil && string(env.newImageID) == info.Image {
		oldContainer.SetLinkedToRestarting(true)
	} else {
		pinContainerCreateImage(oldContainer, env.newImage, clog)
		oldContainer.SetReplacementImage(env.newImageID)

		// The old container was inspected again, so its labels don't have the
		// changes that the old instance made for the new image.
		provenance.ApplyGitStamp(oldContainer, env.gitCommit, env.gitTag)
	}

	// Inspecting the old container replaces the network container's ID with
	// its name when that container still exists, and the replacement joins
	// it. A full ID left in place names a removed container, so the
	// replacement joins the container the old instance named.
	if env.networkContainer != "" && fullContainerIDPattern.MatchString(oldContainer.NetworkContainer()) {
		oldContainer.SetNetworkContainer(env.networkContainer)
	}

	// A stop timeout set on the container takes precedence over these 30
	// seconds, so a bound derived from them follows the longer one.
	config := updateParams.Params{Timeout: orchestratorStopTimeout}

	predecessor, err := NewPredecessor(clog, ctx, client, oldContainer, config)
	if err != nil {
		return err
	}

	// CreateContainer builds the replacement from the old container's
	// configuration, which already specifies the image to run. The
	// replacement takes the original name, since a predecessor that an
	// earlier attempt left under its old name still has that name.
	newContainerID, err := client.CreateContainer(ctx, oldContainer, env.originalName)
	if err != nil {
		return predecessor.Abort(ctx, client, "", config, err)
	}

	predecessor.KeepRestarting(ctx, client)

	// The running container may hold host ports that the replacement publishes.
	oldGone, err := stopOldContainer(ctx, client, clog, oldContainer, config)
	if err != nil {
		return predecessor.Restore(ctx, client, newContainerID, config, err)
	}

	// Watchtower stays down until the replacement starts, so a stop signal
	// doesn't end the handoff from here. A shutdown could cut a rollback short
	// after it removed the replacement, the only record of the original restart
	// policy.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), orchestratorReplacementTimeout)
	defer cancel()

	err = startNewContainer(ctx, client, clog, newContainerID)
	if err != nil {
		if oldGone {
			removeFailedReplacement(clog, ctx, client, oldContainer, newContainerID, config)

			return err
		}

		return predecessor.Restore(ctx, client, newContainerID, config, err)
	}

	if !oldGone {
		removeErr := removeOldContainer(ctx, client, clog, oldContainer)
		if removeErr != nil {
			clog.Warn().
				Err(removeErr).
				Msg("New Watchtower is running but cleanup of the old container failed")

			// Without its replacement, the container would otherwise take its
			// name back when Docker starts it again.
			predecessor.Retire(ctx, client, config)
		}
	}

	if env.cleanup {
		removeOldImage(ctx, client, clog, oldImageID, oldImageName)
	}

	// Emit the actual new container ID at Info level so notification templates
	// can consume the correct "new_id" field.
	clog.Info().
		Str("new_id", newContainerID.ShortID()).
		Msg(logging.StartedNewContainer)

	return nil
}

// pinContainerCreateImage sets Config.Image on the old container so
// GetCreateConfig uses newImage for the replacement instance.
//
// SetImageName also updates the cached ImageName used after the pin.
//
// Parameters:
//   - oldContainer: Source container whose create config is pinned.
//   - newImage: Image reference to use when creating the replacement.
//   - clog: Logger with container context fields.
func pinContainerCreateImage(oldContainer *container.Container, newImage string, clog *zerolog.Logger) {
	if newImage == "" {
		return
	}

	info := oldContainer.ContainerInfo()
	if info == nil || info.Config == nil {
		return
	}

	oldContainer.SetImageName(newImage)
	clog.Debug().
		Str("pinned_image", newImage).
		Msg("Pinned create image for ephemeral self-update")
}

// inspectOldContainer retrieves the old container's configuration.
//
// Parameters:
//   - ctx: Context for cancellation and timeouts.
//   - client: Container client for Docker operations.
//   - clog: Logger with container context fields.
//   - oldID: ID of the old Watchtower container to inspect.
//
// Returns:
//   - *container.Container: The inspected old container.
//   - error: Non-nil if inspection fails.
func inspectOldContainer(
	ctx context.Context,
	client HandoffClient,
	clog *zerolog.Logger,
	oldID string,
) (*container.Container, error) {
	clog.Debug().Msg("Inspecting old container")

	oldContainer, err := client.GetContainer(
		ctx,
		container.ContainerID(oldID),
	)
	if err != nil {
		if cerrdefs.IsNotFound(err) {
			clog.Debug().Msg("Old container not found")

			return nil, fmt.Errorf("%w: %s", errOrchestratorOldContainerNotFound, oldID)
		}

		return nil, err //nolint:wrapcheck // The client's error already names the failed inspect.
	}

	clog.Debug().
		Str("old_name", oldContainer.Name()).
		Msg("Inspected old container successfully")

	return oldContainer, nil
}

// stopOldContainer stops the old container so published host ports are released
// before the replacement starts. The container is left in place for recovery,
// unless Docker deletes it on stop because it runs with the AutoRemove option.
// The call then waits for that deletion.
//
// A stop that has begun runs to its end with a context of its own, bounded by
// the longer of 30 seconds and the container's stop timeout plus 30 seconds.
// A stop signal that cancels ctx during it therefore still leaves the
// container stopped, or deleted when it runs with the AutoRemove option.
// When ctx has ended before the stop begins, the container is left
// running. A failed stop is checked against the container's state with a
// context of its own, bounded by the stop timeout plus 30 seconds.
//
// Parameters:
//   - ctx: Context for cancellation and timeouts.
//   - client: Container client for Docker operations.
//   - clog: Logger with container context fields.
//   - oldContainer: The old Watchtower container to stop.
//   - config: Update options. The stop waits up to the stop timeout.
//
// Returns:
//   - oldGone: True when the container is absent after the stop.
//   - error: Non-nil if stopping fails fatally while the container still runs.
func stopOldContainer(
	ctx context.Context,
	client HandoffClient,
	clog *zerolog.Logger,
	oldContainer *container.Container,
	config updateParams.Params,
) (bool, error) {
	if ctx.Err() != nil {
		return false, fmt.Errorf("stop old container: %w", context.Cause(ctx))
	}

	clog.Debug().Msg("Stopping old Watchtower container")

	// A stop cut short would leave the container stopping with no step left
	// to start it again, so it is not canceled with ctx.
	stopCtx, cancelStop := context.WithTimeout(
		context.WithoutCancel(ctx),
		config.DetachedStopTimeout(oldContainer),
	)
	defer cancelStop()

	removedOnStop := oldContainer.RemovedOnStop()

	var err error
	if removedOnStop {
		err = client.StopAndRemoveContainer(stopCtx, oldContainer, config.Timeout)
	} else {
		err = client.StopContainer(stopCtx, oldContainer, config.Timeout)
	}

	if err != nil {
		if cerrdefs.IsNotFound(err) {
			clog.Debug().Msg("Old container already removed")

			return true, nil
		}

		// Re-inspect after a non-NotFound stop error. The cached view may be
		// stale.
		inspectCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), config.DetachedTimeout())
		defer cancel()

		freshContainer, inspectErr := client.GetContainer(
			inspectCtx,
			oldContainer.ID(),
		)
		if inspectErr != nil {
			if cerrdefs.IsNotFound(inspectErr) {
				clog.Debug().Msg("Old container already removed")

				return true, nil
			}

			clog.Debug().
				Err(inspectErr).
				Msg("Failed to re-inspect old container after stop failure")

			return false, err //nolint:wrapcheck // The client's error already names the failed stop.
		}

		if !freshContainer.IsRunning() {
			clog.Debug().Msg("Old container is not running after stop attempt")

			return false, nil
		}

		return false, err //nolint:wrapcheck // The client's error already names the failed stop.
	}

	clog.Debug().Msg("Old container stopped")

	return removedOnStop, nil
}

// removeOldContainer removes the renamed predecessor after a successful handoff.
//
// Parameters:
//   - ctx: Context for cancellation and timeouts.
//   - client: Container client for Docker operations.
//   - clog: Logger with container context fields.
//   - oldContainer: The old Watchtower container to remove.
//
// Returns:
//   - error: Non-nil if removal fails for a reason other than NotFound.
func removeOldContainer(
	ctx context.Context,
	client HandoffClient,
	clog *zerolog.Logger,
	oldContainer *container.Container,
) error {
	clog.Debug().Msg("Removing old Watchtower container after successful handoff")

	err := client.RemoveContainer(ctx, oldContainer)
	if err != nil {
		if cerrdefs.IsNotFound(err) {
			clog.Debug().Msg("Old container already removed")

			return nil
		}

		return err //nolint:wrapcheck // The client's error already names the failed removal.
	}

	clog.Debug().Msg("Old container removed")

	return nil
}

// removeOldImage removes the predecessor Watchtower image after a successful
// handoff. NotFound and in-use errors are skipped. Other failures are logged
// and do not fail orchestration because the replacement is already running.
// Docker calls use a detached timeout so SIGTERM cannot abort removal.
//
// Parameters:
//   - ctx: Parent session context. Cancellation is detached for Docker calls.
//   - client: Container client for Docker operations.
//   - clog: Logger with container context fields.
//   - imageID: ID of the predecessor image captured before create-image pinning.
//   - imageName: Name of the predecessor image captured before create-image pinning.
func removeOldImage(
	ctx context.Context,
	client HandoffClient,
	clog *zerolog.Logger,
	imageID container.ImageID,
	imageName string,
) {
	if imageID == "" {
		return
	}

	clog.Debug().
		Str("image_id", imageID.ShortID()).
		Str("image_name", imageName).
		Msg("Removing old Watchtower image after ephemeral handoff")

	// Detach from the session context so SIGTERM cannot abort predecessor
	// image removal after the replacement is already running.
	cleanupCtx, cancel := context.WithTimeout(
		context.WithoutCancel(ctx),
		predecessorImageRemovalTimeout,
	)
	defer cancel()

	err := client.RemoveImageByID(cleanupCtx, imageID, []string{imageName})
	if err == nil {
		clog.Info().
			Str("image_id", imageID.ShortID()).
			Str("image_name", imageName).
			Msg(logging.RemovingImage)

		return
	}

	switch {
	case cerrdefs.IsNotFound(err),
		cerrdefs.IsConflict(err),
		errors.Is(err, containerImage.ErrImageInUse),
		errors.Is(err, containerImage.ErrImageTagged),
		errors.Is(err, context.Canceled),
		errors.Is(err, context.DeadlineExceeded),
		cleanupCtx.Err() != nil:
		clog.Debug().
			Err(err).
			Str("image_id", imageID.ShortID()).
			Str("image_name", imageName).
			Msg("Skipped old Watchtower image removal")
	default:
		clog.Warn().
			Err(err).
			Str("image_id", imageID.ShortID()).
			Str("image_name", imageName).
			Msg("New Watchtower is running but cleanup of the old image failed")
	}
}

// startNewContainer starts the new Watchtower container and confirms it
// runs.
//
// Parameters:
//   - ctx: Context for cancellation and timeouts.
//   - client: Container client for Docker operations.
//   - clog: Logger with container context fields.
//   - containerID: ID of the container to start.
//
// Returns:
//   - error: Non-nil if the start fails or the container does not run after
//     it.
func startNewContainer(
	ctx context.Context,
	client HandoffClient,
	clog *zerolog.Logger,
	containerID container.ContainerID,
) error {
	clog.Debug().
		Str("new_id", containerID.ShortID()).
		Msg("Starting new Watchtower container")

	err := client.StartContainerByID(ctx, containerID)
	if err != nil {
		return err //nolint:wrapcheck // The client's error already names the failed start.
	}

	ctr, err := client.GetContainer(ctx, containerID)
	if err != nil {
		return err //nolint:wrapcheck // The client's error already names the failed inspect.
	}

	if !ctr.IsRunning() {
		return fmt.Errorf("%w: %s", errNewContainerNotRunning, containerID.ShortID())
	}

	clog.Debug().Msg("New container verified as running")

	return nil
}
