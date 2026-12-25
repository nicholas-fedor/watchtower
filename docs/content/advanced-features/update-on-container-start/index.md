---
title: Update on Container Start
weight: 17
---
A container that you create between two scheduled runs keeps the image it started with until the next run.
The [`update-on-container-start`](../../configuration/scheduling/#update-on-container-start) configuration option updates each monitored container when it first starts instead.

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

### Leave a container out

To leave one container out, set its `com.centurylinklabs.watchtower.update-on-container-start` label to `false`:

```yaml {filename="docker-compose.yml"}
services:
    app:
        image: example/app
        labels:
            - com.centurylinklabs.watchtower.update-on-container-start=false
```

The container still updates on the schedule, and Watchtower still recreates it together with a container it depends on.
The label can't turn the option on for a container.

## Behavior

### Which containers count as new

A container counts as new at its first start, unless it already existed when Watchtower started.
Watchtower doesn't act on restarts, on containers that an update created, or on its own containers.

### Update sessions

Watchtower waits until no further container has started for 10 seconds, for at most a minute.
Containers started together, such as a Compose project, then share one session.

That session leaves out all other containers, and so do its pre-check and post-check [lifecycle hooks](../lifecycle-hooks/).
Watchtower still recreates the containers that depend on an updated one.

## Interactions

- Each session sends its own notifications and counts as a scan in the [metrics](../../http-api/endpoints/metrics/).
- The option doesn't need [`http-api-periodic-polls`](../../configuration/scheduling/#http-api-periodic-polls) when the HTTP API update endpoint is active.
- A socket proxy must allow the events endpoint. Without it, Watchtower looks for new containers once a minute.
- The option has no effect with [`run-once`](../../configuration/scheduling/#run-once).
- Watchtower updates a new container when it first starts, whatever its [schedule label](../container-schedules/) is.
