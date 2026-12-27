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

// TestSharedCooldownRespectsRetryWindow starts two pulls on the same host.
// The second 429 extends the shared cooldown beyond the first pull's
// deadline. The second pull still has time to retry.
func TestSharedCooldownRespectsRetryWindow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const (
			host   = "ghcr.io"
			window = 200 * time.Millisecond
		)

		limiter := NewWithBackoffWindow(window)
		ctx := t.Context()
		started := make(chan struct{})
		done := make(chan error, 1)
		siblingCalls := 0

		go func() {
			done <- limiter.Do(ctx, nil, host, func() error {
				siblingCalls++
				if siblingCalls > 1 {
					return nil
				}

				// Both requests are in flight before either gets a 429.
				// The sibling's cooldown ends at 210 ms, its window at 280 ms.
				close(started)
				time.Sleep(80 * time.Millisecond)

				return &Error{RetryAfter: 130 * time.Millisecond}
			})
		}()

		<-started

		first := time.Now()
		limit := &Error{RetryAfter: time.Millisecond}
		calls := 0
		err := limiter.Do(ctx, nil, host, func() error {
			calls++

			return limit
		})
		elapsed := time.Since(first)
		siblingErr := <-done

		require.ErrorIs(t, err, limit)
		assert.Equal(t, 1, calls)
		assert.LessOrEqual(t, elapsed, window)

		stats, ok := errors.AsType[*BackoffError](err)
		require.True(t, ok)
		assert.Zero(t, stats.Retries, "The scheduled retry never ran")
		require.NoError(t, siblingErr)
		assert.Equal(t, 2, siblingCalls)
	})
}

// TestCancelDuringRetryCooldown checks that the caller can still cancel a
// retry waiting for a sibling's cooldown, even with time left in its window.
func TestCancelDuringRetryCooldown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const timeout = 175 * time.Millisecond

		limiter := NewWithBackoffWindow(time.Second)

		ctx, cancel := context.WithTimeout(t.Context(), timeout)
		defer cancel()

		go func() {
			time.Sleep(50 * time.Millisecond)
			limiter.Observe("ghcr.io", &Error{RetryAfter: 300 * time.Millisecond})
		}()

		first := time.Now()
		calls := 0
		err := limiter.Do(ctx, nil, "ghcr.io", func() error {
			calls++

			return &Error{RetryAfter: time.Millisecond}
		})
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.NotErrorIs(t, err, ErrRateLimited)
		assert.Equal(t, timeout, time.Since(first))
		assert.Equal(t, 1, calls)
	})
}

// BenchmarkUnthrottledRequest compares the cost of a successful request
// with the default settings and with an explicit retry window.
func BenchmarkUnthrottledRequest(b *testing.B) {
	run := func(b *testing.B, limiter *Limiter) {
		b.Helper()

		ctx := b.Context()
		b.ReportAllocs()

		for b.Loop() {
			err := limiter.Do(ctx, nil, "ghcr.io", func() error { return nil })
			if err != nil {
				b.Fatal(err)
			}
		}
	}

	b.Run("default", func(b *testing.B) { run(b, New()) })
	b.Run("configured", func(b *testing.B) { run(b, NewWithBackoffWindow(DefaultBackoffWindow)) })
}

// TestRetrySlotDeadline checks that a blocked pull slot cannot extend the
// window and that a canceled wait does not count as another pull.
func TestRetrySlotDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const window = 200 * time.Millisecond

		start := time.Now()
		pulls, releases := 0, 0
		waitForSlot := func(ctx context.Context) (func(), error) {
			if pulls == 0 {
				return func() { releases++ }, nil
			}

			require.Equal(t, 1, releases)
			<-ctx.Done()

			return nil, ctx.Err()
		}

		log, buf := logcapture.NewJSON(zerolog.InfoLevel)
		err := NewWithBackoffWindow(window).DoWithSlot(t.Context(), log, "ghcr.io", waitForSlot, func() error {
			pulls++

			return &Error{RetryAfter: 50 * time.Microsecond}
		})
		require.ErrorIs(t, err, ErrRateLimited)
		assert.Equal(t, window, time.Since(start))
		assert.Equal(t, 1, pulls)
		assert.Equal(t, 1, releases)

		t.Log(buf.String())
		events := logcapture.Entries[logcapture.Entry](t, buf.String())
		require.Len(t, events, 2)
		assert.Equal(t, "Registry request failed with HTTP 429. Retrying after delay", events[0]["message"])
		assert.Equal(t, "Registry retry window exhausted", events[1]["message"])
		assert.Equal(t, "info", events[1]["level"])
		assert.Equal(t, "window_expired", events[1]["stop_reason"])
		assert.Equal(t, "no", events[1]["notify"])
		assert.Equal(t, window.String(), events[1]["elapsed"])
		assert.Equal(t, window.String(), events[1]["backoff_window"])
		assert.InDelta(t, 1, events[1]["attempt"], 0)
		assert.InDelta(t, 0, events[1]["retries"], 0)
	})
}
