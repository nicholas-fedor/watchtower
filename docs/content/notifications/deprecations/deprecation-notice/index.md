---
title: Deprecation Notice
weight: 1
---
Watchtower v2 removes the notification options on this page.
To keep getting notifications, set the [`notification-url`](../../../configuration/notifications/#notification-url) configuration option to the Shoutrrr URL of your service. You don't need to install anything.

The [migration tool](../migration-tool/) converts your settings. Remove the service from the `notifications` option once you use the URL. Otherwise, Watchtower sends every notification twice.

## General options

- [`notifications`](../../../configuration/notifications/#notifications)

## [Email notifications](../email/)

- [`notification-email-from`](../../../configuration/notifications/#email-from)
- [`notification-email-to`](../../../configuration/notifications/#email-to)
- [`notification-email-server`](../../../configuration/notifications/#email-server)
- [`notification-email-server-tls-skip-verify`](../../../configuration/notifications/#email-server-tls-skip-verify)
- [`notification-email-server-user`](../../../configuration/notifications/#email-server-user)
- [`notification-email-server-password`](../../../configuration/notifications/#email-server-password)
- [`notification-email-subjecttag`](../../../configuration/notifications/#email-subject-tag)
- [`notification-email-server-port`](../../../configuration/notifications/#email-server-port)
- [`notification-email-delay`](../../../configuration/notifications/#email-delay)

## [Gotify notifications](../gotify/)

- [`notification-gotify-url`](../../../configuration/notifications/#gotify-url)
- [`notification-gotify-token`](../../../configuration/notifications/#gotify-token)
- [`notification-gotify-tls-skip-verify`](../../../configuration/notifications/#gotify-tls-skip-verify)

## [Microsoft Teams notifications](../teams/)

- [`notification-msteams-hook`](../../../configuration/notifications/#microsoft-teams-hook)

## [Slack notifications](../slack/)

- [`notification-slack-hook-url`](../../../configuration/notifications/#slack-hook-url)
- [`notification-slack-identifier`](../../../configuration/notifications/#slack-identifier)
- [`notification-slack-channel`](../../../configuration/notifications/#slack-channel)
- [`notification-slack-icon-emoji`](../../../configuration/notifications/#slack-icon-emoji)
- [`notification-slack-icon-url`](../../../configuration/notifications/#slack-icon-url)
