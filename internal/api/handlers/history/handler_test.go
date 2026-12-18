package history

import (
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nicholas-fedor/watchtower/internal/observability/metrics"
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

// bound returns a time bound that a request gave.
//
// Parameters:
//   - value: The time the request gives.
//
// Returns:
//   - timeBound: The bound, marked as given.
func bound(value time.Time) timeBound {
	return timeBound{Value: value, IsSet: true}
}

// TestHandler_Handle verifies that the response lists the entries the history
// returns with their count, including the containers an entry lists.
func TestHandler_Handle(t *testing.T) {
	t.Parallel()

	entries := []metrics.HistoryEntry{
		{Scanned: 5, Skipped: 5},
		{
			Scanned: 5, Updated: 1, Skipped: 4,
			Containers: []metrics.ContainerOutcome{
				{Name: "web", Image: "nginx:latest", ImageID: "aaa", LatestImageID: "bbb", State: "Updated"},
			},
		},
	}

	h := New(newTestLogger(t), func(_, _ *time.Time, _ int) []metrics.HistoryEntry { return entries })

	out, err := h.Handle(t.Context(), &Input{})
	require.NoError(t, err)

	assert.Equal(t, entries, out.Body.Entries)
	assert.Equal(t, 2, out.Body.Count)
	assert.Equal(t, "v1", out.Body.APIVersion)

	_, err = time.Parse(time.RFC3339, out.Body.Timestamp)
	assert.NoError(t, err, "the timestamp is RFC 3339")
}

// TestHandler_Handle_filters verifies which filters the history is read with. A time
// the request leaves out is passed as nil, and one it gives keeps its instant
// and its zone. The zero time counts as a time the request gives.
func TestHandler_Handle_filters(t *testing.T) {
	t.Parallel()

	since := time.Date(2024, 1, 1, 0, 0, 0, 0, time.FixedZone("", 5*3600+30*60))
	until := time.Date(2024, 6, 1, 0, 0, 0, 123000000, time.UTC)

	var zero time.Time

	tests := []struct {
		name      string
		in        Input
		wantSince *time.Time
		wantUntil *time.Time
		wantLimit int
	}{
		{name: "no filter", in: Input{}},
		{name: "since alone", in: Input{Since: bound(since)}, wantSince: &since},
		{name: "until alone", in: Input{Until: bound(until)}, wantUntil: &until},
		{
			name:      "range and limit",
			in:        Input{Since: bound(since), Until: bound(until), Limit: 10},
			wantSince: &since,
			wantUntil: &until,
			wantLimit: 10,
		},
		{
			name:      "since equal to until",
			in:        Input{Since: bound(until), Until: bound(until)},
			wantSince: &until,
			wantUntil: &until,
		},
		{name: "zero time as since", in: Input{Since: bound(zero)}, wantSince: &zero},
		{name: "zero time as until", in: Input{Until: bound(zero)}, wantUntil: &zero},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var (
				gotSince, gotUntil *time.Time
				gotLimit           int
			)

			h := New(newTestLogger(t), func(since, until *time.Time, limit int) []metrics.HistoryEntry {
				gotSince, gotUntil, gotLimit = since, until, limit

				return nil
			})

			_, err := h.Handle(t.Context(), &tt.in)
			require.NoError(t, err)

			assert.Equal(t, tt.wantSince, gotSince)
			assert.Equal(t, tt.wantUntil, gotUntil)
			assert.Equal(t, tt.wantLimit, gotLimit)
		})
	}
}

// TestHandler_Handle_sinceAfterUntil verifies that a range that ends before it
// starts is a 400 error and never reaches the history.
func TestHandler_Handle_sinceAfterUntil(t *testing.T) {
	t.Parallel()

	h := New(newTestLogger(t), func(_, _ *time.Time, _ int) []metrics.HistoryEntry {
		t.Error("the history was read for an invalid range")

		return nil
	})

	later := time.Date(2024, 6, 1, 0, 0, 0, 0, time.UTC)

	out, err := h.Handle(t.Context(), &Input{Since: bound(later), Until: bound(later.Add(-time.Hour))})
	assert.Nil(t, out)

	statusErr, ok := errors.AsType[huma.StatusError](err)
	require.True(t, ok, "the error carries a status")
	assert.Equal(t, http.StatusBadRequest, statusErr.GetStatus())
}
