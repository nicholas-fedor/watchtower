package containers

import (
	"context"
	"net/http"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/rs/zerolog"
)

// Handler serves the /v1/containers endpoint.
type Handler struct {
	log *zerolog.Logger

	list ListFunc
	Path string
}

// Input holds the query parameters of a containers request.
type Input struct {
	Name  string `doc:"Only the container with this exact name."             query:"name"`
	Image string `doc:"Only the containers with this exact image reference." query:"image"`
}

// Output is the response of a containers request.
type Output struct {
	Body ContainersResponse
}

// ContainersResponse is the body of a containers response.
type ContainersResponse struct {
	Timestamp  string            `doc:"When the response was generated." format:"date-time" json:"timestamp"`
	APIVersion string            `doc:"Version of the HTTP API."                            json:"api_version"`
	Containers []ContainerStatus `doc:"The watched containers."                             json:"containers"`
	Count      int               `doc:"Number of containers returned."                      json:"count"`
}

// New creates a new containers Handler backed by the given list function.
//
// Parameters:
//   - list: Function that returns the current status of all watched containers.
func New(log *zerolog.Logger, list ListFunc) *Handler {
	if log == nil {
		nop := zerolog.Nop()
		log = &nop
	}

	return &Handler{
		log:  log,
		list: list,
		Path: "/v1/containers",
	}
}

// Operation describes the containers endpoint for the OpenAPI document.
//
// Returns:
//   - huma.Operation: The operation that Handle serves.
func (h *Handler) Operation() huma.Operation {
	return huma.Operation{
		OperationID: "list-containers",
		Method:      http.MethodGet,
		Path:        h.Path,
		Summary:     "List watched containers",
		Description: "Returns the image identity of every container that Watchtower watches. " +
			"Optionally filter by container name or image reference.",
		Tags:   []string{"containers"},
		Errors: []int{http.StatusInternalServerError},
	}
}

// Handle returns the status of every watched container that matches the
// request's filters.
//
// Parameters:
//   - ctx: Context for the container listing.
//   - input: The request's query parameters.
//
// Returns:
//   - *Output: The matching containers with their count.
//   - error: A 500 error when the containers cannot be listed.
func (h *Handler) Handle(ctx context.Context, input *Input) (*Output, error) {
	h.log.Debug().
		Str("method", http.MethodGet).
		Str("path", h.Path).
		Str("notify", "no").
		Msg("Received HTTP API containers request")

	statuses, err := h.list(ctx)
	if err != nil {
		h.log.Error().
			Err(err).
			Str("notify", "no").
			Msg("Failed to list containers for API")

		return nil, huma.Error500InternalServerError("failed to list containers")
	}

	if input.Name != "" || input.Image != "" {
		statuses = filterStatuses(statuses, input.Name, input.Image)
	}

	return &Output{
		Body: ContainersResponse{
			Containers: statuses,
			Count:      len(statuses),
			Timestamp:  time.Now().UTC().Format(time.RFC3339),
			APIVersion: "v1",
		},
	}, nil
}
