---
title: Copy Files
weight: 6
---
A container that Watchtower recreates keeps its bind mounts and named volumes but loses the files in its writable layer. The `com.centurylinklabs.watchtower.copy-file` label names files that Watchtower copies to the replacement container.

You need the label for [Docker Compose configs](https://docs.docker.com/reference/compose-file/configs/) that use `content:` or `environment:`, since Compose writes them into the container after creating it. This applies even when the config's target is inside a volume. A config that uses `file:` is a bind mount and carries over without the label.

Watchtower reads the files before it stops the container, so the copies can miss what the container writes during its shutdown. Keep such data in a named volume or a bind mount, and don't label it.

The label has no effect in a [local path context](../git-monitoring/#local-path-context), where Docker Compose recreates the containers and keeps their anonymous volumes.

## Setting the label

The value is a comma-separated list of absolute paths inside the container.

{{< tabs >}}

{{< tab name="Docker Compose" >}}

```yaml
services:
    app:
        image: example/app:latest
        configs:
            - source: app_config
              target: /etc/app/config.yml
        labels:
            - "com.centurylinklabs.watchtower.copy-file=/etc/app/config.yml"

configs:
    app_config:
        content: |
            listen: 0.0.0.0:8080
```

{{< /tab >}}

{{< tab name="Docker CLI" >}}

```bash
docker run -d \
    --label=com.centurylinklabs.watchtower.copy-file=/etc/app/config.yml \
    example/app:latest
```

{{< /tab >}}

{{< tab name="Dockerfile" >}}

```dockerfile
LABEL com.centurylinklabs.watchtower.copy-file="/etc/app/config.yml"
```

{{< /tab >}}

{{< /tabs >}}

## Path rules

Watchtower copies a file when its path is absolute and contains no `..`. It creates missing parent directories with mode `0755`.

### Paths under a mount

When the path is inside a writable mount, Watchtower reads the file from the mount and writes it back on every update. This has two consequences:

- Watchtower overwrites a change that another process makes to the file during the update.
- The file stays in the mount when the update fails, where the old container sees it too.

Don't label a file in a mount that another process writes to.

### Skipped files

Watchtower logs these paths and continues with the update:

- The path is itself a mount destination, which carries over on its own.
- The path is under a read-only mount.
- The file doesn't exist.
- The container has a read-only root filesystem, even when the path is under a writable volume.

### Failed updates

In these cases, Watchtower doesn't update the container and leaves it running:

- The path isn't absolute or contains `..`.
- The path is a directory or a symlink.
- The file is over 1 MiB.
- The labeled files that Watchtower has read but not yet written into a replacement add up to more than 16 MiB.

When Docker can't write a file into the replacement container, Watchtower [discards the replacement](../../configuration/update-behavior/#failed-replacements) and keeps or restores the old container. It can't restore a container with the `AutoRemove` option that has already stopped.

## Anonymous volumes

Each update gives a container new, empty anonymous volumes. Watchtower writes the labeled files back into them but nothing else from the old volumes. The [`remove-volumes`](../../configuration/update-behavior/#remove-anonymous-volumes) configuration option deletes the old volumes after the update.

A container that Watchtower recreates because of another container [keeps its anonymous volumes](../../configuration/update-behavior/#remove-anonymous-volumes), unless it has the Docker `AutoRemove` option. Before an update, move the data that you need from the anonymous volumes of such a container to a named volume.

## File ownership

Each file keeps its numeric owner and its permissions, apart from the setuid, setgid, and sticky bits. The user that the container or the new image sets doesn't change the owner, so a new image that runs as another user may not be able to read the file.

{{< callout type="info" >}}
**Daemons with user namespace remapping**

On a daemon with [`userns-remap`](https://docs.docker.com/engine/security/userns-remap/), Watchtower gives each copied file to the container's configured user and group. A user given by name must exist in the new image. For a container without a configured user, the update fails unless the files belong to root.

This needs Docker Engine [29.7.0](https://docs.docker.com/engine/release-notes/29/#2970) or later. Earlier versions give the files to `65534:65534`.

{{< /callout >}}
