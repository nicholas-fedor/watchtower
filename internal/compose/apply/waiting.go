package apply

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/docker/compose/v5/pkg/api"

	composeTypes "github.com/compose-spec/compose-go/v2/types"
	cerrdefs "github.com/containerd/errdefs"
	dockerContainer "github.com/moby/moby/api/types/container"
	dockerNetwork "github.com/moby/moby/api/types/network"
	dockerClient "github.com/moby/moby/client"

	composeLabels "github.com/nicholas-fedor/watchtower/internal/compose/labels"
	"github.com/nicholas-fedor/watchtower/internal/container"
)

// startCheck finds the containers that keep the services of a project from
// starting.
type startCheck struct {
	// engine inspects the containers.
	engine dockerClient.APIClient
	// project has the applied services and their dependencies.
	project *composeTypes.Project
	// labels are the labels that the apply adds, by service name.
	labels map[string]map[string]string
	// before holds the containers of the project's services before compose up.
	before []api.ContainerSummary
	// services are the names of the services that Compose would recreate.
	services []string
}

// waitingServices returns the services that an apply must leave alone because a
// container that one of them needs doesn't run.
//
// Compose stops the old container of a service before it starts the new one, so
// an apply would take a service down that couldn't start. Related services wait
// with it:
//
//   - A service that depends on it. Compose would include the waiting service in
//     the apply and could then stop it or try to start it.
//   - A service whose container a running container of it depends on. A new
//     container would cut that one off.
//   - A service that joins a changed network which the waiting one also joins or
//     still has a container on. Compose can't replace the network while that
//     container uses it, and the attempt can stop the other service. If the
//     network has a new name, then Compose would cut the two services off from
//     each other.
//
// Parameters:
//   - ctx: Cancellation and timeout.
//   - engine: Docker API client that inspects the containers and lists the
//     networks.
//   - project: The applied services and their dependencies.
//   - before: The containers of the project's services before compose up.
//   - req: The apply request, which holds the services that Compose would
//     recreate and the listed containers.
//
// Returns:
//   - map[string]string: The missing container by service name. It's the name of
//     a container that exists and otherwise the reference to it. Empty when every
//     service can start.
//   - error: Non-nil when Docker cannot inspect a container that exists or list
//     the networks, or when the project lacks a service that another one depends
//     on.
func waitingServices(
	ctx context.Context,
	engine dockerClient.APIClient,
	project *composeTypes.Project,
	before []api.ContainerSummary,
	req Request,
) (map[string]string, error) {
	check := &startCheck{engine: engine, project: project, before: before, services: req.Services, labels: req.Labels}
	waiting := make(map[string]string)
	dependencies := make(map[string][]string, len(project.Services))

	for name, service := range project.Services {
		err := project.ForEachService([]string{name}, func(dependency string, _ *composeTypes.ServiceConfig) error {
			if dependency != name {
				dependencies[name] = append(dependencies[name], dependency)
			}

			return nil
		})
		if err != nil {
			return nil, fmt.Errorf("list dependencies of service %s: %w", name, err)
		}

		slices.Sort(dependencies[name])

		if service.GetScale() == 0 {
			continue
		}

		missing, err := check.missingContainer(ctx, name, dependencies[name])
		if err != nil {
			return nil, err
		}

		if missing != "" {
			waiting[name] = missing
		}
	}

	if len(waiting) == 0 {
		return waiting, nil
	}

	changed, err := changedNetworks(ctx, engine, project)
	if err != nil {
		return nil, err
	}

	// Compose can't replace a changed network while a waiting service uses it. A
	// service that joins the network waits with that one, as for a dependency.
	for _, key := range slices.Sorted(maps.Keys(changed)) {
		holders := slices.DeleteFunc(project.ServiceNames(), func(name string) bool {
			return !check.holdsNetwork(name, key, changed[key])
		})

		for name, service := range project.Services {
			if joinsNetwork(&service, key) {
				dependencies[name] = append(dependencies[name], holders...)
			}
		}
	}

	addRelated(project, dependencies, req.Listed, waiting)

	// The services that Compose wouldn't recreate aren't part of the result.
	maps.DeleteFunc(waiting, func(name, _ string) bool { return !slices.Contains(req.Services, name) })

	return waiting, nil
}

// addRelated adds the services that have to wait because of a waiting one.
//
// The containers of the waiting services keep running, so the ones that they
// depend on must stay in place too. The chain can lead through a container from
// outside the project.
//
// Parameters:
//   - project: The applied services and their dependencies.
//   - dependencies: The services that each service waits with, by service name.
//   - listed: The host's containers as they were before the apply.
//   - waiting: The missing container by service name.
func addRelated(
	project *composeTypes.Project,
	dependencies map[string][]string,
	listed []*container.Container,
	waiting map[string]string,
) {
	kept := make(map[container.ContainerID]string)

	for added := len(waiting) > 0; added; {
		added = false

		for _, name := range project.ServiceNames() {
			if _, waits := waiting[name]; waits {
				continue
			}

			for _, dependency := range dependencies[name] {
				if missing, waits := waiting[dependency]; waits {
					waiting[name] = missing
					added = true

					break
				}
			}
		}

		for _, dependent := range listed {
			missing, keep := waiting[serviceIn(project, dependent)]
			if !keep {
				missing, keep = kept[dependent.ID()]
			}

			if !keep || !dependent.IsRunning() {
				continue
			}

			for _, c := range listed {
				if _, seen := kept[c.ID()]; seen || (!dependent.NeedsRunning(c) && !dependent.JoinsIPCOrPIDOf(c)) {
					continue
				}

				kept[c.ID()] = missing
				added = true

				name := serviceIn(project, c)
				if _, waits := waiting[name]; !waits && name != "" {
					waiting[name] = missing
				}
			}
		}
	}
}

// changedNetworks returns the networks that Compose would replace because their
// definition in the project differs from the one that Docker has.
//
// Parameters:
//   - ctx: Cancellation and timeout.
//   - engine: Docker API client that lists the networks.
//   - project: The applied services and their dependencies.
//
// Returns:
//   - map[string]string: The name of each existing network by its key in the
//     Compose file.
//   - error: Non-nil when Docker cannot list the networks.
func changedNetworks(ctx context.Context, engine dockerClient.APIClient, project *composeTypes.Project) (map[string]string, error) {
	changed := make(map[string]string)
	if len(project.Networks) == 0 {
		return changed, nil
	}

	listed, err := engine.NetworkList(ctx, dockerClient.NetworkListOptions{
		Filters: make(dockerClient.Filters).Add("label", api.ProjectLabel+"="+project.Name),
	})
	if err != nil {
		return nil, fmt.Errorf("list networks of project %s: %w", project.Name, withContextError(ctx, err))
	}

	// Compose uses the first name if two networks have the same label.
	slices.SortFunc(listed.Items, func(a, b dockerNetwork.Summary) int { return strings.Compare(a.Name, b.Name) })

	for _, key := range project.NetworkNames() {
		network := project.Networks[key]
		if network.External {
			continue
		}

		// A network whose name has changed still has the label with its key.
		labeled := func(existing dockerNetwork.Summary) bool { return existing.Labels[api.NetworkLabel] == key }
		named := func(existing dockerNetwork.Summary) bool { return existing.Name == network.Name }

		i := slices.IndexFunc(listed.Items, func(existing dockerNetwork.Summary) bool { return labeled(existing) && named(existing) })
		if i < 0 {
			i = slices.IndexFunc(listed.Items, labeled)
		}

		if i < 0 {
			i = slices.IndexFunc(listed.Items, named)
		}

		if i < 0 {
			continue
		}

		definition, err := json.Marshal(network)
		if err != nil {
			return nil, fmt.Errorf("encode network %s: %w", key, err)
		}

		// Compose doesn't export its hash function. It labels each network that it
		// creates with the SHA-256 hash of the definition's JSON encoding and keeps
		// a network without that label.
		sum := sha256.Sum256(definition)

		created := listed.Items[i].Labels[api.ConfigHashLabel]
		if created != "" && created != hex.EncodeToString(sum[:]) {
			changed[key] = listed.Items[i].Name
		}
	}

	return changed, nil
}

// missingContainer returns a container that keeps a service from starting
// because it doesn't run.
//
// Parameters:
//   - ctx: Cancellation and timeout.
//   - name: Name of the service.
//   - dependencies: The direct and indirect dependencies of the service, which
//     Compose starts first.
//
// Returns:
//   - string: Name or ID of the first missing container. Empty when the service
//     can start or keeps running.
//   - error: Non-nil when Docker cannot inspect a container that exists.
func (s *startCheck) missingContainer(ctx context.Context, name string, dependencies []string) (string, error) {
	service := s.project.Services[name]

	missing, err := s.firstMissing(ctx, dependencies, nil, neededContainers(&service))
	if err != nil || slices.Contains(s.services, name) {
		return missing, err
	}

	kept := s.retained(name)

	// Compose creates the containers that the scale lacks with the current
	// configuration.
	if missing != "" && len(kept) < service.GetScale() {
		return missing, nil
	}

	// Compose keeps the containers of this service, which can need other ones
	// than its current configuration.
	for _, summary := range kept {
		// A running container can still have the ID that its network container had
		// before someone recreated it. That doesn't matter while the service could
		// start with its current configuration.
		runs := summary.State == dockerContainer.StateRunning || summary.State == dockerContainer.StatePaused
		if runs && missing == "" {
			continue
		}

		c, err := inspectContainer(ctx, s.engine, summary.ID)
		if cerrdefs.IsNotFound(err) {
			continue
		}

		if err != nil {
			return "", fmt.Errorf("check container of service %s: %w", name, err)
		}

		needed := append(c.MissingToStart(nil), c.IPCAndPIDContainers()...)

		// Docker stores the ID of a dependency that the container joins. Compose
		// starts a stopped container with that ID, but a running one stays up
		// until the session reconnects it to the new container.
		var reconnected []string
		if runs {
			reconnected = dependencies
		}

		keptMissing, err := s.firstMissing(ctx, dependencies, reconnected, needed)
		if err != nil || keptMissing != "" {
			return keptMissing, err
		}
	}

	return "", nil
}

// neededContainers returns the containers that must run for Docker to start a
// service and that the service names directly.
//
// Parameters:
//   - service: Compose service.
//
// Returns:
//   - []string: The names or IDs of the containers whose network, IPC, or PID
//     namespace the service joins. On Docker's default bridge network, it also
//     has the external links, which Docker needs to run there. The names have no
//     leading slash.
func neededContainers(service *composeTypes.ServiceConfig) []string {
	needed := joinedNamespaces(service, composeTypes.ContainerPrefix)

	// The Docker library's own check depends on the platform that Watchtower runs
	// on instead of the daemon's.
	if service.NetworkMode == dockerNetwork.NetworkBridge || service.NetworkMode == dockerNetwork.NetworkDefault {
		for _, link := range service.ExternalLinks {
			name, _, _ := strings.Cut(link, ":")
			needed = append(needed, name)
		}
	}

	// Docker also accepts a name with a leading slash.
	for i, name := range needed {
		needed[i] = container.NormalizeContainerName(name)
	}

	return needed
}

// firstMissing returns the first needed container that doesn't run when Compose
// starts a service.
//
// A running or paused container is available. The container of a dependency is
// available before it runs, since Compose starts or creates it first. A container
// is missing if it keeps restarting. It's also missing if the apply removes it
// because of a lower scale, or replaces it so that the reference to its name or
// ID stops matching.
//
// Parameters:
//   - ctx: Cancellation and timeout.
//   - dependencies: The direct and indirect dependencies of the service, which
//     Compose starts first.
//   - reconnected: The services whose replaced containers don't count as
//     missing.
//   - needed: Names or IDs of the containers.
//
// Returns:
//   - string: Name of the container, or the reference to one that doesn't exist.
//     Empty when none is missing.
//   - error: Non-nil when Docker cannot inspect a container that exists.
func (s *startCheck) firstMissing(ctx context.Context, dependencies, reconnected, needed []string) (string, error) {
	for _, name := range needed {
		creates := func(service string) bool { return s.createsContainer(service, name) }

		c, err := inspectContainer(ctx, s.engine, name)
		if cerrdefs.IsNotFound(err) {
			if !slices.ContainsFunc(dependencies, creates) {
				return name, nil
			}

			continue
		}

		if err != nil {
			return "", fmt.Errorf("check needed container: %w", err)
		}

		provider := serviceIn(s.project, c)

		service, applied := s.project.Services[provider]
		if applied && service.GetScale() == 0 {
			return c.Name(), nil
		}

		removed := applied && s.removes(provider, c)

		if c.Name() == name {
			// The new container can get another name.
			renamed := slices.Contains(s.services, provider) && !creates(provider)
			if (removed || renamed) && !slices.ContainsFunc(dependencies, creates) {
				return c.Name(), nil
			}
		} else if applied {
			// The new container gets another ID.
			replaced := !slices.Contains(reconnected, provider) && s.outdated(provider, c.ContainerInfo().Config.Labels)
			if removed || replaced {
				return c.Name(), nil
			}
		}

		if (!c.IsRunning() || c.IsRestarting()) && !slices.Contains(dependencies, provider) {
			return c.Name(), nil
		}
	}

	return "", nil
}

// createsContainer reports whether compose up would create a container with a
// name for a service.
//
// Parameters:
//   - name: Name of the service.
//   - containerName: Name of the container.
//
// Returns:
//   - bool: True when the service configures the container name or has it by
//     default, and gets a new container.
func (s *startCheck) createsContainer(name, containerName string) bool {
	service := s.project.Services[name]
	if service.GetScale() == 0 {
		return false
	}

	recreated := slices.Contains(s.services, name)

	if configured := service.ContainerName; configured != "" {
		return configured == containerName && (recreated || !s.hasContainer(name))
	}

	suffix, isDefault := strings.CutPrefix(containerName, strings.Join([]string{s.project.Name, name, ""}, api.Separator))

	wanted, err := strconv.Atoi(suffix)
	if !isDefault || err != nil || strconv.Itoa(wanted) != suffix {
		return false
	}

	existing, highest := 0, 0

	for _, summary := range s.before {
		if summary.Service == name {
			existing++
			highest = max(highest, containerNumber(summary))
		}
	}

	// Compose numbers the containers that it adds after the highest existing number.
	if wanted > highest {
		return wanted <= highest+service.GetScale()-existing
	}

	// A recreated container keeps its number. It gets the default name if the
	// old container had a configured one.
	return recreated && slices.ContainsFunc(s.retained(name), func(summary api.ContainerSummary) bool {
		return containerNumber(summary) == wanted
	})
}

// retained returns the containers of a service that compose up keeps or
// recreates. It removes the others because they exceed the scale.
//
// Parameters:
//   - name: Name of the service.
//
// Returns:
//   - []api.ContainerSummary: The containers from before compose up.
func (s *startCheck) retained(name string) []api.ContainerSummary {
	containers := slices.DeleteFunc(slices.Clone(s.before), func(summary api.ContainerSummary) bool { return summary.Service != name })

	// Compose removes outdated containers first and high numbers before low ones.
	slices.SortStableFunc(containers, func(a, b api.ContainerSummary) int {
		aOutdated, bOutdated := s.outdated(name, a.Labels), s.outdated(name, b.Labels)
		if aOutdated == bOutdated {
			return cmp.Compare(containerNumber(a), containerNumber(b))
		}

		if aOutdated {
			return 1
		}

		return -1
	})

	service := s.project.Services[name]

	return containers[:min(len(containers), service.GetScale())]
}

// removes reports whether compose up removes a container because it exceeds the
// scale of its service.
//
// Parameters:
//   - name: Name of the service.
//   - c: The container.
//
// Returns:
//   - bool: True for a container from before compose up that the service
//     doesn't keep.
func (s *startCheck) removes(name string, c *container.Container) bool {
	same := func(summary api.ContainerSummary) bool {
		return summary.Service == name && summary.ID == string(c.ID())
	}

	return slices.ContainsFunc(s.before, same) && !slices.ContainsFunc(s.retained(name), same)
}

// outdated reports whether Compose would recreate a container because it lacks
// the labels that the apply adds.
//
// Parameters:
//   - name: Name of the service.
//   - labels: Labels of the container.
//
// Returns:
//   - bool: True when a label differs. False for a service that Compose
//     wouldn't recreate.
func (s *startCheck) outdated(name string, labels map[string]string) bool {
	if !slices.Contains(s.services, name) {
		return false
	}

	for label, value := range s.labels[name] {
		if labels[label] != value {
			return true
		}
	}

	return false
}

// hasContainer reports whether a service has a container before compose up.
//
// Parameters:
//   - name: Name of the service.
//
// Returns:
//   - bool: True when one of the containers belongs to the service.
func (s *startCheck) hasContainer(name string) bool {
	return slices.ContainsFunc(s.before, func(summary api.ContainerSummary) bool { return summary.Service == name })
}

// holdsNetwork reports whether a service keeps Compose from replacing a network
// while it waits.
//
// Parameters:
//   - name: Name of the service.
//   - key: Key of the network in the Compose file.
//   - existing: Name of the network in Docker.
//
// Returns:
//   - bool: True when the service has a container and joins the network, or has a
//     container on it although its configuration doesn't join it.
func (s *startCheck) holdsNetwork(name, key, existing string) bool {
	if _, joins := s.project.Services[name].Networks[key]; joins {
		return s.hasContainer(name)
	}

	return slices.ContainsFunc(s.before, func(summary api.ContainerSummary) bool {
		return summary.Service == name && slices.Contains(summary.Networks, existing)
	})
}

// serviceIn returns the service of a project that a container belongs to.
//
// Parameters:
//   - project: Compose project.
//   - c: The container.
//
// Returns:
//   - string: Service name. Empty for a one-off container and for one outside
//     the project.
func serviceIn(project *composeTypes.Project, c *container.Container) string {
	service := c.ComposeService()
	if service == "" || composeLabels.GetProjectName(c.ContainerInfo().Config.Labels) != project.Name {
		return ""
	}

	return service
}

// containerNumber returns the replica number of a container.
//
// Parameters:
//   - summary: Compose ps row.
//
// Returns:
//   - int: The number. Compose also uses 0 for a container without a valid one.
func containerNumber(summary api.ContainerSummary) int {
	number, err := strconv.Atoi(summary.Labels[api.ContainerNumberLabel])
	if err != nil {
		return 0
	}

	return number
}
