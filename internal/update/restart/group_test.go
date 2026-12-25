package restart

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	cerrdefs "github.com/containerd/errdefs"
	dockerContainer "github.com/moby/moby/api/types/container"

	"github.com/nicholas-fedor/watchtower/internal/container"
	"github.com/nicholas-fedor/watchtower/internal/container/labels"
	"github.com/nicholas-fedor/watchtower/internal/observability/logging"
	"github.com/nicholas-fedor/watchtower/internal/testutil/containerfixture"
	"github.com/nicholas-fedor/watchtower/internal/testutil/logcapture"
	"github.com/nicholas-fedor/watchtower/internal/testutil/modelfixture"
	"github.com/nicholas-fedor/watchtower/internal/update/cleanup"
	updateParams "github.com/nicholas-fedor/watchtower/internal/update/params"
	mockRestart "github.com/nicholas-fedor/watchtower/internal/update/restart/mocks"
	"github.com/nicholas-fedor/watchtower/internal/update/state"
)

// liveContext matches a context that is not canceled, as a stop that must run
// to its end receives.
var liveContext = mock.MatchedBy(func(ctx context.Context) bool {
	return ctx.Err() == nil
})

// boundedLiveContext matches a context that is not canceled and has a
// deadline, as a step of a repair receives.
var boundedLiveContext = mock.MatchedBy(func(ctx context.Context) bool {
	_, bounded := ctx.Deadline()

	return ctx.Err() == nil && bounded
})

// newNetworkGroup returns a stale, running vpn container, a running torrent
// container rebound to vpn's network namespace, and a stopped chain container
// rebound to torrent's, in restart order.
func newNetworkGroup() []*container.Container {
	vpn := modelfixture.Container(
		containerfixture.WithName("/vpn"),
		containerfixture.WithID("vpn-id"),
		containerfixture.WithContainerState(dockerContainer.State{Running: true}),
	)
	vpn.SetStale(true)

	chain := rebound("chain", "torrent", containerfixture.WithContainerState(dockerContainer.State{Running: false}))

	return []*container.Container{vpn, newRebindingContainer(true), chain}
}

// TestNetworkGroups verifies that a rebound container joins the group of the
// container whose network namespace it joins, directly or through another
// member, even when other containers come between them. One whose network
// container is not in the list, such as a provider Compose recreated, starts
// a group of its own, as does a rebound Watchtower container.
func TestNetworkGroups(t *testing.T) {
	t.Parallel()

	vpn := modelfixture.Container(containerfixture.WithName("/vpn"), containerfixture.WithID("vpn-id"))
	app := modelfixture.Container(containerfixture.WithName("/app"), containerfixture.WithID("app-id"))
	torrent := rebound("torrent", "vpn")
	chain := rebound("chain", "torrent")
	applied := rebound("applied", "compose-db")

	groups := networkGroups([]*container.Container{vpn, torrent, chain, applied, app})

	assert.Equal(t, [][]*container.Container{{vpn, torrent, chain}, {applied}, {app}}, groups)

	// A rebound container placed after other containers it waits for keeps
	// the group of the container whose namespace it joins, which takes in
	// the containers between them.
	db := modelfixture.Container(containerfixture.WithName("/db"), containerfixture.WithID("db-id"))
	proxy := rebound("proxy", "vpn")

	groups = networkGroups([]*container.Container{app, vpn, torrent, db, applied, proxy, chain})

	assert.Equal(t, [][]*container.Container{{app}, {vpn, torrent, db, applied, proxy, chain}}, groups)

	// The group never stops a rebound Watchtower container with the container
	// it joins, because the self-update replaces it after the others.
	watchtower := rebound("watchtower", "vpn", containerfixture.WithLabels(map[string]string{labels.Watchtower: "true"}))

	groups = networkGroups([]*container.Container{vpn, torrent, watchtower})

	assert.Equal(t, [][]*container.Container{{vpn, torrent}, {watchtower}}, groups)
}

// TestRollingSpans verifies the spans a rolling restart replaces together. A
// later group with a container that joins the network of one in the span or
// has a legacy link to it extends the span through itself, taking in the
// groups between them, without splitting a group. A Watchtower container never
// extends a span, since it restarts last.
func TestRollingSpans(t *testing.T) {
	t.Parallel()

	vpn := modelfixture.Container(containerfixture.WithName("/vpn"), containerfixture.WithID("vpn-id"))
	db := modelfixture.Container(containerfixture.WithName("/db"), containerfixture.WithID("db-id"))
	observer := rebound("observer", "db")
	app := modelfixture.Container(containerfixture.WithName("/app"), containerfixture.WithID("app-id"),
		containerfixture.WithNetworkMode("container:vpn"))
	other := modelfixture.Container(containerfixture.WithName("/other"), containerfixture.WithID("other-id"))
	reader := modelfixture.Container(containerfixture.WithName("/reader"), containerfixture.WithID("reader-id"),
		containerfixture.WithLinks([]string{"/vpn:/reader/vpn"}))
	watchtower := modelfixture.Container(containerfixture.WithName("/watchtower"), containerfixture.WithID("watchtower-id"),
		containerfixture.WithNetworkMode("container:vpn"),
		containerfixture.WithLabels(map[string]string{labels.Watchtower: "true"}))

	tests := []struct {
		name       string
		containers []*container.Container
		want       [][]*container.Container
	}{
		{
			name:       "a network dependent directly behind the container it joins",
			containers: []*container.Container{vpn, app, other},
			want:       [][]*container.Container{{vpn, app}, {other}},
		},
		{
			name:       "a network dependent placed after another group",
			containers: []*container.Container{vpn, db, observer, app, other},
			want:       [][]*container.Container{{vpn, db, observer, app}, {other}},
		},
		{
			name:       "a legacy-link dependent placed after another group",
			containers: []*container.Container{vpn, other, reader},
			want:       [][]*container.Container{{vpn, other, reader}},
		},
		{
			name:       "a Watchtower container that joins",
			containers: []*container.Container{vpn, other, watchtower},
			want:       [][]*container.Container{{vpn}, {other}, {watchtower}},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			assert.Equal(t, tt.want, rollingSpans(tt.containers))
		})
	}
}

// TestStopContainersInReversedOrder_networkGroup verifies that a container
// others join gets its replacement while it still runs, before they stop. It
// then stops and steps aside before the replacement takes its name. The
// cases cover these failures:
//   - a failed create leaves the container and its network dependents as
//     they are
//   - a network dependent that fails to stop drops the replacement and
//     leaves the container running
//   - Watchtower skips a container that disappeared before its stop
//   - a failed rename aside starts the container again
//   - Watchtower removes a replacement that cannot take the name, and the
//     container takes its name back and starts again
func TestStopContainersInReversedOrder_networkGroup(t *testing.T) {
	t.Parallel()

	createErr := errors.New("create failed")
	renameErr := errors.New("rename failed")
	stopErr := errors.New("stop failed")

	tests := []struct {
		name string
		// expect sets the client calls, in order.
		expect func(client *mockRestart.MockClient, vpn, torrent, chain *container.Container)
		// wantStepped maps each container that stepped aside to the
		// replacement created before it stopped.
		wantStepped map[container.ContainerID]container.ContainerID
		// wantErrs lists the errors the vpn container's error wraps, empty
		// when the vpn container does not fail.
		wantErrs []error
		// wantText is text the vpn container's error holds, empty for none.
		wantText string
		// wantSkipped reports whether the vpn container's error is a skip.
		wantSkipped bool
		// wantOutcomes lists every container with an outcome. Each one but
		// the vpn container is skipped.
		wantOutcomes []container.ContainerID
	}{
		{
			name: "replacement created before the others stop",
			expect: func(client *mockRestart.MockClient, vpn, torrent, chain *container.Container) {
				mock.InOrder(slices.Concat(
					[]*mock.Call{
						client.EXPECT().SnapshotCopyFiles(mock.Anything, vpn).Return(nil).Once(),
						expectEarlyCreate(client, vpn, "new-vpn"),
						client.EXPECT().SnapshotCopyFiles(mock.Anything, chain).Return(nil).Once(),
					},
					expectStepAside(client, chain),
					[]*mock.Call{client.EXPECT().SnapshotCopyFiles(mock.Anything, torrent).Return(nil).Once()},
					expectStepAside(client, torrent),
					expectStepAside(client, vpn),
					[]*mock.Call{expectPlaced(client, vpn, "new-vpn")},
				)...)
			},
			wantStepped: map[container.ContainerID]container.ContainerID{"chain-id": "", "torrent-id": "", "vpn-id": "new-vpn"},
		},
		{
			name: "failed create leaves the group as it was",
			expect: func(client *mockRestart.MockClient, vpn, _, _ *container.Container) {
				mock.InOrder(
					client.EXPECT().SnapshotCopyFiles(mock.Anything, vpn).Return(nil).Once(),
					client.EXPECT().CreateContainer(mock.Anything, vpn, vpn.ReplacementName()).Return(container.ContainerID(""), createErr).Once(),
				)
			},
			wantStepped:  map[container.ContainerID]container.ContainerID{},
			wantErrs:     []error{createErr},
			wantOutcomes: []container.ContainerID{"vpn-id", "torrent-id", "chain-id"},
		},
		{
			name: "network dependent that cannot be stopped drops the replacement",
			expect: func(client *mockRestart.MockClient, vpn, torrent, chain *container.Container) {
				unstarted := modelfixture.Container(containerfixture.WithID("new-vpn"))

				client.EXPECT().SnapshotCopyFiles(mock.Anything, mock.Anything).Return(nil)
				mock.InOrder(slices.Concat(
					[]*mock.Call{expectEarlyCreate(client, vpn, "new-vpn")},
					expectStepAside(client, chain),
					[]*mock.Call{
						client.EXPECT().StopContainer(mock.Anything, torrent, mock.Anything).Return(stopErr).Once(),
						client.EXPECT().DiscardCopyFiles(torrent.ID()).Return().Once(),
						client.EXPECT().GetContainer(mock.Anything, container.ContainerID("new-vpn")).Return(unstarted, nil).Once(),
						client.EXPECT().StopAndRemoveContainer(mock.Anything, unstarted, mock.Anything).Return(nil).Once(),
						client.EXPECT().StartContainerByID(mock.Anything, torrent.ID()).Return(nil).Once(),
					},
				)...)
			},
			wantStepped:  map[container.ContainerID]container.ContainerID{"chain-id": ""},
			wantErrs:     []error{errRebindNotStopped},
			wantText:     "torrent: stop failed",
			wantOutcomes: []container.ContainerID{"torrent-id", "vpn-id"},
		},
		{
			name: "container gone at its stop is skipped",
			expect: func(client *mockRestart.MockClient, vpn, torrent, chain *container.Container) {
				unstarted := modelfixture.Container(containerfixture.WithID("new-vpn"))

				client.EXPECT().SnapshotCopyFiles(mock.Anything, mock.Anything).Return(nil)
				mock.InOrder(slices.Concat(
					[]*mock.Call{expectEarlyCreate(client, vpn, "new-vpn")},
					expectStepAside(client, chain),
					expectStepAside(client, torrent),
					[]*mock.Call{
						client.EXPECT().StopContainer(mock.Anything, vpn, mock.Anything).Return(cerrdefs.ErrNotFound).Once(),
						client.EXPECT().GetContainer(mock.Anything, container.ContainerID("new-vpn")).Return(unstarted, nil).Once(),
						client.EXPECT().StopAndRemoveContainer(mock.Anything, unstarted, mock.Anything).Return(nil).Once(),
						client.EXPECT().DiscardCopyFiles(vpn.ID()).Return().Once(),
					},
				)...)
			},
			wantStepped:  map[container.ContainerID]container.ContainerID{"chain-id": "", "torrent-id": ""},
			wantErrs:     []error{errContainerGone, cerrdefs.ErrNotFound},
			wantSkipped:  true,
			wantOutcomes: []container.ContainerID{"vpn-id"},
		},
		{
			name: "failed rename aside starts the container again",
			expect: func(client *mockRestart.MockClient, vpn, torrent, chain *container.Container) {
				unstarted := modelfixture.Container(containerfixture.WithID("new-vpn"))

				client.EXPECT().SnapshotCopyFiles(mock.Anything, mock.Anything).Return(nil)
				mock.InOrder(slices.Concat(
					[]*mock.Call{expectEarlyCreate(client, vpn, "new-vpn")},
					expectStepAside(client, chain),
					expectStepAside(client, torrent),
					[]*mock.Call{
						client.EXPECT().StopContainer(mock.Anything, vpn, mock.Anything).Return(nil).Once(),
						client.EXPECT().RenameContainer(mock.Anything, vpn.ID(), vpn.ReplacedName()).Return(renameErr).Once(),
						client.EXPECT().GetContainer(mock.Anything, container.ContainerID("new-vpn")).Return(unstarted, nil).Once(),
						client.EXPECT().StopAndRemoveContainer(mock.Anything, unstarted, mock.Anything).Return(nil).Once(),
						client.EXPECT().DiscardCopyFiles(vpn.ID()).Return().Once(),
						client.EXPECT().StartContainerByID(mock.Anything, vpn.ID()).Return(nil).Once(),
					},
				)...)
			},
			wantStepped:  map[container.ContainerID]container.ContainerID{"chain-id": "", "torrent-id": ""},
			wantErrs:     []error{renameErr},
			wantOutcomes: []container.ContainerID{"vpn-id"},
		},
		{
			name: "replacement that cannot take the name restores the container",
			expect: func(client *mockRestart.MockClient, vpn, torrent, chain *container.Container) {
				unstarted := modelfixture.Container(containerfixture.WithID("new-vpn"))

				client.EXPECT().SnapshotCopyFiles(mock.Anything, mock.Anything).Return(nil)
				mock.InOrder(slices.Concat(
					[]*mock.Call{expectEarlyCreate(client, vpn, "new-vpn")},
					expectStepAside(client, chain),
					expectStepAside(client, torrent),
					expectStepAside(client, vpn),
					[]*mock.Call{
						client.EXPECT().RenameContainer(mock.Anything, container.ContainerID("new-vpn"), "vpn").Return(renameErr).Once(),
						client.EXPECT().GetContainer(mock.Anything, container.ContainerID("new-vpn")).Return(unstarted, nil).Once(),
						client.EXPECT().StopAndRemoveContainer(mock.Anything, unstarted, mock.Anything).Return(nil).Once(),
						client.EXPECT().RenameContainer(mock.Anything, vpn.ID(), "vpn").Return(nil).Once(),
						client.EXPECT().StartContainerByID(mock.Anything, vpn.ID()).Return(nil).Once(),
					},
				)...)
			},
			wantStepped:  map[container.ContainerID]container.ContainerID{"chain-id": "", "torrent-id": ""},
			wantErrs:     []error{renameErr},
			wantOutcomes: []container.ContainerID{"vpn-id"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			group := newNetworkGroup()
			vpn, torrent, chain := group[0], group[1], group[2]

			// The strict mock fails on any call the case does not expect.
			client := mockRestart.NewMockClient(t)
			tt.expect(client, vpn, torrent, chain)

			failed, stepped := stopContainersInReversedOrder(newTestLogger(t), t.Context(),
				group, nil, client, updateParams.Params{})

			assert.Equal(t, tt.wantStepped, replacementIDs(stepped))
			assert.ElementsMatch(t, tt.wantOutcomes, slices.Collect(maps.Keys(failed)))

			for _, wantErr := range tt.wantErrs {
				require.ErrorIs(t, failed[vpn.ID()], wantErr)
			}

			if tt.wantText != "" {
				require.ErrorContains(t, failed[vpn.ID()], tt.wantText)
			}

			for id, err := range failed {
				if id != vpn.ID() {
					assert.True(t, isSkip(err), "outcome of %s is a skip", id)
				}
			}

			assert.Equal(t, tt.wantSkipped, isSkip(failed[vpn.ID()]))
		})
	}
}

// TestStopContainersInReversedOrder_networkGroupAutoRemove verifies that
// Watchtower stops and removes a container that others join and that runs
// with the AutoRemove option instead of letting it step aside, since Docker
// deletes it when it stops. Before that stop, Watchtower confirms that `vpn`
// still exists and removes the containers in its network namespace that
// stepped aside. It removes `chain` before `torrent`, since `chain` joins the
// network of `torrent`. They can't run without `vpn`. Podman also refuses to delete `vpn` while they
// exist. The replacement of `vpn`, which Watchtower created before those
// containers stopped, then takes the free name, also when `vpn` ends after
// Watchtower removed them. Watchtower skips `vpn` and removes its replacement
// when Docker already deleted `vpn`, as it does after a one-off job ends.
// Those containers then keep their temporary names.
func TestStopContainersInReversedOrder_networkGroupAutoRemove(t *testing.T) {
	t.Parallel()

	// newGroup returns the group with an AutoRemove vpn container.
	newGroup := func() []*container.Container {
		group := newNetworkGroup()
		vpn := modelfixture.Container(
			containerfixture.WithName("/vpn"),
			containerfixture.WithID("vpn-id"),
			containerfixture.WithContainerState(dockerContainer.State{Running: true}),
			containerfixture.WithAutoRemove(true),
		)
		vpn.SetStale(true)
		group[0] = vpn

		return group
	}

	t.Run("replaced", func(t *testing.T) {
		t.Parallel()

		group := newGroup()
		vpn, torrent, chain := group[0], group[1], group[2]

		client := mockRestart.NewMockClient(t)
		client.EXPECT().SnapshotCopyFiles(mock.Anything, mock.Anything).Return(nil)
		mock.InOrder(slices.Concat(
			[]*mock.Call{expectEarlyCreate(client, vpn, "new-vpn")},
			expectStepAside(client, chain),
			expectStepAside(client, torrent),
			[]*mock.Call{
				client.EXPECT().GetContainer(liveContext, vpn.ID()).Return(vpn, nil).Once(),
				client.EXPECT().RemoveContainer(liveContext, chain).Return(nil).Once(),
				client.EXPECT().RemoveContainer(liveContext, torrent).Return(nil).Once(),
				client.EXPECT().StopAndRemoveContainer(liveContext, vpn, mock.Anything).Return(nil).Once(),
				expectPlaced(client, vpn, "new-vpn"),
			},
		)...)

		failed, stepped := stopContainersInReversedOrder(newTestLogger(t), t.Context(), group, nil, client, updateParams.Params{})

		assert.Empty(t, failed)
		assert.Equal(t, map[container.ContainerID]container.ContainerID{
			"vpn-id": "new-vpn", "torrent-id": "", "chain-id": "",
		}, replacementIDs(stepped))

		// The replacements of torrent and chain are the last copies of their
		// configuration, and the removal of the old containers skips them.
		assert.False(t, stepped[torrent.ID()].aside.HasTemporaryName())
		assert.False(t, stepped[chain.ID()].aside.HasTemporaryName())
	})

	// The vpn container ends between its inspect and its stop, after
	// Watchtower removed torrent and chain. Its replacement gives them a
	// container to join again.
	t.Run("gone after its network dependents were removed", func(t *testing.T) {
		t.Parallel()

		group := newGroup()
		vpn, torrent, chain := group[0], group[1], group[2]

		client := mockRestart.NewMockClient(t)
		client.EXPECT().SnapshotCopyFiles(mock.Anything, mock.Anything).Return(nil)
		mock.InOrder(slices.Concat(
			[]*mock.Call{expectEarlyCreate(client, vpn, "new-vpn")},
			expectStepAside(client, chain),
			expectStepAside(client, torrent),
			[]*mock.Call{
				client.EXPECT().GetContainer(liveContext, vpn.ID()).Return(vpn, nil).Once(),
				client.EXPECT().RemoveContainer(liveContext, chain).Return(nil).Once(),
				client.EXPECT().RemoveContainer(liveContext, torrent).Return(nil).Once(),
				client.EXPECT().StopAndRemoveContainer(liveContext, vpn, mock.Anything).Return(cerrdefs.ErrNotFound).Once(),
				expectPlaced(client, vpn, "new-vpn"),
			},
		)...)

		failed, stepped := stopContainersInReversedOrder(newTestLogger(t), t.Context(), group, nil, client, updateParams.Params{})

		assert.Empty(t, failed)
		assert.Equal(t, map[container.ContainerID]container.ContainerID{
			"vpn-id": "new-vpn", "torrent-id": "", "chain-id": "",
		}, replacementIDs(stepped))
	})

	t.Run("gone before the stop", func(t *testing.T) {
		t.Parallel()

		group := newGroup()
		vpn, torrent, chain := group[0], group[1], group[2]
		unstarted := modelfixture.Container(containerfixture.WithID("new-vpn"))

		client := mockRestart.NewMockClient(t)
		client.EXPECT().SnapshotCopyFiles(mock.Anything, mock.Anything).Return(nil)
		mock.InOrder(slices.Concat(
			[]*mock.Call{expectEarlyCreate(client, vpn, "new-vpn")},
			expectStepAside(client, chain),
			expectStepAside(client, torrent),
			[]*mock.Call{
				client.EXPECT().GetContainer(liveContext, vpn.ID()).Return(nil, cerrdefs.ErrNotFound).Once(),
				client.EXPECT().GetContainer(liveContext, unstarted.ID()).Return(unstarted, nil).Once(),
				client.EXPECT().StopAndRemoveContainer(liveContext, unstarted, mock.Anything).Return(nil).Once(),
				client.EXPECT().DiscardCopyFiles(vpn.ID()).Return().Once(),
			},
		)...)

		failed, stepped := stopContainersInReversedOrder(newTestLogger(t), t.Context(), group, nil, client, updateParams.Params{})

		require.ErrorIs(t, failed[vpn.ID()], errContainerGone)
		assert.True(t, isSkip(failed[vpn.ID()]))
		assert.NotContains(t, stepped, vpn.ID())
		assert.True(t, stepped[torrent.ID()].aside.HasTemporaryName())
		assert.True(t, stepped[chain.ID()].aside.HasTemporaryName())
	})
}

// TestStopContainersInReversedOrder_networkGroupAfterDependency verifies that
// a container others join stops with its group one by one when its host
// config refers to an earlier container that Watchtower also recreates,
// because a replacement created before the stop would remain bound to that
// earlier container. Because the config of the earlier gateway does not refer
// to another container, Watchtower creates its replacement before it stops.
func TestStopContainersInReversedOrder_networkGroupAfterDependency(t *testing.T) {
	t.Parallel()

	gateway := modelfixture.Container(
		containerfixture.WithName("/gateway"),
		containerfixture.WithID("gateway-id"),
		containerfixture.WithContainerState(dockerContainer.State{Running: true}),
	)
	gateway.SetStale(true)

	vpn := modelfixture.Container(
		containerfixture.WithName("/vpn"),
		containerfixture.WithID("vpn-id"),
		containerfixture.WithNetworkMode("container:gateway"),
		containerfixture.WithContainerState(dockerContainer.State{Running: true}),
	)
	vpn.SetStale(true)

	torrent := newRebindingContainer(true)

	client := mockRestart.NewMockClient(t)
	client.EXPECT().SnapshotCopyFiles(mock.Anything, mock.Anything).Return(nil)
	mock.InOrder(slices.Concat(
		expectStepAside(client, torrent),
		expectStepAside(client, vpn),
		[]*mock.Call{expectEarlyCreate(client, gateway, "new-gateway")},
		expectStepAside(client, gateway),
		[]*mock.Call{expectPlaced(client, gateway, "new-gateway")},
	)...)

	failed, stepped := stopContainersInReversedOrder(newTestLogger(t), t.Context(),
		[]*container.Container{gateway, vpn, torrent}, nil, client, updateParams.Params{})

	assert.Empty(t, failed)
	assert.Equal(t, map[container.ContainerID]container.ContainerID{
		"gateway-id": "new-gateway", "vpn-id": "", "torrent-id": "",
	}, replacementIDs(stepped))
}

// TestStopContainersInReversedOrder_networkGroupStopFails verifies that a
// group stopped one by one leaves its head running when a rebound container
// cannot be stopped, since that container still holds the head's namespace.
// The head fails naming the rebound container and its error, and the rebound
// container is skipped, since it keeps its network. The running rebound
// container starts again in case it stopped before the failure. The gateway
// whose namespace the head joins also keeps running, since stopping it would
// cut the head's network.
func TestStopContainersInReversedOrder_networkGroupStopFails(t *testing.T) {
	t.Parallel()

	gateway := modelfixture.Container(
		containerfixture.WithName("/gateway"),
		containerfixture.WithID("gateway-id"),
		containerfixture.WithContainerState(dockerContainer.State{Running: true}),
	)
	gateway.SetStale(true)

	vpn := modelfixture.Container(
		containerfixture.WithName("/vpn"),
		containerfixture.WithID("vpn-id"),
		containerfixture.WithNetworkMode("container:gateway"),
		containerfixture.WithContainerState(dockerContainer.State{Running: true}),
	)
	vpn.SetStale(true)

	torrent := newRebindingContainer(true)
	stopErr := errors.New("stop failed")

	// The strict mock fails on a stop of vpn or gateway.
	client := mockRestart.NewMockClient(t)
	client.EXPECT().SnapshotCopyFiles(mock.Anything, torrent).Return(nil).Once()
	client.EXPECT().DiscardCopyFiles(torrent.ID()).Return().Once()
	mock.InOrder(
		client.EXPECT().StopContainer(mock.Anything, torrent, mock.Anything).Return(stopErr).Once(),
		client.EXPECT().StartContainerByID(mock.Anything, torrent.ID()).Return(nil).Once(),
	)

	failed, stepped := stopContainersInReversedOrder(newTestLogger(t), t.Context(),
		[]*container.Container{gateway, vpn, torrent}, nil, client, updateParams.Params{})

	assert.Empty(t, stepped)
	require.ErrorIs(t, failed[torrent.ID()], stopErr)
	assert.True(t, isSkip(failed[torrent.ID()]))
	require.ErrorIs(t, failed[vpn.ID()], errRebindNotStopped)
	require.ErrorContains(t, failed[vpn.ID()], "torrent: stop failed")
	assert.False(t, isSkip(failed[vpn.ID()]))
	require.ErrorIs(t, failed[gateway.ID()], errRebindNotStopped)
	assert.ErrorContains(t, failed[gateway.ID()], "vpn")
}

// TestStopContainersInReversedOrder_networkGroupHookFails verifies the errors
// after the pre-update hook of vpn fails, which also keeps gateway in place
// because vpn joins its network. The error of vpn has the hook's output. The
// error of gateway names vpn and the exit code but not the output. The strict
// mock fails on any stop.
func TestStopContainersInReversedOrder_networkGroupHookFails(t *testing.T) {
	t.Parallel()

	running := containerfixture.WithContainerState(dockerContainer.State{Running: true})
	gateway := modelfixture.Container(containerfixture.WithName("/gateway"), containerfixture.WithID("gateway-id"), running)
	gateway.SetStale(true)

	vpn := modelfixture.Container(
		containerfixture.WithName("/vpn"),
		containerfixture.WithID("vpn-id"),
		containerfixture.WithNetworkMode("container:gateway"),
		containerfixture.WithLabels(map[string]string{labels.LifecyclePreUpdate: "/backup.sh"}),
		running,
	)
	vpn.SetStale(true)

	hookErr := &container.CommandError{Output: "token=s3cret", ExitCode: 1}

	client := mockRestart.NewMockClient(t)
	client.EXPECT().ExecuteCommand(mock.Anything, vpn, "/backup.sh", mock.Anything, mock.Anything).Return(true, hookErr).Once()
	client.EXPECT().StartContainerByID(mock.Anything, vpn.ID()).Return(nil).Once()

	failed, stepped := stopContainersInReversedOrder(newTestLogger(t), t.Context(),
		[]*container.Container{gateway, vpn}, nil, client, updateParams.Params{LifecycleHooks: true})

	assert.Empty(t, stepped)
	require.EqualError(t, failed[vpn.ID()],
		"pre-update command failed: command execution failed with exit code 1: token=s3cret")
	require.EqualError(t, failed[gateway.ID()],
		"could not stop a container that needs it: vpn: pre-update command failed: command execution failed with exit code 1")
}

// TestStopContainersInReversedOrder_networkGroupPausedContainer verifies how
// Watchtower handles a paused container that joins the network namespace of
// `vpn` and fails to stop, which keeps `vpn` in place and drops its
// replacement. Watchtower reads the paused container's state again before
// starting it. When Podman refuses the stop and the container remains paused,
// Watchtower leaves it paused, since Docker and Podman refuse to start a
// paused container. When it exited although its stop reported an error, it
// starts again. In both cases Watchtower skips it and lets the failure of
// `vpn` alone report the cause. The strict mock fails on any other start.
func TestStopContainersInReversedOrder_networkGroupPausedContainer(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		// now is the paused container's state when Watchtower reads it again.
		now dockerContainer.State
		// wantStart reports whether it starts again.
		wantStart bool
	}{
		{name: "still paused after a refused stop", now: dockerContainer.State{Running: true, Paused: true}},
		{name: "exited although its stop failed", now: dockerContainer.State{Status: "exited"}, wantStart: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			group := newNetworkGroup()
			vpn, chain := group[0], group[2]
			paused := rebound("torrent", "vpn",
				containerfixture.WithContainerState(dockerContainer.State{Running: true, Paused: true}))
			group[1] = paused
			current := rebound("torrent", "vpn", containerfixture.WithContainerState(tt.now))
			unstarted := modelfixture.Container(containerfixture.WithID("new-vpn"))
			stopErr := errors.New("stop failed")

			client := mockRestart.NewMockClient(t)
			client.EXPECT().SnapshotCopyFiles(mock.Anything, mock.Anything).Return(nil)
			client.EXPECT().DiscardCopyFiles(paused.ID()).Return().Once()

			calls := slices.Concat(
				[]*mock.Call{expectEarlyCreate(client, vpn, "new-vpn")},
				expectStepAside(client, chain),
				[]*mock.Call{
					client.EXPECT().StopContainer(mock.Anything, paused, mock.Anything).Return(stopErr).Once(),
					client.EXPECT().GetContainer(mock.Anything, container.ContainerID("new-vpn")).Return(unstarted, nil).Once(),
					client.EXPECT().StopAndRemoveContainer(mock.Anything, unstarted, mock.Anything).Return(nil).Once(),
					client.EXPECT().GetContainer(mock.Anything, paused.ID()).Return(current, nil).Once(),
				},
			)
			if tt.wantStart {
				calls = append(calls, client.EXPECT().StartContainerByID(mock.Anything, paused.ID()).Return(nil).Once())
			}

			mock.InOrder(calls...)

			failed, _ := stopContainersInReversedOrder(newTestLogger(t), t.Context(), group, nil, client, updateParams.Params{})

			require.ErrorIs(t, failed[paused.ID()], stopErr)
			assert.True(t, isSkip(failed[paused.ID()]))
			require.ErrorIs(t, failed[vpn.ID()], errRebindNotStopped)
		})
	}
}

// TestStopContainersInReversedOrder_networkGroupWithWaitingDependent verifies
// that a container still gets its replacement before a rebound container
// joining it stops when the stop order puts that rebound container after
// another container it waits for. That other container stops first, ahead
// of the pre-update command of the joined container as it would without the
// replacement, while its failure to stop does not keep the joined container
// in place because it does not join the namespace. Watchtower removes the
// replacement it created for that other container while it still ran and
// starts the container again at once, since nothing recreates it.
func TestStopContainersInReversedOrder_networkGroupWithWaitingDependent(t *testing.T) {
	t.Parallel()

	vpn := modelfixture.Container(
		containerfixture.WithName("/vpn"),
		containerfixture.WithID("vpn-id"),
		containerfixture.WithContainerState(dockerContainer.State{Running: true}),
	)
	vpn.SetStale(true)

	db := modelfixture.Container(
		containerfixture.WithName("/db"),
		containerfixture.WithID("db-id"),
		containerfixture.WithContainerState(dockerContainer.State{Running: true}),
	)
	db.SetStale(true)

	proxy := newRebindingContainer(true)
	unstartedDB := modelfixture.Container(containerfixture.WithID("new-db"))
	stopErr := errors.New("stop failed")

	client := mockRestart.NewMockClient(t)
	client.EXPECT().SnapshotCopyFiles(mock.Anything, db).Return(nil).Once()
	client.EXPECT().SnapshotCopyFiles(mock.Anything, proxy).Return(nil).Once()
	mock.InOrder(slices.Concat(
		[]*mock.Call{
			expectEarlyCreate(client, db, "new-db"),
			client.EXPECT().StopContainer(mock.Anything, db, mock.Anything).Return(stopErr).Once(),
			client.EXPECT().GetContainer(mock.Anything, container.ContainerID("new-db")).Return(unstartedDB, nil).Once(),
			client.EXPECT().StopAndRemoveContainer(mock.Anything, unstartedDB, mock.Anything).Return(nil).Once(),
			client.EXPECT().DiscardCopyFiles(db.ID()).Return().Once(),
			client.EXPECT().StartContainerByID(mock.Anything, db.ID()).Return(nil).Once(),
			client.EXPECT().SnapshotCopyFiles(mock.Anything, vpn).Return(nil).Once(),
			expectEarlyCreate(client, vpn, "new-vpn"),
		},
		expectStepAside(client, proxy),
		expectStepAside(client, vpn),
		[]*mock.Call{expectPlaced(client, vpn, "new-vpn")},
	)...)

	failed, stepped := stopContainersInReversedOrder(newTestLogger(t), t.Context(),
		[]*container.Container{vpn, db, proxy}, nil, client, updateParams.Params{})

	assert.Equal(t, map[container.ContainerID]container.ContainerID{"vpn-id": "new-vpn", "torrent-id": ""},
		replacementIDs(stepped))
	assert.Equal(t, []container.ContainerID{"db-id"}, slices.Collect(maps.Keys(failed)))
	require.ErrorIs(t, failed[db.ID()], stopErr)
}

// newMergedGroup returns a stale, running vpn container, a stale k container
// placed after it that joins its network namespace, a rebound r container
// that joins vpn, and a rebound r2 container that joins k, in restart order.
// The rebound containers wait for k, so one group holds all four.
func newMergedGroup() []*container.Container {
	running := containerfixture.WithContainerState(dockerContainer.State{Running: true})

	vpn := modelfixture.Container(containerfixture.WithName("/vpn"), containerfixture.WithID("vpn-id"), running)
	vpn.SetStale(true)

	k := modelfixture.Container(
		containerfixture.WithName("/k"),
		containerfixture.WithID("k-id"),
		containerfixture.WithNetworkMode("container:vpn"),
		running,
	)
	k.SetStale(true)

	r := rebound("r", "vpn", running)
	r2 := rebound("r2", "k", running)

	return []*container.Container{vpn, k, r, r2}
}

// TestStopContainersInReversedOrder_mergedGroup verifies the stop order of a
// group that holds containers other than the rebound containers in the
// network namespace of `vpn`. The `k` container and the rebound `r2` container
// that joins it stop first, in reverse order, before the pre-update work of
// `vpn`, as they would without the replacement. The rebound `r` container,
// which reaches `vpn`, doesn't stop until the replacement of `vpn` exists.
func TestStopContainersInReversedOrder_mergedGroup(t *testing.T) {
	t.Parallel()

	group := newMergedGroup()
	vpn, k, r, r2 := group[0], group[1], group[2], group[3]

	require.Len(t, networkGroups(group), 1)

	client := mockRestart.NewMockClient(t)
	mock.InOrder(slices.Concat(
		[]*mock.Call{client.EXPECT().SnapshotCopyFiles(mock.Anything, r2).Return(nil).Once()},
		expectStepAside(client, r2),
		[]*mock.Call{client.EXPECT().SnapshotCopyFiles(mock.Anything, k).Return(nil).Once()},
		expectStepAside(client, k),
		[]*mock.Call{
			client.EXPECT().SnapshotCopyFiles(mock.Anything, vpn).Return(nil).Once(),
			expectEarlyCreate(client, vpn, "new-vpn"),
			client.EXPECT().SnapshotCopyFiles(mock.Anything, r).Return(nil).Once(),
		},
		expectStepAside(client, r),
		expectStepAside(client, vpn),
		[]*mock.Call{expectPlaced(client, vpn, "new-vpn")},
	)...)

	failed, stepped := stopContainersInReversedOrder(newTestLogger(t), t.Context(), group, nil, client, updateParams.Params{})

	assert.Empty(t, failed)
	assert.Equal(t, map[container.ContainerID]container.ContainerID{
		"vpn-id": "new-vpn", "k-id": "", "r-id": "", "r2-id": "",
	}, replacementIDs(stepped))
}

// TestStopContainersInReversedOrder_mergedGroupHeld verifies that a container
// in a group which joins vpn and fails to stop keeps vpn in place before
// Watchtower creates a replacement for vpn, and the strict mock fails on any
// create. The failure of vpn names that container, which fails with its
// stop error, while Watchtower skips the rebound r container, which it
// never stopped. The r2 container, which stopped earlier, steps aside
// without a replacement, for a later recreation against the unchanged vpn.
func TestStopContainersInReversedOrder_mergedGroupHeld(t *testing.T) {
	t.Parallel()

	group := newMergedGroup()
	k, r, r2 := group[1], group[2], group[3]
	stopErr := errors.New("stop failed")

	client := mockRestart.NewMockClient(t)
	client.EXPECT().SnapshotCopyFiles(mock.Anything, mock.Anything).Return(nil)
	client.EXPECT().DiscardCopyFiles(k.ID()).Return().Once()
	mock.InOrder(slices.Concat(
		expectStepAside(client, r2),
		[]*mock.Call{
			client.EXPECT().StopContainer(mock.Anything, k, mock.Anything).Return(stopErr).Once(),
			client.EXPECT().StartContainerByID(mock.Anything, k.ID()).Return(nil).Once(),
		},
	)...)

	failed, stepped := stopContainersInReversedOrder(newTestLogger(t), t.Context(), group, nil, client, updateParams.Params{})

	assert.Equal(t, map[container.ContainerID]container.ContainerID{"r2-id": ""}, replacementIDs(stepped))
	require.ErrorIs(t, failed["vpn-id"], errRebindNotStopped)
	require.ErrorContains(t, failed["vpn-id"], "k: stop failed")
	require.ErrorIs(t, failed[k.ID()], stopErr)
	assert.False(t, isSkip(failed[k.ID()]))
	require.ErrorIs(t, failed[r.ID()], errGroupKept)
	assert.True(t, isSkip(failed[r.ID()]))
}

// TestStopContainersInReversedOrder_linkDependentHeld verifies that a rebound
// container with a legacy link to db, which forms a group of its own and
// fails to stop, keeps db in place. Replacing db would leave it linked to the
// removed copy. The strict mock fails on any call for db.
func TestStopContainersInReversedOrder_linkDependentHeld(t *testing.T) {
	t.Parallel()

	running := containerfixture.WithContainerState(dockerContainer.State{Running: true})
	db := modelfixture.Container(containerfixture.WithName("/db"), containerfixture.WithID("db-id"), running)
	db.SetStale(true)

	reader := modelfixture.Container(containerfixture.WithName("/reader"), containerfixture.WithID("reader-id"),
		containerfixture.WithLinks([]string{"/db:/reader/db"}), running)
	reader.SetRebinding(true)

	stopErr := errors.New("stop failed")

	client := mockRestart.NewMockClient(t)
	client.EXPECT().SnapshotCopyFiles(mock.Anything, reader).Return(nil).Maybe()
	client.EXPECT().DiscardCopyFiles(reader.ID()).Return().Maybe()
	mock.InOrder(
		client.EXPECT().StopContainer(mock.Anything, reader, mock.Anything).Return(stopErr).Once(),
		client.EXPECT().StartContainerByID(mock.Anything, reader.ID()).Return(nil).Once(),
	)

	failed, stepped := stopContainersInReversedOrder(newTestLogger(t), t.Context(),
		[]*container.Container{db, reader}, nil, client, updateParams.Params{})

	assert.Empty(t, stepped)
	require.ErrorIs(t, failed[db.ID()], errRebindNotStopped)
	require.ErrorContains(t, failed[db.ID()], "reader: stop failed")
	require.ErrorIs(t, failed[reader.ID()], errGroupKept)
}

// TestStopContainersInReversedOrder_mergedGroupCanceled verifies that a stop
// already begun runs to its end when the update is canceled, since Docker
// finishes it anyway, and that the container then steps aside. Watchtower
// then does not stop another container of the group or create a replacement
// for vpn, even when the canceled stop came last before the steps of vpn.
// It skips the containers it did not stop and recreates those that stepped
// aside as usual. The strict mock fails on any other stop or on a create.
func TestStopContainersInReversedOrder_mergedGroupCanceled(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		// canceledAt picks the container whose stop is under way when the
		// update is canceled.
		canceledAt func(k, r2 *container.Container) *container.Container
		// stops returns the containers stopped, in order.
		stops func(k, r2 *container.Container) []*container.Container
	}{
		{
			name:       "during the first stop",
			canceledAt: func(_, r2 *container.Container) *container.Container { return r2 },
			stops:      func(_, r2 *container.Container) []*container.Container { return []*container.Container{r2} },
		},
		{
			name:       "during the last stop before vpn",
			canceledAt: func(k, _ *container.Container) *container.Container { return k },
			stops:      func(k, r2 *container.Container) []*container.Container { return []*container.Container{r2, k} },
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			group := newMergedGroup()
			k, r2 := group[1], group[3]
			canceledAt := tt.canceledAt(k, r2)

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			client := mockRestart.NewMockClient(t)
			wantStepped := map[container.ContainerID]container.ContainerID{}

			for _, c := range tt.stops(k, r2) {
				snapshot := client.EXPECT().SnapshotCopyFiles(mock.Anything, c)
				if c == canceledAt {
					snapshot = snapshot.Run(func(context.Context, *container.Container) { cancel() })
				}

				snapshot.Return(nil).Once()

				expectStepAside(client, c)

				wantStepped[c.ID()] = ""
			}

			failed, stepped := stopContainersInReversedOrder(newTestLogger(t), ctx, group, nil, client, updateParams.Params{})

			assert.Equal(t, wantStepped, replacementIDs(stepped))
			assert.Len(t, failed, len(group)-len(wantStepped))

			for id, err := range failed {
				require.ErrorIs(t, err, context.Canceled, id)
				assert.True(t, isSkip(err), id)
			}
		})
	}
}

// TestStopContainersInReversedOrder_networkGroupCanceled verifies that once
// the replacement for vpn exists, the stops and renames of vpn and of the
// containers that join it run to their end when a cancellation interrupts the
// update, since Docker finishes a stop it has begun. A stop cut short would
// leave one of those containers stopped while the container it joins keeps
// running.
func TestStopContainersInReversedOrder_networkGroupCanceled(t *testing.T) {
	t.Parallel()

	group := newNetworkGroup()
	vpn := group[0]
	ctx, cancel := context.WithCancel(t.Context())

	client := mockRestart.NewMockClient(t)
	client.EXPECT().SnapshotCopyFiles(mock.Anything, mock.Anything).Return(nil)
	client.EXPECT().CreateContainer(mock.Anything, vpn, vpn.ReplacementName()).
		Run(func(context.Context, *container.Container, string) { cancel() }).
		Return(container.ContainerID("new-vpn"), nil).Once()
	client.EXPECT().StopContainer(liveContext, mock.Anything, mock.Anything).Return(nil).Times(3)
	client.EXPECT().RenameContainer(liveContext, mock.Anything, mock.Anything).Return(nil).Times(4)

	failed, stepped := stopContainersInReversedOrder(newTestLogger(t), ctx, group, nil, client, updateParams.Params{})

	assert.Empty(t, failed)
	assert.Equal(t, map[container.ContainerID]container.ContainerID{
		"vpn-id": "new-vpn", "torrent-id": "", "chain-id": "",
	}, replacementIDs(stepped))
}

// TestStopContainersInReversedOrder_heldByNetworkDependent verifies that a
// container keeps running when Watchtower can't stop a container that joins
// its network namespace. A pre-update command that skips the network
// dependent keeps it running in the namespace. The container it joins then
// fails instead of stopping. The network dependent starts again at once, since
// the container it joins keeps running too. Containers that join nothing still
// stop, with their replacement created first.
func TestStopContainersInReversedOrder_heldByNetworkDependent(t *testing.T) {
	t.Parallel()

	vpn := modelfixture.Container(
		containerfixture.WithName("/vpn"),
		containerfixture.WithID("vpn-id"),
		containerfixture.WithContainerState(dockerContainer.State{Running: true}),
	)
	vpn.SetStale(true)

	db := modelfixture.Container(
		containerfixture.WithName("/db"),
		containerfixture.WithID("db-id"),
		containerfixture.WithContainerState(dockerContainer.State{Running: true}),
	)
	db.SetStale(true)

	app := modelfixture.Container(
		containerfixture.WithName("/app"),
		containerfixture.WithID("app-id"),
		containerfixture.WithNetworkMode("container:vpn"),
		containerfixture.WithContainerState(dockerContainer.State{Running: true}),
	)
	app.SetStale(true)

	stopErr := errors.New("stop failed")

	// The strict mock fails on a stop of vpn.
	client := mockRestart.NewMockClient(t)
	client.EXPECT().SnapshotCopyFiles(mock.Anything, mock.Anything).Return(nil)
	client.EXPECT().DiscardCopyFiles(app.ID()).Return().Once()
	mock.InOrder(slices.Concat(
		[]*mock.Call{
			client.EXPECT().StopContainer(mock.Anything, app, mock.Anything).Return(stopErr).Once(),
			client.EXPECT().StartContainerByID(mock.Anything, app.ID()).Return(nil).Once(),
			expectEarlyCreate(client, db, "new-db"),
		},
		expectStepAside(client, db),
		[]*mock.Call{expectPlaced(client, db, "new-db")},
	)...)

	failed, stepped := stopContainersInReversedOrder(newTestLogger(t), t.Context(),
		[]*container.Container{vpn, db, app}, nil, client, updateParams.Params{})

	assert.Equal(t, map[container.ContainerID]container.ContainerID{"db-id": "new-db"}, replacementIDs(stepped))
	require.ErrorIs(t, failed[app.ID()], stopErr)
	require.ErrorIs(t, failed[vpn.ID()], errRebindNotStopped)
	assert.ErrorContains(t, failed[vpn.ID()], "app")
}

// TestRun_networkGroup verifies that both restart modes start the
// replacement created before the containers joining it stopped and then
// recreate those containers. Watchtower removes the old containers last, each
// before the container whose network it joins. A rolling restart waits
// for the health check of each started replacement but not for that of the
// stopped chain container.
func TestRun_networkGroup(t *testing.T) {
	t.Parallel()

	for _, rolling := range []bool{true, false} {
		t.Run(fmt.Sprintf("rolling %t", rolling), func(t *testing.T) {
			t.Parallel()

			group := newNetworkGroup()
			vpn, torrent, chain := group[0], group[1], group[2]

			client := mockRestart.NewMockClient(t)
			client.EXPECT().SnapshotCopyFiles(mock.Anything, mock.Anything).Return(nil)
			client.EXPECT().StopContainer(mock.Anything, mock.Anything, mock.Anything).Return(nil)
			client.EXPECT().RenameContainer(mock.Anything, mock.Anything, mock.Anything).Return(nil)

			if rolling {
				client.EXPECT().WaitForContainerHealthy(mock.Anything, container.ContainerID("new-vpn"), mock.Anything).Return(nil).Once()
				client.EXPECT().WaitForContainerHealthy(mock.Anything, container.ContainerID("new-torrent"), mock.Anything).Return(nil).Once()
			}

			mock.InOrder(
				expectEarlyCreate(client, vpn, "new-vpn"),
				client.EXPECT().StartContainerByID(mock.Anything, container.ContainerID("new-vpn")).Return(nil).Once(),
				client.EXPECT().CreateContainer(mock.Anything, torrent, "torrent").Return(container.ContainerID("new-torrent"), nil).Once(),
				client.EXPECT().StartContainerByID(mock.Anything, container.ContainerID("new-torrent")).Return(nil).Once(),
				client.EXPECT().CreateContainer(mock.Anything, chain, "chain").Return(container.ContainerID("new-chain"), nil).Once(),
				client.EXPECT().RemoveContainer(mock.Anything, chain).Return(nil).Once(),
				client.EXPECT().RemoveContainer(mock.Anything, torrent).Return(nil).Once(),
				client.EXPECT().RemoveContainer(mock.Anything, vpn).Return(nil).Once(),
			)

			err := Run(newTestLogger(t), t.Context(), group, nil, client,
				updateParams.Params{RollingRestart: rolling}, &[]cleanup.RemovedImageInfo{}, &state.Progress{})
			require.NoError(t, err)
		})
	}
}

// TestRun_restoresFailedReplacement verifies that in both restart modes
// Watchtower removes a replacement that fails to start and keeps the
// container it replaces, which takes its name back and starts again. The
// container that links to it gets a replacement bound to the restored
// container. Watchtower removes the old linking container and leaves the
// restored one.
func TestRun_restoresFailedReplacement(t *testing.T) {
	t.Parallel()

	for _, rolling := range []bool{true, false} {
		t.Run(fmt.Sprintf("rolling %t", rolling), func(t *testing.T) {
			t.Parallel()

			running := containerfixture.WithContainerState(dockerContainer.State{Running: true})

			db := modelfixture.Container(containerfixture.WithName("/db"), containerfixture.WithID("db-id"), running)
			db.SetStale(true)

			app := modelfixture.Container(containerfixture.WithName("/app"), containerfixture.WithID("app-id"),
				containerfixture.WithLinks([]string{"/db:/app/db"}), running)
			app.SetLinkedToRestarting(true)

			replacement := modelfixture.Container(containerfixture.WithID("new-db"))
			startErr := errors.New("start failed")

			client := mockRestart.NewMockClient(t)
			client.EXPECT().SnapshotCopyFiles(mock.Anything, mock.Anything).Return(nil)
			client.EXPECT().WaitForContainerHealthy(mock.Anything, container.ContainerID("new-app"), mock.Anything).
				Return(nil).Maybe()

			// Watchtower tries to replace db and restores it before app
			// restarts.
			dbCalls := slices.Concat(
				[]*mock.Call{expectEarlyCreate(client, db, "new-db")},
				expectStepAside(client, db),
				[]*mock.Call{
					expectPlaced(client, db, "new-db"),
					client.EXPECT().StartContainerByID(mock.Anything, container.ContainerID("new-db")).Return(startErr).Once(),
					client.EXPECT().GetContainer(mock.Anything, container.ContainerID("new-db")).Return(replacement, nil).Once(),
					client.EXPECT().StopAndRemoveContainer(mock.Anything, replacement, mock.Anything).Return(nil).Once(),
					client.EXPECT().RenameContainer(mock.Anything, db.ID(), "db").Return(nil).Once(),
					client.EXPECT().StartContainerByID(mock.Anything, db.ID()).Return(nil).Once(),
				},
			)
			appStarts := []*mock.Call{
				client.EXPECT().StartContainerByID(mock.Anything, container.ContainerID("new-app")).Return(nil).Once(),
				client.EXPECT().RemoveContainer(mock.Anything, app).Return(nil).Once(),
			}

			// The legacy link keeps app in the span of db. Both restart
			// modes stop app first and create its replacement after the
			// restore of db.
			mock.InOrder(slices.Concat(
				expectStepAside(client, app),
				dbCalls,
				[]*mock.Call{client.EXPECT().CreateContainer(mock.Anything, app, "app").
					Return(container.ContainerID("new-app"), nil).Once()},
				appStarts,
			)...)

			progress := state.Progress{}
			progress.AddScanned(newTestLogger(t), db, "new-image", updateParams.Params{})
			progress.AddScanned(newTestLogger(t), app, "", updateParams.Params{})

			err := Run(newTestLogger(t), t.Context(), []*container.Container{db, app}, nil, client,
				updateParams.Params{RollingRestart: rolling}, &[]cleanup.RemovedImageInfo{}, &progress)
			require.NoError(t, err)

			status := progress.StatusOf(db.ID())
			require.NotNil(t, status)
			assert.Equal(t, "Failed", status.State())
			assert.Contains(t, status.Error(), startErr.Error())
		})
	}
}

// TestRun_reboundWatchtower verifies that in both restart modes the
// self-update replaces a rebound Watchtower container once the replacement of
// the container whose network it joins runs. It also replaces it when Compose
// already recreated that container, which then is not in the restart list.
// Otherwise the restart phase leaves the Watchtower container alone, since its
// self-update would rejoin the same namespace or fail to join the container.
// The strict mock fails on any other call for the Watchtower container.
func TestRun_reboundWatchtower(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		// listed puts vpn in the restart list. Without it, Compose recreated
		// vpn already.
		listed bool
		// restarts makes the recreation of vpn succeed.
		restarts bool
		// noRestart keeps the new VPN container from starting.
		noRestart bool
		// selfUpdates expects the Watchtower container's self-update.
		selfUpdates bool
	}{
		{name: "network container restarted", listed: true, restarts: true, selfUpdates: true},
		{name: "network container failed to restart", listed: true},
		{name: "network container left stopped", listed: true, restarts: true, noRestart: true},
		{name: "network container recreated by Compose", selfUpdates: true},
	}

	for _, rolling := range []bool{true, false} {
		for _, tt := range tests {
			t.Run(fmt.Sprintf("rolling %t, %s", rolling, tt.name), func(t *testing.T) {
				t.Parallel()

				running := containerfixture.WithContainerState(dockerContainer.State{Running: true})

				vpn := modelfixture.Container(containerfixture.WithName("/vpn"), containerfixture.WithID("vpn-id"), running)
				vpn.SetStale(true)

				watchtower := rebound("watchtower", "vpn", running,
					containerfixture.WithLabels(map[string]string{labels.Watchtower: "true"}))

				client := mockRestart.NewMockClient(t)
				client.EXPECT().SnapshotCopyFiles(mock.Anything, mock.Anything).Return(nil).Maybe()
				client.EXPECT().DiscardCopyFiles(mock.Anything).Return().Maybe()

				containers := []*container.Container{watchtower}

				if tt.listed {
					containers = []*container.Container{vpn, watchtower}
				}

				switch {
				case tt.restarts:
					expectEarlyCreate(client, vpn, "new-vpn")
					expectStepAside(client, vpn)
					expectPlaced(client, vpn, "new-vpn")
					client.EXPECT().RemoveContainer(mock.Anything, vpn).Return(nil).Once()

					if !tt.noRestart {
						client.EXPECT().StartContainerByID(mock.Anything, container.ContainerID("new-vpn")).Return(nil).Once()

						if rolling {
							client.EXPECT().WaitForContainerHealthy(mock.Anything, container.ContainerID("new-vpn"), mock.Anything).
								Return(nil).Once()
						}
					}
				case tt.listed:
					// Starting vpn again does nothing because it never stopped.
					client.EXPECT().CreateContainer(mock.Anything, vpn, vpn.ReplacementName()).
						Return(container.ContainerID(""), errors.New("create failed")).Once()
					client.EXPECT().StartContainerByID(mock.Anything, vpn.ID()).Return(nil).Once()
				default:
				}

				if tt.selfUpdates {
					client.EXPECT().
						CreateEphemeralOrchestrator(mock.Anything, watchtower, mock.Anything, mock.Anything, false).
						Return(container.ContainerID("orchestrator-id"), nil).Once()
				}

				err := Run(newTestLogger(t), t.Context(), containers, nil, client,
					updateParams.Params{
						RollingRestart:      rolling,
						EphemeralSelfUpdate: true,
						NoRestart:           tt.noRestart,
						CurrentContainerID:  watchtower.ID(),
					},
					&[]cleanup.RemovedImageInfo{}, &state.Progress{})
				require.NoError(t, err)
			})
		}
	}
}

// TestRun_reboundWatchtowerAfterCancel verifies that in both restart modes a
// canceled update still replaces a rebound Watchtower container whose network
// container Compose replaced, since the running container still joins the
// namespace of the removed instance. Each step of its self-update runs on a
// context the cancellation doesn't end, and the rename has a deadline of its
// own. The strict mock fails on a step with a canceled context.
func TestRun_reboundWatchtowerAfterCancel(t *testing.T) {
	t.Parallel()

	for _, rolling := range []bool{true, false} {
		t.Run(fmt.Sprintf("rolling restart %t", rolling), func(t *testing.T) {
			t.Parallel()

			vpn := modelfixture.Container(containerfixture.WithName("/vpn"), containerfixture.WithID("vpn-id"))
			watchtower := rebound("watchtower", "vpn",
				containerfixture.WithContainerState(dockerContainer.State{Running: true}),
				containerfixture.WithLabels(map[string]string{labels.Watchtower: "true"}))

			client := mockRestart.NewMockClient(t)
			client.EXPECT().RenameContainer(boundedLiveContext, watchtower.ID(), watchtower.OldWatchtowerName()).
				Return(nil).Once()
			client.EXPECT().CreateContainer(liveContext, watchtower, watchtower.Name()).
				Return(container.ContainerID("new-watchtower"), nil).Once()
			client.EXPECT().StartContainerByID(liveContext, container.ContainerID("new-watchtower")).Return(nil).Once()
			client.EXPECT().SetRestartPolicy(liveContext, watchtower.ID(), mock.Anything).Return(nil).Maybe()

			if rolling {
				client.EXPECT().WaitForContainerHealthy(liveContext, container.ContainerID("new-watchtower"), mock.Anything).
					Return(nil).Once()
			}

			ctx, cancel := context.WithCancel(t.Context())
			cancel()

			progress := state.Progress{}
			progress.AddScanned(newTestLogger(t), watchtower, "", updateParams.Params{})

			err := Run(newTestLogger(t), ctx, []*container.Container{watchtower}, []*container.Container{vpn}, client,
				updateParams.Params{RollingRestart: rolling, CurrentContainerID: watchtower.ID()},
				&[]cleanup.RemovedImageInfo{}, &progress)
			require.NoError(t, err)
			assert.Equal(t, container.ContainerID("new-watchtower"), progress.StatusOf(watchtower.ID()).NewContainerID())
		})
	}
}

// TestRun_reboundWatchtowerAfterStopDuringRestart verifies that in both restart
// modes a stop signal that arrives after the replacement of the network
// container vpn starts still lets the rebound Watchtower container self-update,
// since it joins the namespace of the removed vpn container. Each step of the
// self-update runs on a context the stop doesn't end, and the rename has a
// deadline of its own. The strict mock fails on a step with a canceled context.
func TestRun_reboundWatchtowerAfterStopDuringRestart(t *testing.T) {
	t.Parallel()

	for _, rolling := range []bool{true, false} {
		t.Run(fmt.Sprintf("rolling restart %t", rolling), func(t *testing.T) {
			t.Parallel()

			running := containerfixture.WithContainerState(dockerContainer.State{Running: true})

			vpn := modelfixture.Container(containerfixture.WithName("/vpn"), containerfixture.WithID("vpn-id"), running)
			vpn.SetStale(true)

			watchtower := rebound("watchtower", "vpn", running,
				containerfixture.WithLabels(map[string]string{labels.Watchtower: "true"}))

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			stop := func(context.Context, container.ContainerID) error {
				cancel()

				return nil
			}

			client := mockRestart.NewMockClient(t)
			client.EXPECT().SnapshotCopyFiles(mock.Anything, vpn).Return(nil).Once()
			expectEarlyCreate(client, vpn, "new-vpn")
			expectStepAside(client, vpn)
			expectPlaced(client, vpn, "new-vpn")
			client.EXPECT().RemoveContainer(mock.Anything, vpn).Return(nil).Once()

			if rolling {
				client.EXPECT().StartContainerByID(mock.Anything, container.ContainerID("new-vpn")).Return(nil).Once()
				client.EXPECT().WaitForContainerHealthy(mock.Anything, container.ContainerID("new-vpn"), mock.Anything).
					RunAndReturn(func(ctx context.Context, id container.ContainerID, _ time.Duration) error {
						return stop(ctx, id)
					}).Once()
				client.EXPECT().WaitForContainerHealthy(liveContext, container.ContainerID("new-watchtower"), mock.Anything).
					Return(nil).Once()
			} else {
				client.EXPECT().StartContainerByID(mock.Anything, container.ContainerID("new-vpn")).
					RunAndReturn(stop).Once()
			}

			client.EXPECT().RenameContainer(boundedLiveContext, watchtower.ID(), watchtower.OldWatchtowerName()).
				Return(nil).Once()
			client.EXPECT().CreateContainer(liveContext, watchtower, watchtower.Name()).
				Return(container.ContainerID("new-watchtower"), nil).Once()
			client.EXPECT().StartContainerByID(liveContext, container.ContainerID("new-watchtower")).Return(nil).Once()
			client.EXPECT().SetRestartPolicy(liveContext, watchtower.ID(), mock.Anything).Return(nil).Maybe()

			progress := state.Progress{}
			progress.AddScanned(newTestLogger(t), vpn, "sha256:new", updateParams.Params{})
			progress.AddScanned(newTestLogger(t), watchtower, "", updateParams.Params{})

			err := Run(newTestLogger(t), ctx, []*container.Container{vpn, watchtower}, nil, client,
				updateParams.Params{RollingRestart: rolling, CurrentContainerID: watchtower.ID()},
				&[]cleanup.RemovedImageInfo{}, &progress)
			require.NoError(t, err)
			assert.Equal(t, container.ContainerID("new-watchtower"), progress.StatusOf(watchtower.ID()).NewContainerID())
		})
	}
}

// TestRun_skipsSelfUpdateAfterStop verifies that in both restart modes a stop
// signal that arrives while app restarts keeps Watchtower from starting its
// self-update. That holds for the rename and for the orchestrator. The session
// finishes app and reports Watchtower as skipped, without a failure in the
// log. The strict mock fails on any call for the Watchtower container.
func TestRun_skipsSelfUpdateAfterStop(t *testing.T) {
	t.Parallel()

	for _, rolling := range []bool{true, false} {
		for _, ephemeral := range []bool{true, false} {
			t.Run(fmt.Sprintf("rolling %t, ephemeral %t", rolling, ephemeral), func(t *testing.T) {
				t.Parallel()

				running := containerfixture.WithContainerState(dockerContainer.State{Running: true})
				app := modelfixture.Container(containerfixture.WithName("/app"), containerfixture.WithID("app-id"), running)
				watchtower := newWatchtowerContainer()

				containers := []*container.Container{app, watchtower}
				config := updateParams.Params{
					RollingRestart:      rolling,
					EphemeralSelfUpdate: ephemeral,
					CurrentContainerID:  watchtower.ID(),
				}
				progress := state.Progress{}

				for _, c := range containers {
					c.SetStale(true)
					progress.AddScanned(newTestLogger(t), c, "sha256:new", config)
				}

				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()

				client := mockRestart.NewMockClient(t)
				client.EXPECT().SnapshotCopyFiles(mock.Anything, app).Return(nil).Once()
				expectEarlyCreate(client, app, "new-app")
				expectStepAside(client, app)
				expectPlaced(client, app, "new-app")
				client.EXPECT().StartContainerByID(liveContext, container.ContainerID("new-app")).
					RunAndReturn(func(context.Context, container.ContainerID) error {
						cancel()

						return nil
					}).Once()
				client.EXPECT().RemoveContainer(liveContext, app).Return(nil).Once()

				if rolling {
					client.EXPECT().WaitForContainerHealthy(mock.Anything, container.ContainerID("new-app"), mock.Anything).
						Return(nil).Once()
				}

				log, logBuf := logcapture.NewJSON(zerolog.DebugLevel)

				err := Run(log, ctx, containers, nil, client, config, &[]cleanup.RemovedImageInfo{}, &progress)
				require.ErrorIs(t, err, context.Canceled)

				report := progress.Report(newTestLogger(t))
				require.Len(t, report.Updated(), 1)
				assert.Equal(t, "app", report.Updated()[0].Name())
				require.Len(t, report.Skipped(), 1)
				assert.Equal(t, "watchtower", report.Skipped()[0].Name())
				assert.Empty(t, report.Failed())
				assert.NotContains(t, logBuf.String(), logging.ContainerUpdateFailed)
			})
		}
	}
}

// TestRun_memberLimitIsNoEarlyEnd verifies that a network group member that
// runs into the limit of its own copy-file snapshot doesn't count as cut short
// by the session's deadline. The snapshot of torrent, which joins vpn, takes
// longer than its limit and keeps vpn in place. The session's deadline passes
// later, while the replacement of app starts.
func TestRun_memberLimitIsNoEarlyEnd(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		running := containerfixture.WithContainerState(dockerContainer.State{Running: true})
		vpn := modelfixture.Container(containerfixture.WithName("/vpn"), containerfixture.WithID("vpn-id"), running)
		torrent := modelfixture.Container(containerfixture.WithName("/torrent"), containerfixture.WithID("torrent-id"),
			containerfixture.WithNetworkMode("container:vpn"), running)
		app := modelfixture.Container(containerfixture.WithName("/app"), containerfixture.WithID("app-id"), running)

		vpn.SetStale(true)
		torrent.SetRebinding(true)
		app.SetStale(true)

		log := newTestLogger(t)
		progress := state.Progress{}

		for _, c := range []*container.Container{vpn, app} {
			progress.AddScanned(log, c, "sha256:new", updateParams.Params{})
		}

		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Minute)
		defer cancel()

		client := mockRestart.NewMockClient(t)
		client.EXPECT().SnapshotCopyFiles(mock.Anything, app).Return(nil).Once()
		client.EXPECT().SnapshotCopyFiles(mock.Anything, vpn).Return(nil).Once()
		client.EXPECT().SnapshotCopyFiles(mock.Anything, torrent).
			RunAndReturn(func(snapshotCtx context.Context, _ *container.Container) error {
				<-snapshotCtx.Done()

				return snapshotCtx.Err()
			}).Once()
		expectEarlyCreate(client, app, "new-app")
		expectStepAside(client, app)
		expectEarlyCreate(client, vpn, "new-vpn")
		expectReplacementRemoved(client, "new-vpn")
		client.EXPECT().StartContainerByID(mock.Anything, torrent.ID()).Return(nil).Once()
		expectPlaced(client, app, "new-app")
		client.EXPECT().StartContainerByID(mock.Anything, container.ContainerID("new-app")).
			RunAndReturn(func(context.Context, container.ContainerID) error {
				<-ctx.Done()

				return nil
			}).Once()
		client.EXPECT().RemoveContainer(mock.Anything, app).Return(nil).Once()

		err := Run(log, ctx, []*container.Container{vpn, torrent, app}, nil, client, updateParams.Params{},
			&[]cleanup.RemovedImageInfo{}, &progress)
		require.NoError(t, err)

		report := progress.Report(log)
		require.Len(t, report.Updated(), 1)
		assert.Equal(t, app.ID(), report.Updated()[0].ID())
		require.Len(t, report.Failed(), 1)
		assert.Equal(t, vpn.ID(), report.Failed()[0].ID())
	})
}

// TestRun_skipsSelfUpdateAfterStopDuringSpan verifies that a stop signal that
// arrives once a rolling restart has begun Watchtower's span keeps the
// self-update from starting. The cases stop the update before the span's stop
// phase and during it. The strict mock fails on any client call.
func TestRun_skipsSelfUpdateAfterStopDuringSpan(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		// stopAt is the log message that the stop signal arrives with.
		stopAt    string
		ephemeral bool
	}{
		{name: "before the stop phase, rename", stopAt: "Marked container for update"},
		{name: "before the stop phase, orchestrator", stopAt: "Marked container for update", ephemeral: true},
		{name: "during the stop phase, rename", stopAt: "Skipping Watchtower container"},
		{name: "during the stop phase, orchestrator", stopAt: "Skipping Watchtower container", ephemeral: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			watchtower := newWatchtowerContainer()
			watchtower.SetStale(true)

			config := updateParams.Params{
				RollingRestart:      true,
				EphemeralSelfUpdate: tt.ephemeral,
				CurrentContainerID:  watchtower.ID(),
			}
			progress := state.Progress{}
			progress.AddScanned(newTestLogger(t), watchtower, "sha256:new", config)

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			log := newTestLogger(t).Hook(zerolog.HookFunc(func(_ *zerolog.Event, _ zerolog.Level, message string) {
				if message == tt.stopAt {
					cancel()
				}
			}))

			err := Run(&log, ctx, []*container.Container{watchtower}, nil, mockRestart.NewMockClient(t), config,
				&[]cleanup.RemovedImageInfo{}, &progress)
			require.ErrorIs(t, err, context.Canceled)

			report := progress.Report(newTestLogger(t))
			require.Len(t, report.Skipped(), 1)
			assert.Equal(t, "watchtower", report.Skipped()[0].Name())
			assert.Empty(t, report.Updated())
			assert.Empty(t, report.Failed())
		})
	}
}

// TestRun_rollingMonitoredNetworkDependent verifies that a rolling restart
// stops a monitored container that joins a recreated container's network
// before that container stops. Watchtower then recreates both in order and
// waits for each health check before it removes the old containers, the
// monitored container first.
func TestRun_rollingMonitoredNetworkDependent(t *testing.T) {
	t.Parallel()

	vpn := modelfixture.Container(
		containerfixture.WithName("/vpn"),
		containerfixture.WithID("vpn-id"),
		containerfixture.WithContainerState(dockerContainer.State{Running: true}),
	)
	vpn.SetStale(true)

	app := modelfixture.Container(
		containerfixture.WithName("/app"),
		containerfixture.WithID("app-id"),
		containerfixture.WithNetworkMode("container:vpn"),
		containerfixture.WithContainerState(dockerContainer.State{Running: true}),
	)
	app.SetLinkedToRestarting(true)

	client := mockRestart.NewMockClient(t)
	client.EXPECT().SnapshotCopyFiles(mock.Anything, mock.Anything).Return(nil)

	mock.InOrder(slices.Concat(
		expectStepAside(client, app),
		[]*mock.Call{expectEarlyCreate(client, vpn, "new-vpn")},
		expectStepAside(client, vpn),
		[]*mock.Call{
			expectPlaced(client, vpn, "new-vpn"),
			client.EXPECT().StartContainerByID(mock.Anything, container.ContainerID("new-vpn")).Return(nil).Once(),
			client.EXPECT().WaitForContainerHealthy(mock.Anything, container.ContainerID("new-vpn"), mock.Anything).Return(nil).Once(),
			client.EXPECT().CreateContainer(mock.Anything, app, "app").Return(container.ContainerID("new-app"), nil).Once(),
			client.EXPECT().StartContainerByID(mock.Anything, container.ContainerID("new-app")).Return(nil).Once(),
			client.EXPECT().WaitForContainerHealthy(mock.Anything, container.ContainerID("new-app"), mock.Anything).Return(nil).Once(),
			client.EXPECT().RemoveContainer(mock.Anything, app).Return(nil).Once(),
			client.EXPECT().RemoveContainer(mock.Anything, vpn).Return(nil).Once(),
		},
	)...)

	err := Run(newTestLogger(t), t.Context(), []*container.Container{vpn, app}, nil, client,
		updateParams.Params{RollingRestart: true}, &[]cleanup.RemovedImageInfo{}, &state.Progress{})
	require.NoError(t, err)
}

// TestPerformRollingRestart_spanKeepsGroupReplacement verifies that in a
// rolling restart, a group placed between a monitored container and the
// container whose network it joins still gets a replacement of its own. The
// monitored container stops first. The replacement for `db` fails to create
// while `db` still runs, which leaves `db` and `observer`, the container that
// joins `db`, in place. Watchtower then replaces `vpn` and recreates `app`
// against it. It removes the old `app` and `vpn` after their replacements
// start.
func TestPerformRollingRestart_spanKeepsGroupReplacement(t *testing.T) {
	t.Parallel()

	running := containerfixture.WithContainerState(dockerContainer.State{Running: true})

	vpn := modelfixture.Container(containerfixture.WithName("/vpn"), containerfixture.WithID("vpn-id"), running)
	vpn.SetStale(true)

	db := modelfixture.Container(containerfixture.WithName("/db"), containerfixture.WithID("db-id"), running)
	db.SetStale(true)

	observer := rebound("observer", "db", running)

	app := modelfixture.Container(containerfixture.WithName("/app"), containerfixture.WithID("app-id"),
		containerfixture.WithNetworkMode("container:vpn"), running)
	app.SetLinkedToRestarting(true)

	createErr := errors.New("create failed")

	// The strict mock fails on a stop of observer or db.
	client := mockRestart.NewMockClient(t)
	client.EXPECT().SnapshotCopyFiles(mock.Anything, mock.Anything).Return(nil)
	client.EXPECT().WaitForContainerHealthy(mock.Anything, mock.Anything, mock.Anything).Return(nil)

	mock.InOrder(slices.Concat(
		expectStepAside(client, app),
		[]*mock.Call{
			client.EXPECT().CreateContainer(mock.Anything, db, db.ReplacementName()).Return(container.ContainerID(""), createErr).Once(),
			expectEarlyCreate(client, vpn, "new-vpn"),
		},
		expectStepAside(client, vpn),
		[]*mock.Call{
			expectPlaced(client, vpn, "new-vpn"),
			client.EXPECT().StartContainerByID(mock.Anything, container.ContainerID("new-vpn")).Return(nil).Once(),
			client.EXPECT().CreateContainer(mock.Anything, app, "app").Return(container.ContainerID("new-app"), nil).Once(),
			client.EXPECT().StartContainerByID(mock.Anything, container.ContainerID("new-app")).Return(nil).Once(),
			client.EXPECT().RemoveContainer(mock.Anything, app).Return(nil).Once(),
			client.EXPECT().RemoveContainer(mock.Anything, vpn).Return(nil).Once(),
		},
	)...)

	failed := performRollingRestart(newTestLogger(t), t.Context(),
		[]*container.Container{vpn, db, observer, app}, map[container.ContainerID]struct{}{}, client,
		updateParams.Params{RollingRestart: true}, &[]cleanup.RemovedImageInfo{}, nil)

	require.ErrorIs(t, failed[db.ID()], createErr)
	assert.True(t, isSkip(failed[observer.ID()]))
	assert.NotContains(t, failed, vpn.ID())
	assert.NotContains(t, failed, app.ID())
}

// TestStopOne_failedStop verifies that Watchtower starts a running container
// again when its stop fails, since nothing recreates it, and removes the
// replacement it created while the container still ran. The cases cover the
// containers that Watchtower does not start:
//   - a container that was not running
//   - a container that no longer exists
//   - a container that joins another member of its group, which the group
//     starts itself
//
// The strict mock fails on any start the case does not expect.
func TestStopOne_failedStop(t *testing.T) {
	t.Parallel()

	errStop := errors.New("failed to stop container: device or resource busy")
	errStart := errors.New("failed to start container")

	vpn := modelfixture.Container(containerfixture.WithName("/vpn"), containerfixture.WithID("vpn-id"))

	tests := []struct {
		name     string
		running  bool
		joins    bool
		stopErr  error
		startErr error
		starts   bool
		wantErrs []error
		wantSkip bool
	}{
		{
			name:     "running container is started again",
			running:  true,
			stopErr:  errStop,
			starts:   true,
			wantErrs: []error{errStop},
		},
		{
			name:     "a failed start is reported with the stop",
			running:  true,
			stopErr:  errStop,
			startErr: errStart,
			starts:   true,
			wantErrs: []error{errStop, errStart},
		},
		{
			name:     "stopped container stays stopped",
			running:  false,
			stopErr:  errStop,
			wantErrs: []error{errStop},
		},
		{
			name:     "member joining another member waits for its group",
			running:  true,
			joins:    true,
			stopErr:  errStop,
			wantErrs: []error{errStop},
		},
		{
			name:     "missing container is skipped without a start",
			running:  true,
			stopErr:  cerrdefs.ErrNotFound,
			wantErrs: []error{errContainerGone, cerrdefs.ErrNotFound},
			wantSkip: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			updates := []containerfixture.Update{
				containerfixture.WithName("/app"),
				containerfixture.WithID("app-id"),
				containerfixture.WithContainerState(dockerContainer.State{Running: tt.running}),
			}
			if tt.joins {
				updates = append(updates, containerfixture.WithNetworkMode("container:vpn"))
			}

			c := modelfixture.Container(updates...)
			c.SetStale(true)

			group := []*container.Container{c}
			if tt.joins {
				group = []*container.Container{vpn, c}
			}

			unstarted := modelfixture.Container(containerfixture.WithID("new-app"))

			client := mockRestart.NewMockClient(t)
			client.EXPECT().SnapshotCopyFiles(mock.Anything, c).Return(nil).Once()
			expectEarlyCreate(client, c, "new-app")
			client.EXPECT().StopContainer(mock.Anything, c, mock.Anything).Return(tt.stopErr).Once()
			client.EXPECT().GetContainer(mock.Anything, container.ContainerID("new-app")).Return(unstarted, nil).Once()
			client.EXPECT().StopAndRemoveContainer(mock.Anything, unstarted, mock.Anything).Return(nil).Once()
			client.EXPECT().DiscardCopyFiles(c.ID()).Once()

			if tt.starts {
				client.EXPECT().StartContainerByID(mock.Anything, c.ID()).Return(tt.startErr).Once()
			}

			failed := map[container.ContainerID]error{}
			stepped := map[container.ContainerID]*containerReplacement{}

			err := stopOne(newTestLogger(t), t.Context(), group, c, group, client,
				updateParams.Params{}, failed, stepped)
			assert.Empty(t, stepped)
			require.Equal(t, err, failed[c.ID()])

			for _, want := range tt.wantErrs {
				require.ErrorIs(t, err, want)
			}

			assert.Equal(t, tt.wantSkip, isSkip(err))
		})
	}
}

// Test_needingReplaced verifies which containers need a replaced container:
// one that joins the replaced container's network namespace, and one with a
// legacy link to that first container. The result leaves out a container that
// doesn't depend on a replaced one, and it's empty when the session replaced
// none.
func Test_needingReplaced(t *testing.T) {
	t.Parallel()

	vpn := modelfixture.Container(containerfixture.WithName("/vpn"), containerfixture.WithID("vpn-id"))
	torrent := modelfixture.Container(
		containerfixture.WithName("/torrent"),
		containerfixture.WithID("torrent-id"),
		containerfixture.WithNetworkMode("container:vpn"),
	)
	indexer := modelfixture.Container(
		containerfixture.WithName("/indexer"),
		containerfixture.WithID("indexer-id"),
		containerfixture.WithLinks([]string{"/torrent:/indexer/torrent"}),
	)
	web := modelfixture.Container(containerfixture.WithName("/web"), containerfixture.WithID("web-id"))

	containers := []*container.Container{indexer, web, torrent}

	assert.Empty(t, needingReplaced(containers, nil))
	assert.Equal(t, map[container.ContainerID]struct{}{
		torrent.ID(): {},
		indexer.ID(): {},
	}, needingReplaced(containers, []*container.Container{vpn}))
}
