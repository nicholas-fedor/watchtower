package provenance

import (
	"github.com/nicholas-fedor/watchtower/internal/container"
	"github.com/nicholas-fedor/watchtower/internal/container/labels"
)

// ApplyGitStamp writes git-last-commit and git-last-tag onto container create
// labels, or removes them for an image that isn't a Git build.
//
// Parameters:
//   - c: Concrete container whose create labels will be mutated.
//   - commit: SHA to stamp. Both labels are removed when it is empty.
//   - tag: Tag to stamp. Its label is removed when it is empty.
func ApplyGitStamp(c *container.Container, commit, tag string) {
	c.DeleteLabel(labels.GitLastCommit)
	c.DeleteLabel(labels.GitLastTag)

	if commit == "" {
		return
	}

	c.SetLabel(labels.GitLastCommit, commit)

	if tag != "" {
		c.SetLabel(labels.GitLastTag, tag)
	}
}

// DiscardUpdate drops what an update set for a container's replacement, so that
// the replacement runs the container's own image.
//
// Parameters:
//   - c: Container that Watchtower recreates without its update.
func DiscardUpdate(c *container.Container) {
	commit, _ := LastStamp(c)
	c.DiscardUpdate()

	// An update to a registry image leaves the container without a Git commit
	// label. With that label, a container created from an image ID counts as
	// pinned to its Git build and gets no more registry updates.
	if commit == "" {
		ApplyGitStamp(c, "", "")
	}
}

// ApplyGitAssociation writes the labels [Association.Labels] returns onto a
// container that is about to be recreated.
//
// Every association label on the container is removed first. A label the new
// association leaves out does not survive from the old one. A container
// without a repository is left unchanged.
//
// Parameters:
//   - c: Concrete container whose create labels will be mutated.
//   - assoc: Resolved repo, ref, policy, and build paths.
func ApplyGitAssociation(c *container.Container, assoc Association) {
	if c == nil || assoc.Repo == "" {
		return
	}

	for _, key := range associationLabelKeys {
		c.DeleteLabel(key)
	}

	for key, value := range assoc.Labels() {
		c.SetLabel(key, value)
	}
}
