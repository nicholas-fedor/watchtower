package health

import (
	"context"
	"net/http"
	"strconv"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/middleware/healthcheck"
)

const readinessProbeTimeout = 5 * time.Second

// Pinger checks that the Docker daemon answers.
type Pinger interface {
	// Ping returns an error when the daemon does not answer.
	Ping(ctx context.Context) error
}

// LivenessHandler serves the /livez endpoint.
type LivenessHandler struct {
	Path string
}

// NewLivenessHandler creates a new liveness handler.
func NewLivenessHandler() *LivenessHandler {
	return &LivenessHandler{
		Path: healthcheck.LivenessEndpoint,
	}
}

// Handle responds to liveness probe requests.
func (h *LivenessHandler) Handle(c fiber.Ctx) error {
	return healthcheck.New()(c)
}

// Operation describes the liveness probe for the OpenAPI document.
//
// Returns:
//   - huma.Operation: The operation that Handle serves.
func (h *LivenessHandler) Operation() huma.Operation {
	return probeOperation(
		"get-liveness",
		h.Path,
		"Liveness probe",
		"Returns 200 OK if the Watchtower HTTP server is running. "+
			"Used by orchestrators (e.g., Kubernetes) to determine if the process is alive.",
	)
}

// ReadinessHandler serves the /readyz endpoint.
type ReadinessHandler struct {
	Probe func(ctx context.Context) bool
	Path  string
}

// NewReadinessHandler creates a new readiness handler that checks Docker client
// connectivity via Ping.
//
// Parameters:
//   - client: Docker client for the readiness probe. May be nil, in which case
//     the readiness probe will report unhealthy.
func NewReadinessHandler(client Pinger) *ReadinessHandler {
	return &ReadinessHandler{
		Path: healthcheck.ReadinessEndpoint,
		Probe: func(ctx context.Context) bool {
			if client == nil {
				return false
			}

			probeCtx, cancel := context.WithTimeout(ctx, readinessProbeTimeout)
			defer cancel()

			return client.Ping(probeCtx) == nil
		},
	}
}

// Handle responds to readiness probe requests.
//
// traffic.
func (h *ReadinessHandler) Handle(c fiber.Ctx) error {
	return healthcheck.New(healthcheck.Config{
		Probe: func(c fiber.Ctx) bool {
			return h.Probe(c.Context())
		},
	})(c)
}

// Operation describes the readiness probe for the OpenAPI document.
//
// Returns:
//   - huma.Operation: The operation that Handle serves.
func (h *ReadinessHandler) Operation() huma.Operation {
	operation := probeOperation(
		"get-readiness",
		h.Path,
		"Readiness probe",
		"Returns 200 OK if the Watchtower HTTP server is running and the Docker client is connected and responsive. "+
			"Used by orchestrators to determine if the service is ready to accept traffic.",
	)
	operation.Responses[strconv.Itoa(http.StatusServiceUnavailable)] = &huma.Response{
		Description: "The Docker daemon did not answer",
		Content:     plainText(),
	}

	return operation
}

// StartupHandler serves the /startupz endpoint.
type StartupHandler struct {
	Path string
}

// NewStartupHandler creates a new startup handler.
func NewStartupHandler() *StartupHandler {
	return &StartupHandler{
		Path: healthcheck.StartupEndpoint,
	}
}

// Handle responds to startup probe requests.
func (h *StartupHandler) Handle(c fiber.Ctx) error {
	return healthcheck.New()(c)
}

// Operation describes the startup probe for the OpenAPI document.
//
// Returns:
//   - huma.Operation: The operation that Handle serves.
func (h *StartupHandler) Operation() huma.Operation {
	return probeOperation(
		"get-startup",
		h.Path,
		"Startup probe",
		"Returns 200 OK once the Watchtower HTTP server has started. "+
			"Used by orchestrators to determine if the application has finished initializing.",
	)
}

// probeOperation describes a health probe that answers 200 with plain text.
//
// Parameters:
//   - id: The operation's ID.
//   - path: The probe's path.
//   - summary: Short name of the probe.
//   - description: What the probe reports.
//
// Returns:
//   - huma.Operation: The probe's operation.
func probeOperation(id, path, summary, description string) huma.Operation {
	return huma.Operation{
		OperationID: id,
		Method:      http.MethodGet,
		Path:        path,
		Summary:     summary,
		Description: description,
		Tags:        []string{"health"},
		Responses: map[string]*huma.Response{
			strconv.Itoa(http.StatusOK): {Description: "OK", Content: plainText()},
		},
	}
}

// plainText describes a plain text response body.
//
// Returns:
//   - map[string]*huma.MediaType: The content of a text/plain response.
func plainText() map[string]*huma.MediaType {
	return map[string]*huma.MediaType{
		"text/plain": {Schema: &huma.Schema{Type: huma.TypeString}},
	}
}
