---
title: Update on Container Start
weight: 17
---
## Overview

By default, Watchtower checks a container for a new image at its next scheduled run.
A container that is created between two runs then keeps the image it started with until that run.

The [`update-on-container-start`](../../configuration/scheduling/#update-on-container-start) configuration option updates each monitored container when it first starts.
Watchtower follows the Docker daemon's container events and runs one update session for the new containers.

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
            - WATCHTOWER_UPDATE_ON_CONTAINER_START=true
```

{{< /tab >}}

{{< tab name="Docker CLI" >}}

```bash
docker run -d \
    --name watchtower \
    -v /var/run/docker.sock:/var/run/docker.sock \
    nickfedor/watchtower \
    --update-on-container-start
```

{{< /tab >}}

{{< /tabs >}}

### Leave a Container Out

To leave one container out, set its `com.centurylinklabs.watchtower.update-on-container-start` label to `false`:

```yaml {filename="docker-compose.yml"}
services:
    app:
        image: example/app
        labels:
            - com.centurylinklabs.watchtower.update-on-container-start=false
```

The container still updates on the schedule and still restarts with a container it depends on.
The label can't turn the option on for a container.

## Behavior

### Which Containers Count as New

A container counts as new when it didn't exist when Watchtower started and no update created it.

- Only a container's first start counts.
- Watchtower doesn't act when a container restarts.
- Watchtower doesn't act when a container that existed at Watchtower's startup starts.
- Watchtower never updates its own containers this way.

### Update Sessions

Watchtower waits until no further container has started for 10 seconds, for at most a minute.
Containers started together, such as a Compose project, then share one session.

That session checks only the new containers and runs its pre-check and post-check [lifecycle hooks](../lifecycle-hooks/) only in them.
A container that depends on an updated container still restarts with it.

## Notifications and Metrics

Each session sends its notifications and counts as a scan in the [metrics](../../http-api/endpoints/metrics/), as a scheduled run does.

## Interactions

- The option doesn't need [`http-api-periodic-polls`](../../configuration/scheduling/#http-api-periodic-polls) when the HTTP API update endpoint is active.
- A socket proxy must allow the events endpoint. Without it, Watchtower looks for new containers once a minute.
- The option has no effect with [`run-once`](../../configuration/scheduling/#run-once). Watchtower logs a warning when the two options are combined.
- A new container is updated when it first starts, whatever its [schedule label](../container-schedules/).
