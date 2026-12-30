---
title: Introduction
weight: 1
---
Each page of this section lists options by topic. You can set most options as a command-line argument or as an environment variable of the Watchtower container, and the argument takes precedence:

{{< tabs >}}

{{< tab name="Docker Compose" >}}
```yaml
services:
    watchtower:
        image: nickfedor/watchtower
        environment:
            - WATCHTOWER_CLEANUP=true
        volumes:
            - /var/run/docker.sock:/var/run/docker.sock
        restart: unless-stopped
```

{{< /tab >}}

{{< tab name="Docker CLI" >}}
```bash
docker run -d \
    --name watchtower \
    -v /var/run/docker.sock:/var/run/docker.sock \
    --restart unless-stopped \
    nickfedor/watchtower \
    --cleanup
```

{{< /tab >}}

{{< /tabs >}}

Without any options, Watchtower monitors every running container of the Docker daemon it connects to. See [Container Selection](../../getting-started/container-selection/) for how to leave some of them out.

## Startup errors

Watchtower exits at startup when it finds an error, such as an invalid option. In a container, it first sets its restart policy to `no`, so the container doesn't restart in a loop. When it can't reach the Docker daemon or find its own container, it can't change the policy, and the container may keep restarting.

Check the log for the error and fix the configuration. Then recreate the container, such as with `docker compose up -d --force-recreate watchtower`. If you start the old container again instead, it keeps its old options and the `no` restart policy.

## General options

### Help

Shows the supported arguments.

```text
            Argument: --help
Environment Variable: N/A
                Type: N/A
             Default: N/A
```

### Health check

Checks whether Watchtower runs in the container. It doesn't connect to Docker, so it also passes while the daemon is unreachable. The image's `HEALTHCHECK` instruction uses this argument, so don't start Watchtower with it.

```text
            Argument: --health-check
Environment Variable: None
                Type: N/A
             Default: N/A
```

#### Health check with Podman

Podman ignores the image's health check, since it doesn't read health checks from images in the OCI format ([containers/podman#18904](https://github.com/containers/podman/issues/18904)). Define it in your container configuration instead:

{{< tabs >}}

{{< tab name="Docker Compose" >}}

```yaml
services:
    watchtower:
        image: nickfedor/watchtower:latest
        healthcheck:
            test: ["CMD", "/watchtower", "--health-check"]
        volumes:
            - /run/podman/podman.sock:/var/run/docker.sock
```

{{< /tab >}}

{{< tab name="Podman CLI" >}}

```bash
podman run -d \
    --name watchtower \
    --health-cmd '["/watchtower", "--health-check"]' \
    -v /run/podman/podman.sock:/var/run/docker.sock \
    nickfedor/watchtower
```

{{< /tab >}}

{{< tab name="Quadlet" >}}

```ini
[Container]
Image=docker.io/nickfedor/watchtower:latest
HealthCmd=["/watchtower", "--health-check"]
Volume=/run/podman/podman.sock:/var/run/docker.sock
```

{{< /tab >}}

{{< /tabs >}}

{{< callout type="info" >}}
- Use the exec form of the example. The image has no shell, so a shell-form health check always reports the container as unhealthy.
- For rootless Podman, mount the socket from `$XDG_RUNTIME_DIR/podman/podman.sock` instead of `/run/podman/podman.sock`.

{{< /callout >}}
