package container

import (
	"bytes"
	"fmt"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	dockerContainer "github.com/moby/moby/api/types/container"
	dockerImage "github.com/moby/moby/api/types/image"
	dockerMount "github.com/moby/moby/api/types/mount"
	dockerNetwork "github.com/moby/moby/api/types/network"

	composeLabels "github.com/nicholas-fedor/watchtower/internal/compose/labels"
	"github.com/nicholas-fedor/watchtower/internal/container/labels"
	updateConfig "github.com/nicholas-fedor/watchtower/internal/settings/config/update"
	"github.com/nicholas-fedor/watchtower/internal/testutil/containerfixture"
)

// testContainerName is used for testing self-referencing dependency scenarios.
const testContainerName = "gluetun"

// webContainerName is used for testing filterSelfReferences scenarios.
const webContainerName = "web"

// MockContainer builds a Container from containerfixture inspect data, with
// updates applied in order.
//
// Tests in other packages use modelfixture.Container. It imports this package,
// so these tests keep their own copy to avoid an import cycle.
//
// Parameters:
//   - updates: Changes to the container or image inspect data.
//
// Returns:
//   - *Container: Container built from the inspect data.
func MockContainer(updates ...containerfixture.Update) *Container {
	containerInfo, imageInfo := containerfixture.Inspect(updates...)

	return NewContainer(nil, containerInfo, imageInfo)
}

// TestContainerModel verifies the container model: configuration validation,
// the create and host configuration rebuilt from inspect data, label and
// metadata reads, the identifier used for dependencies, no-pull settings, and
// the links taken from depends-on labels.
func TestContainerModel(t *testing.T) {
	t.Parallel()

	t.Run("Configuration Validation", func(t *testing.T) {
		t.Parallel()

		t.Run("returns an error when image info is nil", func(t *testing.T) {
			t.Parallel()

			c := MockContainer(containerfixture.WithPortBindings())
			c.imageInfo = nil
			err := c.VerifyConfiguration()
			assert.Equal(t, errNoImageInfo, err)
		})

		// A rebound container is recreated from its own config and image ID,
		// so it needs no image info.
		t.Run("accepts a rebound container without image info", func(t *testing.T) {
			t.Parallel()

			c := MockContainer(containerfixture.WithPortBindings())
			c.imageInfo = nil
			c.SetRebinding(true)
			require.NoError(t, c.VerifyConfiguration())
		})

		t.Run("returns an error when container info is nil", func(t *testing.T) {
			t.Parallel()

			c := MockContainer(containerfixture.WithPortBindings())
			c.containerInfo = nil
			err := c.VerifyConfiguration()
			assert.Equal(t, errNoContainerInfo, err)
		})

		t.Run("returns an error when config is nil", func(t *testing.T) {
			t.Parallel()

			c := MockContainer(containerfixture.WithPortBindings())
			c.containerInfo.Config = nil
			err := c.VerifyConfiguration()
			assert.Equal(t, errInvalidConfig, err)
		})

		t.Run("returns an error when host config is nil", func(t *testing.T) {
			t.Parallel()

			c := MockContainer(containerfixture.WithPortBindings())
			c.containerInfo.HostConfig = nil
			err := c.VerifyConfiguration()
			assert.Equal(t, errInvalidConfig, err)
		})

		t.Run("succeeds with no port bindings", func(t *testing.T) {
			t.Parallel()

			c := MockContainer(containerfixture.WithPortBindings())
			err := c.VerifyConfiguration()
			require.NoError(t, err)
		})

		t.Run("initializes exposed ports when nil with port bindings", func(t *testing.T) {
			t.Parallel()

			c := MockContainer(containerfixture.WithPortBindings("80/tcp"))
			c.containerInfo.Config.ExposedPorts = nil
			require.NoError(t, c.VerifyConfiguration())
			require.NotNil(t, c.containerInfo.Config.ExposedPorts)
			assert.Empty(t, c.containerInfo.Config.ExposedPorts)
		})

		t.Run("succeeds with non-nil exposed ports and port bindings", func(t *testing.T) {
			t.Parallel()

			c := MockContainer(containerfixture.WithPortBindings("80/tcp"))
			c.containerInfo.Config.ExposedPorts = map[dockerNetwork.Port]struct{}{
				dockerNetwork.MustParsePort("80/tcp"): {},
			}
			err := c.VerifyConfiguration()
			require.NoError(t, err)
		})

		t.Run("removes port bindings with empty port string", func(t *testing.T) {
			t.Parallel()

			c := MockContainer(containerfixture.WithPortBindings("80/tcp"))

			var emptyPort dockerNetwork.Port

			c.containerInfo.HostConfig.PortBindings[emptyPort] = []dockerNetwork.PortBinding{}
			c.containerInfo.Config.ExposedPorts = map[dockerNetwork.Port]struct{}{
				emptyPort:                             {},
				dockerNetwork.MustParsePort("80/tcp"): {},
			}
			err := c.VerifyConfiguration()
			require.NoError(t, err)

			_, exists := c.containerInfo.HostConfig.PortBindings[emptyPort]
			assert.False(t, exists)
			_, exists = c.containerInfo.HostConfig.PortBindings[dockerNetwork.MustParsePort("80/tcp")]
			assert.True(t, exists)
			_, exists = c.containerInfo.Config.ExposedPorts[emptyPort]
			assert.False(t, exists)
			_, exists = c.containerInfo.Config.ExposedPorts[dockerNetwork.MustParsePort("80/tcp")]
			assert.True(t, exists)
		})

		t.Run("removes port bindings with empty port number", func(t *testing.T) {
			t.Parallel()

			c := MockContainer(containerfixture.WithPortBindings("80/tcp"))

			var malformedPort dockerNetwork.Port

			c.containerInfo.HostConfig.PortBindings[malformedPort] = []dockerNetwork.PortBinding{}
			c.containerInfo.Config.ExposedPorts = map[dockerNetwork.Port]struct{}{
				malformedPort: {},
			}
			err := c.VerifyConfiguration()
			require.NoError(t, err)

			_, exists := c.containerInfo.HostConfig.PortBindings[malformedPort]
			assert.False(t, exists)
			_, exists = c.containerInfo.Config.ExposedPorts[malformedPort]
			assert.False(t, exists)
			_, exists = c.containerInfo.HostConfig.PortBindings[dockerNetwork.MustParsePort("80/tcp")]
			assert.True(t, exists)
		})

		t.Run("preserves valid port bindings unchanged", func(t *testing.T) {
			t.Parallel()

			c := MockContainer(containerfixture.WithPortBindings("8080/tcp", "443/tcp"))
			c.containerInfo.Config.ExposedPorts = map[dockerNetwork.Port]struct{}{
				dockerNetwork.MustParsePort("8080/tcp"): {},
				dockerNetwork.MustParsePort("443/tcp"):  {},
			}
			err := c.VerifyConfiguration()
			require.NoError(t, err)
			require.Len(t, c.containerInfo.HostConfig.PortBindings, 2)
			require.Len(t, c.containerInfo.Config.ExposedPorts, 2)
		})
	})

	t.Run("Create Configuration", func(t *testing.T) {
		t.Parallel()

		t.Run("returns container healthcheck when configs differ", func(t *testing.T) {
			t.Parallel()

			c := MockContainer(
				containerfixture.WithHealthcheck(dockerContainer.HealthConfig{
					Test:          []string{"/usr/bin/sleep", "1s"},
					Interval:      30,
					Timeout:       30,
					StartPeriod:   10,
					StartInterval: 5,
					Retries:       2,
				}),
				containerfixture.WithImageHealthcheck(dockerContainer.HealthConfig{
					Test:          []string{"/usr/bin/sleep", "10s"},
					Interval:      10,
					Timeout:       60,
					StartPeriod:   30,
					StartInterval: 3,
					Retries:       10,
				}),
			)
			assert.Equal(t, &dockerContainer.HealthConfig{
				Test:          []string{"/usr/bin/sleep", "1s"},
				Interval:      30,
				Timeout:       30,
				StartPeriod:   10,
				StartInterval: 5,
				Retries:       2,
			}, c.GetCreateConfig(false).Healthcheck)
		})

		t.Run("handles empty container healthcheck config without panic", func(t *testing.T) {
			t.Parallel()

			c := MockContainer(containerfixture.WithImageHealthcheck(dockerContainer.HealthConfig{
				Test:        []string{"/usr/bin/sleep", "10s"},
				Interval:    10,
				Timeout:     60,
				StartPeriod: 30,
				Retries:     10,
			}))
			assert.Nil(t, c.GetCreateConfig(false).Healthcheck)
		})

		t.Run("handles empty image healthcheck config without panic", func(t *testing.T) {
			t.Parallel()

			c := MockContainer(containerfixture.WithHealthcheck(dockerContainer.HealthConfig{
				Test:        []string{"/usr/bin/sleep", "1s"},
				Interval:    30,
				Timeout:     30,
				StartPeriod: 10,
				Retries:     2,
			}))
			assert.Equal(t, &dockerContainer.HealthConfig{
				Test:        []string{"/usr/bin/sleep", "1s"},
				Interval:    30,
				Timeout:     30,
				StartPeriod: 10,
				Retries:     2,
			}, c.GetCreateConfig(false).Healthcheck)
		})

		t.Run("UTS mode hostname handling", func(t *testing.T) {
			t.Parallel()

			// A hostname is rejected for a UTS namespace the container shares.
			// Docker reports a private namespace as an empty mode. Podman
			// reports it as "private".
			tests := []struct {
				name         string
				utsMode      string
				networkMode  string
				wantHostname string
			}{
				{name: "clears hostname for the host UTS namespace", utsMode: "host", wantHostname: ""},
				{name: "clears hostname for another container's UTS namespace", utsMode: "container:0123456789ab", wantHostname: ""},
				{name: "clears hostname for a UTS namespace path", utsMode: "ns:/proc/1234/ns/uts", wantHostname: ""},
				{name: "keeps hostname when UTS mode is empty", utsMode: "", wantHostname: "test-hostname"},
				{name: "keeps hostname for Podman's private UTS namespace", utsMode: "private", wantHostname: "test-hostname"},
				{name: "clears hostname for a private UTS namespace in another container's network", utsMode: "private", networkMode: "container:0123456789ab", wantHostname: ""},
			}

			for _, tt := range tests {
				t.Run(tt.name, func(t *testing.T) {
					t.Parallel()

					c := MockContainer(
						containerfixture.WithUTSMode(tt.utsMode),
						containerfixture.WithNetworkMode(tt.networkMode),
						containerfixture.WithHostname("test-hostname"),
					)
					assert.Equal(t, tt.wantHostname, c.GetCreateConfig(false).Hostname)
				})
			}
		})

		t.Run("uses container config when image config is nil", func(t *testing.T) {
			t.Parallel()

			c := MockContainer(containerfixture.WithImageName("ghcr.io/home-assistant/home-assistant:latest"))
			c.imageInfo.Config = nil
			c.containerInfo.Config.WorkingDir = "/config"
			c.containerInfo.Config.Env = []string{"TZ=Europe/Amsterdam"}

			config := c.GetCreateConfig(false)

			assert.Equal(t, "ghcr.io/home-assistant/home-assistant:latest", config.Image)
			assert.Equal(t, "/config", config.WorkingDir)
			assert.Equal(t, []string{"TZ=Europe/Amsterdam"}, config.Env)
		})

		t.Run("keeps hostname without host config or image config", func(t *testing.T) {
			t.Parallel()

			c := MockContainer(containerfixture.WithHostname("test-hostname"))
			c.containerInfo.HostConfig = nil
			c.imageInfo.Config = nil

			assert.Equal(t, "test-hostname", c.GetCreateConfig(false).Hostname)
		})

		t.Run("clears hostname for a shared namespace when image config is nil", func(t *testing.T) {
			t.Parallel()

			c := MockContainer(
				containerfixture.WithUTSMode("host"),
				containerfixture.WithHostname("test-hostname"),
			)
			c.imageInfo.Config = nil

			assert.Empty(t, c.GetCreateConfig(false).Hostname)
		})

		t.Run("keeps hostname for a private namespace when image config is nil", func(t *testing.T) {
			t.Parallel()

			c := MockContainer(
				containerfixture.WithUTSMode("private"),
				containerfixture.WithHostname("test-hostname"),
			)
			c.imageInfo.Config = nil

			assert.Equal(t, "test-hostname", c.GetCreateConfig(false).Hostname)
		})

		t.Run("returns minimal config when containerInfo is nil", func(t *testing.T) {
			t.Parallel()

			c := MockContainer(containerfixture.WithImageName("test-image"))
			c.containerInfo = nil
			config := c.GetCreateConfig(false)
			assert.Equal(t, "unknown:latest", config.Image)
			assert.Equal(t, &dockerContainer.Config{Image: "unknown:latest"}, config)
		})
	})

	t.Run("Metadata Retrieval", func(t *testing.T) {
		t.Parallel()

		// newMetadataContainer returns an enabled Watchtower container.
		newMetadataContainer := func() *Container {
			return MockContainer(containerfixture.WithLabels(map[string]string{
				"com.centurylinklabs.watchtower.enable": "true",
				"com.centurylinklabs.watchtower":        "true",
			}))
		}

		t.Run("returns correct container name", func(t *testing.T) {
			t.Parallel()

			container := newMetadataContainer()
			name := container.Name()
			assert.Equal(t, "test-watchtower", name)
			assert.NotEqual(t, "wrong-name", name)
		})

		t.Run("returns correct container ID", func(t *testing.T) {
			t.Parallel()

			container := newMetadataContainer()
			id := container.ID()
			assert.EqualValues(t, "container_id", id)
			assert.NotEqualValues(t, "wrong-id", id)
		})

		t.Run("returns true for enabled label when set to true", func(t *testing.T) {
			t.Parallel()

			container := newMetadataContainer()
			enabled, exists := container.Enabled()
			assert.True(t, enabled)
			assert.True(t, exists)
		})

		t.Run("returns false and true for enabled label when set to false", func(t *testing.T) {
			t.Parallel()

			container := MockContainer(containerfixture.WithLabels(map[string]string{
				"com.centurylinklabs.watchtower.enable": "false",
			}))
			enabled, exists := container.Enabled()
			assert.False(t, enabled)
			assert.True(t, exists)
		})

		t.Run("returns false and false when enabled label is not set", func(t *testing.T) {
			t.Parallel()

			container := MockContainer(containerfixture.WithLabels(map[string]string{"lol": "false"}))
			enabled, exists := container.Enabled()
			assert.False(t, enabled)
			assert.False(t, exists)
		})

		t.Run("returns false and false for invalid enabled label", func(t *testing.T) {
			t.Parallel()

			container := MockContainer(containerfixture.WithLabels(map[string]string{
				"com.centurylinklabs.watchtower.enable": "falsy",
			}))
			enabled, exists := container.Enabled()
			assert.False(t, enabled)
			assert.False(t, exists)
		})

		t.Run("checking Watchtower instance", func(t *testing.T) {
			t.Parallel()

			t.Run("returns true when Watchtower label is true", func(t *testing.T) {
				t.Parallel()

				container := newMetadataContainer()
				isWatchtower := container.IsWatchtower()
				assert.True(t, isWatchtower)
			})

			t.Run("returns false when Watchtower label is false", func(t *testing.T) {
				t.Parallel()

				container := MockContainer(containerfixture.WithLabels(map[string]string{
					"com.centurylinklabs.watchtower": "false",
				}))
				isWatchtower := container.IsWatchtower()
				assert.False(t, isWatchtower)
			})

			t.Run("returns false when Watchtower label is not set", func(t *testing.T) {
				t.Parallel()

				container := MockContainer(containerfixture.WithLabels(map[string]string{"funny.label": "false"}))
				isWatchtower := container.IsWatchtower()
				assert.False(t, isWatchtower)
			})

			t.Run("returns false when no labels are set", func(t *testing.T) {
				t.Parallel()

				container := MockContainer(containerfixture.WithLabels(map[string]string{}))
				isWatchtower := container.IsWatchtower()
				assert.False(t, isWatchtower)
			})
		})

		t.Run("fetching stop signal", func(t *testing.T) {
			t.Parallel()

			t.Run("returns signal when set", func(t *testing.T) {
				t.Parallel()

				container := MockContainer(containerfixture.WithLabels(map[string]string{
					"com.centurylinklabs.watchtower.stop-signal": "SIGKILL",
				}))
				assert.Equal(t, "SIGKILL", container.StopSignal())
			})

			t.Run("returns SIGTERM when signal is not set", func(t *testing.T) {
				t.Parallel()

				container := MockContainer(containerfixture.WithLabels(map[string]string{}))
				assert.Equal(t, "SIGTERM", container.StopSignal())
			})
		})

		t.Run("fetching image name", func(t *testing.T) {
			t.Parallel()

			t.Run("uses zodiac label when present", func(t *testing.T) {
				t.Parallel()

				container := MockContainer(containerfixture.WithLabels(map[string]string{
					"com.centurylinklabs.zodiac.original-image": "the-original-image",
				}))
				assert.Equal(t, "the-original-image:latest", container.ImageName())
			})

			t.Run("returns image name from config", func(t *testing.T) {
				t.Parallel()

				name := "image-name:3"
				container := MockContainer(containerfixture.WithImageName(name))
				assert.Equal(t, name, container.ImageName())
			})

			t.Run("appends latest tag when no tag is supplied", func(t *testing.T) {
				t.Parallel()

				name := "image-name"
				container := MockContainer(containerfixture.WithImageName(name))
				assert.Equal(t, name+":latest", container.ImageName())
			})

			t.Run("returns unknown:latest for a nil receiver", func(t *testing.T) {
				t.Parallel()

				var nilContainer *Container

				assert.Equal(t, "unknown:latest", nilContainer.ImageName())
			})
		})

		t.Run("setting image name", func(t *testing.T) {
			t.Parallel()

			t.Run("is a no-op on a nil receiver", func(t *testing.T) {
				t.Parallel()

				var nilContainer *Container

				assert.NotPanics(t, func() {
					nilContainer.SetImageName("app:v2")
				})
			})

			t.Run("pins a tagged name on config and cache", func(t *testing.T) {
				t.Parallel()

				container := NewContainer(nopLog(), &dockerContainer.InspectResponse{
					Name: "/app",
					Config: &dockerContainer.Config{
						Image: "app:v1",
					},
				}, nil)

				container.SetImageName("app:v2")

				require.NotNil(t, container.ContainerInfo())
				assert.Equal(t, "app:v2", container.ContainerInfo().Config.Image)
				assert.Equal(t, "app:v2", container.ImageName())
			})

			t.Run("appends latest when the pinned name is untagged", func(t *testing.T) {
				t.Parallel()

				container := NewContainer(nopLog(), &dockerContainer.InspectResponse{
					Name: "/app",
					Config: &dockerContainer.Config{
						Image: "app:v1",
					},
				}, nil)

				container.SetImageName("app")

				assert.Equal(t, "app:latest", container.ContainerInfo().Config.Image)
				assert.Equal(t, "app:latest", container.ImageName())
			})

			t.Run("appends latest without treating a registry port as a tag", func(t *testing.T) {
				t.Parallel()

				container := NewContainer(nopLog(), &dockerContainer.InspectResponse{
					Name: "/app",
					Config: &dockerContainer.Config{
						Image: "app:v1",
					},
				}, nil)

				container.SetImageName("registry.example:5000/app")

				assert.Equal(t, "registry.example:5000/app:latest", container.ContainerInfo().Config.Image)
				assert.Equal(t, "registry.example:5000/app:latest", container.ImageName())
			})

			// The label takes precedence over Config.Image, so a replacement
			// with the label would report the old name.
			t.Run("removes the Zodiac original-image label", func(t *testing.T) {
				t.Parallel()

				info := &dockerContainer.InspectResponse{
					Name: "/app",
					Config: &dockerContainer.Config{
						Image:  "sha256:running",
						Labels: map[string]string{labels.ZodiacOriginalImage: "app:v1", "kept": "true"},
					},
				}
				container := NewContainer(nopLog(), info, nil)

				container.SetImageName("app:v2")

				assert.Equal(t, map[string]string{"kept": "true"}, container.ContainerInfo().Config.Labels)
				assert.Equal(t, "app:v2", NewContainer(nopLog(), container.ContainerInfo(), nil).ImageName())
				assert.Contains(t, info.Config.Labels, labels.ZodiacOriginalImage, "the inspect data of a caller is not changed")
			})
		})

		t.Run("fetching image ID", func(t *testing.T) {
			t.Parallel()

			t.Run("returns image ID when imageInfo is available", func(t *testing.T) {
				t.Parallel()

				container := newMetadataContainer()
				imageID := container.ImageID()
				assert.Equal(t, ImageID("image_id"), imageID)
			})

			t.Run("returns empty string for ImageID when imageInfo is nil", func(t *testing.T) {
				t.Parallel()

				container := MockContainer(containerfixture.WithPortBindings())
				container.imageInfo = nil
				imageID := container.ImageID()
				assert.Equal(t, ImageID(""), imageID)
			})
		})

		t.Run("fetching container links", func(t *testing.T) {
			t.Parallel()

			t.Run("compose depends-on label is present", func(t *testing.T) {
				t.Parallel()

				t.Run("returns single dependent container", func(t *testing.T) {
					t.Parallel()

					container := MockContainer(containerfixture.WithLabels(map[string]string{
						"com.docker.compose.depends_on": "postgres",
					}))
					links, _ := container.LabelLinks(true)
					assert.Contains(t, links, "postgres")
					require.Len(t, links, 1)
				})

				t.Run("returns multiple dependent containers", func(t *testing.T) {
					t.Parallel()

					container := MockContainer(containerfixture.WithLabels(map[string]string{
						"com.docker.compose.depends_on": "postgres,redis",
					}))
					links, _ := container.LabelLinks(true)
					assert.Contains(t, links, "postgres")
					assert.Contains(t, links, "redis")
					require.Len(t, links, 2)
				})

				t.Run("trims whitespace from service names", func(t *testing.T) {
					t.Parallel()

					container := MockContainer(containerfixture.WithLabels(map[string]string{
						"com.docker.compose.depends_on": " postgres , redis ",
					}))
					links, _ := container.LabelLinks(true)
					assert.Contains(t, links, "postgres")
					assert.Contains(t, links, "redis")
					require.Len(t, links, 2)
				})

				t.Run("normalizes container names with slashes", func(t *testing.T) {
					t.Parallel()

					container := MockContainer(containerfixture.WithLabels(map[string]string{
						composeLabels.ComposeDependsOnLabel: "/postgres,/redis",
					}))
					links, _ := container.LabelLinks(true)
					assert.Contains(t, links, "postgres")
					assert.Contains(t, links, "redis")
				})

				t.Run("watchtower depends-on label takes precedence over compose depends_on", func(t *testing.T) {
					t.Parallel()

					container := MockContainer(containerfixture.WithLabels(map[string]string{
						"com.docker.compose.depends_on":             "postgres",
						"com.centurylinklabs.watchtower.depends-on": "redis",
					}))
					links, _ := container.LabelLinks(true)
					assert.Contains(t, links, "redis")
					assert.NotContains(t, links, "postgres")
					require.Len(t, links, 1)
				})

				t.Run("returns empty links for blank compose depends-on label", func(t *testing.T) {
					t.Parallel()

					container := MockContainer(containerfixture.WithLabels(map[string]string{
						"com.docker.compose.depends_on": "",
					}))
					links, _ := container.LabelLinks(true)
					assert.Empty(t, links)
				})

				t.Run("parses colon-separated service:condition:required format", func(t *testing.T) {
					t.Parallel()

					container := MockContainer(containerfixture.WithLabels(map[string]string{
						"com.docker.compose.depends_on": "postgres:service_started:required,redis:service_healthy",
					}))
					links, _ := container.LabelLinks(true)
					assert.Contains(t, links, "postgres")
					assert.Contains(t, links, "redis")
					require.Len(t, links, 2)
				})
			})

			t.Run("depends-on label is present", func(t *testing.T) {
				t.Parallel()

				t.Run("returns single dependent container", func(t *testing.T) {
					t.Parallel()

					container := MockContainer(containerfixture.WithLabels(map[string]string{
						"com.centurylinklabs.watchtower.depends-on": "postgres",
					}))
					links, _ := container.LabelLinks(true)
					assert.Contains(t, links, "postgres")
					require.Len(t, links, 1)
				})

				t.Run("returns multiple dependent containers", func(t *testing.T) {
					t.Parallel()

					container := MockContainer(containerfixture.WithLabels(map[string]string{
						"com.centurylinklabs.watchtower.depends-on": "postgres,redis",
					}))
					links, _ := container.LabelLinks(true)
					assert.Contains(t, links, "postgres")
					assert.Contains(t, links, "redis")
					require.Len(t, links, 2)
				})

				t.Run("normalizes container names with slashes", func(t *testing.T) {
					t.Parallel()

					container := MockContainer(containerfixture.WithLabels(map[string]string{
						"com.centurylinklabs.watchtower.depends-on": "/postgres,/redis",
					}))
					links, _ := container.LabelLinks(true)
					assert.Contains(t, links, "postgres")
					assert.Contains(t, links, "redis")
				})

				t.Run("returns empty links for blank depends-on label", func(t *testing.T) {
					t.Parallel()

					container := MockContainer(containerfixture.WithLabels(map[string]string{
						"com.centurylinklabs.watchtower.depends-on": "",
					}))
					links, _ := container.LabelLinks(true)
					assert.Empty(t, links)
				})

				t.Run("does not prefix container names with project name for cross-project dependencies", func(t *testing.T) {
					t.Parallel()

					container := MockContainer(containerfixture.WithLabels(map[string]string{
						"com.docker.compose.project":                "myproject",
						"com.centurylinklabs.watchtower.depends-on": "otherproject-db,external-service",
					}))
					links, _ := container.LabelLinks(true)
					assert.Contains(t, links, "otherproject-db")
					assert.Contains(t, links, "external-service")
					require.Len(t, links, 2)
					assert.NotContains(t, links, "myproject-otherproject-db")
					assert.NotContains(t, links, "myproject-external-service")
				})

				t.Run("handles cross-project dependencies with single container", func(t *testing.T) {
					t.Parallel()

					container := MockContainer(containerfixture.WithLabels(map[string]string{
						"com.docker.compose.project":                "webapp",
						"com.centurylinklabs.watchtower.depends-on": "database",
					}))
					links, _ := container.LabelLinks(true)
					assert.Contains(t, links, "database")
					require.Len(t, links, 1)
					assert.NotContains(t, links, "webapp-database")
				})

				t.Run("supports cross-project dependencies without project labels", func(t *testing.T) {
					t.Parallel()

					container := MockContainer(containerfixture.WithLabels(map[string]string{
						"com.centurylinklabs.watchtower.depends-on": "standalone-db,external-api",
					}))
					links, _ := container.LabelLinks(true)
					assert.Contains(t, links, "standalone-db")
					assert.Contains(t, links, "external-api")
					require.Len(t, links, 2)
				})

				t.Run("handles self-referencing dependencies gracefully", func(t *testing.T) {
					t.Parallel()

					container := MockContainer(containerfixture.WithLabels(map[string]string{
						"com.centurylinklabs.watchtower.depends-on": "postgres,test-watchtower,redis",
					}))
					links, _ := container.LabelLinks(true)
					assert.Contains(t, links, "postgres")
					assert.Contains(t, links, "redis")
					assert.NotContains(t, links, "test-watchtower")
					require.Len(t, links, 2)
				})

				t.Run("does not create self-reference when container name matches dependency", func(t *testing.T) {
					t.Parallel()

					container := MockContainer(containerfixture.WithLabels(map[string]string{
						"com.centurylinklabs.watchtower.depends-on": testContainerName,
					}))
					container.containerInfo.Name = testContainerName
					container.normalizedName = testContainerName

					links, _ := container.LabelLinks(true)
					assert.Empty(t, links, "Container with name matching dependency should not include self in links")
				})

				t.Run("filters self-references from compose depends-on label", func(t *testing.T) {
					t.Parallel()

					container := MockContainer(containerfixture.WithLabels(map[string]string{
						"com.docker.compose.depends_on": testContainerName,
					}))
					container.containerInfo.Name = testContainerName
					container.normalizedName = testContainerName

					links, _ := container.LabelLinks(true)
					assert.Empty(t, links, "Compose depends-on with self-reference should be filtered out")
				})

				t.Run("parses malformed watchtower labels", func(t *testing.T) {
					t.Parallel()

					tests := []struct {
						name     string
						label    string
						expected []string
					}{
						{name: "empty entries", label: ",postgres,,redis,", expected: []string{"postgres", "redis"}},
						{name: "extra spaces", label: " postgres , redis ", expected: []string{"postgres", "redis"}},
						{name: "empty string", label: "", expected: []string{}},
						{name: "multiple dependencies", label: "postgres,redis,mysql", expected: []string{"postgres", "redis", "mysql"}},
					}

					for _, tt := range tests {
						t.Run(tt.name, func(t *testing.T) {
							t.Parallel()

							label, expected := tt.label, tt.expected

							container := MockContainer(containerfixture.WithLabels(map[string]string{
								"com.centurylinklabs.watchtower.depends-on": label,
							}))
							links, _ := container.LabelLinks(true)
							assert.Equal(t, expected, links)
						})
					}
				})

				t.Run("normalizes invalid container name dependencies", func(t *testing.T) {
					t.Parallel()

					container := MockContainer(containerfixture.WithLabels(map[string]string{
						"com.centurylinklabs.watchtower.depends-on": "postgres db, redis",
					}))
					links, _ := container.LabelLinks(true)
					assert.Equal(t, []string{"postgres db", "redis"}, links)
				})

				t.Run("handles very long dependency lists", func(t *testing.T) {
					t.Parallel()

					var deps []string
					for i := 1; i <= 100; i++ {
						deps = append(deps, fmt.Sprintf("dep%d", i))
					}

					label := strings.Join(deps, ",")
					container := MockContainer(containerfixture.WithLabels(map[string]string{
						"com.centurylinklabs.watchtower.depends-on": label,
					}))
					links, _ := container.LabelLinks(true)
					require.Len(t, links, 100)
					assert.Contains(t, links, "dep1")
					assert.Contains(t, links, "dep50")
					assert.Contains(t, links, "dep100")
				})
			})

			t.Run("when UseComposeDependsOn is disabled", func(t *testing.T) {
				t.Parallel()

				t.Run("returns empty links for compose depends-on label", func(t *testing.T) {
					t.Parallel()

					container := MockContainer(containerfixture.WithLabels(map[string]string{
						"com.docker.compose.depends_on": "postgres,redis",
					}))
					links, _ := container.LabelLinks(false)
					assert.Empty(t, links, "Compose depends-on should be ignored when disabled")
				})

				t.Run("still returns links from watchtower depends-on label", func(t *testing.T) {
					t.Parallel()

					container := MockContainer(containerfixture.WithLabels(map[string]string{
						"com.docker.compose.depends_on":             "postgres",
						"com.centurylinklabs.watchtower.depends-on": "redis",
					}))
					links, _ := container.LabelLinks(false)
					assert.Contains(t, links, "redis")
					assert.NotContains(t, links, "postgres")
					require.Len(t, links, 1)
				})
			})
		})

		t.Run("returns pre and post update timeout values", func(t *testing.T) {
			t.Parallel()

			container := MockContainer(containerfixture.WithLabels(map[string]string{
				"com.centurylinklabs.watchtower.lifecycle.pre-update-timeout":  "3",
				"com.centurylinklabs.watchtower.lifecycle.post-update-timeout": "5",
			}))
			assert.Equal(t, 3, container.PreUpdateTimeout())
			assert.Equal(t, 5, container.PostUpdateTimeout())
		})
	})

	t.Run("ResolveContainerIdentifier", func(t *testing.T) {
		t.Parallel()

		t.Run("returns service name when compose service label is present", func(t *testing.T) {
			t.Parallel()

			container := MockContainer(containerfixture.WithLabels(map[string]string{
				"com.docker.compose.service": "web-service",
			}))
			identifier := ResolveContainerIdentifier(container)
			assert.Equal(t, "web-service", identifier)
		})

		t.Run("returns container name when compose service label is absent", func(t *testing.T) {
			t.Parallel()

			container := MockContainer(containerfixture.WithLabels(map[string]string{
				"other.label": "value",
			}))
			identifier := ResolveContainerIdentifier(container)
			assert.Equal(t, "test-watchtower", identifier)
		})

		t.Run("returns container name when labels are empty", func(t *testing.T) {
			t.Parallel()

			container := MockContainer(containerfixture.WithLabels(map[string]string{}))
			identifier := ResolveContainerIdentifier(container)
			assert.Equal(t, "test-watchtower", identifier)
		})

		t.Run("returns container name when labels are nil", func(t *testing.T) {
			t.Parallel()

			container := MockContainer(containerfixture.WithLabels(nil))
			identifier := ResolveContainerIdentifier(container)
			assert.Equal(t, "test-watchtower", identifier)
		})

		t.Run("returns container name when compose service label is empty", func(t *testing.T) {
			t.Parallel()

			container := MockContainer(containerfixture.WithLabels(map[string]string{
				"com.docker.compose.service": "",
			}))
			identifier := ResolveContainerIdentifier(container)
			assert.Equal(t, "test-watchtower", identifier)
		})

		t.Run("returns container name when compose project is set and service label is empty", func(t *testing.T) {
			t.Parallel()

			container := MockContainer(containerfixture.WithLabels(map[string]string{
				"com.docker.compose.project": "myproject",
				"com.docker.compose.service": "",
			}))
			identifier := ResolveContainerIdentifier(container)
			assert.Equal(t, "test-watchtower", identifier)
		})

		t.Run("returns service name when compose service label has value", func(t *testing.T) {
			t.Parallel()

			container := MockContainer(containerfixture.WithLabels(map[string]string{
				"com.docker.compose.service": "api",
			}))
			identifier := ResolveContainerIdentifier(container)
			assert.Equal(t, "api", identifier)
		})

		t.Run("handles multiple labels with service name present", func(t *testing.T) {
			t.Parallel()

			container := MockContainer(containerfixture.WithLabels(map[string]string{
				"com.docker.compose.service":     "db-service",
				"com.docker.compose.project":     "myproject",
				"com.centurylinklabs.watchtower": "true",
			}))
			identifier := ResolveContainerIdentifier(container)
			assert.Equal(t, "myproject-db-service", identifier)
		})

		t.Run("returns container name when ContainerInfo returns nil", func(t *testing.T) {
			t.Parallel()

			container := MockContainer()
			container.containerInfo = nil
			identifier := ResolveContainerIdentifier(container)
			assert.Equal(t, "test-watchtower", identifier)
		})

		t.Run("returns container name when ContainerInfo.Config is nil", func(t *testing.T) {
			t.Parallel()

			container := MockContainer(containerfixture.WithLabels(map[string]string{}))
			container.containerInfo.Config = nil
			identifier := ResolveContainerIdentifier(container)
			assert.Equal(t, "test-watchtower", identifier)
		})

		t.Run("returns container name for replica containers", func(t *testing.T) {
			t.Parallel()

			container := MockContainer(
				containerfixture.WithName("/myproject-web-1"),
				containerfixture.WithLabels(map[string]string{
					"com.docker.compose.service":     "web",
					"com.docker.compose.project":     "myproject",
					"com.docker.compose.version":     "3.8",
					"com.docker.compose.config-hash": "abc123",
				}),
			)
			result := ResolveContainerIdentifier(container)
			assert.Equal(t, "myproject-web-1", result)
		})

		t.Run("returns container name for one-off containers", func(t *testing.T) {
			t.Parallel()

			container := MockContainer(
				containerfixture.WithName("/migrate"),
				containerfixture.WithLabels(map[string]string{
					"com.docker.compose.service": "web",
					"com.docker.compose.project": "myproject",
					"com.docker.compose.oneoff":  "True",
				}),
			)
			assert.Empty(t, container.ComposeService())
			assert.Equal(t, "migrate", ResolveContainerIdentifier(container))
		})

		t.Run("replica container identifiers", func(t *testing.T) {
			t.Parallel()

			tests := []struct {
				title       string
				name        string
				labels      map[string]string
				expected    string
				description string
			}{
				{title: "single replica returns unique name", name: "myproject-web-1", labels: map[string]string{
					"com.docker.compose.service":          "web",
					"com.docker.compose.project":          "myproject",
					"com.docker.compose.container-number": "1",
				}, expected: "myproject-web-1", description: "Replica should return full name to ensure uniqueness"},
				{title: "multiple replicas with different numbers", name: "myproject-web-2", labels: map[string]string{
					"com.docker.compose.service":          "web",
					"com.docker.compose.project":          "myproject",
					"com.docker.compose.container-number": "2",
				}, expected: "myproject-web-2", description: "Each replica should have unique identifier"},
				{title: "replica without container number label", name: "app-db-3", labels: map[string]string{
					"com.docker.compose.service": "db",
					"com.docker.compose.project": "app",
				}, expected: "app-db-3", description: "Should return full name even without container number to avoid collisions"},
				{title: "non-replica with container number", name: "mydb", labels: map[string]string{
					"com.docker.compose.service":          "db",
					"com.docker.compose.project":          "my",
					"com.docker.compose.container-number": "1",
				}, expected: "my-db-1", description: "Non-replica should use project-service-number format"},
				{title: "replica with missing service label", name: "myproject-orphan-1", labels: map[string]string{
					"com.docker.compose.project": "myproject",
				}, expected: "myproject-orphan-1", description: "Container with project prefix but no service should return full name"},
				{title: "container with service but no project", name: "unknown-web-2", labels: map[string]string{
					"com.docker.compose.service": "web",
				}, expected: "web", description: "Non-replica container with service label returns service name"},
				{title: "collision prevention for replicas", name: "test-app-1", labels: map[string]string{
					"com.docker.compose.service":          "app",
					"com.docker.compose.project":          "test",
					"com.docker.compose.container-number": "1",
				}, expected: "test-app-1", description: "Should return unique name instead of potentially colliding 'test-app'"},
				{title: "collision prevention for replicas with same number", name: "prod-api-1", labels: map[string]string{
					"com.docker.compose.service":          "api",
					"com.docker.compose.project":          "prod",
					"com.docker.compose.container-number": "1",
				}, expected: "prod-api-1", description: "Multiple replicas with same number should still be unique"},
			}

			for _, tt := range tests {
				t.Run(tt.title, func(t *testing.T) {
					t.Parallel()

					name, labels, expected, description := tt.name, tt.labels, tt.expected, tt.description

					container := MockContainer(containerfixture.WithLabels(labels))
					container.containerInfo.Name = name
					container.normalizedName = name
					result := ResolveContainerIdentifier(container)
					assert.Equal(t, expected, result, "Test case: %s", description)
				})
			}
		})

		t.Run("replica collision scenarios", func(t *testing.T) {
			t.Parallel()

			t.Run("prevents collision between replicas without unique identifiers", func(t *testing.T) {
				t.Parallel()

				replicaLabels := map[string]string{
					"com.docker.compose.service": "service",
					"com.docker.compose.project": "myapp",
				}
				replica1 := MockContainer(
					containerfixture.WithName("/myapp-service-1"),
					containerfixture.WithLabels(replicaLabels),
				)
				replica2 := MockContainer(
					containerfixture.WithName("/myapp-service-2"),
					containerfixture.WithLabels(replicaLabels),
				)

				id1 := ResolveContainerIdentifier(replica1)
				id2 := ResolveContainerIdentifier(replica2)

				assert.Equal(t, "myapp-service-1", id1)
				assert.Equal(t, "myapp-service-2", id2)
				assert.NotEqual(t, id2, id1)
			})

			t.Run("handles replicas with and without container number labels", func(t *testing.T) {
				t.Parallel()

				replicaWithNumber := MockContainer(
					containerfixture.WithName("/queue-worker-5"),
					containerfixture.WithLabels(map[string]string{
						"com.docker.compose.service":          "worker",
						"com.docker.compose.project":          "queue",
						"com.docker.compose.container-number": "5",
					}),
				)
				replicaWithoutNumber := MockContainer(
					containerfixture.WithName("/queue-worker-6"),
					containerfixture.WithLabels(map[string]string{
						"com.docker.compose.service": "worker",
						"com.docker.compose.project": "queue",
					}),
				)

				idWith := ResolveContainerIdentifier(replicaWithNumber)
				idWithout := ResolveContainerIdentifier(replicaWithoutNumber)

				assert.Equal(t, "queue-worker-5", idWith)
				assert.Equal(t, "queue-worker-6", idWithout)
			})
		})

		t.Run("filterSelfReferences", func(t *testing.T) {
			t.Parallel()

			t.Run("filters out basic self-references from links", func(t *testing.T) {
				t.Parallel()

				links := []string{"db", webContainerName, "cache"}
				containerName := webContainerName
				result, removed := filterSelfReferences(links, containerName)
				assert.Equal(t, []string{"db", "cache"}, result)
				assert.True(t, removed)
			})

			t.Run("filters out multiple self-references", func(t *testing.T) {
				t.Parallel()

				links := []string{"first", webContainerName, "second", webContainerName, "third"}
				containerName := webContainerName
				result, removed := filterSelfReferences(links, containerName)
				assert.Equal(t, []string{"first", "second", "third"}, result)
				assert.True(t, removed)
			})

			t.Run("returns empty slice when all links are self-references", func(t *testing.T) {
				t.Parallel()

				links := []string{webContainerName}
				containerName := webContainerName
				result, removed := filterSelfReferences(links, containerName)
				assert.Empty(t, result)
				assert.True(t, removed)
			})

			t.Run("preserves order of non-self links", func(t *testing.T) {
				t.Parallel()

				links := []string{"db", webContainerName, "cache", webContainerName, "redis"}
				containerName := webContainerName
				result, removed := filterSelfReferences(links, containerName)
				assert.Equal(t, []string{"db", "cache", "redis"}, result)
				assert.True(t, removed)
			})

			t.Run("returns original slice unchanged when no self-references exist", func(t *testing.T) {
				t.Parallel()

				links := []string{"db", "cache"}
				containerName := webContainerName
				result, removed := filterSelfReferences(links, containerName)
				assert.Equal(t, []string{"db", "cache"}, result)
				assert.False(t, removed)
			})
		})
	})

	t.Run("No-Pull Configuration", func(t *testing.T) {
		t.Parallel()

		t.Run("no-pull argument is not set", func(t *testing.T) {
			t.Parallel()

			t.Run("returns true when no-pull label is true", func(t *testing.T) {
				t.Parallel()

				c := MockContainer(containerfixture.WithLabels(map[string]string{
					"com.centurylinklabs.watchtower.no-pull": "true",
				}))
				assert.True(t, c.IsNoPull(updateConfig.Policy{}))
			})

			t.Run("returns false when no-pull label is false", func(t *testing.T) {
				t.Parallel()

				c := MockContainer(containerfixture.WithLabels(map[string]string{
					"com.centurylinklabs.watchtower.no-pull": "false",
				}))
				assert.False(t, c.IsNoPull(updateConfig.Policy{}))
			})

			t.Run("returns false for invalid no-pull label", func(t *testing.T) {
				t.Parallel()

				c := MockContainer(containerfixture.WithLabels(map[string]string{
					"com.centurylinklabs.watchtower.no-pull": "maybe",
				}))
				assert.False(t, c.IsNoPull(updateConfig.Policy{}))
			})

			t.Run("returns false when no-pull label is unset", func(t *testing.T) {
				t.Parallel()

				c := MockContainer(containerfixture.WithLabels(map[string]string{}))
				assert.False(t, c.IsNoPull(updateConfig.Policy{}))
			})
		})

		t.Run("no-pull argument is true", func(t *testing.T) {
			t.Parallel()

			t.Run("returns true when no-pull label is true", func(t *testing.T) {
				t.Parallel()

				c := MockContainer(containerfixture.WithLabels(map[string]string{
					"com.centurylinklabs.watchtower.no-pull": "true",
				}))
				assert.True(t, c.IsNoPull(updateConfig.Policy{NoPull: true}))
			})

			t.Run("returns true when no-pull label is false", func(t *testing.T) {
				t.Parallel()

				c := MockContainer(containerfixture.WithLabels(map[string]string{
					"com.centurylinklabs.watchtower.no-pull": "false",
				}))
				assert.True(t, c.IsNoPull(updateConfig.Policy{NoPull: true}))
			})

			t.Run("label-take-precedence is true", func(t *testing.T) {
				t.Parallel()

				t.Run("returns true when no-pull label is true", func(t *testing.T) {
					t.Parallel()

					c := MockContainer(containerfixture.WithLabels(map[string]string{
						"com.centurylinklabs.watchtower.no-pull": "true",
					}))
					assert.True(t, c.IsNoPull(updateConfig.Policy{LabelPrecedence: true, NoPull: true}))
				})

				t.Run("returns false when no-pull label is false", func(t *testing.T) {
					t.Parallel()

					c := MockContainer(containerfixture.WithLabels(map[string]string{
						"com.centurylinklabs.watchtower.no-pull": "false",
					}))
					assert.False(t, c.IsNoPull(updateConfig.Policy{LabelPrecedence: true, NoPull: true}))
				})
			})
		})
	})

	t.Run("Host Config Creation", func(t *testing.T) {
		t.Parallel()

		t.Run("preserves volume mount subpath in host config", func(t *testing.T) {
			t.Parallel()

			volumeMount := dockerMount.Mount{
				Type:   dockerMount.TypeVolume,
				Source: "test_volume",
				Target: "/config/nest",
				VolumeOptions: &dockerMount.VolumeOptions{
					Subpath: "ha/nest",
				},
			}

			container := MockContainer(containerfixture.WithMounts([]dockerMount.Mount{volumeMount}))
			hostConfig := container.GetCreateHostConfig()

			require.Len(t, hostConfig.Mounts, 1, "Expected exactly one mount")
			mount := hostConfig.Mounts[0]
			assert.Equal(t, dockerMount.TypeVolume, mount.Type, "Mount type should be volume")
			assert.Equal(t, "test_volume", mount.Source, "Mount source should match")
			assert.Equal(t, "/config/nest", mount.Target, "Mount target should match")
			require.NotNil(t, mount.VolumeOptions, "VolumeOptions should be set")
			assert.Equal(t, "ha/nest", mount.VolumeOptions.Subpath, "Subpath should be preserved")
		})

		t.Run("defaults empty device CgroupPermissions to 'rwm' for Podman compatibility", func(t *testing.T) {
			t.Parallel()

			devices := []dockerContainer.DeviceMapping{
				{
					PathOnHost:        "/dev/net/tun",
					PathInContainer:   "/dev/net/tun",
					CgroupPermissions: "", // empty, as returned by Podman inspect
				},
				{
					PathOnHost:        "/dev/dri/renderD128",
					PathInContainer:   "/dev/dri/renderD128",
					CgroupPermissions: "rw", // explicit value should be preserved
				},
			}

			container := MockContainer(containerfixture.WithDevices(devices))
			hostConfig := container.GetCreateHostConfig()

			require.Len(t, hostConfig.Devices, 2)

			// Empty permissions must be defaulted (this fixes the Podman "empty device mode" error)
			assert.Equal(t, "/dev/net/tun", hostConfig.Devices[0].PathOnHost)
			assert.Equal(t, "rwm", hostConfig.Devices[0].CgroupPermissions, "empty CgroupPermissions should default to 'rwm'")

			// Explicit permissions must be left untouched
			assert.Equal(t, "/dev/dri/renderD128", hostConfig.Devices[1].PathOnHost)
			assert.Equal(t, "rw", hostConfig.Devices[1].CgroupPermissions, "explicit CgroupPermissions must be preserved")
		})

		t.Run("reduces legacy link aliases to their last path segment and drops malformed links", func(t *testing.T) {
			t.Parallel()

			// Inspect reports a legacy link as /name:/container/alias. Sending the
			// alias path back makes Docker store it under the new container,
			// one segment deeper on every recreation.
			tests := []struct {
				name string
				link string
				want []string
			}{
				{name: "inspect form", link: "/cache:/app/cache", want: []string{"cache:cache"}},
				{name: "form nested by earlier recreations", link: "/cache:/app/app/app/cache", want: []string{"cache:cache"}},
				{name: "alias path without a leading slash on the name", link: "cache:/app/db", want: []string{"cache:db"}},
				{name: "plain name and alias", link: "redis:db", want: []string{"redis:db"}},
				{name: "missing colon", link: "redis", want: []string{}},
				{name: "missing container name", link: ":alias", want: []string{}},
				{name: "missing alias", link: "redis:", want: []string{}},
			}

			for _, tt := range tests {
				t.Run(tt.name, func(t *testing.T) {
					t.Parallel()

					container := MockContainer(containerfixture.WithLinks([]string{tt.link}))

					assert.Equal(t, tt.want, container.GetCreateHostConfig().Links)
				})
			}
		})

		t.Run("leaves out the shm size for IPC modes without a shm of their own", func(t *testing.T) {
			t.Parallel()

			// Docker and Podman both report a shm size for every IPC mode, and
			// Podman refuses to create a host or none container with one.
			const shmSize = 65536000

			tests := []struct {
				name string
				mode string
				want int64
			}{
				{name: "host", mode: "host", want: 0},
				{name: "none", mode: "none", want: 0},
				{name: "private", mode: "private", want: shmSize},
				{name: "shareable", mode: "shareable", want: shmSize},
				{name: "another container", mode: "container:db", want: shmSize},
				{name: "daemon default", mode: "", want: shmSize},
			}

			for _, tt := range tests {
				t.Run(tt.name, func(t *testing.T) {
					t.Parallel()

					container := MockContainer(containerfixture.WithIPC(tt.mode, shmSize))

					assert.Equal(t, tt.want, container.GetCreateHostConfig().ShmSize)
					assert.Equal(t, int64(shmSize), container.ContainerInfo().HostConfig.ShmSize, "inspect data is unchanged")
				})
			}
		})

		t.Run("returns a copy of VolumesFrom so create config does not alias inspect data", func(t *testing.T) {
			t.Parallel()

			container := MockContainer(containerfixture.WithVolumesFrom([]string{"app:rw"}))
			hostConfig := container.GetCreateHostConfig()
			hostConfig.VolumesFrom[0] = "mutated"

			assert.Equal(t, []string{"app:rw"}, container.ContainerInfo().HostConfig.VolumesFrom)
		})
	})

	t.Run("parseVolumesFromSpec", func(t *testing.T) {
		t.Parallel()

		tests := []struct {
			name     string
			spec     string
			wantName string
			wantMode string
		}{
			{name: "empty spec", spec: "", wantName: "", wantMode: ""},
			{name: "bare name", spec: "app", wantName: "app", wantMode: ""},
			{name: "name with rw", spec: "app:rw", wantName: "app", wantMode: "rw"},
			{name: "name with ro", spec: "app:ro", wantName: "app", wantMode: "ro"},
			{name: "name with SELinux z", spec: "app:z", wantName: "app", wantMode: "z"},
			{name: "name with SELinux Z", spec: "app:Z", wantName: "app", wantMode: "Z"},
			{name: "combined ro and z", spec: "app:ro,z", wantName: "app", wantMode: "ro,z"},
			{
				name:     "full container ID",
				spec:     "9b738d6a78250d731816cc5020d8cfaf55e605cd510f4d4662688bd9a6c4e0c7",
				wantName: "9b738d6a78250d731816cc5020d8cfaf55e605cd510f4d4662688bd9a6c4e0c7",
				wantMode: "",
			},
			{
				name:     "full container ID with rw",
				spec:     "9b738d6a78250d731816cc5020d8cfaf55e605cd510f4d4662688bd9a6c4e0c7:rw",
				wantName: "9b738d6a78250d731816cc5020d8cfaf55e605cd510f4d4662688bd9a6c4e0c7",
				wantMode: "rw",
			},
			{name: "non-mode suffix stays part of the name", spec: "app:latest", wantName: "app:latest", wantMode: ""},
			{name: "trailing colon is not a mode", spec: "app:", wantName: "app:", wantMode: ""},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				t.Parallel()

				spec, wantName, wantMode := tt.spec, tt.wantName, tt.wantMode

				name, mode := ParseVolumesFromSpec(spec)
				assert.Equal(t, wantName, name)
				assert.Equal(t, wantMode, mode)
			})
		}
	})
}

// TestContainer_LabelLinks_DoesNotLog verifies that reading a container's
// label dependencies doesn't write log entries, even at debug level. The
// dependency graph logs each container's dependencies once per scan instead.
func TestContainer_LabelLinks_DoesNotLog(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name                string
		labels              map[string]string
		useComposeDependsOn bool
		want                []string
	}{
		{
			name:   "depends-on label",
			labels: map[string]string{labels.DependsOn: "db, cache"},
			want:   []string{"db", "cache"},
		},
		{
			name: "compose depends_on label",
			labels: map[string]string{
				composeLabels.ComposeDependsOnLabel: "db:service_started:false",
				composeLabels.ComposeProjectLabel:   "shop",
			},
			useComposeDependsOn: true,
			want:                []string{"shop-db"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var out bytes.Buffer

			log := zerolog.New(&out).Level(zerolog.DebugLevel)
			c := NewContainer(&log, &dockerContainer.InspectResponse{
				Name:   "/app",
				Config: &dockerContainer.Config{Labels: tt.labels},
			}, nil)

			// Measure the LabelLinks call, not the container's creation.
			out.Reset()

			links, _ := c.LabelLinks(tt.useComposeDependsOn)
			assert.Equal(t, tt.want, links)
			assert.Empty(t, out.String())
		})
	}
}

// TestIsOldContainer verifies that only a name with the watchtower-old- prefix,
// with or without Docker's leading slash, marks a renamed predecessor.
func TestIsOldContainer(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name          string
		containerName string
		want          bool
	}{
		{name: "empty name", containerName: "", want: false},
		{name: "current container", containerName: "/watchtower", want: false},
		{name: "renamed predecessor", containerName: "watchtower-old-abc123", want: true},
		{name: "renamed predecessor with a leading slash", containerName: "/watchtower-old-def456", want: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			assert.Equal(t, tt.want, IsOldContainer(tt.containerName))
		})
	}
}

// TestContainer_OldName verifies that the old name of a Watchtower container
// is the watchtower-old- prefix, its short ID and its name, which
// IsOldContainer reports as old.
func TestContainer_OldName(t *testing.T) {
	t.Parallel()

	c := MockContainer(
		containerfixture.WithID("0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"),
		containerfixture.WithName("/watchtower"),
	)

	assert.Equal(t, "watchtower-old-0123456789ab-watchtower", c.OldWatchtowerName())
	assert.True(t, IsOldContainer(c.OldWatchtowerName()))
}

// TestContainer_NameBeforeSelfUpdate verifies that an old name gives the
// original name when it includes the container's own short ID and a name.
func TestContainer_NameBeforeSelfUpdate(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		current   string
		want      string
		wantFound bool
	}{
		{name: "old name", current: "/watchtower-old-0123456789ab-watchtower", want: "watchtower", wantFound: true},
		{name: "original name with hyphens", current: "/watchtower-old-0123456789ab-my-watch-tower", want: "my-watch-tower", wantFound: true},
		{name: "old name without the original name", current: "/watchtower-old-0123456789ab"},
		{name: "empty original name", current: "/watchtower-old-0123456789ab-"},
		{name: "another container's short ID", current: "/watchtower-old-ba9876543210-watchtower"},
		{name: "original name", current: "/watchtower"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			c := MockContainer(
				containerfixture.WithID("0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"),
				containerfixture.WithName(tt.current),
			)

			name, found := c.NameBeforeSelfUpdate()
			assert.Equal(t, tt.want, name)
			assert.Equal(t, tt.wantFound, found)
		})
	}
}

// TestContainer_NameBeforeReplacement verifies that a container's own name is
// read back only from a temporary name that ends in the container's own short
// ID, and that only the temporary name of a container that was not running
// records it as stopped.
func TestContainer_NameBeforeReplacement(t *testing.T) {
	t.Parallel()

	const id = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

	tests := []struct {
		name        string
		givenName   string
		wantName    string
		wantFound   bool
		wantStopped bool
	}{
		{name: "temporary name", givenName: "/vpn-replaced-0123456789ab", wantName: "vpn", wantFound: true},
		{name: "name with a hyphen", givenName: "/my-vpn-replaced-0123456789ab", wantName: "my-vpn", wantFound: true},
		{
			name: "temporary name of a stopped container", givenName: "/vpn-replaced-stopped-0123456789ab",
			wantName: "vpn", wantFound: true, wantStopped: true,
		},
		{name: "own name", givenName: "/vpn"},
		{name: "own name that ends like a stopped temporary name", givenName: "/vpn-replaced-stopped"},
		{name: "another container's short ID", givenName: "/vpn-replaced-ba9876543210"},
		{name: "another stopped container's short ID", givenName: "/vpn-replaced-stopped-ba9876543210"},
		{name: "old Watchtower name", givenName: "/watchtower-old-0123456789ab"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			c := MockContainer(containerfixture.WithID(id), containerfixture.WithName(tt.givenName))

			name, found := c.NameBeforeReplacement()
			assert.Equal(t, tt.wantFound, found)
			assert.Equal(t, tt.wantStopped, c.StoppedBeforeReplacement())

			if tt.wantFound {
				assert.Equal(t, tt.wantName, name)
			}
		})
	}

	// The round trip covers a running container and one that was not running.
	for _, running := range []bool{true, false} {
		t.Run(fmt.Sprintf("round trip running=%t", running), func(t *testing.T) {
			t.Parallel()

			source := MockContainer(
				containerfixture.WithID(id),
				containerfixture.WithName("/vpn"),
				containerfixture.WithContainerState(dockerContainer.State{Running: running}),
			)
			renamed := MockContainer(containerfixture.WithID(id), containerfixture.WithName("/"+source.ReplacedName()))

			name, found := renamed.NameBeforeReplacement()
			require.True(t, found)
			assert.Equal(t, "vpn", name)
			assert.Equal(t, !running, renamed.StoppedBeforeReplacement())
		})
	}
}

// TestReplacementOf verifies that the name ReplacementName gives a
// replacement identifies the container it replaces while other names do not,
// including a container under its own temporary name or an infix not followed
// by a short ID.
func TestReplacementOf(t *testing.T) {
	t.Parallel()

	const id = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

	tests := []struct {
		name      string
		givenName string
		wantName  string
		wantID    string
		wantFound bool
	}{
		{name: "replacement name", givenName: "/vpn-replacement-0123456789ab", wantName: "vpn", wantID: "0123456789ab", wantFound: true},
		{
			name: "name with the infix in it", givenName: "/a-replacement-b-replacement-0123456789ab",
			wantName: "a-replacement-b", wantID: "0123456789ab", wantFound: true,
		},
		{name: "own name", givenName: "/vpn"},
		{name: "temporary name of a replaced container", givenName: "/vpn-replaced-0123456789ab"},
		{name: "infix without a short ID", givenName: "/vpn-replacement-next"},
		{name: "short ID that is too short", givenName: "/vpn-replacement-0123456789a"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			c := MockContainer(containerfixture.WithID(id), containerfixture.WithName(tt.givenName))

			name, shortID, found := c.ReplacementOf()
			assert.Equal(t, tt.wantFound, found)
			assert.Equal(t, tt.wantName, name)
			assert.Equal(t, tt.wantID, shortID)
		})
	}

	t.Run("round trip", func(t *testing.T) {
		t.Parallel()

		source := MockContainer(containerfixture.WithID(id), containerfixture.WithName("/vpn"))
		replacement := MockContainer(containerfixture.WithName("/" + source.ReplacementName()))

		name, shortID, found := replacement.ReplacementOf()
		require.True(t, found)
		assert.Equal(t, "vpn", name)
		assert.Equal(t, source.ID().ShortID(), shortID)
	})

	t.Run("pattern matches every temporary name", func(t *testing.T) {
		t.Parallel()

		source := MockContainer(containerfixture.WithID(id), containerfixture.WithName("/vpn"))
		running := MockContainer(
			containerfixture.WithID(id),
			containerfixture.WithName("/vpn"),
			containerfixture.WithContainerState(dockerContainer.State{Running: true}),
		)
		pattern := regexp.MustCompile(TemporaryNamePattern)

		assert.True(t, pattern.MatchString("/"+source.ReplacedName()))
		assert.True(t, pattern.MatchString("/"+running.ReplacedName()))
		assert.True(t, pattern.MatchString("/"+source.ReplacementName()))
		assert.False(t, pattern.MatchString("/vpn"))
	})
}

// TestContainer_ComposeReplacement verifies that a container's own name and
// labels tell whether Compose left it under a temporary name.
func TestContainer_ComposeReplacement(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		config *dockerContainer.Config
		want   string
	}{
		{
			name: "replacement",
			config: &dockerContainer.Config{Labels: map[string]string{
				composeLabels.ComposeProjectLabel:    "shop",
				composeLabels.ComposeServiceLabel:    "app",
				composeLabels.ComposeContainerNumber: "1",
				composeLabels.ComposeReplaceLabel:    "web",
			}},
			want: "web",
		},
		{name: "no config"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			c := NewContainer(nil, &dockerContainer.InspectResponse{Name: "/0123456789ab_web", Config: tt.config}, nil)

			got, ok := c.ComposeReplacement()
			assert.Equal(t, tt.want != "", ok)
			assert.Equal(t, tt.want, got.FinalName)
		})
	}
}

// TestNamePattern verifies that the pattern for a container name anchors the
// whole name without its leading slash and quotes regular expression
// characters. It matches that name and no longer name.
func TestNamePattern(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		want string
	}{
		{name: "vpn", want: `^vpn$`},
		{name: "db.v2", want: `^db\.v2$`},
		{name: "a+b", want: `^a\+b$`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			pattern := NamePattern(tt.name)
			assert.Equal(t, tt.want, pattern)

			matcher := regexp.MustCompile(pattern)
			assert.True(t, matcher.MatchString(tt.name))
			assert.False(t, matcher.MatchString("x"+tt.name))
			assert.False(t, matcher.MatchString(tt.name+"x"))
		})
	}
}

// TestNormalizeContainerName_WithLeadingSlash verifies that NormalizeContainerName removes leading slash.
func TestNormalizeContainerName_WithLeadingSlash(t *testing.T) {
	t.Parallel()

	result := NormalizeContainerName("/test-container")
	assert.Equal(t, "test-container", result)
}

// TestNormalizeContainerName_WithoutLeadingSlash verifies that NormalizeContainerName leaves names without leading slash unchanged.
func TestNormalizeContainerName_WithoutLeadingSlash(t *testing.T) {
	t.Parallel()

	result := NormalizeContainerName("test-container")
	assert.Equal(t, "test-container", result)
}

// TestNormalizeContainerName_EmptyString verifies that NormalizeContainerName handles empty strings.
func TestNormalizeContainerName_EmptyString(t *testing.T) {
	t.Parallel()

	result := NormalizeContainerName("")
	assert.Empty(t, result)
}

// TestNormalizeContainerName_OnlySlash verifies that NormalizeContainerName handles strings with only a slash.
func TestNormalizeContainerName_OnlySlash(t *testing.T) {
	t.Parallel()

	result := NormalizeContainerName("/")
	assert.Empty(t, result)
}

// TestNormalizeContainerName_MultipleLeadingSlashes verifies that NormalizeContainerName removes only the first leading slash.
func TestNormalizeContainerName_MultipleLeadingSlashes(t *testing.T) {
	t.Parallel()

	result := NormalizeContainerName("//test-container")
	assert.Equal(t, "test-container", result)
}

// TestNormalizeContainerName_SlashInMiddle verifies that NormalizeContainerName only removes leading slashes.
func TestNormalizeContainerName_SlashInMiddle(t *testing.T) {
	t.Parallel()

	result := NormalizeContainerName("test/container")
	assert.Equal(t, "test/container", result)
}

// TestContainer_ToRestart verifies that each reason to recreate a container
// marks it for restart.
func TestContainer_ToRestart(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		update func(c *Container)
		want   bool
	}{
		{name: "none", update: func(*Container) {}, want: false},
		{name: "stale", update: func(c *Container) { c.SetStale(true) }, want: true},
		{name: "linked to restarting", update: func(c *Container) { c.SetLinkedToRestarting(true) }, want: true},
		{name: "rebinding", update: func(c *Container) { c.SetRebinding(true) }, want: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			c := MockContainer()
			tt.update(c)
			assert.Equal(t, tt.want, c.ToRestart())
		})
	}
}

// TestContainer_KeepsAnonymousVolumes verifies that a container recreated
// because of another container keeps its anonymous volumes, unless it runs
// with AutoRemove set, since the daemon then removes them with the stopped
// container.
func TestContainer_KeepsAnonymousVolumes(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		linked     bool
		rebinding  bool
		autoRemove bool
		running    bool
		want       bool
	}{
		{name: "rebound", rebinding: true, want: true},
		{name: "linked restart", linked: true, want: true},
		{name: "linked restart and running with AutoRemove", linked: true, autoRemove: true, running: true, want: false},
		{name: "rebound and stopped with AutoRemove", rebinding: true, autoRemove: true, want: true},
		{name: "rebound and running with AutoRemove", rebinding: true, autoRemove: true, running: true, want: false},
		{name: "not recreated for another container", want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			c := MockContainer(
				containerfixture.WithAutoRemove(tt.autoRemove),
				containerfixture.WithContainerState(dockerContainer.State{Running: tt.running}),
			)
			c.SetLinkedToRestarting(tt.linked)
			c.SetRebinding(tt.rebinding)
			assert.Equal(t, tt.want, c.KeepsAnonymousVolumes())
		})
	}
}

// TestContainer_ReplacementImage verifies that a container recreated because of
// another container keeps the image it runs, and that any other container gets
// the image a Git rebuild built for it.
func TestContainer_ReplacementImage(t *testing.T) {
	t.Parallel()

	running := &dockerContainer.InspectResponse{Image: "sha256:running"}

	tests := []struct {
		name      string
		info      *dockerContainer.InspectResponse
		exact     ImageID
		linked    bool
		rebinding bool
		want      ImageID
	}{
		{name: "update to the image under the name", info: running, want: ""},
		{name: "update to an exact image", info: running, exact: "sha256:exact", want: "sha256:exact"},
		{name: "linked restart", info: running, linked: true, want: "sha256:running"},
		{name: "rebound", info: running, rebinding: true, want: "sha256:running"},
		{
			name:   "restored after an update to an exact image that failed to start",
			info:   running,
			exact:  "sha256:exact",
			linked: true,
			want:   "sha256:running",
		},
		{name: "linked restart without inspect data", linked: true, want: ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			c := NewContainer(nil, tt.info, nil)
			c.SetReplacementImage(tt.exact)
			c.SetLinkedToRestarting(tt.linked)
			c.SetRebinding(tt.rebinding)
			assert.Equal(t, tt.want, c.ReplacementImage())
		})
	}
}

// TestContainer_DiscardUpdate verifies that a container loses the image, image
// name and labels an update set for its replacement and keeps a change to its
// network.
func TestContainer_DiscardUpdate(t *testing.T) {
	t.Parallel()

	c := MockContainer(
		containerfixture.WithImageName("app:v1"),
		containerfixture.WithNetworkMode("container:vpn"),
		containerfixture.WithLabels(map[string]string{labels.GitLastCommit: "old", labels.GitLastTag: "v1"}),
	)

	c.SetImageName("app:v2")
	assert.Equal(t, "app:v1", c.ScannedImageName())

	c.SetReplacementImage("sha256:new")
	c.SetLabel(labels.GitLastCommit, "new")
	c.DeleteLabel(labels.GitLastTag)
	c.SetNetworkContainer("new-vpn")

	c.DiscardUpdate()

	assert.Equal(t, "app:v1", c.ImageName())
	assert.Empty(t, c.ReplacementImage())
	assert.Equal(t, map[string]string{labels.GitLastCommit: "old", labels.GitLastTag: "v1"}, c.ContainerInfo().Config.Labels)
	assert.Equal(t, "new-vpn", c.NetworkContainer())
	assert.NotPanics(t, func() { NewContainer(nil, nil, nil).DiscardUpdate() })
}

// TestContainer_HasWrongImage verifies that a container has the wrong image only
// when its label names another image, including when its image supplies the same
// label or could not be inspected.
func TestContainer_HasWrongImage(t *testing.T) {
	t.Parallel()

	record := containerfixture.WithLabels(map[string]string{labels.ReplacementImage: "sha256:accepted"})
	other := containerfixture.WithImageID("sha256:other")
	mismatched := MockContainer(record, other)

	tests := []struct {
		name string
		c    *Container
		want bool
	}{
		{name: "no record", c: MockContainer(other), want: false},
		{name: "recorded image", c: MockContainer(record, containerfixture.WithImageID("sha256:accepted")), want: false},
		{name: "another image", c: mismatched, want: true},
		{
			name: "another image that supplies the label",
			c: MockContainer(record, other,
				containerfixture.WithImageLabels(map[string]string{labels.ReplacementImage: "sha256:accepted"})),
			want: true,
		},
		{name: "another image without inspect data", c: NewContainer(nil, mismatched.ContainerInfo(), nil), want: true},
		{name: "no inspect data", c: NewContainer(nil, nil, nil), want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			assert.Equal(t, tt.want, tt.c.HasWrongImage())
		})
	}
}

// TestContainer_CreatedAt verifies that an unset or malformed creation time
// counts as unreadable.
func TestContainer_CreatedAt(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		created string
		want    time.Time
		wantOK  bool
	}{
		{name: "set", created: "2026-12-01T10:20:30.5Z", want: time.Date(2026, time.December, 1, 10, 20, 30, 500_000_000, time.UTC), wantOK: true},
		{name: "zero", created: "0001-01-01T00:00:00Z"},
		{name: "empty"},
		{name: "malformed", created: "not-a-time"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			c := MockContainer(func(c *dockerContainer.InspectResponse, _ *dockerImage.InspectResponse) {
				c.Created = tt.created
			})

			got, ok := c.CreatedAt()
			assert.Equal(t, tt.wantOK, ok)
			assert.Equal(t, tt.want, got)
		})
	}
}

// TestContainer_IsPaused verifies that a paused container reports itself as
// paused, while a running one and one without state data do not.
func TestContainer_IsPaused(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		info *dockerContainer.InspectResponse
		want bool
	}{
		{name: "paused", info: &dockerContainer.InspectResponse{State: &dockerContainer.State{Running: true, Paused: true}}, want: true},
		{name: "running", info: &dockerContainer.InspectResponse{State: &dockerContainer.State{Running: true}}, want: false},
		{name: "no state", info: &dockerContainer.InspectResponse{}, want: false},
		{name: "no inspect data", info: nil, want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			assert.Equal(t, tt.want, NewContainer(nil, tt.info, nil).IsPaused())
		})
	}
}

// TestContainer_IsStopped verifies that a created container and an exited one
// count as stopped, while one in another state and one without state data do
// not.
func TestContainer_IsStopped(t *testing.T) {
	t.Parallel()

	state := func(status dockerContainer.ContainerState) *dockerContainer.InspectResponse {
		return &dockerContainer.InspectResponse{State: &dockerContainer.State{Status: status}}
	}

	tests := []struct {
		name string
		info *dockerContainer.InspectResponse
		want bool
	}{
		{name: "created", info: state(dockerContainer.StateCreated), want: true},
		{name: "exited", info: state(dockerContainer.StateExited), want: true},
		{name: "running", info: state(dockerContainer.StateRunning), want: false},
		{name: "paused", info: state(dockerContainer.StatePaused), want: false},
		{name: "restarting", info: state(dockerContainer.StateRestarting), want: false},
		{name: "no state", info: &dockerContainer.InspectResponse{}, want: false},
		{name: "no inspect data", info: nil, want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			assert.Equal(t, tt.want, NewContainer(nil, tt.info, nil).IsStopped())
		})
	}
}

// TestContainer_RunsImageOf verifies that two containers on one image ID
// count as running the same image, whether or not their image info is
// present, and that an unknown image ID never matches.
func TestContainer_RunsImageOf(t *testing.T) {
	t.Parallel()

	on := func(imageID string) *Container {
		return NewContainer(nil, &dockerContainer.InspectResponse{Image: imageID}, nil)
	}

	tests := []struct {
		name  string
		c     *Container
		other *Container
		want  bool
	}{
		{name: "same image", c: on("sha256:old"), other: on("sha256:old"), want: true},
		{name: "another image", c: on("sha256:new"), other: on("sha256:old")},
		{name: "unknown image on both", c: on(""), other: on("")},
		{name: "no inspect data", c: NewContainer(nil, nil, nil), other: on("sha256:old")},
		{name: "other without inspect data", c: on("sha256:old"), other: NewContainer(nil, nil, nil)},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			assert.Equal(t, tt.want, tt.c.RunsImageOf(tt.other))
		})
	}
}

// TestIsLocalBuild verifies that only an image whose identity lists a build
// and no registry location counts as locally built. An image without identity,
// as the classic image store reports it, does not, and neither does missing
// image info.
func TestIsLocalBuild(t *testing.T) {
	t.Parallel()

	build := []dockerImage.BuildIdentity{{Ref: "build-ref"}}
	pull := []dockerImage.PullIdentity{{Repository: "docker.io/library/busybox"}}

	tests := []struct {
		name     string
		identity *dockerImage.Identity
		want     bool
	}{
		{name: "built and never pushed", identity: &dockerImage.Identity{Build: build}, want: true},
		{name: "built and pushed", identity: &dockerImage.Identity{Build: build, Pull: pull}, want: false},
		{name: "pulled", identity: &dockerImage.Identity{Pull: pull}, want: false},
		{name: "no identity", identity: nil, want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			assert.Equal(t, tt.want, IsLocalBuild(&dockerImage.InspectResponse{Identity: tt.identity}))
		})
	}

	t.Run("no image info", func(t *testing.T) {
		t.Parallel()

		assert.False(t, IsLocalBuild(nil))
	})
}

// TestIsRemovalState verifies that the removing and dead states count as a
// removal and that no other state does.
func TestIsRemovalState(t *testing.T) {
	t.Parallel()

	for _, state := range []dockerContainer.ContainerState{dockerContainer.StateRemoving, dockerContainer.StateDead} {
		assert.True(t, IsRemovalState(state), state)
	}

	for _, state := range []dockerContainer.ContainerState{
		dockerContainer.StateCreated,
		dockerContainer.StateRunning,
		dockerContainer.StatePaused,
		dockerContainer.StateRestarting,
		dockerContainer.StateExited,
		"",
	} {
		assert.False(t, IsRemovalState(state), state)
	}
}

// TestHealthStatus verifies that a health check that is turned off counts as
// none and that one without a result yet counts as starting.
func TestHealthStatus(t *testing.T) {
	t.Parallel()

	reported := func(status dockerContainer.HealthStatus) *dockerContainer.State {
		return &dockerContainer.State{Health: &dockerContainer.Health{Status: status}}
	}
	withTest := func(test ...string) *dockerContainer.Config {
		return &dockerContainer.Config{Healthcheck: &dockerContainer.HealthConfig{Test: test}}
	}

	for _, tt := range []struct {
		name   string
		state  *dockerContainer.State
		config *dockerContainer.Config
		want   dockerContainer.HealthStatus
	}{
		{name: "no state", want: dockerContainer.NoHealthcheck},
		{name: "no health check", state: &dockerContainer.State{}, want: dockerContainer.NoHealthcheck},
		{name: "turned off on Docker", state: &dockerContainer.State{}, config: withTest("NONE"), want: dockerContainer.NoHealthcheck},
		{name: "turned off on Podman", state: reported(""), config: withTest("NONE"), want: dockerContainer.NoHealthcheck},
		{name: "no health check on Podman 4", state: reported(""), config: &dockerContainer.Config{}, want: dockerContainer.NoHealthcheck},
		{name: "no result yet", state: reported(""), config: withTest("CMD", "/healthcheck"), want: dockerContainer.Starting},
		{name: "starting", state: reported(dockerContainer.Starting), config: withTest("CMD", "/healthcheck"), want: dockerContainer.Starting},
		{name: "healthy", state: reported(dockerContainer.Healthy), config: withTest("CMD", "/healthcheck"), want: dockerContainer.Healthy},
		{name: "unhealthy without a config", state: reported(dockerContainer.Unhealthy), want: dockerContainer.Unhealthy},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			assert.Equal(t, tt.want, HealthStatus(&dockerContainer.InspectResponse{State: tt.state, Config: tt.config}))
		})
	}
}

// TestContainer_IsBeingRemoved verifies that IsBeingRemoved holds for a
// container the daemon is removing or failed to remove, and not in any other
// state or without state data.
func TestContainer_IsBeingRemoved(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		info *dockerContainer.InspectResponse
		want bool
	}{
		{name: "removing", info: &dockerContainer.InspectResponse{State: &dockerContainer.State{Status: dockerContainer.StateRemoving}}, want: true},
		{name: "dead", info: &dockerContainer.InspectResponse{State: &dockerContainer.State{Status: dockerContainer.StateDead, Dead: true}}, want: true},
		{name: "exited", info: &dockerContainer.InspectResponse{State: &dockerContainer.State{Status: dockerContainer.StateExited}}, want: false},
		{name: "running", info: &dockerContainer.InspectResponse{State: &dockerContainer.State{Status: dockerContainer.StateRunning, Running: true}}, want: false},
		{name: "no state", info: &dockerContainer.InspectResponse{}, want: false},
		{name: "no inspect data", info: nil, want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			assert.Equal(t, tt.want, NewContainer(nil, tt.info, nil).IsBeingRemoved())
		})
	}
}

// TestContainer_ImageName_originalImageLabel verifies when the Zodiac
// original-image label names the container's image. An image that supplies the
// label could otherwise send the registry credentials to a registry it chose.
// A recreation that runs the same image keeps a label it can't check yet.
func TestContainer_ImageName_originalImageLabel(t *testing.T) {
	t.Parallel()

	const (
		imageID  = "sha256:running"
		original = "registry.example.com/app:v1"
	)

	// unknownLabels leaves the image without a config.
	unknownLabels := func(_ *dockerContainer.InspectResponse, image *dockerImage.InspectResponse) {
		image.Config = nil
	}

	tests := []struct {
		name string
		// created is the reference the container was created from.
		created string
		// image sets what is known about the image's labels.
		image containerfixture.Update
		want  string
		// wantLabel reports whether a recreation keeps the label.
		wantLabel bool
	}{
		{name: "label on the container", created: "app:v1", image: containerfixture.WithImageLabels(nil), want: original, wantLabel: true},
		{
			name:      "image with another value",
			created:   "app:v1",
			image:     containerfixture.WithImageLabels(map[string]string{labels.ZodiacOriginalImage: "other:v1"}),
			want:      original,
			wantLabel: true,
		},
		{
			name:    "image with the same value",
			created: "app:v1",
			image:   containerfixture.WithImageLabels(map[string]string{labels.ZodiacOriginalImage: original}),
			want:    "app:v1",
		},
		{name: "unknown image labels", created: "app:v1", image: unknownLabels, want: "app:v1"},
		{name: "unknown image labels and created from the image ID", created: imageID, image: unknownLabels, want: imageID, wantLabel: true},
		{name: "unknown image labels and created from the bare image ID", created: "running", image: unknownLabels, want: imageID, wantLabel: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			c := MockContainer(
				containerfixture.WithImageID(imageID),
				containerfixture.WithImageName(tt.created),
				containerfixture.WithLabels(map[string]string{labels.ZodiacOriginalImage: original}),
				tt.image,
			)

			assert.Equal(t, tt.want, c.ImageName())

			config := c.GetCreateConfig(false)
			assert.Equal(t, tt.want, config.Image)

			_, hasLabel := config.Labels[labels.ZodiacOriginalImage]
			assert.Equal(t, tt.wantLabel, hasLabel)
		})
	}
}
