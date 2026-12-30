package provenance

import (
	"strings"
	"unicode"

	"github.com/distribution/reference"

	"github.com/nicholas-fedor/watchtower/internal/container"
	"github.com/nicholas-fedor/watchtower/internal/container/labels"
	"github.com/nicholas-fedor/watchtower/internal/container/oci"
	"github.com/nicholas-fedor/watchtower/internal/git/semver"
)

// gitImageTagPrefix is the tag prefix Watchtower writes as name:git-<shortsha>.
const gitImageTagPrefix = "git-"

// shortCommitLen is the number of characters in the short form of a commit SHA.
const shortCommitLen = 12

// minGitSHAPrefix is the shortest hex prefix treated as a Git object name.
const minGitSHAPrefix = 7

// LastStamp returns the last observed commit and tag from container labels.
//
// Parameters:
//   - c: Container to inspect.
//
// Returns:
//   - string: Last stamped commit SHA, or empty.
//   - string: Last stamped tag, or empty.
func LastStamp(c *container.Container) (string, string) {
	if c == nil {
		return "", ""
	}

	return label(c, labels.GitLastCommit), label(c, labels.GitLastTag)
}

// Baseline returns the running revision to compare against a remote tip.
//
// Stamp labels win. When they are absent, the image's OCI revision/version
// or a name:git-<shortsha> tag is used. An empty result means Watchtower
// does not know what is running and must not rebuild only to write a stamp.
//
// Parameters:
//   - c: Container to inspect.
//
// Returns:
//   - string: Known commit SHA or short SHA, or empty.
//   - string: Known tag, or empty.
func Baseline(c *container.Container) (string, string) {
	commit, tag := LastStamp(c)
	if commit != "" || tag != "" {
		return commit, tag
	}

	return imageRevision(c)
}

// CanMoveImageName reports whether a Git rebuild can move an image name to its
// new image.
//
// An image ID and a digest always refer to the same image. A
// name:git-<shortsha> tag names one commit, so a rebuild from another commit
// gets its own tag. A name that isn't a valid reference can't be a tag.
//
// Parameters:
//   - name: Image name to check.
//
// Returns:
//   - bool: True when the name can move, false otherwise.
func CanMoveImageName(name string) bool {
	ref, err := reference.ParseAnyReference(name)
	if err != nil {
		return false
	}

	_, pinned := ref.(reference.Digested)

	return !pinned && gitSHAFromRef(name) == ""
}

// GitImageTag returns the name:git-<shortsha> tag of an image that Watchtower
// builds from Git.
//
// Parameters:
//   - imageName: Image name of the container.
//   - commit: Full commit SHA.
//
// Returns:
//   - string: The tag, in the repository of the image name.
func GitImageTag(imageName, commit string) string {
	suffix := ":" + gitImageTagPrefix + ShortCommit(commit)

	named, err := reference.ParseNormalizedNamed(imageName)
	if err != nil {
		base := imageName
		if i := strings.LastIndex(base, ":"); i > 0 && !strings.Contains(base[i:], "/") {
			base = base[:i]
		}

		return base + suffix
	}

	return named.Name() + suffix
}

// IsGitImageTag reports whether a tag has the form that [GitImageTag] writes.
//
// Parameters:
//   - tag: Image reference to check.
//
// Returns:
//   - bool: False when the commit SHA has another length.
func IsGitImageTag(tag string) bool {
	return len(gitSHAFromRef(tag)) == shortCommitLen
}

// ShortCommit returns the short form of a commit SHA.
//
// Parameters:
//   - commit: Full or short commit SHA.
//
// Returns:
//   - string: The first 12 characters, or the whole SHA when it has fewer.
func ShortCommit(commit string) string {
	commit = strings.TrimSpace(commit)
	if len(commit) <= shortCommitLen {
		return commit
	}

	return commit[:shortCommitLen]
}

// HasPinnedBuild reports whether a container was created from the ID of an
// image that Watchtower built from Git.
//
// The image name of such a container refers to another image, which isn't an
// update for the container.
//
// Parameters:
//   - c: Container to inspect.
//
// Returns:
//   - bool: True when the container is pinned to its build, false otherwise.
func HasPinnedBuild(c *container.Container) bool {
	commit, _ := LastStamp(c)
	if commit == "" {
		return false
	}

	info := c.ContainerInfo()
	if info == nil || info.Config == nil {
		return false
	}

	// Podman names an untagged image by its bare ID in the container's config,
	// while the inspect data has the ID with its "sha256:" prefix.
	return strings.TrimPrefix(info.Config.Image, "sha256:") == strings.TrimPrefix(info.Image, "sha256:")
}

// imageRevision returns a commit and tag inferred from the running image.
//
// Parameters:
//   - c: Container whose image name and inspect labels are read.
//
// Returns:
//   - string: OCI revision or git-<shortsha> tag, or empty.
//   - string: OCI image version when it looks like a semver tag, or empty.
func imageRevision(c *container.Container) (string, string) {
	if c == nil {
		return "", ""
	}

	ann := oci.Read(c)
	commit := strings.TrimSpace(ann.Revision)

	tag := semver.Baseline(ann.Version)

	if commit == "" {
		commit = gitSHAFromRef(c.ImageName())
	}

	if commit == "" && c.HasImageInfo() {
		if info := c.ImageInfo(); info != nil {
			for _, ref := range info.RepoTags {
				commit = gitSHAFromRef(ref)
				if commit != "" {
					break
				}
			}
		}
	}

	return commit, tag
}

// gitSHAFromRef returns the hex SHA from a name:git-<sha> image reference.
//
// Parameters:
//   - ref: Image name including tag.
//
// Returns:
//   - string: Hex SHA from a git- tag, or empty.
func gitSHAFromRef(ref string) string {
	tag := imageTag(ref)
	if !strings.HasPrefix(tag, gitImageTagPrefix) {
		return ""
	}

	sha := tag[len(gitImageTagPrefix):]
	if !isHexSHA(sha) || len(sha) < minGitSHAPrefix {
		return ""
	}

	return sha
}

// imageTag returns the tag of a name:tag reference. Host ports are ignored.
//
// Parameters:
//   - ref: Image name including tag.
//
// Returns:
//   - string: Tag, or empty when the reference has none.
func imageTag(ref string) string {
	ref = strings.TrimSpace(ref)
	if ref == "" || strings.Contains(ref, "@") {
		return ""
	}

	slash := strings.LastIndex(ref, "/")

	colon := strings.LastIndex(ref, ":")
	if colon <= slash {
		return ""
	}

	return ref[colon+1:]
}

// isHexSHA reports whether s is a non-empty hexadecimal string.
//
// Parameters:
//   - s: Candidate SHA or prefix.
//
// Returns:
//   - bool: True when s is only hexadecimal digits.
func isHexSHA(s string) bool {
	if s == "" {
		return false
	}

	for _, r := range s {
		if !unicode.Is(unicode.ASCII_Hex_Digit, r) {
			return false
		}
	}

	return true
}
