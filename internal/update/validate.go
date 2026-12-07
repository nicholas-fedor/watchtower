package update

import (
	"context"
	"errors"
	"fmt"

	"github.com/rs/zerolog"

	"github.com/nicholas-fedor/watchtower/internal/container"
	"github.com/nicholas-fedor/watchtower/internal/container/filters"
	"github.com/nicholas-fedor/watchtower/internal/update/sorter"
)

// ContainerLister lists the containers the validation checks.
type ContainerLister interface {
	// ListContainers returns the containers that pass every filter.
	ListContainers(ctx context.Context, filter ...filters.Filter) ([]*container.Container, error)
}

// Errors for validating the update settings.
var (
	// errRollingRestartDependency flags incompatible dependencies for rolling restarts.
	errRollingRestartDependency = errors.New(
		"container has dependencies incompatible with rolling restarts",
	)
)

// ValidateRollingRestartDependencies validates the environment for rolling restart updates.
//
// It returns an error when a monitored container depends on another
// container, except one whose network namespace it joins or that it has a
// legacy link to. It resolves links as the update session does. A depends-on
// entry that doesn't resolve to a monitored container doesn't block rolling
// restarts, while a volumes-from source counts even when the filter leaves it
// out.
//
// Parameters:
//   - log: Process logger. Required and must be non-nil. A nil logger panics on the first log call.
//   - ctx: Context for cancellation and timeouts.
//   - client: Container client for Docker operations.
//   - filter: Container filter to select relevant containers.
//   - useComposeDependsOn: Whether to include Docker Compose depends_on label in dependency resolution.
//
// Returns:
//   - error: Non-nil if dependencies conflict with rolling restarts, nil otherwise.
func ValidateRollingRestartDependencies(
	log *zerolog.Logger,
	ctx context.Context,
	client ContainerLister,
	filter filters.Filter,
	useComposeDependsOn bool,
) error {
	log.Debug().Msg("Performing pre-update rolling restart dependency validation")

	containers, err := client.ListContainers(ctx, filters.NoFilter)
	if err != nil {
		log.Debug().
			Err(err).
			Msg("Failed to list containers")

		return err //nolint:wrapcheck // The client's error already names the failed listing.
	}

	monitored := monitoredContainers(containers, filter)

	graph, err := sorter.NewDependencyGraph(log,
		monitored,
		unmonitoredContainers(containers, monitored),
		useComposeDependsOn,
	)
	if err != nil {
		// A session that can't build the graph reports it and updates
		// nothing, so no rolling restart runs.
		log.Debug().
			Err(err).
			Msg("Skipping rolling restart dependency validation")

		return nil
	}

	// A rolling restart stops and recreates a container together with the
	// containers that join its network namespace or link to it, so those
	// dependencies are safe. A volumes-from source counts even when the
	// filter leaves it out, since the session can rebind that source without
	// its volumes-from dependent.
	for _, c := range monitored {
		var dependencies []string

		for _, target := range containers {
			if target != c && graph.DependsOn(c, target) && !c.NeedsRunning(target) {
				dependencies = append(dependencies, target.Name())
			}
		}

		if len(dependencies) > 0 {
			log.Debug().
				Str("container", c.Name()).
				Strs("dependencies", dependencies).
				Msg("Found dependencies incompatible with rolling restarts")

			return fmt.Errorf("%w: %q depends on %v", errRollingRestartDependency, c.Name(), dependencies)
		}
	}

	log.Debug().
		Int("container_count", len(monitored)).
		Msg("Rolling restart dependency validation passed")

	return nil
}
