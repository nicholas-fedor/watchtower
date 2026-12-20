package trust

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"os"
	"regexp"
	"sync"
	"time"

	"github.com/sigstore/sigstore-go/pkg/bundle"
	"github.com/sigstore/sigstore-go/pkg/fulcio/certificate"
	"github.com/sigstore/sigstore-go/pkg/root"
	"github.com/sigstore/sigstore-go/pkg/tuf"
	"github.com/sigstore/sigstore-go/pkg/verify"
	"github.com/sigstore/sigstore/pkg/cryptoutils"
	"github.com/sigstore/sigstore/pkg/signature/payload"
	"github.com/theupdateframework/go-tuf/v2/metadata/fetcher"

	godigest "github.com/opencontainers/go-digest"
	protobundle "github.com/sigstore/protobuf-specs/gen/pb-go/bundle/v1"
	protocommon "github.com/sigstore/protobuf-specs/gen/pb-go/common/v1"
	protorekor "github.com/sigstore/protobuf-specs/gen/pb-go/rekor/v1"
	sigstoreSignature "github.com/sigstore/sigstore/pkg/signature"

	"github.com/nicholas-fedor/watchtower/internal/meta"
	"github.com/nicholas-fedor/watchtower/internal/registry/signature"
)

// trustRoots resolves the Sigstore trust roots that authorities verify
// against.
type trustRoots struct {
	// named holds the trust roots the policy file defines by name. A file of
	// several trusted roots gives several members, each a Sigstore instance
	// of its own.
	named map[string][]root.TrustedMaterial
	// public is the trust root of the public Sigstore instance.
	public *publicRoot
}

// publicRoot is the trust root of the public Sigstore instance.
//
// It is fetched on first use and again once it is a day old, since the
// instance rotates its keys. A failed fetch is tried again after 5 minutes,
// and a trust root fetched earlier stays in use until a fetch succeeds.
type publicRoot struct {
	// fetched is when the material was fetched.
	fetched time.Time
	// attempted is when the last fetch ended, whatever its outcome.
	attempted time.Time
	// material is the last trust root fetched, or nil.
	material root.TrustedMaterial
	// err is the failure of the last fetch, or nil.
	err error
	// fetch downloads the trust root.
	fetch func() (root.TrustedMaterial, error)
	// running is closed when the fetch under way ends. It is nil while none
	// runs.
	running chan struct{}
	// mu guards every other field but fetch.
	mu sync.Mutex
}

// sigstoreVerifier checks Sigstore signatures against a public key or a
// certificate identity.
type sigstoreVerifier struct {
	// key is the trusted public key, or nil for a certificate identity.
	key root.TrustedMaterial
	// identity is the trusted certificate identity, or nil for a key.
	identity *verify.CertificateIdentity
	// root returns the members of the trust root to verify against. It is nil
	// for a key whose signatures are accepted without a transparency log
	// entry.
	root func(ctx context.Context) ([]root.TrustedMaterial, error)
}

// attempts counts the stored signatures that failed one signer's check.
type attempts struct {
	// first is the first failure, or nil.
	first error
	// failed is how many signatures failed.
	failed int
}

// legacyLogEntry is the transparency log entry Cosign stored with a legacy
// signature.
type legacyLogEntry struct {
	// SignedEntryTimestamp is the log's signature over the entry.
	SignedEntryTimestamp []byte `json:"SignedEntryTimestamp"`
	// Payload is the entry.
	Payload struct {
		// LogID is the log's key ID in hex.
		LogID string `json:"logID"`
		// Body is the canonicalized entry.
		Body []byte `json:"body"`
		// IntegratedTime is when the log added the entry, in Unix seconds.
		IntegratedTime int64 `json:"integratedTime"`
		// LogIndex is the entry's index in the log.
		LogIndex int64 `json:"logIndex"`
	} `json:"Payload"`
}

// legacyTimestamp is the RFC 3161 timestamp Cosign stored with a legacy
// signature.
type legacyTimestamp struct {
	// SignedRFC3161Timestamp is the timestamp response in DER form.
	SignedRFC3161Timestamp []byte `json:"SignedRFC3161Timestamp"`
}

const (
	// cosignSignPredicateType is the predicate type of the statement Cosign
	// signs as an image's signature.
	cosignSignPredicateType = "https://sigstore.dev/cosign/sign/v1"
	// publicRootMaxAge is how long a fetched public trust root is used before
	// it is fetched again.
	publicRootMaxAge = 24 * time.Hour
	// publicRootRetry is how long after a fetch the next one waits.
	publicRootRetry = 5 * time.Minute
	// publicRootTimeout bounds each request of a public trust root fetch.
	publicRootTimeout = 30 * time.Second
)

// Errors for Sigstore verification.
var (
	// errWrongStatement indicates a valid bundle that signs another kind of
	// statement than the one asked for.
	errWrongStatement = errors.New("signed statement has another predicate type")
	// errWrongImage indicates a valid legacy signature of another image.
	errWrongImage = errors.New("signature is for another image")
	// errInvalidLegacySignature indicates a legacy signature that cannot be
	// read.
	errInvalidLegacySignature = errors.New("invalid legacy signature")
	// errTrustRoot indicates a trust root that cannot be used.
	errTrustRoot = errors.New("trust root unavailable")
	// errNoTimeSource indicates a trust root with neither a transparency log
	// nor a timestamp authority, which cannot date a signature.
	errNoTimeSource = errors.New("trust root has neither a transparency log nor a timestamp authority")
	// errNoTransparencyLog indicates a trust root without the transparency
	// log that a key's signatures must be in.
	errNoTransparencyLog = errors.New("trust root has no transparency log, which a key requires unless transparencyLog is off")
)

// loadTrustRoots reads the trust root files a policy file names.
//
// Parameters:
//   - paths: Trust root file paths by name.
//
// Returns:
//   - *trustRoots: The trust roots from the files and the public one.
//   - error: Non-nil if a file cannot be read or is not a trusted root.
func loadTrustRoots(paths map[string]string) (*trustRoots, error) {
	roots := &trustRoots{
		named: make(map[string][]root.TrustedMaterial, len(paths)),
		public: &publicRoot{
			fetched:   time.Time{},
			attempted: time.Time{},
			material:  nil,
			err:       nil,
			fetch:     fetchPublicRoot,
			running:   nil,
			mu:        sync.Mutex{},
		},
	}

	for name, path := range paths {
		content, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("%w: trust root %s: %w", errInvalidPolicy, name, err)
		}

		members, err := parseTrustRoot(content)
		if err != nil {
			return nil, fmt.Errorf("%w: trust root %s: %w", errInvalidPolicy, name, err)
		}

		roots.named[name] = members
	}

	return roots, nil
}

// get returns the public trust root, fetching it when a fetch is due.
//
// One fetch runs at a time, apart from its callers. A caller gets the trust
// root of an earlier fetch at once when there is one, and otherwise waits for
// the fetch to end or for its own context.
//
// Parameters:
//   - ctx: Context that ends the caller's wait.
//
// Returns:
//   - root.TrustedMaterial: The trust root.
//   - error: Non-nil if no trust root was ever fetched and the last fetch
//     failed, or if the context ended first.
func (p *publicRoot) get(ctx context.Context) (root.TrustedMaterial, error) {
	p.mu.Lock()

	// A fetch is due when no trust root was fetched or the last one is a day
	// old, unless a fetch ended within the last 5 minutes.
	stale := p.material == nil || time.Since(p.fetched) >= publicRootMaxAge
	if stale && p.running == nil && (p.attempted.IsZero() || time.Since(p.attempted) >= publicRootRetry) {
		p.running = make(chan struct{})

		go p.refresh(p.running)
	}

	material, err, running := p.material, p.err, p.running

	p.mu.Unlock()

	if material != nil {
		return material, nil
	}

	if running == nil {
		return nil, err
	}

	select {
	case <-running:
	case <-ctx.Done():
		return nil, fmt.Errorf("%w: %w", errTrustRoot, ctx.Err())
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	return p.material, p.err
}

// refresh fetches the public trust root and records the outcome.
//
// Parameters:
//   - done: Closed when the outcome is recorded.
func (p *publicRoot) refresh(done chan struct{}) {
	fetched, err := p.fetch()

	p.mu.Lock()
	defer p.mu.Unlock()

	p.attempted = time.Now()
	p.running = nil

	if err != nil {
		p.err = fmt.Errorf("%w: %w", errTrustRoot, err)
	} else {
		p.material, p.fetched, p.err = fetched, p.attempted, nil
	}

	close(done)
}

// newSigstoreVerifier validates an authority of the policy file and returns
// its verifier.
//
// Parameters:
//   - entry: The authority as written.
//   - roots: The policy's trust roots.
//
// Returns:
//   - *sigstoreVerifier: The verifier.
//   - error: Non-nil if the authority is invalid.
func newSigstoreVerifier(entry *authorityFile, roots *trustRoots) (*sigstoreVerifier, error) {
	checker := &sigstoreVerifier{
		key:      nil,
		identity: nil,
		root: func(ctx context.Context) ([]root.TrustedMaterial, error) {
			public, err := roots.public.get(ctx)
			if err != nil {
				return nil, err
			}

			return []root.TrustedMaterial{public}, nil
		},
	}

	members, named := roots.named[entry.TrustRoot]

	switch {
	case entry.TrustRoot == "":
	case named:
		checker.root = func(context.Context) ([]root.TrustedMaterial, error) { return members, nil }
	default:
		return nil, fmt.Errorf("%w: trustRoot %q is not defined under trustRoots", errInvalidPolicy, entry.TrustRoot)
	}

	var err error

	switch {
	case entry.Key != nil && entry.Keyless != nil:
		return nil, fmt.Errorf("%w: both key and keyless are set", errInvalidPolicy)
	case entry.Key != nil:
		checker.key, err = loadKey(entry.Key)
		if err != nil {
			return nil, err
		}

		if entry.TransparencyLog != nil && !*entry.TransparencyLog {
			if named {
				return nil, fmt.Errorf(
					"%w: trustRoot has no effect on a key with transparencyLog off",
					errInvalidPolicy,
				)
			}

			checker.root = nil
		}
	case entry.Keyless != nil:
		if entry.TransparencyLog != nil {
			return nil, fmt.Errorf(
				"%w: transparencyLog applies to a key. A keyless signature follows its trust root",
				errInvalidPolicy,
			)
		}

		checker.identity, err = newCertificateIdentity(entry.Keyless)
		if err != nil {
			return nil, err
		}
	default:
		return nil, fmt.Errorf("%w: neither key nor keyless is set", errInvalidPolicy)
	}

	// A trust root from a file is known now, so one that cannot serve the
	// authority is a mistake in the policy.
	if named && checker.root != nil {
		_, err = checker.checkersFor(members)
		if err != nil {
			return nil, fmt.Errorf("%w: trustRoot %q: %w", errInvalidPolicy, entry.TrustRoot, err)
		}
	}

	return checker, nil
}

// signature returns nil when the image has a valid signature by the signer.
//
// It checks the Sigstore bundles first and then the signatures Cosign stored
// under a tag, and reads no further once one is valid.
//
// Parameters:
//   - ctx: Context for the registry reads.
//   - image: Digest of the image.
//   - signatures: The image's stored signatures.
//
// Returns:
//   - error: Nil when one stored signature is valid.
func (v *sigstoreVerifier) signature(ctx context.Context, image godigest.Digest, signatures Signatures) error {
	// The trust root comes first, so that one that is unavailable costs no
	// registry read.
	checkers, err := v.checkers(ctx)
	if err != nil {
		return err
	}

	var tried attempts

	valid, err := v.anyBundle(ctx, checkers, image, cosignSignPredicateType, signatures, &tried)
	if valid || err != nil {
		return err
	}

	for legacy, err := range signatures.LegacySignatures(ctx) {
		if err != nil {
			return err
		}

		err = v.verifyLegacy(checkers, &legacy, image)
		if err == nil {
			return nil
		}

		tried.add(err)
	}

	return tried.err()
}

// attestation returns nil when the image has a valid attestation of a
// predicate type by the signer.
//
// Parameters:
//   - ctx: Context for the registry reads.
//   - image: Digest of the image.
//   - predicateType: Predicate type of the attested statement.
//   - signatures: The image's stored signatures.
//
// Returns:
//   - error: Nil when one stored attestation is valid.
func (v *sigstoreVerifier) attestation(
	ctx context.Context,
	image godigest.Digest,
	predicateType string,
	signatures Signatures,
) error {
	checkers, err := v.checkers(ctx)
	if err != nil {
		return err
	}

	var tried attempts

	valid, err := v.anyBundle(ctx, checkers, image, predicateType, signatures, &tried)
	if valid || err != nil {
		return err
	}

	return tried.err()
}

// anyBundle checks the Sigstore bundles stored for a predicate type until one
// is valid.
//
// Parameters:
//   - ctx: Context for the registry reads.
//   - checkers: Verify a bundle against the trust root's members.
//   - image: Digest of the image.
//   - predicateType: Predicate type the signed statement must have.
//   - signatures: The image's stored signatures.
//   - tried: Collects the bundles that fail.
//
// Returns:
//   - bool: True when a bundle is valid.
//   - error: Non-nil if the bundles cannot be read.
func (v *sigstoreVerifier) anyBundle(
	ctx context.Context,
	checkers []*verify.Verifier,
	image godigest.Digest,
	predicateType string,
	signatures Signatures,
	tried *attempts,
) (bool, error) {
	for content, err := range signatures.Bundles(ctx, predicateType) {
		if err != nil {
			return false, err
		}

		err = v.verifyBundle(checkers, content, image, predicateType)
		if err == nil {
			return true, nil
		}

		tried.add(err)
	}

	return false, nil
}

// verifyBundle checks one Sigstore bundle.
//
// Parameters:
//   - checkers: Verify a bundle against the trust root's members.
//   - content: The bundle in JSON form.
//   - image: Digest of the image the bundle must be about.
//   - predicateType: Predicate type the signed statement must have.
//
// Returns:
//   - error: Nil when the signer signed a statement of the predicate type
//     about the image.
func (v *sigstoreVerifier) verifyBundle(
	checkers []*verify.Verifier,
	content []byte,
	image godigest.Digest,
	predicateType string,
) error {
	var entity bundle.Bundle

	err := entity.UnmarshalJSON(content)
	if err != nil {
		return fmt.Errorf("invalid bundle: %w", err)
	}

	sum, err := hex.DecodeString(image.Encoded())
	if err != nil {
		return fmt.Errorf("%w: digest %s: %w", errInvalidImage, image, err)
	}

	result, err := v.verify(checkers, &entity, func() verify.ArtifactPolicyOption {
		return verify.WithArtifactDigest(image.Algorithm().String(), sum)
	})
	if err != nil {
		return err
	}

	// The registry lookup offers a bundle without a declared predicate type
	// for every type. The declaration is unsigned in any case, which leaves
	// the signed statement as the only proof of the type.
	if result.Statement == nil || result.Statement.GetPredicateType() != predicateType {
		return errWrongStatement
	}

	return nil
}

// verifyLegacy checks one signature Cosign stored under a tag.
//
// The signature covers a payload that contains the image's digest. The
// payload is verified first and its digest compared with the image's after.
//
// Parameters:
//   - checkers: Verify a bundle against the trust root's members.
//   - legacy: The stored signature.
//   - image: Digest of the image the signature must be for.
//
// Returns:
//   - error: Nil when the signer signed a payload with the image's digest.
func (v *sigstoreVerifier) verifyLegacy(
	checkers []*verify.Verifier,
	legacy *signature.LegacySignature,
	image godigest.Digest,
) error {
	entity, err := v.legacyBundle(legacy)
	if err != nil {
		return err
	}

	_, err = v.verify(checkers, entity, func() verify.ArtifactPolicyOption {
		return verify.WithArtifact(bytes.NewReader(legacy.Payload))
	})
	if err != nil {
		return err
	}

	var signed payload.SimpleContainerImage

	err = json.Unmarshal(legacy.Payload, &signed)
	if err != nil {
		return fmt.Errorf("%w: payload: %w", errInvalidLegacySignature, err)
	}

	if signed.Critical.Type != payload.CosignSignatureType ||
		signed.Critical.Image.DockerManifestDigest != image.String() {
		return errWrongImage
	}

	return nil
}

// checkers returns the Sigstore verifiers for the signer's trust root.
//
// Parameters:
//   - ctx: Context that ends a wait for the public trust root.
//
// Returns:
//   - []*verify.Verifier: One verifier per member of the trust root that can
//     serve the signer.
//   - error: Non-nil if the trust root is unavailable or no member can serve
//     the signer.
func (v *sigstoreVerifier) checkers(ctx context.Context) ([]*verify.Verifier, error) {
	if v.root == nil {
		return v.checkersFor(nil)
	}

	members, err := v.root(ctx)
	if err != nil {
		return nil, err
	}

	checkers, err := v.checkersFor(members)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errTrustRoot, err)
	}

	return checkers, nil
}

// checkersFor builds a Sigstore verifier for each member of a trust root.
//
// Each member is a Sigstore instance with its own requirements, so a
// signature is checked against one member at a time. A member with a
// transparency log requires a log entry, whose time dates the signature. A
// certificate under a member without a log needs a signed timestamp instead,
// while a key's signature has nothing else to date it and cannot use such a
// member. A certificate also needs a signed certificate timestamp when the
// member has certificate transparency logs. The requirements are read from the
// members at each call, since the public trust root changes when it is
// fetched again.
//
// Parameters:
//   - members: The trust root's members, or none for a key whose signatures
//     are accepted without a transparency log entry.
//
// Returns:
//   - []*verify.Verifier: One verifier per member that can serve the signer.
//   - error: The first member's shortcoming when no member can serve the
//     signer.
func (v *sigstoreVerifier) checkersFor(members []root.TrustedMaterial) ([]*verify.Verifier, error) {
	if len(members) == 0 {
		checker, err := verify.NewVerifier(v.key, verify.WithoutStatementPredicate(), verify.WithNoObserverTimestamps())
		if err != nil {
			return nil, fmt.Errorf("verifier without a trust root: %w", err)
		}

		return []*verify.Verifier{checker}, nil
	}

	var (
		checkers []*verify.Verifier
		first    error
	)

	for _, member := range members {
		options := []verify.VerifierOption{verify.WithoutStatementPredicate()}
		material := root.TrustedMaterialCollection{member}

		var err error

		switch {
		case len(member.RekorLogs()) > 0:
			options = append(options, verify.WithTransparencyLog(1), verify.WithObserverTimestamps(1))
		case v.identity == nil:
			err = errNoTransparencyLog
		case len(member.TimestampingAuthorities()) > 0:
			options = append(options, verify.WithSignedTimestamps(1))
		default:
			err = errNoTimeSource
		}

		if v.identity == nil {
			material = append(material, v.key)
		} else if len(member.CTLogs()) > 0 {
			options = append(options, verify.WithSignedCertificateTimestamps(1))
		}

		var checker *verify.Verifier

		if err == nil {
			checker, err = verify.NewVerifier(material, options...)
		}

		if err != nil {
			if first == nil {
				first = err
			}

			continue
		}

		checkers = append(checkers, checker)
	}

	if len(checkers) == 0 {
		return nil, first
	}

	return checkers, nil
}

// verify checks a signed entity against the signer under each member of the
// trust root until one accepts it.
//
// Parameters:
//   - checkers: Verify the entity against the trust root's members.
//   - entity: The bundle to verify.
//   - artifact: Returns what ties the bundle to the image or to a legacy
//     payload. It is called once per member.
//
// Returns:
//   - *verify.VerificationResult: The verified statement and signer.
//   - error: The first member's refusal when no member accepts the bundle as
//     a valid signature by the signer.
func (v *sigstoreVerifier) verify(
	checkers []*verify.Verifier,
	entity verify.SignedEntity,
	artifact func() verify.ArtifactPolicyOption,
) (*verify.VerificationResult, error) {
	signer := verify.WithKey()
	if v.identity != nil {
		signer = verify.WithCertificateIdentity(*v.identity)
	}

	var first error

	for _, checker := range checkers {
		result, err := checker.Verify(entity, verify.NewPolicy(artifact(), signer))
		if err == nil {
			return result, nil
		}

		if first == nil {
			first = err
		}
	}

	return nil, first
}

// legacyBundle converts a signature Cosign stored under a tag into a Sigstore
// bundle of version 0.1, which has the same parts.
//
// Parameters:
//   - legacy: The stored signature.
//
// Returns:
//   - *bundle.Bundle: The bundle.
//   - error: Non-nil if a part of the signature cannot be decoded.
func (v *sigstoreVerifier) legacyBundle(legacy *signature.LegacySignature) (*bundle.Bundle, error) {
	signed, err := base64.StdEncoding.DecodeString(legacy.Signature)
	if err != nil {
		return nil, fmt.Errorf("%w: signature: %w", errInvalidLegacySignature, err)
	}

	material := &protobundle.VerificationMaterial{
		Content: &protobundle.VerificationMaterial_PublicKey{
			PublicKey: &protocommon.PublicKeyIdentifier{Hint: ""},
		},
	}

	if v.identity != nil {
		block, _ := pem.Decode([]byte(legacy.Certificate))
		if block == nil {
			return nil, fmt.Errorf("%w: it has no certificate", errInvalidLegacySignature)
		}

		material.Content = &protobundle.VerificationMaterial_X509CertificateChain{
			X509CertificateChain: &protocommon.X509CertificateChain{
				Certificates: []*protocommon.X509Certificate{{RawBytes: block.Bytes}},
			},
		}
	}

	if legacy.Bundle != "" {
		entry, err := legacyTransparencyLogEntry(legacy.Bundle)
		if err != nil {
			return nil, err
		}

		material.TlogEntries = []*protorekor.TransparencyLogEntry{entry}
	}

	if legacy.Timestamp != "" {
		var timestamp legacyTimestamp

		err = json.Unmarshal([]byte(legacy.Timestamp), &timestamp)
		if err != nil {
			return nil, fmt.Errorf("%w: timestamp: %w", errInvalidLegacySignature, err)
		}

		material.TimestampVerificationData = &protobundle.TimestampVerificationData{
			Rfc3161Timestamps: []*protocommon.RFC3161SignedTimestamp{
				{SignedTimestamp: timestamp.SignedRFC3161Timestamp},
			},
		}
	}

	mediaType, err := bundle.MediaTypeString("0.1")
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errInvalidLegacySignature, err)
	}

	sum := sha256.Sum256(legacy.Payload)

	entity, err := bundle.NewBundle(&protobundle.Bundle{
		MediaType:            mediaType,
		VerificationMaterial: material,
		Content: &protobundle.Bundle_MessageSignature{
			MessageSignature: &protocommon.MessageSignature{
				MessageDigest: &protocommon.HashOutput{
					Algorithm: protocommon.HashAlgorithm_SHA2_256,
					Digest:    sum[:],
				},
				Signature: signed,
			},
		},
	})
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errInvalidLegacySignature, err)
	}

	return entity, nil
}

// add records one signature's failure.
//
// Parameters:
//   - err: Why the signature is not valid for the signer.
func (a *attempts) add(err error) {
	a.failed++

	if a.first == nil {
		a.first = err
	}
}

// err describes why no stored signature satisfied the signer.
//
// Returns:
//   - error: An error with the count of signatures that failed and the first
//     failure, or one that says none is stored.
func (a *attempts) err() error {
	if a.failed == 0 {
		return fmt.Errorf("%w: none stored", errNoSignature)
	}

	return fmt.Errorf("%w among %d stored: %w", errNoSignature, a.failed, a.first)
}

// legacyTransparencyLogEntry converts the transparency log entry Cosign
// stored with a legacy signature.
//
// Parameters:
//   - stored: The entry in the JSON form Cosign writes.
//
// Returns:
//   - *protorekor.TransparencyLogEntry: The entry with its inclusion promise.
//   - error: Non-nil if the entry cannot be decoded.
func legacyTransparencyLogEntry(stored string) (*protorekor.TransparencyLogEntry, error) {
	var entry legacyLogEntry

	err := json.Unmarshal([]byte(stored), &entry)
	if err != nil {
		return nil, fmt.Errorf("%w: transparency log entry: %w", errInvalidLegacySignature, err)
	}

	logID, err := hex.DecodeString(entry.Payload.LogID)
	if err != nil {
		return nil, fmt.Errorf("%w: transparency log ID: %w", errInvalidLegacySignature, err)
	}

	// The kind and version are read from the entry's own body.
	var body struct {
		APIVersion string `json:"apiVersion"`
		Kind       string `json:"kind"`
	}

	err = json.Unmarshal(entry.Payload.Body, &body)
	if err != nil {
		return nil, fmt.Errorf("%w: transparency log entry body: %w", errInvalidLegacySignature, err)
	}

	return &protorekor.TransparencyLogEntry{
		LogIndex:          entry.Payload.LogIndex,
		LogId:             &protocommon.LogId{KeyId: logID},
		KindVersion:       &protorekor.KindVersion{Kind: body.Kind, Version: body.APIVersion},
		IntegratedTime:    entry.Payload.IntegratedTime,
		InclusionPromise:  &protorekor.InclusionPromise{SignedEntryTimestamp: entry.SignedEntryTimestamp},
		InclusionProof:    nil,
		CanonicalizedBody: entry.Payload.Body,
	}, nil
}

// loadKey reads a trusted public key of the policy file.
//
// Parameters:
//   - key: The key's path or PEM content.
//
// Returns:
//   - root.TrustedMaterial: The key as trusted material, valid at any time.
//   - error: Non-nil unless exactly one of the path and the content is set
//     and holds a PEM public key.
func loadKey(key *keyFile) (root.TrustedMaterial, error) {
	content := []byte(key.Data)

	switch {
	case key.Path != "" && key.Data != "":
		return nil, fmt.Errorf("%w: key sets both path and data", errInvalidPolicy)
	case key.Path != "":
		var err error

		content, err = os.ReadFile(key.Path)
		if err != nil {
			return nil, fmt.Errorf("%w: key: %w", errInvalidPolicy, err)
		}
	case key.Data == "":
		return nil, fmt.Errorf("%w: key sets neither path nor data", errInvalidPolicy)
	default:
	}

	public, err := cryptoutils.UnmarshalPEMToPublicKey(content)
	if err != nil {
		return nil, fmt.Errorf("%w: key: %w", errInvalidPolicy, err)
	}

	loaded, err := sigstoreSignature.LoadDefaultVerifier(public)
	if err != nil {
		return nil, fmt.Errorf("%w: key: %w", errInvalidPolicy, err)
	}

	// A key without a validity period is valid at any time. The key is the
	// authority's only one, whatever key hint a signature gives.
	valid := root.NewExpiringKey(loaded, time.Time{}, time.Time{})

	return root.NewTrustedPublicKeyMaterial(func(string) (root.TimeConstrainedVerifier, error) {
		return valid, nil
	}), nil
}

// newCertificateIdentity builds the certificate identity an authority of the
// policy file trusts.
//
// A regular expression must match the whole value. An unanchored
// https://github.com/a would also accept https://github.com/a-fork.
//
// Parameters:
//   - keyless: The identity as written.
//
// Returns:
//   - *verify.CertificateIdentity: The identity.
//   - error: Non-nil unless the issuer and the identity each have exactly one
//     of an exact value and a regular expression, and every claim is known
//     and has a value.
func newCertificateIdentity(keyless *keylessFile) (*verify.CertificateIdentity, error) {
	if (keyless.Issuer == "") == (keyless.IssuerRegexp == "") {
		return nil, fmt.Errorf("%w: keyless needs exactly one of issuer and issuerRegexp", errInvalidPolicy)
	}

	if (keyless.Identity == "") == (keyless.IdentityRegexp == "") {
		return nil, fmt.Errorf("%w: keyless needs exactly one of identity and identityRegexp", errInvalidPolicy)
	}

	identityRegexp, err := wholeValue(keyless.IdentityRegexp)
	if err != nil {
		return nil, fmt.Errorf("%w: identityRegexp: %w", errInvalidPolicy, err)
	}

	subject, err := verify.NewSANMatcher(keyless.Identity, identityRegexp)
	if err != nil {
		return nil, fmt.Errorf("%w: identityRegexp: %w", errInvalidPolicy, err)
	}

	issuerRegexp, err := wholeValue(keyless.IssuerRegexp)
	if err != nil {
		return nil, fmt.Errorf("%w: issuerRegexp: %w", errInvalidPolicy, err)
	}

	issuer, err := verify.NewIssuerMatcher(keyless.Issuer, issuerRegexp)
	if err != nil {
		return nil, fmt.Errorf("%w: issuerRegexp: %w", errInvalidPolicy, err)
	}

	var extensions certificate.Extensions

	if len(keyless.Claims) > 0 {
		// The library skips an empty value, which would leave the claim
		// unchecked.
		for claim, value := range keyless.Claims {
			if value == "" {
				return nil, fmt.Errorf("%w: claims: %s has no value", errInvalidPolicy, claim)
			}
		}

		// The claims are the certificate extensions by their JSON names, so
		// decoding them strictly rejects a claim the library does not know.
		encoded, err := json.Marshal(keyless.Claims)
		if err != nil {
			return nil, fmt.Errorf("%w: claims: %w", errInvalidPolicy, err)
		}

		decoder := json.NewDecoder(bytes.NewReader(encoded))
		decoder.DisallowUnknownFields()

		err = decoder.Decode(&extensions)
		if err != nil {
			return nil, fmt.Errorf("%w: claims: %w", errInvalidPolicy, err)
		}
	}

	identity, err := verify.NewCertificateIdentity(subject, issuer, extensions)
	if err != nil {
		return nil, fmt.Errorf("%w: keyless: %w", errInvalidPolicy, err)
	}

	return &identity, nil
}

// parseTrustRoot reads a Sigstore trusted root file.
//
// The file contains one trusted root as a JSON document, or several as one
// JSON document per line, which is the form the GitHub CLI writes.
//
// Parameters:
//   - content: The file's content.
//
// Returns:
//   - []root.TrustedMaterial: The trusted roots, one member per document.
//   - error: Non-nil if the content is not a trusted root.
func parseTrustRoot(content []byte) ([]root.TrustedMaterial, error) {
	single, err := root.NewTrustedRootFromJSON(content)
	if err == nil {
		return []root.TrustedMaterial{single}, nil
	}

	var members []root.TrustedMaterial

	for line := range bytes.Lines(content) {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}

		// The whole file's error describes a file that is no list either.
		member, lineErr := root.NewTrustedRootFromJSON(line)
		if lineErr != nil {
			return nil, err //nolint:wrapcheck // The caller names the trust root.
		}

		members = append(members, member)
	}

	if len(members) == 0 {
		return nil, err //nolint:wrapcheck // The caller names the trust root.
	}

	return members, nil
}

// fetchPublicRoot downloads the public Sigstore instance's trust root through
// its TUF repository, starting from the TUF root the Sigstore library embeds.
//
// Each request is bounded to 30 seconds and none is retried, since a failed
// fetch is tried again later.
//
// Returns:
//   - root.TrustedMaterial: The trust root.
//   - error: Non-nil if the repository cannot be read or verified.
func fetchPublicRoot() (root.TrustedMaterial, error) {
	download := fetcher.NewDefaultFetcher()
	download.SetHTTPUserAgent(meta.UserAgent)
	download.SetHTTPClient(&http.Client{Timeout: publicRootTimeout})

	options := tuf.DefaultOptions()
	options.Fetcher = download
	// Watchtower's image has no writable home directory to cache in.
	options.DisableLocalCache = true

	fetched, err := root.FetchTrustedRootWithOptions(options)
	if err != nil {
		return nil, fmt.Errorf("fetch the public Sigstore trust root: %w", err)
	}

	return fetched, nil
}

// wholeValue anchors a regular expression so that it must match a whole
// value.
//
// Parameters:
//   - expression: The expression as written, or empty.
//
// Returns:
//   - string: The anchored expression, or empty.
//   - error: Non-nil if the expression as written is not a regular
//     expression.
func wholeValue(expression string) (string, error) {
	if expression == "" {
		return "", nil
	}

	// The expression must be valid before it is anchored. The anchoring group
	// would complete an unbalanced one such as a)|(b into alternatives that
	// each escape one anchor.
	_, err := regexp.Compile(expression)
	if err != nil {
		return "", err //nolint:wrapcheck // The caller names the expression.
	}

	return "^(?:" + expression + ")$", nil
}
