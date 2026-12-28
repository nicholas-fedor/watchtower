package restart

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	cerrdefs "github.com/containerd/errdefs"
	dockerContainer "github.com/moby/moby/api/types/container"
	dockerImage "github.com/moby/moby/api/types/image"

	"github.com/nicholas-fedor/watchtower/internal/container"
	"github.com/nicholas-fedor/watchtower/internal/container/labels"
	"github.com/nicholas-fedor/watchtower/internal/container/provenance"
	"github.com/nicholas-fedor/watchtower/internal/observability/logging"
	"github.com/nicholas-fedor/watchtower/internal/testutil/containerfixture"
	"github.com/nicholas-fedor/watchtower/internal/testutil/logcapture"
	"github.com/nicholas-fedor/watchtower/internal/testutil/modelfixture"
	"github.com/nicholas-fedor/watchtower/internal/update/cleanup"
	updateParams "github.com/nicholas-fedor/watchtower/internal/update/params"
	mockRestart "github.com/nicholas-fedor/watchtower/internal/update/restart/mocks"
)

// expectEarlyCreate expects the create of a container's replacement while the
// container still has its name.
//
// Parameters:
//   - client: The client mock.
//   - c: The container to replace.
//   - newID: The replacement's ID.
//
// Returns:
//   - *mock.Call: The expected create.
func expectEarlyCreate(client *mockRestart.MockClient, c *container.Container, newID container.ContainerID) *mock.Call {
	return client.EXPECT().CreateContainer(mock.Anything, c, c.ReplacementName()).Return(newID, nil).Once()
}

// expectStepAside expects a container's stop and its rename to its temporary
// name, both on a context that is not canceled.
//
// Parameters:
//   - client: The client mock.
//   - c: The container that steps aside.
//
// Returns:
//   - []*mock.Call: The expected stop and rename, in order.
func expectStepAside(client *mockRestart.MockClient, c *container.Container) []*mock.Call {
	return []*mock.Call{
		client.EXPECT().StopContainer(liveContext, c, mock.Anything).Return(nil).Once(),
		client.EXPECT().RenameContainer(liveContext, c.ID(), c.ReplacedName()).Return(nil).Once(),
	}
}

// expectPlaced expects a replacement created before the stop to take the
// name of the container it replaces.
//
// Parameters:
//   - client: The client mock.
//   - c: The container that stepped aside.
//   - newID: The replacement's ID.
//
// Returns:
//   - *mock.Call: The expected rename.
func expectPlaced(client *mockRestart.MockClient, c *container.Container, newID container.ContainerID) *mock.Call {
	return client.EXPECT().RenameContainer(liveContext, newID, c.Name()).Return(nil).Once()
}

// expectReplacementRemoved expects the removal of a failed replacement, which
// Watchtower inspects before it stops and removes it.
//
// Parameters:
//   - client: The client mock.
//   - newID: The replacement's ID.
//
// Returns:
//   - []*mock.Call: The expected inspect and removal, in order.
func expectReplacementRemoved(client *mockRestart.MockClient, newID container.ContainerID) []*mock.Call {
	failedNew := modelfixture.Container(containerfixture.WithID(string(newID)))

	return []*mock.Call{
		client.EXPECT().GetContainer(liveContext, newID).Return(failedNew, nil).Once(),
		client.EXPECT().StopAndRemoveContainer(liveContext, failedNew, mock.Anything).Return(nil).Once(),
	}
}

// replacementIDs returns the replacement ID of each container that stepped
// aside, with an empty ID for a container whose replacement Watchtower
// creates later.
//
// Parameters:
//   - stepped: The replacements of the containers that stepped aside.
//
// Returns:
//   - map[container.ContainerID]container.ContainerID: Each container's
//     replacement ID.
func replacementIDs(stepped map[container.ContainerID]*containerReplacement) map[container.ContainerID]container.ContainerID {
	ids := make(map[container.ContainerID]container.ContainerID, len(stepped))
	for id, r := range stepped {
		ids[id] = r.newID
	}

	return ids
}

// steppedAside returns the replacement of a running app container that
// stopped and stepped aside, with the replacement named newID already
// created.
//
// Parameters:
//   - t: The test.
//   - client: The client mock, which expects the stop and the rename.
//   - updates: Changes to the app container.
//
// Returns:
//   - *containerReplacement: The replacement.
func steppedAside(
	t *testing.T,
	client *mockRestart.MockClient,
	newID container.ContainerID,
	updates ...containerfixture.Update,
) *containerReplacement {
	t.Helper()

	source := modelfixture.Container(append([]containerfixture.Update{
		containerfixture.WithName("/app"),
		containerfixture.WithID("app-id"),
		containerfixture.WithContainerState(dockerContainer.State{Running: true}),
	}, updates...)...)

	r := newContainerReplacement(source, nil, nil)
	expectStepAside(client, source)

	require.NoError(t, r.stepAside(newTestLogger(t), t.Context(), client, updateParams.Params{}))

	r.newID = newID

	return r
}

// newAutoRemoveSource returns a running container with AutoRemove, which the
// daemon removes when it stops.
//
// Returns:
//   - *container.Container: The container.
func newAutoRemoveSource() *container.Container {
	return modelfixture.Container(
		containerfixture.WithContainerState(dockerContainer.State{Running: true}),
		containerfixture.WithAutoRemove(true),
	)
}

// TestCreatesEarly verifies which replacements Watchtower creates while
// their container still runs. A replacement waits for the replacement of a
// container recreated before it when it refers to that container through the
// network container, a legacy link or volumes-from, but not when it refers to
// an unchanged container or to one recreated after it.
func TestCreatesEarly(t *testing.T) {
	t.Parallel()

	recreated := modelfixture.Container(containerfixture.WithName("/db"), containerfixture.WithID("db-id"))
	recreated.SetStale(true)

	kept := modelfixture.Container(containerfixture.WithName("/db"), containerfixture.WithID("db-id"))

	tests := []struct {
		name   string
		update containerfixture.Update
		before []*container.Container
		want   bool
	}{
		{name: "names nothing", update: containerfixture.WithName("/app"), before: []*container.Container{recreated}, want: true},
		{name: "joins a recreated container", update: containerfixture.WithNetworkMode("container:db"), before: []*container.Container{recreated}},
		{name: "links to a recreated container", update: containerfixture.WithLinks([]string{"/db:/app/db"}), before: []*container.Container{recreated}},
		{name: "takes volumes from a recreated container", update: containerfixture.WithVolumesFrom([]string{"db"}), before: []*container.Container{recreated}},
		{name: "joins a recreated container by ID", update: containerfixture.WithNetworkMode("container:db-id"), before: []*container.Container{recreated}},
		{name: "takes read-only volumes from a recreated container", update: containerfixture.WithVolumesFrom([]string{"db:ro"}), before: []*container.Container{recreated}},
		{name: "takes read-only volumes from a container left as it is", update: containerfixture.WithVolumesFrom([]string{"db:ro"}), before: []*container.Container{kept}, want: true},
		{name: "joins a container left as it is", update: containerfixture.WithNetworkMode("container:db"), before: []*container.Container{kept}, want: true},
		{name: "joins a container not before it", update: containerfixture.WithNetworkMode("container:db"), want: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			c := modelfixture.Container(containerfixture.WithName("/app"), containerfixture.WithID("app-id"), tt.update)

			assert.Equal(t, tt.want, createsEarly(c, append(slices.Clone(tt.before), c)))
		})
	}
}

// TestReplacement_stepAsideAutoRemove verifies that Watchtower stops and
// removes a running container with the AutoRemove option rather than
// renaming it, since Docker deletes it when it stops. A replacement created
// before the stop then takes its name. When that rename fails, Watchtower
// keeps the replacement because no other copy of the container's
// configuration exists. After a failed stop, the replacement takes the name
// when Docker deleted the container anyway, also when the stop used up its
// time limit, so the containers that join it have a container to join again.
// Watchtower removes the replacement when the container still exists, and
// keeps it under its temporary name when Docker may still be removing the
// container. A container gone before the stop, such as a one-off job that
// ended, counts as a skip, and Watchtower removes its replacement. The strict mock fails on any
// other removal of the replacement.
func TestReplacement_stepAsideAutoRemove(t *testing.T) {
	t.Parallel()

	renameErr := errors.New("rename failed")

	for _, placeErr := range []error{nil, renameErr} {
		t.Run(fmt.Sprint(placeErr), func(t *testing.T) {
			t.Parallel()

			source := modelfixture.Container(
				containerfixture.WithName("/app"),
				containerfixture.WithID("app-id"),
				containerfixture.WithContainerState(dockerContainer.State{Running: true}),
				containerfixture.WithAutoRemove(true),
			)

			client := mockRestart.NewMockClient(t)
			mock.InOrder(
				client.EXPECT().StopAndRemoveContainer(liveContext, source, mock.Anything).Return(nil).Once(),
				client.EXPECT().RenameContainer(liveContext, container.ContainerID("new-app"), "app").Return(placeErr).Once(),
			)

			r := newContainerReplacement(source, nil, nil)
			r.newID = "new-app"
			err := r.stepAside(newTestLogger(t), t.Context(), client, updateParams.Params{})

			require.ErrorIs(t, err, placeErr)
			assert.False(t, r.aside.HasTemporaryName())
			assert.Equal(t, container.ContainerID("new-app"), r.newID)
		})
	}

	t.Run("failed stop of a container Docker deleted places the replacement", func(t *testing.T) {
		t.Parallel()

		source := newAutoRemoveSource()

		client := mockRestart.NewMockClient(t)
		mock.InOrder(
			client.EXPECT().StopAndRemoveContainer(liveContext, source, mock.Anything).Return(errors.New("removal failed")).Once(),
			client.EXPECT().GetContainer(liveContext, source.ID()).Return(nil, cerrdefs.ErrNotFound).Once(),
			client.EXPECT().RenameContainer(liveContext, container.ContainerID("new-app"), source.Name()).Return(nil).Once(),
		)

		r := newContainerReplacement(source, nil, nil)
		r.newID = "new-app"

		require.NoError(t, r.stepAside(newTestLogger(t), t.Context(), client, updateParams.Params{}))
		assert.Equal(t, container.ContainerID("new-app"), r.newID)
	})

	t.Run("stop that ran out of time still finds a container Docker deleted", func(t *testing.T) {
		t.Parallel()

		synctest.Test(t, func(t *testing.T) {
			source := newAutoRemoveSource()

			client := mockRestart.NewMockClient(t)
			mock.InOrder(
				client.EXPECT().StopAndRemoveContainer(mock.Anything, source, mock.Anything).
					RunAndReturn(func(ctx context.Context, _ *container.Container, _ time.Duration) error {
						<-ctx.Done()

						return ctx.Err()
					}).Once(),
				client.EXPECT().GetContainer(liveContext, source.ID()).Return(nil, cerrdefs.ErrNotFound).Once(),
				client.EXPECT().RenameContainer(liveContext, container.ContainerID("new-app"), source.Name()).Return(nil).Once(),
			)

			r := newContainerReplacement(source, nil, nil)
			r.newID = "new-app"

			require.NoError(t, r.stepAside(newTestLogger(t), t.Context(), client, updateParams.Params{}))
			assert.Equal(t, container.ContainerID("new-app"), r.newID)
		})
	})

	t.Run("failed stop of a container that still exists drops the replacement", func(t *testing.T) {
		t.Parallel()

		source := newAutoRemoveSource()
		stopErr := errors.New("removal failed")
		unstarted := modelfixture.Container(containerfixture.WithID("new-app"))

		client := mockRestart.NewMockClient(t)
		mock.InOrder(
			client.EXPECT().StopAndRemoveContainer(liveContext, source, mock.Anything).Return(stopErr).Once(),
			client.EXPECT().GetContainer(liveContext, source.ID()).Return(source, nil).Once(),
			client.EXPECT().GetContainer(liveContext, container.ContainerID("new-app")).Return(unstarted, nil).Once(),
			client.EXPECT().StopAndRemoveContainer(liveContext, unstarted, mock.Anything).Return(nil).Once(),
			client.EXPECT().DiscardCopyFiles(source.ID()).Return().Once(),
		)

		r := newContainerReplacement(source, nil, nil)
		r.newID = "new-app"

		require.ErrorIs(t, r.stepAside(newTestLogger(t), t.Context(), client, updateParams.Params{}), stopErr)
		assert.Empty(t, r.newID)
	})

	t.Run("container gone before the stop is skipped", func(t *testing.T) {
		t.Parallel()

		source := newAutoRemoveSource()
		unstarted := modelfixture.Container(containerfixture.WithID("new-app"))

		client := mockRestart.NewMockClient(t)
		mock.InOrder(
			client.EXPECT().StopAndRemoveContainer(liveContext, source, mock.Anything).Return(cerrdefs.ErrNotFound).Once(),
			client.EXPECT().GetContainer(liveContext, container.ContainerID("new-app")).Return(unstarted, nil).Once(),
			client.EXPECT().StopAndRemoveContainer(liveContext, unstarted, mock.Anything).Return(nil).Once(),
			client.EXPECT().DiscardCopyFiles(source.ID()).Return().Once(),
		)

		r := newContainerReplacement(source, nil, nil)
		r.newID = "new-app"

		err := r.stepAside(newTestLogger(t), t.Context(), client, updateParams.Params{})

		require.ErrorIs(t, err, errContainerGone)
		assert.True(t, isSkip(err))
		assert.Empty(t, r.newID)
	})

	// A container Docker is still removing, or one Watchtower cannot inspect,
	// may disappear once Docker finishes. Its replacement stays.
	for _, tt := range []struct {
		name       string
		current    *container.Container
		inspectErr error
	}{
		{
			name: "being removed",
			current: modelfixture.Container(containerfixture.WithContainerState(dockerContainer.State{
				Status: dockerContainer.StateRemoving,
			})),
		},
		{name: "dead", current: modelfixture.Container(containerfixture.WithContainerState(dockerContainer.State{
			Status: dockerContainer.StateDead, Dead: true,
		}))},
		{name: "inspect failed", inspectErr: errors.New("inspect timed out")},
	} {
		t.Run("failed stop of a container "+tt.name+" keeps the replacement", func(t *testing.T) {
			t.Parallel()

			source := newAutoRemoveSource()
			stopErr := errors.New("removal failed")

			client := mockRestart.NewMockClient(t)
			mock.InOrder(
				client.EXPECT().StopAndRemoveContainer(liveContext, source, mock.Anything).Return(stopErr).Once(),
				client.EXPECT().GetContainer(liveContext, source.ID()).Return(tt.current, tt.inspectErr).Once(),
				client.EXPECT().DiscardCopyFiles(source.ID()).Return().Once(),
			)

			r := newContainerReplacement(source, nil, nil)
			r.newID = "new-app"

			err := r.stepAside(newTestLogger(t), t.Context(), client, updateParams.Params{})

			require.ErrorIs(t, err, errReplacementKept)
			require.ErrorIs(t, err, stopErr)
			assert.False(t, isSkip(err))
			assert.Equal(t, container.ContainerID("new-app"), r.newID)
		})
	}
}

// TestReplacement_restore verifies that Watchtower removes a failed
// replacement, after which the container it replaces takes its name back and
// starts again if it ran before the update. A container that had stopped
// before the update remains stopped. When the rename back fails, the
// container still starts under its temporary name and the error reports that
// Watchtower could not restore it, and the containers that join its network
// then join it by ID. A container the daemon removed when it stopped, or one
// Watchtower released before its replacement took over, leaves the
// replacement in place.
func TestReplacement_restore(t *testing.T) {
	t.Parallel()

	cause := errors.New("start failed")
	renameErr := errors.New("rename failed")
	startErr := errors.New("start of the container failed")

	tests := []struct {
		name string
		// stopped makes the container one that was not running.
		stopped bool
		// renameErr fails the rename back.
		renameErr error
		// startErr fails the container's start.
		startErr error
		// wantErrs lists the errors the result wraps.
		wantErrs []error
		// wantNotRestored reports whether the result says the container was
		// not restored.
		wantNotRestored bool
	}{
		{name: "running container starts again", wantErrs: []error{cause}},
		{name: "stopped container stays stopped", stopped: true, wantErrs: []error{cause}},
		{
			name:            "failed rename back still starts the container",
			renameErr:       renameErr,
			wantErrs:        []error{cause, renameErr},
			wantNotRestored: true,
		},
		{
			name:            "failed start is reported",
			startErr:        startErr,
			wantErrs:        []error{cause, startErr},
			wantNotRestored: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			client := mockRestart.NewMockClient(t)
			r := steppedAside(t, client, "new-app",
				containerfixture.WithContainerState(dockerContainer.State{Running: !tt.stopped}))

			calls := append(expectReplacementRemoved(client, "new-app"),
				client.EXPECT().RenameContainer(liveContext, r.source.ID(), "app").Return(tt.renameErr).Once())

			if !tt.stopped {
				calls = append(calls, client.EXPECT().StartContainerByID(liveContext, r.source.ID()).Return(tt.startErr).Once())
			}

			mock.InOrder(calls...)

			ctx, cancel := context.WithCancel(t.Context())
			cancel()

			err := r.restore(newTestLogger(t), ctx, client, updateParams.Params{}, cause)

			for _, want := range tt.wantErrs {
				require.ErrorIs(t, err, want)
			}

			assert.Equal(t, tt.wantNotRestored, errors.Is(err, errNotRestored))
			assert.Empty(t, r.newID)
		})
	}

	t.Run("failed rename back makes network dependents join the container by ID", func(t *testing.T) {
		t.Parallel()

		client := mockRestart.NewMockClient(t)
		r := steppedAside(t, client, "")

		sidecar := modelfixture.Container(containerfixture.WithName("/sidecar"), containerfixture.WithNetworkMode("container:app"))
		other := modelfixture.Container(containerfixture.WithName("/web"), containerfixture.WithNetworkMode("container:db"))
		r.containers = []*container.Container{r.source, sidecar, other}

		client.EXPECT().RenameContainer(liveContext, r.source.ID(), "app").Return(renameErr).Once()
		client.EXPECT().StartContainerByID(liveContext, r.source.ID()).Return(nil).Once()

		err := r.restore(newTestLogger(t), t.Context(), client, updateParams.Params{}, cause)

		require.ErrorIs(t, err, errNotRestored)
		assert.Equal(t, string(r.source.ID()), sidecar.NetworkContainer())
		assert.Equal(t, "db", other.NetworkContainer())
	})

	t.Run("container the daemon removed keeps the replacement", func(t *testing.T) {
		t.Parallel()

		r := newContainerReplacement(newAutoRemoveSource(), nil, nil)
		r.newID = "new-app"

		err := r.restore(newTestLogger(t), t.Context(), mockRestart.NewMockClient(t), updateParams.Params{}, cause)

		require.ErrorIs(t, err, cause)
		assert.Equal(t, container.ContainerID("new-app"), r.newID)
	})

	t.Run("container Watchtower released keeps the replacement", func(t *testing.T) {
		t.Parallel()

		client := mockRestart.NewMockClient(t)
		r := steppedAside(t, client, "new-app")

		client.EXPECT().RemoveContainer(liveContext, r.source).Return(nil).Once()
		r.release(newTestLogger(t), t.Context(), client, updateParams.Params{})

		err := r.restore(newTestLogger(t), t.Context(), client, updateParams.Params{}, cause)

		require.ErrorIs(t, err, cause)
		assert.Equal(t, container.ContainerID("new-app"), r.newID)
		assert.False(t, r.aside.HasTemporaryName())
	})
}

// TestReplacement_restoreDependent verifies how Watchtower undoes the failed
// replacement of a container that joins the network of another container or
// has a legacy link to it. When the other container's replacement took over,
// Docker keeps the old dependent bound to the other container's old copy,
// which Watchtower removes. Watchtower then removes the failed replacement,
// stores the dependent's copy files again and recreates it from its running
// image against the replacement, starting it when it ran. The dependent keeps
// its temporary name for the restart's removal. When the snapshot, the
// recreation or its start fails, or Watchtower restored the other container
// instead, it restores the dependent as it restores any container. Docker
// copies the mounts of a volumes-from source when it creates a container, so
// Watchtower restores a container that takes nothing but volumes from the
// other one.
func TestReplacement_restoreDependent(t *testing.T) {
	t.Parallel()

	cause := errors.New("start failed")
	createErr := errors.New("create failed")

	// A container depends on the provider by joining its network or through a
	// legacy link.
	joinsVPN := containerfixture.WithNetworkMode("container:vpn")
	linksVPN := containerfixture.WithLinks([]string{"/vpn:/app/vpn"})

	// setup returns the replacement of a container that stepped aside and
	// depends on the provider through the dependency passed in. The ID passed
	// in names the provider's replacement, and an empty ID means Watchtower
	// restored the provider.
	setup := func(
		t *testing.T,
		client *mockRestart.MockClient,
		dependency containerfixture.Update,
		running bool,
		joinedReplacement container.ContainerID,
	) *containerReplacement {
		t.Helper()

		r := steppedAside(t, client, "new-app",
			dependency,
			containerfixture.WithContainerState(dockerContainer.State{Running: running}))

		vpn := modelfixture.Container(containerfixture.WithName("/vpn"), containerfixture.WithID("vpn-id"))
		provider := newContainerReplacement(vpn, nil, nil)
		provider.newID = joinedReplacement

		r.stepped = map[container.ContainerID]*containerReplacement{vpn.ID(): provider, r.source.ID(): r}

		return r
	}

	rebinds := []struct {
		name       string
		dependency containerfixture.Update
		running    bool
	}{
		{name: "a running network dependent", dependency: joinsVPN, running: true},
		{name: "a stopped network dependent", dependency: joinsVPN},
		{name: "a running legacy-link dependent", dependency: linksVPN, running: true},
		{name: "a stopped legacy-link dependent", dependency: linksVPN},
	}

	for _, tt := range rebinds {
		t.Run("rebinds "+tt.name+" to the replacement", func(t *testing.T) {
			t.Parallel()

			client := mockRestart.NewMockClient(t)
			r := setup(t, client, tt.dependency, tt.running, "new-vpn")

			calls := slices.Concat(expectReplacementRemoved(client, "new-app"), []*mock.Call{
				client.EXPECT().SnapshotCopyFiles(liveContext, r.source).Return(nil).Once(),
				client.EXPECT().CreateContainer(liveContext, r.source, "app").Return("rebound-app", nil).Once(),
			})
			if tt.running {
				calls = append(calls, client.EXPECT().StartContainerByID(liveContext, container.ContainerID("rebound-app")).Return(nil).Once())
			}

			mock.InOrder(calls...)

			ctx, cancel := context.WithCancel(t.Context())
			cancel()

			err := r.restore(newTestLogger(t), ctx, client, updateParams.Params{}, cause)

			require.ErrorIs(t, err, cause)
			require.ErrorIs(t, err, errRebound)
			require.NotErrorIs(t, err, errNotRestored)
			assert.Equal(t, container.ContainerID("rebound-app"), r.newID)
			assert.True(t, r.aside.HasTemporaryName())
			assert.True(t, r.source.RestartsForAnother())
		})
	}

	// The recreated container runs the old image. That image was not built from
	// the commit of a failed Git update. After a failed registry update, the
	// container needs to stay without Git labels to get later registry updates.
	stamps := []struct {
		name string
		// commit is the commit of the update, empty for a registry image.
		commit string
		want   map[string]string
	}{
		{name: "Git build", commit: "new-commit", want: map[string]string{labels.GitLastCommit: "old-commit"}},
		{name: "registry image", commit: "", want: map[string]string{}},
	}

	for _, tt := range stamps {
		t.Run("drops the labels and image name of a failed update to a "+tt.name, func(t *testing.T) {
			t.Parallel()

			dependency := func(inspect *dockerContainer.InspectResponse, image *dockerImage.InspectResponse) {
				joinsVPN(inspect, image)
				containerfixture.WithLabels(map[string]string{labels.GitLastCommit: "old-commit"})(inspect, image)
				containerfixture.WithImageName("app:latest")(inspect, image)
			}

			client := mockRestart.NewMockClient(t)
			r := setup(t, client, dependency, false, "new-vpn")
			r.source.SetImageName("app:new")
			r.source.SetReplacementImage("sha256:new")
			provenance.ApplyGitStamp(r.source, tt.commit, "")

			mock.InOrder(slices.Concat(expectReplacementRemoved(client, "new-app"), []*mock.Call{
				client.EXPECT().SnapshotCopyFiles(liveContext, r.source).Return(nil).Once(),
				client.EXPECT().CreateContainer(liveContext, r.source, "app").
					Run(func(_ context.Context, target *container.Container, _ string) {
						assert.Equal(t, tt.want, target.ContainerInfo().Config.Labels)
						assert.Equal(t, "app:latest", target.ImageName())
						assert.Equal(t, container.ImageID(target.ContainerInfo().Image), target.ReplacementImage())
					}).
					Return("rebound-app", nil).Once(),
			})...)

			err := r.restore(newTestLogger(t), t.Context(), client, updateParams.Params{}, cause)
			require.ErrorIs(t, err, errRebound)
		})
	}

	t.Run("failed snapshot restores the dependent", func(t *testing.T) {
		t.Parallel()

		client := mockRestart.NewMockClient(t)
		r := setup(t, client, joinsVPN, true, "new-vpn")

		mock.InOrder(slices.Concat(expectReplacementRemoved(client, "new-app"), []*mock.Call{
			client.EXPECT().SnapshotCopyFiles(liveContext, r.source).Return(errors.New("snapshot failed")).Once(),
			client.EXPECT().RenameContainer(liveContext, r.source.ID(), "app").Return(nil).Once(),
			client.EXPECT().StartContainerByID(liveContext, r.source.ID()).Return(nil).Once(),
		})...)

		err := r.restore(newTestLogger(t), t.Context(), client, updateParams.Params{}, cause)

		require.ErrorIs(t, err, cause)
		require.NotErrorIs(t, err, errRebound)
		assert.Empty(t, r.newID)
		assert.False(t, r.source.RestartsForAnother())
	})

	t.Run("failed recreation restores the dependent", func(t *testing.T) {
		t.Parallel()

		client := mockRestart.NewMockClient(t)
		r := setup(t, client, joinsVPN, true, "new-vpn")

		mock.InOrder(slices.Concat(expectReplacementRemoved(client, "new-app"), []*mock.Call{
			client.EXPECT().SnapshotCopyFiles(liveContext, r.source).Return(nil).Once(),
			client.EXPECT().CreateContainer(liveContext, r.source, "app").Return("", createErr).Once(),
			client.EXPECT().RenameContainer(liveContext, r.source.ID(), "app").Return(nil).Once(),
			client.EXPECT().StartContainerByID(liveContext, r.source.ID()).Return(nil).Once(),
		})...)

		err := r.restore(newTestLogger(t), t.Context(), client, updateParams.Params{}, cause)

		require.ErrorIs(t, err, cause)
		require.NotErrorIs(t, err, errRebound)
		assert.Empty(t, r.newID)
		assert.False(t, r.source.RestartsForAnother())
	})

	t.Run("failed start restores the dependent", func(t *testing.T) {
		t.Parallel()

		client := mockRestart.NewMockClient(t)
		r := setup(t, client, joinsVPN, true, "new-vpn")

		calls := slices.Concat(expectReplacementRemoved(client, "new-app"), []*mock.Call{
			client.EXPECT().SnapshotCopyFiles(liveContext, r.source).Return(nil).Once(),
			client.EXPECT().CreateContainer(liveContext, r.source, "app").Return("rebound-app", nil).Once(),
			client.EXPECT().StartContainerByID(liveContext, container.ContainerID("rebound-app")).Return(cause).Once(),
		}, expectReplacementRemoved(client, "rebound-app"), []*mock.Call{
			client.EXPECT().RenameContainer(liveContext, r.source.ID(), "app").Return(nil).Once(),
			client.EXPECT().StartContainerByID(liveContext, r.source.ID()).Return(nil).Once(),
		})
		mock.InOrder(calls...)

		err := r.restore(newTestLogger(t), t.Context(), client, updateParams.Params{}, cause)

		require.ErrorIs(t, err, cause)
		require.NotErrorIs(t, err, errRebound)
		assert.Empty(t, r.newID)
		assert.False(t, r.source.RestartsForAnother())
	})

	restored := []struct {
		name              string
		dependency        containerfixture.Update
		joinedReplacement container.ContainerID
	}{
		{name: "volumes-from dependent is restored", dependency: containerfixture.WithVolumesFrom([]string{"vpn"}), joinedReplacement: "new-vpn"},
		{name: "network dependent of a restored container is restored", dependency: joinsVPN},
	}

	for _, tt := range restored {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			client := mockRestart.NewMockClient(t)
			r := setup(t, client, tt.dependency, true, tt.joinedReplacement)

			mock.InOrder(slices.Concat(expectReplacementRemoved(client, "new-app"), []*mock.Call{
				client.EXPECT().RenameContainer(liveContext, r.source.ID(), "app").Return(nil).Once(),
				client.EXPECT().StartContainerByID(liveContext, r.source.ID()).Return(nil).Once(),
			})...)

			err := r.restore(newTestLogger(t), t.Context(), client, updateParams.Params{}, cause)

			require.ErrorIs(t, err, cause)
			require.NotErrorIs(t, err, errRebound)
			assert.Empty(t, r.newID)
		})
	}
}

// TestReplacement_commit verifies that Watchtower removes a container whose
// replacement exists through a context that the update's cancellation does
// not reach and logs a failed removal at debug level. It does not remove a
// container restored after a failed replacement or one the daemon removed
// when it stopped. The strict mock fails on any other removal.
func TestReplacement_commit(t *testing.T) {
	t.Parallel()

	t.Run("removes the container whose replacement took over", func(t *testing.T) {
		t.Parallel()

		for _, removeErr := range []error{nil, errors.New("remove failed")} {
			client := mockRestart.NewMockClient(t)
			r := steppedAside(t, client, "new-app")
			client.EXPECT().RemoveContainer(liveContext, r.source).Return(removeErr).Once()

			log, output := logcapture.New(zerolog.DebugLevel)

			ctx, cancel := context.WithCancel(t.Context())
			cancel()

			r.commit(log, ctx, client, updateParams.Params{})

			assert.Equal(t, removeErr != nil,
				strings.Contains(output.String(), "Failed to remove container after its replacement took over"))
		}
	})

	t.Run("leaves a container restored after its replacement failed", func(t *testing.T) {
		t.Parallel()

		client := mockRestart.NewMockClient(t)
		r := steppedAside(t, client, "new-app")

		mock.InOrder(append(expectReplacementRemoved(client, "new-app"),
			client.EXPECT().RenameContainer(liveContext, r.source.ID(), "app").Return(nil).Once(),
			client.EXPECT().StartContainerByID(liveContext, r.source.ID()).Return(nil).Once(),
		)...)

		cause := errors.New("start failed")
		require.ErrorIs(t, r.restore(newTestLogger(t), t.Context(), client, updateParams.Params{}, cause), cause)
		require.False(t, r.aside.HasTemporaryName())

		// The strict mock fails on a removal of the restored container.
		r.commit(newTestLogger(t), t.Context(), client, updateParams.Params{})
	})

	t.Run("leaves a restored or deleted container", func(t *testing.T) {
		t.Parallel()

		client := mockRestart.NewMockClient(t)

		restored := steppedAside(t, client, "")
		restored.commit(newTestLogger(t), t.Context(), client, updateParams.Params{})

		deleted := newContainerReplacement(newAutoRemoveSource(), nil, nil)
		deleted.newID = "new-app"
		deleted.commit(newTestLogger(t), t.Context(), client, updateParams.Params{})
	})
}

// TestCommitAll verifies that Watchtower removes the containers whose
// replacements took over in reverse restart order, which puts a container
// that joins another ahead of the container it joins, as Podman requires.
func TestCommitAll(t *testing.T) {
	t.Parallel()

	client := mockRestart.NewMockClient(t)

	vpn := modelfixture.Container(containerfixture.WithName("/vpn"), containerfixture.WithID("vpn-id"))
	app := modelfixture.Container(containerfixture.WithName("/app"), containerfixture.WithID("app-id"),
		containerfixture.WithNetworkMode("container:vpn"))
	untouched := modelfixture.Container(containerfixture.WithName("/other"), containerfixture.WithID("other-id"))

	stepped := map[container.ContainerID]*containerReplacement{}

	for _, c := range []*container.Container{vpn, app} {
		expectStepAside(client, c)

		r := newContainerReplacement(c, nil, nil)
		require.NoError(t, r.stepAside(newTestLogger(t), t.Context(), client, updateParams.Params{}))
		r.newID = "new-" + c.ID()
		stepped[c.ID()] = r
	}

	mock.InOrder(
		client.EXPECT().RemoveContainer(mock.Anything, app).Return(nil).Once(),
		client.EXPECT().RemoveContainer(mock.Anything, vpn).Return(nil).Once(),
	)

	commitAll(newTestLogger(t), t.Context(), []*container.Container{vpn, untouched, app}, stepped, client, updateParams.Params{})
}

// TestRestartStaleContainer_replacement verifies the restart phase of a
// container that stepped aside. Watchtower starts a replacement created
// before the stop without a create and otherwise creates the replacement
// under the container's name. After a failed create or start, Watchtower
// removes the replacement and restores the container, which takes its name
// back and starts again.
func TestRestartStaleContainer_replacement(t *testing.T) {
	t.Parallel()

	createErr := errors.New("create failed")
	startErr := errors.New("start failed")

	tests := []struct {
		name string
		// early makes the replacement one created before the container
		// stopped.
		early bool
		// createErr fails the create.
		createErr error
		// startErr fails the start.
		startErr error
	}{
		{name: "replacement created early starts", early: true},
		{name: "replacement is created and starts"},
		{name: "failed create restores the container", createErr: createErr},
		{name: "failed start restores the container", startErr: startErr},
		{name: "failed start of an early replacement restores the container", early: true, startErr: startErr},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			client := mockRestart.NewMockClient(t)

			var newID container.ContainerID
			if tt.early {
				newID = "new-app"
			}

			r := steppedAside(t, client, newID)
			source := r.source
			source.SetStale(true)

			var calls []*mock.Call

			if !tt.early {
				created := container.ContainerID("new-app")
				if tt.createErr != nil {
					created = ""
				}

				calls = append(calls, client.EXPECT().CreateContainer(liveContext, source, "app").Return(created, tt.createErr).Once())
			}

			if tt.createErr == nil {
				calls = append(calls,
					client.EXPECT().StartContainerByID(liveContext, container.ContainerID("new-app")).Return(tt.startErr).Once())
			}

			wantErr := tt.createErr
			if wantErr == nil {
				wantErr = tt.startErr
			}

			if wantErr != nil {
				if tt.startErr != nil {
					calls = append(calls, expectReplacementRemoved(client, "new-app")...)
				}

				calls = append(calls,
					client.EXPECT().RenameContainer(liveContext, source.ID(), "app").Return(nil).Once(),
					client.EXPECT().StartContainerByID(liveContext, source.ID()).Return(nil).Once(),
				)
			}

			mock.InOrder(calls...)

			gotID, renamed, err := restartStaleContainer(newTestLogger(t), t.Context(), source, r, client, updateParams.Params{})

			assert.False(t, renamed)

			if wantErr == nil {
				require.NoError(t, err)
				assert.Equal(t, container.ContainerID("new-app"), gotID)

				return
			}

			require.ErrorIs(t, err, wantErr)
			assert.Empty(t, gotID)
			assert.False(t, r.aside.HasTemporaryName())
		})
	}
}

// TestRecoverReplaced verifies how a session finishes or undoes what an
// interrupted update left behind while it replaced containers. The cases
// cover these outcomes:
//   - a container left under its temporary name takes its name back when the
//     name is free or belongs to a replacement that never started, which
//     Watchtower removes first
//   - recovery looks up the exact name and quotes regular expression
//     characters in it, and a container renamed since the listing leaves the
//     name free
//   - a stopped container first starts when its temporary name records that
//     it ran before the update, whatever its restart policy, and one that
//     cannot start keeps its temporary name
//   - Watchtower removes a stopped container whose name belongs to a started
//     replacement, or to one that never started when the update leaves it
//     stopped: under the no-restart option, and for a container that was not
//     running unless the revive-stopped option or label applies to it
//   - Watchtower leaves a running container, one whose name lookup fails and
//     one whose name a container in another scope has in place
//   - recovery never forces a removal, so a replacement that started after
//     the lookup keeps the name and the container keeps its temporary name
//   - Watchtower removes a replacement that never started while the container
//     it replaces exists and Docker is not removing it, and keeps it otherwise
//   - Watchtower leaves a container in another scope alone
//   - the monitor-only option does not stop the recovery
//   - the image of a removed container joins the session's image cleanup under
//     the container's own name when cleanup is on for it
func TestRecoverReplaced(t *testing.T) {
	t.Parallel()

	// oldImage is the image the vpn container ran before the update.
	const oldImage = "sha256:old"

	listErr := errors.New("list failed")

	// aside returns the vpn container under the temporary name of a container
	// that ran before the update.
	aside := func(state dockerContainer.State, updates ...containerfixture.Update) *container.Container {
		return modelfixture.Container(append([]containerfixture.Update{
			containerfixture.WithName("/vpn-replaced-0123456789ab"),
			containerfixture.WithID("0123456789abcdef"),
			containerfixture.WithImageID(oldImage),
			containerfixture.WithContainerState(state),
		}, updates...)...)
	}

	// stoppedAside returns the vpn container under the temporary name of a
	// container that was not running before the update.
	stoppedAside := func() *container.Container {
		return aside(dockerContainer.State{Status: dockerContainer.StateExited},
			containerfixture.WithName("/vpn-replaced-stopped-0123456789ab"))
	}

	running := dockerContainer.State{Running: true, Status: dockerContainer.StateRunning}
	exited := dockerContainer.State{Status: dockerContainer.StateExited}
	created := dockerContainer.State{Status: dockerContainer.StateCreated}

	// holder returns the container that has the vpn name, on the image an
	// update of the vpn container pulled.
	holder := func(state dockerContainer.State, updates ...containerfixture.Update) *container.Container {
		return modelfixture.Container(append([]containerfixture.Update{
			containerfixture.WithName("/vpn"),
			containerfixture.WithID("holder-id"),
			containerfixture.WithImageID("sha256:new"),
			containerfixture.WithContainerState(state),
		}, updates...)...)
	}

	// reboundHolder returns the unstarted replacement of a vpn container that
	// Watchtower recreated because of another container, which keeps the
	// image the vpn container ran.
	reboundHolder := func() *container.Container {
		return holder(created, containerfixture.WithImageID(oldImage))
	}

	// reviveLabel turns the container's revive-stopped label on.
	reviveLabel := containerfixture.WithLabels(map[string]string{labels.ReviveStopped: "true"})

	// takesNameBackFrom expects recovery to remove the unstarted replacement
	// that has the vpn name and to give the name back to the container. The
	// updates change the replacement.
	takesNameBackFrom := func(updates ...containerfixture.Update) func(*mockRestart.MockClient, *container.Container) {
		return func(client *mockRestart.MockClient, c *container.Container) {
			replacement := holder(created, updates...)

			mock.InOrder(
				client.EXPECT().ListContainersNamed(mock.Anything, container.NamePattern("vpn")).Return([]*container.Container{replacement}, nil).Once(),
				client.EXPECT().RemoveStoppedContainer(mock.Anything, replacement).Return(nil).Once(),
				client.EXPECT().RenameContainer(mock.Anything, c.ID(), "vpn").Return(nil).Once(),
			)
		}
	}

	// wrongImage records that the replacement had to run another image.
	wrongImage := containerfixture.WithLabels(map[string]string{labels.ReplacementImage: "sha256:accepted"})

	unplaced := func(state dockerContainer.State) *container.Container {
		return modelfixture.Container(
			containerfixture.WithName("/vpn-replacement-0123456789ab"),
			containerfixture.WithID("new-vpn-id"),
			containerfixture.WithContainerState(state),
		)
	}

	tests := []struct {
		name string
		// leftover is the container the listing returns.
		leftover func() *container.Container
		// scope is the instance's scope.
		scope string
		// noRestart sets the no-restart option.
		noRestart bool
		// revive sets the revive-stopped option.
		revive bool
		// expect sets the client calls after the listing, in order.
		expect func(client *mockRestart.MockClient, c *container.Container)
		// want is the result RecoverReplaced returns.
		want bool
		// wantLog is a line the recovery logs, empty for none checked.
		wantLog string
		// cleanup sets the cleanup option.
		cleanup bool
		// wantImages holds the images the recovery adds to the cleanup.
		wantImages []cleanup.RemovedImageInfo
	}{
		{
			name:     "running container takes its free name back",
			leftover: func() *container.Container { return aside(running) },
			expect: func(client *mockRestart.MockClient, c *container.Container) {
				mock.InOrder(
					client.EXPECT().ListContainersNamed(mock.Anything, container.NamePattern("vpn")).Return(nil, nil).Once(),
					client.EXPECT().RenameContainer(mock.Anything, c.ID(), "vpn").Return(nil).Once(),
				)
			},
			want:    true,
			wantLog: logging.ReplacedNameRestored,
		},
		{
			name: "name with regular expression characters is looked up exactly",
			leftover: func() *container.Container {
				return aside(running, containerfixture.WithName("/db.v2-replaced-0123456789ab"))
			},
			expect: func(client *mockRestart.MockClient, c *container.Container) {
				mock.InOrder(
					client.EXPECT().ListContainersNamed(mock.Anything, `^db\.v2$`).Return(nil, nil).Once(),
					client.EXPECT().RenameContainer(mock.Anything, c.ID(), "db.v2").Return(nil).Once(),
				)
			},
			want:    true,
			wantLog: logging.ReplacedNameRestored,
		},
		{
			name:     "replacement renamed since the listing leaves the name free",
			leftover: func() *container.Container { return aside(running) },
			expect: func(client *mockRestart.MockClient, c *container.Container) {
				renamed := modelfixture.Container(
					containerfixture.WithName("/backup"),
					containerfixture.WithID("holder-id"),
					containerfixture.WithContainerState(created),
				)

				mock.InOrder(
					client.EXPECT().ListContainersNamed(mock.Anything, container.NamePattern("vpn")).Return([]*container.Container{renamed}, nil).Once(),
					client.EXPECT().RenameContainer(mock.Anything, c.ID(), "vpn").Return(nil).Once(),
				)
			},
			want:    true,
			wantLog: logging.ReplacedNameRestored,
		},
		{
			name:     "stopped container starts and takes its name back from an unstarted replacement",
			leftover: func() *container.Container { return aside(exited) },
			expect: func(client *mockRestart.MockClient, c *container.Container) {
				replacement := holder(created)

				mock.InOrder(
					client.EXPECT().ListContainersNamed(mock.Anything, container.NamePattern("vpn")).Return([]*container.Container{replacement}, nil).Once(),
					client.EXPECT().RemoveStoppedContainer(mock.Anything, replacement).Return(nil).Once(),
					client.EXPECT().StartContainerByID(liveContext, c.ID()).Return(nil).Once(),
					client.EXPECT().RenameContainer(mock.Anything, c.ID(), "vpn").Return(nil).Once(),
				)
			},
			want:    true,
			wantLog: logging.ReplacedNameRestored,
		},
		{
			name: "stopped container that ran starts without a restart policy",
			leftover: func() *container.Container {
				return aside(exited, func(inspect *dockerContainer.InspectResponse, _ *dockerImage.InspectResponse) {
					inspect.HostConfig.RestartPolicy = dockerContainer.RestartPolicy{Name: dockerContainer.RestartPolicyDisabled}
				})
			},
			expect: func(client *mockRestart.MockClient, c *container.Container) {
				mock.InOrder(
					client.EXPECT().ListContainersNamed(mock.Anything, container.NamePattern("vpn")).Return(nil, nil).Once(),
					client.EXPECT().StartContainerByID(liveContext, c.ID()).Return(nil).Once(),
					client.EXPECT().RenameContainer(mock.Anything, c.ID(), "vpn").Return(nil).Once(),
				)
			},
			want: true,
		},
		{
			name:     "container stopped before the update takes its name back and stays stopped",
			leftover: stoppedAside,
			expect: func(client *mockRestart.MockClient, c *container.Container) {
				mock.InOrder(
					client.EXPECT().ListContainersNamed(mock.Anything, container.NamePattern("vpn")).Return(nil, nil).Once(),
					client.EXPECT().RenameContainer(mock.Anything, c.ID(), "vpn").Return(nil).Once(),
				)
			},
			want: true,
		},
		{
			name:     "container stopped before the update is removed when its unstarted replacement took over",
			leftover: stoppedAside,
			expect: func(client *mockRestart.MockClient, c *container.Container) {
				mock.InOrder(
					client.EXPECT().ListContainersNamed(mock.Anything, container.NamePattern("vpn")).Return([]*container.Container{holder(created)}, nil).Once(),
					client.EXPECT().RemoveStoppedContainer(mock.Anything, c).Return(nil).Once(),
				)
			},
		},
		{
			name:     "container stopped before the update takes its name back from a replacement with the wrong image",
			leftover: stoppedAside,
			expect:   takesNameBackFrom(wrongImage),
			want:     true,
			wantLog:  logging.ReplacedNameRestored,
		},
		{
			name:      "container takes its name back from a replacement with the wrong image under no-restart",
			leftover:  func() *container.Container { return aside(running) },
			noRestart: true,
			expect:    takesNameBackFrom(wrongImage),
			want:      true,
			wantLog:   logging.ReplacedNameRestored,
		},
		{
			name:     "container stopped before the update takes its name back from an unstarted replacement under revive-stopped",
			leftover: stoppedAside,
			revive:   true,
			expect:   takesNameBackFrom(),
			want:     true,
			wantLog:  logging.ReplacedNameRestored,
		},
		{
			name: "container stopped before the update takes its name back from an unstarted replacement under the revive-stopped label",
			leftover: func() *container.Container {
				return aside(exited, containerfixture.WithName("/vpn-replaced-stopped-0123456789ab"), reviveLabel)
			},
			expect:  takesNameBackFrom(),
			want:    true,
			wantLog: logging.ReplacedNameRestored,
		},
		{
			// Watchtower recreated the stopped container because of another
			// container and left the replacement stopped, since revive-stopped
			// applies to a container with an update of its own.
			name:     "container stopped before the update is removed when its replacement on the same image took over under revive-stopped",
			leftover: stoppedAside,
			revive:   true,
			expect: func(client *mockRestart.MockClient, c *container.Container) {
				mock.InOrder(
					client.EXPECT().ListContainersNamed(mock.Anything, container.NamePattern("vpn")).
						Return([]*container.Container{reboundHolder()}, nil).Once(),
					client.EXPECT().RemoveStoppedContainer(mock.Anything, c).Return(nil).Once(),
				)
			},
		},
		{
			name: "container stopped before the update is removed when its replacement on the same image took over under the revive-stopped label",
			leftover: func() *container.Container {
				return aside(exited, containerfixture.WithName("/vpn-replaced-stopped-0123456789ab"), reviveLabel)
			},
			expect: func(client *mockRestart.MockClient, c *container.Container) {
				mock.InOrder(
					client.EXPECT().ListContainersNamed(mock.Anything, container.NamePattern("vpn")).
						Return([]*container.Container{reboundHolder()}, nil).Once(),
					client.EXPECT().RemoveStoppedContainer(mock.Anything, c).Return(nil).Once(),
				)
			},
		},
		{
			// The old container doesn't start, so recovery doesn't run a
			// second copy beside the replacement.
			name:     "replacement started since the lookup keeps the name",
			leftover: func() *container.Container { return aside(exited) },
			expect: func(client *mockRestart.MockClient, _ *container.Container) {
				replacement := holder(created)

				mock.InOrder(
					client.EXPECT().ListContainersNamed(mock.Anything, container.NamePattern("vpn")).Return([]*container.Container{replacement}, nil).Once(),
					client.EXPECT().RemoveStoppedContainer(mock.Anything, replacement).
						Return(errors.New("cannot remove container: container is running")).Once(),
				)
			},
			wantLog: logging.ReplacedNameNotRestored,
		},
		{
			name:     "failed start is reported and keeps the temporary name for the next session",
			leftover: func() *container.Container { return aside(exited) },
			expect: func(client *mockRestart.MockClient, c *container.Container) {
				mock.InOrder(
					client.EXPECT().ListContainersNamed(mock.Anything, container.NamePattern("vpn")).Return(nil, nil).Once(),
					client.EXPECT().StartContainerByID(liveContext, c.ID()).Return(errors.New("start failed")).Once(),
				)
			},
			wantLog: logging.RestoredContainerNotStarted,
		},
		{
			// The caller lists the containers again, since its listing may
			// still show the removed replacement.
			name:     "failed start after the replacement's removal asks for a new listing",
			leftover: func() *container.Container { return aside(exited) },
			expect: func(client *mockRestart.MockClient, c *container.Container) {
				replacement := holder(created)

				mock.InOrder(
					client.EXPECT().ListContainersNamed(mock.Anything, container.NamePattern("vpn")).Return([]*container.Container{replacement}, nil).Once(),
					client.EXPECT().RemoveStoppedContainer(mock.Anything, replacement).Return(nil).Once(),
					client.EXPECT().StartContainerByID(liveContext, c.ID()).Return(errors.New("start failed")).Once(),
				)
			},
			want:    true,
			wantLog: logging.RestoredContainerNotStarted,
		},
		{
			name:     "failed rename back is reported",
			leftover: func() *container.Container { return aside(running) },
			expect: func(client *mockRestart.MockClient, c *container.Container) {
				mock.InOrder(
					client.EXPECT().ListContainersNamed(mock.Anything, container.NamePattern("vpn")).Return(nil, nil).Once(),
					client.EXPECT().RenameContainer(mock.Anything, c.ID(), "vpn").Return(errors.New("rename failed")).Once(),
				)
			},
			want:    true,
			wantLog: logging.ReplacedNameNotRestored,
		},
		{
			name:     "stopped container whose replacement took over is removed",
			leftover: func() *container.Container { return aside(exited) },
			expect: func(client *mockRestart.MockClient, c *container.Container) {
				mock.InOrder(
					client.EXPECT().ListContainersNamed(mock.Anything, container.NamePattern("vpn")).Return([]*container.Container{holder(running)}, nil).Once(),
					client.EXPECT().RemoveStoppedContainer(mock.Anything, c).Return(nil).Once(),
				)
			},
		},
		{
			name:     "image of a stopped container whose replacement took over is collected under cleanup",
			leftover: func() *container.Container { return aside(exited, containerfixture.WithImageName("vpn:latest")) },
			cleanup:  true,
			expect: func(client *mockRestart.MockClient, c *container.Container) {
				mock.InOrder(
					client.EXPECT().ListContainersNamed(mock.Anything, container.NamePattern("vpn")).Return([]*container.Container{holder(running)}, nil).Once(),
					client.EXPECT().RemoveStoppedContainer(mock.Anything, c).Return(nil).Once(),
				)
			},
			wantImages: []cleanup.RemovedImageInfo{{
				ImageID:       oldImage,
				ContainerID:   "0123456789abcdef",
				ImageName:     "vpn:latest",
				ContainerName: "vpn",
			}},
		},
		{
			name:     "image of a stopped container that cannot be removed is not collected",
			leftover: func() *container.Container { return aside(exited) },
			cleanup:  true,
			expect: func(client *mockRestart.MockClient, c *container.Container) {
				mock.InOrder(
					client.EXPECT().ListContainersNamed(mock.Anything, container.NamePattern("vpn")).Return([]*container.Container{holder(running)}, nil).Once(),
					client.EXPECT().RemoveStoppedContainer(mock.Anything, c).Return(errors.New("remove failed")).Once(),
				)
			},
		},
		{
			name:      "stopped container whose replacement stays stopped under no-restart is removed",
			leftover:  func() *container.Container { return aside(exited) },
			noRestart: true,
			expect: func(client *mockRestart.MockClient, c *container.Container) {
				mock.InOrder(
					client.EXPECT().ListContainersNamed(mock.Anything, container.NamePattern("vpn")).Return([]*container.Container{holder(created)}, nil).Once(),
					client.EXPECT().RemoveStoppedContainer(mock.Anything, c).Return(nil).Once(),
				)
			},
		},
		{
			name:     "running container whose name a started container has is left",
			leftover: func() *container.Container { return aside(running) },
			expect: func(client *mockRestart.MockClient, _ *container.Container) {
				client.EXPECT().ListContainersNamed(mock.Anything, container.NamePattern("vpn")).Return([]*container.Container{holder(running)}, nil).Once()
			},
		},
		{
			name:     "container whose name a container in another scope has is left",
			leftover: func() *container.Container { return aside(exited) },
			expect: func(client *mockRestart.MockClient, _ *container.Container) {
				other := modelfixture.Container(
					containerfixture.WithName("/vpn"),
					containerfixture.WithID("holder-id"),
					containerfixture.WithContainerState(created),
					containerfixture.WithLabels(map[string]string{labels.Scope: "dev"}),
				)

				client.EXPECT().ListContainersNamed(mock.Anything, container.NamePattern("vpn")).Return([]*container.Container{other}, nil).Once()
			},
		},
		{
			name:     "container whose name cannot be looked up is left",
			leftover: func() *container.Container { return aside(running) },
			expect: func(client *mockRestart.MockClient, _ *container.Container) {
				client.EXPECT().ListContainersNamed(mock.Anything, container.NamePattern("vpn")).Return(nil, listErr).Once()
			},
		},
		{
			name:     "container in another scope is left",
			leftover: func() *container.Container { return aside(running) },
			scope:    "other",
			expect:   func(*mockRestart.MockClient, *container.Container) {},
		},
		{
			name:     "unstarted replacement of an existing container is removed",
			leftover: func() *container.Container { return unplaced(created) },
			expect: func(client *mockRestart.MockClient, c *container.Container) {
				source := modelfixture.Container(containerfixture.WithName("/vpn"), containerfixture.WithID("0123456789abcdef"))

				mock.InOrder(
					client.EXPECT().GetContainer(mock.Anything, container.ContainerID("0123456789ab")).Return(source, nil).Once(),
					client.EXPECT().RemoveStoppedContainer(mock.Anything, c).Return(nil).Once(),
				)
			},
		},
		{
			name:     "unstarted replacement of a container under its temporary name is removed",
			leftover: func() *container.Container { return unplaced(created) },
			expect: func(client *mockRestart.MockClient, c *container.Container) {
				mock.InOrder(
					client.EXPECT().GetContainer(mock.Anything, container.ContainerID("0123456789ab")).
						Return(aside(exited), nil).Once(),
					client.EXPECT().RemoveStoppedContainer(mock.Anything, c).Return(nil).Once(),
				)
			},
		},
		{
			name:     "unstarted replacement of a container that is gone is kept",
			leftover: func() *container.Container { return unplaced(created) },
			expect: func(client *mockRestart.MockClient, _ *container.Container) {
				client.EXPECT().GetContainer(mock.Anything, container.ContainerID("0123456789ab")).
					Return(nil, cerrdefs.ErrNotFound).Once()
			},
		},
		{
			name:     "unstarted replacement of a container Docker is removing is kept",
			leftover: func() *container.Container { return unplaced(created) },
			expect: func(client *mockRestart.MockClient, _ *container.Container) {
				removing := modelfixture.Container(
					containerfixture.WithName("/vpn"),
					containerfixture.WithID("0123456789abcdef"),
					containerfixture.WithContainerState(dockerContainer.State{Status: dockerContainer.StateRemoving}),
				)

				client.EXPECT().GetContainer(mock.Anything, container.ContainerID("0123456789ab")).Return(removing, nil).Once()
			},
		},
		{
			name:     "unstarted replacement of another container is kept",
			leftover: func() *container.Container { return unplaced(created) },
			expect: func(client *mockRestart.MockClient, _ *container.Container) {
				other := modelfixture.Container(containerfixture.WithName("/db"), containerfixture.WithID("0123456789abcdef"))

				client.EXPECT().GetContainer(mock.Anything, container.ContainerID("0123456789ab")).Return(other, nil).Once()
			},
		},
		{
			name:     "started replacement is kept",
			leftover: func() *container.Container { return unplaced(running) },
			expect:   func(*mockRestart.MockClient, *container.Container) {},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			leftover := tt.leftover()

			client := mockRestart.NewMockClient(t)
			client.EXPECT().ListContainersNamed(mock.Anything, container.TemporaryNamePattern).
				Return([]*container.Container{leftover}, nil).Once()
			tt.expect(client, leftover)

			log, output := logcapture.New(zerolog.DebugLevel)

			var images []cleanup.RemovedImageInfo

			_, got := RecoverReplaced(log, t.Context(), client, updateParams.Params{
				Scope:         tt.scope,
				MonitorOnly:   true,
				NoRestart:     tt.noRestart,
				ReviveStopped: tt.revive,
				Cleanup:       tt.cleanup,
			}, &images)

			assert.Equal(t, tt.want, got)
			assert.ElementsMatch(t, tt.wantImages, images)

			if tt.wantLog != "" {
				assert.Contains(t, output.String(), tt.wantLog)
			}
		})
	}

	t.Run("failed listing recovers nothing", func(t *testing.T) {
		t.Parallel()

		client := mockRestart.NewMockClient(t)
		client.EXPECT().ListContainersNamed(mock.Anything, container.TemporaryNamePattern).
			Return(nil, errors.New("list failed")).Once()

		removed, recovered := RecoverReplaced(newTestLogger(t), t.Context(), client, updateParams.Params{}, &[]cleanup.RemovedImageInfo{})
		assert.Empty(t, removed)
		assert.False(t, recovered)
	})
}

// TestRecoverReplaced_sharedImage verifies that recovery collects an image that
// two removed containers shared only when both have cleanup on, and returns both
// containers either way.
func TestRecoverReplaced_sharedImage(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		// label is the cleanup label of the second container.
		label string
		want  []string
	}{
		{name: "one container has cleanup off", label: "false", want: []string{}},
		{name: "both containers have cleanup on", label: "true", want: []string{"vpn", "app"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			client := mockRestart.NewMockClient(t)

			// leftover returns a stopped container under its temporary name, whose
			// replacement runs, and expects recovery to remove it.
			leftover := func(name, cleanupLabel string) *container.Container {
				c := modelfixture.Container(
					containerfixture.WithName("/"+name+"-replaced-"+name+"-id"),
					containerfixture.WithID(name+"-id"),
					containerfixture.WithImageID("sha256:shared"),
					containerfixture.WithLabels(map[string]string{labels.Cleanup: cleanupLabel}),
					containerfixture.WithContainerState(dockerContainer.State{Status: dockerContainer.StateExited}),
				)
				replacement := modelfixture.Container(
					containerfixture.WithName("/"+name),
					containerfixture.WithContainerState(dockerContainer.State{Running: true, Status: dockerContainer.StateRunning}),
				)

				client.EXPECT().ListContainersNamed(mock.Anything, container.NamePattern(name)).
					Return([]*container.Container{replacement}, nil).Once()
				client.EXPECT().RemoveStoppedContainer(mock.Anything, c).Return(nil).Once()

				return c
			}

			leftovers := []*container.Container{leftover("vpn", "true"), leftover("app", tt.label)}
			client.EXPECT().ListContainersNamed(mock.Anything, container.TemporaryNamePattern).Return(leftovers, nil).Once()

			var images []cleanup.RemovedImageInfo

			removed, recovered := RecoverReplaced(newTestLogger(t), t.Context(), client, updateParams.Params{}, &images)

			assert.Equal(t, leftovers, removed)
			assert.False(t, recovered)

			names := make([]string, 0, len(images))
			for _, info := range images {
				names = append(names, info.ContainerName)
			}

			assert.Equal(t, tt.want, names)
		})
	}
}
