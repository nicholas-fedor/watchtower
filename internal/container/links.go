package container

import (
	"path"
	"slices"
	"strings"

	dockerContainer "github.com/moby/moby/api/types/container"
	dockerNetwork "github.com/moby/moby/api/types/network"

	composeLabels "github.com/nicholas-fedor/watchtower/internal/compose/labels"
	"github.com/nicholas-fedor/watchtower/internal/container/labels"
)

// legacyLink is a legacy link from a container's host config.
type legacyLink struct {
	// name is the linked container's name or ID, without a leading slash.
	name string
	// alias is the name the linking container knows the linked one by.
	alias string
}

// StartBindings holds the settings that a replacement of a container needs to
// use the same other containers.
type StartBindings struct {
	// networkMode is the network mode, such as container:vpn.
	networkMode dockerContainer.NetworkMode
	// links are the legacy links in Docker's /name:/container/alias form.
	links []string
	// volumesFrom lists the containers whose volumes the container mounts, such
	// as vpn:ro.
	volumesFrom []string
	// volumesFromDestinations are the mount destinations of those volumes.
	volumesFromDestinations []string
}

// LabelLinks returns the dependencies that the container's labels list.
//
// The Watchtower depends-on label takes precedence. Without it, Watchtower
// reads the Compose depends_on label if the caller asks for it, and prefixes
// its service names with the container's Compose project. LabelLinks
// leaves out an entry that matches the container's own name and reports it in
// the second result.
//
// Parameters:
//   - useComposeDependsOn: Whether to read the Compose depends_on label.
//
// Returns:
//   - []string: The label's entries, without the container's own name.
//   - bool: True when the label listed the container's own name.
func (c *Container) LabelLinks(useComposeDependsOn bool) ([]string, bool) {
	links := GetLinksFromWatchtowerLabel(c)
	if links == nil && useComposeDependsOn {
		links = getLinksFromComposeLabel(c)
	}

	return filterSelfReferences(links, c.Name())
}

// NetworkContainer returns the container whose network namespace c joins.
//
// It is the name or ID the network mode names, such as vpn for
// --network container:vpn, without a leading slash. Inspecting a container
// replaces the ID Docker stores with the name, when that container still
// exists.
//
// Returns:
//   - string: The container's name or ID, empty when c has a network of its
//     own.
func (c *Container) NetworkContainer() string {
	info := c.ContainerInfo()
	if info == nil || info.HostConfig == nil || !info.HostConfig.NetworkMode.IsContainer() {
		return ""
	}

	return NormalizeContainerName(info.HostConfig.NetworkMode.ConnectedContainer())
}

// IPCAndPIDContainers returns the names or IDs of the containers that this
// container shares an IPC or PID namespace with because it joined theirs.
//
// Returns:
//   - []string: The names or IDs without a leading slash, first the one for the
//     IPC namespace. A container that provides both is listed twice.
func (c *Container) IPCAndPIDContainers() []string {
	info := c.ContainerInfo()
	if info == nil || info.HostConfig == nil {
		return nil
	}

	var joined []string

	for _, name := range []string{info.HostConfig.IpcMode.Container(), info.HostConfig.PidMode.Container()} {
		if name != "" {
			joined = append(joined, NormalizeContainerName(name))
		}
	}

	return joined
}

// Networks returns the networks the container joins, keyed by network name.
//
// A container in another container's network namespace has none of its own,
// although Podman reports the other container's networks for it.
//
// Returns:
//   - map[string]*dockerNetwork.EndpointSettings: The container's endpoint
//     on each network, nil when it has none or its inspect data has no
//     network settings.
func (c *Container) Networks() map[string]*dockerNetwork.EndpointSettings {
	info := c.ContainerInfo()
	if info == nil || info.NetworkSettings == nil || c.NetworkContainer() != "" {
		return nil
	}

	return info.NetworkSettings.Networks
}

// ResolvConfPath returns the host path of the resolv.conf that the container
// mounts.
//
// Returns:
//   - string: The host path, or an empty string when the inspect data has
//     none.
func (c *Container) ResolvConfPath() string {
	info := c.ContainerInfo()
	if info == nil {
		return ""
	}

	return info.ResolvConfPath
}

// SetNetworkContainer sets the container whose network namespace the
// replacement of c joins.
//
// A scan that cannot inspect the network container leaves its ID in the
// network mode. Docker cannot resolve that ID once the network container is
// recreated, so its name is set instead. SetNetworkContainer does nothing when
// c has a network of its own.
//
// Parameters:
//   - name: The network container's name, without a leading slash.
func (c *Container) SetNetworkContainer(name string) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.containerInfo == nil || c.containerInfo.HostConfig == nil ||
		!c.containerInfo.HostConfig.NetworkMode.IsContainer() {
		return
	}

	c.replaceInspectLocked(func(info *dockerContainer.InspectResponse) {
		info.HostConfig.NetworkMode = dockerContainer.NetworkMode("container:" + name)
	})
}

// StartBindings returns the settings that bind the container to the other
// containers it uses.
//
// Returns:
//   - StartBindings: The bindings, empty without a host config.
func (c *Container) StartBindings() StartBindings {
	info := c.ContainerInfo()
	if info == nil || info.HostConfig == nil {
		return StartBindings{}
	}

	return StartBindings{
		networkMode:             info.HostConfig.NetworkMode,
		links:                   slices.Clone(info.HostConfig.Links),
		volumesFrom:             slices.Clone(info.HostConfig.VolumesFrom),
		volumesFromDestinations: slices.Clone(c.VolumesFromDestinations()),
	}
}

// SetStartBindings gives the replacement of the container the bindings from an
// earlier inspection.
//
// After the removal of a container that this one uses, the network mode and
// volumes-from refer to that container by its ID. A legacy link has the last
// name of the removed container. The earlier inspection still has the original
// name.
//
// Parameters:
//   - bindings: The bindings from before the removal.
func (c *Container) SetStartBindings(bindings StartBindings) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.containerInfo == nil || c.containerInfo.HostConfig == nil {
		return
	}

	c.replaceInspectLocked(func(info *dockerContainer.InspectResponse) {
		info.HostConfig.NetworkMode = bindings.networkMode
		info.HostConfig.Links = slices.Clone(bindings.links)
		info.HostConfig.VolumesFrom = slices.Clone(bindings.volumesFrom)
	})
	c.volumesFromDestinations = slices.Clone(bindings.volumesFromDestinations)
}

// JoinsNetworkOf reports whether c joins the network namespace of other.
//
// Parameters:
//   - other: The container whose network namespace c may join.
//
// Returns:
//   - bool: True when c's network mode names other by name or ID.
func (c *Container) JoinsNetworkOf(other *Container) bool {
	networkContainer := c.NetworkContainer()

	return networkContainer != "" && other.isNamed(networkContainer)
}

// JoinsIPCOrPIDOf reports whether the container joins the IPC or PID namespace
// of the other container.
//
// Parameters:
//   - other: The container whose namespaces this one may join.
//
// Returns:
//   - bool: True when the IPC or PID mode has the name or ID of the other
//     container.
func (c *Container) JoinsIPCOrPIDOf(other *Container) bool {
	return slices.ContainsFunc(c.IPCAndPIDContainers(), other.isNamed)
}

// NeedsRunning reports whether the container can't start without the other
// container running.
//
// Each time the container starts, Docker looks up the container whose network
// it joins and the containers its legacy links name. A rename of the other
// container doesn't break either binding.
//
// Parameters:
//   - other: The container this one may need.
//
// Returns:
//   - bool: True when the container joins the other container's network
//     namespace or has a legacy link to it.
func (c *Container) NeedsRunning(other *Container) bool {
	return slices.ContainsFunc(startReferences(c), other.isNamed)
}

// NeedsOthersRunning reports whether the container can't start without some
// other container running.
//
// Returns:
//   - bool: True when the container joins another container's network
//     namespace or has a legacy link.
func (c *Container) NeedsOthersRunning() bool {
	return len(startReferences(c)) > 0
}

// CanStartWith reports whether every container that this one needs to start is
// among the containers passed in and runs. A container that keeps restarting
// doesn't count as running.
//
// Parameters:
//   - others: The containers to look in.
//   - starting: Containers that count as running whatever their state, because
//     they start before this one.
//
// Returns:
//   - bool: True when the network container and all legacy link targets run.
func (c *Container) CanStartWith(others []*Container, starting ...*Container) bool {
	return !slices.ContainsFunc(startReferences(c), func(reference string) bool {
		return !slices.ContainsFunc(starting, func(other *Container) bool { return other.isNamed(reference) }) &&
			!slices.ContainsFunc(others, func(other *Container) bool {
				return other.isNamed(reference) && other.IsRunning() && !other.IsRestarting()
			})
	})
}

// CreateConfigTargets returns the containers of others that c's host config
// names.
//
// Docker resolves the network container, legacy links and volumes-from of a
// new container when it creates it. A container created from c's config
// before one of these targets is recreated stays bound to the removed
// container, while creating it when a target is removed fails.
//
// Docker looks a reference up by full ID before it tries names, so a
// reference that is the full ID of a container of others names that container
// and not one whose name equals the ID.
//
// Parameters:
//   - others: The containers c's host config may name.
//
// Returns:
//   - []*Container: The containers of others the host config names by name
//     or ID, in the order of others.
func (c *Container) CreateConfigTargets(others []*Container) []*Container {
	named := slices.Concat(startReferences(c), volumesFromLinks(c))
	if len(named) == 0 {
		return nil
	}

	ownedIDs := make(map[string]bool, len(named))

	for _, other := range others {
		if id := string(other.ID()); slices.Contains(named, id) {
			ownedIDs[id] = true
		}
	}

	var targets []*Container

	for _, other := range others {
		if other == c {
			continue
		}

		// A name that is another container's ID belongs to that container.
		if slices.ContainsFunc(named, func(reference string) bool {
			return other.isNamed(reference) && (reference == string(other.ID()) || !ownedIDs[reference])
		}) {
			targets = append(targets, other)
		}
	}

	return targets
}

// isNamed reports whether a host config reference names c.
//
// Docker accepts a container's name or its full ID in a network mode, a legacy
// link or a volumes-from entry.
//
// Parameters:
//   - reference: The container named in the host config.
//
// Returns:
//   - bool: True when reference is c's name or ID.
func (c *Container) isNamed(reference string) bool {
	return reference == c.Name() || reference == string(c.ID())
}

// legacyLinks returns the legacy links from the container's host config.
//
// Docker stores a link as /name:/container/alias. Each result keeps the
// alias's last path segment, as Docker's own link parsing does. Docker never
// stores a link that lacks a container name or an alias, so such a link gets a
// warning and no result.
//
// Returns:
//   - []legacyLink: The well-formed links.
func (c *Container) legacyLinks() []legacyLink {
	info := c.ContainerInfo()
	if info == nil || info.HostConfig == nil {
		return nil
	}

	links := make([]legacyLink, 0, len(info.HostConfig.Links))

	for _, link := range info.HostConfig.Links {
		name, aliasPath, _ := strings.Cut(link, ":")
		_, alias := path.Split(aliasPath)

		name = NormalizeContainerName(name)
		if name == "" || alias == "" {
			c.Logger().Warn().
				Str("container", c.Name()).
				Str("link", link).
				Msg("Invalid link format in host config, expected 'name:alias'")

			continue
		}

		links = append(links, legacyLink{name: name, alias: alias})
	}

	return links
}

// filterSelfReferences removes the links equal to containerName.
//
// Parameters:
//   - links: List of container names this container depends on.
//   - containerName: Name of the current container being checked.
//
// Returns:
//   - []string: Filtered list with self-references removed.
//   - bool: True when a link was removed.
func filterSelfReferences(links []string, containerName string) ([]string, bool) {
	filtered := make([]string, 0, len(links))

	for _, link := range links {
		if link != containerName {
			filtered = append(filtered, link)
		}
	}

	return filtered, len(filtered) < len(links)
}

// ResolveContainerIdentifier returns a standardized container identifier used
// for dependency resolution, update coordination, logging, and cycle detection.
//
// Container identifier formats:
//  1. project-service-containerNumber (if project name, service name, and container number are all available)
//  2. project-service (if project name and service name are available)
//  3. service (if only service name is available)
//  4. container name (if name is available)
//  5. container ID (fallback)
//
// A one-off container gets its own name, so that links to its service lead to
// the service's containers.
//
// Parameters:
//   - c: Container to get identifier for
//
// Returns:
//   - string: Container identifier formatted according to the prioritization
//     order, always returns a non-empty string for valid containers
func ResolveContainerIdentifier(c *Container) string {
	serviceName := c.ComposeService()
	if serviceName == "" {
		return nameOrID(c)
	}

	projectName := c.getLabelValueOrEmpty(composeLabels.ComposeProjectLabel)
	containerNumber := c.getLabelValueOrEmpty(composeLabels.ComposeContainerNumber)

	// Handle replica containers
	if projectName != "" && strings.HasPrefix(c.Name(), projectName+"-"+serviceName+"-") {
		return c.Name()
	}

	// Prioritize identifier formats based on available information
	if projectName != "" && containerNumber != "" {
		return projectName + "-" + serviceName + "-" + containerNumber
	}

	if projectName != "" {
		return projectName + "-" + serviceName
	}

	return serviceName
}

// nameOrID returns the container name if non-empty; otherwise, returns the container ID.
func nameOrID(c *Container) string {
	// Return the container name if available.
	name := c.Name()
	if name != "" {
		return name
	}

	// Otherwise, return the container ID.
	return string(c.ID())
}

// GetLinksFromWatchtowerLabel extracts dependency links from the
// watchtower depends-on label.
//
// It parses the com.centurylinklabs.watchtower.depends-on label value,
// splitting on commas and normalizing each container name, returning all
// normalized links, including potential self-references.
//
// Note: Watchtower depends-on labels reference container names directly,
// unlike Compose depends-on, which references services within the same project.
// Therefore, we do not prefix with project name for Watchtower labels.
//
// Parameters:
//   - c: Container instance
//
// Returns:
//   - []string: List of all normalized links, including potential self-references, or nil if label not present
func GetLinksFromWatchtowerLabel(c *Container) []string {
	// Get the depends-on label value or empty string if not present
	dependsOnLabelValue := c.getLabelValueOrEmpty(labels.DependsOn)

	// If the label is empty, return nil
	if dependsOnLabelValue == "" {
		return nil
	}

	// Split the comma-separated values
	links := strings.Split(dependsOnLabelValue, ",")

	// Parse the links and normalize them
	normalizedLinks := make([]string, 0, len(links))
	for _, normalizedLink := range links {
		// Skip empty links
		if normalizedLink == "" {
			continue
		}

		// Normalize the link by trimming spaces and removing any leading slashes
		normalizedLink = NormalizeContainerName(strings.TrimSpace(normalizedLink))

		// Add the normalized link to the result slice
		normalizedLinks = append(normalizedLinks, normalizedLink)
	}

	return normalizedLinks
}

// getLinksFromComposeLabel extracts dependency links from the Docker Compose depends-on label.
//
// It parses the com.docker.compose.depends_on label value using the compose package,
// and normalizes each service name. If the container has a project label, service names
// are qualified with the project name.
//
// Parameters:
//   - c: Container instance
//
// Returns:
//   - []string: List of linked container names, empty if label not present
func getLinksFromComposeLabel(c *Container) []string {
	info := c.ContainerInfo()

	composeDependsOnLabelValue := c.getLabelValueOrEmpty(composeLabels.ComposeDependsOnLabel)
	if composeDependsOnLabelValue == "" {
		return nil
	}

	services := composeLabels.ParseDependsOnLabel(c.Logger(), composeDependsOnLabelValue)

	projectName := composeLabels.GetProjectName(info.Config.Labels)

	normalizedLinks := make([]string, 0, len(services))
	for _, service := range services {
		normalizedService := NormalizeContainerName(service)
		// If the project name isn't empty and the service name doesn't have the project name prefix,
		// then add the project name prefix to the service name.
		if projectName != "" && !strings.HasPrefix(normalizedService, projectName+"-") {
			normalizedService = projectName + "-" + normalizedService
		}

		normalizedLinks = append(normalizedLinks, normalizedService)
	}

	if len(normalizedLinks) == 0 {
		return nil
	}

	return normalizedLinks
}

// startReferences returns the containers Docker looks up each time a
// container starts: the one whose network it joins and the ones its legacy
// links name.
//
// Parameters:
//   - c: Container instance.
//
// Returns:
//   - []string: The names or IDs the host config gives for those containers.
func startReferences(c *Container) []string {
	var names []string
	for _, link := range c.legacyLinks() {
		names = append(names, link.name)
	}

	if networkContainer := c.NetworkContainer(); networkContainer != "" {
		names = append(names, networkContainer)
	}

	return names
}

// volumesFromLinks returns the names or IDs of the containers whose volumes
// the container uses, without a mode such as :ro.
//
// Parameters:
//   - c: Container instance.
//
// Returns:
//   - []string: Normalized volumes-from container names or IDs.
func volumesFromLinks(c *Container) []string {
	info := c.ContainerInfo()

	if info == nil || info.HostConfig == nil {
		return nil
	}

	specs := info.HostConfig.VolumesFrom
	if len(specs) == 0 {
		return nil
	}

	links := make([]string, 0, len(specs))
	for _, spec := range specs {
		name, _ := ParseVolumesFromSpec(spec)
		if name == "" {
			// Skip empty or mode-only specs.
			continue
		}

		links = append(links, NormalizeContainerName(name))
	}

	return links
}

// ParseVolumesFromSpec splits a VolumesFrom entry into container identity and mode.
//
// Docker stores entries as name-or-id, optionally followed by :ro, :rw, or a
// SELinux :z/:Z flag. A trailing colon suffix is treated as a mode only when
// every comma-separated part is one of those flags.
//
// Parameters:
//   - spec: VolumesFrom string from HostConfig.
//
// Returns:
//   - string: Container name or ID.
//   - string: Mode suffix without a leading colon, or empty.
func ParseVolumesFromSpec(spec string) (string, string) {
	if spec == "" {
		return "", ""
	}

	before, after, ok := strings.CutLast(spec, ":")
	if !ok {
		return spec, ""
	}

	suffix := after
	if !isVolumesFromMode(suffix) {
		// A colon that is not a volume mode stays part of the identity.
		return spec, ""
	}

	return before, suffix
}

// isVolumesFromMode reports whether suffix is a Docker volumes-from access mode.
//
// Docker accepts ro, rw, and SELinux z or Z, including comma-separated
// combinations such as ro,z.
//
// Parameters:
//   - suffix: Trailing VolumesFrom mode after the last colon.
//
// Returns:
//   - bool: True if every comma-separated part is ro, rw, z, or Z.
func isVolumesFromMode(suffix string) bool {
	if suffix == "" {
		return false
	}

	for part := range strings.SplitSeq(suffix, ",") {
		switch part {
		case "ro", "rw", "z", "Z":
			// Recognized volume access or SELinux relabel flag.
		default:
			return false
		}
	}

	return true
}
