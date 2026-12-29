---
title: Overview
weight: 1
---

Watchtower has an optional HTTP API that lets other programs check and update containers.
To turn it on, choose the endpoints with the [`http-api-endpoints`](../../configuration/http-api/#http-api-endpoints) configuration option, set a [token](../configuration/authentication/), and publish port 8080:

```yaml {filename="docker-compose.yml"}
services:
    watchtower:
        image: nickfedor/watchtower:latest
        volumes:
            - /var/run/docker.sock:/var/run/docker.sock
        environment:
            - WATCHTOWER_HTTP_API_ENDPOINTS=check,update
            - WATCHTOWER_HTTP_API_TOKEN=API_TOKEN
        ports:
            - 8080:8080
        restart: unless-stopped
```

Replace *`API_TOKEN`* with the token that clients must send to the HTTP API.

{{< callout type="warning" >}}
- The `update` endpoint stops the scheduled updates, unless you set the [`http-api-periodic-polls`](../../configuration/scheduling/#http-api-periodic-polls) configuration option.
- A Watchtower with a [published port](../../getting-started/updating-watchtower/#port-configuration-limitation) doesn't update itself, unless you use [ephemeral self-updates](../../advanced-features/ephemeral-self-updates/).

{{< /callout >}}

## Endpoints

To turn an endpoint on, add its value to the `http-api-endpoints` configuration option.

| Name | Value | Request | Authentication | Description |
|------|-------|---------|----------------|-------------|
| [Update](../endpoints/update/) | `update` | `POST /v1/update` | API token | Updates containers |
| [Check](../endpoints/check/) | `check` | `POST /v1/check` | API token | Checks containers for updates |
| [Containers](../endpoints/containers/) | `containers` | `GET /v1/containers` | API token | Lists the monitored containers |
| [Container Details](../endpoints/container-details/) | `containers` | `GET /v1/containers/details` | API token | Lists the monitored containers with their state and settings |
| [History](../endpoints/history/) | `history` | `GET /v1/history` | API token | Lists the results of recent scans |
| [Images](../endpoints/images/) | `images` | `GET /v1/images` | API token | Lists the images of the monitored containers |
| [Config](../endpoints/config/) | `config` | `GET /v1/config` | API token | Shows Watchtower's configuration |
| [Events](../endpoints/events/) | `events` | `GET /v1/events` | Events token | Streams events as they happen |
| [Status](../endpoints/status/) | `metrics` | `GET /v1/status` | API token | Summarizes the last scan |
| [Metrics](../endpoints/metrics/) | `metrics` | `GET /v1/metrics` | API token | Exposes Prometheus metrics |
| [Swagger UI](../endpoints/swagger/) | `swagger` | `GET /swagger/index.html` | None | Shows interactive API documentation |
| [Health](../endpoints/health/) | `health` | `GET /livez`, `/readyz`, and `/startupz` | None | Answers health probes |

## Error responses

Every endpoint can answer with these status codes:

| Status code | Meaning |
|-------------|---------|
| 400 | A parameter isn't valid |
| 401 | The token is missing or wrong |
| 403 | Another website sent the request with the [token cookie](../configuration/authentication/#token-cookie) |
| 405 | The endpoint doesn't support the HTTP method |
| 429 | The client is over the [rate limit](../../configuration/http-api/#http-api-rate-limit) or requested an update without an `image` or `container` parameter [while another one ran](../endpoints/update/#concurrent-updates). The `Retry-After` header gives the seconds to wait |
| 500 | Watchtower failed to process the request |

Endpoints under `/v1/` describe the error in an [RFC 9457](https://www.rfc-editor.org/rfc/rfc9457) problem details document, with the media type `application/problem+json`:

```json
{
    "title": "Bad Request",
    "status": 400,
    "detail": "validation failed",
    "errors": [
        {
            "message": "expected number >= 0",
            "location": "query.limit",
            "value": -5
        }
    ]
}
```

| Field    | Description                                                                                             |
|----------|---------------------------------------------------------------------------------------------------------|
| `title`  | Text of the HTTP status                                                                                 |
| `status` | The HTTP status code                                                                                    |
| `detail` | What went wrong                                                                                         |
| `errors` | The location and value of each request parameter that failed validation. Omitted otherwise              |

## Security considerations

Watchtower controls the Docker daemon, which gives it root-level access to the host. Anyone who can use the update endpoint can restart your containers.

- Never expose the HTTP API to the internet.
- Use [TLS](../configuration/tls/), or a reverse proxy that handles it.
- Don't turn on endpoints that you don't need.
- Consider a [Docker socket proxy](../../advanced-features/secure-connections/#docker-socket-proxies) to limit what Watchtower itself can do.
