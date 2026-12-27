package ratelimit

import (
	"context"
	"errors"
	"time"

	"github.com/rs/zerolog"
)

// DefaultBackoffWindow exposes the existing token-bucket budget to the registry flag.
const DefaultBackoffWindow = maxBucketRetryElapsed

const retryAfterBuffer = time.Millisecond

// NewWithBackoffWindow returns a limiter with an explicit retry window.
func NewWithBackoffWindow(window time.Duration) *Limiter {
	limiter := New()
	limiter.SetBackoffWindow(window)

	return limiter
}

// SetBackoffWindow configures the limiter at startup, before any requests.
// Zero skips token-bucket retries. Positive windows cap longer waits too.
func (l *Limiter) SetBackoffWindow(window time.Duration) {
	l.configured = true
	l.bucketRetryElapsed = window

	l.retryElapsed = maxRetryElapsed
	if window > 0 {
		l.retryElapsed = min(window, maxRetryElapsed)
	}
}

// BackoffConfigured reports whether the operator set the retry window.
func (l *Limiter) BackoffConfigured() bool {
	return l != nil && l.configured
}

// DoWithSlot applies the retry deadline while waiting for a pull slot.
// A pull that has started keeps its original context.
//
// Parameters:
//   - ctx: Context for the entire check.
//   - log: Logger for retry notices.
//   - host: Registry key for shared pacing.
//   - waitForSlot: Waits for a slot and returns a function to release it.
//   - operation: Pull to run while holding the slot.
//
// Returns:
//   - error: The last error, or nil after a successful pull.
func (l *Limiter) DoWithSlot(
	ctx context.Context,
	log *zerolog.Logger,
	host string,
	waitForSlot func(context.Context) (func(), error),
	operation func() error,
) error {
	_, err := l.doValue(ctx, log, host, waitForSlot, func() (struct{}, error) {
		return struct{}{}, operation()
	})

	return err
}

// retryWindow tracks one operation. Requests share host pacing but
// each request counts its attempts and elapsed time from its own first 429.
type retryWindow struct {
	first   time.Time
	lastErr error
	reason  string
	budget  time.Duration
	after   time.Duration
	delay   time.Duration
	retries int
}

// record keeps the full registry wait and buffer even when jitter adds zero.
func (w *retryWindow) record(first time.Time, budget, wait time.Duration, info *Error, err error) time.Duration {
	w.first = first
	w.lastErr = err
	w.budget = budget
	w.after = 0

	if info != nil {
		w.after = info.RetryAfter
	}

	w.delay = max(wait, w.after+retryAfterBuffer)

	return w.delay
}

// exhausted distinguishes a late 429 from a delay that would overrun the window.
func (w *retryWindow) exhausted(now time.Time) {
	w.reason = delayExceedsWindow
	if now.Sub(w.first) >= w.budget {
		w.reason = windowExpired
	}
}

// runAttempt releases the pull slot before logging or waiting for a retry.
func runAttempt[T any](operation func() (T, error), release func()) (T, error) {
	if release != nil {
		defer release()
	}

	return operation()
}

// waitForAttempt bounds the queue and cooldown before a retry. If the
// window closes in the queue, keep the last 429 for the container report.
func (l *Limiter) waitForAttempt(
	ctx context.Context,
	host string,
	window *retryWindow,
	waitForSlot func(context.Context) (func(), error),
) (func(), error) {
	waitCtx := ctx

	bounded := window.lastErr != nil
	if bounded {
		var cancel context.CancelFunc

		waitCtx, cancel = context.WithDeadline(ctx, window.first.Add(window.budget))
		defer cancel()
	}

	var release func()

	err := l.Wait(waitCtx, host)
	if err == nil && waitForSlot != nil {
		release, err = waitForSlot(waitCtx)
	}

	if bounded && ctx.Err() == nil && (errors.Is(err, context.DeadlineExceeded) || time.Since(window.first) > window.budget) {
		if release != nil {
			release()
		}

		window.reason = windowExpired

		return nil, window.lastErr
	}

	if bounded && err == nil {
		window.retries++
	}

	return release, err
}
