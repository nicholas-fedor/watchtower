package state

import (
	"errors"
	"time"

	"github.com/rs/zerolog"

	"github.com/nicholas-fedor/watchtower/internal/container"
	"github.com/nicholas-fedor/watchtower/internal/container/provenance"
)

const (
	UnknownState   State = iota // Uninitialized state.
	SkippedState                // Container skipped.
	ScannedState                // Container scanned.
	UpdatedState                // Container updated.
	FailedState                 // Container update failed.
	FreshState                  // Container is fresh.
	StaleState                  // Container is stale.
	RestartedState              // Container restarted (linked dependency).
)

// State string constants.
const (
	unknownStateString   = "Unknown"
	skippedStateString   = "Skipped"
	scannedStateString   = "Scanned"
	updatedStateString   = "Updated"
	failedStateString    = "Failed"
	freshStateString     = "Fresh"
	staleStateString     = "Stale"
	restartedStateString = "Restarted"
)

// State indicates what the current state is of the container.
type State int

// ContainerStatus holds a container's state during a session.
//
// Current* methods describe the running image and Latest* methods the newest
// image the session found. When no newer image was found, LatestImageID
// returns the running image's ID. The other Latest* methods then return empty
// values. The exported method set is part of the notification template
// contract.
//
//nolint:errname // ContainerStatus is not an error type, it contains an error field.
type ContainerStatus struct {
	cooldownEligibleAt   time.Time             // Time when the container becomes eligible for update.
	containerError       error                 // Error encountered, if any.
	containerID          container.ContainerID // Container ID.
	oldImage             container.ImageID     // Original image ID.
	newImage             container.ImageID     // Latest image ID.
	containerName        string                // Container name.
	imageName            string                // Image name with tag.
	newContainerID       container.ContainerID // New container ID after update.
	cooldownAge          string                // Human-readable image age (such as "1 month 2 weeks 3 days").
	cooldownDelay        string                // Human-readable cooldown duration (such as "1 day").
	cooldownRemaining    string                // Human-readable remaining time (empty when the image age is unavailable).
	gitRepo              string                // Resolved Git repository URL.
	gitRef               string                // Resolved Git ref.
	changelog            string                // Changelog or releases URL.
	source               string                // OCI image source annotation.
	imageURL             string                // OCI image URL annotation.
	documentation        string                // OCI image documentation annotation.
	currentImageVersion  string                // OCI version annotation of the running image.
	latestImageVersion   string                // OCI version annotation of the new image.
	currentImageRevision string                // OCI revision annotation of the running image.
	latestImageRevision  string                // OCI revision annotation of the new image.
	rateLimitAttempts    int                   // Attempts at a request that the registry kept throttling.
	rateLimitElapsed     time.Duration         // Time from the first to the last throttled attempt.
	state                State                 // Current state.
	notificationLevel    zerolog.Level         // Notification level that the container's labels set.
	ownNotificationLevel bool                  // Whether the container's labels set a notification level.
	monitorOnly          bool                  // Monitor-only flag.
	unchecked            bool                  // Whether the session left the container's image unchecked.
}

// NotificationLevel returns the notification level that the labels of a
// session's container set.
//
// A container that takes the name later can have other labels, which this
// level does not follow. It is a function, since the methods of a status are
// the fields that notification templates can read.
//
// Parameters:
//   - status: A container's status in the session.
//
// Returns:
//   - zerolog.Level: The lowest level at which Watchtower notifies about the
//     container's result.
//   - bool: False when the labels don't set a level, so the
//     notifications-level configuration option applies.
func NotificationLevel(status *ContainerStatus) (zerolog.Level, bool) {
	return status.notificationLevel, status.ownNotificationLevel
}

// ErrorWithoutOutput returns a container's session error without the output of
// a failed lifecycle hook.
//
// Parameters:
//   - status: A container's status in the session.
//
// Returns:
//   - string: Error message or empty if none.
func ErrorWithoutOutput(status *ContainerStatus) string {
	if status.containerError == nil {
		return ""
	}

	return container.MessageWithoutOutput(status.containerError)
}

// ID returns the container ID.
//
// Returns:
//   - container.ContainerID: Container's unique identifier.
func (u *ContainerStatus) ID() container.ContainerID {
	return u.containerID
}

// Name returns the container name.
//
// Returns:
//   - string: Container's name.
func (u *ContainerStatus) Name() string {
	return u.containerName
}

// CurrentImageID returns the original image ID.
//
// Returns:
//   - container.ImageID: Image ID at session start.
func (u *ContainerStatus) CurrentImageID() container.ImageID {
	return u.oldImage
}

// LatestImageID returns the latest image ID.
//
// Returns:
//   - container.ImageID: Newest image ID from session.
func (u *ContainerStatus) LatestImageID() container.ImageID {
	return u.newImage
}

// ImageName returns the image name with tag.
//
// Returns:
//   - string: Image name (e.g., "nginx:latest").
func (u *ContainerStatus) ImageName() string {
	return u.imageName
}

// Error returns the session error, if any.
//
// Returns:
//   - string: Error message or empty if none.
func (u *ContainerStatus) Error() string {
	if u.containerError == nil {
		return ""
	}

	return u.containerError.Error()
}

// State returns the human-readable state name.
//
// Returns:
//   - string: State as a string (e.g., "Updated").
func (u *ContainerStatus) State() string {
	switch u.state {
	case UnknownState:
		return unknownStateString // Uninitialized state.
	case SkippedState:
		return skippedStateString
	case ScannedState:
		return scannedStateString
	case UpdatedState:
		return updatedStateString
	case FailedState:
		return failedStateString
	case FreshState:
		return freshStateString
	case StaleState:
		return staleStateString
	case RestartedState:
		return restartedStateString
	default:
		return unknownStateString // Fallback for unexpected values.
	}
}

// IsMonitorOnly returns whether the container is in monitor-only mode.
//
// Returns:
//   - bool: True if monitor-only, false otherwise.
func (u *ContainerStatus) IsMonitorOnly() bool {
	return u.monitorOnly
}

// NewContainerID returns the new container ID after update.
//
// Returns:
//   - container.ContainerID: New container ID or empty if not updated.
func (u *ContainerStatus) NewContainerID() container.ContainerID {
	return u.newContainerID
}

// CooldownEligibleAt returns the time when the container becomes eligible for update.
//
// Returns:
//   - time.Time: The eligible-at timestamp (zero if not set).
func (u *ContainerStatus) CooldownEligibleAt() time.Time {
	return u.cooldownEligibleAt
}

// CooldownAge returns the human-readable image age.
func (u *ContainerStatus) CooldownAge() string {
	return u.cooldownAge
}

// CooldownDelay returns the human-readable cooldown duration.
func (u *ContainerStatus) CooldownDelay() string {
	return u.cooldownDelay
}

// CooldownRemaining returns the human-readable remaining cooldown time.
func (u *ContainerStatus) CooldownRemaining() string {
	return u.cooldownRemaining
}

// RateLimitAttempts returns the number of times Watchtower tried a request that
// the registry kept throttling.
//
// Returns:
//   - int: Number of attempts, or zero when a rate limit didn't fail the check.
func (u *ContainerStatus) RateLimitAttempts() int { return u.rateLimitAttempts }

// RateLimitElapsed returns the time from the first to the last throttled
// attempt.
//
// Returns:
//   - time.Duration: Whole seconds. Zero after one attempt or when a rate limit
//     didn't fail the check.
func (u *ContainerStatus) RateLimitElapsed() time.Duration { return u.rateLimitElapsed }

// GitRepo returns the resolved Git repository URL.
//
// Returns:
//   - string: Clone URL, or empty.
func (u *ContainerStatus) GitRepo() string { return u.gitRepo }

// GitRef returns the resolved Git ref.
//
// Returns:
//   - string: Branch or tag, or empty.
func (u *ContainerStatus) GitRef() string { return u.gitRef }

// Changelog returns the changelog or releases URL.
//
// Returns:
//   - string: Changelog URL, or empty.
func (u *ContainerStatus) Changelog() string { return u.changelog }

// Source returns the OCI image source annotation.
//
// Returns:
//   - string: OCI source URL, or empty.
func (u *ContainerStatus) Source() string { return u.source }

// ImageURL returns the OCI image URL annotation.
//
// Returns:
//   - string: OCI image URL, or empty.
func (u *ContainerStatus) ImageURL() string { return u.imageURL }

// Documentation returns the OCI image documentation annotation.
//
// Returns:
//   - string: OCI documentation URL, or empty.
func (u *ContainerStatus) Documentation() string { return u.documentation }

// CurrentImageRevision returns the OCI image revision annotation of the running image.
//
// Returns:
//   - string: OCI revision, or empty.
func (u *ContainerStatus) CurrentImageRevision() string { return u.currentImageRevision }

// LatestImageRevision returns the OCI image revision annotation of a newer image.
//
// Returns:
//   - string: OCI revision, or empty.
func (u *ContainerStatus) LatestImageRevision() string { return u.latestImageRevision }

// CurrentImageVersion returns the OCI image version annotation of the running image.
//
// Returns:
//   - string: OCI version, or empty.
func (u *ContainerStatus) CurrentImageVersion() string { return u.currentImageVersion }

// LatestImageVersion returns the OCI image version annotation of a newer image.
//
// Returns:
//   - string: OCI version, or empty.
func (u *ContainerStatus) LatestImageVersion() string { return u.latestImageVersion }

// mapText returns a copy of the status whose strings are mapping's result.
//
// Parameters:
//   - mapping: Returns the copy's text for a string of the status.
//
// Returns:
//   - *ContainerStatus: The copy. Its error, if any, holds the mapped message.
func (u *ContainerStatus) mapText(mapping func(string) string) *ContainerStatus {
	var containerError error
	if u.containerError != nil {
		containerError = errors.New(mapping(u.containerError.Error())) //nolint:err113 // The copy keeps only the mapped message, which nothing matches.
	}

	return &ContainerStatus{
		cooldownEligibleAt:   u.cooldownEligibleAt,
		containerError:       containerError,
		containerID:          u.containerID,
		oldImage:             u.oldImage,
		newImage:             u.newImage,
		containerName:        mapping(u.containerName),
		imageName:            mapping(u.imageName),
		newContainerID:       u.newContainerID,
		cooldownAge:          mapping(u.cooldownAge),
		cooldownDelay:        mapping(u.cooldownDelay),
		cooldownRemaining:    mapping(u.cooldownRemaining),
		gitRepo:              mapping(u.gitRepo),
		gitRef:               mapping(u.gitRef),
		changelog:            mapping(u.changelog),
		source:               mapping(u.source),
		imageURL:             mapping(u.imageURL),
		documentation:        mapping(u.documentation),
		currentImageVersion:  mapping(u.currentImageVersion),
		latestImageVersion:   mapping(u.latestImageVersion),
		currentImageRevision: mapping(u.currentImageRevision),
		latestImageRevision:  mapping(u.latestImageRevision),
		rateLimitAttempts:    u.rateLimitAttempts,
		rateLimitElapsed:     u.rateLimitElapsed,
		state:                u.state,
		notificationLevel:    u.notificationLevel,
		ownNotificationLevel: u.ownNotificationLevel,
		monitorOnly:          u.monitorOnly,
		unchecked:            u.unchecked,
	}
}

// unreported reports whether the session neither checked the container's
// image nor gave the container an outcome, such as a restart.
//
// Returns:
//   - bool: True when the report leaves the container out.
func (u *ContainerStatus) unreported() bool {
	return u.unchecked && u.state == ScannedState && u.newImage == u.oldImage && u.newContainerID == ""
}

// assignReportMeta sets Git and OCI report fields for this container.
//
// Parameters:
//   - meta: Resolved report metadata.
func (u *ContainerStatus) assignReportMeta(meta provenance.ReportMeta) {
	u.gitRepo = meta.GitRepo
	u.gitRef = meta.GitRef
	u.changelog = meta.Changelog
	u.source = meta.Source
	u.imageURL = meta.ImageURL
	u.documentation = meta.Documentation
	u.currentImageVersion = meta.CurrentVersion
	u.latestImageVersion = meta.LatestVersion
	u.currentImageRevision = meta.CurrentRevision
	u.latestImageRevision = meta.LatestRevision
}
