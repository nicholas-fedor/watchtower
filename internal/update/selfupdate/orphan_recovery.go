package selfupdate

import (
	"context"
	"slices"
	"time"

	"github.com/rs/zerolog"

	dockerContainer "github.com/moby/moby/api/types/container"

	"github.com/nicholas-fedor/watchtower/internal/container"
	"github.com/nicholas-fedor/watchtower/internal/container/labels"
	"github.com/nicholas-fedor/watchtower/internal/observability/logging"
)

// RestartPolicySetter changes a container's restart policy.
type RestartPolicySetter interface {
	// SetRestartPolicy sets the container's restart policy. An empty container
	// ID does nothing.
	SetRestartPolicy(
		ctx context.Context,
		containerID container.ContainerID,
		policy dockerContainer.RestartPolicy,
	) error
}

// OldInstanceClient restores or retires an old Watchtower container and starts
// its orphaned replacement.
type OldInstanceClient interface {
	Renamer
	RestartPolicySetter

	// ListLabeledContainers returns the containers whose label is set to
	// "true", stopped or not, except those being removed or left dead.
	ListLabeledContainers(ctx context.Context, label string) ([]*container.Container, error)
	// StartContainerByID starts an existing container.
	StartContainerByID(ctx context.Context, containerID container.ContainerID) error
}

// SettleOldInstance restores or retires a Watchtower container that has its
// old name.
//
// It first starts a replacement that a self-update created but never started.
// Without any replacement, the container takes its original name back, so it
// can keep running. That needs an old name that includes the original one and
// a restart policy that still starts the container again. Every other
// container retires with "no" as its restart policy.
//
// Each step has its own timeout and keeps ctx's values but not its
// cancellation.
//
// Parameters:
//   - log: Process logger.
//   - ctx: The caller's context.
//   - client: Container client for the listing and the changes.
//   - oldContainer: The old Watchtower container.
//   - scope: Scope the old instance runs in, empty for no scope.
//   - timeout: The bound of each step.
//
// Returns:
//   - bool: True when the container took its original name back and should keep
//     running. The caller inspects it again to read that name.
//   - error: The client's error when the listing or the rename failed for a
//     container that could take its name back. Its restart policy stays the
//     same.
func SettleOldInstance(
	log *zerolog.Logger,
	ctx context.Context,
	client OldInstanceClient,
	oldContainer *container.Container,
	scope string,
	timeout time.Duration,
) (bool, error) {
	recoverCtx, recoverCancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
	defer recoverCancel()

	// A completed self-update sets the restart policy to "no", so a policy that
	// still restarts the container points to an interrupted one.
	originalName, recorded := oldContainer.NameBeforeSelfUpdate()
	restorable := recorded && oldContainer.RestartsAutomatically()

	watchtowers, err := client.ListLabeledContainers(recoverCtx, labels.Watchtower)
	if err != nil {
		if restorable {
			return false, err //nolint:wrapcheck // The client's error already names the failed listing.
		}

		log.Debug().
			Err(err).
			Msg("Failed to list containers for orphaned Watchtower recovery")
	}

	// An instance in another scope can take the free name without replacing the
	// container.
	replaced := startOrphanedReplacement(log, recoverCtx, client, watchtowers, oldContainer, scope) ||
		slices.ContainsFunc(watchtowers, func(c *container.Container) bool {
			return slices.Contains(c.ChainIDs(), oldContainer.ID()) ||
				(c.Name() == originalName && c.NormalizedScope() == labels.NormalizeScope(scope))
		})

	changeCtx, changeCancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
	defer changeCancel()

	if restorable && !replaced {
		// The daemon reserves a name before it lists the new container, so
		// this rename fails while it still creates the replacement. A later
		// attempt then finds that replacement.
		err = client.RenameContainer(changeCtx, oldContainer.ID(), originalName)
		if err != nil {
			return false, err //nolint:wrapcheck // The client's error already names the failed rename.
		}

		log.Info().
			Str("container", originalName).
			Str("id", oldContainer.ID().ShortID()).
			Msg(logging.ReplacedNameRestored)

		return true, nil
	}

	log.Debug().Str("container", oldContainer.Name()).Msg("Retiring old Watchtower container")

	DisableOldRestarts(log, changeCtx, oldContainer, client)

	return false, nil
}

// startOrphanedReplacement attempts to start a Watchtower container that is
// stuck in the Docker "created" state. This can happen when a self-update
// creates a replacement container but fails to start it, leaving the old container
// running and the new container never started.
//
// It tries each container that [container.IsOrphanedReplacement] reports as an
// orphaned replacement in the scope or of the current container until one
// starts. The recovery logs at info while each failed start logs at error, since
// no Watchtower may run once the old instance exits.
//
// Parameters:
//   - log: Process logger. Required and must be non-nil. A nil logger panics on the first log call.
//   - ctx: Context for cancellation and timeouts.
//   - client: Container client for Docker API operations.
//   - watchtowers: Every Watchtower container, including the stopped ones.
//   - currentContainer: The current running container to exclude from recovery.
//   - scope: Scope the current instance runs in, empty for no scope.
//
// Returns:
//   - bool: True when a replacement started, false otherwise.
func startOrphanedReplacement(
	log *zerolog.Logger,
	ctx context.Context,
	client OldInstanceClient,
	watchtowers []*container.Container,
	currentContainer *container.Container,
	scope string,
) bool {
	for _, c := range watchtowers {
		if !container.IsOrphanedReplacement(c, currentContainer.ID(), scope) {
			continue
		}

		log.Debug().
			Str("container", c.Name()).
			Str("id", c.ID().ShortID()).
			Msg("Attempting to recover orphaned Watchtower container")

		err := client.StartContainerByID(ctx, c.ID())
		if err != nil {
			log.Error().
				Err(err).
				Str("container", c.Name()).
				Str("id", c.ID().ShortID()).
				Msg(logging.OrphanStartFailed)

			continue
		}

		log.Info().
			Str("container", c.Name()).
			Str("id", c.ID().ShortID()).
			Msg(logging.OrphanRecovered)

		return true
	}

	return false
}

// DisableOldRestarts sets the restart policy of an old Watchtower container to
// "no", so the runtime does not start it again.
//
// A failure is logged at debug only. An old Watchtower container that starts
// again detects that it is old and exits, and the instance that replaced it
// removes it.
//
// Parameters:
//   - log: Logger for the failure.
//   - ctx: Context for the restart policy update.
//   - oldContainer: The old Watchtower container.
//   - client: Container client for Docker operations.
func DisableOldRestarts(
	log *zerolog.Logger,
	ctx context.Context,
	oldContainer *container.Container,
	client RestartPolicySetter,
) {
	err := client.SetRestartPolicy(
		ctx,
		oldContainer.ID(),
		dockerContainer.RestartPolicy{Name: dockerContainer.RestartPolicyDisabled},
	)
	if err != nil {
		log.Debug().
			Err(err).
			Str("container", oldContainer.Name()).
			Msg("Failed to disable the restart policy of the old Watchtower container")
	}
}
