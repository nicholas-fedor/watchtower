package cleanup

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	cerrdefs "github.com/containerd/errdefs"
	dockerspec "github.com/moby/docker-image-spec/specs-go/v1"
	dockerContainer "github.com/moby/moby/api/types/container"
	dockerImage "github.com/moby/moby/api/types/image"
	dockerNetwork "github.com/moby/moby/api/types/network"

	"github.com/nicholas-fedor/watchtower/internal/container"
	"github.com/nicholas-fedor/watchtower/internal/container/filters"
	containerImage "github.com/nicholas-fedor/watchtower/internal/container/image"
	"github.com/nicholas-fedor/watchtower/internal/container/labels"
	"github.com/nicholas-fedor/watchtower/internal/observability/logging"
	"github.com/nicholas-fedor/watchtower/internal/testutil/containerfixture"
	"github.com/nicholas-fedor/watchtower/internal/testutil/logcapture"
	"github.com/nicholas-fedor/watchtower/internal/testutil/modelfixture"
	mockCleanup "github.com/nicholas-fedor/watchtower/internal/update/cleanup/mocks"
	mockUpdate "github.com/nicholas-fedor/watchtower/internal/update/mocks"
)

// newTestLogger returns a logger that writes each event to the test's log, so a
// failing test shows what it logged.
//
// Parameters:
//   - t: Test that receives the log lines.
//
// Returns:
//   - *zerolog.Logger: Logger writing to t.
func newTestLogger(t *testing.T) *zerolog.Logger {
	t.Helper()

	// Frame 4 skips zerolog's write path, so each line names the log call.
	w := zerolog.TestWriter{T: t, Frame: 4}

	return new(zerolog.New(w))
}

// listContainers returns a ListContainers result that keeps the given
// containers passing every filter the call receives, as the client does. A
// test then fails when the code under test lists with a filter that hides an
// instance it must remove.
//
// Parameters:
//   - containers: Containers the Docker host holds.
//
// Returns:
//   - func(context.Context, ...filters.Filter) ([]*container.Container, error):
//     Result function for the mock's RunAndReturn.
func listContainers(
	containers ...*container.Container,
) func(context.Context, ...filters.Filter) ([]*container.Container, error) {
	return func(_ context.Context, filter ...filters.Filter) ([]*container.Container, error) {
		listed := make([]*container.Container, 0, len(containers))

		for _, c := range containers {
			if !slices.ContainsFunc(filter, func(f filters.Filter) bool { return !f(c) }) {
				listed = append(listed, c)
			}
		}

		return listed, nil
	}
}

// TestRemoveExcessWatchtowerInstances verifies which other Watchtower instances
// are stopped and removed, with and without a scope, which of their images are
// collected for cleanup, how chained containers are handled, and how stop and
// removal failures are reported.
func TestRemoveExcessWatchtowerInstances(t *testing.T) {
	t.Parallel()

	t.Run("no scope is specified", func(t *testing.T) {
		t.Parallel()

		t.Run("should return nil when only one instance exists", func(t *testing.T) {
			t.Parallel()

			mockClient := mockCleanup.NewMockClient(t)

			mockContainer := createMockContainer(
				"watchtower",
				"watchtower",
				"watchtower:latest",
				true,
				false,
				time.Now(),
				map[string]string{
					"com.centurylinklabs.watchtower": "true",
				},
			)

			mockClient.EXPECT().
				ListContainers(mock.Anything, mock.Anything).
				RunAndReturn(listContainers(mockContainer))

			var cleanupImageInfo []RemovedImageInfo

			cleanupOccurred, err := RemoveExcessWatchtowerInstances(newTestLogger(t),
				t.Context(),
				mockClient,
				false,
				"",
				&cleanupImageInfo,
				mockContainer,
			)

			require.NoError(t, err)
			assert.Equal(t, 0, cleanupOccurred)
			assert.Empty(t, cleanupImageInfo)
		})

		t.Run("should stop excess instances and collect image IDs when cleanup enabled", func(t *testing.T) {
			t.Parallel()

			mockClient := mockCleanup.NewMockClient(t)

			oldContainer := createMockContainer(
				"watchtower-old",
				"watchtower-old",
				"watchtower:old",
				true,
				false,
				time.Now().Add(-time.Hour),
				map[string]string{
					"com.centurylinklabs.watchtower": "true",
				},
			)
			newContainer := createMockContainer(
				"watchtower-new",
				"watchtower-new",
				"watchtower:new",
				true,
				false,
				time.Now(),
				map[string]string{
					"com.centurylinklabs.watchtower": "true",
				},
			)

			mockClient.EXPECT().
				ListContainers(mock.Anything, mock.Anything).
				RunAndReturn(listContainers(oldContainer, newContainer))
			mockClient.EXPECT().StopAndRemoveContainer(mock.Anything, oldContainer, 10*time.Minute).Return(nil)

			var cleanupImageIDs []RemovedImageInfo

			cleanupOccurred, err := RemoveExcessWatchtowerInstances(newTestLogger(t),
				t.Context(),
				mockClient,
				true,
				"",
				&cleanupImageIDs,
				newContainer,
			)

			require.NoError(t, err)
			assert.Equal(t, 1, cleanupOccurred)
			require.Len(t, cleanupImageIDs, 1)
			assert.Equal(t, container.ImageID("watchtower:old"), cleanupImageIDs[0].ImageID)
		})
	})

	t.Run("scope is specified", func(t *testing.T) {
		t.Parallel()

		t.Run("should only clean up instances in the same scope", func(t *testing.T) {
			t.Parallel()

			mockClient := mockCleanup.NewMockClient(t)

			scopedOldContainer := createMockContainer(
				"watchtower-scoped",
				"watchtower-scoped",
				"watchtower:latest",
				true,
				false,
				time.Now().Add(-time.Hour),
				map[string]string{
					"com.centurylinklabs.watchtower":       "true",
					"com.centurylinklabs.watchtower.scope": "prod",
				},
			)

			mockClient.EXPECT().
				ListContainers(mock.Anything, mock.Anything).
				RunAndReturn(listContainers(scopedOldContainer))

			var cleanupImageIDs []RemovedImageInfo

			cleanupOccurred, err := RemoveExcessWatchtowerInstances(newTestLogger(t),
				t.Context(),
				mockClient,
				true,
				"prod",
				&cleanupImageIDs,
				scopedOldContainer,
			)

			require.NoError(t, err)
			assert.Equal(t, 0, cleanupOccurred)
			assert.Empty(t, cleanupImageIDs)
		})

		t.Run("should clean up multiple instances within the same scope", func(t *testing.T) {
			t.Parallel()

			mockClient := mockCleanup.NewMockClient(t)

			oldContainer := createMockContainer(
				"watchtower-prod-old",
				"watchtower-prod-old",
				"watchtower:1.11.0",
				true,
				false,
				time.Now().Add(-time.Hour),
				map[string]string{
					"com.centurylinklabs.watchtower":       "true",
					"com.centurylinklabs.watchtower.scope": "prod",
				},
			)
			newContainer := createMockContainer(
				"watchtower-prod-new",
				"watchtower-prod-new",
				"watchtower:1.12.0",
				true,
				false,
				time.Now(),
				map[string]string{
					"com.centurylinklabs.watchtower":       "true",
					"com.centurylinklabs.watchtower.scope": "prod",
				},
			)

			mockClient.EXPECT().
				ListContainers(mock.Anything, mock.Anything).
				RunAndReturn(listContainers(oldContainer, newContainer))
			mockClient.EXPECT().StopAndRemoveContainer(t.Context(), oldContainer, 10*time.Minute).Return(nil)

			var cleanupImageIDs []RemovedImageInfo

			cleanupOccurred, err := RemoveExcessWatchtowerInstances(newTestLogger(t),
				t.Context(),
				mockClient,
				true,
				"prod",
				&cleanupImageIDs,
				newContainer,
			)

			require.NoError(t, err)
			assert.Equal(t, 1, cleanupOccurred)
			assert.True(t, slices.ContainsFunc(cleanupImageIDs, func(info RemovedImageInfo) bool { return info.ImageID == container.ImageID("watchtower:1.11.0") }))
			require.Len(t, cleanupImageIDs, 1)
		})

		t.Run("should return false when only one instance exists in scope", func(t *testing.T) {
			t.Parallel()

			mockClient := mockCleanup.NewMockClient(t)

			scopedContainer := createMockContainer(
				"watchtower-prod",
				"watchtower-prod",
				"watchtower:latest",
				true,
				false,
				time.Now(),
				map[string]string{
					"com.centurylinklabs.watchtower":       "true",
					"com.centurylinklabs.watchtower.scope": "prod",
				},
			)

			mockClient.EXPECT().
				ListContainers(mock.Anything, mock.Anything).
				RunAndReturn(listContainers(scopedContainer))

			var cleanupImageIDs []RemovedImageInfo

			cleanupOccurred, err := RemoveExcessWatchtowerInstances(newTestLogger(t),
				t.Context(),
				mockClient,
				false,
				"prod",
				&cleanupImageIDs,
				scopedContainer,
			)

			require.NoError(t, err)
			assert.Equal(t, 0, cleanupOccurred)
			assert.Empty(t, cleanupImageIDs)
		})
	})

	t.Run("cleanup is disabled", func(t *testing.T) {
		t.Parallel()

		t.Run("should stop excess instances but not collect image IDs", func(t *testing.T) {
			t.Parallel()

			mockClient := mockCleanup.NewMockClient(t)

			oldContainer := createMockContainer(
				"watchtower-old",
				"watchtower-old",
				"watchtower:old",
				true,
				false,
				time.Now().Add(-time.Hour),
				map[string]string{
					"com.centurylinklabs.watchtower": "true",
				},
			)
			newContainer := createMockContainer(
				"watchtower-new",
				"watchtower-new",
				"watchtower:new",
				true,
				false,
				time.Now(),
				map[string]string{
					"com.centurylinklabs.watchtower": "true",
				},
			)

			mockClient.EXPECT().
				ListContainers(mock.Anything, mock.Anything).
				RunAndReturn(listContainers(oldContainer, newContainer))
			mockClient.EXPECT().StopAndRemoveContainer(t.Context(), oldContainer, 10*time.Minute).Return(nil)

			var cleanupImageIDs []RemovedImageInfo

			cleanupOccurred, err := RemoveExcessWatchtowerInstances(newTestLogger(t),
				t.Context(),
				mockClient,
				false,
				"",
				&cleanupImageIDs,
				newContainer,
			)

			require.NoError(t, err)
			assert.Equal(t, 1, cleanupOccurred)
			assert.Empty(t, cleanupImageIDs)
		})
	})

	t.Run("error scenarios", func(t *testing.T) {
		t.Parallel()

		t.Run("should not perform cleanup when currentContainer is nil", func(t *testing.T) {
			t.Parallel()

			mockClient := mockCleanup.NewMockClient(t)

			mockClient.EXPECT().ListContainers(mock.Anything, mock.Anything).RunAndReturn(listContainers())

			var cleanupImageIDs []RemovedImageInfo

			cleanupOccurred, err := RemoveExcessWatchtowerInstances(newTestLogger(t),
				t.Context(),
				mockClient,
				false,
				"",
				&cleanupImageIDs,
				nil,
			)

			require.NoError(t, err)
			assert.Equal(t, 0, cleanupOccurred)
			assert.Empty(t, cleanupImageIDs)
		})

		t.Run("should return error when stopping container fails", func(t *testing.T) {
			t.Parallel()

			// The removal retries wait on the synctest clock.
			synctest.Test(t, func(t *testing.T) {
				mockClient := mockCleanup.NewMockClient(t)

				oldContainer := createMockContainer(
					"watchtower-old",
					"watchtower-old",
					"watchtower:old",
					true,
					false,
					time.Now().Add(-time.Hour),
					map[string]string{
						"com.centurylinklabs.watchtower": "true",
					},
				)
				newContainer := createMockContainer(
					"watchtower-new",
					"watchtower-new",
					"watchtower:new",
					true,
					false,
					time.Now(),
					map[string]string{
						"com.centurylinklabs.watchtower": "true",
					},
				)

				mockClient.EXPECT().
					ListContainers(mock.Anything, mock.Anything).
					RunAndReturn(listContainers(oldContainer, newContainer))
				mockClient.EXPECT().
					StopAndRemoveContainer(mock.Anything, oldContainer, 10*time.Minute).
					Return(errors.New("stop container failed")).
					Times(maxRemovalAttempts)

				var cleanupImageIDs []RemovedImageInfo

				cleanupOccurred, err := RemoveExcessWatchtowerInstances(newTestLogger(t),
					t.Context(),
					mockClient,
					false,
					"",
					&cleanupImageIDs,
					newContainer,
				)

				require.Error(t, err)
				assert.Contains(t, err.Error(), "1 of 1 instances failed to stop")
				assert.Equal(t, 0, cleanupOccurred)
				assert.Empty(t, cleanupImageIDs)
			})
		})

		t.Run("should fail completely when some containers fail to stop after retries", func(t *testing.T) {
			t.Parallel()

			// The removal retries wait on the synctest clock.
			synctest.Test(t, func(t *testing.T) {
				mockClient := mockCleanup.NewMockClient(t)

				old1Container := createMockContainer(
					"watchtower-old1",
					"watchtower-old1",
					"watchtower:old1",
					true,
					false,
					time.Now().Add(-2*time.Hour),
					map[string]string{
						"com.centurylinklabs.watchtower": "true",
					},
				)
				old2Container := createMockContainer(
					"watchtower-old2",
					"watchtower-old2",
					"watchtower:old2",
					true,
					false,
					time.Now().Add(-time.Hour),
					map[string]string{
						"com.centurylinklabs.watchtower": "true",
					},
				)
				newContainer := createMockContainer(
					"watchtower-new",
					"watchtower-new",
					"watchtower:new",
					true,
					false,
					time.Now(),
					map[string]string{
						"com.centurylinklabs.watchtower": "true",
					},
				)

				mockClient.EXPECT().
					ListContainers(mock.Anything, mock.Anything).
					RunAndReturn(listContainers(old1Container, old2Container, newContainer))
				mockClient.EXPECT().
					StopAndRemoveContainer(mock.Anything, old1Container, 10*time.Minute).
					Return(errors.New("stop container failed")).
					Times(maxRemovalAttempts)
				mockClient.EXPECT().StopAndRemoveContainer(mock.Anything, old2Container, 10*time.Minute).Return(nil)

				var cleanupImageIDs []RemovedImageInfo

				cleanupOccurred, err := RemoveExcessWatchtowerInstances(newTestLogger(t),
					t.Context(),
					mockClient,
					true,
					"",
					&cleanupImageIDs,
					newContainer,
				)

				require.Error(t, err)
				// Partial success: one container was removed before failure
				assert.Equal(t, 1, cleanupOccurred)
				assert.Empty(t, cleanupImageIDs)
			})
		})

		t.Run("should retry 'already in progress' errors and fail if they persist", func(t *testing.T) {
			t.Parallel()

			// The removal retries wait on the synctest clock.
			synctest.Test(t, func(t *testing.T) {
				mockClient := mockCleanup.NewMockClient(t)

				old1Container := createMockContainer(
					"watchtower-old1",
					"watchtower-old1",
					"watchtower:old1",
					true,
					false,
					time.Now().Add(-2*time.Hour),
					map[string]string{
						"com.centurylinklabs.watchtower": "true",
					},
				)
				old2Container := createMockContainer(
					"watchtower-old2",
					"watchtower-old2",
					"watchtower:old2",
					true,
					false,
					time.Now().Add(-time.Hour),
					map[string]string{
						"com.centurylinklabs.watchtower": "true",
					},
				)
				newContainer := createMockContainer(
					"watchtower-new",
					"watchtower-new",
					"watchtower:new",
					true,
					false,
					time.Now(),
					map[string]string{
						"com.centurylinklabs.watchtower": "true",
					},
				)

				mockClient.EXPECT().
					ListContainers(mock.Anything, mock.Anything).
					RunAndReturn(listContainers(old1Container, old2Container, newContainer))
				mockClient.EXPECT().
					StopAndRemoveContainer(mock.Anything, old1Container, 10*time.Minute).
					Return(errors.New("removal of container watchtower-old1 is already in progress")).
					Times(maxRemovalAttempts)
				mockClient.EXPECT().
					StopAndRemoveContainer(mock.Anything, old2Container, 10*time.Minute).
					Return(nil)

				var cleanupImageIDs []RemovedImageInfo

				cleanupOccurred, err := RemoveExcessWatchtowerInstances(newTestLogger(t),
					t.Context(),
					mockClient,
					true,
					"",
					&cleanupImageIDs,
					newContainer,
				)

				require.Error(t, err)
				assert.Equal(t, 1, cleanupOccurred)
				assert.Empty(t, cleanupImageIDs)
			})
		})

		t.Run("should treat 'no such container' errors as non-errors and continue cleanup", func(t *testing.T) {
			t.Parallel()

			mockClient := mockCleanup.NewMockClient(t)

			old1Container := createMockContainer(
				"watchtower-old1",
				"watchtower-old1",
				"watchtower:old1",
				true,
				false,
				time.Now().Add(-2*time.Hour),
				map[string]string{
					"com.centurylinklabs.watchtower": "true",
				},
			)
			old2Container := createMockContainer(
				"watchtower-old2",
				"watchtower-old2",
				"watchtower:old2",
				true,
				false,
				time.Now().Add(-time.Hour),
				map[string]string{
					"com.centurylinklabs.watchtower": "true",
				},
			)
			newContainer := createMockContainer(
				"watchtower-new",
				"watchtower-new",
				"watchtower:new",
				true,
				false,
				time.Now(),
				map[string]string{
					"com.centurylinklabs.watchtower": "true",
				},
			)

			mockClient.EXPECT().
				ListContainers(mock.Anything, mock.Anything).
				RunAndReturn(listContainers(old1Container, old2Container, newContainer))
			mockClient.EXPECT().
				StopAndRemoveContainer(mock.Anything, old1Container, 10*time.Minute).
				Return(cerrdefs.ErrNotFound)
			mockClient.EXPECT().
				StopAndRemoveContainer(mock.Anything, old2Container, 10*time.Minute).
				Return(nil)

			var cleanupImageIDs []RemovedImageInfo

			cleanupOccurred, err := RemoveExcessWatchtowerInstances(newTestLogger(t),
				t.Context(),
				mockClient,
				true,
				"",
				&cleanupImageIDs,
				newContainer,
			)

			require.NoError(t, err)
			assert.Equal(t, 2, cleanupOccurred)
			assert.True(t, slices.ContainsFunc(cleanupImageIDs, func(info RemovedImageInfo) bool { return info.ImageID == container.ImageID("watchtower:old2") }))
			require.Len(t, cleanupImageIDs, 1)
		})
	})

	t.Run("image ID handling", func(t *testing.T) {
		t.Parallel()

		t.Run("should not collect image ID when excess container shares image with newest", func(t *testing.T) {
			t.Parallel()

			mockClient := mockCleanup.NewMockClient(t)

			oldContainer := createMockContainer(
				"watchtower-old",
				"watchtower-old",
				"watchtower:latest",
				true,
				false,
				time.Now().Add(-time.Hour),
				map[string]string{
					"com.centurylinklabs.watchtower": "true",
				},
			)
			newContainer := createMockContainer(
				"watchtower-new",
				"watchtower-new",
				"watchtower:latest",
				true,
				false,
				time.Now(),
				map[string]string{
					"com.centurylinklabs.watchtower": "true",
				},
			)

			mockClient.EXPECT().
				ListContainers(mock.Anything, mock.Anything).
				RunAndReturn(listContainers(oldContainer, newContainer))
			mockClient.EXPECT().StopAndRemoveContainer(mock.Anything, oldContainer, 10*time.Minute).Return(nil)

			var cleanupImageIDs []RemovedImageInfo

			cleanupOccurred, err := RemoveExcessWatchtowerInstances(newTestLogger(t),
				t.Context(),
				mockClient,
				true,
				"",
				&cleanupImageIDs,
				newContainer,
			)

			require.NoError(t, err)
			assert.Equal(t, 1, cleanupOccurred)
			assert.Empty(t, cleanupImageIDs)
		})

		t.Run("should skip empty image IDs", func(t *testing.T) {
			t.Parallel()

			mockClient := mockCleanup.NewMockClient(t)

			oldContainer := createMockContainer(
				"watchtower-old",
				"watchtower-old",
				"",
				true,
				false,
				time.Now().Add(-time.Hour),
				map[string]string{
					"com.centurylinklabs.watchtower": "true",
				},
			)
			newContainer := createMockContainer(
				"watchtower-new",
				"watchtower-new",
				"watchtower:new",
				true,
				false,
				time.Now(),
				map[string]string{
					"com.centurylinklabs.watchtower": "true",
				},
			)

			mockClient.EXPECT().
				ListContainers(mock.Anything, mock.Anything).
				RunAndReturn(listContainers(oldContainer, newContainer))
			mockClient.EXPECT().StopAndRemoveContainer(t.Context(), oldContainer, 10*time.Minute).Return(nil)

			var cleanupImageIDs []RemovedImageInfo

			cleanupOccurred, err := RemoveExcessWatchtowerInstances(newTestLogger(t),
				t.Context(),
				mockClient,
				false,
				"",
				&cleanupImageIDs,
				newContainer,
			)

			require.NoError(t, err)
			assert.Equal(t, 1, cleanupOccurred)
			assert.Empty(t, cleanupImageIDs)
		})
	})

	t.Run("container chain cleanup", func(t *testing.T) {
		t.Parallel()

		t.Run("should cleanup old containers in the chain", func(t *testing.T) {
			t.Parallel()

			oldID := container.ContainerID("old123")

			oldContainer := createMockContainer(
				string(oldID),
				"watchtower-old",
				"watchtower:latest",
				true,
				false,
				time.Now().Add(-time.Hour),
				map[string]string{
					"com.centurylinklabs.watchtower": "true",
				},
			)

			newID := container.ContainerID("new456")

			newContainer := createMockContainer(
				string(newID),
				"watchtower",
				"watchtower:latest",
				true,
				false,
				time.Now(),
				map[string]string{
					"com.centurylinklabs.watchtower":                 "true",
					"com.centurylinklabs.watchtower.container-chain": string(oldID),
				},
			)

			mockClient := mockCleanup.NewMockClient(t)

			mockClient.EXPECT().
				ListContainers(mock.Anything, mock.Anything).
				RunAndReturn(listContainers(oldContainer, newContainer))
			mockClient.EXPECT().
				StopAndRemoveContainer(t.Context(), oldContainer, 10*time.Minute).
				Return(nil).
				Times(1)

			var cleanupImageInfos []RemovedImageInfo

			cleanupOccurred, err := RemoveExcessWatchtowerInstances(newTestLogger(t),
				t.Context(),
				mockClient,
				true,
				"",
				&cleanupImageInfos,
				newContainer,
			)

			require.NoError(t, err)
			assert.Equal(t, 1, cleanupOccurred)
			assert.Empty(t, cleanupImageInfos)
		})

		t.Run("should cleanup old container via name belt even when current detection points to the old one", func(t *testing.T) {
			t.Parallel()

			oldID := container.ContainerID("old123")

			oldContainer := createMockContainer(
				string(oldID),
				"watchtower-old-old123",
				"watchtower:latest",
				true,
				false,
				time.Now().Add(-time.Hour),
				map[string]string{
					"com.centurylinklabs.watchtower": "true",
				},
			)

			newID := container.ContainerID("new456")

			newContainer := createMockContainer(
				string(newID),
				"watchtower",
				"watchtower:latest",
				true,
				false,
				time.Now(),
				map[string]string{
					"com.centurylinklabs.watchtower":                 "true",
					"com.centurylinklabs.watchtower.container-chain": string(oldID),
				},
			)

			mockClient := mockCleanup.NewMockClient(t)

			mockClient.EXPECT().
				ListContainers(mock.Anything, mock.Anything).
				RunAndReturn(listContainers(oldContainer, newContainer))
			mockClient.EXPECT().
				StopAndRemoveContainer(t.Context(), oldContainer, 10*time.Minute).
				Return(nil).
				Times(1)

			var cleanupImageInfos []RemovedImageInfo

			// Belt case: current detection selected the old predecessor.
			cleanupOccurred, err := RemoveExcessWatchtowerInstances(newTestLogger(t),
				t.Context(),
				mockClient,
				true,
				"",
				&cleanupImageInfos,
				oldContainer,
			)

			require.NoError(t, err)
			assert.Equal(t, 1, cleanupOccurred)
			assert.Empty(t, cleanupImageInfos)
		})

		t.Run("should select same-scope successor when resolving old current container", func(t *testing.T) {
			t.Parallel()

			// Old current in scope-a with two non-old successors in different scopes.
			// Must pick the scope-a successor, not the scope-b one.
			oldID := container.ContainerID("old-scoped-a")

			oldContainer := createMockContainer(
				string(oldID),
				"watchtower-old-scoped-a",
				"watchtower:latest",
				true,
				false,
				time.Now().Add(-2*time.Hour),
				map[string]string{
					"com.centurylinklabs.watchtower":       "true",
					"com.centurylinklabs.watchtower.scope": "scope-a",
				},
			)

			scopeANewID := container.ContainerID("new-scoped-a")

			scopeANewContainer := createMockContainer(
				string(scopeANewID),
				"watchtower",
				"watchtower:latest",
				true,
				false,
				time.Now(),
				map[string]string{
					"com.centurylinklabs.watchtower":                 "true",
					"com.centurylinklabs.watchtower.scope":           "scope-a",
					"com.centurylinklabs.watchtower.container-chain": string(oldID),
				},
			)

			scopeBNewID := container.ContainerID("new-scoped-b")

			scopeBNewContainer := createMockContainer(
				string(scopeBNewID),
				"watchtower",
				"watchtower:latest",
				true,
				false,
				time.Now().Add(-time.Hour),
				map[string]string{
					"com.centurylinklabs.watchtower":       "true",
					"com.centurylinklabs.watchtower.scope": "scope-b",
				},
			)

			mockClient := mockCleanup.NewMockClient(t)

			// scope-b container appears first in the list to test that it is skipped
			mockClient.EXPECT().
				ListContainers(mock.Anything, mock.Anything).
				RunAndReturn(listContainers(scopeBNewContainer, oldContainer, scopeANewContainer))
			mockClient.EXPECT().
				StopAndRemoveContainer(t.Context(), oldContainer, 10*time.Minute).
				Return(nil).
				Times(1)

			var cleanupImageInfos []RemovedImageInfo

			cleanupOccurred, err := RemoveExcessWatchtowerInstances(newTestLogger(t),
				t.Context(),
				mockClient,
				true,
				"scope-a",
				&cleanupImageInfos,
				oldContainer,
			)

			require.NoError(t, err)
			assert.Equal(t, 1, cleanupOccurred)
			assert.Empty(t, cleanupImageInfos)
		})

		t.Run("should respect scope boundaries when cleaning up container chains", func(t *testing.T) {
			t.Parallel()

			oldID := container.ContainerID("old-scoped")

			oldContainer := createMockContainer(
				string(oldID),
				"watchtower-old",
				"watchtower:latest",
				true,
				false,
				time.Now().Add(-time.Hour),
				map[string]string{
					"com.centurylinklabs.watchtower":       "true",
					"com.centurylinklabs.watchtower.scope": "prod",
				},
			)

			newID := container.ContainerID("new-scoped")

			newContainer := createMockContainer(
				string(newID),
				"watchtower-new",
				"watchtower:latest",
				true,
				false,
				time.Now(),
				map[string]string{
					"com.centurylinklabs.watchtower":                 "true",
					"com.centurylinklabs.watchtower.scope":           "prod",
					"com.centurylinklabs.watchtower.container-chain": string(oldID),
				},
			)

			mockClient := mockCleanup.NewMockClient(t)

			mockClient.EXPECT().
				ListContainers(mock.Anything, mock.Anything).
				RunAndReturn(listContainers(oldContainer, newContainer))
			mockClient.EXPECT().
				StopAndRemoveContainer(t.Context(), oldContainer, 10*time.Minute).
				Return(nil).
				Times(1)
			// Should not clean up different scope container

			var cleanupImageInfos []RemovedImageInfo

			cleanupOccurred, err := RemoveExcessWatchtowerInstances(newTestLogger(t),
				t.Context(),
				mockClient,
				true,
				"prod", // scope specified
				&cleanupImageInfos,
				newContainer,
			)

			require.NoError(t, err)
			assert.Equal(t, 1, cleanupOccurred) // Only oldContainer cleaned
			assert.Empty(t, cleanupImageInfos)
		})

		t.Run("should clean up chained parent containers from a different scope", func(t *testing.T) {
			t.Parallel()

			// The chain names a parent in a different scope. Chained parents are
			// removed even though they differ from the scope filter.
			oldDifferentScopeID := container.ContainerID("old-different-scope")

			oldDifferentScopeContainer := createMockContainer(
				string(oldDifferentScopeID),
				"watchtower-old-different",
				"watchtower:latest",
				true,
				false,
				time.Now().Add(-time.Hour),
				map[string]string{
					"com.centurylinklabs.watchtower":       "true",
					"com.centurylinklabs.watchtower.scope": "different-scope",
				},
			)

			newID := container.ContainerID("new-scoped")

			newContainer := createMockContainer(
				string(newID),
				"watchtower-new",
				"watchtower:latest",
				true,
				false,
				time.Now(),
				map[string]string{
					"com.centurylinklabs.watchtower":                 "true",
					"com.centurylinklabs.watchtower.scope":           "prod",
					"com.centurylinklabs.watchtower.container-chain": string(oldDifferentScopeID),
				},
			)

			mockClient := mockCleanup.NewMockClient(t)

			mockClient.EXPECT().
				ListContainers(mock.Anything, mock.Anything).
				RunAndReturn(listContainers(oldDifferentScopeContainer, newContainer))
			mockClient.EXPECT().
				StopAndRemoveContainer(mock.Anything, oldDifferentScopeContainer, 10*time.Minute).
				Return(nil).
				Times(1)

			var cleanupImageInfos []RemovedImageInfo

			cleanupOccurred, err := RemoveExcessWatchtowerInstances(newTestLogger(t),
				t.Context(),
				mockClient,
				true,
				"prod", // scope specified
				&cleanupImageInfos,
				newContainer,
			)

			require.NoError(t, err)
			assert.Equal(t, 1, cleanupOccurred)
			assert.Empty(t, cleanupImageInfos)
		})

		t.Run("should validate chain cleanup isolation with multiple scopes", func(t *testing.T) {
			t.Parallel()

			// Multiple containers in different scopes with chains
			prodOldID := container.ContainerID("prod-old")

			prodOldContainer := createMockContainer(
				string(prodOldID),
				"watchtower-prod-old",
				"watchtower:latest",
				true,
				false,
				time.Now().Add(-time.Hour),
				map[string]string{
					"com.centurylinklabs.watchtower":       "true",
					"com.centurylinklabs.watchtower.scope": "prod",
				},
			)

			prodNewContainer := createMockContainer(
				"prod-new",
				"watchtower-prod-new",
				"watchtower:latest",
				true,
				false,
				time.Now(),
				map[string]string{
					"com.centurylinklabs.watchtower":                 "true",
					"com.centurylinklabs.watchtower.scope":           "prod",
					"com.centurylinklabs.watchtower.container-chain": string(prodOldID),
				},
			)

			mockClient := mockCleanup.NewMockClient(t)

			mockClient.EXPECT().
				ListContainers(mock.Anything, mock.Anything).
				RunAndReturn(listContainers(prodOldContainer, prodNewContainer))
			mockClient.EXPECT().
				StopAndRemoveContainer(mock.Anything, prodOldContainer, 10*time.Minute).
				Return(nil).
				Times(1)

			// Test cleanup without scope filter - should clean chained container only
			// Note: unscoped filter excludes containers with scopes, so only chained container is cleaned
			var cleanupImageInfos []RemovedImageInfo

			cleanupOccurred, err := RemoveExcessWatchtowerInstances(newTestLogger(t),
				t.Context(),
				mockClient,
				true,
				"", // no scope filter
				&cleanupImageInfos,
				prodNewContainer, // Use prod new as current for prod scope
			)

			require.NoError(t, err)
			assert.Equal(t, 1, cleanupOccurred)
			// Only chained container cleaned (scoped containers excluded from unscoped filter)
			assert.Empty(t, cleanupImageInfos)
		})

		t.Run("should clean cross-scope chained containers as parent containers must be removed", func(t *testing.T) {
			t.Parallel()

			// Container with chain referencing different scope - chained containers are parent containers that must be removed
			crossScopeChainContainer := createMockContainer(
				"cross-chain",
				"watchtower-cross",
				"watchtower:latest",
				true,
				false,
				time.Now(),
				map[string]string{
					"com.centurylinklabs.watchtower":                 "true",
					"com.centurylinklabs.watchtower.scope":           "scope-a",
					"com.centurylinklabs.watchtower.container-chain": "id-from-scope-b",
				},
			)

			// Referenced container from different scope - should be cleaned as chained parent
			referencedContainer := createMockContainer(
				"id-from-scope-b",
				"watchtower-referenced",
				"watchtower:old",
				true,
				false,
				time.Now().Add(-time.Hour),
				map[string]string{
					"com.centurylinklabs.watchtower":       "true",
					"com.centurylinklabs.watchtower.scope": "scope-b",
				},
			)

			mockClient := mockCleanup.NewMockClient(t)

			mockClient.EXPECT().
				ListContainers(mock.Anything, mock.Anything).
				RunAndReturn(listContainers(referencedContainer, crossScopeChainContainer))
			mockClient.EXPECT().
				StopAndRemoveContainer(mock.Anything, referencedContainer, 10*time.Minute).
				Return(nil).
				Times(1)

			// Cleanup should clean the referenced container as it's a chained parent container
			var cleanupImageInfos []RemovedImageInfo

			cleanupOccurred, err := RemoveExcessWatchtowerInstances(newTestLogger(t),
				t.Context(),
				mockClient,
				true,
				"scope-a", // Only clean scope-a
				&cleanupImageInfos,
				crossScopeChainContainer,
			)

			require.NoError(t, err)
			assert.Equal(t, 1, cleanupOccurred)
			// Referenced container cleaned as chained parent
			require.Len(t, cleanupImageInfos, 1)
			assert.Equal(t, container.ImageID("watchtower:old"), cleanupImageInfos[0].ImageID)
		})
	})

	t.Run("error scenarios in scoped operations", func(t *testing.T) {
		t.Parallel()

		t.Run("should handle partial failure during scoped cleanup with image removal errors", func(t *testing.T) {
			t.Parallel()

			// The removal retries wait on the synctest clock.
			synctest.Test(t, func(t *testing.T) {
				mockClient := mockCleanup.NewMockClient(t)

				// Create containers in the same scope
				container1 := createMockContainer(
					"scoped-1",
					"watchtower-scoped-1",
					"watchtower:v1",
					true,
					false,
					time.Now().Add(-2*time.Hour),
					map[string]string{
						"com.centurylinklabs.watchtower":       "true",
						"com.centurylinklabs.watchtower.scope": "test-scope",
					},
				)
				container2 := createMockContainer(
					"scoped-2",
					"watchtower-scoped-2",
					"watchtower:v2",
					true,
					false,
					time.Now().Add(-time.Hour),
					map[string]string{
						"com.centurylinklabs.watchtower":       "true",
						"com.centurylinklabs.watchtower.scope": "test-scope",
					},
				)
				currentContainer := createMockContainer(
					"current",
					"watchtower-current",
					"watchtower:latest",
					true,
					false,
					time.Now(),
					map[string]string{
						"com.centurylinklabs.watchtower":       "true",
						"com.centurylinklabs.watchtower.scope": "test-scope",
					},
				)

				mockClient.EXPECT().
					ListContainers(mock.Anything, mock.Anything).
					RunAndReturn(listContainers(container1, container2, currentContainer))
				// Mock partial failures: container1 stops successfully,
				// container2 fails to stop entirely (should prevent all image cleanup)
				mockClient.EXPECT().StopAndRemoveContainer(mock.Anything, container1, 10*time.Minute).Return(nil)
				mockClient.EXPECT().
					StopAndRemoveContainer(mock.Anything, container2, 10*time.Minute).
					Return(errors.New("container stop failed"))

				var cleanupImageInfos []RemovedImageInfo

				cleanupOccurred, err := RemoveExcessWatchtowerInstances(newTestLogger(t),
					t.Context(),
					mockClient,
					true,
					"test-scope",
					&cleanupImageInfos,
					currentContainer,
				)

				require.Error(t, err)
				assert.Contains(t, err.Error(), "1 of 2 instances failed to stop")
				assert.Equal(t, 1, cleanupOccurred)
				// Partial success: one container removed before failure
				assert.Empty(t, cleanupImageInfos)
				// Image info cleared on failure
			})
		})

		t.Run("should maintain state consistency when scoped cleanup encounters mixed errors", func(t *testing.T) {
			t.Parallel()

			// The removal retries wait on the synctest clock.
			synctest.Test(t, func(t *testing.T) {
				mockClient := mockCleanup.NewMockClient(t)

				// Create containers with different error scenarios in same scope
				notFoundContainer := createMockContainer(
					"not-found",
					"watchtower-not-found",
					"watchtower:missing",
					true,
					false,
					time.Now().Add(-time.Hour),
					map[string]string{
						"com.centurylinklabs.watchtower":       "true",
						"com.centurylinklabs.watchtower.scope": "error-scope",
					},
				)
				stopErrorContainer := createMockContainer(
					"stop-error",
					"watchtower-stop-error",
					"watchtower:error",
					true,
					false,
					time.Now().Add(-time.Hour),
					map[string]string{
						"com.centurylinklabs.watchtower":       "true",
						"com.centurylinklabs.watchtower.scope": "error-scope",
					},
				)
				currentContainer := createMockContainer(
					"current-scoped",
					"watchtower-current",
					"watchtower:latest",
					true,
					false,
					time.Now(),
					map[string]string{
						"com.centurylinklabs.watchtower":       "true",
						"com.centurylinklabs.watchtower.scope": "error-scope",
					},
				)

				mockClient.EXPECT().
					ListContainers(mock.Anything, mock.Anything).
					RunAndReturn(listContainers(notFoundContainer, stopErrorContainer, currentContainer))
				// Mock different error types
				mockClient.EXPECT().
					StopAndRemoveContainer(mock.Anything, notFoundContainer, 10*time.Minute).
					Return(cerrdefs.ErrNotFound)
				mockClient.EXPECT().
					StopAndRemoveContainer(mock.Anything, stopErrorContainer, 10*time.Minute).
					Return(errors.New("stop failed"))

				var cleanupImageInfos []RemovedImageInfo

				cleanupOccurred, err := RemoveExcessWatchtowerInstances(newTestLogger(t),
					t.Context(),
					mockClient,
					false, // No image cleanup to focus on container removal
					"error-scope",
					&cleanupImageInfos,
					currentContainer,
				)

				require.Error(t, err)
				assert.Contains(t, err.Error(), "1 of 2 instances failed to stop")
				assert.Equal(t, 1, cleanupOccurred)
				// Partial success: one container removed before failure
				assert.Empty(t, cleanupImageInfos)
			})
		})

		t.Run("should handle scoped cleanup when image removal is interrupted by container failure", func(t *testing.T) {
			t.Parallel()

			// The removal retries wait on the synctest clock.
			synctest.Test(t, func(t *testing.T) {
				mockClient := mockCleanup.NewMockClient(t)

				successContainer := createMockContainer(
					"success",
					"watchtower-success",
					"watchtower:v1",
					true,
					false,
					time.Now().Add(-time.Hour),
					map[string]string{
						"com.centurylinklabs.watchtower":       "true",
						"com.centurylinklabs.watchtower.scope": "interrupt-scope",
					},
				)
				failureContainer := createMockContainer(
					"failure",
					"watchtower-failure",
					"watchtower:v2",
					true,
					false,
					time.Now().Add(-time.Hour),
					map[string]string{
						"com.centurylinklabs.watchtower":       "true",
						"com.centurylinklabs.watchtower.scope": "interrupt-scope",
					},
				)
				currentContainer := createMockContainer(
					"current-interrupt",
					"watchtower-current",
					"watchtower:latest",
					true,
					false,
					time.Now(),
					map[string]string{
						"com.centurylinklabs.watchtower":       "true",
						"com.centurylinklabs.watchtower.scope": "interrupt-scope",
					},
				)

				mockClient.EXPECT().
					ListContainers(mock.Anything, mock.Anything).
					RunAndReturn(listContainers(successContainer, failureContainer, currentContainer))
				// Success container stops successfully
				mockClient.EXPECT().
					StopAndRemoveContainer(mock.Anything, successContainer, 10*time.Minute).
					Return(nil)
				// Failure container causes interruption (should prevent all image cleanup)
				mockClient.EXPECT().
					StopAndRemoveContainer(mock.Anything, failureContainer, 10*time.Minute).
					Return(errors.New("interruption error"))

				var cleanupImageInfos []RemovedImageInfo

				cleanupOccurred, err := RemoveExcessWatchtowerInstances(newTestLogger(t),
					t.Context(),
					mockClient,
					true,
					"interrupt-scope",
					&cleanupImageInfos,
					currentContainer,
				)

				require.Error(t, err)
				assert.Equal(t, 1, cleanupOccurred) // Partial success before failure
				assert.Empty(t, cleanupImageInfos)
				// Image info cleared on any failure
			})
		})

		t.Run("should ensure scope isolation prevents error propagation across scopes", func(t *testing.T) {
			t.Parallel()

			// The removal retries wait on the synctest clock.
			synctest.Test(t, func(t *testing.T) {
				mockClient := mockCleanup.NewMockClient(t)

				// Scope A container that should fail
				scopeAContainer := createMockContainer(
					"scope-a-fail",
					"watchtower-scope-a",
					"watchtower:fail",
					true,
					false,
					time.Now().Add(-time.Hour),
					map[string]string{
						"com.centurylinklabs.watchtower":       "true",
						"com.centurylinklabs.watchtower.scope": "scope-a",
					},
				)

				currentContainer := createMockContainer(
					"current-a",
					"watchtower-current-a",
					"watchtower:latest",
					true,
					false,
					time.Now(),
					map[string]string{
						"com.centurylinklabs.watchtower":       "true",
						"com.centurylinklabs.watchtower.scope": "scope-a",
					},
				)

				mockClient.EXPECT().
					ListContainers(mock.Anything, mock.Anything).
					RunAndReturn(listContainers(scopeAContainer, currentContainer))
				// Only scope-a operations should occur
				mockClient.EXPECT().
					StopAndRemoveContainer(mock.Anything, scopeAContainer, 10*time.Minute).
					Return(errors.New("scope-a failure"))

				var cleanupImageInfos []RemovedImageInfo

				cleanupOccurred, err := RemoveExcessWatchtowerInstances(newTestLogger(t),
					t.Context(),
					mockClient,
					false,
					"scope-a", // Only clean scope-a
					&cleanupImageInfos,
					currentContainer,
				)

				require.Error(t, err)
				assert.Contains(t, err.Error(), "1 of 1 instances failed to stop")
				assert.Equal(t, 0, cleanupOccurred)
				assert.Empty(t, cleanupImageInfos)
			})
		})
	})
}

// TestRemoveExcessWatchtowerInstances_ScopeAndCurrentContainer verifies that a
// scoped cleanup leaves unscoped instances alone, and that without a current
// container no instance is removed.
func TestRemoveExcessWatchtowerInstances_ScopeAndCurrentContainer(t *testing.T) {
	t.Parallel()

	t.Run("should not clean up unscoped instances when scope is specified", func(t *testing.T) {
		t.Parallel()

		client := mockUpdate.CreateFakeClient(
			&mockUpdate.TestData{
				Containers: []*container.Container{
					mockUpdate.CreateMockContainerWithConfig(
						"watchtower-scoped",
						"/watchtower-scoped",
						"watchtower:latest",
						true,
						false,
						time.Now().Add(-time.Hour),
						&dockerContainer.Config{
							Labels: map[string]string{
								"com.centurylinklabs.watchtower":       "true",
								"com.centurylinklabs.watchtower.scope": "prod",
							},
						},
					),
					mockUpdate.CreateMockContainerWithConfig(
						"watchtower-unscoped",
						"/watchtower-unscoped",
						"watchtower:old",
						true,
						false,
						time.Now(),
						&dockerContainer.Config{
							Labels: map[string]string{
								"com.centurylinklabs.watchtower": "true",
							},
						},
					),
				},
			},
			false,
			false,
		)

		var cleanupImageInfos []RemovedImageInfo

		cleanupOccurred, err := RemoveExcessWatchtowerInstances(newTestLogger(t),
			t.Context(),
			client,
			true, // cleanup=true
			"prod",
			&cleanupImageInfos,
			nil, // no current container in this test context
		)
		require.NoError(t, err)
		assert.Equal(t, 0, cleanupOccurred)
		assert.Equal(t, int32(0), client.TestData.StopContainerCount.Load(), "StopContainer should not be called for unscoped container")
		assert.Empty(t, cleanupImageInfos, "No cleanup should occur for unscoped container")
		assert.Equal(t, int32(0), client.TestData.TriedToRemoveImageCount.Load(), "RemoveImageByID should not be called for unscoped container")
	})

	t.Run("should not perform cleanup when currentContainer is nil", func(t *testing.T) {
		t.Parallel()

		client := mockUpdate.CreateFakeClient(
			&mockUpdate.TestData{
				Containers: []*container.Container{
					mockUpdate.CreateMockContainerWithConfig(
						"old",
						"/watchtower",
						"watchtower:latest",
						true,
						false,
						time.Now().Add(-time.Hour),
						&dockerContainer.Config{
							Labels: map[string]string{"com.centurylinklabs.watchtower": "true"},
						},
					),
					mockUpdate.CreateMockContainerWithConfig(
						"new",
						"/watchtower",
						"watchtower:latest",
						true,
						false,
						time.Now(),
						&dockerContainer.Config{
							Labels: map[string]string{"com.centurylinklabs.watchtower": "true"},
						},
					),
				},
			},
			false,
			false,
		)

		var cleanupImageInfos []RemovedImageInfo

		cleanupOccurred, err := RemoveExcessWatchtowerInstances(newTestLogger(t),
			t.Context(),
			client,
			true,
			"",
			&cleanupImageInfos,
			nil,
		)
		require.NoError(t, err)
		assert.Equal(t, 0, cleanupOccurred)
		assert.Empty(t, cleanupImageInfos, "No cleanup when no current container")
		assert.Equal(t, int32(0), client.TestData.TriedToRemoveImageCount.Load())
	})
}

// TestRemoveExcessWatchtowerInstances_ListingFailure checks that a failed
// container listing removes nothing and returns the client's error unchanged,
// since that error already names the failed listing.
func TestRemoveExcessWatchtowerInstances_ListingFailure(t *testing.T) {
	t.Parallel()

	listErr := errors.New("failed to list containers: connection refused")

	mockClient := mockCleanup.NewMockClient(t)
	mockClient.EXPECT().ListContainers(mock.Anything, mock.Anything).Return(nil, listErr).Once()

	var cleanupImageInfo []RemovedImageInfo

	cleanupOccurred, err := RemoveExcessWatchtowerInstances(newTestLogger(t),
		t.Context(),
		mockClient,
		true,
		"",
		&cleanupImageInfo,
		nil,
	)

	require.ErrorIs(t, err, listErr)
	require.EqualError(t, err, listErr.Error())
	assert.Equal(t, 0, cleanupOccurred)
	assert.Empty(t, cleanupImageInfo)
}

// TestRemoveExcessWatchtowerInstances_CurrentWithoutImage verifies that the
// chain of a current container inspected without its image is checked against
// the image of the listed one. The predecessor in another scope is removed only
// when the chain that names it doesn't come from the image.
func TestRemoveExcessWatchtowerInstances_CurrentWithoutImage(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		// imageLabels are the labels the current container's image supplies.
		imageLabels map[string]string
		wantRemoved int
	}{
		{name: "chain of the container", wantRemoved: 1},
		{name: "chain from the image", imageLabels: map[string]string{labels.ContainerChain: chainOldAID}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			current := []containerfixture.Update{
				containerfixture.WithID(chainCurrentID),
				containerfixture.WithName("/watchtower"),
				containerfixture.WithLabels(map[string]string{labels.Watchtower: "true", labels.ContainerChain: chainOldAID}),
				containerfixture.WithImageLabels(tt.imageLabels),
			}
			other := modelfixture.Container(
				containerfixture.WithID(chainOldAID),
				containerfixture.WithName("/watchtower-other"),
				containerfixture.WithLabels(map[string]string{labels.Watchtower: "true", labels.Scope: "other"}),
			)

			// The mock fails the test on a removal it doesn't expect.
			client := mockCleanup.NewMockClient(t)
			client.EXPECT().ListContainers(mock.Anything, mock.Anything).
				RunAndReturn(listContainers(modelfixture.Container(current...), other))

			if tt.wantRemoved > 0 {
				client.EXPECT().StopAndRemoveContainer(mock.Anything, other, mock.Anything).Return(nil).Once()
			}

			removed, err := RemoveExcessWatchtowerInstances(newTestLogger(t), t.Context(), client, false, "", nil,
				modelfixture.ContainerWithoutImageInfo(current...))
			require.NoError(t, err)
			assert.Equal(t, tt.wantRemoved, removed)
		})
	}
}

// TestRemoveExcessWatchtowerInstances_KeepsNetworkOwner verifies that startup
// cleanup keeps the instance whose network the current container joins, also
// through another container, and still removes another instance in the scope.
func TestRemoveExcessWatchtowerInstances_KeepsNetworkOwner(t *testing.T) {
	t.Parallel()

	instance := func(id, name string, extra ...containerfixture.Update) *container.Container {
		return modelfixture.Container(append([]containerfixture.Update{
			containerfixture.WithID(id),
			containerfixture.WithName(name),
			containerfixture.WithLabels(map[string]string{labels.Watchtower: "true"}),
		}, extra...)...)
	}
	networkOwner := instance(chainOldAID, "/vpn")
	other := instance(chainOldBID, "/watchtower-other")
	// app is a workload in the network of networkOwner.
	app := modelfixture.Container(
		containerfixture.WithID(strings.Repeat("e", 64)),
		containerfixture.WithName("/app"),
		containerfixture.WithNetworkMode("container:vpn"),
	)

	tests := []struct {
		name string
		// currentName is the name of the current container.
		currentName string
		// chain is the chain label of the current container.
		chain string
		// networkMode is the network mode of the current container.
		networkMode string
		// others are the listed containers besides the current one.
		others []*container.Container
		// wantRemoved is the removed instance, or nil for none.
		wantRemoved *container.Container
	}{
		{
			name:        "beside another instance",
			currentName: "/watchtower",
			networkMode: "container:vpn",
			others:      []*container.Container{networkOwner, other},
			wantRemoved: other,
		},
		{
			name:        "joined through another container",
			currentName: "/watchtower",
			networkMode: "container:app",
			others:      []*container.Container{networkOwner, app, other},
			wantRemoved: other,
		},
		{
			name:        "named by the chain label",
			currentName: "/watchtower",
			chain:       chainOldAID,
			networkMode: "container:vpn",
			others:      []*container.Container{networkOwner},
		},
		{
			// An old container counts another instance in its scope as its
			// replacement. The network owner isn't one.
			name:        "beside an old current container",
			currentName: "/watchtower-old-" + chainCurrentID[:12],
			networkMode: "container:vpn",
			others:      []*container.Container{networkOwner},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			current := instance(chainCurrentID, tt.currentName,
				containerfixture.WithNetworkMode(tt.networkMode),
				containerfixture.WithLabels(map[string]string{labels.Watchtower: "true", labels.ContainerChain: tt.chain}))

			// The mock fails the test on a removal it doesn't expect.
			client := mockCleanup.NewMockClient(t)
			client.EXPECT().ListContainers(mock.Anything, mock.Anything).
				RunAndReturn(listContainers(append(tt.others, current)...))

			wantCount := 0

			if tt.wantRemoved != nil {
				client.EXPECT().StopAndRemoveContainer(mock.Anything, tt.wantRemoved, mock.Anything).Return(nil).Once()

				wantCount = 1
			}

			removed, err := RemoveExcessWatchtowerInstances(newTestLogger(t), t.Context(), client, false, "", nil, current)
			require.NoError(t, err)
			assert.Equal(t, wantCount, removed)
		})
	}
}

// TestRemoveExcessWatchtowerInstances_LeavesOrchestratorsRunning verifies that
// startup cleanup leaves an ephemeral orchestrator running. The orchestrator
// carries the Watchtower image's label and no scope label, and after starting
// the replacement it still removes the old container and image.
func TestRemoveExcessWatchtowerInstances_LeavesOrchestratorsRunning(t *testing.T) {
	t.Parallel()

	const (
		orchestratorID = "e100000000000000000000000000000000000000000000000000000000000000"
		successorID    = "e200000000000000000000000000000000000000000000000000000000000000"
		oldID          = "e300000000000000000000000000000000000000000000000000000000000000"
	)

	orchestrator := chainTestContainer(orchestratorID, "watchtower-orchestrator-"+oldID, map[string]string{
		"com.centurylinklabs.watchtower":                        "true",
		"com.centurylinklabs.watchtower.ephemeral-orchestrator": "true",
	})

	t.Run("beside the current instance", func(t *testing.T) {
		t.Parallel()

		current := chainTestContainer(chainCurrentID, "watchtower", map[string]string{"com.centurylinklabs.watchtower": "true"})
		excess := chainTestContainer(chainOldAID, "watchtower-a", map[string]string{"com.centurylinklabs.watchtower": "true"})

		// The mock fails the test on any other stop.
		client := mockCleanup.NewMockClient(t)
		client.EXPECT().ListContainers(mock.Anything, mock.Anything).RunAndReturn(listContainers(current, orchestrator, excess))
		client.EXPECT().StopAndRemoveContainer(mock.Anything, excess, mock.Anything).Return(nil).Once()

		removed, err := RemoveExcessWatchtowerInstances(newTestLogger(t), t.Context(), client, false, "", nil, current)
		require.NoError(t, err)
		assert.Equal(t, 1, removed)
	})

	t.Run("listed before an old predecessor's successor", func(t *testing.T) {
		t.Parallel()

		// Detection selected the old predecessor, so cleanup keeps the first
		// instance in its scope as the successor and must not mistake the
		// orchestrator listed before it for that instance.
		old := chainTestContainer(oldID, "watchtower-old-e30000000000", map[string]string{"com.centurylinklabs.watchtower": "true"})
		successor := chainTestContainer(successorID, "watchtower", map[string]string{"com.centurylinklabs.watchtower": "true"})

		client := mockCleanup.NewMockClient(t)
		client.EXPECT().ListContainers(mock.Anything, mock.Anything).RunAndReturn(listContainers(orchestrator, successor, old))
		client.EXPECT().StopAndRemoveContainer(mock.Anything, old, mock.Anything).Return(nil).Once()

		removed, err := RemoveExcessWatchtowerInstances(newTestLogger(t), t.Context(), client, false, "", nil, old)
		require.NoError(t, err)
		assert.Equal(t, 1, removed)
	})
}

// TestRemoveImages verifies that each collected image is removed, and that a
// missing image, a conflict, or a canceled context does not count as a
// failure.
func TestRemoveImages(t *testing.T) {
	t.Parallel()

	t.Run("should do nothing when no images are provided", func(t *testing.T) {
		t.Parallel()

		mockClient := mockCleanup.NewMockClient(t)

		cleaned, err := RemoveImages(newTestLogger(t), t.Context(), mockClient, nil)
		require.NoError(t, err)
		assert.Empty(t, cleaned)
	})

	t.Run("should attempt to remove each image ID", func(t *testing.T) {
		t.Parallel()

		mockClient := mockCleanup.NewMockClient(t)

		cleanedImages := []RemovedImageInfo{
			{ImageID: "image1"},
			{ImageID: "image2"},
			{ImageID: ""}, // empty ID should be skipped
		}

		mockClient.EXPECT().RemoveImageByID(t.Context(), container.ImageID("image1"), []string{""}).Return(nil)
		mockClient.EXPECT().RemoveImageByID(mock.Anything, container.ImageID("image2"), []string{""}).Return(nil)

		cleaned, err := RemoveImages(newTestLogger(t), t.Context(), mockClient, cleanedImages)
		require.NoError(t, err)
		require.Len(t, cleaned, 2)
		assert.Equal(t, container.ImageID("image1"), cleaned[0].ImageID)
		assert.Equal(t, container.ImageID("image2"), cleaned[1].ImageID)
	})

	// Each container that used a removed image gets its own line and its own
	// returned entry. A split notification for that container then carries the
	// line. A failed removal logs and returns none.
	t.Run("should log the removal once for each container that used the image", func(t *testing.T) {
		t.Parallel()

		log, logs := logcapture.NewJSON(zerolog.InfoLevel)
		mockClient := mockCleanup.NewMockClient(t)

		images := []RemovedImageInfo{
			{ImageID: "sha256:0123456789abcdef", ImageName: "org/app:1", ContainerName: "app-a"},
			{ImageID: "sha256:0123456789abcdef", ImageName: "org/app:1", ContainerName: "app-b"},
			{ImageID: "sha256:fedcba9876543210", ImageName: "org/db:2", ContainerName: "db"},
		}

		mockClient.EXPECT().RemoveImageByID(mock.Anything, container.ImageID("sha256:0123456789abcdef"), []string{"org/app:1"}).
			Return(nil).Once()
		mockClient.EXPECT().RemoveImageByID(mock.Anything, container.ImageID("sha256:fedcba9876543210"), []string{"org/db:2"}).
			Return(errors.New("image removal failed")).Once()

		removed, err := RemoveImages(log, t.Context(), mockClient, images)
		require.Error(t, err)
		assert.Equal(t, images[:2], removed)

		type entry struct {
			Message       string `json:"message"`
			ContainerName string `json:"container_name"`
			ImageName     string `json:"image_name"`
			ImageID       string `json:"image_id"`
		}

		var removals []entry

		for _, logged := range logcapture.Entries[entry](t, logs.String()) {
			if logged.Message == logging.RemovingImage {
				removals = append(removals, logged)
			}
		}

		assert.Equal(t, []entry{
			{Message: logging.RemovingImage, ContainerName: "app-a", ImageName: "org/app:1", ImageID: "0123456789ab"},
			{Message: logging.RemovingImage, ContainerName: "app-b", ImageName: "org/app:1", ImageID: "0123456789ab"},
		}, removals)
	})

	t.Run("should return error when image removal fails", func(t *testing.T) {
		t.Parallel()

		mockClient := mockCleanup.NewMockClient(t)

		cleanedImages := []RemovedImageInfo{
			{ImageID: "image1"},
			{ImageID: "image2"},
		}

		mockClient.EXPECT().RemoveImageByID(t.Context(), container.ImageID("image1"), []string{""}).Return(nil)
		mockClient.EXPECT().
			RemoveImageByID(t.Context(), container.ImageID("image2"), []string{""}).
			Return(errors.New("image removal failed"))

		cleaned, err := RemoveImages(newTestLogger(t), t.Context(), mockClient, cleanedImages)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "errors occurred during image cleanup")
		require.Len(t, cleaned, 1)
		assert.Equal(t, container.ImageID("image1"), cleaned[0].ImageID)
	})

	t.Run("should treat 'not found' errors as non-errors and not add to cleaned", func(t *testing.T) {
		t.Parallel()

		mockClient := mockCleanup.NewMockClient(t)

		cleanedImages := []RemovedImageInfo{
			{ImageID: "image1"},
			{ImageID: "image2"},
		}

		mockClient.EXPECT().RemoveImageByID(t.Context(), container.ImageID("image1"), []string{""}).Return(nil)
		mockClient.EXPECT().
			RemoveImageByID(t.Context(), container.ImageID("image2"), []string{""}).
			Return(cerrdefs.ErrNotFound)

		cleaned, err := RemoveImages(newTestLogger(t), t.Context(), mockClient, cleanedImages)
		require.NoError(t, err)
		require.Len(t, cleaned, 1)
		assert.Equal(t, container.ImageID("image1"), cleaned[0].ImageID)
	})

	t.Run("should pass each image name that used the image once", func(t *testing.T) {
		t.Parallel()

		mockClient := mockCleanup.NewMockClient(t)
		mockClient.EXPECT().
			RemoveImageByID(t.Context(), container.ImageID("image1"), []string{"app:latest", "app:1.0"}).
			Return(nil).Once()

		cleaned, err := RemoveImages(newTestLogger(t), t.Context(), mockClient, []RemovedImageInfo{
			{ImageID: "image1", ImageName: "app:latest", ContainerName: "web"},
			{ImageID: "image1", ImageName: "app:1.0", ContainerName: "worker"},
			{ImageID: "image1", ImageName: "app:latest", ContainerName: "cron"},
		})
		require.NoError(t, err)
		assert.Len(t, cleaned, 3)
	})

	t.Run("should skip an image that a tag keeps and not add it to cleaned", func(t *testing.T) {
		t.Parallel()

		mockClient := mockCleanup.NewMockClient(t)
		mockClient.EXPECT().
			RemoveImageByID(t.Context(), container.ImageID("image1"), []string{"app:latest"}).
			Return(containerImage.ErrImageTagged).Once()

		cleaned, err := RemoveImages(newTestLogger(t), t.Context(), mockClient, []RemovedImageInfo{
			{ImageID: "image1", ImageName: "app:latest"},
		})
		require.NoError(t, err)
		assert.Empty(t, cleaned)
	})

	t.Run("should treat context cancellation as a non-error and not add to cleaned", func(t *testing.T) {
		t.Parallel()

		mockClient := mockCleanup.NewMockClient(t)

		cleanedImages := []RemovedImageInfo{
			{ImageID: "image1", ImageName: "image1"},
			{ImageID: "image2", ImageName: "image2"},
		}

		mockClient.EXPECT().RemoveImageByID(mock.Anything, container.ImageID("image1"), []string{"image1"}).Return(nil)
		mockClient.EXPECT().
			RemoveImageByID(t.Context(), container.ImageID("image2"), []string{"image2"}).
			Return(context.Canceled)

		cleaned, err := RemoveImages(newTestLogger(t), t.Context(), mockClient, cleanedImages)
		require.NoError(t, err)
		require.Len(t, cleaned, 1)
		assert.Equal(t, container.ImageID("image1"), cleaned[0].ImageID)
	})

	t.Run("should treat a canceled context cause that is not context.Canceled as a non-error", func(t *testing.T) {
		t.Parallel()

		mockClient := mockCleanup.NewMockClient(t)

		cleanedImages := []RemovedImageInfo{
			{ImageID: "image1", ImageName: "image1"},
		}

		canceledCtx, cancel := context.WithCancelCause(t.Context())
		cancel(errors.New("terminated signal received"))

		mockClient.EXPECT().
			RemoveImageByID(canceledCtx, container.ImageID("image1"), []string{"image1"}).
			Return(errors.New("cannot verify image usage: terminated signal received"))

		cleaned, err := RemoveImages(newTestLogger(t), canceledCtx, mockClient, cleanedImages)
		require.NoError(t, err)
		assert.Empty(t, cleaned)
	})

	t.Run("should treat 'conflict' errors as non-errors and not add to cleaned", func(t *testing.T) {
		t.Parallel()

		mockClient := mockCleanup.NewMockClient(t)

		cleanedImages := []RemovedImageInfo{
			{ImageID: "image1", ImageName: "image1"},
			{ImageID: "image2", ImageName: "image2"},
		}

		mockClient.EXPECT().RemoveImageByID(mock.Anything, container.ImageID("image1"), []string{"image1"}).Return(nil)
		mockClient.EXPECT().
			RemoveImageByID(t.Context(), container.ImageID("image2"), []string{"image2"}).
			Return(cerrdefs.ErrConflict)

		cleaned, err := RemoveImages(newTestLogger(t), t.Context(), mockClient, cleanedImages)
		require.NoError(t, err)
		require.Len(t, cleaned, 1)
		assert.Equal(t, container.ImageID("image1"), cleaned[0].ImageID)
	})
}

// Test_removeExcessContainers verifies that excess instances are removed and
// their images collected only when asked, and that removal is retried until it
// succeeds, the attempts run out, or the context is canceled.
func Test_removeExcessContainers(t *testing.T) {
	t.Parallel()

	t.Run("removeImageInfos is nil", func(t *testing.T) {
		t.Parallel()

		t.Run("should remove the images of removed instances right away", func(t *testing.T) {
			t.Parallel()

			mockClient := mockCleanup.NewMockClient(t)

			excessContainer := createMockContainer(
				"excess",
				"excess",
				"image1",
				true,
				false,
				time.Now().Add(-time.Hour),
				map[string]string{},
			)
			currentContainer := createMockContainer(
				"current",
				"current",
				"image2",
				true,
				false,
				time.Now(),
				map[string]string{},
			)

			mockClient.EXPECT().StopAndRemoveContainer(t.Context(), excessContainer, 10*time.Minute).Return(nil)
			mockClient.EXPECT().
				RemoveImageByID(t.Context(), container.ImageID("image1"), []string{"image1:latest"}).
				Return(nil)

			removed, err := removeExcessContainers(newTestLogger(t),
				t.Context(),
				mockClient,
				[]*container.Container{excessContainer},
				true,
				currentContainer,
				nil,
			)

			require.NoError(t, err)
			assert.Equal(t, 1, removed)
		})

		t.Run("should log removeImages errors and still report the removed instances", func(t *testing.T) {
			t.Parallel()

			mockClient := mockCleanup.NewMockClient(t)

			excessContainer1 := createMockContainer(
				"excess1",
				"excess1",
				"image1",
				true,
				false,
				time.Now().Add(-time.Hour),
				map[string]string{},
			)
			excessContainer2 := createMockContainer(
				"excess2",
				"excess2",
				"image2",
				true,
				false,
				time.Now().Add(-time.Hour),
				map[string]string{},
			)
			currentContainer := createMockContainer(
				"current",
				"current",
				"image3",
				true,
				false,
				time.Now(),
				map[string]string{},
			)

			mockClient.EXPECT().StopAndRemoveContainer(mock.Anything, excessContainer1, 10*time.Minute).Return(nil)
			mockClient.EXPECT().StopAndRemoveContainer(mock.Anything, excessContainer2, 10*time.Minute).Return(nil)
			mockClient.EXPECT().
				RemoveImageByID(mock.Anything, container.ImageID("image1"), []string{"image1:latest"}).
				Return(nil)
			mockClient.EXPECT().
				RemoveImageByID(mock.Anything, container.ImageID("image2"), []string{"image2:latest"}).
				Return(errors.New("remove failed"))

			removed, err := removeExcessContainers(newTestLogger(t),
				t.Context(),
				mockClient,
				[]*container.Container{excessContainer1, excessContainer2},
				true,
				currentContainer,
				nil,
			)

			require.NoError(t, err)
			assert.Equal(t, 2, removed)
		})
	})

	t.Run("removeImageInfos is not nil", func(t *testing.T) {
		t.Parallel()

		t.Run("should append to provided slice without removing the images", func(t *testing.T) {
			t.Parallel()

			mockClient := mockCleanup.NewMockClient(t)

			excessContainer := createMockContainer(
				"excess",
				"excess",
				"image1",
				true,
				false,
				time.Now().Add(-time.Hour),
				map[string]string{},
			)
			currentContainer := createMockContainer(
				"current",
				"current",
				"image2",
				true,
				false,
				time.Now(),
				map[string]string{},
			)

			var removeInfos []RemovedImageInfo

			mockClient.EXPECT().StopAndRemoveContainer(t.Context(), excessContainer, 10*time.Minute).Return(nil)

			removed, err := removeExcessContainers(newTestLogger(t),
				t.Context(),
				mockClient,
				[]*container.Container{excessContainer},
				true,
				currentContainer,
				&removeInfos,
			)

			require.NoError(t, err)
			assert.Equal(t, 1, removed)
			require.Len(t, removeInfos, 1)
			assert.Equal(t, container.ImageID("image1"), removeInfos[0].ImageID)
		})
	})

	t.Run("cleanupImages is false", func(t *testing.T) {
		t.Parallel()

		t.Run("should not call removeImages", func(t *testing.T) {
			t.Parallel()

			mockClient := mockCleanup.NewMockClient(t)

			excessContainer := createMockContainer(
				"excess",
				"excess",
				"image1",
				true,
				false,
				time.Now().Add(-time.Hour),
				map[string]string{},
			)
			currentContainer := createMockContainer(
				"current",
				"current",
				"image2",
				true,
				false,
				time.Now(),
				map[string]string{},
			)

			var removeInfos []RemovedImageInfo

			mockClient.EXPECT().StopAndRemoveContainer(mock.Anything, excessContainer, 10*time.Minute).Return(nil)
			// No RemoveImageByID expected

			removed, err := removeExcessContainers(newTestLogger(t),
				t.Context(),
				mockClient,
				[]*container.Container{excessContainer},
				false,
				currentContainer,
				&removeInfos,
			)

			require.NoError(t, err)
			assert.Equal(t, 1, removed)
			assert.Empty(t, removeInfos)
		})
	})

	t.Run("context cancellation during retry delay", func(t *testing.T) {
		t.Parallel()

		t.Run("should return immediately when context is canceled during retry delay", func(t *testing.T) {
			t.Parallel()

			mockClient := mockCleanup.NewMockClient(t)

			excessContainer := createMockContainer(
				"excess",
				"excess",
				"image1",
				true,
				false,
				time.Now().Add(-time.Hour),
				map[string]string{},
			)
			currentContainer := createMockContainer(
				"current",
				"current",
				"image2",
				true,
				false,
				time.Now(),
				map[string]string{},
			)

			// Create a canceled context
			ctx, cancel := context.WithCancel(t.Context())
			// Cancel immediately to simulate cancellation during retry delay
			cancel()

			// First call fails, triggering retry with context cancellation
			mockClient.EXPECT().
				StopAndRemoveContainer(mock.Anything, excessContainer, 10*time.Minute).
				Return(errors.New("container stop failed")).
				Times(1)

			removed, err := removeExcessContainers(newTestLogger(t),
				ctx,
				mockClient,
				[]*container.Container{excessContainer},
				false,
				currentContainer,
				nil,
			)

			require.Error(t, err)
			assert.Contains(t, err.Error(), "context canceled during retry delay")
			assert.Equal(t, 0, removed)
		})

		t.Run("should return immediately when context times out during retry delay", func(t *testing.T) {
			t.Parallel()

			mockClient := mockCleanup.NewMockClient(t)

			excessContainer := createMockContainer(
				"excess",
				"excess",
				"image1",
				true,
				false,
				time.Now().Add(-time.Hour),
				map[string]string{},
			)
			currentContainer := createMockContainer(
				"current",
				"current",
				"image2",
				true,
				false,
				time.Now(),
				map[string]string{},
			)

			// An already-expired deadline is done before the retry loop's
			// select statement runs.
			ctx, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
			defer cancel()

			// First call fails, triggering retry with expired context
			mockClient.EXPECT().
				StopAndRemoveContainer(mock.Anything, excessContainer, 10*time.Minute).
				Return(errors.New("container stop failed")).
				Times(1)

			removed, err := removeExcessContainers(newTestLogger(t),
				ctx,
				mockClient,
				[]*container.Container{excessContainer},
				false,
				currentContainer,
				nil,
			)

			require.ErrorIs(t, err, context.DeadlineExceeded)
			assert.Contains(t, err.Error(), "during retry delay")
			assert.Equal(t, 0, removed)
		})

		t.Run("should proceed with retry after delay when context is not canceled", func(t *testing.T) {
			t.Parallel()

			// The removal retries wait on the synctest clock.
			synctest.Test(t, func(t *testing.T) {
				mockClient := mockCleanup.NewMockClient(t)

				excessContainer := createMockContainer(
					"excess",
					"excess",
					"image1",
					true,
					false,
					time.Now().Add(-time.Hour),
					map[string]string{},
				)
				currentContainer := createMockContainer(
					"current",
					"current",
					"image2",
					true,
					false,
					time.Now(),
					map[string]string{},
				)

				// First call fails, second call succeeds after retry delay
				mockClient.EXPECT().
					StopAndRemoveContainer(mock.Anything, excessContainer, 10*time.Minute).
					Return(errors.New("container stop failed")).
					Times(1)
				mockClient.EXPECT().
					StopAndRemoveContainer(mock.Anything, excessContainer, 10*time.Minute).
					Return(nil).
					Times(1)

				removed, err := removeExcessContainers(newTestLogger(t),
					t.Context(),
					mockClient,
					[]*container.Container{excessContainer},
					false,
					currentContainer,
					nil,
				)

				require.NoError(t, err)
				assert.Equal(t, 1, removed)
			})
		})

		t.Run("should retry multiple times before succeeding when context is not canceled", func(t *testing.T) {
			t.Parallel()

			// The removal retries wait on the synctest clock.
			synctest.Test(t, func(t *testing.T) {
				mockClient := mockCleanup.NewMockClient(t)

				excessContainer := createMockContainer(
					"excess",
					"excess",
					"image1",
					true,
					false,
					time.Now().Add(-time.Hour),
					map[string]string{},
				)
				currentContainer := createMockContainer(
					"current",
					"current",
					"image2",
					true,
					false,
					time.Now(),
					map[string]string{},
				)

				// First two attempts fail, third attempt succeeds
				mockClient.EXPECT().
					StopAndRemoveContainer(mock.Anything, excessContainer, 10*time.Minute).
					Return(errors.New("container stop failed")).
					Times(2)
				mockClient.EXPECT().
					StopAndRemoveContainer(mock.Anything, excessContainer, 10*time.Minute).
					Return(nil).
					Times(1)

				removed, err := removeExcessContainers(newTestLogger(t),
					t.Context(),
					mockClient,
					[]*container.Container{excessContainer},
					false,
					currentContainer,
					nil,
				)

				require.NoError(t, err)
				assert.Equal(t, 1, removed)
			})
		})

		t.Run("should fail after max attempts when context is never canceled", func(t *testing.T) {
			t.Parallel()

			// The removal retries wait on the synctest clock.
			synctest.Test(t, func(t *testing.T) {
				mockClient := mockCleanup.NewMockClient(t)

				excessContainer := createMockContainer(
					"excess",
					"excess",
					"image1",
					true,
					false,
					time.Now().Add(-time.Hour),
					map[string]string{},
				)
				currentContainer := createMockContainer(
					"current",
					"current",
					"image2",
					true,
					false,
					time.Now(),
					map[string]string{},
				)

				// All attempts fail
				mockClient.EXPECT().
					StopAndRemoveContainer(mock.Anything, excessContainer, 10*time.Minute).
					Return(errors.New("container stop failed")).
					Times(maxRemovalAttempts)

				removed, err := removeExcessContainers(newTestLogger(t),
					t.Context(),
					mockClient,
					[]*container.Container{excessContainer},
					false,
					currentContainer,
					nil,
				)

				require.Error(t, err)
				assert.Contains(t, err.Error(), "1 of 1 instances failed to stop")
				assert.Equal(t, 0, removed)
			})
		})
	})
}

// Test_containerNames verifies that the names of a container list are returned
// in order.
func Test_containerNames(t *testing.T) {
	t.Parallel()

	t.Run("should return empty slice for empty container list", func(t *testing.T) {
		t.Parallel()

		containers := []*container.Container{}
		result := containerNames(containers)
		assert.Empty(t, result)
	})

	t.Run("should return container names", func(t *testing.T) {
		t.Parallel()

		container1 := createMockContainer("id1", "name1", "image1", true, false, time.Now(), nil)
		container2 := createMockContainer("id2", "name2", "image2", true, false, time.Now(), nil)

		containers := []*container.Container{container1, container2}
		result := containerNames(containers)
		assert.Equal(t, []string{"name1", "name2"}, result)
	})
}

// Test_deduplicateByImageID verifies that cleanup entries keep only the first
// entry for each image ID, in order.
func Test_deduplicateByImageID(t *testing.T) {
	t.Parallel()

	t.Run("should return empty slice for empty input", func(t *testing.T) {
		t.Parallel()

		result := deduplicateByImageID([]RemovedImageInfo{})
		assert.Empty(t, result)
	})

	t.Run("should return all entries when all ImageIDs are unique", func(t *testing.T) {
		t.Parallel()

		images := []RemovedImageInfo{
			{ImageID: container.ImageID("sha256:aaa"), ContainerName: "container-a"},
			{ImageID: container.ImageID("sha256:bbb"), ContainerName: "container-b"},
		}

		result := deduplicateByImageID(images)
		require.Len(t, result, 2)
		assert.Equal(t, container.ImageID("sha256:aaa"), result[0].ImageID)
		assert.Equal(t, container.ImageID("sha256:bbb"), result[1].ImageID)
	})

	t.Run("should keep only first occurrence when ImageIDs are duplicated", func(t *testing.T) {
		t.Parallel()

		images := []RemovedImageInfo{
			{ImageID: container.ImageID("sha256:aaa"), ContainerName: "container-a"},
			{ImageID: container.ImageID("sha256:aaa"), ContainerName: "container-b"},
		}

		result := deduplicateByImageID(images)
		require.Len(t, result, 1)
		// Should keep the first occurrence with container-a
		assert.Equal(t, "container-a", result[0].ContainerName)
	})

	t.Run("should handle mixed unique and duplicate ImageIDs", func(t *testing.T) {
		t.Parallel()

		images := []RemovedImageInfo{
			{ImageID: container.ImageID("sha256:aaa"), ContainerName: "container-a"},
			{ImageID: container.ImageID("sha256:bbb"), ContainerName: "container-b"},
			{ImageID: container.ImageID("sha256:aaa"), ContainerName: "container-c"},
			{ImageID: container.ImageID("sha256:ccc"), ContainerName: "container-d"},
		}

		result := deduplicateByImageID(images)
		require.Len(t, result, 3)
		assert.Equal(t, container.ImageID("sha256:aaa"), result[0].ImageID)
		assert.Equal(t, "container-a", result[0].ContainerName)
		assert.Equal(t, container.ImageID("sha256:bbb"), result[1].ImageID)
		assert.Equal(t, container.ImageID("sha256:ccc"), result[2].ImageID)
	})
}

// createMockContainer is a helper function to create a mock container for testing.
//
//nolint:unparam // running parameter is intentionally fixed for test purposes
func createMockContainer(
	id, name, image string,
	running, restarting bool,
	created time.Time,
	labels map[string]string,
) *container.Container {
	if labels == nil {
		labels = make(map[string]string)
	}

	content := dockerContainer.InspectResponse{
		ID:    id,
		Image: image,
		Name:  name,
		State: &dockerContainer.State{
			Running:    running,
			Restarting: restarting,
		},
		Created: created.Format(time.RFC3339Nano),
		HostConfig: &dockerContainer.HostConfig{
			PortBindings: dockerNetwork.PortMap{},
		},
		Config: &dockerContainer.Config{
			Image:        image,
			Labels:       labels,
			ExposedPorts: dockerNetwork.PortSet{},
		},
	}

	imageInfo := &dockerImage.InspectResponse{
		ID: image,
		RepoDigests: []string{
			image + "@sha256:" + strings.ReplaceAll(image, ":", "_"),
		},
		Config: &dockerspec.DockerOCIImageConfig{},
	}

	return container.NewContainer(nil, &content, imageInfo)
}

// createMockCreatedContainer creates a Watchtower container in the "created" state,
// simulating a container that was created but never started during a failed self-update.
// Its image is "watchtower:latest".
func createMockCreatedContainer(
	id, name string,
	created time.Time,
	labels map[string]string,
) *container.Container {
	c := createMockContainer(id, name, "watchtower:latest", false, false, created, labels)

	info := c.ContainerInfo()
	if info != nil && info.State != nil {
		info.State.Status = dockerContainer.StateCreated
	}

	return c
}

// currentWatchtowerContainer returns the running Watchtower container with the
// ID "current-id". An empty scope leaves it unscoped.
func currentWatchtowerContainer(scope string) *container.Container {
	return createMockContainer("current-id", "watchtower", "watchtower:current", true, false, time.Now(), watchtowerLabels(scope))
}

// watchtowerLabels returns the labels of a Watchtower container in scope.
//
// Parameters:
//   - scope: Scope label value, empty for no scope label.
//
// Returns:
//   - map[string]string: The Watchtower label, and the scope label when scope is set.
func watchtowerLabels(scope string) map[string]string {
	containerLabels := map[string]string{"com.centurylinklabs.watchtower": "true"}
	if scope != "" {
		containerLabels["com.centurylinklabs.watchtower.scope"] = scope
	}

	return containerLabels
}

// newLeftoverClient returns a client mock without a running orchestrator, which
// lets the cleanup of old Watchtower containers go ahead.
//
// Parameters:
//   - t: Test the mock belongs to.
//
// Returns:
//   - *mockCleanup.MockClient: The client mock.
func newLeftoverClient(t *testing.T) *mockCleanup.MockClient {
	t.Helper()

	client := mockCleanup.NewMockClient(t)
	client.EXPECT().ListLabeledContainers(mock.Anything, labels.EphemeralOrchestrator).Return(nil, nil).Once()

	return client
}

// TestRemoveOldWatchtowerContainers_Orchestrator verifies that the cleanup
// leaves the containers of a running ephemeral self-update alone. Its
// replacement stays in the created state until the old container has stopped. An
// orchestrator that is not running doesn't hold the cleanup back, and neither
// does a container whose image supplies the orchestrator label. The cleanup
// removes an orchestrator that runs past its time limit and then goes on, unless
// that removal fails. A failed listing of the orchestrators fails the cleanup.
func TestRemoveOldWatchtowerContainers_Orchestrator(t *testing.T) {
	t.Parallel()

	errDocker := errors.New("daemon unavailable")
	replacement := createMockCreatedContainer("new-id", "watchtower", time.Now(), watchtowerLabels(""))

	// orchestrator returns an orchestrator in the given running state.
	orchestrator := func(running bool) *container.Container {
		return createMockContainer("orchestrator-id", "watchtower-orchestrator-old-id", "watchtower:latest", running, false, time.Now(),
			map[string]string{labels.EphemeralOrchestrator: "true"})
	}

	// stuck is an orchestrator that still runs an hour after its creation.
	stuck := createMockContainer("stuck-id", "watchtower-orchestrator-old-id", "watchtower:latest", true, false,
		time.Now().Add(-time.Hour), map[string]string{labels.EphemeralOrchestrator: "true"})

	// labeledByImage is a running container whose image supplies the label.
	labeledByImage := modelfixture.Container(
		containerfixture.WithID("app-id"),
		containerfixture.WithName("app"),
		containerfixture.WithLabels(map[string]string{labels.EphemeralOrchestrator: "true"}),
		containerfixture.WithContainerState(dockerContainer.State{Running: true}),
	)

	tests := []struct {
		name          string
		orchestrators []*container.Container
		listErr       error
		// cleans reports whether the cleanup lists and removes containers.
		cleans bool
		// removesStuck reports whether the cleanup removes the orchestrator.
		removesStuck bool
		// removeErr fails the removal of the orchestrator.
		removeErr   error
		wantRemoved int
	}{
		{name: "running past its time limit", orchestrators: []*container.Container{stuck}, cleans: true, removesStuck: true, wantRemoved: 1},
		{name: "running past its time limit and not removable", orchestrators: []*container.Container{stuck}, removesStuck: true, removeErr: errDocker},
		{name: "running", orchestrators: []*container.Container{orchestrator(true)}},
		{name: "not running", orchestrators: []*container.Container{orchestrator(false)}, cleans: true, wantRemoved: 1},
		{name: "label from the image", orchestrators: []*container.Container{labeledByImage}, cleans: true, wantRemoved: 1},
		{name: "not listed", listErr: errDocker},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			// The mock fails the test on a removal it doesn't expect.
			client := mockCleanup.NewMockClient(t)
			client.EXPECT().ListLabeledContainers(mock.Anything, labels.EphemeralOrchestrator).
				Return(tt.orchestrators, tt.listErr).Once()

			if tt.removesStuck {
				client.EXPECT().RemoveContainer(mock.Anything, stuck).Return(tt.removeErr).Once()
			}

			if tt.cleans {
				client.EXPECT().ListLabeledContainers(mock.Anything, labels.Watchtower).
					Return([]*container.Container{currentWatchtowerContainer(""), replacement}, nil).Once()
				client.EXPECT().StopAndRemoveContainer(mock.Anything, replacement, mock.Anything).Return(nil).Once()
			}

			removed, err := RemoveOldWatchtowerContainers(newTestLogger(t), t.Context(), client, false, "", "current-id", nil)
			require.ErrorIs(t, err, tt.listErr)
			assert.Equal(t, tt.wantRemoved, removed)
		})
	}
}

// TestRemoveOldWatchtowerContainers_OrchestratorExpires verifies that the
// cleanup leaves the Watchtower containers alone when an orchestrator that it
// kept reaches its time limit while it removes another one. The test runs in a
// synctest bubble, whose clock the slow removal moves on.
func TestRemoveOldWatchtowerContainers_OrchestratorExpires(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		// orchestrator returns a running orchestrator that started age ago.
		orchestrator := func(id string, age time.Duration) *container.Container {
			return createMockContainer(id, "watchtower-orchestrator-"+id, "watchtower:latest", true, false,
				time.Now().Add(-age), map[string]string{labels.EphemeralOrchestrator: "true"})
		}
		expiring, stuck := orchestrator("expiring", 19*time.Minute), orchestrator("stuck", time.Hour)

		// The mock fails the test on a listing of the Watchtower containers.
		client := mockCleanup.NewMockClient(t)
		client.EXPECT().ListLabeledContainers(mock.Anything, labels.EphemeralOrchestrator).
			Return([]*container.Container{expiring, stuck}, nil).Once()
		client.EXPECT().RemoveContainer(mock.Anything, stuck).
			RunAndReturn(func(context.Context, *container.Container) error {
				time.Sleep(2 * time.Minute)

				return nil
			}).Once()

		removed, err := RemoveOldWatchtowerContainers(newTestLogger(t), t.Context(), client, false, "", "current-id", nil)
		require.NoError(t, err)
		assert.Zero(t, removed)
	})
}

// TestRemoveOldWatchtowerContainers covers the cleanup of old Watchtower
// containers in the scope the instance runs in. It checks the following:
//   - Old and orphaned created-state containers in that scope are removed,
//     also when the current container's own scope label differs.
//   - Their images are collected when image cleanup is enabled.
//   - Listing failures are reported.
//   - Nothing is removed without a listed current container.
func TestRemoveOldWatchtowerContainers(t *testing.T) {
	t.Parallel()

	t.Run("no old containers exist", func(t *testing.T) {
		t.Parallel()

		t.Run("should return nil when no containers exist", func(t *testing.T) {
			t.Parallel()

			mockClient := newLeftoverClient(t)

			mockClient.EXPECT().
				ListLabeledContainers(mock.Anything, labels.Watchtower).
				Return(nil, nil)

			removed, err := RemoveOldWatchtowerContainers(newTestLogger(t),
				t.Context(),
				mockClient,
				false,
				"",
				"current-id",
				nil,
			)

			require.NoError(t, err)
			assert.Equal(t, 0, removed)
		})

		t.Run("should return nil when only current non-old Watchtower exists", func(t *testing.T) {
			t.Parallel()

			mockClient := newLeftoverClient(t)

			current := createMockContainer(
				"current-id",
				"watchtower",
				"watchtower:latest",
				true,
				false,
				time.Now(),
				map[string]string{
					"com.centurylinklabs.watchtower": "true",
				},
			)

			mockClient.EXPECT().
				ListLabeledContainers(mock.Anything, labels.Watchtower).
				Return([]*container.Container{current}, nil)

			removed, err := RemoveOldWatchtowerContainers(newTestLogger(t),
				t.Context(),
				mockClient,
				false,
				"",
				"current-id",
				nil,
			)

			require.NoError(t, err)
			assert.Equal(t, 0, removed)
		})
	})

	t.Run("scope normalization applies", func(t *testing.T) {
		t.Parallel()

		t.Run("should match unscoped old containers when scope is empty", func(t *testing.T) {
			t.Parallel()

			mockClient := newLeftoverClient(t)

			oldContainer := createMockContainer(
				"old-id",
				"watchtower-old-abc123",
				"watchtower:old",
				true,
				false,
				time.Now(),
				map[string]string{
					"com.centurylinklabs.watchtower": "true",
				},
			)

			mockClient.EXPECT().
				ListLabeledContainers(mock.Anything, labels.Watchtower).
				Return([]*container.Container{currentWatchtowerContainer(""), oldContainer}, nil)
			mockClient.EXPECT().
				StopAndRemoveContainer(mock.Anything, oldContainer, 10*time.Minute).
				Return(nil)

			removed, err := RemoveOldWatchtowerContainers(newTestLogger(t),
				t.Context(),
				mockClient,
				false,
				"",
				"current-id",
				nil,
			)

			require.NoError(t, err)
			assert.Equal(t, 1, removed)
		})
	})

	t.Run("scope filtering applies", func(t *testing.T) {
		t.Parallel()

		t.Run("should skip old containers in different scope", func(t *testing.T) {
			t.Parallel()

			mockClient := newLeftoverClient(t)

			oldScopedContainer := createMockContainer(
				"old-id",
				"watchtower-old-abc123",
				"watchtower:old",
				true,
				false,
				time.Now(),
				map[string]string{
					"com.centurylinklabs.watchtower":       "true",
					"com.centurylinklabs.watchtower.scope": "other-scope",
				},
			)

			mockClient.EXPECT().
				ListLabeledContainers(mock.Anything, labels.Watchtower).
				Return([]*container.Container{currentWatchtowerContainer("my-scope"), oldScopedContainer}, nil)

			removed, err := RemoveOldWatchtowerContainers(newTestLogger(t),
				t.Context(),
				mockClient,
				false,
				"my-scope",
				"current-id",
				nil,
			)

			require.NoError(t, err)
			assert.Equal(t, 0, removed)
		})

		t.Run("should skip old containers with explicit scope when current is unscoped", func(t *testing.T) {
			t.Parallel()

			mockClient := newLeftoverClient(t)

			oldScopedContainer := createMockContainer(
				"old-id",
				"watchtower-old-abc123",
				"watchtower:old",
				true,
				false,
				time.Now(),
				map[string]string{
					"com.centurylinklabs.watchtower":       "true",
					"com.centurylinklabs.watchtower.scope": "some-scope",
				},
			)

			mockClient.EXPECT().
				ListLabeledContainers(mock.Anything, labels.Watchtower).
				Return([]*container.Container{currentWatchtowerContainer(""), oldScopedContainer}, nil)

			removed, err := RemoveOldWatchtowerContainers(newTestLogger(t),
				t.Context(),
				mockClient,
				false,
				"",
				"current-id",
				nil,
			)

			require.NoError(t, err)
			assert.Equal(t, 0, removed)
		})

		t.Run("should skip unscoped old containers when current is scoped", func(t *testing.T) {
			t.Parallel()

			// The mock fails the test on any removal.
			mockClient := newLeftoverClient(t)

			oldUnscopedContainer := createMockContainer(
				"old-id",
				"watchtower-old-abc123",
				"watchtower:old",
				true,
				false,
				time.Now(),
				map[string]string{
					"com.centurylinklabs.watchtower": "true",
				},
			)

			mockClient.EXPECT().
				ListLabeledContainers(mock.Anything, labels.Watchtower).
				Return([]*container.Container{currentWatchtowerContainer("my-scope"), oldUnscopedContainer}, nil)

			removed, err := RemoveOldWatchtowerContainers(newTestLogger(t),
				t.Context(),
				mockClient,
				false,
				"my-scope",
				"current-id",
				nil,
			)

			require.NoError(t, err)
			assert.Equal(t, 0, removed)
		})
	})

	t.Run("the scope differs from the current container's label", func(t *testing.T) {
		t.Parallel()

		t.Run("should clean only the given scope", func(t *testing.T) {
			t.Parallel()

			mockClient := newLeftoverClient(t)

			// Another, unscoped instance's predecessor and its replacement in
			// the middle of a self-update.
			otherOld := createMockContainer("other-old-id", "watchtower-old-other", "watchtower:old", true, false,
				time.Now(), watchtowerLabels(""))
			otherReplacement := createMockCreatedContainer("other-new-id", "watchtower-other", time.Now(), watchtowerLabels(""))

			// Leftovers in this instance's scope.
			prodOld := createMockContainer("prod-old-id", "watchtower-old-prod", "watchtower:old", true, false,
				time.Now(), watchtowerLabels("prod"))
			prodReplacement := createMockCreatedContainer("prod-new-id", "watchtower-prod", time.Now(), watchtowerLabels("prod"))

			mockClient.EXPECT().
				ListLabeledContainers(mock.Anything, labels.Watchtower).
				Return([]*container.Container{currentWatchtowerContainer(""), otherOld, otherReplacement, prodOld, prodReplacement}, nil)
			mockClient.EXPECT().
				StopAndRemoveContainer(mock.Anything, prodOld, 10*time.Minute).
				Return(nil).Once()
			mockClient.EXPECT().
				StopAndRemoveContainer(mock.Anything, prodReplacement, 10*time.Minute).
				Return(nil).Once()

			// The instance runs in the scope "prod" although its own container
			// has no scope label.
			removed, err := RemoveOldWatchtowerContainers(newTestLogger(t),
				t.Context(),
				mockClient,
				false,
				"prod",
				"current-id",
				nil,
			)

			require.NoError(t, err)
			assert.Equal(t, 2, removed)
		})

		t.Run("should clean the current container's own predecessor and replacements", func(t *testing.T) {
			t.Parallel()

			mockClient := newLeftoverClient(t)

			// The current container's chain names its predecessor, and the
			// chains of its replacements name the current container. All of them
			// carry the current container's missing scope label.
			current := currentWatchtowerContainer("")
			current.SetLabel(labels.ContainerChain, "own-old-id")

			ownOld := createMockContainer("own-old-id", "watchtower-old-own", "watchtower:old", false, false,
				time.Now(), watchtowerLabels(""))
			ownReplacementLabels := watchtowerLabels("")
			ownReplacementLabels[labels.ContainerChain] = "own-old-id,current-id"
			ownReplacement := createMockCreatedContainer("own-new-id", "watchtower-own", time.Now(), ownReplacementLabels)
			// A replacement with the wrong image gets an old name.
			ownRejected := createMockCreatedContainer("own-rejected-id", "watchtower-old-rejected", time.Now(), ownReplacementLabels)

			// Another, unscoped instance's predecessor stays.
			otherOld := createMockContainer("other-old-id", "watchtower-old-other", "watchtower:old", true, false,
				time.Now(), watchtowerLabels(""))

			mockClient.EXPECT().
				ListLabeledContainers(mock.Anything, labels.Watchtower).
				Return([]*container.Container{current, ownOld, ownReplacement, ownRejected, otherOld}, nil)
			mockClient.EXPECT().
				StopAndRemoveContainer(mock.Anything, ownOld, 10*time.Minute).
				Return(nil).Once()
			mockClient.EXPECT().
				StopAndRemoveContainer(mock.Anything, ownReplacement, 10*time.Minute).
				Return(nil).Once()
			mockClient.EXPECT().
				StopAndRemoveContainer(mock.Anything, ownRejected, 10*time.Minute).
				Return(nil).Once()

			removed, err := RemoveOldWatchtowerContainers(newTestLogger(t),
				t.Context(),
				mockClient,
				false,
				"prod",
				"current-id",
				nil,
			)

			require.NoError(t, err)
			assert.Equal(t, 3, removed)
		})
	})

	t.Run("old containers are found and removed", func(t *testing.T) {
		t.Parallel()

		t.Run("should remove old container in same scope", func(t *testing.T) {
			t.Parallel()

			mockClient := newLeftoverClient(t)

			oldContainer := createMockContainer(
				"old-id",
				"watchtower-old-abc123",
				"watchtower:old",
				true,
				false,
				time.Now(),
				map[string]string{
					"com.centurylinklabs.watchtower": "true",
				},
			)

			mockClient.EXPECT().
				ListLabeledContainers(mock.Anything, labels.Watchtower).
				Return([]*container.Container{currentWatchtowerContainer(""), oldContainer}, nil)
			mockClient.EXPECT().
				StopAndRemoveContainer(mock.Anything, oldContainer, 10*time.Minute).
				Return(nil)

			removed, err := RemoveOldWatchtowerContainers(newTestLogger(t),
				t.Context(),
				mockClient,
				false,
				"",
				"current-id",
				nil,
			)

			require.NoError(t, err)
			assert.Equal(t, 1, removed)
		})

		t.Run("should remove a stopped old container", func(t *testing.T) {
			t.Parallel()

			// A predecessor the ephemeral orchestrator stopped before it died
			// is listed too, since the listing includes stopped containers.
			mockClient := newLeftoverClient(t)

			stoppedOld := createMockContainer(
				"old-id",
				"watchtower-old-abc123",
				"watchtower:old",
				false,
				false,
				time.Now(),
				map[string]string{
					"com.centurylinklabs.watchtower": "true",
				},
			)

			mockClient.EXPECT().
				ListLabeledContainers(mock.Anything, labels.Watchtower).
				Return([]*container.Container{currentWatchtowerContainer(""), stoppedOld}, nil)
			mockClient.EXPECT().
				StopAndRemoveContainer(mock.Anything, stoppedOld, 10*time.Minute).
				Return(nil)

			removed, err := RemoveOldWatchtowerContainers(newTestLogger(t),
				t.Context(),
				mockClient,
				false,
				"",
				"current-id",
				nil,
			)

			require.NoError(t, err)
			assert.Equal(t, 1, removed)
		})

		t.Run("should remove old container with matching explicit scope", func(t *testing.T) {
			t.Parallel()

			mockClient := newLeftoverClient(t)

			oldContainer := createMockContainer(
				"old-id",
				"watchtower-old-abc123",
				"watchtower:old",
				true,
				false,
				time.Now(),
				map[string]string{
					"com.centurylinklabs.watchtower":       "true",
					"com.centurylinklabs.watchtower.scope": "prod",
				},
			)

			mockClient.EXPECT().
				ListLabeledContainers(mock.Anything, labels.Watchtower).
				Return([]*container.Container{currentWatchtowerContainer("prod"), oldContainer}, nil)
			mockClient.EXPECT().
				StopAndRemoveContainer(mock.Anything, oldContainer, 10*time.Minute).
				Return(nil)

			removed, err := RemoveOldWatchtowerContainers(newTestLogger(t),
				t.Context(),
				mockClient,
				false,
				"prod",
				"current-id",
				nil,
			)

			require.NoError(t, err)
			assert.Equal(t, 1, removed)
		})

		t.Run("should skip old container with same ID as current container", func(t *testing.T) {
			t.Parallel()

			mockClient := newLeftoverClient(t)

			oldContainer := createMockContainer(
				"current-id",
				"watchtower-old-abc123",
				"watchtower:old",
				true,
				false,
				time.Now(),
				map[string]string{
					"com.centurylinklabs.watchtower": "true",
				},
			)

			mockClient.EXPECT().
				ListLabeledContainers(mock.Anything, labels.Watchtower).
				Return([]*container.Container{oldContainer}, nil)

			removed, err := RemoveOldWatchtowerContainers(newTestLogger(t),
				t.Context(),
				mockClient,
				false,
				"",
				"current-id",
				nil,
			)

			require.NoError(t, err)
			assert.Equal(t, 0, removed)
		})

		t.Run("should remove multiple old containers in same scope", func(t *testing.T) {
			t.Parallel()

			mockClient := newLeftoverClient(t)

			old1 := createMockContainer(
				"old-1",
				"watchtower-old-aaa",
				"watchtower:old1",
				true,
				false,
				time.Now(),
				map[string]string{
					"com.centurylinklabs.watchtower":       "true",
					"com.centurylinklabs.watchtower.scope": "prod",
				},
			)
			old2 := createMockContainer(
				"old-2",
				"watchtower-old-bbb",
				"watchtower:old2",
				true,
				false,
				time.Now(),
				map[string]string{
					"com.centurylinklabs.watchtower":       "true",
					"com.centurylinklabs.watchtower.scope": "prod",
				},
			)

			mockClient.EXPECT().
				ListLabeledContainers(mock.Anything, labels.Watchtower).
				Return([]*container.Container{currentWatchtowerContainer("prod"), old1, old2}, nil)
			mockClient.EXPECT().
				StopAndRemoveContainer(mock.Anything, old1, 10*time.Minute).
				Return(nil)
			mockClient.EXPECT().
				StopAndRemoveContainer(mock.Anything, old2, 10*time.Minute).
				Return(nil)

			removed, err := RemoveOldWatchtowerContainers(newTestLogger(t),
				t.Context(),
				mockClient,
				false,
				"prod",
				"current-id",
				nil,
			)

			require.NoError(t, err)
			assert.Equal(t, 2, removed)
		})
	})

	t.Run("cleanup images is enabled", func(t *testing.T) {
		t.Parallel()

		t.Run("should remove old container and collect its image", func(t *testing.T) {
			t.Parallel()

			mockClient := newLeftoverClient(t)

			currentContainer := createMockContainer(
				"current-id",
				"watchtower",
				"watchtower:latest",
				true,
				false,
				time.Now(),
				map[string]string{
					"com.centurylinklabs.watchtower": "true",
				},
			)
			oldContainer := createMockContainer(
				"old-id",
				"watchtower-old-abc123",
				"watchtower:old",
				true,
				false,
				time.Now(),
				map[string]string{
					"com.centurylinklabs.watchtower": "true",
				},
			)

			mockClient.EXPECT().
				ListLabeledContainers(mock.Anything, labels.Watchtower).
				Return([]*container.Container{currentContainer, oldContainer}, nil)
			mockClient.EXPECT().
				StopAndRemoveContainer(mock.Anything, oldContainer, 10*time.Minute).
				Return(nil)

			var imageInfos []RemovedImageInfo

			removed, err := RemoveOldWatchtowerContainers(newTestLogger(t),
				t.Context(),
				mockClient,
				true,
				"",
				"current-id",
				&imageInfos,
			)

			require.NoError(t, err)
			assert.Equal(t, 1, removed)
			require.Len(t, imageInfos, 1)
		})

		t.Run("should handle removal failure and return partial count", func(t *testing.T) {
			t.Parallel()

			// The removal retries wait on the synctest clock.
			synctest.Test(t, func(t *testing.T) {
				mockClient := newLeftoverClient(t)

				oldContainer := createMockContainer(
					"old-id",
					"watchtower-old-abc123",
					"watchtower:old",
					true,
					false,
					time.Now(),
					map[string]string{
						"com.centurylinklabs.watchtower": "true",
					},
				)

				mockClient.EXPECT().
					ListLabeledContainers(mock.Anything, labels.Watchtower).
					Return([]*container.Container{currentWatchtowerContainer(""), oldContainer}, nil)
				mockClient.EXPECT().
					StopAndRemoveContainer(mock.Anything, oldContainer, 10*time.Minute).
					Return(errors.New("stop container failed")).
					Times(maxRemovalAttempts)

				removed, err := RemoveOldWatchtowerContainers(newTestLogger(t),
					t.Context(),
					mockClient,
					false,
					"",
					"current-id",
					nil,
				)

				require.Error(t, err)
				assert.Equal(t, 0, removed)
			})
		})
	})

	t.Run("list containers fails", func(t *testing.T) {
		t.Parallel()

		t.Run("should return an error", func(t *testing.T) {
			t.Parallel()

			mockClient := newLeftoverClient(t)

			mockClient.EXPECT().
				ListLabeledContainers(mock.Anything, labels.Watchtower).
				Return(nil, errors.New("failed to list containers: docker daemon unreachable"))

			removed, err := RemoveOldWatchtowerContainers(newTestLogger(t),
				t.Context(),
				mockClient,
				false,
				"",
				"current-id",
				nil,
			)

			require.EqualError(t, err, "failed to list containers: docker daemon unreachable")
			assert.Equal(t, 0, removed)
		})
	})

	t.Run("current container not found in list", func(t *testing.T) {
		t.Parallel()

		t.Run("should remove nothing", func(t *testing.T) {
			t.Parallel()

			// The mock fails the test on any removal.
			mockClient := newLeftoverClient(t)

			oldContainer := createMockContainer(
				"old-id",
				"watchtower-old-abc123",
				"watchtower:old",
				true,
				false,
				time.Now(),
				map[string]string{
					"com.centurylinklabs.watchtower": "true",
				},
			)

			mockClient.EXPECT().
				ListLabeledContainers(mock.Anything, labels.Watchtower).
				Return([]*container.Container{oldContainer}, nil)

			removed, err := RemoveOldWatchtowerContainers(newTestLogger(t),
				t.Context(),
				mockClient,
				false,
				"",
				"nonexistent-current-id",
				nil,
			)

			require.NoError(t, err)
			assert.Equal(t, 0, removed)
		})
	})

	t.Run("no current container ID", func(t *testing.T) {
		t.Parallel()

		t.Run("should not list containers", func(t *testing.T) {
			t.Parallel()

			// The mock fails the test on any call, so a run outside a
			// container costs no Docker request.
			mockClient := mockCleanup.NewMockClient(t)

			removed, err := RemoveOldWatchtowerContainers(newTestLogger(t),
				t.Context(),
				mockClient,
				false,
				"",
				"",
				nil,
			)

			require.NoError(t, err)
			assert.Equal(t, 0, removed)
		})
	})

	t.Run("orphaned replacements exist", func(t *testing.T) {
		t.Parallel()

		t.Run("should remove Watchtower containers stuck in created state", func(t *testing.T) {
			t.Parallel()

			mockClient := newLeftoverClient(t)

			orphaned := createMockCreatedContainer(
				"orphaned-id",
				"watchtower-abc123",
				time.Now(),
				map[string]string{
					"com.centurylinklabs.watchtower": "true",
				},
			)

			mockClient.EXPECT().
				ListLabeledContainers(mock.Anything, labels.Watchtower).
				Return([]*container.Container{currentWatchtowerContainer(""), orphaned}, nil)
			mockClient.EXPECT().
				StopAndRemoveContainer(mock.Anything, orphaned, 10*time.Minute).
				Return(nil)

			removed, err := RemoveOldWatchtowerContainers(newTestLogger(t),
				t.Context(),
				mockClient,
				false,
				"",
				"current-id",
				nil,
			)

			require.NoError(t, err)
			assert.Equal(t, 1, removed)
		})

		t.Run("should remove the current container's own exited replacement", func(t *testing.T) {
			t.Parallel()

			mockClient := newLeftoverClient(t)

			replacement := createMockContainer("replacement-id", "watchtower-abc123", "watchtower:latest", false, false, time.Now(),
				watchtowerLabels(""))
			replacement.SetLabel(labels.ContainerChain, "current-id")
			replacement.ContainerInfo().State.Status = dockerContainer.StateExited
			replacement.ContainerInfo().HostConfig.RestartPolicy.Name = dockerContainer.RestartPolicyUnlessStopped

			mockClient.EXPECT().
				ListLabeledContainers(mock.Anything, labels.Watchtower).
				Return([]*container.Container{currentWatchtowerContainer(""), replacement}, nil)
			mockClient.EXPECT().
				StopAndRemoveContainer(mock.Anything, replacement, 10*time.Minute).
				Return(nil)

			removed, err := RemoveOldWatchtowerContainers(newTestLogger(t),
				t.Context(),
				mockClient,
				false,
				"",
				"current-id",
				nil,
			)

			require.NoError(t, err)
			assert.Equal(t, 1, removed)
		})

		t.Run("should skip the current container even if it is in created state", func(t *testing.T) {
			t.Parallel()

			mockClient := newLeftoverClient(t)

			current := createMockCreatedContainer(
				"current-id",
				"watchtower",
				time.Now(),
				map[string]string{
					"com.centurylinklabs.watchtower": "true",
				},
			)

			mockClient.EXPECT().
				ListLabeledContainers(mock.Anything, labels.Watchtower).
				Return([]*container.Container{current}, nil)

			removed, err := RemoveOldWatchtowerContainers(newTestLogger(t),
				t.Context(),
				mockClient,
				false,
				"",
				"current-id",
				nil,
			)

			require.NoError(t, err)
			assert.Equal(t, 0, removed)
		})

		t.Run("should remove both old and orphaned created-state containers together", func(t *testing.T) {
			t.Parallel()

			mockClient := newLeftoverClient(t)

			oldContainer := createMockContainer(
				"old-id",
				"watchtower-old-abc123",
				"watchtower:old",
				true,
				false,
				time.Now(),
				map[string]string{
					"com.centurylinklabs.watchtower": "true",
				},
			)
			orphaned := createMockCreatedContainer(
				"orphaned-id",
				"watchtower-xyz789",
				time.Now(),
				map[string]string{
					"com.centurylinklabs.watchtower": "true",
				},
			)

			mockClient.EXPECT().
				ListLabeledContainers(mock.Anything, labels.Watchtower).
				Return([]*container.Container{currentWatchtowerContainer(""), oldContainer, orphaned}, nil)
			mockClient.EXPECT().
				StopAndRemoveContainer(mock.Anything, oldContainer, 10*time.Minute).
				Return(nil)
			mockClient.EXPECT().
				StopAndRemoveContainer(mock.Anything, orphaned, 10*time.Minute).
				Return(nil)

			removed, err := RemoveOldWatchtowerContainers(newTestLogger(t),
				t.Context(),
				mockClient,
				false,
				"",
				"current-id",
				nil,
			)

			require.NoError(t, err)
			assert.Equal(t, 2, removed)
		})

		t.Run("should skip created-state containers from a different scope", func(t *testing.T) {
			t.Parallel()

			mockClient := newLeftoverClient(t)

			differentScopeOrphaned := createMockCreatedContainer(
				"orphaned-scoped-id",
				"watchtower-scoped",
				time.Now(),
				map[string]string{
					"com.centurylinklabs.watchtower":       "true",
					"com.centurylinklabs.watchtower.scope": "prod",
				},
			)

			mockClient.EXPECT().
				ListLabeledContainers(mock.Anything, labels.Watchtower).
				Return([]*container.Container{currentWatchtowerContainer(""), differentScopeOrphaned}, nil)

			removed, err := RemoveOldWatchtowerContainers(newTestLogger(t),
				t.Context(),
				mockClient,
				false,
				"",
				"current-id",
				nil,
			)

			require.NoError(t, err)
			assert.Equal(t, 0, removed)
		})
	})
}

// TestRemoveExcessWatchtowerInstances_RunningInstances verifies which
// Watchtower instances keep running after excess instances are removed, using
// the client fake that tracks each container's running state.
func TestRemoveExcessWatchtowerInstances_RunningInstances(t *testing.T) {
	t.Parallel()

	t.Run("given an empty array", func(t *testing.T) {
		t.Parallel()

		t.Run("should not do anything", func(t *testing.T) {
			t.Parallel()

			mockClient := mockUpdate.CreateFakeClient(
				&mockUpdate.TestData{},
				false,
				false,
			)

			var cleanupImageIDs []RemovedImageInfo

			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()

			cleanupOccurred, err := RemoveExcessWatchtowerInstances(newTestLogger(t),
				ctx,
				mockClient,
				false,
				"",
				&cleanupImageIDs,
				nil,
			)
			require.NoError(t, err)
			assert.Equal(t, 0, cleanupOccurred)
			assert.Empty(t, cleanupImageIDs)
			assert.Equal(t, int32(0), mockClient.TestData.TriedToRemoveImageCount.Load())
		})
	})
	t.Run("given an array of one", func(t *testing.T) {
		t.Parallel()

		t.Run("should not do anything", func(t *testing.T) {
			t.Parallel()

			client := mockUpdate.CreateFakeClient(
				&mockUpdate.TestData{
					Containers: []*container.Container{
						mockUpdate.CreateMockContainerWithConfig(
							"test-container",
							"test-container",
							"watchtower",
							true,
							false,
							time.Now(),
							&dockerContainer.Config{
								Labels: map[string]string{
									"com.centurylinklabs.watchtower": "true",
								},
								ExposedPorts: dockerNetwork.PortSet{},
							},
						),
					},
				},
				false,
				false,
			)

			var cleanupImageIDs []RemovedImageInfo

			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()

			cleanupOccurred, err := RemoveExcessWatchtowerInstances(newTestLogger(t),
				ctx,
				client,
				false,
				"",
				&cleanupImageIDs,
				nil,
			)
			require.NoError(t, err)
			assert.Equal(t, 0, cleanupOccurred)
			assert.Empty(t, cleanupImageIDs)
			assert.Equal(t, int32(0), client.TestData.TriedToRemoveImageCount.Load())
		})
	})

	t.Run("given multiple containers", func(t *testing.T) {
		t.Parallel()

		// newClient returns a client fake holding the group's instances.
		newClient := func() mockUpdate.FakeClient {
			return mockUpdate.CreateFakeClient(
				&mockUpdate.TestData{
					NameOfContainerToKeep: "test-container-02",
					Containers: []*container.Container{
						mockUpdate.CreateMockContainerWithConfig(
							"test-container-01",
							"test-container-01",
							"watchtower:old",
							true,
							false,
							time.Now().AddDate(0, 0, -1),
							&dockerContainer.Config{
								Labels: map[string]string{
									"com.centurylinklabs.watchtower": "true",
								},
								ExposedPorts: dockerNetwork.PortSet{},
							},
						),
						mockUpdate.CreateMockContainerWithConfig(
							"test-container-02",
							"test-container-02",
							"watchtower:latest",
							true,
							false,
							time.Now(),
							&dockerContainer.Config{
								Labels: map[string]string{
									"com.centurylinklabs.watchtower": "true",
								},
								ExposedPorts: dockerNetwork.PortSet{},
							},
						),
					},
				},
				false,
				false,
			)
		}

		t.Run("should stop all but the latest one", func(t *testing.T) {
			t.Parallel()

			client := newClient()

			var cleanupImageIDs []RemovedImageInfo

			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()

			cleanupOccurred, err := RemoveExcessWatchtowerInstances(newTestLogger(t),
				ctx,
				client,
				false,
				"",
				&cleanupImageIDs,
				client.TestData.Containers[1], // current is the latest
			)
			require.NoError(t, err)
			assert.Equal(t, 1, cleanupOccurred)
			assert.False(t, client.IsContainerRunning(client.TestData.Containers[0]), "test-container-01 should be stopped")
			assert.True(t, client.IsContainerRunning(client.TestData.Containers[1]), "test-container-02 should remain running")
			assert.Empty(t, cleanupImageIDs)
			assert.Equal(t, int32(0), client.TestData.TriedToRemoveImageCount.Load())
		})

		t.Run("should collect image IDs for the caller to remove when cleanup is enabled", func(t *testing.T) {
			t.Parallel()

			client := newClient()

			var cleanupImageIDs []RemovedImageInfo

			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()

			cleanupOccurred, err := RemoveExcessWatchtowerInstances(newTestLogger(t),
				ctx,
				client,
				true,
				"",
				&cleanupImageIDs,
				client.TestData.Containers[1], // current is the latest
			)
			require.NoError(t, err)
			assert.Equal(t, 1, cleanupOccurred)
			assert.False(t, client.IsContainerRunning(client.TestData.Containers[0]), "test-container-01 should be stopped")
			assert.True(t, client.IsContainerRunning(client.TestData.Containers[1]), "test-container-02 should remain running")
			assert.Contains(t, removedImageIDs(cleanupImageIDs), container.ImageID("watchtower:old"))
			require.Len(t, cleanupImageIDs, 1)
			assert.Equal(t, int32(0), client.TestData.TriedToRemoveImageCount.Load(), "the caller removes the collected image")
		})
	})
	t.Run("simulating a self-update with excess Watchtower instances", func(t *testing.T) {
		t.Parallel()

		// newClient returns a client fake holding the group's instances.
		newClient := func() mockUpdate.FakeClient {
			return mockUpdate.CreateFakeClient(
				&mockUpdate.TestData{
					NameOfContainerToKeep: "test-container-new",
					Containers: []*container.Container{
						mockUpdate.CreateMockContainerWithConfig(
							"test-container-old",
							"test-container-old",
							"watchtower:1.11.0",
							true,
							false,
							time.Now().AddDate(0, 0, -1),
							&dockerContainer.Config{
								Labels: map[string]string{
									"com.centurylinklabs.watchtower": "true",
								},
								ExposedPorts: dockerNetwork.PortSet{},
							},
						),
						mockUpdate.CreateMockContainerWithConfig(
							"test-container-new",
							"test-container-new",
							"watchtower:1.11.1",
							true,
							false,
							time.Now(),
							&dockerContainer.Config{
								Labels: map[string]string{
									"com.centurylinklabs.watchtower": "true",
								},
								ExposedPorts: dockerNetwork.PortSet{},
							},
						),
					},
				},
				false,
				false,
			)
		}

		t.Run("should stop the old instance and collect its image", func(t *testing.T) {
			t.Parallel()

			client := newClient()

			var cleanupImageIDs []RemovedImageInfo

			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()

			cleanupOccurred, err := RemoveExcessWatchtowerInstances(newTestLogger(t),
				ctx,
				client,
				true,
				"",
				&cleanupImageIDs,
				client.TestData.Containers[1], // current is the new one
			)
			require.NoError(t, err)
			assert.Equal(t, 1, cleanupOccurred)
			assert.False(t, client.IsContainerRunning(client.TestData.Containers[0]), "test-container-old should be stopped")
			assert.True(t, client.IsContainerRunning(client.TestData.Containers[1]), "test-container-new should remain running")
			assert.Contains(t, removedImageIDs(cleanupImageIDs), container.ImageID("watchtower:1.11.0"))
			require.Len(t, cleanupImageIDs, 1, "cleanupImageIDs should only include old container's image")
			assert.Equal(t, int32(0), client.TestData.TriedToRemoveImageCount.Load(), "the caller removes the collected image")
		})
	})

	t.Run("unscoped and scoped instances coexist", func(t *testing.T) {
		t.Parallel()

		// newClient returns a client fake holding the group's instances.
		newClient := func() mockUpdate.FakeClient {
			return mockUpdate.CreateFakeClient(
				&mockUpdate.TestData{
					Containers: []*container.Container{
						// Unscoped Watchtower (older)
						mockUpdate.CreateMockContainerWithConfig(
							"unscoped-old",
							"/unscoped-old",
							"watchtower:old",
							true,
							false,
							time.Now().AddDate(0, 0, -1),
							&dockerContainer.Config{
								Labels: map[string]string{
									"com.centurylinklabs.watchtower": "true",
								},
								ExposedPorts: dockerNetwork.PortSet{},
							},
						),
						// Scoped Watchtower (should be ignored by unscoped cleanup)
						mockUpdate.CreateMockContainerWithConfig(
							"scoped-new",
							"/scoped-new",
							"watchtower:new",
							true,
							false,
							time.Now(),
							&dockerContainer.Config{
								Labels: map[string]string{
									"com.centurylinklabs.watchtower":       "true",
									"com.centurylinklabs.watchtower.scope": "prod",
								},
								ExposedPorts: dockerNetwork.PortSet{},
							},
						),
						// Unscoped Watchtower (newer)
						mockUpdate.CreateMockContainerWithConfig(
							"unscoped-new",
							"/unscoped-new",
							"watchtower:latest",
							true,
							false,
							time.Now(),
							&dockerContainer.Config{
								Labels: map[string]string{
									"com.centurylinklabs.watchtower": "true",
								},
								ExposedPorts: dockerNetwork.PortSet{},
							},
						),
					},
				},
				false,
				false,
			)
		}

		t.Run("should only clean up unscoped instances when scope is empty", func(t *testing.T) {
			t.Parallel()

			client := newClient()

			var cleanupImageIDs []RemovedImageInfo

			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()

			cleanupOccurred, err := RemoveExcessWatchtowerInstances(newTestLogger(t),
				ctx,
				client,
				false,
				"",
				&cleanupImageIDs,
				client.TestData.Containers[2], // current is the newer unscoped
			)
			require.NoError(t, err)
			assert.Equal(t, 1, cleanupOccurred)

			// Should stop the older unscoped instance
			assert.False(t, client.IsContainerRunning(client.TestData.Containers[0]), "unscoped-old should be stopped")
			// Should keep the scoped instance running (not affected by unscoped cleanup)
			assert.True(t, client.IsContainerRunning(client.TestData.Containers[1]), "scoped-new should remain running")
			// Should keep the newer unscoped instance running
			assert.True(t, client.IsContainerRunning(client.TestData.Containers[2]), "unscoped-new should remain running")
			assert.Empty(t, cleanupImageIDs)
			assert.Equal(t, int32(0), client.TestData.TriedToRemoveImageCount.Load())
		})

		t.Run("should clean up within scoped instances when scope is specified", func(t *testing.T) {
			t.Parallel()

			client := newClient()

			var cleanupImageIDs []RemovedImageInfo

			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()

			cleanupOccurred, err := RemoveExcessWatchtowerInstances(newTestLogger(t),
				ctx,
				client,
				false,
				"prod",
				&cleanupImageIDs,
				client.TestData.Containers[1], // current is the scoped one
			)
			require.NoError(t, err)
			assert.Equal(t, 0, cleanupOccurred)

			// Scoped cleanup should only see the scoped container, so no cleanup needed
			assert.True(t, client.IsContainerRunning(client.TestData.Containers[0]), "unscoped-old should remain running")
			assert.True(t, client.IsContainerRunning(client.TestData.Containers[1]), "scoped-new should remain running")
			assert.True(t, client.IsContainerRunning(client.TestData.Containers[2]), "unscoped-new should remain running")
			assert.Empty(t, cleanupImageIDs)
			assert.Equal(t, int32(0), client.TestData.TriedToRemoveImageCount.Load())
		})
	})
}
