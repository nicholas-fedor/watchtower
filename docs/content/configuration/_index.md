---
title: Configuration
description: Reference for Watchtower configuration options and behavior.
weight: 3
type: docs
cascade:
  type: docs
---

<p class="wt-section-lead">Reference for Watchtower configuration options and behavior.</p>

{{< cards >}}
  {{< card link="introduction/" title="Introduction" icon="book-open" subtitle="How configuration is applied" >}}
  {{< card link="docker-connection/" title="Docker Connection" icon="server" subtitle="Connect to the Docker engine" >}}
  {{< card link="container-selection/" title="Container Selection" icon="collection" subtitle="Filter monitored containers" >}}
  {{< card link="scheduling/" title="Scheduling" icon="clock" subtitle="Intervals, cron, and run-once" >}}
  {{< card link="registry-and-authentication/" title="Registry & Authentication" icon="lock-closed" subtitle="Private registries and credentials" >}}
  {{< card link="git-monitoring/" title="Git Monitoring" icon="code" subtitle="Git watcher options and credentials" >}}
  {{< card link="image-cooldown/" title="Image Cooldown" icon="pause" subtitle="Set the minimum age of new images" >}}
  {{< card link="image-signatures/" title="Image Signatures" icon="badge-check" subtitle="Signature policy options" >}}
  {{< card link="update-behavior/" title="Update Behavior" icon="cog" subtitle="How containers are replaced" >}}
  {{< card link="lifecycle-hooks/" title="Lifecycle Hooks" icon="code" subtitle="Pre/post update commands" >}}
  {{< card link="logging-and-output/" title="Logging and Output" icon="document-text" subtitle="Log levels and formats" >}}
  {{< card link="notifications/" title="Notifications" icon="bell" subtitle="Notification-related options" >}}
  {{< card link="http-api/" title="HTTP API" icon="globe-alt" subtitle="Enable and configure the API" >}}
{{< /cards >}}
