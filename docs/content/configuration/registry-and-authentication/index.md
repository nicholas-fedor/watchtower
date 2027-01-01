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

It needs [`REPO_PASS`](#repo_pass) as well. Watchtower uses the pair for every registry that has no credentials in the [Docker configuration file](#docker_config), unless [`REPO_REGISTRY`](#repo_registry) names one.

## REPO_PASS

Sets the password for private registries. A registry with two-factor authentication, such as Docker Hub, needs an access token instead.

```text
            Argument: None
Environment Variable: REPO_PASS
                Type: String
             Default: None
```

This variable can't point to a file, so it doesn't work with Docker secrets. To keep the password out of your command line, use an environment file or a [Docker configuration file](../../advanced-features/private-registries/#docker-configuration-file).

## REPO_REGISTRY

Limits `REPO_USER` and `REPO_PASS` to images from one registry. Watchtower doesn't use them for images from any other registry.

```text
            Argument: None
Environment Variable: REPO_REGISTRY
                Type: String (e.g., "ghcr.io")
             Default: None
```

The value is the registry's host as it appears in the image name, with its port if it has one. A URL or a path after the host stops Watchtower at startup.

For Docker Hub, use `docker.io`. The Docker daemon's [registry mirrors](../../advanced-features/registry-mirrors/) can get the credentials as well, since they serve Docker Hub images.

For `lscr.io` images, use `ghcr.io`. The credentials then apply to the images of both hosts.

If you mount a Docker configuration file as well, make sure that it works. When Watchtower can't read the file, update checks fail for images from every other registry. When it can't run a [credential helper](../../advanced-features/private-registries/#credential-helpers), they fail for the other registries that use the helper.

## DOCKER_CONFIG

Sets the directory of the Docker configuration file, `config.json`, inside the container.

```text
            Argument: None
Environment Variable: DOCKER_CONFIG
                Type: String
             Default: /
```

See [Docker configuration file](../../advanced-features/private-registries/#docker-configuration-file) for how to create and mount the file.

Docker's `DOCKER_AUTH_CONFIG` environment variable works as well. Its value is the JSON of a configuration file that has an `auths` section and no other settings. Credentials in the variable override the ones in the file.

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

## Registry backoff window

Sets how long Watchtower retries a registry request that gets `429 Too Many Requests` without a usable wait.

```text
            Argument: --registry-backoff-window
Environment Variable: WATCHTOWER_REGISTRY_BACKOFF_WINDOW
                Type: Duration (e.g., 0s, 1m, 10m)
             Default: 3m
```

{{< callout type="info" >}}
- With `0s`, the request fails at the first `429` response without a usable wait.
- A number without a unit in the environment variable, such as `60`, is in seconds.
- Watchtower exits at startup if the value is negative.

{{< /callout >}}

See [Throttled requests](../../advanced-features/image-cooldown/#throttled-requests) for what counts as a usable wait and how a longer window affects a session.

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
