package update

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	dockerContainer "github.com/moby/moby/api/types/container"
	dockerNetwork "github.com/moby/moby/api/types/network"

	"github.com/nicholas-fedor/watchtower/internal/container"
	"github.com/nicholas-fedor/watchtower/internal/registry/ratelimit"
	mockUpdate "github.com/nicholas-fedor/watchtower/internal/update/mocks"
	updateParams "github.com/nicholas-fedor/watchtower/internal/update/params"
)

// TestUpdateAction_StaleContainerBesideCycle verifies that a dependency cycle
// among other containers does not prevent updating a stale container.
func TestUpdateAction_StaleContainerBesideCycle(t *testing.T) {
	t.Parallel()

	t.Run("updates the stale container and does not fail the session", func(t *testing.T) {
		t.Parallel()

		containerA := mockUpdate.CreateMockContainerWithConfig(
			"cycle-a",
			"/cycle-a",
			"fake-image-a:latest",
			true,
			false,
			time.Now(),
			&dockerContainer.Config{
				Labels: map[string]string{
					"com.centurylinklabs.watchtower.depends-on": "cycle-b,cycle-c",
				},
				ExposedPorts: dockerNetwork.PortSet{},
			},
		)
		containerB := mockUpdate.CreateMockContainerWithConfig(
			"cycle-b",
			"/cycle-b",
			"fake-image-b:latest",
			true,
			false,
			time.Now(),
			&dockerContainer.Config{
				Labels: map[string]string{
					"com.centurylinklabs.watchtower.depends-on": "cycle-a",
				},
				ExposedPorts: dockerNetwork.PortSet{},
			},
		)
		containerC := mockUpdate.CreateMockContainerWithConfig(
			"cycle-c",
			"/cycle-c",
			"fake-image-c:latest",
			true,
			false,
			time.Now().AddDate(0, 0, -1),
			&dockerContainer.Config{
				Labels:       map[string]string{},
				ExposedPorts: dockerNetwork.PortSet{},
			},
		)

		client := mockUpdate.CreateFakeClient(
			&mockUpdate.TestData{
				Containers: []*container.Container{containerA, containerB, containerC},
				Staleness:  map[string]bool{"cycle-c": true},
			},
			false,
			false,
		)

		report, _, err := update(newTestLogger(t), t.Context(), client, updateParams.Params{Cleanup: true}, ratelimit.New(), nil)

		require.NoError(t, err)
		require.Len(t, report.Updated(), 1)
		assert.Equal(t, "cycle-c", report.Updated()[0].Name())
	})
}
