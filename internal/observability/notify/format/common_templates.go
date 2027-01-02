package format

// commonTemplates defines a map of predefined notification templates for different output formats.
// Each template is a Go template string that formats container update information.
// Templates can access either .Report (summary data with container lists) or .Entries (individual event logs).
// Container states include: Updated (successfully updated), Failed (update failed), Fresh (no update needed), Skipped (skipped for various reasons).
var commonTemplates = map[string]string{
	// "default-legacy" template formats individual event entries in a legacy log style.
	// It iterates over .Entries, checking each entry's Message to format specific container lifecycle events.
	// Handles messages: "Found new image" (new image available), "Stopping container" (stopping old container),
	// "Started new container" (new container started), "Stopping linked container" (stopping linked container),
	// "Removing image" (image cleanup completed),
	// "Failed to list containers for image usage check, skipping removal" (image cleanup skipped),
	// "Image is within cooldown period - not eligible for update" (image too new for update), "Image age exceeds cooldown - eligible for update" (image old enough),
	// "Image creation time unavailable - update check unavailable" (image age could not be determined from registry),
	// "Docker image usage exceeds configured maximum" (session blocked by image-usage budget),
	// "Docker image usage exceeds configured warning threshold" (image-usage budget warning),
	// "Failed to query Docker image disk usage" (image-usage query failed),
	// "Docker image usage budget enabled" (startup budget configuration),
	// "Registry rate limit retries exhausted. Container failed for this cycle" (update failed on a registry rate limit),
	// "Could not update container" (update failed after its check),
	// "Could not reconnect container to a recreated container"
	// (Watchtower could not recreate a container that shares a recreated container's network or links to it),
	// "Could not inspect a container Compose created. Updates of the containers it needs wait for the next session"
	// (a container from a Compose apply could not be checked for a shared network),
	// "Restored container name after an interrupted update" and
	// "Could not restore container name after an interrupted update"
	// (a container an interrupted update left renamed took its name back, or could not),
	// "Could not start container after an interrupted update"
	// (a container an interrupted update stopped could not start and keeps its temporary name),
	// "Ignoring depends-on entry that names no container" (depends-on label entry matched nothing),
	// "Skipping container update (self-dependency)" (container depends on itself),
	// "Skipping container update (circular dependency)" (container is in a dependency cycle),
	// "Skipping container update (a container that depends on it is not recreated)"
	// (container held for a dependent that is not recreated),
	// "Skipping container update (a container that depends on another replica of its service is not recreated)"
	// (container held with another replica of its Compose service),
	// "Skipping container update (a container that it needs is not running)"
	// (container held because it couldn't start again),
	// "Could not identify Watchtower's own container. Self-updates are disabled and old instances will not be removed"
	// (self-updates disabled at startup),
	// "Could not inspect Watchtower's own container. Self-updates are disabled"
	// (own container found but not inspected at startup),
	// "Could not inspect Watchtower's own container to read its scope label. Exiting rather than running without a scope"
	// (startup ended because the scope label could not be read),
	// "Could not inspect Watchtower's own container after restoring its name. Exiting so that it can start again"
	// (startup ended because the container could not be inspected after an interrupted self-update),
	// "Could not disable Watchtower's restart policy. The runtime may start it again"
	// (an exit could not keep the runtime from starting Watchtower again),
	// "Failed to build run configuration", "Rolling restart compatibility validation failed",
	// "API setup failed" and "Could not schedule updates" (Watchtower exited on the error),
	// "Recovered orphaned Watchtower container" (an old instance started the replacement a self-update left created),
	// "Could not start orphaned Watchtower container" (an old instance could not start that replacement),
	// "Starting Watchtower ephemeral self-update" (an ephemeral self-update's orchestrator started),
	// "Failed to clean up ephemeral orchestrator after start failure" (an orchestrator that did not start is left behind),
	// "Update panicked" (an update session stopped on a panic),
	// "Update execution failed" (an update session ended in an error),
	// "Could not check container for updates" (a container's update check failed),
	// "Could not pull image" (the container engine could not pull a container's image),
	// "Image is not verified by the signature policy - not eligible for update"
	// (the image signature policy blocked a container's update),
	// "Image fails a signature policy rule in warn mode"
	// (a new image failed a rule that does not block the update),
	// "Could not update container. Its configuration cannot be recreated"
	// (a stale container's configuration failed the recreation check),
	// "Ignoring invalid schedule label"
	// (a schedule label was not a valid cron expression),
	// "Ignoring invalid notify label"
	// (a notify label was neither true nor false),
	// "Ignoring invalid notifications-level label"
	// (a notifications-level label was not a log level),
	// "Ignoring schedule label. The container-schedules option is off"
	// (a container has a schedule label while that option is off),
	// "Ignoring revive-stopped label. It has no effect without include-stopped"
	// (a container's revive-stopped label is on while updates leave the stopped container out),
	// "Invalid pre-check timeout value, using default", "Invalid post-check timeout value, using default",
	// "Invalid pre-update timeout value, using default" and
	// "Invalid post-update timeout value, using default"
	// (a lifecycle hook timeout label was not a whole number of 0 or more).
	// For unrecognized messages, displays the message with key=value data pairs if Data exists, otherwise just the message.
	// Expects .Entries []Entry where each Entry has Message string and Data map[string]interface{}.
	"default-legacy": `
{{- /* Iterate over entries, adding newline between them */ -}}
{{- range $i, $e := . -}}
{{- /* Add newline if not the first entry */ -}}
{{- if $i}}{{- println -}}{{- end -}}
{{- /* Extract message for conditional formatting */ -}}
{{- $msg := $e.Message -}}
{{- /* Format based on specific message types */ -}}
{{- if eq $msg "Found new image" -}}
    Found new image: {{index $e.Data "image"}} ({{with (index $e.Data "new_id")}}{{.}}{{else}}unknown{{end}})
{{- else if eq $msg "Stopping container" -}}
    Stopped stale container: {{index $e.Data "container"}} ({{with (index $e.Data "id")}}{{.}}{{else}}unknown{{end}})
{{- else if eq $msg "Started new container" -}}
    Started new container: {{index $e.Data "container"}} ({{with (index $e.Data "new_id")}}{{.}}{{else}}unknown{{end}})
{{- else if eq $msg "Stopping linked container" -}}
    Stopped linked container: {{index $e.Data "container"}} ({{with (index $e.Data "id")}}{{.}}{{else}}unknown{{end}})
{{- else if eq $msg "Removing image" -}}
    Cleaned up old image: {{with (index $e.Data "image_name")}}{{.}}{{else}}unknown{{end}} ({{with (index $e.Data "image_id")}}{{.}}{{else}}unknown{{end}})
{{- else if eq $msg "Failed to list containers for image usage check, skipping removal" -}}
    Skipped image cleanup: {{with (index $e.Data "image_name")}}{{.}}{{else}}unknown{{end}} ({{with (index $e.Data "image_id")}}{{.}}{{else}}unknown{{end}}){{with (index $e.Data "error")}}: {{.}}{{end}}
{{- else if eq $msg "Changelog" -}}
    Changelog: {{with (index $e.Data "changelog")}}{{.}}{{else}}unknown{{end}}
{{- else if eq $msg "Skipping Watchtower self-update in run-once mode" -}}
    Run once mode: Watchtower self-update skipped
	{{- else if eq $msg "Successfully removed all excess Watchtower containers" -}}
    Successfully removed {{index $e.Data "removed_instances"}} old Watchtower container{{if ne (index $e.Data "removed_instances") 1}}s{{end}}
{{- else if eq $msg "Image is within cooldown period - not eligible for update" -}}
    {{with (index $e.Data "image")}}{{.}}{{else}}unknown{{end}} created less than {{with (index $e.Data "cooldown")}}{{.}}{{else}}unknown{{end}} ago - eligible in {{with (index $e.Data "eligible_in")}}{{.}}{{else}}unknown{{end}} ({{with (index $e.Data "eligible_at")}}{{RFC1123 .}}{{else}}unknown{{end}})
{{- else if eq $msg "Image age exceeds cooldown - eligible for update" -}}
    {{with (index $e.Data "image")}}{{.}}{{else}}unknown{{end}} created more than {{with (index $e.Data "cooldown")}}{{.}}{{else}}unknown{{end}} ago - eligible for update
{{- else if eq $msg "Image creation time unavailable - update check unavailable" -}}
    {{with (index $e.Data "image")}}{{.}}{{else}}unknown{{end}} creation time unavailable (cooldown: {{with (index $e.Data "cooldown")}}{{.}}{{else}}unknown{{end}}) - update check unavailable
{{- else if eq $msg "Starting HTTP API server" -}}
    Starting HTTP API server at {{if (index $e.Data "tls")}}https{{else}}http{{end}}://{{index $e.Data "host"}}:{{index $e.Data "port"}}
{{- else if eq $msg "HTTP API server is enabled" -}}
    HTTP API server is available at {{if (index $e.Data "tls")}}https{{else}}http{{end}}://{{index $e.Data "host"}}:{{index $e.Data "port"}}
{{- else if eq $msg "Only checking containers in scope" -}}
    Only checking containers in scope: {{index $e.Data "scope"}}
{{- else if eq $msg "Docker image usage exceeds configured maximum" -}}
    Docker image usage exceeds configured maximum: {{if HasKey $e.Data "usage"}}{{FormatDiskSpace (index $e.Data "usage")}}{{else}}unknown{{end}} of {{if HasKey $e.Data "max"}}{{FormatDiskSpace (index $e.Data "max")}}{{else}}unknown{{end}} used ({{if HasKey $e.Data "reclaimable"}}{{FormatDiskSpace (index $e.Data "reclaimable")}}{{else}}unknown{{end}} reclaimable, {{if HasKey $e.Data "image_count"}}{{index $e.Data "image_count"}}{{else}}unknown{{end}} images)
{{- else if eq $msg "Docker image usage exceeds configured warning threshold" -}}
    Docker image usage exceeds configured warning threshold: {{if HasKey $e.Data "usage"}}{{FormatDiskSpace (index $e.Data "usage")}}{{else}}unknown{{end}} of {{if HasKey $e.Data "warn"}}{{FormatDiskSpace (index $e.Data "warn")}}{{else}}unknown{{end}} used ({{if HasKey $e.Data "reclaimable"}}{{FormatDiskSpace (index $e.Data "reclaimable")}}{{else}}unknown{{end}} reclaimable, {{if HasKey $e.Data "image_count"}}{{index $e.Data "image_count"}}{{else}}unknown{{end}} images)
{{- else if eq $msg "Failed to query Docker image disk usage" -}}
    Failed to query Docker image disk usage{{with (index $e.Data "error")}}: {{.}}{{end}}
{{- else if eq $msg "Docker image usage budget enabled" -}}
    Docker image usage budget enabled: maximum {{if HasKey $e.Data "disk_space_max"}}{{FormatDiskSpace (index $e.Data "disk_space_max")}}{{else}}0 B{{end}}, warning at {{if HasKey $e.Data "disk_space_warn"}}{{FormatDiskSpace (index $e.Data "disk_space_warn")}}{{else}}0 B{{end}}
{{- else if eq $msg "Found new Git revision" -}}
    Found new Git revision: {{with (index $e.Data "revision")}}{{.}}{{else}}unknown{{end}} ({{with (index $e.Data "short_commit")}}{{.}}{{else}}unknown{{end}})
{{- else if eq $msg "Built image from Git URL context" -}}
    Built image: {{with (index $e.Data "image")}}{{.}}{{else}}unknown{{end}} ({{with (index $e.Data "image_id")}}{{.}}{{else}}unknown{{end}})
{{- else if eq $msg "Built Compose project" -}}
    Built Compose project: {{with (index $e.Data "project")}}{{.}}{{else}}unknown{{end}} ({{with (index $e.Data "service")}}{{.}}{{else}}unknown{{end}})
{{- else if eq $msg "Compose apply finished with unconfirmed service results" -}}
    Compose update finished with unconfirmed results for {{with (index $e.Data "service")}}{{.}}{{else}}unknown{{end}}
{{- else if eq $msg "Git build failed. Leaving running container untouched" -}}
    Git update failed for {{with (index $e.Data "container")}}{{.}}{{else}}unknown{{end}}. The running container was left in place{{with (index $e.Data "error")}}: {{.}}{{end}}
{{- else if eq $msg "Compose apply failed. Docker Compose may have partially recreated services" -}}
    Compose update failed for {{with (index $e.Data "container")}}{{.}}{{else}}unknown{{end}}. Docker Compose may have partially recreated services{{with (index $e.Data "error")}}: {{.}}{{end}}
{{- else if eq $msg "Compose update failed before container replacement" -}}
    Compose update failed for {{with (index $e.Data "container")}}{{.}}{{else}}unknown{{end}}. The running container was left in place{{with (index $e.Data "error")}}: {{.}}{{end}}
{{- else if eq $msg "Could not move the Compose project back to its previous commit" -}}
    Could not move Compose project {{with (index $e.Data "project")}}{{.}}{{else}}unknown{{end}} back to its previous commit{{with (index $e.Data "error")}}: {{.}}{{end}}
{{- else if eq $msg "Compose project directory is not readable. Leaving the running container untouched" -}}
    Skipped {{with (index $e.Data "container")}}{{.}}{{else}}container{{end}}: compose directory is not readable
{{- else if eq $msg "Compose apply skipped. Container has no compose service label" -}}
    Skipped {{with (index $e.Data "container")}}{{.}}{{else}}container{{end}}: container has no compose service label
{{- else if eq $msg "Compose apply result omitted this service. Runtime state is unknown" -}}
    Skipped {{with (index $e.Data "container")}}{{.}}{{else}}container{{end}}: compose result did not include {{with (index $e.Data "service")}}{{.}}{{else}}the service{{end}}
{{- else if eq $msg "Compose apply did not return an identifiable instance for this replica. Runtime state is unknown" -}}
    Skipped {{with (index $e.Data "container")}}{{.}}{{else}}container{{end}}: compose result did not identify this replica
{{- else if eq $msg "Could not dependency-sort Compose batches. Using the existing container order" -}}
    Compose dependency order is unavailable. Using the current container order
{{- else if eq $msg "Could not order Compose batches by dependencies. Using first-seen order" -}}
    Compose dependency order is unavailable. Using the current container order
{{- else if eq $msg "Compose batch dependencies are cyclic. Appending unresolved batches in first-seen order" -}}
    Compose dependency order is unavailable. Using the current container order
{{- else if eq $msg "Skipped container with an invalid git semver policy" -}}
    Skipped {{with (index $e.Data "container")}}{{.}}{{else}}container{{end}}: invalid git semver policy
{{- else if eq $msg "Skipped container with an invalid git-host" -}}
    Skipped {{with (index $e.Data "container")}}{{.}}{{else}}container{{end}}: invalid git-host
{{- else if or (eq $msg "Registry rate limit retries exhausted. Container failed for this cycle") (eq $msg "Could not update container") -}}
    Update failed for {{with (index $e.Data "container")}}{{.}}{{else}}container{{end}} ({{with (index $e.Data "image")}}{{.}}{{else}}unknown{{end}}){{with (index $e.Data "error")}}: {{.}}{{end}}
{{- else if eq $msg "Could not reconnect container to a recreated container" -}}
    Could not reconnect {{with (index $e.Data "container")}}{{.}}{{else}}container{{end}} to {{with (index $e.Data "network_container")}}the network of {{.}}{{else}}a recreated container{{end}}{{with (index $e.Data "error")}}: {{.}}{{end}}
{{- else if eq $msg "Could not inspect a container Compose created. Updates of the containers it needs wait for the next session" -}}
    Could not inspect {{with (index $e.Data "container_id")}}container {{.}}{{else}}a container{{end}} that Compose created. Updates of the containers it needs wait for the next session{{with (index $e.Data "error")}}: {{.}}{{end}}
{{- else if eq $msg "Restored container name after an interrupted update" -}}
    Restored the name of {{with (index $e.Data "container")}}{{.}}{{else}}a container{{end}} after an interrupted update
{{- else if eq $msg "Could not restore container name after an interrupted update" -}}
    Could not restore the name of {{with (index $e.Data "container")}}{{.}}{{else}}a container{{end}} after an interrupted update{{with (index $e.Data "error")}}: {{.}}{{end}}
{{- else if eq $msg "Could not start container after an interrupted update" -}}
    Could not start {{with (index $e.Data "container")}}{{.}}{{else}}a container{{end}} after an interrupted update{{with (index $e.Data "error")}}: {{.}}{{end}}
{{- else if eq $msg "Ignoring depends-on entry that names no container" -}}
    Ignored depends-on {{with (index $e.Data "depends_on")}}{{.}}{{else}}entry{{end}} for {{with (index $e.Data "container")}}{{.}}{{else}}container{{end}}: no container has that name
{{- else if eq $msg "Skipping container update (self-dependency)" -}}
    Skipped {{with (index $e.Data "container")}}{{.}}{{else}}container{{end}}: depends on itself
{{- else if eq $msg "Skipping container update (circular dependency)" -}}
    Skipped {{with (index $e.Data "container")}}{{.}}{{else}}container{{end}}: circular dependency
{{- else if eq $msg "Skipping container update (a container that depends on it is not recreated)" -}}
    Skipped {{with (index $e.Data "container")}}{{.}}{{else}}container{{end}}: {{with (index $e.Data "dependent")}}{{.}}{{else}}a container{{end}} depends on it and is not recreated
{{- else if eq $msg "Skipping container update (a container that depends on another replica of its service is not recreated)" -}}
    Skipped {{with (index $e.Data "container")}}{{.}}{{else}}container{{end}}: {{with (index $e.Data "dependent")}}{{.}}{{else}}a container{{end}} depends on {{with (index $e.Data "replica")}}{{.}}{{else}}another replica{{end}} of the same service and is not recreated
{{- else if eq $msg "Skipping container update (a container that it needs is not running)" -}}
    Skipped {{with (index $e.Data "container")}}{{.}}{{else}}container{{end}}: it needs {{with (index $e.Data "needs")}}{{.}}{{else}}a container{{end}}, which is not running
{{- else if eq $msg "Invalid pre-check timeout value, using default" -}}
    Invalid pre-check timeout{{with (index $e.Data "value")}} "{{.}}"{{end}} for {{with (index $e.Data "container")}}{{.}}{{else}}container{{end}}. Using the default of 1 minute
{{- else if eq $msg "Invalid post-check timeout value, using default" -}}
    Invalid post-check timeout{{with (index $e.Data "value")}} "{{.}}"{{end}} for {{with (index $e.Data "container")}}{{.}}{{else}}container{{end}}. Using the default of 1 minute
{{- else if eq $msg "Invalid pre-update timeout value, using default" -}}
    Invalid pre-update timeout{{with (index $e.Data "value")}} "{{.}}"{{end}} for {{with (index $e.Data "container")}}{{.}}{{else}}container{{end}}. Using the default of 1 minute
{{- else if eq $msg "Invalid post-update timeout value, using default" -}}
    Invalid post-update timeout{{with (index $e.Data "value")}} "{{.}}"{{end}} for {{with (index $e.Data "container")}}{{.}}{{else}}container{{end}}. Using the default of 1 minute
{{- else if eq $msg "Ignoring invalid schedule label" -}}
    Ignoring the invalid schedule{{with (index $e.Data "value")}} "{{.}}"{{end}} of {{with (index $e.Data "container")}}{{.}}{{else}}container{{end}}
{{- else if eq $msg "Ignoring invalid notify label" -}}
    Ignoring the invalid notify label{{with (index $e.Data "value")}} "{{.}}"{{end}} of {{with (index $e.Data "container")}}{{.}}{{else}}container{{end}}. Use true or false
{{- else if eq $msg "Ignoring invalid notifications-level label" -}}
    Ignoring the invalid notifications level{{with (index $e.Data "value")}} "{{.}}"{{end}} of {{with (index $e.Data "container")}}{{.}}{{else}}container{{end}}
{{- else if eq $msg "Ignoring schedule label. The container-schedules option is off" -}}
    Ignoring the schedule{{with (index $e.Data "value")}} "{{.}}"{{end}} of {{with (index $e.Data "container")}}{{.}}{{else}}container{{end}}. The container-schedules option is off
{{- else if eq $msg "Ignoring revive-stopped label. It has no effect without include-stopped" -}}
    Ignoring the revive-stopped label of {{with (index $e.Data "container")}}{{.}}{{else}}container{{end}}. It has no effect without the include-stopped label or option
{{- else if eq $msg "Could not update container. Its configuration cannot be recreated" -}}
    Could not update {{with (index $e.Data "container")}}{{.}}{{else}}container{{end}}{{with (index $e.Data "error")}}: {{.}}{{end}}
{{- else if eq $msg "Recovered orphaned Watchtower container" -}}
    Recovered orphaned Watchtower container: {{with (index $e.Data "container")}}{{.}}{{else}}unknown{{end}} ({{with (index $e.Data "id")}}{{.}}{{else}}unknown{{end}})
{{- else if eq $msg "Could not start orphaned Watchtower container" -}}
    Could not start orphaned Watchtower container: {{with (index $e.Data "container")}}{{.}}{{else}}unknown{{end}} ({{with (index $e.Data "id")}}{{.}}{{else}}unknown{{end}}){{with (index $e.Data "error")}}: {{.}}{{end}}
{{- else if eq $msg "Starting Watchtower ephemeral self-update" -}}
    Starting Watchtower ephemeral self-update
{{- else if eq $msg "Failed to clean up ephemeral orchestrator after start failure" -}}
    Could not remove ephemeral orchestrator {{with (index $e.Data "orchestrator_id")}}{{.}}{{else}}unknown{{end}} after it failed to start{{with (index $e.Data "error")}}: {{.}}{{end}}
{{- else if eq $msg "Could not check container for updates" -}}
    Could not check {{with (index $e.Data "container")}}{{.}}{{else}}container{{end}} for updates{{with (index $e.Data "error")}}: {{.}}{{end}}
{{- else if eq $msg "Image is not verified by the signature policy - not eligible for update" -}}
    {{with (index $e.Data "image")}}{{.}}{{else}}The image{{end}} for {{with (index $e.Data "container")}}{{.}}{{else}}a container{{end}} is not verified by the signature policy - not eligible for update{{with (index $e.Data "error")}}: {{.}}{{end}}
{{- else if eq $msg "Image fails a signature policy rule in warn mode" -}}
    {{with (index $e.Data "image")}}{{.}}{{else}}The image{{end}} for {{with (index $e.Data "container")}}{{.}}{{else}}a container{{end}} fails a signature policy rule in warn mode{{with (index $e.Data "error")}}: {{.}}{{end}}
{{- else if eq $msg "Could not pull image" -}}
    {{with (index $e.Data "engine")}}{{.}}{{else}}The container engine{{end}} could not pull {{with (index $e.Data "image")}}{{.}}{{else}}the image{{end}} for {{with (index $e.Data "container")}}{{.}}{{else}}a container{{end}}{{with (index $e.Data "error")}}: {{.}}{{end}}
{{- else if or (eq $msg "Could not identify Watchtower's own container. Self-updates are disabled and old instances will not be removed") (eq $msg "Could not inspect Watchtower's own container. Self-updates are disabled") (eq $msg "Could not inspect Watchtower's own container to read its scope label. Exiting rather than running without a scope") (eq $msg "Could not inspect Watchtower's own container after restoring its name. Exiting so that it can start again") (eq $msg "Could not disable Watchtower's restart policy. The runtime may start it again") (eq $msg "Failed to build run configuration") (eq $msg "Rolling restart compatibility validation failed") (eq $msg "API setup failed") (eq $msg "Could not schedule updates") (eq $msg "Update panicked") (eq $msg "Update execution failed") -}}
    {{$msg}}{{with (index $e.Data "error")}}: {{.}}{{end}}
{{- else if $e.Data -}}
    {{- /* For messages with data, show message and key=value pairs */ -}}
    {{$msg}} | {{range $k, $v := $e.Data}}{{$k}}={{$v}} {{end}}
{{- else -}}
    {{- /* For messages without data, show just the message */ -}}
    {{$msg}}
{{- end -}}
{{- end -}}`,

	// "default" template provides a human-readable summary report of container update operations.
	// If .Report exists, displays counts of scanned/updated/failed containers, then lists details for each category.
	// Updated containers show name, image, and old/new image IDs.
	// Restarted containers show name, image, and state.
	// Stale containers have a newer image that was not applied, such as a
	// monitor-only container. They show name, image, and state.
	// Fresh containers (no update needed) show name, image, and state.
	// Skipped containers show name, image, state, and error reason.
	// Failed containers show name, image, state, and error details.
	// If no .Report, falls back to listing each .Entries message on its own line, followed by
	// ": <error>" when the entry has an error field.
	// Expects .Report with Scanned, Updated, Restarted, Stale, Failed, Fresh, Skipped slices of containers.
	// Each container has Name, ImageName, State, Error, CurrentImageID, LatestImageID fields.
	`default`: `
{{- if .Report -}}
  {{- /* Use report summary data */ -}}
  {{- with .Report -}}
    {{len .Scanned}} Scanned, {{len .Updated}} Updated, {{len .Restarted}} Restarted, {{len .Failed}} Failed, {{len .Fresh}} Fresh, {{len .Skipped}} Skipped
      {{- /* List successfully updated containers */ -}}
      {{- range .Updated}}
- {{.Name}} ({{.ImageName}}): {{.CurrentImageID.ShortID}} updated to {{.LatestImageID.ShortID}}{{with .GitRef}} ref {{.}}{{end}}{{with .Changelog}} {{.}}{{end}}
      {{- end -}}
      {{- /* List restarted containers */ -}}
      {{- range .Restarted}}
- {{.Name}} ({{.ImageName}}): {{.State}}
      {{- end -}}
      {{- /* List stale containers (newer image not applied) */ -}}
      {{- range .Stale}}
- {{.Name}} ({{.ImageName}}): {{.State}}
      {{- end -}}
      {{- /* List fresh containers (no update needed) */ -}}
      {{- range .Fresh}}
- {{.Name}} ({{.ImageName}}): {{.State}}
	  {{- end -}}
	  {{- /* List skipped containers with reason */ -}}
	  {{- range .Skipped}}
- {{.Name}} ({{.ImageName}}): {{.State}}: {{.Error}}
	  {{- end -}}
	  {{- /* List failed containers with error */ -}}
	  {{- range .Failed}}
- {{.Name}} ({{.ImageName}}): {{.State}}: {{.Error}}
	  {{- end -}}
  {{- end -}}
{{- else -}}
  {{- /* Fallback to simple entry messages, with the error when the entry has one */ -}}
  {{range .Entries -}}{{.Message}}{{with index .Data "error"}}: {{.}}{{end}}{{"\n"}}{{- end -}}
{{- end -}}`,

	// "porcelain.v1.summary-no-log" template provides machine-readable output for scripting/automation.
	// Iterates over all containers in .Report.All, showing name, image, state, and error (if any) per line.
	// If no containers matched the filter, outputs "no containers matched filter".
	// Expects .Report.All []Container slice with Name, ImageName, State, Error fields.
	// States include: Updated, Restarted, Fresh, Skipped, Failed.
	// It renders nothing without a session report. Log lines outside an update session, such as the startup messages, then send nothing.
	`porcelain.v1.summary-no-log`: `
{{- if .Report -}}
  {{- /* Iterate over all containers */ -}}
  {{- range .Report.All }}
    {{- .Name}} ({{.ImageName}}): {{.State -}}
    {{- with .Error}} Error: {{.}}{{end}}{{ println }}
  {{- else -}}
    no containers matched filter
  {{- end -}}
{{- end -}}`,

	// "json.v1" template outputs the entire data structure as JSON for programmatic consumption.
	// Useful for integrations that need structured data.
	// Expects any data structure that can be JSON marshaled (typically the full report or entries).
	`json.v1`: `{{ . | ToJSON }}`,

	// "porcelain.json" template outputs the update report as a stable JSON document with per-container details.
	// It omits log entries and focuses on the report: name, image, image_id, latest_image_id, state, update_available, and error.
	// Expects .Report with an All() method returning the report's containers.
	// It renders nothing without a session report. Log lines outside an update session, such as the startup messages, then send nothing.
	`porcelain.json`: `{{ with .Report }}{{ ToPorcelainJSON . }}{{ end }}`,
}
