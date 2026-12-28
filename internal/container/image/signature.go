package image

import (
	"context"
	"errors"
	"fmt"

	"github.com/rs/zerolog"

	"github.com/nicholas-fedor/watchtower/internal/container"
	"github.com/nicholas-fedor/watchtower/internal/container/image/trust"
	"github.com/nicholas-fedor/watchtower/internal/observability/logging"
	"github.com/nicholas-fedor/watchtower/internal/registry"
	"github.com/nicholas-fedor/watchtower/internal/registry/digest"
	"github.com/nicholas-fedor/watchtower/internal/registry/signature"
	updateConfig "github.com/nicholas-fedor/watchtower/internal/settings/config/update"
)

// SignatureError reports that the image signature policy blocked a
// container's update, with the details that reports and notifications show.
type SignatureError struct {
	// Err is why the image is not accepted.
	Err error
	// Digest is the digest that was checked, or empty when it is unknown.
	Digest string
}

// signatureSource opens the signatures stored for one image digest, in the
// image's own repository or in another one an authority reads from.
type signatureSource struct {
	// client supplies the logger and the registry session.
	client Client
	// image is the reference of the image that is verified.
	image string
	// digest is the image digest the signatures are for.
	digest string
}

// errSignatureRequired indicates an image outside every rule's patterns, for
// a container that requires a rule.
var errSignatureRequired = errors.New("no rule of the image signature policy covers the image")

// signatureWarnings records the warn mode failures logged during this
// process, so each is logged at warn level once per container and image.
var signatureWarnings logging.ReportedProblems

// Error returns the reason the image is not accepted.
//
// Returns:
//   - string: The error message.
func (e *SignatureError) Error() string { return e.Err.Error() }

// Unwrap returns the reason the image is not accepted.
//
// Returns:
//   - error: The reason.
func (e *SignatureError) Unwrap() error { return e.Err }

// Signatures returns the signatures stored for the image's digest in a
// repository. The registry is not contacted until the signatures are read.
//
// Parameters:
//   - repository: Repository that stores the signatures, or empty for the
//     image's own.
//
// Returns:
//   - trust.Signatures: The repository's stored signatures.
//   - error: Non-nil if the repository's credentials cannot be loaded.
func (s *signatureSource) Signatures(_ context.Context, repository string) (trust.Signatures, error) {
	image := s.image
	if repository != "" {
		image = repository
	}

	opts, err := registry.GetPullOptions(s.client.logger(), image)
	if err != nil {
		return nil, fmt.Errorf("registry credentials: %w", err)
	}

	stored := digest.NewRepository(s.client.logger(), image, opts.RegistryAuth, s.client.session)

	return signature.NewLookup(stored, s.digest) //nolint:wrapcheck // The lookup's error already names the digest.
}

// VerifyUpdateImage checks the image a container is about to be recreated
// from against the image signature policy.
//
// Callers run it once the session has made its last pull and its last build,
// since either can leave another image under the container's tag after the
// container's own check.
//
// Parameters:
//   - ctx: Context for the image inspect and the registry reads.
//   - sourceContainer: Container that is about to be updated.
//   - policy: Update policy for the require-image-signature setting.
//   - checked: ID of the image the container's staleness check accepted.
//
// Returns:
//   - container.ImageID: ID of the accepted image, which the container must be
//     recreated from. Empty when the client has no policy.
//   - error: A [SignatureError] when the container's tag points to another
//     image in the local store that the policy does not accept, or that
//     cannot be inspected.
func (c Client) VerifyUpdateImage(
	ctx context.Context,
	sourceContainer *container.Container,
	policy updateConfig.Policy,
	checked container.ImageID,
) (container.ImageID, error) {
	// A client without a policy accepts every image, so the container follows
	// its tag.
	if c.signatures == nil {
		return "", nil
	}

	info, err := c.api.ImageInspect(ctx, sourceContainer.ImageName())
	if err != nil {
		return "", &SignatureError{
			Err:    fmt.Errorf("%w: %s: %w", errInspectImageFailed, sourceContainer.ImageName(), err),
			Digest: "",
		}
	}

	tagged := container.ImageID(info.ID)
	if tagged == checked {
		return tagged, nil
	}

	clogVal := c.logger().With().
		Str("container", sourceContainer.Name()).
		Str("image", sourceContainer.ImageName()).
		Logger()

	err = c.verifySignature(
		ctx,
		sourceContainer,
		policy,
		digestsOf(info.RepoDigests, ExtractImageDigest(info.RepoDigests, sourceContainer.ImageName())),
		&clogVal,
	)
	if err != nil {
		return "", err
	}

	return tagged, nil
}

// verifySignature checks an image the container would be updated to against
// the image signature policy.
//
// An image that a rule covers needs the signatures the rule requires. An
// image without a rule passes unless the container requires one. A failed
// rule in warn mode is logged and passes. An image with several digests
// passes when one of them does.
//
// Parameters:
//   - ctx: Context for the registry reads.
//   - sourceContainer: Container that would be updated.
//   - policy: Update policy for the require-image-signature setting.
//   - digests: Registry digests of the new image. An image without one is
//     given as one empty digest.
//   - clog: Logger with the container's fields.
//
// Returns:
//   - error: A [SignatureError] with the first digest when the update is
//     blocked.
func (c Client) verifySignature(
	ctx context.Context,
	sourceContainer *container.Container,
	policy updateConfig.Policy,
	digests []string,
	clog *zerolog.Logger,
) error {
	// An empty digest makes the rules that cover the image fail.
	if len(digests) == 0 {
		digests = []string{""}
	}

	var (
		result trust.Result
		err    error
	)

	imageDigest := digests[0]

	if c.signatures != nil {
		for i, candidate := range digests {
			source := &signatureSource{client: c, image: sourceContainer.ImageName(), digest: candidate}

			outcome, verifyErr := c.signatures.Verify(ctx, sourceContainer.ImageName(), candidate, source)

			// A later digest replaces the outcome only when it passes where
			// the outcome so far failed or warned.
			if i == 0 || (verifyErr == nil && (err != nil || len(outcome.Warnings) < len(result.Warnings))) {
				result, err, imageDigest = outcome, verifyErr, candidate
			}

			if (err == nil && len(result.Warnings) == 0) || ctx.Err() != nil {
				break
			}
		}
	}

	// A monitor-only container is checked again at every poll without being
	// updated, and a warning that repeats there is logged at debug level.
	for _, warning := range result.Warnings {
		clog.WithLevel(signatureWarnings.Level("warn mode", string(sourceContainer.ID()), imageDigest, warning.Error())).
			Err(warning).
			Str("digest", imageDigest).
			Msg(logging.ImageSignatureWarning)
	}

	if err == nil && !result.Matched && sourceContainer.RequiresImageSignature(policy) {
		err = errSignatureRequired
	}

	if err != nil {
		return &SignatureError{Err: err, Digest: imageDigest}
	}

	// A rule that failed in warn mode has logged its own line.
	if result.Matched && len(result.Warnings) == 0 {
		clog.Debug().
			Str("digest", imageDigest).
			Msg("Image signature verified")
	}

	return nil
}
