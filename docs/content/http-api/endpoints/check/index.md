---
title: Check
weight: 1
---
The `/v1/check` endpoint reports which containers have an update without pulling or updating anything.
To turn it on, include `check` in the [`http-api-endpoints`](../../../configuration/http-api/#http-api-endpoints) configuration option.

```bash
curl -X POST -H "Authorization: Bearer API_TOKEN" "localhost:8080/v1/check"
```

Replace *`API_TOKEN`* with your [HTTP API token](../../configuration/authentication/).

- The check compares the image digest with the registry. For [Git-monitored](../../../advanced-features/git-monitoring/) containers, it compares the Git ref.
- It ignores the [image cooldown](../../../advanced-features/image-cooldown/) and the [image signature policy](../../../advanced-features/image-signatures/), so Watchtower can still hold back an update that it reports.
- With [no-pull](../../../configuration/update-behavior/#disable-image-pulling), and for an image built locally, it compares the image with the local store instead of the registry. With no-pull, it doesn't report updates for Git-monitored containers.

## Parameters

- `image` limits the check to containers with that image.
- `container` limits the check to containers with that name.
- `timeout` limits how long the check can take, such as `30s` or `2m`. It can't exceed the [`http-api-check-timeout`](../../../configuration/http-api/#http-api-check-timeout) configuration option, which is 5 minutes by default.

```bash
curl -X POST -H "Authorization: Bearer API_TOKEN" "localhost:8080/v1/check?image=org/app:1.0&timeout=2m"
```

## Response format

```json
{
    "containers": [
        {
            "name": "nginx",
            "image": "nginx:latest",
            "image_id": "sha256:abc...",
            "digest": "sha256:old...",
            "update_available": true,
            "latest_image_id": "",
            "latest_digest": "sha256:new...",
            "update_source": "registry",
            "git_repo": "https://github.com/org/app.git",
            "git_ref": "main",
            "git_commit": "abc123def456",
            "changelog": "https://github.com/org/app/releases",
            "oci_source": "https://github.com/org/app",
            "current_image_version": "1.2.3",
            "current_revision": "1111111111",
            "timestamp": "2025-01-20T11:30:45Z"
        }
    ],
    "count": 1,
    "timestamp": "2025-01-20T11:30:45Z",
    "api_version": "v1"
}
```

- `name`: Container name
- `image`: Current image reference with tag
- `image_id`: Current local image ID
- `digest`: Current local registry digest when known
- `update_available`: Whether a newer image is available
- `latest_image_id`: Local image ID of the newer image when known. Empty for Git checks, which don't build or pull an image
- `git_commit`: Resolved Git commit for a Git-watched container when known
- `latest_digest`: Newest registry digest when known
- `error`: Per-container error message when the check failed
- `update_source`: `registry` or `git`

A container also has the [Git and OCI report fields](../../../notifications/templates/#git-and-oci-report-fields) that apply to it, apart from `latest_image_version` and `latest_revision`. Watchtower doesn't know these before it pulls the newer image, but a notification template can print them after the update.

## Events

A check sends `scan_started` and `scan_completed` or `scan_failed` to the [events endpoint](../events/). The `failed` field counts the containers whose check failed.
