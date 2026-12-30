package selfupdate

import (
	"context"
	"strings"
	"testing"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	cerrdefs "github.com/containerd/errdefs"
	dockerContainer "github.com/moby/moby/api/types/container"

	"github.com/nicholas-fedor/watchtower/internal/container"
	containerImage "github.com/nicholas-fedor/watchtower/internal/container/image"
	"github.com/nicholas-fedor/watchtower/internal/container/labels"
	"github.com/nicholas-fedor/watchtower/internal/container/provenance"
	"github.com/nicholas-fedor/watchtower/internal/testutil/logcapture"
	mockSelfupdate "github.com/nicholas-fedor/watchtower/internal/update/selfupdate/mocks"
)

// handoffEnv returns the orchestrator environment for replacing the old test
// container by one running watchtower:v2 under the name watchtower, with no
// network container or image cleanup.
//
// Returns:
//   - orchestratorEnv: The environment the old instance would pass.
func handoffEnv() orchestratorEnv {
	return orchestratorEnv{
		oldID:            orchestratorOldID,
		newImage:         orchestratorNewImage,
		newImageID:       "",
		gitCommit:        "",
		gitTag:           "",
		originalName:     orchestratorOriginalName,
		networkContainer: "",
		cleanup:          false,
	}
}

// Test_orchestrateSelfUpdate verifies the self-update handoff:
//   - the replacement uses the new image and names the old container in its
//     chain
//   - a recreation because of another container keeps the image the old
//     container runs
//   - old image cleanup tolerates an image in use or already gone
func Test_orchestrateSelfUpdate(t *testing.T) {
	t.Parallel()

	// The orchestrator inspects the old container again, so the labels it finds
	// still have the commit from before the update.
	stamps := []struct {
		name       string
		newImageID container.ImageID
		commit     string
		tag        string
		// wantCommit and wantTag are the replacement's Git labels.
		wantCommit string
		wantTag    string
	}{
		{
			name: "registry image removes the Git labels", newImageID: "sha256:accepted",
		},
		{
			name: "Git build under its own name", newImageID: "sha256:built",
			commit: "new-commit", tag: "v2", wantCommit: "new-commit", wantTag: "v2",
		},
		{
			name: "update without an exact image removes the Git labels",
		},
	}

	for _, tt := range stamps {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			old := orchestratorContainer(orchestratorOldID, orchestratorOldName, true)
			provenance.ApplyGitStamp(old, "old-commit", "v1")

			client := mockSelfupdate.NewMockHandoffClient(t)
			expectHandoffSuccess(client, old).Run(func(_ context.Context, created *container.Container, _ string) {
				commit, tag := provenance.LastStamp(created)
				assert.Equal(t, tt.wantCommit, commit)
				assert.Equal(t, tt.wantTag, tag)
				assert.Equal(t, orchestratorNewImage, created.ImageName())
				assert.Equal(t, tt.newImageID, created.ReplacementImage())
			})

			env := handoffEnv()
			env.newImageID = tt.newImageID
			env.gitCommit, env.gitTag = tt.commit, tt.tag

			err := orchestrateSelfUpdate(newTestLogger(t), t.Context(), client, env)
			require.NoError(t, err)
		})
	}

	// A new image ID that is the ID of the image the old container runs means
	// another container caused the recreation. The replacement then keeps
	// that image under the old container's unchanged image reference.
	t.Run("keeps the image the old container runs when the new image ID is its ID", func(t *testing.T) {
		t.Parallel()

		old := orchestratorContainer(orchestratorOldID, orchestratorOldName, true)
		client := mockSelfupdate.NewMockHandoffClient(t)
		expectHandoffSuccess(client, old).Run(func(_ context.Context, created *container.Container, _ string) {
			assert.True(t, created.RestartsForAnother())
			assert.Equal(t, orchestratorOldImage, created.ImageName())
		})

		env := handoffEnv()
		env.newImageID = container.ImageID(old.ContainerInfo().Image)

		err := orchestrateSelfUpdate(newTestLogger(t), t.Context(), client, env)
		require.NoError(t, err)
	})

	// Docker stores a network container by the ID it had when the old
	// container was created. A network container recreated in the same
	// session has a new ID, so the replacement joins it by the name the old
	// instance passed. A network container that still exists is inspected
	// under its own name and stays as it is.
	t.Run("creates the replacement against the network container's name", func(t *testing.T) {
		t.Parallel()

		staleID := "container:" + strings.Repeat("ab", 32)

		tests := []struct {
			name             string
			networkMode      string
			networkContainer string
			want             string
		}{
			{
				name:             "stale ID replaced by the passed name",
				networkMode:      staleID,
				networkContainer: "vpn",
				want:             "container:vpn",
			},
			{
				name:             "existing network container kept",
				networkMode:      "container:vpn-old",
				networkContainer: "vpn",
				want:             "container:vpn-old",
			},
			{
				name:        "no name passed by an older instance",
				networkMode: staleID,
				want:        staleID,
			},
			{
				name:             "own network left as it is",
				networkMode:      "bridge",
				networkContainer: "vpn",
				want:             "bridge",
			},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				t.Parallel()

				old := orchestratorContainer(orchestratorOldID, orchestratorOldName, true)
				old.ContainerInfo().HostConfig.NetworkMode = dockerContainer.NetworkMode(tt.networkMode)

				client := mockSelfupdate.NewMockHandoffClient(t)
				expectHandoffSuccess(client, old).Run(func(_ context.Context, created *container.Container, _ string) {
					assert.Equal(t, tt.want, string(created.GetCreateHostConfig().NetworkMode))
				})

				env := handoffEnv()
				env.networkContainer = tt.networkContainer

				err := orchestrateSelfUpdate(newTestLogger(t), t.Context(), client, env)
				require.NoError(t, err)
			})
		}
	})

	t.Run("adds the old container to the chain its replacement is created with", func(t *testing.T) {
		t.Parallel()

		old := orchestratorContainer(orchestratorOldID, orchestratorOldName, true)
		old.SetLabel(labels.ContainerChain, "prev-id")

		client := mockSelfupdate.NewMockHandoffClient(t)
		expectHandoffSuccess(client, old).Run(func(_ context.Context, created *container.Container, _ string) {
			gotChain, present := created.GetContainerChain()
			assert.True(t, present)
			assert.Equal(t, "prev-id,"+orchestratorOldID, gotChain)
		})

		err := orchestrateSelfUpdate(newTestLogger(t), t.Context(), client, handoffEnv())
		require.NoError(t, err)
	})

	t.Run("removes the old image after a successful handoff when cleanup is enabled", func(t *testing.T) {
		t.Parallel()

		old := orchestratorContainer(orchestratorOldID, orchestratorOldName, true)
		client := mockSelfupdate.NewMockHandoffClient(t)
		expectHandoffSuccess(client, old)
		client.EXPECT().RemoveImageByID(mock.Anything, old.ImageID(), []string{orchestratorOldImage}).Return(nil).Once()

		env := handoffEnv()
		env.cleanup = true

		err := orchestrateSelfUpdate(newTestLogger(t), t.Context(), client, env)
		require.NoError(t, err)
	})

	t.Run("does not remove the old image when cleanup is disabled", func(t *testing.T) {
		t.Parallel()

		// The mock has no image removal expectation, so a removal fails the test.
		old := orchestratorContainer(orchestratorOldID, orchestratorOldName, true)
		client := mockSelfupdate.NewMockHandoffClient(t)
		expectHandoffSuccess(client, old)

		err := orchestrateSelfUpdate(newTestLogger(t), t.Context(), client, handoffEnv())
		require.NoError(t, err)
	})

	t.Run("treats an in-use old image as a non-fatal skip", func(t *testing.T) {
		t.Parallel()

		old := orchestratorContainer(orchestratorOldID, orchestratorOldName, true)
		client := mockSelfupdate.NewMockHandoffClient(t)
		expectHandoffSuccess(client, old)
		client.EXPECT().RemoveImageByID(mock.Anything, old.ImageID(), []string{orchestratorOldImage}).
			Return(containerImage.ErrImageInUse).Once()

		env := handoffEnv()
		env.cleanup = true

		err := orchestrateSelfUpdate(newTestLogger(t), t.Context(), client, env)
		require.NoError(t, err)
	})

	t.Run("treats an old image that a tag keeps as a skip without a warning", func(t *testing.T) {
		t.Parallel()

		old := orchestratorContainer(orchestratorOldID, orchestratorOldName, true)
		client := mockSelfupdate.NewMockHandoffClient(t)
		expectHandoffSuccess(client, old)
		client.EXPECT().RemoveImageByID(mock.Anything, old.ImageID(), []string{orchestratorOldImage}).
			Return(containerImage.ErrImageTagged).Once()

		env := handoffEnv()
		env.cleanup = true

		log, logs := logcapture.New(zerolog.WarnLevel)

		err := orchestrateSelfUpdate(log, t.Context(), client, env)
		require.NoError(t, err)
		assert.NotContains(t, logs.String(), "cleanup of the old image failed")
	})

	t.Run("treats a missing old image as a non-fatal skip", func(t *testing.T) {
		t.Parallel()

		old := orchestratorContainer(orchestratorOldID, orchestratorOldName, true)
		client := mockSelfupdate.NewMockHandoffClient(t)
		expectHandoffSuccess(client, old)
		client.EXPECT().RemoveImageByID(mock.Anything, old.ImageID(), []string{orchestratorOldImage}).
			Return(cerrdefs.ErrNotFound).Once()

		env := handoffEnv()
		env.cleanup = true

		err := orchestrateSelfUpdate(newTestLogger(t), t.Context(), client, env)
		require.NoError(t, err)
	})
}
