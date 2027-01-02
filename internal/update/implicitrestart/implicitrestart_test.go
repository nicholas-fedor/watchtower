package implicitrestart

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"maps"
	"slices"
	"sort"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	dockerContainer "github.com/moby/moby/api/types/container"
	dockerImage "github.com/moby/moby/api/types/image"

	composeLabels "github.com/nicholas-fedor/watchtower/internal/compose/labels"
	"github.com/nicholas-fedor/watchtower/internal/container"
	"github.com/nicholas-fedor/watchtower/internal/container/labels"
	dockerConfig "github.com/nicholas-fedor/watchtower/internal/settings/config/docker"
	"github.com/nicholas-fedor/watchtower/internal/testutil/containerfixture"
	"github.com/nicholas-fedor/watchtower/internal/testutil/modelfixture"
	mockUpdate "github.com/nicholas-fedor/watchtower/internal/update/mocks"
	updateParams "github.com/nicholas-fedor/watchtower/internal/update/params"
	"github.com/nicholas-fedor/watchtower/internal/update/sorter"
)

// stopped makes a container an exited one.
var stopped = containerfixture.WithContainerState(dockerContainer.State{Status: dockerContainer.StateExited})

// testGraph returns the dependency graph of the monitored containers, with the
// unmonitored ones outside it.
func testGraph(t *testing.T, monitored, unmonitored []*container.Container) *sorter.DependencyGraph {
	t.Helper()

	graph, err := sorter.NewDependencyGraph(newTestLogger(t), monitored, unmonitored, false)
	require.NoError(t, err)

	return graph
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

// namedContainer builds a running container with the given name and network
// mode. Its ID is derived from the name.
//
// Parameters:
//   - name: Container name, without the leading slash.
//   - networkMode: Network mode, such as container:vpn. Empty means the default.
//   - updates: Further changes to the inspect data.
//
// Returns:
//   - *container.Container: The container.
func namedContainer(name, networkMode string, updates ...containerfixture.Update) *container.Container {
	return modelfixture.Container(append([]containerfixture.Update{
		containerfixture.WithName("/" + name),
		containerfixture.WithID(name + "-id"),
		containerfixture.WithNetworkMode(networkMode),
	}, updates...)...)
}

// heldReasons describes why each container has to wait, in order. An entry reads
// "vpn by app" for a dependent and "app needs db" for a missing container.
//
// Parameters:
//   - entries: Held containers.
//
// Returns:
//   - []string: The descriptions.
func heldReasons(entries []Held) []string {
	reasons := make([]string, 0, len(entries))

	for _, h := range entries {
		if h.Missing != "" {
			reasons = append(reasons, h.Container.Name()+" needs "+h.Missing)
		} else {
			reasons = append(reasons, h.Container.Name()+" by "+h.Dependent.Name())
		}
	}

	return reasons
}

// runningOf returns the containers that run and don't keep restarting.
//
// Parameters:
//   - containers: Containers to check.
//
// Returns:
//   - []*container.Container: The running ones, in order.
func runningOf(containers []*container.Container) []*container.Container {
	return slices.DeleteFunc(slices.Clone(containers), func(c *container.Container) bool {
		return !c.IsRunning() || c.IsRestarting()
	})
}

// containerNames returns the names of containers, in order.
//
// Parameters:
//   - containers: Containers to name.
//
// Returns:
//   - []string: Their names.
func containerNames(containers []*container.Container) []string {
	names := make([]string, 0, len(containers))
	for _, c := range containers {
		names = append(names, c.Name())
	}

	return names
}

// restartSpec describes a container for the implicit restart tests.
type restartSpec struct {
	// name is the container name, without the leading slash.
	name string
	// id is the container ID. Empty means an ID derived from the name.
	id string
	// project, service, and number are the Compose labels. Empty means unset.
	project, service, number string
	// dependsOn is the Watchtower depends-on label.
	dependsOn string
	// networkMode is the network mode, such as container:vpn.
	networkMode string
	// watchtower marks the container as a Watchtower instance.
	watchtower bool
	// stale marks the container as updating.
	stale bool
	// unmonitored leaves the container out of the monitored containers.
	unmonitored bool
	// excluded keeps the container from being marked or marking others.
	excluded bool
}

// restartSpecID returns a stable 64-character hex container ID for a name.
func restartSpecID(name string) string {
	sum := sha256.Sum256([]byte(name))

	return hex.EncodeToString(sum[:])
}

// build builds the container the description stands for.
func (s restartSpec) build() *container.Container {
	labels := map[string]string{}

	for key, value := range map[string]string{
		"com.docker.compose.project":                s.project,
		"com.docker.compose.service":                s.service,
		"com.docker.compose.container-number":       s.number,
		"com.centurylinklabs.watchtower.depends-on": s.dependsOn,
	} {
		if value != "" {
			labels[key] = value
		}
	}

	if s.watchtower {
		labels["com.centurylinklabs.watchtower"] = "true"
	}

	c := container.NewContainer(nil, &dockerContainer.InspectResponse{
		ID:         cmp.Or(s.id, restartSpecID(s.name)),
		Name:       "/" + s.name,
		HostConfig: &dockerContainer.HostConfig{NetworkMode: dockerContainer.NetworkMode(s.networkMode)},
		Config:     &dockerContainer.Config{Labels: labels},
	}, nil)
	c.SetStale(s.stale)

	return c
}

// TestMarkImplicitRestarts verifies which containers are marked as linked to a
// restarting container: those whose links name it, directly or through other
// marked containers, by container name, Compose service, replica, or Docker
// ID. A Watchtower container is marked through its own links and marks the
// containers that name it exactly, or as the only replica of its Compose
// service. A link that names an unmonitored container, or a service more than
// one service could be, marks nothing.
func TestMarkImplicitRestarts(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		specs []restartSpec
		want  []string
	}{
		{
			name:  "service name of a single container",
			specs: []restartSpec{{name: "app", dependsOn: "db"}, {name: "project1-db", stale: true}},
			want:  []string{"app"},
		},
		{
			name: "exact name before a service name",
			specs: []restartSpec{
				{name: "app", dependsOn: "db"},
				{name: "db"},
				{name: "project1-db", stale: true},
			},
			want: nil,
		},
		{
			name:  "project-qualified service",
			specs: []restartSpec{{name: "app", dependsOn: "myproject-db"}, {name: "myproject-db", stale: true}},
			want:  []string{"app"},
		},
		{
			name: "multi-segment container name",
			specs: []restartSpec{
				{name: "app", dependsOn: "production-api-gateway"},
				{name: "production-api-gateway", stale: true},
			},
			want: []string{"app"},
		},
		{
			name: "replica of a project-qualified service",
			specs: []restartSpec{
				{name: "app", dependsOn: "myapp-db"},
				{name: "myapp-db-1", project: "myapp", service: "db", number: "1", stale: true},
			},
			want: []string{"app"},
		},
		{
			name: "hyphenated service in another project",
			specs: []restartSpec{
				{name: "app1-foo-1", project: "app1", service: "foo", number: "1", dependsOn: "watchtower-test-database"},
				{
					name: "database1-watchtower-test-database-1", project: "database1",
					service: "watchtower-test-database", number: "1", stale: true,
				},
			},
			want: []string{"app1-foo-1"},
		},
		{
			name: "one replica of a service with two",
			specs: []restartSpec{
				{name: "app", dependsOn: "db"},
				{name: "stack-db-1", project: "stack", service: "db", number: "1"},
				{name: "stack-db-2", project: "stack", service: "db", number: "2", stale: true},
			},
			want: []string{"app"},
		},
		{
			name: "same service in two projects",
			specs: []restartSpec{
				{name: "app", dependsOn: "db"},
				{name: "project1-db-1", project: "project1", service: "db", number: "1", stale: true},
				{name: "project2-db-1", project: "project2", service: "db", number: "1"},
			},
			want: []string{"app"},
		},
		{
			name: "hyphenated service in two other projects, one by container name",
			specs: []restartSpec{
				{
					name: "app-web-1", project: "app", service: "web", number: "1",
					dependsOn: "watchtower-test-database",
				},
				{
					name: "app-web-2", project: "app", service: "web", number: "2",
					dependsOn: "watchtower-test-database",
				},
				{
					name: "database1-watchtower-test-database-1", project: "database1",
					service: "watchtower-test-database", number: "1",
				},
				{
					name: "watchtower-test-database2", project: "database2",
					service: "watchtower-test-database", number: "1", stale: true,
				},
			},
			want: []string{"app-web-1", "app-web-2"},
		},
		{
			name: "service of the dependent's project unmonitored",
			specs: []restartSpec{
				{name: "a-web-1", project: "a", service: "web", number: "1", dependsOn: "db"},
				{name: "a-db-1", project: "a", service: "db", number: "1", unmonitored: true},
				{name: "b-db-1", project: "b", service: "db", number: "1", stale: true},
			},
			want: nil,
		},
		{
			name: "service in two projects, one of them the dependent's",
			specs: []restartSpec{
				{name: "a-web-1", project: "a", service: "web", number: "1", dependsOn: "db"},
				{name: "a-db-1", project: "a", service: "db", number: "1"},
				{name: "b-db-1", project: "b", service: "db", number: "1", stale: true},
			},
			want: nil,
		},
		{
			name: "through a marked container",
			specs: []restartSpec{
				{name: "web", dependsOn: "api"},
				{name: "api", dependsOn: "db"},
				{name: "db", stale: true},
			},
			want: []string{"api", "web"},
		},
		{
			name: "through an excluded container",
			specs: []restartSpec{
				{name: "web", dependsOn: "api"},
				{name: "api", dependsOn: "db", excluded: true},
				{name: "db", stale: true},
			},
			want: nil,
		},
		{
			name: "Watchtower routed through a VPN container",
			specs: []restartSpec{
				{name: "watchtower", watchtower: true, networkMode: "container:" + restartSpecID("vpn")},
				{name: "vpn", stale: true},
			},
			want: []string{"watchtower"},
		},
		{
			name: "container naming a restarting Watchtower container",
			specs: []restartSpec{
				{name: "watchtower", watchtower: true, stale: true},
				{name: "app", dependsOn: "watchtower"},
			},
			want: []string{"app"},
		},
		{
			name: "container naming a restarting Watchtower container's Compose service",
			specs: []restartSpec{
				{name: "infra-watchtower-1", project: "infra", service: "watchtower", number: "1", watchtower: true, stale: true},
				{name: "app", dependsOn: "infra-watchtower"},
			},
			want: []string{"app"},
		},
		{
			name: "unmonitored container named exactly",
			specs: []restartSpec{
				{name: "app", dependsOn: "db"},
				{name: "db", unmonitored: true},
				{name: "db-1", stale: true},
			},
			want: nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var all, monitored, unmonitored []*container.Container

			excluded := map[container.ContainerID]struct{}{}

			for _, spec := range tt.specs {
				c := spec.build()
				all = append(all, c)

				switch {
				case spec.unmonitored:
					unmonitored = append(unmonitored, c)
				case spec.excluded:
					monitored = append(monitored, c)
					excluded[c.ID()] = struct{}{}
				default:
					monitored = append(monitored, c)
				}
			}

			graph, err := sorter.NewDependencyGraph(newTestLogger(t), monitored, unmonitored, false)
			require.NoError(t, err)

			markImplicitRestarts(newTestLogger(t), graph, all, monitored, excluded)

			var marked []string

			for _, c := range all {
				if c.IsLinkedToRestarting() {
					marked = append(marked, c.Name())
				}
			}

			sort.Strings(marked)
			assert.Equal(t, tt.want, marked)
		})
	}
}

// TestReconcileImplicitRestarts verifies that implicit restarts follow the
// anchors that still restart. A dependent loses its restart when its anchor is
// no longer stale or is excluded, and an excluded exact link does not fall
// through to a service-name match.
func TestReconcileImplicitRestarts(t *testing.T) {
	t.Parallel()

	t.Run("drops dependents when the anchor apply failed", func(t *testing.T) {
		t.Parallel()

		log := newTestLogger(t)
		app := mockUpdate.CreateMockContainerWithLinks(
			"app",
			"/app",
			"app:latest",
			time.Now(),
			nil,
			nil,
		)
		db := mockUpdate.CreateMockContainerWithLinks(
			"db",
			"/db",
			"db:latest",
			time.Now(),
			[]string{"/app:app"},
			nil,
		)

		app.SetStale(true)
		containers := []*container.Container{app, db}
		markImplicitRestarts(log, testGraph(t, containers, nil), containers, containers, nil)
		assert.True(t, db.IsLinkedToRestarting())

		app.SetStale(false)

		got := Reconcile(log, testGraph(t, containers, nil), containers, containers, updateParams.Params{}, nil)

		assert.False(t, db.IsLinkedToRestarting())
		assert.Empty(t, got)
	})

	t.Run("keeps dependents when the anchor is still stale", func(t *testing.T) {
		t.Parallel()

		log := newTestLogger(t)
		app := mockUpdate.CreateMockContainerWithLinks(
			"app",
			"/app",
			"app:latest",
			time.Now(),
			nil,
			nil,
		)
		db := mockUpdate.CreateMockContainerWithLinks(
			"db",
			"/db",
			"db:latest",
			time.Now(),
			[]string{"/app:app"},
			nil,
		)

		app.SetStale(true)
		containers := []*container.Container{app, db}
		got := Reconcile(log, testGraph(t, containers, nil), containers, containers, updateParams.Params{}, nil)

		assert.True(t, db.IsLinkedToRestarting())
		assert.ElementsMatch(t, []*container.Container{app, db}, got)
	})

	t.Run("does not propagate restarts from a no-restart build anchor", func(t *testing.T) {
		t.Parallel()

		log := newTestLogger(t)
		app := mockUpdate.CreateMockContainerWithLinks(
			"app",
			"/app",
			"app:latest",
			time.Now(),
			nil,
			nil,
		)
		dependent := mockUpdate.CreateMockContainerWithLinks(
			"dependent",
			"/dependent",
			"dependent:latest",
			time.Now(),
			[]string{"/app:app"},
			nil,
		)

		app.SetStale(true)
		containers := []*container.Container{app, dependent}

		graph, err := sorter.NewDependencyGraph(log, containers, nil, false)
		require.NoError(t, err)

		got := Reconcile(
			log,
			graph,
			containers,
			containers,
			updateParams.Params{NoRestart: true},
			// The update excludes the containers Git built without a restart.
			map[container.ContainerID]struct{}{app.ID(): {}},
		)

		assert.False(t, dependent.IsLinkedToRestarting())
		assert.Empty(t, got)
	})
	t.Run("does not fall through from an excluded exact link to a service-name match", func(t *testing.T) {
		t.Parallel()

		log := newTestLogger(t)
		excluded := mockUpdate.CreateMockContainerWithLinks(
			"app",
			"/app",
			"app:latest",
			time.Now(),
			nil,
			nil,
		)
		serviceMatch := mockUpdate.CreateMockContainerWithLinks(
			"app-1",
			"/app-1",
			"app:latest",
			time.Now(),
			nil,
			nil,
		)
		dependent := mockUpdate.CreateMockContainerWithLinks(
			"dependent",
			"/dependent",
			"dependent:latest",
			time.Now(),
			[]string{"/app:app"},
			nil,
		)

		excluded.SetStale(true)
		serviceMatch.SetStale(true)
		containers := []*container.Container{excluded, serviceMatch, dependent}

		graph, err := sorter.NewDependencyGraph(log, containers, nil, false)
		require.NoError(t, err)

		got := Reconcile(
			log,
			graph,
			containers,
			containers,
			updateParams.Params{},
			map[container.ContainerID]struct{}{excluded.ID(): {}},
		)

		assert.False(t, dependent.IsLinkedToRestarting())
		assert.ElementsMatch(t, []*container.Container{serviceMatch}, got)
	})
}

// TestRebind_leftStopped verifies that a container an earlier session left
// stopped is rebound once a container it needs runs, although the plan is
// empty. The containers that need it follow. Another stopped container that
// joins the same network keeps its state.
func TestRebind_leftStopped(t *testing.T) {
	t.Parallel()

	running := containerfixture.WithContainerState(dockerContainer.State{Running: true})

	tests := []struct {
		name string
		// provider is the state of the container that the others need.
		provider dockerContainer.State
		// leftStopped marks app as left stopped.
		leftStopped bool
		// excluded keeps app from being rebound.
		excluded bool
		// want lists the rebound containers in restart order.
		want []string
	}{
		{
			name:        "network container runs",
			provider:    dockerContainer.State{Running: true},
			leftStopped: true,
			want:        []string{"app", "agent"},
		},
		{name: "network container is stopped", leftStopped: true, want: []string{}},
		{
			name:        "network container keeps restarting",
			provider:    dockerContainer.State{Running: true, Restarting: true},
			leftStopped: true,
			want:        []string{},
		},
		{name: "container was stopped before", provider: dockerContainer.State{Running: true}, want: []string{}},
		{
			name:        "excluded container",
			provider:    dockerContainer.State{Running: true},
			leftStopped: true,
			excluded:    true,
			want:        []string{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			vpn := namedContainer("vpn", "bridge", containerfixture.WithContainerState(tt.provider))
			app := namedContainer("app", "container:vpn")
			app.SetLeftStopped(tt.leftStopped)

			agent := namedContainer("agent", "container:app")
			idle := namedContainer("idle", "container:vpn")
			candidates := []*container.Container{agent, idle, app, vpn, namedContainer("web", "bridge", running)}

			var excluded map[container.ContainerID]struct{}
			if tt.excluded {
				excluded = map[container.ContainerID]struct{}{app.ID(): {}}
			}

			got := Rebind(newTestLogger(t), testGraph(t, nil, candidates), nil, candidates, updateParams.Params{}, excluded)

			assert.Equal(t, tt.want, containerNames(got))
			assert.False(t, idle.IsRebinding())
			assert.False(t, vpn.IsRebinding())
		})
	}
}

// TestRebind_leftStoppedChain verifies that a container left stopped waits
// until every container it needs runs or starts before it. agent joins the
// network of app and has a legacy link to db.
func TestRebind_leftStoppedChain(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		// planned puts app in the plan with an update of its own.
		planned bool
		// vpnPlanned puts vpn in the plan with an update of its own.
		vpnPlanned bool
		// dbLeftStopped also marks db as left stopped, which joins vpn.
		dbLeftStopped bool
		// dbRuns makes db run.
		dbRuns bool
		// want lists the plan with the rebound containers.
		want []string
	}{
		{name: "link target is down", want: []string{"app"}},
		{name: "link target is down and the network container has an update", planned: true, want: []string{"app"}},
		{name: "link target runs", dbRuns: true, want: []string{"app", "agent"}},
		{name: "link target starts in the same session", dbLeftStopped: true, want: []string{"app", "db", "agent"}},
		{name: "link target is rebound but stays stopped", vpnPlanned: true, want: []string{"vpn", "db", "app"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			state := func(running bool) containerfixture.Update {
				return containerfixture.WithContainerState(dockerContainer.State{Running: running})
			}

			vpn := namedContainer("vpn", "bridge", state(true))
			vpn.SetStale(tt.vpnPlanned)

			app := namedContainer("app", "container:vpn", state(tt.planned))
			app.SetLeftStopped(!tt.planned)
			app.SetStale(tt.planned)

			db := namedContainer("db", "container:vpn", state(tt.dbRuns))
			db.SetLeftStopped(tt.dbLeftStopped)

			agent := namedContainer("agent", "container:app", state(false), containerfixture.WithLinks([]string{"/db:/agent/db"}))
			agent.SetLeftStopped(true)

			candidates := []*container.Container{agent, app, db, vpn}
			graph := testGraph(t, candidates, nil)

			plan := Reconcile(newTestLogger(t), graph, candidates, candidates, updateParams.Params{}, nil)
			got := Rebind(newTestLogger(t), graph, plan, candidates, updateParams.Params{}, nil)

			assert.Equal(t, tt.want, containerNames(got))
			assert.Equal(t, slices.Contains(tt.want, "agent"), agent.IsRebinding())
		})
	}
}

// TestReconcile_leftStopped verifies whether the restart of vpn reaches worker
// through app, a container left stopped that joins the network of vpn. worker
// lists app in its depends-on label.
func TestReconcile_leftStopped(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		// vpnStale gives vpn an update.
		vpnStale bool
		// links are the legacy links of app.
		links []string
		// held keeps worker in place for a one-off container in its network.
		held bool
		// watchtowerStale gives Watchtower's own container an update.
		watchtowerStale bool
		// volumesFrom are the containers whose volumes worker mounts.
		volumesFrom []string
		// want lists the restarting and rebound containers.
		want []string
	}{
		{name: "app can start", vpnStale: true, want: []string{"vpn", "app", "worker"}},
		{name: "app also needs a stopped container", vpnStale: true, links: []string{"/db:/app/db"}, want: []string{"vpn"}},
		{name: "app recovers without an update", want: []string{"app"}},
		{name: "worker is held", vpnStale: true, held: true, want: []string{"vpn", "app"}},
		{name: "worker is held and mounts the volumes of app", vpnStale: true, held: true, volumesFrom: []string{"app"}, want: []string{}},
		{
			name:            "app also needs Watchtower",
			links:           []string{"/watchtower:/app/watchtower"},
			watchtowerStale: true,
			want:            []string{"watchtower"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			running := containerfixture.WithContainerState(dockerContainer.State{Running: true})
			stopped := containerfixture.WithContainerState(dockerContainer.State{})

			vpn := namedContainer("vpn", "bridge", running)
			vpn.SetStale(tt.vpnStale)

			app := namedContainer("app", "container:vpn", stopped, containerfixture.WithLinks(tt.links))
			app.SetLeftStopped(true)

			db := namedContainer("db", "bridge", stopped)
			worker := namedContainer("worker", "bridge", running,
				containerfixture.WithVolumesFrom(tt.volumesFrom),
				containerfixture.WithLabels(map[string]string{labels.DependsOn: "app"}))
			watchtower := namedContainer("watchtower", "bridge", running,
				containerfixture.WithLabels(map[string]string{labels.Watchtower: "true"}))
			watchtower.SetStale(tt.watchtowerStale)

			monitored := []*container.Container{worker, app, db, vpn, watchtower}
			candidates := monitored

			if tt.held {
				candidates = append(slices.Clone(monitored), namedContainer("job", "container:worker", running,
					containerfixture.WithLabels(map[string]string{composeLabels.ComposeOneOffLabel: "True"})))
			}

			graph := testGraph(t, monitored, candidates[len(monitored):])

			params := updateParams.Params{CurrentContainerID: watchtower.ID()}
			plan := Reconcile(newTestLogger(t), graph, candidates, monitored, params, nil)
			plan = Rebind(newTestLogger(t), graph, plan, candidates, params, nil)
			got, _ := ExcludeHeld(graph, plan, candidates, nil, nil)

			assert.Equal(t, tt.want, containerNames(got))
		})
	}
}

// TestRebind verifies which containers Watchtower rebinds to a recreated
// container whose network namespace they join or that they have a legacy
// link to, and where it places them in the restart order.
func TestRebind(t *testing.T) {
	t.Parallel()

	t.Run("places dependents after the container they join", func(t *testing.T) {
		t.Parallel()

		vpn := namedContainer("vpn", "bridge")
		db := namedContainer("db", "bridge")
		app := namedContainer("app", "container:vpn")
		stopped := namedContainer("stopped", "container:vpn-id")
		plan := []*container.Container{vpn, db}

		got := Rebind(newTestLogger(t), testGraph(t, plan, []*container.Container{app}),
			plan, []*container.Container{app, stopped, db, vpn}, updateParams.Params{}, nil)

		assert.Equal(t, []string{"vpn", "app", "stopped", "db"}, containerNames(got))
		assert.True(t, app.IsRebinding())
		assert.True(t, stopped.IsRebinding())
		assert.False(t, vpn.IsRebinding())
		assert.False(t, db.IsRebinding())
		assert.Equal(t, "vpn", stopped.NetworkContainer(),
			"the removed container's ID is replaced by the name its replacement takes")
	})

	// Docker binds a legacy link to the container it names, so Watchtower
	// recreates a container that links to a recreated container after it,
	// with its network mode unchanged.
	t.Run("rebinds a legacy-link dependent and the containers that need it", func(t *testing.T) {
		t.Parallel()

		db := namedContainer("db", "bridge")
		reader := namedContainer("reader", "bridge", containerfixture.WithLinks([]string{"/db:/reader/db"}))
		agent := namedContainer("agent", "container:reader")
		other := namedContainer("other", "bridge", containerfixture.WithVolumesFrom([]string{"db"}))
		plan := []*container.Container{db}
		candidates := []*container.Container{agent, reader, other}

		got := Rebind(newTestLogger(t), testGraph(t, plan, candidates), plan, candidates, updateParams.Params{}, nil)

		assert.Equal(t, []string{"db", "reader", "agent"}, containerNames(got))
		assert.True(t, reader.IsRebinding())
		assert.True(t, agent.IsRebinding())
		assert.False(t, other.IsRebinding(), "a volumes-from dependent starts without its source")
		assert.Equal(t, "bridge", string(reader.ContainerInfo().HostConfig.NetworkMode))
	})

	// A container marked through its link to a recreated container joins the
	// network of another recreated container by ID. Replacing that container
	// makes the ID stale. Afterwards the network mode refers to it by name.
	t.Run("names the network container of a container marked through a link", func(t *testing.T) {
		t.Parallel()

		db := namedContainer("db", "bridge")
		vpn := namedContainer("vpn", "bridge")
		app := namedContainer("app", "container:vpn-id", containerfixture.WithLinks([]string{"/db:/app/db"}))
		plan := []*container.Container{db, vpn}

		got := Rebind(newTestLogger(t), testGraph(t, plan, []*container.Container{app}),
			plan, []*container.Container{app}, updateParams.Params{}, nil)

		assert.Equal(t, []string{"db", "vpn", "app"}, containerNames(got))
		assert.True(t, app.IsRebinding())
		assert.Equal(t, "vpn", app.NetworkContainer())
	})

	t.Run("rebinds a chain of namespaces", func(t *testing.T) {
		t.Parallel()

		vpn := namedContainer("vpn", "bridge")
		proxy := namedContainer("proxy", "container:vpn")
		app := namedContainer("app", "container:proxy")
		plan := []*container.Container{vpn}

		got := Rebind(newTestLogger(t), testGraph(t, plan, []*container.Container{app, proxy}),
			plan, []*container.Container{app, proxy}, updateParams.Params{}, nil)

		assert.Equal(t, []string{"vpn", "proxy", "app"}, containerNames(got))
		assert.True(t, app.IsRebinding())
	})

	// Docker resolves a legacy link when it creates the container, so the
	// linked container must have been recreated first.
	t.Run("places a dependent after the containers its host config names", func(t *testing.T) {
		t.Parallel()

		vpn := namedContainer("vpn", "bridge")
		db := namedContainer("db", "bridge")
		app := namedContainer("app", "container:vpn", containerfixture.WithLinks([]string{"/db:/app/db"}))
		plan := []*container.Container{vpn, db}

		got := Rebind(newTestLogger(t), testGraph(t, plan, []*container.Container{app}),
			plan, []*container.Container{app}, updateParams.Params{}, nil)

		assert.Equal(t, []string{"vpn", "db", "app"}, containerNames(got))
	})

	// A container is placed only once every container it needs is placed,
	// also when one of them was still waiting for its own dependencies.
	t.Run("places a dependent after a dependency that waited", func(t *testing.T) {
		t.Parallel()

		vpn := namedContainer("vpn", "bridge")
		db := namedContainer("db", "bridge")
		app := namedContainer("app", "container:vpn", containerfixture.WithLinks([]string{"/metrics:/app/metrics"}))
		metrics := namedContainer("metrics", "container:db")
		agent := namedContainer("agent", "container:db", containerfixture.WithLinks([]string{"/app:/agent/app"}))
		plan := []*container.Container{vpn, db}
		candidates := []*container.Container{app, metrics, agent}

		got := Rebind(newTestLogger(t), testGraph(t, plan, candidates), plan, candidates, updateParams.Params{}, nil)

		assert.Equal(t, []string{"vpn", "db", "metrics", "app", "agent"}, containerNames(got))
	})

	// A monitor-only container is in the graph, so its labeled dependencies
	// order it too.
	t.Run("places a dependent after its dependencies in the graph", func(t *testing.T) {
		t.Parallel()

		vpn := namedContainer("vpn", "bridge")
		db := namedContainer("db", "bridge")
		app := namedContainer("app", "container:vpn",
			containerfixture.WithLabels(map[string]string{labels.DependsOn: "db"}))
		plan := []*container.Container{vpn, db}

		got := Rebind(newTestLogger(t), testGraph(t, []*container.Container{vpn, db, app}, nil),
			plan, []*container.Container{app}, updateParams.Params{}, nil)

		assert.Equal(t, []string{"vpn", "db", "app"}, containerNames(got))
	})

	// The plan's sort cannot see a link to a container outside it, so a
	// container of the plan that joins a rebound container moves after it.
	t.Run("places a container of the plan after the rebound container it joins", func(t *testing.T) {
		t.Parallel()

		gateway := namedContainer("gateway", "bridge")
		proxy := namedContainer("proxy", "container:gateway")
		app := namedContainer("app", "container:proxy")
		plan := []*container.Container{app, gateway}

		got := Rebind(newTestLogger(t), testGraph(t, plan, []*container.Container{proxy}),
			plan, []*container.Container{proxy}, updateParams.Params{}, nil)

		assert.Equal(t, []string{"gateway", "proxy", "app"}, containerNames(got))
		assert.True(t, proxy.IsRebinding())
		assert.False(t, app.IsRebinding())
	})

	// A rolling restart recreates a container of the plan with the container
	// whose namespace it joins, so it moves behind that container.
	t.Run("places a container of the plan behind the container of the plan it joins", func(t *testing.T) {
		t.Parallel()

		vpn := namedContainer("vpn", "bridge")
		db := namedContainer("db", "bridge")
		app := namedContainer("app", "container:vpn")
		plan := []*container.Container{vpn, db, app}

		got := Rebind(newTestLogger(t), testGraph(t, plan, nil), plan, nil, updateParams.Params{}, nil)

		assert.Equal(t, []string{"vpn", "app", "db"}, containerNames(got))
		assert.False(t, app.IsRebinding())
	})

	// Watchtower's self-update hands over to a new process, so its container
	// restarts last even when it joins another container of the plan.
	t.Run("keeps a Watchtower container of the plan last", func(t *testing.T) {
		t.Parallel()

		vpn := namedContainer("vpn", "bridge")
		db := namedContainer("db", "bridge")
		watchtower := namedContainer("watchtower", "container:vpn",
			containerfixture.WithLabels(map[string]string{labels.Watchtower: "true"}))
		plan := []*container.Container{vpn, db, watchtower}

		got := Rebind(newTestLogger(t), testGraph(t, plan, nil), plan, nil, updateParams.Params{}, nil)

		assert.Equal(t, []string{"vpn", "db", "watchtower"}, containerNames(got))
	})

	// The scan keeps a network container's ID when it cannot inspect the
	// container, an ID that is gone once the container is recreated.
	t.Run("names the recreated container in the network mode", func(t *testing.T) {
		t.Parallel()

		vpn := namedContainer("vpn", "bridge")
		planned := namedContainer("planned", "container:vpn-id")
		rebound := namedContainer("rebound", "container:vpn-id")
		plan := []*container.Container{vpn, planned}

		Rebind(newTestLogger(t), testGraph(t, plan, []*container.Container{rebound}),
			plan, []*container.Container{rebound}, updateParams.Params{}, nil)

		assert.Equal(t, "vpn", planned.NetworkContainer())
		assert.Equal(t, "vpn", rebound.NetworkContainer())
	})

	t.Run("leaves out other containers", func(t *testing.T) {
		t.Parallel()

		vpn := namedContainer("vpn", "bridge")
		other := namedContainer("other", "container:db")
		watchtower := namedContainer("watchtower", "container:vpn",
			containerfixture.WithLabels(map[string]string{labels.Watchtower: "true"}))
		skipped := namedContainer("skipped", "container:vpn")
		planned := namedContainer("planned", "container:vpn")
		plan := []*container.Container{vpn, planned}

		got := Rebind(newTestLogger(t), testGraph(t, plan, nil),
			plan,
			[]*container.Container{other, watchtower, skipped, planned},
			updateParams.Params{},
			map[container.ContainerID]struct{}{skipped.ID(): {}},
		)

		assert.Equal(t, []string{"vpn", "planned"}, containerNames(got))
		assert.False(t, other.IsRebinding())
		assert.False(t, watchtower.IsRebinding())
		assert.False(t, skipped.IsRebinding())
		assert.False(t, planned.IsRebinding())
	})

	// The session's self-update replaces its own container even when the
	// session does not monitor it. The container comes last, since the
	// self-update hands over to a new process.
	t.Run("rebinds the session's own Watchtower container last", func(t *testing.T) {
		t.Parallel()

		vpn := namedContainer("vpn", "bridge")
		db := namedContainer("db", "bridge")
		watchtower := namedContainer("watchtower", "container:vpn",
			containerfixture.WithLabels(map[string]string{labels.Watchtower: "true"}))
		plan := []*container.Container{vpn, db}

		got := Rebind(newTestLogger(t), testGraph(t, plan, nil), plan, []*container.Container{watchtower},
			updateParams.Params{CurrentContainerID: watchtower.ID()}, nil)

		assert.Equal(t, []string{"vpn", "db", "watchtower"}, containerNames(got))
		assert.True(t, watchtower.IsRebinding())
	})

	// Without a network after the VPN container stops, the process could not
	// finish the session over a TCP connection to the daemon.
	t.Run("leaves the session's own Watchtower container with a TCP Docker host", func(t *testing.T) {
		t.Parallel()

		vpn := namedContainer("vpn", "bridge")
		watchtower := namedContainer("watchtower", "container:vpn",
			containerfixture.WithLabels(map[string]string{labels.Watchtower: "true"}))
		plan := []*container.Container{vpn}
		params := updateParams.Params{
			CurrentContainerID: watchtower.ID(),
			Docker:             dockerConfig.Docker{Host: "tcp://socket-proxy:2375"},
		}

		got := Rebind(newTestLogger(t), testGraph(t, plan, nil), plan, []*container.Container{watchtower}, params, nil)

		assert.Equal(t, []string{"vpn"}, containerNames(got))
		assert.False(t, watchtower.IsRebinding())
	})

	t.Run("rebinds the session's own Watchtower container through a chain", func(t *testing.T) {
		t.Parallel()

		vpn := namedContainer("vpn", "bridge")
		proxy := namedContainer("proxy", "container:vpn")
		watchtower := namedContainer("watchtower", "container:proxy",
			containerfixture.WithLabels(map[string]string{labels.Watchtower: "true"}))
		plan := []*container.Container{vpn}
		candidates := []*container.Container{watchtower, proxy}

		got := Rebind(newTestLogger(t), testGraph(t, plan, nil), plan, candidates,
			updateParams.Params{CurrentContainerID: watchtower.ID()}, nil)

		assert.Equal(t, []string{"vpn", "proxy", "watchtower"}, containerNames(got))
		assert.True(t, watchtower.IsRebinding())
	})

	// The self-update replaces Watchtower's container after this process
	// hands over, too late to recreate a container against the replacement.
	t.Run("leaves the containers that join a Watchtower container", func(t *testing.T) {
		t.Parallel()

		watchtower := namedContainer("watchtower", "bridge",
			containerfixture.WithLabels(map[string]string{labels.Watchtower: "true"}))
		app := namedContainer("app", "container:watchtower")
		plan := []*container.Container{watchtower}

		got := Rebind(newTestLogger(t), testGraph(t, plan, nil), plan, []*container.Container{app}, updateParams.Params{}, nil)

		assert.Equal(t, []string{"watchtower"}, containerNames(got))
		assert.False(t, app.IsRebinding())
	})
}

// TestExcludeHeld verifies which plan containers a running container outside
// the plan holds by joining its network or by a legacy link, and which
// rebinding containers leave the plan with them.
func TestExcludeHeld(t *testing.T) {
	t.Parallel()

	restarting := containerfixture.WithContainerState(dockerContainer.State{Status: "restarting", Restarting: true})

	t.Run("keeps a container that a running network dependent outside the plan joins", func(t *testing.T) {
		t.Parallel()

		vpn := namedContainer("vpn", "bridge")
		db := namedContainer("db", "bridge")
		job := namedContainer("job", "container:vpn")
		plan := []*container.Container{vpn, db}

		kept, got := ExcludeHeld(testGraph(t, plan, nil), plan, []*container.Container{vpn, db, job}, nil, nil)

		assert.Equal(t, []string{"db"}, containerNames(kept))
		assert.Equal(t, []string{"vpn by job"}, heldReasons(got))
		assert.Equal(t, []string{"vpn", "db"}, containerNames(plan), "the plan passed in is unchanged")
	})

	t.Run("keeps a container that a running container outside the plan links to", func(t *testing.T) {
		t.Parallel()

		db := namedContainer("db", "bridge")
		reader := namedContainer("reader", "bridge", containerfixture.WithLinks([]string{"/db:/reader/db"}))
		reader.SetRebinding(true)

		job := namedContainer("job", "bridge", containerfixture.WithLinks([]string{"/db:/job/db"}))
		plan := []*container.Container{db, reader}

		kept, got := ExcludeHeld(testGraph(t, []*container.Container{db}, []*container.Container{reader, job}),
			plan, []*container.Container{db, reader, job}, nil, nil)

		assert.Empty(t, kept, "the rebinding container that links to db leaves the plan with it")
		assert.Equal(t, []string{"db by job"}, heldReasons(got))
		assert.False(t, reader.IsRebinding())
	})

	t.Run("counts a restarting dependent as running", func(t *testing.T) {
		t.Parallel()

		vpn := namedContainer("vpn", "bridge")
		job := namedContainer("job", "container:vpn", restarting)

		kept, got := ExcludeHeld(testGraph(t, []*container.Container{vpn}, nil), []*container.Container{vpn}, []*container.Container{vpn, job}, nil, nil)

		assert.Empty(t, kept)
		assert.Equal(t, []string{"vpn by job"}, heldReasons(got))
	})

	t.Run("a stopped dependent holds nothing", func(t *testing.T) {
		t.Parallel()

		vpn := namedContainer("vpn", "bridge")
		job := namedContainer("job", "container:vpn", stopped)

		kept, got := ExcludeHeld(testGraph(t, []*container.Container{vpn}, nil), []*container.Container{vpn}, []*container.Container{vpn, job}, nil, nil)

		assert.Equal(t, []string{"vpn"}, containerNames(kept))
		assert.Empty(t, got)
	})

	t.Run("a dependent in the plan holds nothing", func(t *testing.T) {
		t.Parallel()

		vpn := namedContainer("vpn", "bridge")
		app := namedContainer("app", "container:vpn")
		app.SetRebinding(true)
		plan := []*container.Container{vpn, app}

		kept, got := ExcludeHeld(testGraph(t, plan, nil), plan, plan, nil, nil)

		assert.Equal(t, []string{"vpn", "app"}, containerNames(kept))
		assert.Empty(t, got)
		assert.True(t, app.IsRebinding())
	})

	t.Run("takes the rebinding containers that join a held container with it", func(t *testing.T) {
		t.Parallel()

		vpn := namedContainer("vpn", "bridge")
		proxy := namedContainer("proxy", "container:vpn")
		proxy.SetRebinding(true)

		app := namedContainer("app", "container:proxy")
		app.SetRebinding(true)

		db := namedContainer("db", "bridge")
		job := namedContainer("job", "container:vpn")
		plan := []*container.Container{vpn, proxy, app, db}

		kept, got := ExcludeHeld(testGraph(t, plan, nil), plan, []*container.Container{vpn, proxy, app, db, job}, nil, nil)

		assert.Equal(t, []string{"db"}, containerNames(kept))
		assert.Equal(t, []string{"vpn by job"}, heldReasons(got))
		assert.False(t, proxy.IsRebinding())
		assert.False(t, app.IsRebinding())
	})

	t.Run("a held rebinding container holds the container it joins", func(t *testing.T) {
		t.Parallel()

		vpn := namedContainer("vpn", "bridge")
		proxy := namedContainer("proxy", "container:vpn")
		proxy.SetRebinding(true)

		job := namedContainer("job", "container:proxy")
		plan := []*container.Container{vpn, proxy}

		kept, got := ExcludeHeld(testGraph(t, plan, nil), plan, []*container.Container{vpn, proxy, job}, nil, nil)

		assert.Empty(t, kept)
		assert.Equal(t, []string{"vpn by proxy"}, heldReasons(got),
			"only the container that was not rebinding is reported")
		assert.False(t, proxy.IsRebinding())
	})

	t.Run("a held rebinding container holds the container it takes volumes from", func(t *testing.T) {
		t.Parallel()

		vpn := namedContainer("vpn", "bridge")
		db := namedContainer("db", "bridge")
		proxy := namedContainer("proxy", "container:vpn", containerfixture.WithVolumesFrom([]string{"db"}))
		proxy.SetRebinding(true)

		job := namedContainer("job", "container:proxy")
		plan := []*container.Container{vpn, db, proxy}

		kept, got := ExcludeHeld(testGraph(t, []*container.Container{vpn, db}, []*container.Container{proxy, job}),
			plan, []*container.Container{vpn, db, proxy, job}, nil, nil)

		assert.Empty(t, kept)
		assert.ElementsMatch(t, []string{"vpn by proxy", "db by proxy"}, heldReasons(got))
	})

	t.Run("a stale container that joins a held one stays in the plan", func(t *testing.T) {
		t.Parallel()

		vpn := namedContainer("vpn", "bridge")
		app := namedContainer("app", "container:vpn")
		job := namedContainer("job", "container:vpn")
		plan := []*container.Container{vpn, app}

		kept, got := ExcludeHeld(testGraph(t, plan, nil), plan, []*container.Container{vpn, app, job}, nil, nil)

		assert.Equal(t, []string{"app"}, containerNames(kept))
		assert.Equal(t, []string{"vpn by job"}, heldReasons(got))
	})

	t.Run("a dependent that started after the listing holds a container", func(t *testing.T) {
		t.Parallel()

		vpn := namedContainer("vpn", "bridge")
		db := namedContainer("db", "bridge")
		reader := namedContainer("reader", "container:db", stopped)
		app := namedContainer("app", "container:vpn", stopped)
		web := namedContainer("web", "bridge")
		plan := []*container.Container{vpn, db, reader}

		// The plan recreates the reader, so it doesn't hold db.
		kept, got := ExcludeHeld(testGraph(t, plan, nil), plan, plan, []*container.Container{app, web, reader}, nil)

		assert.Equal(t, []string{"db", "reader"}, containerNames(kept))
		assert.Equal(t, []string{"vpn by app"}, heldReasons(got))
	})

	t.Run("a dependent without a host config holds every container that isn't rebinding", func(t *testing.T) {
		t.Parallel()

		vpn := namedContainer("vpn", "bridge")
		db := namedContainer("db", "bridge")
		reader := namedContainer("reader", "container:db")
		torrent := namedContainer("torrent", "container:replaced")
		plan := []*container.Container{vpn, db, reader, torrent}

		// The reader needs db, which stays in place. The torrent container has
		// already lost the network of a replaced container.
		reader.SetRebinding(true)
		torrent.SetRebinding(true)

		unknown := container.NewContainer(nil, &dockerContainer.InspectResponse{ID: "web-id", Name: "/web"}, nil)

		kept, got := ExcludeHeld(testGraph(t, plan, nil), plan, plan, []*container.Container{unknown}, nil)

		assert.Equal(t, []string{"torrent"}, containerNames(kept))
		assert.Equal(t, []string{"vpn by web", "db by web"}, heldReasons(got))
		assert.False(t, reader.IsRebinding())
	})
}

// TestHold verifies which containers a dependent that is not recreated holds,
// including the restarting containers a held container depends on.
func TestHold(t *testing.T) {
	t.Parallel()

	jobRun := containerfixture.WithLabels(map[string]string{labels.JobID: "backup"})

	t.Run("holds a stale container a running job run joins", func(t *testing.T) {
		t.Parallel()

		vpn := namedContainer("vpn", "bridge")
		vpn.SetStale(true)

		monitored := []*container.Container{vpn}
		job := namedContainer("job", "container:vpn", jobRun)
		all := []*container.Container{vpn, job}

		got := Hold(newTestLogger(t), testGraph(t, monitored, []*container.Container{job}),
			all, monitored, updateParams.Params{}, nil, nil, all, runningOf(all), nil, nil)

		assert.Equal(t, []string{"vpn by job"}, heldReasons(got))
	})

	t.Run("a held container holds the restarting container it links to", func(t *testing.T) {
		t.Parallel()

		db := namedContainer("db", "bridge")
		db.SetStale(true)

		vpn := namedContainer("vpn", "bridge", containerfixture.WithLinks([]string{"/db:/vpn/db"}))
		monitored := []*container.Container{db, vpn}
		job := namedContainer("job", "container:vpn", jobRun)
		all := []*container.Container{db, vpn, job}

		got := Hold(newTestLogger(t), testGraph(t, monitored, []*container.Container{job}),
			all, monitored, updateParams.Params{}, nil, nil, all, runningOf(all), nil, nil)

		assert.Equal(t, []string{"vpn by job", "db by vpn"}, heldReasons(got))
	})

	t.Run("a container that is not recreated holds the container it joins", func(t *testing.T) {
		t.Parallel()

		vpn := namedContainer("vpn", "bridge")
		build := namedContainer("build", "container:vpn")

		for _, c := range []*container.Container{vpn, build} {
			c.SetStale(true)
		}

		monitored := []*container.Container{vpn, build}

		got := Hold(newTestLogger(t), testGraph(t, monitored, nil),
			monitored, monitored, updateParams.Params{}, nil,
			map[container.ContainerID]struct{}{build.ID(): {}}, monitored, runningOf(monitored), nil, nil)

		assert.Equal(t, []string{"vpn by build"}, heldReasons(got))
	})

	t.Run("a held replica holds the rest of its service and what they depend on", func(t *testing.T) {
		t.Parallel()

		db := namedContainer("db", "bridge")
		first := namedContainer("api-1", "bridge", containerfixture.WithLinks([]string{"/db:/api-1/db"}))
		second := namedContainer("api-2", "bridge")

		for _, c := range []*container.Container{db, first, second} {
			c.SetStale(true)
		}

		monitored := []*container.Container{db, first, second}
		job := namedContainer("job", "container:api-2", jobRun)
		all := []*container.Container{db, first, second, job}
		replicas := map[container.ContainerID][]*container.Container{first.ID(): {second}, second.ID(): {first}}

		got := Hold(newTestLogger(t), testGraph(t, monitored, []*container.Container{job}),
			all, monitored, updateParams.Params{}, nil, nil, all, runningOf(all), nil, replicas)

		assert.Equal(t, []Held{
			{Container: second, Dependent: job, Replica: nil, Missing: ""},
			{Container: first, Dependent: job, Replica: second, Missing: ""},
			{Container: db, Dependent: first, Replica: nil, Missing: ""},
		}, got)
	})

	t.Run("an unmonitored replica holds the monitored one without being reported", func(t *testing.T) {
		t.Parallel()

		first := namedContainer("api-1", "bridge")
		first.SetStale(true)

		second := namedContainer("api-2", "bridge")
		monitored := []*container.Container{first}
		job := namedContainer("job", "container:api-2", jobRun)
		all := []*container.Container{first, second, job}
		replicas := map[container.ContainerID][]*container.Container{first.ID(): {second}}

		got := Hold(newTestLogger(t), testGraph(t, monitored, []*container.Container{second, job}),
			all, monitored, updateParams.Params{}, nil, nil, all, runningOf(all), nil, replicas)

		assert.Equal(t, []Held{{Container: first, Dependent: job, Replica: second, Missing: ""}}, got)
	})

	t.Run("a dependent of an unmonitored replica that can be rebound holds nothing", func(t *testing.T) {
		t.Parallel()

		first := namedContainer("api-1", "bridge")
		first.SetStale(true)

		second := namedContainer("api-2", "bridge")
		monitored := []*container.Container{first}
		sidecar := namedContainer("sidecar", "container:api-2")
		all := []*container.Container{first, second, sidecar}
		replicas := map[container.ContainerID][]*container.Container{first.ID(): {second}}

		got := Hold(newTestLogger(t), testGraph(t, monitored, []*container.Container{second, sidecar}),
			all, monitored, updateParams.Params{}, nil, nil, all, runningOf(all), nil, replicas)

		assert.Empty(t, got)
	})

	t.Run("a Watchtower container the session may not recreate holds the container it joins", func(t *testing.T) {
		t.Parallel()

		vpn := namedContainer("vpn", "bridge")
		vpn.SetStale(true)

		watchtower := namedContainer("watchtower", "container:vpn",
			containerfixture.WithLabels(map[string]string{labels.Watchtower: "true"}))
		monitored := []*container.Container{vpn, watchtower}

		got := Hold(newTestLogger(t), testGraph(t, monitored, nil),
			monitored, monitored, updateParams.Params{SkipSelfUpdate: true}, nil, nil, monitored, runningOf(monitored), nil, nil)

		assert.Equal(t, []string{"vpn by watchtower"}, heldReasons(got))
	})

	t.Run("the session's own unmonitored Watchtower container holds nothing", func(t *testing.T) {
		t.Parallel()

		vpn := namedContainer("vpn", "bridge")
		vpn.SetStale(true)

		monitored := []*container.Container{vpn}
		watchtower := namedContainer("watchtower", "container:vpn",
			containerfixture.WithLabels(map[string]string{labels.Watchtower: "true"}))
		all := []*container.Container{vpn, watchtower}

		got := Hold(newTestLogger(t), testGraph(t, monitored, []*container.Container{watchtower}),
			all, monitored, updateParams.Params{CurrentContainerID: watchtower.ID()}, nil, nil, all, runningOf(all), nil, nil)

		assert.Empty(t, got)
	})

	t.Run("holds nothing when every dependent restarts too", func(t *testing.T) {
		t.Parallel()

		vpn := namedContainer("vpn", "bridge")
		vpn.SetStale(true)

		monitored := []*container.Container{vpn}
		app := namedContainer("app", "container:vpn")
		all := []*container.Container{vpn, app}

		got := Hold(newTestLogger(t), testGraph(t, monitored, []*container.Container{app}),
			all, monitored, updateParams.Params{}, nil, nil, all, runningOf(all), nil, nil)

		assert.Empty(t, got)
		assert.False(t, app.IsRebinding(), "the hold clears the rebinding marks it sets")
	})
}

// TestHold_neededNotRunning verifies which containers stay in place because a
// container that they need to start doesn't run.
func TestHold_neededNotRunning(t *testing.T) {
	t.Parallel()

	crashing := containerfixture.WithContainerState(
		dockerContainer.State{Status: dockerContainer.StateRestarting, Running: true, Restarting: true},
	)
	linked := containerfixture.WithLinks([]string{"/vpn:/app/vpn"})
	revive := updateParams.Params{ReviveStopped: true}

	tests := []struct {
		name string
		// stale and current hold the listed containers with and without an update.
		stale, current []*container.Container
		// running holds the containers outside the listing that run.
		running []*container.Container
		params  updateParams.Params
		// compose names the containers that Compose recreates.
		compose []string
		// want names each container that waits and the one that it lacks.
		want []string
	}{
		{
			name:    "a revived container waits for its stopped network",
			stale:   []*container.Container{namedContainer("app", "container:vpn", stopped)},
			current: []*container.Container{namedContainer("vpn", "bridge", stopped)},
			params:  revive,
			want:    []string{"app needs vpn"},
		},
		{
			name:    "a stopped container that stays stopped doesn't wait",
			stale:   []*container.Container{namedContainer("app", "container:vpn", stopped)},
			current: []*container.Container{namedContainer("vpn", "bridge", stopped)},
		},
		{
			name: "a network revived in the same session counts",
			stale: []*container.Container{
				namedContainer("vpn", "bridge", stopped),
				namedContainer("app", "container:vpn", stopped),
			},
			params: revive,
		},
		{
			name:    "a running container waits for its stopped network",
			stale:   []*container.Container{namedContainer("app", "container:vpn")},
			current: []*container.Container{namedContainer("vpn", "bridge", stopped)},
			want:    []string{"app needs vpn"},
		},
		{
			name:    "a running container waits for its crashing network",
			stale:   []*container.Container{namedContainer("app", "container:vpn")},
			current: []*container.Container{namedContainer("vpn", "bridge", crashing)},
			want:    []string{"app needs vpn"},
		},
		{
			name:  "a running container waits for its removed network",
			stale: []*container.Container{namedContainer("app", "container:removed-id")},
			want:  []string{"app needs removed-id"},
		},
		{
			name:    "a running container waits for its stopped link",
			stale:   []*container.Container{namedContainer("app", "bridge", linked)},
			current: []*container.Container{namedContainer("vpn", "bridge", stopped)},
			want:    []string{"app needs vpn"},
		},
		{
			name:    "a running network outside the listing counts",
			stale:   []*container.Container{namedContainer("app", "container:vpn")},
			running: []*container.Container{namedContainer("vpn", "bridge")},
		},
		{
			name: "a container that needs a waiting one waits too",
			stale: []*container.Container{
				namedContainer("app", "container:vpn", stopped),
				namedContainer("web", "bridge", stopped, containerfixture.WithLinks([]string{"/app:/web/app"})),
			},
			current: []*container.Container{namedContainer("vpn", "bridge", stopped)},
			params:  revive,
			want:    []string{"app needs vpn", "web needs app"},
		},
		{
			name:    "no container waits when none is started again",
			stale:   []*container.Container{namedContainer("app", "container:vpn")},
			current: []*container.Container{namedContainer("vpn", "bridge", stopped)},
			params:  updateParams.Params{NoRestart: true},
		},
		{
			name:    "a container that Compose recreates doesn't wait",
			stale:   []*container.Container{namedContainer("app", "container:vpn")},
			current: []*container.Container{namedContainer("vpn", "bridge", stopped)},
			compose: []string{"app"},
		},
		{
			name: "a stopped container that Compose starts counts",
			stale: []*container.Container{
				namedContainer("vpn", "bridge", stopped),
				namedContainer("app", "container:vpn"),
			},
			compose: []string{"vpn"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			for _, c := range tt.stale {
				c.SetStale(true)
			}

			all := slices.Concat(tt.stale, tt.current)

			replicas := make(map[container.ContainerID][]*container.Container)
			for _, name := range tt.compose {
				replicas[container.ContainerID(name+"-id")] = nil
			}

			held := Hold(newTestLogger(t), testGraph(t, all, nil), all, all, tt.params, nil, nil, all,
				slices.Concat(runningOf(all), tt.running), nil, replicas)

			assert.ElementsMatch(t, tt.want, heldReasons(held))
		})
	}
}

// TestHold_neededNotRunningKeepsOthers verifies what happens to an updated
// container when another one needs both it and a stopped container. A running
// one keeps the updated container in place, since it couldn't start again. A
// stopped one doesn't, since a rebind leaves it stopped.
func TestHold_neededNotRunningKeepsOthers(t *testing.T) {
	t.Parallel()

	linked := containerfixture.WithLinks([]string{"/db:/app/db"})

	for _, tt := range []struct {
		name string
		app  *container.Container
		want []string
	}{
		{name: "running", app: namedContainer("app", "container:vpn", linked), want: []string{"app needs db", "vpn by app"}},
		{name: "stopped", app: namedContainer("app", "container:vpn", linked, stopped)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			vpn := namedContainer("vpn", "bridge")
			vpn.SetStale(true)

			monitored := []*container.Container{vpn}
			unmonitored := []*container.Container{tt.app, namedContainer("db", "bridge", stopped)}
			all := slices.Concat(monitored, unmonitored)

			held := Hold(newTestLogger(t), testGraph(t, monitored, unmonitored),
				all, monitored, updateParams.Params{}, nil, nil, all, runningOf(all), nil, nil)

			assert.ElementsMatch(t, tt.want, heldReasons(held))
			assert.False(t, tt.app.IsRebinding(), "the hold clears the rebinding marks it sets")
		})
	}
}

// TestHold_neededNotRunningStoppedBetween verifies that a running container
// keeps its stopped link target in place along with the updated container
// whose network that target joins. Rebinding the target would stop the running
// container, which couldn't start again.
func TestHold_neededNotRunningStoppedBetween(t *testing.T) {
	t.Parallel()

	vpn := namedContainer("vpn", "bridge")
	app := namedContainer("app", "container:vpn", stopped, containerfixture.WithLinks([]string{"/db:/app/db"}))

	for _, c := range []*container.Container{vpn, app} {
		c.SetStale(true)
	}

	all := []*container.Container{
		vpn, app,
		namedContainer("db", "bridge", stopped),
		namedContainer("web", "bridge", containerfixture.WithLinks([]string{"/app:/web/app"})),
	}

	held := Hold(newTestLogger(t), testGraph(t, all, nil), all, all,
		updateParams.Params{ReviveStopped: true}, nil, nil, all, runningOf(all), nil, nil)

	assert.Equal(t, []string{"app needs db", "web needs app", "vpn by app"}, heldReasons(held))
}

// TestHold_neededNotRunningLeftStopped verifies that a container left stopped
// waits and isn't rebound when the session updates the container that it needs
// without starting it.
func TestHold_neededNotRunningLeftStopped(t *testing.T) {
	t.Parallel()

	vpn := namedContainer("vpn", "bridge", stopped)
	vpn.SetStale(true)

	app := namedContainer("app", "container:vpn", stopped)
	app.SetLeftStopped(true)

	all := []*container.Container{vpn, app}

	held := Hold(newTestLogger(t), testGraph(t, all, nil), all, all, updateParams.Params{}, nil, nil, all, runningOf(all), nil, nil)

	require.Equal(t, []string{"app needs vpn"}, heldReasons(held))
	assert.False(t, held[0].MayRebind(), "a rebind would try to start the container")
	assert.False(t, app.IsRebinding(), "the hold clears the rebinding marks it sets")
}

// TestHeld_MayRebind verifies that a running container that waits may be rebound
// unless its current configuration needs the missing container too. A stopped
// one may be rebound unless an earlier session left it stopped.
func TestHeld_MayRebind(t *testing.T) {
	t.Parallel()

	joinsIPC := namedContainer("app", "bridge")
	joinsIPC.ContainerInfo().HostConfig.IpcMode = "container:vpn-id"

	leftStopped := namedContainer("app", "container:vpn", stopped)
	leftStopped.SetLeftStopped(true)

	for _, tt := range []struct {
		name    string
		c       *container.Container
		missing string
		want    bool
	}{
		{name: "kept for a dependent", c: namedContainer("app", "bridge")},
		{name: "running and needs it", c: namedContainer("app", "container:vpn"), missing: "vpn"},
		{name: "running and only the replacement needs it", c: namedContainer("app", "container:proxy"), missing: "vpn", want: true},
		{name: "running in an IPC namespace", c: joinsIPC, missing: "vpn"},
		{name: "stopped", c: namedContainer("app", "container:vpn", stopped), missing: "vpn", want: true},
		{name: "left stopped", c: leftStopped, missing: "vpn"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			assert.Equal(t, tt.want, Held{Container: tt.c, Dependent: nil, Replica: nil, Missing: tt.missing}.MayRebind())
		})
	}
}

// TestHold_neededNotRunningReplica verifies that a service doesn't wait for a
// stopped container that an unmonitored replica needs, since Compose recreates
// that replica. This includes a replica with an update of its own.
func TestHold_neededNotRunningReplica(t *testing.T) {
	t.Parallel()

	for _, stale := range []bool{false, true} {
		t.Run(fmt.Sprintf("stale=%t", stale), func(t *testing.T) {
			t.Parallel()

			first := namedContainer("api-1", "bridge")
			first.SetStale(true)

			second := namedContainer("api-2", "container:vpn")
			second.SetStale(stale)

			vpn := namedContainer("vpn", "bridge", stopped)
			monitored := []*container.Container{first}
			unmonitored := []*container.Container{second, vpn}
			all := slices.Concat(monitored, unmonitored)
			replicas := map[container.ContainerID][]*container.Container{first.ID(): {second}}

			assert.Empty(t, Hold(newTestLogger(t), testGraph(t, monitored, unmonitored),
				all, monitored, updateParams.Params{}, nil, nil, all, runningOf(all), nil, replicas))
		})
	}
}

// TestKeepRunning verifies which containers must not restart because of a
// running container that can't be rebound to them.
func TestKeepRunning(t *testing.T) {
	t.Parallel()

	jobRun := containerfixture.WithLabels(map[string]string{labels.JobID: "backup"})
	watchtower := containerfixture.WithLabels(map[string]string{labels.Watchtower: "true"})
	restarting := containerfixture.WithContainerState(dockerContainer.State{Status: "restarting", Restarting: true})

	tests := []struct {
		name string
		// dependent is the container that joins the network of proxy, which
		// joins the network of vpn.
		dependent *container.Container
		params    updateParams.Params
		excluded  map[container.ContainerID]struct{}
		want      map[container.ContainerID]struct{}
	}{
		{
			name:      "running job run",
			dependent: namedContainer("job", "container:proxy", jobRun),
			want:      map[container.ContainerID]struct{}{"proxy-id": {}, "vpn-id": {}},
		},
		{
			name:      "restarting job run",
			dependent: namedContainer("job", "container:proxy", jobRun, restarting),
			want:      map[container.ContainerID]struct{}{"proxy-id": {}, "vpn-id": {}},
		},
		{
			name:      "finished job run",
			dependent: namedContainer("job", "container:proxy", jobRun, stopped),
			want:      map[container.ContainerID]struct{}{},
		},
		{
			name:      "excluded container",
			dependent: namedContainer("held", "container:proxy"),
			excluded:  map[container.ContainerID]struct{}{"held-id": {}},
			want:      map[container.ContainerID]struct{}{"proxy-id": {}, "vpn-id": {}},
		},
		{
			name:      "Watchtower container that the session doesn't replace",
			dependent: namedContainer("watchtower", "container:proxy", watchtower),
			want:      map[container.ContainerID]struct{}{"proxy-id": {}, "vpn-id": {}},
		},
		{
			name:      "Watchtower container that the self-update replaces",
			dependent: namedContainer("watchtower", "container:proxy", watchtower),
			params:    updateParams.Params{CurrentContainerID: "watchtower-id"},
			want:      map[container.ContainerID]struct{}{},
		},
		{
			name:      "container that can be rebound",
			dependent: namedContainer("app", "container:proxy"),
			want:      map[container.ContainerID]struct{}{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			candidates := []*container.Container{
				namedContainer("vpn", "bridge"),
				namedContainer("proxy", "container:vpn"),
				namedContainer("other", "container:vpn"),
				tt.dependent,
			}

			assert.Equal(t, tt.want, KeepRunning(candidates, tt.params, tt.excluded))
		})
	}
}

// TestKeepNamespaces verifies which containers stay in place because a running
// container uses their IPC or PID namespace. The proxy container joins the
// network of vpn, and app joins the network of proxy.
func TestKeepNamespaces(t *testing.T) {
	t.Parallel()

	ipcOf := func(name string) containerfixture.Update { return containerfixture.WithIPC("container:"+name, 0) }
	pidOf := func(name string) containerfixture.Update {
		return func(c *dockerContainer.InspectResponse, _ *dockerImage.InspectResponse) {
			c.HostConfig.PidMode = dockerContainer.PidMode("container:" + name)
		}
	}

	vpn := namedContainer("vpn", "bridge")
	proxy := namedContainer("proxy", "container:vpn-id")
	app := namedContainer("app", "container:proxy-id")
	linked := namedContainer("linked", "bridge", containerfixture.WithLinks([]string{"/vpn:/linked/vpn"}))

	tests := []struct {
		name      string
		user      *container.Container
		recreated []*container.Container
		want      []container.ContainerID
	}{
		{name: "IPC namespace in use", user: namedContainer("reader", "bridge", ipcOf("proxy-id")), want: []container.ContainerID{"proxy-id"}},
		{name: "PID namespace in use", user: namedContainer("debugger", "bridge", pidOf("proxy")), want: []container.ContainerID{"proxy-id"}},
		{name: "user doesn't run", user: namedContainer("reader", "bridge", ipcOf("proxy-id"), stopped)},
		{name: "network in use", user: namedContainer("reader", "container:proxy-id")},
		{
			name:      "network provider is recreated",
			user:      namedContainer("reader", "bridge", ipcOf("proxy-id")),
			recreated: []*container.Container{vpn},
		},
		{
			name:      "network provider is rebound to a recreated container",
			user:      namedContainer("reader", "bridge", ipcOf("app-id")),
			recreated: []*container.Container{vpn},
		},
		{
			name:      "linked container is recreated",
			user:      namedContainer("reader", "bridge", ipcOf("linked-id")),
			recreated: []*container.Container{vpn},
		},
		{
			name:      "another container is recreated",
			user:      namedContainer("reader", "bridge", ipcOf("proxy-id")),
			recreated: []*container.Container{app},
			want:      []container.ContainerID{"proxy-id"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got := KeepNamespaces(tt.recreated, []*container.Container{vpn, proxy, app, linked, tt.user})
			assert.ElementsMatch(t, tt.want, slices.Collect(maps.Keys(got)))
		})
	}
}
