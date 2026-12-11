package agent

import (
	"context"
	"encoding/json"
	"errors"
	"sync/atomic"
	"testing"

	"charm.land/fantasy"

	"github.com/PHPCraftdream/rush/internal/agent/runtime/batch/batchmeta"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/contract/agentcall"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/exec/turnstep"
	"github.com/PHPCraftdream/rush/internal/agent/tools"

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
	}{
		{name: "ask", toolNames: []string{"ask_question"}, calls: 1, alone: true},
		{name: "bash_then_ask", toolNames: []string{"bash", "ask_question"}, calls: 2},
		{name: "ask_then_bash", toolNames: []string{"ask_question", "bash"}, calls: 2},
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
	require.Equal(t, agentcall.AskStep{Calls: 1, Alone: true}, snapshot)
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
