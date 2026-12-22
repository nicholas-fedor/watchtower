package routes

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nicholas-fedor/watchtower/internal/container"
	"github.com/nicholas-fedor/watchtower/internal/container/filters"
	"github.com/nicholas-fedor/watchtower/internal/observability/logging"
	"github.com/nicholas-fedor/watchtower/internal/observability/metrics"
	"github.com/nicholas-fedor/watchtower/internal/testutil/containerfixture"
	"github.com/nicholas-fedor/watchtower/internal/testutil/modelfixture"
	updateParams "github.com/nicholas-fedor/watchtower/internal/update/params"
	"github.com/nicholas-fedor/watchtower/internal/update/schedule"
)

func TestRegisterUpdateRoute(t *testing.T) {
	app := testApp()
	auth := testAuthMiddleware()

	opts := Options{
		EnableUpdateAPI: true,
		UpdateLock:      schedule.NewUpdateLock(),
		UnblockHTTPAPI:  true,
		RunUpdatesWithNotifications: func(_ context.Context, _ filters.Filter, _ updateParams.Params) *metrics.Metric {
			return &metrics.Metric{}
		},
		FilterByImage:  func(_ []string, f filters.Filter) filters.Filter { return f },
		DefaultMetrics: func() *metrics.Metrics { return testMetrics },
	}

	registerUpdateRoute(context.Background(), newAPI(app), auth, opts)

	routes := app.GetRoutes()
	found := false

	for _, r := range routes {
		if r.Path == "/v1/update" && r.Method == http.MethodPost {
			found = true

			break
		}
	}

	assert.True(t, found, "POST /v1/update should be registered")
}

func TestRegisterUpdateRoute_BuildsFullUpdateParams(t *testing.T) {
	app := testApp()
	auth := testAuthMiddleware()

	var got updateParams.Params

	opts := Options{
		EnableUpdateAPI: true,
		UnblockHTTPAPI:  true,
		BaseParams: updateParams.Params{
			Cleanup:             true,
			ReviveStopped:       true,
			UseComposeDependsOn: true,
			NoPull:              true,
			NoRestart:           true,
			LifecycleHooks:      true,
			RollingRestart:      true,
			LabelPrecedence:     true,
			SkipSelfUpdate:      true,
		},
		Filter: func(_ filters.FilterableContainer) bool { return true },
		RunUpdatesWithNotifications: func(_ context.Context, _ filters.Filter, params updateParams.Params) *metrics.Metric {
			got = params

			return &metrics.Metric{}
		},
		FilterByImage:  func(_ []string, f filters.Filter) filters.Filter { return f },
		DefaultMetrics: func() *metrics.Metrics { return testMetrics },
		UpdateLock:     schedule.NewUpdateLock(),
	}

	registerUpdateRoute(context.Background(), newAPI(app), auth, opts)

	// Invoke the update pipeline the same way the handler does (via the
	// registered RunUpdatesWithNotifications closure setup).
	params := BuildUpdateParams(opts)
	opts.RunUpdatesWithNotifications(context.Background(), opts.Filter, params)

	assert.True(t, got.ReviveStopped)
	assert.True(t, got.UseComposeDependsOn)
	assert.True(t, got.Cleanup)
	assert.True(t, got.NoPull)
	assert.True(t, got.NoRestart)
	assert.True(t, got.LifecycleHooks)
	assert.True(t, got.RollingRestart)
	assert.True(t, got.LabelPrecedence)
	assert.True(t, got.SkipSelfUpdate)
	assert.False(t, got.RunOnce)
}

func TestRegisterUpdateRoute_NilWriteStartupMessage(t *testing.T) {
	app := testApp()
	auth := testAuthMiddleware()

	opts := Options{
		EnableUpdateAPI: true,
		UpdateLock:      schedule.NewUpdateLock(),
		UnblockHTTPAPI:  false,
		RunUpdatesWithNotifications: func(_ context.Context, _ filters.Filter, _ updateParams.Params) *metrics.Metric {
			return &metrics.Metric{}
		},
		FilterByImage:       func(_ []string, f filters.Filter) filters.Filter { return f },
		DefaultMetrics:      func() *metrics.Metrics { return testMetrics },
		WriteStartupMessage: nil,
	}

	assert.NotPanics(t, func() {
		registerUpdateRoute(context.Background(), newAPI(app), auth, opts)
	})
}

// TestRegisterUpdateRoute_DoesNotWriteStartupMessage verifies that registering
// the update route does not write the startup message, which the server
// writes once its socket is bound.
func TestRegisterUpdateRoute_DoesNotWriteStartupMessage(t *testing.T) {
	app := testApp()
	auth := testAuthMiddleware()

	called := false
	opts := Options{
		EnableUpdateAPI: true,
		UpdateLock:      schedule.NewUpdateLock(),
		UnblockHTTPAPI:  false,
		RunUpdatesWithNotifications: func(_ context.Context, _ filters.Filter, _ updateParams.Params) *metrics.Metric {
			return &metrics.Metric{}
		},
		FilterByImage:  func(_ []string, f filters.Filter) filters.Filter { return f },
		DefaultMetrics: func() *metrics.Metrics { return testMetrics },
		WriteStartupMessage: func(context.Context, logging.StartupParams) {
			called = true
		},
	}

	registerUpdateRoute(context.Background(), newAPI(app), auth, opts)
	assert.False(t, called)
}

// TestRegisterUpdateRoute_targetsRequestedContainers verifies that a request
// for some containers makes them the targets of the session. The session's
// filter still selects every monitored container, so one that depends on a
// requested container can restart with it. A full update leaves the targets
// unset and so checks every monitored container.
func TestRegisterUpdateRoute_targetsRequestedContainers(t *testing.T) {
	t.Parallel()

	newContainer := func(name, image string) *container.Container {
		return modelfixture.Container(
			containerfixture.WithName("/"+name),
			containerfixture.WithID(name+"-id"),
			containerfixture.WithImageName(image),
		)
	}

	containers := []*container.Container{
		newContainer("db", "postgres:18"),
		newContainer("replica", "postgres:18"),
		newContainer("app", "org/app:latest"),
	}
	unmonitored := newContainer("unmonitored", "postgres:18")

	tests := []struct {
		name        string
		query       string
		wantTargets []string
	}{
		{name: "container name", query: "?container=db", wantTargets: []string{"db"}},
		{name: "image", query: "?image=postgres", wantTargets: []string{"db", "replica"}},
		{name: "image and container name", query: "?image=postgres&container=replica,app", wantTargets: []string{"replica"}},
		{name: "no match", query: "?container=missing", wantTargets: nil},
		{name: "full update", query: "", wantTargets: []string{"db", "replica", "app"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var (
				session updateParams.Params
				filter  filters.Filter
			)

			app := testApp()
			registerUpdateRoute(t.Context(), newAPI(app), testAuthMiddleware(), Options{
				EnableUpdateAPI: true,
				UnblockHTTPAPI:  true,
				Filter:          func(c filters.FilterableContainer) bool { return c.Name() != "unmonitored" },
				RunUpdatesWithNotifications: func(_ context.Context, f filters.Filter, params updateParams.Params) *metrics.Metric {
					filter, session = f, params

					return &metrics.Metric{}
				},
				FilterByImage: func(images []string, base filters.Filter) filters.Filter {
					return filters.FilterByImage(nil, images, base)
				},
				DefaultMetrics: func() *metrics.Metrics { return testMetrics },
				UpdateLock:     schedule.NewUpdateLock(),
			})

			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/update"+tt.query, nil)
			req.Header.Set("Authorization", "Bearer test")

			resp, err := app.Test(req)
			require.NoError(t, err)

			defer resp.Body.Close()

			require.Equal(t, http.StatusOK, resp.StatusCode)

			var targets []string

			for _, c := range containers {
				assert.True(t, filter(c), "%s is monitored", c.Name())

				if session.Targets(c) {
					targets = append(targets, c.Name())
				}
			}

			assert.False(t, filter(unmonitored), "the session keeps its own filter")
			assert.Equal(t, tt.wantTargets, targets)
			assert.Equal(t, tt.query == "", session.Target == nil, "only a full update has no targets")
		})
	}
}

// TestRegisterUpdateRoute_TimeoutIsServiceUnavailable verifies that an update
// that outlasts the update timeout gets 503 Service Unavailable, as the API
// documents.
func TestRegisterUpdateRoute_TimeoutIsServiceUnavailable(t *testing.T) {
	app := testApp()
	auth := testAuthMiddleware()

	lock := schedule.NewUpdateLock()

	// The update runs until the test ends, so only the timeout can answer.
	release := make(chan struct{})

	t.Cleanup(func() { close(release) })

	opts := Options{
		EnableUpdateAPI: true,
		UnblockHTTPAPI:  true,
		UpdateTimeout:   20 * time.Millisecond,
		RunUpdatesWithNotifications: func(context.Context, filters.Filter, updateParams.Params) *metrics.Metric {
			<-release

			return &metrics.Metric{}
		},
		FilterByImage:  func(_ []string, f filters.Filter) filters.Filter { return f },
		DefaultMetrics: func() *metrics.Metrics { return testMetrics },
		UpdateLock:     lock,
	}

	registerUpdateRoute(t.Context(), newAPI(app), auth, opts)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/update", nil)
	req.Header.Set("Authorization", "Bearer test")

	resp, err := app.Test(req)
	require.NoError(t, err)

	defer resp.Body.Close()

	assert.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)
}
