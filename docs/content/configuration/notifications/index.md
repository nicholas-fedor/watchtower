---
title: Notifications
weight: 12
---
## Notification URL

Sets the [Shoutrrr](https://shoutrrr.nickfedor.com/latest/services/overview/) URLs of the services to notify.

```text
            Argument: --notification-url
Environment Variable: WATCHTOWER_NOTIFICATION_URL
                Type: Comma- or space-separated string list
             Default: None
```

- The value can also be the path of a file with one URL per line. See [Docker Secrets](../../getting-started/docker-secrets/).
- Repeat the argument for more URLs, or list all URLs in one value of the environment variable.

See [Using multiple notification services](../../notifications/introduction/#using-multiple-notification-services) for examples.

## Notification split by container

Sends a separate notification for each container instead of one for each update session.

```text
            Argument: --notification-split-by-container
Environment Variable: WATCHTOWER_NOTIFICATION_SPLIT_BY_CONTAINER
                Type: Boolean
             Default: false
```

See [Split by container](../../notifications/general-settings/#split-by-container) for the containers that get one.

## Notification template

Sets the Go template for notifications, or the name of a [built-in template](../../notifications/templates/).

```text
            Argument: --notification-template
Environment Variable: WATCHTOWER_NOTIFICATION_TEMPLATE
                Type: String
             Default: default-legacy, or default with notification-report
```

## Notification template file

Sets the path of a file with the template. It takes precedence over the [`notification-template`](#notification-template) configuration option.

```text
            Argument: --notification-template-file
Environment Variable: WATCHTOWER_NOTIFICATION_TEMPLATE_FILE
                Type: String
             Default: None
```

## Notification report

Sends a report of each update session instead of its log lines.
See [Report templates](../../notifications/templates/#report-templates).

```text
            Argument: --notification-report
Environment Variable: WATCHTOWER_NOTIFICATION_REPORT
                Type: Boolean
             Default: false
```

## Notification report skip unchanged

Skips the report of an update session in which no container needs a notification.

```text
            Argument: --notification-report-skip-unchanged
Environment Variable: WATCHTOWER_NOTIFICATION_REPORT_SKIP_UNCHANGED
                Type: Boolean
             Default: false
```

{{< callout type="info" >}}
- The containers that need a notification are the ones that [split notifications](../../notifications/general-settings/#split-by-container) sends one for, such as an updated container.
- The option needs the [`notification-report`](#notification-report) configuration option and has no effect with the [`notification-split-by-container`](#notification-split-by-container) configuration option.

{{< /callout >}}

## Notifications level

Sets the lowest level at which Watchtower sends a notification, from `panic`, `fatal`, `error`, `warn`, `info`, `debug`, and `trace`.

```text
            Argument: --notifications-level
Environment Variable: WATCHTOWER_NOTIFICATIONS_LEVEL
                Type: String
             Default: info
```

See [Level](../../notifications/general-settings/#level) for what each level sends and [Container labels](../../notifications/general-settings/#container-labels) for setting it per container.

## Notifications hostname

Sets the host name in notification titles in place of the system's.

```text
            Argument: --notifications-hostname
Environment Variable: WATCHTOWER_NOTIFICATIONS_HOSTNAME
                Type: String
             Default: None
```

## Notifications delay

Sets the number of seconds that Watchtower waits before it sends a notification. Watchtower exits at startup if the value is negative.

```text
            Argument: --notifications-delay
Environment Variable: WATCHTOWER_NOTIFICATIONS_DELAY
                Type: Integer
             Default: None
```

## Notification title tag

Adds a prefix to notification titles, which helps to tell Watchtower instances apart.

```text
            Argument: --notification-title-tag
Environment Variable: WATCHTOWER_NOTIFICATION_TITLE_TAG
                Type: String
             Default: None
```

## Notification skip title

Sends notifications without Watchtower's title. A service then uses its own configured title, if it has one.

```text
            Argument: --notification-skip-title
Environment Variable: WATCHTOWER_NOTIFICATION_SKIP_TITLE
                Type: Boolean
             Default: false
```

## Notification log stdout

Writes the output of Shoutrrr's `logger://` service to stdout instead of stderr.

```text
            Argument: --notification-log-stdout
Environment Variable: WATCHTOWER_NOTIFICATION_LOG_STDOUT
                Type: Boolean
             Default: false
```

## Disable startup message

Turns off the notification that Watchtower sends when it starts.

```text
            Argument: --no-startup-message
Environment Variable: WATCHTOWER_NO_STARTUP_MESSAGE
                Type: Boolean
             Default: false
```

## Deprecated configuration options

{{< callout type="warning" >}}
Watchtower v2 removes these configuration options. Use the [`notification-url`](#notification-url) configuration option instead. The [migration tool](../../notifications/deprecations/migration-tool/) converts your settings.

{{< /callout >}}

### General options

#### Notifications

Sets the notification services to use, from `email`, `gotify`, `msteams`, and `slack`.

```text
            Argument: --notifications, -n
Environment Variable: WATCHTOWER_NOTIFICATIONS
                Type: String (comma-separated or multiple flags)
             Default: None
```

{{< callout type="warning" >}}
Remove a provider from this option when a [notification URL](#notification-url) replaces it. Otherwise, Watchtower sends every notification through both, or doesn't start when that provider's own options are missing.

{{< /callout >}}

### SMTP

#### Email from

The email address that sends the notifications.

```text
            Argument: --notification-email-from
Environment Variable: WATCHTOWER_NOTIFICATION_EMAIL_FROM
                Type: String
             Default: None
```

#### Email to

The email address that receives the notifications.

```text
            Argument: --notification-email-to
Environment Variable: WATCHTOWER_NOTIFICATION_EMAIL_TO
                Type: String
             Default: None
```

#### Email server

The SMTP server (IP or FQDN) to send notifications through.

```text
            Argument: --notification-email-server
Environment Variable: WATCHTOWER_NOTIFICATION_EMAIL_SERVER
                Type: String
             Default: None
```

#### Email server TLS skip verify

Skip verification of the server certificate when using TLS.

```text
            Argument: --notification-email-server-tls-skip-verify
Environment Variable: WATCHTOWER_NOTIFICATION_EMAIL_SERVER_TLS_SKIP_VERIFY
                Type: Boolean
             Default: false
```

#### Email server user

The username for the SMTP server if it requires authentication.

```text
            Argument: --notification-email-server-user
Environment Variable: WATCHTOWER_NOTIFICATION_EMAIL_SERVER_USER
                Type: String
             Default: None
```

#### Email server password

The password for the SMTP server if it requires authentication.

```text
            Argument: --notification-email-server-password
Environment Variable: WATCHTOWER_NOTIFICATION_EMAIL_SERVER_PASSWORD
                Type: String
             Default: None
```

The value can also be the path of a file.

#### Email subject tag

Subject prefix tag for notifications via mail.

```text
            Argument: --notification-email-subjecttag
Environment Variable: WATCHTOWER_NOTIFICATION_EMAIL_SUBJECTTAG
                Type: String
             Default: None
```

Use the [Notification title tag](#notification-title-tag) option instead.

#### Email server port

The port the SMTP server listens on. Watchtower exits at startup if the value is outside 0 to 65535.

```text
            Argument: --notification-email-server-port
Environment Variable: WATCHTOWER_NOTIFICATION_EMAIL_SERVER_PORT
                Type: Integer
             Default: 25
```

#### Email delay

Sets the number of seconds that Watchtower waits before it sends a notification. Watchtower exits at startup if the value is negative.

```text
            Argument: --notification-email-delay
Environment Variable: WATCHTOWER_NOTIFICATION_EMAIL_DELAY
                Type: Integer
             Default: None
```

Use the [Notifications delay](#notifications-delay) option instead.

### Gotify

#### Gotify URL

The URL of the Gotify instance.

```text
            Argument: --notification-gotify-url
Environment Variable: WATCHTOWER_NOTIFICATION_GOTIFY_URL
                Type: String
             Default: None
```

#### Gotify token

Sets the Gotify application token for notifications. Watchtower doesn't start with a client token.

```text
            Argument: --notification-gotify-token
Environment Variable: WATCHTOWER_NOTIFICATION_GOTIFY_TOKEN
                Type: String
             Default: None
```

The value can also be the path of a file.

#### Gotify TLS skip verify

Skip verification of the server certificate when using TLS.

```text
            Argument: --notification-gotify-tls-skip-verify
Environment Variable: WATCHTOWER_NOTIFICATION_GOTIFY_TLS_SKIP_VERIFY
                Type: Boolean
             Default: false
```

### Microsoft Teams

#### Microsoft Teams hook

Sets the Microsoft Teams webhook URL for notifications.

```text
            Argument: --notification-msteams-hook
Environment Variable: WATCHTOWER_NOTIFICATION_MSTEAMS_HOOK_URL
                Type: String
             Default: None
```

{{< callout type="warning" >}}
The value must be the webhook URL of a Power Automate or Azure Logic Apps workflow. Watchtower doesn't start with any other URL, such as a retired Office 365 connector URL on `webhook.office.com`.

{{< /callout >}}

The value can also be the path of a file.

### Slack

#### Slack hook URL

Sets the Slack webhook URL for notifications.

```text
            Argument: --notification-slack-hook-url
Environment Variable: WATCHTOWER_NOTIFICATION_SLACK_HOOK_URL
                Type: String
             Default: None
```

#### Slack identifier

Custom name for the sender of the messages.

```text
            Argument: --notification-slack-identifier
Environment Variable: WATCHTOWER_NOTIFICATION_SLACK_IDENTIFIER
                Type: String
             Default: watchtower
```

In a `slack://` URL, use the `botname` query parameter.

#### Slack channel

Sets the ID of the Slack channel to post to, such as `C0123456789`, in place of the webhook's own.
It needs a legacy custom-integration webhook. Slack ignores it for the webhook of a Slack app, and Watchtower ignores a channel name such as `#ops` with a warning.

```text
            Argument: --notification-slack-channel
Environment Variable: WATCHTOWER_NOTIFICATION_SLACK_CHANNEL
                Type: String
             Default: None
```

The value can also be the path of a file.

#### Slack icon emoji

An emoji code string to use in place of the default icon.

```text
            Argument: --notification-slack-icon-emoji
Environment Variable: WATCHTOWER_NOTIFICATION_SLACK_ICON_EMOJI
                Type: String
             Default: None
```

In a `slack://` URL, use the `icon_emoji` query parameter.

#### Slack icon URL

The URL of an image that replaces the default icon.

```text
            Argument: --notification-slack-icon-url
Environment Variable: WATCHTOWER_NOTIFICATION_SLACK_ICON_URL
                Type: String
             Default: None
```

In a `slack://` URL, use the `icon_url` query parameter.
