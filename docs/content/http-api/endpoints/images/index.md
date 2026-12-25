---
title: Images
weight: 8
---
The `/v1/images` endpoint lists the images of the monitored containers, sorted by name.
To turn it on, include `images` in the [`http-api-endpoints`](../../../configuration/http-api/#http-api-endpoints) configuration option.

## Parameters

- `name` selects the image with this exact name.
- `id` selects the image with this ID, such as the value of `image_id` in a response.

```bash
curl -H "Authorization: Bearer API_TOKEN" "localhost:8080/v1/images?name=nginx:latest"
```

Replace *`API_TOKEN`* with your [HTTP API token](../../configuration/authentication/).

## Response format

```json
{
    "images": [
        {
            "name": "nginx:latest",
            "image_id": "sha256:1111...",
            "digest": "sha256:2222...",
            "containers": 3
        }
    ],
    "count": 1,
    "timestamp": "2025-01-20T11:30:45Z",
    "api_version": "v1"
}
```

- `name`: Image name with tag
- `image_id`: Local image ID
- `digest`: Registry digest of the image, as in [Containers](../containers/#response-format)
- `containers`: Number of monitored containers with this image
