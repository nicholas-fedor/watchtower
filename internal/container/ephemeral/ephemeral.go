package ephemeral

import (
	"context"
	"errors"
	"fmt"
	"path"
	"slices"
	"time"

	"github.com/rs/zerolog"

	cerrdefs "github.com/containerd/errdefs"
	dockerContainer "github.com/moby/moby/api/types/container"
	dockerMount "github.com/moby/moby/api/types/mount"
	dockerNetwork "github.com/moby/moby/api/types/network"
	dockerClient "github.com/moby/moby/client"

	"github.com/nicholas-fedor/watchtower/internal/container"
	"github.com/nicholas-fedor/watchtower/internal/container/labels"
	"github.com/nicholas-fedor/watchtower/internal/observability/logging"
	dockerConfig "github.com/nicholas-fedor/watchtower/internal/settings/config/docker"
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
	// Docker is the old instance's connection to the Docker daemon.
	Docker dockerConfig.Docker
	// RemoveVolumes is the remove-volumes configuration option.
	RemoveVolumes bool
	// DisableMemorySwappiness is the configuration option that clears memory
	// swappiness in a recreated container.
	DisableMemorySwappiness bool
}

// sourceMount is a mount of the source container, given either as a bind
// string or as a mount specification.
type sourceMount struct {
	// mount is the mount specification, or nil for a bind string.
	mount *dockerMount.Mount
	// bind is the bind string, or empty for a mount specification.
	bind string
	// destination is the mount's cleaned path inside the container.
	destination string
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

	settings.Docker = resolveCertPath(settings.Docker, sourceContainer)
	binds, mounts := connectionMounts(settings.Docker, sourceContainer)

	// A volume's driver options in a mount specification can include
	// credentials, which the log leaves out by listing each mount's source
	// and target alone.
	mountPaths := make([]string, 0, len(mounts))
	for _, m := range mounts {
		mountPaths = append(mountPaths, m.Source+":"+m.Target)
	}

	clog.Debug().
		Str("docker_host", settings.Docker.Host).
		Bool("tls_verify", settings.Docker.TLSVerify).
		Str("api_version", settings.Docker.APIVersion).
		Strs("binds", binds).
		Strs("mounts", mountPaths).
		Msg("Passing the Docker connection to the orchestrator")

	config := buildOrchestratorConfig(sourceContainer, newImage, containerChain, cleanup, settings)

	// The orchestrator inherits the source container's network mode, so it
	// reaches a socket proxy or remote daemon the same way.
	hostConfig := buildOrchestratorHostConfig(binds, mounts, sourceContainer)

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
//   - Passes the old instance's settings for the orchestrator's client, including
//     its Docker connection
//   - Sets the orchestrator label for identification
//   - Sets no scope label. The Watchtower label still comes from the image, so
//     the orchestrator label is what tells it apart from Watchtower instances
//
// Parameters:
//   - sourceContainer: Current Watchtower container.
//   - newImage: Image reference for the new container.
//   - containerChain: Container chain label for lineage tracking.
//   - cleanup: When true, the orchestrator removes the old image after handoff.
//   - settings: The old instance's settings for the orchestrator's client.
//
// Returns:
//   - *dockerContainer.Config: The container configuration.
func buildOrchestratorConfig(
	sourceContainer *container.Container,
	newImage string,
	containerChain string,
	cleanup bool,
	settings ClientSettings,
) *dockerContainer.Config {
	env := slices.Concat([]string{
		fmt.Sprintf("%s=%s", OrchestratorOldIDEnv, sourceContainer.ID()),
		fmt.Sprintf("%s=%s", OrchestratorNewImageEnv, newImage),
		fmt.Sprintf("%s=%s", OrchestratorOriginalNameEnv, sourceContainer.Name()),
		fmt.Sprintf("%s=%s", OrchestratorContainerChainEnv, containerChain),
		fmt.Sprintf("%s=%t", OrchestratorCleanupEnv, cleanup),
		fmt.Sprintf("%s=%s", OrchestratorNetworkContainerEnv, sourceContainer.NetworkContainer()),
	}, settings.environment())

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

// environment returns the settings as environment variables for the
// orchestrator.
//
// Returns:
//   - []string: The variables in KEY=value form. They leave out empty values,
//     which the orchestrator's defaults cover.
func (s ClientSettings) environment() []string {
	env := []string{
		fmt.Sprintf("%s=%t", removeVolumesEnv, s.RemoveVolumes),
		fmt.Sprintf("%s=%t", memorySwappinessEnv, s.DisableMemorySwappiness),
	}

	if s.CPUCopyMode != "" {
		env = append(env, fmt.Sprintf("%s=%s", cpuCopyModeEnv, s.CPUCopyMode))
	}

	for name, value := range s.Docker.Environment() {
		if value != "" {
			env = append(env, name+"="+value)
		}
	}

	return env
}

// buildOrchestratorHostConfig builds the Docker host configuration for the
// ephemeral orchestrator.
//
// The configuration ensures:
//   - AutoRemove for automatic cleanup on exit
//   - NetworkMode inherited from the source container for network parity
//   - The source container's mounts of the Docker socket and certificates, in
//     the form the source container declares them
//   - No port bindings to avoid conflicts
//   - No restart policy (one-shot container)
//
// Parameters:
//   - binds: Bind strings of the Docker socket or TLS certificates.
//   - mounts: Mount specifications of the Docker socket or TLS certificates.
//   - sourceContainer: Source container whose NetworkMode is inherited.
//
// Returns:
//   - *dockerContainer.HostConfig: The host configuration.
func buildOrchestratorHostConfig(
	binds []string,
	mounts []dockerMount.Mount,
	sourceContainer *container.Container,
) *dockerContainer.HostConfig {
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
		Mounts:      mounts,
		NetworkMode: networkMode,
		// No port bindings — avoids conflicts with the new Watchtower container
		// No restart policy — one-shot container that exits after orchestration
	}
}

// sourceMounts returns the source container's bind strings and its bind and
// named volume mount specifications. Other mount types cannot provide a
// socket or files from outside the container.
//
// Parameters:
//   - sourceHostConfig: The source container's host configuration.
//
// Returns:
//   - []sourceMount: The mounts, bind strings first.
func sourceMounts(sourceHostConfig *dockerContainer.HostConfig) []sourceMount {
	if sourceHostConfig == nil {
		return nil
	}

	var mounts []sourceMount

	for _, bind := range sourceHostConfig.Binds {
		if parsed, ok := container.ParseBind(bind); ok {
			mounts = append(mounts, sourceMount{bind: bind, destination: path.Clean(parsed.Destination)})
		}
	}

	for i := range sourceHostConfig.Mounts {
		spec := &sourceHostConfig.Mounts[i]

		// Each container gets a fresh anonymous volume, which can't contain
		// the source container's socket or certificates.
		if spec.Type != dockerMount.TypeBind && spec.Type != dockerMount.TypeVolume ||
			spec.Source == "" || spec.Target == "" {
			continue
		}

		mounts = append(mounts, sourceMount{mount: spec, destination: path.Clean(spec.Target)})
	}

	return mounts
}

// mountFor returns the source container's mount that provides the container
// path, picking the one with the longest destination when more than one does.
//
// Parameters:
//   - mounts: The source container's mounts.
//   - containerPath: An absolute path inside the container.
//
// Returns:
//   - sourceMount: The providing mount.
//   - bool: False when no mount provides the path.
func mountFor(mounts []sourceMount, containerPath string) (sourceMount, bool) {
	var best sourceMount

	for _, candidate := range mounts {
		if container.IsUnderMount(containerPath, candidate.destination) &&
			len(candidate.destination) > len(best.destination) {
			best = candidate
		}
	}

	return best, best.destination != ""
}

// connectionMounts returns the mounts the orchestrator needs to connect to
// the Docker daemon that the old instance's settings name, in the form the
// source container declares them.
//
// The orchestrator reuses the source container's mount of a local socket, or
// mounts the same host path when the source container has none. When the
// settings include a certificate path, it also gets the mounts that provide
// ca.pem, cert.pem and key.pem there, since its client then loads them.
//
// Parameters:
//   - docker: The old instance's Docker connection settings, with an absolute
//     certificate path.
//   - sourceContainer: The source Watchtower container whose mounts the
//     orchestrator reuses.
//
// Returns:
//   - []string: The bind strings.
//   - []dockerMount.Mount: The mount specifications.
func connectionMounts(
	docker dockerConfig.Docker,
	sourceContainer *container.Container,
) ([]string, []dockerMount.Mount) {
	var sourceHostConfig *dockerContainer.HostConfig
	if containerInfo := sourceContainer.ContainerInfo(); containerInfo != nil {
		sourceHostConfig = containerInfo.HostConfig
	}

	available := sourceMounts(sourceHostConfig)

	var needed []sourceMount

	if socketPath, ok := docker.SocketPath(); ok {
		socket, found := mountFor(available, socketPath)
		if !found {
			socket = sourceMount{bind: socketPath + ":" + socketPath}
		}

		needed = append(needed, socket)
	}

	if docker.CertPath != "" {
		for _, file := range []string{"ca.pem", "cert.pem", "key.pem"} {
			// One mount can provide more than one file and the socket too, and
			// Docker rejects a container that mounts the same path twice.
			certificate, found := mountFor(available, path.Join(docker.CertPath, file))
			if found && !slices.Contains(needed, certificate) {
				needed = append(needed, certificate)
			}
		}
	}

	var (
		binds  []string
		mounts []dockerMount.Mount
	)

	for _, m := range needed {
		if m.mount != nil {
			mounts = append(mounts, *m.mount)
		} else {
			binds = append(binds, m.bind)
		}
	}

	return binds, mounts
}

// resolveCertPath returns the Docker settings with a relative certificate path
// resolved against the source container's working directory, where the old
// instance's client opens it.
//
// The orchestrator gets the absolute path, since its own working directory
// comes from the new image rather than from the source container.
//
// Parameters:
//   - docker: The old instance's Docker connection settings.
//   - sourceContainer: The source Watchtower container.
//
// Returns:
//   - dockerConfig.Docker: The settings with an absolute or empty certificate
//     path.
func resolveCertPath(docker dockerConfig.Docker, sourceContainer *container.Container) dockerConfig.Docker {
	if docker.CertPath == "" || path.IsAbs(docker.CertPath) {
		return docker
	}

	var workingDir string
	if containerInfo := sourceContainer.ContainerInfo(); containerInfo != nil && containerInfo.Config != nil {
		workingDir = containerInfo.Config.WorkingDir
	}

	// An empty working directory means the container's root.
	docker.CertPath = path.Join("/", workingDir, docker.CertPath)

	return docker
}
