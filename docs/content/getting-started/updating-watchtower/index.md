---
title: Updating Watchtower
weight: 6
---
Watchtower updates its own container like any other when it monitors the Docker daemon that it runs on. With the [`run-once`](../../configuration/scheduling/#run-once) configuration option, it never updates itself.

Watchtower never updates another container with the `com.centurylinklabs.watchtower` label. When it runs as a binary, it has no container of its own and leaves every container with that label alone.

If Docker or the host stops during a self-update, Watchtower finishes or retries the update once its container restarts. This requires the `always` or `unless-stopped` restart policy.

## Port configuration limitation

Without [ephemeral self-updates](../../advanced-features/ephemeral-self-updates/), Watchtower doesn't update itself when its container has a published port, since the old and the new container can't use the same port at once. It then logs `Published port detected - self-updates disabled.` at startup, unless `run-once` is on.

To use the [HTTP API](../../http-api/overview/) with self-updates, do one of the following:

- Don't publish the port, and reach the API through a Docker network.
- Turn on [ephemeral self-updates](../../advanced-features/ephemeral-self-updates/).
