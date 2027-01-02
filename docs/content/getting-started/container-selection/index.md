---
title: Container Selection
weight: 4
---
By default, Watchtower updates every running container on the connected Docker daemon that has no [scope](#monitoring-scopes).
Configuration options and container labels narrow that down.

## Filters

Watchtower monitors the containers that pass all these filters:

| Filter                                             | Excluded containers                                                                                                                        |
|----------------------------------------------------|--------------------------------------------------------------------------------------------------------------------------------------------|
| One-off containers                                 | Runs of a [Compose job](https://docs.docker.com/compose/how-tos/jobs/) and containers of [`docker compose run`](https://docs.docker.com/reference/cli/docker/compose/run/), since recreating one would start its command again |
| Old Watchtower containers                          | Watchtower containers that a self-update renamed to `watchtower-old-…`                                                                    |
| [Enable label](#enabledisable-labels)              | Those with the enable label set to `false`, and those without the label when the [label enable](../../configuration/container-selection/#enable-label-filter) option is on |
| [Scope](#monitoring-scopes)                        | Those in another scope                                                                                                                     |
| [Labels](#label-based-container-filtering)         | Those with an excluded label, or without one of the included labels when you set any                                                         |
| [Image names](#image-name-filtering)               | Those whose image matches a skipped pattern, or none of the monitored patterns when you set any                                            |
| [Container names](#container-name-filtering)       | Those whose name matches an excluded pattern, or none of the names you pass as arguments when you pass any                                  |

{{< callout type="info" >}}

- To keep a long-running container up to date, start it with `docker compose up`. Watchtower doesn't update a container started with `docker compose run`, even when it's Watchtower itself.
- Watchtower ignores a dependency on an unmonitored container unless the dependent joins that container's network or has a legacy link to it.
- Watchtower still recreates an excluded or monitor-only container that joins the network of a container it recreates or has a legacy link to one, with the exceptions listed in [Linked Containers](../../advanced-features/linked-containers/).

{{< /callout >}}

## Container state filtering

Watchtower processes running containers. Include others with these options:

| Option                                                                                                  | Includes                                                       |
|---------------------------------------------------------------------------------------------------------|----------------------------------------------------------------|
| [Include stopped containers](../../configuration/container-selection/#include-stopped-containers)       | `created` and `exited` containers                              |
| [Include restarting containers](../../configuration/container-selection/#include-restarting-containers) | `restarting` containers. Podman doesn't have this state        |

### Stopped containers by label

These labels apply the stopped-container options to one container:

| Label                                            | Effect                                                                       |
|--------------------------------------------------|------------------------------------------------------------------------------|
| `com.centurylinklabs.watchtower.include-stopped` | Watchtower checks and updates the container while it's `created` or `exited` |
| `com.centurylinklabs.watchtower.revive-stopped`  | Watchtower starts the container's replacement after it updates the container |

The revive-stopped label has no effect unless the include-stopped label or option applies to the container too.

### One-shot containers

Some applications run a container that does its work and exits, such as one that migrates a database before the other services start.
When it shares its image with those services, Watchtower updates the running services and leaves the exited container on the old image.
The services then start on the new image without the step that prepares for it.

Put both labels on the one-shot container.
Watchtower then updates it in the same session as the other services and runs it again:

```yaml
services:
  app:
    image: IMAGE

  migrate:
    image: IMAGE
    command: ["migrate"]
    restart: on-failure
    labels:
      com.centurylinklabs.watchtower.include-stopped: "true"
      com.centurylinklabs.watchtower.revive-stopped: "true"
```

Replace *`IMAGE`* with the image that the services share.

Watchtower doesn't wait for the one-shot container to finish before it starts the other services.
Each service has to wait on its own until the migration is complete.
Checking that the database accepts connections isn't enough, because it does so before the migration finishes.

## Enable/disable labels

The `com.centurylinklabs.watchtower.enable` label includes or excludes a container:

| Label      | By default | With [label enable](../../configuration/container-selection/#enable-label-filter) |
|------------|------------|------------------------------------------------------------------------------------|
| `true`     | Monitored  | Monitored                                                                          |
| `false`    | Excluded   | Excluded                                                                           |
| Not set    | Monitored  | Excluded                                                                           |

To limit monitoring to labeled containers, turn on the option and label them:

{{< tabs >}}

{{< tab name="Docker Compose" >}}

```yaml
services:
    watchtower:
        image: nickfedor/watchtower
        environment:
            - WATCHTOWER_LABEL_ENABLE=true
        volumes:
            - /var/run/docker.sock:/var/run/docker.sock
    app:
        image: example/app
        labels:
            - com.centurylinklabs.watchtower.enable=true
```

{{< /tab >}}

{{< tab name="Docker CLI" >}}

```bash
docker run -d \
    --name watchtower \
    -v /var/run/docker.sock:/var/run/docker.sock \
    nickfedor/watchtower \
    --label-enable

docker run -d \
    --name app \
    --label com.centurylinklabs.watchtower.enable=true \
    example/app
```

{{< /tab >}}

{{< tab name="Dockerfile" >}}

```dockerfile
LABEL com.centurylinklabs.watchtower.enable="true"
```

{{< /tab >}}

{{< /tabs >}}

## Monitor-only mode

Set the `com.centurylinklabs.watchtower.monitor-only` label to `true` to have Watchtower check a container for updates and send notifications without updating it.
The [monitor-only](../../configuration/update-behavior/#monitor-only) option does the same for all containers.

## Container name filtering

Names can be [regular expressions](#regular-expressions).

### Include specific containers

Pass container names as arguments to limit monitoring to those containers:

{{< tabs >}}

{{< tab name="Docker Compose" >}}

```yaml
services:
    watchtower:
        image: nickfedor/watchtower:latest
        command: nginx redis
        volumes:
            - /var/run/docker.sock:/var/run/docker.sock
```

{{< /tab >}}

{{< tab name="Docker CLI" >}}

```bash
docker run -d \
    --name watchtower \
    -v /var/run/docker.sock:/var/run/docker.sock \
    nickfedor/watchtower \
    nginx redis
```

{{< /tab >}}

{{< /tabs >}}

### Exclude specific containers

List the names in the [disable containers](../../configuration/container-selection/#disable-specific-containers) option, separated by commas or spaces, as in `WATCHTOWER_DISABLE_CONTAINERS=traefik,web-.*`.

## Label-based container filtering

These options select containers by any Docker label:

| Option                                                                                                      | Effect                                                    | Example                                                       |
|-------------------------------------------------------------------------------------------------------------|-----------------------------------------------------------|---------------------------------------------------------------|
| [Enable containers by label](../../configuration/container-selection/#enable-containers-by-label)           | Selects the containers with at least one of the labels    | `WATCHTOWER_ENABLE_CONTAINERS_BY_LABEL=env=prod,team=platform` |
| [Disable containers by label](../../configuration/container-selection/#disable-containers-by-label)         | Excludes containers with any of the labels                | `WATCHTOWER_DISABLE_CONTAINERS_BY_LABEL=managed-by=external`   |

An empty value, such as `env=`, matches any container that has the label.
Values can't contain commas.

## Image name filtering

Patterns are [regular expressions](#regular-expressions) that match the full image name with its tag, such as `nginx:latest`.
An image without a tag counts as `:latest`.

| Option                                                                                             | Effect                                                       | Example                                                     |
|----------------------------------------------------------------------------------------------------|--------------------------------------------------------------|-------------------------------------------------------------|
| [Monitor image names](../../configuration/container-selection/#monitor-specific-images)            | Selects the containers whose image matches a pattern        | `WATCHTOWER_MONITOR_IMAGE_NAMES=nginx:.*,redis:7.*`         |
| [Skip image names](../../configuration/container-selection/#skip-specific-images)                  | Excludes containers whose image matches a pattern            | `WATCHTOWER_SKIP_IMAGE_NAMES=postgres:.*,mcr.microsoft.com/.*` |

## Monitoring scopes

Scopes let Watchtower instances share a Docker host.
An instance with the [scope](../../configuration/container-selection/#scope-filter) option monitors the containers whose `com.centurylinklabs.watchtower.scope` label has the same value.
An instance without a scope monitors the containers without one.
[Running Multiple Instances](../../advanced-features/running-multiple-instances/) has the setup and examples.

## Regular expressions

Container and image names support [Go regular expressions](https://pkg.go.dev/regexp/syntax).

{{< callout type="warning" >}}
A pattern must match the **whole** name. The wildcard is `.*` instead of `*`.

{{< /callout >}}

| Pattern                 | Matches                                  |
|-------------------------|------------------------------------------|
| `.*-dev`                | `web-dev`, `api-dev`                     |
| `db-.*\|cache-.*`       | Any name that starts with `db-` or `cache-` |
| `nginx:latest`          | `nginx:latest` itself                    |
| `nginx:.*`              | `nginx` with any tag                     |
| `registry\.example\.com/.*` | Any image of a private registry      |

## Label precedence

By default, a behavior applies to a container when either its label or the configuration option turns it on.
With the [label precedence](../../configuration/container-selection/#label-precedence) option, the label alone decides, and the configuration option applies to the containers without the label.

This covers the [`monitor-only`](../../configuration/update-behavior/#monitor-only), [`no-pull`](../../configuration/update-behavior/#disable-image-pulling), [`enable-changelog`](../../configuration/update-behavior/#changelog-links), [`cleanup`](../../configuration/update-behavior/#cleanup-old-images), [`require-image-signature`](../../configuration/image-signatures/#require-image-signature), [`include-stopped`](../../configuration/container-selection/#include-stopped-containers), and [`revive-stopped`](../../configuration/container-selection/#revive-stopped-containers) configuration options.

## Container labels

| Label                                                                             | Values                          | Effect                                                                                                                           |
|-----------------------------------------------------------------------------------|---------------------------------|----------------------------------------------------------------------------------------------------------------------------------|
| `com.centurylinklabs.watchtower.enable`                                           | true / false                    | Turn management on or off                                                                                                        |
| `com.centurylinklabs.watchtower.monitor-only`                                     | true / false                    | Check for updates without installing                                                                                             |
| `com.centurylinklabs.watchtower.no-pull`                                          | true / false                    | Skip image pulls                                                                                                                 |
| `com.centurylinklabs.watchtower.cleanup`                                          | true / false                    | Remove the container's old image after an update                                                                                 |
| `com.centurylinklabs.watchtower.include-stopped`                                  | true / false                    | Check and update the container while it's created or exited                                                                      |
| `com.centurylinklabs.watchtower.revive-stopped`                                   | true / false                    | Start the container's replacement after an update of the stopped container                                                       |
| `com.centurylinklabs.watchtower.update-on-container-start`                        | true / false                    | Set to false to skip the update when the container first starts                                                                  |
| `com.centurylinklabs.watchtower.schedule`                                         | cron expression                 | Check this container on its own schedule (requires `--container-schedules`)                                                      |
| `com.centurylinklabs.watchtower.scope`                                            | any string                      | Assign to a monitoring scope                                                                                                     |
| `com.centurylinklabs.watchtower.depends-on`                                       | comma-separated names           | Declare container dependencies                                                                                                   |
| `com.centurylinklabs.watchtower.cooldown-delay`                                   | duration string                 | Age that an image needs to update                                                                                                 |
| `com.centurylinklabs.watchtower.require-image-signature`                          | true / false                    | Refuse an update to an image without a [signature policy](../../advanced-features/image-signatures/) rule                        |
| `com.centurylinklabs.watchtower.notify`                                           | true / false                    | Turn notifications about the container on or off. See [Container labels](../../notifications/general-settings/#container-labels) |
| `com.centurylinklabs.watchtower.notifications-level`                              | log level                       | Lowest level at which Watchtower notifies about the container                                                                    |
| [`com.centurylinklabs.watchtower.copy-file`](../../advanced-features/copy-files/) | comma-separated paths           | Copy named files onto the replacement container                                                                                  |
| `com.centurylinklabs.watchtower.stop-signal`                                      | signal name                     | [Signal](../../advanced-features/stop-signals/) that stops the container                                                         |
| `com.centurylinklabs.watchtower.enable-changelog`                                 | true / false                    | Link notifications to the release notes of the exact version                                                                     |
| `com.centurylinklabs.watchtower.changelog-url`                                    | URL template                    | [Changelog link](../../notifications/templates/#changelog-resolution) of the container                                           |

These pages list the labels of a feature:

- [Lifecycle Hooks](../../advanced-features/lifecycle-hooks/#defining-hook-commands) for the labels that start with `com.centurylinklabs.watchtower.lifecycle.`
- [Git Monitoring](../../advanced-features/git-monitoring/#labels) for the labels that start with `com.centurylinklabs.watchtower.git-` and the `com.centurylinklabs.watchtower.compose-dir` label
