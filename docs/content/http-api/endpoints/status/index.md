---
title: Status
weight: 10
---
The `/v1/status` endpoint summarizes the last scan.
To turn it on, include `metrics` in the [`http-api-endpoints`](../../../configuration/http-api/#http-api-endpoints) configuration option.

## Response format

```json
{
    "summary": {
        "scanned": 8,
        "updated": 0,
        "failed": 0,
        "restarted": 0,
        "skipped": 2,
        "stale": 0
    },
    "timestamp": "2025-01-20T11:30:45Z",
    "api_version": "v1"
}
```

The `summary` has the counts that the [update endpoint](../update/#response-format) returns, and `timestamp` is the time of the scan.

Before the first scan, the endpoint returns status code 204 without a body.
