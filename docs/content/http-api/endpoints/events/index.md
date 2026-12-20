---
title: Events
weight: 5
---
## Overview

The `/v1/events` endpoint streams Watchtower operational events via Server-Sent Events (SSE).
Include `events` in [`http-api-endpoints`](../../../configuration/http-api/#http-api-endpoints) to enable this endpoint.

{{< callout type="warning" >}}
**Not usable via Swagger UI Try it out**

Swagger UI will show a permanent **Loading** spinner on this endpoint even after successful authentication.
The UI uses `fetch` and expects a finished response body; SSE is an open stream.
Use `curl -N` or browser `EventSource` as shown below (see also [Swagger UI](../swagger/)).

{{< /callout >}}

## Authentication

The events endpoint requires authentication via the [HTTP API Events Token](../../../configuration/http-api/#http-api-events-token) configuration option.

This token can be provided in two formats:

- **Header-based auth** — For programmatic clients using `curl`, `fetch`, etc.:

  ```bash
  curl -N -H "Authorization: Bearer EVENTS_TOKEN" "http://localhost:8080/v1/events"
  ```

  Replace *`EVENTS_TOKEN`* with your events token.

- **Query-parameter auth** — For browser `EventSource` API, which cannot send custom headers:

  ```javascript
  const eventSource = new EventSource('http://localhost:8080/v1/events?access_token=' + encodeURIComponent('EVENTS_TOKEN'));

  eventSource.addEventListener('scan_started', (e) => {
      console.log('Scan started:', JSON.parse(e.data));
  });

  eventSource.addEventListener('scan_completed', (e) => {
      console.log('Scan completed:', JSON.parse(e.data));
  });
  ```

  ```bash
  curl -N -G --data-urlencode "access_token=EVENTS_TOKEN" "http://localhost:8080/v1/events"
  ```

The events endpoint uses a separate token from the main API token to limit blast radius, since query parameters may appear in access logs, browser history, and proxy logs.

## Supported Events

Each event is sent under its type as the SSE event name:

| Event            | Sent                                                     | `data` fields                                                                                                                                                                                                                                    |
|:-----------------|:---------------------------------------------------------|:-------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|
| `scan_started`   | Before an update session or a check begins               | The update policy as booleans: `cleanup`, `no_restart`, `monitor_only`, `lifecycle_hooks`, `rolling_restart`, `label_precedence`, `no_pull`, `run_once`, `use_compose_depends_on`, `skip_self_update`, `ephemeral_self_update`, `revive_stopped` |
| `scan_completed` | After an update session or a check ends without an error | `scanned`, `updated`, `failed`, `skipped`                                                                                                                                                                                                        |
| `scan_failed`    | When an update session or a check ends with an error     | `error`                                                                                                                                                                                                                                          |
| `image_cleanup`  | After an update session removes old images               | `images`, each with `image_id`, `image_name`, `container_id` and `container_name`                                                                                                                                                                |

{{< callout type="info" >}}
Update sessions are scheduled runs and [`/v1/update`](../update/) requests. Checks are [`/v1/check`](../check/) requests. A check updates nothing, so it never sends `image_cleanup`, and its `scan_completed` reports `updated` as 0. When Watchtower stops during an update session, the session ends without an error and its `scan_completed` carries the counts it reached.

{{< /callout >}}

## Event Format

Each event is a Server-Sent Event with an event type and JSON data payload:

```text
event: scan_completed
data: {"type":"scan_completed","timestamp":"2025-01-20T11:30:45Z","data":{"scanned":8,"updated":0,"failed":0,"skipped":0}}
```

## Stream Lifetime

The stream begins with `retry: 5000`, so an `EventSource` client reconnects 5 seconds after the stream ends.
On an idle stream, Watchtower sends a comment line every 15 seconds to keep the connection open.

Watchtower ends the stream when it shuts down.
It also ends the stream when a write to the client blocks for 30 seconds, as it does for a client that has stopped reading, which frees the client's subscriber slot.

## HTTP Status Codes

| Status Code | Description                             |
|:-----------:|:----------------------------------------|
|     200     | Event stream established                |
|     401     | Invalid or missing authentication token |
|     403     | Origin not allowed                      |
|     503     | All 100 subscriber slots are in use     |
