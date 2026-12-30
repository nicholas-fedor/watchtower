package update

import (
	"context"
	"net/url"
	"testing"
	"testing/synctest"
	"time"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	dockerContainer "github.com/moby/moby/api/types/container"

	"github.com/nicholas-fedor/watchtower/internal/container"
	"github.com/nicholas-fedor/watchtower/internal/container/labels"
	"github.com/nicholas-fedor/watchtower/internal/container/oci"
	"github.com/nicholas-fedor/watchtower/internal/observability/events"
	"github.com/nicholas-fedor/watchtower/internal/observability/metrics"
	gitConfig "github.com/nicholas-fedor/watchtower/internal/settings/config/git"
	mockUpdate "github.com/nicholas-fedor/watchtower/internal/update/mocks"
	updateParams "github.com/nicholas-fedor/watchtower/internal/update/params"
)

// TestRunUpdatesWithNotifications_UpdateEndKeepsPartialResults verifies that
// work finished before a session ends early is still reported and cleaned up.
// The restart phase ends after replacing one of two containers.
// The notification and the metric carry the partial report, and the replaced
// container's old image is removed. A stop ends the session without a failed
// scan, so subscribers get scan_completed. A passed deadline is an update
// error, so the metric marks a failed scan and subscribers get scan_failed.
// With the notifications level above error, the failed session's report is
// held back, while the metric and the cleanup stay the same.
func TestRunUpdatesWithNotifications_UpdateEndKeepsPartialResults(t *testing.T) {
	t.Parallel()

	const newID = container.ContainerID("e000000000000000000000000000000000000000000000000000000000000000")

	tests := []struct {
		name string
		// batch turns rolling restarts off. The session then ends while the
		// first container stops, and otherwise during the health wait of its
		// replacement.
		batch bool
		// newContext returns the session's context and the function that
		// ends the session.
		newContext func(t *testing.T) (context.Context, func())
		// wantMetric holds the counts of the metric the session returns. A
		// failed scan ends with scan_failed for subscribers, any other with
		// scan_completed.
		wantMetric *metrics.Metric
		// level is the notifications level.
		level zerolog.Level
		// wantSent is whether the session's report is sent.
		wantSent bool
	}{
		{
			name:       "stopped",
			newContext: stoppableContext,
			wantMetric: &metrics.Metric{Scanned: 1, Updated: 1, Skipped: 1},
			level:      zerolog.InfoLevel,
			wantSent:   true,
		},
		{
			name:       "past its deadline",
			newContext: expiringContext,
			wantMetric: &metrics.Metric{Scanned: 1, Updated: 1, Skipped: 1, ScanFailed: true},
			level:      zerolog.InfoLevel,
			wantSent:   true,
		},
		{
			name:       "stopped during batch restarts",
			batch:      true,
			newContext: stoppableContext,
			wantMetric: &metrics.Metric{Scanned: 1, Updated: 1, Skipped: 1},
			level:      zerolog.InfoLevel,
			wantSent:   true,
		},
		{
			name:       "past its deadline during batch restarts",
			batch:      true,
			newContext: expiringContext,
			wantMetric: &metrics.Metric{Scanned: 1, Updated: 1, Skipped: 1, ScanFailed: true},
			level:      zerolog.InfoLevel,
			wantSent:   true,
		},
		{
			name:       "past its deadline with the notifications level at fatal",
			newContext: expiringContext,
			wantMetric: &metrics.Metric{Scanned: 1, Updated: 1, Skipped: 1, ScanFailed: true},
			level:      zerolog.FatalLevel,
			wantSent:   false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				// appContainer returns a running container that uses the given image.
				appContainer := func(id, name, image string) *container.Container {
					return mockUpdate.CreateMockContainerWithConfig(
						id,
						name,
						image,
						true,
						false,
						time.Now(),
						&dockerContainer.Config{Image: image},
					)
				}

				first := appContainer("a000000000000000000000000000000000000000000000000000000000000000", "/app-a", "org/app-a:1")
				second := appContainer("b000000000000000000000000000000000000000000000000000000000000000", "/app-b", "org/app-b:1")

				ctx, endSession := tt.newContext(t)

				client := newMockClient(t)
				client.EXPECT().ListContainers(mock.Anything, mock.Anything).
					Return([]*container.Container{first, second}, nil).Once()
				client.EXPECT().IsContainerStale(mock.Anything, mock.Anything, mock.Anything, mock.Anything).
					Return(true, container.ImageID("sha256:new"), "", nil).Times(2)
				client.EXPECT().GetImageAnnotations(mock.Anything, mock.Anything).Return(oci.Annotations{})

				// The session ends before the restart phase replaces the
				// other container.
				client.EXPECT().CreateContainer(mock.Anything, mock.Anything, mock.Anything).Return(newID, nil).Once()
				client.EXPECT().StopContainer(mock.Anything, mock.Anything, mock.Anything).
					RunAndReturn(func(context.Context, *container.Container, time.Duration) error {
						if tt.batch {
							endSession()
						}

						return nil
					}).Once()
				client.EXPECT().RenameContainer(mock.Anything, mock.Anything, mock.Anything).Return(nil).Times(2)
				client.EXPECT().StartContainerByID(mock.Anything, newID).Return(nil).Once()
				client.EXPECT().RemoveContainer(mock.Anything, mock.Anything).Return(nil).Once()

				if !tt.batch {
					client.EXPECT().WaitForContainerHealthy(mock.Anything, newID, mock.Anything).
						RunAndReturn(func(context.Context, container.ContainerID, time.Duration) error {
							endSession()

							return nil
						}).Once()
				}

				var removed []container.ImageID

				client.EXPECT().RemoveImageByID(mock.Anything, mock.Anything, mock.Anything).
					Run(func(_ context.Context, id container.ImageID, _ []string) {
						removed = append(removed, id)
					}).
					Return(nil)

				notifier := notifierAt(t, tt.level)
				batch := expectSessionBatch(t, notifier)

				broadcaster := events.NewBroadcaster()
				published, _ := broadcaster.SubscribeWithDone()

				metric := RunUpdatesWithNotifications(ctx, RunUpdatesWithNotificationsParams{
					Logger:           newTestLogger(t),
					Client:           client,
					Notifier:         notifier,
					EventBroadcaster: broadcaster,
					Update:           updateParams.Params{RollingRestart: !tt.batch, Cleanup: true},
				})

				assert.Len(t, metric.Containers, 1, "the metric lists the replaced container")

				metric.Containers = nil
				assert.Equal(t, tt.wantMetric, metric)

				assert.Len(t, removed, 1, "the replaced container's old image is removed")

				if tt.wantSent {
					require.Len(t, batch.sent, 1, "one notification is sent")
					require.Len(t, batch.sent[0].Updated(), 1, "the notification reports the replaced container")
					assert.Len(t, batch.sent[0].Skipped(), 1, "the notification reports the container left unprocessed as skipped")
					assert.Empty(t, batch.sent[0].Failed())
					assert.Equal(t, []container.ImageID{batch.sent[0].Updated()[0].CurrentImageID()}, removed)
				} else {
					assert.Empty(t, batch.sent, "the report is below the notifications level")
				}

				wantEnd := "scan_completed"
				if tt.wantMetric.ScanFailed {
					wantEnd = "scan_failed"
				}

				assert.Equal(t, []string{"scan_started", "image_cleanup", wantEnd}, publishedTypes(published))
			})
		})
	}
}

// TestRunUpdatesWithNotifications_EndDuringGitRebuild verifies the result of a
// session that ends while it builds a Git-watched image. The session reports
// the container as failed. The scan counts as failed after a passed deadline
// but not after a stop.
func TestRunUpdatesWithNotifications_EndDuringGitRebuild(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		// newContext returns the session's context and the function that
		// ends the session.
		newContext func(t *testing.T) (context.Context, func())
		// wantEnd is the event that ends the scan. The metric marks a failed
		// scan along with the scan_failed event.
		wantEnd string
	}{
		{
			name:       "stopped",
			newContext: stoppableContext,
			wantEnd:    "scan_completed",
		},
		{
			name:       "past its deadline",
			newContext: expiringContext,
			wantEnd:    "scan_failed",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				app, gitClient, _ := gitWatchedTestContainer(t, nil)
				ctx, endSession := tt.newContext(t)

				client := mockUpdate.NewMockClient(t)
				client.EXPECT().ListContainers(mock.Anything, mock.Anything).
					Return([]*container.Container{app}, nil).Once()
				client.EXPECT().ListContainersNamed(mock.Anything, mock.Anything).Return(nil, nil).Once()
				client.EXPECT().ListAllContainersWithLabel(mock.Anything, mock.Anything).Return(nil, nil).Maybe()

				// The check reads a local repository, which a build rejects.
				// The label changes to a hosted one between the two.
				client.EXPECT().ListDependents(mock.Anything, mock.Anything).
					RunAndReturn(func(context.Context, []*container.Container) ([]*container.Container, error) {
						app.ContainerInfo().Config.Labels[labels.GitRepo] = "https://git.example.com/app.git"

						return nil, nil
					}).Once()
				client.EXPECT().BuildRemoteImage(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
					RunAndReturn(func(ctx context.Context, _ string, _ *url.Userinfo, _ string, _ []string) (container.ImageID, error) {
						endSession()

						return "", ctx.Err()
					}).Once()

				notifier := notifierAt(t, zerolog.InfoLevel)
				batch := expectSessionBatch(t, notifier)

				broadcaster := events.NewBroadcaster()
				published, _ := broadcaster.SubscribeWithDone()

				metric := RunUpdatesWithNotifications(ctx, RunUpdatesWithNotificationsParams{
					Logger:           newTestLogger(t),
					Client:           client,
					Notifier:         notifier,
					EventBroadcaster: broadcaster,
					GitClient:        gitClient,
					Update:           updateParams.Params{Git: gitConfig.Defaults{Enable: true}},
				})

				metric.Containers = nil
				assert.Equal(t, &metrics.Metric{Scanned: 1, Failed: 1, ScanFailed: tt.wantEnd == "scan_failed"}, metric)

				require.Len(t, batch.sent, 1, "one notification is sent")
				assert.Len(t, batch.sent[0].Failed(), 1, "the notification reports the container whose build was cut short")

				assert.Equal(t, []string{"scan_started", tt.wantEnd}, publishedTypes(published))
			})
		})
	}
}
