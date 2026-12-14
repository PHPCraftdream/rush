package sessionbatch

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"testing"

	"github.com/PHPCraftdream/rush/internal/session/batch/resume"
	sessionhosts "github.com/PHPCraftdream/rush/internal/session/state/sessionhosts"
	"github.com/PHPCraftdream/rush/internal/store/db"
	"github.com/PHPCraftdream/rush/internal/store/db/dbtest"
	"github.com/PHPCraftdream/rush/internal/store/db/storepath"
	"github.com/stretchr/testify/require"
)

func TestR9ControlTerminalRaces(t *testing.T) {
	for _, mode := range []string{"node", "root"} {
		t.Run(mode, func(t *testing.T) {
			a, b, _, _, ctx := r9Stores(t)
			snap := batchStoreTestReserve(t, a, ctx)
			target := BatchControlTarget{"owner", "host", snap.Root.RootID, snap.Nodes[1].NodeID}
			r, err := b.BatchRequestStop(ctx, target, func(string) (sessionhosts.HostLockStatus, error) { return sessionhosts.HostStatusAlive, nil })
			require.NoError(t, err)
			id := target.Node
			code := "terminal"
			rejection := ErrBatchControlTerminal
			if mode == "root" {
				id = target.Root
				code = "stale"
				rejection = ErrBatchControlStale
			}
			require.NoError(t, a.Project(ctx, BatchProjection{Host: "host", Sequence: 9, Roots: []BatchRootProjection{{Owner: "owner", Root: target.Root, Updates: []db.ProjectBatchNodeParams{batchStoreTestUpdate(id, "completed")}}}}))
			before, err := a.Read(ctx, "owner", target.Root)
			require.NoError(t, err)
			_, err = b.BatchRequestStop(ctx, target, func(string) (sessionhosts.HostLockStatus, error) { return sessionhosts.HostStatusAlive, nil })
			require.ErrorIs(t, err, rejection)
			pump := NewBatchControlPump(a, "host", func(context.Context, db.BatchControlRequest) (BatchControlAccepted, error) {
				t.Fatal("terminal callback")
				return BatchControlAccepted{}, nil
			})
			count, err := pump.Pump(ctx, "owner", target.Root)
			require.NoError(t, err)
			require.Equal(t, 1, count)
			answer, err := b.BatchReadControl(ctx, target, r.RequestID)
			require.NoError(t, err)
			require.Equal(t, code, answer.AnswerCode)
			require.EqualValues(t, 9, answer.AnswerSequence.Int64)
			count, err = pump.Pump(ctx, "owner", target.Root)
			require.NoError(t, err)
			require.Zero(t, count)
			after, err := a.Read(ctx, "owner", target.Root)
			require.NoError(t, err)
			require.Equal(t, before, after)
		})
	}
}

func TestR9UnknownNilNoWrites(t *testing.T) {
	a, b, _, _, ctx := r9Stores(t)
	snap := batchStoreTestReserve(t, a, ctx)
	target := BatchControlTarget{"owner", "host", snap.Root.RootID, snap.Nodes[1].NodeID}
	unknown := func(string) (sessionhosts.HostLockStatus, error) { return sessionhosts.HostStatusUnknown, nil }
	out, err := a.BatchRecoverDeadHost(ctx, "host", unknown)
	require.NoError(t, err)
	require.Equal(t, BatchRecoveryOutcome{}, out)
	_, err = b.BatchRequestStop(ctx, target, unknown)
	require.ErrorIs(t, err, ErrBatchControlUnknownHost)
	got, err := a.Read(ctx, "owner", target.Root)
	require.NoError(t, err)
	require.Equal(t, snap, got)
	pending, err := a.PendingControls(ctx, "owner", "host", target.Root)
	require.NoError(t, err)
	require.Empty(t, pending)
}

func TestR9DeadTerminalPendingControls(t *testing.T) {
	for _, terminal := range []bool{false, true} {
		t.Run(map[bool]string{false: "live", true: "terminal"}[terminal], func(t *testing.T) {
			a, b, conn, dir, ctx := r9Stores(t)
			snap := batchStoreTestReserve(t, a, ctx)
			r9Announce(t, conn, ctx, snap.Root.RootID)
			target := BatchControlTarget{"owner", "host", snap.Root.RootID, snap.Nodes[1].NodeID}
			r, err := b.BatchRequestStop(ctx, target, func(string) (sessionhosts.HostLockStatus, error) { return sessionhosts.HostStatusAlive, nil })
			require.NoError(t, err)
			if terminal {
				_, err = conn.ExecContext(ctx, "UPDATE batch_nodes SET state='completed',updated_at=1")
				require.NoError(t, err)
			}
			before, err := a.Read(ctx, "owner", target.Root)
			require.NoError(t, err)
			count, err := a.BatchCountExpired(ctx, 100)
			require.NoError(t, err)
			require.Zero(t, count)
			purged, err := a.BatchPurgeExpired(ctx, 100)
			require.NoError(t, err)
			require.Zero(t, purged)
			out, err := a.BatchSweepDeadHosts(ctx, "", BatchSharedHostProbe(dir))
			require.NoError(t, err)
			require.EqualValues(t, 1, out["host"].Controls)
			answer, err := b.BatchReadControl(ctx, target, r.RequestID)
			require.NoError(t, err)
			require.Equal(t, "answered", answer.Status)
			require.Positive(t, answer.AnswerSequence.Int64)
			if terminal {
				require.Equal(t, "stale", answer.AnswerCode)
				after, e := a.Read(ctx, "owner", target.Root)
				require.NoError(t, e)
				require.Equal(t, before, after)
			} else {
				require.Equal(t, "host_lost", answer.AnswerCode)
			}
			again, err := a.BatchSweepDeadHosts(ctx, "", BatchSharedHostProbe(dir))
			require.NoError(t, err)
			require.Empty(t, again)
		})
	}
}

// ---- RE store half (task #411 part A): BatchAcceptChildAnswerExact ----

func acceptExactInput(ref resume.QuestionRef, text string) BatchAcceptAnswerInput {
	return BatchAcceptAnswerInput{
		Ref: ref, ChildSessionID: "child-q", ActorSessionID: "answerer", ActorKind: "human",
		Text: text, RouteRevision: 1, Depth: 1, AcceptedAt: 200,
	}
}

func seedParkImage(t *testing.T, conn *sql.DB, ctx context.Context, root, node string, token, seq int64) {
	t.Helper()
	require.NoError(t, db.New(conn).InsertBatchParkImagesTx(ctx, "owner", root, 1, []db.BatchParkImageRow{{
		NodeID: node, Token: token, Seq: seq, Kind: "park_published",
		State:              db.BatchParkImageState{Phase: resume.PhaseWaiting, QuestionToken: token, Charged: true},
		ProjectionSequence: 1,
	}}))
}

func noticeState(t *testing.T, conn *sql.DB, ctx context.Context, prefix string) (string, int64) {
	t.Helper()
	var delivery string
	var wake int64
	require.NoError(t, conn.QueryRowContext(ctx,
		`SELECT delivery, wake FROM session_notices WHERE kind='child_question' AND substr(text, 1, ?) = ?`,
		len(prefix), prefix).Scan(&delivery, &wake))
	return delivery, wake
}

func requireNoExactAnswer(t *testing.T, conn *sql.DB, ctx context.Context, ref resume.QuestionRef) {
	t.Helper()
	var answers, events int
	require.NoError(t, conn.QueryRowContext(ctx,
		"SELECT count(*) FROM batch_answers WHERE node_id=? AND question_seq=?", ref.NodeID, ref.Sequence).Scan(&answers))
	require.NoError(t, conn.QueryRowContext(ctx,
		"SELECT count(*) FROM batch_resume_events WHERE kind='answer_accepted'").Scan(&events))
	require.Zero(t, answers, "no answer row may exist")
	require.Zero(t, events, "no answer_accepted work event may exist")
}

func TestBatchAcceptChildAnswerExactDisarmsExactMarkerOnly(t *testing.T) {
	fx := newChildResumeFx(t, false)
	ref := fx.publishExact(t, fx.node, "call-1", 1)
	seedParkImage(t, fx.conn, fx.ctx, fx.root, fx.node, fx.token, ref.Sequence)
	// A foreign armed marker naming the SAME node and token but another
	// sequence and depth must stay armed while Q's marker is disarmed.
	otherMarker := fmt.Sprintf("[batch-question node=%s token=%d sequence=2 depth=3 child=child-q]\n", fx.node, fx.token)
	_, err := fx.conn.ExecContext(fx.ctx, `INSERT INTO session_notices (owner, kind, text, wake, delivery, job_tool_call_id, created_at, updated_at)
VALUES ('owner', 'child_question', ?, 1, 'pending', NULL, 1, 1)`, otherMarker+"SUB-AGENT QUESTION: other?\nAnswer with inject_agent.")
	require.NoError(t, err)

	r, err := fx.a.BatchAcceptChildAnswerExact(fx.ctx, "owner", acceptExactInput(ref, "8080"))
	require.NoError(t, err)
	require.False(t, r.Replayed)
	require.Equal(t, ref, r.Ref)
	require.Positive(t, r.AcceptedRevision)
	require.EqualValues(t, 200, r.AcceptedAt)

	var phase, answerText string
	require.NoError(t, fx.conn.QueryRowContext(fx.ctx,
		"SELECT phase FROM batch_questions WHERE node_id=? AND question_seq=?", fx.node, ref.Sequence).Scan(&phase))
	require.Equal(t, resume.PhaseAnswered, phase, "the accepted question is answered, never cancelled")
	require.NoError(t, fx.conn.QueryRowContext(fx.ctx,
		"SELECT answer_text FROM batch_answers WHERE node_id=? AND question_seq=?", fx.node, ref.Sequence).Scan(&answerText))
	require.Equal(t, "8080", answerText)

	delivery, wake := noticeState(t, fx.conn, fx.ctx,
		fmt.Sprintf("[batch-question node=%s token=%d sequence=%d depth=1 child=child-q]\n", fx.node, fx.token, ref.Sequence))
	require.Equal(t, "void", delivery, "the accepted question's marker is no longer soliciting")
	require.Zero(t, wake)
	delivery, wake = noticeState(t, fx.conn, fx.ctx, otherMarker)
	require.Equal(t, "pending", delivery, "a same-node/token marker at another sequence/depth stays armed")
	require.EqualValues(t, 1, wake)

	// P(ii): an earlier accepted receipt replays its ORIGINAL identity even
	// though the node is now cancelling (replay precedes every new-write
	// fence).
	_, err = fx.conn.ExecContext(fx.ctx, "UPDATE batch_nodes SET state='cancelling' WHERE node_id=?", fx.node)
	require.NoError(t, err)
	r2, err := fx.a.BatchAcceptChildAnswerExact(fx.ctx, "owner", acceptExactInput(ref, "8080"))
	require.NoError(t, err, "the retained receipt replays despite the cancelling node")
	require.True(t, r2.Replayed)
	require.Equal(t, r.AcceptedAt, r2.AcceptedAt)
	require.Equal(t, r.AcceptedRevision, r2.AcceptedRevision)
}

func TestBatchAcceptChildAnswerExactDisarmFaultRollsEverythingBack(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	// Create and migrate the store through the production pool first; the
	// sqllog-wrapped pool below then serves the accept under fault injection.
	conn, err := db.Connect(ctx, dir)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.ReleaseConn(conn)) })
	logConn, log := newBatchSQLLogDB(t, dbtest.DSN(storepath.StoreV1Path(dir))+
		"&_pragma=busy_timeout(10000)&_txlock=immediate&_pragma=foreign_keys(ON)")
	a := NewBatchStore(conn)
	require.NoError(t, seedSession(ctx, db.New(conn), "owner"))
	require.NoError(t, seedSession(ctx, db.New(conn), "child-q"))
	res, err := a.Reserve(ctx, BatchReservation{
		Owner: "owner", Host: "host", RunnerID: "runner", ToolCallID: "call", InputHash: "hash", Sequence: 1,
		Root: BatchReservationNode{Values: db.ReserveBatchNodeParams{
			Kind: "batch", Mode: batchStoreTestString("parallel"), State: "running", ControlState: "none",
		}, Children: []BatchReservationNode{{Values: db.ReserveBatchNodeParams{
			Kind: "task", TaskKind: batchStoreTestString("agent"), State: "running", ControlState: "none", Token: 1,
			ChildSessionID: sql.NullString{String: "child-q", Valid: true},
		}}}},
	})
	require.NoError(t, err)
	var token int64
	require.NoError(t, conn.QueryRowContext(ctx,
		"SELECT token FROM batch_nodes WHERE node_id=?", res.Snapshot.Nodes[1].NodeID).Scan(&token))
	ref := exactQuestionAsk(t, a, conn, ctx, "owner", res.Snapshot.Root.RootID, res.Snapshot.Nodes[1].NodeID,
		"child-q", "call-fault", token, 1, 1)
	seedParkImage(t, conn, ctx, res.Snapshot.Root.RootID, res.Snapshot.Nodes[1].NodeID, token, ref.Sequence)

	// Inject a prepare failure on the answer INSERT: the writer must abort
	// leaving NO answer row, NO work event and the marker untouched.
	log.FailExec = func(query string) bool { return strings.Contains(query, "INSERT INTO batch_answers") }
	faulted := NewBatchStore(logConn)
	_, err = faulted.BatchAcceptChildAnswerExact(ctx, "owner", acceptExactInput(ref, "8080"))
	require.Error(t, err, "the injected answer-insert failure must abort the accept")
	requireNoExactAnswer(t, conn, ctx, ref)
	delivery, wake := noticeState(t, conn, ctx,
		fmt.Sprintf("[batch-question node=%s token=%d sequence=1 depth=1 child=child-q]\n", res.Snapshot.Nodes[1].NodeID, token))
	require.Equal(t, "pending", delivery, "a failed accept leaves the marker armed")
	require.EqualValues(t, 1, wake)
	var phase string
	require.NoError(t, conn.QueryRowContext(ctx,
		"SELECT phase FROM batch_questions WHERE node_id=? AND question_seq=?", ref.NodeID, ref.Sequence).Scan(&phase))
	require.Equal(t, resume.PhaseWaiting, phase)

	// Second fault: the exact marker disarm UPDATE fails AFTER AcceptTx has
	// inserted the answer and the work event in the SAME transaction: the
	// rollback must leave no answer row, no answer_accepted event, the
	// marker pending/wake=1 and the question still waiting.
	log.FailExec = func(query string) bool {
		return strings.Contains(query, "UPDATE session_notices SET delivery = 'void'")
	}
	_, err = faulted.BatchAcceptChildAnswerExact(ctx, "owner", acceptExactInput(ref, "8080"))
	require.Error(t, err, "the injected disarm failure must abort the accept")
	requireNoExactAnswer(t, conn, ctx, ref)
	delivery, wake = noticeState(t, conn, ctx,
		fmt.Sprintf("[batch-question node=%s token=%d sequence=1 depth=1 child=child-q]\n", res.Snapshot.Nodes[1].NodeID, token))
	require.Equal(t, "pending", delivery, "a failed disarm leaves the marker armed")
	require.EqualValues(t, 1, wake)
	require.NoError(t, conn.QueryRowContext(ctx,
		"SELECT phase FROM batch_questions WHERE node_id=? AND question_seq=?", ref.NodeID, ref.Sequence).Scan(&phase))
	require.Equal(t, resume.PhaseWaiting, phase, "a failed disarm rolls the accepted answer back")

	log.FailExec = nil

	// Q: first accept where the armed-only UPDATE affects ZERO rows (faked
	// successful exec): typed conflict, rollback, no answer/event, marker
	// armed, question waiting.
	log.EmptyExec = func(query string) bool {
		return strings.Contains(query, "UPDATE session_notices SET delivery = 'void'")
	}
	_, err = faulted.BatchAcceptChildAnswerExact(ctx, "owner", acceptExactInput(ref, "8080"))
	require.ErrorIs(t, err, resume.ErrConflict, "a zero-row first-accept disarm must conflict")
	requireNoExactAnswer(t, conn, ctx, ref)
	delivery, wake = noticeState(t, conn, ctx,
		fmt.Sprintf("[batch-question node=%s token=%d sequence=1 depth=1 child=child-q]\n", res.Snapshot.Nodes[1].NodeID, token))
	require.Equal(t, "pending", delivery, "a zero-row disarm leaves the marker armed")
	require.EqualValues(t, 1, wake)
	require.NoError(t, conn.QueryRowContext(ctx,
		"SELECT phase FROM batch_questions WHERE node_id=? AND question_seq=?", ref.NodeID, ref.Sequence).Scan(&phase))
	require.Equal(t, resume.PhaseWaiting, phase)
	log.EmptyExec = nil

	// RowsAffected DRIVER error: unavailable, wrapped raw, never ErrConflict.
	log.ErrRows = func(query string) bool {
		return strings.Contains(query, "UPDATE session_notices SET delivery = 'void'")
	}
	_, err = faulted.BatchAcceptChildAnswerExact(ctx, "owner", acceptExactInput(ref, "8080"))
	require.Error(t, err, "a RowsAffected error must fail the accept")
	require.NotErrorIs(t, err, resume.ErrConflict, "a RowsAffected error is unavailable, never a conflict")
	requireNoExactAnswer(t, conn, ctx, ref)
	delivery, wake = noticeState(t, conn, ctx,
		fmt.Sprintf("[batch-question node=%s token=%d sequence=1 depth=1 child=child-q]\n", res.Snapshot.Nodes[1].NodeID, token))
	require.Equal(t, "pending", delivery, "the marker stays armed after the RowsAffected failure")
	require.EqualValues(t, 1, wake)
	log.ErrRows = nil

	// Without the fault the same call succeeds: the failure left a
	// consistent, retryable state.
	log.FailExec = nil
	r, err := faulted.BatchAcceptChildAnswerExact(ctx, "owner", acceptExactInput(ref, "8080"))
	require.NoError(t, err)
	require.False(t, r.Replayed)
}

func TestBatchAcceptChildAnswerExactReplayConflictAndActor(t *testing.T) {
	fx := newChildResumeFx(t, true)
	ref := fx.publishExact(t, fx.node, "call-1", 1)
	seedParkImage(t, fx.conn, fx.ctx, fx.root, fx.node, fx.token, ref.Sequence)
	r1, err := fx.a.BatchAcceptChildAnswerExact(fx.ctx, "owner", acceptExactInput(ref, "8080"))
	require.NoError(t, err)

	// Acceptance (3): with Q1's OWN void marker still present (never
	// deleted) and a newer Q2 armed, the same-byte replay returns the
	// ORIGINAL identity/time/revision and touches no marker.
	q1Marker := fmt.Sprintf("[batch-question node=%s token=%d sequence=1 depth=1 child=child-q]\n", fx.node, fx.token)

	// Q2 exists (a second node, since an answered question still holds the
	// first node's open-question slot).
	var node2 string
	require.NoError(t, fx.conn.QueryRowContext(fx.ctx,
		"SELECT node_id FROM batch_nodes WHERE root_id=? AND node_id != ? AND node_id != root_id",
		fx.root, fx.node).Scan(&node2))
	ref2 := exactQuestionAsk(t, fx.a, fx.conn, fx.ctx, "owner", fx.root, node2, "child-q", "call-2", fx.token, 1, 1)
	seedParkImage(t, fx.conn, fx.ctx, fx.root, node2, fx.token, ref2.Sequence)
	r2, err := fx.a.BatchAcceptChildAnswerExact(fx.ctx, "owner", acceptExactInput(ref, "8080"))
	require.NoError(t, err, "the original actor's same-byte replay must succeed after the marker void")
	require.True(t, r2.Replayed)
	require.Equal(t, r1.AcceptedAt, r2.AcceptedAt)
	require.Equal(t, r1.AcceptedRevision, r2.AcceptedRevision)
	voidDelivery, voidWake := noticeState(t, fx.conn, fx.ctx, q1Marker)
	require.Equal(t, "void", voidDelivery, "Q1's own marker is still void during the replay")
	require.Zero(t, voidWake)
	delivery, wake := noticeState(t, fx.conn, fx.ctx,
		fmt.Sprintf("[batch-question node=%s token=%d sequence=1 depth=1 child=child-q]\n", node2, fx.token))
	require.Equal(t, "pending", delivery, "the replay must not disarm Q2's marker")
	require.EqualValues(t, 1, wake)

	// Separately: an authenticated replay retires a newly armed EXACT Q1
	// redelivery — the existing Q1 void row is replaced only now, after the
	// void+Q2 replay assertion above, so exactly one Q1-header row exists.
	_, err = fx.conn.ExecContext(fx.ctx,
		"DELETE FROM session_notices WHERE kind='child_question' AND substr(text,1,?) = ?", len(q1Marker), q1Marker)
	require.NoError(t, err)
	_, err = fx.conn.ExecContext(fx.ctx, `INSERT INTO session_notices (owner, kind, text, wake, delivery, job_tool_call_id, created_at, updated_at)
VALUES ('owner', 'child_question', ?, 1, 'pending', NULL, 1, 1)`, q1Marker+"SUB-AGENT QUESTION: Which port?\nAnswer with inject_agent.")
	require.NoError(t, err)
	r3, err := fx.a.BatchAcceptChildAnswerExact(fx.ctx, "owner", acceptExactInput(ref, "8080"))
	require.NoError(t, err, "the replay retires the armed exact redelivery")
	require.True(t, r3.Replayed)
	require.Equal(t, r1.AcceptedAt, r3.AcceptedAt)
	require.Equal(t, r1.AcceptedRevision, r3.AcceptedRevision)
	armedDelivery, armedWake := noticeState(t, fx.conn, fx.ctx, q1Marker)
	require.Equal(t, "void", armedDelivery, "the replay retires the still-armed canonical marker")
	require.Zero(t, armedWake)
	delivery, wake = noticeState(t, fx.conn, fx.ctx,
		fmt.Sprintf("[batch-question node=%s token=%d sequence=1 depth=1 child=child-q]\n", node2, fx.token))
	require.Equal(t, "pending", delivery, "Q2's marker stays armed through the redelivery replay")
	require.EqualValues(t, 1, wake)

	// A noncanonical sole exact-header row (void+wake=1, then
	// pending+wake=0) is neither armed nor canonically disarmed: the replay
	// conflicts and never mutates that row.
	_, err = fx.conn.ExecContext(fx.ctx,
		"UPDATE session_notices SET wake=1 WHERE kind='child_question' AND substr(text,1,?) = ?",
		len(q1Marker), q1Marker)
	require.NoError(t, err)
	_, err = fx.a.BatchAcceptChildAnswerExact(fx.ctx, "owner", acceptExactInput(ref, "8080"))
	require.ErrorIs(t, err, resume.ErrConflict, "void+wake=1 is not a canonical disarmed marker")
	ncDelivery, ncWake := noticeState(t, fx.conn, fx.ctx, q1Marker)
	require.Equal(t, "void", ncDelivery, "the noncanonical row is never mutated")
	require.EqualValues(t, 1, ncWake)
	_, err = fx.conn.ExecContext(fx.ctx,
		"UPDATE session_notices SET delivery='pending', wake=0 WHERE kind='child_question' AND substr(text,1,?) = ?",
		len(q1Marker), q1Marker)
	require.NoError(t, err)
	_, err = fx.a.BatchAcceptChildAnswerExact(fx.ctx, "owner", acceptExactInput(ref, "8080"))
	require.ErrorIs(t, err, resume.ErrConflict, "pending+wake=0 is not a canonical disarmed marker")
	ncDelivery, ncWake = noticeState(t, fx.conn, fx.ctx, q1Marker)
	require.Equal(t, "pending", ncDelivery, "the noncanonical row is never mutated")
	require.Zero(t, ncWake)

	// A MISSING canonical marker must fail closed on replay: delete every
	// Q1-header notice; the receipt stays committed but the replay refuses.
	_, err = fx.conn.ExecContext(fx.ctx,
		"DELETE FROM session_notices WHERE kind='child_question' AND substr(text,1,?) = ?",
		len(q1Marker), q1Marker)
	require.NoError(t, err)
	rMissing, err := fx.a.BatchAcceptChildAnswerExact(fx.ctx, "owner", acceptExactInput(ref, "8080"))
	require.NoError(t, err, "an authenticated replay succeeds when the marker row is gone")
	require.True(t, rMissing.Replayed)
	require.Equal(t, r1.AcceptedAt, rMissing.AcceptedAt)
	require.Equal(t, r1.AcceptedRevision, rMissing.AcceptedRevision)
	var answers int
	require.NoError(t, fx.conn.QueryRowContext(fx.ctx,
		"SELECT count(*) FROM batch_answers WHERE node_id=? AND question_seq=?", ref.NodeID, ref.Sequence).Scan(&answers))
	require.Equal(t, 1, answers, "the committed receipt is unchanged by the marker-gone replay")

	// A mismatched-depth header is not the canonical marker: the same
	// fail-closed refusal, and that unrelated marker row is never touched.
	offDepth := fmt.Sprintf("[batch-question node=%s token=%d sequence=1 depth=9 child=child-q]\n", fx.node, fx.token)
	_, err = fx.conn.ExecContext(fx.ctx, `INSERT INTO session_notices (owner, kind, text, wake, delivery, job_tool_call_id, created_at, updated_at)
VALUES ('owner', 'child_question', ?, 1, 'pending', NULL, 1, 1)`, offDepth+"SUB-AGENT QUESTION: other?\nAnswer with inject_agent.")
	require.NoError(t, err)
	// With the canonical marker GONE, an off-depth header is irrelevant: the
	// authenticated replay returns the original receipt and never touches
	// the off-depth row.
	rOff, err := fx.a.BatchAcceptChildAnswerExact(fx.ctx, "owner", acceptExactInput(ref, "8080"))
	require.NoError(t, err, "a replay succeeds without any exact canonical marker")
	require.True(t, rOff.Replayed)
	require.Equal(t, r1.AcceptedAt, rOff.AcceptedAt)
	require.Equal(t, r1.AcceptedRevision, rOff.AcceptedRevision)
	delivery9, wake9 := noticeState(t, fx.conn, fx.ctx, offDepth)
	require.Equal(t, "pending", delivery9, "the off-depth marker is never touched")
	require.EqualValues(t, 1, wake9)
	require.NoError(t, fx.conn.QueryRowContext(fx.ctx,
		"SELECT count(*) FROM batch_answers WHERE node_id=? AND question_seq=?", ref.NodeID, ref.Sequence).Scan(&answers))
	require.Equal(t, 1, answers, "the replay wrote nothing")

	// Duplicate identical canonical headers are ambiguous and refused.
	for i := 0; i < 2; i++ {
		_, err = fx.conn.ExecContext(fx.ctx, `INSERT INTO session_notices (owner, kind, text, wake, delivery, job_tool_call_id, created_at, updated_at)
VALUES ('owner', 'child_question', ?, 0, 'void', NULL, 1, 1)`, q1Marker+"SUB-AGENT QUESTION: Which port?\nAnswer with inject_agent.")
		require.NoError(t, err)
	}
	_, err = fx.a.BatchAcceptChildAnswerExact(fx.ctx, "owner", acceptExactInput(ref, "8080"))
	require.ErrorIs(t, err, resume.ErrConflict, "duplicate identical canonical headers are ambiguous")

	// T: with EXACTLY ONE armed exact marker, different bytes conflict from
	// the replay BYTE comparison; the stored answer and the marker stay.
	_, err = fx.conn.ExecContext(fx.ctx,
		"DELETE FROM session_notices WHERE kind='child_question' AND substr(text,1,?) = ?",
		len(q1Marker), q1Marker)
	require.NoError(t, err)
	_, err = fx.conn.ExecContext(fx.ctx, `INSERT INTO session_notices (owner, kind, text, wake, delivery, job_tool_call_id, created_at, updated_at)
VALUES ('owner', 'child_question', ?, 1, 'pending', NULL, 1, 1)`, q1Marker+"SUB-AGENT QUESTION: Which port?\nAnswer with inject_agent.")
	require.NoError(t, err)
	var answerText string
	require.NoError(t, fx.conn.QueryRowContext(fx.ctx,
		"SELECT answer_text FROM batch_answers WHERE node_id=? AND question_seq=?", ref.NodeID, ref.Sequence).Scan(&answerText))
	require.Equal(t, "8080", answerText)
	_, err = fx.a.BatchAcceptChildAnswerExact(fx.ctx, "owner", acceptExactInput(ref, "9090"))
	require.ErrorIs(t, err, resume.ErrConflict)
	deliveryT, wakeT := noticeState(t, fx.conn, fx.ctx, q1Marker)
	require.Equal(t, "pending", deliveryT, "the byte conflict leaves the marker armed")
	require.EqualValues(t, 1, wakeT)
	require.NoError(t, fx.conn.QueryRowContext(fx.ctx,
		"SELECT count(*) FROM batch_answers WHERE node_id=? AND question_seq=?", ref.NodeID, ref.Sequence).Scan(&answers))
	require.Equal(t, 1, answers, "the byte conflict leaves the stored answer unchanged")

	// Other actor: denied without disclosure.
	_, err = fx.a.BatchAcceptChildAnswerExact(fx.ctx, "owner", acceptExactInput(ref, "9090"))
	require.ErrorIs(t, err, resume.ErrConflict)
	other := acceptExactInput(ref, "8080")
	other.ActorSessionID = "intruder"
	_, err = fx.a.BatchAcceptChildAnswerExact(fx.ctx, "owner", other)
	require.ErrorIs(t, err, resume.ErrNotOriginalActor)
}

func TestBatchAcceptChildAnswerExactFencesAndBounds(t *testing.T) {
	fx := newChildResumeFx(t, false)
	ask := exactQuestionAskFrame(t, fx.conn, fx.ctx, "owner", fx.root, fx.node, "child-q", "call-fence", fx.token)
	marker := fmt.Sprintf("[batch-question node=%s token=%d sequence=1 depth=1 child=child-q]\n", fx.node, fx.token)
	require.NoError(t, fx.a.BatchPublishQuestion(fx.ctx, "owner", fx.node, fx.token, marker,
		marker+"SUB-AGENT QUESTION: Which port?\nAnswer with inject_agent.", ask))
	ref := resume.QuestionRef{RootID: fx.root, NodeID: fx.node, Token: fx.token, Sequence: 1}
	seedParkImage(t, fx.conn, fx.ctx, fx.root, fx.node, fx.token, ref.Sequence)

	// Terminal question disposition (aborted) refuses with the resume
	// sentinel; a NEW write is never fenced off by an unproven state.
	_, err := fx.conn.ExecContext(fx.ctx,
		"UPDATE batch_questions SET phase='aborted', disposition_reason='aborted' WHERE node_id=?", fx.node)
	require.NoError(t, err)
	_, err = fx.a.BatchAcceptChildAnswerExact(fx.ctx, "owner", acceptExactInput(ref, "8080"))
	require.ErrorIs(t, err, resume.ErrNotWaiting)
	requireNoExactAnswer(t, fx.conn, fx.ctx, ref)

	// Stopped node (not live) refuses.
	_, err = fx.conn.ExecContext(fx.ctx, "UPDATE batch_nodes SET state='completed' WHERE node_id=?", fx.node)
	require.NoError(t, err)
	_, err = fx.a.BatchAcceptChildAnswerExact(fx.ctx, "owner", acceptExactInput(ref, "8080"))
	require.ErrorIs(t, err, ErrBatchControlTerminal)

	// Released root (durably retired) refuses; the node is live again first
	// and the void uses the CHECK-legal synthetic root notice identity
	// batchRerunVoidLiveRoots writes.
	_, err = fx.conn.ExecContext(fx.ctx, "UPDATE batch_nodes SET state='running' WHERE node_id=?", fx.node)
	require.NoError(t, err)
	_, err = fx.conn.ExecContext(fx.ctx, `UPDATE batch_nodes SET
notice_selected = 1, notice_kind = 'root', notice_state = 'cancelled',
notice_cause = 'stop', notice_sequence = 1, notice_ordinal = 0,
delivery = 'void', wake = 0 WHERE node_id = ?`, fx.root)
	require.NoError(t, err)
	_, err = fx.a.BatchAcceptChildAnswerExact(fx.ctx, "owner", acceptExactInput(ref, "8080"))
	require.ErrorIs(t, err, ErrBatchControlStale)

	// Restore liveness and disposition, then fence expiry vs host time.
	_, err = fx.conn.ExecContext(fx.ctx, "UPDATE batch_nodes SET state='running' WHERE node_id=?", fx.node)
	require.NoError(t, err)
	_, err = fx.conn.ExecContext(fx.ctx, "UPDATE batch_nodes SET delivery='pending' WHERE node_id=?", fx.root)
	require.NoError(t, err)
	_, err = fx.conn.ExecContext(fx.ctx, "UPDATE batch_questions SET phase='waiting_for_answer', disposition_reason='' WHERE node_id=?", fx.node)
	require.NoError(t, err)
	// P(iii): the LATEST committed park image at another sequence is stale.
	// The newer delta differs ONLY in sequence: otherwise a valid published
	// image, so a historical (non-latest) image check cannot reject it.
	require.NoError(t, db.New(fx.conn).InsertBatchParkImagesTx(fx.ctx, "owner", fx.root, 1, []db.BatchParkImageRow{{
		NodeID: fx.node, Token: fx.token, Seq: 2, Kind: "park_published",
		State:              db.BatchParkImageState{Phase: resume.PhaseWaiting, QuestionToken: fx.token, Charged: true},
		ProjectionSequence: 2,
	}}))
	_, err = fx.a.BatchAcceptChildAnswerExact(fx.ctx, "owner", acceptExactInput(ref, "8080"))
	require.ErrorIs(t, err, ErrBatchChildAnswerStaleQuestion, "a newer latest park image is stale for this Q")
	// P(i): a CANCELLING node refuses deterministically BEFORE the image
	// check (stopped-vs-stale precedence), leaving marker and Q untouched.
	_, err = fx.conn.ExecContext(fx.ctx, "UPDATE batch_nodes SET state='cancelling' WHERE node_id=?", fx.node)
	require.NoError(t, err)
	_, err = fx.a.BatchAcceptChildAnswerExact(fx.ctx, "owner", acceptExactInput(ref, "8080"))
	require.ErrorIs(t, err, ErrBatchControlStale, "cancelling precedes latest-image staleness")
	requireNoExactAnswer(t, fx.conn, fx.ctx, ref)
	deliveryC, wakeC := noticeState(t, fx.conn, fx.ctx, marker)
	require.Equal(t, "pending", deliveryC, "the refused accept leaves the marker armed")
	require.EqualValues(t, 1, wakeC)
	// P stop-intent evidence on a live node: EVERY nonempty persisted cause
	// (the batch_nodes.cause CHECK vocabulary) is a latched stop intent and
	// refuses a new answer; the cause is cleared again for later cases.
	for _, cause := range []string{"stop", "timeout", "host_closing", "stop_on_fail"} {
		_, err = fx.conn.ExecContext(fx.ctx, "UPDATE batch_nodes SET state='running', cause=? WHERE node_id=?", cause, fx.node)
		require.NoError(t, err)
		_, err = fx.a.BatchAcceptChildAnswerExact(fx.ctx, "owner", acceptExactInput(ref, "8080"))
		require.ErrorIs(t, err, ErrBatchControlStale, "persisted cause %q refuses a new answer", cause)
	}
	// A pending control request flag latches the same stop intent.
	_, err = fx.conn.ExecContext(fx.ctx, "UPDATE batch_nodes SET state='running', cause='', control_pending=1 WHERE node_id=?", fx.node)
	require.NoError(t, err)
	_, err = fx.a.BatchAcceptChildAnswerExact(fx.ctx, "owner", acceptExactInput(ref, "8080"))
	require.ErrorIs(t, err, ErrBatchControlStale, "control_pending refuses a new answer")
	requireNoExactAnswer(t, fx.conn, fx.ctx, ref)
	_, err = fx.conn.ExecContext(fx.ctx, "UPDATE batch_nodes SET state='running', cause='', control_pending=0 WHERE node_id=?", fx.node)
	require.NoError(t, err)
	// Remove the newer delta so the LATEST image is Q's own again.
	_, err = fx.conn.ExecContext(fx.ctx, "DELETE FROM batch_park_images WHERE question_seq=2 AND node_id=?", fx.node)
	require.NoError(t, err)
	// A rerun node (token moved on) refuses the old publishing token.
	_, err = fx.conn.ExecContext(fx.ctx, "UPDATE batch_nodes SET token=token+1 WHERE node_id=?", fx.node)
	require.NoError(t, err)
	_, err = fx.a.BatchAcceptChildAnswerExact(fx.ctx, "owner", acceptExactInput(ref, "8080"))
	require.ErrorIs(t, err, ErrBatchChildAnswerStaleQuestion, "a moved node token refuses the old publishing token")
	_, err = fx.conn.ExecContext(fx.ctx, "UPDATE batch_nodes SET token=token-1 WHERE node_id=?", fx.node)
	require.NoError(t, err)
	// A persisted park cancel delta refuses even when the latest image is Q's own waiting image.
	require.NoError(t, db.New(fx.conn).InsertBatchParkImagesTx(fx.ctx, "owner", fx.root, 1, []db.BatchParkImageRow{{
		NodeID: fx.node, Token: fx.token, Seq: ref.Sequence, Kind: "cancel",
		State:              db.BatchParkImageState{Phase: resume.PhaseWaiting, QuestionToken: fx.token, Charged: true},
		ProjectionSequence: 1,
	}}))
	_, err = fx.a.BatchAcceptChildAnswerExact(fx.ctx, "owner", acceptExactInput(ref, "8080"))
	require.ErrorIs(t, err, ErrBatchControlStale, "a persisted park cancel delta refuses a new answer")
	_, err = fx.conn.ExecContext(fx.ctx, "DELETE FROM batch_park_images WHERE node_id=? AND kind='cancel'", fx.node)
	require.NoError(t, err)
	// The latest image must be in the waiting phase: the park machine's A1
	// edge needs only the phase (the charge is held before Y and returned
	// after it, so neither value decides whether an answer may be taken).
	for _, phase := range []string{"answered", "resumed", "expired", "cancelled"} {
		_, err = fx.conn.ExecContext(fx.ctx, "UPDATE batch_park_images SET phase=? WHERE node_id=? AND question_seq=?", phase, fx.node, ref.Sequence)
		require.NoError(t, err)
		_, err = fx.a.BatchAcceptChildAnswerExact(fx.ctx, "owner", acceptExactInput(ref, "8080"))
		require.ErrorIs(t, err, ErrBatchChildAnswerStaleQuestion, "a %s latest image refuses", phase)
	}
	_, err = fx.conn.ExecContext(fx.ctx, "UPDATE batch_park_images SET phase='waiting_for_answer' WHERE node_id=? AND question_seq=?", fx.node, ref.Sequence)
	require.NoError(t, err)
	requireNoExactAnswer(t, fx.conn, fx.ctx, ref)
	// A non-live ROOT state (same BatchAPIRootLive vocabulary) refuses.
	_, err = fx.conn.ExecContext(fx.ctx, "UPDATE batch_nodes SET state='completed' WHERE node_id=?", fx.root)
	require.NoError(t, err)
	_, err = fx.a.BatchAcceptChildAnswerExact(fx.ctx, "owner", acceptExactInput(ref, "8080"))
	require.ErrorIs(t, err, ErrBatchControlStale)
	_, err = fx.conn.ExecContext(fx.ctx, "UPDATE batch_nodes SET state='running' WHERE node_id=?", fx.root)
	require.NoError(t, err)
	expired := acceptExactInput(ref, "8080")
	expired.AcceptedAt = 300
	_, err = fx.conn.ExecContext(fx.ctx, "UPDATE batch_questions SET expires_at=150 WHERE node_id=?", fx.node)
	require.NoError(t, err)
	_, err = fx.a.BatchAcceptChildAnswerExact(fx.ctx, "owner", expired)
	require.ErrorIs(t, err, resume.ErrExpired)
	requireNoExactAnswer(t, fx.conn, fx.ctx, ref)

	// Foreign owner and foreign child are indistinguishable from unknown.
	foreign := acceptExactInput(ref, "8080")
	_, err = fx.a.BatchAcceptChildAnswerExact(fx.ctx, "intruder-owner", foreign)
	require.ErrorIs(t, err, resume.ErrUnknownQuestion)
	foreign.ChildSessionID = "other-child"
	_, err = fx.a.BatchAcceptChildAnswerExact(fx.ctx, "owner", foreign)
	require.ErrorIs(t, err, resume.ErrUnknownQuestion)

	// Wrong sequence and wrong publishing token: typed stale question.
	wrongSeq := acceptExactInput(ref, "8080")
	wrongSeq.Ref.Sequence = 7
	_, err = fx.a.BatchAcceptChildAnswerExact(fx.ctx, "owner", wrongSeq)
	require.ErrorIs(t, err, ErrBatchChildAnswerStaleQuestion)
	wrongToken := acceptExactInput(ref, "8080")
	wrongToken.Ref.Token = fx.token + 1
	_, err = fx.a.BatchAcceptChildAnswerExact(fx.ctx, "owner", wrongToken)
	require.ErrorIs(t, err, ErrBatchChildAnswerStaleQuestion)
	// R: wrong sequence with a FOREIGN child is unknown, never stale.
	foreignStale := acceptExactInput(ref, "8080")
	foreignStale.Ref.Sequence = 7
	foreignStale.ChildSessionID = "other-child"
	_, err = fx.a.BatchAcceptChildAnswerExact(fx.ctx, "owner", foreignStale)
	require.ErrorIs(t, err, resume.ErrUnknownQuestion, "wrong sequence with a foreign child is unknown")

	// Validation bounds run before anything else.
	for name, mutate := range map[string]func(BatchAcceptAnswerInput) BatchAcceptAnswerInput{
		"zero sequence": func(in BatchAcceptAnswerInput) BatchAcceptAnswerInput { in.Ref.Sequence = 0; return in },
		"blank text":    func(in BatchAcceptAnswerInput) BatchAcceptAnswerInput { in.Text = "   "; return in },
		"oversize text": func(in BatchAcceptAnswerInput) BatchAcceptAnswerInput {
			in.Text = strings.Repeat("a", resume.MaxAnswerBytes+1)
			return in
		},
		"invalid utf8":   func(in BatchAcceptAnswerInput) BatchAcceptAnswerInput { in.Text = "a\xffb"; return in },
		"zero route rev": func(in BatchAcceptAnswerInput) BatchAcceptAnswerInput { in.RouteRevision = 0; return in },
		"zero depth":     func(in BatchAcceptAnswerInput) BatchAcceptAnswerInput { in.Depth = 0; return in },
		"zero host time": func(in BatchAcceptAnswerInput) BatchAcceptAnswerInput { in.AcceptedAt = 0; return in },
	} {
		_, err = fx.a.BatchAcceptChildAnswerExact(fx.ctx, "owner", mutate(acceptExactInput(ref, "8080")))
		require.ErrorIs(t, err, resume.ErrValidation, name)
	}
	requireNoExactAnswer(t, fx.conn, fx.ctx, ref)
}

// The normal case of a parked question: the human answers AFTER Y, when the
// park ack has returned the unit (charged=0, quiesced=1) and the question is
// still waiting. The park machine's A1 edge needs only the waiting phase.
func TestBatchAcceptChildAnswerExactAcceptsAfterParkRelease(t *testing.T) {
	fx := newChildResumeFx(t, false)
	ask := exactQuestionAskFrame(t, fx.conn, fx.ctx, "owner", fx.root, fx.node, "child-q", "call-after-y", fx.token)
	marker := fmt.Sprintf("[batch-question node=%s token=%d sequence=1 depth=1 child=child-q]\n", fx.node, fx.token)
	require.NoError(t, fx.a.BatchPublishQuestion(fx.ctx, "owner", fx.node, fx.token, marker,
		marker+"SUB-AGENT QUESTION: Which port?\nAnswer with inject_agent.", ask))
	ref := resume.QuestionRef{RootID: fx.root, NodeID: fx.node, Token: fx.token, Sequence: 1}
	seedParkImage(t, fx.conn, fx.ctx, fx.root, fx.node, fx.token, ref.Sequence)
	_, err := fx.conn.ExecContext(fx.ctx,
		"UPDATE batch_park_images SET charged=0, quiesced=1 WHERE node_id=? AND question_seq=?", fx.node, ref.Sequence)
	require.NoError(t, err)

	receipt, err := fx.a.BatchAcceptChildAnswerExact(fx.ctx, "owner", acceptExactInput(ref, "8080"))
	require.NoError(t, err, "an answer taken after Y is the normal case of a parked question")
	require.False(t, receipt.Replayed)
	delivery, wake := noticeState(t, fx.conn, fx.ctx, marker)
	require.Equal(t, "void", delivery, "the accepted answer retires its own marker")
	require.Zero(t, wake)

	// Same bytes again replay the receipt (the image no longer matters).
	again, err := fx.a.BatchAcceptChildAnswerExact(fx.ctx, "owner", acceptExactInput(ref, "8080"))
	require.NoError(t, err)
	require.True(t, again.Replayed)
	require.Equal(t, receipt.AcceptedRevision, again.AcceptedRevision)
}
