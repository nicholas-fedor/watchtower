package ephemeral

import (
	"context"
	"errors"
	"fmt"
	"path"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/rs/zerolog"

	cerrdefs "github.com/containerd/errdefs"
	dockerContainer "github.com/moby/moby/api/types/container"
	dockerNetwork "github.com/moby/moby/api/types/network"
	dockerClient "github.com/moby/moby/client"

	"github.com/nicholas-fedor/watchtower/internal/container"
	"github.com/nicholas-fedor/watchtower/internal/container/labels"
	"github.com/nicholas-fedor/watchtower/internal/observability/logging"
)

// Environment variable keys the old Watchtower passes to its orchestrator.
// The orchestrator reads them through these constants, so both sides of the
// handoff share one spelling.
const (
	// OrchestratorOldIDEnv holds the old container's full ID.
	OrchestratorOldIDEnv = "WT_ORCHESTRATOR_OLD_ID"
	// OrchestratorNewImageEnv holds the image reference the replacement is
	// created from.
	OrchestratorNewImageEnv = "WT_ORCHESTRATOR_NEW_IMAGE"
	// OrchestratorOriginalNameEnv holds the name the replacement takes over.
	OrchestratorOriginalNameEnv = "WT_ORCHESTRATOR_ORIGINAL_NAME"
	// OrchestratorContainerChainEnv holds the container chain label.
	OrchestratorContainerChainEnv = "WT_ORCHESTRATOR_CONTAINER_CHAIN"
	// OrchestratorCleanupEnv holds whether the old image is removed after the
	// handoff.
	OrchestratorCleanupEnv = "WT_ORCHESTRATOR_CLEANUP"
	// OrchestratorNetworkContainerEnv holds the name or ID of the container
	// whose network namespace the old container joins, empty when it has a
	// network of its own.
	OrchestratorNetworkContainerEnv = "WT_ORCHESTRATOR_NETWORK_CONTAINER"
)

// orchestratorCleanupTimeout is the timeout for cleanup operations on failed orchestrator creation.
const orchestratorCleanupTimeout = 5 * time.Second

// Docker connection environment variable keys.
const (
	// dockerHostEnv is the environment variable key for the Docker daemon host.
	dockerHostEnv = "DOCKER_HOST"
	// dockerTLSEnv is the environment variable key for TLS verification.
	dockerTLSEnv = "DOCKER_TLS_VERIFY"
	// dockerCertPathEnv is the environment variable key for TLS certificate path.
	dockerCertPathEnv = "DOCKER_CERT_PATH"
	// dockerAPIVersionEnv is the environment variable key for the Docker API version.
	dockerAPIVersionEnv = "DOCKER_API_VERSION"
)

// Environment variable keys of the configuration options in ClientSettings,
// which the orchestrator's own settings read.
const (
	// removeVolumesEnv is the environment variable of the remove-volumes
	// configuration option.
	removeVolumesEnv = "WATCHTOWER_REMOVE_VOLUMES"
	// cpuCopyModeEnv is the environment variable of the cpu-copy-mode
	// configuration option.
	cpuCopyModeEnv = "WATCHTOWER_CPU_COPY_MODE"
	// memorySwappinessEnv is the environment variable of the option that
	// clears memory swappiness.
	memorySwappinessEnv = "WATCHTOWER_DISABLE_MEMORY_SWAPPINESS"
)

// Default Docker socket paths for different platforms and runtimes.
const (
	// defaultUnixSocketPath is the standard Docker socket path on Unix systems.
	defaultUnixSocketPath = "/var/run/docker.sock"
	// defaultWindowsPipePath is the standard Docker named pipe path on Windows.
	defaultWindowsPipePath = "//./pipe/docker_engine"
)

// envPartsCount is the expected number of parts when splitting "KEY=VALUE" strings.
const envPartsCount = 2

// Remote Docker connection schemes that do not use a local socket.
// These require environment variable passthrough rather than socket mounting.
var remoteDockerSchemes = []string{
	"tcp://",
	"http://",
	"https://",
	"ssh://",
}

// Errors for ephemeral orchestrator operations.
var (
	// errEphemeralCreateFailed indicates a failure to create the ephemeral orchestrator container.
	errEphemeralCreateFailed = errors.New("failed to create ephemeral orchestrator container")
	// errEphemeralStartFailed indicates a failure to start the ephemeral orchestrator container.
	errEphemeralStartFailed = errors.New("failed to start ephemeral orchestrator container")
)

// ClientSettings holds the old instance's settings for the orchestrator's own
// Docker client, which removes the old container and creates its replacement.
type ClientSettings struct {
	// CPUCopyMode is the cpu-copy-mode configuration option.
	CPUCopyMode string
	// RemoveVolumes is the remove-volumes configuration option.
	RemoveVolumes bool
	// DisableMemorySwappiness is the configuration option that clears memory
	// swappiness in a recreated container.
	DisableMemorySwappiness bool
}

// dockerConnectionConfig holds the Docker connection configuration extracted from
// a source container's environment variables and bind mounts. This enables the
// ephemeral orchestrator to maintain the same Docker connection as the source
// container, supporting local sockets, Windows named pipes, remote TCP/TLS hosts,
// and socket proxies.
type dockerConnectionConfig struct {
	// Host is the DOCKER_HOST value (e.g., "unix:///var/run/docker.sock", "tcp://host:2375").
	Host string
	// TLSVerify is the source container's DOCKER_TLS_VERIFY value.
	//
	// A non-empty value is forwarded unchanged for the orchestrator's settings
	// to read. An empty or unset value is not forwarded.
	TLSVerify string
	// CertPath is the path to TLS certificates for remote connections.
	CertPath string
	// APIVersion is the pinned Docker API version (empty for autonegotiation).
	APIVersion string
	// SocketBind is the socket bind mount string for local connections (e.g., "/var/run/docker.sock:/var/run/docker.sock").
	// Empty for remote connections.
	SocketBind string
	// CertBinds are additional bind mounts for TLS certificate directories.
	// Only populated for remote TLS connections where certificates need to be mounted.
	CertBinds []string
	// IsLocal indicates whether the connection is to a local socket or named pipe.
	IsLocal bool
}

// CreateOrchestrator creates and starts the ephemeral orchestrator for
// a self-update, and removes it again when it cannot be started.
//
// The orchestrator's name comes from the source container's ID, so an
// orchestrator already holding it was left behind by an earlier attempt for
// the same container. Such a leftover is replaced unless it is still running.
//
// Parameters:
//   - log: Logger for the self-update.
//   - ctx: Context for cancellation and timeout control.
//   - api: Docker API that creates, starts, and removes the container.
//   - sourceContainer: Current Watchtower container being replaced.
//   - newImage: Image reference for the new Watchtower container.
//   - containerChain: Container chain label for lineage tracking.
//   - cleanup: When true, the orchestrator removes the old image after handoff.
//   - settings: The old instance's settings for the orchestrator's client.
//
// Returns:
//   - container.ContainerID: ID of the ephemeral orchestrator container.
//   - error: Non-nil if creation or start fails, nil on success.
func CreateOrchestrator(
	log *zerolog.Logger,
	ctx context.Context,
	api dockerClient.APIClient,
	sourceContainer *container.Container,
	newImage string,
	containerChain string,
	cleanup bool,
	settings ClientSettings,
) (container.ContainerID, error) {
	clogVal := log.With().
		Str("source_container", sourceContainer.Name()).
		Str("source_id", sourceContainer.ID().ShortID()).
		Str("new_image", newImage).
		Logger()
	clog := &clogVal

	clog.Debug().Msg("Creating ephemeral orchestrator for self-update")

	// Extract the Docker connection configuration from the source container.
	// This ensures the orchestrator uses the same connection method as the source,
	// supporting local sockets, named pipes, remote TCP/TLS, and socket proxies.
	connConfig := extractDockerConnectionConfig(sourceContainer, clog)

	clog.Debug().
		Str("docker_host", connConfig.Host).
		Bool("is_local", connConfig.IsLocal).
		Str("tls_verify", connConfig.TLSVerify).
		Str("api_version", connConfig.APIVersion).
		Msg("Extracted Docker connection configuration")

	// Build the orchestrator container configuration with Docker env vars.
	config := buildOrchestratorConfig(sourceContainer, newImage, containerChain, connConfig, cleanup, settings)

	// Build the host configuration with appropriate socket/TLS mounts.
	// The orchestrator inherits the source container's NetworkMode to ensure
	// network connectivity parity (e.g., host network for local Docker access).
	hostConfig := buildOrchestratorHostConfig(connConfig, sourceContainer)

	// Generate a deterministic container name based on the full source container ID.
	// Using the full ID instead of ShortID() guarantees uniqueness and avoids
	// potential collisions from the 12-character truncation.
	orchestratorName := "watchtower-orchestrator-" + string(sourceContainer.ID())

	clog.Debug().
		Str("orchestrator_name", orchestratorName).
		Msg("Creating ephemeral orchestrator container")

	// Create the container without specifying a platform.
	createOptions := dockerClient.ContainerCreateOptions{
		Config:           config,
		HostConfig:       hostConfig,
		NetworkingConfig: &dockerNetwork.NetworkingConfig{},
		Name:             orchestratorName,
	}

	resp, err := api.ContainerCreate(ctx, createOptions)
	if cerrdefs.IsConflict(err) && removeLeftoverOrchestrator(clog, ctx, api, orchestratorName) {
		resp, err = api.ContainerCreate(ctx, createOptions)
	}

	if err != nil {
		clog.Debug().
			Err(err).
			Msg("Failed to create ephemeral orchestrator container")

		return "", fmt.Errorf("%w: %w", errEphemeralCreateFailed, err)
	}

	orchestratorID := container.ContainerID(resp.ID)

	clog.Debug().
		Str("orchestrator_id", orchestratorID.ShortID()).
		Msg("Created ephemeral orchestrator container")

	// Start the orchestrator container.
	_, err = api.ContainerStart(
		ctx,
		resp.ID,
		dockerClient.ContainerStartOptions{},
	)
	if err != nil {
		clog.Debug().
			Err(err).
			Msg("Failed to start ephemeral orchestrator container")

		// Remove the created but not-started container. The cleanup ignores
		// the caller's cancellation, so it still runs when ctx ends.
		ctxCleanup, cancelCleanup := context.WithTimeout(
			context.WithoutCancel(ctx),
			orchestratorCleanupTimeout,
		)
		defer cancelCleanup()

		_, cleanupErr := api.ContainerRemove(
			ctxCleanup,
			resp.ID,
			dockerClient.ContainerRemoveOptions{Force: true},
		)
		if cleanupErr != nil {
			clog.Warn().
				Err(cleanupErr).
				Str("orchestrator_id", orchestratorID.ShortID()).
				Msg(logging.OrchestratorCleanupFailed)
		}

		return "", fmt.Errorf("%w: %w", errEphemeralStartFailed, err)
	}

	return orchestratorID, nil
}

// removeLeftoverOrchestrator removes the container holding the name a new
// orchestrator needs when it is an orchestrator that is not running.
//
// A running orchestrator may still be handing off, so it is kept. A container
// without the orchestrator label is kept too. A holder that is already gone
// leaves the name free.
//
// Parameters:
//   - clog: Logger for the self-update.
//   - ctx: Context for cancellation and timeout control.
//   - api: Docker API that inspects and removes the container.
//   - name: Name of the orchestrator to create.
//
// Returns:
//   - bool: True when the leftover was removed and the name is free.
func removeLeftoverOrchestrator(
	clog *zerolog.Logger,
	ctx context.Context,
	api dockerClient.APIClient,
	name string,
) bool {
	// The orchestrator removes itself on exit, so the holder can disappear
	// between the create and this inspect.
	inspect, err := api.ContainerInspect(ctx, name, dockerClient.ContainerInspectOptions{})
	if cerrdefs.IsNotFound(err) {
		clog.Debug().Msg("The container holding the orchestrator's name is already gone")

		return true
	}

	if err != nil {
		clog.Debug().Err(err).Msg("Could not inspect the container holding the orchestrator's name")

		return false
	}

	leftover := container.NewContainer(clog, &inspect.Container, nil)
	if !leftover.IsEphemeralOrchestrator() {
		clog.Debug().Msg("Keeping a container that holds the orchestrator's name but is not an orchestrator")

		return false
	}

	if leftover.IsRunning() {
		clog.Debug().
			Str("orchestrator_id", leftover.ID().ShortID()).
			Msg("Keeping a running orchestrator that may still be handing off")

		return false
	}

	_, err = api.ContainerRemove(ctx, string(leftover.ID()), dockerClient.ContainerRemoveOptions{Force: true})
	if cerrdefs.IsNotFound(err) {
		clog.Debug().
			Str("orchestrator_id", leftover.ID().ShortID()).
			Msg("The orchestrator left behind by an earlier self-update is already gone")

		return true
	}

	if err != nil {
		clog.Debug().
			Err(err).
			Str("orchestrator_id", leftover.ID().ShortID()).
			Msg("Could not remove an orchestrator left behind by an earlier self-update")

		return false
	}

	clog.Debug().
		Str("orchestrator_id", leftover.ID().ShortID()).
		Msg("Removed an orchestrator left behind by an earlier self-update")

	return true
}

// buildOrchestratorConfig builds the Docker container configuration for the
// ephemeral orchestrator.
//
// The configuration:
//   - Uses the same Watchtower image (no separate image pull needed)
//   - Runs with --self-update-orchestrator flag
//   - Passes old container ID, new image, original name, and container chain via environment
//   - Forwards Docker connection environment variables (DOCKER_HOST, DOCKER_TLS_VERIFY,
//     DOCKER_CERT_PATH, DOCKER_API_VERSION) to maintain connection parity with the source
//   - Passes the old instance's settings for the orchestrator's client
//   - Sets the orchestrator label for identification
//   - Sets no scope label. The Watchtower label still comes from the image, so
//     the orchestrator label is what tells it apart from Watchtower instances
//
// Parameters:
//   - sourceContainer: Current Watchtower container.
//   - newImage: Image reference for the new container.
//   - containerChain: Container chain label for lineage tracking.
//   - connConfig: Docker connection configuration extracted from the source container.
//   - cleanup: When true, the orchestrator removes the old image after handoff.
//   - settings: The old instance's settings for the orchestrator's client.
//
// Returns:
//   - *dockerContainer.Config: The container configuration.
func buildOrchestratorConfig(
	sourceContainer *container.Container,
	newImage string,
	containerChain string,
	connConfig *dockerConnectionConfig,
	cleanup bool,
	settings ClientSettings,
) *dockerContainer.Config {
	// Build the environment variables with orchestrator-specific values.
	env := []string{
		fmt.Sprintf("%s=%s", OrchestratorOldIDEnv, sourceContainer.ID()),
		fmt.Sprintf("%s=%s", OrchestratorNewImageEnv, newImage),
		fmt.Sprintf("%s=%s", OrchestratorOriginalNameEnv, sourceContainer.Name()),
		fmt.Sprintf("%s=%s", OrchestratorContainerChainEnv, containerChain),
		fmt.Sprintf("%s=%t", OrchestratorCleanupEnv, cleanup),
		fmt.Sprintf("%s=%s", OrchestratorNetworkContainerEnv, sourceContainer.NetworkContainer()),
	}

	env = append(env, settings.environment()...)

	// Forward Docker connection environment variables to maintain parity with the source.
	// This ensures the ephemeral orchestrator can connect to the same Docker daemon,
	// whether via local socket, remote TCP/TLS, or socket proxy.
	if connConfig != nil {
		env = appendDockerEnvVars(env, connConfig)
	}

	return &dockerContainer.Config{
		Image: newImage,
		Cmd:   []string{"--self-update-orchestrator"},
		Env:   env,
		Labels: map[string]string{
			// The image adds the Watchtower label, and this one tells the
			// orchestrator apart from Watchtower instances.
			labels.EphemeralOrchestrator: "true",
		},
	}
}

// environment returns the settings as the environment variables that the
// orchestrator's own settings read.
//
// Returns:
//   - []string: The variables in KEY=value form. They leave out an empty CPU
//     copy mode, which lets the orchestrator fall back to its default.
func (s ClientSettings) environment() []string {
	env := []string{
		fmt.Sprintf("%s=%t", removeVolumesEnv, s.RemoveVolumes),
		fmt.Sprintf("%s=%t", memorySwappinessEnv, s.DisableMemorySwappiness),
	}

	if s.CPUCopyMode != "" {
		env = append(env, fmt.Sprintf("%s=%s", cpuCopyModeEnv, s.CPUCopyMode))
	}

	return env
}

// buildOrchestratorHostConfig builds the Docker host configuration for the
// ephemeral orchestrator.
//
// The configuration ensures:
//   - AutoRemove for automatic cleanup on exit
//   - NetworkMode inherited from the source container for network parity
//   - For local connections: Docker socket mount for container management
//   - For remote connections: No socket mount. Relies on environment variables
//   - For TLS connections: Certificate directory mounts when certificates are on the host
//   - No port bindings to avoid conflicts
//   - No restart policy (one-shot container)
//
// Parameters:
//   - connConfig: Docker connection configuration indicating connection type and mounts.
//   - sourceContainer: Source container whose NetworkMode is inherited.
//
// Returns:
//   - *dockerContainer.HostConfig: The host configuration.
func buildOrchestratorHostConfig(
	connConfig *dockerConnectionConfig,
	sourceContainer *container.Container,
) *dockerContainer.HostConfig {
	var binds []string

	if connConfig != nil && connConfig.IsLocal {
		// Local connection: mount the Docker socket or named pipe.
		// This is the most common case for standard Docker installations.
		binds = append(binds, connConfig.SocketBind)
	}

	// Add TLS certificate bind mounts if present.
	// These are needed when the source container has TLS certificates
	// that must be accessible to the ephemeral orchestrator.
	if connConfig != nil && len(connConfig.CertBinds) > 0 {
		binds = append(binds, connConfig.CertBinds...)
	}

	// Inherit the source container's NetworkMode to ensure the orchestrator
	// has the same network access as the source (e.g., host network for
	// local Docker daemon communication, custom networks for proxy access).
	var networkMode dockerContainer.NetworkMode

	containerInfo := sourceContainer.ContainerInfo()
	if containerInfo != nil &&
		containerInfo.HostConfig != nil {
		networkMode = containerInfo.HostConfig.NetworkMode
	}

	return &dockerContainer.HostConfig{
		AutoRemove:  true,
		Binds:       binds,
		NetworkMode: networkMode,
		// No port bindings — avoids conflicts with the new Watchtower container
		// No restart policy — one-shot container that exits after orchestration
	}
}

// resolveDockerSocketBind derives the Docker socket bind mount from the source
// container's host configuration. It searches for a bind mount that references
// the Docker socket and returns the bind string.
//
// If no socket bind is found in the source config, it returns the platform-appropriate
// default socket path:
//   - Unix: "/var/run/docker.sock:/var/run/docker.sock"
//   - Windows: "//./pipe/docker_engine://./pipe/docker_engine" (named pipe)
//
// Parameters:
//   - sourceHostConfig: The source container's host configuration containing bind mounts.
//
// Returns:
//   - string: The Docker socket bind mount string.
func resolveDockerSocketBind(sourceHostConfig *dockerContainer.HostConfig) string {
	// Try to extract the socket bind from the source container's binds.
	if sourceHostConfig != nil {
		for _, bind := range sourceHostConfig.Binds {
			// Check if this bind mount references the Docker socket.
			// Supports both Unix socket paths and Windows named pipes.
			if isDockerSocketBind(bind) {
				return bind
			}
		}
	}

	// Fall back to platform-appropriate default.
	if isWindows() {
		return defaultWindowsPipePath + ":" + defaultWindowsPipePath
	}

	return defaultUnixSocketPath + ":" + defaultUnixSocketPath
}

// socketBindForPath returns the source container's bind mount that provides
// socketPath in the container, either the socket itself or a directory that
// holds it, keeping the mount unchanged. When several mounts provide it, the
// most specific one wins. Without such a mount, it binds socketPath to itself.
//
// Parameters:
//   - sourceHostConfig: The source container's host configuration containing bind mounts.
//   - socketPath: The socket path the source container's DOCKER_HOST names.
//
// Returns:
//   - string: The socket bind mount string.
func socketBindForPath(sourceHostConfig *dockerContainer.HostConfig, socketPath string) string {
	best, bestLen := "", -1

	// Compare cleaned paths so redundant separators and dot elements do not
	// hide a match. Container paths use Linux semantics, hence path, not filepath.
	cleanSocket := path.Clean(socketPath)

	if sourceHostConfig != nil {
		for _, bind := range sourceHostConfig.Binds {
			parsed, ok := container.ParseBind(bind)
			if !ok {
				continue
			}

			containerPath := path.Clean(parsed.Destination)

			provides := containerPath == cleanSocket ||
				strings.HasPrefix(cleanSocket, strings.TrimSuffix(containerPath, "/")+"/")
			if provides && len(containerPath) > bestLen {
				best, bestLen = bind, len(containerPath)
			}
		}
	}

	if best != "" {
		return best
	}

	return socketPath + ":" + socketPath
}

// isDockerSocketBind checks if a bind mount string references the Docker socket.
// It matches common patterns for both Unix sockets and Windows named pipes.
//
// This supports:
//   - Standard Unix socket: /var/run/docker.sock
//   - Alternative Unix socket: /run/docker.sock
//   - Rootless Docker: /run/user/<UID>/docker.sock
//   - Docker Desktop macOS: $HOME/.docker/run/docker.sock
//   - Windows named pipe: //./pipe/docker_engine
//   - Podman socket: /var/run/podman/podman.sock
//   - balenaOS socket: /var/run/balena-engine.sock
//
// Parameters:
//   - bind: The bind mount string to check (e.g., "/var/run/docker.sock:/var/run/docker.sock").
//
// Returns:
//   - bool: True if the bind mount references a Docker-compatible socket.
func isDockerSocketBind(bind string) bool {
	// Check for known Docker socket patterns.
	// The bind string format is "host_path:container_path[:options]".
	// We check the entire string to catch both host and container paths.
	socketPatterns := []string{
		"docker.sock",
		"docker_engine",
		"podman.sock",
		"balena-engine.sock",
	}

	for _, pattern := range socketPatterns {
		if strings.Contains(bind, pattern) {
			return true
		}
	}

	return false
}

// isWindows returns true if the current platform is Windows.
//
// Returns:
//   - bool: True on Windows platforms.
func isWindows() bool {
	return runtime.GOOS == "windows"
}

// extractDockerConnectionConfig extracts the Docker connection configuration from
// a source container's environment variables and bind mounts.
//
// This function:
//   - Parses DOCKER_HOST, DOCKER_TLS_VERIFY, DOCKER_CERT_PATH, and DOCKER_API_VERSION
//     from the source container's environment
//   - Detects whether the connection is local (socket/pipe) or remote (TCP/TLS/SSH)
//   - For local connections: mounts the socket DOCKER_HOST names, keeping the source
//     container's host path when it mounts that socket. Without a socket in DOCKER_HOST,
//     it uses the source container's socket mount or the platform-appropriate default
//   - For remote connections: prepares environment variables for passthrough
//   - For TLS connections: prepares certificate directory bind mounts if needed
//
// Parameters:
//   - sourceContainer: The source Watchtower container to extract configuration from.
//   - log: Logger for isLocalDockerHost diagnostics.
//
// Returns:
//   - *dockerConnectionConfig: The extracted connection configuration.
func extractDockerConnectionConfig(sourceContainer *container.Container, log *zerolog.Logger) *dockerConnectionConfig {
	config := &dockerConnectionConfig{
		// Default to local connection with platform-appropriate socket.
		IsLocal:    true,
		SocketBind: defaultSocketBind(),
	}

	// Extract environment variables from the source container.
	var containerEnv []string

	containerInfo := sourceContainer.ContainerInfo()
	if containerInfo != nil && containerInfo.Config != nil {
		containerEnv = containerInfo.Config.Env
	}

	// Parse Docker connection environment variables.
	for _, envVar := range containerEnv {
		key, value, found := parseEnvVar(envVar)
		if !found {
			continue
		}

		switch key {
		case dockerHostEnv:
			config.Host = value
		case dockerTLSEnv:
			config.TLSVerify = value
		case dockerCertPathEnv:
			config.CertPath = value
		case dockerAPIVersionEnv:
			config.APIVersion = value
		}
	}

	var sourceHostConfig *dockerContainer.HostConfig
	if containerInfo != nil {
		sourceHostConfig = containerInfo.HostConfig
	}

	// Determine connection type based on DOCKER_HOST.
	if config.Host != "" {
		config.IsLocal = isLocalDockerHost(log, config.Host)
	}

	switch socketPath := extractSocketPath(config.Host); {
	case !config.IsLocal:
		// Remote connection: no local mount is needed.
		config.SocketBind = ""
	case socketPath != "":
		// DOCKER_HOST names the socket, so the orchestrator mounts that
		// socket where the forwarded DOCKER_HOST expects it.
		config.SocketBind = socketBindForPath(sourceHostConfig, socketPath)
	default:
		// Without a socket path, find the source container's socket mount.
		config.SocketBind = resolveDockerSocketBind(sourceHostConfig)
	}

	// Prepare TLS certificate bind mounts for remote TLS connections.
	if !config.IsLocal && config.CertPath != "" {
		config.CertBinds = prepareTLSCertBinds(config.CertPath, sourceContainer)
	}

	return config
}

// appendDockerEnvVars appends Docker connection environment variables to the
// environment slice for the ephemeral orchestrator container.
//
// This ensures the orchestrator can connect to the same Docker daemon as the
// source container, regardless of connection type (local socket, remote TCP/TLS,
// or socket proxy).
//
// Parameters:
//   - env: The environment variable slice to append to.
//   - connConfig: The Docker connection configuration.
//
// Returns:
//   - []string: The updated environment variable slice.
func appendDockerEnvVars(env []string, connConfig *dockerConnectionConfig) []string {
	// Always forward DOCKER_HOST if set, as it determines the connection endpoint.
	if connConfig.Host != "" {
		env = append(env, fmt.Sprintf("%s=%s", dockerHostEnv, connConfig.Host))
	}

	// Forward TLS verification setting for remote connections.
	if connConfig.TLSVerify != "" {
		env = append(env, fmt.Sprintf("%s=%s", dockerTLSEnv, connConfig.TLSVerify))
	}

	// Forward TLS certificate path for remote TLS connections.
	if connConfig.CertPath != "" {
		env = append(env, fmt.Sprintf("%s=%s", dockerCertPathEnv, connConfig.CertPath))
	}

	// Forward API version if pinned.
	if connConfig.APIVersion != "" {
		env = append(env, fmt.Sprintf("%s=%s", dockerAPIVersionEnv, connConfig.APIVersion))
	}

	return env
}

// defaultSocketBind returns the platform-appropriate default Docker socket bind mount.
//
// Returns:
//   - string: The default socket bind mount string.
func defaultSocketBind() string {
	if isWindows() {
		return defaultWindowsPipePath + ":" + defaultWindowsPipePath
	}

	return defaultUnixSocketPath + ":" + defaultUnixSocketPath
}

// isLocalDockerHost determines whether a DOCKER_HOST value refers to a local
// connection (Unix socket or Windows named pipe) or a remote connection (TCP/TLS/SSH).
//
// Local connections include:
//   - unix:///path/to/socket (Unix domain socket)
//   - npipe:////./pipe/docker_engine (Windows named pipe)
//
// Remote connections include:
//   - tcp://host:port (TCP, possibly with TLS)
//   - http://host:port (HTTP)
//   - https://host:port (HTTPS with TLS)
//   - ssh://user@host (SSH tunnel)
//
// Parameters:
//   - host: The DOCKER_HOST value to check.
//
// Returns:
//   - bool: True if the connection is local, false if remote.
func isLocalDockerHost(log *zerolog.Logger, host string) bool {
	// URL schemes are case-insensitive.
	lowerHost := strings.ToLower(host)

	// Check for remote connection schemes.
	for _, scheme := range remoteDockerSchemes {
		if strings.HasPrefix(lowerHost, scheme) {
			return false
		}
	}

	// Unix sockets and Windows named pipes are local.
	// Also handle scheme-less paths that start with / (Unix) or // (Windows pipe).
	if strings.HasPrefix(lowerHost, "unix://") ||
		strings.HasPrefix(lowerHost, "npipe://") ||
		strings.HasPrefix(host, "/") ||
		strings.HasPrefix(host, "//") {
		return true
	}

	// Default to local for unrecognized schemes (conservative approach).
	log.Warn().Msgf("unrecognized host scheme for %q, treating as local", host)

	return true
}

// extractSocketPath extracts the socket file path from a DOCKER_HOST value.
//
// For Unix sockets, it strips the "unix://" prefix.
// For Windows named pipes, it strips the "npipe://" prefix.
//
// Parameters:
//   - host: The DOCKER_HOST value.
//
// Returns:
//   - string: The socket file path, or empty string if extraction fails.
func extractSocketPath(host string) string {
	// Handle the unix:// and npipe:// (Windows named pipe) schemes, whose
	// names are case-insensitive. The path keeps its case.
	for _, scheme := range []string{"unix://", "npipe://"} {
		if strings.HasPrefix(strings.ToLower(host), scheme) {
			return host[len(scheme):]
		}
	}

	// Handle scheme-less paths.
	if strings.HasPrefix(host, "/") || strings.HasPrefix(host, "//") {
		return host
	}

	return ""
}

// parseEnvVar parses an environment variable string in "KEY=VALUE" format.
//
// Parameters:
//   - envVar: The environment variable string to parse.
//
// Returns:
//   - string: The environment variable key.
//   - string: The environment variable value.
//   - bool: True if the string was successfully parsed.
func parseEnvVar(envVar string) (string, string, bool) {
	parts := strings.SplitN(envVar, "=", envPartsCount)
	if len(parts) != envPartsCount {
		return "", "", false
	}

	return parts[0], parts[1], true
}

// prepareTLSCertBinds prepares bind mounts for TLS certificate directories.
//
// When using a remote Docker host with TLS, the ephemeral orchestrator needs
// access to the TLS certificates (ca.pem, cert.pem, key.pem). This function
// examines the source container's bind mounts to find certificate-related mounts
// and prepares corresponding bind strings for the orchestrator.
//
// Parameters:
//   - certPath: The DOCKER_CERT_PATH value from the source container.
//   - sourceContainer: The source container to extract bind mounts from.
//
// Returns:
//   - []string: List of bind mount strings for TLS certificates.
func prepareTLSCertBinds(
	certPath string,
	sourceContainer *container.Container,
) []string {
	var certBinds []string

	// Get the source container's host config for bind mounts.
	var sourceHostConfig *dockerContainer.HostConfig

	containerInfo := sourceContainer.ContainerInfo()
	if containerInfo != nil {
		sourceHostConfig = containerInfo.HostConfig
	}

	if sourceHostConfig == nil {
		return certBinds
	}

	// Look for bind mounts that contain TLS certificate files.
	tlsFiles := []string{"ca.pem", "cert.pem", "key.pem"}

	for _, bind := range sourceHostConfig.Binds {
		parsed, ok := container.ParseBind(bind)
		if !ok {
			continue
		}

		// Check if this bind mount is for TLS certificates.
		// We check if the container path matches or is a parent of the cert path.
		for _, tlsFile := range tlsFiles {
			if strings.Contains(parsed.Destination, tlsFile) ||
				strings.Contains(parsed.Source, tlsFile) {
				certBinds = append(certBinds, bind)

				break
			}
		}

		// Also check if the entire cert directory is mounted.
		if certPath != "" && (parsed.Destination == certPath ||
			strings.HasPrefix(parsed.Destination, certPath+"/")) {
			// Avoid duplicates.
			if !containsBind(certBinds, bind) {
				certBinds = append(certBinds, bind)
			}
		}
	}

	return certBinds
}

// containsBind checks if a bind mount string is already present in the slice.
//
// Parameters:
//   - binds: The slice of bind mount strings.
//   - bind: The bind mount string to check.
//
// Returns:
//   - bool: True if the bind mount is already in the slice.
func containsBind(binds []string, bind string) bool {
	return slices.Contains(binds, bind)
}
