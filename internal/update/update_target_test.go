package update

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	composeApply "github.com/nicholas-fedor/watchtower/internal/compose/apply"
	"github.com/nicholas-fedor/watchtower/internal/container"
	"github.com/nicholas-fedor/watchtower/internal/container/filters"
	"github.com/nicholas-fedor/watchtower/internal/container/labels"
	"github.com/nicholas-fedor/watchtower/internal/container/oci"
	"github.com/nicholas-fedor/watchtower/internal/registry/ratelimit"
	dockerConfig "github.com/nicholas-fedor/watchtower/internal/settings/config/docker"
	"github.com/nicholas-fedor/watchtower/internal/testutil/containerfixture"
	mockUpdate "github.com/nicholas-fedor/watchtower/internal/update/mocks"
	updateParams "github.com/nicholas-fedor/watchtower/internal/update/params"
	"github.com/nicholas-fedor/watchtower/internal/update/rebuild"
	"github.com/nicholas-fedor/watchtower/internal/update/sorter"
	"github.com/nicholas-fedor/watchtower/internal/update/state"
)

// targetNamed returns a selector that targets one container, chosen by name.
func targetNamed(name string) func(*container.Container) bool {
	return func(c *container.Container) bool {
		return c.Name() == name
	}
}

// TestUpdate_checksOnlyTargets verifies that a session with targets
// checks and updates only those. A stale container that the session does not
// target is neither checked nor recreated, and the report leaves it out.
func TestUpdate_checksOnlyTargets(t *testing.T) {
	t.Parallel()

	data := &mockUpdate.TestData{
		Containers: []*container.Container{
			skipTestContainer("a000000000000000000000000000000000000000000000000000000000000000", "app", nil),
			skipTestContainer("b000000000000000000000000000000000000000000000000000000000000000", "other", nil),
		},
		Staleness: map[string]bool{"app": true, "other": true},
	}
	client := mockUpdate.CreateFakeClient(data, false, false)

	report, _, err := update(newTestLogger(t), t.Context(), client,
		updateParams.Params{Target: targetNamed("app")}, ratelimit.New(), nil)
	require.NoError(t, err)

	assert.Equal(t, int32(1), data.IsContainerStaleCount.Load())
	assert.Equal(t, []string{"app"}, data.CreateOrder)
	assert.Equal(t, []string{"app"}, reportNames(report.Updated()))
	assert.Equal(t, []string{"app"}, reportNames(report.All()))
}

// TestUpdate_restartsUntargetedDependent verifies that a container the session
// does not target still restarts with the container it depends on, without a
// check of its own image, and that the report lists it as restarted.
func TestUpdate_restartsUntargetedDependent(t *testing.T) {
	t.Parallel()

	db := skipTestContainer("d000000000000000000000000000000000000000000000000000000000000000", "db", nil)
	app := skipTestContainer("a000000000000000000000000000000000000000000000000000000000000000", "app",
		map[string]string{labels.DependsOn: "db"})

	data := &mockUpdate.TestData{
		Containers: []*container.Container{db, app},
		Staleness:  map[string]bool{"db": true, "app": true},
	}
	client := mockUpdate.CreateFakeClient(data, false, false)

	report, _, err := update(newTestLogger(t), t.Context(), client,
		updateParams.Params{Target: targetNamed("db")}, ratelimit.New(), nil)
	require.NoError(t, err)

	assert.Equal(t, int32(1), data.IsContainerStaleCount.Load())
	assert.ElementsMatch(t, []string{"db", "app"}, data.CreateOrder)
	assert.Equal(t, []string{"db"}, reportNames(report.Updated()))
	assert.Equal(t, []string{"app"}, reportNames(report.Restarted()))
	assert.Equal(t, []string{"db"}, reportNames(report.Scanned()), "an unchecked container is not scanned")
	assert.Empty(t, report.Failed())
}

// TestUpdate_restartsChainOfUntargetedDependents verifies that a restart
// passes through a chain of containers the session does not target. Each one
// restarts with the container it depends on, and none has its image checked.
func TestUpdate_restartsChainOfUntargetedDependents(t *testing.T) {
	t.Parallel()

	db := skipTestContainer("d000000000000000000000000000000000000000000000000000000000000000", "db", nil)
	api := skipTestContainer("a000000000000000000000000000000000000000000000000000000000000000", "api",
		map[string]string{labels.DependsOn: "db"})
	web := skipTestContainer("e000000000000000000000000000000000000000000000000000000000000000", "web",
		map[string]string{labels.DependsOn: "api"})

	data := &mockUpdate.TestData{
		Containers: []*container.Container{db, api, web},
		Staleness:  map[string]bool{"db": true, "api": true, "web": true},
	}
	client := mockUpdate.CreateFakeClient(data, false, false)

	report, _, err := update(newTestLogger(t), t.Context(), client,
		updateParams.Params{Target: targetNamed("db")}, ratelimit.New(), nil)
	require.NoError(t, err)

	assert.Equal(t, int32(1), data.IsContainerStaleCount.Load())
	assert.ElementsMatch(t, []string{"db", "api", "web"}, data.CreateOrder)
	assert.Equal(t, []string{"db"}, reportNames(report.Updated()))
	assert.ElementsMatch(t, []string{"api", "web"}, reportNames(report.Restarted()))
}

// TestUpdate_leavesUntargetedDependencyAlone verifies that a stale container
// the session does not target is neither checked nor updated for a targeted
// container that depends on it.
func TestUpdate_leavesUntargetedDependencyAlone(t *testing.T) {
	t.Parallel()

	db := skipTestContainer("d000000000000000000000000000000000000000000000000000000000000000", "db", nil)
	app := skipTestContainer("a000000000000000000000000000000000000000000000000000000000000000", "app",
		map[string]string{labels.DependsOn: "db"})

	data := &mockUpdate.TestData{
		Containers: []*container.Container{db, app},
		Staleness:  map[string]bool{"db": true, "app": false},
	}
	client := mockUpdate.CreateFakeClient(data, false, false)

	report, _, err := update(newTestLogger(t), t.Context(), client,
		updateParams.Params{Target: targetNamed("app")}, ratelimit.New(), nil)
	require.NoError(t, err)

	assert.Equal(t, int32(1), data.IsContainerStaleCount.Load())
	assert.Empty(t, data.CreateOrder)
	assert.Equal(t, []string{"app"}, reportNames(report.All()))
}

// TestUpdate_reportsFailedRestartOfUntargetedDependent verifies that the
// report lists a container the session does not target as failed when its
// restart with the container it depends on fails. The dependent stops first, so the one
// failing stop is its own.
func TestUpdate_reportsFailedRestartOfUntargetedDependent(t *testing.T) {
	t.Parallel()

	db := skipTestContainer("d000000000000000000000000000000000000000000000000000000000000000", "db", nil)
	app := skipTestContainer("a000000000000000000000000000000000000000000000000000000000000000", "app",
		map[string]string{labels.DependsOn: "db"})

	client := mockUpdate.CreateFakeClient(&mockUpdate.TestData{
		Containers:             []*container.Container{db, app},
		Staleness:              map[string]bool{"db": true},
		StopContainerError:     assert.AnError,
		StopContainerFailCount: 1,
	}, false, false)

	report, _, err := update(newTestLogger(t), t.Context(), client,
		updateParams.Params{Target: targetNamed("db")}, ratelimit.New(), nil)
	require.NoError(t, err)

	assert.Contains(t, reportNames(report.Failed()), "app")
}

// TestPlanRestarts_reportsHeldUntargetedContainer verifies that a container
// the session does not target is reported as skipped when the plan holds it. Here a job
// run joins the network of a container that would restart with the container
// it depends on.
func TestPlanRestarts_reportsHeldUntargetedContainer(t *testing.T) {
	t.Parallel()

	// Random IDs keep the process-wide warn-once record from hiding the
	// warning when the test runs again in the same process.
	db := skipTestContainer(containerfixture.RandomID(), "db", nil)
	vpn := skipTestContainer(containerfixture.RandomID(), "vpn", map[string]string{labels.DependsOn: "db"})
	job := vpnNetworkTestContainer("job", containerfixture.RandomID(), map[string]string{labels.JobID: "backup"})

	monitored := []*container.Container{db, vpn}
	all := []*container.Container{db, vpn, job}

	log := newTestLogger(t)
	config := updateParams.Params{Target: targetNamed("db")}
	progress := &state.Progress{}

	db.SetStale(true)
	progress.AddScanned(log, db, container.ImageID("sha256:new"), config)
	progress.AddUnchecked(log, vpn, config)

	graph, err := sorter.NewDependencyGraph(log, monitored, []*container.Container{job}, false)
	require.NoError(t, err)

	client := mockUpdate.NewMockClient(t)
	client.EXPECT().ListDependents(mock.Anything, mock.Anything).Return(nil, nil).Once()
	client.EXPECT().VerifyUpdateImage(mock.Anything, db, mock.Anything, container.ImageID("sha256:new"), mock.Anything).
		Return("", nil).Once()

	restarts, _, _, err := planRestarts(log, t.Context(), client, config, nil,
		rebuild.NewSession(nil, composeApply.NewClient(dockerConfig.Docker{})), nil, progress,
		graph, all, monitored, nil)
	require.NoError(t, err)

	assert.Equal(t, "a container that depends on it is not recreated: job",
		reportErrors(progress.Report(log).Skipped())["vpn"])
	assert.NotContains(t, restarts, vpn)
}

// TestUpdate_runsCheckHooksOnlyInTargets verifies that the pre-check and
// post-check hooks run in the session's targets only, and that the
// post-checks find them in a new listing through the session's filter.
func TestUpdate_runsCheckHooksOnlyInTargets(t *testing.T) {
	t.Parallel()

	const (
		preCheck  = "/pre-check.sh"
		postCheck = "/post-check.sh"
	)

	hooks := map[string]string{
		labels.LifecyclePreCheck:  preCheck,
		labels.LifecyclePostCheck: postCheck,
	}
	app := skipTestContainer("a000000000000000000000000000000000000000000000000000000000000000", "app", hooks)
	other := skipTestContainer("b000000000000000000000000000000000000000000000000000000000000000", "other", hooks)
	unmonitored := skipTestContainer("c000000000000000000000000000000000000000000000000000000000000000", "app-unmonitored", hooks)

	monitored := func(c filters.FilterableContainer) bool {
		return c.Name() != "app-unmonitored"
	}

	client := newMockClient(t)
	client.EXPECT().ListContainers(mock.Anything, mock.Anything).
		RunAndReturn(listContainers(app, other, unmonitored)).Twice()
	client.EXPECT().IsContainerStale(mock.Anything, app, mock.Anything, mock.Anything).
		Return(false, app.ImageID(), "", nil).Once()

	var ran []string

	client.EXPECT().
		ExecuteCommand(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
		Run(func(_ context.Context, c *container.Container, command string, _ int, _ string) {
			ran = append(ran, c.Name()+" "+command)
		}).
		Return(false, nil)

	_, _, err := update(newTestLogger(t), t.Context(), client, updateParams.Params{
		Filter:         monitored,
		Target:         targetNamed("app"),
		LifecycleHooks: true,
	}, ratelimit.New(), nil)
	require.NoError(t, err)

	assert.Equal(t, []string{"app " + preCheck, "app " + postCheck}, ran)
}

// TestUpdate_leavesOutUntargetedCycleMember verifies that the members of
// a circular dependency stay out of the report unless the session targets
// them, while the targeted member is reported as skipped.
func TestUpdate_leavesOutUntargetedCycleMember(t *testing.T) {
	t.Parallel()

	first := skipTestContainer("1f00000000000000000000000000000000000000000000000000000000000000", "first", map[string]string{labels.DependsOn: "second"})
	second := skipTestContainer("2f00000000000000000000000000000000000000000000000000000000000000", "second", map[string]string{labels.DependsOn: "first"})

	data := &mockUpdate.TestData{Containers: []*container.Container{first, second}}
	client := mockUpdate.CreateFakeClient(data, false, false)

	report, _, err := update(newTestLogger(t), t.Context(), client,
		updateParams.Params{Target: targetNamed("first")}, ratelimit.New(), nil)
	require.NoError(t, err)

	assert.Equal(t, []string{"first"}, reportNames(report.Skipped()))
	assert.Equal(t, []string{"first"}, reportNames(report.All()))
	assert.Zero(t, data.IsContainerStaleCount.Load())
}

// TestUpdate_canceledSessionSkipsOnlyTargets verifies that a session
// canceled before its checks reports its targets as skipped and leaves out
// the others.
func TestUpdate_canceledSessionSkipsOnlyTargets(t *testing.T) {
	t.Parallel()

	app := skipTestContainer("a000000000000000000000000000000000000000000000000000000000000000", "app", nil)
	other := skipTestContainer("b000000000000000000000000000000000000000000000000000000000000000", "other", nil)

	ctx, cancel := context.WithCancel(t.Context())

	client := newMockClient(t)
	client.EXPECT().ListContainers(mock.Anything, mock.Anything).
		RunAndReturn(func(context.Context, ...filters.Filter) ([]*container.Container, error) {
			cancel()

			return []*container.Container{app, other}, nil
		}).Once()

	report, _, err := update(newTestLogger(t), ctx, client,
		updateParams.Params{Target: targetNamed("app")}, ratelimit.New(), nil)
	require.ErrorIs(t, err, context.Canceled)

	assert.Equal(t, []string{"app"}, reportNames(report.Skipped()))
	assert.Equal(t, []string{"app"}, reportNames(report.All()))
}

// TestUpdate_runsPostCheckInReplacementOfTarget verifies that a
// container that the session targets by ID still gets its post-check hook
// after the session replaced it, in the replacement, which has another ID. The
// hook of a container the session does not target does not run.
func TestUpdate_runsPostCheckInReplacementOfTarget(t *testing.T) {
	t.Parallel()

	const (
		postCheck = "/post-check.sh"
		oldID     = "01d0000000000000000000000000000000000000000000000000000000000000"
		newID     = "e000000000000000000000000000000000000000000000000000000000000000"
	)

	hooks := map[string]string{labels.LifecyclePostCheck: postCheck}
	scanned := skipTestContainer(oldID, "app", hooks)
	replacement := skipTestContainer(newID, "app", hooks)
	other := skipTestContainer("b000000000000000000000000000000000000000000000000000000000000000", "other", hooks)

	client := newMockClient(t)
	client.EXPECT().IsContainerStale(mock.Anything, scanned, mock.Anything, mock.Anything).
		Return(true, container.ImageID("sha256:new"), "", nil).Once()
	client.EXPECT().GetImageAnnotations(mock.Anything, mock.Anything).Return(oci.Annotations{})
	client.EXPECT().CreateContainer(mock.Anything, scanned, scanned.ReplacementName()).
		Return(container.ContainerID(newID), nil).Once()
	client.EXPECT().StopContainer(mock.Anything, scanned, mock.Anything).Return(nil).Once()
	client.EXPECT().RenameContainer(mock.Anything, scanned.ID(), scanned.ReplacedName()).Return(nil).Once()
	client.EXPECT().RenameContainer(mock.Anything, container.ContainerID(newID), scanned.Name()).Return(nil).Once()
	client.EXPECT().StartContainerByID(mock.Anything, container.ContainerID(newID)).Return(nil).Once()
	client.EXPECT().GetContainer(mock.Anything, container.ContainerID(newID)).Return(replacement, nil)
	client.EXPECT().RemoveContainer(mock.Anything, scanned).Return(nil).Once()

	// The scan lists the containers before the update, and the post-checks
	// list again to find the containers that exist afterwards.
	client.EXPECT().ListContainers(mock.Anything, mock.Anything).
		Return([]*container.Container{scanned, other}, nil).Once()
	client.EXPECT().ListContainers(mock.Anything, mock.Anything).
		RunAndReturn(listContainers(replacement, other)).Once()

	var targets []container.ContainerID

	client.EXPECT().
		ExecuteCommand(mock.Anything, mock.Anything, postCheck, mock.Anything, mock.Anything).
		Run(func(_ context.Context, c *container.Container, _ string, _ int, _ string) {
			targets = append(targets, c.ID())
		}).
		Return(false, nil)

	_, _, err := update(newTestLogger(t), t.Context(), client, updateParams.Params{
		Target:         func(c *container.Container) bool { return c.ID() == oldID },
		LifecycleHooks: true,
	}, ratelimit.New(), nil)
	require.NoError(t, err)

	assert.Equal(t, []container.ContainerID{newID}, targets)
}

// TestRunUpdatesWithNotifications_reportsHandledContainers verifies that the
// session tells its caller the ID of each container in its report and of each
// container it creates. A replacement is reported although its update failed
// and the session removed it again.
func TestRunUpdatesWithNotifications_reportsHandledContainers(t *testing.T) {
	t.Parallel()

	const (
		appID   = "a000000000000000000000000000000000000000000000000000000000000000"
		freshID = "b000000000000000000000000000000000000000000000000000000000000000"
	)

	tests := []struct {
		name string
		// startErr fails the start of the replacement.
		startErr error
	}{
		{name: "updated"},
		{name: "replacement failed to start", startErr: assert.AnError},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			data := &mockUpdate.TestData{
				Containers: []*container.Container{
					skipTestContainer(appID, "app", nil),
					skipTestContainer(freshID, "fresh", nil),
				},
				Staleness:               map[string]bool{"app": true, "fresh": false},
				StartContainerByIDError: tt.startErr,
			}

			handled := make(map[container.ContainerID]struct{})

			RunUpdatesWithNotifications(t.Context(), RunUpdatesWithNotificationsParams{
				Logger:      newTestLogger(t),
				Client:      mockUpdate.CreateFakeClient(data, false, false),
				RateLimiter: ratelimit.New(),
				OnContainerHandled: func(containerID container.ContainerID) {
					handled[containerID] = struct{}{}
				},
			})

			require.NotEmpty(t, data.LastCreatedContainerID)
			assert.Equal(t, map[container.ContainerID]struct{}{
				appID:                       {},
				freshID:                     {},
				data.LastCreatedContainerID: {},
			}, handled)
		})
	}
}
