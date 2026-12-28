package wsapi

// R12-EF fix F2: the batch rerun (BatchRerunReconcile) must run the
// session_notices half of the legacy truncation too -- a delivered notice
// whose message landed in the deleted tail is re-pended for the new branch,
// and a wake_failed marker of the deleted branch is voided instead of
// re-pended. Driven through the REAL handleRerunMessage: real App, real DB,
// real truncation transaction; only the replacement turn is the usual mock
// coordinator (p630's cancellableHoldCoordinator).

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/PHPCraftdream/rush/internal/session"
	"github.com/PHPCraftdream/rush/internal/store/message"
	"github.com/stretchr/testify/require"
)

// TestHandleRerunMessage_BatchRependsSessionNotices reruns from the target
// user message while a delivered bg_shell_done completion and a delivered
// wake_failed marker both name the tail message the rerun deletes.
//
// REVERT CHECK (F2): remove the RependSessionNoticesByMessageIDs /
// VoidWakeFailedNoticesByMessageIDs statements from BatchRerunReconcile
// (internal/session/batch_history_rerun.go). The first failing assertion is
// the bg_shell_done delivery check: the notice stays delivery='done' with a
// dead message reference, so the new branch never re-delivers the completion
// -- exactly review finding F2.
func TestHandleRerunMessage_BatchRependsSessionNotices(t *testing.T) {
	f := newRerunHandlerFx(t, "batch-rerun-notices")
	ctx := t.Context()
	ownerDB := rerunOwnerDB(t, f, f.sessionID)

	seedDelivered := func(kind, text string) int64 {
		t.Helper()
		now := time.Now().Unix()
		var id int64
		attempts, reacted := 0, 0
		if kind == session.NoticeKindBGShellDone {
			attempts, reacted = 2, 1
		}
		require.NoError(t, ownerDB.QueryRowContext(ctx,
			`INSERT INTO session_notices (owner, kind, text, wake, delivery, wake_attempts, reacted, job_tool_call_id, notice_message_id, created_at, updated_at)
VALUES (?, ?, ?, 1, 'done', ?, ?, NULL, ?, ?, ?) RETURNING id`,
			f.sessionID, kind, text, attempts, reacted, f.tail.ID, now, now).Scan(&id))
		return id
	}
	bgID := seedDelivered(session.NoticeKindBGShellDone, "bg shell finished")
	wfID := seedDelivered(session.NoticeKindWakeFailed, "wake failed in the deleted branch")

	// Establish a non-default baseline so the re-pend reset assertion has a
	// literal, independent oracle before the handler runs.
	var baselineAttempts, baselineReacted int64
	require.NoError(t, ownerDB.QueryRowContext(ctx,
		`SELECT wake_attempts, reacted FROM session_notices WHERE id = ?`, bgID).
		Scan(&baselineAttempts, &baselineReacted))
	require.EqualValues(t, 2, baselineAttempts)
	require.EqualValues(t, 1, baselineReacted)

	// The batch reconcile path is unconditional; the app itself was built
	// with the plain install so this test stays independent of the runtime
	// install.
	mockCoord := &cancellableHoldCoordinator{}
	f.a.AgentCoordinator = mockCoord

	env := f.run(t)
	require.Equal(t, EventResponse, env.Type, "the batch rerun commits and replies ok")

	var delivery string
	var wakeAttempts, reacted int64
	require.NoError(t, ownerDB.QueryRowContext(ctx,
		`SELECT delivery, wake_attempts, reacted FROM session_notices WHERE id = ?`, bgID).
		Scan(&delivery, &wakeAttempts, &reacted))
	require.Equal(t, "pending", delivery, "the delivered completion notice of the deleted tail is re-pended for the new branch (F2)")
	require.Zero(t, wakeAttempts, "the re-pend resets the attempt counters")
	require.Zero(t, reacted, "the re-pend resets the reacted marker")

	require.NoError(t, ownerDB.QueryRowContext(ctx,
		`SELECT delivery FROM session_notices WHERE id = ?`, wfID).Scan(&delivery))
	require.Equal(t, "void", delivery, "a wake_failed marker of the deleted branch is voided, not re-pended")
}

// The agent.Coordinator contract carries BatchRerunStopVoided; these test
// doubles never reach the post-rerun stop, so the method is a no-op.

func (*attachmentsLifecycleCoordinator) BatchRerunStopVoided(context.Context, string, []session.BatchRerunVoidedNode) {
}

func (*blockingCoordinator) BatchRerunStopVoided(context.Context, string, []session.BatchRerunVoidedNode) {
}

func (*cancellableHoldCoordinator) BatchRerunStopVoided(context.Context, string, []session.BatchRerunVoidedNode) {
}

func (*compactingErrorCoordinator) BatchRerunStopVoided(context.Context, string, []session.BatchRerunVoidedNode) {
}

func (*compactingSuccessCoordinator) BatchRerunStopVoided(context.Context, string, []session.BatchRerunVoidedNode) {
}

func (*concurrentWriterFailureCoordinator) BatchRerunStopVoided(context.Context, string, []session.BatchRerunVoidedNode) {
}

func (*earlyReturnCoordinator) BatchRerunStopVoided(context.Context, string, []session.BatchRerunVoidedNode) {
}

func (*effortCaptureCoordinator) BatchRerunStopVoided(context.Context, string, []session.BatchRerunVoidedNode) {
}

func (*fakeAlwaysBusyCoordinator) BatchRerunStopVoided(context.Context, string, []session.BatchRerunVoidedNode) {
}

func (*fakeIsSessionBusyCoordinator) BatchRerunStopVoided(context.Context, string, []session.BatchRerunVoidedNode) {
}

func (*handoffOnlyErrorCoordinator) BatchRerunStopVoided(context.Context, string, []session.BatchRerunVoidedNode) {
}

func (*mailboxLikeCoordinator) BatchRerunStopVoided(context.Context, string, []session.BatchRerunVoidedNode) {
}

func (*mockAgentCoordinator) BatchRerunStopVoided(context.Context, string, []session.BatchRerunVoidedNode) {
}

func (*orderedHoldCoordinator) BatchRerunStopVoided(context.Context, string, []session.BatchRerunVoidedNode) {
}

func (*postHandoffPanicCoordinator) BatchRerunStopVoided(context.Context, string, []session.BatchRerunVoidedNode) {
}

func (*promptThenErrorCoordinator) BatchRerunStopVoided(context.Context, string, []session.BatchRerunVoidedNode) {
}

// TestHandleRerunMessage_PromptRecreatedDespiteEarlierIdenticalPrompt
// reproduces the review's exact scenario: history [U1 "continue", A1,
// U2 "continue", A2], rerun U2, the replacement turn fails before
// createUserMessage. An earlier identical "continue" must NOT suppress
// the recreate.
//
// Revert-check: restore the text-scan promptExists condition and this
// test fails with 1 user message instead of 2.
func TestHandleRerunMessage_PromptRecreatedDespiteEarlierIdenticalPrompt(t *testing.T) {
	// Cannot use t.Parallel() because newAttachmentsTestApp calls t.Setenv.
	workingDir := t.TempDir()
	dataDir := t.TempDir()
	a := newAttachmentsTestApp(t, workingDir, dataDir)
	sess, err := a.Sessions.Create(t.Context(), "test-644-prompt-collision")
	require.NoError(t, err)
	sessionID := sess.ID
	ctx := t.Context()

	for _, m := range []message.CreateMessageParams{
		{Role: message.User, Parts: []message.ContentPart{message.TextContent{Text: "continue"}}},
		{Role: message.Assistant, Parts: []message.ContentPart{message.TextContent{Text: "first reply"}}},
		{Role: message.User, Parts: []message.ContentPart{message.TextContent{Text: "continue"}}},
		{Role: message.Assistant, Parts: []message.ContentPart{message.TextContent{Text: "second reply"}}},
	} {
		created, err := a.Messages.Create(ctx, sessionID, m)
		require.NoError(t, err)
		if m.Role == message.Assistant {
			created.AddFinish(message.FinishReasonEndTurn, "", "")
			require.NoError(t, a.Messages.Update(ctx, created))
		}
	}

	msgs, err := a.Messages.List(ctx, sessionID)
	require.NoError(t, err)
	require.Len(t, msgs, 4)
	targetID := msgs[2].ID // U2, the second "continue"

	a.AgentCoordinator = &earlyReturnCoordinator{}

	hub := newHub()
	client := newClient(hub, nil)
	client.ResizeSendChan(10)
	payload, err := json.Marshal(RerunMessagePayload{SessionID: msgs[2].SessionID, MessageID: targetID})
	require.NoError(t, err)

	done := make(chan struct{})
	go func() {
		defer close(done)
		handleRerunMessage(ctx, a, client, WSMessage{ID: "req-1", Type: CmdRerunMessage, Payload: payload})
	}()

	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("rerun handler never returned — something blocked unboundedly")
	}

	env := decodeReply(t, client)
	require.Equal(t, EventError, env.Type)
	require.Contains(t, env.Error, "model resolution failed")

	msgs, err = a.Messages.List(ctx, sessionID)
	require.NoError(t, err)
	count := 0
	for _, m := range msgs {
		if m.Role == message.User && m.Content().Text == "continue" {
			count++
		}
	}
	require.Equal(t, 2, count,
		"the rerun target's prompt must be recreated even when an earlier identical prompt survives the tail delete")
	require.Len(t, msgs, 3,
		"final transcript must be [U1, A1, recreated U] — A2 and the original U2 deleted")
}
