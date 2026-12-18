package update

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nicholas-fedor/watchtower/internal/observability/metrics"
	"github.com/nicholas-fedor/watchtower/internal/update/schedule"
)

// FuzzSplitFilterValues checks the entries that splitFilterValues returns for
// the values of a filter parameter.
//
// Every entry is non-empty, trimmed and free of commas. The entries of two
// values are those of the first followed by those of the second.
//
// The seed corpus covers single and comma-separated values, empty entries,
// surrounding white space and a long run of entries.
func FuzzSplitFilterValues(f *testing.F) {
	f.Add("nginx:latest,redis:7,postgres:16", "")
	f.Add("nginx:latest", "redis:7")
	f.Add("", "")
	f.Add(",,,", " padded ")
	f.Add("web,,api", ",web,")
	f.Add("registry.com/org/image:v1.2.3", "image with spaces")
	f.Add(strings.Repeat("a,", 50), strings.Repeat("x", 1000))

	f.Fuzz(func(t *testing.T, first, second string) {
		got := splitFilterValues([]string{first, second})

		for _, entry := range got {
			assert.NotEmpty(t, entry)
			assert.Equal(t, strings.TrimSpace(entry), entry)
			assert.NotContains(t, entry, ",")
		}

		want := append(splitFilterValues([]string{first}), splitFilterValues([]string{second})...)
		assert.Equal(t, want, got)
	})
}

// FuzzHandlerNew fuzzes the Handler constructor to ensure it never panics,
// with or without an update lock.
func FuzzHandlerNew(f *testing.F) {
	f.Add(true)
	f.Add(false)

	f.Fuzz(func(t *testing.T, withLock bool) {
		var lock *schedule.UpdateLock
		if withLock {
			lock = schedule.NewUpdateLock()
		}

		h := New(newNopLogger(), func(_ context.Context, _, _ []string) *metrics.Metric {
			return &metrics.Metric{}
		}, lock, testMaxTimeout)

		require.NotNil(t, h)
		assert.Equal(t, "/v1/update", h.Path)
	})
}
