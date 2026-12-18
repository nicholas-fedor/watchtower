package images

import (
	"context"
	"net/http"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/rs/zerolog"
)

// Handler serves the /v1/images endpoint.
type Handler struct {
	log *zerolog.Logger

	list ListFunc
	Path string
}

// Input holds the query parameters of an images request.
type Input struct {
	Name string `doc:"Only the image with this exact reference."                                                       query:"name"`
	ID   string `doc:"Only the image with this exact local image config ID, such as the image_id of another response." query:"id"`
}

// Output is the response of an images request.
type Output struct {
	Body ImagesResponse
}

// ImagesResponse is the body of an images response.
type ImagesResponse struct {
	Timestamp  string        `doc:"When the response was generated."      format:"date-time" json:"timestamp"`
	APIVersion string        `doc:"Version of the HTTP API."                                 json:"api_version"`
	Images     []ImageStatus `doc:"The images of the watched containers."                    json:"images"`
	Count      int           `doc:"Number of images returned."                               json:"count"`
}

// New creates a new images handler backed by the given list function.
//
// Parameters:
//   - list: Function that returns the current status of all tracked images.
func New(log *zerolog.Logger, list ListFunc) *Handler {
	if log == nil {
		nop := zerolog.Nop()
		log = &nop
	}

	return &Handler{
		log:  log,
		list: list,
		Path: "/v1/images",
	}
}

// Operation describes the images endpoint for the OpenAPI document.
//
// Returns:
//   - huma.Operation: The operation that Handle serves.
func (h *Handler) Operation() huma.Operation {
	return huma.Operation{
		OperationID: "list-images",
		Method:      http.MethodGet,
		Path:        h.Path,
		Summary:     "List tracked images",
		Description: "Returns the images that watched containers run, each with its digest and the number of containers that use it. " +
			"Optionally filter by image reference or image ID.",
		Tags:   []string{"images"},
		Errors: []int{http.StatusInternalServerError},
	}
}

// Handle returns the status of every tracked image that matches the request's
// filters.
//
// Parameters:
//   - ctx: Context for the container listing.
//   - input: The request's query parameters.
//
// Returns:
//   - *Output: The matching images with their count.
//   - error: A 500 error when the images cannot be listed.
func (h *Handler) Handle(ctx context.Context, input *Input) (*Output, error) {
	h.log.Debug().
		Str("method", http.MethodGet).
		Str("path", h.Path).
		Str("notify", "no").
		Msg("Received HTTP API images request")

	statuses, err := h.list(ctx)
	if err != nil {
		h.log.Error().
			Err(err).
			Str("notify", "no").
			Msg("Failed to list images for API")

		return nil, huma.Error500InternalServerError("failed to list images")
	}

	if input.Name != "" || input.ID != "" {
		statuses = filterImages(statuses, input.Name, input.ID)
	}

	return &Output{
		Body: ImagesResponse{
			Images:     statuses,
			Count:      len(statuses),
			Timestamp:  time.Now().UTC().Format(time.RFC3339),
			APIVersion: "v1",
		},
	}, nil
}
