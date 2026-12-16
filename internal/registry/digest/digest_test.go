package digest

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	dockerImage "github.com/moby/moby/api/types/image"

	"github.com/nicholas-fedor/watchtower/internal/container"
	"github.com/nicholas-fedor/watchtower/internal/container/labels"
	"github.com/nicholas-fedor/watchtower/internal/meta"
	"github.com/nicholas-fedor/watchtower/internal/registry/auth"
	mockAuth "github.com/nicholas-fedor/watchtower/internal/registry/auth/mocks"
	"github.com/nicholas-fedor/watchtower/internal/registry/ratelimit"
	registryConfig "github.com/nicholas-fedor/watchtower/internal/settings/config/registry"
	"github.com/nicholas-fedor/watchtower/internal/testutil/containerfixture"
	"github.com/nicholas-fedor/watchtower/internal/testutil/httpstub"
	"github.com/nicholas-fedor/watchtower/internal/testutil/modelfixture"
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

// newNopLogger returns a logger that discards every event, for benchmarks and
// fuzz targets.
//
// Returns:
//   - *zerolog.Logger: Logger that discards all events.
func newNopLogger() *zerolog.Logger {
	return new(zerolog.Nop())
}

// testDigestHash is the manifest digest the stub registries serve.
const testDigestHash = "sha256:d68e1e532088964195ad3a0a71526bc2f11a78de0def85629beb75e2265f0547"

// testRepoDigest is the repo digest of the image the stub registry containers run.
const testRepoDigest = "ghcr.io/k6io/operator@" + testDigestHash

// testLocalDigest is the digest of the image the local-only tests run, which
// is also its image ID.
const testLocalDigest = "sha256:80f07677bee57274a48929d0688bf0cfabe5e83f06f2f152dab4076445d6ab35"

// testRegistryAuth is the Docker API encoding of the credentials user:secret.
const testRegistryAuth = "eyJ1c2VybmFtZSI6InVzZXIiLCJwYXNzd29yZCI6InNlY3JldCJ9"

// testIndexBody is an OCI image index without a top-level digest field.
const testIndexBody = `{"schemaVersion":2,"mediaType":"application/vnd.oci.image.index.v1+json","manifests":[` +
	`{"mediaType":"application/vnd.oci.image.manifest.v1+json","digest":"sha256:` +
	`1111111111111111111111111111111111111111111111111111111111111111","size":512,` +
	`"platform":{"architecture":"amd64","os":"linux"}}]}`

// testImageManifestBody is an OCI image manifest without a top-level digest field.
const testImageManifestBody = `{"schemaVersion":2,"mediaType":"application/vnd.oci.image.manifest.v1+json",` +
	`"config":{"mediaType":"application/vnd.oci.image.config.v1+json","digest":"sha256:` +
	`4444444444444444444444444444444444444444444444444444444444444444","size":1024},` +
	`"layers":[{"mediaType":"application/vnd.oci.image.layer.v1.tar+gzip","digest":"sha256:` +
	`5555555555555555555555555555555555555555555555555555555555555555","size":2048}]}`

// testManifestListBody is a Docker manifest list as a registry serves it, with
// indentation and a trailing newline that are part of the hashed bytes.
const testManifestListBody = `{
   "schemaVersion": 2,
   "mediaType": "application/vnd.docker.distribution.manifest.list.v2+json",
   "manifests": [
      {
         "mediaType": "application/vnd.docker.distribution.manifest.v2+json",
         "digest": "sha256:2222222222222222222222222222222222222222222222222222222222222222",
         "size": 527,
         "platform": {"architecture": "arm64", "os": "linux"}
      }
   ]
}
`

// tokenServices maps each running test to the bearer token service name its
// stub registries send.
var tokenServices sync.Map

// tokenServiceCount numbers the token service names across the test process.
var tokenServiceCount atomic.Uint64

// newRegistryContainer returns a container that runs image, whose image has
// repoDigests as its repo digests.
//
// Parameters:
//   - image: Image reference the container runs.
//   - repoDigests: The image's repo digests.
//
// Returns:
//   - *container.Container: The container.
func newRegistryContainer(image string, repoDigests ...string) *container.Container {
	return modelfixture.Container(
		containerfixture.WithImageName(image),
		containerfixture.WithRepoDigests(repoDigests),
	)
}

// tokenService returns the bearer token service name t's stub registries
// send, the same one on every call within t.
//
// The bearer token cache is shared by the whole test process and keyed by the
// token URL, whose host and port belong to a stub server. A stub that the
// operating system gives a closed stub's port would otherwise find that stub's
// token and skip the token request its handlers expect. Each test gets a name
// of its own, numbered across the process, so a second run of the same test
// under -count gets a new one too.
//
// Parameters:
//   - t: Test the stub registries belong to.
//
// Returns:
//   - string: Service name for t's bearer challenges.
func tokenService(t *testing.T) string {
	t.Helper()

	stored, loaded := tokenServices.LoadOrStore(t, fmt.Sprintf("test-service-%d", tokenServiceCount.Add(1)))
	if !loaded {
		t.Cleanup(func() { tokenServices.Delete(t) })
	}

	service, _ := stored.(string)

	return service
}

// bearerChallengeHandler returns the handler of a registry that answers /v2/
// with a bearer challenge whose realm is the /token endpoint on realmAddr. The
// challenge names t's own token service, so no other test's cached token
// matches it.
//
// Parameters:
//   - t: Test that receives verification failures.
//   - realmAddr: Host and port of the registry that issues tokens.
//   - scope: Repository scope named in the challenge.
//
// Returns:
//   - http.HandlerFunc: Handler for the /v2/ request.
func bearerChallengeHandler(t *testing.T, realmAddr, scope string) http.HandlerFunc {
	t.Helper()

	challenge := fmt.Sprintf(`Bearer realm="http://%s/token",service=%q,scope="%s"`,
		realmAddr, tokenService(t), scope)

	return httpstub.CombineHandlers(
		httpstub.VerifyRequest(t, http.MethodGet, httpstub.Path("/v2/")),
		httpstub.RespondWith(http.StatusUnauthorized, "", http.Header{"WWW-Authenticate": {challenge}}),
	)
}

// challengeRedirectHandler returns the handler of a registry whose /v2/
// challenge redirects to another host's /v2/.
//
// Parameters:
//   - t: Test that receives verification failures.
//   - targetAddr: Host and port the challenge redirects to.
//
// Returns:
//   - http.HandlerFunc: Handler for the /v2/ request.
func challengeRedirectHandler(t *testing.T, targetAddr string) http.HandlerFunc {
	t.Helper()

	return httpstub.CombineHandlers(
		httpstub.VerifyRequest(t, http.MethodGet, httpstub.Path("/v2/")),
		httpstub.RespondWith(http.StatusFound, "", http.Header{
			"Location": {fmt.Sprintf("http://%s/v2/", targetAddr)},
		}),
	)
}

// tokenHandler returns the handler of a registry's /token endpoint, which
// issues a bearer token.
//
// Parameters:
//   - t: Test that receives verification failures.
//
// Returns:
//   - http.HandlerFunc: Handler for the token request.
func tokenHandler(t *testing.T) http.HandlerFunc {
	t.Helper()

	return httpstub.CombineHandlers(
		httpstub.VerifyRequest(t, http.MethodGet, httpstub.Path("/token")),
		httpstub.RespondWith(http.StatusOK, `{"token": "mock-token"}`, nil),
	)
}

// bearerChallengeHandlers returns the handlers of a registry that answers /v2/
// with a bearer challenge whose realm is its own /token endpoint, and then
// issues a token.
//
// Parameters:
//   - t: Test that receives verification failures.
//   - addr: Host and port of the registry.
//   - scope: Repository scope named in the challenge.
//
// Returns:
//   - []http.HandlerFunc: Challenge and token handlers, in request order.
func bearerChallengeHandlers(t *testing.T, addr, scope string) []http.HandlerFunc {
	t.Helper()

	return []http.HandlerFunc{bearerChallengeHandler(t, addr, scope), tokenHandler(t)}
}

// fetchWithGet fetches a digest with GET alone from a new digest lookup, so
// tests can exercise the GET handling directly. A digest check fetches with GET
// only after a HEAD round.
//
// Parameters:
//   - ctx: Context for the lookup.
//   - t: Test that owns the logger.
//   - c: Container whose digest is looked up.
//   - registryAuth: Base64-encoded auth string.
//   - settings: Registry request settings.
//   - endpoints: Registry mirror host overrides to try before the canonical host.
//
// Returns:
//   - string: Normalized digest.
//   - error: The lookup's error, or the last failure when no response contains
//     a digest.
func fetchWithGet(
	ctx context.Context,
	t *testing.T,
	c *container.Container,
	registryAuth string,
	settings registryConfig.Registry,
	endpoints ...string,
) (string, error) {
	t.Helper()

	lookup, release, err := newDigestLookup(newTestLogger(t), ctx, c, registryAuth, auth.NewSession(settings, ratelimit.New()), "", endpoints)
	if err != nil {
		return "", err
	}
	defer release()

	return lookup.fetch(ctx, http.MethodGet)
}

// failingMirror returns a stub mirror whose HEAD and GET manifest requests both
// fail with 503, each after a /v2/ challenge that needs no authentication.
//
// Parameters:
//   - t: Test that receives verification failures.
//   - manifestPath: Expected manifest path.
//
// Returns:
//   - *httpstub.Server: The mirror.
func failingMirror(t *testing.T, manifestPath string) *httpstub.Server {
	t.Helper()

	mirror := httpstub.New(t)
	mirror.AppendHandlers(
		anonymousRegistryHandler(t),
		manifestHandler(t, http.MethodHead, manifestPath, http.StatusServiceUnavailable, nil),
		anonymousRegistryHandler(t),
		manifestHandler(t, http.MethodGet, manifestPath, http.StatusServiceUnavailable, nil),
	)

	return mirror
}

// anonymousRegistryHandler returns the handler of a registry that answers /v2/
// without asking for authentication.
//
// Parameters:
//   - t: Test that receives verification failures.
//
// Returns:
//   - http.HandlerFunc: Handler for the /v2/ request.
func anonymousRegistryHandler(t *testing.T) http.HandlerFunc {
	t.Helper()

	return httpstub.CombineHandlers(
		httpstub.VerifyRequest(t, http.MethodGet, httpstub.Path("/v2/")),
		httpstub.RespondWith(http.StatusOK, "", nil),
	)
}

// manifestHandler returns a handler that verifies a manifest request and
// answers it with status and header and no body.
//
// Parameters:
//   - t: Test that receives verification failures.
//   - method: Expected request method.
//   - path: Expected manifest path.
//   - status: Response status code.
//   - header: Response headers, or nil for none.
//
// Returns:
//   - http.HandlerFunc: Handler for one manifest request.
func manifestHandler(t *testing.T, method, path string, status int, header http.Header) http.HandlerFunc {
	t.Helper()

	return httpstub.CombineHandlers(
		httpstub.VerifyRequest(t, method, httpstub.Path(path)),
		httpstub.RespondWith(status, "", header),
	)
}

// digestHeader returns response headers that carry digest as the manifest digest.
//
// Parameters:
//   - digest: Manifest digest to report.
//
// Returns:
//   - http.Header: Headers with the Docker-Content-Digest header set.
func digestHeader(digest string) http.Header {
	return http.Header{ContentDigestHeader: {digest}}
}

// sha256Hex returns the hex sha256 of body, the digest a registry gives a
// manifest served as body.
//
// Parameters:
//   - body: Manifest bytes.
//
// Returns:
//   - string: Hex digest without the "sha256:" prefix.
func sha256Hex(body string) string {
	sum := sha256.Sum256([]byte(body))

	return hex.EncodeToString(sum[:])
}

// newLocalOnlyContainer returns a container of a locally built image whose
// repo digest names no registry, as Docker records for an image built and
// tagged on the host.
//
// Its configured image has no tag, and the container reports it as
// atlas-badgerdb:latest.
//
// Parameters:
//   - imageID: ID of the container's image.
//   - updates: Changes applied after the defaults, such as another image name.
//
// Returns:
//   - *container.Container: The container.
func newLocalOnlyContainer(imageID string, updates ...containerfixture.Update) *container.Container {
	return modelfixture.Container(append([]containerfixture.Update{
		containerfixture.WithName("atlas-badgerdb-1"),
		containerfixture.WithImageName("atlas-badgerdb"),
		containerfixture.WithImageID(imageID),
		containerfixture.WithRepoDigests([]string{
			"atlas-badgerdb@" + testLocalDigest,
		}),
	}, updates...)...)
}

// unauthorizedChallenge returns the headers of a 401 manifest response whose
// Bearer challenge reports errorCode, as Docker Hub sends with
// insufficient_scope for a repository it does not have and invalid_token for
// a token it does not accept.
//
// Parameters:
//   - errorCode: RFC 6750 error code of the challenge.
//
// Returns:
//   - http.Header: Headers holding the WWW-Authenticate challenge.
func unauthorizedChallenge(errorCode string) http.Header {
	header := http.Header{}
	header.Set("WWW-Authenticate", fmt.Sprintf(
		`Bearer realm="https://auth.docker.io/token",service="registry.docker.io",error=%q`, errorCode,
	))

	return header
}

// refusedProbeHandlers returns the handlers of an anonymous registry that
// refuses a manifest HEAD request with insufficient_scope, as Docker Hub does
// for a repository it does not have.
//
// Parameters:
//   - t: Test that receives verification failures.
//   - path: Expected manifest path.
//
// Returns:
//   - []http.HandlerFunc: Handlers in request order.
func refusedProbeHandlers(t *testing.T, path string) []http.HandlerFunc {
	t.Helper()

	return []http.HandlerFunc{
		anonymousRegistryHandler(t),
		manifestHandler(t, http.MethodHead, path, http.StatusUnauthorized, unauthorizedChallenge("insufficient_scope")),
	}
}

// deniedProbeHandlers returns the handlers of an anonymous registry that
// answers the HEAD and GET manifest requests with a 401.
//
// Parameters:
//   - t: Test that receives verification failures.
//   - path: Manifest path of the probed image.
//   - challenge: Headers of each 401 response.
//
// Returns:
//   - []http.HandlerFunc: Handlers for the probe's four requests.
func deniedProbeHandlers(t *testing.T, path string, challenge http.Header) []http.HandlerFunc {
	t.Helper()

	return []http.HandlerFunc{
		anonymousRegistryHandler(t),
		manifestHandler(t, http.MethodHead, path, http.StatusUnauthorized, challenge),
		anonymousRegistryHandler(t),
		manifestHandler(t, http.MethodGet, path, http.StatusUnauthorized, challenge),
	}
}

// clearLocalOnlyImageCache removes all cached local-only image entries, so
// each test starts without remembered local-only images.
func clearLocalOnlyImageCache() {
	localOnlyImageCache.Range(func(key, _ any) bool {
		localOnlyImageCache.Delete(key)

		return true
	})
}

// unauthorizedManifestClient returns a registry client that answers every
// manifest request with 401.
func unauthorizedManifestClient(t *testing.T) *mockAuth.MockClient {
	t.Helper()

	mc := mockAuth.NewMockClient(t)
	mc.EXPECT().Do(mock.Anything).Return(&http.Response{
		StatusCode: http.StatusUnauthorized,
		Status:     "401 Unauthorized",
		Header:     http.Header{},
		Body:       http.NoBody,
		Request:    &http.Request{URL: mustParseURL("https://registry.example.com/v2/manifests/latest")},
	}, nil)

	return mc
}

// mustParseURL parses raw and panics when it is not a valid URL.
//
// Parameters:
//   - raw: URL to parse.
//
// Returns:
//   - *url.URL: Parsed URL.
func mustParseURL(raw string) *url.URL {
	u, err := url.Parse(raw)
	if err != nil {
		panic(fmt.Sprintf("failed to parse URL %q: %v", raw, err))
	}

	return u
}

// TestNormalizeDigest verifies that the sha256: prefix is stripped and any other
// digest is returned unchanged.
func TestNormalizeDigest(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		digest   string
		expected string
	}{
		{
			name:     "strips sha256 prefix",
			digest:   "sha256:abcdef1234567890abcdef1234567890abcdef1234567890abcdef1234567890",
			expected: "abcdef1234567890abcdef1234567890abcdef1234567890abcdef1234567890",
		},
		{
			name:     "returns unchanged when no prefix matches",
			digest:   "md5:abc123",
			expected: "md5:abc123",
		},
		{
			name:     "empty string returns empty",
			digest:   "",
			expected: "",
		},
		{
			name:     "sha512 prefix is not stripped",
			digest:   "sha512:abcdef1234567890abcdef1234567890abcdef1234567890abcdef1234567890abcdef1234567890abcdef1234567890abcdef1234567890abcdef1234567890abcdef12",
			expected: "sha512:abcdef1234567890abcdef1234567890abcdef1234567890abcdef1234567890abcdef1234567890abcdef1234567890abcdef1234567890abcdef1234567890abcdef12",
		},
		{
			name:     "sha256 prefix with short value",
			digest:   "sha256:abc",
			expected: "abc",
		},
		{
			name:     "sha256 colon only",
			digest:   "sha256:",
			expected: "",
		},
		{
			name:     "digest without prefix is unchanged",
			digest:   "d68e1e532088964195ad3a0a71526bc2f11a78de0def85629beb75e2265f0547",
			expected: "d68e1e532088964195ad3a0a71526bc2f11a78de0def85629beb75e2265f0547",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			result := NormalizeDigest(newTestLogger(t), tt.digest)
			assert.Equal(t, tt.expected, result, "NormalizeDigest(%q)", tt.digest)
		})
	}
}

// TestDigestsMatch verifies matching a remote digest against local repo
// digests, including prefixes, multiple digests, and malformed entries.
func TestDigestsMatch(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		localDigests []string
		remoteDigest string
		expected     bool
	}{
		{
			name:         "matching digest with sha256 prefix on remote",
			localDigests: []string{"repo@sha256:abcdef1234567890abcdef1234567890abcdef1234567890abcdef1234567890"},
			remoteDigest: "sha256:abcdef1234567890abcdef1234567890abcdef1234567890abcdef1234567890",
			expected:     true,
		},
		{
			name:         "matching digest with sha256 prefix on local only",
			localDigests: []string{"repo@sha256:abcdef1234567890abcdef1234567890abcdef1234567890abcdef1234567890"},
			remoteDigest: "abcdef1234567890abcdef1234567890abcdef1234567890abcdef1234567890",
			expected:     true,
		},
		{
			name:         "matching digest with sha256 prefix on both",
			localDigests: []string{"repo@sha256:abcdef1234567890abcdef1234567890abcdef1234567890abcdef1234567890"},
			remoteDigest: "sha256:abcdef1234567890abcdef1234567890abcdef1234567890abcdef1234567890",
			expected:     true,
		},
		{
			name:         "non-matching digests",
			localDigests: []string{"repo@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},
			remoteDigest: "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
			expected:     false,
		},
		{
			name:         "empty local digests returns false",
			localDigests: []string{},
			remoteDigest: "sha256:abc",
			expected:     false,
		},
		{
			name:         "nil local digests returns false",
			localDigests: nil,
			remoteDigest: "sha256:abc",
			expected:     false,
		},
		{
			name: "multiple local digests with one match",
			localDigests: []string{
				"repo@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
				"repo@sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
				"repo@sha256:abcdef1234567890abcdef1234567890abcdef1234567890abcdef1234567890",
			},
			remoteDigest: "abcdef1234567890abcdef1234567890abcdef1234567890abcdef1234567890",
			expected:     true,
		},
		{
			name:         "digest with empty repo prefix",
			localDigests: []string{"@sha256:abcdef1234567890abcdef1234567890abcdef1234567890abcdef1234567890"},
			remoteDigest: "abcdef1234567890abcdef1234567890abcdef1234567890abcdef1234567890",
			expected:     true,
		},
		{
			name:         "skips malformed digest without @ separator",
			localDigests: []string{"sha256:abcdef1234567890abcdef1234567890abcdef1234567890abcdef1234567890"},
			remoteDigest: "abcdef1234567890abcdef1234567890abcdef1234567890abcdef1234567890",
			expected:     false,
		},
		{
			name: "mixed malformed and valid digests",
			localDigests: []string{
				"sha256:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA",
				"repo@sha256:abcdef1234567890abcdef1234567890abcdef1234567890abcdef1234567890",
			},
			remoteDigest: "abcdef1234567890abcdef1234567890abcdef1234567890abcdef1234567890",
			expected:     true,
		},
		{
			name:         "empty remote digest",
			localDigests: []string{"repo@sha256:abc"},
			remoteDigest: "",
			expected:     false,
		},
		{
			name:         "skips local digest with nothing after @",
			localDigests: []string{"repo@"},
			remoteDigest: testDigestHash,
			expected:     false,
		},
		{
			name:         "does not match a local digest without the remote hash",
			localDigests: []string{"repo@singlepart"},
			remoteDigest: testDigestHash,
			expected:     false,
		},
		{
			name:         "does not match a local digest with multiple @ separators",
			localDigests: []string{"repo@namespace@" + testDigestHash},
			remoteDigest: testDigestHash,
			expected:     false,
		},
		{
			name:         "multiple local digests with no match",
			localDigests: []string{"repo1@sha256:hash1", "repo2@sha256:hash2"},
			remoteDigest: "sha256:hash3",
			expected:     false,
		},
		{
			name:         "empty remote digest does not match a local digest without a hash",
			localDigests: []string{"repo@sha256:"},
			remoteDigest: "sha256:",
			expected:     false,
		},
		{
			name:         "empty remote digest does not match a local digest with nothing after @",
			localDigests: []string{"repo@"},
			remoteDigest: "",
			expected:     false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			result := digestsMatch(newTestLogger(t), tt.localDigests, tt.remoteDigest)
			assert.Equal(t, tt.expected, result, "digestsMatch(%v, %q)", tt.localDigests, tt.remoteDigest)
		})
	}
}

// TestFormatDigest verifies that a bare hash gains the sha256: prefix and a
// prefixed digest is kept as it is.
func TestFormatDigest(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		input string
		want  string
	}{
		{name: "empty", input: "", want: ""},
		{name: "already prefixed", input: "sha256:abc", want: "sha256:abc"},
		{name: "raw hash", input: "abcdef", want: "sha256:abcdef"},
		{name: "other algorithm preserved", input: "sha512:deadbeef", want: "sha512:deadbeef"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			assert.Equal(t, tt.want, formatDigest(tt.input))
		})
	}
}

// TestCompareDigestWithRemote_match verifies digest comparison against
// anonymous registries that answer the HEAD request or only a GET request.
// It also covers containers without image info and images without repo
// digests.
func TestCompareDigestWithRemote_match(t *testing.T) {
	t.Parallel()

	const (
		manifestPath = "/v2/myapp/manifests/latest"
		localHash    = "sha256:abcdef1234567890abcdef1234567890abcdef1234567890abcdef1234567890"
	)

	tests := []struct {
		name string
		// container is the container to compare.
		container *container.Container
		// handlers returns the registry's handlers in request order.
		handlers func(t *testing.T) []http.HandlerFunc
		expected bool
		// wantErr is the expected error, nil when no error is expected.
		wantErr error
	}{
		{
			name:      "returns error when container has no image info",
			container: modelfixture.ContainerWithoutImageInfo(containerfixture.WithImageName("nginx:latest")),
			expected:  false,
			wantErr:   errMissingImageInfo,
		},
		{
			name:      "image without repo digests never matches the registry digest",
			container: newRegistryContainer("registry.example.com/myapp:latest"),
			handlers: func(t *testing.T) []http.HandlerFunc {
				t.Helper()

				return []http.HandlerFunc{
					anonymousRegistryHandler(t),
					manifestHandler(t, http.MethodHead, manifestPath, http.StatusOK, digestHeader(localHash)),
				}
			},
			expected: false,
		},
		{
			name:      "matching digests via HEAD request",
			container: newRegistryContainer("registry.example.com/myapp:latest", "registry.example.com/myapp@"+localHash),
			handlers: func(t *testing.T) []http.HandlerFunc {
				t.Helper()

				return []http.HandlerFunc{
					anonymousRegistryHandler(t),
					manifestHandler(t, http.MethodHead, manifestPath, http.StatusOK, digestHeader(localHash)),
				}
			},
			expected: true,
		},
		{
			name: "non-matching digests via HEAD request",
			container: newRegistryContainer("registry.example.com/myapp:latest",
				"registry.example.com/myapp@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"),
			handlers: func(t *testing.T) []http.HandlerFunc {
				t.Helper()

				return []http.HandlerFunc{
					anonymousRegistryHandler(t),
					manifestHandler(t, http.MethodHead, manifestPath, http.StatusOK,
						digestHeader("sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb")),
				}
			},
			expected: false,
		},
		{
			name:      "falls back to GET when HEAD returns non-2xx without 404",
			container: newRegistryContainer("registry.example.com/myapp:latest", "registry.example.com/myapp@"+localHash),
			handlers: func(t *testing.T) []http.HandlerFunc {
				t.Helper()

				return []http.HandlerFunc{
					anonymousRegistryHandler(t),
					manifestHandler(t, http.MethodHead, manifestPath, http.StatusInternalServerError, nil),
					anonymousRegistryHandler(t),
					manifestHandler(t, http.MethodGet, manifestPath, http.StatusOK, digestHeader(localHash)),
				}
			},
			expected: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			server := httpstub.New(t)
			if tt.handlers != nil {
				server.AppendHandlers(tt.handlers(t)...)
			}

			got, _, err := CompareDigestWithRemote(newTestLogger(t), context.Background(),
				tt.container, "", auth.NewSession(registryConfig.Registry{}, ratelimit.New()), server.URL())
			if tt.wantErr != nil {
				require.ErrorIs(t, err, tt.wantErr)
			} else {
				require.NoError(t, err)
			}

			assert.Equal(t, tt.expected, got)
		})
	}
}

// TestCompareDigestWithRemote_stubRegistry verifies digest comparison against
// a plain HTTP registry, from the /v2/ challenge through the manifest HEAD
// request.
func TestCompareDigestWithRemote_stubRegistry(t *testing.T) {
	t.Parallel()

	const manifestPath = "/v2/test/image/manifests/latest"

	tests := []struct {
		name string
		// handlers returns the registry's handlers in request order.
		handlers func(t *testing.T, addr string) []http.HandlerFunc
		want     bool
		// errContains is the expected error text, empty when no error is expected.
		errContains string
		// wantRequests is the number of requests the registry must receive,
		// or zero when the count depends on transport retries.
		wantRequests int
	}{
		{
			name: "should return true when HEAD request succeeds with matching digest",
			handlers: func(t *testing.T, addr string) []http.HandlerFunc {
				t.Helper()

				return append(bearerChallengeHandlers(t, addr, "repository:test/image:pull"),
					httpstub.CombineHandlers(
						httpstub.VerifyRequest(t, http.MethodHead, httpstub.Path(manifestPath)),
						httpstub.RespondWith(http.StatusOK, "", http.Header{ContentDigestHeader: {testDigestHash}}),
					),
				)
			},
			want:         true,
			wantRequests: 3,
		},
		{
			name: "should send the Watchtower user agent on the HEAD request",
			handlers: func(t *testing.T, addr string) []http.HandlerFunc {
				t.Helper()

				return append(bearerChallengeHandlers(t, addr, "repository:test/image:pull"),
					httpstub.CombineHandlers(
						httpstub.VerifyRequest(t, http.MethodHead, httpstub.Path(manifestPath)),
						httpstub.VerifyHeader(t, http.Header{"User-Agent": {meta.UserAgent}}),
						httpstub.RespondWith(http.StatusOK, "", http.Header{ContentDigestHeader: {testDigestHash}}),
					),
				)
			},
			want:         true,
			wantRequests: 3,
		},
		{
			name: "should match an image pulled from a Docker manifest list",
			handlers: func(t *testing.T, addr string) []http.HandlerFunc {
				t.Helper()

				// Like the reference registry, the stub answers a request that
				// does not accept Docker manifest lists with the manifest of
				// one platform, whose digest differs from the list's.
				const platformDigest = "sha256:f9086bfda061100361fc2bacf069585678d760d705cf390918ccdbda8a00980b"

				return append(bearerChallengeHandlers(t, addr, "repository:test/image:pull"),
					httpstub.CombineHandlers(
						httpstub.VerifyRequest(t, http.MethodHead, httpstub.Path(manifestPath)),
						func(w http.ResponseWriter, r *http.Request) {
							digest := platformDigest
							if strings.Contains(r.Header.Get("Accept"), "application/vnd.docker.distribution.manifest.list.v2+json") {
								digest = testDigestHash
							}

							w.Header().Set(ContentDigestHeader, digest)
							w.WriteHeader(http.StatusOK)
						},
					),
				)
			},
			want:         true,
			wantRequests: 3,
		},
		{
			name: "should not fall back to GET when HEAD returns 404",
			handlers: func(t *testing.T, addr string) []http.HandlerFunc {
				t.Helper()

				return append(bearerChallengeHandlers(t, addr, "repository:test/image:pull"),
					httpstub.CombineHandlers(
						httpstub.VerifyRequest(t, http.MethodHead, httpstub.Path(manifestPath)),
						httpstub.RespondWith(http.StatusNotFound, "", nil),
					),
				)
			},
			errContains:  errInvalidRegistryResponse.Error(),
			wantRequests: 3,
		},
		{
			name: "should return an error if HEAD request fails",
			handlers: func(t *testing.T, addr string) []http.HandlerFunc {
				t.Helper()

				dropConnection := httpstub.CombineHandlers(
					httpstub.VerifyRequest(t, http.MethodHead, httpstub.Path(manifestPath)),
					func(w http.ResponseWriter, _ *http.Request) {
						conn, _, err := http.NewResponseController(w).Hijack()
						if assert.NoError(t, err) {
							conn.Close()
						}
					},
				)

				// The HTTP transport retries a HEAD request once when the
				// kept-alive connection it reused fails, so both attempts drop.
				// A GET fallback would be unhandled and fail the test.
				return append(bearerChallengeHandlers(t, addr, "repository:test/image:pull"),
					dropConnection, dropConnection)
			},
			errContains: "EOF",
		},
		{
			name: "should handle malformed WWW-Authenticate header",
			handlers: func(t *testing.T, _ string) []http.HandlerFunc {
				t.Helper()

				return []http.HandlerFunc{
					httpstub.CombineHandlers(
						httpstub.VerifyRequest(t, http.MethodGet, httpstub.Path("/v2/")),
						httpstub.RespondWith(http.StatusUnauthorized, "", http.Header{
							"WWW-Authenticate": {`Bearer realm="invalid"`},
						}),
					),
				}
			},
			errContains:  "challenge header did not include all values needed to construct an auth url",
			wantRequests: 1,
		},
		{
			name: "should fall back to GET when the HEAD digest header has no hash",
			handlers: func(t *testing.T, addr string) []http.HandlerFunc {
				t.Helper()

				return []http.HandlerFunc{
					bearerChallengeHandler(t, addr, "repository:test/image:pull"),
					tokenHandler(t),
					manifestHandler(t, http.MethodHead, manifestPath, http.StatusOK, digestHeader("sha256:")),
					bearerChallengeHandler(t, addr, "repository:test/image:pull"),
					manifestHandler(t, http.MethodGet, manifestPath, http.StatusOK, digestHeader(testDigestHash)),
				}
			},
			want:         true,
			wantRequests: 5,
		},
		{
			name: "should return an error when neither HEAD nor GET digest header has a hash",
			handlers: func(t *testing.T, addr string) []http.HandlerFunc {
				t.Helper()

				return []http.HandlerFunc{
					bearerChallengeHandler(t, addr, "repository:test/image:pull"),
					tokenHandler(t),
					manifestHandler(t, http.MethodHead, manifestPath, http.StatusOK, digestHeader("sha256:")),
					bearerChallengeHandler(t, addr, "repository:test/image:pull"),
					manifestHandler(t, http.MethodGet, manifestPath, http.StatusOK, digestHeader("sha256:")),
				}
			},
			errContains:  "missing digest header and empty body",
			wantRequests: 5,
		},
		{
			name: "should fetch digest from HTTP registry with TLS skip",
			handlers: func(t *testing.T, _ string) []http.HandlerFunc {
				t.Helper()

				return []http.HandlerFunc{
					anonymousRegistryHandler(t),
					httpstub.CombineHandlers(
						httpstub.VerifyRequest(t, http.MethodHead, httpstub.Path(manifestPath)),
						httpstub.RespondWith(http.StatusOK, "", http.Header{ContentDigestHeader: {testDigestHash}}),
					),
				}
			},
			want:         true,
			wantRequests: 2,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			server := httpstub.New(t)
			server.AppendHandlers(tt.handlers(t, server.Addr())...)

			// The image's repo digest is for the stub's repository, so a missing
			// tag is not a local build.
			c := newRegistryContainer(server.Addr()+"/test/image:latest", server.Addr()+"/test/image@"+testDigestHash)

			got, _, err := CompareDigestWithRemote(newTestLogger(t), context.Background(),
				c, "token", auth.NewSession(registryConfig.Registry{TLSSkip: true}, ratelimit.New()))
			if tt.errContains != "" {
				require.ErrorContains(t, err, tt.errContains)
			} else {
				require.NoError(t, err)
			}

			assert.Equal(t, tt.want, got)

			if tt.wantRequests > 0 {
				assert.Len(t, server.ReceivedRequests(), tt.wantRequests)
			}
		})
	}
}

// TestCompareDigestWithRemote_hashesManifestWithoutDigestHeader verifies that
// when a registry doesn't send a digest on HEAD or GET, the comparison uses the
// sha256 of the manifest list it serves, so an image pulled from that list
// matches. A HEAD response whose digest header is missing or has no hash
// triggers the GET fallback.
func TestCompareDigestWithRemote_hashesManifestWithoutDigestHeader(t *testing.T) {
	t.Parallel()

	const manifestPath = "/v2/test/image/manifests/latest"

	tests := []struct {
		name string
		// headHeader is the HEAD response's header.
		headHeader http.Header
	}{
		{name: "digest header has no hash", headHeader: digestHeader("sha256:")},
		{name: "no digest header", headHeader: nil},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			server := httpstub.New(t)
			server.AppendHandlers(
				bearerChallengeHandler(t, server.Addr(), "repository:test/image:pull"),
				tokenHandler(t),
				manifestHandler(t, http.MethodHead, manifestPath, http.StatusOK, tt.headHeader),
				bearerChallengeHandler(t, server.Addr(), "repository:test/image:pull"),
				httpstub.CombineHandlers(
					httpstub.VerifyRequest(t, http.MethodGet, httpstub.Path(manifestPath)),
					httpstub.RespondWith(http.StatusOK, testManifestListBody, http.Header{
						"Content-Type": {"application/vnd.docker.distribution.manifest.list.v2+json"},
					}),
				),
			)

			c := newRegistryContainer(
				server.Addr()+"/test/image:latest",
				server.Addr()+"/test/image@sha256:"+sha256Hex(testManifestListBody),
			)

			match, remoteDigest, err := CompareDigestWithRemote(newTestLogger(t), t.Context(),
				c, "token", auth.NewSession(registryConfig.Registry{TLSSkip: true}, ratelimit.New()))
			require.NoError(t, err)
			assert.True(t, match)
			assert.Equal(t, "sha256:"+sha256Hex(testManifestListBody), remoteDigest)
		})
	}
}

// TestSameOrigin verifies which redirect targets count as the registry's own
// origin, so they may receive its token.
func TestSameOrigin(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		from string
		to   string
		want bool
	}{
		{name: "same scheme and host", from: "https://registry.example.com/v2/a", to: "https://registry.example.com/b?x=1", want: true},
		{name: "host case differs", from: "https://Registry.example.com/v2/a", to: "https://registry.example.com/b", want: true},
		{name: "another host", from: "https://registry.example.com/v2/a", to: "https://cdn.example.com/b"},
		{name: "another port", from: "https://registry.example.com/v2/a", to: "https://registry.example.com:8443/b"},
		{name: "explicit default https port", from: "https://registry.example.com/v2/a", to: "https://registry.example.com:443/b", want: true},
		{name: "explicit default http port", from: "http://registry.example.com:80/v2/a", to: "http://registry.example.com/b", want: true},
		{name: "same non-default port", from: "https://registry.example.com:8443/v2/a", to: "https://REGISTRY.example.com:8443/b", want: true},
		{name: "another non-default port", from: "https://registry.example.com:8443/v2/a", to: "https://registry.example.com:9443/b"},
		{name: "ipv6 host with default port", from: "https://[::1]/v2/a", to: "https://[::1]:443/b", want: true},
		{name: "http port on https", from: "https://registry.example.com/v2/a", to: "https://registry.example.com:80/b"},
		{name: "downgrade to http", from: "https://registry.example.com/v2/a", to: "http://registry.example.com/b"},
		{name: "unparseable target", from: "https://registry.example.com/v2/a", to: "http://[::1"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			assert.Equal(t, tt.want, sameOrigin(tt.from, tt.to))
		})
	}
}

// TestDigestLookup_fetch_redirectPastClientLimit verifies the retry Watchtower
// makes when a registry keeps redirecting a manifest request past the client's
// redirect limit. The retry goes to the redirect's whole URL, and it carries
// the registry token only when the redirect stays on the registry's origin.
func TestDigestLookup_fetch_redirectPastClientLimit(t *testing.T) {
	t.Parallel()

	const manifestPath = "/v2/test/image/manifests/latest"

	tests := []struct {
		name string
		// crossOrigin sends the last redirect to another server.
		crossOrigin bool
		// wantAuthorization is the Authorization header the redirect target expects.
		wantAuthorization string
	}{
		{name: "same origin keeps the token", wantAuthorization: "Bearer mock-token"},
		{name: "another origin gets no token", crossOrigin: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			registry := httpstub.New(t)
			other := httpstub.New(t)

			target := registry
			if tt.crossOrigin {
				target = other
			}

			// The client follows three redirects and returns the next one, so the
			// third hop's Location is the one Watchtower retries.
			redirect := func(location string) http.HandlerFunc {
				return httpstub.RespondWith(http.StatusTemporaryRedirect, "", http.Header{"Location": {location}})
			}
			registry.RouteToHandler(http.MethodGet, httpstub.Path(manifestPath), redirect("/hop1"))
			registry.RouteToHandler(http.MethodGet, httpstub.Path("/hop1"), redirect("/hop2"))
			registry.RouteToHandler(http.MethodGet, httpstub.Path("/hop2"),
				redirect("http://"+target.Addr()+"/final?sig=abc"))
			target.RouteToHandler(http.MethodGet, httpstub.Path("/final"), httpstub.CombineHandlers(
				httpstub.VerifyQuery(t, "sig=abc"),
				func(_ http.ResponseWriter, r *http.Request) {
					assert.Equal(t, tt.wantAuthorization, r.Header.Get("Authorization"))
				},
				httpstub.RespondWith(http.StatusOK, "", digestHeader(testDigestHash)),
			))
			registry.AppendHandlers(bearerChallengeHandlers(t, registry.Addr(), "repository:test/image:pull")...)

			c := newRegistryContainer(registry.Addr()+"/test/image:latest", testRepoDigest)

			got, err := fetchWithGet(t.Context(), t,
				c, "token", registryConfig.Registry{TLSSkip: true})
			require.NoError(t, err)
			assert.Equal(t, NormalizeDigest(newTestLogger(t), testDigestHash), got)
		})
	}
}

// TestDigestLookup_fetch_mirrorFailure verifies that a manifest request a
// mirror fails moves on to the next endpoint, so the registry gets its own
// challenge and never the mirror's token. This holds when the mirror's
// challenge redirects to another host or to the registry itself.
func TestDigestLookup_fetch_mirrorFailure(t *testing.T) {
	t.Parallel()

	const (
		manifestPath = "/v2/test/image/manifests/latest"
		scope        = "repository:test/image:pull"
	)

	// challengeTarget is the host the mirror's challenge redirects to.
	type challengeTarget int

	const (
		// challengeMirror keeps the challenge on the mirror.
		challengeMirror challengeTarget = iota
		// challengeOtherHost redirects it to another host, which also gets the
		// manifest request.
		challengeOtherHost
		// challengeRegistry redirects it to the registry, while the manifest
		// request stays on the mirror.
		challengeRegistry
	)

	tests := []struct {
		name      string
		challenge challengeTarget
		// registryRequests is how many requests the registry receives.
		registryRequests int
	}{
		{name: "mirror that challenges itself", challenge: challengeMirror, registryRequests: 2},
		{name: "mirror whose challenge redirects to another host", challenge: challengeOtherHost, registryRequests: 2},
		{name: "mirror whose challenge redirects to the registry", challenge: challengeRegistry, registryRequests: 4},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			registry := httpstub.New(t)
			mirror := httpstub.New(t)
			// manifestHost answers the mirror endpoint's manifest request.
			manifestHost := mirror

			switch tt.challenge {
			case challengeOtherHost:
				manifestHost = httpstub.New(t)
				mirror.AppendHandlers(challengeRedirectHandler(t, manifestHost.Addr()))
				manifestHost.AppendHandlers(bearerChallengeHandlers(t, manifestHost.Addr(), scope)...)
			case challengeRegistry:
				mirror.AppendHandlers(challengeRedirectHandler(t, registry.Addr()))
				registry.AppendHandlers(bearerChallengeHandlers(t, registry.Addr(), scope)...)
			default:
				mirror.AppendHandlers(bearerChallengeHandlers(t, mirror.Addr(), scope)...)
			}

			manifestHost.AppendHandlers(manifestHandler(t, http.MethodGet, manifestPath, http.StatusNotFound, nil))
			registry.AppendHandlers(
				anonymousRegistryHandler(t),
				httpstub.CombineHandlers(
					httpstub.VerifyRequest(t, http.MethodGet, httpstub.Path(manifestPath)),
					httpstub.VerifyHeader(t, http.Header{"Authorization": nil}),
					httpstub.RespondWith(http.StatusOK, "", digestHeader(testDigestHash)),
				),
			)

			c := newRegistryContainer(registry.Addr()+"/test/image:latest", testRepoDigest)

			got, err := fetchWithGet(t.Context(), t,
				c, "", registryConfig.Registry{TLSSkip: true}, mirror.Addr(), "")
			require.NoError(t, err)
			assert.Equal(t, NormalizeDigest(newTestLogger(t), testDigestHash), got)
			assert.Len(t, registry.ReceivedRequests(), tt.registryRequests,
				"the registry received an unexpected number of requests")
		})
	}
}

// TestDigestLookup_fetch_mirrorSameHostRedirect verifies that a mirror whose
// challenge redirects within the mirror gets the manifest request with the
// mirror's own scheme. The mirror serves plain HTTP while the registry
// configuration specifies HTTPS.
func TestDigestLookup_fetch_mirrorSameHostRedirect(t *testing.T) {
	t.Parallel()

	const manifestPath = "/v2/test/image/manifests/latest"

	registry := httpstub.New(t)
	mirror := httpstub.New(t)
	mirror.AppendHandlers(
		httpstub.CombineHandlers(
			httpstub.VerifyRequest(t, http.MethodGet, httpstub.Path("/v2/")),
			httpstub.RespondWith(http.StatusFound, "", http.Header{"Location": {"/v2/challenge"}}),
		),
		httpstub.CombineHandlers(
			httpstub.VerifyRequest(t, http.MethodGet, httpstub.Path("/v2/challenge")),
			httpstub.RespondWith(http.StatusOK, "", nil),
		),
		manifestHandler(t, http.MethodGet, manifestPath, http.StatusOK, digestHeader(testDigestHash)),
	)

	c := newRegistryContainer(registry.Addr()+"/test/image:latest", testRepoDigest)

	got, err := fetchWithGet(t.Context(), t,
		c, "", registryConfig.Registry{}, "http://"+mirror.Addr())
	require.NoError(t, err)
	assert.Equal(t, NormalizeDigest(newTestLogger(t), testDigestHash), got)
	assert.Empty(t, registry.ReceivedRequests(), "the registry received a request")
}

// TestDigestLookup_fetch_redirectHostFailure verifies that a manifest request
// the registry's redirect host refuses is retried once on the image registry,
// whose response determines the result.
func TestDigestLookup_fetch_redirectHostFailure(t *testing.T) {
	t.Parallel()

	const manifestPath = "/v2/test/image/manifests/latest"

	tests := []struct {
		name string
		// original answers the retry on the image registry.
		original http.HandlerFunc
		// wantErr is the error the fetch must return, nil for a digest.
		wantErr error
	}{
		{
			name:     "the registry serves the manifest",
			original: httpstub.RespondWith(http.StatusOK, "", digestHeader(testDigestHash)),
		},
		{
			name: "the registry rate limits the retry",
			original: httpstub.RespondWith(http.StatusTooManyRequests,
				"toomanyrequests: retry-after: 331.163µs, allowed: 44000/minute",
				http.Header{"Retry-After": {"7200"}}),
			wantErr: ratelimit.ErrRateLimited,
		},
		{
			name:     "the registry refuses the retry",
			original: httpstub.RespondWith(http.StatusUnauthorized, "", unauthorizedChallenge("insufficient_scope")),
			wantErr:  errRepositoryDenied,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			registry := httpstub.New(t)
			redirectHost := httpstub.New(t)

			registry.AppendHandlers(
				challengeRedirectHandler(t, redirectHost.Addr()),
				httpstub.CombineHandlers(
					httpstub.VerifyRequest(t, http.MethodGet, httpstub.Path(manifestPath)),
					tt.original,
				),
			)
			redirectHost.AppendHandlers(append(
				bearerChallengeHandlers(t, redirectHost.Addr(), "repository:test/image:pull"),
				manifestHandler(t, http.MethodGet, manifestPath, http.StatusUnauthorized, nil),
			)...)

			c := newRegistryContainer(registry.Addr()+"/test/image:latest", testRepoDigest)

			got, err := fetchWithGet(t.Context(), t,
				c, "", registryConfig.Registry{TLSSkip: true})
			if tt.wantErr != nil {
				require.ErrorIs(t, err, tt.wantErr)
				assert.Empty(t, got)

				return
			}

			require.NoError(t, err)
			assert.Equal(t, NormalizeDigest(newTestLogger(t), testDigestHash), got)
		})
	}
}

// TestDigestLookup_fetch_httpRedirectHost verifies that when an HTTPS registry
// redirects its challenge request to a plain HTTP host, the manifest request
// goes to that host over HTTP and a retry on the registry uses HTTPS.
func TestDigestLookup_fetch_httpRedirectHost(t *testing.T) {
	t.Parallel()

	const manifestPath = "/v2/test/image/manifests/latest"

	tests := []struct {
		name string
		// redirectStatus is the status code of the redirect host's response to
		// the manifest request.
		redirectStatus int
		// retried reports whether the lookup retries the manifest request on
		// the registry.
		retried bool
	}{
		{name: "the redirect host serves the manifest", redirectStatus: http.StatusOK},
		{name: "the registry serves the retry", redirectStatus: http.StatusNotFound, retried: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			registry := httpstub.NewTLS(t)
			redirectHost := httpstub.New(t)

			registry.AppendHandlers(challengeRedirectHandler(t, redirectHost.Addr()))
			redirectHost.AppendHandlers(append(
				bearerChallengeHandlers(t, redirectHost.Addr(), "repository:test/image:pull"),
				manifestHandler(t, http.MethodGet, manifestPath, tt.redirectStatus, digestHeader(testDigestHash)),
			)...)

			if tt.retried {
				registry.AppendHandlers(manifestHandler(t, http.MethodGet, manifestPath, http.StatusOK, digestHeader(testDigestHash)))
			}

			c := newRegistryContainer(registry.Addr()+"/test/image:latest", testRepoDigest)

			lookup, release, err := newDigestLookup(newTestLogger(t), t.Context(), c, "", auth.NewSession(registryConfig.Registry{}, ratelimit.New()), "", nil)
			require.NoError(t, err)

			defer release()

			// The stub's client has the registry's test certificate in its
			// root pool.
			lookup.client = registry.Client()

			got, err := lookup.fetch(t.Context(), http.MethodGet)
			require.NoError(t, err)
			assert.Equal(t, NormalizeDigest(newTestLogger(t), testDigestHash), got)
		})
	}
}

// TestCompareDigestWithRemote_redirectedChallenge verifies that when the
// registry redirects the /v2/ challenge to another host, the comparison sends
// its HEAD request to that host.
func TestCompareDigestWithRemote_redirectedChallenge(t *testing.T) {
	t.Parallel()

	server := httpstub.New(t)
	redirectServer := httpstub.New(t)

	server.AppendHandlers(
		challengeRedirectHandler(t, redirectServer.Addr()),
	)
	redirectServer.AppendHandlers(
		append(bearerChallengeHandlers(t, redirectServer.Addr(), "repository:test/image:pull"),
			httpstub.CombineHandlers(
				httpstub.VerifyRequest(t, http.MethodHead, httpstub.Path("/v2/test/image/manifests/latest")),
				httpstub.RespondWith(http.StatusOK, "", http.Header{ContentDigestHeader: {testDigestHash}}),
			),
		)...,
	)

	c := newRegistryContainer(server.Addr()+"/test/image:latest", testRepoDigest)

	got, _, err := CompareDigestWithRemote(newTestLogger(t), context.Background(),
		c, "token", auth.NewSession(registryConfig.Registry{TLSSkip: true}, ratelimit.New()))
	require.NoError(t, err)
	assert.True(t, got)
}

// TestCompareDigestWithRemote_redirectedChallengeHeadRetry verifies that a
// 401 or 404 from the host the challenge redirected to is retried with HEAD on
// the registry's own host, whose response decides the check without a GET.
func TestCompareDigestWithRemote_redirectedChallengeHeadRetry(t *testing.T) {
	t.Parallel()

	const manifestPath = "/v2/test/image/manifests/latest"

	tests := []struct {
		name string
		// status is the redirect host's response to the HEAD request.
		status int
		// originalStatus is the registry's response to the HEAD retry.
		originalStatus int
		// wantErr is the error the check must return, nil for a match.
		wantErr error
	}{
		{name: "401 from the redirect host", status: http.StatusUnauthorized, originalStatus: http.StatusOK},
		{name: "404 from the redirect host", status: http.StatusNotFound, originalStatus: http.StatusOK},
		{
			name:           "404 from both hosts",
			status:         http.StatusNotFound,
			originalStatus: http.StatusNotFound,
			wantErr:        errManifestNotFound,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			server := httpstub.New(t)
			redirectServer := httpstub.New(t)

			server.AppendHandlers(
				challengeRedirectHandler(t, redirectServer.Addr()),
				manifestHandler(t, http.MethodHead, manifestPath, tt.originalStatus, digestHeader(testDigestHash)),
			)
			redirectServer.AppendHandlers(
				append(bearerChallengeHandlers(t, redirectServer.Addr(), "repository:test/image:pull"),
					manifestHandler(t, http.MethodHead, manifestPath, tt.status, nil),
				)...,
			)

			c := newRegistryContainer(server.Addr()+"/test/image:latest", server.Addr()+"/test/image@"+testDigestHash)

			match, remoteDigest, err := CompareDigestWithRemote(newTestLogger(t), t.Context(),
				c, "", auth.NewSession(registryConfig.Registry{TLSSkip: true}, ratelimit.New()))
			assert.Len(t, server.ReceivedRequests(), 2)
			assert.Len(t, redirectServer.ReceivedRequests(), 3)

			if tt.wantErr != nil {
				require.ErrorIs(t, err, tt.wantErr)
				assert.False(t, match)
				assert.Empty(t, remoteDigest)

				return
			}

			require.NoError(t, err)
			assert.True(t, match)
			assert.Equal(t, testDigestHash, remoteDigest)
		})
	}
}

// TestCompareDigestWithRemote verifies that a registry digest that differs from
// the local one is a mismatch and is returned as the remote digest.
func TestCompareDigestWithRemote(t *testing.T) {
	t.Parallel()

	const remoteHash = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"

	server := httpstub.New(t)
	server.AppendHandlers(
		anonymousRegistryHandler(t),
		manifestHandler(t, http.MethodHead, "/v2/myapp/manifests/latest", http.StatusOK, digestHeader("sha256:"+remoteHash)),
	)

	c := newRegistryContainer(server.Addr()+"/myapp:latest",
		"registry.example.com/myapp@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")

	match, remoteDigest, err := CompareDigestWithRemote(newTestLogger(t), context.Background(),
		c, "", auth.NewSession(registryConfig.Registry{}, ratelimit.New()), server.URL())
	require.NoError(t, err)
	assert.False(t, match)
	assert.Equal(t, "sha256:"+remoteHash, remoteDigest)
}

// TestCompareDigestWithRemote_MirrorHeadFailure verifies that a mirror whose
// HEAD request gives no digest does not stop the next endpoint's HEAD request.
// Docker Hub does not count HEAD requests toward its pull rate limit, so the
// GET fallback runs only after every endpoint's HEAD has failed.
//
// When an endpoint asked for the fallback and a later one fails outright, the
// fallback still runs. A mirror that answers GET can then serve a check while
// the registry is unreachable. A request a stub has no handler for fails the
// test, which makes the cases also prove which requests were not sent.
func TestCompareDigestWithRemote_MirrorHeadFailure(t *testing.T) {
	t.Parallel()

	const manifestPath = "/v2/test/image/manifests/latest"

	tests := []struct {
		name string
		// mirror returns the mirror's handlers, in request order.
		mirror func(t *testing.T) []http.HandlerFunc
		// registry returns the image registry's handlers, in request order. A nil
		// registry leaves the image on an address that refuses connections.
		registry func(t *testing.T) []http.HandlerFunc
	}{
		{
			name: "mirror rejects HEAD and the registry answers it",
			mirror: func(t *testing.T) []http.HandlerFunc {
				t.Helper()

				return []http.HandlerFunc{
					anonymousRegistryHandler(t),
					manifestHandler(t, http.MethodHead, manifestPath, http.StatusUnauthorized, nil),
				}
			},
			registry: func(t *testing.T) []http.HandlerFunc {
				t.Helper()

				return []http.HandlerFunc{
					anonymousRegistryHandler(t),
					manifestHandler(t, http.MethodHead, manifestPath, http.StatusOK, digestHeader(testDigestHash)),
				}
			},
		},
		{
			name: "mirror HEAD digest has no hash and the registry answers HEAD",
			mirror: func(t *testing.T) []http.HandlerFunc {
				t.Helper()

				return []http.HandlerFunc{
					anonymousRegistryHandler(t),
					manifestHandler(t, http.MethodHead, manifestPath, http.StatusOK, digestHeader("sha256:")),
				}
			},
			registry: func(t *testing.T) []http.HandlerFunc {
				t.Helper()

				return []http.HandlerFunc{
					anonymousRegistryHandler(t),
					manifestHandler(t, http.MethodHead, manifestPath, http.StatusOK, digestHeader(testDigestHash)),
				}
			},
		},
		{
			name: "every HEAD digest has no hash so the mirror answers GET",
			mirror: func(t *testing.T) []http.HandlerFunc {
				t.Helper()

				return []http.HandlerFunc{
					anonymousRegistryHandler(t),
					manifestHandler(t, http.MethodHead, manifestPath, http.StatusOK, digestHeader("sha256:")),
					anonymousRegistryHandler(t),
					manifestHandler(t, http.MethodGet, manifestPath, http.StatusOK, digestHeader(testDigestHash)),
				}
			},
			registry: func(t *testing.T) []http.HandlerFunc {
				t.Helper()

				return []http.HandlerFunc{
					anonymousRegistryHandler(t),
					manifestHandler(t, http.MethodHead, manifestPath, http.StatusOK, digestHeader("sha256:")),
				}
			},
		},
		{
			name: "every HEAD fails so the registry answers GET",
			mirror: func(t *testing.T) []http.HandlerFunc {
				t.Helper()

				return []http.HandlerFunc{
					anonymousRegistryHandler(t),
					manifestHandler(t, http.MethodHead, manifestPath, http.StatusInternalServerError, nil),
					anonymousRegistryHandler(t),
					manifestHandler(t, http.MethodGet, manifestPath, http.StatusInternalServerError, nil),
				}
			},
			registry: func(t *testing.T) []http.HandlerFunc {
				t.Helper()

				return []http.HandlerFunc{
					anonymousRegistryHandler(t),
					manifestHandler(t, http.MethodHead, manifestPath, http.StatusInternalServerError, nil),
					anonymousRegistryHandler(t),
					manifestHandler(t, http.MethodGet, manifestPath, http.StatusOK, digestHeader(testDigestHash)),
				}
			},
		},
		{
			name: "mirror rejects HEAD and the registry's HEAD has no digest header so the mirror answers GET",
			mirror: func(t *testing.T) []http.HandlerFunc {
				t.Helper()

				return []http.HandlerFunc{
					anonymousRegistryHandler(t),
					manifestHandler(t, http.MethodHead, manifestPath, http.StatusServiceUnavailable, nil),
					anonymousRegistryHandler(t),
					manifestHandler(t, http.MethodGet, manifestPath, http.StatusOK, digestHeader(testDigestHash)),
				}
			},
			registry: func(t *testing.T) []http.HandlerFunc {
				t.Helper()

				return []http.HandlerFunc{
					anonymousRegistryHandler(t),
					manifestHandler(t, http.MethodHead, manifestPath, http.StatusOK, nil),
				}
			},
		},
		{
			name: "mirror fails and the registry's HEAD has no digest header so the registry answers GET",
			mirror: func(t *testing.T) []http.HandlerFunc {
				t.Helper()

				return []http.HandlerFunc{
					anonymousRegistryHandler(t),
					manifestHandler(t, http.MethodHead, manifestPath, http.StatusServiceUnavailable, nil),
					anonymousRegistryHandler(t),
					manifestHandler(t, http.MethodGet, manifestPath, http.StatusServiceUnavailable, nil),
				}
			},
			registry: func(t *testing.T) []http.HandlerFunc {
				t.Helper()

				return []http.HandlerFunc{
					anonymousRegistryHandler(t),
					manifestHandler(t, http.MethodHead, manifestPath, http.StatusOK, nil),
					anonymousRegistryHandler(t),
					manifestHandler(t, http.MethodGet, manifestPath, http.StatusOK, digestHeader(testDigestHash)),
				}
			},
		},
		{
			name: "mirror rejects HEAD while the registry is unreachable so the mirror answers GET",
			mirror: func(t *testing.T) []http.HandlerFunc {
				t.Helper()

				return []http.HandlerFunc{
					anonymousRegistryHandler(t),
					manifestHandler(t, http.MethodHead, manifestPath, http.StatusMethodNotAllowed, nil),
					anonymousRegistryHandler(t),
					manifestHandler(t, http.MethodGet, manifestPath, http.StatusOK, digestHeader(testDigestHash)),
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			mirror := httpstub.New(t)
			mirror.AppendHandlers(tt.mirror(t)...)

			// Port 1 on the loopback address refuses connections, so the
			// registry's challenge fails without a server.
			registryAddr := "127.0.0.1:1"

			if tt.registry != nil {
				registry := httpstub.New(t)
				registry.AppendHandlers(tt.registry(t)...)
				registryAddr = registry.Addr()
			}

			c := newRegistryContainer(registryAddr+"/test/image:latest", testRepoDigest)

			match, remoteDigest, err := CompareDigestWithRemote(newTestLogger(t), context.Background(),
				c, "", auth.NewSession(registryConfig.Registry{TLSSkip: true}, ratelimit.New()), mirror.Addr(), "")
			require.NoError(t, err)
			assert.True(t, match)
			assert.Equal(t, testDigestHash, remoteDigest)
		})
	}
}

// TestCompareDigestWithRemote_tokenFailure verifies that the GET fallback first
// sends a HEAD request to an endpoint whose token request failed in the HEAD
// round. Docker Hub does not count HEAD requests toward its pull limit, so the
// GET request is sent only when that HEAD response also triggers the fallback,
// as a failed HEAD request or one without a digest header does. The mirror's
// HEAD response triggers the fallback, and the registry's first challenge
// fails.
func TestCompareDigestWithRemote_tokenFailure(t *testing.T) {
	t.Parallel()

	const manifestPath = "/v2/test/image/manifests/latest"

	tests := []struct {
		name string
		// responses returns the registry's handlers after its first successful
		// challenge, in request order.
		responses func(t *testing.T) []http.HandlerFunc
	}{
		{
			name: "HEAD response contains the digest",
			responses: func(t *testing.T) []http.HandlerFunc {
				t.Helper()

				return []http.HandlerFunc{
					manifestHandler(t, http.MethodHead, manifestPath, http.StatusOK, digestHeader(testDigestHash)),
				}
			},
		},
		{
			name: "HEAD response triggers the fallback",
			responses: func(t *testing.T) []http.HandlerFunc {
				t.Helper()

				return []http.HandlerFunc{
					manifestHandler(t, http.MethodHead, manifestPath, http.StatusServiceUnavailable, nil),
					anonymousRegistryHandler(t),
					manifestHandler(t, http.MethodGet, manifestPath, http.StatusOK, digestHeader(testDigestHash)),
				}
			},
		},
		{
			name: "HEAD response has no digest header",
			responses: func(t *testing.T) []http.HandlerFunc {
				t.Helper()

				return []http.HandlerFunc{
					manifestHandler(t, http.MethodHead, manifestPath, http.StatusOK, nil),
					anonymousRegistryHandler(t),
					manifestHandler(t, http.MethodGet, manifestPath, http.StatusOK, digestHeader(testDigestHash)),
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			mirror := failingMirror(t, manifestPath)
			responses := tt.responses(t)

			registry := httpstub.New(t)
			registry.AppendHandlers(
				httpstub.CombineHandlers(
					httpstub.VerifyRequest(t, http.MethodGet, httpstub.Path("/v2/")),
					httpstub.RespondWith(http.StatusInternalServerError, "", nil),
				),
				anonymousRegistryHandler(t),
			)
			registry.AppendHandlers(responses...)

			c := newRegistryContainer(registry.Addr()+"/test/image:latest", testRepoDigest)

			match, remoteDigest, err := CompareDigestWithRemote(newTestLogger(t), t.Context(),
				c, "", auth.NewSession(registryConfig.Registry{TLSSkip: true}, ratelimit.New()), mirror.Addr(), "")
			require.NoError(t, err)
			assert.True(t, match)
			assert.Equal(t, testDigestHash, remoteDigest)
			assert.Len(t, registry.ReceivedRequests(), 2+len(responses))
		})
	}
}

// TestCompareDigestWithRemote_noRegistryHost verifies that a digest check
// fails before any request when the image reference names no registry host to
// build a manifest URL from.
func TestCompareDigestWithRemote_noRegistryHost(t *testing.T) {
	t.Parallel()

	c := newRegistryContainer("a_b.example.com/repo:tag", testRepoDigest)

	_, _, err := CompareDigestWithRemote(newTestLogger(t), t.Context(),
		c, "", auth.NewSession(registryConfig.Registry{}, ratelimit.New()))
	require.ErrorIs(t, err, auth.ErrMissingRegistryHost)
}

// TestFetchDigestForTag_noRegistryHost verifies that a release tag lookup fails
// before any request when the image reference names no registry host to build
// a manifest URL from.
func TestFetchDigestForTag_noRegistryHost(t *testing.T) {
	t.Parallel()

	c := newRegistryContainer("a_b.example.com/repo:tag", testRepoDigest)

	_, err := FetchDigestForTag(newTestLogger(t), t.Context(),
		c, "", "v1.0.0", auth.NewSession(registryConfig.Registry{}, ratelimit.New()))
	require.ErrorIs(t, err, auth.ErrMissingRegistryHost)
}

// TestCompareDigestWithRemote_unreachableEndpoint verifies that the GET
// fallback sends no request to an endpoint whose request received no response
// in the HEAD round. A check behind a failing mirror then waits for one failed
// connection to the registry rather than two. The registry closes every
// connection it accepts.
func TestCompareDigestWithRemote_unreachableEndpoint(t *testing.T) {
	t.Parallel()

	const manifestPath = "/v2/test/image/manifests/latest"

	mirror := failingMirror(t, manifestPath)

	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })

	var accepted atomic.Int32

	go func() {
		for {
			conn, acceptErr := listener.Accept()
			if acceptErr != nil {
				return
			}

			accepted.Add(1)

			_ = conn.Close()
		}
	}()

	c := newRegistryContainer(listener.Addr().String()+"/test/image:latest", testRepoDigest)

	match, _, err := CompareDigestWithRemote(newTestLogger(t), t.Context(),
		c, "", auth.NewSession(registryConfig.Registry{TLSSkip: true}, ratelimit.New()), mirror.Addr(), "")
	require.ErrorIs(t, err, auth.ErrRequestFailed, "the error is the registry's failed connection")
	assert.False(t, match)
	assert.Equal(t, int32(1), accepted.Load())
}

// TestCompareDigestWithRemote_mirrorNotFoundOrRefused verifies that the GET
// fallback sends no request to a mirror whose HEAD response was a 404 or a
// refusal of the repository, since a GET request would receive the same
// response. The registry's HEAD response triggers the fallback, and its GET
// response contains the digest. A GET request to the mirror has no handler.
func TestCompareDigestWithRemote_mirrorNotFoundOrRefused(t *testing.T) {
	t.Parallel()

	const manifestPath = "/v2/test/image/manifests/latest"

	tests := []struct {
		name string
		// header is the mirror's HEAD response header.
		header http.Header
		// status is the mirror's HEAD response status.
		status int
	}{
		{name: "mirror returns 404", header: nil, status: http.StatusNotFound},
		{
			name:   "mirror refuses the repository",
			header: unauthorizedChallenge("insufficient_scope"),
			status: http.StatusUnauthorized,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			mirror := httpstub.New(t)
			mirror.AppendHandlers(
				anonymousRegistryHandler(t),
				manifestHandler(t, http.MethodHead, manifestPath, tt.status, tt.header),
			)

			registry := httpstub.New(t)
			registry.AppendHandlers(
				anonymousRegistryHandler(t),
				manifestHandler(t, http.MethodHead, manifestPath, http.StatusServiceUnavailable, nil),
				anonymousRegistryHandler(t),
				manifestHandler(t, http.MethodGet, manifestPath, http.StatusOK, digestHeader(testDigestHash)),
			)

			c := newRegistryContainer(registry.Addr()+"/test/image:latest", testRepoDigest)

			match, remoteDigest, err := CompareDigestWithRemote(newTestLogger(t), t.Context(),
				c, "", auth.NewSession(registryConfig.Registry{TLSSkip: true}, ratelimit.New()), mirror.Addr(), "")
			require.NoError(t, err)
			assert.True(t, match)
			assert.Equal(t, testDigestHash, remoteDigest)
			assert.Len(t, mirror.ReceivedRequests(), 2)
		})
	}
}

// TestCompareDigestWithRemote_SkipsInvalidEndpoint verifies that a registry
// endpoint override that is not a host is skipped for the next endpoint
// without a request to it.
func TestCompareDigestWithRemote_SkipsInvalidEndpoint(t *testing.T) {
	t.Parallel()

	const remoteHash = "sha256:abcdef1234567890abcdef1234567890abcdef1234567890abcdef1234567890"

	server := httpstub.New(t)
	server.AppendHandlers(
		anonymousRegistryHandler(t),
		manifestHandler(t, http.MethodHead, "/v2/myapp/manifests/latest", http.StatusOK, digestHeader(remoteHash)),
	)

	c := newRegistryContainer(server.Addr()+"/myapp:latest", "registry.example.com/myapp@"+remoteHash)

	match, _, err := CompareDigestWithRemote(newTestLogger(t), context.Background(),
		c, "", auth.NewSession(registryConfig.Registry{}, ratelimit.New()), "bad host", server.URL())
	require.NoError(t, err)
	assert.True(t, match)
	assert.Len(t, server.ReceivedRequests(), 2)
}

// TestCompareDigestWithRemote_Head429DoesNotFallBackToGET verifies that a rate
// limited HEAD request returns the rate limit error instead of retrying the
// manifest with GET, which would spend more of the registry's quota.
func TestCompareDigestWithRemote_Head429DoesNotFallBackToGET(t *testing.T) {
	t.Parallel()

	server := httpstub.New(t)
	server.AppendHandlers(
		anonymousRegistryHandler(t),
		httpstub.CombineHandlers(
			httpstub.VerifyRequest(t, http.MethodHead, httpstub.Path("/v2/linuxserver/radarr/manifests/latest")),
			httpstub.RespondWith(http.StatusTooManyRequests,
				"toomanyrequests: retry-after: 331.163µs, allowed: 44000/minute",
				http.Header{"Retry-After": {"7200"}}),
		),
	)

	c := newRegistryContainer(server.Addr()+"/linuxserver/radarr:latest",
		"lscr.io/linuxserver/radarr@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")

	match, _, err := CompareDigestWithRemote(newTestLogger(t), context.Background(),
		c, "", auth.NewSession(registryConfig.Registry{TLSSkip: true}, ratelimit.New()), server.URL())
	require.ErrorIs(t, err, ratelimit.ErrRateLimited)
	assert.False(t, match)
}

// TestCompareDigestWithRemote_429DoesNotContinueToNextEndpoint verifies that a
// 429 from one endpoint aborts the endpoint loop instead of trying the next
// mirror.
func TestCompareDigestWithRemote_429DoesNotContinueToNextEndpoint(t *testing.T) {
	t.Parallel()

	const manifestPath = "/v2/linuxserver/radarr/manifests/latest"

	primary := httpstub.New(t)
	primary.AppendHandlers(
		append(bearerChallengeHandlers(t, primary.Addr(), "repository:linuxserver/radarr:pull"),
			httpstub.CombineHandlers(
				httpstub.VerifyRequest(t, http.MethodHead, httpstub.Path(manifestPath)),
				httpstub.RespondWith(http.StatusTooManyRequests,
					"toomanyrequests: retry-after: 331.163µs, allowed: 44000/minute",
					http.Header{"Retry-After": {"7200"}}),
			),
		)...,
	)

	// The mirror has no handlers, so any request to it fails the test.
	mirror := httpstub.New(t)

	c := newRegistryContainer(primary.Addr()+"/linuxserver/radarr:latest",
		"lscr.io/linuxserver/radarr@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")

	match, _, err := CompareDigestWithRemote(newTestLogger(t), context.Background(),
		c, "", auth.NewSession(registryConfig.Registry{TLSSkip: true}, ratelimit.New()), primary.URL(), mirror.URL())
	require.ErrorIs(t, err, ratelimit.ErrRateLimited)
	assert.False(t, match)
	assert.Len(t, primary.ReceivedRequests(), 3)
	assert.Empty(t, mirror.ReceivedRequests())
}

// TestTokenService_SeparatesTestsSharingATokenURL verifies that two tests
// whose stub registries name the same token URL each get their own token.
//
// The subtests run one after the other against one token host, as two tests do
// when the second gets a closed stub's port. The process-wide token cache would
// hand the second subtest the first one's token if both sent the same service
// name, and the token host would see one request instead of two. Run at once,
// both subtests would miss the cache whatever their names, so the test does not
// run in parallel.
func TestTokenService_SeparatesTestsSharingATokenURL(t *testing.T) {
	const (
		manifestPath = "/v2/test/image/manifests/latest"
		scope        = "repository:test/image:pull"
	)

	tokenHost := httpstub.New(t)
	tokenHost.AppendHandlers(tokenHandler(t), tokenHandler(t))

	for _, name := range []string{"first test", "second test"} {
		t.Run(name, func(t *testing.T) {
			registry := httpstub.New(t)
			registry.AppendHandlers(
				bearerChallengeHandler(t, tokenHost.Addr(), scope),
				manifestHandler(t, http.MethodHead, manifestPath, http.StatusOK, digestHeader(testDigestHash)),
			)

			c := newRegistryContainer(registry.Addr()+"/test/image:latest", testRepoDigest)

			match, _, err := CompareDigestWithRemote(newTestLogger(t), context.Background(),
				c, "", auth.NewSession(registryConfig.Registry{TLSSkip: true}, ratelimit.New()))
			require.NoError(t, err)
			assert.True(t, match)
		})
	}

	requests := tokenHost.ReceivedRequests()
	require.Len(t, requests, 2, "a test reused another test's cached token")

	first := requests[0].URL.Query().Get("service")
	second := requests[1].URL.Query().Get("service")

	assert.NotEmpty(t, first)
	assert.NotEmpty(t, second)
	assert.NotEqual(t, first, second, "both tests sent the same token service")
}

// TestCompareDigestWithRemote_UnauthorizedIsError verifies that a registry
// that answers the manifest request with a 401 that names no refused scope
// produces an error, not an empty digest that marks the image as out of date
// and causes a pull.
//
// Its token host only issues the token and gets no manifest request.
func TestCompareDigestWithRemote_UnauthorizedIsError(t *testing.T) {
	t.Parallel()

	const (
		manifestPath = "/v2/linuxserver/radarr/manifests/latest"
		scope        = "repository:linuxserver/radarr:pull"
	)

	// A manifest request to the token host has no handler and fails the test.
	tokenHost := httpstub.New(t)
	tokenHost.AppendHandlers(tokenHandler(t))

	// The registry sends clients to the token host and rejects manifest requests.
	registry := httpstub.New(t)
	registry.AppendHandlers(
		bearerChallengeHandler(t, tokenHost.Addr(), scope),
		manifestHandler(t, http.MethodHead, manifestPath, http.StatusUnauthorized, nil),
		bearerChallengeHandler(t, tokenHost.Addr(), scope),
		manifestHandler(t, http.MethodGet, manifestPath, http.StatusUnauthorized, nil),
	)

	c := newRegistryContainer(registry.Addr()+"/linuxserver/radarr:latest",
		registry.Addr()+"/linuxserver/radarr@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")

	match, remoteDigest, err := CompareDigestWithRemote(newTestLogger(t), context.Background(),
		c, "", auth.NewSession(registryConfig.Registry{TLSSkip: true}, ratelimit.New()))
	require.ErrorIs(t, err, errInvalidRegistryResponse)
	assert.False(t, match)
	assert.Empty(t, remoteDigest)
	assert.Len(t, tokenHost.ReceivedRequests(), 1)
}

// TestCompareDigestWithRemote_HeadRejectedFallsBackToGet verifies that when a
// registry rejects HEAD manifest requests, the check falls back to GET, which
// returns the digest.
func TestCompareDigestWithRemote_HeadRejectedFallsBackToGet(t *testing.T) {
	t.Parallel()

	const (
		manifestPath = "/v2/linuxserver/radarr/manifests/latest"
		remote       = "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	)

	registry := httpstub.New(t)
	registry.AppendHandlers(
		append(bearerChallengeHandlers(t, registry.Addr(), "repository:linuxserver/radarr:pull"),
			manifestHandler(t, http.MethodHead, manifestPath, http.StatusUnauthorized, nil),
			bearerChallengeHandler(t, registry.Addr(), "repository:linuxserver/radarr:pull"),
			httpstub.CombineHandlers(
				httpstub.VerifyRequest(t, http.MethodGet, httpstub.Path(manifestPath)),
				httpstub.RespondWith(http.StatusOK, `{"schemaVersion":2}`, http.Header{
					ContentDigestHeader: {remote},
					"Content-Type":      {"application/vnd.oci.image.index.v1+json"},
				}),
			),
		)...,
	)

	c := newRegistryContainer(registry.Addr()+"/linuxserver/radarr:latest",
		registry.Addr()+"/linuxserver/radarr@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")

	match, remoteDigest, err := CompareDigestWithRemote(newTestLogger(t), context.Background(),
		c, "", auth.NewSession(registryConfig.Registry{TLSSkip: true}, ratelimit.New()))
	require.NoError(t, err)
	assert.False(t, match)
	assert.Equal(t, remote, remoteDigest)
}

// TestFetchDigestForTag verifies that a release tag probe returns the tag's
// digest, an empty digest for a tag the registry does not have, and an error
// for a HEAD response that answers neither.
//
// A failed probe stays inconclusive for the caller, which retries it later. An
// empty digest is a definite miss the caller can cache.
func TestFetchDigestForTag(t *testing.T) {
	t.Parallel()

	const manifestPath = "/v2/test/image/manifests/v1.2.3"

	tests := []struct {
		name string
		// manifest answers the HEAD request for the tag.
		manifest http.HandlerFunc
		want     string
		wantErr  error
	}{
		{
			name:     "digest of the tag",
			manifest: httpstub.RespondWith(http.StatusOK, "", digestHeader(testDigestHash)),
			want:     NormalizeDigest(newNopLogger(), testDigestHash),
		},
		{
			name:     "a missing tag",
			manifest: httpstub.RespondWith(http.StatusNotFound, "", nil),
			want:     "",
		},
		{
			name:     "a 401 without a refused scope",
			manifest: httpstub.RespondWith(http.StatusUnauthorized, "", unauthorizedChallenge("invalid_token")),
			wantErr:  errInvalidRegistryResponse,
		},
		{
			name:     "a server error",
			manifest: httpstub.RespondWith(http.StatusInternalServerError, "", nil),
			wantErr:  errInvalidRegistryResponse,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			registry := httpstub.New(t)
			registry.AppendHandlers(
				anonymousRegistryHandler(t),
				httpstub.CombineHandlers(
					httpstub.VerifyRequest(t, http.MethodHead, httpstub.Path(manifestPath)),
					tt.manifest,
				),
			)

			c := newRegistryContainer(registry.Addr()+"/test/image:latest", testRepoDigest)

			got, err := FetchDigestForTag(newTestLogger(t), t.Context(),
				c, "", "v1.2.3", auth.NewSession(registryConfig.Registry{TLSSkip: true}, ratelimit.New()))
			if tt.wantErr != nil {
				require.ErrorIs(t, err, tt.wantErr)
				assert.Empty(t, got)

				return
			}

			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

// TestFetchDigestForTag_MirrorHeadFailure verifies that the registry's 404
// for a tag is a definite miss after a mirror's HEAD request failed.
//
// The mirror's failure asks for the GET fallback, but a GET to the registry
// would get the same 404. The probe also sends no GET, which the stubs prove by
// failing a request they have no handler for.
func TestFetchDigestForTag_MirrorHeadFailure(t *testing.T) {
	t.Parallel()

	const manifestPath = "/v2/test/image/manifests/v1.2.3"

	mirror := httpstub.New(t)
	mirror.AppendHandlers(
		anonymousRegistryHandler(t),
		manifestHandler(t, http.MethodHead, manifestPath, http.StatusServiceUnavailable, nil),
	)

	registry := httpstub.New(t)
	registry.AppendHandlers(
		anonymousRegistryHandler(t),
		manifestHandler(t, http.MethodHead, manifestPath, http.StatusNotFound, nil),
	)

	c := newRegistryContainer(registry.Addr()+"/test/image:latest", testRepoDigest)

	got, err := FetchDigestForTag(newTestLogger(t), t.Context(),
		c, "", "v1.2.3", auth.NewSession(registryConfig.Registry{TLSSkip: true}, ratelimit.New()), mirror.Addr(), "")
	require.NoError(t, err)
	assert.Empty(t, got)
}

// TestCompareDigestWithRemote_MirrorRefusalIsNotLocalOnly verifies that a
// mirror's refusal of a single-component name does not make the image
// local-only.
//
// The next endpoint serves the manifest, so the image matches and is probed
// again on the next check.
func TestCompareDigestWithRemote_MirrorRefusalIsNotLocalOnly(t *testing.T) {
	clearLocalOnlyImageCache()
	t.Cleanup(clearLocalOnlyImageCache)

	const manifestPath = "/v2/library/atlas-badgerdb/manifests/latest"

	mirror := httpstub.New(t)
	registry := httpstub.New(t)

	for range 2 {
		mirror.AppendHandlers(refusedProbeHandlers(t, manifestPath)...)
		registry.AppendHandlers(
			anonymousRegistryHandler(t),
			manifestHandler(t, http.MethodHead, manifestPath, http.StatusOK, digestHeader(testLocalDigest)),
		)
	}

	for range 2 {
		match, remoteDigest, err := CompareDigestWithRemote(newTestLogger(t), context.Background(),
			newLocalOnlyContainer(""), "", auth.NewSession(registryConfig.Registry{TLSSkip: true}, ratelimit.New()),
			mirror.Addr(), registry.Addr())
		require.NoError(t, err)
		assert.True(t, match)
		assert.Equal(t, testLocalDigest, remoteDigest)
	}

	assert.Len(t, mirror.ReceivedRequests(), 4, "the refused image was cached as local-only")
	assert.Len(t, registry.ReceivedRequests(), 4)
}

// TestCompareDigestWithRemote_LocalOnlyRefused is a regression test for
// locally built images (e.g. atlas-badgerdb) that have non-empty registry-less
// RepoDigests.
//
// A registry that refuses the repository leaves the image up to date with no
// error. Callers then skip the pull without logging "Digest retrieval failed,
// falling back to full pull".
func TestCompareDigestWithRemote_LocalOnlyRefused(t *testing.T) {
	clearLocalOnlyImageCache()
	t.Cleanup(clearLocalOnlyImageCache)

	server := httpstub.New(t)
	server.AppendHandlers(refusedProbeHandlers(t, "/v2/library/atlas-badgerdb/manifests/latest")...)

	match, remoteDigest, err := CompareDigestWithRemote(newTestLogger(t), context.Background(),
		newLocalOnlyContainer(""), "", auth.NewSession(registryConfig.Registry{TLSSkip: true}, ratelimit.New()), server.Addr())
	require.ErrorIs(t, err, ErrLocalOnlyImage)
	assert.False(t, match)
	assert.Empty(t, remoteDigest)
	assert.Len(t, server.ReceivedRequests(), 2)
}

// TestCompareDigestWithRemote_unservedImage verifies that an image the
// registry never served under its name is a local build when the registry
// responds with a 404 or refuses its repository, also to the GET fallback.
// The verdict is not cached, even for a refused single-component name.
func TestCompareDigestWithRemote_unservedImage(t *testing.T) {
	const manifestPath = "/v2/local/app/manifests/latest"

	tests := []struct {
		name string
		// probe returns the registry's handlers for one check.
		probe func(t *testing.T) []http.HandlerFunc
		// imageName is the container's image name.
		imageName string
		// repoDigests holds none for the image's repository.
		repoDigests []string
		// wantRequests is the number of requests two checks send.
		wantRequests int
	}{
		{
			name: "missing manifest",
			probe: func(t *testing.T) []http.HandlerFunc {
				t.Helper()

				return []http.HandlerFunc{
					anonymousRegistryHandler(t),
					manifestHandler(t, http.MethodHead, manifestPath, http.StatusNotFound, nil),
				}
			},
			imageName:    "local/app:latest",
			wantRequests: 4,
		},
		{
			name: "missing manifest after the GET fallback",
			probe: func(t *testing.T) []http.HandlerFunc {
				t.Helper()

				return []http.HandlerFunc{
					anonymousRegistryHandler(t),
					manifestHandler(t, http.MethodHead, manifestPath, http.StatusInternalServerError, nil),
					anonymousRegistryHandler(t),
					manifestHandler(t, http.MethodGet, manifestPath, http.StatusNotFound, nil),
				}
			},
			imageName:    "local/app:latest",
			wantRequests: 8,
		},
		{
			name: "refused repository",
			probe: func(t *testing.T) []http.HandlerFunc {
				t.Helper()

				return refusedProbeHandlers(t, manifestPath)
			},
			imageName:    "local/app:latest",
			wantRequests: 4,
		},
		{
			name: "refused repository of a single-component name",
			probe: func(t *testing.T) []http.HandlerFunc {
				t.Helper()

				return refusedProbeHandlers(t, "/v2/library/app/manifests/latest")
			},
			imageName:    "app:latest",
			wantRequests: 4,
		},
		{
			name: "missing manifest for a retagged image",
			probe: func(t *testing.T) []http.HandlerFunc {
				t.Helper()

				return []http.HandlerFunc{
					anonymousRegistryHandler(t),
					manifestHandler(t, http.MethodHead, manifestPath, http.StatusNotFound, nil),
				}
			},
			imageName:    "local/app:latest",
			repoDigests:  []string{"busybox@" + testLocalDigest},
			wantRequests: 4,
		},
	}

	// The subtests share the local-only cache, so they run one at a time.
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clearLocalOnlyImageCache()
			t.Cleanup(clearLocalOnlyImageCache)

			server := httpstub.New(t)
			server.AppendHandlers(tt.probe(t)...)
			server.AppendHandlers(tt.probe(t)...)

			c := newRegistryContainer(tt.imageName, tt.repoDigests...)

			for range 2 {
				match, remoteDigest, err := CompareDigestWithRemote(newTestLogger(t), context.Background(),
					c, "", auth.NewSession(registryConfig.Registry{TLSSkip: true}, ratelimit.New()), server.Addr())
				require.ErrorIs(t, err, ErrLocalOnlyImage)
				assert.False(t, match)
				assert.Empty(t, remoteDigest)
			}

			assert.Len(t, server.ReceivedRequests(), tt.wantRequests, "the verdict was cached instead of probed again")
		})
	}
}

// TestCompareDigestWithRemote_FailedProbeIsNotLocalOnly verifies that a probe
// that fails without a refused scope fails the check of an official Docker
// Hub image, whose repo digest names no registry host as a local build's does.
//
// The next check probes the image again. A 404 means the repository exists
// without the tag. A 401 for a token the registry does not accept, such as an
// expired one, says nothing about the repository. The check reports it as a
// denial of access, since the image's repo digest shows that repository served
// it.
func TestCompareDigestWithRemote_FailedProbeIsNotLocalOnly(t *testing.T) {
	const manifestPath = "/v2/library/nginx/manifests/latest"

	rejected := unauthorizedChallenge("invalid_token")

	tests := []struct {
		name string
		// probe returns the registry's handlers for one check.
		probe      func(t *testing.T) []http.HandlerFunc
		wantErr    error
		wantDenied bool
		// wantRequests is the number of requests two checks send.
		wantRequests int
	}{
		{
			name: "missing tag",
			probe: func(t *testing.T) []http.HandlerFunc {
				t.Helper()

				return []http.HandlerFunc{
					anonymousRegistryHandler(t),
					manifestHandler(t, http.MethodHead, manifestPath, http.StatusNotFound, nil),
				}
			},
			wantErr:      errManifestNotFound,
			wantRequests: 4,
		},
		{
			name: "rejected token",
			probe: func(t *testing.T) []http.HandlerFunc {
				t.Helper()

				return deniedProbeHandlers(t, manifestPath, rejected)
			},
			wantErr:      errInvalidRegistryResponse,
			wantDenied:   true,
			wantRequests: 8,
		},
	}

	// The subtests share the local-only cache, so they run one at a time.
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clearLocalOnlyImageCache()
			t.Cleanup(clearLocalOnlyImageCache)

			server := httpstub.New(t)
			server.AppendHandlers(tt.probe(t)...)
			server.AppendHandlers(tt.probe(t)...)

			c := newRegistryContainer("nginx:latest", "nginx@"+testLocalDigest)

			for range 2 {
				match, _, err := CompareDigestWithRemote(newTestLogger(t), context.Background(),
					c, "", auth.NewSession(registryConfig.Registry{TLSSkip: true}, ratelimit.New()), server.Addr())
				require.ErrorIs(t, err, tt.wantErr)
				assert.False(t, match)

				if tt.wantDenied {
					require.ErrorIs(t, err, ErrAccessDenied)
				} else {
					require.NotErrorIs(t, err, ErrAccessDenied)
				}
			}

			assert.Len(t, server.ReceivedRequests(), tt.wantRequests, "a failed probe was cached instead of repeated")
		})
	}
}

// TestCompareDigestWithRemote_accessDenied verifies that a registry that
// denies access to an image it served before reports the denial.
//
// The registry denies access when it refuses the repository or denies the
// token request. Without credentials, a denial of an image the registry never
// served is a local build. With credentials, it is an ordinary failed check.
// TestCompareDigestWithRemote_FailedProbeIsNotLocalOnly covers a rejected
// manifest request and a missing tag.
func TestCompareDigestWithRemote_accessDenied(t *testing.T) {
	t.Parallel()

	const manifestPath = "/v2/owner/app/manifests/latest"

	served := []string{"owner/app@" + testLocalDigest}

	// refused returns the handlers of a registry that refuses the repository,
	// as Docker Hub does for a repository the request cannot read.
	refused := func(t *testing.T, _ string) []http.HandlerFunc {
		t.Helper()

		return refusedProbeHandlers(t, manifestPath)
	}

	// deniedToken returns the handlers of a registry whose token service
	// denies the token request, as GHCR does for a repository the request
	// cannot read.
	deniedToken := func(t *testing.T, addr string) []http.HandlerFunc {
		t.Helper()

		return []http.HandlerFunc{
			bearerChallengeHandler(t, addr, "repository:owner/app:pull"),
			httpstub.CombineHandlers(
				httpstub.VerifyRequest(t, http.MethodGet, httpstub.Path("/token")),
				httpstub.RespondWith(http.StatusForbidden, `{"errors":[{"code":"DENIED"}]}`, nil),
			),
		}
	}

	// deniedManifest returns the handlers of a registry that answers a
	// missing repository with a 401 and no error code, as Quay does.
	deniedManifest := func(t *testing.T, _ string) []http.HandlerFunc {
		t.Helper()

		challenge := http.Header{"Www-Authenticate": {`Bearer realm="https://quay.io/v2/auth",service="quay.io"`}}

		return deniedProbeHandlers(t, manifestPath, challenge)
	}

	// basicAuth returns the handler of a registry that requires Basic auth.
	basicAuth := func(t *testing.T, _ string) []http.HandlerFunc {
		t.Helper()

		return []http.HandlerFunc{
			httpstub.CombineHandlers(
				httpstub.VerifyRequest(t, http.MethodGet, httpstub.Path("/v2/")),
				httpstub.RespondWith(http.StatusUnauthorized, "", http.Header{"Www-Authenticate": {`Basic realm="registry"`}}),
			),
		}
	}

	tests := []struct {
		name string
		// probe returns the registry's handlers for the check.
		probe       func(t *testing.T, addr string) []http.HandlerFunc
		repoDigests []string
		// registryAuth is the encoded credentials, empty for none.
		registryAuth string
		// wantErr is the expected sentinel, nil for an ordinary failed check.
		wantErr error
	}{
		{name: "refused repository", probe: refused, repoDigests: served, wantErr: ErrAccessDenied},
		{name: "denied token request", probe: deniedToken, repoDigests: served, wantErr: ErrAccessDenied},
		{name: "denied token request for an image without repo digests", probe: deniedToken, wantErr: ErrLocalOnlyImage},
		{
			name:        "refused repository for a retagged image",
			probe:       refused,
			repoDigests: []string{"busybox@" + testLocalDigest},
			wantErr:     ErrLocalOnlyImage,
		},
		{
			name:         "denied token request with credentials for an image without repo digests",
			probe:        deniedToken,
			registryAuth: testRegistryAuth,
		},
		{name: "denied manifest request for an image without repo digests", probe: deniedManifest, wantErr: ErrLocalOnlyImage},
		{name: "Basic auth without credentials for an image without repo digests", probe: basicAuth, wantErr: ErrLocalOnlyImage},
		{
			name:         "denied manifest request with credentials for an image without repo digests",
			probe:        deniedManifest,
			registryAuth: testRegistryAuth,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			server := httpstub.New(t)
			handlers := tt.probe(t, server.Addr())
			server.AppendHandlers(handlers...)

			c := newRegistryContainer("owner/app:latest", tt.repoDigests...)

			match, remoteDigest, err := CompareDigestWithRemote(newTestLogger(t), context.Background(),
				c, tt.registryAuth, auth.NewSession(registryConfig.Registry{TLSSkip: true}, ratelimit.New()), server.Addr())
			require.Error(t, err)
			assert.False(t, match)
			assert.Empty(t, remoteDigest)

			for _, sentinel := range []error{ErrAccessDenied, ErrLocalOnlyImage} {
				if errors.Is(tt.wantErr, sentinel) {
					require.ErrorIs(t, err, sentinel)
				} else {
					require.NotErrorIs(t, err, sentinel)
				}
			}

			assert.Len(t, server.ReceivedRequests(), len(handlers))
		})
	}
}

// TestCompareDigestWithRemote_accessDeniedWithMirror verifies that only the
// canonical registry's denial reports access as denied when a Docker Hub
// mirror comes first.
//
// The registry's denied token request decides the result even after a mirror
// whose HEAD request fails. A mirror's refusal does not count when the
// registry has no such tag.
func TestCompareDigestWithRemote_accessDeniedWithMirror(t *testing.T) {
	t.Parallel()

	const manifestPath = "/v2/owner/app/manifests/latest"

	t.Run("the registry denies the token after a failed mirror", func(t *testing.T) {
		t.Parallel()

		mirror := httpstub.New(t)
		registry := httpstub.New(t)

		// The mirror's HEAD failure asks for the GET fallback, and the
		// registry denies its token in the HEAD and the GET round.
		mirror.AppendHandlers(
			anonymousRegistryHandler(t),
			manifestHandler(t, http.MethodHead, manifestPath, http.StatusServiceUnavailable, nil),
			anonymousRegistryHandler(t),
			manifestHandler(t, http.MethodGet, manifestPath, http.StatusServiceUnavailable, nil),
		)

		for range 2 {
			registry.AppendHandlers(
				bearerChallengeHandler(t, registry.Addr(), "repository:owner/app:pull"),
				httpstub.CombineHandlers(
					httpstub.VerifyRequest(t, http.MethodGet, httpstub.Path("/token")),
					httpstub.RespondWith(http.StatusForbidden, `{"errors":[{"code":"DENIED"}]}`, nil),
				),
			)
		}

		c := newRegistryContainer("owner/app:latest", "owner/app@"+testLocalDigest)

		match, _, err := CompareDigestWithRemote(newTestLogger(t), context.Background(),
			c, "", auth.NewSession(registryConfig.Registry{TLSSkip: true}, ratelimit.New()), mirror.Addr(), registry.Addr())
		require.ErrorIs(t, err, ErrAccessDenied)
		assert.False(t, match)
		assert.Len(t, mirror.ReceivedRequests(), 4)
		assert.Len(t, registry.ReceivedRequests(), 4)
	})

	t.Run("the mirror refuses and the registry has no such tag", func(t *testing.T) {
		t.Parallel()

		mirror := httpstub.New(t)
		registry := httpstub.New(t)

		mirror.AppendHandlers(refusedProbeHandlers(t, manifestPath)...)
		registry.AppendHandlers(
			anonymousRegistryHandler(t),
			manifestHandler(t, http.MethodHead, manifestPath, http.StatusNotFound, nil),
		)

		c := newRegistryContainer("owner/app:latest", "owner/app@"+testLocalDigest)

		match, _, err := CompareDigestWithRemote(newTestLogger(t), context.Background(),
			c, "", auth.NewSession(registryConfig.Registry{TLSSkip: true}, ratelimit.New()), mirror.Addr(), registry.Addr())
		require.ErrorIs(t, err, errManifestNotFound)
		require.NotErrorIs(t, err, ErrAccessDenied)
		assert.False(t, match)
	})
}

// TestDigestForRepository verifies that a repo digest matches an image's repository
// in canonical form, whatever tag or digest follows the image name, and that
// no other repository and no malformed entry matches.
func TestDigestForRepository(t *testing.T) {
	t.Parallel()

	const digest = "sha256:1111111111111111111111111111111111111111111111111111111111111111"

	tests := []struct {
		name        string
		repoDigests []string
		imageName   string
		want        string
	}{
		{
			name:        "short Docker Hub name",
			repoDigests: []string{"docker.io/library/nginx@" + digest},
			imageName:   "nginx:latest",
			want:        digest,
		},
		{
			name:        "registry host and digest suffix",
			repoDigests: []string{"other/app@sha256:22", "ghcr.io/owner/app@" + digest},
			imageName:   "ghcr.io/owner/app:1.0@sha256:33",
			want:        digest,
		},
		{
			name:        "another repository",
			repoDigests: []string{"busybox@" + digest},
			imageName:   "owner/app:latest",
		},
		{
			name:        "entries without a digest",
			repoDigests: []string{"owner/app", "owner/app@"},
			imageName:   "owner/app:latest",
		},
		{
			name:        "unparseable image name",
			repoDigests: []string{"owner/app@" + digest},
			imageName:   "Owner/App:latest",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			assert.Equal(t, tt.want, DigestForRepository(tt.repoDigests, tt.imageName))
		})
	}
}

// TestIsRefusedLocalImage verifies that only a registry's refusal of a
// single-component image name without registry-qualified repo digests marks
// the image local-only.
//
// The refusal is recognized through any wrapping. A 404 and other errors never
// mark an image local-only.
func TestIsRefusedLocalImage(t *testing.T) {
	t.Parallel()

	const digestSuffix = "@" + testLocalDigest

	denied := fmt.Errorf("%w: status 401 Unauthorized", errRepositoryDenied)

	tests := []struct {
		name      string
		container *container.Container
		err       error
		want      bool
	}{
		{
			name:      "true for a single-component name behind a wrapped refusal",
			container: newRegistryContainer("atlas-badgerdb", "atlas-badgerdb"+digestSuffix),
			err:       fmt.Errorf("manifest retry: %w", denied),
			want:      true,
		},
		{
			name:      "true for a single-component name with a dotted version tag",
			container: newRegistryContainer("my-app:1.0", "my-app"+digestSuffix),
			err:       denied,
			want:      true,
		},
		{
			name:      "true for a single-component name containing a dot",
			container: newRegistryContainer("my.app:latest", "my.app"+digestSuffix),
			err:       denied,
			want:      true,
		},
		{
			// Docker records an official Hub image's repo digest without a
			// registry host, as it does for a local build. Docker Hub answers a
			// missing tag of a repository it has with 404.
			name:      "false for a manifest 404 of an official Hub short name",
			container: newRegistryContainer("nginx:latest", "nginx"+digestSuffix),
			err:       fmt.Errorf("%w: %w: status 404 Not Found", errManifestNotFound, errInvalidRegistryResponse),
		},
		{
			name:      "false for an image name with a registry domain",
			container: newRegistryContainer("registry.example.com/app:latest"),
			err:       denied,
		},
		{
			// A container without image data has unknown repo digests.
			name:      "false for a container whose image could not be inspected",
			container: modelfixture.ContainerWithoutImageInfo(containerfixture.WithImageName("atlas-badgerdb")),
			err:       denied,
		},
		{
			// The image was retagged locally after a pull from a registry on
			// this machine.
			name:      "false for a single-component name whose repo digests name localhost",
			container: newRegistryContainer("app:latest", "localhost/app"+digestSuffix),
			err:       denied,
		},
		{
			// Docker counts an uppercase first component as a registry host.
			name:      "false for a single-component name whose repo digests name an uppercase host",
			container: newRegistryContainer("app:latest", "Registry/app"+digestSuffix),
			err:       denied,
		},
		{
			// The image was retagged locally after a pull from ghcr.io.
			name:      "false for a single-component name whose repo digests name a registry host",
			container: newRegistryContainer("app:latest", "ghcr.io/foo/app"+digestSuffix),
			err:       denied,
		},
		{
			// Zodiac runs the container from the image ID and records the Docker
			// Hub image it came from in a label. The probe asked for that image.
			name: "false for a namespaced image named by the Zodiac label",
			container: modelfixture.Container(
				containerfixture.WithImageName("sha256:4b1d1e6a7b8c9d0e1f2a3b4c5d6e7f8091a2b3c4d5e6f708192a3b4c5d6e7f80"),
				containerfixture.WithRepoDigests([]string{"myorg/app" + digestSuffix}),
				containerfixture.WithLabels(map[string]string{labels.ZodiacOriginalImage: "myorg/app:latest"}),
			),
			err: denied,
		},
		{
			name:      "false for a single-component name without repo digests",
			container: newRegistryContainer("atlas-badgerdb"),
			err:       denied,
		},
		{
			name:      "false for non-manifest errors",
			container: newRegistryContainer("atlas-badgerdb", "atlas-badgerdb"+digestSuffix),
			err:       fmt.Errorf("%w: status 500", errInvalidRegistryResponse),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			assert.Equal(t, tt.want, isRefusedLocalImage(tt.container, tt.err))
		})
	}
}

// TestLocalOnlyImageCache ensures a confirmed local-only image skips subsequent
// registry probes for the same image name+ID.
//
// The cache keys an image by both, not by the container that runs it. Another
// container of the same image reuses the entry. A retagged image keeps its ID
// under a new name. A rebuilt image keeps its name with a new ID. Each is
// probed once and then cached beside the entries before it.
func TestLocalOnlyImageCache(t *testing.T) {
	clearLocalOnlyImageCache()
	t.Cleanup(clearLocalOnlyImageCache)

	const (
		imageID      = testLocalDigest
		manifestPath = "/v2/library/atlas-badgerdb/manifests/latest"
		// retaggedPath is the manifest of the same image under another name.
		retaggedPath = "/v2/library/atlas-badgerdb-dev/manifests/latest"
	)

	settings := registryConfig.Registry{TLSSkip: true}

	// The registry refuses three probes: the first comparison, the retagged
	// image's and the rebuilt image's. A cached comparison must not reach it.
	server := httpstub.New(t)
	server.AppendHandlers(refusedProbeHandlers(t, manifestPath)...)
	server.AppendHandlers(refusedProbeHandlers(t, retaggedPath)...)
	server.AppendHandlers(refusedProbeHandlers(t, manifestPath)...)

	// compare compares the container with the registry and expects a
	// local-only image.
	compare := func(c *container.Container) {
		t.Helper()

		match, _, err := CompareDigestWithRemote(newTestLogger(t), context.Background(),
			c, "", auth.NewSession(settings, ratelimit.New()), server.Addr())
		require.ErrorIs(t, err, ErrLocalOnlyImage)
		assert.False(t, match)
	}

	// The image is tagged under both names, so every container of it lists
	// both tags. Only the image name a container runs tells them apart.
	bothTags := containerfixture.WithRepoTags([]string{"atlas-badgerdb:latest", "atlas-badgerdb-dev:latest"})

	built := newLocalOnlyContainer(imageID, bothTags)

	// The first comparison probes the registry and caches the image as local-only.
	compare(built)
	compare(built)
	assert.Len(t, server.ReceivedRequests(), 2, "cached local-only image must not re-probe registry")

	// Another container of the same image reuses the cached entry.
	compare(newLocalOnlyContainer(imageID, containerfixture.WithName("atlas-badgerdb-2"), bothTags))
	assert.Len(t, server.ReceivedRequests(), 2, "another container of a cached image re-probed the registry")

	// The container now runs the image under its other name, so that name is
	// probed. The container keeps its name, and the image keeps its ID, repo
	// digests and tags, so only the image name tells the two apart.
	retagged := newLocalOnlyContainer(imageID, containerfixture.WithImageName("atlas-badgerdb-dev"), bothTags)

	compare(retagged)
	compare(retagged)
	assert.Len(t, server.ReceivedRequests(), 4, "a retagged local-only image was not probed once")

	// The image was rebuilt under its first name, so it is probed again.
	rebuilt := newLocalOnlyContainer("sha256:91a18788cff68385b59a3a1799cf1d0abe5e83f06f2f152dab4076445d6ab35")

	compare(rebuilt)
	compare(rebuilt)
	assert.Len(t, server.ReceivedRequests(), 6, "a rebuilt local-only image was not probed once")

	// The first image stays cached beside the later ones.
	compare(built)
	assert.Len(t, server.ReceivedRequests(), 6, "the first local-only image was no longer cached")
}

// TestDigestLookup_fetch verifies digest retrieval from an anonymous registry's
// GET response header, JSON body, and plain text body, and the error for a
// response that carries no digest.
func TestDigestLookup_fetch(t *testing.T) {
	t.Parallel()

	const (
		manifestPath = "/v2/myapp/manifests/latest"
		localHash    = "sha256:abcdef1234567890abcdef1234567890abcdef1234567890abcdef1234567890"
	)

	tests := []struct {
		name string
		// manifest answers the GET manifest request.
		manifest http.HandlerFunc
		expected string
		wantErr  bool
	}{
		{
			name: "extracts digest from GET response header",
			manifest: httpstub.RespondWith(http.StatusOK,
				`{"schemaVersion":2,"mediaType":"application/vnd.docker.distribution.manifest.v2+json"}`,
				http.Header{
					ContentDigestHeader: {localHash},
					"Content-Type":      {"application/vnd.docker.distribution.manifest.v2+json"},
				}),
			expected: "abcdef1234567890abcdef1234567890abcdef1234567890abcdef1234567890",
		},
		{
			name: "extracts digest from GET response JSON body",
			manifest: httpstub.RespondWith(http.StatusOK,
				fmt.Sprintf(`{"digest":%q}`, localHash),
				http.Header{"Content-Type": {"application/vnd.docker.distribution.manifest.v2+json"}}),
			expected: "abcdef1234567890abcdef1234567890abcdef1234567890abcdef1234567890",
		},
		{
			name:     "extracts digest from plain text body",
			manifest: httpstub.RespondWith(http.StatusOK, localHash, http.Header{"Content-Type": {"text/plain"}}),
			expected: "abcdef1234567890abcdef1234567890abcdef1234567890abcdef1234567890",
		},
		{
			name:     "returns error when no digest header and empty body",
			manifest: httpstub.RespondWith(http.StatusOK, "", nil),
			wantErr:  true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			server := httpstub.New(t)
			server.AppendHandlers(
				anonymousRegistryHandler(t),
				httpstub.CombineHandlers(
					httpstub.VerifyRequest(t, http.MethodGet, httpstub.Path(manifestPath)),
					tt.manifest,
				),
			)

			c := newRegistryContainer("registry.example.com/myapp:latest", "registry.example.com/myapp@"+localHash)

			got, err := fetchWithGet(context.Background(), t,
				c, "", registryConfig.Registry{}, server.URL())
			if tt.wantErr {
				require.Error(t, err)
				assert.Empty(t, got)

				return
			}

			require.NoError(t, err)
			assert.Equal(t, tt.expected, got)
		})
	}
}

// TestDigestLookup_fetch_stubRegistry verifies digest retrieval with a GET
// request against a plain HTTP registry, and the failures that happen before
// any request is made.
func TestDigestLookup_fetch_stubRegistry(t *testing.T) {
	t.Parallel()

	const manifestPath = "/v2/test/image/manifests/latest"

	tests := []struct {
		name string
		// handlers returns the registry's handlers in request order.
		handlers func(t *testing.T, addr string) []http.HandlerFunc
		// image returns the image reference the container runs.
		image func(addr string) string
		want  string
		// errContains is the expected error text, empty when no error is expected.
		errContains string
	}{
		{
			name: "should fetch a digest successfully",
			handlers: func(t *testing.T, addr string) []http.HandlerFunc {
				t.Helper()

				return append(bearerChallengeHandlers(t, addr, "repository:test/image:pull"),
					httpstub.CombineHandlers(
						httpstub.VerifyRequest(t, http.MethodGet, httpstub.Path(manifestPath)),
						httpstub.RespondWith(http.StatusOK, "", http.Header{ContentDigestHeader: {testDigestHash}}),
					),
				)
			},
			want: NormalizeDigest(newTestLogger(t), testDigestHash),
		},
		{
			name: "should handle no authentication required",
			handlers: func(t *testing.T, _ string) []http.HandlerFunc {
				t.Helper()

				return []http.HandlerFunc{
					anonymousRegistryHandler(t),
					httpstub.CombineHandlers(
						httpstub.VerifyRequest(t, http.MethodGet, httpstub.Path(manifestPath)),
						httpstub.RespondWith(http.StatusOK, "", http.Header{ContentDigestHeader: {testDigestHash}}),
					),
				}
			},
			want: NormalizeDigest(newTestLogger(t), testDigestHash),
		},
		{
			name: "should return an error if GET request fails after token",
			handlers: func(t *testing.T, addr string) []http.HandlerFunc {
				t.Helper()

				return append(bearerChallengeHandlers(t, addr, "repository:test/image:pull"),
					httpstub.CombineHandlers(
						httpstub.VerifyRequest(t, http.MethodGet, httpstub.Path(manifestPath)),
						httpstub.RespondWith(http.StatusInternalServerError, "server error", nil),
					),
				)
			},
			errContains: errInvalidRegistryResponse.Error(),
		},
		{
			name: "should handle plain text 404 responses (non-JSON body)",
			handlers: func(t *testing.T, addr string) []http.HandlerFunc {
				t.Helper()

				return append(bearerChallengeHandlers(t, addr, "repository:test/image:pull"),
					httpstub.CombineHandlers(
						httpstub.VerifyRequest(t, http.MethodGet, httpstub.Path(manifestPath)),
						httpstub.RespondWith(http.StatusOK, "404 Not Found", nil),
					),
				)
			},
			errContains: "invalid digest format in body",
		},
		{
			name:        "should return an error if manifest URL build fails",
			image:       func(string) string { return "example.com/test/image:" },
			errContains: errFailedParseImageName.Error(),
		},
		{
			name:        "should handle URL parsing failure",
			image:       func(string) string { return "http://invalid url with spaces/test/image:latest" },
			errContains: errFailedBuildManifestURL.Error(),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			server := httpstub.New(t)
			if tt.handlers != nil {
				server.AppendHandlers(tt.handlers(t, server.Addr())...)
			}

			image := server.Addr() + "/test/image:latest"
			if tt.image != nil {
				image = tt.image(server.Addr())
			}

			c := newRegistryContainer(image, testRepoDigest)

			got, err := fetchWithGet(context.Background(), t,
				c, "token", registryConfig.Registry{TLSSkip: true})
			if tt.errContains != "" {
				require.ErrorContains(t, err, tt.errContains)
				assert.Empty(t, got)

				return
			}

			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

// TestFetchDigestForTag_localImages verifies that a release tag lookup for an
// image the daemon built and never pushed fails without a request for any
// registry host.
func TestFetchDigestForTag_localImages(t *testing.T) {
	t.Parallel()

	for _, image := range []string{
		"localhost/test/image:latest",
		"local/test/image:latest",
		"127.0.0.1/test/image:latest",
	} {
		t.Run(image, func(t *testing.T) {
			t.Parallel()

			c := modelfixture.Container(
				containerfixture.WithImageName(image),
				containerfixture.WithImageIdentity(&dockerImage.Identity{Build: []dockerImage.BuildIdentity{{Ref: "build-ref"}}}),
			)

			got, err := FetchDigestForTag(newTestLogger(t), t.Context(),
				c, "", "v1.0.0", auth.NewSession(registryConfig.Registry{}, ratelimit.New()))
			require.ErrorIs(t, err, errInvalidRegistryResponse)
			assert.Empty(t, got)
		})
	}
}

// TestDigestLookup_fetch_redirectedChallenge verifies that when the /v2/
// challenge redirects to another host, the manifest request goes to that host.
func TestDigestLookup_fetch_redirectedChallenge(t *testing.T) {
	t.Parallel()

	const manifestPath = "/v2/test/image/manifests/latest"

	server := httpstub.New(t)
	redirectServer := httpstub.New(t)

	server.AppendHandlers(
		challengeRedirectHandler(t, redirectServer.Addr()),
	)
	redirectServer.AppendHandlers(
		append(bearerChallengeHandlers(t, redirectServer.Addr(), "repository:test/image:pull"),
			httpstub.CombineHandlers(
				httpstub.VerifyRequest(t, http.MethodGet, httpstub.Path(manifestPath)),
				httpstub.RespondWith(http.StatusOK, "", http.Header{ContentDigestHeader: {testDigestHash}}),
			),
		)...,
	)

	c := newRegistryContainer(server.Addr()+"/test/image:latest", testRepoDigest)

	got, err := fetchWithGet(context.Background(), t,
		c, "token", registryConfig.Registry{TLSSkip: true})
	require.NoError(t, err)
	assert.Equal(t, "d68e1e532088964195ad3a0a71526bc2f11a78de0def85629beb75e2265f0547", got)
}

// TestDigestLookup_fetch_slowResponse verifies that a manifest request without
// a response before the context deadline fails with the deadline error instead
// of waiting for the registry.
func TestDigestLookup_fetch_slowResponse(t *testing.T) {
	t.Parallel()

	server := httpstub.New(t)
	server.AppendHandlers(
		append(bearerChallengeHandlers(t, server.Addr(), "repository:test/image:pull"),
			httpstub.CombineHandlers(
				httpstub.VerifyRequest(t, http.MethodGet, httpstub.Path("/v2/test/image/manifests/latest")),
				func(_ http.ResponseWriter, r *http.Request) {
					// Answer only once the client gives up on the request.
					<-r.Context().Done()
				},
			),
		)...,
	)

	c := newRegistryContainer(server.Addr()+"/test/image:latest", testRepoDigest)

	ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
	defer cancel()

	_, err := fetchWithGet(ctx, t,
		c, "token", registryConfig.Registry{TLSSkip: true})
	require.ErrorIs(t, err, context.DeadlineExceeded)
}

// TestBuildManifestURLForImage verifies the manifest URL built for an image
// with the TLS setting and host overrides. The URL for an lscr.io image uses
// ghcr.io, which hosts it.
func TestBuildManifestURLForImage(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		tlsSkip      bool
		image        string
		hostOverride string
		expectedURL  string
		wantErr      bool
		// errIs is the cause the build error must also wrap, nil to skip the check.
		errIs error
	}{
		{
			name:        "builds HTTPS manifest URL with empty override",
			image:       "nginx:latest",
			expectedURL: "https://index.docker.io/v2/library/nginx/manifests/latest",
		},
		{
			name:        "builds HTTP manifest URL when TLS is skipped",
			tlsSkip:     true,
			image:       "nginx:latest",
			expectedURL: "http://index.docker.io/v2/library/nginx/manifests/latest",
		},
		{
			name:         "overrides host with bare host string",
			image:        "nginx:latest",
			hostOverride: "mirror.example.com",
			expectedURL:  "https://mirror.example.com/v2/library/nginx/manifests/latest",
		},
		{
			name:         "overrides host and scheme from full URL",
			image:        "nginx:latest",
			hostOverride: "http://mirror.example.com:5000",
			expectedURL:  "http://mirror.example.com:5000/v2/library/nginx/manifests/latest",
		},
		{
			name:        "builds lscr.io images on ghcr.io, which hosts them",
			image:       "lscr.io/linuxserver/radarr:latest",
			expectedURL: "https://ghcr.io/v2/linuxserver/radarr/manifests/latest",
		},
		{
			name:         "overrides host with a bare host and port",
			image:        "nginx:latest",
			hostOverride: "127.0.0.1:5000",
			expectedURL:  "https://127.0.0.1:5000/v2/library/nginx/manifests/latest",
		},
		{
			name:    "rejects an image reference without a registry host",
			image:   "a_b.example.com/repo:tag",
			wantErr: true,
			errIs:   auth.ErrMissingRegistryHost,
		},
		{
			name:         "rejects a host override that is not a host",
			image:        "nginx:latest",
			hostOverride: "bad host",
			wantErr:      true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			settings := registryConfig.Registry{TLSSkip: tt.tlsSkip}

			gotURL, _, err := buildManifestURLForImage(newTestLogger(t), tt.image, "", settings, tt.hostOverride)
			if tt.wantErr {
				require.ErrorIs(t, err, errFailedBuildManifestURL)

				if tt.errIs != nil {
					require.ErrorIs(t, err, tt.errIs)
				}

				assert.Empty(t, gotURL)

				return
			}

			require.NoError(t, err)
			assert.Equal(t, tt.expectedURL, gotURL)
		})
	}
}

// TestNewDigestLookup_errors covers two errors of a lookup that cannot start:
// a manifest URL failure that names itself once and a canceled wait for the
// anonymous GHCR serial slot that does not read as a token failure.
func TestNewDigestLookup_errors(t *testing.T) {
	t.Parallel()

	t.Run("manifest URL failure", func(t *testing.T) {
		t.Parallel()

		c := newRegistryContainer("http://invalid url with spaces/test/image:latest", testRepoDigest)

		_, _, err := newDigestLookup(newTestLogger(t), t.Context(), c, "", auth.NewSession(registryConfig.Registry{}, ratelimit.New()), "", nil)
		require.ErrorIs(t, err, errFailedBuildManifestURL)
		assert.Equal(t, 1, strings.Count(err.Error(), errFailedBuildManifestURL.Error()))
	})

	t.Run("canceled serial slot wait", func(t *testing.T) {
		t.Parallel()

		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		c := newRegistryContainer("ghcr.io/test/image:latest", testRepoDigest)

		_, _, err := newDigestLookup(newTestLogger(t), ctx, c, "", auth.NewSession(registryConfig.Registry{}, ratelimit.New()), "", nil)
		require.ErrorIs(t, err, context.Canceled)
		assert.NotErrorIs(t, err, errFailedGetToken)
	})
}

// TestHandleManifestResponse verifies how manifest responses are turned into a
// digest, a retry on another host, or an error.
func TestHandleManifestResponse(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name           string
		setupResponse  func() *http.Response
		method         string
		originalHost   string
		redirected     bool
		parsedURL      *url.URL
		expectedDigest string
		expectedURL    string
		// expectedRedirect reports that the retry follows the registry's redirect.
		expectedRedirect bool
		wantErr          bool
		// wantErrIs, when set, is the error the response must produce.
		wantErrIs error
	}{
		{
			name:   "successful HEAD 200 without digest header returns error",
			method: http.MethodHead,
			setupResponse: func() *http.Response {
				return &http.Response{
					StatusCode: http.StatusOK,
					Status:     "200 OK",
					Header:     http.Header{},
					Body:       http.NoBody,
					Request:    &http.Request{URL: mustParseURL("https://registry.example.com/v2/manifests/latest")},
				}
			},
			originalHost: "registry.example.com",
			redirected:   false,
			parsedURL:    mustParseURL("https://registry.example.com/v2/manifests/latest"),
			wantErr:      true,
		},
		{
			name:   "successful GET 200 returns digest from header",
			method: http.MethodGet,
			setupResponse: func() *http.Response {
				return &http.Response{
					StatusCode: http.StatusOK,
					Status:     "200 OK",
					Header:     http.Header{"Docker-Content-Digest": []string{"sha256:abcdef1234567890abcdef1234567890abcdef1234567890abcdef1234567890"}},
					Body:       http.NoBody,
					Request:    &http.Request{URL: mustParseURL("https://registry.example.com/v2/manifests/latest")},
				}
			},
			originalHost:     "registry.example.com",
			redirected:       false,
			parsedURL:        mustParseURL("https://registry.example.com/v2/manifests/latest"),
			expectedDigest:   "abcdef1234567890abcdef1234567890abcdef1234567890abcdef1234567890",
			expectedURL:      "",
			expectedRedirect: false,
			wantErr:          false,
		},
		{
			name:   "HEAD 404 returns error without retry",
			method: http.MethodHead,
			setupResponse: func() *http.Response {
				return &http.Response{
					StatusCode: http.StatusNotFound,
					Status:     "404 Not Found",
					Header:     http.Header{},
					Body:       http.NoBody,
					Request:    &http.Request{URL: mustParseURL("https://registry.example.com/v2/manifests/latest")},
				}
			},
			originalHost: "registry.example.com",
			redirected:   false,
			parsedURL:    mustParseURL("https://registry.example.com/v2/manifests/latest"),
			wantErr:      true,
		},
		{
			name:   "GET 404 returns error without retry",
			method: http.MethodGet,
			setupResponse: func() *http.Response {
				return &http.Response{
					StatusCode: http.StatusNotFound,
					Status:     "404 Not Found",
					Header:     http.Header{},
					Body:       http.NoBody,
					Request:    &http.Request{URL: mustParseURL("https://registry.example.com/v2/manifests/latest")},
				}
			},
			originalHost: "registry.example.com",
			redirected:   false,
			parsedURL:    mustParseURL("https://registry.example.com/v2/manifests/latest"),
			wantErr:      true,
			wantErrIs:    errManifestNotFound,
		},
		{
			name:   "GET 404 on redirected host retries on original host",
			method: http.MethodGet,
			setupResponse: func() *http.Response {
				return &http.Response{
					StatusCode: http.StatusNotFound,
					Status:     "404 Not Found",
					Header:     http.Header{},
					Body:       http.NoBody,
					Request:    &http.Request{URL: mustParseURL("https://redirect.example.com/v2/manifests/latest")},
				}
			},
			originalHost:     "registry.example.com",
			redirected:       true,
			parsedURL:        mustParseURL("https://redirect.example.com/v2/manifests/latest"),
			expectedURL:      "https://registry.example.com/v2/manifests/latest",
			expectedRedirect: false,
		},
		{
			name:   "HEAD 401 asks for the GET fallback",
			method: http.MethodHead,
			setupResponse: func() *http.Response {
				return &http.Response{
					StatusCode: http.StatusUnauthorized,
					Status:     "401 Unauthorized",
					Header:     http.Header{"Www-Authenticate": []string{"Bearer"}},
					Body:       http.NoBody,
					Request:    &http.Request{URL: mustParseURL("https://registry.example.com/v2/manifests/latest")},
				}
			},
			originalHost: "registry.example.com",
			redirected:   false,
			parsedURL:    mustParseURL("https://registry.example.com/v2/manifests/latest"),
			wantErr:      true,
			wantErrIs:    errHeadFallback,
		},
		{
			name:   "HEAD 401 on redirected host retries on original host",
			method: http.MethodHead,
			setupResponse: func() *http.Response {
				return &http.Response{
					StatusCode: http.StatusUnauthorized,
					Status:     "401 Unauthorized",
					Header:     http.Header{"Www-Authenticate": []string{"Bearer"}},
					Body:       http.NoBody,
					Request:    &http.Request{URL: mustParseURL("https://redirect.example.com/v2/manifests/latest")},
				}
			},
			originalHost:     "registry.example.com",
			redirected:       true,
			parsedURL:        mustParseURL("https://redirect.example.com/v2/manifests/latest"),
			expectedURL:      "https://registry.example.com/v2/manifests/latest",
			expectedRedirect: false,
		},
		{
			name:   "HEAD 404 on redirected host retries on original host",
			method: http.MethodHead,
			setupResponse: func() *http.Response {
				return &http.Response{
					StatusCode: http.StatusNotFound,
					Status:     "404 Not Found",
					Header:     http.Header{},
					Body:       http.NoBody,
					Request:    &http.Request{URL: mustParseURL("https://redirect.example.com/v2/manifests/latest")},
				}
			},
			originalHost:     "registry.example.com",
			redirected:       true,
			parsedURL:        mustParseURL("https://redirect.example.com/v2/manifests/latest"),
			expectedURL:      "https://registry.example.com/v2/manifests/latest",
			expectedRedirect: false,
		},
		{
			name:   "3xx redirect updates URL host",
			method: http.MethodGet,
			setupResponse: func() *http.Response {
				return &http.Response{
					StatusCode: http.StatusMovedPermanently,
					Status:     "301 Moved Permanently",
					Header:     http.Header{"Location": []string{"https://new-registry.example.com/v2/manifests/latest"}},
					Body:       http.NoBody,
					Request:    &http.Request{URL: mustParseURL("https://registry.example.com/v2/manifests/latest")},
				}
			},
			originalHost:     "registry.example.com",
			redirected:       false,
			parsedURL:        mustParseURL("https://registry.example.com/v2/manifests/latest"),
			expectedURL:      "https://new-registry.example.com/v2/manifests/latest",
			expectedRedirect: true,
			wantErr:          false,
		},
		{
			name:   "3xx redirect keeps the Location's path and query",
			method: http.MethodGet,
			setupResponse: func() *http.Response {
				return &http.Response{
					StatusCode: http.StatusTemporaryRedirect,
					Status:     "307 Temporary Redirect",
					Header:     http.Header{"Location": []string{"/v2/mirror/manifests/latest?sig=abc"}},
					Body:       http.NoBody,
					Request:    &http.Request{URL: mustParseURL("https://registry.example.com/v2/manifests/latest")},
				}
			},
			originalHost:     "registry.example.com",
			parsedURL:        mustParseURL("https://registry.example.com/v2/manifests/latest"),
			expectedURL:      "https://registry.example.com/v2/mirror/manifests/latest?sig=abc",
			expectedRedirect: true,
		},
		{
			name:   "3xx redirect to the request URL is not retried",
			method: http.MethodGet,
			setupResponse: func() *http.Response {
				return &http.Response{
					StatusCode: http.StatusFound,
					Status:     "302 Found",
					Header:     http.Header{"Location": []string{"/v2/manifests/latest"}},
					Body:       http.NoBody,
					Request:    &http.Request{URL: mustParseURL("https://registry.example.com/v2/manifests/latest")},
				}
			},
			originalHost: "registry.example.com",
			parsedURL:    mustParseURL("https://registry.example.com/v2/manifests/latest"),
			wantErr:      true,
		},
		{
			name:   "401 on redirected host retries on original host",
			method: http.MethodGet,
			setupResponse: func() *http.Response {
				return &http.Response{
					StatusCode: http.StatusUnauthorized,
					Status:     "401 Unauthorized",
					Header:     http.Header{"Www-Authenticate": []string{"Bearer"}},
					Body:       http.NoBody,
					Request:    &http.Request{URL: mustParseURL("https://redirect.example.com/v2/manifests/latest")},
				}
			},
			originalHost:     "registry.example.com",
			redirected:       true,
			parsedURL:        mustParseURL("https://redirect.example.com/v2/manifests/latest"),
			expectedURL:      "https://registry.example.com/v2/manifests/latest",
			expectedRedirect: false,
			wantErr:          false,
		},
		{
			name:   "refused HEAD returns a refusal without GET fallback",
			method: http.MethodHead,
			setupResponse: func() *http.Response {
				return &http.Response{
					StatusCode: http.StatusUnauthorized,
					Status:     "401 Unauthorized",
					Header:     unauthorizedChallenge("insufficient_scope"),
					Body:       http.NoBody,
					Request:    &http.Request{URL: mustParseURL("https://registry.example.com/v2/manifests/latest")},
				}
			},
			originalHost: "registry.example.com",
			parsedURL:    mustParseURL("https://registry.example.com/v2/manifests/latest"),
			wantErr:      true,
			wantErrIs:    errRepositoryDenied,
		},
		{
			name:   "refused GET returns a refusal",
			method: http.MethodGet,
			setupResponse: func() *http.Response {
				return &http.Response{
					StatusCode: http.StatusUnauthorized,
					Status:     "401 Unauthorized",
					Header:     unauthorizedChallenge("insufficient_scope"),
					Body:       http.NoBody,
					Request:    &http.Request{URL: mustParseURL("https://registry.example.com/v2/manifests/latest")},
				}
			},
			originalHost: "registry.example.com",
			parsedURL:    mustParseURL("https://registry.example.com/v2/manifests/latest"),
			wantErr:      true,
			wantErrIs:    errRepositoryDenied,
		},
		{
			name:   "rejected GET returns a denied manifest request",
			method: http.MethodGet,
			setupResponse: func() *http.Response {
				return &http.Response{
					StatusCode: http.StatusUnauthorized,
					Status:     "401 Unauthorized",
					Header:     http.Header{"Www-Authenticate": []string{`Basic realm="Registry Realm"`}},
					Body:       http.NoBody,
					Request:    &http.Request{URL: mustParseURL("https://registry.example.com/v2/manifests/latest")},
				}
			},
			originalHost: "registry.example.com",
			parsedURL:    mustParseURL("https://registry.example.com/v2/manifests/latest"),
			wantErr:      true,
			wantErrIs:    errManifestDenied,
		},
		{
			name:   "forbidden GET returns a denied manifest request",
			method: http.MethodGet,
			setupResponse: func() *http.Response {
				return &http.Response{
					StatusCode: http.StatusForbidden,
					Status:     "403 Forbidden",
					Body:       http.NoBody,
					Request:    &http.Request{URL: mustParseURL("https://registry.example.com/v2/manifests/latest")},
				}
			},
			originalHost: "registry.example.com",
			parsedURL:    mustParseURL("https://registry.example.com/v2/manifests/latest"),
			wantErr:      true,
			wantErrIs:    errManifestDenied,
		},
		{
			name:   "refused HEAD on redirected host retries on original host",
			method: http.MethodHead,
			setupResponse: func() *http.Response {
				return &http.Response{
					StatusCode: http.StatusUnauthorized,
					Status:     "401 Unauthorized",
					Header:     unauthorizedChallenge("insufficient_scope"),
					Body:       http.NoBody,
					Request:    &http.Request{URL: mustParseURL("https://redirect.example.com/v2/manifests/latest")},
				}
			},
			originalHost:     "registry.example.com",
			redirected:       true,
			parsedURL:        mustParseURL("https://redirect.example.com/v2/manifests/latest"),
			expectedURL:      "https://registry.example.com/v2/manifests/latest",
			expectedRedirect: false,
		},
		{
			// The mirror's token belongs to the mirror, and the endpoint list
			// tries the registry next.
			name:   "401 on a mirror endpoint returns error without retrying the original host",
			method: http.MethodGet,
			setupResponse: func() *http.Response {
				return &http.Response{
					StatusCode: http.StatusUnauthorized,
					Status:     "401 Unauthorized",
					Header:     http.Header{"Www-Authenticate": []string{"Bearer"}},
					Body:       http.NoBody,
					Request:    &http.Request{URL: mustParseURL("https://mirror.example.com/v2/manifests/latest")},
				}
			},
			originalHost: "registry.example.com",
			redirected:   false,
			parsedURL:    mustParseURL("https://mirror.example.com/v2/manifests/latest"),
			wantErr:      true,
		},
		{
			name:   "HEAD 429 returns rate-limit error without GET fallback",
			method: http.MethodHead,
			setupResponse: func() *http.Response {
				return &http.Response{
					StatusCode: http.StatusTooManyRequests,
					Status:     "429 Too Many Requests",
					Header:     http.Header{"Retry-After": []string{"2"}},
					Body: io.NopCloser(strings.NewReader(
						"toomanyrequests: retry-after: 331.163µs, allowed: 44000/minute",
					)),
					Request: &http.Request{URL: mustParseURL("https://ghcr.io/v2/linuxserver/nginx/manifests/latest")},
				}
			},
			originalHost: "ghcr.io",
			redirected:   false,
			parsedURL:    mustParseURL("https://ghcr.io/v2/linuxserver/nginx/manifests/latest"),
			wantErr:      true,
		},
		{
			name:   "GET 429 returns rate-limit error",
			method: http.MethodGet,
			setupResponse: func() *http.Response {
				return &http.Response{
					StatusCode: http.StatusTooManyRequests,
					Status:     "429 Too Many Requests",
					Header:     http.Header{"Retry-After": []string{"2"}},
					Body: io.NopCloser(strings.NewReader(
						"toomanyrequests: retry-after: 331.163µs, allowed: 44000/minute",
					)),
					Request: &http.Request{URL: mustParseURL("https://ghcr.io/v2/linuxserver/nginx/manifests/latest")},
				}
			},
			originalHost: "ghcr.io",
			redirected:   false,
			parsedURL:    mustParseURL("https://ghcr.io/v2/linuxserver/nginx/manifests/latest"),
			wantErr:      true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			resp := tt.setupResponse()
			if resp.Body != nil {
				defer resp.Body.Close()
			}

			got, err := handleManifestResponse(newTestLogger(t), resp,
				tt.method,
				url.URL{Scheme: "https", Host: tt.originalHost},
				tt.redirected,
				tt.parsedURL,
			)
			if tt.wantErr {
				require.Error(t, err)

				if resp.StatusCode == http.StatusTooManyRequests {
					require.ErrorIs(t, err, ratelimit.ErrRateLimited)
				}

				if tt.wantErrIs != nil {
					require.ErrorIs(t, err, tt.wantErrIs)
				}

				return
			}

			require.NoError(t, err)

			want := manifestReply{
				digest:   tt.expectedDigest,
				retryURL: tt.expectedURL,
				redirect: tt.expectedRedirect,
			}
			assert.Equal(t, want, got)
		})
	}
}

// TestRetriesOnOriginalHost verifies that only a 401 or 404 from a host other
// than the image registry's is retried on the registry's host.
func TestRetriesOnOriginalHost(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		status      int
		requestHost string
		want        bool
	}{
		{
			name:        "retries a 401 from the redirect host",
			status:      http.StatusUnauthorized,
			requestHost: "redirect.example.com",
			want:        true,
		},
		{
			name:        "retries a 404 from the redirect host",
			status:      http.StatusNotFound,
			requestHost: "redirect.example.com",
			want:        true,
		},
		{
			name:        "does not retry other failures",
			status:      http.StatusInternalServerError,
			requestHost: "redirect.example.com",
			want:        false,
		},
		{
			name:        "does not retry a request already on the registry's host",
			status:      http.StatusNotFound,
			requestHost: "registry.example.com",
			want:        false,
		},
		{
			name:        "does not retry the registry's host spelled in another case",
			status:      http.StatusNotFound,
			requestHost: "Registry.Example.com",
			want:        false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got := retriesOnOriginalHost(tt.status, tt.requestHost, "registry.example.com")
			assert.Equal(t, tt.want, got)
		})
	}
}

// TestExtractHeadDigest verifies digest extraction from a HEAD response's
// Docker-Content-Digest header, and that a missing header or one with no hash
// triggers the GET fallback.
func TestExtractHeadDigest(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		setupResp func() *http.Response
		expected  string
		wantErr   bool
		// wantErrIs, when set, is an error the result must wrap.
		wantErrIs error
	}{
		{
			name: "extracts digest from Docker-Content-Digest header",
			setupResp: func() *http.Response {
				return &http.Response{
					StatusCode: http.StatusOK,
					Status:     "200 OK",
					Header:     http.Header{"Docker-Content-Digest": []string{"sha256:abcdef1234567890abcdef1234567890abcdef1234567890abcdef1234567890"}},
					Body:       http.NoBody,
				}
			},
			expected: "abcdef1234567890abcdef1234567890abcdef1234567890abcdef1234567890",
			wantErr:  false,
		},
		{
			name: "triggers the GET fallback when Docker-Content-Digest is missing",
			setupResp: func() *http.Response {
				return &http.Response{
					StatusCode: http.StatusOK,
					Status:     "200 OK",
					Header:     http.Header{},
					Body:       http.NoBody,
				}
			},
			wantErr:   true,
			wantErrIs: errHeadFallback,
		},
		{
			name: "includes www-authenticate header in error for 401",
			setupResp: func() *http.Response {
				return &http.Response{
					StatusCode: http.StatusUnauthorized,
					Status:     "401 Unauthorized",
					Header:     http.Header{"Www-Authenticate": []string{"Bearer realm=\"https://auth.example.com/token\""}},
					Body:       http.NoBody,
				}
			},
			expected: "",
			wantErr:  true,
		},
		{
			name: "normalizes sha256 prefix from header",
			setupResp: func() *http.Response {
				return &http.Response{
					StatusCode: http.StatusOK,
					Status:     "200 OK",
					Header:     http.Header{"Docker-Content-Digest": []string{"sha256:abc"}},
					Body:       http.NoBody,
				}
			},
			expected: "abc",
			wantErr:  false,
		},
		{
			name: "asks for the GET fallback when Docker-Content-Digest has no hash",
			setupResp: func() *http.Response {
				return &http.Response{
					StatusCode: http.StatusOK,
					Status:     "200 OK",
					Header:     http.Header{"Docker-Content-Digest": []string{"sha256:"}},
					Body:       http.NoBody,
				}
			},
			wantErr:   true,
			wantErrIs: errHeadFallback,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			resp := tt.setupResp()
			if resp.Body != nil {
				defer resp.Body.Close()
			}

			got, err := extractHeadDigest(newTestLogger(t), resp)
			if tt.wantErr {
				require.Error(t, err)
				assert.Empty(t, got)

				if tt.wantErrIs != nil {
					require.ErrorIs(t, err, tt.wantErrIs)
				}

				return
			}

			require.NoError(t, err)
			assert.Equal(t, tt.expected, got)
		})
	}
}

// TestExtractGetDigest verifies digest extraction from a GET response's header,
// JSON body, or plain text body, and the errors for responses without one.
func TestExtractGetDigest(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		setupResp func() *http.Response
		expected  string
		wantErr   bool
		// errContains is the expected error text, empty to skip the check.
		errContains string
	}{
		{
			name: "extracts digest from response header",
			setupResp: func() *http.Response {
				return &http.Response{
					StatusCode: http.StatusOK,
					Status:     "200 OK",
					Header:     http.Header{"Docker-Content-Digest": []string{"sha256:abcdef1234567890abcdef1234567890abcdef1234567890abcdef1234567890"}},
					Body:       http.NoBody,
				}
			},
			expected: "abcdef1234567890abcdef1234567890abcdef1234567890abcdef1234567890",
			wantErr:  false,
		},
		{
			name: "extracts digest from JSON manifest body with valid content type",
			setupResp: func() *http.Response {
				body, err := json.Marshal(map[string]string{"digest": "sha256:abcdef1234567890abcdef1234567890abcdef1234567890abcdef1234567890"})
				if err != nil {
					panic(err)
				}

				return &http.Response{
					StatusCode: http.StatusOK,
					Status:     "200 OK",
					Header:     http.Header{"Content-Type": []string{"application/vnd.docker.distribution.manifest.v2+json"}},
					Body:       io.NopCloser(strings.NewReader(string(body))),
				}
			},
			expected: "abcdef1234567890abcdef1234567890abcdef1234567890abcdef1234567890",
			wantErr:  false,
		},
		{
			name: "returns error when JSON body has empty digest field",
			setupResp: func() *http.Response {
				body, err := json.Marshal(map[string]string{"digest": ""})
				if err != nil {
					panic(err)
				}

				return &http.Response{
					StatusCode: http.StatusOK,
					Status:     "200 OK",
					Header:     http.Header{"Content-Type": []string{"application/vnd.oci.image.manifest.v1+json"}},
					Body:       io.NopCloser(strings.NewReader(string(body))),
				}
			},
			expected: "",
			wantErr:  true,
		},
		{
			name: "rejects JSON body with unsupported content type",
			setupResp: func() *http.Response {
				body, err := json.Marshal(map[string]string{"digest": "sha256:abc"})
				if err != nil {
					panic(err)
				}

				return &http.Response{
					StatusCode: http.StatusOK,
					Status:     "200 OK",
					Header:     http.Header{"Content-Type": []string{"text/plain"}},
					Body:       io.NopCloser(strings.NewReader(string(body))),
				}
			},
			expected: "",
			wantErr:  true,
		},
		{
			name: "extracts digest from plain text body starting with sha256",
			setupResp: func() *http.Response {
				return &http.Response{
					StatusCode: http.StatusOK,
					Status:     "200 OK",
					Header:     http.Header{"Content-Type": []string{"text/plain"}},
					Body:       io.NopCloser(strings.NewReader("sha256:abcdef1234567890abcdef1234567890abcdef1234567890abcdef1234567890")),
				}
			},
			expected: "abcdef1234567890abcdef1234567890abcdef1234567890abcdef1234567890",
			wantErr:  false,
		},
		{
			name: "returns error when body is too short for plain text digest",
			setupResp: func() *http.Response {
				return &http.Response{
					StatusCode: http.StatusOK,
					Status:     "200 OK",
					Header:     http.Header{"Content-Type": []string{"text/plain"}},
					Body:       io.NopCloser(strings.NewReader("sha256:abc")),
				}
			},
			expected: "",
			wantErr:  true,
		},
		{
			name: "returns error when body is empty",
			setupResp: func() *http.Response {
				return &http.Response{
					StatusCode: http.StatusOK,
					Status:     "200 OK",
					Header:     http.Header{},
					Body:       io.NopCloser(strings.NewReader("")),
				}
			},
			expected: "",
			wantErr:  true,
		},
		{
			name: "returns error when body is whitespace only",
			setupResp: func() *http.Response {
				return &http.Response{
					StatusCode: http.StatusOK,
					Status:     "200 OK",
					Header:     http.Header{},
					Body:       io.NopCloser(strings.NewReader("   \n\t  ")),
				}
			},
			expected: "",
			wantErr:  true,
		},
		{
			name: "returns error when body is invalid JSON without sha256 prefix",
			setupResp: func() *http.Response {
				return &http.Response{
					StatusCode: http.StatusOK,
					Status:     "200 OK",
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader("not json")),
				}
			},
			expected: "",
			wantErr:  true,
		},
		{
			name: "returns error when reading body fails",
			setupResp: func() *http.Response {
				return &http.Response{
					StatusCode: http.StatusOK,
					Status:     "200 OK",
					Header:     http.Header{},
					Body:       io.NopCloser(iotest.ErrReader(errors.New("simulated read error"))),
				}
			},
			expected:    "",
			wantErr:     true,
			errContains: "failed to read response body",
		},
		{
			name: "returns error when plain text body is not a digest",
			setupResp: func() *http.Response {
				return &http.Response{
					StatusCode: http.StatusOK,
					Status:     "200 OK",
					Header:     http.Header{},
					Body:       io.NopCloser(strings.NewReader("invalid-digest-format")),
				}
			},
			wantErr:     true,
			errContains: "invalid digest format in body",
		},
		{
			name: "prefers the digest header over an unparseable body",
			setupResp: func() *http.Response {
				return &http.Response{
					StatusCode: http.StatusOK,
					Status:     "200 OK",
					Header:     http.Header{"Docker-Content-Digest": []string{testDigestHash}},
					Body:       io.NopCloser(strings.NewReader("invalid-json")),
				}
			},
			expected: NormalizeDigest(newTestLogger(t), testDigestHash),
		},
		{
			name: "extracts digest from JSON body with application/json content type",
			setupResp: func() *http.Response {
				return &http.Response{
					StatusCode: http.StatusOK,
					Status:     "200 OK",
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(fmt.Sprintf(`{"digest": "%s"}`, testDigestHash))),
				}
			},
			expected: NormalizeDigest(newTestLogger(t), testDigestHash),
		},
		{
			name: "extracts digest from OCI image index JSON body",
			setupResp: func() *http.Response {
				return &http.Response{
					StatusCode: http.StatusOK,
					Status:     "200 OK",
					Header:     http.Header{"Content-Type": []string{"application/vnd.oci.image.index.v1+json"}},
					Body: io.NopCloser(strings.NewReader(
						`{"digest": "sha256:ociindexdigest123456789012345678901234567890123456789012345678901234567890"}`,
					)),
				}
			},
			expected: "ociindexdigest123456789012345678901234567890123456789012345678901234567890",
		},
		{
			name: "returns error when JSON body has no digest field",
			setupResp: func() *http.Response {
				return &http.Response{
					StatusCode: http.StatusOK,
					Status:     "200 OK",
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"other_field": "value"}`)),
				}
			},
			wantErr:     true,
			errContains: "empty digest in JSON manifest",
		},
		{
			name: "rejects JSON body without content type",
			setupResp: func() *http.Response {
				return &http.Response{
					StatusCode: http.StatusOK,
					Status:     "200 OK",
					Header:     http.Header{},
					Body:       io.NopCloser(strings.NewReader(`{"digest": "sha256:missingcontenttypedigest"}`)),
				}
			},
			wantErr:     true,
			errContains: "unsupported content type for JSON parsing",
		},
		{
			name: "falls back to the body when the digest header has no hash",
			setupResp: func() *http.Response {
				return &http.Response{
					StatusCode: http.StatusOK,
					Status:     "200 OK",
					Header:     http.Header{"Docker-Content-Digest": []string{"sha256:"}},
					Body:       io.NopCloser(strings.NewReader(testDigestHash)),
				}
			},
			expected: NormalizeDigest(newTestLogger(t), testDigestHash),
		},
		{
			name: "returns error when the digest header has no hash and the body is empty",
			setupResp: func() *http.Response {
				return &http.Response{
					StatusCode: http.StatusOK,
					Status:     "200 OK",
					Header:     http.Header{"Docker-Content-Digest": []string{"sha256:"}},
					Body:       http.NoBody,
				}
			},
			wantErr:     true,
			errContains: "missing digest header and empty body",
		},
		{
			name: "computes the digest of an OCI image index body without a digest field",
			setupResp: func() *http.Response {
				return &http.Response{
					StatusCode: http.StatusOK,
					Status:     "200 OK",
					Header:     http.Header{"Content-Type": []string{"application/vnd.oci.image.index.v1+json"}},
					Body:       io.NopCloser(strings.NewReader(testIndexBody)),
				}
			},
			expected: sha256Hex(testIndexBody),
		},
		{
			name: "computes the digest of a Docker manifest list body from its exact bytes",
			setupResp: func() *http.Response {
				return &http.Response{
					StatusCode: http.StatusOK,
					Status:     "200 OK",
					Header:     http.Header{"Content-Type": []string{"application/vnd.docker.distribution.manifest.list.v2+json"}},
					Body:       io.NopCloser(strings.NewReader(testManifestListBody)),
				}
			},
			expected: sha256Hex(testManifestListBody),
		},
		{
			name: "computes the digest of an OCI image manifest body without a digest field",
			setupResp: func() *http.Response {
				return &http.Response{
					StatusCode: http.StatusOK,
					Status:     "200 OK",
					Header:     http.Header{"Content-Type": []string{"application/vnd.oci.image.manifest.v1+json"}},
					Body:       io.NopCloser(strings.NewReader(testImageManifestBody)),
				}
			},
			expected: sha256Hex(testImageManifestBody),
		},
		{
			name: "returns error for schema 2 JSON that is not a manifest",
			setupResp: func() *http.Response {
				return &http.Response{
					StatusCode: http.StatusOK,
					Status:     "200 OK",
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"schemaVersion": 2, "status": "pending"}`)),
				}
			},
			wantErr:     true,
			errContains: "empty digest in JSON manifest",
		},
		{
			name: "returns error for a schema 2 manifest without layers",
			setupResp: func() *http.Response {
				return &http.Response{
					StatusCode: http.StatusOK,
					Status:     "200 OK",
					Header:     http.Header{"Content-Type": []string{"application/vnd.oci.image.manifest.v1+json"}},
					Body: io.NopCloser(strings.NewReader(
						`{"schemaVersion": 2, "config": {"digest": "sha256:3333333333333333333333333333333333333333333333333333333333333333"}}`,
					)),
				}
			},
			wantErr:     true,
			errContains: "empty digest in JSON manifest",
		},
		{
			name: "returns error for a schema 1 manifest without a digest field",
			setupResp: func() *http.Response {
				return &http.Response{
					StatusCode: http.StatusOK,
					Status:     "200 OK",
					Header:     http.Header{"Content-Type": []string{"application/vnd.docker.distribution.manifest.v1+prettyjws"}},
					Body:       io.NopCloser(strings.NewReader(`{"schemaVersion": 1, "name": "test/image", "tag": "latest"}`)),
				}
			},
			wantErr:     true,
			errContains: "empty digest in JSON manifest",
		},
		{
			name: "returns error when JSON body digest has no hash",
			setupResp: func() *http.Response {
				return &http.Response{
					StatusCode: http.StatusOK,
					Status:     "200 OK",
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"digest": "sha256:"}`)),
				}
			},
			wantErr:     true,
			errContains: "empty digest in JSON manifest",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			resp := tt.setupResp()
			if resp.Body != nil {
				defer resp.Body.Close()
			}

			got, err := extractGetDigest(newTestLogger(t), resp)
			if tt.wantErr {
				require.Error(t, err)
				assert.Empty(t, got)

				if tt.errContains != "" {
					require.ErrorContains(t, err, tt.errContains)
				}

				return
			}

			require.NoError(t, err)
			assert.Equal(t, tt.expected, got)
		})
	}
}

// TestExtractGetDigest_ManifestSizeLimits verifies that a manifest body may be
// exactly maxManifestSize long and no longer.
func TestExtractGetDigest_ManifestSizeLimits(t *testing.T) {
	t.Parallel()

	const digestPrefix = "sha256:abcdef1234567890abcdef1234567890abcdef1234567890abcdef1234567890"

	tests := []struct {
		name    string
		size    int
		wantErr error
	}{
		{
			name: "accepts body of exactly maxManifestSize",
			size: maxManifestSize,
		},
		{
			name:    "rejects body of maxManifestSize plus one",
			size:    maxManifestSize + 1,
			wantErr: errManifestTooLarge,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			body := digestPrefix + strings.Repeat("a", tc.size-len(digestPrefix))
			resp := &http.Response{
				StatusCode: http.StatusOK,
				Status:     "200 OK",
				Header:     http.Header{"Content-Type": []string{"text/plain"}},
				Body:       io.NopCloser(strings.NewReader(body)),
			}

			t.Cleanup(func() { _ = resp.Body.Close() })

			got, err := extractGetDigest(newTestLogger(t), resp)
			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
				assert.Empty(t, got)

				return
			}

			require.NoError(t, err)
			assert.Equal(t, strings.TrimPrefix(body, "sha256:"), got)
		})
	}
}

// TestMakeManifestRequest verifies the method, authorization, Accept, and
// User-Agent of manifest requests, and the error for an invalid URL.
func TestMakeManifestRequest(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		method      string
		manifestURL string
		token       string
		verify      func(t *testing.T, req *http.Request, err error)
	}{
		{
			name:        "creates HEAD request without auth token",
			method:      http.MethodHead,
			manifestURL: "https://registry.example.com/v2/manifests/latest",
			token:       "",
			verify: func(t *testing.T, req *http.Request, err error) {
				t.Helper()
				require.NoError(t, err)
				require.NotNil(t, req)
				assert.Equal(t, http.MethodHead, req.Method)
				assert.Equal(t, "https://registry.example.com/v2/manifests/latest", req.URL.String())
				assert.Empty(t, req.Header.Get("Authorization"))
			},
		},
		{
			name:        "creates GET request with auth token",
			method:      http.MethodGet,
			manifestURL: "https://registry.example.com/v2/manifests/latest",
			token:       "Bearer abc123",
			verify: func(t *testing.T, req *http.Request, err error) {
				t.Helper()
				require.NoError(t, err)
				require.NotNil(t, req)
				assert.Equal(t, http.MethodGet, req.Method)
				assert.Equal(t, "Bearer abc123", req.Header.Get("Authorization"))
			},
		},
		{
			name:        "sets Accept header for manifest request",
			method:      http.MethodHead,
			manifestURL: "https://registry.example.com/v2/manifests/latest",
			token:       "",
			verify: func(t *testing.T, req *http.Request, err error) {
				t.Helper()
				require.NoError(t, err)
				require.NotNil(t, req)
				accept := req.Header.Get("Accept")
				assert.Contains(t, accept, "application/vnd.docker.distribution.manifest.v2+json")
				assert.Contains(t, accept, "application/vnd.oci.image.manifest.v1+json")
			},
		},
		{
			name:        "sets User-Agent header",
			method:      http.MethodHead,
			manifestURL: "https://registry.example.com/v2/manifests/latest",
			token:       "",
			verify: func(t *testing.T, req *http.Request, err error) {
				t.Helper()
				require.NoError(t, err)
				require.NotNil(t, req)
				assert.NotEmpty(t, req.Header.Get("User-Agent"))
			},
		},
		{
			name:        "returns error for invalid URL",
			method:      http.MethodHead,
			manifestURL: "://invalid-url",
			token:       "",
			verify: func(t *testing.T, req *http.Request, err error) {
				t.Helper()
				require.Error(t, err)
				assert.Nil(t, req)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			ctx := context.Background()
			req, err := makeManifestRequest(ctx, tt.method, tt.manifestURL, tt.token)
			tt.verify(t, req, err)
		})
	}
}

// TestDigestLookup_retryManifest verifies the outcome of retrying a manifest
// request on another host, which is a digest, a GET fallback or an error.
func TestDigestLookup_retryManifest(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		method      string
		updatedURL  string
		token       string
		setupClient func(t *testing.T) *mockAuth.MockClient
		expected    string
		wantErr     bool
		rateLimited bool
		// wantErrIs, when set, is an error the result must wrap.
		wantErrIs error
		// wantErrContains, when set, is text the error must contain.
		wantErrContains string
		// wantErrNotContains, when set, is text the error must not contain.
		wantErrNotContains string
		// currentURL is the URL the retry runs on. Empty means the original host.
		currentURL string
		// redirected reports that the retry runs on the host the registry's
		// challenge redirected to.
		redirected bool
	}{
		{
			name:       "returns digest from successful retry response",
			method:     http.MethodHead,
			updatedURL: "https://registry.example.com/v2/manifests/latest",
			token:      "Bearer token123",
			setupClient: func(t *testing.T) *mockAuth.MockClient {
				t.Helper()
				mc := mockAuth.NewMockClient(t)
				mc.EXPECT().Do(mock.Anything).Return(&http.Response{
					StatusCode: http.StatusOK,
					Status:     "200 OK",
					Header:     http.Header{"Docker-Content-Digest": []string{"sha256:abcdef1234567890abcdef1234567890abcdef1234567890abcdef1234567890"}},
					Body:       http.NoBody,
					Request:    &http.Request{URL: mustParseURL("https://registry.example.com/v2/manifests/latest")},
				}, nil)

				return mc
			},
			expected: "abcdef1234567890abcdef1234567890abcdef1234567890abcdef1234567890",
			wantErr:  false,
		},
		{
			name:       "returns error when client Do fails",
			method:     http.MethodHead,
			updatedURL: "https://registry.example.com/v2/manifests/latest",
			token:      "",
			setupClient: func(t *testing.T) *mockAuth.MockClient {
				t.Helper()
				mc := mockAuth.NewMockClient(t)
				mc.EXPECT().Do(mock.Anything).Return(nil, errors.New("connection refused"))

				return mc
			},
			expected: "",
			wantErr:  true,
		},
		{
			name:       "returns error when manifest response is invalid",
			method:     http.MethodGet,
			updatedURL: "https://registry.example.com/v2/manifests/latest",
			token:      "",
			setupClient: func(t *testing.T) *mockAuth.MockClient {
				t.Helper()
				mc := mockAuth.NewMockClient(t)
				mc.EXPECT().Do(mock.Anything).Return(&http.Response{
					StatusCode: http.StatusInternalServerError,
					Status:     "500 Internal Server Error",
					Header:     http.Header{},
					Body:       http.NoBody,
					Request:    &http.Request{URL: mustParseURL("https://registry.example.com/v2/manifests/latest")},
				}, nil)

				return mc
			},
			expected: "",
			wantErr:  true,
		},
		{
			name:       "returns rate-limit error on 429",
			method:     http.MethodHead,
			updatedURL: "https://registry.example.com/v2/manifests/latest",
			token:      "",
			setupClient: func(t *testing.T) *mockAuth.MockClient {
				t.Helper()

				header := http.Header{}
				header.Set("Retry-After", "7200")

				mc := mockAuth.NewMockClient(t)
				mc.EXPECT().Do(mock.Anything).Return(&http.Response{
					StatusCode: http.StatusTooManyRequests,
					Status:     "429 Too Many Requests",
					Header:     header,
					Body:       io.NopCloser(strings.NewReader("toomanyrequests: retry-after: 2h, allowed: 44000/minute")),
					Request:    &http.Request{URL: mustParseURL("https://registry.example.com/v2/manifests/latest")},
				}, nil)

				return mc
			},
			expected:    "",
			wantErr:     true,
			rateLimited: true,
		},
		{
			name:        "returns error when the GET retry on the redirect host asks for the original host",
			method:      http.MethodGet,
			updatedURL:  "https://ghcr.io/v2/manifests/latest",
			currentURL:  "https://ghcr.io/v2/manifests/latest",
			redirected:  true,
			setupClient: unauthorizedManifestClient,
			wantErr:     true,
			wantErrIs:   errUnresolvedManifestRetry,
			// The error names the original-host URL the registry asked for.
			wantErrContains: "https://registry.example.com/v2/manifests/latest",
		},
		{
			name:        "leaves the query out of the URL the registry asked for",
			method:      http.MethodGet,
			updatedURL:  "https://ghcr.io/v2/manifests/latest?sig=secret",
			currentURL:  "https://ghcr.io/v2/manifests/latest?sig=secret",
			redirected:  true,
			setupClient: unauthorizedManifestClient,
			wantErr:     true,
			wantErrIs:   errUnresolvedManifestRetry,
			// The redirect target's signed query stays on the URL Watchtower
			// would request next, but not in the error.
			wantErrContains:    "https://registry.example.com/v2/manifests/latest",
			wantErrNotContains: "sig=secret",
		},
		{
			name:       "asks for the GET fallback when the HEAD retry fails",
			method:     http.MethodHead,
			updatedURL: "https://registry.example.com/v2/manifests/latest",
			setupClient: func(t *testing.T) *mockAuth.MockClient {
				t.Helper()
				mc := mockAuth.NewMockClient(t)
				mc.EXPECT().Do(mock.Anything).Return(&http.Response{
					StatusCode: http.StatusInternalServerError,
					Status:     "500 Internal Server Error",
					Header:     http.Header{},
					Body:       http.NoBody,
					Request:    &http.Request{URL: mustParseURL("https://registry.example.com/v2/manifests/latest")},
				}, nil)

				return mc
			},
			wantErr:   true,
			wantErrIs: errHeadFallback,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			client := tt.setupClient(t)

			currentURL := cmp.Or(tt.currentURL, "https://registry.example.com/v2/manifests/latest")

			lookup := digestLookup{
				log:          newTestLogger(t),
				c:            nil,
				client:       client,
				session:      auth.NewSession(registryConfig.Registry{}, ratelimit.New()),
				fields:       nil,
				registryAuth: "",
				endpoints:    nil,
				tag:          "",
				original:     url.URL{Scheme: "https", Host: "registry.example.com"},
				limitKey:     "registry.example.com",
			}

			retry := &manifestTarget{
				parsedURL:  mustParseURL(currentURL),
				url:        tt.updatedURL,
				token:      tt.token,
				redirected: tt.redirected,
			}

			got, err := lookup.retryManifest(t.Context(), tt.method, retry)
			if tt.wantErr {
				require.Error(t, err)
				assert.Empty(t, got)
				assert.Equal(t, tt.rateLimited, ratelimit.Is(err))

				if tt.wantErrIs != nil {
					require.ErrorIs(t, err, tt.wantErrIs)
				}

				if tt.wantErrContains != "" {
					require.ErrorContains(t, err, tt.wantErrContains)
				}

				if tt.wantErrNotContains != "" {
					assert.NotContains(t, err.Error(), tt.wantErrNotContains)
				}

				return
			}

			require.NoError(t, err)
			assert.Equal(t, tt.expected, got)
		})
	}
}
