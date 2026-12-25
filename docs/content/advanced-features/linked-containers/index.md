---
title: Linked Containers
weight: 10
---
## Overview

Watchtower, by default, ensures that interdependent containers are updated in the correct order to maintain application stability.
It automatically detects container dependencies through various mechanisms and uses topological sorting to determine the optimal update sequence.

When containers depend on each other (such as a web application depending on a database), updating them in the wrong order can cause service disruptions.

Watchtower addresses this by:

- Detecting dependencies through Docker links, labels, network configurations, and volumes from other containers
- Sorting the containers topologically to find the update order
- Stopping dependents before the containers they depend on, such as a web app before its database
- Starting dependencies before their dependents, such as a database before its web app
- Restarting the dependents of an updated container with the images and anonymous volumes they already have
- Recreating the containers that join a recreated container's network, and those with a legacy link to it, against the new container, unless they are [one-off containers](../../getting-started/container-selection/#overview)
- Replacing its own container through a self-update when that container shares a recreated container's network and Watchtower connects to Docker through a local socket, as [Watchtower in Another Container's Network](#watchtower-in-another-containers-network) describes
- Leaving a container in place while a running one-off container, no-restart build, or Watchtower container that is not recreated shares its network or links to it
- Ignoring dependencies on unmonitored containers

## Configuration

### Automatic Detection

In most cases, no additional configuration is required. Watchtower automatically detects dependencies from:

- Docker Compose `depends_on` declarations
- Existing Docker links
- `network_mode: service:SERVICE` and `network_mode: container:CONTAINER` configurations
- `volumes_from` configurations

{{< callout type="info" >}}
**Docker Compose Considerations**

When using Docker Compose, Watchtower leverages `depends_on` declarations for dependency detection. Dependencies are resolved using service names, not container names. Ensure your `depends_on` references service names correctly.

{{< /callout >}}

{{< callout type="warning" >}}
**Rolling restarts don't support some container dependencies.**

With rolling restarts, Watchtower exits at startup when a monitored container depends on another monitored container, or on any container through `volumes_from`. A dependency on a container whose network it joins or that it reaches through a Docker link doesn't count, since Watchtower stops and recreates the two together.

{{< /callout >}}

### Disable Docker Compose Depends-On

If you want to disable automatic dependency detection from the Docker Compose `depends_on` configuration while preserving other dependency sources, use the following configuration:

{{< tabs >}}

{{< tab name="Docker Compose" >}}

```yaml
services:
  watchtower:
    image: nickfedor/watchtower
    environment:
      - WATCHTOWER_USE_COMPOSE_DEPENDS_ON=false
```

{{< /tab >}}

{{< tab name="Docker CLI" >}}

```bash
docker run -d \
    --name watchtower \
    -v /var/run/docker.sock:/var/run/docker.sock \
    nickfedor/watchtower \
    --use-compose-depends-on=false
```

{{< /tab >}}

{{< /tabs >}}

This disables parsing of the `com.docker.compose.depends_on` label while still honoring:

- Watchtower's explicit `com.centurylinklabs.watchtower.depends-on` label
- Legacy Docker links
- Network mode dependencies (`network_mode: service:SERVICE` and `network_mode: container:CONTAINER`)
- Volumes from another container (`volumes_from`)

### Explicit Dependencies

For cases where automatic detection is insufficient, use the Watchtower depends-on label:

{{< tabs >}}

{{< tab name="Dockerfile" >}}

```dockerfile
FROM nginx:latest

# Declare dependencies on database and cache services
LABEL com.centurylinklabs.watchtower.depends-on="postgres,redis"
```

{{< /tab >}}

{{< tab name="Docker Compose" >}}

```yaml
services:
  web:
    image: nginx
    labels:
      - com.centurylinklabs.watchtower.depends-on=postgres,redis
  postgres:
    image: postgres
  redis:
    image: redis
```

{{< /tab >}}

{{< /tabs >}}

A non-empty Watchtower depends-on label replaces the Docker Compose depends_on label, while links, network mode, and volumes-from always count as dependencies.

### Advanced Scenarios

#### Multiple Dependencies

```dockerfile {filename="Multiple dependencies"}
LABEL com.centurylinklabs.watchtower.depends-on="database,cache,queue"
```

#### Complex Dependency Chains

```yaml {filename="Complex dependency chain"}
services:
  web:
    image: nginx
    depends_on:
      - api
  api:
    image: myapi
    depends_on:
      - database
      - cache
  database:
    image: postgres
  cache:
    image: redis
```

In this scenario, Watchtower will update containers in the order: `cache`, `database`, `api`, `web`.

## Examples

### MySQL-WordPress Scenario

Consider a classic WordPress setup with MySQL database:

{{< tabs >}}

{{< tab name="Docker Compose" >}}

```yaml
services:
  wordpress:
    image: wordpress:latest
    depends_on:
      - mysql
    environment:
      WORDPRESS_DB_HOST: mysql
  mysql:
    image: mysql:8.0
    environment:
      MYSQL_ROOT_PASSWORD: 'DB_ROOT_PASSWORD'
```

Replace *`DB_ROOT_PASSWORD`* with a root password for the database, inside the single quotes so that YAML reads every character as part of it. Inside the quotes, write each `'` as `''`. Write each `$` as `$$`, because Compose reads a `$` as the start of a variable even inside quotes.

{{< /tab >}}

{{< tab name="Update Process" >}}

When Watchtower detects a MySQL update:

1. **Dependency Detection**: Identifies that `wordpress` depends on `mysql`
2. **Stop Order**: Stops `wordpress` first, then `mysql`
3. **Update Order**: Updates and restarts `mysql` first, then `wordpress`

This prevents WordPress from losing database connectivity during the update.

{{< /tab >}}

{{< /tabs >}}

### Microservices Architecture

For complex applications with multiple services:

{{< tabs >}}

{{< tab name="Docker Compose" >}}

```yaml
services:
  api-gateway:
    image: nginx
    depends_on:
      - auth-service
      - user-service
  auth-service:
    image: auth-service
    depends_on:
      - redis
  user-service:
    image: user-service
    depends_on:
      - postgres
  redis:
    image: redis
  postgres:
    image: postgres
```

{{< /tab >}}

{{< tab name="Dependency Graph" >}}

```
postgres → user-service
redis → auth-service
auth-service → api-gateway
user-service → api-gateway
```

Update order: `postgres`, `redis`, `user-service`, `auth-service`, `api-gateway`

{{< /tab >}}

{{< /tabs >}}

### Legacy Docker Links

For applications using traditional Docker linking:

{{< tabs >}}

{{< tab name="Docker Run Commands" >}}

```bash
# Start database
docker run -d --name mysql mysql:8.0

# Start web app with link
docker run -d --name webapp --link mysql:db nginx
```

{{< /tab >}}

{{< tab name="Watchtower Behavior" >}}

Watchtower detects the link and stops `webapp` before `mysql` updates. Since Docker binds a link to the container it names, Watchtower recreates `webapp` against the new `mysql` after it starts, even when `webapp` is monitor-only or not monitored.

{{< /tab >}}

{{< /tabs >}}

### Network Mode Dependencies

Containers using `network_mode: service:SERVICE`:

{{< tabs >}}

{{< tab name="Docker Compose" >}}

```yaml
services:
  sidecar:
    image: sidecar
    network_mode: service:main-app
  main-app:
    image: main-app
```

{{< /tab >}}

{{< tab name="Watchtower Behavior" >}}

The `sidecar` container is treated as dependent on `main-app`, ensuring proper update sequencing.

{{< /tab >}}

{{< /tabs >}}

{{< callout type="info" >}}
Watchtower creates the replacement of a container that others join before it stops the joining containers that have no update of their own, unless that replacement refers to another container the same update recreates. If Watchtower can't create the replacement, the container keeps running along with the joining containers that have no update of their own. A joining container with an update of its own has already stopped by then. Watchtower recreates it against the container that keeps running. See [Replacements](../../configuration/update-behavior/#replacements) for how an update renames containers and recovers after an interruption.

{{< /callout >}}

### Watchtower in Another Container's Network

Watchtower can run in the network namespace of another container, such as a VPN client. It can also join an app that uses the network of the VPN client. In this example, it joins the VPN client itself:

{{< tabs >}}

{{< tab name="Docker Compose" >}}

```yaml
services:
  vpn:
    image: vpn-client
  watchtower:
    image: nickfedor/watchtower:latest
    network_mode: service:vpn
    volumes:
      - /var/run/docker.sock:/var/run/docker.sock
```

{{< /tab >}}

{{< tab name="Watchtower Behavior" >}}

When `vpn` updates in a session that can self-update, Watchtower recreates it and then replaces its own container through a self-update. The new Watchtower container joins the new `vpn` container and runs the same image as before, even when Watchtower doesn't monitor its own container or runs it as monitor-only.

{{< /tab >}}

{{< /tabs >}}

{{< callout type="info" >}}
**Self-Update Conditions**

Watchtower has no network from the moment `vpn` stops until its self-update completes. As in this example, it replaces its own container this way when it connects to Docker through a local socket and the session can self-update. Otherwise, Watchtower keeps `vpn` in place. Neither a run-once session nor a Watchtower that cannot identify its own container can self-update. Notifications from the session that updates `vpn` never reach the network, while the container logs keep its log lines.

{{< /callout >}}

## Troubleshooting

### Common Issues

Watchtower reports each of the following dependency problems once per container.
The first scan that finds a problem logs and notifies it as a warning.
Later scans log it at debug level.
Every scan still skips a container that depends on itself or sits in a circular dependency, and lists it as skipped in the session report.
A container depends on itself when one of its dependencies names it by its container name or by its own Compose service.
A skipped container is not restarted when another of its dependencies is updated.
A depends-on entry that names no container is only ignored, and its container is still checked and updated.
A recreated container or a restart of Watchtower reports the problem again.

#### Containers Skipped Due to Circular Dependencies

{{< callout type="warning" >}}
If you see "Skipping container update (circular dependency)" warnings, check your dependency declarations for cycles.

{{< /callout >}}

**Solution**: Review and remove circular dependencies. For example, if A depends on B and B depends on A, remove one of the dependencies or restructure your services.

#### Ignored Depends-On Entries

{{< callout type="warning" >}}
If you see "Ignoring depends-on entry that names no container" warnings, the named `com.centurylinklabs.watchtower.depends-on` entry matched no container.

{{< /callout >}}

**Solution**: Use the exact container name, a Compose service name, or a project-qualified service name such as `myproject-db`.

#### Containers Not Updating in Expected Order

**Check**:

- Verify dependency labels are correctly formatted
- Ensure container names match exactly
- Check Docker Compose service names vs container names

#### Missing Dependencies

**Symptoms**: Containers update out of order or fail to connect after updates.

**Debug**: Enable debug logging to see detected dependencies:

```bash
watchtower --debug
```

Look for log messages like:

- "Found container dependencies", which lists each container's dependencies once per scan

### Debugging Commands

Enable verbose logging to inspect dependency detection:

```bash
docker run --rm \
  -v /var/run/docker.sock:/var/run/docker.sock \
  nickfedor/watchtower \
  --debug \
  --run-once
```

Check container labels:

```bash
docker inspect container_name | jq '.[0].Config.Labels'
```
