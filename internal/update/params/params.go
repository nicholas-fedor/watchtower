package params

import (
	"math"
	"time"

	"github.com/nicholas-fedor/watchtower/internal/container"
	"github.com/nicholas-fedor/watchtower/internal/container/filters"
	"github.com/nicholas-fedor/watchtower/internal/observability/events"
	dockerConfig "github.com/nicholas-fedor/watchtower/internal/settings/config/docker"
	gitConfig "github.com/nicholas-fedor/watchtower/internal/settings/config/git"
	registryConfig "github.com/nicholas-fedor/watchtower/internal/settings/config/registry"
	updateConfig "github.com/nicholas-fedor/watchtower/internal/settings/config/update"
)

// Params holds the settings that one update run applies to the containers it checks.
type Params struct {
	Filter              filters.Filter                  // Container filter.
	Target              func(*container.Container) bool // Selects the monitored containers to check. Nil checks them all.
	ComposeProjects     map[string]string               // Compose project name to directory inside Watchtower.
	CurrentContainerID  container.ContainerID           // ID of the current container being updated.
	Scope               string                          // Scope this instance runs in, empty for no scope.
	Git                 gitConfig.Defaults              // Credential-free Git association settings.
	Registry            registryConfig.Registry         // Settings for registry requests.
	Docker              dockerConfig.Docker             // Docker connection settings.
	updateConfig.Policy                                 // Settings that a container's labels can override.
	Timeout             time.Duration                   // Container stop timeout before a forced kill.
	PullFailureDelay    time.Duration                   // Delay after a failed self-update pull in run-once mode.
	LifecycleUID        int                             // Default UID for lifecycle hooks.
	LifecycleGID        int                             // Default GID for lifecycle hooks.
	DiskSpaceMax        int64                           // Block session when Docker image usage reaches this many bytes. Zero disables the block gate.
	DiskSpaceWarn       int64                           // Warn when Docker image usage reaches this many bytes. Zero disables the warning.
	GitTimeout          time.Duration                   // Git network timeout.
	NoRestart           bool                            // Skip restarts if true.
	IncludeStopped      bool                            // Include created and exited containers in updates if true.
	ReviveStopped       bool                            // Start stopped containers after update if true.
	LifecycleHooks      bool                            // Enable lifecycle hooks if true.
	RollingRestart      bool                            // Use rolling restart if true.
	RunOnce             bool                            // Run once mode if true.
	UseComposeDependsOn bool                            // Enable Docker Compose depends_on label processing.
	SkipSelfUpdate      bool                            // Skip Watchtower self-update if true.
	EphemeralSelfUpdate bool                            // Use ephemeral container for self-update if true.
	LabelEnable         bool                            // Require enable label for monitoring.
	GitComposeStash     bool                            // Keep local Compose project files when checking out a new commit.
	ContainerSchedules  bool                            // Schedule labels replace the schedule if true.
}

// Bounds for Docker calls that run detached from the update's cancellation.
const (
	// detachedCallBudget is the time a detached Docker call gets beyond the
	// container stop timeout.
	detachedCallBudget = 30 * time.Second

	// minCreateStartTimeout is the shortest bound for creating and starting
	// a replacement container, which can be slow on busy hosts.
	minCreateStartTimeout = 5 * time.Minute
)

// DetachedTimeout returns the bound for Docker calls that run detached from the
// update session, such as restoring a container after a failed update or
// removing old images.
//
// The bound is the container stop timeout plus 30 seconds. A detached stop can
// then wait out the stop timeout and still leave time for the calls after it.
// A negative stop timeout counts as zero, and the bound saturates at the longest
// duration rather than overflowing.
//
// Returns:
//   - time.Duration: The bound for detached Docker calls.
func (p Params) DetachedTimeout() time.Duration {
	return detachedBound(p.Timeout)
}

// CreateStartTimeout returns the bound for creating and starting a
// replacement container detached from the update's cancellation.
//
// The create and start calls can be slow on busy hosts, so they get the longer
// of 5 minutes and [Params.DetachedTimeout].
//
// Returns:
//   - time.Duration: The bound for the create and start calls.
func (p Params) CreateStartTimeout() time.Duration {
	return max(p.DetachedTimeout(), minCreateStartTimeout)
}

// DetachedStopTimeout returns the bound for detached Docker calls that stop
// container c, such as removing a failed replacement.
//
// A stop timeout set on c takes precedence over the configured one, so the stop
// can wait longer than [Params.DetachedTimeout] allows for. The bound is
// the longer of the two stop timeouts plus 30 seconds, so it is never shorter
// than [Params.DetachedTimeout].
//
// Parameters:
//   - c: The container the detached calls stop.
//
// Returns:
//   - time.Duration: The bound for the detached calls.
func (p Params) DetachedStopTimeout(c *container.Container) time.Duration {
	return detachedBound(max(p.Timeout, c.StopTimeout(p.Timeout)))
}

// AllowsRecreate reports whether the session may recreate the container.
//
// The session recreates no Watchtower container except for its self-update,
// which needs self-updates turned on and never runs in a run-once session. The
// container must also run this instance. The sessions of a host binary, which
// has no container, recreate no Watchtower container.
//
// Parameters:
//   - c: The container to recreate.
//
// Returns:
//   - bool: True when the session may recreate the container.
func (p Params) AllowsRecreate(c *container.Container) bool {
	if !c.IsWatchtower() {
		return true
	}

	// A run-once instance exits after its session, so it never hands over to
	// a replacement.
	return !p.SkipSelfUpdate && !p.RunOnce && p.IsOwnWatchtower(c)
}

// StartsReplacement reports whether the session starts the replacement of a
// container.
//
// A replacement starts when its container was running, when an earlier session
// left the container stopped, or when the revive-stopped configuration option
// or label applies to the container. A container recreated because of another
// container keeps its state, since revive-stopped applies to containers with an
// update of their own. The no-restart configuration option leaves every
// replacement stopped except Watchtower's own.
//
// Parameters:
//   - c: The container that the replacement takes over from.
//
// Returns:
//   - bool: True when the session starts the replacement.
func (p Params) StartsReplacement(c *container.Container) bool {
	if p.NoRestart && !c.IsWatchtower() {
		return false
	}

	return c.IsRunning() || c.IsLeftStopped() ||
		(!c.RestartsForAnother() && c.IsRevivedWhenStopped(p.ReviveStopped, p.LabelPrecedence))
}

// ChecksImage reports whether the session checks the container's image for an
// update.
//
// The session checks every container it may recreate. A run-once session
// that doesn't skip self-updates also checks its own Watchtower container.
// Its report then shows a newer Watchtower image. A failed check of that
// image delays its exit.
//
// Parameters:
//   - c: The container to check.
//
// Returns:
//   - bool: True when the session checks the container's image.
func (p Params) ChecksImage(c *container.Container) bool {
	return !c.IsWatchtower() || (!p.SkipSelfUpdate && p.IsOwnWatchtower(c))
}

// Targets reports whether the session checks the monitored container for an
// update.
//
// A monitored container that the session does not target keeps its place in
// the session. It still restarts when a container it depends on does.
//
// Parameters:
//   - c: The monitored container.
//
// Returns:
//   - bool: True when the session checks the container.
func (p Params) Targets(c *container.Container) bool {
	return p.Target == nil || p.Target(c)
}

// IsOwnWatchtower reports whether the container runs this instance and has the
// Watchtower label. It returns false while the session doesn't know its own
// container.
//
// Parameters:
//   - c: The container to check.
//
// Returns:
//   - bool: True when the Watchtower container runs this instance.
func (p Params) IsOwnWatchtower(c *container.Container) bool {
	return c.IsWatchtower() && p.CurrentContainerID != "" && c.ID() == p.CurrentContainerID
}

// ScanStartedData returns the payload of the scan_started event. It copies only
// the update flags the event publishes and leaves out every other setting.
//
// Returns:
//   - events.ScanStartedData: The published update settings.
func (p Params) ScanStartedData() events.ScanStartedData {
	return events.ScanStartedData{
		Cleanup:             p.Cleanup,
		NoRestart:           p.NoRestart,
		MonitorOnly:         p.MonitorOnly,
		LifecycleHooks:      p.LifecycleHooks,
		RollingRestart:      p.RollingRestart,
		LabelPrecedence:     p.LabelPrecedence,
		NoPull:              p.NoPull,
		RunOnce:             p.RunOnce,
		UseComposeDependsOn: p.UseComposeDependsOn,
		SkipSelfUpdate:      p.SkipSelfUpdate,
		EphemeralSelfUpdate: p.EphemeralSelfUpdate,
		ReviveStopped:       p.ReviveStopped,
	}
}

// detachedBound returns a stop timeout plus 30 seconds. A negative stop timeout
// counts as zero, and the result saturates at the longest duration.
//
// Parameters:
//   - stop: How long a stop may wait.
//
// Returns:
//   - time.Duration: The bound for detached Docker calls around that stop.
func detachedBound(stop time.Duration) time.Duration {
	return min(max(stop, 0), math.MaxInt64-detachedCallBudget) + detachedCallBudget
}
