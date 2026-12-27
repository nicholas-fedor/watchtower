package update

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nicholas-fedor/watchtower/internal/container"
	"github.com/nicholas-fedor/watchtower/internal/container/filters"
	"github.com/nicholas-fedor/watchtower/internal/observability/logging"
	"github.com/nicholas-fedor/watchtower/internal/registry/auth"
	"github.com/nicholas-fedor/watchtower/internal/registry/ratelimit"
	updateConfig "github.com/nicholas-fedor/watchtower/internal/settings/config/update"
	"github.com/nicholas-fedor/watchtower/internal/testutil/logcapture"
	mockUpdate "github.com/nicholas-fedor/watchtower/internal/update/mocks"
	updateParams "github.com/nicholas-fedor/watchtower/internal/update/params"
)

// retryClient uses the scan's limiter for all three images. The other pulls
// start after worker has exhausted its own window on the same registry.
type retryClient struct {
	*mockUpdate.FakeClient
	log    *zerolog.Logger
	failed chan struct{}
}

func (c *retryClient) IsContainerStale(
	ctx context.Context,
	target *container.Container,
	policy updateConfig.Policy,
	session *auth.Session,
) (bool, container.ImageID, string, error) {
	name := target.Name()
	if name == "worker" {
		defer close(c.failed)
	} else {
		<-c.failed
	}

	after := map[string]string{"worker": "1.25426ms", "frontend": "50.127µs", "backend": "228.404µs"}
	attempts := 0

	scoped := c.log.With().Str("container", name).Str("image", target.ImageName()).Logger()

	err := session.Limiter.Do(ctx, &scoped, "ghcr.io", func() error {
		attempts++
		if name != "worker" && attempts > 1 {
			return nil
		}

		return ratelimit.FromError(errors.New("toomanyrequests: retry-after: " + after[name] + ", allowed: 44000/minute"))
	})
	if err != nil {
		return false, "", "", fmt.Errorf("failed to pull image: %s: %w", target.ImageName(), err)
	}

	return c.FakeClient.IsContainerStale(ctx, target, policy, session)
}

// TestUpdateContinuesAfterRateLimit checks that a failed pull leaves the
// running container alone and both other images can retry and update.
func TestUpdateContinuesAfterRateLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const image = "ghcr.io/example/worker:latest"

		log, logs := logcapture.NewJSON(zerolog.InfoLevel)
		client := &retryClient{
			log: log,
			FakeClient: &mockUpdate.FakeClient{
				TestData: &mockUpdate.TestData{
					Containers: []*container.Container{
						mockUpdate.CreateMockContainer("worker", "/worker", image, time.Now()),
						mockUpdate.CreateMockContainer("frontend", "/frontend", "ghcr.io/example/frontend:latest", time.Now()),
						mockUpdate.CreateMockContainer("backend", "/backend", "ghcr.io/example/backend:latest", time.Now()),
						mockUpdate.CreateMockContainer("excluded", "/excluded", "ghcr.io/example/excluded:latest", time.Now()),
					},
				},
				Stopped: make(map[string]bool),
			},
			failed: make(chan struct{}),
		}

		config := updateParams.Params{
			Filter: func(c filters.FilterableContainer) bool { return c.Name() != "excluded" },
		}
		// The first wait fits. A second would take at least 250 ms in total.
		limiter := ratelimit.NewWithBackoffWindow(200 * time.Millisecond)
		report, _, err := update(log, t.Context(), client, config, limiter)
		require.NoError(t, err)
		require.Len(t, report.Failed(), 1)
		assert.Equal(t, "worker", report.Failed()[0].Name())
		assert.False(t, client.Stopped["worker"])
		assert.False(t, client.Stopped["excluded"])
		require.Len(t, report.Updated(), 2)
		assert.ElementsMatch(t, []string{"frontend", "backend"}, []string{report.Updated()[0].Name(), report.Updated()[1].Name()})

		failure := report.Failed()[0].Error()
		assert.Contains(t, failure, "HTTP 429")
		assert.Contains(t, failure, "retry-after 1.25426ms allowed 44000 per 1m0s")
		assert.Contains(t, failure, "1 retry in")
		assert.Contains(t, failure, "backoff window 200ms")
		assert.Contains(t, failure, "check the registry quota")

		var warnings, exhausted, recovered []logcapture.Entry

		for _, event := range logcapture.Entries[logcapture.Entry](t, logs.String()) {
			switch event["message"] {
			case logging.RateLimitRetriesExhausted:
				warnings = append(warnings, event)
			case "Registry retry window exhausted":
				exhausted = append(exhausted, event)
			case logging.RegistryBackoffRecovered:
				recovered = append(recovered, event)
			}
		}

		require.Len(t, exhausted, 1)
		assert.Equal(t, "worker", exhausted[0]["container"])
		assert.Equal(t, "delay_exceeds_window", exhausted[0]["stop_reason"])
		assert.Equal(t, "no", exhausted[0]["notify"])
		require.Len(t, recovered, 2)
		assert.ElementsMatch(t, []any{"frontend", "backend"}, []any{recovered[0]["container"], recovered[1]["container"]})

		require.Len(t, warnings, 1)
		warning := warnings[0]
		assert.Equal(t, "warn", warning["level"])
		assert.Equal(t, "worker", warning["container"])
		assert.Equal(t, image, warning["image"])
		assert.Equal(t, failure, warning["error"])
		assert.Contains(t, failure, "retry window exhausted")
		assert.NotContains(t, warning, "notify")
		assert.InDelta(t, 1, warning["retries"], 0)
		assert.Equal(t, "200ms", warning["backoff_window"])
		assert.InDelta(t, 1.25426, warning["retry_after"], 0.000001)
		assert.InDelta(t, 44000, warning["allowed"], 0)
		assert.Equal(t, "1m0s", warning["allowed_window"])
	})
}
