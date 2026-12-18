package update

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/rs/zerolog"

	"github.com/nicholas-fedor/watchtower/internal/observability/metrics"
	"github.com/nicholas-fedor/watchtower/internal/update/schedule"
)

// Handler triggers container update scans via HTTP.
type Handler struct {
	ctx context.Context //nolint:containedctx // application-lifetime context owned by Handler
	log *zerolog.Logger

	fn         func(ctx context.Context, images, containers []string) *metrics.Metric
	lock       *schedule.UpdateLock
	Path       string
	maxTimeout time.Duration
}

// Input holds the query parameters of an update request.
type Input struct {
	Async     string   `doc:"Set to true to run the update in the background and answer 202 at once."                                           enum:"true,false" query:"async"`
	Timeout   string   `doc:"Timeout for this request as a Go duration, bounded by the configured update timeout. An invalid value is ignored."                   query:"timeout"           example:"2m"`
	Image     []string `doc:"Image names to update, comma-separated or repeated."                                                                                 query:"image,explode"`
	Container []string `doc:"Container name patterns to update, comma-separated or repeated. A pattern is a name or a Go regular expression."                     query:"container,explode"`
}

// Output is the response of an update request.
//
// The body is the JSON of an [UpdateResponse] for a synchronous update. An
// asynchronous one has no body.
type Output struct {
	ContentType string `header:"Content-Type" hidden:"true"`
	Body        []byte
	Status      int
}

// UpdateResponse is the body of a synchronous update response.
type UpdateResponse struct {
	Timestamp  string                     `doc:"When the response was generated."                                                                 format:"date-time" json:"timestamp"`
	APIVersion string                     `doc:"Version of the HTTP API."                                                                                            json:"api_version"`
	Timing     UpdateTiming               `doc:"How long the update took."                                                                                           json:"timing"`
	Containers []metrics.ContainerOutcome `doc:"The containers the update updated, restarted, or failed to update. Omitted when it changed none."                    json:"containers,omitempty"`
	Summary    metrics.ScanCounts         `doc:"Counts of the update's scan."                                                                                        json:"summary"`
}

// UpdateTiming is how long a synchronous update took.
type UpdateTiming struct {
	Duration   string `doc:"Execution time as a Go duration." json:"duration"`
	DurationMS int64  `doc:"Execution time in milliseconds."  json:"duration_ms"`
}

const (
	// retryAfterSeconds is the value for the Retry-After header in 429 responses.
	retryAfterSeconds = "30"
)

// New creates a new Handler with a maximum per-request timeout.
//
// Parameters:
//   - updateFn: Function that executes container updates, accepting a context,
//     image names, container name patterns, and returning metrics.
//   - updateLock: Update lock shared with every other caller that starts
//     updates, such as the scheduler. Must be non-nil.
//   - maxTimeout: Maximum allowed per-request timeout, used to bound the
//     ?timeout= query parameter for both sync and async updates. If zero,
//     no per-request timeout override is applied.
//   - ctx: Optional application-lifetime context for background work.
//     If nil, context.Background is used.
func New(
	log *zerolog.Logger,
	updateFn func(ctx context.Context, images, containers []string) *metrics.Metric,
	updateLock *schedule.UpdateLock,
	maxTimeout time.Duration,
	ctx ...context.Context,
) *Handler {
	if log == nil {
		nop := zerolog.Nop()
		log = &nop
	}

	var bgCtx context.Context
	if len(ctx) > 0 && ctx[0] != nil {
		bgCtx = ctx[0]
	} else {
		bgCtx = context.Background()
	}

	return &Handler{
		log:        log,
		fn:         updateFn,
		Path:       "/v1/update",
		lock:       updateLock,
		ctx:        bgCtx,
		maxTimeout: maxTimeout,
	}
}

// Operation describes the update endpoint for the OpenAPI document.
//
// Huma derives a response's schema from the handler's output type. This
// handler answers 200 with a body and 202 without one, which one output type
// cannot describe, so the responses are described here.
//
// Parameters:
//   - schemas: Registry of the document's schemas, which gains the schemas of
//     the responses.
//
// Returns:
//   - huma.Operation: The operation that Handle serves.
func (h *Handler) Operation(schemas huma.Registry) huma.Operation {
	response := reflect.TypeFor[UpdateResponse]()

	return huma.Operation{
		OperationID: "update-containers",
		Method:      http.MethodPost,
		Path:        h.Path,
		Summary:     "Trigger container update scan",
		Description: "Scans watched containers for image updates and applies them. " +
			"Supports both full scans and targeted updates filtered by image name or container name. " +
			"Container patterns support Go regular expression syntax.",
		Tags: []string{"update"},
		Responses: map[string]*huma.Response{
			strconv.Itoa(http.StatusOK): {
				Description: "Results of the synchronous update",
				Content: map[string]*huma.MediaType{
					"application/json": {Schema: schemas.Schema(response, true, response.Name())},
				},
			},
			strconv.Itoa(http.StatusAccepted): {
				Description: "Asynchronous update accepted and running in the background",
			},
		},
		Errors: []int{http.StatusTooManyRequests, http.StatusInternalServerError, http.StatusServiceUnavailable},
	}
}

// Handle runs an update of the watched containers that match the request's
// filters.
//
// While another update runs, a full update is turned away with 429 and a
// targeted update waits for it to finish. A request that ends during that
// wait is answered with 503. With async set, the update runs in the
// background and the response is 202 without a body. A synchronous update
// that returns no result is answered with 500.
//
// Parameters:
//   - ctx: The request's context. Its deadline bounds the update.
//   - input: The request's query parameters.
//
// Returns:
//   - *Output: The update's results, or a 202 status for an asynchronous one.
//   - error: The error for a 429, 503 or 500 answer.
func (h *Handler) Handle(ctx context.Context, input *Input) (*Output, error) {
	h.log.Info().
		Str("method", http.MethodPost).
		Str("path", h.Path).
		Str("notify", "no").
		Msg("Received HTTP API update request")

	images := splitFilterValues(input.Image)
	containers := splitFilterValues(input.Container)

	h.log.Debug().
		Strs("images", images).
		Strs("containers", containers).
		Str("notify", "no").
		Msg("Extracted update filters from query parameters")

	// The request's own timeout also bounds the wait for a running update.
	updateCtx, cancel := h.applyTimeout(ctx, input.Timeout)
	defer cancel()

	err := h.acquireLock(updateCtx, images, containers)
	if err != nil {
		return nil, err
	}

	if input.Async == "true" {
		h.log.Info().
			Str("notify", "no").
			Msg("Handling async update request - spawning async update")

		// The background update takes only the deadline of updateCtx, which
		// outlasts its cancellation here.
		go h.executeUpdateAsync(updateCtx, images, containers)

		return &Output{Status: http.StatusAccepted}, nil
	}

	return h.handleSync(updateCtx, images, containers)
}

// splitFilterValues splits the values of a filter query parameter into its
// entries.
//
// One value can list several entries separated by commas (?image=a,b), and
// the parameter can be repeated (?image=a&image=b). Entries are trimmed and
// empty ones are dropped.
//
// Parameters:
//   - values: The parameter's values, one for each time it appears.
//
// Returns:
//   - []string: The entries, or nil when there are none.
func splitFilterValues(values []string) []string {
	var entries []string

	for _, value := range values {
		for entry := range strings.SplitSeq(value, ",") {
			if trimmed := strings.TrimSpace(entry); trimmed != "" {
				entries = append(entries, trimmed)
			}
		}
	}

	return entries
}

// acquireLock acquires the update lock.
//
// For targeted updates (len(images) > 0 or len(containers) > 0), it blocks
// until the lock is available or the request is cancelled. For full updates,
// it attempts a non-blocking acquire.
//
// Parameters:
//   - ctx: Context that ends the wait of a targeted update when it is done.
//   - images: Image names the update is limited to.
//   - containers: Container name patterns the update is limited to.
//
// Returns:
//   - error: Nil when the lock is held. A 429 error with a Retry-After header
//     when a full update finds the lock taken. A 503 error when the request
//     ends while a targeted update waits.
func (h *Handler) acquireLock(ctx context.Context, images, containers []string) error {
	h.log.Debug().
		Str("notify", "no").
		Msg("Handler: trying to acquire lock")

	if len(images) > 0 || len(containers) > 0 {
		err := h.lock.Lock(ctx)
		if err != nil {
			h.log.Debug().
				Str("notify", "no").
				Msg("Handler: request cancelled while waiting for lock")

			return huma.Error503ServiceUnavailable("request ended while waiting for the running update")
		}

		h.log.Debug().
			Str("notify", "no").
			Msg("Handler: acquired lock for targeted update")

		return nil
	}

	if !h.lock.TryLock() {
		h.log.Debug().
			Str("notify", "no").
			Msg("Skipped update, another update already in progress")

		return huma.ErrorWithHeaders(
			huma.Error429TooManyRequests("another update is already running"),
			http.Header{"Retry-After": {retryAfterSeconds}},
		)
	}

	h.log.Debug().
		Str("notify", "no").
		Msg("Handler: acquired lock for full update")

	return nil
}

// applyTimeout returns the request's context with the timeout of the
// ?timeout= query parameter, when the request gives a valid one.
//
// The timeout is clamped to h.maxTimeout. A zero h.maxTimeout ignores the
// parameter.
//
// Parameters:
//   - ctx: The request's context.
//   - timeout: The parameter's value, or "" when the request has none.
//
// Returns:
//   - context.Context: The context for the request's update.
//   - context.CancelFunc: Releases the timeout. It is never nil.
func (h *Handler) applyTimeout(ctx context.Context, timeout string) (context.Context, context.CancelFunc) {
	if timeout == "" || h.maxTimeout <= 0 {
		return ctx, func() {}
	}

	parsed, err := time.ParseDuration(timeout)
	if err != nil || parsed <= 0 {
		return ctx, func() {}
	}

	return context.WithTimeout(ctx, min(parsed, h.maxTimeout))
}

// handleSync runs a synchronous update and returns its results.
//
// Parameters:
//   - updateCtx: Context for the update.
//   - images: Image names the update is limited to.
//   - containers: Container name patterns the update is limited to.
//
// Returns:
//   - *Output: The update's results as a JSON body.
//   - error: A 500 error when the update returns no result.
func (h *Handler) handleSync(updateCtx context.Context, images, containers []string) (*Output, error) {
	defer h.releaseLock()

	metric, duration := h.executeUpdate(updateCtx, images, containers)
	if metric == nil {
		return nil, huma.Error500InternalServerError("update returned no result")
	}

	body, err := json.Marshal(UpdateResponse{
		Summary: metric.ScanCounts,
		Timing: UpdateTiming{
			DurationMS: duration.Milliseconds(),
			Duration:   duration.String(),
		},
		Containers: metric.Containers,
		Timestamp:  time.Now().UTC().Format(time.RFC3339),
		APIVersion: "v1",
	})
	if err != nil {
		return nil, fmt.Errorf("encode update response: %w", err)
	}

	return &Output{Status: http.StatusOK, ContentType: "application/json", Body: body}, nil
}

// executeUpdateAsync runs the update function in a goroutine, ensuring the
// lock is released when done.
//
// The execution context is always derived from the handler's application-lifetime
// context so the update survives request completion and Fiber timeout-middleware
// cancellation. Any deadline on updateCtx (route timeout middleware and optional
// ?timeout=) is projected onto that context without inheriting request cancellation.
func (h *Handler) executeUpdateAsync(updateCtx context.Context, images, containers []string) {
	defer func() {
		if rec := recover(); rec != nil {
			h.log.Error().
				Interface("panic", rec).
				Str("notify", "no").
				Msg("Update goroutine panicked")
		}

		h.releaseLock()
	}()

	ctx, cancel := h.contextForAsync(updateCtx)
	defer cancel()

	startTime := time.Now()

	h.fn(ctx, images, containers)

	duration := time.Since(startTime)
	h.log.Debug().
		Dur("duration", duration).
		Str("notify", "no").
		Msg("Handler (async): update function completed")
}

// contextForAsync returns a context rooted at h.ctx for background update work.
//
// If updateCtx has a deadline, it is applied so middleware and per-request
// timeouts still bound the async update. Request cancellation on updateCtx is
// intentionally not propagated.
//
// Parameters:
//   - updateCtx: Request-scoped context used only for deadline projection.
//
// Returns:
//   - context.Context: Context for the async update function.
//   - context.CancelFunc: Cancel function. Always non-nil and safe to defer.
func (h *Handler) contextForAsync(updateCtx context.Context) (context.Context, context.CancelFunc) {
	if deadline, ok := updateCtx.Deadline(); ok {
		return context.WithDeadline(h.ctx, deadline)
	}

	return h.ctx, func() {}
}

// executeUpdate runs the update function and returns the metric along with
// duration.
func (h *Handler) executeUpdate(ctx context.Context, images, containers []string) (*metrics.Metric, time.Duration) {
	h.log.Debug().
		Str("notify", "no").
		Msg("Handler: executing update function")

	startTime := time.Now()
	metric := h.fn(ctx, images, containers)
	duration := time.Since(startTime)

	h.log.Debug().
		Str("notify", "no").
		Msg("Handler: update function completed")

	return metric, duration
}

// releaseLock releases the update lock, allowing another update to proceed.
func (h *Handler) releaseLock() {
	h.log.Debug().
		Str("notify", "no").
		Msg("Handler: releasing lock")

	h.lock.Unlock()
}
