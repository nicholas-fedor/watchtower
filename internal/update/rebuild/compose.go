package rebuild

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/rs/zerolog"

	composeApply "github.com/nicholas-fedor/watchtower/internal/compose/apply"
	"github.com/nicholas-fedor/watchtower/internal/container"
	"github.com/nicholas-fedor/watchtower/internal/container/labels"
	"github.com/nicholas-fedor/watchtower/internal/container/oci"
	"github.com/nicholas-fedor/watchtower/internal/container/provenance"
	"github.com/nicholas-fedor/watchtower/internal/git"
	"github.com/nicholas-fedor/watchtower/internal/git/project"
	"github.com/nicholas-fedor/watchtower/internal/observability/logging"
	updateParams "github.com/nicholas-fedor/watchtower/internal/update/params"
	"github.com/nicholas-fedor/watchtower/internal/update/state"
)

// composeServices is a batch's members grouped by Compose service, ready to
// apply.
type composeServices struct {
	// labels holds the labels to add to each service.
	labels map[string]map[string]string
	// members holds each service's stale containers.
	members map[string][]composeMember
	// names holds the services in the order they were first seen.
	names []string
}

// Errors for rebuilding Compose projects from Git.
var (
	// errGitComposeService indicates a Compose project was resolved without a service name.
	errGitComposeService = errors.New("compose project has no com.docker.compose.service label")
	// errGitComposeInstance indicates Compose apply did not return the requested service.
	errGitComposeInstance = errors.New("compose apply did not report the container of the service")
	// errGitComposeCommit indicates stale services in one project resolved different commits.
	errGitComposeCommit = errors.New("compose project services resolved different commits")
)

// applyCompose checkouts a Compose project once and applies stale associated services.
//
// Parameters:
//   - log: Process logger.
//   - ctx: Cancellation and timeout.
//   - batch: Containers that share one Compose project identity.
//   - params: Update parameters including stash and no-restart.
//   - progress: Session progress, or nil.
//   - failed: Map to record per-container apply errors.
//
// Returns:
//   - error: Why the project was not applied, or why its directory couldn't move
//     back to its previous commit when every service waits. A nil error doesn't
//     mean that every member succeeded. The failed map contains the error of
//     each member that failed.
func (s *Session) applyCompose(
	log *zerolog.Logger,
	ctx context.Context,
	batch *composeBatch,
	params updateParams.Params,
	progress *state.Progress,
	failed map[container.ContainerID]error,
) error {
	if batch == nil || len(batch.members) == 0 {
		return nil
	}

	commit, err := sharedComposeCommit(batch.members)
	if err != nil {
		failComposeBatch(log, batch, params, failed, err)

		return err
	}

	services := groupComposeServices(log, batch, params, failed)
	if len(services.names) == 0 {
		return errGitComposeService
	}

	prior, err := s.checkoutCompose(log, ctx, batch, commit, params, failed)
	if err != nil {
		return err
	}

	applied, err := s.runComposeApply(log, ctx, batch, &services, params, progress, failed)
	if len(services.names) == 0 {
		// The running containers can mount files of the project directory.
		restoreErr := project.RestoreHead(batch.ref.Dir, prior)
		if restoreErr != nil {
			err = errors.Join(err, fmt.Errorf("rollback checkout: %w", restoreErr))

			log.Warn().
				Err(restoreErr).
				Str("project", batch.ref.Name).
				Str("dir", batch.ref.Dir).
				Msg(logging.ComposeRollbackFailed)
		}

		return err
	}

	if err == nil {
		s.recordComposeResults(log, services, applied, params, progress, failed)
	}

	// A no-restart update leaves the containers and their labels alone.
	if !params.NoRestart {
		for _, member := range batch.members {
			if _, ok := failed[member.container.ID()]; !ok {
				s.client.AcceptApply(member.container)
			}
		}

		// Accepting a member clears its whole service. A failed member has to
		// be rejected after that.
		for _, member := range batch.members {
			if _, ok := failed[member.container.ID()]; ok {
				s.client.RejectApply(member.container, member.result)
			}
		}
	}

	if err != nil {
		return err
	}

	if params.NoRestart {
		log.Info().
			Str("project", batch.ref.Name).
			Str("service", strings.Join(services.names, ", ")).
			Msg(logging.BuiltComposeProject)

		return nil
	}

	for _, member := range batch.members {
		if _, failed := failed[member.container.ID()]; failed {
			log.Warn().
				Str("project", batch.ref.Name).
				Str("service", strings.Join(services.names, ", ")).
				Msg(logging.ComposeApplyUnconfirmed)

			return nil
		}
	}

	return nil
}

// groupComposeServices returns a batch's members by Compose service, with the
// services in the order they are first seen. A member without a Compose service
// label cannot be applied, so it is recorded as failed and left running.
//
// Parameters:
//   - log: Process logger.
//   - batch: Containers that share one Compose project identity.
//   - params: Update parameters.
//   - failed: Map to record per-container apply errors.
//
// Returns:
//   - composeServices: The services to apply, their labels, and their members.
func groupComposeServices(
	log *zerolog.Logger,
	batch *composeBatch,
	params updateParams.Params,
	failed map[container.ContainerID]error,
) composeServices {
	services := composeServices{
		names:   make([]string, 0, len(batch.members)),
		labels:  make(map[string]map[string]string, len(batch.members)),
		members: make(map[string][]composeMember, len(batch.members)),
	}

	for _, member := range batch.members {
		c := member.container

		name := c.ComposeService()
		if name == "" {
			failed[c.ID()] = errGitComposeService
			c.SetStale(false)
			log.Warn().
				Str("container", c.Name()).
				Str("image", c.ImageName()).
				Msg(logging.ComposeApplySkipped)

			continue
		}

		if _, seen := services.members[name]; !seen {
			services.names = append(services.names, name)
			services.labels[name] = composeServiceLabels(c, params, member.result)
		}

		services.members[name] = append(services.members[name], member)
	}

	return services
}

// checkoutCompose moves the batch's Compose project directory to the commit.
// When that fails, every member is recorded as failed and the running
// containers are left as they are. When the parent context ends before the
// apply starts, the directory is first moved back to its previous revision.
//
// Parameters:
//   - log: Process logger.
//   - ctx: Cancellation and timeout.
//   - batch: Containers that share one Compose project identity.
//   - commit: The commit the stale services resolved.
//   - params: Update parameters including stash.
//   - failed: Map to record per-container apply errors.
//
// Returns:
//   - project.Prior: The state of the project directory from before.
//   - error: Why the apply may not start. Nil when the project is at the
//     commit.
func (s *Session) checkoutCompose(
	log *zerolog.Logger,
	ctx context.Context,
	batch *composeBatch,
	commit string,
	params updateParams.Params,
	failed map[container.ContainerID]error,
) (project.Prior, error) {
	checkout := s.checkout
	if checkout == nil {
		checkout = project.Checkout
	}

	opts := project.CheckoutOptions{Stash: params.GitComposeStash}
	if s.client != nil {
		opts.AuthFor = s.client.Auth
		opts.CABundle, opts.InsecureSkipTLS = s.client.TLSSettings()
	}

	var prior project.Prior

	opts.Prior = &prior

	if len(batch.members) > 0 {
		member := batch.members[0]
		logFoundGitRevision(log, member.container, params, member.result.Tag, commit)
	}

	checkoutCtx, cancelCheckout := s.client.WithTimeout(ctx)
	err := checkout(checkoutCtx, batch.ref.Dir, commit, opts)

	cancelCheckout()

	if err != nil {
		err = fmt.Errorf("compose checkout: %w", markStepTimeout(ctx, checkoutCtx, err))
		failComposeBatch(log, batch, params, failed, err)

		return project.Prior{}, err
	}

	// A nil checkout error means the worktree is already at the commit.
	// Do not discard that result because the derived timeout elapsed as it
	// returned. If the parent is canceled, do not start apply, and put the
	// worktree back so a bind mount does not keep the new tree.
	ctxErr := ctx.Err()
	if ctxErr != nil {
		cause := fmt.Errorf("compose checkout canceled: %w", ctxErr)

		restoreErr := project.RestoreHead(batch.ref.Dir, prior)
		if restoreErr != nil {
			cause = errors.Join(cause, fmt.Errorf("rollback checkout: %w", restoreErr))
		}

		failComposeBatch(log, batch, params, failed, cause)

		return project.Prior{}, cause
	}

	return prior, nil
}

// runComposeApply runs compose up for the services of the checked-out project,
// or only compose build during a no-restart update. When that fails, every
// member is recorded as failed, with the runtime state Compose reported where
// it recreated containers.
//
// It removes the members of a service that the apply left alone from the batch
// and the services. [Session.WaitsFor] returns what each one waits for.
//
// Parameters:
//   - log: Process logger.
//   - ctx: Cancellation and timeout.
//   - batch: Containers that share one Compose project identity.
//   - services: The services to apply and their labels.
//   - params: Update parameters including no-restart.
//   - progress: Session progress, or nil.
//   - failed: Map to record per-container apply errors.
//
// Returns:
//   - []composeApply.Container: The service instances Compose reports after the apply.
//   - error: Why the apply failed.
func (s *Session) runComposeApply(
	log *zerolog.Logger,
	ctx context.Context,
	batch *composeBatch,
	services *composeServices,
	params updateParams.Params,
	progress *state.Progress,
	failed map[container.ContainerID]error,
) ([]composeApply.Container, error) {
	s.mu.Lock()
	keepRunning, listed := s.keepRunning, s.listed
	s.mu.Unlock()

	applyCtx, cancelApply := context.WithTimeout(log.WithContext(ctx), rebuildTimeout)
	report, err := s.apply.Apply(applyCtx, composeApply.Request{
		Ref:         batch.ref,
		Services:    services.names,
		Labels:      services.labels,
		KeepRunning: keepRunning,
		Listed:      listed,
		BuildOnly:   params.NoRestart,
	})

	cancelApply()

	applied := report.Containers

	if len(report.Waiting) > 0 {
		s.mu.Lock()
		batch.members = slices.DeleteFunc(batch.members, func(member composeMember) bool {
			needed, waits := report.Waiting[member.container.ComposeService()]
			if waits {
				s.waiting[member.container.ID()] = needed
			}

			return waits
		})
		s.mu.Unlock()

		services.names = slices.DeleteFunc(services.names, func(name string) bool {
			_, waits := report.Waiting[name]

			return waits
		})
	}

	// A container that Compose recreates here and that joins one Watchtower
	// recreates later in the session must be rebound, so the containers it
	// reports are recorded even when the apply failed partway.
	if !params.NoRestart {
		s.mu.Lock()

		// An earlier apply can have covered the same service with other config
		// files. This report lists every container of the service, while the
		// ones from the earlier report may no longer exist or run.
		s.created = slices.DeleteFunc(s.created, func(earlier composeApply.Container) bool {
			return earlier.Project == report.Project && slices.Contains(report.Services, earlier.Service)
		})

		for _, name := range report.Services {
			s.reported[composeService{project: report.Project, name: name}] = struct{}{}
		}

		for _, item := range applied {
			if item.ID == "" {
				continue
			}

			s.created = append(s.created, item)

			// Compose can replace containers before it fails. A replacement
			// counts once it has its container's name. Compose renames a
			// replacement from its temporary name before compose up starts any
			// container, so one that still has that name never ran and nothing
			// can join it. The containers that need a paused or unmonitored one
			// still have to be rebound, although the session's progress lacks it.
			for _, c := range listed {
				if item.ID != c.ID() && strings.TrimPrefix(item.Name, "/") == c.Name() {
					s.applied[c.ID()] = struct{}{}
				}
			}
		}
		s.mu.Unlock()
	}

	if err != nil {
		applyErr := composeApplyError(params, markStepTimeout(ctx, applyCtx, err))

		// The result also contains the services' dependencies, which the apply
		// doesn't update.
		reported := make(map[string]container.ContainerID, len(applied))
		for _, item := range applied {
			if item.Name != "" && slices.Contains(services.names, item.Service) {
				reported[strings.TrimPrefix(item.Name, "/")] = item.ID
			}
		}

		markComposeResultFailures(log, reported, progress, failed, applyErr)
		failComposeBatchWithRuntime(log, batch, params, failed, applyErr, !params.NoRestart)

		return nil, applyErr
	}

	return applied, nil
}

// recordComposeResults matches the instances Compose reports to the members of
// each service and saves each match to the session and its progress. A member
// whose service is missing from the result, or that matches no identifiable
// instance, counts as failed, since its runtime state is unknown. With
// restarts, the session also counts it as replaced.
//
// Parameters:
//   - log: Process logger.
//   - services: The applied services and their members.
//   - applied: The service instances Compose reports after the apply.
//   - params: Update parameters including no-restart.
//   - progress: Session progress, or nil.
//   - failed: Map to record per-container apply errors.
func (s *Session) recordComposeResults(
	log *zerolog.Logger,
	services composeServices,
	applied []composeApply.Container,
	params updateParams.Params,
	progress *state.Progress,
	failed map[container.ContainerID]error,
) {
	// failUnmatched records a member that no instance in the result matched.
	// With restarts, it counts as replaced, since the result contains every
	// container that Compose kept. The session then rebinds the containers that
	// need it.
	failUnmatched := func(c *container.Container, service, message string) {
		failed[c.ID()] = errGitComposeInstance
		c.SetStale(false)

		if !params.NoRestart {
			s.mu.Lock()
			s.applied[c.ID()] = struct{}{}
			s.mu.Unlock()
		}

		log.Warn().
			Str("container", c.Name()).
			Str("image", c.ImageName()).
			Str("service", service).
			Msg(message)
	}

	appliedByService := make(map[string][]composeApply.Container, len(applied))
	for _, item := range applied {
		appliedByService[item.Service] = append(appliedByService[item.Service], item)
	}

	for _, name := range services.names {
		members := services.members[name]

		items := appliedByService[name]
		if len(items) == 0 {
			for _, member := range members {
				failUnmatched(member.container, name, logging.ComposeServiceOmitted)
			}

			continue
		}

		byName := make(map[string]composeApply.Container, len(items))
		for _, item := range items {
			if item.Name != "" {
				byName[strings.TrimPrefix(item.Name, "/")] = item
			}
		}

		matched := make(map[container.ContainerID]struct{}, len(items))

		for _, member := range members {
			c := member.container

			item, matchedInstance := matchedComposeInstance(c, members, items, byName)
			if !matchedInstance || (!params.NoRestart && item.ID == "") {
				failUnmatched(c, name, logging.ComposeReplicaUnidentified)

				continue
			}

			s.recordCompose(c, item, params, member.result, progress, log)
			matched[c.ID()] = struct{}{}
		}

		s.recordComposeReplicas(items, members, params, progress, log, matched)
	}
}

// logComposeReplaced records the same stop and start lines a registry update uses.
//
// Parameters:
//   - log: Process logger.
//   - c: Container that was replaced.
//   - item: Compose instance after apply.
//
// Returns:
//   - none.
func logComposeReplaced(log *zerolog.Logger, c *container.Container, item composeApply.Container) {
	if log == nil || c == nil || item.ID == "" || item.ID == c.ID() {
		return
	}

	name := c.Name()
	log.Info().
		Str("container", name).
		Str("id", c.ID().ShortID()).
		Msg(logging.StoppingContainer)
	log.Info().
		Str("container", name).
		Str("image", c.ImageName()).
		Str("new_id", item.ID.ShortID()).
		Msg(logging.StartedNewContainer)
}

// recordCompose records a successful Compose apply for one container.
//
// The container counts as updated even when Compose kept it, since an earlier
// session reported the apply that created it as failed.
//
// Parameters:
//   - c: Stale associated container.
//   - item: Compose instance after apply.
//   - params: Update parameters.
//   - result: Monitor result whose commit and tag the report shows.
//   - progress: Session progress, or nil.
//   - log: Process logger.
//
// Returns:
//   - none.
func (s *Session) recordCompose(
	c *container.Container,
	item composeApply.Container,
	params updateParams.Params,
	result git.CheckResult,
	progress *state.Progress,
	log *zerolog.Logger,
) {
	if !params.NoRestart {
		logComposeReplaced(log, c, item)
	}

	if progress != nil {
		meta := reportGitImage(log, progress, c, item.ImageID, result, params)
		provenance.LogChangelog(log, c, params.Policy, meta)
	}

	// Compose kept the container, so Watchtower recreates it only when it joins
	// the network of a container that Watchtower recreates.
	if !params.NoRestart && item.ID == c.ID() {
		c.SetStale(false)

		if progress != nil {
			progress.MarkForUpdate(log, c.ID())
		}

		return
	}

	s.recordComposeApply(log, progress, c.ID(), item, result.Commit, params)
}

// recordComposeApply records what a Compose apply did to one tracked container.
//
// With restarts, the result container replaces the tracked one, which is
// marked updated. Without restarts, Compose only builds and the result is the
// tracked container itself. No replacement is recorded then.
//
// Parameters:
//   - log: Process logger.
//   - progress: Session progress, or nil.
//   - containerID: ID of the tracked container.
//   - item: Compose instance after apply.
//   - commit: Commit the apply built, for a no-restart build without an image ID.
//   - params: Update parameters.
//
// Returns:
//   - none.
func (s *Session) recordComposeApply(
	log *zerolog.Logger,
	progress *state.Progress,
	containerID container.ContainerID,
	item composeApply.Container,
	commit string,
	params updateParams.Params,
) {
	if params.NoRestart {
		s.mu.Lock()
		s.built[containerID] = cmp.Or(item.ImageID, gitImageID(commit))
		s.mu.Unlock()

		return
	}

	s.mu.Lock()
	s.applied[containerID] = struct{}{}

	if item.ImageID != "" {
		s.built[containerID] = item.ImageID
	}
	s.mu.Unlock()

	if progress == nil {
		return
	}

	progress.SetNewContainerID(log, containerID, item.ID)
	progress.MarkForUpdate(log, containerID)
}

// markComposeResultFailures records apply failures for the containers in
// session progress that a failed apply reported.
//
// A result container that replaced its tracked container becomes that
// container's new container ID, so a later rebind of it updates the tracked
// status instead of adding another one.
//
// Parameters:
//   - log: Process logger.
//   - reported: IDs of the containers Compose reported before the failure,
//     keyed by name without a leading slash.
//   - progress: Session progress, or nil.
//   - failed: Map to record errors.
//   - err: Failure to record for each matching tracked container.
func markComposeResultFailures(
	log *zerolog.Logger,
	reported map[string]container.ContainerID,
	progress *state.Progress,
	failed map[container.ContainerID]error,
	err error,
) {
	if progress == nil {
		return
	}

	for trackedID, status := range *progress {
		if status == nil {
			continue
		}

		newID, ok := reported[strings.TrimPrefix(status.Name(), "/")]
		if !ok {
			continue
		}

		failed[trackedID] = err

		if newID != "" && newID != trackedID {
			progress.SetNewContainerID(log, trackedID, newID)
		}
	}
}

// recordComposeReplicas records successful Compose results for tracked replicas that were not already matched.
//
// A replica that Compose kept is left out, since the apply didn't change it.
//
// Parameters:
//   - items: Compose results returned for the service.
//   - members: Containers that share the service name.
//   - params: Update parameters.
//   - progress: Session progress containing tracked replica statuses.
//   - log: Process logger.
//   - matched: Container IDs already recorded from direct instance matches.
//
// Returns:
//   - none.
func (s *Session) recordComposeReplicas(
	items []composeApply.Container,
	members []composeMember,
	params updateParams.Params,
	progress *state.Progress,
	log *zerolog.Logger,
	matched map[container.ContainerID]struct{},
) {
	if len(members) == 0 {
		return
	}

	if matched == nil {
		matched = make(map[container.ContainerID]struct{}, len(items))
	}

	statuses := make(map[string]*state.ContainerStatus)
	if progress != nil {
		statuses = make(map[string]*state.ContainerStatus, len(*progress))
		for _, status := range *progress {
			if status != nil {
				statuses[strings.TrimPrefix(status.Name(), "/")] = status
			}
		}
	}

	// Every replica shares the representative's Git rebuild, which has no
	// pulled image annotations.
	representative := members[0]
	meta := provenance.ResolveReportMeta(representative.container, params.Git, provenance.ChangelogVars{
		Tag:    representative.result.Tag,
		Commit: representative.result.Commit,
	}, oci.Annotations{})

	for _, item := range items {
		if item.Name == "" || item.ID == "" {
			continue
		}

		status, ok := statuses[strings.TrimPrefix(item.Name, "/")]
		if !ok {
			log.Debug().
				Str("service", item.Service).
				Str("replica", item.Name).
				Msg("Compose reported a replica absent from filtered progress")

			continue
		}

		if _, alreadyMatched := matched[status.ID()]; alreadyMatched {
			continue
		}

		if !params.NoRestart && item.ID == status.ID() {
			continue
		}

		if item.ImageID != "" {
			progress.SetLatestImage(log, status.ID(), item.ImageID)
		}

		progress.SetReportMeta(log, status.ID(), meta)
		s.recordComposeApply(log, progress, status.ID(), item, representative.result.Commit, params)

		matched[status.ID()] = struct{}{}
	}
}

// composeApplyError annotates a Compose failure with the operation that failed.
//
// Parameters:
//   - params: Update parameters selecting build-only or apply mode.
//   - err: Compose failure to annotate.
//
// Returns:
//   - error: Failure annotated as a Compose build or apply error.
func composeApplyError(params updateParams.Params, err error) error {
	if params.NoRestart {
		return fmt.Errorf("compose build failed: %w", err)
	}

	return fmt.Errorf("compose apply failed, Docker Compose may have partially recreated services: %w", err)
}

// failComposeBatch records a Compose update error on every pending batch member.
//
// Parameters:
//   - log: Process logger.
//   - batch: Project batch.
//   - params: Update parameters used to resolve repository and changelog fields.
//   - failed: Map to record errors.
//   - err: Apply or checkout error.
//
// Returns:
//   - none.
func failComposeBatch(
	log *zerolog.Logger,
	batch *composeBatch,
	params updateParams.Params,
	failed map[container.ContainerID]error,
	err error,
) {
	failComposeBatchWithRuntime(log, batch, params, failed, err, false)
}

// failComposeBatchWithRuntime marks a failed Compose batch non-stale and logs possible runtime changes.
//
// Parameters:
//   - log: Process logger.
//   - batch: Project batch.
//   - params: Update parameters used to resolve repository and changelog fields.
//   - failed: Map to record errors.
//   - err: Failure to record when a member has no more specific error.
//   - runtimeMayHaveChanged: Whether the failed operation may already have replaced services.
//
// Returns:
//   - none.
func failComposeBatchWithRuntime(
	log *zerolog.Logger,
	batch *composeBatch,
	params updateParams.Params,
	failed map[container.ContainerID]error,
	err error,
	runtimeMayHaveChanged bool,
) {
	message := logging.ComposeUpdateFailed
	if runtimeMayHaveChanged {
		message = logging.ComposeApplyFailed
	}

	for _, member := range batch.members {
		c := member.container

		failureErr, exists := failed[c.ID()]
		if !exists {
			failureErr = err
			failed[c.ID()] = err
		}

		c.SetStale(false)
		withGitMeta(log.Warn().
			Err(failureErr).
			Str("container", c.Name()).
			Str("image", c.ImageName()).
			Str("dir", batch.ref.Dir),
			c, params, member.result.Tag, member.result.Commit).
			Msg(message)
	}
}

// matchedComposeInstance finds the compose result for one container.
//
// A container that Compose kept matches by its ID, since the apply may have
// changed its name from a temporary one. Any other container matches by its
// name, or takes the only result when the service has one container. A
// replacement listed under its temporary name matches the container that has
// its final name after the apply.
//
// Parameters:
//   - c: Container being recorded.
//   - members: Containers that share the service name.
//   - items: Compose results for that service.
//   - byName: Results keyed by container name without a leading slash.
//
// Returns:
//   - composeApply.Container: Matched instance.
//   - bool: False when the replica cannot be identified.
func matchedComposeInstance(
	c *container.Container,
	members []composeMember,
	items []composeApply.Container,
	byName map[string]composeApply.Container,
) (composeApply.Container, bool) {
	kept := slices.IndexFunc(items, func(item composeApply.Container) bool { return item.ID == c.ID() })
	if kept >= 0 {
		return items[kept], true
	}

	name := strings.TrimPrefix(c.Name(), "/")
	if named, ok := byName[name]; ok {
		return named, true
	}

	if replacement, ok := c.ComposeReplacement(); ok {
		if named, ok := byName[replacement.FinalName]; ok {
			return named, true
		}
	}

	if len(members) == 1 && len(items) == 1 {
		return items[0], true
	}

	return composeApply.Container{}, false
}

// sharedComposeCommit returns the commit every member resolved.
//
// One project identity has one worktree, so a mismatch fails the batch.
//
// Parameters:
//   - members: Stale containers in one project directory.
//
// Returns:
//   - string: Shared commit.
//   - error: errGitComposeCommit when the commits differ or one is empty.
func sharedComposeCommit(members []composeMember) (string, error) {
	var commit string

	for _, member := range members {
		got := member.result.Commit
		if got == "" {
			return "", errGitComposeCommit
		}

		if commit == "" {
			commit = got

			continue
		}

		if got != commit {
			return "", errGitComposeCommit
		}
	}

	if commit == "" {
		return "", errGitComposeCommit
	}

	return commit, nil
}

// containerLabels returns the container config labels, or nil.
//
// Parameters:
//   - c: Container to inspect.
//
// Returns:
//   - map[string]string: Label map.
func containerLabels(c *container.Container) map[string]string {
	if c == nil {
		return nil
	}

	info := c.ContainerInfo()
	if info == nil || info.Config == nil {
		return nil
	}

	return info.Config.Labels
}

// composeServiceLabels is the stamp and association labels written onto new Compose containers.
//
// Parameters:
//   - c: Source container.
//   - params: Update parameters.
//   - result: Monitor result.
//
// Returns:
//   - map[string]string: Labels merged into the compose service.
func composeServiceLabels(c *container.Container, params updateParams.Params, result git.CheckResult) map[string]string {
	// The commit is written at create time because container labels cannot be
	// changed afterward.
	out := map[string]string{
		labels.GitLastCommit: result.Commit,
	}

	if result.Tag != "" {
		out[labels.GitLastTag] = result.Tag
	}

	if assoc, ok := provenance.ResolveAssociation(c, params.Git); ok {
		maps.Copy(out, assoc.Labels())
	}

	if dir, present := c.GetLabel(labels.ComposeDir); present && dir != "" {
		out[labels.ComposeDir] = dir
	}

	return out
}
