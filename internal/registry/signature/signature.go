package signature

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"strings"

	godigest "github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"

	"github.com/nicholas-fedor/watchtower/internal/registry/digest"
)

// Reader reads the repository that stores an image's signatures.
//
// Each method returns [digest.ErrNotFound] when the registry has nothing for
// the reference. A [digest.Repository] is a Reader.
type Reader interface {
	// Manifest returns the bytes of the manifest a tag or digest names.
	Manifest(ctx context.Context, reference string) ([]byte, error)
	// Referrers lists the manifests whose subject is a digest.
	Referrers(ctx context.Context, subject string) ([]ocispec.Descriptor, error)
	// Blob returns the blob a digest names, of at most limit bytes.
	Blob(ctx context.Context, blob string, limit int64) ([]byte, error)
}

// Lookup finds the signatures stored for one image digest.
//
// Each of its sequences reads the registry one signature at a time, so a
// caller that stops at the first valid signature leaves the rest unread. The
// lookup keeps what it read, which answers a repeated question without
// another request. A Lookup is not safe for concurrent use.
type Lookup struct {
	// reader reads the repository that stores the signatures.
	reader Reader
	// referrersErr is the failure of the referrers listing, or nil.
	referrersErr error
	// legacyErr is the failure of the read of the legacy signature tag, or nil.
	legacyErr error
	// manifests holds the referring manifests read so far by digest. A nil
	// manifest is not a signature of the image.
	manifests map[godigest.Digest]*ocispec.Manifest
	// blobs holds layers read so far by digest, up to 32 MiB in all. A layer
	// that does not fit is read again when it is asked for again.
	blobs map[godigest.Digest][]byte
	// subject is the digest of the image's manifest or index.
	subject godigest.Digest
	// referrers lists the manifests that may be signatures of the image, once
	// listed is true.
	referrers []ocispec.Descriptor
	// legacy lists the layers under the legacy signature tag, once legacyRead
	// is true.
	legacy []ocispec.Descriptor
	// kept is the size of the layers in blobs, in bytes.
	kept int64
	// listed reports that the referrers listing ran.
	listed bool
	// legacyRead reports that the read of the legacy signature tag ran.
	legacyRead bool
}

// LegacySignature is a signature Cosign stored as a layer of the manifest
// under the image's sha256-<hex>.sig tag.
type LegacySignature struct {
	// Signature is the base64 signature over the payload.
	Signature string
	// Certificate is the signing certificate in PEM form, or empty for a key
	// signature.
	Certificate string
	// Bundle is the transparency log entry in the JSON form Cosign writes, or
	// empty.
	Bundle string
	// Timestamp is the RFC 3161 timestamp in the JSON form Cosign writes, or
	// empty.
	Timestamp string
	// Payload is the signed simple signing document, which contains the
	// image's digest.
	Payload []byte
}

// Envelope is a Notary Project signature envelope.
type Envelope struct {
	// MediaType is the envelope's format, application/jose+json or
	// application/cose.
	MediaType string
	// Content is the envelope's bytes.
	Content []byte
}

// kind is what an artifact type says about a referring manifest.
type kind int

// The kinds of referring manifests.
const (
	// kindUnknown is a missing type or the empty type
	// application/vnd.oci.empty.v1+json, under which Cosign lists some
	// bundles. Only the manifest itself shows what such an entry is.
	kindUnknown kind = iota
	// kindOther is an artifact that is not a signature.
	kindOther
	// kindBundle is a Sigstore bundle.
	kindBundle
	// kindEnvelope is a Notary Project signature.
	kindEnvelope
)

// Media types and annotations of stored signatures.
const (
	// bundleArtifactPrefix starts the artifact type of every Sigstore bundle
	// version, such as application/vnd.dev.sigstore.bundle.v0.3+json.
	bundleArtifactPrefix = "application/vnd.dev.sigstore.bundle."
	// notationArtifactType is the artifact type of a Notary Project signature.
	notationArtifactType = "application/vnd.cncf.notary.signature"
	// simpleSigningMediaType is the media type of a legacy signature's payload.
	simpleSigningMediaType = "application/vnd.dev.cosign.simplesigning.v1+json"
	// predicateTypeAnnotation names the predicate type of the statement a
	// bundle signs.
	predicateTypeAnnotation = "dev.sigstore.bundle.predicateType"
	// The annotations of a legacy signature's layer.
	legacySignatureAnnotation   = "dev.cosignproject.cosign/signature"
	legacyCertificateAnnotation = "dev.sigstore.cosign/certificate"
	legacyBundleAnnotation      = "dev.sigstore.cosign/bundle"
	legacyTimestampAnnotation   = "dev.sigstore.cosign/rfc3161timestamp"
)

// Bounds on what one lookup reads.
const (
	// maxBundleSize is the largest Sigstore bundle read, 10 MiB. An
	// attestation's bundle contains its whole statement.
	maxBundleSize = 10 << 20
	// maxEnvelopeSize is the largest Notary Project envelope or legacy payload
	// read, 1 MiB.
	maxEnvelopeSize = 1 << 20
	// maxKept is the most layer bytes one lookup keeps for later questions,
	// 32 MiB.
	maxKept = 32 << 20
	// maxCandidates is the most referring manifests considered for one image.
	maxCandidates = 64
	// maxTagAlgorithm and maxTagEncoded are the lengths the referrers tag
	// truncates a digest's algorithm and encoded part to.
	maxTagAlgorithm = 32
	maxTagEncoded   = 64
	// maxLegacySignatures is the most legacy signatures read for one image.
	maxLegacySignatures = 32
)

// Errors for signature lookups.
var (
	// errInvalidSubject indicates an image digest that cannot be parsed.
	errInvalidSubject = errors.New("invalid image digest")
	// errListFailed indicates that the artifacts that refer to an image could
	// not be listed.
	errListFailed = errors.New("failed to list signature artifacts")
	// errReadFailed indicates that a stored signature could not be read.
	errReadFailed = errors.New("failed to read signature")
)

// NewLookup returns a lookup for the signatures of one image digest.
//
// Parameters:
//   - reader: Reads the repository that stores the signatures.
//   - subject: Digest of the image's manifest or index.
//
// Returns:
//   - *Lookup: The lookup.
//   - error: Non-nil if the digest cannot be parsed.
func NewLookup(reader Reader, subject string) (*Lookup, error) {
	parsed, err := godigest.Parse(subject)
	if err != nil {
		return nil, fmt.Errorf("%w: %q: %w", errInvalidSubject, subject, err)
	}

	return &Lookup{
		reader:       reader,
		referrersErr: nil,
		legacyErr:    nil,
		manifests:    map[godigest.Digest]*ocispec.Manifest{},
		blobs:        map[godigest.Digest][]byte{},
		subject:      parsed,
		referrers:    nil,
		legacy:       nil,
		kept:         0,
		listed:       false,
		legacyRead:   false,
	}, nil
}

// Bundles returns the Sigstore bundles stored for the image whose signed
// statement has a predicate type.
//
// A bundle that does not declare its predicate type is returned for every
// predicate type, so the caller must check the verified statement.
//
// Parameters:
//   - ctx: Context for cancellation and timeout control.
//   - predicateType: Predicate type of the wanted statements.
//
// Returns:
//   - iter.Seq2[[]byte, error]: The bundles in JSON form. A registry read that
//     fails ends the sequence with its error.
func (l *Lookup) Bundles(ctx context.Context, predicateType string) iter.Seq2[[]byte, error] {
	return func(yield func([]byte, error) bool) {
		for artifact, err := range l.artifacts(ctx, kindBundle, predicateType) {
			var content []byte

			if err == nil {
				content, err = l.blob(ctx, &artifact.Layers[0], maxBundleSize)
			}

			if err != nil {
				yield(nil, err)

				return
			}

			if content != nil && !yield(content, nil) {
				return
			}
		}
	}
}

// Envelopes returns the Notary Project signature envelopes stored for the
// image.
//
// Parameters:
//   - ctx: Context for cancellation and timeout control.
//
// Returns:
//   - iter.Seq2[Envelope, error]: The envelopes. A registry read that fails
//     ends the sequence with its error.
func (l *Lookup) Envelopes(ctx context.Context) iter.Seq2[Envelope, error] {
	return func(yield func(Envelope, error) bool) {
		for artifact, err := range l.artifacts(ctx, kindEnvelope, "") {
			var content []byte

			if err == nil {
				content, err = l.blob(ctx, &artifact.Layers[0], maxEnvelopeSize)
			}

			if err != nil {
				yield(Envelope{MediaType: "", Content: nil}, err)

				return
			}

			if content != nil && !yield(Envelope{MediaType: artifact.Layers[0].MediaType, Content: content}, nil) {
				return
			}
		}
	}
}

// LegacySignatures returns the signatures stored under the image's
// sha256-<hex>.sig tag, newest first.
//
// At most the 32 newest signatures are read, whether or not the registry
// still has their payloads.
//
// Parameters:
//   - ctx: Context for cancellation and timeout control.
//
// Returns:
//   - iter.Seq2[LegacySignature, error]: The signatures. A registry read that
//     fails ends the sequence with its error.
func (l *Lookup) LegacySignatures(ctx context.Context) iter.Seq2[LegacySignature, error] {
	return func(yield func(LegacySignature, error) bool) {
		var none LegacySignature

		layers, err := l.legacyLayers(ctx)
		if err != nil {
			yield(none, err)

			return
		}

		read := 0

		// Cosign appends each new signature, so the newest layers are the last.
		for i := len(layers) - 1; i >= 0 && read < maxLegacySignatures; i-- {
			layer := &layers[i]
			if layer.MediaType != simpleSigningMediaType || layer.Annotations[legacySignatureAnnotation] == "" {
				continue
			}

			// A payload the registry lacks counts too, which bounds the reads
			// a manifest of missing layers can cause.
			read++

			payload, err := l.blob(ctx, layer, maxEnvelopeSize)
			if err != nil {
				yield(none, err)

				return
			}

			if payload == nil {
				continue
			}

			if !yield(LegacySignature{
				Signature:   layer.Annotations[legacySignatureAnnotation],
				Certificate: layer.Annotations[legacyCertificateAnnotation],
				Bundle:      layer.Annotations[legacyBundleAnnotation],
				Timestamp:   layer.Annotations[legacyTimestampAnnotation],
				Payload:     payload,
			}, nil) {
				return
			}
		}
	}
}

// artifacts returns the manifests of the image's signature artifacts of one
// kind.
//
// An entry of the referrers list that shows another kind or another predicate
// type is passed over without a read. Any other entry's manifest is read and
// decides.
//
// Parameters:
//   - ctx: Context for cancellation and timeout control.
//   - want: The kind of signature artifact, a bundle or an envelope.
//   - predicateType: Predicate type a bundle must not contradict, or empty.
//
// Returns:
//   - iter.Seq2[*ocispec.Manifest, error]: The manifests. A registry read that
//     fails ends the sequence with its error.
func (l *Lookup) artifacts(ctx context.Context, want kind, predicateType string) iter.Seq2[*ocispec.Manifest, error] {
	return func(yield func(*ocispec.Manifest, error) bool) {
		referrers, err := l.list(ctx)
		if err != nil {
			yield(nil, err)

			return
		}

		for i := range referrers {
			referrer := &referrers[i]

			listed := kindOf(referrer.ArtifactType)
			if (listed != kindUnknown && listed != want) || declaresOther(referrer.Annotations, predicateType) {
				continue
			}

			manifest, err := l.manifest(ctx, referrer.Digest)
			if err != nil {
				yield(nil, err)

				return
			}

			if manifest == nil || kindOf(artifactType(manifest)) != want ||
				declaresOther(manifest.Annotations, predicateType) {
				continue
			}

			if !yield(manifest, nil) {
				return
			}
		}
	}
}

// list returns the entries of the image's referrers list that may be
// signatures.
//
// The registry's referrers API serves the list. A registry without that API
// stores it as an image index under the image's sha256-<hex> tag instead. The
// listing runs once and keeps at most 64 entries.
//
// Parameters:
//   - ctx: Context for cancellation and timeout control.
//
// Returns:
//   - []ocispec.Descriptor: The entries, without those of another artifact
//     type.
//   - error: Non-nil if the registry cannot be read.
func (l *Lookup) list(ctx context.Context) ([]ocispec.Descriptor, error) {
	if l.listed {
		return l.referrers, l.referrersErr
	}

	l.listed = true

	referrers, err := l.reader.Referrers(ctx, l.subject.String())
	if errors.Is(err, digest.ErrNotFound) {
		referrers, err = l.taggedReferrers(ctx)
	}

	if err != nil {
		l.referrersErr = fmt.Errorf("%w: %w", errListFailed, err)

		return nil, l.referrersErr
	}

	for i := range referrers {
		if len(l.referrers) == maxCandidates {
			break
		}

		if kindOf(referrers[i].ArtifactType) != kindOther {
			l.referrers = append(l.referrers, referrers[i])
		}
	}

	return l.referrers, nil
}

// taggedReferrers reads the referrers list stored under the image's referrers
// tag.
//
// The tag is the digest's algorithm and encoded part joined by a dash, each
// truncated as the OCI distribution specification sets out, such as
// sha256-<hex>. Whatever else has the tag is not a referrers list. That covers
// content that is no image index, and the entries of an index of platform
// images, which have a platform.
//
// Parameters:
//   - ctx: Context for cancellation and timeout control.
//
// Returns:
//   - []ocispec.Descriptor: The listed manifests. Empty when the tag is
//     missing or is not a referrers list.
//   - error: Non-nil if the registry cannot be read.
func (l *Lookup) taggedReferrers(ctx context.Context) ([]ocispec.Descriptor, error) {
	algorithm, encoded := l.subject.Algorithm().String(), l.subject.Encoded()
	tag := algorithm[:min(len(algorithm), maxTagAlgorithm)] + "-" + encoded[:min(len(encoded), maxTagEncoded)]

	body, err := l.reader.Manifest(ctx, tag)
	if errors.Is(err, digest.ErrNotFound) {
		return nil, nil
	}

	if err != nil {
		return nil, err //nolint:wrapcheck // The caller names the listing.
	}

	var index ocispec.Index

	if json.Unmarshal(body, &index) != nil {
		return nil, nil //nolint:nilerr // Content that is no image index is no referrers list.
	}

	referrers := make([]ocispec.Descriptor, 0, len(index.Manifests))

	for i := range index.Manifests {
		if index.Manifests[i].Platform == nil {
			referrers = append(referrers, index.Manifests[i])
		}
	}

	return referrers, nil
}

// manifest reads a referring manifest once.
//
// Parameters:
//   - ctx: Context for cancellation and timeout control.
//   - referrer: Digest of the referring manifest.
//
// Returns:
//   - *ocispec.Manifest: The manifest when its subject is the image and it has
//     a layer. Nil otherwise, including for a manifest the registry lacks.
//   - error: Non-nil if the registry cannot be read.
func (l *Lookup) manifest(ctx context.Context, referrer godigest.Digest) (*ocispec.Manifest, error) {
	if manifest, ok := l.manifests[referrer]; ok {
		return manifest, nil
	}

	body, err := l.reader.Manifest(ctx, referrer.String())
	if err != nil && !errors.Is(err, digest.ErrNotFound) {
		return nil, fmt.Errorf("%w: %w", errReadFailed, err)
	}

	var manifest *ocispec.Manifest

	if err == nil {
		var parsed ocispec.Manifest

		// Only a manifest of a signature of the image is kept.
		if json.Unmarshal(body, &parsed) == nil && parsed.Subject != nil &&
			parsed.Subject.Digest == l.subject && len(parsed.Layers) > 0 {
			manifest = &parsed
		}
	}

	l.manifests[referrer] = manifest

	return manifest, nil
}

// legacyLayers reads the layers of the manifest under the image's
// sha256-<hex>.sig tag once.
//
// Parameters:
//   - ctx: Context for cancellation and timeout control.
//
// Returns:
//   - []ocispec.Descriptor: The layers. Empty when the tag is missing.
//   - error: Non-nil if the registry cannot be read.
func (l *Lookup) legacyLayers(ctx context.Context) ([]ocispec.Descriptor, error) {
	if l.legacyRead {
		return l.legacy, l.legacyErr
	}

	l.legacyRead = true

	body, err := l.reader.Manifest(ctx, l.subject.Algorithm().String()+"-"+l.subject.Encoded()+".sig")
	if errors.Is(err, digest.ErrNotFound) {
		return nil, nil
	}

	var manifest ocispec.Manifest

	if err == nil {
		err = json.Unmarshal(body, &manifest)
	}

	if err != nil {
		l.legacyErr = fmt.Errorf("%w: legacy signature manifest: %w", errReadFailed, err)

		return nil, l.legacyErr
	}

	l.legacy = manifest.Layers

	return l.legacy, nil
}

// blob reads a layer, or returns the one kept from an earlier read.
//
// Parameters:
//   - ctx: Context for cancellation and timeout control.
//   - layer: Descriptor of the layer.
//   - limit: Largest layer returned in bytes.
//
// Returns:
//   - []byte: The layer's bytes, or nil when the layer is missing or over the
//     limit.
//   - error: Non-nil if the registry cannot be read.
func (l *Lookup) blob(ctx context.Context, layer *ocispec.Descriptor, limit int64) ([]byte, error) {
	if layer.Size > limit {
		return nil, nil
	}

	// A declared size is the most the layer can be.
	if layer.Size > 0 {
		limit = layer.Size
	}

	// A kept layer was read under another question's limit.
	if content, ok := l.blobs[layer.Digest]; ok {
		if int64(len(content)) > limit {
			return nil, nil
		}

		return content, nil
	}

	content, err := l.reader.Blob(ctx, layer.Digest.String(), limit)
	if errors.Is(err, digest.ErrNotFound) {
		return nil, nil
	}

	if err != nil {
		return nil, fmt.Errorf("%w: %w", errReadFailed, err)
	}

	if l.kept+int64(len(content)) <= maxKept {
		l.blobs[layer.Digest] = content
		l.kept += int64(len(content))
	}

	return content, nil
}

// kindOf returns what an artifact type says about a referring manifest.
//
// Parameters:
//   - artifactType: The artifact type, or empty.
//
// Returns:
//   - kind: The kind.
func kindOf(artifactType string) kind {
	switch {
	case artifactType == "" || artifactType == ocispec.MediaTypeEmptyJSON:
		return kindUnknown
	case strings.HasPrefix(artifactType, bundleArtifactPrefix):
		return kindBundle
	case artifactType == notationArtifactType:
		return kindEnvelope
	default:
		return kindOther
	}
}

// artifactType returns the artifact type of a manifest.
//
// A manifest for a registry that predates the artifactType field gives its
// type as the media type of its config.
//
// Parameters:
//   - manifest: The manifest.
//
// Returns:
//   - string: The artifact type.
func artifactType(manifest *ocispec.Manifest) string {
	if manifest.ArtifactType != "" {
		return manifest.ArtifactType
	}

	return manifest.Config.MediaType
}

// declaresOther reports whether annotations declare another predicate type
// than the wanted one.
//
// Parameters:
//   - annotations: Annotations of a referrers list entry or of a manifest.
//   - predicateType: The wanted predicate type, or empty for any.
//
// Returns:
//   - bool: True when a predicate type is declared and differs.
func declaresOther(annotations map[string]string, predicateType string) bool {
	declared := annotations[predicateTypeAnnotation]

	return predicateType != "" && declared != "" && declared != predicateType
}
