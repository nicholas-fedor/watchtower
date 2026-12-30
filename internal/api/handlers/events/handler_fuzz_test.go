package events

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

// FuzzIsSameOrigin verifies that isSameOrigin never panics and that it accepts
// the request's host with and without a scheme. The seeds include origins that
// are hard to parse, such as one with control characters.
func FuzzIsSameOrigin(f *testing.F) {
	f.Add("https://example.com", "example.com:8080")
	f.Add("https://evil.com", "example.com:8080")
	f.Add("example.com:8080", "example.com:8080")
	f.Add("http://example.com:8080", "example.com:8080")
	f.Add("https://user:pass@example.com", "example.com")
	f.Add("https://example.com\x00/path", "example.com")
	f.Add("https://example.com\n", "example.com")
	f.Add("https://evil.com%00.example.com", "example.com")
	f.Add("javascript:alert(1)", "example.com")
	f.Add("file:///etc/passwd", "example.com")
	f.Add(strings.Repeat("a", 10000), "example.com")
	f.Add("http://[::1]:8080", "[::1]:8080")
	f.Add("https://example.com:443", "example.com")
	f.Add("\xef\xbb\xbfhttps://example.com", "example.com")

	f.Fuzz(func(t *testing.T, origin, host string) {
		result := isSameOrigin(origin, host)

		if origin == host ||
			origin == "http://"+host ||
			origin == "https://"+host {
			assert.True(t, result, "the request's host should be the same origin")
		}
	})
}
