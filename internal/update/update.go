package update

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/rs/zerolog"
	"golang.org/x/sync/errgroup"

	cerrdefs "github.com/containerd/errdefs"

	composeApply "github.com/nicholas-fedor/watchtower/internal/compose/apply"
	"github.com/nicholas-fedor/watchtower/internal/container"
	containerClient "github.com/nicholas-fedor/watchtower/internal/container/client"
	"github.com/nicholas-fedor/watchtower/internal/container/filters"
	"github.com/nicholas-fedor/watchtower/internal/container/hooks"
	containerImage "github.com/nicholas-fedor/watchtower/internal/container/image"
	"github.com/nicholas-fedor/watchtower/internal/container/labels"
	"github.com/nicholas-fedor/watchtower/internal/container/oci"
	"github.com/nicholas-fedor/watchtower/internal/container/provenance"
	"github.com/nicholas-fedor/watchtower/internal/git"
	"github.com/nicholas-fedor/watchtower/internal/git/semver"
	"github.com/nicholas-fedor/watchtower/internal/observability/logging"
	"github.com/nicholas-fedor/watchtower/internal/registry/auth"
	"github.com/nicholas-fedor/watchtower/internal/registry/ratelimit"
	scheduleConfig "github.com/nicholas-fedor/watchtower/internal/settings/config/schedule"
	updateConfig "github.com/nicholas-fedor/watchtower/internal/settings/config/update"
	"github.com/nicholas-fedor/watchtower/internal/update/changelog"
	"github.com/nicholas-fedor/watchtower/internal/update/cleanup"
	"github.com/nicholas-fedor/watchtower/internal/update/implicitrestart"
	updateParams "github.com/nicholas-fedor/watchtower/internal/update/params"
	"github.com/nicholas-fedor/watchtower/internal/update/rebuild"
	"github.com/nicholas-fedor/watchtower/internal/update/restart"
	"github.com/nicholas-fedor/watchtower/internal/update/selfupdate"
	"github.com/nicholas-fedor/watchtower/internal/update/sorter"
	"github.com/nicholas-fedor/watchtower/internal/update/staleness"
	"github.com/nicholas-fedor/watchtower/internal/update/state"
)

// Client is what an update session needs from the Docker client. It also
// covers what the session's cleanup, rebuilds, restarts and self-update need.
type Client interface {
	ContainerLister
	cleanup.Client
	rebuild.ImageBuilder
	restart.Client
	selfupdate.OldInstanceClient

	// IsContainerStale reports whether the container's image is outdated, with
	// the latest image ID and registry digest.
	IsContainerStale(
		ctx context.Context,
		target *container.Container,
		policy updateConfig.Policy,
		session *auth.Session,
	) (bool, container.ImageID, string, error)
	// VerifyUpdateImage checks the image the container is about to be
	// recreated from against the image signature policy, given the ID of the
	// image its staleness check accepted. It returns the ID of the accepted
	// image, or none without a policy. It returns a
	// [containerImage.SignatureError] when the container's tag points to
	// another image that the policy does not accept.
	VerifyUpdateImage(
		ctx context.Context,
		target *container.Container,
		policy updateConfig.Policy,
		checked container.ImageID,
		session *auth.Session,
	) (container.ImageID, error)
	// GetImageAnnotations returns the OCI annotations of an image, or none
	// when they cannot be read.
	GetImageAnnotations(ctx context.Context, imageRef string) oci.Annotations
	// GetImageDiskUsage returns the daemon's image storage usage.
	GetImageDiskUsage(ctx context.Context) (containerClient.ImageDiskUsage, error)
	// ListAllContainersWithLabel returns the containers that have the label,
	// whatever its value, in every state but removing and dead.
	ListAllContainersWithLabel(ctx context.Context, label string) ([]*container.Container, error)
	// ListDependents returns the containers that join another container's
	// network namespace or have a legacy link to another container, apart
	// from those the caller listed.
	ListDependents(ctx context.Context, listed []*container.Container) ([]*container.Container, error)
}

// stalenessCheck is the outcome of one container's staleness check, before
// it is recorded in the session's progress.
type stalenessCheck struct {
	// checkErr is the error of the staleness check itself.
	checkErr error
	// verifyErr is the error of checking that a container to update can be
	// recreated.
	verifyErr error
	// newestImage is the latest image ID the check found, or the current
	// image ID of a fresh container.
	newestImage container.ImageID
	// latestAnns holds the OCI annotations of the latest image.
	latestAnns oci.Annotations
	// changelogVars holds the release tag and commit for the changelog URL.
	changelogVars provenance.ChangelogVars
	// stale reports whether the container's image is outdated.
	stale bool
	// willUpdate reports whether the container is stale and will be updated.
	willUpdate bool
	// resolveLatest reports whether the latest image's metadata was resolved
	// for the report.
	resolveLatest bool
}

// stalenessTally counts the results of one session's parallel staleness checks.
type stalenessTally struct {
	// failed counts the failed checks. A cooldown deferral is not counted.
	failed int
	// stale counts the containers whose image is outdated, whether or not
	// they will be updated.
	stale int
	// watchtowerPullFailed reports whether a check of Watchtower's own image
	// failed. A cooldown deferral does not count.
	watchtowerPullFailed bool
}

// Errors for update operations.
var (
	// errSortDependenciesFailed indicates a failure to sort containers by dependencies.
	errSortDependenciesFailed = errors.New("failed to sort containers by dependencies")
	// errParseImageReference indicates a failure to parse a container's image reference.
	errParseImageReference = errors.New("failed to parse image reference")
	// errCircularDependency indicates a circular dependency between containers.
	errCircularDependency = errors.New("circular dependency detected")
	// errSelfDependency indicates a container has a self-dependency.
	errSelfDependency = errors.New("container has self-dependency")
	// errGitImageUnsigned indicates a Git-watched container that requires a
	// rule of the image signature policy, which an image built from Git
	// cannot have.
	errGitImageUnsigned = errors.New("an image built from Git has no registry signature for the signature policy to verify")
	// errDependentNotRecreated indicates a container is held for a dependent
	// that is not recreated.
	errDependentNotRecreated = errors.New("a container that depends on it is not recreated")
	// errReplicaNotRecreated indicates a container waits with another replica
	// of its Compose service, whose dependent is not recreated.
	errReplicaNotRecreated = errors.New("a container that depends on another replica of its service is not recreated")
	// errNeededNotRunning indicates a container waits because it couldn't start
	// again without a container that doesn't run.
	errNeededNotRunning = errors.New("a container that it needs is not running")
	// errDependentUninspected indicates a container is held for one that may
	// depend on it, because Docker couldn't inspect that one.
	errDependentUninspected = errors.New("a container that may depend on it could not be inspected")
	// errOldSelfDetected indicates the current container is an old
	// Watchtower container that should not be running.
	errOldSelfDetected = errors.New("current container is an old Watchtower container")
)

// defaultPullFailureDelay defines the default delay after a failed Watchtower self-update pull in run-once mode.
const defaultPullFailureDelay = 5 * time.Minute

// scanProblems holds the problems reported during this process. It records
// dependency problems and failed update checks. It also records stale
// containers whose configuration cannot be recreated. Keys include the
// container ID, so a recreated container is reported again. A container whose
// labels change is also recreated. A problem with a different cause is reported
// again too.
var scanProblems logging.ReportedProblems

// update scans and updates containers based on parameters.
//
// It checks container staleness, sorts by dependencies, and updates or restarts
// containers as needed, collecting cleaned image info for cleanup.
// Non-stale linked containers are restarted but not marked as updated.
// Containers with pinned images (referenced by digest) are skipped to
// preserve immutability.
//
// Parameters:
//   - log: Process logger. Required and must be non-nil. A nil logger panics on the first log call.
//   - ctx: Context for cancellation and timeouts.
//   - client: Container client for interacting with Docker API.
//   - config: updateParams.Params specifying behavior like cleanup, restart, and filtering.
//   - rateLimiter: Rate limiter shared by registry requests. Must not be nil.
//   - leftStopped: The containers that the process's sessions stopped and
//     couldn't start again. Nil to remember none.
//   - gitClient: Git monitor client. Nil when Git monitoring is unused.
//
// Returns:
//   - *state.Report: Session report summarizing scanned, updated, and failed containers.
//   - []cleanup.RemovedImageInfo: Slice of cleaned image info to clean up after updates.
//   - error: Non-nil if listing, sorting, or the inspection of a container left
//     stopped fails, or when the end of ctx cut the image checks or the
//     restarts short. Nil on success.
func update(
	log *zerolog.Logger,
	ctx context.Context,
	client Client,
	config updateParams.Params,
	rateLimiter *ratelimit.Limiter,
	leftStopped *restart.LeftStopped,
	gitClient ...*git.Client,
) (*state.Report, []cleanup.RemovedImageInfo, error) {
	// Check for context cancellation early
	select {
	case <-ctx.Done():
		return nil, nil, fmt.Errorf("update canceled: %w", ctx.Err())
	default:
	}

	var watcher *git.Client
	if len(gitClient) > 0 {
		watcher = gitClient[0]
	}

	gitSession := rebuild.NewSession(watcher, composeApply.NewClient(config.Docker))
	registrySession := auth.NewSession(config.Registry, rateLimiter)

	// Initialize logging for the update process start.
	log.Debug().Msg("Starting container update check")

	err := checkImageDiskSpace(log, ctx, client, config)
	if err != nil {
		return nil, nil, err
	}

	// Initialize a slice to collect cleaned image info for cleanup after updates.
	cleanupImageInfos := []cleanup.RemovedImageInfo{}

	allContainers, replacedEarlier, err := listSettled(log, ctx, client, config, &cleanupImageInfos)
	if err != nil {
		return nil, cleanupImageInfos, err
	}

	// Clean up any old Watchtower containers that linger from a previous
	// self-update. This runs each update cycle to catch containers that the
	// startup cleanup may have missed (e.g., they were still stopping at startup).
	// It stays within the scope this instance runs in.
	_, cleanupErr := cleanup.RemoveOldWatchtowerContainers(log,
		ctx,
		client,
		config.Cleanup,
		config.Scope,
		config.CurrentContainerID,
		&cleanupImageInfos,
	)
	// A stop that cancels the cleanup is no failure. The staleness check then
	// ends the session.
	if cleanupErr != nil && !stoppedBy(ctx, cleanupErr) {
		log.Warn().
			Err(cleanupErr).
			Msg("Failed to clean up old Watchtower containers, continuing update cycle")
	}

	// Restoring comes before the dependency graph, which reads the containers
	// that each one needs.
	restored, err := leftStopped.Restore(ctx, client, allContainers)
	if err != nil {
		return nil, cleanupImageInfos, err //nolint:wrapcheck // The error already names the failed inspection.
	}

	// Create a progress tracker for reporting scanned, updated, and skipped containers.
	progress := &state.Progress{}

	filteredContainers := monitoredContainers(allContainers, config.Filter)

	// Prepare a list of container names and images for detailed debugging output.
	filteredContainerNames := make([]string, len(filteredContainers))
	for i, c := range filteredContainers {
		filteredContainerNames[i] = fmt.Sprintf(
			"%s (%s)",
			c.Name(),
			c.ImageName(),
		)
	}
	// Log the retrieved containers and filter details.
	log.Debug().
		Int("count", len(filteredContainers)).
		Strs("containers", filteredContainerNames).
		Str("filter", fmt.Sprintf("%T", config.Filter)).
		Msg("Retrieved containers for update check")

	// A graph that cannot be built ends the session before any hook runs or
	// any image is checked.
	graph, skipped, err := checkDependencies(log, config, progress, allContainers, filteredContainers)
	if err != nil {
		return nil, cleanupImageInfos, err
	}

	// The session checks its targets alone. The other containers are still
	// monitored, which lets them restart with a container they depend on, and
	// their status lets the report show such an outcome. The session
	// also doesn't check a container left stopped while one that it needs is
	// down, since the replacement couldn't start. One that the dependency phase
	// skipped keeps that status.
	targets := make([]*container.Container, 0, len(filteredContainers))
	running := gitSession.Running(allContainers)

	for _, c := range filteredContainers {
		_, isSkipped := skipped[c.ID()]
		waits := !isSkipped && c.IsLeftStopped() && len(c.MissingToStart(running)) > 0

		if config.Targets(c) && !waits {
			targets = append(targets, c)
		} else {
			progress.AddUnchecked(log, c, config)
		}
	}

	reportIgnoredSchedules(log, config, filteredContainers)
	reportIgnoredReviveLabels(log, ctx, client, config)

	// Run the pre-check lifecycle hooks just before the containers are
	// checked. A session that ends earlier runs neither these hooks nor the
	// post-checks.
	if config.LifecycleHooks {
		log.Debug().Msg("Executing pre-check lifecycle hooks")
		hooks.ExecutePreChecks(log, ctx, client, config.Filter, config.LifecycleUID, config.LifecycleGID, targets)
	}

	// A failed check of Watchtower's own image delays the end of a run-once
	// session.
	watchtowerPullFailed, err := checkStaleness(
		log,
		ctx,
		client,
		config,
		registrySession,
		gitSession,
		progress,
		targets,
	)
	if err != nil {
		return progress.Report(log), cleanupImageInfos, err
	}

	allContainersToRestart, applied, listed, planErr := planRestarts(
		log,
		ctx,
		client,
		config,
		registrySession,
		gitSession,
		restored,
		progress,
		graph,
		allContainers,
		filteredContainers,
		skipped,
	)

	// Perform updates and restarts, either with rolling restarts or in batches.
	// The restart phase also runs after a planner error. A planner that failed
	// before the Git rebuilds returns no containers. After them, the restart
	// phase recreates the containers that need a container a Compose apply
	// replaced.
	err = restart.Run(
		log,
		ctx,
		allContainersToRestart,
		applied,
		client,
		config,
		&cleanupImageInfos,
		progress,
	)

	leftStopped.Record(ctx, client, config, allContainersToRestart, applied, listed)
	gitSession.AcceptReplaced(allContainersToRestart, progress)

	// A replaced container without image cleanup keeps the image it ran, also
	// when an earlier session replaced it and the recovery removed it.
	cleanupImageInfos = cleanup.RemovableImages(
		cleanupImageInfos,
		slices.Concat(replacedEarlier, allContainersToRestart, applied),
		config.Policy,
	)

	if planErr != nil {
		return progress.Report(log), cleanupImageInfos, planErr
	}

	if err != nil {
		return progress.Report(log), cleanupImageInfos, err
	}

	// Run post-check lifecycle hooks if enabled to finalize the update process.
	// Passing nil lists the containers again, so the hooks run in the
	// replacements of updated containers rather than in the removed originals
	// held by the pre-update scan.
	if config.LifecycleHooks {
		log.Debug().Msg("Executing post-check lifecycle hooks")
		hooks.ExecutePostChecks(
			log,
			ctx,
			client,
			postCheckFilter(config, targets),
			config.LifecycleUID,
			config.LifecycleGID,
			nil,
		)
	}

	// A run-once Watchtower exits after the update, and a restart policy can
	// start it again at once. Delay the exit after a failed self-update pull
	// to prevent rapid restarts. A continuous Watchtower keeps running, and
	// its schedule spaces the next attempt.
	if watchtowerPullFailed && config.RunOnce {
		delay := config.PullFailureDelay
		if delay == 0 {
			delay = defaultPullFailureDelay // Default delay
		}

		log.Info().
			Dur("delay", delay).
			Msg("Watchtower self-update pull failed - sleeping to prevent rapid restarts")

		select {
		case <-time.After(delay):
		case <-ctx.Done():
			log.Debug().
				Err(ctx.Err()).
				Msg("Context canceled during pull-failure delay - skipping remaining delay")
		}
	}

	// Return the final report summarizing the session and the cleanup image infos.
	return progress.Report(log), cleanupImageInfos, nil
}

// reportIgnoredSchedules warns about each monitored container whose schedule
// label has no effect because the container-schedules configuration option is
// off. It warns about a container once and logs it at debug after that.
//
// A run-once session skips the report, because run-once ignores schedules
// whether the option is on or off.
//
// Parameters:
//   - log: Process logger.
//   - config: Session parameters.
//   - monitored: The monitored containers.
func reportIgnoredSchedules(log *zerolog.Logger, config updateParams.Params, monitored []*container.Container) {
	if config.ContainerSchedules || config.RunOnce {
		return
	}

	for _, c := range monitored {
		// An empty label counts as unset, as it does with the option on.
		value, _ := c.GetLabel(labels.Schedule)

		schedule := scheduleConfig.Normalize(value)
		if schedule == "" {
			continue
		}

		log.WithLevel(scanProblems.Level("ignored schedule", string(c.ID()))).
			Str("container", c.Name()).
			Str("label", labels.Schedule).
			Str("value", schedule).
			Msg(logging.IgnoredScheduleLabel)
	}
}

// reportIgnoredReviveLabels warns about each stopped container whose
// revive-stopped label is true and has no effect because updates leave the
// container out.
// It warns about a container once and logs it at debug after that.
//
// A container is left out while it is stopped unless the include-stopped
// configuration option or its own include-stopped label covers it. The report
// keeps to the containers the filter selects, so it passes over a container
// that another Watchtower instance manages.
//
// Parameters:
//   - log: Process logger.
//   - ctx: Context for cancellation and timeout control.
//   - client: Container client for the labeled containers.
//   - config: Session parameters.
func reportIgnoredReviveLabels(log *zerolog.Logger, ctx context.Context, client Client, config updateParams.Params) {
	labeled, err := client.ListAllContainersWithLabel(ctx, labels.ReviveStopped)
	if err != nil {
		log.Debug().Err(err).Msg("Failed to list the containers with a revive-stopped label")

		return
	}

	for _, c := range labeled {
		if !c.IsStopped() ||
			(config.Filter != nil && !config.Filter(c)) ||
			c.IsIncludedWhenStopped(config.IncludeStopped, config.LabelPrecedence) {
			continue
		}

		// Only a true label is ignored. Passing the revive-stopped option as
		// off leaves the label's own value.
		if !c.IsRevivedWhenStopped(false, config.LabelPrecedence) {
			continue
		}

		log.WithLevel(scanProblems.Level("ignored revive-stopped", string(c.ID()))).
			Str("container", c.Name()).
			Str("label", labels.ReviveStopped).
			Msg(logging.IgnoredReviveStoppedLabel)
	}
}

// postCheckFilter returns the filter that selects the containers for the
// post-check hooks from a new listing.
//
// The hooks run in the session's targets. The filter selects them by name,
// because a replacement keeps its container's name under a new ID.
//
// Parameters:
//   - config: Update parameters.
//   - targets: The monitored containers the session targets.
//
// Returns:
//   - filters.Filter: The session's filter, limited to the targets when the
//     session checks only some containers.
func postCheckFilter(config updateParams.Params, targets []*container.Container) filters.Filter {
	if config.Target == nil {
		return config.Filter
	}

	names := make(map[string]struct{}, len(targets))
	for _, c := range targets {
		names[c.Name()] = struct{}{}
	}

	return func(c filters.FilterableContainer) bool {
		_, targeted := names[c.Name()]

		return targeted && (config.Filter == nil || config.Filter(c))
	}
}

// listSettled settles unfinished updates and lists the containers.
//
// It first waits for an ephemeral self-update that is still replacing the
// session's own container, and removes its orchestrator when that one is stuck.
// After that it recovers from interrupted updates.
//
// Parameters:
//   - log: Process logger.
//   - ctx: The session's context.
//   - client: Container client for the listing and the recovery.
//   - config: The session's parameters.
//   - cleanupImageInfos: Images to remove after the session. The recovery adds
//     the images of the replaced containers it removes.
//
// Returns:
//   - []*container.Container: Every listed container.
//   - []*container.Container: The containers an earlier session replaced,
//     which the recovery removed.
//   - error: errOldSelfDetected when the session's own container retired.
//     Otherwise the error of the wait, a listing or the recovery.
func listSettled(
	log *zerolog.Logger,
	ctx context.Context,
	client Client,
	config updateParams.Params,
	cleanupImageInfos *[]cleanup.RemovedImageInfo,
) ([]*container.Container, []*container.Container, error) {
	// An update that waited for the lock can start while the orchestrator of
	// the last session's self-update still works. The recovery below would
	// take that self-update for an interrupted one. When a stuck orchestrator
	// can't be removed, the session ends here, since that orchestrator could
	// still stop or replace this container.
	if config.EphemeralSelfUpdate {
		err := selfupdate.WaitForOrchestrator(log, ctx, client, config.CurrentContainerID)
		if err != nil {
			return nil, nil, err //nolint:wrapcheck // The error already names the wait or the failed listing.
		}
	}

	containers, err := client.ListContainers(ctx, filters.NoFilter)
	if err != nil {
		return nil, nil, err //nolint:wrapcheck // The client's error already names the failed listing.
	}

	restored, err := settleOwnContainer(log, ctx, client, containers, config)
	if err != nil {
		return nil, nil, err
	}

	// Recovery waits for the old-instance check, since the current instance
	// may be replacing the container an old one would recover.
	replaced, recovered := restart.RecoverReplaced(log, ctx, client, config, cleanupImageInfos)
	if !recovered && !restored {
		return containers, replaced, nil
	}

	// The first listing may show a replacement that recovery removed or a
	// recovered container's dependents bound to it under its temporary name. It
	// also shows a restored Watchtower container under its old name.
	containers, err = client.ListContainers(ctx, filters.NoFilter)
	if err != nil {
		return nil, nil, err //nolint:wrapcheck // The client's error already names the failed listing.
	}

	return containers, replaced, nil
}

// settleOwnContainer restores or retires the session's own container when it
// has its old name.
//
// It catches a container that got that name after the startup check.
//
// Parameters:
//   - log: Process logger.
//   - ctx: The session's context.
//   - client: Container client for the recovery.
//   - containers: Every listed container.
//   - config: The session's parameters, which identify its own container.
//
// Returns:
//   - bool: True when the container took its original name back.
//   - error: errOldSelfDetected when the container retired. The client's error
//     when the recovery failed.
func settleOwnContainer(
	log *zerolog.Logger,
	ctx context.Context,
	client selfupdate.OldInstanceClient,
	containers []*container.Container,
	config updateParams.Params,
) (bool, error) {
	old := currentOldInstance(containers, config)
	if old == nil {
		return false, nil
	}

	restored, err := selfupdate.SettleOldInstance(log, ctx, client, old, config.Scope, config.DetachedTimeout())
	if err != nil {
		return false, fmt.Errorf("restore Watchtower's container name: %w", err)
	}

	if !restored {
		return false, errOldSelfDetected
	}

	return true, nil
}

// currentOldInstance returns the session's own Watchtower container when its
// name has an old instance's watchtower-old- prefix.
//
// Parameters:
//   - containers: Every listed container.
//   - config: The session's parameters, which identify its own container.
//
// Returns:
//   - *container.Container: The session's own container, or nil unless the
//     listing holds it under an old instance's name.
func currentOldInstance(containers []*container.Container, config updateParams.Params) *container.Container {
	i := slices.IndexFunc(containers, config.IsOwnWatchtower)
	if i < 0 || !container.IsSuperseded(containers[i]) {
		return nil
	}

	return containers[i]
}

// checkDependencies builds the session's dependency graph and records the
// monitored containers that cannot be ordered as skipped.
//
// A container with a dependency that names the container itself is skipped,
// and so is every member of a circular dependency. A cycle member that also
// names itself is reported once, as a cycle member. Only a target's skip
// joins the progress. Each problem, and each
// depends-on entry that names no container, warns once and then logs at
// debug. Unmonitored containers join the graph so that a link naming one
// resolves to it, and is left alone, rather than to a monitored container.
//
// Parameters:
//   - log: Process logger.
//   - config: Update parameters.
//   - progress: Session progress that receives the skips.
//   - allContainers: Every listed container.
//   - filteredContainers: The monitored containers.
//
// Returns:
//   - *sorter.DependencyGraph: The graph that every dependency sort and the
//     implicit restarts of the session use.
//   - map[container.ContainerID]struct{}: IDs of the skipped containers, which
//     the session keeps out of its dependency sorts and implicit restarts.
//   - error: Non-nil when the graph cannot be built, for example when two
//     containers share a name. It wraps the error for a failed dependency sort.
func checkDependencies(
	log *zerolog.Logger,
	config updateParams.Params,
	progress *state.Progress,
	allContainers, filteredContainers []*container.Container,
) (*sorter.DependencyGraph, map[container.ContainerID]struct{}, error) {
	// The graph is built once, so each link resolves to the same container
	// throughout the session.
	graph, err := sorter.NewDependencyGraph(log,
		filteredContainers,
		unmonitoredContainers(allContainers, filteredContainers),
		config.UseComposeDependsOn,
	)
	if err != nil {
		return nil, nil, sortFailed(log, "Failed to build the dependency graph", err)
	}

	for _, link := range graph.UnresolvedDependsOn() {
		log.WithLevel(scanProblems.Level("unresolved depends-on", string(link.Container.ID()), link.Link)).
			Str("container", link.Container.Name()).
			Str("depends_on", link.Link).
			Msg(logging.UnresolvedDependsOn)
	}

	skipped := make(map[container.ContainerID]struct{})

	for _, c := range graph.CycleMembers() {
		skipped[c.ID()] = struct{}{}

		if config.Targets(c) {
			progress.AddSkipped(log, c, errCircularDependency, config)
		}

		log.WithLevel(scanProblems.Level("circular dependency", string(c.ID()))).
			Str("container", c.Name()).
			Str("id", c.ID().ShortID()).
			Msg(logging.CircularDependency)
	}

	// A cycle member that also names itself is reported once, as a cycle
	// member, such as replicas whose depends-on names their own service.
	for _, c := range graph.SelfDependencies() {
		if _, reported := skipped[c.ID()]; reported {
			continue
		}

		skipped[c.ID()] = struct{}{}

		if config.Targets(c) {
			progress.AddSkipped(log, c, errSelfDependency, config)
		}

		log.WithLevel(scanProblems.Level("self-dependency", string(c.ID()))).
			Str("container", c.Name()).
			Str("id", c.ID().ShortID()).
			Msg(logging.SelfDependency)
	}

	return graph, skipped, nil
}

// checkStaleness checks which of the session's targets are stale and records
// each result in the session's progress.
//
// It skips a container already in progress, such as one the dependency phase
// skipped. It also skips a container pinned by digest. The others are checked
// in parallel, up to 20 at a time. Containers on the same upstream image
// share one release tag lookup. A container that will be updated is marked
// stale.
//
// Parameters:
//   - log: Process logger.
//   - ctx: Context for cancellation and timeouts.
//   - client: Container client for the registry staleness checks.
//   - config: Update parameters.
//   - registrySession: The scan's registry session.
//   - gitSession: The session's Git monitor.
//   - progress: Session progress that receives each result.
//   - targets: The monitored containers the session targets.
//
// Returns:
//   - bool: True when a check of Watchtower's own image failed. A cooldown
//     deferral does not count.
//   - error: Non-nil when ctx ends during the phase. It wraps the context's
//     error as "update canceled". The containers without a result are
//     reported as skipped with the context's error.
func checkStaleness(
	log *zerolog.Logger,
	ctx context.Context,
	client Client,
	config updateParams.Params,
	registrySession *auth.Session,
	gitSession *rebuild.Session,
	progress *state.Progress,
	targets []*container.Container,
) (bool, error) {
	// Count the session's results for the summary. Workers update it under
	// resultMu, and the candidate loop runs before any worker starts.
	var (
		resultMu sync.Mutex
		tally    stalenessTally
	)

	// A canceled session ends with one error wherever the cancellation lands.
	// The containers not yet checked are reported as skipped. The partial
	// report then does not read as a complete scan.
	canceled := func() (bool, error) {
		progress.SkipUnrecorded(log, targets, fmt.Errorf("update skipped: %w", ctx.Err()), config)

		return false, fmt.Errorf("update canceled: %w", ctx.Err())
	}

	// Prepare containers for staleness checks, skipping already-processed ones.
	var candidates []*container.Container

	for _, sourceContainer := range targets {
		// Check for context cancellation to enable faster shutdown during long update cycles.
		if ctx.Err() != nil {
			return canceled()
		}

		// Skip containers already processed, such as the ones the dependency phase skipped.
		_, exists := (*progress)[sourceContainer.ID()]
		if exists {
			continue
		}

		// Set up logging fields for the current container.
		clogVal := log.With().
			Str("container", sourceContainer.Name()).
			Str("image", sourceContainer.ImageName()).
			Logger()
		clog := &clogVal

		// Check if the container uses a pinned (digest-based) image to skip updates.
		isPinnedVal, err := staleness.IsPinned(log, sourceContainer, progress, config, gitSession)
		if err != nil {
			// A container whose image reference cannot be parsed is reported
			// as a failed update check.
			skipFailedUpdateCheck(log, clog, progress, sourceContainer,
				fmt.Errorf("%w: %w", errParseImageReference, err), config)

			tally.failed++

			continue
		}

		if isPinnedVal {
			// Skip staleness checks for pinned images and mark as scanned.
			clog.Debug().Msg("Skipping staleness check for pinned image")

			continue
		}

		candidates = append(candidates, sourceContainer)
	}

	// Check for context cancellation before launching parallel staleness checks.
	if ctx.Err() != nil {
		return canceled()
	}

	// Parallelize staleness checks with bounded concurrency.
	const maxConcurrentChecks = 20

	var checkGroup errgroup.Group
	checkGroup.SetLimit(maxConcurrentChecks)

	// One resolver per session so sibling containers on the same upstream image
	// share a single release tag lookup.
	tagResolver := changelog.NewResolver(changelog.NewDigestFetcher(registrySession))

	for _, sourceContainer := range candidates {
		checkGroup.Go(func() error {
			// Check for context cancellation to enable faster shutdown during long update cycles.
			select {
			case <-ctx.Done():
				return ctx.Err()
			default:
			}

			clogVal := log.With().
				Str("container", sourceContainer.Name()).
				Str("image", sourceContainer.ImageName()).
				Logger()
			clog := &clogVal

			result, err := checkContainerStaleness(log, clog, ctx, client, config, registrySession, gitSession, tagResolver, sourceContainer)
			if err != nil {
				return err
			}

			resultMu.Lock()
			defer resultMu.Unlock()

			recordStalenessCheck(log, clog, progress, config, sourceContainer, result, &tally)

			return nil
		})
	}

	err := checkGroup.Wait()
	if err != nil {
		log.Debug().
			Err(err).
			Msg("Parallel staleness checks completed with error")
	}

	// A worker returns an error only when the session is canceled. A canceled
	// check records nothing, so its container and those whose check never ran
	// are reported as skipped. A session canceled while its last checks failed
	// on their own also ends here, with those failures recorded.
	if err != nil || ctx.Err() != nil {
		return canceled()
	}

	// Log the summary of staleness checks, including total, stale, and failed counts.
	log.Debug().
		Int("total", len(targets)).
		Int("stale", tally.stale).
		Int("failed", tally.failed).
		Msg("Completed container staleness check")

	return tally.watchtowerPullFailed, nil
}

// checkContainerStaleness checks whether one container is stale and will be
// updated, without recording the result.
//
// It skips a Watchtower container that [updateParams.Params.ChecksImage] leaves
// out. It checks a Git-watched container against its remote and any other
// container against its registry. For a container the session updates, it
// also checks that the session can recreate the container. It then resolves
// the metadata of the image the check found, for the report.
//
// Parameters:
//   - log: Process logger.
//   - clog: Logger with the container's fields.
//   - ctx: Context for cancellation and timeouts.
//   - client: Container client for the registry staleness check.
//   - config: Update parameters.
//   - registrySession: The scan's registry session.
//   - gitSession: The session's Git monitor.
//   - tagResolver: The session's release tag lookup.
//   - sourceContainer: Container to check.
//
// Returns:
//   - stalenessCheck: The check's outcome.
//   - error: Non-nil only when the check fails because ctx ended. Any other
//     failed check is returned in the outcome.
func checkContainerStaleness(
	log, clog *zerolog.Logger,
	ctx context.Context,
	client Client,
	config updateParams.Params,
	registrySession *auth.Session,
	gitSession *rebuild.Session,
	tagResolver *changelog.Resolver,
	sourceContainer *container.Container,
) (stalenessCheck, error) {
	var (
		result     stalenessCheck
		newDigest  string
		gitWatched bool
	)

	// Determine if the container is stale and needs updating.
	switch {
	case !config.ChecksImage(sourceContainer):
		// The session leaves this Watchtower container alone. It skips the
		// check and reports the container as fresh.
	case gitSession.Watching(log, sourceContainer, config):
		// A Git-watched container is stale when its remote ref has advanced
		// past the revision it runs. The check returns a Git image ID for the
		// rebuild instead of a registry image.
		gitWatched = true

		// An image built from Git has no registry signature, so no rule of
		// the signature policy can cover it. A container that requires a
		// rule is not rebuilt.
		if sourceContainer.RequiresImageSignature(config.Policy) {
			result.checkErr = &containerImage.SignatureError{Err: errGitImageUnsigned, Digest: ""}

			break
		}

		result.stale, result.newestImage, result.checkErr = gitSession.Check(ctx, sourceContainer, config)
	default:
		// Any other container is checked against its registry. Unless no-pull
		// is set, the latest image is pulled and compared with the running
		// one. A cooldown holds a newer image back with a cooldown error. The
		// latest manifest digest feeds the report's release tag lookup.
		result.stale, result.newestImage, newDigest, result.checkErr = client.IsContainerStale(
			ctx,
			sourceContainer,
			config.Policy,
			registrySession,
		)
	}

	// Only the end of the session's own context ends the scan. A check that
	// fails on its own is that container's check error, even during a stop.
	// That covers a registry request reaching its client timeout.
	if endedBy(ctx, result.checkErr) {
		return stalenessCheck{}, fmt.Errorf("staleness check canceled: %w", ctx.Err())
	}

	// For fresh containers, set newestImage to current image ID for proper categorization.
	// The image client applies the cooldown after the registry digest check
	// and before any layer is pulled.
	if !result.stale {
		result.newestImage = sourceContainer.ImageID()
	}

	// Determine if the container should be updated based on staleness and
	// config. A Git-watched container is updated only through a rebuild.
	shouldUpdate := staleness.ShouldUpdate(sourceContainer, result.stale, config) &&
		(!gitWatched || rebuild.Allowed(sourceContainer, config.Policy))

	// Log when a run-once session skips the self-update that its own newer
	// image would start.
	if result.stale && config.RunOnce && config.IsOwnWatchtower(sourceContainer) {
		clog.Info().Msg(logging.SelfUpdateSkippedRunOnce)
	}

	// Verify the container's configuration if it's slated for update to
	// ensure recreation is possible. Compose recreates a container from its
	// project files, even when Docker has deleted the container's image.
	if result.checkErr == nil && shouldUpdate &&
		(!gitWatched || !rebuild.ViaCompose(sourceContainer, config)) {
		result.verifyErr = sourceContainer.VerifyConfiguration()
	}

	result.willUpdate = result.stale && shouldUpdate && result.checkErr == nil && result.verifyErr == nil

	// Record the new image's OCI metadata so a notification can describe
	// what the container is moving to. This runs only for a container
	// that will actually be updated. The inspect and the optional
	// release tag lookup happen before the result is recorded, because a
	// registry round trip under the session's result lock would serialize
	// every parallel check behind one container's request.
	// A Git-watched container is excluded because the build path resolves
	// and logs its own changelog from the resolved tag afterwards.
	result.resolveLatest = result.willUpdate && !gitWatched

	if result.resolveLatest {
		latest := staleness.LatestImage{
			Annotations: client.GetImageAnnotations(ctx, sourceContainer.ImageName()),
			Digest:      newDigest,
		}

		result.changelogVars, result.latestAnns = staleness.ResolveLatestImageMeta(
			log,
			ctx,
			tagResolver,
			sourceContainer,
			config,
			latest,
		)
	}

	return result, nil
}

// recordStalenessCheck records one container's staleness check in the
// session's progress and tally.
//
// It marks the container stale when it will be updated. Callers hold the
// session's result lock.
//
// Parameters:
//   - log: Process logger.
//   - clog: Logger with the container's fields.
//   - progress: Session progress.
//   - config: Update parameters.
//   - sourceContainer: Container that was checked.
//   - result: The check's outcome.
//   - tally: The session's check counts.
func recordStalenessCheck(
	log, clog *zerolog.Logger,
	progress *state.Progress,
	config updateParams.Params,
	sourceContainer *container.Container,
	result stalenessCheck,
	tally *stalenessTally,
) {
	// Handle staleness check results, logging skips or adding to the progress report.
	switch {
	case result.checkErr != nil:
		cooldownErr, isCooldownError := errors.AsType[*containerImage.CooldownError](result.checkErr)
		pullErr, isPullError := errors.AsType[*containerImage.PullError](result.checkErr)
		signatureErr, isSignatureError := errors.AsType[*containerImage.SignatureError](result.checkErr)

		// Skip containers with staleness check errors, marking them as
		// skipped. An error counts as a failed check unless it is a verdict
		// on the image, which a cooldown deferral and a signature policy
		// block are. A cooldown whose image age could not be read counts as failed.
		deferred := errors.Is(result.checkErr, containerImage.ErrImageCooldown) || isSignatureError
		if !deferred {
			tally.failed++
		}

		// Each failure gets at most one line that reaches notifications.
		// A failure that its own check already logged in such a line gets
		// no second one.
		switch {
		case ratelimit.Is(result.checkErr):
			// One line per container per cycle. Log-based notifications
			// carry it, and the report template lists the container under
			// Failed instead. A Retry-After beyond the honor window was
			// already logged at warn by the retry loop.
			attempts, elapsed := ratelimit.RetryDetails(result.checkErr)

			if !ratelimit.ExceedsHonorWindow(result.checkErr) {
				clog.Warn().
					Err(result.checkErr).
					Int("attempts", attempts).
					Stringer("elapsed", elapsed).
					Msg(logging.RateLimitRetriesExhausted)
			}

			progress.AddFailed(log, sourceContainer, result.checkErr, config)
			progress.SetRateLimitInfo(log, sourceContainer.ID(), attempts, elapsed)
		case isCooldownError:
			// The cooldown check logged the deferral or the failed lookup.
			// The *image.CooldownError carries the details for reports and
			// notifications.
			progress.AddSkipped(log, sourceContainer, result.checkErr, config)
			progress.SetCooldownInfo(log,
				sourceContainer.ID(),
				cooldownErr.Age,
				cooldownErr.Delay,
				cooldownErr.Remaining,
				cooldownErr.EligibleAt,
			)
		case isSignatureError:
			// The digest identifies the problem, so each image the policy
			// does not accept is reported once however often it is checked.
			progress.AddSkipped(log, sourceContainer, result.checkErr, config)
			warnUnverifiedImage(clog, sourceContainer, signatureErr)
		case isPullError:
			// The line names the engine in a field and carries only the
			// engine's error, since the container fields already name the
			// image.
			progress.AddSkipped(log, sourceContainer, result.checkErr, config)
			clog.WithLevel(scanProblems.Level("failed pull", string(sourceContainer.ID()), pullErr.Err.Error())).
				Str("engine", pullErr.Engine()).
				Err(pullErr.Err).
				Msg(logging.ImagePullFailed)
		case errors.Is(result.checkErr, semver.ErrInvalidPolicy):
			// A container's labels cannot change, so the container ID
			// identifies an invalid label problem.
			progress.AddSkipped(log, sourceContainer, result.checkErr, config)
			clog.WithLevel(scanProblems.Level("invalid git semver policy", string(sourceContainer.ID()))).
				Msg(logging.InvalidGitSemverPolicy)
		case errors.Is(result.checkErr, provenance.ErrInvalidHost):
			// The container ID identifies the problem, as for an invalid
			// policy. The line carries no error field, so a credential in
			// the label stays out of log-based notifications.
			progress.AddSkipped(log, sourceContainer, result.checkErr, config)
			clog.WithLevel(scanProblems.Level("invalid git-host", string(sourceContainer.ID()))).
				Msg(logging.InvalidGitHost)
		default:
			skipFailedUpdateCheck(log, clog, progress, sourceContainer, result.checkErr, config)
		}

		// A run-once session checks no Watchtower image but its own. A failed
		// check of that image delays the session's exit.
		if sourceContainer.IsWatchtower() && !deferred {
			tally.watchtowerPullFailed = true
		}
	case result.verifyErr != nil:
		tally.failed++

		progress.AddSkipped(log, sourceContainer, result.verifyErr, config)
		clog.WithLevel(scanProblems.Level("unrecreatable configuration", string(sourceContainer.ID()), result.verifyErr.Error())).
			Err(result.verifyErr).
			Msg(logging.ConfigNotRecreatable)
	default:
		// Log successful staleness check and add to scanned containers.
		clog.Debug().
			Bool("stale", result.stale).
			Str("newest_image", string(result.newestImage)).
			Msg("Checked container staleness")
		progress.AddScanned(log,
			sourceContainer,
			result.newestImage,
			config,
		)
	}

	// Write the pre-resolved metadata now that the session state is locked.
	if result.resolveLatest {
		staleness.ApplyLatestImageMeta(
			clog,
			progress,
			sourceContainer,
			config,
			result.changelogVars,
			result.latestAnns,
		)
	}

	// Update the container's stale status for dependency sorting.
	// Only mark as stale if the container should actually be updated.
	sourceContainer.SetStale(result.willUpdate)

	// Increment stale count for logging summary.
	if result.stale {
		tally.stale++
	}
}

// holdUnverifiedImages takes out of the update each container whose image
// tag no longer points to an image the signature policy accepts.
//
// A container that is held is reported as skipped and stays as it is. Any other
// container is recreated from the image that was accepted, even when its tag
// moves again. It loses the commit stamp of an earlier Git build. When ctx ends
// during the checks, each stale container left unchecked is no longer stale. A
// restart for another container then recreates it from the image it runs.
//
// Parameters:
//   - log: Process logger.
//   - ctx: Context for cancellation and timeouts.
//   - client: Container client for the image checks.
//   - config: Update parameters.
//   - registrySession: The scan's registry session.
//   - gitSession: The session's Git monitor.
//   - progress: Session progress that receives the skips.
//   - monitored: The monitored containers, of which the stale ones are
//     checked.
//
// Returns:
//   - error: Non-nil when ctx ends during the checks. It wraps the context's
//     error in an "update canceled" error.
func holdUnverifiedImages(
	log *zerolog.Logger,
	ctx context.Context,
	client Client,
	config updateParams.Params,
	registrySession *auth.Session,
	gitSession *rebuild.Session,
	progress *state.Progress,
	monitored []*container.Container,
) error {
	// A container's staleness check verifies the image it pulls. The pull or
	// the Compose build for another container with the same tag can follow it
	// and leave another image under the tag, which the container would then be
	// recreated from.
	for i, c := range monitored {
		// An image built from Git is outside the signature policy.
		if !c.IsStale() || gitSession.Watching(log, c, config) {
			continue
		}

		status := progress.StatusOf(c.ID())
		if status == nil {
			continue
		}

		accepted, err := client.VerifyUpdateImage(ctx, c, config.Policy, status.LatestImageID(), registrySession)
		if err == nil {
			c.SetReplacementImage(accepted)

			// A container with a commit stamp counts as pinned to its Git build
			// once it is recreated from an image ID, and is not updated again.
			provenance.ApplyGitStamp(c, "", "")

			continue
		}

		if endedBy(ctx, err) {
			for _, unchecked := range monitored[i:] {
				if !gitSession.Watching(log, unchecked, config) {
					unchecked.SetStale(false)
				}
			}

			return fmt.Errorf("update canceled: %w", ctx.Err())
		}

		// An image that could not be checked is not verified either.
		signatureErr, ok := errors.AsType[*containerImage.SignatureError](err)
		if !ok {
			signatureErr = &containerImage.SignatureError{Err: err, Digest: ""}
		}

		clogVal := log.With().
			Str("container", c.Name()).
			Str("image", c.ImageName()).
			Logger()

		c.SetStale(false)
		progress.UpdateSkipped(log, map[container.ContainerID]error{c.ID(): signatureErr})
		warnUnverifiedImage(&clogVal, c, signatureErr)
	}

	return nil
}

// warnUnverifiedImage logs that the image signature policy holds a
// container's update back.
//
// It warns the first time for the container and image digest and logs at
// debug while the same image is held back.
//
// Parameters:
//   - clog: Logger carrying the container and image fields.
//   - c: Container whose update is held back.
//   - signatureErr: Why the image is not accepted.
func warnUnverifiedImage(clog *zerolog.Logger, c *container.Container, signatureErr *containerImage.SignatureError) {
	clog.WithLevel(scanProblems.Level("unverified image", string(c.ID()), signatureErr.Digest)).
		Str("digest", signatureErr.Digest).
		Err(signatureErr.Err).
		Msg(logging.ImageNotVerified)
}

// skipFailedUpdateCheck records a container whose update check failed as
// skipped, with the error as the reason. It warns the first time the container
// fails for that error and logs at debug while the same failure persists.
//
// Parameters:
//   - log: Process logger for the progress record.
//   - clog: Logger carrying the container and image fields.
//   - progress: Session progress that records the skip.
//   - c: Container whose check failed.
//   - err: Reason the check failed.
//   - config: Update parameters for the monitor-only check.
func skipFailedUpdateCheck(
	log, clog *zerolog.Logger,
	progress *state.Progress,
	c *container.Container,
	err error,
	config updateParams.Params,
) {
	progress.AddSkipped(log, c, err, config)
	clog.WithLevel(scanProblems.Level("failed update check", string(c.ID()), err.Error())).
		Err(err).
		Msg(logging.UpdateCheckFailed)
}

// planRestarts orders the monitored containers by dependency and decides
// which containers the session restarts, in restart order.
//
// The restart list holds the containers to update and those that restart
// because a container they depend on restarts. planRestarts runs the Git
// rebuilds of the stale Git-watched containers on that list. A container whose
// rebuild failed is no longer stale, and neither is one whose image tag now
// points to an image the signature policy does not accept. The list is then
// worked out again without them. The list leaves out the containers that Compose already recreated and
// the no-restart Git builds. The containers the dependency phase skipped are
// kept out of the sorts and the implicit restarts. They are placed after the
// other monitored containers. Watchtower rebinds each container that joins
// the network namespace of a container on the list or has a legacy link to it
// and places it after that container, whatever the container's state and
// selection. That includes a container that Compose created in the
// rebuilds. A container that an earlier session left stopped is rebound once
// every container that it needs runs again. The session skips
// a container whose replacement couldn't start because one that it needs
// doesn't run.
//
// When ctx ends during the Git rebuilds or the image checks, planRestarts
// still returns the plan with the error. The containers it didn't check keep
// the images they run. A Compose apply may have replaced containers by then,
// and the restart phase recreates the containers that need them.
//
// Parameters:
//   - log: Process logger.
//   - ctx: Context for cancellation and timeouts.
//   - client: Container client for the Git image builds, the listing of
//     dependents outside the session's listing, and the inspection of the
//     containers that others need and that Compose created.
//   - config: Update parameters.
//   - registrySession: The scan's registry session.
//   - gitSession: The session's Git monitor.
//   - restored: The containers that earlier sessions left stopped or cut off
//     from a replaced container and that the session didn't list.
//   - progress: Session progress that receives the rebuild results.
//   - graph: The session's dependency graph.
//   - allContainers: Every listed container.
//   - filteredContainers: The monitored containers, sorted in place.
//   - skipped: IDs of the containers the dependency phase skipped, the
//     self-dependents and cycle members.
//
// Returns:
//   - restarts: The containers to restart, in restart order. Nil when a
//     dependency sort or the listing of network dependents fails, or when ctx
//     ends before the Git rebuilds.
//   - applied: The containers that a Compose apply replaced or started again,
//     including dependents outside the session's listing. One that started
//     again before this session counts while a container is still cut off.
//   - listed: Every listed container and the ones found outside the session's
//     listing. Those are the restored containers, the dependents, and the
//     needed containers. Nil when planning fails before the Git rebuilds.
//   - err: Non-nil when a dependency sort or the listing of network
//     dependents fails, or when the end of ctx cuts the inspections, a Git
//     rebuild, or the image checks short.
//
//nolint:nonamedreturns // Same-type returns need names.
func planRestarts(
	log *zerolog.Logger,
	ctx context.Context,
	client Client,
	config updateParams.Params,
	registrySession *auth.Session,
	gitSession *rebuild.Session,
	restored []*container.Container,
	progress *state.Progress,
	graph *sorter.DependencyGraph,
	allContainers, filteredContainers []*container.Container,
	skipped map[container.ContainerID]struct{},
) (restarts, applied, listed []*container.Container, err error) {
	// Sort containers by dependencies to ensure correct update and restart order.
	// Skipped containers are placed after the others. Cycle members cannot be
	// ordered at all.
	// Every sort keeps only the graph's dependencies between the containers it
	// sorts, so leaving a container out cannot redirect a link to a different
	// container and form a cycle that the graph does not have.
	sortable := make([]*container.Container, 0, len(filteredContainers))
	unsortable := make([]*container.Container, 0, len(skipped))

	for _, c := range filteredContainers {
		if _, skip := skipped[c.ID()]; skip {
			unsortable = append(unsortable, c)
		} else {
			sortable = append(sortable, c)
		}
	}

	err = graph.Sort(log, sortable)
	if err != nil {
		return nil, nil, nil, sortFailed(log, "Failed to sort containers by dependencies", err)
	}

	// Write the order back, with the skipped containers last.
	copy(filteredContainers, sortable)
	copy(filteredContainers[len(sortable):], unsortable)

	// Collect all containers to restart: updates, and containers linked to
	// restarting ones, which restart without updating.
	allContainersToRestart := implicitrestart.Reconcile(log,
		graph,
		allContainers,
		filteredContainers,
		config,
		skipped,
	)

	// Sort containers to restart by dependencies to ensure correct update and restart order.
	err = graph.Sort(log, allContainersToRestart)
	if err != nil {
		return nil, nil, nil, sortFailed(log, "Failed to sort all containers to restart by dependencies", err)
	}

	// Log the number of containers prepared for restart.
	log.Debug().
		Int("restart_count", len(allContainersToRestart)).
		Msg("Prepared containers for restart")

	// The Git rebuilds can recreate containers through Compose, so the
	// containers outside the session's listing that may need rebinding are
	// listed first. A failed listing then leaves every container as it was.
	// The rebuilds never add a container to the plan. An empty plan can skip the
	// listing, except when an earlier session left containers to rebind or start.
	listed = slices.Concat(allContainers, restored)

	// A container left stopped may start unless the listing shows that one it
	// needs is down. The inspections below settle the ones that it lacks.
	startable := func(c *container.Container) bool {
		return c.IsLeftStopped() && !slices.ContainsFunc(listed, func(other *container.Container) bool {
			return c.NeedsRunning(other) && (!other.IsRunning() || other.IsRestarting())
		})
	}

	if len(allContainersToRestart) > 0 || slices.ContainsFunc(listed, startable) ||
		len(gitSession.IncludeApplied(nil, listed, config)) > 0 {
		unlistedDependents, err := client.ListDependents(ctx, listed)
		if err != nil {
			return nil, nil, nil, err //nolint:wrapcheck // The client's error already names the failed listing.
		}

		listed = slices.Concat(listed, unlistedDependents)

		unlistedNeeded, err := inspectNeeded(log, ctx, client, listed)
		if err != nil {
			return nil, nil, nil, err
		}

		allContainers = slices.Concat(allContainers, unlistedNeeded)
		listed = slices.Concat(listed, unlistedNeeded)
	}

	// A container stays in place while a dependent that is not recreated, such
	// as a job run in its network namespace, depends on it. Recreating it would
	// leave the dependent on a removed namespace, link, or volume. A container
	// that couldn't start again without one that is down stays in place too. The
	// holds come before the rebuilds because a Compose apply must leave a held
	// container alone too.
	held := implicitrestart.Hold(log,
		graph,
		allContainers,
		filteredContainers,
		config,
		skipped,
		gitSession.BuildOnlyIDs(allContainersToRestart, config),
		listed,
		gitSession.Running(listed),
		nil,
		gitSession.ComposeReplicas(allContainersToRestart, listed, config),
	)

	notRebound := make(map[container.ContainerID]struct{}, len(held))
	excluded := make(map[container.ContainerID]struct{}, len(skipped)+len(held))
	maps.Copy(excluded, skipped)

	exclude := func(held []implicitrestart.Held) {
		for _, h := range held {
			excluded[h.Container.ID()] = struct{}{}

			if !h.MayRebind() {
				notRebound[h.Container.ID()] = struct{}{}
			}
		}
	}
	exclude(held)

	if len(held) > 0 {
		allContainersToRestart = implicitrestart.Reconcile(log, graph, allContainers, filteredContainers, config, excluded)

		err = graph.Sort(log, allContainersToRestart)
		if err != nil {
			return nil, nil, nil, sortFailed(log, "Failed to sort all containers to restart by dependencies", err)
		}
	}

	// A Compose apply can also restart containers that are not in the plan.
	gitSession.KeepRunning(implicitrestart.KeepRunning(listed, config, notRebound), listed)

	// The plan is still completed when the session's end cuts a rebuild short,
	// because a Compose apply may already have replaced containers.
	gitFailed := make(map[container.ContainerID]error)
	rebuildErr := gitSession.PrepareRebuilds(
		log,
		ctx,
		client,
		allContainersToRestart,
		config,
		progress,
		gitFailed,
	)
	progress.UpdateFailed(log, gitFailed)

	applied = gitSession.IncludeApplied(nil, listed, config)

	// The checks' pulls and the rebuilds are the session's last writes to
	// image tags, so the image under each tag is now the one its container
	// would be recreated from. Compose tags an image it builds with the image
	// name of the service, which a registry container can share.
	recheckErr := holdUnverifiedImages(log, ctx, client, config, registrySession, gitSession, progress, filteredContainers)

	// The second Hold decides again which containers stay in place, since Compose
	// can start one that another waits for. A container that needs a Git rebuild
	// missed it and stays until the next session.
	held = slices.DeleteFunc(held, func(h implicitrestart.Held) bool {
		return !gitSession.NeedsRebuild(h.Container, config)
	})

	// The Compose applies leave alone a service that couldn't start. They know
	// from the checked-out project which containers its replacement needs. The
	// container itself may still need a rebind, if Compose or Watchtower replaces
	// the one whose network it joins.
	for _, c := range listed {
		if missing := gitSession.WaitsFor(c); missing != "" {
			held = append(held, implicitrestart.Held{Container: c, Dependent: nil, Replica: nil, Missing: missing})
		}
	}

	clear(excluded)
	clear(notRebound)
	maps.Copy(excluded, skipped)
	exclude(held)

	// Work out the implicit restarts again without the failed rebuilds, which are no longer stale.
	// Their dependents then stay running. The skipped and held containers stay out of the restarts.
	// No-restart builds stay out because every container in the plan is stopped.
	noRestartBuilds := gitSession.NoRestartBuiltIDs(config)
	maps.Copy(excluded, noRestartBuilds)
	maps.Copy(notRebound, noRestartBuilds)

	// A failed rebuild or a refused image can leave a container down that another
	// one in the plan needs. An apply that failed partway can also replace one
	// container that another needs and leave a second one down. Compose has
	// finished by now, so a replica that it removed must not count as one that it
	// starts.
	heldAfter := implicitrestart.Hold(log,
		graph,
		allContainers,
		filteredContainers,
		config,
		excluded,
		notRebound,
		listed,
		gitSession.Running(listed),
		applied,
		nil,
	)
	held = append(held, heldAfter...)
	exclude(heldAfter)

	discardWaitingUpdates(held)

	allContainersToRestart = implicitrestart.Reconcile(
		log,
		graph,
		allContainers,
		filteredContainers,
		config,
		excluded,
	)

	err = graph.Sort(log, allContainersToRestart)
	if err != nil {
		return nil, applied, listed, sortFailed(log, "Failed to sort all containers to restart by dependencies", err)
	}

	// The containers that need a container Compose applied are rebound too,
	// which happens before the plan drops the applied ones. That includes a
	// container a failed or unmatched apply replaced, which left the plan
	// earlier. A container the dependency phase skipped is still rebound, since
	// it keeps the image it runs and would otherwise stay bound to the removed
	// container. A no-restart build and a held container keep running as they
	// are. If another container uses the IPC or PID namespace of one, that one
	// is rebound only when a container it needs is recreated.
	planned := allContainersToRestart
	maps.Copy(notRebound, implicitrestart.KeepNamespaces(
		slices.Concat(planned, gitSession.Replaced(listed)),
		listed,
	))

	allContainersToRestart = implicitrestart.Rebind(log,
		graph,
		gitSession.IncludeApplied(planned, listed, config),
		listed,
		config,
		notRebound,
	)

	// Compose already recreated or started the containers it applied. Do not
	// recreate them from the inspect data of the listing. A running one that it
	// only restarted stays if it was in the plan before the rebind.
	allContainersToRestart = slices.DeleteFunc(
		gitSession.ExcludeApplied(allContainersToRestart),
		func(c *container.Container) bool { return !c.IsRebinding() && !slices.Contains(planned, c) },
	)

	// Compose names a joined container by its ID when it creates a container,
	// so a container it created above that joins a container Watchtower
	// recreates keeps the ID that the replacement makes stale. The listing
	// came before the rebuilds, so these containers and the stopped ones that
	// Compose started are inspected now and rebound. The rebind above took the
	// running ones that it restarted as part of the plan, so they are rebound
	// here too. A container that joins an applied container is left alone
	// because Compose created it against that container's replacement, which is
	// not on the list.
	var uninspected []*container.Container

	candidates := gitSession.ExcludeApplied(listed)

	if ids := gitSession.ComposeContainerIDs(); len(ids) > 0 && len(allContainersToRestart) > 0 {
		composeCreated, failed := inspectUnlisted(log, ctx, client, config, ids, candidates)
		candidates = slices.Concat(candidates, composeCreated)
		allContainersToRestart = implicitrestart.Rebind(log, graph, allContainersToRestart, candidates, config, notRebound)

		uninspected = slices.DeleteFunc(gitSession.RunningCompose(listed), func(c *container.Container) bool {
			_, uninspectable := failed[c.ID()]

			return !uninspectable
		})
	}

	// The containers Compose created did not exist when the holds were
	// decided. The session checks the plan again for a running dependent that
	// Watchtower doesn't recreate. That check leaves out the containers Compose
	// replaced, since they no longer run whatever their listing says. A
	// container that Compose created or started but that could not be inspected
	// isn't rebound, so it holds the containers it needs.
	allContainersToRestart, heldLate := implicitrestart.ExcludeHeld(
		graph,
		allContainersToRestart,
		candidates,
		uninspected,
		nil,
	)
	held = append(held, heldLate...)

	reportHeld(log, progress, held, uninspected)

	if rebuildErr != nil {
		return allContainersToRestart, applied, listed, rebuildErr //nolint:wrapcheck // The error already says the Git rebuilds ended early.
	}

	return allContainersToRestart, applied, listed, recheckErr
}

// discardWaitingUpdates drops the updates of the containers that wait for one
// that doesn't run and that can still be rebound.
//
// A rebind recreates such a container from the image it ran. As a stale one, it
// would count as updated and keep the labels of its new image, so the next
// session would take it for current.
//
// Parameters:
//   - held: The containers kept in place.
func discardWaitingUpdates(held []implicitrestart.Held) {
	for _, h := range held {
		if h.MayRebind() {
			h.Container.SetStale(false)
			provenance.DiscardUpdate(h.Container)
		}
	}
}

// reportHeld reports the containers kept in place as skipped and logs why each
// one waits.
//
// The first log line about a problem is a warning and later ones are debug lines.
//
// Parameters:
//   - log: Process logger.
//   - progress: Session progress that receives the skip reasons.
//   - held: The containers kept in place.
//   - uninspected: The containers that Compose started and that Docker couldn't
//     inspect.
func reportHeld(log *zerolog.Logger, progress *state.Progress, held []implicitrestart.Held, uninspected []*container.Container) {
	skips := make(map[container.ContainerID]error, len(held))

	for _, hold := range held {
		if hold.Missing != "" {
			skips[hold.Container.ID()] = fmt.Errorf("%w: %s", errNeededNotRunning, hold.Missing)

			log.WithLevel(scanProblems.Level("needed container not running", string(hold.Container.ID()), hold.Missing)).
				Str("container", hold.Container.Name()).
				Str("needs", hold.Missing).
				Msg(logging.NeededNotRunning)

			continue
		}

		// The log already has a warning that Docker couldn't inspect the
		// dependent. A line for each waiting container would repeat it.
		if slices.Contains(uninspected, hold.Dependent) && !hold.Dependent.NeedsRunning(hold.Container) {
			skips[hold.Container.ID()] = fmt.Errorf("%w: %s", errDependentUninspected, hold.Dependent.Name())

			continue
		}

		event := log.WithLevel(scanProblems.Level("dependent not recreated", string(hold.Container.ID()), string(hold.Dependent.ID()))).
			Str("container", hold.Container.Name()).
			Str("dependent", hold.Dependent.Name())

		reason, msg := errDependentNotRecreated, logging.DependentNotRecreated
		if hold.Replica != nil {
			reason, msg = errReplicaNotRecreated, logging.ReplicaNotRecreated
			event = event.Str("replica", hold.Replica.Name())
		}

		skips[hold.Container.ID()] = fmt.Errorf("%w: %s", reason, hold.Dependent.Name())

		event.Msg(msg)
	}

	progress.UpdateSkipped(log, skips)
}

// sortFailed logs a failure to order the containers by dependency and returns
// the error that ends the session.
//
// Parameters:
//   - log: Process logger. The failure is logged at debug.
//   - msg: Log message naming the failed step.
//   - err: The failure.
//
// Returns:
//   - error: err, wrapped in the error for a failed dependency sort.
func sortFailed(log *zerolog.Logger, msg string, err error) error {
	log.Debug().
		Err(err).
		Msg(msg)

	return fmt.Errorf("%w: %w", errSortDependenciesFailed, err)
}

// inspectNeeded inspects the containers that the listed ones need to start and
// that the listing lacks.
//
// The listing leaves out the infra container of a Podman pod. It also leaves out
// paused containers, although others can still join them. A container that
// Docker can't inspect counts as one that doesn't run, which makes those that
// need it wait.
//
// Parameters:
//   - log: Process logger.
//   - ctx: Context for the inspections.
//   - client: Container client.
//   - listed: The containers the session listed.
//
// Returns:
//   - []*container.Container: The inspected containers that run. A container
//     that keeps restarting doesn't count.
//   - error: Non-nil when ctx ends.
func inspectNeeded(
	log *zerolog.Logger,
	ctx context.Context,
	client Client,
	listed []*container.Container,
) ([]*container.Container, error) {
	var running []*container.Container

	seen := make(map[string]struct{})

	for _, c := range listed {
		// The session doesn't start any other container again.
		if !c.IsRunning() && !c.IsLeftStopped() && !c.IsStale() {
			continue
		}

		for _, name := range c.MissingToStart(listed) {
			if _, done := seen[name]; done {
				continue
			}

			seen[name] = struct{}{}

			// Docker accepts a name in place of an ID.
			needed, err := client.GetContainer(ctx, container.ContainerID(name))

			switch {
			case err == nil:
				// Another reference can use the other of its name and ID.
				seen[needed.Name()] = struct{}{}
				seen[string(needed.ID())] = struct{}{}

				if needed.IsRunning() && !needed.IsRestarting() {
					running = append(running, needed)
				}
			case ctx.Err() != nil:
				return nil, fmt.Errorf("inspect needed container: %w", err)
			default:
				log.Debug().
					Err(err).
					Str("container", c.Name()).
					Str("needs", name).
					Msg("Needed container not found or not inspected")
			}
		}
	}

	return running, nil
}

// inspectUnlisted inspects each container of ids that listed does not hold.
//
// A container removed since Compose created it is left out, since it has no
// network left to rebind. A container whose inspection fails otherwise is
// left out with a warning, since it may keep the network of a container that
// is recreated. The inspections go on after ctx ends, each bounded by the
// stop timeout plus 30 seconds, because the restart phase still recreates
// the containers that need a container Compose replaced.
//
// Parameters:
//   - log: Process logger.
//   - ctx: The session's context.
//   - client: Container client.
//   - config: Update parameters holding the stop timeout.
//   - ids: IDs of the containers to inspect.
//   - listed: Containers already listed, which are not inspected again.
//
// Returns:
//   - []*container.Container: The inspected containers, in the order of ids.
//   - map[container.ContainerID]struct{}: The IDs whose inspection failed,
//     without those of removed containers.
func inspectUnlisted(
	log *zerolog.Logger,
	ctx context.Context,
	client Client,
	config updateParams.Params,
	ids []container.ContainerID,
	listed []*container.Container,
) ([]*container.Container, map[container.ContainerID]struct{}) {
	held := make(map[container.ContainerID]bool, len(listed)+len(ids))
	for _, c := range listed {
		held[c.ID()] = true
	}

	var inspected []*container.Container

	failed := make(map[container.ContainerID]struct{})

	for _, containerID := range ids {
		if held[containerID] {
			continue
		}

		held[containerID] = true

		inspectCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), config.DetachedTimeout())
		c, err := client.GetContainer(inspectCtx, containerID)

		cancel()

		switch {
		case err == nil:
			inspected = append(inspected, c)
		case cerrdefs.IsNotFound(err):
			// The container was removed since Compose created it, so there is
			// no network to rebind.
		default:
			failed[containerID] = struct{}{}

			log.Warn().
				Err(err).
				Str("container_id", containerID.ShortID()).
				Msg(logging.ComposeContainerUninspected)
		}
	}

	return inspected, failed
}

// monitoredContainers returns the containers of allContainers that the filter
// selects, or every container for a nil filter.
//
// The result is never nil, so lifecycle hooks can tell an empty selection from
// an uninitialized list.
//
// Parameters:
//   - allContainers: Every listed container.
//   - filter: The container filter, or nil for every container.
//
// Returns:
//   - []*container.Container: The monitored containers, in listed order.
func monitoredContainers(allContainers []*container.Container, filter filters.Filter) []*container.Container {
	monitored := make([]*container.Container, 0, len(allContainers))

	for _, c := range allContainers {
		if filter == nil || filter(c) {
			monitored = append(monitored, c)
		}
	}

	return monitored
}

// unmonitoredContainers returns the containers of allContainers that are not
// among the monitored containers.
//
// Parameters:
//   - allContainers: Every listed container.
//   - monitored: The monitored containers.
//
// Returns:
//   - []*container.Container: The other containers, in listed order.
func unmonitoredContainers(allContainers, monitored []*container.Container) []*container.Container {
	isMonitored := make(map[container.ContainerID]bool, len(monitored))
	for _, c := range monitored {
		isMonitored[c.ID()] = true
	}

	unmonitored := make([]*container.Container, 0, max(len(allContainers)-len(monitored), 0))

	for _, c := range allContainers {
		if !isMonitored[c.ID()] {
			unmonitored = append(unmonitored, c)
		}
	}

	return unmonitored
}
