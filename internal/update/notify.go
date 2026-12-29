package update

import (
	"context"
	"errors"
	"fmt"
	"runtime/debug"
	"slices"
	"strings"
	"time"

	"github.com/rs/zerolog"

	"github.com/nicholas-fedor/watchtower/internal/container"
	"github.com/nicholas-fedor/watchtower/internal/git"
	"github.com/nicholas-fedor/watchtower/internal/observability/events"
	"github.com/nicholas-fedor/watchtower/internal/observability/logging"
	"github.com/nicholas-fedor/watchtower/internal/observability/metrics"
	"github.com/nicholas-fedor/watchtower/internal/registry/ratelimit"
	"github.com/nicholas-fedor/watchtower/internal/update/cleanup"
	updateParams "github.com/nicholas-fedor/watchtower/internal/update/params"
	"github.com/nicholas-fedor/watchtower/internal/update/restart"
	"github.com/nicholas-fedor/watchtower/internal/update/state"
)

// Notifier sends the notifications of an update session.
type Notifier interface {
	// StartSessionNotification starts collecting log entries for the session's
	// notifications. Entries an earlier owner left collected, such as a check
	// request's, are sent first. The returned send sends a report with the
	// session's collected entries. A split report's notification carries only
	// its container's entries. Any other report ends the session's batch. Send
	// does nothing once the batch has ended. Unless the batch has already
	// ended, the returned end sends the entries no notification took, without a
	// report.
	StartSessionNotification() (send func(*state.Report), end func())
	// Notifies reports whether Watchtower notifies at a level about the
	// container with a name. For an empty name, the notifications-level
	// configuration option decides.
	Notifies(containerName string, level zerolog.Level) bool
}

// RunUpdatesWithNotificationsParams holds runtime dependencies and update policy.
//
// Update carries a complete [updateParams.Params] snapshot built from the
// process configuration.
type RunUpdatesWithNotificationsParams struct {
	// Client is the Docker client for container operations.
	Client Client
	// Notifier sends update status messages to configured channels.
	Notifier Notifier
	// Logger is the process logger for this update session. Required and must be non-nil.
	Logger *zerolog.Logger
	// GitClient inspects remotes and clones repositories when the Git watcher is used.
	GitClient *git.Client
	// RateLimiter paces the session's registry requests. It must be the limiter
	// the check API uses, so both share the process's registry budget.
	RateLimiter *ratelimit.Limiter
	// LeftStopped remembers the containers that a session stopped and couldn't
	// start again. All sessions of the process share one. Nil remembers none.
	LeftStopped *restart.LeftStopped
	// EventBroadcaster publishes SSE events during the update session.
	EventBroadcaster *events.Broadcaster
	// OnOldSelfDetected is called when Watchtower finds that it runs in an old
	// instance's container, after that container's restart policy is disabled.
	// The caller should stop the process. Nil means the session simply ends.
	OnOldSelfDetected func()
	// OnContainerHandled is called with the ID of each container the session
	// creates, when it creates the container, and of each container in the
	// session's report, when the session ends. Nil means nobody is told.
	OnContainerHandled func(containerID container.ContainerID)
	// Update is the complete update policy for this invocation (filter, cleanup, timeouts, etc.).
	Update updateParams.Params
	// NotificationSplitByContainer enables a separate notification for each container.
	NotificationSplitByContainer bool
	// NotificationReport enables report-based notification templates.
	NotificationReport bool
	// NotificationReportSkipUnchanged skips the grouped report of a session
	// in which no container needs a notification of its own.
	NotificationReportSkipUnchanged bool
}

// creationReporter is a session's Docker client that reports each container
// it creates, whether or not the session's report lists the container.
type creationReporter struct {
	Client

	// report receives the ID of each container the client creates.
	report func(containerID container.ContainerID)
}

// reportedError marks an update error whose cause a phase has already logged
// as a notification.
//
// The session then logs "Update execution failed" without notifying, so one
// failure reaches notifications once. The marker does not change the error's
// text, and errors.Is and errors.As see through it.
type reportedError struct {
	// err is the error whose cause was already notified.
	err error
}

// Error returns the text of the wrapped error.
//
// Returns:
//   - string: The wrapped error's text.
func (e reportedError) Error() string {
	return e.err.Error()
}

// Unwrap returns the wrapped error.
//
// Returns:
//   - error: The error whose cause was already notified.
func (e reportedError) Unwrap() error {
	return e.err
}

// notificationPass is one category of a session's containers that have a
// result to notify about, such as the updated containers.
type notificationPass struct {
	// include selects the containers of the category that have one. Nil
	// selects every container.
	include func(*state.ContainerStatus) bool
	// category names the category in log lines.
	category string
	// reports are the session's containers in the category.
	reports []*state.ContainerStatus
	// level is the level of the category's results. A container is notified
	// about its result when this level is at or above the container's
	// notification level.
	level zerolog.Level
}

// selects reports whether the container has a result to notify about.
//
// Parameters:
//   - status: A container in the pass's category.
//
// Returns:
//   - bool: True when the pass selects the container.
func (p notificationPass) selects(status *state.ContainerStatus) bool {
	return p.include == nil || p.include(status)
}

// RunUpdatesWithNotifications runs an update session and reports its results.
//
// The session updates the containers that params selects. It sends
// notifications about the results and publishes scan events for subscribers.
//
// A failed session sends an error notification and publishes scan_failed. Its
// metric marks a failed scan. A panic or a passed deadline counts as a failure.
//
// Canceling ctx stops the session without a failure. Canceled before it
// starts, the session does nothing. Canceled partway through, it reports the
// work it finished and publishes scan_completed. An error that the
// cancellation did not cause is still a failure.
//
// Parameters:
//   - ctx: Stops the session when canceled. Its deadline bounds the session.
//   - params: The session's dependencies and update policy. params.Logger must be non-nil.
//
// Returns:
//   - *metrics.Metric: The session's counts and changed containers. Nil when
//     ctx is canceled before the session has a report.
//
//nolint:nonamedreturns // The deferred recover sets the result.
func RunUpdatesWithNotifications(
	ctx context.Context,
	params RunUpdatesWithNotificationsParams,
) (metric *metrics.Metric) {
	log := params.Logger

	log.Debug().Msg("Starting RunUpdatesWithNotifications")

	// A session that starts after the process was told to stop makes no
	// update. A session past its deadline still runs and fails, since a
	// timeout is a failure the caller should see.
	if errors.Is(ctx.Err(), context.Canceled) {
		log.Debug().Err(ctx.Err()).Msg("Update skipped: shutting down")

		return nil
	}

	// The session owns its batch and sends its reports through it. It ends the
	// batch on every return. The end sends what no notification took, without
	// a report. Deferred before the recover, it also runs after a panicked
	// session.
	var send func(*state.Report)

	if params.Notifier != nil {
		var end func()

		send, end = params.Notifier.StartSessionNotification()
		defer end()
	}

	defer func() {
		if recovered := recover(); recovered != nil {
			metric = endPanickedSession(log, params.EventBroadcaster, recovered)
		}
	}()

	updateConfig := params.Update

	// Publish redacted policy flags only to avoid updateParams.Params leaking internal IDs.
	if params.EventBroadcaster != nil {
		params.EventBroadcaster.Publish(events.Event{
			Type:      "scan_started",
			Timestamp: time.Now().UTC(),
			Data:      updateConfig.ScanStartedData(),
		})
	}

	// The caller also learns of the containers the session creates outside
	// its report, such as an unmonitored container it recreates to reconnect
	// it to a replacement.
	client := params.Client
	if params.OnContainerHandled != nil {
		client = creationReporter{Client: client, report: params.OnContainerHandled}
	}

	// Execute the container update operation
	result, cleanupImageInfosPtr, err := executeUpdate(log,
		ctx,
		client,
		updateConfig,
		params.RateLimiter,
		params.LeftStopped,
		params.GitClient,
	)
	// An old instance stops instead of reporting a failed update, since nothing failed.
	if errors.Is(err, errOldSelfDetected) {
		// Process log only. Nothing failed, so this is not a notification.
		log.Info().
			Str("notify", "no").
			Msg("Watchtower is running in an old instance's container, stopping this instance")

		// End the scan for event subscribers, with nothing scanned.
		publishScanCompleted(params.EventBroadcaster, events.ScanCompletedData{})

		if params.OnOldSelfDetected != nil {
			params.OnOldSelfDetected()
		}

		return &metrics.Metric{}
	}

	// A session that ends in an error still reports the containers it got to.
	// A replacement that Compose created is known only from the report.
	if params.OnContainerHandled != nil && result != nil {
		for _, status := range result.All() {
			params.OnContainerHandled(status.ID())

			if replacement := status.NewContainerID(); replacement != "" {
				params.OnContainerHandled(replacement)
			}
		}
	}

	// Remove the old images the session marked for cleanup. This runs before
	// the result is checked, so the old images of containers replaced before
	// an update error are still removed.
	cleanedImages := performImageCleanup(log,
		ctx,
		params.Client,
		cleanupImageInfosPtr,
		updateConfig.DetachedTimeout(),
	)

	// Publish image cleanup event
	if params.EventBroadcaster != nil && len(cleanedImages) > 0 {
		entries := make([]events.ImageCleanupEntry, len(cleanedImages))
		for i, img := range cleanedImages {
			entries[i] = events.ImageCleanupEntry{
				ImageID:       string(img.ImageID),
				ImageName:     img.ImageName,
				ContainerID:   string(img.ContainerID),
				ContainerName: img.ContainerName,
			}
		}

		params.EventBroadcaster.Publish(events.Event{
			Type:      "image_cleanup",
			Timestamp: time.Now().UTC(),
			Data: events.ImageCleanupData{
				Images: entries,
			},
		})
	}

	// A stop partway through ends the session as a completed one. Its report
	// still lists the work done before the stop, such as replaced containers.
	if stoppedBy(ctx, err) {
		log.Info().Err(err).Str("notify", "no").Msg("Update canceled: shutting down")

		if result == nil {
			publishScanCompleted(params.EventBroadcaster, events.ScanCompletedData{})

			return nil
		}

		err = nil
	}

	// Process update result, return metric on failure
	metric = handleUpdateResult(log, result, err, failedSessionSend(params.Notifier, send))
	if metric != nil {
		if params.EventBroadcaster != nil {
			errMsg := "unknown error"
			if err != nil {
				errMsg = err.Error()
			}

			params.EventBroadcaster.Publish(events.Event{
				Type:      "scan_failed",
				Timestamp: time.Now().UTC(),
				Data: events.ScanFailedData{
					Error: errMsg,
				},
			})
		}

		return metric
	}

	// Log update report details for debugging
	logUpdateReport(log, result)

	log.Debug().
		Bool("notification_split_by_container", params.NotificationSplitByContainer).
		Bool("notification_report", params.NotificationReport).
		Bool("notification_report_skip_unchanged", params.NotificationReportSkipUnchanged).
		Bool("notifier_present", params.Notifier != nil).
		Msg("About to send notifications")

	// Send notifications about update results
	sendNotifications(params, send, result)

	metric = generateAndLogMetric(log, result)

	publishScanCompleted(params.EventBroadcaster, events.ScanCompletedData{
		Scanned: metric.Scanned,
		Updated: metric.Updated,
		Failed:  metric.Failed,
		Skipped: metric.Skipped,
	})

	return metric
}

// handleUpdateResult processes the result of an update operation and returns an appropriate metric.
//
// It logs an update error at error level. When a phase has already notified the error's cause,
// that line is logged with notify=no, which keeps the failure to one notification. An update that
// fails partway still returns the report of the work done before the error. That report is sent
// through the session's batch and counted. Without a report, nothing is sent here. The session's
// end then sends the batch without a report, which lets report templates list the queued error
// entry. On error or nil result, it returns a metric that marks a failed scan. On success, it
// returns nil.
//
// Parameters:
//   - result: The report from the update operation. It may be partial when err is non-nil.
//   - err: Any error encountered during the update.
//   - send: Sends a report through the session's notification batch. Nil without a notifier.
//
// Returns:
//   - *metrics.Metric: Nil on success. On error, a metric marked as a failed scan that holds the
//     partial report's counts and changed containers, or zero counts without a report.
func handleUpdateResult(log *zerolog.Logger, result *state.Report, err error, send func(*state.Report)) *metrics.Metric {
	// Check for errors during update execution
	if err != nil {
		event := log.Error().Err(err)
		if _, reported := errors.AsType[reportedError](err); reported {
			event = event.Str("notify", "no")
		}

		event.Msg(logging.UpdateFailed)

		if result == nil {
			return &metrics.Metric{ScanFailed: true}
		}

		if send != nil {
			send(result)
		}

		metric := newScanMetric(result)
		metric.ScanFailed = true

		return metric
	}

	// Check if update result is nil
	if result == nil {
		log.Debug().Msg("Update result is nil, returning a failed zero metric")

		return &metrics.Metric{ScanFailed: true}
	}

	return nil
}

// endPanickedSession ends an update session that panicked, as an update error
// ends one.
//
// The panic value is logged at error, so it reaches notifications. The stack
// is logged at debug without notifying. The session's end then sends its
// notification batch, which holds the panic entry, without a report.
// Subscribers get scan_failed.
//
// Parameters:
//   - log: Process logger for the session.
//   - broadcaster: Event broadcaster that receives scan_failed. It may be nil.
//   - recovered: The value the session panicked with.
//
// Returns:
//   - *metrics.Metric: A metric marking a failed scan with zero counts.
func endPanickedSession(
	log *zerolog.Logger,
	broadcaster *events.Broadcaster,
	recovered any,
) *metrics.Metric {
	panicValue := fmt.Sprint(recovered)

	log.Error().Str("error", panicValue).Msg(logging.UpdatePanicked)
	log.Debug().
		Str("notify", "no").
		Str("stack", string(debug.Stack())).
		Msg("Stack of the update panic")

	if broadcaster != nil {
		broadcaster.Publish(events.Event{
			Type:      "scan_failed",
			Timestamp: time.Now().UTC(),
			Data: events.ScanFailedData{
				Error: "update panicked: " + panicValue,
			},
		})
	}

	return &metrics.Metric{ScanFailed: true}
}

// stoppedBy reports whether err comes from a stop that canceled ctx.
//
// A stop cancels ctx before its deadline. A passed deadline is not a stop.
//
// Parameters:
//   - ctx: The session's context.
//   - err: The error to classify. It may be nil.
//
// Returns:
//   - bool: True when ctx is canceled and err comes from that cancellation.
func stoppedBy(ctx context.Context, err error) bool {
	return errors.Is(ctx.Err(), context.Canceled) && endedBy(ctx, err)
}

// endedBy reports whether err comes from the end of ctx, by a stop or by its
// deadline.
//
// A Docker call on an ended ctx fails with the context's error or with its
// cause, so either one counts.
//
// Parameters:
//   - ctx: The session's context.
//   - err: The error to classify. It may be nil.
//
// Returns:
//   - bool: True when ctx has ended and err comes from that end.
func endedBy(ctx context.Context, err error) bool {
	if err == nil || ctx.Err() == nil {
		return false
	}

	return errors.Is(err, ctx.Err()) || errors.Is(err, context.Cause(ctx))
}

// publishScanCompleted ends a scan for event subscribers with scan_completed.
//
// Parameters:
//   - broadcaster: Event broadcaster that receives scan_completed. It may be nil.
//   - data: The scan's counts.
func publishScanCompleted(broadcaster *events.Broadcaster, data events.ScanCompletedData) {
	if broadcaster == nil {
		return
	}

	broadcaster.Publish(events.Event{
		Type:      "scan_completed",
		Timestamp: time.Now().UTC(),
		Data:      data,
	})
}

// CreateContainer creates a container through the wrapped client and reports
// the ID of the container it created.
//
// Parameters:
//   - ctx: Context for the create call.
//   - target: The container to create a copy of.
//   - name: Name of the new container.
//
// Returns:
//   - container.ContainerID: ID of the new container.
//   - error: The wrapped client's error.
func (r creationReporter) CreateContainer(
	ctx context.Context,
	target *container.Container,
	name string,
) (container.ContainerID, error) {
	containerID, err := r.Client.CreateContainer(ctx, target, name)
	if err == nil {
		r.report(containerID)
	}

	return containerID, err //nolint:wrapcheck // The reporter adds nothing to the client's error.
}

// executeUpdate performs the container update operation and handles errors.
//
// It calls Update with the provided parameters, including the optional Git
// monitor client used for associated containers.
//
// Parameters:
//   - log: Process logger.
//   - ctx: Context for cancellation and timeouts.
//   - client: Docker client used for container operations.
//   - config: Update parameters.
//   - rateLimiter: Rate limiter shared by registry requests.
//   - leftStopped: The containers that earlier sessions left stopped.
//   - gitClient: Git monitor client. Nil when Git monitoring is unused.
//
// Returns:
//   - *state.Report: Results of the update operation.
//   - []cleanup.RemovedImageInfo: Images eligible for cleanup.
//   - error: Non-nil when Update fails.
func executeUpdate(
	log *zerolog.Logger,
	ctx context.Context,
	client Client,
	config updateParams.Params,
	rateLimiter *ratelimit.Limiter,
	leftStopped *restart.LeftStopped,
	gitClient *git.Client,
) (*state.Report, []cleanup.RemovedImageInfo, error) {
	// Log before calling the Update function
	log.Debug().Msg("About to call Update function")

	result, cleanupImageInfos, err := update(log, ctx, client, config, rateLimiter, leftStopped, gitClient)

	// Log after Update function returns
	log.Debug().Msg("Update function returned, about to check cleanup")

	return result, cleanupImageInfos, err
}

// performImageCleanup removes the old images a session marked for cleanup.
//
// An image that several containers shared is removed once. The returned slice has an
// entry for each of those containers. The image_cleanup event then lists each
// container that used a removed image.
// Docker calls use a detached timeout so SIGTERM after a Watchtower self-update
// cannot abort leftover image removal.
//
// Parameters:
//   - ctx: Parent session context. Cancellation is detached for Docker calls.
//   - client: The Docker client instance used for container operations.
//   - cleanupImageInfos: Slice of cleaned image info to be removed.
//   - timeout: Bound for the detached cleanup Docker calls.
//
// Returns:
//   - []cleanup.RemovedImageInfo: Slice of successfully cleaned image info.
func performImageCleanup(log *zerolog.Logger, ctx context.Context,
	client Client,
	cleanupImageInfos []cleanup.RemovedImageInfo,
	timeout time.Duration,
) []cleanup.RemovedImageInfo {
	if len(cleanupImageInfos) == 0 {
		return []cleanup.RemovedImageInfo{}
	}

	// Detach from the session context so SIGTERM after self-update cannot
	// abort leftover image removal.
	cleanupCtx, cancel := context.WithTimeout(
		context.WithoutCancel(ctx),
		timeout,
	)
	defer cancel()

	cleaned, err := cleanup.RemoveImages(log, cleanupCtx, client, cleanupImageInfos)
	if err != nil {
		log.Warn().
			Err(err).
			Msg("Failed to clean up some images after update")
	}

	return cleaned
}

// logUpdateReport logs the update report details for debugging purposes.
//
// It extracts updated container names and logs comprehensive session statistics.
//
// Parameters:
//   - result: The report containing the results of the update operation.
func logUpdateReport(log *zerolog.Logger, result *state.Report) {
	// Initialize slice for updated container names
	updatedNames := make([]string, 0, len(result.Updated()))
	// Collect names of all updated containers
	for _, report := range result.Updated() {
		updatedNames = append(updatedNames, report.Name())
	}

	log.Debug().
		Int("scanned", len(result.Scanned())).
		Int("updated", len(result.Updated())).
		Int("failed", len(result.Failed())).
		Strs("updated_names", updatedNames).
		Msg("Report before notification")
}

// sendNotifications handles sending notifications about update results.
//
// It supports both grouped and per-container notifications based on the
// session's notification settings.
//
// A grouped report is sent when a container's result is at or above that
// container's notification level. It is held back when the session has
// results and all of them are below. The report of a session without results
// is sent when the notifications-level configuration option is info or lower
// and the notification-report-skip-unchanged configuration option is off.
// After a report is held back, the session's end sends the lines it queued,
// without the report.
//
// Parameters:
//   - params: The session's notifier and notification settings. A session
//     without a notifier skips this step.
//   - send: Sends a report through the session's notification batch. Nil when
//     the session has no notifier.
//   - result: The report containing the results of the update operation.
func sendNotifications(params RunUpdatesWithNotificationsParams, send func(*state.Report), result *state.Report) {
	notifier := params.Notifier
	if notifier == nil {
		return
	}

	log := params.Logger

	if params.NotificationSplitByContainer {
		sendSplitNotifications(log, notifier, send, params.NotificationReport, result)

		return
	}

	results, reached := resultLevels(notifier, result)

	switch {
	case reached:
		send(result)
	case results:
		log.Debug().Msg("Session report skipped because every result is below its container's notification level")
	case params.NotificationReportSkipUnchanged:
		log.Debug().Msg("Session report skipped because no container needs a notification")
	case notifier.Notifies("", zerolog.InfoLevel):
		// The report of a session without results is an info-level
		// notification about no container.
		send(result)
	default:
	}
}

// failedSessionSend returns the send for the report of a session that ended
// in an error.
//
// That report is sent when the session's error notifies, which the
// notifications-level configuration option decides at error. It is also sent
// when a container's result is at or above that container's notification
// level.
//
// Parameters:
//   - notifier: The session's notifier. Nil without notifications.
//   - send: Sends a report through the session's notification batch. Nil
//     without notifications.
//
// Returns:
//   - func(*state.Report): The send, or nil without notifications.
func failedSessionSend(notifier Notifier, send func(*state.Report)) func(*state.Report) {
	if notifier == nil || send == nil {
		return nil
	}

	return func(report *state.Report) {
		if _, reached := resultLevels(notifier, report); reached || notifier.Notifies("", zerolog.ErrorLevel) {
			send(report)
		}
	}
}

// resultLevels compares the results of a session with their containers'
// notification levels.
//
// Parameters:
//   - notifier: Reports whether a result is at or above its container's
//     notification level.
//   - result: The session's report.
//
// Returns:
//   - results: True when a container has a result to notify about.
//   - reached: True when one of those results is at or above its container's
//     notification level.
//
//nolint:nonamedreturns // Same-type returns need names.
func resultLevels(notifier Notifier, result *state.Report) (results, reached bool) {
	for _, pass := range notificationPasses(result) {
		for _, status := range pass.reports {
			if !pass.selects(status) {
				continue
			}

			results = true
			reached = reached || resultNotifies(notifier, status, pass.level)
		}
	}

	return results, reached
}

// resultNotifies reports whether a container's result at a level notifies.
//
// The level that the labels of the session's container set applies to the
// result. A container that took the name during the session can have other
// labels, which apply to its own log lines only. Without such a level, the
// notifications-level configuration option applies.
//
// Parameters:
//   - notifier: Reports whether a level is at or above the
//     notifications-level configuration option.
//   - status: The container's result.
//   - level: Level of the result.
//
// Returns:
//   - bool: True when the level is at or above the level that applies to the
//     container.
func resultNotifies(notifier Notifier, status *state.ContainerStatus, level zerolog.Level) bool {
	if own, set := state.NotificationLevel(status); set {
		return level >= own
	}

	return notifier.Notifies("", level)
}

// sendSplitNotifications handles sending notifications when split by container is enabled.
//
// It sends one notification for each container in the session that needs a
// notification of its own.
//
// The notificationReport flag picks report-based or filtered entry
// notifications. A container without a name is skipped. The session report
// lists each container in one category. No container is notified twice.
//
// Parameters:
//   - notifier: Reports whether a container's result is at or above the
//     container's notification level.
//   - send: Sends a report through the session's notification batch.
//   - notificationReport: Boolean flag enabling report-based notifications.
//   - result: The report containing the results of the update operation.
func sendSplitNotifications(log *zerolog.Logger,
	notifier Notifier,
	send func(*state.Report),
	notificationReport bool,
	result *state.Report,
) {
	log.Debug().
		Int("updated_count", len(result.Updated())).
		Int("restarted_count", len(result.Restarted())).
		Int("stale_count", len(result.Stale())).
		Int("failed_count", len(result.Failed())).
		Int("skipped_count", len(result.Skipped())).
		Int("fresh_count", len(result.Fresh())).
		Int("scanned_count", len(result.Scanned())).
		Msg("Split notifications: container counts by category")

	for _, pass := range notificationPasses(result) {
		notifyContainers(notifyContainersParams{
			log:           log,
			notifier:      notifier,
			send:          send,
			result:        result,
			pass:          pass,
			logBeforeSend: !notificationReport,
		})
	}

	log.Debug().Msg("Finished sending notifications")
}

// notifyContainersParams groups inputs for notifyContainers.
type notifyContainersParams struct {
	result        *state.Report
	notifier      Notifier
	send          func(*state.Report)
	log           *zerolog.Logger
	pass          notificationPass
	logBeforeSend bool
}

// notifyContainers sends per-container notifications for a report collection.
//
// It skips a container without a name and one whose result is below its
// notification level.
//
// Parameters:
//   - params: Named inputs for the category-specific notification pass.
func notifyContainers(params notifyContainersParams) {
	for _, report := range params.pass.reports {
		if strings.TrimSpace(report.Name()) == "" {
			params.log.Debug().
				Str("container_id", report.ID().ShortID()).
				Msg("Encountered " + params.pass.category + " container with empty name, skipping notification")

			continue
		}

		if !params.pass.selects(report) || !resultNotifies(params.notifier, report, params.pass.level) {
			continue
		}

		if params.logBeforeSend {
			params.log.Debug().
				Str("container", report.Name()).
				Str("image", report.ImageName()).
				Msg("Sending individual notification for " + params.pass.category + " container")
		}

		params.send(state.NewSingleContainerReport(report, params.result))
	}
}

// notificationPasses returns the categories of a session's containers that
// have a result to notify about, with each category's level.
//
// An updated or restarted container has one at info, as does a stale
// container whose monitor-only setting kept Watchtower from updating it and
// a skipped container that waits out an update cooldown. A failed container
// has one at error.
//
// Parameters:
//   - result: The session's report.
//
// Returns:
//   - []notificationPass: One pass for each category, in the order the split
//     notifications go out.
func notificationPasses(result *state.Report) []notificationPass {
	// inCooldown reports whether a skipped container waits out its update cooldown.
	inCooldown := func(status *state.ContainerStatus) bool {
		return status.CooldownDelay() != ""
	}

	return []notificationPass{
		{include: nil, category: "updated", reports: result.Updated(), level: zerolog.InfoLevel},
		{include: nil, category: "restarted", reports: result.Restarted(), level: zerolog.InfoLevel},
		{include: nil, category: "failed", reports: result.Failed(), level: zerolog.ErrorLevel},
		{
			include:  (*state.ContainerStatus).IsMonitorOnly,
			category: "monitor-only stale",
			reports:  result.Stale(),
			level:    zerolog.InfoLevel,
		},
		{include: inCooldown, category: "cooldown-skipped", reports: result.Skipped(), level: zerolog.InfoLevel},
	}
}

// generateAndLogMetric creates a metric from the update results and logs it.
//
// It builds a session summary metric and writes an Info completion line on the
// process logger. The line carries notify=no so the Shoutrrr hook does not send
// a second notification after the session's report has already been sent.
// Without that field, legacy templates would emit a standalone
// "Update session completed" message with only the scanned, updated, failed,
// and skipped counts.
//
// Parameters:
//   - log: Process logger. Required and must be non-nil.
//   - result: The report containing the results of the update operation.
//
// Returns:
//   - *metrics.Metric: A pointer to a metric object summarizing the update session.
func generateAndLogMetric(log *zerolog.Logger, result *state.Report) *metrics.Metric {
	metricResults := newScanMetric(result)

	// Process log only. Session content was already notified via sendNotifications.
	log.Info().
		Str("notify", "no").
		Int("scanned", metricResults.Scanned).
		Int("updated", metricResults.Updated).
		Int("failed", metricResults.Failed).
		Int("skipped", metricResults.Skipped).
		Msg("Update session completed")

	return metricResults
}

// newScanMetric counts the containers in each category of a session report
// and lists the ones the session updated, restarted, or failed to update.
//
// Parameters:
//   - report: The session report. It must not be nil.
//
// Returns:
//   - *metrics.Metric: The session's counts and containers, with ScanFailed unset.
func newScanMetric(report *state.Report) *metrics.Metric {
	metric := &metrics.Metric{
		Scanned:   len(report.Scanned()),
		Updated:   len(report.Updated()),
		Failed:    len(report.Failed()),
		Restarted: len(report.Restarted()),
		Skipped:   len(report.Skipped()),
		Stale:     len(report.Stale()),
	}

	changed := slices.Concat(report.Updated(), report.Restarted(), report.Failed())
	if len(changed) == 0 {
		return metric
	}

	metric.Containers = make([]metrics.ContainerOutcome, 0, len(changed))

	for _, status := range changed {
		// The HTTP API returns the error to its clients, so it leaves out the
		// output of a failed lifecycle hook, which can contain secrets.
		reason := state.ErrorWithoutOutput(status)

		// The history keeps this text for up to 500 scans, while errors and
		// image annotations can have any length. Each is shortened and then
		// copied, since a short part of a long original keeps all of it in
		// memory.
		metric.Containers = append(metric.Containers, metrics.ContainerOutcome{
			Name:                status.Name(),
			Image:               status.ImageName(),
			ImageID:             string(status.CurrentImageID()),
			LatestImageID:       string(status.LatestImageID()),
			State:               status.State(),
			Error:               strings.Clone(logging.BoundedLine(reason)),
			CurrentImageVersion: strings.Clone(logging.BoundedLine(status.CurrentImageVersion())),
			LatestImageVersion:  strings.Clone(logging.BoundedLine(status.LatestImageVersion())),
		})
	}

	return metric
}
