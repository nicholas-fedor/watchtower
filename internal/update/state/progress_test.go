package state

import (
	"errors"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	dockerspec "github.com/moby/docker-image-spec/specs-go/v1"
	dockerContainer "github.com/moby/moby/api/types/container"
	dockerImage "github.com/moby/moby/api/types/image"

	"github.com/nicholas-fedor/watchtower/internal/container"
	"github.com/nicholas-fedor/watchtower/internal/container/labels"
	"github.com/nicholas-fedor/watchtower/internal/container/oci"
	"github.com/nicholas-fedor/watchtower/internal/container/provenance"
	updateConfig "github.com/nicholas-fedor/watchtower/internal/settings/config/update"
	"github.com/nicholas-fedor/watchtower/internal/testutil/containerfixture"
	"github.com/nicholas-fedor/watchtower/internal/testutil/modelfixture"
	updateParams "github.com/nicholas-fedor/watchtower/internal/update/params"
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

func TestUpdateFromContainer(t *testing.T) {
	type args struct {
		container *container.Container
		newImage  container.ImageID
		state     State
		params    updateParams.Params
	}

	tests := []struct {
		name string
		args args
		want *ContainerStatus
	}{
		{
			name: "basic container update",
			args: args{
				container: statusContainer("cont1", "img1", "container1", "image1:latest"),
				newImage:  "img2",
				state:     ScannedState,
				params:    updateParams.Params{},
			},
			want: &ContainerStatus{
				containerID:    "cont1",
				oldImage:       "img1",
				newImage:       "img2",
				containerName:  "container1",
				imageName:      "image1:latest",
				containerError: nil,
				state:          ScannedState,
				monitorOnly:    false,
			},
		},
		{
			name: "empty container fields",
			args: args{
				container: statusContainer("", "", "", ""),
				newImage:  "",
				state:     UnknownState,
				params:    updateParams.Params{},
			},
			want: &ContainerStatus{
				containerID:    "",
				oldImage:       "",
				newImage:       "",
				containerName:  "",
				imageName:      "unknown:latest", // The model names a missing image unknown:latest.
				containerError: nil,
				state:          UnknownState,
				monitorOnly:    false,
			},
		},
		{
			name: "monitor-only container",
			args: args{
				container: statusContainer("cont3", "img3", "container3", "image3:latest"),
				newImage:  "img4",
				state:     ScannedState,
				params:    updateParams.Params{Policy: updateConfig.Policy{MonitorOnly: true}},
			},
			want: &ContainerStatus{
				containerID:    "cont3",
				oldImage:       "img3",
				newImage:       "img4",
				containerName:  "container3",
				imageName:      "image3:latest",
				containerError: nil,
				state:          ScannedState,
				monitorOnly:    true,
			},
		},
		{
			name: "empty monitor-only container",
			args: args{
				container: statusContainer("", "", "", "", monitorOnly),
				newImage:  "",
				state:     UnknownState,
				params:    updateParams.Params{},
			},
			want: &ContainerStatus{
				containerID:    "",
				oldImage:       "",
				newImage:       "",
				containerName:  "",
				imageName:      "unknown:latest", // The model names a missing image unknown:latest.
				containerError: nil,
				state:          UnknownState,
				monitorOnly:    true,
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := updateFromContainer(newTestLogger(t),
				tt.args.container,
				tt.args.newImage,
				tt.args.state,
				tt.args.params,
			)
			if got.containerID != tt.want.containerID ||
				got.oldImage != tt.want.oldImage ||
				got.newImage != tt.want.newImage ||
				got.containerName != tt.want.containerName ||
				got.imageName != tt.want.imageName ||
				got.state != tt.want.state ||
				got.monitorOnly != tt.want.monitorOnly {
				t.Errorf("updateFromContainer(testLog(), ) = %+v, want %+v", got, tt.want)
			}
			// Handle error field separately
			if (got.containerError == nil) != (tt.want.containerError == nil) {
				t.Errorf(
					"updateFromContainer(testLog(), ) error = %v, want %v",
					got.containerError,
					tt.want.containerError,
				)
			} else if got.containerError != nil && !errors.Is(got.containerError, tt.want.containerError) {
				t.Errorf(
					"updateFromContainer(testLog(), ) error message = %v, want %v",
					got.containerError,
					tt.want.containerError,
				)
			}
		})
	}
}

func TestProgress_AddSkipped(t *testing.T) {
	type args struct {
		container *container.Container
		err       error
		params    updateParams.Params
	}

	tests := []struct {
		name string
		m    Progress
		args args
		want Progress
	}{
		{
			name: "add skipped with error",
			m:    Progress{},
			args: args{
				container: statusContainer("cont1", "img1", "container1", "image1:latest"),
				err:       errors.New("skipped due to policy"),
				params:    updateParams.Params{},
			},
			want: Progress{
				"cont1": &ContainerStatus{
					containerID:    "cont1",
					oldImage:       "img1",
					newImage:       "img1",
					containerName:  "container1",
					imageName:      "image1:latest",
					containerError: errors.New("skipped due to policy"),
					state:          SkippedState,
					monitorOnly:    false,
				},
			},
		},
		{
			name: "add skipped without error",
			m:    Progress{},
			args: args{
				container: statusContainer("cont2", "img2", "container2", "image2:latest"),
				err:       nil,
				params:    updateParams.Params{},
			},
			want: Progress{
				"cont2": &ContainerStatus{
					containerID:    "cont2",
					oldImage:       "img2",
					newImage:       "img2",
					containerName:  "container2",
					imageName:      "image2:latest",
					containerError: nil,
					state:          SkippedState,
					monitorOnly:    false,
				},
			},
		},
		{
			name: "add skipped monitor-only with error",
			m:    Progress{},
			args: args{
				container: statusContainer("cont3", "img3", "container3", "image3:latest", monitorOnly),
				err:       errors.New("monitor-only skipped"),
				params:    updateParams.Params{},
			},
			want: Progress{
				"cont3": &ContainerStatus{
					containerID:    "cont3",
					oldImage:       "img3",
					newImage:       "img3",
					containerName:  "container3",
					imageName:      "image3:latest",
					containerError: errors.New("monitor-only skipped"),
					state:          SkippedState,
					monitorOnly:    true,
				},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.m.AddSkipped(newTestLogger(t), tt.args.container, tt.args.err, tt.args.params)

			if len(tt.m) != len(tt.want) {
				t.Errorf("Progress.AddSkipped(testLog(), ) map length = %d, want %d", len(tt.m), len(tt.want))

				return
			}

			for id, gotStatus := range tt.m {
				wantStatus := tt.want[id]
				if gotStatus.containerID != wantStatus.containerID ||
					gotStatus.oldImage != wantStatus.oldImage ||
					gotStatus.newImage != wantStatus.newImage ||
					gotStatus.containerName != wantStatus.containerName ||
					gotStatus.imageName != wantStatus.imageName ||
					gotStatus.state != wantStatus.state ||
					gotStatus.monitorOnly != wantStatus.monitorOnly {
					t.Errorf(
						"Progress.AddSkipped(testLog(), ) status for %v = %+v, want %+v",
						id,
						gotStatus,
						wantStatus,
					)
				}

				if gotStatus.Error() != wantStatus.Error() {
					t.Errorf(
						"Progress.AddSkipped(testLog(), ) error for %v = %v, want %v",
						id,
						gotStatus.Error(),
						wantStatus.Error(),
					)
				}
			}
		})
	}
}

func TestProgress_AddFailed(t *testing.T) {
	c := statusContainer("cont1", "img1", "container1", "image1:latest")

	progress := Progress{}
	failErr := errors.New("registry rate limited")
	progress.AddFailed(newTestLogger(t), c, failErr, updateParams.Params{})

	got := progress["cont1"]
	if got == nil {
		t.Fatal("Progress.AddFailed did not store the container")
	}

	if got.state != FailedState {
		t.Errorf("Progress.AddFailed state = %v, want %v", got.state, FailedState)
	}

	if got.Error() != failErr.Error() {
		t.Errorf("Progress.AddFailed error = %v, want %v", got.Error(), failErr.Error())
	}
}

func TestProgress_AddScanned(t *testing.T) {
	type args struct {
		container *container.Container
		newImage  container.ImageID
		params    updateParams.Params
	}

	tests := []struct {
		name string
		m    Progress
		args args
		want Progress
	}{
		{
			name: "add scanned with new image",
			m:    Progress{},
			args: args{
				container: statusContainer("cont1", "img1", "container1", "image1:latest"),
				newImage:  "img2",
				params:    updateParams.Params{},
			},
			want: Progress{
				"cont1": &ContainerStatus{
					containerID:    "cont1",
					oldImage:       "img1",
					newImage:       "img2",
					containerName:  "container1",
					imageName:      "image1:latest",
					containerError: nil,
					state:          ScannedState,
					monitorOnly:    false,
				},
			},
		},
		{
			name: "add scanned with same image",
			m:    Progress{},
			args: args{
				container: statusContainer("cont2", "img2", "container2", "image2:latest"),
				newImage:  "img2",
				params:    updateParams.Params{},
			},
			want: Progress{
				"cont2": &ContainerStatus{
					containerID:    "cont2",
					oldImage:       "img2",
					newImage:       "img2",
					containerName:  "container2",
					imageName:      "image2:latest",
					containerError: nil,
					state:          ScannedState,
					monitorOnly:    false,
				},
			},
		},
		{
			name: "add scanned monitor-only with new image",
			m:    Progress{},
			args: args{
				container: statusContainer("cont3", "img3", "container3", "image3:latest", monitorOnly),
				newImage:  "img4",
				params:    updateParams.Params{},
			},
			want: Progress{
				"cont3": &ContainerStatus{
					containerID:    "cont3",
					oldImage:       "img3",
					newImage:       "img4",
					containerName:  "container3",
					imageName:      "image3:latest",
					containerError: nil,
					state:          ScannedState,
					monitorOnly:    true,
				},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.m.AddScanned(newTestLogger(t), tt.args.container, tt.args.newImage, tt.args.params)

			if len(tt.m) != len(tt.want) {
				t.Errorf("Progress.AddScanned(testLog(), ) map length = %d, want %d", len(tt.m), len(tt.want))

				return
			}

			for id, gotStatus := range tt.m {
				wantStatus := tt.want[id]
				if gotStatus.containerID != wantStatus.containerID ||
					gotStatus.oldImage != wantStatus.oldImage ||
					gotStatus.newImage != wantStatus.newImage ||
					gotStatus.containerName != wantStatus.containerName ||
					gotStatus.imageName != wantStatus.imageName ||
					gotStatus.state != wantStatus.state ||
					gotStatus.monitorOnly != wantStatus.monitorOnly {
					t.Errorf(
						"Progress.AddScanned(testLog(), ) status for %v = %+v, want %+v",
						id,
						gotStatus,
						wantStatus,
					)
				}

				if (gotStatus.containerError == nil) != (wantStatus.containerError == nil) {
					t.Errorf(
						"Progress.AddScanned(testLog(), ) error for %v = %v, want %v",
						id,
						gotStatus.containerError,
						wantStatus.containerError,
					)
				} else if gotStatus.containerError != nil && !errors.Is(gotStatus.containerError, wantStatus.containerError) {
					t.Errorf(
						"Progress.AddScanned(testLog(), ) error message for %v = %v, want %v",
						id,
						gotStatus.containerError,
						wantStatus.containerError,
					)
				}
			}
		})
	}
}

// TestProgress_StatusOf verifies that a container is tracked by its own status
// or by the status of the container it replaced earlier in the session. An empty
// ID never matches a status without a new container.
func TestProgress_StatusOf(t *testing.T) {
	t.Parallel()

	progress := Progress{
		"cont1": &ContainerStatus{containerID: "cont1", newContainerID: "new1"},
		"cont2": &ContainerStatus{containerID: "cont2"},
	}

	tests := []struct {
		containerID container.ContainerID
		wantStatus  container.ContainerID
	}{
		{containerID: "cont1", wantStatus: "cont1"},
		{containerID: "cont2", wantStatus: "cont2"},
		{containerID: "new1", wantStatus: "cont1"},
		{containerID: "other", wantStatus: ""},
		{containerID: "", wantStatus: ""},
	}

	for _, tt := range tests {
		if tt.wantStatus == "" {
			assert.Nil(t, progress.StatusOf(tt.containerID), tt.containerID)

			continue
		}

		assert.Same(t, progress[tt.wantStatus], progress.StatusOf(tt.containerID), tt.containerID)
	}
}

func TestProgress_UpdateFailed(t *testing.T) {
	type args struct {
		failures map[container.ContainerID]error
	}

	tests := []struct {
		name string
		m    Progress
		args args
		want Progress
	}{
		{
			name: "update single failed container",
			m: Progress{
				"cont1": &ContainerStatus{state: ScannedState, containerID: "cont1"},
			},
			args: args{
				failures: map[container.ContainerID]error{
					"cont1": errors.New("update failed"),
				},
			},
			want: Progress{
				"cont1": &ContainerStatus{
					state:          FailedState,
					containerID:    "cont1",
					containerError: errors.New("update failed"),
				},
			},
		},
		{
			name: "new failure clears the rate limit details",
			m: Progress{
				"cont1": &ContainerStatus{
					state:             FailedState,
					containerID:       "cont1",
					containerError:    errors.New("registry rate limited"),
					rateLimitAttempts: 16,
					rateLimitElapsed:  161 * time.Second,
				},
			},
			args: args{
				failures: map[container.ContainerID]error{
					"cont1": errors.New("failed to start container"),
				},
			},
			want: Progress{
				"cont1": &ContainerStatus{
					state:          FailedState,
					containerID:    "cont1",
					containerError: errors.New("failed to start container"),
				},
			},
		},
		{
			name: "update multiple failed containers",
			m: Progress{
				"cont1": &ContainerStatus{state: ScannedState, containerID: "cont1"},
				"cont2": &ContainerStatus{state: UpdatedState, containerID: "cont2"},
			},
			args: args{
				failures: map[container.ContainerID]error{
					"cont1": errors.New("timeout"),
					"cont2": errors.New("permission denied"),
				},
			},
			want: Progress{
				"cont1": &ContainerStatus{
					state:          FailedState,
					containerID:    "cont1",
					containerError: errors.New("timeout"),
				},
				"cont2": &ContainerStatus{
					state:          FailedState,
					containerID:    "cont2",
					containerError: errors.New("permission denied"),
				},
			},
		},
		{
			name: "no failures",
			m: Progress{
				"cont1": &ContainerStatus{state: ScannedState, containerID: "cont1"},
			},
			args: args{
				failures: map[container.ContainerID]error{},
			},
			want: Progress{
				"cont1": &ContainerStatus{state: ScannedState, containerID: "cont1"},
			},
		},
		{
			name: "failure of the container that replaced a tracked one",
			m: Progress{
				"cont1": &ContainerStatus{state: UpdatedState, containerID: "cont1", newContainerID: "new1"},
			},
			args: args{
				failures: map[container.ContainerID]error{
					"new1": errors.New("rebind failed"),
				},
			},
			want: Progress{
				"cont1": &ContainerStatus{
					state:          FailedState,
					containerID:    "cont1",
					containerError: errors.New("rebind failed"),
				},
			},
		},
		{
			name: "failure of the container that replaced a failed one keeps the first failure",
			m: Progress{
				"cont1": &ContainerStatus{
					state:          FailedState,
					containerID:    "cont1",
					newContainerID: "new1",
					containerError: errors.New("compose apply failed"),
				},
			},
			args: args{
				failures: map[container.ContainerID]error{
					"new1": errors.New("rebind failed"),
				},
			},
			want: Progress{
				"cont1": &ContainerStatus{
					state:          FailedState,
					containerID:    "cont1",
					containerError: errors.New("compose apply failed"),
				},
			},
		},
		{
			name: "failure container not in progress map",
			m: Progress{
				"cont1": &ContainerStatus{state: ScannedState, containerID: "cont1"},
			},
			args: args{
				failures: map[container.ContainerID]error{
					"cont2": errors.New("container not found"),
				},
			},
			want: Progress{
				"cont1": &ContainerStatus{state: ScannedState, containerID: "cont1"},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.m.UpdateFailed(newTestLogger(t), tt.args.failures)

			if len(tt.m) != len(tt.want) {
				t.Errorf(
					"Progress.UpdateFailed(testLog(), ) map length = %d, want %d",
					len(tt.m),
					len(tt.want),
				)

				return
			}

			for id, gotStatus := range tt.m {
				wantStatus := tt.want[id]
				if gotStatus.containerID != wantStatus.containerID ||
					gotStatus.oldImage != wantStatus.oldImage ||
					gotStatus.newImage != wantStatus.newImage ||
					gotStatus.containerName != wantStatus.containerName ||
					gotStatus.imageName != wantStatus.imageName ||
					gotStatus.state != wantStatus.state {
					t.Errorf(
						"Progress.UpdateFailed(testLog(), ) status for %v = %+v, want %+v",
						id,
						gotStatus,
						wantStatus,
					)
				}

				if gotStatus.Error() != wantStatus.Error() {
					t.Errorf(
						"Progress.UpdateFailed(testLog(), ) error for %v = %v, want %v",
						id,
						gotStatus.Error(),
						wantStatus.Error(),
					)
				}

				assert.Equal(t, wantStatus.RateLimitAttempts(), gotStatus.RateLimitAttempts())
				assert.Equal(t, wantStatus.RateLimitElapsed(), gotStatus.RateLimitElapsed())
			}
		})
	}
}

// TestProgress_UpdateSkipped checks that a skip marks only the container's own
// status. An earlier failure is kept. A skipped replacement or a container the
// progress does not hold changes nothing.
func TestProgress_UpdateSkipped(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		m         Progress
		skips     map[container.ContainerID]error
		wantState State
		wantError string
	}{
		{
			name:      "skip of a tracked container",
			m:         Progress{"cont1": &ContainerStatus{state: ScannedState, containerID: "cont1"}},
			skips:     map[container.ContainerID]error{"cont1": errors.New("update canceled")},
			wantState: SkippedState,
			wantError: "update canceled",
		},
		{
			name: "skip of the container that replaced a tracked one keeps that one's state",
			m: Progress{
				"cont1": &ContainerStatus{state: UpdatedState, containerID: "cont1", newContainerID: "new1"},
			},
			skips:     map[container.ContainerID]error{"new1": errors.New("update canceled")},
			wantState: UpdatedState,
			wantError: "",
		},
		{
			name: "skip of a failed container keeps the failure",
			m: Progress{
				"cont1": &ContainerStatus{
					state:          FailedState,
					containerID:    "cont1",
					containerError: errors.New("stop failed"),
				},
			},
			skips:     map[container.ContainerID]error{"cont1": errors.New("update canceled")},
			wantState: FailedState,
			wantError: "stop failed",
		},
		{
			name:      "skip of a container the progress does not hold",
			m:         Progress{"cont1": &ContainerStatus{state: ScannedState, containerID: "cont1"}},
			skips:     map[container.ContainerID]error{"other": errors.New("update canceled")},
			wantState: ScannedState,
			wantError: "",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			tt.m.UpdateSkipped(newTestLogger(t), tt.skips)

			require.Len(t, tt.m, 1)
			assert.Equal(t, tt.wantState, tt.m["cont1"].state)
			assert.Equal(t, tt.wantError, tt.m["cont1"].Error())
		})
	}
}

// TestProgress_SkipUnrecorded verifies that only containers without a status
// are added as skipped with the reason, and that a recorded container keeps its
// state and error.
func TestProgress_SkipUnrecorded(t *testing.T) {
	t.Parallel()

	recorded := statusContainer("cont1", "img1", "container1", "image1:latest")

	unrecorded := statusContainer("cont2", "img2", "container2", "image2:latest")

	reason := errors.New("update skipped: context canceled")
	m := Progress{
		"cont1": &ContainerStatus{state: ScannedState, containerID: "cont1"},
	}

	m.SkipUnrecorded(newTestLogger(t), []*container.Container{recorded, unrecorded}, reason, updateParams.Params{})

	assert.Equal(t, Progress{
		"cont1": &ContainerStatus{state: ScannedState, containerID: "cont1"},
		"cont2": &ContainerStatus{
			containerID:    "cont2",
			oldImage:       "img2",
			newImage:       "img2",
			containerName:  "container2",
			imageName:      "image2:latest",
			containerError: reason,
			state:          SkippedState,
			monitorOnly:    false,
		},
	}, m)
}

func TestProgress_Add(t *testing.T) {
	type args struct {
		update *ContainerStatus
	}

	tests := []struct {
		name string
		m    Progress
		args args
		want Progress
	}{
		{
			name: "add new container",
			m:    Progress{},
			args: args{
				update: &ContainerStatus{containerID: "cont1", state: ScannedState},
			},
			want: Progress{
				"cont1": &ContainerStatus{containerID: "cont1", state: ScannedState},
			},
		},
		{
			name: "overwrite existing container",
			m: Progress{
				"cont1": &ContainerStatus{containerID: "cont1", state: UnknownState},
			},
			args: args{
				update: &ContainerStatus{containerID: "cont1", state: UpdatedState},
			},
			want: Progress{
				"cont1": &ContainerStatus{containerID: "cont1", state: UpdatedState},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.m.Add(newTestLogger(t), tt.args.update)

			if len(tt.m) != len(tt.want) {
				t.Errorf("Progress.Add(testLog(), ) map length = %d, want %d", len(tt.m), len(tt.want))

				return
			}

			for id, gotStatus := range tt.m {
				wantStatus := tt.want[id]
				if gotStatus.containerID != wantStatus.containerID ||
					gotStatus.oldImage != wantStatus.oldImage ||
					gotStatus.newImage != wantStatus.newImage ||
					gotStatus.containerName != wantStatus.containerName ||
					gotStatus.imageName != wantStatus.imageName ||
					gotStatus.state != wantStatus.state {
					t.Errorf(
						"Progress.Add(testLog(), ) status for %v = %+v, want %+v",
						id,
						gotStatus,
						wantStatus,
					)
				}

				if (gotStatus.containerError == nil) != (wantStatus.containerError == nil) {
					t.Errorf(
						"Progress.Add(testLog(), ) error for %v = %v, want %v",
						id,
						gotStatus.containerError,
						wantStatus.containerError,
					)
				} else if gotStatus.containerError != nil && !errors.Is(gotStatus.containerError, wantStatus.containerError) {
					t.Errorf(
						"Progress.Add(testLog(), ) error message for %v = %v, want %v",
						id,
						gotStatus.containerError,
						wantStatus.containerError,
					)
				}
			}
		})
	}
}

func TestProgress_MarkForUpdate(t *testing.T) {
	type args struct {
		containerID container.ContainerID
	}

	tests := []struct {
		name        string
		m           Progress
		args        args
		want        Progress
		expectPanic bool
	}{
		{
			name: "mark existing container",
			m: Progress{
				"cont1": &ContainerStatus{containerID: "cont1", state: ScannedState},
			},
			args: args{containerID: "cont1"},
			want: Progress{
				"cont1": &ContainerStatus{containerID: "cont1", state: UpdatedState},
			},
			expectPanic: false,
		},
		{
			name:        "mark non-existent container",
			m:           Progress{},
			args:        args{containerID: "cont1"},
			want:        Progress{},
			expectPanic: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			defer func() {
				r := recover()
				if tt.expectPanic && r == nil {
					t.Errorf("expected panic, got none")
				}

				if !tt.expectPanic && r != nil {
					t.Errorf("unexpected panic: %v", r)
				}
			}()

			tt.m.MarkForUpdate(newTestLogger(t), tt.args.containerID)

			if len(tt.m) != len(tt.want) {
				t.Errorf(
					"Progress.MarkForUpdate(testLog(), ) map length = %d, want %d",
					len(tt.m),
					len(tt.want),
				)

				return
			}

			for id, gotStatus := range tt.m {
				wantStatus := tt.want[id]
				if gotStatus.containerID != wantStatus.containerID ||
					gotStatus.oldImage != wantStatus.oldImage ||
					gotStatus.newImage != wantStatus.newImage ||
					gotStatus.containerName != wantStatus.containerName ||
					gotStatus.imageName != wantStatus.imageName ||
					gotStatus.state != wantStatus.state {
					t.Errorf(
						"Progress.MarkForUpdate(testLog(), ) status for %v = %+v, want %+v",
						id,
						gotStatus,
						wantStatus,
					)
				}

				if (gotStatus.containerError == nil) != (wantStatus.containerError == nil) {
					t.Errorf(
						"Progress.MarkForUpdate(testLog(), ) error for %v = %v, want %v",
						id,
						gotStatus.containerError,
						wantStatus.containerError,
					)
				} else if gotStatus.containerError != nil && !errors.Is(gotStatus.containerError, wantStatus.containerError) {
					t.Errorf(
						"Progress.MarkForUpdate(testLog(), ) error message for %v = %v, want %v",
						id,
						gotStatus.containerError,
						wantStatus.containerError,
					)
				}
			}
		})
	}
}

func TestProgress_Report(t *testing.T) {
	tests := []struct {
		name string
		m    Progress
		want *Report
	}{
		{
			name: "empty progress",
			m:    Progress{},
			want: &Report{
				scanned:   []*ContainerStatus{},
				updated:   []*ContainerStatus{},
				failed:    []*ContainerStatus{},
				skipped:   []*ContainerStatus{},
				stale:     []*ContainerStatus{},
				fresh:     []*ContainerStatus{},
				restarted: []*ContainerStatus{},
			},
		},
		{
			name: "single scanned container",
			m: Progress{
				"cont1": &ContainerStatus{
					containerID:   "cont1",
					oldImage:      "img1",
					newImage:      "img2",
					containerName: "container1",
					imageName:     "image1:latest",
					state:         ScannedState,
				},
			},
			want: &Report{
				scanned: []*ContainerStatus{
					{
						containerID:   "cont1",
						oldImage:      "img1",
						newImage:      "img2",
						containerName: "container1",
						imageName:     "image1:latest",
						state:         StaleState, // Scanned with differing images becomes Stale
					},
				},
				updated: []*ContainerStatus{},
				failed:  []*ContainerStatus{},
				skipped: []*ContainerStatus{},
				stale: []*ContainerStatus{
					{
						containerID:   "cont1",
						oldImage:      "img1",
						newImage:      "img2",
						containerName: "container1",
						imageName:     "image1:latest",
						state:         StaleState,
					},
				},
				fresh:     []*ContainerStatus{},
				restarted: []*ContainerStatus{},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.m.Report(newTestLogger(t)); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("Progress.Report(testLog(), ) = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestProgress_MarkRestarted(t *testing.T) {
	type args struct {
		containerID container.ContainerID
	}

	tests := []struct {
		name        string
		m           Progress
		args        args
		want        Progress
		expectPanic bool
	}{
		{
			name: "mark existing container as restarted from updated state",
			m: Progress{
				"cont1": &ContainerStatus{containerID: "cont1", state: UpdatedState},
			},
			args: args{containerID: "cont1"},
			want: Progress{
				"cont1": &ContainerStatus{containerID: "cont1", state: RestartedState},
			},
			expectPanic: false,
		},
		{
			name: "mark existing container as restarted from scanned state",
			m: Progress{
				"cont1": &ContainerStatus{containerID: "cont1", state: ScannedState},
			},
			args: args{containerID: "cont1"},
			want: Progress{
				"cont1": &ContainerStatus{containerID: "cont1", state: RestartedState},
			},
			expectPanic: false,
		},
		{
			name: "mark existing container as restarted from failed state",
			m: Progress{
				"cont1": &ContainerStatus{
					containerID:    "cont1",
					state:          FailedState,
					containerError: errors.New("fail"),
				},
			},
			args: args{containerID: "cont1"},
			want: Progress{
				"cont1": &ContainerStatus{
					containerID:    "cont1",
					state:          RestartedState,
					containerError: errors.New("fail"),
				},
			},
			expectPanic: false,
		},
		{
			name: "mark existing container as restarted from skipped state",
			m: Progress{
				"cont1": &ContainerStatus{containerID: "cont1", state: SkippedState},
			},
			args: args{containerID: "cont1"},
			want: Progress{
				"cont1": &ContainerStatus{containerID: "cont1", state: RestartedState},
			},
			expectPanic: false,
		},
		{
			name: "mark already restarted container",
			m: Progress{
				"cont1": &ContainerStatus{containerID: "cont1", state: RestartedState},
			},
			args: args{containerID: "cont1"},
			want: Progress{
				"cont1": &ContainerStatus{containerID: "cont1", state: RestartedState},
			},
			expectPanic: false,
		},
		{
			name:        "mark non-existent container as restarted",
			m:           Progress{},
			args:        args{containerID: "cont1"},
			want:        Progress{},
			expectPanic: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			defer func() {
				r := recover()
				if tt.expectPanic && r == nil {
					t.Errorf("expected panic, got none")
				}

				if !tt.expectPanic && r != nil {
					t.Errorf("unexpected panic: %v", r)
				}
			}()

			tt.m.MarkRestarted(newTestLogger(t), tt.args.containerID)

			if len(tt.m) != len(tt.want) {
				t.Errorf(
					"Progress.MarkRestarted(testLog(), ) map length = %d, want %d",
					len(tt.m),
					len(tt.want),
				)

				return
			}

			for id, gotStatus := range tt.m {
				wantStatus := tt.want[id]
				if gotStatus.containerID != wantStatus.containerID ||
					gotStatus.oldImage != wantStatus.oldImage ||
					gotStatus.newImage != wantStatus.newImage ||
					gotStatus.containerName != wantStatus.containerName ||
					gotStatus.imageName != wantStatus.imageName ||
					gotStatus.state != wantStatus.state {
					t.Errorf(
						"Progress.MarkRestarted(testLog(), ) status for %v = %+v, want %+v",
						id,
						gotStatus,
						wantStatus,
					)
				}

				if gotStatus.Error() != wantStatus.Error() {
					t.Errorf(
						"Progress.MarkRestarted(testLog(), ) error for %v = %v, want %v",
						id,
						gotStatus.Error(),
						wantStatus.Error(),
					)
				}
			}
		})
	}
}

func TestProgress_MarkRestarted_UpdateFailed_Integration(t *testing.T) {
	m := Progress{
		"cont1": &ContainerStatus{containerID: "cont1", state: UpdatedState},
	}

	// Mark as restarted
	m.MarkRestarted(newTestLogger(t), "cont1")

	if m["cont1"].state != RestartedState {
		t.Errorf("Expected state RestartedState, got %v", m["cont1"].state)
	}

	// Then mark as failed
	failures := map[container.ContainerID]error{
		"cont1": errors.New("restart failed"),
	}
	m.UpdateFailed(newTestLogger(t), failures)

	if m["cont1"].state != FailedState {
		t.Errorf("Expected state FailedState after UpdateFailed, got %v", m["cont1"].state)
	}

	if m["cont1"].containerError == nil || m["cont1"].containerError.Error() != "restart failed" {
		t.Errorf("Expected error 'restart failed', got %v", m["cont1"].containerError)
	}
}

func TestProgress_MarkRestarted_AddSkipped_Integration(t *testing.T) {
	m := Progress{
		"cont1": &ContainerStatus{containerID: "cont1", state: UpdatedState},
	}

	// Mark as restarted
	m.MarkRestarted(newTestLogger(t), "cont1")

	if m["cont1"].state != RestartedState {
		t.Errorf("Expected state RestartedState, got %v", m["cont1"].state)
	}

	// Then add as skipped (this should overwrite)
	c := statusContainer("cont1", "img1", "container1", "image1:latest")

	m.AddSkipped(newTestLogger(t), c, errors.New("skipped after restart"), updateParams.Params{})

	if m["cont1"].state != SkippedState {
		t.Errorf("Expected state SkippedState after AddSkipped, got %v", m["cont1"].state)
	}

	if m["cont1"].containerError == nil ||
		m["cont1"].containerError.Error() != "skipped after restart" {
		t.Errorf("Expected error 'skipped after restart', got %v", m["cont1"].containerError)
	}
}

func TestProgress_Restarted_With_Error(t *testing.T) {
	m := Progress{
		"cont1": &ContainerStatus{
			containerID:    "cont1",
			state:          FailedState,
			containerError: errors.New("initial error"),
		},
	}

	// Mark as restarted, error should persist
	m.MarkRestarted(newTestLogger(t), "cont1")

	if m["cont1"].state != RestartedState {
		t.Errorf("Expected state RestartedState, got %v", m["cont1"].state)
	}

	if m["cont1"].containerError == nil || m["cont1"].containerError.Error() != "initial error" {
		t.Errorf("Expected error 'initial error' to persist, got %v", m["cont1"].containerError)
	}
}

func TestProgress_Report_With_Restarted_In_All(t *testing.T) {
	m := Progress{
		"cont1": &ContainerStatus{
			containerID:   "cont1",
			state:         RestartedState,
			containerName: "container1",
		},
		"cont2": &ContainerStatus{
			containerID:   "cont2",
			state:         FailedState,
			containerName: "container2",
		},
	}

	report := m.Report(newTestLogger(t))

	all := report.All()

	// Check that restarted container is included in All()
	foundRestarted := false
	foundFailed := false

	for _, c := range all {
		if c.ID() == "cont1" {
			foundRestarted = true
		}

		if c.ID() == "cont2" {
			foundFailed = true
		}
	}

	if !foundRestarted {
		t.Errorf("Restarted container not found in All()")
	}

	if !foundFailed {
		t.Errorf("Failed container not found in All()")
	}

	// Check restarted list
	restarted := report.Restarted()
	if len(restarted) != 1 || restarted[0].ID() != "cont1" {
		t.Errorf("Expected one restarted container cont1, got %v", restarted)
	}
}

func TestProgress_MarkRestarted_Concurrent(t *testing.T) {
	m := Progress{
		"cont1": &ContainerStatus{containerID: "cont1", state: UpdatedState},
		"cont2": &ContainerStatus{containerID: "cont2", state: ScannedState},
	}

	var wg sync.WaitGroup
	wg.Add(2)

	go func() {
		defer wg.Done()

		m.MarkRestarted(newTestLogger(t), "cont1")
	}()

	go func() {
		defer wg.Done()

		m.MarkRestarted(newTestLogger(t), "cont2")
	}()

	wg.Wait()

	if m["cont1"].state != RestartedState {
		t.Errorf("cont1 not marked as restarted")
	}

	if m["cont2"].state != RestartedState {
		t.Errorf("cont2 not marked as restarted")
	}
}

// TestProgress_SetRateLimitInfo checks that a container's status gets the rate
// limit details and that an unknown container stays out of the progress map.
func TestProgress_SetRateLimitInfo(t *testing.T) {
	t.Parallel()

	m := Progress{"cont1": &ContainerStatus{containerID: "cont1", state: FailedState}}

	assert.Zero(t, m["cont1"].RateLimitAttempts())
	assert.Zero(t, m["cont1"].RateLimitElapsed())

	m.SetRateLimitInfo(newTestLogger(t), "cont1", 16, 161*time.Second)
	m.SetRateLimitInfo(newTestLogger(t), "cont2", 2, time.Second)

	assert.Equal(t, 16, m["cont1"].RateLimitAttempts())
	assert.Equal(t, 161*time.Second, m["cont1"].RateLimitElapsed())
	assert.NotContains(t, m, container.ContainerID("cont2"))
}

func TestProgress_SetCooldownInfo(t *testing.T) {
	type args struct {
		containerID container.ContainerID
		age         string
		delay       string
		remaining   string
		eligibleAt  time.Time
	}

	tests := []struct {
		name string
		m    Progress
		args args
		want Progress
	}{
		{
			name: "set cooldown info on existing container - passed",
			m: Progress{
				"cont1": &ContainerStatus{containerID: "cont1", state: ScannedState},
			},
			args: args{
				containerID: "cont1",
				age:         "47 days, 11 hours",
				delay:       "24 hours",
				remaining:   "",
				eligibleAt:  time.Time{},
			},
			want: Progress{
				"cont1": &ContainerStatus{
					containerID:        "cont1",
					state:              ScannedState,
					cooldownAge:        "47 days, 11 hours",
					cooldownDelay:      "24 hours",
					cooldownRemaining:  "",
					cooldownEligibleAt: time.Time{},
				},
			},
		},
		{
			name: "set cooldown info on existing container - not passed",
			m: Progress{
				"cont1": &ContainerStatus{containerID: "cont1", state: SkippedState},
			},
			args: args{
				containerID: "cont1",
				age:         "2 hours",
				delay:       "24 hours",
				remaining:   "22 hours",
				eligibleAt:  time.Date(2026, 5, 26, 0, 45, 0, 0, time.UTC),
			},
			want: Progress{
				"cont1": &ContainerStatus{
					containerID:        "cont1",
					state:              SkippedState,
					cooldownAge:        "2 hours",
					cooldownDelay:      "24 hours",
					cooldownRemaining:  "22 hours",
					cooldownEligibleAt: time.Date(2026, 5, 26, 0, 45, 0, 0, time.UTC),
				},
			},
		},
		{
			name: "set cooldown info on non-existent container - no panic",
			m:    Progress{},
			args: args{
				containerID: "cont1",
				age:         "1 day",
				delay:       "24 hours",
				remaining:   "",
				eligibleAt:  time.Time{},
			},
			want: Progress{},
		},
		{
			name: "overwrite existing cooldown info",
			m: Progress{
				"cont1": &ContainerStatus{
					containerID:       "cont1",
					state:             ScannedState,
					cooldownAge:       "old age",
					cooldownDelay:     "old delay",
					cooldownRemaining: "old remaining",
				},
			},
			args: args{
				containerID: "cont1",
				age:         "new age",
				delay:       "new delay",
				remaining:   "new remaining",
				eligibleAt:  time.Date(2026, 5, 27, 12, 0, 0, 0, time.UTC),
			},
			want: Progress{
				"cont1": &ContainerStatus{
					containerID:        "cont1",
					state:              ScannedState,
					cooldownAge:        "new age",
					cooldownDelay:      "new delay",
					cooldownRemaining:  "new remaining",
					cooldownEligibleAt: time.Date(2026, 5, 27, 12, 0, 0, 0, time.UTC),
				},
			},
		},
		{
			name: "set cooldown with empty values",
			m: Progress{
				"cont1": &ContainerStatus{containerID: "cont1", state: ScannedState},
			},
			args: args{
				containerID: "cont1",
				age:         "",
				delay:       "",
				remaining:   "",
				eligibleAt:  time.Time{},
			},
			want: Progress{
				"cont1": &ContainerStatus{
					containerID:       "cont1",
					state:             ScannedState,
					cooldownAge:       "",
					cooldownDelay:     "",
					cooldownRemaining: "",
				},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.m.SetCooldownInfo(newTestLogger(t), tt.args.containerID, tt.args.age, tt.args.delay, tt.args.remaining, tt.args.eligibleAt)

			if len(tt.m) != len(tt.want) {
				t.Errorf(
					"Progress.SetCooldownInfo(testLog(), ) map length = %d, want %d",
					len(tt.m),
					len(tt.want),
				)

				return
			}

			for id, gotStatus := range tt.m {
				wantStatus := tt.want[id]
				if gotStatus.containerID != wantStatus.containerID ||
					gotStatus.state != wantStatus.state {
					t.Errorf(
						"Progress.SetCooldownInfo(testLog(), ) status for %v = %+v, want %+v",
						id,
						gotStatus,
						wantStatus,
					)
				}

				if gotStatus.CooldownAge() != wantStatus.cooldownAge {
					t.Errorf(
						"Progress.SetCooldownInfo(testLog(), ) CooldownAge for %v = %v, want %v",
						id,
						gotStatus.CooldownAge(),
						wantStatus.cooldownAge,
					)
				}

				if gotStatus.CooldownDelay() != wantStatus.cooldownDelay {
					t.Errorf(
						"Progress.SetCooldownInfo(testLog(), ) CooldownDelay for %v = %v, want %v",
						id,
						gotStatus.CooldownDelay(),
						wantStatus.cooldownDelay,
					)
				}

				if gotStatus.CooldownRemaining() != wantStatus.cooldownRemaining {
					t.Errorf(
						"Progress.SetCooldownInfo(testLog(), ) CooldownRemaining for %v = %v, want %v",
						id,
						gotStatus.CooldownRemaining(),
						wantStatus.cooldownRemaining,
					)
				}

				if gotStatus.CooldownEligibleAt() != wantStatus.cooldownEligibleAt {
					t.Errorf(
						"Progress.SetCooldownInfo(testLog(), ) CooldownEligibleAt for %v = %v, want %v",
						id,
						gotStatus.CooldownEligibleAt(),
						wantStatus.cooldownEligibleAt,
					)
				}
			}
		})
	}
}

func TestProgress_SetCooldownInfo_Concurrent(t *testing.T) {
	m := Progress{
		"cont1": &ContainerStatus{containerID: "cont1", state: ScannedState},
		"cont2": &ContainerStatus{containerID: "cont2", state: ScannedState},
	}

	var wg sync.WaitGroup
	wg.Add(2)

	go func() {
		defer wg.Done()

		m.SetCooldownInfo(newTestLogger(t), "cont1", "1 day", "24 hours", "", time.Time{})
	}()

	go func() {
		defer wg.Done()

		m.SetCooldownInfo(newTestLogger(t), "cont2", "2 hours", "24 hours", "22 hours", time.Date(2026, 5, 26, 0, 45, 0, 0, time.UTC))
	}()

	wg.Wait()

	if m["cont1"].CooldownAge() != "1 day" {
		t.Errorf("cont1 CooldownAge = %v, want '1 day'", m["cont1"].CooldownAge())
	}

	if m["cont2"].CooldownRemaining() != "22 hours" {
		t.Errorf("cont2 CooldownRemaining = %v, want '22 hours'", m["cont2"].CooldownRemaining())
	}
}

func TestApplyReportMeta(t *testing.T) {
	t.Parallel()

	t.Run("nil status", func(t *testing.T) {
		t.Parallel()

		applyReportMeta(nil, reportTestContainer(t, map[string]string{
			labels.GitRepo: "https://github.com/org/app.git",
		}), updateParams.Params{})
	})

	t.Run("copies git and oci fields from a concrete container", func(t *testing.T) {
		t.Parallel()

		c := reportTestContainer(t, map[string]string{
			labels.GitRepo: "https://github.com/org/app.git",
			labels.GitRef:  "main",
		})
		got := updateFromContainer(newTestLogger(t), c, "img2", ScannedState, updateParams.Params{})
		assert.Equal(t, "https://github.com/org/app.git", got.GitRepo())
		assert.Equal(t, "main", got.GitRef())
		assert.Equal(t, "https://github.com/org/app/releases", got.Changelog())
	})
}

func TestProgressSetLatestImage(t *testing.T) {
	t.Parallel()

	id := container.ContainerID("cont1")
	progress := Progress{
		id: &ContainerStatus{containerID: id, newImage: "old"},
	}

	progress.SetLatestImage(newTestLogger(t), id, "sha256:gitbuilt")
	assert.Equal(t, container.ImageID("sha256:gitbuilt"), progress[id].LatestImageID())

	progress.SetLatestImage(newTestLogger(t), "missing", "ignored")
	assert.NotContains(t, progress, container.ContainerID("missing"))
}

// TestProgressSetNewContainerID verifies that the new container ID is recorded
// on the replaced container's status and that an unknown container is skipped.
func TestProgressSetNewContainerID(t *testing.T) {
	t.Parallel()

	log := newTestLogger(t)
	id := container.ContainerID("cont1")
	progress := Progress{id: &ContainerStatus{containerID: id}}

	progress.SetNewContainerID(log, id, "newcont1")
	assert.Equal(t, container.ContainerID("newcont1"), progress[id].NewContainerID())

	progress.SetNewContainerID(log, "missing", "ignored")
	assert.NotContains(t, progress, container.ContainerID("missing"))
}

// TestProgressSetReportMeta verifies that the report metadata is set on the
// container's status and that an unknown container is skipped.
func TestProgressSetReportMeta(t *testing.T) {
	t.Parallel()

	log := newTestLogger(t)
	id := container.ContainerID("cont1")
	progress := Progress{id: &ContainerStatus{containerID: id}}

	progress.SetReportMeta(log, id, provenance.ReportMeta{
		GitRepo:   "https://github.com/org/app.git",
		Changelog: "https://github.com/org/app/releases",
	})
	assert.Equal(t, "https://github.com/org/app.git", progress[id].GitRepo())
	assert.Equal(t, "https://github.com/org/app/releases", progress[id].Changelog())

	progress.SetReportMeta(log, "missing", provenance.ReportMeta{GitRepo: "ignored"})
	assert.NotContains(t, progress, container.ContainerID("missing"))
}

// TestProgressRecordRestart verifies that a recreated container gets its new
// container ID. Only a container whose image was not updated is marked
// restarted. A container the scan skipped, failed or found a newer image for
// keeps that state, so a monitor-only container with a newer image stays
// stale. An unknown container is skipped.
func TestProgressRecordRestart(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		state     State
		newImage  container.ImageID
		wantState State
	}{
		{name: "restarted with an updated dependency", state: ScannedState, newImage: "img", wantState: RestartedState},
		{name: "restarted with no known latest image", state: ScannedState, wantState: RestartedState},
		{name: "updated to a new image", state: UpdatedState, newImage: "newer", wantState: UpdatedState},
		{name: "updated on the same image", state: UpdatedState, newImage: "img", wantState: UpdatedState},
		{name: "newer image not applied", state: ScannedState, newImage: "newer", wantState: ScannedState},
		{name: "skipped by the scan", state: SkippedState, newImage: "img", wantState: SkippedState},
		{name: "failed in the scan", state: FailedState, newImage: "img", wantState: FailedState},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			log := newTestLogger(t)
			id := container.ContainerID("cont1")
			progress := Progress{id: &ContainerStatus{
				containerID: id,
				oldImage:    "img",
				newImage:    tt.newImage,
				state:       tt.state,
			}}

			c := modelfixture.Container(containerfixture.WithID(string(id)))

			progress.RecordRestart(log, c, "newcont1")
			assert.Equal(t, container.ContainerID("newcont1"), progress[id].NewContainerID())
			assert.Equal(t, tt.wantState, progress[id].state)
		})
	}

	t.Run("unknown container", func(t *testing.T) {
		t.Parallel()

		progress := Progress{}

		c := modelfixture.Container(containerfixture.WithID("missing"))

		progress.RecordRestart(newTestLogger(t), c, "ignored")
		assert.Empty(t, progress)
	})

	// Compose recreated the held container as compose1 earlier in the
	// session, and compose1 was then recreated again to rebind its network.
	// The held status names the latest container and stays updated.
	t.Run("container that replaced a tracked one", func(t *testing.T) {
		t.Parallel()

		id := container.ContainerID("cont1")
		progress := Progress{id: &ContainerStatus{
			containerID:    id,
			oldImage:       "img",
			newImage:       "img",
			newContainerID: "compose1",
			state:          UpdatedState,
		}}

		c := modelfixture.Container(containerfixture.WithID("compose1"))

		progress.RecordRestart(newTestLogger(t), c, "rebound1")
		require.Len(t, progress, 1)
		assert.Equal(t, container.ContainerID("rebound1"), progress[id].NewContainerID())
		assert.Equal(t, UpdatedState, progress[id].state)
	})
}

// TestProgress_AddUnchecked verifies how the report treats a container whose
// image the session did not check. The report leaves it out until a later
// phase gives it an outcome. It then lists the container under that outcome
// and never as scanned.
func TestProgress_AddUnchecked(t *testing.T) {
	t.Parallel()

	// names returns the container name of each status.
	names := func(statuses []*ContainerStatus) []string {
		list := make([]string, 0, len(statuses))
		for _, status := range statuses {
			list = append(list, status.Name())
		}

		return list
	}

	tests := []struct {
		name string
		// outcome gives the unchecked container its outcome, if any.
		outcome func(log *zerolog.Logger, progress Progress, c *container.Container)
		// category returns the report list the container must appear in.
		// Nil means the report leaves the container out.
		category func(report *Report) []*ContainerStatus
	}{
		{name: "no outcome"},
		{
			name: "restarted",
			outcome: func(log *zerolog.Logger, progress Progress, c *container.Container) {
				progress.RecordRestart(log, c, "replacement")
			},
			category: (*Report).Restarted,
		},
		{
			// A Compose apply can replace a container without reporting the
			// replacement's image, which leaves the status with equal images.
			name: "replaced without a known latest image",
			outcome: func(log *zerolog.Logger, progress Progress, c *container.Container) {
				progress.SetNewContainerID(log, c.ID(), "replacement")
				progress.MarkForUpdate(log, c.ID())
			},
			category: (*Report).Updated,
		},
		{
			name: "failed",
			outcome: func(log *zerolog.Logger, progress Progress, c *container.Container) {
				progress.UpdateFailed(log, map[container.ContainerID]error{c.ID(): assert.AnError})
			},
			category: (*Report).Failed,
		},
		{
			name: "skipped",
			outcome: func(log *zerolog.Logger, progress Progress, c *container.Container) {
				progress.UpdateSkipped(log, map[container.ContainerID]error{c.ID(): assert.AnError})
			},
			category: (*Report).Skipped,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			log := newTestLogger(t)
			progress := Progress{}
			checked := modelfixture.Container(containerfixture.WithID("checked"), containerfixture.WithName("/checked"))
			unchecked := modelfixture.Container(containerfixture.WithID("unchecked"), containerfixture.WithName("/unchecked"))

			progress.AddScanned(log, checked, checked.ImageID(), updateParams.Params{})
			progress.AddUnchecked(log, unchecked, updateParams.Params{})

			if tt.outcome != nil {
				tt.outcome(log, progress, unchecked)
			}

			report := progress.Report(log)

			assert.Equal(t, []string{"checked"}, names(report.Scanned()))

			if tt.category == nil {
				assert.Equal(t, []string{"checked"}, names(report.All()))

				return
			}

			assert.Equal(t, []string{"unchecked"}, names(tt.category(report)))
			assert.ElementsMatch(t, []string{"checked", "unchecked"}, names(report.All()))
		})
	}
}

func TestProgressSetLatestImageMeta(t *testing.T) {
	t.Parallel()

	t.Run("nil container", func(t *testing.T) {
		t.Parallel()

		meta := Progress{}.SetLatestImageMeta(
			newTestLogger(t),
			nil,
			updateParams.Params{},
			provenance.ChangelogVars{},
			oci.Annotations{},
		)
		assert.Equal(t, provenance.ReportMeta{}, meta)
	})

	t.Run("unknown container", func(t *testing.T) {
		t.Parallel()

		c := reportTestContainer(t, map[string]string{
			labels.ChangelogURL: "https://example.com/{tag}",
		})
		meta := Progress{}.SetLatestImageMeta(
			newTestLogger(t),
			c,
			updateParams.Params{},
			provenance.ChangelogVars{Tag: "v1.0.0"},
			oci.Annotations{},
		)
		assert.Equal(t, provenance.ReportMeta{}, meta)
	})

	t.Run("substitutes new tag", func(t *testing.T) {
		t.Parallel()

		c := reportTestContainer(t, map[string]string{
			labels.GitRepo:      "https://github.com/org/app.git",
			labels.ChangelogURL: "https://example.com/notes/{tag}",
		})
		status := updateFromContainer(newTestLogger(t), c, "img", ScannedState, updateParams.Params{})
		progress := Progress{c.ID(): status}

		progress.SetLatestImageMeta(
			newTestLogger(t),
			c,
			updateParams.Params{},
			provenance.ChangelogVars{Tag: "v1.2.3", Commit: "deadbeef"},
			oci.Annotations{},
		)
		assert.Equal(t, "https://example.com/notes/v1.2.3", status.Changelog())
	})

	t.Run("derives a versioned releases url from a probed tag", func(t *testing.T) {
		t.Parallel()

		c := reportTestContainer(t, map[string]string{
			labels.GitRepo: "https://github.com/org/app.git",
		})
		status := updateFromContainer(newTestLogger(t), c, "img", ScannedState, updateParams.Params{})
		progress := Progress{c.ID(): status}

		meta := progress.SetLatestImageMeta(
			newTestLogger(t),
			c,
			updateParams.Params{},
			provenance.ChangelogVars{Tag: "v1.2.3"},
			oci.Annotations{Version: "1.2.3", Revision: "newrev"},
		)

		assert.Equal(t, "https://github.com/org/app/releases/tag/v1.2.3", meta.Changelog)
		assert.Equal(t, "https://github.com/org/app/releases/tag/v1.2.3", status.Changelog())
		assert.Equal(t, "1.2.3", status.LatestImageVersion())
		assert.Equal(t, "newrev", status.LatestImageRevision())
		assert.Empty(t, status.CurrentImageVersion())
	})

	t.Run("a git rebuild leaves the latest version empty", func(t *testing.T) {
		t.Parallel()

		c := reportTestContainer(t, map[string]string{
			labels.GitRepo: "https://github.com/org/app.git",
		})
		status := updateFromContainer(newTestLogger(t), c, "img", ScannedState, updateParams.Params{})
		progress := Progress{c.ID(): status}

		progress.SetLatestImageMeta(
			newTestLogger(t),
			c,
			updateParams.Params{},
			provenance.ChangelogVars{Tag: "v9.9.9", Commit: "deadbeef"},
			oci.Annotations{},
		)

		assert.Equal(t, "https://github.com/org/app/releases/tag/v9.9.9", status.Changelog())
		assert.Empty(t, status.LatestImageVersion())
	})
}

// monitorOnly sets a container's monitor-only label to true, so the container
// is monitor-only whatever the update policy says.
var monitorOnly = containerfixture.WithLabels(map[string]string{labels.MonitorOnly: "true"})

// statusContainer builds a container from inspect data with the given
// container ID, image ID, name, and image name, then applies updates.
//
// Parameters:
//   - id: Container ID.
//   - imageID: ID of the container's image.
//   - name: Container name.
//   - imageName: Image name, or empty for a container without one.
//   - updates: Further changes to the inspect data.
//
// Returns:
//   - *container.Container: The container.
func statusContainer(id, imageID, name, imageName string, updates ...containerfixture.Update) *container.Container {
	return modelfixture.Container(append([]containerfixture.Update{
		containerfixture.WithID(id),
		containerfixture.WithImageID(imageID),
		containerfixture.WithName(name),
		containerfixture.WithImageName(imageName),
	}, updates...)...)
}

// reportTestContainer builds a concrete container used to exercise applyReportMeta.
//
// Parameters:
//   - t: Test handle.
//   - labels: Container config labels.
//
// Returns:
//   - *container.Container: Container with inspect metadata.
func reportTestContainer(t *testing.T, labels map[string]string) *container.Container {
	t.Helper()

	cfg := &dockerspec.DockerOCIImageConfig{}
	cfg.Labels = map[string]string{}

	return container.NewContainer(nil, &dockerContainer.InspectResponse{
		ID:   "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		Name: "/app",
		Config: &dockerContainer.Config{
			Image:  "myapp:latest",
			Labels: labels,
		},
	}, &dockerImage.InspectResponse{
		ID:       "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
		Config:   cfg,
		RepoTags: []string{"myapp:latest"},
	})
}

// TestNotificationLevel verifies that a status keeps the notification level
// that the labels of the session's container set, and that a copy with
// mapped text keeps it too. A report decision then follows the container the
// session worked on, whatever labels a later container of the same name has.
func TestNotificationLevel(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		containerLabels map[string]string
		want            zerolog.Level
		wantSet         bool
	}{
		"no labels":                 {},
		"a level label":             {containerLabels: map[string]string{labels.NotificationsLevel: "warn"}, want: zerolog.WarnLevel, wantSet: true},
		"notifications off":         {containerLabels: map[string]string{labels.Notify: "false"}, want: zerolog.Disabled, wantSet: true},
		"notifications on":          {containerLabels: map[string]string{labels.Notify: "true"}, want: zerolog.InfoLevel, wantSet: true},
		"a value that is not valid": {containerLabels: map[string]string{labels.Notify: "maybe"}},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			log := new(zerolog.Nop())
			c := modelfixture.Container(containerfixture.WithLabels(tt.containerLabels))

			progress := Progress{}
			progress.AddScanned(log, c, c.ImageID(), updateParams.Params{})

			report := progress.Report(log)
			require.Len(t, report.All(), 1)

			for _, status := range []*ContainerStatus{report.All()[0], MapText(report, strings.ToUpper).All()[0]} {
				got, set := NotificationLevel(status)
				assert.Equal(t, tt.wantSet, set)
				assert.Equal(t, tt.want, got)
			}
		})
	}
}
