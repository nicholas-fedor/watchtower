---
title: Microsoft Teams Notifications
weight: 6
---
To send [Microsoft Teams](https://www.microsoft.com/en-us/microsoft-teams) notifications, set the [`notification-url`](../../../configuration/notifications/#notification-url) configuration option to the URL of Shoutrrr's [Teams service](https://shoutrrr.nickfedor.com/latest/services/chat/teams/).

{{< callout type="warning" >}}
Watchtower v2 removes the [legacy Teams option](../deprecation-notice/#microsoft-teams-notifications). The [migration tool](../migration-tool/) converts it.

{{< /callout >}}

## Webhook URL

Create a Power Automate workflow with the **When a Teams webhook request is received** trigger or an Azure Logic Apps workflow, and copy the whole URL from its trigger. In Power Automate, set **Who can trigger the flow?** to **Anyone**, since Watchtower can't sign in to your tenant.

Watchtower doesn't start with a URL that isn't from a workflow, such as a retired Office 365 connector URL on `webhook.office.com`. Shoutrrr's [webhook URL rules](https://shoutrrr.nickfedor.com/latest/services/chat/teams/#webhook_url) list the accepted hosts.

{{< callout type="info" >}}
Power Automate URLs on `logic.azure.com` stopped working on November 30, 2025. Copy the current URL from the flow's trigger.

{{< /callout >}}

## Example

The `host` value is the whole webhook URL, percent-encoded. Encode its percent signs too, so `%2F` becomes `%252F`.

```yaml {filename="docker-compose.yml"}
services:
  watchtower:
    image: nickfedor/watchtower:latest
    environment:
      WATCHTOWER_NOTIFICATION_URL: 'teams://?host=https%3A%2F%2FENVIRONMENT.environment.api.powerplatform.com%3A443%2Fpowerautomate%2Fautomations%2Fdirect%2Fworkflows%2FWORKFLOW_ID%2Ftriggers%2Fmanual%2Fpaths%2Finvoke%3Fapi-version%3D1%26sp%3D%252Ftriggers%252Fmanual%252Frun%26sv%3D1.0%26sig%3DSIGNATURE&title=Alert'
    volumes:
      - /var/run/docker.sock:/var/run/docker.sock
```

Replace the following with the parts of the webhook URL that your workflow's trigger shows:

- *`ENVIRONMENT`*: the Power Platform environment
- *`WORKFLOW_ID`*: the workflow ID
- *`SIGNATURE`*: the value of the `sig` parameter

An Azure Logic Apps workflow's URL has a different form. Use the whole URL that its trigger shows.
