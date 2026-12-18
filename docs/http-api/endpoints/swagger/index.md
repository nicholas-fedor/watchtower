# Swagger UI

## Overview

The `/swagger/` endpoint serves an interactive, browser-based Swagger UI that renders the Watchtower HTTP API specification.

To enable the Swagger UI, include `swagger` in [`http-api-endpoints`](../../../configuration/http-api/index.md#http_api_endpoints) (for example `WATCHTOWER_HTTP_API_ENDPOINTS=swagger` or `all`).

## Endpoint

| **Name**  | **Method** | **Endpoint** | **Auth** | **Description**                                                |
|:---------:|:----------:|:------------:|:--------:|:---------------------------------------------------------------|
| Swagger   |   `GET`    | `/swagger/*` |   No     | Interactive API documentation rendered via Swagger UI          |

The endpoint is mounted as a wildcard route (`/swagger/`) so that all Swagger UI assets are served under this prefix.
Accessing `/swagger/index.html` returns the main documentation page and sub-paths serve the static assets the UI needs.

## Security

The Swagger UI page does not require authentication to access.

Calling protected APIs via **Try it out** still requires the [`http-api-token`](../../../configuration/http-api/index.md#http_api_token) (or events token for `/v1/events`) through Swagger UI’s **Authorize** control. That is the same protection as any other client.

The same guidance that applies to the rest of the HTTP API applies here as well:

- Never expose the HTTP API (including the Swagger UI) directly to the Internet — the UI documents every route surface.
- Always use TLS.
- Only enable the endpoints you actually need.

If you place the API behind a reverse proxy (Traefik, Caddy, Nginx, etc.), configure [trusted proxies](../../../configuration/http-api/index.md#http_api_trusted_proxies) and [CORS origins](../../../configuration/http-api/index.md#http_api_cors_origins) accordingly.

## OpenAPI Specification

The UI is powered by a machine-readable [OpenAPI Specification](https://spec.openapis.org/){target="_blank" rel="noopener noreferrer"} (OAS) document that describes every enabled Watchtower endpoint.
The document uses **OpenAPI 3.1** and is served as JSON at `/swagger/doc.json`.

It has a schema for the body of every JSON response, the query parameters of each endpoint, and the [error format](../../overview/index.md#error_responses) they share.

!!! Note
    Swagger UI renders the spec as CommonMark in most tooltip and description fields, per the [OAS rich text requirements](https://spec.openapis.org/#rich-text-formatting){target="_blank" rel="noopener noreferrer"}.

## Under the Hood

Watchtower builds the document when it starts, from the Go types of its API handlers, using [Huma](https://huma.rocks/){target="_blank" rel="noopener noreferrer"}.
The document always matches the running version and lists only the endpoints you enabled.

Then, Fiber v3's [`gofiber/contrib/v3/swaggo`](https://docs.gofiber.io/contrib/v3_swaggo_v1.x.x/swaggo/){target="_blank" rel="noopener noreferrer"} middleware package is used to serve the bundled [Swagger UI](https://swagger.io/docs/open-source-tools/swagger-ui/){target="_blank" rel="noopener noreferrer"} assets.
The page works without Internet access, because its assets are part of the Watchtower binary.

A snapshot of the document with every endpoint enabled is kept in the repository at [internal/api/testdata/http-api-openapi.golden](https://github.com/nicholas-fedor/watchtower/blob/main/internal/api/testdata/http-api-openapi.golden){target="_blank" rel="noopener noreferrer"}.

## Using the Swagger UI

### Starting the Server

Enable the endpoint and start Watchtower:

=== "Without TLS"

    === "Docker Compose"

        ```yaml
        services:
            watchtower:
                image: nickfedor/watchtower:latest
                volumes:
                    - /var/run/docker.sock:/var/run/docker.sock
                environment:
                    - WATCHTOWER_HTTP_API_ENDPOINTS=swagger
                    - WATCHTOWER_HTTP_API_TOKEN=API_TOKEN
                ports:
                    - "8080:8080"
                restart: unless-stopped
        ```

    === "Docker CLI"

        ```bash
        docker run -d \
            --name watchtower \
            -v /var/run/docker.sock:/var/run/docker.sock \
            -e WATCHTOWER_HTTP_API_ENDPOINTS=swagger \
            -e WATCHTOWER_HTTP_API_TOKEN=API_TOKEN \
            -p 8080:8080 \
            --restart unless-stopped \
            nickfedor/watchtower
        ```

    Then open the Swagger UI in a web browser:

    ```url
    http://HOST:8080/swagger/index.html
    ```

    Replace the following:

    - *`API_TOKEN`*: the token that clients must send to the HTTP API
    - *`HOST`*: the host name or IP address of the Docker host

=== "With TLS"

    === "Docker Compose"

        ```yaml
        services:
            watchtower:
                image: nickfedor/watchtower:latest
                volumes:
                    - /var/run/docker.sock:/var/run/docker.sock
                    - /opt/watchtower/certs:/certs:ro
                environment:
                    - WATCHTOWER_HTTP_API_ENDPOINTS=swagger
                    - WATCHTOWER_HTTP_API_TOKEN=API_TOKEN
                    - WATCHTOWER_HTTP_API_TLS_CERT=/certs/watchtower.crt
                    - WATCHTOWER_HTTP_API_TLS_KEY=/certs/watchtower.key
                ports:
                    - "8080:8080"
                restart: unless-stopped
        ```

    === "Docker CLI"

        ```bash
        docker run -d \
            --name watchtower \
            -v /var/run/docker.sock:/var/run/docker.sock \
            -v /opt/watchtower/certs:/certs:ro \
            -e WATCHTOWER_HTTP_API_ENDPOINTS=swagger \
            -e WATCHTOWER_HTTP_API_TOKEN=API_TOKEN \
            -e WATCHTOWER_HTTP_API_TLS_CERT=/certs/watchtower.crt \
            -e WATCHTOWER_HTTP_API_TLS_KEY=/certs/watchtower.key \
            -p 8080:8080 \
            --restart unless-stopped \
            nickfedor/watchtower
        ```

    Then open the Swagger UI in a web browser:

    ```url
    https://HOST:8080/swagger/index.html
    ```

    Replace the following:

    - *`API_TOKEN`*: the token that clients must send to the HTTP API
    - *`HOST`*: the host name of the Docker host, as named in the certificate

### Interacting with Authenticated Endpoints

### Try it out (call protected APIs from the UI)

1. Open `http://HOST:PORT/swagger/index.html` (or `https://` when TLS is enabled), where *`HOST`* and *`PORT`* are the address and port of the HTTP API.
2. Click **Authorize** at the top-right of Swagger UI.
3. Under **BearerAuth**, paste the HTTP API token **only** (do not type the word `Bearer`. Swagger UI adds it to the `Authorization` header).
4. For `/v1/events`, under **EventsToken**, paste the events token only (auth works in Try it out, but the stream itself will not — see below).
5. Click **Authorize**, then **Close**.
6. Use **Try it out** on an operation (except the events stream).

Authorization for Try it out is persisted across page reloads when using Swagger UI’s persist-authorization setting.

Programmatic clients should still use `Authorization: Bearer API_TOKEN` (or the events token header/query form); see [Authentication](../../configuration/authentication/index.md).

!!! Warning "Events SSE is not supported in Swagger UI"
    **Try it out** on [`/v1/events`](../events/index.md) will authenticate, then hang on a permanent **Loading** spinner. That is a Swagger UI limitation, not a Watchtower bug.

    Swagger UI uses the browser `fetch` API and waits for a finished HTTP body. An SSE response is an open stream of `text/event-stream` events with no single “complete” body, so the UI never finishes rendering.

    Use one of these instead:

    ```bash
    # curl (keep the connection open with -N)
    curl -N -H "Authorization: Bearer $WATCHTOWER_HTTP_API_EVENTS_TOKEN" \
      "http://localhost:8080/v1/events"
    ```

    ```javascript
    // Browser EventSource (query token; EventSource cannot set Authorization headers)
    const es = new EventSource(
      "http://localhost:8080/v1/events?access_token=" + encodeURIComponent(eventsToken)
    );
    es.onmessage = (e) => console.log(e.data);
    ```

    Full details: [Events](../events/index.md).

### Query parameters

Swagger UI exposes the query parameters documented in the spec, such as those of the [`/v1/update`](../update/index.md#parameters) endpoint.

### `Try it out`

Swagger UI's **Try it out** button issues a real HTTP request from your browser directly to the Watchtower server.
Because Swagger UI is served from the same origin, no CORS preflight is required when both are accessed from the same host and port (the default setup).
When the UI is served from a different origin, ensure the [`http-api-cors-origins`](../../../configuration/http-api/index.md#http_api_cors_origins) configuration option allows the browser origin.

JSON endpoints (`/v1/config`, `/v1/containers`, `/v1/check`, etc.) work well with Try it out.
The events SSE stream does not (see the warning above).

## Reverse Proxy and TLS Termination

The OpenAPI document doesn't list a server, so Swagger UI sends **Try it out** requests to the address that served the page.
When a reverse proxy (Traefik, Caddy, Nginx, etc.) handles TLS for Watchtower, those requests use the scheme and host of the proxy without further configuration.

Client IP detection and rate limiting still depend on [`http-api-trusted-proxies`](../../../configuration/http-api/index.md#http_api_trusted_proxies), as they do for the rest of the HTTP API.

## Troubleshooting

The `/swagger/*` endpoint and Swagger UI return standard HTTP status codes.

Common issues and their resolutions:

| HTTP Status | Cause                                                                 | Resolution                                                                                                                          |
|:-----------:|:----------------------------------------------------------------------|:------------------------------------------------------------------------------------------------------------------------------------|
|    `404`    | The endpoint may not be enabled                                       | Include `swagger` in [`http-api-endpoints`](../../../configuration/http-api/index.md#http_api_endpoints). |
|    `404`    | Requested a path outside `/swagger/*`, e.g. `/swagger` (no wildcard). | Navigate to `/swagger/index.html`.                                                                                                  |
|    `405`    | HTTP method other than `GET` used against `/swagger/*`.               | Use `GET` only. `POST`, `PUT`, and `DELETE` are not supported on this path.                                                         |

The server startup log confirms successful registration:

```text
2026/07/06 20:00:00 [INFO]  HTTP API listening on :8080
```

## References

- [OpenAPI Specification 3.1.1](https://spec.openapis.org/){target="_blank" rel="noopener noreferrer"}, the normative specification that defines the structure of OAS documents
- [Swagger UI — official tooling](https://swagger.io/tools/swagger-ui/){target="_blank" rel="noopener noreferrer"} — the open-source UI that renders the interactive documentation
- [`gofiber/contrib/v3/swaggo`](https://docs.gofiber.io/contrib/v3_swaggo_v1.x.x/swaggo/){target="_blank" rel="noopener noreferrer"}, the Fiber v3 integration middleware that serves the UI
- [Huma](https://huma.rocks/){target="_blank" rel="noopener noreferrer"}, the Go framework that generates the OpenAPI document from the handlers' types
