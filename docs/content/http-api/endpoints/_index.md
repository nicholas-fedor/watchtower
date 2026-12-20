---
title: Endpoints
description: HTTP API endpoint reference.
weight: 3
type: docs
---

<p class="wt-section-lead">HTTP API endpoint reference.</p>

{{< cards >}}
  {{< card link="check/" title="Check" icon="search" subtitle="POST /v1/check" >}}
  {{< card link="config/" title="Config" icon="cog" subtitle="GET /v1/config" >}}
  {{< card link="container-details/" title="Container Details" icon="information-circle" subtitle="GET /v1/containers/details" >}}
  {{< card link="containers/" title="Containers" icon="collection" subtitle="GET /v1/containers" >}}
  {{< card link="events/" title="Events" icon="lightning-bolt" subtitle="GET /v1/events" >}}
  {{< card link="health/" title="Health" icon="heart" subtitle="/livez, /readyz, /startupz" >}}
  {{< card link="history/" title="History" icon="clock" subtitle="GET /v1/history" >}}
  {{< card link="images/" title="Images" icon="photograph" subtitle="GET /v1/images" >}}
  {{< card link="metrics/" title="Metrics" icon="chart-bar" subtitle="Prometheus metrics" >}}
  {{< card link="status/" title="Status" icon="status-online" subtitle="GET /v1/status" >}}
  {{< card link="swagger/" title="Swagger UI" icon="code" subtitle="OpenAPI / Swagger" >}}
  {{< card link="update/" title="Update" icon="refresh" subtitle="POST /v1/update" >}}
{{< /cards >}}
