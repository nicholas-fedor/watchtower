package runtime

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"testing"
	"testing/fstest"
	"testing/synctest"
	"time"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	dockerSystem "github.com/moby/moby/api/types/system"
	dockerClient "github.com/moby/moby/client"

	mockContainer "github.com/nicholas-fedor/watchtower/internal/container/mocks"
)

// deniedFS serves files from a map but denies a stat of the listed paths, as a
// marker file the process may not read would.
type deniedFS struct {
	fstest.MapFS

	// denied holds the paths whose stat fails with fs.ErrPermission.
	denied map[string]bool
}

// Stat returns fs.ErrPermission for a denied path and the map's file otherwise.
//
// Parameters:
//   - name: Path to stat.
//
// Returns:
//   - fs.FileInfo: Information about the file.
//   - error: fs.ErrPermission for a denied path, or the map's error.
func (f deniedFS) Stat(name string) (fs.FileInfo, error) {
	if f.denied[name] {
		return nil, &fs.PathError{Op: "stat", Path: name, Err: fs.ErrPermission}
	}

	return f.MapFS.Stat(name)
}

// newDeniedFS returns a filesystem with the given marker files that denies a
// stat of the denied paths.
//
// Parameters:
//   - markers: Paths of the marker files that exist.
//   - denied: Paths whose stat fails with fs.ErrPermission.
//
// Returns:
//   - deniedFS: The filesystem.
func newDeniedFS(markers, denied []string) deniedFS {
	files := fstest.MapFS{}
	for _, marker := range markers {
		files[marker] = &fstest.MapFile{}
	}

	deniedPaths := map[string]bool{}
	for _, path := range denied {
		deniedPaths[path] = true
	}

	return deniedFS{MapFS: files, denied: deniedPaths}
}

// TestDetectRuntimeByEnv_PodmanVariable verifies that the lowercase container
// variable, which Podman sets, identifies Podman. It sets environment
// variables, so it runs sequentially.
func TestDetectRuntimeByEnv_PodmanVariable(t *testing.T) {
	// A nonmatching uppercase value keeps an inherited CONTAINER from passing
	// the test. It is set first because Windows treats both names as one
	// variable, so the lowercase value replaces it there.
	t.Setenv("CONTAINER", "docker")
	t.Setenv("container", "podman")

	assert.True(t, detectRuntimeByEnv(newTestLogger(t)))
}

// TestDetectRuntimeByAPI verifies that the version components identify Podman
// and that a failed request is reported.
func TestDetectRuntimeByAPI(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		components []string
		want       bool
	}{
		{name: "Podman", components: []string{"Podman Engine", "Conmon"}, want: true},
		{name: "Docker", components: []string{"Engine", "containerd", "runc"}, want: false},
		{name: "no components", want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			api := newDockerAPI(t)
			expectServerVersion(api, tt.components...)

			got, err := detectRuntimeByAPI(newTestLogger(t), t.Context(), api)
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}

	t.Run("a failed request", func(t *testing.T) {
		t.Parallel()

		api := newDockerAPI(t)
		expectNoServerVersion(api)

		got, err := detectRuntimeByAPI(newTestLogger(t), t.Context(), api)
		require.ErrorContains(t, err, "version failed")
		assert.False(t, got)
	})
}

// TestDetectRuntimeByMarker verifies which runtime marker files identify Podman
// or Docker and that missing markers leave the runtime unknown. A marker the
// process may not read is reported with its path.
func TestDetectRuntimeByMarker(t *testing.T) {
	t.Parallel()

	tests := []struct {
		title   string
		markers []string
		// denied lists the marker paths whose stat fails with a permission error.
		denied []string
		want   containerRuntime
		// wantErrPaths lists the marker paths a failed check must name.
		wantErrPaths []string
	}{
		{title: "should return runtimePodman when Podman marker file exists", markers: []string{"run/.containerenv"}, want: runtimePodman},
		{title: "should return runtimeDocker when Docker marker file exists", markers: []string{".dockerenv"}, want: runtimeDocker},
		{title: "should return runtimeUnknown when neither marker file exists", want: runtimeUnknown},
		{
			title:   "should return runtimePodman when Podman marker exists alongside Docker marker",
			markers: []string{"run/.containerenv", ".dockerenv"},
			want:    runtimePodman,
		},
		{
			title:        "should report a Podman marker that cannot be read",
			denied:       []string{"run/.containerenv"},
			want:         runtimeUnknown,
			wantErrPaths: []string{"/run/.containerenv"},
		},
		{
			title:        "should report a Docker marker that cannot be read",
			denied:       []string{".dockerenv"},
			want:         runtimeUnknown,
			wantErrPaths: []string{"/.dockerenv"},
		},
		{
			title:        "should report both markers when neither can be read",
			denied:       []string{"run/.containerenv", ".dockerenv"},
			want:         runtimeUnknown,
			wantErrPaths: []string{"/run/.containerenv", "/.dockerenv"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.title, func(t *testing.T) {
			t.Parallel()

			result, err := detectRuntimeByMarker(newTestLogger(t), newDeniedFS(tt.markers, tt.denied))
			assert.Equal(t, tt.want, result)

			if tt.wantErrPaths == nil {
				require.NoError(t, err)

				return
			}

			require.ErrorIs(t, err, fs.ErrPermission)

			for _, path := range tt.wantErrPaths {
				assert.ErrorContains(t, err, path)
			}
		})
	}
}

// TestIsPodman verifies that the daemon's answer decides, whatever runtime
// Watchtower itself runs on. Without an answer, the result comes from a marker
// file or else from the environment, and IsPodman reports it as unconfirmed. The
// cases set environment variables, so they run sequentially.
func TestIsPodman(t *testing.T) {
	podmanMarker := newDeniedFS([]string{"run/.containerenv"}, nil)
	dockerMarker := newDeniedFS([]string{".dockerenv"}, nil)

	tests := []struct {
		name string
		// component names the daemon. It is empty when the daemon doesn't answer.
		component string
		fsys      fs.FS
		// containerEnv is the value of the container variable Podman sets.
		containerEnv string
		podman       bool
		confirmed    bool
	}{
		{name: "Podman managed from Docker", component: "Podman Engine", fsys: dockerMarker, podman: true, confirmed: true},
		{name: "Docker managed from Podman", component: "Engine", fsys: podmanMarker, containerEnv: "podman", podman: false, confirmed: true},
		{name: "no answer with a Podman marker", fsys: podmanMarker, podman: true},
		{name: "no answer with a Docker marker and the Podman environment", fsys: dockerMarker, containerEnv: "podman", podman: false},
		{name: "no answer with the Podman environment", fsys: fstest.MapFS{}, containerEnv: "podman", podman: true},
		{
			name:         "no answer with an unreadable marker and the Podman environment",
			fsys:         newDeniedFS(nil, []string{"run/.containerenv"}),
			containerEnv: "podman",
			podman:       true,
		},
		{name: "no answer and nothing else", fsys: fstest.MapFS{}, podman: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// CONTAINER is set first because Windows treats both names as one
			// variable, so the lowercase value replaces it there.
			t.Setenv("CONTAINER", "")
			t.Setenv("container", tt.containerEnv)

			api := newDockerAPI(t)
			if tt.component == "" {
				expectNoServerVersion(api)
			} else {
				expectServerVersion(api, tt.component)
			}

			podman, confirmed := IsPodman(newTestLogger(t), t.Context(), api, tt.fsys)
			assert.Equal(t, tt.podman, podman)
			assert.Equal(t, tt.confirmed, confirmed)
		})
	}
}

// TestIsPodman_DaemonHangs verifies that a version request without a response ends
// after 10 seconds, which leaves the caller the rest of its deadline.
func TestIsPodman_DaemonHangs(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()

		api := newDockerAPI(t)
		api.EXPECT().ServerVersion(mock.Anything, dockerClient.ServerVersionOptions{}).
			RunAndReturn(func(ctx context.Context, _ dockerClient.ServerVersionOptions) (dockerClient.ServerVersionResult, error) {
				<-ctx.Done()

				return dockerClient.ServerVersionResult{}, ctx.Err()
			}).Once()

		start := time.Now()

		podman, confirmed := IsPodman(newTestLogger(t), ctx, api, newDeniedFS([]string{"run/.containerenv"}, nil))
		assert.True(t, podman, "the marker file decides")
		assert.False(t, confirmed)
		assert.Equal(t, 10*time.Second, time.Since(start))
		assert.NoError(t, ctx.Err())
	})
}

// TestDetectRuntimeByEnv verifies which container environment variable values
// identify Podman.
func TestDetectRuntimeByEnv(t *testing.T) {
	tests := []struct {
		title string
		// env lists the variables to set. A nil value unsets the variable.
		env  map[string]*string
		want bool
	}{
		{title: "should return true when CONTAINER is podman", env: map[string]*string{"CONTAINER": new("podman")}, want: true},
		{title: "should return true when CONTAINER is oci", env: map[string]*string{"CONTAINER": new("oci")}, want: true},
		{
			title: "should return false when CONTAINER is docker",
			env:   map[string]*string{"CONTAINER": new("docker"), "container": new("")},
		},
		{
			title: "should return false when CONTAINER is other",
			env:   map[string]*string{"CONTAINER": new("other"), "container": new("")},
		},
		{
			title: "should return false when CONTAINER is not set",
			env:   map[string]*string{"container": new(""), "CONTAINER": nil},
		},
		{
			title: "should return false when CONTAINER is empty",
			env:   map[string]*string{"CONTAINER": new(""), "container": new("")},
		},
	}

	for _, tt := range tests {
		t.Run(tt.title, func(t *testing.T) {
			for name, value := range tt.env {
				// t.Setenv restores the variable, so it is set before it
				// is unset.
				t.Setenv(name, "")

				if value == nil {
					require.NoError(t, os.Unsetenv(name))

					continue
				}

				t.Setenv(name, *value)
			}

			assert.Equal(t, tt.want, detectRuntimeByEnv(newTestLogger(t)))
		})
	}
}

// newDockerAPI returns a mocked Docker API whose client version is available
// for diagnostic logs.
//
// Parameters:
//   - t: Test the mock belongs to.
//
// Returns:
//   - *mockContainer.MockAPIClient: Mocked Docker API.
func newDockerAPI(t *testing.T) *mockContainer.MockAPIClient {
	t.Helper()

	api := mockContainer.NewMockAPIClient(t)
	api.EXPECT().ClientVersion().Return("1.47").Maybe()

	return api
}

// expectServerVersion expects one server version request and answers it with
// the given components.
//
// Parameters:
//   - api: Mocked Docker API.
//   - names: Names of the version components the daemon reports.
func expectServerVersion(api *mockContainer.MockAPIClient, names ...string) {
	components := make([]dockerSystem.ComponentVersion, 0, len(names))
	for _, name := range names {
		components = append(components, dockerSystem.ComponentVersion{Name: name})
	}

	api.EXPECT().ServerVersion(mock.Anything, dockerClient.ServerVersionOptions{}).
		Return(dockerClient.ServerVersionResult{Components: components}, nil).Once()
}

// expectNoServerVersion expects one server version request and fails it.
//
// Parameters:
//   - api: Mocked Docker API.
func expectNoServerVersion(api *mockContainer.MockAPIClient) {
	api.EXPECT().ServerVersion(mock.Anything, dockerClient.ServerVersionOptions{}).
		Return(dockerClient.ServerVersionResult{}, errors.New("version failed")).Once()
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
