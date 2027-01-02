package apply

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/docker/compose/v5/pkg/api"
	"github.com/docker/compose/v5/pkg/compose"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	composeTypes "github.com/compose-spec/compose-go/v2/types"
	cerrdefs "github.com/containerd/errdefs"
	dockerContainer "github.com/moby/moby/api/types/container"
	dockerClient "github.com/moby/moby/client"

	mockCompose "github.com/nicholas-fedor/watchtower/internal/compose/apply/mocks"
	composeProject "github.com/nicholas-fedor/watchtower/internal/compose/project"
	"github.com/nicholas-fedor/watchtower/internal/container"
	mockContainer "github.com/nicholas-fedor/watchtower/internal/container/mocks"
	dockerConfig "github.com/nicholas-fedor/watchtower/internal/settings/config/docker"
	"github.com/nicholas-fedor/watchtower/internal/testutil/httpstub"
)

// TestInjectLabels verifies that labels are merged onto the named service only,
// that no labels leave the project unchanged, and that a nil project is an
// error.
func TestInjectLabels(t *testing.T) {
	t.Parallel()

	t.Run("nil project", func(t *testing.T) {
		t.Parallel()

		_, err := injectLabels(nil, map[string]map[string]string{"api": {"k": "v"}})
		require.ErrorIs(t, err, errNilProject)
	})

	t.Run("empty labels returns the same project", func(t *testing.T) {
		t.Parallel()

		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "compose.yaml"), []byte("services:\n  api:\n    image: app\n"), 0o600))

		project, err := composeProject.Load(t.Context(), composeProject.ProjectRef{Dir: dir, Name: "p"})
		require.NoError(t, err)

		got, err := injectLabels(project, nil)
		require.NoError(t, err)
		assert.Equal(t, project, got)
	})

	t.Run("merges labels onto the named service only", func(t *testing.T) {
		t.Parallel()

		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "compose.yaml"), []byte(`
services:
  api:
    build: ./api
    labels:
      keep: "yes"
  db:
    image: postgres:16
`), 0o600))

		project, err := composeProject.Load(t.Context(), composeProject.ProjectRef{Dir: dir, Name: "p"})
		require.NoError(t, err)

		got, err := injectLabels(project, map[string]map[string]string{
			"api": {
				"com.centurylinklabs.watchtower.git-last-commit": "abc",
			},
		})
		require.NoError(t, err)

		api, err := got.GetService("api")
		require.NoError(t, err)
		assert.Equal(t, "yes", api.Labels["keep"])
		assert.Equal(t, "abc", api.Labels["com.centurylinklabs.watchtower.git-last-commit"])

		db, err := got.GetService("db")
		require.NoError(t, err)
		assert.Empty(t, db.Labels["com.centurylinklabs.watchtower.git-last-commit"])
	})
}

// TestAppliedImageID verifies that a container's image ID comes from the
// Compose image summary for the container, or from the container's image when
// that is an ID.
func TestAppliedImageID(t *testing.T) {
	t.Parallel()

	summary := api.ContainerSummary{Name: "webstack-api-1", Image: "webstack-api:latest"}
	assert.Empty(t, appliedImageID(summary, nil))
	assert.Empty(t, appliedImageID(summary, map[string]api.ImageSummary{}))
	assert.Equal(t, container.ImageID("sha256:abc"), appliedImageID(
		summary,
		map[string]api.ImageSummary{"webstack-api-1": {ID: "sha256:abc"}},
	))
	assert.Equal(
		t,
		container.ImageID("sha256:fromps"),
		appliedImageID(api.ContainerSummary{Name: "x", Image: "sha256:fromps"}, nil),
	)
}

// TestClient_newDockerCLI checks that the Docker CLI Compose uses connects over
// TLS to the host the Docker settings name, through an API client built from
// those settings, so that with TLS verification off it needs no CA file. It sets
// environment variables, so it does not run in parallel.
func TestClient_newDockerCLI(t *testing.T) {
	// Keep docker/cli away from the real Docker configuration and context. It
	// reads DOCKER_CONFIG once per process, so the directory spans every case.
	t.Setenv("DOCKER_CONFIG", t.TempDir())

	tests := []struct {
		name string
		// keepCA reports whether ca.pem stays in the certificate path.
		keepCA    bool
		tlsVerify bool
	}{
		{name: "verified TLS", keepCA: true, tlsVerify: true},
		{name: "unverified TLS without a CA file", keepCA: false, tlsVerify: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for _, name := range []string{"DOCKER_HOST", "DOCKER_CONTEXT", "DOCKER_API_VERSION", "DOCKER_TLS", "DOCKER_TLS_VERIFY", "DOCKER_CERT_PATH"} {
				t.Setenv(name, "")
				require.NoError(t, os.Unsetenv(name))
			}

			server := httpstub.NewTLS(t)
			server.AllowUnhandledRequests()

			for _, method := range []string{http.MethodHead, http.MethodGet} {
				server.RouteToHandler(method, httpstub.Path("/_ping"),
					httpstub.RespondWith(http.StatusOK, "", http.Header{"Api-Version": []string{"1.45"}}))
			}

			certPath := server.WriteDockerCerts(t)
			if !tt.keepCA {
				require.NoError(t, os.Remove(filepath.Join(certPath, "ca.pem")))
			}

			client := NewClient(dockerConfig.Docker{
				Host:       "tcp://" + server.Addr(),
				APIVersion: "",
				CertPath:   certPath,
				TLSVerify:  tt.tlsVerify,
			})

			dockerCLI, err := client.newDockerCLI()
			require.NoError(t, err)

			_, err = dockerCLI.Client().Ping(t.Context(), dockerClient.PingOptions{})
			require.NoError(t, err)

			requests := server.ReceivedRequests()
			require.NotEmpty(t, requests)

			for _, request := range requests {
				assert.NotNil(t, request.TLS, "the ping is sent over TLS")
			}

			// The Compose service and its API client are created once and reused.
			service, engine, err := client.composeService()
			require.NoError(t, err)
			require.NotNil(t, engine)

			again, againEngine, err := client.composeService()
			require.NoError(t, err)
			assert.Same(t, service, again)
			assert.Same(t, engine, againEngine)
		})
	}
}

// TestClient_newDockerCLI_apiVersion checks which API version the Docker CLI
// Compose uses sends its requests with. A configured version newer than the
// daemon's falls back to the daemon's version, as the container client does. The
// fallback comes from the Docker CLI's own startup ping, which negotiates even a
// fixed version. A Docker CLI update that stops doing that fails this test. It
// sets environment variables, so it does not run in parallel.
func TestClient_newDockerCLI_apiVersion(t *testing.T) {
	// Keep docker/cli away from the real Docker configuration and context. It
	// reads DOCKER_CONFIG once per process, so the directory spans every case.
	t.Setenv("DOCKER_CONFIG", t.TempDir())

	const daemonVersion = "1.44"

	tests := []struct {
		name string
		// apiVersion is the configured API version, empty for negotiation.
		apiVersion string
		wantPath   string
	}{
		{name: "configured version newer than the daemon's", apiVersion: "1.47", wantPath: "/v1.44/containers/json"},
		{name: "configured version the daemon supports", apiVersion: "1.41", wantPath: "/v1.41/containers/json"},
		{name: "no configured version", apiVersion: "", wantPath: "/v1.44/containers/json"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for _, name := range []string{"DOCKER_HOST", "DOCKER_CONTEXT", "DOCKER_API_VERSION", "DOCKER_TLS", "DOCKER_TLS_VERIFY", "DOCKER_CERT_PATH"} {
				t.Setenv(name, "")
				require.NoError(t, os.Unsetenv(name))
			}

			server := httpstub.New(t)
			server.AllowUnhandledRequests()

			for _, method := range []string{http.MethodHead, http.MethodGet} {
				server.RouteToHandler(method, httpstub.Path("/_ping"),
					httpstub.RespondWith(http.StatusOK, "", http.Header{"Api-Version": []string{daemonVersion}}))
			}

			server.RouteToHandler(http.MethodGet, httpstub.Path(tt.wantPath),
				httpstub.RespondWith(http.StatusOK, "[]", http.Header{"Content-Type": []string{"application/json"}}))

			client := NewClient(dockerConfig.Docker{
				Host:       "tcp://" + server.Addr(),
				APIVersion: tt.apiVersion,
				CertPath:   "",
				TLSVerify:  false,
			})

			dockerCLI, err := client.newDockerCLI()
			require.NoError(t, err)

			_, err = dockerCLI.Client().ContainerList(t.Context(), dockerClient.ContainerListOptions{})
			require.NoError(t, err, "the listing is sent to %s", tt.wantPath)
		})
	}
}

// TestClient_newDockerCLI_errors checks that settings the Docker CLI cannot
// connect with return an error instead of a Docker CLI, and that the Compose
// service passes the error on.
func TestClient_newDockerCLI_errors(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		settings func(t *testing.T) dockerConfig.Docker
		wantErr  string
	}{
		{
			name: "missing certificate files",
			settings: func(t *testing.T) dockerConfig.Docker {
				t.Helper()

				return dockerConfig.Docker{
					Host:       "tcp://docker.example.com:2376",
					APIVersion: "",
					CertPath:   t.TempDir(),
					TLSVerify:  true,
				}
			},
			wantErr: "configure TLS",
		},
		{
			name: "unparsable host",
			settings: func(*testing.T) dockerConfig.Docker {
				return dockerConfig.Docker{Host: "docker.example.com", APIVersion: "", CertPath: "", TLSVerify: false}
			},
			wantErr: "unable to parse docker host",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			client := NewClient(tt.settings(t))

			dockerCLI, err := client.newDockerCLI()
			require.ErrorContains(t, err, tt.wantErr)
			assert.Nil(t, dockerCLI)

			service, engine, err := client.composeService()
			require.ErrorContains(t, err, tt.wantErr)
			assert.Nil(t, service)
			assert.Nil(t, engine)
		})
	}
}

// TestExportConnection checks that the DOCKER_* connection variables follow
// the Docker settings, and that an empty or false setting unsets its variable
// rather than leaving the environment's value in place. It sets environment
// variables, so it does not run in parallel.
func TestExportConnection(t *testing.T) {
	t.Setenv("DOCKER_HOST", "tcp://old.example.com:2375")
	t.Setenv("DOCKER_TLS", "1")
	t.Setenv("DOCKER_TLS_VERIFY", "0")
	t.Setenv("DOCKER_API_VERSION", "1.41")
	t.Setenv("DOCKER_CERT_PATH", "/old/certs")

	require.NoError(t, ExportConnection(dockerConfig.Docker{
		Host:       "tcp://docker.example.com:2376",
		TLSVerify:  true,
		APIVersion: "1.47",
		CertPath:   "/certs",
	}))
	assert.Equal(t, "tcp://docker.example.com:2376", os.Getenv("DOCKER_HOST"))
	assert.Equal(t, "1", os.Getenv("DOCKER_TLS"))
	assert.Equal(t, "1", os.Getenv("DOCKER_TLS_VERIFY"))
	assert.Equal(t, "1.47", os.Getenv("DOCKER_API_VERSION"))
	assert.Equal(t, "/certs", os.Getenv("DOCKER_CERT_PATH"))

	require.NoError(t, ExportConnection(dockerConfig.Docker{}))

	for _, name := range []string{"DOCKER_HOST", "DOCKER_TLS", "DOCKER_TLS_VERIFY", "DOCKER_API_VERSION", "DOCKER_CERT_PATH"} {
		value, ok := os.LookupEnv(name)
		assert.False(t, ok, "%s is set to %q", name, value)
	}
}

// TestClientApplyScopesProject verifies that applying a service scopes the project to that service and its dependencies.
func TestClientApplyScopesProject(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "compose.yaml"), []byte(`
services:
  app:
    image: app
    depends_on:
      - db
  db:
    image: db
  cache:
    image: cache
`), 0o600))

	upProject, upOptions, report := applyUp(t, Request{
		Ref:      composeProject.ProjectRef{Dir: dir, Name: "project"},
		Services: []string{"app"},
	})
	assert.Equal(t, "project", report.Project)
	assert.ElementsMatch(t, []string{"app", "db"}, report.Services)
	assert.Equal(t, []Container{
		{Project: "project", Service: "app", Name: "project-app-1", ID: "app-id"},
		{Project: "project", Service: "db", Name: "project-db-1", ID: "db-id"},
	}, report.Containers, "the result includes the dependency, which the apply can start")

	assert.ElementsMatch(t, []string{"app", "db"}, upProject.ServiceNames())
	assert.NotContains(t, upProject.ServiceNames(), "cache")
	assert.Equal(t, []string{"app"}, upOptions.Create.Services)
	assert.Equal(t, api.RecreateNever, upOptions.Create.RecreateDependencies)
	assert.Empty(t, upOptions.Start.Services)
}

// TestClientApplyLeavesOutJobs verifies that Apply passes Compose a project
// without the file's jobs, scheduled, manual and profile-disabled alike, so
// compose up neither requires the engine's jobs extension nor registers jobs.
func TestClientApplyLeavesOutJobs(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "compose.yaml"), []byte(`
services:
  app:
    image: app
jobs:
  backup:
    image: backup
    triggers:
      schedule:
        - cron: "0 3 * * *"
  migrate:
    image: migrate
    triggers:
      manual: true
  report:
    image: report
    profiles: [reports]
    triggers:
      schedule:
        - cron: "0 4 * * *"
`), 0o600))

	ref := composeProject.ProjectRef{Dir: dir, Name: "project"}

	loaded, err := composeProject.Load(t.Context(), ref)
	require.NoError(t, err)
	require.ElementsMatch(t, []string{"backup", "migrate"}, slices.Collect(maps.Keys(loaded.Jobs)))
	require.Contains(t, loaded.DisabledJobs, "report")

	upProject, _, _ := applyUp(t, Request{Ref: ref, Services: []string{"app"}})
	assert.Equal(t, []string{"app"}, upProject.ServiceNames())
	assert.Empty(t, upProject.Jobs)
	assert.Empty(t, upProject.DisabledJobs)
}

// TestClientApplyForcesBuilds verifies that compose up receives the build pull
// policy for each applied service with a build section, even one whose file
// sets another policy, so Compose rebuilds images that already exist locally.
// Dependencies keep the policy their file sets whether or not they have a build
// section.
func TestClientApplyForcesBuilds(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "compose.yaml"), []byte(`
services:
  app:
    build: .
    depends_on:
      - worker
      - db
  api:
    image: registry.example.com/api:dev
    build: .
    pull_policy: missing
  worker:
    image: registry.example.com/worker:dev
    build: .
    pull_policy: missing
  db:
    image: postgres:18
    pull_policy: always
`), 0o600))

	upProject, _, _ := applyUp(t, Request{
		Ref:      composeProject.ProjectRef{Dir: dir, Name: "project"},
		Services: []string{"app", "api"},
	})

	for name, want := range map[string]string{
		"app":    composeTypes.PullPolicyBuild,
		"api":    composeTypes.PullPolicyBuild,
		"worker": composeTypes.PullPolicyMissing,
		"db":     composeTypes.PullPolicyAlways,
	} {
		got, err := upProject.GetService(name)
		require.NoError(t, err)
		assert.Equal(t, want, got.PullPolicy, name)
	}
}

// TestClientApplyBuildsSharedImagesOnce verifies which services an apply builds.
// Services with the same image name, platform, and build settings get one build,
// always by the first of them in the file by name. That one builds even when the
// apply leaves it out, as a retry does with a stopped service. Any difference
// keeps the builds apart.
func TestClientApplyBuildsSharedImagesOnce(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "compose.yaml"), []byte(`
services:
  api:
    image: registry.example.com/app:dev
    build: .
  web:
    image: registry.example.com/app:dev
    build: .
  worker:
    image: registry.example.com/app:dev
    build: .
  args:
    image: registry.example.com/app:dev
    build:
      context: .
      args:
        MODE: args
  platform:
    image: registry.example.com/app:dev
    platform: linux/arm64
    build: .
  named:
    image: registry.example.com/named:dev
    build: .
  unnamed:
    build: .
  backend:
    image: registry.example.com/backend:dev
    build: .
  frontend:
    image: registry.example.com/backend:dev
    build: .
    depends_on:
      - backend
  database:
    image: postgres:18
`), 0o600))

	tests := []struct {
		name     string
		services []string
		want     []string
	}{
		{
			name:     "all services of a shared image",
			services: []string{"worker", "web", "api"},
			want:     []string{"api"},
		},
		{
			name:     "without the service that builds the shared image",
			services: []string{"web", "worker"},
			want:     []string{"api"},
		},
		{
			name:     "other build settings or another platform",
			services: []string{"args", "platform", "web"},
			want:     []string{"api", "args", "platform"},
		},
		{
			name:     "other image names",
			services: []string{"named", "unnamed", "web"},
			want:     []string{"api", "named", "unnamed"},
		},
		{
			name:     "a dependency builds the shared image",
			services: []string{"frontend"},
			want:     []string{"backend"},
		},
		{
			name:     "a service without a build section",
			services: []string{"database"},
			want:     []string{"database"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			project, options, _ := applyUp(t, Request{
				Ref:      composeProject.ProjectRef{Dir: dir, Name: "project"},
				Services: tt.services,
			})
			assert.Equal(t, tt.want, options.Create.Build.Services)
			assert.ElementsMatch(t, tt.services, options.Create.Services)

			// Compose skips the build of an image that exists locally unless the
			// building service has the build pull policy. The policy also keeps
			// Compose from pulling the image of a service that shares the build.
			all := project.AllServices()
			for _, name := range slices.Concat(tt.services, tt.want) {
				if all[name].Build != nil {
					assert.Equal(t, composeTypes.PullPolicyBuild, all[name].PullPolicy, name)
				}
			}
		})
	}
}

// TestClientApplyBuildsSharedContextsOnce verifies what Compose builds when a
// service uses the image of another one as a build context. Compose adds the
// context's service to the build, which must not build a shared image again.
//
// A service of an inactive profile can build for the others, even when one of
// its dependencies belongs to another inactive profile.
func TestClientApplyBuildsSharedContextsOnce(t *testing.T) {
	// Without this, Compose asks the daemon whether it has BuildKit.
	t.Setenv("DOCKER_BUILDKIT", "1")

	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "compose.yaml"), []byte(`
services:
  a:
    image: registry.example.com/base:dev
    build: .
  b:
    image: registry.example.com/base:dev
    build: .
  c:
    image: registry.example.com/app:dev
    build:
      context: .
      additional_contexts:
        base: service:b
        files: ./files
  d:
    image: registry.example.com/nested:dev
    build:
      context: .
      additional_contexts:
        base: service:a
  e:
    image: registry.example.com/nested:dev
    build:
      context: .
      additional_contexts:
        base: service:b
  f:
    image: registry.example.com/last:dev
    build:
      context: .
      additional_contexts:
        nested: service:e
  tools:
    image: registry.example.com/tools:dev
    build: .
    profiles: [tools]
    depends_on:
      - cache
  cache:
    image: redis:8
    profiles: [cache]
  users:
    image: registry.example.com/tools:dev
    build: .
  web:
    image: registry.example.com/web:dev
    build:
      context: .
      additional_contexts:
        tools: service:users
`), 0o600))

	tests := []struct {
		name     string
		services []string
		want     []string
	}{
		{
			name:     "a context that shares its image",
			services: []string{"b", "c"},
			want:     []string{"a", "c"},
		},
		{
			name:     "a retry without the service of the context",
			services: []string{"c"},
			want:     []string{"a", "c"},
		},
		{
			name:     "contexts that share an image make two services equal",
			services: []string{"b", "d", "e", "f"},
			want:     []string{"a", "d", "f"},
		},
		{
			name:     "a service of an inactive profile builds the image",
			services: []string{"users"},
			want:     []string{"tools"},
		},
		{
			name:     "a service of an inactive profile builds the context",
			services: []string{"web"},
			want:     []string{"tools", "web"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := Request{Ref: composeProject.ProjectRef{Dir: dir, Name: "project"}, Services: tt.services}

			project, options, _ := applyUp(t, req)
			assert.Equal(t, tt.want, composeTargets(t, project, *options.Create.Build))

			var buildOptions api.BuildOptions

			service := mockCompose.NewMockCompose(t)
			service.EXPECT().Build(mock.Anything, mock.Anything, mock.Anything).
				RunAndReturn(func(_ context.Context, received *composeTypes.Project, options api.BuildOptions) error {
					project = received
					buildOptions = options

					return errors.New("stop after the build")
				}).Once()

			req.BuildOnly = true
			client := &Client{service: service, engine: mockContainer.NewMockAPIClient(t)}
			_, err := client.Apply(t.Context(), req)
			require.Error(t, err)
			assert.Equal(t, tt.want, composeTargets(t, project, buildOptions))
		})
	}
}

// TestClientApplyBuildOnlyReportsBuiltImages verifies that a build-only apply
// reports the image each service's tag names after the build. The containers
// keep running their old image, which compose images would report, so the
// test fails on any call to it. A tag that cannot be inspected leaves its
// service's image ID empty. A container of docker compose run isn't reported.
//
// The consumer service builds the image it shares with the worker, although the
// apply leaves it out. The worker still gets the ID of that image.
func TestClientApplyBuildOnlyReportsBuiltImages(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "compose.yaml"), []byte(`
services:
  app:
    build: .
  consumer:
    image: registry.example.com/worker:dev
    build: .
  worker:
    image: registry.example.com/worker:dev
    build: .
`), 0o600))

	tests := []struct {
		name       string
		inspected  dockerClient.ImageInspectResult
		inspectErr error
		wantImage  container.ImageID
	}{
		{
			name:       "inspected shared image",
			inspected:  dockerClient.ImageInspectResult{ID: "sha256:shared"},
			inspectErr: nil,
			wantImage:  "sha256:shared",
		},
		{
			name:       "failed inspection of the shared image",
			inspected:  dockerClient.ImageInspectResult{},
			inspectErr: errors.New("no such image"),
			wantImage:  "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			service := mockCompose.NewMockCompose(t)
			service.EXPECT().Build(mock.Anything, mock.Anything, mock.MatchedBy(func(options api.BuildOptions) bool {
				return slices.Equal(options.Services, []string{"app", "consumer"})
			})).Return(nil).Once()
			service.EXPECT().Ps(mock.Anything, "project", mock.Anything).
				Return([]api.ContainerSummary{
					{Service: "app", Name: "project-app-1", ID: "app-1", Image: "sha256:old"},
					{Service: "app", Name: "project-app-2", ID: "app-2", Image: "sha256:old"},
					{Service: "app", Name: "migrate", ID: "one-off", Labels: map[string]string{api.OneoffLabel: "True"}},
					{Service: "worker", Name: "project-worker-1", ID: "worker-1", Image: "sha256:old"},
				}, nil).Once()

			// The project and service names tag the image of a service without an image key.
			engine := mockContainer.NewMockAPIClient(t)
			engine.EXPECT().ImageInspect(mock.Anything, "project-app").
				Return(dockerClient.ImageInspectResult{ID: "sha256:built"}, nil).Once()
			engine.EXPECT().ImageInspect(mock.Anything, "registry.example.com/worker:dev").
				Return(tt.inspected, tt.inspectErr).Once()

			client := &Client{service: service, engine: engine}
			report, err := client.Apply(t.Context(), Request{
				Ref:       composeProject.ProjectRef{Dir: dir, Name: "project"},
				Services:  []string{"app", "worker"},
				BuildOnly: true,
			})
			require.NoError(t, err)
			assert.Equal(t, "project", report.Project)
			assert.Equal(t, []string{"app", "worker"}, report.Services)
			assert.Equal(t, []Container{
				{Project: "project", Service: "app", Name: "project-app-1", ID: "app-1", ImageID: "sha256:built"},
				{Project: "project", Service: "app", Name: "project-app-2", ID: "app-2", ImageID: "sha256:built"},
				{Project: "project", Service: "worker", Name: "project-worker-1", ID: "worker-1", ImageID: tt.wantImage},
			}, report.Containers)
		})
	}
}

// TestClientApplyReportsContainersAfterUp verifies that Apply returns the
// service containers that run after compose up, whichever way it ended. It
// leaves out a container of docker compose run.
//
// Compose may have replaced containers before the apply failed or a stop ended
// it. The listing runs even when the context passed to Apply has ended. A
// failed listing leaves the containers out and does not change the result. A
// failed inspection leaves out only what the inspection would have added.
func TestClientApplyReportsContainersAfterUp(t *testing.T) {
	t.Parallel()

	upFailed := errors.New("port is already allocated")
	listFailed := errors.New("daemon unavailable")
	finished := dockerContainer.State{Status: dockerContainer.StateExited}
	failed := dockerContainer.State{Status: dockerContainer.StateExited, ExitCode: 3}
	started := time.Date(2026, time.March, 4, 5, 6, 7, 0, time.UTC)

	// reported is the container that Apply reports, without its inspection.
	reported := []Container{{
		Project: "project", Service: "app", Name: "project-app-1", ID: "new-app", ImageID: "sha256:new", Running: true,
	}}

	// liveAndBounded matches a context that has a deadline and has not ended.
	liveAndBounded := mock.MatchedBy(func(ctx context.Context) bool {
		_, bounded := ctx.Deadline()

		return bounded && ctx.Err() == nil
	})

	for _, tt := range []struct {
		name    string
		upErr   error
		listErr error
		wantErr error
		want    []Container
		// paused makes the listing show the container as paused.
		paused bool
		// state is the container's state after a successful compose up.
		state dockerContainer.State
		// inspectErr is the error of every inspection.
		inspectErr error
		// canceled ends the context passed to Apply during compose up.
		canceled bool
	}{
		{name: "compose up fails", upErr: upFailed, wantErr: upFailed, want: reported},
		{name: "compose up fails on a paused container", upErr: upFailed, wantErr: upFailed, want: reported, paused: true},
		{name: "compose up fails after the context ends", upErr: upFailed, wantErr: upFailed, want: reported, canceled: true},
		{name: "compose up succeeds after the context ends", want: reported, canceled: true},
		{name: "compose up and the listing fail", upErr: upFailed, wantErr: upFailed, listErr: listFailed},
		{name: "compose up succeeds and the listing fails", state: finished, listErr: listFailed},
		{name: "compose up fails and the inspection too", upErr: upFailed, wantErr: upFailed, inspectErr: listFailed, want: reported},
		{name: "one-shot service finishes", state: finished, want: reported},
		{name: "one-shot service fails", state: failed, wantErr: errContainerExited, want: reported},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(dir, "compose.yaml"), []byte("services:\n  app:\n    build: .\n"), 0o600))

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			service := mockCompose.NewMockCompose(t)
			service.EXPECT().Ps(mock.Anything, "project", mock.Anything).Return(nil, nil).Once()
			service.EXPECT().Up(mock.Anything, mock.Anything, mock.Anything).
				RunAndReturn(func(context.Context, *composeTypes.Project, api.UpOptions) error {
					if tt.canceled {
						cancel()
					}

					return tt.upErr
				}).Once()

			listedState := dockerContainer.StateRunning
			if tt.paused {
				listedState = dockerContainer.StatePaused
			}

			service.EXPECT().Ps(liveAndBounded, "project", mock.Anything).
				Return([]api.ContainerSummary{
					{Service: "app", Name: "project-app-1", ID: "new-app", State: listedState},
					{
						Service: "app", Name: "migrate", ID: "one-off", State: dockerContainer.StateRunning,
						Labels: map[string]string{api.OneoffLabel: "True"},
					},
				}, tt.listErr).Once()
			service.EXPECT().Images(liveAndBounded, "project", mock.Anything).
				Return(map[string]api.ImageSummary{"project-app-1": {ID: "sha256:new"}}, nil).Maybe()

			// The state and the start time come from inspections of the same
			// container. The wait inspects it only after a successful compose up.
			tt.state.StartedAt = started.Format(time.RFC3339Nano)

			engine := mockContainer.NewMockAPIClient(t)
			engine.EXPECT().ContainerInspect(mock.Anything, "new-app", mock.Anything).
				Return(dockerClient.ContainerInspectResult{Container: dockerContainer.InspectResponse{State: &tt.state}}, tt.inspectErr).Maybe()

			if tt.upErr == nil {
				// The wait lists the containers on the context passed to
				// Apply, which has no deadline here.
				service.EXPECT().Ps(mock.Anything, "project", mock.Anything).
					Return([]api.ContainerSummary{{Service: "app", ID: "new-app"}}, nil).Once()
			}

			client := &Client{service: service, engine: engine}
			report, err := client.Apply(ctx, Request{
				Ref:      composeProject.ProjectRef{Dir: dir, Name: "project"},
				Services: []string{"app"},
			})
			require.ErrorIs(t, err, tt.wantErr)
			assert.Equal(t, tt.canceled && tt.upErr != nil, errors.Is(err, context.Canceled))

			for i := range report.Containers {
				if tt.inspectErr == nil {
					require.NotNil(t, report.Containers[i].Inspected)

					startedAt, _ := report.Containers[i].Inspected.StartedAt()
					assert.Equal(t, started, startedAt)

					report.Containers[i].Inspected = nil
				}
			}

			assert.Equal(t, tt.want, report.Containers)
			assert.Equal(t, tt.listErr == nil, slices.Equal([]string{"app"}, report.Services))
		})
	}
}

// TestClientApplyKeepsTheContextError verifies that the error of a failed
// compose build or compose ps includes the context's error when Compose hides
// it, as it does after killing a Buildx process. The error of a build that
// fails while the context is live has nothing added.
func TestClientApplyKeepsTheContextError(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name string
		// canceled ends the context passed to Apply before the call.
		canceled bool
		// buildErr is the error of compose build. A nil error lets compose ps
		// run, which then fails with psErr.
		buildErr error
		psErr    error
		want     string
	}{
		{
			name:     "build fails with a live context",
			buildErr: errors.New("failed to execute bake: signal: killed"),
			want:     "compose build: failed to execute bake: signal: killed",
		},
		{
			name:     "build fails with an ended context",
			canceled: true,
			buildErr: errors.New("failed to execute bake: signal: killed"),
			want:     "compose build: context canceled: failed to execute bake: signal: killed",
		},
		{
			name:     "ps fails with an ended context",
			canceled: true,
			psErr:    errors.New("terminated signal received"),
			want:     "compose ps: context canceled: terminated signal received",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(dir, "compose.yaml"), []byte("services:\n  app:\n    build: .\n"), 0o600))

			service := mockCompose.NewMockCompose(t)
			service.EXPECT().Build(mock.Anything, mock.Anything, mock.Anything).
				Return(tt.buildErr).Once()

			if tt.psErr != nil {
				service.EXPECT().Ps(mock.Anything, mock.Anything, mock.Anything).Return(nil, tt.psErr).Once()
			}

			ctx, cancel := context.WithCancel(t.Context())
			if tt.canceled {
				cancel()
			}

			defer cancel()

			client := &Client{service: service}
			_, err := client.Apply(ctx, Request{
				Ref:       composeProject.ProjectRef{Dir: dir, Name: "project"},
				Services:  []string{"app"},
				BuildOnly: true,
			})
			require.EqualError(t, err, tt.want)
			assert.Equal(t, tt.canceled, errors.Is(err, context.Canceled))
		})
	}
}

// TestClientApplyRepairsRecreations verifies what an apply does with a
// replacement that an interrupted compose up left under its temporary name. It
// finishes the removal of an old container that Docker failed to remove before
// it renames the replacement, and leaves unrelated containers alone. A
// replacement whose final name is taken keeps its temporary name. The apply ends
// before compose up when it can't list or repair the containers.
func TestClientApplyRepairsRecreations(t *testing.T) {
	t.Parallel()

	const leftover = "0123456789ab_project-app-1"

	replica := map[string]string{api.ProjectLabel: "project", api.ServiceLabel: "app", api.ContainerNumberLabel: "1"}

	// recreated labels a container as Compose does when it recreates one.
	recreated := maps.Clone(replica)
	recreated[api.ContainerReplaceLabel] = "app-1"

	otherService := maps.Clone(replica)
	otherService[api.ServiceLabel] = "db"

	oneOff := maps.Clone(replica)
	oneOff[api.OneoffLabel] = "True"

	stopped := errors.New("stop the apply after compose up")
	unavailable := errors.New("daemon unavailable")

	tests := []struct {
		name string
		// containers are the service's containers before the apply.
		containers []api.ContainerSummary
		// configured is the container name that the service configures, if any.
		configured string
		listErr    error
		// removes and renames are the IDs of the containers that the apply
		// removes and renames.
		removes   string
		renames   string
		removeErr error
		renameErr error
	}{
		{
			name: "old container still exists",
			containers: []api.ContainerSummary{
				{ID: "new", Name: leftover, State: dockerContainer.StateCreated, Labels: recreated},
				{ID: "old", Name: "project-app-1", State: dockerContainer.StateRunning, Labels: replica},
			},
			removes: "new",
		},
		{
			name: "old container still exists and the replacement has no replace label",
			containers: []api.ContainerSummary{
				{ID: "new", Name: leftover, State: dockerContainer.StateCreated, Labels: replica},
				{ID: "0123456789abcdef", Name: "project-app-1", State: dockerContainer.StateRunning, Labels: replica},
			},
			removes: "new",
		},
		{
			name: "old container still exists under another name",
			containers: []api.ContainerSummary{
				{ID: "new", Name: leftover, State: dockerContainer.StateCreated, Labels: recreated},
				{ID: "0123456789abcdef", Name: "app", State: dockerContainer.StateRunning},
			},
			removes: "new",
		},
		{
			name: "old container was recreated under another name",
			containers: []api.ContainerSummary{
				{ID: "new", Name: leftover, State: dockerContainer.StateCreated, Labels: recreated},
				{ID: "old", Name: "app", State: dockerContainer.StateRunning, Labels: replica},
			},
			removes: "new",
		},
		{
			name:       "old container is gone",
			containers: []api.ContainerSummary{{ID: "new", Name: leftover, State: dockerContainer.StateCreated, Labels: recreated}},
			renames:    "new",
		},
		{
			name: "old container couldn't be removed",
			containers: []api.ContainerSummary{
				{ID: "new", Name: leftover, State: dockerContainer.StateCreated, Labels: recreated},
				{ID: "0123456789abcdef", Name: "app", State: dockerContainer.StateDead, Labels: replica},
				{ID: "db", Name: "project-db-1", State: dockerContainer.StateDead, Labels: otherService},
			},
			removes: "0123456789abcdef",
			renames: "new",
		},
		{
			name: "old container couldn't be removed and has the final name",
			containers: []api.ContainerSummary{
				{ID: "new", Name: leftover, State: dockerContainer.StateCreated, Labels: recreated},
				{ID: "0123456789abcdef", Name: "project-app-1", State: dockerContainer.StateDead, Labels: replica},
			},
			removes: "0123456789abcdef",
			renames: "new",
		},
		{
			name: "container of another service couldn't be removed and has the final name",
			containers: []api.ContainerSummary{
				{ID: "new", Name: leftover, State: dockerContainer.StateCreated, Labels: recreated},
				{ID: "db", Name: "project-app-1", State: dockerContainer.StateDead, Labels: otherService},
			},
			removes: "db",
			renames: "new",
		},
		{
			name: "old container is gone by the time of its removal",
			containers: []api.ContainerSummary{
				{ID: "new", Name: leftover, State: dockerContainer.StateCreated, Labels: recreated},
				{ID: "old", Name: "project-app-1", State: dockerContainer.StateRemoving, Labels: replica},
			},
			removes:   "old",
			removeErr: cerrdefs.ErrNotFound,
			renames:   "new",
		},
		{
			name: "old container still can't be removed",
			containers: []api.ContainerSummary{
				{ID: "new", Name: leftover, State: dockerContainer.StateCreated, Labels: recreated},
				{ID: "old", Name: "project-app-1", State: dockerContainer.StateDead, Labels: replica},
			},
			removes:   "old",
			removeErr: unavailable,
		},
		{
			name: "another service has the final name",
			containers: []api.ContainerSummary{
				{ID: "new", Name: leftover, State: dockerContainer.StateCreated, Labels: recreated},
				{ID: "db", Name: "project-app-1", State: dockerContainer.StateRunning, Labels: otherService},
			},
			renames:   "new",
			renameErr: cerrdefs.ErrConflict,
		},
		{
			name: "container of docker compose run has the final name",
			containers: []api.ContainerSummary{
				{ID: "new", Name: leftover, State: dockerContainer.StateCreated, Labels: recreated},
				{ID: "one-off", Name: "project-app-1", State: dockerContainer.StateRunning, Labels: oneOff},
			},
			renames:   "new",
			renameErr: cerrdefs.ErrConflict,
		},
		{
			name:       "configured name that looks temporary",
			containers: []api.ContainerSummary{{ID: "app", Name: leftover, Service: "app", State: dockerContainer.StateRunning, Labels: replica}},
			configured: leftover,
		},
		{
			name: "running container with such a name",
			containers: []api.ContainerSummary{
				{ID: "other", Name: leftover, State: dockerContainer.StateRunning, Labels: recreated},
				{ID: "old", Name: "project-app-1", State: dockerContainer.StateRunning, Labels: replica},
			},
		},
		{
			name:       "container that Compose never recreated",
			containers: []api.ContainerSummary{{ID: "app", Name: leftover, State: dockerContainer.StateCreated}},
		},
		{
			name:    "listing fails",
			listErr: unavailable,
		},
		{
			name: "removal fails",
			containers: []api.ContainerSummary{
				{ID: "new", Name: leftover, State: dockerContainer.StateCreated, Labels: recreated},
				{ID: "old", Name: "project-app-1", State: dockerContainer.StateRunning, Labels: replica},
			},
			removes:   "new",
			removeErr: unavailable,
		},
		{
			name:       "rename fails",
			containers: []api.ContainerSummary{{ID: "new", Name: leftover, State: dockerContainer.StateCreated, Labels: recreated}},
			renames:    "new",
			renameErr:  unavailable,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()

			compose := "services:\n  db:\n    image: db\n  app:\n    build: .\n    depends_on: [db]\n"
			if tt.configured != "" {
				compose += "    container_name: " + tt.configured + "\n"
			}

			require.NoError(t, os.WriteFile(filepath.Join(dir, "compose.yaml"), []byte(compose), 0o600))

			// The listing includes the dependency, since compose up also starts it.
			service := mockCompose.NewMockCompose(t)
			service.EXPECT().Ps(mock.Anything, "project", mock.MatchedBy(func(options api.PsOptions) bool {
				return options.All && slices.Equal(options.Services, []string{"app", "db"})
			})).Return(tt.containers, tt.listErr).Once()

			// Any other call to Docker fails the test. A forced removal would
			// also remove a container that has started in the meantime.
			engine := mockContainer.NewMockAPIClient(t)
			if tt.removes != "" {
				engine.EXPECT().ContainerRemove(mock.Anything, tt.removes, dockerClient.ContainerRemoveOptions{}).
					Return(dockerClient.ContainerRemoveResult{}, tt.removeErr).Once()
			}

			if tt.renames != "" {
				engine.EXPECT().ContainerRename(mock.Anything, tt.renames, dockerClient.ContainerRenameOptions{NewName: "project-app-1"}).
					Return(dockerClient.ContainerRenameResult{}, tt.renameErr).Once()
			}

			wantErr := cmp.Or(tt.listErr, tt.removeErr, tt.renameErr, stopped)
			if cerrdefs.IsNotFound(wantErr) || cerrdefs.IsConflict(wantErr) {
				wantErr = stopped
			}

			if errors.Is(wantErr, stopped) {
				// The apply lists the containers again after a repair.
				if (tt.removes != "" || tt.renames != "") && !cerrdefs.IsConflict(tt.renameErr) {
					service.EXPECT().Ps(mock.Anything, "project", mock.Anything).Return(tt.containers, nil).Once()
				}

				service.EXPECT().Up(mock.Anything, mock.Anything, mock.Anything).Return(stopped).Once()
				service.EXPECT().Ps(mock.Anything, "project", mock.Anything).Return(nil, unavailable).Once()
			}

			client := &Client{service: service, engine: engine}
			_, err := client.Apply(t.Context(), Request{
				Ref:      composeProject.ProjectRef{Dir: dir, Name: "project"},
				Services: []string{"app"},
			})
			require.ErrorIs(t, err, wantErr)
		})
	}
}

// TestClientApplyRejoinsNamespaces verifies which services an apply restarts
// after compose up. A container that started before the one whose network it
// joins has lost that network. Comparing the start times also finds a container
// that an earlier apply failed to restart. The apply leaves such a container
// alone while a running container that Compose wouldn't restart with it uses its
// IPC or PID namespace.
func TestClientApplyRejoinsNamespaces(t *testing.T) {
	t.Parallel()

	const joined = "services:\n  app:\n    build: .\n    network_mode: service:vpn\n  vpn:\n    image: vpn\n"

	// service is one listed container, whose ID is the name of its service.
	type service struct {
		name string
		// joins sets the container's namespaces.
		joins dockerContainer.HostConfig
		// started is the second the container started in. Zero means that it
		// doesn't run.
		started int
		// oneOff marks a container of docker compose run.
		oneOff bool
	}

	joinsVPN := dockerContainer.HostConfig{NetworkMode: "container:vpn"}

	// listed returns a container that the session listed.
	listed := func(id string, running bool, joins dockerContainer.HostConfig) []*container.Container {
		return []*container.Container{container.NewContainer(nil, &dockerContainer.InspectResponse{
			ID: id, Name: "/" + id, State: &dockerContainer.State{Running: running}, HostConfig: &joins,
		}, nil)}
	}

	// ended stops the apply at the first call after the restart.
	ended := errors.New("stop the apply after the restart")
	failed := errors.New("another service failed to start")
	unavailable := errors.New("daemon unavailable")

	tests := []struct {
		name string
		// config is the Compose file.
		config string
		// applies names the services to apply, app by default.
		applies []string
		// services lists the containers after compose up. Nil means that the
		// apply doesn't list them, since no service joins another one's
		// namespaces.
		services []service
		upErr    error
		listErr  error
		// inspectErr is the error of inspecting the vpn container.
		inspectErr error
		restartErr error
		// canceled ends the context passed to Apply during compose up.
		canceled bool
		// keep names the service whose container must keep running, if any.
		keep container.ContainerID
		// listed holds the containers that the session listed.
		listed []*container.Container
		want   []string
	}{
		{
			name:     "joined container started later",
			config:   joined,
			services: []service{{name: "app", joins: joinsVPN, started: 1}, {name: "vpn", started: 2}},
			want:     []string{"app"},
		},
		{
			name:     "joined container started later in a failed compose up",
			config:   joined,
			services: []service{{name: "app", joins: joinsVPN, started: 1}, {name: "vpn", started: 2}},
			upErr:    failed,
			want:     []string{"app"},
		},
		{
			name:     "joined container started later in a canceled compose up",
			config:   joined,
			services: []service{{name: "app", joins: joinsVPN, started: 1}, {name: "vpn", started: 2}},
			canceled: true,
			want:     []string{"app"},
		},
		{
			name:   "IPC namespace",
			config: "services:\n  app:\n    build: .\n    ipc: service:vpn\n  vpn:\n    image: vpn\n",
			services: []service{
				{name: "app", joins: dockerContainer.HostConfig{IpcMode: "container:vpn"}, started: 1},
				{name: "vpn", started: 2},
			},
			want: []string{"app"},
		},
		{
			name:   "PID namespace",
			config: "services:\n  app:\n    build: .\n    pid: service:vpn\n  vpn:\n    image: vpn\n",
			services: []service{
				{name: "app", joins: dockerContainer.HostConfig{PidMode: "container:vpn"}, started: 1},
				{name: "vpn", started: 2},
			},
			want: []string{"app"},
		},
		{
			name: "chain that an earlier apply left halfway",
			config: "services:\n  app:\n    build: .\n    network_mode: service:proxy\n    depends_on: [proxy]\n" +
				"  proxy:\n    image: proxy\n    network_mode: service:vpn\n    depends_on: [vpn]\n  vpn:\n    image: vpn\n",
			services: []service{
				{name: "app", joins: dockerContainer.HostConfig{NetworkMode: "container:proxy"}, started: 1},
				{name: "proxy", joins: joinsVPN, started: 2},
				{name: "vpn", started: 3},
			},
			want: []string{"app", "proxy"},
		},
		{
			name:     "detached container must keep running",
			config:   joined,
			services: []service{{name: "app", joins: joinsVPN, started: 1}, {name: "vpn", started: 2}},
			keep:     "app",
		},
		{
			name:     "joined container must keep running",
			config:   joined,
			services: []service{{name: "app", joins: joinsVPN, started: 1}, {name: "vpn", started: 2}},
			keep:     "vpn",
			want:     []string{"app"},
		},
		{
			// The restart of proxy would restart app and then worker.
			name: "service that a restart includes must keep running",
			config: "services:\n  worker:\n    build: .\n    depends_on:\n      app: {condition: service_started, restart: true}\n" +
				"  app:\n    image: app\n    ipc: service:proxy\n  proxy:\n    image: proxy\n    network_mode: service:vpn\n" +
				"  other:\n    image: other\n    network_mode: service:vpn\n    depends_on: [vpn]\n  vpn:\n    image: vpn\n",
			applies: []string{"worker", "other"},
			services: []service{
				{name: "worker", started: 4},
				{name: "app", joins: dockerContainer.HostConfig{IpcMode: "container:proxy"}, started: 3},
				{name: "proxy", joins: joinsVPN, started: 1},
				{name: "other", joins: joinsVPN, started: 1},
				{name: "vpn", started: 2},
			},
			keep: "worker",
			want: []string{"other"},
		},
		{
			name: "dependent without a restart of its own must keep running",
			config: "services:\n  worker:\n    build: .\n    depends_on: [app]\n" +
				"  app:\n    image: app\n    network_mode: service:vpn\n  vpn:\n    image: vpn\n",
			applies:  []string{"worker"},
			services: []service{{name: "worker", started: 3}, {name: "app", joins: joinsVPN, started: 1}, {name: "vpn", started: 2}},
			keep:     "worker",
			want:     []string{"app"},
		},
		{
			name:     "container outside the project uses the IPC namespace",
			config:   joined,
			services: []service{{name: "app", joins: joinsVPN, started: 1}, {name: "vpn", started: 2}},
			listed:   listed("reader", true, dockerContainer.HostConfig{IpcMode: "container:app"}),
		},
		{
			name:     "container outside the project names it to use the PID namespace",
			config:   joined,
			services: []service{{name: "app", joins: joinsVPN, started: 1}, {name: "vpn", started: 2}},
			listed:   listed("debugger", true, dockerContainer.HostConfig{PidMode: "container:project-app-1"}),
		},
		{
			name:   "service that Compose restarts too and a container outside the project use the IPC namespace",
			config: joined + "  worker:\n    build: .\n    ipc: service:app\n",
			services: []service{
				{name: "app", joins: joinsVPN, started: 1},
				{name: "vpn", started: 2},
				{name: "worker", joins: dockerContainer.HostConfig{IpcMode: "container:app"}, started: 3},
			},
			applies: []string{"app", "worker"},
			listed:  listed("reader", true, dockerContainer.HostConfig{IpcMode: "container:app"}),
		},
		{
			name:     "stopped container outside the project uses the IPC namespace",
			config:   joined,
			services: []service{{name: "app", joins: joinsVPN, started: 1}, {name: "vpn", started: 2}},
			listed:   listed("reader", false, dockerContainer.HostConfig{IpcMode: "container:app"}),
			want:     []string{"app"},
		},
		{
			// The session rebinds this container after the apply.
			name:     "container outside the project uses the network",
			config:   joined,
			services: []service{{name: "app", joins: joinsVPN, started: 1}, {name: "vpn", started: 2}},
			listed:   listed("proxy", true, dockerContainer.HostConfig{NetworkMode: "container:app"}),
			want:     []string{"app"},
		},
		{
			name:   "container outside the project uses the PID namespace of a service that a restart includes",
			config: joined + "  worker:\n    build: .\n    pid: service:app\n",
			services: []service{
				{name: "app", joins: joinsVPN, started: 1},
				{name: "vpn", started: 2},
				{name: "worker", joins: dockerContainer.HostConfig{PidMode: "container:app"}, started: 3},
			},
			applies: []string{"app", "worker"},
			listed:  listed("debugger", true, dockerContainer.HostConfig{PidMode: "container:worker"}),
		},
		{
			name:   "service that Compose restarts too uses the IPC namespace",
			config: joined + "  worker:\n    build: .\n    ipc: service:app\n",
			services: []service{
				{name: "app", joins: joinsVPN, started: 1},
				{name: "vpn", started: 2},
				{name: "worker", joins: dockerContainer.HostConfig{IpcMode: "container:app"}, started: 3},
			},
			applies: []string{"app", "worker"},
			listed:  listed("worker", true, dockerContainer.HostConfig{IpcMode: "container:app"}),
			want:    []string{"app"},
		},
		{
			// Compose adds a dependency for ipc: service:app but not for
			// ipc: container:app.
			name:   "service that Compose doesn't restart uses the IPC namespace",
			config: joined + "  worker:\n    build: .\n    ipc: container:app\n",
			services: []service{
				{name: "app", joins: joinsVPN, started: 1},
				{name: "vpn", started: 2},
				{name: "worker", joins: dockerContainer.HostConfig{IpcMode: "container:app"}, started: 3},
			},
			applies: []string{"app", "worker"},
			listed:  listed("worker", true, dockerContainer.HostConfig{IpcMode: "container:app"}),
		},
		{
			name:   "container of docker compose run uses the IPC namespace",
			config: joined + "  worker:\n    build: .\n    ipc: service:app\n",
			services: []service{
				{name: "app", joins: joinsVPN, started: 1},
				{name: "vpn", started: 2},
				{name: "worker", joins: dockerContainer.HostConfig{IpcMode: "container:app"}, started: 3, oneOff: true},
			},
			applies: []string{"app", "worker"},
			listed:  listed("worker", true, dockerContainer.HostConfig{IpcMode: "container:app"}),
		},
		{
			name:       "restart fails",
			config:     joined,
			services:   []service{{name: "app", joins: joinsVPN, started: 1}, {name: "vpn", started: 2}},
			restartErr: unavailable,
			want:       []string{"app"},
		},
		{
			name:     "listing fails",
			config:   joined,
			services: []service{},
			listErr:  unavailable,
		},
		{
			name:       "inspection fails",
			config:     joined,
			services:   []service{{name: "vpn", started: 2}},
			inspectErr: unavailable,
		},
		{
			name:     "joined container started first",
			config:   joined,
			services: []service{{name: "app", joins: joinsVPN, started: 2}, {name: "vpn", started: 1}},
		},
		{
			name:     "joined container stopped",
			config:   joined,
			services: []service{{name: "app", joins: joinsVPN, started: 1}, {name: "vpn"}},
		},
		{
			name:     "joined container removed",
			config:   joined,
			services: []service{{name: "app", joins: dockerContainer.HostConfig{NetworkMode: "container:old"}, started: 1}, {name: "vpn", started: 2}},
		},
		{
			name:     "container of docker compose run",
			config:   joined,
			services: []service{{name: "app", joins: joinsVPN, started: 1, oneOff: true}, {name: "vpn", started: 2}},
		},
		{
			name:   "separate namespaces",
			config: "services:\n  app:\n    build: .\n    depends_on: [vpn]\n  vpn:\n    image: vpn\n",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(dir, "compose.yaml"), []byte(tt.config), 0o600))

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			live := mock.MatchedBy(func(ctx context.Context) bool { return ctx.Err() == nil })
			engine := mockContainer.NewMockAPIClient(t)
			compose := mockCompose.NewMockCompose(t)

			before := make([]api.ContainerSummary, 0, len(tt.services))
			for _, service := range tt.services {
				summary := api.ContainerSummary{
					ID: service.name, Name: "project-" + service.name + "-1", Service: service.name, State: dockerContainer.StateRunning,
				}
				if service.oneOff {
					summary.Labels = map[string]string{api.OneoffLabel: "True"}
				}

				before = append(before, summary)
			}

			compose.EXPECT().Ps(mock.Anything, "project", mock.Anything).Return(before, nil).Once()
			compose.EXPECT().Up(mock.Anything, mock.Anything, mock.Anything).
				RunAndReturn(func(context.Context, *composeTypes.Project, api.UpOptions) error {
					if tt.canceled {
						cancel()
					}

					return tt.upErr
				}).Once()

			if tt.services != nil {
				summaries := make([]api.ContainerSummary, 0, len(tt.services))

				for _, service := range tt.services {
					summary := api.ContainerSummary{ID: service.name, Service: service.name, State: dockerContainer.StateExited}
					if service.oneOff {
						summary.Labels = map[string]string{api.OneoffLabel: "True"}
					}

					if service.started > 0 {
						summary.State = dockerContainer.StateRunning
						inspected := inspectedRunning()
						inspected.Container.HostConfig = &service.joins
						inspected.Container.State.StartedAt = time.Unix(int64(service.started), 0).UTC().Format(time.RFC3339Nano)

						engine.EXPECT().ContainerInspect(live, service.name, mock.Anything).Return(inspected, tt.inspectErr).Maybe()
					}

					summaries = append(summaries, summary)
				}

				compose.EXPECT().Ps(live, "project", mock.Anything).Return(summaries, tt.listErr).Once()
			}

			// Any other restart fails the test. Compose restarts the services in
			// order only over depends_on entries with restart: true.
			if tt.want != nil {
				compose.EXPECT().Restart(live, "project", mock.Anything).
					RunAndReturn(func(_ context.Context, _ string, options api.RestartOptions) error {
						assert.Equal(t, tt.want, options.Services)

						for name, service := range options.Project.Services {
							for _, parent := range joinedNamespaces(&service, composeTypes.ServicePrefix) {
								assert.True(t, service.DependsOn[parent].Restart, "%s after %s", name, parent)
								assert.Equal(t, composeTypes.ServiceConditionStarted, service.DependsOn[parent].Condition)
							}
						}

						return tt.restartErr
					}).Once()
			}

			compose.EXPECT().Ps(mock.Anything, "project", mock.Anything).Return(nil, ended)

			applies := tt.applies
			if applies == nil {
				applies = []string{"app"}
			}

			client := &Client{service: compose, engine: engine}
			_, err := client.Apply(ctx, Request{
				Ref:         composeProject.ProjectRef{Dir: dir, Name: "project"},
				Services:    applies,
				KeepRunning: map[container.ContainerID]struct{}{tt.keep: {}},
				Listed:      tt.listed,
			})

			// A stop ends the wait for ready containers without an error.
			wantErr := cmp.Or(tt.upErr, tt.listErr, tt.inspectErr, tt.restartErr, ended)
			if tt.canceled {
				wantErr = nil
			}

			require.ErrorIs(t, err, wantErr)
		})
	}
}

// TestClientApplyBoundsRejoin verifies that an apply gives up a restart that
// hangs 2 minutes after its context ended. The error includes the context's
// error, which tells the session that its end cut the apply short.
func TestClientApplyBoundsRejoin(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "compose.yaml"),
		[]byte("services:\n  app:\n    build: .\n    network_mode: service:vpn\n  vpn:\n    image: vpn\n"), 0o600))

	synctest.Test(t, func(t *testing.T) {
		began := time.Now()

		ctx, cancel := context.WithTimeout(t.Context(), time.Hour)
		defer cancel()

		compose := mockCompose.NewMockCompose(t)
		compose.EXPECT().Up(mock.Anything, mock.Anything, mock.Anything).Return(nil).Once()
		compose.EXPECT().Ps(mock.Anything, "project", mock.Anything).Return([]api.ContainerSummary{
			{ID: "app", Service: "app", State: dockerContainer.StateRunning},
			{ID: "vpn", Service: "vpn", State: dockerContainer.StateRunning},
		}, nil)
		compose.EXPECT().Images(mock.Anything, "project", mock.Anything).Return(nil, nil).Once()
		compose.EXPECT().Restart(mock.Anything, "project", mock.Anything).
			RunAndReturn(func(ctx context.Context, _ string, _ api.RestartOptions) error {
				<-ctx.Done()

				return ctx.Err()
			}).Once()

		engine := mockContainer.NewMockAPIClient(t)

		for i, name := range []string{"app", "vpn"} {
			inspected := inspectedRunning()
			inspected.Container.HostConfig = &dockerContainer.HostConfig{}
			inspected.Container.State.StartedAt = time.Unix(int64(i+1), 0).UTC().Format(time.RFC3339Nano)

			if name == "app" {
				inspected.Container.HostConfig.NetworkMode = "container:vpn"
			}

			engine.EXPECT().ContainerInspect(mock.Anything, name, mock.Anything).Return(inspected, nil)
		}

		client := &Client{service: compose, engine: engine}
		_, err := client.Apply(ctx, Request{
			Ref:      composeProject.ProjectRef{Dir: dir, Name: "project"},
			Services: []string{"app"},
		})
		require.ErrorIs(t, err, context.DeadlineExceeded)
		assert.Equal(t, time.Hour+2*time.Minute, time.Since(began))
	})
}

// TestClientApplyRejectsInvalidRequests verifies that Client.Apply rejects invalid requests before invoking Compose.
func TestClientApplyRejectsInvalidRequests(t *testing.T) {
	t.Parallel()

	// The mock has no expectations, so any Compose call fails the test.
	client := &Client{service: mockCompose.NewMockCompose(t)}

	_, err := client.Apply(t.Context(), Request{
		Ref:      composeProject.ProjectRef{},
		Services: []string{"app"},
	})
	require.ErrorIs(t, err, composeProject.ErrEmptyProjectDir)

	_, err = client.Apply(t.Context(), Request{
		Ref:      composeProject.ProjectRef{Dir: t.TempDir()},
		Services: nil,
	})
	require.ErrorIs(t, err, errNoComposeServices)
}

// TestClientApplyStampsComposeIdentity verifies Apply sets the labels compose start filters on.
func TestClientApplyStampsComposeIdentity(t *testing.T) {
	t.Parallel()

	dir := writeIdentityComposeDir(t)

	t.Run("up", func(t *testing.T) {
		t.Parallel()

		upProject, upOptions, _ := applyUp(t, Request{
			Ref:      composeProject.ProjectRef{Dir: dir, Name: "jobs"},
			Services: []string{"api"},
			Labels: map[string]map[string]string{
				"api": {"com.centurylinklabs.watchtower.git-last-commit": "abc"},
			},
		})
		assert.False(t, upOptions.Start.Wait, "Compose's wait fails for a finished one-shot service")
		assert.Nil(t, upOptions.Start.Attach)
		assert.Equal(t, api.RecreateDiverged, upOptions.Create.Recreate)
		assertComposeIdentity(t, upProject, dir)

		apiService, err := upProject.GetService("api")
		require.NoError(t, err)
		assert.Equal(t, "yes", apiService.Labels["keep"])
		assert.Equal(t, "from-file", apiService.Labels[api.ProjectLabel])
		assert.Equal(t, "abc", apiService.Labels["com.centurylinklabs.watchtower.git-last-commit"])

		dbService, err := upProject.GetService("db")
		require.NoError(t, err)
		assert.Equal(t, "db", dbService.CustomLabels[api.ServiceLabel])
	})

	t.Run("build", func(t *testing.T) {
		t.Parallel()

		var built *composeTypes.Project

		// Without an Up expectation, a compose up fails the test.
		service := mockCompose.NewMockCompose(t)
		service.EXPECT().Build(mock.Anything, mock.Anything, mock.Anything).
			RunAndReturn(func(_ context.Context, project *composeTypes.Project, _ api.BuildOptions) error {
				built = project

				return nil
			}).Once()
		service.EXPECT().Ps(mock.Anything, "jobs", mock.Anything).Return([]api.ContainerSummary{}, nil).Once()

		engine := mockContainer.NewMockAPIClient(t)
		engine.EXPECT().ImageInspect(mock.Anything, "app").Return(dockerClient.ImageInspectResult{}, nil).Once()

		client := &Client{service: service, engine: engine}
		_, err := client.Apply(t.Context(), Request{
			Ref:       composeProject.ProjectRef{Dir: dir, Name: "jobs"},
			Services:  []string{"api"},
			BuildOnly: true,
		})
		require.NoError(t, err)
		assertComposeIdentity(t, built, dir)
	})
}

// TestStampComposeIdentity verifies identity labels are merged and an empty name is rejected.
func TestStampComposeIdentity(t *testing.T) {
	t.Parallel()

	t.Run("nil project", func(t *testing.T) {
		t.Parallel()

		_, err := stampComposeIdentity(nil)
		require.ErrorIs(t, err, errNilProject)
	})

	t.Run("empty name", func(t *testing.T) {
		t.Parallel()

		_, err := stampComposeIdentity(&composeTypes.Project{
			Services: composeTypes.Services{
				"api": {Name: "api", Image: "app"},
			},
		})
		require.ErrorIs(t, err, errEmptyProjectName)
	})

	t.Run("loaded project keeps other custom labels", func(t *testing.T) {
		t.Parallel()

		dir := writeIdentityComposeDir(t)
		project, err := composeProject.Load(t.Context(), composeProject.ProjectRef{Dir: dir, Name: "jobs"})
		require.NoError(t, err)

		service, err := project.GetService("api")
		require.NoError(t, err)

		service.CustomLabels = composeTypes.Labels{
			"keep-custom":   "yes",
			api.OneoffLabel: "True",
		}
		project.Services["api"] = service

		got, err := stampComposeIdentity(project)
		require.NoError(t, err)
		assertComposeIdentity(t, got, dir)

		stamped, err := got.GetService("api")
		require.NoError(t, err)
		assert.Equal(t, "yes", stamped.CustomLabels["keep-custom"])
		assert.Equal(t, "False", stamped.CustomLabels[api.OneoffLabel])

		original, err := project.GetService("api")
		require.NoError(t, err)
		assert.Equal(t, "True", original.CustomLabels[api.OneoffLabel])
		assert.Equal(t, "yes", original.CustomLabels["keep-custom"])
	})
}

// applyUp runs Client.Apply for req against a mocked compose up and returns
// what compose up received.
//
// Compose ps reports one running container for each service it lists, with a
// name and ID derived from the project and service. Compose images reports none.
//
// Parameters:
//   - t: Test that owns the mock and receives the failures.
//   - req: Apply request.
//
// Returns:
//   - *composeTypes.Project: Project passed to compose up.
//   - api.UpOptions: Options passed to compose up.
//   - Report: The report Apply returned.
func applyUp(t *testing.T, req Request) (*composeTypes.Project, api.UpOptions, Report) {
	t.Helper()

	var (
		upProject *composeTypes.Project
		upOptions api.UpOptions
	)

	service := mockCompose.NewMockCompose(t)
	service.EXPECT().Up(mock.Anything, mock.Anything, mock.Anything).
		RunAndReturn(func(_ context.Context, project *composeTypes.Project, options api.UpOptions) error {
			upProject = project
			upOptions = options

			return nil
		}).Once()
	service.EXPECT().Ps(mock.Anything, req.Ref.Name, mock.Anything).
		RunAndReturn(func(_ context.Context, projectName string, options api.PsOptions) ([]api.ContainerSummary, error) {
			summaries := make([]api.ContainerSummary, 0, len(options.Services))
			for _, name := range options.Services {
				summaries = append(summaries, api.ContainerSummary{
					Service: name,
					Name:    projectName + "-" + name + "-1",
					ID:      name + "-id",
				})
			}

			return summaries, nil
		}).Times(3)
	service.EXPECT().Images(mock.Anything, req.Ref.Name, mock.Anything).
		Return(map[string]api.ImageSummary{}, nil).Once()

	engine := mockContainer.NewMockAPIClient(t)
	engine.EXPECT().ContainerInspect(mock.Anything, mock.Anything, mock.Anything).
		Return(inspectedRunning(), nil)

	client := &Client{service: service, engine: engine}
	report, err := client.Apply(t.Context(), req)
	require.NoError(t, err)
	require.NotNil(t, upProject)

	return upProject, upOptions, report
}

// composeTargets returns the services that Compose builds when no image exists
// locally. Compose prints its build plan and doesn't connect to a daemon.
//
// Parameters:
//   - t: Test that receives the failures.
//   - project: Project passed to Compose.
//   - options: Build options passed to Compose.
//
// Returns:
//   - []string: Sorted service names.
func composeTargets(t *testing.T, project *composeTypes.Project, options api.BuildOptions) []string {
	t.Helper()

	dockerCLI, err := NewClient(dockerConfig.Docker{
		Host: "tcp://127.0.0.1:1", APIVersion: "", CertPath: "", TLSVerify: false,
	}).newDockerCLI()
	require.NoError(t, err)

	// Compose prints the plan after it has found the Buildx plugin. An empty file
	// is enough, because Compose accepts a plugin that doesn't run.
	plugins := t.TempDir()
	plugin := filepath.Join(plugins, "docker-buildx")

	if runtime.GOOS == "windows" {
		plugin += ".exe"
	}

	require.NoError(t, os.WriteFile(plugin, nil, 0o600))

	dockerCLI.ConfigFile().CLIPluginsExtraDirs = []string{plugins}

	var out bytes.Buffer

	service, err := compose.NewComposeService(dockerCLI, compose.WithStreams(&out, io.Discard, bytes.NewReader(nil)))
	require.NoError(t, err)

	options.Print = true
	require.NoError(t, service.Build(t.Context(), project, options))

	var plan struct {
		Group map[string]struct {
			Targets []string `json:"targets"`
		} `json:"group"`
	}
	require.NoError(t, json.Unmarshal(out.Bytes(), &plan), out.String())

	return slices.Sorted(slices.Values(plan.Group["default"].Targets))
}

// assertComposeIdentity checks the labels compose start uses to find service containers.
//
// Parameters:
//   - t: Test that receives the failures.
//   - project: Project whose services are checked.
//   - dir: Working directory the project must have.
func assertComposeIdentity(t *testing.T, project *composeTypes.Project, dir string) {
	t.Helper()

	require.NotNil(t, project)
	require.NotEmpty(t, project.ServiceNames())
	require.Equal(t, dir, project.WorkingDir)
	require.NotEmpty(t, project.Name)

	configFiles := strings.Join(project.ComposeFiles, ",")

	for _, serviceName := range project.ServiceNames() {
		service, err := project.GetService(serviceName)
		require.NoError(t, err)
		assert.Equal(t, "False", service.CustomLabels[api.OneoffLabel])
		assert.Equal(t, project.Name, service.CustomLabels[api.ProjectLabel])
		assert.Equal(t, serviceName, service.CustomLabels[api.ServiceLabel])
		assert.Equal(t, project.WorkingDir, service.CustomLabels[api.WorkingDirLabel])
		assert.Equal(t, api.ComposeVersion, service.CustomLabels[api.VersionLabel])
		assert.Equal(t, configFiles, service.CustomLabels[api.ConfigFilesLabel])
	}
}

// writeIdentityComposeDir writes a project whose file labels are not compose identity labels.
//
// Parameters:
//   - t: Test that owns the directory.
//
// Returns:
//   - string: Project directory path.
func writeIdentityComposeDir(t *testing.T) string {
	t.Helper()

	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "compose.yaml"), []byte(`
name: webstack
services:
  api:
    image: app
    depends_on:
      - db
    labels:
      keep: "yes"
      com.docker.compose.project: from-file
      com.docker.compose.service: from-file
  db:
    image: postgres:16
`), 0o600))

	return dir
}

// TestScopeComposeProjectRejectsMissingService verifies that selecting an unknown service returns an error.
func TestScopeComposeProjectRejectsMissingService(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "compose.yaml"), []byte("services:\n  app:\n    image: app\n"), 0o600))

	project, err := composeProject.Load(t.Context(), composeProject.ProjectRef{Dir: dir, Name: "project"})
	require.NoError(t, err)

	_, err = scopeComposeProject(project, []string{"missing"})
	require.Error(t, err)
	assert.ErrorContains(t, err, `no such service: missing`)
}

// TestScopeComposeProjectDropsUnusedNetworks verifies that a scoped project has
// the networks of the selected services, their dependencies, and their pre_start
// hooks. With any other network, compose up would try to replace a changed one
// that another service uses.
func TestScopeComposeProjectDropsUnusedNetworks(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "compose.yaml"), []byte(
		"services:\n  app:\n    image: app\n    networks: [frontend]\n    depends_on: [db]\n"+
			"    pre_start:\n      - command: [migrate]\n        networks: [admin]\n"+
			"  db:\n    image: db\n    networks: [backend]\n  other:\n    image: other\n    networks: [private]\n"+
			"networks:\n  admin: {}\n  frontend: {}\n  backend: {}\n  private: {}\n  unused: {}\n",
	), 0o600))

	project, err := composeProject.Load(t.Context(), composeProject.ProjectRef{Dir: dir, Name: "project"})
	require.NoError(t, err)

	scoped, err := scopeComposeProject(project, []string{"app"})
	require.NoError(t, err)
	assert.Equal(t, []string{"admin", "backend", "frontend"}, scoped.NetworkNames())
	assert.Len(t, project.Networks, 5)
}
