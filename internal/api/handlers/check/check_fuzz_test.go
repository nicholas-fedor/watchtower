package check

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

// FuzzSplitFilterValues checks the entries that splitFilterValues returns for
// the values of a filter parameter.
//
// Every entry is non-empty, trimmed and free of commas. The
// entries of two values are those of the first followed by those of the
// second.
//
// The seed corpus covers single and comma-separated values, empty entries,
// surrounding white space and a long run of entries.
func FuzzSplitFilterValues(f *testing.F) {
	f.Add("nginx,redis,mysql", "")
	f.Add("nginx", "redis")
	f.Add("", "")
	f.Add("nginx redis", " padded ")
	f.Add("nginx,,redis", ",nginx,")
	f.Add("nginx:latest,redis:7", "mysql:8.0,postgres:15")
	f.Add(strings.Repeat("a,", 100), "b")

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
