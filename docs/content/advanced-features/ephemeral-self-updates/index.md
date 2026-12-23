---
title: Ephemeral Self-Updates
weight: 1
---
## Overview

{{< callout type="warning" >}}
This is an experimental feature
{{< /callout >}}

The ephemeral self-update mechanism is an alternative to the default rename-based approach. It uses a short-lived orchestrator container to perform the container replacement, providing a more atomic handoff between old and new Watchtower instances.

## How It Works

1. Watchtower finds a new version of its own image and pulls it.
2. Watchtower creates a short-lived orchestrator container from the new image.
3. The orchestrator replaces Watchtower:
    - Renames the old Watchtower container, which keeps running.
    - Creates a new container from the new image with the same configuration.
    - Stops the old Watchtower container.
    - Starts the new Watchtower container.
    - Verifies the new container is running.
    - Removes the old container.
4. When the orchestrator exits, Docker removes its container.

### Failed and Interrupted Self-Updates

If Docker cannot create the new container, the old one keeps running. If the new container cannot start, the orchestrator removes it and starts the old one again.

If Docker or the host stops during the self-update, the old container restarts together with Docker. It then starts the new container or, when that fails, takes its original name back and retries the update at the next check. This requires the `always` or `unless-stopped` restart policy.

{{< callout type="info" >}}
Docker does not restart a stopped container that has the `unless-stopped` restart policy. Before the orchestrator stops the old container, it sets that container's policy to `always`. The new container keeps `unless-stopped`.
{{< /callout >}}

### What the Orchestrator Takes from Watchtower

The orchestrator connects to the Docker daemon the same way Watchtower does. It uses these settings of Watchtower's:

- Docker connection settings, whether you set them as flags or as environment variables.
- The mount of a local Docker socket, such as a socket proxy's.
- Networks.
- Extra hosts, DNS settings, security options, and user namespace mode.
- Log level, log format setting, and log driver.

A log driver that stores logs outside the container, such as `journald` or `syslog`, keeps the orchestrator's output after Docker removes it. The orchestrator has no terminal, so the default `auto` log format writes logfmt even when Watchtower writes pretty output.

## Enabling Ephemeral Self-Updates

{{< tabs >}}

{{< tab name="Docker Compose" >}}
```yaml {filename="docker-compose.yml"}
services:
    watchtower:
        image: nickfedor/watchtower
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
    -e WATCHTOWER_EPHEMERAL_SELF_UPDATE=true \
    nickfedor/watchtower
```

{{< /tab >}}

{{< /tabs >}}

## Differences from Default Self-Update

| Aspect                | Default (Rename)                                 | Ephemeral                                         |
|-----------------------|--------------------------------------------------|---------------------------------------------------|
| Mechanism             | Renames old container, creates new               | Orchestrator handles create/stop/start            |
| Port conflicts        | Skipped automatically                            | Self-update not skipped when ports are configured |
| Old container cleanup | Deferred to next startup                         | Immediate removal by orchestrator                 |
| Failure recovery      | Old container takes its original name back       | Old container starts again under its own name     |

## Limitations

- For both update mechanisms, the Watchtower container requires the Docker socket to be mounted as a volume or a Docker host URL.
- The orchestrator container is identified by the `com.centurylinklabs.watchtower.ephemeral-orchestrator` label. Orphaned orchestrators from crashes are cleaned up on Watchtower startup.
- Docker deletes a Watchtower container that runs with the `AutoRemove` option (`docker run --rm`) when the orchestrator stops it. When the new container then fails to start, or Docker stops before it runs, Watchtower stays down until you run it again.
