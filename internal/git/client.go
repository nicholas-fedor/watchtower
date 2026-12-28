package git

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/rs/zerolog"
	"golang.org/x/sync/semaphore"

	composeLabels "github.com/nicholas-fedor/watchtower/internal/compose/labels"
	"github.com/nicholas-fedor/watchtower/internal/container"
	"github.com/nicholas-fedor/watchtower/internal/container/provenance"
	"github.com/nicholas-fedor/watchtower/internal/container/redact"
	"github.com/nicholas-fedor/watchtower/internal/git/semver"
	gitConfig "github.com/nicholas-fedor/watchtower/internal/settings/config/git"
)

// Options configures a Git watcher client. Credentials stay here, not on [gitConfig.Defaults].
type Options struct {
	Token           string
	Username        string
	Password        string
	SSHKeyPath      string
	SSHKnownHosts   string
	CABundle        []byte
	Timeout         time.Duration
	InsecureSkipTLS bool
}

// CheckRequest is a remote staleness query for one associated container.
type CheckRequest struct {
	Repo       string
	Ref        string
	Policy     string
	Host       string
	LastCommit string
	LastTag    string
	// Rejected is true for a container from a failed Compose apply. A tag
	// policy without a newer release then returns LastCommit, or the commit of
	// LastTag when LastCommit isn't a commit.
	Rejected bool
}

// CheckResult is the outcome of a remote Git check.
type CheckResult struct {
	Commit string
	Tag    string
	Kind   string
	// Ref is the branch or tag name used to clone (empty when unknown).
	Ref string
	// lastCommit is the commit that [CheckContainer] compared the remote
	// against, or empty when it was unknown.
	lastCommit string
	// lastTag is the tag that [CheckContainer] compared the remote against, or
	// empty when there was none. It can come from the remote's tags.
	lastTag string
	// repo is the checked repository without its credentials.
	repo string
	// failedCommits are the commits that failed to apply before the check. The
	// list is empty unless a failed Compose apply created the container.
	failedCommits []string
	Stale         bool
}

// Client inspects remotes and clones repositories for Git-sourced updates.
type Client struct {
	// lister lists a remote's branches and tags for staleness checks.
	lister RefLister
	// log receives the client's log lines.
	log *zerolog.Logger
	// http sends provider API requests, such as tag lists and host probes.
	http *http.Client
	// seen holds, per watch, the remote tip that the container was last known to
	// run.
	seen map[watchKey]remoteTip
	// checking holds the lock of each watch whose first check is running.
	checking map[watchKey]*watchLock
	// rejected holds, per Compose container, the commits that failed applies
	// wrote and the revision from before them.
	rejected map[composeContainerKey]rejectedApply
	// unrestarted holds, per container, the commit and image of a build the
	// no-restart configuration option left unused.
	unrestarted map[container.ContainerID]unrestartedBuild
	// opts holds the credentials, timeout, and host mappings the client uses.
	opts Options
	// mu guards seen, checking, rejected, and unrestarted.
	mu sync.Mutex
}

// watchKey identifies what one container watches.
//
// A container recreated from the same image keeps its key and still gets a pending
// update. One recreated from another image gets a new key, since that image can
// already have the update.
type watchKey struct {
	// name is the container's name, or empty for a Compose container.
	name string
	// compose identifies a Compose container, which a user can rename. It is empty
	// for any other container.
	compose composeContainerKey
	// image is the ID of the container's image.
	image container.ImageID
	// repo is the watched repository.
	repo string
	// ref is the watched branch or tag.
	ref string
	// policy is the semver policy.
	policy string
}

// watchLock lets one first check of a watch run at a time.
type watchLock struct {
	// sem is held by the running check.
	sem *semaphore.Weighted
	// checks counts the running check and the waiting ones.
	checks int
}

// remoteTip is the commit and tag that a watched ref or policy resolved to.
type remoteTip struct {
	// commit is the tip's commit.
	commit string
	// tag is the tip's tag, or empty when there is none.
	tag string
}

// composeContainerKey identifies a Compose container across recreations.
//
// The project directory and the config files are not part of it, because the
// user and Watchtower can run Compose from different paths.
type composeContainerKey struct {
	// project is the Compose project name.
	project string
	// service is the Compose service name.
	service string
	// number is the container's number within the service.
	number string
}

// rejectedApply holds the failed Compose applies of one container since the
// last revision that was accepted.
type rejectedApply struct {
	// previousCommit is the container's commit from before the first of them.
	previousCommit string
	// previousTag is the container's tag from before the first of them.
	previousTag string
	// repo is the container's repository without its credentials.
	repo string
	// commits are the commits that failed to apply.
	commits []string
}

// unrestartedBuild is an image built for a container that was not recreated.
type unrestartedBuild struct {
	// commit is the commit the image was built from.
	commit string
	// image is the image the build produced.
	image container.ImageID
}

// RefLister lists remote refs for staleness checks.
type RefLister interface {
	List(ctx context.Context, repo string) ([]RemoteRef, error)
}

// RemoteRef is a named ref from ls-remote or a provider tag list.
type RemoteRef struct {
	Name string
	Hash string
}

// resolvedRef is a branch or tag resolved to a commit.
type resolvedRef struct {
	Name string
	Hash string
	Kind string
}

const (
	kindBranch        = "branch"
	kindTag           = "tag"
	defaultGitTimeout = 30 * time.Second

	// apiAttemptParts splits the time left on a lookup into equal parts. A
	// provider API attempt gets one part and leaves the rest to the ls-remote
	// fallback.
	apiAttemptParts = 2
)

// New constructs a Git watcher client.
//
// Parameters:
//   - log: Process logger. A nop logger is used when nil.
//   - opts: Credentials, TLS settings, and timeout.
//
// Returns:
//   - *Client: Ready client. Safe to hold when no container is watched.
func New(log *zerolog.Logger, opts Options) *Client {
	if log == nil {
		log = new(zerolog.Nop())
	}

	client := &Client{
		log:  log,
		opts: opts,
		http: newGitHTTPClient(opts.InsecureSkipTLS, opts.CABundle),
	}
	client.lister = gitLister{client: client}

	return client
}

// Check reports whether the remote has advanced past the known running revision.
//
// An empty last-commit or tag is not stale. There is nothing to compare, so
// Watchtower must not rebuild only to write a stamp. Missing refs return an
// error so the container can be skipped without failing the session.
//
// Parameters:
//   - ctx: Cancellation and deadline.
//   - req: Repo, ref, policy, and last observed stamp.
//
// Returns:
//   - CheckResult: Stale flag and the remote commit/tag to build.
//   - error: Non-nil on auth, network, or missing-ref failures.
func (c *Client) Check(ctx context.Context, req CheckRequest) (CheckResult, error) {
	if c == nil {
		return CheckResult{}, nil
	}

	ctx, cancel := c.WithTimeout(ctx)
	defer cancel()

	req.Ref = cmpOr(req.Ref, "main")
	req.Policy = cmpOr(req.Policy, semver.PolicyNone)

	err := validateRef(req.Ref)
	if err != nil {
		return CheckResult{}, err
	}

	if req.Policy != semver.PolicyNone {
		return c.checkTagPolicy(ctx, req)
	}

	return c.checkExactRef(ctx, req)
}

// Clone checks out repo at the resolved revision into a new temp directory.
//
// The caller must remove the returned directory.
//
// Parameters:
//   - ctx: Cancellation and deadline.
//   - repo: Clone URL.
//   - rev: Commit, tag, kind, and ref from Check.
//
// Returns:
//   - string: Temporary directory containing the worktree.
//   - error: Non-nil on clone or checkout failure. The directory is removed on error.
func (c *Client) Clone(ctx context.Context, repo string, rev CheckResult) (string, error) {
	if c == nil {
		return "", fmt.Errorf("%w: client is nil", errCloneFailed)
	}

	ctx, cancel := c.WithTimeout(ctx)
	defer cancel()

	dir, err := os.MkdirTemp("", "watchtower-git-*")
	if err != nil {
		return "", fmt.Errorf("%w: mkdir: %w", errCloneFailed, err)
	}

	err = cloneCheckout(ctx, dir, repo, rev, c)
	if err != nil {
		_ = os.RemoveAll(dir)

		return "", err
	}

	return dir, nil
}

// CheckContainer runs Check using association and stamp labels from the container.
//
// Parameters:
//   - ctx: Cancellation and timeout.
//   - client: Git monitor client.
//   - c: Container to inspect.
//   - defaults: Git settings with mappings and defaults.
//
// Returns:
//   - CheckResult: Empty result when the container is not associated.
//   - error: Wraps [semver.ErrInvalidPolicy] or [provenance.ErrInvalidHost] for an invalid label. Non-nil on monitor failure.
func CheckContainer(
	ctx context.Context,
	client *Client,
	c *container.Container,
	defaults gitConfig.Defaults,
) (CheckResult, error) {
	assoc, ok := provenance.ResolveAssociation(c, defaults)
	if !ok {
		return CheckResult{}, nil
	}

	err := assoc.Validate()
	if err != nil {
		return CheckResult{}, err //nolint:wrapcheck // Validate's error already names the invalid label.
	}

	repo := redact.GitURL(assoc.Repo)

	lastCommit, lastTag, failedCommits := client.baseline(c, repo)
	rejected := len(failedCommits) > 0

	watch := watchKey{
		name:    "",
		compose: composeContainerKey{},
		image:   "",
		repo:    assoc.Repo,
		ref:     assoc.Ref,
		policy:  assoc.Policy,
	}

	if key, ok := composeContainerKeyOf(c); ok {
		watch.compose = key
	} else {
		watch.name = c.Name()
	}

	// The container's inspect data has the image ID even when Docker no longer has
	// the image.
	if info := c.ContainerInfo(); info != nil {
		watch.image = container.ImageID(info.Image)
	}

	// The time spent waiting for another check counts toward the Git timeout.
	ctx, cancel := client.WithTimeout(ctx)
	defer cancel()

	// A semver policy can compare tags. Without one, a container that only has a
	// tag still needs a commit to compare.
	if lastCommit == "" && (lastTag == "" || assoc.Policy == semver.PolicyNone) {
		tip := client.recall(watch)

		// The HTTP API and an update session can both run the first check of a
		// container. A newer tip could then replace the older one and hide the
		// update between them.
		if tip == (remoteTip{}) {
			unlock, err := client.lockWatch(ctx, watch)
			if err != nil {
				return CheckResult{}, err
			}
			defer unlock()

			tip = client.recall(watch)
		}

		lastCommit = tip.commit
		lastTag = cmpOr(lastTag, tip.tag)
	}

	result, err := client.Check(ctx, CheckRequest{
		Repo:       assoc.Repo,
		Ref:        assoc.Ref,
		Policy:     assoc.Policy,
		Host:       assoc.Host,
		LastCommit: lastCommit,
		LastTag:    lastTag,
		Rejected:   rejected,
	})
	if err != nil {
		return result, err
	}

	result.lastCommit = lastCommit
	result.lastTag = cmpOr(result.lastTag, lastTag)
	result.repo = repo
	result.failedCommits = failedCommits

	// The container comes from a failed apply, so its project is applied again
	// even when the remote is back at the revision from before that apply.
	if rejected {
		result.Stale = true
	}

	if !result.Stale {
		client.remember(watch, remoteTip{commit: result.Commit, tag: result.Tag})

		return result, nil
	}

	// A stale container keeps its baseline, so that it is still stale when its
	// update fails and its image no longer shows the commit. The commit in a
	// container's label isn't saved, since it's wrong for a container that the user
	// deploys later from the same image.
	stamp, stampTag := provenance.LastStamp(c)
	if stamp == "" && stampTag == "" {
		client.remember(watch, remoteTip{commit: lastCommit, tag: lastTag})
	}

	return result, nil
}

// WithTimeout returns ctx with the Git timeout unless a tighter deadline exists.
//
// Parameters:
//   - ctx: Parent context.
//
// Returns:
//   - context.Context: Context that expires at the Git timeout.
//   - context.CancelFunc: Cancel function. A no-op when ctx already expires sooner.
func (c *Client) WithTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	timeout := defaultGitTimeout
	if c != nil && c.opts.Timeout > 0 {
		timeout = c.opts.Timeout
	}

	if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) <= timeout {
		return ctx, func() {}
	}

	return context.WithTimeout(ctx, timeout)
}

// RejectApply records a failed Compose apply of a container.
//
// Compose writes the commit into the labels of each container it creates, even
// when the apply then fails. [CheckContainer] reports a container with such a
// commit as stale until [Client.AcceptApply] is called for it. A container
// without a Compose project and service is ignored.
//
// Parameters:
//   - target: The container as it was before the apply.
//   - result: The container's result from [CheckContainer]. Its commit failed to apply.
func (c *Client) RejectApply(target *container.Container, result CheckResult) {
	key, ok := composeContainerKeyOf(target)
	if c == nil || !ok || result.Commit == "" {
		return
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	// The check of a container from a failed apply compares against the revision
	// from before the first failure, so the record keeps that revision.
	rejected := rejectedApply{
		previousCommit: result.lastCommit,
		previousTag:    result.lastTag,
		repo:           result.repo,
		// The container keeps its old label when an apply fails before
		// recreating it. The earlier commits remain in the record for that case.
		commits: slices.Clone(result.failedCommits),
	}

	if !rejected.contains(result.Commit) {
		rejected.commits = append(rejected.commits, result.Commit)
	}

	if c.rejected == nil {
		c.rejected = make(map[composeContainerKey]rejectedApply)
	}

	c.rejected[key] = rejected
}

// AcceptApply forgets the failed Compose applies of a container's service.
//
// An apply brings up a service with all its containers, including one that the
// session doesn't update.
//
// Parameters:
//   - target: A container of a service that a later apply has brought up.
func (c *Client) AcceptApply(target *container.Container) {
	key, ok := composeContainerKeyOf(target)
	if c == nil || !ok {
		return
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	maps.DeleteFunc(c.rejected, func(rejected composeContainerKey, _ rejectedApply) bool {
		return rejected.project == key.project && rejected.service == key.service
	})
}

// AcceptBuild forgets the failed Compose applies of one container.
//
// Parameters:
//   - target: A container that Watchtower has replaced with a Git URL build.
func (c *Client) AcceptBuild(target *container.Container) {
	key, ok := composeContainerKeyOf(target)
	if c == nil || !ok {
		return
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	delete(c.rejected, key)
}

// RecordUnrestartedBuild records an image built for a container that the
// no-restart configuration option leaves running.
//
// The running container keeps its old stamp. Later checks still find it
// stale for the same commit. [Client.UnrestartedBuild] lets a later session in
// this process find the image instead of building it again. The record lasts
// until Watchtower exits.
//
// Parameters:
//   - containerID: Container that was not recreated.
//   - commit: Commit the image was built from.
//   - image: Image the build produced.
func (c *Client) RecordUnrestartedBuild(containerID container.ContainerID, commit string, image container.ImageID) {
	if c == nil || containerID == "" || commit == "" || image == "" {
		return
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	if c.unrestarted == nil {
		c.unrestarted = make(map[container.ContainerID]unrestartedBuild)
	}

	c.unrestarted[containerID] = unrestartedBuild{
		commit: strings.ToLower(strings.TrimSpace(commit)),
		image:  image,
	}
}

// UnrestartedBuild returns the image recorded by [Client.RecordUnrestartedBuild]
// for a container and commit.
//
// Parameters:
//   - containerID: Container to look up.
//   - commit: Commit the current check wants to build.
//
// Returns:
//   - container.ImageID: The image built earlier from commit, or empty when
//     none was recorded or it was built from another commit.
func (c *Client) UnrestartedBuild(containerID container.ContainerID, commit string) container.ImageID {
	if c == nil {
		return ""
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	built, ok := c.unrestarted[containerID]
	if !ok || !sameRevision(commit, built.commit) {
		return ""
	}

	return built.image
}

// repositoryOperationError wraps a remote operation failure without exposing repository credentials.
//
// Parameters:
//   - operation: Operation being performed.
//   - repo: Repository URL or path associated with the operation.
//   - err: Original remote error.
//
// Returns:
//   - error: Sanitized operation error preserving recognized transport and context failures.
func repositoryOperationError(operation, repo string, err error) error {
	safeRepo := sanitizeRepository(repo)
	if safeRepo == "" {
		safeRepo = "repository"
	}

	classified := classifyTransport(err)
	switch {
	case errors.Is(classified, errAuthRequired),
		errors.Is(classified, errAuthFailed),
		errors.Is(classified, errRepoNotFound):
		return fmt.Errorf("%s %s: %w", operation, safeRepo, classified)
	case errors.Is(err, context.Canceled):
		return fmt.Errorf("%s %s: %w", operation, safeRepo, context.Canceled)
	case errors.Is(err, context.DeadlineExceeded):
		return fmt.Errorf("%s %s: %w", operation, safeRepo, context.DeadlineExceeded)
	}

	detail := sanitizeRepositoryMessage(repo, err.Error())
	if detail == "" {
		detail = "remote operation failed"
	}

	return fmt.Errorf("%w: %s %s: %s", errRepositoryOperation, operation, safeRepo, detail)
}

// checkExactRef compares one branch or tag to the last-commit stamp.
//
// Parameters:
//   - ctx: Cancellation and timeout.
//   - req: Repo, ref, and last commit.
//
// Returns:
//   - CheckResult: Stale when a known revision differs from the remote tip.
//   - error: Non-nil when the ref cannot be resolved.
func (c *Client) checkExactRef(ctx context.Context, req CheckRequest) (CheckResult, error) {
	resolved, err := c.resolveRef(ctx, req.Repo, req.Ref, req.Host)
	if err != nil {
		return CheckResult{}, err
	}

	stale := req.LastCommit != "" && !sameRevision(req.LastCommit, resolved.Hash)

	return CheckResult{
		Stale:  stale,
		Commit: resolved.Hash,
		Tag:    tagName(resolved),
		Kind:   resolved.Kind,
		Ref:    resolved.Name,
	}, nil
}

// checkTagPolicy selects a newer semver tag allowed by req.Policy.
//
// Parameters:
//   - ctx: Cancellation and timeout.
//   - req: Repo, policy, and last tag stamp.
//
// Returns:
//   - CheckResult: Stale when a newer allowed tag exists.
//   - error: Non-nil when tags cannot be listed.
func (c *Client) checkTagPolicy(ctx context.Context, req CheckRequest) (CheckResult, error) {
	tags, err := c.listTags(ctx, req.Repo, req.Host)
	if err != nil {
		return CheckResult{}, err
	}

	names := make([]string, 0, len(tags))
	byName := make(map[string]string, len(tags))

	for _, tag := range tags {
		names = append(names, tag.Name)
		byName[tag.Name] = tag.Hash
	}

	lastTag := semver.Baseline(req.LastTag)
	inferred := false
	// An empty or non-semver stamp still names a release when the commit
	// matches that tag. Use the tag so patch and minor do not jump to the
	// highest release.
	if lastTag == "" && req.LastCommit != "" {
		if matched := tagForCommit(byName, req.LastCommit); matched != "" {
			lastTag = matched
			inferred = true
		}
	}

	if lastTag == "" && req.LastCommit == "" {
		selected, ok := semver.SelectTag("", names, req.Policy)
		if !ok {
			// No usable semver tags. Observe the configured ref without
			// treating the missing baseline as a reason to rebuild.
			return c.checkExactRef(ctx, CheckRequest{
				Repo:       req.Repo,
				Ref:        req.Ref,
				Policy:     semver.PolicyNone,
				Host:       req.Host,
				LastCommit: req.LastCommit,
			})
		}

		return CheckResult{
			Stale:  false,
			Commit: byName[selected],
			Tag:    selected,
			Kind:   kindTag,
			Ref:    selected,
		}, nil
	}

	selected, ok := semver.SelectTag(lastTag, names, req.Policy)
	if !ok && req.Rejected {
		return priorRelease(byName, lastTag, req.LastCommit)
	}

	if !ok {
		if inferred {
			return CheckResult{
				Stale:  false,
				Commit: byName[lastTag],
				Tag:    lastTag,
				Kind:   kindTag,
				Ref:    lastTag,
			}, nil
		}

		return CheckResult{Stale: false}, nil
	}

	hash := byName[selected]
	// A known revision that already is the selected tag is the baseline.
	// Remember the tag so the next session does not treat a missing stamp
	// as a reason to rebuild.
	if req.LastCommit != "" && sameRevision(req.LastCommit, hash) {
		return CheckResult{
			Stale:  false,
			Commit: hash,
			Tag:    selected,
			Kind:   kindTag,
			Ref:    selected,
		}, nil
	}

	return CheckResult{
		Stale:   true,
		Commit:  hash,
		Tag:     selected,
		Kind:    kindTag,
		Ref:     selected,
		lastTag: lastTag,
	}, nil
}

// resolveRef resolves ref via the product API, then go-git ls-remote.
//
// Parameters:
//   - ctx: Cancellation and timeout.
//   - repo: Clone URL.
//   - ref: Branch or tag name.
//   - apiOrigin: Optional HTTP API base URL from the git-host label.
//
// Returns:
//   - resolvedRef: Name, hash, and kind.
//   - error: Non-nil when the ref is missing or listing fails.
func (c *Client) resolveRef(ctx context.Context, repo, ref, apiOrigin string) (resolvedRef, error) {
	apiCtx, cancel := apiAttemptContext(ctx)
	resolved, ok, err := c.resolveViaAPI(apiCtx, repo, ref, apiOrigin)

	cancel()

	if err != nil {
		if !errors.Is(err, errAPINotFound) {
			c.log.Debug().
				Err(fmt.Errorf(
					"%w: %s",
					errRepositoryOperation,
					sanitizeRepositoryMessage(repo, err.Error()),
				)).
				Str("repo", sanitizeRepository(repo)).
				Str("ref", ref).
				Msg("Git API resolve failed, using ls-remote")
		}
	} else if ok {
		return resolved, nil
	}

	refs, err := c.lister.List(ctx, repo)
	if err != nil {
		return resolvedRef{}, repositoryOperationError("ls-remote", repo, err)
	}

	return resolveListedRef(refs, ref)
}

// listTags lists remote tags via the product API, then go-git ls-remote.
//
// Parameters:
//   - ctx: Cancellation and timeout.
//   - repo: Clone URL.
//   - apiOrigin: Optional HTTP API base URL from the git-host label.
//
// Returns:
//   - []RemoteRef: Short tag names and commit hashes.
//   - error: Non-nil when listing fails.
func (c *Client) listTags(ctx context.Context, repo, apiOrigin string) ([]RemoteRef, error) {
	apiCtx, cancel := apiAttemptContext(ctx)
	tags, ok, err := c.listTagsViaAPI(apiCtx, repo, apiOrigin)

	cancel()

	if err != nil {
		c.log.Debug().
			Err(fmt.Errorf(
				"%w: %s",
				errRepositoryOperation,
				sanitizeRepositoryMessage(repo, err.Error()),
			)).
			Str("repo", sanitizeRepository(repo)).
			Msg("Git API list tags failed, using ls-remote")
	} else if ok {
		return tags, nil
	}

	refs, err := c.lister.List(ctx, repo)
	if err != nil {
		return nil, repositoryOperationError("ls-remote tags", repo, err)
	}

	byName := collectTagHashes(refs)

	listed := make([]RemoteRef, 0, len(byName))
	for name, hash := range byName {
		listed = append(listed, RemoteRef{Name: name, Hash: hash})
	}

	return listed, nil
}

// apiAttemptContext returns a context for a provider API attempt that leaves
// half of the time remaining on ctx for the ls-remote fallback after it.
//
// Without a deadline on ctx, the attempt ends only with ctx.
//
// Parameters:
//   - ctx: Context of the whole lookup, including its fallback.
//
// Returns:
//   - context.Context: Context for the API attempt.
//   - context.CancelFunc: Releases the attempt's timer once it returns.
func apiAttemptContext(ctx context.Context) (context.Context, context.CancelFunc) {
	// An API request that never receives a response would otherwise use the
	// whole deadline and make the fallback fail at once, even though the Git
	// transport works. A healthy API responds well within half of it.
	deadline, ok := ctx.Deadline()
	if !ok {
		return ctx, func() {}
	}

	return context.WithTimeout(ctx, time.Until(deadline)/apiAttemptParts)
}

// baseline returns the revision to compare a container against.
//
// For a container that a failed Compose apply created, it returns the revision
// from before the first failure.
//
// Parameters:
//   - target: Container to look up.
//   - repo: The container's repository without its credentials.
//
// Returns:
//   - commit: The commit, or empty when it is unknown.
//   - tag: The tag, or empty when there is none.
//   - failedCommits: The commits that failed to apply, or nil when no failed
//     Compose apply created the container.
//
//nolint:nonamedreturns // Same-type returns need names.
func (c *Client) baseline(target *container.Container, repo string) (commit, tag string, failedCommits []string) {
	commit, tag = provenance.Baseline(target)

	key, ok := composeContainerKeyOf(target)
	if c == nil || !ok {
		return commit, tag, nil
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	failed := c.rejected[key]

	// The commit label and the repository show that a failed apply created the
	// container. One that the user deployed at the same commit has no commit label
	// or watches a fork. The ref and the policy aren't compared, because the failed
	// commit's Compose file can change both.
	stamp, _ := provenance.LastStamp(target)
	if failed.repo == repo && failed.contains(stamp) {
		return failed.previousCommit, failed.previousTag, failed.commits
	}

	return commit, tag, nil
}

// lockWatch waits until no other first check of a watch is running.
//
// The caller must call the returned function when its own check ends.
//
// Parameters:
//   - ctx: Ends the wait early.
//   - watch: The container and what it watches.
//
// Returns:
//   - func(): Lets the next check of the watch start.
//   - error: Non-nil when ctx ends during the wait.
func (c *Client) lockWatch(ctx context.Context, watch watchKey) (func(), error) {
	if c == nil {
		return func() {}, nil
	}

	c.mu.Lock()

	lock, ok := c.checking[watch]
	if !ok {
		if c.checking == nil {
			c.checking = make(map[watchKey]*watchLock)
		}

		lock = &watchLock{sem: semaphore.NewWeighted(1), checks: 0}
		c.checking[watch] = lock
	}

	lock.checks++

	c.mu.Unlock()

	// A waiting check still needs the lock, so only the last check removes it.
	leave := func() {
		c.mu.Lock()
		defer c.mu.Unlock()

		lock.checks--
		if lock.checks == 0 {
			delete(c.checking, watch)
		}
	}

	err := lock.sem.Acquire(ctx, 1)
	if err != nil {
		leave()

		return nil, fmt.Errorf("wait for another check of the container: %w", err)
	}

	return func() {
		lock.sem.Release(1)
		leave()
	}, nil
}

// recall returns the remote tip remembered for a watch.
//
// Parameters:
//   - watch: The container and what it watches.
//
// Returns:
//   - remoteTip: The remembered tip, or a zero tip when there is none.
func (c *Client) recall(watch watchKey) remoteTip {
	if c == nil {
		return remoteTip{}
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	return c.seen[watch]
}

// remember stores the remote tip that a container is known to run.
//
// A tip without a commit and a tag is ignored.
//
// Parameters:
//   - watch: The container and what it watches.
//   - tip: The tip to store.
func (c *Client) remember(watch watchKey, tip remoteTip) {
	if c == nil || tip == (remoteTip{}) {
		return
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	if c.seen == nil {
		c.seen = make(map[watchKey]remoteTip)
	}

	c.seen[watch] = tip
}

// contains reports whether a commit is among those that failed to apply.
//
// Parameters:
//   - commit: Commit to look for.
//
// Returns:
//   - bool: True when the commit failed to apply, false otherwise.
func (r rejectedApply) contains(commit string) bool {
	return slices.ContainsFunc(r.commits, func(rejected string) bool {
		return sameRevision(commit, rejected)
	})
}

// composeContainerKeyOf reads a container's Compose identity from its labels.
//
// Parameters:
//   - target: Container to identify.
//
// Returns:
//   - composeContainerKey: The container's project, service, and number.
//   - bool: True when the container has a project and a service.
func composeContainerKeyOf(target *container.Container) (composeContainerKey, bool) {
	if target == nil {
		return composeContainerKey{}, false
	}

	project, _ := target.GetLabel(composeLabels.ComposeProjectLabel)
	service, _ := target.GetLabel(composeLabels.ComposeServiceLabel)
	number, _ := target.GetLabel(composeLabels.ComposeContainerNumber)

	key := composeContainerKey{project: project, service: service, number: number}

	return key, project != "" && service != ""
}

// priorRelease returns the release that a container ran before its failed
// Compose apply.
//
// The commit decides, since the remote can move or delete the tag. The tag's
// current commit is used when the container's own commit is unknown.
//
// Parameters:
//   - byName: Tag name to commit hash.
//   - tag: The container's tag from before the failure, or empty.
//   - commit: The container's revision from before the failure, or empty.
//
// Returns:
//   - CheckResult: The commit and its tag. The kind and the ref are empty,
//     since the tag may refer to another commit.
//   - error: Non-nil when the commit is unknown and the remote lacks the tag.
func priorRelease(byName map[string]string, tag, commit string) (CheckResult, error) {
	// An image version often lacks the v of the remote's tag name.
	if _, ok := byName[tag]; !ok {
		for name := range byName {
			if strings.TrimPrefix(name, "v") == strings.TrimPrefix(tag, "v") {
				tag = name
			}
		}
	}

	// A short commit gets the full hash of its tag. An image's revision label
	// can hold text that isn't a commit.
	if hash := byName[tagForCommit(byName, commit)]; hash != "" {
		commit = hash
	} else if !isHexSHA(commit) {
		commit = byName[tag]
	}

	if commit == "" {
		return CheckResult{}, fmt.Errorf("release from before the failed compose apply: %w: %s", errRefNotFound, tag)
	}

	return CheckResult{Commit: commit, Tag: tag}, nil
}

// tagForCommit returns the highest release tag whose hash matches commit.
//
// Parameters:
//   - byName: Tag name to commit hash.
//   - commit: Known running revision.
//
// Returns:
//   - string: Matching tag name, or empty.
func tagForCommit(byName map[string]string, commit string) string {
	var matches []string

	for name, hash := range byName {
		if sameRevision(commit, hash) {
			matches = append(matches, name)
		}
	}

	return semver.HighestRelease(matches)
}

// tagName returns the resolved name when the ref is a tag.
//
// Parameters:
//   - resolved: Resolved branch or tag.
//
// Returns:
//   - string: Tag name, or empty for a branch.
func tagName(resolved resolvedRef) string {
	if resolved.Kind == kindTag {
		return resolved.Name
	}

	return ""
}

// cmpOr returns value, or fallback when value is empty.
//
// Parameters:
//   - value: Preferred string.
//   - fallback: Used when value is empty.
//
// Returns:
//   - string: Non-empty preference.
func cmpOr(value, fallback string) string {
	if value == "" {
		return fallback
	}

	return value
}

// sameRevision reports whether observed names the same Git object as remote.
//
// A hex prefix of at least 7 characters matches a longer SHA so git-<shortsha>
// image tags compare equal to the full remote tip.
//
// Parameters:
//   - observed: Known running revision.
//   - remote: Resolved remote tip.
//
// Returns:
//   - bool: True when both name the same object.
func sameRevision(observed, remote string) bool {
	observed = strings.ToLower(strings.TrimSpace(observed))

	remote = strings.ToLower(strings.TrimSpace(remote))
	if observed == "" || remote == "" {
		return false
	}

	if observed == remote {
		return true
	}

	if !isHexSHA(observed) || !isHexSHA(remote) {
		return false
	}

	if len(observed) < len(remote) {
		return strings.HasPrefix(remote, observed)
	}

	return strings.HasPrefix(observed, remote)
}

// isHexSHA reports whether revision is a hexadecimal string of at least 7
// characters.
//
// Parameters:
//   - revision: Candidate SHA or prefix.
//
// Returns:
//   - bool: True when the revision can identify a commit, false otherwise.
func isHexSHA(revision string) bool {
	const minRevisionPrefix = 7

	if len(revision) < minRevisionPrefix {
		return false
	}

	for _, r := range revision {
		if !unicode.Is(unicode.ASCII_Hex_Digit, r) {
			return false
		}
	}

	return true
}
