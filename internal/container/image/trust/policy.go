package trust

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/distribution/reference"
	"go.yaml.in/yaml/v4"
	"golang.org/x/sync/singleflight"

	godigest "github.com/opencontainers/go-digest"

	"github.com/nicholas-fedor/watchtower/internal/registry/signature"
)

// Source opens the signatures stored for the image a policy verifies.
type Source interface {
	// Signatures returns the signatures stored for the image's digest in a
	// repository. An empty repository is the image's own.
	Signatures(ctx context.Context, repository string) (Signatures, error)
}

// Signatures reads the signatures stored for one image digest.
//
// Each sequence ends with the error of a registry read that fails. A
// [signature.Lookup] is a Signatures.
type Signatures interface {
	// Bundles returns the Sigstore bundles whose signed statement has a
	// predicate type, and the bundles that declare none.
	Bundles(ctx context.Context, predicateType string) iter.Seq2[[]byte, error]
	// LegacySignatures returns the signatures Cosign stored under a tag.
	LegacySignatures(ctx context.Context) iter.Seq2[signature.LegacySignature, error]
}

// verifier checks an image's stored signatures against one trusted signer.
type verifier interface {
	// signature returns nil when the image has a valid signature by the
	// signer.
	signature(ctx context.Context, image godigest.Digest, signatures Signatures) error
	// attestation returns nil when the image has a valid attestation of a
	// predicate type by the signer.
	attestation(ctx context.Context, image godigest.Digest, predicateType string, signatures Signatures) error
}

// Policy is a loaded image signature policy.
//
// It remembers for a day each image digest that passed its matching rules,
// so the containers that run one image, and the checks that
// repeat while an update waits, verify it once.
type Policy struct {
	// checks shares one verification among concurrent callers for the same
	// repository and digest.
	checks singleflight.Group
	// verified maps a repository and digest to the time the digest passed
	// every matching rule.
	verified sync.Map
	// rules are the policy's rules in file order.
	rules []rule
}

// Result reports how a policy judged an image.
type Result struct {
	// Warnings holds the failures of the matching rules in warn mode.
	Warnings []error
	// Matched reports that at least one rule matches the image.
	Matched bool
}

// rule is one rule of a policy.
type rule struct {
	// label identifies the rule in messages by its position in the file, as
	// in "rule 2" for the second rule.
	label string
	// images are the compiled image patterns.
	images []*regexp.Regexp
	// authorities are the trusted signers. One that verifies is enough.
	authorities []authority
	// warn reports failures without failing the verification.
	warn bool
}

// authority is one trusted signer of a rule.
type authority struct {
	// verifier checks signatures against the signer.
	verifier verifier
	// label names the authority in messages.
	label string
	// source is the repository that stores the signatures, or empty for the
	// image's own.
	source string
	// attestations are the predicate types the signer must have attested.
	// Without any, the signer must have signed the image.
	attestations []string
}

// openedSources opens each repository's signatures once for one verification,
// whichever authorities ask for them.
type openedSources struct {
	// source opens the signatures.
	source Source
	// opened holds the outcome of each repository opened so far.
	opened map[string]openedSource
}

// openedSource is the outcome of opening one repository's signatures.
type openedSource struct {
	// signatures reads the stored signatures, or is nil after a failure.
	signatures Signatures
	// err is the failure, or nil.
	err error
}

// policyFile is the policy file's content.
type policyFile struct {
	// TrustRoots maps a name to the path of a Sigstore trusted root file.
	TrustRoots map[string]string `yaml:"trustRoots"`
	// Rules are the policy's rules.
	Rules []ruleFile `yaml:"rules"`
}

// ruleFile is one rule in the policy file.
type ruleFile struct {
	// Mode is enforce or warn. Empty means enforce.
	Mode string `yaml:"mode"`
	// Images are the image patterns the rule applies to.
	Images []string `yaml:"images"`
	// Authorities are the signers trusted for the images.
	Authorities []authorityFile `yaml:"authorities"`
}

// authorityFile is one trusted signer in the policy file.
type authorityFile struct {
	// Key is the public key whose signatures the authority accepts.
	Key *keyFile `yaml:"key"`
	// Keyless is the certificate identity whose signatures the authority
	// accepts.
	Keyless *keylessFile `yaml:"keyless"`
	// TransparencyLog says whether a key's signature must be in the
	// transparency log. Nil means it must.
	TransparencyLog *bool `yaml:"transparencyLog"`
	// Name names the authority in messages.
	Name string `yaml:"name"`
	// TrustRoot names the trust root to verify against, or is empty for the
	// public Sigstore instance.
	TrustRoot string `yaml:"trustRoot"`
	// Source is the repository that stores the signatures, or empty for the
	// image's own.
	Source string `yaml:"source"`
	// Attestations are the attestations the signer must have made.
	Attestations []attestationFile `yaml:"attestations"`
}

// keyFile names a trusted public key by path or by content.
type keyFile struct {
	// Path is the path of a PEM file, relative to the policy file.
	Path string `yaml:"path"`
	// Data is the key in PEM form.
	Data string `yaml:"data"`
}

// keylessFile describes a trusted certificate identity.
type keylessFile struct {
	// Claims maps a certificate extension, such as sourceRepositoryURI, to
	// the value it must equal.
	Claims map[string]string `yaml:"claims"`
	// Issuer is the exact OIDC issuer.
	Issuer string `yaml:"issuer"`
	// IssuerRegexp is a regular expression the whole issuer must match.
	IssuerRegexp string `yaml:"issuerRegexp"`
	// Identity is the exact certificate identity.
	Identity string `yaml:"identity"`
	// IdentityRegexp is a regular expression the whole identity must match.
	IdentityRegexp string `yaml:"identityRegexp"`
}

// attestationFile names a required attestation.
type attestationFile struct {
	// PredicateType is the predicate type of the attested statement.
	PredicateType string `yaml:"predicateType"`
}

// Rule modes in the policy file.
const (
	// modeEnforce fails the verification when the rule fails.
	modeEnforce = "enforce"
	// modeWarn reports the rule's failure and lets the image pass.
	modeWarn = "warn"
)

// Errors for policies.
var (
	// ErrUnverified indicates an image that a matching rule does not verify.
	ErrUnverified = errors.New("image signature verification failed")
	// errInvalidPolicy indicates a policy file that cannot be used.
	errInvalidPolicy = errors.New("invalid image signature policy")
	// errInvalidImage indicates an image reference or digest that cannot be
	// parsed.
	errInvalidImage = errors.New("invalid image")
	// errNoSignature indicates that no stored signature is valid for a
	// signer.
	errNoSignature = errors.New("no valid signature")
	// errNoDigest indicates an image without a registry digest, which no
	// signature can be about.
	errNoDigest = errors.New("the image has no registry digest")
)

// verifiedMaxAge is how long a digest that passed its rules is not verified
// again.
const verifiedMaxAge = 24 * time.Hour

// LoadPolicy reads and validates the file of an image signature policy.
//
// The file is YAML. Unknown keys, duplicate keys and wrong types are errors.
// LoadPolicy also reads the key and trust root files, whose paths resolve
// against the policy file's directory. A later change to any of these files
// takes effect at the next load.
//
// Parameters:
//   - path: Path of the policy file.
//
// Returns:
//   - *Policy: The policy.
//   - error: Non-nil if the file cannot be read or holds an invalid policy.
func LoadPolicy(path string) (*Policy, error) {
	content, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errInvalidPolicy, err)
	}

	var file policyFile

	err = yaml.Load(content, &file, yaml.WithKnownFields())
	if err != nil {
		return nil, fmt.Errorf("%s: %w: %w", path, errInvalidPolicy, err)
	}

	file.resolvePaths(filepath.Dir(path))

	roots, err := loadTrustRoots(file.TrustRoots)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}

	if len(file.Rules) == 0 {
		return nil, fmt.Errorf("%s: %w: no rules", path, errInvalidPolicy)
	}

	policy := &Policy{rules: make([]rule, 0, len(file.Rules))}

	for i := range file.Rules {
		label := fmt.Sprintf("rule %d", i+1)

		compiled, err := compileRule(&file.Rules[i], label, roots)
		if err != nil {
			return nil, fmt.Errorf("%s: %s: %w", path, label, err)
		}

		policy.rules = append(policy.rules, *compiled)
	}

	return policy, nil
}

// Verify checks an image's stored signatures against the rules that match
// the image.
//
// Every matching rule must pass. A rule passes when one of its authorities
// verifies the image. A failed rule in warn mode adds a warning to the result
// instead of failing the verification. A digest that passed every matching
// rule within the last day passes without another check.
//
// Parameters:
//   - ctx: Context for the registry reads.
//   - image: Image reference, whose repository selects the rules.
//   - digest: Digest of the image's manifest or index in its registry.
//   - source: Opens the image's stored signatures.
//
// Returns:
//   - Result: Whether a rule matched, with the warnings of rules in warn mode.
//   - error: An error that matches [ErrUnverified] when a matching rule in
//     enforce mode fails, which every matching rule does for an image without
//     a digest. An image reference that cannot be parsed returns another
//     error.
func (p *Policy) Verify(ctx context.Context, image, digest string, source Source) (Result, error) {
	// A registry host is case-insensitive, while a reference keeps the case
	// it was written in and is a Docker Hub name only for the lowercase host.
	// The repository path is left alone, as uppercase is invalid there.
	normalized := image
	if host, path, found := strings.Cut(image, "/"); found &&
		(strings.ContainsAny(host, ".:") || strings.EqualFold(host, "localhost")) {
		normalized = strings.ToLower(host) + "/" + path
	}

	named, err := reference.ParseNormalizedNamed(normalized)
	if err != nil {
		return Result{}, fmt.Errorf("%w: %q: %w", errInvalidImage, image, err)
	}

	matching := make([]*rule, 0, len(p.rules))

	for i := range p.rules {
		if p.rules[i].matches(named.Name()) {
			matching = append(matching, &p.rules[i])
		}
	}

	// An image outside every rule's patterns is not checked, with or without
	// a digest.
	if len(matching) == 0 {
		return Result{}, nil
	}

	key := named.Name() + "@" + digest

	if p.verifiedRecently(key) {
		return Result{Warnings: nil, Matched: true}, nil
	}

	checked, err, _ := p.checks.Do(key, func() (any, error) {
		// A check that ended since this caller looked has recorded the digest.
		if p.verifiedRecently(key) {
			return Result{Warnings: nil, Matched: true}, nil
		}

		result, err := verifyRules(ctx, matching, digest, source)

		// Only a digest that passed every rule is remembered. A failure can end
		// when a signature is stored later, and a warning must be reported again.
		if err == nil && len(result.Warnings) == 0 {
			p.remember(key)
		}

		return result, err
	})

	result, _ := checked.(Result)

	return result, err //nolint:wrapcheck // The verification's own error, shared among its callers.
}

// verifiedRecently reports whether a digest passed every matching rule within
// the last day.
//
// Parameters:
//   - key: The repository and the digest with an "@" between them.
//
// Returns:
//   - bool: True when the digest passed that recently.
func (p *Policy) verifiedRecently(key string) bool {
	passed, ok := p.verified.Load(key)
	if !ok {
		return false
	}

	at, isTime := passed.(time.Time)

	return isTime && time.Since(at) < verifiedMaxAge
}

// remember records that a digest passed every matching rule now. It also
// drops the digests that passed more than a day ago.
//
// Parameters:
//   - key: The repository and the digest with an "@" between them.
func (p *Policy) remember(key string) {
	now := time.Now()

	// An image that was replaced is never looked up again, so its digest
	// would otherwise stay for the life of the process.
	p.verified.Range(func(stored, passed any) bool {
		if at, isTime := passed.(time.Time); !isTime || now.Sub(at) >= verifiedMaxAge {
			p.verified.Delete(stored)
		}

		return true
	})

	p.verified.Store(key, now)
}

// verifyRules checks an image's stored signatures against the rules that
// match the image.
//
// Parameters:
//   - ctx: Context for the registry reads.
//   - matching: The rules that match the image.
//   - digest: Digest of the image's manifest or index in its registry.
//   - source: Opens the image's stored signatures.
//
// Returns:
//   - Result: The warnings of failed rules in warn mode.
//   - error: An error that matches [ErrUnverified] when a rule in enforce mode
//     fails.
func verifyRules(ctx context.Context, matching []*rule, digest string, source Source) (Result, error) {
	result := Result{Warnings: nil, Matched: true}

	// Without a digest every rule fails, each in its own mode.
	parsed, digestErr := godigest.Parse(digest)

	switch {
	case digest == "":
		digestErr = errNoDigest
	case digestErr != nil:
		digestErr = fmt.Errorf("%w: digest %q: %w", errInvalidImage, digest, digestErr)
	default:
	}

	sources := &openedSources{source: source, opened: map[string]openedSource{}}

	var failures []error

	for _, rule := range matching {
		err := digestErr
		if err == nil {
			err = rule.verify(ctx, parsed, sources)
		}

		switch {
		case err == nil:
		case rule.warn:
			result.Warnings = append(result.Warnings, err)
		default:
			failures = append(failures, err)
		}
	}

	if len(failures) > 0 {
		return result, fmt.Errorf("%w: %w", ErrUnverified, errors.Join(failures...))
	}

	return result, nil
}

// Signatures opens a repository's signatures on the first request and returns
// that outcome on every later one.
//
// Parameters:
//   - ctx: Context for the registry reads.
//   - repository: Repository that stores the signatures, or empty for the
//     image's own.
//
// Returns:
//   - Signatures: The repository's stored signatures.
//   - error: Non-nil if the signatures cannot be opened.
func (o *openedSources) Signatures(ctx context.Context, repository string) (Signatures, error) {
	outcome, ok := o.opened[repository]
	if !ok {
		outcome.signatures, outcome.err = o.source.Signatures(ctx, repository)
		o.opened[repository] = outcome
	}

	return outcome.signatures, outcome.err
}

// resolvePaths resolves the file's key and trust root paths against the
// policy file's directory. An absolute path stays as written.
//
// Parameters:
//   - directory: The policy file's directory.
func (f *policyFile) resolvePaths(directory string) {
	resolve := func(path string) string {
		if path == "" || filepath.IsAbs(path) {
			return path
		}

		return filepath.Join(directory, path)
	}

	for name, path := range f.TrustRoots {
		f.TrustRoots[name] = resolve(path)
	}

	for i := range f.Rules {
		for j := range f.Rules[i].Authorities {
			if key := f.Rules[i].Authorities[j].Key; key != nil {
				key.Path = resolve(key.Path)
			}
		}
	}
}

// matches reports whether one of the rule's patterns matches a repository.
//
// Parameters:
//   - repository: Normalized repository name, such as
//     docker.io/library/nginx.
//
// Returns:
//   - bool: True when a pattern matches.
func (r *rule) matches(repository string) bool {
	for _, pattern := range r.images {
		if pattern.MatchString(repository) {
			return true
		}
	}

	return false
}

// verify checks an image against the rule's authorities.
//
// Parameters:
//   - ctx: Context for the registry reads.
//   - image: Digest of the image.
//   - source: Opens the image's stored signatures.
//
// Returns:
//   - error: Nil when one authority verifies the image. Otherwise the error
//     gives every authority's failure.
func (r *rule) verify(ctx context.Context, image godigest.Digest, source Source) error {
	failures := make([]error, 0, len(r.authorities))

	for i := range r.authorities {
		authority := &r.authorities[i]

		err := authority.verify(ctx, image, source)
		if err == nil {
			return nil
		}

		failures = append(failures, fmt.Errorf("%s: %w", authority.label, err))
	}

	return fmt.Errorf("%s: %w", r.label, errors.Join(failures...))
}

// verify checks an image against the authority's signer.
//
// Parameters:
//   - ctx: Context for the registry reads.
//   - image: Digest of the image.
//   - source: Opens the image's stored signatures.
//
// Returns:
//   - error: Nil when the signer signed the image, or made every required
//     attestation when the authority requires attestations. A failure of the
//     registry reads is marked as a signature lookup failure.
func (a *authority) verify(ctx context.Context, image godigest.Digest, source Source) error {
	signatures, err := source.Signatures(ctx, a.source)
	if err != nil {
		return fmt.Errorf("signature lookup: %w", err)
	}

	if len(a.attestations) == 0 {
		return a.verifier.signature(ctx, image, signatures)
	}

	for _, predicateType := range a.attestations {
		err = a.verifier.attestation(ctx, image, predicateType, signatures)
		if err != nil {
			return fmt.Errorf("attestation %s: %w", predicateType, err)
		}
	}

	return nil
}

// compileRule validates one rule of the policy file and prepares it for
// verification.
//
// Parameters:
//   - file: The rule as written.
//   - label: Name of the rule in messages.
//   - roots: The policy's trust roots.
//
// Returns:
//   - *rule: The rule.
//   - error: Non-nil if the rule is invalid.
func compileRule(file *ruleFile, label string, roots *trustRoots) (*rule, error) {
	compiled := &rule{label: label, images: nil, authorities: nil, warn: false}

	switch file.Mode {
	case "", modeEnforce:
	case modeWarn:
		compiled.warn = true
	default:
		return nil, fmt.Errorf("%w: mode %q is neither %s nor %s", errInvalidPolicy, file.Mode, modeEnforce, modeWarn)
	}

	if len(file.Images) == 0 {
		return nil, fmt.Errorf("%w: no images", errInvalidPolicy)
	}

	for _, pattern := range file.Images {
		expression, err := compileImagePattern(pattern)
		if err != nil {
			return nil, err
		}

		compiled.images = append(compiled.images, expression)
	}

	if len(file.Authorities) == 0 {
		return nil, fmt.Errorf("%w: no authorities", errInvalidPolicy)
	}

	for i := range file.Authorities {
		entry := &file.Authorities[i]

		authorityLabel := entry.Name
		if authorityLabel == "" {
			authorityLabel = fmt.Sprintf("authority %d", i+1)
		}

		trusted, err := compileAuthority(entry, authorityLabel, roots)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", authorityLabel, err)
		}

		compiled.authorities = append(compiled.authorities, *trusted)
	}

	return compiled, nil
}

// compileAuthority validates one authority of the policy file and prepares it
// for verification.
//
// Parameters:
//   - entry: The authority as written.
//   - label: Name of the authority in messages.
//   - roots: The policy's trust roots.
//
// Returns:
//   - *authority: The authority.
//   - error: Non-nil if the authority is invalid.
func compileAuthority(entry *authorityFile, label string, roots *trustRoots) (*authority, error) {
	checker, err := newSigstoreVerifier(entry, roots)
	if err != nil {
		return nil, err
	}

	source := ""

	if entry.Source != "" {
		named, err := reference.ParseNormalizedNamed(entry.Source)
		if err != nil {
			return nil, fmt.Errorf("%w: source %q: %w", errInvalidPolicy, entry.Source, err)
		}

		if !reference.IsNameOnly(named) {
			return nil, fmt.Errorf(
				"%w: source %q must name a repository without a tag or digest",
				errInvalidPolicy,
				entry.Source,
			)
		}

		source = named.Name()
	}

	attestations := make([]string, 0, len(entry.Attestations))

	for _, attestation := range entry.Attestations {
		if attestation.PredicateType == "" {
			return nil, fmt.Errorf("%w: attestation without a predicateType", errInvalidPolicy)
		}

		attestations = append(attestations, attestation.PredicateType)
	}

	return &authority{verifier: checker, label: label, source: source, attestations: attestations}, nil
}

// compileImagePattern turns an image pattern into a regular expression over
// normalized repository names.
//
// In a pattern "*" matches within one path segment and "**" matches across
// segments. A pattern that can never match a normalized name is an error:
//   - A pattern without a registry host. The Docker Hub image nginx is the
//     pattern docker.io/library/nginx.
//   - A pattern with a tag or digest.
//   - A pattern without a star that is not a repository's normalized name,
//     such as ghcr.io or docker.io/nginx.
//   - A pattern on the host index.docker.io, which is docker.io in a
//     normalized name.
//   - A pattern such as docker.io/*, since a Docker Hub name has two parts.
//   - A pattern such as * or ghcr.io*, since one star stops at the slash after
//     the registry host.
//   - A pattern with a star whose other characters cannot be part of a
//     repository name, such as ghcr.io/example/*/ with its trailing slash.
//
// Parameters:
//   - pattern: The pattern as written, such as ghcr.io/example/**.
//
// Returns:
//   - *regexp.Regexp: An expression that matches whole repository names.
//   - error: Non-nil if the pattern would never match a normalized name.
func compileImagePattern(pattern string) (*regexp.Regexp, error) {
	lowered := strings.ToLower(pattern)
	host, path, _ := strings.Cut(lowered, "/")

	switch {
	case !strings.ContainsAny(host, ".:*") && host != "localhost":
		return nil, fmt.Errorf(
			"%w: image pattern %q must start with a registry host, such as docker.io/library/nginx",
			errInvalidPolicy,
			pattern,
		)
	case strings.ContainsAny(path, ":@"):
		return nil, fmt.Errorf(
			"%w: image pattern %q must name repositories without a tag or digest",
			errInvalidPolicy,
			pattern,
		)
	case !strings.Contains(lowered, "*"):
		// A pattern without a star is the normalized name of one
		// repository.
		named, err := reference.ParseNormalizedNamed(lowered)
		if err != nil || path == "" {
			return nil, fmt.Errorf(
				"%w: image pattern %q must name a repository, such as %s/example/app, or use a star",
				errInvalidPolicy,
				pattern,
				host,
			)
		}

		if named.Name() != lowered {
			return nil, fmt.Errorf(
				"%w: image pattern %q must be written as %s",
				errInvalidPolicy,
				pattern,
				named.Name(),
			)
		}
	case path == "" && !strings.Contains(host, "**"):
		// A normalized name has a path after its registry host, and only two
		// stars match the slash between them.
		return nil, fmt.Errorf(
			"%w: image pattern %q matches no repository, since one star stops at the slash after the registry host. Use ** to match across it",
			errInvalidPolicy,
			pattern,
		)
	case host == "index.docker.io":
		return nil, fmt.Errorf(
			"%w: image pattern %q must use the registry host docker.io",
			errInvalidPolicy,
			pattern,
		)
	case host == "docker.io" && !strings.Contains(path, "/") && !strings.Contains(path, "**"):
		return nil, fmt.Errorf(
			"%w: image pattern %q matches no Docker Hub repository, whose names have two parts as in docker.io/library/*",
			errInvalidPolicy,
			pattern,
		)
	default:
	}

	// A pattern with stars can only match when it reads as a repository name
	// with a digit in place of each star. A digit is valid in every part of a
	// name, including the registry port.
	if strings.Contains(lowered, "*") {
		sample := strings.ReplaceAll(lowered, "*", "0")

		_, err := reference.ParseNormalizedNamed(sample)
		if err != nil {
			return nil, fmt.Errorf(
				"%w: image pattern %q matches no repository, since its other characters cannot be part of a repository name",
				errInvalidPolicy,
				pattern,
			)
		}
	}

	var expression strings.Builder

	expression.WriteString("^")

	for rest := lowered; rest != ""; {
		switch {
		case strings.HasPrefix(rest, "**"):
			expression.WriteString(".*")

			rest = rest[2:]
		case strings.HasPrefix(rest, "*"):
			expression.WriteString("[^/]*")

			rest = rest[1:]
		default:
			literal, _, _ := strings.Cut(rest, "*")
			expression.WriteString(regexp.QuoteMeta(literal))

			rest = rest[len(literal):]
		}
	}

	expression.WriteString("$")

	compiled, err := regexp.Compile(expression.String())
	if err != nil {
		return nil, fmt.Errorf("%w: image pattern %q: %w", errInvalidPolicy, pattern, err)
	}

	return compiled, nil
}
