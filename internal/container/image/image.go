package image

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/distribution/reference"
	"github.com/rs/zerolog"

	cerrdefs "github.com/containerd/errdefs"
	dockerImage "github.com/moby/moby/api/types/image"
	dockerClient "github.com/moby/moby/client"

	"github.com/nicholas-fedor/watchtower/internal/container"
	"github.com/nicholas-fedor/watchtower/internal/container/image/trust"
	"github.com/nicholas-fedor/watchtower/internal/container/oci"
	"github.com/nicholas-fedor/watchtower/internal/container/provenance"
	"github.com/nicholas-fedor/watchtower/internal/observability/logging"
	"github.com/nicholas-fedor/watchtower/internal/registry"
	"github.com/nicholas-fedor/watchtower/internal/registry/auth"
	"github.com/nicholas-fedor/watchtower/internal/registry/digest"
	"github.com/nicholas-fedor/watchtower/internal/registry/ratelimit"
	updateConfig "github.com/nicholas-fedor/watchtower/internal/settings/config/update"
)

// Warning strategies for HEAD request failures.
const (
	// warnAlways indicates warnings should always be logged for HEAD request failures.
	warnAlways WarningStrategy = "always"
	// warnNever indicates warnings should never be logged for HEAD request failures.
	warnNever WarningStrategy = "never"
	// warnAuto indicates warnings should be logged for HEAD request failures based on registry heuristics.
	warnAuto WarningStrategy = "auto"
)

// maxConcurrentPulls caps the image pulls that run at once against one
// registry host. Digest checks still run in parallel while their layer
// downloads stay within that cap.
const maxConcurrentPulls = 1

// localOnlyReason is the local check's reason for an image that the registry
// does not serve and that has no registry origin.
const localOnlyReason = "not served by registry"

// pullSlots serializes layer pulls per registry host.
var (
	pullSlotsMu sync.Mutex
	pullSlots   = map[string]chan struct{}{}
)

// Errors for image operations.
var (
	// ErrImageInUse indicates that a container, running or stopped, uses the image.
	ErrImageInUse = errors.New("image is used by a container")
	// ErrImageTagged indicates that the image has a tag that Watchtower doesn't manage.
	ErrImageTagged = errors.New("image has another tag")
	// errInspectImageFailed indicates a failure to inspect an image from the Docker daemon.
	errInspectImageFailed = errors.New("failed to inspect image")
	// errPullImageFailed indicates that Watchtower could not start a pull, such
	// as when its credentials cannot be loaded or the registry's rate limit
	// holds it back. A failure of the engine's pull is a [PullError] instead.
	errPullImageFailed = errors.New("failed to pull image")
	// errFailedToLoadPullOptions indicates pull options could not be resolved.
	errFailedToLoadPullOptions = errors.New("failed to load pull options")
	// errRemoveImageFailed indicates a failure to remove an image from the Docker host.
	errRemoveImageFailed = errors.New("failed to remove image")
)

// nopLog returns a fresh discarded logger for optional construction and fallbacks.
// Each call allocates a new Nop instance.
func nopLog() *zerolog.Logger {
	n := zerolog.Nop()

	return &n
}

// IsImagePinnedByDigest reports whether imageName is an immutable digest reference.
//
// It matches bare digests (sha256:...) and repository-qualified digests
// (repo@sha256:...), consistent with Config.Image / ImageName(log, ) for digest-pinned
// containers. Tag references such as nginx:latest are not pinned.
//
// This is the shared pin-detection primitive used by pull/check paths and by the
// update flow after image-name resolution.
//
// Parameters:
//   - imageName: Image name from ImageName(log, ) or Config.Image.
//
// Returns:
//   - bool: True if the image is digest-pinned, false otherwise.
func IsImagePinnedByDigest(imageName string) bool {
	if imageName == "" {
		return false
	}

	// Bare content digests used as image names.
	if strings.HasPrefix(imageName, "sha256:") {
		return true
	}

	ref, err := reference.ParseDockerRef(imageName)
	if err != nil {
		// Parse can fail on some edge forms. Still treat explicit @sha256 as pinned.
		return strings.Contains(imageName, "@sha256:")
	}

	_, digested := ref.(reference.Digested)

	return digested
}

// WarningStrategy defines the policy for logging warnings when HEAD requests fail during image pulls.
//
// It allows configuration of verbosity:
//   - "always" logs all failures
//   - "never" suppresses them
//   - "auto" delegates to registry-specific logic (e.g., WarnOnAPIConsumption).
type WarningStrategy string

// Client manages image-related operations for Watchtower.
//
// It uses a Docker API client for image tasks.
// Client performs image inspect, pull, and stale checks.
type Client struct {
	api dockerClient.APIClient
	log *zerolog.Logger
	// daemonInfo shares Docker Info and mirrors across check and pull paths.
	daemonInfo *daemonInfoCache
	// session is the registry session whose settings and limiter serve pulls,
	// digest checks and image age requests. It is nil for a client that makes
	// no registry requests.
	session *auth.Session
	// signatures is the image signature policy that new images are checked
	// against, or nil without one.
	signatures *trust.Policy
}

// PullError reports that the container engine could not pull an image.
//
// Its message names the engine and gives the engine's own error, so a reader
// can tell it apart from a failure of Watchtower's own registry requests.
type PullError struct {
	// Err is the error the engine returned.
	Err error
	// Image is the image the engine was asked to pull.
	Image string
	// Podman is true when the engine is Podman. The caller that knows the
	// engine sets it.
	Podman bool
}

// Engine names the container engine that failed the pull.
//
// Returns:
//   - string: "Podman" or "Docker".
func (e *PullError) Engine() string {
	if e.Podman {
		return "Podman"
	}

	return "Docker"
}

// Error returns the engine's name, the image and the engine's error.
//
// Returns:
//   - string: The error message.
func (e *PullError) Error() string {
	return e.Engine() + " could not pull " + e.Image + ": " + e.Err.Error()
}

// Unwrap returns the engine's error.
//
// Returns:
//   - error: The error the engine returned.
func (e *PullError) Unwrap() error { return e.Err }

// NewClient creates a new Client instance.
//
// The client shares the process-wide Docker Info cache used for registry mirrors.
//
// Parameters:
//   - api: Docker API used for image operations.
//   - log: Logger for debug output.
//   - session: Registry session for the client's registry requests, or nil
//     for a client that makes none.
//   - signatures: Image signature policy for the client's staleness checks,
//     or nil without one.
//
// Returns:
//   - Client: Initialized client for image operations.
func NewClient(
	api dockerClient.APIClient,
	log *zerolog.Logger,
	session *auth.Session,
	signatures *trust.Policy,
) Client {
	return Client{
		api:        api,
		log:        log,
		daemonInfo: sharedDaemonInfoCache,
		session:    session,
		signatures: signatures,
	}
}

// IsContainerStale determines if a container's image is outdated.
//
// It checks only the local image cache when no-pull applies or the daemon
// built the image without pushing or pulling it. A container created from the
// ID of its Git build is never stale, and neither is one with a digest-pinned
// image. Otherwise a registry digest that matches the running image reports it
// as current. For any other image, it pulls the tag and compares the result
// with the running image. An image the engine cannot find is current, unless
// the registry denied the digest check access to it.
// When a cooldown holds the update back, it returns false with a
// [CooldownError]. When the image signature policy blocks it, it returns
// false with a [SignatureError].
//
// Parameters:
//   - ctx: Context for operation control.
//   - sourceContainer: Container to check.
//   - policy: Update policy for the no-pull, cooldown and signature checks.
//   - warnOnHeadFailed: Strategy for logging warnings on HEAD request failures.
//
// Returns:
//   - bool: True if image is stale, false otherwise.
//   - container.ImageID: Latest image ID (or current if not pulled).
//   - string: Latest registry manifest digest (empty if unavailable).
//   - error: Non-nil if pull or inspection fails or cooldown defers the update.
func (c Client) IsContainerStale(
	ctx context.Context,
	sourceContainer *container.Container,
	policy updateConfig.Policy,
	warnOnHeadFailed WarningStrategy,
) (bool, container.ImageID, string, error) {
	clogVal := c.logger().With().
		Str("container", sourceContainer.Name()).
		Str("image", sourceContainer.ImageName()).
		Logger()
	clog := &clogVal

	if provenance.HasPinnedBuild(sourceContainer) {
		clog.Debug().Msg("Skipping update check for an image built from Git")

		return false, sourceContainer.ImageID(), "", nil
	}

	if reason := c.localCheckReason(ctx, sourceContainer, policy); reason != "" {
		return c.verifiedLocalStaleness(ctx, sourceContainer, policy, reason, clog)
	}

	// Pinned digests cannot receive tag-based updates.
	if IsImagePinnedByDigest(sourceContainer.ImageName()) {
		clog.Debug().Msg("Skipping update check for pinned digest image")

		return false, sourceContainer.ImageID(), "", nil
	}

	opts, err := registry.GetPullOptions(c.logger(), sourceContainer.ImageName())
	if err != nil {
		clog.Debug().
			Err(err).
			Msg("Failed to load authentication credentials")

		return false, sourceContainer.ImageID(), "", fmt.Errorf(
			"%w: %s: %w",
			errPullImageFailed,
			sourceContainer.ImageName(),
			err,
		)
	}

	match, remoteDigest, digestErr := c.compareRegistryDigest(ctx, sourceContainer, opts.RegistryAuth)

	switch {
	case errors.Is(digestErr, digest.ErrLocalOnlyImage):
		return c.verifiedLocalStaleness(ctx, sourceContainer, policy, localOnlyReason, clog)
	case ratelimit.Is(digestErr):
		clog.Debug().
			Err(digestErr).
			Msg("Registry rate limited digest check. Aborting pull")

		return false, sourceContainer.ImageID(), "", fmt.Errorf("digest check rate limited: %w", digestErr)
	case digestErr != nil:
		// The fallback pull reports its own failures, so this entry stays
		// out of notifications.
		headLevel := zerolog.DebugLevel
		if c.warnOnHeadFailed(sourceContainer, warnOnHeadFailed) {
			headLevel = zerolog.WarnLevel
		}

		clog.WithLevel(headLevel).
			Err(digestErr).
			Str("notify", "no").
			Msg("Digest retrieval failed, falling back to full pull")
	case match:
		// The running image is the registry's current image, so a local tag
		// that points elsewhere is not an update.
		clog.Debug().
			Str("latest_digest", remoteDigest).
			Msg("No update available")

		return false, sourceContainer.ImageID(), remoteDigest, nil
	default:
		clog.Debug().
			Str("latest_digest", remoteDigest).
			Msg("Digest mismatch, proceeding with pull")
	}

	stale, latestID, latestDigest, err := c.pullLatestImage(ctx, sourceContainer, opts, policy, remoteDigest, clog)

	// Moby reports a denied pull as not found, so a not-found pull fails the
	// check when the registry also denied the digest check access. It fails the
	// check too when Docker has deleted the running image, since the digest check
	// can't run without it. Otherwise the running image is current. The container
	// client sets the pull error's engine later, so this line logs the engine's
	// own error.
	pullErr, isPullError := errors.AsType[*PullError](err)
	if isPullError && cerrdefs.IsNotFound(pullErr.Err) && !errors.Is(digestErr, digest.ErrAccessDenied) &&
		sourceContainer.HasImageInfo() {
		clog.Debug().
			Err(pullErr.Err).
			Msg("Image not found in any registry - treating as up-to-date")

		return false, sourceContainer.ImageID(), "", nil
	}

	return stale, latestID, latestDigest, err
}

// CheckContainerUpdate reports whether a newer image is available without
// downloading image layers.
//
// A container created from the ID of its Git build has no update. When no-pull
// applies or the daemon built the image without pushing or pulling it, it
// inspects the local Docker cache only. Otherwise it compares the container's
// local digests against the registry (HEAD with GET fallback).
// Neither the cooldown nor the image signature policy is applied. Both are
// checked when an update is applied.
//
// Parameters:
//   - ctx: Context for operation control.
//   - sourceContainer: Container to check.
//   - policy: Update policy (NoPull, LabelPrecedence).
//
// Returns:
//   - bool: True if an update is available, false otherwise.
//   - container.ImageID: Latest local image ID when known (empty on remote-only mismatch).
//   - string: Latest registry manifest digest (empty if unavailable).
//   - error: Non-nil if the check fails, nil on success.
func (c Client) CheckContainerUpdate(
	ctx context.Context,
	sourceContainer *container.Container,
	policy updateConfig.Policy,
) (bool, container.ImageID, string, error) {
	clogVal := c.logger().With().
		Str("container", sourceContainer.Name()).
		Str("image", sourceContainer.ImageName()).
		Logger()
	clog := &clogVal

	if provenance.HasPinnedBuild(sourceContainer) {
		clog.Debug().Msg("Skipping update check for an image built from Git")

		return false, sourceContainer.ImageID(), "", nil
	}

	// Check no-pull and locally built images against their local tag only.
	if reason := c.localCheckReason(ctx, sourceContainer, policy); reason != "" {
		return c.checkLocalImageStaleness(ctx, sourceContainer, reason, clog)
	}

	// Pinned digests cannot receive tag-based updates.
	if IsImagePinnedByDigest(sourceContainer.ImageName()) {
		clog.Debug().Msg("Skipping update check for pinned digest image")

		return false, sourceContainer.ImageID(), "", nil
	}

	clog.Debug().Msg("Checking registry digests for update availability")

	// Load registry credentials for the digest request.
	opts, err := registry.GetPullOptions(c.logger(), sourceContainer.ImageName())
	if err != nil {
		clog.Debug().
			Err(err).
			Msg("Failed to load authentication credentials")

		return false, sourceContainer.ImageID(), "", fmt.Errorf(
			"%w: %s: %w",
			errFailedToLoadPullOptions,
			sourceContainer.ImageName(),
			err,
		)
	}

	// Compare the running image's digests with the registry's without pulling.
	match, remoteDigest, err := c.compareRegistryDigest(ctx, sourceContainer, opts.RegistryAuth)

	// Check an image the registry does not serve against its local tag.
	if errors.Is(err, digest.ErrLocalOnlyImage) {
		return c.checkLocalImageStaleness(ctx, sourceContainer, localOnlyReason, clog)
	}

	// Return other failures, including rate limits, as there is no pull to
	// fall back on.
	if err != nil {
		clog.Debug().
			Err(err).
			Msg("Failed to compare registry digests")

		return false, sourceContainer.ImageID(), "", err
	}

	// A matching digest means the running image is current, wherever the
	// local tag points.
	if match {
		clog.Debug().
			Str("latest_digest", remoteDigest).
			Msg("No update available")

		return false, sourceContainer.ImageID(), remoteDigest, nil
	}

	// Report the registry digest, as the new image has no local ID before a
	// pull.
	clog.Info().
		Str("new_id", container.ImageID(remoteDigest).ShortID()).
		Str("latest_digest", remoteDigest).
		Msg(logging.FoundNewImage)

	return true, "", remoteDigest, nil
}

// HasNewImage checks if a newer image exists for the container.
//
// It compares the latest image ID with the current one.
//
// Parameters:
//   - ctx: Context for operation control.
//   - sourceContainer: Container to check.
//
// Returns:
//   - bool: True if a newer image exists, false if current is latest.
//   - container.ImageID: Latest image ID.
//   - string: Latest registry manifest digest (empty if unavailable).
//   - error: Non-nil if inspection fails, nil on success.
func (c Client) HasNewImage(
	ctx context.Context,
	sourceContainer *container.Container,
) (bool, container.ImageID, string, error) {
	clogVal := c.logger().With().
		Str("container", sourceContainer.Name()).
		Str("image", sourceContainer.ImageName()).
		Logger()
	clog := &clogVal
	currentImageID := container.ImageID(sourceContainer.ContainerInfo().Image)

	clog.Debug().Msg("Inspecting latest image")

	// Inspect the latest image by name.
	newImageInfo, err := c.api.ImageInspect(
		ctx,
		sourceContainer.ImageName(),
	)
	if err != nil {
		clog.Debug().
			Err(err).
			Msg("Failed to inspect latest image")

		return false, currentImageID, "", fmt.Errorf(
			"%w: %s: %w",
			errInspectImageFailed,
			sourceContainer.ImageName(),
			err,
		)
	}

	// Compare IDs to determine staleness.
	newImageID := container.ImageID(newImageInfo.ID)
	if newImageID == currentImageID {
		clog.Debug().Msg("No new image found")

		return false,
			currentImageID,
			ExtractImageDigest(
				newImageInfo.RepoDigests,
				sourceContainer.ImageName(),
			),
			nil
	}

	clog.Info().
		Str("new_id", newImageID.ShortID()).
		Msg(logging.FoundNewImage)

	return true,
		newImageID,
		ExtractImageDigest(
			newImageInfo.RepoDigests,
			sourceContainer.ImageName(),
		),
		nil
}

// ExtractImageDigest extracts the manifest digest portion from RepoDigests.
//
// When imageName is non-empty, it prefers a RepoDigest whose name portion
// matches the image repository (tag stripped). Otherwise it returns the digest
// from the first RepoDigest that contains an "@" separator.
//
// Parameters:
//   - repoDigests: Slice of RepoDigest strings, each in the format "name@sha256:...".
//   - imageName: Optional container image name used to prefer a matching RepoDigest.
//
// Returns:
//   - string: The extracted digest (e.g., "sha256:abc..."), or "" if unavailable.
func ExtractImageDigest(repoDigests []string, imageName string) string {
	if matching := digest.DigestForRepository(repoDigests, imageName); matching != "" {
		return matching
	}

	for _, repoDigest := range repoDigests {
		_, first, found := strings.Cut(repoDigest, "@")
		if found && first != "" {
			return first
		}
	}

	return ""
}

// LocalDigest returns the digest of the image a container runs, as recorded
// in the image's repo digests.
//
// It prefers the repo digest of the container's own image repository and
// otherwise takes the first one, as [ExtractImageDigest] does. A container
// whose image was not inspected, such as one whose image was removed, has no
// local digest.
//
// Parameters:
//   - c: Container whose image digest to report.
//
// Returns:
//   - string: The digest (e.g., "sha256:abc..."), or "" if unavailable.
func LocalDigest(c *container.Container) string {
	info := c.ImageInfo()
	if info == nil {
		return ""
	}

	return ExtractImageDigest(info.RepoDigests, c.ImageName())
}

// RemoveImageByID deletes an image from the Docker host.
//
// It keeps an image that any container uses, even a stopped one. A container
// that the daemon is removing or failed to remove doesn't count. It also keeps
// an image that has a tag Watchtower doesn't manage, such as one that the user
// added for a rollback. It returns context cancellation during these checks or
// the removal itself without a warning.
//
// Parameters:
//   - ctx: Context for cancellation and timeout control.
//   - imageID: ID of the image to remove.
//   - imageNames: Image names of the containers that used the image.
//
// Returns:
//   - error: [ErrImageInUse] when a container uses the image, [ErrImageTagged]
//     when another tag keeps it, another error if a check or the removal fails,
//     nil on success.
func (c Client) RemoveImageByID(ctx context.Context, imageID container.ImageID, imageNames []string) error {
	clogVal := c.logger().With().
		Str("image_id", imageID.ShortID()).
		Strs("image_names", imageNames).
		Logger()
	clog := &clogVal

	containers, err := c.api.ContainerList(
		ctx,
		dockerClient.ContainerListOptions{All: true},
	)
	if err != nil {
		if ctx.Err() != nil {
			clog.Debug().
				Err(err).
				Msg("Image usage check interrupted by cancellation, skipping removal")

			return fmt.Errorf("cannot verify image usage: %w", ctx.Err())
		}

		clog.Warn().
			Err(err).
			Msg(logging.ImageUsageCheckFailed)

		return fmt.Errorf("cannot verify image usage: %w", err)
	}

	// A forced removal also takes the image of a stopped container. Watchtower
	// can't update a container without its image, and Podman deletes the
	// container too.
	for _, c := range containers.Items {
		if c.ImageID == string(imageID) && !container.IsRemovalState(c.State) {
			return ErrImageInUse
		}
	}

	// A forced removal by ID also deletes every tag of the image.
	info, err := c.api.ImageInspect(ctx, string(imageID))

	switch {
	case err == nil:
	case ctx.Err() != nil:
		clog.Debug().
			Err(err).
			Msg("Image tag check interrupted by cancellation, skipping removal")

		return fmt.Errorf("cannot verify image tags: %w", ctx.Err())
	case cerrdefs.IsNotFound(err):
		clog.Debug().
			Err(err).
			Msg("Image not found, no removal needed")

		return fmt.Errorf("%w: %s: %w", errInspectImageFailed, imageID, err)
	default:
		clog.Debug().
			Err(err).
			Msg("Failed to check the image's tags, skipping removal")

		return fmt.Errorf("cannot verify image tags: %w", err)
	}

	if tag := unmanagedTag(info.RepoTags, imageNames); tag != "" {
		return fmt.Errorf("%w: %s", ErrImageTagged, tag)
	}

	// Callers log a successful removal for notifications, where they can name
	// the containers that used the image.
	clog.Debug().
		Str("notify", "no").
		Msg(logging.RemovingImage)

	// Perform image removal with force and pruning.
	items, err := c.api.ImageRemove(
		ctx,
		string(imageID),
		dockerClient.ImageRemoveOptions{
			Force:         true,
			PruneChildren: true,
		},
	)
	if err != nil {
		if ctx.Err() != nil {
			clog.Debug().
				Err(err).
				Msg("Image removal interrupted by cancellation")

			return fmt.Errorf("%w: %s: %w", errRemoveImageFailed, imageID, ctx.Err())
		}

		if cerrdefs.IsNotFound(err) {
			clog.Debug().
				Err(err).
				Msg("Image not found, no removal needed")

			return fmt.Errorf("%w: %s", err, imageID)
		}

		clog.Debug().
			Err(err).
			Msg("Failed to remove image")

		return fmt.Errorf("%w: %s: %w", errRemoveImageFailed, imageID, err)
	}

	// Log removal details if debug is enabled.
	if c.logger().GetLevel() <= zerolog.DebugLevel {
		logImageRemovalDetails(c.logger(), items.Items, imageID, imageNames)
	}

	clog.Debug().Msg("Cleaned up old image")

	return nil
}

// unmanagedTag returns a tag of an old image that Watchtower doesn't manage.
//
// Watchtower manages the containers' image names and the tags of the images it
// builds from Git. Containers with different image names can share such an
// image, so its tags can name more than one repository.
//
// Parameters:
//   - repoTags: Tags of the image.
//   - imageNames: Image names of the containers that used the image.
//
// Returns:
//   - string: The first such tag, or empty when there is none.
func unmanagedTag(repoTags, imageNames []string) string {
	// Docker shortens the names of its default registry and Podman doesn't.
	own := make(map[string]struct{}, len(imageNames))

	for _, name := range imageNames {
		ref, err := reference.ParseDockerRef(name)
		if err == nil {
			own[ref.String()] = struct{}{}
		}
	}

	for _, tag := range repoTags {
		if provenance.IsGitImageTag(tag) {
			continue
		}

		ref, err := reference.ParseDockerRef(tag)
		if err != nil {
			return tag
		}

		if _, isOwn := own[ref.String()]; !isOwn {
			return tag
		}
	}

	return ""
}

// logImageRemovalDetails logs detailed information about image removal.
//
// It builds strings of deleted and untagged image IDs and logs them at debug level.
//
// Parameters:
//   - items: Response items from the image removal operation.
//   - imageID: ID of the image that was removed.
//   - imageNames: Image names of the containers that used the image.
func logImageRemovalDetails(log *zerolog.Logger, items []dockerImage.DeleteResponse, imageID container.ImageID, imageNames []string) {
	deleted := strings.Builder{}
	untagged := strings.Builder{}

	for _, item := range items {
		if item.Deleted != "" {
			if deleted.Len() > 0 {
				deleted.WriteString(", ")
			}

			deleted.WriteString(container.ImageID(item.Deleted).ShortID())
		}

		if item.Untagged != "" {
			if untagged.Len() > 0 {
				untagged.WriteString(", ")
			}

			untagged.WriteString(container.ImageID(item.Untagged).ShortID())
		}
	}

	log.Debug().
		Str("deleted", deleted.String()).
		Str("image_id", imageID.ShortID()).
		Strs("image_names", imageNames).
		Str("untagged", untagged.String()).
		Msg("Image removal details")
}

// GetImageAnnotations reads the OCI annotations of an image by reference.
//
// This is a local Docker daemon inspect, not a registry request, so it never
// counts against a registry rate limit. It resolves the new image's annotations
// after a pull, which the running container's inspect cannot provide.
//
// A failed inspect is not an error for the caller: an image that is absent or
// unreadable simply has no annotations, and metadata must never fail a session.
//
// Parameters:
//   - ctx: Context for operation control.
//   - imageRef: Image reference, tag or digest, to inspect.
//
// Returns:
//   - oci.Annotations: Annotations from the image config labels, or empty.
func (c Client) GetImageAnnotations(
	ctx context.Context,
	imageRef string,
) oci.Annotations {
	clogVal := c.logger().With().Str("image", imageRef).Logger()
	clog := &clogVal

	if imageRef == "" {
		return oci.Annotations{}
	}

	imageInfo, err := c.api.ImageInspect(ctx, imageRef)
	if err != nil {
		clog.Debug().
			Err(err).
			Msg("Failed to inspect image for OCI annotations")

		return oci.Annotations{}
	}

	if imageInfo.Config == nil {
		return oci.Annotations{}
	}

	anns := oci.FromLabels(imageInfo.Config.Labels)
	clog.Debug().
		Str("version", anns.Version).
		Str("revision", anns.Revision).
		Msg("Read OCI annotations from image")

	return anns
}

// logger returns the image client's logger, or a discarded nop if unset.
func (c Client) logger() *zerolog.Logger {
	if c.log != nil {
		return c.log
	}

	return nopLog()
}

// pullLatestImage pulls the container's image tag and reports whether the
// pulled image differs from the running one.
//
// When a cooldown defers the pull, it returns false with a [CooldownError].
// When the image signature policy does not accept the registry's image, it
// returns false with a [SignatureError] before any layer is pulled. The
// pulled image is checked instead when the registry's digest is unknown, and
// also when it is another image than the verified one, since a tag can move
// between the check and the pull.
//
// Parameters:
//   - ctx: Context for operation control.
//   - sourceContainer: Container whose image to pull.
//   - opts: Pull options with the registry credentials.
//   - policy: Update policy for the cooldown and signature checks.
//   - remoteDigest: The registry's digest for the tag, or empty when unknown.
//   - clog: Logger with the container's fields.
//
// Returns:
//   - bool: True if the pulled image differs from the running one.
//   - container.ImageID: Latest image ID (or current if not pulled).
//   - string: Latest registry manifest digest (empty if unavailable).
//   - error: Non-nil if the pull or inspection fails, or if the cooldown or
//     the signature policy blocks the update.
func (c Client) pullLatestImage(
	ctx context.Context,
	sourceContainer *container.Container,
	opts dockerClient.ImagePullOptions,
	policy updateConfig.Policy,
	remoteDigest string,
	clog *zerolog.Logger,
) (bool, container.ImageID, string, error) {
	// Check the cooldown first, so Watchtower doesn't download any layer of
	// an image inside its cooldown window.
	_, err := c.isOutsideCooldown(ctx, sourceContainer, policy, opts.RegistryAuth)
	if err != nil {
		if errors.Is(err, ErrImageCooldown) {
			clog.Debug().
				Err(err).
				Msg("Cooldown active - pull skipped")
		} else {
			// A failed age lookup also defers the pull.
			clog.Debug().
				Err(err).
				Msg("Image age unavailable - pull skipped")
		}

		return false, sourceContainer.ImageID(), "", err
	}

	// The signature check follows the cooldown, which also covers the moment
	// between an image's push and its signing. It comes before the pull, so
	// that no layer of an image the policy does not accept is downloaded.
	// Without the registry's digest there is nothing to verify yet.
	if remoteDigest != "" {
		err = c.verifySignature(ctx, sourceContainer, policy, []string{remoteDigest}, clog)
		if err != nil {
			return false, sourceContainer.ImageID(), "", err
		}
	}

	err = c.performImagePull(ctx, sourceContainer.ImageName(), opts)
	if err != nil {
		return false, sourceContainer.ImageID(), "", err
	}

	stale, latestID, latestDigest, err := c.HasNewImage(ctx, sourceContainer)
	if err != nil || !stale {
		return stale, latestID, latestDigest, err
	}

	if remoteDigest != "" && latestDigest == remoteDigest {
		return stale, latestID, latestDigest, nil
	}

	digests := c.localDigests(ctx, latestID, latestDigest)
	if remoteDigest != "" && slices.Contains(digests, remoteDigest) {
		return stale, latestID, latestDigest, nil
	}

	// The pulled image is not the verified one. The registry's digest was
	// unknown, or the tag moved after the check.
	err = c.verifySignature(ctx, sourceContainer, policy, digests, clog)
	if err != nil {
		return false, sourceContainer.ImageID(), "", err
	}

	return stale, latestID, latestDigest, nil
}

// localDigests returns the registry digests of an image in the local store.
//
// An image can have several digests, as it does after its tag was pushed
// again with another manifest for the same content.
//
// Parameters:
//   - ctx: Context for operation control.
//   - imageID: ID of the image to inspect.
//   - reported: The digest the client reports for the image, or empty
//     without one.
//
// Returns:
//   - []string: The reported digest, followed by the image's other digests.
//     It is the reported digest alone for a client without a signature
//     policy and for an image that cannot be inspected.
func (c Client) localDigests(ctx context.Context, imageID container.ImageID, reported string) []string {
	// Only a signature check reads the other digests.
	if c.signatures == nil {
		return []string{reported}
	}

	// The image is inspected by its ID, since its tag can name another image
	// by now.
	info, err := c.api.ImageInspect(ctx, string(imageID))
	if err != nil {
		return []string{reported}
	}

	return digestsOf(info.RepoDigests, reported)
}

// digestsOf returns the digests of an image's repo digests without
// duplicates, with one digest first.
//
// Parameters:
//   - repoDigests: Repo digests, each a repository name and a digest with
//     an "@" between them.
//   - first: The digest to put first, which the repo digests need not hold.
//
// Returns:
//   - []string: The first digest, followed by every other one in order.
func digestsOf(repoDigests []string, first string) []string {
	digests := []string{first}

	for _, repoDigest := range repoDigests {
		_, imageDigest, found := strings.Cut(repoDigest, "@")
		if found && imageDigest != "" && !slices.Contains(digests, imageDigest) {
			digests = append(digests, imageDigest)
		}
	}

	return digests
}

// verifiedLocalStaleness reports whether the image the container's tag points
// to in the local store differs from the running one, and checks a differing
// image against the image signature policy.
//
// Parameters:
//   - ctx: Context for operation control.
//   - sourceContainer: Container to check.
//   - policy: Update policy for the signature check.
//   - reason: Why only the local store is checked, for the log.
//   - clog: Logger with the container's fields.
//
// Returns:
//   - bool: True if the local image differs from the running one.
//   - container.ImageID: Latest image ID.
//   - string: Latest registry manifest digest (empty if unavailable).
//   - error: Non-nil if the inspection fails, or a [SignatureError] when the
//     signature policy blocks the update.
func (c Client) verifiedLocalStaleness(
	ctx context.Context,
	sourceContainer *container.Container,
	policy updateConfig.Policy,
	reason string,
	clog *zerolog.Logger,
) (bool, container.ImageID, string, error) {
	stale, latestID, latestDigest, err := c.checkLocalImageStaleness(ctx, sourceContainer, reason, clog)
	if err != nil || !stale {
		return stale, latestID, latestDigest, err
	}

	err = c.verifySignature(ctx, sourceContainer, policy, c.localDigests(ctx, latestID, latestDigest), clog)
	if err != nil {
		return false, sourceContainer.ImageID(), "", err
	}

	return stale, latestID, latestDigest, nil
}

// compareRegistryDigest reports whether the registry's digest for the
// container's image tag matches the running image.
//
// Docker Hub images try the daemon's registry mirrors before the canonical
// registry.
//
// Parameters:
//   - ctx: Context for operation control.
//   - sourceContainer: Container to check.
//   - registryAuth: Registry authentication credentials.
//
// Returns:
//   - bool: True if the digests match.
//   - string: The registry's digest for the tag.
//   - error: [digest.ErrLocalOnlyImage] when the registry does not serve a
//     local-only image or [digest.ErrAccessDenied] when it denies access to an
//     image it served before. Any other failed check returns another error.
func (c Client) compareRegistryDigest(
	ctx context.Context,
	sourceContainer *container.Container,
	registryAuth string,
) (bool, string, error) {
	mirrorInfo := c.resolveRegistryMirrorConfig(ctx)
	endpoints := c.buildMirrorEndpoints(mirrorInfo, sourceContainer.ImageName())

	return digest.CompareDigestWithRemote(c.logger(), //nolint:wrapcheck // The digest check's error already names its failure.
		ctx,
		sourceContainer,
		registryAuth,
		c.session,
		endpoints...,
	)
}

// performImagePull executes a full image pull.
//
// It pulls the image and reads the response to ensure completion.
// The per-host pull slot is held only around the daemon ImagePull
// so cooldown sleeps and pulls to other registries stay unblocked.
//
// Parameters:
//   - ctx: Context for operation control.
//   - imageName: Image to pull.
//   - opts: Pull options with auth.
//
// Returns:
//   - error: Non-nil if pull or read fails, nil on success.
func (c Client) performImagePull(
	ctx context.Context,
	imageName string,
	opts dockerClient.ImagePullOptions,
) error {
	clogVal := c.logger().With().
		Str("image", imageName).
		Logger()
	clog := &clogVal
	clog.Debug().Msg("Initiating image pull")

	address, hostErr := auth.GetRegistryAddress(clog, imageName)
	if hostErr != nil {
		clog.Debug().
			Err(hostErr).
			Msg("Failed to resolve registry host for rate limiting")
	}

	pullHost := ratelimit.Scope(address, opts.RegistryAuth != "")

	pullErr := c.session.Limiter.Do(ctx, clog, pullHost, func() error {
		err := acquirePullSlot(ctx, pullHost)
		if err != nil {
			return err
		}
		defer releasePullSlot(pullHost)

		// A sibling pull may have recorded a 429 after this attempt passed Wait
		// and while it was queued on the slot. Recheck cooldown without taking
		// another quota token.
		cooldownErr := c.session.Limiter.WaitCooldown(ctx, pullHost)
		if cooldownErr != nil {
			return fmt.Errorf("rate-limit cooldown wait: %w", cooldownErr)
		}

		response, err := c.api.ImagePull(ctx, imageName, opts)
		if err != nil {
			info := ratelimit.FromError(err)
			if info != nil {
				c.session.Limiter.Observe(pullHost, info)

				return info
			}

			// The update check that called the pull reports its failure once.
			clog.Debug().
				Err(err).
				Msg("Failed to initiate image pull")

			return &PullError{Err: err, Image: imageName, Podman: false}
		}
		defer response.Close()

		waitErr := response.Wait(ctx)
		if waitErr != nil {
			info := ratelimit.FromError(waitErr)
			if info != nil {
				c.session.Limiter.Observe(pullHost, info)
				clog.Debug().
					Err(info).
					Msg("Registry rate limited image pull")

				return info
			}

			clog.Debug().
				Err(waitErr).
				Msg("Failed to read image pull response")

			return &PullError{Err: waitErr, Image: imageName, Podman: false}
		}

		clog.Debug().Msg("Image pull completed")

		return nil
	})
	if pullErr != nil {
		// The engine's failure already names the image. Each other attempt's
		// error gives only the cause, so the image is named here once.
		if engineErr, ok := errors.AsType[*PullError](pullErr); ok {
			return engineErr
		}

		return fmt.Errorf("%w: %s: %w", errPullImageFailed, imageName, pullErr)
	}

	return nil
}

// pullSlotFor returns the per-host pull slot channel, creating it when missing.
//
// Parameters:
//   - host: Registry host key. Empty hosts share one unknown-host slot.
//
// Returns:
//   - chan struct{}: Buffered slot channel with capacity maxConcurrentPulls.
func pullSlotFor(host string) chan struct{} {
	pullSlotsMu.Lock()
	defer pullSlotsMu.Unlock()

	slot := pullSlots[host]
	if slot == nil {
		slot = make(chan struct{}, maxConcurrentPulls)
		pullSlots[host] = slot
	}

	return slot
}

// acquirePullSlot waits for a pull concurrency slot for host.
//
// Parameters:
//   - ctx: Context that can cancel the wait.
//   - host: Registry host whose slot should be acquired.
//
// Returns:
//   - error: ctx.Err() when canceled. Nil when a slot was acquired.
func acquirePullSlot(ctx context.Context, host string) error {
	ctxErr := ctx.Err()
	if ctxErr != nil {
		return fmt.Errorf("pull slot wait canceled: %w", ctxErr)
	}

	select {
	case pullSlotFor(host) <- struct{}{}:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("pull slot wait canceled: %w", ctx.Err())
	}
}

// releasePullSlot returns a pull concurrency slot for host.
//
// The caller must have acquired a slot with acquirePullSlot for the same host.
//
// Parameters:
//   - host: Registry host whose slot should be released.
func releasePullSlot(host string) {
	<-pullSlotFor(host)
}

// warnOnHeadFailed decides whether to warn about failed HEAD requests during image pulls.
// It evaluates the warning strategy: "always" returns true, "never" returns false, and "auto" delegates
// to registry-specific logic.
//
// Parameters:
//   - sourceContainer: The container whose image is being checked.
//   - warnOnHeadFailed: The configured warning strategy.
//
// Returns:
//   - bool: True if a warning should be logged, false otherwise.
func (c Client) warnOnHeadFailed(
	sourceContainer *container.Container,
	warnOnHeadFailed WarningStrategy,
) bool {
	if warnOnHeadFailed == warnAlways {
		return true
	}

	if warnOnHeadFailed == warnNever {
		return false
	}

	return registry.WarnOnAPIConsumption(c.logger(), sourceContainer)
}

// localCheckReason returns why a container's image is checked against the local
// image cache only.
//
// Without the image info of the image the container runs, the image its tag
// points to decides whether the name belongs to a local build.
//
// Parameters:
//   - ctx: Context for the image inspect.
//   - sourceContainer: Container to check.
//   - policy: Update policy for the no-pull check.
//
// Returns:
//   - string: The reason, or empty when the registry is checked. The reason is
//     "no-pull" when the no-pull option applies and "local build" when the
//     daemon built the image and never pulled or pushed it.
func (c Client) localCheckReason(ctx context.Context, sourceContainer *container.Container, policy updateConfig.Policy) string {
	if sourceContainer.IsNoPull(policy) {
		return "no-pull"
	}

	// The containerd image store deletes a rebuilt image while a container
	// still runs it, so the image the tag now points to stands in.
	info := sourceContainer.ImageInfo()
	if info == nil {
		tagged, err := c.api.ImageInspect(ctx, sourceContainer.ImageName())
		if err == nil {
			info = &tagged.InspectResponse
		}
	}

	if container.IsLocalBuild(info) {
		return "local build"
	}

	return ""
}

// checkLocalImageStaleness checks if a container's image is stale without pulling.
//
// It performs local image inspection and comparison, handling logging.
//
// Parameters:
//   - ctx: Context for operation control.
//   - sourceContainer: Container to check.
//   - reason: The reason to log for checking the local image only.
//   - clog: Logger with container and image fields.
//
// Returns:
//   - bool: True if image is stale, false otherwise.
//   - container.ImageID: Latest image ID.
//   - string: Latest image's repository digest (empty if unavailable).
//   - error: Non-nil if inspection fails, nil on success.
func (c Client) checkLocalImageStaleness(
	ctx context.Context,
	sourceContainer *container.Container,
	reason string,
	clog *zerolog.Logger,
) (bool, container.ImageID, string, error) {
	clog.Debug().
		Str("reason", reason).
		Msg("Checking local image only")
	clog.Debug().
		Str("current_image_id", string(sourceContainer.ImageID())).
		Msg("Current container image ID")

	stale, latestID, latestDigest, err := c.HasNewImage(ctx, sourceContainer)
	if err != nil {
		clog.Debug().
			Err(err).
			Msg("Failed to check local image")

		return false, sourceContainer.ImageID(), "", err
	}

	clog.Debug().
		Bool("stale", stale).
		Str("latest_image_id", string(latestID)).
		Msg("Local image check result")

	return stale, latestID, latestDigest, nil
}
