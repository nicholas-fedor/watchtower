package watch

import (
	"context"
	"errors"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"

	"github.com/nicholas-fedor/watchtower/internal/container"
)

// errStreamEnded is the error the fake client's streams end with.
var errStreamEnded = errors.New("stream ended")

// stream is one stream the fake client opened.
type stream struct {
	// changes carries the changes the test reports.
	changes chan container.Change
	// ended carries the error the test ends the stream with.
	ended chan error
}

// fakeClient opens a stream for each call and records when it was opened.
type fakeClient struct {
	// opened receives each stream as the watcher opens it.
	opened chan stream
	// mu guards openedAt.
	mu sync.Mutex
	// openedAt holds the time of each call.
	openedAt []time.Time
}

// WatchContainerChanges records the call and hands a new stream to the test.
func (f *fakeClient) WatchContainerChanges(ctx context.Context) (<-chan container.Change, <-chan error) {
	f.mu.Lock()
	f.openedAt = append(f.openedAt, time.Now())
	f.mu.Unlock()

	s := stream{changes: make(chan container.Change), ended: make(chan error, 1)}

	select {
	case f.opened <- s:
	case <-ctx.Done():
	}

	return s.changes, s.ended
}

// gaps returns the wait between each two consecutive calls.
func (f *fakeClient) gaps() []time.Duration {
	f.mu.Lock()
	defer f.mu.Unlock()

	gaps := make([]time.Duration, 0, len(f.openedAt))
	for i := 1; i < len(f.openedAt); i++ {
		gaps = append(gaps, f.openedAt[i].Sub(f.openedAt[i-1]))
	}

	return gaps
}

// recorder is a subscriber that records what the watcher tells it, in order.
type recorder struct {
	// mu guards calls.
	mu sync.Mutex
	// calls holds "resync" for each resync and the container ID for each
	// change, with "started " before the ID of a start.
	calls []string
}

// ContainerChanged records the change.
func (r *recorder) ContainerChanged(change container.Change) {
	r.mu.Lock()
	defer r.mu.Unlock()

	call := string(change.ID)
	if change.Started {
		call = "started " + call
	}

	r.calls = append(r.calls, call)
}

// Resync records the resync.
func (r *recorder) Resync() {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.calls = append(r.calls, "resync")
}

// recorded returns a copy of the calls so far.
func (r *recorder) recorded() []string {
	r.mu.Lock()
	defer r.mu.Unlock()

	return append([]string(nil), r.calls...)
}

// TestRun_tellsEverySubscriber verifies that each subscriber is told to resync
// when a stream opens and then about each change the stream reports, in
// order.
func TestRun_tellsEverySubscriber(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		client := &fakeClient{opened: make(chan stream)}
		first, second := &recorder{}, &recorder{}

		ctx, cancel := context.WithCancel(t.Context())
		go Run(new(zerolog.Nop()), ctx, client, first, second)

		s := <-client.opened
		s.changes <- container.Change{ID: "app", Started: true}

		s.changes <- container.Change{ID: "db", Started: false}

		synctest.Wait()
		cancel()

		s.ended <- context.Canceled

		synctest.Wait()

		want := []string{"resync", "started app", "db"}
		assert.Equal(t, want, first.recorded())
		assert.Equal(t, want, second.recorded())
	})
}

// TestRun_reopensEndedStream verifies that a stream that ends is opened again
// with a resync, after a wait that doubles from 1 second up to 1 minute while
// the streams keep ending at once.
func TestRun_reopensEndedStream(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		client := &fakeClient{opened: make(chan stream)}
		subscriber := &recorder{}

		ctx, cancel := context.WithCancel(t.Context())
		go Run(new(zerolog.Nop()), ctx, client, subscriber)

		for range 9 {
			s := <-client.opened
			s.ended <- errStreamEnded
		}

		// The client ends its stream when the context ends.
		last := <-client.opened

		cancel()

		last.ended <- context.Canceled

		synctest.Wait()

		assert.Equal(t, []time.Duration{
			time.Second,
			2 * time.Second,
			4 * time.Second,
			8 * time.Second,
			16 * time.Second,
			32 * time.Second,
			time.Minute,
			time.Minute,
			time.Minute,
		}, client.gaps())
		assert.Len(t, subscriber.recorded(), 10)
	})
}

// TestRun_waitStartsOverAfterWorkingStream verifies that the wait is 1 second
// again after a stream that lasted a minute, which counts as working.
func TestRun_waitStartsOverAfterWorkingStream(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		client := &fakeClient{opened: make(chan stream)}

		ctx, cancel := context.WithCancel(t.Context())
		go Run(new(zerolog.Nop()), ctx, client)

		// The wait reaches 4 seconds after two streams that end at once.
		for range 2 {
			s := <-client.opened
			s.ended <- errStreamEnded
		}

		s := <-client.opened

		time.Sleep(time.Minute)

		s.ended <- errStreamEnded

		// The client ends its stream when the context ends.
		last := <-client.opened

		cancel()

		last.ended <- context.Canceled

		synctest.Wait()

		assert.Equal(t, []time.Duration{
			time.Second,
			2 * time.Second,
			time.Minute + time.Second,
		}, client.gaps())
	})
}

// TestRun_stopsWithContext verifies that the watcher returns once its context
// ends, whether a stream is open or the watcher waits to open the next one.
func TestRun_stopsWithContext(t *testing.T) {
	t.Parallel()

	t.Run("while a stream is open", func(t *testing.T) {
		t.Parallel()

		synctest.Test(t, func(t *testing.T) {
			client := &fakeClient{opened: make(chan stream)}
			done := make(chan struct{})

			ctx, cancel := context.WithCancel(t.Context())

			go func() {
				defer close(done)

				Run(new(zerolog.Nop()), ctx, client)
			}()

			s := <-client.opened

			cancel()

			s.ended <- context.Canceled

			<-done
		})
	})

	t.Run("while waiting to open the next stream", func(t *testing.T) {
		t.Parallel()

		synctest.Test(t, func(t *testing.T) {
			client := &fakeClient{opened: make(chan stream)}
			done := make(chan struct{})

			ctx, cancel := context.WithCancel(t.Context())

			go func() {
				defer close(done)

				Run(new(zerolog.Nop()), ctx, client)
			}()

			s := <-client.opened
			s.ended <- errStreamEnded

			synctest.Wait()
			cancel()

			<-done
		})
	})
}
