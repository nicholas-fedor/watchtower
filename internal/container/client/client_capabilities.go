package client

import (
	"context"
	"fmt"
	"net/url"

	"github.com/nicholas-fedor/watchtower/internal/container"
	"github.com/nicholas-fedor/watchtower/internal/container/copyfile"
	"github.com/nicholas-fedor/watchtower/internal/container/ephemeral"
	containerImage "github.com/nicholas-fedor/watchtower/internal/container/image"
)

// BuildRemoteImage builds an image from a Git URL context.
//
// The Docker daemon clones the repository. Watchtower does not.
//
// Parameters:
//   - ctx: Cancellation and timeout.
//   - remote: Docker Git context URL with a full commit SHA, without credentials.
//   - credentials: User and password for the clone, or nil for an anonymous clone.
//   - dockerfile: Dockerfile path relative to that context. Empty means Dockerfile.
//   - tags: Image tags to apply.
//
// Returns:
//   - container.ImageID: Built image ID.
//   - error: Non-nil when the build or inspect fails.
func (c *Client) BuildRemoteImage(
	ctx context.Context,
	remote string,
	credentials *url.Userinfo,
	dockerfile string,
	tags []string,
) (container.ImageID, error) {
	imageID, err := containerImage.BuildFromGit(c.logger(), ctx, c.api, remote, credentials, dockerfile, tags)
	if err != nil {
		return "", fmt.Errorf("build image from Git: %w", err)
	}

	return imageID, nil
}

// SnapshotCopyFiles captures labeled files before the source is removed.
//
// Parameters:
//   - ctx: Context for cancellation and timeout control.
//   - source: Source container about to be stopped and removed.
//
// Returns:
//   - error: Non-nil if a labeled path cannot be snapshotted.
func (c *Client) SnapshotCopyFiles(ctx context.Context, source *container.Container) error {
	snapshot, err := copyfile.Capture(c.logger(), ctx, c.api, source)
	if err != nil {
		return fmt.Errorf("capture copy-file snapshot: %w", err)
	}

	if snapshot.Empty() {
		return nil
	}

	err = c.copyFiles.Store(source.ID(), snapshot)
	if err != nil {
		return fmt.Errorf("store copy-file snapshot: %w", err)
	}

	return nil
}

// injectStoredCopyFiles writes a stored snapshot into a newly created container.
//
// Parameters:
//   - ctx: Context for cancellation and timeout control.
//   - source: Source container whose snapshot should be injected.
//   - newID: ID of the replacement container.
//
// Returns:
//   - error: Non-nil if a stored file cannot be written into the new container.
func (c *Client) injectStoredCopyFiles(
	ctx context.Context,
	source *container.Container,
	newID container.ContainerID,
) error {
	snapshot, ok := c.copyFiles.Take(source.ID())
	if !ok {
		return nil
	}

	err := copyfile.Inject(c.logger(), ctx, c.api, string(newID), source, snapshot)
	if err != nil {
		return fmt.Errorf("inject copy files: %w", err)
	}

	return nil
}

// DiscardCopyFiles drops a leftover snapshot for the source container.
//
// Parameters:
//   - containerID: Source container ID whose snapshot should be discarded.
func (c *Client) DiscardCopyFiles(containerID container.ContainerID) {
	c.copyFiles.Take(containerID)
}

// CreateEphemeralOrchestrator creates a short-lived container that orchestrates
// the Watchtower self-update transition.
//
// The ephemeral container uses the same Watchtower image (already pulled) with
// the --self-update-orchestrator flag. It is configured with AutoRemove for
// automatic cleanup and mounts the Docker socket for container management.
//
// The ephemeral container carries the ephemeral orchestrator label, which
// keeps startup cleanup from removing it as an excess Watchtower instance
// even when the image gives it the Watchtower label.
//
// The orchestrator connects to the Docker daemon the way this client does, and
// it inherits the process's settings for volume removal, CPU copying, memory
// swappiness, and logging.
//
// Parameters:
//   - ctx: Context for cancellation and timeout control.
//   - sourceContainer: Current Watchtower container being replaced.
//   - newImage: Image reference for the new Watchtower container.
//   - containerChain: Container chain label for lineage tracking.
//   - cleanup: When true, the orchestrator removes the old image after handoff.
//
// Returns:
//   - container.ContainerID: ID of the ephemeral orchestrator container.
//   - error: Non-nil if creation or start fails, nil on success.
func (c *Client) CreateEphemeralOrchestrator(
	ctx context.Context,
	sourceContainer *container.Container,
	newImage string,
	containerChain string,
	cleanup bool,
) (container.ContainerID, error) {
	//nolint:wrapcheck // The orchestrator's error already names the step that failed.
	return ephemeral.CreateOrchestrator(c.log, ctx, c.api, sourceContainer, newImage, containerChain, cleanup, ephemeral.Settings{
		Docker: c.Docker,
		Env:    c.OrchestratorEnv,
	})
}
