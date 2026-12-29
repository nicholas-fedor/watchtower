package routes

import (
	"net/http"
	"reflect"
	"strconv"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/gofiber/fiber/v3"
)

// Names of the security schemes in the OpenAPI document.
const (
	// apiTokenScheme is the HTTP API token, sent as a bearer token.
	apiTokenScheme = "BearerAuth"
	// eventsTokenScheme is the events token, sent as a bearer token.
	eventsTokenScheme = "EventsToken"
)

// init makes Huma answer a request that fails validation with 400.
//
// Huma answers such a request with 422 by default. The HTTP API documents 400
// for an invalid parameter.
func init() {
	newError := huma.NewError

	huma.NewError = func(status int, msg string, errs ...error) huma.StatusError {
		if status == http.StatusUnprocessableEntity {
			status = http.StatusBadRequest
		}

		return newError(status, msg, errs...)
	}
}

// newAPI creates the Huma API that describes the HTTP API and serves its JSON
// endpoints on the Fiber application.
//
// The Swagger route serves the API's OpenAPI document when that route is
// enabled. The API has no route of its own for it.
//
// Parameters:
//   - app: Fiber application the operations are registered on.
//
// Returns:
//   - huma.API: The API to register operations on.
func newAPI(app *fiber.App) huma.API {
	config := huma.DefaultConfig("Watchtower HTTP API", "1.0")

	// The default hook adds a $schema field and a Link header to each response.
	config.CreateHooks = nil
	config.OpenAPIPath = ""
	config.DocsPath = ""
	config.SchemasPath = ""

	config.Info.Description = "Watchtower HTTP API for container update management, metrics, and health probes."
	config.Info.Contact = &huma.Contact{
		Name: "Nicholas Fedor",
		URL:  "https://github.com/nicholas-fedor/watchtower",
	}
	config.Info.License = &huma.License{
		Name: "Apache-2.0",
		URL:  "https://www.apache.org/licenses/LICENSE-2.0",
	}

	config.Components.SecuritySchemes = map[string]*huma.SecurityScheme{
		apiTokenScheme: {
			Type:        "http",
			Scheme:      "bearer",
			Description: "The HTTP API token, set with the http-api-token configuration option.",
		},
		eventsTokenScheme: {
			Type:        "http",
			Scheme:      "bearer",
			Description: "The events token, set with the http-api-events-token configuration option.",
		},
	}

	config.Tags = []*huma.Tag{
		{Name: "health", Description: "Standardized liveness, readiness, and startup probes"},
		{Name: "update", Description: "Trigger and manage container image updates"},
		{Name: "metrics", Description: "Prometheus metrics and scan status"},
		{Name: "containers", Description: "Watched container image identity and update availability"},
		{Name: "check", Description: "Check for available container updates without applying them"},
		{Name: "history", Description: "Historical scan results from the in-memory ring buffer"},
		{Name: "images", Description: "Tracked images with digests and container counts"},
		{Name: "config", Description: "Active Watchtower configuration settings"},
		{Name: "events", Description: "Real-time operational events via Server-Sent Events"},
	}

	config.OnAddOperation = append(config.OnAddOperation, documentBadRequest, documentRateLimit)

	return huma.NewAPI(config, &fiberAdapter{app: app})
}

// documentBadRequest documents an operation's validation failures as 400,
// the status they are answered with.
//
// Huma documents them as 422 on every operation that takes parameters.
//
// Parameters:
//   - operation: The operation being added to the document.
func documentBadRequest(_ *huma.OpenAPI, operation *huma.Operation) {
	unprocessable := strconv.Itoa(http.StatusUnprocessableEntity)

	response, documented := operation.Responses[unprocessable]
	if !documented {
		return
	}

	delete(operation.Responses, unprocessable)

	response.Description = http.StatusText(http.StatusBadRequest)
	operation.Responses[strconv.Itoa(http.StatusBadRequest)] = response
}

// documentRateLimit documents on every operation the 429 that answers a
// client over the rate limit, with its Retry-After header.
//
// The update endpoint lists a 429 of its own, which sends the same header.
// Huma has no place for a header in the errors an operation lists.
//
// Parameters:
//   - document: The document the operation is being added to.
//   - operation: The operation being added to the document.
func documentRateLimit(document *huma.OpenAPI, operation *huma.Operation) {
	tooMany := strconv.Itoa(http.StatusTooManyRequests)

	response, documented := operation.Responses[tooMany]
	if !documented {
		response = problemResponse(document.Components.Schemas, http.StatusTooManyRequests)

		if operation.Responses == nil {
			operation.Responses = map[string]*huma.Response{}
		}

		operation.Responses[tooMany] = response
	}

	if response.Headers == nil {
		response.Headers = map[string]*huma.Header{}
	}

	response.Headers[fiber.HeaderRetryAfter] = &huma.Header{
		Description: "Seconds to wait before sending the request again.",
		Schema:      &huma.Schema{Type: huma.TypeInteger},
	}
}

// problemResponse describes an error response with a problem details body, as
// Huma describes the errors of the operations it serves.
//
// Parameters:
//   - schemas: Registry of the document's schemas.
//   - status: The response's status code.
//
// Returns:
//   - *huma.Response: The response, described by the status code's text.
func problemResponse(schemas huma.Registry, status int) *huma.Response {
	problem := huma.NewError(0, "")

	contentType := "application/json"
	if filter, ok := problem.(huma.ContentTypeFilter); ok {
		contentType = filter.ContentType(contentType)
	}

	return &huma.Response{
		Description: http.StatusText(status),
		Content: map[string]*huma.MediaType{
			contentType: {Schema: schemas.Schema(reflect.TypeOf(problem).Elem(), true, "Error")},
		},
	}
}

// requireToken returns an operation that requires a token and documents the
// 401 that the token's middleware answers without one.
//
// Parameters:
//   - op: The operation as its handler describes it.
//   - scheme: Name of the token's security scheme in the document.
//
// Returns:
//   - huma.Operation: The operation with its security requirement.
func requireToken(op huma.Operation, scheme string) huma.Operation {
	op.Security = []map[string][]string{{scheme: {}}}
	op.Errors = append(op.Errors, http.StatusUnauthorized)

	return op
}

// secured returns an operation that requires the HTTP API token and stops its
// handler after a time limit.
//
// The operation runs the authentication and timeout middleware before its
// handler and documents the 503 of a handler that runs past the limit. For a
// POST operation it also documents the 403 of a cross-origin request with the
// token in a cookie.
//
// Parameters:
//   - operation: The operation as its handler describes it.
//   - auth: Middleware that checks the HTTP API token.
//   - limit: How long the handler may run.
//
// Returns:
//   - huma.Operation: The operation to register.
func secured(operation huma.Operation, auth fiber.Handler, limit time.Duration) huma.Operation {
	operation = requireToken(operation, apiTokenScheme)
	operation.Errors = append(operation.Errors, http.StatusServiceUnavailable)

	if operation.Method == http.MethodPost {
		operation.Errors = append(operation.Errors, http.StatusForbidden)
	}

	operation.Metadata = map[string]any{middlewareKey: []fiber.Handler{auth, TimeoutMiddleware(limit)}}

	return operation
}

// describe adds operations that Fiber handlers serve to the OpenAPI document.
//
// Each status in an operation's errors is documented as a problem details
// response, as Huma documents the errors of the operations it serves.
//
// Parameters:
//   - api: The API whose document gains the operations.
//   - ops: The operations as their handlers describe them.
func describe(api huma.API, ops ...huma.Operation) {
	for i := range ops {
		operation := &ops[i]

		if operation.Responses == nil {
			operation.Responses = map[string]*huma.Response{}
		}

		for _, status := range operation.Errors {
			operation.Responses[strconv.Itoa(status)] = problemResponse(api.OpenAPI().Components.Schemas, status)
		}

		api.OpenAPI().AddOperation(operation)
	}
}
