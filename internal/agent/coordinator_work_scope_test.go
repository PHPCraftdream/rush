// refreshSubAgentCompletion's "no final text" wording (doc sec.3.8, step 6,
// "Итог делегации"): a child whose last finished turn produced no text at
// all (only reasoning and/or tool calls) must not resurface the stale text
// captured when the delegation was parked.
package agent

import (
	"context"
	"testing"
	"time"

	"charm.land/fantasy"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/batch/batchexec/batchdispatch"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/batch/batchexec/childagent/state"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/batch/batchmeta"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/policy/toolwrap"
	"github.com/PHPCraftdream/rush/internal/session/jobbatch"
	"github.com/PHPCraftdream/rush/internal/store/message"
	"github.com/stretchr/testify/require"
)

// writeParkedChildTurnNoText mirrors work_ledger_delegation_test.go's
// writeParkedChildTurn, but the finished assistant message carries a tool
// call and no text content at all -- the exact shape refreshSubAgentCompletion
// must special-case.
func writeParkedChildTurnNoText(t *testing.T, env fakeEnv, sessionID string, reason message.FinishReason) {
	t.Helper()
	row, err := env.messages.Create(t.Context(), sessionID, message.CreateMessageParams{
		Role: message.Assistant,
		Parts: []message.ContentPart{
			message.ToolCall{ID: "tc-1", Name: "bash", Input: `{"command":"echo hi"}`, Finished: true},
		},
	})
	require.NoError(t, err)
	row.AddFinish(reason, "", "")
	require.NoError(t, env.messages.Update(t.Context(), row))
}

// TestRefreshSubAgentCompletion_NoFinalTextUsesFixedWording pins doc
// sec.3.8: the parent gets "завершено без итогового ответа" instead of the
// text captured when the delegation was parked (arm time), when the
// child's last finished turn has no text at all.
func TestRefreshSubAgentCompletion_NoFinalTextUsesFixedWording(t *testing.T) {
	t.Parallel()
	env := testEnv(t)
	child, err := env.sessions.Create(t.Context(), "no-final-text child")
	require.NoError(t, err)
	writeParkedChildTurnNoText(t, env, child.ID, message.FinishReasonEndTurn)

	coord := newBatchRuntimeCoordinator()
	coord.messages = env.messages

	captured := batchdispatch.AsyncCompletion{Content: "child yielded: gate still running", ToolCallID: "parent-call"}
	got := coord.refreshSubAgentCompletion(child.ID, captured)

	require.Equal(t, "завершено без итогового ответа", got.Content)
	require.NotContains(t, got.Content, "gate still running", "the stale arm-time text must never resurface")
	require.False(t, got.IsError, "an end_turn finish is not an error, even with no text")
}

// TestRefreshSubAgentCompletion_TextStillWins is the control: a child whose
// last finished turn DOES have text keeps using that text, unaffected by
// the no-text special case above.
func TestRefreshSubAgentCompletion_TextStillWins(t *testing.T) {
	t.Parallel()
	env := testEnv(t)
	child, err := env.sessions.Create(t.Context(), "final-text child")
	require.NoError(t, err)
	writeParkedChildTurn(t, env, child.ID, "the real final answer", message.FinishReasonEndTurn)

	coord := newBatchRuntimeCoordinator()
	coord.messages = env.messages

	got := coord.refreshSubAgentCompletion(child.ID, batchdispatch.AsyncCompletion{Content: "stale"})
	require.Equal(t, "the real final answer", got.Content)
}

// stopCancelReactionStub is the registered child driver whose Cancel persists
// the reaction-stop finish -- a finished assistant message with
// FinishReasonCanceled carrying whatever partial text the turn produced, or
// none -- into the same store the outcome refresh reads. Cancel is
// synchronous on the caller's goroutine: no sleeps, no waits.
type stopCancelReactionStub struct {
	controlStubAgent
	env        fakeEnv
	child      string
	text       string
	persistErr error
}

func (s *stopCancelReactionStub) Cancel(sessionID string) {
	s.controlStubAgent.Cancel(sessionID)
	if sessionID != s.child {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	parts := []message.ContentPart{}
	if s.text != "" {
		parts = append(parts, message.TextContent{Text: s.text})
	}
	parts = append(parts, message.ToolCall{ID: "tc-stop-cancel", Name: "bash", Input: `{"command":"echo hi"}`, Finished: true})
	row, err := s.env.messages.Create(ctx, sessionID, message.CreateMessageParams{Role: message.Assistant, Parts: parts})
	if err != nil {
		s.persistErr = err
		return
	}
	row.AddFinish(message.FinishReasonCanceled, "User canceled request", "")
	if err := s.env.messages.Update(ctx, row); err != nil {
		s.persistErr = err
	}
}

func runStopCancelChild(t *testing.T, env fakeEnv, coord *coordinator, parentID, childID, partial string) *stopCancelReactionStub {
	t.Helper()
	stub := &stopCancelReactionStub{env: env, child: childID, text: partial}
	stub.setBusy(true)
	coord.subAgentDrivers.Register(childID, toolwrap.Driver{Agent: stub, ParentSessionID: parentID})
	seedControlDelegation(t, env, coord, parentID, childID)
	t.Cleanup(func() { releaseDelegation(t, env.conn, parentID, childID, "cancelled") })
	return stub
}

const stopCancelCaptured = "child yielded: gate still running"

// TestStopAgentCanceledFinishRefreshesOutcome pins the refresh fold: after
// stop_agent cancels the child's generation and the cancel persists the
// durable FinishReasonCanceled reaction, refreshSubAgentCompletion carries
// the typed Cancelled with the child's ACTUAL canceled text (partial or
// empty) -- never the stale arm-time capture, never the completed-sounding
// no-final-text notice, never a completed classification.
//
// Mutation killed: replacing the FinishReasonCanceled comparison in
// refreshSubAgentCompletion (message.FinishReason("never")) makes Cancelled
// fall away and the empty final fall through to subAgentNoFinalTextText with
// IsError=false -- a completed-looking delegation with the no-answer fallback.
func TestStopAgentCanceledFinishRefreshesOutcome(t *testing.T) {
	t.Run("partial output", func(t *testing.T) {
		coord, env := newControlCoordinator(t)
		parent, child := controlChild(t, env, "stop-cancel")
		partial := "checked 2 of 5 checks before the stop"
		stub := runStopCancelChild(t, env, coord, parent, child, partial)
		ctx := t.Context()

		text, err := coord.StopAgent(ctx, parent, child)
		require.NoError(t, err)
		require.Contains(t, text, "Sub-agent session "+child+" stopped")
		require.Contains(t, stub.cancelled, child)
		require.NoError(t, stub.persistErr)

		got := coord.refreshSubAgentCompletion(child, batchdispatch.AsyncCompletion{Content: stopCancelCaptured, ToolCallID: "parent-call"})
		require.Equal(t, partial, got.Content, "the canceled turn's actual partial text is retained")
		require.True(t, got.Cancelled, "the FinishReasonCanceled finish must carry the typed cancellation")
		require.False(t, got.IsError, "a cancellation is typed cancelled, not failed")
		require.NotContains(t, got.Content, "gate still running")
	})

	t.Run("no output", func(t *testing.T) {
		coord, env := newControlCoordinator(t)
		parent, child := controlChild(t, env, "stop-cancel-empty")
		stub := runStopCancelChild(t, env, coord, parent, child, "")
		ctx := t.Context()

		text, err := coord.StopAgent(ctx, parent, child)
		require.NoError(t, err)
		require.Contains(t, text, "stopped")
		require.NoError(t, stub.persistErr)

		got := coord.refreshSubAgentCompletion(child, batchdispatch.AsyncCompletion{Content: stopCancelCaptured, ToolCallID: "parent-call"})
		require.Empty(t, got.Content, "an empty canceled final stays empty")
		require.True(t, got.Cancelled)
		require.False(t, got.IsError)
		require.NotContains(t, got.Content, "gate still running")
		require.NotContains(t, got.Content, subAgentNoFinalTextText)
	})
}

// TestStopAgentCanceledFinishSettlesCancelled runs the real settlement chain
// over the existing fake Turn fixture: the turn's done gate stays closed
// until AFTER coord.StopAgent returned (the driver cancel has persisted the
// canceled reaction), then the executor's watch settles through the real
// pscRefreshedTurnResult (real refreshSubAgentCompletion over the real
// store) into the real ScopeResult projection.
func TestStopAgentCanceledFinishSettlesCancelled(t *testing.T) {
	for _, tc := range []struct {
		name    string
		partial string
	}{
		{"partial output", "checked 2 of 5 checks before the stop"},
		{"no output", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			coord, env := newControlCoordinator(t)
			parent, child := controlChild(t, env, "stop-cancel-settle")
			stub := runStopCancelChild(t, env, coord, parent, child, tc.partial)
			ctx := t.Context()

			facts := pscChildReactionFacts{
				outcome: func(_ context.Context, childSessionID string, initial batchdispatch.AsyncCompletion) (batchdispatch.AsyncCompletion, bool) {
					return coord.refreshSubAgentCompletion(childSessionID, initial), true
				},
			}
			req := batchAgentRunRequest{SessionID: parent, ChildSessionID: child, ToolCallID: "call-agent", Tool: "agent"}
			// The captured initial turn: partial output (or none), err nil --
			// the clean-turn shape a stop races.
			done := make(chan struct{})
			exit := make(chan struct{})
			turn := &pscFakeTurn{done: done, exit: exit, resp: fantasy.NewTextResponse(tc.partial)}
			e := &batchAgentExecution{
				nodeID: "n1", rootID: "r1",
				deps:       batchAgentDeps{Descendants: pscTerminalDescendants{}, ChildFacts: facts},
				req:        req,
				scope:      newBatchAgentScope(),
				driverDone: exit, watcherDone: make(chan struct{}), finished: make(chan struct{}),
			}
			reports := make(chan jobbatch.Result, 1)
			go func() { e.watch(context.Background(), turn, func(r jobbatch.Result) { reports <- r }) }()

			// stop_agent cancels the child's generation and persists the
			// canceled reaction; only then does the fixture turn end.
			text, err := coord.StopAgent(ctx, parent, child)
			require.NoError(t, err)
			require.Contains(t, text, "stopped")
			require.NoError(t, stub.persistErr)
			close(done)
			close(exit)

			select {
			case r := <-reports:
				require.Equal(t, jobbatch.StateCancelled, r.State,
					"the refreshed typed cancellation settles the delegation cancelled")
				require.Equal(t, tc.partial, r.Summary,
					"the settled summary is the child's actual canceled output, not the arm-time capture")
				require.NotContains(t, r.Summary, "gate still running")
			case <-time.After(5 * time.Second):
				t.Fatalf("settlement report missing\n%s", batchAgentFailureReport(t))
			}
			require.NoError(t, jobbatch.Disposer(e).Dispose(context.Background()))
		})
	}
}

// TestStopAgentCanceledFinishNoticeRendersCancelled runs the real notice
// formatter over the real refresh output: the parent's completion notice
// reads cancelled with the retained output, never the completed fallback.
func TestStopAgentCanceledFinishNoticeRendersCancelled(t *testing.T) {
	coord, env := newControlCoordinator(t)
	parent, child := controlChild(t, env, "stop-cancel-notice")
	partial := "checked 2 of 5 checks before the stop"
	stub := runStopCancelChild(t, env, coord, parent, child, partial)
	ctx := t.Context()

	_, err := coord.StopAgent(ctx, parent, child)
	require.NoError(t, err)
	require.NoError(t, stub.persistErr)

	req := batchAgentRunRequest{SessionID: parent, ChildSessionID: child, ToolCallID: "call-agent", Tool: "agent"}
	facts := pscChildReactionFacts{
		outcome: func(_ context.Context, childSessionID string, initial batchdispatch.AsyncCompletion) (batchdispatch.AsyncCompletion, bool) {
			return coord.refreshSubAgentCompletion(childSessionID, initial), true
		},
	}
	refreshed, cancelled, ok := state.RefreshTurnResponse(facts, req, fantasy.NewTextResponse(stopCancelCaptured), nil)
	require.True(t, ok, "the refresh must replace the captured initial response")
	require.Equal(t, jobbatch.StateCancelled, cancelled.State)
	require.Equal(t, partial, refreshed.Content)
	require.False(t, refreshed.IsError)

	notice := batchmeta.FormatAsyncCompletion(batchdispatch.AsyncCompletion{
		ToolCallID: req.ToolCallID, ToolName: req.Tool, Content: refreshed.Content, Cancelled: cancelled.State == jobbatch.StateCancelled,
	})
	require.Contains(t, notice, "was cancelled")
	require.Contains(t, notice, partial)
	require.NotContains(t, notice, "gate still running")
}
