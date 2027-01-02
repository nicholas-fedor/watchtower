---
title: Git Monitoring
weight: 2
---
Watchtower can update a container when a branch or tag of a hosted Git repository moves. It then rebuilds the container's image from the new commit instead of pulling one from a registry.

A container uses Git monitoring when both of these are true:

1. It has a repository, from the `com.centurylinklabs.watchtower.git-repo` label or the [Git image](../../configuration/git-monitoring/#git-image) configuration option.
2. Git monitoring is on, through the [Git enable](../../configuration/git-monitoring/#git-enable) configuration option or the container's `com.centurylinklabs.watchtower.git-watch` label.

All other containers keep using their registry, and so does Watchtower itself.

Choose how to build the image:

| Build context | Use it when | What happens on a new commit |
|---------------|-------------|------------------------------|
| [Git URL context](#git-url-context) | A repository has the Dockerfile of one service | The Docker daemon clones the repository and builds the image. Watchtower recreates the container with the configuration it has now. |
| [Local path context](#local-path-context) | The services belong to a Compose project on disk | Watchtower checks out the commit in the project directory and applies the Compose file. |

{{< callout type="info" >}}
Watchtower doesn't react to files saved in a local working tree. Use [Compose Watch](https://docs.docker.com/compose/how-tos/file-watch/) for that.

{{< /callout >}}

## Git URL context

This example follows the `main` branch of a private repository. Before you start it, save an [access token](#private-repositories) for the repository in `./secrets/git_auth_token.txt`. For a public repository, leave out the secret and the token.

{{< tabs >}}

{{< tab name="Docker Compose" >}}

```yaml {filename="docker-compose.yml"}
secrets:
    git_auth_token:
        file: ./secrets/git_auth_token.txt

services:
    watchtower:
        image: nickfedor/watchtower
        volumes:
            - /var/run/docker.sock:/var/run/docker.sock
        secrets:
            - git_auth_token
        environment:
            WATCHTOWER_GIT_ENABLE: "true"
            WATCHTOWER_GIT_AUTH_TOKEN: /run/secrets/git_auth_token
        restart: unless-stopped
    app:
        image: myapp:latest
        labels:
            com.centurylinklabs.watchtower.git-repo: "https://github.com/org/app.git"
            com.centurylinklabs.watchtower.git-ref: "main"
```

{{< /tab >}}

{{< tab name="Docker CLI" >}}

```bash
docker run -d \
    --name app \
    --label com.centurylinklabs.watchtower.git-repo="https://github.com/org/app.git" \
    --label com.centurylinklabs.watchtower.git-ref="main" \
    myapp:latest

docker run -d \
    --name watchtower \
    -v /var/run/docker.sock:/var/run/docker.sock \
    -v "$(pwd)/secrets/git_auth_token.txt:/run/secrets/git_auth_token:ro" \
    --restart unless-stopped \
    -e WATCHTOWER_GIT_ENABLE=true \
    -e WATCHTOWER_GIT_AUTH_TOKEN=/run/secrets/git_auth_token \
    nickfedor/watchtower
```

{{< /tab >}}

{{< /tabs >}}

The first update session rebuilds the image and recreates `app` when `main` points to another commit than the [one that `app` runs](#finding-the-running-commit). If the image has no label or tag with its commit, the session records the current commit instead and leaves `app` running until you push another one. After a rebuild, read the new commit from the label that Watchtower adds:

```bash
docker inspect -f '{{index .Config.Labels "com.centurylinklabs.watchtower.git-last-commit"}}' app
```

Watchtower doesn't read a Compose file in this context. Environment variables, services, or volumes that a commit adds to the Compose file need a [local path context](#local-path-context).

A socket proxy must allow the `/_ping`, `/build`, and `/session` endpoints.

### Nested Dockerfiles

Set the `com.centurylinklabs.watchtower.git-dockerfile` label when the Dockerfile isn't at the root of the repository, such as `build/docker/Dockerfile`.

By default, the whole repository is the build context. If the Dockerfile doesn't copy files from outside a subdirectory, you can set the `com.centurylinklabs.watchtower.git-context` label to that subdirectory. The Dockerfile path is then relative to it. With `build/docker` as the context, the path is `Dockerfile` instead of `build/docker/Dockerfile`.

When the subdirectory is a Git submodule or contains one, use Docker 28.4 or later, because BuildKit in older versions [puts the submodule in the wrong directory](https://github.com/moby/buildkit/issues/6138).

### Private repositories

Use an `https://` URL and a token for a private repository, because the Docker daemon can't use Watchtower's SSH key. The token has to be able to read the repository:

| Server | Token scope |
|--------|-------------|
| GitHub | Read access to the repository's contents |
| GitLab | `read_repository` |
| Codeberg, Gitea, or Forgejo | Read access to the repository |

Watchtower gives the credentials to BuildKit as a [build secret](https://docs.docker.com/build/building/secrets/#git-authentication-for-remote-contexts), so they aren't stored in the image or in Docker's build history. This has the following effects:

- Docker's build history shows a failed build for each clone, because that step stops once it has the repository.
- The Dockerfile can't fetch another private repository with the credentials.
- A private submodule fails the build, unless the repository is on `github.com`.
- The build fails when the host rejects the credentials, even for a public repository.

{{< callout type="warning" >}}
**The classic builder can store the credentials in the image**

Docker uses its classic builder for Windows containers and when the daemon has BuildKit turned off.
That builder leaves the credentials in the `.git/config` file of the build context, so `COPY . .` copies them into the image.
A `.dockerignore` file doesn't prevent this.
In the Dockerfile, list the paths that the image needs instead.

{{< /callout >}}

### Image names

Watchtower tags the image with the container's image name and with `NAME:git-SHORT_SHA`, where *`SHORT_SHA`* is the first 12 characters of the commit. The container keeps its image name, except in these cases:

- **The image name is a digest or a `git-SHORT_SHA` tag.** The container gets `NAME:git-SHORT_SHA` as its image name.
- **Containers can share the image name but not the build.** The name refers to the image built last, and the other containers show the image ID of their own build. The same happens when a container with that name gets an update from the registry in the same session. A container with an image ID stays on that build when you turn Git monitoring off.

## Local path context

Use this context for services that a Compose project builds from local directories, such as `build: ./api`. The project directory must be the root of a clone of the repository. Bind-mount it into Watchtower and set its path there in one of these ways:

- With the [Compose project](../../configuration/git-monitoring/#compose-project) configuration option on Watchtower, as `PROJECT=PATH`.
- With the `com.centurylinklabs.watchtower.compose-dir` label on each service.

In this example, `api` and `worker` follow the repository and `db` stays on the registry:

```yaml {filename="docker-compose.yml"}
name: webstack

services:
    api:
        build: ./api
        labels:
            com.centurylinklabs.watchtower.git-repo: "https://github.com/org/webstack.git"
            com.centurylinklabs.watchtower.git-ref: "main"
    worker:
        build: ./worker
        labels:
            com.centurylinklabs.watchtower.git-repo: "https://github.com/org/webstack.git"
            com.centurylinklabs.watchtower.git-ref: "main"
    db:
        image: postgres:16
    watchtower:
        image: nickfedor/watchtower
        volumes:
            - /var/run/docker.sock:/var/run/docker.sock
            - /srv/webstack:/srv/webstack
        environment:
            WATCHTOWER_GIT_ENABLE: "true"
            WATCHTOWER_COMPOSE_PROJECT: |
                webstack=/srv/webstack
        restart: unless-stopped
```

The first update session treats `api` and `worker` as it treats `app` in a [Git URL context](#git-url-context). Watchtower fetches from the origin that the project directory already has. A private origin needs [credentials](#authentication).

{{< callout type="warning" >}}
Watchtower leaves the containers alone when the path is missing or has no Compose file. It doesn't fall back to a Git URL context.

{{< /callout >}}

### What Watchtower applies

Watchtower checks out the new commit once per project and applies the Compose file for the services that are out of date. The rules are:

- All services of a project need the same ref and policy, since the directory has one commit checked out at a time. When they resolve to different commits, Watchtower leaves the project alone.
- Each applied service is rebuilt when it has a `build` section, whatever its [`pull_policy`](https://docs.docker.com/reference/compose-file/container-spec/#pull_policy) is.
- Services with the same `image` name, `build` settings, and `platform` share one build. Give services with other settings their own image names, or a [retry](#failed-builds) can recreate containers that work.
- Compose reads the project's `.env` file and not Watchtower's own environment variables.
- Compose updates all replicas of a service together. When a running container that Watchtower can't recreate, such as a job run, [keeps one replica in place](../linked-containers/), the whole service waits for a later session.
- Watchtower leaves out [jobs](../compose-jobs/).

The apply succeeds once the applied services and the services they depend on are ready. A running service is ready when its health check passes or when it has none. A one-shot service, such as a database migration, is ready when it exits with code 0. Watchtower can't tell the two kinds apart, so it also accepts a web server that exits with code 0.

### Containers outside the project

A service can need a container that Compose doesn't start, such as a VPN container from another project. While that container isn't running, Watchtower leaves the service alone and updates the other services of the project. The first session after the container starts updates the service.

Watchtower reads the new version of the Compose file to find the containers that a service needs:

- The container that `network_mode`, `ipc`, or `pid` names as `container:CONTAINER`
- The containers in `external_links`, if the service has `network_mode: bridge`

A container of a service that Compose starts first because of `depends_on` doesn't count, unless the service references it by an ID that the update changes.

Related services wait too:

- A service that depends on the waiting one, since Compose would include both in the update
- A service whose network, IPC, or PID namespace a running container of the waiting one uses, or that this container has a legacy link to, since a new container would cut it off
- A service on a project network that the waiting one joins or still uses, if the new commit changes the definition of that network, since Compose has to replace the network for both at once

### Local files

Watchtower doesn't apply a project whose directory has changed or untracked files, such as an `.env` file that's neither in Git nor listed in `.gitignore`. Turn on the [Git Compose stash](../../configuration/git-monitoring/#git-compose-stash) configuration option to keep changed and untracked files through the checkout. An edited file then keeps its local version, even if the new commit changes it.

Files that Git ignores, such as a data directory listed in `.gitignore`, stay in place. If a new commit adds a file at the path of an ignored file, then Watchtower treats the ignored file like an untracked one. If a new commit adds a file at the path of a directory with ignored or untracked files, then Watchtower doesn't apply the commit, even with the stash turned on. The directory and its files stay as they are.

Watchtower doesn't update Git submodules in the project directory. If a new commit removes a submodule, then delete its directory yourself, because Watchtower treats the files in it as untracked.

## Failed builds

When a build from a Git URL fails, Watchtower leaves the running container alone and tries again in the next session.

A Compose apply can fail after Compose has already recreated some services. Watchtower then applies the project again in every later session until an apply succeeds. A retry works as follows:

- It keeps the containers that an earlier apply created for the same commit, so the services that work stay up. This includes a running container that fails its health check, which you may have to restart yourself.
- It starts the stopped services again, including finished one-shot services. A job such as a database migration has to be safe to repeat.
- It leaves out a stopped service unless you turn on the [Include stopped containers](../../configuration/container-selection/#include-stopped-containers) configuration option or its label, and a service that keeps restarting unless you turn on [Include restarting containers](../../configuration/container-selection/#include-restarting-containers). The retries can then end while that service stays down.

Watchtower recreates or restarts the containers that use the network of a recreated service, so that they get their connection back. If they can't start because the service is down, Watchtower [starts them once it runs again](../linked-containers/#network-mode-dependencies). It doesn't restart such a container while another one that it can't recreate, such as a job run, uses its network, IPC, or PID namespace.

Watchtower forgets the failure when it stops. After a restart, or with [Run once](../../configuration/scheduling/#run-once), it may skip the retry.

## Labels

| Label                                              | Effect                                                                                                                                                                                                                                        |
|----------------------------------------------------|-----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|
| `com.centurylinklabs.watchtower.git-repo`          | Clone URL of the repository                                                                                                                                                                                                                   |
| `com.centurylinklabs.watchtower.git-ref`           | Branch or tag to follow. Defaults to `main`. `com.centurylinklabs.watchtower.git-branch` is an alias                                                                                                                                          |
| `com.centurylinklabs.watchtower.git-semver-policy` | Which newer [release tags](#release-tags) to follow: `none`, `patch`, `minor`, or `major`. Defaults to `none`                                                                                                                                 |
| `com.centurylinklabs.watchtower.git-watch`         | Overrides the [Git enable](../../configuration/git-monitoring/#git-enable) configuration option. Takes `true`, `yes`, `t`, or `1` to turn Git monitoring on and `false`, `no`, `f`, or `0` to turn it off. Watchtower ignores any other value |
| `com.centurylinklabs.watchtower.git-host`          | Base URL of a self-hosted server's HTTP API. See [Hosts](#hosts)                                                                                                                                                                              |
| `com.centurylinklabs.watchtower.git-dockerfile`    | Path of the Dockerfile, relative to the build context, for a Git URL context. Defaults to the [Git Dockerfile](../../configuration/git-monitoring/#git-dockerfile) configuration option                                                       |
| `com.centurylinklabs.watchtower.git-context`       | Subdirectory of the repository to use as the build context for a Git URL context. Defaults to the [Git context](../../configuration/git-monitoring/#git-context) configuration option                                                         |
| `com.centurylinklabs.watchtower.compose-dir`       | Project directory inside Watchtower for a [local path context](#local-path-context)                                                                                                                                                           |

After a rebuild, Watchtower writes the commit and the tag it built to the `com.centurylinklabs.watchtower.git-last-commit` and `com.centurylinklabs.watchtower.git-last-tag` labels. Don't set these two yourself.

[Changelog resolution](../../notifications/templates/#changelog-resolution) describes the labels for changelog links.

### Per-image mapping

The [Git image](../../configuration/git-monitoring/#git-image) configuration option sets the repository on Watchtower instead of on each container. Its format is `image=repo[#ref][@policy]`:

```yaml
environment:
    WATCHTOWER_GIT_ENABLE: "true"
    WATCHTOWER_GIT_IMAGE: |
        myapp:latest=https://github.com/org/app.git#main@minor
```

The image has to be the container's full image name, including the tag. Watchtower ignores the mapping for a container that has the `com.centurylinklabs.watchtower.git-repo` label.

### Release tags

To follow releases instead of a branch, set `com.centurylinklabs.watchtower.git-ref` to the tag that runs now and choose a policy. From `v1.2.0`, the policies work as follows:

- `patch` follows new patch releases, such as `v1.2.1`.
- `minor` also follows new minor releases, such as `v1.3.0`.
- `major` follows every new release.

Watchtower ignores pre-releases, such as `v1.2.4-rc.1`. It skips a container with an invalid policy.

## Finding the running commit

Watchtower rebuilds a container when the hosted ref has moved past the commit that the container runs. It takes that commit from the first of these that it finds:

1. The label that Watchtower wrote after a rebuild.
2. The image, from its `org.opencontainers.image.revision` or `org.opencontainers.image.version` label or a `git-SHORT_SHA` tag.
3. The commit that the ref pointed to when this Watchtower first checked the container with its current image.

{{< callout type="important" >}}
**Run once needs a commit in the image**

With the [Run once](../../configuration/scheduling/#run-once) configuration option, Watchtower remembers nothing between runs and depends on the first two. Set `org.opencontainers.image.revision` when you build the image, and `org.opencontainers.image.version` when you use a semver policy. Without a commit from Watchtower's label or the image, it never rebuilds the container.

{{< /callout >}}

## Authentication

### HTTPS

Set one of the following:

- [Git auth token](../../configuration/git-monitoring/#git-auth-token), which takes precedence
- [Git username](../../configuration/git-monitoring/#git-username) and [Git password](../../configuration/git-monitoring/#git-password)

Keep the token or the password in a [Docker Secret](../../getting-started/docker-secrets/). The user name can't come from a file.

{{< callout type="warning" >}}
**Watchtower sends these credentials to the host in a container's `git-repo` label**

An image can set that label, so don't set credentials unless you trust the Git labels of the containers Watchtower monitors.

{{< /callout >}}

Watchtower never sends credentials to a plain `http://` URL.

### SSH

SSH works for checking refs and for a [local path context](#local-path-context), but not for building from a Git URL. Mount the private key and a `known_hosts` file, since the Watchtower image has no host keys of its own:

```yaml {filename="docker-compose.yml"}
services:
    watchtower:
        image: nickfedor/watchtower
        volumes:
            - /var/run/docker.sock:/var/run/docker.sock
            - SSH_KEY_FILE:/run/secrets/id_ed25519:ro
            - KNOWN_HOSTS_FILE:/run/secrets/known_hosts:ro
        environment:
            WATCHTOWER_GIT_ENABLE: "true"
            WATCHTOWER_GIT_SSH_KEY_PATH: /run/secrets/id_ed25519
            WATCHTOWER_GIT_SSH_KNOWN_HOSTS: /run/secrets/known_hosts
```

Replace the following:

- *`SSH_KEY_FILE`*: the path of the SSH private key on the Docker host
- *`KNOWN_HOSTS_FILE`*: the path of the `known_hosts` file on the Docker host

Without a key, Watchtower uses the SSH agent that the `SSH_AUTH_SOCK` environment variable names, if you mount its socket.

### Hosts

To find out whether a ref has moved, Watchtower asks the server's HTTP API, which is faster than Git, and falls back to Git when the API doesn't answer. This works without setup on `github.com`, `gitlab.com`, and `codeberg.org`.

For a GitHub, GitLab, Gitea, or Forgejo server that you run yourself, set the `com.centurylinklabs.watchtower.git-host` label when the API isn't at the address of the clone URL:

```yaml {filename="docker-compose.yml"}
services:
    app:
        image: myapp:latest
        labels:
            com.centurylinklabs.watchtower.git-repo: "git@git.example.com:org/app.git"
            com.centurylinklabs.watchtower.git-ref: "main"
            com.centurylinklabs.watchtower.git-host: "https://git.example.com:3000"
```

- The value is the base URL of the API, without the repository.
- The host name must be the one in the clone URL. Watchtower ignores any other host and sends it no credentials.
- Watchtower also derives release links from this URL when it ends in `/github`, `/gitlab`, `/gitea`, `/forgejo`, or `/codeberg`. For any other URL, set the `com.centurylinklabs.watchtower.changelog-url` label.

## Interaction with other update options

| Configuration option | Effect on a Git-monitored container |
|----------------------|-------------------------------------|
| [Monitor only](../../configuration/update-behavior/#monitor-only) | Watchtower reports a new commit but doesn't build it. |
| [Disable image pulling](../../configuration/update-behavior/#disable-image-pulling) | As with monitor-only mode. The [`/v1/check`](../../http-api/endpoints/check/) endpoint doesn't report updates. |
| [Disable container restart](../../configuration/update-behavior/#disable-container-restart) | Watchtower builds the image but doesn't recreate the container. It reports the container as out of date until you recreate it. |
| [Cooldown delay](../../configuration/image-cooldown/#cooldown-delay) | The running image has to be this old before Watchtower rebuilds it. If Docker has deleted that image and Watchtower hasn't read its creation time since it started, then Watchtower uses the age of the container instead. |

A container with a pinned image digest is rebuilt from Git as well.

## Troubleshooting

| What you see | What to change |
|--------------|----------------|
| A container with a repository label is never rebuilt | Turn Git monitoring on with `WATCHTOWER_GIT_ENABLE=true` or the `git-watch` label. |
| A container with `git-watch=true` still uses the registry | Set its repository. A [mapping](#per-image-mapping) has to include the image's tag. |
| The first session doesn't rebuild | Watchtower doesn't [know the commit](#finding-the-running-commit) that the container runs, so it records the current one. Push a new commit. |
| Compose services don't get updates | Check the mount and the path of the project directory inside Watchtower, and that the directory has a Compose file. [Changed files](#local-files) and services with [different refs](#what-watchtower-applies) also prevent an update. |
| A build from a private Git URL fails | Use an `https://` URL and a token instead of SSH. |
| Watchtower doesn't use a self-hosted API | Use the host name of the clone URL in the `git-host` label. |
