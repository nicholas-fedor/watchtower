---
title: General Notification Settings
weight: 2
---
This page explains which events Watchtower notifies about. [Notifications](../../configuration/notifications/) lists all configuration options.

## Level

The [`notifications-level`](../../configuration/notifications/#notifications-level) configuration option sets the lowest level at which Watchtower sends a notification. The default is `info`.

Watchtower doesn't notify about lines that it doesn't log, so a level of `debug` or `trace` needs the [log level](../../configuration/logging-and-output/#maximum-log-level) set that low as well.

By default, a notification lists the log lines at this level or higher. With `warn`, an update doesn't notify, while a warning or a failed update does.

With the [`notification-report`](../../configuration/notifications/#notification-report) configuration option, Watchtower sends the report of each update session instead. Each container's result in the report has a level:

| Result of a container                      | Level |
|--------------------------------------------|-------|
| Updated or restarted                       | info  |
| Newer image available in monitor-only mode | info  |
| Skipped during its update cooldown         | info  |
| Update failed                              | error |

Watchtower sends the report when a result meets the notifications level. Without [container labels](#container-labels), this has the following effects:

- With `warn` or `error`, it sends a report for a session with a failed update or for one that ended in an error.
- With `fatal` or `panic`, it doesn't send a report.
- A session without results sends its report at `info` or lower. The [`notification-report-skip-unchanged`](../../configuration/notifications/#notification-report-skip-unchanged) configuration option turns that report off.

A label can set a level for one container, which then decides for that container's results. A container with the `com.centurylinklabs.watchtower.notify` label set to `true` can cause a report even with `fatal`.

## Split by container

By default, one notification covers a whole update session. With the [`notification-split-by-container`](../../configuration/notifications/#notification-split-by-container) configuration option, Watchtower sends one for each of these containers:

- an updated or restarted container
- a container whose update failed
- a monitor-only container with a newer image
- a container skipped during its update cooldown

A session without any of these containers doesn't send a report, unless it ended in an error.

Watchtower sends the remaining messages, such as a failed update check, in separate notifications without a report. A [report template](../templates/#report-templates) has to print `.Entries` to show them.

## Container labels

These labels change how Watchtower notifies about the container that has them.

| Label                                                | Values            | Effect                                                                                                                                   |
|------------------------------------------------------|-------------------|------------------------------------------------------------------------------------------------------------------------------------------|
| `com.centurylinklabs.watchtower.notifications-level` | a [level](#level) | Overrides the notifications level for this container.                                                                                  |
| `com.centurylinklabs.watchtower.notify`              | `true` / `false`  | `false` turns off every notification about this container. `true` notifies about it from `info` up, whatever the notifications level is. |

- A `notify` label of `false` wins over a level label.
- With a `notify` label of `true`, a level label sets the level in place of `info`.
- A message that isn't about a container, such as the startup message, follows the notifications level.
- Watchtower ignores a label value that isn't valid and logs a warning.
- A label on the container overrides the same label of its image.

The labels don't change Watchtower's log, its metrics, or the HTTP API.

### Quiet updates

To keep a container updating without a notification for each update, raise its level to `warn`. Watchtower still notifies when the container's update fails.

```yaml {filename="docker-compose.yml"}
services:
    app:
        image: ghcr.io/example/app:latest
        labels:
            - com.centurylinklabs.watchtower.notifications-level=warn
```

A `notify` label of `false` goes further and also holds back a failed update.

### Selected containers

To limit notifications to some containers, set the notifications level to `fatal` and enable those containers by label.

```yaml {filename="docker-compose.yml"}
services:
    watchtower:
        image: nickfedor/watchtower
        volumes:
            - /var/run/docker.sock:/var/run/docker.sock
        environment:
            - WATCHTOWER_NOTIFICATIONS_LEVEL=fatal
            - WATCHTOWER_NOTIFICATION_URL=gotify://gotify.example.com/TOKEN

    database:
        image: postgres:17
        labels:
            - com.centurylinklabs.watchtower.notify=true
```

At `fatal`, Watchtower also holds back its own messages, such as the startup message.

### With other notification settings

- **Report notifications.** A report that Watchtower sends because of another container covers the whole session. It also lists a container whose own result stayed below its level.
- **Split notifications.** With the [`notification-split-by-container`](#split-by-container) configuration option, a container gets its own notification when its result meets its level.
