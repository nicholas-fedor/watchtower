---
title: Container Details
weight: 3
---
The `/v1/containers/details` endpoint lists the monitored containers with their state and settings.
To turn it on, include `containers` in the [`http-api-endpoints`](../../../configuration/http-api/#http-api-endpoints) configuration option.

The `name` and `image` parameters filter the results as they do for [Containers](../containers/#parameters):

```bash
curl -H "Authorization: Bearer API_TOKEN" "localhost:8080/v1/containers/details?name=nginx"
```

Replace *`API_TOKEN`* with your [HTTP API token](../../configuration/authentication/).

## Response format

```json
{
    "containers": [
        {
            "name": "nginx",
            "image": "nginx:latest",
            "image_id": "sha256:1111...",
            "digest": "sha256:2222...",
            "running": true,
            "watchtower": false,
            "monitor_only": false,
            "no_pull": false,
            "enabled": true,
            "stale": false,
            "scope": ""
        }
    ],
    "count": 1,
    "timestamp": "2025-01-20T11:30:45Z",
    "api_version": "v1"
}
```

The `name`, `image`, `image_id`, and `digest` fields work as in [Containers](../containers/#response-format). The other fields are:

- `running`: Whether the container is running
- `watchtower`: Whether the container is a Watchtower
- `monitor_only`: Whether the container is monitor-only
- `no_pull`: Whether Watchtower skips image pulls for the container
- `enabled`: Whether Watchtower monitors the container, based on its enable label. It's also `true` for a monitor-only container
- `stale`: Whether the container has a newer image
- `scope`: Monitoring scope of the container
