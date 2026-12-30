package restart

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	cerrdefs "github.com/containerd/errdefs"
	dockerContainer "github.com/moby/moby/api/types/container"
	dockerNetwork "github.com/moby/moby/api/types/network"

	"github.com/nicholas-fedor/watchtower/internal/container"
	"github.com/nicholas-fedor/watchtower/internal/container/labels"
	"github.com/nicholas-fedor/watchtower/internal/observability/logging"
	"github.com/nicholas-fedor/watchtower/internal/testutil/containerfixture"
	"github.com/nicholas-fedor/watchtower/internal/testutil/logcapture"
	"github.com/nicholas-fedor/watchtower/internal/testutil/modelfixture"
	"github.com/nicholas-fedor/watchtower/internal/testutil/reportfixture"
	"github.com/nicholas-fedor/watchtower/internal/update/cleanup"
	mockUpdate "github.com/nicholas-fedor/watchtower/internal/update/mocks"
	updateParams "github.com/nicholas-fedor/watchtower/internal/update/params"
	mockRestart "github.com/nicholas-fedor/watchtower/internal/update/restart/mocks"
	"github.com/nicholas-fedor/watchtower/internal/update/selfupdate"
	"github.com/nicholas-fedor/watchtower/internal/update/state"
)

// stopContainersTestCase represents a test case for stopContainersInReversedOrder cancellation.
type stopContainersTestCase struct {
	name                string
	numContainers       int
	cancelAtIndex       int    // Index at which to cancel (from end, -1 means no cancellation)
	expectedStopped     int    // Number of containers that should be stopped
	expectedSkipped     int    // Number of containers that should be skipped
	expectedLogMessages int    // Expected number of log messages for skipped containers
	description         string // Human-readable description
}

// rollingRestartTestCase represents a test case for performRollingRestart cancellation.
type rollingRestartTestCase struct {
	name                string
	numContainers       int
	cancelAtIndex       int    // Index at which to cancel (-1 means no cancellation)
	expectedSkipped     int    // Number of containers that should be skipped
	expectedLogMessages int    // Expected number of log messages for skipped containers
	description         string // Human-readable description
}

// newTestLogger returns a logger that writes each event to the test's log, so a
// failing test shows what it logged.
//
// Parameters:
//   - t: Test that receives the log lines.
//
// Returns:
//   - *zerolog.Logger: Logger writing to t.
func newTestLogger(t *testing.T) *zerolog.Logger {
	t.Helper()

	// Frame 4 skips zerolog's write path, so each line names the log call.
	w := zerolog.TestWriter{T: t, Frame: 4}

	return new(zerolog.New(w))
}

// newWatchtowerContainer returns a running Watchtower container named
// "watchtower", so a self-update renames it or hands it to an orchestrator.
//
// Returns:
//   - *container.Container: A Watchtower container with the ID "watchtower".
func newWatchtowerContainer() *container.Container {
	return mockUpdate.CreateMockContainerWithConfig(
		"watchtower",
		"/watchtower",
		"watchtower:latest",
		true,
		false,
		time.Now(),
		&dockerContainer.Config{Labels: map[string]string{"com.centurylinklabs.watchtower": "true"}},
	)
}

// Test_restartStaleContainer verifies that restarting a stale Watchtower
// container renames it unless it already has its old name and that an
// ephemeral self-update counts as a completed handoff.
func Test_restartStaleContainer(t *testing.T) {
	t.Parallel()

	t.Run("should rename Watchtower container", func(t *testing.T) {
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
					"watchtower": true,
				},
			},
			false,
			false,
		)
		params := updateParams.Params{}
		testContainer := client.TestData.Containers[0]
		newID, renamed, err := restartStaleContainer(newTestLogger(t), t.Context(), testContainer, nil, client, params)
		require.NoError(t, err)
		assert.True(t, renamed)
		assert.Equal(t, int32(1), client.TestData.RenameContainerCount.Load())
		assert.NotEmpty(t, newID)
	})

	t.Run("should skip rename if source container is already named with the target old name", func(t *testing.T) {
		t.Parallel()

		client := mockUpdate.CreateFakeClient(
			&mockUpdate.TestData{
				Containers: []*container.Container{
					mockUpdate.CreateMockContainerWithConfig(
						"abc123def456",
						"/watchtower-old-abc123def456",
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
					"watchtower": true,
				},
			},
			false,
			false,
		)
		params := updateParams.Params{}
		testContainer := client.TestData.Containers[0]
		newID, renamed, err := restartStaleContainer(newTestLogger(t), t.Context(), testContainer, nil, client, params)
		require.NoError(t, err)
		assert.True(t, renamed)
		assert.Equal(t, int32(0), client.TestData.RenameContainerCount.Load())
		assert.NotEmpty(t, newID)
	})

	t.Run("should treat ephemeral self-update as a completed handoff", func(t *testing.T) {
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
					"watchtower": true,
				},
			},
			false,
			false,
		)
		params := updateParams.Params{
			EphemeralSelfUpdate: true,
			Cleanup:             true,
		}
		testContainer := client.TestData.Containers[0]
		newID, renamed, err := restartStaleContainer(newTestLogger(t), t.Context(), testContainer, nil, client, params)
		require.NoError(t, err)
		assert.True(t, renamed)
		assert.Empty(t, newID)
		assert.Equal(t, int32(0), client.TestData.RenameContainerCount.Load())
		assert.True(t, client.TestData.LastCleanup)
	})
}

// TestDetachedContext covers the detached contexts that restartStaleContainer
// creates from the Timeout setting. The create and start calls get the stop
// timeout plus 30 seconds, with a 5 minute minimum. The restart policy change
// has a context of its own without that minimum. A zero or negative Timeout
// counts as zero, so no detached call can block indefinitely. Both contexts
// keep the caller's values.
func TestDetachedContext(t *testing.T) {
	t.Parallel()

	// callerKey marks a value the caller's context carries.
	type callerKey struct{}

	// TestDetachedContextDeadlineCase represents a test case for detached context deadline behavior.
	type TestDetachedContextDeadlineCase struct {
		name            string
		timeout         time.Duration
		expectedTimeout time.Duration
		// expectedPolicyTimeout is the bound of the restart policy change.
		expectedPolicyTimeout time.Duration
		description           string
	}

	t.Run("restartStaleContainer detached context deadline", func(t *testing.T) {
		t.Parallel()

		testCases := []TestDetachedContextDeadlineCase{
			{
				name:                  "positive timeout above minimum uses the stop timeout plus 30 seconds",
				timeout:               10 * time.Minute,
				expectedTimeout:       10*time.Minute + 30*time.Second,
				expectedPolicyTimeout: 10*time.Minute + 30*time.Second,
				description:           "When Timeout exceeds the 5 minute minimum, the detached context allows the stop timeout plus 30 seconds",
			},
			{
				name:                  "positive timeout below minimum creates context with minimum deadline",
				timeout:               30 * time.Second,
				expectedTimeout:       5 * time.Minute,
				expectedPolicyTimeout: time.Minute,
				description:           "When Timeout plus 30 seconds is below the 5 minute minimum, the detached context uses the minimum",
			},
			{
				name:                  "zero timeout creates context with minimum deadline",
				timeout:               0,
				expectedTimeout:       5 * time.Minute,
				expectedPolicyTimeout: 30 * time.Second,
				description:           "When Timeout is zero, the detached context uses the 5 minute minimum",
			},
			{
				name:                  "negative timeout creates context with minimum deadline",
				timeout:               -1 * time.Second,
				expectedTimeout:       5 * time.Minute,
				expectedPolicyTimeout: 30 * time.Second,
				description:           "When Timeout is negative, the detached context uses the 5 minute minimum",
			},
		}

		for _, tc := range testCases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()

				// Create a fake client with a Watchtower container that will trigger
				// the restart policy update path where the detached context is used.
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
							"watchtower": true,
						},
					},
					false,
					false,
				)

				// Configure params with the test timeout value.
				params := updateParams.Params{
					Timeout: tc.timeout,
				}

				testContainer := client.TestData.Containers[0]

				// Call restartStaleContainer which creates and uses the detached context.
				newID, renamed, err := restartStaleContainer(newTestLogger(t),
					context.WithValue(t.Context(), callerKey{}, "caller"),
					testContainer,
					nil,
					client,
					params,
				)

				// Verify the operation succeeded.
				require.NoError(t, err)
				assert.True(t, renamed)
				assert.NotEmpty(t, newID)

				// The restart policy of the renamed Watchtower container changes once.
				assert.Equal(t, int32(1), client.TestData.SetRestartPolicyCount.Load())

				// The create and the start run under one detached context, so
				// they share its deadline.
				createCtx := client.TestData.CreateContainerCtx
				startCtx := client.TestData.StartContainerByIDCtx
				policyCtx := client.TestData.SetRestartPolicyCtx

				require.NotNil(t, createCtx, "CreateContainer should receive a context")
				require.NotNil(t, startCtx, "StartContainerByID should receive a context")
				assert.Same(t, startCtx, createCtx, "CreateContainer and StartContainerByID should share the same detached context")
				require.NotNil(t, policyCtx, "SetRestartPolicy should receive a context")
				assert.Equal(t, "caller", createCtx.Value(callerKey{}), "the create context keeps the caller's values")
				assert.Equal(t, "caller", policyCtx.Value(callerKey{}), "the restart policy context keeps the caller's values")
				assert.Equal(t, int32(1), client.TestData.CreateContainerCount.Load())
				assert.Equal(t, int32(1), client.TestData.StartContainerByIDCount.Load())

				expectedDeadline := time.Now().Add(tc.expectedTimeout)
				createDeadline, createHasDeadline := createCtx.Deadline()
				startDeadline, startHasDeadline := startCtx.Deadline()

				require.True(t, createHasDeadline)
				require.True(t, startHasDeadline)
				assert.WithinDuration(t, expectedDeadline, createDeadline, time.Second)
				assert.WithinDuration(t, expectedDeadline, startDeadline, time.Second)

				policyDeadline, policyHasDeadline := policyCtx.Deadline()
				require.True(t, policyHasDeadline)
				assert.WithinDuration(t, time.Now().Add(tc.expectedPolicyTimeout), policyDeadline, time.Second)
			})
		}
	})

	t.Run("Watchtower self-update create failure recovery", func(t *testing.T) {
		t.Parallel()

		t.Run("renames the source back to the original name when create fails", func(t *testing.T) {
			t.Parallel()

			client := mockUpdate.CreateFakeClient(
				&mockUpdate.TestData{
					Containers: []*container.Container{
						mockUpdate.CreateMockContainerWithConfig(
							"watchtower-source-id",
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
						"watchtower": true,
					},
					CreateContainerError: errors.New("simulated create failure"),
				},
				false,
				false,
			)

			params := updateParams.Params{
				Timeout: 0,
			}

			testContainer := client.TestData.Containers[0]

			// Use a cancellable parent context to verify rename-back survives cancellation.
			parentCtx, parentCancel := context.WithCancel(t.Context())
			defer parentCancel()

			// Add simulated latency to CreateContainer so the initial rename completes
			// before we cancel the parent context.
			client.TestData.SimulatedLatency = 5 * time.Millisecond

			var (
				renamed bool
				err     error
			)

			// Run restartStaleContainer in a goroutine so we can cancel the parent
			// after the initial handoff rename but before/during create failure.
			var wg sync.WaitGroup
			wg.Go(func() {
				_, renamed, err = restartStaleContainer(newTestLogger(t),
					parentCtx,
					testContainer,
					nil,
					client,
					params,
				)
			})

			// Wait for CreateContainer to be called, indicating the initial rename
			// has completed. Then cancel the parent context.
			require.Eventually(t, func() bool {
				return client.TestData.CreateContainerCount.Load() > 0
			}, 5*time.Second, 10*time.Millisecond)

			parentCancel()
			wg.Wait()

			require.EqualError(t, err, "simulated create failure")
			assert.False(t, renamed, "name should be restored after create failure")
			assert.Equal(t, int32(2), client.TestData.RenameContainerCount.Load())
			require.Len(t, client.TestData.RenameTargets, 2)
			assert.Equal(t, "watchtower", client.TestData.RenameTargets[1])
			assert.Equal(t, int32(0), client.TestData.StartContainerByIDCount.Load())

			// Assert that CreateContainer and RenameContainer received distinct contexts.
			// The first rename (initial handoff) uses the caller context, the second
			// rename (recovery after create failure) uses a fresh bounded context.
			createCtx := client.TestData.CreateContainerCtx
			renameBackCtx := client.TestData.RenameContainerCtx

			require.NotNil(t, createCtx, "CreateContainer should receive a context")
			require.NotNil(t, renameBackCtx, "RenameContainer should receive a context for rename-back")
			assert.NotSame(t, renameBackCtx, createCtx, "CreateContainer and rename-back should use distinct contexts")

			// Assert that the rename-back context has an active deadline (is a bounded timeout context).
			_, hasDeadline := renameBackCtx.Deadline()
			assert.True(t, hasDeadline, "rename-back context should have a deadline for bounded recovery")
		})
	})

	t.Run("Watchtower self-update start failure cleanup", func(t *testing.T) {
		t.Parallel()

		t.Run("removes the newly created container and renames the source back", func(t *testing.T) {
			t.Parallel()

			client := mockUpdate.CreateFakeClient(
				&mockUpdate.TestData{
					Containers: []*container.Container{
						mockUpdate.CreateMockContainerWithConfig(
							"watchtower-source-id",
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
						"watchtower": true,
					},
					StartContainerByIDError: errors.New("simulated start failure"),
				},
				false,
				false,
			)

			params := updateParams.Params{
				Timeout: 0,
			}

			testContainer := client.TestData.Containers[0]

			// Use a cancellable parent context to verify cleanup survives cancellation.
			parentCtx, parentCancel := context.WithCancel(t.Context())
			defer parentCancel()

			// Add simulated latency so the initial rename and create complete
			// before we cancel the parent context.
			client.TestData.SimulatedLatency = 5 * time.Millisecond

			var (
				renamed bool
				err     error
			)

			// Run restartStaleContainer in a goroutine so we can cancel the parent
			// after the initial handoff and create but before/during start failure.
			var wg sync.WaitGroup
			wg.Go(func() {
				_, renamed, err = restartStaleContainer(newTestLogger(t),
					parentCtx,
					testContainer,
					nil,
					client,
					params,
				)
			})

			// Wait for the start, which follows the rename and create. Then cancel
			// the parent context.
			require.Eventually(t, func() bool {
				return client.TestData.StartContainerByIDCount.Load() > 0
			}, 5*time.Second, 10*time.Millisecond)

			parentCancel()
			wg.Wait()

			require.EqualError(t, err, "simulated start failure")
			assert.False(t, renamed, "name should be restored after start failure")
			assert.Equal(t, int32(1), client.TestData.CreateContainerCount.Load())

			// The removed replacement held the original name, so the source can
			// take it back only after the removal.
			assert.Equal(t,
				[]string{testContainer.OldWatchtowerName(), "watchtower"},
				client.TestData.RenameTargets,
			)

			handoff := slices.DeleteFunc(slices.Clone(client.TestData.OperationOrder), func(op string) bool {
				return op != "RenameContainer" && op != "StopAndRemoveContainer"
			})
			assert.Equal(t,
				[]string{"RenameContainer", "StopAndRemoveContainer", "RenameContainer"},
				handoff,
				"the rename back follows the replacement's removal",
			)
			assert.NotEmpty(t, client.TestData.LastCreatedContainerID)
			assert.Equal(t, int32(1), client.TestData.StopAndRemoveContainerCount.Load())
			assert.Equal(t, int32(1), client.TestData.RemoveContainerCount.Load())
			assert.Equal(t, client.TestData.LastCreatedContainerID, client.TestData.LastStopAndRemoveID)
			assert.NotEqual(t, testContainer.ID(), client.TestData.LastStopAndRemoveID)

			// Assert that GetContainer and StopAndRemoveContainer receive a fresh
			// context distinct from the create/start detached context.
			getCtx := client.TestData.GetContainerCtx
			cleanupCtx := client.TestData.StopAndRemoveContainerCtx
			createCtx := client.TestData.CreateContainerCtx

			require.NotNil(t, getCtx, "GetContainer should receive a context")
			require.NotNil(t, cleanupCtx, "StopAndRemoveContainer should receive a context")
			assert.Same(t, cleanupCtx, getCtx, "GetContainer and StopAndRemoveContainer should share the same cleanup context")
			assert.NotSame(t, createCtx, getCtx, "cleanup context should be distinct from the create/start detached context")

			// Assert that the cleanup context has an active deadline (is a bounded timeout context).
			_, hasDeadline := getCtx.Deadline()
			assert.True(t, hasDeadline, "cleanup context should have a deadline for bounded recovery")
		})

		// The cleanup stops the failed replacement before removing it, and the
		// stop alone can wait the full stop timeout. The cleanup context must
		// outlast that wait, so the remove still has time. A stop timeout set
		// on the container takes precedence when it is longer, and the
		// replacement copies it from the source container.
		t.Run("allows the stop timeout plus 30 seconds for the stop and remove", func(t *testing.T) {
			t.Parallel()

			tests := []struct {
				name                 string
				stopTimeout          time.Duration
				containerStopTimeout *int
				want                 time.Duration
			}{
				{
					name:        "configured stop timeout",
					stopTimeout: 20 * time.Second,
					want:        50 * time.Second,
				},
				{
					name:                 "longer container stop timeout",
					stopTimeout:          20 * time.Second,
					containerStopTimeout: new(120),
					want:                 150 * time.Second,
				},
				{
					name:                 "shorter container stop timeout",
					stopTimeout:          20 * time.Second,
					containerStopTimeout: new(5),
					want:                 50 * time.Second,
				},
			}

			for _, tt := range tests {
				t.Run(tt.name, func(t *testing.T) {
					t.Parallel()

					client := mockUpdate.CreateFakeClient(
						&mockUpdate.TestData{
							Containers: []*container.Container{
								mockUpdate.CreateMockContainerWithConfig(
									"watchtower-source-id",
									"/watchtower",
									"watchtower:latest",
									true,
									false,
									time.Now(),
									&dockerContainer.Config{
										Labels: map[string]string{
											"com.centurylinklabs.watchtower": "true",
										},
										StopTimeout: tt.containerStopTimeout,
									},
								),
							},
							Staleness: map[string]bool{
								"watchtower": true,
							},
							StartContainerByIDError: errors.New("simulated start failure"),
						},
						false,
						false,
					)

					params := updateParams.Params{
						Timeout: tt.stopTimeout,
					}

					_, _, err := restartStaleContainer(newTestLogger(t),
						t.Context(),
						client.TestData.Containers[0],
						nil,
						client,
						params,
					)
					require.Error(t, err)
					require.Equal(t, int32(1), client.TestData.StopAndRemoveContainerCount.Load())

					cleanupCtx := client.TestData.StopAndRemoveContainerCtx
					require.NotNil(t, cleanupCtx, "StopAndRemoveContainer should receive a context")

					deadline, hasDeadline := cleanupCtx.Deadline()
					require.True(t, hasDeadline, "cleanup context should have a deadline for bounded recovery")
					assert.WithinDuration(t, time.Now().Add(tt.want), deadline, time.Second)
				})
			}
		})
	})

	t.Run("restartStaleContainer detached context survival", func(t *testing.T) {
		t.Parallel()

		t.Run("cleanup operations complete when parent context is canceled during execution", func(t *testing.T) {
			t.Parallel()

			// Create a parent context that we will cancel while restartStaleContainer is running.
			parentCtx, parentCancel := context.WithCancel(t.Context())

			// Create a fake client with a Watchtower container.
			// Configure StartContainerByIDError to trigger the cleanup path.
			// Add simulated latency to allow time for operations to complete.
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
						"watchtower": true,
					},
					StartContainerByIDError: errors.New("simulated start failure"),
					SimulatedLatency:        5 * time.Millisecond, // Allow time for operations
				},
				false,
				false,
			)

			params := updateParams.Params{
				Timeout: 0, // Fallback deadline applied to detached context
			}

			testContainer := client.TestData.Containers[0]

			// Run restartStaleContainer in a goroutine so we can cancel the parent context
			// while it's still executing.
			var (
				err     error
				renamed bool
				wg      sync.WaitGroup
			)

			wg.Go(func() {
				// Call restartStaleContainer with the parent context.
				// The test flow is:
				// 1. RenameContainer succeeds
				// 2. StartContainerByID fails due to StartContainerByIDError
				// 3. Cleanup runs using the detached context (should survive parent cancellation)
				_, renamed, err = restartStaleContainer(newTestLogger(t),
					parentCtx,
					testContainer,
					nil,
					client,
					params,
				)
			})

			// The test cancels the parent context once the failing start runs,
			// which follows a successful rename.
			require.Eventually(t, func() bool {
				return client.TestData.StartContainerByIDCount.Load() > 0
			}, 5*time.Second, 10*time.Millisecond)

			// Cancel the parent context after the start.
			// The detached context should allow cleanup to proceed even though
			// the parent context is canceled.
			parentCancel()

			// Wait for the goroutine to complete.
			wg.Wait()

			// The operation should fail due to StartContainerByID error, but the
			// cleanup (StopAndRemoveContainer) should have been attempted
			// using the detached context, which survives parent cancellation.
			require.EqualError(t, err, "simulated start failure")
			assert.False(t, renamed, "the source takes its original name back")

			// Verify that RemoveContainer was called during cleanup.
			// This demonstrates that the detached context allowed the cleanup
			// operation to proceed even though the parent context was canceled.
			assert.Equal(t, int32(1), client.TestData.RemoveContainerCount.Load())
		})

		t.Run("self-update finishes when parent context is already canceled", func(t *testing.T) {
			t.Parallel()

			// Create a parent context that is already canceled.
			parentCtx, parentCancel := context.WithCancel(t.Context())
			parentCancel() // Cancel immediately before calling restartStaleContainer

			// Create a fake client with a Watchtower container.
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
						"watchtower": true,
					},
				},
				false,
				false,
			)

			params := updateParams.Params{
				Timeout: 0, // Fallback deadline applied to detached context
			}

			testContainer := client.TestData.Containers[0]

			_, renamed, err := restartStaleContainer(newTestLogger(t),
				parentCtx,
				testContainer,
				nil,
				client,
				params,
			)

			// The caller decides whether a self-update starts, so each of its
			// steps ignores the canceled context.
			require.NoError(t, err)
			assert.True(t, renamed)
			assert.Equal(t, int32(1), client.TestData.RenameContainerCount.Load())
			assert.Equal(t, int32(1), client.TestData.CreateContainerCount.Load())
			assert.Equal(t, int32(1), client.TestData.StartContainerByIDCount.Load())
		})

		t.Run("restart policy update uses detached context after successful start", func(t *testing.T) {
			t.Parallel()

			// This test verifies that SetRestartPolicy runs after a successful
			// start on a live context, although a stop signal canceled the
			// update.

			// Create a fake client with a Watchtower container that succeeds.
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
						"watchtower": true,
					},
				},
				false,
				false,
			)

			// Use a timeout of 0 to create a detached context with the fallback deadline.
			params := updateParams.Params{
				Timeout: 0,
			}

			testContainer := client.TestData.Containers[0]

			ctx, cancel := context.WithCancel(t.Context())
			cancel()

			newID, renamed, err := restartStaleContainer(newTestLogger(t),
				ctx,
				testContainer,
				nil,
				client,
				params,
			)

			// The operation should succeed completely.
			require.NoError(t, err)
			assert.True(t, renamed)
			assert.NotEmpty(t, newID)

			// The restart path started the container and set its restart policy.
			// SetRestartPolicy uses the detached context for the restart policy update.
			assert.Equal(t, int32(1), client.TestData.StartContainerByIDCount.Load())
			assert.Equal(t, int32(1), client.TestData.SetRestartPolicyCount.Load())

			restartCtx := client.TestData.SetRestartPolicyCtx
			require.NotNil(t, restartCtx, "SetRestartPolicy should receive a context")
			assert.NotSame(t, client.TestData.CreateContainerCtx, restartCtx, "SetRestartPolicy should have a context of its own")

			_, hasDeadline := restartCtx.Deadline()
			assert.True(t, hasDeadline, "restart policy context should have a deadline")
		})
	})
}

// Tests for stopContainersInReversedOrder cancellation handling.
// These tests verify that when context cancellation occurs during container stopping:
// 1. All remaining containers are logged with appropriate fields
// 2. All remaining containers are added to the failed map with wrapped errors
// 3. Edge cases (cancellation at start, middle, end) are handled correctly.
//
// Important: When context is canceled at index i, the function adds the current container
// at index i to the failed map, then adds containers from i-1 down to 0.
// All containers from i down to 0 are properly logged and tracked as failed.
func Test_stopContainersInReversedOrder(t *testing.T) {
	t.Parallel()

	t.Run("context is canceled during iteration", func(t *testing.T) {
		t.Parallel()

		// Table-driven tests for various cancellation scenarios.
		// Note: When context is already canceled at the start of iteration (i = len-1),
		// all containers from i down to 0 are added to failed.
		testCases := []stopContainersTestCase{
			{
				name:                "cancellation_at_start_all_skipped",
				numContainers:       3,
				cancelAtIndex:       0, // Context already canceled - at i=2, containers 2,1,0 are skipped
				expectedStopped:     0,
				expectedSkipped:     3, // containers 2, 1, and 0 are added to failed
				expectedLogMessages: 3,
				description:         "When context is canceled at the start, all containers should be skipped",
			},
			{
				name:                "cancellation_in_middle_partial_skip",
				numContainers:       5,
				cancelAtIndex:       0, // Context already canceled - at i=4, containers 4,3,2,1,0 are skipped
				expectedStopped:     0,
				expectedSkipped:     5, // containers 4,3,2,1,0 are added to failed
				expectedLogMessages: 5,
				description:         "When context is canceled mid-iteration, all containers should be skipped",
			},
			{
				name:                "cancellation_at_end_no_skip",
				numContainers:       3,
				cancelAtIndex:       -1, // No cancellation
				expectedStopped:     3,
				expectedSkipped:     0,
				expectedLogMessages: 0,
				description:         "When no cancellation occurs, all containers should be stopped",
			},
			{
				name:                "single_container_canceled",
				numContainers:       1,
				cancelAtIndex:       0, // Context already canceled - at i=0, container 0 is skipped
				expectedStopped:     0,
				expectedSkipped:     1, // container 0 is added to failed
				expectedLogMessages: 1,
				description:         "Single container scenario with cancellation",
			},
			{
				name:                "single_container_not_canceled",
				numContainers:       1,
				cancelAtIndex:       -1, // No cancellation
				expectedStopped:     1,
				expectedSkipped:     0,
				expectedLogMessages: 0,
				description:         "Single container scenario without cancellation",
			},
		}

		for _, tc := range testCases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()

				t.Log(tc.description)

				// Create mock containers with ToRestart set to true.
				containers := make([]*container.Container, tc.numContainers)
				for i := range tc.numContainers {
					containerID := fmt.Sprintf("container-%d", i)
					containerName := fmt.Sprintf("/container-%d", i)
					imageName := fmt.Sprintf("image-%d:latest", i)

					c := mockUpdate.CreateMockContainerWithConfig(
						containerID,
						containerName,
						imageName,
						true,
						false,
						time.Now(),
						&dockerContainer.Config{
							Labels:       map[string]string{},
							ExposedPorts: dockerNetwork.PortSet{},
						},
					)
					// Mark container for restart so it will be processed.
					c.SetStale(true)
					containers[i] = c
				}

				// Create a fake client.
				client := mockUpdate.CreateFakeClient(
					&mockUpdate.TestData{
						Containers: containers,
						Staleness:  make(map[string]bool),
					},
					false,
					false,
				)

				// Mark all containers as stale.
				for i := range tc.numContainers {
					client.TestData.Staleness[fmt.Sprintf("container-%d", i)] = true
				}

				// Set up log capture to verify log messages.
				log, logBuf := logcapture.NewJSON(zerolog.DebugLevel)

				// Create context - either canceled or not based on test case.
				ctx := t.Context()
				if tc.cancelAtIndex >= 0 {
					// Create an already-canceled context to simulate cancellation.
					canceledCtx, cancel := context.WithCancel(t.Context())
					cancel() // Cancel immediately

					ctx = canceledCtx
				}

				// Call stopContainersInReversedOrder.
				failed, stopped := stopContainersInReversedOrder(log,
					ctx,
					containers,
					nil,
					client,
					updateParams.Params{},
				)

				// Verify the number of stopped containers.
				require.Len(t, stopped, tc.expectedStopped, "Expected %d stopped containers", tc.expectedStopped)

				// Verify the number of failed containers.
				require.Len(t, failed, tc.expectedSkipped, "Expected %d failed containers", tc.expectedSkipped)

				// Verify log messages for skipped containers.
				skippedLogCount := 0

				for _, entry := range logcapture.Entries[logcapture.Entry](t, logBuf.String()) {
					if entry["message"] == "Skipped container stop due to context cancellation" {
						skippedLogCount++

						// Verify log fields contain expected keys.
						assert.Contains(t, entry, "container")
						assert.Contains(t, entry, "image")
						assert.Contains(t, entry, "container_id")
					}
				}

				assert.Equal(t, tc.expectedLogMessages, skippedLogCount, "Expected %d log messages for skipped containers", tc.expectedLogMessages)
			})
		}
	})

	t.Run("context is canceled mid-iteration", func(t *testing.T) {
		t.Parallel()

		t.Run("should add remaining containers to failed map with wrapped error", func(t *testing.T) {
			t.Parallel()

			// Create 4 containers.
			// When context is already canceled at the start:
			// - At i=3, ctx.Err() != nil, so container 3 is added to failed
			// - Then containers 2,1,0 are also added to failed
			// - All 4 containers are properly tracked as failed
			containers := make([]*container.Container, 4)

			for i := range 4 {
				containerID := fmt.Sprintf("container-%d", i)
				containerName := fmt.Sprintf("/container-%d", i)
				imageName := fmt.Sprintf("image-%d:latest", i)

				c := mockUpdate.CreateMockContainerWithConfig(
					containerID,
					containerName,
					imageName,
					true,
					false,
					time.Now(),
					&dockerContainer.Config{
						Labels:       map[string]string{},
						ExposedPorts: dockerNetwork.PortSet{},
					},
				)
				c.SetStale(true)
				containers[i] = c
			}

			client := mockUpdate.CreateFakeClient(
				&mockUpdate.TestData{
					Containers: containers,
					Staleness: map[string]bool{
						"container-0": true,
						"container-1": true,
						"container-2": true,
						"container-3": true,
					},
				},
				false,
				false,
			)

			// Create a canceled context.
			canceledCtx, cancel := context.WithCancel(t.Context())
			cancel()

			// Call stopContainersInReversedOrder.
			failed, stopped := stopContainersInReversedOrder(newTestLogger(t),
				canceledCtx,
				containers,
				nil,
				client,
				updateParams.Params{},
			)

			// All 4 containers should be in failed map (containers 0, 1, 2, 3).
			require.Len(t, failed, 4)
			assert.Empty(t, stopped)

			// Verify all containers 0, 1, 2, 3 are in failed map with wrapped error.
			for i := range 4 {
				containerID := container.ContainerID(fmt.Sprintf("container-%d", i))
				err, exists := failed[containerID]
				require.True(t, exists, "Container %d should be in failed map", i)

				// Verify error message contains "stop skipped".
				assert.Contains(t, err.Error(), "stop skipped")

				// Verify error wraps context.Canceled.
				require.ErrorIs(t, err, context.Canceled, "Error should wrap context.Canceled")
			}
		})

		t.Run("should log each skipped container with correct fields", func(t *testing.T) {
			t.Parallel()

			// Create containers.
			// When context is already canceled at the start:
			// - At i=2, ctx.Err() != nil, so container 2 is logged and added to failed
			// - Then containers 1,0 are also logged and added to failed
			// - All 3 containers are properly logged
			containers := make([]*container.Container, 3)
			expectedNames := []string{"container-0", "container-1", "container-2"} // All 3 are logged

			for i := range 3 {
				c := mockUpdate.CreateMockContainerWithConfig(
					fmt.Sprintf("container-%d", i),
					fmt.Sprintf("/container-%d", i),
					fmt.Sprintf("image-%d:latest", i),
					true,
					false,
					time.Now(),
					&dockerContainer.Config{
						Labels:       map[string]string{},
						ExposedPorts: dockerNetwork.PortSet{},
					},
				)
				c.SetStale(true)
				containers[i] = c
			}

			client := mockUpdate.CreateFakeClient(
				&mockUpdate.TestData{
					Containers: containers,
					Staleness: map[string]bool{
						"container-0": true,
						"container-1": true,
						"container-2": true,
					},
				},
				false,
				false,
			)

			// Set up log capture.
			log, logBuf := logcapture.NewJSON(zerolog.DebugLevel)

			// Create a canceled context.
			canceledCtx, cancel := context.WithCancel(t.Context())
			cancel()

			// Call stopContainersInReversedOrder.
			_, _ = stopContainersInReversedOrder(log,
				canceledCtx,
				containers,
				nil,
				client,
				updateParams.Params{},
			)

			// Verify log entries contain expected container details.
			loggedNames := make(map[string]bool)

			for _, entry := range logcapture.Entries[logcapture.Entry](t, logBuf.String()) {
				if entry["message"] == "Skipped container stop due to context cancellation" {
					containerName, ok := entry["container"]
					if ok {
						loggedNames[containerName.(string)] = true
					}

					// Verify all expected fields are present.
					assert.Contains(t, entry, "container")
					assert.Contains(t, entry, "image")
					assert.Contains(t, entry, "container_id")
				}
			}

			// Verify all containers were logged.
			for _, name := range expectedNames {
				assert.Contains(t, loggedNames, name, "Container %s should have been logged", name)
			}

			// Verify we got the expected number of log messages.
			require.Len(t, loggedNames, 3)
		})
	})

	t.Run("context is not canceled", func(t *testing.T) {
		t.Parallel()

		t.Run("should process all containers without adding to failed map", func(t *testing.T) {
			t.Parallel()

			// Create containers.
			containers := make([]*container.Container, 3)

			for i := range 3 {
				c := mockUpdate.CreateMockContainerWithConfig(
					fmt.Sprintf("container-%d", i),
					fmt.Sprintf("/container-%d", i),
					fmt.Sprintf("image-%d:latest", i),
					true,
					false,
					time.Now(),
					&dockerContainer.Config{
						Labels:       map[string]string{},
						ExposedPorts: dockerNetwork.PortSet{},
					},
				)
				c.SetStale(true)
				containers[i] = c
			}

			client := mockUpdate.CreateFakeClient(
				&mockUpdate.TestData{
					Containers: containers,
					Staleness: map[string]bool{
						"container-0": true,
						"container-1": true,
						"container-2": true,
					},
				},
				false,
				false,
			)

			// Set up log capture.
			log, logBuf := logcapture.NewJSON(zerolog.DebugLevel)

			// Call with valid context.
			failed, stopped := stopContainersInReversedOrder(log,
				t.Context(),
				containers,
				nil,
				client,
				updateParams.Params{},
			)

			// All containers should be stopped, none failed.
			require.Len(t, stopped, 3)
			assert.Empty(t, failed)

			// Verify no "Skipped container stop" log messages.
			for _, entry := range logcapture.Entries[logcapture.Entry](t, logBuf.String()) {
				assert.NotEqual(t, "Skipped container stop due to context cancellation", entry["message"])
			}
		})
	})

	t.Run("containers are processed in reverse order", func(t *testing.T) {
		t.Parallel()

		t.Run("should stop containers from last to first", func(t *testing.T) {
			t.Parallel()

			// Create containers.
			containers := make([]*container.Container, 3)

			for i := range 3 {
				c := mockUpdate.CreateMockContainerWithConfig(
					fmt.Sprintf("container-%d", i),
					fmt.Sprintf("/container-%d", i),
					fmt.Sprintf("image-%d:latest", i),
					true,
					false,
					time.Now(),
					&dockerContainer.Config{
						Labels:       map[string]string{},
						ExposedPorts: dockerNetwork.PortSet{},
					},
				)
				c.SetStale(true)
				containers[i] = c
			}

			client := mockUpdate.CreateFakeClient(
				&mockUpdate.TestData{
					Containers: containers,
					Staleness: map[string]bool{
						"container-0": true,
						"container-1": true,
						"container-2": true,
					},
					StopOrder: []string{},
				},
				false,
				false,
			)

			// Call with valid context.
			_, _ = stopContainersInReversedOrder(newTestLogger(t),
				t.Context(),
				containers,
				nil,
				client,
				updateParams.Params{},
			)

			// Verify stop order is reverse (container-2, container-1, container-0).
			require.Len(t, client.TestData.StopOrder, 3)
			assert.Equal(t, "container-2", client.TestData.StopOrder[0])
			assert.Equal(t, "container-1", client.TestData.StopOrder[1])
			assert.Equal(t, "container-0", client.TestData.StopOrder[2])
		})
	})
}

// TestRestartContainersInSortedOrderCancelRecovery verifies that containers
// already stopped are still recreated when the update is canceled.
func TestRestartContainersInSortedOrderCancelRecovery(t *testing.T) {
	t.Parallel()

	t.Run("still recreates containers that were already stopped when parent ctx is canceled", func(t *testing.T) {
		t.Parallel()

		containers := make([]*container.Container, 3)

		for i := range 3 {
			c := mockUpdate.CreateMockContainerWithConfig(
				fmt.Sprintf("container-%d", i),
				fmt.Sprintf("/container-%d", i),
				fmt.Sprintf("image-%d:latest", i),
				true,
				false,
				time.Now(),
				&dockerContainer.Config{
					Labels:       map[string]string{},
					ExposedPorts: dockerNetwork.PortSet{},
				},
			)
			c.SetStale(true)
			containers[i] = c
		}

		client := mockUpdate.CreateFakeClient(
			&mockUpdate.TestData{
				Containers: containers,
				Staleness: map[string]bool{
					"container-0": true,
					"container-1": true,
					"container-2": true,
				},
			},
			false,
			false,
		)

		// Pretend the stop phase already put all three aside.
		stepped := map[container.ContainerID]*containerReplacement{}
		for _, c := range containers {
			stepped[c.ID()] = &containerReplacement{source: c, aside: selfupdate.ResumeRename(c, c.Name())}
		}

		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		progress := state.Progress{}

		var cleanup []cleanup.RemovedImageInfo

		failed := restartContainersInSortedOrder(newTestLogger(t),
			ctx,
			containers,
			map[container.ContainerID]struct{}{},
			client,
			updateParams.Params{Timeout: 0},
			stepped,
			&cleanup,
			&progress,
		)

		assert.Empty(t, failed, "stopped containers must still be recreated after cancel")
		assert.Equal(t, int32(3), client.TestData.CreateContainerCount.Load())
		assert.Equal(t, int32(3), client.TestData.StartContainerByIDCount.Load())
	})
}

// Tests for performRollingRestart cancellation handling.
// These tests verify that when context cancellation occurs during rolling restart:
// 1. All remaining containers are logged with appropriate fields
// 2. All remaining containers are added to the failed map with wrapped errors
// 3. Error messages contain "restart skipped"
// 4. Edge cases (cancellation at start, middle, end) are handled correctly.
//
// Important: When context is canceled at index i, the function adds the current container
// at index i to the failed map, then adds containers from i+1 to the end.
// All containers from i to the end are properly logged and tracked as failed.
func Test_performRollingRestart(t *testing.T) {
	t.Parallel()

	t.Run("context is canceled during iteration", func(t *testing.T) {
		t.Parallel()

		// Table-driven tests for various cancellation scenarios.
		// Note: When context is already canceled at the start (i = 0),
		// all containers from 0 to len-1 are added to failed.
		testCases := []rollingRestartTestCase{
			{
				name:                "cancellation_at_start_all_skipped",
				numContainers:       3,
				cancelAtIndex:       0, // Context already canceled - at i=0, containers 0,1,2 are skipped
				expectedSkipped:     3, // containers 0, 1, and 2 are added to failed
				expectedLogMessages: 3,
				description:         "When context is canceled at the start, all containers should be skipped",
			},
			{
				name:                "cancellation_in_middle_partial_skip",
				numContainers:       5,
				cancelAtIndex:       0, // Context already canceled - at i=0, containers 0,1,2,3,4 are skipped
				expectedSkipped:     5, // containers 0,1,2,3,4 are added to failed
				expectedLogMessages: 5,
				description:         "When context is canceled mid-iteration, all containers should be skipped",
			},
			{
				name:                "cancellation_at_end_no_skip",
				numContainers:       3,
				cancelAtIndex:       -1, // No cancellation
				expectedSkipped:     0,
				expectedLogMessages: 0,
				description:         "When no cancellation occurs, all containers should be processed",
			},
			{
				name:                "single_container_canceled",
				numContainers:       1,
				cancelAtIndex:       0, // Context already canceled - at i=0, container 0 is skipped
				expectedSkipped:     1, // container 0 is added to failed
				expectedLogMessages: 1,
				description:         "Single container scenario with cancellation",
			},
			{
				name:                "single_container_not_canceled",
				numContainers:       1,
				cancelAtIndex:       -1, // No cancellation
				expectedSkipped:     0,
				expectedLogMessages: 0,
				description:         "Single container scenario without cancellation",
			},
		}

		for _, tc := range testCases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()

				t.Log(tc.description)

				// Create mock containers with ToRestart set to true.
				containers := make([]*container.Container, tc.numContainers)
				for i := range tc.numContainers {
					containerID := fmt.Sprintf("container-%d", i)
					containerName := fmt.Sprintf("/container-%d", i)
					imageName := fmt.Sprintf("image-%d:latest", i)

					c := mockUpdate.CreateMockContainerWithConfig(
						containerID,
						containerName,
						imageName,
						true,
						false,
						time.Now(),
						&dockerContainer.Config{
							Labels:       map[string]string{},
							ExposedPorts: dockerNetwork.PortSet{},
						},
					)
					// Mark container for restart so it will be processed.
					c.SetStale(true)
					containers[i] = c
				}

				// Create a fake client.
				client := mockUpdate.CreateFakeClient(
					&mockUpdate.TestData{
						Containers: containers,
						Staleness:  make(map[string]bool),
					},
					false,
					false,
				)

				// Mark all containers as stale.
				for i := range tc.numContainers {
					client.TestData.Staleness[fmt.Sprintf("container-%d", i)] = true
				}

				// Set up log capture to verify log messages.
				log, logBuf := logcapture.NewJSON(zerolog.DebugLevel)

				// Create context - either canceled or not based on test case.
				ctx := t.Context()
				if tc.cancelAtIndex >= 0 {
					// Create an already-canceled context to simulate cancellation.
					canceledCtx, cancel := context.WithCancel(t.Context())
					cancel() // Cancel immediately

					ctx = canceledCtx
				}

				// Call performRollingRestart.
				var cleanupImageInfos []cleanup.RemovedImageInfo

				failed := performRollingRestart(log,
					ctx,
					containers,
					map[container.ContainerID]struct{}{},
					client,
					updateParams.Params{},
					&cleanupImageInfos,
					nil, // progress is not needed for this test
				)

				// Verify the number of failed containers.
				require.Len(t, failed, tc.expectedSkipped, "Expected %d failed containers", tc.expectedSkipped)

				// Verify log messages for skipped containers.
				skippedLogCount := 0

				for _, entry := range logcapture.Entries[logcapture.Entry](t, logBuf.String()) {
					if entry["message"] == "Skipped container restart due to context cancellation" {
						skippedLogCount++

						// Verify log fields contain expected keys.
						assert.Contains(t, entry, "container")
						assert.Contains(t, entry, "image")
						assert.Contains(t, entry, "container_id")
					}
				}

				assert.Equal(t, tc.expectedLogMessages, skippedLogCount, "Expected %d log messages for skipped containers", tc.expectedLogMessages)
			})
		}
	})

	t.Run("context is canceled mid-iteration", func(t *testing.T) {
		t.Parallel()

		t.Run("should add remaining containers to failed map with wrapped error", func(t *testing.T) {
			t.Parallel()

			// Create 4 containers.
			// When context is already canceled at the start:
			// - At i=0, ctx.Done() is triggered, so container 0 is added to failed
			// - Then containers 1,2,3 are also added to failed
			// - All 4 containers are properly tracked as failed
			containers := make([]*container.Container, 4)

			for i := range 4 {
				containerID := fmt.Sprintf("container-%d", i)
				containerName := fmt.Sprintf("/container-%d", i)
				imageName := fmt.Sprintf("image-%d:latest", i)

				c := mockUpdate.CreateMockContainerWithConfig(
					containerID,
					containerName,
					imageName,
					true,
					false,
					time.Now(),
					&dockerContainer.Config{
						Labels:       map[string]string{},
						ExposedPorts: dockerNetwork.PortSet{},
					},
				)
				c.SetStale(true)
				containers[i] = c
			}

			client := mockUpdate.CreateFakeClient(
				&mockUpdate.TestData{
					Containers: containers,
					Staleness: map[string]bool{
						"container-0": true,
						"container-1": true,
						"container-2": true,
						"container-3": true,
					},
				},
				false,
				false,
			)

			// Create a canceled context.
			canceledCtx, cancel := context.WithCancel(t.Context())
			cancel()

			// Call performRollingRestart.
			var cleanupImageInfos []cleanup.RemovedImageInfo

			failed := performRollingRestart(newTestLogger(t),
				canceledCtx,
				containers,
				map[container.ContainerID]struct{}{},
				client,
				updateParams.Params{},
				&cleanupImageInfos,
				nil,
			)

			// All 4 containers should be in failed map (containers 0, 1, 2, 3).
			require.Len(t, failed, 4)

			// Verify all containers 0, 1, 2, 3 are in failed map with wrapped error.
			for i := range 4 {
				containerID := container.ContainerID(fmt.Sprintf("container-%d", i))
				containerErr, exists := failed[containerID]
				require.True(t, exists, "Container %d should be in failed map", i)

				// Verify error message contains "restart skipped".
				assert.Contains(t, containerErr.Error(), "restart skipped")

				// Verify error wraps context.Canceled.
				require.ErrorIs(t, containerErr, context.Canceled, "Error should wrap context.Canceled")
			}
		})

		t.Run("should log each skipped container with correct fields", func(t *testing.T) {
			t.Parallel()

			// Create containers.
			// When context is already canceled at the start:
			// - At i=0, ctx.Done() is triggered, so container 0 is logged and added to failed
			// - Then containers 1,2 are also logged and added to failed
			// - All 3 containers are properly logged
			containers := make([]*container.Container, 3)
			expectedNames := []string{"container-0", "container-1", "container-2"} // All 3 are logged

			for i := range 3 {
				c := mockUpdate.CreateMockContainerWithConfig(
					fmt.Sprintf("container-%d", i),
					fmt.Sprintf("/container-%d", i),
					fmt.Sprintf("image-%d:latest", i),
					true,
					false,
					time.Now(),
					&dockerContainer.Config{
						Labels:       map[string]string{},
						ExposedPorts: dockerNetwork.PortSet{},
					},
				)
				c.SetStale(true)
				containers[i] = c
			}

			client := mockUpdate.CreateFakeClient(
				&mockUpdate.TestData{
					Containers: containers,
					Staleness: map[string]bool{
						"container-0": true,
						"container-1": true,
						"container-2": true,
					},
				},
				false,
				false,
			)

			// Set up log capture.
			log, logBuf := logcapture.NewJSON(zerolog.DebugLevel)

			// Create a canceled context.
			canceledCtx, cancel := context.WithCancel(t.Context())
			cancel()

			// Call performRollingRestart.
			var cleanupImageInfos []cleanup.RemovedImageInfo

			performRollingRestart(log,
				canceledCtx,
				containers,
				map[container.ContainerID]struct{}{},
				client,
				updateParams.Params{},
				&cleanupImageInfos,
				nil,
			)

			// Verify log entries contain expected container details.
			loggedNames := make(map[string]bool)

			for _, entry := range logcapture.Entries[logcapture.Entry](t, logBuf.String()) {
				if entry["message"] == "Skipped container restart due to context cancellation" {
					containerName, ok := entry["container"]
					if ok {
						loggedNames[containerName.(string)] = true
					}

					// Verify all expected fields are present.
					assert.Contains(t, entry, "container")
					assert.Contains(t, entry, "image")
					assert.Contains(t, entry, "container_id")
				}
			}

			// Verify all containers were logged.
			for _, name := range expectedNames {
				assert.Contains(t, loggedNames, name, "Container %s should have been logged", name)
			}

			// Verify we got the expected number of log messages.
			require.Len(t, loggedNames, 3)
		})
	})

	t.Run("context is not canceled", func(t *testing.T) {
		t.Parallel()

		t.Run("should process all containers without adding to failed map", func(t *testing.T) {
			t.Parallel()

			// Create containers.
			containers := make([]*container.Container, 3)

			for i := range 3 {
				c := mockUpdate.CreateMockContainerWithConfig(
					fmt.Sprintf("container-%d", i),
					fmt.Sprintf("/container-%d", i),
					fmt.Sprintf("image-%d:latest", i),
					true,
					false,
					time.Now(),
					&dockerContainer.Config{
						Labels:       map[string]string{},
						ExposedPorts: dockerNetwork.PortSet{},
					},
				)
				c.SetStale(true)
				containers[i] = c
			}

			client := mockUpdate.CreateFakeClient(
				&mockUpdate.TestData{
					Containers: containers,
					Staleness: map[string]bool{
						"container-0": true,
						"container-1": true,
						"container-2": true,
					},
				},
				false,
				false,
			)

			// Set up log capture.
			log, logBuf := logcapture.NewJSON(zerolog.DebugLevel)

			// Call with valid context.
			var cleanupImageInfos []cleanup.RemovedImageInfo

			failed := performRollingRestart(log,
				t.Context(),
				containers,
				map[container.ContainerID]struct{}{},
				client,
				updateParams.Params{},
				&cleanupImageInfos,
				nil,
			)

			// All containers should be processed, none failed due to cancellation.
			assert.Empty(t, failed)

			// Verify no "Skipped container restart" log messages.
			for _, entry := range logcapture.Entries[logcapture.Entry](t, logBuf.String()) {
				assert.NotEqual(t, "Skipped container restart due to context cancellation", entry["message"])
			}
		})
	})

	t.Run("containers are processed in forward order", func(t *testing.T) {
		t.Parallel()

		t.Run("should process containers from first to last", func(t *testing.T) {
			t.Parallel()

			// Create containers.
			containers := make([]*container.Container, 3)

			for i := range 3 {
				c := mockUpdate.CreateMockContainerWithConfig(
					fmt.Sprintf("container-%d", i),
					fmt.Sprintf("/container-%d", i),
					fmt.Sprintf("image-%d:latest", i),
					true,
					false,
					time.Now(),
					&dockerContainer.Config{
						Labels:       map[string]string{},
						ExposedPorts: dockerNetwork.PortSet{},
					},
				)
				c.SetStale(true)
				containers[i] = c
			}

			client := mockUpdate.CreateFakeClient(
				&mockUpdate.TestData{
					Containers: containers,
					Staleness: map[string]bool{
						"container-0": true,
						"container-1": true,
						"container-2": true,
					},
					StopOrder:   []string{},
					CreateOrder: []string{},
				},
				false,
				false,
			)

			// Call with valid context.
			var cleanupImageInfos []cleanup.RemovedImageInfo

			performRollingRestart(newTestLogger(t),
				t.Context(),
				containers,
				map[container.ContainerID]struct{}{},
				client,
				updateParams.Params{},
				&cleanupImageInfos,
				nil,
			)

			// Verify create order is forward (container-0, container-1, container-2).
			require.Len(t, client.TestData.CreateOrder, 3)
			assert.Equal(t, "container-0", client.TestData.CreateOrder[0])
			assert.Equal(t, "container-1", client.TestData.CreateOrder[1])
			assert.Equal(t, "container-2", client.TestData.CreateOrder[2])
		})
	})

	t.Run("rename-based self-update", func(t *testing.T) {
		t.Parallel()

		// The stop phase leaves Watchtower's own container running for its
		// self-update, which renames it and creates its replacement.
		t.Run("should replace the Watchtower container", func(t *testing.T) {
			t.Parallel()

			watchtower := mockUpdate.CreateMockContainerWithConfig(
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
			)
			watchtower.SetStale(true)

			client := mockUpdate.CreateFakeClient(
				&mockUpdate.TestData{
					Containers: []*container.Container{watchtower},
					Staleness:  map[string]bool{"watchtower": true},
				},
				false,
				false,
			)

			var cleanupImageInfos []cleanup.RemovedImageInfo

			failed := performRollingRestart(newTestLogger(t),
				t.Context(),
				[]*container.Container{watchtower},
				map[container.ContainerID]struct{}{},
				client,
				updateParams.Params{RollingRestart: true},
				&cleanupImageInfos,
				nil,
			)

			assert.Empty(t, failed)
			assert.Equal(t, int32(1), client.TestData.RenameContainerCount.Load())
			assert.Equal(t, int32(1), client.TestData.CreateContainerCount.Load())
		})
	})

	t.Run("ephemeral self-update", func(t *testing.T) {
		t.Parallel()

		t.Run("should not wait for health after the orchestrator handoff", func(t *testing.T) {
			t.Parallel()

			// The handoff returns no container ID, since the orchestrator
			// creates the new Watchtower container after this process stops.
			watchtower := mockUpdate.CreateMockContainerWithConfig(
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
			)
			watchtower.SetStale(true)

			client := mockUpdate.CreateFakeClient(
				&mockUpdate.TestData{
					Containers: []*container.Container{watchtower},
					Staleness:  map[string]bool{"watchtower": true},
				},
				false,
				false,
			)

			log, logBuf := logcapture.NewJSON(zerolog.DebugLevel)

			var cleanupImageInfos []cleanup.RemovedImageInfo

			failed := performRollingRestart(log,
				t.Context(),
				[]*container.Container{watchtower},
				map[container.ContainerID]struct{}{},
				client,
				updateParams.Params{RollingRestart: true, EphemeralSelfUpdate: true},
				&cleanupImageInfos,
				nil,
			)

			assert.Empty(t, failed)
			assert.Equal(t, int32(0), client.TestData.WaitForContainerHealthyCount.Load())

			for _, entry := range logcapture.Entries[logcapture.Entry](t, logBuf.String()) {
				assert.NotEqual(t, "Failed to wait for container to become healthy", entry["message"])
			}
		})
	})
}

// Test_recordReplacement verifies that the image to remove keeps the image name
// of the replaced container when a Git rebuild sets another name for the
// replacement.
func Test_recordReplacement(t *testing.T) {
	t.Parallel()

	c := modelfixture.Container(containerfixture.WithImageName("app:git-0123456"))
	c.SetStale(true)
	c.SetImageName("app:git-0123456789ab")

	var images []cleanup.RemovedImageInfo

	recordReplacement(newTestLogger(t), c, "new-id", false, &images, nil)

	require.Len(t, images, 1)
	assert.Equal(t, "app:git-0123456", images[0].ImageName)
}

// TestRun verifies that both restart modes record a container the end of the
// session left untouched as skipped and return the error of the session's
// context. The caller tells a stop signal from a passed deadline by that error.
func TestRun(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		rolling bool
		// wantErr is the error of the ended context. It decides whether a
		// passed deadline or a stop ends the session.
		wantErr error
	}{
		{name: "rolling restarts, stopped", rolling: true, wantErr: context.Canceled},
		{name: "rolling restarts, past the deadline", rolling: true, wantErr: context.DeadlineExceeded},
		{name: "batch restarts, stopped", wantErr: context.Canceled},
		{name: "batch restarts, past the deadline", wantErr: context.DeadlineExceeded},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			log, logBuf := logcapture.NewJSON(zerolog.DebugLevel)

			c := mockUpdate.CreateMockContainerWithConfig(
				"container-0",
				"/container-0",
				"image-0:latest",
				true,
				false,
				time.Now(),
				&dockerContainer.Config{
					Labels:       map[string]string{},
					ExposedPorts: dockerNetwork.PortSet{},
				},
			)
			c.SetStale(true)

			client := mockUpdate.CreateFakeClient(
				&mockUpdate.TestData{
					Containers: []*container.Container{c},
					Staleness:  map[string]bool{"container-0": true},
				},
				false,
				false,
			)

			config := updateParams.Params{RollingRestart: tt.rolling}
			progress := state.Progress{}
			progress.AddScanned(log, c, "sha256:new", config)

			deadline := time.Now().Add(time.Hour)
			if errors.Is(tt.wantErr, context.DeadlineExceeded) {
				deadline = time.Now().Add(-time.Second)
			}

			ctx, cancel := context.WithDeadline(t.Context(), deadline)
			cancel()

			var cleanupImageInfos []cleanup.RemovedImageInfo

			err := Run(log, ctx, []*container.Container{c}, nil, client, config, &cleanupImageInfos, &progress)
			require.ErrorIs(t, err, tt.wantErr)

			report := progress.Report(log)
			require.Len(t, report.Skipped(), 1)
			assert.Equal(t, "container-0", report.Skipped()[0].Name())
			assert.Empty(t, report.Failed())
			assert.Empty(t, report.Updated())
			assert.Empty(t, cleanupImageInfos)
			assert.Equal(t, 1, strings.Count(logBuf.String(), "due to context cancellation"), "the skip is logged once")
		})
	}
}

// TestRun_collectsImagesOfReplacedContainers verifies that in both restart
// modes Run adds the old image of a container the session replaced before the
// restart phase, even when nothing restarts and the update was canceled.
func TestRun_collectsImagesOfReplacedContainers(t *testing.T) {
	t.Parallel()

	for _, rolling := range []bool{true, false} {
		t.Run(fmt.Sprintf("rolling restart %t", rolling), func(t *testing.T) {
			t.Parallel()

			replaced := modelfixture.Container(
				containerfixture.WithName("/app"),
				containerfixture.WithID("app-id"),
				containerfixture.WithImageName("app:latest"),
				containerfixture.WithImageID("sha256:old"),
			)

			ctx, cancel := context.WithCancel(t.Context())
			cancel()

			var images []cleanup.RemovedImageInfo

			err := Run(newTestLogger(t), ctx, nil, []*container.Container{replaced}, mockRestart.NewMockClient(t),
				updateParams.Params{RollingRestart: rolling}, &images, &state.Progress{})

			require.NoError(t, err)
			assert.Equal(t, []cleanup.RemovedImageInfo{{
				ImageID:       "sha256:old",
				ContainerID:   "app-id",
				ImageName:     "app:latest",
				ContainerName: "app",
			}}, images)
		})
	}
}

// TestRun_endAfterLastReplacement verifies that a session whose context ends
// once every container has its outcome returns no error. The update ends while
// the replacement of app starts. By then Watchtower couldn't stop other or
// found it gone, so other keeps that outcome.
func TestRun_endAfterLastReplacement(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		stopErr     error
		wantSkipped bool
	}{
		{name: "failed container", stopErr: errors.New("daemon unavailable")},
		{name: "skipped container", stopErr: cerrdefs.ErrNotFound, wantSkipped: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			log := newTestLogger(t)
			app := modelfixture.Container(containerfixture.WithName("/app"), containerfixture.WithID("app-id"))
			other := modelfixture.Container(containerfixture.WithName("/other"), containerfixture.WithID("other-id"))
			progress := state.Progress{}

			for _, c := range []*container.Container{app, other} {
				c.SetStale(true)
				progress.AddScanned(log, c, "sha256:new", updateParams.Params{})
			}

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			client := mockRestart.NewMockClient(t)
			client.EXPECT().SnapshotCopyFiles(mock.Anything, mock.Anything).Return(nil).Times(2)
			expectEarlyCreate(client, other, "new-other")
			client.EXPECT().StopContainer(mock.Anything, other, mock.Anything).Return(tt.stopErr).Once()
			client.EXPECT().DiscardCopyFiles(other.ID()).Once()
			expectReplacementRemoved(client, "new-other")

			// A container that Watchtower couldn't stop starts again.
			if !tt.wantSkipped {
				client.EXPECT().StartContainerByID(mock.Anything, other.ID()).Return(nil).Once()
			}

			expectEarlyCreate(client, app, "new-app")
			expectStepAside(client, app)
			expectPlaced(client, app, "new-app")
			client.EXPECT().StartContainerByID(mock.Anything, container.ContainerID("new-app")).
				RunAndReturn(func(context.Context, container.ContainerID) error {
					cancel()

					return nil
				}).Once()
			client.EXPECT().RemoveContainer(mock.Anything, app).Return(nil).Once()

			err := Run(log, ctx, []*container.Container{app, other}, nil, client, updateParams.Params{},
				&[]cleanup.RemovedImageInfo{}, &progress)
			require.NoError(t, err)

			report := progress.Report(log)
			assert.Len(t, report.Updated(), 1)

			settled := report.Failed()
			if tt.wantSkipped {
				settled = report.Skipped()
			}

			require.Len(t, settled, 1)
			assert.Equal(t, other.ID(), settled[0].ID())
			assert.Contains(t, settled[0].Error(), tt.stopErr.Error())
		})
	}
}

// TestRun_deadlineDuringAStep verifies that in both restart modes a session
// past its deadline returns an error only when the deadline interrupted a
// container. The copy-file snapshot of one container fails with a deadline
// error, either at its own time limit or at the session's deadline. The
// session's deadline passes in both cases. In the first it passes while the
// replacement of app starts, after which every container has its outcome.
func TestRun_deadlineDuringAStep(t *testing.T) {
	t.Parallel()

	for _, rolling := range []bool{true, false} {
		for _, interrupted := range []bool{true, false} {
			t.Run(fmt.Sprintf("rolling %t, interrupted %t", rolling, interrupted), func(t *testing.T) {
				t.Parallel()

				synctest.Test(t, func(t *testing.T) {
					log := newTestLogger(t)
					app := modelfixture.Container(containerfixture.WithName("/app"), containerfixture.WithID("app-id"))
					slow := modelfixture.Container(containerfixture.WithName("/slow"), containerfixture.WithID("slow-id"))
					config := updateParams.Params{RollingRestart: rolling}
					progress := state.Progress{}

					// Batch restarts stop the last container first.
					containers := []*container.Container{app, slow}
					if rolling {
						containers = []*container.Container{slow, app}
					}

					if interrupted {
						containers = []*container.Container{slow}
					}

					for _, c := range containers {
						c.SetStale(true)
						progress.AddScanned(log, c, "sha256:new", config)
					}

					ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
					defer cancel()

					client := mockRestart.NewMockClient(t)
					client.EXPECT().SnapshotCopyFiles(mock.Anything, slow).
						RunAndReturn(func(context.Context, *container.Container) error {
							if interrupted {
								<-ctx.Done()
							}

							return context.DeadlineExceeded
						}).Once()
					client.EXPECT().StartContainerByID(mock.Anything, slow.ID()).Return(nil).Once()

					if !interrupted {
						client.EXPECT().SnapshotCopyFiles(mock.Anything, app).Return(nil).Once()
						expectEarlyCreate(client, app, "new-app")
						expectStepAside(client, app)
						expectPlaced(client, app, "new-app")
						client.EXPECT().StartContainerByID(mock.Anything, container.ContainerID("new-app")).
							RunAndReturn(func(context.Context, container.ContainerID) error {
								<-ctx.Done()

								return nil
							}).Once()
						client.EXPECT().RemoveContainer(mock.Anything, app).Return(nil).Once()

						if rolling {
							client.EXPECT().WaitForContainerHealthy(mock.Anything, container.ContainerID("new-app"), mock.Anything).
								Return(nil).Once()
						}
					}

					err := Run(log, ctx, containers, nil, client, config, &[]cleanup.RemovedImageInfo{}, &progress)
					if interrupted {
						require.ErrorIs(t, err, context.DeadlineExceeded)
					} else {
						require.NoError(t, err)
					}

					report := progress.Report(log)
					require.Len(t, report.Failed(), 1)
					assert.Equal(t, slow.ID(), report.Failed()[0].ID())
					assert.Len(t, report.Updated(), len(containers)-1)
				})
			})
		}
	}
}

// TestRun_deadlineDuringPreUpdateHook verifies that a session whose deadline
// cuts a pre-update hook short returns an error in both restart modes.
func TestRun_deadlineDuringPreUpdateHook(t *testing.T) {
	t.Parallel()

	for _, rolling := range []bool{true, false} {
		t.Run(fmt.Sprintf("rolling %t", rolling), func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				log := newTestLogger(t)
				app := modelfixture.Container(
					containerfixture.WithName("/app"),
					containerfixture.WithID("app-id"),
					containerfixture.WithContainerState(dockerContainer.State{Running: true}),
					containerfixture.WithLabels(map[string]string{labels.LifecyclePreUpdate: "/hook.sh"}),
				)
				app.SetStale(true)

				config := updateParams.Params{RollingRestart: rolling, LifecycleHooks: true}
				progress := state.Progress{}
				progress.AddScanned(log, app, "sha256:new", config)

				ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
				defer cancel()

				client := mockRestart.NewMockClient(t)
				client.EXPECT().ExecuteCommand(mock.Anything, app, mock.Anything, mock.Anything, mock.Anything).
					RunAndReturn(func(hookCtx context.Context, _ *container.Container, _ string, _ int, _ string) (bool, error) {
						<-hookCtx.Done()

						return false, hookCtx.Err()
					}).Once()
				client.EXPECT().StartContainerByID(mock.Anything, app.ID()).Return(nil).Once()

				err := Run(log, ctx, []*container.Container{app}, nil, client, config, &[]cleanup.RemovedImageInfo{}, &progress)
				require.ErrorIs(t, err, context.DeadlineExceeded)
				assert.Len(t, progress.Report(log).Failed(), 1)
			})
		})
	}
}

// TestClientErrorsNamedOnce verifies that a failed stop, remove, create,
// start or Watchtower rename, or a failed ephemeral self-update orchestrator,
// reports the container client's error as it is. The client's error already
// names the step, so the restart adds no second prefix.
func TestClientErrorsNamedOnce(t *testing.T) {
	t.Parallel()

	t.Run("stop and rename aside", func(t *testing.T) {
		t.Parallel()

		for _, step := range []string{"stop", "rename"} {
			t.Run(step, func(t *testing.T) {
				t.Parallel()

				text := "failed to " + step + " container: daemon unavailable"
				clientErr := errors.New(text)
				source := staleMockContainer()
				unstarted := mockUpdate.CreateMockContainer("new-app", "/app-replacement", "app:latest", time.Now())

				client := mockRestart.NewMockClient(t)
				client.EXPECT().SnapshotCopyFiles(mock.Anything, source).Return(nil)
				expectEarlyCreate(client, source, "new-app")

				if step == "stop" {
					client.EXPECT().StopContainer(mock.Anything, source, time.Second).Return(clientErr)
				} else {
					client.EXPECT().StopContainer(mock.Anything, source, time.Second).Return(nil)
					client.EXPECT().RenameContainer(mock.Anything, source.ID(), source.ReplacedName()).Return(clientErr)
				}

				client.EXPECT().GetContainer(mock.Anything, container.ContainerID("new-app")).Return(unstarted, nil)
				client.EXPECT().StopAndRemoveContainer(mock.Anything, unstarted, mock.Anything).Return(nil)
				client.EXPECT().DiscardCopyFiles(source.ID())

				r, err := stopStaleContainer(
					newTestLogger(t),
					t.Context(),
					source,
					nil,
					client,
					updateParams.Params{Timeout: time.Second},
					nil,
				)
				require.Same(t, clientErr, err)
				require.EqualError(t, err, text)
				assert.Nil(t, r)
			})
		}
	})

	t.Run("create", func(t *testing.T) {
		t.Parallel()

		text := "failed to create container: daemon unavailable"
		clientErr := errors.New(text)
		client := mockRestart.NewMockClient(t)
		r := steppedAside(t, client, "")
		client.EXPECT().
			CreateContainer(mock.Anything, r.source, "app").
			Return("", clientErr)
		client.EXPECT().RenameContainer(mock.Anything, r.source.ID(), "app").Return(nil).Once()
		client.EXPECT().StartContainerByID(mock.Anything, r.source.ID()).Return(nil).Once()

		_, _, err := restartStaleContainer(newTestLogger(t), t.Context(), r.source, r, client, updateParams.Params{})
		require.Same(t, clientErr, err)
		require.EqualError(t, err, text)
	})

	t.Run("start", func(t *testing.T) {
		t.Parallel()

		text := "failed to start container abc123: daemon unavailable"
		clientErr := errors.New(text)
		client := mockRestart.NewMockClient(t)
		r := steppedAside(t, client, "")
		failedNew := modelfixture.Container(containerfixture.WithID("abc123"))

		mock.InOrder(
			client.EXPECT().CreateContainer(mock.Anything, r.source, "app").Return(container.ContainerID("abc123"), nil).Once(),
			client.EXPECT().StartContainerByID(mock.Anything, container.ContainerID("abc123")).Return(clientErr).Once(),
			client.EXPECT().GetContainer(mock.Anything, container.ContainerID("abc123")).Return(failedNew, nil).Once(),
			client.EXPECT().StopAndRemoveContainer(mock.Anything, failedNew, mock.Anything).Return(nil).Once(),
			client.EXPECT().RenameContainer(mock.Anything, r.source.ID(), "app").Return(nil).Once(),
			client.EXPECT().StartContainerByID(mock.Anything, r.source.ID()).Return(nil).Once(),
		)

		_, _, err := restartStaleContainer(
			newTestLogger(t),
			t.Context(),
			r.source,
			r,
			client,
			updateParams.Params{ReviveStopped: true},
		)
		require.Same(t, clientErr, err)
		require.EqualError(t, err, text)
	})

	t.Run("Watchtower rename", func(t *testing.T) {
		t.Parallel()

		text := "failed to rename container: daemon unavailable"
		clientErr := errors.New(text)
		source := newWatchtowerContainer()
		client := mockRestart.NewMockClient(t)
		client.EXPECT().
			RenameContainer(mock.Anything, source.ID(), source.OldWatchtowerName()).
			Return(clientErr)

		_, renamed, err := restartStaleContainer(newTestLogger(t), t.Context(), source, nil, client, updateParams.Params{})
		require.Same(t, clientErr, err)
		require.EqualError(t, err, text)
		assert.False(t, renamed)
	})

	t.Run("ephemeral self-update orchestrator", func(t *testing.T) {
		t.Parallel()

		text := "failed to start ephemeral orchestrator container: daemon unavailable"
		clientErr := errors.New(text)
		source := newWatchtowerContainer()
		client := mockRestart.NewMockClient(t)
		client.EXPECT().
			CreateEphemeralOrchestrator(mock.Anything, source, mock.Anything, mock.Anything).
			Return("", clientErr)

		_, _, err := restartStaleContainer(
			newTestLogger(t),
			t.Context(),
			source,
			nil,
			client,
			updateParams.Params{EphemeralSelfUpdate: true},
		)
		require.Same(t, clientErr, err)
		require.EqualError(t, err, text)
	})
}

// TestRestartStaleContainer_AlreadyRenamedStartFails verifies that a failed
// start of a replacement for a Watchtower already under its "watchtower-old-"
// name removes the replacement and leaves the source's name alone.
//
// This restart did not rename the source, so it has no original name to give
// back. The mock fails the test on any rename.
func TestRestartStaleContainer_AlreadyRenamedStartFails(t *testing.T) {
	t.Parallel()

	const newID = container.ContainerID("replacement-id")

	startErr := errors.New("failed to start container replacement-id: daemon unavailable")
	source := mockUpdate.CreateMockContainerWithConfig(
		"abc123def456",
		"/watchtower-old-abc123def456",
		"watchtower:latest",
		true,
		false,
		time.Now(),
		&dockerContainer.Config{Labels: map[string]string{"com.centurylinklabs.watchtower": "true"}},
	)
	failed := mockUpdate.CreateMockContainer(string(newID), "/watchtower-old-abc123def456", "watchtower:latest", time.Now())

	client := mockRestart.NewMockClient(t)
	client.EXPECT().CreateContainer(mock.Anything, source, mock.Anything).Return(newID, nil).Once()
	client.EXPECT().StartContainerByID(mock.Anything, newID).Return(startErr).Once()
	client.EXPECT().GetContainer(mock.Anything, newID).Return(failed, nil).Once()
	client.EXPECT().StopAndRemoveContainer(mock.Anything, failed, time.Duration(0)).Return(nil).Once()

	newContainerID, renamed, err := restartStaleContainer(newTestLogger(t), t.Context(), source, nil, client, updateParams.Params{})
	require.Same(t, startErr, err)
	assert.Empty(t, newContainerID)
	assert.True(t, renamed, "the source keeps its old name")
}

// TestRecordRestartOutcomes verifies that each failed restart is recorded and reported once.
//
// Each failure is logged at error level with its container, image and error,
// in container ID order. With five failures, an unsorted map order fails most
// runs. A deliberate skip is recorded as skipped and logs no failure.
func TestRecordRestartOutcomes(t *testing.T) {
	t.Parallel()

	log, logBuf := logcapture.NewJSON(zerolog.DebugLevel)
	nop := zerolog.Nop()

	const failures = 5

	progress := state.Progress{}
	outcomes := make(map[container.ContainerID]error, failures+1)
	wantNames := make([]string, 0, failures)

	for index := range failures {
		failing, newImage := reportfixture.Container(index, state.FailedState)
		progress.AddScanned(&nop, failing, newImage, updateParams.Params{})
		outcomes[failing.ID()] = fmt.Errorf("pre-update command failed: exit code %d", index+1)
		wantNames = append(wantNames, failing.Name())
	}

	skipping, skippingImage := reportfixture.Container(0, state.SkippedState)
	progress.AddScanned(&nop, skipping, skippingImage, updateParams.Params{})
	outcomes[skipping.ID()] = skipped(errors.New("pre-update command asked to skip"))

	recordRestartOutcomes(log, &progress, nil, outcomes, updateParams.Params{})

	report := progress.Report(&nop)
	assert.Len(t, report.Failed(), len(wantNames))
	require.Len(t, report.Skipped(), 1)
	assert.Equal(t, skipping.ID(), report.Skipped()[0].ID())

	var gotNames []string

	for _, entry := range logcapture.Entries[logcapture.Entry](t, logBuf.String()) {
		if entry["message"] != logging.ContainerUpdateFailed {
			continue
		}

		gotNames = append(gotNames, entry["container"].(string))

		assert.Equal(t, "error", entry["level"])
		assert.Equal(t, "mock/"+entry["container"].(string)+":latest", entry["image"])
		assert.Contains(t, entry["error"], "pre-update command failed")
	}

	assert.Equal(t, wantNames, gotNames, "one line per failure, in container ID order")
}

// newRebindingContainer returns a container marked for rebinding to the
// network container vpn, with pre-update and post-update commands, running or
// stopped.
//
// Parameters:
//   - running: Whether the container is running.
//
// Returns:
//   - *container.Container: The rebinding container.
func newRebindingContainer(running bool) *container.Container {
	return rebound("torrent", "vpn",
		containerfixture.WithContainerState(dockerContainer.State{Running: running}),
		containerfixture.WithLabels(map[string]string{
			labels.LifecyclePreUpdate:  "/pre-update.sh",
			labels.LifecyclePostUpdate: "/post-update.sh",
		}),
	)
}

// TestShouldRecreate verifies which containers the restart phase should
// recreate. A rebound Watchtower container should wait until the container
// whose network it joins or that it has a legacy link to has restarted,
// unless that container is not in the restart list, as after Compose
// recreated it.
func TestShouldRecreate(t *testing.T) {
	t.Parallel()

	isWatchtower := containerfixture.WithLabels(map[string]string{labels.Watchtower: "true"})
	vpn := modelfixture.Container(containerfixture.WithName("/vpn"), containerfixture.WithID("vpn-id"))
	app := modelfixture.Container(containerfixture.WithName("/app"), containerfixture.WithID("app-id"))
	watchtower := modelfixture.Container(containerfixture.WithName("/watchtower"),
		containerfixture.WithID("watchtower-id"), isWatchtower)
	reboundWatchtower := rebound("watchtower", "vpn", isWatchtower)
	linkedWatchtower := modelfixture.Container(containerfixture.WithName("/watchtower"),
		containerfixture.WithID("watchtower-id"), containerfixture.WithLinks([]string{"/vpn:/watchtower/vpn"}), isWatchtower)
	linkedWatchtower.SetRebinding(true)

	tests := []struct {
		name       string
		c          *container.Container
		wasStopped bool
		containers []*container.Container
		restarted  []*container.Container
		want       bool
	}{
		{name: "a stopped container", c: app, wasStopped: true, want: true},
		{name: "a container that was not stopped", c: app, want: false},
		{name: "a Watchtower container", c: watchtower, want: true},
		{
			name:       "a rebound Watchtower container after the container it joins",
			c:          reboundWatchtower,
			containers: []*container.Container{app, vpn, reboundWatchtower},
			restarted:  []*container.Container{app, vpn},
			want:       true,
		},
		{
			name:       "a rebound Watchtower container whose network container did not restart",
			c:          reboundWatchtower,
			containers: []*container.Container{app, vpn, reboundWatchtower},
			restarted:  []*container.Container{app},
			want:       false,
		},
		{
			name:       "a rebound Watchtower container whose link target did not restart",
			c:          linkedWatchtower,
			containers: []*container.Container{app, vpn, linkedWatchtower},
			restarted:  []*container.Container{app},
			want:       false,
		},
		{
			name:       "a rebound Watchtower container after its link target",
			c:          linkedWatchtower,
			containers: []*container.Container{app, vpn, linkedWatchtower},
			restarted:  []*container.Container{app, vpn},
			want:       true,
		},
		{
			name:       "a rebound Watchtower container whose network container is not in the list",
			c:          reboundWatchtower,
			containers: []*container.Container{app, reboundWatchtower},
			restarted:  []*container.Container{app},
			want:       true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			assert.Equal(t, tt.want, shouldRecreate(tt.c, tt.wasStopped, tt.containers, tt.restarted))
		})
	}
}

// TestReplacementRuns verifies that a container recreated against its network
// container's replacement after its own replacement failed counts as running,
// as a replacement that started does, while any other failure and a
// replacement left stopped do not.
func TestReplacementRuns(t *testing.T) {
	t.Parallel()

	running := modelfixture.Container(containerfixture.WithName("/app"),
		containerfixture.WithContainerState(dockerContainer.State{Running: true}))
	stopped := modelfixture.Container(containerfixture.WithName("/app"),
		containerfixture.WithContainerState(dockerContainer.State{Status: "exited"}))
	failure := errors.New("start failed")
	reboundErr := fmt.Errorf("%w, and %w", failure, errRebound)

	tests := []struct {
		name   string
		c      *container.Container
		config updateParams.Params
		err    error
		want   bool
	}{
		{name: "started replacement", c: running, want: true},
		{name: "replacement left stopped by no-restart", c: running, config: updateParams.Params{NoRestart: true}, want: false},
		{name: "stopped container", c: stopped, want: false},
		{name: "failed replacement", c: running, err: failure, want: false},
		{name: "recreated against the replacement of a container it needs", c: running, err: reboundErr, want: true},
		{name: "recreated and left stopped", c: stopped, err: reboundErr, want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			assert.Equal(t, tt.want, replacementRuns(tt.c, tt.config, tt.err))
		})
	}
}

// TestReplaceContainer_rebound verifies that a rolling restart waits on the
// health check of a container recreated against the replacement of the
// container whose network it joins. The wait matches the one for a
// replacement that started, and the result still reports the failed update.
// Watchtower doesn't wait for a recreated container left stopped, and the
// strict mock fails on any other wait.
func TestReplaceContainer_rebound(t *testing.T) {
	t.Parallel()

	startErr := errors.New("start failed")

	for _, running := range []bool{true, false} {
		t.Run(fmt.Sprintf("running=%t", running), func(t *testing.T) {
			t.Parallel()

			client := mockRestart.NewMockClient(t)
			r := steppedAside(t, client, "",
				containerfixture.WithNetworkMode("container:vpn"),
				containerfixture.WithContainerState(dockerContainer.State{Running: running}))
			r.source.SetStale(true)

			vpn := modelfixture.Container(containerfixture.WithName("/vpn"), containerfixture.WithID("vpn-id"))
			provider := newContainerReplacement(vpn, nil, nil)
			provider.newID = "new-vpn"
			r.stepped = map[container.ContainerID]*containerReplacement{vpn.ID(): provider, r.source.ID(): r}

			// A stopped container's replacement never starts. Its create alone
			// fails it.
			created, createErr := container.ContainerID("new-app"), error(nil)
			if !running {
				created, createErr = "", errors.New("create failed")
			}

			calls := []*mock.Call{client.EXPECT().CreateContainer(liveContext, r.source, "app").Return(created, createErr).Once()}
			if running {
				calls = append(calls, client.EXPECT().StartContainerByID(liveContext, container.ContainerID("new-app")).Return(startErr).Once())
				calls = append(calls, expectReplacementRemoved(client, "new-app")...)
			}

			calls = append(calls,
				client.EXPECT().SnapshotCopyFiles(liveContext, r.source).Return(nil).Once(),
				client.EXPECT().CreateContainer(liveContext, r.source, "app").Return("rebound-app", nil).Once(),
			)
			if running {
				calls = append(calls,
					client.EXPECT().StartContainerByID(liveContext, container.ContainerID("rebound-app")).Return(nil).Once(),
					client.EXPECT().WaitForContainerHealthy(mock.Anything, container.ContainerID("rebound-app"), mock.Anything).
						Return(nil).Once(),
				)
			}

			mock.InOrder(calls...)

			var images []cleanup.RemovedImageInfo

			err := replaceContainer(newTestLogger(t), t.Context(), r.source, r, client, updateParams.Params{}, &images, nil)

			require.ErrorIs(t, err, errRebound)
			assert.Empty(t, images)
		})
	}
}

// rebound returns a rebound container named name, with the ID name-id, that
// joins the network namespace of the container named provider.
func rebound(name, provider string, updates ...containerfixture.Update) *container.Container {
	c := modelfixture.Container(append([]containerfixture.Update{
		containerfixture.WithName("/" + name),
		containerfixture.WithID(name + "-id"),
		containerfixture.WithNetworkMode("container:" + provider),
	}, updates...)...)
	c.SetRebinding(true)

	return c
}

// TestPrepareStop_boundsSnapshot verifies that the copy-file snapshot has a
// deadline of its own when the container's preparation runs on a context
// without one, as a repair's does once the update ends.
func TestPrepareStop_boundsSnapshot(t *testing.T) {
	t.Parallel()

	c := modelfixture.Container(containerfixture.WithName("/app"), containerfixture.WithID("app-id"))

	client := mockRestart.NewMockClient(t)
	client.EXPECT().SnapshotCopyFiles(boundedLiveContext, c).Return(nil).Once()

	err := prepareStop(newTestLogger(t), context.WithoutCancel(t.Context()), c, client, updateParams.Params{})
	require.NoError(t, err)
}

// TestPrepareStop_boundsDetachedHook verifies that a pre-update hook without a
// time limit gets a deadline when its context can never end, which is the case
// for a repair. On the update's own context the hook keeps waiting without a
// deadline until the update ends.
func TestPrepareStop_boundsDetachedHook(t *testing.T) {
	t.Parallel()

	unbounded := mock.MatchedBy(func(ctx context.Context) bool {
		_, bounded := ctx.Deadline()

		return !bounded
	})

	tests := []struct {
		hookCtx  any
		name     string
		detached bool
	}{
		{name: "context that can never end", detached: true, hookCtx: boundedLiveContext},
		{name: "update's context", hookCtx: unbounded},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			c := modelfixture.Container(
				containerfixture.WithName("/app"),
				containerfixture.WithID("app-id"),
				containerfixture.WithContainerState(dockerContainer.State{Running: true}),
				containerfixture.WithLabels(map[string]string{
					labels.LifecyclePreUpdate:        "/hook.sh",
					labels.LifecyclePreUpdateTimeout: "0",
				}),
			)

			client := mockRestart.NewMockClient(t)
			client.EXPECT().ExecuteCommand(tt.hookCtx, c, "/hook.sh", 0, mock.Anything).Return(false, nil).Once()
			client.EXPECT().SnapshotCopyFiles(mock.Anything, c).Return(nil).Once()

			ctx := t.Context()
			if tt.detached {
				ctx = context.WithoutCancel(ctx)
			}

			err := prepareStop(newTestLogger(t), ctx, c, client, updateParams.Params{LifecycleHooks: true})
			require.NoError(t, err)
		})
	}
}

// TestStopStaleContainer_rebinding verifies that a rebound container stops
// and steps aside without its pre-update command, because Watchtower does not
// update it. Its replacement waits for the container it joins. The strict mock
// fails on any command execution or create.
func TestStopStaleContainer_rebinding(t *testing.T) {
	t.Parallel()

	vpn := modelfixture.Container(containerfixture.WithName("/vpn"), containerfixture.WithID("vpn-id"))
	vpn.SetStale(true)

	c := newRebindingContainer(true)
	client := mockRestart.NewMockClient(t)
	client.EXPECT().SnapshotCopyFiles(mock.Anything, c).Return(nil).Once()
	expectStepAside(client, c)

	r, err := stopStaleContainer(newTestLogger(t), t.Context(), c, []*container.Container{vpn, c}, client,
		updateParams.Params{LifecycleHooks: true}, nil)
	require.NoError(t, err)
	require.NotNil(t, r)
	assert.Empty(t, r.newID)
}

// TestRestartStaleContainer_revive verifies that revive-stopped starts a
// stopped container that has an update of its own and leaves a container
// recreated because of another container in its previous state. The strict
// mock fails on an unexpected start or post-update command lookup.
func TestRestartStaleContainer_revive(t *testing.T) {
	t.Parallel()

	params := updateParams.Params{LifecycleHooks: true, ReviveStopped: true}

	model := func(running bool, update func(*container.Container)) func() *container.Container {
		return func() *container.Container {
			c := modelfixture.Container(
				containerfixture.WithName("/app"),
				containerfixture.WithID("app-id"),
				containerfixture.WithContainerState(dockerContainer.State{Running: running}),
			)
			update(c)

			return c
		}
	}
	linked := func(c *container.Container) { c.SetLinkedToRestarting(true) }
	stale := func(c *container.Container) { c.SetStale(true) }

	tests := []struct {
		name      string
		c         func() *container.Container
		wantStart bool
	}{
		{name: "running rebound container starts again", c: func() *container.Container { return newRebindingContainer(true) }, wantStart: true},
		{name: "stopped rebound container stays stopped", c: func() *container.Container { return newRebindingContainer(false) }},
		{name: "running linked restart starts again", c: model(true, linked), wantStart: true},
		{name: "stopped linked restart stays stopped", c: model(false, linked)},
		{name: "stopped updated container starts", c: model(false, stale), wantStart: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			c := tt.c()
			r := &containerReplacement{source: c, aside: selfupdate.ResumeRename(c, c.Name())}
			client := mockRestart.NewMockClient(t)
			client.EXPECT().CreateContainer(mock.Anything, c, c.Name()).Return(container.ContainerID("new-id"), nil).Once()

			if tt.wantStart {
				client.EXPECT().StartContainerByID(mock.Anything, container.ContainerID("new-id")).Return(nil).Once()
			}

			if tt.wantStart && !c.IsRebinding() {
				client.EXPECT().GetContainer(mock.Anything, container.ContainerID("new-id")).
					Return(modelfixture.Container(containerfixture.WithID("new-id")), nil).Once()
			}

			newID, renamed, err := restartStaleContainer(newTestLogger(t), t.Context(), c, r, client, params)
			require.NoError(t, err)
			assert.False(t, renamed)
			assert.Equal(t, container.ContainerID("new-id"), newID)
		})
	}
}

// TestRecordRestartOutcomes_rebinding verifies that a failed rebind is
// reported as a failed reconnection to its network container, also for a
// container the session did not scan. Such a container is added to the
// report as failed, so every report surface counts and names it.
func TestRecordRestartOutcomes_rebinding(t *testing.T) {
	t.Parallel()

	log, logBuf := logcapture.NewJSON(zerolog.DebugLevel)
	c := newRebindingContainer(true)
	progress := state.Progress{}

	recordRestartOutcomes(log, &progress, []*container.Container{c}, map[container.ContainerID]error{
		c.ID(): errors.New("failed to create container: name in use"),
	}, updateParams.Params{})

	report := progress.Report(log)
	require.Len(t, report.Failed(), 1)
	assert.Equal(t, c.ID(), report.Failed()[0].ID())
	assert.Equal(t, "failed to create container: name in use", report.Failed()[0].Error())

	var reported []logcapture.Entry

	for _, entry := range logcapture.Entries[logcapture.Entry](t, logBuf.String()) {
		if entry["level"] == "error" {
			reported = append(reported, entry)
		}
	}

	require.Len(t, reported, 1)
	assert.Equal(t, logging.ContainerRebindFailed, reported[0]["message"])
	assert.Equal(t, "torrent", reported[0]["container"])
	assert.Equal(t, "vpn", reported[0]["network_container"])
	assert.Equal(t, "failed to create container: name in use", reported[0]["error"])
}

// TestRecordRestartOutcomes_rebindingReplacement verifies that a failed
// rebind of a container that Compose created earlier in the session, in place
// of a container the session scanned, fails that container's status. The
// report then lists the container once, with the rebind's error.
func TestRecordRestartOutcomes_rebindingReplacement(t *testing.T) {
	t.Parallel()

	log := newTestLogger(t)
	scanned := modelfixture.Container(
		containerfixture.WithName("/torrent"),
		containerfixture.WithID("scanned-id"),
	)
	replacement := newRebindingContainer(true)

	progress := state.Progress{}
	progress.AddScanned(log, scanned, "sha256:new", updateParams.Params{})
	progress.MarkForUpdate(log, scanned.ID())
	progress.SetNewContainerID(log, scanned.ID(), replacement.ID())

	recordRestartOutcomes(log, &progress, []*container.Container{replacement}, map[container.ContainerID]error{
		replacement.ID(): errors.New("failed to create container: name in use"),
	}, updateParams.Params{})

	require.Len(t, progress, 1)

	report := progress.Report(log)
	require.Len(t, report.Failed(), 1)
	assert.Equal(t, scanned.ID(), report.Failed()[0].ID())
	assert.Equal(t, "failed to create container: name in use", report.Failed()[0].Error())
}

// Test_replacementStarts verifies when a container's replacement is started.
// A running container's replacement starts. A stopped one's starts when the
// revive-stopped configuration option or the container's own label applies,
// unless the container is recreated because of another container. The
// no-restart configuration option leaves the replacement stopped.
func Test_replacementStarts(t *testing.T) {
	t.Parallel()

	running := dockerContainer.State{Running: true, Status: dockerContainer.StateRunning}
	exited := dockerContainer.State{Status: dockerContainer.StateExited}
	reviveOn := map[string]string{labels.ReviveStopped: "true"}
	reviveOff := map[string]string{labels.ReviveStopped: "false"}

	tests := []struct {
		name   string
		state  dockerContainer.State
		labels map[string]string
		// forAnother recreates the container because of another container.
		forAnother bool
		params     updateParams.Params
		want       bool
	}{
		{name: "running", state: running, want: true},
		{name: "stopped", state: exited},
		{name: "stopped with the option", state: exited, params: updateParams.Params{ReviveStopped: true}, want: true},
		{name: "stopped with the label", state: exited, labels: reviveOn, want: true},
		{
			name:   "stopped with the option and the label off",
			state:  exited,
			labels: reviveOff,
			params: updateParams.Params{ReviveStopped: true},
			want:   true,
		},
		{
			name:   "stopped with the option and the label off under label precedence",
			state:  exited,
			labels: reviveOff,
			params: updateParams.Params{ReviveStopped: true, LabelPrecedence: true},
		},
		{name: "stopped with the label, recreated for another container", state: exited, labels: reviveOn, forAnother: true},
		{
			name:   "stopped with the label under no-restart",
			state:  exited,
			labels: reviveOn,
			params: updateParams.Params{NoRestart: true},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			c := modelfixture.Container(
				containerfixture.WithContainerState(tt.state),
				containerfixture.WithLabels(tt.labels),
			)
			c.SetLinkedToRestarting(tt.forAnother)

			assert.Equal(t, tt.want, replacementStarts(c, tt.params))
		})
	}
}

// TestRun_canceledDuringLastSpan verifies that a rolling
// restart reports the cancellation when the update ends while the stop phase
// of its last span runs and skips a container. The app container links to db,
// so both share a span. The update ends during the app's copy-file snapshot,
// after which app steps aside and gets its replacement while db keeps
// running unchanged.
func TestRun_canceledDuringLastSpan(t *testing.T) {
	t.Parallel()

	db := modelfixture.Container(containerfixture.WithName("/db"), containerfixture.WithID("db-id"))
	app := modelfixture.Container(containerfixture.WithName("/app"), containerfixture.WithID("app-id"),
		containerfixture.WithLinks([]string{"/db:/app/db"}))

	log := newTestLogger(t)
	config := updateParams.Params{RollingRestart: true}
	progress := state.Progress{}

	for _, c := range []*container.Container{db, app} {
		c.SetStale(true)
		progress.AddScanned(log, c, "sha256:new", config)
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	client := mockRestart.NewMockClient(t)
	client.EXPECT().SnapshotCopyFiles(mock.Anything, app).RunAndReturn(func(context.Context, *container.Container) error {
		cancel()

		return nil
	}).Once()
	expectStepAside(client, app)
	client.EXPECT().CreateContainer(liveContext, app, app.Name()).Return(container.ContainerID("new-app"), nil).Once()
	client.EXPECT().StartContainerByID(liveContext, container.ContainerID("new-app")).Return(nil).Once()
	client.EXPECT().WaitForContainerHealthy(mock.Anything, container.ContainerID("new-app"), mock.Anything).
		Return(nil).Once()
	client.EXPECT().RemoveContainer(liveContext, app).Return(nil).Once()

	err := Run(log, ctx, []*container.Container{db, app}, nil, client, config, &[]cleanup.RemovedImageInfo{}, &progress)
	require.ErrorIs(t, err, context.Canceled)

	report := progress.Report(log)
	require.Len(t, report.Skipped(), 1)
	assert.Equal(t, db.ID(), report.Skipped()[0].ID())
	assert.Len(t, report.Updated(), 1)
	assert.Empty(t, report.Failed())
}

// TestRun_finishesRepairsAfterCancel verifies that a canceled update still
// replaces a container that joins the network namespace of a container the
// session replaced before the restart phase, such as through a Compose apply,
// and skips the others. The container would otherwise keep using the removed
// instance. The update returns the cancellation when it skipped a container
// and succeeds otherwise. A rolling restart also waits for the replacement's
// health.
func TestRun_finishesRepairsAfterCancel(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		rolling bool
		others  int
	}{
		{rolling: true, others: 2},
		{rolling: true, others: 0},
		{rolling: false, others: 2},
		{rolling: false, others: 0},
	} {
		t.Run(fmt.Sprintf("rolling restart %t with %d others", tc.rolling, tc.others), func(t *testing.T) {
			t.Parallel()

			vpn := modelfixture.Container(containerfixture.WithName("/vpn"), containerfixture.WithID("vpn-id"))
			repair := modelfixture.Container(
				containerfixture.WithName("/torrent"),
				containerfixture.WithID("torrent-id"),
				containerfixture.WithNetworkMode("container:vpn"),
				containerfixture.WithContainerState(dockerContainer.State{Running: true}),
				containerfixture.WithHealthcheck(dockerContainer.HealthConfig{Test: []string{"CMD", "true"}}),
			)

			containers := make([]*container.Container, 0, tc.others+1)

			for i := range tc.others {
				containers = append(containers, mockUpdate.CreateMockContainerWithConfig(
					fmt.Sprintf("container-%d", i),
					fmt.Sprintf("/container-%d", i),
					fmt.Sprintf("image-%d:latest", i),
					true,
					false,
					time.Now(),
					&dockerContainer.Config{Labels: map[string]string{}, ExposedPorts: dockerNetwork.PortSet{}},
				))
			}

			containers = slices.Insert(containers, min(1, tc.others), repair)

			for _, c := range containers {
				c.SetStale(true)
			}

			client := mockUpdate.CreateFakeClient(
				&mockUpdate.TestData{Containers: containers, Staleness: map[string]bool{}},
				false,
				false,
			)

			ctx, cancel := context.WithCancel(t.Context())
			cancel()

			var cleanupImageInfos []cleanup.RemovedImageInfo

			progress := state.Progress{}

			for _, c := range containers {
				progress.AddScanned(newTestLogger(t), c, "sha256:new", updateParams.Params{})
			}

			log, logBuf := logcapture.NewJSON(zerolog.DebugLevel)

			err := Run(log, ctx, containers, []*container.Container{vpn},
				client, updateParams.Params{RollingRestart: tc.rolling}, &cleanupImageInfos, &progress)

			if tc.others > 0 {
				require.ErrorIs(t, err, context.Canceled)
			} else {
				require.NoError(t, err)
			}

			if tc.rolling {
				assert.Equal(t, int32(1), client.TestData.WaitForContainerHealthyCount.Load(), "the repair's health is awaited")
				assert.NotContains(t, logBuf.String(), "Failed to wait for container to become healthy")
			}

			assert.Equal(t, int32(1), client.TestData.StopContainerCount.Load(), "only the repair stops")
			assert.Equal(t, int32(1), client.TestData.CreateContainerCount.Load(), "only the repair is recreated")

			for _, c := range containers {
				status := progress.StatusOf(c.ID())
				require.NotNil(t, status, c.Name())

				if c == repair {
					assert.NotEmpty(t, status.NewContainerID(), "the repair has a replacement")

					continue
				}

				assert.Empty(t, status.NewContainerID(), c.Name())
				assert.Contains(t, status.Error(), "skipped", c.Name())
			}
		})
	}
}
