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
	"github.com/nicholas-fedor/watchtower/internal/container/oci"
	"github.com/nicholas-fedor/watchtower/internal/registry/ratelimit"
	mockUpdate "github.com/nicholas-fedor/watchtower/internal/update/mocks"
	updateParams "github.com/nicholas-fedor/watchtower/internal/update/params"
)

// TestUpdate_PostChecksTargetCurrentContainers verifies that post-check hooks
// run in the containers that exist after the update. An updated container's
// hook runs in its replacement, since the container scanned before the update
// has been removed, and an unchanged container's hook runs in that container.
func TestUpdate_PostChecksTargetCurrentContainers(t *testing.T) {
	t.Parallel()

	const (
		postCheck = "/post-check.sh"
		oldID     = "01d0000000000000000000000000000000000000000000000000000000000000"
		newID     = "e000000000000000000000000000000000000000000000000000000000000000"
	)

	// appContainer returns a running container with a post-check hook.
	appContainer := func(id string) *container.Container {
		return mockUpdate.CreateMockContainerWithConfig(
			id,
			"/app",
			"org/app:latest",
			true,
			false,
			time.Now(),
			&dockerContainer.Config{
				Image: "org/app:latest",
				Labels: map[string]string{
					"com.centurylinklabs.watchtower.lifecycle.post-check": postCheck,
				},
			},
		)
	}

	tests := []struct {
		name string
		// stale reports whether the scanned container has a newer image.
		stale bool
		// wantTarget is the ID of the container the post-check runs in.
		wantTarget container.ContainerID
	}{
		{name: "updated container", stale: true, wantTarget: newID},
		{name: "unchanged container", stale: false, wantTarget: oldID},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			scanned := appContainer(oldID)
			afterUpdate := scanned

			client := newMockClient(t)
			client.EXPECT().IsContainerStale(mock.Anything, scanned, mock.Anything, mock.Anything).
				Return(tt.stale, container.ImageID("sha256:new"), "", nil).Once()

			if tt.stale {
				afterUpdate = appContainer(newID)

				client.EXPECT().GetImageAnnotations(mock.Anything, mock.Anything).Return(oci.Annotations{})
				client.EXPECT().CreateContainer(mock.Anything, scanned, scanned.ReplacementName()).
					Return(container.ContainerID(newID), nil).Once()
				client.EXPECT().StopContainer(mock.Anything, scanned, mock.Anything).Return(nil).Once()
				client.EXPECT().RenameContainer(mock.Anything, scanned.ID(), scanned.ReplacedName()).Return(nil).Once()
				client.EXPECT().RenameContainer(mock.Anything, container.ContainerID(newID), scanned.Name()).Return(nil).Once()
				client.EXPECT().StartContainerByID(mock.Anything, container.ContainerID(newID)).Return(nil).Once()
				client.EXPECT().GetContainer(mock.Anything, container.ContainerID(newID)).Return(afterUpdate, nil)
				client.EXPECT().RemoveContainer(mock.Anything, scanned).Return(nil).Once()
			}

			// The scan lists the container before the update, and the post-checks
			// list again to find the containers that exist afterwards.
			client.EXPECT().ListContainers(mock.Anything, mock.Anything).
				Return([]*container.Container{scanned}, nil).Once()
			client.EXPECT().ListContainers(mock.Anything, mock.Anything).
				Return([]*container.Container{afterUpdate}, nil).Once()

			var targets []container.ContainerID

			client.EXPECT().
				ExecuteCommand(mock.Anything, mock.Anything, postCheck, mock.Anything, mock.Anything).
				Run(func(_ context.Context, c *container.Container, _ string, _ int, _ string) {
					targets = append(targets, c.ID())
				}).
				Return(false, nil)

			_, _, err := update(newTestLogger(t), t.Context(), client, updateParams.Params{LifecycleHooks: true}, ratelimit.New(), nil)
			require.NoError(t, err)

			assert.Equal(t, []container.ContainerID{tt.wantTarget}, targets)
		})
	}
}
