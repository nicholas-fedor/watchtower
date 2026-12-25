package client

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/moby/moby/api/types/storage"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	cerrdefs "github.com/containerd/errdefs"
	dockerspec "github.com/moby/docker-image-spec/specs-go/v1"
	dockerContainer "github.com/moby/moby/api/types/container"
	dockerImage "github.com/moby/moby/api/types/image"
	dockerMount "github.com/moby/moby/api/types/mount"
	dockerClient "github.com/moby/moby/client"

	composeLabels "github.com/nicholas-fedor/watchtower/internal/compose/labels"
	"github.com/nicholas-fedor/watchtower/internal/container"
	"github.com/nicholas-fedor/watchtower/internal/container/filters"
	"github.com/nicholas-fedor/watchtower/internal/container/labels"
	mockContainer "github.com/nicholas-fedor/watchtower/internal/container/mocks"
	"github.com/nicholas-fedor/watchtower/internal/testutil/containerfixture"
	"github.com/nicholas-fedor/watchtower/internal/testutil/logcapture"
	"github.com/nicholas-fedor/watchtower/internal/testutil/modelfixture"
)

// testContainerID is the ID of the container the client tests list and inspect.
const testContainerID = "test-container-id"

// Test_listSourceContainers verifies the status filters the container list
// request carries for each client option, that a 404 from the list counts as
// no containers, and that a container whose image cannot be inspected is
// warned about only when it passes the filter.
func Test_listSourceContainers(t *testing.T) {
	t.Parallel()

	// expectListed expects one container list request filtered by exactly
	// the given statuses, and answers it with the test container. It also
	// expects the list of every container, and the list of stopped
	// containers when the statuses leave them out.
	expectListed := func(api *mockContainer.MockAPIClient, statuses ...string) {
		api.EXPECT().ContainerList(mock.Anything, dockerClient.ContainerListOptions{Filters: statusFilters(statuses...)}).
			Return(dockerClient.ContainerListResult{Items: []dockerContainer.Summary{
				{ID: testContainerID, Names: []string{"/test-container"}, State: "running"},
			}}, nil).Once()
		expectImagesInUse(api)

		if !slices.Contains(statuses, "exited") {
			expectLabeledStopped(api)
		}
	}

	// expectInspects expects the inspects of the test container and its image.
	expectInspects := func(api *mockContainer.MockAPIClient) {
		api.EXPECT().ContainerInspect(mock.Anything, testContainerID, dockerClient.ContainerInspectOptions{}).
			Return(dockerClient.ContainerInspectResult{Container: dockerContainer.InspectResponse{
				ID:    testContainerID,
				Name:  "/test-container",
				Image: "test-image:latest",
				State: &dockerContainer.State{
					Status:  "running",
					Running: true,
				},
				HostConfig: &dockerContainer.HostConfig{},
				Config: &dockerContainer.Config{
					Image: "test-image:latest",
				},
			}}, nil).Once()
		api.EXPECT().ImageInspect(mock.Anything, "test-image:latest").
			Return(dockerClient.ImageInspectResult{ID: "test-image-id"}, nil).Once()
	}

	t.Run("no custom filter with default ClientOptions", func(t *testing.T) {
		t.Parallel()

		t.Run("should list only running containers", func(t *testing.T) {
			t.Parallel()

			api := newDockerAPI(t)
			expectListed(api, "running")
			expectInspects(api)

			containers, err := listSourceContainers(newTestLogger(t), t.Context(), api, ClientOptions{}, nil, &imageInfoStore{})
			require.NoError(t, err)
			require.Len(t, containers, 1)
		})
	})

	t.Run("no custom filter with IncludeStopped=true", func(t *testing.T) {
		t.Parallel()

		t.Run("should list running, created, and exited containers", func(t *testing.T) {
			t.Parallel()

			api := newDockerAPI(t)
			expectListed(api, "running", "created", "exited")
			expectInspects(api)

			containers, err := listSourceContainers(newTestLogger(t), t.Context(), api, ClientOptions{IncludeStopped: true}, nil, &imageInfoStore{})
			require.NoError(t, err)
			require.Len(t, containers, 1)
		})
	})

	t.Run("no custom filter with IncludeRestarting=true", func(t *testing.T) {
		t.Parallel()

		t.Run("should list running and restarting containers", func(t *testing.T) {
			t.Parallel()

			api := newDockerAPI(t)
			expectListed(api, "running", "restarting")
			expectInspects(api)

			containers, err := listSourceContainers(newTestLogger(t), t.Context(), api, ClientOptions{IncludeRestarting: true}, nil, &imageInfoStore{})
			require.NoError(t, err)
			require.Len(t, containers, 1)
		})
	})

	t.Run("with custom filter (filters.NoFilter)", func(t *testing.T) {
		t.Parallel()

		t.Run("should list containers and apply custom filter", func(t *testing.T) {
			t.Parallel()

			api := newDockerAPI(t)
			expectListed(api, "running")
			expectInspects(api)

			containers, err := listSourceContainers(newTestLogger(t), t.Context(), api, ClientOptions{}, filters.NoFilter, &imageInfoStore{})
			require.NoError(t, err)
			require.Len(t, containers, 1)
		})
	})

	t.Run("Docker API returns 404 NotFound for container list", func(t *testing.T) {
		t.Parallel()

		t.Run("should return empty container list without error", func(t *testing.T) {
			t.Parallel()

			// The strict mock fails on a second list request, which a daemon
			// that answers the first one with not found is not sent.
			api := newDockerAPI(t)
			expectImagesInUse(api)
			api.EXPECT().ContainerList(mock.Anything, mock.Anything).
				Return(dockerClient.ContainerListResult{}, notFoundError("page not found")).Once()

			containers, err := listSourceContainers(newTestLogger(t), t.Context(), api, ClientOptions{}, nil, &imageInfoStore{})
			require.NoError(t, err)
			assert.Empty(t, containers)
		})
	})

	t.Run("image inspection fails", func(t *testing.T) {
		t.Parallel()

		t.Run("should not warn for containers excluded by the filter", func(t *testing.T) {
			t.Parallel()

			api := newDockerAPI(t)
			expectListed(api, "running")
			expectMissingImage(api)

			log, logBuf := logcapture.New(zerolog.WarnLevel)
			excludeAll := filters.FilterByDisableNames(log, []string{"test-container"}, filters.NoFilter)

			containers, err := listSourceContainers(log, t.Context(), api, ClientOptions{}, excludeAll, &imageInfoStore{})
			require.NoError(t, err)
			assert.Empty(t, containers)
			assert.NotContains(t, logBuf.String(), "Failed to retrieve image info")
		})

		// The listener gets a container that the filter leaves out.
		t.Run("should report a container that the filter leaves out", func(t *testing.T) {
			t.Parallel()

			api := newDockerAPI(t)
			expectListed(api, "running")
			expectMissingImage(api)

			log := newTestLogger(t)
			excludeAll := filters.FilterByDisableNames(log, []string{"test-container"}, filters.NoFilter)

			var reported []string

			opts := ClientOptions{OnContainerInspected: func(c *container.Container) {
				reported = append(reported, c.Name())
			}}

			containers, err := listSourceContainers(log, t.Context(), api, opts, excludeAll, &imageInfoStore{})
			require.NoError(t, err)
			assert.Empty(t, containers)
			assert.Equal(t, []string{"test-container"}, reported)
		})

		t.Run("should warn for containers that pass the filter", func(t *testing.T) {
			t.Parallel()

			api := newDockerAPI(t)
			expectListed(api, "running")
			expectMissingImage(api)

			log, logBuf := logcapture.New(zerolog.WarnLevel)

			containers, err := listSourceContainers(log, t.Context(), api, ClientOptions{}, nil, &imageInfoStore{})
			require.NoError(t, err)
			require.Len(t, containers, 1)

			logged := logBuf.String()
			assert.Contains(t, logged, "Failed to retrieve image info")
			// The warning must identify the container by name and image, not just by ID.
			assert.Contains(t, logged, "test-container")
			assert.Contains(t, logged, "test-image:latest")
		})
	})
}

// Test_buildListFilterArgs verifies which container statuses the list filter
// requests for each combination of client options and runtime, including that
// Podman never gets the restarting status.
func Test_buildListFilterArgs(t *testing.T) {
	t.Parallel()

	t.Run("includes running status always", func(t *testing.T) {
		t.Parallel()

		opts := ClientOptions{}
		filterArgs := buildListFilterArgs(opts, false)
		statuses := getStatusFilterKeys(filterArgs)
		assert.Contains(t, statuses, "running")
	})

	t.Run("includes created and exited when IncludeStopped is true", func(t *testing.T) {
		t.Parallel()

		opts := ClientOptions{IncludeStopped: true}
		filterArgs := buildListFilterArgs(opts, false)
		statuses := getStatusFilterKeys(filterArgs)
		assert.Contains(t, statuses, "created")
		assert.Contains(t, statuses, "exited")
		assert.Contains(t, statuses, "running")
	})

	t.Run("does not include created and exited when IncludeStopped is false", func(t *testing.T) {
		t.Parallel()

		opts := ClientOptions{IncludeStopped: false}
		filterArgs := buildListFilterArgs(opts, false)
		statuses := getStatusFilterKeys(filterArgs)
		assert.NotContains(t, statuses, "created")
		assert.NotContains(t, statuses, "exited")
		assert.Contains(t, statuses, "running")
	})

	t.Run("includes restarting when IncludeRestarting is true and isPodman is false", func(t *testing.T) {
		t.Parallel()

		opts := ClientOptions{IncludeRestarting: true}
		filterArgs := buildListFilterArgs(opts, false)
		statuses := getStatusFilterKeys(filterArgs)
		assert.Contains(t, statuses, "restarting")
		assert.Contains(t, statuses, "running")
	})

	t.Run("does not include restarting when IncludeRestarting is false", func(t *testing.T) {
		t.Parallel()

		opts := ClientOptions{IncludeRestarting: false}
		filterArgs := buildListFilterArgs(opts, false)
		statuses := getStatusFilterKeys(filterArgs)
		assert.NotContains(t, statuses, "restarting")
		assert.Contains(t, statuses, "running")
	})

	t.Run("does not include restarting when isPodman is true regardless of IncludeRestarting", func(t *testing.T) {
		t.Parallel()

		opts := ClientOptions{IncludeRestarting: true}
		filterArgs := buildListFilterArgs(opts, true)
		statuses := getStatusFilterKeys(filterArgs)
		assert.NotContains(t, statuses, "restarting")
		assert.Contains(t, statuses, "running")
	})

	t.Run("includes all statuses when IncludeStopped and IncludeRestarting are true and isPodman is false", func(t *testing.T) {
		t.Parallel()

		opts := ClientOptions{IncludeStopped: true, IncludeRestarting: true}
		filterArgs := buildListFilterArgs(opts, false)
		statuses := getStatusFilterKeys(filterArgs)
		assert.Contains(t, statuses, "running")
		assert.Contains(t, statuses, "created")
		assert.Contains(t, statuses, "exited")
		assert.Contains(t, statuses, "restarting")
	})

	t.Run("includes running, created, exited but not restarting when IncludeStopped is true, IncludeRestarting is true, and isPodman is true", func(t *testing.T) {
		t.Parallel()

		opts := ClientOptions{IncludeStopped: true, IncludeRestarting: true}
		filterArgs := buildListFilterArgs(opts, true)
		statuses := getStatusFilterKeys(filterArgs)
		assert.Contains(t, statuses, "running")
		assert.Contains(t, statuses, "created")
		assert.Contains(t, statuses, "exited")
		assert.NotContains(t, statuses, "restarting")
	})
}

// sourceInspect returns the inspect response of a source container on
// test-image:latest.
//
// Parameters:
//   - name: Docker name of the container.
//   - running: Whether the container is running.
//   - hostConfig: Host configuration of the container.
//
// Returns:
//   - dockerContainer.InspectResponse: Inspect response of testContainerID.
func sourceInspect(name string, running bool, hostConfig *dockerContainer.HostConfig) dockerContainer.InspectResponse {
	status := dockerContainer.StateRunning
	if !running {
		status = dockerContainer.StateExited
	}

	return dockerContainer.InspectResponse{
		ID:         testContainerID,
		Name:       name,
		Image:      "test-image:latest",
		State:      &dockerContainer.State{Status: status, Running: running},
		HostConfig: hostConfig,
		Config:     &dockerContainer.Config{Image: "test-image:latest"},
	}
}

// stoppedInspect returns the inspect response of a labeled, exited container
// on test-image:latest.
//
// Parameters:
//   - id: ID of the container.
//   - containerLabels: Labels of the container.
//
// Returns:
//   - dockerContainer.InspectResponse: Inspect response of the container.
func stoppedInspect(id string, containerLabels map[string]string) dockerContainer.InspectResponse {
	info := sourceInspect("/init", false, &dockerContainer.HostConfig{})
	info.ID = id
	info.Config.Labels = containerLabels

	return info
}

// expectInspect expects one inspect of the container and answers it with info
// and err.
//
// Parameters:
//   - api: Mocked Docker API.
//   - containerID: ID of the container to inspect.
//   - info: Inspect response.
//   - err: Error the inspect returns.
func expectInspect(api *mockContainer.MockAPIClient, containerID string, info dockerContainer.InspectResponse, err error) {
	api.EXPECT().ContainerInspect(mock.Anything, containerID, dockerClient.ContainerInspectOptions{}).
		Return(dockerClient.ContainerInspectResult{Container: info}, err).Once()
}

// expectTestImage expects one inspect of test-image:latest and answers it with
// the image test-image-id.
//
// Parameters:
//   - api: Mocked Docker API.
func expectTestImage(api *mockContainer.MockAPIClient) {
	api.EXPECT().ImageInspect(mock.Anything, "test-image:latest").
		Return(dockerClient.ImageInspectResult{ID: "test-image-id"}, nil).Once()
}

// TestGetSourceContainer verifies that a source container is inspected with
// its image, keeps working without image info, has its network mode and
// volumes-from references rewritten from IDs to names where they resolve, and
// fails when the container inspect fails.
func TestGetSourceContainer(t *testing.T) {
	t.Parallel()

	const (
		appID = "9b738d6a78250d731816cc5020d8cfaf55e605cd510f4d4662688bd9a6c4e0c7"
		dbID  = "a1b2c3d4e5f60718293a4b5c6d7e8f901234567890abcdef1234567890abcd"
		// missingID is a volumes-from source that no longer exists.
		missingID = "deadbeefdeadbeefdeadbeefdeadbeefdeadbeefdeadbeefdeadbeefdeadbeef"
	)

	// expectNamed expects one inspect of a referenced container and answers
	// it with the container's name.
	expectNamed := func(api *mockContainer.MockAPIClient, id, name string) {
		expectInspect(api, id, dockerContainer.InspectResponse{ID: id, Name: name}, nil)
	}

	// expectMissing expects one inspect of a referenced container that no
	// longer exists.
	expectMissing := func(api *mockContainer.MockAPIClient, id string) {
		expectInspect(api, id, dockerContainer.InspectResponse{}, notFoundError("No such container"))
	}

	// volumesFrom returns the volumes-from host config of the source.
	volumesFrom := func(entries ...string) *dockerContainer.HostConfig {
		return &dockerContainer.HostConfig{VolumesFrom: entries}
	}

	t.Run("retrieving a running container successfully", func(t *testing.T) {
		t.Parallel()

		t.Run("should return container with image info", func(t *testing.T) {
			t.Parallel()

			api := newDockerAPI(t)
			expectInspect(api, testContainerID, sourceInspect("/test-watchtower", true, &dockerContainer.HostConfig{}), nil)
			expectTestImage(api)

			c, err := getSourceContainer(newTestLogger(t), t.Context(), api, testContainerID, newImageLookup(&imageInfoStore{}), nil)
			require.NoError(t, err)
			require.NotNil(t, c)
			assert.Equal(t, container.ContainerID(testContainerID), c.ID())
			assert.Equal(t, "test-watchtower", c.Name())
			assert.Equal(t, container.ImageID("test-image-id"), c.ImageID())
		})
	})

	t.Run("retrieving a stopped container successfully", func(t *testing.T) {
		t.Parallel()

		t.Run("should return container without image info when ImageInspect fails", func(t *testing.T) {
			t.Parallel()

			api := newDockerAPI(t)
			expectInspect(api, testContainerID, sourceInspect("/test-watchtower", false, &dockerContainer.HostConfig{}), nil)
			api.EXPECT().ImageInspect(mock.Anything, "test-image:latest").
				Return(dockerClient.ImageInspectResult{}, daemonError("image not found")).Once()

			c, err := getSourceContainer(newTestLogger(t), t.Context(), api, testContainerID, newImageLookup(&imageInfoStore{}), nil)
			require.NoError(t, err)
			require.NotNil(t, c)
			assert.Equal(t, container.ContainerID(testContainerID), c.ID())
			assert.Equal(t, container.ImageID(""), c.ImageID())
		})
	})

	t.Run("container has network mode requiring resolution", func(t *testing.T) {
		t.Parallel()

		t.Run("should resolve network container name without its leading slash", func(t *testing.T) {
			t.Parallel()

			const parentID = "parent-container-id"

			api := newDockerAPI(t)
			expectInspect(api, testContainerID, sourceInspect("/test-watchtower", true, &dockerContainer.HostConfig{
				NetworkMode: dockerContainer.NetworkMode("container:" + parentID),
			}), nil)
			expectNamed(api, parentID, "/parent-container")
			expectTestImage(api)

			c, err := getSourceContainer(newTestLogger(t), t.Context(), api, testContainerID, newImageLookup(&imageInfoStore{}), nil)
			require.NoError(t, err)
			require.NotNil(t, c)
			assert.Equal(t, dockerContainer.NetworkMode("container:parent-container"), c.ContainerInfo().HostConfig.NetworkMode)
		})
	})

	t.Run("container has network mode naming a removed container", func(t *testing.T) {
		t.Parallel()

		// A running container without its network is worth a warning. A
		// stopped one stays as it is until it is recreated, so it is logged
		// at debug and keeps the removed container's ID.
		for _, running := range []bool{true, false} {
			t.Run(fmt.Sprintf("running %t", running), func(t *testing.T) {
				t.Parallel()

				const parentID = "removed-container-id"

				api := newDockerAPI(t)
				expectInspect(api, testContainerID, sourceInspect("/torrent", running, &dockerContainer.HostConfig{
					NetworkMode: dockerContainer.NetworkMode("container:" + parentID),
				}), nil)
				expectMissing(api, parentID)
				expectTestImage(api)

				log, logBuf := logcapture.NewJSON(zerolog.DebugLevel)

				c, err := getSourceContainer(log, t.Context(), api, testContainerID, newImageLookup(&imageInfoStore{}), nil)
				require.NoError(t, err)
				assert.Equal(t, dockerContainer.NetworkMode("container:"+parentID), c.ContainerInfo().HostConfig.NetworkMode)

				wantLevel := "debug"
				if running {
					wantLevel = "warn"
				}

				assert.Equal(t, []string{wantLevel},
					logcapture.Levels(t, logBuf.String(), "Unable to resolve network container"))
			})
		}
	})

	// The listener gets the container before the client logs a line about it
	// by name, at any level. The lines of the failed image inspect and of
	// the failed resolutions all follow it.
	t.Run("container is reported before a line names it", func(t *testing.T) {
		t.Parallel()

		const parentID = "removed-container-id"

		api := newDockerAPI(t)
		expectInspect(api, testContainerID, sourceInspect("/torrent", true, &dockerContainer.HostConfig{
			NetworkMode: dockerContainer.NetworkMode("container:" + parentID),
			VolumesFrom: []string{parentID},
		}), nil)
		expectMissing(api, parentID)
		expectMissing(api, parentID)
		api.EXPECT().ImageInspect(mock.Anything, "test-image:latest").
			Return(dockerClient.ImageInspectResult{}, notFoundError("No such image")).Once()

		log, logBuf := logcapture.New(zerolog.DebugLevel)

		var (
			reported     []string
			loggedBefore string
		)

		c, err := getSourceContainer(log, t.Context(), api, testContainerID, newImageLookup(&imageInfoStore{}),
			func(c *container.Container) {
				reported = append(reported, c.Name())
				loggedBefore = logBuf.String()
			})
		require.NoError(t, err)
		assert.Equal(t, []string{c.Name()}, reported)
		assert.NotContains(t, loggedBefore, c.Name())

		logged := logBuf.String()
		assert.Contains(t, logged, "Created new container instance")
		assert.Contains(t, logged, "Failed to retrieve image info")
		assert.Contains(t, logged, "Unable to resolve network container")
		assert.Contains(t, logged, "Unable to resolve volumes-from container")
	})

	t.Run("container has volumes-from requiring resolution", func(t *testing.T) {
		t.Parallel()

		t.Run("should rewrite volumes-from container ID to name", func(t *testing.T) {
			t.Parallel()

			api := newDockerAPI(t)
			expectInspect(api, testContainerID, sourceInspect("/nextcloud-nginx", true, volumesFrom(appID+":rw")), nil)
			expectNamed(api, appID, "/nextcloud-app")
			expectTestImage(api)

			c, err := getSourceContainer(newTestLogger(t), t.Context(), api, testContainerID, newImageLookup(&imageInfoStore{}), nil)
			require.NoError(t, err)
			assert.Equal(t, []string{"nextcloud-app:rw"}, c.ContainerInfo().HostConfig.VolumesFrom)
			assert.Equal(t, []string{"nextcloud-app:rw"}, c.GetCreateHostConfig().VolumesFrom)
		})

		t.Run("should leave volumes-from ID when the source cannot be resolved", func(t *testing.T) {
			t.Parallel()

			api := newDockerAPI(t)
			expectInspect(api, testContainerID, sourceInspect("/nextcloud-nginx", true, volumesFrom(appID)), nil)
			expectMissing(api, appID)
			expectTestImage(api)

			c, err := getSourceContainer(newTestLogger(t), t.Context(), api, testContainerID, newImageLookup(&imageInfoStore{}), nil)
			require.NoError(t, err)
			assert.Equal(t, []string{appID}, c.ContainerInfo().HostConfig.VolumesFrom)
		})

		t.Run("should rewrite volumes-from IDs and preserve ro mode", func(t *testing.T) {
			t.Parallel()

			api := newDockerAPI(t)
			expectInspect(api, testContainerID, sourceInspect("/nextcloud-nginx", true, volumesFrom(appID+":ro")), nil)
			expectNamed(api, appID, "/nextcloud-app")
			expectTestImage(api)

			c, err := getSourceContainer(newTestLogger(t), t.Context(), api, testContainerID, newImageLookup(&imageInfoStore{}), nil)
			require.NoError(t, err)
			assert.Equal(t, []string{"nextcloud-app:ro"}, c.ContainerInfo().HostConfig.VolumesFrom)
		})

		t.Run("should rewrite multiple volumes-from entries independently", func(t *testing.T) {
			t.Parallel()

			api := newDockerAPI(t)
			expectInspect(api, testContainerID, sourceInspect("/nextcloud-nginx", true, volumesFrom(appID+":rw", dbID)), nil)
			expectNamed(api, appID, "/nextcloud-app")
			expectNamed(api, dbID, "/nextcloud-db")
			expectTestImage(api)

			c, err := getSourceContainer(newTestLogger(t), t.Context(), api, testContainerID, newImageLookup(&imageInfoStore{}), nil)
			require.NoError(t, err)
			assert.Equal(t, []string{"nextcloud-app:rw", "nextcloud-db"}, c.ContainerInfo().HostConfig.VolumesFrom)
		})

		t.Run("should record the mount destinations of the resolved sources", func(t *testing.T) {
			t.Parallel()

			api := newDockerAPI(t)
			expectInspect(api, testContainerID, sourceInspect("/nextcloud-nginx", true, volumesFrom(appID+":ro", missingID)), nil)
			expectInspect(api, appID, dockerContainer.InspectResponse{
				ID:   appID,
				Name: "/nextcloud-app",
				Mounts: []dockerContainer.MountPoint{
					{Type: dockerMount.TypeVolume, Name: "app-data", Destination: "/var/www/html/"},
					{Type: dockerMount.TypeBind, Source: "/srv/config", Destination: "/config"},
				},
			}, nil)
			expectMissing(api, missingID)
			expectTestImage(api)

			c, err := getSourceContainer(newTestLogger(t), t.Context(), api, testContainerID, newImageLookup(&imageInfoStore{}), nil)
			require.NoError(t, err)
			assert.Equal(t, []string{"/var/www/html", "/config"}, c.VolumesFromDestinations())
		})

		t.Run("should rewrite resolved volumes-from entries and leave unresolved IDs", func(t *testing.T) {
			t.Parallel()

			api := newDockerAPI(t)
			expectInspect(api, testContainerID, sourceInspect("/nextcloud-nginx", true, volumesFrom(appID+":rw", missingID)), nil)
			expectNamed(api, appID, "/nextcloud-app")
			expectMissing(api, missingID)
			expectTestImage(api)

			c, err := getSourceContainer(newTestLogger(t), t.Context(), api, testContainerID, newImageLookup(&imageInfoStore{}), nil)
			require.NoError(t, err)
			assert.Equal(t, []string{"nextcloud-app:rw", missingID}, c.ContainerInfo().HostConfig.VolumesFrom)
		})
	})

	t.Run("container ID is invalid", func(t *testing.T) {
		t.Parallel()

		t.Run("should return error for 404 not found", func(t *testing.T) {
			t.Parallel()

			api := newDockerAPI(t)
			expectInspect(api, "invalid-container-id", dockerContainer.InspectResponse{}, notFoundError("No such container"))

			c, err := getSourceContainer(newTestLogger(t), t.Context(), api, "invalid-container-id", newImageLookup(&imageInfoStore{}), nil)
			require.ErrorContains(t, err, "failed to inspect container")
			assert.Nil(t, c)
		})
	})

	t.Run("API connection fails", func(t *testing.T) {
		t.Parallel()

		t.Run("should return error for connection timeout", func(t *testing.T) {
			t.Parallel()

			api := newDockerAPI(t)
			expectInspect(api, testContainerID, dockerContainer.InspectResponse{}, daemonError("gateway timeout"))

			c, err := getSourceContainer(newTestLogger(t), t.Context(), api, testContainerID, newImageLookup(&imageInfoStore{}), nil)
			require.ErrorContains(t, err, "failed to inspect container")
			assert.Nil(t, c)
		})
	})

	t.Run("response is malformed", func(t *testing.T) {
		t.Parallel()

		t.Run("should return error for invalid JSON", func(t *testing.T) {
			t.Parallel()

			// The SDK reports a response it cannot decode as an error.
			api := newDockerAPI(t)
			expectInspect(api, testContainerID, dockerContainer.InspectResponse{},
				errors.New("invalid character 'j' looking for beginning of value"))

			c, err := getSourceContainer(newTestLogger(t), t.Context(), api, testContainerID, newImageLookup(&imageInfoStore{}), nil)
			require.ErrorContains(t, err, "failed to inspect container")
			assert.Nil(t, c)
		})
	})
}

// Test_stopAndRemoveSourceContainer verifies that the function stops a running
// container with its signal and timeout and then force-removes it, with
// volumes when asked. It stops a container Docker removes on exit and waits
// until Docker has removed it. It also reports stop and remove failures.
func Test_stopAndRemoveSourceContainer(t *testing.T) {
	t.Parallel()

	// running returns a running container with the given updates.
	running := func(updates ...containerfixture.Update) *container.Container {
		return modelfixture.Container(append([]containerfixture.Update{containerfixture.WithContainerState(dockerContainer.State{Running: true})}, updates...)...)
	}

	t.Run("stopping and removing a running container successfully with removeVolumes=false", func(t *testing.T) {
		t.Parallel()

		t.Run("should stop and remove the container without error", func(t *testing.T) {
			t.Parallel()

			api := newDockerAPI(t)
			expectStop(api, mockContainerID, 10, nil)
			expectRemove(api, false, nil)

			err := stopAndRemoveSourceContainer(newTestLogger(t), t.Context(), api, running(), 10*time.Second, false)
			require.NoError(t, err)
		})
	})

	t.Run("stopping and removing a running container successfully with removeVolumes=true", func(t *testing.T) {
		t.Parallel()

		t.Run("should stop and remove the container with volume removal", func(t *testing.T) {
			t.Parallel()

			api := newDockerAPI(t)
			expectStop(api, mockContainerID, 10, nil)
			expectRemove(api, true, nil)

			err := stopAndRemoveSourceContainer(newTestLogger(t), t.Context(), api, running(), 10*time.Second, true)
			require.NoError(t, err)
		})
	})

	t.Run("stopping fails", func(t *testing.T) {
		t.Parallel()

		t.Run("should return an error without attempting removal", func(t *testing.T) {
			t.Parallel()

			api := newDockerAPI(t)
			expectStop(api, mockContainerID, 10, daemonError("stop failed"))

			err := stopAndRemoveSourceContainer(newTestLogger(t), t.Context(), api, running(), 10*time.Second, false)
			require.ErrorContains(t, err, "failed to stop container")
		})
	})

	t.Run("removing fails", func(t *testing.T) {
		t.Parallel()

		t.Run("should return an error after successful stop", func(t *testing.T) {
			t.Parallel()

			api := newDockerAPI(t)
			expectStop(api, mockContainerID, 10, nil)
			expectRemove(api, false, daemonError("remove failed"))
			expectInspect(api, mockContainerID, inspectedIn(dockerContainer.StateExited), nil)

			err := stopAndRemoveSourceContainer(newTestLogger(t), t.Context(), api, running(), 10*time.Second, false)
			require.ErrorContains(t, err, "failed to remove container")
		})
	})

	// A removal call that fails may leave the daemon removing the container,
	// or the container dead. The function counts the container as removed
	// once the daemon finishes removing it.
	t.Run("removal call fails", func(t *testing.T) {
		t.Parallel()

		deadline := fmt.Errorf("remove container: %w", context.DeadlineExceeded)
		retryErr := daemonError("driver failed to remove root filesystem")

		settles := []struct {
			name string
			// state is the container's state after the failed call, nil for
			// a container the daemon no longer has.
			state *dockerContainer.ContainerState
			// wait is the outcome of the wait for a removal under way.
			wait *dockerContainer.WaitResponse
			// retries expects a second forced removal.
			retries bool
			// retryFails fails the second forced removal.
			retryFails bool
			// wantErr expects the removal to fail.
			wantErr bool
		}{
			{name: "should count a container the daemon removed anyway as removed"},
			{name: "should wait for a removal under way", state: new(dockerContainer.StateRemoving), wait: &removedWait},
			{name: "should report a removal under way that fails", state: new(dockerContainer.StateRemoving), wait: &failedRemovalWait, wantErr: true},
			{name: "should remove a dead container once more", state: new(dockerContainer.StateDead), retries: true},
			{name: "should report a dead container it cannot remove", state: new(dockerContainer.StateDead), retries: true, retryFails: true, wantErr: true},
			{name: "should report a container the daemon still has", state: new(dockerContainer.StateExited), wantErr: true},
		}

		for _, tt := range settles {
			t.Run(tt.name, func(t *testing.T) {
				t.Parallel()

				api := newDockerAPI(t)
				expectStop(api, mockContainerID, 10, nil)
				expectRemove(api, true, deadline)

				if tt.state == nil {
					expectInspect(api, mockContainerID, dockerContainer.InspectResponse{}, notFoundError("No such container: "+mockContainerID))
				} else {
					expectInspect(api, mockContainerID, inspectedIn(*tt.state), nil)
				}

				if tt.wait != nil {
					expectWait(api, tt.wait, nil)
				}

				if tt.retries {
					var err error
					if tt.retryFails {
						err = retryErr
					}

					expectRemove(api, true, err)
				}

				err := stopAndRemoveSourceContainer(newTestLogger(t), t.Context(), api, running(), 10*time.Second, true)
				if tt.wantErr {
					require.ErrorIs(t, err, context.DeadlineExceeded)

					if tt.retryFails {
						require.ErrorContains(t, err, retryErr.Error())
					}

					return
				}

				require.NoError(t, err)
			})
		}

		t.Run("should settle with a context the failed call has not used up", func(t *testing.T) {
			t.Parallel()

			ctx, cancel := context.WithCancel(t.Context())

			api := newDockerAPI(t)
			expectStop(api, mockContainerID, 10, nil)
			expectRemove(api, true, context.Canceled).Run(func(mock.Arguments) { cancel() })

			var inspectCtxErr error

			api.EXPECT().ContainerInspect(mock.Anything, mockContainerID, dockerClient.ContainerInspectOptions{}).
				RunAndReturn(func(ctx context.Context, _ string, _ dockerClient.ContainerInspectOptions) (dockerClient.ContainerInspectResult, error) {
					inspectCtxErr = ctx.Err()

					return dockerClient.ContainerInspectResult{}, notFoundError("No such container: " + mockContainerID)
				}).Once()

			err := stopAndRemoveSourceContainer(newTestLogger(t), ctx, api, running(), 10*time.Second, true)
			require.NoError(t, err)
			assert.NoError(t, inspectCtxErr)
		})

		t.Run("should give up on a removal under way after a minute", func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				api := newDockerAPI(t)
				expectStop(api, mockContainerID, 10, nil)
				expectRemove(api, true, deadline)
				expectInspect(api, mockContainerID, inspectedIn(dockerContainer.StateRemoving), nil)
				expectWait(api, nil, nil)

				start := time.Now()

				err := stopAndRemoveSourceContainer(newTestLogger(t), t.Context(), api, running(), 10*time.Second, true)
				require.ErrorIs(t, err, context.DeadlineExceeded)
				assert.Equal(t, time.Minute, time.Since(start))
			})
		})
	})

	t.Run("container has AutoRemove enabled", func(t *testing.T) {
		t.Parallel()

		// The function waits for Docker to remove a running AutoRemove
		// container after it stops. It removes the container itself when that
		// removal or the wait fails. A container Docker removed in the
		// meantime counts as removed.
		waits := []struct {
			name     string
			response *dockerContainer.WaitResponse
			err      error
			// removes expects an explicit removal.
			removes bool
			// removeErr is the explicit removal's error.
			removeErr error
			// wantErr is the error text expected, empty for none.
			wantErr string
		}{
			{name: "should wait for Docker to remove it", response: &removedWait},
			{name: "should remove it when Docker's removal failed", response: &failedRemovalWait, removes: true},
			{name: "should remove it when the wait fails", err: daemonError("server error"), removes: true},
			{
				name:      "should count a container Docker removed meanwhile as removed",
				err:       daemonError("server error"),
				removes:   true,
				removeErr: notFoundError("No such container: " + mockContainerID),
			},
			{
				name:      "should report an explicit removal that fails",
				response:  &failedRemovalWait,
				removes:   true,
				removeErr: daemonError("removal failed"),
				wantErr:   "failed to remove container: Error response from daemon: removal failed",
			},
		}

		for _, tt := range waits {
			t.Run(tt.name, func(t *testing.T) {
				t.Parallel()

				api := newDockerAPI(t)
				expectStop(api, mockContainerID, 10, nil)
				expectWait(api, tt.response, tt.err)

				if tt.removes {
					expectRemove(api, true, tt.removeErr)
				}

				if tt.wantErr != "" {
					expectInspect(api, mockContainerID, inspectedIn(dockerContainer.StateExited), nil)
				}

				err := stopAndRemoveSourceContainer(newTestLogger(t), t.Context(), api, running(containerfixture.WithAutoRemove(true)), 10*time.Second, true)
				if tt.wantErr == "" {
					require.NoError(t, err)

					return
				}

				require.EqualError(t, err, tt.wantErr)
			})
		}

		t.Run("should drain a wait it leaves unread", func(t *testing.T) {
			t.Parallel()

			// The stop finds the container already gone and returns before
			// reading the wait's outcome. A wait left blocked fails the bubble.
			synctest.Test(t, func(t *testing.T) {
				api := newDockerAPI(t)
				expectWait(api, &removedWait, nil)
				expectStop(api, mockContainerID, 10, notFoundError("No such container: "+mockContainerID))

				err := stopAndRemoveSourceContainer(newTestLogger(t), t.Context(), api, running(containerfixture.WithAutoRemove(true)), 10*time.Second, true)
				require.True(t, cerrdefs.IsNotFound(err), "error: %v", err)
			})
		})

		t.Run("should register the wait before the stop", func(t *testing.T) {
			t.Parallel()

			// A wait registered after the stop could miss a removal that
			// fails before it, and then wait for a removal that never comes.
			api := newDockerAPI(t)
			mock.InOrder(
				expectWait(api, &removedWait, nil),
				expectStop(api, mockContainerID, 10, nil),
			)

			err := stopAndRemoveSourceContainer(newTestLogger(t), t.Context(), api, running(containerfixture.WithAutoRemove(true)), 10*time.Second, true)
			require.NoError(t, err)
		})

		t.Run("should end the wait in time for its own removal before the deadline", func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
				defer cancel()

				api := newDockerAPI(t)
				expectStop(api, mockContainerID, 10, nil)
				expectWait(api, nil, nil)

				var removeCtxErr error

				expectRemove(api, true, nil).Run(func(args mock.Arguments) {
					removeCtxErr = args.Get(0).(context.Context).Err()
				})

				start := time.Now()

				err := stopAndRemoveSourceContainer(newTestLogger(t), ctx, api, running(containerfixture.WithAutoRemove(true)), 10*time.Second, true)
				require.NoError(t, err)
				assert.Equal(t, 20*time.Second, time.Since(start), "the wait leaves 10 seconds before the deadline")
				assert.NoError(t, removeCtxErr, "the removal runs before the deadline")
			})
		})

		t.Run("should not wait for a daemon that does not accept the wait", func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				api := newDockerAPI(t)
				api.EXPECT().ContainerWait(mock.Anything, mockContainerID, dockerClient.ContainerWaitOptions{
					Condition: dockerContainer.WaitConditionRemoved,
				}).RunAndReturn(func(ctx context.Context, _ string, _ dockerClient.ContainerWaitOptions) dockerClient.ContainerWaitResult {
					// The daemon never answers. The call returns only when its
					// context ends.
					<-ctx.Done()

					errs := make(chan error, 1)
					errs <- ctx.Err()

					return dockerClient.ContainerWaitResult{Result: make(chan dockerContainer.WaitResponse), Error: errs}
				}).Once()
				expectStop(api, mockContainerID, 10, nil)
				expectRemove(api, true, nil)

				start := time.Now()

				err := stopAndRemoveSourceContainer(newTestLogger(t), t.Context(), api, running(containerfixture.WithAutoRemove(true)), 10*time.Second, true)
				require.NoError(t, err)
				assert.Equal(t, 10*time.Second, time.Since(start))
			})
		})

		t.Run("should remove it after a minute without Docker's removal", func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				api := newDockerAPI(t)
				expectStop(api, mockContainerID, 10, nil)
				expectWait(api, nil, nil)
				expectRemove(api, true, nil)

				start := time.Now()

				err := stopAndRemoveSourceContainer(newTestLogger(t), t.Context(), api, running(containerfixture.WithAutoRemove(true)), 10*time.Second, true)
				require.NoError(t, err)
				assert.Equal(t, time.Minute, time.Since(start))
			})
		})

		t.Run("should remove explicitly when not running", func(t *testing.T) {
			t.Parallel()

			// AutoRemove does not apply to a container that never started.
			api := newDockerAPI(t)
			expectRemove(api, false, nil)

			c := modelfixture.Container(
				containerfixture.WithContainerState(dockerContainer.State{Running: false, Status: "created"}),
				containerfixture.WithAutoRemove(true),
			)

			err := stopAndRemoveSourceContainer(newTestLogger(t), t.Context(), api, c, 10*time.Second, false)
			require.NoError(t, err)
		})
	})

	t.Run("container HostConfig is nil", func(t *testing.T) {
		t.Parallel()

		t.Run("should stop and remove without panicking", func(t *testing.T) {
			t.Parallel()

			// A nil HostConfig is not AutoRemove, so the container is removed.
			api := newDockerAPI(t)
			expectStop(api, mockContainerID, 10, nil)
			expectRemove(api, true, nil)

			c := running(func(c *dockerContainer.InspectResponse, _ *dockerImage.InspectResponse) {
				c.HostConfig = nil
			})

			err := stopAndRemoveSourceContainer(newTestLogger(t), t.Context(), api, c, 10*time.Second, true)
			require.NoError(t, err)
		})
	})

	t.Run("container is not running", func(t *testing.T) {
		t.Parallel()

		t.Run("should skip stop and remove successfully", func(t *testing.T) {
			t.Parallel()

			api := newDockerAPI(t)
			expectRemove(api, true, nil)

			c := modelfixture.Container(containerfixture.WithContainerState(dockerContainer.State{Running: false}))

			err := stopAndRemoveSourceContainer(newTestLogger(t), t.Context(), api, c, 10*time.Second, true)
			require.NoError(t, err)
		})
	})

	t.Run("timeout is specified", func(t *testing.T) {
		t.Parallel()

		t.Run("should pass timeout to stop operation", func(t *testing.T) {
			t.Parallel()

			api := newDockerAPI(t)
			expectStop(api, mockContainerID, 30, nil)
			expectRemove(api, false, nil)

			err := stopAndRemoveSourceContainer(newTestLogger(t), t.Context(), api, running(), 30*time.Second, false)
			require.NoError(t, err)
		})
	})

	t.Run("container is not found during removal", func(t *testing.T) {
		t.Parallel()

		t.Run("should succeed as container is already gone", func(t *testing.T) {
			t.Parallel()

			api := newDockerAPI(t)
			expectStop(api, mockContainerID, 10, nil)
			expectRemove(api, false, notFoundError("No such container"))

			err := stopAndRemoveSourceContainer(newTestLogger(t), t.Context(), api, running(), 10*time.Second, false)
			require.NoError(t, err)
		})
	})

	t.Run("API connection fails during stop", func(t *testing.T) {
		t.Parallel()

		t.Run("should return error", func(t *testing.T) {
			t.Parallel()

			api := newDockerAPI(t)
			expectStop(api, mockContainerID, 10, daemonError("gateway timeout"))

			err := stopAndRemoveSourceContainer(newTestLogger(t), t.Context(), api, running(), 10*time.Second, false)
			require.ErrorContains(t, err, "failed to stop container")
		})
	})
}

// Test_stopSourceContainer verifies that a running container is stopped with
// its signal and timeout, that a stopped one is left alone, and that stop
// failures, including a container already gone, are reported.
func Test_stopSourceContainer(t *testing.T) {
	t.Parallel()

	// running returns a running container.
	running := func() *container.Container {
		return modelfixture.Container(containerfixture.WithContainerState(dockerContainer.State{Running: true}))
	}

	t.Run("stopping a linked restarting container", func(t *testing.T) {
		t.Parallel()

		t.Run("should log 'Stopping linked container' and succeed", func(t *testing.T) {
			t.Parallel()

			api := newDockerAPI(t)
			expectStop(api, mockContainerID, 10, nil)

			c := modelfixture.Container()
			c.SetLinkedToRestarting(true)

			log, logbuf := logcapture.New(zerolog.InfoLevel)

			err := stopSourceContainer(log, t.Context(), api, c, 10*time.Second)
			require.NoError(t, err)
			assert.Contains(t, logbuf.String(), "Stopping linked container")
		})

		// A rebound container keeps its image, so notifications must not
		// call it stale.
		t.Run("should log 'Stopping linked container' for a rebound container", func(t *testing.T) {
			t.Parallel()

			api := newDockerAPI(t)
			expectStop(api, mockContainerID, 10, nil)

			c := modelfixture.Container()
			c.SetRebinding(true)

			log, logbuf := logcapture.New(zerolog.InfoLevel)

			err := stopSourceContainer(log, t.Context(), api, c, 10*time.Second)
			require.NoError(t, err)
			assert.Contains(t, logbuf.String(), "Stopping linked container")
		})
	})

	t.Run("stopping a running container successfully", func(t *testing.T) {
		t.Parallel()

		t.Run("should stop the container without error", func(t *testing.T) {
			t.Parallel()

			api := newDockerAPI(t)
			expectStop(api, mockContainerID, 10, nil)

			err := stopSourceContainer(newTestLogger(t), t.Context(), api, running(), 10*time.Second)
			require.NoError(t, err)
		})
	})

	t.Run("stopping a container that fails", func(t *testing.T) {
		t.Parallel()

		t.Run("should return an error", func(t *testing.T) {
			t.Parallel()

			api := newDockerAPI(t)
			expectStop(api, mockContainerID, 10, daemonError("stop failed"))

			err := stopSourceContainer(newTestLogger(t), t.Context(), api, running(), 10*time.Second)
			require.ErrorContains(t, err, "failed to stop container")
		})
	})

	t.Run("stopping a container with timeout parameter", func(t *testing.T) {
		t.Parallel()

		t.Run("should pass the timeout to the Docker API", func(t *testing.T) {
			t.Parallel()

			api := newDockerAPI(t)
			expectStop(api, mockContainerID, 30, nil)

			err := stopSourceContainer(newTestLogger(t), t.Context(), api, running(), 30*time.Second)
			require.NoError(t, err)
		})
	})

	t.Run("stopping a container that is not running", func(t *testing.T) {
		t.Parallel()

		t.Run("should not attempt to stop and return no error", func(t *testing.T) {
			t.Parallel()

			// The mock has no expectations, so any Docker call fails the test.
			api := mockContainer.NewMockAPIClient(t)
			c := modelfixture.Container(containerfixture.WithContainerState(dockerContainer.State{Running: false}))

			err := stopSourceContainer(newTestLogger(t), t.Context(), api, c, 10*time.Second)
			require.NoError(t, err)
		})
	})

	t.Run("stopping a container that was removed between check and stop", func(t *testing.T) {
		t.Parallel()

		t.Run("should return a not-found error when Docker returns 404 NotFound", func(t *testing.T) {
			t.Parallel()

			api := newDockerAPI(t)
			expectStop(api, mockContainerID, 10, notFoundError("No such container"))

			err := stopSourceContainer(newTestLogger(t), t.Context(), api, running(), 10*time.Second)
			require.Error(t, err)
			assert.True(t, cerrdefs.IsNotFound(err))
		})
	})
}

// getStatusFilterKeys returns the statuses a container list filter requests.
//
// Parameters:
//   - f: Filter to read.
//
// Returns:
//   - []string: Requested statuses, in no particular order.
func getStatusFilterKeys(f dockerClient.Filters) []string {
	inner, ok := f["status"]
	if !ok {
		return nil
	}

	keys := make([]string, 0, len(inner))
	for k := range inner {
		keys = append(keys, k)
	}

	return keys
}

func TestCloneImageInspect_IsolatesMutations(t *testing.T) {
	t.Parallel()

	src := &dockerImage.InspectResponse{
		ID:          "sha256:abc",
		RepoDigests: []string{"app@sha256:abc"},
		RepoTags:    []string{"app:latest"},
		Config: &dockerspec.DockerOCIImageConfig{
			Env:        []string{"PATH=/usr/bin"},
			Cmd:        []string{"app"},
			Entrypoint: []string{"/bin/sh"},
			Labels:     map[string]string{"app": "web"},
			Volumes:    map[string]struct{}{"/data": {}},
			ExposedPorts: map[string]struct{}{
				"80/tcp": {},
			},
			Healthcheck: &dockerspec.HealthcheckConfig{Test: []string{"CMD", "true"}},
		},
		GraphDriver: &storage.DriverData{
			Name: "overlay2",
			Data: map[string]string{"MergedDir": "/var/lib/docker/overlay2/abc"},
		},
	}

	cloned := cloneImageInspect(src)
	require.NotNil(t, cloned)
	require.NotSame(t, src, cloned)

	cloned.RepoDigests[0] = "app@sha256:mutated"
	cloned.RepoTags = append(cloned.RepoTags, "app:dev")
	cloned.Config.Env[0] = "PATH=/mutated"
	cloned.Config.Cmd[0] = "mutated"
	cloned.Config.Entrypoint[0] = "/bin/mutated"
	cloned.Config.Labels["app"] = "mutated"
	cloned.Config.Volumes["/tmp"] = struct{}{}
	delete(cloned.Config.ExposedPorts, "80/tcp")
	cloned.Config.Healthcheck.Test[0] = "NONE"
	cloned.GraphDriver.Data["MergedDir"] = "/mutated"

	require.Equal(t, []string{"app@sha256:abc"}, src.RepoDigests)
	require.Equal(t, []string{"app:latest"}, src.RepoTags)
	require.Equal(t, []string{"PATH=/usr/bin"}, src.Config.Env)
	require.Equal(t, []string{"app"}, src.Config.Cmd)
	require.Equal(t, []string{"/bin/sh"}, src.Config.Entrypoint)
	require.Equal(t, map[string]string{"app": "web"}, src.Config.Labels)
	require.Equal(t, map[string]struct{}{"/data": {}}, src.Config.Volumes)
	require.Equal(t, map[string]struct{}{"80/tcp": {}}, src.Config.ExposedPorts)
	require.Equal(t, []string{"CMD", "true"}, src.Config.Healthcheck.Test)
	require.Equal(t, "/var/lib/docker/overlay2/abc", src.GraphDriver.Data["MergedDir"])
	require.Nil(t, cloneImageInspect(nil))
}

// newListingAPI returns a mocked Docker API that lists one running container
// of the image imageID and answers the inspect of that image once. The list of
// every container, which a listing that succeeds makes, also has containers
// of the other images in use.
//
// Parameters:
//   - t: Test the mock belongs to.
//   - imageID: ID of the container's image.
//   - err: Error the image inspect fails with, or nil to return image info with
//     the image's ID.
//   - otherImagesInUse: IDs of the images other containers run.
//
// Returns:
//   - *mockContainer.MockAPIClient: Mocked Docker API.
func newListingAPI(t *testing.T, imageID string, err error, otherImagesInUse ...string) *mockContainer.MockAPIClient {
	t.Helper()

	api := newDockerAPI(t)
	expectImagesInUse(api, append([]string{imageID}, otherImagesInUse...)...).Maybe()
	expectLabeledStopped(api).Maybe()
	api.EXPECT().ContainerList(mock.Anything, mock.Anything).
		Return(dockerClient.ContainerListResult{Items: []dockerContainer.Summary{{ID: testContainerID}}}, nil).Once()
	api.EXPECT().ContainerInspect(mock.Anything, testContainerID, dockerClient.ContainerInspectOptions{}).
		Return(dockerClient.ContainerInspectResult{Container: dockerContainer.InspectResponse{
			ID:         testContainerID,
			Name:       "/app",
			Image:      imageID,
			State:      &dockerContainer.State{Running: true},
			Config:     &dockerContainer.Config{Image: "app:latest"},
			HostConfig: &dockerContainer.HostConfig{},
		}}, nil).Once()

	result := dockerClient.ImageInspectResult{}
	if err == nil {
		result = inspected(imageID)
	}

	api.EXPECT().ImageInspect(mock.Anything, imageID).Return(result, err).Once()

	return api
}

// TestListSourceContainers_ImageInspectFailure verifies that a canceled or
// timed-out image inspect ends the listing with a listing error, while other
// failures leave the container without image info. Ending the listing keeps an
// interrupted scan from warning about every remaining container.
func TestListSourceContainers_ImageInspectFailure(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		// inspectErr is the error the image inspect fails with.
		inspectErr error
		// wantErr is the error the listing returns. Nil expects the container
		// without image info.
		wantErr error
	}{
		{
			name:       "canceled",
			inspectErr: fmt.Errorf("request canceled: %w", context.Canceled),
			wantErr:    context.Canceled,
		},
		{
			name:       "timed out",
			inspectErr: fmt.Errorf("request timed out: %w", context.DeadlineExceeded),
			wantErr:    context.DeadlineExceeded,
		},
		{
			name:       "image not found",
			inspectErr: fmt.Errorf("no such image: %w", cerrdefs.ErrNotFound),
		},
		{
			name:       "daemon error",
			inspectErr: errors.New("daemon error"),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var out bytes.Buffer

			log := zerolog.New(&out).Level(zerolog.WarnLevel)
			api := newListingAPI(t, "sha256:image", tt.inspectErr)

			containers, err := listSourceContainers(&log, t.Context(), api, ClientOptions{}, nil, &imageInfoStore{})

			if tt.wantErr != nil {
				require.ErrorIs(t, err, tt.wantErr)
				require.ErrorIs(t, err, errListContainersFailed)
				assert.Empty(t, containers)
				assert.NotContains(t, out.String(), "Failed to retrieve image info")

				return
			}

			require.NoError(t, err)
			require.Len(t, containers, 1)
			assert.False(t, containers[0].HasImageInfo())
			assert.Contains(t, out.String(), "Failed to retrieve image info")
		})
	}
}

// Test_listSourceContainers_stoppedByLabel verifies which stopped containers a
// listing returns while the include-stopped configuration option is off. The
// daemon selects the stopped containers that have the include-stopped label,
// and the listing returns the ones whose label is on and that pass the filter.
func Test_listSourceContainers_stoppedByLabel(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		labels map[string]string
		filter filters.Filter
		want   int
	}{
		{name: "label on", labels: map[string]string{labels.IncludeStopped: "true"}, want: 1},
		{name: "label off", labels: map[string]string{labels.IncludeStopped: "false"}},
		{
			name:   "label on, rejected by the filter",
			labels: map[string]string{labels.IncludeStopped: "true"},
			filter: func(filters.FilterableContainer) bool { return false },
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			const stoppedID = "stopped-container-id"

			api := newDockerAPI(t)
			expectImagesInUse(api)
			api.EXPECT().ContainerList(mock.Anything, dockerClient.ContainerListOptions{Filters: statusFilters("running")}).
				Return(dockerClient.ContainerListResult{}, nil).Once()
			expectLabeledStopped(api, dockerContainer.Summary{ID: stoppedID, State: dockerContainer.StateExited}).Once()
			expectInspect(api, stoppedID, stoppedInspect(stoppedID, tt.labels), nil)
			expectTestImage(api)

			containers, err := listSourceContainers(newTestLogger(t), t.Context(), api, ClientOptions{}, tt.filter, &imageInfoStore{})
			require.NoError(t, err)
			assert.Len(t, containers, tt.want)
		})
	}
}

// Test_listSourceContainers_listsRepeatedContainerOnce verifies that a
// container that both list requests return is inspected and listed once, so
// one inspected state decides whether it is listed. A labeled container that
// stops between the two requests is in both answers. The strict mock fails
// on a second inspect.
func Test_listSourceContainers_listsRepeatedContainerOnce(t *testing.T) {
	t.Parallel()

	const stoppedID = "stopped-container-id"

	included := map[string]string{labels.IncludeStopped: "true"}

	api := newDockerAPI(t)
	expectImagesInUse(api)
	api.EXPECT().ContainerList(mock.Anything, dockerClient.ContainerListOptions{Filters: statusFilters("running")}).
		Return(dockerClient.ContainerListResult{Items: []dockerContainer.Summary{{ID: stoppedID}}}, nil).Once()
	expectLabeledStopped(api, dockerContainer.Summary{ID: stoppedID, State: dockerContainer.StateExited}).Once()
	expectInspect(api, stoppedID, stoppedInspect(stoppedID, included), nil)
	expectTestImage(api)

	containers, err := listSourceContainers(newTestLogger(t), t.Context(), api, ClientOptions{}, nil, &imageInfoStore{})
	require.NoError(t, err)
	require.Len(t, containers, 1)
	assert.Equal(t, container.ContainerID(stoppedID), containers[0].ID())
}

// Test_listSourceContainers_restartingAtInspect verifies that a listing goes
// by a container's inspected state when the container began to restart after
// its list request. The listing leaves the container out unless the
// include-restarting configuration option is on, whichever request listed it.
func Test_listSourceContainers_restartingAtInspect(t *testing.T) {
	t.Parallel()

	const restartingID = "restarting-container-id"

	tests := []struct {
		name string
		opts ClientOptions
		// listedStopped has the list of labeled stopped containers return
		// the container, instead of the list by status.
		listedStopped bool
		want          int
	}{
		{name: "listed as running"},
		{name: "listed as stopped with the include-stopped label", listedStopped: true},
		{name: "listed as running, with the option on", opts: ClientOptions{IncludeRestarting: true}, want: 1},
		{
			name:          "listed as stopped with the include-stopped label, with the option on",
			opts:          ClientOptions{IncludeRestarting: true},
			listedStopped: true,
			want:          1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			statuses := []string{"running"}
			if tt.opts.IncludeRestarting {
				statuses = append(statuses, "restarting")
			}

			var byStatus, stopped []dockerContainer.Summary
			if tt.listedStopped {
				stopped = []dockerContainer.Summary{{ID: restartingID, State: dockerContainer.StateExited}}
			} else {
				byStatus = []dockerContainer.Summary{{ID: restartingID, State: dockerContainer.StateRunning}}
			}

			info := stoppedInspect(restartingID, map[string]string{labels.IncludeStopped: "true"})
			info.State = &dockerContainer.State{Status: dockerContainer.StateRestarting, Running: true, Restarting: true}

			api := newDockerAPI(t)
			expectImagesInUse(api)
			api.EXPECT().ContainerList(mock.Anything, dockerClient.ContainerListOptions{Filters: statusFilters(statuses...)}).
				Return(dockerClient.ContainerListResult{Items: byStatus}, nil).Once()
			expectLabeledStopped(api, stopped...).Once()
			expectInspect(api, restartingID, info, nil)
			expectTestImage(api)

			containers, err := listSourceContainers(newTestLogger(t), t.Context(), api, tt.opts, nil, &imageInfoStore{})
			require.NoError(t, err)
			assert.Len(t, containers, tt.want)
		})
	}
}

// Test_listSourceContainers_stoppedWithOptionOn verifies that the
// include-stopped configuration option lists the stopped containers in one
// request, and that label precedence lets a container's include-stopped label
// leave it out.
func Test_listSourceContainers_stoppedWithOptionOn(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name            string
		labelPrecedence bool
		want            int
	}{
		{name: "label off without precedence", want: 1},
		{name: "label off with precedence", labelPrecedence: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			const stoppedID = "stopped-container-id"

			excluded := map[string]string{labels.IncludeStopped: "false"}

			api := newDockerAPI(t)
			expectImagesInUse(api)
			api.EXPECT().
				ContainerList(mock.Anything, dockerClient.ContainerListOptions{Filters: statusFilters("running", "created", "exited")}).
				Return(dockerClient.ContainerListResult{Items: []dockerContainer.Summary{
					{ID: stoppedID, State: dockerContainer.StateExited},
				}}, nil).Once()
			expectInspect(api, stoppedID, stoppedInspect(stoppedID, excluded), nil)
			expectTestImage(api)

			opts := ClientOptions{IncludeStopped: true, LabelPrecedence: tt.labelPrecedence}

			containers, err := listSourceContainers(newTestLogger(t), t.Context(), api, opts, nil, &imageInfoStore{})
			require.NoError(t, err)
			assert.Len(t, containers, tt.want)
		})
	}
}

// Test_listSourceContainers_interruptedRecreation verifies that a listing with
// stopped containers leaves out a replacement that Compose never started while
// the old container is on the host, whether the listing has that container or
// not. When the search on the host fails, the listing's own containers decide.
// The other containers stay in the listing.
func Test_listSourceContainers_interruptedRecreation(t *testing.T) {
	t.Parallel()

	const (
		replacementID = "replacement-id"
		unrelatedID   = "unrelated-id"
		oldID         = "old-id"
	)

	replica := map[string]string{
		composeLabels.ComposeProjectLabel:    "web",
		composeLabels.ComposeServiceLabel:    "app",
		composeLabels.ComposeContainerNumber: "1",
	}

	labeled := maps.Clone(replica)
	labeled[composeLabels.ComposeReplaceLabel] = "app-1"

	otherProject := maps.Clone(replica)
	otherProject[composeLabels.ComposeProjectLabel] = "api"

	tests := []struct {
		name string
		// containerName is the replacement's name, the temporary one by default.
		containerName string
		// renamed is the replacement's name once Compose has finished it after
		// the inspect, if it has.
		renamed string
		state   dockerContainer.ContainerState
		// unlabeled is true for a replacement without the replace label.
		unlabeled bool
		// oldListed is true when the listing has the old container too.
		oldListed bool
		// others are the host's containers outside the listing.
		others  []dockerContainer.Summary
		hostErr error
		// want is true when the listing keeps the replacement.
		want bool
	}{
		{
			name:   "old container exists",
			state:  dockerContainer.StateCreated,
			others: []dockerContainer.Summary{{ID: "recreated", Names: []string{"/web-app-1"}, Labels: replica}},
		},
		{
			name:      "old container exists and the replacement has no replace label",
			state:     dockerContainer.StateCreated,
			unlabeled: true,
			others:    []dockerContainer.Summary{{ID: "0123456789abcdef", Names: []string{"/web-app-1"}, Labels: replica}},
		},
		{
			name:   "old container exists under another name",
			state:  dockerContainer.StateCreated,
			others: []dockerContainer.Summary{{ID: "0123456789abcdef", Names: []string{"/shop"}}},
		},
		{
			name:   "old container was recreated under another name",
			state:  dockerContainer.StateCreated,
			others: []dockerContainer.Summary{{ID: "recreated", Names: []string{"/shop"}, Labels: replica}},
		},
		{
			name:   "old container is gone",
			state:  dockerContainer.StateCreated,
			others: []dockerContainer.Summary{{ID: "other-id", Names: []string{"/web-app-2"}}},
			want:   true,
		},
		{
			name:   "another project has the final name",
			state:  dockerContainer.StateCreated,
			others: []dockerContainer.Summary{{ID: "other-id", Names: []string{"/web-app-1"}, Labels: otherProject}},
			want:   true,
		},
		{
			name:   "container without labels has the final name",
			state:  dockerContainer.StateCreated,
			others: []dockerContainer.Summary{{ID: "other-id", Names: []string{"/web-app-1"}}},
		},
		{
			name:  "old container couldn't be removed",
			state: dockerContainer.StateCreated,
			others: []dockerContainer.Summary{
				{ID: "0123456789abcdef", Names: []string{"/web-app-1"}, State: dockerContainer.StateDead},
			},
			want: true,
		},
		{
			name:    "replacement finished after its inspect",
			renamed: "/web-app-1",
			state:   dockerContainer.StateCreated,
			want:    true,
		},
		{
			name:   "replacement ran",
			state:  dockerContainer.StateExited,
			others: []dockerContainer.Summary{{ID: "0123456789abcdef", Names: []string{"/web-app-1"}}},
			want:   true,
		},
		{
			name:          "new replica",
			containerName: "/web-app-2",
			state:         dockerContainer.StateCreated,
			others:        []dockerContainer.Summary{{ID: "0123456789abcdef", Names: []string{"/web-app-1"}}},
			want:          true,
		},
		{
			name:      "old container is in the listing",
			state:     dockerContainer.StateCreated,
			oldListed: true,
		},
		{
			name:      "search on the host fails and the listing has the old container",
			state:     dockerContainer.StateCreated,
			oldListed: true,
			hostErr:   daemonError("list failed"),
		},
		{
			name:    "search on the host fails and the listing lacks the old container",
			state:   dockerContainer.StateCreated,
			hostErr: daemonError("list failed"),
			want:    true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			replacementLabels := labeled
			if tt.unlabeled {
				replacementLabels = replica
			}

			info := stoppedInspect(replacementID, replacementLabels)
			info.Name = cmp.Or(tt.containerName, "/0123456789ab_web-app-1")
			info.State.Status = tt.state

			listed := dockerContainer.Summary{ID: replacementID, Names: []string{info.Name}, State: tt.state, Labels: replacementLabels}

			onHost := listed
			onHost.Names = []string{cmp.Or(tt.renamed, info.Name)}

			unrelated := dockerContainer.Summary{ID: unrelatedID, Names: []string{"/unrelated"}, State: dockerContainer.StateExited}
			unrelatedInfo := stoppedInspect(unrelatedID, nil)
			unrelatedInfo.Name = "/unrelated"

			summaries := []dockerContainer.Summary{listed, unrelated}
			host := dockerClient.ContainerListResult{Items: append(tt.others, onHost, unrelated)}
			want := []container.ContainerID{unrelatedID}

			api := newDockerAPI(t)

			if tt.oldListed {
				old := dockerContainer.Summary{ID: oldID, Names: []string{"/web-app-1"}, State: dockerContainer.StateExited, Labels: replica}
				summaries = append(summaries, old)
				host.Items = append(host.Items, old)
				want = append(want, oldID)

				oldInfo := stoppedInspect(oldID, replica)
				oldInfo.Name = "/web-app-1"
				expectInspect(api, oldID, oldInfo, nil)
			}

			if tt.hostErr != nil {
				host.Items = nil
			}

			api.EXPECT().
				ContainerList(mock.Anything, dockerClient.ContainerListOptions{Filters: statusFilters("running", "created", "exited")}).
				Return(dockerClient.ContainerListResult{Items: summaries}, nil).Once()
			api.EXPECT().ContainerList(mock.Anything, dockerClient.ContainerListOptions{All: true}).Return(host, tt.hostErr)
			expectInspect(api, replacementID, info, nil)
			expectInspect(api, unrelatedID, unrelatedInfo, nil)
			expectTestImage(api)

			containers, err := listSourceContainers(newTestLogger(t), t.Context(), api, ClientOptions{IncludeStopped: true}, nil, &imageInfoStore{})
			require.NoError(t, err)

			got := make([]container.ContainerID, 0, len(containers))
			for _, c := range containers {
				got = append(got, c.ID())
			}

			if tt.want {
				want = append(want, replacementID)
			}

			assert.ElementsMatch(t, want, got)
		})
	}
}

// Test_listSourceContainers_stoppedListFails verifies that a listing fails
// when the list of stopped containers fails after the list of running
// containers succeeded. A not-found answer fails it too, so an update never
// goes ahead without the stopped containers that their labels include. The
// strict mock fails on an inspect, since a failed listing inspects nothing.
func Test_listSourceContainers_stoppedListFails(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		listErr error
	}{
		{name: "not found", listErr: notFoundError("page not found")},
		{name: "daemon error", listErr: daemonError("list failed")},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			api := newDockerAPI(t)
			api.EXPECT().ContainerList(mock.Anything, dockerClient.ContainerListOptions{Filters: statusFilters("running")}).
				Return(dockerClient.ContainerListResult{Items: []dockerContainer.Summary{{ID: testContainerID}}}, nil).Once()
			expectLabeledStopped(api).Return(dockerClient.ContainerListResult{}, tt.listErr).Once()

			containers, err := listSourceContainers(newTestLogger(t), t.Context(), api, ClientOptions{}, nil, &imageInfoStore{})

			require.ErrorIs(t, err, errListContainersFailed)
			require.ErrorIs(t, err, tt.listErr)
			assert.Nil(t, containers)
		})
	}
}

// TestListSourceContainers_imagesInUse verifies that a listing stores the image
// info of the images in use by the containers it finds, including the ones the
// filter leaves out, and that stored image info stands in when a later inspect
// of the same image fails. The containerd image store deletes a rebuilt image
// while a container still runs it. A canceled inspect still ends the listing.
// A listing keeps the image info of an image a container outside the listing
// runs and drops the image info of an unused image. A failed list of every
// container keeps all the stored image info and adds the listing's.
func TestListSourceContainers_imagesInUse(t *testing.T) {
	t.Parallel()

	notFound := fmt.Errorf("no such image: %w", cerrdefs.ErrNotFound)
	excludeAll := func(filters.FilterableContainer) bool { return false }

	t.Run("stored image info stands in for a deleted image", func(t *testing.T) {
		t.Parallel()

		imagesInUse := &imageInfoStore{}

		_, err := listSourceContainers(newTestLogger(t), t.Context(), newListingAPI(t, "sha256:image", nil), ClientOptions{}, excludeAll, imagesInUse)
		require.NoError(t, err)

		log, out := logcapture.New(zerolog.DebugLevel)

		containers, err := listSourceContainers(log, t.Context(), newListingAPI(t, "sha256:image", notFound), ClientOptions{}, nil, imagesInUse)
		require.NoError(t, err)
		require.Len(t, containers, 1)
		require.True(t, containers[0].HasImageInfo())
		assert.Equal(t, "sha256:image", containers[0].ImageInfo().ID)
		assert.Contains(t, out.String(), "Using image info from an earlier listing")
		assert.NotContains(t, out.String(), "Failed to retrieve image info")

		info, ok := imagesInUse.lookup("sha256:image")
		require.True(t, ok, "the restored image info was dropped")
		assert.Equal(t, "sha256:image", info.ID)
	})

	t.Run("a canceled inspect ends the listing", func(t *testing.T) {
		t.Parallel()

		imagesInUse := &imageInfoStore{}
		imagesInUse.add("sha256:image", &dockerImage.InspectResponse{ID: "sha256:image"})

		containers, err := listSourceContainers(newTestLogger(t), t.Context(),
			newListingAPI(t, "sha256:image", fmt.Errorf("request canceled: %w", context.Canceled)), ClientOptions{}, nil, imagesInUse)
		require.ErrorIs(t, err, context.Canceled)
		assert.Empty(t, containers)
	})

	t.Run("image info of an image no listed container uses is dropped", func(t *testing.T) {
		t.Parallel()

		imagesInUse := &imageInfoStore{}
		imagesInUse.add("sha256:image", &dockerImage.InspectResponse{ID: "sha256:image"})

		_, err := listSourceContainers(newTestLogger(t), t.Context(), newListingAPI(t, "sha256:other", nil), ClientOptions{}, nil, imagesInUse)
		require.NoError(t, err)

		_, ok := imagesInUse.lookup("sha256:image")
		assert.False(t, ok)

		_, ok = imagesInUse.lookup("sha256:other")
		assert.True(t, ok)
	})

	t.Run("image info of an image a container outside the listing runs is kept", func(t *testing.T) {
		t.Parallel()

		imagesInUse := &imageInfoStore{}
		imagesInUse.add("sha256:stopped", &dockerImage.InspectResponse{ID: "sha256:stopped"})

		_, err := listSourceContainers(newTestLogger(t), t.Context(),
			newListingAPI(t, "sha256:image", nil, "sha256:stopped"), ClientOptions{}, nil, imagesInUse)
		require.NoError(t, err)

		_, ok := imagesInUse.lookup("sha256:stopped")
		assert.True(t, ok)
	})

	t.Run("a failed list of every container keeps the stored image info and adds the listing's", func(t *testing.T) {
		t.Parallel()

		imagesInUse := &imageInfoStore{}
		imagesInUse.add("sha256:stored", &dockerImage.InspectResponse{ID: "sha256:stored"})

		api := newDockerAPI(t)
		api.EXPECT().ContainerList(mock.Anything, dockerClient.ContainerListOptions{All: true}).
			Return(dockerClient.ContainerListResult{}, daemonError("list failed")).Once()
		expectLabeledStopped(api)
		api.EXPECT().ContainerList(mock.Anything, mock.Anything).
			Return(dockerClient.ContainerListResult{Items: []dockerContainer.Summary{{ID: testContainerID}}}, nil).Once()
		api.EXPECT().ContainerInspect(mock.Anything, testContainerID, dockerClient.ContainerInspectOptions{}).
			Return(dockerClient.ContainerInspectResult{Container: dockerContainer.InspectResponse{
				ID:         testContainerID,
				Name:       "/app",
				Image:      "sha256:image",
				State:      &dockerContainer.State{Running: true},
				Config:     &dockerContainer.Config{Image: "app:latest"},
				HostConfig: &dockerContainer.HostConfig{},
			}}, nil).Once()
		api.EXPECT().ImageInspect(mock.Anything, "sha256:image").Return(inspected("sha256:image"), nil).Once()

		containers, err := listSourceContainers(newTestLogger(t), t.Context(), api, ClientOptions{}, nil, imagesInUse)
		require.NoError(t, err)
		require.Len(t, containers, 1)

		_, ok := imagesInUse.lookup("sha256:stored")
		assert.True(t, ok, "the stored image info was dropped")

		_, ok = imagesInUse.lookup("sha256:image")
		assert.True(t, ok, "the listing's image info was not added")
	})
}

// TestImageInfoStore_refresh verifies that a refresh keeps the image info added
// after its listing began, since that listing cannot have seen the container
// the image info belongs to, and drops the image info of unused images added
// earlier.
func TestImageInfoStore_refresh(t *testing.T) {
	t.Parallel()

	imagesInUse := &imageInfoStore{}
	imagesInUse.add("sha256:earlier", &dockerImage.InspectResponse{ID: "sha256:earlier"})

	since := imagesInUse.adds()
	imagesInUse.add("sha256:during", &dockerImage.InspectResponse{ID: "sha256:during"})
	imagesInUse.refresh(map[string]*dockerImage.InspectResponse{}, map[string]struct{}{}, since)

	_, ok := imagesInUse.lookup("sha256:during")
	assert.True(t, ok, "image info added during the listing was dropped")

	_, ok = imagesInUse.lookup("sha256:earlier")
	assert.False(t, ok, "image info of an image no container runs was kept")

	imagesInUse.refresh(map[string]*dockerImage.InspectResponse{}, map[string]struct{}{}, imagesInUse.adds())

	_, ok = imagesInUse.lookup("sha256:during")
	assert.False(t, ok, "a later listing kept image info no container runs")
}

// TestListSourceContainers_ContainerInspectFailure verifies that a failed
// container inspect ends the listing with an error that names both the listing
// and the inspect, while a container removed after the list call is skipped.
func TestListSourceContainers_ContainerInspectFailure(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		// inspectErr is the error the container inspect fails with.
		inspectErr error
		// wantErr is the listing's error text. Empty expects an empty listing.
		wantErr string
	}{
		{
			name:       "daemon error",
			inspectErr: errors.New("daemon error"),
			wantErr:    "failed to list containers: failed to inspect container: daemon error",
		},
		{
			name:       "container removed",
			inspectErr: notFoundError("No such container"),
			wantErr:    "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			api := newDockerAPI(t)
			expectImagesInUse(api).Maybe()
			expectLabeledStopped(api).Maybe()
			api.EXPECT().ContainerList(mock.Anything, mock.Anything).
				Return(dockerClient.ContainerListResult{Items: []dockerContainer.Summary{{ID: testContainerID}}}, nil).Once()
			expectInspect(api, testContainerID, dockerContainer.InspectResponse{}, tt.inspectErr)

			containers, err := listSourceContainers(newTestLogger(t), t.Context(), api, ClientOptions{}, nil, &imageInfoStore{})

			if tt.wantErr != "" {
				require.EqualError(t, err, tt.wantErr)
				require.ErrorIs(t, err, errListContainersFailed)
				require.ErrorIs(t, err, errInspectContainerFailed)
				assert.Empty(t, containers)

				return
			}

			require.NoError(t, err)
			assert.Empty(t, containers)
		})
	}
}

// Results of a wait for a container's removal.
var (
	// removedWait reports that Docker removed the container.
	removedWait = dockerContainer.WaitResponse{Error: nil, StatusCode: 0}
	// failedRemovalWait reports that Docker failed to remove the container.
	failedRemovalWait = dockerContainer.WaitResponse{
		Error:      &dockerContainer.WaitExitError{Message: "driver failed to remove root filesystem"},
		StatusCode: 0,
	}
)

// inspectedIn returns inspect data of the mock container in a state.
//
// Parameters:
//   - state: The container's state.
//
// Returns:
//   - dockerContainer.InspectResponse: The inspect data.
func inspectedIn(state dockerContainer.ContainerState) dockerContainer.InspectResponse {
	return dockerContainer.InspectResponse{
		ID:    mockContainerID,
		State: &dockerContainer.State{Status: state, Dead: state == dockerContainer.StateDead},
	}
}

// expectStop expects one stop of the container with the default stop signal
// and the given timeout, and answers it with err.
//
// Parameters:
//   - api: Mocked Docker API.
//   - containerID: ID of the container to stop.
//   - timeout: Stop timeout in seconds.
//   - err: Error the stop returns, nil for a successful stop.
//
// Returns:
//   - *mock.Call: The expectation, for ordering it against others.
func expectStop(api *mockContainer.MockAPIClient, containerID string, timeout int, err error) *mock.Call {
	return api.EXPECT().ContainerStop(mock.Anything, containerID, dockerClient.ContainerStopOptions{
		Signal:  "SIGTERM",
		Timeout: &timeout,
	}).Return(dockerClient.ContainerStopResult{}, err).Once()
}

// expectRemove expects one forced removal of the mock container and answers
// it with err.
//
// Parameters:
//   - api: Mocked Docker API.
//   - removeVolumes: Whether the removal also removes anonymous volumes.
//   - err: Error the removal returns, nil for a successful removal.
//
// Returns:
//   - *mock.Call: The expectation, for adding a check of its arguments.
func expectRemove(api *mockContainer.MockAPIClient, removeVolumes bool, err error) *mock.Call {
	return api.EXPECT().
		ContainerRemove(mock.Anything, mockContainerID, dockerClient.ContainerRemoveOptions{Force: true, RemoveVolumes: removeVolumes}).
		Return(dockerClient.ContainerRemoveResult{}, err).Once()
}

// expectWait expects one wait for the mock container's removal that ends with
// the response or the error passed to it. With neither, the wait ends only
// with the error of its context. As in the Docker client, a goroutine sends
// the outcome and blocks until the caller reads it.
//
// Parameters:
//   - api: Mocked Docker API.
//   - response: Result the wait returns, or nil.
//   - err: Error the wait returns when the caller passes no result, or nil.
//
// Returns:
//   - *mock.Call: The expectation, for ordering it against others.
func expectWait(api *mockContainer.MockAPIClient, response *dockerContainer.WaitResponse, err error) *mock.Call {
	return api.EXPECT().ContainerWait(mock.Anything, mockContainerID, dockerClient.ContainerWaitOptions{
		Condition: dockerContainer.WaitConditionRemoved,
	}).RunAndReturn(func(ctx context.Context, _ string, _ dockerClient.ContainerWaitOptions) dockerClient.ContainerWaitResult {
		result := make(chan dockerContainer.WaitResponse)
		errs := make(chan error, 1)

		go func() {
			switch {
			case response != nil:
				result <- *response
			case err != nil:
				errs <- err
			default:
				<-ctx.Done()

				errs <- ctx.Err()
			}
		}()

		return dockerClient.ContainerWaitResult{Result: result, Error: errs}
	}).Once()
}

// stopRemoveContainer returns a container in the given state for the stop and
// remove tests.
func stopRemoveContainer(running bool) *container.Container {
	return container.NewContainer(nil, &dockerContainer.InspectResponse{
		ID:         testContainerID,
		Name:       "/app",
		State:      &dockerContainer.State{Running: running},
		Config:     &dockerContainer.Config{Image: "app:latest"},
		HostConfig: &dockerContainer.HostConfig{AutoRemove: false},
	}, nil)
}

// TestStopAndRemoveSourceContainer_NotFound verifies that a container which no
// longer exists before Watchtower stops or removes it is reported as not
// found, while a container that disappears only after Watchtower stopped it
// counts as stopped and removed.
func TestStopAndRemoveSourceContainer_NotFound(t *testing.T) {
	t.Parallel()

	notFound := fmt.Errorf("no such container: %w", cerrdefs.ErrNotFound)

	tests := []struct {
		name      string
		running   bool
		stopErr   error
		removeErr error
		// wantNotFound expects a not-found error. Otherwise no error is expected.
		wantNotFound bool
		// wantRemoved expects the container to be removed.
		wantRemoved bool
	}{
		{name: "running container gone before stop", running: true, stopErr: notFound, wantNotFound: true},
		{name: "running container removed after stop", running: true, removeErr: notFound, wantRemoved: true},
		{name: "stopped container gone before remove", removeErr: notFound, wantNotFound: true, wantRemoved: true},
		{name: "stopped container removed", wantRemoved: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			api := mockContainer.NewMockAPIClient(t)
			if tt.running {
				expectStop(api, testContainerID, 1, tt.stopErr)
			}

			if tt.wantRemoved {
				api.EXPECT().
					ContainerRemove(mock.Anything, testContainerID, dockerClient.ContainerRemoveOptions{Force: true}).
					Return(dockerClient.ContainerRemoveResult{}, tt.removeErr).Once()
			}

			err := stopAndRemoveSourceContainer(newTestLogger(t), t.Context(), api,
				stopRemoveContainer(tt.running), time.Second, false)

			if tt.wantNotFound {
				require.Error(t, err)
				assert.True(t, cerrdefs.IsNotFound(err), "error: %v", err)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

// TestStopSourceContainer_NotFound verifies that stopping a container which no
// longer exists reports it as not found.
func TestStopSourceContainer_NotFound(t *testing.T) {
	t.Parallel()

	api := mockContainer.NewMockAPIClient(t)
	expectStop(api, testContainerID, 1, fmt.Errorf("no such container: %w", cerrdefs.ErrNotFound))

	err := stopSourceContainer(newTestLogger(t), t.Context(), api, stopRemoveContainer(true), time.Second)
	require.Error(t, err)
	assert.True(t, cerrdefs.IsNotFound(err), "error: %v", err)
}
