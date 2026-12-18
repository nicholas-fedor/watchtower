package check

import (
	"context"
	"net/http"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/rs/zerolog"

	"github.com/nicholas-fedor/watchtower/internal/observability/events"
)

// Notifier holds back notifications while a check runs and sends them after it.
type Notifier interface {
	// HoldNotifications holds back the check's log entries. The returned
	// release ends the hold and sends the entries queued so far, including
	// those of overlapping checks. During an update session the entries go
	// out with the session's notifications instead.
	HoldNotifications() func()
}

// Handler serves the /v1/check endpoint.
type Handler struct {
	// notifier batches log entries during the check to suppress immediate notifications.
	notifier Notifier
	log      *zerolog.Logger

	// check is the function that checks container update availability.
	check CheckFunc
	// eventBroadcaster publishes SSE events for check runs.
	eventBroadcaster *events.Broadcaster
	// Path is the HTTP route path for the check endpoint.
	Path string
	// maxTimeout bounds the optional per-request ?timeout= query parameter.
	maxTimeout time.Duration
	// scanStartedData carries redacted policy flags reused for every scan_started event.
	scanStartedData events.ScanStartedData
}

// Input holds the query parameters of a check request.
type Input struct {
	Timeout   string   `doc:"Timeout for this request as a Go duration, bounded by the configured check timeout. An invalid value is ignored." example:"30s" query:"timeout"`
	Image     []string `doc:"Image names to check, comma-separated or repeated. With container, only containers that match both are checked."                query:"image,explode"`
	Container []string `doc:"Container names to check, comma-separated or repeated. With image, only containers that match both are checked."                query:"container,explode"`
}

// Output is the response of a check request.
type Output struct {
	Body CheckResponse
}

// New creates a new check handler backed by the given check function.
//
// Parameters:
//   - check: Function that checks container update availability.
//   - maxTimeout: Maximum allowed per-request timeout, used to bound the ?timeout= query parameter.
//   - notifier: Optional notification system instance. When provided, notification batching is enabled
//     during the check to prevent log entries from triggering immediate notifications.
//   - eventBroadcaster: Optional SSE broadcaster. When provided, scan_started, scan_completed,
//     and scan_failed events are emitted during check runs.
//   - scanStartedData: Pre-built redacted policy flags for the scan_started event.
func New(
	log *zerolog.Logger,
	check CheckFunc,
	maxTimeout time.Duration,
	notifier Notifier,
	eventBroadcaster *events.Broadcaster,
	scanStartedData events.ScanStartedData,
) *Handler {
	if log == nil {
		nop := zerolog.Nop()
		log = &nop
	}

	return &Handler{
		log:              log,
		check:            check,
		Path:             "/v1/check",
		maxTimeout:       maxTimeout,
		notifier:         notifier,
		eventBroadcaster: eventBroadcaster,
		scanStartedData:  scanStartedData,
	}
}

// Operation describes the check endpoint for the OpenAPI document.
//
// Returns:
//   - huma.Operation: The operation that Handle serves.
func (h *Handler) Operation() huma.Operation {
	return huma.Operation{
		OperationID: "check-containers",
		Method:      http.MethodPost,
		Path:        h.Path,
		Summary:     "Check for available container updates",
		Description: "Checks each watched container for available updates. " +
			"Associated Git-watched containers compare the hosted Git ref (no clone or build). " +
			"Other containers query the registry for the latest digest without pulling image layers.",
		Tags:   []string{"check"},
		Errors: []int{http.StatusInternalServerError},
	}
}

// Handle checks the watched containers that match the request's filters for
// available updates.
//
// The check's log entries are held back and sent as notifications when it
// ends. Event subscribers get scan_started, then scan_completed or
// scan_failed.
//
// Parameters:
//   - ctx: Context for the check. Its deadline bounds the check.
//   - input: The request's query parameters.
//
// Returns:
//   - *Output: The result for each checked container.
//   - error: A 500 error when no check function is configured or the check
//     fails.
func (h *Handler) Handle(ctx context.Context, input *Input) (*Output, error) {
	// API check path must not re-enter notification hooks (notify=no child of h.log).
	apiLog := h.log.With().Str("notify", "no").Logger()

	if h.check == nil {
		apiLog.Warn().Msg("Received HTTP API check request but no check function is configured")

		return nil, huma.Error500InternalServerError("check function is not configured")
	}

	apiLog.Info().
		Str("method", http.MethodPost).
		Str("path", h.Path).
		Msg("Received HTTP API check request")

	if input.Timeout != "" {
		parsed, err := time.ParseDuration(input.Timeout)
		if err == nil && parsed > 0 {
			if parsed > h.maxTimeout {
				parsed = h.maxTimeout
			}

			var cancel func()

			ctx, cancel = context.WithTimeout(ctx, parsed)
			defer cancel()
		}
	}

	// Hold back the check's log entries and send them when it ends.
	if h.notifier != nil {
		defer h.notifier.HoldNotifications()()
	}

	// Notify SSE subscribers that the check scan is starting.
	if h.eventBroadcaster != nil {
		h.eventBroadcaster.Publish(events.Event{
			Type:      "scan_started",
			Timestamp: time.Now().UTC(),
			Data:      h.scanStartedData,
		})
	}

	results, err := h.check(ctx, splitFilterValues(input.Image), splitFilterValues(input.Container))
	if err != nil {
		apiLog.Error().Err(err).Msg("Failed to check for updates")

		// Notify SSE subscribers that the check scan failed.
		if h.eventBroadcaster != nil {
			h.eventBroadcaster.Publish(events.Event{
				Type:      "scan_failed",
				Timestamp: time.Now().UTC(),
				Data: events.ScanFailedData{
					Error: "failed to check for updates",
				},
			})
		}

		return nil, huma.Error500InternalServerError("failed to check for updates")
	}

	// Count containers whose per-container check returned an error.
	failedCount := 0

	for _, r := range results {
		if r.Error != "" {
			failedCount++
		}
	}

	// Notify SSE subscribers that the check scan completed successfully.
	if h.eventBroadcaster != nil {
		h.eventBroadcaster.Publish(events.Event{
			Type:      "scan_completed",
			Timestamp: time.Now().UTC(),
			Data: events.ScanCompletedData{
				Scanned: len(results),
				Updated: 0,
				Failed:  failedCount,
			},
		})
	}

	return &Output{
		Body: CheckResponse{
			Containers: results,
			Count:      len(results),
			Timestamp:  time.Now().UTC().Format(time.RFC3339),
			APIVersion: "v1",
		},
	}, nil
}
