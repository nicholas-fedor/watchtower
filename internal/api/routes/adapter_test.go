package routes

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
	"unsafe"

	"github.com/danielgtaylor/huma/v2"
	"github.com/gofiber/fiber/v3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// sharesMemory reports whether a string's bytes lie inside a buffer.
//
// Parameters:
//   - buffer: The buffer, judged by its whole capacity.
//   - text: The string to locate.
//
// Returns:
//   - bool: True when text points into buffer.
func sharesMemory(buffer []byte, text string) bool {
	if cap(buffer) == 0 || text == "" {
		return false
	}

	start := uintptr(unsafe.Pointer(unsafe.SliceData(buffer)))
	data := uintptr(unsafe.Pointer(unsafe.StringData(text)))

	return data >= start && data < start+uintptr(cap(buffer))
}

// TestFiberContext_copiesRequestStrings verifies that the values Huma reads
// into a handler's input are copies. Fiber's own strings point into buffers it
// reuses for the next request, which would change a value that a handler
// keeps, such as the filters of an asynchronous update.
func TestFiberContext_copiesRequestStrings(t *testing.T) {
	type input struct {
		Name  string   `query:"name"`
		Trace string   `header:"X-Trace"`
		Image []string `query:"image,explode"`
	}

	app := testApp()
	api := newAPI(app)

	// The request's buffers, as Fiber holds them while the handler runs.
	var buffers [][]byte

	captureBuffers := func(c fiber.Ctx) error {
		buffers = append(buffers,
			c.Request().Header.RequestURI(),
			c.Request().URI().QueryArgs().Peek("name"),
			c.Request().Header.Peek("X-Trace"),
		)

		return c.Next()
	}

	var kept []string

	huma.Register(api, huma.Operation{
		Method:   http.MethodGet,
		Path:     "/probe",
		Metadata: map[string]any{middlewareKey: []fiber.Handler{captureBuffers}},
	}, func(_ context.Context, in *input) (*struct{}, error) {
		kept = append(kept, in.Name, in.Trace)
		kept = append(kept, in.Image...)

		return &struct{}{}, nil
	})

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/probe?name=web&image=nginx&image=redis", nil)
	req.Header.Set("X-Trace", "trace-1")

	resp, err := app.Test(req)
	require.NoError(t, err)

	defer resp.Body.Close()

	require.Equal(t, []string{"web", "trace-1", "nginx", "redis"}, kept)
	require.Len(t, buffers, 3)

	for _, value := range kept {
		for _, buffer := range buffers {
			assert.False(t, sharesMemory(buffer, value), "%q points into a request buffer", value)
		}
	}
}

// TestFiberContext_keepsRepeatedQueryValues verifies that a repeated query
// parameter reaches the handler with every value that Fiber decoded. Losing
// values would widen or narrow the filters of an update.
func TestFiberContext_keepsRepeatedQueryValues(t *testing.T) {
	type input struct {
		Image []string `query:"image,explode"`
	}

	tests := []struct {
		name   string
		target string
		want   []string
	}{
		{
			// Huma reads an empty first value as a parameter that was left out.
			name:   "empty first value",
			target: "/probe?image=&image=nginx",
			want:   []string{"", "nginx"},
		},
		{
			// The standard library drops a value that it cannot decode.
			name:   "value with a stray percent sign",
			target: "/probe?image=nginx%&image=redis",
			want:   []string{"nginx%", "redis"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			app := testApp()

			var got []string

			huma.Register(newAPI(app), huma.Operation{
				Method: http.MethodGet,
				Path:   "/probe",
			}, func(_ context.Context, in *input) (*struct{}, error) {
				got = in.Image

				return &struct{}{}, nil
			})

			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, tt.target, nil)

			resp, err := app.Test(req)
			require.NoError(t, err)

			defer resp.Body.Close()

			assert.Equal(t, tt.want, got)
		})
	}
}

// TestFiberContext_Query_firstValueOfSingleParameter verifies that the
// handler gets the first value of a parameter that takes one value, even when
// that value is empty. A later value must not turn a synchronous update into
// a background one.
func TestFiberContext_Query_firstValueOfSingleParameter(t *testing.T) {
	type input struct {
		Async string `query:"async"`
	}

	tests := []struct {
		name   string
		target string
		want   string
	}{
		{name: "one value", target: "/probe?async=true", want: "true"},
		{name: "two values", target: "/probe?async=true&async=false", want: "true"},
		{name: "empty first value", target: "/probe?async=&async=true", want: ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			app := testApp()

			got := "the handler did not run"

			huma.Register(newAPI(app), huma.Operation{
				Method: http.MethodGet,
				Path:   "/probe",
			}, func(_ context.Context, in *input) (*struct{}, error) {
				got = in.Async

				return &struct{}{}, nil
			})

			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, tt.target, nil)

			resp, err := app.Test(req)
			require.NoError(t, err)

			defer resp.Body.Close()

			assert.Equal(t, tt.want, got)
		})
	}
}

// TestFiberAdapter_Handle_rejectsMiddlewareOfAnotherType verifies that an
// operation whose middleware entry has the wrong type stops the registration,
// where ignoring the entry would register the route without its middleware.
func TestFiberAdapter_Handle_rejectsMiddlewareOfAnotherType(t *testing.T) {
	adapter := &fiberAdapter{app: testApp()}

	operation := &huma.Operation{
		Method:   http.MethodGet,
		Path:     "/probe",
		Metadata: map[string]any{middlewareKey: testAuthMiddleware()},
	}

	assert.Panics(t, func() { adapter.Handle(operation, func(huma.Context) {}) })
}

// Test_secured_stopsAtRejectedRequest verifies that the handler of a secured
// operation never runs for a request its authentication rejects, whether the
// middleware returns an error or writes the response itself.
func Test_secured_stopsAtRejectedRequest(t *testing.T) {
	tests := []struct {
		name string
		auth fiber.Handler
	}{
		{
			name: "authentication returns an error",
			auth: func(fiber.Ctx) error { return fiber.NewError(fiber.StatusUnauthorized, "no token") },
		},
		{
			name: "authentication answers the request",
			auth: func(c fiber.Ctx) error { return c.Status(fiber.StatusUnauthorized).SendString("no token") },
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			app := testApp()

			operation := secured(huma.Operation{Method: http.MethodPost, Path: "/probe"}, tt.auth, time.Minute)

			huma.Register(newAPI(app), operation, func(context.Context, *struct{}) (*struct{}, error) {
				t.Error("the handler ran for a rejected request")

				return &struct{}{}, nil
			})

			resp, err := app.Test(httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/probe", nil))
			require.NoError(t, err)

			defer resp.Body.Close()

			assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)
		})
	}
}

// Test_secured_timeoutReachesHandler verifies that the time limit of a
// secured operation is the deadline of the context its handler gets. A Docker
// call that the handler makes with this context ends at the limit, and the
// request is answered with 503.
func Test_secured_timeoutReachesHandler(t *testing.T) {
	const limit = 20 * time.Millisecond

	app := testApp()
	observed := make(chan error, 1)

	operation := secured(huma.Operation{Method: http.MethodGet, Path: "/probe"}, func(c fiber.Ctx) error { return c.Next() }, limit)

	huma.Register(newAPI(app), operation, func(ctx context.Context, _ *struct{}) (*struct{}, error) {
		<-ctx.Done()

		observed <- ctx.Err()

		return &struct{}{}, nil
	})

	resp, err := app.Test(httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/probe", nil))
	require.NoError(t, err)

	defer resp.Body.Close()

	assert.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)

	select {
	case handlerErr := <-observed:
		require.ErrorIs(t, handlerErr, context.DeadlineExceeded)
	case <-time.After(5 * time.Second):
		t.Fatal("the handler's context did not end at the route's time limit")
	}
}
