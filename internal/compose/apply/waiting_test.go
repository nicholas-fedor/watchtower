package apply

import (
	"cmp"
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/docker/compose/v5/pkg/api"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	composeTypes "github.com/compose-spec/compose-go/v2/types"
	cerrdefs "github.com/containerd/errdefs"
	dockerContainer "github.com/moby/moby/api/types/container"
	dockerNetwork "github.com/moby/moby/api/types/network"
	dockerClient "github.com/moby/moby/client"

	mockCompose "github.com/nicholas-fedor/watchtower/internal/compose/apply/mocks"
	composeProject "github.com/nicholas-fedor/watchtower/internal/compose/project"
	"github.com/nicholas-fedor/watchtower/internal/container"
	mockContainer "github.com/nicholas-fedor/watchtower/internal/container/mocks"
)

// TestWaitingServices verifies which services wait for the container vpn and
// that the ones that don't name it as a needed container can start.
func TestWaitingServices(t *testing.T) {
	t.Parallel()

	stopped := dockerContainer.State{Status: dockerContainer.StateExited}
	joins := composeTypes.ServiceConfig{NetworkMode: "container:vpn"}
	dependsOnDB := composeTypes.ServiceConfig{
		NetworkMode: "container:vpn",
		DependsOn:   composeTypes.DependsOnConfig{"db": {}},
	}

	for _, tt := range []struct {
		name    string
		service composeTypes.ServiceConfig
		// state is the state of vpn.
		state dockerContainer.State
		// labels are the labels of vpn.
		labels     map[string]string
		inspectErr error
		// scale is the number of containers of db and tunnel, 1 by default.
		scale     *int
		wantWaits bool
		wantErr   error
	}{
		{name: "stopped network", service: joins, state: stopped, wantWaits: true},
		{name: "stopped IPC namespace", service: composeTypes.ServiceConfig{Ipc: "container:vpn"}, state: stopped, wantWaits: true},
		{name: "stopped PID namespace", service: composeTypes.ServiceConfig{Pid: "container:vpn"}, state: stopped, wantWaits: true},
		{name: "stopped network by ID", service: composeTypes.ServiceConfig{NetworkMode: "container:vpn-id"}, state: stopped, wantWaits: true},
		{name: "removed network", service: joins, inspectErr: cerrdefs.ErrNotFound, wantWaits: true},
		{
			name: "missing container that Compose creates first",
			service: composeTypes.ServiceConfig{
				NetworkMode: "container:vpn",
				DependsOn:   composeTypes.DependsOnConfig{"tunnel": {}},
			},
			inspectErr: cerrdefs.ErrNotFound,
		},
		{
			name: "missing container with a leading slash that Compose creates first",
			service: composeTypes.ServiceConfig{
				NetworkMode: "container:/vpn",
				DependsOn:   composeTypes.DependsOnConfig{"tunnel": {}},
			},
			inspectErr: cerrdefs.ErrNotFound,
		},
		{
			name:       "missing container of a service without a dependency",
			service:    dependsOnDB,
			inspectErr: cerrdefs.ErrNotFound,
			wantWaits:  true,
		},
		{
			name:      "restarting network",
			service:   joins,
			state:     dockerContainer.State{Status: dockerContainer.StateRestarting, Running: true, Restarting: true},
			wantWaits: true,
		},
		{name: "running network", service: joins, state: dockerContainer.State{Status: dockerContainer.StateRunning, Running: true}},
		{
			name:    "paused network",
			service: joins,
			state:   dockerContainer.State{Status: dockerContainer.StatePaused, Running: true, Paused: true},
		},
		{
			name:      "stopped link on the default bridge",
			service:   composeTypes.ServiceConfig{NetworkMode: "bridge", ExternalLinks: []string{"vpn:tunnel"}},
			state:     stopped,
			wantWaits: true,
		},
		{
			name:    "stopped link on a project network",
			service: composeTypes.ServiceConfig{ExternalLinks: []string{"vpn:tunnel"}},
			state:   stopped,
		},
		{name: "another service's network", service: composeTypes.ServiceConfig{NetworkMode: "service:db"}, state: stopped},
		{
			name:    "stopped dependency of the project",
			service: dependsOnDB,
			state:   stopped,
			labels:  map[string]string{api.ProjectLabel: "project", api.ServiceLabel: "db"},
		},
		{
			name: "stopped dependency of a dependency",
			service: composeTypes.ServiceConfig{
				NetworkMode: "container:vpn",
				DependsOn:   composeTypes.DependsOnConfig{"web": {}},
			},
			state:  stopped,
			labels: map[string]string{api.ProjectLabel: "project", api.ServiceLabel: "db"},
		},
		{
			name:      "stopped service of the project without a dependency",
			service:   joins,
			state:     stopped,
			labels:    map[string]string{api.ProjectLabel: "project", api.ServiceLabel: "db"},
			wantWaits: true,
		},
		{
			name:      "stopped service of another project",
			service:   dependsOnDB,
			state:     stopped,
			labels:    map[string]string{api.ProjectLabel: "other", api.ServiceLabel: "db"},
			wantWaits: true,
		},
		{
			name:      "stopped dependency with a scale of 0",
			service:   dependsOnDB,
			state:     stopped,
			labels:    map[string]string{api.ProjectLabel: "project", api.ServiceLabel: "db"},
			scale:     new(0),
			wantWaits: true,
		},
		{
			name:      "running dependency with a scale of 0",
			service:   dependsOnDB,
			state:     dockerContainer.State{Status: dockerContainer.StateRunning, Running: true},
			labels:    map[string]string{api.ProjectLabel: "project", api.ServiceLabel: "db"},
			scale:     new(0),
			wantWaits: true,
		},
		{
			name:    "running container outside the project with a dependency with a scale of 0",
			service: dependsOnDB,
			state:   dockerContainer.State{Status: dockerContainer.StateRunning, Running: true},
			scale:   new(0),
		},
		{
			name: "missing container of a dependency with a scale of 0",
			service: composeTypes.ServiceConfig{
				NetworkMode: "container:vpn",
				DependsOn:   composeTypes.DependsOnConfig{"tunnel": {}},
			},
			inspectErr: cerrdefs.ErrNotFound,
			scale:      new(0),
			wantWaits:  true,
		},
		{name: "failed inspection", service: joins, inspectErr: assert.AnError, wantErr: assert.AnError},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			engine := mockContainer.NewMockAPIClient(t)
			engine.EXPECT().ContainerInspect(mock.Anything, mock.MatchedBy(func(reference string) bool {
				return reference == "vpn" || reference == "vpn-id"
			}), mock.Anything).Return(dockerClient.ContainerInspectResult{
				Container: dockerContainer.InspectResponse{
					ID: "vpn-id", Name: "/vpn", State: &tt.state, Config: &dockerContainer.Config{Labels: tt.labels},
				},
			}, tt.inspectErr).Maybe()

			project := &composeTypes.Project{
				Name: "project",
				Services: composeTypes.Services{
					"app":    tt.service,
					"web":    {DependsOn: composeTypes.DependsOnConfig{"db": {}}},
					"db":     {Scale: tt.scale},
					"tunnel": {ContainerName: "vpn", Scale: tt.scale},
				},
			}

			waiting, err := waitingServices(t.Context(), engine, project, nil, Request{Services: []string{"app", "web"}})
			require.ErrorIs(t, err, tt.wantErr)

			if tt.wantWaits {
				assert.Equal(t, map[string]string{"app": "vpn"}, waiting)
			} else {
				assert.Empty(t, waiting)
			}
		})
	}
}

// TestWaitingServicesDependency verifies that a service waits with a dependency
// that needs the missing container vpn, even if Compose wouldn't recreate the
// dependency.
func TestWaitingServicesDependency(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name string
		// services are the services that Compose would recreate.
		services []string
		// scale is the number of containers of app, which needs vpn.
		scale int
		want  map[string]string
	}{
		{
			name:     "recreated dependency",
			services: []string{"api", "app", "db", "web"},
			scale:    1,
			want:     map[string]string{"api": "vpn", "app": "vpn", "web": "vpn"},
		},
		{name: "dependency that isn't recreated", services: []string{"db", "web"}, scale: 1, want: map[string]string{"web": "vpn"}},
		{name: "dependency without containers", services: []string{"db", "web"}, want: map[string]string{}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			engine := mockContainer.NewMockAPIClient(t)
			engine.EXPECT().ContainerInspect(mock.Anything, "vpn", mock.Anything).
				Return(dockerClient.ContainerInspectResult{}, cerrdefs.ErrNotFound).Maybe()

			// The service api depends on app through web.
			project := &composeTypes.Project{
				Name: "project",
				Services: composeTypes.Services{
					"api": {DependsOn: composeTypes.DependsOnConfig{"web": {}}},
					"app": {NetworkMode: "container:vpn", Scale: &tt.scale},
					"db":  {},
					"web": {DependsOn: composeTypes.DependsOnConfig{"app": {}}},
				},
			}

			waiting, err := waitingServices(t.Context(), engine, project, nil, Request{Services: tt.services})
			require.NoError(t, err)
			assert.Equal(t, tt.want, waiting)
		})
	}
}

// TestWaitingServicesKeptDependency verifies whether the service web waits with
// its dependency app, whose configuration needs the missing container vpn or the
// running container db. Compose keeps the container of app and starts it if it
// has stopped, which fails without the containers that it needs itself. With a
// running one, web waits if the configuration lacks a container too.
func TestWaitingServicesKeptDependency(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name string
		// config is the container whose network app joins in the project.
		config string
		// joins sets the namespaces of the container of app.
		joins dockerContainer.HostConfig
		state dockerContainer.ContainerState
		// scale is the number of containers of app, 1 by default.
		scale *int
		// inspectErr is the error of inspecting the container of app.
		inspectErr error
		want       map[string]string
		wantErr    error
	}{
		{name: "running container without the need", config: "vpn", state: dockerContainer.StateRunning, want: map[string]string{}},
		{
			name:   "running container without the need and an additional replica",
			config: "vpn",
			state:  dockerContainer.StateRunning,
			scale:  new(2),
			want:   map[string]string{"web": "vpn"},
		},
		{name: "stopped container without the need", config: "vpn", state: dockerContainer.StateExited, want: map[string]string{}},
		{
			name:   "running container with the need",
			config: "vpn",
			joins:  dockerContainer.HostConfig{NetworkMode: "container:vpn"},
			state:  dockerContainer.StateRunning,
			want:   map[string]string{"web": "vpn"},
		},
		{
			name:   "stopped container with the need",
			config: "vpn",
			joins:  dockerContainer.HostConfig{IpcMode: "container:vpn"},
			state:  dockerContainer.StateExited,
			want:   map[string]string{"web": "vpn"},
		},
		{
			name:   "stopped container with a former need",
			config: "db",
			joins:  dockerContainer.HostConfig{NetworkMode: "container:vpn"},
			state:  dockerContainer.StateExited,
			want:   map[string]string{"web": "vpn"},
		},
		{
			name:   "running container with a former need",
			config: "db",
			joins:  dockerContainer.HostConfig{NetworkMode: "container:vpn"},
			state:  dockerContainer.StateRunning,
			want:   map[string]string{},
		},
		{name: "container removed meanwhile", config: "vpn", state: dockerContainer.StateExited, inspectErr: cerrdefs.ErrNotFound, want: map[string]string{}},
		{name: "failed inspection", config: "vpn", state: dockerContainer.StateExited, inspectErr: assert.AnError, wantErr: assert.AnError},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			engine := mockContainer.NewMockAPIClient(t)
			engine.EXPECT().ContainerInspect(mock.Anything, "vpn", mock.Anything).
				Return(dockerClient.ContainerInspectResult{}, cerrdefs.ErrNotFound).Maybe()
			engine.EXPECT().ContainerInspect(mock.Anything, "db", mock.Anything).Return(inspectedRunning(), nil).Maybe()

			inspected := inspectedRunning()
			inspected.Container.HostConfig = &tt.joins
			engine.EXPECT().ContainerInspect(mock.Anything, "app-id", mock.Anything).Return(inspected, tt.inspectErr).Maybe()

			project := &composeTypes.Project{
				Name: "project",
				Services: composeTypes.Services{
					"app": {NetworkMode: "container:" + tt.config, Scale: tt.scale},
					"web": {DependsOn: composeTypes.DependsOnConfig{"app": {}}},
				},
			}
			before := []api.ContainerSummary{
				{Service: "web", ID: "web-id", State: dockerContainer.StateRunning},
				{Service: "app", ID: "app-id", State: tt.state},
			}

			waiting, err := waitingServices(t.Context(), engine, project, before, Request{Services: []string{"web"}})
			require.ErrorIs(t, err, tt.wantErr)
			assert.Equal(t, tt.want, waiting)
		})
	}
}

// TestCreatesContainer verifies which names compose up gives to new containers
// of a service.
func TestCreatesContainer(t *testing.T) {
	t.Parallel()

	tunnel := []api.ContainerSummary{{Service: "tunnel", Name: "old-vpn"}}
	db := []api.ContainerSummary{{Service: "db", Name: "project-db-2", Labels: map[string]string{api.ContainerNumberLabel: "2"}}}
	commit := map[string]string{"commit": "new"}
	mixed := []api.ContainerSummary{
		{Service: "db", Name: "project-db-1", Labels: map[string]string{api.ContainerNumberLabel: "1", "commit": "old"}},
		{Service: "db", Name: "project-db-2", Labels: map[string]string{api.ContainerNumberLabel: "2", "commit": "new"}},
	}
	named := []api.ContainerSummary{{Service: "db", Name: "old-db", Labels: map[string]string{api.ContainerNumberLabel: "1"}}}

	for _, tt := range []struct {
		name string
		// before holds the containers from before compose up.
		before []api.ContainerSummary
		// services are the services that Compose would recreate.
		services      []string
		service       string
		containerName string
		// scale is the number of containers of the service, 1 by default.
		scale *int
		// labels are the labels that the apply adds to db.
		labels map[string]string
		want   bool
	}{
		{name: "configured name", service: "tunnel", containerName: "vpn", want: true},
		{name: "new name of a recreated container", before: tunnel, services: []string{"tunnel"}, service: "tunnel", containerName: "vpn", want: true},
		{name: "new name of a container that stays", before: tunnel, service: "tunnel", containerName: "vpn"},
		{name: "default name of a service with a configured one", service: "tunnel", containerName: "project-tunnel-1"},
		{name: "default name", service: "db", containerName: "project-db-1", want: true},
		{name: "default name of another replica", before: db, services: []string{"db"}, service: "db", containerName: "project-db-1"},
		{
			name:   "default name of a recreated container with a former configured one",
			before: named, services: []string{"db"}, service: "db", containerName: "project-db-1", want: true,
		},
		{
			name:   "default name of a recreated container that exceeds the scale",
			before: append(named, db...), services: []string{"db"}, service: "db", containerName: "project-db-2",
		},
		{
			name:   "default name of an outdated container with a lower number than a current one",
			before: mixed, services: []string{"db"}, service: "db", containerName: "project-db-1", labels: commit,
		},
		{
			name:   "default name of a current container with a higher number than an outdated one",
			before: mixed, services: []string{"db"}, service: "db", containerName: "project-db-2", labels: commit, want: true,
		},
		{
			name:   "default name of an outdated container within the scale",
			before: mixed, services: []string{"db"}, service: "db", containerName: "project-db-1", labels: commit, scale: new(2), want: true,
		},
		{name: "default name of a container that stays", before: named, service: "db", containerName: "project-db-1"},
		{name: "default name of an additional replica", before: db, service: "db", containerName: "project-db-3", scale: new(2), want: true},
		{name: "default name beyond the scale", before: db, service: "db", containerName: "project-db-4", scale: new(2)},
		{name: "another name", service: "db", containerName: "vpn"},
		{name: "configured name with a scale of 0", service: "tunnel", containerName: "vpn", scale: new(0)},
		{name: "default name with a scale of 0", service: "db", containerName: "project-db-1", scale: new(0)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			project := &composeTypes.Project{
				Name:     "project",
				Services: composeTypes.Services{"db": {Scale: tt.scale}, "tunnel": {ContainerName: "vpn", Scale: tt.scale}},
			}

			check := &startCheck{
				project: project, before: tt.before, services: tt.services, labels: map[string]map[string]string{"db": tt.labels},
			}
			assert.Equal(t, tt.want, check.createsContainer(tt.service, tt.containerName))
		})
	}
}

// TestWaitingServicesRenamedContainer verifies that a service waits for the
// running container vpn of the service tunnel if the apply renames it.
func TestWaitingServicesRenamedContainer(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name string
		// containerName is the configured name of the container of tunnel.
		containerName string
		// services are the services that Compose would recreate.
		services []string
		want     map[string]string
	}{
		{name: "same name", containerName: "vpn", services: []string{"app", "tunnel"}, want: map[string]string{}},
		{name: "new name", containerName: "vpn2", services: []string{"app", "tunnel"}, want: map[string]string{"app": "vpn"}},
		{name: "default name", services: []string{"app", "tunnel"}, want: map[string]string{"app": "vpn"}},
		{name: "new name of a container that stays", containerName: "vpn2", services: []string{"app"}, want: map[string]string{}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			labels := map[string]string{api.ProjectLabel: "project", api.ServiceLabel: "tunnel", api.ContainerNumberLabel: "1"}

			engine := mockContainer.NewMockAPIClient(t)
			engine.EXPECT().ContainerInspect(mock.Anything, "vpn", mock.Anything).Return(dockerClient.ContainerInspectResult{
				Container: dockerContainer.InspectResponse{
					ID:     "vpn-id",
					Name:   "/vpn",
					State:  &dockerContainer.State{Status: dockerContainer.StateRunning, Running: true},
					Config: &dockerContainer.Config{Labels: labels},
				},
			}, nil)

			project := &composeTypes.Project{
				Name: "project",
				Services: composeTypes.Services{
					"app":    {NetworkMode: "container:vpn", DependsOn: composeTypes.DependsOnConfig{"tunnel": {}}},
					"tunnel": {ContainerName: tt.containerName},
				},
			}
			before := []api.ContainerSummary{{Service: "tunnel", ID: "vpn-id", Name: "vpn", State: dockerContainer.StateRunning, Labels: labels}}

			waiting, err := waitingServices(t.Context(), engine, project, before, Request{Services: tt.services})
			require.NoError(t, err)
			assert.Equal(t, tt.want, waiting)
		})
	}
}

// TestWaitingServicesReplacedContainer verifies that the service app waits if the
// apply removes or replaces the running container that it needs. That container
// belongs to the service tunnel, which app can depend on.
func TestWaitingServicesReplacedContainer(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name string
		// needed is the reference in the network mode of app.
		needed string
		// services are the services that Compose would recreate.
		services []string
		// commit is the label that the apply adds to tunnel.
		commit string
		// dependsOn makes app depend on tunnel.
		dependsOn composeTypes.DependsOnConfig
		want      map[string]string
	}{
		{
			name: "ID of a recreated dependency", needed: "tunnel-1-id", services: []string{"app", "tunnel"}, commit: "new",
			dependsOn: composeTypes.DependsOnConfig{"tunnel": {}}, want: map[string]string{"app": "project-tunnel-1"},
		},
		{
			name: "ID of a current dependency", needed: "tunnel-1-id", services: []string{"app", "tunnel"}, commit: "old",
			dependsOn: composeTypes.DependsOnConfig{"tunnel": {}}, want: map[string]string{},
		},
		{
			name: "name of a recreated dependency", needed: "project-tunnel-1", services: []string{"app", "tunnel"}, commit: "new",
			dependsOn: composeTypes.DependsOnConfig{"tunnel": {}}, want: map[string]string{},
		},
		{name: "ID of a recreated container", needed: "tunnel-1-id", services: []string{"app", "tunnel"}, commit: "new", want: map[string]string{"app": "project-tunnel-1"}},
		{name: "ID of a current container", needed: "tunnel-1-id", services: []string{"app", "tunnel"}, commit: "old", want: map[string]string{}},
		{name: "ID of a container that stays", needed: "tunnel-1-id", services: []string{"app"}, commit: "new", want: map[string]string{}},
		{name: "name of a recreated container", needed: "project-tunnel-1", services: []string{"app", "tunnel"}, commit: "new", want: map[string]string{}},
		{name: "ID beyond the scale", needed: "tunnel-2-id", services: []string{"app"}, want: map[string]string{"app": "project-tunnel-2"}},
		{name: "name beyond the scale", needed: "project-tunnel-2", services: []string{"app"}, want: map[string]string{"app": "project-tunnel-2"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			engine := mockContainer.NewMockAPIClient(t)

			numbers := []string{"1", "2"}
			before := make([]api.ContainerSummary, 0, len(numbers))

			for _, number := range numbers {
				labels := map[string]string{
					api.ProjectLabel: "project", api.ServiceLabel: "tunnel", api.ContainerNumberLabel: number, "commit": "old",
				}
				id, name := "tunnel-"+number+"-id", "project-tunnel-"+number
				before = append(before, api.ContainerSummary{
					Service: "tunnel", ID: id, Name: name, State: dockerContainer.StateRunning, Labels: labels,
				})

				inspected := inspectedRunning()
				inspected.Container.ID = id
				inspected.Container.Name = "/" + name
				inspected.Container.Config = &dockerContainer.Config{Labels: labels}
				engine.EXPECT().ContainerInspect(mock.Anything, id, mock.Anything).Return(inspected, nil).Maybe()
				engine.EXPECT().ContainerInspect(mock.Anything, name, mock.Anything).Return(inspected, nil).Maybe()
			}

			project := &composeTypes.Project{
				Name:     "project",
				Services: composeTypes.Services{"app": {NetworkMode: "container:" + tt.needed, DependsOn: tt.dependsOn}, "tunnel": {}},
			}

			waiting, err := waitingServices(t.Context(), engine, project, before, Request{
				Services: tt.services,
				Labels:   map[string]map[string]string{"tunnel": {"commit": tt.commit}},
			})
			require.NoError(t, err)
			assert.Equal(t, tt.want, waiting)
		})
	}
}

// TestWaitingServicesKeptContainerJoinsReplaced verifies when the service web
// waits because the apply replaces the container whose network a container of
// its dependency app joins. Compose starts a stopped container of app with the
// old ID, which fails. A running one stays up until the session reconnects it.
func TestWaitingServicesKeptContainerJoinsReplaced(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name  string
		state dockerContainer.ContainerState
		// ipc is the IPC namespace in the configuration of app.
		ipc  string
		want map[string]string
	}{
		{name: "stopped container", state: dockerContainer.StateExited, want: map[string]string{"web": "project-tunnel-1"}},
		{name: "running container", state: dockerContainer.StateRunning, want: map[string]string{}},
		{name: "running container whose configuration can't start", state: dockerContainer.StateRunning, ipc: "container:vpn", want: map[string]string{}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			labels := map[string]string{api.ProjectLabel: "project", api.ServiceLabel: "tunnel", api.ContainerNumberLabel: "1", "commit": "old"}

			tunnel := inspectedRunning()
			tunnel.Container.ID = "tunnel-id"
			tunnel.Container.Name = "/project-tunnel-1"
			tunnel.Container.Config = &dockerContainer.Config{Labels: labels}

			app := inspectedRunning()
			app.Container.HostConfig = &dockerContainer.HostConfig{NetworkMode: "container:tunnel-id"}

			engine := mockContainer.NewMockAPIClient(t)
			engine.EXPECT().ContainerInspect(mock.Anything, "tunnel-id", mock.Anything).Return(tunnel, nil).Maybe()
			engine.EXPECT().ContainerInspect(mock.Anything, "app-id", mock.Anything).Return(app, nil).Maybe()
			engine.EXPECT().ContainerInspect(mock.Anything, "vpn", mock.Anything).
				Return(dockerClient.ContainerInspectResult{}, cerrdefs.ErrNotFound).Maybe()

			project := &composeTypes.Project{
				Name: "project",
				Services: composeTypes.Services{
					"app":    {NetworkMode: "service:tunnel", Ipc: tt.ipc, DependsOn: composeTypes.DependsOnConfig{"tunnel": {}}},
					"tunnel": {},
					"web":    {DependsOn: composeTypes.DependsOnConfig{"app": {}}},
				},
			}
			before := []api.ContainerSummary{
				{Service: "app", ID: "app-id", State: tt.state},
				{Service: "tunnel", ID: "tunnel-id", State: dockerContainer.StateRunning, Labels: labels},
			}

			waiting, err := waitingServices(t.Context(), engine, project, before, Request{
				Services: []string{"tunnel", "web"},
				Labels:   map[string]map[string]string{"tunnel": {"commit": "new"}},
			})
			require.NoError(t, err)
			assert.Equal(t, tt.want, waiting)
		})
	}
}

// TestWaitingServicesRemovedReplica verifies that the service web doesn't wait
// for what a stopped container of its dependency app needs if the apply removes
// that container because of a lower scale.
func TestWaitingServicesRemovedReplica(t *testing.T) {
	t.Parallel()

	project := &composeTypes.Project{
		Name: "project",
		Services: composeTypes.Services{
			"app": {},
			"web": {DependsOn: composeTypes.DependsOnConfig{"app": {}}},
		},
	}
	before := []api.ContainerSummary{
		{Service: "app", ID: "app-2-id", State: dockerContainer.StateExited, Labels: map[string]string{api.ContainerNumberLabel: "2"}},
		{Service: "app", ID: "app-1-id", State: dockerContainer.StateRunning, Labels: map[string]string{api.ContainerNumberLabel: "1"}},
	}

	// The mock fails the test when the check inspects the stopped container.
	waiting, err := waitingServices(t.Context(), mockContainer.NewMockAPIClient(t), project, before, Request{Services: []string{"web"}})
	require.NoError(t, err)
	assert.Empty(t, waiting)
}

// TestClientApplyListsAfterRepair verifies that a service doesn't wait for the
// second container of the service db when the apply removes a leftover
// replacement of the first one.
func TestClientApplyListsAfterRepair(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "compose.yaml"), []byte(
		"services:\n  app:\n    image: app\n    network_mode: container:project-db-2\n"+
			"  db:\n    image: db\n    scale: 2\n",
	), 0o600))

	summary := func(name, id, number string) api.ContainerSummary {
		return api.ContainerSummary{
			Service: "db", Name: name, ID: id, State: dockerContainer.StateRunning,
			Labels: map[string]string{api.ProjectLabel: "project", api.ServiceLabel: "db", api.ContainerNumberLabel: number},
		}
	}
	existing := []api.ContainerSummary{
		summary("project-db-1", "0123456789abcdef", "1"),
		summary("project-db-2", "db-2-id", "2"),
	}
	leftover := summary("0123456789ab_project-db-1", "leftover-id", "1")
	leftover.State = dockerContainer.StateCreated
	leftover.Labels[api.ContainerReplaceLabel] = "project-db-1"

	// The apply ends at compose up.
	service := mockCompose.NewMockCompose(t)
	service.EXPECT().Ps(mock.Anything, mock.Anything, mock.Anything).Return(append(slices.Clone(existing), leftover), nil).Once()
	service.EXPECT().Ps(mock.Anything, mock.Anything, mock.Anything).Return(existing, nil)
	service.EXPECT().Up(mock.Anything, mock.Anything, mock.Anything).Return(assert.AnError).Once()
	service.EXPECT().Images(mock.Anything, mock.Anything, mock.Anything).Return(nil, nil).Maybe()

	inspected := inspectedRunning()
	inspected.Container.ID = "db-2-id"
	inspected.Container.Name = "/project-db-2"
	inspected.Container.Config = &dockerContainer.Config{Labels: existing[1].Labels}

	engine := mockContainer.NewMockAPIClient(t)
	engine.EXPECT().ContainerRemove(mock.Anything, "leftover-id", mock.Anything).
		Return(dockerClient.ContainerRemoveResult{}, nil).Once()
	engine.EXPECT().ContainerInspect(mock.Anything, mock.Anything, mock.Anything).Return(inspected, nil).Maybe()

	client := &Client{service: service, engine: engine}
	report, err := client.Apply(t.Context(), Request{
		Ref:      composeProject.ProjectRef{Dir: dir, Name: "project"},
		Services: []string{"app", "db"},
	})
	require.ErrorIs(t, err, assert.AnError)
	assert.Empty(t, report.Waiting)
}

// TestWaitingServicesKeepsJoined verifies that a service waits while a running
// container of a waiting service depends on its container. The dependency can
// lead through another service. A service that depends on one of them waits too.
func TestWaitingServicesKeepsJoined(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name string
		// services are the services that Compose would recreate.
		services []string
		running  bool
		want     map[string]string
	}{
		{
			name:     "running container",
			services: []string{"app", "db", "proxy", "stats", "web"},
			running:  true,
			want:     map[string]string{"app": "vpn", "proxy": "vpn", "db": "vpn", "stats": "vpn"},
		},
		{
			name:     "running container that joins a service outside the apply",
			services: []string{"app", "db", "web"},
			running:  true,
			want:     map[string]string{"app": "vpn", "db": "vpn"},
		},
		{
			name:     "stopped container",
			services: []string{"app", "db", "proxy", "stats", "web"},
			want:     map[string]string{"app": "vpn"},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			engine := mockContainer.NewMockAPIClient(t)
			engine.EXPECT().ContainerInspect(mock.Anything, "vpn", mock.Anything).
				Return(dockerClient.ContainerInspectResult{}, cerrdefs.ErrNotFound)

			project := &composeTypes.Project{
				Name: "project",
				Services: composeTypes.Services{
					"app":   {NetworkMode: "service:proxy", Ipc: "container:vpn"},
					"db":    {},
					"proxy": {},
					"stats": {DependsOn: composeTypes.DependsOnConfig{"db": {}}},
					"web":   {},
				},
			}

			waiting, err := waitingServices(t.Context(), engine, project, nil, Request{Services: tt.services, Listed: []*container.Container{
				listedContainer("db", true, dockerContainer.HostConfig{}),
				listedContainer("proxy", true, dockerContainer.HostConfig{IpcMode: "container:db-id"}),
				listedContainer("app", tt.running, dockerContainer.HostConfig{NetworkMode: "container:proxy-id"}),
				listedContainer("web", true, dockerContainer.HostConfig{}),
			}})
			require.NoError(t, err)
			assert.Equal(t, tt.want, waiting)
		})
	}
}

// TestClientApplyLeavesWaitingServices verifies that an apply leaves out the
// services that wait and updates the others. A service whose network the running
// container of a waiting one uses isn't recreated either. A build-only apply doesn't restart
// containers, so it builds every service.
func TestClientApplyLeavesWaitingServices(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name      string
		services  []string
		buildOnly bool
		// joins is the network mode of the running container of app.
		joins dockerContainer.NetworkMode
		// wantUp holds the services that compose up gets.
		wantUp []string
		// wantWaiting holds what each waiting service needs.
		wantWaiting map[string]string
	}{
		{name: "one waits", services: []string{"app", "web"}, wantUp: []string{"web"}, wantWaiting: map[string]string{"app": "vpn"}},
		{name: "all wait", services: []string{"app"}, wantWaiting: map[string]string{"app": "vpn"}},
		{
			name:        "another one depends on it",
			services:    []string{"app", "proxy", "web"},
			wantUp:      []string{"web"},
			wantWaiting: map[string]string{"app": "vpn", "proxy": "vpn"},
		},
		{
			name:        "its running container uses the network of another one",
			services:    []string{"app", "web"},
			joins:       "container:web-id",
			wantWaiting: map[string]string{"app": "vpn", "web": "vpn"},
		},
		{name: "build only", services: []string{"app"}, buildOnly: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(dir, "compose.yaml"), []byte(
				"services:\n  app:\n    image: app\n    network_mode: container:vpn\n"+
					"  proxy:\n    image: proxy\n    depends_on: [app]\n  web:\n    image: web\n",
			), 0o600))

			var up []string

			// The mock fails the test on a compose up that isn't expected.
			service := mockCompose.NewMockCompose(t)
			if len(tt.wantUp) > 0 {
				service.EXPECT().Up(mock.Anything, mock.Anything, mock.Anything).
					RunAndReturn(func(_ context.Context, project *composeTypes.Project, options api.UpOptions) error {
						up = options.Create.Services

						assert.Equal(t, tt.wantUp, project.ServiceNames())

						return nil
					}).Once()
			}

			service.EXPECT().Ps(mock.Anything, mock.Anything, mock.Anything).
				Return([]api.ContainerSummary{{Service: "web", Name: "project-web-1", ID: "web-id"}}, nil).Maybe()
			service.EXPECT().Images(mock.Anything, mock.Anything, mock.Anything).Return(nil, nil).Maybe()

			engine := mockContainer.NewMockAPIClient(t)
			engine.EXPECT().ContainerInspect(mock.Anything, "vpn", mock.Anything).
				Return(dockerClient.ContainerInspectResult{}, cerrdefs.ErrNotFound).Maybe()
			engine.EXPECT().ContainerInspect(mock.Anything, "web-id", mock.Anything).Return(inspectedRunning(), nil).Maybe()
			engine.EXPECT().NetworkList(mock.Anything, mock.Anything).Return(dockerClient.NetworkListResult{}, nil).Maybe()

			if tt.buildOnly {
				service.EXPECT().Build(mock.Anything, mock.Anything, mock.Anything).Return(nil).Once()
				engine.EXPECT().ImageInspect(mock.Anything, "app").Return(dockerClient.ImageInspectResult{}, nil)
			}

			client := &Client{service: service, engine: engine}
			report, err := client.Apply(t.Context(), Request{
				Ref:      composeProject.ProjectRef{Dir: dir, Name: "project"},
				Services: tt.services,
				Listed: []*container.Container{
					listedContainer("app", true, dockerContainer.HostConfig{NetworkMode: tt.joins}),
					listedContainer("web", true, dockerContainer.HostConfig{}),
				},
				BuildOnly: tt.buildOnly,
			})
			require.NoError(t, err)

			assert.Equal(t, "project", report.Project)
			assert.Equal(t, tt.wantUp, up)
			assert.Equal(t, tt.wantWaiting, report.Waiting)
		})
	}
}

// TestWaitingServicesChangedNetwork verifies that a service waits with the
// service app when both use the network backend and its definition has changed.
// Compose wouldn't replace the network while the container of app stays on it.
func TestWaitingServicesChangedNetwork(t *testing.T) {
	t.Parallel()

	// Docker Compose 5.8.0 wrote this hash for the network backend below.
	const hash = "35bee724c778f9658c98295d9db3a3bcd395c47f103963b57c2ff40530d3801c"

	for _, tt := range []struct {
		name string
		// definition is another line for the definition of the network.
		definition string
		// network is the name of the existing network. Empty when none exists.
		network string
		// key and hash are labels of the existing network.
		key  string
		hash string
		// appContainer is the service of the listed container. It's either app or
		// empty.
		appContainer string
		// joins is the network that app joins in the project, backend by default.
		joins string
		// attached is the network of the listed container.
		attached string
		// web is how the service web joins the network backend. It lists the
		// network itself by default.
		web       string
		listErr   error
		wantWaits bool
	}{
		{
			name: "waiting service leaves the network", definition: "    internal: true\n", joins: "frontend",
			network: "project_backend", key: "backend", hash: hash, appContainer: "app", attached: "project_backend", wantWaits: true,
		},
		{
			name: "waiting service leaves the renamed network", definition: "    name: renamed\n", joins: "frontend",
			network: "project_backend", key: "backend", hash: hash, appContainer: "app", attached: "project_backend", wantWaits: true,
		},
		{
			name: "hook of another service joins the network", definition: "    internal: true\n",
			network: "project_backend", key: "backend", hash: hash, appContainer: "app",
			web: "    networks: [frontend]\n    pre_start:\n      - command: [migrate]\n        networks: [backend]\n", wantWaits: true,
		},
		{
			name: "waiting service was never on the network", definition: "    internal: true\n", joins: "frontend",
			network: "project_backend", key: "backend", hash: hash, appContainer: "app", attached: "project_frontend",
		},
		{name: "same definition", network: "project_backend", key: "backend", hash: hash, appContainer: "app"},
		{
			name: "changed definition", definition: "    internal: true\n",
			network: "project_backend", key: "backend", hash: hash, appContainer: "app", wantWaits: true,
		},
		{
			name: "changed name", definition: "    name: renamed\n",
			network: "project_backend", key: "backend", hash: hash, appContainer: "app", wantWaits: true,
		},
		{
			name: "changed definition of a network without its key", definition: "    internal: true\n",
			network: "project_backend", hash: hash, appContainer: "app", wantWaits: true,
		},
		{
			name: "no container on the network", definition: "    internal: true\n",
			network: "project_backend", key: "backend", hash: hash,
		},
		{
			name: "network without a hash", definition: "    internal: true\n",
			network: "project_backend", key: "backend", appContainer: "app",
		},
		{name: "another network", network: "project_frontend", key: "frontend", hash: hash, appContainer: "app"},
		{name: "missing network", appContainer: "app"},
		{name: "failed listing", appContainer: "app", listErr: assert.AnError},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(dir, "compose.yaml"), []byte(
				"services:\n  app:\n    image: app\n    ipc: container:vpn\n    networks: ["+cmp.Or(tt.joins, "backend")+"]\n"+
					"  web:\n    image: web\n"+cmp.Or(tt.web, "    networks: [backend]\n")+"  db:\n    image: db\n    network_mode: none\n"+
					"networks:\n  frontend: {}\n  backend:\n    driver: bridge\n"+tt.definition,
			), 0o600))

			project, err := composeProject.Load(t.Context(), composeProject.ProjectRef{Dir: dir, Name: "project"})
			require.NoError(t, err)

			engine := mockContainer.NewMockAPIClient(t)
			engine.EXPECT().ContainerInspect(mock.Anything, "vpn", mock.Anything).
				Return(dockerClient.ContainerInspectResult{}, cerrdefs.ErrNotFound)

			var networks []dockerNetwork.Summary
			if tt.network != "" {
				networks = []dockerNetwork.Summary{{
					Name:   tt.network,
					Labels: map[string]string{api.ProjectLabel: "project", api.NetworkLabel: tt.key, api.ConfigHashLabel: tt.hash},
				}}
			}

			engine.EXPECT().NetworkList(mock.Anything, dockerClient.NetworkListOptions{
				Filters: make(dockerClient.Filters).Add("label", api.ProjectLabel+"=project"),
			}).Return(dockerClient.NetworkListResult{Items: networks}, tt.listErr)

			before := []api.ContainerSummary{{
				Service: tt.appContainer, ID: "app-id", State: dockerContainer.StateRunning, Networks: []string{tt.attached},
			}}

			waiting, err := waitingServices(t.Context(), engine, project, before, Request{Services: []string{"app", "db", "web"}})
			require.ErrorIs(t, err, tt.listErr)

			if tt.listErr != nil {
				return
			}

			want := map[string]string{"app": "vpn"}
			if tt.wantWaits {
				want["web"] = "vpn"
			}

			assert.Equal(t, want, waiting)
		})
	}
}

// TestClientApplyRepairsNeededContainer verifies that a service doesn't wait for
// a container that an interrupted compose up left under its temporary name. The
// apply gives that container its final name before it looks for it.
func TestClientApplyRepairsNeededContainer(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "compose.yaml"), []byte(
		"services:\n  app:\n    image: app\n    network_mode: container:vpn\n    depends_on: [tunnel]\n"+
			"  tunnel:\n    image: tunnel\n    container_name: vpn\n",
	), 0o600))

	labels := map[string]string{
		api.ProjectLabel: "project", api.ServiceLabel: "tunnel", api.ContainerNumberLabel: "1", api.ContainerReplaceLabel: "vpn",
	}

	// The apply ends at compose up.
	service := mockCompose.NewMockCompose(t)
	service.EXPECT().Ps(mock.Anything, mock.Anything, mock.Anything).Return([]api.ContainerSummary{
		{Service: "tunnel", Name: "0123456789ab_vpn", ID: "tunnel-id", State: dockerContainer.StateCreated, Labels: labels},
	}, nil)
	service.EXPECT().Up(mock.Anything, mock.Anything, mock.MatchedBy(func(options api.UpOptions) bool {
		return assert.Equal(t, []string{"app"}, options.Create.Services)
	})).Return(assert.AnError).Once()
	service.EXPECT().Images(mock.Anything, mock.Anything, mock.Anything).Return(nil, nil).Maybe()

	created := dockerClient.ContainerInspectResult{Container: dockerContainer.InspectResponse{
		ID:     "tunnel-id",
		Name:   "/vpn",
		State:  &dockerContainer.State{Status: dockerContainer.StateCreated},
		Config: &dockerContainer.Config{Labels: labels},
	}}

	engine := mockContainer.NewMockAPIClient(t)
	rename := engine.EXPECT().ContainerRename(mock.Anything, "tunnel-id", dockerClient.ContainerRenameOptions{NewName: "vpn"}).
		Return(dockerClient.ContainerRenameResult{}, nil).Once()
	engine.EXPECT().ContainerInspect(mock.Anything, "vpn", mock.Anything).Return(created, nil).NotBefore(rename)
	engine.EXPECT().ContainerInspect(mock.Anything, "tunnel-id", mock.Anything).Return(created, nil).Maybe()

	client := &Client{service: service, engine: engine}
	report, err := client.Apply(t.Context(), Request{
		Ref:      composeProject.ProjectRef{Dir: dir, Name: "project"},
		Services: []string{"app"},
	})
	require.ErrorIs(t, err, assert.AnError)
	assert.Empty(t, report.Waiting)
}

// listedContainer returns a container of the Compose project that the session
// listed.
//
// Parameters:
//   - service: Name of its service and the container's name.
//   - running: Whether the container runs.
//   - host: Host configuration with the namespaces that it joins.
//
// Returns:
//   - *container.Container: The container, whose ID is the name with -id.
func listedContainer(service string, running bool, host dockerContainer.HostConfig) *container.Container {
	log := zerolog.Nop()

	return container.NewContainer(&log, &dockerContainer.InspectResponse{
		ID:         service + "-id",
		Name:       "/" + service,
		State:      &dockerContainer.State{Running: running},
		HostConfig: &host,
		Config: &dockerContainer.Config{Labels: map[string]string{
			api.ProjectLabel: "project", api.ServiceLabel: service,
		}},
	}, nil)
}
