---
title: Templates
weight: 3
---
A notification's text comes from a [Go template](https://pkg.go.dev/text/template). These configuration options control it:

- [`notification-template`](../../configuration/notifications/#notification-template) sets a template or selects a built-in one.
- [`notification-template-file`](../../configuration/notifications/#notification-template-file) reads the template from a file and takes precedence.
- [`notification-report`](../../configuration/notifications/#notification-report) chooses the data that the template gets. When it's off, the template gets log entries and is a [simple template](#simple-templates). When it's on, the template gets the result of an update session and is a [report template](#report-templates).

Watchtower has these built-in templates:

| Name | Output |
|------|--------|
| `default-legacy` | The default simple template |
| `default` | The default report template |
| `json.v1` | The [JSON report](#json-report) |
| `porcelain.v1.summary-no-log` and `porcelain.json` | [Porcelain output](../../configuration/logging-and-output/#programmatic-output-porcelain) |

Try out a template with the [Template Preview Tool](../template-preview/). To keep a longer one in a file, mount the file into Watchtower:

```yaml
services:
    watchtower:
        image: nickfedor/watchtower:latest
        environment:
            WATCHTOWER_NOTIFICATION_TEMPLATE_FILE: "/custom-template.txt"
        volumes:
            - /var/run/docker.sock:/var/run/docker.sock
            - TEMPLATE_FILE:/custom-template.txt
```

Replace *`TEMPLATE_FILE`* with the path of the template file on the Docker host, such as `./custom-template.txt`.

Besides Go's own functions, a template can use `ToUpper`, `ToLower`, `ToJSON`, `ToPorcelainJSON`, `Title`, `RFC1123`, `HasKey`, and `FormatDiskSpace`.

## Simple templates

A simple template gets the list of log entries. Each entry has `Message`, `Data` (a map of the log fields), `Level`, and `Time`. This example rewrites one message and prints the others as they are:

```text
{{- range $i, $e := . -}}
{{- if $i}}{{- println -}}{{- end -}}
{{- if eq $e.Message "Found new image" -}}
    Found new image: {{$e.Data.image}} ({{$e.Data.new_id}})
{{- else -}}
    {{$e.Message}}
{{- end -}}
{{- end -}}
```

```text
Found new image: repo/image:latest (abcdef123456)
```

The source of the [built-in templates](https://github.com/nicholas-fedor/watchtower/blob/main/internal/observability/notify/format/common_templates.go) shows the messages that `default-legacy` rewrites and the fields it reads.

## Report templates

A report template gets the session report as `.Report` and the log entries as `.Entries`. This example prints a summary of the containers and then the logs:

```text {filename="Example Report Template"}
{{- if .Report -}}
  {{- with .Report -}}
    {{len .Scanned}} Scanned, {{len .Updated}} Updated, {{len .Restarted}} Restarted, {{len .Failed}} Failed
    {{- if ( or .Updated .Restarted .Failed .Skipped ) -}}
      {{- range .Updated}}
- {{.Name}} ({{.ImageName}}): {{.CurrentImageID.ShortID}} updated to {{.LatestImageID.ShortID}}{{with .GitRef}} ref {{.}}{{end}}{{with .Changelog}} {{.}}{{end}}
      {{- end -}}
      {{- range .Fresh}}
- {{.Name}} ({{.ImageName}}): {{.State}}
      {{- end -}}
      {{- range .Restarted}}
- {{.Name}} ({{.ImageName}}): {{.State}}
      {{- end -}}
      {{- range .Skipped}}
- {{.Name}} ({{.ImageName}}): {{.State}}: {{.Error}}
      {{- end -}}
      {{- range .Failed}}
- {{.Name}} ({{.ImageName}}): {{.State}}: {{.Error}}
      {{- end -}}
    {{- end -}}
  {{- end -}}
{{- end -}}
{{- if .Entries -}}
  {{- if .Report }}

{{ end -}}
Logs:
  {{- range .Entries }}
{{ .Time.Format "2006-01-02T15:04:05Z07:00" }} [{{ .Level }}] {{ .Message }}
  {{- end -}}
{{- end -}}
```

Example output for a session with one updated container, one restarted container, and one error log:

```text
5 Scanned, 1 Updated, 1 Restarted, 0 Failed
- container (repo/image:latest): abcdef123456 updated to 34567890abcd
- restarted-container (repo/image:latest): Restarted

Logs:
2025-08-20T06:00:13-07:00 [error] Operation failed. Try again later.
```

- `.Report` is nil when a notification has no report, such as the messages of a check request. A template has to print `.Entries` to show such a notification.
- With the [`notification-split-by-container`](../general-settings/#split-by-container) configuration option, `.Report.Focus` is the container that the notification is about. It's nil in the report of a whole session. Check `.Report` first, since the template fails when it's nil.
- The `default` template lists the containers by status and leaves out the logs. For a notification without a report, it prints the log messages instead. In a report, it shows a container with a newer image that Watchtower didn't apply, such as a monitor-only one, as `Stale`.

To skip the report of a session in which no container needs a notification, set the [`notification-report-skip-unchanged`](../../configuration/notifications/#notification-report-skip-unchanged) configuration option.

### JSON report

The built-in `json.v1` template renders the report as a JSON document for integrations. To use it, turn on the [`notification-report`](../../configuration/notifications/#notification-report) configuration option and set the template to `json.v1`:

```yaml
environment:
    WATCHTOWER_NOTIFICATION_REPORT: "true"
    WATCHTOWER_NOTIFICATION_URL: NOTIFICATION_URL
    WATCHTOWER_NOTIFICATION_TEMPLATE: json.v1
```

Replace *`NOTIFICATION_URL`* with the URL of your [notification service](../../configuration/notifications/#notification-url).

Example document for a session that updated one container:

```json
{
  "entries": [
    {
      "data": {
        "container": "app",
        "image": "ghcr.io/org/app:latest",
        "new_id": "66a6306db78b"
      },
      "level": "info",
      "message": "Found new image",
      "time": "2026-12-03T01:04:15Z"
    }
  ],
  "host": "myhost",
  "report": {
    "failed": [],
    "fresh": [],
    "restarted": [],
    "scanned": [
      {
        "currentImageId": "73aaf090f3d8",
        "id": "c79110000000",
        "imageName": "ghcr.io/org/app:latest",
        "latestImageId": "66a6306db78b",
        "name": "app",
        "state": "Updated"
      }
    ],
    "skipped": [],
    "stale": [],
    "updated": [
      {
        "currentImageId": "73aaf090f3d8",
        "id": "c79110000000",
        "imageName": "ghcr.io/org/app:latest",
        "latestImageId": "66a6306db78b",
        "name": "app",
        "state": "Updated"
      }
    ]
  },
  "title": "Watchtower updates on myhost"
}
```

| Key       | Value                                                                                           |
|-----------|-------------------------------------------------------------------------------------------------|
| `title`   | The notification title                                                                          |
| `host`    | The host name in the title                                                                      |
| `entries` | The log entries, each with `level`, `message`, `data`, and `time`. `time` is in RFC 3339 format. |
| `report`  | The session report, or `null` for a notification without one, such as the startup message       |

The report has one list for each container status, and each list is present even when empty:

| List        | Containers                                                              |
|-------------|-------------------------------------------------------------------------|
| `scanned`   | Checked for a newer image or Git commit and not skipped                 |
| `updated`   | Brought to a newer image or Git commit                                  |
| `restarted` | Recreated after an update of a container they depend on                 |
| `failed`    | Their update failed                                                     |
| `skipped`   | Skipped, with the reason in `error`                                     |
| `stale`     | A newer image that wasn't applied, such as on a monitor-only container  |
| `fresh`     | Already on the newest image                                             |

In a session's report, each container in `scanned` is also listed under its status. An updated, failed, skipped, or stale container keeps its status when Watchtower also recreates it because of a container it depends on. A container that Watchtower restarts without checking its image, such as one that follows another [schedule](../../advanced-features/container-schedules/#scheduled-runs), is in `restarted` but not in `scanned`.

With the [`notification-split-by-container`](../general-settings/#split-by-container) configuration option, the `updated` and `restarted` lists can contain no container except the one that the notification is about. When that container has any other status, both lists are empty. The other lists, such as `skipped`, cover the whole session.

A split notification can come without log entries. To find out which container it's about, use a template that adds `.Report.Focus` to the document:

```text
{
  "focus": {{ with and .Report .Report.Focus }}{{ ToJSON .Name }}{{ else }}null{{ end }},
  "document": {{ ToJSON . }}
}
```

`focus` is the name of the container, or `null` in a notification about a whole session or without a report. The keys of `json.v1` are one level deeper, such as `document.report`.

Every container has these keys:

| Key              | Value                                                              |
|------------------|--------------------------------------------------------------------|
| `id`             | The short container ID                                             |
| `name`           | The container name                                                 |
| `imageName`      | The image name with its tag                                        |
| `currentImageId` | The short ID of the image the container ran at the session's start |
| `latestImageId`  | The short ID of the newest image found                             |
| `state`          | `Updated`, `Restarted`, `Failed`, `Skipped`, `Stale`, or `Fresh`    |
| `error`          | The failure or skip reason. Absent when there is none.             |

A container also has the [Git and OCI report fields](#git-and-oci-report-fields) and the [rate limit fields](#rate-limit-fields) that apply to it.

New releases can add keys to `json.v1` but never remove or rename one, so ignore the keys that you don't know.

{{< callout type="info" >}}
Shoutrrr's [generic service](https://shoutrrr.nickfedor.com/latest/services/specialized/generic/) sends the document as the request body. With its `template=json` setting, it sends a JSON object with the document as a string under `message`.

{{< /callout >}}

## Git and OCI report fields

Report templates can use these fields on each container, even when Git monitoring is off.

| Field                   | Meaning                                                                                                                                                          |
|-------------------------|------------------------------------------------------------------------------------------------------------------------------------------------------------------|
| `.GitRepo`              | `com.centurylinklabs.watchtower.git-repo`, else [`git-image`](../../configuration/git-monitoring/#git-image) mapping, else OCI `org.opencontainers.image.source` |
| `.GitRef`               | `com.centurylinklabs.watchtower.git-ref` (or `com.centurylinklabs.watchtower.git-branch`), else mapping ref. Empty when the container isn't Git-associated.      |
| `.Changelog`            | `com.centurylinklabs.watchtower.changelog-url`, else a derived releases URL, else OCI `url` / `documentation`                                                    |
| `.Source`               | OCI `org.opencontainers.image.source`                                                                                                                            |
| `.ImageURL`             | OCI `org.opencontainers.image.url`                                                                                                                               |
| `.Documentation`        | OCI `org.opencontainers.image.documentation`                                                                                                                     |
| `.CurrentImageVersion`  | OCI `org.opencontainers.image.version` of the running image                                                                                                      |
| `.LatestImageVersion`   | OCI `org.opencontainers.image.version` of the new image                                                                                                          |
| `.CurrentImageRevision` | OCI `org.opencontainers.image.revision` of the running image                                                                                                     |
| `.LatestImageRevision`  | OCI `org.opencontainers.image.revision` of the new image                                                                                                         |

When Watchtower updates a container without a rebuild from Git, it reads the annotations of the new image. In every other case, such as for a monitor-only container, the `Latest*` fields are empty.
`.Source`, `.ImageURL`, and `.Documentation` come from the running image unless Watchtower read them from the new one. For `.Changelog`, see [Changelog resolution](#changelog-resolution).

This template prints both versions and the changelog:

```text
{{- with .Report -}}
  {{- range $i, $c := .Updated -}}
    {{- if $i }}
{{ end -}}
    {{ $c.Name }}: {{ $c.CurrentImageVersion }} → {{ $c.LatestImageVersion }}
    {{- with $c.Changelog }}
{{ . }}
    {{- end -}}
  {{- end -}}
{{- end -}}
```

```text
app: 1.2.2 → 1.2.3
https://github.com/org/app/releases/tag/v1.2.3
```

The [JSON report](#json-report) has the same values under `gitRepo`, `gitRef`, `changelog`, `ociSource`, `imageUrl`, `documentation`, `currentImageVersion`, `latestImageVersion`, `currentImageRevision`, and `latestImageRevision`.
Porcelain JSON and `/v1/check` use `git_repo`, `git_ref`, `changelog`, `oci_source`, `image_url`, `documentation`, `current_image_version`, `latest_image_version`, `current_revision`, and `latest_revision`.

### Changelog resolution

Watchtower uses the first of these as the changelog link:

1. The container's `com.centurylinklabs.watchtower.changelog-url` label.
2. The releases page of the exact version. See [Versioned release links](#versioned-release-links).
3. The project's list of releases on `github.com`, `gitlab.com`, `codeberg.org`, or the server in the `com.centurylinklabs.watchtower.git-host` label.
4. The image's `org.opencontainers.image.url` annotation.
5. The image's `org.opencontainers.image.documentation` annotation.

The label can contain `{major}`, `{minor}`, `{patch}`, `{tag}`, and `{commit}`. Watchtower fills them in when it knows the new version and otherwise leaves them as they are:

- For an image from a registry, it needs the [`enable-changelog`](#versioned-release-links) configuration option or label and then fills in every placeholder except `{commit}`.
- For an image rebuilt from Git, it always fills in `{commit}`. It fills in the others when the container follows a release tag.

This example turns the option on for one container:

```yaml
labels:
    com.centurylinklabs.watchtower.enable-changelog: "true"
    com.centurylinklabs.watchtower.changelog-url: https://github.com/org/app/releases/tag/v{major}.{minor}.{patch}
```

### Versioned release links

By default, the changelog links to the project's list of releases, such as `https://github.com/org/app/releases`.
With the [`enable-changelog`](../../configuration/update-behavior/#changelog-links) configuration option, it links to the exact release, such as `https://github.com/org/app/releases/tag/v1.2.3`.

Watchtower has to find out how the project spells its release tag, which takes one or two extra registry requests for each updated container. It looks nothing up for these containers:

- A container rebuilt from Git. Its tag comes from the semver policy, so there is none when it follows a branch.
- An image with a digest pin or without an OCI version.
- An image whose repository is on an unknown host.

With the option on, the `default-legacy` template adds a line for each updated container that has a changelog link:

```text
Changelog: https://github.com/org/app/releases/tag/v1.2.3
```

### Log lines from a Git update

A simple template reads the values of a Git update from the log fields `container`, `image`, `repo`, `ref`, `commit`, `changelog`, `project`, `dir`, and `error`:

```text
{{- $sep := "" -}}
{{- range . -}}
  {{- if eq .Message "Built image from Git URL context" -}}
    {{- $sep }}{{ .Data.container }} {{ .Data.commit }} {{ .Data.changelog }}
    {{- $sep = "\n" -}}
  {{- end -}}
{{- end -}}
```

## Cooldown report fields

`.Report.Skipped` includes the containers that an [image cooldown](../../advanced-features/image-cooldown/) delays.
Report templates can read these fields on them. On every other container, the text fields are empty and the time is the zero time.

| Field                 | Meaning                                                                                       |
|-----------------------|-----------------------------------------------------------------------------------------------|
| `.CooldownDelay`      | The configured cooldown, such as `1 day`                                                      |
| `.CooldownAge`        | Age of the newer image, such as `18 hours`. Empty when its age is unavailable.                |
| `.CooldownRemaining`  | Time until the image is old enough, such as `6 hours`. Empty when its age is unavailable.     |
| `.CooldownEligibleAt` | Time the image is old enough, as a Go `time.Time`. The zero time when its age is unavailable. |

```text
{{- with .Report -}}
  {{- $sep := "" -}}
  {{- range .Skipped -}}
    {{- if .CooldownDelay -}}
      {{- $sep }}{{ .Name }}: cooldown {{ .CooldownDelay }}
      {{- with .CooldownRemaining }}, eligible in {{ . }}{{ end -}}
      {{- $sep = "\n" -}}
    {{- end -}}
  {{- end -}}
{{- end -}}
```

```text
app: cooldown 1 day, eligible in 6 hours
```

A template's `if` counts the zero time as set and would print a date in year 1, so check `IsZero` before you print `.CooldownEligibleAt`:

```text
{{ if not .CooldownEligibleAt.IsZero }}{{ .CooldownEligibleAt.Format "2006-01-02 15:04" }}{{ end }}
```

## Rate limit fields

When a registry [throttles a request](../../advanced-features/image-cooldown/#throttled-requests) until Watchtower gives up, the container is in `.Report.Failed`. Its `.Error` ends with the number of attempts and their duration, such as `gave up after 16 attempts in 2m41s`, unless Watchtower tried once.
Report templates can also read them as fields. On every other container, both are zero.

| Field                | Meaning                                                                                             |
|----------------------|-----------------------------------------------------------------------------------------------------|
| `.RateLimitAttempts` | Number of times Watchtower tried the request, such as `16`                                          |
| `.RateLimitElapsed`  | Time from the first to the last throttled attempt, such as `2m41s`. Zero if Watchtower tried once.  |

```text
{{- with .Report -}}
  {{- $sep := "" -}}
  {{- range .Failed -}}
    {{- if .RateLimitAttempts -}}
      {{- $sep }}{{ .Name }}: throttled (attempts: {{ .RateLimitAttempts }}
      {{- with .RateLimitElapsed }}, time: {{ . }}{{ end }})
      {{- $sep = "\n" -}}
    {{- end -}}
  {{- end -}}
{{- end -}}
```

```text
app: throttled (attempts: 16, time: 2m41s)
```

The [JSON report](#json-report) has the same values under `rateLimitAttempts` and `rateLimitElapsed`. Porcelain JSON uses `rate_limit_attempts` and `rate_limit_elapsed`. A key is absent when its value is zero.

In a simple template, the entry with the message `Registry rate limit retries exhausted. Container failed for this cycle` has them as `.Data.attempts` and `.Data.elapsed`.

## Text from outside Watchtower

Some text in a notification comes from outside Watchtower, such as lifecycle hook output, image annotations, and error messages from registries. Before a template runs, Watchtower cleans this text:

- It removes terminal escape sequences, control characters other than tabs, and invisible Unicode format characters.
- It joins the lines with ` | `, so that no value can start a line that reads like a Watchtower message.
- It shortens text over 1,024 characters by cutting out the middle. A message with a long list of entries can still exceed the limit of a notification service.

{{< callout type="info" >}}
**Markup, mentions, and look-alike characters**

Watchtower doesn't escape the text for each notification service, so a service may act on markup or mentions in it:

- Discord renders Markdown and pings the mentions that the URL's `mentions` key lists. Listing `@everyone` or `@here` lets both ping.
- A Discord URL with the `/raw` path ignores the `mentions` key. Discord then pings every mention unless the template's JSON payload has `allowed_mentions`.
- Email sent with Shoutrrr's `usehtml` option and Telegram's HTML and Markdown parse modes format the text.

Characters that look alike, such as a Cyrillic `а` in place of a Latin `a`, stay as written.

{{< /callout >}}
