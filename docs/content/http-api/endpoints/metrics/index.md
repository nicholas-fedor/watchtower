---
title: Metrics
weight: 9
---
## Overview

The `/v1/metrics` endpoint provides Prometheus-compatible metrics.

To use this feature, set an [API token](../../../configuration/http-api/#http-api-token), include `metrics` in [`http-api-endpoints`](../../../configuration/http-api/#http-api-endpoints), and map container port `8080`.

{{< callout type="info" >}}
Enable multiple endpoints in one allowlist (for example `metrics,update`) via [`http-api-endpoints`](../../../configuration/http-api/#http-api-endpoints).

{{< /callout >}}

{{< callout type="warning" >}}
Enabling the metrics API with port mappings will automatically disable Watchtower's self-update functionality to prevent port conflicts during container recreation.
See [Updating Watchtower](../../../getting-started/updating-watchtower/#port-configuration-limitation) for more details.

{{< /callout >}}

{{< callout type="info" >}}
The `/v1/metrics` endpoint only accepts `GET` requests.
Requests with other HTTP methods will receive a `405 Method Not Allowed` response.

{{< /callout >}}

## Available Metrics

| Name                                         | Type    | Description                                                                        |
|----------------------------------------------|---------|------------------------------------------------------------------------------------|
| `watchtower_containers_scanned`              | Gauge   | Number of containers scanned for changes during the last scan                      |
| `watchtower_containers_updated`              | Gauge   | Number of containers updated during the last scan                                  |
| `watchtower_containers_failed`               | Gauge   | Number of containers where update failed during the last scan                      |
| `watchtower_containers_restarted`            | Gauge   | Number of containers restarted due to linked dependencies during the last scan     |
| `watchtower_containers_skipped`              | Gauge   | Number of containers skipped during the last scan                                  |
| `watchtower_containers_stale`                | Gauge   | Number of containers with a newer image that were not updated during the last scan |
| `watchtower_containers_scanned_total`        | Counter | Number of containers scanned for changes since watchtower started                  |
| `watchtower_containers_updated_total`        | Counter | Number of containers updated since watchtower started                              |
| `watchtower_containers_failed_total`         | Counter | Number of containers where update failed since watchtower started                  |
| `watchtower_containers_skipped_total`        | Counter | Number of containers skipped since watchtower started                              |
| `watchtower_containers_restarted_total`      | Counter | Number of containers restarted due to linked dependencies since watchtower started |
| `watchtower_scans_total`                     | Counter | Number of scans since watchtower started                                           |
| `watchtower_scans_skipped_total`             | Counter | Number of skipped scans since watchtower started                                   |
| `watchtower_scans_failed_total`              | Counter | Number of scans that ended in an error since watchtower started                    |
| `watchtower_metrics_dropped_total`           | Counter | Number of scan results dropped because the metrics queue was full                  |
| `watchtower_docker_images_bytes`             | Gauge   | Docker image storage usage in bytes from the last disk-space check                 |
| `watchtower_docker_images_reclaimable_bytes` | Gauge   | Reclaimable Docker image storage in bytes from the last disk-space check           |
| `watchtower_disk_space_max_bytes`            | Gauge   | Configured Docker image-usage maximum in bytes (0 if unset)                        |
| `watchtower_disk_space_warn_bytes`           | Gauge   | Configured Docker image-usage warning threshold in bytes (0 if unset)              |

The metrics count containers without naming them.
The [`/v1/history`](../history/#containers) endpoint names the containers behind the updated, restarted, and failed counts of each scan.

A scan is skipped when a scheduled run starts while the previous one is still running, or when the update at startup finds another update already running.
A skipped scan does not change the scan total or the last-scan gauges.

On a [`monitor-only`](../../../configuration/update-behavior/#monitor-only) instance, `watchtower_containers_stale` is the number of updates available among the containers the last scan checked.
A container with a newer image whose update failed or was skipped counts as failed or skipped instead of stale.

The gauges describe the last scan alone, which can check a subset of the monitored containers.
[Container schedules](../../../configuration/scheduling/#container-schedules), [`update-on-container-start`](../../../configuration/scheduling/#update-on-container-start), and targeted [`/v1/update`](../update/#parameters) requests run such scans.
The next scan then replaces a failure in the gauges, while the `_total` counters keep it.
A scan of a subset counts the stale containers of that subset alone, which can lower `watchtower_containers_stale` while other containers still have a newer image.
A scan that ends in an error before it checks any container sets the last-scan gauges to 0, which leaves `watchtower_containers_stale` at 0 while containers can still have a newer image.

The four image-usage gauges are updated when [`disk-space-max`](../../../configuration/update-behavior/#disk-space-max) or [`disk-space-warn`](../../../configuration/update-behavior/#disk-space-warn) are set.
See [Disk Usage Monitor](../../../advanced-features/disk-usage-monitor/#metrics).

## Example Prometheus `scrape_config`

```yaml
scrape_configs:
  - job_name: watchtower
    scrape_interval: 15s
    metrics_path: /v1/metrics
    bearer_token: API_TOKEN
    static_configs:
      - targets:
        - 'watchtower:8080'
```

Replace *`API_TOKEN`* with your HTTP API token.

## Demo

<!-- TODO: Use GitHub raw URL reference -->
The repository contains an example deployment with Prometheus and Grafana, available through `/examples/metrics/docker-compose.yml`.
This demo is preconfigured with a dashboard, which will look something like this:

![grafana metrics](/images/grafana-dashboard.png)
