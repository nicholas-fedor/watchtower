package ephemeral

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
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
	"github.com/nicholas-fedor/watchtower/internal/container/provenance"
	"github.com/nicholas-fedor/watchtower/internal/container/recreate"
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
	// created from, or the image's ID for a Git build.
	OrchestratorNewImageEnv = "WT_ORCHESTRATOR_NEW_IMAGE"
	// OrchestratorNewImageNameEnv holds the replacement's image name, which
	// later updates follow.
	OrchestratorNewImageNameEnv = "WT_ORCHESTRATOR_NEW_IMAGE_NAME"
	// OrchestratorNewImageIDEnv holds the ID of the exact image the replacement
	// must run, empty when it runs the one its image reference refers to.
	OrchestratorNewImageIDEnv = "WT_ORCHESTRATOR_NEW_IMAGE_ID"
	// OrchestratorGitCommitEnv holds the commit for the replacement's Git
	// labels, empty when it gets none.
	OrchestratorGitCommitEnv = "WT_ORCHESTRATOR_GIT_COMMIT"
	// OrchestratorGitTagEnv holds the Git tag of that commit, empty when it has
	// none.
	OrchestratorGitTagEnv = "WT_ORCHESTRATOR_GIT_TAG"
	// OrchestratorOriginalNameEnv holds the name the replacement takes over.
	OrchestratorOriginalNameEnv = "WT_ORCHESTRATOR_ORIGINAL_NAME"
	// OrchestratorContainerChainEnv holds the container chain label. Only an
	// orchestrator from v1.26.0 or older reads it.
	OrchestratorContainerChainEnv = "WT_ORCHESTRATOR_CONTAINER_CHAIN"
	// OrchestratorCleanupEnv holds whether the old image is removed after the
	// handoff.
	OrchestratorCleanupEnv = "WT_ORCHESTRATOR_CLEANUP"
	// OrchestratorNetworkContainerEnv holds the name or ID of the container
	// whose network namespace the old container joins, empty when it has a
	// network of its own.
	OrchestratorNetworkContainerEnv = "WT_ORCHESTRATOR_NETWORK_CONTAINER"
)

// Bounds that tell an orchestrator at work from one left behind.
const (
	// startAllowance is how long after its creation an orchestrator that isn't
	// running may still be about to start. A self-update creates and starts its
	// orchestrator within a minute.
	startAllowance = 10 * time.Minute

	// baseTimeLimit is the time an orchestrator gets for everything except
	// waiting for a container to exit. The time limits of those steps add up to
	// less, also when the self-update fails and the old container comes back.
	baseTimeLimit = 20 * time.Minute

	// maxStops is the most containers one orchestrator stops. It stops the old
	// container, and also the replacement when that one fails.
	maxStops = 2
)

// Errors for ephemeral orchestrator operations.
var (
	// errEphemeralCreateFailed indicates a failure to create the ephemeral orchestrator container.
	errEphemeralCreateFailed = errors.New("failed to create ephemeral orchestrator container")
	// errEphemeralStartFailed indicates a failure to start the ephemeral orchestrator container.
	errEphemeralStartFailed = errors.New("failed to start ephemeral orchestrator container")
	// errEphemeralInspectFailed indicates a failure to inspect the created ephemeral orchestrator container.
	errEphemeralInspectFailed = errors.New("failed to inspect ephemeral orchestrator container")
	// errEphemeralNetworkFailed indicates a failure to connect the ephemeral orchestrator container to a network.
	errEphemeralNetworkFailed = errors.New("failed to connect ephemeral orchestrator container to network")
)

// Settings holds the old instance's settings that the orchestrator process
// reads.
type Settings struct {
	// Docker is the old instance's connection to the Docker daemon.
	Docker dockerConfig.Docker
	// Env holds the old instance's other resolved settings as the environment
	// variables the orchestrator's settings read.
	Env []string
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
// a self-update, and removes it again when it cannot join the source
// container's networks or start.
//
// The orchestrator's name comes from the source container's ID, so an
// orchestrator already holding it was left behind by an earlier attempt for
// the same container. The new orchestrator replaces such a leftover unless it
// still runs within its time limit.
//
// Parameters:
//   - log: Logger for the self-update.
//   - ctx: Context for cancellation and timeout control.
//   - api: Docker API that creates, connects, starts, and removes the container.
//   - sourceContainer: Current Watchtower container being replaced.
//   - containerChain: Container chain label for lineage tracking.
//   - cleanup: When true, the orchestrator removes the old image after handoff.
//   - settings: The old instance's settings for the orchestrator process.
//
// Returns:
//   - container.ContainerID: ID of the ephemeral orchestrator container.
//   - error: Non-nil if creation, a network connection or start fails, nil on
//     success.
func CreateOrchestrator(
	log *zerolog.Logger,
	ctx context.Context,
	api dockerClient.APIClient,
	sourceContainer *container.Container,
	containerChain string,
	cleanup bool,
	settings Settings,
) (container.ContainerID, error) {
	clogVal := log.With().
		Str("source_container", sourceContainer.Name()).
		Str("source_id", sourceContainer.ID().ShortID()).
		Str("new_image", sourceContainer.ImageName()).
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

	config := buildOrchestratorConfig(sourceContainer, containerChain, cleanup, settings)

	hostConfig := buildOrchestratorHostConfig(binds, mounts, sourceContainer)

	name := container.OrchestratorName(sourceContainer.ID())

	clog.Debug().
		Str("orchestrator_name", name).
		Msg("Creating ephemeral orchestrator container")

	// Create the container without specifying a platform.
	createOptions := dockerClient.ContainerCreateOptions{
		Config:           config,
		HostConfig:       hostConfig,
		NetworkingConfig: buildOrchestratorNetworkingConfig(sourceContainer),
		Name:             name,
	}

	resp, err := api.ContainerCreate(ctx, createOptions)
	if cerrdefs.IsConflict(err) && removeLeftoverOrchestrator(clog, ctx, api, name) {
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

	err = connectNetworks(clog, ctx, api, orchestratorID, sourceContainer)
	if err != nil {
		clog.Debug().
			Err(err).
			Msg("Failed to connect ephemeral orchestrator container to its networks")
		removeOrchestrator(clog, ctx, api, orchestratorID)

		return "", err
	}

	_, err = api.ContainerStart(ctx, resp.ID, dockerClient.ContainerStartOptions{})
	if err != nil {
		clog.Debug().
			Err(err).
			Msg("Failed to start ephemeral orchestrator container")
		removeOrchestrator(clog, ctx, api, orchestratorID)

		return "", fmt.Errorf("%w: %w", errEphemeralStartFailed, err)
	}

	return orchestratorID, nil
}

// IsOrphaned reports whether a container is an orchestrator that an interrupted
// self-update left behind.
//
// Parameters:
//   - candidate: The container to check.
//
// Returns:
//   - bool: True for an orchestrator that runs past its time limit, or that
//     isn't running 10 minutes after its creation. False when its creation time
//     is unreadable.
func IsOrphaned(candidate *container.Container) bool {
	created, ok := candidate.CreatedAt()
	if !ok || !candidate.IsEphemeralOrchestrator() {
		return false
	}

	if candidate.IsRunning() {
		return !isHandingOff(candidate)
	}

	return time.Since(created) >= startAllowance
}

// IsReplacing reports whether a container is an orchestrator that may still be
// replacing the source container.
//
// Parameters:
//   - candidate: The container to check.
//   - sourceID: ID of the Watchtower container that started the orchestrator.
//
// Returns:
//   - bool: True while the orchestrator runs within its time limit.
func IsReplacing(candidate *container.Container, sourceID container.ContainerID) bool {
	return isHandingOff(candidate) && candidate.Name() == container.OrchestratorName(sourceID)
}

// isHandingOff reports whether a container is an orchestrator that may still be
// replacing a Watchtower container.
//
// An orchestrator that still runs after its time limit counts as stuck, such as
// a paused one. One without a recorded limit gets 20 minutes.
//
// Parameters:
//   - candidate: The container to check.
//
// Returns:
//   - bool: True while the orchestrator runs within its time limit, or when it
//     runs and its creation time is unreadable.
func isHandingOff(candidate *container.Container) bool {
	if !candidate.IsEphemeralOrchestrator() || !candidate.IsRunning() {
		return false
	}

	created, ok := candidate.CreatedAt()

	return !ok || time.Since(created) < recordedTimeLimit(candidate)
}

// timeLimit returns how long an orchestrator that replaces the source container
// can work.
//
// The limit is 20 minutes plus the source container's stop timeout for each of
// the two containers it may stop, since the replacement copies that timeout. It
// saturates at the longest duration rather than overflowing.
//
// Parameters:
//   - sourceContainer: The Watchtower container to replace.
//
// Returns:
//   - time.Duration: The time limit, counted from the orchestrator's creation.
func timeLimit(sourceContainer *container.Container) time.Duration {
	// The base covers the 30 seconds that a stop waits when the container
	// doesn't have its own stop timeout.
	stop := min(sourceContainer.StopTimeout(0), (math.MaxInt64-baseTimeLimit)/maxStops)

	return baseTimeLimit + maxStops*stop
}

// recordedTimeLimit returns the time limit an orchestrator got at its creation.
//
// Parameters:
//   - orchestrator: The orchestrator.
//
// Returns:
//   - time.Duration: The time limit from its label, or 20 minutes when the label
//     is missing or unreadable.
func recordedTimeLimit(orchestrator *container.Container) time.Duration {
	info := orchestrator.ContainerInfo()
	if info == nil || info.Config == nil {
		return baseTimeLimit
	}

	limit, err := time.ParseDuration(info.Config.Labels[labels.EphemeralOrchestratorTimeLimit])
	if err != nil {
		return baseTimeLimit
	}

	return limit
}

// removeLeftoverOrchestrator removes the container holding the name a new
// orchestrator needs when an earlier self-update left that container behind.
//
// It keeps an orchestrator that runs within its time limit, which may still be
// handing off, and a container without the orchestrator label. A holder that is
// already gone leaves the name free. An orchestrator that isn't running goes
// at any age, since the source container starts one orchestrator at a time.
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

	if isHandingOff(leftover) {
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

// removeOrchestrator removes a created orchestrator that has not started.
//
// The removal ignores the caller's cancellation, so it still runs when the
// context ends, and it logs a failed removal as a warning.
//
// Parameters:
//   - clog: Logger for the self-update.
//   - ctx: Context whose values the removal keeps.
//   - api: Docker API that removes the container.
//   - orchestratorID: ID of the created orchestrator.
func removeOrchestrator(
	clog *zerolog.Logger,
	ctx context.Context,
	api dockerClient.APIClient,
	orchestratorID container.ContainerID,
) {
	err := recreate.RemoveCreated(ctx, api, orchestratorID)
	if err != nil {
		clog.Warn().
			Err(err).
			Str("orchestrator_id", orchestratorID.ShortID()).
			Msg(logging.OrchestratorCleanupFailed)
	}
}

// buildOrchestratorConfig builds the Docker container configuration for the
// ephemeral orchestrator.
//
// The configuration:
//   - Uses the new Watchtower image (no separate image pull needed), by its ID
//     when the replacement must run an exact image
//   - Runs with --self-update-orchestrator flag
//   - Passes the values of the handoff via environment
//   - Passes the old instance's settings for the orchestrator's client, including
//     its Docker connection, and its logging settings
//   - Sets the orchestrator label for identification, and a label with the time
//     limit after which other instances treat the orchestrator as left behind
//   - Sets no scope label. The Watchtower label still comes from the image, so
//     the orchestrator label is what tells it apart from Watchtower instances
//
// Parameters:
//   - sourceContainer: Current Watchtower container.
//   - containerChain: Container chain label for lineage tracking.
//   - cleanup: When true, the orchestrator removes the old image after handoff.
//   - settings: The old instance's settings for the orchestrator process.
//
// Returns:
//   - *dockerContainer.Config: The container configuration.
func buildOrchestratorConfig(
	sourceContainer *container.Container,
	containerChain string,
	cleanup bool,
	settings Settings,
) *dockerContainer.Config {
	imageID := string(sourceContainer.ReplacementImage())
	commit, tag := provenance.LastStamp(sourceContainer)

	// The image name of a Git build can refer to another build, even with a commit
	// tag, since builds of one commit from different Dockerfiles share it. An
	// orchestrator from v1.26.0 or older doesn't read the separate image ID, so it
	// gets the ID here instead of the name. A registry image keeps its name, which
	// that orchestrator's later updates follow.
	newImage := sourceContainer.ImageName()
	if imageID != "" && commit != "" {
		newImage = imageID
	}

	env := slices.Concat([]string{
		fmt.Sprintf("%s=%s", OrchestratorOldIDEnv, sourceContainer.ID()),
		fmt.Sprintf("%s=%s", OrchestratorNewImageEnv, newImage),
		fmt.Sprintf("%s=%s", OrchestratorNewImageNameEnv, sourceContainer.ImageName()),
		fmt.Sprintf("%s=%s", OrchestratorNewImageIDEnv, imageID),
		fmt.Sprintf("%s=%s", OrchestratorGitCommitEnv, commit),
		fmt.Sprintf("%s=%s", OrchestratorGitTagEnv, tag),
		fmt.Sprintf("%s=%s", OrchestratorOriginalNameEnv, sourceContainer.Name()),
		fmt.Sprintf("%s=%s", OrchestratorContainerChainEnv, containerChain),
		fmt.Sprintf("%s=%t", OrchestratorCleanupEnv, cleanup),
		fmt.Sprintf("%s=%s", OrchestratorNetworkContainerEnv, sourceContainer.NetworkContainer()),
	}, settings.environment())

	return &dockerContainer.Config{
		Image: cmp.Or(imageID, sourceContainer.ImageName()),
		Cmd:   []string{"--self-update-orchestrator"},
		Env:   env,
		Labels: map[string]string{
			// The image adds the Watchtower label, and this one tells the
			// orchestrator apart from Watchtower instances.
			labels.EphemeralOrchestrator:          "true",
			labels.EphemeralOrchestratorTimeLimit: timeLimit(sourceContainer).String(),
		},
	}
}

// environment returns the settings as environment variables for the
// orchestrator.
//
// Returns:
//   - []string: The variables in KEY=value form. The list skips empty Docker
//     settings, which the orchestrator's defaults cover.
func (s Settings) environment() []string {
	env := slices.Clone(s.Env)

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
//   - The source container's network mode, extra hosts, DNS settings, security
//     options, and user namespace mode, which decide how the orchestrator
//     connects to the Docker daemon
//   - The source container's log driver, which sends the orchestrator's output
//     where the old instance's output goes. A driver that stores logs outside
//     the container, such as `journald` or `syslog`, keeps them after
//     AutoRemove deletes the container
//   - The source container's mounts of the Docker socket and certificates, in
//     the form the source container declares them
//   - No port bindings to avoid conflicts
//   - No restart policy (one-shot container)
//
// Parameters:
//   - binds: Bind strings of the Docker socket or TLS certificates.
//   - mounts: Mount specifications of the Docker socket or TLS certificates.
//   - sourceContainer: Source container whose settings the orchestrator
//     inherits.
//
// Returns:
//   - *dockerContainer.HostConfig: The host configuration.
func buildOrchestratorHostConfig(
	binds []string,
	mounts []dockerMount.Mount,
	sourceContainer *container.Container,
) *dockerContainer.HostConfig {
	// Port bindings would conflict with the new Watchtower container. The
	// orchestrator runs once, so it has no restart policy either.
	hostConfig := &dockerContainer.HostConfig{
		AutoRemove: true,
		Binds:      binds,
		Mounts:     mounts,
	}

	containerInfo := sourceContainer.ContainerInfo()
	if containerInfo == nil || containerInfo.HostConfig == nil {
		return hostConfig
	}

	source := containerInfo.HostConfig
	hostConfig.LogConfig = source.LogConfig

	// With these settings the orchestrator resolves and connects to the
	// daemon's host as the source container does. They also let it open a
	// socket that SELinux labels or a remapped user namespace would otherwise
	// deny.
	hostConfig.NetworkMode = source.NetworkMode
	hostConfig.ExtraHosts = source.ExtraHosts
	hostConfig.DNS = source.DNS
	hostConfig.DNSSearch = source.DNSSearch
	hostConfig.DNSOptions = source.DNSOptions
	hostConfig.SecurityOpt = source.SecurityOpt
	hostConfig.UsernsMode = source.UsernsMode

	return hostConfig
}

// buildOrchestratorNetworkingConfig builds the networking configuration for
// creating the ephemeral orchestrator.
//
// It gives the orchestrator an endpoint on the network in the source
// container's network mode when the source container's endpoint there has
// settings the orchestrator keeps.
//
// Parameters:
//   - sourceContainer: Source container whose network mode the orchestrator
//     inherits.
//
// Returns:
//   - *dockerNetwork.NetworkingConfig: The networking configuration.
func buildOrchestratorNetworkingConfig(sourceContainer *container.Container) *dockerNetwork.NetworkingConfig {
	config := &dockerNetwork.NetworkingConfig{}

	containerInfo := sourceContainer.ContainerInfo()
	if containerInfo == nil || containerInfo.HostConfig == nil {
		return config
	}

	// Docker API versions before 1.44 accept one endpoint at create, for the
	// network in the network mode. Because Docker and Podman give a default
	// network other names, a network gets the endpoint when the source
	// container reports it under the network mode's own name. A network given
	// by ID stays an ID in the network mode, which matches the network's ID.
	mode := string(containerInfo.HostConfig.NetworkMode)
	networks := sourceContainer.Networks()

	source, ok := networks[mode]
	if !ok {
		for _, endpoint := range networks {
			if endpoint != nil && endpoint.NetworkID == mode {
				source = endpoint

				break
			}
		}
	}

	if endpoint := orchestratorEndpoint(source); endpoint != nil {
		config.EndpointsConfig = map[string]*dockerNetwork.EndpointSettings{mode: endpoint}
	}

	return config
}

// orchestratorEndpoint returns the endpoint settings the orchestrator gets on a
// network the source container joins.
//
// It keeps the gateway priority, which decides the network that provides the
// orchestrator's default route as it does for the source container. Docker
// API versions before 1.48 ignore it.
//
// Parameters:
//   - source: The source container's endpoint on the network.
//
// Returns:
//   - *dockerNetwork.EndpointSettings: The settings, nil when the source
//     endpoint has none to keep.
func orchestratorEndpoint(source *dockerNetwork.EndpointSettings) *dockerNetwork.EndpointSettings {
	if source == nil || source.GwPriority == 0 {
		return nil
	}

	return &dockerNetwork.EndpointSettings{GwPriority: source.GwPriority}
}

// connectNetworks connects a created orchestrator to each of the source
// container's networks that the create left out.
//
// The orchestrator joins each network with the source container's gateway
// priority but without its addresses or aliases, which the running source
// container still holds.
//
// Parameters:
//   - clog: Logger for the self-update.
//   - ctx: Context for cancellation and timeout control.
//   - api: Docker API that inspects and connects the orchestrator.
//   - orchestratorID: ID of the created orchestrator.
//   - sourceContainer: Source container whose networks the orchestrator joins.
//
// Returns:
//   - error: Non-nil when the inspect of the orchestrator or a network
//     connection fails.
func connectNetworks(
	clog *zerolog.Logger,
	ctx context.Context,
	api dockerClient.APIClient,
	orchestratorID container.ContainerID,
	sourceContainer *container.Container,
) error {
	networks := sourceContainer.Networks()
	if len(networks) == 0 {
		return nil
	}

	// Docker API versions before 1.44 accept one network at create, the one
	// the network mode names. Because Docker and Podman name that network
	// differently, the orchestrator's inspect data tells which networks it
	// already joined.
	created, err := api.ContainerInspect(ctx, string(orchestratorID), dockerClient.ContainerInspectOptions{})
	if err != nil {
		return fmt.Errorf("%w: %w", errEphemeralInspectFailed, err)
	}

	var joined map[string]*dockerNetwork.EndpointSettings
	if created.Container.NetworkSettings != nil {
		joined = created.Container.NetworkSettings.Networks
	}

	for _, name := range slices.Sorted(maps.Keys(networks)) {
		if _, ok := joined[name]; ok {
			continue
		}

		_, err := api.NetworkConnect(ctx, name, dockerClient.NetworkConnectOptions{
			Container:      string(orchestratorID),
			EndpointConfig: orchestratorEndpoint(networks[name]),
		})
		if err != nil {
			return fmt.Errorf("%w %s: %w", errEphemeralNetworkFailed, name, err)
		}

		clog.Debug().Str("network", name).Msg("Connected ephemeral orchestrator to network")
	}

	return nil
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
