package schedule

import (
	"context"
	"errors"
	"fmt"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"

	"github.com/robfig/cron/v3"
	"github.com/rs/zerolog"

	"github.com/nicholas-fedor/watchtower/internal/container"
	"github.com/nicholas-fedor/watchtower/internal/container/filters"
	"github.com/nicholas-fedor/watchtower/internal/observability/logging"
	"github.com/nicholas-fedor/watchtower/internal/observability/metrics"
	scheduleConfig "github.com/nicholas-fedor/watchtower/internal/settings/config/schedule"
	updateParams "github.com/nicholas-fedor/watchtower/internal/update/params"
)

// updateWaitTimeout bounds how long shutdown waits for an in-flight update.
const updateWaitTimeout = 60 * time.Second

// waitForRunningUpdate waits for a running update to finish before shutdown
// and then keeps the update lock, so no further update starts during shutdown.
//
// The wait ends after updateWaitTimeout, or when ctx is done, whichever comes
// first. The running update then keeps the lock.
//
// Parameters:
//   - log: Process logger. Required and must be non-nil. A nil logger panics on the first log call.
//   - ctx: The context for cancellation, allowing early shutdown on context timeout.
//   - lock: The update lock shared by every caller that starts updates.
func waitForRunningUpdate(log *zerolog.Logger, ctx context.Context, lock *UpdateLock) {
	log.Debug().Msg("Checking lock status before shutdown.")

	if lock.TryLock() {
		log.Debug().Msg("No update running, lock available.")
	} else {
		waitCtx, cancel := context.WithTimeout(ctx, updateWaitTimeout)
		defer cancel()

		err := lock.Lock(waitCtx)

		switch {
		case err == nil:
			log.Debug().Msg("Lock acquired, update finished.")
		case errors.Is(err, context.DeadlineExceeded):
			log.Warn().Msg("Timeout waiting for running update to finish, proceeding with shutdown.")
		default:
			log.Warn().Msg("Context canceled while waiting for running update.")
		}
	}

	log.Debug().Msg("Lock check completed.")
}

// skipIfStillRunning returns a cron job wrapper that skips a scheduled run
// while the previous one is still running, including while it waits for an
// update started through the HTTP API.
//
// Each skip is logged at debug and counted as a skipped scan.
//
// Parameters:
//   - log: Scheduler logger.
//
// Returns:
//   - cron.JobWrapper: Wrapper for the scheduler's job chain.
func skipIfStillRunning(log *zerolog.Logger) cron.JobWrapper {
	return func(job cron.Job) cron.Job {
		running := make(chan struct{}, 1)

		return cron.FuncJob(func() {
			select {
			case running <- struct{}{}:
				defer func() { <-running }()

				job.Run()
			default:
				log.Debug().Msg("Update skipped: the previous scheduled update is still running")
				metrics.Default().RegisterSkippedScan()
			}
		})
	}
}

// recoverPanics returns a cron job wrapper that recovers a panic in a
// scheduled run, so later runs still start on schedule.
//
// The update session recovers and notifies its own panics. This wrapper covers
// the scheduler code around the session, so it logs the panic value and stack
// at error without notifying.
//
// Parameters:
//   - log: Scheduler logger.
//
// Returns:
//   - cron.JobWrapper: Wrapper for the scheduler's job chain.
func recoverPanics(log *zerolog.Logger) cron.JobWrapper {
	return func(job cron.Job) cron.Job {
		return cron.FuncJob(func() {
			defer func() {
				recovered := recover()
				if recovered == nil {
					return
				}

				log.Error().
					Str("notify", "no").
					Str("error", fmt.Sprint(recovered)).
					Str("stack", string(debug.Stack())).
					Msg("Scheduled run panicked")
			}()

			job.Run()
		})
	}
}

// writeStartupMessage writes the startup message while it holds the update
// lock.
//
// The HTTP API can start an update as soon as it serves, before this message.
// Because every update holds the lock, the message never opens its
// notification batch while an update's batch is open. It waits for an update
// that holds the lock and writes nothing when ctx is done first. The first
// scheduled run time is read once the lock is taken, after any such wait. The
// writer receives ctx and writes nothing for a process that is already
// stopping.
//
// Parameters:
//   - ctx: Context that ends the wait for the lock.
//   - lock: Update lock shared with every caller that starts updates.
//   - entries: The cron entries of the update schedules in use.
//   - deps: Schedule dependencies. Startup holds the message's fields.
//     WriteStartupMessage writes it.
//
// Returns:
//   - bool: True when another update held the lock and the message waited for
//     it.
func writeStartupMessage(ctx context.Context, lock *UpdateLock, entries *scheduleEntries, deps ScheduleDeps) bool {
	waited := !lock.TryLock()
	if waited && lock.Lock(ctx) != nil {
		return waited
	}
	defer lock.Unlock()

	nextRun := entries.next()

	// The update at startup is skipped after a wait, so the message does not
	// announce it.
	updateOnStart := deps.updatesOnStart() && !waited

	// Startup holds every other field of the message. Only the scheduler's
	// own values are set here.
	startup := deps.Startup
	startup.Sched = nextRun
	startup.UpdateOnStart = &updateOnStart
	startup.ContainerSchedules = deps.ContainerSchedules != nil
	deps.WriteStartupMessage(ctx, startup)

	return waited
}

// ScheduleDeps holds dependencies for scheduled update runs.
//
// BaseParams must be a complete [updateParams.Params] snapshot built from the
// process configuration.
// Each tick copies BaseParams and applies only per-run fields such as SkipSelfUpdate.
// A tick can disable self-updates, but never enables them when BaseParams disables them.
type ScheduleDeps struct {
	// Logger is the process logger for scheduled runs. Required and must be non-nil.
	Logger *zerolog.Logger
	// Filter determines which containers are updated.
	Filter filters.Filter
	// Lock ensures only one update runs at a time. Share it with every other
	// caller that starts updates, such as the HTTP API. Nil gives the scheduler
	// a lock of its own.
	Lock *UpdateLock
	// WriteStartupMessage writes the startup message with scheduling
	// information. It receives the scheduler's context and writes nothing once
	// that context is done.
	WriteStartupMessage func(context.Context, logging.StartupParams)
	// RunUpdate performs container updates and sends notifications.
	RunUpdate func(context.Context, filters.Filter, updateParams.Params) *metrics.Metric
	// ScheduleSpec is the cron-formatted schedule string for periodic updates.
	ScheduleSpec string
	// ContainerSchedules reads the schedule labels of the monitored
	// containers. A container with a valid label then follows it in place of
	// ScheduleSpec. Nil leaves the labels out.
	ContainerSchedules *ContainerSchedules
	// Startup holds resolved values for startup messaging (no flag reads).
	// Callers must set Filtering, Scope, Client, Notifier, and Version on Startup.
	// RunUpgradesOnSchedule applies the next run, the update at startup, and
	// the use of schedule labels at send time.
	Startup logging.StartupParams
	// BaseParams is the complete update policy snapshot for every scheduled tick.
	// Must include Cleanup, MonitorOnly, UseComposeDependsOn, ReviveStopped, and
	// all other process-wide [updateParams.Params] fields.
	BaseParams updateParams.Params
	// UpdateOnStart triggers an immediate update before the scheduler starts.
	UpdateOnStart bool
	// ReplacedOlderInstance reports that startup cleanup removed another
	// Watchtower instance in this process's scope. The scheduler then makes no
	// update at startup. Its first scheduled run that checks this process's
	// own container also skips self-updates.
	ReplacedOlderInstance bool
}

// scheduleEntries holds a cron entry for each update schedule in use and
// tracks the scheduled runs that an update has yet to cover.
//
// The schedule configuration option keeps its entry for as long as the
// scheduler runs. A schedule label that [ContainerSchedules] reads keeps one
// while a monitored container has that label. The entries share one update,
// which covers each schedule with a pending run. Schedules with a run at the
// same moment get one update session between them.
type scheduleEntries struct {
	// cron calls update at each run of an entry's schedule.
	cron *cron.Cron
	// update is the scheduled update, shared by the entries.
	update func()
	// labels reads the schedule labels of the monitored containers. With
	// nil, the containers all follow the schedule configuration option.
	labels *ContainerSchedules
	// filter selects the monitored containers.
	filter filters.Filter
	// log is the scheduler's logger.
	log *zerolog.Logger
	// entries holds the entry of each schedule in use, by expression.
	entries map[string]scheduleEntry
	// global is the expression of the schedule configuration option, or
	// empty when the option has no value.
	global string
	// reads counts the reads of the schedule labels.
	reads uint64
	// mu guards entries and reads.
	mu sync.Mutex
}

// scheduleEntry is the cron entry of one update schedule.
type scheduleEntry struct {
	// covered is the latest run of the schedule that an update covered.
	covered time.Time
	// found is the number of the latest read of the labels that found the
	// schedule in use.
	found uint64
	// id identifies the entry to the cron scheduler.
	id cron.EntryID
}

// add records the read of the labels that found a schedule in use and gives
// the schedule a cron entry if it has none.
//
// Parameters:
//   - spec: The schedule's cron expression.
//   - read: The number of that read. Zero for the schedule configuration
//     option.
//
// Returns:
//   - error: Non-nil if spec is not a valid cron expression.
func (e *scheduleEntries) add(spec string, read uint64) error {
	e.mu.Lock()
	defer e.mu.Unlock()

	if entry, exists := e.entries[spec]; exists {
		entry.found = max(entry.found, read)
		e.entries[spec] = entry

		return nil
	}

	schedule, err := scheduleConfig.Parse(spec)
	if err != nil {
		return err //nolint:wrapcheck // Parse names the schedule in its error.
	}

	e.entries[spec] = scheduleEntry{
		covered: time.Time{},
		found:   read,
		id:      e.cron.Schedule(schedule, cron.FuncJob(e.update)),
	}

	return nil
}

// followLabels reads the schedule labels of the monitored containers and
// then reads them again after each change to the daemon's containers, until
// ctx ends.
//
// It returns after the first read. It skips the reads without a reader of the
// labels and when ctx has already ended.
//
// Parameters:
//   - ctx: Context that ends the reads.
//   - following: Counts the goroutine of the later reads, for the caller to
//     wait for.
func (e *scheduleEntries) followLabels(ctx context.Context, following *sync.WaitGroup) {
	if e.labels == nil || ctx.Err() != nil {
		return
	}

	read := func(ctx context.Context) bool {
		_, ok := e.discover(ctx)

		return ok
	}

	// A failed first read repeats like a read after a change.
	if !read(ctx) {
		e.labels.changes.trigger()
	}

	following.Go(func() { e.labels.changes.run(ctx, read) })
}

// discover reads the schedule labels of the monitored containers and gives
// each new schedule its cron entry.
//
// It leaves existing entries in place, which makes it safe without the update
// lock. A container that an update is replacing can be missing from this read
// while its schedule is still in use.
//
// Parameters:
//   - ctx: Context of the read.
//
// Returns:
//   - uint64: The number of this read. The reads are numbered in the order
//     they begin.
//   - bool: False when the read of the containers failed.
func (e *scheduleEntries) discover(ctx context.Context) (uint64, bool) {
	e.mu.Lock()
	e.reads++
	read := e.reads
	e.mu.Unlock()

	inUse, err := e.labels.inUse(ctx, e.filter)
	if err != nil {
		e.log.Debug().Err(err).Msg("Could not read the schedule labels of the monitored containers")

		return read, false
	}

	for spec := range inUse {
		err = e.add(spec, read)
		if err != nil {
			e.log.Debug().Err(err).Msg("Could not add the schedule of a container")
		}
	}

	return read, true
}

// claim returns the schedules with a run that an update has yet to cover and
// records those runs as covered.
//
// Returns:
//   - map[string]struct{}: The cron expressions of those schedules.
func (e *scheduleEntries) claim() map[string]struct{} {
	e.mu.Lock()
	defer e.mu.Unlock()

	// Cron records the run of each schedule with a run at this moment before
	// it answers. The first update to ask then claims those runs together.
	latest := make(map[cron.EntryID]time.Time)
	for _, entry := range e.cron.Entries() {
		latest[entry.ID] = entry.Prev
	}

	pending := make(map[string]struct{})

	for spec, entry := range e.entries {
		if run := latest[entry.id]; run.After(entry.covered) {
			pending[spec] = struct{}{}
			entry.covered = run
			e.entries[spec] = entry
		}
	}

	return pending
}

// target returns the selector of the containers that follow the schedules
// with a pending run. The caller holds the update lock.
//
// With schedule labels in use, it first reads them again and removes the
// entry of a label's schedule once the monitored containers have dropped
// that label. This read alone removes entries, because the caller's update
// lock keeps any update from replacing a container during it. It keeps an
// entry that a read after its own found in use.
//
// Parameters:
//   - ctx: Context of the read.
//   - pending: The cron expressions of the schedules with a pending run.
//
// Returns:
//   - func(*container.Container) bool: The selector. Nil selects every
//     monitored container.
//   - bool: False when the monitored containers have dropped every pending
//     schedule, which makes the update pointless.
func (e *scheduleEntries) target(
	ctx context.Context,
	pending map[string]struct{},
) (func(*container.Container) bool, bool) {
	if e.labels == nil {
		return nil, true
	}

	// A failed read leaves the entries as they are. The update that follows
	// reports a daemon that does not answer.
	read, ok := e.discover(ctx)
	if ok && !e.prune(read, pending) {
		return nil, false
	}

	return func(c *container.Container) bool {
		spec := c.Schedule()
		if spec == "" {
			spec = e.global
		}

		_, follows := pending[spec]

		return follows
	}, true
}

// checks reports whether an update checks one container.
//
// Parameters:
//   - ctx: Context of the read.
//   - target: The update's selector. Nil selects every monitored container.
//   - containerID: The container's ID. Empty when it is unknown.
//
// Returns:
//   - bool: True when the selector selects the container. Also true when the
//     container is unknown.
//   - bool: False when the read of the container failed.
func (e *scheduleEntries) checks(
	ctx context.Context,
	target func(*container.Container) bool,
	containerID container.ContainerID,
) (bool, bool) {
	if target == nil || containerID == "" {
		return true, true
	}

	c, err := e.labels.client.GetContainer(ctx, containerID)
	if err != nil {
		e.log.Debug().Err(err).Msg("Could not read the schedule label of Watchtower's own container")

		return false, false
	}

	return target(c), true
}

// prune removes the entry of each label's schedule that a read of the labels
// did not find in use. The schedule configuration option keeps its entry, and
// so does a schedule that a later read found.
//
// Parameters:
//   - read: The number of the read.
//   - pending: The cron expressions of the schedules with a pending run.
//
// Returns:
//   - bool: True when a pending schedule still has its entry.
func (e *scheduleEntries) prune(read uint64, pending map[string]struct{}) bool {
	e.mu.Lock()
	defer e.mu.Unlock()

	for spec, entry := range e.entries {
		if entry.found >= read || spec == e.global {
			continue
		}

		e.cron.Remove(entry.id)
		delete(e.entries, spec)
	}

	for spec := range pending {
		if _, kept := e.entries[spec]; kept {
			return true
		}
	}

	return false
}

// next returns the time of the earliest coming scheduled run.
//
// Returns:
//   - time.Time: The time. Zero when the schedules in use have no coming
//     run.
func (e *scheduleEntries) next() time.Time {
	var earliest time.Time

	for _, entry := range e.cron.Entries() {
		// An entry has no next run until the cron scheduler starts.
		next := entry.Next
		if next.IsZero() {
			next = entry.Schedule.Next(time.Now())
		}

		// A schedule without a possible date, such as February 30, never runs.
		if next.IsZero() {
			continue
		}

		if earliest.IsZero() || next.Before(earliest) {
			earliest = next
		}
	}

	return earliest
}

// updatesOnStart reports whether the scheduler makes an update at startup.
//
// It does when update on start is set, unless the process replaced an older
// instance. That instance is usually the one whose self-update started this
// process, so an update has just run.
//
// Returns:
//   - bool: True when the scheduler updates at startup.
func (d ScheduleDeps) updatesOnStart() bool {
	return d.UpdateOnStart && !d.ReplacedOlderInstance
}

// filter returns the filter that selects the containers to update, which is
// the schedule's own filter when set and the one in BaseParams otherwise.
//
// Returns:
//   - filters.Filter: The filter of every update the scheduler starts.
func (d ScheduleDeps) filter() filters.Filter {
	if d.Filter != nil {
		return d.Filter
	}

	return d.BaseParams.Filter
}

// update runs one update session and registers its metric. The caller holds
// the update lock.
//
// It does nothing once ctx has ended, which covers a shutdown that begins just
// after the caller took the lock.
//
// Parameters:
//   - ctx: Context of the session.
//   - skipSelfUpdate: Whether this session leaves Watchtower's own container
//     alone even when BaseParams allows its update.
//   - target: Selects the monitored containers the session checks. Nil
//     checks them all.
func (d ScheduleDeps) update(ctx context.Context, skipSelfUpdate bool, target func(*container.Container) bool) {
	if ctx.Err() != nil {
		d.Logger.Debug().Err(ctx.Err()).Msg("Update skipped: shutting down")

		return
	}

	if d.RunUpdate == nil {
		d.Logger.Debug().Msg("Update skipped: RunUpdate hook is not configured")

		return
	}

	// The filter is the same in the parameters and in the positional
	// argument, so the session cannot prefer a different one.
	params := d.BaseParams
	params.RunOnce = false
	params.SkipSelfUpdate = skipSelfUpdate || d.BaseParams.SkipSelfUpdate
	params.Filter = d.filter()
	params.Target = target

	metrics.Default().RegisterScan(d.RunUpdate(ctx, params.Filter, params))

	d.Logger.Debug().Msg("Update operation completed")
}

// RunUpgradesOnSchedule schedules and executes periodic container updates according to the cron specification.
//
// It sets up a cron scheduler, runs updates at specified intervals, and shuts down gracefully when ctx is
// canceled, handling concurrency with an update lock. The caller cancels ctx on shutdown signals.
// If update-on-start is enabled, it triggers the first update immediately before starting the scheduler.
// [ScheduleDeps.ReplacedOlderInstance] describes how replacing an older
// instance changes startup and the first scheduled run.
//
// With [ScheduleDeps.ContainerSchedules] set, it also follows the schedule
// labels of the monitored containers. A scheduled update then checks the
// containers that follow the schedule it runs for and leaves the rest
// unchecked. Schedules with a run at the same moment share one update.
//
// Parameters:
//   - ctx: The context controlling the scheduler's lifecycle. Canceling it, for example on SIGINT or SIGTERM, shuts
//     the scheduler down.
//   - deps: Schedule dependencies including a complete BaseParams policy snapshot.
//     deps.Logger is required and must be non-nil (nil panics on first log call).
//
// Returns:
//   - error: An error if scheduling fails (e.g., invalid cron spec), nil on successful shutdown.
func RunUpgradesOnSchedule(ctx context.Context, deps ScheduleDeps) error {
	log := deps.Logger
	// Initialize lock if not provided, ensuring single-update concurrency.
	lock := deps.Lock
	if lock == nil {
		lock = NewUpdateLock()
	}

	// The cron scheduler skips a schedule's run while its previous one is
	// still going and recovers a run that panics.
	entries := &scheduleEntries{
		cron: cron.New(cron.WithChain(
			skipIfStillRunning(log),
			recoverPanics(log),
		)),
		update:  nil,
		labels:  deps.ContainerSchedules,
		filter:  deps.filter(),
		log:     log,
		entries: make(map[string]scheduleEntry),
		global:  scheduleConfig.Normalize(deps.ScheduleSpec),
		reads:   0,
		mu:      sync.Mutex{},
	}

	logNextRun := func() {
		// A scheduler that is shutting down has no next run to announce.
		if ctx.Err() != nil {
			return
		}

		if nextRun := entries.next(); !nextRun.IsZero() {
			log.Debug().Msg("Scheduled next run: " + nextRun.String())
		}
	}

	// A process that replaced an older instance does not update itself again
	// during its first scheduled run that checks its own container.
	var ranOnce atomic.Bool

	// The scheduled update waits for an update that holds the lock, until
	// shutdown.
	entries.update = func() {
		err := lock.Lock(ctx)
		if err != nil {
			log.Debug().Err(err).Msg("Update skipped: shutting down while waiting for the update lock")

			return
		}

		defer lock.Unlock()

		// An update for another schedule has already covered this run. That
		// happens when two schedules run at the same moment and when this
		// update waited for the lock.
		pending := entries.claim()
		if len(pending) == 0 {
			return
		}

		target, needed := entries.target(ctx, pending)
		if !needed {
			log.Debug().Msg("Update skipped: no monitored container follows the schedule any longer")

			return
		}

		skipWatchtowerSelfUpdate := false

		if deps.ReplacedOlderInstance && !ranOnce.Load() {
			// After a failed read, this update skips the self-update too
			// and leaves the one skip for a later run.
			checked, read := entries.checks(ctx, target, deps.BaseParams.CurrentContainerID)
			ranOnce.Store(checked && read)

			skipWatchtowerSelfUpdate = checked || !read
		}

		if skipWatchtowerSelfUpdate {
			log.Debug().Msg("Skipping Watchtower self-update on first scheduled run due to cleanup")
		}

		deps.update(ctx, skipWatchtowerSelfUpdate, target)
		logNextRun()
	}

	// The update at startup checks every container, whatever its schedule.
	startupUpdate := func() {
		if !lock.TryLock() {
			log.Debug().Msg("Update skipped: another update is currently running")
			metrics.Default().RegisterSkippedScan()

			return
		}

		defer lock.Unlock()

		deps.update(ctx, false, nil)
		logNextRun()
	}

	if entries.global != "" {
		err := entries.add(entries.global, 0)
		if err != nil {
			// The process ends on this error. An update that the HTTP API or
			// a container's start began finishes first, as at shutdown.
			waitForRunningUpdate(log, context.WithoutCancel(ctx), lock)

			return err
		}
	}

	// The scheduler reads the labels before the startup message, which
	// announces the next run.
	var following sync.WaitGroup

	entries.followLabels(ctx, &following)

	waitedForUpdate := false
	if deps.WriteStartupMessage != nil {
		waitedForUpdate = writeStartupMessage(ctx, lock, entries, deps)
	}

	if deps.UpdateOnStart && !deps.updatesOnStart() {
		log.Debug().Msg("Disabled update-on-start due to cleanup of old Watchtower containers")
	}

	// Check if update-on-start is enabled and trigger immediate update if so.
	// A process that is already stopping neither runs it nor counts it as a
	// skipped scan. The update at startup does not wait for another update.
	// When the startup message had to wait for one, the update at startup is
	// skipped as it is when it finds the lock taken.
	if deps.updatesOnStart() && ctx.Err() == nil {
		if waitedForUpdate {
			log.Debug().Msg("Update skipped: another update was running at startup")
			metrics.Default().RegisterSkippedScan()
		} else {
			startupUpdate()
		}
	}

	// Without a schedule and without labels that can add one, the scheduler
	// has no run to wait for.
	if entries.global != "" || entries.labels != nil {
		entries.cron.Start()
	}

	// Wait for cancellation. The caller's context carries shutdown signals.
	<-ctx.Done()
	log.Debug().Msg("Context canceled, stopping scheduler...")

	// Stop the scheduler and wait for any running update to complete.
	entries.cron.Stop()
	following.Wait()
	log.Debug().Msg("Waiting for running update to be finished...")

	// Original ctx is often already canceled at shutdown. Detach cancel and
	// apply a bound so an active RunUpdate can finish and send its notifications.
	waitCtx, waitCancel := context.WithTimeout(
		context.WithoutCancel(ctx),
		updateWaitTimeout,
	)
	defer waitCancel()

	waitForRunningUpdate(log, waitCtx, lock)

	log.Debug().Msg("Scheduler stopped and update completed.")

	return nil
}
