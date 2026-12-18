package details

import (
	"context"
	"net/http"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/rs/zerolog"

	"github.com/nicholas-fedor/watchtower/internal/container"
	"github.com/nicholas-fedor/watchtower/internal/container/filters"
	containerImage "github.com/nicholas-fedor/watchtower/internal/container/image"
	updateParams "github.com/nicholas-fedor/watchtower/internal/update/params"
)

// ContainerLister lists the containers the handler reports on.
type ContainerLister interface {
	// ListContainers returns the containers that pass every filter.
	ListContainers(ctx context.Context, filter ...filters.Filter) ([]*container.Container, error)
}

// ContainerDetails holds detailed information about a single watched container.
type ContainerDetails struct {
	// Name is the container name.
	Name string `json:"name"`
	// Image is the image reference with tag.
	Image string `json:"image"`
	// ImageID is the local image config ID (sha256:...).
	ImageID string `json:"image_id"`
	// Digest is the registry manifest digest (sha256:...).
	Digest string `json:"digest"`
	// Scope is the monitoring scope of the container.
	Scope string `json:"scope"`
	// Running indicates whether the container is currently running.
	Running bool `json:"running"`
	// Watchtower indicates whether this is the Watchtower container itself.
	Watchtower bool `json:"watchtower"`
	// MonitorOnly indicates whether the container is in monitor-only mode.
	MonitorOnly bool `json:"monitor_only"`
	// NoPull indicates whether image pulling is disabled for this container.
	NoPull bool `json:"no_pull"`
	// Enabled indicates whether the container is enabled for watching.
	Enabled bool `json:"enabled"`
	// Stale indicates whether the container's image is outdated.
	Stale bool `json:"stale"`
}

// GetFunc returns detailed container status for all watched containers.
type GetFunc func(ctx context.Context, name, image string) ([]ContainerDetails, error)

// Handler serves the /v1/containers/details endpoint.
type Handler struct {
	log *zerolog.Logger

	getDetails GetFunc
	Path       string
}

// Input holds the query parameters of a container details request.
type Input struct {
	Name  string `doc:"Only the container with this exact name."             query:"name"`
	Image string `doc:"Only the containers with this exact image reference." query:"image"`
}

// Output is the response of a container details request.
type Output struct {
	Body ContainerDetailsResponse
}

// ContainerDetailsResponse is the body of a container details response.
type ContainerDetailsResponse struct {
	Timestamp  string             `doc:"When the response was generated." format:"date-time" json:"timestamp"`
	APIVersion string             `doc:"Version of the HTTP API."                            json:"api_version"`
	Containers []ContainerDetails `doc:"The watched containers."                             json:"containers"`
	Count      int                `doc:"Number of containers returned."                      json:"count"`
}

// New creates a new container details handler backed by the given function.
//
// Parameters:
//   - getDetails: Function that returns detailed container information.
func New(log *zerolog.Logger, getDetails GetFunc) *Handler {
	if log == nil {
		nop := zerolog.Nop()
		log = &nop
	}

	return &Handler{
		log:        log,
		getDetails: getDetails,
		Path:       "/v1/containers/details",
	}
}

// Operation describes the container details endpoint for the OpenAPI
// document.
//
// Returns:
//   - huma.Operation: The operation that Handle serves.
func (h *Handler) Operation() huma.Operation {
	return huma.Operation{
		OperationID: "list-container-details",
		Method:      http.MethodGet,
		Path:        h.Path,
		Summary:     "List watched containers in detail",
		Description: "Returns every watched container with its image identity and the settings that apply to it. " +
			"Optionally filter by container name or image reference.",
		Tags:   []string{"containers"},
		Errors: []int{http.StatusInternalServerError},
	}
}

// Handle returns the details of every watched container that matches the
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
		Msg("Received HTTP API container details request")

	details, err := h.getDetails(ctx, input.Name, input.Image)
	if err != nil {
		h.log.Error().
			Err(err).
			Str("notify", "no").
			Msg("Failed to get container details for API")

		return nil, huma.Error500InternalServerError("failed to get container details")
	}

	return &Output{
		Body: ContainerDetailsResponse{
			Containers: details,
			Count:      len(details),
			Timestamp:  time.Now().UTC().Format(time.RFC3339),
			APIVersion: "v1",
		},
	}, nil
}

// GetContainerDetails fetches detailed information for all watched containers,
// optionally filtered by container name or image name.
//
// Parameters:
//   - ctx: Context for the Docker API call.
//   - client: Docker client.
//   - filter: Container filter function.
//   - nameFilter: Exact container name to filter by, or empty for no filter.
//   - imageFilter: Exact image name to filter by, or empty for no filter.
//   - params: Update parameters for computing per-container effective flags.
//
// Returns:
//   - []ContainerDetails: Detailed information for each matching container.
//   - error: Non-nil if listing containers fails.
func GetContainerDetails(
	ctx context.Context,
	client ContainerLister,
	filter filters.Filter,
	nameFilter,
	imageFilter string,
	params updateParams.Params,
) ([]ContainerDetails, error) {
	var list []*container.Container

	var err error

	if filter != nil {
		list, err = client.ListContainers(ctx, filter)
	} else {
		list, err = client.ListContainers(ctx)
	}

	if err != nil {
		return nil, err //nolint:wrapcheck // The client's error already names the failed listing.
	}

	details := make([]ContainerDetails, 0, len(list))

	for _, c := range list {
		if nameFilter != "" && c.Name() != nameFilter {
			continue
		}

		if imageFilter != "" && c.ImageName() != imageFilter {
			continue
		}

		rawEnabled, hasLabel := c.Enabled()

		var enabled bool
		if !hasLabel {
			enabled = !params.LabelEnable
		} else {
			enabled = rawEnabled
		}

		scope, _ := c.Scope()

		details = append(details, ContainerDetails{
			Name:        c.Name(),
			Image:       c.ImageName(),
			ImageID:     string(c.ImageID()),
			Digest:      containerImage.LocalDigest(c),
			Running:     c.IsRunning(),
			Watchtower:  c.IsWatchtower(),
			MonitorOnly: c.IsMonitorOnly(params.Policy),
			NoPull:      c.IsNoPull(params.Policy),
			Enabled:     enabled,
			Stale:       c.IsStale(),
			Scope:       scope,
		})
	}

	return details, nil
}
