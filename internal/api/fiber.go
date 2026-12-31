package api

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/middleware/compress"
	"github.com/gofiber/fiber/v3/middleware/cors"
	"github.com/gofiber/fiber/v3/middleware/helmet"
	"github.com/gofiber/fiber/v3/middleware/limiter"
	"github.com/gofiber/fiber/v3/middleware/requestid"
	"github.com/rs/zerolog"

	fiberZerolog "github.com/gofiber/contrib/v3/zerolog"
	fiberRecover "github.com/gofiber/fiber/v3/middleware/recover"

	"github.com/nicholas-fedor/watchtower/internal/observability/logging"
)

const (
	// bodyLimit defines the maximum request body size (1 MiB).
	bodyLimit = 1 << 20

	// readTimeout defines the maximum duration for reading the entire request,
	// including the body. Graceful shutdown waits for open connections, so
	// keep-alive connections need a read and an idle bound to close within
	// shutdownGracePeriod.
	readTimeout = 10 * time.Second

	// idleTimeout defines the maximum amount of time to wait for the next
	// request when keep-alives are enabled.
	idleTimeout = 30 * time.Second

	// corsMaxAge is the maximum duration (in seconds) that browsers may cache
	// CORS preflight results.
	corsMaxAge = 3600
)

// shutdownGracePeriod defines the maximum duration allowed for the server to
// shut down gracefully.
const shutdownGracePeriod = 5 * time.Second

// proxyConfig holds configuration for reverse proxy support.
type proxyConfig struct {
	// ProxyHeader is the header for the real client IP (e.g. X-Forwarded-For).
	ProxyHeader string
	// TrustedProxies is a list of trusted proxy IPs/CIDRs.
	TrustedProxies []string
}

// corsConfig holds configuration for CORS middleware.
type corsConfig struct {
	// AllowedOrigins is a list of origins allowed to make cross-origin requests.
	// Use ["*"] to allow all origins.
	AllowedOrigins []string
	// AllowedMethods is a list of HTTP methods allowed for cross-origin requests.
	AllowedMethods []string
	// AllowedHeaders is a list of headers allowed in cross-origin requests.
	AllowedHeaders []string
}

// errInvalidCORSOrigin indicates an http-api-cors-origins entry that the CORS
// middleware can't use.
var errInvalidCORSOrigin = errors.New(
	`invalid http-api-cors-origins: each entry must be "*" or a scheme and host such as https://app.example.org`,
)

// newApp creates a new Fiber-based API application with the configured middleware
// stack and lifecycle hooks.
//
// Parameters:
//   - log: Logger for Fiber middleware and server lifecycle messages.
//   - rateLimitPerMinute: Maximum requests per minute per IP. It must be at
//     least 1, which loading the configuration guarantees.
//   - proxyCfg: Reverse proxy configuration.
//   - corsCfg: CORS middleware configuration.
//   - noStartupMessage: When true, suppresses the HTTP API startup log entries.
//
// Returns:
//   - *fiber.App: Configured Fiber application.
//   - error: Non-nil when an allowed CORS origin is invalid.
func newApp(
	log *zerolog.Logger,
	rateLimitPerMinute int,
	proxyCfg proxyConfig,
	corsCfg corsConfig,
	noStartupMessage bool,
) (*fiber.App, error) {
	// WriteTimeout stays unset because a server-wide write deadline would cut
	// off event streams and long synchronous updates. Route timeouts bound
	// each handler instead.
	fiberCfg := fiber.Config{
		BodyLimit:     bodyLimit,
		ReadTimeout:   readTimeout,
		IdleTimeout:   idleTimeout,
		StrictRouting: true,
		CaseSensitive: true,
		ErrorHandler:  writeProblem,
	}

	if len(proxyCfg.TrustedProxies) > 0 {
		fiberCfg.TrustProxy = true

		fiberCfg.TrustProxyConfig = fiber.TrustProxyConfig{
			Proxies: proxyCfg.TrustedProxies,
		}
		if proxyCfg.ProxyHeader != "" {
			fiberCfg.ProxyHeader = proxyCfg.ProxyHeader
		} else {
			fiberCfg.ProxyHeader = fiber.HeaderXForwardedFor
		}
	}

	apiServer := fiber.New(fiberCfg)

	middlewares := []any{
		fiberRecover.New(),
		helmet.New(),
	}

	if len(corsCfg.AllowedOrigins) > 0 {
		corsMiddleware, err := newCORSMiddleware(corsCfg)
		if err != nil {
			return nil, err
		}

		middlewares = append(middlewares, corsMiddleware)
	}

	// High-volume request and rate-limit logs must not trigger notification hooks.
	// Lifecycle hooks (listen/shutdown) use log as given from the composition root.
	requestLog := log.With().Str("notify", "no").Logger()

	middlewares = append(middlewares,
		requestid.New(),
		fiberZerolog.New(fiberZerolog.Config{
			Logger: &requestLog,
			// Structured access fields: status/method/path (prior stream shape) plus
			// ip/latency/error and request ID for correlation with requestid middleware.
			// Messages/Levels omit so contrib defaults apply (5xx Error, 4xx Warn, else Info).
			Fields: []string{
				fiberZerolog.FieldStatus,
				fiberZerolog.FieldMethod,
				fiberZerolog.FieldPath,
				fiberZerolog.FieldIP,
				fiberZerolog.FieldLatency,
				fiberZerolog.FieldError,
				fiberZerolog.FieldRequestID,
			},
		}),
		compress.New(compress.Config{
			Level: compress.LevelBestSpeed,
		}),
		limiter.New(limiter.Config{
			Max:               rateLimitPerMinute,
			Expiration:        time.Minute,
			LimiterMiddleware: limiter.SlidingWindow{},
			KeyGenerator:      func(c fiber.Ctx) string { return c.IP() },
			LimitReached: func(c fiber.Ctx) error {
				requestLog.Warn().Str("ip", c.IP()).Msg("Rate limit exceeded")

				return fiber.NewError(fiber.StatusTooManyRequests, "rate limit exceeded")
			},
		}),
	)

	apiServer.Use(middlewares...)

	apiServer.Hooks().OnListen(func(data fiber.ListenData) error {
		if !noStartupMessage {
			log.Debug().
				Str("host", data.Host).
				Str("port", data.Port).
				Bool("tls", data.TLS).
				Msg(logging.StartingAPIServer)

			log.Info().
				Str("host", data.Host).
				Str("port", data.Port).
				Bool("tls", data.TLS).
				Msg(logging.APIServerEnabled)
		}

		return nil
	})

	apiServer.Hooks().OnPreShutdown(func() error {
		log.Info().Msg("Initiating HTTP API shutdown")

		return nil
	})

	apiServer.Hooks().OnPostShutdown(func(err error) error {
		if err != nil {
			log.Warn().Err(err).Msg("HTTP server shut down with error")
		} else {
			log.Info().Msg("HTTP server shut down successfully")
		}

		return nil
	})

	return apiServer, nil
}

// newCORSMiddleware creates the middleware that lets the allowed origins call
// the API from a browser.
//
// A list that contains "*" allows every origin without credentials, whatever
// its other entries say.
//
// Parameters:
//   - cfg: CORS configuration with at least one allowed origin.
//
// Returns:
//   - fiber.Handler: The CORS middleware.
//   - error: Non-nil when an allowed origin is invalid. The message
//     identifies the entry without exposing credentials in it.
func newCORSMiddleware(cfg corsConfig) (fiber.Handler, error) {
	methods := cfg.AllowedMethods
	if len(methods) == 0 {
		methods = []string{"GET", "POST", "PUT", "DELETE", "OPTIONS"}
	}

	headers := cfg.AllowedHeaders
	if len(headers) == 0 {
		headers = []string{"Origin", "Content-Type", "Accept", "Authorization"}
	}

	origins := cfg.AllowedOrigins
	allowCredentials := true

	if slices.Contains(origins, "*") {
		origins = nil
		allowCredentials = false
	}

	hasAtSign := slices.ContainsFunc(origins, func(origin string) bool {
		return strings.Contains(origin, "@")
	})

	for i, origin := range origins {
		if isValidCORSOrigin(origin) {
			continue
		}

		// A valid origin has no at sign. The text before one may be a username
		// and password.
		if at := strings.LastIndex(origin, "@"); at >= 0 {
			return nil, fmt.Errorf("%w: %q", errInvalidCORSOrigin, "xxxxx"+origin[at:])
		}

		// The option splits its value at commas and spaces. An entry beside one
		// with an at sign may be the first part of a password.
		if hasAtSign {
			return nil, fmt.Errorf("%w: entry %d", errInvalidCORSOrigin, i+1)
		}

		return nil, fmt.Errorf("%w: %q", errInvalidCORSOrigin, origin)
	}

	return cors.New(cors.Config{
		AllowOrigins:     origins,
		AllowMethods:     methods,
		AllowHeaders:     headers,
		AllowCredentials: allowCredentials,
		MaxAge:           corsMaxAge,
	}), nil
}

// isValidCORSOrigin reports whether Fiber's CORS middleware accepts origin as
// an allowed origin.
//
// Parameters:
//   - origin: Origin or subdomain wildcard to check.
//
// Returns:
//   - bool: True when the middleware accepts the origin.
func isValidCORSOrigin(origin string) (valid bool) { //nolint:nonamedreturns // The deferred recover sets the result.
	// Fiber doesn't export its origin parser, and its middleware panics on an
	// invalid origin.
	defer func() {
		if recover() != nil {
			valid = false
		}
	}()

	cors.New(cors.Config{AllowOrigins: []string{origin}})

	return true
}

// writeProblem writes the response for an error raised outside a Huma
// operation, built and encoded as Huma's own error responses are.
//
// Such errors come from Fiber and its middleware, such as a missing token, a
// route timeout, the rate limit or an unknown path. The body is an RFC 9457
// problem details document.
//
// Parameters:
//   - c: The request's context.
//   - err: The error that ended the request. A Fiber error sets the status
//     and any other error is answered with 500.
//
// Returns:
//   - error: Non-nil when the response cannot be written.
func writeProblem(c fiber.Ctx, err error) error {
	status := fiber.StatusInternalServerError
	if fiberErr, ok := errors.AsType[*fiber.Error](err); ok {
		status = fiberErr.Code
	}

	problem := huma.NewError(status, err.Error())

	contentType := fiber.MIMEApplicationJSON
	if filter, ok := problem.(huma.ContentTypeFilter); ok {
		contentType = filter.ContentType(contentType)
	}

	c.Status(problem.GetStatus()).Set(fiber.HeaderContentType, contentType)

	marshalErr := huma.DefaultJSONFormat.Marshal(c.Response().BodyWriter(), problem)
	if marshalErr != nil {
		return fmt.Errorf("encode problem details: %w", marshalErr)
	}

	return nil
}
