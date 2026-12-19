package trust

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sigstore/sigstore-go/pkg/root"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v4"

	godigest "github.com/opencontainers/go-digest"

	"github.com/nicholas-fedor/watchtower/internal/registry/signature"
)

// The fixtures in testdata are real signatures read from public registries,
// with the public Sigstore trust root they verify against:
//   - keyless-signature.bundle.json: a Cosign bundle of a Watchtower release
//     image, signed by its GitHub Actions release workflow.
//   - key-signature.bundle.json and provenance.bundle.json: the key signature
//     and the SLSA provenance attestation of a Fulcio release image.
//   - key.pub: the Fulcio release key.
//   - legacy-signature.json: a signature of a Cosign release image stored
//     under its .sig tag.
const (
	keylessImage = godigest.Digest("sha256:9d46211c4dcdb089b8a7e5245feb4be86e5c7c8ea099c13366cbd73db46106b6")
	keyImage     = godigest.Digest("sha256:cf274d8fac5815d819470b14f822dfd51c2cd92cf5e5e7045a5b4638a0a5096f")
	legacyImage  = godigest.Digest("sha256:b29487e48205d875c324c79583e2806d9d269c0fa299e0861bbec023d8430c8b")

	githubIssuer       = "https://token.actions.githubusercontent.com"
	slsaPredicateType  = "https://slsa.dev/provenance/v1"
	watchtowerWorkflow = `https://github\.com/nicholas-fedor/watchtower/\.github/workflows/build\.yaml@refs/tags/v.*`
)

// errOffline fails the public trust root fetch in tests that must not use it.
var errOffline = errors.New("offline")

// fixture reads a file from testdata.
func fixture(t *testing.T, name string) []byte {
	t.Helper()

	content, err := os.ReadFile(filepath.Join("testdata", name))
	require.NoError(t, err)

	return content
}

// pinnedRoot returns the public Sigstore trust root stored in testdata.
func pinnedRoot(t *testing.T) root.TrustedMaterial {
	t.Helper()

	pinned, err := root.NewTrustedRootFromJSON(fixture(t, "trusted-root.json"))
	require.NoError(t, err)

	return pinned
}

// offlineRoots returns trust roots read from files by name, with the pinned
// trust root as the public one. Without the pinned one, a fetch of the public
// trust root fails, which shows a test that it was used.
func offlineRoots(t *testing.T, paths map[string]string, public root.TrustedMaterial) *trustRoots {
	t.Helper()

	roots, err := loadTrustRoots(paths)
	require.NoError(t, err)

	roots.public.fetch = func() (root.TrustedMaterial, error) {
		if public == nil {
			return nil, errOffline
		}

		return public, nil
	}

	return roots
}

// verifierWith returns the verifier of one authority of a policy file. The
// authority's key path is read from testdata.
func verifierWith(t *testing.T, roots *trustRoots, authorityYAML string) verifier {
	t.Helper()

	var entry authorityFile

	require.NoError(t, yaml.Load([]byte(authorityYAML), &entry, yaml.WithKnownFields()))

	if entry.Key != nil && entry.Key.Path != "" {
		entry.Key.Path = filepath.Join("testdata", entry.Key.Path)
	}

	checker, err := newSigstoreVerifier(&entry, roots)
	require.NoError(t, err)

	return checker
}

// verifierFor returns the verifier of one authority of a policy file, with
// the pinned trust root as the public one.
func verifierFor(t *testing.T, authorityYAML string) verifier {
	t.Helper()

	return verifierWith(t, offlineRoots(t, nil, pinnedRoot(t)), authorityYAML)
}

// bundlesFor returns stored signatures that serve one bundle fixture for a
// predicate type.
func bundlesFor(t *testing.T, predicateType, name string) *storedSignatures {
	t.Helper()

	return &storedSignatures{
		bundles:     map[string][][]byte{predicateType: {fixture(t, name)}},
		legacy:      nil,
		bundlesRead: 0,
	}
}

// legacyFixture returns the legacy signature stored in testdata.
func legacyFixture(t *testing.T) signature.LegacySignature {
	t.Helper()

	var stored struct {
		Signature   string `json:"signature"`
		Certificate string `json:"certificate"`
		Bundle      string `json:"bundle"`
		Timestamp   string `json:"timestamp"`
		Payload     string `json:"payload"`
	}

	require.NoError(t, json.Unmarshal(fixture(t, "legacy-signature.json"), &stored))

	return signature.LegacySignature{
		Signature:   stored.Signature,
		Certificate: stored.Certificate,
		Bundle:      stored.Bundle,
		Timestamp:   stored.Timestamp,
		Payload:     []byte(stored.Payload),
	}
}

// TestSigstoreVerifier_signature_keyless verifies a real keyless bundle
// against identities that do and do not describe its signer, and against
// another image's digest.
func TestSigstoreVerifier_signature_keyless(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		authority string
		image     godigest.Digest
		wantErr   string
	}{
		"identity by regular expression": {
			authority: "keyless: {issuer: " + githubIssuer + ", identityRegexp: '" + watchtowerWorkflow + "'}",
			image:     keylessImage,
		},
		"exact identity": {
			authority: "keyless: {issuer: " + githubIssuer + ", identity: 'https://github.com/nicholas-fedor/watchtower/.github/workflows/build.yaml@refs/tags/v1.25.1'}",
			image:     keylessImage,
		},
		"issuer by regular expression and claims": {
			authority: "keyless: {issuerRegexp: 'https://token\\.actions\\..*', identityRegexp: '.*', claims: {sourceRepositoryURI: 'https://github.com/nicholas-fedor/watchtower', runnerEnvironment: github-hosted}}",
			image:     keylessImage,
		},
		"another repository's workflow": {
			authority: "keyless: {issuer: " + githubIssuer + ", identityRegexp: 'https://github\\.com/someone-else/.*'}",
			image:     keylessImage,
			wantErr:   "expected SAN value to match regex",
		},
		"regular expression that matches only a part": {
			authority: "keyless: {issuer: " + githubIssuer + ", identityRegexp: 'nicholas-fedor/watchtower'}",
			image:     keylessImage,
			wantErr:   "expected SAN value to match regex",
		},
		"another issuer": {
			authority: "keyless: {issuer: https://accounts.google.com, identityRegexp: '.*'}",
			image:     keylessImage,
			wantErr:   "issuer",
		},
		"another claim value": {
			authority: "keyless: {issuer: " + githubIssuer + ", identityRegexp: '.*', claims: {sourceRepositoryURI: 'https://github.com/nicholas-fedor/other'}}",
			image:     keylessImage,
			wantErr:   "SourceRepositoryURI",
		},
		"another image": {
			authority: "keyless: {issuer: " + githubIssuer + ", identityRegexp: '.*'}",
			image:     keyImage,
			wantErr:   "no valid signature among 1 stored",
		},
		"a key where the image is signed keyless": {
			authority: "key: {path: key.pub}",
			image:     keylessImage,
			wantErr:   "no valid signature among 1 stored",
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			stored := bundlesFor(t, cosignSignPredicateType, "keyless-signature.bundle.json")

			err := verifierFor(t, test.authority).signature(t.Context(), test.image, stored)
			if test.wantErr == "" {
				require.NoError(t, err)

				return
			}

			require.ErrorIs(t, err, errNoSignature)
			assert.ErrorContains(t, err, test.wantErr)
		})
	}
}

// TestSigstoreVerifier_signature_key verifies a real key-signed bundle with
// and without the transparency log requirement, and against another key.
func TestSigstoreVerifier_signature_key(t *testing.T) {
	t.Parallel()

	otherKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)

	der, err := x509.MarshalPKIXPublicKey(&otherKey.PublicKey)
	require.NoError(t, err)

	otherPEM := base64.StdEncoding.EncodeToString(der)

	tests := map[string]struct {
		authority string
		wantErr   bool
	}{
		"key with the transparency log": {authority: "key: {path: key.pub}"},
		"key without the transparency log": {
			authority: "{key: {path: key.pub}, transparencyLog: false}",
		},
		"another key": {
			authority: "{key: {data: \"-----BEGIN PUBLIC KEY-----\\n" + otherPEM + "\\n-----END PUBLIC KEY-----\\n\"}, transparencyLog: false}",
			wantErr:   true,
		},
		"an identity where the image is signed with a key": {
			authority: "keyless: {issuerRegexp: '.*', identityRegexp: '.*'}",
			wantErr:   true,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			stored := bundlesFor(t, cosignSignPredicateType, "key-signature.bundle.json")

			err := verifierFor(t, test.authority).signature(t.Context(), keyImage, stored)
			if test.wantErr {
				require.ErrorIs(t, err, errNoSignature)

				return
			}

			require.NoError(t, err)
		})
	}
}

// TestSigstoreVerifier_signature_none verifies that an image without stored
// signatures fails with a reason that says so.
func TestSigstoreVerifier_signature_none(t *testing.T) {
	t.Parallel()

	err := verifierFor(t, "key: {path: key.pub}").
		signature(t.Context(), keyImage, &storedSignatures{})
	require.ErrorIs(t, err, errNoSignature)
	assert.ErrorContains(t, err, "none stored")
}

// TestSigstoreVerifier_attestation verifies a real provenance attestation,
// and that a valid bundle of another statement kind does not count, since a
// bundle's declared predicate type is not signed.
func TestSigstoreVerifier_attestation(t *testing.T) {
	t.Parallel()

	builder := "keyless: {issuer: " + githubIssuer + ", identityRegexp: 'https://github\\.com/sigstore/fulcio/.*'}"

	err := verifierFor(t, builder).attestation(t.Context(), keyImage, slsaPredicateType,
		bundlesFor(t, slsaPredicateType, "provenance.bundle.json"))
	require.NoError(t, err)

	err = verifierFor(t, "key: {path: key.pub}").attestation(t.Context(), keyImage, slsaPredicateType,
		bundlesFor(t, slsaPredicateType, "key-signature.bundle.json"))
	require.ErrorIs(t, err, errWrongStatement)

	err = verifierFor(t, builder).signature(t.Context(), keyImage,
		bundlesFor(t, cosignSignPredicateType, "provenance.bundle.json"))
	require.ErrorIs(t, err, errWrongStatement)

	err = verifierFor(t, builder).attestation(t.Context(), keyImage, slsaPredicateType,
		&storedSignatures{})
	require.ErrorIs(t, err, errNoSignature)
}

// TestSigstoreVerifier_signature_legacy verifies a real signature stored under
// a .sig tag against its signer, another signer and another image.
func TestSigstoreVerifier_signature_legacy(t *testing.T) {
	t.Parallel()

	const releaseIdentity = "keyless: {issuer: https://accounts.google.com, identity: keyless@projectsigstore.iam.gserviceaccount.com}"

	stored := &storedSignatures{legacy: []signature.LegacySignature{legacyFixture(t)}}

	require.NoError(t, verifierFor(t, releaseIdentity).signature(t.Context(), legacyImage, stored))

	err := verifierFor(t, "keyless: {issuer: https://accounts.google.com, identity: nobody@example.com}").
		signature(t.Context(), legacyImage, stored)
	require.ErrorIs(t, err, errNoSignature)
	require.ErrorContains(t, err, "expected SAN value")

	// The signature is valid, but its payload is for the Cosign image.
	err = verifierFor(t, releaseIdentity).signature(t.Context(), keyImage, stored)
	require.ErrorIs(t, err, errWrongImage)

	withoutCertificate := legacyFixture(t)
	withoutCertificate.Certificate = ""

	err = verifierFor(t, releaseIdentity).signature(t.Context(), legacyImage,
		&storedSignatures{legacy: []signature.LegacySignature{withoutCertificate}})
	require.ErrorIs(t, err, errInvalidLegacySignature)

	tampered := legacyFixture(t)
	tampered.Payload = []byte(`{"critical":{"image":{"docker-manifest-digest":"` + keyImage.String() +
		`"},"type":"cosign container image signature"}}`)

	err = verifierFor(t, releaseIdentity).signature(t.Context(), keyImage,
		&storedSignatures{legacy: []signature.LegacySignature{tampered}})
	require.ErrorIs(t, err, errNoSignature)
	assert.NotErrorIs(t, err, errWrongImage)
}

// TestSigstoreVerifier_signature_legacyKey verifies a legacy signature made
// with a key and no transparency log entry, which only an authority that
// turns the transparency log off accepts.
func TestSigstoreVerifier_signature_legacyKey(t *testing.T) {
	t.Parallel()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)

	der, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	require.NoError(t, err)

	keyPEM := string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}))

	payload := []byte(`{"critical":{"identity":{"docker-reference":"registry.example.com/app"},"image":{"docker-manifest-digest":"` +
		keyImage.String() + `"},"type":"cosign container image signature"}}`)
	sum := sha256.Sum256(payload)

	signed, err := ecdsa.SignASN1(rand.Reader, key, sum[:])
	require.NoError(t, err)

	stored := &storedSignatures{legacy: []signature.LegacySignature{{
		Signature: base64.StdEncoding.EncodeToString(signed),
		Payload:   payload,
	}}}

	authority, err := json.Marshal(map[string]any{"key": map[string]string{"data": keyPEM}, "transparencyLog": false})
	require.NoError(t, err)

	require.NoError(t, verifierFor(t, string(authority)).signature(t.Context(), keyImage, stored))

	// The log is required by default and when it is asked for.
	for _, authority := range []map[string]any{
		{"key": map[string]string{"data": keyPEM}},
		{"key": map[string]string{"data": keyPEM}, "transparencyLog": true},
	} {
		logged, err := json.Marshal(authority)
		require.NoError(t, err)

		err = verifierFor(t, string(logged)).signature(t.Context(), keyImage, stored)
		require.ErrorIs(t, err, errNoSignature)
	}
}

// TestSigstoreVerifier_signature_legacyInvalid verifies that a legacy
// signature with a part that cannot be decoded does not verify, and that the
// failure says which part it is.
func TestSigstoreVerifier_signature_legacyInvalid(t *testing.T) {
	t.Parallel()

	const releaseIdentity = "keyless: {issuer: https://accounts.google.com, identity: keyless@projectsigstore.iam.gserviceaccount.com}"

	// withLogEntry returns the fixture with one field of its transparency
	// log entry replaced.
	withLogEntry := func(field string, value any) signature.LegacySignature {
		legacy := legacyFixture(t)

		var entry map[string]any

		require.NoError(t, json.Unmarshal([]byte(legacy.Bundle), &entry))

		logged, ok := entry["Payload"].(map[string]any)
		require.True(t, ok)

		logged[field] = value

		changed, err := json.Marshal(entry)
		require.NoError(t, err)

		legacy.Bundle = string(changed)

		return legacy
	}

	badSignature := legacyFixture(t)
	badSignature.Signature = "not base64"

	badTimestamp := legacyFixture(t)
	badTimestamp.Timestamp = "not a timestamp"

	badLogEntry := legacyFixture(t)
	badLogEntry.Bundle = "not a log entry"

	tests := map[string]struct {
		legacy signature.LegacySignature
		want   string
	}{
		"signature":              {legacy: badSignature, want: "signature:"},
		"timestamp":              {legacy: badTimestamp, want: "timestamp:"},
		"transparency log entry": {legacy: badLogEntry, want: "transparency log entry:"},
		"transparency log ID":    {legacy: withLogEntry("logID", "not hex"), want: "transparency log ID:"},
		"transparency log entry body": {
			legacy: withLogEntry("body", base64.StdEncoding.EncodeToString([]byte("not an entry"))),
			want:   "transparency log entry body:",
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			err := verifierFor(t, releaseIdentity).signature(t.Context(), legacyImage,
				&storedSignatures{legacy: []signature.LegacySignature{test.legacy}})
			require.ErrorIs(t, err, errInvalidLegacySignature)
			assert.ErrorContains(t, err, test.want)
		})
	}
}

// TestSigstoreVerifier_signature_legacyPayload verifies that a validly signed
// legacy payload that is no Cosign payload does not count as a signature of
// the image.
func TestSigstoreVerifier_signature_legacyPayload(t *testing.T) {
	t.Parallel()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)

	der, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	require.NoError(t, err)

	authority, err := json.Marshal(map[string]any{
		"key":             map[string]string{"data": string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}))},
		"transparencyLog": false,
	})
	require.NoError(t, err)

	payload := []byte("not a payload")
	sum := sha256.Sum256(payload)

	signed, err := ecdsa.SignASN1(rand.Reader, key, sum[:])
	require.NoError(t, err)

	err = verifierFor(t, string(authority)).signature(t.Context(), keyImage, &storedSignatures{
		legacy: []signature.LegacySignature{{Signature: base64.StdEncoding.EncodeToString(signed), Payload: payload}},
	})
	require.ErrorIs(t, err, errInvalidLegacySignature)
	assert.ErrorContains(t, err, "payload:")
}

// TestSigstoreVerifier_legacyBundle_timestamp verifies that the bundle made
// from a legacy signature includes the RFC 3161 timestamp stored with it.
func TestSigstoreVerifier_legacyBundle_timestamp(t *testing.T) {
	t.Parallel()

	checker, ok := verifierFor(t, "keyless: {issuer: https://accounts.google.com, identity: nobody@example.com}").(*sigstoreVerifier)
	require.True(t, ok)

	legacy := legacyFixture(t)
	legacy.Timestamp = `{"SignedRFC3161Timestamp":"` + base64.StdEncoding.EncodeToString([]byte("timestamp")) + `"}`

	converted, err := checker.legacyBundle(&legacy)
	require.NoError(t, err)

	timestamps := converted.GetVerificationMaterial().GetTimestampVerificationData().GetRfc3161Timestamps()
	require.Len(t, timestamps, 1)
	assert.Equal(t, []byte("timestamp"), timestamps[0].GetSignedTimestamp())
}

// TestSigstoreVerifier_readFailure verifies that a failed registry read ends
// the check with that failure, so it is not reported as a missing signature,
// and that a bundle that cannot be decoded counts as a signature that failed.
func TestSigstoreVerifier_readFailure(t *testing.T) {
	t.Parallel()

	const identity = "keyless: {issuer: " + githubIssuer + ", identityRegexp: '.*'}"

	err := verifierFor(t, identity).signature(t.Context(), keylessImage, &storedSignatures{bundlesErr: errStub})
	require.ErrorIs(t, err, errStub)
	require.NotErrorIs(t, err, errNoSignature)

	err = verifierFor(t, identity).signature(t.Context(), keylessImage, &storedSignatures{legacyErr: errStub})
	require.ErrorIs(t, err, errStub)
	require.NotErrorIs(t, err, errNoSignature)

	err = verifierFor(t, identity).attestation(t.Context(), keylessImage, slsaPredicateType,
		&storedSignatures{bundlesErr: errStub})
	require.ErrorIs(t, err, errStub)

	err = verifierFor(t, identity).attestation(t.Context(), keylessImage, slsaPredicateType,
		&storedSignatures{bundles: map[string][][]byte{slsaPredicateType: {[]byte("not a bundle")}}})
	require.ErrorIs(t, err, errNoSignature)
	assert.ErrorContains(t, err, "invalid bundle")
}

// TestSigstoreVerifier_namedTrustRoot verifies that an authority verifies
// against the trust root it names without fetching the public one, and that a
// file of one trust root per line is read.
func TestSigstoreVerifier_namedTrustRoot(t *testing.T) {
	t.Parallel()

	perLine := filepath.Join(t.TempDir(), "trusted-roots.jsonl")
	require.NoError(t, os.WriteFile(perLine,
		append(append(fixture(t, "trusted-root.json"), '\n'), fixture(t, "trusted-root.json")...), 0o600))

	for name, path := range map[string]string{
		"single document": filepath.Join("testdata", "trusted-root.json"),
		"one per line":    perLine,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			roots := offlineRoots(t, map[string]string{"pinned": path}, nil)
			checker := verifierWith(t, roots,
				"{keyless: {issuer: "+githubIssuer+", identityRegexp: '"+watchtowerWorkflow+"'}, trustRoot: pinned}")

			err := checker.signature(t.Context(), keylessImage,
				bundlesFor(t, cosignSignPredicateType, "keyless-signature.bundle.json"))
			require.NoError(t, err)
		})
	}
}

// TestSigstoreVerifier_stopsAtValidBundle verifies that the bundles after a
// valid one are not taken from the registry.
func TestSigstoreVerifier_stopsAtValidBundle(t *testing.T) {
	t.Parallel()

	valid := fixture(t, "key-signature.bundle.json")
	stored := &storedSignatures{bundles: map[string][][]byte{
		cosignSignPredicateType: {fixture(t, "provenance.bundle.json"), valid, valid, valid},
	}}

	require.NoError(t, verifierFor(t, "key: {path: key.pub}").signature(t.Context(), keyImage, stored))
	assert.Equal(t, 2, stored.bundlesRead)
}

// Test_parseTrustRoot_invalid verifies that content other than a trusted
// root is refused.
func Test_parseTrustRoot_invalid(t *testing.T) {
	t.Parallel()

	for name, content := range map[string]string{
		"empty":         "",
		"not JSON":      "trusted root",
		"other JSON":    `{"mediaType":"application/json"}`,
		"one bad line":  string(fixture(t, "trusted-root.json")) + "\nnot a trusted root\n",
		"only newlines": "\n\n",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			_, err := parseTrustRoot([]byte(content))
			require.Error(t, err)
		})
	}
}

// TestPublicRoot_get verifies when the public trust root is fetched. It is
// fetched on first use and again once it is a day old. A failed fetch is not
// repeated for 5 minutes, and a trust root fetched earlier stays in use while
// fetches fail.
func TestPublicRoot_get(t *testing.T) {
	t.Parallel()

	pinned := pinnedRoot(t)

	synctest.Test(t, func(t *testing.T) {
		fetches := 0
		fail := true

		public := &publicRoot{fetch: func() (root.TrustedMaterial, error) {
			fetches++

			if fail {
				return nil, errOffline
			}

			return pinned, nil
		}}

		_, err := public.get(t.Context())
		require.ErrorIs(t, err, errTrustRoot)
		require.ErrorIs(t, err, errOffline)

		// The failure is returned again without another fetch.
		fail = false

		time.Sleep(publicRootRetry - time.Second)

		_, err = public.get(t.Context())
		require.ErrorIs(t, err, errOffline)
		assert.Equal(t, 1, fetches)

		time.Sleep(time.Second)

		got, err := public.get(t.Context())
		require.NoError(t, err)
		assert.Same(t, pinned, got)
		assert.Equal(t, 2, fetches)

		time.Sleep(publicRootMaxAge - time.Second)

		_, err = public.get(t.Context())
		require.NoError(t, err)
		synctest.Wait()
		assert.Equal(t, 2, fetches)

		time.Sleep(time.Second)

		// A trust root that is a day old is still served, and a fetch starts.
		_, err = public.get(t.Context())
		require.NoError(t, err)
		synctest.Wait()
		assert.Equal(t, 3, fetches)

		// A failed refresh keeps the trust root in use and waits before the
		// next attempt.
		fail = true

		time.Sleep(publicRootMaxAge)

		for range 3 {
			got, err = public.get(t.Context())
			require.NoError(t, err)
			assert.Same(t, pinned, got)
			synctest.Wait()
		}

		assert.Equal(t, 4, fetches)

		time.Sleep(publicRootRetry)

		_, err = public.get(t.Context())
		require.NoError(t, err)
		synctest.Wait()
		assert.Equal(t, 5, fetches)
	})
}

// TestPublicRoot_get_waits verifies how callers wait for a fetch. Callers
// without a trust root share one fetch and wait for it, and a caller whose
// context ends stops waiting while the fetch goes on. A caller with a trust
// root from an earlier fetch gets that one at once while a refresh runs.
func TestPublicRoot_get_waits(t *testing.T) {
	t.Parallel()

	pinned := pinnedRoot(t)

	synctest.Test(t, func(t *testing.T) {
		fetches := 0

		public := &publicRoot{fetch: func() (root.TrustedMaterial, error) {
			fetches++

			time.Sleep(time.Minute)

			return pinned, nil
		}}

		var results [3]root.TrustedMaterial

		for i := range results {
			go func() { results[i], _ = public.get(t.Context()) }()
		}

		// A caller that gives up leaves the fetch running for the others.
		impatient, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()

		_, err := public.get(impatient)
		require.ErrorIs(t, err, errTrustRoot)
		require.ErrorIs(t, err, context.DeadlineExceeded)

		time.Sleep(time.Minute)
		synctest.Wait()

		for i := range results {
			assert.Same(t, pinned, results[i])
		}

		assert.Equal(t, 1, fetches)

		// The trust root is a day old. The refresh takes a minute, and the
		// earlier trust root is served without waiting for it.
		time.Sleep(publicRootMaxAge)

		started := time.Now()

		for range 2 {
			got, err := public.get(t.Context())
			require.NoError(t, err)
			assert.Same(t, pinned, got)
		}

		assert.Equal(t, started, time.Now())

		time.Sleep(time.Minute)
		synctest.Wait()
		assert.Equal(t, 2, fetches)
	})
}

// TestSigstoreVerifier_trustRootUnavailable verifies that a signature cannot
// be verified while the public trust root is unavailable, and that no stored
// signature is read for it.
func TestSigstoreVerifier_trustRootUnavailable(t *testing.T) {
	t.Parallel()

	checker := verifierWith(t, offlineRoots(t, nil, nil), "keyless: {issuerRegexp: '.*', identityRegexp: '.*'}")
	stored := bundlesFor(t, cosignSignPredicateType, "keyless-signature.bundle.json")

	require.ErrorIs(t, checker.signature(t.Context(), keylessImage, stored), errTrustRoot)
	require.ErrorIs(t, checker.attestation(t.Context(), keylessImage, slsaPredicateType, stored), errTrustRoot)
	assert.Zero(t, stored.bundlesRead)
}

// TestSigstoreVerifier_keyNeedsTransparencyLog verifies that a key's signature
// is not accepted under a trust root without a transparency log, which could
// only offer a timestamp. The public trust root is checked each time it is
// used, since a fetch can change it.
func TestSigstoreVerifier_keyNeedsTransparencyLog(t *testing.T) {
	t.Parallel()

	unlogged, err := parseTrustRoot(fixture(t, "unlogged-root.json"))
	require.NoError(t, err)
	require.Len(t, unlogged, 1)

	checker := verifierWith(t, offlineRoots(t, nil, unlogged[0]), "key: {path: key.pub}")
	stored := bundlesFor(t, cosignSignPredicateType, "key-signature.bundle.json")

	err = checker.signature(t.Context(), keyImage, stored)
	require.ErrorIs(t, err, errTrustRoot)
	require.ErrorIs(t, err, errNoTransparencyLog)
	assert.Zero(t, stored.bundlesRead)

	// The same key verifies without a trust root when the log is turned off.
	unrooted := verifierWith(t, offlineRoots(t, nil, nil), "{key: {path: key.pub}, transparencyLog: false}")
	require.NoError(t, unrooted.signature(t.Context(), keyImage, stored))
}

// TestSigstoreVerifier_trustRootMembers verifies that each trusted root of a
// file judges a signature by its own requirements. A signature with a signed
// timestamp and no log entry is valid under a member without a transparency
// log, even beside a member that has one, as with the file the GitHub CLI
// writes for its two Sigstore instances.
func TestSigstoreVerifier_trustRootMembers(t *testing.T) {
	t.Parallel()

	directory := t.TempDir()
	both := filepath.Join(directory, "both.jsonl")

	logged, unlogged := fixture(t, "trusted-root.json"), fixture(t, "unlogged-root.json")

	var compact []byte

	for _, document := range [][]byte{logged, unlogged} {
		var buffer bytes.Buffer

		require.NoError(t, json.Compact(&buffer, document))

		compact = append(append(compact, buffer.Bytes()...), '\n')
	}

	require.NoError(t, os.WriteFile(both, compact, 0o600))

	roots := offlineRoots(t, map[string]string{
		"both":   both,
		"logged": filepath.Join("testdata", "trusted-root.json"),
	}, nil)

	const workflow = "keyless: {issuer: " + githubIssuer + ", identityRegexp: '" + watchtowerWorkflow + "'}"

	timestamped := bundlesFor(t, cosignSignPredicateType, "keyless-signature-unlogged.bundle.json")

	require.NoError(t, verifierWith(t, roots, "{"+workflow+", trustRoot: both}").
		signature(t.Context(), keylessImage, timestamped))

	err := verifierWith(t, roots, "{"+workflow+", trustRoot: logged}").
		signature(t.Context(), keylessImage, timestamped)
	require.ErrorIs(t, err, errNoSignature)

	// A key skips the member without a log and verifies under the other.
	require.NoError(t, verifierWith(t, roots, "{key: {path: key.pub}, trustRoot: both}").
		signature(t.Context(), keyImage, bundlesFor(t, cosignSignPredicateType, "key-signature.bundle.json")))
}
