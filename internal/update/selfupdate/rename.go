package selfupdate

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/rs/zerolog"

	cerrdefs "github.com/containerd/errdefs"
	dockerContainer "github.com/moby/moby/api/types/container"

	"github.com/nicholas-fedor/watchtower/internal/container"
	"github.com/nicholas-fedor/watchtower/internal/container/labels"
	updateParams "github.com/nicholas-fedor/watchtower/internal/update/params"
)

// PredecessorClient renames the running Watchtower container for a
// rename-based self-update, undoes the rename when its replacement fails and
// disables its restarts once the replacement runs.
type PredecessorClient interface {
	RollbackClient
	RetireClient
}

// RollbackClient removes a failed replacement and gives the container it was
// created from its name back.
type RollbackClient interface {
	Renamer
	ReplacementRemover
}

// Renamer gives a container a new name.
type Renamer interface {
	// RenameContainer gives the container with the ID a new name.
	RenameContainer(ctx context.Context, containerID container.ContainerID, newName string) error
}

// ReplacementRemover removes a replacement that failed.
type ReplacementRemover interface {
	// GetContainer returns the container with the given ID.
	GetContainer(ctx context.Context, containerID container.ContainerID) (*container.Container, error)
	// StopAndRemoveContainer stops the container and removes it. The stop
	// waits up to timeout.
	StopAndRemoveContainer(ctx context.Context, target *container.Container, timeout time.Duration) error
}

// Predecessor is the running Watchtower container that a self-update replaces.
//
// The running container takes its old name, so its replacement can be created
// under the original name while the container keeps running. Its methods do
// nothing on the zero value, which renamed nothing.
type Predecessor struct {
	// log names the container and its image.
	log *zerolog.Logger
	// rename is the running Watchtower container's rename to its old name.
	rename TemporaryRename
	// changedPolicy is the container's own restart policy while the handoff
	// uses another one. It is empty when the policy did not change.
	changedPolicy dockerContainer.RestartPolicy
}

// TemporaryRename is a container's rename to a temporary name, so its
// replacement can take the container's own name.
//
// Its methods do nothing on the zero value, which has no container to rename.
type TemporaryRename struct {
	// source is the container to rename.
	source *container.Container
	// originalName is the name the rename freed. It is empty before the
	// rename and when the container already had its temporary name, which a
	// rollback then keeps.
	originalName string
	// renamed is true while the container is under its temporary name.
	renamed bool
}

// Errors that a failed self-update adds to its cause when it can't fully undo
// itself.
var (
	// errNameNotRestored indicates that a failed self-update left Watchtower under its "watchtower-old-" name.
	errNameNotRestored = errors.New("could not restore Watchtower's container name")
	// errNotRestarted indicates that a failed self-update left no Watchtower running.
	errNotRestarted = errors.New("could not restart the old Watchtower container")
)

// NewPredecessor renames the running Watchtower container to its old name and
// adds it to the container chain its replacement is created with.
//
// A container that already has its old name, left by an earlier self-update,
// is not renamed again. The rename keeps ctx's values but not its cancellation
// or deadline and gets the stop timeout plus 30 seconds.
//
// Parameters:
//   - log: Process logger.
//   - ctx: The self-update's context.
//   - client: Container client for the rename.
//   - source: The running Watchtower container.
//   - config: Update options holding the stop timeout.
//
// Returns:
//   - Predecessor: The container, under its old name.
//   - error: The client's error when the rename fails.
func NewPredecessor(
	log *zerolog.Logger,
	ctx context.Context,
	client Renamer,
	source *container.Container,
	config updateParams.Params,
) (Predecessor, error) {
	clogVal := log.With().
		Str("container", source.Name()).
		Str("image", source.ImageName()).
		Logger()
	clog := &clogVal

	rename := NewTemporaryRename(source)

	if container.IsOldContainer(source.Name()) {
		clog.Debug().Msg("Skipping rename of a Watchtower container that already has its old name")

		// A rollback leaves the container under the old name it already had.
		rename = ResumeRename(source, "")
	} else {
		// Docker can finish a rename that the client gave up on, which would
		// leave the container under its old name.
		renameCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), config.DetachedTimeout())
		defer cancel()

		oldName := source.OldWatchtowerName()

		err := rename.Rename(renameCtx, client, oldName)
		if err != nil {
			return Predecessor{}, err
		}

		clog.Debug().
			Str("old_name", oldName).
			Msg("Renamed Watchtower container to its old name")
	}

	// The replacement is created from the source's configuration, so it
	// carries the chain that names this container as its predecessor.
	chain := source.SuccessorChain()
	source.SetLabel(labels.ContainerChain, chain)
	clog.Debug().
		Str("container_chain", chain).
		Msg("Updated container chain label for Watchtower self-update")

	return Predecessor{log: clog, rename: rename, changedPolicy: dockerContainer.RestartPolicy{}}, nil
}

// Abort undoes the rename after the replacement failed to be created or
// started, so the running container keeps the original name.
//
// A replacement that was created holds the original name, so it is removed
// first. The rename back then runs under the detached timeout, keeping ctx's
// values but not its cancellation or deadline, since the self-update may have
// run out of time. A restored name logs at debug while a failed rename back is
// part of the returned error. The next update check or start tries it again if
// the restart policy still starts the container.
//
// Parameters:
//   - ctx: The self-update's context.
//   - client: Container client for the removal and the rename back.
//   - newContainerID: The failed replacement, or empty when it was not created.
//   - config: Update options. The removal waits up to the stop timeout.
//   - cause: The error that failed the self-update.
//
// Returns:
//   - error: cause, joined with the failed rename when the name was not restored.
func (p *Predecessor) Abort(
	ctx context.Context,
	client PredecessorClient,
	newContainerID container.ContainerID,
	config updateParams.Params,
	cause error,
) error {
	if !p.HasOldName() {
		return cause
	}

	err := p.rename.Rollback(p.log, ctx, client, newContainerID, config)
	if err != nil {
		return fmt.Errorf("%w, and %w %s from %s: %w",
			cause, errNameNotRestored, p.rename.originalName, p.rename.source.OldWatchtowerName(), err)
	}

	// A container that already had its old name keeps it.
	if p.HasOldName() {
		return cause
	}

	p.log.Debug().
		Str("old_name", p.rename.source.OldWatchtowerName()).
		Msg("Restored Watchtower container name after a failed self-update")

	return cause
}

// KeepRestarting makes Docker start the container again when Docker or the host
// stops during the handoff.
//
// Docker doesn't restart a stopped container with the "unless-stopped" restart
// policy, so such a container gets the "always" policy until
// [Predecessor.Restore] gives its own policy back. A failed change is logged at
// debug only.
//
// Parameters:
//   - ctx: The self-update's context.
//   - client: Container client for the restart policy.
func (p *Predecessor) KeepRestarting(ctx context.Context, client RetireClient) {
	if !p.HasOldName() {
		return
	}

	policy := p.rename.source.RestartPolicy()
	if !policy.IsUnlessStopped() {
		return
	}

	// Docker can finish a change that the client gave up on. Recording the
	// policy before the call lets a restore undo that change too.
	p.changedPolicy = policy

	err := client.SetRestartPolicy(
		ctx,
		p.rename.source.ID(),
		dockerContainer.RestartPolicy{Name: dockerContainer.RestartPolicyAlways},
	)
	if err != nil {
		p.log.Debug().
			Err(err).
			Msg("Failed to keep the old Watchtower container restarting during the handoff")
	}
}

// Restore removes a failed replacement and starts the container again with its
// original name and restart policy.
//
// It starts the container even when the rename back fails, since the container
// takes its name back itself once it runs. A container that still runs keeps
// running. Each step keeps ctx's values but not its cancellation or deadline.
//
// Parameters:
//   - ctx: The self-update's context.
//   - client: Container client for the removal, the rename back and the start.
//   - newContainerID: The failed replacement.
//   - config: Update options. The removal waits up to the stop timeout.
//   - cause: The error that failed the self-update.
//
// Returns:
//   - error: cause, joined with the errors of a failed rename back and a failed
//     start.
func (p *Predecessor) Restore(
	ctx context.Context,
	client HandoffClient,
	newContainerID container.ContainerID,
	config updateParams.Params,
	cause error,
) error {
	if !p.HasOldName() {
		return cause
	}

	p.log.Warn().Msg("Restoring old Watchtower container after handoff failure")

	containerID := p.rename.source.ID()
	cause = p.Abort(ctx, client, newContainerID, config, cause)

	startCtx, cancelStart := context.WithTimeout(context.WithoutCancel(ctx), config.DetachedTimeout())
	defer cancelStart()

	err := client.StartContainerByID(startCtx, containerID)
	if err != nil {
		return fmt.Errorf("%w, and %w: %w", cause, errNotRestarted, err)
	}

	p.log.Info().Msg("Restarted old Watchtower container after handoff failure")

	if p.changedPolicy.Name == "" {
		return cause
	}

	// The policy comes back only once the container runs, since Docker doesn't
	// restart a stopped container with it.
	policyCtx, cancelPolicy := context.WithTimeout(context.WithoutCancel(ctx), config.DetachedTimeout())
	defer cancelPolicy()

	err = client.SetRestartPolicy(policyCtx, containerID, p.changedPolicy)
	if err != nil {
		p.log.Warn().
			Err(err).
			Msg("Failed to restore the restart policy of the old Watchtower container")
	}

	return cause
}

// HasOldName reports whether the running container has its old name.
//
// Returns:
//   - bool: True while the container has its old name.
func (p *Predecessor) HasOldName() bool {
	return p.rename.HasTemporaryName()
}

// Retire sets the restart policy of the container under its old name to "no"
// once its replacement runs, so the runtime does not start it again. When that
// fails, the container loses its original name and retires again when it starts.
//
// Each step keeps ctx's values but not its cancellation or deadline and gets
// the stop timeout plus 30 seconds.
//
// Parameters:
//   - ctx: The self-update's context.
//   - client: Container client for the restart policy and the rename.
//   - config: Update options holding the stop timeout.
func (p *Predecessor) Retire(ctx context.Context, client RetireClient, config updateParams.Params) {
	if !p.HasOldName() {
		return
	}

	p.log.Debug().Msg("Updating restart policy for old Watchtower container")

	retireOldInstance(p.log, ctx, p.rename.source, client, config.DetachedTimeout())
}

// NewTemporaryRename returns the rename of a container that still has its
// own name.
//
// Until [TemporaryRename.Rename] succeeds, a rollback removes the replacement
// and leaves the container's name alone.
//
// Parameters:
//   - source: The container to replace.
//
// Returns:
//   - TemporaryRename: The rename, with the container under its own name.
func NewTemporaryRename(source *container.Container) TemporaryRename {
	return TemporaryRename{source: source}
}

// ResumeRename returns the rename of a container already under its temporary
// name, such as one an earlier process left, so the rename can be undone.
//
// Parameters:
//   - source: The container under its temporary name.
//   - originalName: The name the rename freed. A rollback of a rename with
//     an empty name leaves the container under its temporary name.
//
// Returns:
//   - TemporaryRename: The rename, with the container under its temporary name.
func ResumeRename(source *container.Container, originalName string) TemporaryRename {
	return TemporaryRename{source: source, originalName: originalName, renamed: true}
}

// Rename gives the container its temporary name, so its replacement can take
// the container's own name.
//
// Parameters:
//   - ctx: Context for the rename.
//   - client: Container client for the rename.
//   - tempName: The container's name until its replacement takes over.
//
// Returns:
//   - error: The client's error when the rename fails.
func (tr *TemporaryRename) Rename(ctx context.Context, client Renamer, tempName string) error {
	if tr.source == nil {
		return nil
	}

	err := client.RenameContainer(ctx, tr.source.ID(), tempName)
	if err != nil {
		return err //nolint:wrapcheck // The client's error already names the failed rename.
	}

	tr.originalName = tr.source.Name()
	tr.renamed = true

	return nil
}

// Rollback undoes the rename after the replacement failed to be created or
// started, so the container takes its name back.
//
// Rollback first removes the replacement when one exists, since it may hold
// the container's name, and does so also for a container that still has its
// own name. Because the update may have run out of time, the rename back keeps
// the values of the update's context without its cancellation or deadline and
// gets the stop timeout plus 30 seconds. A container that already had its
// temporary name keeps it.
//
// Parameters:
//   - log: Logger that names the container.
//   - ctx: The update's context.
//   - client: Container client for the removal and the rename back.
//   - newContainerID: The failed replacement, or empty when it was not
//     created.
//   - config: Update options. The removal waits up to the stop timeout.
//
// Returns:
//   - error: The client's error when the rename back fails, nil otherwise.
func (tr *TemporaryRename) Rollback(
	log *zerolog.Logger,
	ctx context.Context,
	client RollbackClient,
	newContainerID container.ContainerID,
	config updateParams.Params,
) error {
	if tr.source == nil {
		return nil
	}

	removeFailedReplacement(log, ctx, client, tr.source, newContainerID, config)

	if !tr.renamed || tr.originalName == "" {
		return nil
	}

	renameCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), config.DetachedTimeout())
	defer cancel()

	err := client.RenameContainer(renameCtx, tr.source.ID(), tr.originalName)
	if err != nil {
		return err //nolint:wrapcheck // The client's error already names the failed rename.
	}

	tr.renamed = false

	return nil
}

// HasTemporaryName reports whether the container has its temporary name.
//
// Returns:
//   - bool: True while the container has its temporary name.
func (tr *TemporaryRename) HasTemporaryName() bool {
	return tr.renamed
}

// removeFailedReplacement stops and removes a replacement that failed, so the
// container it was created from can take its name back.
//
// It does nothing for an empty container ID. The removal keeps ctx's values
// but not its cancellation or deadline, and gets the stop timeout plus 30
// seconds, using the source's own stop timeout when it is longer, since the
// replacement copies it. A replacement already gone counts as removed. A
// failure is logged at debug only.
//
// Parameters:
//   - log: Logger that names the source container.
//   - ctx: The update's context.
//   - client: Container client for the removal.
//   - source: The container the replacement was created from.
//   - newContainerID: ID of the failed replacement.
//   - config: Update options. The stop waits up to the stop timeout.
func removeFailedReplacement(
	log *zerolog.Logger,
	ctx context.Context,
	client ReplacementRemover,
	source *container.Container,
	newContainerID container.ContainerID,
	config updateParams.Params,
) {
	if newContainerID == "" {
		return
	}

	clogVal := log.With().Str("new_id", newContainerID.ShortID()).Logger()
	clog := &clogVal

	clog.Debug().Msg("Removing failed replacement")

	cleanupCtx, cancel := context.WithTimeout(
		context.WithoutCancel(ctx),
		config.DetachedStopTimeout(source),
	)
	defer cancel()

	failedNew, err := client.GetContainer(cleanupCtx, newContainerID)
	if err != nil {
		clog.Debug().
			Err(err).
			Msg("Failed to inspect failed replacement")

		return
	}

	err = client.StopAndRemoveContainer(cleanupCtx, failedNew, config.Timeout)
	if err != nil && !cerrdefs.IsNotFound(err) {
		clog.Debug().
			Err(err).
			Msg("Failed to remove failed replacement")
	}
}
