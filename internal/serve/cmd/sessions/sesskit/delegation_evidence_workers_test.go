package sesskit

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestReadDelegationEvidence_WorkerStateMergesLive pins the merge rule for two
// task links that resolve to the same full child session ID: a live state wins
// over a settled one in BOTH input orders. Intended revert: restoring the
// previous condition (terminal overwrites nonterminal) makes the
// terminal-then-live subtest keep "completed" and the live-then-terminal
// subtest overwrite "running" with "completed".
func TestReadDelegationEvidence_WorkerStateMergesLive(t *testing.T) {
	for _, tc := range []struct {
		name        string
		firstState  string
		firstNode   string
		secondState string
		secondNode  string
		wantState   string
		wantNodeID  string
	}{
		{"terminal then live", "completed", "node-settled", "running", "node-live", "running", "node-live"},
		{"live then terminal", "running", "node-live", "completed", "node-settled", "running", "node-live"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conn := evidenceDB(t)
			insertRootRow(t, conn, "parent", "root-a", "call-a", "running")
			// Both links are direct children of the root, so the live link
			// and the settled link have the same depth.
			insertNode(t, conn, "parent", "root-a", tc.firstNode, "root-a",
				"task", tc.firstState, "shared-worker", 1)
			insertNode(t, conn, "parent", "root-a", tc.secondNode, "root-a",
				"task", tc.secondState, "shared-worker", 2)

			walk := evidenceWalkWithLimits(t, conn, EvidenceRollupRowCap, EvidencePartByteCap)
			ev := walk.walkOwner(context.Background(), "parent", 0)

			require.Len(t, ev.Roots, 1)
			require.Len(t, ev.Roots[0].Workers, 1, "one child session is one worker")
			worker := ev.Roots[0].Workers[0]
			require.Equal(t, tc.wantState, worker.NodeState, "a live link must win over a settled link")
			require.Equal(t, tc.wantNodeID, worker.NodeID, "the live link's node identity is kept")
			require.Equal(t, 1, worker.Depth)
			require.True(t, worker.Complete)
			require.Equal(t, EvidenceWorkerCap-1, walk.budget.workers)
		})
	}
}

// TestReadDelegationEvidence_WorkerDedupAcrossRoots links one full child
// session ID from two held roots. The distinct worker must be registered once
// globally: one worker-budget unit, one message read, and one existence read;
// the repeat link is charged a rollup lookup. Intended revert: restoring the
// per-root worker index registers two workers and reads the two message rows
// twice, so the worker/message/rollup counters and the total worker count all
// change.
func TestReadDelegationEvidence_WorkerDedupAcrossRoots(t *testing.T) {
	conn := evidenceDB(t)
	insertRootRow(t, conn, "parent", "root-a", "call-a", "running")
	insertRootRow(t, conn, "parent", "root-b", "call-b", "running")
	insertNode(t, conn, "parent", "root-a", "node-a", "root-a", "task", "running", "shared-worker", 1)
	insertNode(t, conn, "parent", "root-b", "node-b", "root-b", "task", "completed", "shared-worker", 1)
	insertMessage(t, conn, "msg-1", "shared-worker", "tool", 10, 10, "[]")
	insertMessage(t, conn, "msg-2", "shared-worker", "tool", 20, 20, "[]")

	walk := evidenceWalkWithLimits(t, conn, EvidenceRollupRowCap, EvidencePartByteCap)
	walk.budget.workers = 2
	walk.budget.messages = 10
	ev := walk.walkOwner(context.Background(), "parent", 0)

	require.Len(t, ev.Roots, 2)
	totalWorkers := 0
	for _, root := range ev.Roots {
		totalWorkers += len(root.Workers)
	}
	require.Equal(t, 1, totalWorkers, "a child linked from two roots is still one worker session")
	worker := ev.Roots[0].Workers[0]
	require.Equal(t, "running", worker.NodeState, "the live link wins across roots too")
	require.Len(t, worker.Messages, 2)

	require.Equal(t, 1, walk.budget.workers,
		"the duplicate link must not spend a second worker-budget unit")
	require.Equal(t, 8, walk.budget.messages,
		"the two message rows are charged once, not once per root")
	require.Equal(t, 4491, walk.budget.rollup,
		"batch/hierarchy/existence rows, one repeat lookup and one message page are charged exactly once")
	require.NotContains(t, ev.Roots[0].Unknown, EvidenceUnknownWorkers)
	require.NotContains(t, ev.Roots[0].Unknown, EvidenceUnknownDuplicateSession)
	require.Len(t, ev.Nested, 1, "the shared worker session is followed once")
	require.Equal(t, "shared-worker", ev.Nested[0].Owner)
}

// TestReadDelegationEvidence_DanglingWorkerChild covers a task link whose
// child session row is absent. The worker must carry a named unknown, not a
// complete empty message list, so it stays distinguishable from an existing
// session with zero messages. The sessions primary-key read is bounded by
// LIMIT 1 and charges one rollup row per distinct child. Intended revert:
// removing the existence read makes the dangling worker Complete with no
// unknown, exactly like the empty session, and drops two rollup rows.
func TestReadDelegationEvidence_DanglingWorkerChild(t *testing.T) {
	conn := evidenceDB(t)
	insertRootRow(t, conn, "parent", "root-a", "call-a", "running")
	insertNodeDangling(t, conn, "parent", "root-a", "node-ghost", "root-a",
		"task", "running", "ghost-worker", 1)
	insertNode(t, conn, "parent", "root-a", "node-empty", "root-a",
		"task", "completed", "empty-worker", 2)

	walk := evidenceWalkWithLimits(t, conn, EvidenceRollupRowCap, EvidencePartByteCap)
	ev := walk.walkOwner(context.Background(), "parent", 0)

	require.Len(t, ev.Roots, 1)
	require.Len(t, ev.Roots[0].Workers, 2)
	ghost := workerBySession(t, ev.Roots[0].Workers, "ghost-worker")
	empty := workerBySession(t, ev.Roots[0].Workers, "empty-worker")

	require.Contains(t, ghost.Unknown, EvidenceUnknownDanglingSession)
	require.False(t, ghost.Complete)
	require.Empty(t, ghost.Messages, "absence must not be reported as an exact empty transcript")

	require.True(t, empty.Complete, "an existing session with zero messages is complete")
	require.Empty(t, empty.Unknown)
	require.Empty(t, empty.Messages)

	require.False(t, ev.Complete)
	require.Contains(t, ev.Roots[0].Unknown, EvidenceUnknownDanglingSession)
	require.Len(t, ev.Nested, 1, "a dangling child has no owner to follow")
	require.Equal(t, "empty-worker", ev.Nested[0].Owner)
	require.Equal(t, 4494, walk.budget.rollup,
		"one existence row for each distinct child plus the other bounded reads are charged")
	require.Equal(t, EvidenceWorkerCap-2, walk.budget.workers)
}

// TestReadDelegationEvidence_CarriesRowIDForOrdering pins that both the page
// and the separate newest-assistant query project SQLite rowid into evidence.
func TestReadDelegationEvidence_CarriesRowIDForOrdering(t *testing.T) {
	conn := evidenceDB(t)
	ids := []string{"call-uuid-z", "result-uuid-a", "assistant-latest"}
	roles := []string{"assistant", "tool", "assistant"}
	times := []int64{10, 10, 20}
	for i, id := range ids {
		insertMessage(t, conn, id, "worker-a", roles[i], times[i], times[i], "[]")
	}
	wantRowID := map[string]int64{}
	for _, id := range ids {
		var rowID int64
		require.NoError(t, conn.QueryRowContext(t.Context(), `SELECT rowid FROM messages WHERE id = ?`, id).Scan(&rowID))
		wantRowID[id] = rowID
	}
	walk := evidenceWalkWithLimits(t, conn, EvidenceRollupRowCap, EvidencePartByteCap)
	worker := &EvidenceWorker{SessionID: "worker-a"}
	walk.readWorkerMessages(t.Context(), worker)
	require.Len(t, worker.Messages, 3)
	byID := map[string]EvidenceMessage{}
	for _, msg := range worker.Messages {
		byID[msg.ID] = msg
		require.Equal(t, wantRowID[msg.ID], msg.RowID, "message %s must carry its rowid", msg.ID)
	}
	require.Greater(t, byID["result-uuid-a"].RowID, byID["call-uuid-z"].RowID,
		"rowid, not UUID order, gives the same-second call/result order")
	latest, err := walk.readLatestAssistant(t.Context(), "worker-a")
	require.NoError(t, err)
	require.Equal(t, "assistant-latest", latest.id)
	require.Equal(t, wantRowID["assistant-latest"], latest.sortRowID,
		"the separate newest-assistant query must carry rowid")
}
