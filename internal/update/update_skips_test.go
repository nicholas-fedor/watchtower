package update

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	cerrdefs "github.com/containerd/errdefs"
	dockerContainer "github.com/moby/moby/api/types/container"

	"github.com/nicholas-fedor/watchtower/internal/container"
	"github.com/nicholas-fedor/watchtower/internal/container/filters"
	containerImage "github.com/nicholas-fedor/watchtower/internal/container/image"
	"github.com/nicholas-fedor/watchtower/internal/container/labels"
	"github.com/nicholas-fedor/watchtower/internal/container/oci"
	"github.com/nicholas-fedor/watchtower/internal/container/provenance"
	"github.com/nicholas-fedor/watchtower/internal/git"
	"github.com/nicholas-fedor/watchtower/internal/git/semver"
	"github.com/nicholas-fedor/watchtower/internal/observability/logging"
	"github.com/nicholas-fedor/watchtower/internal/registry/auth"
	"github.com/nicholas-fedor/watchtower/internal/registry/ratelimit"
	gitConfig "github.com/nicholas-fedor/watchtower/internal/settings/config/git"
	updateConfig "github.com/nicholas-fedor/watchtower/internal/settings/config/update"
	"github.com/nicholas-fedor/watchtower/internal/testutil/containerfixture"
	"github.com/nicholas-fedor/watchtower/internal/testutil/logcapture"
	mockUpdate "github.com/nicholas-fedor/watchtower/internal/update/mocks"
	updateParams "github.com/nicholas-fedor/watchtower/internal/update/params"
	"github.com/nicholas-fedor/watchtower/internal/update/rebuild"
	"github.com/nicholas-fedor/watchtower/internal/update/state"
)

// skipTestContainer returns a running container with the given labels.
func skipTestContainer(id, name string, labels map[string]string) *container.Container {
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

// reportErrors returns the error of each report, by container name.
func reportErrors(reports []*state.ContainerStatus) map[string]string {
	errs := make(map[string]string, len(reports))
	for _, r := range reports {
		errs[r.Name()] = r.Error()
	}

	return errs
}

// TestUpdate_PreUpdateExitCode75IsSkipped verifies that a container whose
// pre-update hook exits with code 75 is reported as skipped, with the hook's
// reason, and is neither stopped nor recreated, in both restart modes.
func TestUpdate_PreUpdateExitCode75IsSkipped(t *testing.T) {
	t.Parallel()

	for _, rolling := range []bool{false, true} {
		t.Run(fmt.Sprintf("rolling=%t", rolling), func(t *testing.T) {
			t.Parallel()

			app := skipTestContainer("a000000000000000000000000000000000000000000000000000000000000000", "app",
				map[string]string{"com.centurylinklabs.watchtower.lifecycle.pre-update": "/pre-update.sh"})

			client := newMockClient(t)
			// The post-check hooks list the containers again after the update.
			client.EXPECT().ListContainers(mock.Anything, mock.Anything).Return([]*container.Container{app}, nil).Times(2)
			client.EXPECT().IsContainerStale(mock.Anything, mock.Anything, mock.Anything, mock.Anything).
				Return(true, container.ImageID("sha256:new"), "", nil)
			client.EXPECT().GetImageAnnotations(mock.Anything, mock.Anything).Return(oci.Annotations{}).Maybe()
			client.EXPECT().
				ExecuteCommand(mock.Anything, app, "/pre-update.sh", mock.Anything, mock.Anything).
				Return(true, nil).Once()

			report, _, err := update(newTestLogger(t), t.Context(), client,
				updateParams.Params{LifecycleHooks: true, RollingRestart: rolling}, ratelimit.New(), nil)
			require.NoError(t, err)

			assert.Equal(t, map[string]string{
				"app": "skipping container due to pre-update command exit code 75 (EX_TEMPFAIL)",
			}, reportErrors(report.Skipped()))
			assert.Empty(t, report.Failed())
			assert.Empty(t, report.Updated())
		})
	}
}

// TestUpdate_CanceledContainersAreSkipped verifies that the containers a
// canceled update never touched are reported as skipped, not failed, while a
// container already stopped is still replaced, in both restart modes.
func TestUpdate_CanceledContainersAreSkipped(t *testing.T) {
	t.Parallel()

	for _, rolling := range []bool{false, true} {
		t.Run(fmt.Sprintf("rolling=%t", rolling), func(t *testing.T) {
			t.Parallel()

			first := skipTestContainer("a000000000000000000000000000000000000000000000000000000000000000", "app-a", nil)
			second := skipTestContainer("b000000000000000000000000000000000000000000000000000000000000000", "app-b", nil)

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			client := newMockClient(t)
			client.EXPECT().ListContainers(mock.Anything, mock.Anything).
				Return([]*container.Container{first, second}, nil).Once()
			client.EXPECT().IsContainerStale(mock.Anything, mock.Anything, mock.Anything, mock.Anything).
				Return(true, container.ImageID("sha256:new"), "", nil)
			client.EXPECT().GetImageAnnotations(mock.Anything, mock.Anything).Return(oci.Annotations{}).Maybe()

			// The update is canceled as soon as the first container is stopped.
			// update stops containers one at a time on the calling goroutine,
			// so stopped needs no lock.
			var stopped string

			client.EXPECT().CreateContainer(mock.Anything, mock.Anything, mock.Anything).
				Return(container.ContainerID("e000000000000000000000000000000000000000000000000000000000000000"), nil).Once()
			client.EXPECT().StopContainer(mock.Anything, mock.Anything, mock.Anything).
				RunAndReturn(func(_ context.Context, c *container.Container, _ time.Duration) error {
					stopped = c.Name()

					cancel()

					return nil
				}).Once()
			// The stopped container steps aside and its replacement takes its name.
			client.EXPECT().RenameContainer(mock.Anything, mock.Anything, mock.Anything).Return(nil).Times(2)
			client.EXPECT().StartContainerByID(mock.Anything, mock.Anything).Return(nil).Once()
			client.EXPECT().RemoveContainer(mock.Anything, mock.Anything).Return(nil).Once()
			client.EXPECT().WaitForContainerHealthy(mock.Anything, mock.Anything, mock.Anything).Return(nil).Maybe()

			report, _, _ := update(newTestLogger(t), ctx, client, updateParams.Params{RollingRestart: rolling}, ratelimit.New(), nil)
			require.NotNil(t, report)

			untouched := first.Name()
			if stopped == first.Name() {
				untouched = second.Name()
			}

			assert.Equal(t, []string{stopped}, reportNames(report.Updated()), "the stopped container is recreated")
			assert.Equal(t, []string{untouched}, reportNames(report.Skipped()), "the untouched container is skipped")
			assert.Empty(t, report.Failed())
		})
	}
}

// TestUpdate_CanceledScanSkipsUncheckedContainers verifies that a scan canceled
// before its restart phase reports every container it did not check as
// skipped, with the cancellation as the reason, so its partial report does not
// read as a complete scan. A container recorded before the cancellation, such
// as one on a pinned image, keeps its result.
func TestUpdate_CanceledScanSkipsUncheckedContainers(t *testing.T) {
	t.Parallel()

	appA := skipTestContainer("a000000000000000000000000000000000000000000000000000000000000000", "app-a", nil)
	appB := skipTestContainer("b000000000000000000000000000000000000000000000000000000000000000", "app-b", nil)

	t.Run("canceled before the staleness checks", func(t *testing.T) {
		t.Parallel()

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		// Canceling while the containers are listed ends the scan before it
		// checks any of them.
		client := newMockClient(t)
		client.EXPECT().ListContainers(mock.Anything, mock.Anything).
			RunAndReturn(func(context.Context, ...filters.Filter) ([]*container.Container, error) {
				cancel()

				return []*container.Container{appA, appB}, nil
			}).Once()

		report, _, err := update(newTestLogger(t), ctx, client, updateParams.Params{}, ratelimit.New(), nil)
		require.ErrorIs(t, err, context.Canceled)
		require.NotNil(t, report)

		assert.Equal(t, map[string]string{
			"app-a": "update skipped: context canceled",
			"app-b": "update skipped: context canceled",
		}, reportErrors(report.Skipped()))
		assert.Empty(t, report.Scanned())
	})

	t.Run("canceled during the staleness checks", func(t *testing.T) {
		t.Parallel()

		pinnedImage := "org/pinned@sha256:1234567890abcdef1234567890abcdef1234567890abcdef1234567890abcdef"
		pinned := mockUpdate.CreateMockContainerWithConfig(
			"c000000000000000000000000000000000000000000000000000000000000000",
			"/pinned",
			pinnedImage,
			true,
			false,
			time.Now(),
			&dockerContainer.Config{Image: pinnedImage},
		)

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		client := newMockClient(t)
		client.EXPECT().ListContainers(mock.Anything, mock.Anything).
			Return([]*container.Container{appA, appB, pinned}, nil).Once()

		// The first check cancels the scan. A check that starts after it
		// stops at the cancellation without calling Docker.
		client.EXPECT().IsContainerStale(mock.Anything, mock.Anything, mock.Anything, mock.Anything).
			RunAndReturn(func(ctx context.Context, _ *container.Container, _ updateConfig.Policy, _ *auth.Session) (bool, container.ImageID, string, error) {
				cancel()

				return false, "", "", ctx.Err()
			})

		report, _, err := update(newTestLogger(t), ctx, client, updateParams.Params{}, ratelimit.New(), nil)
		require.ErrorIs(t, err, context.Canceled)
		require.NotNil(t, report)

		assert.Equal(t, []string{"pinned"}, reportNames(report.Scanned()), "the pinned container keeps its result")
		require.Equal(t, []string{"app-a", "app-b"}, reportNames(report.Skipped()))

		for _, skipped := range report.Skipped() {
			assert.True(t, strings.HasPrefix(skipped.Error(), "update skipped: "), skipped.Error())
			assert.Contains(t, skipped.Error(), "context canceled")
		}
	})
}

// TestUpdate_CheckTimeoutSkipsOnlyItsContainer verifies that a staleness check
// failing with a timeout of its own, such as a registry request reaching its
// client timeout while the scan is still running, skips only that container.
// The scan keeps checking the other containers and does not end in an error.
func TestUpdate_CheckTimeoutSkipsOnlyItsContainer(t *testing.T) {
	t.Parallel()

	slow := skipTestContainer("a000000000000000000000000000000000000000000000000000000000000000", "slow", nil)
	fresh := skipTestContainer("b000000000000000000000000000000000000000000000000000000000000000", "fresh", nil)

	client := newMockClient(t)
	client.EXPECT().ListContainers(mock.Anything, mock.Anything).
		Return([]*container.Container{slow, fresh}, nil).Once()
	client.EXPECT().IsContainerStale(mock.Anything, mock.Anything, mock.Anything, mock.Anything).
		RunAndReturn(func(_ context.Context, c *container.Container, _ updateConfig.Policy, _ *auth.Session) (bool, container.ImageID, string, error) {
			if c.Name() == slow.Name() {
				return false, "", "", fmt.Errorf("could not determine image age: %w", context.DeadlineExceeded)
			}

			return false, c.ImageID(), "", nil
		}).Times(2)

	report, _, err := update(newTestLogger(t), t.Context(), client, updateParams.Params{}, ratelimit.New(), nil)
	require.NoError(t, err)

	assert.Equal(t, map[string]string{
		"slow": "could not determine image age: context deadline exceeded",
	}, reportErrors(report.Skipped()))
	assert.Equal(t, []string{"fresh"}, reportNames(report.Scanned()))
}

// TestUpdate_CanceledRecreateFailureIsFailed verifies that a container which
// stopped before the update's cancellation and whose replacement then fails to
// start counts as failed even though the failure wraps the cancellation,
// while the container the update never touched counts as skipped. Watchtower
// removes the failed replacement so the container can take its name back and
// start.
func TestUpdate_CanceledRecreateFailureIsFailed(t *testing.T) {
	t.Parallel()

	first := skipTestContainer("a000000000000000000000000000000000000000000000000000000000000000", "app-a", nil)
	second := skipTestContainer("b000000000000000000000000000000000000000000000000000000000000000", "app-b", nil)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	client := newMockClient(t)
	client.EXPECT().ListContainers(mock.Anything, mock.Anything).
		Return([]*container.Container{first, second}, nil).Once()
	client.EXPECT().IsContainerStale(mock.Anything, mock.Anything, mock.Anything, mock.Anything).
		Return(true, container.ImageID("sha256:new"), "", nil)
	client.EXPECT().GetImageAnnotations(mock.Anything, mock.Anything).Return(oci.Annotations{}).Maybe()

	// update stops containers one at a time on the calling goroutine. The
	// variables the stop sets don't need a lock.
	var (
		stopped   string
		stoppedID container.ContainerID
	)

	newID := container.ContainerID("e000000000000000000000000000000000000000000000000000000000000000")
	replacement := skipTestContainer(string(newID), "app-replacement", nil)

	// The steps after the stop run on a context without the update's
	// cancellation.
	liveCtx := mock.MatchedBy(func(ctx context.Context) bool {
		return ctx.Err() == nil
	})

	client.EXPECT().CreateContainer(mock.Anything, mock.Anything, mock.Anything).Return(newID, nil).Once()
	client.EXPECT().StopContainer(mock.Anything, mock.Anything, mock.Anything).
		RunAndReturn(func(_ context.Context, c *container.Container, _ time.Duration) error {
			stopped = c.Name()
			stoppedID = c.ID()

			cancel()

			return nil
		}).Once()
	// The container steps aside and its replacement takes the name. After
	// Watchtower removes the failed replacement, the container takes its name
	// back.
	client.EXPECT().RenameContainer(liveCtx, mock.Anything, mock.Anything).Return(nil).Times(3)
	client.EXPECT().StartContainerByID(mock.Anything, newID).
		Return(fmt.Errorf("start container: %w", context.Canceled)).Once()
	client.EXPECT().GetContainer(liveCtx, newID).Return(replacement, nil).Once()
	client.EXPECT().StopAndRemoveContainer(liveCtx, replacement, mock.Anything).Return(nil).Once()
	// The container that took its name back starts again.
	client.EXPECT().StartContainerByID(liveCtx, mock.MatchedBy(func(id container.ContainerID) bool {
		return id == stoppedID
	})).Return(nil).Once()

	report, _, _ := update(newTestLogger(t), ctx, client, updateParams.Params{}, ratelimit.New(), nil)
	require.NotNil(t, report)

	untouched := first.Name()
	if stopped == first.Name() {
		untouched = second.Name()
	}

	failed := reportErrors(report.Failed())
	require.Contains(t, failed, stopped, "the container whose replacement failed is a failure")
	assert.Len(t, failed, 1)
	assert.Equal(t, []string{untouched}, reportNames(report.Skipped()))
}

// TestUpdate_StopFailureStaysFailedWhenCanceled verifies that a container
// whose stop fails while the update is canceled stays reported as failed with
// the stop error. Watchtower removes the replacement it created before the
// stop and starts the container again despite the cancellation, since nothing
// replaces it. The restart phase skips the container because it never
// stopped, but that skip must not replace the failure.
func TestUpdate_StopFailureStaysFailedWhenCanceled(t *testing.T) {
	t.Parallel()

	app := skipTestContainer("a000000000000000000000000000000000000000000000000000000000000000", "app", nil)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	client := newMockClient(t)
	client.EXPECT().ListContainers(mock.Anything, mock.Anything).Return([]*container.Container{app}, nil).Once()
	client.EXPECT().IsContainerStale(mock.Anything, mock.Anything, mock.Anything, mock.Anything).
		Return(true, container.ImageID("sha256:new"), "", nil)
	client.EXPECT().GetImageAnnotations(mock.Anything, mock.Anything).Return(oci.Annotations{}).Maybe()

	newID := container.ContainerID("e000000000000000000000000000000000000000000000000000000000000000")
	replacement := skipTestContainer(string(newID), app.ReplacementName(), nil)

	client.EXPECT().CreateContainer(mock.Anything, app, app.ReplacementName()).Return(newID, nil).Once()
	client.EXPECT().StopContainer(mock.Anything, app, mock.Anything).
		RunAndReturn(func(context.Context, *container.Container, time.Duration) error {
			cancel()

			return errors.New("failed to stop container: daemon unavailable")
		}).Once()
	client.EXPECT().GetContainer(mock.Anything, newID).Return(replacement, nil).Once()
	client.EXPECT().StopAndRemoveContainer(mock.Anything, replacement, mock.Anything).Return(nil).Once()
	// The start runs on a context without the update's cancellation.
	client.EXPECT().StartContainerByID(mock.MatchedBy(func(startCtx context.Context) bool {
		return startCtx.Err() == nil
	}), app.ID()).Return(nil).Once()

	report, _, _ := update(newTestLogger(t), ctx, client, updateParams.Params{}, ratelimit.New(), nil)
	require.NotNil(t, report)

	assert.Empty(t, report.Skipped())
	assert.Equal(t, map[string]string{"app": "failed to stop container: daemon unavailable"},
		reportErrors(report.Failed()))
}

// TestUpdate_ContainerGoneBeforeStopIsSkipped verifies that in both restart
// modes a container which disappears before the update stops it, such as
// one removed or replaced after the scan, counts as skipped. Watchtower
// removes the replacement it created from the scan's inspect data before the
// stop without starting it.
func TestUpdate_ContainerGoneBeforeStopIsSkipped(t *testing.T) {
	t.Parallel()

	for _, rolling := range []bool{false, true} {
		t.Run(fmt.Sprintf("rolling=%t", rolling), func(t *testing.T) {
			t.Parallel()

			app := skipTestContainer("a000000000000000000000000000000000000000000000000000000000000000", "app", nil)

			newID := container.ContainerID("e000000000000000000000000000000000000000000000000000000000000000")
			replacement := skipTestContainer(string(newID), app.ReplacementName(), nil)

			// The mock fails the test on any rename or start.
			client := newMockClient(t)
			client.EXPECT().ListContainers(mock.Anything, mock.Anything).Return([]*container.Container{app}, nil).Once()
			client.EXPECT().IsContainerStale(mock.Anything, mock.Anything, mock.Anything, mock.Anything).
				Return(true, container.ImageID("sha256:new"), "", nil)
			client.EXPECT().GetImageAnnotations(mock.Anything, mock.Anything).Return(oci.Annotations{}).Maybe()
			client.EXPECT().CreateContainer(mock.Anything, app, app.ReplacementName()).Return(newID, nil).Once()
			client.EXPECT().StopContainer(mock.Anything, app, mock.Anything).
				Return(fmt.Errorf("no such container: %w", cerrdefs.ErrNotFound)).Once()
			client.EXPECT().GetContainer(mock.Anything, newID).Return(replacement, nil).Once()
			client.EXPECT().StopAndRemoveContainer(mock.Anything, replacement, mock.Anything).Return(nil).Once()

			report, _, err := update(newTestLogger(t), t.Context(), client, updateParams.Params{RollingRestart: rolling}, ratelimit.New(), nil)
			require.NoError(t, err)

			skips := reportErrors(report.Skipped())
			require.Contains(t, skips, "app")
			assert.Contains(t, skips["app"], "container no longer exists")
			assert.Empty(t, report.Failed())
			assert.Empty(t, report.Updated())
		})
	}
}

// TestUpdate_LeavesDependentWatchtowerRunning verifies that the session leaves
// a Watchtower container running when it updates a container that Watchtower
// depends on, with self-updates turned off or in a run-once session. The session
// recreates the dependency alone.
func TestUpdate_LeavesDependentWatchtowerRunning(t *testing.T) {
	t.Parallel()

	const watchtowerID = "b000000000000000000000000000000000000000000000000000000000000000"

	tests := []struct {
		name   string
		params updateParams.Params
	}{
		{name: "self-updates off", params: updateParams.Params{SkipSelfUpdate: true}},
		{name: "run-once", params: updateParams.Params{RunOnce: true, CurrentContainerID: watchtowerID}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			app := skipTestContainer("a000000000000000000000000000000000000000000000000000000000000000", "app", nil)
			watchtower := skipTestContainer(watchtowerID, "watchtower",
				map[string]string{
					"com.centurylinklabs.watchtower":            "true",
					"com.centurylinklabs.watchtower.depends-on": "app",
				})

			// The mock fails the test on a second recreation.
			client := newMockClient(t)
			client.EXPECT().ListContainers(mock.Anything, mock.Anything).
				Return([]*container.Container{app, watchtower}, nil).Once()
			client.EXPECT().ListLabeledContainers(mock.Anything, mock.Anything).
				Return([]*container.Container{watchtower}, nil).Maybe()
			// The session checks the containers in parallel, and the mock formats
			// the containers that an expectation names while it matches a call.
			// One expectation that names neither keeps it from reading one
			// container while another check marks that container stale.
			client.EXPECT().IsContainerStale(mock.Anything, mock.Anything, mock.Anything, mock.Anything).
				RunAndReturn(func(_ context.Context, c *container.Container, _ updateConfig.Policy, _ *auth.Session) (bool, container.ImageID, string, error) {
					if c.ID() == app.ID() {
						return true, container.ImageID("sha256:new"), "", nil
					}

					return false, c.ImageID(), "", nil
				})
			client.EXPECT().GetImageAnnotations(mock.Anything, mock.Anything).Return(oci.Annotations{}).Maybe()

			newID := container.ContainerID("e000000000000000000000000000000000000000000000000000000000000000")

			client.EXPECT().CreateContainer(mock.Anything, app, app.ReplacementName()).Return(newID, nil).Once()
			client.EXPECT().StopContainer(mock.Anything, app, mock.Anything).Return(nil).Once()
			client.EXPECT().RenameContainer(mock.Anything, app.ID(), app.ReplacedName()).Return(nil).Once()
			client.EXPECT().RenameContainer(mock.Anything, newID, app.Name()).Return(nil).Once()
			client.EXPECT().StartContainerByID(mock.Anything, newID).Return(nil).Once()
			client.EXPECT().RemoveContainer(mock.Anything, app).Return(nil).Once()

			report, _, err := update(newTestLogger(t), t.Context(), client, tt.params, ratelimit.New(), nil)
			require.NoError(t, err)

			assert.Equal(t, []string{app.Name()}, reportNames(report.Updated()))
			assert.Empty(t, report.Restarted())
			assert.Empty(t, report.Failed())
		})
	}
}

// TestUpdate_WatchtowerImageChecks verifies which Watchtower containers the
// session checks. A run-once session reports a newer image of its own container
// as stale and logs the skipped self-update. No session checks another
// instance's container. A run-once session that doesn't know its own container
// checks no Watchtower container. The report lists an unchecked container as
// fresh.
func TestUpdate_WatchtowerImageChecks(t *testing.T) {
	t.Parallel()

	const (
		watchtowerID = "c000000000000000000000000000000000000000000000000000000000000000"
		otherID      = "d000000000000000000000000000000000000000000000000000000000000000"
	)

	tests := []struct {
		name   string
		params updateParams.Params
		// checked reports whether the session checks the container's image.
		checked bool
		// wantLog holds the levels of the run-once skip message in the log.
		wantLog []string
	}{
		{
			name:    "own container in run-once",
			params:  updateParams.Params{RunOnce: true, CurrentContainerID: watchtowerID},
			checked: true,
			wantLog: []string{"info"},
		},
		{name: "another instance in run-once", params: updateParams.Params{RunOnce: true, CurrentContainerID: otherID}},
		{name: "own container unknown in run-once", params: updateParams.Params{RunOnce: true}},
		{name: "another instance", params: updateParams.Params{CurrentContainerID: otherID}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			watchtower := skipTestContainer(watchtowerID, "watchtower",
				map[string]string{"com.centurylinklabs.watchtower": "true"})

			// The mock fails the test on a check it doesn't expect.
			client := newMockClient(t)
			client.EXPECT().ListContainers(mock.Anything, mock.Anything).
				Return([]*container.Container{watchtower}, nil).Once()
			client.EXPECT().ListLabeledContainers(mock.Anything, mock.Anything).
				Return([]*container.Container{watchtower}, nil).Maybe()

			if tt.checked {
				client.EXPECT().IsContainerStale(mock.Anything, watchtower, mock.Anything, mock.Anything).
					Return(true, container.ImageID("sha256:new"), "", nil).Once()
			}

			log, buf := logcapture.NewJSON(zerolog.DebugLevel)

			report, _, err := update(log, t.Context(), client, tt.params, ratelimit.New(), nil)
			require.NoError(t, err)

			// A newer image makes a checked container stale. The report lists
			// an unchecked container as fresh.
			listed := report.Fresh()
			if tt.checked {
				listed = report.Stale()
			}

			assert.Equal(t, []string{watchtower.Name()}, reportNames(listed))

			assert.Equal(t, tt.wantLog, logcapture.Levels(t, buf.String(), logging.SelfUpdateSkippedRunOnce))
		})
	}
}

// repeatLevel returns n copies of a log level name.
func repeatLevel(level string, n int) []string {
	levels := make([]string, n)
	for i := range levels {
		levels[i] = level
	}

	return levels
}

// TestUpdate_DependencyProblemsWarnOnce verifies that a dependency problem is
// logged as a warning, which notifications include, only on the first scan
// that finds it, and at debug level on later scans.
func TestUpdate_DependencyProblemsWarnOnce(t *testing.T) {
	t.Parallel()

	const dependsOn = "com.centurylinklabs.watchtower.depends-on"

	tests := []struct {
		name       string
		containers []*container.Container
		message    string
	}{
		{
			name: "self-dependency",
			containers: []*container.Container{
				skipTestContainer(containerfixture.RandomID(), "self",
					map[string]string{dependsOn: "self"}),
			},
			message: "Skipping container update (self-dependency)",
		},
		{
			name: "depends-on entry that names no container",
			containers: []*container.Container{
				skipTestContainer(containerfixture.RandomID(), "orphan",
					map[string]string{dependsOn: "missing"}),
			},
			message: "Ignoring depends-on entry that names no container",
		},
		{
			name: "circular dependency",
			containers: []*container.Container{
				skipTestContainer(containerfixture.RandomID(), "cycle-a",
					map[string]string{dependsOn: "cycle-b"}),
				skipTestContainer(containerfixture.RandomID(), "cycle-b",
					map[string]string{dependsOn: "cycle-a"}),
			},
			message: "Skipping container update (circular dependency)",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			client := newMockClient(t)
			client.EXPECT().ListContainers(mock.Anything, mock.Anything).Return(tt.containers, nil)
			client.EXPECT().IsContainerStale(mock.Anything, mock.Anything, mock.Anything, mock.Anything).
				Return(false, container.ImageID(""), "", nil).Maybe()

			scanLevels := make([][]string, 0, 2)

			for range 2 {
				var out bytes.Buffer

				log := zerolog.New(&out).Level(zerolog.DebugLevel)

				_, _, err := update(&log, t.Context(), client, updateParams.Params{}, ratelimit.New(), nil)
				require.NoError(t, err)

				scanLevels = append(scanLevels, logcapture.Levels(t, out.String(), tt.message))
			}

			require.NotEmpty(t, scanLevels[0])
			assert.Equal(t, repeatLevel("warn", len(scanLevels[0])), scanLevels[0], "the first scan warns")
			assert.Equal(t, repeatLevel("debug", len(scanLevels[0])), scanLevels[1], "the second scan logs at debug")
		})
	}
}

// TestUpdate_SelfDependentContainerIsNotRestarted verifies that a container
// whose depends-on label names itself stays untouched when another of its
// dependencies is updated. It is reported as skipped, as the linked containers
// docs promise, and is neither stopped nor restarted.
func TestUpdate_SelfDependentContainerIsNotRestarted(t *testing.T) {
	t.Parallel()

	db := skipTestContainer(containerfixture.RandomID(), "db", nil)
	app := skipTestContainer(containerfixture.RandomID(), "app", map[string]string{labels.DependsOn: "app,db"})

	client := mockUpdate.CreateFakeClient(&mockUpdate.TestData{
		Containers: []*container.Container{db, app},
		Staleness:  map[string]bool{"db": true},
	}, false, false)

	report, _, err := update(newTestLogger(t), t.Context(), client, updateParams.Params{}, ratelimit.New(), nil)
	require.NoError(t, err)

	assert.Equal(t, map[string]string{"app": errSelfDependency.Error()}, reportErrors(report.Skipped()))
	assert.Empty(t, report.Restarted())
	require.Len(t, report.Updated(), 1)
	assert.Equal(t, db.ID(), report.Updated()[0].ID())
	assert.Equal(t, int32(1), client.TestData.StopContainerCount.Load(), "only db is stopped")
}

// TestUpdate_SelfDependencyByComposeServiceIsSkipped verifies that a
// depends-on entry naming the container's own Compose service counts as a
// self-dependency, as an entry naming its container name does.
func TestUpdate_SelfDependencyByComposeServiceIsSkipped(t *testing.T) {
	t.Parallel()

	containerLabels := composeServiceLabels("proj", "app")
	containerLabels[labels.DependsOn] = "app"

	app := skipTestContainer(containerfixture.RandomID(), "proj-app-1", containerLabels)

	client := newMockClient(t)
	client.EXPECT().ListContainers(mock.Anything, mock.Anything).Return([]*container.Container{app}, nil).Once()

	report, _, err := update(newTestLogger(t), t.Context(), client, updateParams.Params{}, ratelimit.New(), nil)
	require.NoError(t, err)

	assert.Equal(t, map[string]string{"proj-app-1": errSelfDependency.Error()}, reportErrors(report.Skipped()))
}

// TestUpdate_FailedCheckWarnsOnce verifies that a failed staleness check warns
// once per container and cause, so a lasting failure reaches notifications on
// the first scan and is logged at debug on later scans. A check failure that
// is reported in a line of its own, such as a cooldown deferral, a registry
// rate limit, an invalid Git label, or a pull the engine failed, adds no
// warning.
func TestUpdate_FailedCheckWarnsOnce(t *testing.T) {
	t.Parallel()

	const message = "Could not check container for updates"

	// Each case returns checkErrs[i] from the check in scan i and lists the
	// level the warning has in each scan, or none.
	tests := []struct {
		name      string
		checkErrs []error
		want      [][]string
	}{
		{
			name:      "a lasting failure",
			checkErrs: []error{errors.New("dial tcp: i/o timeout"), errors.New("dial tcp: i/o timeout")},
			want:      [][]string{{"warn"}, {"debug"}},
		},
		{
			name:      "a different cause",
			checkErrs: []error{errors.New("dial tcp: i/o timeout"), errors.New("unauthorized")},
			want:      [][]string{{"warn"}, {"warn"}},
		},
		{
			name: "a cooldown deferral and a failed cooldown age lookup",
			checkErrs: []error{
				&containerImage.CooldownError{Age: "20 minutes", Delay: "1 hour", Remaining: "40 minutes"},
				&containerImage.CooldownError{Delay: "1 hour", Cause: errors.New("registry unreachable")},
			},
			want: [][]string{nil, nil},
		},
		{
			name:      "a registry rate limit",
			checkErrs: []error{&ratelimit.Error{}, &ratelimit.Error{}},
			want:      [][]string{nil, nil},
		},
		{
			name: "an invalid Git label",
			checkErrs: []error{
				fmt.Errorf("git check: %w: weekly", semver.ErrInvalidPolicy),
				fmt.Errorf("git check: %w: bad host", provenance.ErrInvalidHost),
			},
			want: [][]string{nil, nil},
		},
		{
			name: "a pull the engine failed",
			checkErrs: []error{
				&containerImage.PullError{Err: errors.New("net/http: timeout awaiting response headers"), Image: "org/app:latest", Podman: false},
				&containerImage.PullError{Err: errors.New("net/http: timeout awaiting response headers"), Image: "org/app:latest", Podman: false},
			},
			want: [][]string{nil, nil},
		},
		{
			name: "an image the signature policy does not accept",
			checkErrs: []error{
				&containerImage.SignatureError{Err: errors.New("no valid signature: none stored"), Digest: "sha256:abc"},
				&containerImage.SignatureError{Err: errors.New("no valid signature: none stored"), Digest: "sha256:abc"},
			},
			want: [][]string{nil, nil},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			// A fresh ID per run keeps the process-wide record of reported
			// problems from carrying over between test runs.
			app := skipTestContainer(containerfixture.RandomID(), "app", nil)

			got := make([][]string, 0, len(tt.checkErrs))

			for _, checkErr := range tt.checkErrs {
				client := newMockClient(t)
				client.EXPECT().ListContainers(mock.Anything, mock.Anything).Return([]*container.Container{app}, nil).Once()
				client.EXPECT().IsContainerStale(mock.Anything, mock.Anything, mock.Anything, mock.Anything).
					Return(false, app.ImageID(), "", checkErr).Once()

				var out bytes.Buffer

				log := zerolog.New(&out).Level(zerolog.DebugLevel)

				_, _, err := update(&log, t.Context(), client, updateParams.Params{}, ratelimit.New(), nil)
				require.NoError(t, err)

				got = append(got, logcapture.Levels(t, out.String(), message))
			}

			assert.Equal(t, tt.want, got)
		})
	}
}

// TestUpdate_FailedPullWarnsOnce verifies that a pull the engine failed is
// reported in a line that names the engine and carries only the engine's
// error. It warns once per container and cause, and the skipped container's
// reason names the engine.
func TestUpdate_FailedPullWarnsOnce(t *testing.T) {
	t.Parallel()

	// A fresh ID per run keeps the process-wide record of reported problems
	// from carrying over between test runs.
	app := skipTestContainer(containerfixture.RandomID(), "app", nil)
	pullErr := &containerImage.PullError{
		Err:    errors.New("net/http: timeout awaiting response headers"),
		Image:  app.ImageName(),
		Podman: true,
	}

	// pullEntry is the line reporting the failed pull.
	type pullEntry struct {
		Message   string `json:"message"`
		Level     string `json:"level"`
		Container string `json:"container"`
		Image     string `json:"image"`
		Engine    string `json:"engine"`
		Error     string `json:"error"`
	}

	levels := make([]string, 0, 2)

	for scan := range 2 {
		client := newMockClient(t)
		client.EXPECT().ListContainers(mock.Anything, mock.Anything).Return([]*container.Container{app}, nil).Once()
		client.EXPECT().IsContainerStale(mock.Anything, mock.Anything, mock.Anything, mock.Anything).
			Return(false, app.ImageID(), "", pullErr).Once()

		var out bytes.Buffer

		log := zerolog.New(&out).Level(zerolog.DebugLevel)

		report, _, err := update(&log, t.Context(), client, updateParams.Params{}, ratelimit.New(), nil)
		require.NoError(t, err)

		assert.Equal(t, map[string]string{"app": "Podman could not pull " + app.ImageName() + ": net/http: timeout awaiting response headers"},
			reportErrors(report.Skipped()))

		entries := slices.DeleteFunc(logcapture.Entries[pullEntry](t, out.String()), func(e pullEntry) bool {
			return e.Message != logging.ImagePullFailed
		})
		require.Len(t, entries, 1, "scan %d", scan)
		assert.Equal(t, "app", entries[0].Container)
		assert.Equal(t, app.ImageName(), entries[0].Image)
		assert.Equal(t, "Podman", entries[0].Engine)
		assert.Equal(t, "net/http: timeout awaiting response headers", entries[0].Error)

		levels = append(levels, entries[0].Level)
	}

	assert.Equal(t, []string{"warn", "debug"}, levels)
}

// TestUpdate_UnverifiedImageWarnsOnce verifies that an update blocked by the
// image signature policy is reported in a line with the digest and the
// policy's reason. It warns once per container and digest, and warns again
// for the next digest the policy does not accept.
func TestUpdate_UnverifiedImageWarnsOnce(t *testing.T) {
	t.Parallel()

	// A fresh ID per run keeps the process-wide record of reported problems
	// from carrying over between test runs.
	app := skipTestContainer(containerfixture.RandomID(), "app", nil)

	// signatureEntry is the line reporting the held back update.
	type signatureEntry struct {
		Message   string `json:"message"`
		Level     string `json:"level"`
		Container string `json:"container"`
		Digest    string `json:"digest"`
		Error     string `json:"error"`
	}

	levels := make([]string, 0, 3)

	for scan, imageDigest := range []string{"sha256:aaa", "sha256:aaa", "sha256:bbb"} {
		signatureErr := &containerImage.SignatureError{
			Err:    errors.New("image signature verification failed: rule 1: authority 1: no valid signature: none stored"),
			Digest: imageDigest,
		}

		client := newMockClient(t)
		client.EXPECT().ListContainers(mock.Anything, mock.Anything).Return([]*container.Container{app}, nil).Once()
		client.EXPECT().IsContainerStale(mock.Anything, mock.Anything, mock.Anything, mock.Anything).
			Return(false, app.ImageID(), "", signatureErr).Once()

		var out bytes.Buffer

		log := zerolog.New(&out).Level(zerolog.DebugLevel)

		report, _, err := update(&log, t.Context(), client, updateParams.Params{}, ratelimit.New(), nil)
		require.NoError(t, err)

		assert.Equal(t, map[string]string{"app": signatureErr.Error()}, reportErrors(report.Skipped()))
		assert.Empty(t, report.Updated())

		entries := slices.DeleteFunc(logcapture.Entries[signatureEntry](t, out.String()), func(e signatureEntry) bool {
			return e.Message != logging.ImageNotVerified
		})
		require.Len(t, entries, 1, "scan %d", scan)
		assert.Equal(t, "app", entries[0].Container)
		assert.Equal(t, imageDigest, entries[0].Digest)
		assert.Equal(t, signatureErr.Error(), entries[0].Error)

		levels = append(levels, entries[0].Level)
	}

	assert.Equal(t, []string{"warn", "debug", "warn"}, levels)
}

// Test_holdUnverifiedImages verifies that a stale container stays in the
// update only when the image its tag points to after the checks is accepted.
// The container is then recreated without the commit stamp of an earlier Git
// build, and from that exact image when a policy accepted it. A container
// whose image is refused or cannot be checked is reported as skipped, and a
// fresh container is not checked.
func Test_holdUnverifiedImages(t *testing.T) {
	t.Parallel()

	const checked = container.ImageID("sha256:new")

	refused := &containerImage.SignatureError{
		Err:    errors.New("image signature verification failed: rule 1: authority 1: no valid signature: none stored"),
		Digest: "sha256:aaa",
	}

	tests := map[string]struct {
		// fresh leaves the container out of the update before the check.
		fresh bool
		// accepted is the ID of the image the check accepts.
		accepted container.ImageID
		// verifyErr is the outcome of checking the image under the tag.
		verifyErr error
		// wantSkipped is the reason the container is skipped for, or empty
		// when it stays in the update.
		wantSkipped string
	}{
		"accepted image":                {accepted: "sha256:accepted"},
		"no policy":                     {},
		"refused image":                 {verifyErr: refused, wantSkipped: refused.Error()},
		"image that cannot be checked":  {verifyErr: errors.New("inspect failed"), wantSkipped: "inspect failed"},
		"container that is not updated": {fresh: true},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			log := newTestLogger(t)
			config := updateParams.Params{}

			app := skipTestContainer(containerfixture.RandomID(), "app", map[string]string{labels.GitLastCommit: "abc123"})
			app.SetStale(!test.fresh)

			progress := &state.Progress{}
			progress.AddScanned(log, app, checked, config)

			client := mockUpdate.NewMockClient(t)
			if !test.fresh {
				client.EXPECT().VerifyUpdateImage(mock.Anything, app, config.Policy, checked, mock.Anything).
					Return(test.accepted, test.verifyErr).Once()
			}

			err := holdUnverifiedImages(log, t.Context(), client, config, nil, nil, progress, []*container.Container{app})
			require.NoError(t, err)
			assert.Equal(t, test.accepted, app.ReplacementImage())

			_, stamped := app.GetLabel(labels.GitLastCommit)
			assert.Equal(t, test.fresh || test.verifyErr != nil, stamped)

			skipped := reportErrors(progress.Report(log).Skipped())

			if test.wantSkipped == "" {
				assert.Empty(t, skipped)
				assert.Equal(t, !test.fresh, app.IsStale())

				return
			}

			assert.Equal(t, map[string]string{"app": test.wantSkipped}, skipped)
			assert.False(t, app.IsStale())
		})
	}
}

// Test_holdUnverifiedImages_gitWatched verifies that a stale Git-watched
// container is not checked, since its image is built and no rule covers it.
// The client mock fails the test on any call it receives.
func Test_holdUnverifiedImages_gitWatched(t *testing.T) {
	t.Parallel()

	log := newTestLogger(t)
	config := updateParams.Params{Git: gitConfig.Defaults{Enable: true}}

	app, gitClient, _ := gitWatchedTestContainer(t, nil)
	app.SetStale(true)

	progress := &state.Progress{}
	progress.AddScanned(log, app, "sha256:built", config)

	err := holdUnverifiedImages(log, t.Context(), mockUpdate.NewMockClient(t), config, nil,
		rebuild.NewSession(gitClient, nil), progress, []*container.Container{app})

	require.NoError(t, err)
	assert.True(t, app.IsStale())
}

// TestUpdate_StopDuringImageRecheckKeepsTheChecks verifies that a session
// stopped while it checks the images under the tags again returns the stop
// with the report of its staleness checks, and recreates nothing.
func TestUpdate_StopDuringImageRecheckKeepsTheChecks(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)

	errStop := errors.New("terminated signal received")

	app := skipTestContainer(containerfixture.RandomID(), "app", nil)

	client := mockUpdate.NewMockClient(t)
	client.EXPECT().ListContainers(mock.Anything, mock.Anything).Return([]*container.Container{app}, nil).Once()
	client.EXPECT().ListContainersNamed(mock.Anything, container.TemporaryNamePattern).Return(nil, nil).Once()
	client.EXPECT().ListAllContainersWithLabel(mock.Anything, labels.ReviveStopped).Return(nil, nil).Once()
	client.EXPECT().IsContainerStale(mock.Anything, app, mock.Anything, mock.Anything).
		Return(true, container.ImageID("sha256:new"), "", nil).Once()
	client.EXPECT().GetImageAnnotations(mock.Anything, mock.Anything).Return(oci.Annotations{}).Once()
	client.EXPECT().ListDependents(mock.Anything, mock.Anything).Return(nil, nil).Once()
	client.EXPECT().VerifyUpdateImage(mock.Anything, app, mock.Anything, mock.Anything, mock.Anything).RunAndReturn(
		func(ctx context.Context, _ *container.Container, _ updateConfig.Policy, _ container.ImageID, _ *auth.Session) (container.ImageID, error) {
			cancel(errStop)

			return "", fmt.Errorf("inspect image: %w", context.Cause(ctx))
		},
	).Once()

	report, _, err := update(newTestLogger(t), ctx, client, updateParams.Params{}, ratelimit.New(), nil)

	require.ErrorIs(t, err, context.Canceled)
	require.NotNil(t, report)
	assert.Len(t, report.Stale(), 1)
	assert.Empty(t, report.Updated())
}

// Test_holdUnverifiedImages_unrecorded verifies that a stale container the
// session has no status for is left alone.
func Test_holdUnverifiedImages_unrecorded(t *testing.T) {
	t.Parallel()

	app := skipTestContainer(containerfixture.RandomID(), "app", nil)
	app.SetStale(true)

	err := holdUnverifiedImages(newTestLogger(t), t.Context(), mockUpdate.NewMockClient(t), updateParams.Params{}, nil, nil,
		&state.Progress{}, []*container.Container{app})

	require.NoError(t, err)
	assert.True(t, app.IsStale())
}

// Test_holdUnverifiedImages_canceled verifies that a session that ends during
// the checks returns the cancellation and clears the staleness of the
// containers it did not check, the one whose check the end cut short included.
// A rebind then recreates them from the images they run. The report doesn't
// list them as skipped.
func Test_holdUnverifiedImages_canceled(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	log := newTestLogger(t)
	config := updateParams.Params{}
	progress := &state.Progress{}

	app := skipTestContainer(containerfixture.RandomID(), "app", nil)
	later := skipTestContainer(containerfixture.RandomID(), "later", nil)

	for _, c := range []*container.Container{app, later} {
		c.SetStale(true)
		progress.AddScanned(log, c, "sha256:new", config)
	}

	// The strict mock fails on a check of the later container.
	client := mockUpdate.NewMockClient(t)
	client.EXPECT().VerifyUpdateImage(mock.Anything, app, mock.Anything, mock.Anything, mock.Anything).
		Return("", &containerImage.SignatureError{Err: ctx.Err(), Digest: ""}).Once()

	err := holdUnverifiedImages(log, ctx, client, config, nil, nil, progress, []*container.Container{app, later})

	require.ErrorIs(t, err, context.Canceled)
	assert.False(t, app.IsStale())
	assert.False(t, later.IsStale())
	assert.Empty(t, progress.Report(log).Skipped())
}

// TestUpdate_UnparsableImageWarnsOnce verifies that a container whose image
// reference cannot be parsed is skipped with a warning on the first scan and
// logged at debug on later scans, as for a failed staleness check.
func TestUpdate_UnparsableImageWarnsOnce(t *testing.T) {
	t.Parallel()

	// Neither the uppercase image name nor the fallback built from the
	// container name parses as an image reference.
	app := mockUpdate.CreateMockContainerWithConfig(
		containerfixture.RandomID(),
		"/Bad Name",
		"Org/App:latest",
		true,
		false,
		time.Now(),
		&dockerContainer.Config{Image: "Org/App:latest"},
	)

	got := make([][]string, 0, 2)

	for range 2 {
		client := newMockClient(t)
		client.EXPECT().ListContainers(mock.Anything, mock.Anything).Return([]*container.Container{app}, nil).Once()

		var out bytes.Buffer

		log := zerolog.New(&out).Level(zerolog.DebugLevel)

		report, _, err := update(&log, t.Context(), client, updateParams.Params{}, ratelimit.New(), nil)
		require.NoError(t, err)
		require.Len(t, report.Skipped(), 1)

		got = append(got, logcapture.Levels(t, out.String(), "Could not check container for updates"))
	}

	assert.Equal(t, [][]string{{"warn"}, {"debug"}}, got)
}

// TestUpdate_UnrecreatableConfigWarnsOnce verifies that a stale container whose
// configuration cannot be recreated is skipped with a warning on the first scan.
// The second scan logs it at debug, so the blocked update reaches notifications
// once. The container's image could not be inspected, so it has no image info.
func TestUpdate_UnrecreatableConfigWarnsOnce(t *testing.T) {
	t.Parallel()

	// Without image info, VerifyConfiguration rejects the container.
	app := container.NewContainer(nil, &dockerContainer.InspectResponse{
		ID:         containerfixture.RandomID(),
		Name:       "/app",
		Config:     &dockerContainer.Config{Image: "org/app:latest"},
		HostConfig: &dockerContainer.HostConfig{},
	}, nil)

	got := make([][]string, 0, 2)

	for range 2 {
		client := newMockClient(t)
		client.EXPECT().ListContainers(mock.Anything, mock.Anything).Return([]*container.Container{app}, nil).Once()
		client.EXPECT().IsContainerStale(mock.Anything, mock.Anything, mock.Anything, mock.Anything).
			Return(true, container.ImageID("sha256:new"), "", nil).Once()

		var out bytes.Buffer

		log := zerolog.New(&out).Level(zerolog.DebugLevel)

		report, _, err := update(&log, t.Context(), client, updateParams.Params{}, ratelimit.New(), nil)
		require.NoError(t, err)
		require.Len(t, report.Skipped(), 1)

		got = append(got, logcapture.Levels(t, out.String(), "Could not update container. Its configuration cannot be recreated"))
	}

	assert.Equal(t, [][]string{{"warn"}, {"debug"}}, got)
}

// TestUpdate_InvalidGitLabelWarnsOnce verifies that a Git-watched container
// with an invalid git semver policy or git-host label warns on the first scan
// and logs at debug on the next. The git-host warning leaves out the label's
// value, since it can hold a credential.
func TestUpdate_InvalidGitLabelWarnsOnce(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		labels  map[string]string
		message string
	}{
		{
			name:    "git semver policy",
			labels:  map[string]string{labels.GitSemverPolicy: "nightly"},
			message: "Skipped container with an invalid git semver policy",
		},
		{
			name:    "git-host",
			labels:  map[string]string{labels.GitHost: "ftp://user:supersecret@evil.example"},
			message: "Skipped container with an invalid git-host",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			containerLabels := map[string]string{
				labels.GitRepo: "https://github.com/org/app.git",
				labels.GitRef:  "main",
			}
			maps.Copy(containerLabels, tt.labels)

			app := skipTestContainer(containerfixture.RandomID(), "app", containerLabels)

			// The label is rejected before any request reaches the remote.
			gitClient := git.New(newTestLogger(t), git.Options{Timeout: time.Second})

			got := make([][]string, 0, 2)

			for range 2 {
				client := newMockClient(t)
				client.EXPECT().ListContainers(mock.Anything, mock.Anything).Return([]*container.Container{app}, nil).Once()

				var out bytes.Buffer

				log := zerolog.New(&out).Level(zerolog.DebugLevel)

				report, _, err := update(&log, t.Context(), client,
					updateParams.Params{Git: gitConfig.Defaults{Enable: true}}, ratelimit.New(), nil, gitClient)
				require.NoError(t, err)
				require.Len(t, report.Skipped(), 1)
				assert.NotContains(t, out.String(), "supersecret")
				// Notification templates name the container from this field.
				assert.Contains(t, out.String(), `"container":"app","image":"org/app:latest","message":"`+tt.message+`"`)

				got = append(got, logcapture.Levels(t, out.String(), tt.message))
			}

			assert.Equal(t, [][]string{{"warn"}, {"debug"}}, got)
		})
	}
}

// TestUpdate_BlockedSelfUpdateDoesNotDelayExit verifies that a run-once
// session delays its exit after a failed check of Watchtower's own image, and
// not after the signature policy blocked that image, which is no failed pull.
func TestUpdate_BlockedSelfUpdateDoesNotDelayExit(t *testing.T) {
	t.Parallel()

	const delayed = "Watchtower self-update pull failed - sleeping to prevent rapid restarts"

	tests := map[string]struct {
		checkErr  error
		wantDelay bool
	}{
		"a failed check": {checkErr: errors.New("dial tcp: i/o timeout"), wantDelay: true},
		"an image the signature policy blocks": {
			checkErr: &containerImage.SignatureError{Err: errors.New("no valid signature: none stored"), Digest: "sha256:abc"},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			watchtower := skipTestContainer(containerfixture.RandomID(), "watchtower",
				map[string]string{labels.Watchtower: "true"})

			client := newMockClient(t)
			client.EXPECT().ListContainers(mock.Anything, mock.Anything).Return([]*container.Container{watchtower}, nil).Once()
			client.EXPECT().IsContainerStale(mock.Anything, mock.Anything, mock.Anything, mock.Anything).
				Return(false, watchtower.ImageID(), "", test.checkErr).Once()
			// The session also looks for older Watchtower instances to remove.
			client.EXPECT().ListLabeledContainers(mock.Anything, labels.Watchtower).
				Return([]*container.Container{watchtower}, nil).Maybe()

			var out bytes.Buffer

			log := zerolog.New(&out).Level(zerolog.DebugLevel)

			_, _, err := update(&log, t.Context(), client, updateParams.Params{
				RunOnce:            true,
				PullFailureDelay:   time.Millisecond,
				CurrentContainerID: watchtower.ID(),
			}, ratelimit.New(), nil)
			require.NoError(t, err)

			assert.Equal(t, test.wantDelay, strings.Contains(out.String(), delayed))
		})
	}
}
