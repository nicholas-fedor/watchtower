package events

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"reflect"
	"strconv"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/middleware/sse"
	"github.com/rs/zerolog"

	observabilityEvents "github.com/nicholas-fedor/watchtower/internal/observability/events"
)

// Handler serves the /v1/events endpoint with Server-Sent Events.
type Handler struct {
	log *zerolog.Logger

	Path           string
	Broadcaster    *observabilityEvents.Broadcaster
	AllowedOrigins []string

	// writeTimeout bounds each write of a stream to its client.
	writeTimeout time.Duration
}

const (
	// sseRetryInterval is the reconnect delay for SSE clients.
	sseRetryInterval = 5 * time.Second
	// sseWriteTimeout is how long a write to a client that has stopped reading
	// may block before the stream ends and frees its subscriber slot.
	sseWriteTimeout = 30 * time.Second
)

// NewHandler creates a new events handler backed by the given broadcaster.
//
// Parameters:
//   - b: The event broadcaster for distributing events to subscribers.
//   - allowedOrigins: CORS origins permitted to connect to the SSE endpoint.
//     Pass nil to allow all origins.
//
// Returns:
//   - *Handler: The initialized events handler.
func NewHandler(log *zerolog.Logger, b *observabilityEvents.Broadcaster, allowedOrigins []string) *Handler {
	if log == nil {
		nop := zerolog.Nop()
		log = &nop
	}

	return &Handler{
		log:            log,
		writeTimeout:   sseWriteTimeout,
		Path:           "/v1/events",
		Broadcaster:    b,
		AllowedOrigins: allowedOrigins,
	}
}

// Operation describes the events endpoint for the OpenAPI document.
//
// Parameters:
//   - schemas: Registry of the document's schemas, which gains the schema of
//     an event.
//
// Returns:
//   - huma.Operation: The operation that Handle serves.
func (h *Handler) Operation(schemas huma.Registry) huma.Operation {
	event := reflect.TypeFor[observabilityEvents.Event]()

	return huma.Operation{
		OperationID: "stream-events",
		Method:      http.MethodGet,
		Path:        h.Path,
		Summary:     "Real-time events stream",
		Description: "Streams Watchtower operational events via Server-Sent Events (SSE). " +
			"Each event's name is its type, one of scan_started, scan_completed, scan_failed, or image_cleanup, " +
			"and its data is the event as JSON.\n\n" +
			"**SSE is not supported by \"Try it out\"**.",
		Tags: []string{"events"},
		Responses: map[string]*huma.Response{
			strconv.Itoa(http.StatusOK): {
				Description: "Event stream (SSE)",
				Content: map[string]*huma.MediaType{
					"text/event-stream": {Schema: schemas.Schema(event, true, event.Name())},
				},
			},
		},
		// 403 for an origin that is not allowed, 503 when no subscriber slot is free.
		Errors: []int{http.StatusForbidden, http.StatusServiceUnavailable},
	}
}

// Handle streams Watchtower events to the client using Server-Sent Events.
//
// Returns:
//   - fiber.Handler: The registered route handler for SSE streaming.
func (h *Handler) Handle() fiber.Handler {
	return func(c fiber.Ctx) error {
		if !h.checkOrigin(c) {
			return fiber.ErrForbidden
		}

		logSubscriberConnected(h.log, c)

		subCh, done, err := h.subscribe()
		if err != nil {
			return err
		}

		return h.serveStream(c, subCh, done)
	}
}

// checkOrigin rejects the request when the Origin header is present but not
// permitted.
//
// Parameters:
//   - c: The Fiber request context.
//
// Returns:
//   - bool: True when the origin is permitted and the request should proceed.
func (h *Handler) checkOrigin(c fiber.Ctx) bool {
	origin := c.Get("Origin")
	if origin == "" {
		return true
	}

	host := c.Host()
	if isOriginAllowed(origin, host, h.AllowedOrigins) {
		return true
	}

	h.log.Warn().
		Str("origin", origin).
		Str("host", host).
		Str("ip", c.IP()).
		Str("notify", "no").
		Msg("Rejected SSE connection from disallowed origin")

	return false
}

// logSubscriberConnected logs a successful SSE subscriber connection.
//
// Parameters:
//   - c: The Fiber request context.
func logSubscriberConnected(log *zerolog.Logger, c fiber.Ctx) {
	log.Info().
		Str("method", c.Method()).
		Str("path", c.Path()).
		Str("ip", c.IP()).
		Str("notify", "no").
		Msg("New SSE subscriber connected")
}

// subscribe allocates broadcaster subscription resources.
//
// Returns:
//   - <-chan Event: The event channel for receiving SSE events, or nil on failure.
//   - <-chan struct{}: The done channel closed when the subscriber is unsubscribed.
//   - error: Non-nil when the broadcaster is nil or the subscriber cap is reached.
func (h *Handler) subscribe() (<-chan observabilityEvents.Event, <-chan struct{}, error) {
	if h.Broadcaster == nil {
		return nil, nil, fiber.ErrServiceUnavailable
	}

	subCh, done := h.Broadcaster.SubscribeWithDone()
	if subCh == nil {
		return nil, nil, fiber.ErrServiceUnavailable
	}

	return subCh, done, nil
}

// serveStream runs the SSE middleware with the stream dispatch loop for a
// single subscriber.
//
// Parameters:
//   - c: The Fiber request context.
//   - subCh: The event channel for receiving SSE events.
//   - done: The done channel closed when the subscriber is unsubscribed.
//
// Returns:
//   - error: Non-nil if the SSE middleware fails to start or the stream errors.
func (h *Handler) serveStream(c fiber.Ctx, subCh <-chan observabilityEvents.Event, done <-chan struct{}) error {
	// The app closes this channel when its shutdown begins, which is also when
	// the middleware ends the stream.
	shutdown := c.App().ShutdownSignal()
	conn := c.RequestCtx().Conn()

	return sse.New(sse.Config{
		Retry:        sseRetryInterval,
		WriteTimeout: h.writeTimeout,
		OnClose: func(_ fiber.Ctx, _ error) {
			h.Broadcaster.Unsubscribe(subCh)
		},
		// A stream that never starts, such as the answer to a HEAD request,
		// skips Handler and OnClose.
		OnDiscard: func(_ fiber.Ctx) {
			h.Broadcaster.Unsubscribe(subCh)
		},
		Handler: func(c fiber.Ctx, stream *sse.Stream) error {
			// A stream that starts during a shutdown has already ended here,
			// before the server has sent its opening bytes, so closing the
			// connection would cut them.
			select {
			case <-stream.Done():
			default:
				go closeOnShutdown(conn, shutdown, stream.Done())
			}

			return h.dispatchEvents(stream, subCh, done)
		},
	})(c)
}

// dispatchEvents writes each event from the subscriber channel to the SSE
// stream until the subscription or the stream ends.
//
// Parameters:
//   - stream: The SSE stream for writing events.
//   - subCh: The event channel for receiving SSE events.
//   - done: The done channel closed when the subscriber is unsubscribed.
//
// Returns:
//   - error: Non-nil if a stream write fails or the stream ends. Nil when the
//     subscription ends.
func (h *Handler) dispatchEvents(stream *sse.Stream, subCh <-chan observabilityEvents.Event, done <-chan struct{}) error {
	for {
		select {
		case event, ok := <-subCh:
			if !ok {
				return nil
			}

			data, err := json.Marshal(event)
			if err != nil {
				h.log.Warn().
					Err(err).
					Str("notify", "no").
					Msg("Failed to marshal event")

				continue
			}

			err = stream.Event(sse.Event{
				Name: event.Type,
				Data: string(data),
			})
			if err != nil {
				return fmt.Errorf("failed to send SSE event: %w", err)
			}
		case <-done:
			return nil
		case <-stream.Done():
			return fmt.Errorf("stream error: %w", stream.Err())
		}
	}
}

// closeOnShutdown closes conn when the app starts shutting down.
//
// A write to a client that has stopped reading would otherwise block for up to
// 30 seconds, holding the shutdown open past its grace period. A write deadline
// would not end it, since the middleware sets a new one before each write.
//
// Parameters:
//   - conn: The stream's connection.
//   - shutdown: The channel the app closes when its shutdown begins.
//   - streamDone: The channel the stream closes when it ends.
func closeOnShutdown(conn net.Conn, shutdown, streamDone <-chan struct{}) {
	select {
	case <-shutdown:
	case <-streamDone:
	}

	// A shutdown also ends the stream, so the first select can find both
	// channels closed and pick the stream's. Check the shutdown again whichever
	// one it picked.
	select {
	case <-shutdown:
		_ = conn.Close()
	default:
	}
}

// isOriginAllowed reports whether origin is allowed for the SSE endpoint.
//
// Same-origin (with/without scheme), "null", and origins in allowedOrigins (or "*")
// are permitted.
//
// Parameters:
//   - origin: The Origin header value.
//   - host: The request host (from c.Host()).
//   - allowedOrigins: CORS allowed origins from config.
//
// Returns:
//   - bool: True if the origin is allowed.
func isOriginAllowed(origin, host string, allowedOrigins []string) bool {
	if origin == "" || origin == "null" {
		return true
	}

	originURL, err := url.Parse(origin)
	if err == nil && originURL.Host == host {
		return true
	}

	// Fallback for origins that url.Parse handles incorrectly (e.g. bare
	// host:port without a scheme).
	if origin == host ||
		origin == "http://"+host ||
		origin == "https://"+host {
		return true
	}

	for _, allowed := range allowedOrigins {
		if allowed == "*" || allowed == origin {
			return true
		}
	}

	return false
}
