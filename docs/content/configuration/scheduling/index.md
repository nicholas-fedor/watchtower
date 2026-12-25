---
title: Scheduling
weight: 4
---
## Schedule

Defines when and how often Watchtower checks for new images using a [cron expression](https://pkg.go.dev/github.com/robfig/cron/v3#hdr-CRON_Expression_Format).

```text
            Argument: --schedule, -s
Environment Variable: WATCHTOWER_SCHEDULE
                Type: String
             Default: None
```

The schedule takes one of these forms:

- 5 fields: minute, hour, day of month, month, and day of week.
- 6 fields, with a seconds field before the minute.
- A [predefined schedule](https://pkg.go.dev/github.com/robfig/cron/v3#hdr-Predefined_schedules), such as `@daily`.
- An [interval](https://pkg.go.dev/github.com/robfig/cron/v3#hdr-Intervals), such as `@every 6h`, that counts from Watchtower's start.

This example runs daily at 4 AM in Rome:

```yaml
environment:
    WATCHTOWER_SCHEDULE: "0 4 * * *"
    TZ: Europe/Rome
```

{{< callout type="info" >}}
- Don't combine this option with the [`interval`](#interval) configuration option.
- The schedule uses the [time zone](#time-zone) of the Watchtower container, which is UTC by default.
- Avoid the top of the hour, when [GHCR](../../advanced-features/image-cooldown/#github-container-registry-ghcrio) throttles requests. Use a schedule such as `0 17 3 * * *`.

{{< /callout >}}

## Interval

Sets the interval (in seconds) for polling new images. Watchtower exits at startup if the value is zero or negative.

```text
            Argument: --interval, -i
Environment Variable: WATCHTOWER_POLL_INTERVAL
                Type: Integer
             Default: 86400 (24 hours)
```

Don't combine this option with the [`schedule`](#schedule) configuration option.

## Run once

Runs one update session and exits.

```text
            Argument: --run-once, -R
Environment Variable: WATCHTOWER_RUN_ONCE
                Type: Boolean
             Default: false
```

This command updates two containers:

```bash
docker run --rm \
    -v /var/run/docker.sock:/var/run/docker.sock \
    nickfedor/watchtower \
    --run-once \
    nginx redis
```

{{< callout type="info" >}}
- Watchtower sets its own container's restart policy to `no`.
- A run-once Watchtower never updates or restarts its own container, even when the session updates a container it depends on.
- A run-once Watchtower that can identify its own container checks its image and reports a newer one.

{{< /callout >}}

## Time zone

Sets the time zone for Watchtower's logs and for the cron expressions of the [`schedule`](#schedule) configuration option and of [schedule labels](#container-schedules).

```text
            Argument: None
Environment Variable: TZ
                Type: String
             Default: UTC
```

- Use a value from the [TZ Database](https://en.wikipedia.org/wiki/List_of_tz_database_time_zones), such as `Europe/Rome`.
- You can also mount the host's `/etc/localtime` file using `-v /etc/localtime:/etc/localtime:ro`.

## Update on start

Runs an update session at startup, before the scheduled ones.

```text
            Argument: --update-on-start
Environment Variable: WATCHTOWER_UPDATE_ON_START
                Type: Boolean
             Default: false
```

With [`run-once`](#run-once), Watchtower logs a warning and ignores this option.

## Update on container start

Updates each monitored container when it first starts, without waiting for the next scheduled run.

```text
            Argument: --update-on-container-start
Environment Variable: WATCHTOWER_UPDATE_ON_CONTAINER_START
                Type: Boolean
             Default: false
```

With [`run-once`](#run-once), Watchtower logs a warning and ignores this option.

See [Update on Container Start](../../advanced-features/update-on-container-start/).

## Container schedules

Lets a container follow a schedule of its own in place of the [`schedule`](#schedule) or the [`interval`](#interval).
The container's `com.centurylinklabs.watchtower.schedule` label holds that schedule, in any form the [`schedule`](#schedule) configuration option accepts.

```text
            Argument: --container-schedules
Environment Variable: WATCHTOWER_CONTAINER_SCHEDULES
                Type: Boolean
             Default: false
```

The label has no effect with [`run-once`](#run-once) or while the HTTP API update endpoint is active without [`http-api-periodic-polls`](#http-api-periodic-polls).

See [Container Schedules](../../advanced-features/container-schedules/).

## HTTP API periodic polls

Keeps the scheduled updates while the HTTP API's [`update`](../../http-api/endpoints/update/) endpoint is on. Without this option, turning on that endpoint stops them.

```text
            Argument: --http-api-periodic-polls
Environment Variable: WATCHTOWER_HTTP_API_PERIODIC_POLLS
                Type: Boolean
             Default: false
```
