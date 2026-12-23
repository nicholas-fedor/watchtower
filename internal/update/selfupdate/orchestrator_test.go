package selfupdate

import (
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
	orchestratorRenamedName  = "/watchtower-old-01d000000000-watchtower"
	orchestratorOriginalName = "watchtower"
	orchestratorNewImage     = "watchtower:v2"
	orchestratorOldImage     = "watchtower:v1"
)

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
			target = call.Arguments.String(2)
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
		"WT_ORCHESTRATOR_ORIGINAL_NAME":     orchestratorOriginalName,
		"WT_ORCHESTRATOR_CONTAINER_CHAIN":   "chain-a,chain-b",
		"WT_ORCHESTRATOR_CLEANUP":           "true",
		"WT_ORCHESTRATOR_NETWORK_CONTAINER": "vpn",
	}

	tests := []struct {
		name     string
		override map[string]string
		// wantErr is the sentinel the read fails with, and wantVar the variable
		// its message names.
		wantErr     error
		wantVar     string
		wantOldID   string
		wantChain   string
		wantNetwork string
		wantCleanup bool
	}{
		{
			name:        "all variables set",
			wantOldID:   orchestratorOldID,
			wantChain:   "chain-a,chain-b",
			wantNetwork: "vpn",
			wantCleanup: true,
		},
		{
			name:        "network container is optional",
			override:    map[string]string{"WT_ORCHESTRATOR_NETWORK_CONTAINER": ""},
			wantOldID:   orchestratorOldID,
			wantChain:   "chain-a,chain-b",
			wantCleanup: true,
		},
		{
			name:        "single-character Podman name",
			override:    map[string]string{"WT_ORCHESTRATOR_NETWORK_CONTAINER": "v"},
			wantOldID:   orchestratorOldID,
			wantChain:   "chain-a,chain-b",
			wantNetwork: "v",
			wantCleanup: true,
		},
		{
			name:        "network container ID",
			override:    map[string]string{"WT_ORCHESTRATOR_NETWORK_CONTAINER": orchestratorOldID},
			wantOldID:   orchestratorOldID,
			wantChain:   "chain-a,chain-b",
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
			name:        "container chain is optional",
			override:    map[string]string{"WT_ORCHESTRATOR_CONTAINER_CHAIN": ""},
			wantOldID:   orchestratorOldID,
			wantNetwork: "vpn",
			wantCleanup: true,
		},
		{
			name:        "empty cleanup value reads as false",
			override:    map[string]string{"WT_ORCHESTRATOR_CLEANUP": ""},
			wantOldID:   orchestratorOldID,
			wantChain:   "chain-a,chain-b",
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
				newImage:         orchestratorNewImage,
				originalName:     orchestratorOriginalName,
				containerChain:   tt.wantChain,
				networkContainer: tt.wantNetwork,
				cleanup:          tt.wantCleanup,
			}, env)
		})
	}
}

// TestOrchestrateSelfUpdate_Handoff records the Docker calls the orchestrator
// makes for each outcome of the handoff, showing what it restores, starts,
// cleans up, or leaves behind when a step fails.
func TestOrchestrateSelfUpdate_Handoff(t *testing.T) {
	tests := []struct {
		name string
		// oldName is the old container's name. Empty means the original name.
		oldName string
		// autoRemove gives the old container the Docker AutoRemove option.
		autoRemove   bool
		originalName string
		cleanup      bool
		setup        func(client *mockSelfupdate.MockHandoffClient, old *container.Container)
		wantErr      error
		wantCalls    []string
		// wantErrorLogs lists the error-level lines. A failed step logs at
		// debug, since RunOrchestrator reports the returned error, so only a
		// failed recovery logs at error.
		wantErrorLogs []string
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
			name:  "success removes the renamed old container",
			setup: expectHandoffSuccess,
			wantCalls: []string{
				"GetContainer 01d",
				"StopContainer 01d",
				"RenameContainer 01d to watchtower-old-01d000000000-watchtower",
				"CreateContainer 01d",
				"StartContainerByID 0e0",
				"GetContainer 0e0",
				"RemoveContainer 01d",
			},
		},
		{
			name:    "success removes the old image when cleanup is set",
			cleanup: true,
			setup: func(client *mockSelfupdate.MockHandoffClient, old *container.Container) {
				expectOldInspect(client, old)
				client.EXPECT().StopContainer(mock.Anything, old, orchestratorStopTimeout).Return(nil)
				client.EXPECT().RenameContainer(mock.Anything, old.ID(), orchestratorRenamedName[1:]).Return(nil)
				expectNewStart(client, old, nil)
				expectNewRunning(client, true)
				client.EXPECT().RemoveContainer(mock.Anything, old).Return(nil)
				client.EXPECT().RemoveImageByID(mock.Anything, container.ImageID(orchestratorOldImage), orchestratorOldImage).
					Return(nil)
			},
			wantCalls: []string{
				"GetContainer 01d",
				"StopContainer 01d",
				"RenameContainer 01d to watchtower-old-01d000000000-watchtower",
				"CreateContainer 01d",
				"StartContainerByID 0e0",
				"GetContainer 0e0",
				"RemoveContainer 01d",
				"RemoveImageByID " + orchestratorOldImage,
			},
		},
		{
			name:    "old container already renamed keeps its name while its replacement takes the original",
			oldName: orchestratorRenamedName,
			setup: func(client *mockSelfupdate.MockHandoffClient, old *container.Container) {
				expectOldInspect(client, old)
				client.EXPECT().StopContainer(mock.Anything, old, orchestratorStopTimeout).Return(nil)
				expectNewStart(client, old, nil)
				expectNewRunning(client, true)
				client.EXPECT().RemoveContainer(mock.Anything, old).Return(nil)
			},
			wantCalls: []string{
				"GetContainer 01d",
				"StopContainer 01d",
				"CreateContainer 01d",
				"StartContainerByID 0e0",
				"GetContainer 0e0",
				"RemoveContainer 01d",
			},
		},
		{
			name: "old container gone before stop skips rename and removal",
			setup: func(client *mockSelfupdate.MockHandoffClient, old *container.Container) {
				expectOldInspect(client, old)
				client.EXPECT().StopContainer(mock.Anything, old, orchestratorStopTimeout).Return(errOrchestratorTestNotFound)
				expectNewStart(client, old, nil)
				expectNewRunning(client, true)
			},
			wantCalls: []string{
				"GetContainer 01d",
				"StopContainer 01d",
				"CreateContainer 01d",
				"StartContainerByID 0e0",
				"GetContainer 0e0",
			},
		},
		{
			// Docker deletes the container when it stops. A rename that loses
			// the race against that deletion would stop the handoff before any
			// replacement exists.
			name:       "AutoRemove old container is removed with the stop and not renamed",
			autoRemove: true,
			setup: func(client *mockSelfupdate.MockHandoffClient, old *container.Container) {
				expectOldInspect(client, old)
				client.EXPECT().StopAndRemoveContainer(mock.Anything, old, orchestratorStopTimeout).Return(nil)
				expectNewStart(client, old, nil)
				expectNewRunning(client, true)
			},
			wantCalls: []string{
				"GetContainer 01d",
				"StopAndRemoveContainer 01d",
				"CreateContainer 01d",
				"StartContainerByID 0e0",
				"GetContainer 0e0",
			},
		},
		{
			name:       "failed start after an AutoRemove old container leaves nothing to restore",
			autoRemove: true,
			setup: func(client *mockSelfupdate.MockHandoffClient, old *container.Container) {
				expectOldInspect(client, old)
				client.EXPECT().StopAndRemoveContainer(mock.Anything, old, orchestratorStopTimeout).Return(nil).Once()
				expectNewStart(client, old, errOrchestratorTestDocker)

				failedNew := orchestratorContainer(orchestratorNewID, "/watchtower", false)
				client.EXPECT().GetContainer(mock.Anything, container.ContainerID(orchestratorNewID)).Return(failedNew, nil).Once()
				client.EXPECT().StopAndRemoveContainer(mock.Anything, failedNew, orchestratorStopTimeout).Return(nil).Once()
			},
			wantErr: errOrchestratorTestDocker,
			wantCalls: []string{
				"GetContainer 01d",
				"StopAndRemoveContainer 01d",
				"CreateContainer 01d",
				"StartContainerByID 0e0",
				"GetContainer 0e0",
				"StopAndRemoveContainer 0e0",
			},
		},
		{
			name:       "create failure after an AutoRemove old container leaves nothing to restore",
			autoRemove: true,
			setup: func(client *mockSelfupdate.MockHandoffClient, old *container.Container) {
				expectOldInspect(client, old)
				client.EXPECT().StopAndRemoveContainer(mock.Anything, old, orchestratorStopTimeout).Return(nil).Once()
				client.EXPECT().CreateContainer(mock.Anything, old, orchestratorOriginalName).Return("", errOrchestratorTestDocker).Once()
			},
			wantErr: errOrchestratorTestDocker,
			wantCalls: []string{
				"GetContainer 01d",
				"StopAndRemoveContainer 01d",
				"CreateContainer 01d",
			},
		},
		{
			name: "stop error with the old container already stopped continues",
			setup: func(client *mockSelfupdate.MockHandoffClient, old *container.Container) {
				expectOldInspect(client, old)
				client.EXPECT().StopContainer(mock.Anything, old, orchestratorStopTimeout).Return(errOrchestratorTestDocker)
				client.EXPECT().GetContainer(mock.Anything, container.ContainerID(orchestratorOldID)).
					Return(orchestratorContainer(orchestratorOldID, orchestratorOldName, false), nil).Once()
				client.EXPECT().RenameContainer(mock.Anything, old.ID(), orchestratorRenamedName[1:]).Return(nil)
				expectNewStart(client, old, nil)
				expectNewRunning(client, true)
				client.EXPECT().RemoveContainer(mock.Anything, old).Return(nil)
			},
			wantCalls: []string{
				"GetContainer 01d",
				"StopContainer 01d",
				"GetContainer 01d",
				"RenameContainer 01d to watchtower-old-01d000000000-watchtower",
				"CreateContainer 01d",
				"StartContainerByID 0e0",
				"GetContainer 0e0",
				"RemoveContainer 01d",
			},
		},
		{
			name: "stop error with the old container still running stops the handoff",
			setup: func(client *mockSelfupdate.MockHandoffClient, old *container.Container) {
				expectOldInspect(client, old)
				client.EXPECT().StopContainer(mock.Anything, old, orchestratorStopTimeout).Return(errOrchestratorTestDocker)
				client.EXPECT().GetContainer(mock.Anything, container.ContainerID(orchestratorOldID)).
					Return(orchestratorContainer(orchestratorOldID, orchestratorOldName, true), nil).Once()
			},
			wantErr:   errOrchestratorTestDocker,
			wantCalls: []string{"GetContainer 01d", "StopContainer 01d", "GetContainer 01d"},
		},
		{
			name: "rename failure restarts the old container",
			setup: func(client *mockSelfupdate.MockHandoffClient, old *container.Container) {
				expectOldInspect(client, old)
				client.EXPECT().StopContainer(mock.Anything, old, orchestratorStopTimeout).Return(nil)
				client.EXPECT().RenameContainer(mock.Anything, old.ID(), orchestratorRenamedName[1:]).Return(errOrchestratorTestDocker)
				client.EXPECT().StartContainerByID(mock.Anything, container.ContainerID(orchestratorOldID)).Return(nil)
			},
			wantErr: errOrchestratorTestDocker,
			wantCalls: []string{
				"GetContainer 01d",
				"StopContainer 01d",
				"RenameContainer 01d to watchtower-old-01d000000000-watchtower",
				"StartContainerByID 01d",
			},
		},
		{
			name: "rename failure still reports the rename when the restart fails",
			setup: func(client *mockSelfupdate.MockHandoffClient, old *container.Container) {
				expectOldInspect(client, old)
				client.EXPECT().StopContainer(mock.Anything, old, orchestratorStopTimeout).Return(nil)
				client.EXPECT().RenameContainer(mock.Anything, old.ID(), orchestratorRenamedName[1:]).Return(errOrchestratorTestDocker)
				client.EXPECT().StartContainerByID(mock.Anything, container.ContainerID(orchestratorOldID)).
					Return(errOrchestratorTestDocker)
			},
			wantErr: errOrchestratorTestDocker,
			wantCalls: []string{
				"GetContainer 01d",
				"StopContainer 01d",
				"RenameContainer 01d to watchtower-old-01d000000000-watchtower",
				"StartContainerByID 01d",
			},
			wantErrorLogs: []string{"Failed to restart old Watchtower container after rename failure. Manual intervention required"},
		},
		{
			name: "create failure restores and restarts the old container",
			setup: func(client *mockSelfupdate.MockHandoffClient, old *container.Container) {
				expectOldInspect(client, old)
				client.EXPECT().StopContainer(mock.Anything, old, orchestratorStopTimeout).Return(nil)
				client.EXPECT().RenameContainer(mock.Anything, old.ID(), orchestratorRenamedName[1:]).Return(nil)
				client.EXPECT().CreateContainer(mock.Anything, old, orchestratorOriginalName).Return("", errOrchestratorTestDocker)
				client.EXPECT().RenameContainer(mock.Anything, old.ID(), orchestratorOriginalName).Return(nil)
				client.EXPECT().StartContainerByID(mock.Anything, container.ContainerID(orchestratorOldID)).Return(nil)
			},
			wantErr: errOrchestratorTestDocker,
			wantCalls: []string{
				"GetContainer 01d",
				"StopContainer 01d",
				"RenameContainer 01d to watchtower-old-01d000000000-watchtower",
				"CreateContainer 01d",
				"RenameContainer 01d to watchtower",
				"StartContainerByID 01d",
			},
		},
		{
			name:         "create failure without an original name leaves the old container renamed and stopped",
			originalName: "-",
			setup: func(client *mockSelfupdate.MockHandoffClient, old *container.Container) {
				expectOldInspect(client, old)
				client.EXPECT().StopContainer(mock.Anything, old, orchestratorStopTimeout).Return(nil)
				client.EXPECT().RenameContainer(mock.Anything, old.ID(), orchestratorRenamedName[1:]).Return(nil)
				client.EXPECT().CreateContainer(mock.Anything, old, "").Return("", errOrchestratorTestDocker)
			},
			wantErr: errOrchestratorTestDocker,
			wantCalls: []string{
				"GetContainer 01d",
				"StopContainer 01d",
				"RenameContainer 01d to watchtower-old-01d000000000-watchtower",
				"CreateContainer 01d",
			},
		},
		{
			name: "create failure stops restoring when the rename back fails",
			setup: func(client *mockSelfupdate.MockHandoffClient, old *container.Container) {
				expectOldInspect(client, old)
				client.EXPECT().StopContainer(mock.Anything, old, orchestratorStopTimeout).Return(nil)
				client.EXPECT().RenameContainer(mock.Anything, old.ID(), orchestratorRenamedName[1:]).Return(nil)
				client.EXPECT().CreateContainer(mock.Anything, old, orchestratorOriginalName).Return("", errOrchestratorTestDocker)
				client.EXPECT().RenameContainer(mock.Anything, old.ID(), orchestratorOriginalName).Return(errOrchestratorTestDocker)
			},
			wantErr: errOrchestratorTestDocker,
			wantCalls: []string{
				"GetContainer 01d",
				"StopContainer 01d",
				"RenameContainer 01d to watchtower-old-01d000000000-watchtower",
				"CreateContainer 01d",
				"RenameContainer 01d to watchtower",
			},
			wantErrorLogs: []string{"Failed to restore old Watchtower container name. Manual intervention required"},
		},
		{
			name: "new container that fails to start is removed and the old one restored",
			setup: func(client *mockSelfupdate.MockHandoffClient, old *container.Container) {
				expectOldInspect(client, old)
				client.EXPECT().StopContainer(mock.Anything, old, orchestratorStopTimeout).Return(nil)
				client.EXPECT().RenameContainer(mock.Anything, old.ID(), orchestratorRenamedName[1:]).Return(nil)
				expectNewStart(client, old, errOrchestratorTestDocker)
				newContainer := expectNewRunning(client, false)
				client.EXPECT().StopAndRemoveContainer(mock.Anything, newContainer, orchestratorStopTimeout).Return(nil)
				client.EXPECT().RenameContainer(mock.Anything, old.ID(), orchestratorOriginalName).Return(nil)
				client.EXPECT().StartContainerByID(mock.Anything, container.ContainerID(orchestratorOldID)).Return(nil)
			},
			wantErr: errOrchestratorTestDocker,
			wantCalls: []string{
				"GetContainer 01d",
				"StopContainer 01d",
				"RenameContainer 01d to watchtower-old-01d000000000-watchtower",
				"CreateContainer 01d",
				"StartContainerByID 0e0",
				"GetContainer 0e0",
				"StopAndRemoveContainer 0e0",
				"RenameContainer 01d to watchtower",
				"StartContainerByID 01d",
			},
		},
		{
			name: "new container that stops after starting is removed and the old one restored",
			setup: func(client *mockSelfupdate.MockHandoffClient, old *container.Container) {
				expectOldInspect(client, old)
				client.EXPECT().StopContainer(mock.Anything, old, orchestratorStopTimeout).Return(nil)
				client.EXPECT().RenameContainer(mock.Anything, old.ID(), orchestratorRenamedName[1:]).Return(nil)
				expectNewStart(client, old, nil)
				expectNewRunning(client, false)
				newContainer := expectNewRunning(client, false)
				client.EXPECT().StopAndRemoveContainer(mock.Anything, newContainer, orchestratorStopTimeout).Return(nil)
				client.EXPECT().RenameContainer(mock.Anything, old.ID(), orchestratorOriginalName).Return(nil)
				client.EXPECT().StartContainerByID(mock.Anything, container.ContainerID(orchestratorOldID)).Return(nil)
			},
			wantErr: errNewContainerNotRunning,
			wantCalls: []string{
				"GetContainer 01d",
				"StopContainer 01d",
				"RenameContainer 01d to watchtower-old-01d000000000-watchtower",
				"CreateContainer 01d",
				"StartContainerByID 0e0",
				"GetContainer 0e0",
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
				client.EXPECT().StopContainer(mock.Anything, old, orchestratorStopTimeout).Return(nil)
				client.EXPECT().RenameContainer(mock.Anything, old.ID(), orchestratorRenamedName[1:]).Return(nil)
				expectNewStart(client, old, nil)
				expectNewRunning(client, true)
				client.EXPECT().RemoveContainer(mock.Anything, old).Return(errOrchestratorTestDocker)
				client.EXPECT().SetRestartPolicy(mock.Anything, old.ID(), mock.Anything).Return(nil).Once()
			},
			wantCalls: []string{
				"GetContainer 01d",
				"StopContainer 01d",
				"RenameContainer 01d to watchtower-old-01d000000000-watchtower",
				"CreateContainer 01d",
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

			originalName := tt.originalName
			switch originalName {
			case "":
				originalName = orchestratorOriginalName
			case "-":
				originalName = ""
			}

			old := orchestratorContainer(orchestratorOldID, oldName, true)
			old.ContainerInfo().HostConfig.AutoRemove = tt.autoRemove

			client := mockSelfupdate.NewMockHandoffClient(t)
			tt.setup(client, old)

			log, logBuf := logcapture.NewJSON(zerolog.DebugLevel)

			env := handoffEnv(orchestratorOldID)
			env.originalName = originalName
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
			assert.Equal(t, tt.wantErrorLogs, logcapture.Messages(t, logBuf.String(), "error"))
		})
	}
}

// TestOrchestrateSelfUpdate_StopSignal verifies that a stop signal during the
// handoff never leaves Watchtower without a running instance. A signal before
// the stop begins leaves the old container running. A signal while Docker
// stops the old container lets the stop finish on a context of its own. The
// rename then fails on the canceled context, and the old container is started
// again on a live context. When Docker deletes the old container on stop, the
// replacement is created and started on a live context instead. A signal during
// the final removal still lets the old container retire.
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
			name: "before the stop begins",
			setup: func(_ *testing.T, client *mockSelfupdate.MockHandoffClient, old *container.Container, cancel context.CancelFunc) {
				client.EXPECT().GetContainer(mock.Anything, container.ContainerID(orchestratorOldID)).
					RunAndReturn(func(context.Context, container.ContainerID) (*container.Container, error) {
						cancel()

						return old, nil
					}).Once()
			},
			wantErr:   context.Canceled,
			wantCalls: []string{"GetContainer 01d"},
		},
		{
			name: "while the old container stops",
			setup: func(t *testing.T, client *mockSelfupdate.MockHandoffClient, old *container.Container, cancel context.CancelFunc) {
				t.Helper()

				expectOldInspect(client, old)
				client.EXPECT().StopContainer(mock.Anything, old, orchestratorStopTimeout).
					RunAndReturn(func(ctx context.Context, _ *container.Container, _ time.Duration) error {
						cancel()
						requireLive(t, ctx)

						return nil
					}).Once()
				// The Docker client fails every call made on an ended context.
				client.EXPECT().RenameContainer(mock.Anything, old.ID(), orchestratorRenamedName[1:]).
					RunAndReturn(func(ctx context.Context, _ container.ContainerID, _ string) error {
						return ctx.Err()
					}).Once()
				client.EXPECT().StartContainerByID(mock.Anything, container.ContainerID(orchestratorOldID)).
					RunAndReturn(func(ctx context.Context, _ container.ContainerID) error {
						requireLive(t, ctx)

						return nil
					}).Once()
			},
			wantErr: context.Canceled,
			wantCalls: []string{
				"GetContainer 01d",
				"StopContainer 01d",
				"RenameContainer 01d to watchtower-old-01d000000000-watchtower",
				"StartContainerByID 01d",
			},
		},
		{
			name:       "while an AutoRemove old container stops",
			autoRemove: true,
			setup: func(t *testing.T, client *mockSelfupdate.MockHandoffClient, old *container.Container, cancel context.CancelFunc) {
				t.Helper()

				expectOldInspect(client, old)
				client.EXPECT().StopAndRemoveContainer(mock.Anything, old, orchestratorStopTimeout).
					RunAndReturn(func(ctx context.Context, _ *container.Container, _ time.Duration) error {
						cancel()
						requireLive(t, ctx)

						return nil
					}).Once()
				client.EXPECT().CreateContainer(mock.Anything, old, orchestratorOriginalName).
					RunAndReturn(func(ctx context.Context, _ *container.Container, _ string) (container.ContainerID, error) {
						requireLive(t, ctx)

						return container.ContainerID(orchestratorNewID), nil
					}).Once()
				client.EXPECT().StartContainerByID(mock.Anything, container.ContainerID(orchestratorNewID)).
					RunAndReturn(func(ctx context.Context, _ container.ContainerID) error {
						requireLive(t, ctx)

						return nil
					}).Once()
				expectNewRunning(client, true)
			},
			wantCalls: []string{
				"GetContainer 01d",
				"StopAndRemoveContainer 01d",
				"CreateContainer 01d",
				"StartContainerByID 0e0",
				"GetContainer 0e0",
			},
		},
		{
			name: "while the old container is removed",
			setup: func(t *testing.T, client *mockSelfupdate.MockHandoffClient, old *container.Container, cancel context.CancelFunc) {
				t.Helper()

				expectOldInspect(client, old)
				client.EXPECT().StopContainer(mock.Anything, old, orchestratorStopTimeout).Return(nil).Once()
				client.EXPECT().RenameContainer(mock.Anything, old.ID(), orchestratorRenamedName[1:]).Return(nil).Once()
				expectNewStart(client, old, nil)
				expectNewRunning(client, true)
				client.EXPECT().RemoveContainer(mock.Anything, old).
					RunAndReturn(func(ctx context.Context, _ *container.Container) error {
						cancel()

						return ctx.Err()
					}).Once()
				client.EXPECT().SetRestartPolicy(boundedLiveContext, old.ID(), mock.Anything).Return(nil).Once()
			},
			wantCalls: []string{
				"GetContainer 01d",
				"StopContainer 01d",
				"RenameContainer 01d to watchtower-old-01d000000000-watchtower",
				"CreateContainer 01d",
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

			err := orchestrateSelfUpdate(newTestLogger(t), ctx, client, handoffEnv(orchestratorOldID))
			if tt.wantErr == nil {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, tt.wantErr)
			}

			assert.Equal(t, tt.wantCalls, orchestratorCalls(client))
		})
	}
}

// expectOldInspect expects the orchestrator's first inspection of the old
// container.
func expectOldInspect(client *mockSelfupdate.MockHandoffClient, old *container.Container) {
	client.EXPECT().GetContainer(mock.Anything, container.ContainerID(orchestratorOldID)).Return(old, nil).Once()
}

// expectHandoffSuccess expects every Docker call of a handoff that completes
// without cleanup: inspect, stop, rename, create, start, verify, and remove
// the old container.
func expectHandoffSuccess(client *mockSelfupdate.MockHandoffClient, old *container.Container) {
	expectOldInspect(client, old)
	client.EXPECT().StopContainer(mock.Anything, old, orchestratorStopTimeout).Return(nil)
	client.EXPECT().RenameContainer(mock.Anything, old.ID(), orchestratorRenamedName[1:]).Return(nil)
	expectNewStart(client, old, nil)
	expectNewRunning(client, true)
	client.EXPECT().RemoveContainer(mock.Anything, old).Return(nil)
}

// expectNewStart expects the orchestrator to create the new container from the
// old one under the original name, whatever name the old one has, and start
// it. A start error, when the caller passes one, fails the start.
func expectNewStart(client *mockSelfupdate.MockHandoffClient, old *container.Container, startErr error) {
	client.EXPECT().CreateContainer(mock.Anything, old, orchestratorOriginalName).Return(container.ContainerID(orchestratorNewID), nil).Once()
	client.EXPECT().StartContainerByID(mock.Anything, container.ContainerID(orchestratorNewID)).Return(startErr).Once()
}

// expectNewRunning expects one inspection of the new container, reporting it
// running or stopped, and returns the container it reports.
func expectNewRunning(client *mockSelfupdate.MockHandoffClient, running bool) *container.Container {
	newContainer := orchestratorContainer(orchestratorNewID, "/watchtower", running)
	client.EXPECT().GetContainer(mock.Anything, container.ContainerID(orchestratorNewID)).Return(newContainer, nil).Once()

	return newContainer
}

// TestOrchestrateSelfUpdate_RecoveryAfterDeadline verifies that the old
// container is still recovered when the orchestration deadline expires during
// the failing step. Each case runs in a synctest bubble under the real five
// minute orchestration timeout. The failing Docker call blocks until that
// deadline passes. Every recovery call must then receive a live context with
// a deadline of its own, 60 seconds away.
func TestOrchestrateSelfUpdate_RecoveryAfterDeadline(t *testing.T) {
	t.Parallel()

	// liveCtx matches a context that is not done and whose deadline is the
	// 60 second recovery timeout from now. The bubble's clock stands still
	// while code runs, so the deadline matches exactly.
	liveCtx := mock.MatchedBy(func(ctx context.Context) bool {
		deadline, hasDeadline := ctx.Deadline()

		return ctx.Err() == nil && hasDeadline && deadline.Equal(time.Now().Add(orchestratorRecoveryTimeout))
	})

	tests := []struct {
		name  string
		setup func(client *mockSelfupdate.MockHandoffClient, old *container.Container)
	}{
		{
			name: "rename fails at the deadline and the old container is started again",
			setup: func(client *mockSelfupdate.MockHandoffClient, old *container.Container) {
				expectOldInspect(client, old)
				client.EXPECT().StopContainer(mock.Anything, old, orchestratorStopTimeout).Return(nil)
				client.EXPECT().RenameContainer(mock.Anything, old.ID(), orchestratorRenamedName[1:]).
					RunAndReturn(func(ctx context.Context, _ container.ContainerID, _ string) error {
						<-ctx.Done()

						return ctx.Err()
					})
				client.EXPECT().StartContainerByID(liveCtx, container.ContainerID(orchestratorOldID)).Return(nil)
			},
		},
		{
			name: "create fails at the deadline and the old container is restored",
			setup: func(client *mockSelfupdate.MockHandoffClient, old *container.Container) {
				expectOldInspect(client, old)
				client.EXPECT().StopContainer(mock.Anything, old, orchestratorStopTimeout).Return(nil)
				client.EXPECT().RenameContainer(mock.Anything, old.ID(), orchestratorRenamedName[1:]).Return(nil)
				client.EXPECT().CreateContainer(mock.Anything, old, orchestratorOriginalName).
					RunAndReturn(func(ctx context.Context, _ *container.Container, _ string) (container.ContainerID, error) {
						<-ctx.Done()

						return "", ctx.Err()
					})
				client.EXPECT().RenameContainer(liveCtx, old.ID(), orchestratorOriginalName).Return(nil)
				client.EXPECT().StartContainerByID(liveCtx, container.ContainerID(orchestratorOldID)).Return(nil)
			},
		},
		{
			name: "verify fails at the deadline and the new container is removed before the old one is restored",
			setup: func(client *mockSelfupdate.MockHandoffClient, old *container.Container) {
				newContainer := orchestratorContainer(orchestratorNewID, "/watchtower", false)

				expectOldInspect(client, old)
				client.EXPECT().StopContainer(mock.Anything, old, orchestratorStopTimeout).Return(nil)
				client.EXPECT().RenameContainer(mock.Anything, old.ID(), orchestratorRenamedName[1:]).Return(nil)
				expectNewStart(client, old, nil)
				client.EXPECT().GetContainer(mock.Anything, container.ContainerID(orchestratorNewID)).
					RunAndReturn(func(ctx context.Context, _ container.ContainerID) (*container.Container, error) {
						<-ctx.Done()

						return nil, ctx.Err()
					}).Once()
				client.EXPECT().GetContainer(liveCtx, container.ContainerID(orchestratorNewID)).Return(newContainer, nil).Once()
				client.EXPECT().StopAndRemoveContainer(liveCtx, newContainer, orchestratorStopTimeout).Return(nil)
				client.EXPECT().RenameContainer(liveCtx, old.ID(), orchestratorOriginalName).Return(nil)
				client.EXPECT().StartContainerByID(liveCtx, container.ContainerID(orchestratorOldID)).Return(nil)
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
				client := mockSelfupdate.NewMockHandoffClient(t)
				tt.setup(client, old)

				err := orchestrateSelfUpdate(newTestLogger(t), ctx, client, handoffEnv(orchestratorOldID))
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
			t.Setenv("WT_ORCHESTRATOR_CONTAINER_CHAIN", "")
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
