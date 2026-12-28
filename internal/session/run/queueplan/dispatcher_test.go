package queueplan

// Branch 4 CI regression for the promotion scan
// (docs/plans/2026-12-26-web-server-queue-plan.md). Each test names the
// one-line mutation that breaks it.

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestDispatcherPromotesPastTerminalBacklog: a session whose history is a
// long run of canceled rows must still promote its pending item -- the
// promotion scan pages past terminal rows instead of stopping at the first
// page (plan 2.2 ready prefix, plan 4.3/8 eligible rows only).
//
// MUTATION: reverting the promotion scan to the single first-page read
// (no paging loop) strands the pending item behind the canceled backlog and
// this test fails with promoted=false and no pump row.
func TestDispatcherPromotesPastTerminalBacklog(t *testing.T) {
	conn := openQueueWriter(t, filepath.Join(t.TempDir(), "dispatch-backlog.db"))
	sessionID := "dispatch-backlog"
	seedQueueSession(t, conn, sessionID)

	store := NewStore(DefaultQuota())
	// 257 admissions with the first 256 removed: pending stays within the
	// 64-item cap and the scan must cross 256 canceled rows (two pages).
	const backlog = 256
	for i := 0; i < backlog+1; i++ {
		res, err := store.Admit(t.Context(), conn, Admit{
			SessionID:  sessionID,
			ClientOpID: fmt.Sprintf("op-%03d", i),
			Content:    fmt.Sprintf("message %d", i),
		})
		require.NoError(t, err)
		if i < backlog {
			_, err := store.Remove(t.Context(), conn, Remove{
				SessionID: sessionID, ClientOpID: fmt.Sprintf("rm-%03d", i),
				ItemID: res.Item.ID, ExpectRevision: res.Item.Revision,
			})
			require.NoError(t, err)
		}
	}

	SetWireEnabled(true)
	t.Cleanup(func() { SetWireEnabled(false) })
	d := NewDispatcher(store,
		func(ctx context.Context, sessionID string) (*sql.DB, func(), error) {
			return conn, func() {}, nil
		},
		nil, nil)
	promotion, promoted, err := d.Promote(t.Context(), sessionID)
	require.NoError(t, err)
	require.True(t, promoted, "the pending item behind the canceled backlog must promote")
	require.Len(t, promotion.ItemIDs, 1)
	require.True(t, strings.HasPrefix(promotion.ExecutionID, "wqe_"))

	// The pump row exists under the execution id as its idempotency key.
	var n int
	require.NoError(t, conn.QueryRowContext(t.Context(),
		`SELECT COUNT(*) FROM session_run_queue WHERE id = ? AND session_id = ?`,
		promotion.ExecutionID, sessionID).Scan(&n))
	require.Equal(t, 1, n)
}

// TestDispatcherStopsAtFrozenHead: pending work behind a frozen head stays
// pending -- the head's execution is the only one (plan 2.2 ready prefix).
//
// MUTATION: dropping `break page` in Promote appends the later row to the
// prefix and a second execution is promoted.
func TestDispatcherStopsAtFrozenHead(t *testing.T) {
	conn := openQueueWriter(t, filepath.Join(t.TempDir(), "dispatch-frozen.db"))
	sessionID := "dispatch-frozen"
	seedQueueSession(t, conn, sessionID)

	store := NewStore(DefaultQuota())
	admit := func(op string) {
		_, err := store.Admit(t.Context(), conn, Admit{SessionID: sessionID, ClientOpID: op, Content: op})
		require.NoError(t, err)
	}
	SetWireEnabled(true)
	t.Cleanup(func() { SetWireEnabled(false) })
	d := NewDispatcher(store,
		func(ctx context.Context, sessionID string) (*sql.DB, func(), error) {
			return conn, func() {}, nil
		},
		nil, nil)

	admit("head")
	head, promoted, err := d.Promote(t.Context(), sessionID)
	require.NoError(t, err)
	require.True(t, promoted, "positive control: the head promotes")
	// MUTATION: dropping MarkWebExecution in Promote disarms the no-repeat gate.
	require.True(t, IsWebExecution(head.ExecutionID))

	admit("tail")
	_, promoted, err = d.Promote(t.Context(), sessionID)
	require.NoError(t, err)
	require.False(t, promoted, "nothing may promote past the frozen head")
}

// MUTATION: returning the bare clock reading from nextFence repeats the fence.
func TestDispatcherFenceAdvancesOnACoarseClock(t *testing.T) {
	d := &Dispatcher{clock: func() time.Time { return time.Unix(0, 7) }}
	first := d.nextFence()
	require.Greater(t, d.nextFence(), first)
}
