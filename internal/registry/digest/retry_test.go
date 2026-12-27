package digest

import (
	"net/http"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nicholas-fedor/watchtower/internal/registry/auth"
	"github.com/nicholas-fedor/watchtower/internal/registry/ratelimit"
	registryConfig "github.com/nicholas-fedor/watchtower/internal/settings/config/registry"
	"github.com/nicholas-fedor/watchtower/internal/testutil/httpstub"
	"github.com/nicholas-fedor/watchtower/internal/testutil/logcapture"
)

// TestDigestRetryWarning checks that a long registry wait produces one
// warning with the container and image that triggered the digest check.
func TestDigestRetryWarning(t *testing.T) {
	t.Parallel()

	server := httpstub.New(t)
	server.AppendHandlers(
		anonymousRegistryHandler(t),
		manifestHandler(t, http.MethodHead, "/v2/example/worker/manifests/latest",
			http.StatusTooManyRequests, http.Header{"Retry-After": {"7200"}}),
	)

	c := newRegistryContainer(server.Addr() + "/example/worker:latest")
	session := auth.NewSession(registryConfig.Registry{}, ratelimit.NewWithBackoffWindow(time.Minute))
	log, logs := logcapture.NewJSON(zerolog.WarnLevel)
	_, _, err := CompareDigestWithRemote(log, t.Context(), c, "", session, server.URL())
	require.ErrorIs(t, err, ratelimit.ErrRateLimited)

	events := logcapture.Entries[logcapture.Entry](t, logs.String())
	require.Len(t, events, 1)
	assert.Equal(t, "Registry rate limited. Stopping retries", events[0]["message"])
	assert.Equal(t, c.Name(), events[0]["container"])
	assert.Equal(t, c.ImageName(), events[0]["image"])
}
