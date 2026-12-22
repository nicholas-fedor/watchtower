package restart

import (
	"context"
	"errors"
)

// skipError marks the reason a container was deliberately left untouched, such
// as a pre-update hook asking to skip it or an update canceled before reaching
// it, so the container is reported as skipped rather than failed. Its message
// is the reason's message.
type skipError struct {
	// reason explains why the container was skipped.
	reason error
}

// Error returns the reason's message.
func (e skipError) Error() string {
	return e.reason.Error()
}

// Unwrap returns the reason.
func (e skipError) Unwrap() error {
	return e.reason
}

// endedError marks an outcome that the end of the update caused, such as a
// container skipped after a stop signal or a pre-update hook the session's
// deadline cut short. Its message is the reason's message.
type endedError struct {
	// reason is the skip or the failed step.
	reason error
}

// Error returns the reason's message.
func (e endedError) Error() string {
	return e.reason.Error()
}

// Unwrap returns the reason.
func (e endedError) Unwrap() error {
	return e.reason
}

// skipped marks reason as the cause of a deliberate skip.
//
// Parameters:
//   - reason: Why the container was left untouched.
//
// Returns:
//   - error: The reason, marked as a skip.
func skipped(reason error) error {
	return skipError{reason: reason}
}

// isSkip reports whether err marks a deliberate skip rather than a failure.
// Only errors marked by skipped are skips, so a failure that wraps a
// cancellation, such as a recreation canceled after a container was stopped,
// stays a failure.
//
// Parameters:
//   - err: The outcome of a container's stop or restart.
//
// Returns:
//   - bool: True when err marks a skip.
func isSkip(err error) bool {
	_, ok := errors.AsType[skipError](err)

	return ok
}

// markEnded marks err when the end of ctx caused it.
//
// A step that ran into its own time limit while ctx was live returns the same
// deadline error, and markEnded leaves that error unmarked.
//
// Parameters:
//   - ctx: The update's context, or a detached one that never ends. The end of
//     a context with a limit of its own would count as the end of the update.
//   - err: The step's error.
//
// Returns:
//   - error: err, marked when ctx has ended and err wraps its error.
func markEnded(ctx context.Context, err error) error {
	if ctx.Err() == nil || !errors.Is(err, ctx.Err()) {
		return err
	}

	return endedError{reason: err}
}
