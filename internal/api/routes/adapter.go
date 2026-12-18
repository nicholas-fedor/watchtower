package routes

import (
	"bytes"
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/middleware/adaptor"
)

// fiberAdapter registers Huma operations on a Fiber application.
//
// Huma has a Fiber adapter of its own, but that package also imports Fiber
// v2. This adapter keeps Fiber v2 out of the build. It also runs the Fiber
// middleware of an operation, such as authentication, before the operation's
// handler.
type fiberAdapter struct {
	// app is the application the operations are registered on.
	app *fiber.App
}

// fiberContext is the request and response of one Huma operation call, backed
// by a Fiber context.
//
// Its request strings are copies. Fiber's own strings share a buffer that it
// reuses for the next request, while a handler may keep what Huma reads from
// the context after the request ends, as an asynchronous update keeps its
// filters.
type fiberContext struct {
	// op is the operation the request matched.
	op *huma.Operation
	// c is the Fiber context of the request.
	c fiber.Ctx
	// status is the response status set through Huma, or 0 before one is set.
	status int
}

// middlewareKey names the operation metadata entry that holds the Fiber
// middleware of an operation.
const middlewareKey = "fiber.middleware"

var (
	_ huma.Adapter = (*fiberAdapter)(nil)
	_ huma.Context = (*fiberContext)(nil)
)

// Handle registers an operation's handler on the Fiber application, after the
// Fiber middleware in the operation's metadata.
//
// The operation's path is registered as written, so it cannot have path
// parameters, which OpenAPI and Fiber write differently.
//
// Parameters:
//   - operation: The operation to register.
//   - handler: Huma's handler for the operation.
func (a *fiberAdapter) Handle(operation *huma.Operation, handler func(huma.Context)) {
	var middleware []fiber.Handler

	// A value of another type would register the route without its middleware,
	// such as authentication.
	if entry, set := operation.Metadata[middlewareKey]; set {
		middleware = entry.([]fiber.Handler) //nolint:forcetypeassert // A wrong type must stop the registration.
	}

	handlers := make([]any, 0, len(middleware)+1)
	for _, m := range middleware {
		handlers = append(handlers, m)
	}

	handlers = append(handlers, func(c fiber.Ctx) error {
		handler(&fiberContext{op: operation, c: c})

		return nil
	})

	a.app.Add([]string{operation.Method}, operation.Path, handlers[0], handlers[1:]...)
}

// ServeHTTP serves a net/http request through the Fiber application.
//
// Parameters:
//   - w: Receives the response.
//   - r: The request to serve.
func (a *fiberAdapter) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	adaptor.FiberApp(a.app)(w, r)
}

// Operation returns the operation the request matched.
//
// Returns:
//   - *huma.Operation: The matched operation.
func (c *fiberContext) Operation() *huma.Operation {
	return c.op
}

// Context returns the request's context, with the deadline of the route's
// timeout middleware when it has one.
//
// Returns:
//   - context.Context: The request's context.
func (c *fiberContext) Context() context.Context {
	return c.c.Context()
}

// TLS returns the TLS state of the request's connection.
//
// Returns:
//   - *tls.ConnectionState: The TLS state, or nil for a plain connection.
func (c *fiberContext) TLS() *tls.ConnectionState {
	return c.c.RequestCtx().TLSConnectionState()
}

// Version returns the HTTP protocol version of the request.
//
// Returns:
//   - huma.ProtoVersion: The version with its text form, such as HTTP/1.1.
func (c *fiberContext) Version() huma.ProtoVersion {
	return huma.ProtoVersion{
		Proto:      string(c.c.Request().Header.Protocol()),
		ProtoMajor: 1,
		ProtoMinor: 1,
	}
}

// Method returns the request's HTTP method.
//
// Returns:
//   - string: The method, such as GET.
func (c *fiberContext) Method() string {
	return c.c.Method()
}

// Host returns the request's host.
//
// Returns:
//   - string: The host, with its port when the request has one.
func (c *fiberContext) Host() string {
	return c.c.Host()
}

// RemoteAddr returns the address of the client's connection.
//
// Returns:
//   - string: The address as host and port.
func (c *fiberContext) RemoteAddr() string {
	return c.c.RequestCtx().RemoteAddr().String()
}

// URL returns the request's URL.
//
// Its query is rebuilt from the parameters as Fiber decoded them, so that Huma
// reads the same values from it as from Query. The standard library drops a
// parameter that it cannot decode, such as one with a stray percent sign,
// while Fiber keeps it as written.
//
// Returns:
//   - url.URL: The parsed request URI, or an empty URL when it does not parse.
func (c *fiberContext) URL() url.URL {
	parsed, err := url.Parse(strings.Clone(c.c.OriginalURL()))
	if err != nil {
		return url.URL{}
	}

	query := url.Values{}
	for name, value := range c.c.Request().URI().QueryArgs().All() {
		query.Add(string(name), string(value))
	}

	parsed.RawQuery = query.Encode()

	return *parsed
}

// Param returns a path parameter of the request.
//
// Parameters:
//   - name: Name of the path parameter.
//
// Returns:
//   - string: The parameter's value, or "" when the path has none by that name.
func (c *fiberContext) Param(name string) string {
	return strings.Clone(c.c.Params(name))
}

// Query returns a query parameter of the request.
//
// The value is the first one the request gives, as in Fiber's own lookup. A
// parameter that takes repeated values skips its empty values, because Huma
// reads an empty value as a parameter that the request left out and would
// drop the values after it.
//
// Parameters:
//   - name: Name of the query parameter.
//
// Returns:
//   - string: The parameter's value, or "" when the request has none.
func (c *fiberContext) Query(name string) string {
	repeated := slices.ContainsFunc(c.op.Parameters, func(param *huma.Param) bool {
		return param.In == "query" && param.Name == name && param.Explode != nil && *param.Explode
	})

	for _, value := range c.c.Request().URI().QueryArgs().PeekMulti(name) {
		if len(value) > 0 || !repeated {
			return string(value)
		}
	}

	return ""
}

// Header returns a header of the request.
//
// Parameters:
//   - name: Name of the header.
//
// Returns:
//   - string: The header's value, or "" when it is absent.
func (c *fiberContext) Header(name string) string {
	return strings.Clone(c.c.Get(name))
}

// EachHeader calls a function for each header line of the request.
//
// Parameters:
//   - cb: Called with the name and value of each header line.
func (c *fiberContext) EachHeader(cb func(name, value string)) {
	for name, value := range c.c.Request().Header.All() {
		cb(string(name), string(value))
	}
}

// BodyReader returns a reader over the request body.
//
// Returns:
//   - io.Reader: The body, which Fiber has already read in full.
func (c *fiberContext) BodyReader() io.Reader {
	return bytes.NewReader(c.c.Body())
}

// GetMultipartForm returns the request's multipart form.
//
// Returns:
//   - *multipart.Form: The parsed form.
//   - error: Non-nil when the body is not a multipart form.
func (c *fiberContext) GetMultipartForm() (*multipart.Form, error) {
	form, err := c.c.MultipartForm()
	if err != nil {
		return nil, fmt.Errorf("read multipart form: %w", err)
	}

	return form, nil
}

// SetReadDeadline sets the deadline for reading the request body.
//
// Parameters:
//   - deadline: When reads from the connection start to fail.
//
// Returns:
//   - error: Non-nil when the connection rejects the deadline.
func (c *fiberContext) SetReadDeadline(deadline time.Time) error {
	err := c.c.RequestCtx().Conn().SetReadDeadline(deadline)
	if err != nil {
		return fmt.Errorf("set read deadline: %w", err)
	}

	return nil
}

// SetStatus sets the response status.
//
// Huma sets the content type of a response before its status. A response
// that cannot have a body loses that content type here.
//
// Parameters:
//   - code: The HTTP status code.
func (c *fiberContext) SetStatus(code int) {
	c.status = code
	c.c.Status(code)

	if code == http.StatusNoContent || code == http.StatusNotModified {
		c.c.Response().Header.Del(fiber.HeaderContentType)
	}
}

// Status returns the response status set through SetStatus.
//
// Returns:
//   - int: The status code, or 0 when none was set.
func (c *fiberContext) Status() int {
	return c.status
}

// SetHeader sets a response header, replacing any value it has.
//
// Parameters:
//   - name: Name of the header.
//   - value: The header's value.
func (c *fiberContext) SetHeader(name, value string) {
	c.c.Set(name, value)
}

// AppendHeader adds a response header line without replacing the existing
// ones.
//
// Parameters:
//   - name: Name of the header.
//   - value: The value of the added line.
func (c *fiberContext) AppendHeader(name, value string) {
	c.c.Response().Header.Add(name, value)
}

// BodyWriter returns the writer of the response body.
//
// Returns:
//   - io.Writer: Appends to the response body.
func (c *fiberContext) BodyWriter() io.Writer {
	return c.c.Response().BodyWriter()
}
