package apply

import (
	"context"
	"fmt"
	"time"

	"github.com/docker/compose/v5/pkg/api"

	composeTypes "github.com/compose-spec/compose-go/v2/types"
	dockerContainer "github.com/moby/moby/api/types/container"
	dockerClient "github.com/moby/moby/client"

	"github.com/nicholas-fedor/watchtower/internal/container"
)

// readyPollInterval is the time between two checks of the started containers.
//
// The first check also comes one interval after the start, so a container that
// fails right away has exited by then.
const readyPollInterval = 500 * time.Millisecond

// awaitReady waits until one check finds all containers of a started project
// ready.
//
// It replaces the wait of compose up, which fails for every container that
// exits, including a one-shot service that finished its work.
//
// Parameters:
//   - ctx: Cancellation and timeout.
//   - svc: Compose service.
//   - engine: Docker API client that inspects the containers.
//   - project: Project that compose up started, with its dependencies.
//
// Returns:
//   - error: Non-nil when a container fails or is missing, when Docker cannot
//     list or inspect the containers, or when ctx ends first.
func awaitReady(
	ctx context.Context,
	svc api.Compose,
	engine dockerClient.APIClient,
	project *composeTypes.Project,
) error {
	summaries, err := serviceContainers(ctx, svc, project, project.ServiceNames())
	if err != nil {
		return err
	}

	containerIDs := make([]string, 0, len(summaries))
	listed := make(map[string]struct{}, len(project.Services))

	for _, summary := range summaries {
		// Compose up does not start the containers of docker compose run, so
		// one that failed says nothing about the apply.
		if summary.Labels[api.OneoffLabel] != "True" {
			containerIDs = append(containerIDs, summary.ID)
			listed[summary.Service] = struct{}{}
		}
	}

	for _, name := range project.ServiceNames() {
		// A provider service and one with a scale of 0 run without a container.
		service := project.Services[name]
		if _, ok := listed[name]; !ok && service.Provider == nil && service.GetScale() > 0 {
			return fmt.Errorf("%w: %s", errContainerMissing, name)
		}
	}

	ticker := time.NewTicker(readyPollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return fmt.Errorf("containers not ready: %w", ctx.Err())
		case <-ticker.C:
		}

		// Each round checks every container again, because one that was ready
		// can fail while another is still starting.
		allReady := true

		for _, containerID := range containerIDs {
			ready, err := containerReady(ctx, engine, containerID)
			if err != nil {
				return err
			}

			allReady = allReady && ready
		}

		if allReady {
			return nil
		}
	}
}

// containerReady reports whether a started container is ready.
//
// A container is ready when it runs and its health check, if it has one, has
// passed. A container that exited with code 0 finished its work and is ready
// too.
//
// Parameters:
//   - ctx: Cancellation and timeout.
//   - engine: Docker API client that inspects the container.
//   - containerID: ID of the container.
//
// Returns:
//   - bool: True when the container is ready, false when it may still become ready.
//   - error: Non-nil when the container exited with another code or is
//     unhealthy, or when Docker cannot inspect it.
func containerReady(ctx context.Context, engine dockerClient.APIClient, containerID string) (bool, error) {
	// One inspect returns the state, exit code, and health of the same moment.
	// Compose ps combines two requests, between which the container can exit.
	inspected, err := engine.ContainerInspect(ctx, containerID, dockerClient.ContainerInspectOptions{})
	if err != nil {
		return false, fmt.Errorf("inspect container %s: %w", containerID, withContextError(ctx, err))
	}

	name := container.NormalizeContainerName(inspected.Container.Name)
	state := inspected.Container.State

	switch {
	case state == nil:
		return false, nil
	case state.Status == dockerContainer.StateExited && state.ExitCode != 0:
		return false, fmt.Errorf("%w: %s (exit code %d)", errContainerExited, name, state.ExitCode)
	case state.Status == dockerContainer.StateExited:
		return true, nil
	}

	// Docker reports a container with a health check as unhealthy between its
	// restarts, so one that keeps crashing fails here. The wait goes on for one
	// without a health check, which may crash until its database answers.
	switch container.HealthStatus(&inspected.Container) {
	case dockerContainer.NoHealthcheck, dockerContainer.Healthy:
		return state.Status == dockerContainer.StateRunning, nil
	case dockerContainer.Unhealthy:
		return false, fmt.Errorf("%w: %s", errContainerUnhealthy, name)
	case dockerContainer.Starting:
		// The next check looks at the container again.
	}

	return false, nil
}
