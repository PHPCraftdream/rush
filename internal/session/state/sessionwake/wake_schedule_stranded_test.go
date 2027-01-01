package sessionwake_test

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	sessionwake "github.com/PHPCraftdream/rush/internal/session/state/sessionwake"
	"github.com/PHPCraftdream/rush/internal/store/db"
	"github.com/stretchr/testify/require"
)

// Only a long overdue, unleased wake of a removed checkout goes. Each kept case
// fails if RetireStranded loses its condition; "gone" fails if it cancels nothing.
func TestRetireStrandedCancelsOnlyWakesNobodyCanFire(t *testing.T) {
	ctx := t.Context()
	dataDir, here := t.TempDir(), t.TempDir()
	conn, err := db.Connect(ctx, dataDir)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Release(dataDir) })
	gone := filepath.Join(here, "removed")
	now := time.Now()
	old, recent := now.Add(-48*time.Hour).Unix(), now.Add(-time.Hour).Unix()
	for _, c := range []struct {
		id, checkout string
		due          int64
		leasedUntil  any
	}{
		{"gone", gone, old, nil},
		{"gone-lease-expired", gone, old, old},
		{"gone-recent", gone, recent, nil},
		{"gone-leased", gone, old, now.Add(time.Hour).Unix()},
		{"here", here, old, nil},
		{"unknown", "", old, nil},
	} {
		require.NoError(t, seedSession(ctx, db.New(conn), c.id))
		_, err := conn.ExecContext(ctx, `UPDATE sessions SET workspace_root = ? WHERE id = ?`, c.checkout, c.id)
		require.NoError(t, err)
		_, err = conn.ExecContext(ctx, `INSERT INTO wake_schedules(id, owner_session_id, kind, message, next_run_at, state, lease_owner, lease_expires_at, created_at, updated_at)
			VALUES(?, ?, 'once', 'tea', ?, 'active', ?, ?, 1, 1)`, "wake-"+c.id, c.id, c.due, c.leasedUntil, c.leasedUntil)
		require.NoError(t, err)
	}

	owners, err := sessionwake.NewWakeScheduleStore(conn).RetireStranded(ctx, now)
	require.NoError(t, err)
	require.ElementsMatch(t, []string{"gone", "gone-lease-expired"}, owners)
	rows, err := conn.QueryContext(ctx, `SELECT owner_session_id FROM wake_schedules WHERE state = 'active'`)
	require.NoError(t, err)
	defer rows.Close()
	var active []string
	for rows.Next() {
		var id string
		require.NoError(t, rows.Scan(&id))
		active = append(active, id)
	}
	require.NoError(t, rows.Err())
	require.ElementsMatch(t, []string{"gone-recent", "gone-leased", "here", "unknown"}, active)
}

// Mutation: replace t.retireStrandedOwner with t.cancelAll.
func TestRetireStrandedPreservesOtherSchedulesOfOwner(t *testing.T) {
	ctx := t.Context()
	dataDir, here := t.TempDir(), t.TempDir()
	conn, err := db.Connect(ctx, dataDir)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Release(dataDir) })
	checkout := filepath.Join(here, "removed")
	now := time.Now()
	future := now.Add(24 * time.Hour)
	require.NoError(t, seedSession(ctx, db.New(conn), "stranded-owner"))
	_, err = conn.ExecContext(ctx, `UPDATE sessions SET workspace_root = ? WHERE id = ?`, checkout, "stranded-owner")
	require.NoError(t, err)
	for _, row := range []struct {
		id          string
		due         int64
		leaseOwner  any
		leaseExpiry any
	}{
		{"overdue", now.Add(-48 * time.Hour).Unix(), nil, nil},
		{"future", future.Unix(), nil, nil},
		{"recent", now.Add(-time.Hour).Unix(), nil, nil},
		{"leased", now.Add(-48 * time.Hour).Unix(), "worker", now.Add(time.Hour).Unix()},
	} {
		_, err := conn.ExecContext(ctx, `INSERT INTO wake_schedules(id, owner_session_id, kind, message, next_run_at, state, lease_owner, lease_expires_at, created_at, updated_at)
			VALUES(?, 'stranded-owner', 'once', 'tea', ?, 'active', ?, ?, ?, ?)`, "wake-"+row.id, row.due, row.leaseOwner, row.leaseExpiry, now.Unix(), now.Unix())
		require.NoError(t, err)
	}

	store := sessionwake.NewWakeScheduleStoreWithWorkspace(conn, checkout, checkout, false)
	owners, err := store.RetireStranded(ctx, now)
	require.NoError(t, err)
	require.Equal(t, []string{"stranded-owner"}, owners)
	q := db.New(conn)
	for id, want := range map[string]string{"overdue": "cancelled", "future": "active", "recent": "active", "leased": "active"} {
		row, err := q.GetWakeSchedule(ctx, "wake-"+id)
		require.NoError(t, err)
		require.Equal(t, want, row.State, id)
	}

	require.NoError(t, os.Mkdir(checkout, 0o700))
	claimed, err := store.ClaimDue(ctx, "worker", time.Unix(future.Unix(), 0), 10, sessionwake.WakeLeaseTTL)
	require.NoError(t, err)
	ids := make([]string, 0, len(claimed))
	for _, row := range claimed {
		ids = append(ids, row.ID)
	}
	require.Contains(t, ids, "wake-future")
}
