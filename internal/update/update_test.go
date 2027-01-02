package update

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	cerrdefs "github.com/containerd/errdefs"
	dockerContainer "github.com/moby/moby/api/types/container"

	composeApply "github.com/nicholas-fedor/watchtower/internal/compose/apply"
	composeLabels "github.com/nicholas-fedor/watchtower/internal/compose/labels"
	"github.com/nicholas-fedor/watchtower/internal/container"
	"github.com/nicholas-fedor/watchtower/internal/container/filters"
	containerImage "github.com/nicholas-fedor/watchtower/internal/container/image"
	"github.com/nicholas-fedor/watchtower/internal/container/labels"
	"github.com/nicholas-fedor/watchtower/internal/git"
	"github.com/nicholas-fedor/watchtower/internal/observability/logging"
	"github.com/nicholas-fedor/watchtower/internal/registry/auth"
	"github.com/nicholas-fedor/watchtower/internal/registry/ratelimit"
	dockerConfig "github.com/nicholas-fedor/watchtower/internal/settings/config/docker"
	gitConfig "github.com/nicholas-fedor/watchtower/internal/settings/config/git"
	registryConfig "github.com/nicholas-fedor/watchtower/internal/settings/config/registry"
	updateConfig "github.com/nicholas-fedor/watchtower/internal/settings/config/update"
	"github.com/nicholas-fedor/watchtower/internal/testutil/containerfixture"
	"github.com/nicholas-fedor/watchtower/internal/testutil/logcapture"
	"github.com/nicholas-fedor/watchtower/internal/testutil/modelfixture"
	mockUpdate "github.com/nicholas-fedor/watchtower/internal/update/mocks"
	updateParams "github.com/nicholas-fedor/watchtower/internal/update/params"
	"github.com/nicholas-fedor/watchtower/internal/update/rebuild"
	mockRebuild "github.com/nicholas-fedor/watchtower/internal/update/rebuild/mocks"
	"github.com/nicholas-fedor/watchtower/internal/update/restart"
	"github.com/nicholas-fedor/watchtower/internal/update/sorter"
	"github.com/nicholas-fedor/watchtower/internal/update/state"
)

// planTestRestarts builds the dependency graph of the monitored containers, as
// the update session does, and plans their restarts with a client mock that
// expects no calls.
//
// Parameters:
//   - t: Test that owns the plan.
//   - session: Git session that has checked the containers.
//   - config: Update parameters.
//   - progress: Session progress.
//   - filtered: The monitored containers, which are also every listed container.
//   - skipped: IDs of the containers treated as skipped by the dependency phase.
//
// Returns:
//   - []*container.Container: The containers to restart.
func planTestRestarts(
	t *testing.T,
	session *rebuild.Session,
	config updateParams.Params,
	progress *state.Progress,
	filtered []*container.Container,
	skipped map[container.ContainerID]struct{},
) []*container.Container {
	t.Helper()

	log := newTestLogger(t)
	graph, err := sorter.NewDependencyGraph(log, filtered, nil, config.UseComposeDependsOn)
	require.NoError(t, err)

	restarts, _, _, err := planRestarts(log, t.Context(), newMockClient(t), config, nil, session, nil, progress,
		graph, filtered, filtered, skipped)
	require.NoError(t, err)

	return restarts
}

// staleGitTestContainer returns a Git-watched container whose remote tip is
// newer than its stamp, after the session's staleness phase has checked and
// recorded it.
//
// Parameters:
//   - t: Test that owns the repository.
//   - config: Update parameters for the check.
//   - progress: Session progress that receives the check's result.
//
// Returns:
//   - *container.Container: The stale container, marked for update.
//   - *rebuild.Session: The session holding its check result.
//   - *git.Client: The session's Git client.
//   - string: The repository's tip commit.
func staleGitTestContainer(
	t *testing.T,
	config updateParams.Params,
	progress *state.Progress,
) (*container.Container, *rebuild.Session, *git.Client, string) {
	t.Helper()

	app, gitClient, commit := gitWatchedTestContainer(t, nil)
	session := rebuild.NewSession(gitClient, composeApply.NewClient(dockerConfig.Docker{}))

	_, err := checkStaleness(newTestLogger(t), t.Context(), newMockClient(t), config, auth.NewSession(registryConfig.Registry{}, ratelimit.New()),
		session, progress, []*container.Container{app})
	require.NoError(t, err)
	require.True(t, app.IsStale())

	return app, session, gitClient, commit
}

// vpnNetworkTestContainer returns a running container that joins the network
// namespace of `vpn`.
//
// Parameters:
//   - name: Container name, without the leading slash.
//   - id: Container ID.
//   - containerLabels: The container's labels.
//
// Returns:
//   - *container.Container: The container.
func vpnNetworkTestContainer(
	name, id string,
	containerLabels map[string]string,
	updates ...containerfixture.Update,
) *container.Container {
	return modelfixture.Container(append([]containerfixture.Update{
		containerfixture.WithName("/" + name),
		containerfixture.WithID(id),
		containerfixture.WithNetworkMode("container:vpn"),
		containerfixture.WithLabels(containerLabels),
	}, updates...)...)
}

// Test_checkStaleness_gitWithoutImageInfo verifies which Git-watched containers
// a session updates when Docker has deleted their image. Compose recreates a
// container from its project files. The session skips a container built from a
// Git URL, since Watchtower needs the image to recreate it.
func Test_checkStaleness_gitWithoutImageInfo(t *testing.T) {
	t.Parallel()

	repoDir, branch, _ := initGitRepoWithCommit(t)
	config := updateParams.Params{Git: gitConfig.Defaults{Enable: true}}

	tests := []struct {
		name        string
		composeDir  string
		wantSkipped int
	}{
		{name: "local Compose project", composeDir: repoDir, wantSkipped: 0},
		{name: "Git URL", composeDir: "", wantSkipped: 1},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			app := modelfixture.ContainerWithoutImageInfo(
				containerfixture.WithName("/app"),
				containerfixture.WithLabels(map[string]string{
					labels.GitRepo:       repoDir,
					labels.GitRef:        branch,
					labels.GitLastCommit: "0123456789abcdef0123456789abcdef01234567",
					labels.ComposeDir:    tt.composeDir,
				}),
			)
			session := rebuild.NewSession(git.New(newTestLogger(t), git.Options{Timeout: 5 * time.Second}), nil)
			progress := &state.Progress{}

			_, err := checkStaleness(newTestLogger(t), t.Context(), newMockClient(t), config,
				auth.NewSession(registryConfig.Registry{}, ratelimit.New()), session, progress, []*container.Container{app})
			require.NoError(t, err)

			assert.Equal(t, tt.wantSkipped == 0, app.IsStale())
			assert.Len(t, progress.Report(newTestLogger(t)).Skipped(), tt.wantSkipped)
		})
	}
}

// TestUpdate_ListingFailure checks that a session ends with the client's own
// error when its container listing fails, so the "Update execution failed"
// line does not repeat the listing prefix.
func TestUpdate_ListingFailure(t *testing.T) {
	t.Parallel()

	listErr := errors.New("failed to list containers: connection refused")

	client := newMockClient(t)
	client.EXPECT().ListContainers(mock.Anything, mock.Anything).Return(nil, listErr).Once()

	report, cleanupImages, err := update(newTestLogger(t), t.Context(), client, updateParams.Params{}, ratelimit.New(), nil)

	require.ErrorIs(t, err, listErr)
	require.EqualError(t, err, listErr.Error())
	assert.Nil(t, report)
	assert.Empty(t, cleanupImages)
}

// TestUpdate_RecoversContainersLeftRenamed verifies that a session lists the
// containers again after a container left under its temporary name takes its
// own name back, since the first listing names it and its dependents by the
// temporary name. A name filter for the container's own name then selects it,
// and the session checks it for an update. The test builds its client mock
// without the shared helper, whose recovery listing finds nothing.
func TestUpdate_RecoversContainersLeftRenamed(t *testing.T) {
	t.Parallel()

	running := containerfixture.WithContainerState(dockerContainer.State{Running: true})
	renamed := modelfixture.Container(
		containerfixture.WithName("/vpn-replaced-vpn-id"),
		containerfixture.WithID("vpn-id"),
		running,
	)
	restored := modelfixture.Container(containerfixture.WithName("/vpn"), containerfixture.WithID("vpn-id"), running)

	client := mockUpdate.NewMockClient(t)
	client.EXPECT().ListDependents(mock.Anything, mock.Anything).Return(nil, nil).Maybe()
	client.EXPECT().ListAllContainersWithLabel(mock.Anything, labels.ReviveStopped).Return(nil, nil).Maybe()
	mock.InOrder(
		client.EXPECT().ListContainers(mock.Anything, mock.Anything).Return([]*container.Container{renamed}, nil).Once(),
		client.EXPECT().ListContainersNamed(mock.Anything, container.TemporaryNamePattern).
			Return([]*container.Container{renamed}, nil).Once(),
		client.EXPECT().ListContainersNamed(mock.Anything, container.NamePattern("vpn")).Return(nil, nil).Once(),
		client.EXPECT().RenameContainer(mock.Anything, renamed.ID(), "vpn").Return(nil).Once(),
		client.EXPECT().ListContainers(mock.Anything, mock.Anything).Return([]*container.Container{restored}, nil).Once(),
		client.EXPECT().IsContainerStale(mock.Anything, restored, mock.Anything, mock.Anything).
			Return(false, container.ImageID(""), "", nil).Once(),
	)

	log := newTestLogger(t)
	filter, _, err := filters.BuildFilter(log, []string{"vpn"}, nil, nil, nil, nil, nil, false, "")
	require.NoError(t, err)

	report, _, err := update(log, t.Context(), client, updateParams.Params{Filter: filter}, ratelimit.New(), nil)
	require.NoError(t, err)

	scanned := make([]container.ContainerID, 0, 1)
	for _, status := range report.Scanned() {
		scanned = append(scanned, status.ID())
	}

	assert.Equal(t, []container.ContainerID{restored.ID()}, scanned)
}

// TestUpdate_CollectsImageOfRecoveredContainer verifies that a session returns
// the image of a stopped container the recovery removed, whose replacement took
// over in an earlier session, so the session's image cleanup removes it. The
// test builds the mock without the shared helper, whose recovery listing finds
// nothing.
func TestUpdate_CollectsImageOfRecoveredContainer(t *testing.T) {
	t.Parallel()

	left := modelfixture.Container(
		containerfixture.WithName("/vpn-replaced-vpn-id"),
		containerfixture.WithID("vpn-id"),
		containerfixture.WithImageName("vpn:latest"),
		containerfixture.WithImageID("sha256:old"),
		containerfixture.WithContainerState(dockerContainer.State{Status: dockerContainer.StateExited}),
	)
	replacement := modelfixture.Container(
		containerfixture.WithName("/vpn"),
		containerfixture.WithID("new-vpn-id"),
		containerfixture.WithImageID("sha256:new"),
		containerfixture.WithContainerState(dockerContainer.State{Running: true}),
	)

	client := mockUpdate.NewMockClient(t)
	client.EXPECT().ListDependents(mock.Anything, mock.Anything).Return(nil, nil).Maybe()
	client.EXPECT().ListAllContainersWithLabel(mock.Anything, labels.ReviveStopped).Return(nil, nil).Maybe()
	mock.InOrder(
		client.EXPECT().ListContainers(mock.Anything, mock.Anything).Return([]*container.Container{replacement}, nil).Once(),
		client.EXPECT().ListContainersNamed(mock.Anything, container.TemporaryNamePattern).
			Return([]*container.Container{left}, nil).Once(),
		client.EXPECT().ListContainersNamed(mock.Anything, container.NamePattern("vpn")).
			Return([]*container.Container{replacement}, nil).Once(),
		client.EXPECT().RemoveStoppedContainer(mock.Anything, left).Return(nil).Once(),
		client.EXPECT().IsContainerStale(mock.Anything, replacement, mock.Anything, mock.Anything).
			Return(false, container.ImageID("sha256:new"), "", nil).Once(),
	)

	_, images, err := update(newTestLogger(t), t.Context(), client, updateParams.Params{Cleanup: true}, ratelimit.New(), nil)
	require.NoError(t, err)

	assert.Equal(t, []string{"sha256:old vpn"}, imageEntries(images))
}

// TestUpdate_LeavesContainersUnderTemporaryName verifies that a session does
// not update a container that recovery left under its temporary name, here
// because a started container has its name. The session's filter leaves the
// container out, and the strict client mock fails the test on any update call
// or a second listing. The test builds the mock without the shared helper,
// whose recovery listing finds nothing.
func TestUpdate_LeavesContainersUnderTemporaryName(t *testing.T) {
	t.Parallel()

	running := containerfixture.WithContainerState(dockerContainer.State{Running: true})
	renamed := modelfixture.Container(
		containerfixture.WithName("/vpn-replaced-vpn-id"),
		containerfixture.WithID("vpn-id"),
		running,
	)
	holder := modelfixture.Container(containerfixture.WithName("/vpn"), containerfixture.WithID("other-vpn"), running)

	client := mockUpdate.NewMockClient(t)
	client.EXPECT().ListDependents(mock.Anything, mock.Anything).Return(nil, nil).Maybe()
	client.EXPECT().ListAllContainersWithLabel(mock.Anything, labels.ReviveStopped).Return(nil, nil).Maybe()
	client.EXPECT().ListContainers(mock.Anything, mock.Anything).Return([]*container.Container{renamed}, nil).Once()
	client.EXPECT().ListContainersNamed(mock.Anything, container.TemporaryNamePattern).
		Return([]*container.Container{renamed}, nil).Once()
	client.EXPECT().ListContainersNamed(mock.Anything, container.NamePattern("vpn")).Return([]*container.Container{holder}, nil).Once()

	log := newTestLogger(t)
	filter, _, err := filters.BuildFilter(log, nil, nil, nil, nil, nil, nil, false, "")
	require.NoError(t, err)

	report, _, err := update(log, t.Context(), client, updateParams.Params{Filter: filter}, ratelimit.New(), nil)
	require.NoError(t, err)
	assert.Empty(t, report.Scanned())
}

// TestUpdate_OldInstanceLeavesContainersRenamed verifies that an old
// Watchtower instance does not recover a container under its temporary name,
// since the current instance may be replacing it. The strict client mock
// fails the test on any inspect or rename.
func TestUpdate_OldInstanceLeavesContainersRenamed(t *testing.T) {
	t.Parallel()

	const oldID = "01d0000000000000000000000000000000000000000000000000000000000000"

	running := containerfixture.WithContainerState(dockerContainer.State{Running: true})
	oldSelf := modelfixture.Container(
		containerfixture.WithName("/watchtower-old-01d000000000"),
		containerfixture.WithID(oldID),
		containerfixture.WithLabels(map[string]string{labels.Watchtower: "true"}),
		running,
	)
	renamed := modelfixture.Container(
		containerfixture.WithName("/vpn-replaced-vpn-id"),
		containerfixture.WithID("vpn-id"),
		running,
	)

	client := newMockClient(t)
	client.EXPECT().ListContainers(mock.Anything, mock.Anything).
		Return([]*container.Container{oldSelf, renamed}, nil).Once()
	client.EXPECT().ListLabeledContainers(mock.Anything, labels.Watchtower).
		Return([]*container.Container{oldSelf}, nil).Once()
	client.EXPECT().SetRestartPolicy(mock.Anything, oldSelf.ID(),
		dockerContainer.RestartPolicy{Name: dockerContainer.RestartPolicyDisabled}).Return(nil).Once()

	_, _, err := update(newTestLogger(t), t.Context(), client,
		updateParams.Params{CurrentContainerID: container.ContainerID(oldID)}, ratelimit.New(), nil)
	require.ErrorIs(t, err, errOldSelfDetected)
}

// TestUpdate_InterruptedSelfUpdate verifies the session of a Watchtower that
// an interrupted self-update left under its old name. The container takes its
// name back before the session runs with a new listing. A failed rename fails
// the session. The strict client mock then rejects a restart policy change.
func TestUpdate_InterruptedSelfUpdate(t *testing.T) {
	t.Parallel()

	const selfID = "01d0000000000000000000000000000000000000000000000000000000000000"

	errDocker := errors.New("daemon unavailable")
	old := cleanupTestWatchtower(selfID, "watchtower-old-01d000000000-watchtower", "nickfedor/watchtower:latest")
	old.ContainerInfo().HostConfig.RestartPolicy = dockerContainer.RestartPolicy{Name: dockerContainer.RestartPolicyAlways}

	params := updateParams.Params{CurrentContainerID: container.ContainerID(selfID), Filter: filters.NoFilter, MonitorOnly: true}

	t.Run("runs the session under the original name", func(t *testing.T) {
		t.Parallel()

		restored := cleanupTestWatchtower(selfID, "watchtower", "nickfedor/watchtower:latest")

		client := newMockClient(t)
		mock.InOrder(
			client.EXPECT().ListContainers(mock.Anything, mock.Anything).Return([]*container.Container{old}, nil).Once(),
			client.EXPECT().ListLabeledContainers(mock.Anything, labels.Watchtower).Return([]*container.Container{old}, nil).Once(),
			client.EXPECT().RenameContainer(mock.Anything, old.ID(), "watchtower").Return(nil).Once(),
			client.EXPECT().ListContainers(mock.Anything, mock.Anything).Return([]*container.Container{restored}, nil).Once(),
			client.EXPECT().ListLabeledContainers(mock.Anything, labels.Watchtower).Return([]*container.Container{restored}, nil).Once(),
		)
		client.EXPECT().IsContainerStale(mock.Anything, restored, mock.Anything, mock.Anything).
			Return(false, restored.ImageID(), "", nil).Once()

		report, _, err := update(newTestLogger(t), t.Context(), client, params, ratelimit.New(), nil)
		require.NoError(t, err)

		if assert.Len(t, report.Scanned(), 1) {
			assert.Equal(t, "watchtower", report.Scanned()[0].Name())
		}
	})

	t.Run("fails the session when the rename fails", func(t *testing.T) {
		t.Parallel()

		client := newMockClient(t)
		client.EXPECT().ListContainers(mock.Anything, mock.Anything).Return([]*container.Container{old}, nil).Once()
		client.EXPECT().ListLabeledContainers(mock.Anything, labels.Watchtower).Return([]*container.Container{old}, nil).Once()
		client.EXPECT().RenameContainer(mock.Anything, old.ID(), "watchtower").Return(errDocker).Once()

		_, _, err := update(newTestLogger(t), t.Context(), client, params, ratelimit.New(), nil)
		require.ErrorIs(t, err, errDocker)
		assert.NotErrorIs(t, err, errOldSelfDetected)
	})
}

// TestUpdate_UnfinishedSelfUpdate verifies that a session which starts while an
// orchestrator replaces its own container leaves the self-update alone. The
// session lists the containers only once the orchestrator has exited. It ends
// without listing them when the orchestrator stops the process or is stuck and
// can't be removed.
func TestUpdate_UnfinishedSelfUpdate(t *testing.T) {
	t.Parallel()

	const selfID = "01d0000000000000000000000000000000000000000000000000000000000000"

	errDocker := errors.New("daemon unavailable")
	orchestrator := modelfixture.Container(
		containerfixture.WithName("/watchtower-orchestrator-"+selfID),
		containerfixture.WithLabels(map[string]string{labels.EphemeralOrchestrator: "true"}),
		containerfixture.WithContainerState(dockerContainer.State{Running: true}),
	)
	params := updateParams.Params{
		CurrentContainerID:  container.ContainerID(selfID),
		EphemeralSelfUpdate: true,
		Filter:              filters.NoFilter,
		MonitorOnly:         true,
	}

	t.Run("goes on once the orchestrator exits", func(t *testing.T) {
		t.Parallel()

		synctest.Test(t, func(t *testing.T) {
			client := mockUpdate.NewMockClient(t)
			mock.InOrder(
				client.EXPECT().ListLabeledContainers(mock.Anything, labels.EphemeralOrchestrator).
					Return([]*container.Container{orchestrator}, nil).Once(),
				client.EXPECT().ListLabeledContainers(mock.Anything, labels.EphemeralOrchestrator).Return(nil, nil).Once(),
				client.EXPECT().ListContainers(mock.Anything, mock.Anything).Return(nil, errDocker).Once(),
			)

			_, _, err := update(newTestLogger(t), t.Context(), client, params, ratelimit.New(), nil)
			require.ErrorIs(t, err, errDocker)
		})
	})

	t.Run("ends when a stuck orchestrator can't be removed", func(t *testing.T) {
		t.Parallel()

		stuck := modelfixture.Container(
			containerfixture.WithName("/watchtower-orchestrator-"+selfID),
			containerfixture.WithLabels(map[string]string{labels.EphemeralOrchestrator: "true"}),
			containerfixture.WithContainerState(dockerContainer.State{Running: true, Paused: true}),
			containerfixture.WithCreated(time.Now().Add(-time.Hour)),
		)

		// The mock fails the test on any other call, such as one that recovers
		// containers.
		client := mockUpdate.NewMockClient(t)
		client.EXPECT().ListLabeledContainers(mock.Anything, labels.EphemeralOrchestrator).
			Return([]*container.Container{stuck}, nil).Once()
		client.EXPECT().RemoveContainer(mock.Anything, stuck).Return(errDocker).Once()

		_, _, err := update(newTestLogger(t), t.Context(), client, params, ratelimit.New(), nil)
		require.ErrorIs(t, err, errDocker)
	})

	t.Run("ends when the orchestrator stops the process", func(t *testing.T) {
		t.Parallel()

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		// The mock fails the test on any other call.
		client := mockUpdate.NewMockClient(t)
		client.EXPECT().ListLabeledContainers(mock.Anything, labels.EphemeralOrchestrator).
			RunAndReturn(func(context.Context, string) ([]*container.Container, error) {
				cancel()

				return []*container.Container{orchestrator}, nil
			}).Once()

		_, _, err := update(newTestLogger(t), ctx, client, params, ratelimit.New(), nil)
		require.ErrorIs(t, err, context.Canceled)
		assert.True(t, stoppedBy(ctx, err), "the session ends as a stopped one")
	})
}

// TestUpdate_FailedComposeApplyOutsideCompose checks a container that a failed
// Compose apply created and that a session rebuilds from its Git URL at the
// same commit. The next session rebuilds it again until a replacement succeeds.
func TestUpdate_FailedComposeApplyOutsideCompose(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		// createErr is the error of creating the replacement.
		createErr error
		// wantStale is true when the next check still finds the container stale.
		wantStale bool
	}{
		{name: "failed replacement", createErr: errors.New("no space left on device"), wantStale: true},
		{name: "replaced", createErr: nil, wantStale: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			const newID = container.ContainerID("new-id")

			defaults := gitConfig.Defaults{Enable: true}
			before, gitClient, commit := gitWatchedTestContainer(t, map[string]string{
				composeLabels.ComposeProjectLabel: "webstack",
				composeLabels.ComposeServiceLabel: "app",
			})

			result, err := git.CheckContainer(t.Context(), gitClient, before, defaults)
			require.NoError(t, err)

			gitClient.RejectApply(before, result)

			// labeled returns the container with the label of the failed commit.
			labeled := func() *container.Container {
				containerLabels := maps.Clone(before.ContainerInfo().Config.Labels)
				containerLabels[labels.GitLastCommit] = commit

				return skipTestContainer("app-id", "app", containerLabels)
			}

			app := labeled()

			client := mockUpdate.NewMockClient(t)
			client.EXPECT().ListContainers(mock.Anything, mock.Anything).Return([]*container.Container{app}, nil).Once()
			client.EXPECT().ListContainersNamed(mock.Anything, mock.Anything).Return(nil, nil).Once()
			client.EXPECT().ListAllContainersWithLabel(mock.Anything, mock.Anything).Return(nil, nil).Maybe()
			client.EXPECT().ListLabeledContainers(mock.Anything, mock.Anything).Return(nil, nil).Maybe()
			client.EXPECT().SnapshotCopyFiles(mock.Anything, mock.Anything).Return(nil).Maybe()
			client.EXPECT().DiscardCopyFiles(mock.Anything).Maybe()

			// The check reads a local repository, which a build rejects.
			// The label changes to a hosted one between the two.
			client.EXPECT().ListDependents(mock.Anything, mock.Anything).
				RunAndReturn(func(context.Context, []*container.Container) ([]*container.Container, error) {
					app.SetLabel(labels.GitRepo, "https://git.example.com/app.git")

					return nil, nil
				}).Once()
			client.EXPECT().BuildRemoteImage(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
				Return(container.ImageID("sha256:built"), nil).Once()

			if tt.createErr != nil {
				client.EXPECT().CreateContainer(mock.Anything, app, mock.Anything).Return("", tt.createErr).Once()
				// The container stays in place and has to be running.
				client.EXPECT().StartContainerByID(mock.Anything, app.ID()).Return(nil).Once()
			} else {
				client.EXPECT().CreateContainer(mock.Anything, app, mock.Anything).Return(newID, nil).Once()
				client.EXPECT().StopContainer(mock.Anything, app, mock.Anything).Return(nil).Once()
				client.EXPECT().RenameContainer(mock.Anything, mock.Anything, mock.Anything).Return(nil).Times(2)
				client.EXPECT().StartContainerByID(mock.Anything, newID).Return(nil).Once()
				client.EXPECT().RemoveContainer(mock.Anything, app).Return(nil).Once()
			}

			_, _, err = update(newTestLogger(t), t.Context(), client, updateParams.Params{Git: defaults}, ratelimit.New(), nil, gitClient)
			require.NoError(t, err)

			got, err := git.CheckContainer(t.Context(), gitClient, labeled(), defaults)
			require.NoError(t, err)
			assert.Equal(t, tt.wantStale, got.Stale)
		})
	}
}

// TestCurrentOldInstance verifies that the current container is returned
// only when it is a listed Watchtower container with the watchtower-old- name
// prefix.
func TestCurrentOldInstance(t *testing.T) {
	t.Parallel()

	const (
		oldID     = "01d0000000000000000000000000000000000000000000000000000000000000"
		currentID = "c000000000000000000000000000000000000000000000000000000000000000"
	)

	old := cleanupTestWatchtower(oldID, "watchtower-old-01d000000000", "nickfedor/watchtower:latest")

	tests := []struct {
		name       string
		currentID  container.ContainerID
		containers []*container.Container
		want       *container.Container
	}{
		{
			name:       "an old Watchtower instance",
			currentID:  oldID,
			containers: []*container.Container{old},
			want:       old,
		},
		{
			name:       "no current container",
			currentID:  "",
			containers: []*container.Container{old},
			want:       nil,
		},
		{
			name:       "a current container that is not listed",
			currentID:  currentID,
			containers: []*container.Container{old},
			want:       nil,
		},
		{
			name:       "a current container that is not old",
			currentID:  currentID,
			containers: []*container.Container{cleanupTestWatchtower(currentID, "watchtower", "nickfedor/watchtower:latest")},
			want:       nil,
		},
		{
			name:       "an old name on a container that is not Watchtower",
			currentID:  oldID,
			containers: []*container.Container{skipTestContainer(oldID, "watchtower-old-01d000000000", nil)},
			want:       nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			assert.Same(t, tt.want, currentOldInstance(tt.containers, updateParams.Params{CurrentContainerID: tt.currentID}))
		})
	}
}

// TestCheckDependencies verifies the dependency phase. It skips containers
// that name themselves and the members of a cycle. It warns about a
// depends-on entry that names no container but not about one that names an
// unmonitored container. It fails when two containers share a name.
func TestCheckDependencies(t *testing.T) {
	t.Parallel()

	// dependent returns a container with a fresh ID, since each problem warns
	// only the first time the process sees it.
	dependent := func(name, dependsOn string) *container.Container {
		return skipTestContainer(containerfixture.RandomID(), name, map[string]string{labels.DependsOn: dependsOn})
	}

	t.Run("skips self-dependencies and cycle members and warns about unresolved links", func(t *testing.T) {
		t.Parallel()

		self := dependent("self", "self")
		a := dependent("a", "b")
		b := dependent("b", "a")
		app := dependent("app", "missing")
		web := dependent("web", "db")
		db := skipTestContainer(containerfixture.RandomID(), "db", nil)
		monitored := []*container.Container{self, a, b, app, web}
		all := append([]*container.Container{db}, monitored...)

		log, buf := logcapture.NewJSON(zerolog.DebugLevel)
		progress := &state.Progress{}

		graph, skipped, err := checkDependencies(log, updateParams.Params{}, progress, all, monitored)
		require.NoError(t, err)

		assert.NotNil(t, graph)
		assert.Equal(t, map[container.ContainerID]struct{}{self.ID(): {}, a.ID(): {}, b.ID(): {}}, skipped)
		assert.Equal(t, map[string]string{
			"self": errSelfDependency.Error(),
			"a":    errCircularDependency.Error(),
			"b":    errCircularDependency.Error(),
		}, reportErrors(progress.Report(log).Skipped()))
		assert.ElementsMatch(t, []string{
			logging.SelfDependency,
			logging.CircularDependency,
			logging.CircularDependency,
			logging.UnresolvedDependsOn,
		}, logcapture.Messages(t, buf.String(), "warn"))
	})

	t.Run("reports a cycle member that also names itself only as a cycle member", func(t *testing.T) {
		t.Parallel()

		// Each replica's depends-on names its own service, which resolves to
		// both replicas, so each depends on itself and on the other.
		replica := func(number string) *container.Container {
			return skipTestContainer(containerfixture.RandomID(), "proj-web-"+number, map[string]string{
				"com.docker.compose.project":          "proj",
				"com.docker.compose.service":          "web",
				"com.docker.compose.container-number": number,
				labels.DependsOn:                      "web",
			})
		}

		first, second := replica("1"), replica("2")
		monitored := []*container.Container{first, second}

		log, buf := logcapture.NewJSON(zerolog.DebugLevel)
		progress := &state.Progress{}

		_, skipped, err := checkDependencies(log, updateParams.Params{}, progress, monitored, monitored)
		require.NoError(t, err)

		assert.Equal(t, map[container.ContainerID]struct{}{first.ID(): {}, second.ID(): {}}, skipped)
		assert.Equal(t, map[string]string{
			"proj-web-1": errCircularDependency.Error(),
			"proj-web-2": errCircularDependency.Error(),
		}, reportErrors(progress.Report(log).Skipped()))
		assert.Equal(t, []string{logging.CircularDependency, logging.CircularDependency},
			logcapture.Messages(t, buf.String(), "warn"))
	})

	t.Run("fails with the sort error when the graph cannot be built", func(t *testing.T) {
		t.Parallel()

		monitored := []*container.Container{
			skipTestContainer("a000000000000000000000000000000000000000000000000000000000000000", "app", nil),
			skipTestContainer("b000000000000000000000000000000000000000000000000000000000000000", "app", nil),
		}

		graph, skipped, err := checkDependencies(newTestLogger(t), updateParams.Params{}, &state.Progress{},
			monitored, monitored)

		require.ErrorIs(t, err, errSortDependenciesFailed)
		assert.Nil(t, graph)
		assert.Nil(t, skipped)
	})
}

// TestPlanRestarts verifies the restart plan. Containers restart in
// dependency order, without cycle members. The monitored containers are
// sorted in place with cycle members last. A failed Git rebuild is recorded
// as failed and leaves the containers that depend on it running. A no-restart
// build is left out of the restart list.
func TestPlanRestarts(t *testing.T) {
	t.Parallel()

	t.Run("orders the restart list by dependency without cycle members", func(t *testing.T) {
		t.Parallel()

		cyclic := skipTestContainer("cyclic-id", "cyclic", nil)
		app := skipTestContainer("app-id", "app", map[string]string{labels.DependsOn: "db"})
		db := skipTestContainer("db-id", "db", nil)

		for _, c := range []*container.Container{cyclic, app, db} {
			c.SetStale(true)
		}

		monitored := []*container.Container{cyclic, app, db}
		restarts := planTestRestarts(t, rebuild.NewSession(nil, composeApply.NewClient(dockerConfig.Docker{})), updateParams.Params{}, &state.Progress{},
			monitored, map[container.ContainerID]struct{}{cyclic.ID(): {}})

		assert.Equal(t, []*container.Container{db, app}, restarts)
		// The monitored containers are sorted in place, with cycle members last.
		assert.Equal(t, []*container.Container{db, app, cyclic}, monitored)
	})

	t.Run("keeps a failed rebuild's dependents running", func(t *testing.T) {
		t.Parallel()

		config := updateParams.Params{Git: gitConfig.Defaults{Enable: true}}
		progress := &state.Progress{}
		app, session, _, _ := staleGitTestContainer(t, config, progress)
		web := skipTestContainer("web-id", "web", map[string]string{labels.DependsOn: "app"})

		// A remote without a host fails the build before any image is
		// built, so the client is never called.
		restarts := planTestRestarts(t, session, config, progress, []*container.Container{app, web}, nil)

		assert.Empty(t, restarts)

		failed := progress.Report(newTestLogger(t)).Failed()
		require.Len(t, failed, 1)
		assert.Equal(t, app.ID(), failed[0].ID())
	})

	t.Run("leaves a no-restart build out of the restart list", func(t *testing.T) {
		t.Parallel()

		config := updateParams.Params{Git: gitConfig.Defaults{Enable: true}, NoRestart: true}
		progress := &state.Progress{}
		app, session, gitClient, commit := staleGitTestContainer(t, config, progress)

		// An image an earlier no-restart session built for this commit is
		// reused without a build.
		gitClient.RecordUnrestartedBuild(app.ID(), commit, container.ImageID("sha256:built"))

		restarts := planTestRestarts(t, session, config, progress, []*container.Container{app}, nil)

		assert.Empty(t, restarts)
	})

	t.Run("ends with the sort error when the containers cannot be ordered", func(t *testing.T) {
		t.Parallel()

		// The session passes every cycle member in skipped. Leaving this
		// cycle out of it makes the first sort fail.
		a := skipTestContainer("a-id", "a", map[string]string{labels.DependsOn: "b"})
		b := skipTestContainer("b-id", "b", map[string]string{labels.DependsOn: "a"})
		monitored := []*container.Container{a, b}

		log := newTestLogger(t)
		graph, err := sorter.NewDependencyGraph(log, monitored, nil, false)
		require.NoError(t, err)

		restarts, _, _, err := planRestarts(log, t.Context(), newMockClient(t), updateParams.Params{}, nil,
			rebuild.NewSession(nil, composeApply.NewClient(dockerConfig.Docker{})), nil, &state.Progress{}, graph, monitored, monitored, nil)

		require.ErrorIs(t, err, errSortDependenciesFailed)
		assert.Nil(t, restarts)
	})
}

// TestPlanRestarts_rebinds verifies that the containers sharing the network
// namespace of a container to restart are rebound after it, stopped ones
// included, whether they are unmonitored, monitor-only or skipped by the
// dependency phase. The stopped ones are
// listed only when something restarts.
func TestPlanRestarts_rebinds(t *testing.T) {
	t.Parallel()

	t.Run("rebinds unmonitored, monitor-only and stopped dependents", func(t *testing.T) {
		t.Parallel()

		vpn := skipTestContainer("vpn-id", "vpn", nil)
		vpn.SetStale(true)

		excluded := vpnNetworkTestContainer("excluded", "excluded-id", nil)
		monitorOnly := vpnNetworkTestContainer("monitor-only", "monitor-only-id", map[string]string{labels.MonitorOnly: "true"})
		stopped := modelfixture.Container(
			containerfixture.WithName("/stopped"),
			containerfixture.WithID("stopped-id"),
			containerfixture.WithNetworkMode("container:vpn"),
			containerfixture.WithContainerState(dockerContainer.State{Status: dockerContainer.StateExited}),
		)
		other := skipTestContainer("other-id", "other", nil)

		all := []*container.Container{vpn, other, excluded, monitorOnly}
		monitored := []*container.Container{vpn, monitorOnly}

		log := newTestLogger(t)
		graph, err := sorter.NewDependencyGraph(log, monitored, []*container.Container{other, excluded}, false)
		require.NoError(t, err)

		client := mockUpdate.NewMockClient(t)
		client.EXPECT().ListDependents(mock.Anything, all).
			Return([]*container.Container{stopped}, nil).Once()

		restarts, _, _, err := planRestarts(log, t.Context(), client, updateParams.Params{}, nil,
			rebuild.NewSession(nil, composeApply.NewClient(dockerConfig.Docker{})), nil, &state.Progress{}, graph, all, monitored, nil)
		require.NoError(t, err)

		assert.Equal(t, []*container.Container{vpn, excluded, monitorOnly, stopped}, restarts)

		for _, c := range []*container.Container{excluded, monitorOnly, stopped} {
			assert.True(t, c.IsRebinding(), c.Name())
		}

		assert.False(t, vpn.IsRebinding())
	})

	t.Run("rebinds a dependent the dependency phase skipped", func(t *testing.T) {
		t.Parallel()

		vpn := skipTestContainer("vpn-id", "vpn", nil)
		vpn.SetStale(true)

		cyclic := vpnNetworkTestContainer("cyclic", "cyclic-id", nil)
		monitored := []*container.Container{vpn, cyclic}

		log := newTestLogger(t)
		graph, err := sorter.NewDependencyGraph(log, monitored, nil, false)
		require.NoError(t, err)

		client := mockUpdate.NewMockClient(t)
		client.EXPECT().ListDependents(mock.Anything, mock.Anything).Return(nil, nil).Once()

		// The session passes a cycle member in skipped. It keeps the image
		// it runs, so it is still rebound rather than left on a removed
		// namespace.
		restarts, _, _, err := planRestarts(log, t.Context(), client, updateParams.Params{}, nil,
			rebuild.NewSession(nil, composeApply.NewClient(dockerConfig.Docker{})), nil, &state.Progress{}, graph, monitored, monitored,
			map[container.ContainerID]struct{}{cyclic.ID(): {}})
		require.NoError(t, err)

		assert.Equal(t, []*container.Container{vpn, cyclic}, restarts)
		assert.True(t, cyclic.IsRebinding())
	})

	t.Run("lists no stopped dependents without restarts", func(t *testing.T) {
		t.Parallel()

		vpn := skipTestContainer("vpn-id", "vpn", nil)
		monitored := []*container.Container{vpn}

		log := newTestLogger(t)
		graph, err := sorter.NewDependencyGraph(log, monitored, nil, false)
		require.NoError(t, err)

		// The strict mock fails on a call to ListDependents.
		restarts, _, _, err := planRestarts(log, t.Context(), mockUpdate.NewMockClient(t), updateParams.Params{}, nil,
			rebuild.NewSession(nil, composeApply.NewClient(dockerConfig.Docker{})), nil, &state.Progress{}, graph, monitored, monitored, nil)
		require.NoError(t, err)
		assert.Empty(t, restarts)
	})

	t.Run("a failed listing ends the plan", func(t *testing.T) {
		t.Parallel()

		vpn := skipTestContainer("vpn-id", "vpn", nil)
		vpn.SetStale(true)

		monitored := []*container.Container{vpn}
		listErr := errors.New("failed to list containers: daemon unavailable")

		log := newTestLogger(t)
		graph, err := sorter.NewDependencyGraph(log, monitored, nil, false)
		require.NoError(t, err)

		client := mockUpdate.NewMockClient(t)
		client.EXPECT().ListDependents(mock.Anything, mock.Anything).Return(nil, listErr).Once()

		_, _, _, err = planRestarts(log, t.Context(), client, updateParams.Params{}, nil,
			rebuild.NewSession(nil, composeApply.NewClient(dockerConfig.Docker{})), nil, &state.Progress{}, graph, monitored, monitored, nil)
		require.ErrorIs(t, err, listErr)
	})
}

// TestPlanRestarts_protectsRunningDependents verifies that the plan treats a
// running container in the network namespace of a stale container alike
// whether the session's listing or the later listing of dependents returns
// it. Podman's running filter leaves out a stopping container, which the later
// listing then returns from outside the dependency graph. The plan rebinds an
// ordinary container after the stale one and keeps the stale one in place for
// a job run.
func TestPlanRestarts_protectsRunningDependents(t *testing.T) {
	t.Parallel()

	for _, kind := range []struct {
		name      string
		appLabels map[string]string
		held      bool
	}{
		{name: "ordinary", appLabels: nil, held: false},
		{name: "job run", appLabels: map[string]string{labels.JobID: "backup"}, held: true},
	} {
		for _, laterListing := range []bool{false, true} {
			source := "session listing"
			if laterListing {
				source = "later listing"
			}

			t.Run(kind.name+" from the "+source, func(t *testing.T) {
				t.Parallel()

				// IDs unique to the subtest keep the process-wide warn-once
				// record from hiding a hold's warning.
				prefix := "protects-" + kind.name + "-" + source + "-"
				vpn := skipTestContainer(prefix+"vpn-id", "vpn", nil)
				app := vpnNetworkTestContainer("app", prefix+"app-id", kind.appLabels)
				require.True(t, app.IsRunning())

				log := newTestLogger(t)
				config := updateParams.Params{}
				progress := &state.Progress{}

				vpn.SetStale(true)
				progress.AddScanned(log, vpn, container.ImageID("sha256:new"), config)

				monitored := []*container.Container{vpn}
				all := []*container.Container{vpn}

				var unmonitored, dependents []*container.Container
				if laterListing {
					dependents = []*container.Container{app}
				} else {
					all = append(all, app)
					unmonitored = []*container.Container{app}
				}

				graph, err := sorter.NewDependencyGraph(log, monitored, unmonitored, false)
				require.NoError(t, err)

				client := mockUpdate.NewMockClient(t)
				client.EXPECT().ListDependents(mock.Anything, all).Return(dependents, nil).Once()
				client.EXPECT().VerifyUpdateImage(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
					Return("", nil).Maybe()

				restarts, _, _, err := planRestarts(log, t.Context(), client, config, nil,
					rebuild.NewSession(nil, composeApply.NewClient(dockerConfig.Docker{})), nil, progress,
					graph, all, monitored, nil)
				require.NoError(t, err)

				if kind.held {
					assert.Empty(t, restarts)
					assert.Equal(t, map[string]string{
						"vpn": "a container that depends on it is not recreated: app",
					}, reportErrors(progress.Report(log).Skipped()))

					return
				}

				assert.Equal(t, []*container.Container{vpn, app}, restarts)
				assert.True(t, app.IsRebinding())
				assert.Empty(t, progress.Report(log).Skipped())
			})
		}
	}
}

// TestPlanRestarts_keepsHeldContainers verifies that a container joined by a
// one-off container or a Watchtower container stays out of the restarts with
// its dependents and is reported as skipped with one warning.
func TestPlanRestarts_keepsHeldContainers(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name          string
		sidecarLabels map[string]string
	}{
		{name: "job run", sidecarLabels: map[string]string{labels.JobID: "backup"}},
		{name: "docker compose run", sidecarLabels: map[string]string{composeLabels.ComposeOneOffLabel: "True"}},
		{name: "watchtower", sidecarLabels: map[string]string{labels.Watchtower: "true"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			// Random IDs keep the process-wide warn-once record from hiding the
			// warning when the test runs again in the same process.
			vpn := skipTestContainer(containerfixture.RandomID(), "vpn", nil)
			db := skipTestContainer(containerfixture.RandomID(), "db", nil)
			app := skipTestContainer(containerfixture.RandomID(), "app", map[string]string{labels.DependsOn: "vpn"})
			sidecar := vpnNetworkTestContainer("sidecar", containerfixture.RandomID(), tt.sidecarLabels)

			monitored := []*container.Container{vpn, db, app}
			all := []*container.Container{vpn, db, app, sidecar}

			log, logs := logcapture.NewJSON(zerolog.DebugLevel)
			config := updateParams.Params{}
			progress := &state.Progress{}

			for _, c := range []*container.Container{vpn, db} {
				c.SetStale(true)
				progress.AddScanned(log, c, container.ImageID("sha256:new"), config)
			}

			graph, err := sorter.NewDependencyGraph(log, monitored, []*container.Container{sidecar}, false)
			require.NoError(t, err)

			client := mockUpdate.NewMockClient(t)
			client.EXPECT().ListDependents(mock.Anything, mock.Anything).Return(nil, nil).Once()
			client.EXPECT().VerifyUpdateImage(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
				Return("", nil).Maybe()

			restarts, _, _, err := planRestarts(log, t.Context(), client, config, nil,
				rebuild.NewSession(nil, composeApply.NewClient(dockerConfig.Docker{})), nil, progress,
				graph, all, monitored, nil)
			require.NoError(t, err)

			assert.Equal(t, []*container.Container{db}, restarts)
			assert.Equal(t, map[string]string{
				"vpn": "a container that depends on it is not recreated: sidecar",
			}, reportErrors(progress.Report(log).Skipped()))
			assert.Equal(t, []string{logging.DependentNotRecreated}, logcapture.Messages(t, logs.String(), "warn"))
		})
	}
}

// TestPlanRestarts_holdsComposeServices verifies that a Git-monitored Compose
// service joined by a running job run is held without a Compose apply.
func TestPlanRestarts_holdsComposeServices(t *testing.T) {
	t.Parallel()

	// The applier has no expectations, so a Compose apply fails the test.
	applier := mockRebuild.NewMockApplier(t)

	config := updateParams.Params{Git: gitConfig.Defaults{Enable: true}}
	progress := &state.Progress{}
	members, session := staleComposeServices(t, config, progress, applier, composeService{name: "vpn"})

	job := vpnNetworkTestContainer("job", "compose-held-job-id", map[string]string{labels.JobID: "backup"})
	all := append(slices.Clone(members), job)

	log := newTestLogger(t)
	graph, err := sorter.NewDependencyGraph(log, members, []*container.Container{job}, false)
	require.NoError(t, err)

	client := mockUpdate.NewMockClient(t)
	client.EXPECT().ListDependents(mock.Anything, mock.Anything).Return(nil, nil).Once()

	restarts, _, _, err := planRestarts(log, t.Context(), client, config, nil, session, nil, progress,
		graph, all, members, nil)
	require.NoError(t, err)

	assert.Empty(t, restarts)
	assert.Equal(t, map[string]string{
		"vpn": "a container that depends on it is not recreated: job",
	}, reportErrors(progress.Report(log).Skipped()))
}

// TestPlanRestarts_holdsComposeReplicas verifies that a Git-monitored Compose
// service waits without a Compose apply while a running job run joins the
// network of an unmonitored replica.
func TestPlanRestarts_holdsComposeReplicas(t *testing.T) {
	t.Parallel()

	// The mock has no expectations. A Compose apply fails the test.
	mockApply := mockRebuild.NewMockApplier(t)

	config := updateParams.Params{Git: gitConfig.Defaults{Enable: true}}
	progress := &state.Progress{}
	members, session := staleComposeServices(t, config, progress, mockApply, composeService{name: "api"})

	replica := modelfixture.Container(
		containerfixture.WithName("/api-2"),
		containerfixture.WithID("compose-replica-id"),
		containerfixture.WithLabels(map[string]string{
			composeLabels.ComposeProjectLabel: "webstack",
			composeLabels.ComposeServiceLabel: "api",
		}),
	)
	job := modelfixture.Container(
		containerfixture.WithName("/job"),
		containerfixture.WithID("compose-replica-job-id"),
		containerfixture.WithNetworkMode("container:api-2"),
		containerfixture.WithLabels(map[string]string{labels.JobID: "backup"}),
	)
	all := append(slices.Clone(members), replica, job)

	log, logs := logcapture.NewJSON(zerolog.DebugLevel)
	graph, err := sorter.NewDependencyGraph(log, members, []*container.Container{replica, job}, false)
	require.NoError(t, err)

	client := mockUpdate.NewMockClient(t)
	client.EXPECT().ListDependents(mock.Anything, mock.Anything).Return(nil, nil).Once()

	restarts, _, _, err := planRestarts(log, t.Context(), client, config, nil, session, nil, progress,
		graph, all, members, nil)
	require.NoError(t, err)

	assert.Empty(t, restarts)
	assert.Equal(t, map[string]string{
		"api": "a container that depends on another replica of its service is not recreated: job",
	}, reportErrors(progress.Report(log).Skipped()))
	assert.Contains(t, logs.String(), logging.ReplicaNotRecreated)
}

// TestPlanRestarts_neededNotRunning verifies that the plan leaves out a stale
// container that couldn't start again because the container whose network it
// joins is down. The report must name that container. The session inspects a
// container that its listing lacks, since a paused one still accepts others.
func TestPlanRestarts_neededNotRunning(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		// state is the state of vpn on inspection. Nil means that Docker
		// doesn't return it.
		state *dockerContainer.State
		// inspectErr is the error of the inspection.
		inspectErr error
		// wantSkipped reports whether app waits.
		wantSkipped bool
		// wantErr is the error of a session that ends during the inspection.
		wantErr error
	}{
		{name: "paused", state: &dockerContainer.State{Running: true, Paused: true, Status: dockerContainer.StatePaused}},
		{name: "stopped", state: &dockerContainer.State{Status: dockerContainer.StateExited}, wantSkipped: true},
		{name: "removed", inspectErr: cerrdefs.ErrNotFound, wantSkipped: true},
		{name: "not inspected", inspectErr: errors.New("inspect failed"), wantSkipped: true},
		{name: "canceled", inspectErr: context.Canceled, wantErr: context.Canceled},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			config := updateParams.Params{}

			// The ID is unique to the subtest, since the process logs the
			// warning once per container.
			app := vpnNetworkTestContainer("app", "needs-"+tt.name+"-id", nil)
			all := []*container.Container{app}

			var vpn *container.Container
			if tt.state != nil {
				vpn = modelfixture.Container(containerfixture.WithName("/vpn"), containerfixture.WithContainerState(*tt.state))
			}

			log, logs := logcapture.NewJSON(zerolog.DebugLevel)
			graph, err := sorter.NewDependencyGraph(log, all, nil, false)
			require.NoError(t, err)

			client := mockUpdate.NewMockClient(t)
			client.EXPECT().ListDependents(mock.Anything, mock.Anything).Return(nil, nil)
			client.EXPECT().GetContainer(mock.Anything, container.ContainerID("vpn")).Return(vpn, tt.inspectErr)
			client.EXPECT().VerifyUpdateImage(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
				Return("", nil).Maybe()

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			if tt.wantErr != nil {
				cancel()
			}

			// The second session finds the same problem again.
			for range 2 {
				progress := &state.Progress{}

				app.SetStale(true)
				progress.AddScanned(log, app, container.ImageID("sha256:new"), config)

				restarts, _, _, err := planRestarts(log, ctx, client, config, nil,
					rebuild.NewSession(nil, composeApply.NewClient(dockerConfig.Docker{})), nil, progress,
					graph, all, all, nil)
				require.ErrorIs(t, err, tt.wantErr)

				switch {
				case tt.wantErr != nil:
				case tt.wantSkipped:
					assert.Empty(t, restarts)
					assert.Equal(t, map[string]string{"app": "a container that it needs is not running: vpn"},
						reportErrors(progress.Report(log).Skipped()))
				default:
					assert.Equal(t, all, restarts)
					assert.Empty(t, progress.Report(log).Skipped())
				}
			}

			if tt.wantSkipped {
				assert.Equal(t, 2, strings.Count(logs.String(), logging.NeededNotRunning))
				assert.Equal(t, 1, strings.Count(logs.String(), `"level":"warn"`), "only the first session warns")
			}
		})
	}
}

// TestInspectNeeded_references verifies that the session inspects a container
// once when another one refers to it by both its ID and its name.
func TestInspectNeeded_references(t *testing.T) {
	t.Parallel()

	vpn := skipTestContainer("references-vpn-id", "vpn", nil)
	app := modelfixture.Container(containerfixture.WithName("/app"),
		containerfixture.WithNetworkMode("container:references-vpn-id"), containerfixture.WithLinks([]string{"/vpn:/app/vpn"}))

	client := mockUpdate.NewMockClient(t)
	client.EXPECT().GetContainer(mock.Anything, mock.Anything).Return(vpn, nil).Once()

	got, err := inspectNeeded(newTestLogger(t), t.Context(), client, []*container.Container{app})
	require.NoError(t, err)
	assert.Equal(t, []*container.Container{vpn}, got)
}

// TestPlanRestarts_skipsIdleInspections verifies that the session doesn't
// inspect the network container of a stopped container that it won't start.
func TestPlanRestarts_skipsIdleInspections(t *testing.T) {
	t.Parallel()

	log := newTestLogger(t)
	web := skipTestContainer("idle-web-id", "web", nil)
	web.SetStale(true)

	all := []*container.Container{web}
	idle := vpnNetworkTestContainer("idle", "idle-id", nil,
		containerfixture.WithContainerState(dockerContainer.State{Status: dockerContainer.StateExited}))

	graph, err := sorter.NewDependencyGraph(log, all, nil, false)
	require.NoError(t, err)

	// The mock fails the test on a call to GetContainer.
	client := mockUpdate.NewMockClient(t)
	client.EXPECT().ListDependents(mock.Anything, mock.Anything).Return([]*container.Container{idle}, nil).Once()
	client.EXPECT().VerifyUpdateImage(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
		Return("", nil).Maybe()

	restarts, _, _, err := planRestarts(log, t.Context(), client, updateParams.Params{}, nil,
		rebuild.NewSession(nil, composeApply.NewClient(dockerConfig.Docker{})), nil, &state.Progress{}, graph, all, all, nil)
	require.NoError(t, err)
	assert.Equal(t, all, restarts)
}

// TestPlanRestarts_rebindsWaitingContainer verifies that a stopped container
// that waits for one that is down still follows an updated container to its
// replacement, which leaves it stopped. It isn't updated then, since it keeps
// its image.
func TestPlanRestarts_rebindsWaitingContainer(t *testing.T) {
	t.Parallel()

	log := newTestLogger(t)
	config := updateParams.Params{ReviveStopped: true}
	progress := &state.Progress{}
	stopped := containerfixture.WithContainerState(dockerContainer.State{Status: dockerContainer.StateExited})

	vpn := skipTestContainer("waiting-vpn-id", "vpn", nil)
	db := modelfixture.Container(containerfixture.WithName("/db"), containerfixture.WithID("waiting-db-id"), stopped)
	app := vpnNetworkTestContainer("app", "waiting-app-id", nil, containerfixture.WithLinks([]string{"/db:/app/db"}), stopped)

	for _, c := range []*container.Container{vpn, app} {
		c.SetStale(true)
		progress.AddScanned(log, c, container.ImageID("sha256:new"), config)
	}

	all := []*container.Container{vpn, db, app}
	graph, err := sorter.NewDependencyGraph(log, all, nil, false)
	require.NoError(t, err)

	client := newMockClient(t)

	restarts, _, _, err := planRestarts(log, t.Context(), client, config, nil,
		rebuild.NewSession(nil, composeApply.NewClient(dockerConfig.Docker{})), nil, progress, graph, all, all, nil)
	require.NoError(t, err)

	assert.Equal(t, []*container.Container{vpn, app}, restarts)
	assert.True(t, app.IsRebinding())
	assert.False(t, app.IsStale(), "the restart phase would report a stale container as updated")
	assert.Equal(t, map[string]string{"app": "a container that it needs is not running: db"},
		reportErrors(progress.Report(log).Skipped()))
}

// TestPlanRestarts_waitsAfterFailedApply verifies that a stopped container
// waits when the Compose apply fails that would have started the container whose
// network it joins. It doesn't wait when the apply started that container before
// it failed.
func TestPlanRestarts_waitsAfterFailedApply(t *testing.T) {
	t.Parallel()

	applyErr := errors.New("apply failed")

	for _, tt := range []struct {
		name     string
		applyErr error
		// starts reports the container as started by the apply.
		starts bool
		// uninspected reports that Docker couldn't inspect the started container.
		uninspected bool
	}{
		{name: "applied", starts: true},
		{name: "applied without an inspection", starts: true, uninspected: true},
		{name: "failed before the start", applyErr: applyErr},
		{name: "failed after the start", applyErr: applyErr, starts: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			log := newTestLogger(t)
			config := updateParams.Params{ReviveStopped: true, Git: gitConfig.Defaults{Enable: true}}
			progress := &state.Progress{}

			started := modelfixture.Container(containerfixture.WithName("/vpn"), containerfixture.WithID("new-vpn-id"))

			var created []composeApply.Container
			if tt.starts {
				created = []composeApply.Container{
					{Service: "vpn", Name: "vpn", ID: started.ID(), Running: true, Inspected: started},
				}
			}

			// Compose keeps the container. Its listed data shows it as stopped.
			if tt.uninspected {
				created[0].ID = "vpn-id"
				created[0].Inspected = nil
			}

			applier := mockRebuild.NewMockApplier(t)
			applier.EXPECT().Apply(mock.Anything, mock.Anything).Return(composeApply.Report{Containers: created}, tt.applyErr).Once()

			members, session := staleComposeServices(t, config, progress, applier, composeService{name: "vpn", stopped: true})

			app := vpnNetworkTestContainer("app", "failed-apply-app-id", nil,
				containerfixture.WithContainerState(dockerContainer.State{Status: dockerContainer.StateExited}))
			app.SetStale(true)
			progress.AddScanned(log, app, container.ImageID("sha256:new"), config)

			all := append(slices.Clone(members), app)
			graph, err := sorter.NewDependencyGraph(log, all, nil, false)
			require.NoError(t, err)

			client := newMockClient(t)
			client.EXPECT().GetContainer(mock.Anything, started.ID()).Return(started, nil).Maybe()
			client.EXPECT().GetContainer(mock.Anything, members[0].ID()).Return(started, nil).Maybe()

			restarts, _, _, err := planRestarts(log, t.Context(), client, config, nil, session, nil, progress,
				graph, all, all, nil)
			require.NoError(t, err)

			if tt.starts {
				assert.Contains(t, restarts, app)
				assert.Empty(t, progress.Report(log).Skipped())

				return
			}

			assert.NotContains(t, restarts, app)
			assert.Equal(t, map[string]string{"app": "a container that it needs is not running: vpn"},
				reportErrors(progress.Report(log).Skipped()))
		})
	}
}

// TestPlanRestarts_recoversWithPausedNetwork verifies that a session inspects
// the network container of a container left stopped when the listing lacks it,
// even without an update. A paused one lets the container start again.
func TestPlanRestarts_recoversWithPausedNetwork(t *testing.T) {
	t.Parallel()

	paused := dockerContainer.State{Running: true, Paused: true, Status: dockerContainer.StatePaused}

	for _, tt := range []struct {
		name string
		// state is the state of vpn on inspection.
		state dockerContainer.State
		// stale gives db an update, which app links to. worker depends on app.
		stale bool
		want  []string
	}{
		{name: "paused", state: paused, want: []string{"app"}},
		{name: "paused, with an update of the link target", state: paused, stale: true, want: []string{"db", "app", "worker"}},
		{name: "stopped", state: dockerContainer.State{Status: dockerContainer.StateExited}, want: []string{}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			log := newTestLogger(t)

			db := skipTestContainer("recover-db-id", "db", nil)
			db.SetStale(tt.stale)

			app := vpnNetworkTestContainer("app", "recover-app-id", nil, containerfixture.WithLinks([]string{"/db:/app/db"}),
				containerfixture.WithContainerState(dockerContainer.State{Status: dockerContainer.StateExited}))
			app.SetLeftStopped(true)

			worker := skipTestContainer("recover-worker-id", "worker", map[string]string{labels.DependsOn: "app"})
			all := []*container.Container{db, app, worker}

			graph, err := sorter.NewDependencyGraph(log, all, nil, false)
			require.NoError(t, err)

			client := newMockClient(t)
			client.EXPECT().GetContainer(mock.Anything, container.ContainerID("vpn")).Return(modelfixture.Container(
				containerfixture.WithName("/vpn"), containerfixture.WithID("recover-vpn-id"), containerfixture.WithContainerState(tt.state),
			), nil).Once()

			restarts, _, _, err := planRestarts(log, t.Context(), client, updateParams.Params{}, nil,
				rebuild.NewSession(nil, composeApply.NewClient(dockerConfig.Docker{})), nil, &state.Progress{}, graph, all, all, nil)
			require.NoError(t, err)

			names := make([]string, 0, len(restarts))
			for _, c := range restarts {
				names = append(names, c.Name())
			}

			assert.Equal(t, tt.want, names)
		})
	}
}

// TestPlanRestarts_pausedNetworkReplaced verifies what happens to a running
// container when a Compose apply replaces its paused network container, which
// the listing lacks. The session rebinds the container to a running
// replacement, even if its network mode has the ID of the old one. It leaves
// the container in place when the replacement doesn't run.
func TestPlanRestarts_pausedNetworkReplaced(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name string
		// reference is the name or ID of the paused container in the network mode.
		reference string
		// stale gives the container an update of its own.
		stale bool
		// runs reports whether the replacement runs.
		runs bool
	}{
		{name: "running replacement, stale", reference: "vpn", stale: true, runs: true},
		{name: "running replacement, current", reference: "vpn", runs: true},
		{name: "running replacement of an ID, stale", reference: "paused-vpn-id", stale: true, runs: true},
		{name: "running replacement of an ID, current", reference: "paused-vpn-id", runs: true},
		{name: "stopped replacement, stale", reference: "vpn", stale: true},
		{name: "stopped replacement, current", reference: "vpn"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			log := newTestLogger(t)
			config := updateParams.Params{Git: gitConfig.Defaults{Enable: true}}
			progress := &state.Progress{}

			paused := modelfixture.Container(containerfixture.WithName("/vpn"), containerfixture.WithID("paused-vpn-id"),
				containerfixture.WithContainerState(dockerContainer.State{Running: true, Paused: true, Status: dockerContainer.StatePaused}))

			applier := mockRebuild.NewMockApplier(t)
			applier.EXPECT().Apply(mock.Anything, mock.Anything).Return(composeApply.Report{Containers: []composeApply.Container{
				{Project: "webstack", Service: "api", Name: "/api", ID: "new-api-id", Running: true},
				{Project: "webstack", Service: "vpn", Name: "/vpn", ID: "new-vpn-id", Running: tt.runs},
			}}, errors.New("apply failed")).Once()

			members, session := staleComposeServices(t, config, progress, applier, composeService{name: "api"})

			app := modelfixture.Container(containerfixture.WithName("/app"), containerfixture.WithID("paused-network-app-id"),
				containerfixture.WithNetworkMode("container:"+tt.reference))
			app.SetStale(tt.stale)
			progress.AddScanned(log, app, container.ImageID("sha256:new"), config)

			all := append(slices.Clone(members), app)
			graph, err := sorter.NewDependencyGraph(log, all, nil, false)
			require.NoError(t, err)

			client := newMockClient(t)
			client.EXPECT().GetContainer(mock.Anything, container.ContainerID(tt.reference)).Return(paused, nil).Once()
			client.EXPECT().GetContainer(mock.Anything, mock.Anything).
				RunAndReturn(func(_ context.Context, id container.ContainerID) (*container.Container, error) {
					return skipTestContainer(string(id), strings.TrimSuffix(strings.TrimPrefix(string(id), "new-"), "-id"), nil), nil
				}).Maybe()

			restarts, _, _, err := planRestarts(log, t.Context(), client, config, nil, session, nil, progress, graph, all, all, nil)
			require.NoError(t, err)

			if tt.runs {
				assert.Equal(t, []*container.Container{app}, restarts)
				assert.Equal(t, "vpn", app.NetworkContainer())
				assert.Empty(t, progress.Report(log).Skipped())

				return
			}

			assert.Empty(t, restarts)
			assert.Equal(t, map[string]string{"app": "a container that it needs is not running: " + tt.reference},
				reportErrors(progress.Report(log).Skipped()))
		})
	}
}

// TestPlanRestarts_keepsRunningAfterPartialApply verifies that a running
// container isn't rebound after a Compose apply that replaced its network
// container but didn't start its link target. A rebind would stop the
// container, which couldn't start again. The report doesn't show the replaced
// network container as skipped.
func TestPlanRestarts_keepsRunningAfterPartialApply(t *testing.T) {
	t.Parallel()

	applyErr := errors.New("apply failed")

	for _, tt := range []struct {
		name string
		// stale reports whether the running container has an update of its own.
		stale    bool
		applyErr error
	}{
		{name: "failed apply, stale", stale: true, applyErr: applyErr},
		{name: "failed apply, current", applyErr: applyErr},
		{name: "link target missing from the result, stale", stale: true},
		{name: "link target missing from the result, current"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			log := newTestLogger(t)
			config := updateParams.Params{ReviveStopped: true, Git: gitConfig.Defaults{Enable: true}}
			progress := &state.Progress{}

			replaced := modelfixture.Container(containerfixture.WithName("/vpn"), containerfixture.WithID("new-vpn-id"))
			applier := mockRebuild.NewMockApplier(t)
			applier.EXPECT().Apply(mock.Anything, mock.Anything).Return(composeApply.Report{Containers: []composeApply.Container{
				{Service: "vpn", Name: "vpn", ID: replaced.ID(), Running: true, Inspected: replaced},
			}}, tt.applyErr).Once()

			members, session := staleComposeServices(t, config, progress, applier,
				composeService{name: "vpn"}, composeService{name: "db", stopped: true})

			app := vpnNetworkTestContainer("app", "partial-apply-app-id", nil, containerfixture.WithLinks([]string{"/db:/app/db"}))
			app.SetStale(tt.stale)
			progress.AddScanned(log, app, container.ImageID("sha256:new"), config)

			all := append(slices.Clone(members), app)
			graph, err := sorter.NewDependencyGraph(log, all, nil, false)
			require.NoError(t, err)

			client := newMockClient(t)
			client.EXPECT().GetContainer(mock.Anything, replaced.ID()).Return(replaced, nil).Maybe()

			restarts, _, _, err := planRestarts(log, t.Context(), client, config, nil, session, nil, progress, graph, all, all, nil)
			require.NoError(t, err)

			assert.NotContains(t, restarts, app)
			assert.Equal(t, map[string]string{"app": "a container that it needs is not running: db"},
				reportErrors(progress.Report(log).Skipped()))
		})
	}
}

// TestPlanRestarts_waitsForRemovedReplica verifies that a running container with
// an update stays in place after a Compose apply removed the unmonitored replica
// whose network it joins. The container couldn't start again without the
// replica.
func TestPlanRestarts_waitsForRemovedReplica(t *testing.T) {
	t.Parallel()

	log := newTestLogger(t)
	config := updateParams.Params{Git: gitConfig.Defaults{Enable: true}}
	progress := &state.Progress{}

	replaced := modelfixture.Container(containerfixture.WithName("/api"), containerfixture.WithID("new-api-id"))
	applier := mockRebuild.NewMockApplier(t)
	applier.EXPECT().Apply(mock.Anything, mock.Anything).Return(composeApply.Report{Project: "webstack", Services: []string{"api"}, Containers: []composeApply.Container{
		{Project: "webstack", Service: "api", Name: "api", ID: replaced.ID(), Running: true, Inspected: replaced},
	}}, nil).Once()

	members, session := staleComposeServices(t, config, progress, applier, composeService{name: "api"})

	replica := modelfixture.Container(
		containerfixture.WithName("/vpn"),
		containerfixture.WithID("removed-replica-id"),
		containerfixture.WithLabels(map[string]string{
			composeLabels.ComposeProjectLabel: "webstack",
			composeLabels.ComposeServiceLabel: "api",
		}),
	)

	app := vpnNetworkTestContainer("app", "removed-replica-app-id", nil)
	app.SetStale(true)
	progress.AddScanned(log, app, container.ImageID("sha256:new"), config)

	monitored := append(slices.Clone(members), app)
	graph, err := sorter.NewDependencyGraph(log, monitored, []*container.Container{replica}, false)
	require.NoError(t, err)

	client := newMockClient(t)
	client.EXPECT().GetContainer(mock.Anything, replaced.ID()).Return(replaced, nil).Maybe()

	restarts, _, _, err := planRestarts(log, t.Context(), client, config, nil, session, nil, progress,
		graph, append(slices.Clone(monitored), replica), monitored, nil)
	require.NoError(t, err)

	assert.Empty(t, restarts)
	assert.Equal(t, map[string]string{"app": "a container that it needs is not running: vpn"},
		reportErrors(progress.Report(log).Skipped()))
}

// TestPlanRestarts_composeServiceWaits verifies that the report lists a Compose
// service that the apply left alone as skipped, with the container it needs. A
// container that joins the service's network keeps running, since the service
// isn't recreated. The service keeps its old version even though its current
// container doesn't need the missing one yet.
func TestPlanRestarts_composeServiceWaits(t *testing.T) {
	t.Parallel()

	log := newTestLogger(t)
	config := updateParams.Params{Git: gitConfig.Defaults{Enable: true}}
	progress := &state.Progress{}

	applier := mockRebuild.NewMockApplier(t)
	applier.EXPECT().Apply(mock.Anything, mock.Anything).
		Return(composeApply.Report{Project: "webstack", Waiting: map[string]string{"api": "vpn"}}, nil).Once()

	members, session := staleComposeServices(t, config, progress, applier, composeService{name: "api"})
	members[0].ContainerInfo().HostConfig.IpcMode = "private"

	app := modelfixture.Container(
		containerfixture.WithName("/app"),
		containerfixture.WithID("compose-service-waits-app-id"),
		containerfixture.WithNetworkMode("container:api"),
	)

	all := append(slices.Clone(members), app)
	graph, err := sorter.NewDependencyGraph(log, all, nil, false)
	require.NoError(t, err)

	restarts, applied, _, err := planRestarts(log, t.Context(), newMockClient(t), config, nil, session, nil, progress, graph, all, all, nil)
	require.NoError(t, err)

	assert.Empty(t, restarts)
	assert.Empty(t, applied)
	assert.False(t, members[0].IsStale(), "nothing applies the update later in the session")
	assert.Equal(t, map[string]string{"api": "a container that it needs is not running: vpn"},
		reportErrors(progress.Report(log).Skipped()))
}

// TestPlanRestarts_composeServiceWaitsForRebind verifies what happens to a
// Compose service that waits for the container db while its container joins the
// network of a replaced one. It follows the replacement without its update, since
// it would lose its network otherwise. If its container needs db too, it stays in
// place and keeps a container that Watchtower would replace in place.
func TestPlanRestarts_composeServiceWaitsForRebind(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name string
		// composeVPN makes Compose replace vpn. Otherwise, vpn has an update
		// that Watchtower applies.
		composeVPN bool
		// links are the legacy links of the waiting container.
		links []string
		want  []string
	}{
		{name: "Compose replaced the network container", composeVPN: true, want: []string{"api"}},
		{name: "Watchtower replaces the network container", want: []string{"vpn", "api"}},
		{name: "container needs the missing one too", links: []string{"/db:/api/db"}, want: []string{}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			log := newTestLogger(t)
			config := updateParams.Params{Git: gitConfig.Defaults{Enable: true}}
			progress := &state.Progress{}
			client := newMockClient(t)
			report := composeApply.Report{Project: "webstack", Waiting: map[string]string{"api": "db"}}
			services := []composeService{{name: "api", networkMode: "container:vpn"}}

			if tt.composeVPN {
				replaced := modelfixture.Container(containerfixture.WithName("/vpn"), containerfixture.WithID("new-vpn-id"))
				report.Services = []string{"vpn"}
				report.Containers = []composeApply.Container{
					{Project: "webstack", Service: "vpn", Name: "vpn", ID: replaced.ID(), Running: true, Inspected: replaced},
				}

				services = append(services, composeService{name: "vpn"})

				client.EXPECT().GetContainer(mock.Anything, replaced.ID()).Return(replaced, nil).Maybe()
			}

			applier := mockRebuild.NewMockApplier(t)
			applier.EXPECT().Apply(mock.Anything, mock.Anything).Return(report, nil).Once()

			all, session := staleComposeServices(t, config, progress, applier, services...)
			api := all[0]
			api.ContainerInfo().HostConfig.Links = tt.links

			if !tt.composeVPN {
				vpn := modelfixture.Container(containerfixture.WithName("/vpn"), containerfixture.WithID("compose-service-rebind-vpn-id"))
				vpn.SetStale(true)
				progress.AddScanned(log, vpn, container.ImageID("sha256:new"), config)

				all = append(all, vpn)
			}

			if tt.links != nil {
				client.EXPECT().GetContainer(mock.Anything, container.ContainerID("db")).Return(nil, cerrdefs.ErrNotFound).Maybe()
			}

			graph, err := sorter.NewDependencyGraph(log, all, nil, false)
			require.NoError(t, err)

			restarts, _, _, err := planRestarts(log, t.Context(), client, config, nil, session, nil, progress, graph, all, all, nil)
			require.NoError(t, err)

			names := make([]string, 0, len(restarts))
			for _, c := range restarts {
				names = append(names, c.Name())
			}

			assert.Equal(t, tt.want, names)
			assert.Equal(t, tt.links == nil, !api.IsStale(), "a rebind doesn't apply the update")
			assert.Contains(t, reportErrors(progress.Report(log).Skipped()), "api")
		})
	}
}

// TestPlanRestarts_checksAgainAfterApply verifies that a running container with
// an update doesn't wait when a Compose apply starts its stopped link target.
// Its network container then gets an update too. Both stay in place when the
// container's update is a Git build, which the session skipped before the apply.
func TestPlanRestarts_checksAgainAfterApply(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name string
		// git builds the running container from a Git URL.
		git bool
	}{
		{name: "registry update"},
		{name: "Git update", git: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			log := newTestLogger(t)
			config := updateParams.Params{Git: gitConfig.Defaults{Enable: true}}
			progress := &state.Progress{}

			replaced := modelfixture.Container(containerfixture.WithName("/api"), containerfixture.WithID("new-api-id"))
			applier := mockRebuild.NewMockApplier(t)
			applier.EXPECT().Apply(mock.Anything, mock.Anything).Return(composeApply.Report{
				Project:  "webstack",
				Services: []string{"api", "db"},
				Containers: []composeApply.Container{
					{Project: "webstack", Service: "api", Name: "api", ID: replaced.ID(), Running: true, Inspected: replaced},
					{Project: "webstack", Service: "db", Name: "db", ID: "db-id", Running: true},
				},
			}, nil).Once()

			members, session := staleComposeServices(t, config, progress, applier, composeService{name: "api"})

			db := modelfixture.Container(
				containerfixture.WithName("/db"),
				containerfixture.WithID("db-id"),
				containerfixture.WithContainerState(dockerContainer.State{Status: dockerContainer.StateExited}),
				containerfixture.WithLabels(map[string]string{
					composeLabels.ComposeProjectLabel: "webstack",
					composeLabels.ComposeServiceLabel: "db",
				}),
			)

			appLabels := map[string]string{}
			if tt.git {
				// Without a Compose project, Docker builds the image.
				appLabels = maps.Clone(members[0].ContainerInfo().Config.Labels)
				delete(appLabels, labels.ComposeDir)
				delete(appLabels, composeLabels.ComposeProjectLabel)
				delete(appLabels, composeLabels.ComposeServiceLabel)
			}

			app := modelfixture.Container(
				containerfixture.WithName("/app"),
				containerfixture.WithID("checks-again-"+tt.name),
				containerfixture.WithNetworkMode("container:vpn"),
				containerfixture.WithLinks([]string{"/db:/app/db"}),
				containerfixture.WithLabels(appLabels),
			)

			vpn := skipTestContainer("checks-again-vpn-"+tt.name, "vpn", nil)
			vpn.SetStale(true)
			progress.AddScanned(log, vpn, container.ImageID("sha256:new"), config)

			client := newMockClient(t)
			client.EXPECT().GetContainer(mock.Anything, replaced.ID()).Return(replaced, nil).Maybe()
			client.EXPECT().GetContainer(mock.Anything, db.ID()).Return(db, nil).Maybe()

			if tt.git {
				_, err := checkStaleness(log, t.Context(), client, config,
					auth.NewSession(registryConfig.Registry{}, ratelimit.New()), session, progress, []*container.Container{app})
				require.NoError(t, err)
				require.True(t, app.IsStale())
			} else {
				app.SetStale(true)
				progress.AddScanned(log, app, container.ImageID("sha256:new"), config)
			}

			all := append(slices.Clone(members), db, vpn, app)
			graph, err := sorter.NewDependencyGraph(log, all, nil, false)
			require.NoError(t, err)

			restarts, _, _, err := planRestarts(log, t.Context(), client, config, nil, session, nil, progress, graph, all, all, nil)
			require.NoError(t, err)

			if tt.git {
				assert.Empty(t, restarts)
				assert.ElementsMatch(t, []string{"app", "vpn"},
					slices.Collect(maps.Keys(reportErrors(progress.Report(log).Skipped()))))

				return
			}

			assert.Equal(t, []*container.Container{vpn, app}, restarts)
			assert.Empty(t, progress.Report(log).Skipped())
		})
	}
}

// TestPlanRestarts_reconnectsPausedDependent verifies that a paused container,
// which the listing lacks, gets its network back after a Compose apply replaced
// its network container without starting the replacement. The first session
// returns the paused container for the record. A later session finds the
// replacement running and recreates the paused container for it.
func TestPlanRestarts_reconnectsPausedDependent(t *testing.T) {
	t.Parallel()

	log := newTestLogger(t)
	config := updateParams.Params{Git: gitConfig.Defaults{Enable: true}}
	started := time.Date(2026, time.March, 4, 5, 6, 7, 0, time.UTC)

	// paused returns the paused container with a network mode that names
	// reference.
	paused := func(reference string) *container.Container {
		return modelfixture.Container(
			containerfixture.WithName("/app"),
			containerfixture.WithID("paused-dependent-id"),
			containerfixture.WithNetworkMode("container:"+reference),
			containerfixture.WithContainerState(dockerContainer.State{
				Running: true, Paused: true, Status: dockerContainer.StatePaused, StartedAt: started.Format(time.RFC3339Nano),
			}),
		)
	}

	applier := mockRebuild.NewMockApplier(t)
	applier.EXPECT().Apply(mock.Anything, mock.Anything).Return(composeApply.Report{
		Project:    "webstack",
		Services:   []string{"vpn"},
		Containers: []composeApply.Container{{Project: "webstack", Service: "vpn", Name: "vpn", ID: "new-vpn-id"}},
	}, errors.New("apply failed")).Once()

	progress := &state.Progress{}
	members, session := staleComposeServices(t, config, progress, applier, composeService{name: "vpn"})
	graph, err := sorter.NewDependencyGraph(log, members, nil, false)
	require.NoError(t, err)

	app := paused("vpn")
	client := mockUpdate.NewMockClient(t)
	client.EXPECT().ListDependents(mock.Anything, mock.Anything).Return([]*container.Container{app}, nil).Once()

	restarts, applied, listed, err := planRestarts(log, t.Context(), client, config, nil, session, nil, progress,
		graph, members, members, nil)
	require.NoError(t, err)
	assert.Empty(t, restarts)
	assert.Contains(t, listed, app)

	record := &restart.LeftStopped{}
	record.Record(t.Context(), client, config, restarts, applied, listed)

	// Docker stored the network mode with the ID of the removed container.
	later := paused("vpn-id")
	client.EXPECT().GetContainer(mock.Anything, later.ID()).Return(later, nil).Once()
	client.EXPECT().ListDependents(mock.Anything, mock.Anything).Return(nil, nil).Once()

	progress = &state.Progress{}
	members, session = staleComposeServices(t, config, progress, mockRebuild.NewMockApplier(t), composeService{name: "vpn", started: started.Add(time.Hour)})
	members[0].SetStale(false)

	restored, err := record.Restore(t.Context(), client, members)
	require.NoError(t, err)

	graph, err = sorter.NewDependencyGraph(log, members, nil, false)
	require.NoError(t, err)

	restarts, _, _, err = planRestarts(log, t.Context(), client, config, nil, session, restored, progress,
		graph, members, members, nil)
	require.NoError(t, err)
	assert.Equal(t, []*container.Container{later}, restarts)
	assert.Equal(t, "vpn", later.NetworkContainer())
}

// TestPlanRestarts_waitsLeftStopped verifies that the session leaves a container
// left stopped alone when the container whose network it joins is down after a
// Compose apply. Its replacement couldn't start.
func TestPlanRestarts_waitsLeftStopped(t *testing.T) {
	t.Parallel()

	log := newTestLogger(t)
	config := updateParams.Params{Git: gitConfig.Defaults{Enable: true}}
	progress := &state.Progress{}

	applier := mockRebuild.NewMockApplier(t)
	applier.EXPECT().Apply(mock.Anything, mock.Anything).Return(composeApply.Report{Containers: []composeApply.Container{
		{Project: "webstack", Service: "vpn", Name: "vpn", ID: "new-vpn-id", Running: false},
	}}, errors.New("apply failed")).Once()

	members, session := staleComposeServices(t, config, progress, applier, composeService{name: "vpn"})

	app := vpnNetworkTestContainer("app", "waits-left-stopped-app-id", nil,
		containerfixture.WithContainerState(dockerContainer.State{Status: dockerContainer.StateExited}))
	app.SetLeftStopped(true)

	all := append(slices.Clone(members), app)
	graph, err := sorter.NewDependencyGraph(log, all, nil, false)
	require.NoError(t, err)

	restarts, _, _, err := planRestarts(log, t.Context(), newMockClient(t), config, nil, session, nil, progress, graph, all, all, nil)
	require.NoError(t, err)
	assert.Empty(t, restarts)
}

// TestPlanRestarts_checksImagesAfterRebuilds verifies that the image under a
// stale container's tag is checked after the Git rebuilds, which can write
// that tag, and that a container whose image is refused then leaves the
// restarts and is reported as skipped.
func TestPlanRestarts_checksImagesAfterRebuilds(t *testing.T) {
	t.Parallel()

	log := newTestLogger(t)
	config := updateParams.Params{Git: gitConfig.Defaults{Enable: true}}
	progress := &state.Progress{}

	rebuilt := modelfixture.Container(containerfixture.WithName("/web"), containerfixture.WithID("new-web-id"))

	applier := mockRebuild.NewMockApplier(t)
	apply := applier.EXPECT().Apply(mock.Anything, mock.Anything).
		Return(composeApply.Report{Containers: []composeApply.Container{{Service: "web", Name: rebuilt.Name(), ID: rebuilt.ID()}}}, nil).Once()

	members, session := staleComposeServices(t, config, progress, applier, composeService{name: "web"})

	app := skipTestContainer(containerfixture.RandomID(), "app", nil)
	app.SetStale(true)
	progress.AddScanned(log, app, container.ImageID("sha256:new"), config)

	refused := &containerImage.SignatureError{Err: errors.New("the image has no registry digest"), Digest: ""}

	client := mockUpdate.NewMockClient(t)
	client.EXPECT().ListDependents(mock.Anything, mock.Anything).Return(nil, nil).Once()
	client.EXPECT().GetContainer(mock.Anything, rebuilt.ID()).Return(rebuilt, nil).Maybe()
	client.EXPECT().VerifyUpdateImage(mock.Anything, app, mock.Anything, container.ImageID("sha256:new"), mock.Anything).
		Return("", refused).Once().NotBefore(apply)

	monitored := append([]*container.Container{app}, members...)

	graph, err := sorter.NewDependencyGraph(log, monitored, nil, false)
	require.NoError(t, err)

	restarts, _, _, err := planRestarts(log, t.Context(), client, config, nil, session, nil, progress,
		graph, monitored, monitored, nil)
	require.NoError(t, err)

	assert.NotContains(t, restarts, app)
	assert.False(t, app.IsStale())
	assert.Equal(t, refused.Error(), reportErrors(progress.Report(log).Skipped())["app"])
}

// TestPlanRestarts_rebindsComposeCreated verifies that a container a Compose
// apply created during planning is rebound after a container Watchtower
// recreates when it joins that container's network namespace, including one
// that joins another rebound container Compose created. A container that joins
// a container Compose applied already joins its replacement and is left
// alone. The containers Compose applied are left out of the restarts.
func TestPlanRestarts_rebindsComposeCreated(t *testing.T) {
	t.Parallel()

	// created returns a container that Compose created for service, in the
	// network namespace that networkMode names.
	created := func(service, networkMode string) *container.Container {
		return modelfixture.Container(
			containerfixture.WithName("/"+service),
			containerfixture.WithID("new-"+service+"-id"),
			containerfixture.WithNetworkMode(networkMode),
		)
	}

	// plan applies the services through an applier that reports newContainers,
	// which the client returns on inspection, and plans the session's restarts
	// with recreated, a stale container Watchtower recreates itself. Each old
	// container runs in its replacement's network mode, so the test fails if
	// a container Compose replaced counted as a running dependent.
	plan := func(
		t *testing.T,
		recreated *container.Container,
		services []string,
		newContainers ...*container.Container,
	) []*container.Container {
		t.Helper()

		applied := make([]composeApply.Container, 0, len(newContainers))
		old := make([]composeService, 0, len(newContainers))

		client := newMockClient(t)

		for i, c := range newContainers {
			applied = append(applied, composeApply.Container{Service: services[i], Name: c.Name(), ID: c.ID()})
			old = append(old, composeService{name: services[i], networkMode: string(c.ContainerInfo().HostConfig.NetworkMode)})
			client.EXPECT().GetContainer(mock.Anything, c.ID()).Return(c, nil).Once()
		}

		applier := mockRebuild.NewMockApplier(t)
		applier.EXPECT().Apply(mock.Anything, mock.Anything).Return(composeApply.Report{Containers: applied}, nil).Once()

		config := updateParams.Params{Git: gitConfig.Defaults{Enable: true}}
		progress := &state.Progress{}
		members, session := staleComposeServices(t, config, progress, applier, old...)

		recreated.SetStale(true)

		monitored := append([]*container.Container{recreated}, members...)

		log := newTestLogger(t)
		graph, err := sorter.NewDependencyGraph(log, monitored, nil, false)
		require.NoError(t, err)

		restarts, _, _, err := planRestarts(log, t.Context(), client, config, nil, session, nil, progress,
			graph, monitored, monitored, nil)
		require.NoError(t, err)

		return restarts
	}

	t.Run("rebinds a network dependent of a container Watchtower recreates", func(t *testing.T) {
		t.Parallel()

		vpn := skipTestContainer("vpn-id", "vpn", nil)
		app := created("app", "container:vpn")

		restarts := plan(t, vpn, []string{"app"}, app)

		assert.Equal(t, []*container.Container{vpn, app}, restarts)
		assert.True(t, app.IsRebinding())
	})

	t.Run("rebinds a network dependent of a rebound container Compose created", func(t *testing.T) {
		t.Parallel()

		vpn := skipTestContainer("vpn-id", "vpn", nil)
		app := created("app", "container:vpn")
		worker := created("worker", "container:app")

		restarts := plan(t, vpn, []string{"app", "worker"}, app, worker)

		assert.Equal(t, []*container.Container{vpn, app, worker}, restarts)
		assert.True(t, worker.IsRebinding())
	})

	t.Run("leaves a network dependent of an applied container alone", func(t *testing.T) {
		t.Parallel()

		db := skipTestContainer("db-id", "db", nil)
		vpn := created("vpn", "")
		app := created("app", "container:vpn")

		restarts := plan(t, db, []string{"vpn", "app"}, vpn, app)

		assert.Equal(t, []*container.Container{db}, restarts)
		assert.False(t, app.IsRebinding())
	})
}

// TestPlanRestarts_rebindsComposeKept verifies that the session recreates a
// container that a Compose apply kept when it joins the network namespace of a
// container that Watchtower recreates. The report still lists it as updated.
func TestPlanRestarts_rebindsComposeKept(t *testing.T) {
	t.Parallel()

	var app *container.Container

	applier := mockRebuild.NewMockApplier(t)
	applier.EXPECT().Apply(mock.Anything, mock.Anything).
		RunAndReturn(func(context.Context, composeApply.Request) (composeApply.Report, error) {
			return composeApply.Report{Containers: []composeApply.Container{{Service: "app", Name: app.Name(), ID: app.ID(), ImageID: app.ImageID()}}}, nil
		}).Once()

	config := updateParams.Params{Git: gitConfig.Defaults{Enable: true}}
	progress := &state.Progress{}
	members, session := staleComposeServices(t, config, progress, applier, composeService{name: "app", networkMode: "container:vpn"})
	app = members[0]

	vpn := skipTestContainer("vpn-id", "vpn", nil)
	vpn.SetStale(true)

	restarts := planTestRestarts(t, session, config, progress, []*container.Container{vpn, app}, nil)
	assert.Equal(t, []*container.Container{vpn, app}, restarts)
	assert.False(t, app.IsStale())

	updated := progress.Report(newTestLogger(t)).Updated()
	require.Len(t, updated, 1)
	assert.Equal(t, app.ID(), updated[0].ID())
}

// TestPlanRestarts_rebindsComposeStarted verifies that the session inspects a
// kept container again after a Compose apply started it. The restart phase
// would leave the replacement stopped if it used the scan's state. When the
// inspection fails, the container stays as it is and the container whose
// network it joins isn't recreated. The session doesn't inspect a container
// that also ran at the scan. The planner returns the container as applied in
// every case.
func TestPlanRestarts_rebindsComposeStarted(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		// stopped is true when the container didn't run at the scan. Otherwise
		// the apply restarted it.
		stopped bool
		// unlisted leaves the container out of the scan, as without the
		// include-stopped configuration option.
		unlisted   bool
		inspectErr error
	}{
		{name: "started", stopped: true},
		{name: "started, inspection fails", stopped: true, inspectErr: errors.New("daemon unavailable")},
		{name: "started outside the scan", stopped: true, unlisted: true},
		{name: "started outside the scan, inspection fails", stopped: true, unlisted: true, inspectErr: errors.New("daemon unavailable")},
		{name: "restarted"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			started := startedTestContainer("app", time.Now(), containerfixture.WithNetworkMode("container:vpn"))

			applier := mockRebuild.NewMockApplier(t)
			applier.EXPECT().Apply(mock.Anything, mock.Anything).
				Return(composeApply.Report{Containers: []composeApply.Container{
					{Service: "web", Name: "/web", ID: "web-id"},
					{Service: "app", Name: "/app", ID: "app-id", Inspected: started, Running: true},
				}}, nil).Once()

			config := updateParams.Params{Git: gitConfig.Defaults{Enable: true}}
			progress := &state.Progress{}
			members, session := staleComposeServices(t, config, progress, applier, composeService{name: "web"},
				composeService{name: "app", networkMode: "container:vpn", stopped: tt.stopped})
			app := members[1]

			var dependents []*container.Container

			if tt.unlisted {
				app.SetStale(false)

				members, dependents = members[:1], []*container.Container{app}
			}

			vpn := skipTestContainer("vpn-id", "vpn", nil)
			vpn.SetStale(true)

			client := mockUpdate.NewMockClient(t)
			client.EXPECT().ListDependents(mock.Anything, mock.Anything).Return(dependents, nil).Once()

			want := app

			if tt.stopped {
				want = started

				client.EXPECT().GetContainer(mock.Anything, started.ID()).Return(started, tt.inspectErr).Once()
			}

			monitored := append([]*container.Container{vpn}, members...)

			log := newTestLogger(t)
			graph, err := sorter.NewDependencyGraph(log, monitored, nil, false)
			require.NoError(t, err)

			restarts, applied, _, err := planRestarts(log, t.Context(), client, config, nil, session, nil, progress,
				graph, monitored, monitored, nil)
			require.NoError(t, err)
			assert.Equal(t, []*container.Container{app}, applied)

			if tt.inspectErr != nil {
				assert.Empty(t, restarts)

				return
			}

			require.Len(t, restarts, 2)
			assert.Same(t, vpn, restarts[0])
			assert.Same(t, want, restarts[1])
			assert.True(t, want.RestartsForAnother())
		})
	}
}

// TestPlanRestarts_holdsForUninspectedReplacement verifies when a running
// replacement that Compose created and that Docker can't inspect anymore keeps
// the vpn container in place. The replacement would otherwise stay on the
// network of a removed container. The session relies on the network mode that the
// apply saw, whatever the commit changed. If the apply couldn't inspect the
// replacement either, it may use the network of vpn.
func TestPlanRestarts_holdsForUninspectedReplacement(t *testing.T) {
	t.Parallel()

	const (
		dependent = "a container that depends on it is not recreated: app"
		unknown   = "a container that may depend on it could not be inspected: app"
	)

	newID := containerfixture.WithID("new-app-id")
	joinsVPN := startedTestContainer("app", time.Now(), newID, containerfixture.WithNetworkMode("container:vpn-id"))
	ownNetwork := startedTestContainer("app", time.Now(), newID)

	tests := []struct {
		name string
		// networkMode is the network mode of the replaced container.
		networkMode string
		// reported is the replacement, whose ID is new-app-id.
		reported composeApply.Container
		// want is why vpn stays in place. Empty means that it is recreated.
		want string
	}{
		{
			name:        "joins the network of vpn like the container it replaced",
			networkMode: "container:vpn",
			reported:    composeApply.Container{Name: "/app", Inspected: joinsVPN, Running: true},
			want:        dependent,
		},
		{
			name:     "joins the network of vpn since this commit",
			reported: composeApply.Container{Name: "/app", Inspected: joinsVPN, Running: true},
			want:     dependent,
		},
		{
			name:        "has its own network since this commit",
			networkMode: "container:vpn",
			reported:    composeApply.Container{Name: "/app", Inspected: ownNetwork, Running: true},
		},
		{
			name:        "has another name since this commit",
			networkMode: "container:vpn",
			reported:    composeApply.Container{Name: "/renamed", Inspected: joinsVPN, Running: true},
			want:        dependent,
		},
		{
			name:     "never inspected",
			reported: composeApply.Container{Name: "/app", Running: true},
			want:     unknown,
		},
		{
			name:        "doesn't run",
			networkMode: "container:vpn",
			reported:    composeApply.Container{Name: "/app"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			tt.reported.Service, tt.reported.ID = "app", "new-app-id"

			applier := mockRebuild.NewMockApplier(t)
			applier.EXPECT().Apply(mock.Anything, mock.Anything).Return(composeApply.Report{Containers: []composeApply.Container{tt.reported}}, nil).Once()

			config := updateParams.Params{Git: gitConfig.Defaults{Enable: true}}
			progress := &state.Progress{}
			members, session := staleComposeServices(t, config, progress, applier,
				composeService{name: "app", networkMode: tt.networkMode})

			log := newTestLogger(t)

			vpn := skipTestContainer("vpn-id", "vpn", nil)
			vpn.SetStale(true)
			progress.AddScanned(log, vpn, "sha256:new", config)

			client := newMockClient(t)
			client.EXPECT().GetContainer(mock.Anything, container.ContainerID("new-app-id")).
				Return(nil, errors.New("daemon unavailable")).Once()

			monitored := append([]*container.Container{vpn}, members...)

			graph, err := sorter.NewDependencyGraph(log, monitored, nil, false)
			require.NoError(t, err)

			restarts, _, _, err := planRestarts(log, t.Context(), client, config, nil, session, nil, progress,
				graph, monitored, monitored, nil)
			require.NoError(t, err)

			if tt.want == "" {
				assert.Equal(t, []*container.Container{vpn}, restarts)

				return
			}

			assert.Empty(t, restarts)
			assert.Equal(t, tt.want, reportErrors(progress.Report(log).Skipped())["vpn"])
		})
	}
}

// TestPlanRestarts_finishesEarlierRebind verifies that a session rebinds the
// app container when an earlier one started the vpn container again through
// Compose and ended before it rebound app. The Compose project has nothing new
// to apply. A stopped container in the network of app follows it. The session
// lists the containers outside its listing before it plans that rebind.
func TestPlanRestarts_finishesEarlierRebind(t *testing.T) {
	t.Parallel()

	started := time.Date(2026, time.March, 4, 5, 6, 7, 0, time.UTC)
	unavailable := errors.New("daemon unavailable")

	for _, tt := range []struct {
		name string
		// appStarted is when app last started. The vpn container started at
		// the time in started.
		appStarted time.Time
		// listErr is the error of listing the other containers. That listing
		// doesn't happen when listed is false.
		listErr error
		listed  bool
		// ipcMode is the IPC mode of the reader container.
		ipcMode string
		want    []string
	}{
		{name: "app lost the network", appStarted: started.Add(-time.Hour), listed: true, want: []string{"app", "backup"}},
		{name: "app has the network", appStarted: started.Add(time.Hour)},
		{
			name:       "app lost the network while reader uses its IPC namespace",
			appStarted: started.Add(-time.Hour), listed: true, ipcMode: "container:app-id",
		},
		{name: "listing fails", appStarted: started.Add(-time.Hour), listed: true, listErr: unavailable},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			// Any apply fails the test.
			config := updateParams.Params{Git: gitConfig.Defaults{Enable: true}}
			progress := &state.Progress{}
			members, session := staleComposeServices(t, config, progress, mockRebuild.NewMockApplier(t), composeService{name: "web"})
			members[0].SetStale(false)

			vpn := startedTestContainer("vpn", started,
				containerfixture.WithLabels(map[string]string{composeLabels.ComposeProjectLabel: "webstack"}))
			app := startedTestContainer("app", tt.appStarted, containerfixture.WithNetworkMode("container:vpn-id"))
			backup := modelfixture.Container(
				containerfixture.WithName("/backup"),
				containerfixture.WithID("backup-id"),
				containerfixture.WithNetworkMode("container:app-id"),
				containerfixture.WithContainerState(dockerContainer.State{Status: dockerContainer.StateExited}),
			)

			client := mockUpdate.NewMockClient(t)
			if tt.listed {
				client.EXPECT().ListDependents(mock.Anything, mock.Anything).
					Return([]*container.Container{backup}, tt.listErr).Once()
			}

			reader := startedTestContainer("reader", tt.appStarted, containerfixture.WithIPC(tt.ipcMode, 0))
			unmonitored := []*container.Container{vpn, app, reader}

			log := newTestLogger(t)
			graph, err := sorter.NewDependencyGraph(log, members, unmonitored, false)
			require.NoError(t, err)

			restarts, applied, _, err := planRestarts(log, t.Context(), client, config, nil, session, nil, progress,
				graph, slices.Concat(members, unmonitored), members, nil)
			require.ErrorIs(t, err, tt.listErr)

			got := make([]string, 0, len(restarts))
			for _, c := range restarts {
				got = append(got, c.Name())
			}

			assert.ElementsMatch(t, tt.want, got)

			if tt.listed && tt.listErr == nil {
				assert.Equal(t, []*container.Container{vpn}, applied)
			} else {
				assert.Empty(t, applied)
			}
		})
	}
}

// TestPlanRestarts_rebindsToRestartedDependency verifies that the session
// rebinds a container to a dependency that a Compose apply restarted. The
// dependency itself is recreated only for an update of its own. Such an update
// removes the dependency. Without it, the container stays while another one uses
// its IPC namespace.
func TestPlanRestarts_rebindsToRestartedDependency(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name  string
		stale bool
		// ipcMode is the IPC mode of the reader container.
		ipcMode string
		want    []string
	}{
		{name: "up-to-date dependency", want: []string{"app"}},
		{name: "stale dependency", stale: true, want: []string{"vpn", "app"}},
		{name: "up-to-date dependency and IPC namespace in use", ipcMode: "container:app-id", want: []string{}},
		{name: "stale dependency and IPC namespace in use", stale: true, ipcMode: "container:app-id", want: []string{"vpn", "app"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			applier := mockRebuild.NewMockApplier(t)
			applier.EXPECT().Apply(mock.Anything, mock.Anything).
				Return(composeApply.Report{Containers: []composeApply.Container{
					{Service: "web", Name: "/web", ID: "web-id"},
					{Service: "vpn", Name: "/vpn", ID: "vpn-id", Inspected: startedTestContainer("vpn", time.Now()), Running: true},
				}}, nil).Once()

			config := updateParams.Params{Git: gitConfig.Defaults{Enable: true}}
			progress := &state.Progress{}
			members, session := staleComposeServices(t, config, progress, applier, composeService{name: "web"})

			vpn := skipTestContainer("vpn-id", "vpn", nil)
			vpn.SetStale(tt.stale)

			monitored := append([]*container.Container{vpn}, members...)
			app := vpnNetworkTestContainer("app", "app-id", nil)
			reader := startedTestContainer("reader", time.Now(), containerfixture.WithIPC(tt.ipcMode, 0))
			unmonitored := []*container.Container{app, reader}

			log := newTestLogger(t)
			graph, err := sorter.NewDependencyGraph(log, monitored, unmonitored, false)
			require.NoError(t, err)

			restarts, _, _, err := planRestarts(log, t.Context(), newMockClient(t), config, nil, session, nil, progress,
				graph, slices.Concat(monitored, unmonitored), monitored, nil)
			require.NoError(t, err)

			got := make([]string, 0, len(restarts))
			for _, c := range restarts {
				got = append(got, c.Name())
			}

			assert.Equal(t, tt.want, got)
			assert.Equal(t, slices.Contains(tt.want, "app"), app.IsRebinding())
		})
	}
}

// TestPlanRestarts_restartedByCompose verifies when the session recreates a
// container that a Compose apply restarted. The relay container is rebound
// when it joins the network of the vpn container, which has an update. A
// container linked to the relay container then follows it. A monitor-only
// container that only depends on the vpn container stays as it is.
func TestPlanRestarts_restartedByCompose(t *testing.T) {
	t.Parallel()

	monitorOnly := map[string]string{labels.MonitorOnly: "true", labels.DependsOn: "vpn"}

	tests := []struct {
		name  string
		relay *container.Container
		// monitored is true when the session monitors the relay container.
		monitored bool
		want      []string
	}{
		{
			name:  "joins the network of the updated container",
			relay: vpnNetworkTestContainer("relay", "relay-id", nil),
			want:  []string{"vpn", "relay", "app"},
		},
		{
			name:      "joins the network of the updated container, monitor-only",
			relay:     vpnNetworkTestContainer("relay", "relay-id", monitorOnly),
			monitored: true,
			want:      []string{"vpn", "relay", "app"},
		},
		{
			name:      "depends on the updated container, monitor-only",
			relay:     skipTestContainer("relay-id", "relay", monitorOnly),
			monitored: true,
			want:      []string{"vpn", "app"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			applier := mockRebuild.NewMockApplier(t)
			applier.EXPECT().Apply(mock.Anything, mock.Anything).
				Return(composeApply.Report{Containers: []composeApply.Container{
					{Service: "web", Name: "/web", ID: "web-id"},
					{Service: "relay", Name: "/relay", ID: "relay-id", Inspected: startedTestContainer("relay", time.Now().Add(time.Hour)), Running: true},
				}}, nil).Once()

			config := updateParams.Params{Git: gitConfig.Defaults{Enable: true}}
			progress := &state.Progress{}
			members, session := staleComposeServices(t, config, progress, applier, composeService{name: "web"})

			vpn := skipTestContainer("vpn-id", "vpn", nil)
			vpn.SetStale(true)

			app := modelfixture.Container(
				containerfixture.WithName("/app"),
				containerfixture.WithID("app-id"),
				containerfixture.WithLinks([]string{"/relay:/app/relay"}),
			)

			monitored := append([]*container.Container{vpn}, members...)
			unmonitored := []*container.Container{app}

			if tt.monitored {
				monitored = append(monitored, tt.relay)
			} else {
				unmonitored = append(unmonitored, tt.relay)
			}

			log := newTestLogger(t)
			graph, err := sorter.NewDependencyGraph(log, monitored, unmonitored, false)
			require.NoError(t, err)

			restarts, _, _, err := planRestarts(log, t.Context(), newMockClient(t), config, nil, session, nil, progress,
				graph, slices.Concat(monitored, unmonitored), monitored, nil)
			require.NoError(t, err)

			names := make([]string, 0, len(restarts))
			for _, c := range restarts {
				names = append(names, c.Name())
			}

			assert.Equal(t, tt.want, names)
		})
	}
}

// TestPlanRestarts_keepsComposeServicesRunning verifies which containers a
// Compose apply must not restart. The job run uses the network of relay and
// can't be rebound. That holds relay and with it the stale api container that
// relay depends on. The held api container keeps running in the network of vpn.
func TestPlanRestarts_keepsComposeServicesRunning(t *testing.T) {
	t.Parallel()

	var got composeApply.Request

	applier := mockRebuild.NewMockApplier(t)
	applier.EXPECT().Apply(mock.Anything, mock.Anything).
		RunAndReturn(func(_ context.Context, req composeApply.Request) (composeApply.Report, error) {
			got = req

			return composeApply.Report{Containers: []composeApply.Container{{Service: "web", Name: "/web", ID: "web-id"}}}, nil
		}).Once()

	config := updateParams.Params{Git: gitConfig.Defaults{Enable: true}}
	progress := &state.Progress{}
	members, session := staleComposeServices(t, config, progress, applier, composeService{name: "web"})

	vpn := skipTestContainer("vpn-id", "vpn", nil)
	api := vpnNetworkTestContainer("api", "api-id", nil)
	relay := skipTestContainer("relay-id", "relay", map[string]string{labels.DependsOn: "api"})
	job := modelfixture.Container(
		containerfixture.WithName("/job"),
		containerfixture.WithID("job-id"),
		containerfixture.WithNetworkMode("container:relay"),
		containerfixture.WithLabels(map[string]string{labels.JobID: "backup"}),
	)

	api.SetStale(true)
	relay.SetStale(true)

	monitored := append([]*container.Container{vpn, api, relay}, members...)

	log := newTestLogger(t)
	graph, err := sorter.NewDependencyGraph(log, monitored, []*container.Container{job}, false)
	require.NoError(t, err)

	restarts, _, _, err := planRestarts(log, t.Context(), newMockClient(t), config, nil, session, nil, progress,
		graph, append(slices.Clone(monitored), job), monitored, nil)
	require.NoError(t, err)

	assert.Empty(t, restarts)
	assert.Equal(t, map[container.ContainerID]struct{}{"relay-id": {}, "vpn-id": {}}, got.KeepRunning)
	assert.ElementsMatch(t, append(slices.Clone(monitored), job), got.Listed)
}

// TestPlanRestarts_rebindsToComposeReplacements verifies that the session
// rebinds a container in the network namespace of a Compose-applied container
// to its replacement after a failed apply that replaced it. An apply that
// succeeded counts as replacing it too when the listing after it failed.
// The replaced container stays out of the restarts. The session leaves the
// other container alone when a failed apply reports the applied container
// under its old ID, under its replacement's temporary name, or not at all,
// since no replacement it could join is running then. A replacement that the
// failed apply didn't start doesn't cause a rebind either. The session also
// leaves the other container alone when a successful apply kept the applied
// container, unless the apply started or restarted that container and so gave
// it a new network namespace. While a third container uses the IPC namespace of
// the other one, a replacement still causes the rebind but a restart doesn't.
func TestPlanRestarts_rebindsToComposeReplacements(t *testing.T) {
	t.Parallel()

	upFailed := errors.New("compose up: port is already allocated")
	started := time.Date(2026, time.March, 4, 5, 6, 7, 0, time.UTC)

	tests := []struct {
		name string
		// applied holds the containers the apply reports for the stale service.
		applied []composeApply.Container
		// services are the services in the apply report.
		services []string
		err      error
		// stopped is true when the stale container didn't run at the scan.
		stopped bool
		// ipcMode is the IPC mode of the reader container.
		ipcMode     string
		wantRebound bool
	}{
		{
			name:        "an apply that failed after replacing it",
			applied:     []composeApply.Container{{Service: "vpn", Name: "/vpn", ID: "new-vpn-id", Running: true}},
			err:         upFailed,
			wantRebound: true,
		},
		{
			name:        "a failed apply that replaced it while the IPC namespace is in use",
			applied:     []composeApply.Container{{Service: "vpn", Name: "/vpn", ID: "new-vpn-id", Running: true}},
			err:         upFailed,
			ipcMode:     "container:app-id",
			wantRebound: true,
		},
		{
			name:        "an apply that ran out of its own time after replacing it",
			applied:     []composeApply.Container{{Service: "vpn", Name: "/vpn", ID: "new-vpn-id", Running: true}},
			err:         fmt.Errorf("compose up: %w", context.DeadlineExceeded),
			wantRebound: true,
		},
		{
			name:    "a failed apply that replaced it but didn't start the replacement",
			applied: []composeApply.Container{{Service: "vpn", Name: "/vpn", ID: "new-vpn-id"}},
			err:     upFailed,
		},
		{
			// Compose creates a replacement under a temporary name and starts
			// it after renaming it.
			name:    "a failed apply that left its replacement unrenamed",
			applied: []composeApply.Container{{Service: "vpn", Name: "/vpn-id_vpn", ID: "new-vpn-id"}},
			err:     upFailed,
		},
		{
			name:        "an apply without a listing",
			wantRebound: true,
		},
		{
			name:     "an apply that left its service without a container",
			services: []string{"vpn"},
		},
		{
			name:    "an apply that kept it",
			applied: []composeApply.Container{{Service: "vpn", Name: "/vpn", ID: "vpn-id", Inspected: startedTestContainer("vpn", started), Running: true}},
		},
		{
			name: "an apply that restarted it",
			applied: []composeApply.Container{{
				Service: "vpn", Name: "/vpn", ID: "vpn-id", Inspected: startedTestContainer("vpn", started.Add(time.Hour)), Running: true,
			}},
			wantRebound: true,
		},
		{
			name: "an apply that restarted it while the IPC namespace is in use",
			applied: []composeApply.Container{{
				Service: "vpn", Name: "/vpn", ID: "vpn-id", Inspected: startedTestContainer("vpn", started.Add(time.Hour)), Running: true,
			}},
			ipcMode: "container:app-id",
		},
		{
			name:        "an apply that doesn't know when it started",
			applied:     []composeApply.Container{{Service: "vpn", Name: "/vpn", ID: "vpn-id", Running: true}},
			wantRebound: true,
		},
		{
			name: "an apply that started it again",
			applied: []composeApply.Container{{
				Service: "vpn", Name: "/vpn", ID: "vpn-id", Inspected: startedTestContainer("vpn", started.Add(time.Hour)), Running: true,
			}},
			stopped:     true,
			wantRebound: true,
		},
		{
			name: "a failed apply that started it again",
			applied: []composeApply.Container{{
				Service: "vpn", Name: "/vpn", ID: "vpn-id", Inspected: startedTestContainer("vpn", started.Add(time.Hour)), Running: true,
			}},
			err:         upFailed,
			stopped:     true,
			wantRebound: true,
		},
		{
			name:    "a failed apply that left it stopped",
			applied: []composeApply.Container{{Service: "vpn", Name: "/vpn", ID: "vpn-id"}},
			err:     upFailed,
			stopped: true,
		},
		{
			name:    "a failed apply that reports it unchanged",
			applied: []composeApply.Container{{Service: "vpn", Name: "/vpn", ID: "vpn-id"}},
			err:     upFailed,
		},
		{
			name: "a failed apply that reports nothing",
			err:  errors.New("load compose project: invalid compose file"),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			applier := mockRebuild.NewMockApplier(t)
			applier.EXPECT().Apply(mock.Anything, mock.Anything).
				Return(composeApply.Report{Project: "webstack", Services: tt.services, Containers: tt.applied}, tt.err).Once()

			config := updateParams.Params{Git: gitConfig.Defaults{Enable: true}}
			progress := &state.Progress{}
			members, session := staleComposeServices(t, config, progress, applier,
				composeService{name: "vpn", started: started, stopped: tt.stopped})

			app := modelfixture.Container(
				containerfixture.WithName("/app"),
				containerfixture.WithID("app-id"),
				containerfixture.WithNetworkMode("container:vpn"),
			)
			reader := startedTestContainer("reader", started, containerfixture.WithIPC(tt.ipcMode, 0))

			// The session inspects the container Compose created in place of
			// the stale service's container, which joins nothing in the plan.
			client := newMockClient(t)
			client.EXPECT().GetContainer(mock.Anything, mock.Anything).
				RunAndReturn(func(_ context.Context, id container.ContainerID) (*container.Container, error) {
					return skipTestContainer(string(id), "vpn", nil), nil
				}).Maybe()

			log := newTestLogger(t)
			graph, err := sorter.NewDependencyGraph(log, members, nil, false)
			require.NoError(t, err)

			restarts, _, _, err := planRestarts(log, t.Context(), client, config, nil, session, nil, progress,
				graph, append(slices.Clone(members), app, reader), members, nil)
			require.NoError(t, err)

			if tt.wantRebound {
				assert.Equal(t, []*container.Container{app}, restarts)
				assert.True(t, app.IsRebinding())

				return
			}

			assert.Empty(t, restarts)
			assert.False(t, app.IsRebinding())
		})
	}
}

// TestPlanRestarts_canceledAfterComposeApply verifies the plan of a session
// that ends during the image checks, after a Compose apply replaced the vpn
// container. The plan still rebinds torrent, which joins the network namespace
// of vpn, and proxy, which Compose created in the namespace of torrent,
// because the restart phase recreates them whatever the session's end. The
// session recreates the stale indexer container, whose image it didn't check,
// for vpn instead of for an update of its own. The indexer keeps the image it
// runs.
func TestPlanRestarts_canceledAfterComposeApply(t *testing.T) {
	t.Parallel()

	log := newTestLogger(t)
	config := updateParams.Params{Git: gitConfig.Defaults{Enable: true}}
	progress := &state.Progress{}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	applier := mockRebuild.NewMockApplier(t)
	applier.EXPECT().Apply(mock.Anything, mock.Anything).
		RunAndReturn(func(context.Context, composeApply.Request) (composeApply.Report, error) {
			cancel()

			return composeApply.Report{Containers: []composeApply.Container{
				{Service: "vpn", Name: "/vpn", ID: "new-vpn-id", Running: true},
				{Service: "proxy", Name: "/proxy", ID: "new-proxy-id", Running: true},
			}}, nil
		}).Once()

	members, session := staleComposeServices(t, config, progress, applier,
		composeService{name: "vpn"}, composeService{name: "proxy", networkMode: "container:torrent"})
	proxy := modelfixture.Container(
		containerfixture.WithName("/proxy"),
		containerfixture.WithID("new-proxy-id"),
		containerfixture.WithNetworkMode("container:torrent-id"),
	)

	joiner := vpnNetworkTestContainer("torrent", "torrent-id", nil)
	staleJoiner := vpnNetworkTestContainer("indexer", "indexer-id", nil)
	staleJoiner.SetStale(true)
	progress.AddScanned(log, staleJoiner, container.ImageID("sha256:new"), config)

	client := mockUpdate.NewMockClient(t)
	client.EXPECT().ListDependents(mock.Anything, mock.Anything).Return(nil, nil).Once()
	client.EXPECT().GetContainer(mock.Anything, container.ContainerID("new-vpn-id")).
		Return(modelfixture.Container(containerfixture.WithName("/vpn"), containerfixture.WithID("new-vpn-id")), nil).
		Once()
	client.EXPECT().GetContainer(mock.Anything, proxy.ID()).
		RunAndReturn(func(ctx context.Context, _ container.ContainerID) (*container.Container, error) {
			return proxy, ctx.Err()
		}).Once()
	client.EXPECT().VerifyUpdateImage(mock.Anything, staleJoiner, mock.Anything, container.ImageID("sha256:new"), mock.Anything).
		RunAndReturn(func(ctx context.Context, _ *container.Container, _ updateConfig.Policy, _ container.ImageID, _ *auth.Session) (container.ImageID, error) {
			return "", ctx.Err()
		}).Once()

	monitored := append([]*container.Container{staleJoiner}, members...)

	graph, err := sorter.NewDependencyGraph(log, monitored, nil, false)
	require.NoError(t, err)

	restarts, _, _, err := planRestarts(log, ctx, client, config, nil, session, nil, progress,
		graph, append(slices.Clone(monitored), joiner), monitored, nil)

	require.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, []*container.Container{staleJoiner, joiner, proxy}, restarts)
	assert.False(t, staleJoiner.IsStale())
	assert.True(t, staleJoiner.RestartsForAnother())
	assert.True(t, proxy.IsRebinding())
}

// TestPlanRestarts_canceledDuringComposeApply verifies the plan of a session
// that ends while a Compose apply runs, after the apply replaced the vpn
// container. planRestarts returns the session's end with a plan that rebinds
// app, which joins the network namespace of vpn.
func TestPlanRestarts_canceledDuringComposeApply(t *testing.T) {
	t.Parallel()

	ctx, stop := stoppableContext(t)

	applier := mockRebuild.NewMockApplier(t)
	applier.EXPECT().Apply(mock.Anything, mock.Anything).
		RunAndReturn(func(ctx context.Context, _ composeApply.Request) (composeApply.Report, error) {
			stop()

			return composeApply.Report{Containers: []composeApply.Container{{Service: "vpn", Name: "/vpn", ID: "new-vpn-id", Running: true}}}, ctx.Err()
		}).Once()

	config := updateParams.Params{Git: gitConfig.Defaults{Enable: true}}
	progress := &state.Progress{}
	members, session := staleComposeServices(t, config, progress, applier, composeService{name: "vpn"})
	app := vpnNetworkTestContainer("app", "app-id", nil)

	client := newMockClient(t)
	client.EXPECT().GetContainer(mock.Anything, container.ContainerID("new-vpn-id")).
		Return(modelfixture.Container(containerfixture.WithName("/vpn"), containerfixture.WithID("new-vpn-id")), nil).
		Once()

	log := newTestLogger(t)
	graph, err := sorter.NewDependencyGraph(log, members, nil, false)
	require.NoError(t, err)

	restarts, _, _, err := planRestarts(log, ctx, client, config, nil, session, nil, progress,
		graph, append(slices.Clone(members), app), members, nil)

	require.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, []*container.Container{app}, restarts)
	assert.Len(t, progress.Report(log).Failed(), 1)
}

// TestInspectUnlisted verifies that only the containers the listing does not
// hold are inspected, each once and in the given order. A removed container is
// left out quietly. A failed inspection warns and moves on. The inspections
// go on after the session ends.
func TestInspectUnlisted(t *testing.T) {
	t.Parallel()

	listed := skipTestContainer("listed-id", "listed", nil)

	t.Run("inspects each unlisted container once", func(t *testing.T) {
		t.Parallel()

		first := skipTestContainer("first-id", "first", nil)
		second := skipTestContainer("second-id", "second", nil)

		client := mockUpdate.NewMockClient(t)
		client.EXPECT().GetContainer(mock.Anything, first.ID()).Return(first, nil).Once()
		client.EXPECT().GetContainer(mock.Anything, second.ID()).Return(second, nil).Once()

		got, failed := inspectUnlisted(newTestLogger(t), t.Context(), client, updateParams.Params{},
			[]container.ContainerID{first.ID(), listed.ID(), second.ID(), first.ID()},
			[]*container.Container{listed})
		assert.Equal(t, []*container.Container{first, second}, got)
		assert.Empty(t, failed)
	})

	// A failed inspection warns and moves on. A removed container is left
	// out quietly.
	for _, tt := range []struct {
		name       string
		err        error
		wantWarn   []string
		wantFailed map[container.ContainerID]struct{}
	}{
		{
			name:       "a failed inspection warns and moves on",
			err:        errors.New("failed to inspect container: daemon unavailable"),
			wantWarn:   []string{logging.ComposeContainerUninspected},
			wantFailed: map[container.ContainerID]struct{}{"lost-id": {}},
		},
		{
			name:       "leaves out a container that no longer exists",
			err:        fmt.Errorf("failed to inspect container: %w", cerrdefs.ErrNotFound),
			wantWarn:   nil,
			wantFailed: map[container.ContainerID]struct{}{},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			kept := skipTestContainer("kept-id", "kept", nil)

			client := mockUpdate.NewMockClient(t)
			client.EXPECT().GetContainer(mock.Anything, container.ContainerID("lost-id")).Return(nil, tt.err).Once()
			client.EXPECT().GetContainer(mock.Anything, kept.ID()).Return(kept, nil).Once()

			log, logs := logcapture.NewJSON(zerolog.DebugLevel)

			got, failed := inspectUnlisted(log, t.Context(), client, updateParams.Params{}, []container.ContainerID{"lost-id", kept.ID()}, nil)
			assert.Equal(t, []*container.Container{kept}, got)
			assert.Equal(t, tt.wantFailed, failed)
			assert.Equal(t, tt.wantWarn, logcapture.Messages(t, logs.String(), "warn"))
		})
	}

	t.Run("inspects after the session ends", func(t *testing.T) {
		t.Parallel()

		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		first := skipTestContainer("first-id", "first", nil)
		second := skipTestContainer("second-id", "second", nil)

		client := mockUpdate.NewMockClient(t)

		for _, c := range []*container.Container{first, second} {
			client.EXPECT().GetContainer(mock.Anything, c.ID()).
				RunAndReturn(func(ctx context.Context, _ container.ContainerID) (*container.Container, error) {
					return c, ctx.Err()
				}).Once()
		}

		got, failed := inspectUnlisted(newTestLogger(t), ctx, client, updateParams.Params{},
			[]container.ContainerID{first.ID(), second.ID()}, nil)
		assert.Equal(t, []*container.Container{first, second}, got)
		assert.Empty(t, failed)
	})

	t.Run("inspects nothing without IDs", func(t *testing.T) {
		t.Parallel()

		// The strict mock fails on any call.
		got, failed := inspectUnlisted(newTestLogger(t), t.Context(), mockUpdate.NewMockClient(t), updateParams.Params{}, nil,
			[]*container.Container{listed})
		assert.Empty(t, got)
		assert.Empty(t, failed)
	})
}

// TestUpdate_warnsOnIgnoredScheduleLabel verifies that a session warns once
// about a container whose schedule label has no effect because the
// container-schedules option is off. Later sessions log it at debug. With the
// option on, the label is in use, while a run-once session follows no
// schedule either way.
func TestUpdate_warnsOnIgnoredScheduleLabel(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		params updateParams.Params
		// wantWarn is true when the first session warns.
		wantWarn bool
	}{
		{name: "option off", params: updateParams.Params{}, wantWarn: true},
		{name: "option on", params: updateParams.Params{ContainerSchedules: true}, wantWarn: false},
		{name: "run-once", params: updateParams.Params{RunOnce: true}, wantWarn: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			// The session warns about a problem once per process. A fresh ID
			// keeps an earlier run from hiding this warning.
			containers := []*container.Container{
				skipTestContainer(containerfixture.RandomID(), "app", map[string]string{labels.Schedule: "0 0 4 * * *"}),
				skipTestContainer(containerfixture.RandomID(), "db", map[string]string{labels.Schedule: ""}),
				skipTestContainer(containerfixture.RandomID(), "cache", nil),
			}

			client := newMockClient(t)
			client.EXPECT().ListContainers(mock.Anything, mock.Anything).Return(containers, nil)
			client.EXPECT().IsContainerStale(mock.Anything, mock.Anything, mock.Anything, mock.Anything).
				Return(false, container.ImageID(""), "", nil)

			session := func() []string {
				log, buf := logcapture.NewJSON(zerolog.DebugLevel)

				_, _, err := update(log, t.Context(), client, tt.params, ratelimit.New(), nil)
				require.NoError(t, err)

				return logcapture.Messages(t, buf.String(), "warn")
			}

			if tt.wantWarn {
				assert.Equal(t, []string{logging.IgnoredScheduleLabel}, session())
			} else {
				assert.Empty(t, session())
			}

			assert.Empty(t, session(), "the label was warned about again")
		})
	}
}

// Test_reportIgnoredReviveLabels verifies which containers a session reports
// for a revive-stopped label that has no effect. It warns once about a
// stopped container whose label is true in any accepted spelling, that the
// filter selects and that neither the include-stopped option nor the
// container's own label includes. Later sessions log it at debug.
func Test_reportIgnoredReviveLabels(t *testing.T) {
	t.Parallel()

	exited := dockerContainer.State{Status: dockerContainer.StateExited}
	running := dockerContainer.State{Running: true, Status: dockerContainer.StateRunning}

	tests := []struct {
		name string
		// state is the state of the container with the revive-stopped label.
		state dockerContainer.State
		// reviveLabel is the container's revive-stopped label, "" for "true".
		reviveLabel string
		// includeLabel is the container's include-stopped label, "" for none.
		includeLabel string
		params       updateParams.Params
		wantWarn     bool
	}{
		{name: "stopped and left out", state: exited, wantWarn: true},
		{name: "stopped and left out, with the label spelled True", state: exited, reviveLabel: "True", wantWarn: true},
		{name: "stopped and left out, with the label spelled 1", state: exited, reviveLabel: "1", wantWarn: true},
		{name: "stopped and left out, with the label off", state: exited, reviveLabel: "false"},
		{name: "stopped and left out, with a label that is no boolean", state: exited, reviveLabel: "yes"},
		{
			name:        "stopped and left out, with the label off and the revive-stopped option on",
			state:       exited,
			reviveLabel: "false",
			params:      updateParams.Params{ReviveStopped: true},
		},
		{name: "stopped, with the include-stopped label", state: exited, includeLabel: "true"},
		{name: "stopped, with the include-stopped option", state: exited, params: updateParams.Params{IncludeStopped: true}},
		{
			name:         "stopped, with the option and the label off under label precedence",
			state:        exited,
			includeLabel: "false",
			params:       updateParams.Params{IncludeStopped: true, LabelPrecedence: true},
			wantWarn:     true,
		},
		{name: "running", state: running},
		{
			name:   "stopped, left out and outside the filter",
			state:  exited,
			params: updateParams.Params{Filter: func(filters.FilterableContainer) bool { return false }},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			containerLabels := map[string]string{labels.ReviveStopped: cmp.Or(tt.reviveLabel, "true")}
			if tt.includeLabel != "" {
				containerLabels[labels.IncludeStopped] = tt.includeLabel
			}

			// The session warns about a problem once per process. A fresh ID
			// keeps an earlier run from hiding this warning.
			labeled := modelfixture.Container(
				containerfixture.WithID(containerfixture.RandomID()),
				containerfixture.WithName("/init"),
				containerfixture.WithContainerState(tt.state),
				containerfixture.WithLabels(containerLabels),
			)

			client := mockUpdate.NewMockClient(t)
			client.EXPECT().ListAllContainersWithLabel(mock.Anything, labels.ReviveStopped).
				Return([]*container.Container{labeled}, nil)

			report := func() []string {
				log, buf := logcapture.NewJSON(zerolog.DebugLevel)

				reportIgnoredReviveLabels(log, t.Context(), client, tt.params)

				return logcapture.Messages(t, buf.String(), "warn")
			}

			if tt.wantWarn {
				assert.Equal(t, []string{logging.IgnoredReviveStoppedLabel}, report())
			} else {
				assert.Empty(t, report())
			}

			assert.Empty(t, report(), "the label was warned about again")
		})
	}
}

// Test_reportIgnoredReviveLabels_failedListing verifies that the report
// doesn't warn when the listing of the labeled containers fails.
func Test_reportIgnoredReviveLabels_failedListing(t *testing.T) {
	t.Parallel()

	client := mockUpdate.NewMockClient(t)
	client.EXPECT().ListAllContainersWithLabel(mock.Anything, labels.ReviveStopped).
		Return(nil, errors.New("list failed")).Once()

	log, buf := logcapture.NewJSON(zerolog.DebugLevel)

	reportIgnoredReviveLabels(log, t.Context(), client, updateParams.Params{})

	assert.Empty(t, logcapture.Messages(t, buf.String(), "warn"))
}
