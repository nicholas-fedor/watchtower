package update

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	dockerContainer "github.com/moby/moby/api/types/container"

	"github.com/nicholas-fedor/watchtower/internal/container"
	"github.com/nicholas-fedor/watchtower/internal/container/labels"
	"github.com/nicholas-fedor/watchtower/internal/observability/events"
	"github.com/nicholas-fedor/watchtower/internal/registry/auth"
	"github.com/nicholas-fedor/watchtower/internal/registry/ratelimit"
	updateConfig "github.com/nicholas-fedor/watchtower/internal/settings/config/update"
	"github.com/nicholas-fedor/watchtower/internal/testutil/containerfixture"
	"github.com/nicholas-fedor/watchtower/internal/testutil/modelfixture"
	"github.com/nicholas-fedor/watchtower/internal/update/cleanup"
	mockUpdate "github.com/nicholas-fedor/watchtower/internal/update/mocks"
	updateParams "github.com/nicholas-fedor/watchtower/internal/update/params"
)

// recoveryClient is a fake client that lists a container an interrupted update
// left under its temporary name, and the replacement that took it over.
type recoveryClient struct {
	mockUpdate.FakeClient

	// left is the container under its temporary name.
	left *container.Container
	// replacement is the running container that has the name.
	replacement *container.Container
}

// ListContainersNamed returns the leftover for the pattern of temporary names
// and the replacement for any other pattern.
func (c recoveryClient) ListContainersNamed(_ context.Context, pattern string) ([]*container.Container, error) {
	if pattern == container.TemporaryNamePattern {
		return []*container.Container{c.left}, nil
	}

	return []*container.Container{c.replacement}, nil
}

// cleanupTestWatchtower returns a running Watchtower container with the given
// ID, name, and image. Its image ID is the image name.
func cleanupTestWatchtower(id, name, image string) *container.Container {
	return mockUpdate.CreateMockContainerWithConfig(
		id,
		"/"+name,
		image,
		true,
		false,
		time.Now(),
		&dockerContainer.Config{
			Image:  image,
			Labels: map[string]string{"com.centurylinklabs.watchtower": "true"},
		},
	)
}

// imageEntries returns the image and container name of each entry.
func imageEntries(infos []cleanup.RemovedImageInfo) []string {
	entries := make([]string, 0, len(infos))
	for _, info := range infos {
		entries = append(entries, string(info.ImageID)+" "+info.ContainerName)
	}

	return entries
}

// removedImageIDs returns the image ID of each entry.
func removedImageIDs(infos []cleanup.RemovedImageInfo) []container.ImageID {
	ids := make([]container.ImageID, 0, len(infos))
	for _, info := range infos {
		ids = append(ids, info.ImageID)
	}

	return ids
}

// removedContainerNames returns the container name of each entry.
func removedContainerNames(infos []cleanup.RemovedImageInfo) []string {
	names := make([]string, 0, len(infos))
	for _, info := range infos {
		names = append(names, info.ContainerName)
	}

	return names
}

// staleWithCleanupLabel returns a running container whose cleanup label has
// the value passed, or is unset for an empty value. Its image ID is the image
// name.
func staleWithCleanupLabel(name, image, cleanupLabel string) *container.Container {
	containerLabels := map[string]string{}
	if cleanupLabel != "" {
		containerLabels[labels.Cleanup] = cleanupLabel
	}

	return modelfixture.Container(
		containerfixture.WithID(name),
		containerfixture.WithName("/"+name),
		containerfixture.WithImageID(image),
		containerfixture.WithImageName(image),
		containerfixture.WithLabels(containerLabels),
	)
}

// TestUpdate_cleanupLabel verifies that a session without the cleanup option
// marks for removal the old image of a container with the cleanup label and
// keeps the old image of a container without it.
func TestUpdate_cleanupLabel(t *testing.T) {
	t.Parallel()

	client := mockUpdate.CreateFakeClient(
		&mockUpdate.TestData{
			Containers: []*container.Container{
				staleWithCleanupLabel("labeled", "image-a:latest", "true"),
				staleWithCleanupLabel("unlabeled", "image-b:latest", ""),
			},
			Staleness: map[string]bool{"labeled": true, "unlabeled": true},
		},
		false,
		false,
	)

	report, cleanupImageInfos, err := update(newTestLogger(t), t.Context(), client, updateParams.Params{}, ratelimit.New(), nil)
	require.NoError(t, err)
	require.Len(t, report.Updated(), 2)

	assert.Equal(t, []string{"labeled"}, removedContainerNames(cleanupImageInfos))
}

// TestUpdate_cleanupLabelOfRecoveredContainer verifies that a session without
// the cleanup option removes an old image that a container it updates shared with
// one that recovery removed only when both have the cleanup label.
func TestUpdate_cleanupLabelOfRecoveredContainer(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		// label is the cleanup label of the recovered container.
		label string
		want  []string
	}{
		{name: "recovered container has cleanup off", want: []string{}},
		{name: "both containers have cleanup on", label: "true", want: []string{"shared:latest vpn", "shared:latest app"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			replacement := staleWithCleanupLabel("vpn", "vpn:latest", tt.label)

			client := recoveryClient{
				FakeClient: mockUpdate.CreateFakeClient(&mockUpdate.TestData{
					Containers: []*container.Container{replacement, staleWithCleanupLabel("app", "shared:latest", "true")},
					Staleness:  map[string]bool{"app": true, "vpn": false},
				}, false, false),
				left: modelfixture.Container(
					containerfixture.WithID("vpn-id"),
					containerfixture.WithName("/vpn-replaced-vpn-id"),
					containerfixture.WithImageID("shared:latest"),
					containerfixture.WithImageName("shared:latest"),
					containerfixture.WithLabels(map[string]string{labels.Cleanup: tt.label}),
					containerfixture.WithContainerState(dockerContainer.State{Status: dockerContainer.StateExited}),
				),
				replacement: replacement,
			}

			report, images, err := update(newTestLogger(t), t.Context(), client, updateParams.Params{}, ratelimit.New(), nil)
			require.NoError(t, err)
			require.Len(t, report.Updated(), 1)

			assert.Equal(t, tt.want, imageEntries(images))
		})
	}
}

// TestRunUpdatesWithNotifications_cleanupLabelRemovesImage verifies that a
// session removes the old image of a labeled container while the cleanup
// configuration option is off.
func TestRunUpdatesWithNotifications_cleanupLabelRemovesImage(t *testing.T) {
	t.Parallel()

	client := mockUpdate.CreateFakeClient(
		&mockUpdate.TestData{
			Containers: []*container.Container{staleWithCleanupLabel("app", "image:latest", "true")},
			Staleness:  map[string]bool{"app": true},
		},
		false,
		false,
	)

	RunUpdatesWithNotifications(t.Context(), RunUpdatesWithNotificationsParams{
		Logger: newTestLogger(t),
		Client: client,
		Update: updateParams.Params{},
	})

	assert.Equal(t, int32(1), client.TestData.TriedToRemoveImageCount.Load())
}

// TestUpdateAction_Cleanup verifies that an update with cleanup enabled
// collects one image entry per updated container for the caller to remove,
// without removing any image itself.
func TestUpdateAction_Cleanup(t *testing.T) {
	t.Parallel()

	t.Run("watchtower has been instructed to clean up", func(t *testing.T) {
		t.Parallel()

		t.Run("there are multiple containers using the same image", func(t *testing.T) {
			t.Parallel()

			t.Run("should collect one entry per container for deferred cleanup", func(t *testing.T) {
				t.Parallel()

				client := mockUpdate.CreateFakeClient(getCommonTestData(), false, false)
				client.TestData.Staleness = map[string]bool{
					"test-container-01": true,
					"test-container-02": true,
					"test-container-03": true,
				}
				report, cleanupImageInfos, err := update(newTestLogger(t), t.Context(), client, updateParams.Params{Cleanup: true}, ratelimit.New(), nil)

				require.NoError(t, err)
				require.Len(t, report.Updated(), 3)
				// Each container using the same image gets its own entry so that
				// split-by-container notifications report correctly. Image-level
				// deduplication happens later in performImageCleanup.
				require.Len(t, cleanupImageInfos, 3)
				assert.Contains(t, removedImageIDs(cleanupImageInfos), container.ImageID("fake-image:latest"))
				assert.Contains(t, removedContainerNames(cleanupImageInfos), "test-container-01")
				assert.Contains(t, removedContainerNames(cleanupImageInfos), "test-container-02")
				assert.Contains(t, removedContainerNames(cleanupImageInfos), "test-container-03")
				assert.Equal(t, int32(0), client.TestData.TriedToRemoveImageCount.Load(), "RemoveImageByID should not be called during Update")
			})
		})

		t.Run("there are multiple containers using different images", func(t *testing.T) {
			t.Parallel()

			t.Run("should collect one entry per container for each image", func(t *testing.T) {
				t.Parallel()

				testData := getCommonTestData()
				testData.Containers = append(
					testData.Containers,
					mockUpdate.CreateMockContainer(
						"unique-test-container",
						"unique-test-container",
						"unique-fake-image:latest",
						time.Now(),
					),
				)
				client := mockUpdate.CreateFakeClient(testData, false, false)
				client.TestData.Staleness = map[string]bool{
					"test-container-01":     true,
					"test-container-02":     true,
					"test-container-03":     true,
					"unique-test-container": true,
				}
				report, cleanupImageInfos, err := update(newTestLogger(t), t.Context(), client, updateParams.Params{Cleanup: true}, ratelimit.New(), nil)

				require.NoError(t, err)
				require.Len(t, report.Updated(), 4)
				assert.Contains(t, removedImageIDs(cleanupImageInfos), container.ImageID("fake-image:latest"))
				assert.Contains(t, removedImageIDs(cleanupImageInfos), container.ImageID("unique-fake-image:latest"))
				// 3 containers for fake-image:latest + 1 container for unique-fake-image:latest
				require.Len(t, cleanupImageInfos, 4)
				assert.Equal(t, int32(0), client.TestData.TriedToRemoveImageCount.Load(), "RemoveImageByID should not be called during Update")
			})
		})

		t.Run("there are linked containers being updated", func(t *testing.T) {
			t.Parallel()

			t.Run("should collect only the stale container's image ID", func(t *testing.T) {
				t.Parallel()

				client := mockUpdate.CreateFakeClient(getLinkedTestData(true), false, false)
				client.TestData.Staleness["test-container-01"] = true
				report, cleanupImageInfos, err := update(newTestLogger(t), t.Context(), client, updateParams.Params{Cleanup: true}, ratelimit.New(), nil)

				require.NoError(t, err)
				require.Len(t, report.Updated(), 1)
				assert.Contains(t, removedImageIDs(cleanupImageInfos), container.ImageID("fake-image1:latest"))
				require.Len(t, cleanupImageInfos, 1)
				assert.Equal(t, int32(0), client.TestData.TriedToRemoveImageCount.Load(), "RemoveImageByID should not be called during Update")
			})
		})

		t.Run("performing a rolling restart update", func(t *testing.T) {
			t.Parallel()

			t.Run("should collect one entry per container for deferred cleanup", func(t *testing.T) {
				t.Parallel()

				// The containers run, so each replacement is started and
				// waited on.
				testData := getCommonTestData()
				for i, c := range testData.Containers {
					testData.Containers[i] = mockUpdate.CreateMockContainerWithConfig(
						string(c.ID()), c.Name(), c.ImageName(), true, false, time.Now(), c.ContainerInfo().Config,
					)
				}

				client := mockUpdate.CreateFakeClient(testData, false, false)
				client.TestData.Staleness = map[string]bool{
					"test-container-01": true,
					"test-container-02": true,
					"test-container-03": true,
				}
				report, cleanupImageInfos, err := update(newTestLogger(t), t.Context(), client, updateParams.Params{Cleanup: true, RollingRestart: true}, ratelimit.New(), nil)

				require.NoError(t, err)
				require.Len(t, report.Updated(), 3)
				assert.Contains(t, removedImageIDs(cleanupImageInfos), container.ImageID("fake-image:latest"))
				// Each container using the same image gets its own entry for split notifications.
				require.Len(t, cleanupImageInfos, 3)
				assert.Equal(t, int32(0), client.TestData.TriedToRemoveImageCount.Load(), "RemoveImageByID should not be called during Update")
				assert.Equal(t, int32(3), client.TestData.WaitForContainerHealthyCount.Load(), "WaitForContainerHealthy should be called for each updated container")
			})
		})

		t.Run("updating a linked container with missing image info", func(t *testing.T) {
			t.Parallel()

			t.Run("should update the stale container and collect its image entry", func(t *testing.T) {
				t.Parallel()

				client := mockUpdate.CreateFakeClient(getLinkedTestData(false), false, false)
				client.TestData.Staleness["test-container-01"] = true
				report, cleanupImageInfos, err := update(newTestLogger(t), t.Context(), client, updateParams.Params{Cleanup: true}, ratelimit.New(), nil)

				require.NoError(t, err)
				require.Len(t, report.Updated(), 1)
				require.Len(t, report.Fresh(), 1)
				assert.Contains(t, removedImageIDs(cleanupImageInfos), container.ImageID("fake-image1:latest"))
				require.Len(t, cleanupImageInfos, 1)
				assert.Equal(t, int32(0), client.TestData.TriedToRemoveImageCount.Load(), "RemoveImageByID should not be called during Update")
			})
		})
	})
}

// TestUpdate_OldInstanceImageJoinsSessionCleanup verifies that a scan removes
// an old Watchtower instance left from a self-update and returns its image on
// the session's cleanup list, without removing the image during the scan, so
// the session removes and reports it once with the other images.
func TestUpdate_OldInstanceImageJoinsSessionCleanup(t *testing.T) {
	t.Parallel()

	const currentID = "c000000000000000000000000000000000000000000000000000000000000000"

	current := cleanupTestWatchtower(currentID, "watchtower", "org/watchtower:2")
	old := cleanupTestWatchtower("a000000000000000000000000000000000000000000000000000000000000000",
		"watchtower-old-a", "org/watchtower:1")

	// The mock fails the test on any image removal.
	client := newMockClient(t)
	client.EXPECT().ListContainers(mock.Anything, mock.Anything).Return([]*container.Container{current, old}, nil)
	client.EXPECT().ListLabeledContainers(mock.Anything, labels.Watchtower).
		Return([]*container.Container{current, old}, nil)
	client.EXPECT().StopAndRemoveContainer(mock.Anything, old, mock.Anything).Return(nil).Once()
	client.EXPECT().IsContainerStale(mock.Anything, mock.Anything, mock.Anything, mock.Anything).
		RunAndReturn(func(_ context.Context, c *container.Container, _ updateConfig.Policy, _ *auth.Session) (bool, container.ImageID, string, error) {
			return false, c.ImageID(), "", nil
		}).Maybe()

	_, cleanup, err := update(newTestLogger(t), t.Context(), client,
		updateParams.Params{Cleanup: true, CurrentContainerID: currentID}, ratelimit.New(), nil)
	require.NoError(t, err)

	assert.Equal(t, []string{"org/watchtower:1 watchtower-old-a"}, imageEntries(cleanup))
}

// TestUpdate_SortFailureKeepsOldInstanceImage verifies that when the
// containers cannot be ordered, the scan still returns the image of an old
// Watchtower instance it already removed, so the session removes it.
func TestUpdate_SortFailureKeepsOldInstanceImage(t *testing.T) {
	t.Parallel()

	const currentID = "c000000000000000000000000000000000000000000000000000000000000000"

	current := cleanupTestWatchtower(currentID, "watchtower", "org/watchtower:2")
	old := cleanupTestWatchtower("a000000000000000000000000000000000000000000000000000000000000000",
		"watchtower-old-a", "org/watchtower:1")

	// Two containers with one name make the dependency graph fail.
	app1 := skipTestContainer("d000000000000000000000000000000000000000000000000000000000000000", "app", nil)
	app2 := skipTestContainer("e000000000000000000000000000000000000000000000000000000000000000", "app", nil)

	// The mock fails the test on any image removal.
	client := newMockClient(t)
	client.EXPECT().ListContainers(mock.Anything, mock.Anything).
		Return([]*container.Container{current, old, app1, app2}, nil)
	client.EXPECT().ListLabeledContainers(mock.Anything, labels.Watchtower).
		Return([]*container.Container{current, old}, nil)
	client.EXPECT().StopAndRemoveContainer(mock.Anything, old, mock.Anything).Return(nil).Once()

	_, cleanup, err := update(newTestLogger(t), t.Context(), client,
		updateParams.Params{Cleanup: true, CurrentContainerID: currentID}, ratelimit.New(), nil)
	require.ErrorIs(t, err, errSortDependenciesFailed)

	assert.Equal(t, []string{"org/watchtower:1 watchtower-old-a"}, imageEntries(cleanup))
}

// TestRunUpdatesWithNotifications_keepsOldInstanceImageWithoutCleanup verifies
// that a session without the cleanup option removes an old Watchtower instance
// and keeps its image. The mock fails the test on any image removal.
func TestRunUpdatesWithNotifications_keepsOldInstanceImageWithoutCleanup(t *testing.T) {
	t.Parallel()

	const currentID = "c000000000000000000000000000000000000000000000000000000000000000"

	current := cleanupTestWatchtower(currentID, "watchtower", "org/watchtower:2")
	old := cleanupTestWatchtower("a000000000000000000000000000000000000000000000000000000000000000",
		"watchtower-old-a", "org/watchtower:1")

	client := newMockClient(t)
	client.EXPECT().ListContainers(mock.Anything, mock.Anything).Return([]*container.Container{current, old}, nil)
	client.EXPECT().ListLabeledContainers(mock.Anything, labels.Watchtower).
		Return([]*container.Container{current, old}, nil)
	client.EXPECT().StopAndRemoveContainer(mock.Anything, old, mock.Anything).Return(nil).Once()
	client.EXPECT().IsContainerStale(mock.Anything, mock.Anything, mock.Anything, mock.Anything).
		RunAndReturn(func(_ context.Context, c *container.Container, _ updateConfig.Policy, _ *auth.Session) (bool, container.ImageID, string, error) {
			return false, c.ImageID(), "", nil
		}).Maybe()

	notifier := mockUpdate.NewMockNotifier(t)
	expectSessionBatch(t, notifier)
	notifier.EXPECT().Notifies(mock.Anything, mock.Anything).Return(false).Maybe()

	RunUpdatesWithNotifications(t.Context(), RunUpdatesWithNotificationsParams{
		Logger:   newTestLogger(t),
		Client:   client,
		Notifier: notifier,
		Update:   updateParams.Params{CurrentContainerID: currentID},
	})
}

// TestRunUpdatesWithNotifications_RemovesOldInstanceImageOnce verifies that a
// session removes the image of an old Watchtower instance found during the
// scan exactly once, and reports it in the image_cleanup event.
func TestRunUpdatesWithNotifications_RemovesOldInstanceImageOnce(t *testing.T) {
	t.Parallel()

	const currentID = "c000000000000000000000000000000000000000000000000000000000000000"

	current := cleanupTestWatchtower(currentID, "watchtower", "org/watchtower:2")
	old := cleanupTestWatchtower("a000000000000000000000000000000000000000000000000000000000000000",
		"watchtower-old-a", "org/watchtower:1")

	client := newMockClient(t)
	client.EXPECT().ListContainers(mock.Anything, mock.Anything).Return([]*container.Container{current, old}, nil)
	client.EXPECT().ListLabeledContainers(mock.Anything, labels.Watchtower).
		Return([]*container.Container{current, old}, nil)
	client.EXPECT().StopAndRemoveContainer(mock.Anything, old, mock.Anything).Return(nil).Once()
	client.EXPECT().IsContainerStale(mock.Anything, mock.Anything, mock.Anything, mock.Anything).
		RunAndReturn(func(_ context.Context, c *container.Container, _ updateConfig.Policy, _ *auth.Session) (bool, container.ImageID, string, error) {
			return false, c.ImageID(), "", nil
		}).Maybe()
	client.EXPECT().RemoveImageByID(mock.Anything, container.ImageID("org/watchtower:1"), []string{"org/watchtower:1"}).
		Return(nil).Once()

	notifier := mockUpdate.NewMockNotifier(t)
	expectSessionBatch(t, notifier)
	notifier.EXPECT().Notifies(mock.Anything, mock.Anything).Return(false).Maybe()

	broadcaster := events.NewBroadcaster()
	published, _ := broadcaster.SubscribeWithDone()

	RunUpdatesWithNotifications(t.Context(), RunUpdatesWithNotificationsParams{
		Logger:           newTestLogger(t),
		Client:           client,
		Notifier:         notifier,
		EventBroadcaster: broadcaster,
		Update:           updateParams.Params{Cleanup: true, CurrentContainerID: currentID},
	})

	// Events are published synchronously into the subscriber's buffer.
	var cleanup []events.ImageCleanupEntry

	for len(published) > 0 {
		if event := <-published; event.Type == "image_cleanup" {
			data, ok := event.Data.(events.ImageCleanupData)
			require.True(t, ok)

			cleanup = append(cleanup, data.Images...)
		}
	}

	assert.Equal(t, []events.ImageCleanupEntry{{
		ImageID:       "org/watchtower:1",
		ImageName:     "org/watchtower:1",
		ContainerID:   "a000000000000000000000000000000000000000000000000000000000000000",
		ContainerName: "watchtower-old-a",
	}}, cleanup)
}
