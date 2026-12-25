---
title: Logging and Output
weight: 11
---
## Debug

Logs debug messages, like a [maximum log level](#maximum-log-level) of `debug`.

```text
            Argument: --debug, -d
Environment Variable: WATCHTOWER_DEBUG
                Type: Boolean
             Default: false
```

The argument takes no value, so `--debug true` is invalid.

## Trace

Logs trace messages, like a [maximum log level](#maximum-log-level) of `trace`.

```text
            Argument: --trace
Environment Variable: WATCHTOWER_TRACE
                Type: Boolean
             Default: false
```

The argument takes no value, so `--trace true` is invalid.

{{< callout type="warning" >}}
Trace messages can contain credentials.

{{< /callout >}}

## Maximum log level

Sets the most detailed level of messages that Watchtower logs. The log goes to standard error, which `docker logs` shows.

```text
            Argument: --log-level
Environment Variable: WATCHTOWER_LOG_LEVEL
     Possible Values: panic, fatal, error, warn, info, debug, trace
             Default: info
```

## Logging format

Sets the format of the log.

```text
            Argument: --log-format, -l
Environment Variable: WATCHTOWER_LOG_FORMAT
     Possible Values: Auto, LogFmt, Pretty, JSON
             Default: Auto
```

In every format, Watchtower escapes control characters, Unicode format characters such as bidirectional overrides, and line separators. This keeps text from outside Watchtower, such as a registry's error message, from changing how a terminal shows the log.

{{< callout type="info" >}}
JSON escapes decode to the original characters. A log viewer that shows decoded JSON values has to guard against them itself.

{{< /callout >}}

## Disable ANSI colors

Turns off colors in the log.

```text
            Argument: --no-color
Environment Variable: NO_COLOR
                Type: Boolean
             Default: false
```

## Programmatic output (porcelain)

Prints the result of each update session to standard output in a machine-readable format.

```text
            Argument: --porcelain, -P
Environment Variable: WATCHTOWER_PORCELAIN
     Possible Values: v1, json
             Default: None
```

- `v1` prints one container per line with the `porcelain.v1.summary-no-log` template. For the report of a session without containers, it prints `no containers matched filter`.
- `json` prints a JSON document with the `porcelain.json` template.

Watchtower prints the result when it sends the session's notification report. The [notifications level](../../notifications/general-settings/#level) and [split notifications](../../notifications/general-settings/#split-by-container) decide which sessions send one. The `v1` and `json` templates don't print anything for a notification [without a report](../../notifications/templates/#report-templates), such as the error of a session that fails before it has a result.

The option adds the notification URL `logger://` and turns on the [`notification-report`](../notifications/#notification-report) and [`notification-log-stdout`](../notifications/#notification-log-stdout) configuration options. It keeps the values that you set yourself for these two options. A template that you set with [`notification-template`](../notifications/#notification-template) or [`notification-template-file`](../notifications/#notification-template-file) replaces the one of `v1` or `json`.

A JSON document looks like this:

```json
{
  "containers": [
    {
      "name": "nginx",
      "image": "nginx:latest",
      "image_id": "abc123",
      "latest_image_id": "def456",
      "state": "Updated",
      "update_available": true
    }
  ]
}
```

Every container has these fields:

| Field              | Meaning                                                                         |
|--------------------|---------------------------------------------------------------------------------|
| `name`             | Container name                                                                  |
| `image`            | Image name with tag                                                             |
| `image_id`         | Current short image ID                                                          |
| `latest_image_id`  | Latest short image ID                                                           |
| `state`            | Container state (`Updated`, `Fresh`, `Failed`, `Skipped`, `Restarted`, `Stale`) |
| `update_available` | Whether the latest image differs from the current one                           |

A container also has an `error` field when there is an error message for it, and the [Git and OCI report fields](../../notifications/templates/#git-and-oci-report-fields) that apply to it.
