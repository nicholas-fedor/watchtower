package image

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	cerrdefs "github.com/containerd/errdefs"
	dockerContainer "github.com/moby/moby/api/types/container"
	dockerImage "github.com/moby/moby/api/types/image"
	dockerClient "github.com/moby/moby/client"

	"github.com/nicholas-fedor/watchtower/internal/container"
	"github.com/nicholas-fedor/watchtower/internal/container/labels"
	mockContainer "github.com/nicholas-fedor/watchtower/internal/container/mocks"
	"github.com/nicholas-fedor/watchtower/internal/registry/auth"
	"github.com/nicholas-fedor/watchtower/internal/registry/digest"
	"github.com/nicholas-fedor/watchtower/internal/registry/ratelimit"
	registryConfig "github.com/nicholas-fedor/watchtower/internal/settings/config/registry"
	updateConfig "github.com/nicholas-fedor/watchtower/internal/settings/config/update"
	"github.com/nicholas-fedor/watchtower/internal/testutil/containerfixture"
	"github.com/nicholas-fedor/watchtower/internal/testutil/httpstub"
	"github.com/nicholas-fedor/watchtower/internal/testutil/logcapture"
	"github.com/nicholas-fedor/watchtower/internal/testutil/modelfixture"
)

// Errors of a pull that a registry rate limited.
const (
	// rateLimitedMessage is the error the daemon reports.
	rateLimitedMessage = "toomanyrequests: retry-after: 2h, allowed: 44000/minute"
	// wantRateLimitedPull is the pull's error for that report. It names the
	// pull and the image once, before the limit.
	wantRateLimitedPull = "failed to pull image: ghcr.io/linuxserver/nginx:latest: " +
		"registry rate limited: retry-after 2h0m0s allowed 44000 per 1m0s"
	// hubPullLimit is Docker Hub's pull rate limit as an engine using the
	// containerd image store reports it.
	hubPullLimit = "error from registry: You have reached your unauthenticated pull rate limit. " +
		"https://www.docker.com/increase-rate-limit"
	// wantHubPullLimit is the pull's error for that report.
	wantHubPullLimit = "failed to pull image: docker.io/library/nginx:latest: registry rate limited: " + hubPullLimit
)

// Test values shared across the image client tests.
var (
	// buildIdentity is the build record the daemon keeps for an image it built.
	buildIdentity = []dockerImage.BuildIdentity{{Ref: "build-ref"}}
	// unservedResponses maps a name to the manifest response of a registry
	// that does not serve a tag.
	unservedResponses = map[string]struct {
		status int
		header http.Header
	}{
		"missing manifest": {status: http.StatusNotFound},
		"refused repository": {status: http.StatusUnauthorized, header: http.Header{
			"Www-Authenticate": {`Bearer realm="https://auth.example.com/token",service="registry",error="insufficient_scope"`},
		}},
	}
)

// newTestImageClient returns an image client on api with a daemon info cache of
// its own, so tests never share a cached Info answer.
//
// Parameters:
//   - api: Docker API the client calls.
//   - log: Logger for the client.
//   - settings: Registry request settings.
//   - limiter: Registry rate limiter.
//
// Returns:
//   - Client: Client ready for the test.
func newTestImageClient(api dockerClient.APIClient, log *zerolog.Logger, settings registryConfig.Registry, limiter *ratelimit.Limiter) Client {
	client := NewClient(api, log, auth.NewSession(settings, limiter), nil)
	client.daemonInfo = &daemonInfoCache{}

	return client
}

// pullResponse returns a mock image pull response whose progress stream ends with
// waitErr, nil for a pull that finished.
//
// Parameters:
//   - t: Test that owns the mock.
//   - waitErr: Error the progress stream ends with.
//
// Returns:
//   - *mockContainer.MockImagePullResponse: Response the pull waits on and closes once.
func pullResponse(t *testing.T, waitErr error) *mockContainer.MockImagePullResponse {
	t.Helper()

	response := mockContainer.NewMockImagePullResponse(t)
	response.EXPECT().Wait(mock.Anything).Return(waitErr).Once()
	response.EXPECT().Close().Return(nil).Once()

	return response
}

// digestRegistry starts a stub registry that needs no authentication and reports
// remoteDigest for the latest tag of test/image.
//
// Parameters:
//   - t: Test that owns the registry.
//   - remoteDigest: Digest the registry reports.
//
// Returns:
//   - *httpstub.Server: The registry.
func digestRegistry(t *testing.T, remoteDigest string) *httpstub.Server {
	t.Helper()

	server := httpstub.New(t)
	server.AppendHandlers(
		httpstub.CombineHandlers(
			httpstub.VerifyRequest(t, http.MethodGet, httpstub.Path("/v2/")),
			httpstub.RespondWith(http.StatusOK, "", nil),
		),
		httpstub.CombineHandlers(
			httpstub.VerifyRequest(t, http.MethodHead, httpstub.Path("/v2/test/image/manifests/latest")),
			httpstub.RespondWith(http.StatusOK, "", http.Header{digest.ContentDigestHeader: {remoteDigest}}),
		),
	)

	return server
}

// unservedRegistry starts a stub registry that needs no authentication and
// does not serve the latest tag of test/image. Its manifest HEAD response has
// the status and headers passed in.
//
// Parameters:
//   - t: Test that owns the registry.
//   - status: Status of the manifest response.
//   - header: Headers of the manifest response.
//
// Returns:
//   - *httpstub.Server: The registry.
func unservedRegistry(t *testing.T, status int, header http.Header) *httpstub.Server {
	t.Helper()

	server := httpstub.New(t)
	server.AppendHandlers(
		httpstub.CombineHandlers(
			httpstub.VerifyRequest(t, http.MethodGet, httpstub.Path("/v2/")),
			httpstub.RespondWith(http.StatusOK, "", nil),
		),
		httpstub.CombineHandlers(
			httpstub.VerifyRequest(t, http.MethodHead, httpstub.Path("/v2/test/image/manifests/latest")),
			httpstub.RespondWith(status, "", header),
		),
	)

	return server
}

// denyingTokenRegistry starts a stub registry whose token service denies the
// token request for test/image with 403, as GHCR does for a repository the
// request cannot read.
//
// Parameters:
//   - t: Test that owns the registry.
//
// Returns:
//   - *httpstub.Server: The registry.
func denyingTokenRegistry(t *testing.T) *httpstub.Server {
	t.Helper()

	server := httpstub.New(t)
	challenge := fmt.Sprintf(`Bearer realm="http://%s/token",service="denying",scope="repository:test/image:pull"`, server.Addr())
	server.AppendHandlers(
		httpstub.CombineHandlers(
			httpstub.VerifyRequest(t, http.MethodGet, httpstub.Path("/v2/")),
			httpstub.RespondWith(http.StatusUnauthorized, "", http.Header{"WWW-Authenticate": {challenge}}),
		),
		httpstub.CombineHandlers(
			httpstub.VerifyRequest(t, http.MethodGet, httpstub.Path("/token")),
			httpstub.RespondWith(http.StatusForbidden, `{"errors":[{"code":"DENIED"}]}`, nil),
		),
	)

	return server
}

// waitFor returns the value ch delivers within timeout, and fails the test when
// none arrives.
//
// Parameters:
//   - t: Test that receives the failure.
//   - ch: Channel to receive from.
//   - timeout: How long to wait.
//
// Returns:
//   - T: The received value.
func waitFor[T any](t *testing.T, ch <-chan T, timeout time.Duration) T {
	t.Helper()

	select {
	case value := <-ch:
		return value
	case <-time.After(timeout):
		require.FailNow(t, "timed out waiting for a value", "after %s", timeout)

		var zero T

		return zero
	}
}

// requirePullError checks that a pull of the image failed with a [PullError]
// wrapping the engine's error unchanged.
//
// The error names Docker as the engine because the image client never sets
// the Podman field. The caller that knows the engine sets it.
//
// Parameters:
//   - t: Test that receives the failure.
//   - err: The pull's error.
//   - image: The image the pull was for.
//   - engineErr: The engine's error message.
func requirePullError(t *testing.T, err error, image, engineErr string) {
	t.Helper()

	pullErr, ok := errors.AsType[*PullError](err)
	require.True(t, ok, "want a *PullError, got %T: %v", err, err)
	assert.Equal(t, image, pullErr.Image)
	assert.False(t, pullErr.Podman)
	require.EqualError(t, pullErr.Err, engineErr)
	require.EqualError(t, err, "Docker could not pull "+image+": "+engineErr)
}

// TestImageClient_warnOnHeadFailed verifies when a failed HEAD request is
// reported as a warning: always, never, or, in auto mode, only for registries
// that count HEAD requests against a rate limit.
func TestImageClient_warnOnHeadFailed(t *testing.T) {
	t.Parallel()

	containerUnknown := modelfixture.Container(containerfixture.WithImageName("unknown.repo/prefix/imagename:latest"))
	containerKnown := modelfixture.Container(containerfixture.WithImageName("docker.io/prefix/imagename:latest"))
	c := Client{}

	t.Run(`warn on head failure is set to "always"`, func(t *testing.T) {
		t.Parallel()

		t.Run("should always return true", func(t *testing.T) {
			t.Parallel()

			assert.True(t, c.warnOnHeadFailed(containerUnknown, warnAlways))
			assert.True(t, c.warnOnHeadFailed(containerKnown, warnAlways))
		})
	})

	t.Run(`warn on head failure is set to "auto"`, func(t *testing.T) {
		t.Parallel()

		t.Run("should return false for unknown repos", func(t *testing.T) {
			t.Parallel()

			assert.False(t, c.warnOnHeadFailed(containerUnknown, warnAuto))
		})

		t.Run("should return true for known repos", func(t *testing.T) {
			t.Parallel()

			assert.True(t, c.warnOnHeadFailed(containerKnown, warnAuto))
		})
	})

	t.Run(`warn on head failure is set to "never"`, func(t *testing.T) {
		t.Parallel()

		t.Run("should never return true", func(t *testing.T) {
			t.Parallel()

			assert.False(t, c.warnOnHeadFailed(containerUnknown, warnNever))
			assert.False(t, c.warnOnHeadFailed(containerKnown, warnNever))
		})
	})
}

// TestImageClient_performImagePull verifies how a pull reports failures and
// paces itself:
//   - A pull the engine fails is a [PullError] carrying the engine's error
//     unchanged.
//   - A pull waits for its progress stream.
//   - A rate limit reported when the pull starts or in its stream is a
//     rate-limit error.
//   - Pulls back off and retry after a short rate limit.
//   - Pulls queue per registry host and credential scope, and a host in
//     rate-limit cooldown holds back only its own pulls.
//
// Pulls share package-level slots per registry host and check timing, so the
// test does not run in parallel.
func TestImageClient_performImagePull(t *testing.T) {
	// The engine's error reaches the caller unchanged, so its category still
	// reads through the PullError.
	t.Run("the engine fails the pull", func(t *testing.T) {
		tests := []struct {
			name      string
			engineErr error
			category  func(error) bool
		}{
			{name: "authentication required", engineErr: cerrdefs.ErrUnauthenticated.WithMessage("unauthorized: authentication required"), category: cerrdefs.IsUnauthorized},
			{name: "image not found", engineErr: cerrdefs.ErrNotFound.WithMessage("manifest unknown"), category: cerrdefs.IsNotFound},
			{name: "server error", engineErr: errors.New("Error response from daemon: internal server error"), category: nil},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				image := "registry.example.com/app:latest"

				api := newImageAPI(t)
				api.EXPECT().ImagePull(mock.Anything, image, mock.Anything).Return(nil, tt.engineErr).Once()

				log, logbuf := logcapture.New(zerolog.DebugLevel)
				i := newTestImageClient(api, log, registryConfig.Registry{}, ratelimit.New())

				err := i.performImagePull(t.Context(), image, dockerClient.ImagePullOptions{})
				requirePullError(t, err, image, tt.engineErr.Error())
				require.ErrorIs(t, err, tt.engineErr)

				if tt.category != nil {
					assert.True(t, tt.category(err))
				}

				assert.Regexp(t, `level=debug msg="Failed to initiate image pull"`, logbuf.String())
				assert.NotContains(t, logbuf.String(), "level=warn")
			})
		}
	})

	t.Run("draining an image pull progress stream", func(t *testing.T) {
		t.Run("waits for a successful JSON progress stream", func(t *testing.T) {
			api := newImageAPI(t)
			api.EXPECT().ImagePull(mock.Anything, "registry.example.com/app:latest", dockerClient.ImagePullOptions{}).
				Return(pullResponse(t, nil), nil).Once()

			i := newTestImageClient(api, newTestLogger(t), registryConfig.Registry{}, ratelimit.New())

			require.NoError(t, i.performImagePull(t.Context(), "registry.example.com/app:latest", dockerClient.ImagePullOptions{}))
		})

		t.Run("returns the engine's error when the stream reports a failure", func(t *testing.T) {
			// The engine's text for a registry that did not answer in time.
			const engineErr = `failed to copy: httpReadSeeker: failed open: failed to do request: ` +
				`Get "https://ghcr.io/v2/linuxserver/lidarr/manifests/sha256:7f4e": net/http: timeout awaiting response headers`

			api := newImageAPI(t)
			api.EXPECT().ImagePull(mock.Anything, "registry.example.com/app:latest", dockerClient.ImagePullOptions{}).
				Return(pullResponse(t, errors.New(engineErr)), nil).Once()

			i := newTestImageClient(api, newTestLogger(t), registryConfig.Registry{}, ratelimit.New())

			err := i.performImagePull(t.Context(), "registry.example.com/app:latest", dockerClient.ImagePullOptions{})
			requirePullError(t, err, "registry.example.com/app:latest", engineErr)
		})

		t.Run("returns a rate-limit error when the stream reports toomanyrequests", func(t *testing.T) {
			api := newImageAPI(t)
			api.EXPECT().ImagePull(mock.Anything, "ghcr.io/linuxserver/nginx:latest", dockerClient.ImagePullOptions{}).
				Return(pullResponse(t, errors.New(rateLimitedMessage)), nil).Once()

			i := newTestImageClient(api, newTestLogger(t), registryConfig.Registry{}, ratelimit.New())

			err := i.performImagePull(t.Context(), "ghcr.io/linuxserver/nginx:latest", dockerClient.ImagePullOptions{})
			assert.True(t, ratelimit.Is(err), "unexpected error %v", err)
			// A Retry-After beyond the honor window ends the retries at once.
			assert.EqualError(t, err, wantRateLimitedPull)
		})

		t.Run("returns a rate-limit error when ImagePull fails with toomanyrequests", func(t *testing.T) {
			api := newImageAPI(t)
			api.EXPECT().ImagePull(mock.Anything, "ghcr.io/linuxserver/nginx:latest", dockerClient.ImagePullOptions{}).
				Return(nil, errors.New(rateLimitedMessage)).Once()

			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()

			i := newTestImageClient(api, newTestLogger(t), registryConfig.Registry{}, ratelimit.New())

			err := i.performImagePull(ctx, "ghcr.io/linuxserver/nginx:latest", dockerClient.ImagePullOptions{})
			assert.True(t, ratelimit.Is(err), "unexpected error %v", err)
			assert.EqualError(t, err, wantRateLimitedPull)
		})

		t.Run("returns a rate-limit error after one attempt when the engine reports Docker Hub's pull rate limit", func(t *testing.T) {
			// Docker Engine 29.10 and later classify the limit from the registry's 429.
			api := newImageAPI(t)
			api.EXPECT().ImagePull(mock.Anything, "docker.io/library/nginx:latest", dockerClient.ImagePullOptions{}).
				Return(pullResponse(t, cerrdefs.ErrResourceExhausted.WithMessage(hubPullLimit)), nil).Once()

			i := newTestImageClient(api, newTestLogger(t), registryConfig.Registry{}, ratelimit.New())

			err := i.performImagePull(t.Context(), "docker.io/library/nginx:latest", dockerClient.ImagePullOptions{})
			assert.True(t, ratelimit.Is(err), "unexpected error %v", err)
			assert.EqualError(t, err, wantHubPullLimit)
		})

		t.Run("backs off and succeeds when the daemon reports a sub-millisecond retry-after", func(t *testing.T) {
			api := newImageAPI(t)
			api.EXPECT().ImagePull(mock.Anything, "ghcr.io/linuxserver/nginx:latest", dockerClient.ImagePullOptions{}).
				Return(nil, errors.New("toomanyrequests: retry-after: 331.163µs, allowed: 44000/minute")).Times(2)
			api.EXPECT().ImagePull(mock.Anything, "ghcr.io/linuxserver/nginx:latest", dockerClient.ImagePullOptions{}).
				Return(pullResponse(t, nil), nil).Once()

			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()

			i := newTestImageClient(api, newTestLogger(t), registryConfig.Registry{}, ratelimit.New())

			started := time.Now()

			require.NoError(t, i.performImagePull(ctx, "ghcr.io/linuxserver/nginx:latest", dockerClient.ImagePullOptions{}))
			// Two bucket waits of at least 100ms and 150ms separate the three pulls.
			assert.GreaterOrEqual(t, time.Since(started), 250*time.Millisecond)
		})
	})

	t.Run("the pull slot context is canceled", func(t *testing.T) {
		t.Run("does not acquire a slot", func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			cancel()

			require.ErrorIs(t, acquirePullSlot(ctx, "ghcr.io"), context.Canceled)
		})

		t.Run("uses a distinct slot per registry host", func(t *testing.T) {
			ghcr := pullSlotFor("ghcr.io")
			hub := pullSlotFor("index.docker.io")

			assert.NotEqual(t, ghcr, hub, "ghcr.io and index.docker.io share a pull slot")
			assert.Equal(t, ghcr, pullSlotFor("ghcr.io"), "ghcr.io has more than one pull slot")
		})

		t.Run("uses distinct slots for anonymous and authenticated GHCR pulls", func(t *testing.T) {
			anon := ratelimit.Scope("ghcr.io", false)
			authed := ratelimit.Scope("ghcr.io", true)

			assert.Equal(t, "ghcr.io|anon", anon)
			assert.Equal(t, "ghcr.io", authed)
			assert.NotEqual(t, authed, anon)

			authEntered := make(chan struct{})
			releaseAuth := make(chan struct{})

			api := newImageAPI(t)
			api.EXPECT().ImagePull(mock.Anything, "ghcr.io/linuxserver/nginx:latest", dockerClient.ImagePullOptions{RegistryAuth: "e30="}).
				RunAndReturn(func(ctx context.Context, _ string, _ dockerClient.ImagePullOptions) (dockerClient.ImagePullResponse, error) {
					close(authEntered)

					select {
					case <-releaseAuth:
					case <-ctx.Done():
					}

					return pullResponse(t, nil), nil
				}).Once()
			api.EXPECT().ImagePull(mock.Anything, "ghcr.io/linuxserver/nginx:latest", dockerClient.ImagePullOptions{}).
				Return(pullResponse(t, nil), nil).Once()

			i := newTestImageClient(api, newTestLogger(t), registryConfig.Registry{}, ratelimit.New())

			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()

			authDone := make(chan error, 1)

			go func() {
				authDone <- i.performImagePull(ctx, "ghcr.io/linuxserver/nginx:latest", dockerClient.ImagePullOptions{RegistryAuth: "e30="})
			}()

			waitFor(t, authEntered, 5*time.Second)

			anonDone := make(chan error, 1)

			go func() {
				anonDone <- i.performImagePull(ctx, "ghcr.io/linuxserver/nginx:latest", dockerClient.ImagePullOptions{})
			}()

			require.NoError(t, waitFor(t, anonDone, time.Second))
			close(releaseAuth)
			require.NoError(t, waitFor(t, authDone, 5*time.Second))
		})
	})

	t.Run("a host is in rate-limit cooldown", func(t *testing.T) {
		t.Run("lets pulls to other registry hosts proceed during the wait", func(t *testing.T) {
			// An anonymous GHCR pull waits on the anonymous limiter key.
			limiter := ratelimit.New()
			limiter.Observe(ratelimit.Scope("ghcr.io", false), &ratelimit.Error{RetryAfter: 800 * time.Millisecond})

			api := newImageAPI(t)
			api.EXPECT().ImagePull(mock.Anything, "ghcr.io/linuxserver/nginx:latest", dockerClient.ImagePullOptions{}).
				Return(pullResponse(t, nil), nil).Once()
			api.EXPECT().ImagePull(mock.Anything, "registry.example.com/app:latest", dockerClient.ImagePullOptions{}).
				Return(pullResponse(t, nil), nil).Once()

			i := newTestImageClient(api, newTestLogger(t), registryConfig.Registry{}, limiter)

			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()

			blocked := make(chan error, 1)

			go func() {
				blocked <- i.performImagePull(ctx, "ghcr.io/linuxserver/nginx:latest", dockerClient.ImagePullOptions{})
			}()

			time.Sleep(50 * time.Millisecond)

			started := time.Now()

			require.NoError(t, i.performImagePull(ctx, "registry.example.com/app:latest", dockerClient.ImagePullOptions{}))
			assert.Less(t, time.Since(started), 300*time.Millisecond)

			// The ghcr.io pull is still waiting out the cooldown.
			select {
			case err := <-blocked:
				require.FailNow(t, "the ghcr.io pull finished during its cooldown", "error %v", err)
			case <-time.After(300 * time.Millisecond):
			}

			require.NoError(t, waitFor(t, blocked, 3*time.Second))
		})

		t.Run("does not start a queued same-host pull during Retry-After cooldown", func(t *testing.T) {
			firstEntered := make(chan struct{})
			releaseFirst := make(chan struct{})
			secondStarted := make(chan time.Time, 1)

			api := newImageAPI(t)
			api.EXPECT().ImagePull(mock.Anything, "ghcr.io/linuxserver/nginx:latest", dockerClient.ImagePullOptions{}).
				RunAndReturn(func(context.Context, string, dockerClient.ImagePullOptions) (dockerClient.ImagePullResponse, error) {
					close(firstEntered)
					<-releaseFirst

					return nil, errors.New("toomanyrequests: retry-after: 1s, allowed: 44000/minute")
				}).Once()
			// The rate limiter retries the first pull once its cooldown ends.
			api.EXPECT().ImagePull(mock.Anything, "ghcr.io/linuxserver/nginx:latest", dockerClient.ImagePullOptions{}).
				RunAndReturn(func(context.Context, string, dockerClient.ImagePullOptions) (dockerClient.ImagePullResponse, error) {
					return pullResponse(t, nil), nil
				}).Maybe()
			api.EXPECT().ImagePull(mock.Anything, "ghcr.io/linuxserver/radarr:latest", dockerClient.ImagePullOptions{}).
				RunAndReturn(func(context.Context, string, dockerClient.ImagePullOptions) (dockerClient.ImagePullResponse, error) {
					secondStarted <- time.Now()

					return pullResponse(t, nil), nil
				}).Once()

			i := newTestImageClient(api, newTestLogger(t), registryConfig.Registry{}, ratelimit.New())

			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()

			firstErr := make(chan error, 1)

			go func() {
				firstErr <- i.performImagePull(ctx, "ghcr.io/linuxserver/nginx:latest", dockerClient.ImagePullOptions{})
			}()

			waitFor(t, firstEntered, 5*time.Second)

			secondErr := make(chan error, 1)

			go func() {
				secondErr <- i.performImagePull(ctx, "ghcr.io/linuxserver/radarr:latest", dockerClient.ImagePullOptions{})
			}()

			time.Sleep(50 * time.Millisecond)

			released := time.Now()

			close(releaseFirst)

			started := waitFor(t, secondStarted, 3*time.Second)
			assert.GreaterOrEqual(t, started.Sub(released), 800*time.Millisecond)

			waitFor(t, firstErr, 3*time.Second)
			require.NoError(t, waitFor(t, secondErr, 3*time.Second))
		})
	})
}

// TestImageClient_RemoveImageByID verifies that the removal of an image includes
// its untagged parents and logs them at debug level. It keeps an image that a
// container uses or that has a tag Watchtower doesn't manage, and it returns an
// error when the image doesn't exist, when a check fails, and when the context
// ends. A container the daemon is removing doesn't count as using the image.
func TestImageClient_RemoveImageByID(t *testing.T) {
	t.Parallel()

	removeOptions := dockerClient.ImageRemoveOptions{Force: true, PruneChildren: true}

	t.Run("debug logging is enabled", func(t *testing.T) {
		t.Parallel()

		t.Run("should log removed and untagged images", func(t *testing.T) {
			t.Parallel()

			imageA := containerfixture.RandomID()
			imageAParent := containerfixture.RandomID()

			api := newImageAPI(t)
			api.EXPECT().ContainerList(mock.Anything, dockerClient.ContainerListOptions{All: true}).Return(dockerClient.ContainerListResult{}, nil).Once()
			api.EXPECT().ImageInspect(mock.Anything, imageA).Return(dockerClient.ImageInspectResult{}, nil).Once()
			api.EXPECT().ImageRemove(mock.Anything, imageA, removeOptions).Return(dockerClient.ImageRemoveResult{Items: []dockerImage.DeleteResponse{
				{Untagged: imageA},
				{Deleted: imageA},
				{Deleted: imageAParent},
			}}, nil).Once()

			log, logbuf := logcapture.New(zerolog.DebugLevel)
			c := newTestImageClient(api, log, registryConfig.Registry{}, ratelimit.New())

			require.NoError(t, c.RemoveImageByID(t.Context(), container.ImageID(imageA), []string{"test-image"}))

			shortA := container.ImageID(imageA).ShortID()
			shortAParent := container.ImageID(imageAParent).ShortID()

			assert.Regexp(t, fmt.Sprintf(`msg="Image removal details" deleted="%s, %s" image_id=%s image_names=\["test-image"\] untagged=%s`, shortA, shortAParent, shortA, shortA), logbuf.String())
			assert.Regexp(t, fmt.Sprintf(`msg="Cleaned up old image" image_id=%s image_names=\["test-image"\]`, shortA), logbuf.String())
		})
	})

	t.Run("image is not found", func(t *testing.T) {
		t.Parallel()

		t.Run("should return an error", func(t *testing.T) {
			t.Parallel()

			image := containerfixture.RandomID()

			api := newImageAPI(t)
			api.EXPECT().ContainerList(mock.Anything, dockerClient.ContainerListOptions{All: true}).Return(dockerClient.ContainerListResult{}, nil).Once()
			api.EXPECT().ImageInspect(mock.Anything, image).
				Return(dockerClient.ImageInspectResult{}, cerrdefs.ErrNotFound.WithMessage("No such image")).Once()

			c := newTestImageClient(api, newTestLogger(t), registryConfig.Registry{}, ratelimit.New())

			err := c.RemoveImageByID(t.Context(), container.ImageID(image), []string{"test-image"})
			assert.True(t, cerrdefs.IsNotFound(err), "unexpected error %v", err)
		})

		t.Run("should return an error when the image disappears before the removal", func(t *testing.T) {
			t.Parallel()

			image := containerfixture.RandomID()

			api := newImageAPI(t)
			api.EXPECT().ContainerList(mock.Anything, dockerClient.ContainerListOptions{All: true}).Return(dockerClient.ContainerListResult{}, nil).Once()
			api.EXPECT().ImageInspect(mock.Anything, image).Return(dockerClient.ImageInspectResult{}, nil).Once()
			api.EXPECT().ImageRemove(mock.Anything, image, removeOptions).
				Return(dockerClient.ImageRemoveResult{}, cerrdefs.ErrNotFound.WithMessage("No such image")).Once()

			c := newTestImageClient(api, newTestLogger(t), registryConfig.Registry{}, ratelimit.New())

			err := c.RemoveImageByID(t.Context(), container.ImageID(image), []string{"test-image"})
			assert.True(t, cerrdefs.IsNotFound(err), "unexpected error %v", err)
		})
	})

	t.Run("image is used by a container", func(t *testing.T) {
		t.Parallel()

		t.Run("should skip removal and return ErrImageInUse for each state", func(t *testing.T) {
			t.Parallel()

			for _, state := range []string{"running", "restarting", "paused", "created", "exited"} {
				t.Run(state, func(t *testing.T) {
					t.Parallel()

					imageA := containerfixture.RandomID()

					api := newImageAPI(t)
					api.EXPECT().ContainerList(mock.Anything, dockerClient.ContainerListOptions{All: true}).Return(dockerClient.ContainerListResult{
						Items: []dockerContainer.Summary{{ImageID: imageA, State: dockerContainer.ContainerState(state)}},
					}, nil).Once()

					c := newTestImageClient(api, newTestLogger(t), registryConfig.Registry{}, ratelimit.New())

					require.ErrorIs(t, c.RemoveImageByID(t.Context(), container.ImageID(imageA), []string{"test-image"}), ErrImageInUse)
				})
			}
		})

		t.Run("should remove the image when the daemon is removing the container", func(t *testing.T) {
			t.Parallel()

			for _, state := range []string{"removing", "dead"} {
				t.Run(state, func(t *testing.T) {
					t.Parallel()

					imageA := containerfixture.RandomID()

					api := newImageAPI(t)
					api.EXPECT().ContainerList(mock.Anything, dockerClient.ContainerListOptions{All: true}).Return(dockerClient.ContainerListResult{
						Items: []dockerContainer.Summary{{ImageID: imageA, State: dockerContainer.ContainerState(state)}},
					}, nil).Once()
					api.EXPECT().ImageInspect(mock.Anything, imageA).Return(dockerClient.ImageInspectResult{}, nil).Once()
					api.EXPECT().ImageRemove(mock.Anything, imageA, removeOptions).Return(dockerClient.ImageRemoveResult{}, nil).Once()

					c := newTestImageClient(api, newTestLogger(t), registryConfig.Registry{}, ratelimit.New())

					require.NoError(t, c.RemoveImageByID(t.Context(), container.ImageID(imageA), []string{"test-image"}))
				})
			}
		})
	})

	t.Run("ContainerList API fails", func(t *testing.T) {
		t.Parallel()

		t.Run("should return an error and not proceed with removal", func(t *testing.T) {
			t.Parallel()

			api := newImageAPI(t)
			api.EXPECT().ContainerList(mock.Anything, dockerClient.ContainerListOptions{All: true}).
				Return(dockerClient.ContainerListResult{}, errors.New("Error response from daemon: Internal server error")).Once()

			c := newTestImageClient(api, newTestLogger(t), registryConfig.Registry{}, ratelimit.New())

			err := c.RemoveImageByID(t.Context(), container.ImageID(containerfixture.RandomID()), []string{"test-image"})
			require.ErrorContains(t, err, "cannot verify image usage")
		})
	})

	t.Run("the context is canceled", func(t *testing.T) {
		t.Parallel()

		t.Run("should return context.Canceled error without warning", func(t *testing.T) {
			t.Parallel()

			ctx, cancel := context.WithCancel(t.Context())
			cancel()

			api := newImageAPI(t)
			api.EXPECT().ContainerList(mock.Anything, dockerClient.ContainerListOptions{All: true}).
				Return(dockerClient.ContainerListResult{}, context.Canceled).Once()

			log, logbuf := logcapture.New(zerolog.WarnLevel)
			c := newTestImageClient(api, log, registryConfig.Registry{}, ratelimit.New())

			require.ErrorIs(t, c.RemoveImageByID(ctx, container.ImageID(containerfixture.RandomID()), []string{"test-image"}), context.Canceled)
			assert.NotContains(t, logbuf.String(), "Failed to list containers for image usage check")
		})
	})

	t.Run("image has tags", func(t *testing.T) {
		t.Parallel()

		tests := []struct {
			name       string
			tags       []string
			imageNames []string
			wantKept   bool
		}{
			{name: "the container's image name", tags: []string{"app:latest"}, imageNames: []string{"app:latest"}},
			{name: "full form of the image name", tags: []string{"docker.io/library/app:latest"}, imageNames: []string{"app:latest"}},
			{name: "Git build", tags: []string{"app:git-0123456789ab", "app:latest"}, imageNames: []string{"app:latest"}},
			{name: "Git build for two image names", tags: []string{"app:git-0123456789ab", "worker:git-0123456789ab"}, imageNames: []string{"app:latest"}},
			{name: "image names of two containers", tags: []string{"app:latest", "app:1.0"}, imageNames: []string{"app:latest", "app:1.0"}},
			{name: "another tag of the repository", tags: []string{"app:rollback"}, imageNames: []string{"app:latest"}, wantKept: true},
			{name: "tag in another repository", tags: []string{"app:latest", "backup:v1"}, imageNames: []string{"app:latest"}, wantKept: true},
			{name: "another tag of a Git build", tags: []string{"app:git-0123456789ab", "app:rollback"}, imageNames: []string{"app:latest"}, wantKept: true},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				t.Parallel()

				image := containerfixture.RandomID()

				api := newImageAPI(t)
				api.EXPECT().ContainerList(mock.Anything, dockerClient.ContainerListOptions{All: true}).Return(dockerClient.ContainerListResult{}, nil).Once()
				api.EXPECT().ImageInspect(mock.Anything, image).
					Return(dockerClient.ImageInspectResult{RepoTags: tt.tags}, nil).Once()

				if !tt.wantKept {
					api.EXPECT().ImageRemove(mock.Anything, image, removeOptions).Return(dockerClient.ImageRemoveResult{}, nil).Once()
				}

				c := newTestImageClient(api, newTestLogger(t), registryConfig.Registry{}, ratelimit.New())

				err := c.RemoveImageByID(t.Context(), container.ImageID(image), tt.imageNames)
				if tt.wantKept {
					require.ErrorIs(t, err, ErrImageTagged)
				} else {
					require.NoError(t, err)
				}
			})
		}
	})

	t.Run("ImageInspect API fails", func(t *testing.T) {
		t.Parallel()

		t.Run("should return an error and not proceed with removal", func(t *testing.T) {
			t.Parallel()

			image := containerfixture.RandomID()

			api := newImageAPI(t)
			api.EXPECT().ContainerList(mock.Anything, dockerClient.ContainerListOptions{All: true}).Return(dockerClient.ContainerListResult{}, nil).Once()
			api.EXPECT().ImageInspect(mock.Anything, image).
				Return(dockerClient.ImageInspectResult{}, errors.New("Error response from daemon: Internal server error")).Once()

			c := newTestImageClient(api, newTestLogger(t), registryConfig.Registry{}, ratelimit.New())

			err := c.RemoveImageByID(t.Context(), container.ImageID(image), []string{"test-image"})
			require.ErrorContains(t, err, "cannot verify image tags")
		})
	})
}

// TestImageClient_IsContainerStale_pinned verifies that an image pinned by
// digest is never stale and is checked without a registry request.
func TestImageClient_IsContainerStale_pinned(t *testing.T) {
	t.Parallel()

	for name, ref := range map[string]string{
		"reports no update for bare sha256 without contacting the registry": "sha256:fa5269854a5e615e51a72b17ad3fd1e01268f278a6684c8ed3c5f0cdce3f230b",
		"reports no update for repo@sha256 without contacting the registry": "nginx@sha256:fa5269854a5e615e51a72b17ad3fd1e01268f278a6684c8ed3c5f0cdce3f230b",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			target := modelfixture.Container(containerfixture.WithImageName(ref))
			c := newTestImageClient(newImageAPI(t), newTestLogger(t), registryConfig.Registry{}, ratelimit.New())

			stale, latestID, latestDigest, err := c.IsContainerStale(t.Context(), target, updateConfig.Policy{}, warnAuto)
			require.NoError(t, err)
			assert.False(t, stale)
			assert.Equal(t, target.ImageID(), latestID)
			assert.Empty(t, latestDigest)
		})
	}
}

// TestImageClient_IsContainerStale_noPull verifies that, with no-pull, a container
// is stale only when its image tag now points at another local image, with the
// latest digest taken from that image's repo digests, that a failed inspection is
// an error, and that a canceled context stops the check.
func TestImageClient_IsContainerStale_noPull(t *testing.T) {
	t.Parallel()

	t.Run("no newer local image exists", func(t *testing.T) {
		t.Parallel()

		t.Run("should return false and current image ID", func(t *testing.T) {
			t.Parallel()

			currentImageID := "sha256:" + containerfixture.RandomID()

			api := newImageAPI(t)
			api.EXPECT().ImageInspect(mock.Anything, "test-image:latest").Return(inspected(currentImageID), nil).Once()

			log, logbuf := logcapture.New(zerolog.DebugLevel)
			c := newTestImageClient(api, log, registryConfig.Registry{}, ratelimit.New())

			stale, latestID, _, err := c.IsContainerStale(t.Context(), runningImage("test-image:latest", currentImageID), updateConfig.Policy{NoPull: true}, "")
			require.NoError(t, err)
			assert.False(t, stale)
			assert.Equal(t, container.ImageID(currentImageID), latestID)
			assert.Contains(t, logbuf.String(), `msg="Checking local image only"`)
			assert.Contains(t, logbuf.String(), "reason=no-pull")
			assert.Contains(t, logbuf.String(), `msg="No new image found"`)
		})
	})

	t.Run("a newer local image exists", func(t *testing.T) {
		t.Parallel()

		t.Run("should return true and new image ID", func(t *testing.T) {
			t.Parallel()

			currentImageID := "sha256:" + containerfixture.RandomID()
			newImageID := "sha256:" + containerfixture.RandomID()

			api := newImageAPI(t)
			api.EXPECT().ImageInspect(mock.Anything, "test-image:latest").Return(inspected(newImageID), nil).Once()

			log, logbuf := logcapture.New(zerolog.DebugLevel)
			c := newTestImageClient(api, log, registryConfig.Registry{}, ratelimit.New())

			stale, latestID, _, err := c.IsContainerStale(t.Context(), runningImage("test-image:latest", currentImageID), updateConfig.Policy{NoPull: true}, "")
			require.NoError(t, err)
			assert.True(t, stale)
			assert.Equal(t, container.ImageID(newImageID), latestID)
			assert.Contains(t, logbuf.String(), `msg="Checking local image only"`)
			assert.Contains(t, logbuf.String(), "reason=no-pull")
			assert.Contains(t, logbuf.String(), `msg="Found new image"`)
		})
	})

	t.Run("a newer local image exists with a repo digest", func(t *testing.T) {
		t.Parallel()

		t.Run("should return the latest digest from RepoDigests", func(t *testing.T) {
			t.Parallel()

			currentImageID := "sha256:" + containerfixture.RandomID()
			newImageID := "sha256:" + containerfixture.RandomID()
			newDigest := "sha256:" + containerfixture.RandomID()

			api := newImageAPI(t)
			api.EXPECT().ImageInspect(mock.Anything, "test-image:latest").Return(inspected(newImageID, "test-image:latest@"+newDigest), nil).Once()

			c := newTestImageClient(api, newTestLogger(t), registryConfig.Registry{}, ratelimit.New())

			stale, latestID, latestDigest, err := c.IsContainerStale(t.Context(), runningImage("test-image:latest", currentImageID), updateConfig.Policy{NoPull: true}, "")
			require.NoError(t, err)
			assert.True(t, stale)
			assert.Equal(t, newImageID, string(latestID))
			assert.Equal(t, newDigest, latestDigest)
		})
	})

	t.Run("a newer local image exists with empty RepoDigests", func(t *testing.T) {
		t.Parallel()

		t.Run("should return an empty latest digest", func(t *testing.T) {
			t.Parallel()

			currentImageID := "sha256:" + containerfixture.RandomID()
			newImageID := "sha256:" + containerfixture.RandomID()

			api := newImageAPI(t)
			api.EXPECT().ImageInspect(mock.Anything, "test-image:latest").Return(inspected(newImageID), nil).Once()

			c := newTestImageClient(api, newTestLogger(t), registryConfig.Registry{}, ratelimit.New())

			stale, latestID, latestDigest, err := c.IsContainerStale(t.Context(), runningImage("test-image:latest", currentImageID), updateConfig.Policy{NoPull: true}, "")
			require.NoError(t, err)
			assert.True(t, stale)
			assert.Equal(t, newImageID, string(latestID))
			assert.Empty(t, latestDigest)
		})
	})

	t.Run("a newer local image exists with malformed RepoDigests", func(t *testing.T) {
		t.Parallel()

		t.Run("should return an empty latest digest when no @ separator", func(t *testing.T) {
			t.Parallel()

			currentImageID := "sha256:" + containerfixture.RandomID()
			newImageID := "sha256:" + containerfixture.RandomID()

			api := newImageAPI(t)
			api.EXPECT().ImageInspect(mock.Anything, "test-image:latest").Return(inspected(newImageID, "malformed-digest-no-at-separator"), nil).Once()

			c := newTestImageClient(api, newTestLogger(t), registryConfig.Registry{}, ratelimit.New())

			stale, latestID, latestDigest, err := c.IsContainerStale(t.Context(), runningImage("test-image:latest", currentImageID), updateConfig.Policy{NoPull: true}, "")
			require.NoError(t, err)
			assert.True(t, stale)
			assert.Equal(t, newImageID, string(latestID))
			assert.Empty(t, latestDigest)
		})
	})

	t.Run("image inspection fails", func(t *testing.T) {
		t.Parallel()

		t.Run("should return an error", func(t *testing.T) {
			t.Parallel()

			currentImageID := "sha256:" + containerfixture.RandomID()

			api := newImageAPI(t)
			api.EXPECT().ImageInspect(mock.Anything, "test-image:latest").
				Return(dockerClient.ImageInspectResult{}, cerrdefs.ErrNotFound.WithMessage("No such image")).Once()

			log, logbuf := logcapture.New(zerolog.DebugLevel)
			c := newTestImageClient(api, log, registryConfig.Registry{}, ratelimit.New())

			stale, latestID, _, err := c.IsContainerStale(t.Context(), runningImage("test-image:latest", currentImageID), updateConfig.Policy{NoPull: true}, "")
			require.Error(t, err)
			assert.False(t, stale)
			assert.Equal(t, container.ImageID(currentImageID), latestID)
			assert.Contains(t, logbuf.String(), `msg="Checking local image only"`)
			assert.Contains(t, logbuf.String(), "reason=no-pull")
			assert.Contains(t, logbuf.String(), `msg="Failed to inspect latest image"`)
		})
	})

	t.Run("the context is canceled", func(t *testing.T) {
		t.Parallel()

		t.Run("should return context.Canceled error", func(t *testing.T) {
			t.Parallel()

			ctx, cancel := context.WithCancel(t.Context())
			cancel()

			currentImageID := "sha256:" + containerfixture.RandomID()

			// The Docker client answers a request made with a canceled context
			// with the context's error.
			api := newImageAPI(t)
			api.EXPECT().ImageInspect(mock.Anything, "test-image:latest").
				RunAndReturn(func(ctx context.Context, _ string, _ ...dockerClient.ImageInspectOption) (dockerClient.ImageInspectResult, error) {
					return dockerClient.ImageInspectResult{}, ctx.Err()
				}).Once()

			c := newTestImageClient(api, newTestLogger(t), registryConfig.Registry{}, ratelimit.New())

			_, _, _, err := c.IsContainerStale(ctx, runningImage("test-image:latest", currentImageID), updateConfig.Policy{NoPull: true}, "")
			require.ErrorIs(t, err, context.Canceled)
		})
	})
}

// TestImageClient_IsContainerStale_pull verifies the staleness check that pulls.
//
// A registry digest that differs from the running image's is pulled and the
// new image's digest reported. A matching digest reports the running image as
// current before any pull or local tag inspection. An image the engine cannot
// find leaves the running one current, and any other failed pull returns the
// engine's error. The engine reports a denied pull as not found, so after the
// registry denied the digest check access to an image with repo digests, the
// not-found pull returns the engine's error too, while a pull that succeeds
// after such a denial reports the pulled image. A not-found pull also returns
// the engine's error for a container whose image Docker deleted, since nothing
// shows that this image is current.
// An image without repo digests is pulled when the registry has its tag. When
// the registry does not serve the tag, the image is compared with its local
// tag without a pull.
// A failed digest check is logged at the warning strategy's level and kept out
// of notifications, since the fallback pull reports its own failures. That
// pull goes to the canonical registry when the daemon's mirror configuration
// is empty or unreadable.
//
// Pulls share package-level slots per registry host, so the test does not run
// in parallel.
func TestImageClient_IsContainerStale_pull(t *testing.T) {
	t.Run("a newer image is available with a repo digest", func(t *testing.T) {
		t.Run("should return the latest digest after pulling", func(t *testing.T) {
			localDigest := "sha256:" + containerfixture.RandomID()
			newDigest := "sha256:" + containerfixture.RandomID()
			currentImageID := "sha256:" + containerfixture.RandomID()
			newImageID := "sha256:" + containerfixture.RandomID()

			registry := digestRegistry(t, newDigest)
			image := registry.Addr() + "/test/image:latest"

			api := newImageAPI(t)
			api.EXPECT().ImagePull(mock.Anything, image, mock.Anything).Return(pullResponse(t, nil), nil).Once()
			api.EXPECT().ImageInspect(mock.Anything, image).Return(inspected(newImageID, registry.Addr()+"/test/image@"+newDigest), nil).Once()

			c := newTestImageClient(api, newTestLogger(t), registryConfig.Registry{TLSSkip: true}, ratelimit.New())

			stale, latestID, latestDigest, err := c.IsContainerStale(t.Context(), runningImage(image, currentImageID, registry.Addr()+"/test/image@"+localDigest), updateConfig.Policy{}, "")
			require.NoError(t, err)
			assert.True(t, stale)
			assert.Equal(t, newImageID, string(latestID))
			assert.Equal(t, newDigest, latestDigest)
		})
	})

	t.Run("the registry digest matches the running image", func(t *testing.T) {
		t.Run("should report the container as current without reading the local tag", func(t *testing.T) {
			localDigest := "sha256:" + containerfixture.RandomID()
			currentImageID := "sha256:" + containerfixture.RandomID()

			registry := digestRegistry(t, localDigest)
			image := registry.Addr() + "/test/image:latest"

			// The mock fails the test on any call it does not expect, so the
			// local tag, which may point at another image, is never inspected
			// and nothing is pulled.
			api := newImageAPI(t)

			log, logbuf := logcapture.New(zerolog.DebugLevel)
			c := newTestImageClient(api, log, registryConfig.Registry{TLSSkip: true}, ratelimit.New())

			stale, latestID, latestDigest, err := c.IsContainerStale(t.Context(), runningImage(image, currentImageID, registry.Addr()+"/test/image@"+localDigest), updateConfig.Policy{}, "")
			require.NoError(t, err)
			assert.False(t, stale)
			assert.Equal(t, container.ImageID(currentImageID), latestID)
			assert.Equal(t, localDigest, latestDigest)
			assert.Contains(t, logbuf.String(), "No update available")
		})
	})

	t.Run("the engine's pull fails", func(t *testing.T) {
		// refusingRegistry returns the address of a registry that refuses
		// the image's repository, which the digest check reports as a denial.
		refusingRegistry := func(t *testing.T) string {
			t.Helper()

			response := unservedResponses["refused repository"]

			return unservedRegistry(t, response.status, response.header).Addr()
		}

		// failingRegistry returns the address of a registry that fails every
		// request with a 500, so the digest check fails and the pull goes ahead.
		failingRegistry := func(t *testing.T) string {
			t.Helper()

			return statusRegistry(t, http.StatusInternalServerError)
		}

		// tokenDenyingRegistry returns the address of a registry whose token
		// service denies the token request, as GHCR does.
		tokenDenyingRegistry := func(t *testing.T) string {
			t.Helper()

			return denyingTokenRegistry(t).Addr()
		}

		tests := []struct {
			name string
			// registry returns the address of the registry the digest check asks.
			registry func(t *testing.T) string
			pullErr  error
			wantErr  bool
		}{
			{name: "the registry does not have the image", registry: failingRegistry, pullErr: cerrdefs.ErrNotFound.WithMessage("manifest unknown"), wantErr: false},
			{name: "the registry does not answer", registry: failingRegistry, pullErr: errors.New("net/http: timeout awaiting response headers"), wantErr: true},
			{name: "the registry denies access to an image it served", registry: refusingRegistry, pullErr: cerrdefs.ErrNotFound.WithMessage("pull access denied"), wantErr: true},
			{name: "the registry denies the token for an image it served", registry: tokenDenyingRegistry, pullErr: cerrdefs.ErrNotFound.WithMessage("pull access denied"), wantErr: true},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				currentImageID := "sha256:" + containerfixture.RandomID()
				repository := tt.registry(t) + "/test/image"
				image := repository + ":latest"

				api := newImageAPI(t)
				api.EXPECT().ImagePull(mock.Anything, image, mock.Anything).Return(nil, tt.pullErr).Once()

				c := newTestImageClient(api, newTestLogger(t), registryConfig.Registry{TLSSkip: true}, ratelimit.New())

				stale, latestID, _, err := c.IsContainerStale(t.Context(), runningImage(image, currentImageID, repository+"@sha256:"+containerfixture.RandomID()), updateConfig.Policy{}, "")
				assert.False(t, stale)
				assert.Equal(t, container.ImageID(currentImageID), latestID)

				if tt.wantErr {
					requirePullError(t, err, image, tt.pullErr.Error())
				} else {
					require.NoError(t, err)
				}
			})
		}
	})

	// The pull stays as the safety net when the digest check reports a denial.
	t.Run("the pull succeeds after the registry denied the digest check", func(t *testing.T) {
		t.Run("should report the pulled image", func(t *testing.T) {
			currentImageID := "sha256:" + containerfixture.RandomID()
			newImageID := "sha256:" + containerfixture.RandomID()
			newDigest := "sha256:" + containerfixture.RandomID()
			repository := denyingTokenRegistry(t).Addr() + "/test/image"
			image := repository + ":latest"

			api := newImageAPI(t)
			api.EXPECT().ImagePull(mock.Anything, image, mock.Anything).Return(pullResponse(t, nil), nil).Once()
			api.EXPECT().ImageInspect(mock.Anything, image).Return(inspected(newImageID, repository+"@"+newDigest), nil).Once()

			c := newTestImageClient(api, newTestLogger(t), registryConfig.Registry{TLSSkip: true}, ratelimit.New())

			stale, latestID, latestDigest, err := c.IsContainerStale(t.Context(), runningImage(image, currentImageID, repository+"@sha256:"+containerfixture.RandomID()), updateConfig.Policy{}, "")
			require.NoError(t, err)
			assert.True(t, stale)
			assert.Equal(t, newImageID, string(latestID))
			assert.Equal(t, newDigest, latestDigest)
		})
	})

	// A loaded image has no repo digests, so no registry digest can match it.
	t.Run("the running image has no repo digests", func(t *testing.T) {
		t.Run("should pull the registry's image and report the container as stale", func(t *testing.T) {
			newDigest := "sha256:" + containerfixture.RandomID()
			currentImageID := "sha256:" + containerfixture.RandomID()
			newImageID := "sha256:" + containerfixture.RandomID()

			registry := digestRegistry(t, newDigest)
			image := registry.Addr() + "/test/image:latest"

			api := newImageAPI(t)
			api.EXPECT().ImagePull(mock.Anything, image, mock.Anything).Return(pullResponse(t, nil), nil).Once()
			api.EXPECT().ImageInspect(mock.Anything, image).Return(inspected(newImageID, registry.Addr()+"/test/image@"+newDigest), nil).Once()

			c := newTestImageClient(api, newTestLogger(t), registryConfig.Registry{TLSSkip: true}, ratelimit.New())

			stale, latestID, latestDigest, err := c.IsContainerStale(t.Context(), runningImage(image, currentImageID), updateConfig.Policy{}, "")
			require.NoError(t, err)
			assert.True(t, stale)
			assert.Equal(t, newImageID, string(latestID))
			assert.Equal(t, newDigest, latestDigest)
		})
	})

	// A local build on the classic image store has no repo digests and no
	// identity, so only the registry's response shows it is local.
	t.Run("the registry does not serve an image without repo digests", func(t *testing.T) {
		for name, response := range unservedResponses {
			t.Run(name, func(t *testing.T) {
				currentImageID := "sha256:" + containerfixture.RandomID()
				rebuiltImageID := "sha256:" + containerfixture.RandomID()
				image := unservedRegistry(t, response.status, response.header).Addr() + "/test/image:latest"

				// The mock fails the test on any call it does not expect, such
				// as ImagePull.
				api := newImageAPI(t)
				api.EXPECT().ImageInspect(mock.Anything, image).Return(inspected(rebuiltImageID), nil).Once()

				c := newTestImageClient(api, newTestLogger(t), registryConfig.Registry{TLSSkip: true}, ratelimit.New())

				stale, latestID, _, err := c.IsContainerStale(t.Context(), runningImage(image, currentImageID), updateConfig.Policy{}, "")
				require.NoError(t, err)
				assert.True(t, stale)
				assert.Equal(t, rebuiltImageID, string(latestID))
			})
		}
	})

	t.Run("the digest check fails", func(t *testing.T) {
		tests := []struct {
			name     string
			strategy WarningStrategy
			level    string
		}{
			{name: "warning strategy always", strategy: warnAlways, level: "warn"},
			{name: "warning strategy never", strategy: warnNever, level: "debug"},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				image := "ghcr.io/linuxserver/kavita:latest"

				// Without image info the digest check fails before any registry
				// request. The tag's image has no build record, which keeps the
				// check on the registry path.
				noImageInfo := container.NewContainer(nil, &dockerContainer.InspectResponse{
					ID:     "container_id",
					Name:   "kavita",
					Config: &dockerContainer.Config{Image: image},
				}, nil)

				api := newImageAPI(t)
				api.EXPECT().ImageInspect(mock.Anything, image).Return(inspected("sha256:"+containerfixture.RandomID()), nil).Once()
				api.EXPECT().ImagePull(mock.Anything, image, mock.Anything).Return(nil, cerrdefs.ErrNotFound.WithMessage("manifest unknown")).Once()

				log, logbuf := logcapture.New(zerolog.DebugLevel)
				c := newTestImageClient(api, log, registryConfig.Registry{}, ratelimit.New())

				_, _, _, err := c.IsContainerStale(t.Context(), noImageInfo, updateConfig.Policy{}, tt.strategy)
				requirePullError(t, err, image, "manifest unknown")
				assert.Regexp(t, fmt.Sprintf(`level=%s msg="Digest retrieval failed, falling back to full pull".* notify=no`, tt.level), logbuf.String())
			})
		}
	})

	t.Run("the daemon's registry mirror configuration", func(t *testing.T) {
		t.Run("should use canonical host when mirror Info() returns no mirrors", func(t *testing.T) {
			image := statusRegistry(t, http.StatusInternalServerError) + "/app:latest"

			api := newImageAPI(t)
			api.EXPECT().ImagePull(mock.Anything, image, mock.Anything).
				Return(nil, cerrdefs.ErrUnauthenticated.WithMessage("unauthorized")).Once()

			c := newTestImageClient(api, newTestLogger(t), registryConfig.Registry{TLSSkip: true}, ratelimit.New())

			_, _, _, err := c.IsContainerStale(t.Context(), runningImage(image, "sha256:"+containerfixture.RandomID(), image+"@sha256:abc"), updateConfig.Policy{}, warnAuto)
			requirePullError(t, err, image, "unauthorized")
		})

		t.Run("should handle Info() API failure gracefully and fall back to canonical", func(t *testing.T) {
			image := statusRegistry(t, http.StatusInternalServerError) + "/app:latest"

			api := mockContainer.NewMockAPIClient(t)
			api.EXPECT().Info(mock.Anything, mock.Anything).Return(dockerClient.SystemInfoResult{}, errors.New("daemon error")).Maybe()
			api.EXPECT().ImagePull(mock.Anything, image, mock.Anything).
				Return(nil, cerrdefs.ErrUnauthenticated.WithMessage("unauthorized")).Once()

			c := newTestImageClient(api, newTestLogger(t), registryConfig.Registry{TLSSkip: true}, ratelimit.New())

			_, _, _, err := c.IsContainerStale(t.Context(), runningImage(image, "sha256:"+containerfixture.RandomID(), image+"@sha256:abc"), updateConfig.Policy{}, warnAuto)
			requirePullError(t, err, image, "unauthorized")
		})
	})
}

// TestImageClient_IsContainerStale_localBuild verifies that an image the daemon
// built and never pushed is compared with its local tag without a registry
// request, while a pushed build is still checked against its registry. When the
// daemon deleted the running image, a local build under the tag routes the
// container to the same local check.
func TestImageClient_IsContainerStale_localBuild(t *testing.T) {
	t.Parallel()

	runningID := "sha256:" + containerfixture.RandomID()

	tests := []struct {
		name string
		// localTagID is the ID of the image the local tag points at.
		localTagID string
		wantStale  bool
	}{
		{name: "the local tag points at the running image", localTagID: runningID, wantStale: false},
		{name: "the image was rebuilt under the same tag", localTagID: "sha256:" + containerfixture.RandomID(), wantStale: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			target := modelfixture.Container(
				containerfixture.WithImageName("local/app:latest"),
				containerfixture.WithImageID(runningID),
				containerfixture.WithImageIdentity(&dockerImage.Identity{Build: buildIdentity}),
			)

			// The mock fails the test on any call it does not expect, such as
			// ImagePull.
			api := newImageAPI(t)
			api.EXPECT().ImageInspect(mock.Anything, "local/app:latest").Return(inspected(tt.localTagID), nil).Once()

			log, logbuf := logcapture.New(zerolog.DebugLevel)
			c := newTestImageClient(api, log, registryConfig.Registry{}, ratelimit.New())

			stale, latestID, _, err := c.IsContainerStale(t.Context(), target, updateConfig.Policy{}, "")
			require.NoError(t, err)
			assert.Equal(t, tt.wantStale, stale)
			assert.Equal(t, tt.localTagID, string(latestID))
			assert.Contains(t, logbuf.String(), `reason="local build"`)
		})
	}

	t.Run("the build was pushed", func(t *testing.T) {
		t.Parallel()

		localDigest := "sha256:" + containerfixture.RandomID()
		currentImageID := "sha256:" + containerfixture.RandomID()

		registry := digestRegistry(t, localDigest)
		image := registry.Addr() + "/test/image:latest"

		target := modelfixture.Container(
			containerfixture.WithImageName(image),
			containerfixture.WithImageID(currentImageID),
			containerfixture.WithRepoDigests([]string{registry.Addr() + "/test/image@" + localDigest}),
			containerfixture.WithImageIdentity(&dockerImage.Identity{
				Build: buildIdentity,
				Pull:  []dockerImage.PullIdentity{{Repository: registry.Addr() + "/test/image"}},
			}),
		)

		api := newImageAPI(t)

		log, logbuf := logcapture.New(zerolog.DebugLevel)
		c := newTestImageClient(api, log, registryConfig.Registry{TLSSkip: true}, ratelimit.New())

		stale, _, _, err := c.IsContainerStale(t.Context(), target, updateConfig.Policy{}, "")
		require.NoError(t, err)
		assert.False(t, stale)
		assert.Contains(t, logbuf.String(), "No update available")
	})

	t.Run("the daemon deleted the running image", func(t *testing.T) {
		t.Parallel()

		rebuiltID := "sha256:" + containerfixture.RandomID()

		// The containerd image store deletes a rebuilt image while a container
		// still runs it, so the container has no image info.
		target := container.NewContainer(nil, &dockerContainer.InspectResponse{
			ID:     "container_id",
			Name:   "app",
			Image:  runningID,
			Config: &dockerContainer.Config{Image: "local/app:latest"},
		}, nil)

		rebuilt := dockerClient.ImageInspectResult{
			ID:       rebuiltID,
			Identity: &dockerImage.Identity{Build: buildIdentity},
		}

		// The mock fails the test on any call it does not expect, such as
		// ImagePull. The check inspects the tag twice, once to route it and
		// once to compare it.
		api := newImageAPI(t)
		api.EXPECT().ImageInspect(mock.Anything, "local/app:latest").Return(rebuilt, nil).Twice()

		log, logbuf := logcapture.New(zerolog.DebugLevel)
		c := newTestImageClient(api, log, registryConfig.Registry{}, ratelimit.New())

		stale, latestID, _, err := c.IsContainerStale(t.Context(), target, updateConfig.Policy{}, "")
		require.NoError(t, err)
		assert.True(t, stale)
		assert.Equal(t, rebuiltID, string(latestID))
		assert.Contains(t, logbuf.String(), `reason="local build"`)
	})
}

// TestImageClient_IsContainerStale_cooldown verifies the debug line the staleness
// check logs when a cooldown holds a newer image back. A deferral logs that the
// cooldown is active. A failed age lookup logs that the image age is
// unavailable. Neither logs a failed pull, since no pull was attempted.
func TestImageClient_IsContainerStale_cooldown(t *testing.T) {
	t.Parallel()

	tests := []struct {
		// registry starts the registry the image is checked against and
		// returns the image's name.
		registry func(t *testing.T) string
		name     string
		// message is the debug line the check logs.
		message string
		// absent is the other outcome's debug line, which the check must not log.
		absent   string
		deferred bool
	}{
		{
			name: "deferral",
			registry: func(t *testing.T) string {
				t.Helper()

				return createdRegistry(t, time.Now().Add(-time.Minute)) + "/org/app:1.0"
			},
			message:  "Cooldown active - pull skipped",
			absent:   "Image age unavailable - pull skipped",
			deferred: true,
		},
		{
			name: "failed age lookup",
			registry: func(t *testing.T) string {
				t.Helper()

				return statusRegistry(t, http.StatusNotFound) + "/org/app:1.0"
			},
			message:  "Image age unavailable - pull skipped",
			absent:   "Cooldown active - pull skipped",
			deferred: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			image := tt.registry(t)
			repoDigest := strings.TrimSuffix(image, ":1.0") + "@sha256:" + containerfixture.RandomID()
			currentImageID := "sha256:" + containerfixture.RandomID()

			// ImagePull has no expectation. A pull fails the test.
			log, buf := logcapture.NewJSON(zerolog.DebugLevel)
			c := newTestImageClient(newImageAPI(t), log, registryConfig.Registry{TLSSkip: true}, ratelimit.New())

			stale, latestID, _, err := c.IsContainerStale(t.Context(), runningImage(image, currentImageID, repoDigest),
				updateConfig.Policy{CooldownDelay: time.Hour}, warnAuto)

			var cooldownErr *CooldownError
			require.ErrorAs(t, err, &cooldownErr)
			assert.Equal(t, tt.deferred, errors.Is(err, ErrImageCooldown))
			assert.False(t, stale)
			assert.Equal(t, container.ImageID(currentImageID), latestID)

			debug := logcapture.Messages(t, buf.String(), "debug")
			assert.Contains(t, debug, tt.message)
			assert.NotContains(t, debug, tt.absent)

			// The debug line carries the error the check returns.
			var logged []any

			for _, entry := range logcapture.Entries[logcapture.Entry](t, buf.String()) {
				if entry["message"] == tt.message {
					logged = append(logged, entry["error"])
				}
			}

			assert.Equal(t, []any{err.Error()}, logged)
		})
	}
}

// TestImageClient_IsContainerStale_cooldownCredentials verifies that the
// image age lookup sends the registry credentials of the staleness check.
//
// It changes the environment, so it does not run in parallel.
func TestImageClient_IsContainerStale_cooldownCredentials(t *testing.T) {
	t.Setenv("DOCKER_CONFIG", t.TempDir())
	t.Setenv("REPO_USER", "user")
	t.Setenv("REPO_PASS", "secret")
	t.Setenv("REPO_REGISTRY", "")

	credentials := http.Header{"Authorization": {"Basic " + base64.StdEncoding.EncodeToString([]byte("user:secret"))}}
	manifest := httpstub.Path("/v2/test/image/manifests/latest")

	// The registry reports a new digest for the HEAD request. It answers 404
	// to the GET request of the age lookup, which ends the check.
	registry := httpstub.New(t)
	registry.RouteToHandler(http.MethodGet, httpstub.Path("/v2/"),
		httpstub.RespondWith(http.StatusUnauthorized, "", http.Header{"WWW-Authenticate": {`Basic realm="registry"`}}))
	registry.RouteToHandler(http.MethodHead, manifest, httpstub.CombineHandlers(
		httpstub.VerifyHeader(t, credentials),
		httpstub.RespondWith(http.StatusOK, "", http.Header{digest.ContentDigestHeader: {"sha256:" + containerfixture.RandomID()}}),
	))
	registry.RouteToHandler(http.MethodGet, manifest, httpstub.CombineHandlers(
		httpstub.VerifyHeader(t, credentials),
		httpstub.RespondWith(http.StatusNotFound, "", nil),
	))

	target := runningImage(registry.Addr()+"/test/image:latest", "sha256:"+containerfixture.RandomID(),
		registry.Addr()+"/test/image@sha256:"+containerfixture.RandomID())

	// ImagePull has no expectation. A pull fails the test.
	c := newTestImageClient(newImageAPI(t), newTestLogger(t), registryConfig.Registry{TLSSkip: true}, ratelimit.New())

	stale, _, _, err := c.IsContainerStale(t.Context(), target, updateConfig.Policy{CooldownDelay: time.Hour}, warnAuto)
	assert.False(t, stale)

	var cooldownErr *CooldownError
	require.ErrorAs(t, err, &cooldownErr)

	requests := registry.ReceivedRequests()
	require.NotEmpty(t, requests)
	assert.Equal(t, http.MethodGet, requests[len(requests)-1].Method)
	assert.Equal(t, "/v2/test/image/manifests/latest", requests[len(requests)-1].URL.Path)
}

// TestIsImagePinnedByDigest verifies which image references are pinned by a
// content digest, alone or with a repository, registry, port, or tag.
func TestIsImagePinnedByDigest(t *testing.T) {
	t.Parallel()

	// Valid 64-hex digest accepted by distribution/reference + go-digest.
	const fullDigest = "sha256:1234567890abcdef1234567890abcdef1234567890abcdef1234567890abcdef"

	tests := []struct {
		name       string
		imageName  string
		wantPinned bool
	}{
		{name: "empty", imageName: "", wantPinned: false},
		{name: "tag only", imageName: "nginx:latest", wantPinned: false},
		{name: "untagged name (not a digest)", imageName: "nginx", wantPinned: false},
		{name: "substring sha256 in tag name", imageName: "myapp-sha256-build:1.0", wantPinned: false},
		{name: "bare content digest", imageName: fullDigest, wantPinned: true},
		{name: "repo@digest", imageName: "nginx@" + fullDigest, wantPinned: true},
		{name: "org/repo@digest", imageName: "library/nginx@" + fullDigest, wantPinned: true},
		{name: "registry/repo@digest", imageName: "registry.example.com/org/app@" + fullDigest, wantPinned: true},
		{name: "registry with port@digest", imageName: "registry.example.com:5000/app@" + fullDigest, wantPinned: true},
		{name: "tag and digest", imageName: "nginx:1.27@" + fullDigest, wantPinned: true},
		{name: "fully qualified tag and digest", imageName: "docker.io/library/nginx:latest@" + fullDigest, wantPinned: true},
		// Parse fails. String fallback treats explicit @sha256: as pinned.
		{name: "malformed empty digest still pinned", imageName: "nginx@sha256:", wantPinned: true},
		{name: "at-sha256 without algorithm still not bare pin", imageName: "nginx@deadbeef", wantPinned: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			assert.Equal(t, tt.wantPinned, IsImagePinnedByDigest(tt.imageName))
		})
	}
}

// TestImageClient_pinnedGitBuild verifies that a container created from the ID
// of its Git build has no update, although its image name refers to another
// local image. The API mock fails the test on any call it receives.
func TestImageClient_pinnedGitBuild(t *testing.T) {
	t.Parallel()

	imageID := "sha256:" + containerfixture.RandomID()

	target := modelfixture.Container(
		containerfixture.WithImageName(imageID),
		containerfixture.WithImageID(imageID),
		containerfixture.WithImageIdentity(&dockerImage.Identity{Build: buildIdentity}),
		containerfixture.WithLabels(map[string]string{
			labels.GitLastCommit:       "abc123",
			labels.ZodiacOriginalImage: "local/app:latest",
		}),
	)

	for name, policy := range map[string]updateConfig.Policy{
		"with pulls":    {},
		"without pulls": {NoPull: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			c := newTestImageClient(newImageAPI(t), newTestLogger(t), registryConfig.Registry{}, ratelimit.New())

			stale, latestID, _, err := c.IsContainerStale(t.Context(), target, policy, "")
			require.NoError(t, err)
			assert.False(t, stale)
			assert.Equal(t, imageID, string(latestID))

			available, latestID, _, err := c.CheckContainerUpdate(t.Context(), target, policy)
			require.NoError(t, err)
			assert.False(t, available)
			assert.Equal(t, imageID, string(latestID))
		})
	}
}

// TestImageClient_CheckContainerUpdate verifies the update check that does not
// pull. A pinned image has no update. No-pull, a local build, and an image
// without repo digests that the registry does not serve check only the local
// image. Otherwise the registry digest decides.
func TestImageClient_CheckContainerUpdate(t *testing.T) {
	t.Parallel()

	t.Run("image is pinned by digest", func(t *testing.T) {
		t.Parallel()

		for name, ref := range map[string]string{
			"reports no update for bare sha256 without contacting the registry": "sha256:fa5269854a5e615e51a72b17ad3fd1e01268f278a6684c8ed3c5f0cdce3f230b",
			"reports no update for repo@sha256 without contacting the registry": "nginx@sha256:fa5269854a5e615e51a72b17ad3fd1e01268f278a6684c8ed3c5f0cdce3f230b",
		} {
			t.Run(name, func(t *testing.T) {
				t.Parallel()

				target := modelfixture.Container(containerfixture.WithImageName(ref))
				c := newTestImageClient(newImageAPI(t), newTestLogger(t), registryConfig.Registry{}, ratelimit.New())

				available, latestID, latestDigest, err := c.CheckContainerUpdate(t.Context(), target, updateConfig.Policy{})
				require.NoError(t, err)
				assert.False(t, available)
				assert.Equal(t, string(target.ImageID()), string(latestID))
				assert.Empty(t, latestDigest)
			})
		}
	})

	t.Run("no-pull is enabled", func(t *testing.T) {
		t.Parallel()

		t.Run("uses local image inspection only", func(t *testing.T) {
			t.Parallel()

			currentImageID := "sha256:" + containerfixture.RandomID()

			api := newImageAPI(t)
			api.EXPECT().ImageInspect(mock.Anything, "test-image:latest").Return(inspected(currentImageID), nil).Once()

			c := newTestImageClient(api, newTestLogger(t), registryConfig.Registry{}, ratelimit.New())

			available, latestID, _, err := c.CheckContainerUpdate(t.Context(), runningImage("test-image:latest", currentImageID), updateConfig.Policy{NoPull: true})
			require.NoError(t, err)
			assert.False(t, available)
			assert.Equal(t, container.ImageID(currentImageID), latestID)
		})
	})

	t.Run("the daemon built the image", func(t *testing.T) {
		t.Parallel()

		t.Run("uses local image inspection only", func(t *testing.T) {
			t.Parallel()

			currentImageID := "sha256:" + containerfixture.RandomID()
			target := modelfixture.Container(
				containerfixture.WithImageName("local/app:latest"),
				containerfixture.WithImageID(currentImageID),
				containerfixture.WithImageIdentity(&dockerImage.Identity{Build: buildIdentity}),
			)

			api := newImageAPI(t)
			api.EXPECT().ImageInspect(mock.Anything, "local/app:latest").Return(inspected(currentImageID), nil).Once()

			c := newTestImageClient(api, newTestLogger(t), registryConfig.Registry{}, ratelimit.New())

			available, latestID, _, err := c.CheckContainerUpdate(t.Context(), target, updateConfig.Policy{})
			require.NoError(t, err)
			assert.False(t, available)
			assert.Equal(t, container.ImageID(currentImageID), latestID)
		})
	})

	t.Run("the registry does not serve an image without repo digests", func(t *testing.T) {
		t.Parallel()

		for name, response := range unservedResponses {
			t.Run(name, func(t *testing.T) {
				t.Parallel()

				currentImageID := "sha256:" + containerfixture.RandomID()
				newImageID := "sha256:" + containerfixture.RandomID()
				image := unservedRegistry(t, response.status, response.header).Addr() + "/test/image:latest"

				api := newImageAPI(t)
				api.EXPECT().ImageInspect(mock.Anything, image).Return(inspected(newImageID), nil).Once()

				c := newTestImageClient(api, newTestLogger(t), registryConfig.Registry{TLSSkip: true}, ratelimit.New())

				available, latestID, _, err := c.CheckContainerUpdate(t.Context(), runningImage(image, currentImageID), updateConfig.Policy{})
				require.NoError(t, err)
				assert.True(t, available)
				assert.Equal(t, container.ImageID(newImageID), latestID)
			})
		}
	})

	t.Run("the running image has no repo digests", func(t *testing.T) {
		t.Parallel()

		t.Run("reports an update when the registry has the tag", func(t *testing.T) {
			t.Parallel()

			remoteDigest := "sha256:" + containerfixture.RandomID()
			registry := digestRegistry(t, remoteDigest)
			image := registry.Addr() + "/test/image:latest"

			c := newTestImageClient(newImageAPI(t), newTestLogger(t), registryConfig.Registry{TLSSkip: true}, ratelimit.New())

			available, latestID, latestDigest, err := c.CheckContainerUpdate(t.Context(), runningImage(image, "sha256:"+containerfixture.RandomID()), updateConfig.Policy{})
			require.NoError(t, err)
			assert.True(t, available)
			assert.Empty(t, latestID)
			assert.Equal(t, remoteDigest, latestDigest)
		})
	})

	t.Run("registry digest comparison is performed", func(t *testing.T) {
		t.Parallel()

		t.Run("reports no update when remote digest matches local RepoDigests", func(t *testing.T) {
			t.Parallel()

			localDigest := "sha256:" + containerfixture.RandomID()
			currentImageID := "sha256:" + containerfixture.RandomID()

			registry := digestRegistry(t, localDigest)
			image := registry.Addr() + "/test/image:latest"

			// The test registry serves plain HTTP.
			c := newTestImageClient(newImageAPI(t), newTestLogger(t), registryConfig.Registry{TLSSkip: true}, ratelimit.New())

			available, latestID, latestDigest, err := c.CheckContainerUpdate(t.Context(), runningImage(image, currentImageID, registry.Addr()+"/test/image@"+localDigest), updateConfig.Policy{})
			require.NoError(t, err)
			assert.False(t, available)
			assert.Equal(t, container.ImageID(currentImageID), latestID)
			assert.Equal(t, localDigest, latestDigest)
			assert.Len(t, registry.ReceivedRequests(), 2)
		})

		t.Run("reports update available when remote digest differs from local RepoDigests", func(t *testing.T) {
			t.Parallel()

			localDigest := "sha256:" + containerfixture.RandomID()
			remoteDigest := "sha256:" + containerfixture.RandomID()
			currentImageID := "sha256:" + containerfixture.RandomID()

			registry := digestRegistry(t, remoteDigest)
			image := registry.Addr() + "/test/image:latest"

			// The test registry serves plain HTTP.
			c := newTestImageClient(newImageAPI(t), newTestLogger(t), registryConfig.Registry{TLSSkip: true}, ratelimit.New())

			available, latestID, latestDigest, err := c.CheckContainerUpdate(t.Context(), runningImage(image, currentImageID, registry.Addr()+"/test/image@"+localDigest), updateConfig.Policy{})
			require.NoError(t, err)
			assert.True(t, available)
			assert.Equal(t, container.ImageID(""), latestID)
			assert.Equal(t, remoteDigest, latestDigest)
			assert.Len(t, registry.ReceivedRequests(), 2)
		})
	})
}

// TestImageClient_credentialsFailure verifies that a failed credential lookup
// stops both update checks before any registry request.
//
// It changes the environment, so it does not run in parallel.
func TestImageClient_credentialsFailure(t *testing.T) {
	// Invalid JSON in the Docker config makes the credential lookup fail,
	// because the environment has no credentials to fall back on.
	configDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(configDir, "config.json"), []byte("{not json"), 0o600))
	t.Setenv("DOCKER_CONFIG", configDir)
	t.Setenv("REPO_USER", "")
	t.Setenv("REPO_PASS", "")

	// The registry has no handlers. A request fails the test.
	image := httpstub.New(t).Addr() + "/test/image:latest"
	currentImageID := "sha256:" + containerfixture.RandomID()
	target := runningImage(image, currentImageID)

	// ImagePull has no expectation. A pull fails the test.
	c := newTestImageClient(newImageAPI(t), newTestLogger(t), registryConfig.Registry{TLSSkip: true}, ratelimit.New())

	t.Run("check that pulls", func(t *testing.T) {
		stale, latestID, _, err := c.IsContainerStale(t.Context(), target, updateConfig.Policy{}, warnAuto)
		require.ErrorIs(t, err, errPullImageFailed)
		require.ErrorContains(t, err, "failed to get authentication credentials")
		assert.False(t, stale)
		assert.Equal(t, container.ImageID(currentImageID), latestID)
	})

	t.Run("check that does not pull", func(t *testing.T) {
		available, latestID, _, err := c.CheckContainerUpdate(t.Context(), target, updateConfig.Policy{})
		require.ErrorIs(t, err, errFailedToLoadPullOptions)
		require.ErrorContains(t, err, "failed to get authentication credentials")
		assert.False(t, available)
		assert.Equal(t, container.ImageID(currentImageID), latestID)
	})
}

// TestExtractImageDigest verifies that the digest reported for an image comes
// from the repo digest matching the image's repository, falling back to the
// first valid repo digest, and is empty when no repo digest has one.
func TestExtractImageDigest(t *testing.T) {
	t.Parallel()

	t.Run("RepoDigests is empty", func(t *testing.T) {
		t.Parallel()

		t.Run("returns an empty string", func(t *testing.T) {
			t.Parallel()

			assert.Empty(t, ExtractImageDigest(nil, ""))
			assert.Empty(t, ExtractImageDigest([]string{}, ""))
		})
	})

	t.Run("RepoDigests contain no @ separator", func(t *testing.T) {
		t.Parallel()

		t.Run("returns an empty string", func(t *testing.T) {
			t.Parallel()

			assert.Empty(t, ExtractImageDigest([]string{"malformed-without-at", "sha256:abcdef"}, ""))
		})
	})

	t.Run("RepoDigests contain valid entries", func(t *testing.T) {
		t.Parallel()

		tests := []struct {
			name        string
			repoDigests []string
			imageName   string
			want        string
		}{
			{
				name:        "returns the digest from the first matching entry",
				repoDigests: []string{"nginx:latest@sha256:0123456789abcdef"},
				want:        "sha256:0123456789abcdef",
			},
			{
				name:        "skips malformed entries before the first valid one",
				repoDigests: []string{"malformed-no-at", "nginx:latest@sha256:0123456789abcdef"},
				want:        "sha256:0123456789abcdef",
			},
			{
				name:        "prefers the RepoDigest matching the image name",
				repoDigests: []string{"other.io/foo@sha256:aaa", "docker.io/library/nginx@sha256:bbb"},
				imageName:   "nginx:latest",
				want:        "sha256:bbb",
			},
			{
				name:        "takes the first of several RepoDigests matching the image name",
				repoDigests: []string{"docker.io/library/nginx@sha256:first", "nginx@sha256:second"},
				imageName:   "nginx:latest",
				want:        "sha256:first",
			},
			{
				name:        "preserves the registry port when matching a tagged image name",
				repoDigests: []string{"registry.example.com:5000/nginx@sha256:def456", "docker.io/library/nginx@sha256:bbb"},
				imageName:   "registry.example.com:5000/nginx:latest",
				want:        "sha256:def456",
			},
			{
				name:        "matches the preferred RepoDigest when imageName is in digest form",
				repoDigests: []string{"docker.io/library/nginx@sha256:bbb", "other.io/foo@sha256:aaa"},
				imageName:   "nginx@sha256:abc123",
				want:        "sha256:bbb",
			},
			{
				name:        "falls back to the first valid digest when no name matches",
				repoDigests: []string{"other.io/foo@sha256:aaa", "other.io/bar@sha256:bbb"},
				imageName:   "nginx:latest",
				want:        "sha256:aaa",
			},
			{
				name:        "matches fully-qualified image names to short RepoDigest paths",
				repoDigests: []string{"library/nginx@sha256:ccc"},
				imageName:   "docker.io/library/nginx:latest",
				want:        "sha256:ccc",
			},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				t.Parallel()

				assert.Equal(t, tt.want, ExtractImageDigest(tt.repoDigests, tt.imageName))
			})
		}
	})
}

// TestLocalDigest verifies that a container's local digest is chosen by its
// own image name and is empty when its image was not inspected. The selection
// rules themselves belong to TestExtractImageDigest.
func TestLocalDigest(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		container *container.Container
		want      string
	}{
		{
			name: "image not inspected",
			container: modelfixture.ContainerWithoutImageInfo(
				containerfixture.WithImageName("nginx:latest"),
			),
			want: "",
		},
		{
			name:      "image without repo digests",
			container: runningImage("nginx:latest", "sha256:abc"),
			want:      "",
		},
		{
			name: "the container's repository among several",
			container: runningImage(
				"ghcr.io/org/app:latest",
				"sha256:abc",
				"docker.io/org/app@sha256:hub",
				"ghcr.io/org/app@sha256:ghcr",
			),
			want: "sha256:ghcr",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			assert.Equal(t, tt.want, LocalDigest(tt.container))
		})
	}
}

// newImageAPI returns a mock Docker API whose daemon reports no registry mirrors.
//
// Parameters:
//   - t: Test that owns the mock.
//
// Returns:
//   - *mockContainer.MockAPIClient: Mock answering Info with an empty daemon configuration.
func newImageAPI(t *testing.T) *mockContainer.MockAPIClient {
	t.Helper()

	api := mockContainer.NewMockAPIClient(t)
	api.EXPECT().Info(mock.Anything, mock.Anything).Return(dockerClient.SystemInfoResult{}, nil).Maybe()

	return api
}

// runningImage returns a container that runs imageName with the image ID
// imageID and the given repo digests.
//
// Parameters:
//   - imageName: Image reference the container runs.
//   - imageID: ID of the container's image.
//   - repoDigests: Repo digests of the container's image, or none to keep the default.
//
// Returns:
//   - *Container: The container.
func runningImage(imageName, imageID string, repoDigests ...string) *container.Container {
	options := []containerfixture.Update{
		containerfixture.WithImageName(imageName),
		func(c *dockerContainer.InspectResponse, image *dockerImage.InspectResponse) {
			c.Image = imageID
			image.ID = imageID
		},
	}

	if repoDigests != nil {
		options = append(options, containerfixture.WithRepoDigests(repoDigests))
	}

	return modelfixture.Container(options...)
}

// inspected returns the inspect result of an image with id and repoDigests.
//
// Parameters:
//   - id: Image ID.
//   - repoDigests: The image's repo digests.
//
// Returns:
//   - dockerClient.ImageInspectResult: The inspect result.
func inspected(id string, repoDigests ...string) dockerClient.ImageInspectResult {
	return dockerClient.ImageInspectResult{ID: id, RepoDigests: repoDigests}
}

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
