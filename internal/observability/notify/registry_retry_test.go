package notify

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	dockerContainer "github.com/moby/moby/api/types/container"
	dockerClient "github.com/moby/moby/client"

	"github.com/nicholas-fedor/watchtower/internal/container"
	"github.com/nicholas-fedor/watchtower/internal/container/image"
	"github.com/nicholas-fedor/watchtower/internal/container/labels"
	mockContainer "github.com/nicholas-fedor/watchtower/internal/container/mocks"
	"github.com/nicholas-fedor/watchtower/internal/observability/logging"
	"github.com/nicholas-fedor/watchtower/internal/observability/notify/format"
	"github.com/nicholas-fedor/watchtower/internal/registry/auth"
	"github.com/nicholas-fedor/watchtower/internal/registry/ratelimit"
	registryConfig "github.com/nicholas-fedor/watchtower/internal/settings/config/registry"
	updateConfig "github.com/nicholas-fedor/watchtower/internal/settings/config/update"
)

// TestPullRecoveryAfterReplacement inspects a replacement between the first
// 429 and the end of the pull. The original container's labels govern delivery.
func TestPullRecoveryAfterReplacement(t *testing.T) {
	const ref = "ghcr.io/example/worker:latest"

	muted := map[string]string{labels.Notify: "false"}
	enabled := map[string]string{labels.Notify: "true"}
	warnings := map[string]string{labels.NotificationsLevel: "warn"}

	for _, tc := range []struct {
		name                          string
		original, replacement         map[string]string
		global                        zerolog.Level
		wantRecovery, wantReplacement bool
	}{
		{"muted to default", muted, nil, zerolog.InfoLevel, false, true},
		{"warnings to enabled", warnings, enabled, zerolog.InfoLevel, false, true},
		{"default to enabled", nil, enabled, zerolog.WarnLevel, false, true},
		{"enabled to muted", enabled, muted, zerolog.WarnLevel, true, false},
		{"default to muted", nil, muted, zerolog.InfoLevel, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n := createTestNotifier(t, newTestLogger(t), []string{}, tc.global, true, format.StaticData{}, 0)
			t.Cleanup(n.Close)

			var logs bytes.Buffer

			log := zerolog.New(&logs).Hook(n)
			original := container.NewContainer(nil, &dockerContainer.InspectResponse{
				ID: "original", Name: "/worker", Config: &dockerContainer.Config{Image: ref, Labels: tc.original},
			}, nil)
			n.SetContainerLevel(original)
			end := n.StartNotification()

			api := mockContainer.NewMockAPIClient(t)
			api.EXPECT().Info(mock.Anything, mock.Anything).Return(dockerClient.SystemInfoResult{}, nil).Maybe()
			api.EXPECT().ImageInspect(mock.Anything, ref).Return(dockerClient.ImageInspectResult{ID: "new-image"}, nil).Twice()
			api.EXPECT().ImagePull(mock.Anything, ref, mock.Anything).
				Return(nil, errors.New("toomanyrequests: retry-after: 50.127µs, allowed: 44000/minute")).Once()

			response := mockContainer.NewMockImagePullResponse(t)
			response.EXPECT().Wait(mock.Anything).Run(func(context.Context) {
				n.SetContainerLevel(labeledContainer("worker", tc.replacement))
			}).Return(nil).Once()
			response.EXPECT().Close().Return(nil).Once()
			api.EXPECT().ImagePull(mock.Anything, ref, mock.Anything).Return(response, nil).Once()

			session := auth.NewSession(registryConfig.Registry{}, ratelimit.NewWithBackoffWindow(time.Minute))
			client := image.NewClient(api, &log, session, nil)
			stale, _, _, err := client.IsContainerStale(t.Context(), original, updateConfig.Policy{}, "never")
			require.NoError(t, err)
			assert.True(t, stale)
			end()

			assert.Contains(t, logs.String(), logging.RegistryBackoffRecovered)

			messages := strings.Join(sentMessages(n), "\n")
			if tc.wantRecovery {
				assert.Contains(t, messages, "Registry request for worker ("+ref+") succeeded after 1 retry")
			} else {
				assert.Empty(t, messages)
			}

			assert.Equal(t, tc.wantReplacement, n.Notifies("worker", zerolog.InfoLevel))
		})
	}
}
