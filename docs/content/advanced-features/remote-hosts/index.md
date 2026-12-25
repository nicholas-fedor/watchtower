---
title: Remote Hosts
weight: 13
---
By default, Watchtower monitors the Docker daemon that it runs on. With the [`host`](../../configuration/docker-connection/#docker-host) configuration option, it monitors a remote daemon instead and doesn't need the local Docker socket.

```bash
docker run -d \
  --name watchtower \
  nickfedor/watchtower --host "tcp://192.0.2.10:2375"
```

Replace `192.0.2.10` with the address of your remote Docker host.

{{< callout type="warning" >}}
Port 2375 has no encryption and gives anyone who can connect to it full control of the host.
Use [TLS](../secure-connections/) outside a trusted network.

{{< /callout >}}
