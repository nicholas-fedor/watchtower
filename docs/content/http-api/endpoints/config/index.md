---
title: Config
weight: 2
---
The `/v1/config` endpoint returns Watchtower's configuration. It never includes tokens, passwords, SSH key paths, or notification URLs.
To turn it on, include `config` in the [`http-api-endpoints`](../../../configuration/http-api/#http-api-endpoints) configuration option.

## Response format

```json
{
    "config": {
        "monitor_only": false,
        "cleanup": true,
        "no_pull": false,
        "no_restart": false,
        "rolling_restart": false,
        "include_stopped": false,
        "include_restarting": false,
        "lifecycle_hooks": false,
        "label_enable": false,
        "filter_desc": "",
        "scope": "",
        "git_enable": false
    },
    "timestamp": "2025-01-20T11:30:45Z",
    "api_version": "v1"
}
```

| Field                | Type      | Description                                      |
|----------------------|-----------|--------------------------------------------------|
| `monitor_only`       | `boolean` | Whether Watchtower is in monitor-only mode       |
| `cleanup`            | `boolean` | Whether the cleanup option is on                 |
| `no_pull`            | `boolean` | Whether Watchtower skips image pulls             |
| `no_restart`         | `boolean` | Whether updated containers stay stopped          |
| `rolling_restart`    | `boolean` | Whether Watchtower updates containers one by one |
| `include_stopped`    | `boolean` | Whether Watchtower includes stopped containers   |
| `include_restarting` | `boolean` | Whether it includes restarting containers        |
| `lifecycle_hooks`    | `boolean` | Whether lifecycle hooks are on                   |
| `label_enable`       | `boolean` | Whether label-based enabling is active           |
| `filter_desc`        | `string`  | Human-readable description of the applied filter |
| `scope`              | `string`  | Monitoring scope                                 |
| `git_enable`         | `boolean` | Process-wide Git watcher default                 |
