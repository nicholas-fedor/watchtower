package update

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	cerrdefs "github.com/containerd/errdefs"
	dockerContainer "github.com/moby/moby/api/types/container"
	dockerNetwork "github.com/moby/moby/api/types/network"

	"github.com/nicholas-fedor/watchtower/internal/container"
	"github.com/nicholas-fedor/watchtower/internal/container/filters"
	"github.com/nicholas-fedor/watchtower/internal/container/labels"
	"github.com/nicholas-fedor/watchtower/internal/container/oci"
	"github.com/nicholas-fedor/watchtower/internal/registry/ratelimit"
	"github.com/nicholas-fedor/watchtower/internal/testutil/containerfixture"
	"github.com/nicholas-fedor/watchtower/internal/testutil/modelfixture"
	mockUpdate "github.com/nicholas-fedor/watchtower/internal/update/mocks"
	updateParams "github.com/nicholas-fedor/watchtower/internal/update/params"
	"github.com/nicholas-fedor/watchtower/internal/update/restart"
	"github.com/nicholas-fedor/watchtower/internal/update/state"
)

// createNetworkModeContainer builds a container that joins another container's
// network namespace, with Compose project and service labels applied.
func createNetworkModeContainer(
	id, name, project, service, networkMode string,
) *container.Container {
	hostConfig := &dockerContainer.HostConfig{
		PortBindings: dockerNetwork.PortMap{},
	}
	if networkMode != "" {
		hostConfig.NetworkMode = dockerContainer.NetworkMode(networkMode)
	}

	content := dockerContainer.InspectResponse{
		ID:    id,
		Image: "image:latest",
		Name:  name,
		State: &dockerContainer.State{Running: true},
		Created: time.Now().
			AddDate(0, 0, -1).
			Format(time.RFC3339Nano),
		HostConfig: hostConfig,
		Config: &dockerContainer.Config{
			Labels: map[string]string{
				"com.docker.compose.project": project,
				"com.docker.compose.service": service,
			},
			ExposedPorts: dockerNetwork.PortSet{},
		},
	}

	return container.NewContainer(nil, &content, mockUpdate.CreateMockImageInfo("image:latest"))
}

// createStaleContainersForTest creates two stale containers and returns them along with TestData.
// This is a helper function used by tests that need to set up containers for rolling restart scenarios.
func createStaleContainersForTest() *mockUpdate.TestData {
	container1 := mockUpdate.CreateMockContainerWithConfig(
		"container-1",
		"/container-1",
		"image-1:latest",
		true,
		false,
		time.Now().AddDate(0, 0, -1),
		&dockerContainer.Config{
			Labels:       map[string]string{},
			ExposedPorts: dockerNetwork.PortSet{},
		},
	)

	container2 := mockUpdate.CreateMockContainerWithConfig(
		"container-2",
		"/container-2",
		"image-2:latest",
		true,
		false,
		time.Now().AddDate(0, 0, -1),
		&dockerContainer.Config{
			Labels:       map[string]string{},
			ExposedPorts: dockerNetwork.PortSet{},
		},
	)

	testData := &mockUpdate.TestData{
		Containers: []*container.Container{container1, container2},
		Staleness: map[string]bool{
			"container-1": true,
			"container-2": true,
		},
	}

	return testData
}

// TestUpdateAction_Restarts verifies how an update restarts stale and linked
// containers, including Watchtower itself, how it reports them as updated,
// restarted, or fresh in notifications and metrics, and how restarts interact
// with dependency chains and cancellation.
func TestUpdateAction_Restarts(t *testing.T) {
	t.Parallel()

	t.Run("restarting stale Watchtower containers in non-rolling mode", func(t *testing.T) {
		t.Parallel()

		t.Run("should restart stale Watchtower containers even if stop is skipped", func(t *testing.T) {
			t.Parallel()

			client := mockUpdate.CreateFakeClient(
				&mockUpdate.TestData{
					Containers: []*container.Container{
						mockUpdate.CreateMockContainerWithConfig(
							"watchtower",
							"/watchtower",
							"watchtower:latest",
							true,
							false,
							time.Now(),
							&dockerContainer.Config{
								Labels: map[string]string{
									"com.centurylinklabs.watchtower": "true",
								},
							},
						),
					},
					Staleness: map[string]bool{
						"watchtower": true, // Simulate stale Watchtower
					},
				},
				false,
				false,
			)

			report, cleanupImageInfos, err := update(newTestLogger(t), t.Context(), client, updateParams.Params{
				CurrentContainerID: "watchtower",
				Cleanup:            true,
				Filter:             filters.WatchtowerContainersFilter,
			}, ratelimit.New(), nil)

			require.NoError(t, err)
			require.Len(t, report.Updated(), 1)
			assert.Empty(t, cleanupImageInfos, "No cleanup for renamed Watchtower container")
			assert.Equal(t, int32(0), client.TestData.StopContainerCount.Load(), "StopContainer should not be called for old Watchtower (handled by cleanup logic)")
			assert.Equal(t, int32(1), client.TestData.StartContainerByIDCount.Load(), "StartContainerByID should be called for Watchtower restart")
			assert.Equal(t, int32(1), client.TestData.RenameContainerCount.Load(), "RenameContainer should be called once")
			assert.Equal(t, int32(1), client.TestData.IsContainerStaleCount.Load(), "IsContainerStale should be called once for Watchtower")
		})
	})

	t.Run("handling chained dependencies with multiple dependents", func(t *testing.T) {
		t.Parallel()

		t.Run("should restart all containers depending on the same base dependency when it updates", func(t *testing.T) {
			t.Parallel()

			// Create a base container that will be updated
			baseContainer := mockUpdate.CreateMockContainerWithConfig(
				"stale-container",
				"/stale-container",
				"stale-image:latest",
				true,
				false,
				time.Now().AddDate(0, 0, -1), // Make it stale
				&dockerContainer.Config{
					Labels:       map[string]string{},
					ExposedPorts: dockerNetwork.PortSet{},
				},
			)

			// Create two containers that depend on the base
			restartContainer1 := mockUpdate.CreateMockContainerWithConfig(
				"restart-container-1",
				"/restart-container-1",
				"restart-image1:latest",
				true,
				false,
				time.Now(), // Not stale
				&dockerContainer.Config{
					Labels: map[string]string{
						"com.centurylinklabs.watchtower.depends-on": "stale-container",
					},
					ExposedPorts: dockerNetwork.PortSet{},
				},
			)

			restartContainer2 := mockUpdate.CreateMockContainerWithConfig(
				"restart-container-2",
				"/restart-container-2",
				"restart-image2:latest",
				true,
				false,
				time.Now(), // Not stale
				&dockerContainer.Config{
					Labels: map[string]string{
						"com.centurylinklabs.watchtower.depends-on": "stale-container",
					},
					ExposedPorts: dockerNetwork.PortSet{},
				},
			)

			client := mockUpdate.CreateFakeClient(
				&mockUpdate.TestData{
					Containers: []*container.Container{
						baseContainer,
						restartContainer1,
						restartContainer2,
					},
					Staleness: map[string]bool{
						"stale-container":     true,
						"restart-container-1": false,
						"restart-container-2": false,
					},
				},
				false,
				false,
			)

			report, cleanupImageInfos, err := update(newTestLogger(t), t.Context(), client, updateParams.Params{Cleanup: true}, ratelimit.New(), nil)

			require.NoError(t, err)
			require.Len(t, report.Updated(), 1)
			require.Len(t, report.Restarted(), 2)
			require.Len(t, cleanupImageInfos, 1)
			assert.Equal(t, "stale-container", cleanupImageInfos[0].ContainerName)

			// Verify categorization
			updated := report.Updated()
			restarted := report.Restarted()

			assert.Equal(t, "stale-container", updated[0].Name())
			assert.Equal(t, "restart-container-1", restarted[0].Name())
			assert.Equal(t, "restart-container-2", restarted[1].Name())
		})
	})

	t.Run("testing container categorization logic for restarted containers", func(t *testing.T) {
		t.Parallel()

		t.Run("should correctly categorize containers as updated, restarted, or fresh", func(t *testing.T) {
			t.Parallel()

			// Create containers with different states
			updatedContainer := mockUpdate.CreateMockContainerWithConfig(
				"updated-container",
				"/updated-container",
				"updated-image:latest",
				true,
				false,
				time.Now().AddDate(0, 0, -1), // stale
				&dockerContainer.Config{
					Labels:       map[string]string{},
					ExposedPorts: dockerNetwork.PortSet{},
				},
			)

			restartedContainer := mockUpdate.CreateMockContainerWithConfig(
				"restarted-container",
				"/restarted-container",
				"restart-image:latest",
				true,
				false,
				time.Now(), // fresh
				&dockerContainer.Config{
					Labels: map[string]string{
						"com.centurylinklabs.watchtower.depends-on": "updated-container",
					},
					ExposedPorts: dockerNetwork.PortSet{},
				},
			)

			freshContainer := mockUpdate.CreateMockContainerWithConfig(
				"fresh-container",
				"/fresh-container",
				"fresh-image:latest",
				true,
				false,
				time.Now(), // fresh
				&dockerContainer.Config{
					Labels:       map[string]string{},
					ExposedPorts: dockerNetwork.PortSet{},
				},
			)

			client := mockUpdate.CreateFakeClient(
				&mockUpdate.TestData{
					Containers: []*container.Container{
						updatedContainer,
						restartedContainer,
						freshContainer,
					},
					Staleness: map[string]bool{
						"updated-container":   true,
						"restarted-container": false,
						"fresh-container":     false,
					},
				},
				false,
				false,
			)

			report, _, err := update(newTestLogger(t), t.Context(), client, updateParams.Params{Cleanup: true}, ratelimit.New(), nil)

			require.NoError(t, err)
			require.Len(t, report.Updated(), 1)
			require.Len(t, report.Restarted(), 1)
			require.Len(t, report.Fresh(), 1)

			// Verify categorization
			updated := report.Updated()
			restarted := report.Restarted()
			fresh := report.Fresh()

			assert.Equal(t, "updated-container", updated[0].Name())
			assert.Equal(t, "restarted-container", restarted[0].Name())
			assert.Equal(t, "fresh-container", fresh[0].Name())
		})
	})

	t.Run("testing notification message generation for restarted vs updated containers", func(t *testing.T) {
		t.Parallel()

		t.Run("should generate different notification messages for updated and restarted containers", func(t *testing.T) {
			t.Parallel()

			// This test would require mocking the notification system
			// For now, we'll test the report generation which feeds into notifications
			updatedContainer := mockUpdate.CreateMockContainerWithConfig(
				"updated-container",
				"/updated-container",
				"updated-image:latest",
				true,
				false,
				time.Now().AddDate(0, 0, -1),
				&dockerContainer.Config{
					Labels:       map[string]string{},
					ExposedPorts: dockerNetwork.PortSet{},
				},
			)

			restartedContainer := mockUpdate.CreateMockContainerWithConfig(
				"restarted-container",
				"/restarted-container",
				"restart-image:latest",
				true,
				false,
				time.Now(),
				&dockerContainer.Config{
					Labels: map[string]string{
						"com.centurylinklabs.watchtower.depends-on": "updated-container",
					},
					ExposedPorts: dockerNetwork.PortSet{},
				},
			)

			client := mockUpdate.CreateFakeClient(
				&mockUpdate.TestData{
					Containers: []*container.Container{updatedContainer, restartedContainer},
					Staleness: map[string]bool{
						"updated-container":   true,
						"restarted-container": false,
					},
				},
				false,
				false,
			)

			report, _, err := update(newTestLogger(t), t.Context(), client, updateParams.Params{Cleanup: true}, ratelimit.New(), nil)

			require.NoError(t, err)
			require.Len(t, report.Updated(), 1)
			require.Len(t, report.Restarted(), 1)

			// Verify that the report correctly distinguishes between updated and restarted
			assert.Equal(t, "updated-container", report.Updated()[0].Name())
			assert.Equal(t, "restarted-container", report.Restarted()[0].Name())
		})
	})

	t.Run("testing metrics collection for restarted containers", func(t *testing.T) {
		t.Parallel()

		t.Run("should include restarted containers in metrics", func(t *testing.T) {
			t.Parallel()

			updatedContainer := mockUpdate.CreateMockContainerWithConfig(
				"updated-container",
				"/updated-container",
				"updated-image:latest",
				true,
				false,
				time.Now().AddDate(0, 0, -1),
				&dockerContainer.Config{
					Labels:       map[string]string{},
					ExposedPorts: dockerNetwork.PortSet{},
				},
			)

			restartedContainer := mockUpdate.CreateMockContainerWithConfig(
				"restarted-container",
				"/restarted-container",
				"restart-image:latest",
				true,
				false,
				time.Now(),
				&dockerContainer.Config{
					Labels: map[string]string{
						"com.centurylinklabs.watchtower.depends-on": "updated-container",
					},
					ExposedPorts: dockerNetwork.PortSet{},
				},
			)

			client := mockUpdate.CreateFakeClient(
				&mockUpdate.TestData{
					Containers: []*container.Container{updatedContainer, restartedContainer},
					Staleness: map[string]bool{
						"updated-container":   true,
						"restarted-container": false,
					},
				},
				false,
				false,
			)

			report, _, err := update(newTestLogger(t), t.Context(), client, updateParams.Params{Cleanup: true}, ratelimit.New(), nil)

			require.NoError(t, err)

			metric := newScanMetric(report)

			assert.Equal(t, 1, metric.Updated)
			assert.Equal(t, 1, metric.Restarted)
			assert.Equal(t, 2, metric.Scanned)
		})
	})

	t.Run("testing edge cases with restarted containers", func(t *testing.T) {
		t.Parallel()

		t.Run("should handle containers that become stale after dependency restart", func(t *testing.T) {
			t.Parallel()

			// Create a scenario where a dependent becomes stale independently
			dependency := mockUpdate.CreateMockContainerWithConfig(
				"dependency",
				"/dependency",
				"dep-image:latest",
				true,
				false,
				time.Now().AddDate(0, 0, -1), // stale
				&dockerContainer.Config{
					Labels:       map[string]string{},
					ExposedPorts: dockerNetwork.PortSet{},
				},
			)

			dependent := mockUpdate.CreateMockContainerWithConfig(
				"dependent",
				"/dependent",
				"dep-image:latest",
				true,
				false,
				time.Now().AddDate(0, 0, -1), // also stale
				&dockerContainer.Config{
					Labels: map[string]string{
						"com.centurylinklabs.watchtower.depends-on": "dependency",
					},
					ExposedPorts: dockerNetwork.PortSet{},
				},
			)

			client := mockUpdate.CreateFakeClient(
				&mockUpdate.TestData{
					Containers: []*container.Container{dependency, dependent},
					Staleness: map[string]bool{
						"dependency": true,
						"dependent":  true,
					},
				},
				false,
				false,
			)

			report, _, err := update(newTestLogger(t), t.Context(), client, updateParams.Params{Cleanup: true}, ratelimit.New(), nil)

			require.NoError(t, err)
			// Both should be updated since both are stale
			require.Len(t, report.Updated(), 2)
			assert.Empty(t, report.Restarted())
		})

		t.Run("should handle mixed dependency chains with multiple restart levels", func(t *testing.T) {
			t.Parallel()

			// A -> B -> C where A and C are stale, B is fresh
			containerC := mockUpdate.CreateMockContainerWithConfig(
				"container-c",
				"/container-c",
				"image-c:latest",
				true,
				false,
				time.Now().AddDate(0, 0, -1), // stale
				&dockerContainer.Config{
					Labels:       map[string]string{},
					ExposedPorts: dockerNetwork.PortSet{},
				},
			)

			containerB := mockUpdate.CreateMockContainerWithConfig(
				"container-b",
				"/container-b",
				"image-b:latest",
				true,
				false,
				time.Now(), // fresh
				&dockerContainer.Config{
					Labels: map[string]string{
						"com.centurylinklabs.watchtower.depends-on": "container-c",
					},
					ExposedPorts: dockerNetwork.PortSet{},
				},
			)

			containerA := mockUpdate.CreateMockContainerWithConfig(
				"container-a",
				"/container-a",
				"image-a:latest",
				true,
				false,
				time.Now().AddDate(0, 0, -1), // stale
				&dockerContainer.Config{
					Labels: map[string]string{
						"com.centurylinklabs.watchtower.depends-on": "container-b",
					},
					ExposedPorts: dockerNetwork.PortSet{},
				},
			)

			client := mockUpdate.CreateFakeClient(
				&mockUpdate.TestData{
					Containers: []*container.Container{containerC, containerB, containerA},
					Staleness: map[string]bool{
						"container-c": true,
						"container-b": false,
						"container-a": true,
					},
				},
				false,
				false,
			)

			report, _, err := update(newTestLogger(t), t.Context(), client, updateParams.Params{Cleanup: true}, ratelimit.New(), nil)

			require.NoError(t, err)
			require.Len(t, report.Updated(), 2)   // A and C
			require.Len(t, report.Restarted(), 1) // B
		})

		t.Run("should drop a linked restart when nothing is stale", func(t *testing.T) {
			t.Parallel()

			// Restart marks are derived from containers that are still stale.
			// A mark with no stale anchor does not stop the container.
			standalone := mockUpdate.CreateMockContainerWithConfig(
				"standalone-container",
				"/standalone-container",
				"standalone-image:latest",
				true,
				false,
				time.Now(),
				&dockerContainer.Config{
					Labels:       map[string]string{},
					ExposedPorts: dockerNetwork.PortSet{},
				},
			)

			standalone.SetLinkedToRestarting(true)

			client := mockUpdate.CreateFakeClient(
				&mockUpdate.TestData{
					Containers: []*container.Container{standalone},
					Staleness: map[string]bool{
						"standalone-container": false,
					},
				},
				false,
				false,
			)

			report, _, err := update(newTestLogger(t), t.Context(), client, updateParams.Params{Cleanup: true}, ratelimit.New(), nil)

			require.NoError(t, err)
			assert.Empty(t, report.Updated())
			assert.Empty(t, report.Restarted())
			assert.False(t, standalone.IsLinkedToRestarting())
		})
	})

	t.Run("testing restarted container functionality", func(t *testing.T) {
		t.Parallel()

		t.Run("testing updateImplicitRestart function", func(t *testing.T) {
			t.Parallel()

			t.Run("should handle error handling in dependency resolution for restarted containers", func(t *testing.T) {
				t.Parallel()

				// Create containers with invalid dependency references
				containerA := mockUpdate.CreateMockContainerWithConfig(
					"container-a",
					"/container-a",
					"image-a:latest",
					true,
					false,
					time.Now().AddDate(0, 0, -1),
					&dockerContainer.Config{
						Labels: map[string]string{
							"com.centurylinklabs.watchtower.depends-on": "nonexistent",
						},
						ExposedPorts: dockerNetwork.PortSet{},
					},
				)

				containerB := mockUpdate.CreateMockContainerWithConfig(
					"container-b",
					"/container-b",
					"image-b:latest",
					true,
					false,
					time.Now(),
					&dockerContainer.Config{
						Labels:       map[string]string{},
						ExposedPorts: dockerNetwork.PortSet{},
					},
				)

				containers := []*container.Container{containerA, containerB}

				// Mark container B as stale (should trigger restart)
				containerB.SetStale(true)

				// Run updateImplicitRestart - should not panic or error on invalid dependencies
				updateImplicitRestart(newTestLogger(t), containers, containers, true)

				// Container A should not be marked for restart due to invalid dependency
				assert.False(t, containerA.ToRestart())
				assert.True(t, containerB.ToRestart())
			})

			t.Run("should handle state transitions during complex restart chains", func(t *testing.T) {
				t.Parallel()

				// Create a complex chain: A -> B -> C -> D
				containerD := mockUpdate.CreateMockContainerWithConfig(
					"container-d",
					"/container-d",
					"image-d:latest",
					true,
					false,
					time.Now().AddDate(0, 0, -1),
					&dockerContainer.Config{
						Labels:       map[string]string{},
						ExposedPorts: dockerNetwork.PortSet{},
					},
				)

				containerC := mockUpdate.CreateMockContainerWithConfig(
					"container-c",
					"/container-c",
					"image-c:latest",
					true,
					false,
					time.Now(),
					&dockerContainer.Config{
						Labels: map[string]string{
							"com.centurylinklabs.watchtower.depends-on": "container-d",
						},
						ExposedPorts: dockerNetwork.PortSet{},
					},
				)

				containerB := mockUpdate.CreateMockContainerWithConfig(
					"container-b",
					"/container-b",
					"image-b:latest",
					true,
					false,
					time.Now(),
					&dockerContainer.Config{
						Labels: map[string]string{
							"com.centurylinklabs.watchtower.depends-on": "container-c",
						},
						ExposedPorts: dockerNetwork.PortSet{},
					},
				)

				containerA := mockUpdate.CreateMockContainerWithConfig(
					"container-a",
					"/container-a",
					"image-a:latest",
					true,
					false,
					time.Now(),
					&dockerContainer.Config{
						Labels: map[string]string{
							"com.centurylinklabs.watchtower.depends-on": "container-b",
						},
						ExposedPorts: dockerNetwork.PortSet{},
					},
				)

				containers := []*container.Container{containerD, containerC, containerB, containerA}

				// Initially, only D should be marked for restart
				containerD.SetStale(true)
				assert.True(t, containerD.ToRestart())
				assert.False(t, containerC.ToRestart())
				assert.False(t, containerB.ToRestart())
				assert.False(t, containerA.ToRestart())

				// Run updateImplicitRestart to propagate restart through the chain
				updateImplicitRestart(newTestLogger(t), containers, containers, true)

				// Verify state transitions: all containers should now be marked for restart
				assert.True(t, containerD.ToRestart())
				assert.True(t, containerC.ToRestart())
				assert.True(t, containerB.ToRestart())
				assert.True(t, containerA.ToRestart())
			})

			t.Run("should handle priority ordering in restart sequences", func(t *testing.T) {
				t.Parallel()

				// Create containers with multiple dependencies
				base := mockUpdate.CreateMockContainerWithConfig(
					"base",
					"/base",
					"base:latest",
					true,
					false,
					time.Now().AddDate(0, 0, -1),
					&dockerContainer.Config{
						Labels:       map[string]string{},
						ExposedPorts: dockerNetwork.PortSet{},
					},
				)

				dep1 := mockUpdate.CreateMockContainerWithConfig(
					"dep1",
					"/dep1",
					"dep1:latest",
					true,
					false,
					time.Now(),
					&dockerContainer.Config{
						Labels: map[string]string{
							"com.centurylinklabs.watchtower.depends-on": "base",
						},
						ExposedPorts: dockerNetwork.PortSet{},
					},
				)

				dep2 := mockUpdate.CreateMockContainerWithConfig(
					"dep2",
					"/dep2",
					"dep2:latest",
					true,
					false,
					time.Now(),
					&dockerContainer.Config{
						Labels: map[string]string{
							"com.centurylinklabs.watchtower.depends-on": "base",
						},
						ExposedPorts: dockerNetwork.PortSet{},
					},
				)

				dep3 := mockUpdate.CreateMockContainerWithConfig(
					"dep3",
					"/dep3",
					"dep3:latest",
					true,
					false,
					time.Now(),
					&dockerContainer.Config{
						Labels: map[string]string{
							"com.centurylinklabs.watchtower.depends-on": "dep1,dep2",
						},
						ExposedPorts: dockerNetwork.PortSet{},
					},
				)

				containers := []*container.Container{base, dep1, dep2, dep3}

				// Mark base as stale
				base.SetStale(true)

				// Run updateImplicitRestart
				updateImplicitRestart(newTestLogger(t), containers, containers, true)

				// Verify all dependents are marked for restart
				assert.True(t, base.ToRestart())
				assert.True(t, dep1.ToRestart())
				assert.True(t, dep2.ToRestart())
				assert.True(t, dep3.ToRestart())
			})

			t.Run("marks a container sharing a network namespace across Compose projects", func(t *testing.T) {
				t.Parallel()

				// gluetun and qbittorrent are separate Compose projects, which is
				// the usual layout when one VPN container is shared between
				// several stacks.
				gluetun := createNetworkModeContainer(
					"gluetun-id", "/gluetun", "gluetun", "app", "",
				)
				qbittorrent := createNetworkModeContainer(
					"qbittorrent-id", "/qbittorrent", "qbittorrent", "app",
					"container:gluetun",
				)

				containers := []*container.Container{gluetun, qbittorrent}
				gluetun.SetStale(true)

				updateImplicitRestart(newTestLogger(t), containers, containers, true)

				assert.True(t, gluetun.ToRestart())
				assert.True(t, qbittorrent.ToRestart())
			})

			t.Run("marks a dependent whose network mode still references the provider ID", func(t *testing.T) {
				t.Parallel()

				// Moby inspect stores container:<id> until Watchtower rewrites
				// it to a name. Matching must accept the ID form as well.
				const providerID = "25e75393800b5c450a6841212a3b92ed28fa35414a586dec9f2c8a520d4910c2"

				gluetun := createNetworkModeContainer(
					providerID, "/gluetun", "gluetun", "app", "",
				)
				qbittorrent := createNetworkModeContainer(
					"qbittorrent-id", "/qbittorrent", "qbittorrent", "app",
					"container:"+providerID,
				)

				containers := []*container.Container{gluetun, qbittorrent}
				gluetun.SetStale(true)

				updateImplicitRestart(newTestLogger(t), containers, containers, true)

				assert.True(t, gluetun.ToRestart())
				assert.True(t, qbittorrent.ToRestart())
			})

			t.Run("does not treat a project-prefixed peer name as the network provider", func(t *testing.T) {
				t.Parallel()

				gluetun := createNetworkModeContainer(
					"gluetun-id", "/gluetun", "gluetun", "app", "",
				)
				decoy := createNetworkModeContainer(
					"decoy-id", "/qbittorrent-gluetun", "other", "svc", "",
				)
				qbittorrent := createNetworkModeContainer(
					"qbittorrent-id", "/qbittorrent", "qbittorrent", "app",
					"container:gluetun",
				)

				containers := []*container.Container{gluetun, decoy, qbittorrent}
				decoy.SetStale(true)

				updateImplicitRestart(newTestLogger(t), containers, containers, true)

				assert.True(t, decoy.ToRestart())
				assert.False(t, gluetun.ToRestart())
				assert.False(t, qbittorrent.ToRestart())
			})

			t.Run("should handle restarted containers with circular dependencies", func(t *testing.T) {
				t.Parallel()

				// Create circular dependency: A -> B -> A
				containerA := mockUpdate.CreateMockContainerWithConfig(
					"container-a",
					"/container-a",
					"image-a:latest",
					true,
					false,
					time.Now().AddDate(0, 0, -1),
					&dockerContainer.Config{
						Labels: map[string]string{
							"com.centurylinklabs.watchtower.depends-on": "container-b",
						},
						ExposedPorts: dockerNetwork.PortSet{},
					},
				)

				containerB := mockUpdate.CreateMockContainerWithConfig(
					"container-b",
					"/container-b",
					"image-b:latest",
					true,
					false,
					time.Now(),
					&dockerContainer.Config{
						Labels: map[string]string{
							"com.centurylinklabs.watchtower.depends-on": "container-a",
						},
						ExposedPorts: dockerNetwork.PortSet{},
					},
				)

				containers := []*container.Container{containerA, containerB}

				// Mark container A as stale
				containerA.SetStale(true)

				// Run updateImplicitRestart - should handle circular dependency gracefully
				updateImplicitRestart(newTestLogger(t), containers, containers, true)

				// Both should be marked for restart despite circular dependency
				assert.True(t, containerA.ToRestart())
				assert.True(t, containerB.ToRestart())
			})

			t.Run("should handle restarted containers with mixed update types", func(t *testing.T) {
				t.Parallel()

				// Create containers with different update scenarios
				staleNoDeps := mockUpdate.CreateMockContainerWithConfig(
					"stale-no-deps",
					"/stale-no-deps",
					"stale:latest",
					true,
					false,
					time.Now().AddDate(0, 0, -1),
					&dockerContainer.Config{
						Labels:       map[string]string{},
						ExposedPorts: dockerNetwork.PortSet{},
					},
				)

				freshWithDeps := mockUpdate.CreateMockContainerWithConfig(
					"fresh-with-deps",
					"/fresh-with-deps",
					"fresh:latest",
					true,
					false,
					time.Now(),
					&dockerContainer.Config{
						Labels: map[string]string{
							"com.centurylinklabs.watchtower.depends-on": "stale-no-deps",
						},
						ExposedPorts: dockerNetwork.PortSet{},
					},
				)

				staleWithDeps := mockUpdate.CreateMockContainerWithConfig(
					"stale-with-deps",
					"/stale-with-deps",
					"stale-deps:latest",
					true,
					false,
					time.Now().AddDate(0, 0, -1),
					&dockerContainer.Config{
						Labels: map[string]string{
							"com.centurylinklabs.watchtower.depends-on": "stale-no-deps",
						},
						ExposedPorts: dockerNetwork.PortSet{},
					},
				)

				containers := []*container.Container{staleNoDeps, freshWithDeps, staleWithDeps}

				// Mark stale containers
				staleNoDeps.SetStale(true)
				staleWithDeps.SetStale(true)

				// Run updateImplicitRestart
				updateImplicitRestart(newTestLogger(t), containers, containers, true)

				// Verify correct restart marking
				assert.True(t, staleNoDeps.ToRestart())
				assert.True(t, freshWithDeps.ToRestart())
				// Should be restarted due to dependency
				assert.True(t, staleWithDeps.ToRestart())
			})

			t.Run("should propagate restart through deep dependency chains", func(t *testing.T) {
				t.Parallel()

				// Create a deep dependency chain: A -> B -> C -> D -> E -> F
				containerF := mockUpdate.CreateMockContainerWithConfig(
					"container-f",
					"/container-f",
					"image-f:latest",
					true,
					false,
					time.Now().AddDate(0, 0, -1),
					&dockerContainer.Config{
						Labels:       map[string]string{},
						ExposedPorts: dockerNetwork.PortSet{},
					},
				)

				containerE := mockUpdate.CreateMockContainerWithConfig(
					"container-e",
					"/container-e",
					"image-e:latest",
					true,
					false,
					time.Now(),
					&dockerContainer.Config{
						Labels: map[string]string{
							"com.centurylinklabs.watchtower.depends-on": "container-f",
						},
						ExposedPorts: dockerNetwork.PortSet{},
					},
				)

				containerD := mockUpdate.CreateMockContainerWithConfig(
					"container-d",
					"/container-d",
					"image-d:latest",
					true,
					false,
					time.Now(),
					&dockerContainer.Config{
						Labels: map[string]string{
							"com.centurylinklabs.watchtower.depends-on": "container-e",
						},
						ExposedPorts: dockerNetwork.PortSet{},
					},
				)

				containerC := mockUpdate.CreateMockContainerWithConfig(
					"container-c",
					"/container-c",
					"image-c:latest",
					true,
					false,
					time.Now(),
					&dockerContainer.Config{
						Labels: map[string]string{
							"com.centurylinklabs.watchtower.depends-on": "container-d",
						},
						ExposedPorts: dockerNetwork.PortSet{},
					},
				)

				containerB := mockUpdate.CreateMockContainerWithConfig(
					"container-b",
					"/container-b",
					"image-b:latest",
					true,
					false,
					time.Now(),
					&dockerContainer.Config{
						Labels: map[string]string{
							"com.centurylinklabs.watchtower.depends-on": "container-c",
						},
						ExposedPorts: dockerNetwork.PortSet{},
					},
				)

				containerA := mockUpdate.CreateMockContainerWithConfig(
					"container-a",
					"/container-a",
					"image-a:latest",
					true,
					false,
					time.Now(),
					&dockerContainer.Config{
						Labels: map[string]string{
							"com.centurylinklabs.watchtower.depends-on": "container-b",
						},
						ExposedPorts: dockerNetwork.PortSet{},
					},
				)

				containers := []*container.Container{
					containerF,
					containerE,
					containerD,
					containerC,
					containerB,
					containerA,
				}

				// Initially, only F should be marked for restart
				containerF.SetStale(true)
				assert.True(t, containerF.ToRestart())
				assert.False(t, containerE.ToRestart())
				assert.False(t, containerD.ToRestart())
				assert.False(t, containerC.ToRestart())
				assert.False(t, containerB.ToRestart())
				assert.False(t, containerA.ToRestart())

				// Run updateImplicitRestart to propagate restart through the deep chain
				updateImplicitRestart(newTestLogger(t), containers, containers, true)

				// Verify state transitions: all containers should now be marked for restart
				assert.True(t, containerF.ToRestart())
				assert.True(t, containerE.ToRestart())
				assert.True(t, containerD.ToRestart())
				assert.True(t, containerC.ToRestart())
				assert.True(t, containerB.ToRestart())
				assert.True(t, containerA.ToRestart())
			})

			t.Run("should handle container names different from service names in depends-on", func(t *testing.T) {
				t.Parallel()

				// Create containers with names that include project/service suffixes (like Docker Compose)
				// and depends-on labels that reference the service names
				dbContainer := mockUpdate.CreateMockContainerWithConfig(
					"project1-db-1",
					"/project1-db-1",
					"mariadb:latest",
					true,
					false,
					time.Now().AddDate(0, 0, -1),
					&dockerContainer.Config{
						Labels:       map[string]string{},
						ExposedPorts: dockerNetwork.PortSet{},
					},
				)

				appContainer := mockUpdate.CreateMockContainerWithConfig(
					"project1-app-1",
					"/project1-app-1",
					"php:fpm",
					true,
					false,
					time.Now(),
					&dockerContainer.Config{
						Labels: map[string]string{
							"com.centurylinklabs.watchtower.depends-on": "db",
						},
						ExposedPorts: dockerNetwork.PortSet{},
					},
				)

				webContainer := mockUpdate.CreateMockContainerWithConfig(
					"project1-web-1",
					"/project1-web-1",
					"nginx:alpine",
					true,
					false,
					time.Now(),
					&dockerContainer.Config{
						Labels: map[string]string{
							"com.centurylinklabs.watchtower.depends-on": "app",
						},
						ExposedPorts: dockerNetwork.PortSet{},
					},
				)

				containers := []*container.Container{dbContainer, appContainer, webContainer}

				// Initially, only db should be marked for restart
				dbContainer.SetStale(true)
				assert.True(t, dbContainer.ToRestart())
				assert.False(t, appContainer.ToRestart())
				assert.False(t, webContainer.ToRestart())

				// Run updateImplicitRestart - should match "project1-db-1" to "db" and propagate
				updateImplicitRestart(newTestLogger(t), containers, containers, true)

				// Verify that restart propagates through service name matching
				assert.True(t, dbContainer.ToRestart())
				assert.True(t, appContainer.ToRestart())
				// depends on "db", matches "project1-db-1"
				assert.True(t, webContainer.ToRestart())
				// depends on "app", matches "project1-app-1"
			})
		})

		t.Run("testing rolling restart functionality", func(t *testing.T) {
			t.Parallel()

			t.Run("should handle integration with filtering and restarted containers in rolling mode", func(t *testing.T) {
				t.Parallel()

				// Create containers with dependency for rolling restart
				staleContainer := mockUpdate.CreateMockContainerWithConfig(
					"stale-container",
					"/stale-container",
					"stale:latest",
					true,
					false,
					time.Now().AddDate(0, 0, -1),
					&dockerContainer.Config{
						Labels:       map[string]string{},
						ExposedPorts: dockerNetwork.PortSet{},
					},
				)

				restartContainer := mockUpdate.CreateMockContainerWithConfig(
					"restart-container",
					"/restart-container",
					"restart:latest",
					true,
					false,
					time.Now(),
					&dockerContainer.Config{
						Labels: map[string]string{
							"com.centurylinklabs.watchtower.depends-on": "stale-container",
						},
						ExposedPorts: dockerNetwork.PortSet{},
					},
				)

				client := mockUpdate.CreateFakeClient(
					&mockUpdate.TestData{
						Containers: []*container.Container{staleContainer, restartContainer},
						Staleness: map[string]bool{
							"stale-container":   true,
							"restart-container": false,
						},
					},
					false,
					false,
				)

				// Run Update with rolling restart
				report, cleanupImageInfos, err := update(newTestLogger(t), t.Context(), client, updateParams.Params{
					Cleanup:        true,
					RollingRestart: true,
				}, ratelimit.New(), nil)

				// Verify successful execution
				require.NoError(t, err)
				require.Len(t, report.Updated(), 1)
				require.Len(t, report.Restarted(), 1)
				require.Len(t, cleanupImageInfos, 1)
				assert.Equal(t, int32(2), client.TestData.WaitForContainerHealthyCount.Load())
			})

			t.Run("should handle performance testing for large restart chains in rolling mode", func(t *testing.T) {
				t.Parallel()

				// Create a large chain of containers for performance testing
				numContainers := 10 // Reduced for test performance
				containers := make([]*container.Container, numContainers)

				for i := range numContainers {
					name := fmt.Sprintf("perf-container-%d", i)
					image := fmt.Sprintf("perf-image-%d:latest", i)
					labels := make(map[string]string)

					// Create dependency chain: each depends on the previous
					if i > 0 {
						labels["com.centurylinklabs.watchtower.depends-on"] = fmt.Sprintf(
							"perf-container-%d",
							i-1,
						)
					}

					containers[i] = mockUpdate.CreateMockContainerWithConfig(
						name,
						"/"+name,
						image,
						true,
						false,
						time.Now().AddDate(0, 0, -1), // Make all stale
						&dockerContainer.Config{
							Labels:       labels,
							ExposedPorts: dockerNetwork.PortSet{},
						},
					)
				}

				client := mockUpdate.CreateFakeClient(
					&mockUpdate.TestData{
						Containers: containers,
					},
					false,
					false,
				)

				// Mark all as stale
				if client.TestData.Staleness == nil {
					client.TestData.Staleness = make(map[string]bool)
				}

				for i := range containers {
					name := fmt.Sprintf("perf-container-%d", i)
					client.TestData.Staleness[name] = true
				}

				report, _, err := update(newTestLogger(t), t.Context(), client, updateParams.Params{
					Cleanup:        true,
					RollingRestart: true,
				}, ratelimit.New(), nil)

				require.NoError(t, err)
				require.Len(t, report.Updated(), numContainers)
				assert.Equal(t, int32(numContainers), client.TestData.WaitForContainerHealthyCount.Load())
			})
		})

		t.Run("testing context cancellation in rolling restart", func(t *testing.T) {
			t.Parallel()

			t.Run("should return early with context cancellation error when context is canceled before processing", func(t *testing.T) {
				t.Parallel()

				// Create multiple containers that would need rolling restart
				testData := createStaleContainersForTest()

				client := mockUpdate.CreateFakeClient(
					testData,
					false,
					false,
				)

				// Create a canceled context - this will trigger the early context cancellation check in Update
				ctx, cancel := context.WithCancel(t.Context())
				cancel() // Cancel immediately

				// Run Update with rolling restart and canceled context
				_, _, err := update(newTestLogger(t), ctx, client, updateParams.Params{
					Cleanup:        true,
					RollingRestart: true,
				}, ratelimit.New(), nil)

				// The error wraps the context cancellation.
				require.ErrorIs(t, err, context.Canceled)
				// Verify error message contains "canceled" (early check in Update uses "update canceled")
				assert.Contains(t, err.Error(), "canceled")
			})

			t.Run("should handle context cancellation with timeout during rolling restart", func(t *testing.T) {
				t.Parallel()

				// Create multiple containers - all stale so they all go through rolling restart
				testData := createStaleContainersForTest()

				client := mockUpdate.CreateFakeClient(
					testData,
					false,
					false,
				)

				// Use a context with an already-expired deadline to deterministically trigger context cancellation.
				// This is more reliable than a short timeout which may expire before Update runs.
				ctx, cancel := context.WithDeadline(t.Context(), time.Now().Add(-1*time.Hour))
				defer cancel()

				// Run Update with rolling restart - should timeout quickly
				_, _, err := update(newTestLogger(t), ctx, client, updateParams.Params{
					Cleanup:        true,
					RollingRestart: true,
				}, ratelimit.New(), nil)

				// Verify that an error is returned
				require.Error(t, err)
				// Verify that the error wraps context cancellation or deadline exceeded
				assert.True(t, errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded))
				// Verify error message contains "canceled" or similar
				assert.True(t, strings.Contains(err.Error(), "canceled") || strings.Contains(err.Error(), "deadline"),
					"error: %v", err)
			})
		})

		t.Run("testing restart ordering functionality", func(t *testing.T) {
			t.Parallel()

			t.Run("should handle priority ordering in restart sequences", func(t *testing.T) {
				t.Parallel()

				// Create containers with specific dependency order: A -> B -> C
				containerC := mockUpdate.CreateMockContainerWithConfig(
					"priority-c",
					"/priority-c",
					"priority-c:latest",
					true,
					false,
					time.Now().AddDate(0, 0, -1),
					&dockerContainer.Config{
						Labels:       map[string]string{},
						ExposedPorts: dockerNetwork.PortSet{},
					},
				)

				containerB := mockUpdate.CreateMockContainerWithConfig(
					"priority-b",
					"/priority-b",
					"priority-b:latest",
					true,
					false,
					time.Now(),
					&dockerContainer.Config{
						Labels: map[string]string{
							"com.centurylinklabs.watchtower.depends-on": "priority-c",
						},
						ExposedPorts: dockerNetwork.PortSet{},
					},
				)

				containerA := mockUpdate.CreateMockContainerWithConfig(
					"priority-a",
					"/priority-a",
					"priority-a:latest",
					true,
					false,
					time.Now(),
					&dockerContainer.Config{
						Labels: map[string]string{
							"com.centurylinklabs.watchtower.depends-on": "priority-b",
						},
						ExposedPorts: dockerNetwork.PortSet{},
					},
				)

				client := mockUpdate.CreateFakeClient(
					&mockUpdate.TestData{
						Containers: []*container.Container{containerA, containerB, containerC},
						Staleness: map[string]bool{
							"priority-c": true,
							"priority-b": false,
							"priority-a": false,
						},
						StopOrder:   []string{},
						CreateOrder: []string{},
					},
					false,
					false,
				)

				// Run Update to test restart ordering
				report, _, err := update(newTestLogger(t), t.Context(), client, updateParams.Params{
					Cleanup: true,
				}, ratelimit.New(), nil)

				// Verify successful execution and correct categorization
				require.NoError(t, err)
				require.Len(t, report.Updated(), 1)
				require.Len(t, report.Restarted(), 2)

				// Dependents stop first while the replacements of dependencies start first.
				assert.Equal(t, []string{"priority-a", "priority-b", "priority-c"}, client.TestData.StopOrder)
				assert.Equal(t, []string{"priority-c", "priority-b", "priority-a"}, client.TestData.StartOrder)
			})

			t.Run("should handle mixed update types in restart sequences", func(t *testing.T) {
				t.Parallel()

				// Create mix of stale (updated) and fresh (restarted) containers
				staleContainer := mockUpdate.CreateMockContainerWithConfig(
					"mixed-stale",
					"/mixed-stale",
					"mixed-stale:latest",
					true,
					false,
					time.Now().AddDate(0, 0, -1),
					&dockerContainer.Config{
						Labels:       map[string]string{},
						ExposedPorts: dockerNetwork.PortSet{},
					},
				)

				restartContainer1 := mockUpdate.CreateMockContainerWithConfig(
					"mixed-restart-1",
					"/mixed-restart-1",
					"mixed-restart1:latest",
					true,
					false,
					time.Now(),
					&dockerContainer.Config{
						Labels: map[string]string{
							"com.centurylinklabs.watchtower.depends-on": "mixed-stale",
						},
						ExposedPorts: dockerNetwork.PortSet{},
					},
				)

				restartContainer2 := mockUpdate.CreateMockContainerWithConfig(
					"mixed-restart-2",
					"/mixed-restart-2",
					"mixed-restart2:latest",
					true,
					false,
					time.Now(),
					&dockerContainer.Config{
						Labels: map[string]string{
							"com.centurylinklabs.watchtower.depends-on": "mixed-stale",
						},
						ExposedPorts: dockerNetwork.PortSet{},
					},
				)

				client := mockUpdate.CreateFakeClient(
					&mockUpdate.TestData{
						Containers: []*container.Container{
							staleContainer,
							restartContainer1,
							restartContainer2,
						},
						Staleness: map[string]bool{
							"mixed-stale":     true,
							"mixed-restart-1": false,
							"mixed-restart-2": false,
						},
					},
					false,
					false,
				)

				// Run Update
				report, cleanupImageInfos, err := update(newTestLogger(t), t.Context(), client, updateParams.Params{
					Cleanup: true,
				}, ratelimit.New(), nil)

				// Verify successful execution
				require.NoError(t, err)
				require.Len(t, report.Updated(), 1)
				require.Len(t, report.Restarted(), 2)

				// Verify stale container was updated (added to cleanup)
				require.Len(t, cleanupImageInfos, 1)
				assert.Equal(t, "mixed-stale", cleanupImageInfos[0].ContainerName)
			})
		})
	})
}

// TestUpdate_restartsContainerLeftStopped verifies that a container which lost
// its network to a failed update starts again in a later session.
//
// The replacement of `vpn` exits at once, so neither the replacement of `app`
// nor `app` itself can start in its network. The next session finds `vpn` still
// stopped and leaves `app` alone. The session after it finds `vpn`
// running under another ID and doesn't list the stopped `app`. It creates the
// replacement of `app` against `vpn` by name and starts it. The last session
// has nothing left to do.
func TestUpdate_restartsContainerLeftStopped(t *testing.T) {
	t.Parallel()

	const (
		oldApp = container.ContainerID("app-id")
		newVPN = container.ContainerID("vpn-new-id")
		badApp = container.ContainerID("app-bad-id")
		newApp = container.ContainerID("app-new-id")
	)

	// app returns the container as Docker shows it with the network mode and
	// state passed in.
	app := func(id container.ContainerID, network string, running bool) *container.Container {
		return modelfixture.Container(
			containerfixture.WithName("/app"),
			containerfixture.WithID(string(id)),
			containerfixture.WithNetworkMode("container:"+network),
			containerfixture.WithContainerState(dockerContainer.State{Running: running}),
		)
	}

	startErr := errors.New("cannot join network namespace of a non running container")
	record := &restart.LeftStopped{}
	params := updateParams.Params{Filter: func(c filters.FilterableContainer) bool { return c.Name() == "vpn" }}

	// session runs one update that lists the containers passed in.
	session := func(client *mockUpdate.MockClient, stale bool, listed ...*container.Container) *state.Report {
		client.EXPECT().ListContainers(mock.Anything, mock.Anything).RunAndReturn(listContainers(listed...))
		client.EXPECT().IsContainerStale(mock.Anything, mock.Anything, mock.Anything, mock.Anything).
			Return(stale, "", "", nil).Once()

		report, _, err := update(newTestLogger(t), t.Context(), client, params, ratelimit.New(), record)
		require.NoError(t, err)

		return report
	}

	client := newMockClient(t)
	client.EXPECT().GetImageAnnotations(mock.Anything, mock.Anything).Return(oci.Annotations{}).Maybe()
	client.EXPECT().StopContainer(mock.Anything, mock.Anything, mock.Anything).Return(nil)
	client.EXPECT().RenameContainer(mock.Anything, mock.Anything, mock.Anything).Return(nil)
	client.EXPECT().StopAndRemoveContainer(mock.Anything, mock.Anything, mock.Anything).Return(nil).Maybe()
	client.EXPECT().RemoveContainer(mock.Anything, mock.Anything).Return(nil).Maybe()
	client.EXPECT().RemoveStoppedContainer(mock.Anything, mock.Anything).Return(nil).Maybe()
	client.EXPECT().GetContainer(mock.Anything, badApp).Return(app(badApp, "vpn", false), nil).Maybe()
	client.EXPECT().CreateContainer(mock.Anything, mock.MatchedBy(func(c *container.Container) bool {
		return c.Name() == "vpn"
	}), mock.Anything).Return(newVPN, nil).Once()
	client.EXPECT().CreateContainer(mock.Anything, mock.MatchedBy(func(c *container.Container) bool {
		return c.ID() == oldApp
	}), mock.Anything).Return(badApp, nil)
	client.EXPECT().StartContainerByID(mock.Anything, newVPN).Return(nil).Once()
	client.EXPECT().StartContainerByID(mock.Anything, badApp).Return(startErr)
	client.EXPECT().StartContainerByID(mock.Anything, oldApp).Return(startErr)
	client.EXPECT().GetContainer(mock.Anything, oldApp).Return(app(oldApp, "vpn-id", false), nil).Once()

	running := containerfixture.WithContainerState(dockerContainer.State{Running: true})
	vpn := modelfixture.Container(containerfixture.WithName("/vpn"), containerfixture.WithID("vpn-id"), running)

	report := session(client, true, vpn, app(oldApp, "vpn", true))
	require.Len(t, report.Failed(), 1)

	client = newMockClient(t)
	client.EXPECT().ListContainers(mock.Anything, mock.Anything).RunAndReturn(listContainers())
	client.EXPECT().GetContainer(mock.Anything, oldApp).Return(app(oldApp, "vpn-id", false), nil).Once()
	client.EXPECT().GetContainer(mock.Anything, container.ContainerID("vpn")).Return(nil, cerrdefs.ErrNotFound).Once()

	_, _, err := update(newTestLogger(t), t.Context(), client, params, ratelimit.New(), record)
	require.NoError(t, err)

	client = newMockClient(t)
	client.EXPECT().GetContainer(mock.Anything, oldApp).Return(app(oldApp, "vpn-id", false), nil).Once()
	client.EXPECT().StopContainer(mock.Anything, mock.Anything, mock.Anything).Return(nil).Once()
	client.EXPECT().RenameContainer(mock.Anything, mock.Anything, mock.Anything).Return(nil)
	client.EXPECT().RemoveContainer(mock.Anything, mock.Anything).Return(nil).Once()
	client.EXPECT().CreateContainer(mock.Anything, mock.MatchedBy(func(c *container.Container) bool {
		return c.ID() == oldApp && c.NetworkContainer() == "vpn"
	}), mock.Anything).Return(newApp, nil).Once()
	client.EXPECT().StartContainerByID(mock.Anything, newApp).Return(nil).Once()

	vpn = modelfixture.Container(containerfixture.WithName("/vpn"), containerfixture.WithID(string(newVPN)), running)

	report = session(client, false, vpn)
	assert.Empty(t, report.Failed())

	session(newMockClient(t), false, vpn, app(newApp, "vpn", true))
}

// TestUpdate_ordersContainerLeftStopped verifies the restart order when a
// container left stopped and the container whose network it joins both have an
// update. The listing shows `torrent` with the ID of a removed `gluetun`
// container. Without the network that `torrent` joined before, the scan would
// place it first.
func TestUpdate_ordersContainerLeftStopped(t *testing.T) {
	t.Parallel()

	var started []container.ContainerID

	client := newMockClient(t)
	client.EXPECT().ListContainers(mock.Anything, mock.Anything).
		RunAndReturn(listContainers(joiningContainer("torrent", "container:removed-id", false), joiningContainer("gluetun", "bridge", true)))
	client.EXPECT().IsContainerStale(mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(true, "", "", nil)
	client.EXPECT().GetImageAnnotations(mock.Anything, mock.Anything).Return(oci.Annotations{}).Maybe()
	client.EXPECT().StopContainer(mock.Anything, mock.Anything, mock.Anything).Return(nil)
	client.EXPECT().RenameContainer(mock.Anything, mock.Anything, mock.Anything).Return(nil)
	client.EXPECT().RemoveContainer(mock.Anything, mock.Anything).Return(nil)
	client.EXPECT().CreateContainer(mock.Anything, mock.Anything, mock.Anything).
		RunAndReturn(func(_ context.Context, c *container.Container, _ string) (container.ContainerID, error) {
			return "new-" + c.ID(), nil
		})
	client.EXPECT().StartContainerByID(mock.Anything, mock.Anything).
		RunAndReturn(func(_ context.Context, containerID container.ContainerID) error {
			started = append(started, containerID)

			return nil
		})

	_, _, err := update(newTestLogger(t), t.Context(), client, updateParams.Params{}, ratelimit.New(), torrentLeftStopped(t))
	require.NoError(t, err)
	assert.Equal(t, []container.ContainerID{"new-gluetun-id", "new-torrent-id"}, started)
}

// TestUpdate_leavesContainerLeftStopped verifies that a session neither checks
// nor recreates a container left stopped while the container whose network it
// joins is down. It doesn't list dependents then either.
func TestUpdate_leavesContainerLeftStopped(t *testing.T) {
	t.Parallel()

	client := newMockClient(t)
	client.EXPECT().ListContainers(mock.Anything, mock.Anything).
		RunAndReturn(listContainers(joiningContainer("torrent", "container:removed-id", false), joiningContainer("gluetun", "bridge", false)))
	client.EXPECT().IsContainerStale(mock.Anything, mock.MatchedBy(func(c *container.Container) bool {
		return c.Name() == "gluetun"
	}), mock.Anything, mock.Anything).Return(false, "", "", nil).Once()

	report, _, err := update(newTestLogger(t), t.Context(), client, updateParams.Params{}, ratelimit.New(), torrentLeftStopped(t))
	require.NoError(t, err)
	assert.Empty(t, report.Failed())
	client.AssertNotCalled(t, "ListDependents", mock.Anything, mock.Anything)
}

// TestUpdate_reportsSkippedContainerLeftStopped verifies that the report gives
// a dependency on itself as the reason for skipping a container left stopped,
// although the container whose network it joins is down.
func TestUpdate_reportsSkippedContainerLeftStopped(t *testing.T) {
	t.Parallel()

	torrent := modelfixture.Container(
		containerfixture.WithName("/torrent"),
		containerfixture.WithID("torrent-id"),
		containerfixture.WithNetworkMode("container:removed-id"),
		containerfixture.WithLabels(map[string]string{labels.DependsOn: "torrent"}),
		containerfixture.WithContainerState(dockerContainer.State{}),
	)

	client := newMockClient(t)
	client.EXPECT().ListContainers(mock.Anything, mock.Anything).
		RunAndReturn(listContainers(torrent, joiningContainer("gluetun", "bridge", false)))
	client.EXPECT().IsContainerStale(mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(false, "", "", nil).Once()

	report, _, err := update(newTestLogger(t), t.Context(), client, updateParams.Params{}, ratelimit.New(), torrentLeftStopped(t))
	require.NoError(t, err)
	require.Len(t, report.Skipped(), 1)
	assert.Contains(t, report.Skipped()[0].Error(), errSelfDependency.Error())
}

// joiningContainer returns a container as Docker lists it.
//
// Parameters:
//   - name: The container's name, which also starts its ID.
//   - network: The network mode.
//   - running: Whether the container runs.
//
// Returns:
//   - *container.Container: The container.
func joiningContainer(name, network string, running bool) *container.Container {
	return modelfixture.Container(
		containerfixture.WithName("/"+name),
		containerfixture.WithID(name+"-id"),
		containerfixture.WithNetworkMode(network),
		containerfixture.WithContainerState(dockerContainer.State{Running: running}),
	)
}

// torrentLeftStopped returns the record of a session that left `torrent`
// stopped, which joined the network of `gluetun`.
//
// Parameters:
//   - t: The test.
//
// Returns:
//   - *restart.LeftStopped: The record.
func torrentLeftStopped(t *testing.T) *restart.LeftStopped {
	t.Helper()

	torrent := joiningContainer("torrent", "container:gluetun", true)
	torrent.SetLeftStopped(true)

	client := newMockClient(t)
	client.EXPECT().GetContainer(mock.Anything, torrent.ID()).
		Return(joiningContainer("torrent", "container:removed-id", false), nil).Once()

	record := &restart.LeftStopped{}
	record.Record(t.Context(), client, updateParams.Params{}, []*container.Container{torrent}, nil, nil)

	return record
}
