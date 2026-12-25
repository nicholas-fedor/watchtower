---
title: Authentication
weight: 2
---
The HTTP API has two tokens. The [health probes](../../endpoints/health/) and the [Swagger UI](../../endpoints/swagger/) page need none.

| Token | Endpoints |
|-------|-----------|
| [`http-api-token`](../../../configuration/http-api/#http-api-token) | All others under `/v1/` |
| [`http-api-events-token`](../../../configuration/http-api/#http-api-events-token) | [`/v1/events`](../../endpoints/events/) |

Use long random tokens, such as the output of `openssl rand -base64 32`, and keep them in [Docker Secrets](../../../getting-started/docker-secrets/).

## HTTP API token

Clients send the token in the `Authorization` header, with or without the word `Bearer`:

```bash
curl -H "Authorization: Bearer API_TOKEN" http://localhost:8080/v1/metrics
```

Replace *`API_TOKEN`* with your HTTP API token.

A client that can't set headers can send it in a cookie named `access_token`.

{{< callout type="warning" >}}
**Cookies allow cross-site request forgery**

With [`http-api-cors-origins`](../../../configuration/http-api/#http-api-cors-origins), a website can send requests with the cookie of its visitor. Use the header where you can.

{{< /callout >}}

Watchtower logs each failed attempt with the client's IP address.

## HTTP API events token

Clients send the events token in the `Authorization` header or in the `access_token` query parameter, which a browser's `EventSource` needs. [Events](../../endpoints/events/) has examples.

The events token is separate because query parameters end up in access logs and browser history. Change it if someone else may have seen it.
