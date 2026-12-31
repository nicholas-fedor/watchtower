package state

import (
	"time"

	"github.com/rs/zerolog"

	"github.com/nicholas-fedor/watchtower/internal/container"
	"github.com/nicholas-fedor/watchtower/internal/container/oci"
	"github.com/nicholas-fedor/watchtower/internal/container/provenance"
	updateParams "github.com/nicholas-fedor/watchtower/internal/update/params"
)

// Progress tracks container statuses during a session.
type Progress map[container.ContainerID]*ContainerStatus

// updateFromContainer creates a status from container data.
//
// Parameters:
//   - c: Container to update from.
//   - newImage: Latest image ID.
//   - state: Container state.
//   - params: Update parameters for monitor-only check.
//
// Returns:
//   - *ContainerStatus: Updated status.
func updateFromContainer(log *zerolog.Logger,
	c *container.Container,
	newImage container.ImageID,
	state State,
	params updateParams.Params,
) *ContainerStatus {
	// The notifier logs the warnings about these labels when the container
	// is inspected.
	notificationLevel, ownNotificationLevel, _ := c.NotificationLevel()

	update := &ContainerStatus{
		containerID:          c.ID(),
		oldImage:             c.ImageID(),
		newImage:             newImage,
		containerName:        c.Name(),
		imageName:            c.ImageName(),
		containerError:       nil,
		state:                state,
		notificationLevel:    notificationLevel,
		ownNotificationLevel: ownNotificationLevel,
		monitorOnly:          c.IsMonitorOnly(params.Policy),
		newContainerID:       "",
		unchecked:            false,
	}
	applyReportMeta(update, c, params)
	log.Debug().
		Str("container_id", c.ID().ShortID()).
		Str("name", c.Name()).
		Str("state", update.State()).
		Msg("Updated container status from container")

	return update
}

// AddSkipped adds a container as skipped with an error.
//
// Parameters:
//   - c: Container to add.
//   - err: Skip reason error.
//   - params: Update parameters for monitor-only check.
func (m Progress) AddSkipped(log *zerolog.Logger, c *container.Container, err error, params updateParams.Params) {
	update := updateFromContainer(log, c, c.ImageID(), SkippedState, params)
	update.containerError = err
	m.Add(log, update)
	log.Debug().
		Err(err).
		Str("container_id", c.ID().ShortID()).
		Str("name", c.Name()).
		Msg("Added container as skipped")
}

// AddFailed adds a container as failed with an error.
//
// Parameters:
//   - log: Logger for diagnostics.
//   - c: Container to add.
//   - err: Failure reason error.
//   - params: Update parameters for monitor-only check.
func (m Progress) AddFailed(log *zerolog.Logger, c *container.Container, err error, params updateParams.Params) {
	update := updateFromContainer(log, c, c.ImageID(), FailedState, params)
	update.containerError = err
	m.Add(log, update)
	log.Debug().
		Err(err).
		Str("container_id", c.ID().ShortID()).
		Str("name", c.Name()).
		Msg("Added container as failed")
}

// AddScanned adds a container as scanned with a new image.
//
// Parameters:
//   - c: Container to add.
//   - newImage: Latest image ID.
//   - params: Update parameters for monitor-only check.
func (m Progress) AddScanned(log *zerolog.Logger,
	c *container.Container,
	newImage container.ImageID,
	params updateParams.Params,
) {
	m.Add(log, updateFromContainer(log, c, newImage, ScannedState, params))
	log.Debug().
		Str("container_id", c.ID().ShortID()).
		Str("name", c.Name()).
		Str("new_image", newImage.ShortID()).
		Msg("Added container as scanned")
}

// AddUnchecked adds a monitored container whose image the session does not
// check.
//
// The report leaves the container out unless a later phase gives it an
// outcome, such as a restart with a container it depends on. The report never
// lists it as scanned.
//
// Parameters:
//   - c: Container to add.
//   - params: Update parameters for monitor-only check.
func (m Progress) AddUnchecked(log *zerolog.Logger, c *container.Container, params updateParams.Params) {
	update := updateFromContainer(log, c, c.ImageID(), ScannedState, params)
	update.unchecked = true
	m.Add(log, update)
	log.Debug().
		Str("container_id", c.ID().ShortID()).
		Str("name", c.Name()).
		Msg("Added container as unchecked")
}

// StatusOf returns the status of the container with the given ID, or of the
// container it replaced earlier in the session.
//
// Parameters:
//   - containerID: ID of the container.
//
// Returns:
//   - *ContainerStatus: The status, or nil when no status tracks the
//     container.
func (m Progress) StatusOf(containerID container.ContainerID) *ContainerStatus {
	if status, ok := m[containerID]; ok {
		return status
	}

	if containerID == "" {
		return nil
	}

	for _, status := range m {
		if status != nil && status.newContainerID == containerID {
			return status
		}
	}

	return nil
}

// UpdateFailed marks containers as failed with errors.
//
// A container that replaced a tracked one earlier in the session marks that one
// as failed, unless that one already failed. It keeps its failure then, so a
// failed rebind of a container from a failed Compose apply cannot hide why the
// apply failed.
//
// Parameters:
//   - failures: Map of container IDs to errors.
func (m Progress) UpdateFailed(log *zerolog.Logger, failures map[container.ContainerID]error) {
	for containerID, err := range failures {
		update := m.StatusOf(containerID)
		if update == nil {
			log.Debug().
				Str("container_id", containerID.ShortID()).
				Msg("Container not found in progress map, cannot mark as failed")

			continue
		}

		if update.containerID != containerID && update.state == FailedState {
			log.Debug().
				Err(err).
				Str("container_id", containerID.ShortID()).
				Str("name", update.Name()).
				Msg("Replaced container already failed, keeping its failure")

			continue
		}

		update.containerError = err
		update.state = FailedState
		// Rate limit details from the check belong to the error that err replaces.
		update.rateLimitAttempts = 0
		update.rateLimitElapsed = 0

		log.Debug().
			Err(err).
			Str("container_id", containerID.ShortID()).
			Str("name", update.Name()).
			Msg("Updated container state to failed")
	}
}

// UpdateSkipped marks containers as skipped, with the reason for each.
//
// A container already marked as failed keeps its failure and error, so a later
// phase skipping it cannot hide why it failed. A container that replaced a
// tracked one earlier in the session leaves that one's state as it is, since a
// skipped rebind keeps the replacement running as Compose created it.
//
// Parameters:
//   - log: Process logger.
//   - skips: Map of container IDs to skip reasons.
func (m Progress) UpdateSkipped(log *zerolog.Logger, skips map[container.ContainerID]error) {
	for containerID, reason := range skips {
		update := m.StatusOf(containerID)
		if update == nil {
			log.Debug().
				Str("container_id", containerID.ShortID()).
				Msg("Container not found in progress map, cannot mark as skipped")

			continue
		}

		if update.containerID != containerID {
			log.Debug().
				Err(reason).
				Str("container_id", containerID.ShortID()).
				Str("name", update.Name()).
				Msg("Replacement container skipped, keeping the replaced container's state")

			continue
		}

		if update.state == FailedState {
			log.Debug().
				Err(reason).
				Str("container_id", containerID.ShortID()).
				Str("name", update.Name()).
				Msg("Container already failed, keeping its failure")

			continue
		}

		update.containerError = reason
		update.state = SkippedState
		log.Debug().
			Err(reason).
			Str("container_id", containerID.ShortID()).
			Str("name", update.Name()).
			Msg("Updated container state to skipped")
	}
}

// SkipUnrecorded adds each container that has no status yet as skipped, with
// the same reason. A container that already has a status keeps it.
//
// Parameters:
//   - log: Process logger.
//   - containers: Containers to record.
//   - reason: Skip reason for each container added.
//   - params: Update parameters for the monitor-only check.
func (m Progress) SkipUnrecorded(
	log *zerolog.Logger,
	containers []*container.Container,
	reason error,
	params updateParams.Params,
) {
	for _, c := range containers {
		if _, exists := m[c.ID()]; exists {
			continue
		}

		m.AddSkipped(log, c, reason, params)
	}
}

// applyReportMeta copies Git and OCI fields onto a scanned container status.
//
// Parameters:
//   - status: Status to update.
//   - c: Source container.
//   - params: Update parameters used to resolve report metadata.
func applyReportMeta(status *ContainerStatus, c *container.Container, params updateParams.Params) {
	if status == nil || c == nil {
		return
	}

	meta := provenance.ResolveReportMeta(c, params.Git, provenance.ChangelogVars{}, oci.Annotations{})
	status.assignReportMeta(meta)
}

// SetLatestImage updates the latest image ID recorded for a container.
//
// Parameters:
//   - log: Process logger.
//   - containerID: Container identity.
//   - image: Newest image ID, including a Git-built image.
//
// Returns:
//   - none.
func (m Progress) SetLatestImage(log *zerolog.Logger, containerID container.ContainerID, image container.ImageID) {
	update, exists := m[containerID]
	if !exists {
		return
	}

	update.newImage = image
	log.Debug().
		Str("container_id", containerID.ShortID()).
		Str("image", image.ShortID()).
		Msg("Updated latest image on container status")
}

// SetNewContainerID records the ID of the container that replaced a container.
//
// A container the progress does not track is skipped.
//
// Parameters:
//   - log: Process logger.
//   - containerID: ID of the replaced container.
//   - newID: ID of the new container.
func (m Progress) SetNewContainerID(log *zerolog.Logger, containerID, newID container.ContainerID) {
	update, exists := m[containerID]
	if !exists {
		return
	}

	update.newContainerID = newID
	log.Debug().
		Str("container_id", containerID.ShortID()).
		Str("new_container_id", newID.ShortID()).
		Msg("Recorded new container ID on container status")
}

// SetReportMeta sets the Git and OCI report fields of a container's status.
//
// A container the progress does not track is skipped.
//
// Parameters:
//   - log: Process logger.
//   - containerID: Container identity.
//   - meta: Resolved report metadata.
func (m Progress) SetReportMeta(log *zerolog.Logger, containerID container.ContainerID, meta provenance.ReportMeta) {
	update, exists := m[containerID]
	if !exists {
		return
	}

	update.assignReportMeta(meta)
	log.Debug().
		Str("container_id", containerID.ShortID()).
		Str("name", update.Name()).
		Str("latest_version", meta.LatestVersion).
		Str("changelog", meta.Changelog).
		Msg("Applied report metadata to container status")
}

// RecordRestart records that a container was recreated as newID.
//
// A container whose image was not updated is marked restarted. An updated
// container keeps its updated state. A container the scan skipped, failed or
// found a newer image for keeps that state, since its recreation changes
// neither its image nor why the scan reported it. A monitor-only container
// with a newer image is still listed as stale, for example. A container that
// replaced a tracked one earlier in the session, such as one that Compose
// created, becomes that one's new container ID and leaves its state as it is.
// A container the progress does not track is skipped.
//
// Parameters:
//   - log: Process logger.
//   - c: The container that was recreated.
//   - newID: ID of the new container.
func (m Progress) RecordRestart(log *zerolog.Logger, c *container.Container, newID container.ContainerID) {
	status := m.StatusOf(c.ID())
	if status == nil {
		return
	}

	m.SetNewContainerID(log, status.containerID, newID)

	if status.containerID != c.ID() {
		return
	}

	reported := status.state == UpdatedState || status.state == SkippedState || status.state == FailedState
	newerImage := status.newImage != "" && status.newImage != status.oldImage

	if !reported && !newerImage {
		m.MarkRestarted(log, c.ID())
	}
}

// SetLatestImageMeta re-resolves report metadata for a known new image and
// applies it to a container's status.
//
// It serves both update paths. A registry update passes the pulled image's
// annotations and, when the changelog feature is enabled, a probed release
// tag. A Git rebuild passes its resolved tag and commit with no latest
// annotations, so LatestImageVersion stays empty.
//
// Parameters:
//   - log: Process logger.
//   - c: Container whose report should be updated.
//   - params: Update parameters.
//   - vars: New-version values for changelog placeholders.
//   - latest: OCI annotations from a newly pulled image, or empty for none.
//
// Returns:
//   - provenance.ReportMeta: The applied metadata, or empty when nothing changed.
func (m Progress) SetLatestImageMeta(
	log *zerolog.Logger,
	c *container.Container,
	params updateParams.Params,
	vars provenance.ChangelogVars,
	latest oci.Annotations,
) provenance.ReportMeta {
	if c == nil {
		return provenance.ReportMeta{}
	}

	if _, exists := m[c.ID()]; !exists {
		return provenance.ReportMeta{}
	}

	meta := provenance.ResolveReportMeta(c, params.Git, vars, latest)
	m.SetReportMeta(log, c.ID(), meta)

	return meta
}

// Add inserts a container status into the progress map.
//
// Parameters:
//   - update: Status to add.
func (m Progress) Add(log *zerolog.Logger, update *ContainerStatus) {
	m[update.containerID] = update
	log.Debug().
		Str("container_id", update.containerID.ShortID()).
		Str("name", update.containerName).
		Str("state", update.State()).
		Msg("Added container status to progress map")
}

// MarkForUpdate sets a container's state to updated.
//
// Parameters:
//   - containerID: ID of container to mark.
func (m Progress) MarkForUpdate(log *zerolog.Logger, containerID container.ContainerID) {
	update, exists := m[containerID]
	if !exists {
		log.Debug().
			Str("container_id", containerID.ShortID()).
			Msg("Attempted to mark non-existent container for update")

		return
	}

	update.state = UpdatedState
	log.Debug().
		Str("container_id", containerID.ShortID()).
		Str("name", update.Name()).
		Msg("Marked container for update")
}

// MarkRestarted sets a container's state to restarted.
//
// Parameters:
//   - containerID: ID of container to mark.
func (m Progress) MarkRestarted(log *zerolog.Logger, containerID container.ContainerID) {
	update, exists := m[containerID]
	if !exists {
		log.Debug().
			Str("container_id", containerID.ShortID()).
			Msg("Attempted to mark non-existent container as restarted")

		return
	}

	update.state = RestartedState
	log.Debug().
		Str("container_id", containerID.ShortID()).
		Str("name", update.Name()).
		Msg("Marked container as restarted")
}

// SetCooldownInfo sets cooldown metadata on a container's status.
//
// Parameters:
//   - containerID: Container ID.
//   - age: Human-readable image age.
//   - delay: Human-readable cooldown duration.
//   - remaining: Human-readable remaining time (empty when the image age is unavailable).
//   - eligibleAt: Time when the container becomes eligible for update.
func (m Progress) SetCooldownInfo(log *zerolog.Logger,
	containerID container.ContainerID,
	age,
	delay,
	remaining string,
	eligibleAt time.Time,
) {
	update, exists := m[containerID]
	if !exists {
		log.Debug().
			Str("container_id", containerID.ShortID()).
			Msg("Attempted to set cooldown info on non-existent container")

		return
	}

	update.cooldownAge = age
	update.cooldownDelay = delay
	update.cooldownRemaining = remaining
	update.cooldownEligibleAt = eligibleAt

	log.Debug().
		Str("container_id", containerID.ShortID()).
		Str("name", update.Name()).
		Str("image_age", age).
		Str("cooldown", delay).
		Str("remaining", remaining).
		Msg("Set cooldown info on container")
}

// SetRateLimitInfo sets how hard Watchtower tried a throttled registry request
// on a container's status.
//
// Parameters:
//   - log: Process logger.
//   - containerID: Container ID.
//   - attempts: Number of attempts.
//   - elapsed: Time from the first to the last throttled attempt.
func (m Progress) SetRateLimitInfo(
	log *zerolog.Logger,
	containerID container.ContainerID,
	attempts int,
	elapsed time.Duration,
) {
	update, exists := m[containerID]
	if !exists {
		log.Debug().
			Str("container_id", containerID.ShortID()).
			Msg("Attempted to set rate limit info on non-existent container")

		return
	}

	update.rateLimitAttempts = attempts
	update.rateLimitElapsed = elapsed
}

// Report generates a report from the progress data.
//
// Returns:
//   - *Report: New report instance.
func (m Progress) Report(log *zerolog.Logger) *Report {
	log.Debug().
		Int("count", len(m)).
		Msg("Generating report")

	return newReport(log, m)
}
