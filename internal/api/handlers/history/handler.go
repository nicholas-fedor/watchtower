package history

import (
	"context"
	"net/http"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/rs/zerolog"

	"github.com/nicholas-fedor/watchtower/internal/observability/metrics"
)

// Handler serves the /v1/history endpoint.
type Handler struct {
	log *zerolog.Logger

	getHist func(*time.Time, *time.Time, int) []metrics.HistoryEntry

	Path string
}

// Input holds the query parameters of a history request.
type Input struct {
	Since time.Time `doc:"Include entries at or after this RFC 3339 timestamp."                      query:"since"`
	Until time.Time `doc:"Include entries at or before this RFC 3339 timestamp."                     query:"until"`
	Limit int       `doc:"Maximum number of entries to return, the most recent ones. 0 returns all." query:"limit" minimum:"0"`
}

// Resolve rejects a since or until parameter that is given without a value.
//
// Huma reads an empty value as a parameter that was left out, which would
// answer a mistyped request with the whole history.
//
// Parameters:
//   - ctx: The request.
//
// Returns:
//   - []error: One error for each time parameter that has no value.
func (input *Input) Resolve(ctx huma.Context) []error {
	requestURL := ctx.URL()
	query := requestURL.Query()

	var errs []error

	for _, name := range []string{"since", "until"} {
		if values, given := query[name]; given && values[0] == "" {
			errs = append(errs, &huma.ErrorDetail{Message: "empty value", Location: "query." + name, Value: ""})
		}
	}

	return errs
}

// Output is the response of a history request.
type Output struct {
	Body HistoryResponse
}

// HistoryResponse is the body of a history response.
type HistoryResponse struct {
	Timestamp  string                 `doc:"When the response was generated." format:"date-time" json:"timestamp"`
	APIVersion string                 `doc:"Version of the HTTP API."                            json:"api_version"`
	Entries    []metrics.HistoryEntry `doc:"Scan results, oldest first."                         json:"entries"`
	Count      int                    `doc:"Number of entries returned."                         json:"count"`
}

// New creates a new history handler backed by the given function.
//
// Parameters:
//   - getHist: Function that returns scan history entries, optionally filtered
//     by time range and limited to N entries.
func New(log *zerolog.Logger, getHist func(*time.Time, *time.Time, int) []metrics.HistoryEntry) *Handler {
	if log == nil {
		nop := zerolog.Nop()
		log = &nop
	}

	return &Handler{
		log:     log,
		Path:    "/v1/history",
		getHist: getHist,
	}
}

// Operation describes the history endpoint for the OpenAPI document.
//
// Returns:
//   - huma.Operation: The operation that Handle serves.
func (h *Handler) Operation() huma.Operation {
	return huma.Operation{
		OperationID: "get-history",
		Method:      http.MethodGet,
		Path:        h.Path,
		Summary:     "Scan history",
		Description: "Returns historical scan results from the in-memory ring buffer (up to 500 entries). " +
			"Each entry has the scan's counts and the containers it updated, restarted, or failed to update. " +
			"Optionally filter by time range and limit the number of results.",
		Tags:   []string{"history"},
		Errors: []int{http.StatusBadRequest},
	}
}

// Handle returns the scan history, optionally filtered by time range and
// limited to the most recent entries.
//
// Parameters:
//   - input: The request's query parameters.
//
// Returns:
//   - *Output: The history entries with their count.
//   - error: A 400 error when since is after until.
func (h *Handler) Handle(_ context.Context, input *Input) (*Output, error) {
	h.log.Debug().
		Str("method", http.MethodGet).
		Str("path", h.Path).
		Str("notify", "no").
		Msg("Received HTTP API history request")

	var since, until *time.Time

	if !input.Since.IsZero() {
		since = &input.Since
	}

	if !input.Until.IsZero() {
		until = &input.Until
	}

	if since != nil && until != nil && since.After(*until) {
		return nil, huma.Error400BadRequest("invalid time range: 'since' must not be after 'until'")
	}

	entries := h.getHist(since, until, input.Limit)

	return &Output{
		Body: HistoryResponse{
			Entries:    entries,
			Count:      len(entries),
			Timestamp:  time.Now().UTC().Format(time.RFC3339),
			APIVersion: "v1",
		},
	}, nil
}
