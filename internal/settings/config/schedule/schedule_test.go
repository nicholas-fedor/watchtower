package schedule

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestNormalize verifies that Normalize removes the spaces and quotes around
// a cron expression and keeps the spaces inside it.
func TestNormalize(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		spec string
		want string
	}{
		{name: "plain", spec: "0 0 4 * * *", want: "0 0 4 * * *"},
		{name: "double quotes", spec: `"0 0 4 * * *"`, want: "0 0 4 * * *"},
		{name: "single quotes", spec: `'@every 6h'`, want: "@every 6h"},
		{name: "spaces outside the quotes", spec: `  "@daily" `, want: "@daily"},
		{name: "spaces inside the quotes", spec: `" @daily "`, want: "@daily"},
		{name: "quotes inside spaces inside quotes", spec: `' "@daily" '`, want: "@daily"},
		{name: "empty", spec: "", want: ""},
		{name: "only quotes and spaces", spec: ` "" `, want: ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			assert.Equal(t, tt.want, Normalize(tt.spec))
		})
	}
}

// TestParse verifies that Parse reads cron expressions with five or six
// fields and descriptors, quoted or not. The error for an invalid expression
// quotes it.
func TestParse(t *testing.T) {
	t.Parallel()

	// from is a Monday.
	from := time.Date(2026, time.December, 14, 12, 0, 0, 0, time.UTC)

	tests := []struct {
		name string
		spec string
		// want is the first time after from that the expression describes.
		want time.Time
	}{
		{name: "six fields start with seconds", spec: "30 0 4 * * *", want: from.Add(16*time.Hour + 30*time.Second)},
		{name: "five fields start with minutes", spec: "30 4 * * *", want: from.Add(16*time.Hour + 30*time.Minute)},
		{name: "predefined schedule", spec: "@daily", want: from.Add(12 * time.Hour)},
		{name: "interval", spec: "@every 90m", want: from.Add(90 * time.Minute)},
		{name: "quoted", spec: `"@every 90m"`, want: from.Add(90 * time.Minute)},
		{name: "time zone before the fields", spec: "TZ=UTC 30 4 * * *", want: from.Add(16*time.Hour + 30*time.Minute)},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			schedule, err := Parse(tt.spec)
			require.NoError(t, err)
			assert.Equal(t, tt.want, schedule.Next(from))
		})
	}

	invalid := []struct {
		name string
		spec string
		// wantErr is the start of the error.
		wantErr string
	}{
		{name: "empty", spec: "", wantErr: `invalid schedule "": `},
		{name: "too few fields", spec: "every day", wantErr: `invalid schedule "every day": `},
		{name: "quoted and out of range", spec: `"61 * * * *"`, wantErr: `invalid schedule "61 * * * *": `},
		{name: "time zone alone", spec: "TZ=UTC", wantErr: `invalid schedule "TZ=UTC": `},
		{name: "cron time zone alone", spec: "CRON_TZ=UTC ", wantErr: `invalid schedule "CRON_TZ=UTC": `},
		{name: "time zone and a tab", spec: "TZ=UTC\t@daily", wantErr: `invalid schedule "TZ=UTC\t@daily": `},
	}

	for _, tt := range invalid {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			_, err := Parse(tt.spec)
			require.ErrorContains(t, err, tt.wantErr)
		})
	}
}
