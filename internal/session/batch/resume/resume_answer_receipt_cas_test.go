package resume

// AnswerReceiptCAS: the headline receipt protocol on the real SQLite store.
// Two independent writers (two real connections, two goroutines) race to
// accept the same question: exactly one committed payload can exist, the
// loser is classified without partial success, the original-actor replay
// returns the original receipt, the consume receipt is unique and
// FK-checked, and the active-debt purge refuses while debt is open.

import (
	"database/sql"
	"errors"
	"sync"
	"testing"

	"github.com/PHPCraftdream/rush/internal/store/db"
	"github.com/stretchr/testify/require"
)

func acceptInput(ref QuestionRef, text, actor string) AnswerInput {
	return AnswerInput{
		Ref: ref, Text: text, ActorSessionID: actor, ActorKind: "human",
		RouteRevision: 1, AcceptedRevision: 1, AcceptedAt: 200,
	}
}

func TestAnswerReceiptCasTwoWritersOnePayload(t *testing.T) {
	conn, ctx, ref, dir := resumeFixture(t)
	second := secondWriterConn(t, dir)

	// Two independent connections/goroutines race the same A1 with different
	// payloads: exactly one exact payload may be elected, the loser commits
	// nothing and is classified as a conflict.
	results := make(chan error, 2)
	texts := []string{"8080", "9090"}
	conns := []*sql.DB{conn, second}
	var wg sync.WaitGroup
	// Start barrier: neither goroutine enters Accept until both are parked,
	// so the two real connections are released together to race the same
	// question and the outcome does not depend on goroutine scheduling skew.
	start := make(chan struct{})
	for i := range conns {
		wg.Add(1)
		go func(c *sql.DB, text string) {
			defer wg.Done()
			<-start
			_, err := Accept(ctx, c, acceptInput(ref, text, "answerer"))
			results <- err
		}(conns[i], texts[i])
	}
	close(start)
	wg.Wait()
	close(results)
	var committed, conflicted, winners int
	var winnerText string
	require.NoError(t, conn.QueryRowContext(ctx,
		"SELECT count(*), COALESCE(max(answer_text),'') FROM batch_answers WHERE logical_token=? AND question_seq=?",
		ref.Token, ref.Sequence).Scan(&committed, &winnerText))
	require.Equal(t, 1, committed, "exactly one committed payload may exist")
	require.Contains(t, texts, winnerText, "the committed payload is one of the two raced payloads")
	for e := range results {
		if e == nil {
			winners++
		} else {
			require.True(t, errors.Is(e, ErrConflict) || errors.Is(e, ErrNotOriginalActor), "loser error: %v", e)
			conflicted++
		}
	}
	require.Equal(t, 1, conflicted, "exactly one writer is classified as the loser")
	require.Equal(t, 1, winners, "exactly one writer committed")
}

func TestAnswerReceiptCasReplayConflictAndFences(t *testing.T) {
	conn, ctx, ref, dir := resumeFixture(t)
	other := secondWriterConn(t, dir)

	r1, err := Accept(ctx, conn, acceptInput(ref, "8080", "answerer"))
	require.NoError(t, err)
	require.False(t, r1.Replayed)

	// Same actor, same bytes, after commit: original receipt, nothing written.
	r2, err := Accept(ctx, other, acceptInput(ref, "8080", "answerer"))
	require.NoError(t, err)
	require.True(t, r2.Replayed)
	require.Equal(t, r1.AcceptedAt, r2.AcceptedAt)
	require.Equal(t, r1.AcceptedRevision, r2.AcceptedRevision)

	// Same actor, different bytes: conflict, no write.
	_, err = Accept(ctx, other, acceptInput(ref, "9090", "answerer"))
	require.ErrorIs(t, err, ErrConflict)

	// Different actor, same bytes: no disclosure of the committed receipt.
	_, err = Accept(ctx, other, acceptInput(ref, "8080", "intruder"))
	require.ErrorIs(t, err, ErrNotOriginalActor)

	// A NEW answer is fenced by the stale route: refused before any write.
	seedNode(t, ctx, conn, "node4")
	fresh := publishAsk(t, ctx, conn, "node4", "call-g", 0)
	stale := acceptInput(fresh, "8080", "answerer")
	stale.RouteRevision = 2
	_, err = Accept(ctx, conn, stale)
	require.ErrorIs(t, err, ErrRouteStale)

	// Receipt replay survives the expiry fence: the same question with a
	// deadline, accepted before it, replays after it for the original actor
	// with the same bytes; foreign actors get no disclosure.
	seedNode(t, ctx, conn, "node3")
	deadline := publishAsk(t, ctx, conn, "node3", "call-f", 150)
	first := acceptInput(deadline, "8080", "answerer")
	first.AcceptedAt = 100
	rLate, err := Accept(ctx, conn, first)
	require.NoError(t, err)
	after := acceptInput(deadline, "8080", "answerer")
	after.AcceptedAt = 300 // at/after the deadline
	replayed, err := Accept(ctx, conn, after)
	require.NoError(t, err, "original-actor same-byte replay survives expiry")
	require.True(t, replayed.Replayed)
	require.Equal(t, rLate.AcceptedAt, replayed.AcceptedAt)
	require.Equal(t, rLate.AcceptedRevision, replayed.AcceptedRevision)
	// Foreign actor, different bytes, after expiry: the actor check runs
	// BEFORE any byte comparison, so a foreign actor never learns whether an
	// answer exists (ErrNotOriginalActor, not ErrConflict).
	_, err = Accept(ctx, conn, acceptInput(deadline, "7777", "intruder"))
	require.ErrorIs(t, err, ErrNotOriginalActor,
		"foreign actor must get no payload disclosure even with different bytes")
	// Foreign actor, same bytes, after expiry: no receipt disclosure.
	_, err = Accept(ctx, conn, acceptInput(deadline, "8080", "intruder"))
	require.ErrorIs(t, err, ErrNotOriginalActor)
	// The same fences still expire a NEW answer on the same deadline.
	seedNode(t, ctx, conn, "node2")
	expired := publishAsk(t, ctx, conn, "node2", "call-e", 150)
	_, err = Accept(ctx, conn, acceptInput(expired, "8080", "answerer"))
	require.ErrorIs(t, err, ErrExpired)
	var answers int
	require.NoError(t, conn.QueryRowContext(ctx,
		"SELECT count(*) FROM batch_answers WHERE node_id='node2'").Scan(&answers))
	require.Zero(t, answers, "expired accept writes nothing")
}

func TestAnswerReceiptCasConsumeReceiptAndPurgeDebt(t *testing.T) {
	conn, ctx, ref, _ := resumeFixture(t)
	_, err := Accept(ctx, conn, acceptInput(ref, "8080", "answerer"))
	require.NoError(t, err)

	// Purge refuses a LIVE root before anything else, debt or not.
	require.ErrorIs(t, PurgeRoot(ctx, conn, ref.RootID), ErrNotTerminal)

	// Even terminal, the purge refuses while the accepted answer is
	// unconsumed (active debt).
	_, err = conn.ExecContext(ctx,
		"UPDATE batch_nodes SET state='completed' WHERE node_id='root1'")
	require.NoError(t, err)
	require.ErrorIs(t, PurgeRoot(ctx, conn, ref.RootID), ErrActiveDebt)

	// Consume: unique message receipt CAS; a second consumer loses. The
	// receipt message is validated against the child history first (it must
	// exist, be in the question's child session, be a tool result and carry
	// the stored answer bytes), so a second consumer needs a second VALID
	// message to reach the CAS and lose.
	_, err = db.New(conn).CreateMessage(ctx, db.CreateMessageParams{
		ID: "tool-result-2", SessionID: "child", Role: "tool",
		Parts: `[{"type":"tool_result","data":{"tool_call_id":"call-1","content":"8080"}}]`,
	})
	require.NoError(t, err)
	done, err := Consume(ctx, conn, ref, "tool-result-1", 5)
	require.NoError(t, err)
	require.False(t, done.Replayed)
	_, err = Consume(ctx, conn, ref, "tool-result-2", 6)
	require.ErrorIs(t, err, ErrConflict)
	replay, err := Consume(ctx, conn, ref, "tool-result-1", 5)
	require.NoError(t, err)
	require.True(t, replay.Replayed)

	// Debt cleared (consumed) and the root terminal: the purge removes every
	// resume row.
	require.NoError(t, PurgeRoot(ctx, conn, ref.RootID))
	for _, table := range []string{"batch_resume_attempts", "batch_questions", "batch_answers", "batch_question_routes", "batch_resume_events"} {
		var rows int
		require.NoError(t, conn.QueryRowContext(ctx, "SELECT count(*) FROM "+table).Scan(&rows))
		require.Zero(t, rows, table)
	}
	work, err := ListWork(ctx, conn, ref.RootID)
	require.NoError(t, err)
	require.Empty(t, work)

	// A missing root is refused without any write.
	require.ErrorIs(t, PurgeRoot(ctx, conn, "no-such-root"), ErrValidation)
}

func TestAnswerReceiptCasPurgeRefusesLiveAndAllowsTerminal(t *testing.T) {
	conn, ctx, ref, _ := resumeFixture(t)
	// Live (pending) root with a fully consumed question is still refused.
	_, err := Accept(ctx, conn, acceptInput(ref, "8080", "answerer"))
	require.NoError(t, err)
	_, err = Consume(ctx, conn, ref, "tool-result-1", 5)
	require.NoError(t, err)
	require.ErrorIs(t, PurgeRoot(ctx, conn, ref.RootID), ErrNotTerminal)
	var rows int
	require.NoError(t, conn.QueryRowContext(ctx,
		"SELECT count(*) FROM batch_questions WHERE root_id='root1'").Scan(&rows))
	require.Equal(t, 1, rows, "live-root purge must delete nothing")

	// Once the root row is terminal the same purge succeeds.
	_, err = conn.ExecContext(ctx,
		"UPDATE batch_nodes SET state='completed' WHERE node_id='root1'")
	require.NoError(t, err)
	require.NoError(t, PurgeRoot(ctx, conn, ref.RootID))
	require.NoError(t, conn.QueryRowContext(ctx,
		"SELECT count(*) FROM batch_questions WHERE root_id='root1'").Scan(&rows))
	require.Zero(t, rows, "terminal-root purge removes the questions")
}

func TestAnswerReceiptCasConsumeFKRequiresRealMessage(t *testing.T) {
	conn, ctx, ref, _ := resumeFixture(t)
	_, err := Accept(ctx, conn, acceptInput(ref, "8080", "answerer"))
	require.NoError(t, err)
	// A receipt naming a message outside the messages table is refused by
	// the consume validation before any write (the FK to messages would also
	// hold it, but the existence check fires first).
	_, err = Consume(ctx, conn, ref, "no-such-message", 5)
	require.Error(t, err, "consumed_message_id must reference a real message")
	var consumed int
	require.NoError(t, conn.QueryRowContext(ctx,
		"SELECT count(*) FROM batch_answers WHERE consumed_message_id IS NOT NULL").Scan(&consumed))
	require.Zero(t, consumed, "a rejected consume writes nothing")
}

// TestAnswerReceiptReplayAfterRouteReassignment pins the fence order: the
// committed-answer replay classification runs BEFORE the current assigned-
// principal fence, so the ORIGINAL actor's retry still returns the original
// receipt after the question has been reassigned to a new principal, while
// the new (current) principal and any other wrong actor get no disclosure.
func TestAnswerReceiptReplayAfterRouteReassignment(t *testing.T) {
	conn, ctx, ref, _ := resumeFixture(t)
	r1, err := Accept(ctx, conn, acceptInput(ref, "8080", "answerer"))
	require.NoError(t, err)

	// Route reassignment: a second immutable assignment row at route
	// revision 2 for a NEW principal, and the question's current revision
	// moves with it (the later ROUTE lane writes exactly this pair).
	_, err = conn.ExecContext(ctx, `INSERT INTO batch_question_routes
		(root_id, node_id, logical_token, question_seq, route_revision, principal_kind, principal_id, route_reason)
		VALUES (?, ?, ?, ?, 2, 'human', 'new-principal', 'reassigned')`,
		ref.RootID, ref.NodeID, ref.Token, ref.Sequence)
	require.NoError(t, err)
	_, err = conn.ExecContext(ctx,
		"UPDATE batch_questions SET route_revision=2 WHERE root_id=? AND question_seq=?",
		ref.RootID, ref.Sequence)
	require.NoError(t, err)

	// Original actor, same bytes, stale observed route revision: the replay
	// succeeds with the ORIGINAL receipt despite no longer being assigned.
	r2, err := Accept(ctx, conn, acceptInput(ref, "8080", "answerer"))
	require.NoError(t, err, "original-actor replay must succeed after route reassignment")
	require.True(t, r2.Replayed)
	require.Equal(t, r1.AcceptedAt, r2.AcceptedAt)
	require.Equal(t, r1.AcceptedRevision, r2.AcceptedRevision)

	// The new assigned principal (current route matches) still gets no
	// disclosure of the committed payload: only the original actor replays.
	_, err = Accept(ctx, conn, acceptInput(ref, "8080", "new-principal"))
	require.ErrorIs(t, err, ErrNotOriginalActor)
	_, err = Accept(ctx, conn, acceptInput(ref, "9999", "new-principal"))
	require.ErrorIs(t, err, ErrNotOriginalActor)

	// Nothing extra was written by any rejected path.
	var answers int
	require.NoError(t, conn.QueryRowContext(ctx,
		"SELECT count(*) FROM batch_answers WHERE root_id=?", ref.RootID).Scan(&answers))
	require.Equal(t, 1, answers)
}

// TestAnswerReceiptConsumeValidatesChildHistory pins the exact child-history
// validation of the consume receipt: exists, same question child session,
// tool-result role, and the exact stored answer bytes for the question's
// tool call — plus the positive consume.
func TestAnswerReceiptConsumeValidatesChildHistory(t *testing.T) {
	conn, ctx, ref, _ := resumeFixture(t)
	_, err := Accept(ctx, conn, acceptInput(ref, "8080", "answerer"))
	require.NoError(t, err)

	// Positive consume: the fixture's tool-result message carries exactly
	// "8080" for call-1 in the child session.
	done, err := Consume(ctx, conn, ref, "tool-result-1", 5)
	require.NoError(t, err)
	require.False(t, done.Replayed)

	// Wrong payload on a fresh question: content differs from the stored
	// answer bytes.
	seedNode(t, ctx, conn, "node-cv")
	ref2 := publishAsk(t, ctx, conn, "node-cv", "call-cv", 0)
	_, err = Accept(ctx, conn, acceptInput(ref2, "7777", "answerer"))
	require.NoError(t, err)
	seedToolResultMessage(t, ctx, conn, "tool-result-cv-wrong", "call-cv", "9999")
	_, err = Consume(ctx, conn, ref2, "tool-result-cv-wrong", 6)
	require.ErrorIs(t, err, ErrConflict, "a tool result without the exact answer bytes must be refused")

	// Wrong role: the message exists in the child session but is not a
	// tool result.
	seedToolResultMessage(t, ctx, conn, "tool-result-cv-right", "call-cv", "7777")
	_, err = db.New(conn).CreateMessage(ctx, db.CreateMessageParams{
		ID: "not-a-tool-result", SessionID: "child", Role: "assistant",
		Parts: `[{"type":"tool_result","data":{"tool_call_id":"call-cv","content":"7777"}}]`,
	})
	require.NoError(t, err)
	_, err = Consume(ctx, conn, ref2, "not-a-tool-result", 7)
	require.ErrorIs(t, err, ErrConflict, "non-tool-result role must be refused")

	// Wrong child session: valid tool result for the right call but in the
	// owner's session, not the question's child session.
	_, err = db.New(conn).CreateMessage(ctx, db.CreateMessageParams{
		ID: "wrong-child", SessionID: "owner", Role: "tool",
		Parts: `[{"type":"tool_result","data":{"tool_call_id":"call-cv","content":"7777"}}]`,
	})
	require.NoError(t, err)
	_, err = Consume(ctx, conn, ref2, "wrong-child", 8)
	require.ErrorIs(t, err, ErrConflict, "a tool result outside the question's child session must be refused")

	// Positive consume with the exact payload.
	_, err = Consume(ctx, conn, ref2, "tool-result-cv-right", 9)
	require.NoError(t, err)

	// Nothing was consumed by any rejected receipt.
	var consumed int
	require.NoError(t, conn.QueryRowContext(ctx,
		"SELECT count(*) FROM batch_answers WHERE consumed_message_id IS NOT NULL").Scan(&consumed))
	require.Equal(t, 2, consumed, "exactly the two positive consumes")
}

// TestAnswerReceiptRevisionEqualsA1LedgerRevision pins that A1's persisted
// accepted_revision is exactly the revision of the appended A1 work event —
// computed by the store, all in one transaction — not a caller-supplied
// value.
func TestAnswerReceiptRevisionEqualsA1LedgerRevision(t *testing.T) {
	conn, ctx, ref, _ := resumeFixture(t)
	in := acceptInput(ref, "8080", "answerer")
	in.AcceptedRevision = 12345 // caller input must NOT reach the row
	r, err := Accept(ctx, conn, in)
	require.NoError(t, err)
	var answerRev, eventRev int64
	require.NoError(t, conn.QueryRowContext(ctx,
		"SELECT accepted_revision FROM batch_answers WHERE root_id=? AND question_seq=?",
		ref.RootID, ref.Sequence).Scan(&answerRev))
	require.NoError(t, conn.QueryRowContext(ctx,
		"SELECT revision FROM batch_resume_events WHERE root_id=? AND kind='answer_accepted'",
		ref.RootID).Scan(&eventRev))
	require.NotEqual(t, int64(12345), answerRev, "caller-supplied revision must not be persisted")
	require.Equal(t, eventRev, answerRev, "persisted accepted_revision must equal the A1 event revision")
	require.Equal(t, eventRev, r.AcceptedRevision)
}

// TestAnswerReceiptConsumeRevisionEqualsLedgerRevision pins that C's
// persisted consumed_revision is exactly the revision of the appended
// answer_consumed work event — computed by the store in the same
// transaction — never the caller-supplied value.
func TestAnswerReceiptConsumeRevisionEqualsLedgerRevision(t *testing.T) {
	conn, ctx, ref, _ := resumeFixture(t)
	_, err := Accept(ctx, conn, acceptInput(ref, "8080", "answerer"))
	require.NoError(t, err)
	bogus := int64(424242) // caller input must NOT reach the row
	_, err = Consume(ctx, conn, ref, "tool-result-1", bogus)
	require.NoError(t, err)
	var consumedRev, eventRev int64
	require.NoError(t, conn.QueryRowContext(ctx,
		"SELECT consumed_revision FROM batch_answers WHERE root_id=? AND question_seq=?",
		ref.RootID, ref.Sequence).Scan(&consumedRev))
	require.NoError(t, conn.QueryRowContext(ctx,
		"SELECT revision FROM batch_resume_events WHERE root_id=? AND kind='answer_consumed'",
		ref.RootID).Scan(&eventRev))
	require.NotEqual(t, bogus, consumedRev, "caller-supplied revision must not be persisted")
	require.Equal(t, eventRev, consumedRev, "persisted consumed_revision must equal the answer_consumed event revision")
}

// TestAnswerReceiptConsumeLedgerCollisionRollsBack pins that a work-ledger
// ErrConflict during consume aborts the whole transaction: no receipt, no
// phase change, no answer_consumed event.
func TestAnswerReceiptConsumeLedgerCollisionRollsBack(t *testing.T) {
	conn, ctx, ref, _ := resumeFixture(t)
	_, err := Accept(ctx, conn, acceptInput(ref, "8080", "answerer"))
	require.NoError(t, err)
	// Pre-occupy the answer_consumed dedupe key with a mismatching event.
	refText := questionRefText(ref)
	_, err = db.New(conn).InsertBatchResumeEvent(ctx, db.InsertBatchResumeEventParams{
		RootID: ref.RootID, OwnerSessionID: "owner", Revision: 999,
		Kind: "answer_accepted", QuestionRef: refText,
		DedupeKey: eventKey("answer_consumed", ref), CreatedAt: 1,
	})
	require.NoError(t, err)
	_, err = Consume(ctx, conn, ref, "tool-result-1", 5)
	require.ErrorIs(t, err, ErrConflict)
	var consumed int
	require.NoError(t, conn.QueryRowContext(ctx,
		"SELECT count(*) FROM batch_answers WHERE consumed_message_id IS NOT NULL").Scan(&consumed))
	require.Zero(t, consumed, "failed consume must roll back the whole transaction")
}

// fixtureAsk reproduces the exact ask the shared fixture published, for
// PublishTx-vs-wrapper parity checks.
func fixtureAsk(ref QuestionRef) Ask {
	return Ask{
		RootID: "root1", NodeID: "root1", OwnerSessionID: "owner", Token: 1, AttemptOrdinal: 1,
		ChildSessionID: "child", AssistantMessageID: "assistant-1", ToolCallID: "call-1",
		CallPosition: 0, QuestionText: "Which port?", RouteRevision: 1,
		RoutePrincipalKind: "human", RoutePrincipalID: "answerer", RouteReason: "initial",
		CreatedAt: 100, ExpiresAt: 0,
	}
}

// TestPublishTxWrapperParity pins that PublishTx produces byte-identical
// outcomes to the wrapper: an identical repeated ask replays with the same
// ref, a differing body for the same call is a hard conflict, and a fresh
// exact-frame publish elects the same sequence the wrapper would have.
func TestPublishTxWrapperParityReplayAndConflict(t *testing.T) {
	conn, ctx, ref, _ := resumeFixture(t)
	ask := fixtureAsk(ref)
	// Seed the second node BEFORE opening the tx: the fixture pool has one
	// connection, so seeding while the tx holds it would deadlock.
	seedNode(t, ctx, conn, "node5")
	seedAssistantCallMessage(t, ctx, conn, "assistant-call-h", "call-h", 0)
	// Fresh exact-frame publish on a second node: the wrapper Publish of the
	// same ask replays to the exact ref PublishTx elected.
	fresh := ask
	fresh.NodeID = "node5"
	fresh.AssistantMessageID = "assistant-call-h"
	fresh.ToolCallID = "call-h"
	tx, err := conn.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer tx.Rollback()
	q := db.New(tx)

	// Identical ask: replay, same ref, nothing written.
	res, err := PublishTx(ctx, q, ask)
	require.NoError(t, err)
	require.True(t, res.Replayed)
	require.Equal(t, ref, res.Ref)

	// Same call, different body: hard conflict.
	bad := ask
	bad.QuestionText = "Which host?"
	_, err = PublishTx(ctx, q, bad)
	require.ErrorIs(t, err, ErrConflict)

	// Fresh exact-frame publish inside the tx elects the next sequence.
	elected, err := PublishTx(ctx, q, fresh)
	require.NoError(t, err)
	require.False(t, elected.Replayed)
	require.NoError(t, tx.Commit())
	wrapper, err := Publish(ctx, conn, fresh)
	require.NoError(t, err)
	require.True(t, wrapper.Replayed)
	require.Equal(t, elected.Ref, wrapper.Ref)
}

// TestConsumeTxStaleRouteWrongRefsAndReplay pins the exact-frame consume
// fence: a route revision mismatch fails BEFORE any write (no work event, no
// receipt), wrong root/node identities never reach another question's
// receipt, an exact replay succeeds regardless of the observed route
// revision, and a different message identity is a conflict.
func TestConsumeTxStaleRouteWrongRefsAndReplay(t *testing.T) {
	conn, ctx, ref, dir := resumeFixture(t)
	_, err := Accept(ctx, conn, acceptInput(ref, "8080", "answerer"))
	require.NoError(t, err)

	tx, err := conn.BeginTx(ctx, nil)
	require.NoError(t, err)
	q := db.New(tx)

	// Stale route revision: refused before any write.
	_, err = ConsumeTx(ctx, q, ref, 2, "tool-result-1")
	require.ErrorIs(t, err, ErrRouteStale)
	var events int
	require.NoError(t, tx.QueryRowContext(ctx,
		"SELECT count(*) FROM batch_resume_events WHERE kind='answer_consumed'").Scan(&events))
	require.Zero(t, events, "stale-route consume must write nothing")
	var consumed int
	require.NoError(t, tx.QueryRowContext(ctx,
		"SELECT count(*) FROM batch_answers WHERE consumed_message_id IS NOT NULL").Scan(&consumed))
	require.Zero(t, consumed)

	// Wrong root / wrong node identities never reach the receipt.
	wrongRoot := ref
	wrongRoot.RootID = "rootX"
	_, err = ConsumeTx(ctx, q, wrongRoot, 1, "tool-result-1")
	require.ErrorIs(t, err, ErrUnknownQuestion)
	wrongNode := ref
	wrongNode.NodeID = "nodeX"
	_, err = ConsumeTx(ctx, q, wrongNode, 1, "tool-result-1")
	require.ErrorIs(t, err, ErrUnknownQuestion)

	// The exact-frame consume commits CAS + event + phase in the caller's tx.
	done, err := ConsumeTx(ctx, q, ref, 1, "tool-result-1")
	require.NoError(t, err)
	require.False(t, done.Replayed)
	require.NoError(t, tx.Commit())

	other := secondWriterConn(t, dir)
	q2 := db.New(other)
	// Exact replay precedes the route fence: stale observed revision still
	// replays the recorded receipt.
	replay, err := ConsumeTx(ctx, q2, ref, 99, "tool-result-1")
	require.NoError(t, err)
	require.True(t, replay.Replayed)
	// Conflicting identity fails.
	_, err = ConsumeTx(ctx, q2, ref, 1, "tool-result-2")
	require.ErrorIs(t, err, ErrConflict)

	// The wrapper keeps its semantics: same-message replay, no route input.
	wrapped, err := Consume(ctx, conn, ref, "tool-result-1", 5)
	require.NoError(t, err)
	require.True(t, wrapped.Replayed)
}

// TestAcceptTxMatchesWrapperClassification pins the RE move (task #411 part
// A): AcceptTx — the transactional core moved out of Accept into
// answer_exact.go — classifies exactly like the wrapper for a fresh write
// committed in the caller's own transaction, an authenticated replay, a
// different-byte conflict, and the new-write fences, and validates before
// anything else.
func TestAcceptTxMatchesWrapperClassification(t *testing.T) {
	conn, ctx, ref, _ := resumeFixture(t)

	tx, err := conn.BeginTx(ctx, nil)
	require.NoError(t, err)
	r1, err := AcceptTx(ctx, db.New(tx), acceptInput(ref, "8080", "answerer"))
	require.NoError(t, err)
	require.False(t, r1.Replayed)
	require.NoError(t, tx.Commit())

	// The wrapper replays the receipt AcceptTx committed: identical identity.
	r2, err := Accept(ctx, conn, acceptInput(ref, "8080", "answerer"))
	require.NoError(t, err)
	require.True(t, r2.Replayed)
	require.Equal(t, r1.AcceptedAt, r2.AcceptedAt)
	require.Equal(t, r1.AcceptedRevision, r2.AcceptedRevision)

	// Different bytes: conflict, classified inside the caller's transaction.
	tx, err = conn.BeginTx(ctx, nil)
	require.NoError(t, err)
	_, err = AcceptTx(ctx, db.New(tx), acceptInput(ref, "9090", "answerer"))
	require.ErrorIs(t, err, ErrConflict)
	require.NoError(t, tx.Rollback())

	// Validation runs before anything else, wrapper or core.
	bad := acceptInput(ref, "8080", "answerer")
	bad.Ref.Sequence = 0
	_, err = AcceptTx(ctx, db.New(conn), bad)
	require.ErrorIs(t, err, ErrValidation)
	blank := acceptInput(ref, "  ", "answerer")
	_, err = AcceptTx(ctx, db.New(conn), blank)
	require.ErrorIs(t, err, ErrValidation)

	// New-write fences on a fresh question: stale route and expiry.
	seedNode(t, ctx, conn, "node4")
	stale := acceptInput(publishAsk(t, ctx, conn, "node4", "call-g", 0), "8080", "answerer")
	stale.RouteRevision = 2
	_, err = AcceptTx(ctx, db.New(conn), stale)
	require.ErrorIs(t, err, ErrRouteStale)
	seedNode(t, ctx, conn, "node2")
	_, err = AcceptTx(ctx, db.New(conn), acceptInput(publishAsk(t, ctx, conn, "node2", "call-e", 150), "8080", "answerer"))
	require.ErrorIs(t, err, ErrExpired)

	// Unknown ref.
	unknown := acceptInput(ref, "8080", "answerer")
	unknown.Ref.NodeID = "nodeX"
	_, err = AcceptTx(ctx, db.New(conn), unknown)
	require.ErrorIs(t, err, ErrUnknownQuestion)
}

// TestAcceptWrapperValidatesBeforeBeginTx pins S (round 2): the shared A1
// validation runs in the Accept wrapper BEFORE any transaction is opened, so
// a malformed request returns ErrValidation even on a CLOSED database handle
// (never a driver BeginTx error), identical to the fused AcceptTx path.
func TestAcceptWrapperValidatesBeforeBeginTx(t *testing.T) {
	_, ctx, ref, _ := resumeFixture(t)
	closed, err := sql.Open("sqlite", "file:test?mode=memory")
	require.NoError(t, err)
	require.NoError(t, closed.Close())
	bad := acceptInput(ref, "8080", "answerer")
	bad.Ref.Sequence = 0
	_, err = Accept(ctx, closed, bad)
	require.ErrorIs(t, err, ErrValidation, "malformed input fails before BeginTx on a closed handle")
}
