---
title: Securely Connecting Watchtower to Docker
weight: 15
---
Watchtower can connect to a remote Docker daemon over TLS, where the daemon and Watchtower verify each other's certificates.

{{< callout type="warning" >}}
**Anyone who can reach an unprotected Docker daemon controls its host**

Follow Docker's guide to [protect the Docker daemon socket](https://docs.docker.com/engine/security/protect-access/#use-tls-https-to-protect-the-docker-daemon-socket), which creates the certificates and sets up the daemon. The daemon must run with `tlsverify`, since `tls` alone lets in clients without a certificate.

{{< /callout >}}

## Configuration

Mount a directory with the client's certificates into the Watchtower container and set the [`host`](../../configuration/docker-connection/#docker-host), [`cert-path`](../../configuration/docker-connection/#tls-certificates-path), and [`tlsverify`](../../configuration/docker-connection/#enable-docker-tls-verification) configuration options.

{{< tabs >}}

{{< tab name="Docker Compose" >}}

```yaml
services:
    watchtower:
        image: nickfedor/watchtower
        environment:
            - DOCKER_HOST=tcp://HOST:2376
            - DOCKER_CERT_PATH=/etc/ssl/docker
            - DOCKER_TLS_VERIFY=1
        volumes:
            - CERT_DIR:/etc/ssl/docker:ro
        restart: unless-stopped
```

{{< /tab >}}

{{< tab name="Docker CLI" >}}

```bash
docker run -d \
  --name watchtower \
  -v "CERT_DIR:/etc/ssl/docker:ro" \
  nickfedor/watchtower --host tcp://HOST:2376 --cert-path /etc/ssl/docker --tlsverify
```

{{< /tab >}}

{{< /tabs >}}

Replace the following:

- *`HOST`*: the host name or IP address of the Docker host, as named in its server certificate. Enclose an IPv6 address in brackets, such as `[2001:db8::1]`.
- *`CERT_DIR`*: the absolute path of a directory with the client's `ca.pem`, `cert.pem`, and `key.pem` files. Keep the private keys of the CA and the server out of it.

## Troubleshooting

| Problem | Solution |
| ------- | -------- |
| A warning that the host uses the insecure scheme `http://` | Use the `tcp://` address of a daemon that runs with `tlsverify`. |
| A warning that the host uses the local socket `unix://` | Set the Docker host, which is the local socket by default, or turn off TLS verification. |
| The certificates aren't found | Check that you mounted `CERT_DIR` at the path in `cert-path` and that it has all three files. |
| The connection fails with a certificate error | Check that it hasn't expired and that its Subject Alternative Name lists the host. |
| The connection fails | Check that the firewall allows port 2376. |

## Docker socket proxies

A socket proxy filters which Docker API requests an app can make.
To use one, set the [`host`](../../configuration/docker-connection/#docker-host) configuration option to its address.

These projects are examples. Review a project yourself before you give it access to the Docker socket.

- <https://github.com/Tecnativa/docker-socket-proxy>
- <https://github.com/11notes/docker-socket-proxy>
- <https://github.com/linuxserver/docker-socket-proxy>
- <https://github.com/wollomatic/socket-proxy>
