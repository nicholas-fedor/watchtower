package container

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/rs/zerolog"

	dockerContainer "github.com/moby/moby/api/types/container"
	dockerMount "github.com/moby/moby/api/types/mount"

	composeLabels "github.com/nicholas-fedor/watchtower/internal/compose/labels"
	"github.com/nicholas-fedor/watchtower/internal/container/labels"
	"github.com/nicholas-fedor/watchtower/internal/observability/logging"
	scheduleConfig "github.com/nicholas-fedor/watchtower/internal/settings/config/schedule"
	updateConfig "github.com/nicholas-fedor/watchtower/internal/settings/config/update"
	"github.com/nicholas-fedor/watchtower/internal/settings/units"
)

// KeptVolume records an anonymous volume that a recreation of a container
// mounted by name, so a later recreation can mount it anonymously again.
type KeptVolume struct {
	// Destination is the volume's path in the container, as the container
	// declared it.
	Destination string `json:"destination"`
	// Volume is the name of the volume.
	Volume string `json:"volume"`
	// Form is how the container declared the volume: [KeptAsBind],
	// [KeptAsMount], or [KeptAsVolume].
	Form string `json:"form"`
	// NoCopy is the mount's own no-copy setting, for a volume mount.
	NoCopy bool `json:"noCopy,omitempty"`
}

// volumeDeclaration is a place where the host config of a container mounts a
// volume by name.
type volumeDeclaration struct {
	// destination is the cleaned path in the container.
	destination string
	// mount is true for a volume mount and false for a bind.
	mount bool
}

// hookTimeoutMessages holds the log messages for reading one lifecycle hook's
// timeout label.
type hookTimeoutMessages struct {
	// notSet is logged at debug when the label is unset.
	notSet string
	// invalid is logged as a warning when the value is not a whole number of
	// 0 or more.
	invalid string
	// retrieved is logged at debug when the value is used.
	retrieved string
}

// defaultHookTimeout is the lifecycle hook timeout in minutes when a hook's
// timeout label is unset or invalid.
const defaultHookTimeout = 1

// defaultStopSignal is the signal that stops a container when neither the user
// nor its image sets one.
const defaultStopSignal = "SIGTERM"

// How a container declared an anonymous volume that a recreation kept.
const (
	// KeptAsBind is a bind of the destination alone.
	KeptAsBind = "bind"
	// KeptAsMount is a volume mount without a source.
	KeptAsMount = "mount"
	// KeptAsVolume is a volume the container has without a bind or mount,
	// such as one its image declares.
	KeptAsVolume = "volume"
)

// Errors for label and scope operations.
var (
	// errLabelNotFound indicates a requested label is not present in the container's metadata.
	errLabelNotFound = errors.New("label not found")
	// errInvalidHookTimeout indicates a lifecycle hook timeout label is not a
	// whole number of minutes of 0 or more.
	errInvalidHookTimeout = errors.New("lifecycle hook timeout must be a whole number of minutes of 0 or more")
)

// Log messages for reading each lifecycle hook's timeout label.
var (
	// preCheckTimeoutMessages are the log messages for the pre-check timeout label.
	preCheckTimeoutMessages = hookTimeoutMessages{
		notSet:    "Pre-check timeout not set, using default",
		invalid:   logging.InvalidPreCheckTimeout,
		retrieved: "Retrieved pre-check timeout",
	}
	// postCheckTimeoutMessages are the log messages for the post-check timeout label.
	postCheckTimeoutMessages = hookTimeoutMessages{
		notSet:    "Post-check timeout not set, using default",
		invalid:   logging.InvalidPostCheckTimeout,
		retrieved: "Retrieved post-check timeout",
	}
	// preUpdateTimeoutMessages are the log messages for the pre-update timeout label.
	preUpdateTimeoutMessages = hookTimeoutMessages{
		notSet:    "Pre-update timeout not set, using default",
		invalid:   logging.InvalidPreUpdateTimeout,
		retrieved: "Retrieved pre-update timeout",
	}
	// postUpdateTimeoutMessages are the log messages for the post-update timeout label.
	postUpdateTimeoutMessages = hookTimeoutMessages{
		notSet:    "Post-update timeout not set, using default",
		invalid:   logging.InvalidPostUpdateTimeout,
		retrieved: "Retrieved post-update timeout",
	}
)

// invalidLabels holds the invalid label values reported during this process,
// by container ID and label. Labels are read on every scan, hook run or API
// request, so each invalid value is warned about once and then logged at
// debug. A container whose labels change is recreated with a new ID, so its
// labels are reported again.
var invalidLabels logging.ReportedProblems

// GetLifecyclePreCheckCommand returns the pre-check command from labels.
//
// Returns:
//   - string: Pre-check command or empty if unset.
func (c *Container) GetLifecyclePreCheckCommand() string {
	return c.getLabelValueOrEmpty(labels.LifecyclePreCheck)
}

// GetLifecyclePostCheckCommand returns the post-check command from labels.
//
// Returns:
//   - string: Post-check command or empty if unset.
func (c *Container) GetLifecyclePostCheckCommand() string {
	return c.getLabelValueOrEmpty(labels.LifecyclePostCheck)
}

// GetLifecyclePreUpdateCommand returns the pre-update command from labels.
//
// Returns:
//   - string: Pre-update command or empty if unset.
func (c *Container) GetLifecyclePreUpdateCommand() string {
	return c.getLabelValueOrEmpty(labels.LifecyclePreUpdate)
}

// GetLifecyclePostUpdateCommand returns the post-update command from labels.
//
// Returns:
//   - string: Post-update command or empty if unset.
func (c *Container) GetLifecyclePostUpdateCommand() string {
	return c.getLabelValueOrEmpty(labels.LifecyclePostUpdate)
}

// PreCheckTimeout returns the pre-check command timeout in minutes.
//
// It defaults to 1 minute if unset or invalid, including a negative value.
// 0 allows indefinite execution.
//
// Returns:
//   - int: Timeout in minutes.
func (c *Container) PreCheckTimeout() int {
	return c.hookTimeout(labels.LifecyclePreCheckTimeout, preCheckTimeoutMessages)
}

// PostCheckTimeout returns the post-check command timeout in minutes.
//
// It defaults to 1 minute if unset or invalid, including a negative value.
// 0 allows indefinite execution.
//
// Returns:
//   - int: Timeout in minutes.
func (c *Container) PostCheckTimeout() int {
	return c.hookTimeout(labels.LifecyclePostCheckTimeout, postCheckTimeoutMessages)
}

// PreUpdateTimeout returns the pre-update command timeout in minutes.
//
// It defaults to 1 minute if unset or invalid, including a negative value.
// 0 allows indefinite execution.
//
// Returns:
//   - int: Timeout in minutes.
func (c *Container) PreUpdateTimeout() int {
	return c.hookTimeout(labels.LifecyclePreUpdateTimeout, preUpdateTimeoutMessages)
}

// PostUpdateTimeout returns the post-update command timeout in minutes.
//
// It defaults to 1 minute if unset or invalid, including a negative value.
// 0 allows indefinite execution.
//
// Returns:
//   - int: Timeout in minutes.
func (c *Container) PostUpdateTimeout() int {
	return c.hookTimeout(labels.LifecyclePostUpdateTimeout, postUpdateTimeoutMessages)
}

// hookTimeout reads a lifecycle hook timeout label in minutes.
//
// It returns 1 minute when the label is unset. A value that is not a whole
// number of 0 or more, including an empty one, logs a warning and also returns
// 1 minute.
//
// Parameters:
//   - label: The hook's timeout label.
//   - messages: The hook's log messages.
//
// Returns:
//   - int: Timeout in minutes, where 0 means no timeout.
func (c *Container) hookTimeout(label string, messages hookTimeoutMessages) int {
	clogVal := c.Logger().With().
		Str("container", c.Name()).
		Logger()
	clog := &clogVal
	val, ok := c.getLabelValue(label)

	// Use default if label is unset.
	if !ok {
		clog.Debug().
			Str("label", label).
			Msg(messages.notSet)

		return defaultHookTimeout
	}

	minutes, err := parseHookTimeout(val)
	if err != nil {
		clog.WithLevel(invalidLabels.Level(string(c.ID()), label)).
			Err(err).
			Str("label", label).
			Str("value", val).
			Msg(messages.invalid)

		return defaultHookTimeout
	}

	clog.Debug().
		Str("label", label).
		Int("minutes", minutes).
		Msg(messages.retrieved)

	return minutes
}

// getLifecycleID parses and validates a lifecycle ID (UID or GID) from labels.
//
// Parameters:
//   - label: The label key to retrieve the value from.
//   - idType: The type of ID ("UID" or "GID") for logging purposes.
//
// Returns:
//   - int: ID value if set and valid.
//   - bool: True if label is present and valid, false otherwise.
func (c *Container) getLifecycleID(label, idType string) (int, bool) {
	clogVal := c.Logger().With().
		Str("container", c.Name()).
		Logger()
	clog := &clogVal
	rawString, ok := c.getLabelValue(label)

	if !ok {
		clog.Debug().
			Str("label", label).
			Msg(fmt.Sprintf("Lifecycle %s label not set", idType))

		return 0, false
	}

	// Parse ID value.
	parsedID, err := strconv.Atoi(rawString)
	if err != nil {
		clog.WithLevel(invalidLabels.Level(string(c.ID()), label)).
			Err(err).
			Str("label", label).
			Str("value", rawString).
			Msg(fmt.Sprintf("Invalid lifecycle %s value: not a valid integer", idType))

		return 0, false
	}

	// Validate ID range (must be non-negative and within reasonable bounds).
	if parsedID < 0 {
		clog.WithLevel(invalidLabels.Level(string(c.ID()), label)).
			Str("label", label).
			Str("value", rawString).
			Str("id_type", idType).
			Int("id", parsedID).
			Msg(fmt.Sprintf("Invalid lifecycle %s value: must be non-negative", idType))

		return 0, false
	}

	if parsedID > labels.MaxLifecycleID {
		clog.WithLevel(invalidLabels.Level(string(c.ID()), label)).
			Str("label", label).
			Str("value", rawString).
			Str("id_type", idType).
			Int("id", parsedID).
			Int("max", labels.MaxLifecycleID).
			Msg(fmt.Sprintf("Invalid lifecycle %s value: exceeds maximum reasonable value", idType))

		return 0, false
	}

	clog.Debug().
		Str("label", label).
		Str("id_type", idType).
		Int("id", parsedID).
		Msg("Retrieved lifecycle " + idType)

	return parsedID, true
}

// LifecycleUser returns the user lifecycle hooks run as, in the form Docker's
// exec takes.
//
// A lifecycle UID or GID label with a valid ID overrides its default, while an
// invalid label logs a warning once per container and label. A UID or GID
// greater than 0 then replaces that part of the container's configured user
// while the other part stays as configured.
//
// Parameters:
//   - defaultUID: UID used when the UID label is unset or invalid. A UID of 0
//     keeps the configured one.
//   - defaultGID: GID used when the GID label is unset or invalid. A GID of 0
//     keeps the configured one.
//
// Returns:
//   - string: The exec user, such as "1000:1000". It is empty when neither ID
//     is greater than 0, so the hooks run as the configured user.
func (c *Container) LifecycleUser(defaultUID, defaultGID int) string {
	uid, gid := defaultUID, defaultGID

	if labelUID, ok := c.getLifecycleID(labels.LifecycleUID, "UID"); ok {
		uid = labelUID
	}

	if labelGID, ok := c.getLifecycleID(labels.LifecycleGID, "GID"); ok {
		gid = labelGID
	}

	if uid <= 0 && gid <= 0 {
		return ""
	}

	// A GID alone keeps the configured user, since Docker runs an exec whose
	// user part is empty as root.
	var configured string
	if info := c.ContainerInfo(); info != nil && info.Config != nil {
		configured = info.Config.User
	}

	user, group, _ := strings.Cut(configured, ":")

	if uid > 0 {
		user = strconv.Itoa(uid)
	}

	if gid > 0 {
		group = strconv.Itoa(gid)
	}

	if group == "" {
		return user
	}

	return user + ":" + group
}

// Enabled checks if Watchtower should manage the container.
//
// Returns:
//   - bool: True if enabled, false otherwise.
//   - bool: True if label is set and valid, false if absent or invalid.
func (c *Container) Enabled() (bool, bool) {
	clogVal := c.Logger().With().
		Str("container", c.Name()).
		Logger()
	clog := &clogVal
	rawBool, ok := c.getLabelValue(labels.Enable)

	// Label not set, return default.
	if !ok {
		clog.Debug().
			Str("label", labels.Enable).
			Msg("Enable label not set")

		return false, false
	}

	// Parse enable label value.
	parsedBool, err := strconv.ParseBool(rawBool)
	if err != nil {
		clog.WithLevel(invalidLabels.Level(string(c.ID()), labels.Enable)).
			Err(err).
			Str("label", labels.Enable).
			Str("value", rawBool).
			Msg("Invalid enable label value")

		return false, false
	}

	clog.Debug().
		Str("label", labels.Enable).
		Bool("value", parsedBool).
		Msg("Retrieved enable status")

	return parsedBool, true
}

// GetLabel retrieves the value of an arbitrary container label.
//
// It returns the label value and true if the label is present, or an empty
// string and false if the label is absent.
//
// Parameters:
//   - label: Docker label key to look up.
//
// Returns:
//   - string: Label value if present.
//   - bool: True if label exists, false otherwise.
func (c *Container) GetLabel(label string) (string, bool) {
	return c.getLabelValue(label)
}

// IsMonitorOnly determines if the container is monitor-only.
//
// It uses Policy.MonitorOnly and label precedence.
//
// Parameters:
//   - policy: Update policy.
//
// Returns:
//   - bool: True if monitor-only, false otherwise.
func (c *Container) IsMonitorOnly(policy updateConfig.Policy) bool {
	return c.getContainerOrGlobalBool(policy.MonitorOnly, labels.MonitorOnly, policy.LabelPrecedence)
}

// IsCleanupEnabled reports whether an update of the container removes the
// image it ran before.
//
// The cleanup label and the cleanup configuration option decide it together,
// with label precedence applied. The option alone decides it for a Watchtower
// container.
//
// Parameters:
//   - policy: Update policy.
//
// Returns:
//   - bool: True when the old image is removed.
func (c *Container) IsCleanupEnabled(policy updateConfig.Policy) bool {
	if c.IsWatchtower() {
		return policy.Cleanup
	}

	return c.getContainerOrGlobalBool(policy.Cleanup, labels.Cleanup, policy.LabelPrecedence)
}

// IsIncludedWhenStopped reports whether updates cover the container while it
// is stopped.
//
// The include-stopped label and the include-stopped configuration option
// decide it together, with label precedence applied.
//
// Parameters:
//   - includeStopped: The include-stopped configuration option.
//   - labelPrecedence: The label-take-precedence configuration option.
//
// Returns:
//   - bool: True when updates cover the stopped container.
func (c *Container) IsIncludedWhenStopped(includeStopped, labelPrecedence bool) bool {
	return c.getContainerOrGlobalBool(includeStopped, labels.IncludeStopped, labelPrecedence)
}

// IsRevivedWhenStopped reports whether an update starts the container's
// replacement although the container was stopped.
//
// The revive-stopped label and the revive-stopped configuration option decide
// it together, with label precedence applied.
//
// Parameters:
//   - reviveStopped: The revive-stopped configuration option.
//   - labelPrecedence: The label-take-precedence configuration option.
//
// Returns:
//   - bool: True when the replacement of the stopped container is started.
func (c *Container) IsRevivedWhenStopped(reviveStopped, labelPrecedence bool) bool {
	return c.getContainerOrGlobalBool(reviveStopped, labels.ReviveStopped, labelPrecedence)
}

// IsNoPull determines if image pulls should be skipped.
//
// It uses Policy.NoPull and label precedence.
//
// Parameters:
//   - policy: Update policy.
//
// Returns:
//   - bool: True if no-pull, false otherwise.
func (c *Container) IsNoPull(policy updateConfig.Policy) bool {
	return c.getContainerOrGlobalBool(policy.NoPull, labels.NoPull, policy.LabelPrecedence)
}

// RequiresImageSignature reports whether an update of the container needs an
// image that a rule of the image signature policy covers.
//
// The label and the require-image-signature option combine by label
// precedence.
//
// Parameters:
//   - policy: Update policy.
//
// Returns:
//   - bool: True when an image without a rule is refused.
func (c *Container) RequiresImageSignature(policy updateConfig.Policy) bool {
	return c.getContainerOrGlobalBool(policy.RequireImageSignature, labels.RequireImageSignature, policy.LabelPrecedence)
}

// AllowsUpdateOnStart reports whether Watchtower may update the container
// when it first starts.
//
// It may unless the container's update-on-container-start label is false. An
// invalid label value counts as unset.
//
// Returns:
//   - bool: False when the label opts the container out.
func (c *Container) AllowsUpdateOnStart() bool {
	// The label decides alone, since it can only opt a container out.
	return c.getContainerOrGlobalBool(true, labels.UpdateOnContainerStart, true)
}

// Schedule returns the cron expression of the container's schedule label.
//
// An invalid expression counts as unset. The first read of one warns, while
// later reads log it at debug.
//
// Returns:
//   - string: The expression without the spaces and quotes around it. Empty
//     when the label is unset, empty, or invalid.
func (c *Container) Schedule() string {
	value := scheduleConfig.Normalize(c.getLabelValueOrEmpty(labels.Schedule))
	if value == "" {
		return ""
	}

	_, err := scheduleConfig.Parse(value)
	if err != nil {
		c.Logger().WithLevel(invalidLabels.Level(string(c.ID()), labels.Schedule)).
			Err(err).
			Str("container", c.Name()).
			Str("label", labels.Schedule).
			Str("value", value).
			Msg(logging.InvalidScheduleLabel)

		return ""
	}

	return value
}

// NotificationLevel returns the notifications level that the container's
// labels set.
//
// A notify label of false turns notifications about the container off, which
// the level [zerolog.Disabled] reports. Otherwise the notifications-level
// label sets the level. A notify label of true without that label sets
// [zerolog.InfoLevel]. A label that cannot be parsed counts as unset.
//
// Returns:
//   - zerolog.Level: The lowest level at which Watchtower notifies about the
//     container.
//   - bool: False when the labels don't set a level, so the
//     notifications-level configuration option applies.
//   - func(): Logs each label value that cannot be parsed. The first read of
//     one warns, while later reads log it at debug. The caller runs it after
//     it has applied the level, which decides whether the warning notifies.
func (c *Container) NotificationLevel() (zerolog.Level, bool, func()) {
	var invalid []func()

	// reject keeps the log line about a label value that cannot be parsed.
	reject := func(label, value, message string, err error) {
		invalid = append(invalid, func() {
			c.Logger().WithLevel(invalidLabels.Level(string(c.ID()), label)).
				Err(err).
				Str("container", c.Name()).
				Str("label", label).
				Str("value", value).
				Msg(message)
		})
	}

	logInvalid := func() {
		for _, log := range invalid {
			log()
		}
	}

	var (
		level zerolog.Level
		set   bool
	)

	if raw, ok := c.getLabelValue(labels.Notify); ok {
		enabled, err := strconv.ParseBool(strings.TrimSpace(raw))

		switch {
		case err != nil:
			reject(labels.Notify, raw, logging.InvalidNotifyLabel, err)
		case !enabled:
			return zerolog.Disabled, true, logInvalid
		default:
			level, set = zerolog.InfoLevel, true
		}
	}

	if raw := strings.TrimSpace(c.getLabelValueOrEmpty(labels.NotificationsLevel)); raw != "" {
		own, err := logging.ParseLevel(raw)
		if err == nil {
			return own, true, logInvalid
		}

		reject(labels.NotificationsLevel, raw, logging.InvalidNotificationsLevelLabel, err)
	}

	return level, set, logInvalid
}

// IsChangelogEnabled reports whether the changelog notification line and the
// versioned release link are enabled for this container.
//
// It uses Policy.EnableChangelog and label precedence, with the same two
// sources no-pull uses. A changelog-url label is a value, not a switch, so it
// never enables the feature on its own.
// A user who authorizes the extra
// registry request must say so explicitly.
//
// Parameters:
//   - policy: Update policy.
//
// Returns:
//   - bool: True when the changelog feature is enabled.
func (c *Container) IsChangelogEnabled(policy updateConfig.Policy) bool {
	return c.getContainerOrGlobalBool(
		policy.EnableChangelog,
		labels.EnableChangelog,
		policy.LabelPrecedence,
	)
}

// CooldownDelay returns the effective cooldown delay for this container.
//
// If the container has the cooldown-delay label set, its value is used (parsed
// as a duration string). Otherwise, the global CooldownDelay from the policy
// is used. Setting the label to "0" disables cooldown for this container.
//
// Parameters:
//   - policy: Update policy.
//
// Returns:
//   - time.Duration: Effective cooldown delay for this container.
func (c *Container) CooldownDelay(policy updateConfig.Policy) time.Duration {
	labelVal, ok := c.getLabelValue(labels.CooldownDelay)
	if !ok {
		// No label set — use global value.
		return policy.CooldownDelay
	}

	if labelVal == "" {
		// Label present but empty — use global value.
		return policy.CooldownDelay
	}

	parsed, err := units.ParseDuration(labelVal)
	if err != nil {
		c.Logger().WithLevel(invalidLabels.Level(string(c.ID()), labels.CooldownDelay)).
			Err(err).
			Str("container", c.Name()).
			Str("label", labels.CooldownDelay).
			Str("value", labelVal).
			Msg("Failed to parse cooldown-delay label, using global value")

		return policy.CooldownDelay
	}

	c.Logger().Debug().
		Str("container", c.Name()).
		Str("label", labels.CooldownDelay).
		Str("value", labelVal).
		Dur("duration", parsed).
		Msg("Parsed cooldown-delay label")

	return parsed
}

// Scope retrieves the monitoring scope from labels.
//
// Returns:
//   - string: Scope value if set, empty otherwise.
//   - bool: True if label is set, false if absent.
func (c *Container) Scope() (string, bool) {
	clogVal := c.Logger().With().
		Str("container", c.Name()).
		Logger()
	clog := &clogVal
	rawString, ok := c.getLabelValue(labels.Scope)

	if !ok {
		clog.Debug().
			Str("label", labels.Scope).
			Msg("Scope label not set")

		return "", false
	}

	clog.Debug().
		Str("label", labels.Scope).
		Str("value", rawString).
		Msg("Retrieved scope")

	return rawString, true
}

// NormalizedScope returns the container's scope, or [labels.NoScope] when its
// scope label is unset or empty.
//
// Returns:
//   - string: The container's scope.
func (c *Container) NormalizedScope() string {
	scope, _ := c.Scope()

	return labels.NormalizeScope(scope)
}

// GetContainerChain returns the container chain label value.
//
// A chain the image supplies counts as absent.
//
// Returns:
//   - string: The label value or empty if absent.
//   - bool: True if the label is present, false otherwise.
func (c *Container) GetContainerChain() (string, bool) {
	return c.recordedLabelValue(c.ContainerInfo(), labels.ContainerChain)
}

// ChainIDs returns the IDs in the container's chain label, which name the
// Watchtower instances a self-update replaced with this container.
//
// Each ID is trimmed of surrounding whitespace, and empty entries are left out.
//
// Returns:
//   - []ContainerID: The replaced instances, oldest first, or nil without a chain.
func (c *Container) ChainIDs() []ContainerID {
	chain, _ := c.GetContainerChain()

	var ids []ContainerID

	for id := range strings.SplitSeq(chain, ",") {
		if id = strings.TrimSpace(id); id != "" {
			ids = append(ids, ContainerID(id))
		}
	}

	return ids
}

// SuccessorChain returns the container chain label value for a container that
// replaces this one in a self-update.
//
// The value is this container's chain followed by its own ID.
//
// Returns:
//   - string: The comma-separated IDs of the instances the successor replaces.
func (c *Container) SuccessorChain() string {
	chain, _ := c.GetContainerChain()
	if chain == "" {
		return string(c.ID())
	}

	return chain + "," + string(c.ID())
}

// KeptVolumes returns the anonymous volumes that recreations of the container
// mounted by name.
//
// It leaves out a recorded volume that the container does not mount by that
// name at that destination. It also leaves out a volume that the host config
// of the container names somewhere else or in another form, since a
// recreation that does not keep the volume would still mount it there by
// name. A record the image supplies counts as empty. So does an unreadable
// record and any record of a container whose image labels are unknown, and the
// method logs both at debug level.
//
// Returns:
//   - []KeptVolume: The volumes the kept-volumes label records, empty when it
//     records none.
func (c *Container) KeptVolumes() []KeptVolume {
	info := c.ContainerInfo()

	value, _ := c.recordedLabelValue(info, labels.KeptVolumes)
	if value == "" {
		return nil
	}

	// A record from the image could release a named volume, whose data the
	// removal of the container would then delete.
	if !c.imageLabelsKnown() {
		c.Logger().Debug().
			Str("container", c.Name()).
			Str("label", labels.KeptVolumes).
			Msg("Ignoring record of kept volumes, since the image's labels are unknown")

		return nil
	}

	var record []KeptVolume

	err := json.Unmarshal([]byte(value), &record)
	if err != nil {
		c.Logger().Debug().
			Err(err).
			Str("container", c.Name()).
			Str("label", labels.KeptVolumes).
			Msg("Ignoring unreadable record of kept volumes")

		return nil
	}

	if info.HostConfig == nil {
		return nil
	}

	// Trust only a recorded volume that the container mounts by that name at
	// that destination, since anyone who creates the container can set the
	// label.
	mounted := make(map[[2]string]bool)

	for _, point := range info.Mounts {
		if point.Type == dockerMount.TypeVolume && point.Name != "" {
			mounted[[2]string{point.Name, path.Clean(point.Destination)}] = true
		}
	}

	declared := make(map[string][]volumeDeclaration)

	for _, bind := range info.HostConfig.Binds {
		if parsed, ok := ParseBind(bind); ok {
			declared[parsed.Source] = append(declared[parsed.Source],
				volumeDeclaration{destination: path.Clean(parsed.Destination), mount: false})
		}
	}

	for _, declaredMount := range info.HostConfig.Mounts {
		if declaredMount.Type == dockerMount.TypeVolume && declaredMount.Source != "" {
			declared[declaredMount.Source] = append(declared[declaredMount.Source],
				volumeDeclaration{destination: path.Clean(declaredMount.Target), mount: true})
		}
	}

	return slices.DeleteFunc(record, func(volume KeptVolume) bool {
		return !mounted[[2]string{volume.Volume, path.Clean(volume.Destination)}] ||
			!releasedOnRestore(volume, declared[volume.Volume])
	})
}

// IsWatchtower identifies if this is the Watchtower container.
//
// Returns:
//   - bool: True if watchtower label is "true", false otherwise.
func (c *Container) IsWatchtower() bool {
	info := c.ContainerInfo()
	if info == nil || info.Config == nil {
		return false
	}

	return containsWatchtowerLabel(info.Config.Labels)
}

// IsWatchtowerInstance reports whether the container runs a Watchtower
// instance.
//
// An ephemeral orchestrator runs from the Watchtower image and so carries its
// label, but it only hands a self-update over to the replacement and exits.
//
// Returns:
//   - bool: True for a Watchtower container that is not an ephemeral
//     orchestrator.
func (c *Container) IsWatchtowerInstance() bool {
	return c.IsWatchtower() && !c.IsEphemeralOrchestrator()
}

// IsOneOff reports whether the container is a run of a Docker Engine job or comes
// from docker compose run.
//
// Watchtower leaves such a container alone, because recreating it would run the
// command again and discard the exit status and logs of a finished run.
//
// Returns:
//   - bool: True when the container has the engine's job label or Compose's
//     one-off label.
func (c *Container) IsOneOff() bool {
	info := c.ContainerInfo()
	if info == nil || info.Config == nil {
		return false
	}

	_, isJobRun := info.Config.Labels[labels.JobID]

	return isJobRun || composeLabels.IsOneOff(info.Config.Labels)
}

// IsEphemeralOrchestrator reports whether the container is the ephemeral
// orchestrator of a self-update.
//
// Returns:
//   - bool: True when the ephemeral orchestrator label is "true" and the name
//     is one a self-update gives an orchestrator.
func (c *Container) IsEphemeralOrchestrator() bool {
	// An image can supply the label but can't choose the container's name.
	return c.getLabelValueOrEmpty(labels.EphemeralOrchestrator) == "true" && strings.HasPrefix(c.Name(), orchestratorPrefix)
}

// StopSignal returns the custom stop signal from labels or HostConfig.
//
// Returns:
//   - string: Signal value, defaulting to "SIGTERM" if unset.
func (c *Container) StopSignal() string {
	info := c.ContainerInfo()

	clogVal := c.Logger().With().
		Str("container", c.Name()).
		Logger()
	clog := &clogVal

	// Check label first
	signal := c.getLabelValueOrEmpty(labels.StopSignal)
	if signal != "" {
		clog.Debug().
			Str("label", labels.StopSignal).
			Str("signal", signal).
			Msg("Retrieved stop signal from label")

		return signal
	}

	// Check Config
	if info != nil && info.Config != nil &&
		info.Config.StopSignal != "" {
		signal = info.Config.StopSignal
		clog.Debug().
			Str("signal", signal).
			Msg("Retrieved stop signal from Config")

		return signal
	}

	// Default to SIGTERM
	clog.Debug().Msg("Stop signal not set, using default SIGTERM")

	return defaultStopSignal
}

// StopTimeout returns how long a stop waits for the container to exit before
// killing it.
//
// A stop timeout of 0 or more set on the container itself, such as with
// docker run --stop-timeout, takes precedence. Otherwise the stop waits for
// fallback. A container stop timeout of -1, which tells Docker to wait
// indefinitely, also uses fallback, so a stop always ends. A container stop
// timeout too long for a [time.Duration] saturates at the longest duration.
//
// Parameters:
//   - fallback: How long to wait when the container sets no usable stop timeout.
//
// Returns:
//   - time.Duration: How long the stop waits.
func (c *Container) StopTimeout(fallback time.Duration) time.Duration {
	info := c.ContainerInfo()

	clogVal := c.Logger().With().
		Str("container", c.Name()).
		Logger()
	clog := &clogVal

	if info == nil || info.Config == nil || info.Config.StopTimeout == nil {
		clog.Debug().Msg("Stop timeout not set in container config")

		return fallback
	}

	timeout := *info.Config.StopTimeout
	clog.Debug().
		Int("timeout", timeout).
		Msg("Retrieved stop timeout from Config")

	if timeout < 0 {
		return fallback
	}

	if int64(timeout) > math.MaxInt64/int64(time.Second) {
		return math.MaxInt64
	}

	return time.Duration(timeout) * time.Second
}

// containsWatchtowerLabel checks if the container is Watchtower.
//
// Parameters:
//   - containerLabels: Label map to check.
//
// Returns:
//   - bool: True if watchtower label is "true", false otherwise.
func containsWatchtowerLabel(containerLabels map[string]string) bool {
	if containerLabels == nil {
		return false
	}

	val, ok := containerLabels[labels.Watchtower]

	return ok && val == "true"
}

// releasedOnRestore reports whether a recreation that does not keep a volume
// mounts it anonymously everywhere the container names it.
//
// That recreation rewrites the binds at the recorded destination for a bind or
// a volume, and the volume mounts there for a mount.
//
// Parameters:
//   - volume: The recorded volume.
//   - declarations: Every place the container's host config names the volume.
//
// Returns:
//   - bool: True when every declaration is one the recreation rewrites.
func releasedOnRestore(volume KeptVolume, declarations []volumeDeclaration) bool {
	var mount bool

	switch volume.Form {
	case KeptAsBind, KeptAsVolume:
		mount = false
	case KeptAsMount:
		mount = true
	default:
		return false
	}

	destination := path.Clean(volume.Destination)

	for _, declaration := range declarations {
		if declaration.destination != destination || declaration.mount != mount {
			return false
		}
	}

	return len(declarations) > 0
}

// parseHookTimeout parses a lifecycle hook timeout label value in minutes.
//
// A value too long to express as a [time.Duration], about 292 years, is
// rejected, since converting it to a duration would overflow.
//
// Parameters:
//   - value: The label value.
//
// Returns:
//   - int: The timeout in minutes, where 0 means no timeout.
//   - error: Non-nil when value is not a whole number of 0 or more, or is too
//     long for a duration.
func parseHookTimeout(value string) (int, error) {
	minutes, err := strconv.Atoi(value)
	if err != nil {
		return 0, fmt.Errorf("%w: %w", errInvalidHookTimeout, err)
	}

	if minutes < 0 {
		return 0, fmt.Errorf("%w: got %d", errInvalidHookTimeout, minutes)
	}

	if int64(minutes) > math.MaxInt64/int64(time.Minute) {
		return 0, fmt.Errorf("%w: %d minutes is too long for a timeout", errInvalidHookTimeout, minutes)
	}

	return minutes, nil
}

// getRawLabelValue retrieves a raw label value.
//
// Parameters:
//   - label: The label key to retrieve the value from.
//
// Returns:
//   - string: Label value if present.
//   - bool: True if label exists and is accessible, false otherwise.
func (c *Container) getRawLabelValue(label string) (string, bool) {
	return labelValue(c.ContainerInfo(), label)
}

// labelValue retrieves a raw label value from inspect data.
//
// Parameters:
//   - info: Inspect data, or nil.
//   - label: The label key to retrieve the value from.
//
// Returns:
//   - string: Label value if present.
//   - bool: True if label exists and is accessible, false otherwise.
func labelValue(info *dockerContainer.InspectResponse, label string) (string, bool) {
	if info == nil || info.Config == nil || info.Config.Labels == nil {
		return "", false
	}

	val, ok := info.Config.Labels[label]

	return val, ok
}

// recordedLabelValue returns the value of a label in which Watchtower records
// something about a container it creates.
//
// A value the image supplies counts as absent. When the image's labels are
// unknown, the value is returned and the caller decides whether to trust it.
//
// Parameters:
//   - info: The container's inspect data, or nil. A caller that holds c.mu
//     passes the field.
//   - label: The label key to retrieve the value from.
//
// Returns:
//   - string: Label value if present.
//   - bool: True if the label is present and not from the image, false otherwise.
func (c *Container) recordedLabelValue(info *dockerContainer.InspectResponse, label string) (string, bool) {
	value, ok := labelValue(info, label)
	if !ok {
		return "", false
	}

	// A container inherits its image's labels, so an equal value says nothing
	// about who wrote it.
	if c.imageLabelsKnown() {
		imageValue, supplied := c.imageInfo.Config.Labels[label]
		if supplied && imageValue == value {
			return "", false
		}
	}

	return value, true
}

// imageLabelsKnown reports whether the image's labels were read.
//
// Returns:
//   - bool: False when the image could not be inspected or Docker returned it
//     without a config.
func (c *Container) imageLabelsKnown() bool {
	return c.imageInfo != nil && c.imageInfo.Config != nil
}

// getLabelValueOrEmpty retrieves a label's value or empty string.
//
// Returns:
//   - string: Label value or empty if absent.
func (c *Container) getLabelValueOrEmpty(label string) string {
	val, ok := c.getRawLabelValue(label)
	if !ok {
		return ""
	}

	return val
}

// getLabelValue fetches a label's value and presence.
//
// Returns:
//   - string: Label value if present.
//   - bool: True if label exists, false otherwise.
func (c *Container) getLabelValue(label string) (string, bool) {
	val, ok := c.getRawLabelValue(label)
	if !ok {
		return "", false
	}

	return val, true
}

// getBoolLabelValue parses a label as a boolean.
//
// Returns:
//   - bool: Parsed value if valid.
//   - error: Non-nil if parsing fails or label is absent, nil on success.
func (c *Container) getBoolLabelValue(label string) (bool, error) {
	strVal, ok := c.getRawLabelValue(label)
	if !ok {
		return false, errLabelNotFound
	}

	// Treat empty string as false to handle cases where label is explicitly set to empty
	if strVal == "" {
		return false, nil
	}

	value, err := strconv.ParseBool(strVal)
	if err != nil {
		return false, fmt.Errorf("%w: %s=%q", err, label, strVal)
	}

	return value, nil
}

// getContainerOrGlobalBool resolves a boolean from label or global setting.
//
// It respects label precedence if set.
//
// Parameters:
//   - globalVal: Global boolean value.
//   - label: Label to check.
//   - contPrecedence: Whether container label takes precedence.
//
// Returns:
//   - bool: Resolved boolean value.
func (c *Container) getContainerOrGlobalBool(
	globalVal bool,
	label string,
	contPrecedence bool,
) bool {
	clogVal := c.Logger().With().
		Str("container", c.Name()).
		Logger()
	clog := &clogVal

	// Fetch container-specific value.
	contVal, err := c.getBoolLabelValue(label)
	if err != nil {
		if !errors.Is(err, errLabelNotFound) {
			clog.WithLevel(invalidLabels.Level(string(c.ID()), label)).
				Err(err).
				Str("label", label).
				Msg("Failed to parse label value")
		}

		clog.Debug().
			Str("label", label).
			Bool("global_val", globalVal).
			Msg("Using global value due to label absence or error")

		return globalVal
	}

	// Apply container precedence if set.
	if contPrecedence {
		clog.Debug().
			Str("label", label).
			Bool("cont_val", contVal).
			Str("precedence", "container").
			Msg("Using container label value with precedence")

		return contVal
	}

	// Combine values if no precedence.
	result := contVal || globalVal
	clog.Debug().
		Str("label", label).
		Bool("cont_val", contVal).
		Bool("global_val", globalVal).
		Bool("result", result).
		Msg("Combined container and global values")

	return result
}

// SetLabel sets a container config label used on the next create.
//
// Parameters:
//   - key: Label key.
//   - value: Label value.
//
// Returns:
//   - none.
func (c *Container) SetLabel(key, value string) {
	if c == nil || key == "" {
		return
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	if c.containerInfo == nil || c.containerInfo.Config == nil {
		return
	}

	c.replaceInspectLocked(func(info *dockerContainer.InspectResponse) {
		labels := maps.Clone(info.Config.Labels)
		if labels == nil {
			labels = make(map[string]string, 1)
		}

		labels[key] = value
		info.Config.Labels = labels
	})
}

// DeleteLabel removes a container config label used on the next create.
//
// Parameters:
//   - key: Label key.
//
// Returns:
//   - none.
func (c *Container) DeleteLabel(key string) {
	if c == nil || key == "" {
		return
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	if c.containerInfo == nil || c.containerInfo.Config == nil {
		return
	}

	if _, ok := c.containerInfo.Config.Labels[key]; !ok {
		return
	}

	c.replaceInspectLocked(func(info *dockerContainer.InspectResponse) {
		labels := maps.Clone(info.Config.Labels)
		delete(labels, key)
		info.Config.Labels = labels
	})
}

// IsSuperseded reports whether a container is a Watchtower instance that a
// self-update renamed with the "watchtower-old-" prefix to replace it.
//
// An interrupted self-update can leave such a container without a replacement.
//
// Parameters:
//   - container: The running Watchtower container, or nil when it was not inspected.
//
// Returns:
//   - bool: True when a self-update renamed the container. False for nil.
func IsSuperseded(container *Container) bool {
	// A self-update writes the container chain label only into the
	// replacement's configuration, and Docker cannot change a container's
	// labels afterwards. So a container's own chain never lists its own ID.
	// The name is the mark a self-update leaves on the instance it replaces.
	return container != nil && IsOldContainer(container.Name())
}

// IsOrphanedReplacement reports whether a container counts as a replacement
// that an interrupted self-update left stopped.
//
// Any Watchtower instance in the created state counts when it is in the given
// scope or its chain label names the current container, unless it is the
// current container or a renamed predecessor. One scope runs one Watchtower
// instance, so such a container is never a separate instance to keep. A
// replacement of the current container counts whatever its scope label, since
// the configured scope can differ from that label. An empty scope is the scope
// "none".
//
// A replacement of the current container also counts once it has exited, unless
// the "no" restart policy keeps it stopped. When the daemon restarts both
// containers, the current one can take the published port first and keep its
// replacement from starting.
//
// Parameters:
//   - candidate: The container to check.
//   - currentID: ID of the running Watchtower container.
//   - scope: Scope the replacement must be in.
//
// Returns:
//   - bool: True when the candidate is an orphaned replacement.
func IsOrphanedReplacement(candidate *Container, currentID ContainerID, scope string) bool {
	if !candidate.IsWatchtowerInstance() || candidate.ID() == currentID || IsOldContainer(candidate.Name()) {
		return false
	}

	if slices.Contains(candidate.ChainIDs(), currentID) {
		return candidate.IsCreated() || (candidate.IsStopped() && candidate.RestartsAutomatically())
	}

	return candidate.IsCreated() && candidate.NormalizedScope() == labels.NormalizeScope(scope)
}
