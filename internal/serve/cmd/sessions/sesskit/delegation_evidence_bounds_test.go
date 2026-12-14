package sesskit

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestReadDelegationEvidence_RollupSentinelBound drives real LIMIT queries at
// the rollup boundary. A query asks LIMIT take()+1 / allowed+1, so the extra
// sentinel must be reserved inside the remaining rollup rather than fetched
// on top of it. Intended revert: restoring take = min(remaining, rollup) or
// the worker-message allowed = min(..., rollup) lets the fixtures return two
// data rows and leaves the sentinel uncharged once the rollup hits zero; the
// one-row and zero-rollup assertions then fail.
func TestReadDelegationEvidence_RollupSentinelBound(t *testing.T) {
	t.Run("batch LIMIT reserves the sentinel", func(t *testing.T) {
		conn := evidenceDB(t)
		for i := 0; i < 5; i++ {
			insertRootRow(t, conn, "parent", fmt.Sprintf("root-%d", i), fmt.Sprintf("call-%d", i), "running")
		}
		walk := evidenceWalkWithBudget(t, conn, 2)

		ev := walk.walkOwner(context.Background(), "parent", 0)
		require.Len(t, ev.Roots, 1, "rollup 2 must return one data row and reserve the other for the LIMIT sentinel")
		require.Zero(t, walk.budget.rollup, "the data row and the overflow sentinel are both charged")
		require.Contains(t, ev.Unknown, EvidenceUnknownBatchRows)
		require.Contains(t, ev.Unknown, EvidenceUnknownRollupRows)
		require.False(t, ev.Complete)
	})

	t.Run("worker message LIMIT reserves the sentinel", func(t *testing.T) {
		conn := evidenceDB(t)
		insertRootRow(t, conn, "parent", "root-a", "call-a", "running")
		insertNode(t, conn, "parent", "root-a", "node-a", "root-a", "task", "running", "worker-a", 1)
		for i := 1; i <= 5; i++ {
			insertMessage(t, conn, fmt.Sprintf("msg-%d", i), "worker-a", "tool", int64(i), int64(i), "[]")
		}
		walk := evidenceWalkWithBudget(t, conn, 3)

		worker := &EvidenceWorker{SessionID: "worker-a"}
		walk.readWorkerMessages(context.Background(), worker)
		require.Len(t, worker.Messages, 1,
			"one row for the latest-assistant lookup leaves rollup 2: one data row plus the LIMIT sentinel")
		require.Zero(t, walk.budget.rollup)
		require.Contains(t, worker.Unknown, EvidenceUnknownMessageRows)
		require.Contains(t, worker.Unknown, EvidenceUnknownRollupRows)
	})

	t.Run("one rollup row cannot probe a sentinel", func(t *testing.T) {
		budget := newEvidenceBudget()
		budget.rollup = 1
		remaining := 4
		require.Zero(t, budget.take(&remaining),
			"a single remaining rollup row cannot cover both a data row and its overflow sentinel")
	})
}

// TestReadDelegationEvidence_PartialReadChargesRows injects an iteration
// error after three rows of the freshness page (two data rows plus the
// sentinel). Intended revert: moving settleShared after the err check leaves
// the rollup at 99 and the shared message budget at 2 instead of charging
// 96/0. The fault driver is scoped to EvidenceMessagePageQuery via
// "parts_cum", so the latest-assistant lookup still runs normally.
func TestReadDelegationEvidence_PartialReadChargesRows(t *testing.T) {
	conn, _ := newFaultDB(t, "parts_cum", 3)
	for i := 1; i <= 5; i++ {
		insertMessage(t, conn, fmt.Sprintf("msg-%d", i), "worker-a", "tool", int64(i), int64(i), "[]")
	}
	walk := evidenceWalkWithLimits(t, conn, 100, EvidencePartByteCap)
	walk.budget.messages = 2
	worker := &EvidenceWorker{SessionID: "worker-a"}

	walk.readWorkerMessages(context.Background(), worker)

	require.Contains(t, worker.Unknown, EvidenceUnknownMessageRows)
	require.Contains(t, worker.Unknown, EvidenceUnknownRead)
	require.Empty(t, worker.Messages)
	require.Equal(t, 0, walk.budget.messages,
		"both data rows must be charged despite the iteration error")
	require.Equal(t, 96, walk.budget.rollup,
		"latest lookup plus two data rows and their overflow sentinel must all be charged")
}

// TestEvidenceRollupBudget pins the hard shared 4500-row rollup: every repeat
// lookup and overflow sentinel is charged. Removing the decrement in
// chargeLookup/settle (or raising EvidenceRollupRowCap) fails the arithmetic;
// setting the cap lower than 4500 fails the equality.
func TestEvidenceRollupBudget(t *testing.T) {
	require.Equal(t, 4500, EvidenceRollupRowCap)
	budget := newEvidenceBudget()
	require.Equal(t, EvidenceRollupRowCap, budget.rollup)
	for i := 0; i < EvidenceRollupRowCap; i++ {
		require.True(t, budget.chargeLookup(), "lookup %d must fit the hard rollup", i)
	}
	require.False(t, budget.chargeLookup(), "the 4501st row must be refused")
	require.Zero(t, budget.rollup)

	budget = newEvidenceBudget()
	remaining := 2
	require.Equal(t, 2, budget.take(&remaining))
	budget.settle(&remaining, 2, true)
	require.Equal(t, EvidenceRollupRowCap-3, budget.rollup,
		"two returned rows plus the overflow sentinel are all charged")
	require.Zero(t, remaining)
}
