package project

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/transport"

	goGit "github.com/go-git/go-git/v5"
)

// ErrDirty indicates the worktree has local changes and stash is off.
var ErrDirty = errors.New("git project worktree is dirty")

var (
	errRestoreHeadMissing = errors.New("restore project head: missing directory or commit")
	errRestoreHeadInvalid = errors.New("restore project head: invalid commit")
)

type remoteOperationError struct {
	cause error
}

// Error returns a sanitized message for a remote operation failure.
//
// Returns:
//   - string: Generic remote operation failure message.
func (e *remoteOperationError) Error() string {
	return "remote operation failed"
}

// Unwrap returns the underlying remote operation error.
//
// Returns:
//   - error: Original error, if present.
func (e *remoteOperationError) Unwrap() error {
	return e.cause
}

// sanitizeRemoteError wraps err so its message cannot expose remote details.
//
// Parameters:
//   - err: Error returned by a remote operation.
//
// Returns:
//   - error: Sanitized wrapper, or nil when err is nil.
func sanitizeRemoteError(err error) error {
	if err == nil {
		return nil
	}

	return &remoteOperationError{cause: err}
}

// CheckoutOptions controls how a project worktree is moved to a commit.
type CheckoutOptions struct {
	// AuthFor returns fetch credentials suited to the origin URL's scheme.
	// Without AuthFor or with a nil result, go-git uses the credentials in an
	// HTTP origin URL and the SSH agent for an SSH origin.
	AuthFor func(repoURL string) (transport.AuthMethod, error)
	// Prior, when non-nil, receives the state from before checkout.
	// A caller that doesn't apply the commit passes it to [RestoreHead].
	Prior *Prior
	// CABundle is extra PEM CAs for HTTPS fetch.
	CABundle []byte
	// Stash leaves local files as they are instead of failing with ErrDirty.
	Stash bool
	// InsecureSkipTLS skips TLS verification for HTTPS fetch.
	InsecureSkipTLS bool
}

// Prior is the state of a worktree from before a checkout.
type Prior struct {
	// local are the local files that the checkout left alone.
	local map[string]struct{}
	// Head is the commit that HEAD named.
	Head string
}

// projectCheckout is a checkout in progress of an existing project worktree.
//
// It keeps what an undo needs: the HEAD before checkout and the local files to
// leave alone.
type projectCheckout struct {
	// repo is the open project repository.
	repo *goGit.Repository
	// worktree is the repository's worktree.
	worktree *goGit.Worktree
	// root is the worktree root.
	root string
	// local are the local files that the checkout and its undo leave alone.
	local map[string]struct{}
	// opts are the caller's checkout options.
	opts CheckoutOptions
	// prior is the HEAD before checkout, or zero when it could not be read.
	prior plumbing.Hash
}

// Checkout fetches origin and checks out commit in an existing worktree.
//
// The worktree and its HEAD are read after the fetch, just before the
// checkout, so a change made during the fetch counts. When Stash is false
// and the worktree is dirty, the call fails. When Stash is true, modified and
// untracked files keep their local content. Files that Git ignores stay in
// place. One that the commit would overwrite counts as a local change.
// Fetch uses AuthFor, CABundle, and InsecureSkipTLS when set. If fetch fails
// but commit is already in the local object store, checkout continues.
// A checkout that fails or is canceled after the worktree changed puts the
// previous HEAD and its files back.
//
// Parameters:
//   - ctx: Cancellation and timeout for the fetch and checkout.
//   - dir: Existing Git checkout (Compose project directory).
//   - commit: Commit SHA from monitoring.
//   - opts: Stash, auth, and TLS settings.
//
// Returns:
//   - error: Non-nil on dirty-tree, missing commit, or checkout failure.
func Checkout(ctx context.Context, dir, commit string, opts CheckoutOptions) error {
	checkout, err := openCheckout(ctx, dir, opts)
	if err != nil {
		return err
	}

	hash, err := checkout.resolve(ctx, commit)
	if err != nil {
		return err
	}

	err = checkout.captureLocal(hash)
	if err != nil {
		return err
	}

	return checkout.switchTo(ctx, hash)
}

// openCheckout opens the project repository and its worktree.
//
// Parameters:
//   - ctx: Cancellation for the checkout.
//   - dir: Existing Git checkout.
//   - opts: The caller's checkout options.
//
// Returns:
//   - *projectCheckout: The opened checkout.
//   - error: Non-nil when ctx is done or the repository or its worktree cannot
//     be opened.
func openCheckout(ctx context.Context, dir string, opts CheckoutOptions) (*projectCheckout, error) {
	err := checkoutCanceled(ctx)
	if err != nil {
		return nil, err
	}

	repo, err := goGit.PlainOpen(dir)
	if err != nil {
		return nil, fmt.Errorf("open git project: %w", err)
	}

	err = checkoutCanceled(ctx)
	if err != nil {
		return nil, err
	}

	worktree, err := repo.Worktree()
	if err != nil {
		return nil, fmt.Errorf("project worktree: %w", err)
	}

	return &projectCheckout{
		repo:     repo,
		worktree: worktree,
		root:     dir,
		local:    nil,
		opts:     opts,
		prior:    plumbing.ZeroHash,
	}, nil
}

// resolve fetches origin and resolves commit.
//
// A commit already in the local object store is enough to check out, so a
// fetch that fails on a private origin or a dead remote does not end the
// checkout. A fetch that ends because ctx is done ends the checkout.
//
// Parameters:
//   - ctx: Cancellation and timeout for the fetch.
//   - commit: Commit SHA, full or abbreviated.
//
// Returns:
//   - plumbing.Hash: The resolved commit.
//   - error: The cancellation when ctx ended, joined with any fetch error.
//     Otherwise the fetch error when the fetch timed out or the commit is
//     missing, or the resolve error.
func (c *projectCheckout) resolve(ctx context.Context, commit string) (plumbing.Hash, error) {
	fetchErr := fetchOrigin(ctx, c.repo, c.opts)

	err := checkoutCanceled(ctx)
	if err != nil {
		// go-git hides ctx's error when ctx ends while the objects download.
		// The returned error includes both.
		if fetchErr != nil {
			err = fmt.Errorf("%w: %w", err, fetchErr)
		}

		return plumbing.ZeroHash, err
	}

	if errors.Is(fetchErr, context.Canceled) || errors.Is(fetchErr, context.DeadlineExceeded) {
		return plumbing.ZeroHash, fetchErr
	}

	resolved, err := c.repo.ResolveRevision(plumbing.Revision(commit))
	if err != nil {
		canceled := checkoutCanceled(ctx)
		if canceled != nil {
			return plumbing.ZeroHash, canceled
		}

		if fetchErr != nil {
			return plumbing.ZeroHash, fetchErr
		}

		return plumbing.ZeroHash, fmt.Errorf("resolve %s: %w", commit, err)
	}

	err = checkoutCanceled(ctx)
	if err != nil {
		return plumbing.ZeroHash, err
	}

	return *resolved, nil
}

// captureLocal records the worktree's local files and its HEAD for the
// checkout and its undo.
//
// Without Stash, a dirty worktree or an ignored file that the commit would
// overwrite fails with [ErrDirty]. A non-nil Prior receives both too.
//
// Parameters:
//   - hash: The commit to check out.
//
// Returns:
//   - error: [ErrDirty], or the error from reading the worktree or the commit.
func (c *projectCheckout) captureLocal(hash plumbing.Hash) error {
	status, err := c.worktree.Status()
	if err != nil {
		return fmt.Errorf("project status: %w", err)
	}

	if !status.IsClean() && !c.opts.Stash {
		return ErrDirty
	}

	c.local, err = localFiles(c.repo, c.root, status, hash)
	if err != nil {
		return err
	}

	// Report the path, because "git status" doesn't list ignored files.
	if len(c.local) > 0 && !c.opts.Stash {
		return fmt.Errorf("%w: the commit would overwrite %s", ErrDirty, slices.Min(slices.Collect(maps.Keys(c.local))))
	}

	head, err := c.repo.Head()
	if err == nil && head != nil {
		c.prior = head.Hash()

		if c.opts.Prior != nil {
			*c.opts.Prior = Prior{local: c.local, Head: c.prior.String()}
		}
	}

	return nil
}

// switchTo checks the worktree out at hash.
//
// A done ctx leaves the worktree untouched. A checkout that fails or that
// ctx ends is undone, which checks the previous HEAD out again.
//
// Parameters:
//   - ctx: Cancellation for the checkout.
//   - hash: The commit to check out.
//
// Returns:
//   - error: The checkout or cancellation error, joined with any undo failure.
func (c *projectCheckout) switchTo(ctx context.Context, hash plumbing.Hash) error {
	// The context can end while captureLocal reads a large worktree.
	err := checkoutCanceled(ctx)
	if err != nil {
		return err
	}

	err = resetTracked(c.repo, c.worktree, hash, c.local)
	if err != nil {
		return c.abort(err)
	}

	err = checkoutCanceled(ctx)
	if err != nil {
		return c.abort(err)
	}

	return nil
}

// abort undoes a checkout that failed or was canceled after the worktree
// changed.
//
// It checks the previous HEAD out again unless Checkout could not read it.
//
// Parameters:
//   - cause: The error that ended the checkout.
//
// Returns:
//   - error: cause, joined with a failed HEAD rollback.
func (c *projectCheckout) abort(cause error) error {
	if !c.prior.IsZero() {
		err := resetTracked(c.repo, c.worktree, c.prior, c.local)
		if err != nil {
			cause = errors.Join(cause, fmt.Errorf("rollback checkout: %w", err))
		}
	}

	return cause
}

// checkoutCanceled reports a done ctx as a canceled checkout.
//
// Parameters:
//   - ctx: Cancellation for the checkout.
//
// Returns:
//   - error: ctx's error wrapped as a canceled checkout, or nil while ctx is live.
func checkoutCanceled(ctx context.Context) error {
	err := ctx.Err()
	if err != nil {
		return fmt.Errorf("checkout canceled: %w", err)
	}

	return nil
}

// RestoreHead puts the worktree back to its state from before a checkout.
//
// Call this after Checkout returned nil when the caller will not apply that
// commit. A local checkout does not use the caller's context, which may
// have ended already. Modified, untracked, and ignored files keep their local
// content.
//
// Parameters:
//   - dir: Existing Git checkout.
//   - prior: State that Checkout recorded.
//
// Returns:
//   - error: Non-nil when dir or the commit is missing, or the checkout fails.
func RestoreHead(dir string, prior Prior) error {
	if dir == "" || prior.Head == "" {
		return errRestoreHeadMissing
	}

	hash := plumbing.NewHash(prior.Head)
	if hash.IsZero() {
		return fmt.Errorf("%w: %s", errRestoreHeadInvalid, prior.Head)
	}

	repo, err := goGit.PlainOpen(dir)
	if err != nil {
		return fmt.Errorf("restore project head: %w", err)
	}

	worktree, err := repo.Worktree()
	if err != nil {
		return fmt.Errorf("restore project head: %w", err)
	}

	status, err := worktree.Status()
	if err != nil {
		return fmt.Errorf("restore project head: %w", err)
	}

	// The status doesn't list a local file that equals its version in the
	// commit at HEAD. File adds the missing entry.
	for name := range prior.local {
		status.File(name)
	}

	local, err := localFiles(repo, dir, status, hash)
	if err != nil {
		return fmt.Errorf("restore project head: %w", err)
	}

	err = resetTracked(repo, worktree, hash, local)
	if err != nil {
		return fmt.Errorf("restore project head: %w", err)
	}

	return nil
}

// fetchOrigin updates refs from origin using process-wide Git auth and TLS.
//
// Parameters:
//   - ctx: Cancellation and timeout.
//   - repo: Open project repository.
//   - opts: Auth and TLS settings.
//
// Returns:
//   - error: Non-nil when origin exists and cannot be fetched.
func fetchOrigin(ctx context.Context, repo *goGit.Repository, opts CheckoutOptions) error {
	fetchOpts, err := originFetchOptions(originURL(repo), opts)
	if err != nil {
		return err
	}

	err = repo.FetchContext(ctx, fetchOpts)
	if err == nil || errors.Is(err, goGit.NoErrAlreadyUpToDate) || errors.Is(err, goGit.ErrRemoteNotFound) {
		return nil
	}

	return fmt.Errorf("fetch project: %w", sanitizeRemoteError(err))
}

// originFetchOptions builds fetch options for origin with the credentials AuthFor returns.
//
// Parameters:
//   - origin: Origin remote URL, or empty.
//   - opts: Auth and TLS settings.
//
// Returns:
//   - *goGit.FetchOptions: Options for FetchContext.
//   - error: Non-nil when AuthFor fails.
func originFetchOptions(origin string, opts CheckoutOptions) (*goGit.FetchOptions, error) {
	fetchOpts := &goGit.FetchOptions{
		RemoteName:      "origin",
		InsecureSkipTLS: opts.InsecureSkipTLS,
		CABundle:        opts.CABundle,
	}

	if origin == "" || opts.AuthFor == nil {
		return fetchOpts, nil
	}

	auth, err := opts.AuthFor(origin)
	if err != nil {
		return nil, fmt.Errorf("project auth: %w", sanitizeRemoteError(err))
	}

	fetchOpts.Auth = auth

	return fetchOpts, nil
}

// originURL returns the first URL configured on the origin remote.
//
// Parameters:
//   - repo: Open repository.
//
// Returns:
//   - string: Origin URL, or empty when origin is missing.
func originURL(repo *goGit.Repository) string {
	if repo == nil {
		return ""
	}

	remote, err := repo.Remote("origin")
	if err != nil {
		return ""
	}

	cfg := remote.Config()
	if cfg == nil || len(cfg.URLs) == 0 {
		return ""
	}

	return cfg.URLs[0]
}
