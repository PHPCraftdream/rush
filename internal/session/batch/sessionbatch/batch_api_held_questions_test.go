package sessionbatch

// Regression for the API held-question listing invariant: the listing shows
// exactly the CURRENT-incarnation unresolved child questions regardless of
// `reacted` (the owner's reaction flow marks notices reacted without
// answering), ANSWERED questions disappear through delivery='void' (the
// resolution lifecycle), and the per-candidate incarnation + root fence
// hides stale-token and retired-root questions. An unreadable fence read
// (cancelled ctx) is conservative: parsed prefix plus non-nil error.
//
// Mutation caught: restoring `AND reacted = 0` makes step 2 drop the
// incident state from the listing; dropping the token fence or the
// root-void term makes steps 4/5 list dead questions; removing
// BatchResolveChildQuestions from the resolution path leaves answered
// questions listed forever.

import (
	"context"
	"fmt"
	"testing"

	"github.com/PHPCraftdream/rush/internal/session/batch/resume"
	sessionnotice "github.com/PHPCraftdream/rush/internal/session/state/sessionnotice"
	"github.com/PHPCraftdream/rush/internal/store/db"
	"github.com/stretchr/testify/require"
)

func batchAPIHeldSeed(t *testing.T, s *BatchStore, ctx context.Context, owner, callID string, token int64) (node string) {
	t.Helper()
	res, err := s.Reserve(ctx, BatchReservation{
		Owner: owner, Host: "host-api", RunnerID: "runner-api", ToolCallID: callID,
		InputHash: "hash-" + callID, Sequence: 1,
		Root: BatchReservationNode{Values: db.ReserveBatchNodeParams{
			Kind: "batch", Mode: batchStoreTestString("parallel"), State: "running", ControlState: "none", Token: token,
		}, Children: []BatchReservationNode{{Values: db.ReserveBatchNodeParams{
			Kind: "task", TaskKind: batchStoreTestString("agent"), State: "running", ControlState: "none", Token: token,
		}}}},
	})
	require.NoError(t, err)
	return res.Snapshot.Nodes[1].NodeID
}

func batchAPIHeldPublish(t *testing.T, s *BatchStore, ctx context.Context, owner, node, child string, token, sequence int64) {
	t.Helper()
	marker := fmt.Sprintf("[batch-question node=%s token=%d sequence=%d depth=%d child=%s]\n", node, token, sequence, 1, child)
	text := marker + "SUB-AGENT QUESTION: which one?\nAnswer with inject_agent for this existing batch node; do not resume the delegation as a new generation."
	require.NoError(t, s.BatchPublishQuestion(ctx, owner, node, token, marker, text))
}

func TestBatchAPIHeldQuestionsLifecycleAndFences(t *testing.T) {
	s, conn, ctx := batchStoreTestDB(t)
	const owner = "owner"
	const child = "owner-child-q"
	require.NoError(t, seedSession(ctx, db.New(conn), child))

	node := batchAPIHeldSeed(t, s, ctx, owner, "call-api-1", 7)
	var root string
	require.NoError(t, conn.QueryRowContext(ctx, `SELECT root_id FROM batch_nodes WHERE node_id = ?`, node).Scan(&root))
	_, err := conn.ExecContext(ctx, `UPDATE batch_nodes SET child_session_id = ?, token = 7 WHERE node_id = ?`, child, node)
	require.NoError(t, err)
	const askCallID, askMessageID = "call-api-exact", "assistant-api-exact"
	parts := `[{"type":"tool_call","data":{"id":"call-api-exact","name":"ask_question","input":"{}","provider_executed":false,"finished":true}}]`
	_, err = db.New(conn).CreateMessage(ctx, db.CreateMessageParams{
		ID: askMessageID, SessionID: child, Role: "assistant", Parts: parts,
	})
	require.NoError(t, err)
	ask := resume.Ask{
		RootID: root, NodeID: node, OwnerSessionID: owner, Token: 7, AttemptOrdinal: 1,
		ChildSessionID: child, AssistantMessageID: askMessageID, ToolCallID: askCallID,
		CallPosition: 0, QuestionText: "which one?", RouteRevision: 1,
		RoutePrincipalKind: "session", RoutePrincipalID: owner, RouteReason: "batch child parked ask", CreatedAt: 1,
	}
	marker := fmt.Sprintf("[batch-question node=%s token=7 sequence=1 depth=1 child=%s]\n", node, child)
	require.NoError(t, s.BatchPublishQuestion(ctx, owner, node, 7, marker,
		marker+"SUB-AGENT QUESTION: which one?\nAnswer with inject_agent for this existing batch node; do not resume the delegation as a new generation.", ask))

	// 1. A live fenced question is listed with its parsed identity.
	listed, err := s.BatchAPIHeldQuestions(ctx, owner)
	require.NoError(t, err)
	require.Len(t, listed, 1)
	require.Equal(t, node, listed[0].Node)
	require.Equal(t, child, listed[0].Child)
	require.EqualValues(t, 7, listed[0].Token)
	require.EqualValues(t, 1, listed[0].Sequence)
	require.Contains(t, listed[0].Question, "which one?")

	// 2. The incident state (delivered + reacted) STAYS listed: reacted is
	// not answered.
	_, err = conn.ExecContext(ctx,
		`UPDATE session_notices SET delivery='done', reacted=1 WHERE owner = ?1 AND kind = ?2`,
		owner, sessionnotice.NoticeKindChildQuestion)
	require.NoError(t, err)
	listed, err = s.BatchAPIHeldQuestions(ctx, owner)
	require.NoError(t, err)
	require.Len(t, listed, 1, "a reacted-but-unanswered question is still listed")

	// 3. Resolution closes the notice and cancels its unanswered durable
	// question in the same transaction: listing is empty, active debt is
	// zero, and a second resolve is a no-op.
	closed, err := s.BatchResolveChildQuestions(ctx, owner, node, child, 7, 1)
	require.NoError(t, err)
	require.EqualValues(t, 1, closed)
	listed, err = s.BatchAPIHeldQuestions(ctx, owner)
	require.NoError(t, err)
	require.Empty(t, listed, "an answered (resolved) question is not listed")
	question, err := db.New(conn).GetBatchQuestion(ctx, db.GetBatchQuestionParams{
		RootID: root, NodeID: node, LogicalToken: 7, QuestionSeq: 1,
	})
	require.NoError(t, err)
	require.Equal(t, "cancelled", question.Phase)
	require.Equal(t, "child_turn_finished", question.DispositionReason)
	var debt int64
	require.NoError(t, conn.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM batch_questions q LEFT JOIN batch_answers a USING (root_id, node_id, logical_token, question_seq)
WHERE q.root_id = (SELECT root_id FROM batch_nodes WHERE node_id = ?) AND
      (q.phase IN ('waiting_for_answer', 'answered') OR (a.root_id IS NOT NULL AND a.consumed_message_id IS NULL))`, node).Scan(&debt))
	require.Zero(t, debt, "cancelling an unanswered notice must remove active debt")
	closed, err = s.BatchResolveChildQuestions(ctx, owner, node, child, 7, 1)
	require.NoError(t, err)
	require.Zero(t, closed, "a second resolution is a no-op")

	// 4. A stale incarnation (token bumped) is not listed.
	node2 := batchAPIHeldSeed(t, s, ctx, owner, "call-api-2", 8)
	batchAPIHeldPublish(t, s, ctx, owner, node2, child, 8, 1)
	_, err = conn.ExecContext(ctx, `UPDATE batch_nodes SET token = 9 WHERE node_id = ?1`, node2)
	require.NoError(t, err)
	listed, err = s.BatchAPIHeldQuestions(ctx, owner)
	require.NoError(t, err)
	require.Empty(t, listed, "a stale-token question is not listed")

	// 5. A retired ROOT (delivery='void') hides its still-live child's
	// question.
	node3 := batchAPIHeldSeed(t, s, ctx, owner, "call-api-3", 10)
	batchAPIHeldPublish(t, s, ctx, owner, node3, child, 10, 1)
	var root3 string
	require.NoError(t, conn.QueryRowContext(ctx,
		`SELECT root_id FROM batch_nodes WHERE node_id = ?1`, node3).Scan(&root3))
	_, err = conn.ExecContext(ctx, `UPDATE batch_nodes SET notice_selected=1, notice_kind='batch', notice_state='completed',
		notice_cause='', notice_sequence=1, notice_ordinal=0, delivery='void', wake=0 WHERE node_id = ?1`, root3)
	require.NoError(t, err)
	listed, err = s.BatchAPIHeldQuestions(ctx, owner)
	require.NoError(t, err)
	require.Empty(t, listed, "a question of a retired root is not listed")

	// 6. An unreadable fence read (cancelled ctx) is conservative: parsed
	// prefix plus non-nil error.
	cctx, ccancel := context.WithCancel(ctx)
	ccancel()
	listed, err = s.BatchAPIHeldQuestions(cctx, owner)
	require.Error(t, err, "an unreadable fence read must not read as proven absence")
	require.Empty(t, listed, "the display consumer degrades to an empty listing for that call")
}

func TestBatchAPIHeldQuestionDeletedNodeIsNotReadFailure(t *testing.T) {
	s, conn, ctx := batchStoreTestDB(t)
	node := batchAPIHeldSeed(t, s, ctx, "owner", "deleted-question-node", 7)
	batchAPIHeldPublish(t, s, ctx, "owner", node, "former-child", 7, 1)
	_, err := conn.ExecContext(ctx, `DELETE FROM batch_nodes WHERE node_id = ?`, node)
	require.NoError(t, err)
	listed, err := s.BatchAPIHeldQuestions(ctx, "owner")
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("deleted node=%s list_error=%v listed=%d", node, err, len(listed))
		}
	})
	require.NoError(t, err, "a missing incarnation cannot own an actionable question")
	require.Empty(t, listed)
}
