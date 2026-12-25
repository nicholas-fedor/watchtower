---
title: Gotify Notifications
weight: 4
---
To send [Gotify](https://gotify.net/) notifications, set the [`notification-url`](../../../configuration/notifications/#notification-url) configuration option to the URL of Shoutrrr's [Gotify service](https://shoutrrr.nickfedor.com/latest/services/push/gotify/).

{{< callout type="warning" >}}
Watchtower v2 removes the [legacy Gotify options](../deprecation-notice/#gotify-notifications). The [migration tool](../migration-tool/) converts them.

{{< /callout >}}

```yaml {filename="docker-compose.yml"}
services:
  watchtower:
    image: nickfedor/watchtower:latest
    environment:
      WATCHTOWER_NOTIFICATION_URL: 'gotify://gotify.example.com/TOKEN'
    volumes:
      - /var/run/docker.sock:/var/run/docker.sock
```

Replace *`TOKEN`* with the application token from your Gotify server. Use your server's host name in place of `gotify.example.com`.
