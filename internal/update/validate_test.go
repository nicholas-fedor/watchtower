package update

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	composeLabels "github.com/nicholas-fedor/watchtower/internal/compose/labels"
	"github.com/nicholas-fedor/watchtower/internal/container"
	"github.com/nicholas-fedor/watchtower/internal/container/filters"
	containerLabels "github.com/nicholas-fedor/watchtower/internal/container/labels"
	"github.com/nicholas-fedor/watchtower/internal/testutil/containerfixture"
	"github.com/nicholas-fedor/watchtower/internal/testutil/modelfixture"
	mockUpdate "github.com/nicholas-fedor/watchtower/internal/update/mocks"
)

// TestValidateRollingRestartDependencies verifies which dependencies block
// rolling restarts and that the validation returns a failed listing's error.
func TestValidateRollingRestartDependencies(t *testing.T) {
	t.Parallel()

	t.Run("should return the client's error as it is", func(t *testing.T) {
		t.Parallel()

		mockClient := mockUpdate.NewMockContainerLister(t)
		clientErr := errors.New("failed to list containers: daemon unavailable")
		mockClient.EXPECT().ListContainers(mock.Anything, mock.Anything).Return(nil, clientErr)

		err := ValidateRollingRestartDependencies(newTestLogger(t), t.Context(), mockClient, filters.NoFilter, true)

		require.Same(t, clientErr, err)
	})

	// The Compose services `vpn` and `app`, where `app` joins the network of
	// `vpn`. Compose adds `vpn` to the depends_on of `app` for its network
	// mode.
	composeVPN := dependencyContainer("proj-vpn-1", map[string]string{
		composeLabels.ComposeProjectLabel: "proj",
		composeLabels.ComposeServiceLabel: "vpn",
	})
	composeApp := dependencyContainer("proj-app-1", map[string]string{
		composeLabels.ComposeProjectLabel:   "proj",
		composeLabels.ComposeServiceLabel:   "app",
		composeLabels.ComposeDependsOnLabel: "vpn:service_started:false",
	}, containerfixture.WithNetworkMode("container:proj-vpn-1"))

	// The Compose services `db` and `web`, where `web` has a legacy link to
	// `db`. Compose adds `db` to the depends_on of `web` for its link.
	composeDB := dependencyContainer("proj-db-1", map[string]string{
		composeLabels.ComposeProjectLabel: "proj",
		composeLabels.ComposeServiceLabel: "db",
	})
	composeWeb := dependencyContainer("proj-web-1", map[string]string{
		composeLabels.ComposeProjectLabel:   "proj",
		composeLabels.ComposeServiceLabel:   "web",
		composeLabels.ComposeDependsOnLabel: "db:service_started:false",
	}, containerfixture.WithLinks([]string{"/proj-db-1:/proj-web-1/db"}))

	// A container whose network mode names the container it joins by its
	// full ID, as Docker stores it.
	idVPN := dependencyContainer("vpn", nil)
	idApp := dependencyContainer("app", map[string]string{containerLabels.DependsOn: "vpn"},
		containerfixture.WithNetworkMode("container:"+string(idVPN.ID())))

	tests := []struct {
		name       string
		containers []*container.Container
		// filter selects the monitored containers, or nil for all.
		filter              filters.Filter
		useComposeDependsOn bool
		// wantErr holds the expected error text after the sentinel. An empty
		// value means the validation passes.
		wantErr string
	}{
		{name: "no containers"},
		{
			name:       "no links",
			containers: []*container.Container{dependencyContainer("app", nil), dependencyContainer("cache", nil)},
		},
		{
			name: "depends-on label",
			containers: []*container.Container{
				dependencyContainer("db", nil),
				dependencyContainer("redis", nil),
				dependencyContainer("web", map[string]string{containerLabels.DependsOn: "db,redis"}),
			},
			useComposeDependsOn: true,
			wantErr:             `"web" depends on [db redis]`,
		},
		{
			name: "depends-on label without Compose depends_on",
			containers: []*container.Container{
				dependencyContainer("db", nil),
				dependencyContainer("web", map[string]string{containerLabels.DependsOn: "db"}),
			},
			wantErr: `"web" depends on [db]`,
		},
		{
			name: "Compose depends_on",
			containers: []*container.Container{
				dependencyContainer("db", nil),
				dependencyContainer("web", map[string]string{composeLabels.ComposeDependsOnLabel: "db:service_started:false"}),
			},
			useComposeDependsOn: true,
			wantErr:             `"web" depends on [db]`,
		},
		{
			name: "Compose depends_on not read",
			containers: []*container.Container{
				dependencyContainer("db", nil),
				dependencyContainer("web", map[string]string{composeLabels.ComposeDependsOnLabel: "db:service_started:false"}),
			},
		},
		{
			name:                "depends-on label that names no container",
			containers:          []*container.Container{dependencyContainer("web", map[string]string{containerLabels.DependsOn: "db"})},
			useComposeDependsOn: true,
		},
		{
			name: "depends-on label that names a container the filter leaves out",
			containers: []*container.Container{
				dependencyContainer("db", nil),
				dependencyContainer("web", map[string]string{containerLabels.DependsOn: "db"}),
			},
			filter:              func(c filters.FilterableContainer) bool { return c.Name() == "web" },
			useComposeDependsOn: true,
		},
		{
			name: "volumes-from",
			containers: []*container.Container{
				dependencyContainer("data", nil),
				dependencyContainer("app", nil, containerfixture.WithVolumesFrom([]string{"data"})),
			},
			wantErr: `"app" depends on [data]`,
		},
		{
			name: "network mode",
			containers: []*container.Container{
				dependencyContainer("vpn", nil),
				dependencyContainer("app", nil, containerfixture.WithNetworkMode("container:vpn")),
			},
			useComposeDependsOn: true,
		},
		{
			name:                "Compose network mode",
			containers:          []*container.Container{composeVPN, composeApp},
			useComposeDependsOn: true,
		},
		{
			name:                "network mode naming the container by its ID",
			containers:          []*container.Container{idVPN, idApp},
			useComposeDependsOn: true,
		},
		{
			name: "legacy link",
			containers: []*container.Container{
				dependencyContainer("db", nil),
				dependencyContainer("app", nil, containerfixture.WithLinks([]string{"/db:/app/db"})),
			},
			useComposeDependsOn: true,
		},
		{
			name:                "Compose legacy link",
			containers:          []*container.Container{composeDB, composeWeb},
			useComposeDependsOn: true,
		},
		{
			name: "network mode and another dependency",
			containers: []*container.Container{
				dependencyContainer("vpn", nil),
				dependencyContainer("db", nil),
				dependencyContainer("app", map[string]string{containerLabels.DependsOn: "db"},
					containerfixture.WithNetworkMode("container:vpn")),
			},
			useComposeDependsOn: true,
			wantErr:             `"app" depends on [db]`,
		},
		{
			// The session reports the graph's failure and updates nothing.
			name: "graph that can't be built",
			containers: []*container.Container{
				dependencyContainer("db", nil),
				dependencyContainer("db", nil),
				dependencyContainer("web", map[string]string{containerLabels.DependsOn: "db"}),
			},
		},
		{
			name: "network mode of a container the filter leaves out",
			containers: []*container.Container{
				dependencyContainer("vpn", nil),
				dependencyContainer("app", nil, containerfixture.WithNetworkMode("container:vpn")),
			},
			filter: func(c filters.FilterableContainer) bool { return c.Name() == "app" },
		},
		{
			name: "legacy link to a container the filter leaves out",
			containers: []*container.Container{
				dependencyContainer("db", nil),
				dependencyContainer("app", nil, containerfixture.WithLinks([]string{"/db:/app/db"})),
			},
			filter: func(c filters.FilterableContainer) bool { return c.Name() == "app" },
		},
		{
			name: "volumes-from source the filter leaves out",
			containers: []*container.Container{
				dependencyContainer("data", nil),
				dependencyContainer("app", nil, containerfixture.WithVolumesFrom([]string{"data"})),
			},
			filter:  func(c filters.FilterableContainer) bool { return c.Name() == "app" },
			wantErr: `"app" depends on [data]`,
		},
		{
			name: "dependency of a container the filter leaves out",
			containers: []*container.Container{
				dependencyContainer("data", nil),
				dependencyContainer("other", nil, containerfixture.WithVolumesFrom([]string{"data"})),
			},
			filter: func(c filters.FilterableContainer) bool { return c.Name() == "data" },
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			// The listing applies the filters it receives, as the client does,
			// so a validation that passes its filter to the listing misses
			// the unmonitored targets that still count.
			mockClient := mockUpdate.NewMockContainerLister(t)
			mockClient.EXPECT().ListContainers(mock.Anything, mock.Anything).RunAndReturn(
				func(_ context.Context, filter ...filters.Filter) ([]*container.Container, error) {
					listed := make([]*container.Container, 0, len(tt.containers))

					for _, c := range tt.containers {
						if !slices.ContainsFunc(filter, func(f filters.Filter) bool { return f != nil && !f(c) }) {
							listed = append(listed, c)
						}
					}

					return listed, nil
				},
			)

			err := ValidateRollingRestartDependencies(newTestLogger(t), t.Context(), mockClient, tt.filter, tt.useComposeDependsOn)

			if tt.wantErr == "" {
				require.NoError(t, err)

				return
			}

			require.ErrorIs(t, err, errRollingRestartDependency)
			assert.Contains(t, err.Error(), tt.wantErr)
		})
	}
}

// dependencyContainer builds a container with a random ID from a name and
// labels.
//
// Parameters:
//   - name: Container name.
//   - labels: Container labels, or nil for none.
//   - updates: Further changes to the inspect data.
//
// Returns:
//   - *container.Container: The container.
func dependencyContainer(name string, labels map[string]string, updates ...containerfixture.Update) *container.Container {
	return modelfixture.Container(append([]containerfixture.Update{
		containerfixture.WithID(containerfixture.RandomID()),
		containerfixture.WithName(name),
		containerfixture.WithLabels(labels),
	}, updates...)...)
}
