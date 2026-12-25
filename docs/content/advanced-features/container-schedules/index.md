---
title: Container Schedules
weight: 8
---
By default, every monitored container follows the one schedule that Watchtower runs with. The [`container-schedules`](../../configuration/scheduling/#container-schedules) configuration option lets a container follow a schedule of its own, which its `com.centurylinklabs.watchtower.schedule` label sets.

## Configuration

Turn the option on for Watchtower and set the label on each container that needs its own schedule.
The label takes any form the [`schedule`](../../configuration/scheduling/#schedule) configuration option accepts and uses the same [time zone](../../configuration/scheduling/#time-zone).

This example checks `app` for a new image every Saturday at 4 AM:

{{< tabs >}}

{{< tab name="Docker Compose" >}}

```yaml {filename="docker-compose.yml"}
services:
    watchtower:
        image: nickfedor/watchtower
        volumes:
            - /var/run/docker.sock:/var/run/docker.sock
        environment:
            - WATCHTOWER_CONTAINER_SCHEDULES=true
    app:
        image: example/app
        labels:
            - com.centurylinklabs.watchtower.schedule=0 0 4 * * 6
```

{{< /tab >}}

{{< tab name="Docker CLI" >}}

```bash
docker run -d \
    --name watchtower \
    -v /var/run/docker.sock:/var/run/docker.sock \
    nickfedor/watchtower \
    --container-schedules

docker run -d \
    --name app \
    --label "com.centurylinklabs.watchtower.schedule=0 0 4 * * 6" \
    example/app
```

{{< /tab >}}

{{< /tabs >}}

### Labeled containers alone

To update the labeled containers alone, pass `--schedule ""` on the command line.
Watchtower then has no schedule of its own and never checks a container without the label on a schedule.

An empty `WATCHTOWER_SCHEDULE` environment variable counts as unset, which leaves the default [`interval`](../../configuration/scheduling/#interval).

## Behavior

### Which schedule a container follows

| Schedule label          | The container follows                                         |
|-------------------------|---------------------------------------------------------------|
| A valid cron expression | The label                                                     |
| Unset or empty          | The schedule Watchtower runs with                             |
| Not a cron expression   | The schedule Watchtower runs with, after a warning in the log |

With `--schedule ""`, Watchtower doesn't check the containers of the last two rows on any schedule.

Without the [`container-schedules`](../../configuration/scheduling/#container-schedules) configuration option, Watchtower logs a warning about a container that has the label and ignores it.

### Scheduled runs

Each scheduled run leaves out the containers that follow another schedule, and so do its pre-check and post-check [lifecycle hooks](../lifecycle-hooks/).
Watchtower still recreates a container together with one that it depends on, even when the two follow different schedules.

Runs of different schedules never overlap:

- Schedules with a run at the same moment share that run.
- A run that comes while another update is in progress waits for it.
- Watchtower skips a run of a schedule whose previous run hasn't finished.

Give containers that depend on each other the same schedule.
Otherwise Watchtower recreates the dependent container when its dependency updates and again at its own update.

### New and changed labels

Watchtower reads the labels when it starts and again about 10 seconds after the Docker daemon reports a new or recreated container.
A socket proxy must allow the events endpoint for this. Without it, Watchtower reads the labels once a minute.

### Intervals

An `@every` interval starts when Watchtower's startup ends, or when Watchtower first finds a label with it.
Containers whose labels have the same expression share one interval, so the first check of a container that joins later can come before a full interval has passed.

## Interactions

- Each run sends its own notifications. The [`notification-report-skip-unchanged`](../../configuration/notifications/#notification-report-skip-unchanged) configuration option skips the report of a run in which nothing happened.
- Each run counts as a scan in the [metrics](../../http-api/endpoints/metrics/). The `watchtower_containers_*` gauges describe the last run alone, so use the `_total` counters to follow containers across schedules.
- [`update-on-start`](../../configuration/scheduling/#update-on-start), [`update-on-container-start`](../update-on-container-start/), and the HTTP API's [`update`](../../http-api/endpoints/update/) endpoint check their containers whatever the schedule.
- The label has no effect with [`run-once`](../../configuration/scheduling/#run-once).
- The label has no effect while the HTTP API update endpoint is active without [`http-api-periodic-polls`](../../configuration/scheduling/#http-api-periodic-polls).
