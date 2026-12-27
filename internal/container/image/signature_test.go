package image

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	dockerClient "github.com/moby/moby/client"
	godigest "github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"

	"github.com/nicholas-fedor/watchtower/internal/container"
	"github.com/nicholas-fedor/watchtower/internal/container/image/trust"
	"github.com/nicholas-fedor/watchtower/internal/observability/logging"
	"github.com/nicholas-fedor/watchtower/internal/registry/digest"
	"github.com/nicholas-fedor/watchtower/internal/registry/ratelimit"
	registryConfig "github.com/nicholas-fedor/watchtower/internal/settings/config/registry"
	updateConfig "github.com/nicholas-fedor/watchtower/internal/settings/config/update"
	"github.com/nicholas-fedor/watchtower/internal/testutil/containerfixture"
	"github.com/nicholas-fedor/watchtower/internal/testutil/httpstub"
	"github.com/nicholas-fedor/watchtower/internal/testutil/logcapture"
)

// signedDigest is the image digest that the key signature in the trust
// package's testdata is for. It verifies with the key beside it, without a
// trust root when the transparency log is off.
const signedDigest = "sha256:cf274d8fac5815d819470b14f822dfd51c2cd92cf5e5e7045a5b4638a0a5096f"

// signedRegistry starts a stub registry for test/image whose latest tag has
// the digest tagDigest. It stores the fixture's signature for signedDigest
// and nothing for any other digest.
//
// Parameters:
//   - t: Test that the registry is closed with.
//   - tagDigest: Digest the registry reports for the latest tag, or empty for
//     a registry that fails the tag's digest requests.
//
// Returns:
//   - *httpstub.Server: The registry.
func signedRegistry(t *testing.T, tagDigest string) *httpstub.Server {
	t.Helper()

	bundle, err := os.ReadFile(filepath.Join("trust", "testdata", "key-signature.bundle.json"))
	require.NoError(t, err)

	const bundleType = "application/vnd.dev.sigstore.bundle.v0.3+json"

	layer := godigest.FromBytes(bundle)

	artifact := ocispec.Manifest{
		MediaType:    ocispec.MediaTypeImageManifest,
		ArtifactType: bundleType,
		Config:       ocispec.DescriptorEmptyJSON,
		Layers:       []ocispec.Descriptor{{MediaType: bundleType, Digest: layer, Size: int64(len(bundle))}},
		Subject:      &ocispec.Descriptor{MediaType: ocispec.MediaTypeImageIndex, Digest: godigest.Digest(signedDigest)},

		SchemaVersion: 2,
	}

	manifest, err := json.Marshal(artifact)
	require.NoError(t, err)

	manifestDigest := godigest.FromBytes(manifest)

	referrers, err := json.Marshal(ocispec.Index{
		MediaType: ocispec.MediaTypeImageIndex,
		Manifests: []ocispec.Descriptor{{
			MediaType:    ocispec.MediaTypeImageManifest,
			Digest:       manifestDigest,
			Size:         int64(len(manifest)),
			ArtifactType: bundleType,
		}},
	})
	require.NoError(t, err)

	const repository = "/v2/test/image"

	indexType := http.Header{"Content-Type": {ocispec.MediaTypeImageIndex}}

	server := httpstub.New(t)
	server.RouteToHandler(http.MethodGet, httpstub.Path("/v2/"), httpstub.RespondWith(http.StatusOK, "", nil))

	tag := httpstub.RespondWith(http.StatusOK, "", http.Header{digest.ContentDigestHeader: {tagDigest}})
	if tagDigest == "" {
		tag = httpstub.RespondWith(http.StatusInternalServerError, "", nil)
	}

	server.RouteToHandler(http.MethodHead, httpstub.Path(repository+"/manifests/latest"), tag)
	server.RouteToHandler(http.MethodGet, httpstub.Path(repository+"/manifests/latest"), tag)
	server.RouteToHandler(http.MethodGet, httpstub.Path(repository+"/referrers/"+signedDigest),
		httpstub.RespondWith(http.StatusOK, string(referrers), indexType))
	server.RouteToHandler(http.MethodGet, httpstub.Path(repository+"/manifests/"+manifestDigest.String()),
		httpstub.RespondWith(http.StatusOK, string(manifest), nil))
	server.RouteToHandler(http.MethodGet, httpstub.Path(repository+"/blobs/"+layer.String()),
		httpstub.RespondWith(http.StatusOK, string(bundle), nil))
	// Every digest but the signed one has an empty referrers list and no
	// legacy signature tag. The first route that matches a request answers
	// it, so these follow the routes of the signed digest.
	server.RouteToHandler(http.MethodGet, httpstub.PathRegexp(`^`+repository+`/referrers/`),
		httpstub.RespondWith(http.StatusOK, `{"schemaVersion":2,"manifests":[]}`, indexType))
	server.RouteToHandler(http.MethodGet, httpstub.PathRegexp(`^`+repository+`/manifests/sha256-`),
		httpstub.RespondWith(http.StatusNotFound, "", nil))

	return server
}

// signaturePolicy loads a policy with one rule for the images matching a
// pattern, which accepts the key in the trust package's testdata.
//
// Parameters:
//   - t: Test whose temporary directory gets the policy file.
//   - pattern: Image pattern of the rule.
//   - warn: Whether the rule is in warn mode.
//
// Returns:
//   - *trust.Policy: The policy.
func signaturePolicy(t *testing.T, pattern string, warn bool) *trust.Policy {
	t.Helper()

	mode := "enforce"
	if warn {
		mode = "warn"
	}

	key, err := filepath.Abs(filepath.Join("trust", "testdata", "key.pub"))
	require.NoError(t, err)

	path := filepath.Join(t.TempDir(), "policy.yaml")
	content := fmt.Sprintf(
		"rules:\n  - images: [%q]\n    mode: %s\n    authorities:\n      - {key: {path: %q}, transparencyLog: false}\n",
		pattern, mode, key,
	)
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))

	policy, err := trust.LoadPolicy(path)
	require.NoError(t, err)

	return policy
}

// verifyingClient returns an image client that checks new images against a
// signature policy over plain HTTP.
//
// Parameters:
//   - api: Docker API the client calls.
//   - log: Logger for the client.
//   - policy: The signature policy, or nil without one.
//
// Returns:
//   - Client: Client ready for the test.
func verifyingClient(api dockerClient.APIClient, log *zerolog.Logger, policy *trust.Policy) Client {
	client := newTestImageClient(api, log, registryConfig.Registry{TLSSkip: true}, ratelimit.New())
	client.signatures = policy

	return client
}

// signatureReads returns the paths of the signature requests a registry
// received, without the repository prefix.
//
// Parameters:
//   - registry: The registry.
//
// Returns:
//   - []string: The paths below the repository of every request but the
//     challenge and the tag's digest requests.
func signatureReads(registry *httpstub.Server) []string {
	var reads []string

	for _, request := range registry.ReceivedRequests() {
		path := strings.TrimPrefix(request.URL.Path, "/v2/test/image")
		if request.Method == http.MethodGet && path != request.URL.Path && path != "/manifests/latest" {
			reads = append(reads, path)
		}
	}

	return reads
}

// TestImageClient_IsContainerStale_signature verifies when the image signature
// policy lets a registry image through. An image a rule covers is pulled only
// after its signature verifies, and an image without a rule is blocked only
// for a container that requires one.
func TestImageClient_IsContainerStale_signature(t *testing.T) {
	t.Parallel()

	unsignedDigest := "sha256:" + containerfixture.RandomID()
	required := updateConfig.Policy{RequireImageSignature: true}

	tests := map[string]struct {
		// tagDigest is the digest the registry reports for the tag.
		tagDigest string
		// pattern is the policy's image pattern below the registry's host,
		// or empty for a client without a policy.
		pattern string
		// warn puts the policy's rule in warn mode, where a failure is
		// logged and does not block.
		warn   bool
		policy updateConfig.Policy
		// wantErr is part of the error that blocks the update, or empty
		// when the image is pulled.
		wantErr string
		// wantReads reports that the registry is asked for signatures.
		wantReads bool
	}{
		"signed image under a rule": {
			tagDigest: signedDigest,
			pattern:   "/test/*",
			wantReads: true,
		},
		"unsigned image under a rule": {
			tagDigest: unsignedDigest,
			pattern:   "/test/*",
			wantErr:   "no valid signature: none stored",
			wantReads: true,
		},
		"unsigned image under a rule in warn mode": {
			tagDigest: unsignedDigest,
			pattern:   "/test/*",
			warn:      true,
			wantReads: true,
		},
		"image without a rule": {
			tagDigest: unsignedDigest,
			pattern:   "/other/*",
		},
		"image without a rule for a container that requires one": {
			tagDigest: unsignedDigest,
			pattern:   "/other/*",
			policy:    required,
			wantErr:   errSignatureRequired.Error(),
		},
		"signed image under a rule for a container that requires one": {
			tagDigest: signedDigest,
			pattern:   "/test/*",
			policy:    required,
			wantReads: true,
		},
		"no policy": {
			tagDigest: unsignedDigest,
		},
		"no policy for a container that requires a rule": {
			tagDigest: unsignedDigest,
			policy:    required,
			wantErr:   errSignatureRequired.Error(),
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			registry := signedRegistry(t, test.tagDigest)
			image := registry.Addr() + "/test/image:latest"
			newImageID := "sha256:" + containerfixture.RandomID()

			// The mock fails the test on a pull it does not expect.
			api := newImageAPI(t)
			if test.wantErr == "" {
				api.EXPECT().ImagePull(mock.Anything, image, mock.Anything).Return(pullResponse(t, nil), nil).Once()
				api.EXPECT().ImageInspect(mock.Anything, image).
					Return(inspected(newImageID, registry.Addr()+"/test/image@"+test.tagDigest), nil).Once()
			}

			var policy *trust.Policy
			if test.pattern != "" {
				policy = signaturePolicy(t, registry.Addr()+test.pattern, test.warn)
			}

			log, logbuf := logcapture.New(zerolog.DebugLevel)
			client := verifyingClient(api, log, policy)
			running := runningImage(image, "sha256:"+containerfixture.RandomID(),
				registry.Addr()+"/test/image@sha256:"+containerfixture.RandomID())

			stale, latestID, _, err := client.IsContainerStale(t.Context(), running, test.policy, "")

			assert.Equal(t, test.wantReads, len(signatureReads(registry)) > 0)
			assert.Equal(t, test.warn, strings.Contains(logbuf.String(), logging.ImageSignatureWarning))
			assert.Equal(t, test.wantReads && test.wantErr == "" && !test.warn,
				strings.Contains(logbuf.String(), "Image signature verified"))

			if test.wantErr == "" {
				require.NoError(t, err)
				assert.True(t, stale)
				assert.Equal(t, newImageID, string(latestID))

				return
			}

			signatureErr, ok := errors.AsType[*SignatureError](err)
			require.True(t, ok, "error %v", err)
			require.ErrorContains(t, err, test.wantErr)
			assert.Equal(t, test.tagDigest, signatureErr.Digest)
			assert.False(t, stale)
			assert.Equal(t, running.ImageID(), latestID)
		})
	}
}

// TestImageClient_IsContainerStale_signatureTagMoved verifies that a pulled
// image whose digest is not the verified one is checked as well, since the
// tag can move between the check and the pull.
func TestImageClient_IsContainerStale_signatureTagMoved(t *testing.T) {
	t.Parallel()

	registry := signedRegistry(t, signedDigest)
	image := registry.Addr() + "/test/image:latest"
	pulledDigest := "sha256:" + containerfixture.RandomID()

	api := newImageAPI(t)
	api.EXPECT().ImagePull(mock.Anything, image, mock.Anything).Return(pullResponse(t, nil), nil).Once()

	pulled := inspected("sha256:"+containerfixture.RandomID(), registry.Addr()+"/test/image@"+pulledDigest)
	api.EXPECT().ImageInspect(mock.Anything, image).Return(pulled, nil).Once()
	// The pulled image's digests are read by its ID, whatever the tag names
	// by then.
	api.EXPECT().ImageInspect(mock.Anything, pulled.ID).Return(pulled, nil).Once()

	client := verifyingClient(api, newTestLogger(t), signaturePolicy(t, registry.Addr()+"/test/*", false))
	running := runningImage(image, "sha256:"+containerfixture.RandomID())

	stale, _, _, err := client.IsContainerStale(t.Context(), running, updateConfig.Policy{}, "")

	signatureErr, ok := errors.AsType[*SignatureError](err)
	require.True(t, ok, "error %v", err)
	assert.Equal(t, pulledDigest, signatureErr.Digest)
	assert.False(t, stale)
	assert.True(t, slices.Contains(signatureReads(registry), "/referrers/"+pulledDigest))
}

// TestImageClient_IsContainerStale_signaturePulledImage verifies two outcomes
// of the pull that follows a verified digest. When the running image is still
// under the tag, there is no update. When the pulled image's digests cannot
// be read by its ID, the image is verified by the digest the client reports
// for it.
func TestImageClient_IsContainerStale_signaturePulledImage(t *testing.T) {
	t.Parallel()

	t.Run("pull leaves the running image", func(t *testing.T) {
		t.Parallel()

		registry := signedRegistry(t, signedDigest)
		image := registry.Addr() + "/test/image:latest"
		runningID := "sha256:" + containerfixture.RandomID()

		api := newImageAPI(t)
		api.EXPECT().ImagePull(mock.Anything, image, mock.Anything).Return(pullResponse(t, nil), nil).Once()
		api.EXPECT().ImageInspect(mock.Anything, image).
			Return(inspected(runningID, registry.Addr()+"/test/image@"+signedDigest), nil).Once()

		client := verifyingClient(api, newTestLogger(t), signaturePolicy(t, registry.Addr()+"/test/*", false))
		running := runningImage(image, runningID, registry.Addr()+"/test/image@sha256:"+containerfixture.RandomID())

		stale, latestID, _, err := client.IsContainerStale(t.Context(), running, updateConfig.Policy{}, "")
		require.NoError(t, err)
		assert.False(t, stale)
		assert.Equal(t, runningID, string(latestID))
	})

	t.Run("pulled image cannot be inspected by its ID", func(t *testing.T) {
		t.Parallel()

		registry := signedRegistry(t, signedDigest)
		image := registry.Addr() + "/test/image:latest"
		pulledDigest := "sha256:" + containerfixture.RandomID()
		pulled := inspected("sha256:"+containerfixture.RandomID(), registry.Addr()+"/test/image@"+pulledDigest)

		api := newImageAPI(t)
		api.EXPECT().ImagePull(mock.Anything, image, mock.Anything).Return(pullResponse(t, nil), nil).Once()
		api.EXPECT().ImageInspect(mock.Anything, image).Return(pulled, nil).Once()
		api.EXPECT().ImageInspect(mock.Anything, pulled.ID).
			Return(dockerClient.ImageInspectResult{}, errors.New("no such image")).Once()

		client := verifyingClient(api, newTestLogger(t), signaturePolicy(t, registry.Addr()+"/test/*", false))
		running := runningImage(image, "sha256:"+containerfixture.RandomID())

		stale, _, _, err := client.IsContainerStale(t.Context(), running, updateConfig.Policy{}, "")

		signatureErr, ok := errors.AsType[*SignatureError](err)
		require.True(t, ok, "error %v", err)
		assert.Equal(t, pulledDigest, signatureErr.Digest)
		assert.False(t, stale)
	})
}

// TestImageClient_IsContainerStale_signatureSeveralDigests verifies that a
// pulled image is the verified one when any of its repo digests is the
// verified digest, whichever digest the client reports for it.
func TestImageClient_IsContainerStale_signatureSeveralDigests(t *testing.T) {
	t.Parallel()

	registry := signedRegistry(t, signedDigest)
	image := registry.Addr() + "/test/image:latest"
	olderDigest := "sha256:" + containerfixture.RandomID()

	api := newImageAPI(t)
	api.EXPECT().ImagePull(mock.Anything, image, mock.Anything).Return(pullResponse(t, nil), nil).Once()

	pulled := inspected("sha256:"+containerfixture.RandomID(),
		registry.Addr()+"/test/image@"+olderDigest, registry.Addr()+"/test/image@"+signedDigest)
	api.EXPECT().ImageInspect(mock.Anything, image).Return(pulled, nil).Once()
	api.EXPECT().ImageInspect(mock.Anything, pulled.ID).Return(pulled, nil).Once()

	client := verifyingClient(api, newTestLogger(t), signaturePolicy(t, registry.Addr()+"/test/*", false))
	running := runningImage(image, "sha256:"+containerfixture.RandomID())

	stale, _, latestDigest, err := client.IsContainerStale(t.Context(), running, updateConfig.Policy{}, "")
	require.NoError(t, err)
	assert.True(t, stale)
	assert.Equal(t, olderDigest, latestDigest)
	assert.NotContains(t, signatureReads(registry), "/referrers/"+olderDigest)
}

// TestImageClient_IsContainerStale_signatureUnknownDigest verifies that when
// the registry's digest request fails, the image is pulled and verified by
// the digest the pull recorded.
func TestImageClient_IsContainerStale_signatureUnknownDigest(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		// pulledDigest is the repo digest of the pulled image, or empty for
		// an image without one.
		pulledDigest string
		wantErr      bool
	}{
		"signed image":                    {pulledDigest: signedDigest},
		"unsigned image":                  {pulledDigest: "sha256:" + containerfixture.RandomID(), wantErr: true},
		"image without a registry digest": {wantErr: true},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			registry := signedRegistry(t, "")
			image := registry.Addr() + "/test/image:latest"

			var repoDigests []string
			if test.pulledDigest != "" {
				repoDigests = []string{registry.Addr() + "/test/image@" + test.pulledDigest}
			}

			pulled := inspected("sha256:"+containerfixture.RandomID(), repoDigests...)

			api := newImageAPI(t)
			api.EXPECT().ImagePull(mock.Anything, image, mock.Anything).Return(pullResponse(t, nil), nil).Once()
			api.EXPECT().ImageInspect(mock.Anything, image).Return(pulled, nil).Once()
			api.EXPECT().ImageInspect(mock.Anything, pulled.ID).Return(pulled, nil).Once()

			client := verifyingClient(api, newTestLogger(t), signaturePolicy(t, registry.Addr()+"/test/*", false))
			running := runningImage(image, "sha256:"+containerfixture.RandomID())

			stale, _, _, err := client.IsContainerStale(t.Context(), running, updateConfig.Policy{}, "")
			if !test.wantErr {
				require.NoError(t, err)
				assert.True(t, stale)

				return
			}

			signatureErr, ok := errors.AsType[*SignatureError](err)
			require.True(t, ok, "error %v", err)
			assert.Equal(t, test.pulledDigest, signatureErr.Digest)
			assert.False(t, stale)
		})
	}
}

// TestImageClient_VerifyUpdateImage verifies that the image a container is
// about to be recreated from is accepted when it is the checked one or
// passes the policy, and is refused when another image took over the tag.
func TestImageClient_VerifyUpdateImage(t *testing.T) {
	t.Parallel()

	checked := "sha256:" + containerfixture.RandomID()
	other := "sha256:" + containerfixture.RandomID()
	unsignedDigest := "sha256:" + containerfixture.RandomID()

	tests := map[string]struct {
		// noPolicy leaves the client without a signature policy.
		noPolicy bool
		// taggedID is the ID of the image the tag points to, or empty for
		// a tag that cannot be inspected.
		taggedID string
		// taggedDigests are the registry digests of that image.
		taggedDigests []string
		// wantDigest is the digest of the refused image when wantErr is set.
		wantDigest string
		wantErr    bool
	}{
		"tag still points to the checked image": {taggedID: checked, taggedDigests: []string{unsignedDigest}},
		"tag points to another signed image":    {taggedID: other, taggedDigests: []string{signedDigest}},
		"tag points to an image whose second digest is signed": {
			taggedID: other, taggedDigests: []string{unsignedDigest, signedDigest},
		},
		"tag points to an unsigned image": {
			taggedID: other, taggedDigests: []string{unsignedDigest}, wantDigest: unsignedDigest, wantErr: true,
		},
		"tag cannot be inspected": {wantErr: true},
		"no policy":               {noPolicy: true},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			registry := signedRegistry(t, signedDigest)
			image := registry.Addr() + "/test/image:latest"

			api := newImageAPI(t)

			switch {
			case test.noPolicy:
			case test.taggedID == "":
				api.EXPECT().ImageInspect(mock.Anything, image).
					Return(dockerClient.ImageInspectResult{}, errors.New("no such image")).Once()
			default:
				repoDigests := make([]string, 0, len(test.taggedDigests))
				for _, taggedDigest := range test.taggedDigests {
					repoDigests = append(repoDigests, registry.Addr()+"/test/image@"+taggedDigest)
				}

				api.EXPECT().ImageInspect(mock.Anything, image).Return(inspected(test.taggedID, repoDigests...), nil).Once()
			}

			var policy *trust.Policy
			if !test.noPolicy {
				policy = signaturePolicy(t, registry.Addr()+"/test/*", false)
			}

			client := verifyingClient(api, newTestLogger(t), policy)
			running := runningImage(image, "sha256:"+containerfixture.RandomID())

			err := client.VerifyUpdateImage(t.Context(), running, updateConfig.Policy{}, container.ImageID(checked))
			if !test.wantErr {
				require.NoError(t, err)

				return
			}

			signatureErr, ok := errors.AsType[*SignatureError](err)
			require.True(t, ok, "error %v", err)
			assert.Equal(t, test.wantDigest, signatureErr.Digest)
		})
	}
}

// TestImageClient_verifySignature_severalDigests verifies the check of an
// image with several digests. A digest that passes is preferred to one that
// fails or only warns, and an image none of whose digests pass is reported
// with its first digest.
func TestImageClient_verifySignature_severalDigests(t *testing.T) {
	t.Parallel()

	first := "sha256:" + containerfixture.RandomID()
	second := "sha256:" + containerfixture.RandomID()

	tests := map[string]struct {
		digests []string
		// warn puts the policy's rule in warn mode.
		warn bool
		// wantErrDigest is the digest of the blocked image, or empty when
		// the image passes.
		wantErrDigest string
		// wantWarning reports that a warn mode failure is logged.
		wantWarning bool
	}{
		"signed digest after an unsigned one":              {digests: []string{first, signedDigest}},
		"signed digest after an unsigned one in warn mode": {digests: []string{first, signedDigest}, warn: true},
		"no signed digest":                                 {digests: []string{first, second}, wantErrDigest: first},
		"no signed digest in warn mode":                    {digests: []string{first, second}, warn: true, wantWarning: true},
		"no digest":                                        {wantErrDigest: ""},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			registry := signedRegistry(t, signedDigest)
			image := registry.Addr() + "/test/image:latest"

			log, logbuf := logcapture.New(zerolog.DebugLevel)
			client := verifyingClient(newImageAPI(t), log, signaturePolicy(t, registry.Addr()+"/test/*", test.warn))
			running := runningImage(image, "sha256:"+containerfixture.RandomID())

			err := client.verifySignature(t.Context(), running, updateConfig.Policy{}, test.digests, log)

			assert.Equal(t, test.wantWarning, strings.Contains(logbuf.String(), logging.ImageSignatureWarning))

			if test.wantErrDigest == "" && len(test.digests) > 0 {
				require.NoError(t, err)

				return
			}

			signatureErr, ok := errors.AsType[*SignatureError](err)
			require.True(t, ok, "error %v", err)
			assert.Equal(t, test.wantErrDigest, signatureErr.Digest)
		})
	}
}

// TestImageClient_verifySignature_warnsOnce verifies that a rule in warn mode
// warns once for a container and image, and logs at debug level when the same
// image is checked again.
func TestImageClient_verifySignature_warnsOnce(t *testing.T) {
	t.Parallel()

	unsignedDigest := "sha256:" + containerfixture.RandomID()
	registry := signedRegistry(t, unsignedDigest)
	image := registry.Addr() + "/test/image:latest"

	var out bytes.Buffer

	log := zerolog.New(&out).Level(zerolog.DebugLevel)
	client := verifyingClient(newImageAPI(t), &log, signaturePolicy(t, registry.Addr()+"/test/*", true))
	running := runningImage(image, "sha256:"+containerfixture.RandomID())

	for range 2 {
		require.NoError(t, client.verifySignature(t.Context(), running, updateConfig.Policy{}, []string{unsignedDigest}, &log))
	}

	assert.Equal(t, []string{"warn", "debug"}, logcapture.Levels(t, out.String(), logging.ImageSignatureWarning))
}

// TestImageClient_IsContainerStale_signatureNoPull verifies that a local image
// a container would be updated to under no-pull is checked by its registry
// digests, that one signed digest is enough and that an image without a
// registry digest fails a rule that covers it.
func TestImageClient_IsContainerStale_signatureNoPull(t *testing.T) {
	t.Parallel()

	noPull := updateConfig.Policy{NoPull: true}

	unsignedDigest := "sha256:" + containerfixture.RandomID()

	tests := map[string]struct {
		// digests are the digests of the local image's repo digests.
		digests []string
		wantErr bool
	}{
		"signed local image":                        {digests: []string{signedDigest}},
		"unsigned local image":                      {digests: []string{unsignedDigest}, wantErr: true},
		"local image without a registry digest":     {wantErr: true},
		"local image whose second digest is signed": {digests: []string{unsignedDigest, signedDigest}},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			registry := signedRegistry(t, signedDigest)
			image := registry.Addr() + "/test/image:latest"

			repoDigests := make([]string, 0, len(test.digests))
			for _, imageDigest := range test.digests {
				repoDigests = append(repoDigests, registry.Addr()+"/test/image@"+imageDigest)
			}

			local := inspected("sha256:"+containerfixture.RandomID(), repoDigests...)

			api := newImageAPI(t)
			api.EXPECT().ImageInspect(mock.Anything, image).Return(local, nil).Once()
			api.EXPECT().ImageInspect(mock.Anything, local.ID).Return(local, nil).Once()

			client := verifyingClient(api, newTestLogger(t), signaturePolicy(t, registry.Addr()+"/test/*", false))
			running := runningImage(image, "sha256:"+containerfixture.RandomID())

			stale, _, _, err := client.IsContainerStale(t.Context(), running, noPull, "")
			if !test.wantErr {
				require.NoError(t, err)
				assert.True(t, stale)

				return
			}

			_, ok := errors.AsType[*SignatureError](err)
			require.True(t, ok, "error %v", err)
			assert.False(t, stale)
		})
	}
}

// TestSignatureSource_Signatures verifies that signatures are read from the
// image's own repository or from an authority's other one, and that nothing
// is requested before they are read.
func TestSignatureSource_Signatures(t *testing.T) {
	t.Parallel()

	const signPredicateType = "https://sigstore.dev/cosign/sign/v1"

	registry := signedRegistry(t, signedDigest)
	registry.RouteToHandler(http.MethodGet, httpstub.PathRegexp(`^/v2/signatures/image/`),
		httpstub.RespondWith(http.StatusNotFound, "", nil))

	source := &signatureSource{
		client: verifyingClient(newImageAPI(t), newTestLogger(t), nil),
		image:  registry.Addr() + "/test/image:latest",
		digest: signedDigest,
	}

	own, err := source.Signatures(t.Context(), "")
	require.NoError(t, err)

	other, err := source.Signatures(t.Context(), registry.Addr()+"/signatures/image")
	require.NoError(t, err)
	assert.Empty(t, registry.ReceivedRequests())

	for _, err := range other.Bundles(t.Context(), signPredicateType) {
		require.NoError(t, err)
	}

	assert.True(t, slices.ContainsFunc(registry.ReceivedRequests(), func(request *http.Request) bool {
		return request.URL.Path == "/v2/signatures/image/referrers/"+signedDigest
	}))

	count := 0

	for _, err := range own.Bundles(t.Context(), signPredicateType) {
		require.NoError(t, err)

		count++
	}

	assert.Equal(t, 1, count)
}

// TestSignatureRetryRecovery checks that the notification for a signature
// lookup uses the container whose image Watchtower is about to verify.
func TestSignatureRetryRecovery(t *testing.T) {
	t.Parallel()

	registry := signedRegistry(t, signedDigest)
	registry.RouteToHandler(http.MethodGet, httpstub.Path("/v2/"), func(w http.ResponseWriter, _ *http.Request) {
		registry.RouteToHandler(http.MethodGet, httpstub.Path("/v2/"), httpstub.RespondWith(http.StatusOK, "", nil))
		w.WriteHeader(http.StatusTooManyRequests)
	})

	image := registry.Addr() + "/test/image:latest"
	running := runningImage(image, "sha256:"+containerfixture.RandomID())
	api := newImageAPI(t)
	api.EXPECT().ImageInspect(mock.Anything, image).
		Return(inspected("sha256:"+containerfixture.RandomID(), registry.Addr()+"/test/image@"+signedDigest), nil).Once()

	log, buf := logcapture.NewJSON(zerolog.InfoLevel)
	client := verifyingClient(api, log, signaturePolicy(t, registry.Addr()+"/test/*", false))
	client.session.Limiter.SetBackoffWindow(ratelimit.DefaultBackoffWindow)

	err := client.VerifyUpdateImage(t.Context(), running, updateConfig.Policy{}, running.ImageID())
	require.NoError(t, err)

	events := logcapture.Entries[logcapture.Entry](t, buf.String())
	require.Len(t, events, 2)
	assert.Equal(t, "no", events[0]["notify"])
	assert.Equal(t, logging.RegistryBackoffRecovered, events[1]["message"])
	assert.NotContains(t, events[1], "notify")

	for _, event := range events {
		assert.Equal(t, running.Name(), event["container"])
		assert.Equal(t, image, event["image"])
	}
}
