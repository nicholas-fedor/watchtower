---
title: Events
weight: 5
---
The `/v1/events` endpoint streams Watchtower's events as Server-Sent Events (SSE).
To turn it on, include `events` in the [`http-api-endpoints`](../../../configuration/http-api/#http-api-endpoints) configuration option and set an [events token](../../configuration/authentication/#http-api-events-token).

```bash
curl -N -H "Authorization: Bearer EVENTS_TOKEN" "http://localhost:8080/v1/events"
```

A browser's `EventSource` can't set headers, so it sends the token in the URL:

```javascript
const eventSource = new EventSource('http://localhost:8080/v1/events?access_token=' + encodeURIComponent('EVENTS_TOKEN'));

eventSource.addEventListener('scan_completed', (e) => {
    console.log('Scan completed:', JSON.parse(e.data));
});
```

Replace *`EVENTS_TOKEN`* with your events token.

## Supported events

| Event            | Sent                                                     | `data` fields                                                                                                                                                                                                                                    |
|------------------|----------------------------------------------------------|--------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|
| `scan_started`   | Before an update session or a check begins               | The update policy as booleans: `cleanup`, `no_restart`, `monitor_only`, `lifecycle_hooks`, `rolling_restart`, `label_precedence`, `no_pull`, `run_once`, `use_compose_depends_on`, `skip_self_update`, `ephemeral_self_update`, `revive_stopped` |
| `scan_completed` | After an update session or a check ends without an error | `scanned`, `updated`, `failed`, `skipped`                                                                                                                                                                                                        |
| `scan_failed`    | When an update session or a check ends with an error     | `error`                                                                                                                                                                                                                                          |
| `image_cleanup`  | After an update session removes old images               | `images`, each with `image_id`, `image_name`, `container_id`, and `container_name`                                                                                                                                                                |

A session or check that Watchtower's own shutdown interrupts sends `scan_completed` with the counts from before the interruption.

Each event has its type as the SSE event name and a JSON document as its data:

```text
event: scan_completed
data: {"type":"scan_completed","timestamp":"2025-01-20T11:30:45Z","data":{"scanned":8,"updated":0,"failed":0,"skipped":0}}
```

## Stream lifetime

Watchtower sends a comment line every 15 seconds to keep an idle stream open. It ends the stream when it shuts down and when a client stops reading for 30 seconds. An `EventSource` client reconnects after 5 seconds.

Besides the [common status codes](../../overview/#error-responses), the endpoint returns 403 when the origin isn't allowed and 503 when 100 clients are already connected.
