package ephemeral

import (
	"context"
	"errors"
	"math"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	cerrdefs "github.com/containerd/errdefs"
	dockerContainer "github.com/moby/moby/api/types/container"
	dockerImage "github.com/moby/moby/api/types/image"
	dockerMount "github.com/moby/moby/api/types/mount"
	dockerNetwork "github.com/moby/moby/api/types/network"
	dockerClient "github.com/moby/moby/client"

	"github.com/nicholas-fedor/watchtower/internal/container"
	"github.com/nicholas-fedor/watchtower/internal/container/labels"
	mockContainer "github.com/nicholas-fedor/watchtower/internal/container/mocks"
	"github.com/nicholas-fedor/watchtower/internal/container/provenance"
	"github.com/nicholas-fedor/watchtower/internal/observability/logging"
	dockerConfig "github.com/nicholas-fedor/watchtower/internal/settings/config/docker"
	"github.com/nicholas-fedor/watchtower/internal/testutil/containerfixture"
	"github.com/nicholas-fedor/watchtower/internal/testutil/logcapture"
	"github.com/nicholas-fedor/watchtower/internal/testutil/modelfixture"
)

// hasPrefixedElement reports whether any element of values starts with prefix.
//
// Parameters:
//   - values: Values to search, such as environment entries.
//   - prefix: Prefix to look for.
//
// Returns:
//   - bool: True when an element starts with prefix.
func hasPrefixedElement(values []string, prefix string) bool {
	return slices.ContainsFunc(values, func(value string) bool {
		return strings.HasPrefix(value, prefix)
	})
}

// TestEphemeralOrchestrator verifies how the self-update orchestrator is built
// from the source container, and how it is created and started.
func TestEphemeralOrchestrator(t *testing.T) {
	t.Parallel()

	t.Run("buildOrchestratorConfig", func(t *testing.T) {
		t.Parallel()

		t.Run("given a source container and container chain", func(t *testing.T) {
			t.Parallel()

			t.Run("should return a config with correct image, command, environment, and labels", func(t *testing.T) {
				t.Parallel()

				source := modelfixture.Container(
					containerfixture.WithID("abc123def456"),
					containerfixture.WithName("watchtower-test"),
					containerfixture.WithImageName("watchtower:latest"),
				)

				config := buildOrchestratorConfig(source, "old1,old2", false, Settings{})

				require.NotNil(t, config)
				assert.Equal(t, "watchtower:latest", config.Image)
				require.Len(t, config.Cmd, 1)
				assert.Contains(t, config.Cmd, "--self-update-orchestrator")

				// Verify environment variables are correctly set.
				assert.Contains(t, config.Env, "WT_ORCHESTRATOR_OLD_ID=abc123def456")
				assert.Contains(t, config.Env, "WT_ORCHESTRATOR_NEW_IMAGE=watchtower:latest")
				assert.Contains(t, config.Env, "WT_ORCHESTRATOR_NEW_IMAGE_ID=")
				assert.Contains(t, config.Env, "WT_ORCHESTRATOR_ORIGINAL_NAME=watchtower-test")
				assert.Contains(t, config.Env, "WT_ORCHESTRATOR_CONTAINER_CHAIN=old1,old2")
				assert.Contains(t, config.Env, "WT_ORCHESTRATOR_CLEANUP=false")
				assert.Contains(t, config.Env, "WT_ORCHESTRATOR_NETWORK_CONTAINER=")

				// Verify the orchestrator label is set but the watchtower label is NOT set.
				assert.Equal(t, "true", config.Labels[labels.EphemeralOrchestrator])
				assert.NotContains(t, config.Labels, "com.centurylinklabs.watchtower")
			})
		})

		t.Run("the update must use an exact image", func(t *testing.T) {
			t.Parallel()

			t.Run("should run that image and pass its ID along with the name", func(t *testing.T) {
				t.Parallel()

				source := modelfixture.Container(
					containerfixture.WithID("abc123"),
					containerfixture.WithName("watchtower"),
					containerfixture.WithImageName("watchtower:latest"),
				)
				source.SetReplacementImage("sha256:accepted")

				config := buildOrchestratorConfig(source, "", false, Settings{})

				assert.Equal(t, "sha256:accepted", config.Image)
				assert.Contains(t, config.Env, "WT_ORCHESTRATOR_NEW_IMAGE=watchtower:latest")
				assert.Contains(t, config.Env, "WT_ORCHESTRATOR_NEW_IMAGE_ID=sha256:accepted")
				assert.Contains(t, config.Env, "WT_ORCHESTRATOR_GIT_COMMIT=")
				assert.Contains(t, config.Env, "WT_ORCHESTRATOR_GIT_TAG=")
			})

			t.Run("should pass the Git commit and tag of a Git build", func(t *testing.T) {
				t.Parallel()

				source := modelfixture.Container(
					containerfixture.WithID("abc123"),
					containerfixture.WithName("watchtower"),
					containerfixture.WithImageName("watchtower:latest"),
				)
				source.SetReplacementImage("sha256:built")
				provenance.ApplyGitStamp(source, "abc1234", "v1.2.3")

				config := buildOrchestratorConfig(source, "", false, Settings{})

				assert.Equal(t, "sha256:built", config.Image)
				assert.Contains(t, config.Env, "WT_ORCHESTRATOR_NEW_IMAGE_ID=sha256:built")
				assert.Contains(t, config.Env, "WT_ORCHESTRATOR_GIT_COMMIT=abc1234")
				assert.Contains(t, config.Env, "WT_ORCHESTRATOR_GIT_TAG=v1.2.3")
			})

			// An orchestrator from v1.26.0 or older creates the replacement from
			// the first value alone. A git- tag can refer to another build of the
			// same commit.
			for _, imageName := range []string{"watchtower:latest", "watchtower:git-0123456"} {
				t.Run("should pass the Git build's ID and the name "+imageName, func(t *testing.T) {
					t.Parallel()

					source := modelfixture.Container(containerfixture.WithImageName(imageName))
					source.SetReplacementImage("sha256:built")
					provenance.ApplyGitStamp(source, "0123456789", "")

					config := buildOrchestratorConfig(source, "", false, Settings{})

					assert.Contains(t, config.Env, "WT_ORCHESTRATOR_NEW_IMAGE=sha256:built")
					assert.Contains(t, config.Env, "WT_ORCHESTRATOR_NEW_IMAGE_NAME="+imageName)
				})
			}
		})

		t.Run("another container caused the recreation", func(t *testing.T) {
			t.Parallel()

			t.Run("should run the source's image and pass its ID", func(t *testing.T) {
				t.Parallel()

				source := modelfixture.Container(
					containerfixture.WithID("abc123"),
					containerfixture.WithName("watchtower"),
					containerfixture.WithImageName("watchtower:latest"),
					containerfixture.WithImageID("sha256:running"),
				)
				source.SetLinkedToRestarting(true)

				config := buildOrchestratorConfig(source, "", false, Settings{})

				assert.Equal(t, "sha256:running", config.Image)
				assert.Contains(t, config.Env, "WT_ORCHESTRATOR_NEW_IMAGE_ID=sha256:running")
			})
		})

		t.Run("the source joins another container's network", func(t *testing.T) {
			t.Parallel()

			t.Run("should pass the network container's name", func(t *testing.T) {
				t.Parallel()

				source := modelfixture.Container(
					containerfixture.WithID("abc123"),
					containerfixture.WithName("watchtower"),
					containerfixture.WithImageName("watchtower:latest"),
					containerfixture.WithNetworkMode("container:vpn"),
				)

				config := buildOrchestratorConfig(source, "", false, Settings{})

				assert.Contains(t, config.Env, "WT_ORCHESTRATOR_NETWORK_CONTAINER=vpn")
			})
		})

		t.Run("cleanup is enabled", func(t *testing.T) {
			t.Parallel()

			t.Run("should set WT_ORCHESTRATOR_CLEANUP to true", func(t *testing.T) {
				t.Parallel()

				source := modelfixture.Container(
					containerfixture.WithID("abc123"),
					containerfixture.WithName("watchtower"),
					containerfixture.WithImageName("watchtower:latest"),
				)

				config := buildOrchestratorConfig(source, "", true, Settings{})

				assert.Contains(t, config.Env, "WT_ORCHESTRATOR_CLEANUP=true")
			})
		})

		t.Run("the old instance has settings", func(t *testing.T) {
			t.Parallel()

			t.Run("should pass them unchanged", func(t *testing.T) {
				t.Parallel()

				source := modelfixture.Container(
					containerfixture.WithID("abc123"),
					containerfixture.WithName("watchtower"),
					containerfixture.WithImageName("watchtower:latest"),
				)

				config := buildOrchestratorConfig(source, "", false, Settings{
					Env: []string{"WATCHTOWER_REMOVE_VOLUMES=true", "WATCHTOWER_LOG_LEVEL=debug", "NO_COLOR=1"},
				})

				assert.Contains(t, config.Env, "WATCHTOWER_REMOVE_VOLUMES=true")
				assert.Contains(t, config.Env, "WATCHTOWER_LOG_LEVEL=debug")
				assert.Contains(t, config.Env, "NO_COLOR=1")
			})
		})

		t.Run("the container chain is empty", func(t *testing.T) {
			t.Parallel()

			t.Run("should include an empty container chain env var", func(t *testing.T) {
				t.Parallel()

				source := modelfixture.Container(
					containerfixture.WithID("abc123"),
					containerfixture.WithName("watchtower"),
					containerfixture.WithImageName("watchtower:latest"),
				)

				config := buildOrchestratorConfig(source, "", false, Settings{})

				assert.Contains(t, config.Env, "WT_ORCHESTRATOR_CONTAINER_CHAIN=")
			})
		})

		t.Run("the old instance has Docker connection settings", func(t *testing.T) {
			t.Parallel()

			t.Run("should forward them as the Docker environment variables", func(t *testing.T) {
				t.Parallel()

				source := modelfixture.Container(
					containerfixture.WithID("abc123"),
					containerfixture.WithName("watchtower"),
					containerfixture.WithImageName("watchtower:latest"),
				)

				config := buildOrchestratorConfig(source, "chain1", false, Settings{
					Docker: dockerConfig.Docker{
						Host:       "tcp://remote:2376",
						APIVersion: "1.41",
						CertPath:   "/certs",
						TLSVerify:  true,
					},
				})

				assert.Contains(t, config.Env, "DOCKER_HOST=tcp://remote:2376")
				assert.Contains(t, config.Env, "DOCKER_TLS_VERIFY=1")
				assert.Contains(t, config.Env, "DOCKER_CERT_PATH=/certs")
				assert.Contains(t, config.Env, "DOCKER_API_VERSION=1.41")
			})
		})

		t.Run("the old instance has no Docker connection settings", func(t *testing.T) {
			t.Parallel()

			t.Run("should leave out the Docker environment variables", func(t *testing.T) {
				t.Parallel()

				source := modelfixture.Container(
					containerfixture.WithID("abc123"),
					containerfixture.WithName("watchtower"),
					containerfixture.WithImageName("watchtower:latest"),
				)

				config := buildOrchestratorConfig(source, "chain1", false, Settings{})

				// The orchestrator variables are still set.
				assert.Contains(t, config.Env, "WT_ORCHESTRATOR_OLD_ID=abc123")
				assert.False(t, hasPrefixedElement(config.Env, "DOCKER_"), "%v", config.Env)
			})
		})
	})

	t.Run("buildOrchestratorHostConfig", func(t *testing.T) {
		t.Parallel()

		t.Run("should return a host config with AutoRemove and the given mounts", func(t *testing.T) {
			t.Parallel()

			binds := []string{"/var/run/docker.sock:/var/run/docker.sock"}
			mounts := []dockerMount.Mount{{Type: dockerMount.TypeBind, Source: "/srv/certs", Target: "/certs"}}
			source := modelfixture.Container()
			hostConfig := buildOrchestratorHostConfig(binds, mounts, source)

			require.NotNil(t, hostConfig)
			assert.True(t, hostConfig.AutoRemove)
			assert.Equal(t, binds, hostConfig.Binds)
			assert.Equal(t, mounts, hostConfig.Mounts)
		})

		t.Run("should not set port bindings", func(t *testing.T) {
			t.Parallel()

			source := modelfixture.Container()
			hostConfig := buildOrchestratorHostConfig(nil, nil, source)

			assert.Nil(t, hostConfig.PortBindings)
		})

		t.Run("should not set a restart policy", func(t *testing.T) {
			t.Parallel()

			source := modelfixture.Container()
			hostConfig := buildOrchestratorHostConfig(nil, nil, source)

			assert.Empty(t, hostConfig.RestartPolicy.Name)
		})

		t.Run("source container has a network mode", func(t *testing.T) {
			t.Parallel()

			t.Run("should inherit the source NetworkMode", func(t *testing.T) {
				t.Parallel()

				source := modelfixture.Container(containerfixture.WithNetworkMode("host"))
				hostConfig := buildOrchestratorHostConfig(nil, nil, source)

				assert.Equal(t, dockerContainer.NetworkMode("host"), hostConfig.NetworkMode)
			})
		})

		t.Run("source container reaches the daemon with custom settings", func(t *testing.T) {
			t.Parallel()

			t.Run("should inherit its host entries, DNS, security and user namespace settings", func(t *testing.T) {
				t.Parallel()

				dns := []netip.Addr{netip.MustParseAddr("192.0.2.53")}
				source := modelfixture.Container(func(c *dockerContainer.InspectResponse, _ *dockerImage.InspectResponse) {
					c.HostConfig.ExtraHosts = []string{"dockerhost:host-gateway"}
					c.HostConfig.DNS = dns
					c.HostConfig.DNSSearch = []string{"example.com"}
					c.HostConfig.DNSOptions = []string{"ndots:2"}
					c.HostConfig.SecurityOpt = []string{"label=disable"}
					c.HostConfig.UsernsMode = "host"
				})
				hostConfig := buildOrchestratorHostConfig(nil, nil, source)

				assert.Equal(t, []string{"dockerhost:host-gateway"}, hostConfig.ExtraHosts)
				assert.Equal(t, dns, hostConfig.DNS)
				assert.Equal(t, []string{"example.com"}, hostConfig.DNSSearch)
				assert.Equal(t, []string{"ndots:2"}, hostConfig.DNSOptions)
				assert.Equal(t, []string{"label=disable"}, hostConfig.SecurityOpt)
				assert.Equal(t, dockerContainer.UsernsMode("host"), hostConfig.UsernsMode)
			})
		})

		t.Run("source container has a log driver", func(t *testing.T) {
			t.Parallel()

			t.Run("should inherit it with its options", func(t *testing.T) {
				t.Parallel()

				logConfig := dockerContainer.LogConfig{Type: "local", Config: map[string]string{"max-size": "10m"}}
				source := modelfixture.Container(containerfixture.WithLogConfig(logConfig))
				hostConfig := buildOrchestratorHostConfig(nil, nil, source)

				assert.Equal(t, logConfig, hostConfig.LogConfig)
			})

			t.Run("should use the daemon's default without one", func(t *testing.T) {
				t.Parallel()

				hostConfig := buildOrchestratorHostConfig(nil, nil, modelfixture.Container())

				assert.Empty(t, hostConfig.LogConfig.Type)
			})
		})
	})

	t.Run("CreateEphemeralOrchestrator", func(t *testing.T) {
		t.Parallel()

		const orchestratorName = "watchtower-orchestrator-source123"

		// createOptions matches the create options of the orchestrator for source.
		createOptions := mock.MatchedBy(func(options dockerClient.ContainerCreateOptions) bool {
			return options.Name == orchestratorName && options.Config != nil && options.Config.Image == "watchtower:latest"
		})

		// newSource returns the Watchtower container being replaced.
		newSource := func() *container.Container {
			return modelfixture.Container(
				containerfixture.WithID("source123"),
				containerfixture.WithName("watchtower-source"),
				containerfixture.WithImageName("watchtower:latest"),
			)
		}

		serverError := errors.New("Error response from daemon: internal server error")

		t.Run("creation and start succeed", func(t *testing.T) {
			t.Parallel()

			t.Run("should return the orchestrator container ID", func(t *testing.T) {
				t.Parallel()

				api := mockContainer.NewMockAPIClient(t)
				api.EXPECT().ContainerCreate(mock.Anything, createOptions).
					Return(dockerClient.ContainerCreateResult{ID: "orchestrator-id-123"}, nil).Once()
				api.EXPECT().ContainerStart(mock.Anything, "orchestrator-id-123", dockerClient.ContainerStartOptions{}).
					Return(dockerClient.ContainerStartResult{}, nil).Once()

				orchestratorID, err := CreateOrchestrator(
					newTestLogger(t), t.Context(), api, newSource(), "chain1", false, Settings{},
				)

				require.NoError(t, err)
				assert.Equal(t, container.ContainerID("orchestrator-id-123"), orchestratorID)
			})
		})

		t.Run("ContainerCreate fails", func(t *testing.T) {
			t.Parallel()

			// The caller reports the failure, so nothing is logged above debug.
			t.Run("should return an error wrapping errEphemeralCreateFailed", func(t *testing.T) {
				t.Parallel()

				api := mockContainer.NewMockAPIClient(t)
				api.EXPECT().ContainerCreate(mock.Anything, createOptions).
					Return(dockerClient.ContainerCreateResult{}, serverError).Once()

				log, buf := logcapture.NewJSON(zerolog.InfoLevel)

				orchestratorID, err := CreateOrchestrator(
					log, t.Context(), api, newSource(), "chain1", false, Settings{},
				)

				require.ErrorIs(t, err, errEphemeralCreateFailed)
				assert.Empty(t, orchestratorID)
				assert.Empty(t, buf.String())
			})
		})

		t.Run("ContainerStart fails", func(t *testing.T) {
			t.Parallel()

			t.Run("should attempt cleanup and return errEphemeralStartFailed", func(t *testing.T) {
				t.Parallel()

				// The parent is canceled, as when Watchtower shuts down during
				// the handoff. It carries a value the cleanup context keeps.
				type callerKey struct{}

				ctx, cancel := context.WithCancel(context.WithValue(t.Context(), callerKey{}, "caller"))
				cancel()

				api := mockContainer.NewMockAPIClient(t)
				api.EXPECT().ContainerCreate(mock.Anything, createOptions).
					Return(dockerClient.ContainerCreateResult{ID: "orchestrator-fail-start"}, nil).Once()
				api.EXPECT().ContainerStart(mock.Anything, "orchestrator-fail-start", dockerClient.ContainerStartOptions{}).
					Return(dockerClient.ContainerStartResult{}, serverError).Once()
				// The created container is removed with a context derived from
				// the parent, without its cancellation.
				api.EXPECT().ContainerRemove(
					mock.MatchedBy(func(ctx context.Context) bool {
						return ctx.Err() == nil && ctx.Value(callerKey{}) == "caller"
					}),
					"orchestrator-fail-start",
					dockerClient.ContainerRemoveOptions{RemoveVolumes: true, Force: true},
				).Return(dockerClient.ContainerRemoveResult{}, nil).Once()

				log, buf := logcapture.NewJSON(zerolog.InfoLevel)

				orchestratorID, err := CreateOrchestrator(
					log, ctx, api, newSource(), "chain1", false, Settings{},
				)

				require.ErrorIs(t, err, errEphemeralStartFailed)
				assert.Empty(t, orchestratorID)
				assert.Empty(t, buf.String())
			})

			// An orchestrator that is created but never started stays behind
			// when its removal fails, so the warning names its ID.
			t.Run("should warn with the orchestrator's ID when cleanup fails", func(t *testing.T) {
				t.Parallel()

				api := mockContainer.NewMockAPIClient(t)
				api.EXPECT().ContainerCreate(mock.Anything, createOptions).
					Return(dockerClient.ContainerCreateResult{ID: "0dd0dd0000001234"}, nil).Once()
				api.EXPECT().ContainerStart(mock.Anything, "0dd0dd0000001234", dockerClient.ContainerStartOptions{}).
					Return(dockerClient.ContainerStartResult{}, serverError).Once()
				api.EXPECT().ContainerRemove(mock.Anything, "0dd0dd0000001234", dockerClient.ContainerRemoveOptions{RemoveVolumes: true, Force: true}).
					Return(dockerClient.ContainerRemoveResult{}, errors.New("removal in progress")).Once()

				// cleanupEntry is the warning about the orchestrator left behind.
				type cleanupEntry struct {
					Level          string `json:"level"`
					Message        string `json:"message"`
					OrchestratorID string `json:"orchestrator_id"`
					Error          string `json:"error"`
				}

				log, buf := logcapture.NewJSON(zerolog.InfoLevel)

				_, err := CreateOrchestrator(log, t.Context(), api, newSource(), "chain1", false, Settings{})
				require.ErrorIs(t, err, errEphemeralStartFailed)

				assert.Equal(t, []cleanupEntry{{
					Level:          "warn",
					Message:        logging.OrchestratorCleanupFailed,
					OrchestratorID: "0dd0dd000000",
					Error:          "removal in progress",
				}}, logcapture.Entries[cleanupEntry](t, buf.String()))
			})
		})

		// An orchestrator whose start failed and whose removal also failed
		// keeps the name the next self-update of the same container needs.
		t.Run("the orchestrator's name is taken", func(t *testing.T) {
			t.Parallel()

			orchestratorLabels := map[string]string{labels.EphemeralOrchestrator: "true"}

			// holder returns the inspect result of the container holding the name.
			holder := func(containerLabels map[string]string, running bool, age time.Duration) dockerClient.ContainerInspectResult {
				info, _ := containerfixture.Inspect(
					containerfixture.WithID("0dd0dd0000001234"),
					containerfixture.WithName(orchestratorName),
					containerfixture.WithLabels(containerLabels),
					containerfixture.WithContainerState(dockerContainer.State{Running: running}),
					containerfixture.WithCreated(time.Now().Add(-age)),
				)

				return dockerClient.ContainerInspectResult{Container: *info}
			}

			tests := []struct {
				name string
				// inspect is the result of inspecting the name's holder.
				inspect dockerClient.ContainerInspectResult
				// inspectErr fails the inspect of the name's holder.
				inspectErr error
				// removes reports whether the holder is removed.
				removes bool
				// removeErr fails the removal of the holder.
				removeErr error
				// recreates reports whether the orchestrator is created again.
				recreates bool
				// recreateErr fails the second create.
				recreateErr error
			}{
				{
					name:      "should remove an orchestrator that is not running and create it again",
					inspect:   holder(orchestratorLabels, false, 0),
					removes:   true,
					recreates: true,
				},
				{
					name:       "should create it again when the holder is gone before the inspect",
					inspectErr: cerrdefs.ErrNotFound,
					recreates:  true,
				},
				{
					name:      "should create it again when the leftover is gone before the removal",
					inspect:   holder(orchestratorLabels, false, 0),
					removes:   true,
					removeErr: cerrdefs.ErrNotFound,
					recreates: true,
				},
				{
					name:    "should keep a running orchestrator that may still be handing off",
					inspect: holder(orchestratorLabels, true, 0),
				},
				{
					name:      "should remove an orchestrator that runs past its time limit and create it again",
					inspect:   holder(orchestratorLabels, true, time.Hour),
					removes:   true,
					recreates: true,
				},
				{
					name:    "should keep a container that is not an orchestrator",
					inspect: holder(nil, false, 0),
				},
				{
					name:       "should return the conflict when the holder cannot be inspected",
					inspectErr: serverError,
				},
				{
					name:      "should return the conflict when the leftover cannot be removed",
					inspect:   holder(orchestratorLabels, false, 0),
					removes:   true,
					removeErr: errors.New("removal in progress"),
				},
				{
					name:        "should return the second create's error",
					inspect:     holder(orchestratorLabels, false, 0),
					removes:     true,
					recreates:   true,
					recreateErr: serverError,
				},
			}

			for _, tt := range tests {
				t.Run(tt.name, func(t *testing.T) {
					t.Parallel()

					api := mockContainer.NewMockAPIClient(t)
					api.EXPECT().ContainerCreate(mock.Anything, createOptions).
						Return(dockerClient.ContainerCreateResult{}, cerrdefs.ErrConflict).Once()
					api.EXPECT().ContainerInspect(mock.Anything, orchestratorName, dockerClient.ContainerInspectOptions{}).
						Return(tt.inspect, tt.inspectErr).Once()

					var wantErr error = cerrdefs.ErrConflict

					if tt.removes {
						api.EXPECT().ContainerRemove(mock.Anything, tt.inspect.Container.ID, dockerClient.ContainerRemoveOptions{Force: true}).
							Return(dockerClient.ContainerRemoveResult{}, tt.removeErr).Once()
					}

					if tt.recreates {
						wantErr = tt.recreateErr

						api.EXPECT().ContainerCreate(mock.Anything, createOptions).
							Return(dockerClient.ContainerCreateResult{ID: "orchestrator-id-123"}, tt.recreateErr).Once()
					}

					if tt.recreates && tt.recreateErr == nil {
						api.EXPECT().ContainerStart(mock.Anything, "orchestrator-id-123", dockerClient.ContainerStartOptions{}).
							Return(dockerClient.ContainerStartResult{}, nil).Once()
					}

					log, buf := logcapture.NewJSON(zerolog.InfoLevel)

					orchestratorID, err := CreateOrchestrator(
						log, t.Context(), api, newSource(), "chain1", false, Settings{},
					)

					// The caller reports the outcome, so nothing is logged above
					// debug.
					assert.Empty(t, buf.String())

					if wantErr == nil {
						require.NoError(t, err)
						assert.Equal(t, container.ContainerID("orchestrator-id-123"), orchestratorID)

						return
					}

					require.ErrorIs(t, err, errEphemeralCreateFailed)
					require.ErrorIs(t, err, wantErr)
					assert.Empty(t, orchestratorID)
				})
			}
		})
	})
}

// TestIsReplacing verifies that an orchestrator counts as replacing the source
// container while it has that container's ID in its name and runs within its
// time limit.
func TestIsReplacing(t *testing.T) {
	t.Parallel()

	const sourceID = "source123"

	tests := []struct {
		name          string
		containerName string
		age           time.Duration
		running       bool
		want          bool
	}{
		{name: "running", containerName: "/watchtower-orchestrator-source123", running: true, want: true},
		{name: "running past its time limit", containerName: "/watchtower-orchestrator-source123", age: time.Hour, running: true},
		{name: "not running", containerName: "/watchtower-orchestrator-source123"},
		{name: "running for another container", containerName: "/watchtower-orchestrator-source456", running: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			candidate := modelfixture.Container(
				containerfixture.WithName(tt.containerName),
				containerfixture.WithLabels(map[string]string{labels.EphemeralOrchestrator: "true"}),
				containerfixture.WithContainerState(dockerContainer.State{Running: tt.running}),
				containerfixture.WithCreated(time.Now().Add(-tt.age)),
			)

			assert.Equal(t, tt.want, IsReplacing(candidate, sourceID))
		})
	}
}

// TestOrchestratorState verifies which orchestrators may still be handing off
// and which ones an interrupted self-update left behind. One that is about to
// start is neither.
func TestOrchestratorState(t *testing.T) {
	t.Parallel()

	running := dockerContainer.State{Running: true}

	tests := []struct {
		name  string
		state dockerContainer.State
		// limit is the recorded time limit. Empty records none.
		limit string
		age   time.Duration
		// ageless leaves the creation time unset.
		ageless bool
		// unlabeled leaves the orchestrator label out.
		unlabeled    bool
		wantHandsOff bool
		wantOrphaned bool
	}{
		{name: "running within its limit", state: running, limit: "2h0m0s", age: 119 * time.Minute, wantHandsOff: true},
		{name: "running past its limit", state: running, limit: "2h0m0s", age: 121 * time.Minute, wantOrphaned: true},
		{name: "paused past its limit", state: dockerContainer.State{Running: true, Paused: true}, limit: "2h0m0s", age: 121 * time.Minute, wantOrphaned: true},
		{name: "running for 19 minutes without a limit", state: running, age: 19 * time.Minute, wantHandsOff: true},
		{name: "running for 21 minutes without a limit", state: running, age: 21 * time.Minute, wantOrphaned: true},
		{name: "running for 21 minutes with an invalid limit", state: running, limit: "soon", age: 21 * time.Minute, wantOrphaned: true},
		{name: "running with an unset creation time", state: running, ageless: true, wantHandsOff: true},
		{name: "created 9 minutes ago and not running", limit: "2h0m0s", age: 9 * time.Minute},
		{name: "created 11 minutes ago and not running", limit: "2h0m0s", age: 11 * time.Minute, wantOrphaned: true},
		{name: "not running with an unset creation time", ageless: true},
		{name: "not an orchestrator", state: running, age: time.Hour, unlabeled: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			containerLabels := map[string]string{}
			if !tt.unlabeled {
				containerLabels[labels.EphemeralOrchestrator] = "true"
			}

			if tt.limit != "" {
				containerLabels[labels.EphemeralOrchestratorTimeLimit] = tt.limit
			}

			created := time.Now().Add(-tt.age)
			if tt.ageless {
				created = time.Time{}
			}

			candidate := modelfixture.Container(
				containerfixture.WithName("/watchtower-orchestrator-source123"),
				containerfixture.WithLabels(containerLabels),
				containerfixture.WithContainerState(tt.state),
				containerfixture.WithCreated(created),
			)

			assert.Equal(t, tt.wantHandsOff, isHandingOff(candidate), "handing off")
			assert.Equal(t, tt.wantOrphaned, IsOrphaned(candidate), "orphaned")
		})
	}
}

// TestBuildOrchestratorConfig_timeLimit verifies that the orchestrator records
// a time limit that leaves room for two stops with the source container's stop
// timeout.
func TestBuildOrchestratorConfig_timeLimit(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		// stopTimeout is the source container's stop timeout in seconds. Nil
		// sets none.
		stopTimeout *int
		want        time.Duration
	}{
		{name: "no stop timeout", want: 20 * time.Minute},
		{name: "a stop timeout of an hour", stopTimeout: new(3600), want: 140 * time.Minute},
		{name: "a stop without an end", stopTimeout: new(-1), want: 20 * time.Minute},
		{name: "the longest stop timeout", stopTimeout: new(math.MaxInt), want: math.MaxInt64},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			source := modelfixture.Container(func(c *dockerContainer.InspectResponse, _ *dockerImage.InspectResponse) {
				c.Config.StopTimeout = tt.stopTimeout
			})

			config := buildOrchestratorConfig(source, "", false, Settings{})

			got, err := time.ParseDuration(config.Labels[labels.EphemeralOrchestratorTimeLimit])
			require.NoError(t, err)
			// Halving the longest duration can round it down by a nanosecond.
			assert.InDelta(t, tt.want, got, 1)
		})
	}
}

// TestCreateOrchestrator_connectsNetworks verifies that the orchestrator joins
// the source container's networks that the create left out before it starts,
// with their gateway priorities but without the addresses and aliases the
// running source container holds, and that a failed connection removes it.
func TestCreateOrchestrator_connectsNetworks(t *testing.T) {
	t.Parallel()

	const orchestratorID = "orchestrator-net"

	serverError := errors.New("Error response from daemon: internal server error")

	tests := []struct {
		name string
		// source configures the Watchtower container the update replaces.
		source []containerfixture.Update
		// inspectErr fails the inspect of the created orchestrator.
		inspectErr error
		// createEndpoints holds the endpoints in the orchestrator's create
		// request.
		createEndpoints map[string]*dockerNetwork.EndpointSettings
		// joined lists the networks the create joined. A case that lists
		// them or fails the inspect expects an inspect of the orchestrator.
		joined []string
		// connects lists the networks connected after the create, in order.
		connects []string
		// connectEndpoints holds the endpoint settings of each connection that
		// has any.
		connectEndpoints map[string]*dockerNetwork.EndpointSettings
		// connectErr fails the last connection.
		connectErr error
		wantErr    error
	}{
		{
			name: "joins the networks the create left out",
			source: []containerfixture.Update{
				containerfixture.WithNetworkMode("frontnet"),
				containerfixture.WithNetworks("frontnet", "proxynet", "backnet"),
			},
			joined:   []string{"frontnet"},
			connects: []string{"backnet", "proxynet"},
		},
		{
			// The priorities differ, so a network given another network's
			// priority fails the case.
			name: "keeps each network's gateway priority",
			source: []containerfixture.Update{
				containerfixture.WithNetworkMode("frontnet"),
				containerfixture.WithNetworkSettings(map[string]*dockerNetwork.EndpointSettings{
					"frontnet": {GwPriority: 5, Aliases: []string{"watchtower"}},
					"proxynet": {GwPriority: 10, Aliases: []string{"watchtower"}},
					"backnet":  {},
				}),
			},
			createEndpoints: map[string]*dockerNetwork.EndpointSettings{"frontnet": {GwPriority: 5}},
			joined:          []string{"frontnet"},
			connects:        []string{"backnet", "proxynet"},
			connectEndpoints: map[string]*dockerNetwork.EndpointSettings{
				"proxynet": {GwPriority: 10},
			},
		},
		{
			// Docker keeps a network given by ID as the ID in the network mode.
			name: "keeps the gateway priority of a network mode given by ID",
			source: []containerfixture.Update{
				containerfixture.WithNetworkMode("0bc8b0ec1c8f915c2fddce8da9524fbb78948b9a5e0d835f0e647c2d2ceb23e5"),
				containerfixture.WithNetworkSettings(map[string]*dockerNetwork.EndpointSettings{
					"frontnet": {NetworkID: "0bc8b0ec1c8f915c2fddce8da9524fbb78948b9a5e0d835f0e647c2d2ceb23e5", GwPriority: 5},
					"proxynet": {NetworkID: "7d2e41a9f310a6b3c58e0f2d9147b6c3e8a05f9d2c71b4e6a3f8d0c5b29e7a14", GwPriority: 10},
				}),
			},
			createEndpoints: map[string]*dockerNetwork.EndpointSettings{"0bc8b0ec1c8f915c2fddce8da9524fbb78948b9a5e0d835f0e647c2d2ceb23e5": {GwPriority: 5}},
			joined:          []string{"frontnet"},
			connects:        []string{"proxynet"},
			connectEndpoints: map[string]*dockerNetwork.EndpointSettings{
				"proxynet": {GwPriority: 10},
			},
		},
		{
			name: "connects nothing when the create joined every network",
			source: []containerfixture.Update{
				containerfixture.WithNetworkMode("default"),
				containerfixture.WithNetworks("bridge"),
			},
			joined: []string{"bridge"},
		},
		{
			name:   "has no networks to join",
			source: []containerfixture.Update{containerfixture.WithNetworkMode("frontnet")},
		},
		{
			// Podman reports the networks of the container whose namespace
			// the source joins.
			name: "source joins another container's network",
			source: []containerfixture.Update{
				containerfixture.WithNetworkMode("container:vpn"),
				containerfixture.WithNetworks("frontnet", "proxynet"),
			},
		},
		{
			name: "removes the orchestrator when it cannot be inspected",
			source: []containerfixture.Update{
				containerfixture.WithNetworkMode("frontnet"),
				containerfixture.WithNetworks("frontnet", "proxynet"),
			},
			inspectErr: serverError,
			wantErr:    errEphemeralInspectFailed,
		},
		{
			name: "removes the orchestrator when a network cannot be connected",
			source: []containerfixture.Update{
				containerfixture.WithNetworkMode("frontnet"),
				containerfixture.WithNetworks("frontnet", "proxynet"),
			},
			joined:     []string{"frontnet"},
			connects:   []string{"proxynet"},
			connectErr: serverError,
			wantErr:    errEphemeralNetworkFailed,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			source := modelfixture.Container(append([]containerfixture.Update{
				containerfixture.WithID("source123"),
				containerfixture.WithName("watchtower-source"),
				containerfixture.WithImageName("watchtower:latest"),
			}, tt.source...)...)

			api := mockContainer.NewMockAPIClient(t)
			calls := []*mock.Call{
				api.EXPECT().ContainerCreate(mock.Anything, mock.MatchedBy(
					func(options dockerClient.ContainerCreateOptions) bool {
						return assert.ObjectsAreEqual(tt.createEndpoints, options.NetworkingConfig.EndpointsConfig)
					},
				)).Return(dockerClient.ContainerCreateResult{ID: orchestratorID}, nil).Once(),
			}

			if tt.joined != nil || tt.inspectErr != nil {
				created := dockerClient.ContainerInspectResult{}
				created.Container.NetworkSettings = &dockerContainer.NetworkSettings{
					Networks: make(map[string]*dockerNetwork.EndpointSettings),
				}

				for _, name := range tt.joined {
					created.Container.NetworkSettings.Networks[name] = &dockerNetwork.EndpointSettings{}
				}

				calls = append(calls, api.EXPECT().
					ContainerInspect(mock.Anything, orchestratorID, dockerClient.ContainerInspectOptions{}).
					Return(created, tt.inspectErr).Once())
			}

			for i, name := range tt.connects {
				var err error
				if i == len(tt.connects)-1 {
					err = tt.connectErr
				}

				calls = append(calls, api.EXPECT().
					NetworkConnect(mock.Anything, name, dockerClient.NetworkConnectOptions{
						Container:      orchestratorID,
						EndpointConfig: tt.connectEndpoints[name],
					}).
					Return(dockerClient.NetworkConnectResult{}, err).Once())
			}

			if tt.wantErr == nil {
				calls = append(calls, api.EXPECT().
					ContainerStart(mock.Anything, orchestratorID, dockerClient.ContainerStartOptions{}).
					Return(dockerClient.ContainerStartResult{}, nil).Once())
			} else {
				calls = append(calls, api.EXPECT().
					ContainerRemove(mock.Anything, orchestratorID, dockerClient.ContainerRemoveOptions{RemoveVolumes: true, Force: true}).
					Return(dockerClient.ContainerRemoveResult{}, nil).Once())
			}

			mock.InOrder(calls...)

			gotID, err := CreateOrchestrator(
				newTestLogger(t), t.Context(), api, source, "chain1", false, Settings{},
			)

			if tt.wantErr != nil {
				require.ErrorIs(t, err, tt.wantErr)
				require.ErrorIs(t, err, serverError)
				assert.Empty(t, gotID)

				return
			}

			require.NoError(t, err)
			assert.Equal(t, container.ContainerID(orchestratorID), gotID)
		})
	}
}

// TestCreateOrchestrator_forwardsDockerSettings verifies that the orchestrator
// receives the old instance's resolved Docker settings, which also hold
// values given as command-line flags, rather than the source container's
// environment, and that it gets the mounts those settings need.
func TestCreateOrchestrator_forwardsDockerSettings(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		docker dockerConfig.Docker
		// The source container's environment, working directory, and binds.
		env        []string
		workingDir string
		binds      []string
		// wantEnv lists every Docker connection variable the orchestrator gets.
		wantEnv   []string
		wantBinds []string
	}{
		{
			name:      "a host given as a flag replaces the source environment",
			docker:    dockerConfig.Docker{Host: "tcp://socket-proxy:2375"},
			env:       []string{"DOCKER_HOST=unix:///var/run/docker.sock"},
			binds:     []string{"/var/run/docker.sock:/var/run/docker.sock"},
			wantEnv:   []string{"DOCKER_HOST=tcp://socket-proxy:2375"},
			wantBinds: nil,
		},
		{
			name:      "TLS verification off is left out",
			docker:    dockerConfig.Docker{Host: "tcp://docker.example.com:2376", CertPath: "/certs"},
			env:       []string{"DOCKER_TLS_VERIFY=1"},
			binds:     []string{"/srv/certs:/certs"},
			wantEnv:   []string{"DOCKER_HOST=tcp://docker.example.com:2376", "DOCKER_TLS=1", "DOCKER_CERT_PATH=/certs"},
			wantBinds: []string{"/srv/certs:/certs"},
		},
		{
			name:       "a relative certificate path is resolved against the working directory",
			docker:     dockerConfig.Docker{Host: "tcp://docker.example.com:2376", CertPath: "certs", TLSVerify: true},
			workingDir: "/watchtower",
			binds:      []string{"/srv/certs:/watchtower/certs", "/srv/other:/certs"},
			wantEnv: []string{
				"DOCKER_HOST=tcp://docker.example.com:2376", "DOCKER_TLS=1", "DOCKER_TLS_VERIFY=1",
				"DOCKER_CERT_PATH=/watchtower/certs",
			},
			wantBinds: []string{"/srv/certs:/watchtower/certs"},
		},
		{
			name:      "a relative certificate path without a working directory starts at the root",
			docker:    dockerConfig.Docker{Host: "tcp://docker.example.com:2376", CertPath: "certs"},
			binds:     []string{"/srv/certs:/certs"},
			wantEnv:   []string{"DOCKER_HOST=tcp://docker.example.com:2376", "DOCKER_TLS=1", "DOCKER_CERT_PATH=/certs"},
			wantBinds: []string{"/srv/certs:/certs"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var created dockerClient.ContainerCreateOptions

			api := mockContainer.NewMockAPIClient(t)
			api.EXPECT().ContainerCreate(mock.Anything, mock.Anything).
				Run(func(_ context.Context, options dockerClient.ContainerCreateOptions) { created = options }).
				Return(dockerClient.ContainerCreateResult{ID: "orchestrator-id"}, nil).Once()
			api.EXPECT().ContainerStart(mock.Anything, "orchestrator-id", dockerClient.ContainerStartOptions{}).
				Return(dockerClient.ContainerStartResult{}, nil).Once()

			source := modelfixture.Container(
				containerfixture.WithID("source123"),
				containerfixture.WithName("watchtower-source"),
				containerfixture.WithImageName("watchtower:latest"),
				containerfixture.WithEnv(tt.env),
				containerfixture.WithWorkingDir(tt.workingDir),
				containerfixture.WithBinds(tt.binds),
			)

			_, err := CreateOrchestrator(newTestLogger(t), t.Context(), api, source, "chain1", false,
				Settings{Docker: tt.docker})
			require.NoError(t, err)

			require.NotNil(t, created.Config)
			require.NotNil(t, created.HostConfig)

			// Comparing the whole list catches a duplicate or a value copied from
			// the source environment.
			var gotEnv []string

			for _, entry := range created.Config.Env {
				if strings.HasPrefix(entry, "DOCKER_") {
					gotEnv = append(gotEnv, entry)
				}
			}

			assert.ElementsMatch(t, tt.wantEnv, gotEnv)
			assert.Equal(t, tt.wantBinds, created.HostConfig.Binds)
		})
	}
}

// TestConnectionMounts verifies the mounts the orchestrator needs to connect to
// the daemon that the Docker settings name. The orchestrator must mount a local
// socket at the path the forwarded host names, and it mounts the source
// container's mounts of ca.pem, cert.pem and key.pem whenever the settings
// include a certificate path.
// The source container's bind strings and its bind and named volume mount
// specifications both count. The orchestrator gets each in the form the source
// container declares it.
func TestConnectionMounts(t *testing.T) {
	t.Parallel()

	// defaultSocket is the socket an empty host connects through on this
	// platform.
	defaultSocket, _ := dockerConfig.Docker{}.SocketPath()

	tests := []struct {
		name   string
		docker dockerConfig.Docker
		binds  []string
		mounts []dockerMount.Mount
		// want lists the orchestrator's bind strings, and wantMounts its
		// mount specifications.
		want       []string
		wantMounts []dockerMount.Mount
	}{
		{
			name:   "default socket mounted from another host path",
			docker: dockerConfig.Docker{Host: "unix:///var/run/docker.sock"},
			binds:  []string{"/custom/docker.sock:/var/run/docker.sock", "/data:/data"},
			want:   []string{"/custom/docker.sock:/var/run/docker.sock"},
		},
		{
			name:   "default socket without a mount keeps its own path",
			docker: dockerConfig.Docker{Host: "unix:///var/run/docker.sock"},
			want:   []string{"/var/run/docker.sock:/var/run/docker.sock"},
		},
		{
			name:   "empty host uses the Docker SDK's default socket",
			docker: dockerConfig.Docker{},
			want:   []string{defaultSocket + ":" + defaultSocket},
		},
		{
			name:   "socket proxy mounted at the host path",
			docker: dockerConfig.Docker{Host: "unix:///run/proxy/proxy.sock"},
			binds:  []string{"/srv/proxy/proxy.sock:/run/proxy/proxy.sock", "/var/run/docker.sock:/var/run/docker.sock"},
			want:   []string{"/srv/proxy/proxy.sock:/run/proxy/proxy.sock"},
		},
		{
			name:   "Docker socket mounted at a custom host path",
			docker: dockerConfig.Docker{Host: "unix:///var/run/host-docker.sock"},
			binds:  []string{"/var/run/docker.sock:/var/run/host-docker.sock:ro"},
			want:   []string{"/var/run/docker.sock:/var/run/host-docker.sock:ro"},
		},
		{
			name:   "socket without a mount keeps its own path",
			docker: dockerConfig.Docker{Host: "unix:///run/custom.sock"},
			binds:  []string{"/data:/data"},
			want:   []string{"/run/custom.sock:/run/custom.sock"},
		},
		{
			name:   "socket path that another mount only names on the host side",
			docker: dockerConfig.Docker{Host: "unix:///custom/docker.sock"},
			binds:  []string{"/custom/docker.sock:/var/run/docker.sock"},
			want:   []string{"/custom/docker.sock:/custom/docker.sock"},
		},
		{
			name:   "socket mounted through its directory",
			docker: dockerConfig.Docker{Host: "unix:///run/proxy/proxy.sock"},
			binds:  []string{"/srv/proxy:/run/proxy"},
			want:   []string{"/srv/proxy:/run/proxy"},
		},
		{
			name:   "socket mounted through a named volume",
			docker: dockerConfig.Docker{Host: "unix:///run/proxy/proxy.sock"},
			binds:  []string{"proxyvol:/run/proxy:ro"},
			want:   []string{"proxyvol:/run/proxy:ro"},
		},
		{
			name:   "the most specific mount wins",
			docker: dockerConfig.Docker{Host: "unix:///run/proxy/proxy.sock"},
			binds:  []string{"/srv:/run", "/srv/proxy/proxy.sock:/run/proxy/proxy.sock", "/srv/proxy:/run/proxy"},
			want:   []string{"/srv/proxy/proxy.sock:/run/proxy/proxy.sock"},
		},
		{
			name:   "a sibling path with the same prefix is not a parent",
			docker: dockerConfig.Docker{Host: "unix:///run/proxy/proxy.sock"},
			binds:  []string{"/srv/prox:/run/prox"},
			want:   []string{"/run/proxy/proxy.sock:/run/proxy/proxy.sock"},
		},
		{
			name:   "redundant path elements in the host",
			docker: dockerConfig.Docker{Host: "unix:///run//proxy/./proxy.sock"},
			binds:  []string{"/srv/proxy:/run/proxy"},
			want:   []string{"/srv/proxy:/run/proxy"},
		},
		{
			name:   "named pipe",
			docker: dockerConfig.Docker{Host: "npipe:////./pipe/docker_engine"},
			binds:  []string{"//./pipe/docker_engine://./pipe/docker_engine"},
			want:   []string{"//./pipe/docker_engine://./pipe/docker_engine"},
		},
		{
			name:   "remote TCP daemon mounts nothing",
			docker: dockerConfig.Docker{Host: "tcp://docker.example.com:2375"},
			binds:  []string{"/var/run/docker.sock:/var/run/docker.sock"},
			want:   nil,
		},
		{
			name:   "SSH daemon mounts nothing",
			docker: dockerConfig.Docker{Host: "ssh://user@docker.example.com"},
			want:   nil,
		},
		{
			name:   "remote TLS daemon mounts its certificates",
			docker: dockerConfig.Docker{Host: "tcp://docker.example.com:2376", CertPath: "/certs", TLSVerify: true},
			binds:  []string{"/srv/certs:/certs", "/var/run/docker.sock:/var/run/docker.sock"},
			want:   []string{"/srv/certs:/certs"},
		},
		{
			name:   "local socket with a certificate path mounts both",
			docker: dockerConfig.Docker{Host: "unix:///var/run/docker.sock", CertPath: "/certs"},
			binds:  []string{"/srv/certs:/certs", "/var/run/docker.sock:/var/run/docker.sock"},
			want:   []string{"/var/run/docker.sock:/var/run/docker.sock", "/srv/certs:/certs"},
		},
		{
			name:   "certificates mounted through a parent directory",
			docker: dockerConfig.Docker{Host: "tcp://docker.example.com:2376", CertPath: "/config/certs", TLSVerify: true},
			binds:  []string{"/srv/watchtower:/config", "/data:/data"},
			want:   []string{"/srv/watchtower:/config"},
		},
		{
			name:   "one mount providing the socket and the certificates is mounted once",
			docker: dockerConfig.Docker{Host: "unix:///run/docker/docker.sock", CertPath: "/run/docker"},
			binds:  []string{"/srv/docker:/run/docker"},
			want:   []string{"/srv/docker:/run/docker"},
		},
		{
			name:       "socket mounted through a bind mount specification",
			docker:     dockerConfig.Docker{Host: "unix:///var/run/docker.sock"},
			mounts:     []dockerMount.Mount{{Type: dockerMount.TypeBind, Source: "/run/custom.sock", Target: "/var/run/docker.sock"}},
			want:       nil,
			wantMounts: []dockerMount.Mount{{Type: dockerMount.TypeBind, Source: "/run/custom.sock", Target: "/var/run/docker.sock"}},
		},
		{
			name:       "socket proxy shared through a named volume",
			docker:     dockerConfig.Docker{Host: "unix:///run/proxy/proxy.sock"},
			mounts:     []dockerMount.Mount{{Type: dockerMount.TypeVolume, Source: "proxyvol", Target: "/run/proxy", ReadOnly: true}},
			want:       nil,
			wantMounts: []dockerMount.Mount{{Type: dockerMount.TypeVolume, Source: "proxyvol", Target: "/run/proxy", ReadOnly: true}},
		},
		{
			name:       "a mount specification more specific than a bind string wins",
			docker:     dockerConfig.Docker{Host: "unix:///run/proxy/proxy.sock"},
			binds:      []string{"/srv:/run"},
			mounts:     []dockerMount.Mount{{Type: dockerMount.TypeBind, Source: "/srv/proxy/proxy.sock", Target: "/run/proxy/proxy.sock"}},
			want:       nil,
			wantMounts: []dockerMount.Mount{{Type: dockerMount.TypeBind, Source: "/srv/proxy/proxy.sock", Target: "/run/proxy/proxy.sock"}},
		},
		{
			name:   "anonymous volumes and tmpfs mounts provide nothing",
			docker: dockerConfig.Docker{Host: "unix:///run/proxy/proxy.sock"},
			mounts: []dockerMount.Mount{
				{Type: dockerMount.TypeVolume, Source: "", Target: "/run/proxy"},
				{Type: dockerMount.TypeTmpfs, Target: "/run"},
			},
			want:       []string{"/run/proxy/proxy.sock:/run/proxy/proxy.sock"},
			wantMounts: nil,
		},
		{
			name:       "certificates mounted through a bind mount specification",
			docker:     dockerConfig.Docker{Host: "tcp://docker.example.com:2376", CertPath: "/certs", TLSVerify: true},
			mounts:     []dockerMount.Mount{{Type: dockerMount.TypeBind, Source: "/srv/certs", Target: "/certs", ReadOnly: true}},
			want:       nil,
			wantMounts: []dockerMount.Mount{{Type: dockerMount.TypeBind, Source: "/srv/certs", Target: "/certs", ReadOnly: true}},
		},
		{
			name:   "unrelated certificate files and subdirectories are left out",
			docker: dockerConfig.Docker{Host: "tcp://docker.example.com:2376", CertPath: "/certs", TLSVerify: true},
			binds:  []string{"/srv/certs:/certs", "/etc/ssl/ca.pem:/etc/ssl/ca.pem", "/srv/extra:/certs/extra"},
			want:   []string{"/srv/certs:/certs"},
		},
		{
			name:   "a file mount inside the certificate directory is added to the directory",
			docker: dockerConfig.Docker{Host: "tcp://docker.example.com:2376", CertPath: "/certs", TLSVerify: true},
			binds:  []string{"/vault/key.pem:/certs/key.pem", "/srv/certs:/certs"},
			want:   []string{"/srv/certs:/certs", "/vault/key.pem:/certs/key.pem"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			source := modelfixture.Container(
				containerfixture.WithID("source"),
				containerfixture.WithName("watchtower"),
				containerfixture.WithBinds(tt.binds),
				containerfixture.WithMounts(tt.mounts),
			)
			binds, mounts := connectionMounts(tt.docker, source)
			assert.Equal(t, tt.want, binds)
			assert.Equal(t, tt.wantMounts, mounts)
		})
	}
}

// newTestLogger returns a logger that writes each event to the test's log, so a
// failing test shows what it logged.
//
// Parameters:
//   - t: Test that receives the log lines.
//
// Returns:
//   - *zerolog.Logger: Logger writing to t.
func newTestLogger(t *testing.T) *zerolog.Logger {
	t.Helper()

	// Frame 4 skips zerolog's write path, so each line names the log call.
	w := zerolog.TestWriter{T: t, Frame: 4}

	return new(zerolog.New(w))
}
