package rebuild

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog"

	dockerContainer "github.com/moby/moby/api/types/container"

	composeApply "github.com/nicholas-fedor/watchtower/internal/compose/apply"
	composeLabels "github.com/nicholas-fedor/watchtower/internal/compose/labels"
	composeProject "github.com/nicholas-fedor/watchtower/internal/compose/project"
	"github.com/nicholas-fedor/watchtower/internal/container"
	"github.com/nicholas-fedor/watchtower/internal/container/oci"
	"github.com/nicholas-fedor/watchtower/internal/container/provenance"
	"github.com/nicholas-fedor/watchtower/internal/git"
	"github.com/nicholas-fedor/watchtower/internal/git/project"
	"github.com/nicholas-fedor/watchtower/internal/observability/logging"
	updateConfig "github.com/nicholas-fedor/watchtower/internal/settings/config/update"
	updateParams "github.com/nicholas-fedor/watchtower/internal/update/params"
	"github.com/nicholas-fedor/watchtower/internal/update/state"
)

// Applier loads a Compose project and applies selected services.
type Applier interface {
	// Apply loads the project, merges Labels, and runs compose up or build.
	//
	// Parameters:
	//   - ctx: Cancellation and timeout. Its logger receives the failures
	//     that do not change the result.
	//   - req: Project, services, labels, and build-only flag.
	//
	// Returns:
	//   - composeApply.Report: The services and their dependencies after apply.
	//     After a failed compose up, it has the instances compose ps still
	//     reports. A build-only apply leaves the dependencies out. The services
	//     and containers are empty when the listing fails. Waiting names the
	//     services that the apply left alone.
	//   - error: Non-nil when load, compose up, or a build-only apply fails, or
	//     when a started container fails or is missing. A cancellation that
	//     ends the wait for ready containers is not an error.
	Apply(ctx context.Context, req composeApply.Request) (composeApply.Report, error)
}

// The Compose client applies the projects that a session checks out.
var _ Applier = (*composeApply.Client)(nil)

// composeService identifies a service of a Compose project.
type composeService struct {
	// project is the name of the Compose project.
	project string
	// name is the name of the service.
	name string
}

// Session holds watcher results for one Update() invocation.
type Session struct {
	// apply runs the session's Compose applies.
	apply Applier
	// client checks Git refs and authenticates Git URL builds. A nil client
	// turns Git monitoring off for the session.
	client *git.Client
	// checkout moves a Compose project directory to a commit. NewSession sets
	// the project package's checkout, and tests replace it.
	checkout func(ctx context.Context, dir, commit string, opts project.CheckoutOptions) error
	// results holds the Git check result of each watched container.
	results map[container.ContainerID]git.CheckResult
	// built holds the image each rebuilt container got. A no-restart Compose
	// build that doesn't report an image ID records its commit as a git:
	// placeholder.
	built map[container.ContainerID]container.ImageID
	// applied holds the IDs of the containers a Compose apply replaced,
	// including one whose result matched no instance and one a failed apply
	// replaced before it failed.
	applied map[container.ContainerID]struct{}
	// keepRunning holds the IDs of the containers that no Compose apply may
	// restart.
	keepRunning map[container.ContainerID]struct{}
	// listed holds the host's containers from before the applies.
	listed []*container.Container
	// reserved holds the image names that containers outside Git monitoring
	// are about to update to.
	reserved map[string]struct{}
	// reported holds the Compose services that the session's applies reported,
	// including the ones that have no containers left.
	reported map[composeService]struct{}
	// waiting holds the name or ID of the container that each container left
	// alone by a Compose apply needs to start and that doesn't run.
	waiting map[container.ContainerID]string
	// created holds the containers Compose reported after the session's
	// applies that recreate containers. The latest report on a service replaces
	// the earlier ones.
	created []composeApply.Container
	// mu guards the session's maps and the list of created containers, since
	// the session's Git checks run in parallel.
	mu sync.Mutex
}

// NewSession constructs an empty session for one Update() call.
//
// Parameters:
//   - client: Git monitor client. May be unused when no container is monitored.
//   - apply: Applier for the session's Compose applies.
//
// Returns:
//   - *Session: Session with empty result and built maps.
func NewSession(client *git.Client, apply Applier) *Session {
	return &Session{
		client:   client,
		apply:    apply,
		checkout: project.Checkout,
		results:  make(map[container.ContainerID]git.CheckResult),
		built:    make(map[container.ContainerID]container.ImageID),
		applied:  make(map[container.ContainerID]struct{}),
		reserved: make(map[string]struct{}),
		reported: make(map[composeService]struct{}),
		waiting:  make(map[container.ContainerID]string),
	}
}

// Watching reports whether Git monitoring applies to a container in this session.
//
// Parameters:
//   - log: Process logger.
//   - c: Container to inspect.
//   - params: Update parameters.
//
// Returns:
//   - bool: True when the session should check Git instead of the registry.
func (s *Session) Watching(log *zerolog.Logger, c *container.Container, params updateParams.Params) bool {
	if s == nil || s.client == nil {
		return false
	}

	return provenance.ShouldMonitor(log, c, params.Git)
}

// PrepareRebuilds applies stale Git-associated containers.
//
// The compose-dir label or the compose-project configuration option selects a
// local path context. Watchtower checks out the Compose project directory, then
// runs compose up or compose build.
// Git labels alone use a Git URL context. The Docker daemon clones that URL.
//
// Failures are recorded in failed and those containers are unmarked stale so
// the current session does not stop them. Checkout and build failures leave the
// running instance untouched. Compose apply failures report that Docker Compose
// may have partially recreated the batch. An unreadable compose project
// directory is not recorded in failed. That container is unmarked stale, marked
// skipped when progress is set, and is not rebuilt from a Git URL.
//
// Parameters:
//   - log: Process logger.
//   - ctx: Cancellation and timeout.
//   - docker: Docker client used for ImageBuild.
//   - containers: Candidates already marked stale.
//   - params: Update parameters.
//   - progress: Session progress, or nil.
//   - failed: Map to record per-container build errors.
//
// Returns:
//   - error: Non-nil when the end of ctx made a rebuild fail. It wraps ctx's
//     error. The failed map contains the error of every rebuild that failed.
func (s *Session) PrepareRebuilds(
	log *zerolog.Logger,
	ctx context.Context,
	docker ImageBuilder,
	containers []*container.Container,
	params updateParams.Params,
	progress *state.Progress,
	failed map[container.ContainerID]error,
) error {
	if s == nil || s.client == nil {
		return nil
	}

	// endErr is ctx's error when the end of ctx made a rebuild fail.
	var endErr error

	var remote []*container.Container

	var batches composeBatches

	ordered := orderedComposeContainers(log, containers, params.UseComposeDependsOn)

	for _, c := range ordered {
		result, watched := s.result(c.ID())
		if c.IsStale() && !watched {
			s.reserved[familiarImage(c.ImageName())] = struct{}{}

			continue
		}

		if !s.NeedsRebuild(c, params) {
			continue
		}

		if s.reuseUnrestartedBuild(log, c, result, params, progress) {
			continue
		}

		ref, err := composeProject.ResolveProjectDir(containerLabels(c), params.ComposeProjects)
		if err != nil {
			c.SetStale(false)

			if progress != nil {
				progress.AddSkipped(log, c, err, params)
			}

			log.Warn().
				Err(err).
				Str("container", c.Name()).
				Str("image", c.ImageName()).
				Msg(logging.ComposeDirUnreadable)

			continue
		}

		if ref.Dir == "" {
			remote = append(remote, c)

			continue
		}

		batches.add(ref, composeMember{container: c, result: result})
	}

	for _, batch := range batches.inDependencyOrder(log, containers, params.UseComposeDependsOn) {
		err := s.applyCompose(log, ctx, batch, params, progress, failed)
		if endedBySession(ctx, err) {
			endErr = ctx.Err()
		}
	}

	for _, c := range remote {
		result, _ := s.result(c.ID())

		err := s.build(log, ctx, docker, c, result, params, progress)
		if endedBySession(ctx, err) {
			endErr = ctx.Err()
		}

		if err != nil {
			failed[c.ID()] = err
			c.SetStale(false)
			withGitMeta(log.Warn().
				Err(err).
				Str("container", c.Name()).
				Str("image", c.ImageName()),
				c, params, result.Tag, result.Commit).
				Msg(logging.GitBuildFailed)
		}
	}

	// No-restart leaves these containers running with their old stamp. Record
	// each image with its commit so a later session reuses it.
	if params.NoRestart {
		s.mu.Lock()
		for id, image := range s.built {
			s.client.RecordUnrestartedBuild(id, s.results[id].Commit, image)
		}
		s.mu.Unlock()
	}

	if endErr != nil {
		return fmt.Errorf("git rebuilds ended early: %w", endErr)
	}

	return nil
}

// KeepRunning sets the containers that the session's Compose applies must not
// restart. The caller sets them before [Session.PrepareRebuilds].
//
// Parameters:
//   - containerIDs: IDs of the containers.
//   - listed: Containers the session listed. A running one also keeps the
//     container running whose IPC or PID namespace it uses, unless Compose
//     restarts both. The applies look among them for the ones that Compose
//     replaced.
func (s *Session) KeepRunning(containerIDs map[container.ContainerID]struct{}, listed []*container.Container) {
	if s == nil {
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	s.keepRunning, s.listed = containerIDs, listed
}

// ExcludeApplied drops the listed containers whose inspect data is out of date
// after a Compose apply. These are the ones it replaced and the stopped ones it
// started.
//
// Parameters:
//   - containers: Full candidate list.
//
// Returns:
//   - []*container.Container: Containers that may still use inspect recreate.
func (s *Session) ExcludeApplied(containers []*container.Container) []*container.Container {
	if s == nil {
		return containers
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	kept := make([]*container.Container, 0, len(containers))

	for _, c := range containers {
		// A container that ran before is recreated the same way after a
		// restart, so its inspect data still serves.
		_, replaced := s.applied[c.ID()]
		_, runs := s.startAfterApply(c.ID())

		if replaced || (runs && !c.IsRunning()) {
			continue
		}

		kept = append(kept, c)
	}

	return kept
}

// IncludeApplied adds the listed containers that a Compose apply replaced or
// started again to the restart plan, unless the plan already holds them.
//
// The plan can lack such a container, while the containers that need it still
// have to be rebound to its replacement or its new network namespace. Once
// they're rebound, the caller drops it again.
//
// An earlier session can end after Compose started a container again but before
// the containers that need it are rebound. Such a container is added too while a
// running one is still cut off from its network, if this session applies its
// Compose project.
//
// Parameters:
//   - plan: Containers to restart, in restart order.
//   - all: Containers the session listed.
//   - params: Update parameters.
//
// Returns:
//   - []*container.Container: The plan, followed by the replaced and started
//     containers it lacked.
func (s *Session) IncludeApplied(
	plan, all []*container.Container,
	params updateParams.Params,
) []*container.Container {
	if s == nil {
		return plan
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	inPlan := make(map[container.ContainerID]struct{}, len(plan))
	for _, c := range plan {
		inPlan[c.ID()] = struct{}{}
	}

	for _, c := range all {
		if _, planned := inPlan[c.ID()]; planned {
			continue
		}

		// The container gets new namespaces with each start, even if it ran when
		// the session listed it. An unknown start time counts as a new start,
		// because the containers that need this one may have lost their network.
		_, replaced := s.applied[c.ID()]
		started, runs := s.startAfterApply(c.ID())
		listedStart, _ := c.StartedAt()

		if replaced || (runs && (started.IsZero() || !started.Equal(listedStart))) ||
			(s.cutsOff(c, all) && s.appliesProjectOf(c, all, params)) {
			plan = append(plan, c)
		}
	}

	return plan
}

// AcceptReplaced ends the Compose retries of the containers that the session
// built from a Git URL and replaced.
//
// A container from a failed Compose apply gets a Git URL build when nothing
// opts its Compose project in. A failed replacement leaves that container in
// place, so only a replaced one ends its retries.
//
// Parameters:
//   - containers: The containers that went through the restart phase.
//   - progress: Session progress, which holds the ID of each replacement.
func (s *Session) AcceptReplaced(containers []*container.Container, progress *state.Progress) {
	if s == nil {
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	for _, c := range containers {
		if _, built := s.built[c.ID()]; !built {
			continue
		}

		status := progress.StatusOf(c.ID())
		if status != nil && status.NewContainerID() != "" {
			s.client.AcceptBuild(c)
		}
	}
}

// NoRestartBuiltIDs returns a snapshot of container IDs built during a no-restart update.
//
// Parameters:
//   - params: Update parameters.
//
// Returns:
//   - map[container.ContainerID]struct{}: Built container IDs, or nil when restart is enabled.
func (s *Session) NoRestartBuiltIDs(params updateParams.Params) map[container.ContainerID]struct{} {
	if s == nil || !params.NoRestart {
		return nil
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	ids := make(map[container.ContainerID]struct{}, len(s.built))
	for id := range s.built {
		ids[id] = struct{}{}
	}

	return ids
}

// BuildOnlyIDs returns the IDs of the given containers that the session
// rebuilds without recreating, which it does when the no-restart configuration
// option is set.
//
// Parameters:
//   - containers: Containers to check.
//   - params: Update parameters.
//
// Returns:
//   - map[container.ContainerID]struct{}: The IDs, or nil without the
//     no-restart configuration option.
func (s *Session) BuildOnlyIDs(
	containers []*container.Container,
	params updateParams.Params,
) map[container.ContainerID]struct{} {
	if s == nil || !params.NoRestart {
		return nil
	}

	ids := make(map[container.ContainerID]struct{})

	for _, c := range containers {
		if s.NeedsRebuild(c, params) {
			ids[c.ID()] = struct{}{}
		}
	}

	return ids
}

// ComposeReplicas returns the other replicas that Compose recreates when the
// session applies the service of a container.
//
// The result includes replicas outside the session, since Compose finds them by
// their labels. It has an entry for every container that Compose recreates, also
// for one without other replicas.
//
// Parameters:
//   - containers: Containers to check.
//   - listed: Containers the session listed.
//   - params: Update parameters.
//
// Returns:
//   - map[container.ContainerID][]*container.Container: The replicas by the ID
//     of the container. Nil with the no-restart configuration option, which
//     recreates nothing.
func (s *Session) ComposeReplicas(
	containers, listed []*container.Container,
	params updateParams.Params,
) map[container.ContainerID][]*container.Container {
	if s == nil || params.NoRestart {
		return nil
	}

	replicas := make(map[container.ContainerID][]*container.Container)

	for _, c := range containers {
		if c.ComposeService() == "" || !s.NeedsRebuild(c, params) || !hasProjectDir(c, params) {
			continue
		}

		replicas[c.ID()] = nil

		for _, other := range listed {
			if other.ID() != c.ID() && serviceOf(other) == serviceOf(c) {
				replicas[c.ID()] = append(replicas[c.ID()], other)
			}
		}
	}

	return replicas
}

// Replaced returns the listed containers that a Compose apply replaced.
//
// Parameters:
//   - all: Containers the session listed.
//
// Returns:
//   - []*container.Container: The replaced containers, in listing order.
func (s *Session) Replaced(all []*container.Container) []*container.Container {
	if s == nil {
		return nil
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	return slices.DeleteFunc(slices.Clone(all), func(c *container.Container) bool {
		_, replaced := s.applied[c.ID()]

		return !replaced
	})
}

// ComposeContainerIDs returns the IDs of the containers that Compose reported
// after the session's applies, including an apply that failed partway.
//
// A build-only apply leaves the running containers in place, so it adds none.
//
// Returns:
//   - []container.ContainerID: The reported container IDs, in apply order.
func (s *Session) ComposeContainerIDs() []container.ContainerID {
	if s == nil {
		return nil
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	var ids []container.ContainerID
	for _, item := range s.created {
		ids = append(ids, item.ID)
	}

	return ids
}

// RunningCompose returns the running containers that Compose reported, as they
// were right after the apply.
//
// If Docker couldn't inspect a container then, its listed data takes the place
// of the inspection. A container that the session didn't list has only its ID
// and its name.
//
// Parameters:
//   - listed: Containers the session listed.
//
// Returns:
//   - []*container.Container: The containers, in apply order.
func (s *Session) RunningCompose(listed []*container.Container) []*container.Container {
	if s == nil {
		return nil
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	var running []*container.Container

	for _, item := range s.created {
		if !item.Running {
			continue
		}

		c := item.Inspected
		if c == nil {
			// The network mode and the links of a container never change, so
			// the listed data still applies to one that Compose kept.
			i := slices.IndexFunc(listed, func(c *container.Container) bool { return c.ID() == item.ID })
			if i >= 0 {
				c = listed[i]
			} else {
				c = container.NewContainer(nil, &dockerContainer.InspectResponse{ID: string(item.ID), Name: item.Name}, nil)
			}
		}

		running = append(running, c)
	}

	return running
}

// Running returns the containers that run after the session's Compose applies.
//
// A container that Compose replaced counts while its replacement runs, so that a
// reference to the old ID still leads to a running container. A container that
// keeps restarting doesn't count.
//
// Parameters:
//   - listed: Containers the session listed.
//
// Returns:
//   - []*container.Container: The listed containers that run, followed by the
//     running ones that Compose reported and the session didn't list.
func (s *Session) Running(listed []*container.Container) []*container.Container {
	running := slices.DeleteFunc(slices.Clone(listed), func(c *container.Container) bool { return !s.stillRuns(c) })

	for _, c := range s.RunningCompose(listed) {
		if !slices.ContainsFunc(listed, func(known *container.Container) bool { return known.ID() == c.ID() }) {
			running = append(running, c)
		}
	}

	return running
}

// WaitsFor returns the container that one left alone by a Compose apply waits
// for.
//
// Parameters:
//   - c: A container the session listed.
//
// Returns:
//   - string: The name or ID of the missing container. Empty when no apply left
//     the waiting one alone or when another apply of the session replaced it.
func (s *Session) WaitsFor(c *container.Container) string {
	if s == nil {
		return ""
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	// Applies with different config files can include the same service. The one
	// that replaces its containers ends the wait that the other one recorded.
	if _, replaced := s.applied[c.ID()]; replaced {
		return ""
	}

	return s.waiting[c.ID()]
}

// NeedsRebuild reports whether a container is a stale Git-associated container that may be rebuilt.
//
// Parameters:
//   - c: Candidate container.
//   - params: Update parameters.
//
// Returns:
//   - bool: True when a Git apply backend should run.
func (s *Session) NeedsRebuild(c *container.Container, params updateParams.Params) bool {
	if c == nil || !c.IsStale() {
		return false
	}

	result, ok := s.result(c.ID())
	if !ok || !result.Stale {
		return false
	}

	return Allowed(c, params.Policy)
}

// store records the Git check result of a container.
//
// Parameters:
//   - containerID: Container identity.
//   - result: Check outcome from the Git client.
//
// Returns:
//   - none.
func (s *Session) store(containerID container.ContainerID, result git.CheckResult) {
	if s == nil {
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	s.results[containerID] = result
}

// result returns the stored Git check result of a container.
//
// Parameters:
//   - containerID: Container identity.
//
// Returns:
//   - git.CheckResult: Stored result.
//   - bool: True when a result was stored.
func (s *Session) result(containerID container.ContainerID) (git.CheckResult, bool) {
	if s == nil {
		return git.CheckResult{}, false
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	result, ok := s.results[containerID]

	return result, ok
}

// stillRuns reports whether a listed container or its replacement runs after the
// session's Compose applies.
//
// Parameters:
//   - c: A container the session listed.
//
// Returns:
//   - bool: The state from the latest Compose report. Without a report on the
//     container's service, it's the listed state.
func (s *Session) stillRuns(c *container.Container) bool {
	listedRuns := c.IsRunning() && !c.IsRestarting()
	if s == nil {
		return listedRuns
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	i := slices.IndexFunc(s.created, func(item composeApply.Container) bool { return item.ID == c.ID() })
	if i < 0 {
		i = slices.IndexFunc(s.created, func(item composeApply.Container) bool {
			return strings.TrimPrefix(item.Name, "/") == c.Name()
		})
	}

	if i >= 0 {
		return s.created[i].Running
	}

	// A report lists every container of a service, so Compose removed one that is
	// missing from it. One-off containers aren't listed and have no service here.
	// Without a report, the listed state stays, since the listing can fail after
	// an apply that worked.
	_, removed := s.reported[serviceOf(c)]

	return listedRuns && !removed
}

// cutsOff reports whether a running container has lost the network it joins
// because the container that provides it started again. The caller holds the
// session's lock.
//
// Parameters:
//   - c: The container that provides the network.
//   - all: Containers the session listed.
//
// Returns:
//   - bool: True when a container that joins the network started before its
//     provider.
func (s *Session) cutsOff(c *container.Container, all []*container.Container) bool {
	// Rebinding to a container that keeps crashing would only fail.
	started, known := s.runningSince(c)
	if !known || c.IsRestarting() {
		return false
	}

	return slices.ContainsFunc(all, func(other *container.Container) bool {
		otherStarted, known := s.runningSince(other)

		return known && other.JoinsNetworkOf(c) && otherStarted.Before(started)
	})
}

// startAfterApply returns the start time of a container that ran after a Compose
// apply, including one that failed. The caller holds the session's lock.
//
// Parameters:
//   - containerID: ID of the container.
//
// Returns:
//   - time.Time: The start time. Zero when it isn't known.
//   - bool: False when Compose didn't report the container as running.
func (s *Session) startAfterApply(containerID container.ContainerID) (time.Time, bool) {
	i := slices.IndexFunc(s.created, func(item composeApply.Container) bool { return item.ID == containerID && item.Running })
	if i < 0 {
		return time.Time{}, false
	}

	if s.created[i].Inspected == nil {
		return time.Time{}, true
	}

	started, _ := s.created[i].Inspected.StartedAt()

	return started, true
}

// runningSince returns when a running container last started, after any Compose
// apply of the session. The caller holds the session's lock.
//
// Parameters:
//   - c: A container the session listed.
//
// Returns:
//   - time.Time: The start time.
//   - bool: False when the time isn't known, when the container doesn't run or
//     when Compose replaced it.
func (s *Session) runningSince(c *container.Container) (time.Time, bool) {
	if _, replaced := s.applied[c.ID()]; replaced {
		return time.Time{}, false
	}

	if started, runs := s.startAfterApply(c.ID()); runs {
		return started, !started.IsZero()
	}

	if !c.IsRunning() {
		return time.Time{}, false
	}

	return c.StartedAt()
}

// appliesProjectOf reports whether the session applies the Compose project of
// a container when its Git repository has a new commit. The caller holds the
// session's lock.
//
// Parameters:
//   - c: A container of the project, which may be unmonitored.
//   - all: Containers the session listed.
//   - params: Update parameters.
//
// Returns:
//   - bool: True when the session checks Git for a container of the project and
//     may recreate it through Compose.
func (s *Session) appliesProjectOf(c *container.Container, all []*container.Container, params updateParams.Params) bool {
	name := composeLabels.GetProjectName(containerLabels(c))
	if name == "" || params.NoRestart {
		return false
	}

	return slices.ContainsFunc(all, func(member *container.Container) bool {
		_, checked := s.results[member.ID()]

		return checked && composeLabels.GetProjectName(containerLabels(member)) == name &&
			Allowed(member, params.Policy) && hasProjectDir(member, params)
	})
}

// serviceOf returns the Compose service that a container belongs to.
//
// Parameters:
//   - c: A container.
//
// Returns:
//   - composeService: The service. Its name is empty for a one-off container and
//     for one that Compose didn't create.
func serviceOf(c *container.Container) composeService {
	return composeService{project: composeLabels.GetProjectName(containerLabels(c)), name: c.ComposeService()}
}

// hasProjectDir reports whether the session can apply the local Compose project
// of a container, which takes a readable project directory.
//
// Parameters:
//   - c: Git-watched container.
//   - params: Update parameters.
//
// Returns:
//   - bool: True when the container's project directory resolves.
func hasProjectDir(c *container.Container, params updateParams.Params) bool {
	ref, err := composeProject.ResolveProjectDir(containerLabels(c), params.ComposeProjects)

	return err == nil && ref.Dir != ""
}

// reuseUnrestartedBuild records an image an earlier session built from the
// same commit, when the no-restart configuration option left the container
// running.
//
// The running container keeps its old stamp. Every check finds it stale for
// that commit until it is recreated. Reusing the image keeps it stale in the
// report and out of the restart phase without building the commit again.
//
// Parameters:
//   - log: Process logger.
//   - c: Stale associated container.
//   - result: The container's Git check result.
//   - params: Update parameters.
//   - progress: Session progress, or nil.
//
// Returns:
//   - bool: True when an earlier image was reused and no build is needed.
func (s *Session) reuseUnrestartedBuild(
	log *zerolog.Logger,
	c *container.Container,
	result git.CheckResult,
	params updateParams.Params,
	progress *state.Progress,
) bool {
	if !params.NoRestart {
		return false
	}

	image := s.client.UnrestartedBuild(c.ID(), result.Commit)
	if image == "" {
		return false
	}

	s.mu.Lock()
	s.built[c.ID()] = image
	s.mu.Unlock()

	log.Debug().
		Str("container", c.Name()).
		Str("commit", provenance.ShortCommit(result.Commit)).
		Str("image_id", image.ShortID()).
		Msg("Image for this commit was already built. Recreate the container to use it")

	// The changelog line was logged when the image was built. Logging it again
	// would repeat the notification every session.
	reportGitImage(log, progress, c, image, result, params)

	return true
}

// Allowed reports whether a Git-watched container may be rebuilt.
//
// The no-pull and monitor-only configuration options and labels check Git
// without building. A newer ref then leaves the container in place.
//
// Parameters:
//   - c: Git-watched container.
//   - policy: Update policy for the no-pull and monitor-only checks.
//
// Returns:
//   - bool: True when neither no-pull nor monitor-only applies.
func Allowed(c *container.Container, policy updateConfig.Policy) bool {
	return !c.IsNoPull(policy) && !c.IsMonitorOnly(policy)
}

// ViaCompose reports whether a Git update of a container goes through a local
// Compose project, so Watchtower never recreates the container itself.
//
// Parameters:
//   - c: Git-watched container.
//   - params: Update parameters.
//
// Returns:
//   - bool: True when the container has a project directory. An unreadable one
//     counts too, since the update then fails instead of using the Git URL.
func ViaCompose(c *container.Container, params updateParams.Params) bool {
	ref, err := composeProject.ResolveProjectDir(containerLabels(c), params.ComposeProjects)

	return err != nil || ref.Dir != ""
}

// reportGitImage records an image built from Git as the container's latest
// image in the session report, with its repository, ref, and changelog.
//
// A Git build has no pulled image, so no image annotations are passed and the
// latest image version stays empty. The Git tag is the only new version.
//
// Parameters:
//   - log: Process logger.
//   - progress: Session progress, or nil.
//   - c: Container the image was built for.
//   - image: Image the build produced, or empty when it is unknown.
//   - result: The container's Git check result.
//   - params: Update parameters.
//
// Returns:
//   - provenance.ReportMeta: The report details, or the zero value when
//     progress is nil.
func reportGitImage(
	log *zerolog.Logger,
	progress *state.Progress,
	c *container.Container,
	image container.ImageID,
	result git.CheckResult,
	params updateParams.Params,
) provenance.ReportMeta {
	if progress == nil {
		return provenance.ReportMeta{}
	}

	if image != "" {
		progress.SetLatestImage(log, c.ID(), image)
	}

	return progress.SetLatestImageMeta(log, c, params, provenance.ChangelogVars{
		Tag:    result.Tag,
		Commit: result.Commit,
	}, oci.Annotations{})
}
