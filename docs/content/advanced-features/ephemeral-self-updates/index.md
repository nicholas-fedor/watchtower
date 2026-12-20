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
    - Stops the old Watchtower container.
    - Creates a new container from the new image with the same configuration.
    - Starts the new Watchtower container.
    - Verifies the new container is running.
    - Removes the old container.
4. When the orchestrator exits, Docker removes its container.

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
| Mechanism             | Renames old container, creates new               | Orchestrator handles stop/create/start            |
| Port conflicts        | Skipped automatically                            | Self-update not skipped when ports are configured |
| Old container cleanup | Deferred to next startup                         | Immediate removal by orchestrator                 |
| Failure recovery      | Old container takes its original name back       | Old container preserved if new one fails          |

## Limitations

- For both update mechanisms, the Watchtower container requires the Docker socket to be mounted as a volume or a Docker host URL.
- The orchestrator container is identified by the `com.centurylinklabs.watchtower.ephemeral-orchestrator` label. Orphaned orchestrators from crashes are cleaned up on Watchtower startup.
- Docker deletes a Watchtower container that runs with the `AutoRemove` option (`docker run --rm`) when the orchestrator stops it. When creating or starting the replacement then fails, Watchtower stays down until you run it again.
