package notify

import (
	"io"
	"sync"
	"testing"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nicholas-fedor/watchtower/internal/container"
	"github.com/nicholas-fedor/watchtower/internal/container/labels"
	"github.com/nicholas-fedor/watchtower/internal/observability/notify/format"
	"github.com/nicholas-fedor/watchtower/internal/testutil/containerfixture"
	"github.com/nicholas-fedor/watchtower/internal/testutil/modelfixture"
)

// labeledContainer returns a container with a name and labels.
func labeledContainer(name string, containerLabels map[string]string) *container.Container {
	return modelfixture.Container(
		containerfixture.WithName("/"+name),
		containerfixture.WithLabels(containerLabels),
	)
}

// TestRun_EventFieldMapPreservesLargeIntegers ensures large integer fields such as
// removed_orchestrators render exactly without float precision loss or scientific notation.
func TestRun_EventFieldMapPreservesLargeIntegers(t *testing.T) {
	t.Parallel()

	root := zerolog.New(io.Discard).Level(zerolog.TraceLevel).With().Timestamp().Logger()
	n := createTestNotifier(
		t,
		newTestLogger(t),
		[]string{},
		zerolog.TraceLevel,
		true,
		format.StaticData{},
		0,
	)
	n.RegisterHook(&root)
	n.StartNotification()

	// Value exceeds float64 exact-integer range (2^53) so json.Unmarshal float path would corrupt it.
	const largeCount int64 = 9007199254740993

	root.Info().
		Int64("removed_orchestrators", largeCount).
		Msg("cleanup summary")

	entries := queuedEntries(t, n)

	require.Len(t, entries, 1)
	require.NotNil(t, entries[0].Data)

	got, ok := entries[0].Data["removed_orchestrators"].(int64)
	require.True(t, ok, "removed_orchestrators must be int64, got %T", entries[0].Data["removed_orchestrators"])
	require.Equal(t, largeCount, got)

	// Template must render the exact decimal digits (no scientific notation).
	const tpl = `{{ range .Entries }}{{ index .Data "removed_orchestrators" }}{{ end }}`

	log := newTestLogger(t)

	tmpl, err := format.New(log, tpl, false)
	require.NoError(t, err)

	rendered, err := tmpl.Render(log, format.Data{Entries: entries})
	require.NoError(t, err)
	require.Equal(t, "9007199254740993", rendered)

	n.Close()
}

// TestRun_EventFieldMapPreservesApplicationFields verifies eventFieldMap through
// the notification emission path: a known application field on a zerolog event
// is retained on the entry's Data. Guards against silent drops when
// parsing Event.buf fails (fail-closed would leave the queue empty).
func TestRun_EventFieldMapPreservesApplicationFields(t *testing.T) {
	t.Parallel()

	root := zerolog.New(io.Discard).Level(zerolog.TraceLevel).With().Timestamp().Logger()
	n := createTestNotifier(
		t,
		newTestLogger(t),
		[]string{},
		zerolog.TraceLevel,
		true,
		format.StaticData{},
		0,
	)
	n.RegisterHook(&root)
	n.StartNotification()

	const (
		wantContainer = "app-container-1"
		wantImage     = "nginx:latest"
		wantMsg       = "Found new image"
	)

	root.Info().
		Str("container", wantContainer).
		Str("image", wantImage).
		Msg(wantMsg)

	entries := queuedEntries(t, n)

	require.Len(t, entries, 1, "event must be retained when Event.buf parses successfully")
	require.Equal(t, wantMsg, entries[0].Message)
	require.NotNil(t, entries[0].Data, "application fields must populate Data")
	require.Equal(t, wantContainer, entries[0].Data["container"])
	require.Equal(t, wantImage, entries[0].Data["image"])
	// Envelope keys are stripped by eventFieldMap.
	_, hasLevel := entries[0].Data[zerolog.LevelFieldName]
	_, hasTime := entries[0].Data[zerolog.TimestampFieldName]
	_, hasMessage := entries[0].Data[zerolog.MessageFieldName]

	require.False(t, hasLevel)
	require.False(t, hasTime)
	require.False(t, hasMessage)

	n.Close()
}

// TestRun_NotifyNoAndFailClosed verifies loop-prevention and fail-closed field extraction.
func TestRun_NotifyNoAndFailClosed(t *testing.T) {
	t.Parallel()

	n := createTestNotifier(
		t,
		newTestLogger(t),
		[]string{},
		zerolog.TraceLevel,
		true,
		format.StaticData{},
		0,
	)
	// Fail-closed: nil event must not enqueue.
	n.Run(nil, zerolog.InfoLevel, "should not queue")
	require.Empty(t, queuedEntries(t, n))

	// Real zerolog path: notify=no child must not enqueue.
	root := zerolog.New(io.Discard).Level(zerolog.TraceLevel)
	n.RegisterHook(&root)
	// After RegisterHook the worker runs. Still batch via StartNotification.
	n.StartNotification()

	noLog := root.With().Str("notify", "no").Logger()
	noLog.Info().Msg("internal must not notify")

	require.Empty(t, queuedEntries(t, n), "notify=no events must not be queued")

	// Application log without notify=no should enqueue.
	root.Info().Str("container", "c1").Msg("Found new image")

	// Allow hook to run synchronously (hooks run in emitting goroutine).
	count := len(queuedEntries(t, n))
	require.Equal(t, 1, count, "app log without notify=no should queue")

	n.Close()
}

// TestRun_ConcurrentEnqueue verifies concurrent application logs are all queued
// (no global single-flight gate that would drop parallel Runs).
func TestRun_ConcurrentEnqueue(t *testing.T) {
	t.Parallel()

	root := zerolog.New(io.Discard).Level(zerolog.TraceLevel)
	n := createTestNotifier(
		t,
		newTestLogger(t),
		[]string{},
		zerolog.TraceLevel,
		true,
		format.StaticData{},
		0,
	)
	n.RegisterHook(&root)
	n.StartNotification()

	const workers = 32

	var wg sync.WaitGroup
	wg.Add(workers)

	for i := range workers {
		go func(i int) {
			defer wg.Done()

			root.Info().Int("i", i).Msg("concurrent event")
		}(i)
	}

	wg.Wait()

	count := len(queuedEntries(t, n))
	require.Equal(t, workers, count, "every concurrent log must enqueue")

	n.Close()
}

// TestNotifier_Notifies verifies which levels notify about a container. A
// container whose labels set a level follows it, above or below the
// notifications-level configuration option. Every other container follows the
// option, as a line about no container does.
func TestNotifier_Notifies(t *testing.T) {
	t.Parallel()

	inspected := func() []*container.Container {
		return []*container.Container{
			labeledContainer("plain", nil),
			labeledContainer("problems-only", map[string]string{labels.NotificationsLevel: "warn"}),
			labeledContainer("verbose", map[string]string{labels.NotificationsLevel: "debug"}),
			labeledContainer("enabled", map[string]string{labels.Notify: "true"}),
			labeledContainer("silent", map[string]string{labels.Notify: "false"}),
		}
	}

	tests := map[string]struct {
		global    zerolog.Level
		container string
		level     zerolog.Level
		want      bool
	}{
		"a container without labels follows the option": {
			global: zerolog.InfoLevel, container: "plain", level: zerolog.InfoLevel, want: true,
		},
		"a container without labels stays below the option": {
			global: zerolog.WarnLevel, container: "plain", level: zerolog.InfoLevel, want: false,
		},
		"a container that was not inspected follows the option": {
			global: zerolog.WarnLevel, container: "unknown", level: zerolog.WarnLevel, want: true,
		},
		"no container follows the option": {
			global: zerolog.ErrorLevel, container: "", level: zerolog.WarnLevel, want: false,
		},
		"a higher label holds back an update": {
			global: zerolog.InfoLevel, container: "problems-only", level: zerolog.InfoLevel, want: false,
		},
		"a higher label lets a warning through": {
			global: zerolog.InfoLevel, container: "problems-only", level: zerolog.WarnLevel, want: true,
		},
		"a lower label notifies below the option": {
			global: zerolog.ErrorLevel, container: "verbose", level: zerolog.DebugLevel, want: true,
		},
		"a lower label stops at its own level": {
			global: zerolog.ErrorLevel, container: "verbose", level: zerolog.TraceLevel, want: false,
		},
		"notify on lets info through an option that holds it back": {
			global: zerolog.FatalLevel, container: "enabled", level: zerolog.InfoLevel, want: true,
		},
		"notify on stops below info": {
			global: zerolog.DebugLevel, container: "enabled", level: zerolog.DebugLevel, want: false,
		},
		"notify off holds back a failure": {
			global: zerolog.InfoLevel, container: "silent", level: zerolog.ErrorLevel, want: false,
		},
		"notify off holds back a panic": {
			global: zerolog.TraceLevel, container: "silent", level: zerolog.PanicLevel, want: false,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			n := createTestNotifier(t, newTestLogger(t), []string{}, test.global, false, format.StaticData{}, 0)
			t.Cleanup(n.Close)

			for _, c := range inspected() {
				n.SetContainerLevel(c)
			}

			assert.Equal(t, test.want, n.Notifies(test.container, test.level))
		})
	}
}

// TestNotifier_SetContainerLevel verifies that a container follows the
// notifications-level configuration option until it is inspected, and that
// each inspect replaces its level. The inspect of another container leaves it
// as it is.
func TestNotifier_SetContainerLevel(t *testing.T) {
	t.Parallel()

	n := createTestNotifier(t, newTestLogger(t), []string{}, zerolog.WarnLevel, true, format.StaticData{}, 0)
	t.Cleanup(n.Close)

	assert.False(t, n.Notifies("app", zerolog.InfoLevel), "before an inspect")

	n.SetContainerLevel(labeledContainer("app", map[string]string{labels.Notify: "true"}))
	assert.True(t, n.Notifies("app", zerolog.InfoLevel), "after an inspect with the label")

	n.SetContainerLevel(labeledContainer("other", map[string]string{labels.Notify: "false"}))
	assert.True(t, n.Notifies("app", zerolog.InfoLevel), "after the inspect of another container")

	n.SetContainerLevel(labeledContainer("app", nil))
	assert.False(t, n.Notifies("app", zerolog.InfoLevel), "after an inspect without the label")
	assert.Equal(t, zerolog.WarnLevel, n.levels.floor(zerolog.WarnLevel), "the lowest level in use")
}

// TestNotifier_SetContainerLevel_renamed verifies that a container that an
// interrupted update left renamed also sets the level of the name it had
// before. A container that took the name decides its level instead, also when
// its labels set none.
func TestNotifier_SetContainerLevel_renamed(t *testing.T) {
	t.Parallel()

	const id = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

	tests := map[string]struct {
		current string
		ownName string
	}{
		"a replaced container":              {current: "/app-replaced-0123456789ab", ownName: "app"},
		"a stopped replaced container":      {current: "/app-replaced-stopped-0123456789ab", ownName: "app"},
		"a Watchtower container's old name": {current: "/watchtower-old-0123456789ab-watchtower", ownName: "watchtower"},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			silent := modelfixture.Container(
				containerfixture.WithID(id),
				containerfixture.WithName(test.current),
				containerfixture.WithLabels(map[string]string{labels.Notify: "false"}),
			)

			n := createTestNotifier(t, newTestLogger(t), []string{}, zerolog.InfoLevel, true, format.StaticData{}, 0)
			t.Cleanup(n.Close)

			n.SetContainerLevel(silent)
			assert.False(t, n.Notifies(silent.Name(), zerolog.ErrorLevel), "the current name")
			assert.False(t, n.Notifies(test.ownName, zerolog.ErrorLevel), "the name before the update")

			n.SetContainerLevel(labeledContainer(test.ownName, map[string]string{labels.Notify: "true"}))
			n.SetContainerLevel(silent)
			assert.True(t, n.Notifies(test.ownName, zerolog.InfoLevel), "after a container with a level took the name")

			n.SetContainerLevel(labeledContainer(test.ownName, nil))
			n.SetContainerLevel(silent)
			assert.True(t, n.Notifies(test.ownName, zerolog.InfoLevel), "after a container without a level took the name")
		})
	}
}

// TestNotifier_SetContainerLevel_unnamed verifies that the labels of a
// container without a name don't set a level. A level under the empty name
// would apply to every line that is about no container.
func TestNotifier_SetContainerLevel_unnamed(t *testing.T) {
	t.Parallel()

	n := createTestNotifier(t, newTestLogger(t), []string{}, zerolog.InfoLevel, true, format.StaticData{}, 0)
	t.Cleanup(n.Close)

	n.SetContainerLevel(labeledContainer("", map[string]string{labels.Notify: "false"}))

	assert.True(t, n.Notifies("", zerolog.InfoLevel))
}

// TestNotifier_SetContainerLevel_expiry verifies how long a level lasts
// without another inspect of its container. It lasts through the session that
// inspected the container, which covers a container that an update stopped or
// failed to start. It also lasts into the next session, which has yet to
// inspect its containers when it starts. The session after that one removes
// it, since the container is gone, and the lowest level in use rises again.
func TestNotifier_SetContainerLevel_expiry(t *testing.T) {
	t.Parallel()

	n := createTestNotifier(t, newTestLogger(t), []string{}, zerolog.WarnLevel, true, format.StaticData{}, 0)
	t.Cleanup(n.Close)

	startSession := func() {
		_, end := n.StartSessionNotification()
		end()
	}

	startSession()
	n.SetContainerLevel(labeledContainer("removed", map[string]string{labels.Notify: "true"}))
	n.SetContainerLevel(labeledContainer("kept", map[string]string{labels.Notify: "false"}))
	assert.True(t, n.Notifies("removed", zerolog.InfoLevel), "during the session that inspected it")
	assert.Equal(t, zerolog.InfoLevel, n.levels.floor(zerolog.WarnLevel))

	startSession()
	n.SetContainerLevel(labeledContainer("kept", map[string]string{labels.Notify: "false"}))
	assert.True(t, n.Notifies("removed", zerolog.InfoLevel), "during the next session")
	assert.Equal(t, zerolog.InfoLevel, n.levels.floor(zerolog.WarnLevel))

	startSession()
	assert.False(t, n.Notifies("removed", zerolog.InfoLevel), "after a session without an inspect")
	assert.False(t, n.Notifies("kept", zerolog.ErrorLevel), "a container that each session inspects")
	assert.Equal(t, zerolog.WarnLevel, n.levels.floor(zerolog.WarnLevel))
}

// TestNotifier_SetContainerLevel_invalidLabel verifies that the warning about
// a label value that cannot be parsed follows the level of the labels it
// belongs to. An earlier container of the same name can have recorded another
// level, which must not decide for the warning.
func TestNotifier_SetContainerLevel_invalidLabel(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		global zerolog.Level
		// earlier holds the labels of the container that was inspected
		// first. Nil inspects none.
		earlier map[string]string
		labels  map[string]string
		want    []string
	}{
		"the valid label lets the warning through": {
			global: zerolog.FatalLevel,
			labels: map[string]string{labels.Notify: "true", labels.NotificationsLevel: "loud"},
			want:   []string{"Ignoring invalid notifications-level label"},
		},
		"the option decides after a container with notifications off": {
			global:  zerolog.WarnLevel,
			earlier: map[string]string{labels.Notify: "false"},
			labels:  map[string]string{labels.Notify: "maybe"},
			want:    []string{"Ignoring invalid notify label"},
		},
		"the option decides after a container with notifications on": {
			global:  zerolog.ErrorLevel,
			earlier: map[string]string{labels.Notify: "true"},
			labels:  map[string]string{labels.Notify: "maybe"},
			want:    []string{},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			n := createTestNotifier(t, newTestLogger(t), []string{}, test.global, true, format.StaticData{}, 0)
			t.Cleanup(n.Close)

			root := zerolog.New(io.Discard).Level(zerolog.TraceLevel).With().Timestamp().Logger().Hook(n)

			// inspected builds a container that logs through the hooked
			// logger. Each has its own ID, since a label value is warned
			// about once for each container ID.
			inspected := func(containerLabels map[string]string) *container.Container {
				info, _ := containerfixture.Inspect(
					containerfixture.WithName("/app"),
					containerfixture.WithID(containerfixture.RandomID()),
					containerfixture.WithLabels(containerLabels),
				)

				return container.NewContainer(&root, info, nil)
			}

			if test.earlier != nil {
				n.SetContainerLevel(inspected(test.earlier))
			}

			n.SetContainerLevel(inspected(test.labels))

			entries := queuedEntries(t, n)
			queued := make([]string, 0, len(entries))

			for _, entry := range entries {
				queued = append(queued, entry.Message)
			}

			assert.Equal(t, test.want, queued)
		})
	}
}

// TestRun_containerLevel verifies that the hook queues a line about a
// container at that container's notification level. It covers a line the
// notifications-level configuration option alone would drop and one it alone
// would keep.
func TestRun_containerLevel(t *testing.T) {
	t.Parallel()

	root := zerolog.New(io.Discard).Level(zerolog.TraceLevel).With().Timestamp().Logger()
	n := createTestNotifier(t, newTestLogger(t), []string{}, zerolog.WarnLevel, true, format.StaticData{}, 0)
	t.Cleanup(n.Close)

	n.RegisterHook(&root)
	n.StartNotification()

	n.SetContainerLevel(labeledContainer("plain", nil))
	n.SetContainerLevel(labeledContainer("enabled", map[string]string{labels.Notify: "true"}))
	n.SetContainerLevel(labeledContainer("failures-only", map[string]string{labels.NotificationsLevel: "error"}))
	n.SetContainerLevel(labeledContainer("silent", map[string]string{labels.Notify: "false"}))

	root.Info().Str("container", "plain").Msg("plain info")
	root.Warn().Str("container", "plain").Msg("plain warn")
	root.Debug().Str("container", "enabled").Msg("enabled debug")
	root.Info().Str("container", "enabled").Msg("enabled info")
	root.Info().Str("container_name", "enabled").Msg("enabled cleanup")
	root.Warn().Str("container", "failures-only").Msg("failures-only warn")
	root.Error().Str("container", "failures-only").Msg("failures-only error")
	root.Error().Str("container", "silent").Msg("silent error")
	root.Info().Msg("no container info")
	root.Warn().Msg("no container warn")

	entries := queuedEntries(t, n)
	queued := make([]string, 0, len(entries))

	for _, entry := range entries {
		queued = append(queued, entry.Message)
	}

	assert.Equal(t, []string{
		"plain warn",
		"enabled info",
		"enabled cleanup",
		"failures-only error",
		"no container warn",
	}, queued)
}

// TestRun_containerLevel_session verifies a session's notification in log
// mode with a quiet container. The message leaves out the lines below that
// container's level. A session without any other line doesn't send a
// message.
func TestRun_containerLevel_session(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		// logs writes the session's log lines after its containers are
		// inspected.
		logs func(log *zerolog.Logger)
		want []string
	}{
		"quiet and other containers update": {
			logs: func(log *zerolog.Logger) {
				log.Info().Str("container", "quiet").Msg("Quiet container updated")
				log.Info().Str("container", "other").Msg("Other container updated")
			},
			want: []string{"Other container updated | container=other "},
		},
		"quiet container fails": {
			logs: func(log *zerolog.Logger) {
				log.Info().Str("container", "quiet").Msg("Quiet container updated")
				log.Error().Str("container", "quiet").Msg("Quiet container failed")
			},
			want: []string{"Quiet container failed | container=quiet "},
		},
		"only the quiet container updates": {
			logs: func(log *zerolog.Logger) {
				log.Info().Str("container", "quiet").Msg("Quiet container updated")
			},
			want: nil,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			n := createTestNotifier(t, newTestLogger(t), []string{}, zerolog.InfoLevel, true, format.StaticData{}, 0)
			t.Cleanup(n.Close)

			// The hook is attached without the goroutine that sends messages.
			// That goroutine would take the rendered messages before the test
			// reads them.
			root := zerolog.New(io.Discard).Level(zerolog.TraceLevel).With().Timestamp().Logger().Hook(n)

			_, end := n.StartSessionNotification()

			n.SetContainerLevel(labeledContainer("quiet", map[string]string{labels.NotificationsLevel: "warn"}))
			n.SetContainerLevel(labeledContainer("other", nil))

			test.logs(&root)
			end()

			assert.Equal(t, test.want, sentMessages(n))
		})
	}
}
