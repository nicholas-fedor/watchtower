package apply

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/docker/cli/cli/command"
	"github.com/docker/compose/v5/pkg/api"
	"github.com/docker/compose/v5/pkg/compose"
	"github.com/rs/zerolog"

	composeTypes "github.com/compose-spec/compose-go/v2/types"
	cerrdefs "github.com/containerd/errdefs"
	dockerFlags "github.com/docker/cli/cli/flags"
	dockerContainer "github.com/moby/moby/api/types/container"
	dockerClient "github.com/moby/moby/client"

	composeLabels "github.com/nicholas-fedor/watchtower/internal/compose/labels"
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
	// KeepRunning holds the IDs of the containers that the apply must not
	// restart.
	KeepRunning map[container.ContainerID]struct{}
	// Listed holds the host's containers as they were before the apply. A
	// container keeps running while a listed one that Compose wouldn't restart
	// with it uses its IPC or PID namespace. A service waits while a listed
	// container of a waiting service runs and depends on its container.
	Listed []*container.Container
	// Ref is the resolved project directory and optional compose files.
	Ref composeProject.ProjectRef
	// Services are Compose service names to build or recreate.
	Services []string
	// BuildOnly builds images and does not recreate running containers.
	BuildOnly bool
}

// Container is a running Compose service instance after apply.
type Container struct {
	// Inspected is the container as Docker described it after the apply. It is
	// nil for a container that didn't run or that Docker couldn't inspect, and
	// after a build-only apply.
	Inspected *container.Container
	// Project is the name of the Compose project the container belongs to.
	Project string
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
	// Running reports whether the container ran when Compose listed it. A paused
	// container counts, since others can still join it.
	Running bool
}

// Report describes the services of a project after an apply.
type Report struct {
	// Waiting holds the requested services that the apply left alone. They, or a
	// service that Compose can't update without them, couldn't start because a
	// container doesn't run. The value is the name or ID of that container.
	Waiting map[string]string
	// Project is the name of the Compose project.
	Project string
	// Services holds the names of the services that the report covers. One that
	// has no entry in Containers has no containers. It's empty when the listing
	// failed.
	Services []string
	// Containers holds the instances of the services.
	Containers []Container
}

const (
	// upListTimeout bounds the listing of the containers after compose up, which
	// runs even when the context of compose up has ended.
	upListTimeout = 30 * time.Second

	// rejoinTimeout is how long the restart of detached services after compose
	// up may go on once the context of compose up has ended.
	rejoinTimeout = 2 * time.Minute
)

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
// A container that already matches the project keeps its ID. Compose up leaves
// out a service that couldn't start because it needs a container that doesn't
// run, together with the services that [Report.Waiting] describes.
//
// Parameters:
//   - ctx: Cancellation and timeout. Its logger receives the failures that
//     do not change the result.
//   - req: Project, services, labels, and build-only flag.
//
// Returns:
//   - Report: The services and their dependencies after apply. After a failed
//     compose up, it has the instances compose ps still reports. A build-only
//     apply leaves the dependencies out. The services and containers are empty
//     when the listing fails.
//   - error: Non-nil when load, compose up, the restart of a detached service,
//     or a build-only apply fails, or when a started container fails or is
//     missing. It wraps ctx's error when ctx had ended by then. A cancellation
//     that ends the wait for ready containers is not an error.
func (c *Client) Apply(ctx context.Context, req Request) (Report, error) {
	if req.Ref.Dir == "" {
		return Report{}, composeProject.ErrEmptyProjectDir
	}

	if len(req.Services) == 0 {
		return Report{}, errNoComposeServices
	}

	project, err := composeProject.Load(ctx, req.Ref)
	if err != nil {
		return Report{}, fmt.Errorf("load compose project: %w", err)
	}

	project, err = scopeComposeProject(project, req.Services)
	if err != nil {
		return Report{}, fmt.Errorf("select compose services: %w", err)
	}

	svc, engine, err := c.composeService()
	if err != nil {
		return Report{}, err
	}

	var (
		report Report
		before []api.ContainerSummary
	)

	if !req.BuildOnly {
		before, err = serviceContainers(ctx, svc, project, project.ServiceNames())
		if err != nil {
			return Report{}, err
		}

		// A service can need a replacement that still has its temporary name.
		repaired, err := repairRecreations(ctx, engine, project, before)
		if err != nil {
			return Report{}, err
		}

		if repaired {
			before, err = serviceContainers(ctx, svc, project, project.ServiceNames())
			if err != nil {
				return Report{}, err
			}
		}

		report.Waiting, err = waitingServices(ctx, engine, project, before, req)
		if err != nil {
			return Report{}, err
		}
	}

	if len(report.Waiting) > 0 {
		report.Project = project.Name

		req.Services = slices.DeleteFunc(slices.Clone(req.Services), func(name string) bool {
			_, waits := report.Waiting[name]

			return waits
		})
		if len(req.Services) == 0 {
			return report, nil
		}

		project, err = scopeComposeProject(project, req.Services)
		if err != nil {
			return report, fmt.Errorf("select ready compose services: %w", err)
		}
	}

	project, err = injectLabels(project, req.Labels)
	if err != nil {
		return report, fmt.Errorf("inject compose labels: %w", err)
	}

	project, err = stampComposeIdentity(project)
	if err != nil {
		return report, err
	}

	builders := prepareBuilds(project, req.Services)

	if req.BuildOnly {
		err = svc.Build(ctx, project, api.BuildOptions{
			Services: builders,
			Quiet:    true,
			Progress: "quiet",
		})
		if err != nil {
			return report, fmt.Errorf("compose build: %w", withContextError(ctx, err))
		}

		return listBuilt(ctx, svc, engine, project, req.Services)
	}

	err = svc.Up(ctx, project, api.UpOptions{
		Create: api.CreateOptions{
			Build: &api.BuildOptions{
				Services: builders,
				Quiet:    true,
				Progress: "quiet",
			},
			Services: req.Services,
			// A new commit changes the stamp label of every container, which makes
			// Compose recreate them. On a retry of the same commit, the containers
			// that an earlier apply created already match and keep running.
			Recreate:             api.RecreateDiverged,
			RecreateDependencies: api.RecreateNever,
			Inherit:              true,
		},
	})
	if err != nil {
		err = fmt.Errorf("compose up: %w", withContextError(ctx, err))
	}

	// Compose up can start a container before it fails on another one.
	rejoinErr := rejoinNamespaces(ctx, svc, engine, project, before, req)
	if rejoinErr != nil {
		err = errors.Join(err, withContextError(ctx, rejoinErr))
	}

	if err == nil {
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

	applied, listErr := listApplied(listCtx, svc, engine, project)
	if listErr != nil {
		zerolog.Ctx(ctx).Debug().Err(listErr).Msg("Failed to list Compose containers after compose up")
	}

	applied.Waiting = report.Waiting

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
// The scoped project also omits each network that none of its services or their
// pre_start hooks join.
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

	// Compose up replaces each network of the project whose definition has
	// changed, which fails while a container of another service is still on it.
	maps.DeleteFunc(project.Networks, func(key string, _ composeTypes.NetworkConfig) bool {
		for _, service := range project.Services {
			if joinsNetwork(&service, key) {
				return false
			}
		}

		return true
	})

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

// repairRecreations removes or renames the replacements that an interrupted
// compose up left under a temporary name.
//
// The apply removes the replacement if the old container still exists. Compose up
// then creates it again. If the old container is gone, the replacement gets its
// final name unless another container has it.
//
// Parameters:
//   - ctx: Cancellation and timeout.
//   - engine: Docker API client that removes and renames the containers.
//   - project: Loaded project.
//   - summaries: The containers before compose up of the applied services and
//     of the dependencies that it also starts.
//
// Returns:
//   - bool: True when it repaired a replacement.
//   - error: Non-nil when removing or renaming a container fails.
func repairRecreations(
	ctx context.Context,
	engine dockerClient.APIClient,
	project *composeTypes.Project,
	summaries []api.ContainerSummary,
) (bool, error) {
	existing := slices.DeleteFunc(slices.Clone(summaries), func(summary api.ContainerSummary) bool {
		return container.IsRemovalState(summary.State)
	})

	repaired := false

	// Compose up doesn't repair such a replacement. It would keep the temporary
	// name, or stop the old container and fail because its name is taken.
	for _, summary := range existing {
		replacement, ok := composeLabels.ParseReplacement(summary.Name, summary.Labels)

		// A service can configure a container name that looks temporary.
		if !ok || summary.Name == project.Services[summary.Service].ContainerName {
			continue
		}

		oldExists := slices.ContainsFunc(existing, func(other api.ContainerSummary) bool {
			return replacement.Replaces(other.ID, other.Name, other.Labels)
		})

		switch {
		case !oldExists:
			err := finishRemovals(ctx, engine, replacement, summaries)
			if err != nil {
				return false, err
			}

			_, err = engine.ContainerRename(ctx, summary.ID, dockerClient.ContainerRenameOptions{NewName: replacement.FinalName})
			// Another container has the final name. The replacement can be the last
			// container of its service, and compose up starts it under the temporary
			// name too.
			if cerrdefs.IsConflict(err) {
				continue
			}

			if err != nil {
				return false, fmt.Errorf("rename container %s: %w", summary.Name, withContextError(ctx, err))
			}
		case summary.State == dockerContainer.StateCreated:
			_, err := engine.ContainerRemove(ctx, summary.ID, dockerClient.ContainerRemoveOptions{})
			if err != nil {
				return false, fmt.Errorf("remove container %s: %w", summary.Name, withContextError(ctx, err))
			}
		default:
			// A replacement that ran isn't a leftover of compose up.
			continue
		}

		repaired = true

		zerolog.Ctx(ctx).Debug().
			Str("container", summary.Name).
			Bool("renamed", !oldExists).
			Msg("Repaired an interrupted Compose recreation")
	}

	return repaired, nil
}

// finishRemovals removes the containers that Docker failed to remove earlier and
// that keep a replacement from taking over.
//
// Such a container still has its name, which can be the final one. An old
// container also makes compose up leave the replacement stopped, since both have
// the same container number.
//
// Parameters:
//   - ctx: Cancellation and timeout.
//   - engine: Docker API client that removes the containers.
//   - replacement: The replacement whose old container is gone.
//   - summaries: The containers before compose up.
//
// Returns:
//   - error: Non-nil when Docker still can't remove a container.
func finishRemovals(
	ctx context.Context,
	engine dockerClient.APIClient,
	replacement composeLabels.Replacement,
	summaries []api.ContainerSummary,
) error {
	for _, summary := range summaries {
		blocks := summary.Name == replacement.FinalName || replacement.Replaces(summary.ID, summary.Name, summary.Labels)
		if !blocks || !container.IsRemovalState(summary.State) {
			continue
		}

		// Docker can finish the removal on its own in the meantime.
		_, err := engine.ContainerRemove(ctx, summary.ID, dockerClient.ContainerRemoveOptions{})
		if err != nil && !cerrdefs.IsNotFound(err) {
			return fmt.Errorf("remove container %s: %w", summary.Name, withContextError(ctx, err))
		}
	}

	return nil
}

// rejoinNamespaces restarts the project's detached services, which run in
// namespaces that another service's container has left behind.
//
// A container that starts again keeps its ID but gets new namespaces. Compose
// compares only the ID and leaves a container that joined the old ones alone.
// With network_mode: service:NAME, that container has no network until it
// restarts.
//
// The restarts go on for up to 2 minutes after ctx ends. A detached service
// stays as it is when its restart would also restart a container that must keep
// running.
//
// Parameters:
//   - ctx: Cancellation and timeout.
//   - svc: Compose service.
//   - engine: Docker API client that inspects the containers.
//   - project: The applied services and their dependencies.
//   - before: The containers of the project's services before compose up.
//   - req: The apply request, which holds the containers to keep running and the
//     listed containers.
//
// Returns:
//   - error: Non-nil when Docker cannot list or inspect the containers, or when
//     the restart fails.
func rejoinNamespaces(
	ctx context.Context,
	svc api.Compose,
	engine dockerClient.APIClient,
	project *composeTypes.Project,
	before []api.ContainerSummary,
	req Request,
) error {
	var involved []string

	for name, service := range project.Services {
		if parents := joinedNamespaces(&service, composeTypes.ServicePrefix); len(parents) > 0 {
			involved = append(append(involved, name), parents...)
		}
	}

	if len(involved) == 0 {
		return nil
	}

	rejoinCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	defer cancel()

	stop := context.AfterFunc(ctx, func() { time.AfterFunc(rejoinTimeout, cancel) })
	defer stop()

	slices.Sort(involved)

	detached, err := detachedServices(rejoinCtx, svc, engine, project, slices.Compact(involved))
	if err != nil || len(detached) == 0 {
		return err
	}

	// The restart of a service detaches the ones that joined its namespaces.
	// Compose restarts those after it when their depends_on entry for it has
	// restart: true, which an entry that the project declares often lacks.
	project, err = project.WithServicesTransform(func(_ string, service composeTypes.ServiceConfig) (composeTypes.ServiceConfig, error) {
		for _, parent := range joinedNamespaces(&service, composeTypes.ServicePrefix) {
			dependency := service.DependsOn[parent]
			dependency.Restart = true
			service.DependsOn[parent] = dependency
		}

		return service, nil
	})
	if err != nil {
		return fmt.Errorf("transform compose services: %w", err)
	}

	// Restarting a service also restarts those that depend on it with
	// restart: true. If one of them must not restart, neither may the service.
	kept := keptServices(project, before, req)
	for i := 0; i < len(kept); i++ {
		for parent, dependency := range project.Services[kept[i]].DependsOn {
			if dependency.Restart && !slices.Contains(kept, parent) {
				kept = append(kept, parent)
			}
		}
	}

	detached = slices.DeleteFunc(detached, func(name string) bool {
		keep := slices.Contains(kept, name)
		if keep {
			zerolog.Ctx(ctx).Debug().
				Str("service", name).
				Msg("Left a detached Compose service running because another container needs it")
		}

		return keep
	})
	if len(detached) == 0 {
		return nil
	}

	err = svc.Restart(rejoinCtx, project.Name, api.RestartOptions{Project: project, Services: detached})
	if err != nil {
		return fmt.Errorf("compose restart: %w", err)
	}

	zerolog.Ctx(ctx).Debug().
		Strs("services", detached).
		Msg("Restarted Compose services detached from the namespaces they join")

	return nil
}

// keptServices returns the services with a container that must not restart.
//
// Parameters:
//   - project: The project, whose depends_on entries have restart: true where
//     Compose restarts the dependent too.
//   - summaries: The containers of the project's services.
//   - req: The apply request, which holds the containers to keep running and the
//     listed containers.
//
// Returns:
//   - []string: Service names, one for each such container.
func keptServices(project *composeTypes.Project, summaries []api.ContainerSummary, req Request) []string {
	// restartsWith reports whether Compose restarts a container together with
	// a service.
	restartsWith := func(c *container.Container, service string) bool {
		return slices.ContainsFunc(summaries, func(summary api.ContainerSummary) bool {
			return summary.ID == string(c.ID()) && project.Services[summary.Service].DependsOn[service].Restart
		})
	}

	var names []string

	for _, summary := range summaries {
		_, keep := req.KeepRunning[container.ContainerID(summary.ID)]

		// A restart gives the container new IPC and PID namespaces. Watchtower
		// doesn't reconnect the containers that use the old ones, and the end
		// of a PID namespace kills every process in it.
		if keep || slices.ContainsFunc(req.Listed, func(c *container.Container) bool {
			joined := c.IPCAndPIDContainers()

			return c.IsRunning() && (slices.Contains(joined, summary.ID) || slices.Contains(joined, summary.Name)) &&
				!restartsWith(c, summary.Service)
		}) {
			names = append(names, summary.Service)
		}
	}

	return names
}

// detachedServices returns the services with a container that started before the
// container whose namespaces it joins.
//
// Docker starts the joined container first, so the other order means that the
// joined container has started again since then.
//
// Parameters:
//   - ctx: Cancellation and timeout.
//   - svc: Compose service.
//   - engine: Docker API client that inspects the containers.
//   - project: The applied services and their dependencies.
//   - services: The services that join namespaces and the ones they join.
//
// Returns:
//   - []string: Names of the detached services, sorted.
//   - error: Non-nil when Docker cannot list or inspect the containers.
func detachedServices(
	ctx context.Context,
	svc api.Compose,
	engine dockerClient.APIClient,
	project *composeTypes.Project,
	services []string,
) ([]string, error) {
	summaries, err := serviceContainers(ctx, svc, project, services)
	if err != nil {
		return nil, err
	}

	running := make(map[string]*container.Container, len(summaries))
	serviceOf := make(map[string]string, len(summaries))

	for _, summary := range summaries {
		if summary.State != dockerContainer.StateRunning {
			continue
		}

		c, err := inspectContainer(ctx, engine, summary.ID)
		if err != nil {
			return nil, err
		}

		running[summary.ID] = c
		serviceOf[summary.ID] = summary.Service
	}

	var detached []string

	for containerID, c := range running {
		started, _ := c.StartedAt()

		for _, joinedID := range append(c.IPCAndPIDContainers(), c.NetworkContainer()) {
			joined, runs := running[joinedID]
			if !runs {
				continue
			}

			if joinedStart, known := joined.StartedAt(); known && started.Before(joinedStart) {
				detached = append(detached, serviceOf[containerID])
			}
		}
	}

	slices.Sort(detached)

	return slices.Compact(detached), nil
}

// joinedNamespaces returns what a service joins the network, IPC, or PID
// namespace of.
//
// Parameters:
//   - service: Compose service.
//   - prefix: [composeTypes.ServicePrefix] or [composeTypes.ContainerPrefix].
//
// Returns:
//   - []string: Names of the services or containers, one for each namespace.
func joinedNamespaces(service *composeTypes.ServiceConfig, prefix string) []string {
	var names []string

	for _, mode := range []string{service.NetworkMode, service.Ipc, service.Pid} {
		if name, joins := strings.CutPrefix(mode, prefix); joins {
			names = append(names, name)
		}
	}

	return names
}

// joinsNetwork reports whether a service or one of its pre_start hooks joins a
// network.
//
// Parameters:
//   - service: Compose service.
//   - key: Key of the network in the Compose file.
//
// Returns:
//   - bool: True when an apply of the service needs the network.
func joinsNetwork(service *composeTypes.ServiceConfig, key string) bool {
	if _, joins := service.Networks[key]; joins {
		return true
	}

	// A hook runs in a container of its own, which can join more networks.
	return slices.ContainsFunc(service.PreStart, func(hook composeTypes.PreStartHook) bool {
		_, joins := hook.Networks[key]

		return joins
	})
}

// prepareBuilds changes the project so that an apply rebuilds each image of its
// services once, and returns the services to build.
//
// Parameters:
//   - project: Project scoped to the services of the apply, changed in place.
//   - services: Services the apply builds.
//
// Returns:
//   - []string: Sorted service names without duplicates. A service that the
//     scoped project disables can build the image of an enabled one.
func prepareBuilds(project *composeTypes.Project, services []string) []string {
	shareBuildContexts(project)

	// Compose builds every service when the list is empty, so a service without
	// a build section stays in it.
	builders := make([]string, 0, len(services))
	for _, name := range services {
		builders = append(builders, imageBuilder(project, name))
	}

	slices.Sort(builders)
	builders = slices.Compact(builders)

	// Compose up skips the build of an image that exists locally, unless the
	// service's pull policy is build. Without this, an apply after the first
	// build would recreate the containers from the image of an older commit.
	// A dependency that builds no image for the apply isn't changed, so compose up
	// can still pull its missing image when it has to create that container.
	for _, name := range slices.Concat(services, builders) {
		for _, group := range []composeTypes.Services{project.Services, project.DisabledServices} {
			if service, ok := group[name]; ok && service.Build != nil {
				service.PullPolicy = composeTypes.PullPolicyBuild
				group[name] = service
			}
		}
	}

	// A service that the apply leaves out can build an image too. Compose then
	// fails when one of its dependencies belongs to an inactive profile, although
	// a build needs none of them.
	for name, service := range project.DisabledServices {
		service.DependsOn = nil
		project.DisabledServices[name] = service
	}

	return builders
}

// shareBuildContexts replaces each service that a build uses as a context with
// the service that builds its image.
//
// Compose adds these services to the build. Without the replacement, it could
// build an image a second time with another service that shares it.
//
// Parameters:
//   - project: Loaded project, changed in place.
func shareBuildContexts(project *composeTypes.Project) {
	// A replacement can make the build settings of two services equal, so they
	// share an image from then on and the contexts need another pass. The passes
	// end because each replacement comes earlier in the order of names.
	for changed := true; changed; {
		changed = false

		for _, service := range project.AllServices() {
			if service.Build == nil {
				continue
			}

			for key, source := range service.Build.AdditionalContexts {
				name, ok := strings.CutPrefix(source, composeTypes.ServicePrefix)
				if !ok {
					continue
				}

				if builder := imageBuilder(project, name); builder != name {
					service.Build.AdditionalContexts[key] = composeTypes.ServicePrefix + builder
					changed = true
				}
			}
		}
	}
}

// imageBuilder returns the service that builds the image of a service.
//
// Services with the same image name, platform, and build settings share one
// build. Compose writes the service's name into each image it builds, so
// separate builds give different images. The image name then refers to the last
// one built, and compose up recreates the containers that run another one.
//
// Parameters:
//   - project: Loaded project.
//   - name: Service that needs the image.
//
// Returns:
//   - string: The first of these services by name, or the service itself when it
//     has no build section.
func imageBuilder(project *composeTypes.Project, name string) string {
	// Services that the apply leaves out count too. A retry can leave out a
	// stopped service, and that must not change the builder.
	all := project.AllServices()

	service := all[name]
	if service.Build == nil {
		return name
	}

	builder := name

	for other, candidate := range all {
		if other < builder &&
			candidate.Platform == service.Platform &&
			api.GetImageNameOrDefault(candidate, project.Name) == api.GetImageNameOrDefault(service, project.Name) &&
			reflect.DeepEqual(candidate.Build, service.Build) {
			builder = other
		}
	}

	return builder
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

// listApplied returns the containers of the project's services after compose
// up. That includes the dependencies, which compose up and the restart of
// detached services can start too.
//
// Parameters:
//   - ctx: Cancellation and timeout.
//   - svc: Compose service.
//   - engine: Docker API client that inspects the running containers.
//   - project: The applied services and their dependencies.
//
// Returns:
//   - Report: The services and their instances.
//   - error: Non-nil when compose ps fails.
func listApplied(
	ctx context.Context,
	svc api.Compose,
	engine dockerClient.APIClient,
	project *composeTypes.Project,
) (Report, error) {
	services := project.ServiceNames()

	summaries, err := serviceContainers(ctx, svc, project, services)
	if err != nil {
		return Report{}, err
	}

	images, err := svc.Images(ctx, project.Name, api.ImagesOptions{Services: services})
	if err != nil {
		zerolog.Ctx(ctx).Debug().Err(err).Msg("Failed to list Compose images. Image IDs from that call will be omitted.")

		images = nil
	}

	out := make([]Container, 0, len(summaries))

	for _, summary := range summaries {
		applied := Container{
			Inspected: nil,
			Project:   project.Name,
			Service:   summary.Service,
			Name:      summary.Name,
			ID:        container.ContainerID(summary.ID),
			ImageID:   appliedImageID(summary, images),
			Running:   summary.State == dockerContainer.StateRunning || summary.State == dockerContainer.StatePaused,
		}

		if applied.Running {
			c, err := inspectContainer(ctx, engine, summary.ID)
			if err != nil {
				zerolog.Ctx(ctx).Debug().Err(err).Msg("Failed to inspect a Compose container after compose up")
			} else {
				applied.Inspected = c
			}
		}

		out = append(out, applied)
	}

	return Report{Project: project.Name, Services: services, Containers: out, Waiting: nil}, nil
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
//   - Report: The services and their instances.
//   - error: Non-nil when compose ps fails.
func listBuilt(
	ctx context.Context,
	svc api.Compose,
	engine dockerClient.APIClient,
	project *composeTypes.Project,
	services []string,
) (Report, error) {
	summaries, err := serviceContainers(ctx, svc, project, services)
	if err != nil {
		return Report{}, err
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
			Inspected: nil,
			Project:   project.Name,
			Service:   summary.Service,
			Name:      summary.Name,
			ID:        container.ContainerID(summary.ID),
			ImageID:   built[summary.Service],
			Running:   summary.State == dockerContainer.StateRunning || summary.State == dockerContainer.StatePaused,
		})
	}

	return Report{Project: project.Name, Services: services, Containers: out, Waiting: nil}, nil
}

// serviceContainers returns the containers of the services, running or not,
// without those of docker compose run.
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

	// Compose lists its one-off containers here too, although compose up neither
	// starts nor replaces them.
	return slices.DeleteFunc(summaries, func(summary api.ContainerSummary) bool {
		return composeLabels.IsOneOff(summary.Labels)
	}), nil
}

// inspectContainer returns the current state of a container.
//
// Parameters:
//   - ctx: Cancellation and timeout. Its logger becomes the container's logger.
//   - engine: Docker API client that inspects the container.
//   - containerID: ID of the container.
//
// Returns:
//   - *container.Container: The container, without image metadata.
//   - error: Non-nil when Docker cannot inspect the container.
func inspectContainer(ctx context.Context, engine dockerClient.APIClient, containerID string) (*container.Container, error) {
	inspected, err := engine.ContainerInspect(ctx, containerID, dockerClient.ContainerInspectOptions{})
	if err != nil {
		return nil, fmt.Errorf("inspect container %s: %w", containerID, withContextError(ctx, err))
	}

	return container.NewContainer(zerolog.Ctx(ctx), &inspected.Container, nil), nil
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
