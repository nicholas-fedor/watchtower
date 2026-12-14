package client

import (
	"testing"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/mock"

	dockerContainer "github.com/moby/moby/api/types/container"
	dockerClient "github.com/moby/moby/client"

	mockContainer "github.com/nicholas-fedor/watchtower/internal/container/mocks"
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

// expectMissingImage expects the inspect of the running test container, whose
// image the daemon no longer has, as after a removal or a rebuild on the
// containerd image store.
//
// The container inspect succeeds and the image inspect reports not found, so
// callers end up with a container without image info unless stored image info
// stands in.
//
// Parameters:
//   - api: Mocked Docker API.
func expectMissingImage(api *mockContainer.MockAPIClient) {
	api.EXPECT().ContainerInspect(mock.Anything, testContainerID, dockerClient.ContainerInspectOptions{}).
		Return(dockerClient.ContainerInspectResult{Container: dockerContainer.InspectResponse{
			ID:    testContainerID,
			Name:  "/test-container",
			Image: "test-image:latest",
			State: &dockerContainer.State{
				Status:  "running",
				Running: true,
			},
			HostConfig: &dockerContainer.HostConfig{},
			Config: &dockerContainer.Config{
				Image: "test-image:latest",
			},
		}}, nil).Once()
	api.EXPECT().ImageInspect(mock.Anything, "test-image:latest").
		Return(dockerClient.ImageInspectResult{}, notFoundError("No such image")).Once()
}
