---
title: Metrics
weight: 9
---
The `/v1/metrics` endpoint provides metrics for Prometheus.
To turn it on, include `metrics` in the [`http-api-endpoints`](../../../configuration/http-api/#http-api-endpoints) configuration option.

```yaml {filename="prometheus.yml"}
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

The repository has an [example deployment](https://github.com/nicholas-fedor/watchtower/tree/main/examples/metrics) with Prometheus and a Grafana dashboard:

![Grafana dashboard with Watchtower's metrics](/images/grafana-dashboard.png)

## Available metrics

| Name                                         | Type    | Description                                                                        |
|----------------------------------------------|---------|------------------------------------------------------------------------------------|
| `watchtower_containers_scanned`              | Gauge   | Number of containers scanned for changes during the last scan                      |
| `watchtower_containers_updated`              | Gauge   | Number of containers updated during the last scan                                  |
| `watchtower_containers_failed`               | Gauge   | Number of containers where update failed during the last scan                      |
| `watchtower_containers_restarted`            | Gauge   | Number of containers restarted due to linked dependencies during the last scan     |
| `watchtower_containers_skipped`              | Gauge   | Number of containers skipped during the last scan                                  |
| `watchtower_containers_stale`                | Gauge   | Number of containers with a newer image that weren't updated during the last scan |
| `watchtower_containers_scanned_total`        | Counter | Number of containers scanned for changes since Watchtower started                  |
| `watchtower_containers_updated_total`        | Counter | Number of containers updated since Watchtower started                              |
| `watchtower_containers_failed_total`         | Counter | Number of containers where update failed since Watchtower started                  |
| `watchtower_containers_skipped_total`        | Counter | Number of containers skipped since Watchtower started                              |
| `watchtower_containers_restarted_total`      | Counter | Number of containers restarted due to linked dependencies since Watchtower started |
| `watchtower_scans_total`                     | Counter | Number of scans since Watchtower started                                           |
| `watchtower_scans_skipped_total`             | Counter | Number of skipped scans since Watchtower started                                   |
| `watchtower_scans_failed_total`              | Counter | Number of scans that ended in an error since Watchtower started                    |
| `watchtower_metrics_dropped_total`           | Counter | Number of scan results dropped because the metrics queue was full                  |
| `watchtower_docker_images_bytes`             | Gauge   | Docker image storage usage in bytes from the last disk-space check                 |
| `watchtower_docker_images_reclaimable_bytes` | Gauge   | Reclaimable Docker image storage in bytes from the last disk-space check           |
| `watchtower_disk_space_max_bytes`            | Gauge   | Configured `disk-space-max` in bytes (0 if unset)                                  |
| `watchtower_disk_space_warn_bytes`           | Gauge   | Configured Docker image-usage warning threshold in bytes (0 if unset)              |

- The metrics count containers without naming them. The [`/v1/history`](../history/#containers) endpoint names the updated, restarted, and failed ones.
- Watchtower skips a scan that comes due while another one is still running.
- The stale count leaves out containers with a newer image that already count as failed or skipped.
- The image-usage metrics need the [`disk-space-max`](../../../configuration/update-behavior/#disk-space-max) or [`disk-space-warn`](../../../configuration/update-behavior/#disk-space-warn) configuration option. Runtimes other than Docker can overstate the reclaimable storage when images share layers.

{{< callout type="info" >}}
**The container gauges describe the last scan**

A scan from a [container schedule](../../../configuration/scheduling/#container-schedules), a [container start](../../../configuration/scheduling/#update-on-container-start), or a targeted [`/v1/update`](../update/#parameters) request covers part of the containers, and the `watchtower_containers_*` gauges then leave out the rest. A scan that fails before it checks any container sets them to 0.

Use the `_total` counters to catch failures between two scrapes. They miss a scan when Watchtower drops its result, which `watchtower_metrics_dropped_total` counts.

{{< /callout >}}
