package apply

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/docker/cli/cli/command"
	"github.com/docker/compose/v5/pkg/api"
	"github.com/docker/compose/v5/pkg/compose"
	"github.com/rs/zerolog"

	composeTypes "github.com/compose-spec/compose-go/v2/types"
	dockerFlags "github.com/docker/cli/cli/flags"
	dockerClient "github.com/moby/moby/client"

	composeProject "github.com/nicholas-fedor/watchtower/internal/compose/project"
	"github.com/nicholas-fedor/watchtower/internal/container"
	dockerConfig "github.com/nicholas-fedor/watchtower/internal/settings/config/docker"
)

// Client applies a Compose project through docker/compose v5.
type Client struct {
	service api.Compose
	// engine is the Docker API client the Compose service uses.
	//
	// It inspects the images a build-only apply tags and the containers compose
	// up starts.
	engine dockerClient.APIClient
	// docker holds the settings the Compose service connects with.
	docker dockerConfig.Docker
	mu     sync.Mutex
}

// Request is one Compose apply for a checked-out project directory.
type Request struct {
	// Labels are extra service labels merged onto the compose model before apply.
	Labels map[string]map[string]string
	// Ref is the resolved project directory and optional compose files.
	Ref composeProject.ProjectRef
	// Services are Compose service names to build or recreate.
	Services []string
	// BuildOnly builds images and does not recreate running containers.
	BuildOnly bool
}

// Container is a running Compose service instance after apply.
type Container struct {
	// Service is the Compose service the container belongs to.
	Service string
	// Name is the container name from compose ps, used to match replicas.
	Name string
	// ID is the container ID that compose ps reports.
	ID container.ContainerID
	// ImageID is the ID of the image the container runs, from compose images,
	// or the container's image reference when that is already an image ID.
	//
	// After a build-only apply, it is the image the service's tag names. The
	// container does not run that image yet. It is empty when the ID is not
	// known.
	ImageID container.ImageID
}

// upListTimeout bounds the listing of the containers after compose up, which
// runs even when the context of compose up has ended.
const upListTimeout = 30 * time.Second

// NewClient returns an applier that talks to the Docker daemon on first Apply.
//
// Parameters:
//   - docker: Docker connection settings for the Compose service.
//
// Returns:
//   - *Client: Lazy Compose service.
func NewClient(docker dockerConfig.Docker) *Client {
	return &Client{docker: docker}
}

// ExportConnection sets the DOCKER_* connection variables to the Docker connection settings.
//
// The build tools Compose starts read the connection from these variables, because Compose
// passes them the daemon host alone. A variable whose setting is empty or false is unset
// rather than left stale.
//
// Parameters:
//   - settings: Docker connection settings.
//
// Returns:
//   - error: Non-nil when a variable cannot be set or unset.
func ExportConnection(settings dockerConfig.Docker) error {
	for name, value := range settings.Environment() {
		var err error
		if value == "" {
			err = os.Unsetenv(name)
		} else {
			err = os.Setenv(name, value)
		}

		if err != nil {
			return fmt.Errorf("%w: %s: %w", errExportEnvFailed, name, err)
		}
	}

	return nil
}

// Apply loads the project and runs compose up, or compose build when BuildOnly is set.
//
// Parameters:
//   - ctx: Cancellation and timeout. Its logger receives the failures that
//     do not change the result.
//   - req: Project, services, labels, and build-only flag.
//
// Returns:
//   - []Container: Service instances after apply. After a failed compose up,
//     the instances compose ps still reports. Nil when the listing fails.
//   - error: Non-nil when load, compose up, or a build-only apply fails, or
//     when a started container fails or is missing. It wraps ctx's error when
//     ctx had ended by then. A cancellation that ends the wait for ready
//     containers is not an error.
func (c *Client) Apply(ctx context.Context, req Request) ([]Container, error) {
	if req.Ref.Dir == "" {
		return nil, composeProject.ErrEmptyProjectDir
	}

	if len(req.Services) == 0 {
		return nil, errNoComposeServices
	}

	project, err := composeProject.Load(ctx, req.Ref)
	if err != nil {
		return nil, fmt.Errorf("load compose project: %w", err)
	}

	project, err = scopeComposeProject(project, req.Services)
	if err != nil {
		return nil, fmt.Errorf("select compose services: %w", err)
	}

	project, err = injectLabels(project, req.Labels)
	if err != nil {
		return nil, fmt.Errorf("inject compose labels: %w", err)
	}

	project, err = stampComposeIdentity(project)
	if err != nil {
		return nil, err
	}

	svc, engine, err := c.composeService()
	if err != nil {
		return nil, err
	}

	if req.BuildOnly {
		err = svc.Build(ctx, project, api.BuildOptions{
			Services: req.Services,
			Quiet:    true,
			Progress: "quiet",
		})
		if err != nil {
			return nil, fmt.Errorf("compose build: %w", withContextError(ctx, err))
		}

		return listBuilt(ctx, svc, engine, project, req.Services)
	}

	forceBuilds(project, req.Services)

	err = svc.Up(ctx, project, api.UpOptions{
		Create: api.CreateOptions{
			Build: &api.BuildOptions{
				Services: req.Services,
				Quiet:    true,
				Progress: "quiet",
			},
			Services:             req.Services,
			Recreate:             api.RecreateForce,
			RecreateDependencies: api.RecreateNever,
			Inherit:              true,
		},
	})
	if err != nil {
		err = fmt.Errorf("compose up: %w", withContextError(ctx, err))
	} else {
		err = awaitReady(ctx, svc, engine, project)
		// Compose has started every container by now, so a stop during the wait
		// does not make the apply a failure.
		if errors.Is(err, context.Canceled) {
			err = nil
		}
	}

	// Compose can replace containers before the apply fails or a stop ends it.
	// The listing runs on a context of its own because ctx may have ended.
	listCtx, cancelList := context.WithTimeout(context.WithoutCancel(ctx), upListTimeout)
	defer cancelList()

	applied, listErr := listApplied(listCtx, svc, project, req.Services)
	if listErr != nil {
		zerolog.Ctx(ctx).Debug().Err(listErr).Msg("Failed to list Compose containers after compose up")
	}

	return applied, err
}

// withContextError adds ctx's error to a Compose failure that hides it.
//
// Compose builds images in a Buildx process and kills it when ctx ends. Its
// error then describes the killed process without the reason.
//
// Parameters:
//   - ctx: The context the Compose call ran on.
//   - err: The error the call returned.
//
// Returns:
//   - error: err, wrapped with ctx's error when ctx has ended and err lacks it.
func withContextError(ctx context.Context, err error) error {
	if ctx.Err() == nil || errors.Is(err, ctx.Err()) {
		return err
	}

	return fmt.Errorf("%w: %w", ctx.Err(), err)
}

// injectLabels returns a copy of project with extra labels merged onto named services.
//
// Parameters:
//   - project: Loaded Compose project.
//   - labels: Service name to label map.
//
// Returns:
//   - *composeTypes.Project: Transformed project.
//   - error: Non-nil when a transform fails.
func injectLabels(project *composeTypes.Project, labels map[string]map[string]string) (*composeTypes.Project, error) {
	if project == nil {
		return nil, errNilProject
	}

	if len(labels) == 0 {
		return project, nil
	}

	project, err := project.WithServicesTransform(func(name string, service composeTypes.ServiceConfig) (composeTypes.ServiceConfig, error) {
		extra, ok := labels[name]
		if !ok || len(extra) == 0 {
			return service, nil
		}

		if service.Labels == nil {
			service.Labels = composeTypes.Labels{}
		}

		maps.Copy(service.Labels, extra)

		return service, nil
	})
	if err != nil {
		return nil, fmt.Errorf("transform compose services: %w", err)
	}

	return project, nil
}

// scopeComposeProject scopes a project to the requested services and their dependencies.
//
// The scoped project declares no jobs, so an apply neither registers nor checks
// the project's jobs. Registering them stays with the user's own compose up.
//
// Parameters:
//   - project: Loaded Compose project.
//   - services: Service names to select.
//
// Returns:
//   - *composeTypes.Project: Scoped Compose project.
//   - error: Non-nil when service selection fails.
func scopeComposeProject(project *composeTypes.Project, services []string) (*composeTypes.Project, error) {
	if project == nil {
		return nil, errNilProject
	}

	project, err := project.WithServicesEnabled(services...)
	if err != nil {
		return nil, fmt.Errorf("enable selected compose services: %w", err)
	}

	project, err = project.WithSelectedServices(services, composeTypes.IncludeDependencies)
	if err != nil {
		return nil, fmt.Errorf("select selected compose services: %w", err)
	}

	// Compose up refuses a project with scheduled jobs when the engine's jobs
	// extension is off, and otherwise registers them after starting services.
	// A registered job records the directory it was declared in, so an apply
	// from Watchtower's checkout would fail as a changed job after the services
	// were already recreated.
	project.Jobs = nil
	project.DisabledJobs = nil

	return project, nil
}

// stampComposeIdentity sets the compose identity CustomLabels that docker/compose
// applies in its unexported postProcessProject before create and start.
//
// svc.Up lists containers with com.docker.compose.oneoff=False. A replacement
// created without that label is left Created, and start then reports that the
// service has no container to start. Existing CustomLabels are kept. Identity
// keys are overwritten. Watchtower git stamps stay on service.Labels.
//
// Parameters:
//   - project: Loaded Compose project about to be built or started.
//
// Returns:
//   - *composeTypes.Project: Project with identity CustomLabels on every service.
//   - error: Non-nil when the project is nil, its name is empty, or a transform fails.
func stampComposeIdentity(project *composeTypes.Project) (*composeTypes.Project, error) {
	if project == nil {
		return nil, errNilProject
	}

	if project.Name == "" {
		return nil, errEmptyProjectName
	}

	projectName := project.Name
	workingDir := project.WorkingDir
	configFiles := strings.Join(project.ComposeFiles, ",")

	project, err := project.WithServicesTransform(func(name string, service composeTypes.ServiceConfig) (composeTypes.ServiceConfig, error) {
		labels := maps.Clone(service.CustomLabels)
		if labels == nil {
			labels = composeTypes.Labels{}
		}

		labels[api.ProjectLabel] = projectName
		labels[api.ServiceLabel] = name
		labels[api.VersionLabel] = api.ComposeVersion
		labels[api.WorkingDirLabel] = workingDir
		labels[api.ConfigFilesLabel] = configFiles
		// Start filters on this exact string. "false" does not match.
		labels[api.OneoffLabel] = "False"

		service.CustomLabels = labels

		return service, nil
	})
	if err != nil {
		return nil, fmt.Errorf("stamp compose identity: %w", err)
	}

	return project, nil
}

// forceBuilds sets the build pull policy on each named service of project
// that has a build section, so compose up rebuilds its image as
// docker compose up --build does.
//
// Compose up builds a service's image only when it is missing locally, unless
// the service's pull policy is build. Without this, an apply after the first
// build would recreate the containers from the image of an older commit.
// Dependencies keep their own policy because the apply neither builds nor
// recreates them, so compose up can still pull a missing dependency image
// when it has to create that container.
//
// Parameters:
//   - project: Project about to be started, changed in place.
//   - services: Services the apply builds and recreates.
func forceBuilds(project *composeTypes.Project, services []string) {
	for _, name := range services {
		service, ok := project.Services[name]
		if !ok || service.Build == nil {
			continue
		}

		service.PullPolicy = composeTypes.PullPolicyBuild
		project.Services[name] = service
	}
}

// composeService returns the docker/compose service and its Docker API client,
// creating them on first use.
//
// Returns:
//   - api.Compose: Compose service.
//   - dockerClient.APIClient: The Docker API client the service uses.
//   - error: Non-nil when the Docker CLI cannot be initialized.
func (c *Client) composeService() (api.Compose, dockerClient.APIClient, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.service != nil {
		return c.service, c.engine, nil
	}

	dockerCLI, err := c.newDockerCLI()
	if err != nil {
		return nil, nil, err
	}

	svc, err := compose.NewComposeService(
		dockerCLI,
		compose.WithPrompt(compose.AlwaysOkPrompt()),
		compose.WithStreams(io.Discard, io.Discard, bytes.NewReader(nil)),
	)
	if err != nil {
		return nil, nil, fmt.Errorf("compose service: %w", err)
	}

	// newDockerCLI has initialized the Docker CLI, so Client returns its API
	// client without connecting again.
	c.service = svc
	c.engine = dockerCLI.Client()

	return svc, c.engine, nil
}

// newDockerCLI returns a Docker CLI that connects with the client's Docker settings.
//
// The Docker CLI uses an API client built from the settings, as the container client's is,
// so both connect and trust the daemon's certificate the same way. The host takes the place
// of DOCKER_HOST and any Docker context, and an empty host is the Docker SDK's default
// socket.
//
// Returns:
//   - *command.DockerCli: Initialized Docker CLI. It connects on first use.
//   - error: Non-nil when the certificate files cannot be loaded, or when the Docker CLI
//     cannot be created or initialized.
func (c *Client) newDockerCLI() (*command.DockerCli, error) {
	connection, err := c.docker.ConnectionOptions()
	if err != nil {
		return nil, fmt.Errorf("docker cli: %w", err)
	}

	apiClient, err := dockerClient.New(
		slices.Concat(connection, []dockerClient.Opt{dockerClient.WithAPIVersion(c.docker.APIVersion)})...,
	)
	if err != nil {
		return nil, fmt.Errorf("docker cli: %w", err)
	}

	// With its own API client, the Docker CLI never loads TLS files itself. Its endpoint then
	// carries the host alone, which Compose passes to the build tools it starts, and those
	// read the TLS settings from the environment that ExportConnection writes.
	dockerCLI, err := command.NewDockerCli(command.WithAPIClient(apiClient))
	if err != nil {
		return nil, fmt.Errorf("docker cli: %w", err)
	}

	host := c.docker.Host
	if host == "" {
		host = dockerClient.DefaultDockerHost
	}

	options := dockerFlags.NewClientOptions()
	options.Hosts = []string{host}

	err = dockerCLI.Initialize(options)
	if err != nil {
		return nil, fmt.Errorf("docker cli init: %w", err)
	}

	return dockerCLI, nil
}

// listApplied returns the service containers after compose up.
//
// Parameters:
//   - ctx: Cancellation and timeout.
//   - svc: Compose service.
//   - project: Loaded project.
//   - services: Service names that were applied.
//
// Returns:
//   - []Container: Service instances.
//   - error: Non-nil when compose ps fails.
func listApplied(
	ctx context.Context,
	svc api.Compose,
	project *composeTypes.Project,
	services []string,
) ([]Container, error) {
	summaries, err := serviceContainers(ctx, svc, project, services)
	if err != nil {
		return nil, err
	}

	images, err := svc.Images(ctx, project.Name, api.ImagesOptions{Services: services})
	if err != nil {
		zerolog.Ctx(ctx).Debug().Err(err).Msg("Failed to list Compose images. Image IDs from that call will be omitted.")

		images = nil
	}

	out := make([]Container, 0, len(summaries))

	for _, summary := range summaries {
		out = append(out, Container{
			Service: summary.Service,
			Name:    summary.Name,
			ID:      container.ContainerID(summary.ID),
			ImageID: appliedImageID(summary, images),
		})
	}

	return out, nil
}

// listBuilt returns the service containers after compose build, each with the
// image its service's tag names.
//
// A build moves the tag without recreating containers, so compose images
// would report the image each container still runs. A tag that cannot be
// inspected leaves the image ID of its service's containers empty.
//
// Parameters:
//   - ctx: Cancellation and timeout.
//   - svc: Compose service.
//   - engine: Docker API client that inspects the built images.
//   - project: Loaded project.
//   - services: Service names that were built.
//
// Returns:
//   - []Container: Service instances.
//   - error: Non-nil when compose ps fails.
func listBuilt(
	ctx context.Context,
	svc api.Compose,
	engine dockerClient.APIClient,
	project *composeTypes.Project,
	services []string,
) ([]Container, error) {
	summaries, err := serviceContainers(ctx, svc, project, services)
	if err != nil {
		return nil, err
	}

	built := make(map[string]container.ImageID, len(services))

	for _, name := range services {
		service, ok := project.Services[name]
		if !ok {
			continue
		}

		image, err := engine.ImageInspect(ctx, api.GetImageNameOrDefault(service, project.Name))
		if err != nil {
			zerolog.Ctx(ctx).Debug().
				Err(err).
				Str("service", name).
				Msg("Could not inspect the built Compose image. Its image ID is omitted")

			continue
		}

		built[name] = container.ImageID(image.ID)
	}

	out := make([]Container, 0, len(summaries))

	for _, summary := range summaries {
		out = append(out, Container{
			Service: summary.Service,
			Name:    summary.Name,
			ID:      container.ContainerID(summary.ID),
			ImageID: built[summary.Service],
		})
	}

	return out, nil
}

// serviceContainers returns every container of the services, running or not.
//
// Parameters:
//   - ctx: Cancellation and timeout.
//   - svc: Compose service.
//   - project: Loaded project.
//   - services: Service names to list.
//
// Returns:
//   - []api.ContainerSummary: The compose ps rows.
//   - error: Non-nil when compose ps fails.
func serviceContainers(
	ctx context.Context,
	svc api.Compose,
	project *composeTypes.Project,
	services []string,
) ([]api.ContainerSummary, error) {
	summaries, err := svc.Ps(ctx, project.Name, api.PsOptions{
		Project:  project,
		All:      true,
		Services: services,
	})
	if err != nil {
		return nil, fmt.Errorf("compose ps: %w", withContextError(ctx, err))
	}

	return summaries, nil
}

// appliedImageID prefers the inspected image ID from compose images over the Ps name.
//
// Parameters:
//   - summary: Compose ps row.
//   - images: compose images keyed by container name.
//
// Returns:
//   - container.ImageID: Inspected ID, a sha256: reference, or empty.
func appliedImageID(summary api.ContainerSummary, images map[string]api.ImageSummary) container.ImageID {
	if images != nil {
		if img, ok := images[summary.Name]; ok && img.ID != "" {
			return container.ImageID(img.ID)
		}
	}

	if strings.HasPrefix(summary.Image, "sha256:") {
		return container.ImageID(summary.Image)
	}

	return ""
}
