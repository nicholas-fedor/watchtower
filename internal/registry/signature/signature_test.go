package signature

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	godigest "github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"

	"github.com/nicholas-fedor/watchtower/internal/registry/digest"
)

// Values shared by the fake repositories.
const (
	bundleArtifactType = "application/vnd.dev.sigstore.bundle.v0.3+json"
	signPredicateType  = "https://sigstore.dev/cosign/sign/v1"
	slsaPredicateType  = "https://slsa.dev/provenance/v1"
	joseMediaType      = "application/jose+json"
)

// Digests of the image the lookups are for and of an unrelated image.
var (
	imageDigest = godigest.FromString("image")
	otherDigest = godigest.FromString("other image")
)

// errRegistryDown is the failure a fake repository returns for a read it is
// told to fail.
var errRegistryDown = errors.New("registry down")

// fakeRepository is a [Reader] that serves manifests and blobs from memory
// and records every read.
type fakeRepository struct {
	// manifests maps a tag or digest to a manifest body.
	manifests map[string][]byte
	// blobs maps a digest to a blob.
	blobs map[string][]byte
	// failing holds the references whose read fails.
	failing map[string]bool
	// referrers is the referrers list. Nil means the registry has no
	// referrers API.
	referrers []ocispec.Descriptor
	// limits holds the size limit of each blob read by digest.
	limits map[string]int64
	// reads lists the reads in order, each as its kind and its reference.
	reads []string
}

// newFakeRepository returns a repository without a referrers API.
func newFakeRepository() *fakeRepository {
	return &fakeRepository{
		manifests: map[string][]byte{},
		blobs:     map[string][]byte{},
		failing:   map[string]bool{},
		referrers: nil,
		limits:    map[string]int64{},
		reads:     nil,
	}
}

// Manifest serves a stored manifest.
func (r *fakeRepository) Manifest(_ context.Context, reference string) ([]byte, error) {
	r.reads = append(r.reads, "manifest "+reference)

	if r.failing[reference] {
		return nil, errRegistryDown
	}

	body, ok := r.manifests[reference]
	if !ok {
		return nil, digest.ErrNotFound
	}

	return body, nil
}

// Referrers serves the referrers list, or reports not found without one.
func (r *fakeRepository) Referrers(_ context.Context, subject string) ([]ocispec.Descriptor, error) {
	r.reads = append(r.reads, "referrers "+subject)

	if r.failing["referrers"] {
		return nil, errRegistryDown
	}

	if r.referrers == nil {
		return nil, digest.ErrNotFound
	}

	return r.referrers, nil
}

// Blob serves a stored blob.
func (r *fakeRepository) Blob(_ context.Context, blob string, limit int64) ([]byte, error) {
	r.reads = append(r.reads, "blob "+blob)
	r.limits[blob] = limit

	if r.failing[blob] {
		return nil, errRegistryDown
	}

	content, ok := r.blobs[blob]
	if !ok {
		return nil, digest.ErrNotFound
	}

	return content, nil
}

// artifact describes a signature artifact to store in a fake repository.
type artifact struct {
	// annotations are the manifest's annotations.
	annotations map[string]string
	// artifactType is the manifest's artifact type.
	artifactType string
	// layerMediaType is the media type of the signature layer.
	layerMediaType string
	// content is the signature layer's content.
	content string
	// subject is the digest the manifest refers to.
	subject godigest.Digest
	// legacyForm stores the artifact type as the config's media type, as a
	// manifest written for a registry without the artifact type field does.
	legacyForm bool
}

// add stores an artifact's manifest and layer and returns the entry a
// referrers list has for it, with the manifest's artifact type and
// annotations.
func (r *fakeRepository) add(t *testing.T, a artifact) ocispec.Descriptor {
	t.Helper()

	layer := godigest.FromString(a.content)
	r.blobs[layer.String()] = []byte(a.content)

	manifest := ocispec.Manifest{
		MediaType:    ocispec.MediaTypeImageManifest,
		ArtifactType: a.artifactType,
		Config:       ocispec.DescriptorEmptyJSON,
		Layers: []ocispec.Descriptor{
			{MediaType: a.layerMediaType, Digest: layer, Size: int64(len(a.content))},
		},
		Subject:     &ocispec.Descriptor{MediaType: ocispec.MediaTypeImageIndex, Digest: a.subject},
		Annotations: a.annotations,

		SchemaVersion: 2,
	}

	if a.legacyForm {
		manifest.ArtifactType = ""
		manifest.Config.MediaType = a.artifactType
	}

	body, err := json.Marshal(manifest)
	require.NoError(t, err)

	manifestDigest := godigest.FromBytes(body)
	r.manifests[manifestDigest.String()] = body

	return ocispec.Descriptor{
		MediaType:    ocispec.MediaTypeImageManifest,
		Digest:       manifestDigest,
		Size:         int64(len(body)),
		ArtifactType: manifest.ArtifactType,
		Annotations:  manifest.Annotations,
	}
}

// bundle returns a Sigstore bundle artifact of the image that declares a
// predicate type. An empty predicate type declares none.
func bundle(content, predicateType string) artifact {
	annotations := map[string]string{}
	if predicateType != "" {
		annotations[predicateTypeAnnotation] = predicateType
	}

	return artifact{
		annotations:    annotations,
		artifactType:   bundleArtifactType,
		layerMediaType: bundleArtifactType,
		content:        content,
		subject:        imageDigest,
		legacyForm:     false,
	}
}

// newTestLookup returns a lookup for the image in a repository.
func newTestLookup(t *testing.T, repository *fakeRepository) *Lookup {
	t.Helper()

	lookup, err := NewLookup(repository, imageDigest.String())
	require.NoError(t, err)

	return lookup
}

// collect reads a sequence to its end and fails the test on an error.
func collect[T any](t *testing.T, sequence iter.Seq2[T, error]) []T {
	t.Helper()

	var values []T

	for value, err := range sequence {
		require.NoError(t, err)

		values = append(values, value)
	}

	return values
}

// failure reads a sequence to its end and returns the error that ended it.
func failure[T any](sequence iter.Seq2[T, error]) error {
	for _, err := range sequence {
		if err != nil {
			return err
		}
	}

	return nil
}

// stringsOf converts bundles to strings for comparison.
func stringsOf(bundles [][]byte) []string {
	result := make([]string, len(bundles))
	for i, bundle := range bundles {
		result[i] = string(bundle)
	}

	return result
}

// TestNewLookup_invalidDigest verifies that a subject that is no digest is
// refused.
func TestNewLookup_invalidDigest(t *testing.T) {
	t.Parallel()

	_, err := NewLookup(newFakeRepository(), "latest")
	require.ErrorIs(t, err, errInvalidSubject)
}

// TestLookup_Bundles verifies which bundles the referrers API yields for a
// predicate type. An entry that shows another artifact type or another
// predicate type is passed over without reading its manifest. An entry under
// the empty type is read, as Cosign lists some bundles that way.
func TestLookup_Bundles(t *testing.T) {
	t.Parallel()

	repository := newFakeRepository()

	otherImage := bundle("other image's signature", signPredicateType)
	otherImage.subject = otherDigest

	sbom := ocispec.Descriptor{
		MediaType:    ocispec.MediaTypeImageManifest,
		Digest:       godigest.FromString("sbom"),
		ArtifactType: "application/spdx+json",
	}
	missing := ocispec.Descriptor{
		MediaType:    ocispec.MediaTypeImageManifest,
		Digest:       godigest.FromString("deleted artifact"),
		ArtifactType: bundleArtifactType,
	}

	provenance := repository.add(t, bundle("provenance", slsaPredicateType))

	emptyType := repository.add(t, bundle("listed as empty", signPredicateType))
	emptyType.ArtifactType = ocispec.MediaTypeEmptyJSON
	emptyType.Annotations = nil

	// An entry without annotations leaves the predicate type to its manifest.
	unannotated := repository.add(t, bundle("unannotated provenance", slsaPredicateType))
	unannotated.Annotations = nil

	repository.referrers = []ocispec.Descriptor{
		repository.add(t, bundle("signature", signPredicateType)),
		emptyType,
		provenance,
		unannotated,
		repository.add(t, bundle("undeclared", "")),
		repository.add(t, otherImage),
		sbom,
		missing,
	}

	lookup := newTestLookup(t, repository)

	bundles := collect(t, lookup.Bundles(t.Context(), signPredicateType))
	assert.Equal(t, []string{"signature", "listed as empty", "undeclared"}, stringsOf(bundles))

	assert.NotContains(t, repository.reads, "manifest "+sbom.Digest.String())
	assert.NotContains(t, repository.reads, "manifest "+provenance.Digest.String())
	assert.Contains(t, repository.reads, "manifest "+unannotated.Digest.String())
	assert.NotContains(t, repository.reads, "blob "+godigest.FromString("unannotated provenance").String())

	// A second question about the same image reads only what is new to it.
	reads := len(repository.reads)

	bundles = collect(t, lookup.Bundles(t.Context(), signPredicateType))
	assert.Len(t, bundles, 3)
	assert.Len(t, repository.reads, reads)

	bundles = collect(t, lookup.Bundles(t.Context(), slsaPredicateType))
	assert.Equal(t, []string{"provenance", "unannotated provenance", "undeclared"}, stringsOf(bundles))
	assert.Equal(t, []string{
		"manifest " + provenance.Digest.String(),
		"blob " + godigest.FromString("provenance").String(),
		"blob " + godigest.FromString("unannotated provenance").String(),
	}, repository.reads[reads:])
}

// TestLookup_Bundles_stopsEarly verifies that a caller that stops at the
// first bundle leaves the other bundles and their manifests unread.
func TestLookup_Bundles_stopsEarly(t *testing.T) {
	t.Parallel()

	repository := newFakeRepository()

	first := repository.add(t, bundle("first", signPredicateType))
	second := repository.add(t, bundle("second", signPredicateType))
	repository.referrers = []ocispec.Descriptor{first, second}

	for content, err := range newTestLookup(t, repository).Bundles(t.Context(), signPredicateType) {
		require.NoError(t, err)
		assert.Equal(t, "first", string(content))

		break
	}

	assert.Equal(t, []string{
		"referrers " + imageDigest.String(),
		"manifest " + first.Digest.String(),
		"blob " + godigest.FromString("first").String(),
	}, repository.reads)
}

// TestLookup_Bundles_referrersTag verifies that a registry without the
// referrers API is read through the image's sha256-<hex> tag. Its index may
// omit the artifact types, and an entry with a platform is not a referrer.
func TestLookup_Bundles_referrersTag(t *testing.T) {
	t.Parallel()

	repository := newFakeRepository()

	signature := repository.add(t, bundle("signature", signPredicateType))
	signature.ArtifactType = ""
	signature.Annotations = nil

	platformImage := ocispec.Descriptor{
		MediaType: ocispec.MediaTypeImageManifest,
		Digest:    godigest.FromString("platform image"),
		Platform:  &ocispec.Platform{Architecture: "amd64", OS: "linux"},
	}

	index, err := json.Marshal(ocispec.Index{
		MediaType: ocispec.MediaTypeImageIndex,
		Manifests: []ocispec.Descriptor{platformImage, signature},
	})
	require.NoError(t, err)

	repository.manifests["sha256-"+imageDigest.Encoded()] = index

	bundles := collect(t, newTestLookup(t, repository).Bundles(t.Context(), signPredicateType))
	assert.Equal(t, []string{"signature"}, stringsOf(bundles))
	assert.NotContains(t, repository.reads, "manifest "+platformImage.Digest.String())
}

// TestLookup_Bundles_none verifies that an image without referrers or a
// referrers tag has no bundles, which is no error.
func TestLookup_Bundles_none(t *testing.T) {
	t.Parallel()

	repository := newFakeRepository()

	assert.Empty(t, collect(t, newTestLookup(t, repository).Bundles(t.Context(), signPredicateType)))
	assert.Equal(t, []string{
		"referrers " + imageDigest.String(),
		"manifest sha256-" + imageDigest.Encoded(),
	}, repository.reads)
}

// TestLookup_Bundles_registryFailure verifies that a read the registry fails
// is an error and never an empty result, since a missing signature and an
// unreadable one must not look alike. A failed listing is not tried again.
func TestLookup_Bundles_registryFailure(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		// fail returns the reference whose read fails.
		fail func(signature ocispec.Descriptor) string
		want error
	}{
		"referrers list": {
			fail: func(ocispec.Descriptor) string { return "referrers" },
			want: errListFailed,
		},
		"artifact manifest": {
			fail: func(signature ocispec.Descriptor) string { return signature.Digest.String() },
			want: errReadFailed,
		},
		"bundle layer": {
			fail: func(ocispec.Descriptor) string { return godigest.FromString("signature").String() },
			want: errReadFailed,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			repository := newFakeRepository()
			signature := repository.add(t, bundle("signature", signPredicateType))
			repository.referrers = []ocispec.Descriptor{signature}
			repository.failing[test.fail(signature)] = true

			lookup := newTestLookup(t, repository)

			err := failure(lookup.Bundles(t.Context(), signPredicateType))
			require.ErrorIs(t, err, test.want)
			require.ErrorIs(t, err, errRegistryDown)
		})
	}

	t.Run("listing runs once", func(t *testing.T) {
		t.Parallel()

		repository := newFakeRepository()
		repository.failing["referrers"] = true

		lookup := newTestLookup(t, repository)

		require.Error(t, failure(lookup.Bundles(t.Context(), signPredicateType)))
		require.Error(t, failure(lookup.Envelopes(t.Context())))
		assert.Len(t, repository.reads, 1)
	})
}

// TestLookup_Bundles_bounds verifies that a layer whose declared size is over
// the limit is skipped unread, that a layer is read with its declared size as
// the limit and that at most 64 referrers are considered.
func TestLookup_Bundles_bounds(t *testing.T) {
	t.Parallel()

	repository := newFakeRepository()

	oversized := bundle("oversized", signPredicateType)
	descriptor := repository.add(t, oversized)

	var manifest ocispec.Manifest

	require.NoError(t, json.Unmarshal(repository.manifests[descriptor.Digest.String()], &manifest))
	manifest.Layers[0].Size = maxBundleSize + 1

	body, err := json.Marshal(manifest)
	require.NoError(t, err)

	descriptor.Digest = godigest.FromBytes(body)
	repository.manifests[descriptor.Digest.String()] = body
	repository.referrers = []ocispec.Descriptor{descriptor}

	for i := range maxCandidates {
		repository.referrers = append(repository.referrers,
			repository.add(t, bundle(fmt.Sprintf("signature %d", i), signPredicateType)))
	}

	bundles := collect(t, newTestLookup(t, repository).Bundles(t.Context(), signPredicateType))
	assert.Len(t, bundles, maxCandidates-1)
	assert.NotContains(t, repository.reads, "blob "+godigest.FromString("oversized").String())
	assert.Equal(t, int64(len("signature 0")), repository.limits[godigest.FromString("signature 0").String()])
}

// TestLookup_Envelopes verifies that Notary Project signatures are found in
// both manifest forms and that Sigstore bundles are left out.
func TestLookup_Envelopes(t *testing.T) {
	t.Parallel()

	repository := newFakeRepository()

	notation := artifact{
		annotations:    nil,
		artifactType:   notationArtifactType,
		layerMediaType: joseMediaType,
		content:        "jws envelope",
		subject:        imageDigest,
		legacyForm:     false,
	}
	legacyForm := notation
	legacyForm.content = "cose envelope"
	legacyForm.layerMediaType = "application/cose"
	legacyForm.legacyForm = true

	repository.referrers = []ocispec.Descriptor{
		repository.add(t, notation),
		repository.add(t, bundle("signature", signPredicateType)),
		repository.add(t, legacyForm),
	}

	envelopes := collect(t, newTestLookup(t, repository).Envelopes(t.Context()))
	assert.Equal(t, []Envelope{
		{MediaType: joseMediaType, Content: []byte("jws envelope")},
		{MediaType: "application/cose", Content: []byte("cose envelope")},
	}, envelopes)
}

// TestLookup_Envelopes_stopsEarly verifies that a caller that stops at the
// first envelope leaves the other envelopes unread.
func TestLookup_Envelopes_stopsEarly(t *testing.T) {
	t.Parallel()

	repository := newFakeRepository()

	first := artifact{
		annotations:    nil,
		artifactType:   notationArtifactType,
		layerMediaType: joseMediaType,
		content:        "first envelope",
		subject:        imageDigest,
		legacyForm:     false,
	}
	second := first
	second.content = "second envelope"

	repository.referrers = []ocispec.Descriptor{repository.add(t, first), repository.add(t, second)}

	for envelope, err := range newTestLookup(t, repository).Envelopes(t.Context()) {
		require.NoError(t, err)
		assert.Equal(t, "first envelope", string(envelope.Content))

		break
	}

	assert.NotContains(t, repository.reads, "blob "+godigest.FromString("second envelope").String())
}

// TestLookup_LegacySignatures verifies that the signatures under the image's
// .sig tag are returned newest first with their annotations, that layers of
// another kind are skipped and that the tag is read once.
func TestLookup_LegacySignatures(t *testing.T) {
	t.Parallel()

	repository := newFakeRepository()

	layer := func(payload string, annotations map[string]string) ocispec.Descriptor {
		payloadDigest := godigest.FromString(payload)
		repository.blobs[payloadDigest.String()] = []byte(payload)

		return ocispec.Descriptor{
			MediaType:   simpleSigningMediaType,
			Digest:      payloadDigest,
			Size:        int64(len(payload)),
			Annotations: annotations,
		}
	}

	unsigned := layer("unsigned payload", nil)
	otherKind := layer("other payload", map[string]string{legacySignatureAnnotation: "c2ln"})
	otherKind.MediaType = "application/octet-stream"

	manifest := ocispec.Manifest{
		MediaType: ocispec.MediaTypeImageManifest,
		Config:    ocispec.DescriptorEmptyJSON,
		Layers: []ocispec.Descriptor{
			layer("older payload", map[string]string{legacySignatureAnnotation: "b2xkZXI="}),
			unsigned,
			otherKind,
			layer("newer payload", map[string]string{
				legacySignatureAnnotation:   "bmV3ZXI=",
				legacyCertificateAnnotation: "certificate",
				legacyBundleAnnotation:      "{}",
				legacyTimestampAnnotation:   "timestamp",
			}),
		},
	}

	body, err := json.Marshal(manifest)
	require.NoError(t, err)

	repository.manifests["sha256-"+imageDigest.Encoded()+".sig"] = body

	lookup := newTestLookup(t, repository)

	signatures := collect(t, lookup.LegacySignatures(t.Context()))
	assert.Equal(t, []LegacySignature{
		{
			Signature:   "bmV3ZXI=",
			Certificate: "certificate",
			Bundle:      "{}",
			Timestamp:   "timestamp",
			Payload:     []byte("newer payload"),
		},
		{Signature: "b2xkZXI=", Payload: []byte("older payload")},
	}, signatures)

	reads := len(repository.reads)

	assert.Len(t, collect(t, lookup.LegacySignatures(t.Context())), 2)
	assert.Len(t, repository.reads, reads)
}

// TestLookup_LegacySignatures_edges verifies that a missing .sig tag gives
// an empty result, that a failed read is an error and that only the 32 newest
// signatures are read.
func TestLookup_LegacySignatures_edges(t *testing.T) {
	t.Parallel()

	tag := "sha256-" + imageDigest.Encoded() + ".sig"

	t.Run("missing tag", func(t *testing.T) {
		t.Parallel()

		assert.Empty(t, collect(t, newTestLookup(t, newFakeRepository()).LegacySignatures(t.Context())))
	})

	t.Run("registry failure", func(t *testing.T) {
		t.Parallel()

		repository := newFakeRepository()
		repository.failing[tag] = true

		lookup := newTestLookup(t, repository)

		require.ErrorIs(t, failure(lookup.LegacySignatures(t.Context())), errReadFailed)
		require.ErrorIs(t, failure(lookup.LegacySignatures(t.Context())), errReadFailed)
		assert.Len(t, repository.reads, 1)
	})

	t.Run("newest 32", func(t *testing.T) {
		t.Parallel()

		repository := newFakeRepository()
		manifest := ocispec.Manifest{MediaType: ocispec.MediaTypeImageManifest, Config: ocispec.DescriptorEmptyJSON}

		for i := range maxLegacySignatures + 5 {
			payload := fmt.Sprintf("payload %d", i)
			payloadDigest := godigest.FromString(payload)
			repository.blobs[payloadDigest.String()] = []byte(payload)
			manifest.Layers = append(manifest.Layers, ocispec.Descriptor{
				MediaType:   simpleSigningMediaType,
				Digest:      payloadDigest,
				Size:        int64(len(payload)),
				Annotations: map[string]string{legacySignatureAnnotation: "c2ln"},
			})
		}

		body, err := json.Marshal(manifest)
		require.NoError(t, err)

		repository.manifests[tag] = body

		signatures := collect(t, newTestLookup(t, repository).LegacySignatures(t.Context()))
		require.Len(t, signatures, maxLegacySignatures)
		assert.Equal(t, "payload 36", string(signatures[0].Payload))
		assert.Equal(t, "payload 5", string(signatures[maxLegacySignatures-1].Payload))
	})
}

// TestLookup_LegacySignatures_missingPayloads verifies that payloads the
// registry lacks count toward the 32 reads, so a manifest of missing layers
// cannot extend the scan.
func TestLookup_LegacySignatures_missingPayloads(t *testing.T) {
	t.Parallel()

	repository := newFakeRepository()
	manifest := ocispec.Manifest{MediaType: ocispec.MediaTypeImageManifest, Config: ocispec.DescriptorEmptyJSON}

	for i := range maxLegacySignatures + 8 {
		manifest.Layers = append(manifest.Layers, ocispec.Descriptor{
			MediaType:   simpleSigningMediaType,
			Digest:      godigest.FromString(fmt.Sprintf("missing payload %d", i)),
			Size:        1,
			Annotations: map[string]string{legacySignatureAnnotation: "c2ln"},
		})
	}

	body, err := json.Marshal(manifest)
	require.NoError(t, err)

	repository.manifests["sha256-"+imageDigest.Encoded()+".sig"] = body

	assert.Empty(t, collect(t, newTestLookup(t, repository).LegacySignatures(t.Context())))
	assert.Len(t, repository.limits, maxLegacySignatures)
}

// TestLookup_LegacySignatures_payloads verifies that a caller that stops at
// the first signature leaves the older payloads unread, and that a payload
// whose read fails ends the signatures with that failure.
func TestLookup_LegacySignatures_payloads(t *testing.T) {
	t.Parallel()

	older := godigest.FromString("older payload")
	newer := godigest.FromString("newer payload")

	// stored returns a repository whose .sig tag has both signatures.
	stored := func(t *testing.T) *fakeRepository {
		t.Helper()

		repository := newFakeRepository()
		manifest := ocispec.Manifest{MediaType: ocispec.MediaTypeImageManifest, Config: ocispec.DescriptorEmptyJSON}

		for _, payload := range []string{"older payload", "newer payload"} {
			repository.blobs[godigest.FromString(payload).String()] = []byte(payload)
			manifest.Layers = append(manifest.Layers, ocispec.Descriptor{
				MediaType:   simpleSigningMediaType,
				Digest:      godigest.FromString(payload),
				Size:        int64(len(payload)),
				Annotations: map[string]string{legacySignatureAnnotation: "c2ln"},
			})
		}

		body, err := json.Marshal(manifest)
		require.NoError(t, err)

		repository.manifests["sha256-"+imageDigest.Encoded()+".sig"] = body

		return repository
	}

	t.Run("caller stops early", func(t *testing.T) {
		t.Parallel()

		repository := stored(t)

		for legacy, err := range newTestLookup(t, repository).LegacySignatures(t.Context()) {
			require.NoError(t, err)
			assert.Equal(t, "newer payload", string(legacy.Payload))

			break
		}

		assert.Contains(t, repository.reads, "blob "+newer.String())
		assert.NotContains(t, repository.reads, "blob "+older.String())
	})

	t.Run("payload read fails", func(t *testing.T) {
		t.Parallel()

		repository := stored(t)
		repository.failing[newer.String()] = true

		require.ErrorIs(t, failure(newTestLookup(t, repository).LegacySignatures(t.Context())), errRegistryDown)
		assert.NotContains(t, repository.reads, "blob "+older.String())
	})
}

// TestLookup_referrersTag verifies the tags of a digest longer than sha256.
// The referrers tag truncates the encoded part to 64 characters, and the
// legacy signature tag has all of it.
func TestLookup_referrersTag(t *testing.T) {
	t.Parallel()

	subject := godigest.SHA512.FromString("image")
	repository := newFakeRepository()

	lookup, err := NewLookup(repository, subject.String())
	require.NoError(t, err)

	assert.Empty(t, collect(t, lookup.Bundles(t.Context(), signPredicateType)))
	assert.Empty(t, collect(t, lookup.LegacySignatures(t.Context())))
	assert.Equal(t, []string{
		"referrers " + subject.String(),
		"manifest sha512-" + subject.Encoded()[:64],
		"manifest sha512-" + subject.Encoded() + ".sig",
	}, repository.reads)
}

// TestLookup_referrersTag_notAList verifies that content under the referrers
// tag that is no image index means no referrers, so the legacy signatures are
// still read, while a failed read of the tag stays an error.
func TestLookup_referrersTag_notAList(t *testing.T) {
	t.Parallel()

	tag := "sha256-" + imageDigest.Encoded()

	for name, content := range map[string]string{
		"manifests is no list": `{"schemaVersion":2,"manifests":"none"}`,
		"not JSON":             "<html></html>",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			repository := newFakeRepository()
			repository.manifests[tag] = []byte(content)

			lookup := newTestLookup(t, repository)

			assert.Empty(t, collect(t, lookup.Bundles(t.Context(), signPredicateType)))
			assert.Empty(t, collect(t, lookup.LegacySignatures(t.Context())))
			assert.Contains(t, repository.reads, "manifest "+tag+".sig")
		})
	}

	repository := newFakeRepository()
	repository.failing[tag] = true

	require.ErrorIs(t, failure(newTestLookup(t, repository).Bundles(t.Context(), signPredicateType)), errListFailed)
}

// TestLookup_blob verifies what a lookup keeps of the layers it reads. A kept
// layer is not returned under a limit it exceeds, and a layer that does not
// fit the 32 MiB a lookup keeps is read again.
func TestLookup_blob(t *testing.T) {
	t.Parallel()

	const content = "signature layer"

	layerDigest := godigest.FromString(content)
	layer := &ocispec.Descriptor{Digest: layerDigest}

	t.Run("kept layer over a smaller limit", func(t *testing.T) {
		t.Parallel()

		repository := newFakeRepository()
		repository.blobs[layerDigest.String()] = []byte(content)

		lookup := newTestLookup(t, repository)

		got, err := lookup.blob(t.Context(), layer, int64(len(content)))
		require.NoError(t, err)
		assert.Equal(t, content, string(got))

		got, err = lookup.blob(t.Context(), layer, int64(len(content))-1)
		require.NoError(t, err)
		assert.Nil(t, got)

		got, err = lookup.blob(t.Context(), layer, int64(len(content)))
		require.NoError(t, err)
		assert.Equal(t, content, string(got))
		assert.Len(t, repository.reads, 1)
	})

	t.Run("layer that does not fit", func(t *testing.T) {
		t.Parallel()

		repository := newFakeRepository()
		repository.blobs[layerDigest.String()] = []byte(content)

		lookup := newTestLookup(t, repository)
		lookup.kept = maxKept - int64(len(content)) + 1

		for range 2 {
			got, err := lookup.blob(t.Context(), layer, 1<<10)
			require.NoError(t, err)
			assert.Equal(t, content, string(got))
		}

		assert.Len(t, repository.reads, 2)

		lookup.kept--

		for range 2 {
			_, err := lookup.blob(t.Context(), layer, 1<<10)
			require.NoError(t, err)
		}

		assert.Len(t, repository.reads, 3)
		assert.Equal(t, int64(maxKept), lookup.kept)
	})
}
