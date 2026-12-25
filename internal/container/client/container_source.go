package client

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"path"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog"

	cerrdefs "github.com/containerd/errdefs"
	dockerContainer "github.com/moby/moby/api/types/container"
	dockerImage "github.com/moby/moby/api/types/image"
	dockerClient "github.com/moby/moby/client"

	composeLabels "github.com/nicholas-fedor/watchtower/internal/compose/labels"
	"github.com/nicholas-fedor/watchtower/internal/container"
	"github.com/nicholas-fedor/watchtower/internal/container/filters"
	"github.com/nicholas-fedor/watchtower/internal/container/labels"
	"github.com/nicholas-fedor/watchtower/internal/observability/logging"
)

// imageInfoStore keeps the image info of the images the client's containers
// run. A container whose image the daemon deleted gets its image info from
// here.
//
// The containerd image store deletes an image when another image takes its
// tag, such as after a rebuild, even while a container still runs it
// (moby/moby#46904). An image ID is a content address, so image info from an
// earlier listing still describes the image the container runs.
type imageInfoStore struct {
	// byID maps image IDs to their image info.
	byID map[string]*dockerImage.InspectResponse
	// addedAt maps the image IDs that add stored to the add count at the time.
	addedAt map[string]uint64
	// addCount counts the calls to add.
	addCount uint64
	// mu guards the store's fields.
	mu sync.Mutex
}

// imageLookup resolves the image inspect results of one listing.
type imageLookup struct {
	// listed holds the listing's results by image ID, so containers that
	// share an image inspect it once.
	listed map[string]*dockerImage.InspectResponse
	// imagesInUse supplies the image info of an image in use when its
	// inspect fails.
	imagesInUse *imageInfoStore
}

const (
	// autoRemoveTimeout is how long the client waits for Docker to remove a
	// container, after the stop of an AutoRemove container or after its own
	// removal call failed.
	autoRemoveTimeout = time.Minute
	// autoRemoveReserve is the time the wait for an AutoRemove container
	// leaves before the caller's deadline, for the client's own removal.
	autoRemoveReserve = 10 * time.Second
	// waitRegistrationTimeout is how long the daemon has to accept a wait for
	// a container's removal.
	waitRegistrationTimeout = 10 * time.Second

	// keptVolumeRemovalAttempts is the number of tries to remove a kept
	// volume while Docker may still be releasing it.
	keptVolumeRemovalAttempts = 3
	// keptVolumeRetryDelay is the wait between those attempts.
	keptVolumeRetryDelay = time.Second
	// keptVolumeRemovalTimeout bounds the removal of a container's kept
	// volumes.
	keptVolumeRemovalTimeout = 30 * time.Second
)

// Errors for listing, inspecting, stopping, and removing source containers.
var (
	// errListContainersFailed indicates a failure to list containers from the Docker host.
	errListContainersFailed = errors.New("failed to list containers")
	// errInspectContainerFailed indicates a failure to inspect a container's details.
	errInspectContainerFailed = errors.New("failed to inspect container")
	// errStopContainerFailed indicates a failure to stop a container with a signal.
	errStopContainerFailed = errors.New("failed to stop container")
	// errRemoveContainerFailed indicates a failure to remove a container from the host.
	errRemoveContainerFailed = errors.New("failed to remove container")
)

// newImageLookup returns the image lookup for one listing.
//
// Parameters:
//   - imagesInUse: Image info of the images in use.
//
// Returns:
//   - *imageLookup: Lookup with no results yet.
func newImageLookup(imagesInUse *imageInfoStore) *imageLookup {
	return &imageLookup{listed: map[string]*dockerImage.InspectResponse{}, imagesInUse: imagesInUse}
}

// lookup returns the image info of an image in use.
//
// Parameters:
//   - imageID: ID of the image.
//
// Returns:
//   - *dockerImage.InspectResponse: The image info, shared and read-only.
//   - bool: True if the store has the image's info.
func (r *imageInfoStore) lookup(imageID string) (*dockerImage.InspectResponse, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()

	info, ok := r.byID[imageID]

	return info, ok
}

// adds returns the number of calls to add so far.
//
// Returns:
//   - uint64: The count, which a listing passes to refresh.
func (r *imageInfoStore) adds() uint64 {
	r.mu.Lock()
	defer r.mu.Unlock()

	return r.addCount
}

// refresh sets the image info to a listing's plus that of the other images
// containers run and of the images added since the listing began.
//
// Parameters:
//   - listed: The listing's image info by image ID. The caller must not use
//     the map afterwards.
//   - inUse: IDs of the images the host's containers run, or nil to keep all
//     the stored image info.
//   - since: The add count when the listing began.
func (r *imageInfoStore) refresh(
	listed map[string]*dockerImage.InspectResponse,
	inUse map[string]struct{},
	since uint64,
) {
	r.mu.Lock()
	defer r.mu.Unlock()

	for imageID, info := range r.byID {
		_, used := inUse[imageID]
		if _, ok := listed[imageID]; !ok && (inUse == nil || used || r.addedAt[imageID] > since) {
			listed[imageID] = info
		}
	}

	for imageID, at := range r.addedAt {
		if at <= since {
			delete(r.addedAt, imageID)
		}
	}

	r.byID = listed
}

// add stores the image info of an image in use until the next listing.
//
// Parameters:
//   - imageID: ID of the image, as the container inspect reports it.
//   - info: The image info.
func (r *imageInfoStore) add(imageID string, info *dockerImage.InspectResponse) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.byID == nil {
		r.byID = map[string]*dockerImage.InspectResponse{}
	}

	if r.addedAt == nil {
		r.addedAt = map[string]uint64{}
	}

	r.addCount++
	r.byID[imageID] = info
	r.addedAt[imageID] = r.addCount
}

// inspect returns an image's inspect metadata, inspecting each image once
// per listing.
//
// Parameters:
//   - ctx: Context for cancellation and timeout control.
//   - api: Docker API client.
//   - imageID: Image ID or name to inspect.
//
// Returns:
//   - *dockerImage.InspectResponse: Isolated inspect metadata. After a failed
//     inspect, the image info from the images in use, or nil.
//   - error: Non-nil if ImageInspect fails, even when stored image info stands
//     in.
func (l *imageLookup) inspect(
	ctx context.Context,
	api dockerClient.APIClient,
	imageID string,
) (*dockerImage.InspectResponse, error) {
	if cached, ok := l.listed[imageID]; ok {
		return cloneImageInspect(cached), nil
	}

	imageResult, err := api.ImageInspect(ctx, imageID)
	if err != nil {
		inspectErr := fmt.Errorf("inspect image: %w", err)

		info, ok := l.imagesInUse.lookup(imageID)
		if !ok {
			return nil, inspectErr
		}

		l.listed[imageID] = info

		return cloneImageInspect(info), inspectErr
	}

	imageInfo := &imageResult.InspectResponse
	l.listed[imageID] = imageInfo

	return cloneImageInspect(imageInfo), nil
}

// listSourceContainers retrieves a list of containers from the container runtime host.
//
// It filters containers based on options and a provided filter function.
//
// Parameters:
//   - ctx: Context for cancellation and timeout control.
//   - api: Docker API client.
//   - opts: Client options for filtering.
//   - filter: Function to filter containers.
//   - imagesInUse: Image info of the images in use, which the listing updates.
//   - isPodmanOptional: Optional variadic flag indicating Podman runtime (defaults to false).
//
// Returns:
//   - []*container.Container: Filtered list of containers.
//   - error: Non-nil if listing fails, nil on success.
func listSourceContainers(log *zerolog.Logger,
	ctx context.Context,
	api dockerClient.APIClient,
	opts ClientOptions,
	filter filters.Filter,
	imagesInUse *imageInfoStore,
	isPodmanOptional ...bool,
) ([]*container.Container, error) {
	clogVal := log.With().
		Bool("include_stopped", opts.IncludeStopped).
		Bool("include_restarting", opts.IncludeRestarting).
		Logger()
	clog := &clogVal

	clog.Debug().Msg("Retrieving container list")

	// Determine if the container runtime is Podman.
	// Default to false (Docker) if not specified.
	isPodman := false
	if len(isPodmanOptional) > 0 {
		isPodman = isPodmanOptional[0]
	}

	// Build filter arguments for container states.
	filterArgs := buildListFilterArgs(opts, isPodman)
	clog.Debug().
		Bool("custom_filter_provided", filter != nil).
		Interface("filter_args", filterArgs).
		Msg("Built filter arguments")

	// Image info added from here on belongs to containers this listing may
	// not see.
	since := imagesInUse.adds()

	// Fetch containers with status filters always applied based on ClientOptions.
	images := newImageLookup(imagesInUse)

	summaries, found, err := listSummaries(clog, ctx, api, dockerClient.ContainerListOptions{Filters: filterArgs})
	if err != nil {
		return nil, err
	}

	// A stopped container's own label can include it. A daemon that answers
	// the first list with not found is not asked again.
	if found && !opts.IncludeStopped {
		stopped, err := listLabeledStopped(ctx, api)
		if err != nil {
			return nil, err
		}

		summaries = append(summaries, stopped...)
	}

	hostContainers, err := inspectSummaries(clog, ctx, api, summaries, filter, images, opts.OnContainerInspected)
	if err != nil {
		return nil, err
	}

	hostContainers = includedContainers(clog, ctx, api, summaries, hostContainers, opts)

	// The status filters leave out containers that still run their images,
	// such as stopped ones. Without the list of every container, the refresh
	// keeps all the stored image info.
	inUse, err := listImagesInUse(ctx, api)
	if err != nil {
		clog.Debug().Err(err).Msg("Failed to list the images in use")
	}

	imagesInUse.refresh(images.listed, inUse, since)

	// An update needs each container's image, so a missing one is worth a warning.
	for _, c := range hostContainers {
		if !c.HasImageInfo() {
			clog.Warn().
				Str("container", c.Name()).
				Str("container_id", string(c.ID())).
				Str("image", c.ImageName()).
				Msg("Failed to retrieve image info")
		}
	}

	return hostContainers, nil
}

// listImagesInUse returns the IDs of the images the host's containers run, in
// every state.
//
// Parameters:
//   - ctx: Context for cancellation and timeout control.
//   - api: Docker API client.
//
// Returns:
//   - map[string]struct{}: The image IDs.
//   - error: Non-nil if the container list fails.
func listImagesInUse(ctx context.Context, api dockerClient.APIClient) (map[string]struct{}, error) {
	containers, err := api.ContainerList(ctx, dockerClient.ContainerListOptions{All: true})
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errListContainersFailed, err)
	}

	inUse := make(map[string]struct{}, len(containers.Items))
	for _, summary := range containers.Items {
		inUse[summary.ImageID] = struct{}{}
	}

	return inUse, nil
}

// includedContainers returns the containers of an update's listing from the
// containers its list requests returned.
//
// A container can change state between its list request and its inspect, so
// the inspected state decides. It drops the stopped containers that neither
// the include-stopped configuration option nor their own label includes in
// updates, and the restarting containers while the include-restarting option
// is off. It also drops a replacement that an interrupted Compose recreation
// left next to its old container. If it can't list the host's containers to find
// the old one, it looks among the containers of the list requests.
//
// Parameters:
//   - log: Logger for list diagnostics.
//   - ctx: Context for cancellation and timeout control.
//   - api: Docker API client.
//   - summaries: The containers the list requests returned.
//   - listed: The inspected ones among them that passed the caller's filter.
//   - opts: Client options. The include-stopped and include-restarting
//     options and label precedence apply.
//
// Returns:
//   - []*container.Container: The running containers and the included
//     stopped and restarting ones.
func includedContainers(log *zerolog.Logger,
	ctx context.Context,
	api dockerClient.APIClient,
	summaries []dockerContainer.Summary,
	listed []*container.Container,
	opts ClientOptions,
) []*container.Container {
	included := slices.DeleteFunc(listed, func(c *container.Container) bool {
		if c.IsRestarting() {
			return !opts.IncludeRestarting
		}

		return c.IsStopped() && !c.IsIncludedWhenStopped(opts.IncludeStopped, opts.LabelPrecedence)
	})

	unstarted := make(map[container.ContainerID]composeLabels.Replacement)

	for _, c := range included {
		if replacement, ok := c.ComposeReplacement(); ok && c.IsCreated() {
			unstarted[c.ID()] = replacement
		}
	}

	if len(unstarted) == 0 {
		return included
	}

	// The list requests can lack the old container, such as a paused one. They
	// still have every container that an update could list with the replacement.
	existing := summaries

	host, err := api.ContainerList(ctx, dockerClient.ContainerListOptions{All: true})
	if err != nil {
		log.Debug().Err(err).Msg("Failed to look for the old containers of Compose replacements")
	} else {
		existing = host.Items
	}

	// The replacement and its old container are the same replica of a service.
	// They share a dependency identifier, which would fail the whole session.
	return slices.DeleteFunc(included, func(c *container.Container) bool {
		replacement, ok := unstarted[c.ID()]

		return ok && slices.ContainsFunc(existing, func(other dockerContainer.Summary) bool {
			// Compose can finish the replacement after its inspect. The host's
			// list then has it under its final name.
			if other.ID == string(c.ID()) {
				return false
			}

			// The listing leaves out a container that Docker is removing or
			// failed to remove, so such a container counts as gone here too.
			return !container.IsRemovalState(other.State) && slices.ContainsFunc(other.Names, func(name string) bool {
				return replacement.Replaces(other.ID, container.NormalizeContainerName(name), other.Labels)
			})
		})
	})
}

// listLabeledStopped lists the stopped containers that have the
// include-stopped label, whatever its value.
//
// Parameters:
//   - ctx: Context for cancellation and timeout control.
//   - api: Docker API client.
//
// Returns:
//   - []dockerContainer.Summary: The created and exited containers with the
//     label.
//   - error: Non-nil if listing fails, including a not-found answer.
func listLabeledStopped(ctx context.Context, api dockerClient.APIClient) ([]dockerContainer.Summary, error) {
	filterArgs := make(dockerClient.Filters).Add("label", labels.IncludeStopped)

	for _, state := range container.StoppedStates() {
		filterArgs.Add("status", string(state))
	}

	// An update without these containers would recreate the others and skip
	// the ones their labels include, so no failure counts as an empty list.
	listed, err := api.ContainerList(ctx, dockerClient.ContainerListOptions{Filters: filterArgs})
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errListContainersFailed, err)
	}

	return listed.Items, nil
}

// listSummaries lists the containers that match the given list options.
//
// Parameters:
//   - log: Logger for list diagnostics.
//   - ctx: Context for cancellation and timeout control.
//   - api: Docker API client.
//   - listOptions: Docker list options, such as the states and labels to list.
//
// Returns:
//   - []dockerContainer.Summary: The listed containers.
//   - bool: False if the daemon answered the list itself with a 404, which
//     counts as no containers.
//   - error: Non-nil if listing fails for another reason.
func listSummaries(log *zerolog.Logger,
	ctx context.Context,
	api dockerClient.APIClient,
	listOptions dockerClient.ContainerListOptions,
) ([]dockerContainer.Summary, bool, error) {
	containers, err := api.ContainerList(ctx, listOptions)
	if err != nil {
		// Log detailed error information for debugging
		log.Debug().
			Err(err).
			Str("error_type", fmt.Sprintf("%T", err)).
			Str("endpoint", "/containers/json").
			Str("api_version", strings.Trim(api.ClientVersion(), "\"")).
			Str("docker_host", api.DaemonHost()).
			Str("list_options", fmt.Sprintf("%+v", listOptions)).
			Msg("ContainerList API call failed")

		// Check for 404 responses and return an empty container list instead of failing.
		if cerrdefs.IsNotFound(err) {
			log.Warn().
				Err(err).
				Str("endpoint", "/containers/json").
				Str("api_version", strings.Trim(api.ClientVersion(), "\"")).
				Str("docker_host", api.DaemonHost()).
				Msg("Docker API returned 404 for container list. Treating as empty list")

			return nil, false, nil
		}

		log.Debug().
			Err(err).
			Msg("Failed to list containers")

		return nil, false, fmt.Errorf("%w: %w", errListContainersFailed, err)
	}

	return containers.Items, true, nil
}

// inspectListedContainers lists containers with the given list options and
// inspects each one.
//
// Parameters:
//   - log: Logger for list and inspect diagnostics.
//   - ctx: Context for cancellation and timeout control.
//   - api: Docker API client.
//   - listOptions: Docker list options, such as the states and labels to list.
//   - filter: Function to filter containers, nil to keep every container.
//   - images: The listing's image lookup.
//   - onInspected: Called with each inspected container, whatever the filter.
//     Nil calls nothing.
//
// Returns:
//   - []*container.Container: The inspected containers that pass the filter.
//   - error: Non-nil if listing fails or an inspect fails for a reason other
//     than the container being gone. A 404 for the list itself returns no
//     containers.
func inspectListedContainers(log *zerolog.Logger,
	ctx context.Context,
	api dockerClient.APIClient,
	listOptions dockerClient.ContainerListOptions,
	filter filters.Filter,
	images *imageLookup,
	onInspected func(*container.Container),
) ([]*container.Container, error) {
	summaries, _, err := listSummaries(log, ctx, api, listOptions)
	if err != nil {
		return nil, err
	}

	return inspectSummaries(log, ctx, api, summaries, filter, images, onInspected)
}

// inspectSummaries inspects each listed container that the daemon is neither
// removing nor failed to remove.
//
// The listing leaves out a container the daemon removes or begins removing
// between the list and its inspect. It keeps a container whose image inspect
// fails, without image info. A container that the summaries hold more than
// once is inspected and returned once.
//
// Parameters:
//   - log: Logger for inspect diagnostics.
//   - ctx: Context for cancellation and timeout control.
//   - api: Docker API client.
//   - summaries: The containers a list returned.
//   - filter: Function to filter containers, nil to keep every container.
//   - images: The listing's image lookup.
//   - onInspected: Called with each inspected container, whatever the filter.
//     Nil calls nothing.
//
// Returns:
//   - []*container.Container: The inspected containers that pass the filter.
//   - error: Non-nil if an inspect fails for a reason other than the container
//     being gone.
func inspectSummaries(log *zerolog.Logger,
	ctx context.Context,
	api dockerClient.APIClient,
	summaries []dockerContainer.Summary,
	filter filters.Filter,
	images *imageLookup,
	onInspected func(*container.Container),
) ([]*container.Container, error) {
	// Convert and filter containers.
	hostContainers := make([]*container.Container, 0, len(summaries))
	inspected := make(map[string]struct{}, len(summaries))

	for _, runningContainer := range summaries {
		// A caller could only try to remove such a container again.
		if container.IsRemovalState(runningContainer.State) {
			continue
		}

		// Two list requests can both return a container, such as one that
		// stops between them. One inspect gives the container a single state.
		if _, repeated := inspected[runningContainer.ID]; repeated {
			continue
		}

		inspected[runningContainer.ID] = struct{}{}

		c, err := getSourceContainer(log, ctx, api, container.ContainerID(runningContainer.ID), images, onInspected)
		if err != nil {
			// Log detailed error information for debugging container inspect failures
			log.Debug().
				Str("container_id", runningContainer.ID).
				Err(err).
				Str("error_type", fmt.Sprintf("%T", err)).
				Str("api_version", strings.Trim(api.ClientVersion(), "\"")).
				Str("docker_host", api.DaemonHost()).
				Msg("Failed to inspect individual container during list")

			// Handle race condition where containers disappear between API calls
			if cerrdefs.IsNotFound(err) {
				log.Debug().
					Str("container_id", runningContainer.ID).
					Msg("Container no longer exists")

				continue
			}

			// The inspect is part of the listing, so the listing names the failure.
			return nil, fmt.Errorf("%w: %w", errListContainersFailed, err)
		}

		// The daemon can begin a removal after the list.
		if c.IsBeingRemoved() {
			continue
		}

		if filter == nil || filter(c) {
			hostContainers = append(hostContainers, c)
		}
	}

	log.Debug().
		Int("count", len(hostContainers)).
		Msg("Filtered container list")

	return hostContainers, nil
}

// getSourceContainer inspects a container and optionally reuses ImageInspect results.
//
// It rewrites the IDs of the containers whose network or volumes the
// container uses to their names, when those containers still exist.
//
// Parameters:
//   - log: Logger for debug output.
//   - ctx: Context for cancellation and timeout control.
//   - api: Docker API client.
//   - containerID: ID of the container to inspect.
//   - images: The listing's image lookup.
//   - onInspected: Called with the container before any line is logged
//     about it by name. Nil calls nothing.
//
// Returns:
//   - *container.Container: Container object if successful. It has no image info when only the image inspect fails.
//   - error: Non-nil if the container inspect fails or the image inspect is canceled or times out.
func getSourceContainer(log *zerolog.Logger,
	ctx context.Context,
	api dockerClient.APIClient,
	containerID container.ContainerID,
	images *imageLookup,
	onInspected func(*container.Container),
) (*container.Container, error) {
	clogVal := log.With().
		Str("container_id", string(containerID)).
		Logger()
	clog := &clogVal

	clog.Debug().Msg("Inspecting container")

	// Inspect the container to get its details.
	containerResult, err := api.ContainerInspect(
		ctx,
		string(containerID),
		dockerClient.ContainerInspectOptions{},
	)
	if err != nil {
		// Log detailed error information for debugging
		clog.Debug().
			Err(err).
			Str("error_type", fmt.Sprintf("%T", err)).
			Str("api_version", strings.Trim(api.ClientVersion(), "\"")).
			Str("docker_host", api.DaemonHost()).
			Msg("ContainerInspect API call failed")

		clog.Debug().
			Err(err).
			Msg("Failed to inspect container")

		return nil, fmt.Errorf("%w: %w", errInspectContainerFailed, err)
	}

	containerInfo := &containerResult.Container

	// A canceled or timed-out image inspect ends the listing.
	imageInfo, err := images.inspect(ctx, api, containerInfo.Image)
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return nil, err
	}

	// The listener gets the container before any line is logged about it by
	// name. The container is built before its network and volumes-from
	// containers are resolved for that reason, and the resolution changes
	// the container's own inspect result.
	c := container.NewContainer(log, containerInfo, imageInfo)

	if onInspected != nil {
		onInspected(c)
	}

	clog.Debug().
		Str("container", c.Name()).
		Str("id", c.ID().ShortID()).
		Str("image", string(c.ImageID())).
		Msg("Created new container instance")

	switch {
	case err != nil && imageInfo != nil:
		clog.Debug().
			Err(err).
			Str("container", container.NormalizeContainerName(containerInfo.Name)).
			Str("image", containerInfo.Image).
			Msg("Using image info from an earlier listing")
	case err != nil:
		// Other failures, such as a removed image, leave the container
		// without image info.
		clog.Debug().
			Err(err).
			Str("container", container.NormalizeContainerName(containerInfo.Name)).
			Str("image", containerInfo.Image).
			Msg("Failed to retrieve image info")
	default:
		clog.Debug().
			Str("image", containerInfo.Image).
			Msg("Retrieved container and image info")
	}

	// Resolve network mode if it references another container.
	if containerInfo.HostConfig != nil {
		netType, netContainerID, found := strings.Cut(string(containerInfo.HostConfig.NetworkMode), ":")
		if found && netType == "container" {
			parentResult, err := api.ContainerInspect(ctx,
				netContainerID,
				dockerClient.ContainerInspectOptions{},
			)
			if err != nil {
				// A container that is not running and joins a removed
				// container stays as it is until it is recreated, so only a
				// running one is worth a warning.
				level := zerolog.DebugLevel
				if containerInfo.State != nil && containerInfo.State.Running {
					level = zerolog.WarnLevel
				}

				clog.WithLevel(level).
					Err(err).
					Str("container", container.NormalizeContainerName(containerInfo.Name)).
					Str("network_container", netContainerID).
					Msg("Unable to resolve network container")
			} else {
				// Docker accepts the inspect name with its leading slash, and
				// Podman rejects it, so the name is written without it.
				containerInfo.HostConfig.NetworkMode = dockerContainer.NetworkMode(
					"container:" + container.NormalizeContainerName(parentResult.Container.Name),
				)
				clog.Debug().
					Str("container", container.NormalizeContainerName(containerInfo.Name)).
					Str("network_container", container.NormalizeContainerName(parentResult.Container.Name)).
					Msg("Resolved network container name")
			}
		}
	}

	// Rewrite volumes-from IDs to names while the sources still exist.
	c.SetVolumesFromDestinations(resolveVolumesFrom(ctx, api, clog, containerInfo))

	return c, nil
}

// resolveVolumesFrom replaces each volumes-from source ID in an inspected
// container's host config with that source container's name, and returns the
// sources' mount destinations.
//
// Docker reports volumes-from sources by ID. The replacement names them
// instead, so it still finds a source that an update has recreated under a new
// ID. A source that cannot be inspected keeps its ID and adds no destinations.
// A mode suffix such as :ro or :rw stays on its entry.
//
// Parameters:
//   - ctx: Context for cancellation and timeout control.
//   - api: Docker API client.
//   - clog: Logger for warn and debug output.
//   - containerInfo: Inspected container whose volumes-from entries are rewritten.
//
// Returns:
//   - []string: The cleaned mount destinations of the sources that were
//     inspected.
func resolveVolumesFrom(
	ctx context.Context,
	api dockerClient.APIClient,
	clog *zerolog.Logger,
	containerInfo *dockerContainer.InspectResponse,
) []string {
	if containerInfo.HostConfig == nil || len(containerInfo.HostConfig.VolumesFrom) == 0 {
		return nil
	}

	var destinations []string

	rewritten := slices.Clone(containerInfo.HostConfig.VolumesFrom)
	containerName := container.NormalizeContainerName(containerInfo.Name)

	for i, spec := range rewritten {
		name, mode := container.ParseVolumesFromSpec(spec)
		if name == "" {
			continue
		}

		sourceResult, err := api.ContainerInspect(
			ctx,
			name,
			dockerClient.ContainerInspectOptions{},
		)
		if err != nil {
			// Leave the stored ID so create fails with a clear missing-container
			// error instead of inventing a name.
			clog.Warn().
				Err(err).
				Str("container", containerName).
				Str("volumes_from", name).
				Msg("Unable to resolve volumes-from container")

			continue
		}

		resolved := container.NormalizeContainerName(sourceResult.Container.Name)
		if mode != "" {
			// Keep :ro/:rw/SELinux flags from the original spec.
			resolved = resolved + ":" + mode
		}

		rewritten[i] = resolved
		clog.Debug().
			Str("container", containerName).
			Str("volumes_from", resolved).
			Msg("Resolved volumes-from container name")

		for _, point := range sourceResult.Container.Mounts {
			destinations = append(destinations, path.Clean(point.Destination))
		}
	}

	containerInfo.HostConfig.VolumesFrom = rewritten

	return destinations
}

// cloneImageInspect returns an independent copy of image inspect metadata.
//
// Slice and nested pointer fields are duplicated so the cached original stays
// read-only for other containers.
//
// Parameters:
//   - src: Cached inspect response, or nil.
//
// Returns:
//   - *dockerImage.InspectResponse: Isolated copy, or nil when src is nil.
func cloneImageInspect(src *dockerImage.InspectResponse) *dockerImage.InspectResponse {
	if src == nil {
		return nil
	}

	dst := *src
	dst.RepoTags = slices.Clone(src.RepoTags)
	dst.RepoDigests = slices.Clone(src.RepoDigests)
	dst.RootFS.Layers = slices.Clone(src.RootFS.Layers)
	dst.Manifests = slices.Clone(src.Manifests)

	if src.Config != nil {
		cfg := *src.Config
		cfg.Env = slices.Clone(src.Config.Env)
		cfg.Cmd = slices.Clone(src.Config.Cmd)
		cfg.Entrypoint = slices.Clone(src.Config.Entrypoint)
		cfg.OnBuild = slices.Clone(src.Config.OnBuild)
		cfg.Shell = slices.Clone(src.Config.Shell)
		cfg.Labels = maps.Clone(src.Config.Labels)
		cfg.Volumes = maps.Clone(src.Config.Volumes)
		cfg.ExposedPorts = maps.Clone(src.Config.ExposedPorts)

		if src.Config.Healthcheck != nil {
			health := *src.Config.Healthcheck
			health.Test = slices.Clone(src.Config.Healthcheck.Test)
			cfg.Healthcheck = &health
		}

		dst.Config = &cfg
	}

	if src.GraphDriver != nil {
		driver := *src.GraphDriver
		driver.Data = maps.Clone(src.GraphDriver.Data)
		dst.GraphDriver = &driver
	}

	if src.Descriptor != nil {
		desc := *src.Descriptor
		dst.Descriptor = &desc
	}

	if src.Identity != nil {
		identity := *src.Identity
		dst.Identity = &identity
	}

	return &dst
}

// stopSourceContainer stops the specified container using the Docker API's StopContainer method.
//
// It checks if the container is running, sends the configured stop signal (defaulting to SIGTERM if unset),
// and waits for the specified timeout for graceful shutdown, forcing termination with SIGKILL if necessary.
//
// Parameters:
//   - ctx: Context for cancellation and timeout control.
//   - api: Docker API client for interacting with the Docker daemon.
//   - sourceContainer: Container object to stop, containing metadata like name and ID.
//   - timeout: Duration to wait for graceful shutdown before forcing termination with SIGKILL.
//
// Returns:
//   - error: Non-nil if stopping the container fails, including a not-found error when the container no
//     longer exists. Nil on successful completion.
func stopSourceContainer(log *zerolog.Logger,
	ctx context.Context,
	api dockerClient.APIClient,
	sourceContainer *container.Container,
	timeout time.Duration,
) error {
	clogVal := log.With().
		Str("container", sourceContainer.Name()).
		Str("id", sourceContainer.ID().ShortID()).
		Logger()
	clog := &clogVal

	// Check if the container is running to determine if a stop operation is needed.
	if !sourceContainer.IsRunning() {
		// Log that the container is not running, so no stop attempt is required.
		clog.Debug().Msg("Container is not running, no stop operation needed")

		return nil
	}

	// A stop timeout set on the container takes precedence over the passed one.
	// A timeout of 0 is valid in Docker (means no grace period - immediate SIGKILL after stop signal).
	effectiveTimeout := sourceContainer.StopTimeout(timeout)

	signal := sourceContainer.StopSignal()

	// Log the stop attempt with the signal and configured timeout for clarity.
	message := logging.StoppingContainer
	if sourceContainer.RestartsForAnother() {
		message = logging.StoppingLinkedContainer
	}

	clog.Info().
		Str("signal", signal).
		Dur("timeout", effectiveTimeout).
		Msg(message)

	// Record the start time to measure elapsed duration for the stop operation.
	startTime := time.Now()

	// Convert timeout from time.Duration to seconds for Docker API's StopContainer.
	timeoutSeconds := int(effectiveTimeout / time.Second)

	// Call the Docker API's StopContainer with the stop signal and timeout in seconds.
	// The API sends the signal (SIGTERM or custom), waits for the timeout, and sends SIGKILL if needed.
	_, err := api.ContainerStop(
		ctx,
		string(sourceContainer.ID()),
		dockerClient.ContainerStopOptions{
			Signal:  signal,
			Timeout: &timeoutSeconds,
		},
	)
	if err != nil {
		// The container was removed before it could be stopped. Report that
		// so callers can tell it apart from a container this call stopped.
		if cerrdefs.IsNotFound(err) {
			clog.Debug().
				Dur("elapsed", time.Since(startTime)).
				Msg("Container not found during stop")

			return fmt.Errorf("%w: %w", errStopContainerFailed, err)
		}

		// Log the failure with elapsed time and error details for debugging.
		clog.Error().
			Err(err).
			Dur("elapsed", time.Since(startTime)).
			Msg("Failed to stop container")
		// Wrap the error with a specific Watchtower error type for consistent error handling.
		return fmt.Errorf("%w: %w", errStopContainerFailed, err)
	}

	// Log successful stop with elapsed time to confirm the operation's duration.
	clog.Debug().
		Dur("elapsed", time.Since(startTime)).
		Msg("Container stopped successfully")

	return nil
}

// stopAndRemoveSourceContainer stops and removes the specified container using the Docker API.
//
// It first stops the container if running, then removes it with optional volume cleanup.
// When HostConfig.AutoRemove is set, Docker removes a running container itself once it
// exits, so for such a container it waits up to 1 minute after the stop for that removal,
// ending the wait 10 seconds before the deadline of ctx. It removes the container itself
// when that removal or the wait fails and when the wait ends without the removal. When
// its own removal call fails, it still counts the container as removed once the daemon
// finishes removing it. It waits up to 1 minute for that, which can outlast the deadline
// of ctx. A container the daemon failed to remove gets one more forced removal. Either
// way, the name is free when it returns.
//
// Parameters:
//   - ctx: Context for cancellation and timeout control.
//   - api: Docker API client for interacting with the Docker daemon.
//   - sourceContainer: Container object to stop and remove, containing metadata like name and ID.
//   - timeout: Duration to wait for graceful shutdown before forcing termination with SIGKILL.
//   - removeVolumes: Boolean indicating whether to remove associated volumes during container removal.
//
// Returns:
//   - error: Non-nil if stopping or removing the container fails. A not-found error means the container was
//     gone before this call stopped or removed it. Nil on successful completion, including a container that
//     disappeared after this call stopped it.
func stopAndRemoveSourceContainer(log *zerolog.Logger,
	ctx context.Context,
	api dockerClient.APIClient,
	sourceContainer *container.Container,
	timeout time.Duration,
	removeVolumes bool,
) error {
	clogVal := log.With().
		Str("container", sourceContainer.Name()).
		Str("id", sourceContainer.ID().ShortID()).
		Logger()
	clog := &clogVal

	// The stop returns before Docker removes a running AutoRemove container,
	// which keeps its name until then. A wait registered before the stop
	// cannot miss that removal. Docker wakes the wait only once it has also
	// released the container's volumes.
	removedOnStop := sourceContainer.RemovedOnStop()

	var (
		wait   dockerClient.ContainerWaitResult
		waited bool
	)

	if removedOnStop {
		waitCtx, cancel := context.WithCancel(ctx)

		// The Docker client sends a wait's outcome on one of its channels and
		// blocks until it is read, so a wait this call leaves unread is
		// canceled and drained in the background.
		defer func() {
			cancel()

			if !waited {
				go func() {
					select {
					case <-wait.Result:
					case <-wait.Error: //nolint:errcheck // The wait was canceled, so its error has no use.
					}
				}()
			}
		}()

		// The call returns once the daemon accepts the wait. A daemon that
		// does not accept it in time gets the wait canceled, which leaves the
		// removal to the client without limiting a wait the daemon accepted.
		registration := time.AfterFunc(waitRegistrationTimeout, cancel)

		wait = api.ContainerWait(waitCtx, string(sourceContainer.ID()), dockerClient.ContainerWaitOptions{
			Condition: dockerContainer.WaitConditionRemoved,
		})

		registration.Stop()
	}

	// Stop the container first.
	err := stopSourceContainer(log, ctx, api, sourceContainer, timeout)
	if err != nil {
		return err
	}

	if removedOnStop {
		// The wait ends early enough to leave the client's own removal time
		// before the caller's deadline.
		limit := autoRemoveTimeout
		if deadline, ok := ctx.Deadline(); ok {
			limit = min(limit, time.Until(deadline)-autoRemoveReserve)
		}

		// The explicit removal below handles every other outcome. It counts a
		// container Docker removed in the meantime as removed.
		select {
		case result := <-wait.Result:
			waited = true

			if result.Error == nil {
				clog.Debug().Msg("AutoRemove removed the container")

				return nil
			}

			clog.Debug().Str("error", result.Error.Message).Msg("AutoRemove failed to remove the container")
		case err := <-wait.Error:
			waited = true

			clog.Debug().Err(err).Msg("Failed to wait for AutoRemove to remove the container")
		case <-time.After(limit):
			clog.Debug().Msg("AutoRemove did not remove the container in time")
		}
	}

	// Proceed with explicit container removal, including volumes if specified.
	// Log the start of the removal process for tracking.
	clog.Debug().Msg("Initiating container removal")

	// Record start time for the removal operation to track its duration.
	startTime := time.Now()

	// Call the Docker API's ContainerRemove to delete the container, forcing termination of any
	// lingering processes (via SIGKILL if needed) and removing volumes if specified.
	_, err = api.ContainerRemove(
		ctx,
		string(sourceContainer.ID()),
		dockerClient.ContainerRemoveOptions{
			Force:         true,          // Ensure any lingering processes are terminated before removal.
			RemoveVolumes: removeVolumes, // Remove associated volumes if the parameter is true.
		},
	)

	if err != nil && !cerrdefs.IsNotFound(err) {
		err = settleRemoval(ctx, api, sourceContainer.ID(), removeVolumes, err)
		if err == nil {
			clog.Debug().
				Dur("elapsed", time.Since(startTime)).
				Msg("Container removed after its removal call failed")

			return nil
		}
	}

	if err != nil && !cerrdefs.IsNotFound(err) {
		// Log removal failure with elapsed time and error details, excluding cases where the container
		// was already removed by another process.
		clog.Error().
			Err(err).
			Dur("elapsed", time.Since(startTime)).
			Msg("Failed to remove container")
		// Wrap the error with a specific Watchtower error type for consistent error handling.
		return fmt.Errorf("%w: %w", errRemoveContainerFailed, err)
	}

	if cerrdefs.IsNotFound(err) {
		// A container this call stopped may already be gone, removed by another
		// process. A container that was not running was gone before this call
		// acted on it, so report that.
		if !sourceContainer.IsRunning() {
			clog.Debug().
				Dur("elapsed", time.Since(startTime)).
				Msg("Container not found during removal")

			return fmt.Errorf("%w: %w", errRemoveContainerFailed, err)
		}

		clog.Debug().
			Dur("elapsed", time.Since(startTime)).
			Msg("Container already removed by another process")

		return nil
	}

	// Log successful removal with elapsed time to confirm the operation's duration.
	clog.Debug().
		Dur("elapsed", time.Since(startTime)).
		Msg("Container removed successfully")

	return nil
}

// removalFinished reports whether Docker finishes removing a container.
//
// It waits up to 1 minute within ctx. A container Docker no longer knows counts
// as removed.
//
// Parameters:
//   - ctx: Context bounding the wait.
//   - api: Docker API client.
//   - id: ID of the container being removed.
//
// Returns:
//   - bool: True when the container is gone. False when Docker failed to
//     remove it or the wait failed or ran out of time.
func removalFinished(ctx context.Context, api dockerClient.APIClient, id container.ContainerID) bool {
	ctx, cancel := context.WithTimeout(ctx, autoRemoveTimeout)
	defer cancel()

	wait := api.ContainerWait(ctx, string(id), dockerClient.ContainerWaitOptions{
		Condition: dockerContainer.WaitConditionRemoved,
	})

	select {
	case result := <-wait.Result:
		return result.Error == nil
	case err := <-wait.Error:
		return cerrdefs.IsNotFound(err)
	}
}

// settleRemoval waits for the daemon to settle a removal call that failed.
//
// A removal call that ran out of time or conflicted may leave the daemon still
// removing the container, and a removal the daemon could not finish leaves the
// container dead. It waits up to 1 minute for a removal under way, or tries
// the forced removal of a dead container once more. The wait keeps the values
// of ctx but not its cancellation or deadline, since the failed call may have
// used them up.
//
// Parameters:
//   - ctx: The removal's context.
//   - api: Docker API client.
//   - containerID: ID of the container whose removal failed.
//   - removeVolumes: Whether the removal also removes anonymous volumes.
//   - cause: The failed removal call's error.
//
// Returns:
//   - error: Nil when the container is gone. Otherwise cause, joined with the
//     error of the inspect or of the second removal when either fails.
func settleRemoval(
	ctx context.Context,
	api dockerClient.APIClient,
	containerID container.ContainerID,
	removeVolumes bool,
	cause error,
) error {
	settleCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), autoRemoveTimeout)
	defer cancel()

	inspected, err := api.ContainerInspect(settleCtx, string(containerID), dockerClient.ContainerInspectOptions{})
	if err != nil {
		if cerrdefs.IsNotFound(err) {
			return nil
		}

		return errors.Join(cause, err)
	}

	if inspected.Container.State == nil {
		return cause
	}

	switch inspected.Container.State.Status {
	case dockerContainer.StateRemoving:
		if removalFinished(settleCtx, api, containerID) {
			return nil
		}

		return cause
	case dockerContainer.StateDead:
		_, err = api.ContainerRemove(settleCtx, string(containerID), dockerClient.ContainerRemoveOptions{
			Force:         true,
			RemoveVolumes: removeVolumes,
		})
		if err == nil || cerrdefs.IsNotFound(err) {
			return nil
		}

		return errors.Join(cause, err)
	case dockerContainer.StateCreated,
		dockerContainer.StateRunning,
		dockerContainer.StatePaused,
		dockerContainer.StateRestarting,
		dockerContainer.StateExited:
		return cause
	default:
		return cause
	}
}

// removeKeptVolumes removes the anonymous volumes that recreations of a
// removed container mounted by name.
//
// Docker and Podman remove only anonymous volumes with a container, while
// recreations mount these volumes by name. For a running container with the
// Docker AutoRemove option, it tries a volume still in use up to three times,
// 1 second apart, since Docker may still be releasing it. A volume that
// another container still uses, or that is already gone, stays as it is. The
// removals keep the values of ctx but not its cancellation or deadline and
// get 30 seconds. The function logs failures at debug level only.
//
// Parameters:
//   - log: Logger for the removals.
//   - ctx: The removal's context.
//   - api: Docker API client.
//   - removed: The container the client stopped and removed.
func removeKeptVolumes(log *zerolog.Logger,
	ctx context.Context,
	api dockerClient.APIClient,
	removed *container.Container,
) {
	kept := removed.KeptVolumes()
	if len(kept) == 0 {
		return
	}

	// The container is gone, so its volumes are removed even when its removal
	// used up the context.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), keptVolumeRemovalTimeout)
	defer cancel()

	clogVal := log.With().
		Str("container", removed.Name()).
		Str("id", removed.ID().ShortID()).
		Logger()
	clog := &clogVal

	// Without the image's labels, nothing tells a record the image supplies
	// apart from one a recreation wrote.
	if image := removed.ImageInfo(); image == nil || image.Config == nil {
		clog.Debug().Msg("Leaving kept volumes, since the image's labels are unknown")

		return
	}

	// Docker stops reporting a removed container before it releases the
	// container's volumes. When the client removed an AutoRemove container
	// itself, Docker's own removal may have just finished, with its volumes
	// still in use.
	attempts := 1
	if removed.RemovedOnStop() {
		attempts = keptVolumeRemovalAttempts
	}

	for _, volume := range kept {
		_, err := api.VolumeRemove(ctx, volume.Volume, dockerClient.VolumeRemoveOptions{Force: false})

		for attempt := 1; attempt < attempts && cerrdefs.IsConflict(err); attempt++ {
			select {
			case <-ctx.Done():
			case <-time.After(keptVolumeRetryDelay):
			}

			if ctx.Err() != nil {
				break
			}

			_, err = api.VolumeRemove(ctx, volume.Volume, dockerClient.VolumeRemoveOptions{Force: false})
		}

		switch {
		case err == nil:
			clog.Debug().Str("volume", volume.Volume).Msg("Removed kept volume")
		case cerrdefs.IsNotFound(err):
			clog.Debug().Str("volume", volume.Volume).Msg("Kept volume already removed")
		default:
			clog.Debug().Err(err).Str("volume", volume.Volume).Msg("Failed to remove kept volume")
		}
	}
}

// buildListFilterArgs builds filter arguments for retrieving container states.
//
// It uses client options to determine which statuses to include.
//
// Parameters:
//   - opts: Client options for filtering.
//   - isPodman: Whether the runtime is Podman.
//
// Returns:
//   - dockerClient.Filters: Arguments for filtering Docker containers
func buildListFilterArgs(opts ClientOptions, isPodman bool) dockerClient.Filters {
	statuses := []string{"running"}

	if opts.IncludeStopped {
		for _, state := range container.StoppedStates() {
			statuses = append(statuses, string(state))
		}
	}

	// Podman has no restarting state and rejects a restarting status filter,
	// which fails the whole list.
	if opts.IncludeRestarting && !isPodman {
		statuses = append(statuses, "restarting")
	}

	filterArgs := make(dockerClient.Filters)

	for _, status := range statuses {
		filterArgs.Add("status", status)
	}

	return filterArgs
}
