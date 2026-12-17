package schedule

import (
	"context"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/cenkalti/backoff/v7"

	"github.com/nicholas-fedor/watchtower/internal/container"
)

// Client is what the start trigger needs from the Docker client.
type Client interface {
	// ListContainerIDs returns the ID of every container on the host, in
	// every state.
	ListContainerIDs(ctx context.Context) ([]container.ContainerID, error)
	// GetContainer returns a container by its ID.
	GetContainer(ctx context.Context, containerID container.ContainerID) (*container.Container, error)
}

// StartTrigger updates each monitored container when it first starts.
//
// It knows the containers that existed when it began to run and the ones an
// update session checked or created. Any other container that starts is new.
// The trigger runs one update session that checks only the new containers,
// under the update lock that every other update holds.
type StartTrigger struct {
	// client lists and inspects containers.
	client Client
	// wake tells Run to read the host's containers.
	wake chan struct{}
	// seen holds the containers that are not new:
	//   - those that existed when the trigger began to run
	//   - those an update session checked or created
	//   - those the trigger has handled
	seen map[container.ContainerID]struct{}
	// mu guards seen.
	mu sync.Mutex
}

// Waits of the trigger.
const (
	// startQuietPeriod is how long no further container may start before the
	// trigger acts, so containers started together share one update session.
	startQuietPeriod = 10 * time.Second
	// startMaxWait is the longest the trigger waits for the starts to stop.
	startMaxWait = time.Minute
	// minReadRetryDelay is the wait before the first retry of a failed read of
	// the host's containers.
	minReadRetryDelay = time.Second
	// readRetryBackoff multiplies the wait after each failed read.
	readRetryBackoff = 2
	// maxReadRetryDelay is the longest wait between retries.
	maxReadRetryDelay = time.Minute
)

// NewStartTrigger returns a trigger that updates the containers that start.
//
// The caller runs it with [StartTrigger.Run].
//
// Parameters:
//   - client: Docker client that lists and inspects containers.
//
// Returns:
//   - *StartTrigger: The trigger.
func NewStartTrigger(client Client) *StartTrigger {
	return &StartTrigger{
		client: client,
		wake:   make(chan struct{}, 1),
		seen:   make(map[container.ContainerID]struct{}),
		mu:     sync.Mutex{},
	}
}

// ContainerStarted notes that the daemon started a container.
//
// Parameters:
//   - containerID: ID of the container.
func (t *StartTrigger) ContainerStarted(containerID container.ContainerID) {
	t.mu.Lock()
	defer t.mu.Unlock()

	if _, seen := t.seen[containerID]; !seen {
		t.Resync()
	}
}

// Resync makes the trigger read the host's containers again, since some may
// have started unnoticed. It never blocks.
func (t *StartTrigger) Resync() {
	select {
	case t.wake <- struct{}{}:
	default:
	}
}

// ContainerHandled notes that an update session checked or created a
// container, so its start is no reason for another update.
//
// For a container the trigger did not know, the trigger then reads the host's
// containers again, which forgets the container that was replaced.
//
// Parameters:
//   - containerID: ID of the container.
func (t *StartTrigger) ContainerHandled(containerID container.ContainerID) {
	t.mu.Lock()
	defer t.mu.Unlock()

	if _, seen := t.seen[containerID]; seen {
		return
	}

	t.seen[containerID] = struct{}{}

	t.Resync()
}

// Run updates the containers that start, until ctx ends.
//
// The containers that exist when Run begins are not new, whenever they start.
// Containers started together share one update session, because the trigger
// acts once no further container has started for 10 seconds. It waits a minute
// at most. A failed read of the host's containers is tried again after a wait
// that starts at 1 second and doubles up to 1 minute.
//
// Parameters:
//   - ctx: Context that stops the trigger.
//   - deps: The scheduler's dependencies. Lock must be the lock every other
//     update holds.
func (t *StartTrigger) Run(ctx context.Context, deps ScheduleDeps) {
	retryDelay := backoff.NewExponentialBackOff()
	retryDelay.InitialInterval = minReadRetryDelay
	retryDelay.Multiplier = readRetryBackoff
	retryDelay.MaxInterval = maxReadRetryDelay
	// No jitter, since one trigger has no herd to spread out.
	retryDelay.RandomizationFactor = 0
	retryDelay.Reset()

	for !t.seeExisting(ctx, deps) {
		select {
		case <-time.After(retryDelay.NextBackOff()):
		case <-ctx.Done():
			return
		}
	}

	retryDelay.Reset()

	var retry <-chan time.Time

	for {
		select {
		case <-t.wake:
			if !t.settle(ctx) {
				return
			}
		case <-retry:
		case <-ctx.Done():
			return
		}

		retry = nil

		if t.updateStarted(ctx, deps) {
			retryDelay.Reset()
		} else {
			retry = time.After(retryDelay.NextBackOff())
		}
	}
}

// seeExisting marks every container on the host as seen.
//
// Parameters:
//   - ctx: Context of the read.
//   - deps: The scheduler's dependencies.
//
// Returns:
//   - bool: False when the containers could not be listed.
func (t *StartTrigger) seeExisting(ctx context.Context, deps ScheduleDeps) bool {
	ids, err := t.client.ListContainerIDs(ctx)
	if err != nil {
		deps.Logger.Debug().Err(err).Msg("Could not list the containers that exist before any starts")

		return false
	}

	t.mu.Lock()
	defer t.mu.Unlock()

	for _, containerID := range ids {
		t.seen[containerID] = struct{}{}
	}

	return true
}

// settle waits until the starts have stopped arriving.
//
// Parameters:
//   - ctx: Context that ends the wait.
//
// Returns:
//   - bool: False when ctx ended first.
func (t *StartTrigger) settle(ctx context.Context) bool {
	longest := time.After(startMaxWait)

	for {
		select {
		case <-t.wake:
		case <-time.After(startQuietPeriod):
			return true
		case <-longest:
			return true
		case <-ctx.Done():
			return false
		}
	}
}

// updateStarted runs one update session that checks the new containers,
// unless there are none.
//
// It waits for an update that holds the update lock. A container that update
// checked or created is not new, so it is left out once the lock is taken.
//
// Parameters:
//   - ctx: Context of the read and of the session.
//   - deps: The scheduler's dependencies.
//
// Returns:
//   - bool: False when the host's containers could not all be read, which
//     calls for another read.
func (t *StartTrigger) updateStarted(ctx context.Context, deps ScheduleDeps) bool {
	started, complete := t.newContainers(ctx, deps)
	if len(started) == 0 {
		return complete
	}

	err := deps.Lock.Lock(ctx)
	if err != nil {
		deps.Logger.Debug().Err(err).Msg("Update skipped: shutting down while waiting for the update lock")

		return complete
	}
	defer deps.Lock.Unlock()

	t.mu.Lock()

	started = slices.DeleteFunc(started, func(id container.ContainerID) bool {
		_, seen := t.seen[id]

		return seen
	})
	for _, id := range started {
		t.seen[id] = struct{}{}
	}

	t.mu.Unlock()

	if len(started) == 0 {
		return complete
	}

	deps.Logger.Debug().Int("containers", len(started)).Msg("Updating the containers that started")

	deps.update(ctx, false, func(c *container.Container) bool {
		return slices.Contains(started, c.ID())
	})

	return complete
}

// newContainers reads the host's containers and returns the new ones that the
// trigger updates.
//
// The trigger updates a new container that is running and monitored. It
// leaves out a Watchtower container and one whose label opts out. The trigger
// sees every new container that has started from then on. A created container
// counts as new until it starts, and one whose inspect failed counts as new
// at the next read.
//
// Parameters:
//   - ctx: Context of the read.
//   - deps: The scheduler's dependencies.
//
// Returns:
//   - []container.ContainerID: IDs of the containers to update. They join
//     the seen containers when the caller decides to update them.
//   - bool: False when the listing or an inspect failed.
func (t *StartTrigger) newContainers(ctx context.Context, deps ScheduleDeps) ([]container.ContainerID, bool) {
	log := deps.Logger

	// A session can replace a container while the listing is read, and the
	// listing may then lack the replacement. Only a container seen before the
	// listing is forgotten for being absent from it.
	t.mu.Lock()
	seenBefore := slices.Collect(maps.Keys(t.seen))
	t.mu.Unlock()

	ids, err := t.client.ListContainerIDs(ctx)
	if err != nil {
		log.Debug().Err(err).Msg("Could not list the containers to find the ones that started")

		return nil, false
	}

	filter := deps.filter()
	complete := true

	var started []container.ContainerID

	for _, containerID := range t.unseen(ids, seenBefore) {
		c, err := t.client.GetContainer(ctx, containerID)
		if err != nil {
			log.Debug().
				Err(err).
				Str("container_id", containerID.ShortID()).
				Msg("Could not inspect a started container")

			// The next read no longer lists a container that is gone.
			complete = false

			continue
		}

		switch {
		case c.IsCreated():
			// Its first start is still to come.
		case c.IsRunning() && !c.IsWatchtower() && c.AllowsUpdateOnStart() && (filter == nil || filter(c)):
			started = append(started, containerID)
		default:
			t.mu.Lock()
			t.seen[containerID] = struct{}{}
			t.mu.Unlock()
		}
	}

	return started, complete
}

// unseen returns the listed containers that are new and forgets the seen
// containers that are gone.
//
// Parameters:
//   - ids: ID of every container on the host.
//   - seenBefore: The containers that were seen before ids was read.
//
// Returns:
//   - []container.ContainerID: IDs of the new containers.
func (t *StartTrigger) unseen(ids, seenBefore []container.ContainerID) []container.ContainerID {
	t.mu.Lock()
	defer t.mu.Unlock()

	listed := make(map[container.ContainerID]struct{}, len(ids))
	for _, containerID := range ids {
		listed[containerID] = struct{}{}
	}

	for _, containerID := range seenBefore {
		if _, exists := listed[containerID]; !exists {
			delete(t.seen, containerID)
		}
	}

	return slices.DeleteFunc(slices.Clone(ids), func(containerID container.ContainerID) bool {
		_, seen := t.seen[containerID]

		return seen
	})
}
