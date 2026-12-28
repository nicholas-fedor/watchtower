package rebuild

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/distribution/reference"
	"github.com/rs/zerolog"

	"github.com/nicholas-fedor/watchtower/internal/container"
	"github.com/nicholas-fedor/watchtower/internal/container/provenance"
	"github.com/nicholas-fedor/watchtower/internal/git"
	"github.com/nicholas-fedor/watchtower/internal/git/apply"
	"github.com/nicholas-fedor/watchtower/internal/observability/logging"
	updateParams "github.com/nicholas-fedor/watchtower/internal/update/params"
	"github.com/nicholas-fedor/watchtower/internal/update/state"
)

// ImageBuilder builds images from a remote Git build context.
type ImageBuilder interface {
	// BuildRemoteImage builds the Dockerfile at the remote context and tags the
	// result with every tag. The daemon clones the remote with the
	// credentials, or anonymously when they are nil.
	BuildRemoteImage(
		ctx context.Context,
		remote string,
		credentials *url.Userinfo,
		dockerfile string,
		tags []string,
	) (container.ImageID, error)
}

// rebuildTimeout bounds one remote image build or one Compose apply. Both run
// Dockerfile steps and pulls that can take minutes, so they are not held to the
// Git timeout, which covers Git network operations. The bound still ends a
// build or apply that the daemon never finishes.
const rebuildTimeout = 30 * time.Minute

// Errors for rebuilding images from Git.
var (
	// errGitNotAssociated indicates a Git rebuild was requested without an association.
	errGitNotAssociated = errors.New("container is not associated with a Git repository")
	// errStepTimeout indicates a checkout, a build, or an apply ran out of its own time.
	errStepTimeout = errors.New("step exceeded its time limit")
)

// build creates a new image for one container from its Git URL context and
// stamps the container with the commit and tag the image was built from.
//
// The image gets the tag name:git-<shortsha>. The container's image name also
// moves to it, unless a container outside Git monitoring is about to update to
// the image under that name. The container keeps its name in both cases. If the
// name can't move, the container takes the new tag as its name.
//
// Parameters:
//   - log: Process logger.
//   - ctx: Cancellation and timeout.
//   - docker: Docker client.
//   - c: Stale associated container.
//   - result: Monitor result with the target commit.
//   - params: Update parameters.
//   - progress: Session progress, or nil.
//
// Returns:
//   - error: Non-nil when association, remote URL, or the host build fails.
func (s *Session) build(
	log *zerolog.Logger,
	ctx context.Context,
	docker ImageBuilder,
	c *container.Container,
	result git.CheckResult,
	params updateParams.Params,
	progress *state.Progress,
) error {
	assoc, associated := provenance.ResolveAssociation(c, params.Git)
	if !associated {
		return errGitNotAssociated
	}

	dockerfile, err := apply.SafeRelPath(assoc.Dockerfile)
	if err != nil {
		return fmt.Errorf("git dockerfile: %w", err)
	}

	if dockerfile == "" {
		dockerfile = provenance.DefaultDockerfile
	}

	remote, err := apply.RemoteContext(assoc.Repo, result.Commit, assoc.Context)
	if err != nil {
		return fmt.Errorf("git remote context: %w", err)
	}

	name := c.ImageName()
	tag := gitImageTag(name, result.Commit)
	tags := []string{tag}

	_, reserved := s.reserved[familiarImage(name)]

	switch {
	case !provenance.CanMoveImageName(name):
		name = tag
	case reserved:
		// The other container would otherwise be recreated from this build.
	default:
		tags = append(tags, name)
	}

	logFoundGitRevision(log, c, params, result.Tag, result.Commit)

	buildCtx, cancel := context.WithTimeout(ctx, rebuildTimeout)
	defer cancel()

	imageID, err := docker.BuildRemoteImage(buildCtx, remote, s.client.BuildAuth(remote), dockerfile, tags)
	if err != nil {
		return fmt.Errorf("build git image: %w", markStepTimeout(ctx, buildCtx, err))
	}

	provenance.ApplyGitAssociation(c, assoc)
	c.SetImageName(name)
	c.SetReplacementImage(imageID)
	provenance.ApplyGitStamp(c, result.Commit, result.Tag)

	s.mu.Lock()
	s.built[c.ID()] = imageID
	s.mu.Unlock()

	meta := reportGitImage(log, progress, c, imageID, result, params)
	provenance.LogChangelog(log, c, params.Policy, meta)

	withGitMeta(log.Info().
		Str("container", c.Name()).
		Str("image", familiarImage(tag)).
		Str("image_id", imageID.ShortID()),
		c, params, result.Tag, result.Commit).
		Msg(logging.BuiltGitImage)

	return nil
}

// markStepTimeout marks the error of a checkout, a build, or an apply that ran
// out of its own time. Without the mark, the error looks the same as one from
// the deadline of the session.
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

// endedBySession reports whether the end of the session made a rebuild fail.
// A session that ends while a failed step cleans up didn't make it fail. The
// HTTP client returns the cause of a context, such as a stop signal, in place of
// the error of the context.
//
// Parameters:
//   - ctx: The context of the session.
//   - err: Why the rebuild failed, or nil.
//
// Returns:
//   - bool: True when err comes from the end of ctx.
func endedBySession(ctx context.Context, err error) bool {
	if err == nil || ctx.Err() == nil || errors.Is(err, errStepTimeout) {
		return false
	}

	return errors.Is(err, ctx.Err()) || errors.Is(err, context.Cause(ctx))
}

// gitImageTag builds name:git-<shortsha> from the current image name.
//
// Parameters:
//   - imageName: Current image reference.
//   - commit: Full commit SHA.
//
// Returns:
//   - string: Tag applied to the built image.
func gitImageTag(imageName, commit string) string {
	short := shortGitSHA(commit)

	named, err := reference.ParseNormalizedNamed(imageName)
	if err != nil {
		base := imageName
		if i := strings.LastIndex(base, ":"); i > 0 && !strings.Contains(base[i:], "/") {
			base = base[:i]
		}

		return base + ":git-" + short
	}

	return named.Name() + ":git-" + short
}
