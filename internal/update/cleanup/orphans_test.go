package cleanup

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	dockerContainer "github.com/moby/moby/api/types/container"
	dockerImage "github.com/moby/moby/api/types/image"

	"github.com/nicholas-fedor/watchtower/internal/container"
	"github.com/nicholas-fedor/watchtower/internal/container/labels"
	"github.com/nicholas-fedor/watchtower/internal/testutil/containerfixture"
	"github.com/nicholas-fedor/watchtower/internal/testutil/logcapture"
	"github.com/nicholas-fedor/watchtower/internal/testutil/modelfixture"
	mockCleanup "github.com/nicholas-fedor/watchtower/internal/update/cleanup/mocks"
)

// TestRemoveOrphanedOrchestrators verifies that orphaned orchestrators are
// listed by their label and removed, and how a failed list or removal is
// reported.
func TestRemoveOrphanedOrchestrators(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	// orphaned marks an orchestrator as created long ago and never started.
	orphaned := func(c *dockerContainer.InspectResponse, _ *dockerImage.InspectResponse) {
		c.Created = "2000-01-01T00:00:00Z"
		c.State = &dockerContainer.State{Status: dockerContainer.StateCreated}
	}

	t.Run("there are no containers", func(t *testing.T) {
		t.Parallel()

		t.Run("should return 0 removed and no error", func(t *testing.T) {
			t.Parallel()

			mockAPIClient := mockCleanup.NewMockClient(t)
			mockAPIClient.EXPECT().
				ListLabeledContainers(ctx, labels.EphemeralOrchestrator).
				Return([]*container.Container{}, nil)

			count, err := RemoveOrphanedOrchestrators(newTestLogger(t), ctx, mockAPIClient)

			require.NoError(t, err)
			assert.Equal(t, 0, count)
		})
	})

	t.Run("there is an orphaned orchestrator", func(t *testing.T) {
		t.Parallel()

		t.Run("should remove the orchestrator and return 1", func(t *testing.T) {
			t.Parallel()

			orchestrator := modelfixture.Container(
				containerfixture.WithID("orch123"),
				containerfixture.WithName("watchtower-orchestrator-abc"),
				containerfixture.WithLabels(map[string]string{
					labels.EphemeralOrchestrator: "true",
				}),
				orphaned,
			)

			mockAPIClient := mockCleanup.NewMockClient(t)
			mockAPIClient.EXPECT().
				ListLabeledContainers(ctx, labels.EphemeralOrchestrator).
				Return([]*container.Container{orchestrator}, nil)
			mockAPIClient.EXPECT().
				RemoveContainer(
					ctx,
					orchestrator,
				).
				Return(nil)

			count, err := RemoveOrphanedOrchestrators(newTestLogger(t), ctx, mockAPIClient)

			require.NoError(t, err)
			assert.Equal(t, 1, count)
		})
	})

	t.Run("there are multiple orphaned orchestrators", func(t *testing.T) {
		t.Parallel()

		t.Run("should remove all orchestrators and return the count", func(t *testing.T) {
			t.Parallel()

			orch1 := modelfixture.Container(
				containerfixture.WithID("orch001"),
				containerfixture.WithName("watchtower-orchestrator-001"),
				containerfixture.WithLabels(map[string]string{
					labels.EphemeralOrchestrator: "true",
				}),
				orphaned,
			)
			orch2 := modelfixture.Container(
				containerfixture.WithID("orch002"),
				containerfixture.WithName("watchtower-orchestrator-002"),
				containerfixture.WithLabels(map[string]string{
					labels.EphemeralOrchestrator: "true",
				}),
				orphaned,
			)
			mockAPIClient := mockCleanup.NewMockClient(t)
			mockAPIClient.EXPECT().
				ListLabeledContainers(ctx, labels.EphemeralOrchestrator).
				Return([]*container.Container{orch1, orch2}, nil)
			mockAPIClient.EXPECT().
				RemoveContainer(
					ctx,
					orch1,
				).
				Return(nil)
			mockAPIClient.EXPECT().
				RemoveContainer(
					ctx,
					orch2,
				).
				Return(nil)

			count, err := RemoveOrphanedOrchestrators(newTestLogger(t), ctx, mockAPIClient)

			require.NoError(t, err)
			assert.Equal(t, 2, count)
		})
	})

	t.Run("listing the orchestrators fails", func(t *testing.T) {
		t.Parallel()

		t.Run("should return the error and log it only at debug", func(t *testing.T) {
			t.Parallel()

			mockAPIClient := mockCleanup.NewMockClient(t)
			mockAPIClient.EXPECT().
				ListLabeledContainers(ctx, labels.EphemeralOrchestrator).
				Return(nil, errors.New("failed to list containers: docker daemon unavailable"))

			log, out := logcapture.NewJSON(zerolog.DebugLevel)

			count, err := RemoveOrphanedOrchestrators(log, ctx, mockAPIClient)

			require.EqualError(t, err, "failed to list containers: docker daemon unavailable")
			assert.Equal(t, 0, count)
			// The caller's warning is the one report that can reach notifications.
			assert.Equal(t, []string{"debug"}, logcapture.Levels(t, out.String(), "Failed to list ephemeral orchestrators"))
		})
	})

	t.Run("RemoveContainer fails for one orchestrator", func(t *testing.T) {
		t.Parallel()

		t.Run("should continue and remove others, returning partial count", func(t *testing.T) {
			t.Parallel()

			orch1 := modelfixture.Container(
				containerfixture.WithID("orch001"),
				containerfixture.WithName("watchtower-orchestrator-001"),
				containerfixture.WithLabels(map[string]string{
					labels.EphemeralOrchestrator: "true",
				}),
				orphaned,
			)
			orch2 := modelfixture.Container(
				containerfixture.WithID("orch002"),
				containerfixture.WithName("watchtower-orchestrator-002"),
				containerfixture.WithLabels(map[string]string{
					labels.EphemeralOrchestrator: "true",
				}),
				orphaned,
			)

			mockAPIClient := mockCleanup.NewMockClient(t)
			mockAPIClient.EXPECT().
				ListLabeledContainers(ctx, labels.EphemeralOrchestrator).
				Return([]*container.Container{orch1, orch2}, nil)
			mockAPIClient.EXPECT().
				RemoveContainer(
					ctx,
					orch1,
				).
				Return(errors.New("removal failed"))
			mockAPIClient.EXPECT().
				RemoveContainer(
					ctx,
					orch2,
				).
				Return(nil)

			count, err := RemoveOrphanedOrchestrators(newTestLogger(t), ctx, mockAPIClient)

			require.NoError(t, err)
			assert.Equal(t, 1, count)
		})
	})
}

// TestRemoveOrphanedOrchestrators_StateAndAge verifies that startup cleanup
// keeps an orchestrator that may still be handing off to a new Watchtower. It
// removes one that never started or that runs past its time limit.
func TestRemoveOrphanedOrchestrators_StateAndAge(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		// running reports whether the orchestrator runs.
		running bool
		// age is the time since the orchestrator's creation.
		age time.Duration
		// wantRemoved reports whether the orchestrator is removed.
		wantRemoved bool
	}{
		{name: "running within its time limit", running: true, age: 119 * time.Minute},
		{name: "running past its time limit", running: true, age: 121 * time.Minute, wantRemoved: true},
		{name: "about to start", age: 9 * time.Minute},
		{name: "never started", age: 11 * time.Minute, wantRemoved: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			orchestrator := modelfixture.Container(
				containerfixture.WithID("orch123"),
				containerfixture.WithName("watchtower-orchestrator-abc"),
				containerfixture.WithLabels(map[string]string{
					labels.EphemeralOrchestrator:          "true",
					labels.EphemeralOrchestratorTimeLimit: "2h0m0s",
				}),
				containerfixture.WithContainerState(dockerContainer.State{Running: tt.running}),
				containerfixture.WithCreated(time.Now().Add(-tt.age)),
			)
			client := mockCleanup.NewMockClient(t)
			client.EXPECT().ListLabeledContainers(mock.Anything, labels.EphemeralOrchestrator).
				Return([]*container.Container{orchestrator}, nil).Once()

			wantCount := 0

			if tt.wantRemoved {
				wantCount = 1

				client.EXPECT().RemoveContainer(mock.Anything, orchestrator).
					Return(nil).Once()
			}

			count, err := RemoveOrphanedOrchestrators(newTestLogger(t), t.Context(), client)
			require.NoError(t, err)
			assert.Equal(t, wantCount, count)
		})
	}
}

// TestRemoveOrphanedOrchestrators_ImageSuppliedLabel verifies that a container
// stays when its image supplies the orchestrator label, since the listing also
// returns such a container. The image's own labels are unknown here.
func TestRemoveOrphanedOrchestrators_ImageSuppliedLabel(t *testing.T) {
	t.Parallel()

	app := modelfixture.ContainerWithoutImageInfo(
		containerfixture.WithID("app123"),
		containerfixture.WithName("app"),
		containerfixture.WithLabels(map[string]string{labels.EphemeralOrchestrator: "true"}),
		containerfixture.WithContainerState(dockerContainer.State{Status: dockerContainer.StateExited}),
		containerfixture.WithCreated(time.Now().Add(-time.Hour)),
	)

	// The mock fails the test on a removal it doesn't expect.
	client := mockCleanup.NewMockClient(t)
	client.EXPECT().ListLabeledContainers(mock.Anything, labels.EphemeralOrchestrator).Return([]*container.Container{app}, nil).Once()

	count, err := RemoveOrphanedOrchestrators(newTestLogger(t), t.Context(), client)
	require.NoError(t, err)
	assert.Equal(t, 0, count)
}
