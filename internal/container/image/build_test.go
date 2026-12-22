package image

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	dockerClient "github.com/moby/moby/client"

	"github.com/nicholas-fedor/watchtower/internal/container"
	mockContainer "github.com/nicholas-fedor/watchtower/internal/container/mocks"
	"github.com/nicholas-fedor/watchtower/internal/container/provenance"
)

func Test_confinedDockerfile(t *testing.T) {
	t.Parallel()

	t.Run("defaults empty to Dockerfile", func(t *testing.T) {
		t.Parallel()

		got, err := confinedDockerfile("")
		require.NoError(t, err)
		assert.Equal(t, provenance.DefaultDockerfile, got)
	})

	t.Run("accepts a nested relative path", func(t *testing.T) {
		t.Parallel()

		got, err := confinedDockerfile("build/docker/Dockerfile")
		require.NoError(t, err)
		assert.Equal(t, "build/docker/Dockerfile", got)
	})

	t.Run("rejects path escape and absolute paths", func(t *testing.T) {
		t.Parallel()

		_, err := confinedDockerfile("../Dockerfile")
		require.ErrorIs(t, err, errGitDockerfileEscape)
		_, err = confinedDockerfile("/etc/passwd")
		require.ErrorIs(t, err, errGitDockerfileEscape)
	})
}

func Test_consumeBuildStream(t *testing.T) {
	t.Parallel()

	t.Run("returns the last aux image ID", func(t *testing.T) {
		t.Parallel()

		body := strings.NewReader(`{"stream":"Step 1/1"}
{"aux":{"ID":"sha256:first"}}
{"aux":{"ID":"sha256:last"}}
`)
		id, err := consumeBuildStream(body)
		require.NoError(t, err)
		assert.Equal(t, container.ImageID("sha256:last"), id)
	})

	t.Run("returns a build error from the stream", func(t *testing.T) {
		t.Parallel()

		_, err := consumeBuildStream(strings.NewReader(`{"error":"failed to solve"}`))
		require.ErrorIs(t, err, errImageBuildFailed)
	})

	t.Run("redacts a token echoed by the daemon", func(t *testing.T) {
		t.Parallel()

		remote := "https://git:secret@github.com/org/app.git#abc"
		streamErr := fmt.Errorf("%w: failed %s", errImageBuildFailed, remote)
		got := redactBuildError(streamErr, remote)
		assert.NotContains(t, got.Error(), "secret")
		assert.Contains(t, got.Error(), "xxxxx:xxxxx")

		clientErr := fmt.Errorf("image build: Get %q: denied", remote)
		got = redactBuildError(clientErr, remote)
		assert.NotContains(t, got.Error(), "secret")
		assert.Contains(t, got.Error(), "xxxxx:xxxxx")

		tokenOnly := redactBuildError(errors.New("clone https://token@github.com/org/app.git failed"), "")
		assert.NotContains(t, tokenOnly.Error(), "token@")
		assert.Contains(t, tokenOnly.Error(), "xxxxx:xxxxx@")

		// A password containing @ is redacted whole, not up to its first @.
		atPassword := redactBuildError(errors.New(`clone "https://user:p@ss@github.com/org/app.git" failed`), "")
		assert.NotContains(t, atPassword.Error(), "ss@")
		assert.Contains(t, atPassword.Error(), "https://xxxxx:xxxxx@github.com/org/app.git")
	})

	t.Run("returns a decode error for invalid JSON", func(t *testing.T) {
		t.Parallel()

		_, err := consumeBuildStream(strings.NewReader("{"))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "read build stream:")
	})

	t.Run("keeps the error of an interrupted read", func(t *testing.T) {
		t.Parallel()

		// The caller tells an interrupted build from a failed one by this error.
		_, err := consumeBuildStream(iotest.ErrReader(context.DeadlineExceeded))
		require.ErrorIs(t, err, context.DeadlineExceeded)
	})

	t.Run("ignores a string aux payload from BuildKit", func(t *testing.T) {
		t.Parallel()

		body := strings.NewReader(`{"aux":"trace"}
{"aux":{"ID":"sha256:last"}}
`)
		id, err := consumeBuildStream(body)
		require.NoError(t, err)
		assert.Equal(t, container.ImageID("sha256:last"), id)
	})
}

// TestRedactBuildError verifies that a build error whose text carries
// credentials keeps matching its cause and its build sentinel once redacted.
// No error reachable through Unwrap may still carry the credentials.
func TestRedactBuildError(t *testing.T) {
	t.Parallel()

	const remote = "https://git:secret@github.com/org/app.git#abc"

	// unwrapChain returns err and every error reachable from it through Unwrap.
	unwrapChain := func(err error) []error {
		chain := []error{}
		queue := []error{err}

		for len(queue) > 0 {
			current := queue[0]
			queue = queue[1:]

			chain = append(chain, current)

			switch wrapped := current.(type) {
			case interface{ Unwrap() []error }:
				queue = append(queue, wrapped.Unwrap()...)
			case interface{ Unwrap() error }:
				next := wrapped.Unwrap()
				if next != nil {
					queue = append(queue, next)
				}
			}
		}

		return chain
	}

	t.Run("keeps the cause of a canceled build", func(t *testing.T) {
		t.Parallel()

		got := redactBuildError(fmt.Errorf("Post %q: %w", remote, context.Canceled), remote)

		require.ErrorIs(t, got, context.Canceled)
		require.ErrorIs(t, got, errImageBuildFailed)
		assert.Equal(t, `image build failed: Post "https://xxxxx:xxxxx@github.com/org/app.git#abc": context canceled`, got.Error())

		for _, err := range unwrapChain(got) {
			assert.NotContains(t, err.Error(), "secret")
		}
	})

	t.Run("does not repeat the build failure prefix", func(t *testing.T) {
		t.Parallel()

		got := redactBuildError(fmt.Errorf("%w: failed %s", errImageBuildFailed, remote), remote)

		require.ErrorIs(t, got, errImageBuildFailed)
		assert.Equal(t, "image build failed: failed https://xxxxx:xxxxx@github.com/org/app.git#abc", got.Error())

		for _, err := range unwrapChain(got) {
			assert.NotContains(t, err.Error(), "secret")
		}
	})

	t.Run("returns an error without credentials unchanged", func(t *testing.T) {
		t.Parallel()

		cause := fmt.Errorf("%w: no space left on device", errImageBuildFailed)

		assert.Same(t, cause, redactBuildError(cause, remote))
	})
}

// TestBuildFromGit verifies that a remote build sends the Git context, tags,
// and Dockerfile to Docker, takes the image ID from the build stream or else
// from an inspect of the first tag, and keeps credentials out of its errors.
func TestBuildFromGit(t *testing.T) {
	t.Parallel()

	const remote = "https://user:secret@github.com/org/app.git#abc"

	// expectBuild expects one build of remote tagged app:latest and answers it
	// with the given stream body.
	expectBuild := func(api *mockContainer.MockAPIClient, body string, err error) {
		api.EXPECT().ImageBuild(mock.Anything, http.NoBody, dockerClient.ImageBuildOptions{
			RemoteContext: remote,
			Tags:          []string{"app:latest"},
			Remove:        true,
			Dockerfile:    provenance.DefaultDockerfile,
		}).Return(dockerClient.ImageBuildResult{Body: io.NopCloser(strings.NewReader(body))}, err).Once()
	}

	t.Run("returns the image ID from the build stream", func(t *testing.T) {
		t.Parallel()

		api := mockContainer.NewMockAPIClient(t)
		expectBuild(api, `{"aux":{"ID":"sha256:built"}}`, nil)

		id, err := BuildFromGit(newTestLogger(t), t.Context(), api, remote, "", []string{"app:latest"})
		require.NoError(t, err)
		assert.Equal(t, container.ImageID("sha256:built"), id)
	})

	t.Run("inspects the first tag when the stream has no image ID", func(t *testing.T) {
		t.Parallel()

		api := mockContainer.NewMockAPIClient(t)
		expectBuild(api, `{"stream":"Step 1/1"}`, nil)
		api.EXPECT().ImageInspect(mock.Anything, "app:latest").Return(inspected("sha256:tagged"), nil).Once()

		id, err := BuildFromGit(newTestLogger(t), t.Context(), api, remote, "", []string{"app:latest"})
		require.NoError(t, err)
		assert.Equal(t, container.ImageID("sha256:tagged"), id)
	})

	t.Run("fails when no image ID can be found", func(t *testing.T) {
		t.Parallel()

		api := mockContainer.NewMockAPIClient(t)
		expectBuild(api, `{"stream":"Step 1/1"}`, nil)
		api.EXPECT().ImageInspect(mock.Anything, "app:latest").Return(inspected(""), nil).Once()

		_, err := BuildFromGit(newTestLogger(t), t.Context(), api, remote, "", []string{"app:latest"})
		require.ErrorIs(t, err, errBuildImageIDMissing)
	})

	t.Run("redacts credentials from a failed build", func(t *testing.T) {
		t.Parallel()

		api := mockContainer.NewMockAPIClient(t)
		expectBuild(api, "", fmt.Errorf("unable to prepare context: %s", remote))

		_, err := BuildFromGit(newTestLogger(t), t.Context(), api, remote, "", []string{"app:latest"})
		require.Error(t, err)
		assert.NotContains(t, err.Error(), "secret")
	})

	t.Run("redacts a query-escaped remote from a failed build", func(t *testing.T) {
		t.Parallel()

		// The client sends the remote as a query parameter, so its error can
		// echo the request URL with the remote query-escaped.
		api := mockContainer.NewMockAPIClient(t)
		expectBuild(api, "", fmt.Errorf(`Post "http://docker/build?remote=%s": EOF`, url.QueryEscape(remote)))

		_, err := BuildFromGit(newTestLogger(t), t.Context(), api, remote, "", []string{"app:latest"})
		require.Error(t, err)
		assert.NotContains(t, err.Error(), "secret")
		assert.Contains(t, err.Error(), url.QueryEscape("https://xxxxx:xxxxx@github.com"))
	})

	t.Run("rejects an empty remote before calling Docker", func(t *testing.T) {
		t.Parallel()

		// The mock has no expectations, so any Docker call fails the test.
		_, err := BuildFromGit(newTestLogger(t), t.Context(), mockContainer.NewMockAPIClient(t), "", "", []string{"app:latest"})
		require.ErrorIs(t, err, errGitRemoteEmpty)
	})
}
