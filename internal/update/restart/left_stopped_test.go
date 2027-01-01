package restart

import (
	"cmp"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	cerrdefs "github.com/containerd/errdefs"
	dockerContainer "github.com/moby/moby/api/types/container"

	"github.com/nicholas-fedor/watchtower/internal/container"
	"github.com/nicholas-fedor/watchtower/internal/testutil/containerfixture"
	"github.com/nicholas-fedor/watchtower/internal/testutil/modelfixture"
	updateParams "github.com/nicholas-fedor/watchtower/internal/update/params"
	mockRestart "github.com/nicholas-fedor/watchtower/internal/update/restart/mocks"
)

// startedAt is the daemon's start time of the container that the tests record,
// far from the time of the test run.
const startedAt = "2026-01-01T00:00:00Z"

// joined returns a container that joins the network of another one.
//
// Parameters:
//   - network: Name or ID of the container whose network it joins.
//   - state: State of the container.
//
// Returns:
//   - *container.Container: The container, named app.
func joined(network string, state dockerContainer.State) *container.Container {
	return modelfixture.Container(
		containerfixture.WithName("/app"),
		containerfixture.WithID("app-id"),
		containerfixture.WithNetworkMode("container:"+network),
		containerfixture.WithContainerState(state),
	)
}

// recordLeftStopped returns the record of a session that left the container
// named app stopped, which joined the network of vpn. The listing still has an
// older start time than the inspection.
//
// Parameters:
//   - t: The test.
//   - client: Client that the record inspects the container with.
//
// Returns:
//   - *LeftStopped: The record.
func recordLeftStopped(t *testing.T, client *mockRestart.MockClient) *LeftStopped {
	t.Helper()

	c := joined("vpn", dockerContainer.State{Running: true, StartedAt: "2025-12-31T00:00:00Z"})
	c.SetLeftStopped(true)

	client.EXPECT().GetContainer(mock.Anything, c.ID()).
		Return(joined("removed-id", dockerContainer.State{StartedAt: startedAt}), nil).Once()

	record := &LeftStopped{}
	record.Record(t.Context(), client, updateParams.Params{}, []*container.Container{c}, nil, nil)

	return record
}

// Test_startAgain_leftStopped verifies that a failed start marks a container as
// left stopped and a successful one doesn't.
func Test_startAgain_leftStopped(t *testing.T) {
	t.Parallel()

	for _, startErr := range []error{nil, errors.New("start failed")} {
		client := mockRestart.NewMockClient(t)
		c := joined("vpn", dockerContainer.State{Running: true})

		client.EXPECT().StartContainerByID(mock.Anything, c.ID()).Return(startErr).Once()

		require.ErrorIs(t, startAgain(t.Context(), c, client, updateParams.Params{}), startErr)
		assert.Equal(t, startErr != nil, c.IsLeftStopped())
	}
}

// TestLeftStopped_Restore verifies whether a later session gets a container
// back that an earlier one left stopped. Its network mode then refers to the
// container that it joined before.
func TestLeftStopped_Restore(t *testing.T) {
	t.Parallel()

	inspectErr := errors.New("inspect failed")

	tests := []struct {
		name string
		// state is the container's state in the later session.
		state dockerContainer.State
		// listed makes the later session list the container.
		listed bool
		// inspectErr fails the inspection of an unlisted container.
		inspectErr error
		// wantErr is the error Restore returns.
		wantErr error
		// want reports whether Restore marks the container as left stopped.
		want bool
		// wantForgotten reports whether the record drops the container.
		wantForgotten bool
	}{
		{name: "stopped and not listed", want: true},
		{name: "stopped and listed", listed: true, want: true},
		{name: "runs again", state: dockerContainer.State{Running: true}, listed: true, wantForgotten: true},
		{name: "restarts", state: dockerContainer.State{Restarting: true}, listed: true, wantForgotten: true},
		{
			name:          "started and stopped since",
			state:         dockerContainer.State{StartedAt: "2026-01-01T00:00:01Z"},
			listed:        true,
			wantForgotten: true,
		},
		{name: "being removed", state: dockerContainer.State{Status: dockerContainer.StateRemoving}, wantForgotten: true},
		{name: "gone", inspectErr: cerrdefs.ErrNotFound, wantForgotten: true},
		{name: "failed inspection", inspectErr: inspectErr, wantErr: inspectErr},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			tt.state.StartedAt = cmp.Or(tt.state.StartedAt, startedAt)

			client := mockRestart.NewMockClient(t)
			record := recordLeftStopped(t, client)
			web := modelfixture.Container(containerfixture.WithName("/web"), containerfixture.WithID("web-id"))
			c := joined("removed-id", tt.state)
			listed := []*container.Container{web}

			if tt.listed {
				listed = append(listed, c)
			} else {
				client.EXPECT().GetContainer(mock.Anything, c.ID()).Return(c, tt.inspectErr).Once()
			}

			got, err := record.Restore(t.Context(), client, listed)
			require.ErrorIs(t, err, tt.wantErr)

			assert.Equal(t, tt.want, c.IsLeftStopped())
			assert.Equal(t, tt.wantForgotten, len(record.containers) == 0)

			if tt.want && !tt.listed {
				assert.Equal(t, []*container.Container{c}, got)
			} else {
				assert.Empty(t, got)
			}

			if tt.want {
				assert.Equal(t, "vpn", c.NetworkContainer())
			}
		})
	}
}

// TestLeftStopped_Restore_temporaryName verifies that a container isn't marked
// while it still has its temporary name, since its replacement would take that
// name. The record keeps the container.
func TestLeftStopped_Restore_temporaryName(t *testing.T) {
	t.Parallel()

	client := mockRestart.NewMockClient(t)
	record := recordLeftStopped(t, client)

	c := modelfixture.Container(
		containerfixture.WithName("/"+joined("vpn", dockerContainer.State{}).ReplacedName()),
		containerfixture.WithID("app-id"),
		containerfixture.WithNetworkMode("container:removed-id"),
		containerfixture.WithContainerState(dockerContainer.State{StartedAt: startedAt}),
	)

	_, err := record.Restore(t.Context(), client, []*container.Container{c})
	require.NoError(t, err)
	assert.False(t, c.IsLeftStopped())
	assert.Len(t, record.containers, 1)
}

// TestLeftStopped_Record verifies that the record keeps a container while it
// counts as left stopped and needs another one to start. It drops one that
// someone started by then. A nil record doesn't keep any.
func TestLeftStopped_Record(t *testing.T) {
	t.Parallel()

	app := joined("vpn", dockerContainer.State{Running: true})
	app.SetLeftStopped(true)

	web := modelfixture.Container(containerfixture.WithName("/web"), containerfixture.WithID("web-id"))
	web.SetLeftStopped(true)

	client := mockRestart.NewMockClient(t)
	client.EXPECT().GetContainer(mock.Anything, app.ID()).Return(joined("removed-id", dockerContainer.State{}), nil).Once()

	var record LeftStopped

	record.Record(t.Context(), client, updateParams.Params{}, []*container.Container{app, web}, nil, nil)
	require.Len(t, record.containers, 1)
	assert.Equal(t, app.StartBindings(), record.containers[app.ID()].bindings)

	client.EXPECT().GetContainer(mock.Anything, app.ID()).Return(joined("vpn", dockerContainer.State{Running: true}), nil).Once()
	record.Record(t.Context(), client, updateParams.Params{}, []*container.Container{app}, nil, nil)
	assert.Empty(t, record.containers)

	client.EXPECT().GetContainer(mock.Anything, app.ID()).Return(nil, errors.New("inspect failed")).Once()
	record.Record(t.Context(), client, updateParams.Params{}, []*container.Container{app}, nil, nil)
	assert.Len(t, record.containers, 1)

	app.SetLeftStopped(false)
	record.Record(t.Context(), client, updateParams.Params{}, []*container.Container{app}, nil, nil)
	assert.Empty(t, record.containers)

	var none *LeftStopped

	none.Record(t.Context(), nil, updateParams.Params{}, []*container.Container{web}, nil, nil)

	unlisted, err := none.Restore(t.Context(), nil, []*container.Container{web})
	require.NoError(t, err)
	assert.Empty(t, unlisted)
}

// TestLeftStopped_keptRunning verifies that the record keeps the names that a
// running container needs after Compose replaced its network container and the
// session left it in place. A later session then finds the replacement by name.
// That also works after a failed attempt to replace the container. The record
// never marks the container as left stopped. It forgets the container once
// someone stops, restarts, or replaces it.
func TestLeftStopped_keptRunning(t *testing.T) {
	t.Parallel()

	running := dockerContainer.State{Running: true, StartedAt: startedAt}
	restarted := dockerContainer.State{Running: true, StartedAt: "2026-01-01T00:00:01Z"}

	tests := []struct {
		name string
		// restarting puts the container through the restart phase.
		restarting bool
		// unrelated leaves the network container out of those that Compose
		// replaced.
		unrelated bool
		// state is the container's state in the later session.
		state dockerContainer.State
		// unlisted leaves the container out of the later listing, as a paused
		// one is.
		unlisted bool
		// inspectErr fails the inspection of an unlisted container.
		inspectErr error
		// want is the network container in the later session.
		want string
		// wantKept reports whether the record still has the container.
		wantKept bool
	}{
		{name: "still runs", state: running, want: "vpn", wantKept: true},
		{name: "still runs but isn't listed", state: running, unlisted: true, want: "vpn", wantKept: true},
		{name: "stopped since", state: dockerContainer.State{StartedAt: startedAt}, want: "removed-id"},
		{name: "restarted since", state: restarted, want: "removed-id"},
		{name: "gone", state: running, unlisted: true, inspectErr: cerrdefs.ErrNotFound, want: "removed-id"},
		{name: "its replacement failed", restarting: true, state: running, want: "vpn", wantKept: true},
		{name: "replaced", restarting: true, state: running, unlisted: true, inspectErr: cerrdefs.ErrNotFound, want: "removed-id"},
		{name: "needs no replaced container", unrelated: true, state: running, want: "removed-id"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			vpn := modelfixture.Container(containerfixture.WithName("/vpn"), containerfixture.WithID("vpn-id"))
			web := modelfixture.Container(containerfixture.WithName("/web"), containerfixture.WithID("web-id"))
			app := joined("vpn", running)

			applied := []*container.Container{vpn}
			if tt.unrelated {
				applied = []*container.Container{web}
			}

			var restarts []*container.Container
			if tt.restarting {
				restarts = []*container.Container{app}
			}

			var record LeftStopped

			// The mock fails the test on an inspection that it doesn't expect.
			client := mockRestart.NewMockClient(t)
			record.Record(t.Context(), client, updateParams.Params{}, restarts, applied, []*container.Container{vpn, web, app})

			later := joined("removed-id", tt.state)
			listed := []*container.Container{web}

			if tt.unlisted {
				client.EXPECT().GetContainer(mock.Anything, later.ID()).Return(later, tt.inspectErr).Once()
			} else {
				listed = append(listed, later)
			}

			unlisted, err := record.Restore(t.Context(), client, listed)
			require.NoError(t, err)

			if tt.unlisted && tt.wantKept {
				assert.Equal(t, []*container.Container{later}, unlisted)
			} else {
				assert.Empty(t, unlisted)
			}

			assert.Equal(t, tt.want, later.NetworkContainer())
			assert.False(t, later.IsLeftStopped())
			assert.Equal(t, tt.wantKept, len(record.containers) == 1)
		})
	}
}
