---
title: Stop Signals
weight: 16
---
Watchtower stops a container with the stop signal that the container or its image sets, or with `SIGTERM` when neither does. The `com.centurylinklabs.watchtower.stop-signal` label overrides that signal. Set it in the image's Dockerfile:

```docker
LABEL com.centurylinklabs.watchtower.stop-signal="SIGHUP"
```

Or for one container:

```bash
docker run -d --label=com.centurylinklabs.watchtower.stop-signal=SIGHUP someimage
```
