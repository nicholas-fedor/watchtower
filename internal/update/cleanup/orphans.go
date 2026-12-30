package cleanup

import (
	"context"

	"github.com/rs/zerolog"

	"github.com/nicholas-fedor/watchtower/internal/container"
	"github.com/nicholas-fedor/watchtower/internal/container/ephemeral"
	"github.com/nicholas-fedor/watchtower/internal/container/labels"
)

// RemoveOrphanedOrchestrators removes any ephemeral orchestrator containers
// that may have persisted due to crashes or unexpected termination.
//
// This is called during startup alongside RemoveExcessWatchtowerInstances to
// ensure a clean state. It keeps an orchestrator that may still be handing off
// to a new Watchtower, in this scope or another one.
//
// Parameters:
//   - ctx: Context for cancellation and timeout control.
//   - client: Container client for Docker operations.
//
// Returns:
//   - int: Number of orphaned orchestrators removed.
//   - error: Non-nil if the listing fails, nil on success.
func RemoveOrphanedOrchestrators(log *zerolog.Logger,
	ctx context.Context,
	client Client,
) (int, error) {
	clogVal := log.With().
		Str("function", "RemoveOrphanedOrchestrators").
		Logger()
	clog := &clogVal

	clog.Debug().Msg("Checking for orphaned ephemeral orchestrator containers")

	orchestrators, err := client.ListLabeledContainers(ctx, labels.EphemeralOrchestrator)
	if err != nil {
		// The caller reports the returned error, so it is logged here only at debug.
		clog.Debug().
			Err(err).
			Msg("Failed to list ephemeral orchestrators")

		return 0, err //nolint:wrapcheck // The client's error already names the failed listing.
	}

	remaining := removeOrphans(clog, ctx, client, orchestrators)

	return len(orchestrators) - len(remaining), nil
}

// removeOrphans removes the orchestrators that an interrupted self-update left
// behind and keeps the others.
//
// It logs a failed removal as a warning and goes on with the next one.
//
// Parameters:
//   - log: Logger for the cleanup.
//   - ctx: Context for cancellation and timeout control.
//   - client: Container client for the removals.
//   - orchestrators: The containers with the orchestrator label.
//
// Returns:
//   - []*container.Container: The containers still there, including those whose
//     removal failed.
func removeOrphans(
	log *zerolog.Logger,
	ctx context.Context,
	client Client,
	orchestrators []*container.Container,
) []*container.Container {
	var remaining []*container.Container

	for _, c := range orchestrators {
		clogVal := log.With().
			Str("container", c.Name()).
			Str("id", c.ID().ShortID()).
			Logger()
		clog := &clogVal

		if !ephemeral.IsOrphaned(c) {
			clog.Debug().
				Bool("running", c.IsRunning()).
				Msg("Keeping a container that is not an orphaned ephemeral orchestrator")

			remaining = append(remaining, c)

			continue
		}

		clog.Debug().
			Bool("running", c.IsRunning()).
			Msg("Removing orphaned ephemeral orchestrator container")

		// Podman refuses to stop a paused container, while a removal with force
		// works in every state on both Docker and Podman.
		err := client.RemoveContainer(ctx, c)
		if err != nil {
			clog.Warn().
				Err(err).
				Msg("Failed to remove orphaned orchestrator container")

			remaining = append(remaining, c)
		}
	}

	return remaining
}
