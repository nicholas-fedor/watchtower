package schedule

import (
	"context"
	"fmt"

	"github.com/nicholas-fedor/watchtower/internal/container"
	"github.com/nicholas-fedor/watchtower/internal/container/filters"
	"github.com/nicholas-fedor/watchtower/internal/container/labels"
)

// ContainerSchedules reads the schedule labels of the monitored containers
// for the scheduler and notes when the daemon's containers change.
//
// It subscribes to the watcher of the daemon's containers. The scheduler
// that receives it in [ScheduleDeps] reads the labels again after each change.
type ContainerSchedules struct {
	// client lists the containers.
	client Client
	// changes makes the scheduler read the labels again once a burst of
	// changes has ended.
	changes debouncer
}

// NewContainerSchedules returns a reader of the monitored containers'
// schedule labels.
//
// Parameters:
//   - client: Docker client that lists the containers.
//
// Returns:
//   - *ContainerSchedules: The reader.
func NewContainerSchedules(client Client) *ContainerSchedules {
	return &ContainerSchedules{client: client, changes: newDebouncer()}
}

// ContainerChanged notes a change the daemon reported. It never blocks.
//
// Parameters:
//   - container.Change: The change. Each kind of change the watcher reports
//     can add a schedule label to the monitored containers.
func (s *ContainerSchedules) ContainerChanged(container.Change) {
	s.changes.trigger()
}

// Resync makes the scheduler read the labels again, since containers may have
// changed unnoticed. It never blocks.
func (s *ContainerSchedules) Resync() {
	s.changes.trigger()
}

// inUse returns the schedule labels of the monitored containers.
//
// Parameters:
//   - ctx: Context of the read.
//   - filter: Selects the monitored containers.
//
// Returns:
//   - map[string]struct{}: The valid cron expressions the labels hold.
//   - error: Non-nil if the listing failed.
func (s *ContainerSchedules) inUse(ctx context.Context, filter filters.Filter) (map[string]struct{}, error) {
	containers, err := s.client.ListContainersWithLabel(ctx, labels.Schedule, filter)
	if err != nil {
		return nil, fmt.Errorf("list the containers with a schedule label: %w", err)
	}

	schedules := make(map[string]struct{})

	for _, c := range containers {
		if schedule := c.Schedule(); schedule != "" {
			schedules[schedule] = struct{}{}
		}
	}

	return schedules, nil
}
