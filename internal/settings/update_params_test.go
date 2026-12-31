package settings

import (
	"reflect"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nicholas-fedor/watchtower/internal/container"
	"github.com/nicholas-fedor/watchtower/internal/container/filters"
	"github.com/nicholas-fedor/watchtower/internal/git/semver"
	"github.com/nicholas-fedor/watchtower/internal/settings/config/client"
	"github.com/nicholas-fedor/watchtower/internal/settings/config/compatibility"
	"github.com/nicholas-fedor/watchtower/internal/settings/config/docker"
	"github.com/nicholas-fedor/watchtower/internal/settings/config/filter"
	"github.com/nicholas-fedor/watchtower/internal/settings/config/git"
	"github.com/nicholas-fedor/watchtower/internal/settings/config/lifecycle"
	"github.com/nicholas-fedor/watchtower/internal/settings/config/mode"
	"github.com/nicholas-fedor/watchtower/internal/settings/config/registry"
	"github.com/nicholas-fedor/watchtower/internal/settings/config/schedule"
	"github.com/nicholas-fedor/watchtower/internal/settings/config/update"
)

// TestUpdateParamsAssignsEveryField ensures UpdateParams sets every exported
// field of the params it returns so scheduled and run-once paths cannot omit
// policy.
func TestUpdateParamsAssignsEveryField(t *testing.T) {
	t.Parallel()

	cfg := Config{
		Client: client.Client{
			IncludeStopped: true,
			ReviveStopped:  true,
		},
		Compatibility: compatibility.Compatibility{
			CPUCopyMode: "auto",
		},
		Mode: mode.Mode{
			RunOnce: false,
		},
		Schedule: schedule.Schedule{
			ContainerSchedules: true,
		},
		Update: update.Update{
			Cleanup:             true,
			NoPull:              true,
			NoRestart:           true,
			MonitorOnly:         true,
			RollingRestart:      true,
			StopTimeout:         30 * time.Second,
			CooldownDelay:       24 * time.Hour,
			UseComposeDependsOn: true,
			LabelPrecedence:     true,
			EnableChangelog:     true,
			EphemeralSelfUpdate: true,
			PullFailureDelay:    5 * time.Second,
			DiskSpaceMaxBytes:   40_000_000_000,
			DiskSpaceWarnBytes:  32_000_000_000,
		},
		Lifecycle: lifecycle.Lifecycle{
			Enabled: true,
			UID:     1000,
			GID:     1000,
		},
		Filter: filter.Filter{
			Predicate:   filters.NoFilter,
			Desc:        "all",
			Scope:       "prod",
			LabelEnable: true,
		},
		Git: git.Git{
			Enable:          true,
			DefaultRef:      git.DefaultRef,
			SemverPolicy:    git.DefaultPolicy,
			Timeout:         30 * time.Second,
			Dockerfile:      "build/docker/Dockerfile",
			Context:         ".",
			ComposeStash:    true,
			ComposeProjects: map[string]string{"demo": "/compose/demo"},
			Images: map[string]git.Image{
				"myapp:latest": {
					Repo:   "https://github.com/org/app.git",
					Ref:    "main",
					Policy: semver.PolicyMinor,
				},
			},
		},
		Registry: registry.Registry{
			CooldownPlatform: registry.Platform{OS: "linux", Architecture: "arm", Variant: "v7"},
			TLSMinVersion:    "TLS1.3",
			BackoffWindow:    time.Minute,
			TLSSkip:          true,
		},
		Docker: docker.Docker{
			Host:      "tcp://docker.example.com:2376",
			TLSVerify: true,
			CertPath:  "/certs",
		},
	}

	ov := RunOverrides{
		RunOnce:            true,
		SkipSelfUpdate:     true,
		CurrentContainerID: container.ContainerID("abc123"),
	}

	params := cfg.UpdateParams(ov)

	assert.NotNil(t, params.Filter)
	assert.True(t, params.Cleanup)
	assert.True(t, params.NoRestart)
	assert.True(t, params.IncludeStopped)
	assert.True(t, params.ReviveStopped)
	assert.Equal(t, 30*time.Second, params.Timeout)
	assert.True(t, params.MonitorOnly)
	assert.True(t, params.NoPull)
	assert.True(t, params.LifecycleHooks)
	assert.True(t, params.RollingRestart)
	assert.True(t, params.LabelPrecedence)
	assert.True(t, params.EnableChangelog)
	assert.Equal(t, 5*time.Second, params.PullFailureDelay)
	assert.Equal(t, 1000, params.LifecycleUID)
	assert.Equal(t, 1000, params.LifecycleGID)
	assert.True(t, params.RunOnce)
	assert.Equal(t, container.ContainerID("abc123"), params.CurrentContainerID)
	assert.Equal(t, "prod", params.Scope)
	assert.True(t, params.UseComposeDependsOn)
	assert.True(t, params.SkipSelfUpdate)
	assert.True(t, params.EphemeralSelfUpdate)
	assert.Equal(t, 24*time.Hour, params.CooldownDelay)
	assert.Equal(t, int64(40_000_000_000), params.DiskSpaceMax)
	assert.Equal(t, int64(32_000_000_000), params.DiskSpaceWarn)
	assert.True(t, params.Git.Enable)
	assert.Equal(t, git.DefaultRef, params.Git.DefaultRef)
	assert.Equal(t, git.DefaultPolicy, params.Git.SemverPolicy)
	assert.Equal(t, 30*time.Second, params.GitTimeout)
	assert.Equal(t, git.Image{
		Repo:   "https://github.com/org/app.git",
		Ref:    "main",
		Policy: semver.PolicyMinor,
	}, params.Git.Images["myapp:latest"])
	assert.Equal(t, "build/docker/Dockerfile", params.Git.Dockerfile)
	assert.Equal(t, ".", params.Git.Context)
	assert.Equal(t, cfg.Registry, params.Registry)
	assert.Equal(t, cfg.Docker, params.Docker)
	assert.True(t, params.GitComposeStash)
	assert.True(t, params.ContainerSchedules)
	assert.Equal(t, "/compose/demo", params.ComposeProjects["demo"])

	// Exhaustiveness: every exported field must be non-zero in this fixture
	// (Filter is a func; RunOnce and SkipSelfUpdate come from overrides).
	// Target is the exception, since each session chooses its own targets.
	val := reflect.ValueOf(params)
	typ := val.Type()

	for i := range val.NumField() {
		field := typ.Field(i)
		fv := val.Field(i)

		switch field.Name {
		case "Filter":
			assert.False(t, fv.IsNil(), "Filter must be assigned")
		case "Target":
			assert.True(t, fv.IsNil(), "Target must be left for the session to set")
		default:
			assert.False(t, fv.IsZero(), "field %s must be assigned by UpdateParams", field.Name)
		}
	}
}

// TestUpdateParamsRollingRestartFollowsConfig verifies that both values of
// rolling-restart reach UpdateParams, so neither is hard-coded.
func TestUpdateParamsRollingRestartFollowsConfig(t *testing.T) {
	t.Parallel()

	for _, want := range []bool{false, true} {
		cfg := Config{Update: update.Update{RollingRestart: want}}

		assert.Equal(t, want, cfg.UpdateParams(RunOverrides{}).RollingRestart)
	}
}

// TestUpdateParamsOverrideFilter replaces the config filter when provided.
func TestUpdateParamsOverrideFilter(t *testing.T) {
	t.Parallel()

	override := func(filters.FilterableContainer) bool { return false }

	cfg := Config{
		Filter:        filter.Filter{Predicate: filters.NoFilter},
		Compatibility: compatibility.Compatibility{CPUCopyMode: "none"},
	}

	params := cfg.UpdateParams(RunOverrides{Filter: override})
	require.NotNil(t, params.Filter)
	assert.False(t, params.Filter(nil))
}

// TestClientOptionsMapsClientAndCompat projects client construction options.
// The client also gets label precedence, which decides how a container's
// include-stopped label combines with the include-stopped option.
func TestClientOptionsMapsClientAndCompat(t *testing.T) {
	t.Parallel()

	cfg := Config{
		Client: client.Client{
			IncludeStopped:    true,
			IncludeRestarting: true,
			RemoveVolumes:     true,
			WarnOnHeadFailure: "always",
		},
		Update: update.Update{Policy: update.Policy{LabelPrecedence: true}},
		Compatibility: compatibility.Compatibility{
			DisableMemorySwappiness: true,
			CPUCopyMode:             "auto",
		},
	}

	opts := cfg.ClientOptions()
	assert.True(t, opts.IncludeStopped)
	assert.True(t, opts.LabelPrecedence)
	assert.True(t, opts.IncludeRestarting)
	assert.True(t, opts.RemoveVolumes)
	assert.True(t, opts.DisableMemorySwappiness)
	assert.Equal(t, "auto", opts.CPUCopyMode)
	assert.Equal(t, "always", string(opts.WarnOnHeadFailed))
}
