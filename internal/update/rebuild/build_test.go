package rebuild

import (
	"bytes"
	"context"
	"net/url"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	composeApply "github.com/nicholas-fedor/watchtower/internal/compose/apply"
	"github.com/nicholas-fedor/watchtower/internal/container"
	"github.com/nicholas-fedor/watchtower/internal/container/labels"
	"github.com/nicholas-fedor/watchtower/internal/container/provenance"
	"github.com/nicholas-fedor/watchtower/internal/git"
	dockerConfig "github.com/nicholas-fedor/watchtower/internal/settings/config/docker"
	gitConfig "github.com/nicholas-fedor/watchtower/internal/settings/config/git"
	mockUpdate "github.com/nicholas-fedor/watchtower/internal/update/mocks"
	updateParams "github.com/nicholas-fedor/watchtower/internal/update/params"
	mockRebuild "github.com/nicholas-fedor/watchtower/internal/update/rebuild/mocks"
	"github.com/nicholas-fedor/watchtower/internal/update/state"
)

// TestSession_build verifies a remote Git URL build of one container. It checks
// the errors the build returns and the options it passes to Docker. It also
// checks the labels and changelog entry it records.
func TestSession_build(t *testing.T) {
	t.Parallel()

	t.Run("returns errGitNotAssociated when the container has no repo", func(t *testing.T) {
		t.Parallel()

		sess := NewSession(gitTestClient(t), composeApply.NewClient(dockerConfig.Docker{}))
		c := mockUpdate.CreateMockContainer("plain", "/plain", "nginx:latest", time.Now())
		docker := mockRebuild.NewMockImageBuilder(t)

		err := sess.build(newTestLogger(t), t.Context(), docker, c, git.CheckResult{Commit: "abc"}, updateParams.Params{}, nil)
		require.ErrorIs(t, err, errGitNotAssociated)
	})

	t.Run("returns an error when the commit is empty", func(t *testing.T) {
		t.Parallel()

		sess := NewSession(gitTestClient(t), composeApply.NewClient(dockerConfig.Docker{}))
		c := gitAssociatedContainer("id", "/app", "myapp:latest", nil)
		docker := mockRebuild.NewMockImageBuilder(t)

		err := sess.build(newTestLogger(t), t.Context(), docker, c, git.CheckResult{Stale: true}, updateParams.Params{Git: gitConfig.Defaults{Enable: true}}, nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "git remote context:")
	})

	t.Run("returns an error when the build context is cancelled", func(t *testing.T) {
		t.Parallel()

		sess := NewSession(gitTestClient(t), composeApply.NewClient(dockerConfig.Docker{}))
		c := gitAssociatedContainer("id", "/app", "myapp:latest", nil)
		docker := mockRebuild.NewMockImageBuilder(t)
		expectGitBuild(docker)

		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		err := sess.build(newTestLogger(t), ctx, docker, c, git.CheckResult{Stale: true, Commit: "abc123abc123"}, updateParams.Params{Git: gitConfig.Defaults{Enable: true}}, nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "build git image:")
	})

	t.Run("logs exactly one changelog entry resolved from the git tag", func(t *testing.T) {
		t.Parallel()

		sess := NewSession(gitTestClient(t), composeApply.NewClient(dockerConfig.Docker{}))
		c := gitAssociatedContainer("id", "/app", "myapp:latest", nil)
		docker := mockRebuild.NewMockImageBuilder(t)
		expectGitBuild(docker)

		params := updateParams.Params{EnableChangelog: true, Git: gitConfig.Defaults{Enable: true}}
		progress := state.Progress{}
		progress.AddScanned(newTestLogger(t), c, c.ImageID(), params)
		progress.MarkForUpdate(newTestLogger(t), c.ID())

		var buf bytes.Buffer

		log := zerolog.New(&buf)

		err := sess.build(
			&log,
			t.Context(),
			docker,
			c,
			git.CheckResult{Stale: true, Commit: "0123456789abcdef0123456789abcdef01234567", Tag: "v1.2.3"},
			params,
			&progress,
		)
		require.NoError(t, err)

		assert.Equal(t, 1, strings.Count(buf.String(), `"message":"Changelog"`), buf.String())
		assert.Contains(t, buf.String(), `"changelog":"https://github.com/org/app/releases/tag/v1.2.3"`)
		assert.Equal(t, "https://github.com/org/app/releases/tag/v1.2.3", progress[c.ID()].Changelog())
	})

	t.Run("keeps a nested dockerfile and context on the rebuilt container", func(t *testing.T) {
		t.Parallel()

		sess := NewSession(gitTestClient(t), composeApply.NewClient(dockerConfig.Docker{}))
		c := gitAssociatedContainer("id", "/app", "myapp:latest", map[string]string{
			labels.GitDockerfile: "build/docker/Dockerfile",
			labels.GitContext:    ".",
		})
		docker := mockRebuild.NewMockImageBuilder(t)
		expectGitBuild(docker)

		err := sess.build(
			newTestLogger(t),
			t.Context(),
			docker,
			c,
			git.CheckResult{Stale: true, Commit: "ffffffffffffffffffffffffffffffffffffffff"},
			updateParams.Params{Git: gitConfig.Defaults{Enable: true}},
			nil,
		)
		require.NoError(t, err)

		assoc, ok := provenance.ResolveAssociation(c, gitConfig.Defaults{Enable: true})
		assert.True(t, ok)
		assert.Equal(t, "build/docker/Dockerfile", assoc.Dockerfile)
		assert.Equal(t, ".", assoc.Context)

		_, watchSet := c.GetLabel(labels.GitWatch)
		assert.False(t, watchSet)
	})

	t.Run("persists git-watch only when the source label enabled it", func(t *testing.T) {
		t.Parallel()

		sess := NewSession(gitTestClient(t), composeApply.NewClient(dockerConfig.Docker{}))
		c := gitAssociatedContainer("id", "/app", "myapp:latest", map[string]string{
			labels.GitWatch: "yes",
		})
		docker := mockRebuild.NewMockImageBuilder(t)
		expectGitBuild(docker)

		err := sess.build(
			newTestLogger(t),
			t.Context(),
			docker,
			c,
			git.CheckResult{Stale: true, Commit: "ffffffffffffffffffffffffffffffffffffffff"},
			updateParams.Params{},
			nil,
		)
		require.NoError(t, err)

		got, ok := c.GetLabel(labels.GitWatch)
		assert.True(t, ok)
		assert.Equal(t, "true", got)
	})
	t.Run("does not pass a digest-pinned image as a build tag", func(t *testing.T) {
		t.Parallel()

		sess := NewSession(gitTestClient(t), composeApply.NewClient(dockerConfig.Docker{}))
		image := "ghcr.io/org/app@sha256:" + strings.Repeat("a", 64)
		commit := "0123456789abcdef0123456789abcdef01234567"
		c := gitAssociatedContainer("digest", "/digest", image, nil)

		docker := mockRebuild.NewMockImageBuilder(t)
		docker.EXPECT().
			BuildRemoteImage(mock.Anything, mock.Anything, mock.Anything, mock.Anything, []string{"ghcr.io/org/app:git-0123456789ab"}).
			Return(container.ImageID("sha256:built"), nil)

		err := sess.build(
			newTestLogger(t),
			t.Context(),
			docker,
			c,
			git.CheckResult{Stale: true, Commit: commit},
			updateParams.Params{Git: gitConfig.Defaults{Enable: true}},
			nil,
		)
		require.NoError(t, err)
		assert.Equal(t, "ghcr.io/org/app:git-0123456789ab", c.ImageName())
	})

	t.Run("moves the image name of the container to the new image", func(t *testing.T) {
		t.Parallel()

		sess := NewSession(gitTestClient(t), composeApply.NewClient(dockerConfig.Docker{}))
		commit := "0123456789abcdef0123456789abcdef01234567"
		c := gitAssociatedContainer("tag", "/tag", "myapp:latest", nil)

		docker := mockRebuild.NewMockImageBuilder(t)
		docker.EXPECT().
			BuildRemoteImage(mock.Anything, mock.Anything, mock.Anything, mock.Anything,
				[]string{"docker.io/library/myapp:git-0123456789ab", "myapp:latest"}).
			Return(container.ImageID("sha256:built"), nil)

		err := sess.build(
			newTestLogger(t),
			t.Context(),
			docker,
			c,
			git.CheckResult{Stale: true, Commit: commit},
			updateParams.Params{Git: gitConfig.Defaults{Enable: true}},
			nil,
		)
		require.NoError(t, err)
		assert.Equal(t, "myapp:latest", c.ImageName())
		assert.Equal(t, container.ImageID("sha256:built"), c.ReplacementImage())
	})

	t.Run("bounds the URL-context build by the rebuild timeout, not the Git timeout", func(t *testing.T) {
		t.Parallel()

		synctest.Test(t, func(t *testing.T) {
			sess := NewSession(git.New(newTestLogger(t), git.Options{Timeout: 50 * time.Millisecond}), composeApply.NewClient(dockerConfig.Docker{}))
			commit := "0123456789abcdef0123456789abcdef01234567"
			c := gitAssociatedContainer("timeout", "/timeout", "myapp:latest", nil)

			docker := mockRebuild.NewMockImageBuilder(t)
			docker.EXPECT().
				BuildRemoteImage(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
				Run(func(ctx context.Context, _ string, _ *url.Userinfo, _ string, _ []string) {
					deadline, ok := ctx.Deadline()
					assert.True(t, ok)
					assert.Equal(t, rebuildTimeout, time.Until(deadline))
				}).
				Return(container.ImageID("sha256:built"), nil)

			err := sess.build(
				newTestLogger(t),
				t.Context(),
				docker,
				c,
				git.CheckResult{Stale: true, Commit: commit},
				updateParams.Params{Git: gitConfig.Defaults{Enable: true}},
				nil,
			)
			require.NoError(t, err)
		})
	})

	t.Run("keeps a build that returns nil after its timeout elapses", func(t *testing.T) {
		t.Parallel()

		synctest.Test(t, func(t *testing.T) {
			sess := NewSession(gitTestClient(t), composeApply.NewClient(dockerConfig.Docker{}))
			c := gitAssociatedContainer("timeout", "/timeout", "myapp:latest", nil)
			commit := "0123456789abcdef0123456789abcdef01234567"

			docker := mockRebuild.NewMockImageBuilder(t)
			docker.EXPECT().
				BuildRemoteImage(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
				RunAndReturn(func(ctx context.Context, _ string, _ *url.Userinfo, _ string, _ []string) (container.ImageID, error) {
					<-ctx.Done()

					return "sha256:built", nil
				}).
				Once()

			err := sess.build(
				newTestLogger(t),
				t.Context(),
				docker,
				c,
				git.CheckResult{Stale: true, Commit: commit},
				updateParams.Params{Git: gitConfig.Defaults{Enable: true}},
				nil,
			)

			require.NoError(t, err)
			assert.Equal(t, container.ImageID("sha256:built"), sess.built[c.ID()])
		})
	})

	// The builder fetches every non-http clone URL over HTTPS, so it gets the
	// token for the clone host. A plaintext http clone URL stays http, and the
	// builder clones it anonymously.
	t.Run("gives the builder the credentials for the https context of each clone url", func(t *testing.T) {
		t.Parallel()

		const commit = "ffffffffffffffffffffffffffffffffffffffff"

		tests := []struct {
			name        string
			repo        string
			remote      string
			credentials *url.Userinfo
		}{
			{
				name:        "git protocol",
				repo:        "git://github.com/org/app.git",
				remote:      "https://github.com/org/app.git#" + commit,
				credentials: url.UserPassword("x-access-token", "tok"),
			},
			{
				name:        "self-hosted ssh without an owner",
				repo:        "git@git.example.com:app.git",
				remote:      "https://git.example.com/app.git#" + commit,
				credentials: url.UserPassword("git", "tok"),
			},
			{
				name:   "plaintext http",
				repo:   "http://git.example.com/org/app.git",
				remote: "http://git.example.com/org/app.git#" + commit,
			},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				t.Parallel()

				client := git.New(newTestLogger(t), git.Options{Token: "tok", Timeout: time.Second})
				sess := NewSession(client, composeApply.NewClient(dockerConfig.Docker{}))
				c := gitAssociatedContainer("id", "/app", "myapp:latest", map[string]string{
					labels.GitRepo: tt.repo,
				})
				docker := mockRebuild.NewMockImageBuilder(t)
				docker.EXPECT().
					BuildRemoteImage(mock.Anything, tt.remote, tt.credentials, mock.Anything, mock.Anything).
					Return("sha256:built", nil).
					Once()

				err := sess.build(
					newTestLogger(t),
					t.Context(),
					docker,
					c,
					git.CheckResult{Stale: true, Commit: commit},
					updateParams.Params{Git: gitConfig.Defaults{Enable: true}},
					nil,
				)
				require.NoError(t, err)
			})
		}
	})
}

// Test_gitImageTag verifies the name:git-<shortsha> tag of a Git build.
func Test_gitImageTag(t *testing.T) {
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

			image, commit, want := tt.image, tt.commit, tt.want

			assert.Equal(t, want, gitImageTag(image, commit))
		})
	}
}
