---
title: Introduction
weight: 1
---
Watchtower sends notifications through [Shoutrrr](https://github.com/nicholas-fedor/shoutrrr).
To turn them on, set the [`notification-url`](../../configuration/notifications/#notification-url) configuration option to the URL of your service, such as a `discord://` URL.
Shoutrrr's documentation describes the [URL of each service](https://shoutrrr.nickfedor.com/latest/services/overview/).

A Discord webhook `https://discord.com/api/webhooks/WEBHOOK_ID/WEBHOOK_TOKEN` becomes this URL:

```text
discord://WEBHOOK_TOKEN@WEBHOOK_ID
```

These pages have examples for other services:

- [Email](../deprecations/email/)
- [Gotify](../deprecations/gotify/)
- [Microsoft Teams](../deprecations/teams/)
- [Signal](../guides/signal/)
- [Slack](../deprecations/slack/)

The value can also be the path of a file that contains the URL.

{{< callout type="info" >}}
**Watchtower exits when it can't use a URL**

It logs `Failed to initialize notifications` with the position of the URL, counting from 1, but never the URL itself. [Startup errors](../../configuration/introduction/#startup-errors) describes how to start it again.

{{< /callout >}}

## Using multiple notification services

{{< tabs >}}

{{< tab name="Docker Secrets" >}}

Prefer this method, since the URLs contain credentials. The file has one URL per line:

```text {filename="secrets/notification_urls.txt"}
discord://WEBHOOK_TOKEN@WEBHOOK_ID
telegram://BOT_TOKEN@telegram?chats=CHAT_ID
```

```yaml {filename="docker-compose.yml"}
secrets:
    notification_urls:
        file: ./secrets/notification_urls.txt

services:
    watchtower:
        image: nickfedor/watchtower:latest
        volumes:
            - /var/run/docker.sock:/var/run/docker.sock
        secrets:
            - notification_urls
        environment:
            - WATCHTOWER_NOTIFICATION_URL=/run/secrets/notification_urls
        restart: unless-stopped
```

{{< /tab >}}

{{< tab name="Environment Variable" >}}

Separate the URLs with commas or spaces. If you define the variable twice, the last value counts.

```yaml {filename="docker-compose.yml"}
services:
    watchtower:
        image: nickfedor/watchtower:latest
        environment:
            WATCHTOWER_NOTIFICATION_URL: >
                discord://WEBHOOK_TOKEN@WEBHOOK_ID,
                telegram://BOT_TOKEN@telegram?chats=CHAT_ID
        volumes:
            - /var/run/docker.sock:/var/run/docker.sock
        restart: unless-stopped
```

{{< /tab >}}

{{< tab name="Docker CLI" >}}

```bash
docker run -d \
    --name watchtower \
    -v /var/run/docker.sock:/var/run/docker.sock \
    nickfedor/watchtower \
    --notification-url "discord://WEBHOOK_TOKEN@WEBHOOK_ID" \
    --notification-url "telegram://BOT_TOKEN@telegram?chats=CHAT_ID"
```

{{< /tab >}}

{{< /tabs >}}

Replace the following:

- *`WEBHOOK_TOKEN`*: the token of your Discord webhook
- *`WEBHOOK_ID`*: the ID of your Discord webhook
- *`BOT_TOKEN`*: the token of your Telegram bot
- *`CHAT_ID`*: the Telegram chat to send to, such as a chat ID or a channel name that starts with `@`

At startup, Watchtower logs the services it uses. If one is missing, check the separators between the URLs.

```text
time="2026-01-28T16:07:24+01:00" level=info msg="Using notifications: discord, telegram"
```

## Next steps

- [General Notification Settings](../general-settings/) explains which events Watchtower notifies about.
- [Templates](../templates/) change the text of notifications.
- The [`no-startup-message`](../../configuration/notifications/#disable-startup-message) configuration option turns off the notification that Watchtower sends when it starts.
