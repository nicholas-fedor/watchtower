<div align="center">
  <img src="./.github/assets/watchtower-logo-circle.svg" width="400" alt="Watchtower logo" />

# Watchtower

  Automate Docker container updates
  <br/><br/>

  [![codecov](https://codecov.io/gh/nicholas-fedor/watchtower/branch/main/graph/badge.svg)](https://codecov.io/gh/nicholas-fedor/watchtower)
  [![Pulls from DockerHub](https://img.shields.io/docker/pulls/nickfedor/watchtower.svg)](https://hub.docker.com/r/nickfedor/watchtower)
  [![Go Reference](https://pkg.go.dev/badge/github.com/nicholas-fedor/watchtower.svg)](https://pkg.go.dev/github.com/nicholas-fedor/watchtower)
  [![Ask DeepWiki](https://deepwiki.com/badge.svg)](https://deepwiki.com/nicholas-fedor/watchtower)
  [![Apache-2.0 License](https://img.shields.io/github/license/nicholas-fedor/watchtower.svg)](https://www.apache.org/licenses/LICENSE-2.0)
  [![latest version](https://img.shields.io/github/tag/nicholas-fedor/watchtower.svg)](https://github.com/nicholas-fedor/watchtower/releases)

</div>

Watchtower checks your running Docker containers for new images. When it finds one, it pulls the image and replaces the container with a new one that has the same options.

It suits homelabs, media centers, and local development environments. It isn't a good fit for commercial or production environments.

## Requirements

| Component     | Supported                                          |
|:--------------|:---------------------------------------------------|
| Docker        | 24.0 or later (Engine API 1.43)                    |
| Architectures | `amd64`, `i386`, `armhf`, `arm64v8`, and `riscv64` |

## Quickstart

```bash
docker run --detach \
    --name watchtower \
    --restart unless-stopped \
    --volume /var/run/docker.sock:/var/run/docker.sock \
    nickfedor/watchtower
```

The [quickstart page](https://watchtower.nickfedor.com/latest/quickstart/) also covers Docker Compose.

## Documentation

The documentation is at <https://watchtower.nickfedor.com/>.

## Getting help and contributing

- Ask questions in the [discussions](https://github.com/nicholas-fedor/watchtower/discussions).
- Report bugs and request features in the [issues](https://github.com/nicholas-fedor/watchtower/issues/new/choose).
- Read the [contributing guide](CONTRIBUTING.md) before you open a pull request.
- Report vulnerabilities as the [security policy](SECURITY.md) describes.

## Star history

<a href="https://www.star-history.com/?repos=nicholas-fedor%2Fwatchtower&type=date&legend=bottom-right">
 <picture>
   <source media="(prefers-color-scheme: dark)" srcset="https://api.star-history.com/chart?repos=nicholas-fedor/watchtower&type=date&theme=dark&legend=bottom-right" />
   <source media="(prefers-color-scheme: light)" srcset="https://api.star-history.com/chart?repos=nicholas-fedor/watchtower&type=date&legend=bottom-right" />
   <img alt="Star History Chart" src="https://api.star-history.com/chart?repos=nicholas-fedor/watchtower&type=date&legend=bottom-right" />
 </picture>
</a>
