package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"charm.land/catwalk/pkg/catwalk"
	"charm.land/fantasy"
	"github.com/PHPCraftdream/rush/internal/agent/prompt/skills"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/contract/agentcall"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/exec/drainctl"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/exec/sessionprompt"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/modelkit"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/policy/retrycls"
	"github.com/PHPCraftdream/rush/internal/agent/timeoutsummary"
	"github.com/PHPCraftdream/rush/internal/config"
	"github.com/PHPCraftdream/rush/internal/config/domains/oauth"
	"github.com/PHPCraftdream/rush/internal/kit/diag/log"
	"github.com/PHPCraftdream/rush/internal/store/message"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
)

type stallRetryToolModel struct {
	mu        sync.Mutex
	requests  []fantasy.Prompt
	second    chan struct{}
	third     chan struct{}
	fourth    chan struct{}
	spliceRun bool
}

func (m *stallRetryToolModel) Provider() string { return "stall-retry-test" }
func (m *stallRetryToolModel) Model() string    { return "stall-retry-test" }
func (m *stallRetryToolModel) Generate(context.Context, fantasy.Call) (*fantasy.Response, error) {
	panic("unexpected Generate")
}

func (m *stallRetryToolModel) GenerateObject(context.Context, fantasy.ObjectCall) (*fantasy.ObjectResponse, error) {
	panic("unexpected GenerateObject")
}

func (m *stallRetryToolModel) StreamObject(context.Context, fantasy.ObjectCall) (fantasy.ObjectStreamResponse, error) {
	panic("unexpected StreamObject")
}

func (m *stallRetryToolModel) Stream(ctx context.Context, call fantasy.Call) (fantasy.StreamResponse, error) {
	if isTitleRequest(call.Prompt) {
		return func(yield func(fantasy.StreamPart) bool) {
			yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeTextStart, ID: "title"})
			yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeTextDelta, ID: "title", Delta: "Stall retry"})
			yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeFinish, FinishReason: fantasy.FinishReasonStop})
		}, nil
	}
	m.mu.Lock()
	m.requests = append(m.requests, call.Prompt)
	n := len(m.requests)
	spliceRun := m.spliceRun
	m.mu.Unlock()
	if spliceRun {
		return func(yield func(fantasy.StreamPart) bool) {
			switch n {
			case 1, 2:
				id := fmt.Sprintf("splice-%d", n)
				yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeToolCall, ID: id, ToolCallName: "side_effect", ToolCallInput: `{}`})
				yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeFinish, FinishReason: fantasy.FinishReasonToolCalls})
			case 3:
				yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeReasoningStart, ID: "reasoning-3"})
				close(m.second)
				<-ctx.Done()
			case 4:
				yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeTextStart, ID: "text-4"})
				yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeTextDelta, ID: "text-4", Delta: "recovered"})
				yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeFinish, FinishReason: fantasy.FinishReasonStop})
				close(m.fourth)
			default:
				panic("unexpected splice retry request")
			}
		}, nil
	}
	return func(yield func(fantasy.StreamPart) bool) {
		switch n {
		case 1:
			yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeToolCall, ID: "side-effect-1", ToolCallName: "side_effect", ToolCallInput: `{}`})
			yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeFinish, FinishReason: fantasy.FinishReasonToolCalls})
		case 2:
			yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeReasoningStart, ID: "reasoning-2"})
			close(m.second)
			<-ctx.Done()
		case 3:
			yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeTextStart, ID: "text-3"})
			yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeTextDelta, ID: "text-3", Delta: "recovered"})
			yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeFinish, FinishReason: fantasy.FinishReasonStop})
			close(m.third)
		default:
			panic("unexpected provider request")
		}
	}, nil
}

// TestRunTurnStallRetryKeepsCompletedToolResult is a red/green regression
// for retry history reconstruction: request 1 runs a side effect, request 2
// sees its result then stalls while reasoning, and request 3 must retain that
// result without replaying the tool. Channels and the stall-clock seam drive
// the retry deterministically without sleep-based correctness windows.
func TestRunTurnStallRetryKeepsCompletedToolResult(t *testing.T) {
	env := testEnv(t)
	t.Cleanup(drainctl.StallWaitDumps)
	model := &stallRetryToolModel{second: make(chan struct{}), third: make(chan struct{})}
	var toolCalls int
	tool := fantasy.NewAgentTool("side_effect", "count side effect", func(context.Context, struct{}, fantasy.ToolCall) (fantasy.ToolResponse, error) {
		toolCalls++
		return fantasy.NewTextResponse("side-effect-result"), nil
	})
	sa := testSessionAgent(env, model, model, "test", tool).(*sessionAgent)
	sa.streamWatchdogTick = time.Hour
	session, err := env.sessions.Create(t.Context(), "New Session")
	require.NoError(t, err)

	// The fake clock stays at t0, so every progress mark is t0 and the
	// elapsed time the sampler sees is exactly what the test sets.
	t0 := time.Now()
	setNow := drainctl.InstallFakeStallNow(t)
	setNow(t0)
	done := make(chan error, 1)
	go func() {
		_, runErr := sa.Run(t.Context(), SessionAgentCall{SessionID: session.ID, Prompt: "run it", MaxOutputTokens: 100, CallOptions: &CallOptions{TurnStallTimeout: time.Second, TimeoutOptionsSet: true, TimeoutHardCap: time.Hour}})
		done <- runErr
	}()
	<-model.second
	clock, ok := drainctl.StallClockForTest(session.ID)
	require.True(t, ok, "runTurn must arm the lower stall clock for the session")
	setNow(t0.Add(11 * time.Minute))
	drainctl.StallSamplerCheck(session.ID, clock)
	<-model.third
	require.NoError(t, <-done)

	model.mu.Lock()
	requests := append([]fantasy.Prompt(nil), model.requests...)
	model.mu.Unlock()
	require.Len(t, requests, 3)
	require.True(t, promptHasToolResultText(requests[1], "side-effect-result"), "request 2 must observe the completed side-effect result")
	require.True(t, promptHasToolResultText(requests[2], "side-effect-result"), "retry request 3 must include the completed side-effect result")
	require.Equal(t, 1, toolCalls, "stall retry must not replay the side-effect tool")
	require.Len(t, userTexts(requests[2]), len(userTexts(requests[1])), "the retry must not repeat the user's request")
}

// Break: omit retry history refresh/rebase after a successful reload.
func TestRunTurnStallRetryRebasesStoredSplices(t *testing.T) {
	var sa *sessionAgent
	var sessionID string
	base := time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)
	var summaryNow atomic.Int64
	summaryNow.Store(base.UnixNano())
	model := &stallRetryToolModel{second: make(chan struct{}), third: make(chan struct{}), fourth: make(chan struct{}), spliceRun: true}
	var calls atomic.Int32
	tool := fantasy.NewAgentTool("side_effect", "insert then count", func(context.Context, struct{}, fantasy.ToolCall) (fantasy.ToolResponse, error) {
		ordinal := calls.Add(1)
		_, err := sa.InjectMessage(t.Context(), SessionAgentCall{SessionID: sessionID, Prompt: []string{"stored splice one", "stored splice two"}[ordinal-1]})
		if ordinal == 2 {
			summaryNow.Store(base.Add(2 * time.Minute).UnixNano())
		}
		return fantasy.NewTextResponse([]string{"side-effect-result-one", "side-effect-result-two"}[ordinal-1]), err
	})
	env := testEnv(t)
	t.Cleanup(drainctl.StallWaitDumps)
	sa = testSessionAgent(env, model, model, "test", tool).(*sessionAgent)
	sa.streamWatchdogTick = time.Hour
	sess, err := env.sessions.Create(t.Context(), "splice retry")
	require.NoError(t, err)
	sessionID = sess.ID
	t0 := base
	setNow := drainctl.InstallFakeStallNow(t)
	setNow(t0)
	ctx := timeoutsummary.WithRoot(timeoutsummary.WithClock(timeoutsummary.WithTrigger(t.Context(), t0.Add(time.Minute)), func() time.Time { return time.Unix(0, summaryNow.Load()) }), sess.ID, timeoutsummary.Source{})
	done := make(chan error, 1)
	go func() {
		_, runErr := sa.Run(ctx, SessionAgentCall{SessionID: sess.ID, Prompt: "repeat this exact request", MaxOutputTokens: 100, CallOptions: &CallOptions{TurnStallTimeout: time.Second, TimeoutOptionsSet: true, TimeoutHardCap: time.Hour}})
		done <- runErr
	}()
	<-model.second
	clock, ok := drainctl.StallClockForTest(sess.ID)
	require.True(t, ok)
	setNow(t0.Add(11 * time.Minute))
	drainctl.StallSamplerCheck(sess.ID, clock)
	<-model.fourth
	require.NoError(t, <-done)
	model.mu.Lock()
	requests := append([]fantasy.Prompt(nil), model.requests...)
	model.mu.Unlock()
	require.Len(t, requests, 4)
	require.Equal(t, []string{
		"user:repeat this exact request",
		"assistant:call:splice-1", "tool:result:splice-1", "user:stored splice one",
		"assistant:call:splice-2", "tool:result:splice-2", "user:stored splice two",
		"user:TIMEOUT SUMMARY REQUEST: the run ends soon. Start nothing new. Write a short summary now: what is done, what is not done, what to check.\n\n",
	}, promptSpliceOrder(requests[3]))
	require.EqualValues(t, 2, calls.Load())
}

func promptSpliceOrder(prompt fantasy.Prompt) []string {
	var out []string
	for _, msg := range prompt {
		if msg.Role == fantasy.MessageRoleSystem {
			continue
		}
		for _, part := range msg.Content {
			switch value := part.(type) {
			case fantasy.TextPart:
				out = append(out, string(msg.Role)+":"+value.Text)
			case fantasy.ToolCallPart:
				out = append(out, string(msg.Role)+":call:"+value.ToolCallID)
			case fantasy.ToolResultPart:
				out = append(out, string(msg.Role)+":result:"+value.ToolCallID)
			}
		}
	}
	return out
}

// isTitleRequest recognises the first-message title request, which the agent
// sends to a configured model and which must not consume a script step.
func isTitleRequest(prompt fantasy.Prompt) bool {
	for _, msg := range prompt {
		if msg.Role != fantasy.MessageRoleSystem {
			continue
		}
		for _, part := range msg.Content {
			if text, ok := fantasy.AsMessagePart[fantasy.TextPart](part); ok && strings.Contains(text.Text, "short title") {
				return true
			}
		}
	}
	return false
}

func promptHasToolResultText(prompt fantasy.Prompt, text string) bool {
	for _, msg := range prompt {
		if msg.Role != fantasy.MessageRoleTool {
			continue
		}
		for _, part := range msg.Content {
			if result, ok := fantasy.AsMessagePart[fantasy.ToolResultPart](part); ok {
				if output, ok := fantasy.AsToolResultOutputType[fantasy.ToolResultOutputContentText](result.Output); ok && strings.Contains(output.Text, text) {
					return true
				}
			}
		}
	}
	return false
}

var _ fantasy.LanguageModel = (*stallRetryToolModel)(nil)

// TestProviderStreamDecoratorStampsPerStreamCall drives the runTurn model
// decorator's Stream twice under the fake stall clock — first at t0, second
// at t0+5m — then captures the synchronous stall warning at t0+11m and
// asserts provider_stream_age_ms == 6m (age from the LAST provider Stream
// stamp at t0+5m) while turn_age_ms == 11m (age from the turn-open stamp at
// t0). The clock is a standalone, never-registered &drainctl.StallClock{},
// so the process-wide sampler can never see it and the capture is fully
// synchronous and deterministic.
//
// Revert checks (DO NOT RUN): remove the decorator's per-Stream
// MarkStreamOpened and provider_stream_age_ms falls back to the outer stamp
// below — 11m instead of 6m; omit MarkTurnOpened and turn_age_ms is -1
// (never opened) instead of 11m.
func TestProviderStreamDecoratorStampsPerStreamCall(t *testing.T) {
	t0 := time.Now()
	set := drainctl.InstallFakeStallNow(t)
	set(t0)
	log.SetLogDirForTest(t, t.TempDir())
	t.Cleanup(drainctl.StallWaitDumps)

	clock := &drainctl.StallClock{}
	clock.MarkProgress()
	clock.MarkByte()
	clock.SetPhase("internal", "preamble", "")
	clock.MarkTurnOpened()

	var model stallRetryToolModel
	decorated := providerStreamModel{LanguageModel: &model, stall: clock}
	// Old outer-turn stamp: taken once at t0 before step preparation. The
	// decorator must supersede it per provider Stream call.
	clock.MarkStreamOpened()
	titleCall := fantasy.Call{Prompt: fantasy.Prompt{{Role: fantasy.MessageRoleSystem, Content: []fantasy.MessagePart{fantasy.TextPart{Text: "give me a short title"}}}}}
	_, err := decorated.Stream(t.Context(), titleCall)
	require.NoError(t, err)
	set(t0.Add(5 * time.Minute))
	_, err = decorated.Stream(t.Context(), titleCall)
	require.NoError(t, err)

	set(t0.Add(11 * time.Minute))
	var buf bytes.Buffer
	prevHandler := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelWarn})))
	t.Cleanup(func() { slog.SetDefault(prevHandler) })
	drainctl.StallSamplerCheck("sess-decorator-age", clock)
	drainctl.StallWaitDumps()

	var rec map[string]any
	found := false
	for _, line := range bytes.Split(bytes.TrimRight(buf.Bytes(), "\n"), []byte("\n")) {
		var m map[string]any
		if err := json.Unmarshal(line, &m); err != nil {
			continue
		}
		if m["session_id"] == "sess-decorator-age" && m["provider_stream_age_ms"] != nil {
			rec, found = m, true
		}
	}
	require.True(t, found, "no structured turn-stall warning captured, got:\n%s", buf.String())
	require.Equal(t, float64(6*time.Minute/time.Millisecond), rec["provider_stream_age_ms"], "provider stream age must be measured from the LAST decorator Stream stamp")
	require.Equal(t, float64(11*time.Minute/time.Millisecond), rec["turn_age_ms"], "turn age must be measured from the arm-time turn-open stamp")
}

// ---- Incomplete-stream retry tests (lane RUSH-EMPTYTURN, chunk A1) ----
// A provider stream that closes WITHOUT a finish reason after content
// arrived (reasoning, text, or a complete tool call) is an INCOMPLETE step:
// it must be retried inside the existing stream_stall_retries loop, its
// streamed content discarded exactly like a stall retry does, and — when
// the retry budget is exhausted — surfaced as a typed
// retrycls.IncompleteStreamError the app maps to exit_reason
// "incomplete_stream".

// incompleteStreamModel replays a fixed script of stream parts per provider
// request. Title requests are answered nil-safely with a plain text finish.
type incompleteStreamModel struct {
	mu       sync.Mutex
	steps    [][]fantasy.StreamPart
	requests int
	prompts  []fantasy.Prompt
}

func (m *incompleteStreamModel) Provider() string { return "incomplete-stream-test" }
func (m *incompleteStreamModel) Model() string    { return "test-model" }

func (m *incompleteStreamModel) Generate(context.Context, fantasy.Call) (*fantasy.Response, error) {
	panic("unexpected Generate")
}

func (m *incompleteStreamModel) GenerateObject(context.Context, fantasy.ObjectCall) (*fantasy.ObjectResponse, error) {
	panic("unexpected GenerateObject")
}

func (m *incompleteStreamModel) StreamObject(context.Context, fantasy.ObjectCall) (fantasy.ObjectStreamResponse, error) {
	panic("unexpected StreamObject")
}

func (m *incompleteStreamModel) Stream(_ context.Context, call fantasy.Call) (fantasy.StreamResponse, error) {
	if isTitleRequest(call.Prompt) {
		return func(yield func(fantasy.StreamPart) bool) {
			yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeTextStart, ID: "title"})
			yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeTextDelta, ID: "title", Delta: "Title"})
			yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeFinish, FinishReason: fantasy.FinishReasonStop})
		}, nil
	}
	m.mu.Lock()
	m.requests++
	m.prompts = append(m.prompts, call.Prompt)
	n := m.requests
	parts := m.steps[len(m.steps)-1]
	if n <= len(m.steps) {
		parts = m.steps[n-1]
	}
	m.mu.Unlock()
	return func(yield func(fantasy.StreamPart) bool) {
		for _, p := range parts {
			if !yield(p) {
				return
			}
		}
	}, nil
}

func (m *incompleteStreamModel) count() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.requests
}

func incompleteReasoningParts() []fantasy.StreamPart {
	return []fantasy.StreamPart{
		{Type: fantasy.StreamPartTypeReasoningStart, ID: "r1"},
		{Type: fantasy.StreamPartTypeReasoningDelta, ID: "r1", Delta: "incomplete-stream-secret-reasoning"},
		{Type: fantasy.StreamPartTypeReasoningEnd, ID: "r1"},
	}
}

func incompleteProbeToolParts() []fantasy.StreamPart {
	return []fantasy.StreamPart{
		{Type: fantasy.StreamPartTypeToolInputStart, ID: "call-1", ToolCallName: "probe_tool"},
		{Type: fantasy.StreamPartTypeToolInputDelta, ID: "call-1", Delta: "{}"},
		{Type: fantasy.StreamPartTypeToolInputEnd, ID: "call-1"},
		{Type: fantasy.StreamPartTypeToolCall, ID: "call-1", ToolCallName: "probe_tool", ToolCallInput: "{}"},
	}
}

func incompleteTextParts(text string, reason fantasy.FinishReason) []fantasy.StreamPart {
	return []fantasy.StreamPart{
		{Type: fantasy.StreamPartTypeTextStart, ID: "t1"},
		{Type: fantasy.StreamPartTypeTextDelta, ID: "t1", Delta: text},
		{Type: fantasy.StreamPartTypeTextEnd, ID: "t1"},
		{Type: fantasy.StreamPartTypeFinish, FinishReason: reason},
	}
}

// newIncompleteStreamFixture wires a real coordinator + real sessionAgent
// around the given fake provider model, exactly like the recovery-failure
// harness does. The tests that use it shrink the retry backoff first and
// must NOT run in parallel.
func newIncompleteStreamFixture(t *testing.T, fake fantasy.LanguageModel, tools ...fantasy.AgentTool) (*attemptFixture, *resolvedOverrides) {
	t.Helper()
	origBackoff := modelkit.StreamStallRetryBaseBackoff
	modelkit.StreamStallRetryBaseBackoff = time.Millisecond
	t.Cleanup(func() { modelkit.StreamStallRetryBaseBackoff = origBackoff })

	f := newAttemptFixture(t, "incomplete-stream-test", attemptFixtureOpts{noIdle: true, tools: tools})
	cfg, err := config.Init(f.env.workingDir, "", false)
	require.NoError(t, err)
	providerID := "incomplete-stream-test"
	providerCfg := config.ProviderConfig{ID: providerID, Type: "openai", Models: []catwalk.Model{{ID: "test-model", Name: "Test Model", DefaultMaxTokens: 4096}}}
	cfg.Config().Providers.Set(providerID, providerCfg)
	sel := config.SelectedModel{Provider: providerID, Model: "test-model"}
	cfg.Config().Models[config.SelectedModelTypeSmart] = sel
	cfg.Config().Models[config.SelectedModelTypeFast] = sel
	if cfg.Config().Options == nil {
		cfg.Config().Options = &config.Options{}
	}
	f.coord.cfg = cfg
	f.coord.sessions, f.coord.messages, f.coord.permissions = f.env.sessions, f.env.messages, f.env.permissions
	f.coord.history, f.coord.filetracker = f.env.history, *f.env.filetracker
	f.coord.skillTracker = skills.NewTracker(nil)
	model := Model{Model: fake, CatwalkCfg: catwalk.Model{ContextWindow: 200000, DefaultMaxTokens: 1000}, ModelCfg: sel}
	f.sa.config = cfg
	f.sa.SetModels(model, model)
	f.coord.currentAgent = f.sa
	pinned := &resolvedOverrides{smart: model, fast: model, providerCfg: providerCfg}
	return f, pinned
}

func incompleteStreamAssistantRows(t *testing.T, f *attemptFixture) []message.Message {
	t.Helper()
	msgs, err := f.env.messages.List(t.Context(), f.sessID)
	require.NoError(t, err)
	var rows []message.Message
	for _, m := range msgs {
		if m.Role == message.Assistant {
			rows = append(rows, m)
		}
	}
	return rows
}

func TestRunTurnIncompleteStreamReasoningOnlyRetried(t *testing.T) {
	fake := &incompleteStreamModel{steps: [][]fantasy.StreamPart{
		incompleteReasoningParts(), // stream closes without a Finish part
		incompleteTextParts("recovered", fantasy.FinishReasonStop),
	}}
	f, pinned := newIncompleteStreamFixture(t, fake)
	res, err := f.coord.runInternal(t.Context(), f.sessID, "do the work", pinned)
	require.NoError(t, err)
	require.NotNil(t, res)
	require.Equal(t, 2, fake.count(), "provider must be called exactly twice (one retry)")
	rows := incompleteStreamAssistantRows(t, f)
	require.NotEmpty(t, rows)
	require.Equal(t, "recovered", rows[len(rows)-1].FullText(), "the retried step's text must be the final assistant row")
	reasoningOccurrences := 0
	for _, row := range rows {
		if strings.Contains(row.FullReasoningText(), "incomplete-stream-secret-reasoning") {
			reasoningOccurrences++
		}
	}
	require.LessOrEqual(t, reasoningOccurrences, 1, "the discarded incomplete step's reasoning must appear at most once across persisted assistant rows")
}

func TestRunTurnIncompleteStreamToolCallRetriedNotExecuted(t *testing.T) {
	var toolCalls int
	tool := fantasy.NewAgentTool("probe_tool", "count probe calls", func(context.Context, struct{}, fantasy.ToolCall) (fantasy.ToolResponse, error) {
		toolCalls++
		return fantasy.NewTextResponse("probe-result"), nil
	})
	fake := &incompleteStreamModel{steps: [][]fantasy.StreamPart{
		append(incompleteReasoningParts(), incompleteProbeToolParts()...), // no Finish part
		append(append([]fantasy.StreamPart{}, incompleteProbeToolParts()...), fantasy.StreamPart{Type: fantasy.StreamPartTypeFinish, FinishReason: fantasy.FinishReasonToolCalls}),
		incompleteTextParts("done", fantasy.FinishReasonStop),
	}}
	f, pinned := newIncompleteStreamFixture(t, fake, tool)
	res, err := f.coord.runInternal(t.Context(), f.sessID, "do the work", pinned)
	require.NoError(t, err)
	require.NotNil(t, res)
	require.Equal(t, 1, toolCalls, "the tool must execute exactly once — never from the unfinished step")
	require.Equal(t, 3, fake.count(), "provider must be called three times (one retry, then the post-tool step)")
	rows := incompleteStreamAssistantRows(t, f)
	require.NotEmpty(t, rows)
	require.Equal(t, "done", rows[len(rows)-1].FullText())
}

func TestRunTurnIncompleteStreamExhaustionTypedError(t *testing.T) {
	zero, one := 0, 1
	t.Run("zero retries", func(t *testing.T) {
		fake := &incompleteStreamModel{steps: [][]fantasy.StreamPart{incompleteReasoningParts()}}
		f, pinned := newIncompleteStreamFixture(t, fake)
		f.coord.cfg.Config().Options.StreamStallRetries = &zero
		_, err := f.coord.runInternal(t.Context(), f.sessID, "do the work", pinned)
		var inc *retrycls.IncompleteStreamError
		require.ErrorAs(t, err, &inc)
		require.Equal(t, "incomplete-stream-test", inc.Provider)
		require.Equal(t, "test-model", inc.Model)
		require.Equal(t, 0, inc.Retries)
		require.Contains(t, err.Error(), "incomplete-stream-test")
		require.Contains(t, err.Error(), "test-model")
		require.Contains(t, err.Error(), "retried 0 time(s)")
		require.Equal(t, 1, fake.count(), "no retry when the budget is 0")
	})
	t.Run("one retry", func(t *testing.T) {
		fake := &incompleteStreamModel{steps: [][]fantasy.StreamPart{incompleteReasoningParts()}}
		f, pinned := newIncompleteStreamFixture(t, fake)
		f.coord.cfg.Config().Options.StreamStallRetries = &one
		_, err := f.coord.runInternal(t.Context(), f.sessID, "do the work", pinned)
		var inc *retrycls.IncompleteStreamError
		require.ErrorAs(t, err, &inc)
		require.Equal(t, 1, inc.Retries)
		require.Contains(t, err.Error(), "retried 1 time(s)")
		require.Equal(t, 2, fake.count(), "exactly one retry when the budget is 1")
	})
}

// A Drain whose first step ran a tool has already reacted to its notice, so the
// launch gate never re-runs it: a stream cut on a later step must be retried here.
// Revert-check: drop the drainIncompleteStep term and the run ends after two calls.
func TestRunTurnIncompleteStreamDrainAfterToolRetried(t *testing.T) {
	var toolCalls int
	tool := fantasy.NewAgentTool("probe_tool", "count probe calls", func(context.Context, struct{}, fantasy.ToolCall) (fantasy.ToolResponse, error) {
		toolCalls++
		return fantasy.NewTextResponse("probe-result"), nil
	})
	toolStep := append(incompleteProbeToolParts(), fantasy.StreamPart{Type: fantasy.StreamPartTypeFinish, FinishReason: fantasy.FinishReasonToolCalls})
	run := func(t *testing.T, steps ...[]fantasy.StreamPart) (*incompleteStreamModel, error) {
		toolCalls = 0
		fake := &incompleteStreamModel{steps: steps}
		f, pinned := newIncompleteStreamFixture(t, fake, tool)
		f.sa.coord = f.coord
		bindBatchNodeFacts(t, f.coord, f.env.conn, f.env.dbDir)
		seedFixtureJobDebt(t, f.env.conn, f.sessID, "call-"+f.sessID, true)
		_, err := f.coord.runInternal(sessionprompt.WithDrainCall(t.Context()), f.sessID, "", pinned)
		return fake, err
	}
	fake, err := run(t, toolStep, incompleteReasoningParts(), incompleteTextParts("done", fantasy.FinishReasonStop))
	require.NoError(t, err)
	require.Equal(t, 3, fake.count(), "tool step, cut step, retry")
	require.Equal(t, 1, toolCalls, "the completed tool must not run twice")

	fake, err = run(t, incompleteReasoningParts())
	var inc *retrycls.IncompleteStreamError
	require.ErrorAs(t, err, &inc)
	require.Equal(t, 1, fake.count(), "a first-step cut leaves the debt open: the launch gate retries it")
}

// Break: start refreshSpent with false; a rebuilt call would be no Drain any more and have no prompt.
func TestRunTurnDrainRetryLeavesUnauthorizedToItsAccounting(t *testing.T) {
	tool := fantasy.NewAgentTool("probe_tool", "probe", func(context.Context, struct{}, fantasy.ToolCall) (fantasy.ToolResponse, error) {
		return fantasy.NewTextResponse("probe-result"), nil
	})
	fake := &incompleteStreamModel{steps: [][]fantasy.StreamPart{
		append(incompleteProbeToolParts(), fantasy.StreamPart{Type: fantasy.StreamPartTypeFinish, FinishReason: fantasy.FinishReasonToolCalls}),
		incompleteReasoningParts(),
		{{Type: fantasy.StreamPartTypeError, Error: &fantasy.ProviderError{StatusCode: http.StatusUnauthorized, Message: "expired"}}},
	}}
	f, pinned := newIncompleteStreamFixture(t, fake, tool)
	// Only the ordinary path reads this token: the accounting goes by the config.
	pinned.providerCfg.OAuthToken = &oauth.Token{AccessToken: "stale", ExpiresAt: time.Now().Add(time.Hour).Unix()}
	refreshes := 0
	f.coord.refreshOAuth2TokenFn = func(context.Context, config.ProviderConfig) error {
		refreshes++
		return nil
	}
	f.sa.coord = f.coord
	bindBatchNodeFacts(t, f.coord, f.env.conn, f.env.dbDir)
	seedFixtureJobDebt(t, f.env.conn, f.sessID, "call-"+f.sessID, true)

	_, err := f.coord.runInternal(sessionprompt.WithDrainCall(t.Context()), f.sessID, "", pinned)
	require.True(t, modelkit.IsUnauthorized(err), "%v", err)
	require.Zero(t, refreshes, "the ordinary refresh must stay out of a Drain")
	require.Equal(t, 3, fake.count(), "tool step, cut step, one retry")
}

func userTexts(prompt fantasy.Prompt) []string {
	var texts []string
	for _, msg := range prompt {
		if msg.Role != fantasy.MessageRoleUser {
			continue
		}
		for _, part := range msg.Content {
			if text, ok := fantasy.AsMessagePart[fantasy.TextPart](part); ok {
				texts = append(texts, text.Text)
			}
		}
	}
	return texts
}

func probeCall(id, input string) []fantasy.StreamPart {
	return []fantasy.StreamPart{
		{Type: fantasy.StreamPartTypeToolInputStart, ID: id, ToolCallName: "probe_tool"},
		{Type: fantasy.StreamPartTypeToolInputDelta, ID: id, Delta: input},
		{Type: fantasy.StreamPartTypeToolInputEnd, ID: id},
		{Type: fantasy.StreamPartTypeToolCall, ID: id, ToolCallName: "probe_tool", ToolCallInput: input},
	}
}

// A step that streams tool-call arguments past the limit runs none of its calls,
// is retried once with a hint, and leaves none of those arguments in the history.
func TestRunTurnRunawayToolInput(t *testing.T) {
	const marker = "degenerate"
	toolCalls := 0
	tool := fantasy.NewAgentTool("probe_tool", "count probe calls", func(context.Context, struct{}, fantasy.ToolCall) (fantasy.ToolResponse, error) {
		toolCalls++
		return fantasy.NewTextResponse("probe-result"), nil
	})
	finish := fantasy.StreamPart{Type: fantasy.StreamPartTypeFinish, FinishReason: fantasy.FinishReasonToolCalls}
	junk := `{"x":"` + strings.Repeat(marker, 10<<10) + `"}` // 100 KB
	runaway := append(append(append(probeCall("a", junk), probeCall("b", junk)...), probeCall("c", junk)...), finish)

	t.Run("recovers after the hint", func(t *testing.T) {
		toolCalls = 0
		fake := &incompleteStreamModel{steps: [][]fantasy.StreamPart{
			append(probeCall("ok", "{}"), finish),
			runaway,
			append(probeCall("ok2", `{"x":"`+strings.Repeat("y", 96<<10)+`"}`), finish), // a legitimate large call
			incompleteTextParts("done", fantasy.FinishReasonStop),
		}}
		f, pinned := newIncompleteStreamFixture(t, fake, tool)
		_, err := f.coord.runInternal(t.Context(), f.sessID, "do the work", pinned)
		require.NoError(t, err)
		require.Equal(t, 4, fake.count())
		require.Equal(t, 2, toolCalls, "only the two good calls ran")
		retry := userTexts(fake.prompts[2])
		require.Contains(t, retry[len(retry)-1], "Nothing was executed", "the hint is the last thing the model reads")
		require.Len(t, retry, len(userTexts(fake.prompts[1]))+1, "the request itself is not repeated")
		for _, row := range incompleteStreamAssistantRows(t, f) {
			for _, call := range row.ToolCalls() {
				require.NotContains(t, call.Input, marker)
			}
		}
	})
	t.Run("a second hit ends the turn", func(t *testing.T) {
		toolCalls = 0
		fake := &incompleteStreamModel{steps: [][]fantasy.StreamPart{runaway}}
		f, pinned := newIncompleteStreamFixture(t, fake, tool)
		_, err := f.coord.runInternal(t.Context(), f.sessID, "do the work", pinned)
		require.Equal(t, retrycls.ExitRunawayToolInput, retrycls.StreamExitReason(err, ""))
		require.Equal(t, 2, fake.count(), "one retry, and the coordinator adds none")
		require.Zero(t, toolCalls)
		rows := incompleteStreamAssistantRows(t, f)
		last := rows[len(rows)-1]
		require.Equal(t, retrycls.RunawayToolInputFinishTitle, last.FinishPart().Message)
		require.Empty(t, last.ToolCalls())
	})
	t.Run("output limit inside a call gets the same hint", func(t *testing.T) {
		toolCalls = 0
		fake := &incompleteStreamModel{steps: [][]fantasy.StreamPart{
			{
				{Type: fantasy.StreamPartTypeToolInputStart, ID: "cut", ToolCallName: "probe_tool"},
				{Type: fantasy.StreamPartTypeToolInputDelta, ID: "cut", Delta: `{"x":"abc`},
				{Type: fantasy.StreamPartTypeFinish, FinishReason: fantasy.FinishReasonLength},
			},
			incompleteTextParts("done", fantasy.FinishReasonStop),
		}}
		f, pinned := newIncompleteStreamFixture(t, fake, tool)
		_, err := f.coord.runInternal(t.Context(), f.sessID, "do the work", pinned)
		require.NoError(t, err)
		require.Equal(t, 2, fake.count())
		retry := userTexts(fake.prompts[1])
		require.Contains(t, retry[len(retry)-1], "output token limit")
	})
}

// cutStreamModel streams some text and then fails, so no step ever finishes.
type cutStreamModel struct{ stallRetryToolModel }

func (m *cutStreamModel) Stream(context.Context, fantasy.Call) (fantasy.StreamResponse, error) {
	return func(yield func(fantasy.StreamPart) bool) {
		yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeTextStart, ID: "0"})
		yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeTextDelta, ID: "0", Delta: "a partial answer that was paid for"})
		yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeError, Error: errors.New("stream cut")})
	}, nil
}

// Break: remove the accountAbandonedStep call before handleStreamFailure.
func TestAbortedStepIsCharged(t *testing.T) {
	env := testEnv(t)
	sess, err := env.sessions.Create(t.Context(), "aborted step cost")
	require.NoError(t, err)
	smart := Model{Model: &cutStreamModel{}, CatwalkCfg: catwalk.Model{ContextWindow: 200000, DefaultMaxTokens: 1000, CostPer1MIn: 3, CostPer1MOut: 15}}
	free := Model{Model: &cutStreamModel{}, CatwalkCfg: catwalk.Model{ContextWindow: 200000, DefaultMaxTokens: 1000}}
	a := NewSessionAgent(SessionAgentOptions{
		SmartModel: smart, FastModel: free, Sessions: env.sessions, Messages: env.messages,
		DisableAutoSummarize: true,
	})

	_, err = a.Run(t.Context(), SessionAgentCall{SessionID: sess.ID, Prompt: "answer me", MaxOutputTokens: 100})
	require.Error(t, err)

	updated, err := env.sessions.Get(t.Context(), sess.ID)
	require.NoError(t, err)
	require.Positive(t, updated.OwnCost)
	messages, err := env.messages.List(t.Context(), sess.ID)
	require.NoError(t, err)
	var charged int
	for _, m := range messages {
		if m.Usage != nil {
			charged++
			require.True(t, m.Usage.Estimated)
			require.Positive(t, m.Usage.OutputTokens)
		}
	}
	require.Equal(t, 1, charged)
}

// silentProviderServer speaks the Responses WebSocket protocol. It answers the
// first request with a tool call and the request with the tool result with a
// text, but accepts each of them once without ever answering, like OpenAI does.
func silentProviderServer(t *testing.T, silences *atomic.Int32, lastFrame *atomic.Value) *httptest.Server {
	t.Helper()
	var silentFirst, silentSecond atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		for {
			_, frame, err := conn.ReadMessage()
			if err != nil {
				return
			}
			events := []string{
				`{"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","id":"fc-1","call_id":"call-1","name":"side_effect","arguments":""}}`,
				`{"type":"response.function_call_arguments.delta","item_id":"fc-1","output_index":0,"delta":"{}"}`,
				`{"type":"response.output_item.done","output_index":0,"item":{"type":"function_call","id":"fc-1","call_id":"call-1","name":"side_effect","arguments":"{}"}}`,
				`{"type":"response.completed","response":{"id":"resp-1","status":"completed","output":[{"type":"function_call","id":"fc-1","call_id":"call-1","name":"side_effect","arguments":"{}"}]}}`,
			}
			silent := &silentFirst
			if bytes.Contains(frame, []byte("function_call_output")) {
				lastFrame.Store(string(frame))
				silent = &silentSecond
				events = []string{
					`{"type":"response.output_item.added","output_index":0,"item":{"type":"message","id":"msg-1","role":"assistant","content":[]}}`,
					`{"type":"response.output_text.delta","item_id":"msg-1","output_index":0,"content_index":0,"delta":"recovered answer"}`,
					`{"type":"response.output_item.done","output_index":0,"item":{"type":"message","id":"msg-1","role":"assistant","content":[{"type":"output_text","text":"recovered answer"}]}}`,
					`{"type":"response.completed","response":{"id":"resp-2","status":"completed","output":[]}}`,
				}
			}
			if silent.CompareAndSwap(false, true) {
				silences.Add(1)
				events = []string{
					`{"type":"response.created","response":{"id":"resp-silent","status":"in_progress"}}`,
					`{"type":"response.in_progress","response":{"id":"resp-silent","status":"in_progress"}}`,
				}
			}
			for _, event := range events {
				if conn.WriteMessage(websocket.TextMessage, []byte(event)) != nil {
					return
				}
			}
		}
	}))
	t.Cleanup(server.Close)
	return server
}

// A provider that accepts a request over WebSocket and then says nothing costs
// only that request: it is sent again on a new connection, and the finished
// tool does not run twice. The budget is one retry, so the second silence also
// proves that a finished step renews it.
// Breaking lines: wd.ArmIdleRetry in runTurn; ts.stall.StepFinished().
func TestSilentWebSocketProviderIsAskedAgain(t *testing.T) {
	var silences atomic.Int32
	var lastFrame atomic.Value
	server := silentProviderServer(t, &silences, &lastFrame)
	model := publicResponsesTestModel(t, server, func(context.Context) (publicResponsesPolicy, error) {
		return publicResponsesPolicy{APIKey: "public-test-key", Client: publicResponsesLocalClient(server)}, nil
	})
	var toolCalls atomic.Int32
	tool := fantasy.NewAgentTool("side_effect", "count side effect", func(context.Context, struct{}, fantasy.ToolCall) (fantasy.ToolResponse, error) {
		toolCalls.Add(1)
		return fantasy.NewTextResponse("side-effect-result"), nil
	})
	f, pinned := newSilentProviderFixture(t, model, 1, tool)

	res, err := f.coord.runInternal(t.Context(), f.sessID, "do the silent work", pinned)
	require.NoError(t, err)
	require.NotNil(t, res)
	require.EqualValues(t, 2, silences.Load(), "both requests met a silent provider")
	require.EqualValues(t, 1, toolCalls.Load(), "a finished tool must not run again")
	frame, _ := lastFrame.Load().(string)
	require.Equal(t, 1, strings.Count(frame, "do the silent work"), "the user's request is sent once")
	require.Contains(t, frame, "side-effect-result")
	rows := incompleteStreamAssistantRows(t, f)
	require.Equal(t, "recovered answer", rows[len(rows)-1].FullText())
	for _, row := range rows {
		if finish := row.FinishPart(); finish != nil {
			require.NotEqual(t, message.FinishReasonError, finish.Reason, "a recovered silence leaves no error in the history")
		}
	}
}

// newSilentProviderFixture is a real coordinator and agent with a short idle
// timeout and the given stream_stall_retries. The session has a history, so no
// title is asked for.
func newSilentProviderFixture(t *testing.T, model fantasy.LanguageModel, retries int, tools ...fantasy.AgentTool) (*attemptFixture, *resolvedOverrides) {
	t.Helper()
	log.SetLogDirForTest(t, t.TempDir())
	f, pinned := newIncompleteStreamFixture(t, model, tools...)
	f.coord.cfg.Config().Options.StreamStallRetries = &retries
	f.sa.streamIdleTimeout = 2 * time.Second
	f.sa.streamWatchdogTick = 20 * time.Millisecond
	for _, row := range []message.CreateMessageParams{
		{Role: message.User, Parts: []message.ContentPart{message.TextContent{Text: "earlier question"}}},
		{Role: message.Assistant, Parts: []message.ContentPart{message.TextContent{Text: "earlier answer"}, message.Finish{Reason: message.FinishReasonEndTurn}}},
	} {
		_, err := f.env.messages.Create(t.Context(), f.sessID, row)
		require.NoError(t, err)
	}
	return f, pinned
}

// muteModel never answers and leaves only when its request is cancelled.
type muteModel struct {
	*incompleteStreamModel
	asked atomic.Int32
}

func (m *muteModel) Stream(ctx context.Context, call fantasy.Call) (fantasy.StreamResponse, error) {
	if isTitleRequest(call.Prompt) {
		return m.incompleteStreamModel.Stream(ctx, call)
	}
	m.asked.Add(1)
	return func(func(fantasy.StreamPart) bool) { <-ctx.Done() }, nil
}

// A dead provider ends the turn after the configured retries, and the
// coordinator does not multiply them; an explicit --idle-timeout and
// stream_stall_retries 0 end it at the first silence.
// Breaking lines: errors.Is(err, agentcall.ErrProviderSilent) in
// shouldRetryTurn; the IdleTimeout check in idleRetryBudget.
func TestMuteProviderEndsTheTurnAfterTheConfiguredRetries(t *testing.T) {
	for _, tc := range []struct {
		name     string
		retries  int
		explicit time.Duration
		asked    int32
		spent    bool
	}{
		{name: "retries", retries: 2, asked: 3, spent: true},
		{name: "retries off", retries: 0, asked: 1},
		{name: "explicit idle timeout", retries: 2, explicit: 2 * time.Second, asked: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			model := &muteModel{incompleteStreamModel: &incompleteStreamModel{}}
			f, pinned := newSilentProviderFixture(t, model, tc.retries)
			ctx := WithCallOptions(t.Context(), &CallOptions{IdleTimeout: tc.explicit})
			_, err := f.coord.runInternal(ctx, f.sessID, "anybody there?", pinned)
			require.Error(t, err)
			require.Equal(t, tc.spent, errors.Is(err, agentcall.ErrProviderSilent))
			require.Equal(t, tc.asked, model.asked.Load())
			rows := incompleteStreamAssistantRows(t, f)
			finish := rows[len(rows)-1].FinishPart()
			require.NotNil(t, finish)
			require.Equal(t, streamStalledFinishTitle, finish.Message)
		})
	}
}
