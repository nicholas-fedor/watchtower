package project

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/go-git/go-git/v5/config"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/format/pktline"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/plumbing/protocol/packp"
	"github.com/go-git/go-git/v5/plumbing/transport"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	goGit "github.com/go-git/go-git/v5"
	gitHTTP "github.com/go-git/go-git/v5/plumbing/transport/http"
)

// unreachableOrigin is the URL of an origin remote where every fetch fails.
const unreachableOrigin = "https://127.0.0.1:1/nope.git"

func TestCheckoutStashKeepsLocalEnv(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	repo, err := goGit.PlainInit(dir, false)
	require.NoError(t, err)

	worktree, err := repo.Worktree()
	require.NoError(t, err)

	require.NoError(t, os.WriteFile(filepath.Join(dir, "compose.yaml"), []byte("services: {}\n"), 0o600))

	_, err = worktree.Add("compose.yaml")
	require.NoError(t, err)

	first, err := worktree.Commit("init", &goGit.CommitOptions{
		Author: &object.Signature{Name: "t", Email: "t@example.com", When: time.Now()},
	})
	require.NoError(t, err)

	require.NoError(t, os.WriteFile(filepath.Join(dir, "compose.yaml"), []byte("services: {api: {}}\n"), 0o600))

	_, err = worktree.Add("compose.yaml")
	require.NoError(t, err)

	second, err := worktree.Commit("api", &goGit.CommitOptions{
		Author: &object.Signature{Name: "t", Email: "t@example.com", When: time.Now()},
	})
	require.NoError(t, err)
	require.NotEqual(t, first, second)

	require.NoError(t, os.WriteFile(filepath.Join(dir, ".env"), []byte("SECRET=local\n"), 0o600))

	err = Checkout(t.Context(), dir, first.String(), CheckoutOptions{})
	require.ErrorIs(t, err, ErrDirty)

	err = Checkout(t.Context(), dir, first.String(), CheckoutOptions{Stash: true})
	require.NoError(t, err)

	got, err := os.ReadFile(filepath.Join(dir, ".env"))
	require.NoError(t, err)
	assert.Equal(t, "SECRET=local\n", string(got))

	compose, err := os.ReadFile(filepath.Join(dir, "compose.yaml"))
	require.NoError(t, err)
	assert.Equal(t, "services: {}\n", string(compose))
}

func TestRestoreHead(t *testing.T) {
	t.Parallel()

	dir, first, second := initTwoCommitRepo(t)
	require.NoError(t, Checkout(t.Context(), dir, first, CheckoutOptions{}))
	require.NoError(t, RestoreHead(dir, Prior{Head: second}))

	repo, err := goGit.PlainOpen(dir)
	require.NoError(t, err)
	head, err := repo.Head()
	require.NoError(t, err)
	assert.Equal(t, second, head.Hash().String())
	require.Error(t, RestoreHead(dir, Prior{Head: ""}))
}

func TestRestoreHeadKeepsLocalFiles(t *testing.T) {
	t.Parallel()

	dir, first, _ := initTwoCommitRepo(t)
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".env"), []byte("SECRET=local\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "compose.yaml"), []byte("services: {local: {}}\n"), 0o600))

	require.NoError(t, RestoreHead(dir, Prior{Head: first}))

	repo, err := goGit.PlainOpen(dir)
	require.NoError(t, err)
	head, err := repo.Head()
	require.NoError(t, err)
	assert.Equal(t, first, head.Hash().String())

	got, err := os.ReadFile(filepath.Join(dir, ".env"))
	require.NoError(t, err)
	assert.Equal(t, "SECRET=local\n", string(got))

	composeFile, err := os.ReadFile(filepath.Join(dir, "compose.yaml"))
	require.NoError(t, err)
	assert.Equal(t, "services: {local: {}}\n", string(composeFile))
}

func TestCheckoutCleanWorktree(t *testing.T) {
	t.Parallel()

	dir, first, second := initTwoCommitRepo(t)
	require.NoError(t, Checkout(t.Context(), dir, first, CheckoutOptions{}))

	got, err := os.ReadFile(filepath.Join(dir, "compose.yaml"))
	require.NoError(t, err)
	assert.Equal(t, "services: {}\n", string(got))
	require.NoError(t, Checkout(t.Context(), dir, second, CheckoutOptions{}))
}

func TestLocalizeWorktreePath(t *testing.T) {
	t.Parallel()

	_, ok := localizeWorktreePath("")
	assert.False(t, ok)
	_, ok = localizeWorktreePath("/etc/passwd")
	assert.False(t, ok)
	_, ok = localizeWorktreePath("../outside")
	assert.False(t, ok)
	_, ok = localizeWorktreePath("ok/../../../etc")
	assert.False(t, ok)

	got, ok := localizeWorktreePath(".env")
	assert.True(t, ok)
	assert.Equal(t, ".env", got)

	got, ok = localizeWorktreePath("nested/file.env")
	assert.True(t, ok)
	assert.Equal(t, filepath.Join("nested", "file.env"), got)
}

func TestCheckoutErrors(t *testing.T) {
	t.Parallel()

	t.Run("not a repo", func(t *testing.T) {
		t.Parallel()

		err := Checkout(t.Context(), t.TempDir(), "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", CheckoutOptions{})
		require.Error(t, err)
		assert.ErrorContains(t, err, "open git project:")
	})

	t.Run("unknown commit", func(t *testing.T) {
		t.Parallel()

		dir, _, _ := initTwoCommitRepo(t)
		err := Checkout(t.Context(), dir, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", CheckoutOptions{})
		require.Error(t, err)
		assert.ErrorContains(t, err, "resolve")
	})
}

func TestCheckoutFetchFailUsesLocalCommit(t *testing.T) {
	t.Parallel()

	dir, first, _ := initTwoCommitRepo(t)
	addOrigin(t, dir, unreachableOrigin)

	require.NoError(t, Checkout(t.Context(), dir, first, CheckoutOptions{}))

	got, err := os.ReadFile(filepath.Join(dir, "compose.yaml"))
	require.NoError(t, err)
	assert.Equal(t, "services: {}\n", string(got))
}

// TestCheckoutCanceledFetchDoesNotMutate verifies that a canceled fetch leaves the project at its original commit.
func TestCheckoutCanceledFetchDoesNotMutate(t *testing.T) {
	t.Parallel()

	dir, first, second := initTwoCommitRepo(t)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cancel()
		<-r.Context().Done()
	}))
	defer server.Close()

	addOrigin(t, dir, server.URL+"/repo.git")

	err := Checkout(ctx, dir, first, CheckoutOptions{})
	require.ErrorIs(t, err, context.Canceled)

	repo, err := goGit.PlainOpen(dir)
	require.NoError(t, err)
	head, err := repo.Head()
	require.NoError(t, err)
	assert.Equal(t, second, head.Hash().String())

	got, err := os.ReadFile(filepath.Join(dir, "compose.yaml"))
	require.NoError(t, err)
	assert.Equal(t, "services: {api: {}}\n", string(got))
}

// TestCheckoutCanceledDuringPackKeepsTheContextError verifies that a checkout
// canceled while the remote sends its objects returns the context's error,
// which go-git hides there.
func TestCheckoutCanceledDuringPackKeepsTheContextError(t *testing.T) {
	t.Parallel()

	dir, first, _ := initTwoCommitRepo(t)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	// The fetch requests a pack because the project lacks the remote's commit.
	refs := packp.NewAdvRefs()
	refs.Prefix = [][]byte{[]byte("# service=git-upload-pack"), pktline.Flush}
	refs.References["refs/heads/main"] = plumbing.NewHash(strings.Repeat("a", 40))

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			w.Header().Set("Content-Type", "application/x-git-upload-pack-advertisement")
			assert.NoError(t, refs.Encode(w))

			return
		}

		// The server notices the closed connection after it reads the body.
		_, _ = io.Copy(io.Discard, r.Body)

		cancel()
		<-r.Context().Done()
	}))
	defer server.Close()

	addOrigin(t, dir, server.URL+"/repo.git")

	err := Checkout(ctx, dir, first, CheckoutOptions{})
	require.ErrorIs(t, err, context.Canceled)
	assert.ErrorContains(t, err, "fetch project: remote operation failed")
}

// TestCheckoutFetchErrorDoesNotExposeRemoteCredentials verifies that project fetch errors redact remote credentials.
func TestCheckoutFetchErrorDoesNotExposeRemoteCredentials(t *testing.T) {
	t.Parallel()

	const remote = "https://audit-user:fetch-password@%zz/repo.git?token=fetch-query-secret"

	dir, _, _ := initTwoCommitRepo(t)
	addOrigin(t, dir, remote)

	err := Checkout(
		t.Context(),
		dir,
		"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		CheckoutOptions{},
	)
	require.Error(t, err)
	require.ErrorContains(t, err, "fetch project: remote operation failed")
	assert.NotContains(t, err.Error(), remote)
	assert.NotContains(t, err.Error(), "audit-user")
	assert.NotContains(t, err.Error(), "fetch-password")
	assert.NotContains(t, err.Error(), "fetch-query-secret")
}

// TestOriginFetchOptionsErrorDoesNotExposeRemoteCredentials verifies that project authentication errors redact remote credentials.
func TestOriginFetchOptionsErrorDoesNotExposeRemoteCredentials(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		remote  string
		secrets []string
	}{
		{
			name:    "HTTPS",
			remote:  "https://audit-user:fetch-password@git.example.com/org/app.git?token=fetch-query-secret",
			secrets: []string{"audit-user", "fetch-password", "fetch-query-secret"},
		},
		{
			name:    "SCP",
			remote:  "audit-user:scp-password@git.example.com:org/app.git?token=scp-query-secret",
			secrets: []string{"audit-user", "scp-password", "scp-query-secret"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			sentinel := errors.New("auth unavailable")
			_, err := originFetchOptions(tt.remote, CheckoutOptions{
				AuthFor: func(string) (transport.AuthMethod, error) {
					return nil, errors.Join(sentinel, errors.New(tt.remote))
				},
			})
			require.ErrorIs(t, err, sentinel)
			assert.Equal(t, "project auth: remote operation failed", err.Error())
			assert.NotContains(t, err.Error(), tt.remote)

			for _, secret := range tt.secrets {
				assert.NotContains(t, err.Error(), secret)
			}
		})
	}
}

func TestCheckoutAuthForUsesOriginURL(t *testing.T) {
	t.Parallel()

	dir, first, _ := initTwoCommitRepo(t)

	const origin = "https://127.0.0.1:1/org/app.git"

	addOrigin(t, dir, origin)

	var seen string

	err := Checkout(t.Context(), dir, first, CheckoutOptions{
		AuthFor: func(repoURL string) (transport.AuthMethod, error) {
			seen = repoURL

			//nolint:nilnil // A nil AuthMethod is go-git's anonymous access.
			return nil, nil
		},
	})
	require.NoError(t, err)
	assert.Equal(t, origin, seen)
}

// TestCheckoutReadsWorktreeAfterFetch verifies that an edit to a tracked file
// made while origin is fetched counts as a local change.
//
// AuthFor runs as the fetch starts, so it stands in for a user editing the
// worktree then. Without Stash the checkout must fail as dirty and leave the
// edit and HEAD alone. With Stash the edit must be written back after the
// checkout.
func TestCheckoutReadsWorktreeAfterFetch(t *testing.T) {
	t.Parallel()

	const edited = "services: {local: {}}\n"

	tests := []struct {
		name       string
		wantErr    error
		stash      bool
		checkedOut bool
	}{
		{
			name:       "without stash fails as dirty",
			wantErr:    ErrDirty,
			stash:      false,
			checkedOut: false,
		},
		{
			name:       "with stash keeps the edit",
			wantErr:    nil,
			stash:      true,
			checkedOut: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			dir, first, second := initTwoCommitRepo(t)
			addOrigin(t, dir, unreachableOrigin)

			err := Checkout(t.Context(), dir, first, CheckoutOptions{
				Stash: tt.stash,
				AuthFor: func(string) (transport.AuthMethod, error) {
					return nil, os.WriteFile(filepath.Join(dir, "compose.yaml"), []byte(edited), 0o600)
				},
			})
			require.ErrorIs(t, err, tt.wantErr)

			got, err := os.ReadFile(filepath.Join(dir, "compose.yaml"))
			require.NoError(t, err)
			assert.Equal(t, edited, string(got))

			repo, err := goGit.PlainOpen(dir)
			require.NoError(t, err)

			head, err := repo.Head()
			require.NoError(t, err)

			wantHead := second
			if tt.checkedOut {
				wantHead = first
			}

			assert.Equal(t, wantHead, head.Hash().String())
		})
	}
}

func TestCheckoutAuthErrorWithoutLocalCommit(t *testing.T) {
	t.Parallel()

	dir, _, _ := initTwoCommitRepo(t)
	addOrigin(t, dir, unreachableOrigin)

	err := Checkout(t.Context(), dir, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", CheckoutOptions{
		AuthFor: func(string) (transport.AuthMethod, error) {
			return nil, os.ErrPermission
		},
	})
	require.Error(t, err)
	assert.ErrorContains(t, err, "project auth:")
}

// TestOriginFetchOptions verifies that the fetch options carry the remote
// settings and the credentials AuthFor returns for the origin URL. Without an
// origin or an AuthFor, the fetch is anonymous.
func TestOriginFetchOptions(t *testing.T) {
	t.Parallel()

	basic := &gitHTTP.BasicAuth{Username: "git", Password: "tok"}
	opts := CheckoutOptions{
		AuthFor: func(string) (transport.AuthMethod, error) {
			return basic, nil
		},
		CABundle:        []byte("bundle"),
		InsecureSkipTLS: true,
	}

	got, err := originFetchOptions("https://github.com/org/app.git", opts)
	require.NoError(t, err)
	assert.Equal(t, "origin", got.RemoteName)
	assert.Equal(t, basic, got.Auth)
	assert.Equal(t, []byte("bundle"), got.CABundle)
	assert.True(t, got.InsecureSkipTLS)

	got, err = originFetchOptions("", opts)
	require.NoError(t, err)
	assert.Nil(t, got.Auth)

	got, err = originFetchOptions("https://github.com/org/app.git", CheckoutOptions{})
	require.NoError(t, err)
	assert.Nil(t, got.Auth)
}

func TestCheckoutShortSHA(t *testing.T) {
	t.Parallel()

	dir, first, _ := initTwoCommitRepo(t)
	require.GreaterOrEqual(t, len(first), 12)
	require.NoError(t, Checkout(t.Context(), dir, first[:12], CheckoutOptions{}))

	got, err := os.ReadFile(filepath.Join(dir, "compose.yaml"))
	require.NoError(t, err)
	assert.Equal(t, "services: {}\n", string(got))
}

// initTwoCommitRepo creates a repo with two commits of compose.yaml.
//
// Parameters:
//   - t: Test handle.
//
// Returns:
//   - string: Repository directory.
//   - string: First commit SHA.
//   - string: Second commit SHA.
func initTwoCommitRepo(t *testing.T) (string, string, string) {
	t.Helper()

	dir := t.TempDir()
	repo, err := goGit.PlainInit(dir, false)
	require.NoError(t, err)

	worktree, err := repo.Worktree()
	require.NoError(t, err)

	require.NoError(t, os.WriteFile(filepath.Join(dir, "compose.yaml"), []byte("services: {}\n"), 0o600))

	_, err = worktree.Add("compose.yaml")
	require.NoError(t, err)

	first, err := worktree.Commit("init", &goGit.CommitOptions{
		Author: &object.Signature{Name: "t", Email: "t@example.com", When: time.Now()},
	})
	require.NoError(t, err)

	require.NoError(t, os.WriteFile(filepath.Join(dir, "compose.yaml"), []byte("services: {api: {}}\n"), 0o600))

	_, err = worktree.Add("compose.yaml")
	require.NoError(t, err)

	second, err := worktree.Commit("api", &goGit.CommitOptions{
		Author: &object.Signature{Name: "t", Email: "t@example.com", When: time.Now()},
	})
	require.NoError(t, err)

	return dir, first.String(), second.String()
}

// addOrigin adds the URL as the origin remote of the repository in dir.
func addOrigin(t *testing.T, dir, url string) {
	t.Helper()

	repo, err := goGit.PlainOpen(dir)
	require.NoError(t, err)

	_, err = repo.CreateRemote(&config.RemoteConfig{Name: "origin", URLs: []string{url}})
	require.NoError(t, err)
}

// TestCheckoutRecordsPriorHead verifies that Checkout reports the HEAD from
// before the checkout through CheckoutOptions.Prior, which a caller uses to
// put the worktree back when it does not apply the commit.
func TestCheckoutRecordsPriorHead(t *testing.T) {
	t.Parallel()

	dir, first, second := initTwoCommitRepo(t)

	var prior Prior

	require.NoError(t, Checkout(t.Context(), dir, first, CheckoutOptions{Prior: &prior}))
	assert.Equal(t, second, prior.Head)
}

// TestCheckoutRecordsHeadAfterFetch verifies that Checkout records the HEAD
// the worktree has when the fetch ends, not the one it had when the checkout
// began.
//
// AuthFor runs as the fetch starts, so it stands in for a user who checks
// out another commit then. Prior must name that commit, because a caller's
// undo returns to it.
func TestCheckoutRecordsHeadAfterFetch(t *testing.T) {
	t.Parallel()

	dir, first, second := initTwoCommitRepo(t)
	addOrigin(t, dir, unreachableOrigin)

	repo, err := goGit.PlainOpen(dir)
	require.NoError(t, err)

	worktree, err := repo.Worktree()
	require.NoError(t, err)

	var prior Prior

	err = Checkout(t.Context(), dir, second, CheckoutOptions{
		Prior: &prior,
		AuthFor: func(string) (transport.AuthMethod, error) {
			return nil, worktree.Checkout(&goGit.CheckoutOptions{Hash: plumbing.NewHash(first)})
		},
	})
	require.NoError(t, err)
	assert.Equal(t, first, prior.Head)
}

// TestCheckoutFailureRollsBack verifies that a checkout that fails part way
// puts HEAD and the tracked files back and keeps the local ones.
//
// The target commit adds a file under a directory the worktree has made
// read-only, so go-git cannot write it. The test is skipped for root and on
// Windows because the directory mode stops neither.
func TestCheckoutFailureRollsBack(t *testing.T) {
	t.Parallel()

	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("directory permissions do not block writes here")
	}

	dir, _, second := initTwoCommitRepo(t)

	repo, err := goGit.PlainOpen(dir)
	require.NoError(t, err)
	worktree, err := repo.Worktree()
	require.NoError(t, err)

	// The third commit changes a tracked file as well as adding one, so the
	// test also shows that the rollback restores file contents.
	require.NoError(t, os.WriteFile(filepath.Join(dir, "compose.yaml"), []byte("services: {web: {}}\n"), 0o600))
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "config"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config", "app.yaml"), []byte("app: {}\n"), 0o600))

	_, err = worktree.Add("compose.yaml")
	require.NoError(t, err)
	_, err = worktree.Add("config/app.yaml")
	require.NoError(t, err)

	third, err := worktree.Commit("config", &goGit.CommitOptions{
		Author: &object.Signature{Name: "t", Email: "t@example.com", When: time.Now()},
	})
	require.NoError(t, err)

	// Go back to the second commit and leave an empty read-only config
	// directory that the third commit cannot write into. Git does not track
	// empty directories, so the worktree stays clean apart from the local .env
	// file.
	require.NoError(t, RestoreHead(dir, Prior{Head: second}))
	require.NoError(t, os.RemoveAll(filepath.Join(dir, "config")))
	require.NoError(t, os.Mkdir(filepath.Join(dir, "config"), 0o500))
	t.Cleanup(func() { _ = os.Chmod(filepath.Join(dir, "config"), 0o700) })
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".env"), []byte("SECRET=local\n"), 0o600))

	err = Checkout(t.Context(), dir, third.String(), CheckoutOptions{Stash: true})
	require.Error(t, err)

	head, err := repo.Head()
	require.NoError(t, err)
	assert.Equal(t, second, head.Hash().String())

	compose, err := os.ReadFile(filepath.Join(dir, "compose.yaml"))
	require.NoError(t, err)
	assert.Equal(t, "services: {api: {}}\n", string(compose))

	got, err := os.ReadFile(filepath.Join(dir, ".env"))
	require.NoError(t, err)
	assert.Equal(t, "SECRET=local\n", string(got))
}

// commitTree replaces every tracked file with files and commits the result.
//
// It stages the files even when the .gitignore of the commit lists them.
func commitTree(t *testing.T, dir string, files map[string]string) string {
	t.Helper()

	repo, err := goGit.PlainOpen(dir)
	require.NoError(t, err)

	worktree, err := repo.Worktree()
	require.NoError(t, err)

	idx, err := repo.Storer.Index()
	require.NoError(t, err)

	for _, entry := range idx.Entries {
		_, err = worktree.Remove(entry.Name)
		require.NoError(t, err)

		// An empty directory would keep the case of its name.
		_ = os.Remove(filepath.Dir(filepath.Join(dir, filepath.FromSlash(entry.Name))))
	}

	for name, content := range files {
		writeFile(t, dir, name, content)
		require.NoError(t, worktree.AddWithOptions(&goGit.AddOptions{Path: name, SkipStatus: true}))
	}

	hash, err := worktree.Commit("commit", &goGit.CommitOptions{
		Author: &object.Signature{Name: "t", Email: "t@example.com", When: time.Now()},
	})
	require.NoError(t, err)

	return hash.String()
}

// commitSubmodule commits files like commitTree, together with a submodule at
// the path sub that isn't initialized.
func commitSubmodule(t *testing.T, dir string, files map[string]string) string {
	t.Helper()

	files = maps.Clone(files)
	files[".gitmodules"] = "[submodule \"sub\"]\n\tpath = sub\n\turl = " + unreachableOrigin + "\n"
	base := commitTree(t, dir, files)

	repo, err := goGit.PlainOpen(dir)
	require.NoError(t, err)

	idx, err := repo.Storer.Index()
	require.NoError(t, err)

	entry := idx.Add("sub")
	entry.Mode = filemode.Submodule
	entry.Hash = plumbing.NewHash(base)

	require.NoError(t, repo.Storer.SetIndex(idx))

	worktree, err := repo.Worktree()
	require.NoError(t, err)

	hash, err := worktree.Commit("submodule", &goGit.CommitOptions{
		Author: &object.Signature{Name: "t", Email: "t@example.com", When: time.Now()},
	})
	require.NoError(t, err)

	return hash.String()
}

// writeFile writes a file below dir with owner-only permissions.
func writeFile(t *testing.T, dir, name, content string) {
	t.Helper()

	path := filepath.Join(dir, filepath.FromSlash(name))
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
}

// readTree returns the content of every file below dir outside .git by its
// slash-separated path.
func readTree(t *testing.T, dir string) map[string]string {
	t.Helper()

	files := map[string]string{}

	require.NoError(t, filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}

		if entry.IsDir() {
			if entry.Name() == ".git" {
				return filepath.SkipDir
			}

			return nil
		}

		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}

		content, err := os.ReadFile(path)
		files[filepath.ToSlash(rel)] = string(content)

		return err
	}))

	return files
}

// headOf returns the commit that HEAD of the repository in dir names.
func headOf(t *testing.T, dir string) string {
	t.Helper()

	repo, err := goGit.PlainOpen(dir)
	require.NoError(t, err)

	head, err := repo.Head()
	require.NoError(t, err)

	return head.Hash().String()
}

// initIgnoringRepo creates a repository with two commits that ignore .env and
// data/. It checks out the first commit and adds ignored files.
//
// The second commit removes two files of the first one. One of them shares the
// data directory with an ignored file.
//
// Returns:
//   - string: Repository directory.
//   - string: SHA of the first commit, which HEAD names.
//   - string: SHA of the second commit.
func initIgnoringRepo(t *testing.T) (string, string, string) {
	t.Helper()

	dir := t.TempDir()

	_, err := goGit.PlainInit(dir, false)
	require.NoError(t, err)

	first := commitTree(t, dir, map[string]string{
		".gitignore":    ".env\ndata/\n",
		"compose.yaml":  "first",
		"old/app.yaml":  "first",
		"data/seed.sql": "first",
	})
	second := commitTree(t, dir, map[string]string{
		".gitignore":   ".env\ndata/\n",
		"compose.yaml": "second",
		"new/app.yaml": "second",
	})

	require.NoError(t, RestoreHead(dir, Prior{Head: first}))

	writeFile(t, dir, ".env", "local")
	writeFile(t, dir, "data/db/rows", "local")

	return dir, first, second
}

// TestCheckoutKeepsIgnoredFiles verifies that a checkout moves the tracked
// files to the commit and leaves ignored files alone. RestoreHead must do the
// same on the way back.
func TestCheckoutKeepsIgnoredFiles(t *testing.T) {
	t.Parallel()

	for _, stash := range []bool{false, true} {
		t.Run(fmt.Sprintf("stash %t", stash), func(t *testing.T) {
			t.Parallel()

			dir, first, second := initIgnoringRepo(t)
			before := readTree(t, dir)

			require.NoError(t, Checkout(t.Context(), dir, second, CheckoutOptions{Stash: stash}))
			assert.Equal(t, second, headOf(t, dir))
			assert.Equal(t, map[string]string{
				".env":         "local",
				".gitignore":   ".env\ndata/\n",
				"compose.yaml": "second",
				"data/db/rows": "local",
				"new/app.yaml": "second",
			}, readTree(t, dir))
			assert.NoDirExists(t, filepath.Join(dir, "old"))

			require.NoError(t, RestoreHead(dir, Prior{Head: first}))
			assert.Equal(t, first, headOf(t, dir))
			assert.Equal(t, before, readTree(t, dir))

			// A checkout without stash fails on a dirty worktree.
			require.NoError(t, Checkout(t.Context(), dir, second, CheckoutOptions{}))
		})
	}
}

// TestCheckoutIgnoredFileInCommit verifies that an ignored file counts as a
// local change when the commit contains a file with the same path.
func TestCheckoutIgnoredFileInCommit(t *testing.T) {
	t.Parallel()

	setup := func(t *testing.T) (string, string, string) {
		t.Helper()

		dir, first, _ := initIgnoringRepo(t)

		tracking := commitTree(t, dir, map[string]string{
			".gitignore":   ".env\ndata/\n",
			".env":         "tracked",
			"compose.yaml": "third",
		})

		require.NoError(t, RestoreHead(dir, Prior{Head: first}))
		writeFile(t, dir, ".env", "local")

		return dir, first, tracking
	}

	t.Run("without stash fails and names the file", func(t *testing.T) {
		t.Parallel()

		dir, first, tracking := setup(t)
		before := readTree(t, dir)

		err := Checkout(t.Context(), dir, tracking, CheckoutOptions{})
		require.ErrorIs(t, err, ErrDirty)
		require.ErrorContains(t, err, ".env")
		assert.Equal(t, first, headOf(t, dir))
		assert.Equal(t, before, readTree(t, dir))
	})

	t.Run("with stash keeps the local file", func(t *testing.T) {
		t.Parallel()

		dir, first, tracking := setup(t)
		before := readTree(t, dir)

		var prior Prior

		require.NoError(t, Checkout(t.Context(), dir, tracking, CheckoutOptions{Stash: true, Prior: &prior}))

		files := readTree(t, dir)
		assert.Equal(t, "third", files["compose.yaml"])
		assert.Equal(t, "local", files[".env"])
		assert.Equal(t, "local", files["data/db/rows"])

		require.NoError(t, RestoreHead(dir, prior))
		assert.Equal(t, first, headOf(t, dir))
		assert.Equal(t, before, readTree(t, dir))
	})
}

// TestRestoreHeadKeepsFileIgnoredByNewCommit verifies that RestoreHead keeps
// local changes to a file that the new commit untracks and ignores. At that
// commit, the worktree status doesn't list the file.
func TestRestoreHeadKeepsFileIgnoredByNewCommit(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	_, err := goGit.PlainInit(dir, false)
	require.NoError(t, err)

	first := commitTree(t, dir, map[string]string{"compose.yaml": "first", ".env": "tracked"})
	second := commitTree(t, dir, map[string]string{"compose.yaml": "second", ".gitignore": ".env\n"})

	require.NoError(t, RestoreHead(dir, Prior{Head: first}))
	writeFile(t, dir, ".env", "local")

	var prior Prior

	require.NoError(t, Checkout(t.Context(), dir, second, CheckoutOptions{Stash: true, Prior: &prior}))
	assert.Equal(t, "local", readTree(t, dir)[".env"])

	require.NoError(t, RestoreHead(dir, prior))
	assert.Equal(t, map[string]string{"compose.yaml": "first", ".env": "local"}, readTree(t, dir))
}

// TestRestoreHeadKeepsFilesEqualToNewCommit verifies that RestoreHead keeps
// local files with the same content as in the new commit. At that commit, the
// worktree status doesn't list them.
func TestRestoreHeadKeepsFilesEqualToNewCommit(t *testing.T) {
	t.Parallel()

	dir, first, _ := initIgnoringRepo(t)
	second := commitTree(t, dir, map[string]string{
		".gitignore":   ".env\ndata/\n",
		".env":         "local",
		"compose.yaml": "edited",
		"notes.txt":    "local",
	})

	require.NoError(t, RestoreHead(dir, Prior{Head: first}))

	writeFile(t, dir, ".env", "local")
	writeFile(t, dir, "compose.yaml", "edited")
	writeFile(t, dir, "notes.txt", "local")

	before := readTree(t, dir)

	var prior Prior

	require.NoError(t, Checkout(t.Context(), dir, second, CheckoutOptions{Stash: true, Prior: &prior}))
	require.NoError(t, RestoreHead(dir, prior))
	assert.Equal(t, first, headOf(t, dir))
	assert.Equal(t, before, readTree(t, dir))
}

// TestCheckoutStashLeavesLocalFilesUntouched verifies that a checkout and the
// way back don't rewrite local files. A file that go-git or Watchtower writes
// again loses its owner and permissions. A container that mounts it keeps the old
// one.
func TestCheckoutStashLeavesLocalFilesUntouched(t *testing.T) {
	t.Parallel()

	dir, first, second := initIgnoringRepo(t)
	writeFile(t, dir, "compose.yaml", "edited")
	writeFile(t, dir, "notes.txt", "local")
	require.NoError(t, os.Chmod(filepath.Join(dir, "notes.txt"), 0o400))

	names := []string{".env", "compose.yaml", "data/db/rows", "notes.txt"}
	before := make([]fs.FileInfo, len(names))

	for i, name := range names {
		info, err := os.Lstat(filepath.Join(dir, name))
		require.NoError(t, err)

		before[i] = info
	}

	check := func() {
		for i, name := range names {
			after, err := os.Lstat(filepath.Join(dir, name))
			require.NoError(t, err)
			assert.True(t, os.SameFile(before[i], after), name)
			assert.Equal(t, before[i].Mode(), after.Mode(), name)
			assert.Equal(t, before[i].ModTime(), after.ModTime(), name)
		}
	}

	var prior Prior

	require.NoError(t, Checkout(t.Context(), dir, second, CheckoutOptions{Stash: true, Prior: &prior}))
	assert.Equal(t, second, headOf(t, dir))
	check()

	require.NoError(t, RestoreHead(dir, prior))
	assert.Equal(t, first, headOf(t, dir))
	check()
}

// TestCheckoutReplacesTrackedFileWithDirectory verifies that a clean project
// takes a commit that turns a file or a symlink into a directory.
//
// The symlink leads to a directory with a file of the same name as the one in
// the commit, which must not count as a local file.
func TestCheckoutReplacesTrackedFileWithDirectory(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		replace func(t *testing.T, path string)
	}{
		{
			name: "file",
			replace: func(t *testing.T, path string) {
				t.Helper()
				require.NoError(t, os.WriteFile(path, []byte("file"), 0o600))
			},
		},
		{
			name: "symlink",
			replace: func(t *testing.T, path string) {
				t.Helper()

				if runtime.GOOS == "windows" {
					t.Skip("creating a symlink needs extra rights on Windows")
				}

				require.NoError(t, os.Symlink("shared", path))
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()

			repo, err := goGit.PlainInit(dir, false)
			require.NoError(t, err)

			shared := map[string]string{"shared/app.yaml": "shared"}
			commitTree(t, dir, shared)

			worktree, err := repo.Worktree()
			require.NoError(t, err)

			tt.replace(t, filepath.Join(dir, "config"))

			_, err = worktree.Add("config")
			require.NoError(t, err)

			_, err = worktree.Commit("replace", &goGit.CommitOptions{
				Author: &object.Signature{Name: "t", Email: "t@example.com", When: time.Now()},
			})
			require.NoError(t, err)

			first := headOf(t, dir)
			want := map[string]string{"shared/app.yaml": "shared", "config/app.yaml": "second"}
			second := commitTree(t, dir, want)

			require.NoError(t, RestoreHead(dir, Prior{Head: first}))
			require.NoError(t, Checkout(t.Context(), dir, second, CheckoutOptions{}))
			assert.Equal(t, want, readTree(t, dir))

			info, err := os.Lstat(filepath.Join(dir, "config"))
			require.NoError(t, err)
			assert.True(t, info.IsDir())
		})
	}
}

// TestCheckoutKeepsSymlinkInPlaceOfDirectory verifies that a local symlink
// that replaces a tracked directory stays, and that the checkout doesn't write
// to its target.
func TestCheckoutKeepsSymlinkInPlaceOfDirectory(t *testing.T) {
	t.Parallel()

	if runtime.GOOS == "windows" {
		t.Skip("creating a symlink needs extra rights on Windows")
	}

	dir := t.TempDir()

	_, err := goGit.PlainInit(dir, false)
	require.NoError(t, err)

	first := commitTree(t, dir, map[string]string{"compose.yaml": "first", "data/seed.sql": "first"})
	second := commitTree(t, dir, map[string]string{
		"compose.yaml":  "second",
		"data/seed.sql": "second",
		"data/more.sql": "second",
	})

	require.NoError(t, RestoreHead(dir, Prior{Head: first}))

	storage := t.TempDir()
	writeFile(t, storage, "seed.sql", "storage")

	require.NoError(t, os.RemoveAll(filepath.Join(dir, "data")))
	require.NoError(t, os.Symlink(storage, filepath.Join(dir, "data")))

	require.ErrorIs(t, Checkout(t.Context(), dir, second, CheckoutOptions{}), ErrDirty)
	require.NoError(t, Checkout(t.Context(), dir, second, CheckoutOptions{Stash: true}))

	target, err := os.Readlink(filepath.Join(dir, "data"))
	require.NoError(t, err)
	assert.Equal(t, storage, target)
	assert.Equal(t, map[string]string{"seed.sql": "storage"}, readTree(t, storage))

	compose, err := os.ReadFile(filepath.Join(dir, "compose.yaml"))
	require.NoError(t, err)
	assert.Equal(t, "second", string(compose))
}

// TestCheckoutKeepsIgnoredSymlinkInPlaceOfDirectory verifies that a rollback
// and RestoreHead keep an ignored symlink that replaces a tracked directory.
// The worktree status lists the files of the directory as deleted and omits the
// symlink.
func TestCheckoutKeepsIgnoredSymlinkInPlaceOfDirectory(t *testing.T) {
	t.Parallel()

	if runtime.GOOS == "windows" {
		t.Skip("creating a symlink needs extra rights on Windows")
	}

	dir := t.TempDir()

	_, err := goGit.PlainInit(dir, false)
	require.NoError(t, err)

	second := commitTree(t, dir, map[string]string{".gitignore": "data\n", "compose.yaml": "second"})
	first := commitTree(t, dir, map[string]string{
		".gitignore":    "data\n",
		"compose.yaml":  "first",
		"data/seed.sql": "first",
	})

	storage := t.TempDir()
	writeFile(t, storage, "seed.sql", "storage")

	require.NoError(t, os.RemoveAll(filepath.Join(dir, "data")))
	require.NoError(t, os.Symlink(storage, filepath.Join(dir, "data")))

	check := func(head, version string) {
		assert.Equal(t, head, headOf(t, dir))

		target, err := os.Readlink(filepath.Join(dir, "data"))
		require.NoError(t, err)
		assert.Equal(t, storage, target)
		assert.Equal(t, map[string]string{"seed.sql": "storage"}, readTree(t, storage))

		compose, err := os.ReadFile(filepath.Join(dir, "compose.yaml"))
		require.NoError(t, err)
		assert.Equal(t, version, string(compose))
	}

	checkout, err := openCheckout(t.Context(), dir, CheckoutOptions{Stash: true})
	require.NoError(t, err)

	hash := plumbing.NewHash(second)
	require.NoError(t, checkout.captureLocal(hash))
	require.NoError(t, checkout.switchTo(t.Context(), hash))
	check(second, "second")

	require.ErrorIs(t, checkout.abort(assert.AnError), assert.AnError)
	check(first, "first")

	var prior Prior

	require.NoError(t, Checkout(t.Context(), dir, second, CheckoutOptions{Stash: true, Prior: &prior}))
	check(second, "second")

	require.NoError(t, RestoreHead(dir, prior))
	check(first, "first")
}

// TestRestoreHeadKeepsSubmoduleFiles verifies that dropping a submodule
// removes its index entry and leaves its directory in place, as Git does. A
// commit that adds the submodule again must leave the directory alone too.
func TestRestoreHeadKeepsSubmoduleFiles(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	repo, err := goGit.PlainInit(dir, false)
	require.NoError(t, err)

	replaced := commitTree(t, dir, map[string]string{"compose.yaml": "replaced", "sub/rows": "commit"})
	without := commitTree(t, dir, map[string]string{"compose.yaml": "without"})
	with := commitSubmodule(t, dir, map[string]string{"compose.yaml": "with"})

	writeFile(t, dir, "sub/rows", "local")

	require.NoError(t, RestoreHead(dir, Prior{Head: without}))
	assert.Equal(t, map[string]string{"compose.yaml": "without", "sub/rows": "local"}, readTree(t, dir))

	idx, err := repo.Storer.Index()
	require.NoError(t, err)
	require.Len(t, idx.Entries, 1)
	assert.Equal(t, "compose.yaml", idx.Entries[0].Name)

	require.NoError(t, RestoreHead(dir, Prior{Head: with}))
	assert.Equal(t, "local", readTree(t, dir)["sub/rows"])

	// A commit that replaces the submodule with files must fail even with stash.
	// Keeping the files in the submodule would hide the new ones.
	before := readTree(t, dir)
	err = Checkout(t.Context(), dir, replaced, CheckoutOptions{Stash: true})
	require.ErrorIs(t, err, ErrDirty)
	require.ErrorContains(t, err, "submodule sub")
	assert.Equal(t, with, headOf(t, dir))
	assert.Equal(t, before, readTree(t, dir))
}

// TestCheckoutReplacesSubmoduleWithFile verifies that a file can replace a
// submodule without files and that the way back restores its directory.
func TestCheckoutReplacesSubmoduleWithFile(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	_, err := goGit.PlainInit(dir, false)
	require.NoError(t, err)

	after := map[string]string{"compose.yaml": "second", "sub": "second"}
	second := commitTree(t, dir, after)
	first := commitSubmodule(t, dir, map[string]string{"compose.yaml": "first"})
	require.NoError(t, os.Mkdir(filepath.Join(dir, "sub"), 0o700))

	before := readTree(t, dir)

	var prior Prior

	require.NoError(t, Checkout(t.Context(), dir, second, CheckoutOptions{Prior: &prior}))
	assert.Equal(t, after, readTree(t, dir))

	require.NoError(t, RestoreHead(dir, prior))
	assert.Equal(t, first, headOf(t, dir))
	assert.Equal(t, before, readTree(t, dir))
	assert.DirExists(t, filepath.Join(dir, "sub"))
}

// TestCheckoutKeepsFileAtSubmodulePath verifies that an ignored file at the
// path of a submodule stays a local file. Commits that keep the submodule leave
// it alone. One that replaces the submodule would overwrite it.
func TestCheckoutKeepsFileAtSubmodulePath(t *testing.T) {
	t.Parallel()

	for _, replacement := range []string{"sub", "sub/app.yaml"} {
		t.Run(replacement, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()

			_, err := goGit.PlainInit(dir, false)
			require.NoError(t, err)

			tree := func(version string) map[string]string {
				return map[string]string{".gitignore": "sub\n", "compose.yaml": version}
			}

			files := tree("fourth")
			files[replacement] = "commit"

			fourth := commitTree(t, dir, files)
			third := commitSubmodule(t, dir, tree("third"))
			second := commitSubmodule(t, dir, tree("second"))
			commitTree(t, dir, tree("first"))
			writeFile(t, dir, "sub", "local")

			require.ErrorIs(t, Checkout(t.Context(), dir, second, CheckoutOptions{}), ErrDirty)
			require.NoError(t, Checkout(t.Context(), dir, second, CheckoutOptions{Stash: true}))
			require.NoError(t, Checkout(t.Context(), dir, third, CheckoutOptions{}))
			assert.Equal(t, "local", readTree(t, dir)["sub"])

			before := readTree(t, dir)
			err = Checkout(t.Context(), dir, fourth, CheckoutOptions{})
			require.ErrorIs(t, err, ErrDirty)
			require.ErrorContains(t, err, "overwrite sub")
			assert.Equal(t, third, headOf(t, dir))
			assert.Equal(t, before, readTree(t, dir))

			require.NoError(t, Checkout(t.Context(), dir, fourth, CheckoutOptions{Stash: true}))

			want := tree("fourth")
			want["sub"] = "local"
			assert.Equal(t, want, readTree(t, dir))
		})
	}
}

// TestCheckoutBlockedByIgnoredDirectory verifies that a commit with a file at
// the path of an ignored directory fails without changing the worktree.
func TestCheckoutBlockedByIgnoredDirectory(t *testing.T) {
	t.Parallel()

	for _, stash := range []bool{false, true} {
		t.Run(fmt.Sprintf("stash %t", stash), func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()

			_, err := goGit.PlainInit(dir, false)
			require.NoError(t, err)

			blocked := commitTree(t, dir, map[string]string{"compose.yaml": "blocked", "data": "file"})
			first := commitTree(t, dir, map[string]string{"compose.yaml": "first", ".gitignore": "data/\n"})

			writeFile(t, dir, "data/rows", "local")

			if stash {
				writeFile(t, dir, "compose.yaml", "edited")
			}

			before := readTree(t, dir)

			compose, err := os.Lstat(filepath.Join(dir, "compose.yaml"))
			require.NoError(t, err)

			err = Checkout(t.Context(), dir, blocked, CheckoutOptions{Stash: stash})
			require.ErrorIs(t, err, ErrDirty)
			require.ErrorContains(t, err, "data/rows")
			assert.Equal(t, first, headOf(t, dir))
			assert.Equal(t, before, readTree(t, dir))

			// A checkout that started and was undone would replace the file.
			after, err := os.Lstat(filepath.Join(dir, "compose.yaml"))
			require.NoError(t, err)
			assert.True(t, os.SameFile(compose, after))
			assert.Equal(t, compose.ModTime(), after.ModTime())
		})
	}
}

// TestCheckoutReplacesEmptyDirectories verifies that empty directories don't
// block a file in the commit. Git doesn't track them, so the worktree is clean.
func TestCheckoutReplacesEmptyDirectories(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		before map[string]string
		empty  string
	}{
		{
			name:   "untracked directory",
			before: map[string]string{"compose.yaml": "first"},
			empty:  "config",
		},
		{
			name:   "nested in untracked directory",
			before: map[string]string{"compose.yaml": "first"},
			empty:  "config/a/b",
		},
		{
			name:   "nested in tracked directory",
			before: map[string]string{"compose.yaml": "first", "config/app.yaml": "first"},
			empty:  "config/cache",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()

			_, err := goGit.PlainInit(dir, false)
			require.NoError(t, err)

			after := map[string]string{"compose.yaml": "second", "config": "second"}
			second := commitTree(t, dir, after)
			first := commitTree(t, dir, tt.before)

			require.NoError(t, os.MkdirAll(filepath.Join(dir, filepath.FromSlash(tt.empty)), 0o700))
			require.NoError(t, Checkout(t.Context(), dir, second, CheckoutOptions{}))
			assert.Equal(t, after, readTree(t, dir))

			require.NoError(t, RestoreHead(dir, Prior{Head: first}))
			assert.Equal(t, tt.before, readTree(t, dir))
		})
	}
}

// TestCheckoutRollbackKeepsBlockingDirectory verifies that a rollback restores
// the files it can when a local directory takes the path of a tracked file.
func TestCheckoutRollbackKeepsBlockingDirectory(t *testing.T) {
	t.Parallel()

	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("the test needs a directory that its user cannot write into")
	}

	dir := t.TempDir()

	_, err := goGit.PlainInit(dir, false)
	require.NoError(t, err)

	second := commitTree(t, dir, map[string]string{"compose.yaml": "second", "new/app.yaml": "second"})
	first := commitTree(t, dir, map[string]string{"compose.yaml": "first", "config": "first"})

	require.NoError(t, os.Remove(filepath.Join(dir, "config")))
	writeFile(t, dir, "config/local", "local")
	require.NoError(t, os.Mkdir(filepath.Join(dir, "config", "empty"), 0o700))

	// The checkout fails when it writes into this directory.
	require.NoError(t, os.Mkdir(filepath.Join(dir, "new"), 0o500))

	require.Error(t, Checkout(t.Context(), dir, second, CheckoutOptions{Stash: true}))
	assert.Equal(t, first, headOf(t, dir))
	assert.Equal(t, map[string]string{"compose.yaml": "first", "config/local": "local"}, readTree(t, dir))
	assert.DirExists(t, filepath.Join(dir, "config", "empty"))
}

// TestCheckoutLeavesBranchInPlace verifies that a checkout detaches HEAD and
// doesn't move the branch HEAD named before.
func TestCheckoutLeavesBranchInPlace(t *testing.T) {
	t.Parallel()

	dir, first, second := initTwoCommitRepo(t)

	repo, err := goGit.PlainOpen(dir)
	require.NoError(t, err)

	branch, err := repo.Head()
	require.NoError(t, err)
	require.True(t, branch.Name().IsBranch())

	require.NoError(t, Checkout(t.Context(), dir, first, CheckoutOptions{}))
	assert.Equal(t, first, headOf(t, dir))

	branch, err = repo.Reference(branch.Name(), true)
	require.NoError(t, err)
	assert.Equal(t, second, branch.Hash().String())
}

// foldsCase reports whether the file system of the test directories ignores the
// case of names.
func foldsCase(t *testing.T) bool {
	t.Helper()

	dir := t.TempDir()
	writeFile(t, dir, "probe", "")

	_, err := os.Lstat(filepath.Join(dir, "PROBE"))

	return err == nil
}

// TestCheckoutCaseOnlyRename verifies that a checkout follows a commit that
// changes the case of a name on a file system that ignores case. This is the
// default on macOS and Windows, where both names refer to one file.
func TestCheckoutCaseOnlyRename(t *testing.T) {
	t.Parallel()

	if !foldsCase(t) {
		t.Skip("the file system tells names apart by case")
	}

	tests := []struct {
		name   string
		before string
		after  string
	}{
		{name: "file to uppercase", before: "notes", after: "NOTES"},
		{name: "file to lowercase", before: "NOTES", after: "notes"},
		{name: "directory to uppercase", before: "conf/app", after: "CONF/app"},
		{name: "directory to lowercase", before: "CONF/app", after: "conf/app"},
		{name: "directory to file", before: "CONF/app", after: "conf"},
		{name: "file to directory", before: "CONF", after: "conf/app"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()

			_, err := goGit.PlainInit(dir, false)
			require.NoError(t, err)

			old := map[string]string{"compose.yaml": "first", tt.before: "first"}
			renamed := map[string]string{"compose.yaml": "second", tt.after: "second"}

			second := commitTree(t, dir, renamed)
			first := commitTree(t, dir, old)

			require.NoError(t, Checkout(t.Context(), dir, second, CheckoutOptions{}))
			assert.Equal(t, renamed, readTree(t, dir))

			require.NoError(t, RestoreHead(dir, Prior{Head: first}))
			assert.Equal(t, old, readTree(t, dir))

			// The edit belongs to the user under either name.
			writeFile(t, dir, tt.before, "edited")
			require.ErrorIs(t, Checkout(t.Context(), dir, second, CheckoutOptions{}), ErrDirty)
			assert.Equal(t, "edited", readTree(t, dir)[tt.before])
		})
	}
}

// TestCheckoutCaseOnlyRenameKeepsLocalFiles verifies that a directory with
// local files follows a commit that changes the case of its name. Otherwise the
// project counts as dirty and rejects the next update.
func TestCheckoutCaseOnlyRenameKeepsLocalFiles(t *testing.T) {
	t.Parallel()

	if !foldsCase(t) {
		t.Skip("the file system tells names apart by case")
	}

	const ignore = "*.env\n"

	old := map[string]string{".gitignore": ignore, "conf/sub/app": "first", "conf/keep": "first"}
	renamed := map[string]string{".gitignore": ignore, "CONF/Sub/app": "second", "CONF/keep": "first"}

	setup := func(t *testing.T) (string, string, string) {
		t.Helper()

		dir := t.TempDir()

		_, err := goGit.PlainInit(dir, false)
		require.NoError(t, err)

		second := commitTree(t, dir, renamed)
		first := commitTree(t, dir, old)
		writeFile(t, dir, "conf/sub/x.env", "local")

		return dir, first, second
	}

	t.Run("next update and way back", func(t *testing.T) {
		t.Parallel()

		dir, first, second := setup(t)
		before := readTree(t, dir)

		require.NoError(t, Checkout(t.Context(), dir, second, CheckoutOptions{}))

		want := maps.Clone(renamed)
		want["CONF/Sub/x.env"] = "local"
		assert.Equal(t, want, readTree(t, dir))

		require.NoError(t, RestoreHead(dir, Prior{Head: first}))
		assert.Equal(t, before, readTree(t, dir))

		// Both updates fail if a name keeps its old case.
		require.NoError(t, Checkout(t.Context(), dir, second, CheckoutOptions{}))
		require.NoError(t, Checkout(t.Context(), dir, first, CheckoutOptions{}))
		assert.Equal(t, before, readTree(t, dir))
	})

	t.Run("rollback", func(t *testing.T) {
		t.Parallel()

		dir, first, second := setup(t)
		before := readTree(t, dir)

		checkout, err := openCheckout(t.Context(), dir, CheckoutOptions{})
		require.NoError(t, err)

		hash := plumbing.NewHash(second)
		require.NoError(t, checkout.captureLocal(hash))
		require.NoError(t, checkout.switchTo(t.Context(), hash))
		require.ErrorIs(t, checkout.abort(assert.AnError), assert.AnError)

		assert.Equal(t, first, headOf(t, dir))
		assert.Equal(t, before, readTree(t, dir))
		require.NoError(t, Checkout(t.Context(), dir, second, CheckoutOptions{}))
	})

	// The second content is the one in the commit.
	for _, content := range []string{"edited", "second"} {
		t.Run("file with local content "+content, func(t *testing.T) {
			t.Parallel()

			dir, _, second := setup(t)
			writeFile(t, dir, "conf/sub/app", content)

			before := readTree(t, dir)

			var prior Prior

			require.NoError(t, Checkout(t.Context(), dir, second, CheckoutOptions{Stash: true, Prior: &prior}))

			want := maps.Clone(renamed)
			want["CONF/Sub/x.env"] = "local"
			want["CONF/Sub/app"] = content
			assert.Equal(t, want, readTree(t, dir))

			require.NoError(t, RestoreHead(dir, prior))
			assert.Equal(t, before, readTree(t, dir))
		})
	}

	t.Run("symlink in place of directory", func(t *testing.T) {
		t.Parallel()

		if runtime.GOOS == "windows" {
			t.Skip("creating a symlink needs extra rights on Windows")
		}

		dir, _, second := setup(t)
		storage := filepath.Join(dir, "storage")
		writeFile(t, storage, "sub/app", "local")

		require.NoError(t, os.RemoveAll(filepath.Join(dir, "conf")))
		require.NoError(t, os.Symlink("storage", filepath.Join(dir, "conf")))

		before := readTree(t, storage)
		check := func() {
			target, err := os.Readlink(filepath.Join(dir, "conf"))
			require.NoError(t, err)
			assert.Equal(t, "storage", target)
			assert.Equal(t, before, readTree(t, storage))
		}

		var prior Prior

		require.NoError(t, Checkout(t.Context(), dir, second, CheckoutOptions{Stash: true, Prior: &prior}))
		check()

		require.NoError(t, RestoreHead(dir, prior))
		check()
	})
}

// TestCheckoutKeepsFileWithOtherCase verifies that an ignored file counts as
// local when the file system tells it apart from a tracked file by case. This
// includes a hard link to the tracked file, which has a name of its own.
func TestCheckoutKeepsFileWithOtherCase(t *testing.T) {
	t.Parallel()

	if foldsCase(t) {
		t.Skip("the file system ignores case")
	}

	for _, linked := range []bool{false, true} {
		t.Run(fmt.Sprintf("hard link %t", linked), func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()

			_, err := goGit.PlainInit(dir, false)
			require.NoError(t, err)

			second := commitTree(t, dir, map[string]string{"notes": "second"})
			commitTree(t, dir, map[string]string{"NOTES": "first", ".gitignore": "notes\n"})

			if linked {
				require.NoError(t, os.Link(filepath.Join(dir, "NOTES"), filepath.Join(dir, "notes")))
			} else {
				writeFile(t, dir, "notes", "local")
			}

			before := readTree(t, dir)

			require.ErrorIs(t, Checkout(t.Context(), dir, second, CheckoutOptions{}), ErrDirty)
			assert.Equal(t, before, readTree(t, dir))
		})
	}
}
