package config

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

// TestHandler_Handle verifies that the response returns the configuration as
// it was read.
func TestHandler_Handle(t *testing.T) {
	t.Parallel()

	want := ConfigData{MonitorOnly: true, Cleanup: true, FilterDesc: "all containers"}

	h := New(newTestLogger(t), func(_ context.Context) (ConfigData, error) { return want, nil })

	out, err := h.Handle(t.Context(), &struct{}{})
	require.NoError(t, err)

	assert.Equal(t, want, out.Body.Config)
	assert.Equal(t, "v1", out.Body.APIVersion)
}

// TestHandler_Handle_configError verifies that a configuration that cannot be
// read is a 500 error whose text leaves out the cause.
func TestHandler_Handle_configError(t *testing.T) {
	t.Parallel()

	h := New(newTestLogger(t), func(_ context.Context) (ConfigData, error) {
		return ConfigData{}, errors.New("config error")
	})

	out, err := h.Handle(t.Context(), &struct{}{})
	assert.Nil(t, out)

	statusErr, ok := errors.AsType[huma.StatusError](err)
	require.True(t, ok, "the error carries a status")
	assert.Equal(t, http.StatusInternalServerError, statusErr.GetStatus())
	assert.NotContains(t, err.Error(), "config error")
}
