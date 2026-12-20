---
title: General Notification Settings
weight: 2
---
## Level

Sets the lowest level at which Watchtower sends a notification.

```text
            Argument: --notifications-level
Environment Variable: WATCHTOWER_NOTIFICATIONS_LEVEL
                Type: String
             Default: info
```

Possible values: `panic`, `fatal`, `error`, `warn`, `info`, `debug`, `trace`.

Watchtower notifies only about lines that it logs. A level of `debug` or `trace` needs the [log level](../../configuration/logging-and-output/#maximum-log-level) set that low as well.

By default, a notification lists the log lines at this level or higher. With `warn`, an update doesn't notify, while a warning or a failed update does.

With the [`notification-report`](../../configuration/notifications/#notification-report) configuration option, Watchtower sends the report of each update session instead. Each container's result in the report has a level:

| Result of a container                      | Level |
|--------------------------------------------|-------|
| Updated or restarted                       | info  |
| Newer image available in monitor-only mode | info  |
| Skipped during its update cooldown         | info  |
| Update failed                              | error |

Watchtower sends the report when a result is at or above the notifications level:

- With `warn` or `error`, it sends a report only for a session with a failed update or for one that ended in an error. A session that ended in an error reports the containers it got to before the error.
- With `fatal` or `panic`, it doesn't send a report.
- A session without results sends its report at `info` or lower. The [`notification-report-skip-unchanged`](../../configuration/notifications/#notification-report-skip-unchanged) configuration option turns that report off.

These rules apply to the containers without a level of their own. A container's labels can set its level, which then decides for that container's results in place of the notifications level. With `fatal` and a container labeled `com.centurylinklabs.watchtower.notify=true`, an update of that container still sends the report. See [Container Labels](#container-labels).

## Hostname

Custom hostname specified in subject/title.

```text
            Argument: --notifications-hostname
Environment Variable: WATCHTOWER_NOTIFICATIONS_HOSTNAME
                Type: String
             Default: None
```

{{< callout type="info" >}}
This is useful for overriding the operating system hostname.
{{< /callout >}}

## Delay

Delay before sending notifications expressed in seconds. Watchtower exits at startup if the value is negative.

```text
            Argument: --notifications-delay
Environment Variable: WATCHTOWER_NOTIFICATIONS_DELAY
                Type: Integer
             Default: None
```

## Title Tag

Prefix to include in the title.

```text
            Argument: --notification-title-tag
Environment Variable: WATCHTOWER_NOTIFICATION_TITLE_TAG
                Type: String
             Default: None
```

{{< callout type="info" >}}
This is useful when running multiple Watchtower instances.
{{< /callout >}}

## Skip Title

Disable passing the title parameter to notifications.

```text
            Argument: --notification-skip-title
Environment Variable: WATCHTOWER_NOTIFICATION_SKIP_TITLE
                Type: Boolean
             Default: false
```

{{< callout type="info" >}}
- This will not pass a dynamic title override to notification services.
- If no title is configured for the service, it will remove the title altogether.

{{< /callout >}}

## Log Stdout

Enable output from `logger://` Shoutrrr service to stdout.

```text
            Argument: --notification-log-stdout
Environment Variable: WATCHTOWER_NOTIFICATION_LOG_STDOUT
                Type: Boolean
             Default: false
```

{{< callout type="info" >}}
Only the `logger://` output goes to stdout.
Shoutrrr's own messages, such as a warning that a service sends without TLS, go to Watchtower's log at their level.

{{< /callout >}}

## Split by Container

Send a separate notification for each container instead of grouping them.

```text
            Argument: --notification-split-by-container
Environment Variable: WATCHTOWER_NOTIFICATION_SPLIT_BY_CONTAINER
                Type: Boolean
             Default: false
```

{{< callout type="info" >}}
- By default, notifications are grouped for all updated containers in a single session.
- When split notifications is enabled, a separate notification is sent for each of these containers:
    - a container that was updated or restarted
    - a container whose update failed
    - a monitor-only container with a newer image
    - a container skipped during its update cooldown
- Messages that none of these notifications carries are sent after them, one notification per container. A failed update check and a disk-space warning are examples. Messages that name no container are sent together. These notifications carry no report. A [report template](../templates/#report-templates) shows them only if it lists `.Entries`.

{{< /callout >}}

## Container Labels

These labels change how Watchtower notifies about the container that has them.

| Label                                                | Values            | Effect                                                                                                                                   |
|------------------------------------------------------|-------------------|------------------------------------------------------------------------------------------------------------------------------------------|
| `com.centurylinklabs.watchtower.notifications-level` | a [level](#level) | Overrides the notifications level for this container. It can be higher or lower than the level set for Watchtower.                       |
| `com.centurylinklabs.watchtower.notify`              | `true` / `false`  | `false` turns off every notification about this container. `true` notifies about it from `info` up, whatever the notifications level is. |

Watchtower notifies about a log line or a result of a container when its level is at or above that container's level.

- A `notify` label of `false` wins over a level label.
- With a `notify` label of `true`, a level label sets the level in place of `info`.
- A message that isn't about a container, such as the startup message, follows the notifications level.
- Watchtower ignores a label value that isn't valid and logs a warning.
- A container also has the labels of its image, as with every Watchtower label. A label set on the container overrides the same label of the image. To notify about a container whose image has `notify` set to `false`, set the container's `notify` label to `true`.

The labels change notifications only. Watchtower's log, its metrics and the HTTP API still record every update.

### Quiet Updates

To keep a container updating without a notification for each update, raise its level to `warn`. Watchtower still notifies when the container's update fails.

```yaml {filename="docker-compose.yml"}
services:
    app:
        image: ghcr.io/example/app:latest
        labels:
            - com.centurylinklabs.watchtower.notifications-level=warn
```

A `notify` label of `false` goes further and also holds back a failed update.

### Selected Containers Only

To be notified about a few containers only, set the notifications level to `fatal` and enable those containers by label.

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

At `fatal`, Watchtower's own messages are held back as well, such as its startup message.

### With Other Notification Settings

- **Report notifications.** A report that Watchtower sends because of another container covers the whole session. It also lists a container whose own result stayed below its level.
- **Split notifications.** With the [`notification-split-by-container`](#split-by-container) configuration option, a container gets a notification of its own only when its result is at or above its level.
