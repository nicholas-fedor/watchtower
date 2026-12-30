package provenance

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/nicholas-fedor/watchtower/internal/container"
	"github.com/nicholas-fedor/watchtower/internal/container/labels"
	"github.com/nicholas-fedor/watchtower/internal/container/oci"
	"github.com/nicholas-fedor/watchtower/internal/testutil/containerfixture"
	"github.com/nicholas-fedor/watchtower/internal/testutil/modelfixture"
)

func TestLastStamp(t *testing.T) {
	t.Parallel()

	t.Run("nil container", func(t *testing.T) {
		t.Parallel()

		commit, tag := LastStamp(nil)
		assert.Empty(t, commit)
		assert.Empty(t, tag)
	})

	t.Run("reads labels", func(t *testing.T) {
		t.Parallel()

		commit, tag := LastStamp(testContainer(map[string]string{
			labels.GitLastCommit: "  abc123  ",
			labels.GitLastTag:    "v1.2.3",
		}, "app:latest"))
		assert.Equal(t, "abc123", commit)
		assert.Equal(t, "v1.2.3", tag)
	})

	t.Run("missing labels", func(t *testing.T) {
		t.Parallel()

		commit, tag := LastStamp(testContainer(nil, "app:latest"))
		assert.Empty(t, commit)
		assert.Empty(t, tag)
	})
}

func TestBaseline(t *testing.T) {
	t.Parallel()

	t.Run("stamp wins over image", func(t *testing.T) {
		t.Parallel()

		commit, tag := Baseline(testContainer(map[string]string{
			labels.GitLastCommit: "stampsha",
			labels.GitLastTag:    "v1.0.0",
		}, "app:git-aaa111bbbbcc"))
		assert.Equal(t, "stampsha", commit)
		assert.Equal(t, "v1.0.0", tag)
	})

	t.Run("image revision when no stamp", func(t *testing.T) {
		t.Parallel()

		commit, tag := Baseline(imageContainer("app:latest", "oci123", "v1.2.3"))
		assert.Equal(t, "oci123", commit)
		assert.Equal(t, "v1.2.3", tag)
	})

	t.Run("empty when unknown", func(t *testing.T) {
		t.Parallel()

		commit, tag := Baseline(imageContainer("app:latest", "", ""))
		assert.Empty(t, commit)
		assert.Empty(t, tag)
	})
}

// TestCanMoveImageName verifies that a Git rebuild can move any tag except a
// commit tag. A digest, an image ID or an invalid name can't move.
func TestCanMoveImageName(t *testing.T) {
	t.Parallel()

	digest := "sha256:" + strings.Repeat("a", 64)

	tests := []struct {
		name  string
		image string
		want  bool
	}{
		{name: "tag", image: "app:latest", want: true},
		{name: "tag that starts like a commit tag", image: "app:git-main", want: true},
		{name: "commit tag", image: "docker.io/library/app:git-aaa111bbbbcc", want: false},
		{name: "digest", image: "app@" + digest, want: false},
		{name: "tag and digest", image: "app:latest@" + digest, want: false},
		{name: "image ID", image: digest, want: false},
		{name: "invalid name", image: "not a ref:dev", want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			assert.Equal(t, tt.want, CanMoveImageName(tt.image))
		})
	}
}

// TestGitImageTag verifies the name:git-<shortsha> tag that a build from Git gets.
func TestGitImageTag(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		image  string
		commit string
		want   string
	}{
		{name: "docker official image", image: "nginx:latest", commit: "0123456789abcdef0123456789abcdef01234567", want: "docker.io/library/nginx:git-0123456789ab"},
		{name: "already normalized name", image: "docker.io/library/myapp:latest", commit: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", want: "docker.io/library/myapp:git-aaaaaaaaaaaa"},
		{name: "short commit is kept", image: "myapp:latest", commit: "abc", want: "docker.io/library/myapp:git-abc"},
		{name: "empty commit", image: "myapp:latest", commit: "", want: "docker.io/library/myapp:git-"},
		{name: "unparseable name strips a tag suffix", image: "not a ref:dev", commit: "0123456789abcdef", want: "not a ref:git-0123456789ab"},
		{name: "registry with port is not stripped at the port colon", image: "localhost:5000/app", commit: "0123456789abcdef0123", want: "localhost:5000/app:git-0123456789ab"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			assert.Equal(t, tt.want, GitImageTag(tt.image, tt.commit))
		})
	}
}

// TestIsGitImageTag verifies that a tag counts as one of Watchtower's builds when
// its commit SHA has 12 characters.
func TestIsGitImageTag(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		tag  string
		want bool
	}{
		{name: "build", tag: "app:git-0123456789ab", want: true},
		{name: "build in a registry with a port", tag: "localhost:5000/app:git-0123456789ab", want: true},
		{name: "shorter commit SHA", tag: "app:git-0123456", want: false},
		{name: "full commit SHA", tag: "app:git-0123456789abcdef0123456789abcdef01234567", want: false},
		{name: "branch name", tag: "app:git-main", want: false},
		{name: "other tag", tag: "app:rollback", want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			assert.Equal(t, tt.want, IsGitImageTag(tt.tag))
		})
	}
}

// TestShortCommit verifies that the short form of a commit SHA has 12 characters.
func TestShortCommit(t *testing.T) {
	t.Parallel()

	assert.Equal(t, "7ab67c773bf4", ShortCommit("7ab67c773bf4bf670a97bc7b03a032a7fbd80892"))
	assert.Equal(t, "7ab67c7", ShortCommit(" 7ab67c7\n"))
	assert.Empty(t, ShortCommit(""))
}

// TestHasPinnedBuild verifies that a container counts as pinned to its build
// when it has a commit stamp and was created from the ID of its image.
func TestHasPinnedBuild(t *testing.T) {
	t.Parallel()

	imageID := "sha256:" + strings.Repeat("a", 64)
	stamp := map[string]string{labels.GitLastCommit: "abc123"}

	tests := []struct {
		name   string
		image  string
		labels map[string]string
		want   bool
	}{
		{name: "build created from its image ID", image: imageID, labels: stamp, want: true},
		{name: "build that Podman names by its bare image ID", image: strings.Repeat("a", 64), labels: stamp, want: true},
		{name: "build created from its image name", image: "app:latest", labels: stamp, want: false},
		{name: "other image created from its image ID", image: imageID, labels: nil, want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			c := modelfixture.Container(
				containerfixture.WithImageName(tt.image),
				containerfixture.WithImageID(imageID),
				containerfixture.WithLabels(tt.labels),
			)

			assert.Equal(t, tt.want, HasPinnedBuild(c))
		})
	}
}

func TestImageRevision(t *testing.T) {
	t.Parallel()

	t.Run("nil container", func(t *testing.T) {
		t.Parallel()

		commit, tag := imageRevision(nil)
		assert.Empty(t, commit)
		assert.Empty(t, tag)
	})

	t.Run("git shortsha image name", func(t *testing.T) {
		t.Parallel()

		commit, tag := imageRevision(imageContainer("localhost:5000/app:git-aaa111bbbbcc", "", ""))
		assert.Equal(t, "aaa111bbbbcc", commit)
		assert.Empty(t, tag)
	})

	t.Run("git shortsha in another tag of the image", func(t *testing.T) {
		t.Parallel()

		c := modelfixture.Container(
			containerfixture.WithImageName("app:latest"),
			containerfixture.WithRepoTags([]string{"app:latest", "app:git-aaa111bbbbcc"}),
		)

		commit, tag := imageRevision(c)
		assert.Equal(t, "aaa111bbbbcc", commit)
		assert.Empty(t, tag)
	})

	t.Run("ignores non git tags", func(t *testing.T) {
		t.Parallel()

		commit, tag := imageRevision(imageContainer("app:latest", "", ""))
		assert.Empty(t, commit)
		assert.Empty(t, tag)
	})
}

func TestGitSHAFromRef(t *testing.T) {
	t.Parallel()

	assert.Equal(t, "aaa111bbbbcc", gitSHAFromRef("app:git-aaa111bbbbcc"))
	assert.Equal(t, "aaa111bbbbcc", gitSHAFromRef("localhost:5000/app:git-aaa111bbbbcc"))
	assert.Empty(t, gitSHAFromRef("app:latest"))
	assert.Empty(t, gitSHAFromRef("app:git-short"))
	assert.Empty(t, gitSHAFromRef("app@sha256:deadbeef"))
	assert.Empty(t, gitSHAFromRef(""))
}

// imageContainer returns a container with an image name and optional OCI
// annotations. Without annotations its image info is missing, as for an image
// that is no longer present.
//
// Parameters:
//   - imageName: Image reference the container runs.
//   - revision: OCI revision label, or empty.
//   - version: OCI version label, or empty.
//
// Returns:
//   - *container.Container: Container built from inspect data.
func imageContainer(imageName, revision, version string) *container.Container {
	if revision == "" && version == "" {
		return modelfixture.ContainerWithoutImageInfo(containerfixture.WithImageName(imageName))
	}

	imageLabels := map[string]string{}
	if revision != "" {
		imageLabels[oci.RevisionLabel] = revision
	}

	if version != "" {
		imageLabels[oci.VersionLabel] = version
	}

	return modelfixture.Container(
		containerfixture.WithImageName(imageName),
		containerfixture.WithImageLabels(imageLabels),
	)
}
