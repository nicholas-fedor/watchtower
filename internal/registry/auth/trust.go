package auth

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/distribution/reference"
	"github.com/maypok86/otter/v2"
	"github.com/maypok86/otter/v2/stats"
	"github.com/rs/zerolog"

	dockerCliConfig "github.com/docker/cli/cli/config"
	dockerConfigConfigfile "github.com/docker/cli/cli/config/configfile"
	dockerConfig "github.com/docker/cli/cli/config/types"

	"github.com/nicholas-fedor/watchtower/internal/registry/hosts"
)

const (
	// encodedAuthCacheMaximumSize is the maximum number of encoded auth entries.
	encodedAuthCacheMaximumSize = 256
	// encodedAuthCacheInitialCapacity is the initial otter cache capacity.
	encodedAuthCacheInitialCapacity = 16
	// encodedAuthTTL is how long encoded registry auth is reused.
	encodedAuthTTL = 2 * time.Minute
)

// Environment variables that hold the credentials for a registry.
const (
	// userEnv holds the user name.
	userEnv = "REPO_USER"
	// passwordEnv holds the password.
	passwordEnv = "REPO_PASS"
	// registryEnv names the registry the user name and password belong to, as
	// its host appears in image names. Empty means every registry.
	registryEnv = "REPO_REGISTRY"
)

// Errors for registry authentication operations.
var (
	// errInvalidEnvRegistry indicates a REPO_REGISTRY value that isn't a registry host.
	errInvalidEnvRegistry = errors.New(
		"REPO_REGISTRY must be a registry host as it appears in image names, such as ghcr.io",
	)
	// errOtherEnvRegistry indicates that REPO_USER and REPO_PASS belong to another registry than the image's.
	errOtherEnvRegistry = errors.New("registry auth environment variables belong to another registry")
	// errUnsetRegAuthVars indicates registry auth environment variables (REPO_USER, REPO_PASS) are not set.
	errUnsetRegAuthVars = errors.New(
		"registry auth environment variables (REPO_USER, REPO_PASS) not set",
	)
	// errFailedGetRegistryAddress indicates a failure to extract the registry address from an image reference.
	errFailedGetRegistryAddress = errors.New("failed to get registry address")
	// errFailedLoadDockerConfig indicates a failure to load the Docker configuration file.
	errFailedLoadDockerConfig = errors.New("failed to load Docker config")
	// errFailedMarshalAuthConfig indicates a failure to marshal the auth config to JSON.
	errFailedMarshalAuthConfig = errors.New("failed to marshal auth config to JSON")
	// errFailedGetCredentials indicates a failure to retrieve credentials from the Docker store.
	errFailedGetCredentials = errors.New("failed to get registry credentials")
)

var (
	// encodedAuthCache holds encoded Docker-config credentials by host and config dir.
	encodedAuthCache *otter.Cache[string, encodedAuthEntry]
	// encodedAuthCacheOnce initializes encodedAuthCache exactly once.
	encodedAuthCacheOnce sync.Once
)

// encodedAuthEntry stores encoded credentials and the Docker config mtime.
type encodedAuthEntry struct {
	encoded string
	mtime   int64
}

// encodedAuthExpiryCalculator applies encodedAuthTTL to otter cache entries.
type encodedAuthExpiryCalculator struct{}

// ExpireAfterCreate returns the TTL for a newly created auth cache entry.
func (e *encodedAuthExpiryCalculator) ExpireAfterCreate(_ otter.Entry[string, encodedAuthEntry]) time.Duration {
	return encodedAuthTTL
}

// ExpireAfterUpdate returns the TTL for an updated auth cache entry.
func (e *encodedAuthExpiryCalculator) ExpireAfterUpdate(_ otter.Entry[string, encodedAuthEntry], _ encodedAuthEntry) time.Duration {
	return encodedAuthTTL
}

// ExpireAfterRead preserves the remaining TTL when an auth cache entry is read.
func (e *encodedAuthExpiryCalculator) ExpireAfterRead(entry otter.Entry[string, encodedAuthEntry]) time.Duration {
	return entry.ExpiresAfter()
}

// initEncodedAuthCache initializes the encoded registry auth cache once.
//
// Otter construction failure panics because auth lookup cannot proceed without it.
func initEncodedAuthCache() {
	encodedAuthCacheOnce.Do(func() {
		cache, err := otter.New(
			&otter.Options[string, encodedAuthEntry]{
				MaximumSize:      encodedAuthCacheMaximumSize,
				InitialCapacity:  encodedAuthCacheInitialCapacity,
				ExpiryCalculator: &encodedAuthExpiryCalculator{},
				StatsRecorder:    stats.NewCounter(),
			},
		)
		if err != nil {
			panic("failed to initialize encoded auth cache: " + err.Error())
		}

		encodedAuthCache = cache
	})
}

// encodedAuthCacheKey builds a cache key from registry host and config directory.
//
// Parameters:
//   - server: Registry host address.
//   - configDir: Docker config directory.
//
// Returns:
//   - string: Cache key unique to that host and config path.
func encodedAuthCacheKey(server, configDir string) string {
	return server + "\x00" + configDir
}

// configFileModTime returns the config.json mtime in nanoseconds, or 0 if missing.
//
// Parameters:
//   - configDir: Docker config directory.
//
// Returns:
//   - int64: File modification time in nanoseconds, or 0 when the file is absent.
func configFileModTime(configDir string) int64 {
	configPath := filepath.Join(filepath.Clean(configDir), "config.json")

	//nolint:gosec // G703: Path traversal via taint analysis - DOCKER_CONFIG is an operator-provided directory.
	info, err := os.Stat(configPath)
	if err != nil {
		return 0
	}

	return info.ModTime().UnixNano()
}

// EncodedAuth attempts to retrieve encoded authentication credentials for a given image name.
//
// Credentials in the Docker config file come first. The REPO_USER and REPO_PASS
// environment variables are used when the config has no entry for the image's
// registry or can't be read. With REPO_REGISTRY set, they are used only for images
// from that registry.
//
// Parameters:
//   - imageName: Image reference string (e.g., "docker.io/library/alpine").
//
// Returns:
//   - string: Base64-encoded credentials string if successful, empty if none found.
//   - error: Non-nil when the Docker config file or its credential helper fails
//     and the environment credentials don't apply to the image. A missing file
//     isn't a failure.
func EncodedAuth(log *zerolog.Logger, imageName string) (string, error) {
	// Set up logging fields for tracking.
	fields := map[string]any{
		"image_ref": imageName,
	}

	log.Debug().
		Fields(fields).
		Msg("Attempting to retrieve auth credentials")

	configCredentials, configErr := encodedConfigCredentials(log, imageName)
	if configErr == nil && configCredentials != "" {
		log.Debug().
			Fields(fields).
			Msg("Successfully retrieved encoded auth credentials from config")

		return configCredentials, nil
	}

	if configErr != nil {
		log.Debug().
			Err(configErr).
			Fields(fields).
			Msg("Config auth not available, trying environment")
	} else {
		log.Debug().
			Fields(fields).
			Msg("No config credentials for registry, trying environment")
	}

	credentials, err := encodedEnvAuth(log, imageName)
	if err != nil {
		// Without usable environment credentials, a failed config lookup is the
		// error to report.
		if configErr != nil {
			return "", configErr
		}

		// Without any credentials for the registry, the pull is anonymous.
		return "", nil
	}

	if credentials != "" {
		log.Debug().
			Fields(fields).
			Msg("Successfully retrieved encoded auth credentials from environment")
	}

	return credentials, nil
}

// CheckEnvironment validates the REPO_REGISTRY environment variable.
//
// It logs a warning when the variable is set without the credentials it limits.
//
// Parameters:
//   - log: Logger for the warning.
//
// Returns:
//   - error: Non-nil when the value isn't a registry host.
func CheckEnvironment(log *zerolog.Logger) error {
	address, err := envRegistry(log)
	if err != nil {
		return err
	}

	if address != "" && (os.Getenv(userEnv) == "" || os.Getenv(passwordEnv) == "") {
		log.Warn().
			Str("registry", address).
			Msg("REPO_REGISTRY has no effect without REPO_USER and REPO_PASS")
	}

	return nil
}

// envRegistry returns the address of the registry that REPO_REGISTRY names.
//
// Parameters:
//   - log: Logger for diagnostics.
//
// Returns:
//   - string: The address in the form [GetRegistryAddress] returns for the
//     registry's images. Empty when the variable is unset.
//   - error: Non-nil when the value isn't a registry host.
func envRegistry(log *zerolog.Logger) (string, error) {
	value := os.Getenv(registryEnv)
	if value == "" {
		return "", nil
	}

	host := strings.TrimSpace(value)

	// A name without a dot or port, such as "ghcr", would count as a Docker Hub
	// user. It then ends up in the repository path, and so does any path after
	// the host.
	const repository = "owner/image"

	image := host + "/" + repository

	// A URL can carry credentials, so an invalid value stays out of the error and
	// the log.
	named, err := reference.ParseNormalizedNamed(image)
	if err != nil || reference.Path(named) != repository {
		return "", errInvalidEnvRegistry
	}

	// Image references allow malformed IPv6 addresses and any port number.
	parsed, err := url.Parse("//" + host)
	if err != nil {
		return "", errInvalidEnvRegistry
	}

	if port := parsed.Port(); port != "" {
		number, err := strconv.ParseUint(port, 10, 16)
		if err != nil || number == 0 {
			return "", errInvalidEnvRegistry
		}
	}

	return GetRegistryAddress(log, image)
}

// encodedEnvAuth encodes the credentials of the REPO_USER and REPO_PASS
// environment variables for an image.
//
// Parameters:
//   - log: Logger for diagnostics.
//   - imageRef: Image reference string for the registry comparison.
//
// Returns:
//   - string: Base64-encoded auth string if the credentials apply to the image.
//   - error: Non-nil when a variable is missing or invalid, or when
//     REPO_REGISTRY names another registry than the image's.
func encodedEnvAuth(log *zerolog.Logger, imageRef string) (string, error) {
	// Retrieve username and password from environment.
	username := os.Getenv(userEnv)
	password := os.Getenv(passwordEnv)

	if username == "" || password == "" {
		log.Debug().Msg("Environment auth variables not set")

		return "", errUnsetRegAuthVars
	}

	registry, err := envRegistry(log)
	if err != nil {
		return "", err
	}

	if registry != "" {
		address, err := GetRegistryAddress(log, imageRef)
		if err != nil {
			return "", fmt.Errorf("%w: %w", errFailedGetRegistryAddress, err)
		}

		if !strings.EqualFold(address, registry) {
			log.Debug().
				Str("image_ref", imageRef).
				Str("server", address).
				Str("credentials_registry", registry).
				Msg("Environment credentials belong to another registry")

			return "", errOtherEnvRegistry
		}
	}

	credentials := dockerConfig.AuthConfig{
		Username: username,
		Password: password,
	}

	log.Debug().
		Bool("has_username", true).
		Msg("Loaded auth credentials from environment")

	// Trace only non-sensitive presence indicators. Never log password or tokens.
	if log.GetLevel() == zerolog.TraceLevel {
		log.Trace().
			Bool("has_username", true).
			Bool("has_password", true).
			Msg("Using environment credentials")
	}

	// Encode and return the auth config.
	return encodeCredentials(log, credentials)
}

// encodedConfigCredentials retrieves authentication credentials from the Docker config file.
//
// Successful and empty lookups are cached by registry host and config directory.
// The cache is invalidated when config.json mtime changes or the TTL expires.
// Failed loads are not cached.
//
// Parameters:
//   - log: Logger for debug output.
//   - imageRef: Image reference string for registry lookup.
//
// Returns:
//   - string: Base64-encoded credentials string if found, empty if none.
//   - error: Non-nil if config loading or address retrieval fails, nil on success or if no auth is found.
func encodedConfigCredentials(log *zerolog.Logger, imageRef string) (string, error) {
	// Get the registry server address from the image reference.
	server, err := GetRegistryAddress(log, imageRef)

	// The config holds credentials per registry, so a reference without a
	// registry host has none there.
	if errors.Is(err, ErrMissingRegistryHost) {
		log.Debug().
			Str("image_ref", imageRef).
			Msg("Image reference names no registry host, no config credentials")

		return "", nil
	}

	if err != nil {
		log.Debug().
			Err(err).
			Str("image_ref", imageRef).
			Msg("Failed to get registry address")

		return "", fmt.Errorf("%w: %w", errFailedGetRegistryAddress, err)
	}

	// Use DOCKER_CONFIG or default to the root directory.
	configDir := os.Getenv("DOCKER_CONFIG")
	if configDir == "" {
		configDir = "/"

		log.Debug().
			Str("image_ref", imageRef).
			Msg("No DOCKER_CONFIG set, using default directory")
	}

	initEncodedAuthCache()

	mtime := configFileModTime(configDir)
	cacheKey := encodedAuthCacheKey(server, configDir)

	// Reuse encoded auth when the Docker config file has not changed.
	if entry, ok := encodedAuthCache.GetIfPresent(cacheKey); ok && entry.mtime == mtime {
		log.Debug().
			Str("image_ref", imageRef).
			Str("server", server).
			Msg("Using cached registry auth credentials")

		return entry.encoded, nil
	}

	// Load the Docker config file from the specified directory.
	configFile, err := dockerCliConfig.Load(configDir)
	if err != nil {
		log.Debug().
			Err(err).
			Str("image_ref", imageRef).
			Str("config_dir", configDir).
			Msg("Failed to load Docker config")

		return "", fmt.Errorf("%w: %w", errFailedLoadDockerConfig, err)
	}

	credentials, err := registryCredentials(configFile, server)
	if err != nil {
		log.Debug().
			Err(err).
			Str("image_ref", imageRef).
			Str("server", server).
			Msg("Failed to get registry credentials")

		return "", err
	}

	// Empty AuthConfig is a miss. Cache it so later lookups skip Load.
	if !hasUsableRegistryCredentials(credentials) {
		log.Debug().
			Str("image_ref", imageRef).
			Str("server", server).
			Str("config_file", configFile.Filename).
			Msg("No credentials found in config")

		encodedAuthCache.Set(cacheKey, encodedAuthEntry{mtime: mtime})

		return "", nil
	}

	// Log successful retrieval with non-sensitive presence flags only.
	log.Debug().
		Str("image_ref", imageRef).
		Bool("has_username", credentials.Username != "").
		Bool("has_password", credentials.Password != "").
		Bool("has_identity_tok", credentials.IdentityToken != "").
		Str("server", server).
		Str("config_file", configFile.Filename).
		Msg("Loaded auth credentials from config")

	if log.GetLevel() == zerolog.TraceLevel {
		log.Trace().
			Str("image_ref", imageRef).
			Bool("has_username", credentials.Username != "").
			Bool("has_password", credentials.Password != "").
			Bool("has_identity_tok", credentials.IdentityToken != "").
			Str("server", server).
			Msg("Using config credentials")
	}

	// Encode the auth config, including IdentityToken when set.
	encoded, err := encodeCredentials(log, credentials)
	if err != nil {
		return "", err
	}

	encodedAuthCache.Set(cacheKey, encodedAuthEntry{encoded: encoded, mtime: mtime})

	return encoded, nil
}

// hasUsableRegistryCredentials reports whether AuthConfig carries material the
// Docker daemon or registry HTTP clients can authenticate with.
//
// IdentityToken and Password are supported end to end via encodeCredentials and
// TransformAuth (Basic auth). RegistryToken-only entries are not accepted until
// a Bearer-auth path is implemented for them.
func hasUsableRegistryCredentials(credentials dockerConfig.AuthConfig) bool {
	if credentials == (dockerConfig.AuthConfig{}) {
		return false
	}

	if credentials.IdentityToken != "" {
		return true
	}

	// Password-only entries are used for PAT-style tokens (for example GHCR).
	if credentials.Password != "" {
		return true
	}

	return false
}

// registryCredentials returns a registry's credentials from the Docker config file.
//
// A registry with its own credential helper in the file uses that helper. Other
// registries use the default credential store or, without one, the entries in the
// file. Credentials in the DOCKER_AUTH_CONFIG environment variable override these.
//
// Parameters:
//   - configFile: Docker configuration file.
//   - server: Registry address in the form [GetRegistryAddress] returns.
//
// Returns:
//   - dockerConfig.AuthConfig: The credentials, empty if there are none.
//   - error: Non-nil if the credential helper fails.
func registryCredentials(
	configFile *dockerConfigConfigfile.ConfigFile,
	server string,
) (dockerConfig.AuthConfig, error) {
	var (
		credentials dockerConfig.AuthConfig
		err         error
	)

	// With an empty file, a lookup finds the credentials in DOCKER_AUTH_CONFIG. It
	// comes first so that they override the file under both Docker Hub names.
	for _, source := range []*dockerConfigConfigfile.ConfigFile{dockerConfigConfigfile.New(""), configFile} {
		credentials, err = source.GetAuthConfig(server)
		if err == nil && hasUsableRegistryCredentials(credentials) {
			return credentials, nil
		}

		if server != hosts.DockerRegistryHost {
			continue
		}

		// The lookup uses the URL under which "docker login" saves Docker Hub
		// credentials. Other tools and handwritten files can use the host name. A
		// helper can fail for the name it doesn't know, so a failure for the host
		// name leaves the result for the URL in place.
		hostCredentials, hostErr := source.GetCredentialsStore(server).Get(server)
		if hostErr == nil && hasUsableRegistryCredentials(hostCredentials) {
			return hostCredentials, nil
		}
	}

	if err != nil {
		return dockerConfig.AuthConfig{}, fmt.Errorf("%w: %w", errFailedGetCredentials, err)
	}

	return credentials, nil
}

// encodeCredentials Base64 encodes an AuthConfig struct for HTTP transmission.
//
// It marshals the struct to JSON and applies URL-safe base64 encoding.
//
// Parameters:
//   - authConfig: Authentication configuration to encode.
//
// Returns:
//   - string: Base64-encoded auth string if successful.
//   - error: Non-nil if marshaling fails, nil on success.
func encodeCredentials(log *zerolog.Logger, authConfig dockerConfig.AuthConfig) (string, error) {
	// Set up logging fields with non-sensitive username presence indicator.
	fields := map[string]any{
		"has_username": authConfig.Username != "",
	}

	// Marshal the auth config to JSON.
	//nolint:gosec // G117: This is the expected standard Docker auth format
	buf, err := json.Marshal(authConfig)
	if err != nil {
		log.Debug().
			Err(err).
			Fields(fields).
			Msg("Failed to marshal auth config to JSON")

		return "", fmt.Errorf("%w: %w", errFailedMarshalAuthConfig, err)
	}

	// Encode the JSON to base64 for safe transmission.
	encoded := base64.URLEncoding.EncodeToString(buf)

	log.Debug().
		Fields(fields).
		Msg("Encoded auth config")

	return encoded, nil
}
