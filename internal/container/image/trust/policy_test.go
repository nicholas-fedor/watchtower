package trust

import (
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"iter"
	"os"
	"path/filepath"
	"regexp"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	godigest "github.com/opencontainers/go-digest"

	"github.com/nicholas-fedor/watchtower/internal/registry/signature"
)

// testDigest is the digest of the image the policy tests verify.
var testDigest = godigest.FromString("image")

// errStub is the failure a stub verifier or source returns.
var errStub = errors.New("stub failure")

// stubVerifier is a [verifier] with fixed answers that records the predicate
// types it is asked about.
type stubVerifier struct {
	// signatureErr is the answer to a signature check.
	signatureErr error
	// attestationErrs holds the answer to an attestation check by predicate
	// type. A missing type passes.
	attestationErrs map[string]error
	// asked lists the checks in order, with the word signature for a
	// signature check.
	asked []string
}

// signature returns the fixed signature answer.
func (v *stubVerifier) signature(context.Context, godigest.Digest, Signatures) error {
	v.asked = append(v.asked, "signature")

	return v.signatureErr
}

// attestation returns the fixed answer for the predicate type.
func (v *stubVerifier) attestation(_ context.Context, _ godigest.Digest, predicateType string, _ Signatures) error {
	v.asked = append(v.asked, predicateType)

	return v.attestationErrs[predicateType]
}

// slowVerifier is a [verifier] whose signature check takes a second.
type slowVerifier struct{}

// signature waits a second and passes.
func (*slowVerifier) signature(context.Context, godigest.Digest, Signatures) error {
	time.Sleep(time.Second)

	return nil
}

// attestation passes.
func (*slowVerifier) attestation(context.Context, godigest.Digest, string, Signatures) error {
	return nil
}

// stubSource is a [Source] that records the repositories it is asked for.
type stubSource struct {
	// err fails every lookup when set.
	err error
	// repositories lists the requested repositories in order.
	repositories []string
}

// Signatures records the repository and returns no signatures.
func (s *stubSource) Signatures(_ context.Context, repository string) (Signatures, error) {
	s.repositories = append(s.repositories, repository)

	if s.err != nil {
		return nil, s.err
	}

	return &storedSignatures{bundles: nil, legacy: nil, bundlesRead: 0}, nil
}

// storedSignatures is a [Signatures] that serves fixed signatures and counts
// the bundles it hands out.
type storedSignatures struct {
	// bundles holds the Sigstore bundles by the predicate type they are
	// served for.
	bundles map[string][][]byte
	// legacy holds the legacy signatures.
	legacy []signature.LegacySignature
	// bundlesRead is how many bundles a caller took.
	bundlesRead int
	// bundlesErr ends the bundles with a failed registry read, or is nil.
	bundlesErr error
	// legacyErr ends the legacy signatures with a failed registry read, or
	// is nil.
	legacyErr error
}

// Bundles serves the bundles stored for the predicate type.
func (s *storedSignatures) Bundles(_ context.Context, predicateType string) iter.Seq2[[]byte, error] {
	return func(yield func([]byte, error) bool) {
		for _, content := range s.bundles[predicateType] {
			s.bundlesRead++

			if !yield(content, nil) {
				return
			}
		}

		if s.bundlesErr != nil {
			yield(nil, s.bundlesErr)
		}
	}
}

// LegacySignatures serves the stored legacy signatures.
func (s *storedSignatures) LegacySignatures(context.Context) iter.Seq2[signature.LegacySignature, error] {
	return func(yield func(signature.LegacySignature, error) bool) {
		for _, legacy := range s.legacy {
			if !yield(legacy, nil) {
				return
			}
		}

		if s.legacyErr != nil {
			yield(signature.LegacySignature{}, s.legacyErr)
		}
	}
}

// writePolicy writes a policy file into a temporary directory and returns
// its path.
func writePolicy(t *testing.T, content string) string {
	t.Helper()

	path := filepath.Join(t.TempDir(), "policy.yaml")
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))

	return path
}

// copyFixtures copies files from testdata into a directory, each to a target
// path below it.
func copyFixtures(t *testing.T, directory string, fixtures map[string]string) {
	t.Helper()

	for target, fixture := range fixtures {
		content, err := os.ReadFile(filepath.Join("testdata", fixture))
		require.NoError(t, err)
		require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(directory, target)), 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(directory, target), content, 0o600))
	}
}

// ruleFor returns a rule in enforce mode for one image pattern.
func ruleFor(t *testing.T, label, pattern string, authorities ...authority) rule {
	t.Helper()

	expression, err := compileImagePattern(pattern)
	require.NoError(t, err)

	return rule{label: label, images: []*regexp.Regexp{expression}, authorities: authorities, warn: false}
}

// signer returns an authority whose signature check gives a fixed answer.
func signer(label string, err error) authority {
	return authority{
		verifier:     &stubVerifier{signatureErr: err, attestationErrs: nil, asked: nil},
		label:        label,
		source:       "",
		attestations: nil,
	}
}

// TestLoadPolicy_invalid verifies that every kind of mistake in a policy file
// is refused when the file is loaded, with a message that describes the
// mistake.
func TestLoadPolicy_invalid(t *testing.T) {
	t.Parallel()

	const keyless = `
        keyless:
          issuer: https://issuer.example.com
          identity: release@example.com
`

	// A key for key exchange parses as a public key and cannot verify a
	// signature.
	exchange, err := ecdh.X25519().GenerateKey(rand.Reader)
	require.NoError(t, err)

	der, err := x509.MarshalPKIXPublicKey(exchange.PublicKey())
	require.NoError(t, err)

	exchangeKey := pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der})

	tests := map[string]struct {
		content string
		want    string
	}{
		"unknown key": {
			content: "rules: []\nextra: true\n",
			want:    "extra",
		},
		"duplicate key": {
			content: "rules: []\nrules: []\n",
			want:    "rules",
		},
		"wrong type": {
			content: "rules: yes\n",
			want:    "cannot construct",
		},
		"no rules": {
			content: "trustRoots: {}\n",
			want:    "no rules",
		},
		"no images": {
			content: "rules:\n  - authorities:\n      -" + keyless,
			want:    "policy.yaml: rule 1: invalid image signature policy: no images",
		},
		"no authorities": {
			content: "rules:\n  - images: [ghcr.io/example/*]\n",
			want:    "no authorities",
		},
		"unknown mode": {
			content: "rules:\n  - images: [ghcr.io/example/*]\n    mode: audit\n    authorities:\n      -" + keyless,
			want:    `mode "audit"`,
		},
		"pattern without a registry host": {
			content: "rules:\n  - images: [nginx]\n    authorities:\n      -" + keyless,
			want:    `image pattern "nginx" must start with a registry host`,
		},
		"pattern with a tag": {
			content: "rules:\n  - images: ['ghcr.io/example/*:latest']\n    authorities:\n      -" + keyless,
			want:    `image pattern "ghcr.io/example/*:latest" must name repositories without a tag or digest`,
		},
		"pattern that is not a normalized name": {
			content: "rules:\n  - images: [docker.io/nginx]\n    authorities:\n      -" + keyless,
			want:    `image pattern "docker.io/nginx" must be written as docker.io/library/nginx`,
		},
		"pattern on a Docker Hub alias": {
			content: "rules:\n  - images: [index.docker.io/library/nginx]\n    authorities:\n      -" + keyless,
			want:    `image pattern "index.docker.io/library/nginx" must be written as docker.io/library/nginx`,
		},
		"wildcard pattern on a Docker Hub alias": {
			content: "rules:\n  - images: ['index.docker.io/library/*']\n    authorities:\n      -" + keyless,
			want:    `image pattern "index.docker.io/library/*" must use the registry host docker.io`,
		},
		"wildcard pattern with one Docker Hub part": {
			content: "rules:\n  - images: ['docker.io/*']\n    authorities:\n      -" + keyless,
			want:    `image pattern "docker.io/*" matches no Docker Hub repository`,
		},
		"wildcard pattern of one star": {
			content: "rules:\n  - images: ['*']\n    authorities:\n      -" + keyless,
			want:    `image pattern "*" matches no repository`,
		},
		"wildcard pattern without a path": {
			content: "rules:\n  - images: ['ghcr.io*']\n    authorities:\n      -" + keyless,
			want:    `image pattern "ghcr.io*" matches no repository`,
		},
		"wildcard pattern with a trailing slash": {
			content: "rules:\n  - images: ['ghcr.io/example/*/']\n    authorities:\n      -" + keyless,
			want:    `image pattern "ghcr.io/example/*/" matches no repository`,
		},
		"wildcard pattern of two stars and a slash": {
			content: "rules:\n  - images: ['**/']\n    authorities:\n      -" + keyless,
			want:    `image pattern "**/" matches no repository`,
		},
		"wildcard pattern with an empty path segment": {
			content: "rules:\n  - images: ['ghcr.io//app*']\n    authorities:\n      -" + keyless,
			want:    `image pattern "ghcr.io//app*" matches no repository`,
		},
		"wildcard pattern that is no repository name": {
			content: "rules:\n  - images: ['registry.example.com/a+b*']\n    authorities:\n      -" + keyless,
			want:    `image pattern "registry.example.com/a+b*" matches no repository`,
		},
		"pattern that is only a registry host": {
			content: "rules:\n  - images: [ghcr.io]\n    authorities:\n      -" + keyless,
			want:    `image pattern "ghcr.io" must name a repository, such as ghcr.io/example/app, or use a star`,
		},
		"pattern that is no repository name": {
			content: "rules:\n  - images: ['registry.example.com/a+b']\n    authorities:\n      -" + keyless,
			want:    `image pattern "registry.example.com/a+b" must name a repository`,
		},
		"key on a trust root without a transparency log": {
			content: "trustRoots: {unlogged: unlogged-root.json}\nrules:\n  - images: [ghcr.io/example/*]\n    authorities:\n      - {key: {path: key.pub}, trustRoot: unlogged}\n",
			want:    `trustRoot "unlogged": trust root has no transparency log`,
		},
		"neither key nor keyless": {
			content: "rules:\n  - images: [ghcr.io/example/*]\n    authorities:\n      - name: empty\n",
			want:    "empty: invalid image signature policy: neither key nor keyless is set",
		},
		"key and keyless": {
			content: "rules:\n  - images: [ghcr.io/example/*]\n    authorities:\n      - key: {path: key.pub}" + keyless,
			want:    "both key and keyless are set",
		},
		"keyless without an issuer": {
			content: "rules:\n  - images: [ghcr.io/example/*]\n    authorities:\n      - keyless: {identity: release@example.com}\n",
			want:    "exactly one of issuer and issuerRegexp",
		},
		"identity in both forms": {
			content: "rules:\n  - images: [ghcr.io/example/*]\n    authorities:\n      - keyless: {issuer: https://issuer.example.com, identity: a, identityRegexp: a}\n",
			want:    "exactly one of identity and identityRegexp",
		},
		"invalid regular expression": {
			content: "rules:\n  - images: [ghcr.io/example/*]\n    authorities:\n      - keyless: {issuer: https://issuer.example.com, identityRegexp: '('}\n",
			want:    "identityRegexp",
		},
		"regular expression that escapes its anchors": {
			content: "rules:\n  - images: [ghcr.io/example/*]\n    authorities:\n      - keyless: {issuer: https://issuer.example.com, identityRegexp: 'a)|(b'}\n",
			want:    "identityRegexp",
		},
		"issuer expression that escapes its anchors": {
			content: "rules:\n  - images: [ghcr.io/example/*]\n    authorities:\n      - keyless: {issuerRegexp: 'a)|(b', identity: a}\n",
			want:    "issuerRegexp",
		},
		"claim without a value": {
			content: "rules:\n  - images: [ghcr.io/example/*]\n    authorities:\n      - keyless: {issuer: https://issuer.example.com, identity: a, claims: {sourceRepositoryURI: ''}}\n",
			want:    "claims: sourceRepositoryURI has no value",
		},
		"unknown claim": {
			content: "rules:\n  - images: [ghcr.io/example/*]\n    authorities:\n      - keyless: {issuer: https://issuer.example.com, identity: a, claims: {repository: app}}\n",
			want:    "claims",
		},
		"transparencyLog on keyless": {
			content: "rules:\n  - images: [ghcr.io/example/*]\n    authorities:\n      - transparencyLog: false" + keyless,
			want:    "transparencyLog applies to a key",
		},
		"undefined trust root": {
			content: "rules:\n  - images: [ghcr.io/example/*]\n    authorities:\n      - trustRoot: internal" + keyless,
			want:    `trustRoot "internal" is not defined`,
		},
		"trust root with transparencyLog off": {
			content: "trustRoots: {pinned: trusted-root.json}\nrules:\n  - images: [ghcr.io/example/*]\n    authorities:\n      - {key: {path: key.pub}, trustRoot: pinned, transparencyLog: false}\n",
			want:    "trustRoot has no effect",
		},
		"trust root that cannot date a signature": {
			content: "trustRoots: {undated: undated-root.json}\nrules:\n  - images: [ghcr.io/example/*]\n    authorities:\n      - trustRoot: undated" + keyless,
			want:    `trustRoot "undated": trust root has neither a transparency log nor a timestamp authority`,
		},
		"missing trust root file": {
			content: "trustRoots: {internal: missing.json}\nrules: []\n",
			want:    "trust root internal",
		},
		"trust root file that is no trusted root": {
			content: "trustRoots: {internal: key.pub}\nrules: []\n",
			want:    "trust root internal",
		},
		"source that is no repository": {
			content: "rules:\n  - images: [ghcr.io/example/*]\n    authorities:\n      - source: registry.example.com/Signatures" + keyless,
			want:    `source "registry.example.com/Signatures"`,
		},
		"key of an unsupported type": {
			content: "rules:\n  - images: [ghcr.io/example/*]\n    authorities:\n      - key: {path: x25519.pub}\n",
			want:    "key:",
		},
		"missing key file": {
			content: "rules:\n  - images: [ghcr.io/example/*]\n    authorities:\n      - key: {path: missing.pub}\n",
			want:    "missing.pub",
		},
		"key that is no PEM": {
			content: "rules:\n  - images: [ghcr.io/example/*]\n    authorities:\n      - key: {data: not a key}\n",
			want:    "key:",
		},
		"key by path and data": {
			content: "rules:\n  - images: [ghcr.io/example/*]\n    authorities:\n      - key: {path: key.pub, data: pem}\n",
			want:    "both path and data",
		},
		"empty key": {
			content: "rules:\n  - images: [ghcr.io/example/*]\n    authorities:\n      - key: {}\n",
			want:    "neither path nor data",
		},
		"source with a tag": {
			content: "rules:\n  - images: [ghcr.io/example/*]\n    authorities:\n      - source: registry.example.com/signatures:latest" + keyless,
			want:    "without a tag or digest",
		},
		"attestation without a predicate type": {
			content: "rules:\n  - images: [ghcr.io/example/*]\n    authorities:\n      - attestations: [{}]" + keyless,
			want:    "attestation without a predicateType",
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			path := writePolicy(t, test.content)
			copyFixtures(t, filepath.Dir(path), map[string]string{
				"trusted-root.json":  "trusted-root.json",
				"undated-root.json":  "undated-root.json",
				"unlogged-root.json": "unlogged-root.json",
				"key.pub":            "key.pub",
			})
			require.NoError(t, os.WriteFile(filepath.Join(filepath.Dir(path), "x25519.pub"), exchangeKey, 0o600))

			_, err := LoadPolicy(path)
			require.ErrorIs(t, err, errInvalidPolicy)
			assert.ErrorContains(t, err, test.want)
		})
	}

	t.Run("missing file", func(t *testing.T) {
		t.Parallel()

		_, err := LoadPolicy(filepath.Join(t.TempDir(), "missing.yaml"))
		require.ErrorIs(t, err, errInvalidPolicy)
		require.ErrorIs(t, err, os.ErrNotExist)
	})
}

// TestLoadPolicy_relativePaths verifies that a key path and a trust root path
// resolve against the policy file's directory.
func TestLoadPolicy_relativePaths(t *testing.T) {
	t.Parallel()

	path := writePolicy(t, `
trustRoots:
  pinned: roots/trusted-root.json
rules:
  - images: ["ghcr.io/example/**"]
    mode: warn
    authorities:
      - name: release key
        key:
          path: keys/key.pub
        trustRoot: pinned
        source: registry.example.com/signatures/app
        attestations:
          - predicateType: https://slsa.dev/provenance/v1
`)

	copyFixtures(t, filepath.Dir(path), map[string]string{
		"roots/trusted-root.json": "trusted-root.json",
		"keys/key.pub":            "key.pub",
	})

	policy, err := LoadPolicy(path)
	require.NoError(t, err)
	require.Len(t, policy.rules, 1)

	loaded := policy.rules[0]
	assert.True(t, loaded.warn)
	require.Len(t, loaded.authorities, 1)
	assert.Equal(t, "release key", loaded.authorities[0].label)
	assert.Equal(t, "registry.example.com/signatures/app", loaded.authorities[0].source)
	assert.Equal(t, []string{"https://slsa.dev/provenance/v1"}, loaded.authorities[0].attestations)
}

// Test_compileImagePattern verifies which repositories a pattern matches.
// One star stays within a path segment and two stars cross segments.
func Test_compileImagePattern(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		pattern string
		matches []string
		misses  []string
	}{
		"exact repository": {
			pattern: "docker.io/library/nginx",
			matches: []string{"docker.io/library/nginx"},
			misses:  []string{"docker.io/library/nginx-unprivileged", "mirror.example.com/docker.io/library/nginx"},
		},
		"single star": {
			pattern: "ghcr.io/example/*",
			matches: []string{"ghcr.io/example/app"},
			misses:  []string{"ghcr.io/example/team/app", "ghcr.io/example", "ghcr.io/example-fork/app"},
		},
		"double star": {
			pattern: "ghcr.io/example/**",
			matches: []string{"ghcr.io/example/app", "ghcr.io/example/team/app"},
			misses:  []string{"ghcr.io/example-fork/app"},
		},
		"star within a segment": {
			pattern: "registry.example.com/team-*/app",
			matches: []string{"registry.example.com/team-a/app"},
			misses:  []string{"registry.example.com/team-a/b/app"},
		},
		"every image": {
			pattern: "**",
			matches: []string{"docker.io/library/nginx", "localhost:5000/app"},
			misses:  nil,
		},
		"registry with a port": {
			pattern: "localhost:5000/*",
			matches: []string{"localhost:5000/app"},
			misses:  []string{"localhost:5001/app"},
		},
		"case of the pattern": {
			pattern: "GHCR.io/Example/*",
			matches: []string{"ghcr.io/example/app"},
			misses:  nil,
		},
		"regular expression characters": {
			pattern: "registry.example.com/a.b",
			matches: []string{"registry.example.com/a.b"},
			misses:  []string{"registry.example.com/axb", "registryxexample.com/a.b"},
		},
		"every Docker Hub image": {
			pattern: "docker.io/**",
			matches: []string{"docker.io/library/nginx", "docker.io/example/app"},
			misses:  []string{"ghcr.io/example/app"},
		},
		"Docker Hub library images": {
			pattern: "docker.io/library/*",
			matches: []string{"docker.io/library/nginx"},
			misses:  []string{"docker.io/example/app"},
		},
		"star in the registry host": {
			pattern: "*.example.com:5000/team/**",
			matches: []string{"registry.example.com:5000/team/app", "mirror.example.com:5000/team/a/b"},
			misses:  []string{"example.com:5000/team/app"},
		},
		"two stars for the registry host": {
			pattern: "**:5000/app",
			matches: []string{"registry.example.com:5000/app"},
			misses:  []string{"registry.example.com:5001/app"},
		},
		"stars beside separators": {
			pattern: "ghcr.io/example/app-*_v*",
			matches: []string{"ghcr.io/example/app-web_v2"},
			misses:  []string{"ghcr.io/example/app-web"},
		},
		"star for the registry port": {
			pattern: "registry.example.com:*/app",
			matches: []string{"registry.example.com:5000/app", "registry.example.com:443/app"},
			misses:  []string{"registry.example.com/app", "mirror.example.com:5000/app"},
		},
		"star for part of the registry port": {
			pattern: "registry.example.com:50*/app",
			matches: []string{"registry.example.com:5000/app", "registry.example.com:50/app"},
			misses:  []string{"registry.example.com:6000/app"},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			expression, err := compileImagePattern(test.pattern)
			require.NoError(t, err)

			for _, repository := range test.matches {
				assert.True(t, expression.MatchString(repository), "should match %s", repository)
			}

			for _, repository := range test.misses {
				assert.False(t, expression.MatchString(repository), "should not match %s", repository)
			}
		})
	}
}

// TestPolicy_Verify verifies how rules and authorities combine. Every
// matching rule must pass, one authority passes a rule, a failed rule in warn
// mode only warns and an image outside every rule's patterns is not judged.
func TestPolicy_Verify(t *testing.T) {
	t.Parallel()

	warnRule := ruleFor(t, "rule 2", "ghcr.io/**", signer("auditor", errStub))
	warnRule.warn = true

	tests := map[string]struct {
		rules        []rule
		image        string
		wantMatched  bool
		wantWarnings int
		wantErr      string
	}{
		"no rule matches": {
			rules: []rule{ruleFor(t, "rule 1", "ghcr.io/example/*", signer("signer", errStub))},
			image: "nginx:1.27",
		},
		"short name is a Docker Hub library image": {
			rules:       []rule{ruleFor(t, "rule 1", "docker.io/library/nginx", signer("signer", nil))},
			image:       "nginx:1.27",
			wantMatched: true,
		},
		"Docker Hub host in another letter case": {
			rules:       []rule{ruleFor(t, "rule 1", "docker.io/library/nginx", signer("signer", errStub))},
			image:       "DOCKER.IO/nginx:1.27",
			wantMatched: true,
			wantErr:     "rule 1: signer: stub failure",
		},
		"registry host in another letter case": {
			rules:       []rule{ruleFor(t, "rule 1", "ghcr.io/example/*", signer("signer", errStub))},
			image:       "GHCR.IO/example/app:1.0",
			wantMatched: true,
			wantErr:     "rule 1: signer: stub failure",
		},
		"one authority is enough": {
			rules: []rule{
				ruleFor(t, "rule 1", "ghcr.io/example/*", signer("old key", errStub), signer("new key", nil)),
			},
			image:       "ghcr.io/example/app:1.0",
			wantMatched: true,
		},
		"every authority fails": {
			rules: []rule{
				ruleFor(t, "rule 1", "ghcr.io/example/*", signer("old key", errStub), signer("new key", errStub)),
			},
			image:       "ghcr.io/example/app:1.0",
			wantMatched: true,
			wantErr:     "rule 1: old key: stub failure\nnew key: stub failure",
		},
		"every matching rule must pass": {
			rules: []rule{
				ruleFor(t, "rule 1", "ghcr.io/example/*", signer("publisher", nil)),
				ruleFor(t, "rule 2", "ghcr.io/**", signer("auditor", errStub)),
			},
			image:       "ghcr.io/example/app:1.0",
			wantMatched: true,
			wantErr:     "rule 2: auditor: stub failure",
		},
		"a failed rule in warn mode warns": {
			rules: []rule{
				ruleFor(t, "rule 1", "ghcr.io/example/*", signer("publisher", nil)),
				warnRule,
			},
			image:        "ghcr.io/example/app:1.0",
			wantMatched:  true,
			wantWarnings: 1,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			policy := &Policy{rules: test.rules}

			result, err := policy.Verify(t.Context(), test.image, testDigest.String(), &stubSource{})

			assert.Equal(t, test.wantMatched, result.Matched)
			assert.Len(t, result.Warnings, test.wantWarnings)

			if test.wantErr == "" {
				require.NoError(t, err)

				return
			}

			require.ErrorIs(t, err, ErrUnverified)
			assert.ErrorContains(t, err, test.wantErr)
		})
	}
}

// TestPolicy_Verify_inputs verifies that an image reference that cannot be
// parsed is an error, that a missing digest fails only an image a rule
// matches and that a failed signature lookup fails the authority.
func TestPolicy_Verify_inputs(t *testing.T) {
	t.Parallel()

	policy := &Policy{
		rules: []rule{ruleFor(t, "rule 1", "ghcr.io/example/*", signer("signer", nil))},
	}

	// Only a registry host is read without regard to case. An uppercase
	// repository path is as invalid as before.
	for _, image := range []string{"NOT AN IMAGE", "ghcr.io/Example/app"} {
		_, err := policy.Verify(t.Context(), image, testDigest.String(), &stubSource{})
		require.ErrorIs(t, err, errInvalidImage, image)
		require.NotErrorIs(t, err, ErrUnverified, image)
	}

	result, err := policy.Verify(t.Context(), "nginx", "", &stubSource{})
	require.NoError(t, err)
	assert.False(t, result.Matched)

	result, err = policy.Verify(t.Context(), "ghcr.io/example/app", "", &stubSource{})
	require.ErrorIs(t, err, ErrUnverified)
	require.ErrorIs(t, err, errNoDigest)
	assert.True(t, result.Matched)

	_, err = policy.Verify(t.Context(), "ghcr.io/example/app", "latest", &stubSource{})
	require.ErrorIs(t, err, ErrUnverified)
	require.ErrorIs(t, err, errInvalidImage)

	_, err = policy.Verify(t.Context(), "ghcr.io/example/app", testDigest.String(), &stubSource{err: errStub})
	require.ErrorIs(t, err, ErrUnverified)
	assert.ErrorContains(t, err, "signer: signature lookup: stub failure")
}

// TestPolicy_Verify_opensEachRepositoryOnce verifies that the authorities and
// rules of one verification share a repository's signatures, and that a
// repository that failed to open is not tried again.
func TestPolicy_Verify_opensEachRepositoryOnce(t *testing.T) {
	t.Parallel()

	elsewhere := signer("mirror", errStub)
	elsewhere.source = "registry.example.com/signatures"

	policy := &Policy{rules: []rule{
		ruleFor(t, "rule 1", "ghcr.io/example/*", signer("old key", errStub), elsewhere, signer("new key", nil)),
		ruleFor(t, "rule 2", "ghcr.io/**", signer("auditor", nil)),
	}}

	source := &stubSource{}

	_, err := policy.Verify(t.Context(), "ghcr.io/example/app", testDigest.String(), source)
	require.NoError(t, err)
	assert.Equal(t, []string{"", "registry.example.com/signatures"}, source.repositories)

	// A repository that fails to open is asked for once, by the rule's first
	// authority that reads it.
	unreadable := &Policy{rules: []rule{
		ruleFor(t, "rule 1", "ghcr.io/example/*", signer("old key", nil), signer("new key", nil)),
	}}
	failing := &stubSource{err: errStub}

	_, err = unreadable.Verify(t.Context(), "ghcr.io/example/app", testDigest.String(), failing)
	require.ErrorIs(t, err, ErrUnverified)
	assert.Equal(t, []string{""}, failing.repositories)
}

// TestPolicy_Verify_remembersVerifiedDigests verifies what a policy remembers.
// A digest that passed its rules is not checked again for a day and is
// forgotten after it. A failure and a warning are checked again every time,
// and another digest or repository is checked on its own.
func TestPolicy_Verify_remembersVerifiedDigests(t *testing.T) {
	t.Parallel()

	const image = "ghcr.io/example/app"

	otherDigest := godigest.FromString("other image").String()

	synctest.Test(t, func(t *testing.T) {
		policy := &Policy{rules: []rule{ruleFor(t, "rule 1", "ghcr.io/example/*", signer("signer", nil))}}
		source := &stubSource{}

		verify := func(image, digest string) {
			t.Helper()

			result, err := policy.Verify(t.Context(), image, digest, source)
			require.NoError(t, err)
			assert.True(t, result.Matched)
		}

		verify(image, testDigest.String())
		verify(image+":latest", testDigest.String())
		assert.Len(t, source.repositories, 1)

		verify(image, otherDigest)
		verify("ghcr.io/example/other", testDigest.String())
		assert.Len(t, source.repositories, 3)

		time.Sleep(verifiedMaxAge - time.Second)
		verify(image, testDigest.String())
		assert.Len(t, source.repositories, 3)

		time.Sleep(time.Second)
		verify(image, testDigest.String())
		assert.Len(t, source.repositories, 4)

		// Recording that digest dropped the two whose day was over.
		remembered := 0

		policy.verified.Range(func(_, _ any) bool {
			remembered++

			return true
		})

		assert.Equal(t, 1, remembered)
	})

	warnRule := ruleFor(t, "rule 1", "ghcr.io/example/*", signer("signer", errStub))
	warnRule.warn = true

	for name, policy := range map[string]*Policy{
		"failure": {rules: []rule{ruleFor(t, "rule 1", "ghcr.io/example/*", signer("signer", errStub))}},
		"warning": {rules: []rule{warnRule}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			source := &stubSource{}

			for range 2 {
				result, _ := policy.Verify(t.Context(), image, testDigest.String(), source)
				assert.True(t, result.Matched)
			}

			assert.Len(t, source.repositories, 2)
		})
	}
}

// TestPolicy_Verify_sharesConcurrentChecks verifies that concurrent callers
// for one digest share one check.
func TestPolicy_Verify_sharesConcurrentChecks(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		slow := signer("signer", nil)
		slow.verifier = &slowVerifier{}

		policy := &Policy{rules: []rule{ruleFor(t, "rule 1", "ghcr.io/example/*", slow)}}
		source := &stubSource{}

		var waiting sync.WaitGroup

		for range 5 {
			waiting.Go(func() {
				result, err := policy.Verify(t.Context(), "ghcr.io/example/app", testDigest.String(), source)
				assert.NoError(t, err) //nolint:testifylint // A require in a goroutine cannot stop the test.
				assert.True(t, result.Matched)
			})
		}

		waiting.Wait()
		assert.Len(t, source.repositories, 1)
	})
}

// TestAuthority_verify verifies that an authority without attestations checks
// the image's signature, that one with attestations requires each of them and
// no signature, and that the signatures are read from the authority's source.
func TestAuthority_verify(t *testing.T) {
	t.Parallel()

	const (
		provenance = "https://slsa.dev/provenance/v1"
		sbom       = "https://spdx.dev/Document"
	)

	t.Run("signature", func(t *testing.T) {
		t.Parallel()

		checker := &stubVerifier{}
		source := &stubSource{}
		signing := authority{verifier: checker, label: "signer", source: "registry.example.com/signatures"}

		require.NoError(t, signing.verify(t.Context(), testDigest, source))
		assert.Equal(t, []string{"signature"}, checker.asked)
		assert.Equal(t, []string{"registry.example.com/signatures"}, source.repositories)
	})

	t.Run("every attestation", func(t *testing.T) {
		t.Parallel()

		checker := &stubVerifier{signatureErr: errStub}
		attesting := authority{verifier: checker, label: "builder", attestations: []string{provenance, sbom}}

		require.NoError(t, attesting.verify(t.Context(), testDigest, &stubSource{}))
		assert.Equal(t, []string{provenance, sbom}, checker.asked)
	})

	t.Run("missing attestation", func(t *testing.T) {
		t.Parallel()

		checker := &stubVerifier{attestationErrs: map[string]error{sbom: errStub}}
		attesting := authority{verifier: checker, label: "builder", attestations: []string{provenance, sbom}}

		err := attesting.verify(t.Context(), testDigest, &stubSource{})
		require.ErrorIs(t, err, errStub)
		assert.ErrorContains(t, err, "attestation "+sbom)
	})
}
