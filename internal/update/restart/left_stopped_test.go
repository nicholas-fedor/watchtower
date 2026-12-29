package restart

import (
	"errors"
	"testing"
	"time"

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

// Test_replacementStarts_leftStopped verifies that the replacement of a
// container left stopped starts, unless the no-restart configuration option
// applies.
func Test_replacementStarts_leftStopped(t *testing.T) {
	t.Parallel()

	c := joined("vpn", dockerContainer.State{})
	c.SetRebinding(true)
	assert.False(t, replacementStarts(c, updateParams.Params{}))

	c.SetLeftStopped(true)
	assert.True(t, replacementStarts(c, updateParams.Params{}))
	assert.False(t, replacementStarts(c, updateParams.Params{NoRestart: true}))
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
			name:   "last started before the record",
			state:  dockerContainer.State{StartedAt: time.Now().Add(-time.Hour).Format(time.RFC3339Nano)},
			listed: true,
			want:   true,
		},
		{
			name:          "started and stopped since",
			state:         dockerContainer.State{StartedAt: time.Now().Add(time.Hour).Format(time.RFC3339Nano)},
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

			var record LeftStopped

			stopped := joined("vpn", dockerContainer.State{Running: true})
			stopped.SetLeftStopped(true)
			record.Record([]*container.Container{stopped})

			client := mockRestart.NewMockClient(t)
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

	var record LeftStopped

	stopped := joined("vpn", dockerContainer.State{Running: true})
	stopped.SetLeftStopped(true)
	record.Record([]*container.Container{stopped})

	c := modelfixture.Container(
		containerfixture.WithName("/"+stopped.ReplacedName()),
		containerfixture.WithID(string(stopped.ID())),
		containerfixture.WithNetworkMode("container:removed-id"),
		containerfixture.WithContainerState(dockerContainer.State{}),
	)

	_, err := record.Restore(t.Context(), mockRestart.NewMockClient(t), []*container.Container{c})
	require.NoError(t, err)
	assert.False(t, c.IsLeftStopped())
	assert.Len(t, record.containers, 1)
}

// TestLeftStopped_Record verifies that the record keeps a container while it
// counts as left stopped and needs another one to start. A nil record doesn't
// keep any.
func TestLeftStopped_Record(t *testing.T) {
	t.Parallel()

	app := joined("vpn", dockerContainer.State{Running: true})
	app.SetLeftStopped(true)

	web := modelfixture.Container(containerfixture.WithName("/web"), containerfixture.WithID("web-id"))
	web.SetLeftStopped(true)

	var record LeftStopped

	record.Record([]*container.Container{app, web})
	require.Len(t, record.containers, 1)
	assert.Equal(t, app.StartBindings(), record.containers[app.ID()].bindings)

	app.SetLeftStopped(false)
	record.Record([]*container.Container{app})
	assert.Empty(t, record.containers)

	var none *LeftStopped

	none.Record([]*container.Container{web})

	unlisted, err := none.Restore(t.Context(), nil, []*container.Container{web})
	require.NoError(t, err)
	assert.Empty(t, unlisted)
}
