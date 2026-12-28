package container

import (
	"cmp"
	"errors"
	"maps"
	"slices"
	"strconv"
	"strings"

	dockerContainer "github.com/moby/moby/api/types/container"
	dockerNetwork "github.com/moby/moby/api/types/network"

	"github.com/nicholas-fedor/watchtower/internal/container/labels"
)

// podmanSignals maps signal names to the numbers that Podman reports. They are
// Linux's numbers, whichever platform Watchtower runs on.
//
//nolint:mnd // The key says what each number is.
var podmanSignals = map[string]int{
	"HUP":    1,
	"INT":    2,
	"QUIT":   3,
	"ILL":    4,
	"TRAP":   5,
	"ABRT":   6,
	"IOT":    6,
	"BUS":    7,
	"FPE":    8,
	"KILL":   9,
	"USR1":   10,
	"SEGV":   11,
	"USR2":   12,
	"PIPE":   13,
	"ALRM":   14,
	"TERM":   15,
	"STKFLT": 16,
	"CHLD":   17,
	"CLD":    17,
	"CONT":   18,
	"STOP":   19,
	"TSTP":   20,
	"TTIN":   21,
	"TTOU":   22,
	"URG":    23,
	"XCPU":   24,
	"XFSZ":   25,
	"VTALRM": 26,
	"PROF":   27,
	"WINCH":  28,
	"IO":     29,
	"POLL":   29,
	"PWR":    30,
	"SYS":    31,
	"RTMIN":  34,
	"RTMAX":  64,
}

// Errors for building a container's create configuration.
var (
	// errNoImageInfo indicates the container lacks image metadata required for recreation.
	errNoImageInfo = errors.New("no image info available")
	// errNoContainerInfo indicates the container lacks metadata required for recreation.
	errNoContainerInfo = errors.New("no container info available")
	// errInvalidConfig indicates the container's configuration is invalid for recreation.
	errInvalidConfig = errors.New("invalid container configuration")
)

// GetCreateConfig generates a container configuration for recreation.
//
// It isolates runtime overrides from image defaults and sets the image name.
// The labels map belongs to the caller, which may change it.
//
// Parameters:
//   - isPodman: Whether the runtime is Podman.
//
// Returns:
//   - *dockerContainer.Config: Configuration for container creation.
func (c *Container) GetCreateConfig(isPodman bool) *dockerContainer.Config {
	c.mu.RLock()
	defer c.mu.RUnlock()

	clogVal := c.Logger().With().
		Str("container", c.Name()).
		Logger()
	clog := &clogVal

	if c.containerInfo == nil {
		clog.Warn().Msg("No container info available, returning minimal config")

		return &dockerContainer.Config{Image: c.imageNameLocked()}
	}

	config := *c.containerInfo.Config
	hostConfig := c.containerInfo.HostConfig

	if hostConfig != nil {
		if hostConfig.NetworkMode.IsContainer() {
			config.Hostname = "" // Clear hostname for container network mode.
		}

		// A hostname is rejected for a UTS namespace the container shares.
		// Docker shares only the host's namespace. Podman also shares another
		// container's namespace or one given by path. Only a private namespace
		// keeps the hostname. Docker reports a private namespace as an empty
		// mode. Podman reports it as "private".
		if hostConfig.UTSMode != "" && hostConfig.UTSMode != "private" {
			config.Hostname = ""
		}
	}

	// Handle missing image info, including a nil image Config. The containerd
	// image store can return image inspect with Config unset.
	if c.imageInfo == nil || c.imageInfo.Config == nil {
		clog.Warn().Msg("No image config available, using container config as-is")

		config.Image = c.imageNameLocked()
		// The labels are shared with the container's inspect data.
		config.Labels = maps.Clone(config.Labels)

		// An image name can refer to another image by now, and a value from the
		// old image would then count as the new container's own. An image ID
		// keeps the image, so the value can still be checked once the image's
		// labels are known.
		if config.Image != c.containerInfo.Image {
			delete(config.Labels, labels.KeptVolumes)
			delete(config.Labels, labels.ZodiacOriginalImage)
		}

		return &config
	}

	// Compare with image config to clear defaults.
	imageConfig := c.imageInfo.Config
	if config.WorkingDir == imageConfig.WorkingDir {
		config.WorkingDir = ""
	}

	if config.User == imageConfig.User {
		config.User = ""
	}

	if slices.Equal(config.Entrypoint, imageConfig.Entrypoint) {
		config.Entrypoint = nil
		if slices.Equal(config.Cmd, imageConfig.Cmd) {
			config.Cmd = nil
		}
	}

	// On Windows, Docker sets this again when the new image has it.
	if config.ArgsEscaped == imageConfig.ArgsEscaped { //nolint:staticcheck // Docker still copies the deprecated field.
		config.ArgsEscaped = false
	}

	// Subtract image defaults from config.
	config.Healthcheck = healthcheckSubtract(config.Healthcheck, imageConfig.Healthcheck)
	config.StopSignal = stopSignalSubtract(config.StopSignal, imageConfig.StopSignal, isPodman)
	config.Env = sliceSubtract(config.Env, imageConfig.Env)

	// Preserve the watchtower label if present, as it may be subtracted as an image default.
	watchtowerLabelValue, hasWatchtowerLabel := config.Labels[labels.Watchtower]

	config.Labels = stringMapSubtract(config.Labels, imageConfig.Labels)
	if hasWatchtowerLabel {
		if config.Labels == nil {
			config.Labels = make(map[string]string)
		}

		config.Labels[labels.Watchtower] = watchtowerLabelValue
	}

	config.Volumes = structMapSubtract(config.Volumes, imageConfig.Volumes)

	// Ensure ExposedPorts is initialized before removing image-exposed ports
	// and adding ports from host config bindings. Work on a copy, as the map
	// is shared with the container's inspect data.
	config.ExposedPorts = maps.Clone(config.ExposedPorts)
	if config.ExposedPorts == nil {
		config.ExposedPorts = dockerNetwork.PortSet{}
	}

	for port := range config.ExposedPorts {
		_, ok := imageConfig.ExposedPorts[port.String()]
		if ok {
			delete(config.ExposedPorts, port) // Remove ports exposed by image.
		}
	}

	for p := range hostConfig.PortBindings {
		config.ExposedPorts[p] = struct{}{} // Add ports from bindings.
	}

	config.Image = c.imageNameLocked()
	clog.Debug().
		Str("image", config.Image).
		Msg("Generated create config")

	return &config
}

// GetCreateHostConfig generates a host configuration for recreation.
//
// It adjusts link formats for Docker API compatibility and copies slices that
// must not alias inspect data. A container in the host IPC namespace or with
// IPC mode none gets no shm size, since it mounts no /dev/shm of its own.
//
// Returns:
//   - *dockerContainer.HostConfig: Host configuration for container creation.
func (c *Container) GetCreateHostConfig() *dockerContainer.HostConfig {
	info := c.ContainerInfo()

	clogVal := c.Logger().With().
		Str("container", c.Name()).
		Logger()
	clog := &clogVal

	if info == nil || info.HostConfig == nil {
		clog.Warn().Msg("No container host config available")

		return &dockerContainer.HostConfig{}
	}

	hostConfigCopy := *info.HostConfig
	hostConfig := &hostConfigCopy

	// Copy the devices so that defaulting their permissions leaves the inspect
	// data unchanged.
	if len(hostConfig.Devices) > 0 {
		devicesCopy := make([]dockerContainer.DeviceMapping, len(hostConfig.Devices))
		copy(devicesCopy, hostConfig.Devices)
		hostConfig.Devices = devicesCopy
	}

	if len(hostConfig.VolumesFrom) > 0 {
		// Copy VolumesFrom so the returned host config does not alias inspect.
		volumesFromCopy := slices.Clone(hostConfig.VolumesFrom)
		hostConfig.VolumesFrom = volumesFromCopy
	}

	// Recreation can rewrite binds and mounts to keep the anonymous volumes
	// of a container recreated because of another container.
	hostConfig.Binds = slices.Clone(hostConfig.Binds)
	hostConfig.Mounts = slices.Clone(hostConfig.Mounts)

	// Docker reads a legacy link at create as name:alias.
	links := c.legacyLinks()

	hostConfig.Links = make([]string, 0, len(links))
	for _, link := range links {
		hostConfig.Links = append(hostConfig.Links, link.name+":"+link.alias)
	}

	// Normalize device CgroupPermissions for Podman compatibility.
	//
	// Podman leaves CgroupPermissions empty in Docker API inspect responses.
	// Both Docker and Podman treat bare device specifications (without explicit
	// permissions) as "rwm". Defaulting here prevents "empty device mode"
	// errors when recreating containers.
	for i := range hostConfig.Devices {
		if hostConfig.Devices[i].CgroupPermissions == "" {
			hostConfig.Devices[i].CgroupPermissions = "rwm"
			clog.Debug().
				Str("device", hostConfig.Devices[i].PathOnHost).
				Msg("Defaulted empty device CgroupPermissions to 'rwm'")
		}
	}

	// Inspect reports a shm size for every IPC mode. Podman rejects one for
	// the host and none modes, and Docker has no /dev/shm of the container's
	// own to size in them, so the size is left out.
	if hostConfig.IpcMode.IsHost() || hostConfig.IpcMode.IsNone() {
		hostConfig.ShmSize = 0
	}

	return hostConfig
}

// VerifyConfiguration validates the container's metadata for recreation.
//
// A container rebound to a recreated container's network may lack image info,
// since it is recreated from its own config and the image ID its inspect
// reports.
//
// Returns:
//   - error: Non-nil if metadata is missing or invalid, nil on success.
func (c *Container) VerifyConfiguration() error {
	c.mu.Lock()
	defer c.mu.Unlock()

	// Check for nil image info.
	if c.imageInfo == nil && !c.Rebinding {
		c.Logger().Debug().
			Str("container", "<unknown>").
			Msg("No image info available")

		return errNoImageInfo
	}

	// Check for nil container info.
	if c.containerInfo == nil {
		c.Logger().Debug().
			Str("container", "<unknown>").
			Msg("No container info available")

		return errNoContainerInfo
	}

	clogVal := c.Logger().With().
		Str("container", c.Name()).
		Logger()
	clog := &clogVal
	// Validate config and host config presence.
	if c.containerInfo.Config == nil || c.containerInfo.HostConfig == nil {
		clog.Debug().Msg("Invalid container configuration")

		return errInvalidConfig
	}

	// Ensure ExposedPorts is initialized if PortBindings exist.
	initExposed := len(c.containerInfo.HostConfig.PortBindings) > 0 &&
		c.containerInfo.Config.ExposedPorts == nil

	// Find port bindings with empty port values.
	// Docker rejects ports with empty port numbers (e.g., "/tcp") with
	// "invalid port range: value is empty" during ContainerCreate.
	var emptyPorts []dockerNetwork.Port

	for port := range c.containerInfo.HostConfig.PortBindings {
		if port.Port() == "" {
			emptyPorts = append(emptyPorts, port)
		}
	}

	if initExposed || len(emptyPorts) > 0 {
		c.replaceInspectLocked(func(info *dockerContainer.InspectResponse) {
			exposed := maps.Clone(info.Config.ExposedPorts)
			if exposed == nil && initExposed {
				exposed = dockerNetwork.PortSet{}

				clog.Debug().Msg("Initialized ExposedPorts due to PortBindings")
			}

			bindings := maps.Clone(info.HostConfig.PortBindings)

			// Skip and remove completely empty port entries.
			for _, port := range emptyPorts {
				clog.Warn().Msg("Skipping empty port binding and exposed port")

				delete(bindings, port)
				delete(exposed, port)
			}

			info.Config.ExposedPorts = exposed
			info.HostConfig.PortBindings = bindings
		})
	}

	clog.Debug().Msg("Verified container configuration")

	return nil
}

// HasExposedPorts checks if the container has any host-bound port mappings.
//
// This is used to determine if a Watchtower container should skip self-updates,
// as host-bound ports cause port conflicts during the self-update process where
// the old container holds the port while the new container tries to bind it.
//
// Only actual host-to-container port bindings (HostConfig.PortBindings) are
// considered, not merely declared exposed ports (Config.ExposedPorts), since
// declared-but-unbound ports do not cause conflicts.
//
// Returns:
//   - bool: True if the container has host-bound port mappings, false otherwise.
func (c *Container) HasExposedPorts() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()

	if c.containerInfo == nil {
		return false
	}

	// Check if there are any port bindings (host-to-container port mappings).
	// Guard against nil HostConfig before inspecting PortBindings.
	if c.containerInfo.HostConfig != nil && len(c.containerInfo.HostConfig.PortBindings) > 0 {
		return true
	}

	return false
}

// RestartsAutomatically reports whether the container's restart policy can
// start it again after it stops, which every policy except "no" can.
//
// Without inspect data the policy is unknown, so it reports true.
//
// Returns:
//   - bool: True unless the container's restart policy is known to be "no".
func (c *Container) RestartsAutomatically() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()

	if c.containerInfo == nil || c.containerInfo.HostConfig == nil {
		return true
	}

	return !c.containerInfo.HostConfig.RestartPolicy.IsNone()
}

// RestartPolicy returns the restart policy the container had when it was
// inspected.
//
// Returns:
//   - dockerContainer.RestartPolicy: The policy, or the zero value without
//     inspect data.
func (c *Container) RestartPolicy() dockerContainer.RestartPolicy {
	c.mu.RLock()
	defer c.mu.RUnlock()

	if c.containerInfo == nil || c.containerInfo.HostConfig == nil {
		return dockerContainer.RestartPolicy{}
	}

	return c.containerInfo.HostConfig.RestartPolicy
}

// healthcheckSubtract returns a container's health check without the settings
// that match its image's.
//
// Parameters:
//   - healthcheck: The container's health check, or nil.
//   - imageHealthcheck: The image's health check, or nil.
//
// Returns:
//   - *dockerContainer.HealthConfig: A copy with the remaining settings, or
//     healthcheck itself when either is nil.
func healthcheckSubtract(healthcheck, imageHealthcheck *dockerContainer.HealthConfig) *dockerContainer.HealthConfig {
	if healthcheck == nil || imageHealthcheck == nil {
		return healthcheck
	}

	result := *healthcheck

	if slices.Equal(result.Test, imageHealthcheck.Test) {
		result.Test = nil
	}

	if result.Interval == imageHealthcheck.Interval {
		result.Interval = 0
	}

	if result.Timeout == imageHealthcheck.Timeout {
		result.Timeout = 0
	}

	if result.StartPeriod == imageHealthcheck.StartPeriod {
		result.StartPeriod = 0
	}

	if result.StartInterval == imageHealthcheck.StartInterval {
		result.StartInterval = 0
	}

	if result.Retries == imageHealthcheck.Retries {
		result.Retries = 0
	}

	return &result
}

// stopSignalSubtract returns a container's stop signal, or an empty string when
// the container has its image's signal.
//
// Parameters:
//   - stopSignal: The container's stop signal.
//   - imageSignal: The image's stop signal, empty when the image sets none.
//   - isPodman: Whether the runtime is Podman.
//
// Returns:
//   - string: The container's own stop signal, or an empty string.
func stopSignalSubtract(stopSignal, imageSignal string, isPodman bool) string {
	if stopSignal == imageSignal {
		return ""
	}

	// Docker reports the exact text that the user or the image set, so any
	// other text is the user's own signal.
	if !isPodman {
		return stopSignal
	}

	// Podman reports a container's signal as a number and an image's signal as
	// the image states it. When the image sets none, it reports the number of
	// SIGTERM both for a user's own SIGTERM and for no signal at all.
	imageNumber, ok := podmanSignalNumber(cmp.Or(imageSignal, defaultStopSignal))
	if ok && stopSignal == strconv.Itoa(imageNumber) {
		return ""
	}

	return stopSignal
}

// podmanSignalNumber returns the number that Podman reports for a signal name,
// such as SIGQUIT, quit or SIGRTMIN+3.
//
// Parameters:
//   - name: The signal's name, in any case and with or without the SIG prefix.
//
// Returns:
//   - int: The signal's number.
//   - bool: Whether the name is known.
func podmanSignalNumber(name string) (int, bool) {
	name, offset := strings.TrimPrefix(strings.ToUpper(name), "SIG"), "0"

	// Only the names of realtime signals have an offset.
	if i := strings.IndexAny(name, "+-"); i >= 0 {
		name, offset = name[:i], name[i:]
	}

	number, ok := podmanSignals[name]
	distance, err := strconv.Atoi(offset)

	return number + distance, ok && err == nil
}

// sliceSubtract returns elements in the first slice that are not in the second slice.
//
// Parameters:
//   - slice: Source slice.
//   - subtractFrom: Slice containing elements to exclude.
//
// Returns:
//   - []string: Slice containing elements unique to the source slice.
func sliceSubtract(slice, subtractFrom []string) []string {
	result := []string{}

	for _, element1 := range slice {
		found := slices.Contains(subtractFrom, element1)

		if !found {
			result = append(result, element1)
		}
	}

	return result
}

// stringMapSubtract removes matching key-value pairs.
//
// Parameters:
//   - map1: Source map.
//   - map2: Map to subtract.
//
// Returns:
//   - map[string]string: New map with unique or differing entries.
func stringMapSubtract(map1, map2 map[string]string) map[string]string {
	result := map[string]string{}

	for key1, value1 := range map1 {
		if value2, ok := map2[key1]; ok {
			if value2 != value1 {
				result[key1] = value1
			}
		} else {
			result[key1] = value1
		}
	}

	return result
}

// structMapSubtract removes matching keys.
//
// Parameters:
//   - map1: Source map.
//   - map2: Map to subtract.
//
// Returns:
//   - map[string]struct{}: New map with unique keys.
func structMapSubtract(map1, map2 map[string]struct{}) map[string]struct{} {
	result := map[string]struct{}{}

	for key1, value1 := range map1 {
		if _, ok := map2[key1]; !ok {
			result[key1] = value1
		}
	}

	return result
}
