---
title: Disk Usage Monitor
weight: 5
---
Watchtower can check how much disk space Docker's images use before each update session:

- [`disk-space-max`](../../configuration/update-behavior/#disk-space-max) stops the session when the images use this much space or more.
- [`disk-space-warn`](../../configuration/update-behavior/#disk-space-warn) logs a warning and lets the session continue.

Each option works without the other, except that a percentage for `disk-space-warn` needs `disk-space-max`.

{{< callout type="warning" >}}
**The options don't guarantee free disk space**

Docker doesn't report the free space of the host. The check doesn't cover logs, volumes, bind mounts, container writable layers, or the build cache, which can still fill the disk. A pull can also take the images over the limit after the session has started.

{{< /callout >}}

## Configuration

{{< tabs >}}

{{< tab name="Docker Compose" >}}
```yaml {filename="docker-compose.yml"}
services:
    watchtower:
        image: nickfedor/watchtower
        volumes:
            - /var/run/docker.sock:/var/run/docker.sock
        environment:
            - WATCHTOWER_DISK_SPACE_MAX=40GB
            - WATCHTOWER_DISK_SPACE_WARN=80%
```

{{< /tab >}}

{{< tab name="Docker CLI" >}}
```bash
docker run -d \
    --name watchtower \
    -v /var/run/docker.sock:/var/run/docker.sock \
    --restart unless-stopped \
    nickfedor/watchtower \
    --disk-space-max 40GB \
    --disk-space-warn 80%
```

{{< /tab >}}

{{< /tabs >}}

## Behavior

With at least one of the options set, Watchtower asks Docker for the image usage once at the start of each session. It's the figure that [`docker system df`](https://docs.docker.com/reference/cli/docker/system/df/) shows for images.

| Image usage               | Session    | Notification |
|---------------------------|------------|--------------|
| Below both options        | Runs       | None         |
| `disk-space-warn` or more | Runs       | Warning      |
| `disk-space-max` or more  | Stops      | Error        |
| Unknown                   | Stops      | Error        |

- A stopped session doesn't update containers or remove images, even with [`cleanup`](../../configuration/update-behavior/#cleanup-old-images). Remove unused images yourself to get below the limit.
- The check also applies with [`no-pull`](../../configuration/update-behavior/#disable-image-pulling) and to sessions that the HTTP API's [`update`](../../http-api/endpoints/update/) endpoint starts.
- The API's [`check`](../../http-api/endpoints/check/) endpoint works at any usage.
- The [`metrics`](../../http-api/endpoints/metrics/#available-metrics) endpoint reports the image usage of the last check and both limits.
