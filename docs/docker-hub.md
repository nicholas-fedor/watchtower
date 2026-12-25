# Watchtower

<img src="https://github.com/nicholas-fedor/watchtower/raw/main/.github/assets/watchtower-logo-circle.svg" width="180" alt="Watchtower logo" />

[![latest version](https://img.shields.io/github/tag/nicholas-fedor/watchtower.svg)](https://github.com/nicholas-fedor/watchtower/releases)
[![Apache-2.0 License](https://img.shields.io/github/license/nicholas-fedor/watchtower.svg)](https://www.apache.org/licenses/LICENSE-2.0)

Watchtower checks your running Docker containers for new images. When it finds one, it pulls the image and replaces the container with a new one that has the same options.

It suits homelabs, media centers, and local development environments. It isn't a good fit for commercial or production environments.

## Quickstart

Watchtower needs Docker 24.0 or later. Start it with the following command:

```bash
docker run --detach \
    --name watchtower \
    --restart unless-stopped \
    --volume /var/run/docker.sock:/var/run/docker.sock \
    nickfedor/watchtower
```

The [quickstart page](https://watchtower.nickfedor.com/latest/quickstart/) also covers Docker Compose.

## Tags

| Tag                                              | Follows                             |
|:-------------------------------------------------|:------------------------------------|
| `latest`                                         | Every stable release                |
| `1`                                              | Every stable release of version 1   |
| A minor version, such as `1.26`                  | Every patch release of that version |
| A full version without the `v`, such as `1.26.0` | That release and no other           |
| `nightly`                                        | The `main` branch, for testing      |

Each of these tags supports `amd64`, `i386`, `armhf`, `arm64v8`, and `riscv64`. Docker pulls the image for your host's architecture. A tag that starts with an architecture, such as `arm64v8-latest`, has the image for that architecture alone.

The GitHub Container Registry has the same images under `ghcr.io/nicholas-fedor/watchtower`.

## Documentation

The documentation is at <https://watchtower.nickfedor.com/>.

## Getting help and contributing

- Ask questions in the [discussions](https://github.com/nicholas-fedor/watchtower/discussions).
- Report bugs and request features in the [issues](https://github.com/nicholas-fedor/watchtower/issues/new/choose).
- Read the [contributing guide](https://github.com/nicholas-fedor/watchtower/blob/main/CONTRIBUTING.md) before you open a pull request.
- Report vulnerabilities as the [security policy](https://github.com/nicholas-fedor/watchtower/blob/main/SECURITY.md) describes.
