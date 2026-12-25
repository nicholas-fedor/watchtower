---
title: Container Selection
weight: 3
---
## Include Stopped Containers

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
See [Stopped Containers by Label](../../getting-started/container-selection/#stopped-containers-by-label) and [Label Precedence](../../getting-started/container-selection/#label-precedence).

{{< /callout >}}

## Revive Stopped Containers

Restarts stopped containers after their images are updated.

```text
            Argument: --revive-stopped
Environment Variable: WATCHTOWER_REVIVE_STOPPED
                Type: Boolean
             Default: false
```

{{< callout type="info" >}}
Requires the [include-stopped](#include-stopped-containers) configuration option or a container's own include-stopped label. Without either, Watchtower updates no stopped containers, so this option has no effect. Watchtower logs a warning at startup when you set this option without the include-stopped configuration option.

A stopped container whose own image is unchanged stays stopped, even when Watchtower recreates it because a container it depends on was updated.

The `com.centurylinklabs.watchtower.revive-stopped` label sets this option for one container.
See [Stopped Containers by Label](../../getting-started/container-selection/#stopped-containers-by-label) and [Label Precedence](../../getting-started/container-selection/#label-precedence).

{{< /callout >}}

## Include Restarting Containers

Includes containers in the restarting state for monitoring and updates.

```text
            Argument: --include-restarting
Environment Variable: WATCHTOWER_INCLUDE_RESTARTING
                Type: Boolean
             Default: false
```

## Enable Label Filter

Restricts monitoring to containers with the `com.centurylinklabs.watchtower.enable` label set to `true` when the `--label-enable` flag is specified.
Without `--label-enable`, containers with this label set to `false` are excluded, while others are monitored by default.

```text
            Argument: --label-enable
Environment Variable: WATCHTOWER_LABEL_ENABLE
                Type: Boolean
             Default: false
```

{{< callout type="info" >}}
When `--label-enable` is unset, containers without the `com.centurylinklabs.watchtower.enable` label or with it set to `true` are monitored, and those with `false` are excluded.

When `--label-enable` is set, only containers with `true` are monitored, ignoring those with `false` or no label.

{{< /callout >}}

{{< callout type="warning" >}}
- Dependencies on excluded containers are ignored. See [Linked Containers](../../advanced-features/linked-containers/).

{{< /callout >}}

## Disable Specific Containers

Excludes containers by container name from monitoring, even if they have the enable label set to `true`.

```text
            Argument: --disable-containers, -x
Environment Variable: WATCHTOWER_DISABLE_CONTAINERS
                Type: Comma- or space-separated string list
             Default: None
```

{{< callout type="info" >}}
Regex patterns are supported. See [Regex Pattern Matching](../../getting-started/container-selection/#regex-pattern-matching) for details.

{{< /callout >}}

{{< callout type="warning" >}}
- Dependencies on excluded containers are ignored. See [Linked Containers](../../advanced-features/linked-containers/).

{{< /callout >}}

## Enable Containers by Label

Restricts monitoring to containers that have at least one of the specified label key-value pairs.

```text
            Argument: --enable-containers-by-label
Environment Variable: WATCHTOWER_ENABLE_CONTAINERS_BY_LABEL
                Type: Comma-separated list of key=value pairs
             Default: None
```

{{< callout type="info" >}}
Values containing commas are not supported.
Use individual `key=value` pairs separated by commas.

{{< /callout >}}

{{< callout type="info" >}}
A label entry with an empty value (`key=`) performs a presence check: the label must exist on the container with any value.
A non-empty value requires an exact match.
A key can be listed more than once, as in `env=prod,env=staging`.
A container then matches when its label has any of those values.

{{< /callout >}}

{{< callout type="warning" >}}
- Dependencies on excluded containers are ignored. See [Linked Containers](../../advanced-features/linked-containers/).

{{< /callout >}}

## Disable Containers by Label

Excludes containers that have any of the specified label key-value pairs from monitoring.

```text
            Argument: --disable-containers-by-label
Environment Variable: WATCHTOWER_DISABLE_CONTAINERS_BY_LABEL
                Type: Comma-separated list of key=value pairs
             Default: None
```

{{< callout type="info" >}}
Values containing commas are not supported. Use individual `key=value` pairs separated by commas.

{{< /callout >}}

{{< callout type="info" >}}
A label entry with an empty value (`key=`) performs a presence check: the label must exist on the container with any value. A non-empty value requires an exact match. A key can be listed more than once, as in `env=dev,env=test`. A container is then excluded when its label has any of those values.

{{< /callout >}}

{{< callout type="warning" >}}
- Dependencies on excluded containers are ignored. See [Linked Containers](../../advanced-features/linked-containers/).

{{< /callout >}}

## Monitor Specific Images

Restricts monitoring to containers whose image name matches one of the supplied image name patterns, even if other selection criteria would include them.

```text
            Argument: --monitor-image-names
Environment Variable: WATCHTOWER_MONITOR_IMAGE_NAMES
                Type: Comma or space-separated string list
             Default: None
```

{{< callout type="info" >}}
Image name patterns include the tag (for example `nginx:latest`).
Regex patterns are supported and anchored to the **full** image name.
See [Regex Pattern Matching](../../getting-started/container-selection/#regex-pattern-matching)
for details.

{{< /callout >}}

{{< callout type="warning" >}}
- Dependencies on excluded containers are ignored. See [Linked Containers](../../advanced-features/linked-containers/).

{{< /callout >}}

## Skip Specific Images

Excludes containers by image name pattern from monitoring, even if they have the enable label set to `true`.

```text
            Argument: --skip-image-names
Environment Variable: WATCHTOWER_SKIP_IMAGE_NAMES
                Type: Comma or space-separated string list
             Default: None
```

{{< callout type="info" >}}
Image name patterns include the tag (for example `nginx:latest`).
Regex patterns are supported and anchored to the **full** image name.
See [Regex Pattern Matching](../../getting-started/container-selection/#regex-pattern-matching)
for details.

{{< /callout >}}

{{< callout type="warning" >}}
- Dependencies on excluded containers are ignored. See [Linked Containers](../../advanced-features/linked-containers/).

{{< /callout >}}

## Scope Filter

Monitors containers with a `com.centurylinklabs.watchtower.scope` label matching the specified value, enabling multiple Watchtower instances.

```text
            Argument: --scope
Environment Variable: WATCHTOWER_SCOPE
                Type: String
             Default: None
```

{{< callout type="info" >}}
Set to `none` to ignore scoped containers.
Without this option, Watchtower takes its scope from the `com.centurylinklabs.watchtower.scope` label of its own container.
Without that label either, it monitors only containers without a scope, as with `none`.

For self-updates, ensure all Watchtower containers share the same `com.centurylinklabs.watchtower.scope` label to guarantee cleanup of renamed containers and old images.
Mismatched labels may prevent detection, leaving resources running.

See [Running Multiple Instances](../../advanced-features/running-multiple-instances/).

{{< /callout >}}

{{< callout type="warning" >}}
- Dependencies on excluded containers are ignored. See [Linked Containers](../../advanced-features/linked-containers/).

{{< /callout >}}

## Label Precedence

Allows container labels, such as `com.centurylinklabs.watchtower.monitor-only`, to override the corresponding configuration options.
See [Label Precedence](../../getting-started/container-selection/#label-precedence) for the options it applies to.

```text
            Argument: --label-take-precedence
Environment Variable: WATCHTOWER_LABEL_TAKE_PRECEDENCE
                Type: Boolean
             Default: false
```

## Use Docker Compose Depends-On

Enables or disables processing of the Docker Compose [`depends_on`](https://docs.docker.com/reference/compose-file/services/#depends_on) configuration for determining container update order.

```text
            Argument: --use-compose-depends-on
Environment Variable: WATCHTOWER_USE_COMPOSE_DEPENDS_ON
                Type: Boolean
             Default: true
```

- By default, Watchtower automatically detects and respects Docker Compose service dependencies.
- When this feature is disabled, only the Watchtower `depends-on` label, Docker links, network mode, and `volumes_from` are used.

{{< callout type="info" >}}
Disabling this is useful when you want to prevent Watchtower from automatically using Docker Compose dependencies but still use explicit Watchtower labels or Docker links for ordering.
For more information on Watchtower's handling of linked containers, please reference the [Linked Containers documentation](../../advanced-features/linked-containers/).

{{< /callout >}}

{{< callout type="warning" >}}
Rolling restarts don't support some dependencies between containers, as [Linked Containers](../../advanced-features/linked-containers/) describes.
When [`rolling-restart`](../../configuration/update-behavior/#rolling-restart) is enabled, the [`use-compose-depends-on`](../../configuration/container-selection/#use-docker-compose-depends-on) configuration option controls whether Docker Compose `depends_on` labels are included in the dependency validation check.

{{< /callout >}}

## Copy Files During Recreate

Copies named files from the old container into the replacement container during an update.

This is a per-container label, not a Watchtower process option. Set [`com.centurylinklabs.watchtower.copy-file`](../../getting-started/container-selection/#container-labels) to a comma-separated list of absolute paths inside the container.

Use this for [Docker Compose configs](https://docs.docker.com/reference/compose-file/configs/) that use `content:` or `environment:`. Compose `file:` configs are bind-mounts and are already preserved.

See [Copy Files](../../advanced-features/copy-files/) for path rules and Compose examples.
