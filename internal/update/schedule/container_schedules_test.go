package schedule

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nicholas-fedor/watchtower/internal/container"
	"github.com/nicholas-fedor/watchtower/internal/container/filters"
	"github.com/nicholas-fedor/watchtower/internal/container/labels"
	"github.com/nicholas-fedor/watchtower/internal/observability/logging"
	"github.com/nicholas-fedor/watchtower/internal/observability/metrics"
	"github.com/nicholas-fedor/watchtower/internal/testutil/containerfixture"
	updateParams "github.com/nicholas-fedor/watchtower/internal/update/params"
)

// scheduled returns a running container with a schedule label. Its ID is its
// name.
func scheduled(name, schedule string) *container.Container {
	return running(name, containerfixture.WithLabels(map[string]string{labels.Schedule: schedule}))
}

// scheduler is a scheduler that runs on a fake host with container schedules.
type scheduler struct {
	// labels is the reader of the schedule labels.
	labels *ContainerSchedules
	// ran holds the containers each of the scheduler's sessions checked.
	ran *updates
	// lock is the scheduler's update lock.
	lock *UpdateLock
}

// runScheduler runs the scheduler on host with container schedules until the
// test ends. It returns once the scheduler has started.
//
// Parameters:
//   - t: Test that runs the scheduler.
//   - host: Docker host whose containers the scheduler reads.
//   - spec: Value of the schedule configuration option.
//   - configure: Changes to the scheduler's dependencies before it starts.
//
// Returns:
//   - scheduler: The running scheduler.
func runScheduler(t *testing.T, host *fakeHost, spec string, configure ...func(*ScheduleDeps)) scheduler {
	t.Helper()

	ran := &updates{}

	deps := testDeps(t, ran.run(host), nil)
	deps.ScheduleSpec = spec
	deps.Lock = NewUpdateLock()
	deps.ContainerSchedules = NewContainerSchedules(host)

	for _, change := range configure {
		change(&deps)
	}

	ctx, cancel := context.WithCancel(t.Context())
	stopped := make(chan error, 1)

	go func() {
		stopped <- RunUpgradesOnSchedule(ctx, deps)
	}()

	t.Cleanup(func() {
		cancel()
		require.NoError(t, <-stopped)
	})

	synctest.Wait()

	return scheduler{labels: deps.ContainerSchedules, ran: ran, lock: deps.Lock}
}

// TestRunUpgradesOnSchedule_containerFollowsItsSchedule verifies that a
// scheduled update checks the containers that follow the schedule it runs
// for. A container with a schedule label follows the label, while the others
// follow the schedule configuration option. Schedules with a run at the same
// moment share one update.
func TestRunUpgradesOnSchedule_containerFollowsItsSchedule(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		host := &fakeHost{}
		host.set(scheduled("app", "@every 1h"), running("db"))

		ran := runScheduler(t, host, "@every 3h").ran

		time.Sleep(2 * time.Hour)
		synctest.Wait()
		require.Equal(t, [][]string{{"app"}, {"app"}}, ran.recorded())

		// The third run of the label's schedule falls on the first run of
		// the option's schedule.
		time.Sleep(time.Hour)
		synctest.Wait()
		assert.Equal(t, [][]string{{"app"}, {"app"}, {"app", "db"}}, ran.recorded())
	})
}

// TestRunUpgradesOnSchedule_coversRunsMissedDuringUpdate verifies that
// scheduled runs that come while another update is running wait for it and
// then share one update. The scheduler doesn't start a second update for a
// schedule the first one covered.
func TestRunUpgradesOnSchedule_coversRunsMissedDuringUpdate(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		host := &fakeHost{}
		host.set(scheduled("app", "@every 1h"), scheduled("db", "@every 90m"), scheduled("cache", "@every 5h"))

		running := runScheduler(t, host, "")
		ran, lock := running.ran, running.lock

		// Another update, such as one the HTTP API started, runs through the
		// first run of two schedules.
		require.True(t, lock.TryLock())
		time.Sleep(100 * time.Minute)
		synctest.Wait()
		require.Empty(t, ran.recorded())

		lock.Unlock()
		synctest.Wait()

		assert.Equal(t, [][]string{{"app", "db"}}, ran.recorded())
	})
}

// TestRunUpgradesOnSchedule_invalidLabelFollowsOption verifies that a
// container whose schedule label isn't a cron expression follows the schedule
// configuration option, as a container without the label does.
func TestRunUpgradesOnSchedule_invalidLabelFollowsOption(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		host := &fakeHost{}
		host.set(scheduled("app", "every day"), scheduled("db", " "))

		ran := runScheduler(t, host, "@every 1h").ran

		time.Sleep(time.Hour)
		synctest.Wait()

		assert.Equal(t, [][]string{{"app", "db"}}, ran.recorded())
	})
}

// TestRunUpgradesOnSchedule_followsNewLabelAfterChange verifies that the
// scheduler reads the labels again once the daemon's containers have stopped
// changing for 10 seconds and then follows a schedule it had not seen. The
// schedule configuration option is empty here, which leaves that read as the
// scheduler's one way to find the label.
func TestRunUpgradesOnSchedule_followsNewLabelAfterChange(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		host := &fakeHost{}

		running := runScheduler(t, host, "")
		schedules, ran := running.labels, running.ran

		host.set(scheduled("app", "@every 1h"))
		schedules.ContainerChanged(container.Change{ID: "app", Started: true})

		// The schedule counts from the read that found it.
		time.Sleep(debounceQuietPeriod + time.Hour - time.Second)
		synctest.Wait()
		require.Empty(t, ran.recorded())

		time.Sleep(time.Second)
		synctest.Wait()

		assert.Equal(t, [][]string{{"app"}}, ran.recorded())
	})
}

// TestRunUpgradesOnSchedule_retriesFailedStartupRead verifies that a
// scheduler that cannot read the labels at startup reads them again by
// itself, without a change to the daemon's containers.
func TestRunUpgradesOnSchedule_retriesFailedStartupRead(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		host := &fakeHost{}
		host.set(scheduled("app", "@every 1h"))
		host.failListing(assert.AnError)

		ran := runScheduler(t, host, "").ran

		// The read after the quiet period fails too, while the retry 1 second
		// later succeeds.
		time.Sleep(debounceQuietPeriod)
		synctest.Wait()
		host.failListing(nil)

		time.Sleep(time.Second + time.Hour)
		synctest.Wait()

		assert.Equal(t, [][]string{{"app"}}, ran.recorded())
	})
}

// TestRunUpgradesOnSchedule_dropsUnfollowedSchedule verifies that the
// scheduler doesn't run an update for a schedule whose last container no
// longer runs or exists and that it then stops reading the host for that
// schedule.
func TestRunUpgradesOnSchedule_dropsUnfollowedSchedule(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		// left holds the host's containers once the schedule's container is
		// no longer monitored.
		left []*container.Container
	}{
		{name: "container removed", left: nil},
		{name: "container not running", left: []*container.Container{created("app")}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				host := &fakeHost{}
				host.set(scheduled("app", "@every 1h"))

				ran := runScheduler(t, host, "").ran

				time.Sleep(time.Hour)
				synctest.Wait()
				require.Equal(t, [][]string{{"app"}}, ran.recorded())

				host.set(tt.left...)

				time.Sleep(time.Hour)
				synctest.Wait()

				read := host.labelListings()

				time.Sleep(3 * time.Hour)
				synctest.Wait()

				assert.Equal(t, [][]string{{"app"}}, ran.recorded())
				assert.Equal(t, read, host.labelListings(), "the schedule still has runs")
			})
		})
	}
}

// TestRunUpgradesOnSchedule_keepsScheduleFoundDuringRun verifies that a
// scheduled run doesn't drop a schedule that a later read of the labels found.
// The run reads the labels before a container with a new schedule exists, and
// the read after that container's start finds it while the run still works
// with its own older read.
func TestRunUpgradesOnSchedule_keepsScheduleFoundDuringRun(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		host := &fakeHost{}
		host.set(scheduled("app", "@every 1h"))

		running := runScheduler(t, host, "")

		// The first run's read of the labels misses the new container. It
		// returns only after the read for that container's start has ended.
		host.mu.Lock()
		host.afterLabelList = func() {
			host.set(scheduled("app", "@every 1h"), scheduled("db", "@every 2h"))
			running.labels.ContainerChanged(container.Change{ID: "db", Started: true})
			time.Sleep(debounceQuietPeriod + time.Second)
		}
		host.mu.Unlock()

		// The new schedule counts from the read that found it, 10 seconds
		// after the first run began.
		time.Sleep(3*time.Hour + debounceQuietPeriod)
		synctest.Wait()

		assert.Contains(t, running.ran.recorded(), []string{"db"})
	})
}

// TestRunUpgradesOnSchedule_keepsOptionScheduleWithoutFollowers verifies that
// the schedule configuration option keeps its runs when every monitored
// container follows a label. Such a run doesn't check any container.
func TestRunUpgradesOnSchedule_keepsOptionScheduleWithoutFollowers(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		host := &fakeHost{}
		host.set(scheduled("app", "@every 5h"))

		ran := runScheduler(t, host, "@every 1h").ran

		time.Sleep(2 * time.Hour)
		synctest.Wait()

		assert.Equal(t, [][]string{{}, {}}, ran.recorded())
	})
}

// TestRunUpgradesOnSchedule_updateOnStartChecksEveryContainer verifies that
// the update at startup checks every monitored container, whatever its
// schedule.
func TestRunUpgradesOnSchedule_updateOnStartChecksEveryContainer(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		host := &fakeHost{}
		host.set(scheduled("app", "@every 5h"), running("db"))

		ran := runScheduler(t, host, "@every 3h", func(deps *ScheduleDeps) {
			deps.UpdateOnStart = true
		}).ran

		assert.Equal(t, [][]string{{"app", "db"}}, ran.recorded())
	})
}

// TestRunUpgradesOnSchedule_startupMessageAnnouncesEarliestRun verifies that
// the startup message announces the earliest first run among the schedules in
// use, including a label's.
func TestRunUpgradesOnSchedule_startupMessageAnnouncesEarliestRun(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		host := &fakeHost{}
		host.set(scheduled("app", "@every 1h"))

		started := time.Now()

		var announced time.Time

		runScheduler(t, host, "@every 3h", func(deps *ScheduleDeps) {
			deps.WriteStartupMessage = func(_ context.Context, startup logging.StartupParams) {
				announced = startup.Sched
			}
		})

		assert.Equal(t, started.Add(time.Hour), announced)
	})
}

// TestRunUpgradesOnSchedule_firstSharedRunSkipsSelfUpdate verifies that the
// shared update of two schedules with a run at the same moment counts as the
// first scheduled run. That run leaves Watchtower's own container alone after
// the process replaced an older instance, while the next run updates it
// again.
func TestRunUpgradesOnSchedule_firstSharedRunSkipsSelfUpdate(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		host := &fakeHost{}
		host.set(scheduled("app", "@every 1h"))

		var skipped []bool

		// The option's expression differs from the label's, which gives the
		// two schedules an entry each with the same runs.
		runScheduler(t, host, "@every 60m", func(deps *ScheduleDeps) {
			deps.ReplacedOlderInstance = true
			deps.RunUpdate = func(_ context.Context, _ filters.Filter, params updateParams.Params) *metrics.Metric {
				skipped = append(skipped, params.SkipSelfUpdate)

				return nil
			}
		})

		time.Sleep(2 * time.Hour)
		synctest.Wait()

		assert.Equal(t, []bool{true, false}, skipped)
	})
}

// TestRunUpgradesOnSchedule_selfUpdateSkipWaitsForOwnContainer verifies that
// a process that replaced an older instance keeps its one skipped self-update
// for the first scheduled run that checks its own container. Earlier runs for
// the schedule of another container leave the skip unused.
func TestRunUpgradesOnSchedule_selfUpdateSkipWaitsForOwnContainer(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		host := &fakeHost{}
		host.set(scheduled("app", "@every 1h"), running("watchtower"))

		var skipped []bool

		runScheduler(t, host, "@every 3h", func(deps *ScheduleDeps) {
			deps.ReplacedOlderInstance = true
			deps.BaseParams.CurrentContainerID = "watchtower"
			deps.RunUpdate = func(_ context.Context, _ filters.Filter, params updateParams.Params) *metrics.Metric {
				skipped = append(skipped, params.SkipSelfUpdate)

				return nil
			}
		})

		// The third run is the first one for the schedule configuration
		// option, which the process's own container follows.
		time.Sleep(4 * time.Hour)
		synctest.Wait()

		assert.Equal(t, []bool{false, false, true, false}, skipped)
	})
}

// TestRunUpgradesOnSchedule_selfUpdateSkipOutlastsFailedRead verifies that a
// run that cannot read the process's own container skips the self-update
// without using up the one skip. The first later run that checks that
// container still skips it.
func TestRunUpgradesOnSchedule_selfUpdateSkipOutlastsFailedRead(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		host := &fakeHost{}
		host.set(scheduled("app", "@every 1h"), running("watchtower"))
		host.failInspects(assert.AnError)

		var skipped []bool

		runScheduler(t, host, "@every 3h", func(deps *ScheduleDeps) {
			deps.ReplacedOlderInstance = true
			deps.BaseParams.CurrentContainerID = "watchtower"
			deps.RunUpdate = func(_ context.Context, _ filters.Filter, params updateParams.Params) *metrics.Metric {
				skipped = append(skipped, params.SkipSelfUpdate)

				return nil
			}
		})

		// The read fails during the first run alone.
		time.Sleep(time.Hour)
		synctest.Wait()
		host.failInspects(nil)

		// The third run is the first one for the schedule configuration
		// option, which the process's own container follows.
		time.Sleep(3 * time.Hour)
		synctest.Wait()

		assert.Equal(t, []bool{true, false, true, false}, skipped)
	})
}

// TestRunUpgradesOnSchedule_readsNoLabelsAtShutdown verifies that a scheduler
// that starts during shutdown doesn't read the host. Beside a blocking HTTP
// API the scheduler starts then, to wait for a running update.
func TestRunUpgradesOnSchedule_readsNoLabelsAtShutdown(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		host := &fakeHost{}
		host.set(scheduled("app", "@every 1h"))

		deps := testDeps(t, nil, nil)
		deps.ContainerSchedules = NewContainerSchedules(host)

		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		require.NoError(t, RunUpgradesOnSchedule(ctx, deps))
		assert.Zero(t, host.labelListings())
	})
}

// TestRunUpgradesOnSchedule_withoutContainerSchedules verifies that a
// scheduler without a reader of the labels checks every container on the
// schedule configuration option, including one with a schedule label.
func TestRunUpgradesOnSchedule_withoutContainerSchedules(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		host := &fakeHost{}
		host.set(scheduled("app", "@every 5h"), running("db"))

		var targets []bool

		runScheduler(t, host, "@every 1h", func(deps *ScheduleDeps) {
			deps.ContainerSchedules = nil
			deps.RunUpdate = func(_ context.Context, _ filters.Filter, params updateParams.Params) *metrics.Metric {
				targets = append(targets, params.Target != nil)

				return nil
			}
		})

		time.Sleep(time.Hour)
		synctest.Wait()

		assert.Equal(t, []bool{false}, targets)
		assert.Zero(t, host.labelListings())
	})
}
