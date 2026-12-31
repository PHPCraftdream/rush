// Loop decision table, busy-session envelope, deferred-debt reviewer and the
// delegated-child retry (B5, B7, B11); see app_run_loop_test.go.
package app

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/PHPCraftdream/rush/internal/agent"
	"github.com/PHPCraftdream/rush/internal/agent/timeoutsummary"
	"github.com/PHPCraftdream/rush/internal/config"
	stopctl "github.com/PHPCraftdream/rush/internal/kit/fs/stopcontrol"
	"github.com/PHPCraftdream/rush/internal/session"
	sessionlock "github.com/PHPCraftdream/rush/internal/session/proc/sessionlock"
	coresession "github.com/PHPCraftdream/rush/internal/session/service"
	"github.com/PHPCraftdream/rush/internal/store/message"
	"github.com/stretchr/testify/require"
)

// cancelFlagSessions answers IsCancelRequested from a fixed value; every
// other coresession.Service method is unset (nextStep reads only the flag).
type cancelFlagSessions struct {
	coresession.Service
	canceled bool
}

func (c cancelFlagSessions) IsCancelRequested(context.Context, string) (bool, error) {
	return c.canceled, nil
}

func nextStepLoop(src agent.ReactionDebtSource) *cliLoop {
	return nextStepLoopCancel(src, false)
}

func nextStepLoopCancel(src agent.ReactionDebtSource, canceled bool) *cliLoop {
	probe := &App{Sessions: cancelFlagSessions{canceled: canceled}}
	return &cliLoop{
		ctx: context.Background(), source: src, sessionID: "sess-1",
		env: probe.runEnv(), host: probe.loopHost(),
	}
}

// TestNextStep_DecisionTable pins how the loop reads each CLIScope answer:
// Owed runs a Drain at once, Paced waits (never launches), running work is
// waited on, Stuck and Deferred end the run only when nothing is running.
//
// Revert-check: treating Paced like Owed launches without waiting (the paced
// row goes red); treating Deferred like open work never ends the run.
func TestNextStep_DecisionTable(t *testing.T) {
	st := func(work bool, d agent.DrainState) scopeAnswer {
		return scopeAnswer{state: agent.CLIScopeState{WorkOpen: work, Drain: d, Reason: "why"}}
	}
	cases := []struct {
		name      string
		script    []scopeAnswer
		want      cliStep
		wantWaits int32
	}{
		{"owed runs a Drain at once", []scopeAnswer{st(false, agent.DrainOwed)}, stepDrain, 0},
		{"owed beside running work still runs it", []scopeAnswer{st(true, agent.DrainOwed)}, stepDrain, 0},
		{"paced waits, then the gate opens", []scopeAnswer{st(false, agent.DrainPaced), st(false, agent.DrainOwed)}, stepDrain, 1},
		{"running work is waited on, then the scope closes", []scopeAnswer{st(true, agent.DrainNone), st(true, agent.DrainNone), st(false, agent.DrainNone)}, stepExit, 2},
		{"nothing outstanding ends the run", []scopeAnswer{st(false, agent.DrainNone)}, stepExit, 0},
		{"deferred debt with nothing running ends the run", []scopeAnswer{st(false, agent.DrainDeferred)}, stepExit, 0},
		{"deferred debt beside running work waits for the work", []scopeAnswer{st(true, agent.DrainDeferred), st(false, agent.DrainDeferred)}, stepExit, 1},
		{"stuck with nothing running gives up", []scopeAnswer{st(false, agent.DrainStuck)}, stepStuck, 0},
		{"stuck beside running work waits for the work", []scopeAnswer{st(true, agent.DrainStuck), st(false, agent.DrainStuck)}, stepStuck, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			src := &scriptedScopeSource{script: tc.script}
			step, _, err := nextStepLoop(src).nextStep()
			require.NoError(t, err)
			require.Equal(t, tc.want, step)
			require.Equal(t, tc.wantWaits, src.waits.Load())
		})
	}
}

// R7C-1: a pending `sessions cancel` ends the wait on running work or on the
// launch gate before it starts (stepCanceled, no WaitForHint); an Owed Drain is
// still returned as such (the precheck before the paid turn reads the flag).
//
// Revert-check: without the cancel check in the WorkOpen / Paced branch the
// matching row waits (waits == 1) and returns stepDrain/stepExit instead.
func TestNextStep_CancelRequestedEndsTheWait(t *testing.T) {
	cases := []struct {
		name  string
		state agent.CLIScopeState
		want  cliStep
	}{
		{"running work", agent.CLIScopeState{WorkOpen: true}, stepCanceled},
		{"paced gate", agent.CLIScopeState{Drain: agent.DrainPaced, RetryAt: time.Now().Add(time.Hour)}, stepCanceled},
		{"owed drain is left to the precheck", agent.CLIScopeState{Drain: agent.DrainOwed}, stepDrain},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			src := &scriptedScopeSource{script: []scopeAnswer{{state: tc.state}, {state: agent.CLIScopeState{}}}}
			step, _, err := nextStepLoopCancel(src, true).nextStep()
			require.Equal(t, tc.want, step)
			require.Zero(t, src.waits.Load(), "no wait starts once the cancel is pending")
			if tc.want == stepCanceled {
				var inc *runIncompleteError
				require.ErrorAs(t, err, &inc)
				require.Equal(t, "canceled", inc.Reason)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

// TestNextStep_PersistentDBError_BoundedWithVisibleError is C17's fix: a
// persistently unreadable DB must not retry forever -- it gives up after a
// bound with an error the caller surfaces.
//
// Revert-check: removing the bound check leaves the retry loop running until
// the test times out.
func TestNextStep_PersistentDBError_BoundedWithVisibleError(t *testing.T) {
	origLimit, origPause := cliDBErrorRetryOverallLimit, cliDBRetryPause
	cliDBErrorRetryOverallLimit = 50 * time.Millisecond
	cliDBRetryPause = 5 * time.Millisecond
	t.Cleanup(func() { cliDBErrorRetryOverallLimit, cliDBRetryPause = origLimit, origPause })

	src := &scriptedScopeSource{script: []scopeAnswer{{err: errors.New("database is locked")}}}
	_, _, err := nextStepLoop(src).nextStep()
	require.Error(t, err, "a persistently unreadable DB must surface as an error, not hang")
	require.Greater(t, src.calls.Load(), int32(1), "must have actually retried")
}

// B7: `rush run --session <busy> --json` on a session another process holds
// fails fast, still prints the JSON envelope and still runs --on-finish.
//
// Revert-check: returning the (nil) final without flushing skips the envelope
// and the hook and this test goes red.
func TestRunNonInteractive_BusyFirstTurnJSONEnvelopeAndHook(t *testing.T) {
	h := newLoopHarness(t, func(_ *loopHarness, _ http.ResponseWriter, _ []byte, _ bool, _ int) {
		t.Error("provider must never be called: the lock refusal is caught before any turn runs")
	})
	foreignLock, err := sessionlock.TryAcquireSessionLock(h.dataDir, h.sessionID)
	require.NoError(t, err)
	t.Cleanup(func() { _ = foreignLock.Release() })
	marker := filepath.Join(t.TempDir(), "hook.txt")
	hook := "echo $RUSH_SESSION_ID > " + marker
	if runtime.GOOS == "windows" {
		hook = "echo %RUSH_SESSION_ID%> " + marker
	}

	res, out, runErr := h.run(loopCtx(t), RunOverrides{OnFinishHook: hook})

	var lockBusy *sessionlock.SessionLockBusyError
	require.ErrorAs(t, runErr, &lockBusy)
	require.NotNil(t, res, "the busy refusal still yields an envelope")
	require.Contains(t, out, `"session_id"`, "the JSON envelope is printed")
	require.Contains(t, out, h.sessionID)
	data, readErr := os.ReadFile(marker)
	require.NoError(t, readErr, "--on-finish still runs")
	require.Contains(t, string(data), h.sessionID)
}

// B11: debt the policy defers (a bg-shell completion with auto-resume off:
// nothing will ever act on it) does not silence the automatic reviewer pass.
//
// Revert-check: counting deferred debt as blocking (the old policy-blind
// ScopeOpen gate) skips the reviewer and this test goes red.
func TestRunNonInteractive_ReviewerRunsWithDeferredDebt(t *testing.T) {
	var reviewerRequests atomic.Int32
	h := newLoopHarness(t, func(h *loopHarness, w http.ResponseWriter, body []byte, _ bool, n int) {
		_, lastUser, _ := lastTurnParts(body)
		if strings.Contains(lastUser, "independent reviewer") {
			reviewerRequests.Add(1)
			loopText(w, "r", "REVIEWER VERDICT", 11, 3)
			return
		}
		if n == 1 {
			// The shell finished while the turn ran, after its last pull.
			if err := h.app.BatchNoticeStore().InsertSessionNotice(context.Background(), h.sessionID,
				session.NoticeKindBGShellDone, "background shell finished: exit 0", true, ""); err != nil {
				h.t.Errorf("seed the bg-shell-done notice: %v", err)
			}
		}
		loopText(w, "a", "PRIMARY ANSWER", 11, 3)
	})
	h.app.config.SetSelectedModelRuntime(config.SelectedModelTypeReviewer, config.SelectedModel{Provider: "openaicompat", Model: "probe"})

	res, _, err := h.run(loopCtx(t), RunOverrides{ModelRole: config.SelectedModelTypeSmart})

	require.NoError(t, err)
	require.NotNil(t, res)
	require.EqualValues(t, 1, reviewerRequests.Load(), "the reviewer pass runs beside debt nothing will act on")
	require.Equal(t, "PRIMARY ANSWER", res.FinalText, "A10: final_text stays the executor's answer")
	require.Equal(t, "REVIEWER VERDICT", res.Review, "the verdict is the additive review field")
}

// B5: a delegated child's reaction turn fails once (a transient 403); the
// `rush run` process retries it with the same 60s pass the web process runs
// (shrunk here), so the run completes with the child's own reaction instead of
// hanging until --timeout.
//
// Revert-check: dropping StartRecheckTicker from ClaimExternalDriver leaves the
// failed child Drain in a recheck set nothing drains and the run hits its
// deadline.
func TestRunNonInteractive_ChildFailedDrainRetriedByTick(t *testing.T) {
	testRunNonInteractiveChildFailedDrainRetriedByTickBatch(t)
}

// testRunNonInteractiveChildFailedDrainRetriedByTickBatch is the B5 body:
// the 403 lands on the CHILD's own reaction turn (the
// turn carrying the selected command notice), and the recheck tick must retry
// the SAME child session until the reaction succeeds. The child's identity is
// proven through the delegation's child_session_id link and the persisted
// messages of that child session, never through a parent-side fabrication.
func testRunNonInteractiveChildFailedDrainRetriedByTickBatch(t *testing.T) {
	defer agent.SetDrainPacingForTest(100*time.Millisecond, 0, 200*time.Millisecond)()
	command, release := recoveryJobCommand(t)
	defer releaseRecoveryJob(t, release)
	var commandRoot, delegateRoot, childID atomic.Value
	commandRoot.Store("")
	delegateRoot.Store("")
	childID.Store("")
	var order safeRequestOrder
	var failedOnce atomic.Bool
	var childReactionCount, childNoticeCount, parentFinalCount atomic.Int32
	var liveApp atomic.Pointer[App]
	var liveSession atomic.Value
	router := newRBRouter()
	application, sessionID := newAdmissionRaceApp(t, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		system, lastUser, lastTool := lastTurnParts(body)
		route, seqErr := router.route(body)
		if seqErr != "" {
			http.Error(w, "out-of-sequence batch request: "+seqErr, http.StatusBadRequest)
			return
		}
		switch route {
		case "title":
			admissionWriteSSE(w, []string{admissionSSEText("title", "Retry Child"), admissionSSEStop("title", "stop")})
		case "root:delegate":
			order.add("root:delegate")
			admissionWriteSSE(w, []string{admissionSSEToolCall("delegate", "call-agent", "agent", `{"prompt":"WORKER-MARKER do the task"}`), admissionSSEStop("delegate", "tool_calls")})
		case "child:bash":
			order.add("child:bash")
			var id string
			owner := liveSession.Load().(string)
			ownerDB, release, err := session.NewBatchStore(liveApp.Load().DB()).Routed(liveApp.Load().Sessions).OwnerWriter(r.Context(), owner, liveApp.Load().DB())
			if err != nil {
				http.Error(w, "delegation child route failed: "+err.Error(), http.StatusServiceUnavailable)
				return
			}
			defer release()
			err = ownerDB.QueryRowContext(r.Context(), `
SELECT t.child_session_id
FROM batch_nodes r
JOIN batch_nodes t
  ON t.owner_session_id = r.owner_session_id
 AND t.root_id = r.root_id AND t.host_id = r.host_id
 AND t.kind = 'task'
WHERE r.owner_session_id = ? AND r.tool_call_id = 'call-agent'
  AND r.node_id = r.root_id AND r.kind = 'batch'
ORDER BY t.ordinal LIMIT 1`, liveSession.Load().(string)).Scan(&id)
			if err != nil {
				http.Error(w, "delegation child lookup failed: "+err.Error(), http.StatusServiceUnavailable)
				return
			}
			if id == "" {
				http.Error(w, "delegation child lookup returned an empty child id", http.StatusServiceUnavailable)
				return
			}
			childID.Store(id)
			admissionWriteSSE(w, []string{admissionSSEToolCall("child-bash", "call-bash", "bash", `{"command":`+jsonString(command)+`,"description":"held child command","run_in_background":true}`), admissionSSEStop("child-bash", "tool_calls")})
		case "child:started":
			id := batchStartedRootID(lastTool)
			if id == "" {
				t.Errorf("child started tool result has no batch root id: %q", lastTool)
				http.Error(w, "no batch root id", http.StatusServiceUnavailable)
				return
			}
			commandRoot.Store(id)
			admissionWriteSSE(w, []string{admissionSSEToolCall("stop", "call-stop", "batch_stop", `{"root_id":`+jsonString(id)+`}`), admissionSSEStop("stop", "tool_calls")})
		case "child:stop":
			if !strings.Contains(lastTool, `"accepted":true`) || !strings.Contains(lastTool, `"terminal":false`) {
				http.Error(w, "batch_stop must expose cancellation intent: "+lastTool, http.StatusServiceUnavailable)
				return
			}
			if err := releaseRecoveryJobAsync(release); err != nil {
				t.Errorf("release the recovery job: %v", err)
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			admissionWriteSSE(w, []string{admissionSSEText("stop-yield", "stop intent acknowledged; command released"), admissionSSEStop("stop-yield", "stop")})
		case "child:stopAck":
			// The stop-ack tool result stays in history; the router replays
			// repeats here so the child can yield until its completion is
			// pulled.
			admissionWriteSSE(w, []string{admissionSSEText("stop-ack", "stop intent already recorded"), admissionSSEStop("stop-ack", "stop")})
		case "child:final":
			// The child's reaction turn: the FIRST one fails with the exact
			// legacy 403 body; the recheck tick must retry this same child
			// session and land here again.
			childReactionCount.Add(1)
			if failedOnce.CompareAndSwap(false, true) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`{"error":{"message":"forbidden by the fronting balancer","type":"x"}}`))
				return
			}
			ownerDB, release, err := session.NewBatchStore(liveApp.Load().DB()).Routed(liveApp.Load().Sessions).OwnerWriter(r.Context(), childID.Load().(string), liveApp.Load().DB())
			if err != nil {
				http.Error(w, "child state route failed: "+err.Error(), http.StatusServiceUnavailable)
				return
			}
			defer release()
			var state string
			err = ownerDB.QueryRowContext(r.Context(), `SELECT state FROM batch_nodes WHERE owner_session_id = ? AND root_id = ? AND task_kind = 'shell'`, childID.Load().(string), commandRoot.Load().(string)).Scan(&state)
			if err != nil || state != "cancelled" {
				http.Error(w, "reaction succeeded before the child command was terminal: "+state, http.StatusServiceUnavailable)
				return
			}
			order.add("child:final")
			childNoticeCount.Add(1)
			admissionWriteSSE(w, []string{admissionSSEText("child-result", "child final: retried reaction completed"), admissionSSEStop("child-result", "stop")})
		case "child:wait":
			// A replayed started announcement (also persisted as user history):
			// the child just yields until its completion is pulled.
			admissionWriteSSE(w, []string{admissionSSEText("child-wait", "child waiting for build"), admissionSSEStop("child-wait", "stop")})
		case "root:wait":
			// A replayed started announcement on the root side.
			admissionWriteSSE(w, []string{admissionSSEText("root-wait", "waiting for child completion"), admissionSSEStop("root-wait", "stop")})
		case "root:yield":
			id := batchStartedRootID(lastTool)
			if id == "" {
				t.Errorf("root started notice has no batch root id: %q", lastTool)
				http.Error(w, "no batch root id", http.StatusServiceUnavailable)
				return
			}
			delegateRoot.Store(id)
			admissionWriteSSE(w, []string{admissionSSEText("root-yield", "root yielded: delegation parked"), admissionSSEStop("root-yield", "stop")})
		case "root:final":
			parentFinalCount.Add(1)
			ownerDB, release, err := session.NewBatchStore(liveApp.Load().DB()).Routed(liveApp.Load().Sessions).OwnerWriter(r.Context(), childID.Load().(string), liveApp.Load().DB())
			if err != nil {
				http.Error(w, "child state route failed: "+err.Error(), http.StatusServiceUnavailable)
				return
			}
			defer release()
			var state string
			err = ownerDB.QueryRowContext(r.Context(), `SELECT state FROM batch_nodes WHERE owner_session_id = ? AND root_id = ? AND task_kind = 'shell'`, childID.Load().(string), commandRoot.Load().(string)).Scan(&state)
			if err != nil || state != "cancelled" || childNoticeCount.Load() != 1 {
				http.Error(w, "parent final before the child's retried reaction", http.StatusServiceUnavailable)
				return
			}
			order.add("root:final")
			admissionWriteSSE(w, []string{admissionSSEText("root-final", "root final answer"), admissionSSEStop("root-final", "stop")})
		default:
			http.Error(w, "unexpected batch retry route system="+pr2Excerpt(system)+" lastUser="+pr2Excerpt(lastUser)+" lastTool="+pr2Excerpt(lastTool), http.StatusBadRequest)
		}
	})
	liveApp.Store(application)
	liveSession.Store(sessionID)
	grantChildBackgroundShellTools(t, application)

	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	var out syncBuffer
	res, err := application.RunNonInteractiveWithResult(ctx, &out, "start a worker", RunOverrides{Origin: message.OriginCLI},
		true, RunModeJSON, sessionID, false)

	require.NoError(t, err, "the recheck tick must retry the failed child drain; the run must not hang")
	require.NoError(t, ctx.Err())
	require.NotNil(t, res)
	require.True(t, failedOnce.Load(), "the child's first reaction turn failed with the injected 403")
	require.GreaterOrEqual(t, childReactionCount.Load(), int32(2), "the recheck tick retried the SAME child's reaction after the 403")
	require.EqualValues(t, 1, childNoticeCount.Load())
	require.EqualValues(t, 1, parentFinalCount.Load())
	require.Equal(t, "root final answer", res.FinalText)
	seen := order.snapshot()
	require.Equal(t, 1, countLabel(seen, "root:delegate"))
	require.Equal(t, 1, countLabel(seen, "child:bash"))
	require.Equal(t, 1, countLabel(seen, "child:final"))
	require.Equal(t, 1, countLabel(seen, "root:final"))
	require.Less(t, indexOf(seen, "child:bash"), indexOf(seen, "child:final"))
	require.Less(t, indexOf(seen, "child:final"), indexOf(seen, "root:final"))
	// Same-child proof: the delegation's child_session_id link, then that
	// child session's own persisted messages must carry BOTH the failed
	// marker evidence (the pulled command notice) and the successful
	// reaction text.
	child := childID.Load().(string)
	require.NotEmpty(t, child)
	childMsgs, listErr := application.Messages.List(t.Context(), child)
	require.NoError(t, listErr)
	var sawNotice, sawReaction bool
	for _, m := range childMsgs {
		text := m.FullText()
		if strings.HasPrefix(text, "Async job call-bash () was stopped (batch_stop)") {
			sawNotice = true
		}
		if strings.Contains(text, "retried reaction completed") {
			sawReaction = true
		}
	}
	require.True(t, sawNotice, "the child session pulled its own stopped-completion notice")
	require.True(t, sawReaction, "the SAME child session recorded the successful retried reaction")
	msgs, listErr := application.Messages.List(t.Context(), sessionID)
	require.NoError(t, listErr)
	parentNotice := false
	for _, m := range msgs {
		if m.BackgroundJobNotice && strings.Contains(m.FullText(), "retried reaction completed") {
			parentNotice = true
		}
	}
	require.True(t, parentNotice, "the parent's selected delegation notice carries the child's actual retried reaction")
}

// Breaking change: the new copied_files pointer must distinguish nil from a configured zero.
func TestRunNonInteractiveCopiedFilesPresence(t *testing.T) {
	for _, tc := range []struct {
		name  string
		count *int
		want  *int
	}{
		{name: "unconfigured"},
		{name: "configured zero", count: intPointer(0), want: intPointer(0)},
		{name: "configured count", count: intPointer(2), want: intPointer(2)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newLoopHarness(t, func(_ *loopHarness, w http.ResponseWriter, _ []byte, _ bool, _ int) {
				loopText(w, "copied-files", "success", 3, 2)
			})
			result, output, err := h.run(loopCtx(t), RunOverrides{SlotWaitMs: 17, CopiedFiles: tc.count})
			require.NoError(t, err)
			require.NotNil(t, result)
			require.EqualValues(t, 17, result.SlotWaitMs)
			var envelope RunResult
			require.NoError(t, json.Unmarshal([]byte(output), &envelope))
			require.EqualValues(t, 17, envelope.SlotWaitMs)
			if tc.want == nil {
				require.Nil(t, envelope.CopiedFiles)
				var fields map[string]json.RawMessage
				require.NoError(t, json.Unmarshal([]byte(output), &fields))
				_, present := fields["copied_files"]
				require.False(t, present)
				return
			}
			require.NotNil(t, envelope.CopiedFiles)
			require.Equal(t, *tc.want, *envelope.CopiedFiles)
		})
	}
}

func intPointer(value int) *int { return &value }

func TestRunLoopCopiedFilesProviderError(t *testing.T) {
	// Breaking change: keeping the count when provider output fails carries the copy operation into its failed envelope.
	setProviderMaxRetriesForTest(t, 0)
	h := newLoopHarness(t, func(_ *loopHarness, w http.ResponseWriter, _ []byte, _ bool, _ int) {
		http.Error(w, `{"error":{"message":"provider failure"}}`, http.StatusInternalServerError)
	})

	result, output, err := h.run(loopCtx(t), RunOverrides{CopiedFiles: intPointer(2)})

	require.Error(t, err)
	require.NotNil(t, result)
	require.NotNil(t, result.CopiedFiles)
	require.Equal(t, 2, *result.CopiedFiles)
	var envelope RunResult
	require.NoError(t, json.Unmarshal([]byte(output), &envelope))
	require.NotNil(t, envelope.CopiedFiles)
	require.Equal(t, 2, *envelope.CopiedFiles)
}

func TestRunLoopCopiedFilesTimeout(t *testing.T) {
	// Breaking change: keeping the count when timeout ends the run preserves the applied creation metadata.
	h := newLoopHarness(t, func(_ *loopHarness, w http.ResponseWriter, _ []byte, _ bool, _ int) {
		loopText(w, "copied-files-timeout", "answer", 3, 2)
	})
	ctx, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	h.afterFirstTurn(func() {
		cancel(&agent.RunTimeoutCause{Duration: time.Minute, Source: "--timeout"})
	})

	result, output, err := h.run(ctx, RunOverrides{CopiedFiles: intPointer(3)})

	var timeoutErr *RunTimeoutError
	require.ErrorAs(t, err, &timeoutErr)
	require.NotNil(t, result)
	require.NotNil(t, result.CopiedFiles)
	require.Equal(t, 3, *result.CopiedFiles)
	var envelope RunResult
	require.NoError(t, json.Unmarshal([]byte(output), &envelope))
	require.NotNil(t, envelope.CopiedFiles)
	require.Equal(t, 3, *envelope.CopiedFiles)
}

func TestRunLoopCopiedFilesStopRefusal(t *testing.T) {
	// Breaking change: including the count on a refusal keeps copy results visible to JSON callers.
	h := newLoopHarness(t, func(_ *loopHarness, w http.ResponseWriter, _ []byte, _ bool, _ int) {
		loopText(w, "copied-files-stop", "answer", 3, 2)
	})
	h.afterFirstTurn(func() {
		h.seedDebt()
		require.NoError(t, stopctl.Write(h.dataDir, stopctl.Stop{
			End: time.Now().UTC().Add(time.Hour), Reason: "maintenance", CreatedAt: time.Now().UTC(), Scope: "local",
		}))
	})

	result, output, err := h.run(loopCtx(t), RunOverrides{CopiedFiles: intPointer(4)})

	var stopped *stopctl.ErrStopped
	require.ErrorAs(t, err, &stopped)
	require.NotNil(t, result)
	require.NotNil(t, result.CopiedFiles)
	require.Equal(t, 4, *result.CopiedFiles)
	var envelope RunResult
	require.NoError(t, json.Unmarshal([]byte(output), &envelope))
	require.NotNil(t, envelope.CopiedFiles)
	require.Equal(t, 4, *envelope.CopiedFiles)
}

// Revert-check: skipping the due timeout-summary step omits its request from the next provider prompt.
func TestRunNonInteractive_TimeoutSummaryAfterSynchronousToolCall(t *testing.T) {
	trigger := time.Unix(1_800_000_000, 0)
	var clockNanos atomic.Int64
	clockNanos.Store(trigger.Add(-time.Second).UnixNano())
	var summaryRequests atomic.Int32
	h := newLoopHarness(t, func(_ *loopHarness, w http.ResponseWriter, body []byte, _ bool, n int) {
		if n == 1 {
			clockNanos.Store(trigger.Add(time.Second).UnixNano())
			admissionWriteSSE(w, []string{
				admissionSSEToolCall("todo", "call-todos", "todos", `{"todos":[{"content":"finish task","status":"completed","active_form":"Finishing task"}]}`),
				admissionSSEStop("todo", "tool_calls"),
			})
			return
		}
		if n == 2 {
			summaryRequests.Store(int32(strings.Count(string(body), "TIMEOUT SUMMARY REQUEST:")))
			loopText(w, "summary", "completed before deadline", 11, 3)
			return
		}
		http.Error(w, "unexpected provider request", http.StatusBadRequest)
	})
	ctx := timeoutsummary.WithTrigger(loopCtx(t), trigger)
	ctx = timeoutsummary.WithClock(ctx, func() time.Time { return time.Unix(0, clockNanos.Load()) })

	var out syncBuffer
	res, err := h.app.RunNonInteractiveWithResult(ctx, &out, "finish the task", RunOverrides{Origin: message.OriginCLI}, true, RunModeJSON, h.sessionID, false)

	require.NoError(t, err)
	require.NotNil(t, res)
	require.Equal(t, "end_turn", res.ExitReason)
	require.Equal(t, "completed before deadline", res.FinalText)
	require.EqualValues(t, 1, summaryRequests.Load(), "the due summary request appears exactly once in the next provider prompt")
	require.EqualValues(t, 2, h.requests.Load())
	require.NoError(t, ctx.Err())
}

// Revert-check: accepting an interrupted second request as a completed answer suppresses the plain timeout fallback.
func TestRunNonInteractive_TimeoutSummaryFallbackWhenSecondRequestHangs(t *testing.T) {
	trigger := time.Unix(1_800_000_000, 0)
	var clockNanos atomic.Int64
	clockNanos.Store(trigger.Add(-time.Second).UnixNano())
	secondRequest := make(chan []byte, 1)
	var h *loopHarness
	h = newLoopHarness(t, func(_ *loopHarness, w http.ResponseWriter, body []byte, _ bool, n int) {
		if n == 1 {
			clockNanos.Store(trigger.Add(time.Second).UnixNano())
			admissionWriteSSE(w, []string{
				admissionSSEToolCall("todo", "call-todos", "todos", `{"todos":[{"content":"finish task","status":"completed","active_form":"Finishing task"}]}`),
				admissionSSEStop("todo", "tool_calls"),
			})
			return
		}
		if n == 2 {
			secondRequest <- append([]byte(nil), body...)
			<-h.lastRequestContext().Done()
			return
		}
		h.t.Errorf("unexpected provider request %d", n)
		http.Error(w, "unexpected provider request", http.StatusBadRequest)
	})
	cause := &agent.RunTimeoutCause{Duration: time.Minute, Source: "--timeout"}
	ctx, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	ctx = timeoutsummary.WithTrigger(ctx, trigger)
	ctx = timeoutsummary.WithClock(ctx, func() time.Time { return time.Unix(0, clockNanos.Load()) })

	type runResult struct {
		result *RunResult
		output string
		err    error
	}
	runDone := make(chan runResult, 1)
	go func() {
		result, output, err := h.run(ctx, RunOverrides{})
		runDone <- runResult{result: result, output: output, err: err}
	}()

	var body []byte
	select {
	case body = <-secondRequest:
	case <-t.Context().Done():
		t.Fatal("second provider request did not start")
	}
	require.Contains(t, string(body), "TIMEOUT SUMMARY REQUEST:")
	cancel(cause)

	var got runResult
	select {
	case got = <-runDone:
	case <-t.Context().Done():
		t.Fatal("run did not return after its owned timeout")
	}
	var timeoutErr *RunTimeoutError
	require.ErrorAs(t, got.err, &timeoutErr)
	require.Same(t, cause, timeoutErr.Cause)
	require.NotNil(t, got.result)
	require.Equal(t, "timeout", got.result.ExitReason)
	require.Contains(t, got.output, `"exit_reason":"timeout"`)
	require.Equal(t, "The run reached its time limit and there is no final summary.", got.result.FinalText)
}

// Revert-check: skipping the max-cost precheck lets the due timeout summary consume its trigger instead of exiting before another request.
func TestRunNonInteractive_MaxCostPreventsTimeoutSummary(t *testing.T) {
	trigger := time.Unix(1_800_000_000, 0)
	var clockNanos atomic.Int64
	clockNanos.Store(trigger.Add(-time.Second).UnixNano())
	h, release := newDelegatingCostHarness(t)
	ctx := timeoutsummary.WithClock(timeoutsummary.WithTrigger(loopCtx(t), trigger), func() time.Time {
		return time.Unix(0, clockNanos.Load())
	})
	events := h.app.Sessions.Subscribe(ctx)
	h.afterFirstTurn(func() {
		release()
		for { // the request may become due only after the child has paid
			children, err := h.app.Sessions.ListSubSessions(ctx, h.sessionID)
			if err != nil || len(children) == 1 && children[0].OwnCost >= r4ChildCost {
				break
			}
			select {
			case <-ctx.Done():
				return
			case <-events:
			}
		}
		clockNanos.Store(trigger.Add(time.Second).UnixNano())
	})

	res, _, err := h.run(ctx, RunOverrides{MaxCost: 0.5})

	require.Error(t, err)
	require.Contains(t, err.Error(), "exceeds max")
	require.NotNil(t, res)
	require.Equal(t, "error", res.ExitReason)
	require.GreaterOrEqual(t, res.Usage.DeltaCostUSD, r4ChildCost)
	require.False(t, timeoutsummary.Asked(ctx), "the crossed cap ends the run before the request")
}
