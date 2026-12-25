package labels

import (
	"cmp"
	"encoding/json"
	"maps"
	"regexp"
	"slices"
	"strings"

	"github.com/containerd/platforms"
	"github.com/rs/zerolog"

	dockerImage "github.com/moby/moby/api/types/image"
)

// Replacement describes a container that Compose created to replace another
// one and that still has its temporary name.
type Replacement struct {
	// FinalName is the name that the replacement gets once the old container
	// is removed.
	FinalName string
	// oldID is the short ID of the old container.
	oldID string
	// replica is the default name of the service replica that both containers
	// run.
	replica string
}

// Docker Compose labels.
const (
	// ComposeDependsOnLabel lists container names this container depends on from Docker Compose, comma-separated.
	ComposeDependsOnLabel = "com.docker.compose.depends_on"
	// ComposeProjectLabel specifies the project name of the container in Docker Compose.
	ComposeProjectLabel = "com.docker.compose.project"
	// ComposeServiceLabel specifies the service name of the container in Docker Compose.
	ComposeServiceLabel = "com.docker.compose.service"
	// ComposeContainerNumber specifies the container number of the container in Docker Compose.
	ComposeContainerNumber = "com.docker.compose.container-number"
	// ComposeOneOffLabel is "True" on a container of docker compose run.
	ComposeOneOffLabel = "com.docker.compose.oneoff"
	// ComposeImageLabel identifies the image Compose created the container from.
	ComposeImageLabel = "com.docker.compose.image"
	// ComposeWorkingDirLabel is the host working directory Compose recorded on the container.
	ComposeWorkingDirLabel = "com.docker.compose.project.working_dir"
	// ComposeConfigFilesLabel lists compose files Compose used, comma-separated.
	ComposeConfigFilesLabel = "com.docker.compose.project.config_files"
	// ComposeReplaceLabel marks a container that Compose created to replace another one. It holds the container name
	// that the service configures, or the default name without the project. Compose before 2.39 stores the ID of the
	// old container instead. Compose 5.2 and newer leave the label out when they renew anonymous volumes.
	ComposeReplaceLabel = "com.docker.compose.replace"
)

// Patterns that recognize a replacement.
var (
	// temporaryName matches the name that Compose gives a replacement until the
	// old container is removed, such as 0123456789ab_web-app-1. It captures the
	// short ID of the old container and the name that the replacement gets
	// afterward.
	temporaryName = regexp.MustCompile(`^([0-9a-f]{12})_(.+)$`)
	// fullContainerID matches a full container ID.
	fullContainerID = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// ParseDependsOnLabel parses the Docker Compose depends_on label value.
//
// It handles both JSON format (Docker Compose v2+) and comma-separated string format.
// Returns a slice of service names.
//
// Parameters:
//   - labelValue: The raw label value from com.docker.compose.depends_on.
//
// Returns:
//   - []string: List of service names.
func ParseDependsOnLabel(log *zerolog.Logger, labelValue string) []string {
	if labelValue == "" {
		return nil
	}

	if strings.HasPrefix(strings.TrimSpace(labelValue), "{") {
		var dependsOn map[string]json.RawMessage

		err := json.Unmarshal([]byte(labelValue), &dependsOn)
		if err != nil {
			log.Debug().
				Err(err).
				Str("label_value", labelValue).
				Msg("Failed to parse as JSON, falling back to string parsing")
		} else {
			return slices.Sorted(maps.Keys(dependsOn))
		}
	}

	deps := strings.Split(labelValue, ",")
	services := make([]string, 0, len(deps))

	for _, dep := range deps {
		serviceName, _, _ := strings.Cut(strings.TrimSpace(dep), ":")

		serviceName = strings.TrimSpace(serviceName)
		if serviceName != "" {
			services = append(services, serviceName)
		}
	}

	return services
}

// GetProjectName extracts the project name from Docker Compose labels.
//
// If the com.docker.compose.project label is present, returns its value.
// Otherwise, returns an empty string.
//
// Parameters:
//   - labels: Map of container labels.
//
// Returns:
//   - string: Project name if present, empty string otherwise.
func GetProjectName(labels map[string]string) string {
	return labels[ComposeProjectLabel]
}

// GetServiceName extracts the service name from Docker Compose labels.
//
// If the com.docker.compose.service label is present, returns its value.
// Otherwise, returns an empty string.
//
// Parameters:
//   - labels: Map of container labels.
//
// Returns:
//   - string: Service name if present, empty string otherwise.
func GetServiceName(labels map[string]string) string {
	return labels[ComposeServiceLabel]
}

// GetContainerNumber extracts the container number from the Docker Compose labels.
//
// If the ComposeContainerNumber label is present, returns its value.
// Otherwise, returns an empty string.
//
// Parameters:
//   - labels: Map of container labels.
//
// Returns:
//   - string: Container replica number if present, empty string otherwise.
func GetContainerNumber(labels map[string]string) string {
	return labels[ComposeContainerNumber]
}

// IsOneOff reports whether docker compose run created the container.
//
// Parameters:
//   - labels: Map of container labels.
//
// Returns:
//   - bool: False for a container of docker compose up.
func IsOneOff(labels map[string]string) bool {
	return labels[ComposeOneOffLabel] == "True"
}

// ParseReplacement reads the temporary name that Compose gives a replacement
// until the old container is removed.
//
// Parameters:
//   - name: Container name without a leading slash.
//   - labels: Map of container labels.
//
// Returns:
//   - Replacement: The container's final name and which container it replaces.
//   - bool: False when the container isn't a replacement or already has its
//     final name.
func ParseReplacement(name string, labels map[string]string) (Replacement, bool) {
	match := temporaryName.FindStringSubmatch(name)
	replica := defaultName(labels, "-")

	if match == nil || replica == "" {
		return Replacement{}, false
	}

	oldID, finalName := match[1], match[2]
	project := GetProjectName(labels)
	replaced := labels[ComposeReplaceLabel]

	// A project name or a configured container name can also look like a
	// temporary one, so the labels have to confirm the old ID or the final name.
	// Compose's compatibility mode separates the parts of a default name with _.
	names := []string{replaced, project + "-" + replaced, project + "_" + replaced}
	if replaced == "" {
		names = []string{replica, defaultName(labels, "_")}
	}

	namesOldID := fullContainerID.MatchString(replaced) && strings.HasPrefix(replaced, oldID)

	if !namesOldID && !slices.Contains(names, finalName) {
		return Replacement{}, false
	}

	return Replacement{FinalName: finalName, oldID: oldID, replica: replica}, true
}

// Replaces reports whether a container is the one that the replacement takes
// over from.
//
// Parameters:
//   - id: Container ID.
//   - name: Container name without a leading slash.
//   - labels: Map of container labels.
//
// Returns:
//   - bool: True for the old container, even if it has been recreated since.
//     Also true for any other container with the same identifier in dependency
//     ordering.
func (r Replacement) Replaces(id, name string, labels map[string]string) bool {
	if strings.HasPrefix(id, r.oldID) {
		return true
	}

	// Another unfinished replacement has the labels of the same replica, but it
	// isn't the old container.
	if _, unfinished := ParseReplacement(name, labels); unfinished {
		return false
	}

	// Recreating the old container gives it a new ID and also a new name if the
	// service configures another one. Its labels still identify the replica.
	//
	// The default name is also the replica's identifier in dependency ordering,
	// which goes by the container name if the labels are missing. An update
	// session fails if two containers share an identifier, so any container with
	// this one counts, even one of another project.
	return cmp.Or(defaultName(labels, "-"), name) == r.replica
}

// defaultName returns the name that Compose gives a service replica when the
// service doesn't configure one.
//
// Parameters:
//   - labels: Map of container labels.
//   - separator: Separator between the parts of the name.
//
// Returns:
//   - string: The default name. Empty when a label is missing or the container
//     is a one-off container, which isn't a replica.
func defaultName(labels map[string]string, separator string) string {
	parts := []string{GetProjectName(labels), GetServiceName(labels), GetContainerNumber(labels)}
	if slices.Contains(parts, "") || IsOneOff(labels) {
		return ""
	}

	return strings.Join(parts, separator)
}

// ImageLabelValue returns the com.docker.compose.image value that identifies
// newImage in the same form as label, which Compose recorded for oldImage.
//
// Compose records either the image ID or the digest of one platform's image
// manifest, depending on its version and the image store. A label holding the
// old image ID maps to the new image ID. A label holding the digest of one of
// the old image's manifests maps to the digest of the new image's manifest for
// the same platform. Manifests are only present when the image was inspected
// with them.
//
// Parameters:
//   - label: Label value Compose recorded for oldImage.
//   - oldImage: Inspect data of the image the label was recorded for.
//   - newImage: Inspect data of the image the label should identify.
//
// Returns:
//   - string: Label value for newImage.
//   - bool: False when label names neither oldImage nor one of its image
//     manifests, or when newImage has no manifest for that platform.
func ImageLabelValue(label string, oldImage, newImage *dockerImage.InspectResponse) (string, bool) {
	if oldImage == nil || newImage == nil {
		return "", false
	}

	if label == oldImage.ID {
		return newImage.ID, true
	}

	oldManifest, ok := findImageManifest(oldImage.Manifests, label)
	if !ok {
		return "", false
	}

	newManifest, ok := selectPlatformManifest(newImage.Manifests, oldManifest.ImageData)
	if !ok {
		return "", false
	}

	return newManifest.ID, true
}

// findImageManifest returns the image-kind manifest with the given digest.
//
// Parameters:
//   - manifests: Manifests of an image.
//   - digest: Manifest digest to find.
//
// Returns:
//   - dockerImage.ManifestSummary: Matching manifest.
//   - bool: False when no image-kind manifest has the digest.
func findImageManifest(manifests []dockerImage.ManifestSummary, digest string) (dockerImage.ManifestSummary, bool) {
	for _, manifest := range manifests {
		if manifest.Kind == dockerImage.ManifestKindImage && manifest.ID == digest {
			return manifest, true
		}
	}

	return dockerImage.ManifestSummary{}, false
}

// selectPlatformManifest selects the available image-kind manifest for the
// platform in imageData, following the selection Compose uses when it records
// the image label.
//
// Without platform data, a lone available image manifest is selected.
//
// Parameters:
//   - manifests: Manifests of an image.
//   - imageData: Image properties holding the platform to select, or nil.
//
// Returns:
//   - dockerImage.ManifestSummary: Selected manifest.
//   - bool: False when no single manifest matches.
func selectPlatformManifest(
	manifests []dockerImage.ManifestSummary,
	imageData *dockerImage.ImageProperties,
) (dockerImage.ManifestSummary, bool) {
	available := slices.DeleteFunc(slices.Clone(manifests), func(manifest dockerImage.ManifestSummary) bool {
		return manifest.Kind != dockerImage.ManifestKindImage || !manifest.Available
	})

	if imageData == nil {
		if len(available) == 1 {
			return available[0], true
		}

		return dockerImage.ManifestSummary{}, false
	}

	matcher := platforms.NewMatcher(imageData.Platform)

	for _, manifest := range available {
		if manifest.ImageData != nil && matcher.Match(manifest.ImageData.Platform) {
			return manifest, true
		}
	}

	return dockerImage.ManifestSummary{}, false
}
