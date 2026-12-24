package queue

import (
	"context"
	"testing"

	"github.com/PHPCraftdream/rush/internal/session/proc/sessionlock"
	"github.com/stretchr/testify/require"
)

// A dead runner's `rush run` may still work: its row must not be run again
// until the session lock is free.
func TestQueueReclaimSkipsTaskWhoseRunIsStillAlive(t *testing.T) {
	q := NewService(setupTestDB(t))
	ctx := context.Background()
	dataDir := t.TempDir()
	alive, err := q.Add(ctx, "alive-session", "a", "", 0, 0, 0)
	require.NoError(t, err)
	dead, err := q.Add(ctx, "", "b", "", 0, 0, 0)
	require.NoError(t, err)
	_, err = q.ClaimPending(ctx, 2)
	require.NoError(t, err)

	lock, err := sessionlock.TryAcquireSessionLock(dataDir, "alive-session")
	require.NoError(t, err)
	t.Cleanup(func() { _ = lock.Release() })

	reclaimed, kept, err := q.ReclaimAbandoned(ctx, dataDir)
	require.NoError(t, err)
	require.EqualValues(t, 1, reclaimed)
	require.Equal(t, []string{alive}, kept)
	got, err := q.Get(ctx, alive)
	require.NoError(t, err)
	require.Equal(t, StatusRunning, got.Status)
	got, err = q.Get(ctx, dead)
	require.NoError(t, err)
	require.Equal(t, StatusPending, got.Status)

	require.NoError(t, lock.Release())
	reclaimed, kept, err = q.ReclaimAbandoned(ctx, dataDir)
	require.NoError(t, err)
	require.EqualValues(t, 1, reclaimed)
	require.Empty(t, kept)
}
