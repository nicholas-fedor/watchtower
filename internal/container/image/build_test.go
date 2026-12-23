package image

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"

	"github.com/moby/buildkit/session"
	"github.com/moby/buildkit/session/secrets"
	"github.com/moby/moby/api/types/build"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	sessionAuth "github.com/moby/buildkit/session/auth"
	sessionTest "github.com/moby/buildkit/session/testutil"
	dockerClient "github.com/moby/moby/client"

	"github.com/nicholas-fedor/watchtower/internal/container"
	mockContainer "github.com/nicholas-fedor/watchtower/internal/container/mocks"
	"github.com/nicholas-fedor/watchtower/internal/container/provenance"
)

// sessionURL is the URL of the build session on a local Docker socket.
const sessionURL = "//api.moby.localhost/session"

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
// credentials keeps matching its causes once redacted. It must not unwrap to
// them, since their text contains the credentials.
func TestRedactBuildError(t *testing.T) {
	t.Parallel()

	const remote = "https://git:secret@github.com/org/app.git#abc"

	t.Run("redacts an error with credentials", func(t *testing.T) {
		t.Parallel()

		got := redactBuildError(fmt.Errorf("%w: Post %q: %w", errImageBuildFailed, remote, context.Canceled), remote)

		assert.Equal(t, `image build failed: Post "https://xxxxx:xxxxx@github.com/org/app.git#abc": context canceled`, got.Error())
		require.ErrorIs(t, got, errImageBuildFailed)
		require.ErrorIs(t, got, context.Canceled)
		require.NoError(t, errors.Unwrap(got))
	})

	t.Run("returns an error without credentials unchanged", func(t *testing.T) {
		t.Parallel()

		cause := fmt.Errorf("%w: no space left on device", errImageBuildFailed)

		assert.Same(t, cause, redactBuildError(cause, remote))
	})
}

// Test_gitAuthSecret verifies the name and the content of the secret that
// BuildKit clones a private repository with.
func Test_gitAuthSecret(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		host string
		// credentials are the user and password for the host.
		credentials *url.Userinfo
		// wantName is the name that BuildKit looks up for the host.
		wantName string
		// wantDecoded is the Basic value before its encoding.
		wantDecoded string
	}{
		{
			name:        "host",
			host:        "github.com",
			credentials: url.UserPassword("x-access-token", "secret"),
			wantName:    "GIT_AUTH_HEADER.github.com",
			wantDecoded: "x-access-token:secret",
		},
		{
			name:        "host with a port",
			host:        "git.example.com:8443",
			credentials: url.UserPassword("user", "secret"),
			wantName:    "GIT_AUTH_HEADER.git.example.com:8443",
			wantDecoded: "user:secret",
		},
		{
			name:        "characters that a URL escapes",
			host:        "github.com",
			credentials: url.UserPassword("us@er", "p/a:ss"),
			wantName:    "GIT_AUTH_HEADER.github.com",
			wantDecoded: "us@er:p/a:ss",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			want := "basic " + base64.StdEncoding.EncodeToString([]byte(tt.wantDecoded))
			assert.Equal(t, map[string][]byte{tt.wantName: []byte(want)}, gitAuthSecret(tt.host, tt.credentials))
		})
	}
}

// TestBuildFromGit verifies that a remote build sends the Git context, tags,
// and Dockerfile to Docker, takes the image ID from the build stream or else
// from an inspect of the first tag, and keeps credentials out of its errors.
func TestBuildFromGit(t *testing.T) {
	t.Parallel()

	const (
		remote = "https://github.com/org/app.git#abc"
		// urlWithCredentials is the context URL that the classic builder gets.
		urlWithCredentials = "https://user:secret@github.com/org/app.git#abc"
	)

	credentials := url.UserPassword("user", "secret")

	t.Run("returns the image ID from the build stream", func(t *testing.T) {
		t.Parallel()

		api := mockContainer.NewMockAPIClient(t)
		expectBuild(api, build.BuilderV1, remote, `{"aux":{"ID":"sha256:built"}}`, nil)

		id, err := BuildFromGit(newTestLogger(t), t.Context(), api, remote, nil, "", []string{"app:latest"})
		require.NoError(t, err)
		assert.Equal(t, container.ImageID("sha256:built"), id)
	})

	t.Run("inspects the first tag when the stream has no image ID", func(t *testing.T) {
		t.Parallel()

		api := mockContainer.NewMockAPIClient(t)
		expectBuild(api, build.BuilderV1, remote, `{"stream":"Step 1/1"}`, nil)
		api.EXPECT().ImageInspect(mock.Anything, "app:latest").Return(inspected("sha256:tagged"), nil).Once()

		id, err := BuildFromGit(newTestLogger(t), t.Context(), api, remote, nil, "", []string{"app:latest"})
		require.NoError(t, err)
		assert.Equal(t, container.ImageID("sha256:tagged"), id)
	})

	t.Run("fails when no image ID can be found", func(t *testing.T) {
		t.Parallel()

		api := mockContainer.NewMockAPIClient(t)
		expectBuild(api, build.BuilderV1, remote, `{"stream":"Step 1/1"}`, nil)
		api.EXPECT().ImageInspect(mock.Anything, "app:latest").Return(inspected(""), nil).Once()

		_, err := BuildFromGit(newTestLogger(t), t.Context(), api, remote, nil, "", []string{"app:latest"})
		require.ErrorIs(t, err, errBuildImageIDMissing)
	})

	t.Run("redacts credentials from a failed build", func(t *testing.T) {
		t.Parallel()

		api := mockContainer.NewMockAPIClient(t)
		expectBuild(api, build.BuilderV1, urlWithCredentials, "", fmt.Errorf("unable to prepare context: %s", urlWithCredentials))

		_, err := BuildFromGit(newTestLogger(t), t.Context(), api, remote, credentials, "", []string{"app:latest"})
		require.Error(t, err)
		assert.NotContains(t, err.Error(), "secret")
	})

	t.Run("redacts a query-escaped remote from a failed build", func(t *testing.T) {
		t.Parallel()

		// The client sends the remote as a query parameter, so its error can
		// echo the request URL with the remote query-escaped.
		api := mockContainer.NewMockAPIClient(t)
		expectBuild(api, build.BuilderV1, urlWithCredentials, "",
			fmt.Errorf(`Post "http://docker/build?remote=%s": EOF`, url.QueryEscape(urlWithCredentials)))

		_, err := BuildFromGit(newTestLogger(t), t.Context(), api, remote, credentials, "", []string{"app:latest"})
		require.Error(t, err)
		assert.NotContains(t, err.Error(), "secret")
		assert.Contains(t, err.Error(), url.QueryEscape("https://xxxxx:xxxxx@github.com"))
	})

	t.Run("rejects an empty remote before calling Docker", func(t *testing.T) {
		t.Parallel()

		// The mock has no expectations, so any Docker call fails the test.
		_, err := BuildFromGit(newTestLogger(t), t.Context(), mockContainer.NewMockAPIClient(t), "", nil, "", []string{"app:latest"})
		require.ErrorIs(t, err, errGitRemoteEmpty)
	})
}

// TestBuildFromGit_builder verifies that a build runs on the builder the daemon
// recommends. BuildKit always gets a session, which holds the credentials of a
// private repository as a secret. Any other builder gets them in the URL. A
// session that fails does not stop the build.
func TestBuildFromGit_builder(t *testing.T) {
	t.Parallel()

	const (
		remote = "https://github.com/org/app.git#abc"
		stream = `{"aux":{"ID":"sha256:built"}}`
	)

	credentials := url.UserPassword("user", "secret")

	// A mock without a session expectation fails the test when one is opened.
	tests := []struct {
		name string
		// version is the builder the daemon recommends, or empty when it names none.
		version     build.BuilderVersion
		credentials *url.Userinfo
		// wantContext is the context URL sent to the daemon.
		wantContext string
	}{
		{
			name:        "classic builder with a public repository",
			version:     build.BuilderV1,
			wantContext: remote,
		},
		{
			name:        "classic builder with a private repository",
			version:     build.BuilderV1,
			credentials: credentials,
			wantContext: "https://user:secret@github.com/org/app.git#abc",
		},
		{
			name:        "no recommendation with a private repository",
			credentials: credentials,
			wantContext: "https://user:secret@github.com/org/app.git#abc",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			api := mockContainer.NewMockAPIClient(t)
			expectBuild(api, tt.version, tt.wantContext, stream, nil)

			id, err := BuildFromGit(newTestLogger(t), t.Context(), api, remote, tt.credentials, "", []string{"app:latest"})
			require.NoError(t, err)
			assert.Equal(t, container.ImageID("sha256:built"), id)
		})
	}

	header := "basic " + base64.StdEncoding.EncodeToString([]byte("user:secret"))

	sessionTests := []struct {
		name        string
		remote      string
		credentials *url.Userinfo
		// pingErr is the error of the ping, or nil when the daemon recommends BuildKit.
		pingErr error
		// wantContext is the context URL sent to the daemon.
		wantContext string
		// secret is the name of the secret that the build reads.
		secret string
		// wantHeader is the value of that secret, or empty when there is none.
		wantHeader string
	}{
		{
			name:        "BuildKit reads the credentials of a private repository as a secret",
			remote:      remote,
			credentials: credentials,
			wantContext: remote,
			secret:      "GIT_AUTH_HEADER.github.com",
			wantHeader:  header,
		},
		{
			name:        "BuildKit gets a session without a secret for a public repository",
			remote:      remote,
			wantContext: remote,
			secret:      "GIT_AUTH_HEADER.github.com",
		},
		{
			name:        "the secret of a host other than github.com names the HTTPS port",
			remote:      "https://git.example.com/org/app.git#abc:apps/api",
			credentials: credentials,
			wantContext: "https://git.example.com:443/org/app.git#abc:apps/api",
			secret:      "GIT_AUTH_HEADER.git.example.com:443",
			wantHeader:  header,
		},
		{
			name:        "a plain http URL on the same host finds no secret",
			remote:      "https://git.example.com/org/app.git#abc",
			credentials: credentials,
			wantContext: "https://git.example.com:443/org/app.git#abc",
			secret:      "GIT_AUTH_HEADER.git.example.com",
		},
		{
			name:        "a port in the URL is kept",
			remote:      "https://git.example.com:8443/org/app.git#abc",
			credentials: credentials,
			wantContext: "https://git.example.com:8443/org/app.git#abc",
			secret:      "GIT_AUTH_HEADER.git.example.com:8443",
			wantHeader:  header,
		},
		{
			name:        "BuildKit builds when the ping is refused",
			remote:      remote,
			credentials: credentials,
			pingErr:     errors.New("403 Forbidden"),
			wantContext: remote,
			secret:      "GIT_AUTH_HEADER.github.com",
			wantHeader:  header,
		},
	}

	for _, tt := range sessionTests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			daemon, err := session.NewManager()
			require.NoError(t, err)

			dial := sessionTest.TestStream(daemon.HandleConn)

			api := mockContainer.NewMockAPIClient(t)
			api.EXPECT().Ping(mock.Anything, dockerClient.PingOptions{}).
				RunAndReturn(func(context.Context, dockerClient.PingOptions) (dockerClient.PingResult, error) {
					if tt.pingErr != nil {
						return dockerClient.PingResult{}, tt.pingErr
					}

					return dockerClient.PingResult{BuilderVersion: build.BuilderBuildKit}, nil
				}).Once()
			api.EXPECT().DaemonHost().Return("unix:///var/run/docker.sock").Once()
			api.EXPECT().DialHijack(mock.Anything, sessionURL, "h2c", mock.Anything).RunAndReturn(
				func(ctx context.Context, _, proto string, meta map[string][]string) (net.Conn, error) {
					return dial(ctx, proto, meta)
				},
			).Once()

			var (
				options     dockerClient.ImageBuildOptions
				gotHeader   []byte
				secretErr   error
				registryErr error
			)

			api.EXPECT().ImageBuild(mock.Anything, http.NoBody, mock.Anything).RunAndReturn(
				func(ctx context.Context, _ io.Reader, got dockerClient.ImageBuildOptions) (dockerClient.ImageBuildResult, error) {
					options = got

					caller, err := daemon.Get(ctx, got.SessionID, false)
					if err != nil {
						return dockerClient.ImageBuildResult{}, err
					}

					gotHeader, secretErr = secrets.GetSecret(ctx, caller, tt.secret)

					// BuildKit asks for credentials before it pulls a base image.
					// Without a session, the answer is an error that fails the build.
					group := session.NewGroup(got.SessionID)
					_, _, _, registryErr = sessionAuth.CredentialsFunc(ctx, daemon, group)("registry-1.docker.io")

					return dockerClient.ImageBuildResult{Body: io.NopCloser(strings.NewReader(stream))}, nil
				},
			).Once()

			// The fake daemon waits for a session that never opens until ctx ends.
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()

			id, err := BuildFromGit(newTestLogger(t), ctx, api, tt.remote, tt.credentials, "", []string{"app:latest"})
			require.NoError(t, err)
			assert.Equal(t, container.ImageID("sha256:built"), id)
			assert.Equal(t, build.BuilderBuildKit, options.Version)
			assert.Equal(t, tt.wantContext, options.RemoteContext)
			require.NoError(t, registryErr)

			if tt.wantHeader == "" {
				require.ErrorIs(t, secretErr, secrets.ErrNotFound)
			} else {
				require.NoError(t, secretErr)
			}

			assert.Equal(t, tt.wantHeader, string(gotHeader))
		})
	}

	errBuild := errors.New("no space left on device")
	errRefused := fmt.Errorf("unable to upgrade to h2c, received 504: %w", context.DeadlineExceeded)

	t.Run("a refused session does not stop a build that finishes without it", func(t *testing.T) {
		t.Parallel()

		synctest.Test(t, func(t *testing.T) {
			api := mockContainer.NewMockAPIClient(t)
			expectRefusedSession(api, errRefused)
			api.EXPECT().ImageBuild(mock.Anything, http.NoBody, mock.Anything).RunAndReturn(
				func(ctx context.Context, _ io.Reader, _ dockerClient.ImageBuildOptions) (dockerClient.ImageBuildResult, error) {
					// The refusal arrives while the build runs.
					synctest.Wait()

					return dockerClient.ImageBuildResult{Body: io.NopCloser(strings.NewReader(stream))}, ctx.Err()
				},
			).Once()

			id, err := BuildFromGit(newTestLogger(t), t.Context(), api, remote, nil, "", []string{"app:latest"})
			require.NoError(t, err)
			assert.Equal(t, container.ImageID("sha256:built"), id)
		})
	})

	t.Run("a failed build reports why its session was refused", func(t *testing.T) {
		t.Parallel()

		api := mockContainer.NewMockAPIClient(t)
		expectRefusedSession(api, errRefused)
		api.EXPECT().ImageBuild(mock.Anything, http.NoBody, mock.Anything).
			Return(dockerClient.ImageBuildResult{}, errBuild).Once()

		_, err := BuildFromGit(newTestLogger(t), t.Context(), api, remote, credentials, "", []string{"app:latest"})
		require.ErrorIs(t, err, errBuild)
		require.ErrorContains(t, err, "build session failed: failed to dial gRPC: unable to upgrade to h2c, received 504")
		// A timeout in the error chain would mark the build itself as timed out.
		require.NotErrorIs(t, err, context.DeadlineExceeded)
	})

	stalledTests := []struct {
		name string
		// buildErr is the error of the build request, or nil for a finished build.
		buildErr error
		wantID   container.ImageID
	}{
		{
			name:     "a failed build does not wait for a stalled session",
			buildErr: errBuild,
		},
		{
			name:   "a finished build does not wait for a stalled session",
			wantID: "sha256:built",
		},
	}

	for _, tt := range stalledTests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			dialing := make(chan struct{})

			api := mockContainer.NewMockAPIClient(t)
			expectBuilder(api, build.BuilderBuildKit)
			api.EXPECT().DaemonHost().Return("unix:///var/run/docker.sock").Once()
			api.EXPECT().DialHijack(mock.Anything, sessionURL, "h2c", mock.Anything).RunAndReturn(
				func(ctx context.Context, _, _ string, _ map[string][]string) (net.Conn, error) {
					close(dialing)
					<-ctx.Done()

					return nil, ctx.Err()
				},
			).Once()
			api.EXPECT().ImageBuild(mock.Anything, http.NoBody, mock.Anything).RunAndReturn(
				func(context.Context, io.Reader, dockerClient.ImageBuildOptions) (dockerClient.ImageBuildResult, error) {
					<-dialing

					return dockerClient.ImageBuildResult{Body: io.NopCloser(strings.NewReader(stream))}, tt.buildErr
				},
			).Once()

			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()

			id, err := BuildFromGit(newTestLogger(t), ctx, api, remote, credentials, "", []string{"app:latest"})
			require.ErrorIs(t, err, tt.buildErr)
			require.NoError(t, ctx.Err())
			assert.Equal(t, tt.wantID, id)
		})
	}
}

// TestBuildFromGit_proxy verifies that the ping, the build and the session all
// use the HTTP host and the path of the configured Docker host. A proxy in front
// of the daemon can route by either one.
func TestBuildFromGit_proxy(t *testing.T) {
	t.Parallel()

	var (
		mu    sync.Mutex
		hosts = map[string]string{}
	)

	sessionAsked := make(chan struct{})

	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hosts[r.URL.Path] = r.Host
		mu.Unlock()

		switch r.URL.Path {
		case "/docker/_ping":
			w.Header().Set("Builder-Version", string(build.BuilderBuildKit))
		case "/docker/session":
			close(sessionAsked)
			w.WriteHeader(http.StatusForbidden)
		case "/docker/v1.51/build":
			select {
			case <-sessionAsked:
				_, _ = io.WriteString(w, `{"aux":{"ID":"sha256:built"}}`)
			case <-r.Context().Done():
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(proxy.Close)

	address := proxy.Listener.Addr().String()

	api, err := dockerClient.New(
		dockerClient.WithHost("tcp://"+address+"/docker"),
		dockerClient.WithAPIVersion("1.51"),
	)
	require.NoError(t, err)

	// The build waits for the session, so a session with a wrong path ends here.
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	id, err := BuildFromGit(newTestLogger(t), ctx, api, "https://github.com/org/app.git#abc", nil, "", []string{"app:latest"})
	require.NoError(t, err)
	assert.Equal(t, container.ImageID("sha256:built"), id)

	mu.Lock()
	defer mu.Unlock()

	assert.Equal(t, map[string]string{
		"/docker/_ping":       address,
		"/docker/session":     address,
		"/docker/v1.51/build": address,
	}, hosts)
}

// expectBuilder expects one ping and answers it with the builder the daemon
// recommends.
//
// Parameters:
//   - api: Docker API mock.
//   - version: Recommended builder, or empty for none.
func expectBuilder(api *mockContainer.MockAPIClient, version build.BuilderVersion) {
	api.EXPECT().Ping(mock.Anything, dockerClient.PingOptions{}).
		Return(dockerClient.PingResult{BuilderVersion: version}, nil).Once()
}

// expectRefusedSession expects one BuildKit build whose session is refused.
//
// Parameters:
//   - api: Docker API mock.
//   - err: Error to answer the session connection with.
func expectRefusedSession(api *mockContainer.MockAPIClient, err error) {
	expectBuilder(api, build.BuilderBuildKit)
	api.EXPECT().DaemonHost().Return("unix:///var/run/docker.sock").Once()
	api.EXPECT().DialHijack(mock.Anything, sessionURL, "h2c", mock.Anything).Return(nil, err).Once()
}

// expectBuild expects one build of app:latest on the builder the daemon
// recommends, without a session.
//
// Parameters:
//   - api: Docker API mock.
//   - version: Recommended builder, or empty for none.
//   - remote: Context URL that the daemon must get.
//   - body: Build stream to answer with.
//   - err: Error to answer the request with, or nil.
func expectBuild(api *mockContainer.MockAPIClient, version build.BuilderVersion, remote, body string, err error) {
	expectBuilder(api, version)
	api.EXPECT().ImageBuild(mock.Anything, http.NoBody, dockerClient.ImageBuildOptions{
		RemoteContext: remote,
		Tags:          []string{"app:latest"},
		Remove:        true,
		Dockerfile:    provenance.DefaultDockerfile,
		Version:       version,
	}).Return(dockerClient.ImageBuildResult{Body: io.NopCloser(strings.NewReader(body))}, err).Once()
}
