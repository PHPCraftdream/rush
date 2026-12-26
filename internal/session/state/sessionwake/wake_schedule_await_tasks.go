package sessionwake

import (
	"context"
	"strings"
	"time"
)

// AwaitTasksMaxWaitPrefix is display text only.
const AwaitTasksMaxWaitPrefix = "await_tasks max_wait elapsed:"

// wakeAwaitTasksIDPrefix is the ID prefix for internal await_tasks timers.
const wakeAwaitTasksIDPrefix = "wake_await_"

// IsAwaitTasksTimer reports whether a wake schedule ID is an internal
// await_tasks timer rather than an ordinary model timer.
func IsAwaitTasksTimer(id string) bool {
	return strings.HasPrefix(id, wakeAwaitTasksIDPrefix)
}

// CancelAwaitTasksMaxWait cancels only owner's active internal once timers.
// Terminal rows are skipped and the cancellation CAS tolerates a concurrent
// fire. Ordinary once and loop schedules are never affected.
func (s *WakeScheduleStore) CancelAwaitTasksMaxWait(ctx context.Context, owner string, now time.Time) (int, error) {
	rows, err := s.ListSchedules(ctx, owner)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, row := range rows {
		if row.State != "active" || row.Kind != string(WakeKindOnce) || !IsAwaitTasksTimer(row.ID) {
			continue
		}
		changed, err := s.CancelScheduleReport(ctx, owner, row.ID, now)
		if err != nil {
			return n, err
		}
		if changed {
			n++
		}
	}
	return n, nil
}
