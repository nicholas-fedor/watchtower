package project

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/object"

	goGit "github.com/go-git/go-git/v5"
)

// resetTracked detaches HEAD at a commit and resets the files Git tracks to it.
//
// It never touches the local files and anything below them, or an untracked or
// ignored file at a path that the commit doesn't contain.
//
// Parameters:
//   - repository: Open project.
//   - worktree: The repository's worktree.
//   - hash: The commit to check out.
//   - local: Slash-separated paths to leave alone.
//
// Returns:
//   - error: Why reading the commit or index, or changing the worktree, failed.
func resetTracked(
	repository *goGit.Repository,
	worktree *goGit.Worktree,
	hash plumbing.Hash,
	local map[string]struct{},
) error {
	tracked, err := trackedFiles(repository)
	if err != nil {
		return err
	}

	contained, err := commitFiles(repository, hash)
	if err != nil {
		return err
	}

	isLocal := func(name string) bool {
		_, found := atOrAbove(local, name)

		return found
	}

	written := slices.DeleteFunc(slices.Collect(maps.Keys(contained)), isLocal)

	var dropped []string

	for name, mode := range tracked {
		_, isContained := contained[name]

		// go-git deletes the whole directory of a submodule that the commit
		// drops. Without its path here, the directory stays, as with Git.
		if !isContained && mode != filemode.Submodule && !isLocal(name) {
			dropped = append(dropped, name)
		}
	}

	// A forced go-git checkout also deletes every untracked and ignored file.
	// Keep moves HEAD and leaves the index and the files to the resets below.
	err = worktree.Checkout(&goGit.CheckoutOptions{Hash: hash, Keep: true})
	if err != nil {
		return fmt.Errorf("move HEAD: %w", err)
	}

	// The index must match the commit for every path, including those that the
	// file list omits.
	err = worktree.Reset(&goGit.ResetOptions{Commit: hash, Mode: goGit.MixedReset})
	if err != nil {
		return fmt.Errorf("reset index: %w", err)
	}

	// Delete first, because a commit can change the case of a name. On a file
	// system that ignores case, deleting the old name last deletes the new file.
	err = resetFiles(worktree, hash, dropped)
	if err != nil {
		return err
	}

	root, err := os.OpenRoot(worktree.Filesystem.Root())
	if err != nil {
		return fmt.Errorf("open project root: %w", err)
	}
	defer root.Close()

	err = renameChangedCase(root, tracked, contained)
	if err != nil {
		return err
	}

	removeEmptyDirs(root, written, contained)

	err = removeSubmoduleFiles(root, written, tracked, contained)
	if err != nil {
		return err
	}

	return resetFiles(worktree, hash, written)
}

// resetFiles writes files as they are in a commit and deletes those that the
// commit doesn't contain.
//
// Parameters:
//   - worktree: The repository's worktree, with its index at the commit.
//   - hash: The commit.
//   - files: Slash-separated paths.
//
// Returns:
//   - error: Why changing the files failed.
func resetFiles(worktree *goGit.Worktree, hash plumbing.Hash, files []string) error {
	if len(files) == 0 {
		// Without a file list, a hard reset covers the whole directory.
		return nil
	}

	err := worktree.Reset(&goGit.ResetOptions{Commit: hash, Mode: goGit.HardReset, Files: files})
	if err != nil {
		return fmt.Errorf("reset files: %w", err)
	}

	return nil
}

// removeEmptyDirs removes directories without files that take the path of a
// file in a commit.
//
// Git doesn't track empty directories, so they can remain after a checkout
// deletes the tracked files. The directory of a submodule stays. Any other
// directory stays if it contains a file or if removing it fails. The checkout
// then fails when it writes to that path.
//
// Parameters:
//   - root: Worktree root.
//   - files: Slash-separated paths that the checkout writes.
//   - contained: Modes of the files in the commit by path.
func removeEmptyDirs(root *os.Root, files []string, contained map[string]filemode.FileMode) {
	for _, file := range files {
		if contained[file] == filemode.Submodule {
			continue
		}

		info, err := fs.Lstat(root.FS(), file)
		if err != nil || !info.IsDir() {
			continue
		}

		var dirs []string

		_ = fs.WalkDir(root.FS(), file, func(name string, entry fs.DirEntry, err error) error {
			if err != nil || !entry.IsDir() {
				dirs = nil

				return fs.SkipAll
			}

			dirs = append(dirs, name)

			return nil
		})

		// Parents come before their children in the walk.
		for _, dir := range slices.Backward(dirs) {
			_ = root.Remove(filepath.FromSlash(dir))
		}
	}
}

// removeSubmoduleFiles removes tracked files and symlinks that take the path of
// a submodule in a commit.
//
// go-git treats such a file as the submodule and leaves it in place.
//
// Parameters:
//   - root: Worktree root.
//   - files: Slash-separated paths that the checkout writes.
//   - tracked: Modes of the files in the index before the checkout by path.
//   - contained: Modes of the files in the commit by path.
//
// Returns:
//   - error: Why removing a file failed.
func removeSubmoduleFiles(
	root *os.Root,
	files []string,
	tracked, contained map[string]filemode.FileMode,
) error {
	for _, file := range files {
		mode, isTracked := tracked[file]
		if !isTracked || mode == filemode.Submodule || contained[file] != filemode.Submodule {
			continue
		}

		info, err := fs.Lstat(root.FS(), file)
		if err != nil || info.IsDir() {
			continue
		}

		err = root.Remove(filepath.FromSlash(file))
		if err != nil {
			return fmt.Errorf("replace file %s: %w", file, err)
		}
	}

	return nil
}

// localFiles finds the files and symlinks on disk that a checkout of a commit
// must leave alone.
//
// These are the modified and untracked files, and the ignored files that the
// commit would overwrite. It omits deleted files, which a checkout writes again.
//
// Parameters:
//   - repository: Open project.
//   - root: Worktree root.
//   - status: The worktree's status, with any other local files added.
//   - hash: The commit to check out.
//
// Returns:
//   - map[string]struct{}: Slash-separated paths.
//   - error: [ErrDirty] when the commit would overwrite a file of a submodule
//     or a directory with local files. Otherwise why reading the commit, index,
//     or disk failed.
func localFiles(
	repository *goGit.Repository,
	root string,
	status goGit.Status,
	hash plumbing.Hash,
) (map[string]struct{}, error) {
	tracked, err := trackedFiles(repository)
	if err != nil {
		return nil, err
	}

	contained, err := commitFiles(repository, hash)
	if err != nil {
		return nil, err
	}

	opened, err := os.OpenRoot(root)
	if err != nil {
		return nil, fmt.Errorf("open project root: %w", err)
	}
	defer opened.Close()

	local := make(map[string]struct{})

	for name := range status {
		found, err := fileAt(opened, name)
		if err != nil {
			return nil, err
		}

		// An ignored file or symlink can replace a tracked directory. The status
		// then lists the deleted files below its path instead.
		if found == name || found != "" && !isUnmodified(opened, found, tracked, local) {
			local[found] = struct{}{}
		}
	}

	for name, mode := range contained {
		found, err := fileAt(opened, name)
		if err != nil {
			return nil, err
		}

		if found == "" {
			// A submodule is a directory itself and fits into an existing one.
			if mode != filemode.Submodule {
				err = checkBlockingDir(opened, name, tracked, local)
				if err != nil {
					return nil, err
				}
			}

			continue
		}

		_, isLocal := local[found]
		if isLocal || isUnmodified(opened, found, tracked, local) {
			continue
		}

		// A commit that keeps a submodule doesn't write to its path.
		if tracked[found] == filemode.Submodule && contained[found] == filemode.Submodule {
			continue
		}

		// Keeping a file from a submodule would hide the version in the commit.
		parent, hasParent := atOrAbove(tracked, found)
		if hasParent && parent != found && tracked[parent] == filemode.Submodule {
			return nil, fmt.Errorf("%w: submodule %s contains %s", ErrDirty, parent, found)
		}

		local[found] = struct{}{}
	}

	return local, nil
}

// checkBlockingDir checks that a checkout can replace a directory with a file.
//
// A checkout removes the unmodified tracked files in the directory. Any other
// file blocks the replacement.
//
// Parameters:
//   - root: Worktree root.
//   - name: Slash-separated path of a file in the commit.
//   - tracked: Modes of the files in the index by path.
//   - local: Modified and untracked files.
//
// Returns:
//   - error: [ErrDirty] when a directory at the path contains a local file.
//     Otherwise why reading the disk failed. Nil when nothing exists there.
func checkBlockingDir(
	root *os.Root,
	name string,
	tracked map[string]filemode.FileMode,
	local map[string]struct{},
) error {
	_, ok := localizeWorktreePath(name)
	if !ok {
		return nil
	}

	err := fs.WalkDir(root.FS(), name, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}

			return err
		}

		if entry.IsDir() {
			return nil
		}

		if !isUnmodified(root, path, tracked, local) {
			return fmt.Errorf("%w: %s blocks the file %s in the commit", ErrDirty, path, name)
		}

		return nil
	})
	if err != nil {
		return fmt.Errorf("replace directory %s: %w", name, err)
	}

	return nil
}

// isUnmodified reports whether a file on disk is a tracked file without local
// changes.
//
// On a file system that ignores case, the index can spell the name differently.
// A file at the path of a submodule is a local file.
//
// Parameters:
//   - root: Worktree root.
//   - name: Slash-separated path of the file.
//   - tracked: Modes of the files in the index by path.
//   - local: Modified and untracked files.
//
// Returns:
//   - bool: False for a modified file and for one that Git doesn't track.
func isUnmodified(
	root *os.Root,
	name string,
	tracked map[string]filemode.FileMode,
	local map[string]struct{},
) bool {
	_, isLocal := local[name]
	if isLocal {
		return false
	}

	mode, isTracked := tracked[name]
	if isTracked {
		return mode != filemode.Submodule
	}

	for other, mode := range tracked {
		_, isLocal = local[other]
		if !isLocal && mode != filemode.Submodule && strings.EqualFold(other, name) && isSameEntry(root, other, name) {
			return true
		}
	}

	return false
}

// fileAt finds the file on disk that occupies a path.
//
// Parameters:
//   - root: Worktree root.
//   - name: Slash-separated path.
//
// Returns:
//   - string: The path, or its first parent that is a file or symlink. Empty
//     when nothing or a directory exists there.
//   - error: Why reading the disk failed.
func fileAt(root *os.Root, name string) (string, error) {
	for end := range len(name) + 1 {
		if end < len(name) && name[end] != '/' {
			continue
		}

		local, ok := localizeWorktreePath(name[:end])
		if !ok {
			return "", nil
		}

		info, err := root.Lstat(local)
		if errors.Is(err, fs.ErrNotExist) {
			return "", nil
		}

		if err != nil {
			return "", fmt.Errorf("check local file %s: %w", name[:end], err)
		}

		if !info.IsDir() {
			return name[:end], nil
		}
	}

	return "", nil
}

// atOrAbove finds a path or its closest parent in a set of paths.
//
// Parameters:
//   - paths: Slash-separated paths.
//   - name: Slash-separated path to look up.
//
// Returns:
//   - string: The path found.
//   - bool: False when the set has no such path.
func atOrAbove[V any](paths map[string]V, name string) (string, bool) {
	for {
		_, ok := paths[name]
		if ok {
			return name, true
		}

		end := strings.LastIndexByte(name, '/')
		if end < 0 {
			return "", false
		}

		name = name[:end]
	}
}

// trackedFiles lists the files and submodules in the index.
//
// Parameters:
//   - repository: Open project.
//
// Returns:
//   - map[string]filemode.FileMode: Modes by slash-separated path.
//   - error: Why reading the index failed.
func trackedFiles(repository *goGit.Repository) (map[string]filemode.FileMode, error) {
	idx, err := repository.Storer.Index()
	if err != nil {
		return nil, fmt.Errorf("read project index: %w", err)
	}

	tracked := make(map[string]filemode.FileMode, len(idx.Entries))
	for _, entry := range idx.Entries {
		tracked[entry.Name] = entry.Mode
	}

	return tracked, nil
}

// commitFiles lists the files and submodules in a commit.
//
// Parameters:
//   - repository: Open project.
//   - hash: The commit to read.
//
// Returns:
//   - map[string]filemode.FileMode: Modes by slash-separated path.
//   - error: Why reading the commit or one of its trees failed.
func commitFiles(repository *goGit.Repository, hash plumbing.Hash) (map[string]filemode.FileMode, error) {
	commit, err := repository.CommitObject(hash)
	if err != nil {
		return nil, fmt.Errorf("read commit %s: %w", hash, err)
	}

	tree, err := commit.Tree()
	if err != nil {
		return nil, fmt.Errorf("read commit %s: %w", hash, err)
	}

	walker := object.NewTreeWalker(tree, true, nil)
	defer walker.Close()

	files := make(map[string]filemode.FileMode)

	for {
		name, entry, err := walker.Next()
		if errors.Is(err, io.EOF) {
			return files, nil
		}

		if err != nil {
			return nil, fmt.Errorf("read commit %s: %w", hash, err)
		}

		if entry.Mode != filemode.Dir {
			files[name] = entry.Mode
		}
	}
}

// localizeWorktreePath converts a go-git status path into a local path under the root.
//
// Parameters:
//   - rel: Slash-separated path from go-git status.
//
// Returns:
//   - string: Path below the root with the separators of the operating system.
//   - bool: False when the path is empty, absolute, or escapes the root.
func localizeWorktreePath(rel string) (string, bool) {
	local, err := filepath.Localize(filepath.ToSlash(rel))
	if err != nil {
		return "", false
	}

	return local, true
}
