package ratelimit

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nicholas-fedor/watchtower/internal/testutil/logcapture"
)

// TestRetryWindowOutcomes repeats the same outage with two retry windows.
// The first request takes six minutes before the registry sends its first
// 429. Each retry counts from that response.
func TestRetryWindowOutcomes(t *testing.T) {
	for _, tc := range []struct {
		name     string
		window   time.Duration
		recovers bool
	}{
		{"next delay exceeds the three-minute window", 3 * time.Minute, false},
		{"registry recovers within five minutes", 5 * time.Minute, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const image = "ghcr.io/example/worker:latest"

				log, buf := logcapture.NewJSON(zerolog.InfoLevel)
				scoped := log.With().Str("container", "worker").Str("image", image).Logger()
				ctx := WithRetryLogger(t.Context(), &scoped)
				limiter := NewWithBackoffWindow(tc.window)

				var (
					first time.Time
					calls []time.Duration
				)

				err := limiter.Do(ctx, log, "ghcr.io", func() error {
					if first.IsZero() {
						time.Sleep(6 * time.Minute)

						first = time.Now()
					}

					elapsed := time.Since(first)

					calls = append(calls, elapsed)
					if elapsed < 210*time.Second {
						return &Error{RetryAfter: 50127 * time.Nanosecond, Allowed: 44000, AllowedWindow: time.Minute}
					}

					return nil
				})

				t.Log(buf.String())
				require.Greater(t, len(calls), 10)
				last := len(calls) - 1
				assert.LessOrEqual(t, calls[last], tc.window)

				events := logcapture.Entries[logcapture.Entry](t, buf.String())
				require.Len(t, events, len(calls))

				for i, event := range events {
					assert.Equal(t, "info", event["level"])
					assert.Equal(t, "worker", event["container"])
					assert.Equal(t, image, event["image"])
					assert.Equal(t, "ghcr.io", event["host"])
					assert.Equal(t, tc.window.String(), event["backoff_window"])
					assert.InDelta(t, i+1, event["attempt"], 0)
				}

				for i, event := range events[:last] {
					delay := calls[i+1] - calls[i]
					assert.GreaterOrEqual(t, delay, minHonorWait)
					assert.LessOrEqual(t, delay, maxHonorWait)
					assert.Equal(t, "Registry request failed with HTTP 429. Retrying after delay", event["message"])
					assert.Equal(t, "no", event["notify"])
					assert.InDelta(t, i+1, event["retry"], 0)
					assert.InDelta(t, 0.050127, event["retry_after"], 0.000001)
					assert.InDelta(t, float64(delay)/float64(time.Millisecond), event["retry_delay"], 0.000001)
				}

				outcome := events[last]
				assert.InDelta(t, last, outcome["retries"], 0)
				assert.Equal(t, calls[last].Round(time.Millisecond).String(), outcome["elapsed"])

				if tc.recovers {
					require.NoError(t, err)
					assert.Equal(t, "Registry request succeeded after backoff", outcome["message"])
					assert.NotContains(t, outcome, "stop_reason")

					return
				}

				require.ErrorIs(t, err, ErrRateLimited)
				assert.Equal(t, "Registry retry window exhausted", outcome["message"])
				assert.Equal(t, "delay_exceeds_window", outcome["stop_reason"])
				assert.Equal(t, "no", outcome["notify"])
				assert.InDelta(t, 0.050127, outcome["retry_after"], 0.000001)
				assert.Greater(t, outcome["retry_delay"], float64(tc.window-calls[last])/float64(time.Millisecond))
				assert.Contains(t, err.Error(), "HTTP 429")
				assert.Contains(t, err.Error(), "retry window exhausted")
				assert.Contains(t, err.Error(), "retry-after 50.127µs allowed 44000 per 1m0s")
			})
		})
	}
}

// TestRetryWindowExpiresDuringAttempt lets the retry finish after the
// deadline. A second 429 must fail this request without another attempt.
func TestRetryWindowExpiresDuringAttempt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const window = time.Second

		log, buf := logcapture.NewJSON(zerolog.InfoLevel)
		start := time.Now()
		calls := 0
		err := NewWithBackoffWindow(window).Do(t.Context(), log, "registry.example", func() error {
			calls++
			if calls == 2 {
				time.Sleep(2 * time.Second)
			}

			return &Error{RetryAfter: time.Millisecond}
		})
		require.ErrorIs(t, err, ErrRateLimited)
		require.Equal(t, 2, calls)
		assert.Greater(t, time.Since(start), window)

		t.Log(buf.String())
		events := logcapture.Entries[logcapture.Entry](t, buf.String())
		require.Len(t, events, 2)
		assert.Equal(t, "Registry retry window exhausted", events[1]["message"])
		assert.Equal(t, "window_expired", events[1]["stop_reason"])
		assert.Equal(t, "1s", events[1]["backoff_window"])
		assert.Equal(t, time.Since(start).Round(time.Millisecond).String(), events[1]["elapsed"])
		assert.InDelta(t, 1, events[1]["retries"], 0)
	})
}

// TestBackoffFailure checks that the caller gets the original 429 even
// without a logger. A delay that would exceed the window does not count.
func TestBackoffFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		limiter := NewWithBackoffWindow(200 * time.Millisecond)
		limit := &Error{RetryAfter: time.Microsecond}
		start := time.Now()

		err := limiter.Do(t.Context(), nil, "ghcr.io", func() error { return limit })
		require.ErrorIs(t, err, limit)
		require.ErrorIs(t, err, ErrRateLimited)
		stats, ok := errors.AsType[*BackoffError](err)
		require.True(t, ok)
		assert.Equal(t, 1, stats.Retries)
		assert.Equal(t, time.Since(start).Round(time.Millisecond), stats.Elapsed)
		assert.Equal(t, 200*time.Millisecond, stats.Window)
		assert.Contains(t, err.Error(), "1 retry in "+stats.Elapsed.String()+", backoff window 200ms")
	})
}

// TestBackoffCancellation checks that a canceled wait reports neither
// recovery nor exhaustion. The scheduled retry never ran.
func TestBackoffCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		log, buf := logcapture.NewJSON(zerolog.InfoLevel)

		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		defer cancel()

		err := NewWithBackoffWindow(time.Second).Do(ctx, log, "ghcr.io", func() error { return &Error{} })
		require.ErrorIs(t, err, context.DeadlineExceeded)
		events := logcapture.Entries[logcapture.Entry](t, buf.String())
		require.Len(t, events, 2)
		assert.Equal(t, "Registry backoff stopped before recovery", events[1]["message"])
		assert.Equal(t, "no", events[1]["notify"])
		assert.InDelta(t, 0, events[1]["retries"], 0)
	})
}

// TestImmediateStopDoesNotReportWindowExpiry checks limits that do not start a retry window.
func TestImmediateStopDoesNotReportWindowExpiry(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		limit  *Error
		window time.Duration
	}{
		{"disabled", &Error{}, 0},
		{"pull quota", FromError(errors.New(hubPullLimit)), DefaultBackoffWindow},
		{"long registry wait", &Error{RetryAfter: time.Hour}, DefaultBackoffWindow},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			log, buf := logcapture.NewJSON(zerolog.InfoLevel)
			calls := 0
			err := NewWithBackoffWindow(tc.window).Do(t.Context(), log, "registry.example", func() error {
				calls++
				if calls > 1 {
					t.Fatal("retried an ineligible request")
				}

				return tc.limit
			})
			require.ErrorIs(t, err, tc.limit)
			assert.NotContains(t, err.Error(), "window exhausted")
			assert.Empty(t, logcapture.Messages(t, buf.String(), "info"))
		})
	}
}

// TestRetryAfterBuffer checks the time between actual attempts on both sides
// of the floor. At the upper limit the buffer would exceed the budget.
func TestRetryAfterBuffer(t *testing.T) {
	for _, raw := range []string{"1.25426ms", "50.127µs", "228.404µs", "99.999ms", "100ms", "1s", "29.999s", "30s"} {
		t.Run(raw, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				after, err := time.ParseDuration(raw)
				require.NoError(t, err)

				var first time.Time

				attempts := 0

				err = NewWithBackoffWindow(DefaultBackoffWindow).Do(t.Context(), nil, "ghcr.io", func() error {
					attempts++
					if attempts == 1 {
						first = time.Now()

						return FromError(errors.New("toomanyrequests: retry-after: " + raw + ", allowed: 44000/minute"))
					}

					assert.GreaterOrEqual(t, time.Since(first), max(minHonorWait, after+time.Millisecond))

					return nil
				})
				if after == maxHonorWait {
					require.ErrorIs(t, err, ErrRateLimited)
					assert.Equal(t, 1, attempts)

					return
				}

				require.NoError(t, err)
				assert.Equal(t, 2, attempts)
			})
		})
	}
}

// TestChangingRetryAfter checks that each new hint sets the next delay,
// including a switch from exponential backoff to a longer registry wait.
func TestChangingRetryAfter(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		log, buf := logcapture.NewJSON(zerolog.InfoLevel)
		start := time.Now()

		var calls []time.Duration

		err := NewWithBackoffWindow(5*time.Second).Do(t.Context(), log, "ghcr.io", func() error {
			calls = append(calls, time.Since(start))
			switch len(calls) {
			case 1:
				return &Error{RetryAfter: 50 * time.Microsecond}
			case 2:
				return &Error{RetryAfter: time.Second}
			default:
				return nil
			}
		})
		require.NoError(t, err)
		require.Len(t, calls, 3)
		assert.GreaterOrEqual(t, calls[2]-calls[1], time.Second+time.Millisecond)
		events := logcapture.Entries[logcapture.Entry](t, buf.String())
		require.Len(t, events, 3)
		assert.InDelta(t, 1000, events[1]["retry_after"], 0)
		assert.Equal(t, "Registry request succeeded after backoff", events[2]["message"])
	})
}

// TestUnconfiguredRetry keeps the existing 30-second limit, debug fields
// and original error when the operator leaves the window unset.
func TestUnconfiguredRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		log, buf := logcapture.NewJSON(zerolog.DebugLevel)
		limit := &Error{RetryAfter: maxHonorWait}
		start := time.Now()
		err := New().Do(t.Context(), log, "ghcr.io", func() error { return limit })
		require.ErrorIs(t, err, limit)
		assert.Same(t, limit, err)
		assert.Equal(t, maxHonorWait, time.Since(start))

		events := logcapture.Entries[logcapture.Entry](t, buf.String())
		require.Len(t, events, 2)
		assert.Equal(t, "debug", events[0]["level"])
		assert.InDelta(t, 30000, events[0]["retry_after"], 0)
		assert.NotContains(t, events[0], "retry_delay")
		assert.InDelta(t, 30000, events[1]["honored_wait"], 0)
		assert.Equal(t, "debug", events[1]["level"])
		assert.Equal(t, limit.Error(), events[1]["error"])
	})
}

// TestRetryWindowBoundsRegistryHint checks that a longer registry wait
// that exceeds the window stops the retries.
func TestRetryWindowBoundsRegistryHint(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		limiter := NewWithBackoffWindow(200 * time.Millisecond)
		calls := 0
		err := limiter.Do(t.Context(), nil, "ghcr.io", func() error {
			calls++

			return &Error{RetryAfter: time.Second}
		})
		require.ErrorIs(t, err, ErrRateLimited)
		assert.Equal(t, 1, calls)
		assert.Zero(t, time.Since(start))
	})
}
