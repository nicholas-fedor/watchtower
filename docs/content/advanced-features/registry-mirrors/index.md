---
title: Registry Mirrors
weight: 12
---
When the Docker daemon has [registry mirrors](https://docs.docker.com/docker-hub/image-library/mirror/), Watchtower uses them for its update checks. Watchtower itself has no option for mirrors.

The daemon's `registry-mirrors` setting applies to Docker Hub images. Watchtower checks images of other registries, such as `ghcr.io`, on their own host.

## Configuration

Add the mirrors to the daemon's configuration file and restart Docker:

```json {filename="/etc/docker/daemon.json"}
{
    "registry-mirrors": [
        "https://primary-mirror.example.com",
        "https://backup-mirror.example.com"
    ]
}
```

Watchtower tries the mirrors in this order and falls back to Docker Hub when none of them works. When a mirror still returns a rate limit (HTTP status 429) after the [retries](../image-cooldown/#throttled-requests), the check ends instead.

## Troubleshooting

With [debug logging](../../configuration/logging-and-output/#debug), Watchtower logs `Resolved registry mirror configuration` with the mirrors it found. When a mirror doesn't work, check the following:

- The host can connect to the mirror. Test it with `curl -I https://mirror.example.com/v2/`.
- The mirror accepts the credentials that Watchtower has for Docker Hub, since Watchtower uses them for mirrors as well.
- For a mirror with a self-signed certificate, the daemon lists the mirror under `insecure-registries` and Watchtower's [`registry-tls-skip`](../../configuration/registry-and-authentication/#skip-registry-tls-verification) configuration option is on. Don't do this on a network you don't trust.
