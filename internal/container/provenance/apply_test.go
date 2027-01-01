package provenance

import (
	"maps"
	"slices"
	"testing"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nicholas-fedor/watchtower/internal/container/labels"
	"github.com/nicholas-fedor/watchtower/internal/git/semver"
	gitConfig "github.com/nicholas-fedor/watchtower/internal/settings/config/git"
	"github.com/nicholas-fedor/watchtower/internal/testutil/containerfixture"
	"github.com/nicholas-fedor/watchtower/internal/testutil/modelfixture"
)

// TestGitWrappers verifies the container's Git helpers: resolving the Git
// association, deciding whether to monitor, and reading and applying Git stamps
// and associations.
func TestGitWrappers(t *testing.T) {
	t.Parallel()

	t.Run("ResolveAssociation", func(t *testing.T) {
		t.Parallel()

		t.Run("returns false for a nil container", func(t *testing.T) {
			t.Parallel()

			assoc, ok := ResolveAssociation(nil, gitConfig.Defaults{})
			assert.False(t, ok)
			assert.Equal(t, Association{}, assoc)
		})

		t.Run("prefers a git-repo label over an image mapping", func(t *testing.T) {
			t.Parallel()

			c := modelfixture.Container(
				containerfixture.WithImageName("myapp:latest"),
				containerfixture.WithLabels(map[string]string{
					labels.GitRepo: "https://github.com/org/from-label.git",
					labels.GitRef:  "release",
				}),
			)

			assoc, ok := ResolveAssociation(c, gitConfig.Defaults{
				Images: map[string]gitConfig.Image{
					"myapp:latest": {Repo: "https://github.com/org/from-map.git", Ref: "mapped"},
				},
			})
			assert.True(t, ok)
			assert.Equal(t, "https://github.com/org/from-label.git", assoc.Repo)
			assert.Equal(t, "release", assoc.Ref)
		})

		t.Run("uses an exact image mapping when labels are absent", func(t *testing.T) {
			t.Parallel()

			c := modelfixture.Container(containerfixture.WithImageName("myapp:latest"))

			assoc, ok := ResolveAssociation(c, gitConfig.Defaults{
				Images: map[string]gitConfig.Image{
					"myapp:latest": {Repo: "https://github.com/org/mapped.git", Ref: "v1"},
				},
			})
			assert.True(t, ok)
			assert.Equal(t, "https://github.com/org/mapped.git", assoc.Repo)
			assert.Equal(t, "v1", assoc.Ref)
		})

		t.Run("returns false when the container is not associated", func(t *testing.T) {
			t.Parallel()

			c := modelfixture.Container(containerfixture.WithImageName("nginx:latest"))
			assoc, ok := ResolveAssociation(c, gitConfig.Defaults{})
			assert.False(t, ok)
			assert.Equal(t, Association{}, assoc)
		})
	})

	t.Run("ShouldMonitor", func(t *testing.T) {
		t.Parallel()

		t.Run("returns false for a nil container", func(t *testing.T) {
			t.Parallel()

			assert.False(t, ShouldMonitor(nil, nil, gitConfig.Defaults{Enable: true}))
		})

		t.Run("returns false for Watchtower even when associated", func(t *testing.T) {
			t.Parallel()

			c := modelfixture.Container(containerfixture.WithLabels(map[string]string{
				labels.Watchtower: "true",
				labels.GitRepo:    "https://github.com/nicholas-fedor/watchtower.git",
			}))

			assert.False(t, ShouldMonitor(nil, c, gitConfig.Defaults{Enable: true}))
		})

		t.Run("returns true when associated and monitoring is enabled", func(t *testing.T) {
			t.Parallel()

			c := modelfixture.Container(containerfixture.WithLabels(map[string]string{
				labels.GitRepo: "https://github.com/org/app.git",
			}))

			assert.True(t, ShouldMonitor(nil, c, gitConfig.Defaults{Enable: true}))
		})

		t.Run("returns false when the container turns watch off", func(t *testing.T) {
			t.Parallel()

			c := modelfixture.Container(containerfixture.WithLabels(map[string]string{
				labels.GitRepo:  "https://github.com/org/app.git",
				labels.GitWatch: "false",
			}))

			assert.False(t, ShouldMonitor(nil, c, gitConfig.Defaults{Enable: true}))
		})

		t.Run("returns false when watch is on but the container is not associated", func(t *testing.T) {
			t.Parallel()

			c := modelfixture.Container(
				containerfixture.WithImageName("nginx:latest"),
				containerfixture.WithLabels(map[string]string{labels.GitWatch: "true"}),
			)
			nop := zerolog.Nop()

			assert.False(t, ShouldMonitor(&nop, c, gitConfig.Defaults{}))
		})
	})

	t.Run("LastGitStamp", func(t *testing.T) {
		t.Parallel()

		t.Run("returns empty values for a nil container", func(t *testing.T) {
			t.Parallel()

			commit, tag := LastStamp(nil)
			assert.Empty(t, commit)
			assert.Empty(t, tag)
		})

		t.Run("reads last-commit and last-tag labels", func(t *testing.T) {
			t.Parallel()

			c := modelfixture.Container(containerfixture.WithLabels(map[string]string{
				labels.GitLastCommit: "abc123",
				labels.GitLastTag:    "v1.2.3",
			}))

			commit, tag := LastStamp(c)
			assert.Equal(t, "abc123", commit)
			assert.Equal(t, "v1.2.3", tag)
		})
	})

	t.Run("ApplyGitStamp", func(t *testing.T) {
		t.Parallel()

		t.Run("is a no-op for a nil container", func(t *testing.T) {
			t.Parallel()

			ApplyGitStamp(nil, "abc", "v1.0.0")
		})

		t.Run("removes both labels without a commit", func(t *testing.T) {
			t.Parallel()

			c := modelfixture.Container()
			ApplyGitStamp(c, "abc123", "v1.2.3")
			ApplyGitStamp(c, "", "")

			_, ok := c.GetLabel(labels.GitLastCommit)
			assert.False(t, ok)

			_, ok = c.GetLabel(labels.GitLastTag)
			assert.False(t, ok)
		})

		t.Run("writes the commit and omits an empty tag", func(t *testing.T) {
			t.Parallel()

			c := modelfixture.Container()
			c.SetLabel(labels.GitLastTag, "v0.1.0")
			ApplyGitStamp(c, "abc123", "")

			commit, ok := c.GetLabel(labels.GitLastCommit)
			assert.True(t, ok)
			assert.Equal(t, "abc123", commit)

			_, ok = c.GetLabel(labels.GitLastTag)
			assert.False(t, ok)
		})

		t.Run("writes commit and tag", func(t *testing.T) {
			t.Parallel()

			c := modelfixture.Container()
			ApplyGitStamp(c, "abc123", "v1.2.3")

			commit, tag := LastStamp(c)
			assert.Equal(t, "abc123", commit)
			assert.Equal(t, "v1.2.3", tag)
		})
	})

	t.Run("ApplyGitAssociation", func(t *testing.T) {
		t.Parallel()

		t.Run("is a no-op for a nil container or empty repo", func(t *testing.T) {
			t.Parallel()

			ApplyGitAssociation(nil, Association{Repo: "https://github.com/org/app.git"})

			c := modelfixture.Container()
			ApplyGitAssociation(c, Association{})
			assert.NotContains(t, c.ContainerInfo().Config.Labels, labels.GitRepo)
		})

		t.Run("persists association labels and watch", func(t *testing.T) {
			t.Parallel()

			c := modelfixture.Container()
			ApplyGitAssociation(c, Association{
				Repo:         "https://github.com/org/app.git",
				Ref:          "main",
				Policy:       semver.PolicyPatch,
				Host:         "https://git.example.com:3000",
				Dockerfile:   "build/docker/Dockerfile",
				Context:      ".",
				persistWatch: true,
			})

			assert.Equal(t, map[string]string{
				labels.GitRepo:         "https://github.com/org/app.git",
				labels.GitRef:          "main",
				labels.GitSemverPolicy: semver.PolicyPatch,
				labels.GitHost:         "https://git.example.com:3000",
				labels.GitDockerfile:   "build/docker/Dockerfile",
				labels.GitContext:      ".",
				labels.GitWatch:        "true",
			}, c.ContainerInfo().Config.Labels)
		})

		t.Run("preserves bare local repository paths in labels", func(t *testing.T) {
			t.Parallel()

			c := modelfixture.Container()
			ApplyGitAssociation(c, Association{Repo: "../repos/app", Ref: "main"})

			repo, ok := c.GetLabel(labels.GitRepo)
			assert.True(t, ok)
			assert.Equal(t, "../repos/app", repo)
		})

		t.Run("preserves SSH identities and benign local path queries", func(t *testing.T) {
			t.Parallel()

			sshContainer := modelfixture.Container()
			ApplyGitAssociation(sshContainer, Association{Repo: "ssh://git@git.example.com/org/app.git"})
			sshRepo, ok := sshContainer.GetLabel(labels.GitRepo)
			assert.True(t, ok)
			assert.Equal(t, "ssh://git@git.example.com/org/app.git", sshRepo)

			pathContainer := modelfixture.Container()
			ApplyGitAssociation(pathContainer, Association{Repo: "/srv/repos/app?release=1"})
			pathRepo, ok := pathContainer.GetLabel(labels.GitRepo)
			assert.True(t, ok)
			assert.Equal(t, "/srv/repos/app?release=1", pathRepo)
		})

		t.Run("redacts credentials before persisting labels", func(t *testing.T) {
			t.Parallel()

			c := modelfixture.Container()
			ApplyGitAssociation(c, Association{
				Repo: "https://user:secret@github.com/org/app.git?access_token=query#main",
				Host: "https://user:host-secret@git.example.com:3000",
				Ref:  "main",
			})

			repo, ok := c.GetLabel(labels.GitRepo)
			assert.True(t, ok)
			assert.Equal(t, "https://github.com/org/app.git#main", repo)
			assert.NotContains(t, repo, "secret")

			host, ok := c.GetLabel(labels.GitHost)
			assert.True(t, ok)
			assert.Equal(t, "https://git.example.com:3000", host)
			assert.NotContains(t, host, "secret")
		})

		t.Run("removes association labels when a repository cannot be sanitized", func(t *testing.T) {
			t.Parallel()

			c := modelfixture.Container(containerfixture.WithLabels(map[string]string{
				labels.GitRepo: "https://user:secret@github.com/org/app.git",
			}))
			ApplyGitAssociation(c, Association{Repo: "://invalid"})

			_, ok := c.GetLabel(labels.GitRepo)
			assert.False(t, ok)
		})

		t.Run("does not persist process defaults", func(t *testing.T) {
			t.Parallel()

			c := modelfixture.Container()
			ApplyGitAssociation(c, Association{
				Repo:                  "https://github.com/org/app.git",
				Ref:                   "main",
				Policy:                semver.PolicyNone,
				Dockerfile:            "Dockerfile",
				Context:               ".",
				RefFromDefault:        true,
				PolicyFromDefault:     true,
				DockerfileFromDefault: true,
				ContextFromDefault:    true,
			})

			assert.Equal(t, map[string]string{
				labels.GitRepo: "https://github.com/org/app.git",
			}, c.ContainerInfo().Config.Labels)
		})

		t.Run("omits empty optional fields and removes stale labels", func(t *testing.T) {
			t.Parallel()

			c := modelfixture.Container(containerfixture.WithLabels(map[string]string{
				labels.GitRepo:         "https://github.com/org/old.git",
				labels.GitRef:          "old",
				labels.GitSemverPolicy: semver.PolicyMajor,
				labels.GitHost:         "https://old.example.com",
				labels.GitDockerfile:   "old/Dockerfile",
				labels.GitContext:      "old",
			}))
			ApplyGitAssociation(c, Association{Repo: "https://github.com/org/app.git"})

			assert.Equal(t, map[string]string{
				labels.GitRepo: "https://github.com/org/app.git",
			}, c.ContainerInfo().Config.Labels)
		})

		// The source container's own git-watch label decides whether the
		// replacement carries git-watch=true. Only an enabling value persists,
		// so the git-enable configuration option keeps applying otherwise.
		t.Run("persists only an enabling git-watch label", func(t *testing.T) {
			t.Parallel()

			tests := []struct {
				name      string
				watch     string
				present   bool
				wantWatch bool
			}{
				{name: "absent"},
				{name: "true", watch: "true", present: true, wantWatch: true},
				{name: "yes", watch: " YES ", present: true, wantWatch: true},
				{name: "false", watch: "false", present: true},
				{name: "unknown", watch: "maybe", present: true},
				{name: "blank", watch: " ", present: true},
			}

			for _, tt := range tests {
				t.Run(tt.name, func(t *testing.T) {
					t.Parallel()

					sourceLabels := map[string]string{labels.GitRepo: "https://github.com/org/app.git"}
					if tt.present {
						sourceLabels[labels.GitWatch] = tt.watch
					}

					c := modelfixture.Container(containerfixture.WithLabels(sourceLabels))
					assoc, ok := ResolveAssociation(c, gitConfig.Defaults{})
					require.True(t, ok)
					ApplyGitAssociation(c, assoc)

					watch, ok := c.GetLabel(labels.GitWatch)
					assert.Equal(t, tt.wantWatch, ok)

					if tt.wantWatch {
						assert.Equal(t, "true", watch)
					}
				})
			}
		})
	})
}

// TestAssociation_Labels covers the cases where no association is written and
// checks that ApplyGitAssociation clears every label Labels can write. The
// ApplyGitAssociation cases cover each label's value.
func TestAssociation_Labels(t *testing.T) {
	t.Parallel()

	t.Run("returns nil without a repository", func(t *testing.T) {
		t.Parallel()

		assert.Nil(t, Association{Ref: "main"}.Labels())
	})

	t.Run("returns nil when the repository cannot be redacted", func(t *testing.T) {
		t.Parallel()

		assert.Nil(t, Association{Repo: "://invalid", Ref: "main"}.Labels())
	})

	t.Run("omits a host that is not an API origin", func(t *testing.T) {
		t.Parallel()

		got := Association{Repo: "https://github.com/org/app.git", Host: "git.example.com=gitea"}.Labels()
		assert.NotContains(t, got, labels.GitHost)
	})

	// ApplyGitAssociation clears a fixed list of labels before writing. A label
	// Labels writes that the list leaves out would survive from the previous
	// association.
	t.Run("writes only labels that ApplyGitAssociation clears", func(t *testing.T) {
		t.Parallel()

		got := Association{
			Repo:         "https://github.com/org/app.git",
			Ref:          "main",
			Policy:       semver.PolicyPatch,
			Host:         "https://git.example.com",
			Dockerfile:   "Dockerfile",
			Context:      ".",
			persistWatch: true,
		}.Labels()

		assert.ElementsMatch(t, associationLabelKeys, slices.Collect(maps.Keys(got)))
	})
}

// TestDiscardUpdate verifies that a container gets its own image name back and,
// after a Git build, its own commit label. A container doesn't get back a commit
// label that an update to a registry image removed.
func TestDiscardUpdate(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name string
		// commit is the commit that the update stamps, empty for a registry image.
		commit     string
		wantCommit string
	}{
		{name: "git build", commit: "new", wantCommit: "old"},
		{name: "registry image"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			c := modelfixture.Container(containerfixture.WithLabels(map[string]string{labels.GitLastCommit: "old"}))
			name := c.ImageName()

			c.SetImageName("app:git-new")
			c.SetReplacementImage("sha256:new")
			ApplyGitStamp(c, tt.commit, "")

			DiscardUpdate(c)

			commit, _ := LastStamp(c)
			assert.Equal(t, tt.wantCommit, commit)
			assert.Equal(t, name, c.ImageName())
			assert.Empty(t, c.ReplacementImage())
		})
	}
}
