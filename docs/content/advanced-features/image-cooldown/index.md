---
title: Image Cooldown
weight: 3
---
A cooldown holds back an update until the new image is old enough.
That leaves its publisher time to notice and withdraw a compromised or broken release before Watchtower installs it.

{{< callout type="warning" >}}
**The cooldown applies to all updates, including security patches**

Weigh the length of the cooldown against how soon you need critical fixes.

{{< /callout >}}

## Configuration

Set the cooldown for all containers with the [`cooldown-delay`](../../configuration/image-cooldown/#cooldown-delay) configuration option, such as `24h` or `3d12h`.
The `com.centurylinklabs.watchtower.cooldown-delay` label overrides it for one container, and a value of `0` turns the cooldown off for that container.

{{< tabs >}}

{{< tab name="Docker Compose" >}}

```yaml {filename="docker-compose.yml"}
services:
  watchtower:
    image: nickfedor/watchtower
    volumes:
      - /var/run/docker.sock:/var/run/docker.sock
    environment:
      - WATCHTOWER_COOLDOWN_DELAY=24h

  # Requires the image to be 48 hours old
  api:
    image: myorg/api:latest
    labels:
      - "com.centurylinklabs.watchtower.cooldown-delay=48h"

  # Updates without a cooldown
  redis:
    image: redis:latest
    labels:
      - "com.centurylinklabs.watchtower.cooldown-delay=0"
```

{{< /tab >}}

{{< tab name="Docker CLI" >}}

```bash
docker run -d \
  --name watchtower \
  -v /var/run/docker.sock:/var/run/docker.sock \
  nickfedor/watchtower \
  --cooldown-delay 24h

docker run -d \
  --name api \
  --label=com.centurylinklabs.watchtower.cooldown-delay="48h" \
  myorg/api:latest
```

{{< /tab >}}

{{< /tabs >}}

{{< callout type="info" >}}
Watchtower logs a warning about a label that isn't a valid duration and uses the global cooldown.

{{< /callout >}}

## How it works

When a container has a newer image, Watchtower reads the image's creation time from the registry without downloading the image.

| Image age                              | Action                                                           |
|----------------------------------------|------------------------------------------------------------------|
| Longer than the cooldown               | Updates the container                                            |
| Within the cooldown                    | Leaves the container alone until a later session                 |
| Unknown                                | Leaves the container alone, since the image could be brand-new   |
| Negative, with a time in the future    | Leaves the container alone and logs a warning                    |

Each container has its own cooldown check, so containers with the same image can update at different times.
Watchtower doesn't check the age for [`monitor-only`](../../configuration/update-behavior/#monitor-only) containers, which never update.

{{< callout type="warning" >}}
**No cooldown with no-pull**

With [`no-pull`](../../configuration/update-behavior/#disable-image-pulling), Watchtower never fetches an image from a registry and skips the cooldown check.

{{< /callout >}}

### Limitations

- The creation time is the time of the image's **build** and not of its push. An image built days ago and pushed today passes the cooldown.
- An attacker can fake the creation time of an image. A cooldown doesn't replace [image signatures](../image-signatures/).
- A wrong clock on the Watchtower host makes the age wrong too.
- An image without a creation time, which some build tools and registries don't provide, never updates while the cooldown is on.

## Registry rate limits

When a container has a newer image, the cooldown check sends requests that can count against a registry's rate limit.

### Docker Hub

Docker Hub [limits pulls](https://docs.docker.com/docker-hub/usage/pulls/) per six hours, to 100 without a login and 200 with a free account.
The cooldown check costs one pull for a single-platform image and two for a multi-platform image, each time Watchtower finds the newer image.
The regular update check costs none.

Over the limit, Watchtower marks the container as failed and logs one warning that names it. It tries again in the next session.

### GitHub Container Registry (ghcr.io)

GHCR throttles requests per organization, and everyone who pulls that organization's public images shares the limit.
This includes `lscr.io/linuxserver/*` images, which GHCR serves.

{{< callout type="important" >}}
**Avoid the top of the hour**

The limits of popular organizations, such as `linuxserver`, run out for the first minute or two of every hour, when scheduled update tools run together. Pick another minute, as in `--schedule "0 17 3 * * *"`. With `--interval`, start Watchtower at least five minutes past the hour.

{{< /callout >}}

Logging in to `ghcr.io` keeps your checks apart from anonymous ones and lets Watchtower run them in parallel.
A login to `lscr.io` alone has no effect.
Pulls of a public organization's images can still hit the shared limit.

### Throttled requests

When a registry returns `429 Too Many Requests` for an update check, a pull, or a cooldown check, Watchtower waits for the time that the response gives and tries again. For a wait of more than 30 seconds, it logs a warning and leaves the image for the next session instead.

If the response has no wait or one under 100 milliseconds, as is common for GHCR, Watchtower chooses its own waits. They start at about 100 milliseconds and get longer, for up to 3 minutes in total. To change that limit, set the [Registry backoff window](../../configuration/registry-and-authentication/#registry-backoff-window). The [Docker Hub](#docker-hub) pull limit is an exception, because Watchtower leaves the image for the next session when that response has no wait.

A longer window can make a session much longer, because each throttled image can wait that long. For the HTTP API, the [check](../../configuration/http-api/#http-api-check-timeout) and [update](../../configuration/http-api/#http-api-update-timeout) timeouts still end a request.

After a `429` response, Watchtower slows down its later requests to that registry.
When the retries run out, it marks the container as failed and logs one warning that names it. The error gives the number of attempts and their duration, which notification templates can also read as [fields](../../notifications/templates/#rate-limit-fields).

## Notifications

Notifications show how the cooldown applies to an image:

```text
nickfedor/watchtower:latest created more than 1 day ago - eligible for update
nickfedor/watchtower:latest created less than 1 day ago - eligible in 18 hours 23 minutes (Fri, 02 Jan 2026 21:23:00 UTC)
nickfedor/watchtower:latest creation time unavailable (cooldown: 1 day) - update check unavailable
```
