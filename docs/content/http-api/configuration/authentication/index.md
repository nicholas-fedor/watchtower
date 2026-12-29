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

Watchtower logs each failed attempt with the client's IP address.

### Token cookie

A client that can't set headers can send the token in a cookie named `access_token`. Use the header where you can, because a browser may also send the cookie when another website makes the request.

To prevent that, Watchtower answers a `POST` request from another website with 403 when the token comes from the cookie. A page on another port or subdomain of the same host counts as another website.

To let a website use the cookie, add its origin to the [`http-api-cors-origins`](../../../configuration/http-api/#http-api-cors-origins) configuration option. The value `*` doesn't allow cookies from any website.

{{< callout type="warning" >}}
A website that you add can start updates for every visitor who has the cookie. Add a website if you trust it with that access.

{{< /callout >}}

If you use the cookie through a reverse proxy without HTTPS, set the proxy to pass on the original `Host` header. Otherwise, Watchtower can't tell your own page from another website.

## HTTP API events token

Clients send the events token in the `Authorization` header or in the `access_token` query parameter, which a browser's `EventSource` needs. [Events](../../endpoints/events/) has examples.

The events token is separate because query parameters end up in access logs and browser history. Change it if someone else may have seen it.
