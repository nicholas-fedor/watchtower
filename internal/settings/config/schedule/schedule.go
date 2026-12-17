package schedule

import (
	"errors"
	"fmt"
	"strings"
	"unicode"

	"github.com/robfig/cron/v3"
)

// Schedule holds when periodic updates run.
type Schedule struct {
	// Spec is the cron schedule expression (may be derived from IntervalSeconds).
	Spec string
	// IntervalSeconds is the poll interval in seconds when not using a cron expression.
	IntervalSeconds int
	// UpdateOnStart runs an update check immediately on startup.
	UpdateOnStart bool
	// UpdateOnContainerStart updates each monitored container when it first
	// starts, without waiting for the next scheduled run.
	UpdateOnContainerStart bool
	// ContainerSchedules lets a container's schedule label replace Spec for
	// that container.
	ContainerSchedules bool
}

// parser reads the cron expressions of the schedule configuration option and
// of schedule labels. The seconds field is optional. A descriptor such as
// @daily works too.
var parser = cron.NewParser(
	cron.SecondOptional | cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow | cron.Descriptor,
)

// errTimeZoneOnly is returned for an expression that is a time zone alone.
var errTimeZoneOnly = errors.New("time zone without a schedule after it")

// Normalize returns a cron expression without the spaces and quotes around it.
//
// Docker Compose passes the quotes of a quoted environment value or label
// through, so they are not part of the expression.
//
// Parameters:
//   - spec: The expression as the user wrote it.
//
// Returns:
//   - string: The expression. Empty when spec holds none.
func Normalize(spec string) string {
	return strings.TrimFunc(spec, func(r rune) bool {
		return unicode.IsSpace(r) || r == '"' || r == '\''
	})
}

// Parse reads a cron expression after normalizing it with [Normalize].
//
// Parameters:
//   - spec: The expression as the user wrote it.
//
// Returns:
//   - cron.Schedule: The times the expression describes.
//   - error: Non-nil if spec is empty or not a valid expression.
func Parse(spec string) (cron.Schedule, error) {
	spec = Normalize(spec)

	// The cron parser panics on a time zone prefix without a space after it.
	if (strings.HasPrefix(spec, "TZ=") || strings.HasPrefix(spec, "CRON_TZ=")) && !strings.Contains(spec, " ") {
		return nil, fmt.Errorf("invalid schedule %q: %w", spec, errTimeZoneOnly)
	}

	schedule, err := parser.Parse(spec)
	if err != nil {
		return nil, fmt.Errorf("invalid schedule %q: %w", spec, err)
	}

	return schedule, nil
}
