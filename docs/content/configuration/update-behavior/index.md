---
title: Update Behavior
weight: 9
---
These options control how Watchtower applies an update that it finds in a registry or through [Git monitoring](../../advanced-features/git-monitoring/#interaction-with-other-update-options).

## Replacements

Watchtower keeps the old container until its replacement has started:

1. Watchtower creates the replacement while the old container still runs. When it uses the network, a link, or the volumes of another container in the same update, Watchtower first starts that container's replacement.
2. Watchtower stops the old container and renames it.
3. The replacement takes the container's name and starts. With the no-restart configuration option, it takes the name but doesn't start. The replacement of a stopped container doesn't start either, unless that container has an update of its own and [revive-stopped](../container-selection/#revive-stopped-containers) applies to it.
4. Watchtower removes the old container once every replacement has taken over. With [rolling restarts](#rolling-restart), it first waits for the health checks of the replacements.

A replacement keeps the bind mounts and named volumes but loses the files in the old container's writable layer. After an update, its [anonymous volumes](#remove-anonymous-volumes) are new and empty too. A [`copy-file`](../../advanced-features/copy-files/) label carries over the files it names from both.

In a [local path context](../../advanced-features/git-monitoring/#local-path-context), Docker Compose recreates the containers of the updated services instead. They keep their anonymous volumes, but the `copy-file` label has no effect.

### Failed replacements

When Watchtower can't create or start a replacement, it removes the replacement and restores the old container under its name. The old container can't run again in these cases:

- **It uses the network or a legacy link of a container that was already replaced.** Watchtower recreates it from the image it already ran and reports the failed update. The recreated container keeps its anonymous volumes.
- **It has the Docker `AutoRemove` option (`docker run --rm`).** Docker deletes such a container when it stops, so Watchtower can't restore it. When Docker may still be removing it, Watchtower keeps the replacement under `NAME-replacement-ID` and reports the failure.

### Interrupted updates

During an update, the containers have these temporary names. `NAME` is the container's name and `ID` is the old container's short ID.

| Name                       | Container                                                 |
| -------------------------- | --------------------------------------------------------- |
| `NAME-replacement-ID`      | The replacement, until the old container steps aside      |
| `NAME-replaced-ID`         | The old container, which was running before the update    |
| `NAME-replaced-stopped-ID` | The old container, which wasn't running before the update |

If Watchtower stops during an update, containers can keep these names. The next session removes the old container when its replacement has taken over. Otherwise, it gives the old container its name back and starts it if it ran before the update. Watchtower never removes a running container in this step and doesn't update a container while it has a temporary name.

Watchtower can't finish or undo the update itself in these cases:

- **`NAME-replacement-ID` exists without the old container.** It's the last copy of the container's configuration, so Watchtower keeps it. Rename it to `NAME`, then start it if the container should run. With [`no-restart`](#disable-container-restart), leave it stopped.
- **Docker failed to remove a container named `NAME`.** Remove it yourself. Until then, each session logs a warning.
- **Stopped containers that used the network of a container with the `AutoRemove` option are missing.** Watchtower has to remove them before that container stops. Recreate them yourself.

## Disable container restart

Leaves the replacements of updated containers stopped. Use it when systemd or another tool starts your containers.

```text
            Argument: --no-restart
Environment Variable: WATCHTOWER_NO_RESTART
                Type: Boolean
             Default: false
```

{{< callout type="info" >}}
This option doesn't apply to Watchtower's own container, which always starts again after a self-update.

{{< /callout >}}

## Rolling restart

Updates containers one at a time. After a container with a health check, Watchtower waits up to 5 minutes for the check to pass before it goes on.

```text
            Argument: --rolling-restart
Environment Variable: WATCHTOWER_ROLLING_RESTART
                Type: Boolean
             Default: false
```

{{< callout type="info" >}}
- When a container becomes unhealthy or the 5 minutes run out, Watchtower logs a warning and continues with the next one. The container keeps its new image.
- Watchtower removes [old images](#cleanup-old-images) at the end of the session, which takes more disk space until then.

{{< /callout >}}

{{< callout type="warning" >}}
Watchtower exits at startup when a monitored container depends on another monitored container or uses `volumes_from`. [Linked Containers](../../advanced-features/linked-containers/#automatic-detection) describes the dependencies that don't count.

{{< /callout >}}

## Disk space max

Stops an update session before it starts when Docker's images use this much disk space or more.

```text
            Argument: --disk-space-max
Environment Variable: WATCHTOWER_DISK_SPACE_MAX
                Type: String
             Default: None
```

- Sizes are bare bytes or a number with a unit, such as `40GB` or `1.5TB`. Units are decimal (`B`, `KB`, `MB`, `GB`, `TB`, `PB`) or binary (`KiB`, `MiB`, `GiB`, `TiB`, `PiB`).
- The limit covers images. It isn't the free space of the host and doesn't count volumes, container writable layers, or the build cache.

See [Disk Usage Monitor](../../advanced-features/disk-usage-monitor/).

## Disk space warn

Logs a warning when Docker's images use this much disk space or more. The session continues.

```text
            Argument: --disk-space-warn
Environment Variable: WATCHTOWER_DISK_SPACE_WARN
                Type: String
             Default: None
```

- The value is a size, as for [`disk-space-max`](#disk-space-max), or a percentage of that option, such as `80%`.
- A percentage needs `disk-space-max` and must be greater than 0 and less than 100.
- A size also works without `disk-space-max`. If you set both, the size must be below `disk-space-max`.

See [Disk Usage Monitor](../../advanced-features/disk-usage-monitor/).

## Cleanup old images

Removes the old images of updated containers.

```text
            Argument: --cleanup
Environment Variable: WATCHTOWER_CLEANUP
                Type: Boolean
             Default: false
```

{{< callout type="info" >}}
The `com.centurylinklabs.watchtower.cleanup` label sets this option for one container, except for Watchtower's own.
See [Label precedence](../../getting-started/container-selection/#label-precedence).

Watchtower keeps an old image while another container uses it, even a stopped one, or while the image has a tag that you added, such as `app:rollback`. A tag of the form `git-` and 12 hexadecimal characters doesn't keep the image, because Watchtower gives its Git builds such tags. Watchtower also keeps the image when cleanup is off for another container that ran it and got an update in the same session.

{{< /callout >}}

## Remove anonymous volumes

Deletes the anonymous volumes of updated containers. Named volumes aren't affected.

```text
            Argument: --remove-volumes
Environment Variable: WATCHTOWER_REMOVE_VOLUMES
                Type: Boolean
             Default: false
```

{{< callout type="info" >}}
- A container that Watchtower recreates without an update, such as a dependent of an updated container, keeps its anonymous volumes.
- Docker removes the anonymous volumes of a container with the `AutoRemove` option whenever it stops, whether this option is on or off.

{{< /callout >}}

## Container stop timeout

Sets how long a container has to stop before Docker kills it. Watchtower exits at startup if the value is negative.

```text
            Argument: --stop-timeout
Environment Variable: WATCHTOWER_TIMEOUT
                Type: Duration (e.g., 30s, 1m, 5m)
             Default: 30s
```

- A number without a unit, such as `60`, is in seconds.
- A timeout set on the container takes precedence, such as [`docker run --stop-timeout`](https://docs.docker.com/reference/cli/docker/container/run/#stop-timeout) or [`stop_grace_period`](https://docs.docker.com/reference/compose-file/services/#stop_grace_period) in Compose. Watchtower ignores a value of `-1`, which tells Docker to wait forever.

## Monitor only

Reports new images without updating the containers. Notifications and lifecycle hooks still run.

```text
            Argument: --monitor-only
Environment Variable: WATCHTOWER_MONITOR_ONLY
                Type: Boolean
             Default: false
```

{{< callout type="info" >}}
- The `com.centurylinklabs.watchtower.monitor-only` label sets this option for one container. See [Label precedence](../../getting-started/container-selection/#label-precedence).
- Watchtower may still pull an image to compare it.

{{< /callout >}}

## Disable image pulling

Updates containers from images in the local store, such as images you build yourself, and never pulls an image.

```text
            Argument: --no-pull
Environment Variable: WATCHTOWER_NO_PULL
                Type: Boolean
             Default: false
```

- The `com.centurylinklabs.watchtower.no-pull` label sets this option for one container. See [Label precedence](../../getting-started/container-selection/#label-precedence).
- [Interaction with other update options](../../advanced-features/git-monitoring/#interaction-with-other-update-options) describes the effect on Git-monitored containers.

{{< callout type="warning" >}}
**Set this option for images you build locally**

Without it, Watchtower can replace a local build with the registry's image when the registry serves an image under the same name. The update check can also fail while the registry is unreachable.

{{< /callout >}}

{{< callout type="warning" >}}
**Rebuilding an image on the containerd image store**

The containerd image store deletes the old image when a rebuild moves its tag, even while a container runs it.
Unless an update check found the container before the rebuild, Watchtower then reports that it can't recreate the container. Recreate it yourself, such as with `docker compose up -d`.

{{< /callout >}}

## Changelog links

Links notifications to the release notes of the new version. Without this option, reports link to the project's list of releases and the `default-legacy` template doesn't add a link.

```text
            Argument: --enable-changelog
Environment Variable: WATCHTOWER_ENABLE_CHANGELOG
                Type: Boolean
             Default: false
```

The `com.centurylinklabs.watchtower.enable-changelog` label sets this option for one container. See [Label precedence](../../getting-started/container-selection/#label-precedence).

See [Changelog resolution](../../notifications/templates/#changelog-resolution) for the `com.centurylinklabs.watchtower.changelog-url` label and [Versioned release links](../../notifications/templates/#versioned-release-links) for how Watchtower finds the link.

## Ephemeral self-update

Updates Watchtower through a short-lived second container instead of renaming the running one.
See [Ephemeral Self-Updates](../../advanced-features/ephemeral-self-updates/).

```text
            Argument: --ephemeral-self-update
Environment Variable: WATCHTOWER_EPHEMERAL_SELF_UPDATE
                Type: Boolean
             Default: false
```

The option has no effect with [`run-once`](../scheduling/#run-once).
