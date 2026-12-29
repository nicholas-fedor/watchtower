package auth

import (
	"crypto/sha256"
	"crypto/subtle"
	"net/http"
	"strings"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/extractors"
	"github.com/gofiber/fiber/v3/middleware/keyauth"
	"github.com/rs/zerolog"
)

// accessTokenKey names the cookie and query parameter that carry a token.
const accessTokenKey = "access_token"

// Answers to rejected requests.
var (
	// errUnauthorized answers a request without a valid token.
	errUnauthorized = fiber.NewError(fiber.StatusUnauthorized, keyauth.ErrMissingOrMalformedAPIKey.Error())
	// errCrossOriginCookie answers another website's request with the token in a cookie.
	errCrossOriginCookie = fiber.NewError(fiber.StatusForbidden, "cross-origin request with a token cookie")
)

// NewAPIMiddleware returns a Fiber middleware that validates the HTTP API
// token.
//
// Accepted credentials (first match wins):
//   - Authorization: Bearer <token>
//   - Authorization: <token> (raw value. Swagger UI apiKey style)
//   - Cookie access_token=<token>
//
// A cross-origin request that can change state is answered with 403 when its
// token comes from the cookie, unless its origin is an allowed CORS origin.
//
// Parameters:
//   - log: Logger for failed attempts. Nil discards them.
//   - token: Configured API token. Empty rejects every request.
//
// Returns:
//   - fiber.Handler: Authentication middleware.
func NewAPIMiddleware(log *zerolog.Logger, token string) fiber.Handler {
	return newMiddleware(log, token, "API token not configured", extractors.FromCookie(accessTokenKey))
}

// NewEventsMiddleware returns a Fiber middleware that validates the events
// token for the server-sent events stream.
//
// Accepted credentials (first match wins):
//   - Authorization: Bearer <token>
//   - Authorization: <token> (raw value. Swagger UI apiKey style)
//   - Query parameter access_token=<token> (browser EventSource)
//
// Parameters:
//   - log: Logger for failed attempts. Nil discards them.
//   - token: Configured events token. Empty rejects every request.
//
// Returns:
//   - fiber.Handler: Authentication middleware.
func NewEventsMiddleware(log *zerolog.Logger, token string) fiber.Handler {
	return newMiddleware(log, token, "events API token not configured", extractors.FromQuery(accessTokenKey))
}

// newMiddleware returns a Fiber middleware that compares the request's token
// to the configured one in constant time, by their SHA-256 hashes.
//
// Auth failure logs use notify=no so they never fan out through notification hooks.
//
// Parameters:
//   - log: Logger for failed attempts. Nil discards them.
//   - token: Configured token. Empty rejects every request.
//   - notConfigured: Detail of the 401 error when token is empty.
//   - fallback: Token source read after the Authorization header.
//
// Returns:
//   - fiber.Handler: Authentication middleware.
func newMiddleware(
	log *zerolog.Logger,
	token, notConfigured string,
	fallback extractors.Extractor,
) fiber.Handler {
	expectedHash := sha256.Sum256([]byte(token))

	authLog := zerolog.Nop()
	if log != nil {
		// Child logger for high-volume auth warnings. The composition root may
		// already pass a notify=no logger, but setting it here keeps auth safe
		// either way.
		authLog = log.With().Str("notify", "no").Logger()
	}

	return func(c fiber.Ctx) error {
		if token == "" {
			return fiber.NewError(fiber.StatusUnauthorized, notConfigured)
		}

		rejection := authenticate(&authLog, c, expectedHash, fallback)
		if rejection != nil {
			return rejection
		}

		return c.Next()
	}
}

// authenticate checks the token of a request and logs a rejected one.
//
// Parameters:
//   - log: Logger for failed attempts.
//   - c: The request's context.
//   - expectedHash: SHA-256 hash of the configured token.
//   - fallback: Token source read after the Authorization header.
//
// Returns:
//   - *fiber.Error: A 401 error for a missing or wrong token, a 403 error for
//     a cross-origin request with the token in a cookie, or nil.
func authenticate(
	log *zerolog.Logger,
	c fiber.Ctx,
	expectedHash [sha256.Size]byte,
	fallback extractors.Extractor,
) *fiber.Error {
	provided, source := extractToken(c, fallback)
	if provided == "" {
		log.Warn().Str("ip", c.IP()).Msg("Missing or malformed API key")

		return errUnauthorized
	}

	if !tokenHashMatches(expectedHash, provided) {
		log.Warn().Str("ip", c.IP()).Msg("Invalid token attempt")

		return errUnauthorized
	}

	// A browser adds the cookie to requests from any website, while the other
	// sources need a sender that knows the token.
	if source == extractors.SourceCookie && isForgeable(c) {
		log.Warn().
			Str("ip", c.IP()).
			Str("origin", c.Get(fiber.HeaderOrigin)).
			Msg("Rejected cross-origin request with a token cookie")

		return errCrossOriginCookie
	}

	return nil
}

// isForgeable reports whether a request that can change state may come from a
// website that isn't allowed to use the visitor's cookies.
//
// Parameters:
//   - c: The request's context.
//
// Returns:
//   - bool: False for GET, HEAD and OPTIONS requests, for requests from the
//     API's own origin or from outside a browser, and for allowed CORS origins.
func isForgeable(c fiber.Ctx) bool {
	// The CORS middleware runs first and sets this header only for an origin
	// that is allowed to send cookies.
	if c.GetRespHeader(fiber.HeaderAccessControlAllowCredentials) == "true" {
		return false
	}

	// The check reads only these parts of a request.
	request := &http.Request{
		Method: c.Method(),
		Host:   c.Host(),
		Header: http.Header{
			fiber.HeaderSecFetchSite: {c.Get(fiber.HeaderSecFetchSite)},
			fiber.HeaderOrigin:       {c.Get(fiber.HeaderOrigin)},
		},
	}

	return http.NewCrossOriginProtection().Check(request) != nil
}

// extractToken returns the token from the request.
//
// Order:
//  1. Authorization Bearer scheme (RFC-style)
//  2. Raw Authorization header value (optional "Bearer " prefix stripped), for
//     Swagger UI apiKey security which places the typed value into Authorization
//  3. The fallback source
//
// Parameters:
//   - c: The request's context.
//   - fallback: Token source read after the Authorization header.
//
// Returns:
//   - string: The token, or empty when the request has none.
//   - extractors.Source: Where the token was found.
func extractToken(c fiber.Ctx, fallback extractors.Extractor) (string, extractors.Source) {
	token, err := extractors.FromAuthHeader("Bearer").Extract(c)
	if err == nil && token != "" {
		return token, extractors.SourceAuthHeader
	}

	raw := strings.TrimSpace(c.Get(fiber.HeaderAuthorization))
	if raw != "" {
		const bearerPrefix = "bearer "

		if len(raw) > len(bearerPrefix) && strings.EqualFold(raw[:len(bearerPrefix)], bearerPrefix) {
			raw = strings.TrimSpace(raw[len(bearerPrefix):])
		}

		if raw != "" {
			return raw, extractors.SourceAuthHeader
		}
	}

	result, err := extractors.Resolve(fallback, c)
	if err != nil {
		return "", fallback.Source
	}

	return result.Value, result.Source
}

// tokenHashMatches compares a provided secret to the precomputed SHA-256 of the
// configured token using constant-time comparison.
func tokenHashMatches(expectedHash [sha256.Size]byte, provided string) bool {
	providedHash := sha256.Sum256([]byte(provided))

	return subtle.ConstantTimeCompare(expectedHash[:], providedHash[:]) == 1
}
