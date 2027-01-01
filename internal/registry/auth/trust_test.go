package auth

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/distribution/reference"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	dockerCliConfig "github.com/docker/cli/cli/config"

	"github.com/nicholas-fedor/watchtower/internal/observability/logging"
)

// dockerHubURL is the server address under which "docker login" saves Docker Hub
// credentials.
const dockerHubURL = "https://index.docker.io/v1/"

// Shell commands for the replies of a test credential helper.
const (
	// helperNotFound reports that the helper has no credentials for the server.
	helperNotFound = `echo "credentials not found in native keychain"; exit 1`
	// helperFailure reports any other error.
	helperFailure = `echo "unsupported server"; exit 1`
)

// TestEncodedEnvAuth_ReturnsCredentialsWhenSet verifies that encodedEnvAuth
// returns base64-encoded credentials when REPO_USER and REPO_PASS are set.
func TestEncodedEnvAuth_ReturnsCredentialsWhenSet(t *testing.T) {
	expected := "eyJ1c2VybmFtZSI6IndhdGNodG93ZXItdXNlciIsInBhc3N3b3JkIjoid2F0Y2h0b3dlci1wYXNzIn0="

	t.Setenv("REPO_USER", "watchtower-user")
	t.Setenv("REPO_PASS", "watchtower-pass")
	t.Setenv("REPO_REGISTRY", "")

	config, err := encodedEnvAuth(newTestLogger(t), "ghcr.io/owner/image")
	require.NoError(t, err)
	assert.Equal(t, expected, config)
}

// TestEncodedEnvAuth_ReturnsErrorWhenUnset verifies that encodedEnvAuth
// returns an error when REPO_USER and REPO_PASS are not set.
func TestEncodedEnvAuth_ReturnsErrorWhenUnset(t *testing.T) {
	t.Setenv("REPO_USER", "")
	t.Setenv("REPO_PASS", "")

	_, err := encodedEnvAuth(newTestLogger(t), "ghcr.io/owner/image")
	require.Error(t, err)
}

// TestEncodedEnvAuth_PartialCredentials verifies that encodedEnvAuth returns
// an error when only one of REPO_USER or REPO_PASS is set.
func TestEncodedEnvAuth_PartialCredentials(t *testing.T) {
	tests := []struct {
		name     string
		repoUser string
		repoPass string
	}{
		{
			name:     "username set but password missing",
			repoUser: "partial-user",
			repoPass: "",
		},
		{
			name:     "password set but username missing",
			repoUser: "",
			repoPass: "partial-pass",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("REPO_USER", tt.repoUser)
			t.Setenv("REPO_PASS", tt.repoPass)

			credentials, err := encodedEnvAuth(newTestLogger(t), "ghcr.io/owner/image")
			require.Error(t, err)
			assert.Empty(t, credentials)
		})
	}
}

// TestEncodedAuth_LimitsEnvironmentCredentialsToRegistry verifies which images
// get the credentials of the environment. Without REPO_REGISTRY, every image
// does. With it, only images from that registry do, whichever of the registry's
// names the value or the image uses. An invalid value withholds the credentials.
func TestEncodedAuth_LimitsEnvironmentCredentialsToRegistry(t *testing.T) {
	tests := []struct {
		name     string
		registry string
		image    string
		want     bool
	}{
		{name: "no registry set", image: "registry.example.com/app", want: true},
		{name: "blank registry", registry: " ", image: "registry.example.com/app"},
		{name: "same registry", registry: "registry.example.com", image: "registry.example.com/team/app:1", want: true},
		{name: "same registry in another case", registry: "Registry.Example.com", image: "registry.example.com/app", want: true},
		{name: "uppercase host without a dot or port", registry: "MYNAS", image: "MYNAS/app", want: true},
		{name: "Docker Hub user named like an uppercase host", registry: "MYNAS", image: "mynas/app"},
		{name: "Docker Hub in another case", registry: "Docker.io", image: "nginx", want: true},
		{name: "Docker Hub image in another case", registry: "docker.io", image: "Docker.io/owner/app", want: true},
		{name: "Docker Hub by its API host in another case", registry: "Index.Docker.io", image: "nginx", want: true},
		{name: "lscr.io image in another case", registry: "ghcr.io", image: "LSCR.io/linuxserver/app", want: true},
		{name: "other registry", registry: "registry.example.com", image: "evil.example/app"},
		{name: "registry as a prefix of another host", registry: "registry.example.com", image: "registry.example.com.evil.example/app"},
		{name: "registry in the path of another one", registry: "ghcr.io", image: "evil.example/ghcr.io/app"},
		{name: "subdomain", registry: "example.com", image: "registry.example.com/app"},
		{name: "same registry and port", registry: "localhost:5000", image: "localhost:5000/app", want: true},
		{name: "other port", registry: "localhost:5000", image: "localhost:5001/app"},
		{name: "Docker Hub for a short image name", registry: "docker.io", image: "nginx", want: true},
		{name: "Docker Hub by its API host", registry: "index.docker.io", image: "docker.io/owner/app", want: true},
		{name: "Docker Hub image with another registry", registry: "ghcr.io", image: "nginx"},
		{name: "lscr.io image with ghcr.io", registry: "ghcr.io", image: "lscr.io/linuxserver/app", want: true},
		{name: "image without a registry host", registry: "ghcr.io", image: "a_b.example.com/repo:tag"},
		{name: "invalid registry", registry: "https://ghcr.io", image: "ghcr.io/owner/app"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("DOCKER_CONFIG", t.TempDir())
			t.Setenv("DOCKER_AUTH_CONFIG", "")
			t.Setenv("REPO_USER", "watchtower-user")
			t.Setenv("REPO_PASS", "watchtower-pass")
			t.Setenv("REPO_REGISTRY", tt.registry)

			credentials, err := EncodedAuth(newTestLogger(t), tt.image)
			require.NoError(t, err)
			assert.Equal(t, tt.want, credentials != "")
		})
	}
}

// TestCheckEnvironment verifies which REPO_REGISTRY values are accepted, and
// that a valid one warns when the credentials it limits are incomplete. The
// credentials of a URL reach neither the error nor the log.
func TestCheckEnvironment(t *testing.T) {
	tests := []struct {
		name     string
		registry string
		password string
		wantErr  bool
		wantWarn bool
	}{
		{name: "unset", password: "watchtower-pass"},
		{name: "unset without credentials"},
		{name: "host", registry: "ghcr.io", password: "watchtower-pass"},
		{name: "host and port", registry: "registry.example.com:5000", password: "watchtower-pass"},
		{name: "localhost", registry: "localhost", password: "watchtower-pass"},
		{name: "IPv6 address", registry: "[::1]:5000", password: "watchtower-pass"},
		{name: "uppercase host without a dot or port", registry: "MYNAS", password: "watchtower-pass"},
		{name: "highest port", registry: "registry.example.com:65535", password: "watchtower-pass"},
		{name: "host without a password", registry: "ghcr.io", wantWarn: true},
		{name: "blank", registry: " ", password: "watchtower-pass", wantErr: true},
		{name: "malformed IPv6 address", registry: "[:::::]:5000", password: "watchtower-pass", wantErr: true},
		{name: "port above the highest one", registry: "registry.example.com:65536", password: "watchtower-pass", wantErr: true},
		{name: "port zero", registry: "registry.example.com:0", password: "watchtower-pass", wantErr: true},
		{name: "name without a dot or port", registry: "ghcr", password: "watchtower-pass", wantErr: true},
		{name: "URL", registry: "https://ghcr.io", password: "watchtower-pass", wantErr: true},
		{name: "URL with credentials", registry: "https://user:SECRET@ghcr.io", password: "watchtower-pass", wantErr: true},
		{name: "host with credentials", registry: "user:SECRET@ghcr.io", password: "watchtower-pass", wantErr: true},
		{name: "Docker Hub key of a Docker config file", registry: "https://index.docker.io/v1/", password: "watchtower-pass", wantErr: true},
		{name: "path after the host", registry: "ghcr.io/owner", password: "watchtower-pass", wantErr: true},
		{name: "trailing slash", registry: "ghcr.io/", password: "watchtower-pass", wantErr: true},
		{name: "two hosts", registry: "ghcr.io,docker.io", password: "watchtower-pass", wantErr: true},
		{name: "host with an underscore", registry: "a_b.example.com", password: "watchtower-pass", wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("REPO_USER", "watchtower-user")
			t.Setenv("REPO_PASS", tt.password)
			t.Setenv("REPO_REGISTRY", tt.registry)

			logBuf := &bytes.Buffer{}

			err := CheckEnvironment(logging.New(logging.LogfmtWriter(logBuf), logging.DebugLevel))
			if tt.wantErr {
				require.ErrorIs(t, err, errInvalidEnvRegistry)
				assert.NotContains(t, strings.ToLower(err.Error()), "secret")
			} else {
				require.NoError(t, err)
			}

			assert.Equal(t, tt.wantWarn, strings.Contains(logBuf.String(), "REPO_REGISTRY has no effect"))
			assert.NotContains(t, strings.ToLower(logBuf.String()), "secret")
		})
	}
}

// TestEncodedConfigAuth_ReturnsEmptyCredentialsWhenFileNotPresent verifies that
// encodedConfigCredentials returns empty credentials when the Docker config directory
// does not contain a valid config file.
func TestEncodedConfigAuth_ReturnsEmptyCredentialsWhenFileNotPresent(t *testing.T) {
	t.Setenv("DOCKER_CONFIG", "/nonexistent/watchtower-test-path")
	t.Setenv("DOCKER_AUTH_CONFIG", "")

	credentials, err := encodedConfigCredentials(newTestLogger(t), "docker.io/library/nginx:latest")
	require.NoError(t, err)
	assert.Empty(t, credentials)
}

// TestEncodedAuth_ReferenceWithoutRegistryHost verifies that EncodedAuth
// returns empty credentials without an error for a reference without a
// registry host when the environment sets none, as for any reference whose
// registry has no config entry.
func TestEncodedAuth_ReferenceWithoutRegistryHost(t *testing.T) {
	t.Setenv("DOCKER_CONFIG", t.TempDir())
	t.Setenv("DOCKER_AUTH_CONFIG", "")
	t.Setenv("REPO_USER", "")
	t.Setenv("REPO_PASS", "")

	credentials, err := EncodedAuth(newTestLogger(t), "a_b.example.com/repo:tag")
	require.NoError(t, err)
	assert.Empty(t, credentials)
}

// TestEncodedConfigCredentials_FileStoreNoUsername tests that encodedConfigCredentials
// returns empty string and nil error when the Docker config file's auth entry has
// no username (covers the empty-username guard added for native store compatibility).
func TestEncodedConfigCredentials_FileStoreNoUsername(t *testing.T) {
	tempDir, err := os.MkdirTemp("", "watchtower-test-docker-config")
	require.NoError(t, err)

	defer os.RemoveAll(tempDir)

	configContent, err := json.Marshal(map[string]any{
		"auths": map[string]any{
			"ghcr.io": map[string]string{
				"serveraddress": "ghcr.io",
			},
		},
	})
	require.NoError(t, err)

	configPath := filepath.Join(tempDir, "config.json")
	writeErr := os.WriteFile(configPath, configContent, 0o600)
	require.NoError(t, writeErr)

	t.Setenv("DOCKER_CONFIG", tempDir)
	t.Setenv("DOCKER_AUTH_CONFIG", "")
	t.Setenv("HOME", tempDir)
	dockerCliConfig.SetDir(tempDir)

	normalizedRef, parseErr := reference.ParseNormalizedNamed("ghcr.io/test/image:latest")
	require.NoError(t, parseErr)

	credentials, err := encodedConfigCredentials(newTestLogger(t), normalizedRef.String())
	require.NoError(t, err)
	assert.Empty(t, credentials)
}

// TestEncodedConfigCredentials_FileStoreUsernameOnly tests that encodedConfigCredentials
// returns empty string when the Docker config auth entry has a username but no
// password or identity token (not usable for registry auth).
func TestEncodedConfigCredentials_FileStoreUsernameOnly(t *testing.T) {
	tempDir, err := os.MkdirTemp("", "watchtower-test-docker-config")
	require.NoError(t, err)

	defer os.RemoveAll(tempDir)

	configContent, err := json.Marshal(map[string]any{
		"auths": map[string]any{
			"ghcr.io": map[string]string{
				"serveraddress": "ghcr.io",
				"username":      "testuser",
			},
		},
	})
	require.NoError(t, err)

	configPath := filepath.Join(tempDir, "config.json")
	writeErr := os.WriteFile(configPath, configContent, 0o600)
	require.NoError(t, writeErr)

	t.Setenv("DOCKER_CONFIG", tempDir)
	t.Setenv("DOCKER_AUTH_CONFIG", "")
	t.Setenv("HOME", tempDir)
	dockerCliConfig.SetDir(tempDir)

	normalizedRef, parseErr := reference.ParseNormalizedNamed("ghcr.io/test/image:latest")
	require.NoError(t, parseErr)

	credentials, err := encodedConfigCredentials(newTestLogger(t), normalizedRef.String())
	require.NoError(t, err)
	assert.Empty(t, credentials)
}

// TestEncodedConfigCredentials_IdentityToken accepts ECR-style identity tokens
// without username/password and transforms them to HTTP Basic for bearer exchange.
func TestEncodedConfigCredentials_IdentityToken(t *testing.T) {
	tempDir, err := os.MkdirTemp("", "watchtower-test-docker-config")
	require.NoError(t, err)

	defer os.RemoveAll(tempDir)

	const identityToken = "eyJlY3ItdG9rZW4iOiJ0ZXN0In0="

	configContent, err := json.Marshal(map[string]any{
		"auths": map[string]any{
			"123456789012.dkr.ecr.us-east-1.amazonaws.com": map[string]string{
				"identitytoken": identityToken,
			},
		},
	})
	require.NoError(t, err)

	configPath := filepath.Join(tempDir, "config.json")
	require.NoError(t, os.WriteFile(configPath, configContent, 0o600))

	t.Setenv("DOCKER_CONFIG", tempDir)
	t.Setenv("DOCKER_AUTH_CONFIG", "")
	t.Setenv("HOME", tempDir)
	dockerCliConfig.SetDir(tempDir)

	credentials, err := encodedConfigCredentials(newTestLogger(t), "123456789012.dkr.ecr.us-east-1.amazonaws.com/app:latest")
	require.NoError(t, err)
	assert.NotEmpty(t, credentials)

	authConfig := decodeEncodedAuth(t, credentials)
	assert.Equal(t, identityToken, authConfig["identitytoken"])

	// End-to-end: TransformAuth must produce Basic credentials for the
	// Authorization header used when exchanging for a registry bearer token.
	basicEncoded := TransformAuth(newTestLogger(t), credentials)
	basicDecoded, decodeErr := base64.StdEncoding.DecodeString(basicEncoded)
	require.NoError(t, decodeErr)
	assert.Equal(t, ":"+identityToken, string(basicDecoded))

	authHeader := "Basic " + basicEncoded
	assert.True(t, strings.HasPrefix(authHeader, "Basic "))
	assert.NotContains(t, authHeader, "Bearer ")
}

// TestEncodedConfigCredentials_RegistryTokenOnlyRejected ensures registrytoken-only
// entries are not treated as usable until a Bearer-auth path exists for them.
func TestEncodedConfigCredentials_RegistryTokenOnlyRejected(t *testing.T) {
	tempDir, err := os.MkdirTemp("", "watchtower-test-docker-config")
	require.NoError(t, err)

	defer os.RemoveAll(tempDir)

	configContent, err := json.Marshal(map[string]any{
		"auths": map[string]any{
			"ghcr.io": map[string]string{
				"registrytoken": "bearer-only-token",
			},
		},
	})
	require.NoError(t, err)

	configPath := filepath.Join(tempDir, "config.json")
	require.NoError(t, os.WriteFile(configPath, configContent, 0o600))

	t.Setenv("DOCKER_CONFIG", tempDir)
	t.Setenv("DOCKER_AUTH_CONFIG", "")
	t.Setenv("HOME", tempDir)
	dockerCliConfig.SetDir(tempDir)

	credentials, err := encodedConfigCredentials(newTestLogger(t), "ghcr.io/org/app:latest")
	require.NoError(t, err)
	assert.Empty(t, credentials)
}

// TestEncodedConfigCredentials_PasswordOnly accepts password-as-token entries
// with an empty username (common for GHCR PATs stored in config).
func TestEncodedConfigCredentials_PasswordOnly(t *testing.T) {
	tempDir, err := os.MkdirTemp("", "watchtower-test-docker-config")
	require.NoError(t, err)

	defer os.RemoveAll(tempDir)

	configContent, err := json.Marshal(map[string]any{
		"auths": map[string]any{
			"ghcr.io": map[string]string{
				"password": "ghp_only_token",
			},
		},
	})
	require.NoError(t, err)

	configPath := filepath.Join(tempDir, "config.json")
	require.NoError(t, os.WriteFile(configPath, configContent, 0o600))

	t.Setenv("DOCKER_CONFIG", tempDir)
	t.Setenv("DOCKER_AUTH_CONFIG", "")
	t.Setenv("HOME", tempDir)
	dockerCliConfig.SetDir(tempDir)

	credentials, err := encodedConfigCredentials(newTestLogger(t), "ghcr.io/org/app:latest")
	require.NoError(t, err)
	assert.NotEmpty(t, credentials)

	authConfig := decodeEncodedAuth(t, credentials)
	assert.Equal(t, "ghp_only_token", authConfig["password"])
}

// TestEncodedConfigCredentials_FileStoreValidCredentials tests the happy path
// where the Docker config file contains valid username and password.
func TestEncodedConfigCredentials_FileStoreValidCredentials(t *testing.T) {
	tempDir, err := os.MkdirTemp("", "watchtower-test-docker-config")
	require.NoError(t, err)

	defer os.RemoveAll(tempDir)

	configContent, err := json.Marshal(map[string]any{
		"auths": map[string]any{
			"ghcr.io": map[string]string{
				"username": "testuser",
				"password": "testpass",
			},
		},
	})
	require.NoError(t, err)

	configPath := filepath.Join(tempDir, "config.json")
	writeErr := os.WriteFile(configPath, configContent, 0o600)
	require.NoError(t, writeErr)

	t.Setenv("DOCKER_CONFIG", tempDir)
	t.Setenv("DOCKER_AUTH_CONFIG", "")
	t.Setenv("HOME", tempDir)
	dockerCliConfig.SetDir(tempDir)

	normalizedRef, parseErr := reference.ParseNormalizedNamed("ghcr.io/test/image:latest")
	require.NoError(t, parseErr)

	credentials, err := encodedConfigCredentials(newTestLogger(t), normalizedRef.String())
	require.NoError(t, err)
	assert.NotEmpty(t, credentials)

	authConfig := decodeEncodedAuth(t, credentials)
	assert.Equal(t, "testuser", authConfig["username"])
	assert.Equal(t, "testpass", authConfig["password"])
}

// TestEncodedConfigCredentials_NoConfigFile tests that encodedConfigCredentials
// returns empty credentials and nil error when the Docker config directory
// does not exist, since the file store gracefully handles missing config files.
func TestEncodedConfigCredentials_NoConfigFile(t *testing.T) {
	t.Setenv("DOCKER_CONFIG", "/nonexistent/watchtower-test-path")
	t.Setenv("DOCKER_AUTH_CONFIG", "")
	dockerCliConfig.SetDir("/nonexistent/watchtower-test-path")

	credentials, err := encodedConfigCredentials(newTestLogger(t), "ghcr.io/test/image:latest")
	require.NoError(t, err)
	assert.Empty(t, credentials)
}

// TestEncodedAuth_UsesConfigWhenEnvUnset verifies that EncodedAuth falls
// through to encodedConfigCredentials when REPO_USER/REPO_PASS are unset
// and a config file is present.
func TestEncodedAuth_UsesConfigWhenEnvUnset(t *testing.T) {
	writeTestDockerConfig(t, map[string]map[string]string{
		"ghcr.io": {
			"username": "cfguser",
			"password": "cfgpass",
		},
	})

	t.Setenv("REPO_USER", "")
	t.Setenv("REPO_PASS", "")

	credentials, err := EncodedAuth(newTestLogger(t), "ghcr.io/test/image:latest")
	require.NoError(t, err)
	assert.NotEmpty(t, credentials)

	authConfig := decodeEncodedAuth(t, credentials)
	assert.Equal(t, "cfguser", authConfig["username"])
	assert.Equal(t, "cfgpass", authConfig["password"])
}

// TestEncodedConfigCredentials_MultipleRegistries verifies that a Docker config
// file with credentials for multiple registries returns the correct distinct
// credentials for each registry.
func TestEncodedConfigCredentials_MultipleRegistries(t *testing.T) {
	writeTestDockerConfig(t, map[string]map[string]string{
		"ghcr.io": {
			"username": "ghcr-user",
			"password": "ghcr-pass",
		},
		"registry.example.com": {
			"username": "example-user",
			"password": "example-pass",
		},
	})

	tests := []struct {
		name      string
		imageRef  string
		wantUser  string
		wantPass  string
		wantEmpty bool
	}{
		{
			name:     "ghcr.io returns ghcr credentials",
			imageRef: "ghcr.io/test/image:latest",
			wantUser: "ghcr-user",
			wantPass: "ghcr-pass",
		},
		{
			name:     "registry.example.com returns example credentials",
			imageRef: "registry.example.com/org/image:latest",
			wantUser: "example-user",
			wantPass: "example-pass",
		},
		{
			name:      "unconfigured registry returns empty",
			imageRef:  "docker.io/library/alpine:latest",
			wantEmpty: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			credentials, err := encodedConfigCredentials(newTestLogger(t), tt.imageRef)
			require.NoError(t, err)

			if tt.wantEmpty {
				assert.Empty(t, credentials)

				return
			}

			assert.NotEmpty(t, credentials)

			authConfig := decodeEncodedAuth(t, credentials)
			assert.Equal(t, tt.wantUser, authConfig["username"])
			assert.Equal(t, tt.wantPass, authConfig["password"])
		})
	}
}

// TestEncodedConfigCredentials_CredentialHelpers verifies which credential
// helper encodedConfigCredentials asks for a registry, and the names it uses for
// Docker Hub. Each helper holds credentials for one server, and its name is the
// user name it returns.
func TestEncodedConfigCredentials_CredentialHelpers(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("The test helpers are shell scripts")
	}

	// Registry entries with a user name and the password "secret" in base64.
	const (
		// fileAuth has "file" as the user name.
		fileAuth = `{"auth":"ZmlsZTpzZWNyZXQ="}`
		// envAuth has "env" as the user name.
		envAuth = `{"auth":"ZW52OnNlY3JldA=="}`
	)

	tests := []struct {
		name       string
		config     string
		authConfig string
		helpers    map[string]string
		image      string
		wantUser   string
	}{
		{
			name:     "helper for the registry without a default store",
			config:   `{"credHelpers":{"ghcr.io":"ghcr"}}`,
			helpers:  map[string]string{"ghcr": "ghcr.io"},
			image:    "ghcr.io/org/app:latest",
			wantUser: "ghcr",
		},
		{
			name:     "helper for the registry instead of the default store",
			config:   `{"credsStore":"default","credHelpers":{"ghcr.io":"ghcr"}}`,
			helpers:  map[string]string{"default": "ghcr.io", "ghcr": "ghcr.io"},
			image:    "ghcr.io/org/app:latest",
			wantUser: "ghcr",
		},
		{
			name:     "default store for an unlisted registry",
			config:   `{"credsStore":"default","credHelpers":{"ghcr.io":"ghcr"}}`,
			helpers:  map[string]string{"default": "registry.example.com", "ghcr": "ghcr.io"},
			image:    "registry.example.com/app:latest",
			wantUser: "default",
		},
		{
			name:     "file entry for an unlisted registry without a default store",
			config:   `{"auths":{"registry.example.com":` + fileAuth + `},"credHelpers":{"ghcr.io":"ghcr"}}`,
			helpers:  map[string]string{"ghcr": "ghcr.io"},
			image:    "registry.example.com/app:latest",
			wantUser: "file",
		},
		{
			name:    "helper without credentials for the registry",
			config:  `{"credHelpers":{"ghcr.io":"ghcr"}}`,
			helpers: map[string]string{"ghcr": "other.example.com"},
			image:   "ghcr.io/org/app:latest",
		},
		{
			name:     "Docker Hub helper",
			config:   `{"credHelpers":{"` + dockerHubURL + `":"hub"}}`,
			helpers:  map[string]string{"hub": dockerHubURL},
			image:    "org/app:latest",
			wantUser: "hub",
		},
		{
			name:     "default store with Docker Hub under its URL",
			config:   `{"credsStore":"default"}`,
			helpers:  map[string]string{"default": dockerHubURL},
			image:    "org/app:latest",
			wantUser: "default",
		},
		{
			name:     "default store with Docker Hub under its hostname",
			config:   `{"credsStore":"default"}`,
			helpers:  map[string]string{"default": "index.docker.io"},
			image:    "org/app:latest",
			wantUser: "default",
		},
		{
			name:     "file entry with Docker Hub under its URL",
			config:   `{"auths":{"` + dockerHubURL + `":` + fileAuth + `}}`,
			image:    "org/app:latest",
			wantUser: "file",
		},
		{
			name:     "file entry with Docker Hub under its hostname",
			config:   `{"auths":{"index.docker.io":` + fileAuth + `}}`,
			image:    "org/app:latest",
			wantUser: "file",
		},
		{
			name:       "DOCKER_AUTH_CONFIG before a helper",
			config:     `{"credHelpers":{"ghcr.io":"ghcr"}}`,
			authConfig: `{"auths":{"ghcr.io":` + envAuth + `}}`,
			helpers:    map[string]string{"ghcr": "ghcr.io"},
			image:      "ghcr.io/org/app:latest",
			wantUser:   "env",
		},
		{
			name:       "DOCKER_AUTH_CONFIG with the Docker Hub hostname before a file entry with its URL",
			config:     `{"auths":{"` + dockerHubURL + `":` + fileAuth + `}}`,
			authConfig: `{"auths":{"index.docker.io":` + envAuth + `}}`,
			image:      "org/app:latest",
			wantUser:   "env",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := writeTestDockerConfigFile(t, tt.config)
			t.Setenv("DOCKER_AUTH_CONFIG", tt.authConfig)
			t.Setenv("PATH", dir)

			for name, server := range tt.helpers {
				writeTestCredentialHelper(t, dir, name, server, helperCredentials(name), helperNotFound)
			}

			credentials, err := encodedConfigCredentials(newTestLogger(t), tt.image)
			require.NoError(t, err)

			if tt.wantUser == "" {
				assert.Empty(t, credentials)

				return
			}

			require.NotEmpty(t, credentials)

			decoded := decodeEncodedAuth(t, credentials)
			assert.Equal(t, tt.wantUser, decoded["username"])
			assert.Equal(t, "secret", decoded["password"])
		})
	}
}

// TestEncodedConfigCredentials_MissingCredentialHelper verifies that a helper
// that isn't installed fails the lookup for its registry and no other.
func TestEncodedConfigCredentials_MissingCredentialHelper(t *testing.T) {
	dir := writeTestDockerConfigFile(t, `{"credHelpers":{"ghcr.io":"missing"}}`)
	t.Setenv("PATH", dir)

	credentials, err := encodedConfigCredentials(newTestLogger(t), "ghcr.io/org/app:latest")
	require.ErrorIs(t, err, errFailedGetCredentials)
	require.ErrorContains(t, err, "docker-credential-missing")
	assert.Empty(t, credentials)

	credentials, err = encodedConfigCredentials(newTestLogger(t), "registry.example.com/app:latest")
	require.NoError(t, err)
	assert.Empty(t, credentials)
}

// TestEncodedConfigCredentials_DockerHubHelperFailure verifies the Docker Hub
// lookup with a helper that fails for one of the two names instead of reporting
// that it has no credentials.
func TestEncodedConfigCredentials_DockerHubHelperFailure(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("The test helpers are shell scripts")
	}

	tests := []struct {
		name     string
		forURL   string
		forHost  string
		wantUser string
		wantErr  error
	}{
		{
			name:     "credentials under the hostname after a failure for the URL",
			forURL:   helperFailure,
			forHost:  helperCredentials("hub"),
			wantUser: "hub",
		},
		{
			name:    "no credentials under the URL and a failure for the hostname",
			forURL:  helperNotFound,
			forHost: helperFailure,
		},
		{
			name:    "failure for the URL and no credentials under the hostname",
			forURL:  helperFailure,
			forHost: helperNotFound,
			wantErr: errFailedGetCredentials,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := writeTestDockerConfigFile(t, `{"credsStore":"hub"}`)
			t.Setenv("PATH", dir)
			writeTestCredentialHelper(t, dir, "hub", dockerHubURL, tt.forURL, tt.forHost)

			credentials, err := encodedConfigCredentials(newTestLogger(t), "org/app:latest")
			require.ErrorIs(t, err, tt.wantErr)

			if tt.wantUser == "" {
				assert.Empty(t, credentials)

				return
			}

			require.NotEmpty(t, credentials)
			assert.Equal(t, tt.wantUser, decodeEncodedAuth(t, credentials)["username"])
		})
	}
}

// TestEncodedAuth_ConfigPreferredOverEnv verifies that EncodedAuth returns
// Docker config credentials for a registry when both config and REPO_USER/REPO_PASS
// are set, so env credentials are not sent to every registry.
func TestEncodedAuth_ConfigPreferredOverEnv(t *testing.T) {
	writeTestDockerConfig(t, map[string]map[string]string{
		"ghcr.io": {
			"username": "cfg-user",
			"password": "cfg-pass",
		},
	})

	t.Setenv("REPO_USER", "env-user")
	t.Setenv("REPO_PASS", "env-pass")

	credentials, err := EncodedAuth(newTestLogger(t), "ghcr.io/test/image:latest")
	require.NoError(t, err)
	assert.NotEmpty(t, credentials)

	authConfig := decodeEncodedAuth(t, credentials)
	assert.Equal(t, "cfg-user", authConfig["username"])
	assert.Equal(t, "cfg-pass", authConfig["password"])
}

// TestEncodedAuth_EnvUsedWhenConfigHasNoRegistryEntry verifies REPO_USER/REPO_PASS
// still apply when the Docker config has no credentials for the image's registry.
func TestEncodedAuth_EnvUsedWhenConfigHasNoRegistryEntry(t *testing.T) {
	writeTestDockerConfig(t, map[string]map[string]string{
		"ghcr.io": {
			"username": "cfg-user",
			"password": "cfg-pass",
		},
	})

	t.Setenv("REPO_USER", "env-user")
	t.Setenv("REPO_PASS", "env-pass")
	t.Setenv("REPO_REGISTRY", "")

	credentials, err := EncodedAuth(newTestLogger(t), "quay.io/org/app:latest")
	require.NoError(t, err)
	assert.NotEmpty(t, credentials)

	authConfig := decodeEncodedAuth(t, credentials)
	assert.Equal(t, "env-user", authConfig["username"])
	assert.Equal(t, "env-pass", authConfig["password"])
}

// TestEncodedConfigCredentials_MultipleImagesSameRegistry verifies that
// different images from the same registry receive identical credentials.
func TestEncodedConfigCredentials_MultipleImagesSameRegistry(t *testing.T) {
	writeTestDockerConfig(t, map[string]map[string]string{
		"ghcr.io": {
			"username": "shared-user",
			"password": "shared-pass",
		},
	})

	imageRefs := []string{
		"ghcr.io/org/image-a:latest",
		"ghcr.io/org/image-b:v1.2.3",
		"ghcr.io/another/repo:tag",
	}

	var firstCredentials string

	for _, ref := range imageRefs {
		credentials, err := encodedConfigCredentials(newTestLogger(t), ref)
		require.NoError(t, err)
		assert.NotEmpty(t, credentials)

		if firstCredentials == "" {
			firstCredentials = credentials
		} else {
			assert.Equal(t, firstCredentials, credentials,
				"expected identical credentials for all images from same registry")
		}
	}
}

// TestEncodedConfigCredentials_RegistryMissingFromConfig verifies that
// encodedConfigCredentials returns empty credentials when the config file
// contains entries for other registries but not the requested one.
func TestEncodedConfigCredentials_RegistryMissingFromConfig(t *testing.T) {
	writeTestDockerConfig(t, map[string]map[string]string{
		"docker.io": {
			"username": "docker-user",
			"password": "docker-pass",
		},
	})

	credentials, err := encodedConfigCredentials(newTestLogger(t), "ghcr.io/test/image:latest")
	require.NoError(t, err)
	assert.Empty(t, credentials)
}

// TestEncodedConfigCredentials_EmptyAuthsMap verifies that a config file with
// an empty `auths` map returns empty credentials without error.
func TestEncodedConfigCredentials_EmptyAuthsMap(t *testing.T) {
	writeTestDockerConfig(t, map[string]map[string]string{})

	credentials, err := encodedConfigCredentials(newTestLogger(t), "ghcr.io/test/image:latest")
	require.NoError(t, err)
	assert.Empty(t, credentials)
}

// TestEncodedConfigCredentials_MalformedConfigJSON verifies that encodedConfigCredentials
// returns an error when the config file contains malformed JSON.
func TestEncodedConfigCredentials_MalformedConfigJSON(t *testing.T) {
	tempDir, err := os.MkdirTemp("", "watchtower-test-docker-config")
	require.NoError(t, err)

	defer os.RemoveAll(tempDir)

	configPath := filepath.Join(tempDir, "config.json")
	writeErr := os.WriteFile(configPath, []byte("not valid json {{{"), 0o600)
	require.NoError(t, writeErr)

	t.Setenv("DOCKER_CONFIG", tempDir)
	t.Setenv("HOME", tempDir)
	dockerCliConfig.SetDir(tempDir)

	credentials, err := encodedConfigCredentials(newTestLogger(t), "ghcr.io/test/image:latest")
	require.Error(t, err)
	assert.Empty(t, credentials)
}

// TestEncodedAuth_FallsThroughToConfigWhenEnvPartiallySet verifies that
// EncodedAuth falls through to encodedConfigCredentials when env vars are
// partially set (one present, one missing) and a valid config file exists.
func TestEncodedAuth_FallsThroughToConfigWhenEnvPartiallySet(t *testing.T) {
	writeTestDockerConfig(t, map[string]map[string]string{
		"ghcr.io": {
			"username": "cfg-user",
			"password": "cfg-pass",
		},
	})

	t.Setenv("REPO_USER", "env-only-user")
	t.Setenv("REPO_PASS", "")

	credentials, err := EncodedAuth(newTestLogger(t), "ghcr.io/test/image:latest")
	require.NoError(t, err)
	assert.NotEmpty(t, credentials)

	authConfig := decodeEncodedAuth(t, credentials)
	assert.Equal(t, "cfg-user", authConfig["username"])
	assert.Equal(t, "cfg-pass", authConfig["password"])
}

// TestEncodedAuth_EnvPartiallySetWithUnconfiguredRegistry verifies that
// EncodedAuth returns empty credentials without error when env vars are
// partially set and the config file has no entry for the requested registry.
func TestEncodedAuth_EnvPartiallySetWithUnconfiguredRegistry(t *testing.T) {
	writeTestDockerConfig(t, map[string]map[string]string{
		"docker.io": {
			"username": "docker-user",
			"password": "docker-pass",
		},
	})

	t.Setenv("REPO_USER", "env-only-user")
	t.Setenv("REPO_PASS", "")

	credentials, err := EncodedAuth(newTestLogger(t), "ghcr.io/test/image:latest")
	require.NoError(t, err)
	assert.Empty(t, credentials)
}

// TestEncodedAuth_TraceLogsOmitSecrets verifies that trace-level credential logs
// never include password or token material from config or environment sources.
// The capture logger is Trace-level and is passed into production so Trace branches run.
func TestEncodedAuth_TraceLogsOmitSecrets(t *testing.T) {
	const (
		secretPass  = "super-secret-repo-pass"
		secretToken = "super-secret-identity-token"
	)

	logBuf := &bytes.Buffer{}
	log := logging.New(logging.LogfmtWriter(logBuf), logging.TraceLevel)

	t.Run("environment credentials", func(t *testing.T) {
		logBuf.Reset()

		t.Setenv("REPO_USER", "env-user")
		t.Setenv("REPO_PASS", secretPass)
		t.Setenv("REPO_REGISTRY", "")

		_, err := encodedEnvAuth(log, "ghcr.io/owner/image")
		require.NoError(t, err)

		out := logBuf.String()
		// Positive: Trace path ran and logged non-sensitive indicators.
		assert.Contains(t, out, "Using environment credentials")
		assert.Contains(t, out, "has_username=true")
		assert.Contains(t, out, "has_password=true")
		assert.NotContains(t, out, secretPass)
		assert.NotContains(t, out, "env-user")
	})

	t.Run("config credentials", func(t *testing.T) {
		logBuf.Reset()

		writeTestDockerConfig(t, map[string]map[string]string{
			"ghcr.io": {
				"username": "cfg-user",
				"password": secretPass,
			},
		})

		t.Setenv("REPO_USER", "")
		t.Setenv("REPO_PASS", "")

		_, err := encodedConfigCredentials(log, "ghcr.io/org/app:latest")
		require.NoError(t, err)

		out := logBuf.String()
		assert.Contains(t, out, "Using config credentials")
		assert.Contains(t, out, "has_username=true")
		assert.Contains(t, out, "has_password=true")
		assert.NotContains(t, out, secretPass)
		assert.NotContains(t, out, "cfg-user")
	})

	t.Run("identity token credentials", func(t *testing.T) {
		logBuf.Reset()

		tempDir, err := os.MkdirTemp("", "watchtower-test-docker-config")
		require.NoError(t, err)

		defer os.RemoveAll(tempDir)

		configContent, err := json.Marshal(map[string]any{
			"auths": map[string]any{
				"ghcr.io": map[string]string{
					"identitytoken": secretToken,
				},
			},
		})
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(tempDir, "config.json"), configContent, 0o600))

		t.Setenv("DOCKER_CONFIG", tempDir)
		t.Setenv("DOCKER_AUTH_CONFIG", "")
		t.Setenv("HOME", tempDir)
		dockerCliConfig.SetDir(tempDir)

		_, err = encodedConfigCredentials(log, "ghcr.io/org/app:latest")
		require.NoError(t, err)

		out := logBuf.String()
		assert.Contains(t, out, "Using config credentials")
		assert.Contains(t, out, "has_identity_tok")
		assert.NotContains(t, out, secretToken)
	})
}

// TestEncodedConfigCredentials_InvalidImageRef verifies that encodedConfigCredentials
// returns an error when the image reference is invalid and cannot be parsed.
func TestEncodedConfigCredentials_InvalidImageRef(t *testing.T) {
	tempDir, err := os.MkdirTemp("", "watchtower-test-docker-config")
	require.NoError(t, err)

	defer os.RemoveAll(tempDir)

	t.Setenv("DOCKER_CONFIG", tempDir)
	t.Setenv("HOME", tempDir)
	dockerCliConfig.SetDir(tempDir)

	credentials, err := encodedConfigCredentials(newTestLogger(t), "")
	require.Error(t, err)
	assert.Empty(t, credentials)
}

// resetEncodedAuthCache clears cached encoded auth entries, so Docker config
// changes in one test do not leak into another.
func resetEncodedAuthCache() {
	initEncodedAuthCache()
	encodedAuthCache.InvalidateAll()
}

// TestEncodedConfigCredentials_CacheHitAndMtimeInvalidation verifies that
// cached config credentials are served while config.json keeps its mtime,
// even when its contents change, and are read again once the mtime changes.
func TestEncodedConfigCredentials_CacheHitAndMtimeInvalidation(t *testing.T) {
	resetEncodedAuthCache()
	t.Cleanup(resetEncodedAuthCache)

	tempDir := writeTestDockerConfig(t, map[string]map[string]string{
		"ghcr.io": {
			"username": "cache-user",
			"password": "cache-pass",
		},
	})

	first, err := encodedConfigCredentials(newTestLogger(t), "ghcr.io/org/app:latest")
	require.NoError(t, err)
	require.NotEmpty(t, first)

	configPath := filepath.Join(tempDir, "config.json")
	updated, err := json.Marshal(map[string]any{
		"auths": map[string]any{
			"ghcr.io": map[string]string{
				"username": "cache-user",
				"password": "rotated-pass",
			},
		},
	})
	require.NoError(t, err)

	// Rewrite the credentials but keep the original mtime, so only a cache
	// hit returns the first credentials.
	mtime := time.Unix(0, configFileModTime(tempDir))

	require.NoError(t, os.WriteFile(configPath, updated, 0o600))
	require.NoError(t, os.Chtimes(configPath, mtime, mtime))

	second, err := encodedConfigCredentials(newTestLogger(t), "ghcr.io/org/app:latest")
	require.NoError(t, err)
	assert.Equal(t, first, second, "an unchanged mtime must serve the cached credentials")

	future := time.Now().Add(2 * time.Second)
	require.NoError(t, os.Chtimes(configPath, future, future))

	third, err := encodedConfigCredentials(newTestLogger(t), "ghcr.io/org/app:latest")
	require.NoError(t, err)
	require.NotEmpty(t, third)
	assert.NotEqual(t, first, third)
}

func TestEncodedConfigCredentials_FailedLookupNotCached(t *testing.T) {
	resetEncodedAuthCache()
	t.Cleanup(resetEncodedAuthCache)

	tempDir := t.TempDir()
	configPath := filepath.Join(tempDir, "config.json")
	require.NoError(t, os.WriteFile(configPath, []byte("{"), 0o600))

	t.Setenv("DOCKER_CONFIG", tempDir)
	t.Setenv("DOCKER_AUTH_CONFIG", "")
	t.Setenv("HOME", tempDir)
	dockerCliConfig.SetDir(tempDir)

	mtime := configFileModTime(tempDir)

	empty, err := encodedConfigCredentials(newTestLogger(t), "ghcr.io/org/app:latest")
	require.Error(t, err)
	require.ErrorIs(t, err, errFailedLoadDockerConfig)
	assert.Empty(t, empty)

	valid, err := json.Marshal(map[string]any{
		"auths": map[string]any{
			"ghcr.io": map[string]string{
				"username": "later-user",
				"password": "later-pass",
			},
		},
	})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(configPath, valid, 0o600))
	require.NoError(t, os.Chtimes(configPath, time.Unix(0, mtime), time.Unix(0, mtime)))

	got, err := encodedConfigCredentials(newTestLogger(t), "ghcr.io/org/app:latest")
	require.NoError(t, err)
	require.NotEmpty(t, got)
}

// writeTestDockerConfig writes a Docker config.json with registry entries and
// makes the test use it.
//
// Parameters:
//   - t: Test that owns the directory.
//   - auths: Registry entries for the config's auths map.
//
// Returns:
//   - string: Path of the directory holding config.json.
func writeTestDockerConfig(t *testing.T, auths map[string]map[string]string) string {
	t.Helper()

	content, err := json.Marshal(map[string]any{
		"auths": auths,
	})
	require.NoError(t, err)

	return writeTestDockerConfigFile(t, string(content))
}

// writeTestDockerConfigFile writes a Docker config.json into a temporary
// directory and points DOCKER_CONFIG and HOME at it. It empties
// DOCKER_AUTH_CONFIG, whose credentials would override the file. The test
// framework removes the directory and restores the variables when the test ends.
//
// Parameters:
//   - t: Test that uses the config.
//   - content: JSON content of the file.
//
// Returns:
//   - string: Path of the directory holding config.json.
func writeTestDockerConfigFile(t *testing.T, content string) string {
	t.Helper()

	tempDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(tempDir, "config.json"), []byte(content), 0o600))

	t.Setenv("DOCKER_CONFIG", tempDir)
	t.Setenv("DOCKER_AUTH_CONFIG", "")
	t.Setenv("HOME", tempDir)
	dockerCliConfig.SetDir(tempDir)

	return tempDir
}

// helperCredentials returns the shell command with which a test credential helper
// replies with credentials. The reply has "secret" as the password.
//
// Parameters:
//   - username: User name in the reply.
//
// Returns:
//   - string: The shell command.
func helperCredentials(username string) string {
	return `echo '{"Username":"` + username + `","Secret":"secret"}'`
}

// writeTestCredentialHelper writes a Docker credential helper as a shell script
// that treats one server differently from all others.
//
// Parameters:
//   - t: Test that uses the helper.
//   - dir: Directory for the program. The test has to add it to PATH.
//   - name: Name of the helper in a Docker config file.
//   - server: Server address that gets its own reply.
//   - reply: Shell command for a request about the server.
//   - otherReply: Shell command for a request about any other server.
func writeTestCredentialHelper(t *testing.T, dir, name, server, reply, otherReply string) {
	t.Helper()

	script := `#!/bin/sh
read -r server
if [ "$server" = "` + server + `" ]; then
	` + reply + `
else
	` + otherReply + `
fi
`

	path := filepath.Join(dir, "docker-credential-"+name)
	require.NoError(t, os.WriteFile(path, []byte(script), 0o700))
}

// decodeEncodedAuth decodes a base64-encoded auth string and unmarshals it
// into a username/password map. It is a test helper that fatals on failure.
func decodeEncodedAuth(t *testing.T, encoded string) map[string]string {
	t.Helper()

	decoded, decodeErr := base64.URLEncoding.DecodeString(encoded)
	require.NoError(t, decodeErr)

	var authConfig map[string]string

	unmarshalErr := json.Unmarshal(decoded, &authConfig)
	require.NoError(t, unmarshalErr)

	return authConfig
}
