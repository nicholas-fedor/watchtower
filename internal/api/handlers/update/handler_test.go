package update

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/humatest"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nicholas-fedor/watchtower/internal/observability/metrics"
	"github.com/nicholas-fedor/watchtower/internal/update/schedule"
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

// newNopLogger returns a logger that discards every event, for fuzz targets.
//
// Returns:
//   - *zerolog.Logger: Logger that discards all events.
func newNopLogger() *zerolog.Logger {
	return new(zerolog.Nop())
}

// testMaxTimeout is the maximum per-request timeout the tests give handlers.
const testMaxTimeout = 5 * time.Minute

// post sends a POST request to an update handler that is mounted on a Huma
// test API.
//
// Parameters:
//   - ctx: The request's context, which is the handler's context.
//   - t: Test that receives the API's request and response logs.
//   - h: The handler to mount.
//   - target: The request's path and query.
//
// Returns:
//   - *httptest.ResponseRecorder: The handler's recorded response.
func post(ctx context.Context, t *testing.T, h *Handler, target string) *httptest.ResponseRecorder {
	t.Helper()

	_, api := humatest.New(t)
	huma.Register(api, h.Operation(api.OpenAPI().Components.Schemas), h.Handle)

	return api.PostCtx(ctx, target)
}

func TestNew(t *testing.T) {
	updateFn := func(_ context.Context, _, _ []string) *metrics.Metric {
		return &metrics.Metric{}
	}

	tests := []struct {
		name       string
		updateFn   func(ctx context.Context, images, containers []string) *metrics.Metric
		updateLock *schedule.UpdateLock
		wantPath   string
	}{
		{
			name:       "with provided lock uses it",
			updateFn:   updateFn,
			updateLock: schedule.NewUpdateLock(),
			wantPath:   "/v1/update",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := New(newTestLogger(t), tt.updateFn, tt.updateLock, testMaxTimeout)
			require.NotNil(t, h)
			assert.Equal(t, tt.wantPath, h.Path)
		})
	}
}

// TestHandler_Operation_documentsOwnErrors verifies that the operation lists
// the statuses of the handler's own responses, without the route's
// middleware. Besides 200 and 202, they are the 429, 503 and 500 that Handle
// returns as errors.
func TestHandler_Operation_documentsOwnErrors(t *testing.T) {
	t.Parallel()

	_, api := humatest.New(t)
	h := New(newTestLogger(t), nil, schedule.NewUpdateLock(), testMaxTimeout)

	huma.Register(api, h.Operation(api.OpenAPI().Components.Schemas), h.Handle)

	responses := api.OpenAPI().Paths["/v1/update"].Post.Responses

	for _, status := range []string{"200", "202", "429", "500", "503"} {
		assert.Contains(t, responses, status)
	}
}

func TestHandler_Handle_Sync(t *testing.T) {
	var called atomic.Int32

	expectedMetric := &metrics.Metric{Scanned: 5, Updated: 2, Failed: 1, Restarted: 1, Skipped: 0}

	updateFn := func(_ context.Context, _, _ []string) *metrics.Metric {
		called.Add(1)

		return expectedMetric
	}

	lock := schedule.NewUpdateLock()

	h := New(newTestLogger(t), updateFn, lock, testMaxTimeout)

	resp := post(t.Context(), t, h, "/v1/update")

	assert.Equal(t, http.StatusOK, resp.Code)
	assert.Equal(t, int32(1), called.Load())
}

func TestHandler_Handle_Async(t *testing.T) {
	var called atomic.Int32

	lock := schedule.NewUpdateLock()

	h := New(newTestLogger(t), func(_ context.Context, _, _ []string) *metrics.Metric {
		called.Add(1)

		return &metrics.Metric{}
	}, lock, testMaxTimeout)

	resp := post(t.Context(), t, h, "/v1/update?async=true")

	assert.Equal(t, http.StatusAccepted, resp.Code)

	// The async update logs its completion before it releases the lock, so the
	// test ends only after that log.
	require.Eventually(t, lock.TryLock, 2*time.Second, 10*time.Millisecond, "lock should be released after async update")
	assert.Equal(t, int32(1), called.Load())
}

func TestHandler_Handle_FullUpdateLocked(t *testing.T) {
	lock := schedule.NewUpdateLock()
	require.True(t, lock.TryLock())
	h := New(newTestLogger(t), func(_ context.Context, _, _ []string) *metrics.Metric {
		t.Error("update function should not be called when lock is held")

		return &metrics.Metric{}
	}, lock, testMaxTimeout)

	resp := post(t.Context(), t, h, "/v1/update")

	assert.Equal(t, http.StatusTooManyRequests, resp.Code)
	assert.Equal(t, "30", resp.Header().Get("Retry-After"))

	var result map[string]any

	require.NoError(t, json.NewDecoder(resp.Body).Decode(&result))
	assert.Equal(t, "another update is already running", result["detail"])
	assert.InDelta(t, http.StatusTooManyRequests, result["status"], 0)
}

func TestHandler_Handle_TargetedUpdateBlocks(t *testing.T) {
	var called atomic.Int32

	updateFn := func(_ context.Context, _, _ []string) *metrics.Metric {
		called.Add(1)

		return &metrics.Metric{Scanned: 1, Updated: 1, Failed: 0}
	}

	lock := schedule.NewUpdateLock()
	require.True(t, lock.TryLock())
	h := New(newTestLogger(t), updateFn, lock, testMaxTimeout)

	done := make(chan int, 1)

	go func() {
		done <- post(t.Context(), t, h, "/v1/update?image=myimage:latest").Code
	}()

	time.Sleep(10 * time.Millisecond)
	assert.Equal(t, int32(0), called.Load())

	lock.Unlock()

	time.Sleep(50 * time.Millisecond)

	code := <-done
	assert.Equal(t, http.StatusOK, code)
	assert.Equal(t, int32(1), called.Load())
}

func TestHandler_Handle_TargetedContainerUpdateBlocks(t *testing.T) {
	var called atomic.Int32

	updateFn := func(_ context.Context, _, _ []string) *metrics.Metric {
		called.Add(1)

		return &metrics.Metric{Scanned: 1, Updated: 1, Failed: 0}
	}

	lock := schedule.NewUpdateLock()
	require.True(t, lock.TryLock())
	h := New(newTestLogger(t), updateFn, lock, testMaxTimeout)

	done := make(chan int, 1)

	go func() {
		done <- post(t.Context(), t, h, "/v1/update?container=mycontainer").Code
	}()

	time.Sleep(10 * time.Millisecond)
	assert.Equal(t, int32(0), called.Load())

	lock.Unlock()

	time.Sleep(50 * time.Millisecond)

	code := <-done
	assert.Equal(t, http.StatusOK, code)
	assert.Equal(t, int32(1), called.Load())
}

func TestHandler_Handle_ContextCancellation(t *testing.T) {
	lock := schedule.NewUpdateLock()
	require.True(t, lock.TryLock())
	h := New(newTestLogger(t), func(_ context.Context, _, _ []string) *metrics.Metric {
		return &metrics.Metric{}
	}, lock, testMaxTimeout)

	ctx, cancel := context.WithCancel(t.Context())

	done := make(chan int, 1)

	go func() {
		done <- post(ctx, t, h, "/v1/update?image=test:latest").Code
	}()

	time.Sleep(50 * time.Millisecond)
	cancel()

	assert.Equal(t, http.StatusServiceUnavailable, <-done)
}

func TestHandler_Handle_PanicRecovery(t *testing.T) {
	lock := schedule.NewUpdateLock()

	h := New(newTestLogger(t), func(_ context.Context, _, _ []string) *metrics.Metric {
		panic("simulated panic")
	}, lock, testMaxTimeout)

	resp := post(t.Context(), t, h, "/v1/update?async=true")

	assert.Equal(t, http.StatusAccepted, resp.Code)

	// The async update logs the panic and the lock release before the lock is
	// free, so the test ends only after those logs.
	require.Eventually(t, lock.TryLock, 2*time.Second, 10*time.Millisecond, "lock was not released after panic")
}

// Test_splitFilterValues verifies that the values of a filter parameter are
// split on commas, trimmed, and stripped of empty entries, whether the
// parameter is repeated or lists several entries in one value.
func Test_splitFilterValues(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		values []string
		want   []string
	}{
		{name: "no values", values: nil, want: nil},
		{name: "single entry", values: []string{"nginx:latest"}, want: []string{"nginx:latest"}},
		{name: "comma-separated entries", values: []string{"nginx:latest,redis:7"}, want: []string{"nginx:latest", "redis:7"}},
		{name: "repeated parameter", values: []string{"nginx:latest", "redis:7"}, want: []string{"nginx:latest", "redis:7"}},
		{
			name:   "comma-separated entries and a repeated parameter",
			values: []string{"nginx:latest,redis:7", "postgres:16"},
			want:   []string{"nginx:latest", "redis:7", "postgres:16"},
		},
		{name: "empty value", values: []string{""}, want: nil},
		{name: "only commas", values: []string{",,,"}, want: nil},
		{name: "white space trimmed", values: []string{" nginx:latest "}, want: []string{"nginx:latest"}},
		{name: "entry with a registry path", values: []string{"registry.com/org/image:v1.2.3"}, want: []string{"registry.com/org/image:v1.2.3"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			assert.Equal(t, tt.want, splitFilterValues(tt.values))
		})
	}
}

func Test_executeUpdate(t *testing.T) {
	expected := &metrics.Metric{Scanned: 10, Updated: 5, Failed: 2}

	h := New(newTestLogger(t), func(_ context.Context, _, _ []string) *metrics.Metric {
		return expected
	}, schedule.NewUpdateLock(), testMaxTimeout)

	metric, duration := h.executeUpdate(t.Context(), []string{"nginx:latest"}, nil)
	assert.Equal(t, expected, metric)
	assert.GreaterOrEqual(t, duration, time.Duration(0))
}

func Test_executeUpdateAsync(t *testing.T) {
	var called atomic.Int32

	lock := schedule.NewUpdateLock()

	h := New(newTestLogger(t), func(_ context.Context, _, _ []string) *metrics.Metric {
		called.Add(1)

		return &metrics.Metric{}
	}, lock, testMaxTimeout)

	require.True(t, lock.TryLock())
	h.executeUpdateAsync(t.Context(), nil, nil)

	assert.Equal(t, int32(1), called.Load())

	assert.True(t, lock.TryLock(), "lock was not released")
}

func Test_contextForAsync(t *testing.T) {
	t.Run("without deadline uses handler context", func(t *testing.T) {
		type ctxKey struct{}

		handlerCtx := context.WithValue(context.Background(), ctxKey{}, "handler")
		h := New(newTestLogger(t), func(_ context.Context, _, _ []string) *metrics.Metric {
			return &metrics.Metric{}
		}, schedule.NewUpdateLock(), testMaxTimeout, handlerCtx)

		ctx, cancel := h.contextForAsync(context.Background())
		defer cancel()

		assert.Equal(t, handlerCtx, ctx)
		_, ok := ctx.Deadline()
		assert.False(t, ok)
	})

	t.Run("projects deadline without inheriting cancellation", func(t *testing.T) {
		handlerCtx := context.Background()
		h := New(newTestLogger(t), func(_ context.Context, _, _ []string) *metrics.Metric {
			return &metrics.Metric{}
		}, schedule.NewUpdateLock(), testMaxTimeout, handlerCtx)

		deadline := time.Now().Add(3 * time.Minute).Truncate(time.Millisecond)
		updateCtx, cancelUpdate := context.WithDeadline(context.Background(), deadline)
		cancelUpdate()

		require.ErrorIs(t, updateCtx.Err(), context.Canceled)

		ctx, cancel := h.contextForAsync(updateCtx)
		defer cancel()

		select {
		case <-ctx.Done():
			t.Fatal("async context must not be canceled when updateCtx is canceled")
		default:
		}

		gotDeadline, ok := ctx.Deadline()
		require.True(t, ok)
		assert.WithinDuration(t, deadline, gotDeadline, time.Millisecond)
	})

	t.Run("cancels when handler context is canceled", func(t *testing.T) {
		handlerCtx, handlerCancel := context.WithCancel(context.Background())
		h := New(newTestLogger(t), func(_ context.Context, _, _ []string) *metrics.Metric {
			return &metrics.Metric{}
		}, schedule.NewUpdateLock(), testMaxTimeout, handlerCtx)

		deadline := time.Now().Add(time.Minute)

		updateCtx, cancelUpdate := context.WithDeadline(context.Background(), deadline)
		defer cancelUpdate()

		ctx, cancel := h.contextForAsync(updateCtx)
		defer cancel()

		handlerCancel()

		require.Eventually(t, func() bool {
			return ctx.Err() != nil
		}, time.Second, time.Millisecond, "async context should cancel with handler context")
	})
}

func Test_executeUpdateAsync_ignoresRequestContextCancellation(t *testing.T) {
	lock := schedule.NewUpdateLock()

	handlerCtx := context.Background()
	started := make(chan context.Context, 1)
	release := make(chan struct{})

	h := New(newTestLogger(t), func(ctx context.Context, _, _ []string) *metrics.Metric {
		started <- ctx

		<-release

		return &metrics.Metric{}
	}, lock, testMaxTimeout, handlerCtx)

	deadline := time.Now().Add(2 * time.Minute)
	updateCtx, cancelUpdate := context.WithDeadline(context.Background(), deadline)
	cancelUpdate()

	require.True(t, lock.TryLock())

	done := make(chan struct{})
	go func() {
		defer close(done)

		h.executeUpdateAsync(updateCtx, nil, nil)
	}()

	var observedCtx context.Context
	select {
	case observedCtx = <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("update function was not started")
	}

	select {
	case <-observedCtx.Done():
		t.Fatal("async update must not observe a canceled context from the request")
	default:
	}

	gotDeadline, ok := observedCtx.Deadline()
	require.True(t, ok)
	assert.WithinDuration(t, deadline, gotDeadline, time.Millisecond)

	close(release)

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("executeUpdateAsync did not finish")
	}

	assert.True(t, lock.TryLock(), "lock was not released")
}

func Test_releaseLock(t *testing.T) {
	lock := schedule.NewUpdateLock()
	require.True(t, lock.TryLock())
	h := New(newTestLogger(t), func(_ context.Context, _, _ []string) *metrics.Metric {
		return &metrics.Metric{}
	}, lock, testMaxTimeout)

	h.releaseLock()

	assert.True(t, lock.TryLock(), "the lock was still held after releaseLock")
}

func TestHandler_Handle_syncJSONStructure(t *testing.T) {
	expected := &metrics.Metric{
		Scanned: 10, Updated: 3, Failed: 1, Restarted: 2, Skipped: 0, Stale: 4,
	}

	lock := schedule.NewUpdateLock()

	h := New(newTestLogger(t), func(_ context.Context, _, _ []string) *metrics.Metric {
		return expected
	}, lock, testMaxTimeout)

	resp := post(t.Context(), t, h, "/v1/update")

	var result map[string]any

	require.NoError(t, json.NewDecoder(resp.Body).Decode(&result))

	summary := result["summary"].(map[string]any)
	assert.InDelta(t, float64(10), summary["scanned"], 0.001)
	assert.InDelta(t, float64(3), summary["updated"], 0.001)
	assert.InDelta(t, float64(1), summary["failed"], 0.001)
	assert.InDelta(t, float64(2), summary["restarted"], 0.001)
	assert.InDelta(t, float64(0), summary["skipped"], 0.001)
	assert.InDelta(t, float64(4), summary["stale"], 0.001)

	timing := result["timing"].(map[string]any)
	assert.NotNil(t, timing["duration_ms"])
	assert.NotNil(t, timing["duration"])

	assert.NotEmpty(t, result["timestamp"])
	assert.Equal(t, "v1", result["api_version"])
}

func TestHandler_Handle_asyncSurvivesRequestCancellation(t *testing.T) {
	lock := schedule.NewUpdateLock()

	started := make(chan context.Context, 1)
	release := make(chan struct{})

	h := New(newTestLogger(t), func(ctx context.Context, _, _ []string) *metrics.Metric {
		started <- ctx

		<-release

		return &metrics.Metric{}
	}, lock, 5*time.Minute)

	reqCtx, cancel := context.WithCancel(t.Context())
	resp := post(reqCtx, t, h, "/v1/update?async=true")

	assert.Equal(t, http.StatusAccepted, resp.Code)

	var observedCtx context.Context
	select {
	case observedCtx = <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("update function was not started")
	}

	// Cancel the request-scoped context after the response was sent while the
	// async update is still in progress.
	cancel()
	time.Sleep(20 * time.Millisecond)

	select {
	case <-observedCtx.Done():
		t.Fatal("async update observed canceled context; it must not use the request context")
	default:
	}

	close(release)

	require.Eventually(t, lock.TryLock, 2*time.Second, 10*time.Millisecond, "lock should be released after async update")
}

func TestHandler_Handle_asyncKeepsRouteDeadline(t *testing.T) {
	lock := schedule.NewUpdateLock()

	started := make(chan context.Context, 1)
	release := make(chan struct{})

	routeTimeout := 5 * time.Minute
	h := New(newTestLogger(t), func(ctx context.Context, _, _ []string) *metrics.Metric {
		started <- ctx

		<-release

		return &metrics.Metric{}
	}, lock, routeTimeout)

	// Match production wiring: the route's timeout middleware gives the request
	// context a deadline and cancels it when the handler returns after sending
	// 202.
	before := time.Now()
	reqCtx, cancel := context.WithTimeout(t.Context(), routeTimeout)
	resp := post(reqCtx, t, h, "/v1/update?async=true")

	cancel()

	assert.Equal(t, http.StatusAccepted, resp.Code)

	var observedCtx context.Context
	select {
	case observedCtx = <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("update function was not started")
	}

	// Allow the cancellation to propagate.
	time.Sleep(20 * time.Millisecond)

	select {
	case <-observedCtx.Done():
		t.Fatal("async update must survive the cancellation of the request context after 202")
	default:
	}

	deadline, ok := observedCtx.Deadline()
	require.True(t, ok, "async update should retain the route timeout deadline")
	assert.WithinDuration(t, before.Add(routeTimeout), deadline, 5*time.Second)

	close(release)

	require.Eventually(t, lock.TryLock, 2*time.Second, 10*time.Millisecond, "lock should be released after async update")
}

func TestHandler_Handle_syncNilMetric(t *testing.T) {
	lock := schedule.NewUpdateLock()

	h := New(newTestLogger(t), func(_ context.Context, _, _ []string) *metrics.Metric {
		return nil
	}, lock, testMaxTimeout)

	resp := post(t.Context(), t, h, "/v1/update")

	assert.Equal(t, http.StatusInternalServerError, resp.Code)
}

// TestHandler_Handle_timeoutBoundsLockWait verifies that a targeted update
// stops waiting for a running update when its own timeout passes. The request
// is answered with 503, the update function never runs, and the wait leaves
// the lock with its holder.
func TestHandler_Handle_timeoutBoundsLockWait(t *testing.T) {
	t.Parallel()

	lock := schedule.NewUpdateLock()
	require.True(t, lock.TryLock())

	h := New(newTestLogger(t), func(_ context.Context, _, _ []string) *metrics.Metric {
		t.Error("the update ran without the lock")

		return &metrics.Metric{}
	}, lock, testMaxTimeout)

	resp := post(t.Context(), t, h, "/v1/update?image=nginx&timeout=20ms")

	assert.Equal(t, http.StatusServiceUnavailable, resp.Code)
	assert.False(t, lock.TryLock(), "the running update still holds the lock")

	lock.Unlock()
	assert.True(t, lock.TryLock(), "the request that gave up is no longer waiting for the lock")
}

func TestHandler_Handle_TimeoutOverride(t *testing.T) {
	t.Run("sync update respects valid timeout", func(t *testing.T) {
		lock := schedule.NewUpdateLock()

		h := New(newTestLogger(t), func(ctx context.Context, _, _ []string) *metrics.Metric {
			return &metrics.Metric{}
		}, lock, 5*time.Minute)
		resp := post(t.Context(), t, h, "/v1/update?timeout=2m")

		assert.Equal(t, http.StatusOK, resp.Code)
	})

	t.Run("zero max timeout ignores the timeout parameter", func(t *testing.T) {
		lock := schedule.NewUpdateLock()

		var hasDeadline atomic.Bool

		h := New(newTestLogger(t), func(ctx context.Context, _, _ []string) *metrics.Metric {
			_, ok := ctx.Deadline()
			hasDeadline.Store(ok)

			return &metrics.Metric{}
		}, lock, 0)
		resp := post(t.Context(), t, h, "/v1/update?timeout=2m")

		assert.Equal(t, http.StatusOK, resp.Code)
		assert.False(t, hasDeadline.Load(), "the update ran with a deadline from the timeout parameter")
	})

	t.Run("sync update clamps timeout to max", func(t *testing.T) {
		const maxTimeout = 2 * time.Minute

		lock := schedule.NewUpdateLock()

		var deadline time.Time

		h := New(newTestLogger(t), func(ctx context.Context, _, _ []string) *metrics.Metric {
			deadline, _ = ctx.Deadline()

			return &metrics.Metric{}
		}, lock, maxTimeout)

		before := time.Now()
		resp := post(t.Context(), t, h, "/v1/update?timeout=5m")

		assert.Equal(t, http.StatusOK, resp.Code)
		assert.WithinDuration(t, before.Add(maxTimeout), deadline, 5*time.Second)
	})

	t.Run("async update respects valid timeout", func(t *testing.T) {
		lock := schedule.NewUpdateLock()

		started := make(chan context.Context, 1)

		h := New(newTestLogger(t), func(ctx context.Context, _, _ []string) *metrics.Metric {
			started <- ctx

			return &metrics.Metric{}
		}, lock, 5*time.Minute)
		before := time.Now()
		resp := post(t.Context(), t, h, "/v1/update?async=true&timeout=2m")

		assert.Equal(t, http.StatusAccepted, resp.Code)

		var observedCtx context.Context
		select {
		case observedCtx = <-started:
		case <-time.After(2 * time.Second):
			t.Fatal("update function was not started")
		}

		deadline, ok := observedCtx.Deadline()
		require.True(t, ok)
		assert.WithinDuration(t, before.Add(2*time.Minute), deadline, 5*time.Second)

		require.Eventually(t, lock.TryLock, 2*time.Second, 10*time.Millisecond)
	})

	t.Run("invalid timeout is ignored", func(t *testing.T) {
		lock := schedule.NewUpdateLock()

		h := New(newTestLogger(t), func(ctx context.Context, _, _ []string) *metrics.Metric {
			return &metrics.Metric{}
		}, lock, 5*time.Minute)
		resp := post(t.Context(), t, h, "/v1/update?timeout=bogus")

		assert.Equal(t, http.StatusOK, resp.Code)
	})
}

// TestHandler_Handle_SyncScanFailed verifies that a synchronous update reports
// a failed run in its summary, and leaves the field out for a successful one.
func TestHandler_Handle_SyncScanFailed(t *testing.T) {
	tests := []struct {
		name   string
		metric *metrics.Metric
		// want is the scan_failed value, or nil when the field is absent.
		want any
	}{
		{name: "failed run", metric: &metrics.Metric{Scanned: 3, ScanFailed: true}, want: true},
		{name: "successful run", metric: &metrics.Metric{Scanned: 3, Updated: 1}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			lock := schedule.NewUpdateLock()

			h := New(newTestLogger(t), func(context.Context, []string, []string) *metrics.Metric { return tt.metric }, lock, testMaxTimeout)
			resp := post(t.Context(), t, h, "/v1/update")

			body, err := io.ReadAll(resp.Body)
			require.NoError(t, err)

			var got struct {
				Summary map[string]any `json:"summary"`
			}

			require.NoError(t, json.Unmarshal(body, &got))
			assert.Equal(t, tt.want, got.Summary["scan_failed"])
		})
	}
}

// TestHandler_Handle_syncContainers verifies that a synchronous update lists
// the containers it changed, and has no containers field when it changed none.
func TestHandler_Handle_syncContainers(t *testing.T) {
	tests := []struct {
		name   string
		metric *metrics.Metric
		// want is the decoded containers field, or nil when the field is absent.
		want any
	}{
		{
			name: "changed container",
			metric: &metrics.Metric{
				Scanned: 3,
				Updated: 1,
				Containers: []metrics.ContainerOutcome{
					{Name: "web", Image: "nginx:latest", ImageID: "aaa", LatestImageID: "bbb", State: "Updated"},
				},
			},
			want: []any{map[string]any{
				"name":            "web",
				"image":           "nginx:latest",
				"image_id":        "aaa",
				"latest_image_id": "bbb",
				"state":           "Updated",
			}},
		},
		{name: "no changed container", metric: &metrics.Metric{Scanned: 3}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			lock := schedule.NewUpdateLock()

			h := New(newTestLogger(t), func(context.Context, []string, []string) *metrics.Metric { return tt.metric }, lock, testMaxTimeout)
			resp := post(t.Context(), t, h, "/v1/update")

			body, err := io.ReadAll(resp.Body)
			require.NoError(t, err)

			var got map[string]any

			require.NoError(t, json.Unmarshal(body, &got))

			// A null field and an absent one both decode to nil.
			_, listed := got["containers"]
			assert.Equal(t, tt.want != nil, listed)
			assert.Equal(t, tt.want, got["containers"])
		})
	}
}
