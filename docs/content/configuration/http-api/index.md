---
title: HTTP API
weight: 13
---
The [HTTP API overview](../../http-api/overview/) explains how to set up and use the API.

## HTTP API host

Sets the IP address that the HTTP API [listens on](../../http-api/configuration/host-and-port/#http-api-host).

```text
            Argument: --http-api-host
Environment Variable: WATCHTOWER_HTTP_API_HOST
                Type: String
             Default: None (all IPv4 interfaces)
```

## HTTP API port

Sets the port that the HTTP API [listens on](../../http-api/configuration/host-and-port/#http-api-port).

```text
            Argument: --http-api-port
Environment Variable: WATCHTOWER_HTTP_API_PORT
                Type: String
             Default: 8080
```

## HTTP API token

Sets the [token](../../http-api/configuration/authentication/#http-api-token) that clients must send. Every endpoint under `/v1/` needs it, except `/v1/events`.

```text
            Argument: --http-api-token
Environment Variable: WATCHTOWER_HTTP_API_TOKEN
                Type: String
             Default: None
```

The value can also be the path of a file, such as a [Docker Secret](../../getting-started/docker-secrets/).

## HTTP API events token

Sets the [token](../../http-api/configuration/authentication/#http-api-events-token) for the `/v1/events` endpoint, which doesn't accept the HTTP API token.

```text
            Argument: --http-api-events-token
Environment Variable: WATCHTOWER_HTTP_API_EVENTS_TOKEN
                Type: String
             Default: None
```

The value can also be the path of a file, such as a [Docker Secret](../../getting-started/docker-secrets/).

## HTTP API endpoints

Turns on endpoints of the HTTP API.

```text
            Argument: --http-api-endpoints
Environment Variable: WATCHTOWER_HTTP_API_ENDPOINTS
                Type: Comma- or whitespace-separated string list
             Default: None (HTTP API disabled)
```

- The values are `health`, `update`, `metrics`, `containers`, `check`, `history`, `images`, `config`, `events`, and `swagger`. See [Endpoints](../../http-api/overview/#endpoints).
- The value `all` turns on every endpoint. Don't combine it with other values.
- The values `update` and `all` stop the scheduled updates, unless the [`http-api-periodic-polls`](../scheduling/#http-api-periodic-polls) configuration option is on.
- Watchtower exits at startup when a value is wrong or a required token is missing.
- Repeat the argument for more endpoints, or list all names in one value of the environment variable.

## HTTP API rate limit

Sets the number of requests that each IP address can make per minute. Further requests get status code 429. Watchtower exits at startup if the value is less than 1.

```text
            Argument: --http-api-rate-limit
Environment Variable: WATCHTOWER_HTTP_API_RATE_LIMIT
                Type: Integer
             Default: 60
```

## HTTP API check timeout

Sets how long a `/v1/check` request can take. Increase it if checks fail with `context deadline exceeded`. Watchtower exits at startup if the value is negative.

```text
            Argument: --http-api-check-timeout
Environment Variable: WATCHTOWER_HTTP_API_CHECK_TIMEOUT
                Type: Duration
             Default: 5m
```

## HTTP API update timeout

Sets how long a `/v1/update` request can take. Increase it if updates fail with `context deadline exceeded`. Watchtower exits at startup if the value is negative.

```text
            Argument: --http-api-update-timeout
Environment Variable: WATCHTOWER_HTTP_API_UPDATE_TIMEOUT
                Type: Duration
             Default: 10m
```

## HTTP API TLS certificate

Sets the path of the certificate file for [HTTPS](../../http-api/configuration/tls/). It needs the [`http-api-tls-key`](#http-api-tls-key) configuration option as well.

```text
            Argument: --http-api-tls-cert
Environment Variable: WATCHTOWER_HTTP_API_TLS_CERT
                Type: String
             Default: None (HTTP)
```

## HTTP API TLS key

Sets the path of the private key file for [HTTPS](../../http-api/configuration/tls/). It needs the [`http-api-tls-cert`](#http-api-tls-certificate) configuration option as well.

```text
            Argument: --http-api-tls-key
Environment Variable: WATCHTOWER_HTTP_API_TLS_KEY
                Type: String
             Default: None (HTTP)
```

## HTTP API trusted proxies

Sets the IP addresses or CIDR ranges of your reverse proxies, separated by commas.
Without it, the rate limit and the log treat all clients behind a proxy as one.

```text
            Argument: --http-api-trusted-proxies
Environment Variable: WATCHTOWER_HTTP_API_TRUSTED_PROXIES
                Type: String array
             Default: None
```

## HTTP API proxy header

Sets the header in which a [trusted proxy](#http-api-trusted-proxies) sends the client's IP address, such as `X-Forwarded-For` (Traefik, Caddy), `X-Real-IP` (Nginx), or `CF-Connecting-IP` (Cloudflare).

```text
            Argument: --http-api-proxy-header
Environment Variable: WATCHTOWER_HTTP_API_PROXY_HEADER
                Type: String
             Default: X-Forwarded-For
```

## HTTP API CORS origins

Sets the origins of the websites that can call the API from a browser, separated by commas. Each entry needs a scheme and a host, such as `https://app.example.org`. When an endpoint is on, Watchtower exits at startup if an entry is invalid. To allow every subdomain of a domain, use a wildcard such as `https://*.example.org`, which doesn't include `https://example.org` itself. The value `*` allows any website and makes Watchtower ignore the other entries, even invalid ones.

```text
            Argument: --http-api-cors-origins
Environment Variable: WATCHTOWER_HTTP_API_CORS_ORIGINS
                Type: String array
             Default: None (same-origin only)
```

## Deprecated configuration options

{{< callout type="warning" >}}
Watchtower v2 removes these configuration options. Add the endpoint to the [`http-api-endpoints`](#http-api-endpoints) configuration option instead.

{{< /callout >}}

### HTTP API containers

Turns on the `containers` endpoints.

```text
            Argument: --http-api-containers
Environment Variable: WATCHTOWER_HTTP_API_CONTAINERS
                Type: Boolean
             Default: false
```

### HTTP API metrics

Turns on the `metrics` endpoints.

```text
            Argument: --http-api-metrics
Environment Variable: WATCHTOWER_HTTP_API_METRICS
                Type: Boolean
             Default: false
```

### HTTP API update

Turns on the `update` endpoint, which [stops the scheduled updates](../scheduling/#http-api-periodic-polls) by default.

```text
            Argument: --http-api-update
Environment Variable: WATCHTOWER_HTTP_API_UPDATE
                Type: Boolean
             Default: false
```
