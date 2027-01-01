package params

import (
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	dockerContainer "github.com/moby/moby/api/types/container"
	dockerImage "github.com/moby/moby/api/types/image"

	"github.com/nicholas-fedor/watchtower/internal/container"
	"github.com/nicholas-fedor/watchtower/internal/container/labels"
	"github.com/nicholas-fedor/watchtower/internal/observability/events"
	updateConfig "github.com/nicholas-fedor/watchtower/internal/settings/config/update"
	"github.com/nicholas-fedor/watchtower/internal/testutil/containerfixture"
	"github.com/nicholas-fedor/watchtower/internal/testutil/modelfixture"
)

// stopTimeoutContainer returns a container with its own stop timeout, or with
// none when own is nil.
//
// Parameters:
//   - own: The container's stop timeout, or nil.
//
// Returns:
//   - *container.Container: Container built from inspect data.
func stopTimeoutContainer(own *time.Duration) *container.Container {
	return modelfixture.Container(func(c *dockerContainer.InspectResponse, _ *dockerImage.InspectResponse) {
		if own != nil {
			seconds := int(own.Seconds())
			c.Config.StopTimeout = &seconds
		}
	})
}

// TestParams_DetachedTimeout verifies that detached Docker calls are
// bounded by the stop timeout plus 30 seconds. A stop timeout of zero or below
// leaves 30 seconds, and a stop timeout near the longest duration saturates
// instead of overflowing.
func TestParams_DetachedTimeout(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		timeout time.Duration
		want    time.Duration
	}{
		{name: "zero timeout", timeout: 0, want: 30 * time.Second},
		{name: "negative timeout", timeout: -time.Second, want: 30 * time.Second},
		{name: "short timeout", timeout: time.Second, want: 31 * time.Second},
		{name: "default timeout", timeout: 30 * time.Second, want: time.Minute},
		{name: "long timeout", timeout: 10 * time.Minute, want: 10*time.Minute + 30*time.Second},
		{name: "longest timeout", timeout: math.MaxInt64, want: math.MaxInt64},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			assert.Equal(t, tt.want, Params{Timeout: tt.timeout}.DetachedTimeout())
		})
	}
}

// TestParams_CreateStartTimeout verifies that creating and starting a
// replacement gets at least 5 minutes, and the detached bound when that is
// longer.
func TestParams_CreateStartTimeout(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		timeout time.Duration
		want    time.Duration
	}{
		{name: "zero timeout", timeout: 0, want: 5 * time.Minute},
		{name: "negative timeout", timeout: -time.Second, want: 5 * time.Minute},
		{name: "default timeout", timeout: 30 * time.Second, want: 5 * time.Minute},
		{name: "long timeout", timeout: 10 * time.Minute, want: 10*time.Minute + 30*time.Second},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			assert.Equal(t, tt.want, Params{Timeout: tt.timeout}.CreateStartTimeout())
		})
	}
}

// TestParams_DetachedStopTimeout verifies that the bound for detached
// calls that stop a container follows the longer of the configured stop timeout
// and the container's own, plus 30 seconds.
func TestParams_DetachedStopTimeout(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		timeout time.Duration
		own     *time.Duration
		want    time.Duration
	}{
		{name: "no container stop timeout", timeout: 20 * time.Second, want: 50 * time.Second},
		{name: "longer container stop timeout", timeout: 20 * time.Second, own: new(2 * time.Minute), want: 150 * time.Second},
		{name: "shorter container stop timeout", timeout: 20 * time.Second, own: new(5 * time.Second), want: 50 * time.Second},
		{name: "container stop timeout without a configured one", timeout: 0, own: new(time.Minute), want: 90 * time.Second},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got := Params{Timeout: tt.timeout}.DetachedStopTimeout(stopTimeoutContainer(tt.own))
			assert.Equal(t, tt.want, got)
		})
	}
}

// TestParams_AllowsRecreate verifies that the session recreates no Watchtower
// container except for its own self-update, which a run-once session never
// runs, and that it may recreate any other container. It also verifies that
// the session checks the image of every container it may recreate. A run-once
// session also checks its own Watchtower container unless it skips
// self-updates.
func TestParams_AllowsRecreate(t *testing.T) {
	t.Parallel()

	watchtower := modelfixture.Container(
		containerfixture.WithID("own-id"),
		containerfixture.WithLabels(map[string]string{labels.Watchtower: "true"}),
	)
	app := modelfixture.Container(containerfixture.WithID("app-id"))

	for _, tt := range []struct {
		name   string
		params Params
		c      *container.Container
		// wantRecreate holds the expected AllowsRecreate result.
		wantRecreate bool
		// wantChecks holds the expected ChecksImage result.
		wantChecks bool
	}{
		{name: "own container", params: Params{CurrentContainerID: "own-id"}, c: watchtower, wantRecreate: true, wantChecks: true},
		{name: "host binary", params: Params{}, c: watchtower},
		{name: "other container with a host binary", params: Params{}, c: app, wantRecreate: true, wantChecks: true},
		{name: "another instance", params: Params{CurrentContainerID: "other-id"}, c: watchtower},
		{name: "self-updates off", params: Params{CurrentContainerID: "own-id", SkipSelfUpdate: true}, c: watchtower},
		{name: "other container with self-updates off", params: Params{SkipSelfUpdate: true}, c: app, wantRecreate: true, wantChecks: true},
		{name: "run-once", params: Params{CurrentContainerID: "own-id", RunOnce: true}, c: watchtower, wantChecks: true},
		{name: "run-once with self-updates off", params: Params{CurrentContainerID: "own-id", RunOnce: true, SkipSelfUpdate: true}, c: watchtower},
		{name: "another instance in run-once", params: Params{CurrentContainerID: "other-id", RunOnce: true}, c: watchtower},
		{name: "run-once with a host binary", params: Params{RunOnce: true}, c: watchtower},
		{name: "other container in run-once", params: Params{RunOnce: true}, c: app, wantRecreate: true, wantChecks: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			assert.Equal(t, tt.wantRecreate, tt.params.AllowsRecreate(tt.c), "AllowsRecreate")
			assert.Equal(t, tt.wantChecks, tt.params.ChecksImage(tt.c), "ChecksImage")
		})
	}
}

// TestParams_StartsReplacement verifies when the session starts a container's
// replacement. It does so for a running container and for one that an earlier
// session left stopped. Any other stopped container must have an update of its
// own while the revive-stopped configuration option or its own label applies.
// The no-restart configuration option leaves every replacement stopped except
// Watchtower's own.
func TestParams_StartsReplacement(t *testing.T) {
	t.Parallel()

	running := dockerContainer.State{Running: true, Status: dockerContainer.StateRunning}
	exited := dockerContainer.State{Status: dockerContainer.StateExited}
	reviveOn := map[string]string{labels.ReviveStopped: "true"}
	watchtower := map[string]string{labels.Watchtower: "true"}
	reviveOff := map[string]string{labels.ReviveStopped: "false"}

	tests := []struct {
		name   string
		state  dockerContainer.State
		labels map[string]string
		// forAnother recreates the container because of another container.
		forAnother bool
		// leftStopped marks the container as left stopped by an earlier session.
		leftStopped bool
		params      Params
		want        bool
	}{
		{name: "running", state: running, want: true},
		{name: "stopped", state: exited},
		{name: "stopped with the option", state: exited, params: Params{ReviveStopped: true}, want: true},
		{name: "stopped with the label", state: exited, labels: reviveOn, want: true},
		{
			name:   "stopped with the option and the label off",
			state:  exited,
			labels: reviveOff,
			params: Params{ReviveStopped: true},
			want:   true,
		},
		{
			name:   "stopped with the option and the label off under label precedence",
			state:  exited,
			labels: reviveOff,
			params: Params{ReviveStopped: true, LabelPrecedence: true},
		},
		{name: "stopped with the label, recreated for another container", state: exited, labels: reviveOn, forAnother: true},
		{
			name:   "stopped with the label under no-restart",
			state:  exited,
			labels: reviveOn,
			params: Params{NoRestart: true},
		},
		{name: "left stopped, recreated for another container", state: exited, forAnother: true, leftStopped: true, want: true},
		{name: "left stopped under no-restart", state: exited, leftStopped: true, params: Params{NoRestart: true}},
		{name: "Watchtower under no-restart", state: running, labels: watchtower, params: Params{NoRestart: true}, want: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			c := modelfixture.Container(
				containerfixture.WithContainerState(tt.state),
				containerfixture.WithLabels(tt.labels),
			)
			c.SetLinkedToRestarting(tt.forAnother)
			c.SetLeftStopped(tt.leftStopped)

			assert.Equal(t, tt.want, tt.params.StartsReplacement(c))
		})
	}
}

// TestParams_Targets checks that the session targets every container unless it
// has a selector, which then decides.
func TestParams_Targets(t *testing.T) {
	t.Parallel()

	app := modelfixture.Container(containerfixture.WithID("app-id"))
	other := modelfixture.Container(containerfixture.WithID("other-id"))

	onlyApp := Params{Target: func(c *container.Container) bool {
		return c.ID() == "app-id"
	}}

	assert.True(t, Params{}.Targets(app), "no selector")
	assert.True(t, onlyApp.Targets(app), "selected")
	assert.False(t, onlyApp.Targets(other), "not selected")
}

// TestParams_IsOwnWatchtower checks that the session counts a Watchtower
// container as its own when its ID matches the session's known current ID.
// Turning self-updates off or running once leaves the container the session's
// own.
func TestParams_IsOwnWatchtower(t *testing.T) {
	t.Parallel()

	watchtower := modelfixture.Container(
		containerfixture.WithID("own-id"),
		containerfixture.WithLabels(map[string]string{labels.Watchtower: "true"}),
	)
	unlabeled := modelfixture.Container(containerfixture.WithID("own-id"))

	for _, tt := range []struct {
		name   string
		params Params
		c      *container.Container
		// wantOwn holds the expected IsOwnWatchtower result.
		wantOwn bool
	}{
		{name: "own container", params: Params{CurrentContainerID: "own-id"}, c: watchtower, wantOwn: true},
		{name: "own container without the Watchtower label", params: Params{CurrentContainerID: "own-id"}, c: unlabeled},
		{name: "own container unknown", params: Params{}, c: watchtower},
		{name: "another instance", params: Params{CurrentContainerID: "other-id"}, c: watchtower},
		{name: "self-updates off", params: Params{CurrentContainerID: "own-id", SkipSelfUpdate: true}, c: watchtower, wantOwn: true},
		{name: "run-once", params: Params{CurrentContainerID: "own-id", RunOnce: true}, c: watchtower, wantOwn: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			assert.Equal(t, tt.wantOwn, tt.params.IsOwnWatchtower(tt.c))
		})
	}
}

// TestParams_ScanStartedData checks that each published setting reaches
// its own payload field. Flags the event does not publish leave the payload
// empty.
func TestParams_ScanStartedData(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		params Params
		want   events.ScanStartedData
	}{
		{name: "no settings", params: Params{}, want: events.ScanStartedData{}},
		{name: "cleanup", params: Params{Cleanup: true}, want: events.ScanStartedData{Cleanup: true}},
		{name: "no restart", params: Params{NoRestart: true}, want: events.ScanStartedData{NoRestart: true}},
		{
			name:   "monitor only",
			params: Params{Policy: updateConfig.Policy{MonitorOnly: true}},
			want:   events.ScanStartedData{MonitorOnly: true},
		},
		{
			name:   "lifecycle hooks",
			params: Params{LifecycleHooks: true},
			want:   events.ScanStartedData{LifecycleHooks: true},
		},
		{
			name:   "rolling restart",
			params: Params{RollingRestart: true},
			want:   events.ScanStartedData{RollingRestart: true},
		},
		{
			name:   "label precedence",
			params: Params{Policy: updateConfig.Policy{LabelPrecedence: true}},
			want:   events.ScanStartedData{LabelPrecedence: true},
		},
		{
			name:   "no pull",
			params: Params{Policy: updateConfig.Policy{NoPull: true}},
			want:   events.ScanStartedData{NoPull: true},
		},
		{name: "run once", params: Params{RunOnce: true}, want: events.ScanStartedData{RunOnce: true}},
		{
			name:   "compose depends on",
			params: Params{UseComposeDependsOn: true},
			want:   events.ScanStartedData{UseComposeDependsOn: true},
		},
		{
			name:   "skip self-update",
			params: Params{SkipSelfUpdate: true},
			want:   events.ScanStartedData{SkipSelfUpdate: true},
		},
		{
			name:   "ephemeral self-update",
			params: Params{EphemeralSelfUpdate: true},
			want:   events.ScanStartedData{EphemeralSelfUpdate: true},
		},
		{
			name:   "revive stopped",
			params: Params{ReviveStopped: true},
			want:   events.ScanStartedData{ReviveStopped: true},
		},
		{
			name: "unpublished flags",
			params: Params{
				Policy:          updateConfig.Policy{EnableChangelog: true},
				LabelEnable:     true,
				GitComposeStash: true,
			},
			want: events.ScanStartedData{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			assert.Equal(t, tt.want, tt.params.ScanStartedData())
		})
	}
}
