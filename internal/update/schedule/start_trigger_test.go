package schedule

import (
	"context"
	"errors"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	dockerContainer "github.com/moby/moby/api/types/container"

	"github.com/nicholas-fedor/watchtower/internal/container"
	"github.com/nicholas-fedor/watchtower/internal/container/filters"
	"github.com/nicholas-fedor/watchtower/internal/container/labels"
	"github.com/nicholas-fedor/watchtower/internal/observability/metrics"
	"github.com/nicholas-fedor/watchtower/internal/testutil/containerfixture"
	"github.com/nicholas-fedor/watchtower/internal/testutil/modelfixture"
	updateParams "github.com/nicholas-fedor/watchtower/internal/update/params"
)

// errNoSuchContainer is the fake host's error for an unknown container ID.
var errNoSuchContainer = errors.New("no such container")

// fakeHost is a Docker host whose containers a test adds and removes.
type fakeHost struct {
	// listErr fails the listing while set.
	listErr error
	// inspectErr fails every inspect while set.
	inspectErr error
	// afterList runs once, when the next listing has read the containers and
	// before it returns.
	afterList func()
	// afterLabelList does the same for the next listing by label.
	afterLabelList func()
	// containers holds the host's containers.
	containers []*container.Container
	// mu guards every field.
	mu sync.Mutex
	// lists counts the listings.
	lists int
	// labelLists counts the listings by label.
	labelLists int
}

// ListContainerIDs returns the ID of each container, or the listing's error.
func (h *fakeHost) ListContainerIDs(context.Context) ([]container.ContainerID, error) {
	h.mu.Lock()

	h.lists++

	err := h.listErr
	afterList := h.afterList
	h.afterList = nil

	ids := make([]container.ContainerID, len(h.containers))
	for i, c := range h.containers {
		ids[i] = c.ID()
	}

	h.mu.Unlock()

	if err != nil {
		return nil, err
	}

	if afterList != nil {
		afterList()
	}

	return ids, nil
}

// ListContainersWithLabel returns the listing's error or the running
// containers that have the label and pass the filter.
func (h *fakeHost) ListContainersWithLabel(
	_ context.Context,
	label string,
	filter filters.Filter,
) ([]*container.Container, error) {
	h.mu.Lock()

	h.labelLists++

	err := h.listErr
	afterLabelList := h.afterLabelList
	h.afterLabelList = nil

	var listed []*container.Container

	for _, c := range h.containers {
		if _, labeled := c.GetLabel(label); labeled && c.IsRunning() && (filter == nil || filter(c)) {
			listed = append(listed, c)
		}
	}

	h.mu.Unlock()

	if err != nil {
		return nil, err
	}

	if afterLabelList != nil {
		afterLabelList()
	}

	return listed, nil
}

// GetContainer returns a container by its ID.
func (h *fakeHost) GetContainer(_ context.Context, id container.ContainerID) (*container.Container, error) {
	h.mu.Lock()
	defer h.mu.Unlock()

	if h.inspectErr != nil {
		return nil, h.inspectErr
	}

	for _, c := range h.containers {
		if c.ID() == id {
			return c, nil
		}
	}

	return nil, errNoSuchContainer
}

// set replaces the host's containers.
func (h *fakeHost) set(containers ...*container.Container) {
	h.mu.Lock()
	defer h.mu.Unlock()

	h.containers = containers
}

// failListing makes the listing fail with err, or work again when err is nil.
func (h *fakeHost) failListing(err error) {
	h.mu.Lock()
	defer h.mu.Unlock()

	h.listErr = err
}

// failInspects makes every inspect fail with err, or work again when err is
// nil.
func (h *fakeHost) failInspects(err error) {
	h.mu.Lock()
	defer h.mu.Unlock()

	h.inspectErr = err
}

// listings returns how often the containers were listed.
func (h *fakeHost) listings() int {
	h.mu.Lock()
	defer h.mu.Unlock()

	return h.lists
}

// labelListings returns the number of listings by label.
func (h *fakeHost) labelListings() int {
	h.mu.Lock()
	defer h.mu.Unlock()

	return h.labelLists
}

// checkedNames returns the names of the host's running containers that a
// session with params checks.
func (h *fakeHost) checkedNames(params updateParams.Params) []string {
	h.mu.Lock()
	defer h.mu.Unlock()

	names := []string{}

	for _, c := range h.containers {
		if c.IsRunning() && params.Targets(c) {
			names = append(names, c.Name())
		}
	}

	return names
}

// updates records the update sessions a trigger or a scheduler ran.
type updates struct {
	// mu guards targets.
	mu sync.Mutex
	// targets holds the names of each session's targets.
	targets [][]string
}

// run returns an update that records the containers of host it checks.
func (u *updates) run(host *fakeHost) func(context.Context, filters.Filter, updateParams.Params) *metrics.Metric {
	return func(_ context.Context, _ filters.Filter, params updateParams.Params) *metrics.Metric {
		checked := host.checkedNames(params)

		u.mu.Lock()
		defer u.mu.Unlock()

		u.targets = append(u.targets, checked)

		return nil
	}
}

// recorded returns the targets of each session so far.
func (u *updates) recorded() [][]string {
	u.mu.Lock()
	defer u.mu.Unlock()

	return append([][]string(nil), u.targets...)
}

// running returns a running container whose ID is its name.
func running(name string, updates ...containerfixture.Update) *container.Container {
	return modelfixture.Container(append([]containerfixture.Update{
		containerfixture.WithID(name),
		containerfixture.WithName("/" + name),
	}, updates...)...)
}

// created returns a container that has not started yet. Its ID is its name.
func created(name string) *container.Container {
	return running(name, containerfixture.WithContainerState(dockerContainer.State{Status: dockerContainer.StateCreated}))
}

// newTrigger runs a trigger on host until ctx or the test ends and returns it
// with the sessions it runs and its update lock. The trigger may not have read
// the host yet.
func newTrigger(
	t *testing.T,
	ctx context.Context,
	host *fakeHost,
	filter filters.Filter,
) (*StartTrigger, *updates, *UpdateLock) {
	t.Helper()

	ran := &updates{}

	deps := testDeps(t, ran.run(host), nil)
	deps.Filter = filter
	deps.Lock = NewUpdateLock()

	trigger := NewStartTrigger(host)

	ctx, cancel := context.WithCancel(ctx)

	t.Cleanup(func() {
		cancel()
		synctest.Wait()
	})

	go trigger.Run(ctx, deps)

	return trigger, ran, deps.Lock
}

// startTrigger returns a running trigger that has read the host once, which
// makes the host's containers count as existing before the trigger began to
// run.
func startTrigger(t *testing.T, host *fakeHost, filter filters.Filter) (*StartTrigger, *updates, *UpdateLock) {
	t.Helper()

	trigger, ran, lock := newTrigger(t, t.Context(), host, filter)

	synctest.Wait()

	return trigger, ran, lock
}

// TestStartTrigger_Run_updatesNewContainers verifies that containers that start
// after the first read get one update session that checks only them, while the
// containers that existed before stay out of it.
func TestStartTrigger_Run_updatesNewContainers(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		host := &fakeHost{}
		host.set(running("existing"))

		trigger, ran, _ := startTrigger(t, host, filters.NoFilter)
		require.Empty(t, ran.recorded())

		host.set(running("existing"), running("app"), running("db"))
		trigger.ContainerChanged(container.Change{ID: "app", Started: true})
		trigger.ContainerChanged(container.Change{ID: "db", Started: true})

		time.Sleep(debounceQuietPeriod)
		synctest.Wait()

		assert.Equal(t, [][]string{{"app", "db"}}, ran.recorded())
	})
}

// TestStartTrigger_Run_waitsForStartsToStop verifies that the trigger acts once no
// container has started for 10 seconds, and after a minute even when
// containers keep starting.
func TestStartTrigger_Run_waitsForStartsToStop(t *testing.T) {
	t.Parallel()

	t.Run("each start extends the wait", func(t *testing.T) {
		t.Parallel()

		synctest.Test(t, func(t *testing.T) {
			host := &fakeHost{}
			trigger, ran, _ := startTrigger(t, host, filters.NoFilter)

			host.set(running("app"), running("db"))
			trigger.ContainerChanged(container.Change{ID: "app", Started: true})

			time.Sleep(debounceQuietPeriod - time.Second)
			trigger.ContainerChanged(container.Change{ID: "db", Started: true})

			time.Sleep(debounceQuietPeriod - time.Second)
			synctest.Wait()
			require.Empty(t, ran.recorded())

			time.Sleep(time.Second)
			synctest.Wait()

			assert.Equal(t, [][]string{{"app", "db"}}, ran.recorded())
		})
	})

	t.Run("the wait ends after a minute", func(t *testing.T) {
		t.Parallel()

		synctest.Test(t, func(t *testing.T) {
			host := &fakeHost{}
			trigger, ran, _ := startTrigger(t, host, filters.NoFilter)

			host.set(running("app"))

			// A crashing container the host no longer lists keeps starting.
			for range 12 {
				trigger.ContainerChanged(container.Change{ID: "app", Started: true})
				trigger.ContainerChanged(container.Change{ID: "gone", Started: true})

				time.Sleep(debounceMaxWait / 12)
			}

			synctest.Wait()

			assert.Equal(t, [][]string{{"app"}}, ran.recorded())
		})
	})
}

// TestStartTrigger_Run_updatesOnlyTheFirstStart verifies that a container the
// trigger has seen triggers nothing when it starts again, and that the trigger
// does not even list the host's containers for it.
func TestStartTrigger_Run_updatesOnlyTheFirstStart(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		host := &fakeHost{}
		host.set(running("existing"))

		trigger, ran, _ := startTrigger(t, host, filters.NoFilter)

		host.set(running("existing"), running("app"))
		trigger.ContainerChanged(container.Change{ID: "app", Started: true})

		time.Sleep(debounceQuietPeriod)
		synctest.Wait()
		require.Len(t, ran.recorded(), 1)

		listings := host.listings()

		trigger.ContainerChanged(container.Change{ID: "existing", Started: true})
		trigger.ContainerChanged(container.Change{ID: "app", Started: true})

		time.Sleep(debounceMaxWait)
		synctest.Wait()

		assert.Len(t, ran.recorded(), 1)
		assert.Equal(t, listings, host.listings())
	})
}

// TestStartTrigger_Run_leavesOutContainersItDoesNotUpdate verifies that the
// trigger doesn't update these new containers:
//   - one the filter leaves out
//   - a Watchtower container
//   - one whose label opts it out
//   - one that stopped again
//   - one the host no longer has
//
// A container that was only created is updated once it starts.
func TestStartTrigger_Run_leavesOutContainersItDoesNotUpdate(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		host := &fakeHost{}
		trigger, ran, _ := startTrigger(t, host, func(c filters.FilterableContainer) bool {
			return c.Name() != "unmonitored"
		})

		host.set(
			running("unmonitored"),
			running("watchtower", containerfixture.WithLabels(map[string]string{labels.Watchtower: "true"})),
			running("opted-out", containerfixture.WithLabels(map[string]string{labels.UpdateOnContainerStart: "false"})),
			running("exited", containerfixture.WithContainerState(dockerContainer.State{Status: dockerContainer.StateExited})),
			created("later"),
		)

		for _, id := range []container.ContainerID{"unmonitored", "watchtower", "opted-out", "exited", "later", "gone"} {
			trigger.ContainerChanged(container.Change{ID: id, Started: true})
		}

		time.Sleep(debounceQuietPeriod)
		synctest.Wait()
		require.Empty(t, ran.recorded())

		host.set(running("later"))
		trigger.ContainerChanged(container.Change{ID: "later", Started: true})

		time.Sleep(debounceQuietPeriod)
		synctest.Wait()

		assert.Equal(t, [][]string{{"later"}}, ran.recorded())
	})
}

// TestStartTrigger_ContainerHandled verifies that the start of a
// container an update session checked or created triggers nothing, whether
// the session reports the container before or after the daemon reports its
// start.
func TestStartTrigger_ContainerHandled(t *testing.T) {
	t.Parallel()

	t.Run("reported before the start", func(t *testing.T) {
		t.Parallel()

		synctest.Test(t, func(t *testing.T) {
			host := &fakeHost{}
			host.set(running("app"))

			trigger, ran, _ := startTrigger(t, host, filters.NoFilter)

			host.set(running("app-new"))
			trigger.ContainerHandled("app-new")
			trigger.ContainerChanged(container.Change{ID: "app-new", Started: true})

			time.Sleep(debounceMaxWait)
			synctest.Wait()

			assert.Empty(t, ran.recorded())
		})
	})

	// The session holds the update lock until it has reported its
	// containers, and the trigger decides once it has the lock.
	t.Run("reported while the trigger waits for the session to end", func(t *testing.T) {
		t.Parallel()

		synctest.Test(t, func(t *testing.T) {
			host := &fakeHost{}
			host.set(running("app"))

			trigger, ran, lock := startTrigger(t, host, filters.NoFilter)

			require.True(t, lock.TryLock())

			host.set(running("app-new"), running("other"))
			trigger.ContainerChanged(container.Change{ID: "app-new", Started: true})
			trigger.ContainerChanged(container.Change{ID: "other", Started: true})

			time.Sleep(debounceQuietPeriod)
			synctest.Wait()
			require.Empty(t, ran.recorded())

			trigger.ContainerHandled("app-new")
			lock.Unlock()
			synctest.Wait()

			assert.Equal(t, [][]string{{"other"}}, ran.recorded())
		})
	})
}

// TestStartTrigger_Resync verifies that a resync
// updates a running container whose start the trigger was never told about.
func TestStartTrigger_Resync(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		host := &fakeHost{}
		host.set(running("existing"))

		trigger, ran, _ := startTrigger(t, host, filters.NoFilter)

		host.set(running("existing"), running("app"))
		trigger.Resync()

		time.Sleep(debounceQuietPeriod)
		synctest.Wait()

		assert.Equal(t, [][]string{{"app"}}, ran.recorded())
	})
}

// TestStartTrigger_Run_existingContainersAreNotNew verifies that a container that
// existed when the trigger began to run is never updated for starting. That
// holds when its start is reported at once, as after a host reboot, and when
// the trigger's first listing fails and has to be tried again.
func TestStartTrigger_Run_existingContainersAreNotNew(t *testing.T) {
	t.Parallel()

	stopped := func(name string) *container.Container {
		return running(name, containerfixture.WithContainerState(dockerContainer.State{Status: dockerContainer.StateExited}))
	}

	t.Run("started right after the trigger", func(t *testing.T) {
		t.Parallel()

		synctest.Test(t, func(t *testing.T) {
			host := &fakeHost{}
			host.set(stopped("existing"))

			trigger, ran, _ := newTrigger(t, t.Context(), host, filters.NoFilter)

			host.set(running("existing"))
			trigger.Resync()
			trigger.ContainerChanged(container.Change{ID: "existing", Started: true})

			time.Sleep(debounceMaxWait)
			synctest.Wait()

			assert.Empty(t, ran.recorded())
		})
	})

	t.Run("started while the first listing fails", func(t *testing.T) {
		t.Parallel()

		synctest.Test(t, func(t *testing.T) {
			host := &fakeHost{}
			host.set(stopped("existing"))
			host.failListing(assert.AnError)

			trigger, ran, _ := newTrigger(t, t.Context(), host, filters.NoFilter)

			host.set(running("existing"))
			trigger.ContainerChanged(container.Change{ID: "existing", Started: true})

			time.Sleep(debounceQuietPeriod)
			synctest.Wait()
			host.failListing(nil)

			time.Sleep(debounceMaxWait)
			synctest.Wait()

			assert.Empty(t, ran.recorded())

			// A container created after the first listing is new.
			host.set(running("existing"), running("app"))
			trigger.ContainerChanged(container.Change{ID: "app", Started: true})

			time.Sleep(debounceQuietPeriod)
			synctest.Wait()

			assert.Equal(t, [][]string{{"app"}}, ran.recorded())
		})
	})
}

// TestStartTrigger_Run_retriesFailedReads verifies that the trigger reads the
// host again by itself after a failed listing or a failed inspect, without
// another start, and then updates the container that started. The retries
// wait 1 second and then twice as long each time.
func TestStartTrigger_Run_retriesFailedReads(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		// fail makes the host's reads fail with err, or work again when err
		// is nil.
		fail func(host *fakeHost, err error)
	}{
		{name: "listing", fail: (*fakeHost).failListing},
		{name: "inspect", fail: (*fakeHost).failInspects},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				host := &fakeHost{}
				trigger, ran, _ := startTrigger(t, host, filters.NoFilter)

				host.set(running("app"))
				tt.fail(host, assert.AnError)
				trigger.ContainerChanged(container.Change{ID: "app", Started: true})

				// The read after the quiet period fails, and so do the
				// retries 1 and 2 seconds later.
				time.Sleep(debounceQuietPeriod + 3*time.Second)
				synctest.Wait()
				require.Empty(t, ran.recorded())
				assert.Equal(t, 4, host.listings(), "the first read, the failed read and two retries")

				tt.fail(host, nil)

				time.Sleep(4 * time.Second)
				synctest.Wait()

				assert.Equal(t, [][]string{{"app"}}, ran.recorded())
			})
		})
	}
}

// TestStartTrigger_Run_forgetsRemovedContainers verifies that the trigger forgets
// a container once the host no longer has it.
func TestStartTrigger_Run_forgetsRemovedContainers(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		host := &fakeHost{}
		host.set(running("first"), running("second"))

		trigger, _, _ := startTrigger(t, host, filters.NoFilter)

		host.set(running("second"))
		trigger.Resync()

		time.Sleep(debounceQuietPeriod)
		synctest.Wait()

		trigger.mu.Lock()
		defer trigger.mu.Unlock()

		assert.Equal(t, map[container.ContainerID]struct{}{"second": {}}, trigger.seen)
	})
}

// TestStartTrigger_ContainerHandled_duringListing verifies that the
// trigger still knows a replacement that a session reports while the trigger
// lists the host's containers, although that listing was read before the
// replacement existed.
func TestStartTrigger_ContainerHandled_duringListing(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		host := &fakeHost{}
		host.set(running("app"))

		trigger, ran, _ := startTrigger(t, host, filters.NoFilter)

		host.mu.Lock()
		host.afterList = func() {
			host.set(running("app-new"))
			trigger.ContainerHandled("app-new")
		}
		host.mu.Unlock()

		trigger.Resync()

		time.Sleep(debounceQuietPeriod)
		synctest.Wait()

		trigger.ContainerChanged(container.Change{ID: "app-new", Started: true})

		time.Sleep(debounceMaxWait)
		synctest.Wait()

		assert.Empty(t, ran.recorded())

		trigger.mu.Lock()
		defer trigger.mu.Unlock()

		assert.Equal(t, map[container.ContainerID]struct{}{"app-new": {}}, trigger.seen)
	})
}

// TestStartTrigger_Run_stopsWhileWaitingForTheLock verifies that a trigger whose
// context ends while another update holds the lock returns without an update.
// The test's bubble fails if the trigger is still blocked on the lock when the
// test ends.
func TestStartTrigger_Run_stopsWhileWaitingForTheLock(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		host := &fakeHost{}

		ctx, cancel := context.WithCancel(t.Context())
		trigger, ran, lock := newTrigger(t, ctx, host, filters.NoFilter)

		trigger.Resync()
		time.Sleep(debounceQuietPeriod)
		synctest.Wait()

		require.True(t, lock.TryLock())

		host.set(running("app"))
		trigger.ContainerChanged(container.Change{ID: "app", Started: true})

		time.Sleep(debounceQuietPeriod)
		synctest.Wait()
		cancel()
		synctest.Wait()

		assert.Empty(t, ran.recorded())
	})
}
