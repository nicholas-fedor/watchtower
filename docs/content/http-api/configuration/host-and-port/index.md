---
title: Host and Port
weight: 1
---
The HTTP API listens on port 8080 of all IPv4 interfaces by default.

{{< callout type="warning" >}}
This exposes the API to every network with access to the container. Unless a firewall or reverse proxy protects the port, publish it on one address, as in `127.0.0.1:8080:8080`.

{{< /callout >}}

## HTTP API host

Set the [`http-api-host`](../../../configuration/http-api/#http-api-host) configuration option to the IP address to listen on:

| Value | Listens on |
|-------|------------|
| Not set | All IPv4 interfaces |
| `127.0.0.1` or `::1` | The local machine |
| `192.0.2.100` | That address |
| `::` | All IPv6 interfaces. On Linux, macOS, and Windows, also all IPv4 interfaces |

In a container, the address is one of the container's own.

## HTTP API port

Set the [`http-api-port`](../../../configuration/http-api/#http-api-port) configuration option to listen on another port. For a container, you can instead change the published port, as in `9000:8080`.
