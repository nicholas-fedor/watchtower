package container

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	dockerspec "github.com/moby/docker-image-spec/specs-go/v1"
	dockerContainer "github.com/moby/moby/api/types/container"
)

// TestRestartsAutomatically verifies that every restart policy except "no"
// counts as restarting, and that a container without inspect data counts as
// restarting, since its policy is unknown.
func TestRestartsAutomatically(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		info *dockerContainer.InspectResponse
		want bool
	}{
		{name: "no inspect data", info: nil, want: true},
		{name: "no host config", info: &dockerContainer.InspectResponse{}, want: true},
		{name: "empty policy", info: withRestartPolicy(""), want: false},
		{name: "no", info: withRestartPolicy(dockerContainer.RestartPolicyDisabled), want: false},
		{name: "always", info: withRestartPolicy(dockerContainer.RestartPolicyAlways), want: true},
		{name: "unless-stopped", info: withRestartPolicy(dockerContainer.RestartPolicyUnlessStopped), want: true},
		{name: "on-failure", info: withRestartPolicy(dockerContainer.RestartPolicyOnFailure), want: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			assert.Equal(t, tt.want, NewContainer(nil, tt.info, nil).RestartsAutomatically())
		})
	}
}

// TestRestartPolicy verifies that a container reports its inspected restart
// policy with the retry count, and the zero value without inspect data.
func TestRestartPolicy(t *testing.T) {
	t.Parallel()

	onFailure := dockerContainer.RestartPolicy{Name: dockerContainer.RestartPolicyOnFailure, MaximumRetryCount: 3}

	tests := []struct {
		name string
		info *dockerContainer.InspectResponse
		want dockerContainer.RestartPolicy
	}{
		{name: "no inspect data", info: nil},
		{name: "no host config", info: &dockerContainer.InspectResponse{}},
		{
			name: "on-failure with a retry count",
			info: &dockerContainer.InspectResponse{HostConfig: &dockerContainer.HostConfig{RestartPolicy: onFailure}},
			want: onFailure,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			assert.Equal(t, tt.want, NewContainer(nil, tt.info, nil).RestartPolicy())
		})
	}
}

// withRestartPolicy returns inspect data whose host config has the named
// restart policy.
func withRestartPolicy(name dockerContainer.RestartPolicyMode) *dockerContainer.InspectResponse {
	return &dockerContainer.InspectResponse{
		HostConfig: &dockerContainer.HostConfig{RestartPolicy: dockerContainer.RestartPolicy{Name: name}},
	}
}

// TestGetCreateConfig_RemovesEveryImageDefault verifies that the configuration
// of a recreated container leaves out its old image's values, which Docker
// replaces with the new image's. When a later version of Docker's image config
// adds a field, the test fails until the fixture sets it.
func TestGetCreateConfig_RemovesEveryImageDefault(t *testing.T) {
	t.Parallel()

	imageConfig := dockerspec.DockerOCIImageConfig{
		User:         "1000",
		ExposedPorts: map[string]struct{}{"80/tcp": {}},
		Env:          []string{"KEY=value"},
		Entrypoint:   []string{"/entrypoint"},
		Cmd:          []string{"serve"},
		Volumes:      map[string]struct{}{"/data": {}},
		WorkingDir:   "/app",
		Labels:       map[string]string{"key": "value"},
		StopSignal:   "SIGQUIT",
		ArgsEscaped:  true, //nolint:staticcheck // Docker still copies the deprecated field.
		Healthcheck: &dockerspec.HealthcheckConfig{
			Test:          []string{"CMD", "true"},
			Interval:      1,
			Timeout:       2,
			StartPeriod:   3,
			StartInterval: 4,
			Retries:       5,
		},
	}

	healthcheck := reflect.ValueOf(*imageConfig.Healthcheck)
	for i := range healthcheck.NumField() {
		require.False(t, healthcheck.Field(i).IsZero(), "the fixture must set the health check's %s", healthcheck.Type().Field(i).Name)
	}

	// Both types share their field names and JSON keys. Decoding the image
	// config gives the container every value of its image.
	encoded, err := json.Marshal(imageConfig)
	require.NoError(t, err)

	c := MockContainer()
	c.imageInfo.Config = &imageConfig
	c.containerInfo.Config = &dockerContainer.Config{}
	require.NoError(t, json.Unmarshal(encoded, c.containerInfo.Config))

	before := reflect.ValueOf(*c.containerInfo.Config)
	after := reflect.ValueOf(*c.GetCreateConfig(false))

	for _, field := range reflect.VisibleFields(reflect.TypeFor[dockerspec.DockerOCIImageConfig]()) {
		// Docker doesn't copy OnBuild and Shell to a container.
		if field.Anonymous || field.Name == "OnBuild" || field.Name == "Shell" {
			continue
		}

		require.True(t, before.FieldByName(field.Name).IsValid(), "the container config has no %s", field.Name)
		require.False(t, before.FieldByName(field.Name).IsZero(), "the fixture must set the image's %s", field.Name)
		assert.Empty(t, after.FieldByName(field.Name).Interface(), "%s must come from the new image", field.Name)
	}
}

// TestGetCreateConfig_StopSignal verifies that a recreated container leaves the
// stop signal to its image unless it has its own. For a container, Docker
// reports the text that the user or the image set, so a number there is the
// user's own signal. Podman reports a number for every container.
func TestGetCreateConfig_StopSignal(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		stopSignal  string
		imageSignal string
		onDocker    string
		onPodman    string
	}{
		{name: "neither sets a signal", stopSignal: "", imageSignal: "", onDocker: "", onPodman: ""},
		{name: "same name", stopSignal: "SIGQUIT", imageSignal: "SIGQUIT", onDocker: "", onPodman: ""},
		{name: "own name", stopSignal: "SIGUSR1", imageSignal: "SIGQUIT", onDocker: "SIGUSR1", onPodman: "SIGUSR1"},
		{name: "own name without an image signal", stopSignal: "SIGTERM", imageSignal: "", onDocker: "SIGTERM", onPodman: "SIGTERM"},
		{name: "number of the image's name", stopSignal: "3", imageSignal: "SIGQUIT", onDocker: "3", onPodman: ""},
		{name: "own number", stopSignal: "2", imageSignal: "SIGQUIT", onDocker: "2", onPodman: "2"},
		{name: "number that only macOS gives the image's name", stopSignal: "30", imageSignal: "SIGUSR1", onDocker: "30", onPodman: "30"},
		{name: "default number without an image signal", stopSignal: "15", imageSignal: "", onDocker: "15", onPodman: ""},
		{name: "own number without an image signal", stopSignal: "2", imageSignal: "", onDocker: "2", onPodman: "2"},
		{name: "default number with an image signal", stopSignal: "15", imageSignal: "SIGQUIT", onDocker: "15", onPodman: "15"},
		{name: "unknown image signal", stopSignal: "3", imageSignal: "SIGUNKNOWN", onDocker: "3", onPodman: "3"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			c := MockContainer()
			c.containerInfo.Config.StopSignal = tt.stopSignal
			c.imageInfo.Config.StopSignal = tt.imageSignal

			assert.Equal(t, tt.onDocker, c.GetCreateConfig(false).StopSignal, "on Docker")
			assert.Equal(t, tt.onPodman, c.GetCreateConfig(true).StopSignal, "on Podman")
		})
	}
}

// TestPodmanSignalNumber verifies that signal names resolve to Linux's numbers
// on every platform that runs the test. macOS numbers SIGUSR1 as 30 and SIGCHLD
// as 20, and has no realtime signals.
func TestPodmanSignalNumber(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		want   int
		wantOK bool
	}{
		{name: "SIGTERM", want: 15, wantOK: true},
		{name: "SIGUSR1", want: 10, wantOK: true},
		{name: "SIGCHLD", want: 17, wantOK: true},
		{name: "QUIT", want: 3, wantOK: true},
		{name: "sigint", want: 2, wantOK: true},
		{name: "SIGRTMIN", want: 34, wantOK: true},
		{name: "SIGRTMIN+3", want: 37, wantOK: true},
		{name: "SIGRTMAX-2", want: 62, wantOK: true},
		{name: "SIGRTMAX", want: 64, wantOK: true},
		{name: "SIGUNKNOWN"},
		{name: "SIGRTMIN+x"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got, ok := podmanSignalNumber(tt.name)
			assert.Equal(t, tt.wantOK, ok)

			if tt.wantOK {
				assert.Equal(t, tt.want, got)
			}
		})
	}
}

// TestSliceSubtract verifies that SliceSubtract correctly removes matching elements.
// It ensures the result contains only unique elements from the first slice.
func TestSliceSubtract(t *testing.T) {
	t.Parallel()

	slice := []string{"a", "b", "c"}
	subtractFrom := []string{"a", "c"}

	result := sliceSubtract(slice, subtractFrom)
	assert.Equal(t, []string{"b"}, result)
	assert.Equal(t, []string{"a", "b", "c"}, slice)
	assert.Equal(t, []string{"a", "c"}, subtractFrom)
}

// TestStringMapSubtract verifies that StringMapSubtract removes matching key-value pairs.
// It ensures the result contains only differing or unique entries from the first map.
func TestStringMapSubtract(t *testing.T) {
	t.Parallel()

	map1 := map[string]string{"a": "a", "b": "b", "c": "sea"}
	map2 := map[string]string{"a": "a", "c": "c"}

	result := stringMapSubtract(map1, map2)
	assert.Equal(t, map[string]string{"b": "b", "c": "sea"}, result)
	assert.Equal(t, map[string]string{"a": "a", "b": "b", "c": "sea"}, map1)
	assert.Equal(t, map[string]string{"a": "a", "c": "c"}, map2)
}

// TestStructMapSubtract verifies that StructMapSubtract removes matching keys.
// It ensures the result contains only keys unique to the first map.
func TestStructMapSubtract(t *testing.T) {
	t.Parallel()

	emptyStruct := struct{}{}
	map1 := map[string]struct{}{"a": emptyStruct, "b": emptyStruct, "c": emptyStruct}
	map2 := map[string]struct{}{"a": emptyStruct, "c": emptyStruct}

	result := structMapSubtract(map1, map2)
	assert.Equal(t, map[string]struct{}{"b": emptyStruct}, result)
	assert.Equal(t, map[string]struct{}{"a": emptyStruct, "b": emptyStruct, "c": emptyStruct}, map1)
	assert.Equal(t, map[string]struct{}{"a": emptyStruct, "c": emptyStruct}, map2)
}
