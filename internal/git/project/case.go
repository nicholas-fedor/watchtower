package project

import (
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/go-git/go-git/v5/plumbing/filemode"
)

// temporarySuffix marks a file or directory during a rename that changes the
// case of its name.
const temporarySuffix = ".watchtower-rename"

// renameChangedCase gives tracked files and directories on disk the case that
// their names have in a commit.
//
// On a file system that ignores case, a directory with local files keeps its
// old name when a checkout writes to the new one. Git's status then lists its
// files as deleted and untracked. The content of the files doesn't change.
//
// Parameters:
//   - root: Worktree root.
//   - tracked: Modes of the files in the index before the checkout by path.
//   - contained: Modes of the files in the commit by path.
//
// Returns:
//   - error: Why a rename failed. The file or directory then has its old name,
//     unless the error says otherwise.
func renameChangedCase(root *os.Root, tracked, contained map[string]filemode.FileMode) error {
	after := withParents(contained)
	dropped := make(map[string]string)

	for old := range withParents(tracked) {
		_, isContained := after[old]
		if !isContained {
			dropped[strings.ToLower(old)] = old
		}
	}

	for _, name := range slices.Sorted(maps.Keys(after)) {
		old, ok := dropped[strings.ToLower(name)]
		if !ok {
			continue
		}

		// Parents sort before their children and have their new names here.
		old = path.Join(path.Dir(name), path.Base(old))
		if old == name || !isSameEntry(root, old, name) {
			continue
		}

		found, err := fileAt(root, name)
		if err != nil {
			return err
		}

		// A local symlink in place of a parent leads to files outside the commit.
		if found != "" && found != name {
			continue
		}

		err = renameEntry(root, old, name)
		if err != nil {
			return err
		}
	}

	return nil
}

// renameEntry changes the case of the name of a file or directory.
//
// Some file systems report success for such a rename and keep the old name. In
// that case, renameEntry goes through a temporary name.
//
// Parameters:
//   - root: Worktree root.
//   - old: Slash-separated path on disk.
//   - name: The same path with another case in its last part.
//
// Returns:
//   - error: Why the rename failed. It includes the temporary name if the entry
//     still has it.
func renameEntry(root *os.Root, old, name string) error {
	oldPath, newPath := filepath.FromSlash(old), filepath.FromSlash(name)

	err := root.Rename(oldPath, newPath)
	if err != nil {
		return fmt.Errorf("rename %s to %s: %w", old, name, err)
	}

	if !listsName(root, path.Dir(old), path.Base(old)) {
		return nil
	}

	temporary := oldPath + temporarySuffix

	// A rename can replace an existing file.
	_, err = root.Lstat(temporary)
	if !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("rename %s to %s: %w", old, temporary, cmp.Or(err, fs.ErrExist))
	}

	err = root.Rename(oldPath, temporary)
	if err != nil {
		return fmt.Errorf("rename %s to %s: %w", old, temporary, err)
	}

	err = root.Rename(temporary, newPath)
	if err != nil {
		return errors.Join(
			fmt.Errorf("rename %s to %s: %w", temporary, name, err),
			root.Rename(temporary, oldPath),
		)
	}

	return nil
}

// isSameEntry reports whether two paths that differ in case are spellings of
// one file or directory.
//
// Hard links refer to the same file but have names of their own, which the
// parent directory lists.
//
// Parameters:
//   - root: Worktree root.
//   - first: Slash-separated path.
//   - second: Slash-separated path to compare it with.
//
// Returns:
//   - bool: False for different entries and when reading a path fails.
func isSameEntry(root *os.Root, first, second string) bool {
	firstInfo, err := fs.Lstat(root.FS(), first)
	if err != nil {
		return false
	}

	secondInfo, err := fs.Lstat(root.FS(), second)
	if err != nil || !os.SameFile(firstInfo, secondInfo) {
		return false
	}

	dir := "."
	others := strings.Split(second, "/")

	for i, name := range strings.Split(first, "/") {
		if name != others[i] && listsName(root, dir, name) && listsName(root, dir, others[i]) {
			return false
		}

		dir = path.Join(dir, name)
	}

	return true
}

// listsName reports whether a directory lists a name with the same case.
//
// Parameters:
//   - root: Worktree root.
//   - dir: Slash-separated path of the directory.
//   - name: The name to look for.
//
// Returns:
//   - bool: False when the directory has no such name or reading it fails.
func listsName(root *os.Root, dir, name string) bool {
	entries, err := fs.ReadDir(root.FS(), dir)
	if err != nil {
		return false
	}

	return slices.ContainsFunc(entries, func(entry fs.DirEntry) bool { return entry.Name() == name })
}

// withParents lists files together with the directories that contain them.
//
// Parameters:
//   - files: Modes by slash-separated path.
//
// Returns:
//   - map[string]struct{}: Slash-separated paths without the root.
func withParents(files map[string]filemode.FileMode) map[string]struct{} {
	paths := make(map[string]struct{}, len(files))

	for name := range files {
		for ; name != "."; name = path.Dir(name) {
			_, isListed := paths[name]
			if isListed {
				break
			}

			paths[name] = struct{}{}
		}
	}

	return paths
}
