package container

import (
	"maps"
	"slices"
	"testing"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"

	dockerContainer "github.com/moby/moby/api/types/container"

	"github.com/nicholas-fedor/watchtower/internal/container/labels"
	"github.com/nicholas-fedor/watchtower/internal/testutil/containerfixture"
	"github.com/nicholas-fedor/watchtower/internal/testutil/logcapture"
)

// TestContainer_LabelLinks_NoConfig verifies that LabelLinks returns an empty
// list for a container without inspect config data instead of panicking.
func TestContainer_LabelLinks_NoConfig(t *testing.T) {
	t.Parallel()

	c := &Container{
		normalizedName: "app",
		containerInfo:  &dockerContainer.InspectResponse{Name: "/app"},
	}

	links, namesItself := c.LabelLinks(false)

	assert.Empty(t, links)
	assert.False(t, namesItself)
}

// TestContainer_LabelLinks_NamesItself verifies that LabelLinks leaves out a
// depends-on entry that matches the container's own name and reports that it
// did.
func TestContainer_LabelLinks_NamesItself(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		dependsOn string
		want      bool
		wantLinks []string
	}{
		{name: "no entry", dependsOn: "", want: false, wantLinks: []string{}},
		{name: "another container", dependsOn: "db", want: false, wantLinks: []string{"db"}},
		{name: "its own name", dependsOn: "db,app", want: true, wantLinks: []string{"db"}},
		{name: "its own name with spaces and a leading slash", dependsOn: " /app ", want: true, wantLinks: []string{}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			containerLabels := map[string]string{}
			if tt.dependsOn != "" {
				containerLabels[labels.DependsOn] = tt.dependsOn
			}

			c := MockContainer(containerfixture.WithName("/app"), containerfixture.WithLabels(containerLabels))

			links, namesItself := c.LabelLinks(false)

			assert.Equal(t, tt.wantLinks, links)
			assert.Equal(t, tt.want, namesItself)
		})
	}
}

// TestContainer_NetworkContainer verifies that only a network mode naming
// another container reports that container.
func TestContainer_NetworkContainer(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		mode string
		want string
	}{
		{name: "container by name", mode: "container:vpn", want: "vpn"},
		{name: "container by ID", mode: "container:0e12a4efaf2c", want: "0e12a4efaf2c"},
		{name: "name with a leading slash", mode: "container:/vpn", want: "vpn"},
		{name: "bridge", mode: "bridge", want: ""},
		{name: "host", mode: "host", want: ""},
		{name: "unset", mode: "", want: ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			c := MockContainer(containerfixture.WithNetworkMode(tt.mode))
			assert.Equal(t, tt.want, c.NetworkContainer())
		})
	}
}

// TestContainer_IPCAndPIDContainers verifies that a container reports the
// containers whose IPC or PID namespace it joins, and no other namespace mode.
func TestContainer_IPCAndPIDContainers(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		hostConfig *dockerContainer.HostConfig
		want       []string
	}{
		{name: "IPC namespace", hostConfig: &dockerContainer.HostConfig{IpcMode: "container:db"}, want: []string{"db"}},
		{name: "PID namespace by name with a leading slash", hostConfig: &dockerContainer.HostConfig{PidMode: "container:/db"}, want: []string{"db"}},
		{
			name:       "both namespaces",
			hostConfig: &dockerContainer.HostConfig{IpcMode: "container:db", PidMode: "container:app"},
			want:       []string{"db", "app"},
		},
		{name: "network namespace", hostConfig: &dockerContainer.HostConfig{NetworkMode: "container:vpn"}},
		{name: "other modes", hostConfig: &dockerContainer.HostConfig{IpcMode: "shareable", PidMode: "host"}},
		{name: "no host config"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			c := NewContainer(nil, &dockerContainer.InspectResponse{Name: "/web", HostConfig: tt.hostConfig}, nil)
			assert.Equal(t, tt.want, c.IPCAndPIDContainers())

			byName := NewContainer(nil, &dockerContainer.InspectResponse{ID: "db-id", Name: "/db"}, nil)
			assert.Equal(t, slices.Contains(tt.want, "db"), c.JoinsIPCOrPIDOf(byName))

			byID := NewContainer(nil, &dockerContainer.InspectResponse{ID: "db", Name: "/postgres"}, nil)
			assert.Equal(t, slices.Contains(tt.want, "db"), c.JoinsIPCOrPIDOf(byID))
		})
	}
}

// TestContainer_Networks verifies that a container reports the networks it
// joins, and none when it joins another container's network namespace, for
// which Podman reports that container's networks.
func TestContainer_Networks(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		mode     string
		networks []string
		want     []string
	}{
		{name: "own networks", mode: "frontnet", networks: []string{"frontnet", "proxynet"}, want: []string{"frontnet", "proxynet"}},
		{name: "another container's namespace", mode: "container:vpn", networks: []string{"frontnet"}, want: nil},
		{name: "no networks", mode: "frontnet", networks: nil, want: nil},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			c := MockContainer(
				containerfixture.WithNetworkMode(tt.mode),
				containerfixture.WithNetworks(tt.networks...),
			)

			var got []string
			if networks := c.Networks(); len(networks) > 0 {
				got = slices.Sorted(maps.Keys(networks))
			}

			assert.Equal(t, tt.want, got)
		})
	}
}

// TestContainer_SetNetworkContainer verifies that the network mode of a
// container joining another container's namespace is set to name that
// container, without changing the inspect data read earlier. A container with
// a network of its own keeps its network mode.
func TestContainer_SetNetworkContainer(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		mode string
		want string
	}{
		{name: "container by ID", mode: "container:0e12a4efaf2c", want: "container:vpn"},
		{name: "container by name", mode: "container:vpn", want: "container:vpn"},
		{name: "bridge", mode: "bridge", want: "bridge"},
		{name: "unset", mode: "", want: ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			c := MockContainer(containerfixture.WithNetworkMode(tt.mode))
			before := c.ContainerInfo()

			c.SetNetworkContainer("vpn")

			assert.Equal(t, tt.want, string(c.ContainerInfo().HostConfig.NetworkMode))
			assert.Equal(t, tt.mode, string(before.HostConfig.NetworkMode), "the inspect data read earlier is not changed")
		})
	}
}

// TestContainer_JoinsNetworkOf verifies that a container joins the network
// namespace of the container its network mode names by name or ID and of no
// other.
func TestContainer_JoinsNetworkOf(t *testing.T) {
	t.Parallel()

	vpn := MockContainer(containerfixture.WithName("/vpn"), containerfixture.WithID("vpn-id"))

	tests := []struct {
		name  string
		mode  string
		other *Container
		want  bool
	}{
		{name: "by name", mode: "container:vpn", other: vpn, want: true},
		{name: "by name with slash", mode: "container:/vpn", other: vpn, want: true},
		{name: "by ID", mode: "container:vpn-id", other: vpn, want: true},
		{name: "another container", mode: "container:db", other: vpn, want: false},
		{name: "own network", mode: "bridge", other: vpn, want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			c := MockContainer(containerfixture.WithName("/app"), containerfixture.WithNetworkMode(tt.mode))
			assert.Equal(t, tt.want, c.JoinsNetworkOf(tt.other))
		})
	}
}

// TestContainer_NeedsRunning verifies that a container needs the container
// whose network it joins and each container a legacy link names, by name or
// ID, but not a volumes-from source or the target of a depends-on label.
func TestContainer_NeedsRunning(t *testing.T) {
	t.Parallel()

	db := MockContainer(containerfixture.WithName("/db"), containerfixture.WithID("db-id"))

	tests := []struct {
		name string
		c    *Container
		want bool
	}{
		{name: "network container", c: MockContainer(containerfixture.WithNetworkMode("container:db")), want: true},
		{name: "legacy link by name", c: MockContainer(containerfixture.WithLinks([]string{"/db:/app/db"})), want: true},
		{name: "legacy link by ID", c: MockContainer(containerfixture.WithLinks([]string{"/db-id:/app/db"})), want: true},
		{name: "legacy link to another container", c: MockContainer(containerfixture.WithLinks([]string{"/cache:/app/cache"})), want: false},
		{name: "volumes-from source", c: MockContainer(containerfixture.WithVolumesFrom([]string{"db"})), want: false},
		{name: "depends-on label", c: MockContainer(containerfixture.WithLabels(map[string]string{labels.DependsOn: "db"})), want: false},
		{name: "no dependency", c: MockContainer(), want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			assert.Equal(t, tt.want, tt.c.NeedsRunning(db))
		})
	}
}

// TestContainer_NeedsOthersRunning verifies that a container needs another
// one running when it joins another's network or has a legacy link, but not
// for a volumes-from source or its own network.
func TestContainer_NeedsOthersRunning(t *testing.T) {
	t.Parallel()

	assert.True(t, MockContainer(containerfixture.WithNetworkMode("container:db")).NeedsOthersRunning())
	assert.True(t, MockContainer(containerfixture.WithLinks([]string{"/db:/app/db"})).NeedsOthersRunning())
	assert.False(t, MockContainer(containerfixture.WithVolumesFrom([]string{"db"})).NeedsOthersRunning())
	assert.False(t, MockContainer(containerfixture.WithNetworkMode("bridge")).NeedsOthersRunning())
}

// TestContainer_ResolvConfPath verifies that a container reports the host
// path of its resolv.conf, and an empty path when the inspect data has none.
func TestContainer_ResolvConfPath(t *testing.T) {
	t.Parallel()

	const path = "/var/lib/docker/containers/vpn-id/resolv.conf"

	assert.Equal(t, path, MockContainer(containerfixture.WithResolvConfPath(path)).ResolvConfPath())
	assert.Empty(t, MockContainer().ResolvConfPath())
}

// TestContainer_CreateConfigTargets verifies that the network container,
// legacy links and volumes-from match another container by the name or full
// ID that Docker stores, in every form Docker stores it. The stored name never
// takes a Compose project prefix, and a container whose name resembles it
// doesn't match. A full ID matches its owner before a container named like it.
// A label dependency doesn't count.
func TestContainer_CreateConfigTargets(t *testing.T) {
	t.Parallel()

	const (
		vpnID = "25e75393800b5c450a6841212a3b92ed28fa35414a586dec9f2c8a520d4910c2"
		appID = "9b738d6a78250d731816cc5020d8cfaf55e605cd510f4d4662688bd9a6c4e0c7"
	)

	redis := MockContainer(containerfixture.WithName("/redis"))
	projectDB := MockContainer(containerfixture.WithName("/shop-db-1"))
	vpn := MockContainer(containerfixture.WithName("/vpn-gateway-1"), containerfixture.WithID(vpnID))
	app := MockContainer(containerfixture.WithName("/app"), containerfixture.WithID(appID))
	data := MockContainer(containerfixture.WithName("/data"))
	replica := MockContainer(containerfixture.WithName("/data-1"))
	// A container named like another container's ID.
	impostor := MockContainer(containerfixture.WithName("/" + appID))
	others := []*Container{redis, projectDB, vpn, app, data, replica, impostor}

	compose := containerfixture.WithLabels(map[string]string{"com.docker.compose.project": "shop"})

	tests := []struct {
		name    string
		updates []containerfixture.Update
		want    []*Container
	}{
		{
			name:    "legacy links with and without a leading slash",
			updates: []containerfixture.Update{containerfixture.WithLinks([]string{"/redis:/shop-app-1/redis", "data:data"})},
			want:    []*Container{redis, data},
		},
		{
			name:    "legacy links from a Compose project",
			updates: []containerfixture.Update{compose, containerfixture.WithLinks([]string{"/redis:/shop-app-1/redis", "/shop-db-1:/shop-app-1/db"})},
			want:    []*Container{redis, projectDB},
		},
		{
			name:    "network mode by name from a Compose project",
			updates: []containerfixture.Update{compose, containerfixture.WithNetworkMode("container:vpn-gateway-1")},
			want:    []*Container{vpn},
		},
		{
			name:    "network mode name with a leading slash",
			updates: []containerfixture.Update{containerfixture.WithNetworkMode("container:/vpn-gateway-1")},
			want:    []*Container{vpn},
		},
		{
			name:    "network mode by full ID",
			updates: []containerfixture.Update{compose, containerfixture.WithNetworkMode("container:" + vpnID)},
			want:    []*Container{vpn},
		},
		{
			name:    "volumes-from names with modes, a leading slash and an empty spec",
			updates: []containerfixture.Update{compose, containerfixture.WithVolumesFrom([]string{"", "/app:rw", "redis:ro"})},
			want:    []*Container{redis, app},
		},
		{
			name:    "volumes-from by full ID names the ID owner, not a container named like it",
			updates: []containerfixture.Update{containerfixture.WithVolumesFrom([]string{appID})},
			want:    []*Container{app},
		},
		{
			name:    "volumes-from with a suffix that is not a mode",
			updates: []containerfixture.Update{containerfixture.WithVolumesFrom([]string{"app:latest"})},
			want:    nil,
		},
		{
			name:    "a name that is a service or replica of the stored name",
			updates: []containerfixture.Update{containerfixture.WithLinks([]string{"/db:/shop-app-1/db"}), containerfixture.WithVolumesFrom([]string{"data-2"})},
			want:    nil,
		},
		{
			name:    "a label dependency",
			updates: []containerfixture.Update{containerfixture.WithLabels(map[string]string{labels.DependsOn: "redis"})},
			want:    nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			c := MockContainer(append([]containerfixture.Update{containerfixture.WithName("/shop-app-1")}, tt.updates...)...)
			assert.Equal(t, tt.want, c.CreateConfigTargets(others))
		})
	}

	assert.Empty(t, MockContainer(containerfixture.WithNetworkMode("container:redis")).CreateConfigTargets(nil))

	byName := MockContainer(containerfixture.WithVolumesFrom([]string{appID}))
	assert.Equal(t, []*Container{impostor}, byName.CreateConfigTargets([]*Container{redis, impostor}),
		"a name like an ID matches when no container of others has that ID")

	self := MockContainer(containerfixture.WithName("/loop"), containerfixture.WithNetworkMode("container:loop"))
	assert.Empty(t, self.CreateConfigTargets([]*Container{self}), "a container never targets itself")
}

// TestContainer_CreateConfigTargets_MalformedLinks verifies that
// CreateConfigTargets skips a legacy link that lacks a container name or an
// alias and logs a warning for it. Docker never stores such a link.
func TestContainer_CreateConfigTargets_MalformedLinks(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		link string
	}{
		{name: "no colon", link: "redis"},
		{name: "no container name", link: ":alias"},
		{name: "no alias", link: "redis:"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			log, logs := logcapture.NewJSON(zerolog.DebugLevel)
			c := MockContainer(containerfixture.WithLinks([]string{tt.link}))
			c.log = log

			assert.Empty(t, c.CreateConfigTargets([]*Container{MockContainer(containerfixture.WithName("/redis"))}))
			assert.Equal(t,
				[]string{"Invalid link format in host config, expected 'name:alias'"},
				logcapture.Messages(t, logs.String(), "warn"),
			)
		})
	}
}

// TestContainer_SetStartBindings verifies that a container gets the network
// mode, the legacy links, and the volumes-from entries of an earlier inspection,
// without a change to inspect data read before.
func TestContainer_SetStartBindings(t *testing.T) {
	t.Parallel()

	earlier := MockContainer(
		containerfixture.WithNetworkMode("container:vpn"),
		containerfixture.WithLinks([]string{"/db:/app/db"}),
		containerfixture.WithVolumesFrom([]string{"vpn:ro"}),
	)
	earlier.SetVolumesFromDestinations([]string{"/data"})

	c := MockContainer(
		containerfixture.WithNetworkMode("container:0e12a4efaf2c"),
		containerfixture.WithLinks([]string{"/db-replaced-0e12a4efaf2c:/app/db"}),
		containerfixture.WithVolumesFrom([]string{"0e12a4efaf2c:ro"}),
	)
	before := c.ContainerInfo()

	c.SetStartBindings(earlier.StartBindings())
	assert.Equal(t, earlier.StartBindings(), c.StartBindings())
	assert.Equal(t, "vpn", c.NetworkContainer())
	assert.Equal(t, []string{"vpn:ro"}, c.GetCreateHostConfig().VolumesFrom)
	assert.Equal(t, []string{"/data"}, c.VolumesFromDestinations())
	assert.Equal(t, "container:0e12a4efaf2c", string(before.HostConfig.NetworkMode))
	assert.Equal(t, []string{"0e12a4efaf2c:ro"}, before.HostConfig.VolumesFrom)

	// A container without a host config has no bindings to set.
	bare := NewContainer(nil, &dockerContainer.InspectResponse{}, nil)
	bare.SetStartBindings(earlier.StartBindings())
	assert.Equal(t, StartBindings{}, bare.StartBindings())
}

// TestContainer_CanStartWith verifies that a container can start when both the
// container whose network it joins and the one it links to run.
func TestContainer_CanStartWith(t *testing.T) {
	t.Parallel()

	named := func(name string, state dockerContainer.State) *Container {
		return MockContainer(
			containerfixture.WithName("/"+name),
			containerfixture.WithID(name+"-id"),
			containerfixture.WithContainerState(state),
		)
	}

	vpn := named("vpn", dockerContainer.State{Running: true})
	db := named("db", dockerContainer.State{Running: true})
	app := MockContainer(
		containerfixture.WithNetworkMode("container:vpn"),
		containerfixture.WithLinks([]string{"/db:/app/db"}),
	)

	assert.True(t, app.CanStartWith([]*Container{vpn, db}))
	assert.False(t, app.CanStartWith([]*Container{vpn}))
	assert.False(t, app.CanStartWith(nil))
	assert.True(t, app.CanStartWith([]*Container{vpn}, named("db", dockerContainer.State{})))
	assert.False(t, app.CanStartWith([]*Container{vpn, named("db", dockerContainer.State{})}))
	assert.False(t, app.CanStartWith([]*Container{vpn, named("db", dockerContainer.State{Running: true, Restarting: true})}))
}
