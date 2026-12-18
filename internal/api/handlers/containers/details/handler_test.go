package details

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

// TestHandler_Handle verifies that the details lookup is called with the
// request's filters and that the response returns its result with the count.
func TestHandler_Handle(t *testing.T) {
	t.Parallel()

	want := []ContainerDetails{{Name: "container1", Image: "nginx:latest", Running: true}}

	var gotName, gotImage string

	h := New(newTestLogger(t), func(_ context.Context, name, image string) ([]ContainerDetails, error) {
		gotName, gotImage = name, image

		return want, nil
	})

	out, err := h.Handle(t.Context(), &Input{Name: "container1", Image: "nginx:latest"})
	require.NoError(t, err)

	assert.Equal(t, "container1", gotName)
	assert.Equal(t, "nginx:latest", gotImage)
	assert.Equal(t, want, out.Body.Containers)
	assert.Equal(t, 1, out.Body.Count)
	assert.Equal(t, "v1", out.Body.APIVersion)
}

// TestHandler_Handle_listError verifies that a failed lookup is a 500 error
// whose text leaves out the cause.
func TestHandler_Handle_listError(t *testing.T) {
	t.Parallel()

	h := New(newTestLogger(t), func(_ context.Context, _, _ string) ([]ContainerDetails, error) {
		return nil, errors.New("docker error")
	})

	out, err := h.Handle(t.Context(), &Input{})
	assert.Nil(t, out)

	statusErr, ok := errors.AsType[huma.StatusError](err)
	require.True(t, ok, "the error carries a status")
	assert.Equal(t, http.StatusInternalServerError, statusErr.GetStatus())
	assert.NotContains(t, err.Error(), "docker error")
}
