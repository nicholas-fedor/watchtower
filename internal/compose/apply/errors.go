package apply

import "errors"

// Errors for applying a Compose project.
var (
	// errNilProject indicates injectLabels was called with a nil project.
	errNilProject = errors.New("compose project is nil")
	// errNoComposeServices indicates Apply was called with no service names.
	errNoComposeServices = errors.New("no compose services to apply")
	// errEmptyProjectName indicates the loaded project has no name, so compose start cannot find its containers.
	errEmptyProjectName = errors.New("compose project name is empty")
	// errExportEnvFailed indicates a Docker environment variable could not be set or unset.
	errExportEnvFailed = errors.New("failed to update environment variable")
	// errContainerExited indicates a started container exited with a code other than 0.
	errContainerExited = errors.New("container exited with an error")
	// errContainerMissing indicates a started service has no container.
	errContainerMissing = errors.New("service has no container")
	// errContainerUnhealthy indicates the health check of a started container failed.
	errContainerUnhealthy = errors.New("container is unhealthy")
)
