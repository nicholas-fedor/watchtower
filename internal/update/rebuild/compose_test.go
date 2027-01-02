package rebuild

import (
	"bytes"
	"context"
	"maps"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	goGit "github.com/go-git/go-git/v5"

	composeApply "github.com/nicholas-fedor/watchtower/internal/compose/apply"
	composeLabels "github.com/nicholas-fedor/watchtower/internal/compose/labels"
	"github.com/nicholas-fedor/watchtower/internal/container"
	"github.com/nicholas-fedor/watchtower/internal/container/labels"
	"github.com/nicholas-fedor/watchtower/internal/git"
	"github.com/nicholas-fedor/watchtower/internal/git/project"
	"github.com/nicholas-fedor/watchtower/internal/git/semver"
	dockerConfig "github.com/nicholas-fedor/watchtower/internal/settings/config/docker"
	gitConfig "github.com/nicholas-fedor/watchtower/internal/settings/config/git"
	updateParams "github.com/nicholas-fedor/watchtower/internal/update/params"
	mockRebuild "github.com/nicholas-fedor/watchtower/internal/update/rebuild/mocks"
	"github.com/nicholas-fedor/watchtower/internal/update/state"
)

// writeComposeProjectDir writes a Compose project with two built services to a
// temporary directory.
//
// Parameters:
//   - t: Test the directory belongs to.
//
// Returns:
//   - string: The project directory.
func writeComposeProjectDir(t *testing.T) string {
	t.Helper()

	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "compose.yaml"), []byte("services:\n  api:\n    build: .\n  worker:\n    build: ./worker\n"), 0o600))

	return dir
}

// initGitRepo creates a Git repository with one commit on its main branch in a
// temporary directory, so a check can list its refs without a network.
//
// Parameters:
//   - t: Test the directory belongs to.
//
// Returns:
//   - dir: The repository directory.
//   - commit: The commit's hash.
//
//nolint:nonamedreturns // Same-type returns need names.
func initGitRepo(t *testing.T) (dir, commit string) {
	t.Helper()

	dir = t.TempDir()

	repo, err := goGit.PlainInitWithOptions(dir, &goGit.PlainInitOptions{DefaultBranch: plumbing.Main})
	require.NoError(t, err)

	worktree, err := repo.Worktree()
	require.NoError(t, err)

	hash, err := worktree.Commit("init", &goGit.CommitOptions{
		AllowEmptyCommits: true,
		Author:            &object.Signature{Name: "test", Email: "test@example.com", When: time.Now()},
	})
	require.NoError(t, err)

	return dir, hash.String()
}

// TestSession_applyCompose_Retry checks that every session applies a commit
// again until an apply succeeds, for both ways to opt a project in. The
// container comes from the user's own docker compose up. Its path labels differ
// from the ones Watchtower's apply writes.
func TestSession_applyCompose_Retry(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		// composeDir is true when the compose-dir label opts the project in,
		// and false for the Compose Project configuration option.
		composeDir bool
	}{
		{name: "compose-dir label", composeDir: true},
		{name: "Compose Project configuration option", composeDir: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			repo, commit := initGitRepo(t)
			dir := writeComposeProjectDir(t)
			hostDir := t.TempDir()
			client := gitTestClient(t)
			params := updateParams.Params{
				Git:             gitConfig.Defaults{Enable: true},
				ComposeProjects: map[string]string{"webstack": dir},
			}

			current := map[string]string{
				labels.GitRepo:                        repo,
				labels.GitLastCommit:                  "0123456789abcdef0123456789abcdef01234567",
				composeLabels.ComposeProjectLabel:     "webstack",
				composeLabels.ComposeServiceLabel:     "api",
				composeLabels.ComposeContainerNumber:  "1",
				composeLabels.ComposeWorkingDirLabel:  hostDir,
				composeLabels.ComposeConfigFilesLabel: filepath.Join(hostDir, "compose.yaml"),
			}
			if tt.composeDir {
				current[labels.ComposeDir] = dir
				params.ComposeProjects = nil
			}

			recreated := []composeApply.Container{{Service: "api", Name: "/api", ID: "new", ImageID: "sha256:api"}}

			// runSession checks the container and applies the project of a stale
			// one. The apply recreates the container and returns applied and
			// applyErr. The result reports whether the container was stale.
			runSession := func(applied []composeApply.Container, applyErr error) bool {
				applier := mockRebuild.NewMockApplier(t)
				applier.EXPECT().
					Apply(mock.Anything, mock.Anything).
					RunAndReturn(func(_ context.Context, req composeApply.Request) (composeApply.Report, error) {
						maps.Copy(current, req.Labels["api"])
						current[composeLabels.ComposeWorkingDirLabel] = dir
						current[composeLabels.ComposeConfigFilesLabel] = filepath.Join(dir, "compose.yaml")

						return composeApply.Report{Containers: applied}, applyErr
					}).
					Maybe()

				sess := NewSession(client, composeApply.NewClient(dockerConfig.Docker{}))
				sess.apply = applier
				sess.checkout = func(context.Context, string, string, project.CheckoutOptions) error {
					return nil
				}

				c := gitAssociatedContainer("api", "/api", "webstack-api:latest", maps.Clone(current))

				stale, _, err := sess.Check(t.Context(), c, params)
				require.NoError(t, err)

				c.SetStale(stale)

				err = sess.PrepareRebuilds(
					newTestLogger(t),
					t.Context(),
					mockRebuild.NewMockImageBuilder(t),
					[]*container.Container{c},
					params,
					nil,
					map[container.ContainerID]error{},
				)
				require.NoError(t, err)
				require.Equal(t, commit, current[labels.GitLastCommit], "the apply writes the commit")

				return stale
			}

			assert.True(t, runSession(nil, nil), "the remote has advanced")
			assert.True(t, runSession(recreated, assert.AnError), "the first apply did not report the container")
			assert.True(t, runSession(recreated, assert.AnError), "the second apply failed")
			assert.True(t, runSession(recreated, nil), "the third apply failed")
			assert.False(t, runSession(recreated, nil), "the fourth apply succeeded")
		})
	}
}

// TestSession_applyCompose_RetryReplicas checks a replica after a successful
// apply of its service, which recreates every replica. The retries end for a
// replica outside the update and go on for one that Compose doesn't report.
func TestSession_applyCompose_RetryReplicas(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		// listed holds the numbers of the replicas that the session updates.
		listed []string
		// reported holds the numbers of the replicas that Compose reports.
		reported []string
		// wantStale is true when the next check still retries the second replica.
		wantStale bool
	}{
		{name: "outside the update", listed: []string{"1"}, reported: []string{"1", "2"}, wantStale: false},
		{name: "not reported", listed: []string{"2", "1"}, reported: []string{"1"}, wantStale: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			repo, commit := initGitRepo(t)
			dir := writeComposeProjectDir(t)
			params := updateParams.Params{Git: gitConfig.Defaults{Enable: true}}

			// replica returns the container with a number, labeled with the
			// commit that a failed apply wrote.
			replica := func(number string) *container.Container {
				return gitAssociatedContainer("api-"+number, "/webstack-api-"+number, "webstack-api:latest", map[string]string{
					labels.GitRepo:                       repo,
					labels.GitLastCommit:                 commit,
					labels.ComposeDir:                    dir,
					composeLabels.ComposeProjectLabel:    "webstack",
					composeLabels.ComposeServiceLabel:    "api",
					composeLabels.ComposeContainerNumber: number,
				})
			}

			applied := make([]composeApply.Container, 0, len(tt.reported))
			for _, number := range tt.reported {
				applied = append(applied, composeApply.Container{
					Service: "api",
					Name:    "webstack-api-" + number,
					ID:      container.ContainerID("new-" + number),
				})
			}

			applier := mockRebuild.NewMockApplier(t)
			applier.EXPECT().Apply(mock.Anything, mock.Anything).Return(composeApply.Report{Containers: applied}, nil).Once()

			sess := NewSession(gitTestClient(t), composeApply.NewClient(dockerConfig.Docker{}))
			sess.apply = applier
			sess.checkout = func(context.Context, string, string, project.CheckoutOptions) error {
				return nil
			}

			for _, number := range []string{"1", "2"} {
				result, err := git.CheckContainer(t.Context(), sess.client, replica(number), params.Git)
				require.NoError(t, err)

				sess.client.RejectApply(replica(number), result)
			}

			containers := make([]*container.Container, 0, len(tt.listed))

			for _, number := range tt.listed {
				c := replica(number)

				stale, _, err := sess.Check(t.Context(), c, params)
				require.NoError(t, err)
				require.True(t, stale)

				c.SetStale(stale)
				containers = append(containers, c)
			}

			err := sess.PrepareRebuilds(newTestLogger(t), t.Context(), mockRebuild.NewMockImageBuilder(t), containers, params, nil,
				map[container.ContainerID]error{})
			require.NoError(t, err)

			stale, _, err := sess.Check(t.Context(), replica("1"), params)
			require.NoError(t, err)
			assert.False(t, stale)

			stale, _, err = sess.Check(t.Context(), replica("2"), params)
			require.NoError(t, err)
			assert.Equal(t, tt.wantStale, stale)
		})
	}
}

// TestSession_applyCompose verifies how stale Compose projects are checked out
// and applied, and the order they are applied in. It also checks how their
// results and failures are recorded.
func TestSession_applyCompose(t *testing.T) {
	t.Parallel()

	t.Run("checkouts once and applies stale services that share a project dir", func(t *testing.T) {
		t.Parallel()

		dir := writeComposeProjectDir(t)
		applier := mockRebuild.NewMockApplier(t)

		var got composeApply.Request

		applier.EXPECT().
			Apply(mock.Anything, mock.Anything).
			Run(func(ctx context.Context, req composeApply.Request) {
				deadline, ok := ctx.Deadline()
				assert.True(t, ok)
				assert.Greater(t, time.Until(deadline), time.Second)
				assert.LessOrEqual(t, time.Until(deadline), rebuildTimeout)
				assert.NotEqual(t, zerolog.Disabled, zerolog.Ctx(ctx).GetLevel(), "the context carries the session's logger")

				got = req
			}).
			Return(composeApply.Report{Containers: []composeApply.Container{
				{Service: "api", ID: "new-api", ImageID: "sha256:api"},
				{Service: "worker", ID: "new-worker", ImageID: "sha256:worker"},
			}}, nil).
			Once()

		sess := NewSession(gitTestClient(t), composeApply.NewClient(dockerConfig.Docker{}))
		sess.apply = applier

		var checkouts int

		sess.checkout = func(ctx context.Context, gotDir, commit string, opts project.CheckoutOptions) error {
			deadline, ok := ctx.Deadline()
			assert.True(t, ok)
			assert.LessOrEqual(t, time.Until(deadline), time.Second)

			checkouts++

			assert.Equal(t, dir, gotDir)
			assert.Equal(t, "0123456789abcdef0123456789abcdef01234567", commit)
			assert.True(t, opts.Stash)
			require.NotNil(t, opts.AuthFor)

			return nil
		}

		api := gitAssociatedContainer("api", "/api", "webstack-api:latest", map[string]string{
			labels.ComposeDir:                 dir,
			composeLabels.ComposeProjectLabel: "webstack",
			composeLabels.ComposeServiceLabel: "api",
		})
		worker := gitAssociatedContainer("worker", "/worker", "webstack-worker:latest", map[string]string{
			labels.ComposeDir:                 dir,
			composeLabels.ComposeProjectLabel: "webstack",
			composeLabels.ComposeServiceLabel: "worker",
		})

		api.SetStale(true)
		worker.SetStale(true)

		result := git.CheckResult{Stale: true, Commit: "0123456789abcdef0123456789abcdef01234567", Tag: "v1.2.3"}
		sess.store(api.ID(), result)
		sess.store(worker.ID(), result)

		failed := map[container.ContainerID]error{}
		docker := mockRebuild.NewMockImageBuilder(t)
		sess.PrepareRebuilds(
			newTestLogger(t),
			t.Context(),
			docker,
			[]*container.Container{api, worker},
			updateParams.Params{GitComposeStash: true, Git: gitConfig.Defaults{Enable: true}},
			nil,
			failed,
		)

		assert.Empty(t, failed)
		assert.Equal(t, 1, checkouts)
		assert.Equal(t, dir, got.Ref.Dir)
		assert.ElementsMatch(t, []string{"api", "worker"}, got.Services)
		assert.False(t, got.BuildOnly)
		assert.Equal(t, result.Commit, got.Labels["api"][labels.GitLastCommit])
		assert.Contains(t, sess.applied, api.ID())
		assert.Contains(t, sess.applied, worker.ID())
		assert.Empty(t, sess.ExcludeApplied([]*container.Container{api, worker}))
	})

	t.Run("separates projects that share a directory and config identity", func(t *testing.T) {
		t.Parallel()

		dir := writeComposeProjectDir(t)
		override := filepath.Join(dir, "override.yml")
		require.NoError(t, os.WriteFile(override, []byte("services: {}\n"), 0o600))

		applier := mockRebuild.NewMockApplier(t)

		var requests []composeApply.Request

		applier.EXPECT().
			Apply(mock.Anything, mock.Anything).
			RunAndReturn(func(_ context.Context, req composeApply.Request) (composeApply.Report, error) {
				requests = append(requests, req)

				return composeApply.Report{Containers: []composeApply.Container{{
					Service: req.Services[0],
					Name:    "/" + req.Ref.Name + "-api",
					ID:      container.ContainerID("new-" + req.Ref.Name),
					ImageID: container.ImageID("sha256:" + req.Ref.Name),
				}}}, nil
			}).
			Twice()

		sess := NewSession(gitTestClient(t), composeApply.NewClient(dockerConfig.Docker{}))
		sess.apply = applier

		var checkouts int

		sess.checkout = func(context.Context, string, string, project.CheckoutOptions) error {
			checkouts++

			return nil
		}

		alpha := gitAssociatedContainer("alpha", "alpha-api", "alpha:latest", map[string]string{
			labels.ComposeDir:                     dir,
			composeLabels.ComposeProjectLabel:     "alpha",
			composeLabels.ComposeServiceLabel:     "api",
			composeLabels.ComposeConfigFilesLabel: "compose.yaml",
		})
		beta := gitAssociatedContainer("beta", "beta-api", "beta:latest", map[string]string{
			labels.ComposeDir:                     dir,
			composeLabels.ComposeProjectLabel:     "beta",
			composeLabels.ComposeServiceLabel:     "api",
			composeLabels.ComposeConfigFilesLabel: "override.yml",
		})

		alpha.SetStale(true)
		beta.SetStale(true)

		result := git.CheckResult{Stale: true, Commit: "abc"}
		sess.store(alpha.ID(), result)
		sess.store(beta.ID(), result)

		failed := map[container.ContainerID]error{}
		docker := mockRebuild.NewMockImageBuilder(t)
		sess.PrepareRebuilds(newTestLogger(t), t.Context(), docker, []*container.Container{alpha, beta}, updateParams.Params{Git: gitConfig.Defaults{Enable: true}}, nil, failed)

		assert.Empty(t, failed)
		assert.Equal(t, 2, checkouts)
		require.Len(t, requests, 2)
		assert.NotEqual(t, requests[1].Ref.Name, requests[0].Ref.Name)
		assert.NotEqual(t, requests[1].Ref.ConfigFiles, requests[0].Ref.ConfigFiles)
		assert.Contains(t, sess.applied, alpha.ID())
		assert.Contains(t, sess.applied, beta.ID())
	})

	t.Run("applies dependent Compose projects after their dependencies", func(t *testing.T) {
		t.Parallel()

		dir := writeComposeProjectDir(t)
		applier := mockRebuild.NewMockApplier(t)

		var order []string

		applier.EXPECT().
			Apply(mock.Anything, mock.Anything).
			RunAndReturn(func(_ context.Context, req composeApply.Request) (composeApply.Report, error) {
				order = append(order, req.Ref.Name)

				return composeApply.Report{Containers: []composeApply.Container{{
					Service: req.Services[0],
					Name:    "/" + req.Ref.Name + "-api",
					ID:      container.ContainerID("new-" + req.Ref.Name),
					ImageID: container.ImageID("sha256:" + req.Ref.Name),
				}}}, nil
			}).
			Twice()

		sess := NewSession(gitTestClient(t), composeApply.NewClient(dockerConfig.Docker{}))
		sess.apply = applier
		sess.checkout = func(context.Context, string, string, project.CheckoutOptions) error {
			return nil
		}

		provider := gitAssociatedContainer("provider", "alpha-api", "alpha:latest", map[string]string{
			labels.ComposeDir:                 dir,
			composeLabels.ComposeProjectLabel: "alpha",
			composeLabels.ComposeServiceLabel: "api",
		})
		dependent := gitAssociatedContainer("dependent", "beta-api", "beta:latest", map[string]string{
			labels.ComposeDir:                           dir,
			composeLabels.ComposeProjectLabel:           "beta",
			composeLabels.ComposeServiceLabel:           "api",
			"com.centurylinklabs.watchtower.depends-on": "alpha-api",
		})

		provider.SetStale(true)
		dependent.SetStale(true)

		result := git.CheckResult{Stale: true, Commit: "abc"}
		sess.store(provider.ID(), result)
		sess.store(dependent.ID(), result)

		failed := map[container.ContainerID]error{}
		docker := mockRebuild.NewMockImageBuilder(t)
		sess.PrepareRebuilds(newTestLogger(t), t.Context(), docker, []*container.Container{dependent, provider}, updateParams.Params{Git: gitConfig.Defaults{Enable: true}}, nil, failed)

		assert.Empty(t, failed)
		assert.Equal(t, []string{"alpha", "beta"}, order)
	})

	t.Run("applies a dependency project before a project whose first service is independent", func(t *testing.T) {
		t.Parallel()

		dir := writeComposeProjectDir(t)
		applier := mockRebuild.NewMockApplier(t)

		var order []string

		applier.EXPECT().
			Apply(mock.Anything, mock.Anything).
			RunAndReturn(func(_ context.Context, req composeApply.Request) (composeApply.Report, error) {
				order = append(order, req.Ref.Name)

				items := make([]composeApply.Container, 0, len(req.Services))
				for _, service := range req.Services {
					items = append(items, composeApply.Container{
						Service: service,
						Name:    "/" + req.Ref.Name + "-" + service,
						ID:      container.ContainerID("new-" + req.Ref.Name + "-" + service),
						ImageID: container.ImageID("sha256:" + req.Ref.Name),
					})
				}

				return composeApply.Report{Containers: items}, nil
			}).
			Twice()

		sess := NewSession(gitTestClient(t), composeApply.NewClient(dockerConfig.Docker{}))
		sess.apply = applier
		sess.checkout = func(context.Context, string, string, project.CheckoutOptions) error {
			return nil
		}

		metrics := gitAssociatedContainer("metrics", "beta-metrics", "beta:latest", map[string]string{
			labels.ComposeDir:                 dir,
			composeLabels.ComposeProjectLabel: "beta",
			composeLabels.ComposeServiceLabel: "metrics",
		})
		dependent := gitAssociatedContainer("dependent", "beta-api", "beta:latest", map[string]string{
			labels.ComposeDir:                           dir,
			composeLabels.ComposeProjectLabel:           "beta",
			composeLabels.ComposeServiceLabel:           "api",
			"com.centurylinklabs.watchtower.depends-on": "alpha-api",
		})
		provider := gitAssociatedContainer("provider", "alpha-api", "alpha:latest", map[string]string{
			labels.ComposeDir:                 dir,
			composeLabels.ComposeProjectLabel: "alpha",
			composeLabels.ComposeServiceLabel: "api",
		})

		metrics.SetStale(true)
		dependent.SetStale(true)
		provider.SetStale(true)

		result := git.CheckResult{Stale: true, Commit: "abc"}
		sess.store(metrics.ID(), result)
		sess.store(dependent.ID(), result)
		sess.store(provider.ID(), result)

		failed := map[container.ContainerID]error{}
		docker := mockRebuild.NewMockImageBuilder(t)
		sess.PrepareRebuilds(
			newTestLogger(t),
			t.Context(),
			docker,
			[]*container.Container{metrics, dependent, provider},
			updateParams.Params{Git: gitConfig.Defaults{Enable: true}},
			nil,
			failed,
		)

		assert.Empty(t, failed)
		assert.Equal(t, []string{"alpha", "beta"}, order)
	})

	t.Run("keeps a Compose apply that returns success after its timeout elapses", func(t *testing.T) {
		t.Parallel()

		synctest.Test(t, func(t *testing.T) {
			dir := writeComposeProjectDir(t)
			applier := mockRebuild.NewMockApplier(t)
			applier.EXPECT().
				Apply(mock.Anything, mock.Anything).
				RunAndReturn(func(ctx context.Context, _ composeApply.Request) (composeApply.Report, error) {
					<-ctx.Done()

					return composeApply.Report{Containers: []composeApply.Container{{
						Service: "api",
						Name:    "/web-api",
						ID:      "new-api",
						ImageID: "sha256:api",
					}}}, nil
				}).
				Once()

			sess := NewSession(gitTestClient(t), composeApply.NewClient(dockerConfig.Docker{}))
			sess.apply = applier
			sess.checkout = func(context.Context, string, string, project.CheckoutOptions) error {
				return nil
			}

			c := gitAssociatedContainer("api", "web-api", "webstack-api:latest", map[string]string{
				labels.ComposeDir:                 dir,
				composeLabels.ComposeProjectLabel: "webstack",
				composeLabels.ComposeServiceLabel: "api",
			})
			c.SetStale(true)
			sess.store(c.ID(), git.CheckResult{Stale: true, Commit: "abc"})

			failed := map[container.ContainerID]error{}
			docker := mockRebuild.NewMockImageBuilder(t)
			sess.PrepareRebuilds(
				newTestLogger(t),
				t.Context(),
				docker,
				[]*container.Container{c},
				updateParams.Params{Git: gitConfig.Defaults{Enable: true}},
				nil,
				failed,
			)

			assert.Empty(t, failed)
			assert.Contains(t, sess.applied, c.ID())
		})
	})

	t.Run("does not apply after the parent context is canceled during checkout", func(t *testing.T) {
		t.Parallel()

		dir := writeComposeProjectDir(t)
		applier := mockRebuild.NewMockApplier(t)
		parent, cancel := context.WithCancel(t.Context())

		sess := NewSession(gitTestClient(t), composeApply.NewClient(dockerConfig.Docker{}))
		sess.apply = applier
		sess.checkout = func(_ context.Context, _, _ string, opts project.CheckoutOptions) error {
			if opts.Prior != nil {
				opts.Prior.Head = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
			}

			cancel()

			return nil
		}

		c := gitAssociatedContainer("api", "web-api", "webstack-api:latest", map[string]string{
			labels.ComposeDir:                 dir,
			composeLabels.ComposeProjectLabel: "webstack",
			composeLabels.ComposeServiceLabel: "api",
		})
		c.SetStale(true)
		sess.store(c.ID(), git.CheckResult{Stale: true, Commit: "abc"})

		failed := map[container.ContainerID]error{}
		docker := mockRebuild.NewMockImageBuilder(t)
		err := sess.PrepareRebuilds(
			newTestLogger(t),
			parent,
			docker,
			[]*container.Container{c},
			updateParams.Params{Git: gitConfig.Defaults{Enable: true}},
			nil,
			failed,
		)

		require.ErrorIs(t, err, context.Canceled)
		require.ErrorIs(t, failed[c.ID()], context.Canceled)
		assert.Empty(t, sess.applied)
	})

	t.Run("reports a normal Compose apply as updated", func(t *testing.T) {
		t.Parallel()

		dir := writeComposeProjectDir(t)
		applier := mockRebuild.NewMockApplier(t)
		applier.EXPECT().
			Apply(mock.Anything, mock.Anything).
			Return(composeApply.Report{Containers: []composeApply.Container{{Service: "api", ID: "new-api", ImageID: "sha256:api"}}}, nil).
			Once()

		sess := NewSession(gitTestClient(t), composeApply.NewClient(dockerConfig.Docker{}))
		sess.apply = applier
		sess.checkout = func(context.Context, string, string, project.CheckoutOptions) error {
			return nil
		}

		c := gitAssociatedContainer("api", "web-1", "webstack-api:latest", map[string]string{
			labels.ComposeDir:                 dir,
			composeLabels.ComposeProjectLabel: "webstack",
			composeLabels.ComposeServiceLabel: "api",
		})
		c.SetStale(true)

		result := git.CheckResult{Stale: true, Commit: "0123456789abcdef0123456789abcdef01234567", Tag: "v1.2.3"}
		sess.store(c.ID(), result)

		params := updateParams.Params{Git: gitConfig.Defaults{Enable: true}}
		progress := &state.Progress{}
		progress.AddScanned(newTestLogger(t), c, container.ImageID("git:"+result.Commit), params)

		failed := map[container.ContainerID]error{}
		docker := mockRebuild.NewMockImageBuilder(t)
		sess.PrepareRebuilds(newTestLogger(t), t.Context(), docker, []*container.Container{c}, params, progress, failed)

		report := progress.Report(newTestLogger(t))

		assert.Empty(t, failed)
		require.Len(t, report.Updated(), 1)
		assert.Equal(t, container.ContainerID("new-api"), report.Updated()[0].NewContainerID())
		assert.Empty(t, report.Stale())
	})

	t.Run("fails a compose container that has no service label", func(t *testing.T) {
		t.Parallel()

		dir := writeComposeProjectDir(t)
		sess := NewSession(gitTestClient(t), composeApply.NewClient(dockerConfig.Docker{}))
		sess.apply = mockRebuild.NewMockApplier(t)
		c := gitAssociatedContainer("api", "/api", "webstack-api:latest", map[string]string{
			labels.ComposeDir: dir,
		})
		c.SetStale(true)
		sess.store(c.ID(), git.CheckResult{Stale: true, Commit: "abc"})

		failed := map[container.ContainerID]error{}
		docker := mockRebuild.NewMockImageBuilder(t)
		sess.PrepareRebuilds(newTestLogger(t), t.Context(), docker, []*container.Container{c}, updateParams.Params{Git: gitConfig.Defaults{Enable: true}}, nil, failed)

		require.ErrorIs(t, failed[c.ID()], errGitComposeService)
		assert.False(t, c.IsStale())
	})

	t.Run("aborts the project when checkout fails", func(t *testing.T) {
		t.Parallel()

		dir := writeComposeProjectDir(t)
		applier := mockRebuild.NewMockApplier(t)
		sess := NewSession(gitTestClient(t), composeApply.NewClient(dockerConfig.Docker{}))
		sess.apply = applier
		sess.checkout = func(context.Context, string, string, project.CheckoutOptions) error {
			return project.ErrDirty
		}

		c := gitAssociatedContainer("api", "/api", "webstack-api:latest", map[string]string{
			labels.ComposeDir:                 dir,
			composeLabels.ComposeServiceLabel: "api",
		})
		c.SetStale(true)
		sess.store(c.ID(), git.CheckResult{Stale: true, Commit: "abc"})

		failed := map[container.ContainerID]error{}
		docker := mockRebuild.NewMockImageBuilder(t)
		sess.PrepareRebuilds(newTestLogger(t), t.Context(), docker, []*container.Container{c}, updateParams.Params{Git: gitConfig.Defaults{Enable: true}}, nil, failed)

		require.ErrorIs(t, failed[c.ID()], project.ErrDirty)
		assert.False(t, c.IsStale())
	})

	t.Run("applies after checkout returns nil when only its timeout elapsed", func(t *testing.T) {
		t.Parallel()

		dir := writeComposeProjectDir(t)
		applier := mockRebuild.NewMockApplier(t)
		applier.EXPECT().
			Apply(mock.Anything, mock.Anything).
			Return(composeApply.Report{Containers: []composeApply.Container{{Service: "api", Name: "/api", ID: "new-api", ImageID: "sha256:api"}}}, nil).
			Once()

		sess := NewSession(git.New(newTestLogger(t), git.Options{Timeout: 10 * time.Millisecond}), composeApply.NewClient(dockerConfig.Docker{}))
		sess.apply = applier
		sess.checkout = func(ctx context.Context, _, _ string, _ project.CheckoutOptions) error {
			<-ctx.Done()

			return nil
		}

		c := gitAssociatedContainer("api", "/api", "webstack-api:latest", map[string]string{
			labels.ComposeDir:                 dir,
			composeLabels.ComposeServiceLabel: "api",
		})
		c.SetStale(true)
		sess.store(c.ID(), git.CheckResult{Stale: true, Commit: "abc"})

		failed := map[container.ContainerID]error{}
		docker := mockRebuild.NewMockImageBuilder(t)
		sess.PrepareRebuilds(newTestLogger(t), t.Context(), docker, []*container.Container{c}, updateParams.Params{Git: gitConfig.Defaults{Enable: true}}, nil, failed)

		assert.Empty(t, failed)
		assert.Contains(t, sess.applied, c.ID())
	})

	t.Run("unmarks stale containers when compose apply fails", func(t *testing.T) {
		t.Parallel()

		dir := writeComposeProjectDir(t)
		applier := mockRebuild.NewMockApplier(t)
		applier.EXPECT().
			Apply(mock.Anything, mock.Anything).
			Return(composeApply.Report{Containers: []composeApply.Container{
				{Service: "api", Name: "/api", ID: "new-api", ImageID: "sha256:api"},
				{Service: "api", Name: "/fresh", ID: "new-fresh", ImageID: "sha256:api"},
				{Service: "db", Name: "/db", ID: "db", ImageID: "sha256:db"},
			}}, context.Canceled).
			Once()

		var logs bytes.Buffer

		log := zerolog.New(&logs)
		sess := NewSession(gitTestClient(t), composeApply.NewClient(dockerConfig.Docker{}))
		sess.apply = applier
		sess.checkout = func(context.Context, string, string, project.CheckoutOptions) error {
			return nil
		}

		c := gitAssociatedContainer("api", "/api", "webstack-api:latest", map[string]string{
			labels.ComposeDir:                 dir,
			composeLabels.ComposeServiceLabel: "api",
		})
		fresh := gitAssociatedContainer("fresh", "/fresh", "webstack-api:latest", map[string]string{
			labels.ComposeDir:                 dir,
			composeLabels.ComposeServiceLabel: "api",
		})
		dependency := gitAssociatedContainer("db", "/db", "db:latest", nil)

		c.SetStale(true)
		sess.store(c.ID(), git.CheckResult{Stale: true, Commit: "abc"})

		failed := map[container.ContainerID]error{}
		docker := mockRebuild.NewMockImageBuilder(t)
		params := updateParams.Params{Git: gitConfig.Defaults{Enable: true}}
		progress := &state.Progress{}
		progress.AddScanned(&log, c, container.ImageID("git:new"), params)
		progress.AddScanned(&log, fresh, fresh.ImageID(), params)
		progress.AddScanned(&log, dependency, dependency.ImageID(), params)
		sess.KeepRunning(nil, []*container.Container{c, fresh, dependency})
		sess.PrepareRebuilds(&log, t.Context(), docker, []*container.Container{c}, params, progress, failed)
		progress.UpdateFailed(&log, failed)

		report := progress.Report(&log)

		require.ErrorIs(t, failed[c.ID()], context.Canceled)
		assert.Contains(t, failed[c.ID()].Error(), "partially recreated services")
		require.ErrorIs(t, failed[fresh.ID()], context.Canceled)
		assert.NotContains(t, failed, dependency.ID(), "the apply doesn't update a dependency")
		assert.False(t, c.IsStale())
		// Compose reported both tracked containers under new IDs, which means
		// it replaced them before the apply failed, including the one outside
		// the batch.
		assert.Equal(t, map[container.ContainerID]struct{}{c.ID(): {}, fresh.ID(): {}}, sess.applied)
		assert.Empty(t, report.Updated())
		require.Len(t, report.Failed(), 2)
		assert.Contains(t, logs.String(), "may have partially recreated services")
		assert.NotContains(t, logs.String(), "Leaving running container untouched")

		// A rebind of a container Compose created before the failure
		// updates the failed status of the container it replaced.
		assert.Same(t, (*progress)[c.ID()], progress.StatusOf("new-api"))
		assert.Same(t, (*progress)[fresh.ID()], progress.StatusOf("new-fresh"))
	})

	t.Run("fails a service omitted from the compose apply result", func(t *testing.T) {
		t.Parallel()

		dir := writeComposeProjectDir(t)
		applier := mockRebuild.NewMockApplier(t)
		applier.EXPECT().
			Apply(mock.Anything, mock.Anything).
			Return(composeApply.Report{Containers: []composeApply.Container{{Service: "api", ID: "new-api", ImageID: "sha256:api"}}}, nil).
			Once()

		sess := NewSession(gitTestClient(t), composeApply.NewClient(dockerConfig.Docker{}))
		sess.apply = applier
		sess.checkout = func(context.Context, string, string, project.CheckoutOptions) error {
			return nil
		}

		api := gitAssociatedContainer("api", "/api", "webstack-api:latest", map[string]string{
			labels.ComposeDir:                 dir,
			composeLabels.ComposeServiceLabel: "api",
		})
		worker := gitAssociatedContainer("worker", "/worker", "webstack-worker:latest", map[string]string{
			labels.ComposeDir:                 dir,
			composeLabels.ComposeServiceLabel: "worker",
		})

		api.SetStale(true)
		worker.SetStale(true)

		result := git.CheckResult{Stale: true, Commit: "abc"}
		sess.store(api.ID(), result)
		sess.store(worker.ID(), result)

		var logs bytes.Buffer

		log := zerolog.New(&logs)
		failed := map[container.ContainerID]error{}
		docker := mockRebuild.NewMockImageBuilder(t)
		params := updateParams.Params{Git: gitConfig.Defaults{Enable: true}}
		progress := &state.Progress{}
		progress.AddScanned(&log, api, container.ImageID("git:abc"), params)
		progress.AddScanned(&log, worker, container.ImageID("git:abc"), params)
		sess.PrepareRebuilds(&log, t.Context(), docker, []*container.Container{api, worker}, params, progress, failed)
		progress.UpdateFailed(&log, failed)

		report := progress.Report(&log)

		assert.NotContains(t, failed, api.ID())
		require.ErrorIs(t, failed[worker.ID()], errGitComposeInstance)
		assert.False(t, worker.IsStale())
		// Compose ran up for the omitted service too. The session counts it
		// as replaced and rebinds the containers that need it.
		assert.Contains(t, sess.applied, api.ID())
		assert.Contains(t, sess.applied, worker.ID())
		require.Len(t, report.Updated(), 1)
		require.Len(t, report.Failed(), 1)
		assert.Contains(t, logs.String(), "Runtime state is unknown")
		assert.NotContains(t, logs.String(), "Leaving running container untouched")
	})

	t.Run("builds only when no-restart is set", func(t *testing.T) {
		t.Parallel()

		dir := writeComposeProjectDir(t)
		applier := mockRebuild.NewMockApplier(t)

		var got composeApply.Request

		applier.EXPECT().
			Apply(mock.Anything, mock.Anything).
			Run(func(_ context.Context, req composeApply.Request) {
				got = req
			}).
			Return(composeApply.Report{Containers: []composeApply.Container{{Service: "api", ImageID: "sha256:built"}}}, nil).
			Once()

		sess := NewSession(gitTestClient(t), composeApply.NewClient(dockerConfig.Docker{}))
		sess.apply = applier
		sess.checkout = func(context.Context, string, string, project.CheckoutOptions) error {
			return nil
		}

		c := gitAssociatedContainer("api", "/api", "webstack-api:latest", map[string]string{
			labels.ComposeDir:                 dir,
			composeLabels.ComposeServiceLabel: "api",
		})
		c.SetStale(true)
		sess.store(c.ID(), git.CheckResult{Stale: true, Commit: "abc"})

		failed := map[container.ContainerID]error{}
		docker := mockRebuild.NewMockImageBuilder(t)
		params := updateParams.Params{NoRestart: true, Git: gitConfig.Defaults{Enable: true}}
		progress := &state.Progress{}
		progress.AddScanned(newTestLogger(t), c, container.ImageID("git:abc"), params)
		sess.PrepareRebuilds(
			newTestLogger(t),
			t.Context(),
			docker,
			[]*container.Container{c},
			params,
			progress,
			failed,
		)

		report := progress.Report(newTestLogger(t))

		assert.Empty(t, failed)
		assert.True(t, got.BuildOnly)
		assert.Empty(t, sess.applied)
		assert.Equal(t, container.ImageID("sha256:built"), sess.built[c.ID()])
		assert.Contains(t, sess.NoRestartBuiltIDs(params), c.ID())
		assert.Empty(t, report.Updated())
		require.Len(t, report.Stale(), 1)
	})

	t.Run("reports Compose build failures without partial runtime claims", func(t *testing.T) {
		t.Parallel()

		dir := writeComposeProjectDir(t)
		applier := mockRebuild.NewMockApplier(t)
		applier.EXPECT().
			Apply(mock.Anything, mock.Anything).
			Return(composeApply.Report{}, context.Canceled).
			Once()

		sess := NewSession(gitTestClient(t), composeApply.NewClient(dockerConfig.Docker{}))
		sess.apply = applier
		sess.checkout = func(context.Context, string, string, project.CheckoutOptions) error {
			return nil
		}

		c := gitAssociatedContainer("api", "/api", "webstack-api:latest", map[string]string{
			labels.ComposeDir:                 dir,
			composeLabels.ComposeServiceLabel: "api",
		})
		c.SetStale(true)
		sess.store(c.ID(), git.CheckResult{Stale: true, Commit: "abc"})

		var logs bytes.Buffer

		log := zerolog.New(&logs)
		failed := map[container.ContainerID]error{}
		docker := mockRebuild.NewMockImageBuilder(t)
		params := updateParams.Params{NoRestart: true, Git: gitConfig.Defaults{Enable: true}}
		sess.PrepareRebuilds(&log, t.Context(), docker, []*container.Container{c}, params, nil, failed)

		require.ErrorIs(t, failed[c.ID()], context.Canceled)
		assert.Contains(t, failed[c.ID()].Error(), "compose build failed")
		assert.False(t, c.IsStale())
		assert.Empty(t, sess.built)
		assert.Empty(t, sess.applied)
		assert.NotContains(t, logs.String(), "partially recreated services")
	})

	t.Run("fails the project when services resolve different commits", func(t *testing.T) {
		t.Parallel()

		dir := writeComposeProjectDir(t)
		checkedOut := false
		sess := NewSession(gitTestClient(t), composeApply.NewClient(dockerConfig.Docker{}))
		sess.apply = mockRebuild.NewMockApplier(t)
		sess.checkout = func(context.Context, string, string, project.CheckoutOptions) error {
			checkedOut = true

			return nil
		}

		api := gitAssociatedContainer("api", "/api", "webstack-api:latest", map[string]string{
			labels.ComposeDir:                 dir,
			composeLabels.ComposeServiceLabel: "api",
		})
		worker := gitAssociatedContainer("worker", "/worker", "webstack-worker:latest", map[string]string{
			labels.ComposeDir:                 dir,
			composeLabels.ComposeServiceLabel: "worker",
		})

		api.SetStale(true)
		worker.SetStale(true)
		sess.store(api.ID(), git.CheckResult{Stale: true, Commit: "aaa"})
		sess.store(worker.ID(), git.CheckResult{Stale: true, Commit: "bbb"})

		failed := map[container.ContainerID]error{}
		docker := mockRebuild.NewMockImageBuilder(t)
		sess.PrepareRebuilds(newTestLogger(t), t.Context(), docker, []*container.Container{api, worker}, updateParams.Params{Git: gitConfig.Defaults{Enable: true}}, nil, failed)

		assert.False(t, checkedOut)
		require.ErrorIs(t, failed[api.ID()], errGitComposeCommit)
		require.ErrorIs(t, failed[worker.ID()], errGitComposeCommit)
		assert.False(t, api.IsStale())
		assert.False(t, worker.IsStale())
	})

	t.Run("stamps each service from its own tag", func(t *testing.T) {
		t.Parallel()

		dir := writeComposeProjectDir(t)
		applier := mockRebuild.NewMockApplier(t)

		var got composeApply.Request

		applier.EXPECT().
			Apply(mock.Anything, mock.Anything).
			Run(func(_ context.Context, req composeApply.Request) {
				got = req
			}).
			Return(composeApply.Report{Containers: []composeApply.Container{
				{Service: "api", ID: "new-api", ImageID: "sha256:api"},
				{Service: "worker", ID: "new-worker", ImageID: "sha256:worker"},
			}}, nil).
			Once()

		sess := NewSession(gitTestClient(t), composeApply.NewClient(dockerConfig.Docker{}))
		sess.apply = applier
		sess.checkout = func(context.Context, string, string, project.CheckoutOptions) error {
			return nil
		}

		api := gitAssociatedContainer("api", "/api", "webstack-api:latest", map[string]string{
			labels.ComposeDir:                 dir,
			composeLabels.ComposeServiceLabel: "api",
		})
		worker := gitAssociatedContainer("worker", "/worker", "webstack-worker:latest", map[string]string{
			labels.ComposeDir:                 dir,
			composeLabels.ComposeServiceLabel: "worker",
		})

		api.SetStale(true)
		worker.SetStale(true)
		sess.store(api.ID(), git.CheckResult{Stale: true, Commit: "abc", Tag: "v1.2.3"})
		sess.store(worker.ID(), git.CheckResult{Stale: true, Commit: "abc", Tag: "v1.2.4"})

		failed := map[container.ContainerID]error{}
		docker := mockRebuild.NewMockImageBuilder(t)
		sess.PrepareRebuilds(newTestLogger(t), t.Context(), docker, []*container.Container{api, worker}, updateParams.Params{Git: gitConfig.Defaults{Enable: true}}, nil, failed)

		assert.Empty(t, failed)
		assert.Equal(t, "v1.2.3", got.Labels["api"][labels.GitLastTag])
		assert.Equal(t, "v1.2.4", got.Labels["worker"][labels.GitLastTag])
		assert.Contains(t, sess.applied, api.ID())
		assert.Contains(t, sess.applied, worker.ID())
	})

	t.Run("marks every replica of a service applied", func(t *testing.T) {
		t.Parallel()

		dir := writeComposeProjectDir(t)
		applier := mockRebuild.NewMockApplier(t)

		var got composeApply.Request

		applier.EXPECT().
			Apply(mock.Anything, mock.Anything).
			Run(func(_ context.Context, req composeApply.Request) {
				got = req
			}).
			Return(composeApply.Report{Containers: []composeApply.Container{
				{Service: "api", Name: "/web-1", ID: "new-1", ImageID: "sha256:api"},
				{Service: "api", Name: "/web-2", ID: "new-2", ImageID: "sha256:api"},
			}}, nil).
			Once()

		sess := NewSession(gitTestClient(t), composeApply.NewClient(dockerConfig.Docker{}))
		sess.apply = applier
		sess.checkout = func(context.Context, string, string, project.CheckoutOptions) error {
			return nil
		}

		one := gitAssociatedContainer("api-1", "web-1", "webstack-api:latest", map[string]string{
			labels.ComposeDir:                 dir,
			composeLabels.ComposeServiceLabel: "api",
		})
		two := gitAssociatedContainer("api-2", "web-2", "webstack-api:latest", map[string]string{
			labels.ComposeDir:                 dir,
			composeLabels.ComposeServiceLabel: "api",
		})

		one.SetStale(true)
		two.SetStale(true)

		result := git.CheckResult{Stale: true, Commit: "abc"}
		sess.store(one.ID(), result)
		sess.store(two.ID(), result)

		failed := map[container.ContainerID]error{}
		docker := mockRebuild.NewMockImageBuilder(t)
		sess.PrepareRebuilds(newTestLogger(t), t.Context(), docker, []*container.Container{one, two}, updateParams.Params{Git: gitConfig.Defaults{Enable: true}}, nil, failed)

		assert.Empty(t, failed)
		assert.Equal(t, []string{"api"}, got.Services)
		assert.Contains(t, sess.applied, one.ID())
		assert.Contains(t, sess.applied, two.ID())
	})

	t.Run("tracks every recreated replica in a mixed stale and fresh service", func(t *testing.T) {
		t.Parallel()

		dir := writeComposeProjectDir(t)
		applier := mockRebuild.NewMockApplier(t)
		applier.EXPECT().
			Apply(mock.Anything, mock.Anything).
			Return(composeApply.Report{Containers: []composeApply.Container{
				{Service: "api", Name: "/web-1", ID: "new-1", ImageID: "sha256:api"},
				{Service: "api", Name: "/web-2", ID: "new-2", ImageID: "sha256:api"},
			}}, nil).
			Once()

		sess := NewSession(gitTestClient(t), composeApply.NewClient(dockerConfig.Docker{}))
		sess.apply = applier
		sess.checkout = func(context.Context, string, string, project.CheckoutOptions) error {
			return nil
		}

		stale := gitAssociatedContainer("api-1", "web-1", "webstack-api:latest", map[string]string{
			labels.ComposeDir:                 dir,
			composeLabels.ComposeServiceLabel: "api",
		})
		fresh := gitAssociatedContainer("api-2", "web-2", "webstack-api:latest", map[string]string{
			labels.ComposeDir:                 dir,
			composeLabels.ComposeServiceLabel: "api",
		})

		stale.SetStale(true)

		result := git.CheckResult{Stale: true, Commit: "abc", Tag: "v1.2.3"}
		sess.store(stale.ID(), result)

		params := updateParams.Params{Git: gitConfig.Defaults{Enable: true}}
		progress := &state.Progress{}
		progress.AddScanned(newTestLogger(t), stale, container.ImageID("git:"+result.Commit), params)
		progress.AddScanned(newTestLogger(t), fresh, fresh.ImageID(), params)

		failed := map[container.ContainerID]error{}
		docker := mockRebuild.NewMockImageBuilder(t)
		sess.PrepareRebuilds(newTestLogger(t), t.Context(), docker, []*container.Container{stale}, params, progress, failed)

		report := progress.Report(newTestLogger(t))

		assert.Empty(t, failed)
		assert.Contains(t, sess.applied, stale.ID())
		assert.Contains(t, sess.applied, fresh.ID())
		require.Len(t, report.Updated(), 2)
		assert.Empty(t, report.Stale())
		assert.NotEmpty(t, report.Updated()[0].NewContainerID())
		assert.NotEmpty(t, report.Updated()[1].NewContainerID())
		assert.Empty(t, sess.ExcludeApplied([]*container.Container{stale, fresh}))
	})

	t.Run("records no replacement for a no-restart build in a mixed stale and fresh service", func(t *testing.T) {
		t.Parallel()

		dir := writeComposeProjectDir(t)
		stale := gitAssociatedContainer("api-1", "web-1", "webstack-api:latest", map[string]string{
			labels.ComposeDir:                 dir,
			composeLabels.ComposeServiceLabel: "api",
		})
		fresh := gitAssociatedContainer("api-2", "web-2", "webstack-api:latest", map[string]string{
			labels.ComposeDir:                 dir,
			composeLabels.ComposeServiceLabel: "api",
		})

		// A build-only apply recreates nothing, so compose ps lists the
		// existing containers under their own IDs.
		applier := mockRebuild.NewMockApplier(t)
		applier.EXPECT().
			Apply(mock.Anything, mock.Anything).
			Return(composeApply.Report{Containers: []composeApply.Container{
				{Service: "api", Name: "/web-1", ID: stale.ID(), ImageID: "sha256:api"},
				{Service: "api", Name: "/web-2", ID: fresh.ID(), ImageID: "sha256:api"},
			}}, nil).
			Once()

		sess := NewSession(gitTestClient(t), composeApply.NewClient(dockerConfig.Docker{}))
		sess.apply = applier
		sess.checkout = func(context.Context, string, string, project.CheckoutOptions) error {
			return nil
		}

		stale.SetStale(true)

		result := git.CheckResult{Stale: true, Commit: "abc", Tag: "v1.2.3"}
		sess.store(stale.ID(), result)

		params := updateParams.Params{NoRestart: true, Git: gitConfig.Defaults{Enable: true}}
		progress := &state.Progress{}
		progress.AddScanned(newTestLogger(t), stale, container.ImageID("git:"+result.Commit), params)
		progress.AddScanned(newTestLogger(t), fresh, fresh.ImageID(), params)

		failed := map[container.ContainerID]error{}
		docker := mockRebuild.NewMockImageBuilder(t)
		sess.PrepareRebuilds(newTestLogger(t), t.Context(), docker, []*container.Container{stale}, params, progress, failed)

		report := progress.Report(newTestLogger(t))

		assert.Empty(t, failed)
		assert.Empty(t, sess.applied)
		assert.Equal(t, container.ImageID("sha256:api"), sess.built[stale.ID()])
		assert.Equal(t, container.ImageID("sha256:api"), sess.built[fresh.ID()])
		assert.Empty(t, report.Updated())
		require.Len(t, report.Scanned(), 2)

		for _, status := range report.Scanned() {
			assert.Empty(t, status.NewContainerID(), status.Name())
		}
	})

	t.Run("accepts additional Compose replicas absent from filtered progress", func(t *testing.T) {
		t.Parallel()

		dir := writeComposeProjectDir(t)
		applier := mockRebuild.NewMockApplier(t)
		applier.EXPECT().
			Apply(mock.Anything, mock.Anything).
			Return(composeApply.Report{Containers: []composeApply.Container{
				{Service: "api", Name: "/web-1", ID: "new-1", ImageID: "sha256:api"},
				{Service: "api", Name: "/web-2", ID: "new-2", ImageID: "sha256:api"},
			}}, nil).
			Once()

		sess := NewSession(gitTestClient(t), composeApply.NewClient(dockerConfig.Docker{}))
		sess.apply = applier
		sess.checkout = func(context.Context, string, string, project.CheckoutOptions) error {
			return nil
		}

		stale := gitAssociatedContainer("api-1", "web-1", "webstack-api:latest", map[string]string{
			labels.ComposeDir:                 dir,
			composeLabels.ComposeServiceLabel: "api",
		})
		fresh := gitAssociatedContainer("api-2", "web-2", "webstack-api:latest", map[string]string{
			labels.ComposeDir:                 dir,
			composeLabels.ComposeServiceLabel: "api",
		})

		stale.SetStale(true)

		result := git.CheckResult{Stale: true, Commit: "abc", Tag: "v1.2.3"}
		sess.store(stale.ID(), result)

		params := updateParams.Params{Git: gitConfig.Defaults{Enable: true}}
		progress := &state.Progress{}
		progress.AddScanned(newTestLogger(t), stale, container.ImageID("git:"+result.Commit), params)

		var logs bytes.Buffer

		log := zerolog.New(&logs)
		failed := map[container.ContainerID]error{}
		docker := mockRebuild.NewMockImageBuilder(t)
		sess.PrepareRebuilds(&log, t.Context(), docker, []*container.Container{stale}, params, progress, failed)

		report := progress.Report(&log)

		assert.Empty(t, failed)
		assert.Contains(t, sess.applied, stale.ID())
		assert.NotContains(t, sess.applied, fresh.ID())
		require.Len(t, report.Updated(), 1)
		assert.Contains(t, logs.String(), "replica absent from filtered progress")
	})

	t.Run("does not apply a replica compose did not identify", func(t *testing.T) {
		t.Parallel()

		dir := writeComposeProjectDir(t)
		applier := mockRebuild.NewMockApplier(t)
		applier.EXPECT().
			Apply(mock.Anything, mock.Anything).
			Return(composeApply.Report{Containers: []composeApply.Container{
				{Service: "api", Name: "web-1", ID: "new-1", ImageID: "sha256:api"},
			}}, nil).
			Once()

		sess := NewSession(gitTestClient(t), composeApply.NewClient(dockerConfig.Docker{}))
		sess.apply = applier
		sess.checkout = func(context.Context, string, string, project.CheckoutOptions) error {
			return nil
		}

		one := gitAssociatedContainer("api-1", "web-1", "webstack-api:latest", map[string]string{
			labels.ComposeDir:                 dir,
			composeLabels.ComposeServiceLabel: "api",
		})
		two := gitAssociatedContainer("api-2", "web-2", "webstack-api:latest", map[string]string{
			labels.ComposeDir:                 dir,
			composeLabels.ComposeServiceLabel: "api",
		})

		one.SetStale(true)
		two.SetStale(true)

		result := git.CheckResult{Stale: true, Commit: "abc"}
		sess.store(one.ID(), result)
		sess.store(two.ID(), result)

		failed := map[container.ContainerID]error{}
		docker := mockRebuild.NewMockImageBuilder(t)
		sess.PrepareRebuilds(newTestLogger(t), t.Context(), docker, []*container.Container{one, two}, updateParams.Params{Git: gitConfig.Defaults{Enable: true}}, nil, failed)

		assert.NotContains(t, failed, one.ID())
		require.ErrorIs(t, failed[two.ID()], errGitComposeInstance)
		assert.False(t, two.IsStale())
		assert.Contains(t, sess.applied, one.ID())
		assert.Contains(t, sess.applied, two.ID())
	})
}

// TestSession_applyCompose_waiting verifies that a service that the apply left
// alone still has an update, doesn't count as failed and names the container
// that it waits for. If every service waits, the project directory goes back to
// its previous commit.
func TestSession_applyCompose_waiting(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name string
		// worker adds a second service, which the apply updates.
		worker bool
	}{
		{name: "another service is applied", worker: true},
		{name: "no service is applied"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			dir, first := initGitRepo(t)
			require.NoError(t, os.WriteFile(filepath.Join(dir, "compose.yaml"), []byte("services: {}\n"), 0o600))

			repo, err := goGit.PlainOpen(dir)
			require.NoError(t, err)

			worktree, err := repo.Worktree()
			require.NoError(t, err)

			second, err := worktree.Commit("second", &goGit.CommitOptions{
				AllowEmptyCommits: true,
				Author:            &object.Signature{Name: "test", Email: "test@example.com", When: time.Now()},
			})
			require.NoError(t, err)
			require.NoError(t, project.RestoreHead(dir, project.Prior{Head: first}))

			containers := []*container.Container{gitAssociatedContainer("api-id", "/api", "api:latest", map[string]string{
				labels.ComposeDir:                 dir,
				composeLabels.ComposeProjectLabel: "webstack",
				composeLabels.ComposeServiceLabel: "api",
			})}
			report := composeApply.Report{Project: "webstack", Waiting: map[string]string{"api": "vpn"}}

			if tt.worker {
				containers = append(containers, gitAssociatedContainer("worker-id", "/worker", "worker:latest", map[string]string{
					labels.ComposeDir:                 dir,
					composeLabels.ComposeProjectLabel: "webstack",
					composeLabels.ComposeServiceLabel: "worker",
				}))
				report.Services = []string{"worker"}
				report.Containers = []composeApply.Container{{Project: "webstack", Service: "worker", Name: "worker", ID: "new-worker-id", Running: true}}
			}

			applier := mockRebuild.NewMockApplier(t)
			applier.EXPECT().Apply(mock.Anything, mock.Anything).Return(report, nil).Once()

			sess := NewSession(gitTestClient(t), applier)

			for _, c := range containers {
				c.SetStale(true)
				sess.store(c.ID(), git.CheckResult{Stale: true, Commit: second.String()})
			}

			failed := map[container.ContainerID]error{}
			require.NoError(t, sess.PrepareRebuilds(newTestLogger(t), t.Context(), mockRebuild.NewMockImageBuilder(t),
				containers, updateParams.Params{Git: gitConfig.Defaults{Enable: true}, GitComposeStash: true}, nil, failed))

			assert.Empty(t, failed)
			assert.True(t, containers[0].IsStale(), "the update is still due")
			assert.Equal(t, "vpn", sess.WaitsFor(containers[0]))

			head, err := repo.Head()
			require.NoError(t, err)

			if tt.worker {
				assert.Empty(t, sess.WaitsFor(containers[1]))
				assert.Contains(t, sess.applied, containers[1].ID())
				assert.Equal(t, second.String(), head.Hash().String())
			} else {
				assert.Equal(t, first, head.Hash().String())
			}
		})
	}
}

// TestSession_applyCompose_waitingReplica verifies that a container that one
// apply left alone doesn't wait once another apply of the session replaced it.
// Each replica of the service has its own project directory, which gives it an
// apply of its own.
func TestSession_applyCompose_waitingReplica(t *testing.T) {
	t.Parallel()

	waiting := composeApply.Report{Project: "webstack", Waiting: map[string]string{"api": "vpn"}}
	replaced := composeApply.Report{Project: "webstack", Services: []string{"api"}, Containers: []composeApply.Container{
		{Project: "webstack", Service: "api", Name: "api-1", ID: "new-1", Running: true},
		{Project: "webstack", Service: "api", Name: "api-2", ID: "new-2", Running: true},
	}}

	for _, tt := range []struct {
		name string
		// reports are the results of the two applies, in order.
		reports [2]composeApply.Report
	}{
		{name: "left alone before the replacement", reports: [2]composeApply.Report{waiting, replaced}},
		{name: "left alone after the replacement", reports: [2]composeApply.Report{replaced, waiting}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			applier := mockRebuild.NewMockApplier(t)
			heads := make(map[string]string, len(tt.reports))

			sess := NewSession(gitTestClient(t), applier)
			sess.checkout = func(_ context.Context, dir, _ string, opts project.CheckoutOptions) error {
				opts.Prior.Head = heads[dir]

				return nil
			}

			containers := make([]*container.Container, 0, len(tt.reports))

			for i, report := range tt.reports {
				dir, head := initGitRepo(t)
				require.NoError(t, os.WriteFile(filepath.Join(dir, "compose.yaml"), []byte("services: {}\n"), 0o600))

				heads[dir] = head

				number := strconv.Itoa(i + 1)
				c := gitAssociatedContainer("old-"+number, "/api-"+number, "api:latest", map[string]string{
					labels.ComposeDir:                 dir,
					composeLabels.ComposeProjectLabel: "webstack",
					composeLabels.ComposeServiceLabel: "api",
				})
				c.SetStale(true)
				sess.store(c.ID(), git.CheckResult{Stale: true, Commit: "new-commit"})

				containers = append(containers, c)

				applier.EXPECT().Apply(mock.Anything, mock.MatchedBy(func(req composeApply.Request) bool { return req.Ref.Dir == dir })).
					Return(report, nil).Once()
			}

			sess.KeepRunning(nil, containers)

			failed := map[container.ContainerID]error{}
			require.NoError(t, sess.PrepareRebuilds(newTestLogger(t), t.Context(), mockRebuild.NewMockImageBuilder(t),
				containers, updateParams.Params{Git: gitConfig.Defaults{Enable: true}}, nil, failed))

			assert.Empty(t, failed)

			for _, c := range containers {
				assert.Empty(t, sess.WaitsFor(c), "container %s", c.Name())
				assert.Contains(t, sess.applied, c.ID())
			}
		})
	}
}

// TestSession_applyCompose_rollbackFails verifies that the apply returns the
// error of a rollback that failed while every service waits. The service still
// waits and doesn't count as failed.
func TestSession_applyCompose_rollbackFails(t *testing.T) {
	t.Parallel()

	api := gitAssociatedContainer("api-id", "/api", "api:latest", map[string]string{
		composeLabels.ComposeProjectLabel: "webstack",
		composeLabels.ComposeServiceLabel: "api",
	})

	applier := mockRebuild.NewMockApplier(t)
	applier.EXPECT().Apply(mock.Anything, mock.Anything).
		Return(composeApply.Report{Project: "webstack", Waiting: map[string]string{"api": "vpn"}}, nil).Once()

	// The rollback fails because this checkout doesn't record a previous commit.
	sess := NewSession(gitTestClient(t), applier)
	sess.checkout = func(context.Context, string, string, project.CheckoutOptions) error { return nil }

	batch := &composeBatch{members: []composeMember{{container: api, result: git.CheckResult{Stale: true, Commit: "new-commit"}}}}
	batch.ref.Dir = t.TempDir()

	failed := map[container.ContainerID]error{}
	err := sess.applyCompose(newTestLogger(t), t.Context(), batch, updateParams.Params{}, nil, failed)

	require.ErrorContains(t, err, "rollback checkout")
	assert.Empty(t, failed)
	assert.Equal(t, "vpn", sess.WaitsFor(api))
}

// TestSession_recordComposeResults verifies what a session records for the
// replicas of a service when Compose replaced one of them and kept the others.
// The stale replica that Compose kept counts as updated although the apply
// changed its name, while the fresh one stays as the scan found it.
func TestSession_recordComposeResults(t *testing.T) {
	t.Parallel()

	log := newTestLogger(t)
	replaced := gitAssociatedContainer("api-1", "web-1", "webstack-api:latest", nil)
	renamed := gitAssociatedContainer("api-2", "0123456789ab_web-2", "webstack-api:latest", nil)
	fresh := gitAssociatedContainer("api-3", "web-3", "webstack-api:latest", nil)

	replaced.SetStale(true)
	renamed.SetStale(true)

	params := updateParams.Params{Git: gitConfig.Defaults{Enable: true}}
	progress := &state.Progress{}
	progress.AddScanned(log, replaced, "git:abc", params)
	progress.AddScanned(log, renamed, "git:abc", params)
	progress.AddScanned(log, fresh, fresh.ImageID(), params)

	result := git.CheckResult{Stale: true, Commit: "abc"}
	services := composeServices{
		names:   []string{"api"},
		members: map[string][]composeMember{"api": {{container: replaced, result: result}, {container: renamed, result: result}}},
	}

	sess := NewSession(gitTestClient(t), mockRebuild.NewMockApplier(t))
	failed := map[container.ContainerID]error{}
	sess.recordComposeResults(log, services, []composeApply.Container{
		{Service: "api", Name: "/web-1", ID: "new-1", ImageID: "sha256:api"},
		{Service: "api", Name: "/web-2", ID: renamed.ID(), ImageID: renamed.ImageID()},
		{Service: "api", Name: "/web-3", ID: fresh.ID(), ImageID: "sha256:api"},
	}, params, progress, failed)

	assert.Empty(t, failed)
	assert.Equal(t, map[container.ContainerID]struct{}{replaced.ID(): {}}, sess.applied)

	report := progress.Report(log)
	require.Len(t, report.Updated(), 2)
	assert.Equal(t, replaced.ID(), report.Updated()[0].ID())
	assert.Equal(t, renamed.ID(), report.Updated()[1].ID())
	require.Len(t, report.Fresh(), 1)
	assert.Equal(t, fresh.ImageID(), report.Fresh()[0].LatestImageID())
}

// TestSession_recordComposeResults_temporaryName verifies that a replacement
// listed under its temporary name matches the container that Compose recreated
// under the final name. The session would otherwise report the successful apply
// as failed when the service has several replicas.
func TestSession_recordComposeResults_temporaryName(t *testing.T) {
	t.Parallel()

	log := newTestLogger(t)
	replacement := gitAssociatedContainer("api-1", "0123456789ab_web-1", "webstack-api:latest", map[string]string{
		composeLabels.ComposeProjectLabel:    "webstack",
		composeLabels.ComposeServiceLabel:    "api",
		composeLabels.ComposeContainerNumber: "1",
		composeLabels.ComposeReplaceLabel:    "web-1",
	})
	replica := gitAssociatedContainer("api-2", "web-2", "webstack-api:latest", nil)
	result := git.CheckResult{Stale: true, Commit: "abc"}
	services := composeServices{
		names:   []string{"api"},
		members: map[string][]composeMember{"api": {{container: replacement, result: result}, {container: replica, result: result}}},
	}

	sess := NewSession(gitTestClient(t), mockRebuild.NewMockApplier(t))
	failed := map[container.ContainerID]error{}
	sess.recordComposeResults(log, services, []composeApply.Container{
		{Service: "api", Name: "/web-1", ID: "new-1"},
		{Service: "api", Name: "/web-2", ID: "new-2"},
	}, updateParams.Params{Git: gitConfig.Defaults{Enable: true}}, &state.Progress{}, failed)

	assert.Empty(t, failed)
	assert.Equal(t, map[container.ContainerID]struct{}{replacement.ID(): {}, replica.ID(): {}}, sess.applied)
}

// TestSession_recordCompose pins what recording an applied Compose container
// leaves for the rest of the session: the report fields for the container, the
// session's applied and built records, and the source container's labels,
// which stay as they were.
func TestSession_recordCompose(t *testing.T) {
	t.Parallel()

	const commit = "0123456789abcdef0123456789abcdef01234567"

	type want struct {
		gitRepo   string
		gitRef    string
		changelog string
		newID     container.ContainerID
		latestID  container.ImageID
		applied   bool
		built     container.ImageID
		updated   bool
		stale     bool
	}

	labeled := func() *container.Container {
		return gitAssociatedContainer("api", "web-1", "webstack-api:latest", map[string]string{
			labels.GitRepo: "https://user:secret@git.example.com/org/app.git",
			labels.GitHost: "https://user:secret@git.example.com/gitea/",
		})
	}

	mapped := func() *container.Container {
		c := gitAssociatedContainer("api", "web-1", "webstack-api:latest", nil)
		c.DeleteLabel(labels.GitRepo)
		c.DeleteLabel(labels.GitRef)

		return c
	}

	mapping := map[string]gitConfig.Image{
		"webstack-api:latest": {Repo: "https://github.com/org/app.git", Ref: "release"},
	}

	// A build-only apply recreates nothing. The no-restart cases get the source
	// container's own ID because compose ps lists it under that ID.
	tests := []struct {
		name      string
		source    func() *container.Container
		noRestart bool
		item      composeApply.Container
		want      want
	}{
		{
			name:   "label association, replaced",
			source: labeled,
			item:   composeApply.Container{Service: "api", ID: "new-api", ImageID: "sha256:api"},
			want: want{
				gitRepo:   "https://git.example.com/org/app.git",
				gitRef:    "main",
				changelog: "https://git.example.com/gitea/org/app/releases/tag/v1.2.3",
				newID:     "new-api",
				latestID:  "sha256:api",
				applied:   true,
				built:     "sha256:api",
				updated:   true,
				stale:     true,
			},
		},
		{
			name:   "label association, kept",
			source: labeled,
			item:   composeApply.Container{Service: "api", ID: "api", ImageID: labeled().ImageID()},
			want: want{
				gitRepo:   "https://git.example.com/org/app.git",
				gitRef:    "main",
				changelog: "https://git.example.com/gitea/org/app/releases/tag/v1.2.3",
				latestID:  labeled().ImageID(),
				updated:   true,
			},
		},
		{
			name:      "label association, no restart",
			source:    labeled,
			noRestart: true,
			item:      composeApply.Container{Service: "api", ID: "api"},
			want: want{
				gitRepo:   "https://git.example.com/org/app.git",
				gitRef:    "main",
				changelog: "https://git.example.com/gitea/org/app/releases/tag/v1.2.3",
				latestID:  "git:" + commit,
				built:     "git:" + commit,
				stale:     true,
			},
		},
		{
			name:   "image mapping, replaced",
			source: mapped,
			item:   composeApply.Container{Service: "api", ID: "new-api", ImageID: "sha256:api"},
			want: want{
				gitRepo:   "https://github.com/org/app.git",
				gitRef:    "release",
				changelog: "https://github.com/org/app/releases/tag/v1.2.3",
				newID:     "new-api",
				latestID:  "sha256:api",
				applied:   true,
				built:     "sha256:api",
				updated:   true,
				stale:     true,
			},
		},
		{
			name:      "image mapping, no restart",
			source:    mapped,
			noRestart: true,
			item:      composeApply.Container{Service: "api", ID: "api", ImageID: "sha256:api"},
			want: want{
				gitRepo:   "https://github.com/org/app.git",
				gitRef:    "release",
				changelog: "https://github.com/org/app/releases/tag/v1.2.3",
				latestID:  "sha256:api",
				built:     "sha256:api",
				stale:     true,
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			sess := NewSession(gitTestClient(t), composeApply.NewClient(dockerConfig.Docker{}))
			c := tt.source()
			c.SetStale(true)

			params := updateParams.Params{
				Git:       gitConfig.Defaults{Images: mapping, Enable: true},
				NoRestart: tt.noRestart,

				EnableChangelog: true,
			}

			progress := &state.Progress{}
			progress.AddScanned(newTestLogger(t), c, container.ImageID("git:"+commit), params)

			sourceLabels := maps.Clone(containerLabels(c))

			result := git.CheckResult{Stale: true, Commit: commit, Tag: "v1.2.3"}
			sess.recordCompose(c, tt.item, params, result, progress, newTestLogger(t))

			// The replacement takes its labels from the Compose service, so
			// recording leaves the source's association and stamp labels alone.
			assert.Equal(t, sourceLabels, containerLabels(c))

			report := progress.Report(newTestLogger(t))
			require.Len(t, report.Scanned(), 1)
			status := report.Scanned()[0]

			_, applied := sess.applied[c.ID()]
			assert.Equal(t, tt.want, want{
				gitRepo:   status.GitRepo(),
				gitRef:    status.GitRef(),
				changelog: status.Changelog(),
				newID:     status.NewContainerID(),
				latestID:  status.LatestImageID(),
				applied:   applied,
				built:     sess.built[c.ID()],
				updated:   len(report.Updated()) == 1,
				stale:     c.IsStale(),
			})
		})
	}
}

// Test_composeServiceLabels verifies the labels written onto Compose services,
// including the redaction of credentials.
func Test_composeServiceLabels(t *testing.T) {
	t.Parallel()

	t.Run("omits git-watch when only process-wide enable is set", func(t *testing.T) {
		t.Parallel()

		c := gitAssociatedContainer("api", "/api", "webstack-api:latest", nil)
		got := composeServiceLabels(c, updateParams.Params{Git: gitConfig.Defaults{Enable: true}}, git.CheckResult{Commit: "abc"})
		assert.NotContains(t, got, labels.GitWatch)
		assert.Equal(t, "https://github.com/org/app.git", got[labels.GitRepo])
	})

	t.Run("redacts credentials from the Compose repository label", func(t *testing.T) {
		t.Parallel()

		c := gitAssociatedContainer("api", "/api", "webstack-api:latest", map[string]string{
			labels.GitRepo: "https://user:secret@example.com/org/app.git?token=secret",
		})
		got := composeServiceLabels(c, updateParams.Params{Git: gitConfig.Defaults{Enable: true}}, git.CheckResult{Commit: "abc"})
		assert.Equal(t, "https://example.com/org/app.git", got[labels.GitRepo])
		assert.NotContains(t, got[labels.GitRepo], "secret")
	})

	t.Run("redacts API origin credentials while preserving path and port", func(t *testing.T) {
		t.Parallel()

		c := gitAssociatedContainer("api", "/api", "webstack-api:latest", map[string]string{
			labels.GitHost: "https://user:secret@git.example.com:8443/git/api",
		})
		got := composeServiceLabels(c, updateParams.Params{Git: gitConfig.Defaults{Enable: true}}, git.CheckResult{Commit: "abc"})
		assert.Equal(t, "https://git.example.com:8443/git/api", got[labels.GitHost])
		assert.NotContains(t, got[labels.GitHost], "secret")
	})

	t.Run("omits malformed API origins", func(t *testing.T) {
		t.Parallel()

		c := gitAssociatedContainer("api", "/api", "webstack-api:latest", map[string]string{
			labels.GitHost: "https://",
		})
		got := composeServiceLabels(c, updateParams.Params{Git: gitConfig.Defaults{Enable: true}}, git.CheckResult{Commit: "abc"})
		assert.NotContains(t, got, labels.GitHost)
	})

	// Defaults written as labels would count as the container's own settings
	// on the next check. A later change to the git-dockerfile or git-context
	// configuration option would then no longer reach the container.
	t.Run("leaves process defaults off", func(t *testing.T) {
		t.Parallel()

		c := gitAssociatedContainer("api", "/api", "webstack-api:latest", nil)
		c.DeleteLabel(labels.GitRef)

		got := composeServiceLabels(c, updateParams.Params{Git: gitConfig.Defaults{
			DefaultRef:   gitConfig.DefaultRef,
			SemverPolicy: gitConfig.DefaultPolicy,
			Dockerfile:   "build/Dockerfile",
			Context:      "app",
			Enable:       true,
		}}, git.CheckResult{Commit: "abc"})

		assert.Equal(t, map[string]string{
			labels.GitLastCommit: "abc",
			labels.GitRepo:       "https://github.com/org/app.git",
		}, got)
	})

	t.Run("keeps values a git-image mapping supplied", func(t *testing.T) {
		t.Parallel()

		c := gitAssociatedContainer("api", "/api", "webstack-api:latest", nil)
		c.DeleteLabel(labels.GitRepo)
		c.DeleteLabel(labels.GitRef)

		got := composeServiceLabels(c, updateParams.Params{Git: gitConfig.Defaults{
			Images: map[string]gitConfig.Image{
				"webstack-api:latest": {
					Repo:       "https://github.com/org/app.git",
					Ref:        "release",
					Policy:     semver.PolicyMinor,
					Dockerfile: "build/Dockerfile",
					Context:    "app",
				},
			},
			DefaultRef: gitConfig.DefaultRef,
			Enable:     true,
		}}, git.CheckResult{Commit: "abc"})

		assert.Equal(t, map[string]string{
			labels.GitLastCommit:   "abc",
			labels.GitRepo:         "https://github.com/org/app.git",
			labels.GitRef:          "release",
			labels.GitSemverPolicy: semver.PolicyMinor,
			labels.GitDockerfile:   "build/Dockerfile",
			labels.GitContext:      "app",
		}, got)
	})

	t.Run("writes no association when the repository cannot be redacted", func(t *testing.T) {
		t.Parallel()

		c := gitAssociatedContainer("api", "/api", "webstack-api:latest", map[string]string{
			labels.GitRepo: "://invalid",
		})
		got := composeServiceLabels(c, updateParams.Params{Git: gitConfig.Defaults{Enable: true}}, git.CheckResult{Commit: "abc"})

		assert.Equal(t, map[string]string{labels.GitLastCommit: "abc"}, got)
	})

	t.Run("writes git-watch when the source label enabled it", func(t *testing.T) {
		t.Parallel()

		c := gitAssociatedContainer("api", "/api", "webstack-api:latest", map[string]string{
			labels.GitWatch: "true",
		})
		got := composeServiceLabels(c, updateParams.Params{}, git.CheckResult{Commit: "abc"})
		assert.Equal(t, "true", got[labels.GitWatch])
	})
}
