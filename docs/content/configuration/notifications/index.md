---
title: Notifications
weight: 12
---
## Deprecation Notice

{{< callout type="warning" >}}
**Watchtower v2 Legacy Notification Deprecation**

Deprecated configuration options will be removed with the release of Watchtower v2.

Use the the [`NOTIFICATION URL`](#notification-url) with the appropriate Shoutrrr URL scheme instead.

{{< /callout >}}

## Notification URL

Configures the notification service URL(s).

```text
             Argument: --notification-url
 Environment Variable: WATCHTOWER_NOTIFICATION_URL
                   Type: String (comma-separated or space-separated)
               Default: None
```

{{< callout type="info" >}}
This option can also reference a file, in which case the contents of the file are used.
{{< /callout >}}

{{< callout type="info" >}}
**Multiple Notification URLs**

To send notifications to multiple services simultaneously, you can:

- Use comma-separated URLs: `--notification-url="DISCORD_URL,TELEGRAM_URL"`
- Specify the flag multiple times: `--notification-url=DISCORD_URL --notification-url=TELEGRAM_URL`

Replace *`DISCORD_URL`* and *`TELEGRAM_URL`* with the `discord://` and `telegram://` URLs of your services.

See [Configuring Multiple Notification URLs](../../notifications/introduction/#using-multiple-notification-services) for detailed examples.

{{< /callout >}}

{{< callout type="info" >}}
**CLI Flags vs Environment Variables**

The CLI flag can be called multiple times as CLI arguments; however, defining the environment variable multiple times will NOT work and only the last value will be used.

This is because CLI flags use a StringArray type that supports multiple invocations,  while environment variables are simple key-value pairs that get overwritten when defined multiple times.
For environment variables, use comma-separated or space-separated values.

{{< /callout >}}

## Notification Split by Container

Send a separate notification for each container instead of grouping them.

```text
            Argument: --notification-split-by-container
Environment Variable: WATCHTOWER_NOTIFICATION_SPLIT_BY_CONTAINER
                Type: Boolean
             Default: false
```

{{< callout type="info" >}}
When disabled (default), notifications are grouped for all updated containers in a single session.
When enabled, a separate notification is sent for each container that needs one. See [Split by Container](../../notifications/general-settings/#split-by-container) for the containers that get one.

{{< /callout >}}

## Notification Template

Sets the Go template used for formatting notification messages.

```text
            Argument: --notification-template
Environment Variable: WATCHTOWER_NOTIFICATION_TEMPLATE
                Type: String
             Default: See default templates below
```

## Notification Template File

Specifies the path to a file containing the Shoutrrr text/template for notification messages.

```text
             Argument: --notification-template-file
 Environment Variable: WATCHTOWER_NOTIFICATION_TEMPLATE_FILE
                 Type: String
              Default: None
```

{{< callout type="info" >}}
If both the [`notification-template`](#notification-template) and [`notification-template-file`](#notification-template-file) configuration options are specified, then the file-based template takes precedence over the inline template.

{{< /callout >}}

{{< callout type="warning" >}}
**New Feature**

This is a new feature and is not yet fully documented in the main configuration reference. It is intentionally omitted from the deprecation notice.

{{< /callout >}}

## Notification Report

Enables the session report as the notification template data, including container statuses and logs.

```text
            Argument: --notification-report
Environment Variable: WATCHTOWER_NOTIFICATION_REPORT
                Type: Boolean
             Default: false
```

## Notification Report Skip Unchanged

Skips the report of an update session in which no container needs a notification.

```text
            Argument: --notification-report-skip-unchanged
Environment Variable: WATCHTOWER_NOTIFICATION_REPORT_SKIP_UNCHANGED
                Type: Boolean
             Default: false
```

{{< callout type="info" >}}
- Watchtower still sends the report when the session has a container that gets its own notification with [split notifications](../../notifications/general-settings/#split-by-container), such as an updated container or one that waits out its update cooldown.
- The option needs the [`notification-report`](#notification-report) configuration option and has no effect with the [`notification-split-by-container`](#notification-split-by-container) configuration option.

{{< /callout >}}

## Notifications Level

The lowest level at which Watchtower sends a notification. Possible values: panic, fatal, error, warn, info, debug or trace.

```text
            Argument: --notifications-level
Environment Variable: WATCHTOWER_NOTIFICATIONS_LEVEL
                Type: String
             Default: info
```

{{< callout type="info" >}}
- [Level](../../notifications/general-settings/#level) describes what each value sends, with and without the [`notification-report`](#notification-report) configuration option.
- A container can have its own level through its [labels](../../notifications/general-settings/#container-labels).

{{< /callout >}}

## Notifications Hostname

Custom hostname for notification titles.

```text
            Argument: --notifications-hostname
Environment Variable: WATCHTOWER_NOTIFICATIONS_HOSTNAME
                Type: String
             Default: None
```

## Notifications Delay

Delay before sending notifications, expressed in seconds. Watchtower exits at startup if the value is negative.

```text
            Argument: --notifications-delay
Environment Variable: WATCHTOWER_NOTIFICATIONS_DELAY
                Type: Integer
             Default: None
```

## Notification Title Tag

Title prefix tag for notifications.

```text
            Argument: --notification-title-tag
Environment Variable: WATCHTOWER_NOTIFICATION_TITLE_TAG
                Type: String
             Default: None
```

## Notification Skip Title

Do not pass the title param to notifications.

```text
            Argument: --notification-skip-title
Environment Variable: WATCHTOWER_NOTIFICATION_SKIP_TITLE
                Type: Boolean
             Default: false
```

## Notification Log Stdout

Write notification logs to stdout instead of logging (to stderr).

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

## Disable Startup Message

Suppresses the info-level notification sent when Watchtower starts.

```text
            Argument: --no-startup-message
Environment Variable: WATCHTOWER_NO_STARTUP_MESSAGE
                Type: Boolean
             Default: false
```

## Deprecated Configuration Options

{{< callout type="warning" >}}
The following legacy configuration options and examples are deprecated and will be removed with the release of Watchtower v2.
{{< /callout >}}

### General Options

#### Notifications

Specifies the notification services to use (comma-separated). Legacy providers (email, slack, etc.) are deprecated.

```text
            Argument: --notifications, -n
Environment Variable: WATCHTOWER_NOTIFICATIONS
                Type: String (comma-separated or multiple flags)
             Default: None
```

{{< callout type="warning" >}}
Remove a provider from this option when a [notification URL](#notification-url) replaces it. If you leave it there, Watchtower sends every notification through both. When that provider's own options are missing, it doesn't start.
{{< /callout >}}

### SMTP

#### Email From

The e-mail address from which notifications will be sent.

```text
            Argument: --notification-email-from
Environment Variable: WATCHTOWER_NOTIFICATION_EMAIL_FROM
                Type: String
             Default: None
```

#### Email To

The e-mail address to which notifications will be sent.

```text
            Argument: --notification-email-to
Environment Variable: WATCHTOWER_NOTIFICATION_EMAIL_TO
                Type: String
             Default: None
```

#### Email Server

The SMTP server (IP or FQDN) to send notifications through.

```text
            Argument: --notification-email-server
Environment Variable: WATCHTOWER_NOTIFICATION_EMAIL_SERVER
                Type: String
             Default: None
```

#### Email Server TLS Skip Verify

Skip verification of the server certificate when using TLS.

```text
            Argument: --notification-email-server-tls-skip-verify
Environment Variable: WATCHTOWER_NOTIFICATION_EMAIL_SERVER_TLS_SKIP_VERIFY
                Type: Boolean
             Default: false
```

#### Email Server User

The username for the SMTP server if it requires authentication.

```text
            Argument: --notification-email-server-user
Environment Variable: WATCHTOWER_NOTIFICATION_EMAIL_SERVER_USER
                Type: String
             Default: None
```

#### Email Server Password

The password for the SMTP server if it requires authentication.

```text
            Argument: --notification-email-server-password
Environment Variable: WATCHTOWER_NOTIFICATION_EMAIL_SERVER_PASSWORD
                Type: String
             Default: None
```

{{< callout type="info" >}}
This option can also reference a file, in which case the contents of the file are used.
{{< /callout >}}

#### Email Subject Tag

Subject prefix tag for notifications via mail.

```text
            Argument: --notification-email-subjecttag
Environment Variable: WATCHTOWER_NOTIFICATION_EMAIL_SUBJECTTAG
                Type: String
             Default: ""
```

{{< callout type="info" >}}
Use the [Notification Title Tag](#notification-title-tag) option instead. The `notify-upgrade` command does not carry this setting into the generated URL.

{{< /callout >}}

#### Email Server Port

The port the SMTP server listens on. Watchtower exits at startup if the value is outside 0 to 65535.

```text
            Argument: --notification-email-server-port
Environment Variable: WATCHTOWER_NOTIFICATION_EMAIL_SERVER_PORT
                Type: Integer
             Default: 25
```

#### Email Delay

The delay (in seconds) between sending notifications if multiple containers are updated at once. Watchtower exits at startup if the value is negative.

```text
            Argument: --notification-email-delay
Environment Variable: WATCHTOWER_NOTIFICATION_EMAIL_DELAY
                Type: Integer
             Default: None
```

{{< callout type="info" >}}
Use the [Notifications Delay](#notifications-delay) option instead. The `notify-upgrade` command does not carry this setting into the generated URL.

{{< /callout >}}

### Gotify

#### Gotify URL

The URL of the Gotify instance.

```text
            Argument: --notification-gotify-url
Environment Variable: WATCHTOWER_NOTIFICATION_GOTIFY_URL
                Type: String
             Default: None
```

#### Gotify Token

Sets the Gotify application token for notifications.
A client token is rejected at startup.
Watchtower sends the token in the `X-Gotify-Key` header, which keeps it out of the server's access logs.

```text
            Argument: --notification-gotify-token
Environment Variable: WATCHTOWER_NOTIFICATION_GOTIFY_TOKEN
                Type: String
             Default: None
```

{{< callout type="info" >}}
This option can also reference a file, in which case the contents of the file are used.
{{< /callout >}}

#### Gotify TLS Skip Verify

Skip verification of the server certificate when using TLS.

```text
            Argument: --notification-gotify-tls-skip-verify
Environment Variable: WATCHTOWER_NOTIFICATION_GOTIFY_TLS_SKIP_VERIFY
                Type: Boolean
             Default: false
```

{{< callout type="warning" >}}
Deprecated: Use `disabletls=yes` query parameter in the `gotify://` URL instead.
{{< /callout >}}

### Microsoft Teams

#### Microsoft Teams Hook

Sets the Microsoft Teams webhook URL for notifications.

```text
            Argument: --notification-msteams-hook
Environment Variable: WATCHTOWER_NOTIFICATION_MSTEAMS_HOOK_URL
                Type: String
             Default: None
```

{{< callout type="warning" >}}
The value of the `notification-msteams-hook` configuration option **must** be a Power Automate or Azure Logic Apps workflow webhook URL. It uses `https://` and carries a `sig` signature parameter.
Watchtower refuses to start with any other URL, such as a retired Office 365 connector URL on `webhook.office.com`.

{{< /callout >}}

{{< callout type="info" >}}
This option can also reference a file, in which case the contents of the file are used.
{{< /callout >}}

### Slack

#### Slack Hook URL

Sets the Slack webhook URL for notifications.

```text
            Argument: --notification-slack-hook-url
Environment Variable: WATCHTOWER_NOTIFICATION_SLACK_HOOK_URL
                Type: String
             Default: None
```

#### Slack Identifier

Custom name under which messages are sent.

```text
            Argument: --notification-slack-identifier
Environment Variable: WATCHTOWER_NOTIFICATION_SLACK_IDENTIFIER
                Type: String
             Default: watchtower
```

{{< callout type="warning" >}}
Use the `botname` query parameter in the `slack://` URL instead.

{{< /callout >}}

#### Slack Channel

A Slack channel ID, such as `C0123456789`, which overrides the default channel of a legacy custom-integration webhook (optional).
Slack ignores this override for webhooks created by a Slack app, which always post to the channel chosen when the webhook was created.
A channel name such as `#ops` or a user such as `@alice` cannot be carried into the Shoutrrr URL, so Watchtower logs a warning and posts to the webhook's own channel.

```text
            Argument: --notification-slack-channel
Environment Variable: WATCHTOWER_NOTIFICATION_SLACK_CHANNEL
                Type: String
             Default: None
```

{{< callout type="info" >}}
This option can also reference a file, in which case the contents of the file are used.
{{< /callout >}}

#### Slack Icon Emoji

An emoji code string to use in place of the default icon.

```text
            Argument: --notification-slack-icon-emoji
Environment Variable: WATCHTOWER_NOTIFICATION_SLACK_ICON_EMOJI
                Type: String
             Default: None
```

{{< callout type="warning" >}}
Use the `icon_emoji` query parameter in the `slack://` or `discord://` URL instead.

{{< /callout >}}

#### Slack Icon URL

An icon image URL string to use in place of the default icon.

```text
            Argument: --notification-slack-icon-url
Environment Variable: WATCHTOWER_NOTIFICATION_SLACK_ICON_URL
                Type: String
             Default: None
```

{{< callout type="warning" >}}
Use the `icon_url` query parameter in the `slack://` or `discord://` URL instead.

{{< /callout >}}
