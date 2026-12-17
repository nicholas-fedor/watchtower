# Container Schedules

## Overview

By default, every monitored container follows one schedule, which the [`schedule`](../../configuration/scheduling/index.md#schedule) or the [`interval`](../../configuration/scheduling/index.md#interval) configuration option sets.
A container that should update in a maintenance window or more often than the rest then needs a second Watchtower instance.

The [`container-schedules`](../../configuration/scheduling/index.md#container_schedules) configuration option lets a container follow a schedule of its own.
The container's `com.centurylinklabs.watchtower.schedule` label holds that schedule, and the other containers keep the schedule Watchtower runs with.

## Configuration

Turn the option on for Watchtower and set the label on each container that needs its own schedule.
The label takes any form the [`schedule`](../../configuration/scheduling/index.md#schedule) configuration option accepts and uses the same [time zone](../../configuration/scheduling/index.md#time_zone).

This example checks `app` for a new image every Saturday at 4 AM, while the other containers keep the schedule Watchtower runs with:

=== "Docker Compose"

    ```yaml title="docker-compose.yml"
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

=== "Docker CLI"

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

### Labeled Containers Alone

To update the labeled containers alone, pass `--schedule ""` on the command line.
Watchtower then has no schedule of its own and never checks a container without the label on a schedule.

An empty `WATCHTOWER_SCHEDULE` environment variable counts as unset, which leaves the default [`interval`](../../configuration/scheduling/index.md#interval).

## Behavior

### Which Schedule a Container Follows

| Schedule label          | The container follows                                         |
|-------------------------|---------------------------------------------------------------|
| A valid cron expression | The label                                                     |
| Unset or empty          | The schedule Watchtower runs with                             |
| Not a cron expression   | The schedule Watchtower runs with, after a warning in the log |

With `--schedule ""`, Watchtower doesn't check the containers of the last two rows on any schedule.

Without the [`container-schedules`](../../configuration/scheduling/index.md#container_schedules) configuration option, Watchtower logs a warning about a container that has the label and ignores it.

### Scheduled Runs

A scheduled run is an ordinary update session.
It checks only the containers that follow the schedule it runs for and runs its pre-check and post-check [lifecycle hooks](../lifecycle-hooks/index.md) only in them.
The run still takes all monitored containers into account.
That lets a container restart with a container it depends on, even when the two follow different schedules.

Runs of different schedules never overlap:

- Schedules with a run at the same moment share that run.
- A run that comes while another update is in progress waits for it.
- Watchtower skips a run of a schedule whose previous run hasn't finished.

Containers that depend on each other are best given the same schedule.
Otherwise the dependent container restarts when its dependency updates and again at its own update.

### New and Changed Labels

Watchtower reads the labels when it starts.
It reads them again about 10 seconds after the Docker daemon reports a new or recreated container.
A schedule stops running once no monitored container has it in a label.

A socket proxy must allow the events endpoint.
Without it, Watchtower reads the labels once a minute.

### Intervals

An `@every` interval in a label first runs one interval after Watchtower's startup ends, which is after the [`update-on-start`](../../configuration/scheduling/index.md#update_on_start) run when that option is on.
For a label that Watchtower first finds later, the first run comes one interval after that moment.
The count starts over when Watchtower restarts and when a container has the label again after a run found none with it.

Labels with the same expression share one count, which lets a container that joins later run before a full interval has passed.
A label with the same expression as the [`schedule`](../../configuration/scheduling/index.md#schedule) configuration option shares that option's count, which starts over only when Watchtower restarts.

## Notifications

Each run sends its notifications, which means frequent reports for a frequent schedule.
The [`notification-report-skip-unchanged`](../../configuration/notifications/index.md#notification_report_skip_unchanged) configuration option skips the report of a run in which nothing happened.

## Metrics

Each run counts as a scan in the [metrics](../../http-api/endpoints/metrics/index.md).
The gauges there describe the last run alone, so use the `_total` counters to follow containers across schedules.

## Interactions

- The [`update-on-start`](../../configuration/scheduling/index.md#update_on_start) run checks every monitored container, whatever its schedule.
- The [`update-on-container-start`](../update-on-container-start/index.md) runs check the new containers, whatever their schedule.
- The HTTP API [`update`](../../http-api/endpoints/update/index.md) endpoint checks its containers, whatever their schedule.
- The label has no effect with [`run-once`](../../configuration/scheduling/index.md#run_once). Watchtower logs a warning when the two options are combined.
- The label has no effect while the HTTP API update endpoint is active without [`http-api-periodic-polls`](../../configuration/scheduling/index.md#http_api_periodic_polls).
