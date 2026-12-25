---
title: Containers
weight: 4
---
The `/v1/containers` endpoint lists the monitored containers with their current image.
To turn it on, include `containers` in the [`http-api-endpoints`](../../../configuration/http-api/#http-api-endpoints) configuration option.

## Parameters

- `name` selects the container with this exact name.
- `image` selects the containers with this exact image, such as `nginx:latest`.

```bash
curl -H "Authorization: Bearer API_TOKEN" "localhost:8080/v1/containers?name=nginx"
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
            "digest": "sha256:2222..."
        }
    ],
    "count": 1,
    "timestamp": "2025-01-20T11:30:45Z",
    "api_version": "v1"
}
```

- `name`: Container name
- `image`: Image reference with tag
- `image_id`: Local image ID
- `digest`: Registry digest that Docker stores with the local image. If Docker has none for the image's own repository, it comes from another one. Empty when Docker has no digest at all, as for most images built locally
