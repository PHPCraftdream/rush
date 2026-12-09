package db

// batch_park_tx_test.go pins the PARK-lane ledger helper (batch_park_tx.go):
// the insert-once CAS with verified no-op replay and hard conflict, the
// latest-image seed read (whose tuple is the delta's LOGICAL identity —
// logical_token and question_seq — never the projection sequence, which is
// carried as a separate row field) and the node cascade. The ordered
// phase-machine fold lives in sessionbatch (this package must stay below
// internal/session), so the emission-time truth is covered there. Every test
// drives the CALLER's transaction and a real migrated store; no helper opens
// its own writer.

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// Insert-once CAS on the caller transaction: an exact committed replay is a
// verified no-op (still exactly one row), a differing snapshot under the
// same delta identity is a hard error that rolls the whole caller
// transaction back (including its own earlier inserts), and every row
// cascades with its batch_nodes node.
func TestBatchParkInsertReplayConflictAndCascade(t *testing.T) {
	ctx, conn, owner, root := openBatchLogicTxTest(t)
	require.NoError(t, seedBatchLogicLeaf(ctx, conn, owner, root, root+".1", 1))
	q := New(conn)

	rows := []BatchParkImageRow{
		{
			NodeID: root + ".1", Token: 5, Seq: 1, Kind: "park_published",
			State: BatchParkImageState{Phase: "waiting_for_answer", QuestionToken: 5, Charged: true}, ProjectionSequence: 10,
		},
		{
			NodeID: root + ".1", Token: 5, Seq: 1, Kind: "park_acknowledged",
			State: BatchParkImageState{Phase: "waiting_for_answer", QuestionToken: 5, Quiesced: true}, ProjectionSequence: 11,
		},
	}
	require.NoError(t, q.InsertBatchParkImagesTx(ctx, owner, root, 1000, rows))

	// Exact replay of the committed deltas: verified no-op.
	require.NoError(t, q.InsertBatchParkImagesTx(ctx, owner, root, 1001, rows))
	ledger, err := q.ReadBatchParkImages(ctx, owner, root)
	require.NoError(t, err)
	require.Len(t, ledger, 2, "a verified replay must not append a second row")
	require.Equal(t, int64(10), ledger[0].ProjectionSequence)
	require.Equal(t, int64(11), ledger[1].ProjectionSequence)

	// The same identity with a DIFFERENT image is a hard conflict, and the
	// conflicting call writes nothing (its own row list aborts before any
	// surviving side effect beyond the caller transaction).
	conflict := []BatchParkImageRow{{
		NodeID: root + ".1", Token: 5, Seq: 1, Kind: "park_published",
		State: BatchParkImageState{Phase: "answered", QuestionToken: 5, Charged: true}, ProjectionSequence: 12,
	}}
	err = q.InsertBatchParkImagesTx(ctx, owner, root, 1002, conflict)
	require.Error(t, err, "a differing snapshot under one delta identity must fail closed")

	// Latest image seed: the returned tuple is the delta's LOGICAL identity
	// (its admission token and question sequence), not the projection
	// sequence — the projection sequence is a separate per-row field.
	latest, ltoken, lseq, err := q.LatestBatchParkImageTx(ctx, root, root+".1")
	require.NoError(t, err)
	require.False(t, latest.Charged)
	require.True(t, latest.Quiesced)
	require.Equal(t, int64(1), lseq, "the latest delta's logical question_seq identity")
	require.Equal(t, int64(5), ltoken, "the latest delta's own admission token")
	require.Equal(t, int64(5), latest.QuestionToken)

	// A node without park history seeds the zero image, not an error.
	empty, _, eseq, err := q.LatestBatchParkImageTx(ctx, root, root+".none")
	require.NoError(t, err)
	require.Zero(t, eseq)
	require.Zero(t, empty.QuestionToken)

	// Unknown node: FK violation refuses the row.
	require.Error(t, q.InsertBatchParkImagesTx(ctx, owner, root, 1003, []BatchParkImageRow{{
		NodeID: root + ".missing", Token: 6, Seq: 1, Kind: "park_published",
		State: BatchParkImageState{Phase: "waiting_for_answer", QuestionToken: 6, Charged: true}, ProjectionSequence: 13,
	}}))

	// Cascade: deleting the node removes its ledger rows.
	tx, err := conn.BeginTx(ctx, nil)
	require.NoError(t, err)
	_, err = tx.ExecContext(ctx, `DELETE FROM batch_nodes WHERE node_id = ?`, root+".1")
	require.NoError(t, err)
	require.NoError(t, tx.Commit())
	ledger, err = q.ReadBatchParkImages(ctx, owner, root)
	require.NoError(t, err)
	require.Empty(t, ledger, "park rows must cascade with their node")
}
