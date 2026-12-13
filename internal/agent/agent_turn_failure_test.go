package agent

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"charm.land/fantasy"

	"github.com/PHPCraftdream/rush/internal/agent/runtime/batch/batchexec/childagent"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/batch/batchexec/childagent/state"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/batch/batchmeta"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/contract/agentcall"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/exec/turnstep"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/policy/toolwrap"
	"github.com/PHPCraftdream/rush/internal/agent/tools"

	"github.com/PHPCraftdream/rush/internal/session"
	"github.com/PHPCraftdream/rush/internal/session/jobbatch"
	coresession "github.com/PHPCraftdream/rush/internal/session/service"
	"github.com/PHPCraftdream/rush/internal/store/db"
	"github.com/PHPCraftdream/rush/internal/store/message"
	"github.com/stretchr/testify/require"
)

func TestHandleStreamFailureCreatesResultWhenOnlyEarlierReusedIDExists(t *testing.T) {
	const (
		sessionID = "failure-reused-tool-result"
		reusedID  = "reused-call"
	)
	f := newRetryFixture(t, sessionID)

	_, err := f.svc.Create(context.Background(), sessionID, message.CreateMessageParams{
		Role:  message.Assistant,
		Parts: []message.ContentPart{message.ToolCall{ID: reusedID, Name: "prior-tool", Finished: true}},
	})
	require.NoError(t, err)
	_, err = f.svc.Create(context.Background(), sessionID, message.CreateMessageParams{
		Role:  message.Tool,
		Parts: []message.ContentPart{message.ToolResult{ToolCallID: reusedID, Content: "stale result"}},
	})
	require.NoError(t, err)

	current := f.beginStep(t)
	current.AddToolCall(message.ToolCall{ID: reusedID, Name: "current-tool", Finished: true})
	require.NoError(t, f.svc.Update(context.Background(), *current))
	f.ts.smartModel.ModelCfg.Provider = "test"

	_, _, _, err = f.ts.handleStreamFailure(nil, errors.New("stream failed"), false)
	require.Error(t, err)

	msgs, err := f.svc.List(context.Background(), sessionID)
	require.NoError(t, err)
	currentIndex := -1
	for i := range msgs {
		if msgs[i].ID == current.ID {
			currentIndex = i
			break
		}
	}
	require.NotEqual(t, -1, currentIndex, "current assistant message must be persisted")
	var currentResult *message.ToolResult
	for _, msg := range msgs[currentIndex+1:] {
		if msg.Role != message.Tool {
			continue
		}
		for _, result := range msg.ToolResults() {
			if result.ToolCallID == reusedID {
				currentResult = &result
			}
		}
	}
	require.NotNil(t, currentResult, "recovery must create a result for the current assistant call despite the earlier reused ID")
	require.True(t, currentResult.IsError)
	require.Equal(t, "There was an error while executing the tool", currentResult.Content)
}

func TestHandleStreamFailureParkOutcomeReturnsAfterOneProviderCall(t *testing.T) {
	env := testEnv(t)
	parked := &agentcall.ParkOutcome{Depth: 2, Sequence: 7}
	model := &parkOutcomeTurnModel{}
	ask := fantasy.NewAgentTool("ask_question", "park for an external answer",
		func(context.Context, struct{}, fantasy.ToolCall) (fantasy.ToolResponse, error) {
			return fantasy.ToolResponse{}, parked
		})
	sa := testSessionAgent(env, model, model, "test system prompt", ask).(*sessionAgent)
	sess, err := env.sessions.Create(t.Context(), "Parked question")
	require.NoError(t, err)

	_, err = sa.Run(t.Context(), SessionAgentCall{SessionID: sess.ID, Prompt: "Ask and wait"})
	require.Same(t, parked, err, "Run must return the same park control error")
	require.EqualValues(t, 1, model.calls.Load(), "parking must not continue to a second provider call")

	persisted, err := env.messages.List(t.Context(), sess.ID)
	require.NoError(t, err)
	var assistant message.Message
	var toolRows int
	for _, msg := range persisted {
		switch msg.Role {
		case message.Assistant:
			assistant = msg
		case message.Tool:
			toolRows++
		}
	}
	require.Equal(t, 0, toolRows, "parking must not persist a failure tool result")
	require.Equal(t, message.FinishReasonToolUse, assistant.FinishReason())
	require.Len(t, assistant.ToolCalls(), 1)
	require.True(t, assistant.ToolCalls()[0].Finished)
	require.NotEqual(t, message.FinishReasonError, assistant.FinishReason())

	_, err = env.messages.Create(t.Context(), sess.ID, message.CreateMessageParams{
		Role: message.Tool,
		Parts: []message.ContentPart{message.ToolResult{
			ToolCallID: assistant.ToolCalls()[0].ID, Name: "ask_question", Content: `"answered"`,
		}},
	})
	require.NoError(t, err)
	persisted, err = env.messages.List(t.Context(), sess.ID)
	require.NoError(t, err)
	history, _ := sa.preparePrompt(persisted, nil, model.Provider())
	assistantIndex, answerIndex := -1, -1
	for i := range history {
		if history[i].Role == fantasy.MessageRoleAssistant {
			for _, part := range history[i].Content {
				if call, ok := fantasy.AsMessagePart[fantasy.ToolCallPart](part); ok && call.ToolCallID == assistant.ToolCalls()[0].ID {
					assistantIndex = i
				}
			}
		}
		if history[i].Role == fantasy.MessageRoleTool {
			for _, part := range history[i].Content {
				if result, ok := fantasy.AsMessagePart[fantasy.ToolResultPart](part); ok && result.ToolCallID == assistant.ToolCalls()[0].ID {
					answerIndex = i
				}
			}
		}
	}
	require.NotEqual(t, -1, assistantIndex, "next provider history must retain the assistant tool call")
	require.NotEqual(t, -1, answerIndex, "next provider history must contain the answer as a tool-role result")
	require.Less(t, assistantIndex, answerIndex)
}

type parkOutcomeTurnModel struct {
	mockModel
	calls atomic.Int32
}

func (m *parkOutcomeTurnModel) Stream(_ context.Context, call fantasy.Call) (fantasy.StreamResponse, error) {
	if isTitleRequest(call.Prompt) {
		return func(yield func(fantasy.StreamPart) bool) {
			yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeTextStart, ID: "park-title"})
			yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeTextDelta, ID: "park-title", Delta: "Parked question"})
			yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeFinish, FinishReason: fantasy.FinishReasonStop})
		}, nil
	}
	m.calls.Add(1)
	return func(yield func(fantasy.StreamPart) bool) {
		if !yield(fantasy.StreamPart{
			Type: fantasy.StreamPartTypeToolCall, ID: "parked-call",
			ToolCallName: "ask_question", ToolCallInput: `{}`,
		}) {
			return
		}
		yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeFinish, FinishReason: fantasy.FinishReasonToolCalls})
	}, nil
}

func TestBatchChildAskStepSnapshotUsesRealToolCalls(t *testing.T) {
	for _, tc := range []struct {
		name      string
		toolNames []string
		calls     int
		alone     bool
		// position is the EXACT currentAssistant.Parts index the real
		// onToolCall path records for the ask_question call.
		position int
	}{
		{name: "ask", toolNames: []string{"ask_question"}, calls: 1, alone: true, position: 0},
		{name: "bash_then_ask", toolNames: []string{"bash", "ask_question"}, calls: 2, position: 1},
		{name: "ask_then_bash", toolNames: []string{"ask_question", "bash"}, calls: 2, position: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := testEnv(t)
			parked := &agentcall.ParkOutcome{Depth: 2, Sequence: 1}
			var snapshot agentcall.AskStep
			var snapshotOK bool
			var askDepth int
			var askText string
			binding := batchAgentQuestionBinding{Ask: func(ctx context.Context, depth int, question string) (json.RawMessage, error) {
				snapshot, snapshotOK = agentcall.AskStepFrom(ctx)
				askDepth, askText = depth, question
				return nil, parked
			}}
			childState := &batchChildQuestionState{Depth: 2, Route: true, Binding: binding, BindingOK: true}
			childCtx := batchmeta.WithBatchQuestionRoute(context.Background(), true)
			childCtx = withBatchAgentQuestionBinding(childCtx, binding)
			bash := fantasy.NewAgentTool("bash", "fake bash", func(context.Context, map[string]any, fantasy.ToolCall) (fantasy.ToolResponse, error) {
				return fantasy.NewTextResponse("fake bash completed"), nil
			})
			childTools, err := buildBatchQuestionTools([]fantasy.AgentTool{tools.NewAskQuestionTool(), bash}, childCtx)
			require.NoError(t, err)

			model := &askStepSnapshotTurnModel{toolNames: tc.toolNames}
			sa := testSessionAgent(env, model, model, "test system prompt", childTools...).(*sessionAgent)
			sess, err := env.sessions.Create(t.Context(), "Ask step snapshot")
			require.NoError(t, err)

			_, err = sa.Run(t.Context(), SessionAgentCall{
				SessionID:     sess.ID,
				Prompt:        "Ask the operator",
				BatchQuestion: childState,
				Tools:         childTools,
			})
			require.Same(t, parked, err, "the route-bound ask callback must park the child turn")
			require.EqualValues(t, 1, model.calls.Load(), "the park outcome must stop after one provider call")
			require.True(t, snapshotOK, "the host Ask callback must receive the stamped AskStep")
			require.Equal(t, tc.calls, snapshot.Calls)
			require.Equal(t, tc.alone, snapshot.Alone)
			// CHILD RA2a: the recorded CallPosition is the REAL
			// currentAssistant.Parts index of this ask_question tool call on
			// the actual onToolCall path, not merely the zero value.
			require.Equal(t, tc.position, snapshot.CallPosition,
				"the ask step must carry the exact currentAssistant.Parts index of the ask call")
			require.Equal(t, 2, askDepth)
			require.Equal(t, "Should I continue?", askText)
		})
	}
}

type askStepSnapshotTurnModel struct {
	mockModel
	toolNames []string
	calls     atomic.Int32
}

func (m *askStepSnapshotTurnModel) Stream(_ context.Context, call fantasy.Call) (fantasy.StreamResponse, error) {
	if isTitleRequest(call.Prompt) {
		return func(yield func(fantasy.StreamPart) bool) {
			yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeTextStart, ID: "ask-step-title"})
			yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeTextDelta, ID: "ask-step-title", Delta: "Ask step snapshot"})
			yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeFinish, FinishReason: fantasy.FinishReasonStop})
		}, nil
	}
	m.calls.Add(1)
	toolNames := append([]string(nil), m.toolNames...)
	return func(yield func(fantasy.StreamPart) bool) {
		for _, name := range toolNames {
			input := `{}`
			if name == "ask_question" {
				input = `{"question":"Should I continue?"}`
			}
			if !yield(fantasy.StreamPart{
				Type: fantasy.StreamPartTypeToolCall, ID: "ask-step-" + name,
				ToolCallName: name, ToolCallInput: input,
			}) {
				return
			}
		}
		yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeFinish, FinishReason: fantasy.FinishReasonToolCalls})
	}, nil
}

func TestBatchChildAskStepRegistryResetsBetweenProviderSteps(t *testing.T) {
	env := testEnv(t)
	parked := &agentcall.ParkOutcome{Depth: 2, Sequence: 2}
	var snapshot agentcall.AskStep
	var snapshotOK bool
	binding := batchAgentQuestionBinding{Ask: func(ctx context.Context, _ int, _ string) (json.RawMessage, error) {
		snapshot, snapshotOK = agentcall.AskStepFrom(ctx)
		return nil, parked
	}}
	childState := &batchChildQuestionState{Depth: 2, Route: true, Binding: binding, BindingOK: true}
	childCtx := batchmeta.WithBatchQuestionRoute(context.Background(), true)
	childCtx = withBatchAgentQuestionBinding(childCtx, binding)
	var bashCalls atomic.Int32
	bash := fantasy.NewAgentTool("bash", "fake bash", func(context.Context, map[string]any, fantasy.ToolCall) (fantasy.ToolResponse, error) {
		bashCalls.Add(1)
		return fantasy.NewTextResponse("fake bash completed"), nil
	})
	childTools, err := buildBatchQuestionTools([]fantasy.AgentTool{tools.NewAskQuestionTool(), bash}, childCtx)
	require.NoError(t, err)

	model := &askStepResetTurnModel{}
	sa := testSessionAgent(env, model, model, "test system prompt", childTools...).(*sessionAgent)
	sess, err := env.sessions.Create(t.Context(), "Ask step registry reset")
	require.NoError(t, err)

	_, err = sa.Run(t.Context(), SessionAgentCall{
		SessionID:     sess.ID,
		Prompt:        "Run bash, then ask the operator",
		BatchQuestion: childState,
		Tools:         childTools,
	})
	require.Same(t, parked, err)
	require.EqualValues(t, 1, bashCalls.Load(), "the first provider step must complete one fake bash tool call")
	require.EqualValues(t, 2, model.calls.Load(), "the model must run one bash step followed by one ask step")
	require.True(t, snapshotOK, "the host Ask callback must receive the stamped AskStep")
	// CHILD RA2a: ToolCallID/Options are stamped per ask call (exact ask
	// identity); the RESET is proven by Calls:1/Alone:true and the ABSENT
	// CallPosition of the previous step's tool call (map cleared, 0).
	require.Equal(t, agentcall.AskStep{Calls: 1, Alone: true, ToolCallID: "reset-ask"}, snapshot)
}

type askStepResetTurnModel struct {
	mockModel
	calls atomic.Int32
}

func (m *askStepResetTurnModel) Stream(_ context.Context, call fantasy.Call) (fantasy.StreamResponse, error) {
	if isTitleRequest(call.Prompt) {
		return func(yield func(fantasy.StreamPart) bool) {
			yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeTextStart, ID: "ask-step-reset-title"})
			yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeTextDelta, ID: "ask-step-reset-title", Delta: "Ask step registry reset"})
			yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeFinish, FinishReason: fantasy.FinishReasonStop})
		}, nil
	}
	step := m.calls.Add(1)
	toolName, input, id := "bash", `{}`, "reset-bash"
	if step == 2 {
		toolName, input, id = "ask_question", `{"question":"Should I continue?"}`, "reset-ask"
	}
	return func(yield func(fantasy.StreamPart) bool) {
		if !yield(fantasy.StreamPart{
			Type: fantasy.StreamPartTypeToolCall, ID: id,
			ToolCallName: toolName, ToolCallInput: input,
		}) {
			return
		}
		yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeFinish, FinishReason: fantasy.FinishReasonToolCalls})
	}, nil
}

func TestHasToolResultAfterAssistantPositionWithReusedID(t *testing.T) {
	const reusedID = "reused-call"
	msgs := []message.Message{
		{ID: "prior-assistant", Role: message.Assistant},
		{ID: "prior-tool", Role: message.Tool, Parts: []message.ContentPart{
			message.ToolResult{ToolCallID: reusedID, Content: "stale result"},
		}},
		{ID: "issuing-assistant", Role: message.Assistant},
		{ID: "current-tool", Role: message.Tool, Parts: []message.ContentPart{
			message.ToolResult{ToolCallID: reusedID, Content: "current result"},
		}},
	}

	require.True(t, turnstep.HasToolResultAfterAssistantPosition(msgs, "issuing-assistant", reusedID))
	require.False(t, turnstep.HasToolResultAfterAssistantPosition(msgs[:3], "issuing-assistant", reusedID))
}

// hostParkAskHarness is the minimal CHILD RA2a host handler fixture: a REAL
// batchAgentExecution whose ask wrapper is the production askBatchQuestion
// host method with the Park port armed, the exact-sequence question rig as
// publisher, a quiet conservative descendant reader and a capturing park
// event/report timeline. No ParkOutcome is injected anywhere: the outcome is
// whatever the real host handler returns.
type hostParkAskHarness struct {
	e   *batchAgentExecution
	rig *batchAgentTestQuestionRig

	mu    sync.Mutex
	times []string // exact event order: "P", "Y", "report", "quiet"
}

func newHostParkAskHarness() *hostParkAskHarness {
	h := &hostParkAskHarness{rig: &batchAgentTestQuestionRig{}}
	h.e = &batchAgentExecution{
		nodeID: "park-node", rootID: "park-root",
		scope:         newBatchAgentScope(),
		questionRoute: true,
		finished:      make(chan struct{}), // B: the park report settles through e.finish
	}
	h.e.req.SessionID = "owner-session"
	h.e.req.Token = 7
	h.e.deps.Park = childagent.ParkPortFunc(func(_ context.Context, ev jobbatch.Event) error {
		switch ev.Type {
		case jobbatch.EventParkPublished:
			h.record("P")
		case jobbatch.EventParkAcknowledged:
			h.record("Y")
		}
		return nil
	})
	h.e.deps.QuestionPublisher = h.rig
	h.e.deps.Descendants = hostParkQuietReader{h: h}
	return h
}

func (h *hostParkAskHarness) record(kind string) {
	h.mu.Lock()
	h.times = append(h.times, kind)
	h.mu.Unlock()
}

func (h *hostParkAskHarness) timeline() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.times...)
}

func (h *hostParkAskHarness) report(result jobbatch.Result) {
	h.record("report")
	h.mu.Lock()
	_ = result.State
	h.mu.Unlock()
}

// hostParkQuietReader is quiet (complete and not live) and records its read
// on the shared timeline.
type hostParkQuietReader struct{ h *hostParkAskHarness }

func (r hostParkQuietReader) DescendantsLive(context.Context, batchAgentRunRequest) (bool, bool) {
	r.h.record("quiet")
	return false, true
}

// containsOrdered reports whether b appears in a strictly after a.
func containsOrdered(a []string, first, second string) bool {
	seenFirst := false
	for _, s := range a {
		switch s {
		case first:
			seenFirst = true
		case second:
			if seenFirst {
				return true
			}
		}
	}
	return false
}

// CHILD RA2a item 8, mixed-step refusal through the REAL host handler: a real
// sessionAgent/turnstep step that carries ask_question plus a neighboring
// tool is routed through batchAgentQuestionBinding{Ask: askBatchQuestion}
// with Park armed. The real handler must refuse the park (ErrParkStepNotAlone)
// BEFORE any hold, notice publish or P/Y park event, and the turn continues.
func TestBatchChildMixedStepAskRefusedByRealHostHandler(t *testing.T) {
	for _, tc := range []struct {
		name     string
		askFirst bool
	}{
		{name: "ask_then_bash", askFirst: true},
		{name: "bash_then_ask", askFirst: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHostParkAskHarness()
			env := testEnv(t)
			// The REAL store publisher: a refused mixed-step ask must leave no
			// durable notice row in the REAL single-store schema.
			h.e.deps.QuestionPublisher = batchCoordinatorQuestionPublisher{store: session.NewBatchStore(env.conn)}
			binding := batchAgentQuestionBinding{Ask: h.e.askBatchQuestion}
			childState := &batchChildQuestionState{Depth: 1, Route: true, Binding: binding, BindingOK: true}
			childCtx := batchmeta.WithBatchQuestionRoute(context.Background(), true)
			childCtx = withBatchAgentQuestionBinding(childCtx, binding)
			var bashCalls atomic.Int32
			bash := fantasy.NewAgentTool("bash", "fake bash", func(context.Context, map[string]any, fantasy.ToolCall) (fantasy.ToolResponse, error) {
				bashCalls.Add(1)
				return fantasy.NewTextResponse("fake bash completed"), nil
			})
			childTools, err := buildBatchQuestionTools([]fantasy.AgentTool{tools.NewAskQuestionTool(), bash}, childCtx)
			require.NoError(t, err)

			model := &mixedAskOrderTurnModel{askFirst: tc.askFirst}
			sa := testSessionAgent(env, model, model, "test system prompt", childTools...).(*sessionAgent)
			sess, err := env.sessions.Create(t.Context(), "Mixed step ask refusal")
			require.NoError(t, err)

			_, err = sa.Run(t.Context(), SessionAgentCall{
				SessionID: sess.ID, Prompt: "Ask alongside a neighbor tool",
				BatchQuestion: childState, Tools: childTools,
			})
			require.NoError(t, err, "a mixed-step ask must NOT park: the real host handler refuses it and the turn continues")
			require.EqualValues(t, 2, model.steps.Load(), "the turn must continue to a finishing provider step after the refusal")
			require.EqualValues(t, 1, bashCalls.Load(), "the neighboring tool must be invoked exactly once")

			// No park publication, no P/Y park events, no durable park hold,
			// and ZERO durable rows in the REAL store.
			require.Zero(t, countOwnerSessionNotices(t, env),
				"no session_notices row may be written for a mixed-step ask")
			require.Zero(t, countBatchQuestionRows(t, env),
				"no batch_questions row may be written for a mixed-step ask")
			require.Empty(t, h.timeline(), "no P/Y park events (and no park settlement) may occur")
			_, held := h.e.scope.state.HeldParkSequence()
			require.False(t, held, "no durable park hold may be registered")

			// Direct unit check of the same host handler: the alone error, no ParkOutcome.
			var outcome *agentcall.ParkOutcome
			mixedCtx := agentcall.WithAskStep(context.Background(), agentcall.AskStep{Calls: 2, Alone: false, ToolCallID: "mixed-ask"})
			_, askErr := h.e.askBatchQuestion(mixedCtx, 1, "Should I continue?")
			require.ErrorIs(t, askErr, agentcall.ErrParkStepNotAlone, "the real host handler must return the existing alone error")
			require.False(t, errors.As(askErr, &outcome), "no ParkOutcome may be returned for a mixed-step ask")
			require.Zero(t, countOwnerSessionNotices(t, env))
			require.Zero(t, countBatchQuestionRows(t, env))
			require.Empty(t, h.timeline())

			// The refusal persists as the ask tool result; the neighbor's result persists too.
			msgs, err := env.messages.List(t.Context(), sess.ID)
			require.NoError(t, err)
			var askResult, bashResult *message.ToolResult
			for _, msg := range msgs {
				if msg.Role != message.Tool {
					continue
				}
				for _, result := range msg.ToolResults() {
					switch result.ToolCallID {
					case "mixed-ask_question":
						askResult = &result
					case "mixed-bash":
						bashResult = &result
					}
				}
			}
			require.NotNil(t, askResult, "the ask refusal must persist as a tool result")
			require.Equal(t, "Call ask_question alone in its step.", askResult.Content)
			require.NotNil(t, bashResult, "the neighboring tool result must persist in history")
			require.Equal(t, "fake bash completed", bashResult.Content)
		})
	}
}

// mixedAskOrderTurnModel is the real provider model fixture: step 1 emits
// ask_question plus bash in one tool-calls step (in either order); step 2
// finishes with a plain stop.
type mixedAskOrderTurnModel struct {
	mockModel
	askFirst bool
	steps    atomic.Int32
}

func (m *mixedAskOrderTurnModel) Stream(_ context.Context, call fantasy.Call) (fantasy.StreamResponse, error) {
	if isTitleRequest(call.Prompt) {
		return func(yield func(fantasy.StreamPart) bool) {
			yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeTextStart, ID: "mixed-title"})
			yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeTextDelta, ID: "mixed-title", Delta: "Mixed step ask refusal"})
			yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeFinish, FinishReason: fantasy.FinishReasonStop})
		}, nil
	}
	step := m.steps.Add(1)
	if step == 2 {
		return func(yield func(fantasy.StreamPart) bool) {
			yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeTextStart, ID: "mixed-done"})
			yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeTextDelta, ID: "mixed-done", Delta: "done"})
			yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeFinish, FinishReason: fantasy.FinishReasonStop})
		}, nil
	}
	first, second := "ask_question", "bash"
	if !m.askFirst {
		first, second = second, first
	}
	yieldCalls := []fantasy.StreamPart{
		{
			Type: fantasy.StreamPartTypeToolCall, ID: "mixed-" + first,
			ToolCallName: first, ToolCallInput: map[bool]string{true: `{"question":"Should I continue?"}`, false: `{}`}[first == "ask_question"],
		},
		{
			Type: fantasy.StreamPartTypeToolCall, ID: "mixed-" + second,
			ToolCallName: second, ToolCallInput: map[bool]string{true: `{"question":"Should I continue?"}`, false: `{}`}[second == "ask_question"],
		},
	}
	return func(yield func(fantasy.StreamPart) bool) {
		for _, part := range yieldCalls {
			if !yield(part) {
				return
			}
		}
		yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeFinish, FinishReason: fantasy.FinishReasonToolCalls})
	}, nil
}

// countOwnerSessionNotices counts session_notices rows for the harness's
// owner session ("owner-session") in the REAL single-store schema.
func countOwnerSessionNotices(t *testing.T, env fakeEnv) int {
	t.Helper()
	var n int
	require.NoError(t, env.conn.QueryRowContext(t.Context(),
		`SELECT COUNT(*) FROM session_notices WHERE owner = ?`, "owner-session").Scan(&n))
	return n
}

// countBatchQuestionRows counts every batch_questions row in the REAL store.
func countBatchQuestionRows(t *testing.T, env fakeEnv) int {
	t.Helper()
	var n int
	require.NoError(t, env.conn.QueryRowContext(t.Context(),
		`SELECT COUNT(*) FROM batch_questions`).Scan(&n))
	return n
}

// batchRealQuietRecorder is a conservative quiet descendant reader that
// records every read on the REAL park settlement timeline.
type batchRealQuietRecorder struct {
	mu    sync.Mutex
	reads []string
	at    []time.Time
}

func (q *batchRealQuietRecorder) DescendantsLive(ctx context.Context, req batchAgentRunRequest) (bool, bool) {
	q.mu.Lock()
	q.reads = append(q.reads, "quiet")
	q.at = append(q.at, time.Now())
	q.mu.Unlock()
	return false, true
}

// batchRunnerParkRecorder captures the REAL park event timeline delivered
// through the real Runner intake (jobbatch.Runner.DeliverParkEvent).
type batchRunnerParkRecorder struct {
	mu     sync.Mutex
	events []string
	at     map[string]time.Time
	errs   map[string]error
}

func (r *batchRunnerParkRecorder) add(kind string, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, kind)
	if r.errs == nil {
		r.errs = map[string]error{}
		r.at = map[string]time.Time{}
	}
	r.errs[kind] = err
	r.at[kind] = time.Now()
}

func (r *batchRunnerParkRecorder) timeline() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.events...)
}

func (r *batchRunnerParkRecorder) errOf(kind string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.errs[kind]
}

func (r *batchRunnerParkRecorder) timeOf(kind string) (time.Time, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	ts, ok := r.at[kind]
	return ts, ok
}

// TestBatchChildRealTurnAloneAskParksThroughRealRunnerAcceptance drives a
// REAL sessionAgent/turnstep ask_question-alone turn end to end: the REAL
// ingress reserves and dispatches a real batch tree on the REAL Runner, the
// agent family's batchAgentExecution hosts the turn, the ask routes through
// the production askBatchQuestion with Park armed, the REAL store publisher
// persists the durable question, and the REAL Runner owner loop ACCEPTS the
// P park event. The settlement order must be exactly
// quiet(guard) -> P -> report -> child Turn.Exit joined -> quiet -> Y.
func TestBatchChildRealTurnAloneAskParksThroughRealRunnerAcceptance(t *testing.T) {
	var runnerHolder atomic.Pointer[jobbatch.Runner]
	var invHolder atomic.Pointer[batchInventoryEnv]
	parks := &batchRunnerParkRecorder{}
	quiets := &batchRealQuietRecorder{}

	inv := newBatchInventoryEnv(t, "agent", func(deps *BatchInstallDeps) {
		d := CoordinatorBatchAgentDeps()
		// Park armed: every park event is forwarded through the REAL Runner
		// owner-loop intake; the engine must ACCEPT P before the report.
		d.Park = childagent.ParkPortFunc(func(ctx context.Context, ev jobbatch.Event) error {
			var err error
			if r := runnerHolder.Load(); r != nil {
				err = r.DeliverParkEvent(ctx, ev)
			} else {
				err = errors.New("batch park: runner not installed")
			}
			switch ev.Type {
			case jobbatch.EventParkPublished:
				// The settlement's StateCompleted report and the unconditional
				// Turn.Exit join run INSIDE ParkSequence strictly between the
				// P ack and the quiet read; for a parked leaf their durable
				// settlement is fenced behind answer consumption, so the
				// ordering witness is quiet(2) and Y, not a completed row.
				parks.add("P", err)
			case jobbatch.EventParkAcknowledged:
				parks.add("Y", err)
			}
			return err
		})
		// QuestionPublisher/Resolver/Bind are the install's REAL store-backed
		// production seams (batch_install_adapters overwrite); only Park and
		// the conservative quiet reader are armed here.
		d.Descendants = quiets
		deps.AgentDeps = d
	})
	invHolder.Store(inv)
	runnerHolder.Store(inv.install.Runner)
	// The child sessionAgent persists into the SAME REAL store: sessions and
	// messages over the inventory connection (no second database).
	childEnv := fakeEnv{
		sessions: coresession.NewService(inv.q, inv.conn),
		messages: message.NewService(inv.q),
		cleanup:  t.Cleanup,
	}

	// The pinned "agent" leaf runs a REAL sessionAgent child turn: one
	// provider step emitting ask_question ALONE, routed through the trusted
	// host binding (the production askBatchQuestion of the execution).
	var childMu sync.Mutex
	var childSessionID string
	childRunErr := make(chan error, 1)
	childLeaf := fantasy.NewAgentTool("agent", "real batch child", func(ctx context.Context, _ map[string]any, _ fantasy.ToolCall) (fantasy.ToolResponse, error) {
		binding, ok := batchAgentQuestionBindingFrom(ctx)
		if !ok || binding.Ask == nil {
			return fantasy.ToolResponse{}, errors.New("real child turn: trusted ask binding missing")
		}
		// The REAL delegation child session row lives in the ACTUAL batch
		// store, parented by the owning session (BatchBindChildSession fence).
		childID := "child-real-park-session"
		if _, err := inv.q.CreateSession(ctx, db.CreateSessionParams{
			ID: childID, Title: "real park child",
			ParentSessionID: sql.NullString{String: invHolder.Load().sessionID, Valid: true},
		}); err != nil && !strings.Contains(err.Error(), "UNIQUE") {
			return fantasy.ToolResponse{}, err
		}
		childMu.Lock()
		childSessionID = childID
		childMu.Unlock()
		if lc, ok := ctx.Value(state.LifecycleContextKey{}).(state.Lifecycle); ok && lc.BindChildSession != nil {
			if err := lc.BindChildSession(ctx, childID); err != nil {
				childRunErr <- err
				return fantasy.ToolResponse{}, err
			}
		}
		childTools, err := buildBatchQuestionTools([]fantasy.AgentTool{tools.NewAskQuestionTool()}, ctx)
		if err != nil {
			return fantasy.ToolResponse{}, err
		}
		model := &askStepSnapshotTurnModel{toolNames: []string{"ask_question"}}
		sa := testSessionAgent(childEnv, model, model, "test system prompt", childTools...).(*sessionAgent)
		_, runErr := sa.Run(ctx, SessionAgentCall{
			SessionID: childID, Prompt: "Ask the operator",
			BatchQuestion: &batchChildQuestionState{Depth: 1, Route: true, Binding: binding, BindingOK: true},
			Tools:         childTools,
		})
		childRunErr <- runErr
		return fantasy.ToolResponse{}, runErr // the ParkOutcome IS the turn error
	})
	const regID = "real-park-registry"
	require.NoError(t, inv.registries.Register(regID, toolwrap.NewPolicyToolBuild([]fantasy.AgentTool{childLeaf}).Leaves))
	// Hold the pinned registry's construction record for the env lifetime,
	// exactly as the real call/build scope would (R12-H2 §1.2).
	pinTestConstruction(t, inv.install.DiskBindings, regID)

	// Bind the App-owned ingress to THIS install's runtime so the agent
	// family driver resolves its pinned leaf through the invocation's own
	// authority (R12-H2 P1-4), never the process-global binding.
	ing, err := NewBatchWorkIngress(inv.install.Runtime, inv.registries)
	require.NoError(t, err)
	BindRuntimeIngress(inv.install.Runtime, ing)

	invocation := BatchInvocation{
		SessionID: inv.sessionID, MessageID: "msg-real-park", RegistryID: regID,
		Origin: "coordinator", QuestionRoute: true,
		WaiterRank: batchGroupRankOf(batchGroupIO),
		Policy:     batchLeafPolicyContext{RegistryID: regID, RestrictedToolset: regID},
	}
	go func() {
		_, _ = inv.install.Runtime.Invoke(inv.ctx, invocation, childLeaf,
			fantasy.ToolCall{ID: "call-real-park", Name: "agent", Input: `{}`})
	}()

	// The REAL store publisher persisted exactly one durable question row.
	require.Eventually(t, func() bool { return countQuestionNotices(t, inv, inv.sessionID) == 1 },
		5*time.Second, 5*time.Millisecond, "the durable park notice must be published exactly once")
	require.Eventually(t, func() bool {
		tl := parks.timeline()
		return len(tl) > 0 && tl[len(tl)-1] == "Y"
	}, 5*time.Second, 5*time.Millisecond, "the settlement must reach the Y delivery")

	// P and Y are delivered through the REAL Runner owner loop and must be
	// ACCEPTED by the real engine; the REAL order, witnessed by wall clock,
	// is quiet(guard) -> P -> [report + Turn.Exit join inside ParkSequence]
	// -> quiet(settlement) -> Y.
	require.NoError(t, parks.errOf("P"), "the real Runner owner loop must accept the P park event")
	require.NoError(t, parks.errOf("Y"), "the real Runner owner loop must accept the Y park event")
	require.Equal(t, []string{"P", "Y"}, parks.timeline())
	require.Len(t, quiets.reads, 2, "exactly the ask guard read and the settlement read")
	pAt, pOK := parks.timeOf("P")
	yAt, yOK := parks.timeOf("Y")
	require.True(t, pOK && yOK)
	// Windows time.Now() has coarse resolution: assert non-strict ordering.
	require.False(t, quiets.at[0].After(pAt), "the ask guard quiet read must precede P")
	require.False(t, pAt.After(quiets.at[1]), "the settlement quiet read must follow P (after report + Turn.Exit join)")
	require.False(t, quiets.at[1].After(yAt), "the settlement quiet read must precede Y")

	// The parked question used ONE real assistant message tool_call ID, and
	// the durable question row names the same identity.
	childMu.Lock()
	id := childSessionID
	childMu.Unlock()
	require.NotEmpty(t, id, "the real child session must be bound")
	msgs, err := childEnv.messages.List(t.Context(), id)
	require.NoError(t, err)
	var askID, assistantID string
	for _, msg := range msgs {
		if msg.Role != message.Assistant {
			continue
		}
		for _, call := range msg.ToolCalls() {
			if call.Name == "ask_question" {
				askID, assistantID = call.ID, msg.ID
			}
		}
	}
	require.NotEmpty(t, askID, "the parked ask must persist as a real assistant tool call")
	var rowToolCallID, rowAssistantID, rowChild, rowText string
	require.NoError(t, inv.conn.QueryRowContext(inv.ctx,
		`SELECT tool_call_id, assistant_message_id, child_session_id, question_text FROM batch_questions`).
		Scan(&rowToolCallID, &rowAssistantID, &rowChild, &rowText))
	require.Equal(t, askID, rowToolCallID, "the durable question must carry the exact real tool_call ID")
	require.Equal(t, assistantID, rowAssistantID, "the durable question must carry the exact real assistant message ID")
	require.Equal(t, id, rowChild)
	require.Equal(t, "Should I continue?", rowText)
}

// CHILD RA2a item 8, the REAL alone ask through the host handler: the real
// askBatchQuestion with Park armed publishes the durable notice and returns
// the ParkOutcome; the real settlement watcher then delivers P, reports
// StateCompleted, waits for Turn.Exit, reads quiet, and delivers Y — in that
// exact order.
func TestBatchHostHandlerAloneParkAskPublishesAndSettles(t *testing.T) {
	h := newHostParkAskHarness()

	askErrCh := make(chan error, 1)
	go func() {
		// The stamped ask step is what the real question-tool wrapper stamps
		// on the ask context (alone in its step).
		ctx := agentcall.WithAskStep(context.Background(), agentcall.AskStep{Calls: 1, Alone: true, ToolCallID: "alone-ask"})
		_, err := h.e.askBatchQuestion(ctx, 1, "Should I continue?")
		askErrCh <- err
	}()
	require.Eventually(t, func() bool { return len(h.rig.publishedNotices()) == 1 },
		2*time.Second, time.Millisecond, "the durable park notice is published exactly once")
	var outcome *agentcall.ParkOutcome
	require.ErrorAs(t, <-askErrCh, &outcome)
	require.NotNil(t, outcome)
	require.Equal(t, uint64(1), outcome.Sequence)
	require.Equal(t, 1, outcome.Depth)
	require.NotContains(t, h.timeline(), "P", "the ask itself must not deliver park events before settlement")
	require.NotContains(t, h.timeline(), "Y", "the ask itself must not deliver park events before settlement")

	// The real settlement watcher path: parkOrResolveImpl over a turn whose
	// error IS the returned ParkOutcome. P -> report -> Turn.Exit -> quiet -> Y.
	turn := newBatchAgentTestTurn(childagent.TurnResult{Response: fantasy.NewTextResponse("asked")}, outcome)
	parked := make(chan bool, 1)
	go func() { parked <- h.e.parkOrResolveImpl(context.Background(), turn, h.report) }()
	require.Eventually(t, func() bool {
		tl := h.timeline()
		return containsOrdered(tl, "P", "report")
	}, 2*time.Second, time.Millisecond, "P must precede the report")
	turn.exitNow()
	require.True(t, <-parked, "the ParkOutcome must take the parked settlement path")
	// The first "quiet" is the ask guard's pre-publish read; the settlement
	// sequence is then exactly P -> report -> Turn.Exit -> quiet -> Y.
	require.Equal(t, []string{"quiet", "P", "report", "quiet", "Y"}, h.timeline(),
		"the real settlement order must be P -> report -> Turn.Exit -> quiet -> Y")
	require.Empty(t, h.rig.publishedNotices()[1:], "exactly one notice is published for one alone ask")
}
