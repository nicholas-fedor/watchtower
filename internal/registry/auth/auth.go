package auth

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/distribution/reference"
	"github.com/rs/zerolog"

	"github.com/nicholas-fedor/watchtower/internal/container"
	"github.com/nicholas-fedor/watchtower/internal/meta"
	"github.com/nicholas-fedor/watchtower/internal/registry/ratelimit"
	registryConfig "github.com/nicholas-fedor/watchtower/internal/settings/config/registry"
)

// Errors for auth operations.
var (
	errFailedCreateChallengeRequest  = errors.New("failed to create challenge request")
	errFailedExecuteChallengeRequest = errors.New("failed to execute challenge request")
	errUnsupportedChallenge          = errors.New("unsupported challenge type from registry")
	errUnexpectedStatus              = errors.New("unexpected status with empty WWW-Authenticate header")
	errCrossOriginRedirect           = errors.New("cross-origin redirect not allowed for basic auth")
	errInsecureChallengeRedirect     = errors.New("challenge redirected from https to http, credentials not sent")
	errInvalidEndpoint               = errors.New("invalid registry endpoint")
)

// ErrNoCredentials indicates that the registry requires authentication the
// request cannot provide.
var ErrNoCredentials = errors.New("no credentials available")

// ErrMissingRegistryHost indicates an image reference whose name resolves to no
// registry host, such as "a_b.example.com/repo", whose first segment is neither
// a valid domain nor a Docker Hub path.
var ErrMissingRegistryHost = errors.New("image reference names no registry host")

// Session holds the registry state that the requests of one scan share.
type Session struct {
	// Limiter paces the session's registry requests. It outlives the session,
	// since a registry's rate limit spans scans.
	Limiter *ratelimit.Limiter
	// Settings are the registry request settings.
	Settings registryConfig.Registry
}

// TokenResult holds the result of a token acquisition operation.
type TokenResult struct {
	// RedirectOrigin is the scheme and host of the challenge request's final
	// redirect target, or nil when the final request goes to the challenged host.
	RedirectOrigin *url.URL
	// Token is the authentication token (for example "Basic ..." or "Bearer ...").
	Token string
}

// challengeResponse holds parsed data from a challenge HTTP response.
type challengeResponse struct {
	// redirectOrigin is the scheme and host of the challenge request's final
	// redirect target, or nil when the final request goes to the challenged host.
	redirectOrigin *url.URL
	// wwwAuthHeader is the WWW-Authenticate header value.
	wwwAuthHeader string
	// statusCode is the HTTP status code from the challenge response.
	statusCode int
}

// resolveChallengeScheme determines the HTTP scheme for registry requests.
//
// Parameters:
//   - log: Logger for scheme selection diagnostics.
//   - host: The registry host.
//   - settings: Registry request settings.
//
// Returns:
//   - string: The resolved scheme ("http" or "https").
func resolveChallengeScheme(log *zerolog.Logger, host string, settings registryConfig.Registry) string {
	scheme := Scheme(settings)
	if settings.TLSSkip {
		log.Debug().
			Str("host", host).
			Msg("Using HTTP scheme due to WATCHTOWER_REGISTRY_TLS_SKIP")
	}

	return scheme
}

// ResolveEndpoint returns the host and scheme of a registry endpoint override,
// such as a registry mirror.
//
// An endpoint is either an http or https URL with a host, such as
// "https://mirror.example.com:5000", or a bare host with an optional port, such
// as "mirror.example.com:5000", "127.0.0.1:5000", or "[::1]:5000". A bare host
// or a scheme-relative URL keeps the given scheme. An empty endpoint selects the
// canonical host over https.
//
// Parameters:
//   - endpoint: Registry endpoint override, or empty for the canonical host.
//   - canonical: Canonical registry host, used when endpoint is empty.
//   - scheme: Scheme for an endpoint that does not name one.
//
// Returns:
//   - string: The resolved host.
//   - string: The resolved scheme.
//   - error: Wraps errInvalidEndpoint when endpoint is neither an http or https
//     URL with a host nor a bare host, nil otherwise.
func ResolveEndpoint(endpoint, canonical, scheme string) (string, string, error) {
	if endpoint == "" {
		return canonical, "https", nil
	}

	// A bare host[:port] does not parse as a URL with a host, so it is the
	// whole endpoint, with the given scheme.
	host, hostScheme := endpoint, scheme

	endpointURL, err := url.Parse(endpoint)
	if err == nil && endpointURL.Host != "" {
		host = endpointURL.Host

		switch endpointURL.Scheme {
		case "":
		case "http", "https":
			hostScheme = endpointURL.Scheme
		default:
			return "", "", fmt.Errorf("%w: unsupported scheme %q", errInvalidEndpoint, endpointURL.Scheme)
		}
	}

	// The errors leave out the endpoint, which can carry credentials.
	if !isRequestHost(host, hostScheme) {
		return "", "", fmt.Errorf("%w: not a URL with a host or a bare host", errInvalidEndpoint)
	}

	return host, hostScheme, nil
}

// RedactEndpoint returns the host a registry endpoint override names, for logs.
//
// The endpoint is read as [ResolveEndpoint] reads it, so the log shows the host
// a request goes to and never the endpoint's credentials, path or query. An
// endpoint that [ResolveEndpoint] rejects gives a placeholder. An empty
// endpoint gives an empty string.
//
// Parameters:
//   - endpoint: Registry endpoint override, or empty for the canonical host.
//
// Returns:
//   - string: The endpoint's host, "<redacted>", or empty.
func RedactEndpoint(endpoint string) string {
	host, _, err := ResolveEndpoint(endpoint, "", "https")
	if err != nil {
		return "<redacted>"
	}

	return host
}

// isRequestHost reports whether host, with an optional port, is the whole
// authority of a request URL with the given scheme. A URL built with it then
// parses back to the same host.
//
// Parameters:
//   - host: Host with an optional port, such as "mirror.example.com:5000".
//   - scheme: Request scheme.
//
// Returns:
//   - bool: True when the URL built with host parses back to it.
func isRequestHost(host, scheme string) bool {
	parsed, err := url.Parse(scheme + "://" + host + "/v2/")

	return err == nil && parsed.Host == host && parsed.Hostname() != ""
}

// getChallengeURL generates a challenge URL for accessing an image's registry.
//
// When endpoint is non-empty, it is used as the registry host for the challenge URL instead
// of the canonical registry host. The endpoint may include a scheme (for example
// "https://mirror.example.com") or be a bare hostname.
//
// Parameters:
//   - log: Logger for diagnostics.
//   - imageRef: Normalized image reference.
//   - settings: Registry request settings.
//   - endpoint: Optional registry host override (for example a mirror address). Empty uses the canonical host.
//
// Returns:
//   - url.URL: Generated challenge URL.
//   - error: Wraps ErrMissingRegistryHost for a reference without a registry
//     host or errInvalidEndpoint for an invalid endpoint.
func getChallengeURL(
	log *zerolog.Logger,
	imageRef reference.Named,
	settings registryConfig.Registry,
	endpoint string,
) (url.URL, error) {
	host, err := GetRegistryAddress(log, imageRef.Name())
	if err != nil {
		return url.URL{}, err
	}

	scheme := resolveChallengeScheme(log, host, settings)

	if endpoint != "" {
		endpointHost, endpointScheme, err := ResolveEndpoint(endpoint, host, scheme)
		if err != nil {
			return url.URL{}, err
		}

		host = endpointHost
		scheme = endpointScheme
	}

	challengeURL := url.URL{
		Scheme: scheme,
		Host:   host,
		Path:   "/v2/",
	}
	log.Debug().
		Str("image", imageRef.Name()).
		Str("url", challengeURL.String()).
		Msg("Generated challenge URL")

	return challengeURL, nil
}

// getChallengeRequest creates a request for retrieving challenge instructions.
//
// Parameters:
//   - log: Logger for diagnostics.
//   - ctx: Context for request lifecycle control.
//   - challengeURL: URL for the challenge request.
//
// Returns:
//   - *http.Request: Constructed request if successful.
//   - error: Non-nil if creation fails, nil on success.
func getChallengeRequest(log *zerolog.Logger, ctx context.Context, challengeURL url.URL) (*http.Request, error) {
	// Create a GET request with context for cancellation and timeout.
	request, err := http.NewRequestWithContext(
		ctx,
		http.MethodGet,
		challengeURL.String(),
		nil,
	)
	if err != nil {
		log.Debug().
			Err(err).
			Str("url", challengeURL.String()).
			Msg("Failed to create challenge request")

		return nil, fmt.Errorf("%w: %w", errFailedCreateChallengeRequest, err)
	}

	// Set headers for compatibility and identification.
	request.Header.Set("Accept", "*/*")
	request.Header.Set("User-Agent", meta.UserAgent)

	log.Debug().
		Str("url", challengeURL.String()).
		Msg("Created challenge request")

	return request, nil
}

// handleBasicAuthChallenge returns a TokenResult with Basic authentication.
//
// Parameters:
//   - log: Contextual logger (typically scoped with image and related fields).
//   - registryAuth: Base64-encoded auth string.
//   - redirectOrigin: The scheme and host of the challenge request's final
//     redirect target, or nil when the final request goes to the challenged host.
//   - originalHost: The original registry host the challenge request was sent to.
//   - downgraded: Whether an HTTPS challenge request was redirected over HTTP.
//
// Returns:
//   - TokenResult: Result with Basic auth token.
//   - error: Non-nil if no credentials are provided, or the challenge was
//     redirected to another host or over HTTP.
func handleBasicAuthChallenge(
	log *zerolog.Logger,
	registryAuth string,
	redirectOrigin *url.URL,
	originalHost string,
	downgraded bool,
) (TokenResult, error) {
	if registryAuth == "" {
		log.Debug().Msg("No credentials provided for Basic auth")

		return TokenResult{}, fmt.Errorf("%w: basic auth required", ErrNoCredentials)
	}

	// Reject Basic auth when the challenge follows a cross-origin redirect to prevent
	// credential forwarding to an unintended host.
	if redirectOrigin != nil {
		log.Debug().
			Str("original_host", originalHost).
			Str("redirect_host", redirectOrigin.Host).
			Msg("Cross-origin redirect detected. Rejecting Basic auth challenge")

		return TokenResult{}, fmt.Errorf("%w: %s -> %s", errCrossOriginRedirect, originalHost, redirectOrigin.Host)
	}

	// Reject Basic auth when the challenge redirects from HTTPS to HTTP to prevent
	// credential exposure over an unencrypted connection.
	if downgraded {
		log.Debug().
			Str("original_host", originalHost).
			Msg("HTTPS to HTTP downgrade detected. Rejecting Basic auth challenge")

		return TokenResult{}, fmt.Errorf("%w: %s", errInsecureChallengeRedirect, originalHost)
	}

	log.Debug().Msg("Using Basic auth")

	return TokenResult{
		Token:          "Basic " + registryAuth,
		RedirectOrigin: nil,
	}, nil
}

// handleUnsupportedChallenge returns an error for unsupported challenge types.
//
// Parameters:
//   - log: Contextual logger.
//   - challenge: The unsupported challenge type.
//
// Returns:
//   - TokenResult: Empty result.
//   - error: Non-nil describing the unsupported challenge.
func handleUnsupportedChallenge(log *zerolog.Logger, challenge string) (TokenResult, error) {
	log.Error().
		Str("challenge", challenge).
		Msg("Unsupported challenge type from registry")

	return TokenResult{}, fmt.Errorf("%w: %s", errUnsupportedChallenge, challenge)
}

// processChallengeResponse interprets the challenge HTTP response and routes to the appropriate auth handler.
//
// Parameters:
//   - log: Contextual logger.
//   - ctx: Context for request lifecycle control.
//   - c: Container with image info.
//   - registryAuth: Base64-encoded auth string.
//   - client: Client for HTTP requests.
//   - settings: Registry request settings.
//   - originalHost: The original registry host the challenge request was sent to.
//   - downgraded: Whether an HTTPS challenge request was redirected over HTTP.
//   - response: Parsed challenge response data.
//
// Returns:
//   - TokenResult: Authentication result containing the token.
//   - error: Non-nil if operation fails, nil on success.
func processChallengeResponse(
	log *zerolog.Logger,
	ctx context.Context,
	c *container.Container,
	registryAuth string,
	client Client,
	settings registryConfig.Registry,
	originalHost string,
	downgraded bool,
	response challengeResponse,
) (TokenResult, error) {
	// Handle 200 OK response (no auth required).
	if response.statusCode == http.StatusOK {
		log.Debug().
			Str("url", response.wwwAuthHeader).
			Msg("No authentication required (200 OK)")

		return TokenResult{Token: "", RedirectOrigin: nil}, nil
	}

	// If the header is empty, return an authentication error for 401 responses.
	if response.wwwAuthHeader == "" {
		if response.statusCode == http.StatusUnauthorized {
			return TokenResult{}, fmt.Errorf("%w: no credentials available", ErrNoCredentials)
		}

		return TokenResult{}, fmt.Errorf(
			"%w: status %d",
			errUnexpectedStatus,
			response.statusCode,
		)
	}

	// Normalize challenge for comparison.
	challenge := strings.ToLower(strings.TrimSpace(response.wwwAuthHeader))
	log.Debug().
		Str("challenge", challenge).
		Msg("Processing challenge type")

	// Handle Basic auth if specified.
	if strings.HasPrefix(challenge, "basic") {
		return handleBasicAuthChallenge(
			log,
			registryAuth,
			response.redirectOrigin,
			originalHost,
			downgraded,
		)
	}

	// Handle Bearer auth.
	if strings.HasPrefix(challenge, "bearer") {
		return handleBearerAuth(
			log,
			ctx,
			response.wwwAuthHeader,
			c,
			registryAuth,
			client,
			settings,
			originalHost,
			downgraded,
		)
	}

	return handleUnsupportedChallenge(log, challenge)
}

// handleBearerAuth handles the Bearer authentication challenge.
//
// Parameters:
//   - log: Contextual logger.
//   - ctx: Context for request lifecycle control.
//   - wwwAuthHeader: The WWW-Authenticate header value.
//   - c: Container with image info.
//   - registryAuth: Base64-encoded auth string.
//   - client: Client for HTTP requests.
//   - settings: Registry request settings.
//   - originalHost: The original registry host the challenge request was sent to.
//   - downgraded: Whether an HTTPS challenge request was redirected over HTTP.
//
// A challenge that reached Watchtower over HTTP can be rewritten to name any
// realm, so credentials are not sent after a downgrade. A redirect to another
// HTTPS host is allowed. The registry vouches for that host as it does for a
// realm on another host, such as lscr.io sending clients to ghcr.io.
//
// Returns:
//   - TokenResult: Authentication result containing the token.
//   - error: Non-nil if operation fails, nil on success.
func handleBearerAuth(
	log *zerolog.Logger,
	ctx context.Context,
	wwwAuthHeader string,
	c *container.Container,
	registryAuth string,
	client Client,
	settings registryConfig.Registry,
	originalHost string,
	downgraded bool,
) (TokenResult, error) {
	log.Debug().Msg("Entering Bearer auth path")

	if downgraded && registryAuth != "" {
		log.Debug().
			Str("original_host", originalHost).
			Msg("HTTPS to HTTP downgrade detected. Rejecting Bearer auth challenge")

		return TokenResult{}, fmt.Errorf("%w: %s", errInsecureChallengeRedirect, originalHost)
	}

	normalizedRef, err := reference.ParseNormalizedNamed(c.ImageName())
	if err != nil {
		log.Debug().
			Err(err).
			Msg("Failed to parse image name")

		return TokenResult{}, fmt.Errorf("%w: %w", errFailedParseImageName, err)
	}

	token, err := getBearerToken(
		log,
		ctx,
		wwwAuthHeader,
		normalizedRef,
		registryAuth,
		client,
		settings,
	)
	if err != nil {
		log.Debug().
			Err(err).
			Msg("Failed to get bearer token")

		return TokenResult{}, fmt.Errorf("%w: %w", errFailedDecodeResponse, err)
	}

	if token == "" {
		log.Debug().Msg("Empty bearer token received")

		return TokenResult{}, fmt.Errorf(
			"%w: empty token in response",
			errFailedDecodeResponse,
		)
	}

	return TokenResult{
		Token:          token,
		RedirectOrigin: nil,
	}, nil
}

// NewSession returns a registry session for one scan.
//
// Parameters:
//   - settings: Registry request settings.
//   - limiter: Rate limiter shared by the process's registry requests.
//
// Returns:
//   - *Session: The session.
func NewSession(settings registryConfig.Registry, limiter *ratelimit.Limiter) *Session {
	return &Session{Limiter: limiter, Settings: settings}
}

// GetToken fetches a token for the registry hosting the provided image.
//
// When endpoint is non-empty, it is used as the registry host for the challenge URL
// instead of the canonical registry host. This enables digest checks against configured
// Docker registry mirrors.
//
// Anonymous GHCR requests skip the /v2/ challenge when a shared, unexpired
// bearer token is already cached.
//
// Parameters:
//   - log: Process logger.
//   - ctx: Context for request lifecycle control.
//   - c: Container with image info.
//   - registryAuth: Base64-encoded auth string.
//   - client: Client for HTTP requests.
//   - settings: Registry request settings.
//   - endpoint: Optional registry host override (for example a mirror address). Empty uses the canonical host.
//
// Returns:
//   - TokenResult: Authentication result containing the token and redirect info.
//   - error: Non-nil if operation fails, nil on success.
func GetToken(
	log *zerolog.Logger,
	ctx context.Context,
	c *container.Container,
	registryAuth string,
	client Client,
	settings registryConfig.Registry,
	endpoint string,
) (TokenResult, error) {
	// Scope all subsequent logs in this call with the image name.
	clog := log.With().Str("image", c.ImageName()).Logger()

	// Parse image name into a normalized reference.
	normalizedRef, err := reference.ParseNormalizedNamed(c.ImageName())
	if err != nil {
		clog.Debug().
			Err(err).
			Msg("Failed to parse image name")

		return TokenResult{}, fmt.Errorf("%w: %w", errFailedParseImageName, err)
	}

	result, ok := cachedAnonymousGHCRToken(
		&clog,
		normalizedRef,
		registryAuth,
		endpoint,
	)
	if ok {
		clog.Debug().
			Msg("Using cached anonymous GHCR token, skipping challenge")

		return result, nil
	}

	// Generate the challenge URL, using the endpoint override if provided.
	challengeURL, err := getChallengeURL(&clog, normalizedRef, settings, endpoint)
	if err != nil {
		clog.Debug().
			Err(err).
			Msg("Failed to build challenge URL")

		return TokenResult{}, fmt.Errorf("%w: %w", errFailedCreateChallengeRequest, err)
	}

	clog.Debug().
		Str("url", challengeURL.String()).
		Msg("Constructed challenge URL")

	// Build and execute the challenge request.
	request, err := getChallengeRequest(&clog, ctx, challengeURL)
	if err != nil {
		clog.Debug().
			Err(err).
			Msg("Failed to create challenge request")

		return TokenResult{}, fmt.Errorf("%w: %w", errFailedCreateChallengeRequest, err)
	}

	response, err := client.Do(request)
	if err != nil {
		clog.Debug().
			Err(err).
			Str("url", challengeURL.String()).
			Msg("Failed to execute challenge request")

		return TokenResult{}, fmt.Errorf("%w: %w", errFailedExecuteChallengeRequest, err)
	}
	defer response.Body.Close()

	if response.StatusCode == http.StatusTooManyRequests {
		body := ratelimit.ReadBody(response, ratelimit.DefaultBodyLimit)

		return TokenResult{}, ratelimit.FromResponse(response, body)
	}

	// A redirect within the challenged host, such as one that changes the
	// scheme or path, leaves the redirect origin nil.
	var redirectOrigin *url.URL

	if final := response.Request.URL; !strings.EqualFold(final.Host, challengeURL.Host) {
		redirectOrigin = &url.URL{Scheme: final.Scheme, Host: final.Host}

		clog.Debug().
			Str("redirect_host", redirectOrigin.Host).
			Str("redirect_scheme", redirectOrigin.Scheme).
			Msg("Challenge request was redirected to another host")
	}

	// Extract the challenge header.
	wwwAuthHeader := response.Header.Get(challengeHeaderName)

	clog.Debug().
		Str("status", response.Status).
		Str("header", wwwAuthHeader).
		Str("registry_endpoint", RedactEndpoint(endpoint)).
		Msg("Received challenge response")

	parsedResponse := challengeResponse{
		statusCode:     response.StatusCode,
		wwwAuthHeader:  wwwAuthHeader,
		redirectOrigin: redirectOrigin,
	}

	// Route the challenge response to the appropriate auth handler.
	result, err = processChallengeResponse(
		&clog,
		ctx,
		c,
		registryAuth,
		client,
		settings,
		challengeURL.Host,
		challengeDowngraded(challengeURL, response.Request),
		parsedResponse,
	)
	if err != nil {
		return TokenResult{}, err
	}

	result.RedirectOrigin = redirectOrigin

	return result, nil
}

// challengeDowngraded reports whether an HTTPS challenge request passed through
// plain HTTP on any redirect hop. Anyone on the network can rewrite an HTTP
// hop's response, including the redirect that leads to the final challenge.
//
// Parameters:
//   - challengeURL: URL the challenge request was first sent to.
//   - final: Request that produced the final challenge response.
//
// Returns:
//   - bool: True when challengeURL is HTTPS and a request in the redirect
//     chain used HTTP.
func challengeDowngraded(challengeURL url.URL, final *http.Request) bool {
	if !strings.EqualFold(challengeURL.Scheme, "https") {
		return false
	}

	for request := final; request != nil && request.URL != nil; {
		if strings.EqualFold(request.URL.Scheme, "http") {
			return true
		}

		if request.Response == nil {
			return false
		}

		request = request.Response.Request
	}

	return false
}
