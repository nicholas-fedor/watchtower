package container

import (
	"maps"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog"

	dockerContainer "github.com/moby/moby/api/types/container"
	dockerImage "github.com/moby/moby/api/types/image"

	composeLabels "github.com/nicholas-fedor/watchtower/internal/compose/labels"
	"github.com/nicholas-fedor/watchtower/internal/container/labels"
)

// Container represents a running Docker container managed by Watchtower.
//
// It stores state and metadata for container operations such as updates and
// lifecycle hooks.
type Container struct {
	// containerInfo is the container's inspect data. A change replaces it with
	// an updated copy, so inspect data a caller already holds never changes.
	containerInfo *dockerContainer.InspectResponse
	// scannedConfig is the container's own configuration, without the changes
	// for its replacement. It is nil when the inspect data has none.
	scannedConfig *dockerContainer.Config
	// imageInfo is the image's inspect data, or nil when the image could not be
	// inspected.
	imageInfo *dockerImage.InspectResponse
	// log is the process logger for the container's messages. Logger returns a
	// no-op logger when it is nil.
	log *zerolog.Logger
	// normalizedName is the container name without its leading slash.
	normalizedName string
	// imageName is the image reference with its tag. It is resolved when the
	// container is built and replaced by SetImageName.
	imageName string
	// scannedImageName is the container's own image reference, without the
	// changes for its replacement.
	scannedImageName string
	// replacementImage is the ID of the image that an update of the container
	// must use, or empty when it uses the one its image name refers to.
	replacementImage ImageID
	// volumesFromDestinations holds the cleaned mount destinations of the
	// containers its volumes-from names, as they were when it was listed.
	volumesFromDestinations []string
	// mu guards containerInfo, imageName, replacementImage,
	// volumesFromDestinations, leftStopped, LinkedToRestarting, Rebinding, and
	// Stale.
	mu sync.RWMutex
	// leftStopped reports whether Watchtower stopped the container while it ran
	// and then failed to start it again.
	leftStopped bool
	// LinkedToRestarting reports whether the container restarts because a
	// container it depends on restarts.
	LinkedToRestarting bool
	// Rebinding reports whether Watchtower recreates the container without an
	// update, to bind it to a recreated container whose network it joins or
	// that it has a legacy link to. A rebound container keeps its image and
	// its running state and doesn't run lifecycle hooks.
	Rebinding bool
	// Stale reports whether the container's image is out of date and the
	// container is to be updated.
	Stale bool
}

// Change is a change to a container that the Docker daemon reported.
type Change struct {
	// ID is the ID of the container.
	ID ContainerID
	// Started is true when the container started and false for every other
	// change.
	Started bool
}

// Constants for container operations.
const (
	// watchtowerOldPrefix starts the name a self-update gives the Watchtower
	// container it replaces.
	watchtowerOldPrefix = "watchtower-old-"

	// orchestratorPrefix starts the name of the ephemeral orchestrator of a
	// self-update.
	orchestratorPrefix = "watchtower-orchestrator-"

	// replacedInfix joins the name and short ID of a container that was
	// running in the name it takes once it steps aside for its replacement.
	replacedInfix = "-replaced-"

	// replacedStoppedInfix joins the name and short ID of a container that was
	// not running in the name it takes once it steps aside for its
	// replacement.
	replacedStoppedInfix = "-replaced-stopped-"

	// replacementInfix joins a container's name and short ID in the name its
	// replacement takes until the container steps aside.
	replacementInfix = "-replacement-"

	// TemporaryNamePattern matches the names an update gives a container and
	// its replacement while it replaces the container, in the regular
	// expression syntax of the daemon's name filter.
	TemporaryNamePattern = `(` + replacedInfix + `|` + replacedStoppedInfix + `|` + replacementInfix + `)` +
		shortIDPattern + `$`

	// shortIDPattern matches the short container ID that ends a temporary
	// name.
	shortIDPattern = `[0-9a-f]{12}`
)

// replacementNamePattern matches the name [Container.ReplacementName] gives a
// replacement and captures the replaced container's name and short ID.
var replacementNamePattern = regexp.MustCompile(`^(.+)` + replacementInfix + `(` + shortIDPattern + `)$`)

// nopLog returns a fresh discarded logger for optional construction and fallbacks.
// It is not a package-level logger store: each call allocates a new Nop instance.
func nopLog() *zerolog.Logger {
	n := zerolog.Nop()

	return &n
}

// NewContainer creates a new Container instance with the specified metadata.
//
// The resolved image name is cached so later ImageName calls do not recompute it.
//
// Parameters:
//   - log: Process logger. A nop logger is used when nil.
//   - containerInfo: Docker container metadata.
//   - imageInfo: Docker image metadata.
//
// Returns:
//   - *Container: Initialized container instance.
func NewContainer(
	log *zerolog.Logger,
	containerInfo *dockerContainer.InspectResponse,
	imageInfo *dockerImage.InspectResponse,
) *Container {
	if log == nil {
		log = nopLog()
	}

	name := ""
	if containerInfo != nil {
		name = containerInfo.Name
	}
	// Initialize with default state.
	c := &Container{
		LinkedToRestarting: false,
		Rebinding:          false,
		Stale:              false,
		normalizedName:     NormalizeContainerName(name),
		containerInfo:      containerInfo,
		imageInfo:          imageInfo,
		log:                log,
	}
	if containerInfo != nil {
		c.scannedConfig = containerInfo.Config
	}

	// Cache the resolved image name at construct time.
	c.imageName = c.resolveImageName()
	c.scannedImageName = c.imageName

	return c
}

// NamePattern returns the regular expression that matches the whole container
// name passed in, in the syntax of the daemon's name filter.
//
// Parameters:
//   - name: The container's name, without a leading slash.
//
// Returns:
//   - string: The pattern, with any regular expression characters in the name
//     quoted.
func NamePattern(name string) string {
	// Docker matches the filter against the name with and without its leading
	// slash, and Podman before version 4.4 matches it against the name without
	// the slash. The pattern leaves out the slash, and its anchors keep it from
	// matching longer names.
	return "^" + regexp.QuoteMeta(name) + "$"
}

// IsLinkedToRestarting returns whether the container is linked to a restarting container.
//
// Returns:
//   - bool: True if linked, false otherwise.
func (c *Container) IsLinkedToRestarting() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()

	return c.LinkedToRestarting
}

// SetLinkedToRestarting sets the linked-to-restarting state.
//
// Parameters:
//   - value: New state value.
func (c *Container) SetLinkedToRestarting(value bool) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.LinkedToRestarting = value
}

// IsRebinding reports whether Watchtower recreates the container without an
// update, to bind it to a recreated container whose network it joins or that
// it has a legacy link to.
//
// Returns:
//   - bool: True when the container is to be rebound.
func (c *Container) IsRebinding() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()

	return c.Rebinding
}

// SetRebinding sets whether Watchtower recreates the container without an
// update, to bind it to a recreated container whose network it joins or that
// it has a legacy link to.
//
// Parameters:
//   - value: New state value.
func (c *Container) SetRebinding(value bool) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.Rebinding = value
}

// IsLeftStopped reports whether Watchtower stopped the container while it ran
// and then failed to start it again.
//
// Returns:
//   - bool: True when the container should run but doesn't.
func (c *Container) IsLeftStopped() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()

	return c.leftStopped
}

// SetLeftStopped sets whether Watchtower stopped the container while it ran and
// then failed to start it again.
//
// Parameters:
//   - value: New state value.
func (c *Container) SetLeftStopped(value bool) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.leftStopped = value
}

// KeepsAnonymousVolumes reports whether the container's replacement mounts its
// anonymous volumes, so removing the container must keep them.
//
// A container recreated because of another container keeps them. A running
// container with AutoRemove set keeps none, because the daemon removes its
// anonymous volumes when it removes the stopped container. Mounting one by
// name would create a new, empty named volume.
//
// Returns:
//   - bool: True when the replacement mounts the container's anonymous volumes.
func (c *Container) KeepsAnonymousVolumes() bool {
	return c.RestartsForAnother() && !c.RemovedOnStop()
}

// VolumesFromDestinations returns the mount destinations of the containers
// its volumes-from names, as they were when the container was listed.
//
// They tell the volumes the container got from those containers from its own,
// even after one of them is recreated with other volumes.
//
// Returns:
//   - []string: The cleaned destinations, empty when none were recorded.
func (c *Container) VolumesFromDestinations() []string {
	c.mu.RLock()
	defer c.mu.RUnlock()

	return c.volumesFromDestinations
}

// SetVolumesFromDestinations records the mount destinations of the containers
// its volumes-from names.
//
// Parameters:
//   - destinations: The cleaned destinations.
func (c *Container) SetVolumesFromDestinations(destinations []string) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.volumesFromDestinations = destinations
}

// RemovedOnStop reports whether the daemon removes the container, with its
// anonymous volumes, once it stops.
//
// That happens to a running container with AutoRemove set. A created or
// exited one stays until it is removed.
//
// Returns:
//   - bool: True when stopping the container removes it.
func (c *Container) RemovedOnStop() bool {
	info := c.ContainerInfo()

	return info != nil && info.HostConfig != nil && info.HostConfig.AutoRemove && c.IsRunning()
}

// IsStale returns whether the container's image is outdated.
//
// Returns:
//   - bool: True if stale, false otherwise.
func (c *Container) IsStale() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()

	return c.Stale
}

// SetStale marks the container as having an outdated image.
//
// Parameters:
//   - value: New stale value.
func (c *Container) SetStale(value bool) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.Stale = value
}

// ToRestart determines if the container should be restarted.
//
// Returns:
//   - bool: True if the container is stale or restarts because of another
//     container, false otherwise.
func (c *Container) ToRestart() bool {
	return c.IsStale() || c.RestartsForAnother()
}

// RestartsForAnother reports whether the container is recreated because of
// another container rather than for an update of its own.
//
// It is linked to a restarting container or rebound to the network namespace
// of a recreated one.
//
// Returns:
//   - bool: True when another container causes the recreation.
func (c *Container) RestartsForAnother() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()

	return c.LinkedToRestarting || c.Rebinding
}

// SetReplacementImage records the image that an update of the container must
// use.
//
// Parameters:
//   - id: ID of the image, or empty to use the one that the image name refers
//     to.
func (c *Container) SetReplacementImage(id ImageID) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.replacementImage = id
}

// DiscardUpdate drops the image, image name and labels that an update set for
// the container's replacement.
//
// A replacement created afterward has the container's own labels and image name.
// Changes to the container's network are kept.
func (c *Container) DiscardUpdate() {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.replacementImage = ""

	if c.scannedConfig == nil {
		return
	}

	c.replaceInspectLocked(func(info *dockerContainer.InspectResponse) {
		info.Config.Image = c.scannedConfig.Image
		info.Config.Labels = c.scannedConfig.Labels
	})

	c.imageName = c.scannedImageName
}

// ReplacementImage returns the ID of the image that the container's replacement
// must run, whatever image its image name refers to by then.
//
// A container recreated because of another container keeps the image it runs.
// An updated one gets the image a Git rebuild built for it or the image that
// the image signature policy accepted. Another build or pull can move the image
// name to a different image before the replacement is created.
//
// Returns:
//   - ImageID: The image ID, or empty when the replacement runs the image that
//     the image name refers to.
func (c *Container) ReplacementImage() ImageID {
	// The container's own inspect data has the running image's ID even when the
	// image inspect failed.
	if info := c.ContainerInfo(); info != nil && c.RestartsForAnother() {
		return ImageID(info.Image)
	}

	c.mu.RLock()
	defer c.mu.RUnlock()

	return c.replacementImage
}

// ContainerInfo returns the full Docker container metadata.
//
// Returns:
//   - *dockerContainer.InspectResponse: Container metadata.
func (c *Container) ContainerInfo() *dockerContainer.InspectResponse {
	c.mu.RLock()
	defer c.mu.RUnlock()

	return c.containerInfo
}

// ID returns the unique identifier of the container.
//
// Returns:
//   - ContainerID: Container ID.
func (c *Container) ID() ContainerID {
	info := c.ContainerInfo()

	if info == nil {
		return ""
	}

	return ContainerID(info.ID)
}

// IsRunning checks if the container is currently running.
//
// Returns:
//   - bool: True if running, false otherwise.
func (c *Container) IsRunning() bool {
	info := c.ContainerInfo()

	if info == nil || info.State == nil {
		return false
	}

	return info.State.Running
}

// StartedAt returns when the container last started, as the daemon records it.
//
// Returns:
//   - time.Time: The start time.
//   - bool: False when the container has never started or the time cannot be
//     read.
func (c *Container) StartedAt() (time.Time, bool) {
	info := c.ContainerInfo()
	if info == nil || info.State == nil {
		return time.Time{}, false
	}

	started, err := time.Parse(time.RFC3339Nano, info.State.StartedAt)
	if err != nil || started.IsZero() {
		return time.Time{}, false
	}

	return started, true
}

// CreatedAt returns the container's creation time, as the daemon records it.
//
// Returns:
//   - time.Time: The creation time.
//   - bool: False when the time is unset or unreadable.
func (c *Container) CreatedAt() (time.Time, bool) {
	info := c.ContainerInfo()
	if info == nil {
		return time.Time{}, false
	}

	created, err := time.Parse(time.RFC3339Nano, info.Created)
	if err != nil || created.IsZero() {
		return time.Time{}, false
	}

	return created, true
}

// IsRestarting checks if the container is currently restarting.
//
// Returns:
//   - bool: True if restarting, false otherwise.
func (c *Container) IsRestarting() bool {
	info := c.ContainerInfo()

	if info == nil || info.State == nil {
		return false
	}

	return info.State.Restarting
}

// IsPaused reports whether the container is paused.
//
// A paused container also reports itself as running.
//
// Returns:
//   - bool: True if paused, false otherwise.
func (c *Container) IsPaused() bool {
	info := c.ContainerInfo()

	if info == nil || info.State == nil {
		return false
	}

	return info.State.Paused
}

// IsCreated checks if the container is in the Docker "created" state,
// meaning it was successfully created but never started.
//
// Returns:
//   - bool: True if the container is in created state, false otherwise.
func (c *Container) IsCreated() bool {
	info := c.ContainerInfo()

	if info == nil || info.State == nil {
		return false
	}

	return info.State.Status == dockerContainer.StateCreated
}

// IsStopped reports whether the container is in one of the stopped states.
//
// Returns:
//   - bool: True if the container is in the created or exited state.
func (c *Container) IsStopped() bool {
	info := c.ContainerInfo()

	if info == nil || info.State == nil {
		return false
	}

	return slices.Contains(StoppedStates(), info.State.Status)
}

// IsBeingRemoved reports whether the daemon is removing the container or
// failed to remove it.
//
// Such a container cannot be started again. The daemon removes a dead one when
// it restarts.
//
// Returns:
//   - bool: True in the removing or dead state, false otherwise.
func (c *Container) IsBeingRemoved() bool {
	info := c.ContainerInfo()

	if info == nil || info.State == nil {
		return false
	}

	return IsRemovalState(info.State.Status)
}

// Name returns the normalized name of the container.
//
// Returns:
//   - string: Normalized container name.
func (c *Container) Name() string {
	return c.normalizedName
}

// OldWatchtowerName returns the name a self-update gives this Watchtower container
// before its replacement takes the original name.
//
// The name is "watchtower-old-" followed by the container's short ID and its
// name.
//
// Returns:
//   - string: The container's old name.
func (c *Container) OldWatchtowerName() string {
	return c.RetiredWatchtowerName() + "-" + c.Name()
}

// RetiredWatchtowerName returns an old name for this Watchtower container that
// doesn't include its original name, so the container can't take that name back.
//
// Returns:
//   - string: "watchtower-old-" followed by the container's short ID.
func (c *Container) RetiredWatchtowerName() string {
	return watchtowerOldPrefix + c.ID().ShortID()
}

// NameBeforeSelfUpdate returns the name a Watchtower container had before it
// took the name [Container.OldWatchtowerName] gives it.
//
// Returns:
//   - string: The container's original name. Empty when its current name
//     doesn't include it.
//   - bool: True when the current name includes the original name, false
//     otherwise.
func (c *Container) NameBeforeSelfUpdate() (string, bool) {
	name, found := strings.CutPrefix(c.Name(), c.RetiredWatchtowerName()+"-")
	if !found || name == "" {
		return "", false
	}

	return name, true
}

// ReplacedName returns the name a container takes once it steps aside for
// its replacement.
//
// The name is the container's name followed by "-replaced-" and its short ID.
// A container that is not running gets "-replaced-stopped-" instead. The name
// then records whether the container ran before the update.
//
// Returns:
//   - string: The container's name while its replacement takes over.
func (c *Container) ReplacedName() string {
	if !c.IsRunning() {
		return c.Name() + replacedStoppedInfix + c.ID().ShortID()
	}

	return c.Name() + replacedInfix + c.ID().ShortID()
}

// NameBeforeReplacement returns the name a container had before it took the
// name [Container.ReplacedName] gives it.
//
// Returns:
//   - string: The container's own name, which is its current name when it
//     has no temporary name.
//   - bool: True when the container has its temporary name, false otherwise.
func (c *Container) NameBeforeReplacement() (string, bool) {
	if name, found := strings.CutSuffix(c.Name(), replacedStoppedInfix+c.ID().ShortID()); found {
		return name, true
	}

	return strings.CutSuffix(c.Name(), replacedInfix+c.ID().ShortID())
}

// StoppedBeforeReplacement reports whether a container's temporary name
// records that the container had stopped before it stepped aside for its
// replacement.
//
// Returns:
//   - bool: True for a name [Container.ReplacedName] gives a stopped
//     container, false otherwise.
func (c *Container) StoppedBeforeReplacement() bool {
	return strings.HasSuffix(c.Name(), replacedStoppedInfix+c.ID().ShortID())
}

// ReplacementName returns the name a replacement of the container takes while
// the container still has its own name.
//
// The name is the container's name followed by "-replacement-" and its short
// ID.
//
// Returns:
//   - string: The replacement's name until the container steps aside.
func (c *Container) ReplacementName() string {
	return c.Name() + replacementInfix + c.ID().ShortID()
}

// ReplacementOf returns the container that a container under the name
// [Container.ReplacementName] gives would replace.
//
// Returns:
//   - name: The replaced container's own name.
//   - shortID: The replaced container's short ID.
//   - found: True when the container has a replacement's name.
//
//nolint:nonamedreturns // Same-type returns need names.
func (c *Container) ReplacementOf() (name, shortID string, found bool) {
	match := replacementNamePattern.FindStringSubmatch(c.Name())
	if match == nil {
		return "", "", false
	}

	return match[1], match[2], true
}

// ComposeService returns the Compose service that the container is a replica of.
//
// Returns:
//   - string: The service name. Empty when the container has none or is a one-off
//     container, which has the service's label but can't stand for the service.
func (c *Container) ComposeService() string {
	info := c.ContainerInfo()
	if info == nil || info.Config == nil || c.IsOneOff() {
		return ""
	}

	return composeLabels.GetServiceName(info.Config.Labels)
}

// ComposeReplacement describes a container that Compose created to replace
// another one and that still has its temporary name.
//
// Returns:
//   - composeLabels.Replacement: The container's final name and which container
//     it replaces.
//   - bool: False when the container isn't a replacement or already has its
//     final name.
func (c *Container) ComposeReplacement() (composeLabels.Replacement, bool) {
	info := c.ContainerInfo()
	if info == nil || info.Config == nil {
		return composeLabels.Replacement{}, false
	}

	return composeLabels.ParseReplacement(c.Name(), info.Config.Labels)
}

// ImageID returns the ID of the container's image.
//
// Returns:
//   - ImageID: Image ID or empty string if imageInfo is nil.
func (c *Container) ImageID() ImageID {
	if c.imageInfo == nil {
		return ""
	}

	return ImageID(c.imageInfo.ID)
}

// RunsImageOf reports whether the container runs the image that another
// container runs.
//
// It compares the image IDs of the two container inspects, so it also works
// for a container whose image the daemon no longer has.
//
// Parameters:
//   - other: The container to compare with.
//
// Returns:
//   - bool: True when both containers run the same image. False when either
//     image ID is unknown.
func (c *Container) RunsImageOf(other *Container) bool {
	info, otherInfo := c.ContainerInfo(), other.ContainerInfo()
	if info == nil || otherInfo == nil || info.Image == "" {
		return false
	}

	return info.Image == otherInfo.Image
}

// HasWrongImage reports whether the container uses a different image from the
// one Watchtower had to create it from.
//
// Returns:
//   - bool: True when the container's label names another image. False without
//     that label.
func (c *Container) HasWrongImage() bool {
	info := c.ContainerInfo()

	// The value counts even when the image has the same label. An image could
	// otherwise hide the mismatch by supplying that label itself.
	required, ok := labelValue(info, labels.ReplacementImage)

	return ok && required != info.Image
}

// ImageName returns the cached name of the container's image.
//
// The value is resolved once in NewContainer from the Zodiac label or Config.Image.
// When containerInfo is later cleared, the name is resolved again.
// Callers that already hold c.mu must use imageNameLocked.
//
// Returns:
//   - string: Image name (e.g., "alpine:latest").
func (c *Container) ImageName() string {
	if c == nil {
		return "unknown:latest"
	}

	c.mu.RLock()
	defer c.mu.RUnlock()

	return c.imageNameLocked()
}

// ScannedImageName returns the container's own image name.
//
// [Container.ImageName] returns another name once an update sets one for the
// container's replacement.
//
// Returns:
//   - string: Image name with a tag.
func (c *Container) ScannedImageName() string {
	return c.scannedImageName
}

// SetImageName updates Config.Image and the cached image name used by ImageName.
//
// It removes the Zodiac original-image label, which would take precedence over
// the new name in the container's replacement.
//
// An untagged name receives a ":latest" suffix so ImageName stays consistent
// with resolveImageName. Registry host ports are not treated as tags.
//
// Parameters:
//   - name: Image reference to store.
func (c *Container) SetImageName(name string) {
	if c == nil {
		return
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	normalized := ensureImageTag(name)

	// Keep Config.Image in sync so GetCreateConfig uses the pinned reference.
	if c.containerInfo != nil && c.containerInfo.Config != nil {
		c.replaceInspectLocked(func(info *dockerContainer.InspectResponse) {
			info.Config.Image = normalized

			// The label map is shared with inspect data that callers hold.
			info.Config.Labels = maps.Clone(info.Config.Labels)
			delete(info.Config.Labels, labels.ZodiacOriginalImage)
		})
	}

	c.imageName = normalized
}

// HasImageInfo indicates whether image metadata is available.
//
// Returns:
//   - bool: True if imageInfo is non-nil, false otherwise.
func (c *Container) HasImageInfo() bool {
	return c.imageInfo != nil
}

// ImageInfo returns the Docker image metadata.
//
// Returns:
//   - *dockerImage.InspectResponse: Image metadata or nil if unavailable.
func (c *Container) ImageInfo() *dockerImage.InspectResponse {
	return c.imageInfo
}

// Logger returns the container's process logger, or a discarded nop if unset.
func (c *Container) Logger() *zerolog.Logger {
	if c != nil && c.log != nil {
		return c.log
	}

	return nopLog()
}

// replaceInspectLocked replaces the container's inspect data with a copy that
// change modifies. Inspect data returned earlier by ContainerInfo is never
// changed, so callers can read it without holding the lock. change receives
// copies of Config and HostConfig, and must copy any map or slice in them
// before changing it. The caller must hold c.mu for writing, and the inspect
// data must not be nil.
//
// Parameters:
//   - change: Modifies the copy of the inspect data.
func (c *Container) replaceInspectLocked(change func(info *dockerContainer.InspectResponse)) {
	info := *c.containerInfo

	if info.Config != nil {
		config := *info.Config
		info.Config = &config
	}

	if info.HostConfig != nil {
		hostConfig := *info.HostConfig
		info.HostConfig = &hostConfig
	}

	change(&info)
	c.containerInfo = &info
}

// imageNameLocked returns the cached image name. The caller must hold c.mu.
func (c *Container) imageNameLocked() string {
	// Re-resolve when inspect data was cleared after construction.
	if c.containerInfo == nil {
		return c.resolveImageName()
	}

	return c.imageName
}

// resolveImageName computes the image name from the Zodiac label or Config.Image.
//
// An untagged name receives a ":latest" suffix. Missing config yields "unknown:latest".
//
// Returns:
//   - string: Image name with a tag (e.g., "alpine:latest").
func (c *Container) resolveImageName() string {
	// Prefer the Zodiac label for the image name. The registry in this name
	// receives the registry credentials.
	// The caller holds c.mu or is constructing the container, so the label
	// is read from the field rather than through ContainerInfo.
	imageName, ok := c.recordedLabelValue(c.containerInfo, labels.ZodiacOriginalImage)
	if !ok {
		if c.containerInfo == nil || c.containerInfo.Config == nil {
			c.Logger().Warn().
				Str("container", c.Name()).
				Msg("No container config available, using default image name")

			return "unknown:latest"
		}

		imageName = c.containerInfo.Config.Image

		// Podman names an untagged image by its bare ID in the container's
		// config. The ID with its "sha256:" prefix is not mistaken for a
		// repository name, which would get a tag.
		if imageName == strings.TrimPrefix(c.containerInfo.Image, "sha256:") {
			imageName = c.containerInfo.Image
		}
	}

	return ensureImageTag(imageName)
}

// ensureImageTag appends ":latest" when the reference has no tag.
//
// A colon in the registry host (for example "registry.example:5000/app") is
// not treated as a tag.
//
// Parameters:
//   - name: Image reference to normalize.
//
// Returns:
//   - string: Image name with a tag.
func ensureImageTag(name string) string {
	if name == "" {
		return "unknown:latest"
	}

	slash := strings.LastIndex(name, "/")
	if strings.Contains(name[slash+1:], ":") {
		return name
	}

	return name + ":latest"
}

// IsLocalBuild reports whether the Docker daemon built an image and has never
// pulled or pushed it.
//
// The daemon reports this record only with the containerd image store and
// Docker Engine API version 1.53 or later, so false does not mean the image
// came from a registry.
//
// Parameters:
//   - info: The image info, or nil.
//
// Returns:
//   - bool: True if the image's identity lists a build and no registry
//     location, false otherwise.
func IsLocalBuild(info *dockerImage.InspectResponse) bool {
	if info == nil || info.Identity == nil {
		return false
	}

	return len(info.Identity.Build) > 0 && len(info.Identity.Pull) == 0
}

// NormalizeContainerName trims the leading "/" from container names.
//
// Parameters:
//   - name: Container name, potentially with leading "/".
//
// Returns:
//   - string: Normalized name without leading "/".
func NormalizeContainerName(name string) string {
	return strings.TrimLeft(name, "/")
}

// IsOldContainer reports whether the container's runtime name (from Name()
// or raw inspect) indicates a predecessor renamed during Watchtower self-update.
// It trims any leading '/' (as Docker names have) and checks for the
// "watchtower-old-" prefix. Used for disambiguation in hostname
// fallback, forcing cleanup of old containers, skipping redundant renames,
// and suppressing notifs for self-cleanup of prior incarnations.
//
// Parameters:
//   - name: The container name (may be empty, with or without leading '/').
//
// Returns:
//   - bool: true if the (normalized) name has the old- prefix.
func IsOldContainer(name string) bool {
	if name == "" {
		return false
	}

	n := strings.TrimLeft(name, "/")

	return strings.HasPrefix(n, watchtowerOldPrefix)
}

// OrchestratorName returns the name of the ephemeral orchestrator that replaces
// a Watchtower container.
//
// Parameters:
//   - sourceID: ID of the Watchtower container to replace.
//
// Returns:
//   - string: "watchtower-orchestrator-" followed by the full ID, which can't
//     collide as a short ID could.
func OrchestratorName(sourceID ContainerID) string {
	return orchestratorPrefix + string(sourceID)
}

// StoppedStates returns the states that the include-stopped configuration
// option and label add to updates.
//
// Returns:
//   - []dockerContainer.ContainerState: The created and exited states.
func StoppedStates() []dockerContainer.ContainerState {
	return []dockerContainer.ContainerState{dockerContainer.StateCreated, dockerContainer.StateExited}
}

// IsRemovalState reports whether a container state means the daemon is
// removing the container or failed to remove it.
//
// Parameters:
//   - state: The state the daemon reports for the container.
//
// Returns:
//   - bool: True for the removing and dead states, false otherwise.
func IsRemovalState(state dockerContainer.ContainerState) bool {
	return state == dockerContainer.StateRemoving || state == dockerContainer.StateDead
}

// HealthStatus returns a container's health status, with the same meaning on
// Docker and Podman.
//
// Parameters:
//   - info: The container's inspect data.
//
// Returns:
//   - dockerContainer.HealthStatus: The reported status. It is NoHealthcheck
//     for a container without an active health check and Starting while the
//     check has no result yet.
func HealthStatus(info *dockerContainer.InspectResponse) dockerContainer.HealthStatus {
	if info.State == nil || info.State.Health == nil {
		return dockerContainer.NoHealthcheck
	}

	var test []string
	if info.Config != nil && info.Config.Healthcheck != nil {
		test = info.Config.Healthcheck.Test
	}

	// Podman reports an empty status for a check that is turned off and for one
	// that has not run yet. Podman 4 also reports it for a container without a
	// health check. The configured test tells these cases apart.
	switch {
	case slices.Equal(test, []string{"NONE"}):
		return dockerContainer.NoHealthcheck
	case info.State.Health.Status != "":
		return info.State.Health.Status
	case len(test) == 0:
		return dockerContainer.NoHealthcheck
	default:
		return dockerContainer.Starting
	}
}
