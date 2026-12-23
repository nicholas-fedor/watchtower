package runtime

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"
	"time"

	"github.com/rs/zerolog"

	dockerClient "github.com/moby/moby/client"
)

// containerRuntime represents the type of container runtime detected.
type containerRuntime int

const (
	// runtimeUnknown indicates no container runtime has been detected.
	runtimeUnknown containerRuntime = iota
	// runtimeDocker indicates Docker is the container runtime.
	runtimeDocker
	// runtimePodman indicates Podman is the container runtime.
	runtimePodman
)

// versionTimeout bounds the version request, since the caller's own deadline also
// covers the daemon calls that follow.
const versionTimeout = 10 * time.Second

// IsPodman reports whether the container runtime is Podman.
//
// The daemon's own answer decides. When it doesn't answer within 10 seconds, the
// marker files and the environment identify the runtime that Watchtower runs on,
// which can differ from the runtime of a remote daemon.
//
// Parameters:
//   - log: Logger for detection diagnostics.
//   - ctx: Context for cancellation and timeout control.
//   - api: Docker API client for API-based detection.
//   - fsys: Filesystem rooted at "/" that holds the runtime marker files.
//
// Returns:
//   - podman: True if Podman is detected, false otherwise.
//   - confirmed: True if the daemon answered. Otherwise a later call can return
//     a different result.
func IsPodman(
	log *zerolog.Logger,
	ctx context.Context,
	api dockerClient.APIClient,
	fsys fs.FS,
) (podman, confirmed bool) { //nolint:nonamedreturns // Same-type returns need names.
	podman, err := detectRuntimeByAPI(log, ctx, api)
	if err == nil {
		return podman, true
	}

	runtime, err := detectRuntimeByMarker(log, fsys)
	if err != nil {
		log.Debug().Err(err).Msg("Failed to read the container runtime marker files")
	}

	if runtime != runtimeUnknown {
		return runtime == runtimePodman, false
	}

	return detectRuntimeByEnv(log), false
}

// detectRuntimeByMarker checks for container runtime marker files.
//
// It first checks for Podman's marker file, then checks for Docker's marker file.
// If either check returns a non-NotExist error (e.g., permission denied), an error
// is returned with details about which path failed.
//
// Parameters:
//   - log: Logger for detection diagnostics.
//   - fsys: Filesystem rooted at "/" that holds the runtime marker files.
//
// Returns:
//   - containerRuntime: The detected container runtime (runtimePodman, runtimeDocker, or runtimeUnknown).
//   - error: Non-nil if checking fails with a non-NotExist error, nil on success.
func detectRuntimeByMarker(log *zerolog.Logger, fsys fs.FS) (containerRuntime, error) {
	// Check for Podman marker file
	_, podmanErr := fs.Stat(fsys, "run/.containerenv")
	if podmanErr == nil {
		log.Debug().Msg("Detected Podman via marker file /run/.containerenv")

		return runtimePodman, nil
	}

	// Check for Docker marker file
	_, dockerErr := fs.Stat(fsys, ".dockerenv")
	if dockerErr == nil {
		log.Debug().Msg("Detected Docker via marker file /.dockerenv")

		return runtimeDocker, nil
	}

	// Both checks failed - determine if it's due to missing files or actual errors
	podmanNotExist := errors.Is(podmanErr, os.ErrNotExist)
	dockerNotExist := errors.Is(dockerErr, os.ErrNotExist)

	// If both files simply don't exist, that's expected (not an error)
	if podmanNotExist && dockerNotExist {
		return runtimeUnknown, nil
	}

	// At least one check returned a non-NotExist error (e.g., permission denied)
	// Build an informative error message
	switch {
	case !podmanNotExist && dockerNotExist:
		// Podman check failed with non-NotExist error
		return runtimeUnknown, fmt.Errorf(
			"failed to check Podman marker file /run/.containerenv: %w",
			podmanErr,
		)
	case podmanNotExist && !dockerNotExist:
		// Docker check failed with non-NotExist error
		return runtimeUnknown, fmt.Errorf(
			"failed to check Docker marker file /.dockerenv: %w",
			dockerErr,
		)
	default:
		// Both checks failed with non-NotExist errors
		return runtimeUnknown, fmt.Errorf(
			"failed to check marker files: /run/.containerenv: %w, /.dockerenv: %w",
			podmanErr,
			dockerErr,
		)
	}
}

// detectRuntimeByEnv reports whether the environment indicates Podman.
//
// It checks if the container environment variable, which Podman sets, or its
// uppercase form is "podman" or "oci", both of which indicate Podman is the
// container runtime.
//
// Parameters:
//   - log: Logger for detection diagnostics.
//
// Returns:
//   - bool: True if the environment variable indicates Podman, false otherwise.
func detectRuntimeByEnv(log *zerolog.Logger) bool {
	for _, key := range []string{"container", "CONTAINER"} {
		value := os.Getenv(key)
		if value == "podman" || value == "oci" {
			log.Debug().
				Str("variable", key).
				Msg("Detected Podman via container environment variable")

			return true
		}
	}

	return false
}

// detectRuntimeByAPI asks the daemon whether it is Podman.
//
// Podman lists a "Podman Engine" component in its version. The daemon's info
// doesn't identify it, since it has only the host's name and a bare version.
//
// Parameters:
//   - log: Logger for detection diagnostics.
//   - ctx: Context for cancellation and timeout control.
//   - api: Docker API client to query.
//
// Returns:
//   - bool: True if the daemon is Podman, false otherwise.
//   - error: Non-nil if the daemon doesn't answer within 10 seconds, nil on
//     success.
func detectRuntimeByAPI(log *zerolog.Logger, ctx context.Context, api dockerClient.APIClient) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, versionTimeout)
	defer cancel()

	version, err := api.ServerVersion(ctx, dockerClient.ServerVersionOptions{})
	if err != nil {
		log.Debug().
			Err(err).
			Msg("Failed to get server version for Podman detection")

		return false, fmt.Errorf("failed to get server version: %w", err)
	}

	for _, component := range version.Components {
		if strings.Contains(strings.ToLower(component.Name), "podman") {
			log.Debug().
				Str("component", component.Name).
				Msg("Detected Podman via API version components")

			return true, nil
		}
	}

	log.Debug().Msg("Detected Docker via API version components")

	return false, nil
}
