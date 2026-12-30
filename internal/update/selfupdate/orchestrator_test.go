package selfupdate

import (
	"cmp"
	"context"
	"errors"
	"fmt"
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

	"github.com/nicholas-fedor/watchtower/internal/container"
	"github.com/nicholas-fedor/watchtower/internal/testutil/logcapture"
	mockUpdate "github.com/nicholas-fedor/watchtower/internal/update/mocks"
	mockSelfupdate "github.com/nicholas-fedor/watchtower/internal/update/selfupdate/mocks"
)

// Containers and settings used by the orchestrator tests.
const (
	orchestratorOldID        = "01d0000000000000000000000000000000000000000000000000000000000000"
	orchestratorNewID        = "0e00000000000000000000000000000000000000000000000000000000000000"
	orchestratorOldName      = "/watchtower"
	orchestratorRenamedName  = "watchtower-old-01d000000000-watchtower"
	orchestratorOriginalName = "watchtower"
	orchestratorNewImage     = "watchtower:v2"
	orchestratorOldImage     = "watchtower:v1"
)

// renameAway is the recorded call that gives the old container its old name.
const renameAway = "RenameContainer 01d to " + orchestratorRenamedName

// Errors returned by the Docker client in the orchestrator tests.
var (
	errOrchestratorTestDocker   = errors.New("docker daemon error")
	errOrchestratorTestNotFound = cerrdefs.ErrNotFound.WithMessage("no such container")
)

// orchestratorContainer returns a Watchtower container with the given ID,
// name, and running state.
func orchestratorContainer(id, name string, running bool) *container.Container {
	return mockUpdate.CreateMockContainerWithConfig(
		id,
		name,
		orchestratorOldImage,
		running,
		false,
		time.Now(),
		&dockerContainer.Config{
			Image:  orchestratorOldImage,
			Labels: map[string]string{"com.centurylinklabs.watchtower": "true"},
		},
	)
}

// orchestratorCalls returns the Docker client calls in the order they were
// made, each with the container or image it targeted.
func orchestratorCalls(client *mockSelfupdate.MockHandoffClient) []string {
	calls := make([]string, 0, len(client.Calls))

	for _, call := range client.Calls {
		var target string

		switch call.Method {
		case "GetContainer", "StartContainerByID":
			target = string(call.Arguments.Get(1).(container.ContainerID))[:3]
		case "SetRestartPolicy":
			target = call.Arguments.Get(1).(container.ContainerID).ShortID()[:3] + " to " +
				string(call.Arguments.Get(2).(dockerContainer.RestartPolicy).Name)
		case "RenameContainer":
			target = call.Arguments.Get(1).(container.ContainerID).ShortID()[:3] + " to " + call.Arguments.String(2)
		case "StopContainer", "RemoveContainer", "CreateContainer", "StopAndRemoveContainer":
			target = call.Arguments.Get(1).(*container.Container).ID().ShortID()[:3]
		case "RemoveImageByID":
			target = strings.Join(call.Arguments.Get(2).([]string), ", ")
		}

		calls = append(calls, call.Method+" "+target)
	}

	return calls
}

// TestReadOrchestratorEnv verifies how the orchestrator reads its settings
// from the environment, and that it rejects an old container ID, network
// container or cleanup value that Watchtower would never write.
func TestReadOrchestratorEnv(t *testing.T) {
	complete := map[string]string{
		"WT_ORCHESTRATOR_OLD_ID":            orchestratorOldID,
		"WT_ORCHESTRATOR_NEW_IMAGE":         orchestratorNewImage,
		"WT_ORCHESTRATOR_NEW_IMAGE_NAME":    "watchtower:git-0123456",
		"WT_ORCHESTRATOR_NEW_IMAGE_ID":      "sha256:accepted",
		"WT_ORCHESTRATOR_GIT_COMMIT":        "abc1234",
		"WT_ORCHESTRATOR_GIT_TAG":           "v1.2.3",
		"WT_ORCHESTRATOR_ORIGINAL_NAME":     orchestratorOriginalName,
		"WT_ORCHESTRATOR_CLEANUP":           "true",
		"WT_ORCHESTRATOR_NETWORK_CONTAINER": "vpn",
	}

	tests := []struct {
		name     string
		override map[string]string
		// wantErr is the sentinel the read fails with, and wantVar the variable
		// its message names.
		wantErr   error
		wantVar   string
		wantOldID string
		// wantImage is the new image. Empty means the separate image name.
		wantImage   string
		wantNetwork string
		wantCleanup bool
	}{
		{
			name:        "all variables set",
			wantOldID:   orchestratorOldID,
			wantNetwork: "vpn",
			wantCleanup: true,
		},
		{
			name:        "an older instance passes no separate image name",
			override:    map[string]string{"WT_ORCHESTRATOR_NEW_IMAGE_NAME": ""},
			wantOldID:   orchestratorOldID,
			wantImage:   orchestratorNewImage,
			wantNetwork: "vpn",
			wantCleanup: true,
		},
		{
			name:        "network container is optional",
			override:    map[string]string{"WT_ORCHESTRATOR_NETWORK_CONTAINER": ""},
			wantOldID:   orchestratorOldID,
			wantCleanup: true,
		},
		{
			name:        "single-character Podman name",
			override:    map[string]string{"WT_ORCHESTRATOR_NETWORK_CONTAINER": "v"},
			wantOldID:   orchestratorOldID,
			wantNetwork: "v",
			wantCleanup: true,
		},
		{
			name:        "network container ID",
			override:    map[string]string{"WT_ORCHESTRATOR_NETWORK_CONTAINER": orchestratorOldID},
			wantOldID:   orchestratorOldID,
			wantNetwork: orchestratorOldID,
			wantCleanup: true,
		},
		{
			name:     "network container is not a container name",
			override: map[string]string{"WT_ORCHESTRATOR_NETWORK_CONTAINER": "vpn;rm -rf /"},
			wantErr:  errOrchestratorInvalidEnv,
			wantVar:  "WT_ORCHESTRATOR_NETWORK_CONTAINER",
		},
		{
			name:     "old ID missing",
			override: map[string]string{"WT_ORCHESTRATOR_OLD_ID": ""},
			wantErr:  errOrchestratorMissingEnv,
			wantVar:  "WT_ORCHESTRATOR_OLD_ID",
		},
		{
			name:     "new image missing",
			override: map[string]string{"WT_ORCHESTRATOR_NEW_IMAGE": ""},
			wantErr:  errOrchestratorMissingEnv,
			wantVar:  "WT_ORCHESTRATOR_NEW_IMAGE",
		},
		{
			name:     "original name missing",
			override: map[string]string{"WT_ORCHESTRATOR_ORIGINAL_NAME": ""},
			wantErr:  errOrchestratorMissingEnv,
			wantVar:  "WT_ORCHESTRATOR_ORIGINAL_NAME",
		},
		{
			name:        "empty cleanup value reads as false",
			override:    map[string]string{"WT_ORCHESTRATOR_CLEANUP": ""},
			wantOldID:   orchestratorOldID,
			wantNetwork: "vpn",
		},
		{
			name:     "malformed cleanup value",
			override: map[string]string{"WT_ORCHESTRATOR_CLEANUP": "yes please"},
			wantErr:  errOrchestratorInvalidEnv,
			wantVar:  "WT_ORCHESTRATOR_CLEANUP",
		},
		{
			name:     "old ID is not a container ID",
			override: map[string]string{"WT_ORCHESTRATOR_OLD_ID": "not-a-container-id"},
			wantErr:  errOrchestratorInvalidEnv,
			wantVar:  "WT_ORCHESTRATOR_OLD_ID",
		},
		{
			name:     "old ID is a short ID",
			override: map[string]string{"WT_ORCHESTRATOR_OLD_ID": orchestratorOldID[:12]},
			wantErr:  errOrchestratorInvalidEnv,
			wantVar:  "WT_ORCHESTRATOR_OLD_ID",
		},
		{
			name:     "old ID is uppercase",
			override: map[string]string{"WT_ORCHESTRATOR_OLD_ID": strings.ToUpper(orchestratorOldID)},
			wantErr:  errOrchestratorInvalidEnv,
			wantVar:  "WT_ORCHESTRATOR_OLD_ID",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for key, value := range complete {
				if override, ok := tt.override[key]; ok {
					value = override
				}

				t.Setenv(key, value)
			}

			env, err := readOrchestratorEnv()
			if tt.wantErr != nil {
				require.ErrorIs(t, err, tt.wantErr)
				assert.Contains(t, err.Error(), tt.wantVar)

				return
			}

			require.NoError(t, err)
			assert.Equal(t, orchestratorEnv{
				oldID:            tt.wantOldID,
				newImage:         cmp.Or(tt.wantImage, "watchtower:git-0123456"),
				newImageID:       "sha256:accepted",
				gitCommit:        "abc1234",
				gitTag:           "v1.2.3",
				originalName:     orchestratorOriginalName,
				networkContainer: tt.wantNetwork,
				cleanup:          tt.wantCleanup,
			}, env)
		})
	}
}

// TestOrchestrateSelfUpdate_Handoff records the Docker calls the orchestrator
// makes for each outcome of the handoff, showing what it restores, starts,
// cleans up, or leaves behind when a step fails. The old container runs until
// its replacement exists, and one with the "unless-stopped" restart policy has
// "always" while it is stopped.
func TestOrchestrateSelfUpdate_Handoff(t *testing.T) {
	tests := []struct {
		name string
		// oldName is the old container's name. Empty means the original name.
		oldName string
		// autoRemove gives the old container the Docker AutoRemove option.
		autoRemove bool
		// policy is the old container's restart policy. Empty means none.
		policy    dockerContainer.RestartPolicyMode
		cleanup   bool
		setup     func(client *mockSelfupdate.MockHandoffClient, old *container.Container)
		wantErr   error
		wantCalls []string
	}{
		{
			name: "old container not found",
			setup: func(client *mockSelfupdate.MockHandoffClient, _ *container.Container) {
				client.EXPECT().GetContainer(mock.Anything, container.ContainerID(orchestratorOldID)).
					Return(nil, errOrchestratorTestNotFound)
			},
			wantErr:   errOrchestratorOldContainerNotFound,
			wantCalls: []string{"GetContainer 01d"},
		},
		{
			name: "old container inspect fails",
			setup: func(client *mockSelfupdate.MockHandoffClient, _ *container.Container) {
				client.EXPECT().GetContainer(mock.Anything, container.ContainerID(orchestratorOldID)).
					Return(nil, errOrchestratorTestDocker)
			},
			wantErr:   errOrchestratorTestDocker,
			wantCalls: []string{"GetContainer 01d"},
		},
		{
			// The "always" policy already restarts a stopped container, and the
			// handoff leaves it alone.
			name:   "success removes the renamed old container",
			policy: dockerContainer.RestartPolicyAlways,
			setup: func(client *mockSelfupdate.MockHandoffClient, old *container.Container) {
				expectHandoffSuccess(client, old)
			},
			wantCalls: []string{
				"GetContainer 01d",
				renameAway,
				"CreateContainer 01d",
				"StopContainer 01d",
				"StartContainerByID 0e0",
				"GetContainer 0e0",
				"RemoveContainer 01d",
			},
		},
		{
			name:    "success removes the old image when cleanup is set",
			cleanup: true,
			setup: func(client *mockSelfupdate.MockHandoffClient, old *container.Container) {
				expectHandoffSuccess(client, old)
				client.EXPECT().RemoveImageByID(mock.Anything, container.ImageID(orchestratorOldImage), []string{orchestratorOldImage}).
					Return(nil).Once()
			},
			wantCalls: []string{
				"GetContainer 01d",
				renameAway,
				"CreateContainer 01d",
				"StopContainer 01d",
				"StartContainerByID 0e0",
				"GetContainer 0e0",
				"RemoveContainer 01d",
				"RemoveImageByID " + orchestratorOldImage,
			},
		},
		{
			name:   "unless-stopped old container restarts always while it is stopped",
			policy: dockerContainer.RestartPolicyUnlessStopped,
			setup: func(client *mockSelfupdate.MockHandoffClient, old *container.Container) {
				expectHandoffSuccess(client, old)
				client.EXPECT().SetRestartPolicy(mock.Anything, old.ID(), mock.Anything).Return(nil).Once()
			},
			wantCalls: []string{
				"GetContainer 01d",
				renameAway,
				"CreateContainer 01d",
				"SetRestartPolicy 01d to always",
				"StopContainer 01d",
				"StartContainerByID 0e0",
				"GetContainer 0e0",
				"RemoveContainer 01d",
			},
		},
		{
			name:   "failed restart policy change does not end the handoff",
			policy: dockerContainer.RestartPolicyUnlessStopped,
			setup: func(client *mockSelfupdate.MockHandoffClient, old *container.Container) {
				expectHandoffSuccess(client, old)
				client.EXPECT().SetRestartPolicy(mock.Anything, old.ID(), mock.Anything).Return(errOrchestratorTestDocker).Once()
			},
			wantCalls: []string{
				"GetContainer 01d",
				renameAway,
				"CreateContainer 01d",
				"SetRestartPolicy 01d to always",
				"StopContainer 01d",
				"StartContainerByID 0e0",
				"GetContainer 0e0",
				"RemoveContainer 01d",
			},
		},
		{
			name:    "old container already renamed keeps its name while its replacement takes the original",
			oldName: orchestratorRenamedName,
			setup: func(client *mockSelfupdate.MockHandoffClient, old *container.Container) {
				expectOldInspect(client, old)
				expectNewCreate(client, old, nil)
				expectOldStop(client, old, nil)
				expectStart(client, orchestratorNewID, nil)
				expectNewInspect(client, true)
				client.EXPECT().RemoveContainer(mock.Anything, old).Return(nil).Once()
			},
			wantCalls: []string{
				"GetContainer 01d",
				"CreateContainer 01d",
				"StopContainer 01d",
				"StartContainerByID 0e0",
				"GetContainer 0e0",
				"RemoveContainer 01d",
			},
		},
		{
			name: "old container gone before the stop skips the removal",
			setup: func(client *mockSelfupdate.MockHandoffClient, old *container.Container) {
				expectOldInspect(client, old)
				expectOldRename(client, old, nil)
				expectNewCreate(client, old, nil)
				expectOldStop(client, old, errOrchestratorTestNotFound)
				expectStart(client, orchestratorNewID, nil)
				expectNewInspect(client, true)
			},
			wantCalls: []string{
				"GetContainer 01d",
				renameAway,
				"CreateContainer 01d",
				"StopContainer 01d",
				"StartContainerByID 0e0",
				"GetContainer 0e0",
			},
		},
		{
			name:       "AutoRemove old container is removed with the stop",
			autoRemove: true,
			setup: func(client *mockSelfupdate.MockHandoffClient, old *container.Container) {
				expectOldInspect(client, old)
				expectOldRename(client, old, nil)
				expectNewCreate(client, old, nil)
				client.EXPECT().StopAndRemoveContainer(mock.Anything, old, orchestratorStopTimeout).Return(nil).Once()
				expectStart(client, orchestratorNewID, nil)
				expectNewInspect(client, true)
			},
			wantCalls: []string{
				"GetContainer 01d",
				renameAway,
				"CreateContainer 01d",
				"StopAndRemoveContainer 01d",
				"StartContainerByID 0e0",
				"GetContainer 0e0",
			},
		},
		{
			name:       "failed start after an AutoRemove old container leaves nothing to restore",
			autoRemove: true,
			setup: func(client *mockSelfupdate.MockHandoffClient, old *container.Container) {
				expectOldInspect(client, old)
				expectOldRename(client, old, nil)
				expectNewCreate(client, old, nil)
				client.EXPECT().StopAndRemoveContainer(mock.Anything, old, orchestratorStopTimeout).Return(nil).Once()
				expectStart(client, orchestratorNewID, errOrchestratorTestDocker)
				expectNewRemoval(client)
			},
			wantErr: errOrchestratorTestDocker,
			wantCalls: []string{
				"GetContainer 01d",
				renameAway,
				"CreateContainer 01d",
				"StopAndRemoveContainer 01d",
				"StartContainerByID 0e0",
				"GetContainer 0e0",
				"StopAndRemoveContainer 0e0",
			},
		},
		{
			name: "stop error with the old container already stopped continues",
			setup: func(client *mockSelfupdate.MockHandoffClient, old *container.Container) {
				expectOldInspect(client, old)
				expectOldRename(client, old, nil)
				expectNewCreate(client, old, nil)
				expectOldStop(client, old, errOrchestratorTestDocker)
				expectOldInspect(client, orchestratorContainer(orchestratorOldID, orchestratorRenamedName, false))
				expectStart(client, orchestratorNewID, nil)
				expectNewInspect(client, true)
				client.EXPECT().RemoveContainer(mock.Anything, old).Return(nil).Once()
			},
			wantCalls: []string{
				"GetContainer 01d",
				renameAway,
				"CreateContainer 01d",
				"StopContainer 01d",
				"GetContainer 01d",
				"StartContainerByID 0e0",
				"GetContainer 0e0",
				"RemoveContainer 01d",
			},
		},
		{
			name:   "stop error with the old container still running restores it",
			policy: dockerContainer.RestartPolicyUnlessStopped,
			setup: func(client *mockSelfupdate.MockHandoffClient, old *container.Container) {
				expectOldInspect(client, old)
				expectOldRename(client, old, nil)
				expectNewCreate(client, old, nil)
				expectOldStop(client, old, errOrchestratorTestDocker)
				expectOldInspect(client, orchestratorContainer(orchestratorOldID, orchestratorRenamedName, true))
				expectRestore(client, old)
				client.EXPECT().SetRestartPolicy(mock.Anything, old.ID(), mock.Anything).Return(nil).Twice()
			},
			wantErr: errOrchestratorTestDocker,
			wantCalls: []string{
				"GetContainer 01d",
				renameAway,
				"CreateContainer 01d",
				"SetRestartPolicy 01d to always",
				"StopContainer 01d",
				"GetContainer 01d",
				"GetContainer 0e0",
				"StopAndRemoveContainer 0e0",
				"RenameContainer 01d to watchtower",
				"StartContainerByID 01d",
				"SetRestartPolicy 01d to unless-stopped",
			},
		},
		{
			name: "rename failure leaves the old container running",
			setup: func(client *mockSelfupdate.MockHandoffClient, old *container.Container) {
				expectOldInspect(client, old)
				expectOldRename(client, old, errOrchestratorTestDocker)
			},
			wantErr:   errOrchestratorTestDocker,
			wantCalls: []string{"GetContainer 01d", renameAway},
		},
		{
			name: "create failure gives the running old container its name back",
			setup: func(client *mockSelfupdate.MockHandoffClient, old *container.Container) {
				expectOldInspect(client, old)
				expectOldRename(client, old, nil)
				expectNewCreate(client, old, errOrchestratorTestDocker)
				expectOldRenameBack(client, old, nil)
			},
			wantErr: errOrchestratorTestDocker,
			wantCalls: []string{
				"GetContainer 01d",
				renameAway,
				"CreateContainer 01d",
				"RenameContainer 01d to watchtower",
			},
		},
		{
			name: "create failure reports a failed rename back",
			setup: func(client *mockSelfupdate.MockHandoffClient, old *container.Container) {
				expectOldInspect(client, old)
				expectOldRename(client, old, nil)
				expectNewCreate(client, old, errOrchestratorTestDocker)
				expectOldRenameBack(client, old, errOrchestratorTestDocker)
			},
			wantErr: errNameNotRestored,
			wantCalls: []string{
				"GetContainer 01d",
				renameAway,
				"CreateContainer 01d",
				"RenameContainer 01d to watchtower",
			},
		},
		{
			name: "new container that stops after starting is removed and the old one restored",
			setup: func(client *mockSelfupdate.MockHandoffClient, old *container.Container) {
				expectOldInspect(client, old)
				expectOldRename(client, old, nil)
				expectNewCreate(client, old, nil)
				expectOldStop(client, old, nil)
				expectStart(client, orchestratorNewID, nil)
				expectNewInspect(client, false)
				expectRestore(client, old)
			},
			wantErr: errNewContainerNotRunning,
			wantCalls: []string{
				"GetContainer 01d",
				renameAway,
				"CreateContainer 01d",
				"StopContainer 01d",
				"StartContainerByID 0e0",
				"GetContainer 0e0",
				"GetContainer 0e0",
				"StopAndRemoveContainer 0e0",
				"RenameContainer 01d to watchtower",
				"StartContainerByID 01d",
			},
		},
		{
			// The policy comes back last, since Docker doesn't restart a
			// stopped container with it.
			name:   "new container that fails to start is removed and the old one restored",
			policy: dockerContainer.RestartPolicyUnlessStopped,
			setup: func(client *mockSelfupdate.MockHandoffClient, old *container.Container) {
				expectOldInspect(client, old)
				expectOldRename(client, old, nil)
				expectNewCreate(client, old, nil)
				expectOldStop(client, old, nil)
				expectStart(client, orchestratorNewID, errOrchestratorTestDocker)
				expectRestore(client, old)
				client.EXPECT().SetRestartPolicy(mock.Anything, old.ID(), mock.Anything).Return(nil).Twice()
			},
			wantErr: errOrchestratorTestDocker,
			wantCalls: []string{
				"GetContainer 01d",
				renameAway,
				"CreateContainer 01d",
				"SetRestartPolicy 01d to always",
				"StopContainer 01d",
				"StartContainerByID 0e0",
				"GetContainer 0e0",
				"StopAndRemoveContainer 0e0",
				"RenameContainer 01d to watchtower",
				"StartContainerByID 01d",
				"SetRestartPolicy 01d to unless-stopped",
			},
		},
		{
			name: "old container starts under its old name when the rename back fails",
			setup: func(client *mockSelfupdate.MockHandoffClient, old *container.Container) {
				expectOldInspect(client, old)
				expectOldRename(client, old, nil)
				expectNewCreate(client, old, nil)
				expectOldStop(client, old, nil)
				expectStart(client, orchestratorNewID, errOrchestratorTestDocker)
				expectNewRemoval(client)
				expectOldRenameBack(client, old, errOrchestratorTestDocker)
				expectStart(client, orchestratorOldID, nil)
			},
			wantErr: errNameNotRestored,
			wantCalls: []string{
				"GetContainer 01d",
				renameAway,
				"CreateContainer 01d",
				"StopContainer 01d",
				"StartContainerByID 0e0",
				"GetContainer 0e0",
				"StopAndRemoveContainer 0e0",
				"RenameContainer 01d to watchtower",
				"StartContainerByID 01d",
			},
		},
		{
			// With the "always" policy, Docker still starts the container
			// again after a failed restart.
			name:   "failed restart of the old container keeps the always policy",
			policy: dockerContainer.RestartPolicyUnlessStopped,
			setup: func(client *mockSelfupdate.MockHandoffClient, old *container.Container) {
				expectOldInspect(client, old)
				expectOldRename(client, old, nil)
				expectNewCreate(client, old, nil)
				client.EXPECT().SetRestartPolicy(mock.Anything, old.ID(), mock.Anything).Return(nil).Once()
				expectOldStop(client, old, nil)
				expectStart(client, orchestratorNewID, errOrchestratorTestDocker)
				expectNewRemoval(client)
				expectOldRenameBack(client, old, nil)
				expectStart(client, orchestratorOldID, errOrchestratorTestNotFound)
			},
			wantErr: errNotRestarted,
			wantCalls: []string{
				"GetContainer 01d",
				renameAway,
				"CreateContainer 01d",
				"SetRestartPolicy 01d to always",
				"StopContainer 01d",
				"StartContainerByID 0e0",
				"GetContainer 0e0",
				"StopAndRemoveContainer 0e0",
				"RenameContainer 01d to watchtower",
				"StartContainerByID 01d",
			},
		},
		{
			name: "failure to remove the old container retires it and still succeeds",
			setup: func(client *mockSelfupdate.MockHandoffClient, old *container.Container) {
				expectOldInspect(client, old)
				expectOldRename(client, old, nil)
				expectNewCreate(client, old, nil)
				expectOldStop(client, old, nil)
				expectStart(client, orchestratorNewID, nil)
				expectNewInspect(client, true)
				client.EXPECT().RemoveContainer(mock.Anything, old).Return(errOrchestratorTestDocker).Once()
				client.EXPECT().SetRestartPolicy(mock.Anything, old.ID(), mock.Anything).Return(nil).Once()
			},
			wantCalls: []string{
				"GetContainer 01d",
				renameAway,
				"CreateContainer 01d",
				"StopContainer 01d",
				"StartContainerByID 0e0",
				"GetContainer 0e0",
				"RemoveContainer 01d",
				"SetRestartPolicy 01d to no",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			oldName := tt.oldName
			if oldName == "" {
				oldName = orchestratorOldName
			}

			old := orchestratorContainer(orchestratorOldID, oldName, true)
			old.ContainerInfo().HostConfig.AutoRemove = tt.autoRemove
			old.ContainerInfo().HostConfig.RestartPolicy = dockerContainer.RestartPolicy{Name: tt.policy}

			client := mockSelfupdate.NewMockHandoffClient(t)
			tt.setup(client, old)

			log, logBuf := logcapture.NewJSON(zerolog.DebugLevel)

			env := handoffEnv()
			env.cleanup = tt.cleanup

			err := orchestrateSelfUpdate(log, t.Context(), client, env)

			switch {
			case tt.wantErr == nil:
				require.NoError(t, err)
			case errors.Is(tt.wantErr, errOrchestratorTestDocker):
				// A failed client call already names its step, so the
				// orchestrator returns the client's error unchanged.
				require.Same(t, tt.wantErr, err)
			default:
				require.ErrorIs(t, err, tt.wantErr)
			}

			assert.Equal(t, tt.wantCalls, orchestratorCalls(client))
			// RunOrchestrator reports the returned error, so no step does.
			assert.Empty(t, logcapture.Messages(t, logBuf.String(), "error"))
		})
	}
}

// TestOrchestrateSelfUpdate_StopSignal verifies that a stop signal during the
// handoff never leaves Watchtower without a running instance. A signal before
// the stop begins leaves the old container running and removes a replacement
// that exists by then. A signal while Docker stops the old container lets the
// stop finish on a context of its own. The replacement then starts on a live
// context and the handoff completes, also when Docker deletes the old container
// on stop. A signal during the replacement's start doesn't end the handoff
// either, and one during the final removal still lets a failed removal retire
// the old container.
func TestOrchestrateSelfUpdate_StopSignal(t *testing.T) {
	t.Parallel()

	// requireLive fails the test when a call that must outlast the stop
	// signal receives an ended context.
	requireLive := func(t *testing.T, ctx context.Context) {
		t.Helper()
		require.NoError(t, ctx.Err(), "the call received an ended context")
	}

	tests := []struct {
		name string
		// autoRemove gives the old container the Docker AutoRemove option.
		autoRemove bool
		setup      func(t *testing.T, client *mockSelfupdate.MockHandoffClient, old *container.Container, cancel context.CancelFunc)
		// wantErr is the error the handoff returns. Nil means it completes.
		wantErr   error
		wantCalls []string
	}{
		{
			name: "before the replacement exists",
			setup: func(_ *testing.T, client *mockSelfupdate.MockHandoffClient, old *container.Container, cancel context.CancelFunc) {
				client.EXPECT().GetContainer(mock.Anything, old.ID()).
					RunAndReturn(func(context.Context, container.ContainerID) (*container.Container, error) {
						cancel()

						return old, nil
					}).Once()
				client.EXPECT().RenameContainer(boundedLiveContext, old.ID(), orchestratorRenamedName).Return(nil).Once()
				// The Docker client fails every call made on an ended context.
				client.EXPECT().CreateContainer(mock.Anything, old, orchestratorOriginalName).
					RunAndReturn(func(ctx context.Context, _ *container.Container, _ string) (container.ContainerID, error) {
						return "", ctx.Err()
					}).Once()
				client.EXPECT().RenameContainer(boundedLiveContext, old.ID(), orchestratorOriginalName).Return(nil).Once()
			},
			wantErr: context.Canceled,
			wantCalls: []string{
				"GetContainer 01d",
				renameAway,
				"CreateContainer 01d",
				"RenameContainer 01d to watchtower",
			},
		},
		{
			name: "before the stop begins",
			setup: func(_ *testing.T, client *mockSelfupdate.MockHandoffClient, old *container.Container, cancel context.CancelFunc) {
				expectOldInspect(client, old)
				expectOldRename(client, old, nil)
				client.EXPECT().CreateContainer(mock.Anything, old, orchestratorOriginalName).
					RunAndReturn(func(context.Context, *container.Container, string) (container.ContainerID, error) {
						cancel()

						return container.ContainerID(orchestratorNewID), nil
					}).Once()
				expectRestore(client, old)
			},
			wantErr: context.Canceled,
			wantCalls: []string{
				"GetContainer 01d",
				renameAway,
				"CreateContainer 01d",
				"GetContainer 0e0",
				"StopAndRemoveContainer 0e0",
				"RenameContainer 01d to watchtower",
				"StartContainerByID 01d",
			},
		},
		{
			name: "while the old container stops",
			setup: func(t *testing.T, client *mockSelfupdate.MockHandoffClient, old *container.Container, cancel context.CancelFunc) {
				t.Helper()

				expectOldInspect(client, old)
				expectOldRename(client, old, nil)
				expectNewCreate(client, old, nil)
				client.EXPECT().StopContainer(mock.Anything, old, orchestratorStopTimeout).
					RunAndReturn(func(ctx context.Context, _ *container.Container, _ time.Duration) error {
						cancel()
						requireLive(t, ctx)

						return nil
					}).Once()
				client.EXPECT().StartContainerByID(boundedLiveContext, container.ContainerID(orchestratorNewID)).Return(nil).Once()
				client.EXPECT().GetContainer(boundedLiveContext, container.ContainerID(orchestratorNewID)).
					Return(orchestratorContainer(orchestratorNewID, "/watchtower", true), nil).Once()
				client.EXPECT().RemoveContainer(boundedLiveContext, old).Return(nil).Once()
			},
			wantCalls: []string{
				"GetContainer 01d",
				renameAway,
				"CreateContainer 01d",
				"StopContainer 01d",
				"StartContainerByID 0e0",
				"GetContainer 0e0",
				"RemoveContainer 01d",
			},
		},
		{
			name: "while the replacement starts",
			setup: func(t *testing.T, client *mockSelfupdate.MockHandoffClient, old *container.Container, cancel context.CancelFunc) {
				t.Helper()

				expectOldInspect(client, old)
				expectOldRename(client, old, nil)
				expectNewCreate(client, old, nil)
				expectOldStop(client, old, nil)
				client.EXPECT().StartContainerByID(mock.Anything, container.ContainerID(orchestratorNewID)).
					RunAndReturn(func(ctx context.Context, _ container.ContainerID) error {
						cancel()
						requireLive(t, ctx)

						return nil
					}).Once()
				expectNewInspect(client, true)
				client.EXPECT().RemoveContainer(boundedLiveContext, old).Return(nil).Once()
			},
			wantCalls: []string{
				"GetContainer 01d",
				renameAway,
				"CreateContainer 01d",
				"StopContainer 01d",
				"StartContainerByID 0e0",
				"GetContainer 0e0",
				"RemoveContainer 01d",
			},
		},
		{
			name:       "while an AutoRemove old container stops",
			autoRemove: true,
			setup: func(t *testing.T, client *mockSelfupdate.MockHandoffClient, old *container.Container, cancel context.CancelFunc) {
				t.Helper()

				expectOldInspect(client, old)
				expectOldRename(client, old, nil)
				expectNewCreate(client, old, nil)
				client.EXPECT().StopAndRemoveContainer(mock.Anything, old, orchestratorStopTimeout).
					RunAndReturn(func(ctx context.Context, _ *container.Container, _ time.Duration) error {
						cancel()
						requireLive(t, ctx)

						return nil
					}).Once()
				client.EXPECT().StartContainerByID(boundedLiveContext, container.ContainerID(orchestratorNewID)).Return(nil).Once()
				client.EXPECT().GetContainer(boundedLiveContext, container.ContainerID(orchestratorNewID)).
					Return(orchestratorContainer(orchestratorNewID, "/watchtower", true), nil).Once()
			},
			wantCalls: []string{
				"GetContainer 01d",
				renameAway,
				"CreateContainer 01d",
				"StopAndRemoveContainer 01d",
				"StartContainerByID 0e0",
				"GetContainer 0e0",
			},
		},
		{
			name: "while the old container is removed",
			setup: func(t *testing.T, client *mockSelfupdate.MockHandoffClient, old *container.Container, cancel context.CancelFunc) {
				t.Helper()

				expectOldInspect(client, old)
				expectOldRename(client, old, nil)
				expectNewCreate(client, old, nil)
				expectOldStop(client, old, nil)
				expectStart(client, orchestratorNewID, nil)
				expectNewInspect(client, true)
				client.EXPECT().RemoveContainer(mock.Anything, old).
					RunAndReturn(func(ctx context.Context, _ *container.Container) error {
						cancel()
						requireLive(t, ctx)

						return errOrchestratorTestDocker
					}).Once()
				client.EXPECT().SetRestartPolicy(boundedLiveContext, old.ID(), mock.Anything).Return(nil).Once()
			},
			wantCalls: []string{
				"GetContainer 01d",
				renameAway,
				"CreateContainer 01d",
				"StopContainer 01d",
				"StartContainerByID 0e0",
				"GetContainer 0e0",
				"RemoveContainer 01d",
				"SetRestartPolicy 01d to no",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			old := orchestratorContainer(orchestratorOldID, orchestratorOldName, true)
			old.ContainerInfo().HostConfig.AutoRemove = tt.autoRemove

			client := mockSelfupdate.NewMockHandoffClient(t)
			tt.setup(t, client, old, cancel)

			err := orchestrateSelfUpdate(newTestLogger(t), ctx, client, handoffEnv())
			if tt.wantErr == nil {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, tt.wantErr)
			}

			assert.Equal(t, tt.wantCalls, orchestratorCalls(client))
		})
	}
}

// expectOldInspect expects one inspection of the old container, which reports
// the container passed in.
func expectOldInspect(client *mockSelfupdate.MockHandoffClient, old *container.Container) {
	client.EXPECT().GetContainer(mock.Anything, container.ContainerID(orchestratorOldID)).Return(old, nil).Once()
}

// expectOldRename expects the rename of the old container to its old name,
// which returns err.
func expectOldRename(client *mockSelfupdate.MockHandoffClient, old *container.Container, err error) {
	client.EXPECT().RenameContainer(boundedLiveContext, old.ID(), orchestratorRenamedName).Return(err).Once()
}

// expectOldRenameBack expects the rename of the old container to its original
// name, which returns err.
func expectOldRenameBack(client *mockSelfupdate.MockHandoffClient, old *container.Container, err error) {
	client.EXPECT().RenameContainer(boundedLiveContext, old.ID(), orchestratorOriginalName).Return(err).Once()
}

// expectOldStop expects the stop of the old container, which returns err.
func expectOldStop(client *mockSelfupdate.MockHandoffClient, old *container.Container, err error) {
	client.EXPECT().StopContainer(boundedLiveContext, old, orchestratorStopTimeout).Return(err).Once()
}

// expectNewCreate expects the orchestrator to create the new container from the
// old one under the original name, whatever name the old one has. An error, when
// the caller passes one, fails the create. It returns the expected call, so a
// test can check the configuration it receives.
func expectNewCreate(
	client *mockSelfupdate.MockHandoffClient,
	old *container.Container,
	err error,
) *mockSelfupdate.MockHandoffClient_CreateContainer_Call {
	newID := container.ContainerID(orchestratorNewID)
	if err != nil {
		newID = ""
	}

	create := client.EXPECT().CreateContainer(mock.Anything, old, orchestratorOriginalName).Return(newID, err)
	create.Once()

	return create
}

// expectStart expects one start of the container, which returns err.
func expectStart(client *mockSelfupdate.MockHandoffClient, id container.ContainerID, err error) {
	client.EXPECT().StartContainerByID(mock.Anything, id).Return(err).Once()
}

// expectNewInspect expects one inspection of the new container, reporting it
// running or stopped.
func expectNewInspect(client *mockSelfupdate.MockHandoffClient, running bool) {
	newContainer := orchestratorContainer(orchestratorNewID, orchestratorOldName, running)
	client.EXPECT().GetContainer(mock.Anything, newContainer.ID()).Return(newContainer, nil).Once()
}

// expectNewRemoval expects the inspection and the removal of a new container
// that failed, each on a live context with a deadline.
func expectNewRemoval(client *mockSelfupdate.MockHandoffClient) {
	newContainer := orchestratorContainer(orchestratorNewID, orchestratorOldName, false)
	client.EXPECT().GetContainer(boundedLiveContext, newContainer.ID()).Return(newContainer, nil).Once()
	client.EXPECT().StopAndRemoveContainer(boundedLiveContext, newContainer, orchestratorStopTimeout).Return(nil).Once()
}

// expectRestore expects the calls that remove a failed new container and put the
// old one back in charge, each on a live context with a deadline.
func expectRestore(client *mockSelfupdate.MockHandoffClient, old *container.Container) {
	expectNewRemoval(client)
	expectOldRenameBack(client, old, nil)
	client.EXPECT().StartContainerByID(boundedLiveContext, old.ID()).Return(nil).Once()
}

// expectHandoffSuccess expects every Docker call of a handoff that completes
// without a restart policy change or an image cleanup. It returns the expected
// create, so a test can check the configuration it receives.
func expectHandoffSuccess(
	client *mockSelfupdate.MockHandoffClient,
	old *container.Container,
) *mockSelfupdate.MockHandoffClient_CreateContainer_Call {
	expectOldInspect(client, old)
	expectOldRename(client, old, nil)
	create := expectNewCreate(client, old, nil)
	expectOldStop(client, old, nil)
	expectStart(client, orchestratorNewID, nil)
	expectNewInspect(client, true)
	client.EXPECT().RemoveContainer(mock.Anything, old).Return(nil).Once()

	return create
}

// TestOrchestrateSelfUpdate_RecoveryAfterDeadline verifies that the old
// container is still recovered when the deadline of the failing step expires.
// Each case runs in a synctest bubble under the real five minute orchestration
// timeout. The failing Docker call blocks until its deadline passes, which is
// that one for the create and a later one once the old container has stopped.
// Every recovery call must then receive a live context with a deadline of its
// own, 60 seconds away.
func TestOrchestrateSelfUpdate_RecoveryAfterDeadline(t *testing.T) {
	t.Parallel()

	// liveCtx matches a context that is not done and whose deadline is 60
	// seconds from now. The bubble's clock stands still while code runs, so the
	// deadline matches exactly.
	liveCtx := mock.MatchedBy(func(ctx context.Context) bool {
		deadline, hasDeadline := ctx.Deadline()

		return ctx.Err() == nil && hasDeadline && deadline.Equal(time.Now().Add(time.Minute))
	})

	tests := []struct {
		name  string
		setup func(client *mockSelfupdate.MockHandoffClient, old *container.Container)
	}{
		{
			name: "create fails at the deadline and the old container gets its name back",
			setup: func(client *mockSelfupdate.MockHandoffClient, old *container.Container) {
				expectOldInspect(client, old)
				expectOldRename(client, old, nil)
				client.EXPECT().CreateContainer(mock.Anything, old, orchestratorOriginalName).
					RunAndReturn(func(ctx context.Context, _ *container.Container, _ string) (container.ContainerID, error) {
						<-ctx.Done()

						return "", ctx.Err()
					}).Once()
				client.EXPECT().RenameContainer(liveCtx, old.ID(), orchestratorOriginalName).Return(nil).Once()
			},
		},
		{
			name: "verify fails at the deadline and the new container is removed before the old one is restored",
			setup: func(client *mockSelfupdate.MockHandoffClient, old *container.Container) {
				newContainer := orchestratorContainer(orchestratorNewID, "/watchtower", false)

				expectOldInspect(client, old)
				expectOldRename(client, old, nil)
				expectNewCreate(client, old, nil)
				client.EXPECT().SetRestartPolicy(mock.Anything, old.ID(),
					dockerContainer.RestartPolicy{Name: dockerContainer.RestartPolicyAlways}).Return(nil).Once()
				expectOldStop(client, old, nil)
				expectStart(client, orchestratorNewID, nil)
				client.EXPECT().GetContainer(mock.Anything, newContainer.ID()).
					RunAndReturn(func(ctx context.Context, _ container.ContainerID) (*container.Container, error) {
						<-ctx.Done()

						return nil, ctx.Err()
					}).Once()
				client.EXPECT().GetContainer(liveCtx, newContainer.ID()).Return(newContainer, nil).Once()
				client.EXPECT().StopAndRemoveContainer(liveCtx, newContainer, orchestratorStopTimeout).Return(nil).Once()
				client.EXPECT().RenameContainer(liveCtx, old.ID(), orchestratorOriginalName).Return(nil).Once()
				client.EXPECT().StartContainerByID(liveCtx, old.ID()).Return(nil).Once()
				client.EXPECT().SetRestartPolicy(liveCtx, old.ID(), old.RestartPolicy()).Return(nil).Once()
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), orchestratorTimeout)
				defer cancel()

				old := orchestratorContainer(orchestratorOldID, orchestratorOldName, true)
				old.ContainerInfo().HostConfig.RestartPolicy = dockerContainer.RestartPolicy{
					Name: dockerContainer.RestartPolicyUnlessStopped,
				}
				client := mockSelfupdate.NewMockHandoffClient(t)
				tt.setup(client, old)

				err := orchestrateSelfUpdate(newTestLogger(t), ctx, client, handoffEnv())
				require.ErrorIs(t, err, context.DeadlineExceeded)
			})
		})
	}
}

// TestRunOrchestrator verifies what the orchestrator returns and logs at error
// level for an invalid environment variable, a failed handoff and a completed
// one.
//
// The cases set environment variables, so they do not run in parallel.
func TestRunOrchestrator(t *testing.T) {
	tests := []struct {
		name  string
		oldID string
		// expect sets up the client. cancel ends the orchestrator's context,
		// as a stop signal does.
		expect        func(client *mockSelfupdate.MockHandoffClient, cancel context.CancelFunc)
		wantErr       error
		wantErrorLogs []string
	}{
		{
			name:          "missing old container ID",
			oldID:         "",
			expect:        func(*mockSelfupdate.MockHandoffClient, context.CancelFunc) {},
			wantErr:       errOrchestratorMissingEnv,
			wantErrorLogs: []string{"Failed to read orchestrator environment variables"},
		},
		{
			name:  "handoff fails",
			oldID: orchestratorOldID,
			expect: func(client *mockSelfupdate.MockHandoffClient, _ context.CancelFunc) {
				client.EXPECT().GetContainer(mock.Anything, mock.Anything).Return(nil, errOrchestratorTestDocker)
			},
			wantErr:       errOrchestratorTestDocker,
			wantErrorLogs: []string{"Orchestration failed"},
		},
		{
			// A stop signal ends the handoff on purpose, so it is no failure.
			name:  "handoff stopped by a signal",
			oldID: orchestratorOldID,
			expect: func(client *mockSelfupdate.MockHandoffClient, cancel context.CancelFunc) {
				client.EXPECT().GetContainer(mock.Anything, mock.Anything).
					RunAndReturn(func(context.Context, container.ContainerID) (*container.Container, error) {
						cancel()

						return nil, fmt.Errorf("inspect container: %w", context.Canceled)
					})
			},
			wantErr: context.Canceled,
		},
		{
			name:  "handoff stopped by a signal without its name restored",
			oldID: orchestratorOldID,
			expect: func(client *mockSelfupdate.MockHandoffClient, cancel context.CancelFunc) {
				old := orchestratorContainer(orchestratorOldID, orchestratorOldName, true)

				expectOldInspect(client, old)
				expectOldRename(client, old, nil)
				client.EXPECT().CreateContainer(mock.Anything, old, orchestratorOriginalName).
					RunAndReturn(func(context.Context, *container.Container, string) (container.ContainerID, error) {
						cancel()

						return "", fmt.Errorf("create container: %w", context.Canceled)
					}).Once()
				expectOldRenameBack(client, old, errOrchestratorTestDocker)
			},
			wantErr:       errNameNotRestored,
			wantErrorLogs: []string{"Orchestration failed"},
		},
		{
			name:  "handoff stopped by a signal without the old container restarted",
			oldID: orchestratorOldID,
			expect: func(client *mockSelfupdate.MockHandoffClient, cancel context.CancelFunc) {
				old := orchestratorContainer(orchestratorOldID, orchestratorOldName, true)

				expectOldInspect(client, old)
				expectOldRename(client, old, nil)
				client.EXPECT().CreateContainer(mock.Anything, old, orchestratorOriginalName).
					RunAndReturn(func(context.Context, *container.Container, string) (container.ContainerID, error) {
						cancel()

						return container.ContainerID(orchestratorNewID), nil
					}).Once()
				expectNewRemoval(client)
				expectOldRenameBack(client, old, nil)
				expectStart(client, orchestratorOldID, errOrchestratorTestDocker)
			},
			wantErr:       errNotRestarted,
			wantErrorLogs: []string{"Orchestration failed"},
		},
		{
			name:  "handoff completes",
			oldID: orchestratorOldID,
			expect: func(client *mockSelfupdate.MockHandoffClient, _ context.CancelFunc) {
				expectHandoffSuccess(client, orchestratorContainer(orchestratorOldID, orchestratorOldName, true))
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("WT_ORCHESTRATOR_OLD_ID", tt.oldID)
			t.Setenv("WT_ORCHESTRATOR_NEW_IMAGE", orchestratorNewImage)
			t.Setenv("WT_ORCHESTRATOR_ORIGINAL_NAME", orchestratorOriginalName)
			t.Setenv("WT_ORCHESTRATOR_CLEANUP", "")

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			client := mockSelfupdate.NewMockHandoffClient(t)
			tt.expect(client, cancel)

			log, logBuf := logcapture.NewJSON(zerolog.DebugLevel)

			err := RunOrchestrator(log, ctx, client)
			require.ErrorIs(t, err, tt.wantErr)
			assert.Equal(t, tt.wantErrorLogs, logcapture.Messages(t, logBuf.String(), "error"))
		})
	}
}
