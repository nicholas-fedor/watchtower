---
title: Update Behavior
weight: 9
---
These options apply after Watchtower has decided a container is stale.
The default staleness signal is a registry digest change.
[Git monitoring](../git-monitoring/) is an alternate signal that still ends in this same container update process (or Compose apply for a local path context).
See [Advanced Features → Git Monitoring](../../advanced-features/git-monitoring/#interaction-with-other-update-options).

## Replacements

Watchtower keeps the old container until its replacement has started. It replaces each container in these steps:

1. Watchtower creates the replacement while the old container still runs.
2. Watchtower stops the old container and renames it aside.
3. The replacement takes the container's name. Watchtower starts it when the old container was running, unless you set the no-restart configuration option. Watchtower also starts the replacement of a stopped container that has an update of its own when revive-stopped applies to that container. The revive-stopped configuration option and the container's revive-stopped label decide that together, as [Label Precedence](../../getting-started/container-selection/#label-precedence) describes. Watchtower leaves a stopped container stopped when it recreates that container because another container changed.
4. Watchtower removes the old container once every replacement has taken over, including one it leaves stopped. With [rolling restarts](#rolling-restart), it removes the old containers after their replacements' health waits.

A replacement that refers to another container recreated in the same update, through its network, a link or volumes-from, waits for that container's replacement. Watchtower creates it at step 3 instead of step 1.

### Temporary Names

During an update, the containers involved have these names. `NAME` is the container's name and `ID` is the old container's short ID.

| Name                       | Container                                                 |
| -------------------------- | --------------------------------------------------------- |
| `NAME-replacement-ID`      | The replacement, until the old container steps aside      |
| `NAME-replaced-ID`         | The old container, which was running before the update    |
| `NAME-replaced-stopped-ID` | The old container, which wasn't running before the update |

Watchtower doesn't update a container while it has a temporary name.

### Failed Replacements

When Watchtower can't create or start a replacement, it removes the replacement and gives the old container its name back. An old container that ran before the update then starts again. When the replacement fails before the old container stops, the old container never stops. When the replacement of a container that joins another container's network or has a legacy link to it fails after the other container's replacement has taken over, the old container can't run again. Docker binds it to the other container's old copy, which Watchtower removes. Watchtower instead recreates it from the image it already ran so it uses the other container's replacement. The recreated container keeps its anonymous volumes and its running state, and Watchtower reports the failed update.

### Containers Removed on Stop

Docker deletes a running container with the `AutoRemove` option (`docker run --rm`) when it stops, so Watchtower can't restore it after a failed replacement. Watchtower also handles these containers differently in the following ways:

- Watchtower skips such a container if Docker deleted it before the stop, as after a one-off job ends.
- When its stop fails while Docker may still be removing it, Watchtower keeps the replacement under `NAME-replacement-ID` and reports the failure.
- Watchtower removes the stopped containers that join such a container before it stops. They can't run without it, and Podman refuses to delete it while they exist. Their replacements come from the configuration Watchtower read when the update began. If Watchtower stops before it creates them, recreate those containers yourself.

### Interrupted Updates

If Watchtower stops during an update, containers can keep a temporary name. The next session finishes or undoes the update, and each later session retries what it leaves. The next session never removes a running container. A later session handles a container that starts while the next session works on it.

For an old container under `NAME-replaced-ID` or `NAME-replaced-stopped-ID`, the next session checks which container has `NAME`:

| Container with `NAME`                                                   | What the next session does                                                                                                                                                                                                                                                                             |
| ----------------------------------------------------------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------ |
| None                                                                    | Gives the old container its name back. An old container under `NAME-replaced-ID` starts first and keeps its temporary name when it can't start. One under `NAME-replaced-stopped-ID` stays stopped.                                                                                                    |
| A container Docker is removing                                          | Handles the old container as when no container has `NAME`. When Docker hasn't finished the removal, the old container keeps its temporary name until a later session.                                                                                                                                  |
| A container Docker failed to remove                                     | Handles the old container as when no container has `NAME`, but it keeps its temporary name. Docker doesn't retry the removal. Until you remove that container, each session warns that it couldn't start the old container when the start fails. Otherwise it warns that it couldn't restore the name. |
| A container that never started, which the update meant to start         | Removes that container, then handles the old container as when no container has `NAME`.                                                                                                                                                                                                                |
| A container that never started, which the update meant to leave stopped | Removes the old container, since that container took over as its replacement.                                                                                                                                                                                                                          |
| A container that has started                                            | Removes the old container once it's stopped.                                                                                                                                                                                                                                                           |
| A container in another Watchtower instance's scope                      | Leaves both containers alone.                                                                                                                                                                                                                                                                          |

The update leaves a replacement stopped in these cases:

- You set the no-restart configuration option.
- The old container is under `NAME-replaced-stopped-ID`, and revive-stopped doesn't apply to it. The revive-stopped configuration option and the container's revive-stopped label decide that together, as [Label Precedence](../../getting-started/container-selection/#label-precedence) describes.
- The old container is under `NAME-replaced-stopped-ID`, and the replacement runs the image the old container ran. Watchtower recreated that container because another container changed.

The next session reads both options from its own configuration, not from the interrupted update. It reads the revive-stopped label from the old container. Turning on the no-restart configuration option before that session makes a replacement that never started take over without starting.

For a replacement under `NAME-replacement-ID` that never started, the next session removes it while its old container exists. When the old container no longer exists or Docker is removing it, the session keeps the replacement as the last copy of its configuration. To restore the container, rename the replacement to `NAME` and start it.

## Disable Container Restart

Stops and removes the old containers and creates new ones with the updated image, but does not start the new containers.
This is useful when an external system (e.g., systemd) manages the container lifecycle.

```text
            Argument: --no-restart
Environment Variable: WATCHTOWER_NO_RESTART
                Type: Boolean
             Default: false
```

{{< callout type="info" >}}
This option does not apply to Watchtower's own container. A self-update always starts the new Watchtower container. The new instance then removes the old container. With the cleanup configuration option, it also removes the old image.

{{< /callout >}}

## Rolling Restart

Restarts containers one at a time to minimize downtime.
This is ideal for zero-downtime deployments with lifecycle hooks.
When containers have health checks configured, Watchtower waits for each container to become healthy before proceeding to the next one.

```text
            Argument: --rolling-restart
Environment Variable: WATCHTOWER_ROLLING_RESTART
                Type: Boolean
             Default: false
```

{{< callout type="info" >}}
When combined with `--cleanup`, image cleanup is deferred until all containers are updated, which may temporarily increase disk usage for large numbers of containers (>50).
This is typically negligible for homelab setups but monitor disk space on resource-constrained hosts.

If a container fails to become healthy within 5 minutes, Watchtower logs a warning but continues with the next container to avoid blocking the entire update process.

{{< /callout >}}

{{< callout type="warning" >}}
**Rolling restarts don't support some container dependencies.**

Watchtower exits at startup when a monitored container has a dependency that rolling restarts can't handle. [Linked Containers](../../advanced-features/linked-containers/) lists which dependencies count.

{{< /callout >}}

## Disk Space Max

Sets the maximum allowed Docker **image** usage and blocks the update session when the usage amount is greater than or equal to the configured allowance.

```text
            Argument: --disk-space-max
Environment Variable: WATCHTOWER_DISK_SPACE_MAX
                Type: String
             Default: unset
```

{{< callout type="warning" >}}
**This is not host free space and does not include volumes, container writable layers, or the build cache.**
{{< /callout >}}

{{< callout type="info" >}}
- Accepted sizes: bare bytes, decimal `B`/`KB`/`MB`/`GB`/`TB`/`PB`, or binary `KiB`/`MiB`/`GiB`/`TiB`/`PiB`.
- A size is a whole or decimal number, such as `40GB` or `1.5TB`.
- This option cannot be a percentage.
- Either this option or [`disk-space-warn`](#disk-space-warn) enables the check and updates the Prometheus image-usage gauges.

{{< /callout >}}

See [Disk Usage Monitor](../../advanced-features/disk-usage-monitor/) for more information.

## Disk Space Warn

Sets a warning threshold for when Docker image usage is greater than or equal to the configured amount.

```text
            Argument: --disk-space-warn
Environment Variable: WATCHTOWER_DISK_SPACE_WARN
                Type: String
             Default: unset
```

{{< callout type="info" >}}
- Accepted sizes: bare bytes, decimal `B`/`KB`/`MB`/`GB`/`TB`/`PB`, or binary `KiB`/`MiB`/`GiB`/`TiB`/`PiB`.
- This option may also be a percent of [`disk-space-max`](#disk-space-max) (for example `80%`).
- A size or percentage is a whole or decimal number, such as `1.5TB` or `62.5%`.
- A percent value requires [`disk-space-max`](#disk-space-max).
- A percent value must be greater than 0 and less than 100.
- When both are set, the warn amount must be less than the max.
- Configuring a warning threshold without a maximum is valid and supported.

{{< /callout >}}

See [Disk Usage Monitor](../../advanced-features/disk-usage-monitor/) for more information.

## Cleanup Old Images

Removes old images after updating containers to free disk space.

```text
            Argument: --cleanup
Environment Variable: WATCHTOWER_CLEANUP
                Type: Boolean
             Default: false
```

{{< callout type="info" >}}
During Watchtower self-updates, cleanup is deferred to the new container to prevent premature image deletion.

Can be set per container via the `com.centurylinklabs.watchtower.cleanup` label.
When one session updates several containers that shared an old image, Watchtower keeps that image unless cleanup is on for each of them.
Watchtower still removes a kept image when a later session updates another container that ran it with cleanup on.
The label has no effect on Watchtower's own containers, whose old images follow this option alone.

See [Label Precedence](../container-selection/#label-precedence).

{{< /callout >}}

## Remove Anonymous Volumes

Deletes anonymous volumes when updating containers.
Named volumes remain unaffected.

```text
            Argument: --remove-volumes
Environment Variable: WATCHTOWER_REMOVE_VOLUMES
                Type: Boolean
             Default: false
```

{{< callout type="info" >}}
A container that Watchtower recreates without an update, such as a dependent of an updated container, keeps its anonymous volumes.
This option removes them once Watchtower updates that container, unless another container still uses them.

Containers with the Docker `AutoRemove` option enabled are automatically removed by the Docker daemon after stopping.
Watchtower skips explicit removal in such cases and waits for the daemon to finish removing the container, so its name is free for the replacement.
When the daemon fails to remove it or has not removed it within a minute, Watchtower removes it itself.
The daemon then removes the anonymous volumes of a running one, even when Watchtower recreates it without an update.
This does not affect named volumes.

{{< /callout >}}

## Container Stop Timeout

Sets the timeout (e.g., `30s`) before forcibly stopping a container during updates. Watchtower exits at startup if the value is negative.

```text
            Argument: --stop-timeout
Environment Variable: WATCHTOWER_TIMEOUT
                Type: Duration (e.g., 30s, 1m, 5m)
              Default: 30s
```

{{< callout type="info" >}}
Bare numeric values (e.g., `60` or `1.5`) without a time unit are interpreted as seconds.
Using a unit suffix (`s`, `m`, etc.) is recommended and required for other time units.

{{< /callout >}}

{{< callout type="info" >}}
A stop timeout set on the container itself takes precedence, such as one set with [`docker run --stop-timeout`](https://docs.docker.com/reference/cli/docker/container/run/#stop-timeout) or the Compose [`stop_grace_period`](https://docs.docker.com/reference/compose-file/services/#stop_grace_period) option.
A container stop timeout of `-1`, which tells Docker to wait indefinitely, is ignored in favor of this option.

{{< /callout >}}

## Monitor Only

Monitors for new images, sends notifications, and runs lifecycle hooks without updating containers.

```text
            Argument: --monitor-only
Environment Variable: WATCHTOWER_MONITOR_ONLY
                Type: Boolean
             Default: false
```

{{< callout type="info" >}}
Images may still be pulled due to Docker API limitations for digest comparison.

Can be set per container via the `com.centurylinklabs.watchtower.monitor-only` label.

See [Label Precedence](../container-selection/#label-precedence).

The `watchtower_containers_stale` [metric](../../http-api/endpoints/metrics/) counts the containers that the last scan found with a newer image and did not update, apart from those it counts as failed or skipped.

{{< /callout >}}

## Disable Image Pulling

Prevents pulling new images from registries, monitoring only local image cache changes.
Useful for locally built images.

```text
            Argument: --no-pull
Environment Variable: WATCHTOWER_NO_PULL
                Type: Boolean
             Default: false
```

{{< callout type="info" >}}
**Watchtower recognizes some local builds without this option.**

Watchtower checks an image against the local image cache when the Docker daemon built it and has never pushed or pulled it.
Docker records this only with the containerd image store and Docker Engine API version 1.53 or later.
On the classic image store, Watchtower recognizes a local build when a registry that never served the image under its name reports it missing or refuses access to it.
With credentials for the registry, Watchtower counts only a missing image or a refusal of the repository itself, since some registries, such as GHCR, answer a rejected password the same way they answer a missing repository.

{{< /callout >}}

{{< callout type="warning" >}}
**Rebuilding an image on the containerd image store**

The containerd image store deletes an image when a rebuild moves its tag, even while a container still runs that image.
Watchtower keeps the configuration of the image a container runs once an update check finds the container or Watchtower recreates it.
A Watchtower instance that kept it before the rebuild still updates the container.
An instance without it, such as one started after the rebuild, cannot tell the container's own settings from that image's defaults.
It reports that it cannot recreate the container, so recreate it yourself, such as with `docker compose up -d`.

{{< /callout >}}

{{< callout type="warning" >}}
**Set this option for other local builds.**

Without it, Watchtower replaces a local build with the registry's image when the registry serves an image under the same name.
The update check of such a build also fails while its registry is unreachable.

{{< /callout >}}

{{< callout type="info" >}}
Can be set per container via the `com.centurylinklabs.watchtower.no-pull` label.

The HTTP API [`/v1/check`](../../http-api/endpoints/check/) endpoint also respects no-pull and inspects the local cache only.

No-pull also skips [Git monitoring](../../advanced-features/git-monitoring/) rebuilds.
`/v1/check` reports no update for a Git-watched container while no-pull applies to it.

See [Label Precedence](../container-selection/#label-precedence).

{{< /callout >}}

## Changelog Links

Adds a release-notes link to notifications, and resolves that link to the exact release being installed rather than the release index.

```text
            Argument: --enable-changelog
Environment Variable: WATCHTOWER_ENABLE_CHANGELOG
                Type: Boolean
             Default: false
```

{{< callout type="warning" >}}
**Extra registry requests**
Resolving the exact release tag requires confirming which tag the maintainer actually published.
Watchtower issues one or two extra manifest requests per updated container on a registry it has already contacted, which roughly doubles that session's manifest requests for the update.

This is why the option is off by default.
With it off, `.Changelog` still resolves to the unversioned release index and costs no requests.
A Git-monitored container never needs the lookup, because its tag is already known.

{{< /callout >}}

{{< callout type="info" >}}
Can be set per container via the `com.centurylinklabs.watchtower.enable-changelog` label.

The `com.centurylinklabs.watchtower.changelog-url` label supplies a changelog URL template but does **not** enable this option.
A template that references `{tag}` stays unresolved until the option is turned on for that container.

See [Label Precedence](../container-selection/#label-precedence) and [Notification Templates](../../notifications/templates/).

{{< /callout >}}

## Ephemeral Self-Update

Uses a short-lived orchestrator container to perform Watchtower self-updates instead of the default rename-based approach.

```text
            Argument: --ephemeral-self-update
Environment Variable: WATCHTOWER_EPHEMERAL_SELF_UPDATE
                Type: Boolean
             Default: false
```

{{< callout type="warning" >}}
This is an experimental feature.
{{< /callout >}}

{{< callout type="info" >}}
The ephemeral self-update mechanism is only active when Watchtower is running in normal daemon mode.
When Watchtower is started with the [`run-once`](../scheduling/#run-once) configuration option, this flag is ignored because the process exits immediately after the initial update pass and there is no continuously running instance to replace.
See [Advanced Features - Ephemeral Self-Updates](../../advanced-features/ephemeral-self-updates/) for details on how this mechanism works.

{{< /callout >}}
