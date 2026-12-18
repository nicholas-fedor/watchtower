package check

import (
	"context"
	"strings"
	"time"

	"github.com/rs/zerolog"

	"github.com/nicholas-fedor/watchtower/internal/container"
	"github.com/nicholas-fedor/watchtower/internal/container/filters"
	containerImage "github.com/nicholas-fedor/watchtower/internal/container/image"
	"github.com/nicholas-fedor/watchtower/internal/container/oci"
	"github.com/nicholas-fedor/watchtower/internal/container/provenance"
	"github.com/nicholas-fedor/watchtower/internal/git"
	"github.com/nicholas-fedor/watchtower/internal/registry/auth"
	"github.com/nicholas-fedor/watchtower/internal/registry/ratelimit"
	updateConfig "github.com/nicholas-fedor/watchtower/internal/settings/config/update"
	updateParams "github.com/nicholas-fedor/watchtower/internal/update/params"
)

// UpdateChecker lists containers and checks each one for a newer image.
type UpdateChecker interface {
	// ListContainers returns the containers that pass every filter.
	ListContainers(ctx context.Context, filter ...filters.Filter) ([]*container.Container, error)
	// CheckContainerUpdate reports whether a newer image is available for the
	// container, with the latest image ID and digest.
	CheckContainerUpdate(
		ctx context.Context,
		target *container.Container,
		policy updateConfig.Policy,
		session *auth.Session,
	) (bool, container.ImageID, string, error)
}

// ContainerCheck holds the update availability result for a single container.
//
// This endpoint never pulls an image, so the latest* fields are always empty.
type ContainerCheck struct {
	Timestamp            time.Time `json:"timestamp"`
	Name                 string    `json:"name"`
	Image                string    `json:"image"`
	ImageID              string    `json:"image_id"`
	Digest               string    `json:"digest"`
	LatestImageID        string    `json:"latest_image_id"`
	GitCommit            string    `json:"git_commit,omitempty"`
	LatestDigest         string    `json:"latest_digest"`
	Error                string    `json:"error,omitempty"`
	UpdateSource         string    `json:"update_source,omitempty"`
	GitRepo              string    `json:"git_repo,omitempty"`
	GitRef               string    `json:"git_ref,omitempty"`
	Changelog            string    `json:"changelog,omitempty"`
	OCISource            string    `json:"oci_source,omitempty"`
	ImageURL             string    `json:"image_url,omitempty"`
	Documentation        string    `json:"documentation,omitempty"`
	CurrentImageVersion  string    `json:"current_image_version,omitempty"`
	CurrentImageRevision string    `json:"current_revision,omitempty"`
	LatestImageVersion   string    `json:"latest_image_version,omitempty"`
	LatestImageRevision  string    `json:"latest_revision,omitempty"`
	UpdateAvailable      bool      `json:"update_available"`
}

// CheckResponse is the response returned by POST /v1/check.
type CheckResponse struct {
	Timestamp  string           `doc:"When the response was generated."       format:"date-time" json:"timestamp"`
	APIVersion string           `doc:"Version of the HTTP API."                                  json:"api_version"`
	Containers []ContainerCheck `doc:"The result for each checked container."                    json:"containers"`
	Count      int              `doc:"Number of containers checked."                             json:"count"`
}

// CheckFunc performs the update availability check for all watched containers.
type CheckFunc func(ctx context.Context, images, names []string) ([]ContainerCheck, error)

// splitFilterValues splits the values of a filter query parameter into its
// entries.
//
// One value can list several entries separated by commas (?name=a,b), and the
// parameter can be repeated (?name=a&name=b). Entries are trimmed and empty
// ones are dropped.
//
// Parameters:
//   - values: The parameter's values, one for each time it appears.
//
// Returns:
//   - []string: The entries, or nil when there are none.
func splitFilterValues(values []string) []string {
	var results []string

	for _, v := range values {
		for p := range strings.SplitSeq(v, ",") {
			trimmed := strings.TrimSpace(p)
			if trimmed != "" {
				results = append(results, trimmed)
			}
		}
	}

	return results
}

// CheckForUpdates checks all watched containers for available image updates.
//
// Associated Git-watched containers use the same watch split as scheduled
// updates: CheckContainer compares the hosted Git ref and does not clone or
// build. Other containers query the registry for the latest digest (HEAD with
// GET fallback) without pulling image layers.
// If no-pull is configured, then only the local cache is used for registry checks.
// Configured image cooldown checks are not applied.
// The provided filter determines which containers are included.
// nil or a pass-through filter includes all.
//
// Parameters:
//   - ctx: Context for the Docker API call.
//   - client: Docker client.
//   - filter: Combined container filter (general + image + name constraints).
//   - params: Update parameters (NoPull, LabelPrecedence).
//   - rateLimiter: Rate limiter shared by the process's registry requests.
//     Must not be nil.
//   - gitClient: Git monitor client.
//
// Returns:
//   - []ContainerCheck: Update availability for each matching container.
//   - error: Non-nil if listing containers fails.
func CheckForUpdates(log *zerolog.Logger,
	ctx context.Context,
	client UpdateChecker,
	filter filters.Filter,
	params updateParams.Params,
	rateLimiter *ratelimit.Limiter,
	gitClient *git.Client,
) ([]ContainerCheck, error) {
	containers, err := client.ListContainers(ctx, filter)
	if err != nil {
		return nil, err //nolint:wrapcheck // The client's error already names the failed listing.
	}

	// The request's registry checks share one session.
	session := auth.NewSession(params.Registry, rateLimiter)

	results := make([]ContainerCheck, 0, len(containers))
	now := time.Now().UTC()

	for _, c := range containers {
		if filter != nil && !filter(c) {
			continue
		}

		result := newContainerCheck(c, now)

		applyReportMetadata(c, params, &result)

		if isGitWatched(log, c, params, gitClient) {
			checkGitSource(ctx, log, c, params, gitClient, &result)
		} else {
			checkRegistrySource(ctx, log, client, c, params, session, &result)
		}

		results = append(results, result)
	}

	return results, nil
}

// newContainerCheck builds the identity fields every result carries,
// including the digest of the image the container runs.
//
// Parameters:
//   - c: Container being checked.
//   - now: Timestamp shared by every result in one run.
//
// Returns:
//   - ContainerCheck: Populated identity fields, source and availability left unset.
func newContainerCheck(c *container.Container, now time.Time) ContainerCheck {
	return ContainerCheck{
		Name:      c.Name(),
		Image:     c.ImageName(),
		ImageID:   string(c.ImageID()),
		Digest:    containerImage.LocalDigest(c),
		Timestamp: now,
	}
}

// applyReportMetadata copies resolved Git and OCI metadata onto a result.
//
// Parameters:
//   - c: Container being checked.
//   - params: Update parameters.
//   - result: Result to populate in place.
//
// Returns:
//   - none.
func applyReportMetadata(c *container.Container, params updateParams.Params, result *ContainerCheck) {
	meta := provenance.ResolveReportMeta(c, params.Git, provenance.ChangelogVars{}, oci.Annotations{})
	result.GitRepo = meta.GitRepo
	result.GitRef = meta.GitRef
	result.Changelog = meta.Changelog
	result.OCISource = meta.Source
	result.ImageURL = meta.ImageURL
	result.Documentation = meta.Documentation
	result.CurrentImageVersion = meta.CurrentVersion
	result.CurrentImageRevision = meta.CurrentRevision
}

// isGitWatched reports whether a container is checked against its hosted Git
// source rather than its registry image.
//
// Without a Git client the container falls back to the registry check.
//
// Parameters:
//   - log: Process logger.
//   - c: Container being checked.
//   - params: Update parameters.
//   - gitClient: Git client, or nil when Git monitoring is unavailable.
//
// Returns:
//   - bool: True when the Git source check applies.
func isGitWatched(
	log *zerolog.Logger,
	c *container.Container,
	params updateParams.Params,
	gitClient *git.Client,
) bool {
	if gitClient == nil {
		return false
	}

	return provenance.ShouldMonitor(log, c, params.Git)
}

// checkGitSource compares the hosted Git ref for a container.
//
// With no-pull, it reports no update without contacting the Git remote. A
// scheduled session still checks the remote and reports the container stale.
// It never rebuilds the container. A resolved tag refines the changelog link
// to that release.
//
// Parameters:
//   - ctx: Context for the Git request.
//   - log: Process logger.
//   - c: Container being checked.
//   - params: Update parameters.
//   - gitClient: Git client.
//   - result: Result to populate in place.
//
// Returns:
//   - none.
func checkGitSource(
	ctx context.Context,
	log *zerolog.Logger,
	c *container.Container,
	params updateParams.Params,
	gitClient *git.Client,
	result *ContainerCheck,
) {
	result.UpdateSource = "git"

	// No-pull never rebuilds. The endpoint does not contact the Git remote.
	if c.IsNoPull(params.Policy) {
		return
	}

	checkResult, err := git.CheckContainer(ctx, gitClient, c, params.Git)
	if err != nil {
		result.Error = err.Error()
		logCheckFailure(log, c, err, "Failed to check container Git source")

		return
	}

	result.UpdateAvailable = checkResult.Stale
	result.GitCommit = checkResult.Commit

	if checkResult.Tag != "" {
		result.Changelog = provenance.ResolveReportMeta(
			c,
			params.Git,
			provenance.ChangelogVars{
				Tag:    checkResult.Tag,
				Commit: checkResult.Commit,
			},
			oci.Annotations{},
		).Changelog
	}
}

// checkRegistrySource compares the remote digest for a container.
//
// It uses the same watch split as a scheduled update, so no-pull and cooldown
// behavior match without pulling image layers.
//
// Parameters:
//   - ctx: Context for the registry request.
//   - log: Process logger.
//   - client: Docker client.
//   - c: Container being checked.
//   - params: Update parameters.
//   - session: The request's registry session.
//   - result: Result to populate in place.
//
// Returns:
//   - none.
func checkRegistrySource(
	ctx context.Context,
	log *zerolog.Logger,
	client UpdateChecker,
	c *container.Container,
	params updateParams.Params,
	session *auth.Session,
	result *ContainerCheck,
) {
	result.UpdateSource = "registry"

	available, latestID, latestDigest, err := client.CheckContainerUpdate(ctx, c, params.Policy, session)
	if err != nil {
		result.Error = err.Error()
		logCheckFailure(log, c, err, "Failed to check container for updates")

		return
	}

	result.UpdateAvailable = available

	if latestDigest != "" {
		result.LatestDigest = latestDigest
	}

	if latestID != "" {
		result.LatestImageID = string(latestID)
	}
}

// logCheckFailure records a per-container check failure.
//
// The notify field keeps the entry out of the notification stream, because a
// single failing container is already reported in the response body.
//
// Parameters:
//   - log: Process logger.
//   - c: Container that failed to check.
//   - err: Failure to record.
//   - message: Log message describing the failing check.
//
// Returns:
//   - none.
func logCheckFailure(log *zerolog.Logger, c *container.Container, err error, message string) {
	log.Debug().
		Err(err).
		Str("container", c.Name()).
		Str("image", c.ImageName()).
		Str("notify", "no").
		Msg(message)
}
