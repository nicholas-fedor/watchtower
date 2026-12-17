package watch

import (
	"context"
	"time"

	"github.com/cenkalti/backoff/v7"
	"github.com/rs/zerolog"

	"github.com/nicholas-fedor/watchtower/internal/container"
)

// Client is what the watcher needs from the Docker client.
type Client interface {
	// WatchContainerChanges opens a stream of the changes to the daemon's
	// containers. The first channel receives each change and the second the
	// error that ended the stream.
	WatchContainerChanges(ctx context.Context) (<-chan container.Change, <-chan error)
}

// Subscriber receives the changes to the daemon's containers.
//
// The watcher calls both methods from one goroutine and waits for each call,
// so neither may block.
type Subscriber interface {
	// ContainerChanged receives each change the daemon reports.
	ContainerChanged(change container.Change)
	// Resync is called each time the stream opens. The subscriber then reads
	// the daemon's state again, because containers may have changed while the
	// stream was closed.
	Resync()
}

// Waits before a stream that ended is opened again.
const (
	// minRetryDelay is the wait after the first stream that ended.
	minRetryDelay = time.Second
	// retryBackoff multiplies the wait after each stream that ended.
	retryBackoff = 2
	// maxRetryDelay is the longest wait. The wait starts over after a stream
	// that lasted this long, since that stream was working.
	maxRetryDelay = time.Minute
)

// Run tells the subscribers about each change to the daemon's containers,
// until ctx ends.
//
// A stream that ends is opened again after a wait, which starts at 1 second
// and doubles up to 1 minute while streams keep ending within a minute. A
// daemon that doesn't serve events then gives the subscribers a resync every
// minute.
//
// Parameters:
//   - log: Process logger.
//   - ctx: Context that stops the watcher.
//   - client: Docker client that opens the streams.
//   - subscribers: The subscribers to tell.
func Run(log *zerolog.Logger, ctx context.Context, client Client, subscribers ...Subscriber) {
	policy := backoff.NewExponentialBackOff()
	policy.InitialInterval = minRetryDelay
	policy.Multiplier = retryBackoff
	policy.MaxInterval = maxRetryDelay
	// No jitter, since one watcher has no herd to spread out.
	policy.RandomizationFactor = 0
	policy.Reset()

	for {
		opened := time.Now()
		err := follow(ctx, client, subscribers)

		if ctx.Err() != nil {
			return
		}

		if time.Since(opened) >= maxRetryDelay {
			policy.Reset()
		}

		delay := policy.NextBackOff()

		log.Debug().
			Err(err).
			Dur("retry_in", delay).
			Msg("Container event stream ended")

		select {
		case <-time.After(delay):
		case <-ctx.Done():
			return
		}
	}
}

// follow opens one stream and tells the subscribers about each change it
// reports, until the stream ends.
//
// Parameters:
//   - ctx: Context that ends the stream.
//   - client: Docker client that opens the stream.
//   - subscribers: The subscribers to tell.
//
// Returns:
//   - error: The error that ended the stream.
func follow(ctx context.Context, client Client, subscribers []Subscriber) error {
	changes, ended := client.WatchContainerChanges(ctx)

	// The stream is open before the subscribers read the daemon's state, so no
	// change falls between that read and the stream.
	for _, subscriber := range subscribers {
		subscriber.Resync()
	}

	for {
		select {
		case change := <-changes:
			for _, subscriber := range subscribers {
				subscriber.ContainerChanged(change)
			}
		case err := <-ended:
			return err
		}
	}
}
