package rebuild

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	dockerContainer "github.com/moby/moby/api/types/container"

	composeApply "github.com/nicholas-fedor/watchtower/internal/compose/apply"
	composeLabels "github.com/nicholas-fedor/watchtower/internal/compose/labels"
	composeProject "github.com/nicholas-fedor/watchtower/internal/compose/project"
	"github.com/nicholas-fedor/watchtower/internal/container"
	"github.com/nicholas-fedor/watchtower/internal/container/labels"
	"github.com/nicholas-fedor/watchtower/internal/container/provenance"
	"github.com/nicholas-fedor/watchtower/internal/git"
	"github.com/nicholas-fedor/watchtower/internal/git/project"
	dockerConfig "github.com/nicholas-fedor/watchtower/internal/settings/config/docker"
	gitConfig "github.com/nicholas-fedor/watchtower/internal/settings/config/git"
	updateConfig "github.com/nicholas-fedor/watchtower/internal/settings/config/update"
	"github.com/nicholas-fedor/watchtower/internal/testutil/containerfixture"
	"github.com/nicholas-fedor/watchtower/internal/testutil/modelfixture"
	mockUpdate "github.com/nicholas-fedor/watchtower/internal/update/mocks"
	updateParams "github.com/nicholas-fedor/watchtower/internal/update/params"
	mockRebuild "github.com/nicholas-fedor/watchtower/internal/update/rebuild/mocks"
	"github.com/nicholas-fedor/watchtower/internal/update/state"
)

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

// gitTestClient returns a Git client with a one-second timeout that logs to t.
//
// Parameters:
//   - t: Test that receives the log lines.
//
// Returns:
//   - *git.Client: The client.
func gitTestClient(t *testing.T) *git.Client {
	t.Helper()

	return git.New(newTestLogger(t), git.Options{Timeout: time.Second})
}

// startedItem returns a running container as Compose reports it.
//
// Parameters:
//   - id: The container ID.
//   - started: The start time. Zero leaves out the inspection, as a failed one
//     does.
//
// Returns:
//   - composeApply.Container: The reported container.
func startedItem(id container.ContainerID, started time.Time) composeApply.Container {
	item := composeApply.Container{ID: id, Running: true}
	if !started.IsZero() {
		item.Inspected = modelfixture.Container(containerfixture.WithContainerState(
			dockerContainer.State{Running: true, StartedAt: started.Format(time.RFC3339Nano)},
		))
	}

	return item
}

// expectGitBuild expects one remote Git build and answers it with an image ID
// derived from the first tag, or with the context's error once it is done.
//
// Parameters:
//   - client: Mocked container client.
func expectGitBuild(client *mockRebuild.MockImageBuilder) {
	client.EXPECT().BuildRemoteImage(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).RunAndReturn(
		func(ctx context.Context, _ string, _ *url.Userinfo, _ string, tags []string) (container.ImageID, error) {
			err := ctx.Err()
			if err != nil {
				return "", err
			}

			if len(tags) > 0 {
				return container.ImageID("sha256:gitbuild" + tags[0]), nil
			}

			return "sha256:gitbuild", nil
		},
	).Once()
}

// gitAssociatedContainer returns a running container associated with the
// Git repository https://github.com/org/app.git on its main branch.
//
// Parameters:
//   - id: Container ID.
//   - name: Container name.
//   - image: Image reference the container runs.
//   - extra: Labels added to the Git association labels.
//
// Returns:
//   - *container.Container: The configured container.
func gitAssociatedContainer(id, name, image string, extra map[string]string) *container.Container {
	labels := map[string]string{
		labels.GitRepo: "https://github.com/org/app.git",
		labels.GitRef:  "main",
	}

	maps.Copy(labels, extra)

	return mockUpdate.CreateMockContainerWithConfig(
		id,
		name,
		image,
		true,
		false,
		time.Now().Add(-time.Hour),
		&dockerContainer.Config{
			Image:  image,
			Labels: labels,
		},
	)
}

// TestNewSession verifies that a new session starts with empty result and built
// maps.
func TestNewSession(t *testing.T) {
	t.Parallel()

	t.Run("returns empty result and built maps", func(t *testing.T) {
		t.Parallel()

		client := gitTestClient(t)
		sess := NewSession(client, composeApply.NewClient(dockerConfig.Docker{}))

		require.NotNil(t, sess)
		assert.Equal(t, client, sess.client)
		assert.Empty(t, sess.results)
		assert.Empty(t, sess.built)
	})
}

// TestSession_storeAndResult verifies that a stored Git check result is returned
// for its container.
func TestSession_storeAndResult(t *testing.T) {
	t.Parallel()

	t.Run("does nothing when the session is nil", func(t *testing.T) {
		t.Parallel()

		var sess *Session

		sess.store("abc", git.CheckResult{Stale: true, Commit: "deadbeef"})
		got, ok := sess.result("abc")
		assert.False(t, ok)
		assert.Equal(t, git.CheckResult{}, got)
	})

	t.Run("stores and retrieves a check result", func(t *testing.T) {
		t.Parallel()

		sess := NewSession(gitTestClient(t), composeApply.NewClient(dockerConfig.Docker{}))
		want := git.CheckResult{Stale: true, Commit: "abc123", Tag: "v1.2.3", Kind: "tag", Ref: "v1.2.3"}

		sess.store("c1", want)
		got, ok := sess.result("c1")
		assert.True(t, ok)
		assert.Equal(t, want, got)
	})

	t.Run("returns false for an unknown container", func(t *testing.T) {
		t.Parallel()

		sess := NewSession(gitTestClient(t), composeApply.NewClient(dockerConfig.Docker{}))
		_, ok := sess.result("missing")
		assert.False(t, ok)
	})
}

// TestSession_Watching verifies which containers Git monitoring applies to.
func TestSession_Watching(t *testing.T) {
	t.Parallel()

	t.Run("is false when the session is nil", func(t *testing.T) {
		t.Parallel()

		var sess *Session

		c := gitAssociatedContainer("id", "/app", "myapp:latest", nil)

		assert.False(t, sess.Watching(newTestLogger(t), c, updateParams.Params{Git: gitConfig.Defaults{Enable: true}}))
	})

	t.Run("is false when the client is nil", func(t *testing.T) {
		t.Parallel()

		sess := &Session{}
		c := gitAssociatedContainer("id", "/app", "myapp:latest", nil)

		assert.False(t, sess.Watching(newTestLogger(t), c, updateParams.Params{Git: gitConfig.Defaults{Enable: true}}))
	})

	t.Run("is true for an associated container when monitoring is enabled", func(t *testing.T) {
		t.Parallel()

		sess := NewSession(gitTestClient(t), composeApply.NewClient(dockerConfig.Docker{}))
		c := gitAssociatedContainer("id", "/app", "myapp:latest", nil)

		assert.True(t, sess.Watching(newTestLogger(t), c, updateParams.Params{Git: gitConfig.Defaults{Enable: true}}))
	})

	t.Run("is false when git-watch is false", func(t *testing.T) {
		t.Parallel()

		sess := NewSession(gitTestClient(t), composeApply.NewClient(dockerConfig.Docker{}))
		c := gitAssociatedContainer("id", "/app", "myapp:latest", map[string]string{
			labels.GitWatch: "false",
		})

		assert.False(t, sess.Watching(newTestLogger(t), c, updateParams.Params{Git: gitConfig.Defaults{Enable: true}}))
	})

	t.Run("is false for an unassociated container", func(t *testing.T) {
		t.Parallel()

		sess := NewSession(gitTestClient(t), composeApply.NewClient(dockerConfig.Docker{}))
		c := mockUpdate.CreateMockContainer("id", "/app", "myapp:latest", time.Now())

		assert.False(t, sess.Watching(newTestLogger(t), c, updateParams.Params{Git: gitConfig.Defaults{Enable: true}}))
	})

	t.Run("is false for Watchtower itself", func(t *testing.T) {
		t.Parallel()

		sess := NewSession(gitTestClient(t), composeApply.NewClient(dockerConfig.Docker{}))
		c := mockUpdate.CreateMockContainerWithConfig(
			"wt",
			"/watchtower",
			"nickfedor/watchtower:latest",
			true,
			false,
			time.Now(),
			&dockerContainer.Config{
				Image: "nickfedor/watchtower:latest",
				Labels: map[string]string{
					"com.centurylinklabs.watchtower": "true",
					labels.GitRepo:                   "https://github.com/nicholas-fedor/watchtower.git",
					labels.GitWatch:                  "true",
				},
			},
		)

		assert.False(t, sess.Watching(newTestLogger(t), c, updateParams.Params{Git: gitConfig.Defaults{Enable: true}}))
	})
}

// TestSession_PrepareRebuilds verifies which stale Git-associated containers are
// rebuilt, and how a failed build is recorded. It also checks that a container
// whose compose-dir is not a Compose project is skipped rather than rebuilt.
func TestSession_PrepareRebuilds(t *testing.T) {
	t.Parallel()

	t.Run("returns immediately when the session or client is nil", func(t *testing.T) {
		t.Parallel()

		failed := map[container.ContainerID]error{}
		c := gitAssociatedContainer("id", "/app", "myapp:latest", nil)
		c.SetStale(true)

		var sess *Session
		sess.PrepareRebuilds(
			newTestLogger(t),
			t.Context(),
			mockRebuild.NewMockImageBuilder(t),
			[]*container.Container{c},
			updateParams.Params{},
			nil,
			failed,
		)
		assert.Empty(t, failed)

		sess = &Session{results: map[container.ContainerID]git.CheckResult{}}
		sess.PrepareRebuilds(
			newTestLogger(t),
			t.Context(),
			mockRebuild.NewMockImageBuilder(t),
			[]*container.Container{c},
			updateParams.Params{},
			nil,
			failed,
		)
		assert.Empty(t, failed)
	})

	t.Run("skips containers that are not stale or have no stored stale result", func(t *testing.T) {
		t.Parallel()

		sess := NewSession(gitTestClient(t), composeApply.NewClient(dockerConfig.Docker{}))
		sess.apply = mockRebuild.NewMockApplier(t)
		fresh := gitAssociatedContainer("fresh", "/fresh", "myapp:latest", nil)
		staleNoResult := gitAssociatedContainer("none", "/none", "myapp:latest", nil)
		staleFreshResult := gitAssociatedContainer("stored", "/stored", "myapp:latest", nil)

		staleNoResult.SetStale(true)
		staleFreshResult.SetStale(true)
		sess.store(staleFreshResult.ID(), git.CheckResult{Stale: false})

		failed := map[container.ContainerID]error{}
		// The mock has no expectations, so a build or image removal fails
		// the test.
		docker := mockRebuild.NewMockImageBuilder(t)
		sess.PrepareRebuilds(newTestLogger(t), t.Context(), docker, []*container.Container{fresh, staleNoResult, staleFreshResult}, updateParams.Params{}, nil, failed)

		assert.Empty(t, failed)
	})

	t.Run("skips monitor-only and no-pull containers", func(t *testing.T) {
		t.Parallel()

		sess := NewSession(gitTestClient(t), composeApply.NewClient(dockerConfig.Docker{}))
		sess.apply = mockRebuild.NewMockApplier(t)
		monitor := gitAssociatedContainer("mon", "/mon", "myapp:latest", map[string]string{
			"com.centurylinklabs.watchtower.monitor-only": "true",
		})
		noPull := gitAssociatedContainer("np", "/np", "myapp:latest", map[string]string{
			"com.centurylinklabs.watchtower.no-pull": "true",
		})

		monitor.SetStale(true)
		noPull.SetStale(true)
		sess.store(monitor.ID(), git.CheckResult{Stale: true, Commit: "abc123abc123"})
		sess.store(noPull.ID(), git.CheckResult{Stale: true, Commit: "abc123abc123"})

		failed := map[container.ContainerID]error{}
		docker := mockRebuild.NewMockImageBuilder(t)
		sess.PrepareRebuilds(newTestLogger(t), t.Context(), docker, []*container.Container{monitor, noPull}, updateParams.Params{Git: gitConfig.Defaults{Enable: true}}, nil, failed)

		assert.Empty(t, failed)
		assert.Empty(t, sess.built)
	})

	t.Run("records a failed build and unmarks the container stale", func(t *testing.T) {
		t.Parallel()

		sess := NewSession(gitTestClient(t), composeApply.NewClient(dockerConfig.Docker{}))
		sess.apply = mockRebuild.NewMockApplier(t)
		c := gitAssociatedContainer("fail", "/fail", "myapp:latest", nil)
		c.SetStale(true)
		sess.store(c.ID(), git.CheckResult{Stale: true, Commit: ""})

		failed := map[container.ContainerID]error{}
		docker := mockRebuild.NewMockImageBuilder(t)
		sess.PrepareRebuilds(newTestLogger(t), t.Context(), docker, []*container.Container{c}, updateParams.Params{Git: gitConfig.Defaults{Enable: true}}, nil, failed)

		assert.Contains(t, failed, c.ID())
		assert.False(t, c.IsStale())
	})

	t.Run("builds a stale associated container", func(t *testing.T) {
		t.Parallel()

		sess := NewSession(gitTestClient(t), composeApply.NewClient(dockerConfig.Docker{}))
		sess.apply = mockRebuild.NewMockApplier(t)
		c := gitAssociatedContainer("ok", "/ok", "myapp:latest", nil)
		c.SetStale(true)
		sess.store(c.ID(), git.CheckResult{Stale: true, Commit: "0123456789abcdef0123456789abcdef01234567", Tag: "v1.0.0"})

		failed := map[container.ContainerID]error{}
		docker := mockRebuild.NewMockImageBuilder(t)
		expectGitBuild(docker)

		progress := &state.Progress{}
		sess.PrepareRebuilds(newTestLogger(t), t.Context(), docker, []*container.Container{c}, updateParams.Params{Git: gitConfig.Defaults{Enable: true}}, progress, failed)

		assert.Empty(t, failed)
		assert.Contains(t, sess.built, c.ID())
		assert.Equal(t, "myapp:latest", c.ImageName())
		assert.Equal(t, sess.built[c.ID()], c.ReplacementImage())
		commit, tag := provenance.LastStamp(c)
		assert.Equal(t, "0123456789abcdef0123456789abcdef01234567", commit)
		assert.Equal(t, "v1.0.0", tag)
		assert.Empty(t, sess.applied)
	})

	t.Run("leaves the image name to a container outside Git monitoring that updates to it", func(t *testing.T) {
		t.Parallel()

		const (
			imageName = "docker.io/library/myapp:latest"
			commitTag = "docker.io/library/myapp:git-0123456789ab"
		)

		tests := []struct {
			name  string
			image string
			stale bool
			tags  []string
		}{
			{name: "same name", image: imageName, stale: true, tags: []string{commitTag}},
			{name: "same name in another form", image: "myapp:latest", stale: true, tags: []string{commitTag}},
			{name: "same name without an update", image: imageName, stale: false, tags: []string{commitTag, imageName}},
			{name: "another name", image: "myapp:dev", stale: true, tags: []string{commitTag, imageName}},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				t.Parallel()

				sess := NewSession(gitTestClient(t), mockRebuild.NewMockApplier(t))
				built := gitAssociatedContainer("built", "/built", imageName, nil)
				built.SetStale(true)
				sess.store(built.ID(), git.CheckResult{Stale: true, Commit: "0123456789abcdef0123456789abcdef01234567"})

				pulled := mockUpdate.CreateMockContainer("pulled", "/pulled", tt.image, time.Now())
				pulled.SetStale(tt.stale)

				docker := mockRebuild.NewMockImageBuilder(t)
				docker.EXPECT().BuildRemoteImage(mock.Anything, mock.Anything, mock.Anything, mock.Anything, tt.tags).
					Return(container.ImageID("sha256:built"), nil).Once()

				failed := map[container.ContainerID]error{}
				err := sess.PrepareRebuilds(newTestLogger(t), t.Context(), docker, []*container.Container{built, pulled}, updateParams.Params{Git: gitConfig.Defaults{Enable: true}}, nil, failed)

				require.NoError(t, err)
				assert.Empty(t, failed)
				assert.Equal(t, imageName, built.ImageName())
				assert.Equal(t, container.ImageID("sha256:built"), built.ReplacementImage())
			})
		}
	})

	t.Run("skips when compose-dir is set but the path is not a compose project", func(t *testing.T) {
		t.Parallel()

		missing := filepath.Join(t.TempDir(), "missing")
		applier := mockRebuild.NewMockApplier(t)
		sess := NewSession(gitTestClient(t), composeApply.NewClient(dockerConfig.Docker{}))
		sess.apply = applier

		c := gitAssociatedContainer("api", "/api", "webstack-api:latest", map[string]string{
			labels.ComposeDir:                 missing,
			composeLabels.ComposeServiceLabel: "api",
		})
		c.SetStale(true)
		sess.store(c.ID(), git.CheckResult{Stale: true, Commit: "abc"})

		failed := map[container.ContainerID]error{}
		docker := mockRebuild.NewMockImageBuilder(t)
		sess.PrepareRebuilds(newTestLogger(t), t.Context(), docker, []*container.Container{c}, updateParams.Params{Git: gitConfig.Defaults{Enable: true}}, nil, failed)

		assert.NotContains(t, failed, c.ID())
		assert.False(t, c.IsStale())
		assert.Empty(t, sess.built)
		assert.Empty(t, sess.applied)
	})

	t.Run("skips a scanned container when compose-dir is set but the path is not a compose project", func(t *testing.T) {
		t.Parallel()

		missing := filepath.Join(t.TempDir(), "missing")
		applier := mockRebuild.NewMockApplier(t)
		sess := NewSession(gitTestClient(t), composeApply.NewClient(dockerConfig.Docker{}))
		sess.apply = applier

		c := gitAssociatedContainer("api", "/api", "webstack-api:latest", map[string]string{
			labels.ComposeDir:                 missing,
			composeLabels.ComposeServiceLabel: "api",
		})
		c.SetStale(true)
		sess.store(c.ID(), git.CheckResult{Stale: true, Commit: "abc"})

		params := updateParams.Params{Git: gitConfig.Defaults{Enable: true}}
		log := newTestLogger(t)
		progress := &state.Progress{}
		progress.AddScanned(log, c, container.ImageID("git:abc"), params)

		failed := map[container.ContainerID]error{}
		docker := mockRebuild.NewMockImageBuilder(t)
		sess.PrepareRebuilds(log, t.Context(), docker, []*container.Container{c}, params, progress, failed)
		progress.UpdateFailed(log, failed)

		report := progress.Report(log)

		assert.NotContains(t, failed, c.ID())
		assert.False(t, c.IsStale())
		assert.Empty(t, sess.built)
		assert.Empty(t, sess.applied)
		require.Len(t, report.Skipped(), 1)
		assert.Equal(t, c.ID(), report.Skipped()[0].ID())
		assert.Contains(t, report.Skipped()[0].Error(), composeProject.ErrProjectDir.Error())
		assert.Empty(t, report.Failed())
		assert.Empty(t, report.Scanned())
	})
}

// TestSession_PrepareRebuilds_reportsItsEnd verifies when PrepareRebuilds
// returns the end of its context. The context's deadline passes during the
// second of two Compose applies. The error of an apply that the deadline cuts
// short includes the deadline. An earlier apply that ran out of its own time
// doesn't count.
func TestSession_PrepareRebuilds_reportsItsEnd(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		// applyErrs holds the error of each apply, in order.
		applyErrs []error
		wantErr   error
	}{
		{
			name:      "the deadline cuts an apply short",
			applyErrs: []error{nil, fmt.Errorf("%w: signal: killed", context.DeadlineExceeded)},
			wantErr:   context.DeadlineExceeded,
		},
		{
			name:      "an apply runs out of its own time before the deadline",
			applyErrs: []error{context.DeadlineExceeded, nil},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
				defer cancel()

				var applies int

				applier := mockRebuild.NewMockApplier(t)
				applier.EXPECT().Apply(mock.Anything, mock.Anything).
					RunAndReturn(func(_ context.Context, req composeApply.Request) (composeApply.Report, error) {
						err := tt.applyErrs[applies]
						applies++

						if applies == len(tt.applyErrs) {
							time.Sleep(2 * time.Minute)
						}

						service := req.Services[0]

						return composeApply.Report{Containers: []composeApply.Container{{Service: service, Name: service, ID: container.ContainerID("new-" + service)}}}, err
					}).Times(len(tt.applyErrs))

				sess := NewSession(gitTestClient(t), applier)
				sess.checkout = func(context.Context, string, string, project.CheckoutOptions) error { return nil }

				stale := make([]*container.Container, 0, len(tt.applyErrs))

				for _, name := range []string{"api", "worker"} {
					c := gitAssociatedContainer(name, "/"+name, name+":latest", map[string]string{
						labels.ComposeDir:                 writeComposeProjectDir(t),
						composeLabels.ComposeProjectLabel: name,
						composeLabels.ComposeServiceLabel: name,
					})
					c.SetStale(true)
					sess.store(c.ID(), git.CheckResult{Stale: true, Commit: "abc"})
					stale = append(stale, c)
				}

				failed := map[container.ContainerID]error{}
				err := sess.PrepareRebuilds(
					newTestLogger(t),
					ctx,
					mockRebuild.NewMockImageBuilder(t),
					stale,
					updateParams.Params{Git: gitConfig.Defaults{Enable: true}},
					nil,
					failed,
				)

				require.ErrorIs(t, err, tt.wantErr)
				assert.Len(t, failed, 1)
			})
		})
	}
}

// TestSession_PrepareRebuilds_reportsItsEndForReplicas verifies that
// PrepareRebuilds returns the end of its context for a replica that an earlier
// apply already recorded as failed. The replicas of the service have different
// Compose files, which puts them in separate applies. The first apply fails and
// reports both replicas. The deadline cuts the second one short.
func TestSession_PrepareRebuilds_reportsItsEndForReplicas(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()

		replicas := []composeApply.Container{
			{Service: "api", Name: "app-api-1", ID: "api-1"},
			{Service: "api", Name: "app-api-2", ID: "api-2"},
		}

		applier := mockRebuild.NewMockApplier(t)
		applier.EXPECT().Apply(mock.Anything, mock.Anything).
			Return(composeApply.Report{Containers: replicas}, errors.New("port is already allocated")).Once()
		applier.EXPECT().Apply(mock.Anything, mock.Anything).
			RunAndReturn(func(ctx context.Context, _ composeApply.Request) (composeApply.Report, error) {
				time.Sleep(2 * time.Minute)

				return composeApply.Report{Containers: replicas}, ctx.Err()
			}).Once()

		sess := NewSession(gitTestClient(t), applier)
		sess.checkout = func(context.Context, string, string, project.CheckoutOptions) error { return nil }

		log := newTestLogger(t)
		dir := writeComposeProjectDir(t)
		params := updateParams.Params{Git: gitConfig.Defaults{Enable: true}}
		progress := &state.Progress{}
		stale := make([]*container.Container, 0, len(replicas))

		for i, configFiles := range []string{"compose.yaml", "compose.yaml,override.yaml"} {
			c := gitAssociatedContainer(string(replicas[i].ID), "/"+replicas[i].Name, "app-api:latest", map[string]string{
				labels.ComposeDir:                     dir,
				composeLabels.ComposeProjectLabel:     "app",
				composeLabels.ComposeServiceLabel:     "api",
				composeLabels.ComposeConfigFilesLabel: configFiles,
			})
			c.SetStale(true)
			sess.store(c.ID(), git.CheckResult{Stale: true, Commit: "abc"})
			progress.AddScanned(log, c, "", params)
			stale = append(stale, c)
		}

		failed := map[container.ContainerID]error{}
		err := sess.PrepareRebuilds(log, ctx, mockRebuild.NewMockImageBuilder(t), stale, params, progress, failed)

		require.ErrorIs(t, err, context.DeadlineExceeded)
		assert.Len(t, failed, len(replicas))
	})
}

// TestSession_PrepareRebuilds_endAfterFailedStep verifies that PrepareRebuilds
// returns no error when its deadline passes after a checkout, a build, or an
// apply failed but before that step returns. A checkout restores the project's
// files in that time and an apply lists its containers.
func TestSession_PrepareRebuilds_endAfterFailedStep(t *testing.T) {
	t.Parallel()

	errPort := errors.New("port is already allocated")
	errDockerfile := errors.New("dockerfile parse error")

	// outOfTime fails once the time limit of the step has passed.
	outOfTime := func(ctx context.Context) error {
		<-ctx.Done()

		return ctx.Err()
	}

	tests := []struct {
		name string
		// limit is the time limit of the step that fails. The deadline of
		// PrepareRebuilds is ten seconds later.
		limit time.Duration
		// checkout, build, and apply wait for their step to fail and return its
		// error. A nil checkout succeeds at once. A case with a build uses a
		// container outside any Compose project.
		checkout func(ctx context.Context) error
		build    func(ctx context.Context) error
		apply    func(ctx context.Context) error
		wantErr  error
	}{
		{
			name:     "the checkout ran out of its own time",
			limit:    time.Second,
			checkout: outOfTime,
			wantErr:  errStepTimeout,
		},
		{
			name:    "the apply ran out of its own time",
			limit:   rebuildTimeout,
			apply:   outOfTime,
			wantErr: errStepTimeout,
		},
		{
			name:  "the apply failed within its time",
			limit: rebuildTimeout,
			apply: func(context.Context) error {
				time.Sleep(rebuildTimeout - time.Second)

				return errPort
			},
			wantErr: errPort,
		},
		{
			name:    "the build ran out of its own time",
			limit:   rebuildTimeout,
			build:   outOfTime,
			wantErr: errStepTimeout,
		},
		{
			name:  "the build failed within its time",
			limit: rebuildTimeout,
			build: func(context.Context) error {
				time.Sleep(rebuildTimeout - time.Second)

				return errDockerfile
			},
			wantErr: errDockerfile,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), tt.limit+10*time.Second)
				defer cancel()

				applier := mockRebuild.NewMockApplier(t)
				if tt.apply != nil {
					applier.EXPECT().Apply(mock.Anything, mock.Anything).
						RunAndReturn(func(ctx context.Context, _ composeApply.Request) (composeApply.Report, error) {
							err := tt.apply(ctx)

							time.Sleep(20 * time.Second)

							return composeApply.Report{}, err
						}).Once()
				}

				sess := NewSession(gitTestClient(t), applier)
				sess.checkout = func(ctx context.Context, _, _ string, _ project.CheckoutOptions) error {
					if tt.checkout == nil {
						return nil
					}

					err := tt.checkout(ctx)

					time.Sleep(20 * time.Second)

					return err
				}

				builder := mockRebuild.NewMockImageBuilder(t)

				var projectLabels map[string]string

				if tt.build != nil {
					builder.EXPECT().BuildRemoteImage(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
						RunAndReturn(func(ctx context.Context, _ string, _ *url.Userinfo, _ string, _ []string) (container.ImageID, error) {
							err := tt.build(ctx)

							time.Sleep(20 * time.Second)

							return "", err
						}).Once()
				} else {
					projectLabels = map[string]string{
						labels.ComposeDir:                 writeComposeProjectDir(t),
						composeLabels.ComposeProjectLabel: "app",
						composeLabels.ComposeServiceLabel: "api",
					}
				}

				c := gitAssociatedContainer("api", "/api", "api:latest", projectLabels)
				c.SetStale(true)
				sess.store(c.ID(), git.CheckResult{Stale: true, Commit: strings.Repeat("a", 40)})

				failed := map[container.ContainerID]error{}
				err := sess.PrepareRebuilds(newTestLogger(t), ctx, builder, []*container.Container{c},
					updateParams.Params{Git: gitConfig.Defaults{Enable: true}}, nil, failed)

				require.Error(t, ctx.Err(), "the deadline passes before the step returns")
				require.NoError(t, err)
				assert.ErrorIs(t, failed[c.ID()], tt.wantErr)
			})
		})
	}
}

// TestSession_PrepareRebuilds_stoppedBuild verifies that PrepareRebuilds returns
// the end of its context when a stop signal ends a build. The HTTP client then
// returns the signal as the error of the build, not the context's error.
func TestSession_PrepareRebuilds_stoppedBuild(t *testing.T) {
	t.Parallel()

	ctx, stop := context.WithCancelCause(t.Context())
	defer stop(nil)

	errSignal := errors.New("terminated signal received")

	builder := mockRebuild.NewMockImageBuilder(t)
	builder.EXPECT().BuildRemoteImage(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
		RunAndReturn(func(ctx context.Context, _ string, _ *url.Userinfo, _ string, _ []string) (container.ImageID, error) {
			stop(errSignal)

			return "", fmt.Errorf("read build stream: %w", context.Cause(ctx))
		}).Once()

	c := gitAssociatedContainer("api", "/api", "api:latest", nil)
	c.SetStale(true)

	sess := NewSession(gitTestClient(t), mockRebuild.NewMockApplier(t))
	sess.store(c.ID(), git.CheckResult{Stale: true, Commit: strings.Repeat("a", 40)})

	failed := map[container.ContainerID]error{}
	err := sess.PrepareRebuilds(newTestLogger(t), ctx, builder, []*container.Container{c},
		updateParams.Params{Git: gitConfig.Defaults{Enable: true}}, nil, failed)

	require.ErrorIs(t, err, context.Canceled)
	assert.ErrorIs(t, failed[c.ID()], errSignal)
}

// TestSession_PrepareRebuilds_memberFailureBeforeItsEnd verifies that
// PrepareRebuilds returns no error for a container that failed before the
// deadline. The container has no Compose service label. The apply of its
// project's other container succeeds after the deadline.
func TestSession_PrepareRebuilds_memberFailureBeforeItsEnd(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()

		applier := mockRebuild.NewMockApplier(t)
		applier.EXPECT().Apply(mock.Anything, mock.Anything).
			RunAndReturn(func(context.Context, composeApply.Request) (composeApply.Report, error) {
				time.Sleep(2 * time.Minute)

				return composeApply.Report{Containers: []composeApply.Container{{Service: "api", Name: "api", ID: "new-api"}}}, nil
			}).Once()

		sess := NewSession(gitTestClient(t), applier)
		sess.checkout = func(context.Context, string, string, project.CheckoutOptions) error { return nil }

		composeProjectLabels := map[string]string{
			labels.ComposeDir:                 writeComposeProjectDir(t),
			composeLabels.ComposeProjectLabel: "app",
		}
		unlabeled := gitAssociatedContainer("unlabeled", "/unlabeled", "unlabeled:latest", composeProjectLabels)

		composeProjectLabels[composeLabels.ComposeServiceLabel] = "api"
		api := gitAssociatedContainer("api", "/api", "api:latest", composeProjectLabels)

		stale := []*container.Container{unlabeled, api}
		for _, c := range stale {
			c.SetStale(true)
			sess.store(c.ID(), git.CheckResult{Stale: true, Commit: "abc"})
		}

		failed := map[container.ContainerID]error{}
		err := sess.PrepareRebuilds(newTestLogger(t), ctx, mockRebuild.NewMockImageBuilder(t), stale,
			updateParams.Params{Git: gitConfig.Defaults{Enable: true}}, nil, failed)

		require.NoError(t, err)
		assert.Equal(t, map[container.ContainerID]error{unlabeled.ID(): errGitComposeService}, failed)
	})
}

// TestSession_ExcludeApplied verifies that containers Compose apply already
// recreated are left out of recreation.
func TestSession_ExcludeApplied(t *testing.T) {
	t.Parallel()

	t.Run("returns the original list when the session is nil or nothing was applied", func(t *testing.T) {
		t.Parallel()

		c := gitAssociatedContainer("id", "/app", "myapp:latest", nil)
		list := []*container.Container{c}

		var sess *Session
		assert.Equal(t, list, sess.ExcludeApplied(list))

		sess = NewSession(gitTestClient(t), composeApply.NewClient(dockerConfig.Docker{}))
		assert.Equal(t, list, sess.ExcludeApplied(list))
	})

	t.Run("drops compose-applied containers", func(t *testing.T) {
		t.Parallel()

		sess := NewSession(gitTestClient(t), composeApply.NewClient(dockerConfig.Docker{}))
		applied := gitAssociatedContainer("applied", "/applied", "myapp:latest", nil)
		kept := gitAssociatedContainer("kept", "/kept", "other:latest", nil)
		sess.applied[applied.ID()] = struct{}{}

		got := sess.ExcludeApplied([]*container.Container{applied, kept})
		require.Len(t, got, 1)
		assert.Equal(t, kept.ID(), got[0].ID())
	})

	t.Run("drops the stopped containers that Compose started", func(t *testing.T) {
		t.Parallel()

		listed := func(id string, status dockerContainer.ContainerState) *container.Container {
			return modelfixture.Container(containerfixture.WithID(id), containerfixture.WithContainerState(dockerContainer.State{
				Running: status == dockerContainer.StateRunning, Status: status,
			}))
		}

		restarted := listed("restarted", dockerContainer.StateRunning)
		started := listed("started", dockerContainer.StateExited)
		stopped := listed("stopped", dockerContainer.StateExited)

		sess := NewSession(gitTestClient(t), composeApply.NewClient(dockerConfig.Docker{}))
		sess.created = append(sess.created, startedItem(restarted.ID(), time.Now()))
		sess.created = append(sess.created, startedItem(started.ID(), time.Now()))

		got := sess.ExcludeApplied([]*container.Container{restarted, started, stopped})
		assert.Equal(t, []*container.Container{restarted, stopped}, got)
	})
}

// TestSession_IncludeApplied verifies that IncludeApplied appends each
// container a Compose apply replaced or started that the plan lacks, once each.
func TestSession_IncludeApplied(t *testing.T) {
	t.Parallel()

	planned := gitAssociatedContainer("planned", "/planned", "myapp:latest", nil)
	appliedPlanned := gitAssociatedContainer("applied-planned", "/applied-planned", "myapp:latest", nil)
	appliedOut := gitAssociatedContainer("applied-out", "/applied-out", "myapp:latest", nil)
	other := gitAssociatedContainer("other", "/other", "other:latest", nil)

	t.Run("returns the plan when the session is nil or nothing was applied", func(t *testing.T) {
		t.Parallel()

		plan := []*container.Container{planned}

		var sess *Session
		assert.Equal(t, plan, sess.IncludeApplied(plan, []*container.Container{appliedOut}, updateParams.Params{}))

		sess = NewSession(gitTestClient(t), composeApply.NewClient(dockerConfig.Docker{}))
		assert.Equal(t, plan, sess.IncludeApplied(plan, []*container.Container{appliedOut}, updateParams.Params{}))
	})

	t.Run("adds the replaced containers the plan lacks", func(t *testing.T) {
		t.Parallel()

		sess := NewSession(gitTestClient(t), composeApply.NewClient(dockerConfig.Docker{}))
		sess.applied[appliedPlanned.ID()] = struct{}{}
		sess.applied[appliedOut.ID()] = struct{}{}

		got := sess.IncludeApplied(
			[]*container.Container{planned, appliedPlanned},
			[]*container.Container{planned, appliedPlanned, appliedOut, other},
			updateParams.Params{},
		)
		assert.Equal(t, []*container.Container{planned, appliedPlanned, appliedOut}, got)
	})

	t.Run("adds the containers that started after the listing", func(t *testing.T) {
		t.Parallel()

		listedStart := time.Date(2026, time.March, 4, 5, 6, 7, 0, time.UTC)

		listed := func(id string, startedAt time.Time) *container.Container {
			return modelfixture.Container(containerfixture.WithID(id), containerfixture.WithContainerState(dockerContainer.State{
				Running: true, Status: dockerContainer.StateRunning, StartedAt: startedAt.Format(time.RFC3339Nano),
			}))
		}

		kept := listed("kept", listedStart)
		unreported := listed("unreported", listedStart)
		restarted := listed("restarted", listedStart)
		unknown := listed("unknown", listedStart)
		neverStarted := listed("never-started", time.Time{})

		sess := NewSession(gitTestClient(t), composeApply.NewClient(dockerConfig.Docker{}))
		sess.created = append(sess.created, startedItem(kept.ID(), listedStart.In(time.FixedZone("UTC-7", -7*60*60))))
		sess.created = append(sess.created, startedItem(restarted.ID(), listedStart.Add(time.Nanosecond)))
		sess.created = append(sess.created, startedItem(unknown.ID(), time.Time{}))
		sess.created = append(sess.created, startedItem(neverStarted.ID(), time.Time{}))

		got := sess.IncludeApplied(nil, []*container.Container{kept, unreported, restarted, unknown, neverStarted}, updateParams.Params{})
		assert.Equal(t, []*container.Container{restarted, unknown, neverStarted}, got)
	})
}

// TestSession_IncludeApplied_cutOff verifies when IncludeApplied adds the vpn
// container because the app container has lost its network. That happens when
// an earlier session started vpn again and ended before it rebound app. The
// vpn container itself isn't monitored. It counts only while the session
// applies its Compose project, which the web container belongs to.
func TestSession_IncludeApplied_cutOff(t *testing.T) {
	t.Parallel()

	first := time.Date(2026, time.March, 4, 5, 6, 7, 0, time.UTC)
	second, third := first.Add(time.Hour), first.Add(2*time.Hour)

	running := func(startedAt time.Time) dockerContainer.State {
		return dockerContainer.State{
			Running: true, Status: dockerContainer.StateRunning, StartedAt: startedAt.Format(time.RFC3339Nano),
		}
	}
	exited := func(startedAt time.Time) dockerContainer.State {
		return dockerContainer.State{Status: dockerContainer.StateExited, StartedAt: startedAt.Format(time.RFC3339Nano)}
	}

	crashing := running(second)
	crashing.Restarting = true

	dir := writeComposeProjectDir(t)
	byLabel := map[string]string{labels.ComposeDir: dir}

	tests := []struct {
		name string
		vpn  dockerContainer.State
		app  dockerContainer.State
		// networkMode is the network mode of app, container:vpn-id by default.
		networkMode string
		// links holds the legacy links of app.
		links []string
		// project is the Compose project of vpn. The web container belongs to
		// webstack.
		project string
		// member holds the labels that web has apart from its project.
		member map[string]string
		// unchecked is true when the session didn't check Git for web.
		unchecked bool
		params    updateParams.Params
		// started and applied are what Compose applies of the session reported.
		started map[container.ContainerID]time.Time
		applied map[container.ContainerID]struct{}
		want    []string
	}{
		{name: "vpn started after app", vpn: running(second), app: running(first), project: "webstack", member: byLabel, want: []string{"vpn"}},
		{
			name: "the compose-project configuration option selects the project",
			vpn:  running(second), app: running(first), project: "webstack",
			params: updateParams.Params{ComposeProjects: map[string]string{"webstack": dir}},
			want:   []string{"vpn"},
		},
		{name: "app started after vpn", vpn: running(first), app: running(second), project: "webstack", member: byLabel},
		{name: "app doesn't run", vpn: running(second), app: exited(first), project: "webstack", member: byLabel},
		{name: "vpn doesn't run", vpn: exited(second), app: running(first), project: "webstack", member: byLabel},
		{name: "vpn keeps crashing", vpn: crashing, app: running(first), project: "webstack", member: byLabel},
		{name: "app has its own network", vpn: running(second), app: running(first), networkMode: "bridge", project: "webstack", member: byLabel},
		{
			// Docker updates the address of a linked container when it restarts.
			name: "app has a legacy link to vpn",
			vpn:  running(second), app: running(first), networkMode: "bridge", links: []string{"/vpn:/app/vpn"},
			project: "webstack", member: byLabel,
		},
		{name: "vpn belongs to another project", vpn: running(second), app: running(first), project: "media", member: byLabel},
		{name: "vpn belongs to no project", vpn: running(second), app: running(first), member: byLabel},
		{
			name: "neither vpn nor web belongs to a project",
			vpn:  running(second), app: running(first),
			member: map[string]string{labels.ComposeDir: dir, composeLabels.ComposeProjectLabel: ""},
		},
		{name: "Watchtower doesn't apply the project", vpn: running(second), app: running(first), project: "webstack"},
		{name: "Git check failed", vpn: running(second), app: running(first), project: "webstack", member: byLabel, unchecked: true},
		{
			name: "web is monitor-only",
			vpn:  running(second), app: running(first), project: "webstack",
			member: map[string]string{labels.ComposeDir: dir, labels.MonitorOnly: "true"},
		},
		{
			name: "no-restart configuration option",
			vpn:  running(second), app: running(first), project: "webstack", member: byLabel,
			params: updateParams.Params{NoRestart: true},
		},
		{
			name: "Compose restarted app",
			vpn:  running(second), app: running(first), project: "webstack", member: byLabel,
			started: map[container.ContainerID]time.Time{"app-id": third},
			want:    []string{"app"},
		},
		{
			name: "Compose restarted app at an unknown time",
			vpn:  running(second), app: running(first), project: "webstack", member: byLabel,
			started: map[container.ContainerID]time.Time{"app-id": {}},
			want:    []string{"app"},
		},
		{
			name: "Compose replaced app",
			vpn:  running(second), app: running(first), project: "webstack", member: byLabel,
			applied: map[container.ContainerID]struct{}{"app-id": {}},
			want:    []string{"app"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			memberLabels := map[string]string{composeLabels.ComposeProjectLabel: "webstack"}
			maps.Copy(memberLabels, tt.member)

			web := gitAssociatedContainer("web-id", "/web", "web:latest", memberLabels)
			vpn := modelfixture.Container(
				containerfixture.WithName("/vpn"),
				containerfixture.WithID("vpn-id"),
				containerfixture.WithContainerState(tt.vpn),
				containerfixture.WithLabels(map[string]string{composeLabels.ComposeProjectLabel: tt.project}),
			)
			app := modelfixture.Container(
				containerfixture.WithName("/app"),
				containerfixture.WithID("app-id"),
				containerfixture.WithContainerState(tt.app),
				containerfixture.WithNetworkMode(cmp.Or(tt.networkMode, "container:vpn-id")),
				containerfixture.WithLinks(tt.links),
			)

			sess := NewSession(gitTestClient(t), composeApply.NewClient(dockerConfig.Docker{}))
			for id, started := range tt.started {
				sess.created = append(sess.created, startedItem(id, started))
			}

			maps.Copy(sess.applied, tt.applied)

			if !tt.unchecked {
				sess.store(web.ID(), git.CheckResult{})
			}

			var got []string
			for _, c := range sess.IncludeApplied(nil, []*container.Container{web, vpn, app}, tt.params) {
				got = append(got, c.Name())
			}

			assert.Equal(t, tt.want, got)
		})
	}
}

// TestSession_AcceptReplaced checks that the retries of a failed Compose apply
// end once the session built the container from a Git URL and replaced it.
func TestSession_AcceptReplaced(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		// built is true when the session built the container from a Git URL.
		built bool
		// newID is the ID of the container's replacement, or empty without one.
		newID container.ContainerID
		// wantStale is true when the next check still retries the container.
		wantStale bool
	}{
		{name: "built and replaced", built: true, newID: "new", wantStale: false},
		{name: "built, failed replacement", built: true, newID: "", wantStale: true},
		{name: "replaced for a dependency", built: false, newID: "new", wantStale: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			repo, commit := initGitRepo(t)
			log := newTestLogger(t)
			params := updateParams.Params{Git: gitConfig.Defaults{Enable: true}}
			sess := NewSession(gitTestClient(t), composeApply.NewClient(dockerConfig.Docker{}))

			c := gitAssociatedContainer("api", "/api", "webstack-api:latest", map[string]string{
				labels.GitRepo:                    repo,
				labels.GitLastCommit:              commit,
				composeLabels.ComposeProjectLabel: "webstack",
				composeLabels.ComposeServiceLabel: "api",
			})

			result, err := git.CheckContainer(t.Context(), sess.client, c, params.Git)
			require.NoError(t, err)

			sess.client.RejectApply(c, result)

			progress := &state.Progress{}
			progress.AddScanned(log, c, c.ImageID(), params)
			progress.SetNewContainerID(log, c.ID(), tt.newID)

			if tt.built {
				sess.built[c.ID()] = "sha256:built"
			}

			sess.AcceptReplaced([]*container.Container{c}, progress)

			stale, _, err := sess.Check(t.Context(), c, params)
			require.NoError(t, err)
			assert.Equal(t, tt.wantStale, stale)
		})
	}

	t.Run("nil session", func(t *testing.T) {
		t.Parallel()

		var sess *Session

		assert.NotPanics(t, func() { sess.AcceptReplaced(nil, nil) })
	})
}

// TestSession_NoRestartBuiltIDs verifies the snapshot of containers built
// during a no-restart update.
func TestSession_NoRestartBuiltIDs(t *testing.T) {
	t.Parallel()

	t.Run("returns nil for a nil session or when restarts are enabled", func(t *testing.T) {
		t.Parallel()

		var sess *Session
		assert.Nil(t, sess.NoRestartBuiltIDs(updateParams.Params{NoRestart: true}))

		sess = NewSession(gitTestClient(t), composeApply.NewClient(dockerConfig.Docker{}))
		sess.built["built"] = "sha256:git"
		assert.Nil(t, sess.NoRestartBuiltIDs(updateParams.Params{}))
	})

	t.Run("returns a copy of the built container IDs during a no-restart update", func(t *testing.T) {
		t.Parallel()

		sess := NewSession(gitTestClient(t), composeApply.NewClient(dockerConfig.Docker{}))
		sess.built["built"] = "sha256:git"

		got := sess.NoRestartBuiltIDs(updateParams.Params{NoRestart: true})
		assert.Equal(t, map[container.ContainerID]struct{}{"built": {}}, got)

		got["other"] = struct{}{}

		assert.Len(t, sess.built, 1, "the snapshot must not share the session's map")
	})
}

// TestSession_BuildOnlyIDs verifies that only a no-restart session returns IDs,
// and only for containers whose Git check found a newer commit.
func TestSession_BuildOnlyIDs(t *testing.T) {
	t.Parallel()

	rebuilt := mockUpdate.CreateMockContainer("rebuilt", "/rebuilt", "app:latest", time.Now())
	current := mockUpdate.CreateMockContainer("current", "/current", "app:latest", time.Now())

	for _, c := range []*container.Container{rebuilt, current} {
		c.SetStale(true)
	}

	sess := NewSession(gitTestClient(t), composeApply.NewClient(dockerConfig.Docker{}))
	sess.store(rebuilt.ID(), git.CheckResult{Stale: true})
	sess.store(current.ID(), git.CheckResult{})

	containers := []*container.Container{rebuilt, current}

	assert.Equal(t, map[container.ContainerID]struct{}{"rebuilt": {}},
		sess.BuildOnlyIDs(containers, updateParams.Params{NoRestart: true}))
	assert.Nil(t, sess.BuildOnlyIDs(containers, updateParams.Params{}))
}

// TestSession_ComposeReplicas verifies that a container maps to the other
// containers of its service and project when the session applies that service
// through Compose. A container without other replicas has an entry as well.
func TestSession_ComposeReplicas(t *testing.T) {
	t.Parallel()

	replica := func(id, project, service string, extra map[string]string) *container.Container {
		containerLabels := map[string]string{
			composeLabels.ComposeProjectLabel: project,
			composeLabels.ComposeServiceLabel: service,
		}
		maps.Copy(containerLabels, extra)

		return modelfixture.Container(
			containerfixture.WithID(id),
			containerfixture.WithName("/"+id),
			containerfixture.WithLabels(containerLabels),
		)
	}

	projectDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(projectDir, "compose.yaml"), []byte("services: {}\n"), 0o600))

	composeDir := map[string]string{labels.ComposeDir: projectDir}
	applied := replica("web-api-1", "web", "api", composeDir)
	unmonitored := replica("web-api-2", "web", "api", nil)
	single := replica("web-cache-1", "web", "cache", composeDir)
	current := replica("web-db-1", "web", "db", composeDir)
	remote := replica("blog-api-1", "blog", "api", nil)

	listed := []*container.Container{
		applied,
		unmonitored,
		single,
		current,
		replica("web-db-2", "web", "db", nil),
		remote,
		replica("blog-api-2", "blog", "api", nil),
		replica("web-api-run-1", "web", "api", map[string]string{composeLabels.ComposeOneOffLabel: "True"}),
	}

	sess := NewSession(gitTestClient(t), composeApply.NewClient(dockerConfig.Docker{}))
	sess.store(applied.ID(), git.CheckResult{Stale: true})
	sess.store(single.ID(), git.CheckResult{Stale: true})
	sess.store(current.ID(), git.CheckResult{})
	sess.store(remote.ID(), git.CheckResult{Stale: true})

	containers := []*container.Container{applied, single, current, remote}
	for _, c := range containers {
		c.SetStale(true)
	}

	assert.Equal(t, map[container.ContainerID][]*container.Container{applied.ID(): {unmonitored}, single.ID(): nil},
		sess.ComposeReplicas(containers, listed, updateParams.Params{}))
	assert.Nil(t, sess.ComposeReplicas(containers, listed, updateParams.Params{NoRestart: true}))
}

// TestSession_ComposeContainerIDs checks which containers a session reports
// as created by its Compose applies. The update session inspects them to
// rebind those that join a container it recreates later. An apply that failed
// partway counts too, while a build-only apply recreates nothing and adds none.
func TestSession_ComposeContainerIDs(t *testing.T) {
	t.Parallel()

	reported := []composeApply.Container{
		{Service: "api", Name: "/api", ID: "new-api", ImageID: "sha256:api"},
		{Service: "worker", Name: "/worker", ID: "new-worker", ImageID: "sha256:worker"},
		{Service: "worker", Name: "/worker-2"},
	}

	tests := []struct {
		name      string
		applyErr  error
		noRestart bool
		want      []container.ContainerID
	}{
		{
			name: "an apply that recreates containers",
			want: []container.ContainerID{"new-api", "new-worker"},
		},
		{
			name:     "an apply that failed partway",
			applyErr: errors.New("compose up: worker failed to start"),
			want:     []container.ContainerID{"new-api", "new-worker"},
		},
		{
			name:      "a build-only apply",
			noRestart: true,
			want:      nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			dir := writeComposeProjectDir(t)
			applier := mockRebuild.NewMockApplier(t)
			applier.EXPECT().Apply(mock.Anything, mock.Anything).Return(composeApply.Report{Containers: reported}, tt.applyErr).Once()

			sess := NewSession(gitTestClient(t), composeApply.NewClient(dockerConfig.Docker{}))
			sess.apply = applier
			sess.checkout = func(context.Context, string, string, project.CheckoutOptions) error { return nil }

			members := make([]*container.Container, 0, 2)

			for _, service := range []string{"api", "worker"} {
				c := gitAssociatedContainer(service, "/"+service, "webstack-"+service+":latest", map[string]string{
					labels.ComposeDir:                 dir,
					composeLabels.ComposeProjectLabel: "webstack",
					composeLabels.ComposeServiceLabel: service,
				})
				c.SetStale(true)
				sess.store(c.ID(), git.CheckResult{Stale: true, Commit: "0123456789abcdef0123456789abcdef01234567"})
				members = append(members, c)
			}

			sess.PrepareRebuilds(
				newTestLogger(t),
				t.Context(),
				mockRebuild.NewMockImageBuilder(t),
				members,
				updateParams.Params{NoRestart: tt.noRestart, Git: gitConfig.Defaults{Enable: true}},
				nil,
				map[container.ContainerID]error{},
			)

			assert.Equal(t, tt.want, sess.ComposeContainerIDs())
		})
	}

	t.Run("a nil session reports none", func(t *testing.T) {
		t.Parallel()

		var sess *Session
		assert.Nil(t, sess.ComposeContainerIDs())
	})
}

// TestSession_Replaced checks that a session returns the listed containers that
// Compose replaced, without one that it started again.
func TestSession_Replaced(t *testing.T) {
	t.Parallel()

	replaced := modelfixture.Container(containerfixture.WithID("app-id"))
	restarted := modelfixture.Container(containerfixture.WithID("vpn-id"))
	listed := []*container.Container{restarted, replaced}

	sess := NewSession(gitTestClient(t), composeApply.NewClient(dockerConfig.Docker{}))
	sess.applied["app-id"] = struct{}{}
	sess.created = append(sess.created, startedItem("vpn-id", time.Now()))

	assert.Equal(t, []*container.Container{replaced}, sess.Replaced(listed))
	assert.Len(t, listed, 2)

	var none *Session
	assert.Empty(t, none.Replaced(listed))
}

// TestSession_RunningCompose checks which of the containers that Compose
// reported a session returns. A container counts when it runs. If the apply couldn't inspect one that Compose kept,
// the session returns the listed container with its ID. A replacement has only
// its ID and its name then, because the commit may have changed its network mode.
func TestSession_RunningCompose(t *testing.T) {
	t.Parallel()

	api := modelfixture.Container(containerfixture.WithID("api-id"), containerfixture.WithNetworkMode("container:vpn"))

	sess := NewSession(gitTestClient(t), composeApply.NewClient(dockerConfig.Docker{}))
	sess.created = []composeApply.Container{
		{Service: "api", Name: "/api", ID: "api-id", Inspected: api, Running: true},
		{Service: "job", Name: "/job", ID: "job-id"},
		{Service: "web", Name: "/web", ID: "web-id", Running: true},
		{Service: "kept", Name: "/kept", ID: "kept-id", Running: true},
	}

	kept := modelfixture.Container(containerfixture.WithName("/kept"), containerfixture.WithID("kept-id"))
	listed := []*container.Container{
		modelfixture.Container(containerfixture.WithName("/web"), containerfixture.WithID("old-web-id")),
		modelfixture.Container(containerfixture.WithName("/api"), containerfixture.WithID("api-id")),
		kept,
	}

	got := sess.RunningCompose(listed)
	require.Len(t, got, 3)
	assert.Same(t, api, got[0])
	assert.Equal(t, container.ContainerID("web-id"), got[1].ID())
	assert.Equal(t, "web", got[1].Name())
	assert.Nil(t, got[1].ContainerInfo().HostConfig)
	assert.Same(t, kept, got[2])

	var none *Session
	assert.Empty(t, none.RunningCompose(listed))
}

// TestSession_Running checks which containers run after the Compose applies. The
// latest report decides for the containers of a service that it covers, while
// the others keep their listed state.
func TestSession_Running(t *testing.T) {
	t.Parallel()

	// listedContainer returns a container of a service in the webstack project.
	listedContainer := func(name, service string, state dockerContainer.State, oneOff string) *container.Container {
		return modelfixture.Container(
			containerfixture.WithName("/"+name),
			containerfixture.WithID(name+"-id"),
			containerfixture.WithContainerState(state),
			containerfixture.WithLabels(map[string]string{
				composeLabels.ComposeProjectLabel: "webstack",
				composeLabels.ComposeServiceLabel: service,
				composeLabels.ComposeOneOffLabel:  oneOff,
			}),
		)
	}

	up := dockerContainer.State{Running: true}
	down := dockerContainer.State{}

	tests := []struct {
		name string
		// listed is the container from the listing.
		listed *container.Container
		// reported is the container that Compose reports for its service. Nil
		// means no report.
		reported *composeApply.Container
		// emptied makes Compose report the vpn service without a container.
		emptied bool
		want    []container.ContainerID
	}{
		{name: "runs", listed: listedContainer("vpn", "vpn", up, ""), want: []container.ContainerID{"vpn-id"}},
		{name: "is stopped", listed: listedContainer("vpn", "vpn", down, "")},
		{name: "keeps restarting", listed: listedContainer("vpn", "vpn", dockerContainer.State{Running: true, Restarting: true}, "")},
		{
			name:     "stopped by Compose",
			listed:   listedContainer("vpn", "vpn", up, ""),
			reported: &composeApply.Container{Project: "webstack", Service: "vpn", Name: "/vpn", ID: "vpn-id"},
		},
		{
			name:     "started by Compose",
			listed:   listedContainer("vpn", "vpn", down, ""),
			reported: &composeApply.Container{Project: "webstack", Service: "vpn", Name: "/vpn", ID: "vpn-id", Running: true},
			want:     []container.ContainerID{"vpn-id"},
		},
		{
			name:     "replaced by a running container",
			listed:   listedContainer("vpn", "vpn", up, ""),
			reported: &composeApply.Container{Project: "webstack", Service: "vpn", Name: "/vpn", ID: "new-id", Running: true},
			want:     []container.ContainerID{"vpn-id", "new-id"},
		},
		{
			name:     "replaced by a stopped container",
			listed:   listedContainer("vpn", "vpn", up, ""),
			reported: &composeApply.Container{Project: "webstack", Service: "vpn", Name: "/vpn", ID: "new-id"},
		},
		{
			name:     "removed by Compose",
			listed:   listedContainer("vpn-2", "vpn", up, ""),
			reported: &composeApply.Container{Project: "webstack", Service: "vpn", Name: "/vpn-1", ID: "new-id"},
		},
		{name: "removed by Compose with its whole service", listed: listedContainer("vpn", "vpn", up, ""), emptied: true},
		{
			name:    "another service of the project",
			listed:  listedContainer("db", "db", up, ""),
			emptied: true,
			want:    []container.ContainerID{"db-id"},
		},
		{
			name:     "one-off container of the service",
			listed:   listedContainer("job", "vpn", up, "True"),
			reported: &composeApply.Container{Project: "webstack", Service: "vpn", Name: "/vpn", ID: "new-id"},
			want:     []container.ContainerID{"job-id"},
		},
		{
			name:     "same service in another project",
			listed:   listedContainer("vpn", "vpn", up, ""),
			reported: &composeApply.Container{Project: "other", Service: "vpn", Name: "/other-vpn", ID: "other-id"},
			want:     []container.ContainerID{"vpn-id"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			sess := NewSession(gitTestClient(t), composeApply.NewClient(dockerConfig.Docker{}))
			if tt.reported != nil {
				sess.created = []composeApply.Container{*tt.reported}
				sess.reported[composeService{project: tt.reported.Project, name: tt.reported.Service}] = struct{}{}
			}

			if tt.emptied {
				sess.reported[composeService{project: "webstack", name: "vpn"}] = struct{}{}
			}

			var got []container.ContainerID
			for _, c := range sess.Running([]*container.Container{tt.listed}) {
				got = append(got, c.ID())
			}

			assert.Equal(t, tt.want, got)
		})
	}

	t.Run("a nil session returns the listed state", func(t *testing.T) {
		t.Parallel()

		var none *Session

		running := listedContainer("vpn", "vpn", up, "")
		assert.Equal(t, []*container.Container{running},
			none.Running([]*container.Container{running, listedContainer("db", "db", down, "")}))
	})
}

// TestSession_latestReport verifies that the session keeps the latest report on
// a service and drops the earlier one when two applies cover it, which happens
// for one project with two sets of config files. The second apply stops db
// and replaces cache. It also removes worker-2 and the whole queue service.
// The session counts cache as replaced although its progress lacks it. The db
// service of another project keeps its report.
func TestSession_latestReport(t *testing.T) {
	t.Parallel()

	applier := mockRebuild.NewMockApplier(t)
	applier.EXPECT().
		Apply(mock.Anything, mock.Anything).
		Return(composeApply.Report{Project: "webstack", Services: []string{"api", "cache", "db", "queue", "worker"}, Containers: []composeApply.Container{
			{Project: "webstack", Service: "db", Name: "/db", ID: "db-id", Running: true},
			{Project: "webstack", Service: "cache", Name: "/cache", ID: "cache-id", Running: true},
			{Project: "webstack", Service: "worker", Name: "/worker-1", ID: "worker-1-id", Running: true},
			{Project: "webstack", Service: "worker", Name: "/worker-2", ID: "worker-2-id", Running: true},
			{Project: "webstack", Service: "queue", Name: "/queue", ID: "queue-id", Running: true},
			{Project: "webstack", Service: "api", Name: "/api", ID: "new-api-id", Running: true},
		}}, nil).
		Once()
	applier.EXPECT().
		Apply(mock.Anything, mock.Anything).
		Return(composeApply.Report{Project: "webstack", Services: []string{"cache", "db", "queue", "web", "worker"}, Containers: []composeApply.Container{
			{Project: "webstack", Service: "db", Name: "/db", ID: "db-id"},
			{Project: "webstack", Service: "cache", Name: "/cache", ID: "new-cache-id", Running: true},
			{Project: "webstack", Service: "worker", Name: "/worker-1", ID: "worker-1-id", Running: true},
			{Project: "webstack", Service: "web", Name: "/web", ID: "new-web-id", Running: true},
		}}, errors.New("compose up: db failed")).
		Once()

	sess := NewSession(gitTestClient(t), applier)
	sess.checkout = func(context.Context, string, string, project.CheckoutOptions) error { return nil }
	sess.created = []composeApply.Container{{Project: "other", Service: "db", Name: "/other-db", ID: "other-db-id", Running: true}}

	members := make([]*container.Container, 0, 2)

	for _, service := range []string{"api", "web"} {
		c := gitAssociatedContainer(service+"-id", "/"+service, "webstack-"+service+":latest", map[string]string{
			labels.ComposeDir:                 writeComposeProjectDir(t),
			composeLabels.ComposeProjectLabel: "webstack",
			composeLabels.ComposeServiceLabel: service,
		})
		c.SetStale(true)
		sess.store(c.ID(), git.CheckResult{Stale: true, Commit: "0123456789abcdef0123456789abcdef01234567"})
		members = append(members, c)
	}

	cache := modelfixture.Container(containerfixture.WithName("/cache"), containerfixture.WithID("cache-id"))
	listed := append(slices.Clone(members), cache)
	sess.KeepRunning(nil, listed)

	require.NoError(t, sess.PrepareRebuilds(newTestLogger(t), t.Context(), mockRebuild.NewMockImageBuilder(t), members,
		updateParams.Params{Git: gitConfig.Defaults{Enable: true}}, nil, map[container.ContainerID]error{}))

	running := make([]container.ContainerID, 0, 5)
	for _, c := range sess.RunningCompose(nil) {
		running = append(running, c.ID())
	}

	assert.Equal(t, []container.ContainerID{"other-db-id", "new-api-id", "new-cache-id", "worker-1-id", "new-web-id"}, running)
	assert.Equal(t, listed, sess.Replaced(listed))
}

// TestSession_reuseUnrestartedBuild covers repeated sessions with the
// no-restart configuration option. The running container keeps its old stamp,
// so every session's check is stale for the same commit. Only the first
// session builds. Later sessions reuse its image until the remote advances.
func TestSession_reuseUnrestartedBuild(t *testing.T) {
	t.Parallel()

	const (
		commit = "0123456789abcdef0123456789abcdef01234567"
		newer  = "fedcba9876543210fedcba9876543210fedcba98"
	)

	// runSession runs one update session's rebuild step for a freshly listed
	// container, as each scheduled run does, sharing the process's Git client.
	runSession := func(
		t *testing.T,
		client *git.Client,
		docker ImageBuilder,
		result git.CheckResult,
		params updateParams.Params,
	) (*Session, *container.Container, *state.Report, map[container.ContainerID]error) {
		t.Helper()

		sess := NewSession(client, composeApply.NewClient(dockerConfig.Docker{}))
		sess.apply = mockRebuild.NewMockApplier(t)

		c := gitAssociatedContainer("app", "/app", "myapp:latest", nil)
		c.SetStale(true)
		sess.store(c.ID(), result)

		log := newTestLogger(t)
		progress := &state.Progress{}
		progress.AddScanned(log, c, container.ImageID("git:"+result.Commit), params)

		failed := map[container.ContainerID]error{}
		sess.PrepareRebuilds(log, t.Context(), docker, []*container.Container{c}, params, progress, failed)

		return sess, c, progress.Report(log), failed
	}

	noRestart := updateParams.Params{NoRestart: true, Git: gitConfig.Defaults{Enable: true}}
	stale := git.CheckResult{Stale: true, Commit: commit, Tag: "v1.0.0"}

	t.Run("builds once and reuses the image in later sessions", func(t *testing.T) {
		t.Parallel()

		client := gitTestClient(t)
		docker := mockRebuild.NewMockImageBuilder(t)
		expectGitBuild(docker)

		first, _, _, failed := runSession(t, client, docker, stale, noRestart)
		require.Empty(t, failed)

		built := first.built["app"]
		require.NotEmpty(t, built)
		assert.Equal(t, built, client.UnrestartedBuild("app", commit))

		// The mock allows one build. A second build fails the test.
		second, c, report, failed := runSession(t, client, docker, stale, noRestart)

		assert.Empty(t, failed)
		assert.Equal(t, built, second.built[c.ID()])
		assert.Contains(t, second.NoRestartBuiltIDs(noRestart), c.ID(), "the container stays out of the restart phase")
		require.Len(t, report.Stale(), 1)
		assert.Equal(t, built, report.Stale()[0].LatestImageID())
		assert.Equal(t, "https://github.com/org/app/releases/tag/v1.0.0", report.Stale()[0].Changelog())
	})

	t.Run("runs one Compose build and reuses it in later sessions", func(t *testing.T) {
		t.Parallel()

		dir := writeComposeProjectDir(t)
		client := gitTestClient(t)
		applier := mockRebuild.NewMockApplier(t)
		applier.EXPECT().
			Apply(mock.Anything, mock.Anything).
			Return(composeApply.Report{Containers: []composeApply.Container{{Service: "api", ImageID: "sha256:built"}}}, nil).
			Once()

		// Each session lists the container fresh. The applier allows one build.
		for range 2 {
			sess := NewSession(client, composeApply.NewClient(dockerConfig.Docker{}))
			sess.apply = applier
			sess.checkout = func(context.Context, string, string, project.CheckoutOptions) error {
				return nil
			}

			c := gitAssociatedContainer("api", "/api", "webstack-api:latest", map[string]string{
				labels.ComposeDir:                 dir,
				composeLabels.ComposeServiceLabel: "api",
			})
			c.SetStale(true)
			sess.store(c.ID(), stale)

			failed := map[container.ContainerID]error{}
			docker := mockRebuild.NewMockImageBuilder(t)
			sess.PrepareRebuilds(newTestLogger(t), t.Context(), docker, []*container.Container{c}, noRestart, nil, failed)

			assert.Empty(t, failed)
			assert.Equal(t, container.ImageID("sha256:built"), sess.built[c.ID()])
			assert.Contains(t, sess.NoRestartBuiltIDs(noRestart), c.ID())
		}
	})

	t.Run("builds again once the remote advances", func(t *testing.T) {
		t.Parallel()

		client := gitTestClient(t)
		client.RecordUnrestartedBuild("app", commit, "sha256:older")

		docker := mockRebuild.NewMockImageBuilder(t)
		expectGitBuild(docker)

		sess, c, _, failed := runSession(t, client, docker, git.CheckResult{Stale: true, Commit: newer}, noRestart)

		assert.Empty(t, failed)
		assert.NotEqual(t, container.ImageID("sha256:older"), sess.built[c.ID()])
		assert.Equal(t, sess.built[c.ID()], client.UnrestartedBuild("app", newer))
	})

	// With restarts on, the container is recreated from the new image, so an
	// earlier record must not stop the build and nothing new is recorded.
	t.Run("builds and records nothing when restarts are enabled", func(t *testing.T) {
		t.Parallel()

		client := gitTestClient(t)
		client.RecordUnrestartedBuild("app", commit, "sha256:older")

		docker := mockRebuild.NewMockImageBuilder(t)
		expectGitBuild(docker)

		sess, c, _, failed := runSession(t, client, docker, stale, updateParams.Params{Git: gitConfig.Defaults{Enable: true}})

		assert.Empty(t, failed)
		assert.NotEqual(t, container.ImageID("sha256:older"), sess.built[c.ID()])
		assert.Equal(t, container.ImageID("sha256:older"), client.UnrestartedBuild("app", commit))
	})
}

// TestAllowed verifies that a Git-watched container may be rebuilt unless
// no-pull or monitor-only applies, by label or by policy.
func TestAllowed(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		labels map[string]string
		policy updateConfig.Policy
		want   bool
	}{
		{name: "neither applies", want: true},
		{name: "no-pull label", labels: map[string]string{labels.NoPull: "true"}, want: false},
		{name: "no-pull policy", policy: updateConfig.Policy{NoPull: true}, want: false},
		{name: "monitor-only label", labels: map[string]string{labels.MonitorOnly: "true"}, want: false},
		{name: "monitor-only policy", policy: updateConfig.Policy{MonitorOnly: true}, want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			c := gitAssociatedContainer("app", "/app", "myapp:latest", tt.labels)

			assert.Equal(t, tt.want, Allowed(c, tt.policy))
		})
	}
}

// TestViaCompose verifies which Git updates go through a local Compose project.
// A directory that Watchtower can't read counts too, since the container then
// isn't rebuilt from its Git URL.
func TestViaCompose(t *testing.T) {
	t.Parallel()

	projectDir := writeComposeProjectDir(t)
	webProject := map[string]string{composeLabels.ComposeProjectLabel: "web"}

	tests := []struct {
		name     string
		labels   map[string]string
		projects map[string]string
		want     bool
	}{
		{
			name:     "compose-dir label",
			labels:   map[string]string{labels.ComposeDir: projectDir},
			projects: nil,
			want:     true,
		},
		{
			name:     "compose-project configuration option",
			labels:   webProject,
			projects: map[string]string{"web": projectDir},
			want:     true,
		},
		{
			name:     "unreadable directory",
			labels:   map[string]string{labels.ComposeDir: filepath.Join(projectDir, "missing")},
			projects: nil,
			want:     true,
		},
		{
			name:     "Compose container without a project directory",
			labels:   webProject,
			projects: map[string]string{"blog": projectDir},
			want:     false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			c := gitAssociatedContainer("app", "/app", "myapp:latest", tt.labels)

			assert.Equal(t, tt.want, ViaCompose(c, updateParams.Params{ComposeProjects: tt.projects}))
		})
	}
}
