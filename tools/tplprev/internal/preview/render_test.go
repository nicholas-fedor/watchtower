package preview

import (
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nicholas-fedor/tplprev/internal/notify"
	"github.com/nicholas-fedor/tplprev/internal/templates"
	"github.com/nicholas-fedor/tplprev/internal/testutil/contract"
)

func TestRenderDefaultReport(t *testing.T) {
	t.Parallel()

	result, err := Render(
		templates.Templates["default"],
		[]State{UpdatedState, FailedState, SkippedState},
		nil,
	)
	require.NoError(t, err)
	// The skipped sample is not scanned, as in Watchtower.
	assert.Contains(t, result, "2 Scanned, 1 Updated")
	assert.Contains(t, result, "1 Failed")
	assert.Contains(t, result, "datamatrix")
	assert.Contains(t, result, "updated to")
	assert.Contains(t, result, "ref v1.2.4")
	assert.Contains(t, result, "https://github.com/org/app/releases")
}

func TestRenderDefaultLegacyEntriesRoot(t *testing.T) {
	t.Parallel()

	payload := notify.Data{
		Entries: []*notify.Entry{
			{
				Message: "Found new image",
				Data: map[string]any{
					"image":  "techwave/cyberscribe:latest",
					"new_id": "abc123def456",
				},
				Level: "info",
				Time:  time.Time{},
			},
		},
	}

	result, err := Execute(templates.Templates["default-legacy"], payload, false)
	require.NoError(t, err)
	assert.Contains(t, result, "Found new image: techwave/cyberscribe:latest (abc123def456)")
}

func TestRenderDefaultLegacyDiskSpaceMessages(t *testing.T) {
	t.Parallel()

	payload := notify.Data{
		Entries: []*notify.Entry{
			{
				Message: "Docker image usage exceeds configured maximum",
				Data: map[string]any{
					"usage":       int64(32000000000),
					"max":         int64(40000000000),
					"warn":        int64(32000000000),
					"reclaimable": int64(4000000000),
					"image_count": int64(12),
				},
				Level: "error",
			},
			{
				Message: "Failed to query Docker image disk usage",
				Data:    map[string]any{"error": "daemon disk usage unavailable"},
				Level:   "error",
			},
		},
	}

	result, err := Execute(templates.Templates["default-legacy"], payload, false)
	require.NoError(t, err)
	assert.Contains(
		t,
		result,
		"Docker image usage exceeds configured maximum: 32 GB of 40 GB used (4 GB reclaimable, 12 images)",
	)
	assert.Contains(t, result, "Failed to query Docker image disk usage: daemon disk usage unavailable")
	assert.NotContains(t, result, " | ")
}

func TestRenderJSONIncludesReport(t *testing.T) {
	t.Parallel()

	result, err := Render(
		templates.Templates["json.v1"],
		[]State{UpdatedState},
		[]LogLevel{InfoLevel},
	)
	require.NoError(t, err)

	var decoded map[string]any
	require.NoError(t, json.Unmarshal([]byte(result), &decoded))
	require.Contains(t, decoded, "report")

	report, ok := decoded["report"].(map[string]any)
	require.True(t, ok)
	assert.NotEmpty(t, report["updated"])
	assert.Equal(t, "Title", decoded["title"])
	assert.Equal(t, "Host", decoded["host"])
}

// TestRenderReportFocus verifies that a template written for split
// notifications can read the report's focus in the preview. The preview
// renders a whole session's report, which has no focus.
func TestRenderReportFocus(t *testing.T) {
	t.Parallel()

	result, err := Render(
		`{{ with .Report.Focus }}{{ .Name }}{{ else }}whole session{{ end }}`,
		[]State{UpdatedState},
		nil,
	)
	require.NoError(t, err)
	assert.Equal(t, "whole session", result)
}

func TestRenderLegacyModeOmitsReportRoot(t *testing.T) {
	t.Parallel()

	result, err := Render(
		templates.Templates["json.v1"],
		nil,
		[]LogLevel{InfoLevel},
	)
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(strings.TrimSpace(result), "["))
	assert.NotContains(t, result, `"report"`)
}

func TestRenderDeterministic(t *testing.T) {
	t.Parallel()

	input := templates.Templates["json.v1"]
	states := []State{UpdatedState}
	levels := []LogLevel{InfoLevel}

	first, err := Render(input, states, levels)
	require.NoError(t, err)

	second, err := Render(input, states, levels)
	require.NoError(t, err)

	assert.Equal(t, first, second)
}

func TestRenderDefaultTemplateWithoutReport(t *testing.T) {
	t.Parallel()

	result, err := Render(
		templates.Templates["default"],
		nil,
		[]LogLevel{InfoLevel},
	)
	require.NoError(t, err)
	assert.NotContains(t, result, "can't evaluate field Report")
	assert.NotEmpty(t, result)
}

func TestRenderPreviewDefaultTemplateWithoutReport(t *testing.T) {
	t.Parallel()

	const previewDefault = `{{- if .Report -}}
 {{- with .Report -}}
   {{len .Scanned}} Scanned
 {{- end -}}
{{- else -}}
 {{range .Entries -}}{{.Message}}{{"\n"}}{{- end -}}
{{- end -}}`

	result, err := Render(previewDefault, nil, []LogLevel{InfoLevel})
	require.NoError(t, err)
	assert.NotContains(t, result, "can't evaluate field Report")
	assert.NotEmpty(t, result)
}

func TestRenderParseError(t *testing.T) {
	t.Parallel()

	_, err := Render("{{ .Report", nil, nil)
	require.Error(t, err)
}

// TestRender_porcelainWithoutReport verifies that the porcelain templates
// render nothing without a session report. Watchtower sends no message for
// an empty render. The templates run in report mode against data whose
// Report is nil, as porcelain turns report mode on.
func TestRender_porcelainWithoutReport(t *testing.T) {
	t.Parallel()

	for _, name := range []string{"porcelain.json", "porcelain.v1.summary-no-log"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			result, err := Execute(templates.Templates[name], notify.Data{}, true)
			require.NoError(t, err)
			assert.Empty(t, result)
		})
	}
}

// TestRender_porcelainKeysMatchWatchtower verifies that porcelain JSON has the
// same container keys in the preview as in Watchtower. The task tplprev:gen
// generates the expected list from Watchtower's porcelain JSON. The updated
// sample has the image and Git details, while the failed sample has the error
// and the rate limit details.
func TestRender_porcelainKeysMatchWatchtower(t *testing.T) {
	t.Parallel()

	generator := New()
	generator.AddFromState(UpdatedState)
	generator.AddFromState(FailedState)

	result, err := Execute(templates.Templates["porcelain.json"], generator.NotificationData(), true)
	require.NoError(t, err)

	var decoded struct {
		Containers []map[string]any `json:"containers"`
	}

	require.NoError(t, json.Unmarshal([]byte(result), &decoded))
	require.Len(t, decoded.Containers, 2)

	keys := map[string]any{}
	for _, container := range decoded.Containers {
		maps.Copy(keys, container)
	}

	assert.Equal(t, contract.Lines(t, "testdata/porcelain-json-keys.txt"), slices.Sorted(maps.Keys(keys)))

	// Each key has the value of the updated sample's matching detail.
	for key, value := range map[string]string{
		"git_repo":              "https://github.com/org/app.git",
		"git_ref":               "v1.2.4",
		"changelog":             "https://github.com/org/app/releases/tag/v1.2.4",
		"oci_source":            "https://github.com/org/app",
		"image_url":             "https://github.com/org/app/pkgs/container/app",
		"documentation":         "https://github.com/org/app#readme",
		"current_image_version": "1.2.3",
		"latest_image_version":  "1.2.4",
		"current_revision":      "1111111111",
		"latest_revision":       "2222222222",
	} {
		assert.Equal(t, value, keys[key], "key %q", key)
	}
}

// TestRender_porcelainRateLimit verifies that porcelain JSON has the rate limit
// keys for the throttled container and for no other.
func TestRender_porcelainRateLimit(t *testing.T) {
	t.Parallel()

	generator := New()
	generator.AddFromState(FailedState)
	generator.AddFromState(FailedState)

	result, err := Execute(templates.Templates["porcelain.json"], generator.NotificationData(), true)
	require.NoError(t, err)

	var decoded struct {
		Containers []map[string]any `json:"containers"`
	}

	require.NoError(t, json.Unmarshal([]byte(result), &decoded))
	require.Len(t, decoded.Containers, 2)

	throttled := 0

	for _, container := range decoded.Containers {
		message, ok := container["error"].(string)
		require.True(t, ok)

		if strings.Contains(message, "registry rate limited") {
			throttled++

			assert.InDelta(t, 16, container["rate_limit_attempts"], 0)
			assert.Equal(t, "2m41s", container["rate_limit_elapsed"])

			continue
		}

		assert.NotContains(t, container, "rate_limit_attempts")
		assert.NotContains(t, container, "rate_limit_elapsed")
	}

	assert.Equal(t, 1, throttled)
}
