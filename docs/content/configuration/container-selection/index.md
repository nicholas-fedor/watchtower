---
title: Container Selection
weight: 3
---
The [container selection guide](../../getting-started/container-selection/) explains how these options work together.

## Include stopped containers

Includes created and exited containers in monitoring and updates.

```text
            Argument: --include-stopped, -S
Environment Variable: WATCHTOWER_INCLUDE_STOPPED
                Type: Boolean
             Default: false
```

{{< callout type="info" >}}
An interrupted `docker compose up` can leave a replacement that never started, with a name such as `0123456789ab_web-app-1`. Watchtower ignores that replacement as long as the old container exists.

The `com.centurylinklabs.watchtower.include-stopped` label sets this option for one container.
See [Stopped containers by label](../../getting-started/container-selection/#stopped-containers-by-label) and [Label precedence](../../getting-started/container-selection/#label-precedence).

{{< /callout >}}

## Revive stopped containers

Restarts stopped containers after an update of their images.

```text
            Argument: --revive-stopped
Environment Variable: WATCHTOWER_REVIVE_STOPPED
                Type: Boolean
             Default: false
```

{{< callout type="info" >}}
Requires the [include-stopped](#include-stopped-containers) configuration option or a container's own include-stopped label. Watchtower logs a warning at startup when you set this option without the include-stopped configuration option.

A stopped container whose own image didn't change stays stopped, even when Watchtower recreates it because of an update of a container it depends on.

Watchtower postpones the update of a stopped container while [a container that it needs](../../advanced-features/linked-containers/) isn't running.

The `com.centurylinklabs.watchtower.revive-stopped` label sets this option for one container.
See [Stopped containers by label](../../getting-started/container-selection/#stopped-containers-by-label) and [Label precedence](../../getting-started/container-selection/#label-precedence).

{{< /callout >}}

## Include restarting containers

Includes containers in the restarting state for monitoring and updates.

```text
            Argument: --include-restarting
Environment Variable: WATCHTOWER_INCLUDE_RESTARTING
                Type: Boolean
             Default: false
```

## Enable label filter

Limits monitoring to containers whose `com.centurylinklabs.watchtower.enable` label is `true`.
Without this option, Watchtower also monitors the containers without the label.

```text
            Argument: --label-enable
Environment Variable: WATCHTOWER_LABEL_ENABLE
                Type: Boolean
             Default: false
```

## Disable specific containers

Excludes containers by container name from monitoring, even if they have the enable label set to `true`.

```text
            Argument: --disable-containers, -x
Environment Variable: WATCHTOWER_DISABLE_CONTAINERS
                Type: Comma- or space-separated string list
             Default: None
```

{{< callout type="info" >}}
The names can be [regular expressions](../../getting-started/container-selection/#regular-expressions).

{{< /callout >}}

## Enable containers by label

Restricts monitoring to containers that have at least one of the specified label key-value pairs.

```text
            Argument: --enable-containers-by-label
Environment Variable: WATCHTOWER_ENABLE_CONTAINERS_BY_LABEL
                Type: Comma-separated list of key=value pairs
             Default: None
```

{{< callout type="info" >}}
An entry with an empty value (`key=`) matches any value of the label.
To match more than one value of a label, list the key more than once, as in `env=prod,env=staging`.
Values can't contain commas.

{{< /callout >}}

## Disable containers by label

Excludes containers that have any of the specified label key-value pairs from monitoring.

```text
            Argument: --disable-containers-by-label
Environment Variable: WATCHTOWER_DISABLE_CONTAINERS_BY_LABEL
                Type: Comma-separated list of key=value pairs
             Default: None
```

The entries have the same form as those of [Enable containers by label](#enable-containers-by-label).

## Monitor specific images

Limits monitoring to containers whose image name matches one of the patterns.

```text
            Argument: --monitor-image-names
Environment Variable: WATCHTOWER_MONITOR_IMAGE_NAMES
                Type: Comma- or space-separated string list
             Default: None
```

{{< callout type="info" >}}
The patterns are [regular expressions](../../getting-started/container-selection/#regular-expressions) that match the full image name with its tag, such as `nginx:latest`.

{{< /callout >}}

## Skip specific images

Excludes containers by image name pattern from monitoring, even if they have the enable label set to `true`.

```text
            Argument: --skip-image-names
Environment Variable: WATCHTOWER_SKIP_IMAGE_NAMES
                Type: Comma- or space-separated string list
             Default: None
```

The patterns work as in [Monitor specific images](#monitor-specific-images).

## Scope filter

Limits monitoring to containers whose `com.centurylinklabs.watchtower.scope` label has the same value, so that more than one Watchtower instance can run on a host.

```text
            Argument: --scope
Environment Variable: WATCHTOWER_SCOPE
                Type: String
             Default: None
```

{{< callout type="info" >}}
With the value `none`, Watchtower monitors the containers without a scope.

Set the label on the Watchtower container too. An unscoped instance on the same host otherwise removes it at startup.

See [Running Multiple Instances](../../advanced-features/running-multiple-instances/).

{{< /callout >}}

## Label precedence

Allows container labels, such as `com.centurylinklabs.watchtower.monitor-only`, to override the corresponding configuration options.
See [Label precedence](../../getting-started/container-selection/#label-precedence) for the options it applies to.

```text
            Argument: --label-take-precedence
Environment Variable: WATCHTOWER_LABEL_TAKE_PRECEDENCE
                Type: Boolean
             Default: false
```

## Use Docker Compose depends-on

Counts the Docker Compose [`depends_on`](https://docs.docker.com/reference/compose-file/services/#depends_on) entries of a service as dependencies when Watchtower orders updates.

```text
            Argument: --use-compose-depends-on
Environment Variable: WATCHTOWER_USE_COMPOSE_DEPENDS_ON
                Type: Boolean
             Default: true
```

{{< callout type="info" >}}
Turning this off leaves the Watchtower `depends-on` label, Docker links, the network mode, and `volumes_from` as dependencies.
See [Linked Containers](../../advanced-features/linked-containers/).

{{< /callout >}}
