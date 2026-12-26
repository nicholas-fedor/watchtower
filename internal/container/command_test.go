package container

import (
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestMessageWithoutOutput verifies that an error's message loses the output of
// the failed command it wraps and nothing else. The text that wrapping and
// joined errors add stays, as does an exit code that equals the output.
func TestMessageWithoutOutput(t *testing.T) {
	t.Parallel()

	failed := &CommandError{Output: "token=s3cret", ExitCode: 1}

	tests := []struct {
		name string
		err  error
		want string
	}{
		{name: "command error", err: failed, want: "command execution failed with exit code 1"},
		{
			name: "wrapped command error",
			err:  fmt.Errorf("pre-update command failed: %w", failed),
			want: "pre-update command failed: command execution failed with exit code 1",
		},
		{
			name: "command error joined with another error",
			err:  errors.Join(fmt.Errorf("pre-update command failed: %w", failed), errors.New("start failed")),
			want: "pre-update command failed: command execution failed with exit code 1\nstart failed",
		},
		{
			name: "output equal to the exit code",
			err:  &CommandError{Output: "1", ExitCode: 1},
			want: "command execution failed with exit code 1",
		},
		{
			name: "command without output",
			err:  &CommandError{Output: "", ExitCode: 2},
			want: "command execution failed with exit code 2",
		},
		{name: "other error", err: errors.New("stop failed"), want: "stop failed"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			assert.Equal(t, tt.want, MessageWithoutOutput(tt.err))
		})
	}
}
