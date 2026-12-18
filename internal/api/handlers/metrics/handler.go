package metrics

import (
	"context"
	"net/http"
	"strconv"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/middleware/adaptor"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/rs/zerolog"

	"github.com/nicholas-fedor/watchtower/internal/observability/metrics"
)

// Handler serves the /v1/metrics endpoint.
type Handler struct {
	log *zerolog.Logger

	Path string
}

// New creates a new metrics Handler backed by the default Prometheus registry.
//
// It initializes the default Watchtower metrics instance (registering gauges
// and counters with prometheus.DefaultRegisterer).
func New(log *zerolog.Logger) *Handler {
	if log == nil {
		nop := zerolog.Nop()
		log = &nop
	}

	metrics.Default()

	return &Handler{
		log:  log,
		Path: "/v1/metrics",
	}
}

// Operation describes the Prometheus metrics endpoint for the OpenAPI
// document.
//
// Returns:
//   - huma.Operation: The operation that Handle serves.
func (h *Handler) Operation() huma.Operation {
	return huma.Operation{
		OperationID: "get-metrics",
		Method:      http.MethodGet,
		Path:        h.Path,
		Summary:     "Prometheus metrics",
		Description: "Returns Watchtower scan metrics in Prometheus exposition format.",
		Tags:        []string{"metrics"},
		Responses: map[string]*huma.Response{
			strconv.Itoa(http.StatusOK): {
				Description: "Metrics in Prometheus exposition format",
				Content: map[string]*huma.MediaType{
					"text/plain": {Schema: &huma.Schema{Type: huma.TypeString}},
				},
			},
		},
	}
}

// Handle serves Prometheus exposition format metrics.
func (h *Handler) Handle(c fiber.Ctx) error {
	return adaptor.HTTPHandler(promhttp.Handler())(c)
}

// StatusHandler serves the /v1/status endpoint.
type StatusHandler struct {
	log *zerolog.Logger

	getLast func() *metrics.HistoryEntry

	Path string
}

// StatusOutput is the response of a status request.
type StatusOutput struct {
	Body   *StatusResponse
	Status int
}

// StatusResponse is the body of a status response.
type StatusResponse struct {
	Timestamp  string             `doc:"When the last scan was recorded." format:"date-time" json:"timestamp"`
	APIVersion string             `doc:"Version of the HTTP API."                            json:"api_version"`
	Summary    metrics.ScanCounts `doc:"Counts of the last scan."                            json:"summary"`
}

// NewStatusHandler creates a new status handler that returns the last scan
// results as JSON.
//
// Parameters:
//   - getLast: Function that returns the last scan's history entry, or nil if
//     no scan has completed.
func NewStatusHandler(log *zerolog.Logger, getLast func() *metrics.HistoryEntry) *StatusHandler {
	if log == nil {
		nop := zerolog.Nop()
		log = &nop
	}

	return &StatusHandler{
		log:     log,
		Path:    "/v1/status",
		getLast: getLast,
	}
}

// Operation describes the status endpoint for the OpenAPI document.
//
// Returns:
//   - huma.Operation: The operation that Handle serves.
func (h *StatusHandler) Operation() huma.Operation {
	return huma.Operation{
		OperationID: "get-status",
		Method:      http.MethodGet,
		Path:        h.Path,
		Summary:     "Last scan status",
		Description: "Returns the summary of the most recent Watchtower scan, " +
			"with its counts of scanned, updated, failed, restarted, skipped, and stale containers.",
		Tags: []string{"metrics"},
		Responses: map[string]*huma.Response{
			strconv.Itoa(http.StatusNoContent): {Description: "No scan has completed yet"},
		},
	}
}

// Handle returns the summary of the last scan.
//
// Returns:
//   - *StatusOutput: The last scan's counts, or a 204 status without a body
//     before the first scan completes.
//   - error: Always nil.
func (h *StatusHandler) Handle(_ context.Context, _ *struct{}) (*StatusOutput, error) {
	h.log.Debug().
		Str("method", http.MethodGet).
		Str("path", h.Path).
		Str("notify", "no").
		Msg("Received HTTP API status request")

	last := h.getLast()
	if last == nil {
		return &StatusOutput{Status: http.StatusNoContent}, nil
	}

	return &StatusOutput{
		Status: http.StatusOK,
		Body: &StatusResponse{
			Summary:    last.ScanCounts,
			Timestamp:  last.Timestamp.UTC().Format(time.RFC3339),
			APIVersion: "v1",
		},
	}, nil
}
