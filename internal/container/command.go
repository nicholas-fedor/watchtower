package container

import (
	"errors"
	"strconv"
	"strings"
)

// CommandError reports that a command in a container failed.
//
// Its message ends with the command's output, which can contain secrets.
// [MessageWithoutOutput] leaves the output out.
type CommandError struct {
	// Output is the end of what the command printed, as one printable line.
	// Empty when it printed nothing.
	Output string
	// ExitCode is the code the command exited with.
	ExitCode int
}

// Error returns the exit code and the command's output.
//
// Returns:
//   - string: The error message.
func (e *CommandError) Error() string {
	if e.Output == "" {
		return e.reason()
	}

	return e.reason() + ": " + e.Output
}

// reason returns the part of the message before the output.
//
// Returns:
//   - string: The message with the exit code.
func (e *CommandError) reason() string {
	return "command execution failed with exit code " + strconv.Itoa(e.ExitCode)
}

// MessageWithoutOutput returns an error's message without the output of the
// failed command it wraps.
//
// Parameters:
//   - err: The error to describe. It must not be nil.
//
// Returns:
//   - string: The message with the command's exit code in place of its output.
//     An error without a [CommandError] keeps its whole message.
func MessageWithoutOutput(err error) string {
	message := err.Error()

	if commandErr, ok := errors.AsType[*CommandError](err); ok {
		return strings.ReplaceAll(message, commandErr.Error(), commandErr.reason())
	}

	return message
}
