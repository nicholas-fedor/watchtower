package preview

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nicholas-fedor/tplprev/internal/report"
)

func TestDataForMessageKnownFields(t *testing.T) {
	t.Parallel()

	generator := New()

	got := generator.dataForMessage("Found new image", "web", "org/web:latest")
	require.NotNil(t, got)
	assert.Equal(t, "org/web:latest", got["image"])
	assert.NotEmpty(t, got["new_id"])

	got = generator.dataForMessage("Watchtower v1.11.7 using Docker API v1.51", "web", "org/web:latest")
	assert.Nil(t, got)

	got = generator.dataForMessage(
		"Docker image usage exceeds configured maximum",
		"web",
		"org/web:latest",
	)
	require.NotNil(t, got)
	assert.Equal(t, previewDiskMax, got["usage"])
	assert.Equal(t, previewDiskMax, got["max"])
	assert.Equal(t, previewDiskWarn, got["warn"])
	assert.Equal(t, previewDiskReclaimable, got["reclaimable"])
	assert.Equal(t, previewDiskImageCount, got["image_count"])

	got = generator.dataForMessage(
		"Docker image usage exceeds configured warning threshold",
		"web",
		"org/web:latest",
	)
	require.NotNil(t, got)
	assert.Equal(t, previewDiskUsage, got["usage"])
	assert.Equal(t, previewDiskMax, got["max"])
	assert.Equal(t, previewDiskWarn, got["warn"])

	got = generator.dataForMessage("Failed to query Docker image disk usage", "web", "org/web:latest")
	require.NotNil(t, got)
	assert.Equal(t, "daemon disk usage unavailable", got["error"])

	got = generator.dataForMessage("Docker image usage budget enabled", "web", "org/web:latest")
	require.NotNil(t, got)
	assert.Equal(t, previewDiskMax, got["disk_space_max"])
	assert.Equal(t, previewDiskWarn, got["disk_space_warn"])
}

// TestAddFromStateLatestImage verifies which samples have a newer image than the
// one they run. The first failed sample stands for a check that hit a rate
// limit, and the skipped samples stand for skipped checks, so their latest image
// is the one they run.
func TestAddFromStateLatestImage(t *testing.T) {
	t.Parallel()

	tests := []struct {
		// state is the state of both samples.
		state State
		// list returns the report's containers in that state.
		list func(report.Report) []report.ContainerReport
		// newer tells for each sample whether it has a newer image.
		newer [2]bool
	}{
		{state: UpdatedState, list: report.Report.Updated, newer: [2]bool{true, true}},
		{state: FailedState, list: report.Report.Failed, newer: [2]bool{false, true}},
		{state: SkippedState, list: report.Report.Skipped, newer: [2]bool{false, false}},
		{state: RestartedState, list: report.Report.Restarted, newer: [2]bool{false, false}},
		{state: StaleState, list: report.Report.Stale, newer: [2]bool{true, true}},
		{state: FreshState, list: report.Report.Fresh, newer: [2]bool{false, false}},
	}

	for _, tt := range tests {
		t.Run(string(tt.state), func(t *testing.T) {
			t.Parallel()

			generator := New()
			generator.AddFromState(tt.state)
			generator.AddFromState(tt.state)

			samples := tt.list(generator.NotificationData().Report)
			require.Len(t, samples, 2)

			for i, sample := range samples {
				assert.Equal(t, tt.newer[i], sample.CurrentImageID() != sample.LatestImageID(), "sample %d", i)
			}
		})
	}
}

// TestAddFromStateCooldown verifies that the first skipped container waits out
// an image cooldown and has cooldown fields. Later skipped containers have none.
func TestAddFromStateCooldown(t *testing.T) {
	t.Parallel()

	generator := New()
	generator.AddFromState(SkippedState)
	generator.AddFromState(SkippedState)

	skipped := generator.NotificationData().Report.Skipped()
	require.Len(t, skipped, 2)

	held := skipped[0]
	assert.Equal(t, "image is within cooldown period", held.Error())
	assert.Equal(t, "18 hours", held.CooldownAge())
	assert.Equal(t, "1 day", held.CooldownDelay())
	assert.Equal(t, "6 hours", held.CooldownRemaining())
	assert.Equal(t, previewStartTime.Add(6*time.Hour), held.CooldownEligibleAt())

	other := skipped[1]
	assert.NotEqual(t, "image is within cooldown period", other.Error())
	assert.Empty(t, other.CooldownDelay())
	assert.Empty(t, other.CooldownAge())
	assert.Empty(t, other.CooldownRemaining())
	assert.True(t, other.CooldownEligibleAt().IsZero())
}

// TestAddFromStateRateLimit verifies that the first failed container has rate limit
// fields that match its error. Later failed containers have none.
func TestAddFromStateRateLimit(t *testing.T) {
	t.Parallel()

	generator := New()
	generator.AddFromState(FailedState)
	generator.AddFromState(FailedState)

	failed := generator.NotificationData().Report.Failed()
	require.Len(t, failed, 2)

	limited := failed[0]
	assert.Contains(t, limited.Error(), "gave up after 16 attempts in 2m41s")
	assert.Equal(t, 16, limited.RateLimitAttempts())
	assert.Equal(t, 161*time.Second, limited.RateLimitElapsed())

	other := failed[1]
	assert.Contains(t, other.Error(), "execution failed")
	assert.Zero(t, other.RateLimitAttempts())
	assert.Zero(t, other.RateLimitElapsed())
}

// TestAddFromStateSkippedReason verifies that a skipped container without a
// cooldown names the skip once, followed by one of the sample reasons. Each
// container gets a random reason. The test also checks every sample directly.
func TestAddFromStateSkippedReason(t *testing.T) {
	t.Parallel()

	for _, reason := range skippedMessages {
		assert.NotContains(t, reason, "container skipped")
	}

	generator := New()
	generator.AddFromState(SkippedState) // The first skipped container waits out a cooldown.
	generator.AddFromState(SkippedState)

	skipped := generator.NotificationData().Report.Skipped()
	require.Len(t, skipped, 2)

	got := skipped[1].Error()
	reason, found := strings.CutPrefix(got, "container skipped: ")
	require.True(t, found, "error %q", got)
	assert.NotContains(t, reason, "container skipped", "error %q", got)
	assert.Contains(t, skippedMessages, reason)
}

// TestAddFromStateScannedList verifies that the scanned list holds every sample
// that is not skipped, each in its own state, as Watchtower's scanned list
// holds every container it did not skip. A skipped sample is listed only as
// skipped.
func TestAddFromStateScannedList(t *testing.T) {
	t.Parallel()

	generator := New()
	for _, state := range []State{UpdatedState, FailedState, SkippedState, RestartedState, StaleState, FreshState} {
		generator.AddFromState(state)
	}

	report := generator.NotificationData().Report

	scanned := make([]string, 0, len(report.Scanned()))
	for _, status := range report.Scanned() {
		scanned = append(scanned, status.State())
	}

	assert.ElementsMatch(t, []string{"Updated", "Failed", "Restarted", "Stale", "Fresh"}, scanned)
	assert.Len(t, report.Skipped(), 1)
	assert.Len(t, report.All(), 6)
}

func TestNotificationDataReportPresence(t *testing.T) {
	t.Parallel()

	generator := New()
	payload := generator.NotificationData()
	assert.Nil(t, payload.Report)

	generator.AddFromState(UpdatedState)
	payload = generator.NotificationData()
	require.NotNil(t, payload.Report)
	assert.Len(t, payload.Report.Updated(), 1)
	assert.Equal(t, "Title", payload.Title)
	assert.Equal(t, "Host", payload.Host)
}
