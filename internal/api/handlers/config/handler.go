package config

import (
	"context"
	"net/http"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/rs/zerolog"
)

// ConfigData represents the active Watchtower configuration exposed via the API.
type ConfigData struct {
	// FilterDesc is a human-readable description of the applied filter.
	FilterDesc string `json:"filter_desc"`
	// Scope is the monitoring scope.
	Scope string `json:"scope"`
	// MonitorOnly indicates whether Watchtower is in monitor-only mode.
	MonitorOnly bool `json:"monitor_only"`
	// Cleanup indicates whether the cleanup configuration option is on.
	Cleanup bool `json:"cleanup"`
	// NoPull indicates whether image pulling is disabled.
	NoPull bool `json:"no_pull"`
	// NoRestart indicates whether container restarting is disabled.
	NoRestart bool `json:"no_restart"`
	// RollingRestart indicates whether containers are restarted one at a time.
	RollingRestart bool `json:"rolling_restart"`
	// IncludeStopped indicates whether stopped containers are included.
	IncludeStopped bool `json:"include_stopped"`
	// IncludeRestarting indicates whether restarting containers are included.
	IncludeRestarting bool `json:"include_restarting"`
	// LifecycleHooks indicates whether lifecycle hooks are enabled.
	LifecycleHooks bool `json:"lifecycle_hooks"`
	// LabelEnable indicates whether label-based enabling is active.
	LabelEnable bool `json:"label_enable"`
	// GitEnable is the process-wide Git watcher default.
	GitEnable bool `json:"git_enable"`
}

// GetFunc returns the current configuration.
type GetFunc func(ctx context.Context) (ConfigData, error)

// Handler serves the /v1/config endpoint.
type Handler struct {
	log *zerolog.Logger

	getConfig GetFunc
	Path      string
}

// Output is the response of a config request.
type Output struct {
	Body ConfigResponse
}

// ConfigResponse is the body of a config response.
type ConfigResponse struct {
	Timestamp  string     `doc:"When the response was generated."   format:"date-time" json:"timestamp"`
	APIVersion string     `doc:"Version of the HTTP API."                              json:"api_version"`
	Config     ConfigData `doc:"The settings Watchtower runs with."                    json:"config"`
}

// New creates a new config handler backed by the given function.
//
// Parameters:
//   - getConfig: Function that returns the current Watchtower configuration.
func New(log *zerolog.Logger, getConfig GetFunc) *Handler {
	if log == nil {
		nop := zerolog.Nop()
		log = &nop
	}

	return &Handler{
		log:       log,
		getConfig: getConfig,
		Path:      "/v1/config",
	}
}

// Operation describes the config endpoint for the OpenAPI document.
//
// Returns:
//   - huma.Operation: The operation that Handle serves.
func (h *Handler) Operation() huma.Operation {
	return huma.Operation{
		OperationID: "get-config",
		Method:      http.MethodGet,
		Path:        h.Path,
		Summary:     "Active configuration",
		Description: "Returns the update and container selection settings that Watchtower runs with.",
		Tags:        []string{"config"},
		Errors:      []int{http.StatusInternalServerError},
	}
}

// Handle returns the current Watchtower configuration.
//
// Parameters:
//   - ctx: Context for reading the configuration.
//
// Returns:
//   - *Output: The configuration.
//   - error: A 500 error when the configuration cannot be read.
func (h *Handler) Handle(ctx context.Context, _ *struct{}) (*Output, error) {
	h.log.Debug().
		Str("method", http.MethodGet).
		Str("path", h.Path).
		Str("notify", "no").
		Msg("Received HTTP API config request")

	cfg, err := h.getConfig(ctx)
	if err != nil {
		h.log.Error().
			Err(err).
			Str("notify", "no").
			Msg("Failed to get config for API")

		return nil, huma.Error500InternalServerError("failed to get configuration")
	}

	return &Output{
		Body: ConfigResponse{
			Config:     cfg,
			Timestamp:  time.Now().UTC().Format(time.RFC3339),
			APIVersion: "v1",
		},
	}, nil
}
