package format

import (
	"strings"
	"testing"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestLevelString_WarnMapsToWarning ensures WarnLevel renders as the legacy
// template string "warning" so custom templates comparing .Level stay compatible.
func TestLevelString_WarnMapsToWarning(t *testing.T) {
	t.Parallel()

	require.Equal(t, "warning", LevelString(zerolog.WarnLevel))
	require.Equal(t, "info", LevelString(zerolog.InfoLevel))
	require.Equal(t, "error", LevelString(zerolog.ErrorLevel))

	// Non-legacy template path: compare .Level with the legacy "warning" string.
	const tpl = `{{ range .Entries }}{{ if eq .Level "warning" }}hit{{ end }}{{ end }}`

	data := Data{
		Entries: []*Entry{
			{Level: LevelString(zerolog.WarnLevel), Message: "caution"},
		},
	}
	require.Equal(t, "hit", getTemplatedResult(t, tpl, false, data))
}

// TestTemplate_Render_longText verifies that a registry error carrying a long
// HTML page reaches a notification shortened, with the start that names the
// failure and the end of the page.
func TestTemplate_Render_longText(t *testing.T) {
	t.Parallel()

	page := "toomanyrequests: <html>" + strings.Repeat("<p>padding</p>", 400) + "</html>"

	data := Data{
		Entries: []*Entry{{
			Message: "Could not check container for updates",
			Data:    map[string]any{"error": page},
			Level:   LevelString(zerolog.WarnLevel),
		}},
	}

	output := getTemplatedResult(t, `{{range .Entries}}{{index .Data "error"}}{{end}}`, false, data)

	assert.Equal(t, page[:511]+"\u2026"+page[len(page)-512:], output)
}
