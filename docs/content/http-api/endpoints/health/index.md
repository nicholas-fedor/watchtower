---
title: Health
weight: 6
---
Watchtower has three endpoints for health probes. To turn them on, include `health` in the [`http-api-endpoints`](../../../configuration/http-api/#http-api-endpoints) configuration option. They answer in plain text and don't need a token.

| Endpoint | Status code 200 means |
|----------|-----------------------|
| `GET /livez` | The server is running |
| `GET /startupz` | The server has started |
| `GET /readyz` | Watchtower has a connection to Docker. Returns 503 otherwise |
