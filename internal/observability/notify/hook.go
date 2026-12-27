package notify

import (
	"maps"
	"sync"

	"github.com/rs/zerolog"

	"github.com/nicholas-fedor/watchtower/internal/container"
	"github.com/nicholas-fedor/watchtower/internal/observability/notify/format"
)

// containerLevels holds the notification levels that container labels set.
type containerLevels struct {
	// byName maps the name of each inspected container to its level.
	byName map[string]containerLevel
	// session counts the update sessions that have started.
	session uint64
	// mu guards the other fields.
	mu sync.RWMutex
	// lowest is the lowest level that labels set in byName. It has no meaning
	// while byName is empty.
	lowest zerolog.Level
}

// containerLevel is the notification level of an inspected container.
type containerLevel struct {
	// session is the count of started update sessions when the container was
	// last inspected.
	session uint64
	// level is the lowest level at which Watchtower notifies about the
	// container. It has no meaning when the labels set none.
	level zerolog.Level
	// set is true when the container's labels set the level.
	set bool
}

// Run implements the [zerolog.Hook] interface for *Notifier.
//
// It queues or immediately sends log events as notifications.
//
// Loop prevention:
//   - Events carrying notify=no (including all localLog output) are ignored before
//     the queue is locked, so nested localLog calls never re-enter the queue.
//   - If field extraction fails (nil or unparseable event buffer), the event is
//     fail-closed and not queued. This never risks missing notify=no and looping.
//
// Concurrent application log events are allowed. entriesMutex serializes queue
// access only. sendEntries and debug logging run after unlock so the lock is never
// held across template work or re-entrant hook paths that would deadlock.
//
// An event about a container is ignored below that container's notification
// level. Any other event is ignored below the notifications-level
// configuration option.
//
// Only zerolog events on the hooked process logger are captured. Domain producers
// such as the container client ("Found new image") and image cleanup ("Removing image")
// log through the process logger so log-mode notifications receive them. Report-mode
// notifications (--notification-report) render from the session report.
//
// Parameters:
//   - event: Zerolog event (fields are read from the in-progress JSON buffer).
//   - level: Event level.
//   - message: Log message.
func (n *Notifier) Run(event *zerolog.Event, level zerolog.Level, message string) {
	if n.closed.Load() {
		return
	}

	// No event below the lowest level in use can notify, so its fields are
	// not read (zerolog: higher ordinal is more severe).
	minimum, saved := container.NotificationLevelFromContext(event.GetCtx(), n.logLevel)
	if !saved {
		minimum = n.levels.floor(n.logLevel)
	}

	if level < minimum {
		return
	}

	// Fail-closed: if we cannot parse fields, we cannot prove notify!=no, so skip queueing.
	// Done before entriesMutex so nested localLog hooks never contend with a held lock.
	fields, timestamp, ok := eventFieldMap(event)
	if !ok {
		// Emit a warning only on the first extraction failure to aid debugging
		// without flooding logs on every subsequent malformed event.
		n.extractWarnOnce.Do(func() {
			n.ll().Warn().
				Msg("Failed to extract fields from log event; notification queueing skipped for this event")
		})

		return
	}

	notify, has := fields["notify"].(string)
	if has && notify == "no" {
		return // Skip non-notify entries (loop prevention).
	}
	// notify is an internal control field, not template data.
	delete(fields, "notify")

	if !saved && !n.Notifies(entryContainer(fields), level) {
		return
	}

	entry := &format.Entry{
		Message: message,
		Data:    fields,
		Time:    timestamp,
		Level:   format.LevelString(level),
	}

	// Hold the mutex only for queue mutation. Log and send outside the lock.
	// Concurrent Runs from different goroutines are fine — they serialize here only.
	n.entriesMutex.Lock()
	batching := n.batch != nil

	var entriesCount int

	if batching {
		n.batch.entries = append(n.batch.entries, entry)
		entriesCount = len(n.batch.entries)
	}
	n.entriesMutex.Unlock()

	if batching {
		// Name the field entry_level. Zerolog reserves level for event severity.
		// Using Str("level", ...) would overwrite Debug or Info in logfmt output.
		n.ll().Debug().
			Str("message", entry.Message).
			Str("entry_level", entry.Level).
			Int("entries_count", entriesCount).
			Bool("legacy_template", n.template.Legacy()).
			Msg("Log entry queued for batching")

		return
	}

	// Same entry_level naming as the batching path above.
	n.ll().Debug().
		Str("message", entry.Message).
		Str("entry_level", entry.Level).
		Bool("legacy_template", n.template.Legacy()).
		Msg("Log entry sent immediately (not batching)")
	n.sendEntries([]*format.Entry{entry}, nil)
}

// SetContainerLevel records the notification level that a container's labels
// set.
//
// A container without such labels follows the notifications-level
// configuration option. The level lasts until the container is inspected
// again. Without another inspect, the second update session to start after
// this one removes it.
//
// A container that an interrupted update left renamed also sets the level of
// the name it had before, unless another container has that name.
//
// Parameters:
//   - c: A container the Docker client has just inspected.
func (n *Notifier) SetContainerLevel(c *container.Container) {
	// A level under the empty name would apply to every line that is about
	// no container.
	name := c.Name()
	if name == "" {
		return
	}

	level, set, logInvalid := c.NotificationLevel()
	if set {
		n.levels.record(name, level)
	} else {
		n.levels.recordUnset(name)
	}

	// Recovery logs about a renamed container under the name it had before.
	formerName, renamed := c.NameBeforeReplacement()
	if !renamed {
		formerName, renamed = c.NameBeforeSelfUpdate()
	}

	if set && renamed {
		n.levels.recordFormer(formerName, level)
	}

	// A warning about the labels is a line about the container, which the
	// level recorded above now decides.
	logInvalid()
}

// Notifies reports whether Watchtower notifies about a log line or an update
// result of a container at a level.
//
// A container's labels can set its own notification level. Any other
// container follows the notifications-level configuration option, as a line
// about no container does.
//
// Parameters:
//   - containerName: Name of the container. Empty for no container.
//   - level: Level of the line or result.
//
// Returns:
//   - bool: True when the level is at or above the level that applies to the
//     container.
func (n *Notifier) Notifies(containerName string, level zerolog.Level) bool {
	if own, set := n.levels.level(containerName); set {
		return level >= own
	}

	return level >= n.logLevel
}

// floor returns the lowest level at which anything notifies.
//
// Parameters:
//   - global: The notifications-level configuration option.
//
// Returns:
//   - zerolog.Level: The lower of that option and the lowest container
//     level.
func (l *containerLevels) floor(global zerolog.Level) zerolog.Level {
	l.mu.RLock()
	defer l.mu.RUnlock()

	if len(l.byName) == 0 {
		return global
	}

	return min(global, l.lowest)
}

// level returns the level that a container's labels set.
//
// Parameters:
//   - name: Name of the container.
//
// Returns:
//   - zerolog.Level: The container's level.
//   - bool: False when the container's labels don't set a level or Watchtower
//     hasn't inspected it.
func (l *containerLevels) level(name string) (zerolog.Level, bool) {
	l.mu.RLock()
	defer l.mu.RUnlock()

	own := l.byName[name]

	return own.level, own.set
}

// record sets the level of a container that was just inspected.
//
// Parameters:
//   - name: Name of the container.
//   - level: The level its labels set.
func (l *containerLevels) record(name string, level zerolog.Level) {
	l.mu.Lock()
	defer l.mu.Unlock()

	l.put(name, containerLevel{session: l.session, level: level, set: true})
}

// recordUnset records an inspected container whose labels don't set a level.
//
// Parameters:
//   - name: Name of the container.
func (l *containerLevels) recordUnset(name string) {
	l.mu.Lock()
	defer l.mu.Unlock()

	l.put(name, containerLevel{session: l.session, level: zerolog.NoLevel, set: false})
}

// recordFormer sets the level of the name a renamed container had before. It
// does nothing when an inspected container has that name.
//
// Parameters:
//   - name: The name the container had before.
//   - level: The level its labels set.
func (l *containerLevels) recordFormer(name string, level zerolog.Level) {
	l.mu.Lock()
	defer l.mu.Unlock()

	if _, taken := l.byName[name]; !taken {
		l.put(name, containerLevel{session: l.session, level: level, set: true})
	}
}

// startSession counts an update session and removes the levels of the
// containers that were last inspected before the session that preceded it.
func (l *containerLevels) startSession() {
	l.mu.Lock()
	defer l.mu.Unlock()

	l.session++

	// A session inspects every running container, which renews the level of
	// each one. A level that the session before this one did not renew
	// belongs to a container that is gone. The levels it did renew stay
	// until this session has inspected its own containers.
	maps.DeleteFunc(l.byName, func(_ string, own containerLevel) bool {
		return own.session+1 < l.session
	})
	l.updateLowest()
}

// put stores the entry of a name. The caller holds the lock.
//
// Parameters:
//   - name: Name of the container.
//   - own: The container's level.
func (l *containerLevels) put(name string, own containerLevel) {
	if l.byName == nil {
		l.byName = map[string]containerLevel{}
	}

	l.byName[name] = own
	l.updateLowest()
}

// updateLowest sets the lowest level that labels set. The caller holds the
// lock.
func (l *containerLevels) updateLowest() {
	l.lowest = zerolog.Disabled

	for _, own := range l.byName {
		if own.set {
			l.lowest = min(l.lowest, own.level)
		}
	}
}
