---
title: Registry & Authentication
weight: 5
---
## REPO_USER

Sets the user name for private registries.

```text
            Argument: None
Environment Variable: REPO_USER
                Type: String
             Default: None
```

It needs [`REPO_PASS`](#repo_pass) as well. Watchtower uses the pair for every registry that has no credentials in the [Docker configuration file](#docker_config).

## REPO_PASS

Sets the password for private registries. A registry with two-factor authentication, such as Docker Hub, needs an access token instead.

```text
            Argument: None
Environment Variable: REPO_PASS
                Type: String
             Default: None
```

This variable can't point to a file, so it doesn't work with Docker secrets. To keep the password out of your command line, use an environment file or a [Docker configuration file](../../advanced-features/private-registries/#docker-configuration-file).

## DOCKER_CONFIG

Sets the directory of the Docker configuration file, `config.json`, inside the container.

```text
            Argument: None
Environment Variable: DOCKER_CONFIG
                Type: String
             Default: /
```

See [Docker configuration file](../../advanced-features/private-registries/#docker-configuration-file) for how to create and mount the file.

For `lscr.io` images, set credentials for `ghcr.io`, as [GitHub Container Registry](../../advanced-features/image-cooldown/#github-container-registry-ghcrio) describes.

## Skip registry TLS verification

Turns off TLS certificate verification for Watchtower's requests to every registry. Use it for a registry with a self-signed certificate.

```text
            Argument: --registry-tls-skip
Environment Variable: WATCHTOWER_REGISTRY_TLS_SKIP
                Type: Boolean
             Default: false
```

{{< callout type="warning" >}}
Without verification, Watchtower can't tell whether it talks to the real registry. Don't use this option for registries on a network you don't trust.

{{< /callout >}}

{{< callout type="info" >}}
**Registries that serve plain HTTP**

This option doesn't affect the Docker daemon, which pulls the images. Add a registry that serves plain HTTP to the daemon's `insecure-registries` setting in the form your images use, such as `localhost:5000`. Otherwise, the pull fails with `http: server gave HTTP response to HTTPS client`.

A registry on a loopback address, such as `localhost`, works without an entry as long as neither `daemon.json` nor the daemon's `--insecure-registry` flag sets any. Once one of them does, or `daemon.json` has an empty list, Docker Engine 29.10.0 and later [don't trust loopback addresses](https://github.com/moby/moby/pull/53868) on their own.

```json {filename="/etc/docker/daemon.json"}
{
    "insecure-registries": ["registry.example.com", "localhost:5000"]
}
```

{{< /callout >}}

## Minimum registry TLS version

Sets the lowest TLS version for registry connections.

```text
            Argument: --registry-tls-min-version
Environment Variable: WATCHTOWER_REGISTRY_TLS_MIN_VERSION
     Possible Values: TLS1.2, TLS1.3
             Default: TLS1.2
```

Any other value logs a warning, and Watchtower uses TLS 1.2.

## Proxy configuration

Watchtower connects to registries through a proxy when its container has these [standard environment variables](https://pkg.go.dev/net/http#ProxyFromEnvironment). They have no command-line arguments.

```text
            Argument: None
Environment Variable: HTTP_PROXY / http_proxy
                Type: String (e.g., "http://proxy.example.com:3128")
             Default: None
```

```text
            Argument: None
Environment Variable: HTTPS_PROXY / https_proxy
                Type: String (e.g., "http://proxy.example.com:3128")
             Default: None
```

```text
            Argument: None
Environment Variable: NO_PROXY / no_proxy
                Type: Comma-separated string (e.g., "localhost,127.0.0.1,internal.example.com")
             Default: None
```

For a proxy that needs a login, put the credentials in the URL, such as `http://USERNAME:PASSWORD@proxy.example.com:3128`.

## Warn on HEAD failure

Controls the warning that Watchtower logs when a HEAD request for an image fails. Watchtower then pulls the image to compare it, which counts against the registry's pull rate limit.

```text
            Argument: --warn-on-head-failure
Environment Variable: WATCHTOWER_WARN_ON_HEAD_FAILURE
     Possible Values: always, auto, never
             Default: auto
```

- `auto` warns for `docker.io` and `ghcr.io`, which support HEAD requests and limit pulls.
- Watchtower logs the warning but doesn't send a notification for it.

## Registry backoff window

Limits the time Watchtower spends retrying a request after a registry returns `429 Too Many Requests`.

```text
            Argument: --registry-backoff-window
Environment Variable: WATCHTOWER_REGISTRY_BACKOFF_WINDOW
                Type: Duration
             Default: 3m
```

If you leave this setting unset, Watchtower keeps its [usual retry timing and logging](../../advanced-features/image-cooldown/#throttled-requests).
Set `3m` explicitly to keep the three-minute window and enable a one-millisecond buffer and an `info` log for each retry.

Each request gets its own window, starting at its first `429`.
The window limits when the next attempt can start. A pull in progress can finish later.
Containers on the same registry share its rate limit. A failed pull leaves the container running, and Watchtower continues checking the other containers in scope.

- If `Retry-After` is missing or under 100 milliseconds, waits start at 100 to 150 milliseconds and grow to 30 seconds. Set `0s` to skip these retries.
- For longer waits, Watchtower uses the shorter of 30 seconds and the positive window you set. With `0s`, the 30-second limit still applies.
- Before a retry, Watchtower waits at least one millisecond longer than the registry asks. If the delay would exceed the time left, Watchtower leaves the image for the next session.

With a window of `3m` and a `Retry-After` of `50µs`, Watchtower schedules the first retry in 100 to 150 milliseconds.
The [Docker Hub pull limit](../../advanced-features/image-cooldown/#docker-hub) still applies.

At `info`, each failed attempt that schedules a retry logs the container, image, attempt number, registry wait (`retry_after`), and scheduled delay (`retry_delay`). Both times use milliseconds. A zero registry wait can mean the registry omitted it.
A successful retry logs the number of retries, elapsed time, and window. The count excludes the first attempt.

If the request runs out of time, Watchtower logs `Registry retry window exhausted` at `info`.
The `stop_reason` field explains why Watchtower stopped.

- `delay_exceeds_window` means the next wait would take longer than the time left.
- `window_expired` means the window closed while the request waited for the registry or a pull slot.

The container warning and session report include the retry count, elapsed time, window, and any quota the registry reported.
The default log notification summarizes the outcome once per request.
If a registry often limits your pulls, check its quota and spread out the pulls.

For a five-minute window with Docker Compose, add `WATCHTOWER_REGISTRY_BACKOFF_WINDOW` to the `environment` section of the Watchtower service.

```yaml {filename="docker-compose.yml"}
services:
  watchtower:
    image: nickfedor/watchtower
    volumes:
      - /var/run/docker.sock:/var/run/docker.sock
    environment:
      WATCHTOWER_REGISTRY_BACKOFF_WINDOW: "5m"
```

If you also set `--registry-backoff-window` in `command`, the argument takes precedence.
Run `docker compose up -d watchtower` to apply the change. Restarting the container keeps its old environment.
