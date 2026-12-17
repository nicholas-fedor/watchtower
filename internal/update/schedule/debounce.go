package schedule

import (
	"context"
	"time"

	"github.com/cenkalti/backoff/v7"
)

// debouncer makes one read of the host's containers follow a burst of changes
// to them.
//
// The watcher reports changes in bursts, such as the starts of a Compose
// project. Each change triggers the debouncer, which waits for the burst to
// end and then reads once.
type debouncer chan struct{}

// Waits of a debouncer.
const (
	// debounceQuietPeriod is how long no further change may arrive before the
	// read, so changes made together share one read.
	debounceQuietPeriod = 10 * time.Second
	// debounceMaxWait is the longest wait for the changes to stop.
	debounceMaxWait = time.Minute
	// minReadRetryDelay is the wait before the first retry of a failed read.
	minReadRetryDelay = time.Second
	// readRetryBackoff multiplies the wait after each failed read.
	readRetryBackoff = 2
	// maxReadRetryDelay is the longest wait between retries.
	maxReadRetryDelay = time.Minute
)

// newDebouncer returns a debouncer that waits for its first change.
//
// Returns:
//   - debouncer: The debouncer.
func newDebouncer() debouncer {
	return make(debouncer, 1)
}

// untilRead calls read until it succeeds or ctx ends.
//
// It repeats a failed read after a wait that starts at 1 second and doubles
// up to 1 minute.
//
// Parameters:
//   - ctx: Context that ends the retries.
//   - read: Reads the host's containers and returns false when it failed.
//
// Returns:
//   - bool: False when ctx ended before a read succeeded.
func untilRead(ctx context.Context, read func(context.Context) bool) bool {
	retryDelay := backoff.NewExponentialBackOff()
	retryDelay.InitialInterval = minReadRetryDelay
	retryDelay.Multiplier = readRetryBackoff
	retryDelay.MaxInterval = maxReadRetryDelay
	// No jitter, since one reader has no herd to spread out.
	retryDelay.RandomizationFactor = 0
	retryDelay.Reset()

	for !read(ctx) {
		select {
		case <-time.After(retryDelay.NextBackOff()):
		case <-ctx.Done():
			return false
		}
	}

	return ctx.Err() == nil
}

// trigger notes that the host's containers may have changed. It never blocks.
func (d debouncer) trigger() {
	select {
	case d <- struct{}{}:
	default:
	}
}

// run calls read each time the changes have stopped arriving, until ctx ends.
//
// The changes have stopped once none has arrived for 10 seconds. The wait for
// that is a minute at most. It repeats a failed read after a wait that starts
// at 1 second and doubles up to 1 minute.
//
// Parameters:
//   - ctx: Context that ends the reads.
//   - read: Reads the host's containers and returns false when it failed.
func (d debouncer) run(ctx context.Context, read func(context.Context) bool) {
	for {
		select {
		case <-d:
		case <-ctx.Done():
			return
		}

		if !d.wait(ctx) || !untilRead(ctx, read) {
			return
		}
	}
}

// wait waits until the changes have stopped arriving.
//
// Parameters:
//   - ctx: Context that ends the wait.
//
// Returns:
//   - bool: False when ctx ended first.
func (d debouncer) wait(ctx context.Context) bool {
	longest := time.After(debounceMaxWait)

	for {
		select {
		case <-d:
		case <-time.After(debounceQuietPeriod):
			return true
		case <-longest:
			return true
		case <-ctx.Done():
			return false
		}
	}
}
