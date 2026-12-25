---
title: Introduction
weight: 1
---
Watchtower monitors your running Docker containers and their images.
When the registry has a new version of an image, Watchtower pulls it and replaces the container with a new one that has the same options.

Watchtower can also follow a branch or tag of a Git repository and rebuild the image when it changes. See [Git Monitoring](../../advanced-features/git-monitoring/).

## Image tags

Watchtower follows the exact tag that a container runs. It never moves a container to another tag.

| Container's image         | Updates when                                                                   |
|---------------------------|--------------------------------------------------------------------------------|
| `nginx` or `nginx:latest` | The `latest` tag gets a new image, which can be a new major version            |
| `nginx:1.29`              | The `1.29` tag gets a new image, such as for a patch release, but not for 1.30 |
| `pihole/pihole:2023.11`   | The `2023.11` tag gets a new image, but not for 2023.12                        |
| `nginx@sha256:DIGEST`     | Never from a registry, since a digest always refers to the same image          |

{{< callout type="warning" >}}
An update of the `latest` tag can include breaking changes. A version tag lowers that risk but doesn't remove it, since the publisher can move the tag to another image. To keep a container on one exact image, pin it to a digest and leave [Git monitoring](../../advanced-features/git-monitoring/) off for it, since a rebuild from Git replaces a pinned image too.

{{< /callout >}}
