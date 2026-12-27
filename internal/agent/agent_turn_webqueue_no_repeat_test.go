package agent

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"charm.land/catwalk/pkg/catwalk"
	"charm.land/fantasy"
	"charm.land/fantasy/providers/openaicompat"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/policy/retrycls"
	"github.com/PHPCraftdream/rush/internal/session/run/queueplan"
	runq "github.com/PHPCraftdream/rush/internal/session/run/sessionrun"
	"github.com/PHPCraftdream/rush/internal/store/message"
	"github.com/stretchr/testify/require"
)

// This file is the transient-provider no-repeat regression of plan step 2
// (docs/plans/2026-12-26-web-server-queue-plan.md, section 5.2 and the
// section 6 matrix row "transient provider error, web execution"): a
// web-marked execution whose provider stream dies transiently (closes
// without a Finish part) must settle ONCE with zero additional provider
// calls, while the identical legacy (non-web) call still auto-retries under
// the same coordinator. It runs on the real coordinator harness
// (newIncompleteStreamFixture, a real coordinator + real sessionAgent over
// a fake provider), the same harness the stream-retry suite uses.
//
// The web marker is stamped exactly the way the real dispatcher stamps it
// at promotion (dispatcher.go EnqueueRunQueueEntry{ID: executionID} followed
// by MarkWebExecution(executionID)) and the pump stamps the leased row id
// onto the call context (WithRunQueueRowID), which is what
// coordinator_run.go's no-repeat gate reads. The tests must NOT run in
// parallel: newIncompleteStreamFixture swaps the package-global retry
// backoff seam, and MarkWebExecution writes the plan's boot-scoped RAM
// registry (unique execution ids below keep tests from aliasing).

func webQueueExecutionContext(t *testing.T, executionID string) context.Context {
	t.Helper()
	queueplan.MarkWebExecution(executionID)
	return runq.WithRunQueueRowID(t.Context(), executionID)
}

// TestWebExecutionTransientStreamErrorNeverRetried: the provider stream
// closes without a Finish part on the ONLY step. A legacy call would resend
// (budget 3 below); the web-marked execution must make exactly ONE provider
// call and settle as a typed IncompleteStreamError with zero retries — the
// gate zeroes the effective retry budget regardless of the configured one.
// Mutation check (do not run): in coordinator_run.go change the no-repeat
// gate condition `if queueplan.IsWebExecution(runq.RunQueueRowIDFrom(ctx))`
// to `if queueplan.IsWebExecution(runq.RunQueueRowIDFrom(ctx)) && false`
// (compiles) — this test fails with 4 provider calls instead of 1.
func TestWebExecutionTransientStreamErrorNeverRetried(t *testing.T) {
	three := 3
	fake := &incompleteStreamModel{steps: [][]fantasy.StreamPart{
		incompleteReasoningParts(),
	}}
	f, pinned := newIncompleteStreamFixture(t, fake)
	f.coord.cfg.Config().Options.StreamStallRetries = &three
	ctx := webQueueExecutionContext(t, "wqe_no_repeat_reg1")
	_, err := f.coord.runInternal(ctx, f.sessID, "do the work", pinned)
	var inc *retrycls.IncompleteStreamError
	require.ErrorAs(t, err, &inc)
	require.Equal(t, 0, inc.Retries, "a web execution must settle once: no coordinator retry")
	require.Equal(t, 1, fake.count(), "a web-marked execution must get exactly one provider call despite a retry budget of 3")
}

// TestWebExecutionConfigZeroStaysSingleCall: the config variant of the
// regression (section 5.2): with stream_stall_retries explicitly 0 the
// web-marked execution is still exactly one call and zero retries — the
// gate must not depend on the config alone (nor change behavior for it).
// Mutation check (do not run): in coordinator_run.go change the gate body
// `maxRetries = 0` to `maxRetries = 1` (compiles) — the explicit-0 web
// call then re-promotes to 2 provider calls and Retries 1 instead of
// staying a single settled attempt, and this test fails.
func TestWebExecutionConfigZeroStaysSingleCall(t *testing.T) {
	zero := 0
	fake := &incompleteStreamModel{steps: [][]fantasy.StreamPart{
		incompleteReasoningParts(),
	}}
	f, pinned := newIncompleteStreamFixture(t, fake)
	f.coord.cfg.Config().Options.StreamStallRetries = &zero
	ctx := webQueueExecutionContext(t, "wqe_no_repeat_reg2")
	_, err := f.coord.runInternal(ctx, f.sessID, "do the work", pinned)
	var inc *retrycls.IncompleteStreamError
	require.ErrorAs(t, err, &inc)
	require.Equal(t, 0, inc.Retries)
	require.Equal(t, 1, fake.count(), "explicit stream_stall_retries=0 must not produce a second call either")
}

// TestLegacyExecutionTransientStreamErrorStillRetried: the same transient
// stream death on an UNMARKED call (no pump row id on the context — the
// legacy durable path) must still auto-retry: budget 3 ⇒ 1 + 3 provider
// calls, typed retries = 3. This pins that the gate is web-scoped and the
// legacy retry/continuation machinery is unchanged (section 6 matrix row
// "transient provider error, legacy execution").
// Mutation check (do not run): in coordinator_run.go change the gate
// condition to `if true || queueplan.IsWebExecution(runq.RunQueueRowIDFrom(ctx))`
// (compiles) — the gate then overrides the explicit stream_stall_retries=3
// config for the unmarked legacy call too, and this test fails with 1
// provider call and Retries 0 instead of 4 and 3.
func TestLegacyExecutionTransientStreamErrorStillRetried(t *testing.T) {
	three := 3
	fake := &incompleteStreamModel{steps: [][]fantasy.StreamPart{
		incompleteReasoningParts(),
	}}
	f, pinned := newIncompleteStreamFixture(t, fake)
	f.coord.cfg.Config().Options.StreamStallRetries = &three
	_, err := f.coord.runInternal(t.Context(), f.sessID, "do the work", pinned)
	var inc *retrycls.IncompleteStreamError
	require.ErrorAs(t, err, &inc)
	require.Equal(t, 3, inc.Retries, "a legacy call must still exhaust its retry budget")
	require.Equal(t, 4, fake.count(), "a legacy call must resend on every transient failure: 1 attempt + 3 retries")
}

// webExecutionCall is a marked web execution as the executor builds it: the
// begin callback writes the joined user row, the done callback settles.
func webExecutionCall(sessionID string, messages message.Service, settled chan<- error) SessionAgentCall {
	return SessionAgentCall{
		SessionID:       sessionID,
		Prompt:          "web work",
		MaxOutputTokens: 1000,
		WebExecutionBegin: func(ctx context.Context, call SessionAgentCall) (string, error) {
			row, err := messages.Create(ctx, call.SessionID, message.CreateMessageParams{
				Role:  message.User,
				Parts: []message.ContentPart{message.TextContent{Text: call.Prompt}},
			})
			return row.ID, err
		},
		WebExecutionDone: func(_ context.Context, turnErr error) { settled <- turnErr },
	}
}

// TestWebExecutionTruncatedToolCallNotReissued: a tool call cut by the output
// limit is retried for a legacy call, but a web execution is sent only once.
//
// MUTATION: dropping ForbidReissue in runTurn sends the request twice.
func TestWebExecutionTruncatedToolCallNotReissued(t *testing.T) {
	tool := fantasy.NewAgentTool("probe_tool", "probe", func(context.Context, struct{}, fantasy.ToolCall) (fantasy.ToolResponse, error) {
		return fantasy.NewTextResponse("probe-result"), nil
	})
	fake := &incompleteStreamModel{steps: [][]fantasy.StreamPart{
		{
			{Type: fantasy.StreamPartTypeToolInputStart, ID: "cut", ToolCallName: "probe_tool"},
			{Type: fantasy.StreamPartTypeToolInputDelta, ID: "cut", Delta: `{"x":"abc`},
			{Type: fantasy.StreamPartTypeFinish, FinishReason: fantasy.FinishReasonLength},
		},
		incompleteTextParts("done", fantasy.FinishReasonStop),
	}}
	f, _ := newIncompleteStreamFixture(t, fake, tool)
	settled := make(chan error, 2)
	_, _ = f.sa.Run(t.Context(), webExecutionCall(f.sessID, f.env.messages, settled))
	require.Equal(t, 1, fake.count())
	require.Len(t, settled, 1)
}

// TestWebExecutionInterruptedSettlesCanceled: an interrupt hands the turn to
// its replacement and the turn returns no error; the web execution must still
// settle with the cancellation, exactly once.
//
// MUTATION: recording `failed = nil` before handleStreamFailure settles done.
func TestWebExecutionInterruptedSettlesCanceled(t *testing.T) {
	env := testEnv(t)
	sess, err := env.sessions.Create(t.Context(), "web interrupt")
	require.NoError(t, err)
	started, proceed := make(chan struct{}, 1), make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(proceed) }) }
	srv := requestStartedSSEServer(nil, started, proceed)
	t.Cleanup(srv.Close)
	t.Cleanup(release) // LIFO: unblock the handler before closing the server.
	provider, err := openaicompat.New(openaicompat.WithBaseURL(srv.URL), openaicompat.WithAPIKey("probe"))
	require.NoError(t, err)
	lm, err := provider.LanguageModel(t.Context(), "probe")
	require.NoError(t, err)
	model := Model{Model: lm, CatwalkCfg: catwalk.Model{ContextWindow: 200000, DefaultMaxTokens: 1000}}
	sa := NewSessionAgent(SessionAgentOptions{
		SmartModel: model, FastModel: model, SystemPrompt: "you are a probe", IsYolo: true,
		Sessions: env.sessions, Messages: env.messages, Tools: []fantasy.AgentTool{},
		DisableAutoSummarize: true, DataDirectory: t.TempDir(),
	}).(*sessionAgent)
	settled := make(chan error, 2)
	call := webExecutionCall(sess.ID, env.messages, settled)
	call.BackgroundJobNotice = true // no title request on the blocking server
	runDone := make(chan error, 1)
	go func() {
		_, runErr := sa.Run(t.Context(), call)
		runDone <- runErr
	}()
	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("turn never reached the provider")
	}
	require.True(t, sa.InterruptAndReplace(sess.ID, SessionAgentCall{
		SessionID: sess.ID, Prompt: "replacement", MaxOutputTokens: 1000, BackgroundJobNotice: true,
	}))
	select {
	case got := <-settled:
		require.ErrorIs(t, got, context.Canceled)
	case <-time.After(10 * time.Second):
		t.Fatal("the interrupted execution never settled")
	}
	release()
	select {
	case <-runDone:
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not return")
	}
	require.Empty(t, settled, "the execution settles once")
}

// TestWebExecutionCompactionContinuationSettlesOnce: an auto-summarize in the
// middle of a web execution continues it without writing the marker again and
// settles it once, after the continuation.
//
// MUTATION: keeping call.WebExecutionBegin after it succeeded runs it a second
// time in the continuation.
func TestWebExecutionCompactionContinuationSettlesOnce(t *testing.T) {
	var mainCalls, summaryCalls, continuationCalls atomic.Int64
	summary := summarizeSSEServer(5, 2, &summaryCalls)
	t.Cleanup(summary.Close)
	continuation := summarizeSSEServer(5, 2, &continuationCalls)
	t.Cleanup(continuation.Close)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case isSummaryPromptRequest(r):
			summary.Config.Handler.ServeHTTP(w, r)
		case mainCalls.Add(1) == 1:
			// A pending tool call and a full context in the same step.
			w.Header().Set("Content-Type", "text/event-stream")
			for _, chunk := range []string{
				`{"id":"c1","object":"chat.completion.chunk","created":1,"model":"probe","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"probe_tool","arguments":"{}"}}]},"finish_reason":null}]}`,
				`{"id":"c1","object":"chat.completion.chunk","created":1,"model":"probe","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":600,"completion_tokens":200,"total_tokens":800}}`,
				`[DONE]`,
			} {
				_, _ = fmt.Fprintf(w, "data: %s\n\n", chunk)
			}
		default:
			continuation.Config.Handler.ServeHTTP(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	model := Model{Model: languageModelFromServer(t, srv), CatwalkCfg: catwalk.Model{ContextWindow: 1000, DefaultMaxTokens: 200}}
	env := testEnv(t)
	sess, err := env.sessions.Create(t.Context(), "web compaction continuation")
	require.NoError(t, err)
	sa := NewSessionAgent(SessionAgentOptions{
		SmartModel: model, FastModel: model, SystemPrompt: "you are a probe",
		Sessions: env.sessions, Messages: env.messages, Tools: []fantasy.AgentTool{},
		DataDirectory: t.TempDir(),
	})

	var begins atomic.Int64
	settled := make(chan error, 4)
	call := webExecutionCall(sess.ID, env.messages, settled)
	call.MaxOutputTokens = 200
	call.BackgroundJobNotice = true // no title request in the call sequence
	begin := call.WebExecutionBegin
	call.WebExecutionBegin = func(ctx context.Context, c SessionAgentCall) (string, error) {
		begins.Add(1)
		return begin(ctx, c)
	}
	_, err = sa.Run(t.Context(), call)
	require.NoError(t, err)
	require.Equal(t, int64(1), continuationCalls.Load(), "positive control: the continuation ran")
	require.Equal(t, int64(1), begins.Load(), "the marker is written once")
	require.Len(t, settled, 1)
	require.NoError(t, <-settled)
}

// TestInterruptAndCancelIfCurrentNeedsALiveCancel: a matching token confirms
// only when a generation cancel was found and invoked.
//
// MUTATION: dropping `|| cancelFn == nil` confirms the unarmed generation.
func TestInterruptAndCancelIfCurrentNeedsALiveCancel(t *testing.T) {
	a := NewSessionAgent(SessionAgentOptions{}).(*sessionAgent)
	call := SessionAgentCall{SessionID: "s1"}
	replace := SessionAgentCall{SessionID: "s1", FromDurableQueue: true}
	mb := a.getMailbox("s1")
	owner, _ := mb.Submit(call, nil)
	require.True(t, owner)

	_, unarmed, owned, published := mb.CurrentCallStateWithToken()
	require.True(t, owned && published)
	require.False(t, a.InterruptAndCancelIfCurrent("s1", replace, unarmed), "nothing to cancel yet")

	cancelled := false
	mb.BeginGeneration(func() { cancelled = true })
	mb.SetCurrentCall(call)
	_, armed, _, _ := mb.CurrentCallStateWithToken()
	require.True(t, a.InterruptAndCancelIfCurrent("s1", replace, armed))
	require.True(t, cancelled)
}
