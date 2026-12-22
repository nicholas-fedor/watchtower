package rebuild

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"strings"

	"github.com/rs/zerolog"

	composeApply "github.com/nicholas-fedor/watchtower/internal/compose/apply"
	composeLabels "github.com/nicholas-fedor/watchtower/internal/compose/labels"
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
	errGitComposeInstance = errors.New("compose apply did not recreate the service")
	// errGitComposeCommit indicates stale services in one project resolved different commits.
	errGitComposeCommit = errors.New("compose project services resolved different commits")
	// errStepTimeout indicates a checkout or an apply ran out of its own time.
	errStepTimeout = errors.New("step exceeded its time limit")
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
//   - error: Why the project was not applied. A nil error doesn't mean that
//     every member succeeded. The failed map contains the error of each member
//     that failed.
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

	err = s.checkoutCompose(log, ctx, batch, commit, params, failed)
	if err != nil {
		return err
	}

	applied, err := s.runComposeApply(log, ctx, batch, services, params, progress, failed)
	if err != nil {
		return err
	}

	s.recordComposeResults(log, services, applied, params, progress, failed)

	if !params.NoRestart {
		s.acceptComposeApply(batch, failed)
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

		name := composeLabels.GetServiceName(containerLabels(c))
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
//   - error: Why the apply may not start. Nil when the project is at the
//     commit.
func (s *Session) checkoutCompose(
	log *zerolog.Logger,
	ctx context.Context,
	batch *composeBatch,
	commit string,
	params updateParams.Params,
	failed map[container.ContainerID]error,
) error {
	checkout := s.checkout
	if checkout == nil {
		checkout = project.Checkout
	}

	opts := project.CheckoutOptions{Stash: params.GitComposeStash}
	if s.client != nil {
		opts.AuthFor = s.client.Auth
		opts.CABundle, opts.InsecureSkipTLS = s.client.TLSSettings()
	}

	var prior string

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

		return err
	}

	// A nil checkout error means the worktree is already at the commit.
	// Do not discard that result because the derived timeout elapsed as it
	// returned. If the parent is canceled, do not start apply, and put the
	// worktree back so a bind mount does not keep the new tree.
	ctxErr := ctx.Err()
	if ctxErr != nil {
		cause := fmt.Errorf("compose checkout canceled: %w", ctxErr)

		restoreErr := project.RestoreHead(batch.ref.Dir, prior, params.GitComposeStash)
		if restoreErr != nil {
			cause = errors.Join(cause, fmt.Errorf("rollback checkout: %w", restoreErr))
		}

		failComposeBatch(log, batch, params, failed, cause)

		return cause
	}

	return nil
}

// runComposeApply runs compose up for the services of the checked-out project,
// or only compose build during a no-restart update. When that fails, every
// member is recorded as failed, with the runtime state Compose reported where
// it recreated containers.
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
	services composeServices,
	params updateParams.Params,
	progress *state.Progress,
	failed map[container.ContainerID]error,
) ([]composeApply.Container, error) {
	applyCtx, cancelApply := context.WithTimeout(ctx, rebuildTimeout)
	applied, err := s.apply.Apply(applyCtx, composeApply.Request{
		Ref:       batch.ref,
		Services:  services.names,
		Labels:    services.labels,
		BuildOnly: params.NoRestart,
	})

	cancelApply()

	// A container that Compose recreates here and that joins one Watchtower
	// recreates later in the session must be rebound, so the containers it
	// reports are recorded even when the apply failed partway.
	if !params.NoRestart {
		s.mu.Lock()
		for _, item := range applied {
			if item.ID != "" {
				s.created = append(s.created, item.ID)
			}
		}
		s.mu.Unlock()
	}

	if err != nil {
		applyErr := composeApplyError(params, markStepTimeout(ctx, applyCtx, err))

		// Compose can replace containers before it fails. A replacement counts
		// once it has its container's name. Compose renames a replacement from
		// its temporary name before compose up starts any container, so one
		// that still has that name never ran and nothing can join it.
		reported := make(map[string]container.ContainerID, len(applied))
		for _, item := range applied {
			if item.Name != "" {
				reported[strings.TrimPrefix(item.Name, "/")] = item.ID
			}
		}

		replaced := markComposeResultFailures(log, reported, progress, failed, applyErr)

		if !params.NoRestart {
			// The batch's members count even when progress lacks them. The
			// session rebinds the containers that need any container Compose
			// replaced.
			for _, member := range batch.members {
				c := member.container
				if newID := reported[c.Name()]; newID != "" && newID != c.ID() {
					replaced = append(replaced, c.ID())
				}
			}

			s.mu.Lock()
			for _, id := range replaced {
				s.applied[id] = struct{}{}
			}
			s.mu.Unlock()

			s.rejectComposeApply(batch)
		}

		failComposeBatchWithRuntime(log, batch, params, failed, applyErr, !params.NoRestart)

		return nil, applyErr
	}

	return applied, nil
}

// markStepTimeout marks the error of a checkout or an apply that ran out of its
// own time. Without the mark, the error looks the same as one from the deadline
// of the session.
//
// Parameters:
//   - ctx: The context of the session.
//   - stepCtx: The context of the step, derived from ctx with the time limit.
//   - err: Why the step failed.
//
// Returns:
//   - error: err, wrapped with errStepTimeout when the time limit caused it.
func markStepTimeout(ctx, stepCtx context.Context, err error) error {
	limit, limited := stepCtx.Deadline()
	if !limited || !errors.Is(err, context.DeadlineExceeded) {
		return err
	}

	deadline, ok := ctx.Deadline()
	if ok && !limit.Before(deadline) {
		return err
	}

	return fmt.Errorf("%w: %w", errStepTimeout, err)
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
	// With restarts, Compose ran up for its service and replaced it. The
	// session then rebinds the containers that need it.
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
//
// Returns:
//   - []container.ContainerID: The tracked containers Compose replaced.
func markComposeResultFailures(
	log *zerolog.Logger,
	reported map[string]container.ContainerID,
	progress *state.Progress,
	failed map[container.ContainerID]error,
	err error,
) []container.ContainerID {
	if progress == nil {
		return nil
	}

	var replaced []container.ContainerID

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

			replaced = append(replaced, trackedID)
		}
	}

	return replaced
}

// recordComposeReplicas records successful Compose results for tracked replicas that were not already matched.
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
				Msg("Compose recreated a replica absent from filtered progress")

			continue
		}

		if _, alreadyMatched := matched[status.ID()]; alreadyMatched {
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

// acceptComposeApply clears the rejected stamp for members this apply confirmed.
//
// Members that were not confirmed keep their own rejection. Another project
// in the same directory is not cleared.
//
// Parameters:
//   - batch: Project whose apply returned success.
//   - failed: Members whose result was not accepted.
//
// Returns:
//   - none.
func (s *Session) acceptComposeApply(batch *composeBatch, failed map[container.ContainerID]error) {
	if s == nil || s.client == nil || batch == nil {
		return
	}

	for _, member := range batch.members {
		if _, ok := failed[member.container.ID()]; ok || member.result.Commit == "" {
			continue
		}

		s.client.AcceptApply(git.ApplyStampKeyFrom(member.container), member.result.Commit)
	}
}

// rejectComposeApply records that a failed apply must not accept its new stamp.
//
// Compose writes the commit into container labels before up, and those labels
// cannot be removed after create. The next check substitutes the previous
// baseline while that stamp remains rejected.
//
// Parameters:
//   - batch: Project whose apply failed after containers may have been replaced.
//
// Returns:
//   - none.
func (s *Session) rejectComposeApply(batch *composeBatch) {
	if s == nil || s.client == nil || batch == nil {
		return
	}

	for _, member := range batch.members {
		if member.result.Commit == "" {
			continue
		}

		previousCommit, previousTag := provenance.Baseline(member.container)
		s.client.RejectApply(
			git.ApplyStampKeyFrom(member.container),
			member.result.Commit,
			previousCommit,
			previousTag,
		)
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
// A single container uses the only result. Replicas match by container name.
// An unmatched replica is not applied.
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
	if named, ok := byName[strings.TrimPrefix(c.Name(), "/")]; ok {
		return named, true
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
	// changed afterward. A failed apply rejects this stamp so the next check
	// retries from the previous baseline.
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
