package update

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	dockerContainer "github.com/moby/moby/api/types/container"

	"github.com/nicholas-fedor/watchtower/internal/container"
	"github.com/nicholas-fedor/watchtower/internal/container/oci"
	"github.com/nicholas-fedor/watchtower/internal/registry/auth"
	"github.com/nicholas-fedor/watchtower/internal/registry/ratelimit"
	updateConfig "github.com/nicholas-fedor/watchtower/internal/settings/config/update"
	mockUpdate "github.com/nicholas-fedor/watchtower/internal/update/mocks"
	updateParams "github.com/nicholas-fedor/watchtower/internal/update/params"
	"github.com/nicholas-fedor/watchtower/internal/update/state"
)

// TestUpdate_ComposeDependencyCycle verifies that every container in a
// circular dependency is skipped while the rest of the session updates. The
// cycle runs through Compose depends_on labels, which name services rather
// than containers, so it is only visible on the dependency graph the
// containers are ordered by.
func TestUpdate_ComposeDependencyCycle(t *testing.T) {
	t.Parallel()

	// composeContainer returns a running, stale-able Compose container of the
	// stack project whose name differs from its service name.
	composeContainer := func(id, service, dependsOn string) *container.Container {
		labels := map[string]string{
			"com.docker.compose.project":          "stack",
			"com.docker.compose.service":          service,
			"com.docker.compose.container-number": "1",
		}
		if dependsOn != "" {
			labels["com.docker.compose.depends_on"] = dependsOn
		}

		return mockUpdate.CreateMockContainerWithConfig(
			id,
			"/"+service+"-server",
			"org/"+service+":latest",
			true,
			false,
			time.Now(),
			&dockerContainer.Config{Image: "org/" + service + ":latest", Labels: labels},
		)
	}

	tests := []struct {
		name string
		// webDependsOn is the depends_on label of the web service, which
		// closes the cycle with the api service.
		webDependsOn string
	}{
		{
			name:         "cycle next to an unrelated container",
			webDependsOn: "api:service_started:false",
		},
		{
			name:         "cycle member that depends on an updated container",
			webDependsOn: "api:service_started:false,app:service_started:false",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			const newID = container.ContainerID("e000000000000000000000000000000000000000000000000000000000000000")

			web := composeContainer("a000000000000000000000000000000000000000000000000000000000000000", "web", tt.webDependsOn)
			api := composeContainer("b000000000000000000000000000000000000000000000000000000000000000", "api", "web:service_started:false")
			app := composeContainer("c000000000000000000000000000000000000000000000000000000000000000", "app", "")

			client := newMockClient(t)
			client.EXPECT().ListContainers(mock.Anything, mock.Anything).
				Return([]*container.Container{web, api, app}, nil).Once()
			client.EXPECT().IsContainerStale(mock.Anything, mock.Anything, mock.Anything, mock.Anything).
				Return(true, container.ImageID("sha256:new"), "", nil)
			client.EXPECT().GetImageAnnotations(mock.Anything, mock.Anything).Return(oci.Annotations{}).Maybe()

			// Record the containers that are stopped for an update.
			var (
				mu      sync.Mutex
				stopped []string
			)

			client.EXPECT().StopContainer(mock.Anything, mock.Anything, mock.Anything).
				Run(func(_ context.Context, c *container.Container, _ time.Duration) {
					mu.Lock()
					defer mu.Unlock()

					stopped = append(stopped, c.Name())
				}).
				Return(nil).Maybe()
			client.EXPECT().CreateContainer(mock.Anything, mock.Anything, mock.Anything).Return(newID, nil).Maybe()
			client.EXPECT().RenameContainer(mock.Anything, mock.Anything, mock.Anything).Return(nil).Maybe()
			client.EXPECT().StartContainerByID(mock.Anything, newID).Return(nil).Maybe()
			client.EXPECT().RemoveContainer(mock.Anything, mock.Anything).Return(nil).Maybe()

			report, _, err := update(newTestLogger(t), t.Context(), client,
				updateParams.Params{UseComposeDependsOn: true}, ratelimit.New(), nil)
			require.NoError(t, err)

			assert.ElementsMatch(t, []string{"web-server", "api-server"}, reportNames(report.Skipped()),
				"both cycle members are skipped")
			assert.Equal(t, []string{"app-server"}, reportNames(report.Updated()),
				"the container outside the cycle is updated")
			assert.Equal(t, []string{"app-server"}, stopped, "only the updated container is restarted")
		})
	}
}

// TestUpdate_LinkToCycleMember verifies that a link to a skipped cycle member
// still names that container while the rest is sorted. The c container
// depends on db, which is in a cycle with e. With db set aside, the link would
// otherwise fall back to the db-1 replica name, and since db-1 depends on c,
// that phantom edge would form a cycle and abort the session.
func TestUpdate_LinkToCycleMember(t *testing.T) {
	t.Parallel()

	// dependent returns a running container whose depends-on label lists links.
	dependent := func(id, name, links string) *container.Container {
		labels := map[string]string{}
		if links != "" {
			labels["com.centurylinklabs.watchtower.depends-on"] = links
		}

		return mockUpdate.CreateMockContainerWithConfig(
			id,
			"/"+name,
			"org/"+name+":latest",
			true,
			false,
			time.Now(),
			&dockerContainer.Config{Image: "org/" + name + ":latest", Labels: labels},
		)
	}

	db := dependent("d000000000000000000000000000000000000000000000000000000000000000", "db", "e")
	e := dependent("e000000000000000000000000000000000000000000000000000000000000000", "e", "db")
	c := dependent("c000000000000000000000000000000000000000000000000000000000000000", "c", "db")
	replica := dependent("d100000000000000000000000000000000000000000000000000000000000000", "db-1", "c")

	client := newMockClient(t)
	client.EXPECT().ListContainers(mock.Anything, mock.Anything).
		Return([]*container.Container{db, e, c, replica}, nil).Once()
	client.EXPECT().IsContainerStale(mock.Anything, mock.Anything, mock.Anything, mock.Anything).
		RunAndReturn(func(_ context.Context, ct *container.Container, _ updateConfig.Policy, _ *auth.Session) (bool, container.ImageID, string, error) {
			return ct.Name() == "c", container.ImageID("sha256:new"), "", nil
		})
	client.EXPECT().GetImageAnnotations(mock.Anything, mock.Anything).Return(oci.Annotations{}).Maybe()
	client.EXPECT().StopContainer(mock.Anything, mock.Anything, mock.Anything).Return(nil).Maybe()
	client.EXPECT().RenameContainer(mock.Anything, mock.Anything, mock.Anything).Return(nil).Maybe()
	client.EXPECT().RemoveContainer(mock.Anything, mock.Anything).Return(nil).Maybe()

	// Each replacement's ID is f followed by all but the last character of
	// the ID of the container it replaces, which gives every container its
	// own replacement ID and lets each start identify the replaced container.
	replacementID := func(ct *container.Container) container.ContainerID {
		return "f" + ct.ID()[:len(ct.ID())-1]
	}

	client.EXPECT().CreateContainer(mock.Anything, mock.Anything, mock.Anything).
		RunAndReturn(func(_ context.Context, ct *container.Container, _ string) (container.ContainerID, error) {
			return replacementID(ct), nil
		}).Maybe()

	// Record the order in which the replacements start. Any other start
	// fails.
	var started []string

	client.EXPECT().StartContainerByID(mock.Anything, mock.Anything).
		RunAndReturn(func(_ context.Context, id container.ContainerID) error {
			for _, ct := range []*container.Container{c, replica} {
				if replacementID(ct) == id {
					started = append(started, ct.Name())

					return nil
				}
			}

			return errNoContainer
		}).Maybe()

	report, _, err := update(newTestLogger(t), t.Context(), client, updateParams.Params{}, ratelimit.New(), nil)
	require.NoError(t, err)

	assert.ElementsMatch(t, []string{"db", "e"}, reportNames(report.Skipped()), "both cycle members are skipped")
	assert.Equal(t, []string{"c"}, reportNames(report.Updated()), "the stale container is updated")
	assert.Equal(t, []string{"c", "db-1"}, started, "the dependent restarts after the container it depends on")
}

// TestUpdate_HostConfigDependencyCycle verifies that a cycle closed by host
// config links that name containers by Docker ID is skipped. The app container
// shares the network of vpn through network_mode container:<id>, and vpn
// mounts the volumes of app through volumes-from <id>:ro.
func TestUpdate_HostConfigDependencyCycle(t *testing.T) {
	t.Parallel()

	const (
		appID    = "a000000000000000000000000000000000000000000000000000000000000000"
		vpnID    = "b000000000000000000000000000000000000000000000000000000000000000"
		webID    = "c000000000000000000000000000000000000000000000000000000000000000"
		newWebID = "f000000000000000000000000000000000000000000000000000000000000000"
	)

	// hostContainer returns a running container with the given host config.
	hostContainer := func(id, name string, hostConfig *dockerContainer.HostConfig) *container.Container {
		image := "org/" + name + ":latest"

		return container.NewContainer(nil, &dockerContainer.InspectResponse{
			ID:         id,
			Name:       "/" + name,
			Image:      image,
			State:      &dockerContainer.State{Running: true},
			Created:    time.Now().Format(time.RFC3339Nano),
			HostConfig: hostConfig,
			Config:     &dockerContainer.Config{Image: image, Labels: map[string]string{}},
		}, mockUpdate.CreateMockImageInfo(image))
	}

	app := hostContainer(appID, "app", &dockerContainer.HostConfig{NetworkMode: "container:" + vpnID})
	vpn := hostContainer(vpnID, "vpn", &dockerContainer.HostConfig{VolumesFrom: []string{appID + ":ro"}})
	web := hostContainer(webID, "web", &dockerContainer.HostConfig{})

	client := newMockClient(t)
	client.EXPECT().ListContainers(mock.Anything, mock.Anything).
		Return([]*container.Container{app, vpn, web}, nil).Once()
	client.EXPECT().IsContainerStale(mock.Anything, mock.Anything, mock.Anything, mock.Anything).
		Return(true, container.ImageID("sha256:new"), "", nil)
	client.EXPECT().GetImageAnnotations(mock.Anything, mock.Anything).Return(oci.Annotations{}).Maybe()

	var stopped []string

	client.EXPECT().StopContainer(mock.Anything, mock.Anything, mock.Anything).
		Run(func(_ context.Context, c *container.Container, _ time.Duration) { stopped = append(stopped, c.Name()) }).
		Return(nil).Maybe()
	client.EXPECT().CreateContainer(mock.Anything, mock.Anything, mock.Anything).Return(container.ContainerID(newWebID), nil).Maybe()
	client.EXPECT().RenameContainer(mock.Anything, mock.Anything, mock.Anything).Return(nil).Maybe()
	// The strict mock fails on a start of any container but the replacement.
	client.EXPECT().StartContainerByID(mock.Anything, container.ContainerID(newWebID)).Return(nil).Maybe()
	client.EXPECT().RemoveContainer(mock.Anything, mock.Anything).Return(nil).Maybe()

	report, _, err := update(newTestLogger(t), t.Context(), client, updateParams.Params{}, ratelimit.New(), nil)
	require.NoError(t, err)

	assert.ElementsMatch(t, []string{"app", "vpn"}, reportNames(report.Skipped()), "both cycle members are skipped")
	assert.Equal(t, []string{"web"}, reportNames(report.Updated()), "the container outside the cycle is updated")
	assert.Equal(t, []string{"web"}, stopped, "only the updated container is restarted")
}

// errNoContainer is returned by the fake client for an unknown container ID.
var errNoContainer = errors.New("no such container")

// reportNames returns the container names of the given reports.
func reportNames(reports []*state.ContainerStatus) []string {
	names := make([]string, 0, len(reports))
	for _, r := range reports {
		names = append(names, r.Name())
	}

	return names
}
