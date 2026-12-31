// Round-8 fixes of the `rush run` loop (docs/reviews/2026-09-30-async-phase4-
// round8.md, W8-SHELL: R8A-1, R8B-3, R8A-2 loop part, R8C-7): same harness as
// app_run_loop_test.go.
package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/PHPCraftdream/rush/internal/agent"
	"github.com/PHPCraftdream/rush/internal/config"
	"github.com/PHPCraftdream/rush/internal/kit/sys/machinelock"
	sessionlock "github.com/PHPCraftdream/rush/internal/session/proc/sessionlock"
	"github.com/PHPCraftdream/rush/internal/store/message"
	"github.com/stretchr/testify/require"
)

// onWrite runs fn (once) the moment the loop prints substr: a deterministic
// probe of the state "while the loop waits".
type onWrite struct {
	syncBuffer
	substr string
	fn     func()
	once   sync.Once
}

func (w *onWrite) Write(p []byte) (int, error) {
	n, err := w.syncBuffer.Write(p)
	if bytes.Contains(p, []byte(w.substr)) {
		w.once.Do(w.fn)
	}
	return n, err
}

func sessionEndedReason(t *testing.T, application *App, sessionID string) string {
	t.Helper()
	sess, err := application.Sessions.Get(context.Background(), sessionID)
	require.NoError(t, err)
	return sess.EndedReason
}

// R8A-1: "ended_reason is empty while a run is in progress". A `rush run` loop
// that waits on a job after its first turn used to show the first turn's
// "end_turn" (ExecuteRun's per-turn write), so `sessions show` / `list --json`
// called a live session finished. Loop-driven turns no longer write it; the
// loop's exit writes the envelope's reason once.
//
// Revert-check: dropping the loopTurn guard in ExecuteRun's ended_reason defer
// leaves "end_turn" while the loop waits and adds a write to the log.
func TestRunLoop_EndedReasonStaysEmptyWhileTheLoopWaits(t *testing.T) {
	h := r6HeldFirstJobHarness(t)
	writes := logEndedReasonWrites(t, h.app, h.sessionID)
	ctx, cancel := context.WithCancel(loopCtx(t))
	var whileWaiting string
	stderr := &onWrite{substr: "still has open work", fn: func() {
		whileWaiting = sessionEndedReason(t, h.app, h.sessionID)
		cancel()
	}}
	cliLoopStderr = stderr
	t.Cleanup(func() { cliLoopStderr = nil })

	res, _, err := h.run(ctx, RunOverrides{})

	require.ErrorIs(t, err, context.Canceled)
	require.NotNil(t, res)
	require.Empty(t, whileWaiting, "the row says nothing about how the run ended while the loop still waits")
	require.Equal(t, "canceled", res.ExitReason)
	require.Equal(t, res.ExitReason, sessionEndedReason(t, h.app, h.sessionID), "the exit writes the envelope's reason")
	require.Equal(t, []string{"", "canceled"}, writes(), "the start clear, then the loop's one exit write")
}

// R8A-1: the same holds across Drain turns and for the ordinary clean exit:
// the row is empty during every turn (a Drain's own provider request included)
// and the loop's exit is the only writer, so a run with N turns writes once.
//
// Revert-check: as above -- the Drain's per-turn write is visible in the
// provider handler and in the log.
func TestRunLoop_OnlyTheExitWritesEndedReason(t *testing.T) {
	var duringDrain atomic.Value
	var h *loopHarness
	h = newLoopHarness(t, func(_ *loopHarness, w http.ResponseWriter, _ []byte, drain bool, _ int) {
		if drain {
			duringDrain.Store(sessionEndedReason(t, h.app, h.sessionID))
			loopText(w, "d", "R8-REACTION", 30, 10)
			return
		}
		loopText(w, "a", "R8-FIRST", 11, 3)
	})
	writes := logEndedReasonWrites(t, h.app, h.sessionID)
	h.afterFirstTurn(h.seedDebt)

	res, _, err := h.run(loopCtx(t), RunOverrides{})

	require.NoError(t, err)
	require.NotNil(t, res)
	require.EqualValues(t, 1, h.drains.Load(), "the Drain ran")
	require.Equal(t, "", duringDrain.Load(), "the first turn left the row empty for the Drain")
	require.Equal(t, "end_turn", res.ExitReason)
	require.Equal(t, "end_turn", sessionEndedReason(t, h.app, h.sessionID))
	require.Equal(t, []string{"", "end_turn"}, writes(), "one write for the whole run")
}

// R8A-1: the reviewer pass is a loop turn too: a run that goes first turn,
// Drain, reviewer turn writes ended_reason ONCE, at the exit, with the
// verdict's reason -- not once per turn.
//
// Revert-check: dropping `loopTurn: true` from runReviewerTurn (or from
// runTurn) adds the turn's own write to the log.
func TestRunLoop_ReviewerPassWritesEndedReasonOnlyAtTheExit(t *testing.T) {
	rh := newReviewerHarness(t, true)
	writes := logEndedReasonWrites(t, rh.app, rh.sessionID)
	var afterTurns []string // parent row as each turn returns: first, Drain, reviewer
	cliLoopTurnDoneSeam = func() { afterTurns = append(afterTurns, sessionEndedReason(t, rh.app, rh.sessionID)) }
	t.Cleanup(func() { cliLoopTurnDoneSeam = nil })

	res, _, err := rh.run(loopCtx(t), RunOverrides{ModelRole: config.SelectedModelTypeSmart})

	require.NoError(t, err)
	require.NotNil(t, res)
	require.NotEmpty(t, rh.reviewerBodies(), "the reviewer turn ran")
	require.Equal(t, []string{"", "", ""}, afterTurns, "no parent turn of the loop leaves a reason behind; the fresh reviewer child is isolated")
	require.Equal(t, r3ReactionText, res.FinalText, "A10: final_text stays the executor's answer")
	require.Equal(t, r3ReviewVerdict, res.Review, "the verdict is the additive review field")
	require.EqualValues(t, 3, rh.requests.Load(), "first turn, one Drain and one reviewer pass (read plus verdict step)")
	// The parent primary turn leaves the row empty; then the reviewer child
	// writes its own end_turn, followed by the loop exit's end_turn on parent.
	require.Equal(t, []string{"", "end_turn", "end_turn"}, writes(), "parent primary turn, reviewer child row, then loop exit write ended_reason")
	require.Equal(t, res.ExitReason, sessionEndedReason(t, rh.app, rh.sessionID))
}

// R8A-1 (non-loop half of the contract): a caller that is not the CLI loop --
// the SDK, ExecuteRun directly -- has no loop exit to write for it, so its
// per-turn write stays.
//
// Revert-check: suppressing the write for every caller leaves the row empty.
func TestExecuteRun_NonLoopCallerKeepsThePerTurnEndedReason(t *testing.T) {
	h := newLoopHarness(t, func(_ *loopHarness, w http.ResponseWriter, _ []byte, _ bool, _ int) {
		loopText(w, "a", "R8-SDK", 11, 3)
	})
	writes := logEndedReasonWrites(t, h.app, h.sessionID)

	round8Req := RunRequest{
		Prompt: "do it", Mode: RunModeJSON, ContinueSessionID: h.sessionID,
		Stdout: io.Discard, Stderr: io.Discard, HideSpinner: true,
	}
	round8Req.SetLoopControls(RunLoopControls{CaptureResult: true})
	res, err := h.app.ExecuteRun(loopCtx(t), round8Req)

	require.NoError(t, err)
	require.NotNil(t, res)
	require.Equal(t, "end_turn", sessionEndedReason(t, h.app, h.sessionID))
	require.Equal(t, []string{"", "end_turn"}, writes())
}

// r8WakeSource answers CLIScope with a fixed state once armed (after the first
// turn) and returns from WaitForHint at once; onScope runs at every armed
// CLIScope call, standing in for what happens between two wakes.
type r8WakeSource struct {
	agent.ReactionDebtSource
	armed   atomic.Bool
	state   agent.CLIScopeState
	onScope func(n int32)
	scopes  atomic.Int32
}

func (s *r8WakeSource) CLIScope(ctx context.Context, sessionID string) (agent.CLIScopeState, error) {
	if !s.armed.Load() {
		return s.ReactionDebtSource.CLIScope(ctx, sessionID)
	}
	n := s.scopes.Add(1)
	if s.onScope != nil {
		s.onScope(n)
	}
	return s.state, nil
}

func (s *r8WakeSource) WaitForHint(ctx context.Context, sessionID string, until time.Time) {
	if !s.armed.Load() {
		s.ReactionDebtSource.WaitForHint(ctx, sessionID, until)
		return
	}
	sleepOrCtxDone(ctx, time.Millisecond)
}

// R8B-3: `--max-cost` bounds the run while the loop waits on running work or
// on the launch gate. A delegated child's Drains charge the root between
// wakes; before the fix nothing read the root's cost until the delegation
// released, so the chain ran to the 6 h cap. Each fake wake here charges $0.30
// against `--max-cost 0.50`: the loop exits "error" (cap) at the second wake,
// through exitPrecheck, before anything further runs.
//
// Revert-check: without the stop check in nextStep's WorkOpen / Paced branch
// the loop keeps waiting until the test's deadline and exits "canceled".
func TestRunLoop_MaxCostWhileWaitingEndsTheRun(t *testing.T) {
	states := map[string]agent.CLIScopeState{
		"running work": {WorkOpen: true},
		"paced gate":   {Drain: agent.DrainPaced, RetryAt: time.Now().Add(time.Hour)},
	}
	for name, state := range states {
		t.Run(name, func(t *testing.T) {
			h := newLoopHarness(t, func(_ *loopHarness, w http.ResponseWriter, _ []byte, _ bool, _ int) {
				loopText(w, "a", "R8-FIRST", 11, 3)
			})
			src := &r8WakeSource{ReactionDebtSource: driverSource(t, h.app), state: state}
			src.onScope = func(int32) {
				_, err := h.app.Sessions.IncrementCost(context.Background(), h.sessionID, 0.30)
				require.NoError(t, err)
			}
			h.afterFirstTurn(func() { src.armed.Store(true) })
			var out, stderr syncBuffer
			overrides := RunOverrides{Origin: message.OriginCLI, MaxCost: 0.50}
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			l := &cliLoop{
				env: h.app.runEnv(), host: h.app.loopHost(), source: src, ctx: ctx, output: &out, mode: RunModeJSON, hideSpinner: true,
				overrides: overrides, turnOverrides: overrides, prompt: "do it",
				continueSessionID: h.sessionID, started: time.Now(), sessionID: h.sessionID,
				lastBuffered: &bytes.Buffer{}, stderr: &stderr,
			}

			res, err := l.run()

			var inc *runIncompleteError
			require.ErrorAs(t, err, &inc)
			require.Equal(t, "error", inc.Reason)
			require.Contains(t, inc.Detail, "exceeds max")
			require.NotNil(t, res)
			require.Equal(t, "error", res.ExitReason)
			require.Contains(t, out.String(), `"exit_reason":"error"`)
			require.EqualValues(t, 2, src.scopes.Load(), "the cap is seen at the wake that crossed it, not later")
			require.EqualValues(t, 0, h.drains.Load(), "no reaction turn is launched past the cap")
			require.Equal(t, "error", sessionEndedReason(t, h.app, h.sessionID))
		})
	}
}

// R8A-2 / R8C-2 (loop part): a cancel request the loop HONOURS is one-shot --
// the flag is cleared before the exit flush, so a later web turn or takeover
// Drain on the same session is not aborted after its first step.
//
// Revert-check: without clearHonouredCancel the flag survives both exits.
func TestRunLoop_HonouredCancelIsCleared(t *testing.T) {
	requireCleared := func(t *testing.T, h *loopHarness) {
		t.Helper()
		canceled, err := h.app.Sessions.IsCancelRequested(context.Background(), h.sessionID)
		require.NoError(t, err)
		require.False(t, canceled, "the flag was honoured, so it must not outlive the run")
	}
	t.Run("while waiting on running work", func(t *testing.T) {
		h := r6HeldFirstJobHarness(t)
		wrapAgentCoordinatorForTest(t, h.app)
		stderr := &requestCancelOnWrite{substr: "still has open work"}
		stderr.cancel = func() { require.NoError(t, h.app.Sessions.RequestCancel(context.Background(), h.sessionID)) }
		cliLoopStderr = stderr
		t.Cleanup(func() { cliLoopStderr = nil })

		res, _, err := h.run(r7RunCtx(t), RunOverrides{})

		var inc *runIncompleteError
		require.ErrorAs(t, err, &inc)
		require.Equal(t, "canceled", inc.Reason)
		require.NotNil(t, res)
		requireCleared(t, h)
	})
	t.Run("at the precheck before a Drain", func(t *testing.T) {
		h := newLoopHarness(t, func(_ *loopHarness, w http.ResponseWriter, _ []byte, drain bool, _ int) {
			if drain {
				t.Error("no Drain may be launched after `sessions cancel`")
			}
			loopText(w, "a", "R8-FIRST", 11, 3)
		})
		h.afterFirstTurn(func() {
			h.seedDebt()
			require.NoError(t, h.app.Sessions.RequestCancel(context.Background(), h.sessionID))
		})

		res, _, err := h.run(loopCtx(t), RunOverrides{})

		var inc *runIncompleteError
		require.ErrorAs(t, err, &inc)
		require.Equal(t, "canceled", inc.Reason)
		require.NotNil(t, res)
		requireCleared(t, h)
	})
}

// R8A-2 / R8C-2 (loop part): a cancel that lands DURING the first turn (which
// starts the job the loop then waits on) ends the run canceled and is cleared
// too. This also pins the interplay with the agent's in-turn abort: that abort
// must leave the flag for the loop to see (the loop is the one that ends the
// run and waits on the started job; a flag consumed by the turn would let the
// loop wait for the held job until the deadline).
//
// Revert-check: without clearHonouredCancel the flag survives.
func TestRunLoop_CancelDuringFirstTurnEndsCanceledAndClearsTheFlag(t *testing.T) {
	gate := t.TempDir() + "/gate"
	var h *loopHarness
	h = newLoopHarness(t, func(_ *loopHarness, w http.ResponseWriter, body []byte, _ bool, n int) {
		_, _, lastTool := lastTurnParts(body)
		if strings.Contains(lastTool, "Async bash job") {
			loopText(w, "wait", "R8-WAITING", 30, 6)
			return
		}
		if n == 1 {
			require.NoError(t, h.app.Sessions.RequestCancel(context.Background(), h.sessionID))
		}
		command := `until [ -f "` + gate + `" ]; do :; done`
		admissionWriteSSE(w, []string{
			admissionSSEToolCall("rb", "call-bash", "bash", `{"command":`+jsonString(command)+`,"description":"hold"}`),
			admissionSSEStop("rb", "tool_calls"),
		})
	})

	res, _, err := h.run(r7RunCtx(t), RunOverrides{})

	require.Error(t, err)
	require.NotNil(t, res)
	require.Equal(t, "canceled", res.ExitReason)
	canceled, cErr := h.app.Sessions.IsCancelRequested(context.Background(), h.sessionID)
	require.NoError(t, cErr)
	require.False(t, canceled)
}

// R8A-1 / R8A-2 (loop part): a refused run ran nothing. A first turn refused
// because another process holds the session ends the run with the busy error;
// the exit records no ended_reason on the owner's live session (it used to
// write "error" there) and a cancel request that landed meanwhile is the
// owner's, so it survives. (The refused turn's own setup already clears the
// flag and the reason once, before the refusal -- an older gap -- so the
// request is planted right after the turn returned.)
//
// Revert-check: dropping refusedByOwner from endedReasonFor writes "error";
// clearing the flag on every loop exit turns the second assertion red.
func TestRunLoop_LockBusyRefusalLeavesTheOwnersSessionAlone(t *testing.T) {
	h := newLoopHarness(t, func(_ *loopHarness, _ http.ResponseWriter, _ []byte, _ bool, _ int) {
		t.Error("provider must never be called: the lock refusal is caught before any turn runs")
	})
	foreign, err := sessionlock.TryAcquireSessionLock(h.dataDir, h.sessionID)
	require.NoError(t, err)
	t.Cleanup(func() { _ = foreign.Release() })
	writes := logEndedReasonWrites(t, h.app, h.sessionID)
	h.afterFirstTurn(func() {
		require.NoError(t, h.app.Sessions.RequestCancel(context.Background(), h.sessionID))
	})

	_, _, runErr := h.run(loopCtx(t), RunOverrides{})

	var lockBusy *sessionlock.SessionLockBusyError
	require.ErrorAs(t, runErr, &lockBusy)
	require.NotContains(t, writes(), "error", "the refusal ends no run of the owner's")
	canceled, cErr := h.app.Sessions.IsCancelRequested(context.Background(), h.sessionID)
	require.NoError(t, cErr)
	require.True(t, canceled, "the refused run must not consume the owner's cancel request")
}

// epipeWriter fails every write the way a closed stdout pipe does.
type epipeWriter struct{}

func (epipeWriter) Write([]byte) (int, error) {
	return 0, &os.PathError{Op: "write", Path: "/dev/stdout", Err: syscall.EPIPE}
}

// R8C-7: when the exit flush fails because stdout is a closed pipe (what the
// command's SIGPIPE handling turns the fatal signal into), the run still ends
// through its ordinary error path: the error names EPIPE, --on-finish ran with
// the final envelope's data, and the loop's driver marker is released, so the
// caller's Shutdown runs next. The hook also sees the envelope: the session id
// and the exit reason.
//
// Revert-check: dropping the on-finish call from the loop's deferred hook (or
// returning before it on a flush error) leaves no hook file.
func TestRunLoop_ExitFlushOnClosedPipeStillRunsTheHook(t *testing.T) {
	for name, mode := range map[string]RunMode{"json": RunModeJSON, "terse": RunModeTerse} {
		t.Run(name, func(t *testing.T) {
			h := newLoopHarness(t, func(_ *loopHarness, w http.ResponseWriter, _ []byte, _ bool, _ int) {
				loopText(w, "a", "R8-FIRST", 11, 3)
			})
			marker := filepath.Join(t.TempDir(), "hook.txt")
			hook := "echo $RUSH_SESSION_ID:$RUSH_EXIT_REASON > " + marker
			if runtime.GOOS == "windows" {
				hook = "echo %RUSH_SESSION_ID%:%RUSH_EXIT_REASON%> " + marker
			}

			res, err := h.app.RunNonInteractiveWithResult(loopCtx(t), epipeWriter{}, "do it",
				RunOverrides{Origin: message.OriginCLI, OnFinishHook: hook}, true, mode, h.sessionID, false)

			require.ErrorIs(t, err, syscall.EPIPE)
			require.NotNil(t, res)
			data, readErr := os.ReadFile(marker)
			require.NoError(t, readErr, "--on-finish still runs when the flush fails")
			require.Contains(t, string(data), h.sessionID+":end_turn")
			drivers, drvErr := h.app.LiveSessionDrivers(context.Background())
			require.NoError(t, drvErr)
			require.NotContains(t, drivers, h.sessionID, "the driver marker is released on the flush-error exit")
			require.Equal(t, "end_turn", sessionEndedReason(t, h.app, h.sessionID), "the reason is recorded before the flush")
		})
	}
}

// TestRunLoop_DelegatedChildSharesProviderRequestLimit exercises the real
// app/coordinator/provider path. The worker is identified from the current
// WORKER-MARKER user turn, without relying on which request wins scheduling.
// Breaking change pinned: delegated child provider calls must obey the limit.
func TestRunLoop_DelegatedChildSharesProviderRequestLimit(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	t.Setenv("RUSH_TESTGUARD_ROOT", t.TempDir())
	var rootRequests atomic.Int32
	childObserved := make(chan struct{}, 1)
	h := newLoopHarness(t, func(_ *loopHarness, w http.ResponseWriter, body []byte, _ bool, _ int) {
		system, lastUser, _ := lastTurnParts(body)
		if strings.Contains(system, "short title") {
			loopText(w, "title", "Limit test", 5, 1)
			return
		}
		if strings.Contains(lastUser, "WORKER-MARKER") {
			sum := sha256.Sum256([]byte("openaicompat"))
			holdersDir := filepath.Join(filepath.Dir(config.GlobalConfigData()), "provider-slots", hex.EncodeToString(sum[:]), "holders")
			holders, err := os.ReadDir(holdersDir)
			if err != nil || len(holders) != 1 {
				t.Errorf("real provider holder count = %d, read error = %v; want one", len(holders), err)
			} else {
				var holder machinelock.Record
				data, readErr := os.ReadFile(filepath.Join(holdersDir, holders[0].Name()))
				if readErr != nil {
					t.Errorf("read real provider holder: %v", readErr)
				} else if decodeErr := json.Unmarshal(data, &holder); decodeErr != nil {
					t.Errorf("decode real provider holder: %v", decodeErr)
				} else if holder.Command != "openaicompat" {
					t.Errorf("real provider holder command = %q, want openaicompat", holder.Command)
				}
			}
			childObserved <- struct{}{}
			loopText(w, "child", "child finished", 9, 2)
			return
		}
		if rootRequests.Add(1) == 1 {
			admissionWriteSSE(w, []string{
				admissionSSEToolCall("delegate", "call-agent", "agent", `{"prompt":"WORKER-MARKER finish the delegated task"}`),
				admissionSSEStop("delegate", "tool_calls"),
			})
			return
		}
		loopText(w, "parent", "parent finished", 12, 3)
	})
	store := h.app.config
	if store.Config().Options == nil {
		store.Config().Options = &config.Options{}
	}
	store.Config().Options.MaxConcurrentRequests = map[string]int{"openaicompat": 1}
	store.UpdateAgentAllowedTools(config.AgentTask, []string{"view"})

	type outcome struct {
		result *RunResult
		err    error
	}
	done := make(chan outcome, 1)
	go func() {
		result, _, err := h.run(ctx, RunOverrides{})
		done <- outcome{result: result, err: err}
	}()
	select {
	case <-childObserved:
	case <-ctx.Done():
		t.Fatal("the delegated child never reached its real provider")
	}
	select {
	case got := <-done:
		require.NoError(t, got.err)
		require.NotNil(t, got.result)
		require.Equal(t, "parent finished", got.result.FinalText)
	case <-ctx.Done():
		t.Fatal("parent and delegated child did not finish")
	}
	require.GreaterOrEqual(t, rootRequests.Load(), int32(2), "the parent made a post-delegation model request")
}

// A sub-agent whose provider goes silent asks again by itself; its parent never
// hears of it. Breaking line: wd.ArmIdleRetry in runTurn.
func TestRunLoop_SilentProviderOfADelegatedChildIsAskedAgain(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	t.Setenv("RUSH_TESTGUARD_ROOT", t.TempDir())
	var rootRequests, childRequests atomic.Int32
	h := newLoopHarness(t, func(h *loopHarness, w http.ResponseWriter, body []byte, _ bool, _ int) {
		system, lastUser, _ := lastTurnParts(body)
		switch {
		case strings.Contains(system, "short title"):
			loopText(w, "title", "Silent child", 5, 1)
		case strings.Contains(lastUser, "WORKER-MARKER"):
			if childRequests.Add(1) == 1 {
				w.Header().Set("Content-Type", "text/event-stream")
				w.(http.Flusher).Flush()
				select {
				case <-h.lastRequestContext().Done():
				case <-ctx.Done():
				}
				return
			}
			loopText(w, "child", "child finished", 9, 2)
		case rootRequests.Add(1) == 1:
			admissionWriteSSE(w, []string{
				admissionSSEToolCall("delegate", "call-agent", "agent", `{"prompt":"WORKER-MARKER finish the delegated task"}`),
				admissionSSEStop("delegate", "tool_calls"),
			})
		default:
			if !bytes.Contains(body, []byte("child finished")) {
				t.Errorf("the parent went on without the child's answer")
			}
			loopText(w, "parent", "parent finished", 12, 3)
		}
	})
	store := h.app.config
	if store.Config().Options == nil {
		store.Config().Options = &config.Options{}
	}
	store.Config().Options.StreamIdleTimeoutSeconds = 2
	store.UpdateAgentAllowedTools(config.AgentTask, []string{"view"})

	result, _, err := h.run(ctx, RunOverrides{})
	require.NoError(t, err)
	require.Equal(t, "parent finished", result.FinalText)
	require.GreaterOrEqual(t, childRequests.Load(), int32(2), "the silent request of the child was sent again")
}
