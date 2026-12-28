package container

import (
	"bytes"
	"math"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	dockerContainer "github.com/moby/moby/api/types/container"
	dockerImage "github.com/moby/moby/api/types/image"
	dockerMount "github.com/moby/moby/api/types/mount"

	composeLabels "github.com/nicholas-fedor/watchtower/internal/compose/labels"
	"github.com/nicholas-fedor/watchtower/internal/container/labels"
	updateConfig "github.com/nicholas-fedor/watchtower/internal/settings/config/update"
	"github.com/nicholas-fedor/watchtower/internal/testutil/containerfixture"
	"github.com/nicholas-fedor/watchtower/internal/testutil/logcapture"
)

func TestContainer_GetLifecyclePreCheckCommand(t *testing.T) {
	tests := []struct {
		name string
		c    *Container
		want string
	}{
		{
			name: "PreCheckLabelSet",
			c: &Container{
				containerInfo: &dockerContainer.InspectResponse{
					Name: "/test-container",
					Config: &dockerContainer.Config{
						Labels: map[string]string{
							labels.LifecyclePreCheck: "echo pre-check",
						},
					},
				},
			},
			want: "echo pre-check",
		},
		{
			name: "PreCheckLabelNotSet",
			c: &Container{
				containerInfo: &dockerContainer.InspectResponse{
					Name: "/test-container",
					Config: &dockerContainer.Config{
						Labels: map[string]string{},
					},
				},
			},
			want: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := tt.c.GetLifecyclePreCheckCommand()
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestContainer_GetLifecyclePostCheckCommand(t *testing.T) {
	tests := []struct {
		name string
		c    *Container
		want string
	}{
		{
			name: "PostCheckLabelSet",
			c: &Container{
				containerInfo: &dockerContainer.InspectResponse{
					Name: "/test-container",
					Config: &dockerContainer.Config{
						Labels: map[string]string{
							labels.LifecyclePostCheck: "echo post-check",
						},
					},
				},
			},
			want: "echo post-check",
		},
		{
			name: "PostCheckLabelNotSet",
			c: &Container{
				containerInfo: &dockerContainer.InspectResponse{
					Name: "/test-container",
					Config: &dockerContainer.Config{
						Labels: map[string]string{},
					},
				},
			},
			want: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := tt.c.GetLifecyclePostCheckCommand()
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestContainer_GetLifecyclePreUpdateCommand(t *testing.T) {
	tests := []struct {
		name string
		c    *Container
		want string
	}{
		{
			name: "PreUpdateLabelSet",
			c: &Container{
				containerInfo: &dockerContainer.InspectResponse{
					Name: "/test-container",
					Config: &dockerContainer.Config{
						Labels: map[string]string{
							labels.LifecyclePreUpdate: "echo pre-update",
						},
					},
				},
			},
			want: "echo pre-update",
		},
		{
			name: "PreUpdateLabelNotSet",
			c: &Container{
				containerInfo: &dockerContainer.InspectResponse{
					Name: "/test-container",
					Config: &dockerContainer.Config{
						Labels: map[string]string{},
					},
				},
			},
			want: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := tt.c.GetLifecyclePreUpdateCommand()
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestContainer_GetLifecyclePostUpdateCommand(t *testing.T) {
	tests := []struct {
		name string
		c    *Container
		want string
	}{
		{
			name: "PostUpdateLabelSet",
			c: &Container{
				containerInfo: &dockerContainer.InspectResponse{
					Name: "/test-container",
					Config: &dockerContainer.Config{
						Labels: map[string]string{
							labels.LifecyclePostUpdate: "echo post-update",
						},
					},
				},
			},
			want: "echo post-update",
		},
		{
			name: "PostUpdateLabelNotSet",
			c: &Container{
				containerInfo: &dockerContainer.InspectResponse{
					Name: "/test-container",
					Config: &dockerContainer.Config{
						Labels: map[string]string{},
					},
				},
			},
			want: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := tt.c.GetLifecyclePostUpdateCommand()
			assert.Equal(t, tt.want, got)
		})
	}
}

// TestContainer_HookTimeouts verifies the lifecycle hook timeout labels. A
// whole number of 0 or more is used as given, where 0 runs the hook without a
// timeout. An unset label gives the 1 minute default. A non-numeric, empty or
// negative value also gives the default and logs a warning.
func TestContainer_HookTimeouts(t *testing.T) {
	t.Parallel()

	hooks := []struct {
		name    string
		label   string
		warning string
		timeout func(c *Container) int
	}{
		{
			name:    "pre-check",
			label:   labels.LifecyclePreCheckTimeout,
			warning: "Invalid pre-check timeout value, using default",
			timeout: (*Container).PreCheckTimeout,
		},
		{
			name:    "post-check",
			label:   labels.LifecyclePostCheckTimeout,
			warning: "Invalid post-check timeout value, using default",
			timeout: (*Container).PostCheckTimeout,
		},
		{
			name:    "pre-update",
			label:   labels.LifecyclePreUpdateTimeout,
			warning: "Invalid pre-update timeout value, using default",
			timeout: (*Container).PreUpdateTimeout,
		},
		{
			name:    "post-update",
			label:   labels.LifecyclePostUpdateTimeout,
			warning: "Invalid post-update timeout value, using default",
			timeout: (*Container).PostUpdateTimeout,
		},
	}

	tests := []struct {
		name     string
		value    *string
		want     int
		wantWarn bool
	}{
		{name: "valid", value: new("5"), want: 5},
		{name: "zero disables the timeout", value: new("0"), want: 0},
		{name: "not set", value: nil, want: 1},
		{name: "not a number", value: new("invalid"), want: 1, wantWarn: true},
		{name: "empty", value: new(""), want: 1, wantWarn: true},
		{name: "negative", value: new("-1"), want: 1, wantWarn: true},
	}

	for _, hook := range hooks {
		for _, tt := range tests {
			t.Run(hook.name+" "+tt.name, func(t *testing.T) {
				t.Parallel()

				containerLabels := map[string]string{}
				if tt.value != nil {
					containerLabels[hook.label] = *tt.value
				}

				var out bytes.Buffer

				log := zerolog.New(&out).Level(zerolog.WarnLevel)
				// A fresh ID keeps the record of reported labels from hiding
				// this case's warning behind another case or test run.
				c := &Container{
					containerInfo: &dockerContainer.InspectResponse{
						ID:     containerfixture.RandomID(),
						Name:   "/test-container",
						Config: &dockerContainer.Config{Labels: containerLabels},
					},
					log: &log,
				}

				assert.Equal(t, tt.want, hook.timeout(c))

				if tt.wantWarn {
					assert.Contains(t, out.String(), hook.warning)
				} else {
					assert.Empty(t, out.String())
				}
			})
		}
	}
}

// Test_parseHookTimeout verifies that a hook timeout label value must be a
// whole number of minutes of 0 or more.
func Test_parseHookTimeout(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		value   string
		want    int
		wantErr bool
	}{
		{name: "positive", value: "10", want: 10},
		{name: "zero", value: "0", want: 0},
		{name: "negative", value: "-1", wantErr: true},
		{name: "fraction", value: "1.5", wantErr: true},
		{name: "empty", value: "", wantErr: true},
		{name: "longest duration", value: "153722867", want: 153722867},
		{name: "too long for a duration", value: "153722868", wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got, err := parseHookTimeout(tt.value)
			if tt.wantErr {
				require.ErrorIs(t, err, errInvalidHookTimeout)

				return
			}

			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestContainer_Enabled(t *testing.T) {
	tests := []struct {
		name  string
		c     *Container
		want  bool
		want1 bool
	}{
		{
			name: "EnabledTrue",
			c: &Container{
				containerInfo: &dockerContainer.InspectResponse{
					Name: "/test-container",
					Config: &dockerContainer.Config{
						Labels: map[string]string{
							labels.Enable: "true",
						},
					},
				},
			},
			want:  true,
			want1: true,
		},
		{
			name: "EnabledFalse",
			c: &Container{
				containerInfo: &dockerContainer.InspectResponse{
					Name: "/test-container",
					Config: &dockerContainer.Config{
						Labels: map[string]string{
							labels.Enable: "false",
						},
					},
				},
			},
			want:  false,
			want1: true,
		},
		{
			name: "LabelNotSet",
			c: &Container{
				containerInfo: &dockerContainer.InspectResponse{
					Name: "/test-container",
					Config: &dockerContainer.Config{
						Labels: map[string]string{},
					},
				},
			},
			want:  false,
			want1: false,
		},
		{
			name: "InvalidValue",
			c: &Container{
				containerInfo: &dockerContainer.InspectResponse{
					Name: "/test-container",
					Config: &dockerContainer.Config{
						Labels: map[string]string{
							labels.Enable: "invalid",
						},
					},
				},
			},
			want:  false,
			want1: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, got1 := tt.c.Enabled()
			assert.Equal(t, tt.want, got)
			assert.Equal(t, tt.want1, got1)
		})
	}
}

func TestContainer_IsMonitorOnly(t *testing.T) {
	type args struct {
		policy updateConfig.Policy
	}

	tests := []struct {
		name string
		c    *Container
		args args
		want bool
	}{
		{
			name: "LabelTruePrecedence",
			c: &Container{
				containerInfo: &dockerContainer.InspectResponse{
					Name: "/test-container",
					Config: &dockerContainer.Config{
						Labels: map[string]string{
							labels.MonitorOnly: "true",
						},
					},
				},
			},
			args: args{
				policy: updateConfig.Policy{
					MonitorOnly:     false,
					LabelPrecedence: true,
				},
			},
			want: true,
		},
		{
			name: "GlobalTrueNoPrecedence",
			c: &Container{
				containerInfo: &dockerContainer.InspectResponse{
					Name: "/test-container",
					Config: &dockerContainer.Config{
						Labels: map[string]string{
							labels.MonitorOnly: "false",
						},
					},
				},
			},
			args: args{
				policy: updateConfig.Policy{
					MonitorOnly:     true,
					LabelPrecedence: false,
				},
			},
			want: true,
		},
		{
			name: "LabelNotSet",
			c: &Container{
				containerInfo: &dockerContainer.InspectResponse{
					Name: "/test-container",
					Config: &dockerContainer.Config{
						Labels: map[string]string{},
					},
				},
			},
			args: args{
				policy: updateConfig.Policy{
					MonitorOnly: false,
				},
			},
			want: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := tt.c.IsMonitorOnly(tt.args.policy)
			assert.Equal(t, tt.want, got)
		})
	}
}

// TestContainer_IsCleanupEnabled verifies that the cleanup label, the cleanup
// configuration option and label precedence each reach the decision, and that
// the label has no effect on a Watchtower container.
func TestContainer_IsCleanupEnabled(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		labels map[string]string
		policy updateConfig.Policy
		want   bool
	}{
		{name: "option alone", policy: updateConfig.Policy{Cleanup: true}, want: true},
		{name: "label alone", labels: map[string]string{labels.Cleanup: "true"}, want: true},
		{
			name:   "label false wins with precedence",
			labels: map[string]string{labels.Cleanup: "false"},
			policy: updateConfig.Policy{Cleanup: true, LabelPrecedence: true},
			want:   false,
		},
		{
			name:   "label true on a Watchtower container",
			labels: map[string]string{labels.Watchtower: "true", labels.Cleanup: "true"},
			want:   false,
		},
		{
			name:   "label false with precedence on a Watchtower container",
			labels: map[string]string{labels.Watchtower: "true", labels.Cleanup: "false"},
			policy: updateConfig.Policy{Cleanup: true, LabelPrecedence: true},
			want:   true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			c := MockContainer(containerfixture.WithLabels(tt.labels))
			assert.Equal(t, tt.want, c.IsCleanupEnabled(tt.policy))
		})
	}
}

// TestContainer_IsIncludedWhenStopped verifies that the include-stopped label,
// the include-stopped configuration option and label precedence each reach
// the decision.
func TestContainer_IsIncludedWhenStopped(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name            string
		labels          map[string]string
		includeStopped  bool
		labelPrecedence bool
		want            bool
	}{
		{name: "neither"},
		{name: "option alone", includeStopped: true, want: true},
		{name: "label alone", labels: map[string]string{labels.IncludeStopped: "true"}, want: true},
		{
			name:           "label false without precedence",
			labels:         map[string]string{labels.IncludeStopped: "false"},
			includeStopped: true,
			want:           true,
		},
		{
			name:            "label false wins with precedence",
			labels:          map[string]string{labels.IncludeStopped: "false"},
			includeStopped:  true,
			labelPrecedence: true,
		},
		{
			name:   "revive-stopped label does not include",
			labels: map[string]string{labels.ReviveStopped: "true"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			c := MockContainer(containerfixture.WithLabels(tt.labels))
			assert.Equal(t, tt.want, c.IsIncludedWhenStopped(tt.includeStopped, tt.labelPrecedence))
		})
	}
}

// TestContainer_IsRevivedWhenStopped verifies that the revive-stopped label,
// the revive-stopped configuration option and label precedence each reach the
// decision.
func TestContainer_IsRevivedWhenStopped(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name            string
		labels          map[string]string
		reviveStopped   bool
		labelPrecedence bool
		want            bool
	}{
		{name: "neither"},
		{name: "option alone", reviveStopped: true, want: true},
		{name: "label alone", labels: map[string]string{labels.ReviveStopped: "true"}, want: true},
		{
			name:            "label false wins with precedence",
			labels:          map[string]string{labels.ReviveStopped: "false"},
			reviveStopped:   true,
			labelPrecedence: true,
		},
		{
			name:   "include-stopped label does not revive",
			labels: map[string]string{labels.IncludeStopped: "true"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			c := MockContainer(containerfixture.WithLabels(tt.labels))
			assert.Equal(t, tt.want, c.IsRevivedWhenStopped(tt.reviveStopped, tt.labelPrecedence))
		})
	}
}

func TestContainer_IsNoPull(t *testing.T) {
	type args struct {
		policy updateConfig.Policy
	}

	tests := []struct {
		name string
		c    *Container
		args args
		want bool
	}{
		{
			name: "LabelTruePrecedence",
			c: &Container{
				containerInfo: &dockerContainer.InspectResponse{
					Name: "/test-container",
					Config: &dockerContainer.Config{
						Labels: map[string]string{
							labels.NoPull: "true",
						},
					},
				},
			},
			args: args{
				policy: updateConfig.Policy{
					NoPull:          false,
					LabelPrecedence: true,
				},
			},
			want: true,
		},
		{
			name: "GlobalTrueNoPrecedence",
			c: &Container{
				containerInfo: &dockerContainer.InspectResponse{
					Name: "/test-container",
					Config: &dockerContainer.Config{
						Labels: map[string]string{
							labels.NoPull: "false",
						},
					},
				},
			},
			args: args{
				policy: updateConfig.Policy{
					NoPull:          true,
					LabelPrecedence: false,
				},
			},
			want: true,
		},
		{
			name: "LabelNotSet",
			c: &Container{
				containerInfo: &dockerContainer.InspectResponse{
					Name: "/test-container",
					Config: &dockerContainer.Config{
						Labels: map[string]string{},
					},
				},
			},
			args: args{
				policy: updateConfig.Policy{
					NoPull: false,
				},
			},
			want: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := tt.c.IsNoPull(tt.args.policy)
			assert.Equal(t, tt.want, got)
		})
	}
}

// TestContainer_AllowsUpdateOnStart verifies that only a false
// update-on-container-start label opts a container out of updates on its
// first start. An invalid value counts as unset.
func TestContainer_AllowsUpdateOnStart(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		// containerLabels holds the container's labels.
		containerLabels map[string]string
		want            bool
	}{
		{name: "label not set", containerLabels: map[string]string{}, want: true},
		{name: "false", containerLabels: map[string]string{labels.UpdateOnContainerStart: "false"}, want: false},
		{name: "true", containerLabels: map[string]string{labels.UpdateOnContainerStart: "true"}, want: true},
		{name: "invalid value", containerLabels: map[string]string{labels.UpdateOnContainerStart: "never"}, want: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			c := &Container{
				containerInfo: &dockerContainer.InspectResponse{
					Name:   "/test-container",
					Config: &dockerContainer.Config{Labels: tt.containerLabels},
				},
			}

			assert.Equal(t, tt.want, c.AllowsUpdateOnStart())
		})
	}
}

// TestContainer_Schedule verifies that Schedule returns the label's cron
// expression without the spaces and quotes around it and that an empty or
// invalid expression counts as unset.
func TestContainer_Schedule(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		// containerLabels holds the container's labels.
		containerLabels map[string]string
		want            string
	}{
		{name: "label not set", containerLabels: map[string]string{}, want: ""},
		{name: "six fields", containerLabels: map[string]string{labels.Schedule: "0 0 4 * * *"}, want: "0 0 4 * * *"},
		{name: "five fields", containerLabels: map[string]string{labels.Schedule: "0 4 * * 1"}, want: "0 4 * * 1"},
		{name: "descriptor", containerLabels: map[string]string{labels.Schedule: "@every 6h"}, want: "@every 6h"},
		{
			// Compose keeps the quotes of a label written in list form.
			name:            "quotes and spaces around it",
			containerLabels: map[string]string{labels.Schedule: ` "0 0 4 * * *" `},
			want:            "0 0 4 * * *",
		},
		{name: "empty", containerLabels: map[string]string{labels.Schedule: ""}, want: ""},
		{name: "only quotes", containerLabels: map[string]string{labels.Schedule: `""`}, want: ""},
		{name: "not a cron expression", containerLabels: map[string]string{labels.Schedule: "every day"}, want: ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			c := &Container{
				containerInfo: &dockerContainer.InspectResponse{
					Name:   "/test-container",
					Config: &dockerContainer.Config{Labels: tt.containerLabels},
				},
			}

			assert.Equal(t, tt.want, c.Schedule())
		})
	}
}

// TestContainer_NotificationLevel verifies the notifications level that the
// notify and notifications-level labels set together. A notify label of false
// wins over a level. A label that cannot be parsed counts as unset.
func TestContainer_NotificationLevel(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		// containerLabels holds the container's labels.
		containerLabels map[string]string
		want            zerolog.Level
		wantSet         bool
	}{
		{name: "no labels", containerLabels: map[string]string{}, wantSet: false},
		{
			name:            "level",
			containerLabels: map[string]string{labels.NotificationsLevel: "warn"},
			want:            zerolog.WarnLevel,
			wantSet:         true,
		},
		{
			name:            "level in another case with spaces",
			containerLabels: map[string]string{labels.NotificationsLevel: " Error "},
			want:            zerolog.ErrorLevel,
			wantSet:         true,
		},
		{
			name:            "notify on",
			containerLabels: map[string]string{labels.Notify: "true"},
			want:            zerolog.InfoLevel,
			wantSet:         true,
		},
		{
			name:            "notify off",
			containerLabels: map[string]string{labels.Notify: "false"},
			want:            zerolog.Disabled,
			wantSet:         true,
		},
		{
			name:            "notify on with a level",
			containerLabels: map[string]string{labels.Notify: "true", labels.NotificationsLevel: "debug"},
			want:            zerolog.DebugLevel,
			wantSet:         true,
		},
		{
			name:            "notify off with a level",
			containerLabels: map[string]string{labels.Notify: "false", labels.NotificationsLevel: "debug"},
			want:            zerolog.Disabled,
			wantSet:         true,
		},
		{name: "empty level", containerLabels: map[string]string{labels.NotificationsLevel: ""}, wantSet: false},
		{name: "invalid level", containerLabels: map[string]string{labels.NotificationsLevel: "quiet"}, wantSet: false},
		{name: "invalid notify", containerLabels: map[string]string{labels.Notify: "off"}, wantSet: false},
		{
			name:            "invalid notify with a level",
			containerLabels: map[string]string{labels.Notify: "off", labels.NotificationsLevel: "error"},
			want:            zerolog.ErrorLevel,
			wantSet:         true,
		},
		{
			name:            "notify on with an invalid level",
			containerLabels: map[string]string{labels.Notify: "true", labels.NotificationsLevel: "quiet"},
			want:            zerolog.InfoLevel,
			wantSet:         true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			c := &Container{
				containerInfo: &dockerContainer.InspectResponse{
					ID:     containerfixture.RandomID(),
					Name:   "/test-container",
					Config: &dockerContainer.Config{Labels: tt.containerLabels},
				},
			}

			got, set, _ := c.NotificationLevel()

			assert.Equal(t, tt.wantSet, set)

			if tt.wantSet {
				assert.Equal(t, tt.want, got)
			}
		})
	}
}

func TestContainer_Scope(t *testing.T) {
	tests := []struct {
		name  string
		c     *Container
		want  string
		want1 bool
	}{
		{
			name: "ScopeSet",
			c: &Container{
				containerInfo: &dockerContainer.InspectResponse{
					Name: "/test-container",
					Config: &dockerContainer.Config{
						Labels: map[string]string{
							labels.Scope: "test-scope",
						},
					},
				},
			},
			want:  "test-scope",
			want1: true,
		},
		{
			name: "ScopeNotSet",
			c: &Container{
				containerInfo: &dockerContainer.InspectResponse{
					Name: "/test-container",
					Config: &dockerContainer.Config{
						Labels: map[string]string{},
					},
				},
			},
			want:  "",
			want1: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, got1 := tt.c.Scope()
			assert.Equal(t, tt.want, got)
			assert.Equal(t, tt.want1, got1)
		})
	}
}

func TestContainer_IsWatchtower(t *testing.T) {
	tests := []struct {
		name string
		c    *Container
		want bool
	}{
		{
			name: "IsWatchtowerTrue",
			c: &Container{
				containerInfo: &dockerContainer.InspectResponse{
					Name: "/test-container",
					Config: &dockerContainer.Config{
						Labels: map[string]string{
							labels.Watchtower: "true",
						},
					},
				},
			},
			want: true,
		},
		{
			name: "IsWatchtowerFalse",
			c: &Container{
				containerInfo: &dockerContainer.InspectResponse{
					Name: "/test-container",
					Config: &dockerContainer.Config{
						Labels: map[string]string{
							labels.Watchtower: "false",
						},
					},
				},
			},
			want: false,
		},
		{
			name: "LabelNotSet",
			c: &Container{
				containerInfo: &dockerContainer.InspectResponse{
					Name: "/test-container",
					Config: &dockerContainer.Config{
						Labels: map[string]string{},
					},
				},
			},
			want: false,
		},
		{
			name: "NoContainerInfo",
			c:    &Container{},
			want: false,
		},
		{
			name: "NoConfig",
			c: &Container{
				containerInfo: &dockerContainer.InspectResponse{Name: "/test-container"},
			},
			want: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := tt.c.IsWatchtower()
			assert.Equal(t, tt.want, got)
		})
	}
}

// TestContainer_IsWatchtowerInstance verifies that a Watchtower container
// counts as an instance unless it is also an ephemeral orchestrator.
func TestContainer_IsWatchtowerInstance(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name            string
		containerName   string
		containerLabels map[string]string
		want            bool
	}{
		{name: "Watchtower container", containerLabels: map[string]string{labels.Watchtower: "true"}, want: true},
		{
			name:            "ephemeral orchestrator",
			containerName:   "/watchtower-orchestrator-source123",
			containerLabels: map[string]string{labels.Watchtower: "true", labels.EphemeralOrchestrator: "true"},
			want:            false,
		},
		{
			name:            "orchestrator from an image without the Watchtower label",
			containerName:   "/watchtower-orchestrator-source123",
			containerLabels: map[string]string{labels.EphemeralOrchestrator: "true"},
			want:            false,
		},
		{name: "ordinary container", containerLabels: map[string]string{}, want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			c := NewContainer(nil, &dockerContainer.InspectResponse{
				Name:   tt.containerName,
				Config: &dockerContainer.Config{Labels: tt.containerLabels},
			}, nil)

			assert.Equal(t, tt.want, c.IsWatchtowerInstance())
		})
	}
}

// TestContainer_IsOneOff verifies that a job run and a container of docker
// compose run count as one-off containers, and that a service container doesn't.
func TestContainer_IsOneOff(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name            string
		containerLabels map[string]string
		want            bool
	}{
		{
			name:            "job run",
			containerLabels: map[string]string{labels.JobID: "e8076a55d2a8", composeLabels.ComposeOneOffLabel: "False"},
			want:            true,
		},
		{name: "docker compose run", containerLabels: map[string]string{composeLabels.ComposeOneOffLabel: "True"}, want: true},
		{name: "service container", containerLabels: map[string]string{composeLabels.ComposeOneOffLabel: "False"}, want: false},
		{name: "no labels", containerLabels: nil, want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			c := &Container{containerInfo: &dockerContainer.InspectResponse{
				Config: &dockerContainer.Config{Labels: tt.containerLabels},
			}}

			assert.Equal(t, tt.want, c.IsOneOff())
		})
	}

	t.Run("no inspect data", func(t *testing.T) {
		t.Parallel()

		assert.False(t, (&Container{}).IsOneOff())
	})

	t.Run("no config", func(t *testing.T) {
		t.Parallel()

		c := &Container{containerInfo: &dockerContainer.InspectResponse{}}

		assert.False(t, c.IsOneOff())
	})
}

// TestContainer_IsEphemeralOrchestrator verifies that only the exact value
// "true" on a container with an orchestrator's name marks an orchestrator,
// since cleanup removes the containers it marks and an image can supply the
// label.
func TestContainer_IsEphemeralOrchestrator(t *testing.T) {
	t.Parallel()

	const orchestrator = "/watchtower-orchestrator-source123"

	tests := []struct {
		name            string
		containerName   string
		containerLabels map[string]string
		want            bool
	}{
		{name: "true", containerName: orchestrator, containerLabels: map[string]string{labels.EphemeralOrchestrator: "true"}, want: true},
		{name: "false", containerName: orchestrator, containerLabels: map[string]string{labels.EphemeralOrchestrator: "false"}},
		{name: "other spelling of true", containerName: orchestrator, containerLabels: map[string]string{labels.EphemeralOrchestrator: "TRUE"}},
		{name: "label missing", containerName: orchestrator, containerLabels: map[string]string{labels.Watchtower: "true"}},
		{name: "no labels", containerName: orchestrator},
		{name: "another name", containerName: "/app", containerLabels: map[string]string{labels.EphemeralOrchestrator: "true"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			c := NewContainer(nil, &dockerContainer.InspectResponse{
				Name:   tt.containerName,
				Config: &dockerContainer.Config{Labels: tt.containerLabels},
			}, nil)

			assert.Equal(t, tt.want, c.IsEphemeralOrchestrator())
		})
	}

	t.Run("no inspect data", func(t *testing.T) {
		t.Parallel()

		assert.False(t, (&Container{}).IsEphemeralOrchestrator())
	})

	t.Run("no config", func(t *testing.T) {
		t.Parallel()

		c := &Container{containerInfo: &dockerContainer.InspectResponse{}}

		assert.False(t, c.IsEphemeralOrchestrator())
	})
}

func TestContainer_StopSignal(t *testing.T) {
	tests := []struct {
		name string
		c    *Container
		want string
	}{
		{
			name: "SignalSet",
			c: &Container{
				containerInfo: &dockerContainer.InspectResponse{
					Name: "/test-container",
					Config: &dockerContainer.Config{
						Labels: map[string]string{
							labels.StopSignal: "SIGTERM",
						},
					},
				},
			},
			want: "SIGTERM",
		},
		{
			name: "SignalNotSet",
			c: &Container{
				containerInfo: &dockerContainer.InspectResponse{
					Name: "/test-container",
					Config: &dockerContainer.Config{
						Labels: map[string]string{},
					},
				},
			},
			want: "SIGTERM",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := tt.c.StopSignal()
			assert.Equal(t, tt.want, got)
		})
	}
}

// TestContainer_StopTimeout verifies that a stop timeout of 0 or more set on
// the container takes precedence, and that a missing timeout, missing inspect
// data, and a timeout of -1 (wait indefinitely) use the fallback. A stop
// timeout too long for a duration saturates instead of overflowing.
func TestContainer_StopTimeout(t *testing.T) {
	t.Parallel()

	const fallback = 45 * time.Second

	// largestStopTimeout is how long a stop waits for a container stop timeout
	// of the largest int. A 64-bit int of seconds is too long for a duration,
	// so it saturates. A 32-bit int of seconds fits.
	largestStopTimeout := time.Duration(math.MaxInt64)
	if strconv.IntSize == 32 {
		largestStopTimeout = math.MaxInt32 * time.Second
	}

	// withStopTimeout returns a container whose config sets the given stop
	// timeout in seconds.
	withStopTimeout := func(seconds int) *Container {
		return &Container{
			containerInfo: &dockerContainer.InspectResponse{
				Name: "/test-container",
				Config: &dockerContainer.Config{
					StopTimeout: &seconds,
					Labels:      map[string]string{},
				},
			},
		}
	}

	tests := []struct {
		name string
		c    *Container
		want time.Duration
	}{
		{name: "set", c: withStopTimeout(60), want: time.Minute},
		{name: "set to zero", c: withStopTimeout(0), want: 0},
		{name: "set to wait indefinitely", c: withStopTimeout(-1), want: fallback},
		{name: "set to the largest int", c: withStopTimeout(math.MaxInt), want: largestStopTimeout},
		{
			name: "not set",
			c: &Container{
				containerInfo: &dockerContainer.InspectResponse{
					Name:   "/test-container",
					Config: &dockerContainer.Config{Labels: map[string]string{}},
				},
			},
			want: fallback,
		},
		{name: "no inspect data", c: &Container{containerInfo: nil}, want: fallback},
		{
			name: "no config",
			c: &Container{
				containerInfo: &dockerContainer.InspectResponse{Name: "/test-container", Config: nil},
			},
			want: fallback,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			assert.Equal(t, tt.want, tt.c.StopTimeout(fallback))
		})
	}
}

func TestContainsWatchtowerLabel(t *testing.T) {
	type args struct {
		labels map[string]string
	}

	tests := []struct {
		name string
		args args
		want bool
	}{
		{
			name: "WatchtowerTrue",
			args: args{
				labels: map[string]string{
					labels.Watchtower: "true",
				},
			},
			want: true,
		},
		{
			name: "WatchtowerFalse",
			args: args{
				labels: map[string]string{
					labels.Watchtower: "false",
				},
			},
			want: false,
		},
		{
			name: "LabelNotSet",
			args: args{
				labels: map[string]string{},
			},
			want: false,
		},
		{
			name: "LabelsNil",
			args: args{
				labels: nil,
			},
			want: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := containsWatchtowerLabel(tt.args.labels)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestContainer_getLabelValueOrEmpty(t *testing.T) {
	type args struct {
		label string
	}

	tests := []struct {
		name string
		c    *Container
		args args
		want string
	}{
		{
			name: "LabelSet",
			c: &Container{
				containerInfo: &dockerContainer.InspectResponse{
					Name: "/test-container",
					Config: &dockerContainer.Config{
						Labels: map[string]string{
							"test.label": "value",
						},
					},
				},
			},
			args: args{label: "test.label"},
			want: "value",
		},
		{
			name: "LabelNotSet",
			c: &Container{
				containerInfo: &dockerContainer.InspectResponse{
					Name: "/test-container",
					Config: &dockerContainer.Config{
						Labels: map[string]string{},
					},
				},
			},
			args: args{label: "test.label"},
			want: "",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := tt.c.getLabelValueOrEmpty(tt.args.label)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestContainer_getLabelValue(t *testing.T) {
	type args struct {
		label string
	}

	tests := []struct {
		name  string
		c     *Container
		args  args
		want  string
		want1 bool
	}{
		{
			name: "LabelSet",
			c: &Container{
				containerInfo: &dockerContainer.InspectResponse{
					Name: "/test-container",
					Config: &dockerContainer.Config{
						Labels: map[string]string{
							"test.label": "value",
						},
					},
				},
			},
			args:  args{label: "test.label"},
			want:  "value",
			want1: true,
		},
		{
			name: "LabelNotSet",
			c: &Container{
				containerInfo: &dockerContainer.InspectResponse{
					Name: "/test-container",
					Config: &dockerContainer.Config{
						Labels: map[string]string{},
					},
				},
			},
			args:  args{label: "test.label"},
			want:  "",
			want1: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, got1 := tt.c.getLabelValue(tt.args.label)
			assert.Equal(t, tt.want, got)
			assert.Equal(t, tt.want1, got1)
		})
	}
}

func TestContainer_getBoolLabelValue(t *testing.T) {
	type args struct {
		label string
	}

	tests := []struct {
		name    string
		c       *Container
		args    args
		want    bool
		wantErr bool
	}{
		{
			name: "TrueValue",
			c: &Container{
				containerInfo: &dockerContainer.InspectResponse{
					Name: "/test-container",
					Config: &dockerContainer.Config{
						Labels: map[string]string{
							"test.label": "true",
						},
					},
				},
			},
			args:    args{label: "test.label"},
			want:    true,
			wantErr: false,
		},
		{
			name: "FalseValue",
			c: &Container{
				containerInfo: &dockerContainer.InspectResponse{
					Name: "/test-container",
					Config: &dockerContainer.Config{
						Labels: map[string]string{
							"test.label": "false",
						},
					},
				},
			},
			args:    args{label: "test.label"},
			want:    false,
			wantErr: false,
		},
		{
			name: "InvalidValue",
			c: &Container{
				containerInfo: &dockerContainer.InspectResponse{
					Name: "/test-container",
					Config: &dockerContainer.Config{
						Labels: map[string]string{
							"test.label": "invalid",
						},
					},
				},
			},
			args:    args{label: "test.label"},
			want:    false,
			wantErr: true,
		},
		{
			name: "LabelNotSet",
			c: &Container{
				containerInfo: &dockerContainer.InspectResponse{
					Name: "/test-container",
					Config: &dockerContainer.Config{
						Labels: map[string]string{},
					},
				},
			},
			args:    args{label: "test.label"},
			want:    false,
			wantErr: true,
		},
		{
			name: "EmptyStringValue",
			c: &Container{
				containerInfo: &dockerContainer.InspectResponse{
					Name: "/test-container",
					Config: &dockerContainer.Config{
						Labels: map[string]string{
							"test.label": "",
						},
					},
				},
			},
			args:    args{label: "test.label"},
			want:    false,
			wantErr: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := tt.c.getBoolLabelValue(tt.args.label)
			if tt.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}

			assert.Equal(t, tt.want, got)
		})
	}
}

// TestContainer_LifecycleUser verifies that each lifecycle hook ID comes from
// its label when the label is a valid ID and from its default otherwise,
// and that each ID greater than 0 replaces only its part of the container's
// configured user. A GID alone must keep the configured user.
func TestContainer_LifecycleUser(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		labels map[string]string
		// configured is the container's configured user.
		configured string
		defaultUID int
		defaultGID int
		want       string
	}{
		{
			name:       "both labels set",
			labels:     map[string]string{labels.LifecycleUID: "1000", labels.LifecycleGID: "1001"},
			defaultUID: 500,
			defaultGID: 600,
			want:       "1000:1001",
		},
		{name: "defaults without labels", labels: map[string]string{}, defaultUID: 500, defaultGID: 600, want: "500:600"},
		{name: "neither ID", labels: map[string]string{}, configured: "1000:1000", want: ""},
		{
			name:       "UID label of 0 keeps the configured UID",
			labels:     map[string]string{labels.LifecycleUID: "0"},
			configured: "1000:1000",
			defaultUID: 500,
			defaultGID: 600,
			want:       "1000:600",
		},
		{
			name:       "UID that is not a number",
			labels:     map[string]string{labels.LifecycleUID: "invalid", labels.LifecycleGID: "1001"},
			defaultUID: 500,
			want:       "500:1001",
		},
		{
			name:       "negative GID",
			labels:     map[string]string{labels.LifecycleGID: "-100"},
			defaultUID: 500,
			defaultGID: 600,
			want:       "500:600",
		},
		{
			name:       "IDs above the maximum",
			labels:     map[string]string{labels.LifecycleUID: "3000000000", labels.LifecycleGID: "5000000000"},
			defaultUID: 500,
			defaultGID: 600,
			want:       "500:600",
		},
		{name: "UID only", labels: map[string]string{labels.LifecycleUID: "2000"}, configured: "1000:1000", want: "2000:1000"},
		{name: "GID only", labels: map[string]string{labels.LifecycleGID: "3000"}, configured: "1000:1000", want: "1000:3000"},
		{name: "GID only with a named user", labels: map[string]string{labels.LifecycleGID: "3000"}, configured: "app", want: "app:3000"},
		{name: "GID only in a root container", labels: map[string]string{labels.LifecycleGID: "3000"}, want: ":3000"},
		{name: "UID only without a configured group", labels: map[string]string{labels.LifecycleUID: "2000"}, configured: "1000", want: "2000"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			c := &Container{
				containerInfo: &dockerContainer.InspectResponse{
					Name:   "/test-container",
					Config: &dockerContainer.Config{Labels: tt.labels, User: tt.configured},
				},
			}

			assert.Equal(t, tt.want, c.LifecycleUser(tt.defaultUID, tt.defaultGID))
		})
	}
}

func TestContainer_getContainerOrGlobalBool(t *testing.T) {
	type args struct {
		globalVal      bool
		label          string
		contPrecedence bool
	}

	tests := []struct {
		name string
		c    *Container
		args args
		want bool
	}{
		{
			name: "LabelTruePrecedence",
			c: &Container{
				containerInfo: &dockerContainer.InspectResponse{
					Name: "/test-container",
					Config: &dockerContainer.Config{
						Labels: map[string]string{
							"test.label": "true",
						},
					},
				},
			},
			args: args{
				globalVal:      false,
				label:          "test.label",
				contPrecedence: true,
			},
			want: true,
		},
		{
			name: "LabelFalseNoPrecedence",
			c: &Container{
				containerInfo: &dockerContainer.InspectResponse{
					Name: "/test-container",
					Config: &dockerContainer.Config{
						Labels: map[string]string{
							"test.label": "false",
						},
					},
				},
			},
			args: args{
				globalVal:      true,
				label:          "test.label",
				contPrecedence: false,
			},
			want: true,
		},
		{
			name: "LabelNotSet",
			c: &Container{
				containerInfo: &dockerContainer.InspectResponse{
					Name: "/test-container",
					Config: &dockerContainer.Config{
						Labels: map[string]string{},
					},
				},
			},
			args: args{
				globalVal: true,
				label:     "test.label",
			},
			want: true,
		},
		{
			name: "InvalidLabel",
			c: &Container{
				containerInfo: &dockerContainer.InspectResponse{
					Name: "/test-container",
					Config: &dockerContainer.Config{
						Labels: map[string]string{
							"test.label": "invalid",
						},
					},
				},
			},
			args: args{
				globalVal: false,
				label:     "test.label",
			},
			want: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := tt.c.getContainerOrGlobalBool(
				tt.args.globalVal,
				tt.args.label,
				tt.args.contPrecedence,
			)
			assert.Equal(t, tt.want, got)
		})
	}
}

// TestContainer_InvalidLabelsWarnOnce verifies that an invalid label value is
// logged as a warning, which notifications include, on the first read for a
// container, and at debug level on later reads. Each label is read on every
// scan, hook run or API request, so a lasting misconfiguration would otherwise
// notify every time. Another container with the same label warns again, and a
// problem is warned about once, not by two log lines.
func TestContainer_InvalidLabelsWarnOnce(t *testing.T) {
	t.Parallel()

	// aboveMaximumUID is the warning for a UID of 3000000000. A 64-bit int
	// holds it, so it fails the range check. It overflows a 32-bit int, so
	// parsing fails first there.
	aboveMaximumUID := "Invalid lifecycle UID value: exceeds maximum reasonable value"
	if strconv.IntSize == 32 {
		aboveMaximumUID = "Invalid lifecycle UID value: not a valid integer"
	}

	tests := []struct {
		name    string
		labels  map[string]string
		message string
		read    func(c *Container)
	}{
		{
			name:    "hook timeout",
			labels:  map[string]string{labels.LifecyclePreCheckTimeout: "1.5"},
			message: "Invalid pre-check timeout value, using default",
			read:    func(c *Container) { c.PreCheckTimeout() },
		},
		{
			name:    "lifecycle UID that is not a number",
			labels:  map[string]string{labels.LifecycleUID: "root"},
			message: "Invalid lifecycle UID value: not a valid integer",
			read:    func(c *Container) { c.LifecycleUser(0, 0) },
		},
		{
			name:    "negative lifecycle GID",
			labels:  map[string]string{labels.LifecycleGID: "-1"},
			message: "Invalid lifecycle GID value: must be non-negative",
			read:    func(c *Container) { c.LifecycleUser(0, 0) },
		},
		{
			name:    "lifecycle UID above the maximum",
			labels:  map[string]string{labels.LifecycleUID: "3000000000"},
			message: aboveMaximumUID,
			read:    func(c *Container) { c.LifecycleUser(0, 0) },
		},
		{
			name:    "enable label",
			labels:  map[string]string{labels.Enable: "yes please"},
			message: "Invalid enable label value",
			read:    func(c *Container) { c.Enabled() },
		},
		{
			name:    "cooldown delay",
			labels:  map[string]string{labels.CooldownDelay: "soon"},
			message: "Failed to parse cooldown-delay label, using global value",
			read:    func(c *Container) { c.CooldownDelay(updateConfig.Policy{}) },
		},
		{
			name:    "schedule",
			labels:  map[string]string{labels.Schedule: "every day"},
			message: "Ignoring invalid schedule label",
			read:    func(c *Container) { c.Schedule() },
		},
		{
			name:    "boolean label",
			labels:  map[string]string{labels.MonitorOnly: "maybe"},
			message: "Failed to parse label value",
			read:    func(c *Container) { c.IsMonitorOnly(updateConfig.Policy{}) },
		},
		{
			name:    "notify label",
			labels:  map[string]string{labels.Notify: "off"},
			message: "Ignoring invalid notify label",
			read: func(c *Container) {
				_, _, logInvalid := c.NotificationLevel()
				logInvalid()
			},
		},
		{
			name:    "notifications level",
			labels:  map[string]string{labels.NotificationsLevel: "quiet"},
			message: "Ignoring invalid notifications-level label",
			read: func(c *Container) {
				_, _, logInvalid := c.NotificationLevel()
				logInvalid()
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			// Fresh IDs per run keep the process-wide record of reported
			// labels from carrying over between test runs.
			first := &Container{
				containerInfo: &dockerContainer.InspectResponse{
					ID:     containerfixture.RandomID(),
					Name:   "/first",
					Config: &dockerContainer.Config{Labels: tt.labels},
				},
			}
			second := &Container{
				containerInfo: &dockerContainer.InspectResponse{
					ID:     containerfixture.RandomID(),
					Name:   "/second",
					Config: &dockerContainer.Config{Labels: tt.labels},
				},
			}

			firstRead := readLabelLogs(first, tt.read)
			assert.Equal(t, []string{tt.message}, logcapture.Messages(t, firstRead, "warn"))

			laterRead := readLabelLogs(first, tt.read)
			assert.Empty(t, logcapture.Messages(t, laterRead, "warn"))
			assert.Contains(t, logcapture.Messages(t, laterRead, "debug"), tt.message)

			otherContainer := readLabelLogs(second, tt.read)
			assert.Equal(t, []string{tt.message}, logcapture.Messages(t, otherContainer, "warn"))
		})
	}
}

// TestContainer_InvalidLabelsWarnOncePerLabel verifies that one container
// warns about each of its invalid labels, since a reported label does not hide
// a different one. A label read again after its warning is logged at debug.
func TestContainer_InvalidLabelsWarnOncePerLabel(t *testing.T) {
	t.Parallel()

	const (
		uidWarning = "Invalid lifecycle UID value: not a valid integer"
		gidWarning = "Invalid lifecycle GID value: not a valid integer"
	)

	// A fresh ID per run keeps the process-wide record of reported labels
	// from carrying over between test runs.
	c := &Container{
		containerInfo: &dockerContainer.InspectResponse{
			ID:   containerfixture.RandomID(),
			Name: "/app",
			Config: &dockerContainer.Config{Labels: map[string]string{
				labels.LifecycleUID: "root",
				labels.LifecycleGID: "wheel",
			}},
		},
	}
	readUser := func(c *Container) { c.LifecycleUser(0, 0) }

	assert.Equal(t, []string{uidWarning, gidWarning}, logcapture.Messages(t, readLabelLogs(c, readUser), "warn"))

	laterRead := readLabelLogs(c, readUser)
	assert.Empty(t, logcapture.Messages(t, laterRead, "warn"))
	assert.Subset(t, logcapture.Messages(t, laterRead, "debug"), []string{uidWarning, gidWarning})
}

// readLabelLogs runs read on c with a debug-level JSON logger and returns
// what it logged.
func readLabelLogs(c *Container, read func(c *Container)) string {
	log, out := logcapture.NewJSON(zerolog.DebugLevel)
	c.log = log

	read(c)

	return out.String()
}

func TestContainer_GetContainerChain(t *testing.T) {
	tests := []struct {
		name  string
		c     *Container
		want  string
		want1 bool
	}{
		{
			name: "ContainerChainSet",
			c: &Container{
				containerInfo: &dockerContainer.InspectResponse{
					Name: "/test-container",
					Config: &dockerContainer.Config{
						Labels: map[string]string{
							labels.ContainerChain: "chain-value",
						},
					},
				},
			},
			want:  "chain-value",
			want1: true,
		},
		{
			name: "ContainerChainNotSet",
			c: &Container{
				containerInfo: &dockerContainer.InspectResponse{
					Name: "/test-container",
					Config: &dockerContainer.Config{
						Labels: map[string]string{},
					},
				},
			},
			want:  "",
			want1: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, got1 := tt.c.GetContainerChain()
			assert.Equal(t, tt.want, got)
			assert.Equal(t, tt.want1, got1)
		})
	}
}

// TestContainer_ChainIDs verifies that the chain label is read as the IDs of
// the replaced instances in order, with whitespace trimmed and empty entries
// left out, and that a container without a chain lists none.
func TestContainer_ChainIDs(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		// labels are the container's labels.
		labels map[string]string
		want   []ContainerID
	}{
		{name: "no chain label", labels: map[string]string{}, want: nil},
		{name: "empty chain label", labels: map[string]string{labels.ContainerChain: ""}, want: nil},
		{name: "one ID", labels: map[string]string{labels.ContainerChain: "first-id"}, want: []ContainerID{"first-id"}},
		{
			name:   "IDs in order",
			labels: map[string]string{labels.ContainerChain: "first-id,second-id,third-id"},
			want:   []ContainerID{"first-id", "second-id", "third-id"},
		},
		{
			name:   "spaces around commas",
			labels: map[string]string{labels.ContainerChain: "first-id, second-id , third-id"},
			want:   []ContainerID{"first-id", "second-id", "third-id"},
		},
		{
			name:   "empty entries",
			labels: map[string]string{labels.ContainerChain: ",first-id,, ,second-id,"},
			want:   []ContainerID{"first-id", "second-id"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			c := &Container{
				containerInfo: &dockerContainer.InspectResponse{
					ID:     "current-id",
					Name:   "/watchtower",
					Config: &dockerContainer.Config{Labels: tt.labels},
				},
			}

			assert.Equal(t, tt.want, c.ChainIDs())
		})
	}
}

// TestContainer_SuccessorChain verifies that a replacement's chain lists the
// replaced container's chain followed by that container's own ID.
func TestContainer_SuccessorChain(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		// chain is the replaced container's chain label, or empty for none.
		chain string
		want  string
	}{
		{name: "first self-update", want: "current-id"},
		{name: "later self-update", chain: "first-id,second-id", want: "first-id,second-id,current-id"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			containerLabels := map[string]string{}
			if tt.chain != "" {
				containerLabels[labels.ContainerChain] = tt.chain
			}

			c := &Container{
				containerInfo: &dockerContainer.InspectResponse{
					ID:     "current-id",
					Name:   "/watchtower",
					Config: &dockerContainer.Config{Labels: containerLabels},
				},
			}

			assert.Equal(t, tt.want, c.SuccessorChain())
		})
	}
}

// TestContainer_KeptVolumes verifies that the kept-volumes label reads as the
// recorded volumes the container mounts there, and that a missing, unreadable
// or image-supplied label reads as none. The method leaves out a recorded
// volume the container does not mount at its destination, since anyone can
// set the label, and one that a recreation would still mount by name, since
// the host config names it elsewhere or in another form.
func TestContainer_KeptVolumes(t *testing.T) {
	t.Parallel()

	// recorded is a label recording two volumes, one with a trailing slash.
	recorded := `[{"destination": "/data", "volume": "anonymous-data", "form": "bind"},
		{"destination": "/cache/", "volume": "anonymous-cache", "form": "mount", "noCopy": true}]`

	// mounts are the container's mounts of both recorded volumes.
	mounts := []dockerContainer.MountPoint{
		{Type: dockerMount.TypeVolume, Name: "anonymous-data", Destination: "/data"},
		{Type: dockerMount.TypeVolume, Name: "anonymous-cache", Destination: "/cache"},
	}

	// binds and volumeMounts declare both recorded volumes as a recreation
	// that kept them does.
	binds := []string{"anonymous-data:/data:nocopy"}
	volumeMounts := []dockerMount.Mount{{Type: dockerMount.TypeVolume, Source: "anonymous-cache", Target: "/cache/"}}

	// cacheOnly is the recorded cache volume alone.
	cacheOnly := []KeptVolume{{Destination: "/cache/", Volume: "anonymous-cache", Form: "mount", NoCopy: true}}

	tests := []struct {
		// name is the subtest name.
		name string
		// label is the kept-volumes label, where empty counts as none.
		label string
		// mounts are the container's mount points.
		mounts []dockerContainer.MountPoint
		// binds are the host config binds.
		binds []string
		// volumeMounts are the host config mounts.
		volumeMounts []dockerMount.Mount
		// imageLabel is the kept-volumes label the image supplies, or empty.
		imageLabel string
		// want is the volumes the label reads as.
		want []KeptVolume
	}{
		{name: "no label", mounts: mounts, binds: binds, volumeMounts: volumeMounts},
		{name: "unreadable label", label: "not json", mounts: mounts, binds: binds, volumeMounts: volumeMounts},
		{name: "supplied by the image", label: recorded, mounts: mounts, binds: binds, volumeMounts: volumeMounts, imageLabel: recorded},
		{
			name:         "recorded volumes",
			label:        recorded,
			mounts:       mounts,
			binds:        binds,
			volumeMounts: volumeMounts,
			want: []KeptVolume{
				{Destination: "/data", Volume: "anonymous-data", Form: "bind", NoCopy: false},
				{Destination: "/cache/", Volume: "anonymous-cache", Form: "mount", NoCopy: true},
			},
		},
		{
			name:  "volumes the container does not mount there",
			label: recorded,
			mounts: []dockerContainer.MountPoint{
				{Type: dockerMount.TypeVolume, Name: "anonymous-data", Destination: "/other"},
				{Type: dockerMount.TypeVolume, Name: "anonymous-cache", Destination: "/cache"},
				{Type: dockerMount.TypeBind, Source: "/srv/data", Destination: "/data"},
			},
			binds:        binds,
			volumeMounts: volumeMounts,
			want:         cacheOnly,
		},
		{
			name:         "a volume the host config does not name",
			label:        recorded,
			mounts:       mounts,
			volumeMounts: volumeMounts,
			want:         cacheOnly,
		},
		{
			name:         "a volume the host config also names elsewhere",
			label:        recorded,
			mounts:       mounts,
			binds:        []string{"anonymous-data:/data:nocopy", "anonymous-data:/backup"},
			volumeMounts: volumeMounts,
			want:         cacheOnly,
		},
		{
			name:         "a volume declared in another form than recorded",
			label:        recorded,
			mounts:       mounts,
			volumeMounts: append(slices.Clone(volumeMounts), dockerMount.Mount{Type: dockerMount.TypeVolume, Source: "anonymous-data", Target: "/data"}),
			want:         cacheOnly,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			c := MockContainer(
				containerfixture.WithLabels(map[string]string{labels.KeptVolumes: tt.label}),
				containerfixture.WithInspectMounts(tt.mounts),
				containerfixture.WithBinds(tt.binds),
				containerfixture.WithMounts(tt.volumeMounts),
				containerfixture.WithImageLabels(map[string]string{labels.KeptVolumes: tt.imageLabel}),
			)

			assert.Equal(t, tt.want, c.KeptVolumes())
		})
	}
}

// TestContainer_KeptVolumes_unknownImageLabels verifies that a record counts
// as empty when the image's labels are unknown, since the image may supply it.
func TestContainer_KeptVolumes_unknownImageLabels(t *testing.T) {
	t.Parallel()

	info, image := containerfixture.Inspect(
		containerfixture.WithLabels(map[string]string{
			labels.KeptVolumes: `[{"destination": "/data", "volume": "named-data", "form": "bind"}]`,
		}),
		containerfixture.WithInspectMounts([]dockerContainer.MountPoint{
			{Type: dockerMount.TypeVolume, Name: "named-data", Destination: "/data"},
		}),
		containerfixture.WithBinds([]string{"named-data:/data"}),
	)
	image.Config = nil

	assert.Empty(t, NewContainer(nil, info, image).KeptVolumes(), "without the image's config")
	assert.Empty(t, NewContainer(nil, info, nil).KeptVolumes(), "without the image's inspect data")
}

// TestContainer_ChainIDs_imageSuppliedLabel verifies that a chain counts only
// when its value differs from the one the image supplies.
func TestContainer_ChainIDs_imageSuppliedLabel(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		// imageLabels are the labels the image supplies.
		imageLabels   map[string]string
		want          []ContainerID
		wantSuccessor string
	}{
		{name: "image without a chain", want: []ContainerID{"first-id"}, wantSuccessor: "first-id,current-id"},
		{
			name:          "image with another chain",
			imageLabels:   map[string]string{labels.ContainerChain: "other-id"},
			want:          []ContainerID{"first-id"},
			wantSuccessor: "first-id,current-id",
		},
		{name: "image with the same chain", imageLabels: map[string]string{labels.ContainerChain: "first-id"}, wantSuccessor: "current-id"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			c := MockContainer(
				containerfixture.WithID("current-id"),
				containerfixture.WithLabels(map[string]string{labels.ContainerChain: "first-id"}),
				containerfixture.WithImageLabels(tt.imageLabels),
			)

			assert.Equal(t, tt.want, c.ChainIDs())
			assert.Equal(t, tt.wantSuccessor, c.SuccessorChain())
		})
	}
}

// cooldownTestContainer creates a test Container with the given cooldown delay label value.
// Pass labelValue as nil to create a container with no cooldown delay label (empty labels map).
// Pass a pointer to a string to set the cooldown delay label to that value.
//
// Parameters:
//   - labelValue: Optional label value. nil omits the label entirely.
//
// Returns:
//   - *Container: A test container with the specified cooldown label configuration.
func cooldownTestContainer(labelValue *string) *Container {
	containerLabels := map[string]string{}

	if labelValue != nil {
		containerLabels[labels.CooldownDelay] = *labelValue
	}

	return &Container{
		containerInfo: &dockerContainer.InspectResponse{
			Name: "/test-container",
			Config: &dockerContainer.Config{
				Labels: containerLabels,
			},
		},
	}
}

func TestContainer_CooldownDelay(t *testing.T) {
	type args struct {
		policy updateConfig.Policy
	}

	strPtr := func(s string) *string { return &s }

	tests := []struct {
		name string
		c    *Container
		args args
		want time.Duration
	}{
		{
			name: "NoLabelUsesGlobal",
			c:    cooldownTestContainer(nil),
			args: args{
				policy: updateConfig.Policy{
					CooldownDelay: 10 * time.Minute,
				},
			},
			want: 10 * time.Minute,
		},
		{
			name: "LabelOverridesGlobal",
			c:    cooldownTestContainer(strPtr("24h")),
			args: args{
				policy: updateConfig.Policy{
					CooldownDelay: 10 * time.Minute,
				},
			},
			want: 24 * time.Hour,
		},
		{
			name: "LabelZeroDisables",
			c:    cooldownTestContainer(strPtr("0")),
			args: args{
				policy: updateConfig.Policy{
					CooldownDelay: 10 * time.Minute,
				},
			},
			want: 0,
		},
		{
			name: "ExtendedUnitsDays",
			c:    cooldownTestContainer(strPtr("3d")),
			args: args{
				policy: updateConfig.Policy{
					CooldownDelay: 10 * time.Minute,
				},
			},
			want: 72 * time.Hour,
		},
		{
			name: "InvalidLabelFallsBackToGlobal",
			c:    cooldownTestContainer(strPtr("invalid")),
			args: args{
				policy: updateConfig.Policy{
					CooldownDelay: 10 * time.Minute,
				},
			},
			want: 10 * time.Minute,
		},
		{
			name: "EmptyLabelFallsBackToGlobal",
			c:    cooldownTestContainer(strPtr("")),
			args: args{
				policy: updateConfig.Policy{
					CooldownDelay: 10 * time.Minute,
				},
			},
			want: 10 * time.Minute,
		},
		{
			name: "NegativeLabelFallsBackToGlobal",
			c:    cooldownTestContainer(strPtr("-1h")),
			args: args{
				policy: updateConfig.Policy{
					CooldownDelay: 10 * time.Minute,
				},
			},
			want: 10 * time.Minute,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := tt.c.CooldownDelay(tt.args.policy)
			assert.Equal(t, tt.want, got)
		})
	}
}

// TestContainer_IsWatchtower_DoesNotLog verifies that checking whether a
// container is Watchtower writes no log entries, even at debug level, since
// a scan checks every container many times.
func TestContainer_IsWatchtower_DoesNotLog(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		labels map[string]string
		want   bool
	}{
		{name: "label true", labels: map[string]string{labels.Watchtower: "true"}, want: true},
		{name: "label false", labels: map[string]string{labels.Watchtower: "false"}},
		{name: "label missing", labels: map[string]string{}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var out bytes.Buffer

			log := zerolog.New(&out).Level(zerolog.DebugLevel)
			c := NewContainer(&log, &dockerContainer.InspectResponse{
				Name:   "/app",
				Config: &dockerContainer.Config{Labels: tt.labels},
			}, nil)

			// Measure only the IsWatchtower call, not the container's creation.
			out.Reset()

			assert.Equal(t, tt.want, c.IsWatchtower())
			assert.Empty(t, out.String())
		})
	}
}

// TestIsSuperseded verifies that a Watchtower container counts as replaced by
// a self-update only when it carries the watchtower-old- name prefix.
func TestIsSuperseded(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		container *Container
		want      bool
	}{
		{name: "no container", container: nil, want: false},
		{name: "current container", container: MockContainer(containerfixture.WithName("/watchtower")), want: false},
		{
			name:      "renamed predecessor",
			container: MockContainer(containerfixture.WithName("/watchtower-old-def456")),
			want:      true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			assert.Equal(t, tt.want, IsSuperseded(tt.container))
		})
	}
}

// TestNormalizedScope verifies that an unset, empty, or "none" scope label is
// the scope "none", and that any other value is kept.
func TestNormalizedScope(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		labels map[string]string
		want   string
	}{
		{name: "no scope label", labels: map[string]string{}, want: "none"},
		{name: "empty scope label", labels: map[string]string{labels.Scope: ""}, want: "none"},
		{name: "none scope label", labels: map[string]string{labels.Scope: "none"}, want: "none"},
		{name: "named scope", labels: map[string]string{labels.Scope: "prod"}, want: "prod"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			c := MockContainer(containerfixture.WithLabels(tt.labels))

			assert.Equal(t, tt.want, c.NormalizedScope())
		})
	}
}

// TestIsOrphanedReplacement verifies which containers count as replacements
// that an interrupted self-update left stopped. Only a created
// Watchtower container in the given scope or with the current container in its
// chain label counts, unless it is the current container or a renamed
// predecessor. One with the current container in its chain label also counts
// once it has exited, unless the "no" restart policy keeps it stopped. An unset
// scope label, an empty one and an empty scope are the same scope.
func TestIsOrphanedReplacement(t *testing.T) {
	t.Parallel()

	created := containerfixture.WithContainerState(dockerContainer.State{Status: dockerContainer.StateCreated})
	running := containerfixture.WithContainerState(dockerContainer.State{Status: dockerContainer.StateRunning, Running: true})
	exited := containerfixture.WithContainerState(dockerContainer.State{Status: dockerContainer.StateExited})
	watchtower := func(scope string) containerfixture.Update {
		containerLabels := map[string]string{labels.Watchtower: "true"}
		if scope != "" {
			containerLabels[labels.Scope] = scope
		}

		return containerfixture.WithLabels(containerLabels)
	}

	withPolicy := func(name dockerContainer.RestartPolicyMode) containerfixture.Update {
		return func(info *dockerContainer.InspectResponse, _ *dockerImage.InspectResponse) {
			info.HostConfig.RestartPolicy = dockerContainer.RestartPolicy{Name: name}
		}
	}

	const currentID = ContainerID("current")

	replacement := containerfixture.WithLabels(map[string]string{labels.Watchtower: "true", labels.ContainerChain: string(currentID)})

	tests := []struct {
		name      string
		candidate *Container
		scope     string
		want      bool
	}{
		{
			name:      "created Watchtower container in the same scope",
			candidate: MockContainer(containerfixture.WithID("new"), containerfixture.WithName("/watchtower-new"), created, watchtower("")),
			scope:     "",
			want:      true,
		},
		{
			name: "empty scope label matches an unset one",
			candidate: MockContainer(containerfixture.WithID("new"), containerfixture.WithName("/watchtower-new"), created,
				containerfixture.WithLabels(map[string]string{labels.Watchtower: "true", labels.Scope: ""})),
			scope: "",
			want:  true,
		},
		{
			name:      "an unscoped container is in the scope none",
			candidate: MockContainer(containerfixture.WithID("new"), containerfixture.WithName("/watchtower-new"), created, watchtower("")),
			scope:     labels.NoScope,
			want:      true,
		},
		{
			name:      "created Watchtower container in a named scope",
			candidate: MockContainer(containerfixture.WithID("new"), containerfixture.WithName("/watchtower-new"), created, watchtower("prod")),
			scope:     "prod",
			want:      true,
		},
		{
			name:      "scoped candidate outside an empty scope",
			candidate: MockContainer(containerfixture.WithID("new"), containerfixture.WithName("/watchtower-new"), created, watchtower("prod")),
			scope:     "",
			want:      false,
		},
		{
			name:      "unscoped candidate outside a named scope",
			candidate: MockContainer(containerfixture.WithID("new"), containerfixture.WithName("/watchtower-new"), created, watchtower("")),
			scope:     "prod",
			want:      false,
		},
		{
			name: "replacement of the current container outside the scope",
			candidate: MockContainer(containerfixture.WithID("new"), containerfixture.WithName("/watchtower-new"), created,
				containerfixture.WithLabels(map[string]string{labels.Watchtower: "true", labels.ContainerChain: "older," + string(currentID)})),
			scope: "prod",
			want:  true,
		},
		{
			name: "exited replacement of the current container that Docker restarts",
			candidate: MockContainer(containerfixture.WithID("new"), containerfixture.WithName("/watchtower"), exited, replacement,
				withPolicy(dockerContainer.RestartPolicyUnlessStopped)),
			scope: "",
			want:  true,
		},
		{
			// An instance that gives up on an error disables its own restarts.
			name: "exited replacement of the current container that Docker leaves stopped",
			candidate: MockContainer(containerfixture.WithID("new"), containerfixture.WithName("/watchtower"), exited, replacement,
				withPolicy(dockerContainer.RestartPolicyDisabled)),
			scope: "",
			want:  false,
		},
		{
			name: "running replacement of the current container",
			candidate: MockContainer(containerfixture.WithID("new"), containerfixture.WithName("/watchtower"), running, replacement,
				withPolicy(dockerContainer.RestartPolicyUnlessStopped)),
			scope: "",
			want:  false,
		},
		{
			name: "exited Watchtower container in the same scope",
			candidate: MockContainer(containerfixture.WithID("new"), containerfixture.WithName("/watchtower-new"), exited, watchtower(""),
				withPolicy(dockerContainer.RestartPolicyUnlessStopped)),
			scope: "",
			want:  false,
		},
		{
			name:      "not created",
			candidate: MockContainer(containerfixture.WithID("new"), containerfixture.WithName("/watchtower-new"), running, watchtower("")),
			scope:     "",
			want:      false,
		},
		{
			name: "not a Watchtower container",
			candidate: MockContainer(containerfixture.WithID("new"), containerfixture.WithName("/app"), created,
				containerfixture.WithLabels(map[string]string{})),
			scope: "",
			want:  false,
		},
		{
			// An orchestrator left created by a failed start would hand the
			// self-update over again if recovery started it.
			name: "created ephemeral orchestrator",
			candidate: MockContainer(containerfixture.WithID("orchestrator"), containerfixture.WithName("/watchtower-orchestrator-current"), created,
				containerfixture.WithLabels(map[string]string{labels.Watchtower: "true", labels.EphemeralOrchestrator: "true"})),
			scope: "",
			want:  false,
		},
		{
			name: "renamed predecessor",
			candidate: MockContainer(containerfixture.WithID("old"), containerfixture.WithName("/watchtower-old-abc123"), created,
				watchtower("")),
			scope: "",
			want:  false,
		},
		{
			name:      "the current container",
			candidate: MockContainer(containerfixture.WithID(string(currentID)), containerfixture.WithName("/watchtower"), created, watchtower("")),
			scope:     "",
			want:      false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			assert.Equal(t, tt.want, IsOrphanedReplacement(tt.candidate, currentID, tt.scope))
		})
	}
}

// TestContainer_SetLabel verifies that SetLabel writes and overwrites labels,
// creating the labels map when needed, and that DeleteLabel removes labels, with
// both doing nothing when the container info is missing.
func TestContainer_SetLabel(t *testing.T) {
	t.Parallel()

	t.Run("writes a config label", func(t *testing.T) {
		t.Parallel()

		c := MockContainer()
		c.SetLabel(labels.GitRepo, "https://github.com/org/app.git")

		value, ok := c.GetLabel(labels.GitRepo)
		assert.True(t, ok)
		assert.Equal(t, "https://github.com/org/app.git", value)
	})

	t.Run("overwrites an existing label", func(t *testing.T) {
		t.Parallel()

		c := MockContainer(containerfixture.WithLabels(map[string]string{labels.GitRepo: "old"}))
		c.SetLabel(labels.GitRepo, "new")

		value, ok := c.GetLabel(labels.GitRepo)
		assert.True(t, ok)
		assert.Equal(t, "new", value)
	})

	t.Run("creates the labels map when it is nil", func(t *testing.T) {
		t.Parallel()

		c := MockContainer()
		c.containerInfo.Config.Labels = nil
		c.SetLabel(labels.GitRef, "main")

		assert.Equal(t, "main", c.containerInfo.Config.Labels[labels.GitRef])
	})

	t.Run("is a no-op for a nil receiver or empty key", func(t *testing.T) {
		t.Parallel()

		var c *Container
		c.SetLabel(labels.GitRepo, "https://github.com/org/app.git")

		c = MockContainer()
		c.SetLabel("", "value")
		assert.NotContains(t, c.containerInfo.Config.Labels, "")
	})

	t.Run("removes an existing label", func(t *testing.T) {
		t.Parallel()

		c := MockContainer()
		c.SetLabel(labels.GitLastTag, "v1")
		c.DeleteLabel(labels.GitLastTag)
		_, ok := c.GetLabel(labels.GitLastTag)
		assert.False(t, ok)
	})

	t.Run("is a no-op when container info or config is missing", func(t *testing.T) {
		t.Parallel()

		c := MockContainer()
		c.containerInfo.Config = nil

		assert.NotPanics(t, func() { c.SetLabel(labels.GitRepo, "https://github.com/org/app.git") })

		c = MockContainer()
		c.containerInfo = nil

		assert.NotPanics(t, func() { c.SetLabel(labels.GitRepo, "https://github.com/org/app.git") })
	})
}

// TestContainer_RequiresImageSignature verifies how the require-image-signature
// label combines with the option. Either one turns the requirement on, and
// the label decides alone only when labels take precedence.
func TestContainer_RequiresImageSignature(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		label  string
		policy updateConfig.Policy
		want   bool
	}{
		"neither":                       {},
		"option":                        {policy: updateConfig.Policy{RequireImageSignature: true}, want: true},
		"label":                         {label: "true", want: true},
		"label off under the option":    {label: "false", policy: updateConfig.Policy{RequireImageSignature: true}, want: true},
		"label off with precedence":     {label: "false", policy: updateConfig.Policy{RequireImageSignature: true, LabelPrecedence: true}},
		"label on with precedence":      {label: "true", policy: updateConfig.Policy{LabelPrecedence: true}, want: true},
		"invalid label uses the option": {label: "maybe", policy: updateConfig.Policy{RequireImageSignature: true}, want: true},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			containerLabels := map[string]string{}
			if test.label != "" {
				containerLabels[labels.RequireImageSignature] = test.label
			}

			c := MockContainer(containerfixture.WithLabels(containerLabels))

			assert.Equal(t, test.want, c.RequiresImageSignature(test.policy))
		})
	}
}
