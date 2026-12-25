---
title: Swagger UI
weight: 11
---
The Swagger UI documents the HTTP API in your browser and lets you try requests.
To turn it on, include `swagger` in the [`http-api-endpoints`](../../../configuration/http-api/#http-api-endpoints) configuration option. It leaves out the endpoints that are off, so include those that you want to see.

Then open `http://HOST:8080/swagger/index.html`, where *`HOST`* is the host name or IP address of the Docker host. Use `https://` with [TLS](../../configuration/tls/).

## Try it out

The page itself doesn't need a token. Its requests do, except for those to the [health](../health/) endpoints:

1. Click **Authorize**.
2. Paste the HTTP API token under **BearerAuth**, without the word `Bearer`. The events token goes under **EventsToken**.
3. Click **Authorize**, then **Close**.
4. Use **Try it out** on an endpoint. This sends a real request, and an update request updates your containers.

{{< callout type="warning" >}}
**Try it out doesn't work for events**

Swagger UI waits for a response to end, which an event stream never does. Use `curl` or a browser's `EventSource`, as [Events](../events/) describes.

{{< /callout >}}

Swagger UI also works behind a reverse proxy. The page requests `/swagger/doc.json` and API paths such as `/v1/update` from the root of the host that served it. A proxy that serves Watchtower under a path such as `/watchtower/` has to pass those on too.

## OpenAPI specification

Watchtower serves the [OpenAPI](https://spec.openapis.org/) 3.1 document of its API at `/swagger/doc.json`. The repository has a [copy with every endpoint](https://github.com/nicholas-fedor/watchtower/blob/main/internal/api/testdata/http-api-openapi.golden).
