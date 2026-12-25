---
title: Usage
weight: 3
---
## Requirements

- **Docker**: Watchtower's tests cover Docker Engine API version 1.43 and later, which Docker 24.0 introduced. `docker version` shows the version of your host.
- **Access to the Docker API**: Mount `/var/run/docker.sock` into the Watchtower container, or name another host with the [`DOCKER_HOST`](../../configuration/docker-connection/#docker-host) environment variable.

## Next steps

- [Quickstart](../../quickstart/) has the Compose file and the `docker run` command that start Watchtower.
- [Configuration](../../configuration/introduction/) explains how to set options.
- [Container Selection](../container-selection/) covers which containers Watchtower updates.
- [Scheduling](../../configuration/scheduling/) sets when Watchtower checks for updates.
- [Notifications](../../notifications/introduction/) covers messages about updates.
- [Private Registries](../../advanced-features/private-registries/) covers images that need a login.
- [Git Monitoring](../../advanced-features/git-monitoring/) rebuilds images when a Git branch or tag changes.
