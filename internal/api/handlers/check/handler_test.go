package check

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/synctest"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/humatest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	mockCheck "github.com/nicholas-fedor/watchtower/internal/api/handlers/check/mocks"
	"github.com/nicholas-fedor/watchtower/internal/observability/events"
)

// serve sends a POST request to a handler that is mounted on a Huma test API.
//
// Parameters:
//   - t: Test the request belongs to.
//   - h: The handler to mount.
//   - target: The request's path and query.
//
// Returns:
//   - *httptest.ResponseRecorder: The handler's recorded response.
func serve(t *testing.T, h *Handler, target string) *httptest.ResponseRecorder {
	t.Helper()

	_, api := humatest.New(t)
	huma.Register(api, h.Operation(), h.Handle)

	return api.PostCtx(t.Context(), target)
}

func TestNew(t *testing.T) {
	tests := []struct {
		name  string
		check CheckFunc
	}{
		{
			name:  "with check function",
			check: func(_ context.Context, _, _ []string) ([]ContainerCheck, error) { return nil, nil },
		},
		{
			name:  "with nil check function",
			check: nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := New(newTestLogger(t), tt.check, 5*time.Minute, nil, nil, events.ScanStartedData{})
			require.NotNil(t, h)
			assert.Equal(t, "/v1/check", h.Path)
		})
	}
}

func TestHandler_Handle(t *testing.T) {
	tests := []struct {
		name       string
		checkFunc  CheckFunc
		wantStatus int
	}{
		{
			name: "successful check returns 200",
			checkFunc: func(_ context.Context, _, _ []string) ([]ContainerCheck, error) {
				return []ContainerCheck{
					{Name: "container1", Image: "nginx:latest", ImageID: "sha256:abc", UpdateAvailable: true},
				}, nil
			},
			wantStatus: http.StatusOK,
		},
		{
			name: "empty results returns 200",
			checkFunc: func(_ context.Context, _, _ []string) ([]ContainerCheck, error) {
				return []ContainerCheck{}, nil
			},
			wantStatus: http.StatusOK,
		},
		{
			name: "check error returns 500",
			checkFunc: func(_ context.Context, _, _ []string) ([]ContainerCheck, error) {
				return nil, errors.New("docker error")
			},
			wantStatus: http.StatusInternalServerError,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := New(newTestLogger(t), tt.checkFunc, 5*time.Minute, nil, nil, events.ScanStartedData{})
			resp := serve(t, h, "/v1/check")

			assert.Equal(t, tt.wantStatus, resp.Code)
		})
	}
}

func TestHandler_Handle_WithFilters(t *testing.T) {
	tests := []struct {
		name       string
		query      string
		wantStatus int
		wantImages []string
		wantNames  []string
	}{
		{
			name:       "with image filter",
			query:      "?image=nginx",
			wantStatus: http.StatusOK,
			wantImages: []string{"nginx"},
		},
		{
			name:       "with name filter",
			query:      "?container=my-container",
			wantStatus: http.StatusOK,
			wantNames:  []string{"my-container"},
		},
		{
			name:       "with multiple filters",
			query:      "?image=nginx&container=my-container",
			wantStatus: http.StatusOK,
			wantImages: []string{"nginx"},
			wantNames:  []string{"my-container"},
		},
		{
			name:       "with comma-separated filters",
			query:      "?container=container1,container2",
			wantStatus: http.StatusOK,
			wantNames:  []string{"container1", "container2"},
		},
		{
			name:       "with comma-separated image filter",
			query:      "?image=nginx,redis",
			wantStatus: http.StatusOK,
			wantImages: []string{"nginx", "redis"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var capturedImages, capturedNames []string

			h := New(newTestLogger(t), func(ctx context.Context, images, names []string) ([]ContainerCheck, error) {
				capturedImages = images
				capturedNames = names

				return []ContainerCheck{}, nil
			}, 5*time.Minute, nil, nil, events.ScanStartedData{})
			resp := serve(t, h, "/v1/check"+tt.query)

			assert.Equal(t, tt.wantStatus, resp.Code)

			if tt.wantImages != nil {
				assert.Equal(t, tt.wantImages, capturedImages)
			}

			if tt.wantNames != nil {
				assert.Equal(t, tt.wantNames, capturedNames)
			}
		})
	}
}

// TestHandler_Handle_TimeoutOverride verifies the deadline a check runs with
// for each form of the timeout parameter. A valid duration sets it, a longer
// one than the handler's maximum is cut to that maximum, and an invalid one
// leaves the check without a deadline of its own.
func TestHandler_Handle_TimeoutOverride(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		timeout    string
		maxTimeout time.Duration
		// want is how long the check may run, or 0 for no deadline.
		want time.Duration
	}{
		{name: "valid timeout", timeout: "2m", maxTimeout: 5 * time.Minute, want: 2 * time.Minute},
		{name: "timeout above the maximum", timeout: "5m", maxTimeout: 2 * time.Minute, want: 2 * time.Minute},
		{name: "invalid timeout", timeout: "bogus", maxTimeout: 5 * time.Minute, want: 0},
		{name: "no timeout", timeout: "", maxTimeout: 5 * time.Minute, want: 0},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				var (
					deadline    time.Time
					hasDeadline bool
				)

				h := New(newTestLogger(t), func(ctx context.Context, _, _ []string) ([]ContainerCheck, error) {
					deadline, hasDeadline = ctx.Deadline()

					return []ContainerCheck{}, nil
				}, tt.maxTimeout, nil, nil, events.ScanStartedData{})

				started := time.Now()

				_, err := h.Handle(t.Context(), &Input{Timeout: tt.timeout})
				require.NoError(t, err)

				if tt.want == 0 {
					assert.False(t, hasDeadline)

					return
				}

				require.True(t, hasDeadline)
				assert.Equal(t, tt.want, deadline.Sub(started))
			})
		})
	}
}

func TestHandler_Handle_EmitsEvents(t *testing.T) {
	scanStartedData := events.ScanStartedData{
		Cleanup:             true,
		NoRestart:           false,
		MonitorOnly:         false,
		LifecycleHooks:      true,
		RollingRestart:      false,
		LabelPrecedence:     false,
		NoPull:              false,
		RunOnce:             false,
		UseComposeDependsOn: false,
		SkipSelfUpdate:      false,
		EphemeralSelfUpdate: false,
		ReviveStopped:       false,
	}

	t.Run("success emits scan_started and scan_completed", func(t *testing.T) {
		b := events.NewBroadcaster()
		ch, _ := b.SubscribeWithDone()
		require.NotNil(t, ch)

		h := New(newTestLogger(t),
			func(_ context.Context, _, _ []string) ([]ContainerCheck, error) {
				return []ContainerCheck{
					{Name: "c1", Image: "nginx:latest", ImageID: "sha256:abc", UpdateAvailable: true},
					{Name: "c2", Image: "redis:latest", ImageID: "sha256:def", UpdateAvailable: false, Error: "registry error"},
				}, nil
			},
			5*time.Minute, nil, b, scanStartedData,
		)
		resp := serve(t, h, "/v1/check")

		assert.Equal(t, http.StatusOK, resp.Code)

		var started, completed bool

		for started == false || completed == false {
			select {
			case evt := <-ch:
				switch evt.Type {
				case "scan_started":
					started = true
					data, ok := evt.Data.(events.ScanStartedData)
					require.True(t, ok)
					assert.True(t, data.Cleanup)
				case "scan_completed":
					completed = true
					data, ok := evt.Data.(events.ScanCompletedData)
					require.True(t, ok)
					assert.Equal(t, 2, data.Scanned)
					assert.Equal(t, 0, data.Updated)
					assert.Equal(t, 1, data.Failed)
				case "scan_failed":
					t.Fatal("unexpected scan_failed event on success")
				}
			case <-time.After(2 * time.Second):
				t.Fatalf("timeout waiting for events: started=%v completed=%v", started, completed)
			}
		}
	})

	t.Run("check error emits scan_started and scan_failed", func(t *testing.T) {
		b := events.NewBroadcaster()
		ch, _ := b.SubscribeWithDone()
		require.NotNil(t, ch)

		h := New(newTestLogger(t),
			func(_ context.Context, _, _ []string) ([]ContainerCheck, error) {
				return nil, errors.New("docker api error")
			},
			5*time.Minute, nil, b, scanStartedData,
		)
		resp := serve(t, h, "/v1/check")

		assert.Equal(t, http.StatusInternalServerError, resp.Code)

		var started, failed bool

		for started == false || failed == false {
			select {
			case evt := <-ch:
				switch evt.Type {
				case "scan_started":
					started = true
				case "scan_failed":
					failed = true
					data, ok := evt.Data.(events.ScanFailedData)
					require.True(t, ok)
					assert.Equal(t, "failed to check for updates", data.Error)
				case "scan_completed":
					t.Fatal("unexpected scan_completed event on error")
				}
			case <-time.After(2 * time.Second):
				t.Fatalf("timeout waiting for events: started=%v failed=%v", started, failed)
			}
		}
	})

	t.Run("nil broadcaster emits no events", func(t *testing.T) {
		h := New(newTestLogger(t),
			func(_ context.Context, _, _ []string) ([]ContainerCheck, error) {
				return []ContainerCheck{{Name: "c1"}}, nil
			},
			5*time.Minute, nil, nil, events.ScanStartedData{},
		)
		resp := serve(t, h, "/v1/check")

		assert.Equal(t, http.StatusOK, resp.Code)
	})
}

// TestHandler_Handle_Notifications verifies that a check holds back the
// notifications its log lines would send until it ends. It then releases them
// once, also when the check fails.
func TestHandler_Handle_Notifications(t *testing.T) {
	t.Parallel()

	tests := []struct {
		err        error
		name       string
		wantStatus int
	}{
		{name: "check succeeds", wantStatus: http.StatusOK},
		{name: "check fails", err: errors.New("docker error"), wantStatus: http.StatusInternalServerError},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var released int

			notifier := mockCheck.NewMockNotifier(t)
			notifier.EXPECT().HoldNotifications().Return(func() { released++ }).Once()

			// The check runs while the notifier holds entries back.
			check := func(_ context.Context, _, _ []string) ([]ContainerCheck, error) {
				notifier.AssertNumberOfCalls(t, "HoldNotifications", 1)
				assert.Zero(t, released, "the check's entries are released after it")

				return []ContainerCheck{{Name: "c1"}}, tt.err
			}

			h := New(newTestLogger(t), check, 5*time.Minute, notifier, nil, events.ScanStartedData{})
			resp := serve(t, h, "/v1/check")

			assert.Equal(t, tt.wantStatus, resp.Code)
			assert.Equal(t, 1, released, "the check releases its entries once")
		})
	}
}
