package digest

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	godigest "github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"

	"github.com/nicholas-fedor/watchtower/internal/registry/auth"
	"github.com/nicholas-fedor/watchtower/internal/registry/ratelimit"
	registryConfig "github.com/nicholas-fedor/watchtower/internal/settings/config/registry"
)

// fakeArtifactManifest is a manifest body the fake registries serve by digest.
const fakeArtifactManifest = `{"schemaVersion":2,"mediaType":"application/vnd.oci.image.manifest.v1+json"}`

// openFakeRepository returns a reader for the library/app repository of a
// fake registry over plain HTTP.
func openFakeRepository(t *testing.T, registry *fakeRegistry) *Repository {
	t.Helper()

	session := auth.NewSession(registryConfig.Registry{TLSSkip: true}, ratelimit.New())

	return NewRepository(newTestLogger(t), registry.host()+"/library/app:1.0", "", session)
}

// referrersIndex returns an image index body that lists one manifest per
// digest.
func referrersIndex(digests ...string) string {
	entries := make([]string, len(digests))
	for i, digest := range digests {
		entries[i] = fmt.Sprintf(`{"mediaType":%q,"digest":%q,"size":1}`, ocispec.MediaTypeImageManifest, digest)
	}

	return `{"schemaVersion":2,"manifests":[` + strings.Join(entries, ",") + `]}`
}

// TestRepository_Manifest verifies that a manifest is read by tag and by
// digest and that a body which does not match the requested digest is
// refused.
func TestRepository_Manifest(t *testing.T) {
	t.Parallel()

	manifestDigest := godigest.FromString(fakeArtifactManifest).String()

	registry := newFakeRegistry(t)
	registry.handle(fakeRepositoryPath+"/manifests/signed",
		respondWith(http.StatusOK, ocispec.MediaTypeImageManifest+"; charset=utf-8", fakeArtifactManifest))
	registry.handle(fakeRepositoryPath+"/manifests/"+manifestDigest,
		respondWith(http.StatusOK, ocispec.MediaTypeImageManifest, fakeArtifactManifest))
	registry.handle(fakeRepositoryPath+"/manifests/"+fakeOtherManifest,
		respondWith(http.StatusOK, ocispec.MediaTypeImageManifest, fakeArtifactManifest))
	registry.handle(fakeRepositoryPath+"/manifests/broken", respondWith(http.StatusInternalServerError, "", ""))

	repository := openFakeRepository(t, registry)

	body, err := repository.Manifest(t.Context(), "signed")
	require.NoError(t, err)
	assert.JSONEq(t, fakeArtifactManifest, string(body))

	_, err = repository.Manifest(t.Context(), manifestDigest)
	require.NoError(t, err)

	_, err = repository.Manifest(t.Context(), fakeOtherManifest)
	require.ErrorIs(t, err, errDigestMismatch)

	_, err = repository.Manifest(t.Context(), "missing")
	require.ErrorIs(t, err, ErrNotFound)

	_, err = repository.Manifest(t.Context(), "broken")
	require.ErrorIs(t, err, errRepositoryRequestFailed)
	assert.NotErrorIs(t, err, ErrNotFound)
}

// TestRepository_Blob verifies that a blob is read within its size limit and
// checked against its digest.
func TestRepository_Blob(t *testing.T) {
	t.Parallel()

	const content = `{"mediaType":"application/vnd.dev.sigstore.bundle.v0.3+json"}`

	blobDigest := godigest.FromString(content).String()

	registry := newFakeRegistry(t)
	registry.handle(fakeRepositoryPath+"/blobs/"+blobDigest, respondWith(http.StatusOK, "", content))
	registry.handle(fakeRepositoryPath+"/blobs/"+fakeConfigDigest, respondWith(http.StatusOK, "", content))

	repository := openFakeRepository(t, registry)

	body, err := repository.Blob(t.Context(), blobDigest, int64(len(content)))
	require.NoError(t, err)
	assert.JSONEq(t, content, string(body))

	_, err = repository.Blob(t.Context(), blobDigest, int64(len(content))-1)
	require.ErrorIs(t, err, errResponseTooLarge)

	_, err = repository.Blob(t.Context(), fakeConfigDigest, 1<<10)
	require.ErrorIs(t, err, errDigestMismatch)

	_, err = repository.Blob(t.Context(), fakeOtherConfigDigest, 1<<10)
	require.ErrorIs(t, err, ErrNotFound)
}

// TestRepository_Blob_followsRedirect verifies that a blob redirected to a
// storage host is read from there without the registry's token. The redirect
// addresses the storage server as localhost so its hostname differs from the
// registry's, as a real storage host's would.
func TestRepository_Blob_followsRedirect(t *testing.T) {
	t.Parallel()

	const content = "signature bundle"

	blobDigest := godigest.FromString(content).String()

	storage := newFakeRegistry(t)
	storage.handle("/blobs/bundle", respondWith(http.StatusOK, "", content))

	registry := newFakeRegistry(t)
	registry.handle("/v2/", bearerChallenge(t, registry))
	registry.handle("/token", tokenEndpoint())
	registry.handle(fakeRepositoryPath+"/blobs/"+blobDigest, requireBearer(func(w http.ResponseWriter, r *http.Request) {
		storageURL := strings.Replace(storage.server.URL, "127.0.0.1", "localhost", 1)
		http.Redirect(w, r, storageURL+"/blobs/bundle", http.StatusTemporaryRedirect)
	}))

	body, err := openFakeRepository(t, registry).Blob(t.Context(), blobDigest, 1<<10)
	require.NoError(t, err)
	assert.Equal(t, content, string(body))
	assert.Equal(t, []string{"GET /blobs/bundle"}, storage.served())
}

// TestRepository_Referrers verifies that the referrers list is read across its
// pages and that a registry without the referrers API reports not found.
func TestRepository_Referrers(t *testing.T) {
	t.Parallel()

	referrersPath := fakeRepositoryPath + "/referrers/" + fakeRuntimeManifest

	registry := newFakeRegistry(t)
	registry.handle(referrersPath, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, ocispec.MediaTypeImageIndex, r.Header.Get("Accept"))

		w.Header().Set("Content-Type", ocispec.MediaTypeImageIndex)

		if r.URL.Query().Get("last") == "" {
			w.Header().Set("Link", `<`+referrersPath+`?last=first>; rel="next"`)
			_, _ = w.Write([]byte(referrersIndex(fakeConfigDigest)))

			return
		}

		_, _ = w.Write([]byte(referrersIndex(fakeOtherConfigDigest)))
	})

	repository := openFakeRepository(t, registry)

	referrers, err := repository.Referrers(t.Context(), fakeRuntimeManifest)
	require.NoError(t, err)
	require.Len(t, referrers, 2)
	assert.Equal(t, fakeConfigDigest, referrers[0].Digest.String())
	assert.Equal(t, fakeOtherConfigDigest, referrers[1].Digest.String())

	_, err = repository.Referrers(t.Context(), fakeOtherManifest)
	require.ErrorIs(t, err, ErrNotFound)
}

// TestRepository_Referrers_unsupported verifies which answers to the first
// request mean that the registry has no referrers API. A 400, a 406 and a 200
// that is no image index report not found, as a 404 does, so that the caller
// reads the referrers tag instead. A server failure does not.
func TestRepository_Referrers_unsupported(t *testing.T) {
	t.Parallel()

	referrersPath := fakeRepositoryPath + "/referrers/"

	registry := newFakeRegistry(t)
	registry.handle(referrersPath+fakeRuntimeManifest, respondWith(http.StatusBadRequest, "", ""))
	registry.handle(referrersPath+fakeOtherManifest, respondWith(http.StatusNotAcceptable, "", ""))
	registry.handle(referrersPath+fakeConfigDigest,
		respondWith(http.StatusOK, "text/html; charset=utf-8", "<html></html>"))
	registry.handle(referrersPath+fakeOtherConfigDigest, respondWith(http.StatusInternalServerError, "", ""))

	repository := openFakeRepository(t, registry)

	for _, subject := range []string{fakeRuntimeManifest, fakeOtherManifest, fakeConfigDigest} {
		_, err := repository.Referrers(t.Context(), subject)
		require.ErrorIs(t, err, ErrNotFound, subject)
	}

	_, err := repository.Referrers(t.Context(), fakeOtherConfigDigest)
	require.ErrorIs(t, err, errRepositoryRequestFailed)
	assert.NotErrorIs(t, err, ErrNotFound)
}

// TestRepository_Referrers_pageLimits verifies where a list stops. It ends at
// a page on another host, which would otherwise receive the registry's token.
// It ends after 10 pages of a list that never ends and at a page that links
// to itself.
func TestRepository_Referrers_pageLimits(t *testing.T) {
	t.Parallel()

	referrersPath := fakeRepositoryPath + "/referrers/"

	other := newFakeRegistry(t)

	registry := newFakeRegistry(t)
	registry.handle(referrersPath+fakeRuntimeManifest, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", ocispec.MediaTypeImageIndex)

		otherURL := strings.Replace(other.server.URL, "127.0.0.1", "localhost", 1)
		w.Header().Set("Link", `<`+otherURL+`/next>; rel="next"`)
		_, _ = w.Write([]byte(referrersIndex(fakeConfigDigest)))
	})
	registry.handle(referrersPath+fakeOtherManifest, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", ocispec.MediaTypeImageIndex)
		// Every page links to a page the list has not served yet.
		w.Header().Set("Link", `<`+referrersPath+fakeOtherManifest+`?last=`+r.URL.Query().Get("last")+`x>; rel="next"`)
		_, _ = w.Write([]byte(referrersIndex(fakeConfigDigest)))
	})
	registry.handle(referrersPath+fakeConfigDigest, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", ocispec.MediaTypeImageIndex)
		w.Header().Set("Link", `<`+referrersPath+fakeConfigDigest+`>; rel="next"`)
		_, _ = w.Write([]byte(referrersIndex(fakeConfigDigest)))
	})

	repository := openFakeRepository(t, registry)

	referrers, err := repository.Referrers(t.Context(), fakeRuntimeManifest)
	require.NoError(t, err)
	assert.Len(t, referrers, 1)
	assert.Empty(t, other.served())

	referrers, err = repository.Referrers(t.Context(), fakeOtherManifest)
	require.NoError(t, err)
	assert.Len(t, referrers, 10)

	referrers, err = repository.Referrers(t.Context(), fakeConfigDigest)
	require.NoError(t, err)
	assert.Len(t, referrers, 1)
}

// TestRepository_Referrers_redirectedPage verifies that a relative link to the
// next page resolves against the URL that served the page, which is the
// target of the redirect and not the requested URL.
func TestRepository_Referrers_redirectedPage(t *testing.T) {
	t.Parallel()

	registry := newFakeRegistry(t)
	registry.handle(fakeRepositoryPath+"/referrers/"+fakeRuntimeManifest, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/lists/first", http.StatusTemporaryRedirect)
	})
	registry.handle("/lists/first", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", ocispec.MediaTypeImageIndex)
		w.Header().Set("Link", `<second>; rel="next"`)
		_, _ = w.Write([]byte(referrersIndex(fakeConfigDigest)))
	})
	registry.handle("/lists/second", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", ocispec.MediaTypeImageIndex)
		_, _ = w.Write([]byte(referrersIndex(fakeOtherConfigDigest)))
	})

	referrers, err := openFakeRepository(t, registry).Referrers(t.Context(), fakeRuntimeManifest)
	require.NoError(t, err)
	require.Len(t, referrers, 2)
	assert.Equal(t, fakeOtherConfigDigest, referrers[1].Digest.String())
}

// TestRepository_invalidDigest verifies that a reference with a colon must be
// a digest of a supported algorithm, that a blob is read by digest only and
// that neither mistake sends a request.
func TestRepository_invalidDigest(t *testing.T) {
	t.Parallel()

	registry := newFakeRegistry(t)
	repository := openFakeRepository(t, registry)
	opened := len(registry.served())

	for _, reference := range []string{"sha256:abc", "md5:d41d8cd98f00b204e9800998ecf8427e", "sha256:"} {
		_, err := repository.Manifest(t.Context(), reference)
		require.ErrorIs(t, err, errInvalidDigest, reference)

		_, err = repository.Blob(t.Context(), reference, 1<<10)
		require.ErrorIs(t, err, errInvalidDigest, reference)
	}

	_, err := repository.Blob(t.Context(), "latest", 1<<10)
	require.ErrorIs(t, err, errInvalidDigest)

	assert.Len(t, registry.served(), opened)
}

// TestRepository_redirectHostFallsBackToOriginal verifies that when the
// registry's challenge redirects to a host that does not serve the repository,
// a read is retried on the image registry, which then serves the later reads
// directly.
func TestRepository_redirectHostFallsBackToOriginal(t *testing.T) {
	t.Parallel()

	redirectHost := newFakeRegistry(t)
	redirectHost.handle("/v2/", bearerChallenge(t, redirectHost))
	redirectHost.handle("/token", tokenEndpoint())

	registry := newFakeRegistry(t)
	registry.handle("/v2/", challengeRedirectHandler(t, redirectHost.host()))
	registry.handle(fakeRepositoryPath+"/manifests/signed",
		requireBearer(respondWith(http.StatusOK, ocispec.MediaTypeImageManifest, fakeArtifactManifest)))

	repository := openFakeRepository(t, registry)

	_, err := repository.Manifest(t.Context(), "signed")
	require.NoError(t, err)

	_, err = repository.Manifest(t.Context(), "signed")
	require.NoError(t, err)

	assert.Equal(t, []string{
		"GET /v2/",
		"GET /token",
		"GET " + fakeRepositoryPath + "/manifests/signed (authorized)",
	}, redirectHost.served())
	assert.Equal(t, []string{
		"GET /v2/",
		"GET " + fakeRepositoryPath + "/manifests/signed (authorized)",
		"GET " + fakeRepositoryPath + "/manifests/signed (authorized)",
	}, registry.served())
}

// TestRepository_authenticationFailure verifies that a referrers list and a
// blob are not requested from a registry whose authentication fails.
func TestRepository_authenticationFailure(t *testing.T) {
	t.Parallel()

	registry := newFakeRegistry(t)
	registry.handle("/v2/", respondWith(http.StatusInternalServerError, "", ""))

	repository := openFakeRepository(t, registry)

	_, err := repository.Referrers(t.Context(), fakeOtherManifest)
	require.Error(t, err)
	require.NotErrorIs(t, err, ErrNotFound)

	_, err = repository.Blob(t.Context(), fakeOtherManifest, 1024)
	require.Error(t, err)

	assert.Equal(t, []string{"GET /v2/", "GET /v2/"}, registry.served())
}

// TestRepository_invalidImage verifies that a repository of an image
// reference that cannot be parsed fails its reads without a request.
func TestRepository_invalidImage(t *testing.T) {
	t.Parallel()

	session := auth.NewSession(registryConfig.Registry{TLSSkip: true}, ratelimit.New())
	repository := NewRepository(newTestLogger(t), "registry.example.com/Not A Repository", "", session)

	_, err := repository.Manifest(t.Context(), "signed")
	require.Error(t, err)
	require.NotErrorIs(t, err, ErrNotFound)
}

// TestRepository_Referrers_invalidList verifies that an image index that
// cannot be decoded is a failed read and not a registry without the
// referrers API.
func TestRepository_Referrers_invalidList(t *testing.T) {
	t.Parallel()

	registry := newFakeRegistry(t)
	registry.handle(fakeRepositoryPath+"/referrers/"+fakeOtherManifest,
		respondWith(http.StatusOK, ocispec.MediaTypeImageIndex, "not an index"))

	_, err := openFakeRepository(t, registry).Referrers(t.Context(), fakeOtherManifest)
	require.ErrorIs(t, err, errRepositoryRequestFailed)
	require.NotErrorIs(t, err, ErrNotFound)
}

// TestRepository_registryUnreachable verifies that a read from a registry
// that stopped answering is a failed read.
func TestRepository_registryUnreachable(t *testing.T) {
	t.Parallel()

	registry := newFakeRegistry(t)
	registry.handle(fakeRepositoryPath+"/manifests/signed",
		respondWith(http.StatusOK, ocispec.MediaTypeImageManifest, fakeArtifactManifest))

	repository := openFakeRepository(t, registry)

	_, err := repository.Manifest(t.Context(), "signed")
	require.NoError(t, err)

	registry.server.Close()

	_, err = repository.Manifest(t.Context(), "signed")
	require.ErrorIs(t, err, errRepositoryRequestFailed)
	require.NotErrorIs(t, err, ErrNotFound)
}

// TestRepository_redirectHostAndOriginalFail verifies that a read the
// redirect host and the image registry both fail returns the failure, and
// that later reads still start on the redirect host.
func TestRepository_redirectHostAndOriginalFail(t *testing.T) {
	t.Parallel()

	redirectHost := newFakeRegistry(t)
	redirectHost.handle("/v2/", bearerChallenge(t, redirectHost))
	redirectHost.handle("/token", tokenEndpoint())

	registry := newFakeRegistry(t)
	registry.handle("/v2/", challengeRedirectHandler(t, redirectHost.host()))

	repository := openFakeRepository(t, registry)

	for range 2 {
		_, err := repository.Manifest(t.Context(), "missing")
		require.ErrorIs(t, err, ErrNotFound)
	}

	assert.Equal(t, []string{
		"GET /v2/",
		"GET /token",
		"GET " + fakeRepositoryPath + "/manifests/missing (authorized)",
		"GET " + fakeRepositoryPath + "/manifests/missing (authorized)",
	}, redirectHost.served())
}

// Test_nextPage verifies that the following page comes from the Link header
// entry with the next relation and from no other entry.
func Test_nextPage(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		link string
		want string
	}{
		"empty header":       {link: "", want: ""},
		"next relation":      {link: `</v2/app/referrers/sha256:abc?last=x>; rel="next"`, want: "/v2/app/referrers/sha256:abc?last=x"},
		"other relation":     {link: `</v2/app/first>; rel="first"`, want: ""},
		"next among several": {link: `</first>; rel="first", </second>; rel="next"`, want: "/second"},
		"no relation":        {link: `</v2/app/next>`, want: ""},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			assert.Equal(t, test.want, nextPage(test.link))
		})
	}
}

// TestRepository_opensOnFirstRead verifies that a repository sends nothing
// until it is read, authenticates once and tries again after a failed
// authentication.
func TestRepository_opensOnFirstRead(t *testing.T) {
	t.Parallel()

	registry := newFakeRegistry(t)
	registry.handle("/v2/", respondWith(http.StatusInternalServerError, "", ""))
	registry.handle(fakeRepositoryPath+"/manifests/signed",
		respondWith(http.StatusOK, ocispec.MediaTypeImageManifest, fakeArtifactManifest))

	repository := openFakeRepository(t, registry)
	assert.Empty(t, registry.served())

	_, err := repository.Manifest(t.Context(), "signed")
	require.Error(t, err)

	registry.handle("/v2/", respondWith(http.StatusOK, "", "{}"))

	for range 2 {
		_, err = repository.Manifest(t.Context(), "signed")
		require.NoError(t, err)
	}

	assert.Equal(t, []string{
		"GET /v2/",
		"GET /v2/",
		"GET " + fakeRepositoryPath + "/manifests/signed",
		"GET " + fakeRepositoryPath + "/manifests/signed",
	}, registry.served())
}
