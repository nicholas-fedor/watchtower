package container

import (
	"context"

	"github.com/rs/zerolog"
)

type notificationLevelKey struct{}

// WithNotificationLevel keeps the initiating container's preference for
// work that can finish after a replacement takes its name. An unset label
// still means the global level, even if the replacement has an override.
func (c *Container) WithNotificationLevel(ctx context.Context) context.Context {
	level, set, _ := c.NotificationLevel()
	if !set {
		level = zerolog.NoLevel
	}

	return context.WithValue(ctx, notificationLevelKey{}, level)
}

// NotificationLevelFromContext returns the level saved by WithNotificationLevel.
// Without a saved preference the notifier looks up the current container by name.
func NotificationLevelFromContext(ctx context.Context, global zerolog.Level) (zerolog.Level, bool) {
	level, saved := ctx.Value(notificationLevelKey{}).(zerolog.Level)
	if level == zerolog.NoLevel {
		level = global
	}

	return level, saved
}
