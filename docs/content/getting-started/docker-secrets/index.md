---
title: Docker Secrets
weight: 5
---
Some options hold secrets. Instead of the secret itself, you can give these options the path of a file inside the container, such as `/run/secrets/api_token`. Watchtower reads the value from the file when the file exists.

This works with [Docker Compose secrets](https://docs.docker.com/compose/how-tos/use-secrets/) and with any other file you mount into the container.

## Supported configuration options

| Configuration option                                                              | Deprecated |
|-----------------------------------------------------------------------------------|------------|
| [HTTP API token](../../configuration/http-api/#http-api-token)                    | No         |
| [HTTP API events token](../../configuration/http-api/#http-api-events-token)      | No         |
| [Notification URL](../../configuration/notifications/#notification-url)           | No         |
| [Git auth token](../../configuration/git-monitoring/#git-auth-token)              | No         |
| [Git password](../../configuration/git-monitoring/#git-password)                  | No         |
| [Email server password](../../configuration/notifications/#email-server-password) | Yes        |
| [Gotify token](../../configuration/notifications/#gotify-token)                   | Yes        |
| [Microsoft Teams hook](../../configuration/notifications/#microsoft-teams-hook)   | Yes        |
| [Slack hook URL](../../configuration/notifications/#slack-hook-url)               | Yes        |

A file for the [`notification-url`](../../configuration/notifications/#notification-url) configuration option can have more than one URL, each on its own line.

See the [deprecation notice](../../notifications/deprecations/deprecation-notice/) for the deprecated options.

## Example

This example reads the [HTTP API token](../../configuration/http-api/#http-api-token) from a file:

{{< tabs >}}

{{< tab name="Docker Compose" >}}

```yaml
services:
    watchtower:
        image: nickfedor/watchtower:latest
        volumes:
            - /var/run/docker.sock:/var/run/docker.sock
        secrets:
            - api_token
        environment:
            - WATCHTOWER_HTTP_API_TOKEN=/run/secrets/api_token
            - WATCHTOWER_HTTP_API_ENDPOINTS=metrics
        ports:
            - "8080:8080"
        restart: unless-stopped

secrets:
    api_token:
        file: ./secrets/api_token.txt
```

{{< /tab >}}

{{< tab name="Docker CLI" >}}

```bash
docker run -d \
    --name watchtower \
    -v /var/run/docker.sock:/var/run/docker.sock \
    -v "$(pwd)/secrets/api_token.txt:/run/secrets/api_token:ro" \
    -e WATCHTOWER_HTTP_API_TOKEN=/run/secrets/api_token \
    -e WATCHTOWER_HTTP_API_ENDPOINTS=metrics \
    -p 8080:8080 \
    --restart unless-stopped \
    nickfedor/watchtower
```

{{< /tab >}}

{{< /tabs >}}
