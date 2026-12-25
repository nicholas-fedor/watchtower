---
title: Git Monitoring
weight: 2
---
Watchtower can treat a hosted Git branch or tag as the signal that a container image is stale.
When that ref advances, Watchtower asks the Docker host to rebuild the image from a [Compose build context](https://docs.docker.com/reference/compose-file/build/#context), then uses the new image in the existing [container update](../../configuration/update-behavior/) process.

Configuration options for this feature are listed in [Configuration → Git Monitoring](../../configuration/git-monitoring/).

Two choices decide the rest of the setup:

1. Associate the container and turn the watcher on. A repository label by itself does not enable updates.
2. Choose a [build context](#build-context). A [Git URL context](#git-url-context) lets the Docker daemon clone and build. A [local path context](#local-path-context) checks out a Compose project mounted into Watchtower.

Follow [Walkthrough](#walkthrough) for the two setups most people use. If an update does not happen, use [Common mistakes](#common-mistakes) before changing flags.

## Overview

### What Git Monitoring Does

Git monitoring is an alternate **staleness signal**.
It does not replace registry digest checks for containers that are not associated with a repository.
The Watchtower container itself always stays on the registry self-update path.

| Stage | What Watchtower does |
|:------|:---------------------|
| **Git monitoring** | Talks to the hosted remote and compares the configured branch or tag to the known running revision |
| **Image build** | Asks the Docker host, or Compose, to rebuild from the chosen [build context](#build-context) |
| **Container update** | Recreates the container from inspect config, or applies Compose for a [local path context](#local-path-context) |

### When a Container Uses the Git Path

Both of the following must be true:

1. The container is **associated** with a repository, using `com.centurylinklabs.watchtower.git-repo` or the [Git Image](../../configuration/git-monitoring/#git-image) configuration option.
2. The Git watcher is **on**, using the [Git Enable](../../configuration/git-monitoring/#git-enable) configuration option or `com.centurylinklabs.watchtower.git-watch`.

`com.centurylinklabs.watchtower.git-repo` does not replace the [Label Enable](../../configuration/container-selection/#enable-label-filter) configuration option.

### What Git Monitoring Does Not Do

| It does not | Use this instead |
|:------------|:-----------------|
| Watch a local working tree for file saves | [Compose Watch](https://docs.docker.com/compose/how-tos/file-watch/) |
| Rebuild because a stamp label is missing | Wait until the hosted ref advances |
| Invent Compose or run configuration | Put that configuration on the container or in the Compose project |
| Treat `org.opencontainers.image.source` as an association | Set `com.centurylinklabs.watchtower.git-repo` or [Git Image](../../configuration/git-monitoring/#git-image) |

See [Local filesystem monitoring](#local-filesystem-monitoring).

## Walkthrough

Most setups are one of these two. Follow the one that matches how the image is built.

- One application, with the Dockerfile in a hosted repository: [A single service built from Git](#a-single-service-built-from-git).
- Several services built from a Compose project on disk, plus containers that should stay on the registry: [A Compose project on disk](#a-compose-project-on-disk).

Starting Watchtower does not rebuild the application. An update session does, and only after the hosted ref moves past the revision Watchtower already knows.

You need the Docker socket mounted into Watchtower. A private repository needs a read token in a [Docker Secret](../../getting-started/docker-secrets/). Do not put the token in the compose file, and do not put the raw token in the process environment.

### A single service built from Git

The Docker daemon clones the repository when `main` moves, builds the image, and Watchtower recreates the container. This is a [Git URL context](#git-url-context).

**1.** Confirm the repository has a `Dockerfile` at its root.
If the Dockerfile is somewhere else, and its `COPY` instructions only use files from inside its own directory, set `com.centurylinklabs.watchtower.git-dockerfile` to that path.
Leave [Git Context](../../configuration/git-monitoring/#git-context) unset when `COPY` needs files outside that directory.
See [Nested Dockerfiles](#nested-dockerfiles).

**2.** Use an `https://` clone URL.
A private repository cannot use `git@host:path` for this build. The daemon does not receive Watchtower's SSH key.
A public repository can skip the token in the next step.

**3.** For a private repository, create a read token and store it in a file.
The scope depends on the server.

| Server | Clone URL | Token scope |
|:-------|:----------|:------------|
| GitHub | `https://github.com/org/app.git` | Repository contents: Read |
| GitLab | `https://gitlab.com/group/app.git` | `read_repository`. Nested groups belong in the URL |
| Codeberg | `https://codeberg.org/org/app.git` | Repository read |
| Gitea or Forgejo you host | `https://git.example.com/org/app.git` | Repository read |

```bash {filename="Create a secret file"}
mkdir -p ./secrets
printf '%s' "$GIT_AUTH_TOKEN" > ./secrets/git_auth_token.txt
chmod 600 ./secrets/git_auth_token.txt
```

**4.** Associate the container and turn the watcher on.
`git-repo` names the repository. It does not enable updates.
`WATCHTOWER_GIT_ENABLE` turns the watcher on for every associated container.
`github.com`, `gitlab.com`, and `codeberg.org` do not need `com.centurylinklabs.watchtower.git-host`.

{{< tabs >}}

{{< tab name="Docker Compose" >}}

{{< tabs >}}

{{< tab name="Public repository" >}}

```yaml {filename="docker-compose.yml"}
services:
    watchtower:
        image: nickfedor/watchtower
        volumes:
            - /var/run/docker.sock:/var/run/docker.sock
        environment:
            WATCHTOWER_GIT_ENABLE: "true"
        restart: unless-stopped
    app:
        image: myapp:latest
        labels:
            com.centurylinklabs.watchtower.git-repo: "https://github.com/org/app.git"
            com.centurylinklabs.watchtower.git-ref: "main"
```

```bash {filename="Start the stack"}
docker compose up -d
```

{{< /tab >}}

{{< tab name="Private repository" >}}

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

```bash {filename="Start the stack"}
docker compose up -d
```

{{< /tab >}}

{{< /tabs >}}

{{< /tab >}}

{{< tab name="Docker CLI" >}}

{{< tabs >}}

{{< tab name="Public repository" >}}

```bash {filename="Start app and Watchtower"}
docker run -d \
    --name app \
    --label com.centurylinklabs.watchtower.git-repo="https://github.com/org/app.git" \
    --label com.centurylinklabs.watchtower.git-ref="main" \
    myapp:latest

docker run -d \
    --name watchtower \
    -v /var/run/docker.sock:/var/run/docker.sock \
    --restart unless-stopped \
    -e WATCHTOWER_GIT_ENABLE=true \
    nickfedor/watchtower
```

{{< /tab >}}

{{< tab name="Private repository" >}}

```bash {filename="Start app and Watchtower"}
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

{{< /tab >}}

{{< /tabs >}}

Replace `https://github.com/org/app.git` with the clone URL from the table.
A self-hosted API on another port or path also needs [Hosts](#hosts).
`git@git.example.com:org/app.git` may use `https://git.example.com:3000`.
The hostname must match. A different hostname is ignored, and the token is not sent there.

**5.** Wait for the next update session.
Process start is not a session.
The first session records what is already running and does not rebuild `app`.

```bash {filename="The stamp is empty after the first session"}
docker inspect -f '{{index .Config.Labels "com.centurylinklabs.watchtower.git-last-commit"}}' app
```

**6.** Push a commit to `main`.
On the next session the daemon builds `https://github.com/org/app.git#COMMIT`, for the commit you pushed, shown here as *`COMMIT`*. Watchtower then recreates `app` and stamps the replacement.

```bash {filename="After the rebuild the stamp is that commit"}
docker inspect -f '{{index .Config.Labels "com.centurylinklabs.watchtower.git-last-commit"}}' app
```

To follow release tags instead of `main`, set `com.centurylinklabs.watchtower.git-ref` to the tag that is running now, for example `v1.2.0`, and set `com.centurylinklabs.watchtower.git-semver-policy` to `patch`, `minor`, or `major`.
A pre-release such as `v1.2.4-rc.1` is not selected.
[Run Once](../../configuration/scheduling/#run-once) has no memory of the previous tip, so bake `org.opencontainers.image.revision` into the image, and `org.opencontainers.image.version` when you use a tag policy.

### A Compose project on disk

Use this when `api` and `worker` are built from a Compose file on disk, and `db` should keep using the registry. Watchtower checks out the repository in a directory mounted into Watchtower, then applies Compose for the stale services. This is a [local path context](#local-path-context).

**1.** Keep `api` and `worker` on the same ref and the same semver policy.
One project directory is checked out once.
If the two services resolve different commits, Watchtower leaves the project untouched.
`db` has no Git labels, so it stays on the registry path.

**2.** Choose the path where the project will live inside Watchtower, and bind-mount the host directory there.
In the example the path is `/srv/webstack`.
The Compose project name is `webstack`.
Those two strings meet in `WATCHTOWER_COMPOSE_PROJECT`.
`com.docker.compose.project.working_dir` is not this opt-in. Watchtower does not check out the host path Compose recorded when the container was created.

**3.** For a private HTTPS origin, create the same secret file as in the single-service walkthrough and give it only to Watchtower.
An SSH origin uses the key and `known_hosts` file from [Authentication](#authentication).
That key fetches into the mounted directory.
It is not used to build a Git URL context.

**4.** Start the stack.

{{< tabs >}}

{{< tab name="Docker Compose" >}}

{{< tabs >}}

{{< tab name="Public repository" >}}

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

```bash {filename="Start the stack"}
docker compose up -d
```

{{< /tab >}}

{{< tab name="Private repository" >}}

```yaml {filename="docker-compose.yml"}
name: webstack

secrets:
    git_auth_token:
        file: ./secrets/git_auth_token.txt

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
        secrets:
            - git_auth_token
        environment:
            WATCHTOWER_GIT_ENABLE: "true"
            WATCHTOWER_GIT_AUTH_TOKEN: /run/secrets/git_auth_token
            WATCHTOWER_COMPOSE_PROJECT: |
                webstack=/srv/webstack
        restart: unless-stopped
```

```bash {filename="Start the stack"}
docker compose up -d
```

{{< /tab >}}

{{< /tabs >}}

{{< /tab >}}

{{< tab name="Docker CLI" >}}

The application containers are already running from Compose, with the Git labels above.
This command is only Watchtower.

{{< tabs >}}

{{< tab name="Public repository" >}}

```bash {filename="Start Watchtower against the mounted project"}
docker run -d \
    --name watchtower \
    -v /var/run/docker.sock:/var/run/docker.sock \
    -v /srv/webstack:/srv/webstack \
    --restart unless-stopped \
    -e WATCHTOWER_GIT_ENABLE=true \
    -e WATCHTOWER_COMPOSE_PROJECT="webstack=/srv/webstack" \
    nickfedor/watchtower
```

{{< /tab >}}

{{< tab name="Private repository" >}}

```bash {filename="Start Watchtower against the mounted project"}
docker run -d \
    --name watchtower \
    -v /var/run/docker.sock:/var/run/docker.sock \
    -v /srv/webstack:/srv/webstack \
    -v "$(pwd)/secrets/git_auth_token.txt:/run/secrets/git_auth_token:ro" \
    --restart unless-stopped \
    -e WATCHTOWER_GIT_ENABLE=true \
    -e WATCHTOWER_GIT_AUTH_TOKEN=/run/secrets/git_auth_token \
    -e WATCHTOWER_COMPOSE_PROJECT="webstack=/srv/webstack" \
    nickfedor/watchtower
```

{{< /tab >}}

{{< /tabs >}}

{{< /tab >}}

{{< /tabs >}}

Each applied service must keep `com.docker.compose.service`.
Compose writes that label.
Without it, Watchtower cannot name the service and leaves the container untouched.
You can set `com.centurylinklabs.watchtower.compose-dir=/srv/webstack` on `api` and `worker` instead of `WATCHTOWER_COMPOSE_PROJECT`.

**5.** Wait for the next update session.
The first session records `api` and `worker` and does not checkout or apply Compose.

```bash {filename="The stamp is empty after the first session"}
docker inspect -f '{{index .Config.Labels "com.centurylinklabs.watchtower.git-last-commit"}}' api
```

**6.** Push a commit to `main`.
On the next session Watchtower fetches that commit in `/srv/webstack`, applies Compose for `api` and `worker`, and writes the stamp.
`db` is not part of that apply.

```bash {filename="After the apply the stamp is that commit"}
docker inspect -f '{{index .Config.Labels "com.centurylinklabs.watchtower.git-last-commit"}}' api
```

If the mounted project has local files that are not in Git, such as `.env`, enable [Git Compose Stash](../../configuration/git-monitoring/#git-compose-stash) or the checkout stops and the running containers stay as they are.

## How It Works

### Association Versus the Watcher

Association and the watcher are independent.

`com.centurylinklabs.watchtower.git-watch=true` without `com.centurylinklabs.watchtower.git-repo` or a matching [Git Image](../../configuration/git-monitoring/#git-image) mapping is not associated.
Watchtower stays on the registry path and logs at debug.

### Watcher Precedence

| `com.centurylinklabs.watchtower.git-watch` | [Git Enable](../../configuration/git-monitoring/#git-enable) | Watcher |
|:-------------------------------------------|:---------------------------------------------------------------------|:--------|
| absent                                     | `false`                                                              | off     |
| absent                                     | `true`                                                               | on      |
| enabling value                             | either                                                               | on      |
| disabling value                            | either                                                               | off     |

### Accepted git-watch Values

Enabling values are `true`, `yes`, `1`, and `t`.
Disabling values are `false`, `no`, `0`, and `f`.
Case and surrounding spaces are ignored.
An empty or unrecognized value counts as absent.
The [Git Enable](../../configuration/git-monitoring/#git-enable) configuration option then decides.
Watchtower does not warn about an unrecognized value.
Watchtower's other boolean labels do not accept `yes` or `no`.
They warn about a value they cannot read.

### How Watchtower Chooses a Running Revision

Watchtower compares the hosted tip to the first known running revision it can find, in this order:

1. Stamp labels on the container (`com.centurylinklabs.watchtower.git-last-commit`, `com.centurylinklabs.watchtower.git-last-tag`)
2. Image identity (`org.opencontainers.image.revision`, a semver `org.opencontainers.image.version`, or a Git build tag such as `app:git-0123456789ab`)
3. The remote tip remembered earlier in this Watchtower process

```mermaid
flowchart TD
    A[Hosted Git tip] --> B{Stamp labels?}
    B -->|Yes| C[Compare to stamp]
    B -->|No| D{Image revision or git- tag?}
    D -->|Yes| E[Compare to image identity]
    D -->|No| F{Remembered tip in this process?}
    F -->|Yes| G[Compare to remembered tip]
    F -->|No| H[Record tip. Leave container untouched]
    C --> I{Remote has advanced?}
    E --> I
    G --> I
    I -->|No| J[Leave container untouched]
    I -->|Yes| K[Rebuild from the chosen build context]

    classDef step fill:#003343,stroke:#000,stroke-width:2px
    classDef decision fill:#003343,stroke:#000,stroke-width:2px

    class A,C,E,G,H,J,K step
    class B,D,F,I decision
```

### Missing Stamps

A missing stamp is not stale.
Watchtower does not rebuild only to write labels.

{{< callout type="important" >}}
**The [Run Once](../../configuration/scheduling/#run-once) configuration option has no process memory**
Each invocation is a new process.
Without stamp labels or image identity, Watchtower cannot see that Git moved while it was not running.
Bake `org.opencontainers.image.revision` into the image, and `org.opencontainers.image.version` for a tag policy, if you use [Run Once](../../configuration/scheduling/#run-once).

{{< /callout >}}

### Update Session

[No-pull](../../configuration/update-behavior/#disable-image-pulling) skips Git rebuilds for that container.
`/v1/check` reports no update and does not contact the Git remote.

Git work runs only during an update session.
A session starts from the [Schedule](../../configuration/scheduling/#schedule) or [Interval](../../configuration/scheduling/#interval) configuration option, from the [Run Once](../../configuration/scheduling/#run-once) configuration option, or from HTTP [`/v1/update`](../../http-api/endpoints/update/).
Process start is not a session.

```mermaid
flowchart TD
    A[Update session starts] --> B{Associated and watcher on?}
    B -->|No| C[Registry digest path]
    B -->|Yes| D[Resolve hosted branch or tag tip]
    D --> E[Compare to known running revision]
    E --> F{Remote has advanced?}
    F -->|No| G[Leave running container untouched]
    F -->|Yes| H{Build context}
    H -->|Git URL| I[Docker daemon ImageBuild]
    H -->|Local path| J[Fetch, checkout, Compose apply]
    I --> K[Inspect-recreate and write stamps]
    J --> L[Compose recreates services and writes stamps]

    classDef step fill:#003343,stroke:#000,stroke-width:2px
    classDef decision fill:#003343,stroke:#000,stroke-width:2px

    class A,C,D,E,G,I,J,K,L step
    class B,F,H decision
```

### What Happens in a Session

For each associated container whose watcher is on:

1. Resolve the repository URL, ref, and semver policy from [labels](#labels) or the [Git Image](../../configuration/git-monitoring/#git-image) configuration option.
2. Check the hosted remote for the current branch tip or a policy-allowed tag.
3. Compare that tip to the [known running revision](#how-watchtower-chooses-a-running-revision).
4. If the remote has not advanced, leave the running container untouched.
5. If the remote has advanced, rebuild from the chosen [build context](#build-context).
6. After a successful rebuild, write stamp labels on the replacement.

Annotated tags are resolved to the peeled commit, not the tag object.

### Notifications

A custom [notification template](../../notifications/templates/#git-and-oci-report-fields) can print `.Changelog`, `.GitRepo`, `.GitRef`, `.Source`, `.CurrentImageVersion`, `.LatestImageVersion`, `.CurrentImageRevision`, and `.LatestImageRevision` for each updated container.
`.GitRef` is the configured Git ref and nothing else.
A semver-shaped OCI `org.opencontainers.image.version` is never copied into it.
A Git rebuild has no pulled image, so `.LatestImageVersion` and `.LatestImageRevision` stay empty and the new version comes from the resolved Git tag through the changelog `{tag}` placeholder.
A container Watchtower rebuilds from Git needs no release tag lookup, so enabling [`--enable-changelog`](../../configuration/update-behavior/#changelog-links) costs such a container nothing.
A container that only carries Git labels, but is still updated from its registry image, needs the lookup like any other registry update.

The built-in report template adds the ref and the changelog to an updated container when they are set.
With report mode off, a Git update sends `Found new Git revision`, then `Built image` for a Git URL build, then the same stop and start lines as a registry update. Compose sends the found line once, then those stop and start lines for each recreated container. It does not send a built-image line. The identity is `host/path@tag` or `host/path@branch`, with a 12-character commit. The log still records the full commit.

### Failed Builds

A Git URL build finishes before Watchtower replaces the running container. If the build fails, Watchtower leaves that container alone.

A Compose apply can fail after Docker Compose has already recreated some services. Watchtower then:

- Recreates each container that joins the network of a recreated service, or has a legacy link to it, so it uses the new container.
- Treats the recreated containers as out of date, although their `com.centurylinklabs.watchtower.git-last-commit` label already holds the new commit. Every later session applies the project again until an apply succeeds.
- Goes on with the other projects and containers.

A retry keeps the containers that an earlier apply already created for the same commit, so the services that work stay up. It starts the stopped ones again. That includes finished one-shot services, so a job such as a database migration has to be safe to repeat. When a stopped service comes back, the running services that join its network through `network_mode: service:` restart so that they get their connection back. Watchtower leaves such a service running while [a container that it does not recreate](../linked-containers/), such as a job run, uses the service's network. A container outside the project that uses the service's IPC or PID namespace also keeps the service running. A container that runs but fails its health check stays as it is. It has to recover on its own, or you restart it.

A stopped service is part of the retry only when the [Include Stopped Containers](../../configuration/container-selection/#include-stopped-containers) configuration option or its own include-stopped label covers it. One that keeps restarting needs the [Include Restarting Containers](../../configuration/container-selection/#include-restarting-containers) configuration option. Otherwise, an apply of the remaining services can succeed and end the retries while that service stays down.

With a [Cooldown Delay](../../configuration/image-cooldown/#cooldown-delay), a recreated container joins the retry once its new image is old enough.

Watchtower remembers the failure for the life of the process. After a restart, a self-update or a separate [Run Once](../../configuration/scheduling/#run-once) run, it may read the commit from the label and skip the retry. The next session still recreates the running containers that lost the network of a service that started again.

## Build Context

### Two Context Kinds

Monitoring is the same for both kinds.
Watchtower checks a hosted Git ref.
You choose how the image is built.

| Build context | How you select it | Image build | Container update |
|:--------------|:------------------|:------------|:-----------------|
| [Git URL context](#git-url-context) | Git labels only | Docker daemon clones `https://host/repo.git#commit` and builds | Recreate from the running inspect config |
| [Local path context](#local-path-context) | `compose-dir` on the service, or the [Compose Project](../../configuration/git-monitoring/#compose-project) configuration option | Checkout of the Compose [project directory](https://docs.docker.com/reference/compose-file/build/#context), then Compose apply | Compose recreates those services. Watchtower does not inspect-recreate them. |

### How You Select a Context

1. Set `com.centurylinklabs.watchtower.compose-dir`, or map the Compose project with the [Compose Project](../../configuration/git-monitoring/#compose-project) configuration option, to use a local path context.
2. Omit those to use a Git URL context.

{{< callout type="warning" >}}
**`com.docker.compose.project.working_dir` is not an opt-in**
That label is a host path Compose recorded at create time.
Watchtower does not treat it as permission to checkout or apply Compose.

{{< /callout >}}

{{< callout type="warning" >}}
**A missing local path does not fall back to a Git URL context**
If you set `compose-dir` or the [Compose Project](../../configuration/git-monitoring/#compose-project) configuration option and the path is missing or has no compose file, that container is left untouched.

{{< /callout >}}

### Git URL Context

#### When to Use It

Use this when the image should be built from a hosted Git URL, the same as Compose `build.context: https://host/repo.git`.

Typical setup: a single service whose image tracks `https://git.example.com/org/app.git` on `main` or a tag policy.
The Dockerfile lives in that repository.

A Git URL context does not read `compose.yaml`.
New env vars, services, or volumes added only in Compose are not applied.
Use a [local path context](#local-path-context) when the compose file is the source of truth.

#### What the Daemon Builds

On a stale session:

1. Watchtower builds a Docker Git URL context: `https://git.example.com/org/app.git#COMMIT`, or `#COMMIT:SUBDIRECTORY` when `com.centurylinklabs.watchtower.git-context` or the [Git Context](../../configuration/git-monitoring/#git-context) configuration option is set. Here *`COMMIT`* is the commit to build and *`SUBDIRECTORY`* is the build context directory.
2. The Docker daemon clones the repository and builds that commit with the builder that it recommends, which is [BuildKit](https://docs.docker.com/build/buildkit/) by default on Linux.
   Watchtower does not clone the tree first.
   BuildKit leaves the `.git` directory out of the build context, while the [classic builder](#private-repositories) includes it.
   A socket proxy must allow the `/_ping`, `/build`, and `/session` endpoints.
3. The Dockerfile is `com.centurylinklabs.watchtower.git-dockerfile`, or the [Git Dockerfile](../../configuration/git-monitoring/#git-dockerfile) configuration option, defaulting to `Dockerfile`.
4. Watchtower tags the image with the container's image name and with `NAME:git-SHORT_SHA`, where *`SHORT_SHA`* is the commit's first 12 hex characters.
5. Watchtower recreates the container from the running inspect config. The container keeps its image name.
6. Stamp labels are written onto the new container.

{{< callout type="info" >}}
**Exceptions to the image name**
Watchtower never moves a digest or a `git-SHORT_SHA` tag to another image. A container whose image name is one of these takes `NAME:git-SHORT_SHA` as its image name after a rebuild.

When containers share an image name but build from different branches or Dockerfiles, that name refers to the image built last. Watchtower creates the other containers from the image ID of their own build, and `docker ps` shows that ID. They stay on that build after you turn Git monitoring off.

An image name can also belong to a container outside Git monitoring. When that container has an update in the same session, the name stays on its new image and the rebuilt container gets the image ID.

{{< /callout >}}

#### Private Repositories

{{< callout type="info" >}}
**Private Git URL builds require HTTPS**
The Docker daemon's Git URL context cannot use the Watchtower SSH key.
Use HTTPS with the [Git Auth Token](../../configuration/git-monitoring/#git-auth-token) configuration option, or the [Git Username](../../configuration/git-monitoring/#git-username) and [Git Password](../../configuration/git-monitoring/#git-password) configuration options.

{{< /callout >}}

Watchtower gives the credentials to BuildKit as a [build secret](https://docs.docker.com/build/building/secrets/#git-authentication-for-remote-contexts), so they are not stored in the image or in Docker's build history.
BuildKit clones the repository with them in a separate step, which Docker's build history shows as a failed build because it stops after the clone.
The build that follows runs without them, so the Dockerfile can't read them or use them to fetch from another private repository.

BuildKit sends the credentials with its first request, and the build fails when the host rejects them, even for a public repository.
It sends them for private submodules on `github.com` alone, and on any other host the build fails when the repository has one.

{{< callout type="warning" >}}
**The classic builder can store the credentials in the image**
Docker uses its classic builder when BuildKit is turned off in the daemon and for Windows containers.
That builder takes the credentials in the Git URL and leaves them in the `.git/config` file of the build context, so `COPY . .` copies them into the image.
A `.dockerignore` file does not prevent this.
In the Dockerfile, copy only the paths that the image needs.

{{< /callout >}}

#### Nested Dockerfiles

Keep the context at the repository root when the Dockerfile `COPY`s files from outside its own directory.

Set `com.centurylinklabs.watchtower.git-dockerfile` to `build/docker/Dockerfile`.
Set `com.centurylinklabs.watchtower.git-context`, or the [Git Context](../../configuration/git-monitoring/#git-context) configuration option, only when the daemon should receive a subdirectory as the context.

When that subdirectory is a Git submodule or contains one, use Docker 28.4 or later, because BuildKit in older versions [puts the submodule in the wrong directory](https://github.com/moby/buildkit/issues/6138).

#### Example

{{< tabs >}}

{{< tab name="Docker Compose" >}}

```yaml {filename="docker-compose.yml"}
services:
    app:
        image: myapp:latest
        labels:
            com.centurylinklabs.watchtower.git-repo: "https://git.example.com/org/app.git"
            com.centurylinklabs.watchtower.git-ref: "main"
            com.centurylinklabs.watchtower.git-dockerfile: "build/docker/Dockerfile"
```

{{< /tab >}}

{{< tab name="Docker CLI" >}}

```bash {filename="Associate a container with a Git URL context"}
docker run -d \
    --name app \
    --label com.centurylinklabs.watchtower.git-repo="https://git.example.com/org/app.git" \
    --label com.centurylinklabs.watchtower.git-ref="main" \
    --label com.centurylinklabs.watchtower.git-dockerfile="build/docker/Dockerfile" \
    myapp:latest
```

{{< /tab >}}

{{< /tabs >}}

### Local Path Context

#### When to Use It

Use this when the running services were created from a Compose file that uses a local `build.context` (`build: ./api`), and you mount that Compose project directory into Watchtower.

Typical setup: `api` and `worker` with `build: ./api` or `build: ./worker`, plus image-only dependencies that stay on the registry path.

A Compose `build:` key alone does not associate a container.
The container still needs a Git association and the watcher to be on.

#### How You Opt In

Use one of:

1. `com.centurylinklabs.watchtower.compose-dir` on the service (path inside Watchtower).
2. The [Compose Project](../../configuration/git-monitoring/#compose-project) configuration option (`name=/path` on Watchtower, keyed by `com.docker.compose.project`).

Bind-mount the project directory into Watchtower at that path.
Each applied container must have `com.docker.compose.service`.
Without that label Watchtower cannot target a service and leaves the running container untouched.

#### What Watchtower Applies

On a stale session:

1. Group stale, associated containers that share the same resolved project directory.
2. Fetch the hosted remote in that directory once per project.
3. Check out the monitored commit.
4. Apply Compose for the stale associated **service** names only.
5. Write stamp and association labels onto the new containers.
6. Do not also recreate those containers through the inspect path.

Every stale service in that directory must resolve the same commit.
One worktree cannot be checked out at two commits.
When the commits differ, Watchtower leaves the project untouched and retries on a later session.

Compose uses each service's `build.context` relative to the project directory.
The apply rebuilds the image of each applied service that has a `build` section even when an image with that name already exists, as `docker compose up --build` does.
A [`pull_policy`](https://docs.docker.com/reference/compose-file/container-spec/#pull_policy) in the Compose file does not change this.
Services that the applied services depend on keep their own pull policy.
Image-only services in the same file are not rebuilt from Git.

[Jobs](https://docs.docker.com/compose/how-tos/jobs/) in the Compose file are left out of the apply.
Watchtower does not register or compare them, so a scheduled job keeps the definition your own `docker compose up` registered.
An apply also works when the engine's jobs extension is off.
To register a changed job, follow Compose's steps for [changing a registered job](https://docs.docker.com/compose/how-tos/jobs/#change-a-registered-job).

The apply succeeds once the applied services and the services they depend on are ready.
A running service is ready when its health check passes or when it has none.
A one-shot service, such as a database migration, is ready when it exits with code 0, whatever its health check reported.
Any other exit code or a failed health check fails the apply, as described under [Failed Builds](#failed-builds).
If a restart policy restarts a service without a health check, Watchtower waits until that service runs again.
Watchtower doesn't wait for a running service to finish unless an applied service depends on it with the [`service_completed_successfully`](https://docs.docker.com/reference/compose-file/services/#depends_on) condition.

A successful apply doesn't guarantee that every service is still running.
Watchtower can't tell a one-shot service from a long-running one, so it also accepts a web server that exits with code 0 before the check.

Fetch uses the same [Git Auth Token](../../configuration/git-monitoring/#git-auth-token), [Git Password](../../configuration/git-monitoring/#git-password), [Git SSH Key Path](../../configuration/git-monitoring/#git-ssh-key-path), [Git CA Bundle](../../configuration/git-monitoring/#git-ca-bundle), and [Git Insecure Skip TLS](../../configuration/git-monitoring/#git-insecure-skip-tls) configuration options as monitoring.
If fetch fails but the monitored commit is already in the local object store, checkout continues.

#### Dirty Worktrees

If the worktree is dirty and the [Git Compose Stash](../../configuration/git-monitoring/#git-compose-stash) configuration option is off, Watchtower aborts that project and leaves the running containers untouched.

If that configuration option is on, Watchtower saves local files (for example an untracked `.env`), checks out the monitored commit, then writes those files back.

#### Compose Interpolation

Compose interpolates the project's `.env` file.
Watchtower's process environment is not interpolated into `compose.yaml`.
Enable the [Git Compose Stash](../../configuration/git-monitoring/#git-compose-stash) configuration option if that `.env` is local and not committed.

The [Disable Container Restart](../../configuration/update-behavior/#disable-container-restart) configuration option checks out the commit and runs Compose build only.
It does not recreate running services.

#### Example

{{< tabs >}}

{{< tab name="Docker Compose" >}}

```yaml {filename="docker-compose.yml"}
name: webstack

services:
    api:
        build: ./api
        labels:
            com.centurylinklabs.watchtower.git-repo: "https://github.com/org/webstack.git"
            com.centurylinklabs.watchtower.git-ref: "v1.2.0"
            com.centurylinklabs.watchtower.git-semver-policy: "minor"
    worker:
        build: ./worker
        labels:
            com.centurylinklabs.watchtower.git-repo: "https://github.com/org/webstack.git"
            com.centurylinklabs.watchtower.git-ref: "v1.2.0"
            com.centurylinklabs.watchtower.git-semver-policy: "minor"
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
```

`api` and `worker` track the hosted repo.
`db` stays on the registry path.
`/srv/webstack` is the path inside the Watchtower container.
The host directory must be bind-mounted there, and `webstack` must match the Compose project name.

{{< /tab >}}

{{< /tabs >}}

### Local Filesystem Monitoring

Watchtower does not monitor a local Git working tree for file saves.

That workflow is [Compose Watch](https://docs.docker.com/compose/how-tos/file-watch/), configured with [`develop.watch`](https://docs.docker.com/reference/compose-file/develop/#watch) and run with `docker compose up --watch`.

## Configuring a Container

### Enabling Git Monitoring

#### Process-Wide Default

Turn the process-wide default on with the [Git Enable](../../configuration/git-monitoring/#git-enable) configuration option.

#### Per-Container Override

Override that default with `com.centurylinklabs.watchtower.git-watch`.

#### What Is Written After a Rebuild

A rebuilt container, whether Watchtower recreated it or Compose applied it, carries the association labels it needs on its next check.

- `com.centurylinklabs.watchtower.git-repo` is written without credentials.
- `com.centurylinklabs.watchtower.git-host` is written as the API origin, without credentials or a query.
- `com.centurylinklabs.watchtower.git-ref`, `com.centurylinklabs.watchtower.git-semver-policy`, `com.centurylinklabs.watchtower.git-dockerfile`, and `com.centurylinklabs.watchtower.git-context` are written only when a label or a [Git Image](../../configuration/git-monitoring/#git-image) mapping supplied them.
- Values that came from the [Git Dockerfile](../../configuration/git-monitoring/#git-dockerfile) or [Git Context](../../configuration/git-monitoring/#git-context) configuration options are not written.
    A later change to those options still applies to the rebuilt container.
- The built-in defaults, the `main` ref and the `none` semver policy, are not written either.

`git-watch=true` is written only when the source container already had an explicit enabling watch label.
When the watcher was on only because of the [Git Enable](../../configuration/git-monitoring/#git-enable) configuration option, the replacement has no `git-watch` label.
Setting [Git Enable](../../configuration/git-monitoring/#git-enable) to `false` later still applies.

{{< callout type="info" >}}
**Containers rebuilt through Compose by v1.24.0 or earlier**
Those releases also wrote the default ref, semver policy, Dockerfile, and context onto containers rebuilt through Compose.
A container rebuilt that way treats them as its own labels.
A later change to [Git Dockerfile](../../configuration/git-monitoring/#git-dockerfile) or [Git Context](../../configuration/git-monitoring/#git-context) does not reach it.
To check a container, run `docker inspect -f '{{json .Config.Labels}}' CONTAINER` and look for `com.centurylinklabs.watchtower.git-dockerfile` and `com.centurylinklabs.watchtower.git-context`. Replace *`CONTAINER`* with the container name.
If you did not set them, recreate the container with `docker compose up -d --force-recreate SERVICE` so it starts from the labels in your Compose file. Replace *`SERVICE`* with the container's Compose service.

{{< /callout >}}

### Where Settings Come From

Watchtower reads the repository URL, ref, and semver policy from the container's Watchtower labels when `com.centurylinklabs.watchtower.git-repo` is set.

If that label is absent, Watchtower uses the [Git Image](../../configuration/git-monitoring/#git-image) mapping whose key matches the container's exact `ImageName()`.
There is no process-wide default repository.

{{< tabs >}}

{{< tab name="Container labels" >}}

Use this when the Git settings belong on the service itself.

{{< tabs >}}

{{< tab name="Docker Compose" >}}

```yaml {filename="docker-compose.yml"}
services:
    app:
        image: myapp:latest
        labels:
            com.centurylinklabs.watchtower.git-repo: "https://github.com/org/app.git"
            com.centurylinklabs.watchtower.git-ref: "main"
            com.centurylinklabs.watchtower.git-semver-policy: "minor"
```

{{< /tab >}}

{{< tab name="Docker CLI" >}}

```bash {filename="Set Git labels on the application container"}
docker run -d \
    --name app \
    --label com.centurylinklabs.watchtower.git-repo="https://github.com/org/app.git" \
    --label com.centurylinklabs.watchtower.git-ref="main" \
    --label com.centurylinklabs.watchtower.git-semver-policy="minor" \
    myapp:latest
```

{{< /tab >}}

{{< /tabs >}}

Watchtower uses `https://github.com/org/app.git` on `main` with a `minor` semver policy.

{{< /tab >}}

{{< tab name="Git Image mapping" >}}

Use the [Git Image](../../configuration/git-monitoring/#git-image) configuration option when you do not want Git labels on every service.
The mapping key must match `ImageName()` including the tag (`app` is not `app:latest`).
The mapping does not turn the watcher on.

{{< tabs >}}

{{< tab name="Docker Compose" >}}

```yaml {filename="docker-compose.yml"}
services:
    watchtower:
        image: nickfedor/watchtower
        volumes:
            - /var/run/docker.sock:/var/run/docker.sock
        environment:
            WATCHTOWER_GIT_ENABLE: "true"
            WATCHTOWER_GIT_IMAGE: |
                myapp:latest=https://github.com/org/app.git#main@minor
    app:
        image: myapp:latest
```

{{< /tab >}}

{{< tab name="Docker CLI" >}}

```bash {filename="Map the image on Watchtower"}
docker run -d \
    --name app \
    myapp:latest

docker run -d \
    --name watchtower \
    -v /var/run/docker.sock:/var/run/docker.sock \
    --restart unless-stopped \
    -e WATCHTOWER_GIT_ENABLE=true \
    -e WATCHTOWER_GIT_IMAGE="myapp:latest=https://github.com/org/app.git#main@minor" \
    nickfedor/watchtower
```

{{< /tab >}}

{{< /tabs >}}

`app` has no Git labels.
Watchtower uses the mapping for `myapp:latest`: `https://github.com/org/app.git` on `main` with a `minor` semver policy.

{{< /tab >}}

{{< tab name="Labels and a mapping" >}}

When both are present, the container labels are used.
The [Git Image](../../configuration/git-monitoring/#git-image) mapping is ignored for that container.

{{< tabs >}}

{{< tab name="Docker Compose" >}}

```yaml {filename="docker-compose.yml"}
services:
    watchtower:
        image: nickfedor/watchtower
        volumes:
            - /var/run/docker.sock:/var/run/docker.sock
        environment:
            WATCHTOWER_GIT_ENABLE: "true"
            WATCHTOWER_GIT_IMAGE: |
                myapp:latest=https://github.com/org/app.git#develop@major
    app:
        image: myapp:latest
        labels:
            com.centurylinklabs.watchtower.git-repo: "https://github.com/org/app.git"
            com.centurylinklabs.watchtower.git-ref: "main"
            com.centurylinklabs.watchtower.git-semver-policy: "patch"
```

{{< /tab >}}

{{< tab name="Docker CLI" >}}

```bash {filename="Labels override the Watchtower mapping"}
docker run -d \
    --name app \
    --label com.centurylinklabs.watchtower.git-repo="https://github.com/org/app.git" \
    --label com.centurylinklabs.watchtower.git-ref="main" \
    --label com.centurylinklabs.watchtower.git-semver-policy="patch" \
    myapp:latest

docker run -d \
    --name watchtower \
    -v /var/run/docker.sock:/var/run/docker.sock \
    --restart unless-stopped \
    -e WATCHTOWER_GIT_ENABLE=true \
    -e WATCHTOWER_GIT_IMAGE="myapp:latest=https://github.com/org/app.git#develop@major" \
    nickfedor/watchtower
```

{{< /tab >}}

{{< /tabs >}}

Watchtower uses `main` and `patch` from the labels, not `develop` and `major` from the mapping.

{{< /tab >}}

{{< /tabs >}}

### Defaults

| Field | Default when unset |
|:------|:-------------------|
| `com.centurylinklabs.watchtower.git-ref` | `main` |
| `com.centurylinklabs.watchtower.git-semver-policy` | `none` (follow the configured ref) |

### Invalid Semver Policy

An explicit `com.centurylinklabs.watchtower.git-semver-policy` that is not `none`, `patch`, `minor`, or `major` is rejected.
That container is skipped for the session.

`patch`, `minor`, and `major` consider release tags only.
A pre-release such as `v1.2.4-rc.1` is ignored.
Build metadata (`v1.2.3+sha`) does not change the comparison.
When release tags compare equal, such as `v1.2.3` and `1.2.3` or `v1.2.3+a` and `v1.2.3+b`, Watchtower uses the tag whose name sorts first.
A pre-release baseline still advances to the later release (`v1.2.3-rc.1` to `v1.2.3`).

### Per-Image Mapping

The [Git Image](../../configuration/git-monitoring/#git-image) configuration option uses `image=repo[#ref][@policy]`.
Repeatable values are newline-separated.

| Part | When omitted |
|:-----|:-------------|
| `#ref` | `main` |
| `@policy` | `none` |

### Labels

#### Association Labels

| Label | Values | Effect |
|:------|:-------|:-------|
| `com.centurylinklabs.watchtower.git-repo` | Git clone URL | Associates the container with a repository |
| `com.centurylinklabs.watchtower.git-ref` | branch or tag | Ref to watch. Defaults to `main` |
| `com.centurylinklabs.watchtower.git-host` | HTTP API base URL | HTTP API origin when it is not the clone URL. See [Hosts](#hosts) |
| `com.centurylinklabs.watchtower.git-branch` | branch or tag | Alias for `git-ref` |
| `com.centurylinklabs.watchtower.git-semver-policy` | `none`, `patch`, `minor`, or `major` | Semver tag advancement. Defaults to `none` |
| `com.centurylinklabs.watchtower.git-watch` | loose boolean | Overrides the [Git Enable](../../configuration/git-monitoring/#git-enable) configuration option |
| `com.centurylinklabs.watchtower.git-dockerfile` | path relative to the build context | Dockerfile for a Git URL context. Defaults to `Dockerfile`, or the [Git Dockerfile](../../configuration/git-monitoring/#git-dockerfile) configuration option |
| `com.centurylinklabs.watchtower.git-context` | subdirectory of the Git repository | Git URL context subdirectory (`#commit:subdir`). Defaults to the [Git Context](../../configuration/git-monitoring/#git-context) configuration option |
| `com.centurylinklabs.watchtower.compose-dir` | path inside Watchtower | Opts this service into a [local path context](#local-path-context) |
| `com.centurylinklabs.watchtower.changelog-url` | URL template | Optional notification changelog URL. Does not enable [`--enable-changelog`](../../configuration/update-behavior/#changelog-links) |
| `com.centurylinklabs.watchtower.enable-changelog` | loose boolean | Enables the changelog notification line and the versioned release link for this container |

#### Stamp Labels

| Label | Values | Effect |
|:------|:-------|:-------|
| `com.centurylinklabs.watchtower.git-last-commit` | commit SHA | Written after a Git rebuild |
| `com.centurylinklabs.watchtower.git-last-tag` | tag name | Written after a tag rebuild |

{{< callout type="info" >}}
**Do not set stamp labels by hand**
They are a cache of the running revision, not a reason to update.
When a later apply omits an optional field, for example no tag or no dockerfile, Watchtower removes that label from the replacement container.

{{< /callout >}}

## Authentication

### HTTPS and HTTP

Use a token or a username and password when the clone URL starts with `https://`.

Watchtower tries the configured credentials in this order and stops at the first match:

1. [Git Auth Token](../../configuration/git-monitoring/#git-auth-token)
2. [Git Username](../../configuration/git-monitoring/#git-username) together with [Git Password](../../configuration/git-monitoring/#git-password)
3. No credentials. The remote must allow anonymous reads.

Watchtower sends these credentials to the host that a container's `com.centurylinklabs.watchtower.git-repo` label names, including a self-hosted server.
An image can carry that label, so configure them only when you trust the Git labels of the containers Watchtower monitors.

A [Git URL context](#git-url-context) build is performed by the Docker daemon, not by Watchtower.
The daemon is given those credentials for an `https://` clone URL, as described under [Private Repositories](#private-repositories).
It is not given an SSH key.
A private repository on this path needs an `https://` URL and either a token or a username and password.

A plain `http://` clone URL never receives the token, username, or password.
Watchtower reads it without them for ref checks and checkouts.
The Docker daemon also builds it without them.
Use HTTPS for a private repository.

### SSH

Use an SSH key when the clone URL is `ssh://` or `git@host:path`.

Mount the private key and set [Git SSH Key Path](../../configuration/git-monitoring/#git-ssh-key-path).
Also mount a `known_hosts` file and set [Git SSH Known Hosts](../../configuration/git-monitoring/#git-ssh-known-hosts).
The Watchtower image has no host keys of its own, so the connection fails when that file is missing.

Without [Git SSH Key Path](../../configuration/git-monitoring/#git-ssh-key-path), the connection falls back to an SSH agent named by the `SSH_AUTH_SOCK` environment variable.
The Watchtower image runs no SSH agent, so an SSH remote needs the key unless you mount an agent socket and set that variable.

The HTTPS token and password are not sent on the SSH connection.
They are still used for the clone host's HTTP API.
A self-hosted server needs a matching `git-host` label for that, as described under [Hosts](#hosts).

SSH lists refs, and it checks out a [local path context](#local-path-context) whose origin is SSH.
It does not build a Git URL context.

### Local Path Origins

Checkout uses the origin URL already recorded in that project directory.

An SSH origin uses the SSH key, even when an HTTPS token is also configured.
An HTTPS origin uses the token, or the username and password.

### Docker Secrets

{{< callout type="important" >}}
**Prefer Docker Secrets for tokens and passwords**
Point the [Git Auth Token](../../configuration/git-monitoring/#git-auth-token) and [Git Password](../../configuration/git-monitoring/#git-password) configuration options at a mounted file, typically `/run/secrets/SECRET_NAME`, where *`SECRET_NAME`* is the name of the Docker secret.
Watchtower reads the file contents at startup.
Do not put the value in the compose file or in the Watchtower process environment.

{{< /callout >}}

Tokens and passwords never appear in labels, `/v1/config`, or events.
`/v1/config` exposes `git_enable` only.

### TLS

Private HTTPS CAs use the [Git CA Bundle](../../configuration/git-monitoring/#git-ca-bundle) configuration option.

The [Git Insecure Skip TLS](../../configuration/git-monitoring/#git-insecure-skip-tls) configuration option disables verification on clone, ls-remote, REST probes, and local path project checkout.

### Example

{{< tabs >}}

{{< tab name="Docker Compose" >}}

{{< tabs >}}

{{< tab name="Docker Secrets" >}}

This is the recommended method for Git tokens and passwords.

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
```

{{< /tab >}}

{{< tab name="SSH key" >}}

Mount the private key and a `known_hosts` file.
The runtime image is scratch and has no default host keys.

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

A relative path starts with `./` and is read from the Compose project directory, which is the directory of the first Compose file unless you set `--project-directory`.

{{< /tab >}}

{{< /tabs >}}

{{< /tab >}}

{{< tab name="Docker CLI" >}}

{{< tabs >}}

{{< tab name="Secret file" >}}

This is the recommended method for Git tokens and passwords.

```bash {filename="Mount a token file"}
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

{{< tab name="SSH key" >}}

```bash {filename="Mount an SSH key and known_hosts"}
docker run -d \
    --name watchtower \
    -v /var/run/docker.sock:/var/run/docker.sock \
    -v "SSH_KEY_FILE:/run/secrets/id_ed25519:ro" \
    -v "KNOWN_HOSTS_FILE:/run/secrets/known_hosts:ro" \
    --restart unless-stopped \
    -e WATCHTOWER_GIT_ENABLE=true \
    -e WATCHTOWER_GIT_SSH_KEY_PATH=/run/secrets/id_ed25519 \
    -e WATCHTOWER_GIT_SSH_KNOWN_HOSTS=/run/secrets/known_hosts \
    nickfedor/watchtower
```

Replace the following:

- *`SSH_KEY_FILE`*: the absolute path of the SSH private key on the Docker host
- *`KNOWN_HOSTS_FILE`*: the absolute path of the `known_hosts` file on the Docker host

{{< /tab >}}

{{< /tabs >}}

{{< /tab >}}

{{< /tabs >}}

### Hosts

#### Purpose

Watchtower has two ways to see whether a branch or tag has moved:

- Ask Git on that server. This always works.
- Ask GitHub, GitLab, Gitea, or Forgejo through that server's HTTP API. This is faster.

Watchtower already uses the HTTP API on `github.com`, `gitlab.com`, and `codeberg.org`.
You do not set anything extra for those remotes.

On a server you run yourself, the clone URL is often not the HTTP API. A common case is SSH clone plus Gitea on another port:

- Clone URL: `git@git.example.com:org/app.git`
- Web UI and HTTP API: `https://git.example.com:3000`

Set `com.centurylinklabs.watchtower.git-host` on **that container** to the HTTP API base URL.
Watchtower then uses that URL for ref checks.
It derives a releases link when the built-in hostname identifies the provider, or when the API origin has one exact path prefix named `github`, `gitlab`, `gitea`, `forgejo`, or `codeberg`.
A pathless self-hosted origin such as `https://git.example.com:3000` does not identify the provider, so Watchtower does not guess a changelog link.
Set `com.centurylinklabs.watchtower.changelog-url` when a custom server needs a different release-page layout.
If the server is not GitHub, GitLab, Gitea, or Forgejo, Watchtower still asks Git.

This label does not turn monitoring on, choose the repository, or supply credentials.

#### When You Do Not Need It

- The repository is on `github.com`, `gitlab.com`, or `codeberg.org`
- The clone URL is already `https://git.example.com/org/app.git` on port 443 and you only need Watchtower to ask Git

#### When You Need It

The container's `git-repo` is an SSH URL, or the HTTP API is on a different port or path than the clone URL, and you want Watchtower to use that HTTP API.

The label's hostname must match the clone URL.
`git@git.example.com:org/app.git` may use `https://git.example.com:3000`.
A different hostname is ignored, and Watchtower asks Git on the clone URL.
The process token is not sent to that other host.

#### What to Put In It

The API base URL only, for example `https://git.example.com:3000` or `https://git.example.com/gitlab`.
Do not include a repository path.
For an unknown self-hosted hostname, only the exact single-segment prefixes `github`, `gitlab`, `gitea`, `forgejo`, and `codeberg` provide a provider hint for changelog derivation.
A pathless or custom multi-segment prefix does not identify the provider.

#### Example

{{< tabs >}}

{{< tab name="Docker Compose" >}}

```yaml {filename="docker-compose.yml"}
services:
    app:
        image: myapp:latest
        labels:
            com.centurylinklabs.watchtower.git-repo: "git@git.example.com:org/app.git"
            com.centurylinklabs.watchtower.git-ref: "main"
            com.centurylinklabs.watchtower.git-host: "https://git.example.com:3000"
```

{{< /tab >}}

{{< tab name="Docker CLI" >}}

```bash {filename="Set the HTTP API origin on the application container"}
docker run -d \
    --name app \
    --label com.centurylinklabs.watchtower.git-repo="git@git.example.com:org/app.git" \
    --label com.centurylinklabs.watchtower.git-ref="main" \
    --label com.centurylinklabs.watchtower.git-host="https://git.example.com:3000" \
    myapp:latest
```

{{< /tab >}}

{{< /tabs >}}

The example does the following:

- `git-repo` is the SSH clone URL Watchtower (or the Docker daemon) uses to fetch Git
- `git-host` is the Gitea HTTP API at port 3000
- Watchtower asks that API whether `main` has moved

## Common mistakes

| What you see | Cause | What to change |
|:-------------|:------|:---------------|
| Repository label is set and nothing rebuilds | The watcher is off | Set `WATCHTOWER_GIT_ENABLE=true`, or `com.centurylinklabs.watchtower.git-watch=true` |
| `git-watch=true` and the container stays on the registry path | No repository association | Set `git-repo`, or a [Git Image](../../configuration/git-monitoring/#git-image) mapping whose key matches `ImageName()` including the tag |
| Labels and `--git-image` disagree | Labels win | Remove the mapping or the labels. Do not expect both to merge |
| First session does not rebuild | There is no baseline yet, or the image already matches the remote | Push a new commit, or bake `org.opencontainers.image.revision` before using [Run Once](../../configuration/scheduling/#run-once) |
| Compose project never updates | `com.docker.compose.project.working_dir` was used as the opt-in | Set `com.centurylinklabs.watchtower.compose-dir` or [Compose Project](../../configuration/git-monitoring/#compose-project). The path is inside Watchtower |
| Compose apply is skipped | The path is missing, has no compose file, or the container has no `com.docker.compose.service` | Mount the project and keep the Compose service label |
| Local files such as `.env` disappear, or the project is skipped | The worktree is dirty | Commit the files, or enable [Git Compose Stash](../../configuration/git-monitoring/#git-compose-stash) |
| Two services in one project never update together | They resolved different commits | Point them at the same ref and policy. One directory is checked out once |
| Private Git URL build fails | The clone URL is SSH | Use HTTPS and a token. SSH is for a local path checkout |
| Self-hosted API is never used | `git-host` names a different hostname than the clone URL | Use the same hostname. Port and path may differ |
| A new `v1.2.4-rc.1` tag is ignored | `patch`, `minor`, and `major` select release tags only | Publish `v1.2.4`, or follow the pre-release ref with policy `none` |
| A session sees a newer ref and does not rebuild | [No-pull](../../configuration/update-behavior/#disable-image-pulling) or [Monitor Only](../../configuration/update-behavior/#monitor-only) is set | Those options check Git and do not build. `/v1/check` with no-pull does not contact Git and reports no update |
| An invalid policy skips one container | `git-semver-policy` is not `none`, `patch`, `minor`, or `major` | Fix or remove the label. Other containers continue |

## Behavior

### First Update Session

The first session after setup records what is already running.
It does not rebuild only to write a stamp.

1. Watchtower starts and waits for a session.
2. The session checks the remote.
3. Watchtower compares that tip to stamp labels, then to the running image.
4. If those match the remote, or if none of them are present, the running container is left untouched.
5. When nothing on the image identifies the running revision, Watchtower remembers the current remote tip in memory for this process.

A later session in the same process rebuilds only if the remote advances past that remembered tip.

### After the Remote Advances

1. Push a commit to `main`, or publish a policy-allowed tag.
2. Wait for the next update session.
3. Watchtower compares the remote tip to the known running revision.
4. If the tip has advanced, Watchtower rebuilds using the configured build context and writes a stamp on the replacement.
5. If the build or the Compose apply fails, a later session tries again. [Failed Builds](#failed-builds) describes what happens to the containers until then.

### Interaction with Other Update Options

| Configuration option | When the watcher is on |
|:---------------------|:-----------------------|
| [Monitor Only](../../configuration/update-behavior/#monitor-only) | Check Git and report stale. Do not checkout, build, apply Compose, or recreate |
| [Disable Image Pulling](../../configuration/update-behavior/#disable-image-pulling) | Check Git only. Do not checkout or ask Docker to build |
| [Disable Container Restart](../../configuration/update-behavior/#disable-container-restart) | Build if allowed. Do not recreate |
| [Cooldown Delay](../../configuration/image-cooldown/#cooldown-delay) | Skip for images Watchtower just produced. Applied only when the remote has advanced |
| HTTP [`/v1/update`](../../http-api/endpoints/update/) | Same update path |
| Pinned digest + associated + watch on | Git path wins |

### Monitor Only and Disable Image Pulling

The [Monitor Only](../../configuration/update-behavior/#monitor-only) and [Disable Image Pulling](../../configuration/update-behavior/#disable-image-pulling) configuration options never write stamp labels.
They report stale only when the remote has advanced past the known running revision.

### Disable Container Restart

The [Disable Container Restart](../../configuration/update-behavior/#disable-container-restart) configuration option can ask Docker to build, or Compose to build, but cannot persist the stamp on the running container.
The container stays stale until you recreate it.
Watchtower remembers the image it built for that container and commit.
Later sessions report the container stale with that image and build again only when the remote advances.
The memory lasts only while Watchtower runs.
The first session after Watchtower restarts builds the current commit once more.

When the watcher is off, the container stays on the registry digest path.
