# Scheduling

## Schedule

Defines when and how often Watchtower checks for new images using a [cron expression](https://pkg.go.dev/github.com/robfig/cron/v3#hdr-CRON_Expression_Format){target="_blank" rel="noopener noreferrer"}. The schedule takes one of these forms:

- 5 fields: minute, hour, day of month, month and day of week.
- 6 fields, with a seconds field before the minute.
- A [predefined schedule](https://pkg.go.dev/github.com/robfig/cron/v3#hdr-Predefined_schedules){target="_blank" rel="noopener noreferrer"}, such as `@daily`.
- An [interval](https://pkg.go.dev/github.com/robfig/cron/v3#hdr-Intervals){target="_blank" rel="noopener noreferrer"}, such as `@every 6h`, counted from when Watchtower starts.

Example: `--schedule "0 4 * * *"` and `--schedule "0 0 4 * * *"` both run daily at 4 AM.

```text
            Argument: --schedule, -s
Environment Variable: WATCHTOWER_SCHEDULE
                Type: String
             Default: None
```

!!! Note
    - Cannot be used with the [`interval`](#interval) configuration option.
    - Requires a time zone set via `TZ` or a mounted `/etc/localtime` file. See [Time Zone](#time_zone).
    - Shared registry buckets, such as GHCR's for `lscr.io/linuxserver/*` images, are empty for the first minute or two of every hour. Pick a minute away from `:00`, for example `0 17 3 * * *`. See [GitHub Container Registry](../../advanced-features/image-cooldown/index.md#github_container_registry_ghcrio).

## Interval

Sets the interval (in seconds) for polling new images. Watchtower exits at startup if the value is zero or negative.

```text
            Argument: --interval, -i
Environment Variable: WATCHTOWER_POLL_INTERVAL
                Type: Integer
             Default: 86400 (24 hours)
```

!!! Note
    Cannot be used with `--schedule`.
    Overrides cron-based scheduling.

## Run Once

Triggers a single update attempt for specified containers and exits immediately.

```text
            Argument: --run-once, -R
Environment Variable: WATCHTOWER_RUN_ONCE
                Type: Boolean
             Default: false
```

!!! Note
    - Watchtower automatically sets its own restart policy to `no` in run-once mode to prevent unwanted restarts.
    - A run-once Watchtower never updates or restarts its own container, even when the session updates a container it depends on.
    - A run-once Watchtower that can identify its own container checks its image and reports a newer one. It doesn't check the images of other Watchtower containers, since they belong to other instances.

## Time Zone

Sets the time zone for Watchtower's logs and for the cron expressions of the `--schedule` flag and of [schedule labels](#container_schedules).

```text
            Argument: None
Environment Variable: TZ
                Type: String
             Default: UTC
```

- To specify a time zone, use a value from the [TZ Database](https://en.wikipedia.org/wiki/List_of_tz_database_time_zones){target="_blank" rel="noopener noreferrer"} (e.g., `Europe/Rome`).
- Alternatively, mount the host's `/etc/localtime` file using `-v /etc/localtime:/etc/localtime:ro`.

## Update on Start

Performs an update check on startup.
If a schedule is configured (via --schedule or --interval), then Watchtower continues with periodic updates.

```text
            Argument: --update-on-start
Environment Variable: WATCHTOWER_UPDATE_ON_START
                Type: Boolean
             Default: false
```

!!! Note
    If used with [`run-once`](#run_once), a warning is logged and [`run-once`](#run_once) takes precedence.

## Update on Container Start

Updates each monitored container when it first starts, without waiting for the next scheduled run.
A container counts as new when it didn't exist when Watchtower started and no update created it.

```text
            Argument: --update-on-container-start
Environment Variable: WATCHTOWER_UPDATE_ON_CONTAINER_START
                Type: Boolean
             Default: false
```

Watchtower follows the Docker daemon's container events and runs one update session for the new containers.
That session checks only those containers and runs its pre-check and post-check [lifecycle hooks](../../advanced-features/lifecycle-hooks/index.md) only in them.
A container that depends on an updated container still restarts with it.

!!! Note
    - Watchtower waits until no further container has started for 10 seconds, for at most a minute. Containers started together, such as a Compose project, then share one session.
    - Only a container's first start counts. Watchtower doesn't act when a container restarts or when one that existed at Watchtower's startup starts.
    - Watchtower never updates its own containers this way.
    - To leave one container out, set its `com.centurylinklabs.watchtower.update-on-container-start` label to `false`. The container still updates on the schedule and still restarts with a container it depends on. The label can't turn the option on for a container.
    - Each session sends its notifications and counts as a scan in the [metrics](../../http-api/endpoints/metrics/index.md), as a scheduled run does.
    - The option doesn't need [`http-api-periodic-polls`](#http_api_periodic_polls) when the HTTP API update endpoint is active.
    - A socket proxy must allow the events endpoint. Without it, Watchtower looks for new containers once a minute.
    - Watchtower logs a warning when the option is combined with [`run-once`](#run_once), where it has no effect.

## Container Schedules

Lets a container follow a schedule of its own in place of the [`schedule`](#schedule) or the [`interval`](#interval).
The container's `com.centurylinklabs.watchtower.schedule` label holds that schedule, in any form the [`schedule`](#schedule) configuration option accepts.

```text
            Argument: --container-schedules
Environment Variable: WATCHTOWER_CONTAINER_SCHEDULES
                Type: Boolean
             Default: false
```

This example turns the option on and checks `app` for a new image every Saturday at 4 AM, while the other containers keep the schedule Watchtower runs with:

```yaml
services:
  watchtower:
    image: nickfedor/watchtower
    volumes:
      - /var/run/docker.sock:/var/run/docker.sock
    environment:
      WATCHTOWER_CONTAINER_SCHEDULES: "true"
  app:
    image: example/app
    labels:
      com.centurylinklabs.watchtower.schedule: "0 0 4 * * 6"
```

A scheduled run checks only the containers that follow the schedule it runs for and runs its pre-check and post-check [lifecycle hooks](../../advanced-features/lifecycle-hooks/index.md) only in them.
The run still takes all monitored containers into account.
That lets a container restart with a container it depends on, even when the two follow different schedules.

!!! Note
    - Schedules with a run at the same moment share that run. A run that comes while another update is in progress waits for it. Watchtower skips a run of a schedule whose previous run hasn't finished.
    - Watchtower reads the label of a new or recreated container about 10 seconds after the Docker daemon reports it. A socket proxy must allow the events endpoint. Without it, Watchtower reads the labels once a minute.
    - An `@every` interval in a label first runs one interval after Watchtower starts if a container has the label by then and otherwise one interval after Watchtower first finds a container with it. The count starts over when Watchtower restarts and when a container has the label again after a run found none with it.
    - To update the labeled containers alone, pass `--schedule ""` on the command line. An empty `WATCHTOWER_SCHEDULE` environment variable counts as unset, which leaves the default [`interval`](#interval).
    - The [`update-on-start`](#update_on_start) run, the [`update-on-container-start`](#update_on_container_start) runs and the HTTP API [`update`](../../http-api/endpoints/update/index.md) endpoint check their containers whatever their schedule.
    - Containers that depend on each other are best given the same schedule. Otherwise the dependent container restarts when its dependency updates and again at its own update.
    - Each run sends its notifications, which means frequent reports for a frequent schedule. The [`notification-report-skip-unchanged`](../notifications/index.md#notification_report_skip_unchanged) configuration option skips the report of a run in which nothing happened.
    - Each run counts as a scan in the [metrics](../../http-api/endpoints/metrics/index.md). The gauges there describe the last run alone, so use the `_total` counters to follow containers across schedules.
    - An empty label counts as unset. Watchtower ignores a label that is no cron expression and logs a warning about it.
    - Without this option, Watchtower logs a warning about a container that has the label and ignores it.
    - The label has no effect with [`run-once`](#run_once) or while the HTTP API update endpoint is active without [`http-api-periodic-polls`](#http_api_periodic_polls).

## HTTP API Periodic Polls

Enables periodic updates when the HTTP API update endpoint is active.

```text
            Argument: --http-api-periodic-polls
Environment Variable: WATCHTOWER_HTTP_API_PERIODIC_POLLS
                Type: Boolean
             Default: false
```

!!! Note
    - Requires the [`update`](../../http-api/endpoints/update/index.md) endpoint to be enabled via the [`http-api-endpoints`](../http-api/index.md#http_api_endpoints) configuration option.
    - The deprecated [`http-api-update`](../http-api/index.md#http_api_update) configuration option still works until Watchtower v2. (See [Deprecated Configuration Options](../http-api/index.md#deprecated_configuration_options)).
