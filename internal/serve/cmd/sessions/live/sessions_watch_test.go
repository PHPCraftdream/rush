package sesslive

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/PHPCraftdream/rush/internal/config"
	"github.com/PHPCraftdream/rush/internal/config/store/settings"
	"github.com/PHPCraftdream/rush/internal/kit/fs/filelock"
	"github.com/PHPCraftdream/rush/internal/kit/sys/procinfo"
	"github.com/PHPCraftdream/rush/internal/serve/cmd/cli/cmdtest"
	"github.com/PHPCraftdream/rush/internal/serve/cmd/sessions/sesskit"
	sessionlock "github.com/PHPCraftdream/rush/internal/session/proc/sessionlock"
	coresession "github.com/PHPCraftdream/rush/internal/session/service"
	"github.com/PHPCraftdream/rush/internal/store/db"
	"github.com/PHPCraftdream/rush/internal/store/message"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSessionsWatchDocumentsExitStatus(t *testing.T) {
	cmd := NewSessionsWatchCmd()
	assert.Contains(t, cmd.Long, "exits successfully (exit code 0)")
	assert.Contains(t, cmd.Long, "rush wait <session-id>")
	assert.Contains(t, cmd.Long, "exit_reason")
}

// TestWatchInterrupted_CancelledContextExits proves the Ctrl+C exit contract
// at the loop-decision level without needing to send a real OS signal: fang
// wraps the command context with signal.NotifyContext(os.Interrupt), so a
// single Ctrl+C cancels ctx. The watch loop calls watchInterrupted at the top
// of every iteration; a cancelled context must make it return true (→ the loop
// returns nil, i.e. the process exits) after printing the distinguishing
// interrupted notice.
func TestWatchInterrupted_CancelledContextExits(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // simulate the single Ctrl+C fang delivers via context cancel
	assert.True(t, watchInterrupted(ctx), "cancelled context must signal exit")
}

// TestWatchInterrupted_LiveContextContinues guards the other side: a live
// (uncancelled) context must NOT trip the interrupt path, otherwise the watch
// would exit on its very first tick.
func TestWatchInterrupted_LiveContextContinues(t *testing.T) {
	assert.False(t, watchInterrupted(context.Background()), "live context must not signal exit")
}

// TestPrintWatchInterrupted_Message pins the exact interrupted wording. It is
// deliberately NOT the end-of-session summary block ("--- session ended ---"),
// so "I stopped watching" never reads as "the session ended".
func TestPrintWatchInterrupted_Message(t *testing.T) {
	var buf bytes.Buffer
	printWatchInterrupted(&buf)
	out := buf.String()
	assert.Contains(t, out, "(interrupted — session still running)")
	assert.NotContains(t, out, "--- session ended ---", "interrupt notice must not look like the end summary")
}

// TestCombinedLockLiveness_MtimeFreshAlone proves the common case: a fresh
// heartbeat touch alone is enough to call the lock alive, regardless of
// pidAlive (which the caller only bothers computing when mtime already
// looks stale — see isSessionFinished).
func TestCombinedLockLiveness_MtimeFreshAlone(t *testing.T) {
	assert.True(t, combinedLockLiveness(true, false))
}

// TestCombinedLockLiveness_PidAliveFallback is the regression test for task
// #222: since the heartbeat's mtime touch is now gated on real
// RecordActivity() calls (task #214/#222), a perfectly healthy session
// blocked on a single long-running tool call can have a stale mtime while
// its recorded PID is still genuinely alive. combinedLockLiveness must treat
// that as alive too, not just a fresh mtime — otherwise `sessions watch`
// falsely reports "session finished, reason: lock_released" for a session
// that is still actively running.
func TestCombinedLockLiveness_PidAliveFallback(t *testing.T) {
	assert.True(t, combinedLockLiveness(false, true),
		"a live PID must count as alive even when mtime is stale")
}

// TestCombinedLockLiveness_NeitherSignal_NotAlive is the negative
// counterpart: with mtime stale AND the PID dead (or unreadable), the lock
// must be treated as genuinely not alive — the conservative default that
// lets watch actually terminate on a real crash.
func TestCombinedLockLiveness_NeitherSignal_NotAlive(t *testing.T) {
	assert.False(t, combinedLockLiveness(false, false))
}

// In the tests below, the last lockAlive argument follows the new
// semantics: it's true ONLY when the lock heartbeat is fresh (process
// is verifiably alive). When the lock is missing OR stale (mtime older
// than the heartbeat window) lockAlive is false. The function now
// treats lockAlive=true as an absolute "do not terminate" signal that
// overrides every DB-derived signal — see isSessionFinishedFromState's
// docstring for why (tool-result rows can carry Finish.Reason="stop"
// that has nothing to do with end of session).

func TestIsSessionFinishedFromState_LockAlive_BlocksEndedReason(t *testing.T) {
	// Even with EndedReason set, an alive lock means the process is
	// still doing post-finish work (cleanup, summary stream, etc).
	// Don't print the summary block until the process actually exits.
	sess := coresession.Session{ID: "s1", EndedReason: "max_cost"}
	done, reason := isSessionFinishedFromState(sess, nil, nil, nil, true)
	assert.False(t, done, "lock alive must override EndedReason")
	assert.Equal(t, "", reason)
}

func TestIsSessionFinishedFromState_LockAlive_BlocksFinishPart(t *testing.T) {
	// The real-world bug this guards: tool-result rows can have
	// Finish.Reason="stop" mid-session. An alive lock proves the
	// process is still mid-loop, so don't terminate on that signal.
	sess := coresession.Session{ID: "s1"}
	msg := message.Message{
		ID:   "m1",
		Role: message.Assistant,
		Parts: []message.ContentPart{
			message.Finish{Reason: message.FinishReasonEndTurn, Partial: false},
		},
	}
	done, reason := isSessionFinishedFromState(sess, nil, []message.Message{msg}, nil, true)
	assert.False(t, done, "lock alive must override a terminal-looking Finish part")
	assert.Equal(t, "", reason)
}

func TestIsSessionFinishedFromState_SignalA_EndedReason(t *testing.T) {
	sess := coresession.Session{ID: "s1", EndedReason: "max_cost"}
	done, reason := isSessionFinishedFromState(sess, nil, nil, nil, false)
	assert.True(t, done, "EndedReason + dead lock must terminate")
	assert.Equal(t, "max_cost", reason)
}

func TestIsSessionFinishedFromState_SignalB_LockGoneWithMessages(t *testing.T) {
	sess := coresession.Session{ID: "s1"} // no EndedReason
	msgs := []message.Message{{ID: "m1"}}
	done, reason := isSessionFinishedFromState(sess, nil, msgs, nil, false)
	assert.True(t, done)
	assert.Equal(t, "lock_released", reason)
}

func TestIsSessionFinishedFromState_SignalB_LockGoneButNoMessagesYet(t *testing.T) {
	// Race guard: lock missing + zero messages may mean the acquirer
	// has opened but not yet written. Don't terminate.
	sess := coresession.Session{ID: "s1"}
	done, reason := isSessionFinishedFromState(sess, nil, nil, nil, false)
	assert.False(t, done, "lock gone but no messages yet must not terminate (race guard)")
	assert.Equal(t, "", reason)
}

func TestIsSessionFinishedFromState_SignalC_AssistantEndTurn(t *testing.T) {
	sess := coresession.Session{ID: "s1"}
	msg := message.Message{
		ID:   "m1",
		Role: message.Assistant,
		Parts: []message.ContentPart{
			message.Finish{Reason: message.FinishReasonEndTurn, Partial: false},
		},
	}
	done, reason := isSessionFinishedFromState(sess, nil, []message.Message{msg}, nil, false)
	assert.True(t, done)
	assert.Equal(t, "end_turn", reason)
}

func TestIsSessionFinishedFromState_SignalC_AssistantMaxTokens(t *testing.T) {
	sess := coresession.Session{ID: "s1"}
	msg := message.Message{
		ID:   "m1",
		Role: message.Assistant,
		Parts: []message.ContentPart{
			message.Finish{Reason: message.FinishReasonMaxTokens, Partial: false},
		},
	}
	done, reason := isSessionFinishedFromState(sess, nil, []message.Message{msg}, nil, false)
	assert.True(t, done, "max_tokens is a terminal finish reason")
	assert.Equal(t, "max_tokens", reason)
}

func TestIsSessionFinishedFromState_SignalC_AssistantCanceledOrError(t *testing.T) {
	sess := coresession.Session{ID: "s1"}
	for _, r := range []message.FinishReason{
		message.FinishReasonCanceled,
		message.FinishReasonError,
	} {
		msg := message.Message{
			ID:    "m1",
			Role:  message.Assistant,
			Parts: []message.ContentPart{message.Finish{Reason: r, Partial: false}},
		}
		done, reason := isSessionFinishedFromState(sess, nil, []message.Message{msg}, nil, false)
		assert.True(t, done, "reason %q must terminate", r)
		assert.Equal(t, string(r), reason)
	}
}

func TestIsSessionFinishedFromState_SignalC_ToolUseDoesNotTerminate(t *testing.T) {
	// The agent ran a tool and is about to consume the result — that's
	// mid-loop, not end of session. The watch must keep polling.
	// BUT: with the lock dead and at least one message, signal (b) kicks
	// in and ends the watch with "lock_released" — that's correct, the
	// process exited before completing the loop.
	// Here we test the BEFORE-signal-(b) check: tool_use alone, with
	// lock alive (so signal (b) is blocked), must not terminate.
	sess := coresession.Session{ID: "s1"}
	msg := message.Message{
		ID:   "m1",
		Role: message.Assistant,
		Parts: []message.ContentPart{
			message.Finish{Reason: message.FinishReasonToolUse, Partial: false},
		},
	}
	done, reason := isSessionFinishedFromState(sess, nil, []message.Message{msg}, nil, true)
	assert.False(t, done, "tool_use is not a terminal finish reason")
	assert.Equal(t, "", reason)
}

func TestIsSessionFinishedFromState_SignalC_UnknownReasonDoesNotTerminate(t *testing.T) {
	// Unknown / unrecognised FinishReason strings (e.g. "stop" coming
	// from a tool-result row, or future provider-specific values) must
	// NOT trigger end of session — conservative default. Tested with
	// lock alive to isolate from signal (b).
	sess := coresession.Session{ID: "s1"}
	for _, r := range []message.FinishReason{
		message.FinishReason("stop"), // <-- the actual real-world bug
		message.FinishReason(""),
		message.FinishReasonUnknown,
		message.FinishReason("some_future_reason"),
	} {
		msg := message.Message{
			ID:    "m1",
			Role:  message.Assistant,
			Parts: []message.ContentPart{message.Finish{Reason: r, Partial: false}},
		}
		done, _ := isSessionFinishedFromState(sess, nil, []message.Message{msg}, nil, true)
		assert.False(t, done, "non-terminal reason %q must not end the watch", r)
	}
}

func TestIsSessionFinishedFromState_SignalC_PartialFinishIsNotEnd(t *testing.T) {
	// Streaming agents emit Partial=true Finish parts mid-stream.
	sess := coresession.Session{ID: "s1"}
	msg := message.Message{
		ID:   "m1",
		Role: message.Assistant,
		Parts: []message.ContentPart{
			message.Finish{Reason: message.FinishReasonEndTurn, Partial: true},
		},
	}
	done, reason := isSessionFinishedFromState(sess, nil, []message.Message{msg}, nil, true)
	assert.False(t, done, "Partial=true Finish parts must not terminate")
	assert.Equal(t, "", reason)
}

func TestIsSessionFinishedFromState_SignalC_ToolMessageFinishIsIgnored(t *testing.T) {
	// THE bug this whole patch was written for: a tool-result row
	// (Role=Tool) carries a Finish part with Reason="stop" because the
	// tool subprocess exited. The watch must NOT mistake that for end of
	// session. Tested with lock alive so signal (b) is out of the way.
	sess := coresession.Session{ID: "s1"}
	msgs := []message.Message{
		{
			ID:    "m1",
			Role:  message.Assistant,
			Parts: []message.ContentPart{message.Finish{Reason: message.FinishReasonToolUse, Partial: false}},
		},
		{
			ID:   "m2",
			Role: message.Tool,
			Parts: []message.ContentPart{
				message.ToolResult{ToolCallID: "tc1", Name: "bash", Content: "done"},
				message.Finish{Reason: message.FinishReason("stop"), Partial: false},
			},
		},
	}
	done, reason := isSessionFinishedFromState(sess, nil, msgs, nil, true)
	assert.False(t, done, "tool-result Finish (even with reason=stop) must be ignored")
	assert.Equal(t, "", reason)
}

func TestIsSessionFinishedFromState_SignalC_ScansBackPastToolMessages(t *testing.T) {
	// If the latest message is a Tool but the latest ASSISTANT before
	// it has a terminal Finish, that still counts as end of session
	// (with lock dead). The walk-backwards logic must find it.
	sess := coresession.Session{ID: "s1"}
	msgs := []message.Message{
		{
			ID:    "m1",
			Role:  message.Assistant,
			Parts: []message.ContentPart{message.Finish{Reason: message.FinishReasonEndTurn, Partial: false}},
		},
		{
			ID:   "m2",
			Role: message.Tool,
			Parts: []message.ContentPart{
				message.ToolResult{ToolCallID: "tc1", Name: "bash", Content: "ok"},
				message.Finish{Reason: message.FinishReason("stop"), Partial: false},
			},
		},
	}
	done, reason := isSessionFinishedFromState(sess, nil, msgs, nil, false)
	assert.True(t, done, "must walk back past trailing Tool message to the Assistant end_turn")
	assert.Equal(t, "end_turn", reason)
}

func TestIsSessionFinishedFromState_NoSignals(t *testing.T) {
	// Live session: row has no EndedReason, lock alive, no Finish part
	// yet. The loop must keep polling.
	sess := coresession.Session{ID: "s1"}
	msg := message.Message{ID: "m1", Role: message.Assistant}
	done, reason := isSessionFinishedFromState(sess, nil, []message.Message{msg}, nil, true)
	assert.False(t, done)
	assert.Equal(t, "", reason)
}

func TestIsSessionFinishedFromState_TransientErrorsWithLiveLockDoNotTerminate(t *testing.T) {
	// A DB hiccup on either Sessions.Get or Messages.List must NOT end
	// the watch loop while the process is alive — it should keep
	// polling and try again next tick.
	sess := coresession.Session{}
	done, reason := isSessionFinishedFromState(sess, errors.New("db down"), nil, errors.New("db down"), true)
	assert.False(t, done, "transient DB errors with live lock must not terminate")
	assert.Equal(t, "", reason)
}

func TestIsSessionFinishedFromState_SignalAWinsOverOthers(t *testing.T) {
	// EndedReason is the authoritative end label. When both are set
	// (lock dead) it wins over a parallel terminal Finish part.
	sess := coresession.Session{ID: "s1", EndedReason: "cancelled"}
	msg := message.Message{
		ID:   "m1",
		Role: message.Assistant,
		Parts: []message.ContentPart{
			message.Finish{Reason: message.FinishReasonEndTurn, Partial: false},
		},
	}
	done, reason := isSessionFinishedFromState(sess, nil, []message.Message{msg}, nil, false)
	assert.True(t, done)
	assert.Equal(t, "cancelled", reason)
}

func TestIsTerminalFinishReason(t *testing.T) {
	terminal := []message.FinishReason{
		message.FinishReasonEndTurn,
		message.FinishReasonMaxTokens,
		message.FinishReasonCanceled,
		message.FinishReasonError,
	}
	for _, r := range terminal {
		assert.True(t, isTerminalFinishReason(r), "%q must be terminal", r)
	}
	nonTerminal := []message.FinishReason{
		message.FinishReasonToolUse,
		message.FinishReasonUnknown,
		message.FinishReason(""),
		message.FinishReason("stop"),
		message.FinishReason("future_reason_we_dont_know_yet"),
	}
	for _, r := range nonTerminal {
		assert.False(t, isTerminalFinishReason(r), "%q must NOT be terminal", r)
	}
}

func TestFormatWatchSummary_Full(t *testing.T) {
	created := time.Date(2026, 5, 26, 14, 0, 0, 0, time.UTC)
	now := created.Add(3*time.Minute + 45*time.Second)
	sess := coresession.Session{
		ID:               "abc-123",
		Title:            "fix windows kill",
		PromptTokens:     12345,
		CompletionTokens: 678,
		OwnCost:          0.1234,
		CreatedAt:        created.Unix(),
	}
	out := formatWatchSummary(sess, sess.OwnCost, "stop", now)
	assert.Contains(t, out, "--- session ended ---")
	assert.Contains(t, out, "id:       abc-123")
	assert.Contains(t, out, "title:    fix windows kill")
	assert.Contains(t, out, "reason:   stop")
	assert.Contains(t, out, "duration: 3m45s")
	assert.Contains(t, out, "tokens:   13,023 (prompt 12,345 + completion 678)")
	assert.Contains(t, out, "cost:     $0.1234")
	assert.NotContains(t, out, "budget", "no budget set → no budget line segment")
	// Sanity: starts with a blank-line separator so it reads cleanly after
	// the live message stream.
	assert.True(t, strings.HasPrefix(out, "\n"), "must lead with blank line")
}

func TestFormatWatchSummary_WithBudget(t *testing.T) {
	sess := coresession.Session{
		ID:            "s1",
		OwnCost:       0.05,
		BudgetMaxCost: 1.0,
	}
	out := formatWatchSummary(sess, sess.OwnCost, "max_cost", time.Now())
	assert.Contains(t, out, "cost:     $0.0500 / $1.0000 budget")
}

func TestFormatWatchSummary_NoTitle(t *testing.T) {
	sess := coresession.Session{ID: "s1"}
	out := formatWatchSummary(sess, sess.OwnCost, "stop", time.Now())
	assert.NotContains(t, out, "title:", "empty title must be omitted entirely")
	assert.Contains(t, out, "id:       s1")
}

// The MaxPidFallbackAge PID-reuse bound (task #241) is GONE under the
// R-ACT-2 lock enum (D10): a readable record naming an alive PID is held
// whatever the lock's age. CHANGED EXPECTATION: the reuse scenario #241
// guarded now reports lockAlive=true; the risk (an OS-recycled PID pinning a
// killed run's lock as alive) is accepted by the architect's decision.
//
// Revert-check: re-adding an mtime bound to the lock reader breaks
// TestInspectSessionLockFact and this test.
func TestIsSessionFinished_AgedLockWithLivePIDIsAlive(t *testing.T) {
	a, dataDir, _ := cmdtest.NewActivityCmdApp(t)

	ctx := context.Background()
	sess, err := a.Sessions.CreateWithID(ctx, "watch-pid-reuse", "regression title")
	require.NoError(t, err)

	lk, err := sessionlock.TryAcquireSessionLock(dataDir, sess.ID)
	require.NoError(t, err)
	defer lk.Release()
	require.True(t, procinfo.IsProcessAlive(lk.HolderPID), "helper process must still be alive for this test to be meaningful")

	staleTime := time.Now().Add(-(sessionlock.MaxPidFallbackAge + 5*time.Second))
	require.NoError(t, os.Chtimes(lk.Path, staleTime, staleTime),
		"back-dating mtime: the enum must not depend on it")

	st, _ := isSessionFinished(ctx, a, sess.ID)
	assert.True(t, st.lockAlive, "an alive recorded PID is held, whatever the lock's age (D10)")
}

func TestFormatWatchSummary_NoCreatedAt(t *testing.T) {
	// Session with CreatedAt == 0 (e.g. a synthetic / unreal session)
	// should not panic on time.Unix and should print a 0s duration.
	sess := coresession.Session{ID: "s1", CreatedAt: 0}
	out := formatWatchSummary(sess, sess.OwnCost, "stop", time.Now())
	assert.Contains(t, out, "duration: 0s")
}

func TestFormatWatchInt(t *testing.T) {
	cases := []struct {
		in   int64
		want string
	}{
		{0, "0"},
		{42, "42"},
		{999, "999"},
		{1000, "1,000"},
		{12345, "12,345"},
		{1234567, "1,234,567"},
		{1000000000, "1,000,000,000"},
	}
	for _, c := range cases {
		assert.Equal(t, c.want, formatWatchInt(c.in), "input=%d", c.in)
	}
}

func TestFormatAge(t *testing.T) {
	// Watch and both pickers use sesskit.FormatDurationShort; keep its boundary
	// cases covered at 60s and 3600s.
	assert.Equal(t, "0s", sesskit.FormatDurationShort(0))
	assert.Equal(t, "30s", sesskit.FormatDurationShort(30*time.Second))
	assert.Equal(t, "59s", sesskit.FormatDurationShort(59*time.Second))
	assert.Equal(t, "1m0s", sesskit.FormatDurationShort(60*time.Second))
	assert.Equal(t, "5m30s", sesskit.FormatDurationShort(5*time.Minute+30*time.Second))
	assert.Equal(t, "1h0m", sesskit.FormatDurationShort(time.Hour))
	assert.Equal(t, "2h15m", sesskit.FormatDurationShort(2*time.Hour+15*time.Minute))
	assert.Equal(t, "48h0m", sesskit.FormatDurationShort(48*time.Hour))
}

// --- resume-race guard (decideWatchExit) -----------------------------------
//
// Regression cover for a false "--- session ended ---" summary printed by
// `rush sessions watch` against a session that was in fact just being
// resumed. `rush run --session <id>` on an existing session clears the
// previous run's ended_reason only after the app boots, so an orchestrator
// that launches the run and immediately starts watching sees, for a few
// seconds: no lock for the new run yet + the PREVIOUS run's terminal state
// still in the DB. Observed live on r24-8-dealloc-batch-internals, where
// `sessions why` reported the session alive with a 5s-old heartbeat right
// after watch had already "completed".

func TestDecideWatchExit_NotDoneKeepsWatching(t *testing.T) {
	st := watchState{done: false, lockAlive: true}
	assert.Equal(t, watchKeepWatching, decideWatchExit(st, true, time.Second, time.Second))
}

func TestDecideWatchExit_TrustsEndAfterSeeingSessionAlive(t *testing.T) {
	// The normal "watch a running session until it finishes" path: we saw
	// the lock heartbeating at some point, so the end is real and must be
	// acted on with NO grace delay.
	st := watchState{done: true, lockAlive: false, lastActivity: time.Now().Unix()}
	assert.Equal(t, watchExit, decideWatchExit(st, true, time.Second, time.Second))
}

func TestDecideWatchExit_WaitsOutTheResumeRace(t *testing.T) {
	// The bug: freshly started watch, never saw a live lock, DB looks
	// terminal, and the session was touched moments ago — i.e. a run is
	// very likely booting into it right now. Must NOT exit.
	st := watchState{done: true, lockAlive: false, lastActivity: time.Now().Unix()}
	assert.Equal(t, watchWaitForStart,
		decideWatchExit(st, false, 2*time.Second, 3*time.Second))
}

func TestDecideWatchExit_GivesUpWaitingAfterGrace(t *testing.T) {
	// The grace is bounded: if no run has shown up by then, the terminal
	// state was genuine after all and watch must still print its summary.
	st := watchState{done: true, lockAlive: false, lastActivity: time.Now().Unix()}
	assert.Equal(t, watchExit,
		decideWatchExit(st, false, watchStartGrace+time.Second, 3*time.Second))
}

func TestDecideWatchExit_LongIdleSessionExitsImmediately(t *testing.T) {
	// No UX regression for `sessions watch <old-session>`: a session nothing
	// has touched for over a minute cannot be mid-boot, so the summary is
	// printed at once rather than after watchStartGrace.
	st := watchState{done: true, lockAlive: false}
	assert.Equal(t, watchExit,
		decideWatchExit(st, false, time.Second, watchIdleForSure+time.Second))
}

func TestDecideWatchExit_GraceBoundaryIsInclusive(t *testing.T) {
	// Exactly at the grace boundary we stop waiting — an off-by-one here
	// would leave the loop stuck in watchWaitForStart forever.
	st := watchState{done: true, lockAlive: false, lastActivity: time.Now().Unix()}
	assert.Equal(t, watchExit,
		decideWatchExit(st, false, watchStartGrace, time.Second))
}

func TestSessionsWatch_RunE_UnderHeldWriterInitLock(t *testing.T) {
	tmp := cmdtest.IsolateConfigEnvForTests(t)
	workDir := t.TempDir()
	orig, err := os.Getwd()
	require.NoError(t, err)
	require.NoError(t, os.Chdir(workDir))
	t.Cleanup(func() { _ = os.Chdir(orig) })

	dataDir := filepath.Join(tmp, "watch-observer-data")
	ctx := context.Background()
	conn, err := db.Connect(ctx, dataDir)
	require.NoError(t, err)
	q := db.New(conn)
	svc := coresession.NewService(q, conn)
	sess, err := svc.CreateWithID(ctx, "watch-observer-locked", "watch under a held writer-init lock")
	require.NoError(t, err)
	// One message, no lock file, no live work: the watch ends immediately
	// with the lock_released verdict, so the run is bounded by construction.
	_, err = message.NewService(q).Create(ctx, sess.ID, message.CreateMessageParams{
		Role: message.User, Parts: []message.ContentPart{message.TextContent{Text: "hello"}},
	})
	require.NoError(t, err)
	require.NoError(t, db.Release(dataDir))

	watchCmd := NewSessionsWatchCmd()
	if f := watchCmd.Flags().Lookup("debug"); f == nil {
		watchCmd.Flags().Bool("debug", false, "")
	}
	if f := watchCmd.Flags().Lookup("data-dir"); f == nil {
		watchCmd.Flags().String("data-dir", "", "")
	}
	require.NoError(t, watchCmd.Flags().Set("data-dir", dataDir))

	// Hold the exact lock setupApp blocks on: <dataDir>/writer-init.lock.
	lk, err := filelock.TryAcquireFileLock(filepath.Join(dataDir, "writer-init.lock"))
	require.NoError(t, err, "test must hold the writer-init lock itself")
	defer func() { _ = lk.Release() }()

	runCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	watchCmd.SetContext(runCtx)

	started := time.Now()
	_, stderr := cmdtest.CaptureStdoutAndStderr(t, func() {
		require.NoError(t, watchCmd.RunE(watchCmd, []string{sess.ID}))
	})
	require.Less(t, time.Since(started), 20*time.Second,
		"the observer path must not wait on the writer-init lock")
	require.True(t, strings.Contains(stderr, sess.ID),
		"watch under a held writer-init lock must still resolve the seeded session; stderr:\n%s", stderr)
	require.Contains(t, stderr, "--- session ended ---")
}

func TestSessionsWatch_RunE_RelativeCwdSelectsSameStore(t *testing.T) {
	tmp := cmdtest.IsolateConfigEnvForTests(t)
	base := filepath.Join(tmp, "base")
	ws := filepath.Join(base, "ws")
	require.NoError(t, os.MkdirAll(ws, 0o755))
	dataDir := filepath.Join(tmp, "watch-relative-cwd-data")

	ctx := context.Background()
	conn, err := db.Connect(ctx, dataDir)
	require.NoError(t, err)
	q := db.New(conn)
	svc := coresession.NewService(q, conn)
	sess, err := svc.CreateWithID(ctx, "watch-relative-cwd", "seeded for the relative cwd run")
	require.NoError(t, err)
	// One message, no lock file, no live work: the watch ends immediately.
	_, err = message.NewService(q).Create(ctx, sess.ID, message.CreateMessageParams{
		Role: message.User, Parts: []message.ContentPart{message.TextContent{Text: "hello"}},
	})
	require.NoError(t, err)
	require.NoError(t, db.Release(dataDir))

	watchCmd := NewSessionsWatchCmd()
	if f := watchCmd.Flags().Lookup("debug"); f == nil {
		watchCmd.Flags().Bool("debug", false, "")
	}
	if f := watchCmd.Flags().Lookup("data-dir"); f == nil {
		watchCmd.Flags().String("data-dir", "", "")
	}
	require.NoError(t, watchCmd.Flags().Set("data-dir", dataDir))
	if f := watchCmd.Flags().Lookup("cwd"); f == nil {
		watchCmd.Flags().String("cwd", "", "")
	}

	orig, err := os.Getwd()
	require.NoError(t, err)
	require.NoError(t, os.Chdir(base))
	t.Cleanup(func() { _ = os.Chdir(orig) })

	for _, tc := range []struct{ name, cwd string }{
		{"relative cwd", "ws"},
		{"absolute cwd", ws},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.NoError(t, watchCmd.Flags().Set("cwd", tc.cwd))
			watchCmd.SetContext(context.Background())
			_, stderr := cmdtest.CaptureStdoutAndStderr(t, func() {
				require.NoError(t, watchCmd.RunE(watchCmd, []string{sess.ID}))
			})
			require.Contains(t, stderr, sess.ID,
				"%s must resolve and watch the seeded session; stderr:\n%s", tc.name, stderr)
			require.Contains(t, stderr, "--- session ended ---")
			// ResolveCwd moved the process; move back for TempDir cleanup.
			require.NoError(t, os.Chdir(base))
		})
	}
}

// seedLockedWorkspaceWatch plants a workspace-local settings lock
// (sync_rev) in workDir/.rush/rush.json — the same refusal source the
// writer path's CheckProcessPassword reads.
func seedLockedWorkspaceWatch(t *testing.T, workDir, password string) {
	t.Helper()
	doc := `{"providers":{"zai":{"api_key":"k"}},"sync_rev":"` + config.HashPassword(password) + `"}`
	require.NoError(t, os.MkdirAll(filepath.Join(workDir, ".rush"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(workDir, ".rush", "rush.json"), []byte(doc), 0o600))
}

// Task #402 lane 2: `sessions watch` applies the same workspace-local
// process-password rule as the writer path (CheckProcessPassword), via the
// strictly read-only gate — no config.Init, no Load, no DB, no locks.
func TestSessionsWatch_RunE_PasswordGateReadOnly(t *testing.T) {
	tmp := cmdtest.IsolateConfigEnvForTests(t)
	ws := filepath.Join(tmp, "ws")
	require.NoError(t, os.MkdirAll(ws, 0o755))
	seedLockedWorkspaceWatch(t, ws, "wspass")
	dataDir := filepath.Join(tmp, "watch-pw-data")

	ctx := context.Background()
	conn, err := db.Connect(ctx, dataDir)
	require.NoError(t, err)
	q := db.New(conn)
	svc := coresession.NewService(q, conn)
	sess, err := svc.CreateWithID(ctx, "watch-pw-row", "seeded for the watch password gate")
	require.NoError(t, err)
	// One message, no lock file, no live work: the watch ends immediately.
	_, err = message.NewService(q).Create(ctx, sess.ID, message.CreateMessageParams{
		Role: message.User, Parts: []message.ContentPart{message.TextContent{Text: "hello"}},
	})
	require.NoError(t, err)
	require.NoError(t, db.Release(dataDir))

	watchCmd := NewSessionsWatchCmd()
	for _, flag := range []string{"debug", "data-dir", "cwd", "password"} {
		if watchCmd.Flags().Lookup(flag) == nil {
			watchCmd.Flags().String(flag, "", "")
		}
	}
	require.NoError(t, watchCmd.Flags().Set("data-dir", dataDir))
	require.NoError(t, watchCmd.Flags().Set("cwd", ws))

	orig, err := os.Getwd()
	require.NoError(t, err)
	require.NoError(t, os.Chdir(tmp))
	t.Cleanup(func() { _ = os.Chdir(orig) })

	t.Run("wrong local password refused read-only", func(t *testing.T) {
		require.NoError(t, watchCmd.Flags().Set("password", "wrong"))
		watchCmd.SetContext(context.Background())
		var runErr error
		cmdtest.CaptureStdoutAndStderr(t, func() {
			runErr = watchCmd.RunE(watchCmd, []string{sess.ID})
		})
		require.Error(t, runErr, "a wrong workspace-local password must refuse the command")
		require.ErrorIs(t, runErr, settings.ErrWrongPassword,
			"the refusal must be the same ErrWrongPassword the writer path returns")
		matches, _ := filepath.Glob(filepath.Join(tmp, "global-data", "audit-*.jsonl"))
		require.NotEmpty(t, matches, "the refusal must write the command_denied audit event")
		auditBytes, rerr := os.ReadFile(matches[len(matches)-1])
		require.NoError(t, rerr)
		require.Contains(t, string(auditBytes), "command_denied")
		require.Contains(t, string(auditBytes), "wrong password")
	})

	t.Run("correct password passes", func(t *testing.T) {
		require.NoError(t, watchCmd.Flags().Set("password", "wspass"))
		watchCmd.SetContext(context.Background())
		_, stderr := cmdtest.CaptureStdoutAndStderr(t, func() {
			require.NoError(t, watchCmd.RunE(watchCmd, []string{sess.ID}))
		})
		require.Contains(t, stderr, "--- session ended ---")
	})

	t.Run("no password passes", func(t *testing.T) {
		require.NoError(t, watchCmd.Flags().Set("password", ""))
		watchCmd.SetContext(context.Background())
		_, stderr := cmdtest.CaptureStdoutAndStderr(t, func() {
			require.NoError(t, watchCmd.RunE(watchCmd, []string{sess.ID}))
		})
		require.Contains(t, stderr, "--- session ended ---")
	})
}

// Task #402 P: with no --data-dir, the store must be selected through the
// project config found under the resolved cwd — resolved exactly once per
// command. A path that resolves --cwd twice reads the project config from
// <ws>/<cwd-flag>/ instead and falls back to the default data dir, where no
// store exists, so the command fails.
func TestSessionsWatch_RunE_RelativeCwdProjectConfigDataDir(t *testing.T) {
	tmp := cmdtest.IsolateConfigEnvForTests(t)
	base := filepath.Join(tmp, "base")
	ws := filepath.Join(base, "ws")
	require.NoError(t, os.MkdirAll(filepath.Join(ws, ".rush"), 0o755))
	dataDir := filepath.Join(tmp, "watch-pcfg-relative-data")

	ctx := context.Background()
	conn, err := db.Connect(ctx, dataDir)
	require.NoError(t, err)
	q := db.New(conn)
	svc := coresession.NewService(q, conn)
	sess, err := svc.CreateWithID(ctx, "watch-pcfg-relative", "seeded for the project-config relative cwd run")
	require.NoError(t, err)
	// One message, no lock file, no live work: the watch ends immediately.
	_, err = message.NewService(q).Create(ctx, sess.ID, message.CreateMessageParams{
		Role: message.User, Parts: []message.ContentPart{message.TextContent{Text: "hello"}},
	})
	require.NoError(t, err)
	require.NoError(t, db.Release(dataDir))

	doc := `{"options":{"data_directory":` + strconv.Quote(dataDir) + `}}`
	require.NoError(t, os.WriteFile(filepath.Join(ws, ".rush", "rush.json"), []byte(doc), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(ws, "rush.json"), []byte(doc), 0o600))

	watchCmd := NewSessionsWatchCmd()
	for _, flag := range []string{"debug", "data-dir", "cwd"} {
		if watchCmd.Flags().Lookup(flag) == nil {
			watchCmd.Flags().String(flag, "", "")
		}
	}
	require.NoError(t, watchCmd.Flags().Set("data-dir", ""))

	orig, err := os.Getwd()
	require.NoError(t, err)
	require.NoError(t, os.Chdir(base))
	t.Cleanup(func() { _ = os.Chdir(orig) })

	require.NoError(t, watchCmd.Flags().Set("cwd", "ws"))
	watchCmd.SetContext(context.Background())
	_, stderr := cmdtest.CaptureStdoutAndStderr(t, func() {
		require.NoError(t, watchCmd.RunE(watchCmd, []string{sess.ID}),
			"the relative --cwd must resolve once and select the store named by ws's project config")
	})
	require.Contains(t, stderr, "--- session ended ---")
	// ResolveCwd moved the process; move back for TempDir cleanup.
	require.NoError(t, os.Chdir(base))
}

func watchTestActivity(state sesskit.DelegationActivityState, worker, wait string) *sesskit.DelegationActivity {
	a := &sesskit.DelegationActivity{State: state, WaitKind: wait}
	if worker != "" {
		a.Worker = &sesskit.DelegationActivityWorker{Hash: worker}
	}
	return a
}

// TestWatchActivityDue_AttachAndThrottle pins the refresh cadence: attach,
// then at most one refresh per 30s tick, never per transcript line.
func TestWatchActivityDue_AttachAndThrottle(t *testing.T) {
	t.Parallel()
	now := time.Unix(2_000_000_000, 0)
	require.True(t, watchActivityDue(time.Time{}, now, false), "a zero last refresh is the attach")
	require.True(t, watchActivityDue(now.Add(-time.Second), now, true), "attach always refreshes")
	require.False(t, watchActivityDue(now.Add(-29*time.Second), now, false), "29s is inside the 30s tick")
	require.True(t, watchActivityDue(now.Add(-30*time.Second), now, false), "the named 30s tick refreshes")
}

// TestWatchActivityKey_DeduplicatesRenderedAge pins that a growing age alone
// does not change the key; state, worker and wait kind do.
func TestWatchActivityKey_DeduplicatesRenderedAge(t *testing.T) {
	t.Parallel()
	base := watchTestActivity(sesskit.DelegationActive, "91ad2c07", "tool:read")
	same := watchTestActivity(sesskit.DelegationActive, "91ad2c07", "tool:read")
	same.Worker.ActivityAgeS = agePtrWatch(600)
	same.Reason = "worker active (view 10m ago)"
	require.Equal(t, watchActivityKey(base), watchActivityKey(same),
		"a rendered age change must not repeat the line")

	require.NotEqual(t, watchActivityKey(base),
		watchActivityKey(watchTestActivity(sesskit.DelegationStalled, "91ad2c07", "tool:read")),
		"crossing the silence threshold is a state change")
	require.NotEqual(t, watchActivityKey(base),
		watchActivityKey(watchTestActivity(sesskit.DelegationActive, "deadbeef", "tool:read")),
		"a different named worker is a change")
	require.NotEqual(t, watchActivityKey(base),
		watchActivityKey(watchTestActivity(sesskit.DelegationActive, "91ad2c07", "answer")),
		"a different wait kind is a change")
}

func agePtrWatch(v int64) *int64 { return &v }

// TestWatchActivityEmitter_OneSilenceTransition proves the loop's emit path:
// active -> stalled prints one silence-transition line, and age-only updates
// print nothing.
func TestWatchActivityEmitter_OneSilenceTransition(t *testing.T) {
	t.Parallel()
	mk := func(state sesskit.DelegationActivityState, reason string, age int64) *sesskit.DelegationActivity {
		a := watchTestActivity(state, "91ad2c07", "tool:read")
		a.Reason = reason
		a.Worker.ActivityAgeS = agePtrWatch(age)
		return a
	}
	var emitter watchActivityEmitter
	var lines []string
	for _, act := range []*sesskit.DelegationActivity{
		mk(sesskit.DelegationActive, "worker active (view 6s ago)", 6),
		mk(sesskit.DelegationActive, "worker active (view 1m6s ago)", 66),
		mk(sesskit.DelegationStalled, "no recorded worker activity for 20m; process alive", 1200),
		mk(sesskit.DelegationStalled, "no recorded worker activity for 21m; process alive", 1260),
	} {
		if line := emitter.line(act); line != "" {
			lines = append(lines, line)
		}
	}
	require.Len(t, lines, 2, "one line at attach plus one transition; no age-only repeats")
	require.Contains(t, lines[0], "active")
	require.Contains(t, lines[1], "stalled?")
}
