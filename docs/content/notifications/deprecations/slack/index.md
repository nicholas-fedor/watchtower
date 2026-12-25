---
title: Slack Notifications
weight: 5
---
To send [Slack](https://slack.com/) notifications, set the [`notification-url`](../../../configuration/notifications/#notification-url) configuration option to the URL of Shoutrrr's [Slack service](https://shoutrrr.nickfedor.com/latest/services/chat/slack/).

{{< callout type="warning" >}}
Watchtower v2 removes the [legacy Slack options](../deprecation-notice/#slack-notifications). The [migration tool](../migration-tool/) converts them.

{{< /callout >}}

```yaml {filename="docker-compose.yml"}
services:
  watchtower:
    image: nickfedor/watchtower:latest
    environment:
      WATCHTOWER_NOTIFICATION_URL: 'slack://hook:WORKSPACE_ID-WEBHOOK_ID-WEBHOOK_TOKEN@webhook?botname=watchtower'
    volumes:
      - /var/run/docker.sock:/var/run/docker.sock
```

Replace the following with the parts of your Slack webhook URL, `https://hooks.slack.com/services/WORKSPACE_ID/WEBHOOK_ID/WEBHOOK_TOKEN`:

- *`WORKSPACE_ID`*: the workspace ID, which starts with `T`
- *`WEBHOOK_ID`*: the webhook ID, which starts with `B`
- *`WEBHOOK_TOKEN`*: the webhook token
