---
title: Linked Containers
weight: 10
---
Watchtower updates containers that depend on each other in an order that keeps them working:

- It stops dependents before the containers they depend on and starts them in the opposite order. A web app stops before its database and starts after it.
- It recreates the dependents of an updated container with the images and anonymous volumes they already have. They lose the files in their [writable layers](../../configuration/update-behavior/#replacements), apart from the ones that a [`copy-file`](../copy-files/) label names. A dependent with the Docker `AutoRemove` option also [loses its anonymous volumes](../../configuration/update-behavior/#remove-anonymous-volumes).
- It counts a recreated dependent as restarted in reports, metrics, and the HTTP API, unless the dependent isn't monitored or [keeps another status](../../notifications/templates/#json-report).
- It recreates the containers that join a recreated container's network, or have a legacy link to it, even when they're monitor-only or not monitored. [One-off containers](../../getting-started/container-selection/#filters) are the exception.
- It leaves a container in place while a running container that it can't recreate uses the container's network or has a legacy link to it. One-off containers are an example.
- It postpones a container's update while another container that it needs isn't running, since Docker couldn't start it again. A container needs the one whose network it joins and the ones it has legacy links to.
- It doesn't postpone the update if the same session starts the needed container or leaves the updated one stopped. If the needed container has no planned restart and Docker Compose starts it for another service that depends on it, then a container that Watchtower builds from a [Git URL](../git-monitoring/#git-url-context) still waits for the next session. A service that Compose recreates after a [Git change](../git-monitoring/#local-path-context) waits if it needs a [container that Compose doesn't start](../git-monitoring/#containers-outside-the-project).
- It ignores a dependency on an unmonitored container unless the dependent joins that container's network or has a legacy link to it.

## Configuration

### Automatic detection

Watchtower detects dependencies from:

- Docker Compose `depends_on` entries, which name services and not containers
- Legacy Docker links
- `network_mode: service:SERVICE` and `network_mode: container:CONTAINER`
- `volumes_from`

{{< callout type="warning" >}}
**Rolling restarts don't support some container dependencies**

With rolling restarts, Watchtower exits at startup when a monitored container depends on another monitored container, or on any container through `volumes_from`. A dependency on a container whose network it joins or that it reaches through a Docker link doesn't count, since Watchtower stops and recreates the two together.

{{< /callout >}}

### Disable Docker Compose depends-on

Set the [`use-compose-depends-on`](../../configuration/container-selection/#use-docker-compose-depends-on) configuration option to `false` to ignore Compose `depends_on` entries.
All other dependencies still count.

### Explicit dependencies

Name further dependencies in the `com.centurylinklabs.watchtower.depends-on` label:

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

An entry is a container name, a Compose service name, or a project-qualified service name such as `myproject-db`.
A non-empty label replaces the Compose `depends_on` entries. Links, the network mode, and `volumes_from` always count.

## Examples

### Update order

```yaml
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

When `database` has an update, Watchtower stops `web`, `api`, and then `database`.
It starts them again in the order `database`, `api`, `web`.

### Network mode dependencies

```yaml
services:
  sidecar:
    image: sidecar
    network_mode: service:main-app
  main-app:
    image: main-app
```

When `main-app` has an update, Watchtower recreates `sidecar` so that it joins the network of the new `main-app` container.
If Watchtower can't create the new `main-app` container, the old one keeps running, and so does `sidecar` unless it has an update of its own.
If the new `main-app` container exits before Watchtower starts `sidecar` again, `sidecar` can't start. Watchtower starts it in the first session that finds `main-app` running or repairs it and doesn't check it for updates until then. This recovery covers neither a `sidecar` that started and lost its network when `main-app` exited later nor one that was down when Watchtower itself restarted.
[Replacements](../../configuration/update-behavior/#replacements) describes how an update recovers after a failure or an interruption.

### Watchtower in another container's network

Watchtower can run in the network of another container, such as a VPN client:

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

When `vpn` has an update, Watchtower recreates it and then replaces its own container through a self-update. The new Watchtower container joins the new `vpn` container and runs the same image as before, even when it's monitor-only or excluded from monitoring.

{{< callout type="info" >}}
**Self-update conditions**

Watchtower keeps `vpn` in place unless it connects to Docker through a local socket and the session can self-update. A run-once session can't, and neither can a Watchtower that can't identify its own container.

Watchtower has no network from the moment `vpn` stops until its self-update completes. Notifications from that session never arrive, while the container logs keep its log lines.

{{< /callout >}}

## Troubleshooting

Watchtower warns once per container about each of these problems. Later scans log it at debug level.

- `Skipping container update (circular dependency)`: The container depends on itself, or on a container that depends on it. Watchtower skips it until you remove one of the dependencies, even when another of its dependencies has an update.
- `Skipping container update (a container that it needs is not running)`: Start the container in the `needs` field of the log line. If that container no longer exists, recreate the one that needs it. For a Compose service that Watchtower updates from Git, create the needed container again under the same name instead. If the Compose file references the container by ID, as in `network_mode: container:ID`, then replace the ID with the container's name, because a new container gets another ID.
- `Ignoring depends-on entry that names no container`: Check the name in the `com.centurylinklabs.watchtower.depends-on` label. Watchtower still updates the container.

If containers update in an unexpected order, turn on the [`debug`](../../configuration/logging-and-output/#debug) configuration option. The `Found container dependencies` lines list what each container depends on.
