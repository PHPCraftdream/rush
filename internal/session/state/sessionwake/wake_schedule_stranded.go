package sessionwake

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"time"
)

// strandedAfter is how long a wake is overdue before RetireStranded looks at its
// checkout: one removed and made again soon may still fire it.
const strandedAfter = 24 * time.Hour

const overdueOwnersSQL = `SELECT DISTINCT w.owner_session_id, s.workspace_root
	FROM wake_schedules w JOIN sessions s ON s.id = w.owner_session_id
	WHERE w.state = 'active' AND w.next_run_at <= ? AND (w.lease_owner IS NULL OR w.lease_expires_at <= ?)
		AND COALESCE(s.workspace_root, '') != ''`

const retireStrandedWakeSchedulesSQL = `UPDATE wake_schedules
	SET state = 'cancelled', lease_owner = NULL, lease_expires_at = NULL, updated_at = ?
	WHERE owner_session_id = ? AND state = 'active' AND next_run_at <= ?
		AND (lease_owner IS NULL OR lease_expires_at <= ?)`

// RetireStranded cancels the wakes of sessions whose checkout is gone and that
// are long overdue. Only a process of the same checkout fires a wake, so these
// never would, and an active wake makes its dead session count as running. It
// returns their owners.
func (s *WakeScheduleStore) RetireStranded(ctx context.Context, now time.Time) (owners []string, err error) {
	retire := func(ctx context.Context, t *WakeScheduleStore) error {
		stranded, err := t.strandedOwners(ctx, now)
		if err != nil {
			return err
		}
		for _, owner := range stranded {
			n, err := t.retireStrandedOwner(ctx, owner, now)
			if err != nil {
				return err
			}
			if n == 0 {
				continue
			}
			slog.Info("Cancelled the wakes of a session whose checkout is gone", "session_id", owner)
			owners = append(owners, owner)
		}
		return nil
	}
	s.eachTree(ctx, retire)
	err = retire(ctx, s)
	return owners, err
}

func (s *WakeScheduleStore) retireStrandedOwner(ctx context.Context, owner string, now time.Time) (int64, error) {
	result, err := s.sqlDB.ExecContext(ctx, retireStrandedWakeSchedulesSQL, now.Unix(), owner, now.Add(-strandedAfter).Unix(), now.Unix())
	if err != nil {
		return 0, fmt.Errorf("wake schedule: retire stranded: %w", err)
	}
	n, err := result.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("wake schedule: count retired: %w", err)
	}
	return n, nil
}

func (s *WakeScheduleStore) strandedOwners(ctx context.Context, now time.Time) ([]string, error) {
	rows, err := s.sqlDB.QueryContext(ctx, overdueOwnersSQL, now.Add(-strandedAfter).Unix(), now.Unix())
	if err != nil {
		return nil, fmt.Errorf("wake schedule: list overdue: %w", err)
	}
	defer rows.Close()
	var stranded []string
	for rows.Next() {
		var owner, checkout string
		if err := rows.Scan(&owner, &checkout); err != nil {
			return nil, err
		}
		// Any other error leaves the wake: the disk may only be away.
		if _, err := os.Stat(checkout); errors.Is(err, fs.ErrNotExist) {
			stranded = append(stranded, owner)
		}
	}
	return stranded, rows.Err()
}
