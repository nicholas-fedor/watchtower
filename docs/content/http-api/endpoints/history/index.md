---
title: History
weight: 7
---
The `/v1/history` endpoint returns the results of the last 500 scans. Watchtower keeps them in memory, so the history is empty after a restart.
To turn it on, include `history` in the [`http-api-endpoints`](../../../configuration/http-api/#http-api-endpoints) configuration option.

```bash
curl -H "Authorization: Bearer API_TOKEN" "localhost:8080/v1/history?since=2025-01-20T11:00:00Z&until=2025-01-20T12:00:00Z&limit=50"
```

Replace *`API_TOKEN`* with your [HTTP API token](../../configuration/authentication/).

## Parameters

- `since` and `until` take an RFC 3339 time and leave out the scans before or after it.
- `limit` returns the most recent scans, up to that number.

## Response format

```json
{
    "entries": [
        {
            "timestamp": "2025-01-20T11:30:45Z",
            "scanned": 8,
            "updated": 0,
            "failed": 0,
            "restarted": 0,
            "skipped": 2,
            "stale": 0
        },
        {
            "timestamp": "2025-01-20T11:35:45Z",
            "scanned": 8,
            "updated": 1,
            "failed": 1,
            "restarted": 0,
            "skipped": 2,
            "stale": 0,
            "containers": [
                {
                    "name": "web",
                    "image": "nginx:latest",
                    "image_id": "sha256:1111...",
                    "latest_image_id": "sha256:2222...",
                    "state": "Updated",
                    "current_image_version": "1.27.4",
                    "latest_image_version": "1.27.5"
                },
                {
                    "name": "db",
                    "image": "postgres:17",
                    "image_id": "sha256:3333...",
                    "latest_image_id": "sha256:4444...",
                    "state": "Failed",
                    "error": "failed to stop container"
                }
            ]
        }
    ],
    "count": 2,
    "timestamp": "2025-01-20T11:40:00Z",
    "api_version": "v1"
}
```

The `scan_failed` field appears, with the value `true`, when a scan ended in an error. The counts then cover the scan up to the error.

### Containers

The `containers` field of an entry lists the containers that the scan updated, restarted, or failed to update. An entry without such containers leaves it out.

| Field                   | Description                                                                                         |
|-------------------------|-----------------------------------------------------------------------------------------------------|
| `name`                  | Name of the container                                                                               |
| `image`                 | Image reference of the container, such as `nginx:latest`                                            |
| `image_id`              | Local image config ID of the image the container ran before the scan                                |
| `latest_image_id`       | Local image config ID of the newest image the scan found. Equal to `image_id` unless one is newer   |
| `state`                 | `Updated`, `Restarted`, or `Failed`                                                                 |
| `error`                 | Why the update failed. Omitted for the other states                                                 |
| `current_image_version` | OCI `org.opencontainers.image.version` of the image the container ran before the scan, when present |
| `latest_image_version`  | OCI `org.opencontainers.image.version` of the newest image, when present                            |

Watchtower shortens an `error` or a version longer than 1,024 characters to its start and end, with an ellipsis between them.
