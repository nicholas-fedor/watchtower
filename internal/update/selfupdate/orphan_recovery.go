package selfupdate

import (
	"context"
	"slices"
	"time"

	"github.com/rs/zerolog"

	cerrdefs "github.com/containerd/errdefs"
	dockerContainer "github.com/moby/moby/api/types/container"

	"github.com/nicholas-fedor/watchtower/internal/container"
	"github.com/nicholas-fedor/watchtower/internal/container/labels"
	"github.com/nicholas-fedor/watchtower/internal/observability/logging"
)

// RetireClient retires an old Watchtower container.
type RetireClient interface {
	Renamer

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
	RetireClient

	// ListLabeledContainers returns the containers whose label is set to
	// "true", stopped or not, except those being removed or left dead.
	ListLabeledContainers(ctx context.Context, label string) ([]*container.Container, error)
	// StartContainerByID starts an existing container.
	StartContainerByID(ctx context.Context, containerID container.ContainerID) error
	// RemoveStoppedContainer removes the container unless it runs. A
	// container already gone counts as removed.
	RemoveStoppedContainer(ctx context.Context, target *container.Container) error
}

// SettleOldInstance restores or retires a Watchtower container that has its
// old name.
//
// It first starts a replacement that an interrupted self-update left stopped.
// Without a replacement that runs, the container takes its original name and
// restart policy back, so it can keep running.
//
// Taking the name back needs an old name that includes the original one. It also
// needs a restart policy that still starts the container again or a replacement
// with the wrong image, which never took over. Every other container retires with
// "no" as its restart policy.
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
//   - error: The client's error when a container that could take its name back
//     didn't get it. The next start of the container tries again.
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

	// A completed self-update sets the restart policy to "no" or, when that
	// fails, removes the original name from the old one. A container without
	// either change points to an interrupted self-update.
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

	// A container that always had the "no" restart policy looks retired. A
	// replacement that never passed its image check shows that the container's
	// self-update didn't complete.
	restorable = restorable || (recorded && slices.ContainsFunc(watchtowers, func(c *container.Container) bool {
		return isRejectedReplacement(c, oldContainer)
	}))

	// A stopped replacement couldn't start and one with the wrong image never
	// took over, so neither counts.
	replaced := startOrphanedReplacement(log, recoverCtx, client, watchtowers, oldContainer, scope) ||
		slices.ContainsFunc(watchtowers, func(c *container.Container) bool {
			return !isStoppedReplacement(c, oldContainer, scope) && !isRejectedReplacement(c, oldContainer) &&
				(slices.Contains(c.ChainIDs(), oldContainer.ID()) || hasOriginalName(c, oldContainer, scope))
		})

	if restorable && !replaced {
		err = discardReplacements(ctx, client, watchtowers, oldContainer, timeout)
		if err != nil {
			return false, err
		}

		renameCtx, renameCancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
		defer renameCancel()

		// The daemon reserves a name before it lists the new container, so
		// this rename fails while it still creates the replacement. A later
		// attempt then finds that replacement.
		err = client.RenameContainer(renameCtx, oldContainer.ID(), originalName)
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

	retireOldInstance(log, ctx, oldContainer, client, timeout)

	return false, nil
}

// startOrphanedReplacement attempts to start a replacement that an interrupted
// self-update left stopped. The self-update created it but never started it, or
// Docker restarted and could not start it again.
//
// It tries each stopped container that may be such a replacement, except one
// with the wrong image, until one starts. The recovery logs at info while each
// failed start logs at error, since no Watchtower may run once the old instance
// exits.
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
		if !isStoppedReplacement(c, currentContainer, scope) {
			continue
		}

		if c.HasWrongImage() {
			log.Debug().
				Str("container", c.Name()).
				Str("id", c.ID().ShortID()).
				Msg("Not starting an orphaned Watchtower container with the wrong image")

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

// isStoppedReplacement reports whether a stopped Watchtower container may be
// the replacement of an old one and can be started.
//
// Besides an orphaned replacement, this is a container that took the old
// container's original name and stopped despite its restart policy. Its chain
// can't be read while its image's labels are unknown, so it may also be another
// instance and must not be removed.
//
// Parameters:
//   - candidate: The container to check.
//   - oldContainer: The old Watchtower container.
//   - scope: Scope the old instance runs in, empty for no scope.
//
// Returns:
//   - bool: True when the candidate may be a stopped replacement.
func isStoppedReplacement(candidate, oldContainer *container.Container, scope string) bool {
	return container.IsOrphanedReplacement(candidate, oldContainer.ID(), scope) ||
		(hasOriginalName(candidate, oldContainer, scope) && candidate.IsStopped() && candidate.RestartsAutomatically())
}

// isRejectedReplacement reports whether a container is the direct replacement of
// an old Watchtower container and was created from the wrong image without ever
// starting.
//
// Parameters:
//   - candidate: The container to check.
//   - oldContainer: The old Watchtower container.
//
// Returns:
//   - bool: True when the candidate never took over from the old container.
func isRejectedReplacement(candidate, oldContainer *container.Container) bool {
	// The chain also names older instances, which did complete their self-update.
	chain := candidate.ChainIDs()

	return len(chain) > 0 && chain[len(chain)-1] == oldContainer.ID() &&
		candidate.IsCreated() && candidate.HasWrongImage()
}

// hasOriginalName reports whether a container in the scope has the name an old
// Watchtower container had before its self-update.
//
// An instance in another scope can take the free name without replacing the old
// container.
//
// Parameters:
//   - candidate: The container to check.
//   - oldContainer: The old Watchtower container.
//   - scope: Scope the old instance runs in, empty for no scope.
//
// Returns:
//   - bool: True when the candidate has the name and is in the scope.
func hasOriginalName(candidate, oldContainer *container.Container, scope string) bool {
	originalName, recorded := oldContainer.NameBeforeSelfUpdate()

	return recorded && candidate.Name() == originalName && candidate.NormalizedScope() == labels.NormalizeScope(scope)
}

// discardReplacements removes an old Watchtower container's own replacement
// that couldn't start, which frees its original name. A self-update creates the
// replacement under that name, so a container has at most one.
//
// A replacement with the wrong image only gets an old name instead. It can be
// the only sign that the container's self-update didn't complete, so it must
// stay until the container has its original name. The next update session then
// removes it.
//
// The container first gets the restart policy of the replacement. An
// interrupted self-update may have changed the container's own policy, while the
// replacement still has the original one.
//
// It leaves other Watchtower containers that never started alone, since they
// may not be replacements. Each step has its own timeout and keeps ctx's values
// but not its cancellation.
//
// Parameters:
//   - ctx: The caller's context.
//   - client: Container client for the policy changes, renames and removals.
//   - watchtowers: Every Watchtower container, including the stopped ones.
//   - oldContainer: The old Watchtower container.
//   - timeout: The bound of each step.
//
// Returns:
//   - error: The client's error when a policy change, a rename or a removal
//     fails, as for a replacement that runs by now.
func discardReplacements(
	ctx context.Context,
	client OldInstanceClient,
	watchtowers []*container.Container,
	oldContainer *container.Container,
	timeout time.Duration,
) error {
	currentPolicy := oldContainer.RestartPolicy()

	for _, c := range watchtowers {
		if !slices.Contains(c.ChainIDs(), oldContainer.ID()) {
			continue
		}

		// The policy change comes first. When it fails, the next attempt still
		// finds the original policy on the replacement.
		if policy := c.RestartPolicy(); !policy.IsSame(&currentPolicy) {
			policyCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
			err := client.SetRestartPolicy(policyCtx, oldContainer.ID(), policy)

			cancel()

			if err != nil {
				return err //nolint:wrapcheck // The client's error already names the failed change.
			}
		}

		// An earlier attempt already renamed a replacement with an old name.
		rejected := isRejectedReplacement(c, oldContainer)
		if rejected && container.IsOldContainer(c.Name()) {
			continue
		}

		stepCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)

		var err error
		if rejected {
			err = client.RenameContainer(stepCtx, c.ID(), c.OldWatchtowerName())
		} else {
			err = client.RemoveStoppedContainer(stepCtx, c)
		}

		cancel()

		// A replacement already gone doesn't hold the original name.
		if err != nil && !cerrdefs.IsNotFound(err) {
			return err //nolint:wrapcheck // The client's error already names the failed step.
		}
	}

	return nil
}

// retireOldInstance sets the restart policy of an old Watchtower container to
// "no", so the runtime does not start it again.
//
// When that fails, the container gets an old name without its original name.
// It then retires again after a restart, even when its replacement is gone.
// Failures are logged at debug only.
//
// Each step has its own timeout and keeps ctx's values but not its
// cancellation.
//
// Parameters:
//   - log: Logger for the failures.
//   - ctx: The caller's context.
//   - oldContainer: The old Watchtower container.
//   - client: Container client for Docker operations.
//   - timeout: The bound of each step.
func retireOldInstance(
	log *zerolog.Logger,
	ctx context.Context,
	oldContainer *container.Container,
	client RetireClient,
	timeout time.Duration,
) {
	policyCtx, policyCancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
	defer policyCancel()

	err := client.SetRestartPolicy(
		policyCtx,
		oldContainer.ID(),
		dockerContainer.RestartPolicy{Name: dockerContainer.RestartPolicyDisabled},
	)
	if err == nil {
		return
	}

	log.Debug().
		Err(err).
		Str("container", oldContainer.Name()).
		Msg("Failed to disable the restart policy of the old Watchtower container")

	retiredName := oldContainer.RetiredWatchtowerName()
	if oldContainer.Name() == retiredName {
		return
	}

	renameCtx, renameCancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
	defer renameCancel()

	err = client.RenameContainer(renameCtx, oldContainer.ID(), retiredName)
	if err != nil {
		log.Debug().
			Err(err).
			Str("container", oldContainer.Name()).
			Msg("Failed to remove the original name from the old Watchtower container's name")
	}
}
