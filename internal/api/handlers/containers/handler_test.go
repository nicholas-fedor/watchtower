package containers

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/danielgtaylor/huma/v2"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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

// TestHandler_Handle verifies that the response lists the containers
// that pass the request's name and image filters, with their count. A
// container must match every filter the request gives.
func TestHandler_Handle(t *testing.T) {
	t.Parallel()

	nginx := ContainerStatus{Name: "nginx-proxy", Image: "nginx:latest", ImageID: "sha256:abc", Digest: "sha256:def"}
	redis := ContainerStatus{Name: "redis-cache", Image: "redis:7", ImageID: "sha256:123", Digest: "sha256:456"}
	mysql := ContainerStatus{Name: "mysql-db", Image: "mysql:8.0", ImageID: "sha256:789", Digest: "sha256:012"}

	tests := []struct {
		name string
		in   Input
		want []ContainerStatus
	}{
		{name: "no filter", in: Input{}, want: []ContainerStatus{nginx, redis, mysql}},
		{name: "by name", in: Input{Name: "nginx-proxy"}, want: []ContainerStatus{nginx}},
		{name: "by image", in: Input{Image: "redis:7"}, want: []ContainerStatus{redis}},
		{name: "by name and image of one container", in: Input{Name: "mysql-db", Image: "mysql:8.0"}, want: []ContainerStatus{mysql}},
		{name: "by name and image of two containers", in: Input{Name: "redis-cache", Image: "mysql:8.0"}, want: []ContainerStatus{}},
		{name: "no match", in: Input{Name: "nonexistent"}, want: []ContainerStatus{}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			h := New(newTestLogger(t), func(_ context.Context) ([]ContainerStatus, error) {
				return []ContainerStatus{nginx, redis, mysql}, nil
			})

			out, err := h.Handle(t.Context(), &tt.in)
			require.NoError(t, err)

			assert.Equal(t, tt.want, out.Body.Containers)
			assert.Equal(t, len(tt.want), out.Body.Count)
			assert.Equal(t, "v1", out.Body.APIVersion)
		})
	}
}

// TestHandler_Handle_listError verifies that a failed listing is a 500 error
// whose text leaves out the cause.
func TestHandler_Handle_listError(t *testing.T) {
	t.Parallel()

	h := New(newTestLogger(t), func(_ context.Context) ([]ContainerStatus, error) {
		return nil, errors.New("docker error")
	})

	out, err := h.Handle(t.Context(), &Input{})
	assert.Nil(t, out)

	statusErr, ok := errors.AsType[huma.StatusError](err)
	require.True(t, ok, "the error carries a status")
	assert.Equal(t, http.StatusInternalServerError, statusErr.GetStatus())
	assert.NotContains(t, err.Error(), "docker error")
}
