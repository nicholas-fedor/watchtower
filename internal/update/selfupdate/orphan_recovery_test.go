package selfupdate

import (
	"context"
	"errors"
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
	"github.com/nicholas-fedor/watchtower/internal/testutil/logcapture"
	mockUpdate "github.com/nicholas-fedor/watchtower/internal/update/mocks"
	mockSelfupdate "github.com/nicholas-fedor/watchtower/internal/update/selfupdate/mocks"
)

// recoveryContainer returns a Watchtower container for the orphan recovery
// tests.
//
// Parameters:
//   - id: Container ID.
//   - name: Container name.
//   - running: Whether the container is running. A container that is not
//     running is in the created state.
//   - scope: Scope label value. Empty leaves the container without a scope.
//
// Returns:
//   - *container.Container: Configured mock container.
func recoveryContainer(id, name string, running bool, scope string) *container.Container {
	labels := map[string]string{"com.centurylinklabs.watchtower": "true"}
	if scope != "" {
		labels["com.centurylinklabs.watchtower.scope"] = scope
	}

	ctr := mockUpdate.CreateMockContainerWithConfig(
		id,
		name,
		"watchtower:latest",
		running,
		false,
		time.Now(),
		&dockerContainer.Config{Image: "watchtower:latest", Labels: labels},
	)

	if !running {
		ctr.ContainerInfo().State.Status = dockerContainer.StateCreated
	}

	return ctr
}

// TestSettleOldInstance verifies which old Watchtower containers take their
// original name back and which retire. A container without a started replacement
// takes it back when its old name includes it. Its restart policy must also
// start the container again, or its replacement must have the wrong image. Its
// own replacement that can't start is removed first, once the container has that
// replacement's restart policy. Each step gets a live context with a deadline
// even when the caller's context is already canceled. The strict client mock
// fails the test on any other call.
func TestSettleOldInstance(t *testing.T) {
	t.Parallel()

	const oldID = "01d0000000000000000000000000000000000000000000000000000000000000"

	// recoveryEntry is a logged recovery step and the container it names.
	type recoveryEntry struct {
		Message   string `json:"message"`
		Container string `json:"container"`
	}

	oldName := recoveryContainer(oldID, "/watchtower", true, "").OldWatchtowerName()
	renamedReplacement := recoveryContainer("new-id", "/renamed", true, "")
	renamedReplacement.SetLabel(labels.ContainerChain, oldID)

	always := dockerContainer.RestartPolicy{Name: dockerContainer.RestartPolicyAlways}
	unlessStopped := dockerContainer.RestartPolicy{Name: dockerContainer.RestartPolicyUnlessStopped}

	// ownReplacement returns the old container's replacement that doesn't run.
	ownReplacement := func(status dockerContainer.ContainerState, policy dockerContainer.RestartPolicy) *container.Container {
		c := recoveryContainer("orphan-id", "/watchtower", false, "")
		c.SetLabel(labels.ContainerChain, oldID)
		c.ContainerInfo().State.Status = status
		c.ContainerInfo().HostConfig.RestartPolicy = policy

		return c
	}

	// wrongImage is the old container's replacement that Docker created from
	// another image than the update required.
	wrongImage := ownReplacement(dockerContainer.StateCreated, always)
	wrongImage.SetLabel(labels.ReplacementImage, "sha256:accepted")

	disabled := dockerContainer.RestartPolicy{Name: dockerContainer.RestartPolicyDisabled}
	wrongImageNoRestarts := ownReplacement(dockerContainer.StateCreated, disabled)
	wrongImageNoRestarts.SetLabel(labels.ReplacementImage, "sha256:accepted")

	// setAside is that replacement after an attempt that failed to give the old
	// container its name back.
	setAsideInfo := *wrongImageNoRestarts.ContainerInfo()
	setAsideInfo.Name = "/" + wrongImageNoRestarts.OldWatchtowerName()
	setAside := container.NewContainer(nil, &setAsideInfo, wrongImageNoRestarts.ImageInfo())

	// laterWrongImage would have replaced a newer instance than the old
	// container.
	laterWrongImage := ownReplacement(dockerContainer.StateCreated, disabled)
	laterWrongImage.SetLabel(labels.ContainerChain, oldID+",newer-id")
	laterWrongImage.SetLabel(labels.ReplacementImage, "sha256:accepted")

	ownOrphan := ownReplacement(dockerContainer.StateCreated, always)
	unknownChain := container.NewContainer(nil, ownReplacement(dockerContainer.StateExited, unlessStopped).ContainerInfo(), nil)

	exitedOther := recoveryContainer("other-id", "/watchtower", false, "prod")
	exitedOther.ContainerInfo().State.Status = dockerContainer.StateExited
	exitedOther.ContainerInfo().HostConfig.RestartPolicy = always

	errDocker := errors.New("daemon unavailable")

	tests := []struct {
		name string
		// oldName is the old container's current name.
		oldName string
		// policy is the old container's restart policy.
		policy dockerContainer.RestartPolicyMode
		// others are the other listed Watchtower containers.
		others  []*container.Container
		listErr error
		// startsOrphan expects the start of the first other container, which
		// returns startErr.
		startsOrphan bool
		startErr     error
		// setsPolicy expects the old container to get the "unless-stopped"
		// restart policy, which returns policyErr.
		setsPolicy bool
		policyErr  error
		// setsOrphanAside expects the first other container to get an old name,
		// which returns setAsideErr.
		setsOrphanAside bool
		setAsideErr     error
		// removesOrphan expects the removal of the first other container, which
		// returns removeErr.
		removesOrphan bool
		removeErr     error
		// renameErr fails the expected rename to watchtower.
		renameErr    error
		wantRestored bool
		wantErr      error
		wantLog      []recoveryEntry
	}{
		{
			name:         "self-update interrupted before the create",
			oldName:      oldName,
			policy:       dockerContainer.RestartPolicyAlways,
			wantRestored: true,
			wantLog:      []recoveryEntry{{Message: logging.ReplacedNameRestored, Container: "watchtower"}},
		},
		{
			name:         "another Watchtower instance",
			oldName:      oldName,
			policy:       dockerContainer.RestartPolicyUnlessStopped,
			others:       []*container.Container{recoveryContainer("other-id", "/watchtower-prod", true, "prod")},
			wantRestored: true,
			wantLog:      []recoveryEntry{{Message: logging.ReplacedNameRestored, Container: "watchtower"}},
		},
		{
			name:         "replacement that never started",
			oldName:      oldName,
			policy:       dockerContainer.RestartPolicyAlways,
			others:       []*container.Container{recoveryContainer("orphan-id", "/watchtower", false, "")},
			startsOrphan: true,
			wantLog:      []recoveryEntry{{Message: logging.OrphanRecovered, Container: "watchtower"}},
		},
		{
			name:          "replacement that cannot start",
			oldName:       oldName,
			policy:        dockerContainer.RestartPolicyAlways,
			others:        []*container.Container{ownOrphan},
			startsOrphan:  true,
			startErr:      errDocker,
			removesOrphan: true,
			wantRestored:  true,
			wantLog: []recoveryEntry{
				{Message: logging.OrphanStartFailed, Container: "watchtower"},
				{Message: logging.ReplacedNameRestored, Container: "watchtower"},
			},
		},
		{
			name:          "replacement with the original restart policy that cannot start",
			oldName:       oldName,
			policy:        dockerContainer.RestartPolicyAlways,
			others:        []*container.Container{ownReplacement(dockerContainer.StateCreated, unlessStopped)},
			startsOrphan:  true,
			startErr:      errDocker,
			setsPolicy:    true,
			removesOrphan: true,
			wantRestored:  true,
			wantLog: []recoveryEntry{
				{Message: logging.OrphanStartFailed, Container: "watchtower"},
				{Message: logging.ReplacedNameRestored, Container: "watchtower"},
			},
		},
		{
			// The replacement stays, since it holds the original policy that
			// the next attempt needs.
			name:         "restart policy that cannot be restored",
			oldName:      oldName,
			policy:       dockerContainer.RestartPolicyAlways,
			others:       []*container.Container{ownReplacement(dockerContainer.StateCreated, unlessStopped)},
			startsOrphan: true,
			startErr:     errDocker,
			setsPolicy:   true,
			policyErr:    errDocker,
			wantErr:      errDocker,
			wantLog:      []recoveryEntry{{Message: logging.OrphanStartFailed, Container: "watchtower"}},
		},
		{
			name:         "exited replacement that Docker has not started yet",
			oldName:      oldName,
			policy:       dockerContainer.RestartPolicyAlways,
			others:       []*container.Container{ownReplacement(dockerContainer.StateExited, unlessStopped)},
			startsOrphan: true,
			wantLog:      []recoveryEntry{{Message: logging.OrphanRecovered, Container: "watchtower"}},
		},
		{
			// The old container took the published port first.
			name:          "exited replacement that cannot start",
			oldName:       oldName,
			policy:        dockerContainer.RestartPolicyAlways,
			others:        []*container.Container{ownReplacement(dockerContainer.StateExited, unlessStopped)},
			startsOrphan:  true,
			startErr:      errDocker,
			setsPolicy:    true,
			removesOrphan: true,
			wantRestored:  true,
			wantLog: []recoveryEntry{
				{Message: logging.OrphanStartFailed, Container: "watchtower"},
				{Message: logging.ReplacedNameRestored, Container: "watchtower"},
			},
		},
		{
			// The chain is unknown when the replacement's image can't be
			// inspected.
			name:         "exited replacement with an unknown chain",
			oldName:      oldName,
			policy:       dockerContainer.RestartPolicyAlways,
			others:       []*container.Container{unknownChain},
			startsOrphan: true,
			wantLog:      []recoveryEntry{{Message: logging.OrphanRecovered, Container: "watchtower"}},
		},
		{
			// The replacement stays, since it may be another instance. Retiring
			// the old container could stop the last running one.
			name:         "exited replacement with an unknown chain that cannot start",
			oldName:      oldName,
			policy:       dockerContainer.RestartPolicyAlways,
			others:       []*container.Container{unknownChain},
			startsOrphan: true,
			startErr:     errDocker,
			renameErr:    errDocker,
			wantErr:      errDocker,
			wantLog:      []recoveryEntry{{Message: logging.OrphanStartFailed, Container: "watchtower"}},
		},
		{
			name:      "exited instance in another scope under the original name",
			oldName:   oldName,
			policy:    dockerContainer.RestartPolicyAlways,
			others:    []*container.Container{exitedOther},
			renameErr: errDocker,
			wantErr:   errDocker,
		},
		{
			name:    "exited replacement that disabled its own restarts",
			oldName: oldName,
			policy:  dockerContainer.RestartPolicyAlways,
			others:  []*container.Container{ownReplacement(dockerContainer.StateExited, dockerContainer.RestartPolicy{Name: dockerContainer.RestartPolicyDisabled})},
		},
		{
			name:          "replacement that can neither start nor be removed",
			oldName:       oldName,
			policy:        dockerContainer.RestartPolicyAlways,
			others:        []*container.Container{ownOrphan},
			startsOrphan:  true,
			startErr:      errDocker,
			removesOrphan: true,
			removeErr:     errDocker,
			wantErr:       errDocker,
			wantLog:       []recoveryEntry{{Message: logging.OrphanStartFailed, Container: "watchtower"}},
		},
		{
			name:         "another container that cannot start under the original name",
			oldName:      oldName,
			policy:       dockerContainer.RestartPolicyAlways,
			others:       []*container.Container{recoveryContainer("orphan-id", "/watchtower", false, "")},
			startsOrphan: true,
			startErr:     errDocker,
			renameErr:    errDocker,
			wantErr:      errDocker,
			wantLog:      []recoveryEntry{{Message: logging.OrphanStartFailed, Container: "watchtower"}},
		},
		{
			name:            "replacement with the wrong image is renamed without a start",
			oldName:         oldName,
			policy:          dockerContainer.RestartPolicyAlways,
			others:          []*container.Container{wrongImage},
			setsOrphanAside: true,
			wantRestored:    true,
			wantLog:         []recoveryEntry{{Message: logging.ReplacedNameRestored, Container: "watchtower"}},
		},
		{
			name:            "replacement with the wrong image shows that a container without restarts is not retired",
			oldName:         oldName,
			policy:          dockerContainer.RestartPolicyDisabled,
			others:          []*container.Container{wrongImageNoRestarts},
			setsOrphanAside: true,
			wantRestored:    true,
			wantLog:         []recoveryEntry{{Message: logging.ReplacedNameRestored, Container: "watchtower"}},
		},
		{
			name:            "replacement with the wrong image that cannot be renamed",
			oldName:         oldName,
			policy:          dockerContainer.RestartPolicyDisabled,
			others:          []*container.Container{wrongImageNoRestarts},
			setsOrphanAside: true,
			setAsideErr:     errDocker,
			wantErr:         errDocker,
		},
		{
			// Only this attempt knows that the container without restarts isn't
			// retired, so it still restores the container.
			name:            "replacement with the wrong image that is already gone",
			oldName:         oldName,
			policy:          dockerContainer.RestartPolicyDisabled,
			others:          []*container.Container{wrongImageNoRestarts},
			setsOrphanAside: true,
			setAsideErr:     cerrdefs.ErrNotFound,
			wantRestored:    true,
			wantLog:         []recoveryEntry{{Message: logging.ReplacedNameRestored, Container: "watchtower"}},
		},
		{
			// The replacement stays, since only it shows the next attempt that
			// the container without restarts isn't retired.
			name:            "failed rename of a container without restarts",
			oldName:         oldName,
			policy:          dockerContainer.RestartPolicyDisabled,
			others:          []*container.Container{wrongImageNoRestarts},
			setsOrphanAside: true,
			renameErr:       errDocker,
			wantErr:         errDocker,
		},
		{
			name:         "next attempt after a failed rename of a container without restarts",
			oldName:      oldName,
			policy:       dockerContainer.RestartPolicyDisabled,
			others:       []*container.Container{setAside},
			wantRestored: true,
			wantLog:      []recoveryEntry{{Message: logging.ReplacedNameRestored, Container: "watchtower"}},
		},
		{
			name:    "retired container stays retired when a later replacement has the wrong image",
			oldName: oldName,
			policy:  dockerContainer.RestartPolicyDisabled,
			others:  []*container.Container{laterWrongImage},
		},
		{
			name:         "replacement that cannot start with restarts already disabled",
			oldName:      oldName,
			policy:       dockerContainer.RestartPolicyDisabled,
			others:       []*container.Container{ownOrphan},
			startsOrphan: true,
			startErr:     errDocker,
			wantLog:      []recoveryEntry{{Message: logging.OrphanStartFailed, Container: "watchtower"}},
		},
		{
			name:    "replacement under the original name",
			oldName: oldName,
			policy:  dockerContainer.RestartPolicyAlways,
			others:  []*container.Container{recoveryContainer("new-id", "/watchtower", true, "")},
		},
		{
			name:    "replacement under another name",
			oldName: oldName,
			policy:  dockerContainer.RestartPolicyAlways,
			others:  []*container.Container{renamedReplacement},
		},
		{
			name:      "original name taken by an instance in another scope",
			oldName:   oldName,
			policy:    dockerContainer.RestartPolicyAlways,
			others:    []*container.Container{recoveryContainer("other-id", "/watchtower", true, "prod")},
			renameErr: errDocker,
			wantErr:   errDocker,
		},
		{
			name:    "restarts already disabled",
			oldName: oldName,
			policy:  dockerContainer.RestartPolicyDisabled,
		},
		{
			name:    "old name without the original name",
			oldName: "watchtower-old-01d000000000",
			policy:  dockerContainer.RestartPolicyAlways,
		},
		{
			name:    "failed listing of a container that cannot be restored",
			oldName: "watchtower-old-01d000000000",
			policy:  dockerContainer.RestartPolicyAlways,
			listErr: errDocker,
		},
		{
			name:    "failed listing of a container to restore",
			oldName: oldName,
			policy:  dockerContainer.RestartPolicyAlways,
			listErr: errDocker,
			wantErr: errDocker,
		},
		{
			name:      "original name taken by an unlisted container",
			oldName:   oldName,
			policy:    dockerContainer.RestartPolicyAlways,
			renameErr: errDocker,
			wantErr:   errDocker,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			old := recoveryContainer(oldID, tt.oldName, true, "")
			old.ContainerInfo().HostConfig.RestartPolicy = dockerContainer.RestartPolicy{Name: tt.policy}

			var listed []*container.Container
			if tt.listErr == nil {
				listed = append([]*container.Container{old}, tt.others...)
			}

			client := mockSelfupdate.NewMockOldInstanceClient(t)
			client.EXPECT().ListLabeledContainers(boundedLiveContext, labels.Watchtower).Return(listed, tt.listErr).Once()

			if tt.startsOrphan {
				client.EXPECT().StartContainerByID(boundedLiveContext, tt.others[0].ID()).Return(tt.startErr).Once()
			}

			if tt.setsPolicy {
				client.EXPECT().SetRestartPolicy(boundedLiveContext, old.ID(), unlessStopped).Return(tt.policyErr).Once()
			}

			if tt.setsOrphanAside {
				client.EXPECT().RenameContainer(boundedLiveContext, tt.others[0].ID(), tt.others[0].OldWatchtowerName()).
					Return(tt.setAsideErr).Once()
			}

			if tt.removesOrphan {
				client.EXPECT().RemoveStoppedContainer(boundedLiveContext, tt.others[0]).Return(tt.removeErr).Once()
			}

			if tt.wantRestored || tt.renameErr != nil {
				client.EXPECT().RenameContainer(boundedLiveContext, old.ID(), "watchtower").Return(tt.renameErr).Once()
			}

			// A container that neither takes its name back nor fails retires.
			if !tt.wantRestored && tt.wantErr == nil {
				client.EXPECT().SetRestartPolicy(boundedLiveContext, old.ID(),
					dockerContainer.RestartPolicy{Name: dockerContainer.RestartPolicyDisabled}).Return(nil).Once()
			}

			ctx, cancel := context.WithCancel(t.Context())
			cancel()

			// The other recovery lines are at debug, so an info capture holds
			// only the line reporting the recovery.
			log, buf := logcapture.NewJSON(zerolog.InfoLevel)
			restored, err := SettleOldInstance(log, ctx, client, old, "", time.Minute)

			require.ErrorIs(t, err, tt.wantErr)
			assert.Equal(t, tt.wantRestored, restored)

			assert.Equal(t, tt.wantLog, logcapture.Entries[recoveryEntry](t, buf.String()))
		})
	}
}

// Test_startOrphanedReplacement verifies which Watchtower replacement in the
// created state it starts. It ignores one that is neither in the scope nor
// the current container's own. When a start fails, it logs the failure and tries
// the next one. The client mocks expect the starts each case makes.
func Test_startOrphanedReplacement(t *testing.T) {
	t.Parallel()

	t.Run("start fails for the orphaned container", func(t *testing.T) {
		t.Parallel()

		t.Run("should report the failure when no other orphan exists", func(t *testing.T) {
			t.Parallel()

			orphaned := recoveryContainer("orphaned-id", "watchtower-xyz", false, "")
			current := recoveryContainer("current-id", "watchtower-old-abc123", true, "")

			client := mockSelfupdate.NewMockOldInstanceClient(t)
			client.EXPECT().StartContainerByID(mock.Anything, container.ContainerID("orphaned-id")).
				Return(context.DeadlineExceeded).Once()

			log, buf := logcapture.NewJSON(zerolog.InfoLevel)
			started := startOrphanedReplacement(log, t.Context(), client, []*container.Container{orphaned, current}, current, "")
			assert.False(t, started)

			// No Watchtower may run once the old instance exits, so the failure
			// is reported at error with its cause.
			type failureEntry struct {
				Level   string `json:"level"`
				Message string `json:"message"`
				Error   string `json:"error"`
			}

			want := []failureEntry{{
				Level:   "error",
				Message: logging.OrphanStartFailed,
				Error:   context.DeadlineExceeded.Error(),
			}}
			assert.Equal(t, want, logcapture.Entries[failureEntry](t, buf.String()))
		})

		t.Run("should start the next orphan", func(t *testing.T) {
			t.Parallel()

			first := recoveryContainer("first-orphan-id", "watchtower-xyz", false, "")
			second := recoveryContainer("second-orphan-id", "watchtower-abc", false, "")
			current := recoveryContainer("current-id", "watchtower-old-abc123", true, "")

			client := mockSelfupdate.NewMockOldInstanceClient(t)
			client.EXPECT().StartContainerByID(mock.Anything, container.ContainerID("first-orphan-id")).
				Return(context.DeadlineExceeded).Once()
			client.EXPECT().StartContainerByID(mock.Anything, container.ContainerID("second-orphan-id")).
				Return(nil).Once()

			// The attempts log at debug, so an info capture holds the failed
			// start of the first orphan and the recovery of the second.
			log, buf := logcapture.NewJSON(zerolog.InfoLevel)
			started := startOrphanedReplacement(log, t.Context(), client, []*container.Container{first, second, current}, current, "")
			assert.True(t, started)

			type recoveryEntry struct {
				Level     string `json:"level"`
				Message   string `json:"message"`
				Container string `json:"container"`
				ID        string `json:"id"`
			}

			want := []recoveryEntry{
				{
					Level:     "error",
					Message:   logging.OrphanStartFailed,
					Container: "watchtower-xyz",
					ID:        container.ContainerID("first-orphan-id").ShortID(),
				},
				{
					Level:     "info",
					Message:   logging.OrphanRecovered,
					Container: "watchtower-abc",
					ID:        container.ContainerID("second-orphan-id").ShortID(),
				},
			}
			assert.Equal(t, want, logcapture.Entries[recoveryEntry](t, buf.String()))
		})
	})

	t.Run("the orphaned container is in a different scope", func(t *testing.T) {
		t.Parallel()

		t.Run("should not start it", func(t *testing.T) {
			t.Parallel()

			orphaned := recoveryContainer("orphaned-id", "watchtower-xyz", false, "scope-b")
			current := recoveryContainer("current-id", "watchtower-old-abc123", true, "scope-a")

			client := mockSelfupdate.NewMockOldInstanceClient(t)

			started := startOrphanedReplacement(newTestLogger(t), t.Context(), client, []*container.Container{orphaned, current}, current, "scope-a")
			assert.False(t, started)
		})
	})

	t.Run("the current container has no scope and the orphaned container has an explicit scope", func(t *testing.T) {
		t.Parallel()

		t.Run("should not start it", func(t *testing.T) {
			t.Parallel()

			orphaned := recoveryContainer("orphaned-id", "watchtower-xyz", false, "scope-b")
			current := recoveryContainer("current-id", "watchtower-old-abc123", true, "")

			client := mockSelfupdate.NewMockOldInstanceClient(t)

			started := startOrphanedReplacement(newTestLogger(t), t.Context(), client, []*container.Container{orphaned, current}, current, "")
			assert.False(t, started)
		})
	})

	t.Run("the scope differs from the old container's scope label", func(t *testing.T) {
		t.Parallel()

		t.Run("should start only its own replacement", func(t *testing.T) {
			t.Parallel()

			// The old instance runs in the scope "prod" although its container
			// has no scope label. Another, unscoped instance left a replacement
			// in the created state, which is not in that scope. The old
			// instance's own replacement names it in its chain label.
			other := recoveryContainer("other-id", "watchtower-other", false, "")
			current := recoveryContainer("current-id", "watchtower-old-abc123", true, "")
			own := recoveryContainer("own-id", "watchtower", false, "")
			own.SetLabel(labels.ContainerChain, "current-id")

			client := mockSelfupdate.NewMockOldInstanceClient(t)
			client.EXPECT().StartContainerByID(mock.Anything, container.ContainerID("own-id")).Return(nil).Once()

			started := startOrphanedReplacement(newTestLogger(t), t.Context(), client, []*container.Container{other, own, current}, current, "prod")
			assert.True(t, started)
		})
	})
}

// Test_retireOldInstance verifies that an old Watchtower container gets the
// restart policy "no" so that Docker doesn't start it again. When that fails,
// it gets an old name without its original name, unless it already has one. A
// policy change that times out leaves the rename its full timeout. Failures are
// logged at debug.
func Test_retireOldInstance(t *testing.T) {
	t.Parallel()

	const (
		oldID       = "01d0000000000000000000000000000000000000000000000000000000000000"
		retiredName = "watchtower-old-01d000000000"
	)

	// failureEntry is a logged failure and its cause.
	type failureEntry struct {
		Level   string `json:"level"`
		Message string `json:"message"`
		Error   string `json:"error"`
	}

	errRefused := errors.New("update refused")

	policyFailure := failureEntry{
		Level:   "debug",
		Message: "Failed to disable the restart policy of the old Watchtower container",
		Error:   "update refused",
	}
	renameFailure := failureEntry{
		Level:   "debug",
		Message: "Failed to remove the original name from the old Watchtower container's name",
		Error:   "rename refused",
	}

	tests := []struct {
		name string
		// oldName is the old container's current name.
		oldName   string
		updateErr error
		// renames expects the rename, which returns renameErr.
		renames   bool
		renameErr error
		wantLog   []failureEntry
	}{
		{name: "the update succeeds", oldName: retiredName + "-watchtower"},
		{
			name:      "the update fails",
			oldName:   retiredName + "-watchtower",
			updateErr: errRefused,
			renames:   true,
			wantLog:   []failureEntry{policyFailure},
		},
		{
			name:      "the update and the rename fail",
			oldName:   retiredName + "-watchtower",
			updateErr: errRefused,
			renames:   true,
			renameErr: errors.New("rename refused"),
			wantLog:   []failureEntry{policyFailure, renameFailure},
		},
		{
			name:      "the update fails without the original name",
			oldName:   retiredName,
			updateErr: errRefused,
			wantLog:   []failureEntry{policyFailure},
		},
		{
			name:      "the update times out",
			oldName:   retiredName + "-watchtower",
			updateErr: context.DeadlineExceeded,
			renames:   true,
			wantLog: []failureEntry{{
				Level:   "debug",
				Message: policyFailure.Message,
				Error:   context.DeadlineExceeded.Error(),
			}},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				oldContainer := recoveryContainer(oldID, tt.oldName, true, "")

				client := mockSelfupdate.NewMockRetireClient(t)
				client.EXPECT().SetRestartPolicy(boundedLiveContext, oldContainer.ID(),
					dockerContainer.RestartPolicy{Name: dockerContainer.RestartPolicyDisabled}).
					RunAndReturn(func(ctx context.Context, _ container.ContainerID, _ dockerContainer.RestartPolicy) error {
						if errors.Is(tt.updateErr, context.DeadlineExceeded) {
							<-ctx.Done()
						}

						return tt.updateErr
					}).Once()

				if tt.renames {
					client.EXPECT().RenameContainer(boundedLiveContext, oldContainer.ID(), retiredName).Return(tt.renameErr).Once()
				}

				ctx, cancel := context.WithCancel(t.Context())
				cancel()

				log, buf := logcapture.NewJSON(zerolog.DebugLevel)
				retireOldInstance(log, ctx, oldContainer, client, time.Minute)

				assert.Equal(t, tt.wantLog, logcapture.Entries[failureEntry](t, buf.String()))
			})
		})
	}
}
