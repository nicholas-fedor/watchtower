package apply

import (
	"path"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// FuzzRemoteContext verifies Docker Git context URLs never panic and that a
// successful result cannot smuggle a path-escape fragment.
func FuzzRemoteContext(f *testing.F) {
	f.Add("https://github.com/org/app.git", "abc123", "")
	f.Add("https://github.com/org/app.git", "abc123", ".")
	f.Add("https://github.com/org/app.git", "abc123", "apps/api")
	f.Add("git@github.com:org/app.git", "abc123", "")
	f.Add("ssh://git@github.com/org/app.git", "deadbeef", "docker")
	f.Add("https://github.com/org/app.git", "", "")
	f.Add("https://github.com/org/app.git", "abc#123", "")
	f.Add("https://github.com/org/app.git", "abc123", "../etc")
	f.Add("https://github.com/org/app.git", "abc123", "/abs")
	f.Add("", "abc123", "")
	f.Add("http://git.example.com/org/app", "abc123", `foo\bar`)
	f.Add("0:0", "0", `\\`)

	f.Fuzz(func(t *testing.T, repo, commit, contextRel string) {
		got, err := RemoteContext(repo, commit, contextRel)
		if err != nil {
			return
		}

		require.Contains(t, got, "#")
		_, fragment, _ := strings.Cut(got, "#")

		_, subdir, hasSubdir := strings.Cut(fragment, ":")
		if hasSubdir {
			cleaned := path.Clean(subdir)
			assert.NotEqual(t, "..", cleaned)
			assert.False(t, strings.HasPrefix(cleaned, "../"))
			assert.False(t, strings.HasPrefix(cleaned, "/"))
		}
	})
}

// FuzzContextFragment verifies subdirectory fragments never escape the repo.
func FuzzContextFragment(f *testing.F) {
	f.Add("")
	f.Add(".")
	f.Add("apps/api")
	f.Add("../etc")
	f.Add("/abs")
	f.Add("foo:bar")
	f.Add(`foo\bar`)
	f.Add(`\\`)
	f.Add("a/./b")

	f.Fuzz(func(t *testing.T, rel string) {
		got, err := SafeRelPath(rel)
		if err != nil {
			assert.ErrorIs(t, err, errPathEscape)

			return
		}

		if got == "" {
			return
		}

		assert.False(t, path.IsAbs(got))
		assert.True(t, filepath.IsLocal(filepath.FromSlash(got)))
		assert.NotContains(t, got, ":")
	})
}

// FuzzSafeRelPath verifies Dockerfile and context paths never escape the repo.
func FuzzSafeRelPath(f *testing.F) {
	f.Add("Dockerfile")
	f.Add("build/docker/Dockerfile")
	f.Add("../etc/passwd")
	f.Add("/abs")
	f.Add(`\\`)
	f.Add("")
	f.Add(".")

	f.Fuzz(func(t *testing.T, rel string) {
		got, err := SafeRelPath(rel)
		if err != nil {
			assert.ErrorIs(t, err, errPathEscape)

			return
		}

		if got == "" {
			return
		}

		cleaned := path.Clean(got)
		assert.False(t, path.IsAbs(cleaned))
		assert.True(t, filepath.IsLocal(filepath.FromSlash(cleaned)))
	})
}
