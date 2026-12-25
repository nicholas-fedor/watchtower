package labels

import (
	"cmp"
	"maps"
	"testing"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	dockerImage "github.com/moby/moby/api/types/image"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

// imageManifest builds an image-kind manifest summary for a Linux platform.
// An empty architecture leaves the manifest without platform data.
//
// Parameters:
//   - id: Manifest digest.
//   - architecture: CPU architecture, or empty for no platform data.
//   - available: Whether the manifest's content is available locally.
//
// Returns:
//   - dockerImage.ManifestSummary: Manifest summary.
func imageManifest(id, architecture string, available bool) dockerImage.ManifestSummary {
	manifest := dockerImage.ManifestSummary{
		ID:        id,
		Kind:      dockerImage.ManifestKindImage,
		Available: available,
	}
	if architecture != "" {
		manifest.ImageData = &dockerImage.ImageProperties{
			Platform: ocispec.Platform{OS: "linux", Architecture: architecture},
		}
	}

	return manifest
}

// newTestLogger returns a logger that writes each event to the test's log, so a
// failing test shows what it logged.
//
// Parameters:
//   - t: Test that receives the log lines.
//
// Returns:
//   - *zerolog.Logger: Logger writing to t.
func newTestLogger(t *testing.T) *zerolog.Logger {
	t.Helper()

	// Frame 4 skips zerolog's write path, so each line names the log call.
	w := zerolog.TestWriter{T: t, Frame: 4}

	return new(zerolog.New(w))
}

// TestParseDependsOnLabel verifies that a Compose depends_on label yields its
// service names, from the comma-separated form with or without conditions and
// from the JSON form, sorted, trimmed, and without empty entries.
func TestParseDependsOnLabel(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		input string
		want  []string
	}{
		{name: "returns nil for empty label", input: "", want: nil},
		{name: "parses single service", input: "postgres", want: []string{"postgres"}},
		{name: "parses multiple services", input: "postgres,redis", want: []string{"postgres", "redis"}},
		{name: "trims whitespace", input: " postgres , redis ", want: []string{"postgres", "redis"}},
		{
			name:  "parses colon-separated format",
			input: "postgres:service_started:required,redis:service_healthy",
			want:  []string{"postgres", "redis"},
		},
		{name: "ignores empty parts", input: "postgres,,redis", want: []string{"postgres", "redis"}},
		{
			name:  "parses JSON format",
			input: `{"database":{"condition":"service_started"}}`,
			want:  []string{"database"},
		},
		{
			name:  "parses JSON format with multiple services",
			input: `{"database":{"condition":"service_started"},"cache":{"condition":"service_healthy"}}`,
			want:  []string{"cache", "database"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			assert.Equal(t, tt.want, ParseDependsOnLabel(newTestLogger(t), tt.input))
		})
	}
}

// TestComposeLabelGetters verifies that the service name, project name, and
// container number are read from their Compose labels, and are empty when the
// labels are nil, empty, or lack the label.
func TestComposeLabelGetters(t *testing.T) {
	t.Parallel()

	getters := []struct {
		name  string
		get   func(map[string]string) string
		label string
		value string
		// presentName names the case where the label is present.
		presentName string
	}{
		{name: "GetServiceName", get: GetServiceName, label: ComposeServiceLabel, value: "web", presentName: "returns service name when label present"},
		{name: "GetProjectName", get: GetProjectName, label: ComposeProjectLabel, value: "myproject", presentName: "returns project name when label present"},
		{name: "GetContainerNumber", get: GetContainerNumber, label: ComposeContainerNumber, value: "1", presentName: "returns container number when label present"},
	}

	for _, getter := range getters {
		tests := []struct {
			name   string
			labels map[string]string
			want   string
		}{
			{name: "returns empty string for nil labels", labels: nil, want: ""},
			{name: "returns empty string for empty labels", labels: map[string]string{}, want: ""},
			{name: "returns empty string when label not present", labels: map[string]string{"other": "value"}, want: ""},
			{name: getter.presentName, labels: map[string]string{getter.label: getter.value}, want: getter.value},
		}

		t.Run(getter.name, func(t *testing.T) {
			t.Parallel()

			for _, tt := range tests {
				t.Run(tt.name, func(t *testing.T) {
					t.Parallel()

					assert.Equal(t, tt.want, getter.get(tt.labels))
				})
			}
		})
	}
}

// TestIsOneOff verifies that only Compose's own value marks a container of
// docker compose run. Compose sets the label to False on the others.
func TestIsOneOff(t *testing.T) {
	t.Parallel()

	assert.True(t, IsOneOff(map[string]string{ComposeOneOffLabel: "True"}))
	assert.False(t, IsOneOff(map[string]string{ComposeOneOffLabel: "False"}))
	assert.False(t, IsOneOff(nil))
}

// TestParseReplacement verifies that only a replacement under the temporary
// name that Compose gave it is recognized, with each value that Compose
// versions store in the replace label. Without that label, the final name has to
// be the replica's default name.
func TestParseReplacement(t *testing.T) {
	t.Parallel()

	const fullID = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

	tests := []struct {
		name          string
		containerName string
		// replaces is the replace label. An empty one is the same as none.
		replaces string
		// project is the project label, web by default.
		project string
		// lacks is a label of the replica that the container doesn't have.
		lacks string
		// want is the final name, empty when the container isn't recognized.
		want string
	}{
		{name: "default name", containerName: "0123456789ab_web-app-1", replaces: "app-1", want: "web-app-1"},
		{name: "default name with underscores", containerName: "0123456789ab_web_app_1", replaces: "app_1", want: "web_app_1"},
		{name: "configured name", containerName: "0123456789ab_shop", replaces: "shop", want: "shop"},
		{name: "label with the old container's ID", containerName: "0123456789ab_web-app-1", replaces: fullID, want: "web-app-1"},
		{name: "default name without the label", containerName: "0123456789ab_web-app-1", want: "web-app-1"},
		{name: "default name with underscores without the label", containerName: "0123456789ab_web_app_1", want: "web_app_1"},
		{name: "final name", containerName: "web-app-1", replaces: "app-1"},
		{name: "configured name without the label", containerName: "0123456789ab_shop"},
		{name: "another replica's default name without the label", containerName: "0123456789ab_web-app-2"},
		{name: "label that confirms neither the ID nor the name", containerName: "0123456789ab_web-app-1", replaces: "shop"},
		{name: "label with another container's ID", containerName: "0123456789ab_web-app-1", replaces: "f" + fullID[1:]},
		{name: "configured name that looks temporary", containerName: "0123456789ab_shop", replaces: "0123456789ab_shop"},
		{name: "project name that looks temporary", containerName: "0123456789ab_web-app-1", replaces: "app-1", project: "0123456789ab_web"},
		{name: "project name that looks temporary without the label", containerName: "0123456789ab_web-app-1", project: "0123456789ab_web"},
		{
			name:          "project name that looks temporary and a service with the same prefix",
			containerName: "0123456789ab_web-0123456789ab-1", replaces: "0123456789ab-1", project: "0123456789ab_web",
		},
		{name: "longer prefix", containerName: "x0123456789ab_web-app-1", replaces: "app-1"},
		{name: "no project", containerName: "0123456789ab_shop", replaces: "shop", lacks: ComposeProjectLabel},
		{name: "no service", containerName: "0123456789ab_shop", replaces: "shop", lacks: ComposeServiceLabel},
		{name: "no container number", containerName: "0123456789ab_shop", replaces: "shop", lacks: ComposeContainerNumber},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			labels := map[string]string{
				ComposeProjectLabel:    cmp.Or(tt.project, "web"),
				ComposeServiceLabel:    "app",
				ComposeContainerNumber: "1",
				ComposeReplaceLabel:    tt.replaces,
			}
			delete(labels, tt.lacks)

			got, ok := ParseReplacement(tt.containerName, labels)
			assert.Equal(t, tt.want != "", ok)
			assert.Equal(t, tt.want, got.FinalName)
		})
	}
}

// TestReplacement_Replaces verifies that a container counts as the old one by
// its ID or as the same replica, whatever its name. A container without the
// labels of a replica goes by its name instead. Another unfinished replacement
// never counts.
func TestReplacement_Replaces(t *testing.T) {
	t.Parallel()

	replica := map[string]string{
		ComposeProjectLabel:    "web",
		ComposeServiceLabel:    "app",
		ComposeContainerNumber: "1",
		ComposeReplaceLabel:    "app-1",
	}

	replacement, ok := ParseReplacement("0123456789ab_web-app-1", replica)
	require.True(t, ok)

	tests := []struct {
		name          string
		id            string
		containerName string
		// label and value change one label of the replica, if set.
		label string
		value string
		// unlabeled is true for a container without Compose labels.
		unlabeled bool
		want      bool
	}{
		{name: "old container under another name", id: "0123456789abcdef", containerName: "shop", unlabeled: true, want: true},
		{name: "recreated under the final name", containerName: "web-app-1", want: true},
		{name: "recreated under another name", containerName: "shop", want: true},
		{name: "unfinished replacement", containerName: "ba9876543210_web-app-1"},
		{name: "one-off container", containerName: "web-app-run-0123456789ab", label: ComposeOneOffLabel, value: "True"},
		{name: "another replica with the final name", containerName: "web-app-1", label: ComposeContainerNumber, value: "2"},
		{name: "another service with the final name", containerName: "web-app-1", label: ComposeServiceLabel, value: "db"},
		{name: "another project with the final name", containerName: "web-app-1", label: ComposeProjectLabel, value: "api"},
		{name: "container without labels that has the default name", containerName: "web-app-1", unlabeled: true, want: true},
		{name: "container without labels that has another name", containerName: "shop", unlabeled: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			labels := maps.Clone(replica)
			if tt.label != "" {
				labels[tt.label] = tt.value
			}

			if tt.unlabeled {
				labels = nil
			}

			assert.Equal(t, tt.want, replacement.Replaces(cmp.Or(tt.id, "recreated"), tt.containerName, labels))
		})
	}
}

// TestReplacement_Replaces_sameDefaultName verifies that a replica of another
// project counts when both replicas have the same default name. Dependency
// ordering can't tell them apart, so a session with both would fail.
func TestReplacement_Replaces_sameDefaultName(t *testing.T) {
	t.Parallel()

	replacement, ok := ParseReplacement("0123456789ab_web-app-api-1", map[string]string{
		ComposeProjectLabel:    "web",
		ComposeServiceLabel:    "app-api",
		ComposeContainerNumber: "1",
	})
	require.True(t, ok)

	assert.True(t, replacement.Replaces("other", "web-app-api-1", map[string]string{
		ComposeProjectLabel:    "web-app",
		ComposeServiceLabel:    "api",
		ComposeContainerNumber: "1",
	}))
}

// TestImageLabelValue verifies that a com.docker.compose.image label naming the
// old image ID maps to the new image ID, and one naming a platform manifest maps
// to the new image's available manifest for the same platform, and that no
// value is found when the mapping is ambiguous, unavailable, or lacks data.
func TestImageLabelValue(t *testing.T) {
	t.Parallel()

	const (
		oldImageID = "sha256:old-index"
		newImageID = "sha256:new-index"
		oldAmd64   = "sha256:old-amd64"
		oldArm64   = "sha256:old-arm64"
		newAmd64   = "sha256:new-amd64"
		newArm64   = "sha256:new-arm64"
	)

	// multiPlatformOld is an old image holding amd64 and arm64 manifests.
	multiPlatformOld := &dockerImage.InspectResponse{
		ID: oldImageID,
		Manifests: []dockerImage.ManifestSummary{
			imageManifest(oldAmd64, "amd64", true),
			imageManifest(oldArm64, "arm64", true),
		},
	}

	// multiPlatformNew is a new image holding arm64 and amd64 manifests and an
	// attestation.
	multiPlatformNew := &dockerImage.InspectResponse{
		ID: newImageID,
		Manifests: []dockerImage.ManifestSummary{
			imageManifest(newArm64, "arm64", true),
			imageManifest(newAmd64, "amd64", true),
			{ID: "sha256:new-attestation", Kind: dockerImage.ManifestKindAttestation, Available: true},
		},
	}

	tests := []struct {
		name     string
		label    string
		oldImage *dockerImage.InspectResponse
		newImage *dockerImage.InspectResponse
		want     string
		wantOK   bool
	}{
		{
			name:     "maps an image ID to the new image ID",
			label:    oldImageID,
			oldImage: multiPlatformOld,
			newImage: multiPlatformNew,
			want:     newImageID,
			wantOK:   true,
		},
		{
			name:     "maps an image ID when inspected without manifests",
			label:    oldImageID,
			oldImage: &dockerImage.InspectResponse{ID: oldImageID},
			newImage: &dockerImage.InspectResponse{ID: newImageID},
			want:     newImageID,
			wantOK:   true,
		},
		{
			name:     "maps an arm64 manifest digest to the new arm64 manifest",
			label:    oldArm64,
			oldImage: multiPlatformOld,
			newImage: multiPlatformNew,
			want:     newArm64,
			wantOK:   true,
		},
		{
			name:     "maps an amd64 manifest digest to the new amd64 manifest",
			label:    oldAmd64,
			oldImage: multiPlatformOld,
			newImage: multiPlatformNew,
			want:     newAmd64,
			wantOK:   true,
		},
		{
			name:  "maps a manifest without platform data to a lone available manifest",
			label: oldAmd64,
			oldImage: &dockerImage.InspectResponse{
				ID:        oldImageID,
				Manifests: []dockerImage.ManifestSummary{imageManifest(oldAmd64, "", true)},
			},
			newImage: &dockerImage.InspectResponse{
				ID: newImageID,
				Manifests: []dockerImage.ManifestSummary{
					imageManifest(newAmd64, "", true),
					imageManifest(newArm64, "", false),
				},
			},
			want:   newAmd64,
			wantOK: true,
		},
		{
			name:  "finds no value for a manifest without platform data and several candidates",
			label: oldAmd64,
			oldImage: &dockerImage.InspectResponse{
				ID:        oldImageID,
				Manifests: []dockerImage.ManifestSummary{imageManifest(oldAmd64, "", true)},
			},
			newImage: &dockerImage.InspectResponse{
				ID: newImageID,
				Manifests: []dockerImage.ManifestSummary{
					imageManifest(newAmd64, "", true),
					imageManifest(newArm64, "", true),
				},
			},
		},
		{
			name:     "finds no value when the new image lacks the label's platform",
			label:    oldArm64,
			oldImage: multiPlatformOld,
			newImage: &dockerImage.InspectResponse{
				ID:        newImageID,
				Manifests: []dockerImage.ManifestSummary{imageManifest(newAmd64, "amd64", true)},
			},
		},
		{
			name:     "finds no value when the new image's matching manifest is unavailable",
			label:    oldArm64,
			oldImage: multiPlatformOld,
			newImage: &dockerImage.InspectResponse{
				ID:        newImageID,
				Manifests: []dockerImage.ManifestSummary{imageManifest(newArm64, "arm64", false)},
			},
		},
		{
			name:     "finds no value for a manifest digest when inspected without manifests",
			label:    oldAmd64,
			oldImage: &dockerImage.InspectResponse{ID: oldImageID},
			newImage: &dockerImage.InspectResponse{ID: newImageID},
		},
		{
			name:     "finds no value for a label naming neither the old image nor its manifests",
			label:    "sha256:unknown",
			oldImage: multiPlatformOld,
			newImage: multiPlatformNew,
		},
		{
			name:     "finds no value without old image data",
			label:    oldImageID,
			oldImage: nil,
			newImage: multiPlatformNew,
		},
		{
			name:     "finds no value without new image data",
			label:    oldImageID,
			oldImage: multiPlatformOld,
			newImage: nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got, ok := ImageLabelValue(tt.label, tt.oldImage, tt.newImage)
			assert.Equal(t, tt.wantOK, ok)
			assert.Equal(t, tt.want, got)
		})
	}
}
