package restart

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"

	cerrdefs "github.com/containerd/errdefs"

	"github.com/nicholas-fedor/watchtower/internal/container"
	"github.com/nicholas-fedor/watchtower/internal/container/hooks"
	updateParams "github.com/nicholas-fedor/watchtower/internal/update/params"
)

// LeftStopped remembers the containers that update sessions stopped and
// couldn't start again because a container they need didn't run.
//
// The record is necessary because Docker doesn't show whether a user or a failed
// update stopped a container. Docker also refers to a removed container by an ID
// or a name that no longer leads to its replacement. The zero value is ready for
// concurrent use. A nil record doesn't remember any container.
type LeftStopped struct {
	// containers maps the ID of each container to what a later session needs to
	// start it.
	containers map[container.ContainerID]stoppedContainer
	// mu guards containers.
	mu sync.Mutex
}

// stoppedContainer holds what the record keeps about one container.
type stoppedContainer struct {
	// started is the container's last start by the Docker daemon's clock, which
	// can differ from Watchtower's. A failed start doesn't change it, so another
	// time means that someone started the container since.
	started time.Time
	// bindings bind the container to the ones it needs.
	bindings container.StartBindings
}

// Record updates the record after a session's restart phase.
//
// It leaves out a container that runs again and one that can start on its own,
// because a change to another container wouldn't let that one run again.
//
// It inspects each container that it keeps, also after ctx ends, for up to the
// stop timeout plus 30 seconds.
//
// Parameters:
//   - ctx: The session's context.
//   - client: Container client for the inspections.
//   - config: Update parameters holding the stop timeout.
//   - containers: The containers that went through the restart phase.
func (l *LeftStopped) Record(
	ctx context.Context,
	client hooks.Client,
	config updateParams.Params,
	containers []*container.Container,
) {
	if l == nil {
		return
	}

	l.mu.Lock()
	defer l.mu.Unlock()

	for _, c := range containers {
		if !c.IsLeftStopped() || !c.NeedsOthersRunning() {
			delete(l.containers, c.ID())

			continue
		}

		if l.containers == nil {
			l.containers = make(map[container.ContainerID]stoppedContainer)
		}

		// A Compose apply can start the container after the session listed it, so
		// the listed start time is a fallback for a failed inspection.
		latest := c

		current, err := inspectDetached(ctx, client, config, c.ID())
		if err == nil {
			if current.IsRunning() {
				delete(l.containers, c.ID())

				continue
			}

			latest = current
		}

		started, _ := latest.StartedAt()
		l.containers[c.ID()] = stoppedContainer{started: started, bindings: c.StartBindings()}
	}
}

// Restore marks the remembered containers in a new session as left stopped and
// makes their replacements join the containers they needed before.
//
// It forgets a container that has started again or no longer exists. It
// doesn't mark a container that still has its temporary name.
//
// Call Restore before building the session's dependency graph, because it
// changes which containers the listed ones depend on.
//
// Parameters:
//   - ctx: Context for the inspections.
//   - client: Container client that inspects the containers the session didn't
//     list.
//   - listed: The containers the session listed.
//
// Returns:
//   - []*container.Container: The marked containers that the session didn't
//     list.
//   - error: Non-nil when an inspection fails for a reason other than a missing
//     container.
func (l *LeftStopped) Restore(
	ctx context.Context,
	client hooks.Client,
	listed []*container.Container,
) ([]*container.Container, error) {
	if l == nil {
		return nil, nil
	}

	l.mu.Lock()
	defer l.mu.Unlock()

	var unlisted []*container.Container

	for _, containerID := range slices.Sorted(maps.Keys(l.containers)) {
		var c *container.Container

		i := slices.IndexFunc(listed, func(c *container.Container) bool { return c.ID() == containerID })
		if i >= 0 {
			c = listed[i]
		} else {
			var err error

			c, err = client.GetContainer(ctx, containerID)
			if cerrdefs.IsNotFound(err) || (err == nil && c.IsBeingRemoved()) {
				delete(l.containers, containerID)

				continue
			}

			if err != nil {
				return nil, fmt.Errorf("inspect container left stopped: %w", err)
			}
		}

		stopped := l.containers[containerID]

		// Someone who started the container since also stopped it on purpose.
		started, _ := c.StartedAt()
		if c.IsRunning() || c.IsRestarting() || !started.Equal(stopped.started) {
			delete(l.containers, containerID)

			continue
		}

		// The replacement would take the temporary name and keep it, since
		// nothing renames it afterward.
		if _, temporary := c.NameBeforeReplacement(); temporary {
			continue
		}

		c.SetStartBindings(stopped.bindings)
		c.SetLeftStopped(true)

		if i < 0 {
			unlisted = append(unlisted, c)
		}
	}

	return unlisted, nil
}
