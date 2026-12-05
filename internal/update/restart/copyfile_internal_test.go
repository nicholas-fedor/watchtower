package restart

import (
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	cerrdefs "github.com/containerd/errdefs"

	"github.com/nicholas-fedor/watchtower/internal/container"
	mockUpdate "github.com/nicholas-fedor/watchtower/internal/update/mocks"
	updateParams "github.com/nicholas-fedor/watchtower/internal/update/params"
	mockRestart "github.com/nicholas-fedor/watchtower/internal/update/restart/mocks"
)

// staleMockContainer returns a stale container for the copy-file recreate tests.
//
// Returns:
//   - *container.Container: The stale container.
func staleMockContainer() *container.Container {
	source := mockUpdate.CreateMockContainer("container-id", "/app", "app:latest", time.Now())
	source.SetStale(true)

	return source
}

// TestStopStaleContainerCopyFile verifies that Watchtower snapshots the
// labeled files of a stale container before it creates the replacement and
// does not discard the snapshot on success. When the snapshot fails,
// Watchtower returns its error without stopping the container. When the stop
// fails or the container has already disappeared, Watchtower discards the
// snapshot and removes the replacement.
func TestStopStaleContainerCopyFile(t *testing.T) {
	t.Parallel()

	t.Run("snapshots before the create and does not discard on success", func(t *testing.T) {
		t.Parallel()

		source := staleMockContainer()
		client := mockRestart.NewMockClient(t)
		mock.InOrder(
			client.EXPECT().SnapshotCopyFiles(mock.Anything, source).Return(nil).Once(),
			expectEarlyCreate(client, source, "new-app"),
			client.EXPECT().StopContainer(mock.Anything, source, time.Second).Return(nil).Once(),
			client.EXPECT().RenameContainer(mock.Anything, source.ID(), source.ReplacedName()).Return(nil).Once(),
			expectPlaced(client, source, "new-app"),
		)

		r, err := stopStaleContainer(
			newTestLogger(t),
			t.Context(),
			source,
			nil,
			client,
			updateParams.Params{Timeout: time.Second},
			nil,
		)
		require.NoError(t, err)
		require.NotNil(t, r)
		assert.Equal(t, container.ContainerID("new-app"), r.newID)
	})

	t.Run("does not stop when snapshot fails", func(t *testing.T) {
		t.Parallel()

		source := staleMockContainer()
		client := mockRestart.NewMockClient(t)
		snapshotErr := errors.New("denied")

		client.EXPECT().
			SnapshotCopyFiles(mock.Anything, source).
			Return(snapshotErr)

		_, err := stopStaleContainer(
			newTestLogger(t),
			t.Context(),
			source,
			nil,
			client,
			updateParams.Params{Timeout: time.Second},
			nil,
		)
		require.ErrorIs(t, err, snapshotErr)
		assert.ErrorContains(t, err, "snapshot copy-file paths")
	})

	t.Run("discards the snapshot when stop fails", func(t *testing.T) {
		t.Parallel()

		source := staleMockContainer()
		unstarted := mockUpdate.CreateMockContainer("new-app", "/app-replacement", "app:latest", time.Now())
		client := mockRestart.NewMockClient(t)
		mock.InOrder(
			client.EXPECT().SnapshotCopyFiles(mock.Anything, source).Return(nil).Once(),
			expectEarlyCreate(client, source, "new-app"),
			client.EXPECT().StopContainer(mock.Anything, source, time.Second).Return(errors.New("busy")).Once(),
			client.EXPECT().GetContainer(mock.Anything, container.ContainerID("new-app")).Return(unstarted, nil).Once(),
			client.EXPECT().StopAndRemoveContainer(mock.Anything, unstarted, mock.Anything).Return(nil).Once(),
			client.EXPECT().DiscardCopyFiles(source.ID()).Once(),
		)

		_, err := stopStaleContainer(
			newTestLogger(t),
			t.Context(),
			source,
			nil,
			client,
			updateParams.Params{Timeout: time.Second},
			nil,
		)
		require.Error(t, err)
	})

	t.Run("skips and discards the snapshot when the container is already gone", func(t *testing.T) {
		t.Parallel()

		source := staleMockContainer()
		unstarted := mockUpdate.CreateMockContainer("new-app", "/app-replacement", "app:latest", time.Now())
		client := mockRestart.NewMockClient(t)
		mock.InOrder(
			client.EXPECT().SnapshotCopyFiles(mock.Anything, source).Return(nil).Once(),
			expectEarlyCreate(client, source, "new-app"),
			client.EXPECT().StopContainer(mock.Anything, source, time.Second).Return(cerrdefs.ErrNotFound).Once(),
			client.EXPECT().GetContainer(mock.Anything, container.ContainerID("new-app")).Return(unstarted, nil).Once(),
			client.EXPECT().StopAndRemoveContainer(mock.Anything, unstarted, mock.Anything).Return(nil).Once(),
			client.EXPECT().DiscardCopyFiles(source.ID()).Once(),
		)

		r, err := stopStaleContainer(
			newTestLogger(t),
			t.Context(),
			source,
			nil,
			client,
			updateParams.Params{Timeout: time.Second},
			nil,
		)
		assert.Nil(t, r)
		assert.True(t, isSkip(err))
		assert.ErrorIs(t, err, errContainerGone)
	})
}
