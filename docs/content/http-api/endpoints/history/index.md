---
title: History
weight: 7
---
## Overview

The `/v1/history` endpoint returns historical scan results from an in-memory ring buffer (up to 500 entries).
Each entry has the scan's counts and [the containers it changed](#containers).
Watchtower keeps the history in memory and starts with an empty one after a restart.
Include `history` in [`http-api-endpoints`](../../../configuration/http-api/#http-api-endpoints) to enable this read-only endpoint.

## Parameters

### Since

The `since` parameter filters entries to those at or after the specified RFC3339 timestamp.

```bash
curl -H "Authorization: Bearer API_TOKEN" "localhost:8080/v1/history?since=2025-01-20T11:00:00Z"
```

Replace *`API_TOKEN`* with your HTTP API token.

### Until

The `until` parameter filters entries to those at or before the specified RFC3339 timestamp.

```bash
curl -H "Authorization: Bearer API_TOKEN" "localhost:8080/v1/history?until=2025-01-20T12:00:00Z"
```

### Limit

The `limit` parameter restricts the maximum number of entries returned.

```bash
curl -H "Authorization: Bearer API_TOKEN" "localhost:8080/v1/history?limit=10"
```

### Combining Parameters

Parameters can be combined to query a specific time range with a limit:

```bash
curl -H "Authorization: Bearer API_TOKEN" "localhost:8080/v1/history?since=2025-01-20T11:00:00Z&until=2025-01-20T12:00:00Z&limit=50"
```

## Response Format

The `/v1/history` endpoint returns a JSON object with scan history entries:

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

An entry for a scan that ended in an error also has `"scan_failed": true`, and its counts are those the scan reached.
The field is omitted for other scans.

### Containers

The `containers` field of an entry lists the containers that the scan updated, restarted, or failed to update.
Watchtower omits the field when the scan didn't change any container.
The other containers are counted without being listed, including those the scan skipped and those it left with a newer image.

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

An `error` or a version longer than 1,024 characters is shortened to its start and end, with an ellipsis between them.

## HTTP Status Codes

| Status Code | Description                                    |
|:-----------:|:-----------------------------------------------|
|     200     | History retrieved successfully                 |
|     400     | Invalid query parameter                        |
|     401     | Invalid or missing authentication token        |
|     500     | Internal server error during request processing|
