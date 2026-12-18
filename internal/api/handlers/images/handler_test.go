package images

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

// TestHandler_Handle verifies that the response lists the images that
// pass the request's name and ID filters, with their count.
func TestHandler_Handle(t *testing.T) {
	t.Parallel()

	nginx := ImageStatus{Name: "nginx:latest", ImageID: "sha256:abc", Digest: "sha256:def", Containers: 2}
	redis := ImageStatus{Name: "redis:7", ImageID: "sha256:123", Digest: "sha256:456", Containers: 1}

	tests := []struct {
		name string
		in   Input
		want []ImageStatus
	}{
		{name: "no filter", in: Input{}, want: []ImageStatus{nginx, redis}},
		{name: "by name", in: Input{Name: "redis:7"}, want: []ImageStatus{redis}},
		{name: "by ID", in: Input{ID: "sha256:abc"}, want: []ImageStatus{nginx}},
		{name: "by name and ID of two images", in: Input{Name: "redis:7", ID: "sha256:abc"}, want: []ImageStatus{}},
		{name: "no match", in: Input{Name: "nonexistent"}, want: []ImageStatus{}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			h := New(newTestLogger(t), func(_ context.Context) ([]ImageStatus, error) {
				return []ImageStatus{nginx, redis}, nil
			})

			out, err := h.Handle(t.Context(), &tt.in)
			require.NoError(t, err)

			assert.Equal(t, tt.want, out.Body.Images)
			assert.Equal(t, len(tt.want), out.Body.Count)
			assert.Equal(t, "v1", out.Body.APIVersion)
		})
	}
}

// TestHandler_Handle_listError verifies that a failed listing is a 500 error
// whose text leaves out the cause.
func TestHandler_Handle_listError(t *testing.T) {
	t.Parallel()

	h := New(newTestLogger(t), func(_ context.Context) ([]ImageStatus, error) {
		return nil, errors.New("docker error")
	})

	out, err := h.Handle(t.Context(), &Input{})
	assert.Nil(t, out)

	statusErr, ok := errors.AsType[huma.StatusError](err)
	require.True(t, ok, "the error carries a status")
	assert.Equal(t, http.StatusInternalServerError, statusErr.GetStatus())
	assert.NotContains(t, err.Error(), "docker error")
}
