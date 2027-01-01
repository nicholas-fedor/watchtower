package update

import (
	"context"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	goGit "github.com/go-git/go-git/v5"
	dockerContainer "github.com/moby/moby/api/types/container"
	dockerImage "github.com/moby/moby/api/types/image"
	dockerNetwork "github.com/moby/moby/api/types/network"

	composeLabels "github.com/nicholas-fedor/watchtower/internal/compose/labels"
	"github.com/nicholas-fedor/watchtower/internal/container"
	"github.com/nicholas-fedor/watchtower/internal/container/filters"
	"github.com/nicholas-fedor/watchtower/internal/container/labels"
	"github.com/nicholas-fedor/watchtower/internal/git"
	"github.com/nicholas-fedor/watchtower/internal/observability/events"
	"github.com/nicholas-fedor/watchtower/internal/registry/auth"
	"github.com/nicholas-fedor/watchtower/internal/registry/ratelimit"
	registryConfig "github.com/nicholas-fedor/watchtower/internal/settings/config/registry"
	"github.com/nicholas-fedor/watchtower/internal/testutil/containerfixture"
	"github.com/nicholas-fedor/watchtower/internal/testutil/modelfixture"
	"github.com/nicholas-fedor/watchtower/internal/update/implicitrestart"
	mockUpdate "github.com/nicholas-fedor/watchtower/internal/update/mocks"
	updateParams "github.com/nicholas-fedor/watchtower/internal/update/params"
	"github.com/nicholas-fedor/watchtower/internal/update/rebuild"
	"github.com/nicholas-fedor/watchtower/internal/update/sorter"
	"github.com/nicholas-fedor/watchtower/internal/update/state"
)

// sessionBatch records what an update session does with the notification
// batch it opens.
type sessionBatch struct {
	sent  []*state.Report // Reports the session sent, in order.
	ended int             // Times the session ended the batch.
}

// composeService is a service of the Compose project that
// staleComposeServices builds a container for.
type composeService struct {
	// name names the service and its container.
	name string
	// networkMode is the network mode the service's container runs in, such
	// as container:vpn. Empty means the default.
	networkMode string
	// started is when the service's container last started. Zero means that
	// its start time is not known.
	started time.Time
	// stopped makes the service's container an exited one.
	stopped bool
}

// The hand-written fake must satisfy the update client interface. Nothing else
// reports a missing or renamed method until a test passes it where the
// interface is required.
var _ Client = mockUpdate.FakeClient{}

// record keeps report as one the session sent. It serves as the send of an
// update session's notification batch.
//
// Parameters:
//   - report: The report sent.
func (b *sessionBatch) record(report *state.Report) {
	b.sent = append(b.sent, report)
}

// newMockClient returns a client mock whose copy file calls succeed without
// storing anything and whose listings of dependents outside the
// session, of containers an interrupted update left under a temporary name,
// of containers with a revive-stopped label and of orchestrators return
// nothing. It also accepts the image each container is recreated from. The update
// tests leave those calls unchecked because copy files and that recovery have
// their own tests in the restart package, while TestPlanRestarts_rebinds
// covers those dependents, Test_reportIgnoredReviveLabels those labels and
// Test_holdUnverifiedImages those images.
//
// Parameters:
//   - t: Test the mock belongs to.
//
// Returns:
//   - *mockUpdate.MockClient: The client mock.
func newMockClient(t *testing.T) *mockUpdate.MockClient {
	t.Helper()

	client := mockUpdate.NewMockClient(t)
	client.EXPECT().SnapshotCopyFiles(mock.Anything, mock.Anything).Return(nil).Maybe()
	client.EXPECT().DiscardCopyFiles(mock.Anything).Maybe()
	client.EXPECT().ListDependents(mock.Anything, mock.Anything).Return(nil, nil).Maybe()
	client.EXPECT().ListContainersNamed(mock.Anything, container.TemporaryNamePattern).Return(nil, nil).Maybe()
	client.EXPECT().ListAllContainersWithLabel(mock.Anything, labels.ReviveStopped).Return(nil, nil).Maybe()
	client.EXPECT().ListLabeledContainers(mock.Anything, labels.EphemeralOrchestrator).Return(nil, nil).Maybe()
	client.EXPECT().VerifyUpdateImage(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
		Return("", nil).Maybe()

	return client
}

// listContainers returns a container listing for a client mock. It applies the
// filters it receives, as the client does.
//
// Parameters:
//   - containers: Every container on the host.
//
// Returns:
//   - func(context.Context, ...filters.Filter) ([]*container.Container, error):
//     The listing, which returns the containers every filter accepts.
func listContainers(
	containers ...*container.Container,
) func(context.Context, ...filters.Filter) ([]*container.Container, error) {
	return func(_ context.Context, filter ...filters.Filter) ([]*container.Container, error) {
		listed := make([]*container.Container, 0, len(containers))

		for _, c := range containers {
			if !slices.ContainsFunc(filter, func(f filters.Filter) bool { return f != nil && !f(c) }) {
				listed = append(listed, c)
			}
		}

		return listed, nil
	}
}

// updateImplicitRestart marks the containers that depend on a restarting
// container as linked to restarting, as an update scan does. The dependency
// graph is built from containers, with the rest of allContainers unmonitored.
//
// Parameters:
//   - log: Process logger.
//   - allContainers: Every listed container.
//   - containers: The monitored containers, which may be marked.
//   - useComposeDependsOn: Whether to include Compose depends_on labels as links.
func updateImplicitRestart(log *zerolog.Logger, allContainers, containers []*container.Container, useComposeDependsOn bool) {
	reconcileImplicitRestarts(log, allContainers, containers, updateParams.Params{UseComposeDependsOn: useComposeDependsOn})
}

// reconcileImplicitRestarts clears linked-restart marks and derives them again
// with a dependency graph built from containers, with the rest of
// allContainers unmonitored.
//
// Parameters:
//   - log: Process logger.
//   - allContainers: Every listed container.
//   - containers: The monitored containers.
//   - params: Update parameters.
//
// Returns:
//   - []*container.Container: Containers that should still restart.
func reconcileImplicitRestarts(
	log *zerolog.Logger,
	allContainers, containers []*container.Container,
	params updateParams.Params,
) []*container.Container {
	graph, err := sorter.NewDependencyGraph(log,
		containers,
		unmonitoredContainers(allContainers, containers),
		params.UseComposeDependsOn,
	)
	if err != nil {
		return nil
	}

	return implicitrestart.Reconcile(log, graph, allContainers, containers, params, nil)
}

func getCommonTestData() *mockUpdate.TestData {
	return &mockUpdate.TestData{
		NameOfContainerToKeep: "",
		Containers: []*container.Container{
			mockUpdate.CreateMockContainer(
				"test-container-01",
				"test-container-01",
				"fake-image:latest",
				time.Now().AddDate(0, 0, -1),
			),
			mockUpdate.CreateMockContainer(
				"test-container-02",
				"test-container-02",
				"fake-image:latest",
				time.Now(),
			),
			mockUpdate.CreateMockContainer(
				"test-container-03",
				"test-container-03",
				"fake-image:latest",
				time.Now(),
			),
		},
	}
}

func getLinkedTestData(withImageInfo bool) *mockUpdate.TestData {
	staleContainer := mockUpdate.CreateMockContainer(
		"test-container-01",
		"/test-container-01",
		"fake-image1:latest",
		time.Now().AddDate(0, 0, -1),
	)

	var imageInfo *dockerImage.InspectResponse
	if withImageInfo {
		imageInfo = mockUpdate.CreateMockImageInfo("test-container-02")
	}

	linkingContainer := mockUpdate.CreateMockContainerWithLinks(
		"test-container-02",
		"/test-container-02",
		"fake-image2:latest",
		time.Now(),
		[]string{staleContainer.Name()},
		imageInfo,
	)

	return &mockUpdate.TestData{
		Staleness: map[string]bool{linkingContainer.Name(): false},
		Containers: []*container.Container{
			staleContainer,
			linkingContainer,
		},
	}
}

func getNetworkModeTestData() *mockUpdate.TestData {
	staleContainer := mockUpdate.CreateMockContainerWithConfig(
		"network-dependency",
		"/network-dependency",
		"fake-image:latest",
		true,
		false,
		time.Now().AddDate(0, 0, -1),
		&dockerContainer.Config{
			Image:        "fake-image:latest",
			Labels:       make(map[string]string),
			ExposedPorts: dockerNetwork.PortSet{},
		},
	)

	dependentContainer := mockUpdate.CreateMockContainerWithConfig(
		"network-dependent",
		"/network-dependent",
		"fake-image2:latest",
		true,
		false,
		time.Now(),
		&dockerContainer.Config{
			Image:        "fake-image2:latest",
			Labels:       make(map[string]string),
			ExposedPorts: dockerNetwork.PortSet{},
		},
	)

	// Set network mode to container:network-dependency
	dependentContainer.ContainerInfo().HostConfig.NetworkMode = "container:network-dependency"

	return &mockUpdate.TestData{
		Staleness:  map[string]bool{staleContainer.Name(): true, dependentContainer.Name(): false},
		Containers: []*container.Container{staleContainer, dependentContainer},
	}
}

func getComposeTestData() *mockUpdate.TestData {
	// Create a database container with service name "db" but container name "myproject_db_1"
	dbContainer := mockUpdate.CreateMockContainerWithConfig(
		"myproject_db_1",
		"/myproject_db_1",
		"postgres:latest",
		true,
		false,
		time.Now().AddDate(0, 0, -1),
		&dockerContainer.Config{
			Image: "postgres:latest",
			Labels: map[string]string{
				"com.docker.compose.service": "db",
			},
			ExposedPorts: dockerNetwork.PortSet{},
		},
	)

	// Create a web container with service name "web" but container name "myproject_web_1"
	// that depends on "db"
	webContainer := mockUpdate.CreateMockContainerWithConfig(
		"myproject_web_1",
		"/myproject_web_1",
		"web:latest",
		true,
		false,
		time.Now(),
		&dockerContainer.Config{
			Image: "web:latest",
			Labels: map[string]string{
				"com.docker.compose.service":    "web",
				"com.docker.compose.depends_on": "db",
			},
			ExposedPorts: dockerNetwork.PortSet{},
		},
	)

	return &mockUpdate.TestData{
		Staleness:  map[string]bool{dbContainer.Name(): true, webContainer.Name(): false},
		Containers: []*container.Container{dbContainer, webContainer},
	}
}

func getComposeProjectPrefixedTestData() *mockUpdate.TestData {
	// Create a database container with project and service labels
	dbContainer := mockUpdate.CreateMockContainerWithConfig(
		"myapp-database-1",
		"/myapp-database-1",
		"postgres:latest",
		true,
		false,
		time.Now().AddDate(0, 0, -1),
		&dockerContainer.Config{
			Image: "postgres:latest",
			Labels: map[string]string{
				"com.docker.compose.project": "myapp",
				"com.docker.compose.service": "database",
			},
			ExposedPorts: dockerNetwork.PortSet{},
		},
	)

	// Create a web container with project and service labels that depends on "database"
	webContainer := mockUpdate.CreateMockContainerWithConfig(
		"myapp-watchtower-test-app1-1",
		"/myapp-watchtower-test-app1-1",
		"nginx:latest",
		true,
		false,
		time.Now(),
		&dockerContainer.Config{
			Image: "nginx:latest",
			Labels: map[string]string{
				"com.docker.compose.project":    "myapp",
				"com.docker.compose.service":    "watchtower-test-app1",
				"com.docker.compose.depends_on": "database:service_started:true",
			},
			ExposedPorts: dockerNetwork.PortSet{},
		},
	)

	return &mockUpdate.TestData{
		Staleness:  map[string]bool{dbContainer.Name(): true, webContainer.Name(): false},
		Containers: []*container.Container{dbContainer, webContainer},
	}
}

func getComposeMultiHopTestData() *mockUpdate.TestData {
	// Create containers for a chain: cache -> db -> app
	// depends on db, db depends on cache
	cacheContainer := mockUpdate.CreateMockContainerWithConfig(
		"myproject_cache_1",
		"/myproject_cache_1",
		"redis:latest",
		true,
		false,
		time.Now().AddDate(0, 0, -1),
		&dockerContainer.Config{
			Image: "redis:latest",
			Labels: map[string]string{
				"com.docker.compose.service": "cache",
			},
			ExposedPorts: dockerNetwork.PortSet{},
		},
	)

	dbContainer := mockUpdate.CreateMockContainerWithConfig(
		"myproject_db_1",
		"/myproject_db_1",
		"postgres:latest",
		true,
		false,
		time.Now(),
		&dockerContainer.Config{
			Image: "postgres:latest",
			Labels: map[string]string{
				"com.docker.compose.service":    "db",
				"com.docker.compose.depends_on": "cache",
			},
			ExposedPorts: dockerNetwork.PortSet{},
		},
	)

	appContainer := mockUpdate.CreateMockContainerWithConfig(
		"myproject_app_1",
		"/myproject_app_1",
		"app:latest",
		true,
		false,
		time.Now(),
		&dockerContainer.Config{
			Image: "app:latest",
			Labels: map[string]string{
				"com.docker.compose.service":    "app",
				"com.docker.compose.depends_on": "db",
			},
			ExposedPorts: dockerNetwork.PortSet{},
		},
	)

	return &mockUpdate.TestData{
		Staleness: map[string]bool{
			cacheContainer.Name(): true,
			dbContainer.Name():    false,
			appContainer.Name():   false,
		},
		Containers: []*container.Container{cacheContainer, dbContainer, appContainer},
	}
}

// getComposeHyphenatedProjectTestData creates test data for a hyphenated Compose
// project name with explicit container_name declarations and real Compose-emitted
// depends_on label strings in "service:condition:bool" format.
func getComposeHyphenatedProjectTestData() *mockUpdate.TestData {
	// Base service with *explicit container_name* producing a bare runtime name.
	// The project label makes LabelLinks() emit the project-prefixed form ("download-torrent-base").
	baseContainer := mockUpdate.CreateMockContainerWithConfig(
		"base",
		"/base",
		"redis:alpine",
		true,
		false,
		time.Now().AddDate(0, 0, -1),
		&dockerContainer.Config{
			Image: "redis:alpine",
			Labels: map[string]string{
				"com.docker.compose.project":          "download-torrent",
				"com.docker.compose.service":          "base",
				"com.docker.compose.container-number": "1",
			},
			ExposedPorts: dockerNetwork.PortSet{},
		},
	)

	// Dependent with bare container_name + real Compose-emitted depends_on label format.
	dependentContainer := mockUpdate.CreateMockContainerWithConfig(
		"dependent",
		"/dependent",
		"app:latest",
		true,
		false,
		time.Now(),
		&dockerContainer.Config{
			Image: "app:latest",
			Labels: map[string]string{
				"com.docker.compose.project":          "download-torrent",
				"com.docker.compose.service":          "dependent",
				"com.docker.compose.container-number": "1",
				"com.docker.compose.depends_on":       "base:service_started:false",
			},
			ExposedPorts: dockerNetwork.PortSet{},
		},
	)

	return &mockUpdate.TestData{
		Staleness:  map[string]bool{baseContainer.Name(): true, dependentContainer.Name(): false},
		Containers: []*container.Container{baseContainer, dependentContainer},
	}
}

// getHyphenatedProjectWithContainerNameTestData creates test data for a Compose
// project name containing multiple hyphens, using explicit container_name on all
// services and real Compose-emitted depends_on label strings.
func getHyphenatedProjectWithContainerNameTestData() *mockUpdate.TestData {
	// Uses a project name with multiple hyphens and explicit container_name values
	// to exercise the restart marking logic with realistic Compose label output.
	base := mockUpdate.CreateMockContainerWithConfig(
		"base",
		"/base",
		"redis:alpine",
		true,
		false,
		time.Now().AddDate(0, 0, -1),
		&dockerContainer.Config{
			Image: "redis:alpine",
			// Set container-number so ResolveContainerIdentifier returns the
			// replica form while compose depends_on links remain non-replica.
			Labels: map[string]string{
				"com.docker.compose.project":          "my-app-project",
				"com.docker.compose.service":          "base",
				"com.docker.compose.container-number": "1",
			},
			ExposedPorts: dockerNetwork.PortSet{},
		},
	)

	dependentSimple := mockUpdate.CreateMockContainerWithConfig(
		"dependent-simple",
		"/dependent-simple",
		"alpine:latest",
		true,
		false,
		time.Now(),
		&dockerContainer.Config{
			Image: "alpine:latest",
			Labels: map[string]string{
				"com.docker.compose.project":          "my-app-project",
				"com.docker.compose.service":          "dependent-simple",
				"com.docker.compose.container-number": "1",
				"com.docker.compose.depends_on":       "base:service_started:false",
			},
			ExposedPorts: dockerNetwork.PortSet{},
		},
	)

	dependentNetwork := mockUpdate.CreateMockContainerWithConfig(
		"dependent-network",
		"/dependent-network",
		"alpine:latest",
		true,
		false,
		time.Now(),
		&dockerContainer.Config{
			Image: "alpine:latest",
			Labels: map[string]string{
				"com.docker.compose.project":          "my-app-project",
				"com.docker.compose.service":          "dependent-network",
				"com.docker.compose.container-number": "1",
				"com.docker.compose.depends_on":       "base:service_started:false",
			},
			ExposedPorts: dockerNetwork.PortSet{},
		},
	)
	dependentNetwork.ContainerInfo().HostConfig.NetworkMode = "container:base"

	return &mockUpdate.TestData{
		Staleness: map[string]bool{
			base.Name():             true,
			dependentSimple.Name():  false,
			dependentNetwork.Name(): false,
		},
		Containers: []*container.Container{base, dependentSimple, dependentNetwork},
	}
}

func createDependencyChain(names []string) []*container.Container {
	containers := make([]*container.Container, len(names))
	for i := range names {
		name := names[i]

		suffix := name
		if len(name) > 10 {
			suffix = name[10:]
		}

		image := "image-" + suffix + ":latest"

		labels := make(map[string]string)
		if i < len(names)-1 {
			labels["com.centurylinklabs.watchtower.depends-on"] = names[i+1]
		}

		containers[i] = mockUpdate.CreateMockContainerWithConfig(
			name,
			"/"+name,
			image,
			true,
			false,
			time.Now().AddDate(0, 0, -1),
			&dockerContainer.Config{
				Labels:       labels,
				ExposedPorts: dockerNetwork.PortSet{},
			},
		)
	}

	return containers
}

func getComposeDependsOnWithNetworkModeTestData() *mockUpdate.TestData {
	staleContainer := mockUpdate.CreateMockContainerWithConfig(
		"download-stack-vpn-1",
		"/download-stack-vpn-1",
		"gluetun:latest",
		true,
		false,
		time.Now().AddDate(0, 0, -1),
		&dockerContainer.Config{
			Image: "gluetun:latest",
			Labels: map[string]string{
				"com.docker.compose.project": "download-stack",
				"com.docker.compose.service": "vpn",
			},
			ExposedPorts: dockerNetwork.PortSet{},
		},
	)

	dependentContainer := mockUpdate.CreateMockContainerWithConfig(
		"download-stack-web-1",
		"/download-stack-web-1",
		"nginx:latest",
		true,
		false,
		time.Now(),
		&dockerContainer.Config{
			Image: "nginx:latest",
			Labels: map[string]string{
				"com.docker.compose.project":    "download-stack",
				"com.docker.compose.service":    "web",
				"com.docker.compose.depends_on": "vpn:service_started:false",
			},
			ExposedPorts: dockerNetwork.PortSet{},
		},
	)

	dependentContainer.ContainerInfo().HostConfig.NetworkMode = "container:download-stack-vpn-1"

	return &mockUpdate.TestData{
		Staleness:  map[string]bool{staleContainer.Name(): true, dependentContainer.Name(): false},
		Containers: []*container.Container{staleContainer, dependentContainer},
	}
}

// expectSessionBatch expects an update session to open its notification batch
// once and to end it once before the test ends.
//
// A report sent after the batch ended fails the test, since the session ends
// its batch after it sends.
//
// Returns:
//   - *sessionBatch: The reports the session sends and its ends.
func expectSessionBatch(t *testing.T, notifier *mockUpdate.MockNotifier) *sessionBatch {
	t.Helper()

	batch := &sessionBatch{}

	t.Cleanup(func() { assert.Equal(t, 1, batch.ended, "the session ends its batch once") })

	notifier.EXPECT().StartSessionNotification().Return(
		func(report *state.Report) {
			assert.Zero(t, batch.ended, "the session sends before it ends its batch")

			batch.record(report)
		},
		func() { batch.ended++ },
	).Once()

	return batch
}

// notifierAt returns a notifier with the notifications-level configuration
// option at a level. It fails the test when it is asked about a container by
// name, since a result follows the level on its own status.
//
// Parameters:
//   - t: Test that checks the notifier's expectations when it ends.
//   - global: The notifications level.
//
// Returns:
//   - *mockUpdate.MockNotifier: A notifier that answers any number of level
//     questions.
func notifierAt(t *testing.T, global zerolog.Level) *mockUpdate.MockNotifier {
	t.Helper()

	notifier := mockUpdate.NewMockNotifier(t)
	notifier.EXPECT().Notifies("", mock.Anything).
		RunAndReturn(func(_ string, level zerolog.Level) bool { return level >= global }).
		Maybe()

	return notifier
}

// gitWatchedTestContainer returns a container named app that is associated
// with a local Git repository whose tip is newer than the container's stamp,
// and a Git client that checks it without a network.
//
// Parameters:
//   - t: Test that owns the repository.
//   - extra: Labels added to the Git association labels.
//
// Returns:
//   - *container.Container: The container.
//   - *git.Client: Git client for the check.
//   - string: The repository's tip commit.
func gitWatchedTestContainer(t *testing.T, extra map[string]string) (*container.Container, *git.Client, string) {
	t.Helper()

	repoDir, branch, commit := initGitRepoWithCommit(t)

	containerLabels := map[string]string{
		labels.GitRepo: repoDir,
		labels.GitRef:  branch,
		// The running revision is older than the remote's tip.
		labels.GitLastCommit: "0123456789abcdef0123456789abcdef01234567",
	}
	maps.Copy(containerLabels, extra)

	app := skipTestContainer("app-id", "app", containerLabels)

	return app, git.New(newTestLogger(t), git.Options{Timeout: 5 * time.Second}), commit
}

// startedTestContainer returns a running container with a start time and no
// labels.
//
// Parameters:
//   - name: Name of the container. The ID has the suffix -id after it.
//   - started: When the container last started.
//   - updates: Changes to the container, applied last.
//
// Returns:
//   - *container.Container: The container.
func startedTestContainer(name string, started time.Time, updates ...containerfixture.Update) *container.Container {
	return modelfixture.Container(append([]containerfixture.Update{
		containerfixture.WithName("/" + name),
		containerfixture.WithID(name + "-id"),
		containerfixture.WithContainerState(dockerContainer.State{
			Running: true, Status: dockerContainer.StateRunning, StartedAt: started.Format(time.RFC3339Nano),
		}),
	}, updates...)...)
}

// staleComposeServices returns one Git-watched container per service
// of the Compose project webstack, whose remote tip is newer than their stamp,
// after the session's staleness phase has checked and recorded them. The
// session applies the project, whose directory is the repository itself,
// through applier.
//
// Parameters:
//   - t: Test that owns the repository.
//   - config: Update parameters for the check.
//   - progress: Session progress that receives the check results.
//   - applier: Applier the session runs the Compose apply through.
//   - services: The services, which also name their containers.
//
// Returns:
//   - []*container.Container: The stale containers, in the order of services.
//   - *rebuild.Session: The session holding their check results.
func staleComposeServices(
	t *testing.T,
	config updateParams.Params,
	progress *state.Progress,
	applier rebuild.Applier,
	services ...composeService,
) ([]*container.Container, *rebuild.Session) {
	t.Helper()

	repoDir, branch, _ := initGitRepoWithCommit(t)

	members := make([]*container.Container, 0, len(services))
	for _, service := range services {
		containerState := dockerContainer.State{Running: true, Status: dockerContainer.StateRunning}
		if service.stopped {
			containerState = dockerContainer.State{Status: dockerContainer.StateExited, ExitCode: 1}
		}

		containerState.StartedAt = service.started.Format(time.RFC3339Nano)

		members = append(members, modelfixture.Container(
			containerfixture.WithContainerState(containerState),
			containerfixture.WithName("/"+service.name),
			containerfixture.WithID(service.name+"-id"),
			containerfixture.WithNetworkMode(service.networkMode),
			containerfixture.WithLabels(map[string]string{
				labels.GitRepo:                    repoDir,
				labels.GitRef:                     branch,
				labels.GitLastCommit:              "0123456789abcdef0123456789abcdef01234567",
				labels.ComposeDir:                 repoDir,
				composeLabels.ComposeProjectLabel: "webstack",
				composeLabels.ComposeServiceLabel: service.name,
			}),
		))
	}

	session := rebuild.NewSession(git.New(newTestLogger(t), git.Options{Timeout: 5 * time.Second}), applier)

	_, err := checkStaleness(newTestLogger(t), t.Context(), newMockClient(t), config, auth.NewSession(registryConfig.Registry{}, ratelimit.New()),
		session, progress, members)
	require.NoError(t, err)

	for _, c := range members {
		require.True(t, c.IsStale(), c.Name())
	}

	return members, session
}

// initGitRepoWithCommit creates a Git repository with one commit in a
// temporary directory, so a Git check can list its refs without a network.
// The commit holds a Compose file, so the repository also serves as a Compose
// project directory that a rebuild checks out without a fetch.
//
// Parameters:
//   - t: Test that owns the directory.
//
// Returns:
//   - dir: The repository directory.
//   - branch: The branch the commit is on.
//   - commit: The commit's hash.
//
//nolint:nonamedreturns // Same-type returns need names.
func initGitRepoWithCommit(t *testing.T) (dir, branch, commit string) {
	t.Helper()

	dir = t.TempDir()
	repo, err := goGit.PlainInit(dir, false)
	require.NoError(t, err)

	worktree, err := repo.Worktree()
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "README"), []byte("hello\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "compose.yaml"), []byte("services: {}\n"), 0o600))

	for _, file := range []string{"README", "compose.yaml"} {
		_, err = worktree.Add(file)
		require.NoError(t, err)
	}

	hash, err := worktree.Commit("init", &goGit.CommitOptions{
		Author: &object.Signature{Name: "test", Email: "test@example.com", When: time.Now()},
	})
	require.NoError(t, err)

	head, err := repo.Head()
	require.NoError(t, err)

	return dir, head.Name().Short(), hash.String()
}

// stoppableContext returns a session context and the function that stops the
// session, as a stop signal does.
//
// Parameters:
//   - t: The running test.
//
// Returns:
//   - context.Context: The session's context.
//   - func(): Cancels the context.
func stoppableContext(t *testing.T) (context.Context, func()) {
	t.Helper()

	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)

	return ctx, cancel
}

// expiringContext returns a session context with a deadline and the function
// that lets the deadline pass. The test must run in a synctest bubble, since
// the function sleeps for two minutes.
//
// Parameters:
//   - t: The running test.
//
// Returns:
//   - context.Context: The session's context, which ends after one minute.
//   - func(): Sleeps past the deadline.
func expiringContext(t *testing.T) (context.Context, func()) {
	t.Helper()

	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	t.Cleanup(cancel)

	return ctx, func() { time.Sleep(2 * time.Minute) }
}

// publishedTypes returns the types of the events a session has published, in
// order. Call it once the session has returned, since a session publishes
// into the subscriber's buffer before it returns.
//
// Parameters:
//   - published: The subscriber's events.
//
// Returns:
//   - []string: The event types.
func publishedTypes(published <-chan events.Event) []string {
	var types []string

	for len(published) > 0 {
		types = append(types, (<-published).Type)
	}

	return types
}
