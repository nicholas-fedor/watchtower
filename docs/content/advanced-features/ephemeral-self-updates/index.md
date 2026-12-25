---
title: Ephemeral Self-Updates
weight: 1
---
By default, Watchtower updates itself by renaming its own container and starting a new one next to it, which a [published port](../../getting-started/updating-watchtower/#port-configuration-limitation) prevents. An ephemeral self-update also works with published ports, since a short-lived second container, the orchestrator, stops the old Watchtower before it starts the new one.

## Configuration

{{< tabs >}}

{{< tab name="Docker Compose" >}}
```yaml {filename="docker-compose.yml"}
services:
    watchtower:
        image: nickfedor/watchtower
        restart: unless-stopped
        volumes:
            - /var/run/docker.sock:/var/run/docker.sock
        environment:
            - WATCHTOWER_EPHEMERAL_SELF_UPDATE=true
```

{{< /tab >}}

{{< tab name="Docker CLI" >}}
```bash
docker run -d \
    --name watchtower \
    -v /var/run/docker.sock:/var/run/docker.sock \
    --restart unless-stopped \
    nickfedor/watchtower \
    --ephemeral-self-update
```

{{< /tab >}}

{{< /tabs >}}

## How it works

1. Watchtower pulls its new image and starts the orchestrator from it.
2. The orchestrator renames the old Watchtower container and creates the new one with the same configuration.
3. It replaces the old container with the new one and checks that the new one runs.
4. It removes the old container and exits, and Docker removes the orchestrator.

### Failed and interrupted self-updates

If Docker can't create the new container, the old one keeps running. If the new container can't start, the orchestrator removes it and starts the old one again.

If Docker or the host stops during the self-update, the old container starts again together with Docker. It then starts the new container or retries the update at the next check. This requires the `always` or `unless-stopped` restart policy.

{{< callout type="warning" >}}
**Containers with the `AutoRemove` option (`docker run --rm`)**

Docker deletes such a Watchtower container when the orchestrator stops it. If the new container then can't start, Watchtower stays down until you run it again.

{{< /callout >}}

### Settings of the orchestrator

The orchestrator takes these settings from Watchtower:

- The Docker connection, including the mount of a local socket
- Networks, extra hosts, and DNS settings
- Security options and user namespace mode
- Log level, log format, and log driver

Docker deletes the orchestrator's log with its container. A log driver that stores logs elsewhere, such as `journald` or `syslog`, keeps it.
