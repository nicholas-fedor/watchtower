package api

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nicholas-fedor/watchtower/internal/api/auth"
	"github.com/nicholas-fedor/watchtower/internal/api/routes"
	"github.com/nicholas-fedor/watchtower/internal/testutil/logcapture"
)

// newTestLogger returns a logger that writes each event to the test's log, so a
// failing test shows what it logged.
//
// Parameters:
//   - t: Test that receives the log lines.
//
// Returns:
//   - *zerolog.Logger: Logger writing to t.
func newTestLogger(t *testing.T) *zerolog.Logger {
	t.Helper()

	// Frame 4 skips zerolog's write path, so each line names the log call.
	w := zerolog.TestWriter{T: t, Frame: 4}

	return new(zerolog.New(w))
}

// newTestApp creates an API app and fails the test when the
// configuration is invalid.
//
// Parameters:
//   - t: The test that needs the app.
//   - log: Logger for the middleware and server lifecycle messages.
//   - rateLimitPerMinute: Limit of requests per minute per IP.
//   - proxyCfg: Reverse proxy configuration.
//   - corsCfg: CORS middleware configuration.
//   - noStartupMessage: When true, suppresses the startup log entries.
//
// Returns:
//   - *fiber.App: The configured app.
func newTestApp(
	t *testing.T,
	log *zerolog.Logger,
	rateLimitPerMinute int,
	proxyCfg proxyConfig,
	corsCfg corsConfig,
	noStartupMessage bool,
) *fiber.App {
	t.Helper()

	app, err := newApp(log, rateLimitPerMinute, proxyCfg, corsCfg, noStartupMessage)
	require.NoError(t, err)

	return app
}

func TestNew_ProxyConfig(t *testing.T) {
	app := newTestApp(
		t,
		newTestLogger(t),
		60,
		proxyConfig{
			TrustedProxies: []string{"127.0.0.1"},
			ProxyHeader:    "X-Real-IP",
		},
		corsConfig{},
		false,
	)
	assert.NotNil(t, app)

	app2 := newTestApp(
		t,
		newTestLogger(t),
		60,
		proxyConfig{
			TrustedProxies: []string{"10.0.0.0/8"},
		},
		corsConfig{},
		false,
	)
	assert.NotNil(t, app2)
}

func TestNew_CORSConfig(t *testing.T) {
	app := newTestApp(
		t,
		newTestLogger(t),
		60,
		proxyConfig{},
		corsConfig{
			AllowedOrigins: []string{"https://example.com"},
		},
		false,
	)
	assert.NotNil(t, app)

	req := httptest.NewRequestWithContext(
		t.Context(),
		http.MethodOptions,
		"/test",
		nil,
	)
	req.Header.Set("Origin", "https://example.com")
	req.Header.Set("Access-Control-Request-Method", "GET")

	resp, err := app.Test(req)
	require.NoError(t, err)

	defer resp.Body.Close()

	allowOrigin := resp.Header.Get("Access-Control-Allow-Origin")
	assert.Contains(t, allowOrigin, "https://example.com")
}

func TestNew_CORSWildcard(t *testing.T) {
	app := newTestApp(
		t,
		newTestLogger(t),
		60,
		proxyConfig{},
		corsConfig{
			AllowedOrigins: []string{"*"},
		},
		false,
	)
	assert.NotNil(t, app)

	req := httptest.NewRequestWithContext(
		t.Context(),
		http.MethodOptions,
		"/test",
		nil,
	)
	req.Header.Set("Origin", "https://any-origin.com")
	req.Header.Set("Access-Control-Request-Method", "POST")

	resp, err := app.Test(req)
	require.NoError(t, err)

	defer resp.Body.Close()

	allowOrigin := resp.Header.Get("Access-Control-Allow-Origin")
	assert.Equal(t, "*", allowOrigin)

	allowMethods := resp.Header.Get("Access-Control-Allow-Methods")
	assert.Contains(t, allowMethods, "GET")
	assert.Contains(t, allowMethods, "POST")
}

// TestNew_CORSSplitCredentials checks that the error gives the position of an
// invalid entry, not its text, when it may be the first part of a password.
func TestNew_CORSSplitCredentials(t *testing.T) {
	t.Parallel()

	// The value https://user:secret,word@app.example.org splits into these entries.
	origins := []string{"https://user:secret", "word@app.example.org"}
	corsCfg := corsConfig{AllowedOrigins: origins, AllowedMethods: nil, AllowedHeaders: nil}

	app, err := newApp(newTestLogger(t), 60, proxyConfig{}, corsCfg, true)
	require.ErrorIs(t, err, errInvalidCORSOrigin)
	require.ErrorContains(t, err, "entry 1")
	require.NotContains(t, err.Error(), "secret")
	assert.Nil(t, app)
}

// TestNew_CORSOriginValidation checks that the error for an invalid entry
// includes that entry without its credentials. TestHTTPAPIEventsOrigins covers
// the other spellings of a valid one.
func TestNew_CORSOriginValidation(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		origins []string
		// invalid is the entry that the error names, or empty for a valid list.
		invalid string
	}{
		{name: "port", origins: []string{"http://localhost:3000"}, invalid: ""},
		{name: "any origin beside an invalid entry", origins: []string{"app.example.org", "*"}, invalid: ""},
		{name: "no scheme", origins: []string{"app.example.org"}, invalid: "app.example.org"},
		{name: "path", origins: []string{"https://app.example.org/ui"}, invalid: "https://app.example.org/ui"},
		{name: "credentials", origins: []string{"https://user:secret@app.example.org"}, invalid: "xxxxx@app.example.org"},
		{name: "credentials without a scheme", origins: []string{"user:secret@app.example.org"}, invalid: "xxxxx@app.example.org"},
		{name: "credentials after slashes only", origins: []string{"//user:secret@app.example.org"}, invalid: "xxxxx@app.example.org"},
		{name: "slash and @ in a password", origins: []string{"https://user:secret/@1@app.example.org"}, invalid: "xxxxx@app.example.org"},
		{name: "wildcard as the whole host", origins: []string{"https://*"}, invalid: "https://*"},
		{
			name:    "invalid entry after a valid one",
			origins: []string{"https://app.example.org", "other.example.org"},
			invalid: "other.example.org",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			corsCfg := corsConfig{AllowedOrigins: tt.origins, AllowedMethods: nil, AllowedHeaders: nil}

			app, err := newApp(newTestLogger(t), 60, proxyConfig{}, corsCfg, true)
			if tt.invalid == "" {
				require.NoError(t, err)
				assert.NotNil(t, app)

				return
			}

			require.ErrorIs(t, err, errInvalidCORSOrigin)
			require.ErrorContains(t, err, strconv.Quote(tt.invalid))
			require.NotContains(t, err.Error(), "secret")
			assert.Nil(t, app)
		})
	}
}

func TestNew_CORSCustomMethodsHeaders(t *testing.T) {
	app := newTestApp(
		t,
		newTestLogger(t),
		60,
		proxyConfig{},
		corsConfig{
			AllowedOrigins: []string{"https://example.com"},
			AllowedMethods: []string{"GET", "POST"},
			AllowedHeaders: []string{"Content-Type", "X-Custom-Header"},
		},
		false,
	)
	assert.NotNil(t, app)

	req := httptest.NewRequestWithContext(
		t.Context(),
		http.MethodOptions,
		"/test",
		nil,
	)
	req.Header.Set("Origin", "https://example.com")
	req.Header.Set("Access-Control-Request-Method", "POST")
	req.Header.Set("Access-Control-Request-Headers", "X-Custom-Header")

	resp, err := app.Test(req)
	require.NoError(t, err)

	defer resp.Body.Close()

	allowMethods := resp.Header.Get("Access-Control-Allow-Methods")
	assert.Contains(t, allowMethods, "GET")
	assert.Contains(t, allowMethods, "POST")

	allowHeaders := resp.Header.Get("Access-Control-Allow-Headers")
	assert.Contains(t, allowHeaders, "X-Custom-Header")
}

func TestNew_NoCORSWhenNoOrigins(t *testing.T) {
	app := newTestApp(
		t,
		newTestLogger(t),
		60,
		proxyConfig{},
		corsConfig{},
		false,
	)
	assert.NotNil(t, app)

	req := httptest.NewRequestWithContext(
		t.Context(),
		http.MethodGet,
		"/test",
		nil,
	)
	req.Header.Set("Origin", "https://example.com")

	resp, err := app.Test(req)
	require.NoError(t, err)

	defer resp.Body.Close()

	allowOrigin := resp.Header.Get("Access-Control-Allow-Origin")
	assert.Empty(t, allowOrigin, "no CORS header should be set when no origins configured")
}

// TestNew_CookieRequestsFollowConfig verifies which origins may send a POST
// request with the token in a cookie. Origins that the CORS configuration
// names may, but a wildcard for every origin allows none. Behind a trusted
// proxy, the forwarded host is the API's own.
func TestNew_CookieRequestsFollowConfig(t *testing.T) {
	tests := []struct {
		name          string
		origins       []string
		proxies       []string
		origin        string
		forwardedHost string
		wantStatus    int
	}{
		{name: "no origins", origin: "https://app.example", wantStatus: http.StatusForbidden},
		{name: "listed origin", origins: []string{"https://app.example"}, origin: "https://app.example", wantStatus: http.StatusOK},
		{name: "listed subdomains", origins: []string{"https://*.example.org"}, origin: "https://app.example.org", wantStatus: http.StatusOK},
		{name: "other origin", origins: []string{"https://app.example"}, origin: "https://evil.example", wantStatus: http.StatusForbidden},
		{name: "every origin", origins: []string{"*"}, origin: "https://app.example", wantStatus: http.StatusForbidden},
		{name: "own host behind a trusted proxy", proxies: []string{"0.0.0.0"}, origin: "http://watchtower.example", forwardedHost: "watchtower.example", wantStatus: http.StatusOK},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			log := newTestLogger(t)
			app := newTestApp(t, log, 60, proxyConfig{TrustedProxies: tt.proxies}, corsConfig{AllowedOrigins: tt.origins}, true)
			app.Post("/test", auth.NewAPIMiddleware(log, "token"), func(c fiber.Ctx) error {
				return c.SendStatus(fiber.StatusOK)
			})

			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/test", nil)
			req.Header.Set("Cookie", "access_token=token")
			req.Header.Set("Origin", tt.origin)

			if tt.forwardedHost != "" {
				req.Header.Set("X-Forwarded-Host", tt.forwardedHost)
			}

			resp, err := app.Test(req)
			require.NoError(t, err)
			require.NoError(t, resp.Body.Close())

			assert.Equal(t, tt.wantStatus, resp.StatusCode)
		})
	}
}

func TestNew(t *testing.T) {
	tests := []struct {
		name               string
		log                *zerolog.Logger
		rateLimitPerMinute int
		wantNil            bool
	}{
		{
			name:               "default rate limit",
			log:                newTestLogger(t),
			rateLimitPerMinute: 60,
			wantNil:            false,
		},
		{
			name:               "custom rate limit",
			log:                newTestLogger(t),
			rateLimitPerMinute: 120,
			wantNil:            false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := newTestApp(
				t,
				tt.log,
				tt.rateLimitPerMinute,
				proxyConfig{},
				corsConfig{},
				false,
			)
			if tt.wantNil {
				assert.Nil(t, got)
			} else {
				assert.NotNil(t, got)
				assert.IsType(t, &fiber.App{}, got)
			}
		})
	}
}

// TestNew_rateLimit verifies that a request over the per-IP rate limit gets a
// 429 with a problem details body and the Retry-After header, which the API
// documents for a 429.
func TestNew_rateLimit(t *testing.T) {
	app := newTestApp(t, newTestLogger(t), 1, proxyConfig{}, corsConfig{}, true)
	app.Get("/test", func(c fiber.Ctx) error { return c.SendString("ok") })

	send := func() *http.Response {
		resp, err := app.Test(httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/test", nil))
		require.NoError(t, err)

		return resp
	}

	first := send()
	require.NoError(t, first.Body.Close())
	require.Equal(t, http.StatusOK, first.StatusCode)

	limited := send()

	defer limited.Body.Close()

	body, err := io.ReadAll(limited.Body)
	require.NoError(t, err)

	assert.Equal(t, http.StatusTooManyRequests, limited.StatusCode)
	assert.Equal(t, "application/problem+json", limited.Header.Get(fiber.HeaderContentType))
	assert.JSONEq(t, `{"title":"Too Many Requests","status":429,"detail":"rate limit exceeded"}`, string(body))

	seconds, err := strconv.Atoi(limited.Header.Get(fiber.HeaderRetryAfter))
	require.NoError(t, err, "Retry-After is a number of seconds")
	assert.Positive(t, seconds)
}

func TestTimeoutMiddleware(t *testing.T) {
	handler := routes.TimeoutMiddleware(time.Minute)
	require.NotNil(t, handler)

	app := fiber.New(fiber.Config{})
	app.Get("/test", handler, func(c fiber.Ctx) error {
		return c.SendString("ok")
	})

	req := httptest.NewRequestWithContext(
		t.Context(),
		http.MethodGet,
		"/test",
		nil,
	)
	resp, err := app.Test(req)
	require.NoError(t, err)

	defer resp.Body.Close()

	assert.Equal(t, http.StatusOK, resp.StatusCode)
}

// TestTimeoutMiddleware_Timeout verifies that a request whose handler
// outlasts the timeout gets 503 Service Unavailable, which the API documents.
func TestTimeoutMiddleware_Timeout(t *testing.T) {
	const testTimeout = 10 * time.Millisecond

	handler := routes.TimeoutMiddleware(testTimeout)
	require.NotNil(t, handler)

	app := fiber.New(fiber.Config{})
	app.Get("/test", handler, func(c fiber.Ctx) error {
		<-c.Context().Done()

		// The deadline error counts as a timeout even if the handler returns
		// before the middleware notices the deadline.
		return c.Context().Err()
	})

	req := httptest.NewRequestWithContext(
		t.Context(),
		http.MethodGet,
		"/test",
		nil,
	)

	resp, err := app.Test(req)
	require.NoError(t, err)

	synctest.Test(t, func(t *testing.T) {
		defer resp.Body.Close()

		assert.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)
	})
}

// TestTimeoutMiddleware_Timeout_problemDetails verifies that the 503 of a
// handler that is still running at the timeout has a problem details body, as
// every other error of the API has. Fiber sends that response apart from the
// handler's own, so the application's error handler does not reach it unless
// the middleware calls it.
func TestTimeoutMiddleware_Timeout_problemDetails(t *testing.T) {
	// The handler runs until the test ends, so only the timeout can answer.
	release := make(chan struct{})

	t.Cleanup(func() { close(release) })

	app := newTestApp(t, newTestLogger(t), 60, proxyConfig{}, corsConfig{}, true)
	app.Get("/test", routes.TimeoutMiddleware(10*time.Millisecond), func(fiber.Ctx) error {
		<-release

		return nil
	})

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/test", nil)

	resp, err := app.Test(req)
	require.NoError(t, err)

	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)

	assert.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)
	assert.Equal(t, "application/problem+json", resp.Header.Get(fiber.HeaderContentType))
	assert.JSONEq(t, `{"title":"Service Unavailable","status":503,"detail":"Service Unavailable"}`, string(body))
}

func TestNew_OnListenHook(t *testing.T) {
	// The listen hook logs from the server goroutine while the test polls.
	var buf logcapture.Buffer

	logger := zerolog.New(&buf).Level(zerolog.DebugLevel)

	app := newTestApp(t, &logger, 60, proxyConfig{}, corsConfig{}, false)

	app.Get("/test", func(c fiber.Ctx) error {
		return c.SendString("ok")
	})

	go func() {
		_ = app.Listen("127.0.0.1:0", fiber.ListenConfig{
			DisableStartupMessage: true,
		})
	}()

	// Wait for the second of the two listen messages.
	require.Eventually(t, func() bool {
		return strings.Contains(buf.String(), "HTTP API server is enabled")
	}, 2*time.Second, 50*time.Millisecond)

	output := buf.String()
	assert.Contains(t, output, "Starting HTTP API server")
	assert.Contains(t, output, "HTTP API server is enabled")
	assert.Contains(t, output, `"host"`)
	assert.Contains(t, output, `"port"`)
	assert.Contains(t, output, `"tls"`)

	_ = app.Shutdown()
}
