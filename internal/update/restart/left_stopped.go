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
// couldn't start again because a container they need didn't run. It also
// remembers the running ones that Watchtower kept in place after Compose
// replaced a container they need.
//
// The record is necessary because Docker doesn't show whether a user or a failed
// update stopped a container. Docker also refers to a removed container by an ID
// or a name that no longer leads to its replacement. The zero value is ready for
// concurrent use. A nil record doesn't remember any container.
type LeftStopped struct {
	// containers maps the ID of each container to what a later session needs to
	// start or recreate it.
	containers map[container.ContainerID]leftContainer
	// mu guards containers.
	mu sync.Mutex
}

// leftContainer holds what the record keeps about one container.
type leftContainer struct {
	// started is the container's last start by the Docker daemon's clock, which
	// can differ from Watchtower's. A failed start doesn't change it, so another
	// time means that someone started the container since.
	started time.Time
	// bindings bind the container to the ones it needs.
	bindings container.StartBindings
	// running reports whether the session left the container running.
	running bool
}

// Record updates the record after a session's restart phase.
//
// It leaves out a container that runs again and one that can start on its own,
// because a change to another container wouldn't let that one run again. It keeps
// a running container that needs one that Compose replaced. Restore forgets that
// container after its replacement takes over.
//
// It inspects each stopped container that it keeps, also after ctx ends, for up
// to the stop timeout plus 30 seconds.
//
// Parameters:
//   - ctx: The session's context.
//   - client: Container client for the inspections.
//   - config: Update parameters holding the stop timeout.
//   - containers: The containers that went through the restart phase.
//   - applied: The containers that Compose replaced or started again.
//   - listed: The containers the session listed or found outside its listing,
//     such as a paused one.
func (l *LeftStopped) Record(
	ctx context.Context,
	client hooks.Client,
	config updateParams.Params,
	containers, applied, listed []*container.Container,
) {
	if l == nil {
		return
	}

	l.mu.Lock()
	defer l.mu.Unlock()

	if l.containers == nil {
		l.containers = make(map[container.ContainerID]leftContainer)
	}

	for _, c := range listed {
		if c.IsRunning() && slices.ContainsFunc(applied, c.NeedsRunning) {
			started, _ := c.StartedAt()
			l.containers[c.ID()] = leftContainer{started: started, bindings: c.StartBindings(), running: true}
		}
	}

	for _, c := range containers {
		if !c.IsLeftStopped() || !c.NeedsOthersRunning() {
			// The restart phase can fail before it stops a running container. A
			// later session then needs the bindings for another attempt.
			if !l.containers[c.ID()].running {
				delete(l.containers, c.ID())
			}

			continue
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
		l.containers[c.ID()] = leftContainer{started: started, bindings: c.StartBindings(), running: false}
	}
}

// Restore makes the replacements of the remembered containers join the
// containers they needed before. It marks the ones that an earlier session
// stopped as left stopped.
//
// It forgets a container that has started or stopped since or no longer exists.
// It doesn't mark a container that still has its temporary name.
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
//   - []*container.Container: The marked and the running containers that the
//     session didn't list, such as a paused one.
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

		left := l.containers[containerID]

		// Someone who started the container since also stopped it on purpose.
		started, _ := c.StartedAt()
		if c.IsRunning() != left.running || c.IsRestarting() || !started.Equal(left.started) {
			delete(l.containers, containerID)

			continue
		}

		// The replacement would take the temporary name and keep it, since
		// nothing renames it afterward.
		if _, temporary := c.NameBeforeReplacement(); temporary && !left.running {
			continue
		}

		c.SetStartBindings(left.bindings)
		c.SetLeftStopped(!left.running)

		if i < 0 {
			unlisted = append(unlisted, c)
		}
	}

	return unlisted, nil
}
