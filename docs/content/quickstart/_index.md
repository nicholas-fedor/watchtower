---
title: Quickstart
description: Run Watchtower in minutes with one Docker command.
weight: 1
type: docs
cascade:
  type: docs
width: full
sidebar:
  hide: true
---

Watchtower runs as a Docker container and needs access to the Docker socket of its host. Install [Docker](https://docs.docker.com/engine/install/) first.

## Running Watchtower

{{< tabs >}}

{{< tab name="Docker Compose" >}}

<ol>
<li>

Get the example Compose file:

{{< tabs >}}

{{< tab name="Copy" >}}

```yaml {filename="docker-compose.yaml"}
services:
    watchtower:
        image: nickfedor/watchtower:latest
        restart: unless-stopped
        volumes:
            - /var/run/docker.sock:/var/run/docker.sock
```

{{< /tab >}}

{{< tab name="Download via PowerShell (Windows)" >}}

```powershell
iwr -Uri "https://raw.githubusercontent.com/nicholas-fedor/watchtower/refs/heads/main/examples/default/docker-compose.yaml" -OutFile docker-compose.yaml
```

{{< /tab >}}

{{< tab name="Download via Bash (Linux)" >}}

```bash
curl -L https://raw.githubusercontent.com/nicholas-fedor/watchtower/refs/heads/main/examples/default/docker-compose.yaml -o docker-compose.yaml
```

{{< /tab >}}

{{< /tabs >}}

</li>
<li>

Start Watchtower:

```bash
docker compose up -d
```

</li>
</ol>

{{< /tab >}}

{{< tab name="Docker CLI" >}}

```bash {filename="Pull and run Watchtower"}
docker run -d \
    --name watchtower \
    --restart unless-stopped \
    -v /var/run/docker.sock:/var/run/docker.sock \
    nickfedor/watchtower
```

{{< /tab >}}

{{< /tabs >}}

## Default behavior

[Every 24 hours](../configuration/scheduling/), Watchtower checks [all running containers](../getting-started/container-selection/) for new images. When it finds one, it does the following:

1. Pulls the new image.
2. Stops the container.
3. Starts a new container from the new image with the same configuration.

An update can also stop and recreate the containers that depend on the updated one, such as a web app when its database gets a new image. See [Linked Containers](../advanced-features/linked-containers/).

[Configuration](../configuration/introduction/) explains how to change the default behavior. Watchtower can also send [notifications](../notifications/introduction/) about its updates.
