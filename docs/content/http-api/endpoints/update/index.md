---
title: Update
weight: 12
---
The `/v1/update` endpoint updates containers and returns the result.
To turn it on, include `update` in the [`http-api-endpoints`](../../../configuration/http-api/#http-api-endpoints) configuration option.

```bash
curl -X POST -H "Authorization: Bearer API_TOKEN" "localhost:8080/v1/update"
```

Replace *`API_TOKEN`* with your [HTTP API token](../../configuration/authentication/).

{{< callout type="info" >}}
Turning on this endpoint stops the [scheduled](../../../configuration/scheduling/#schedule) updates. To keep them, set the [`http-api-periodic-polls`](../../../configuration/scheduling/#http-api-periodic-polls) configuration option.

{{< /callout >}}

## Parameters

The `image` and `container` parameters limit the update to the containers that match. Watchtower can also recreate other containers that depend on an updated one or join its network, which then lose files in their writable layers. [Linked Containers](../../../advanced-features/linked-containers/) has the rules.

### Image name

The `image` parameter takes image names, separated by commas. A name without a tag matches every tag.

```bash
curl -X POST -H "Authorization: Bearer API_TOKEN" "localhost:8080/v1/update?image=org/app:1.0,org/worker"
```

### Container name

The `container` parameter takes container names or Go regular expressions, separated by commas. A plain name has to match the whole container name.

```bash
curl -X POST -H "Authorization: Bearer API_TOKEN" "localhost:8080/v1/update?container=database,^web-.*"
```

### Timeout

The `timeout` parameter takes a duration such as `30s` or `5m`. It limits the update and its wait for another update, even with `async=true`. It can't exceed the [`http-api-update-timeout`](../../../configuration/http-api/#http-api-update-timeout) configuration option, which is 10 minutes by default.

### Asynchronous updates

With `async=true`, Watchtower answers with status code 202 and no body when the update starts, then runs it in the background. The parameter accepts `true` and `false`.

```bash
curl -X POST -H "Authorization: Bearer API_TOKEN" "localhost:8080/v1/update?async=true"
```

## Concurrent updates

Updates run one at a time:

- A request without the `image` and `container` parameters fails with status code 429 while another update runs. The `Retry-After` header is 30 seconds.
- A request with one of them waits for the other update to finish, even with `async=true`. When the [timeout](#timeout) ends first, the request fails with status code 503 and doesn't update anything.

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
  "timing": {
    "duration_ms": 1250,
    "duration": "1.25s"
  },
  "timestamp": "2025-01-20T11:30:45Z",
  "api_version": "v1"
}
```

- `scanned`: Number of containers checked for updates
- `updated`: Number of containers updated
- `failed`: Number of containers whose update failed
- `restarted`: Number of containers recreated because of a container they depend on
- `skipped`: Number of containers skipped
- `stale`: Number of other containers with a newer image that weren't updated
- `scan_failed`: `true` when the update ended in an error. The counts then cover the update up to the error. Omitted otherwise

The `containers` field names the updated, restarted, and failed containers with the fields of a [history entry](../history/#containers). A response without such containers leaves it out.

Besides the [common status codes](../../overview/#error-responses), a request without [`async=true`](#asynchronous-updates) returns 503 when the update takes longer than the [`http-api-update-timeout`](../../../configuration/http-api/#http-api-update-timeout) configuration option. When a shorter `timeout` parameter ends a running update, Watchtower still finishes steps such as removing old images. The request then returns 200 with `scan_failed` set to `true`, or 503 if those steps run past `http-api-update-timeout`.

## Events

An update sends `scan_started` and then `scan_completed` or `scan_failed` to the [events endpoint](../events/). It also sends `image_cleanup` when it removes old images.
