---
title: Docker Connection
weight: 2
---
## Docker host

Sets the Docker daemon to connect to, such as `tcp://hostname:port` for a [remote host](../../advanced-features/remote-hosts/).
Each Watchtower instance connects to one daemon.

```text
            Argument: --host, -H
Environment Variable: DOCKER_HOST
                Type: String
             Default: unix:///var/run/docker.sock
```

## Docker API version

Sets the Docker API version for client-daemon communication.

```text
            Argument: --api-version, -a
Environment Variable: DOCKER_API_VERSION
                Type: String
             Default: Autonegotiated
```

Watchtower falls back to autonegotiation when the version doesn't work.
Docker's [API version matrix](https://docs.docker.com/reference/api/engine/#api-version-matrix) lists the version of each Docker release.

## Enable Docker TLS verification

Connects to a remote Docker daemon over TLS and verifies its certificate.
See [Securely Connecting Watchtower to Docker](../../advanced-features/secure-connections/).

```text
            Argument: --tlsverify
Environment Variable: DOCKER_TLS_VERIFY
                Type: Boolean
             Default: false
```

- The [Docker host](#docker-host) must start with `tcp://` or `https://`, which mean the same here.
- A remote host also needs the [certificates path](#tls-certificates-path). Without it, Watchtower stops at startup.
- The value is a boolean, so `0` or `false` turns verification off. The Docker CLI differs and verifies when the variable has any value.

## TLS certificates path

Sets the directory inside the Watchtower container with the client's `ca.pem`, `cert.pem`, and `key.pem` files.

```text
            Argument: --cert-path
Environment Variable: DOCKER_CERT_PATH
                Type: String
             Default: None
```

## Disable memory swappiness

Sets memory swappiness to `nil` for Podman compatibility with crun and cgroupv2, overriding Podman's default of `0`.

```text
            Argument: --disable-memory-swappiness
Environment Variable: WATCHTOWER_DISABLE_MEMORY_SWAPPINESS
                Type: Boolean
             Default: false
```

## CPU copy mode

Controls which CPU settings Watchtower copies when it recreates a container.
Podman can refuse a container with the `NanoCPUs` setting that Docker accepts.

```text
            Argument: --cpu-copy-mode
Environment Variable: WATCHTOWER_CPU_COPY_MODE
                Type: String
     Possible Values: auto, full, none
             Default: auto
```

- `auto`: copies all CPU settings, but leaves out `NanoCPUs` when Watchtower detects Podman.
- `full`: copies all CPU settings.
- `none`: removes all CPU limits.

## Recreating containers on Podman

Watchtower talks to Podman through its Docker-compatible API. It recreates a container from what that API reports, so settings that the API leaves out are missing afterward.

| Setting | Reason | After recreation |
| --------- | ---------------- | ------------------ |
| Timezone (`--tz`) | The Docker-compatible API leaves it out | The image's timezone |
| Umask (`--umask`) | The Docker-compatible API leaves it out | The OCI runtime's default umask, such as `0022` |
| A `k8s-file` log driver and its options, such as `max-size` | The API reports the driver as `json-file` and leaves out its options | `json-file` without those options, so the log size limit falls back to `log_size_max` in `containers.conf` (unlimited by default) |
| Podman metadata, such as `CreateCommand` and the systemd notify mode | The Docker API doesn't have it | Not set |
| A stop signal of `SIGTERM` set with `--stop-signal`, when the image sets none | Podman reports the same signal for a container without one | The new image's stop signal, if it has one |
| An IP address set with `--ip` or `--ip6`, or with `ipv4_address` or `ipv6_address` in Compose | Podman doesn't report it | A new address from the network, except that Podman 5.8 keeps the IPv4 address |

To work around these losses:

- Set the timezone through the `TZ` environment variable, which Watchtower keeps on recreation and which takes effect when the image or app reads it.
- Let other containers connect to the container by its name. Podman resolves the name for containers on the same bridge network, unless you created the network with `--disable-dns`. Clients outside that network can use a published port.
- Manage the container with a Podman Quadlet that sets `AutoUpdate=registry` and the `com.centurylinklabs.watchtower.enable=false` label, so that `podman auto-update` updates it instead of Watchtower. Podman recreates the container from the unit, which keeps every setting in the table.
