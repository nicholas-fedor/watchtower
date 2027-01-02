package apply

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/docker/compose/v5/pkg/api"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	composeTypes "github.com/compose-spec/compose-go/v2/types"
	dockerContainer "github.com/moby/moby/api/types/container"
	dockerClient "github.com/moby/moby/client"

	mockCompose "github.com/nicholas-fedor/watchtower/internal/compose/apply/mocks"
	mockContainer "github.com/nicholas-fedor/watchtower/internal/container/mocks"
)

// TestAwaitReady verifies when the wait after compose up ends and with which
// error.
//
// Each container goes through its listed inspect results, one per check, and
// keeps the last one. A check happens every half second.
func TestAwaitReady(t *testing.T) {
	t.Parallel()

	// timeout ends between two checks, so they never compete.
	const timeout = time.Minute + 250*time.Millisecond

	inState := func(status dockerContainer.ContainerState, exitCode int) dockerContainer.InspectResponse {
		return dockerContainer.InspectResponse{State: &dockerContainer.State{Status: status, ExitCode: exitCode}}
	}
	withHealth := func(status dockerContainer.HealthStatus, test string) dockerContainer.InspectResponse {
		return dockerContainer.InspectResponse{
			State:  &dockerContainer.State{Status: dockerContainer.StateRunning, Health: &dockerContainer.Health{Status: status}},
			Config: &dockerContainer.Config{Healthcheck: &dockerContainer.HealthConfig{Test: []string{test}}},
		}
	}

	running := inState(dockerContainer.StateRunning, 0)
	finished := inState(dockerContainer.StateExited, 0)
	starting := withHealth(dockerContainer.Starting, "CMD")

	for _, tt := range []struct {
		name       string
		containers map[string][]dockerContainer.InspectResponse
		wantErr    string
		wantIs     error
		// wantAfter is how long the wait lasts.
		wantAfter time.Duration
	}{
		{
			name:       "running without a health check",
			containers: map[string][]dockerContainer.InspectResponse{"app": {running}},
			wantAfter:  500 * time.Millisecond,
		},
		{
			name:       "one-shot service finished",
			containers: map[string][]dockerContainer.InspectResponse{"job": {finished}, "app": {running}},
			wantAfter:  500 * time.Millisecond,
		},
		{
			name:       "one-shot service failed",
			containers: map[string][]dockerContainer.InspectResponse{"job": {inState(dockerContainer.StateExited, 3)}},
			wantErr:    "container exited with an error: project-job-1 (exit code 3)",
			wantIs:     errContainerExited,
			wantAfter:  500 * time.Millisecond,
		},
		{
			name: "health check passes after a while",
			containers: map[string][]dockerContainer.InspectResponse{
				"app": {starting, starting, withHealth(dockerContainer.Healthy, "CMD")},
			},
			wantAfter: 1500 * time.Millisecond,
		},
		{
			name: "health check fails after another service finished",
			containers: map[string][]dockerContainer.InspectResponse{
				"job": {finished},
				"app": {starting, withHealth(dockerContainer.Unhealthy, "CMD")},
			},
			wantErr:   "container is unhealthy: project-app-1",
			wantIs:    errContainerUnhealthy,
			wantAfter: time.Second,
		},
		{
			name: "health check fails between restarts",
			containers: map[string][]dockerContainer.InspectResponse{
				"app": {starting, {State: &dockerContainer.State{
					Status:   dockerContainer.StateRestarting,
					ExitCode: 1,
					Health:   &dockerContainer.Health{Status: dockerContainer.Unhealthy},
				}}},
			},
			wantErr:   "container is unhealthy: project-app-1",
			wantIs:    errContainerUnhealthy,
			wantAfter: time.Second,
		},
		{
			name: "running service fails while another starts",
			containers: map[string][]dockerContainer.InspectResponse{
				"app": {running, inState(dockerContainer.StateExited, 1)},
				"db":  {starting, starting, withHealth(dockerContainer.Healthy, "CMD")},
			},
			wantErr:   "container exited with an error: project-app-1 (exit code 1)",
			wantIs:    errContainerExited,
			wantAfter: time.Second,
		},
		{
			name: "running service restarts while another starts",
			containers: map[string][]dockerContainer.InspectResponse{
				"app": {running, inState(dockerContainer.StateRestarting, 1), running},
				"db":  {starting, withHealth(dockerContainer.Healthy, "CMD")},
			},
			wantAfter: 1500 * time.Millisecond,
		},
		{
			name:       "health check turned off on Podman",
			containers: map[string][]dockerContainer.InspectResponse{"app": {withHealth("", "NONE")}},
			wantAfter:  500 * time.Millisecond,
		},
		{
			name: "restarts until its work succeeds",
			containers: map[string][]dockerContainer.InspectResponse{
				"job": {inState(dockerContainer.StateCreated, 0), inState(dockerContainer.StateRestarting, 1), finished},
			},
			wantAfter: 1500 * time.Millisecond,
		},
		{
			name:       "never becomes healthy",
			containers: map[string][]dockerContainer.InspectResponse{"app": {starting}},
			wantErr:    "containers not ready: context deadline exceeded",
			wantIs:     context.DeadlineExceeded,
			wantAfter:  timeout,
		},
		{
			name:      "no containers",
			wantAfter: 500 * time.Millisecond,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				summaries := make([]api.ContainerSummary, 0, len(tt.containers))
				engine := mockContainer.NewMockAPIClient(t)

				for name, results := range tt.containers {
					summaries = append(summaries, api.ContainerSummary{ID: name + "-id"})

					engine.EXPECT().ContainerInspect(mock.Anything, name+"-id", mock.Anything).
						RunAndReturn(func(context.Context, string, dockerClient.ContainerInspectOptions) (dockerClient.ContainerInspectResult, error) {
							result := results[0]
							result.Name = "/project-" + name + "-1"

							if len(results) > 1 {
								results = results[1:]
							}

							return dockerClient.ContainerInspectResult{Container: result}, nil
						})
				}

				service := mockCompose.NewMockCompose(t)
				service.EXPECT().Ps(mock.Anything, "project", mock.Anything).Return(summaries, nil).Once()

				ctx, cancel := context.WithTimeout(t.Context(), timeout)
				defer cancel()

				start := time.Now()
				err := awaitReady(ctx, service, engine, &composeTypes.Project{Name: "project"})

				assert.Equal(t, tt.wantAfter, time.Since(start))
				require.ErrorIs(t, err, tt.wantIs)

				if tt.wantErr != "" {
					require.EqualError(t, err, tt.wantErr)
				}
			})
		})
	}
}

// TestAwaitReadyChecksReplicasAndDependencies verifies that the wait inspects
// both replicas of a service and the container of its dependency. It skips a
// container that docker compose run created.
func TestAwaitReadyChecksReplicasAndDependencies(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		project := &composeTypes.Project{Name: "project", Services: composeTypes.Services{
			"app": {Name: "app"},
			"db":  {Name: "db"},
		}}

		service := mockCompose.NewMockCompose(t)
		service.EXPECT().Ps(mock.Anything, "project", mock.MatchedBy(func(options api.PsOptions) bool {
			return options.All && assert.ElementsMatch(t, []string{"app", "db"}, options.Services)
		})).Return([]api.ContainerSummary{
			{Service: "app", ID: "app-1", Labels: map[string]string{api.OneoffLabel: "False"}},
			{Service: "app", ID: "app-run", Labels: map[string]string{api.OneoffLabel: "True"}},
			{Service: "app", ID: "app-2"},
			{Service: "db", ID: "db-1"},
		}, nil).Once()

		// An inspect of any other container fails the test.
		engine := mockContainer.NewMockAPIClient(t)
		for _, id := range []string{"app-1", "app-2", "db-1"} {
			engine.EXPECT().ContainerInspect(mock.Anything, id, mock.Anything).
				Return(inspectedRunning(), nil).Once()
		}

		require.NoError(t, awaitReady(t.Context(), service, engine, project))
	})
}

// TestAwaitReadyRequiresContainers verifies that the wait fails for a service
// without a container, unless Compose creates none for it.
func TestAwaitReadyRequiresContainers(t *testing.T) {
	t.Parallel()

	oneOff := []api.ContainerSummary{{Service: "db", ID: "db-run", Labels: map[string]string{api.OneoffLabel: "True"}}}

	for _, tt := range []struct {
		name      string
		service   composeTypes.ServiceConfig
		summaries []api.ContainerSummary
		wantErr   string
	}{
		{name: "no container", wantErr: "service has no container: db"},
		{name: "container of docker compose run", summaries: oneOff, wantErr: "service has no container: db"},
		{name: "scale of 0", service: composeTypes.ServiceConfig{Scale: new(0)}},
		{name: "provider", service: composeTypes.ServiceConfig{Provider: &composeTypes.ServiceProviderConfig{Type: "model"}}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				service := mockCompose.NewMockCompose(t)
				service.EXPECT().Ps(mock.Anything, "project", mock.Anything).Return(tt.summaries, nil).Once()

				err := awaitReady(t.Context(), service, mockContainer.NewMockAPIClient(t), &composeTypes.Project{
					Name:     "project",
					Services: composeTypes.Services{"db": tt.service},
				})
				if tt.wantErr == "" {
					require.NoError(t, err)

					return
				}

				require.ErrorIs(t, err, errContainerMissing)
				require.EqualError(t, err, tt.wantErr)
			})
		})
	}
}

// TestAwaitReadyReportsReadFailures verifies that the wait fails when Docker
// cannot list or inspect the containers.
func TestAwaitReadyReportsReadFailures(t *testing.T) {
	t.Parallel()

	unavailable := errors.New("daemon unavailable")
	project := &composeTypes.Project{Name: "project"}

	t.Run("list", func(t *testing.T) {
		t.Parallel()

		service := mockCompose.NewMockCompose(t)
		service.EXPECT().Ps(mock.Anything, "project", mock.Anything).Return(nil, unavailable).Once()

		err := awaitReady(t.Context(), service, mockContainer.NewMockAPIClient(t), project)
		require.ErrorIs(t, err, unavailable)
	})

	t.Run("inspect", func(t *testing.T) {
		t.Parallel()

		synctest.Test(t, func(t *testing.T) {
			service := mockCompose.NewMockCompose(t)
			service.EXPECT().Ps(mock.Anything, "project", mock.Anything).
				Return([]api.ContainerSummary{{ID: "app-id"}}, nil).Once()

			engine := mockContainer.NewMockAPIClient(t)
			engine.EXPECT().ContainerInspect(mock.Anything, "app-id", mock.Anything).
				Return(dockerClient.ContainerInspectResult{}, unavailable).Once()

			err := awaitReady(t.Context(), service, engine, project)
			require.EqualError(t, err, "inspect container app-id: daemon unavailable")
		})
	})
}

// inspectedRunning returns the inspect result of a running container without a
// health check.
//
// Returns:
//   - dockerClient.ContainerInspectResult: Inspect result with the state set.
func inspectedRunning() dockerClient.ContainerInspectResult {
	return dockerClient.ContainerInspectResult{Container: dockerContainer.InspectResponse{
		State: &dockerContainer.State{Status: dockerContainer.StateRunning, Running: true},
	}}
}
