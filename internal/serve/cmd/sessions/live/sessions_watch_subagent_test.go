package sesslive

import (
	"bytes"
	"context"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/PHPCraftdream/rush/internal/app"
	"github.com/PHPCraftdream/rush/internal/serve/cmd/cli/cmdkit"
	"github.com/PHPCraftdream/rush/internal/serve/cmd/cli/cmdtest"
	locks "github.com/PHPCraftdream/rush/internal/serve/cmd/sessions/live/locks"
	"github.com/PHPCraftdream/rush/internal/serve/cmd/sessions/sesskit"
	sessview "github.com/PHPCraftdream/rush/internal/serve/cmd/sessions/view"
	coresession "github.com/PHPCraftdream/rush/internal/session/service"
	"github.com/PHPCraftdream/rush/internal/store/db"
	"github.com/PHPCraftdream/rush/internal/store/message"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestDescendantSessionIDs_ParallelSubAgents_BothVisible is the regression
// test for release task #297/#300 (commit 55eb2fc5): the live-tail loop used
// to follow only the SINGLE freshest descendant session
// (computeCallTreeActivity's DeepestSessionID), so when two sub-agents were
// delegated in parallel, whichever one wrote second-most-recently was
// completely invisible to `rush sessions watch` — the operator would see
// only one of the two working children, with no indication the other one
// existed at all.
//
// descendantSessionIDs replaces that single-freshest lookup with a real BFS
// over session.ListSubSessions, so the watch loop's per-tick sub-agent tail
// (liveTailSession's `for _, childID := range descendantSessionIDs(...)`
// loop) visits every live child, not just one.
//
// This test drives the REAL descendantSessionIDs against a real DB with two
// sibling children of the same parent (simulating two parallel "agent" tool
// delegations) plus a grandchild under one of them (a sub-agent that itself
// delegates further) — proving both same-level parallelism AND multi-level
// nesting are covered, which a single-freshest lookup could never surface
// regardless of which one happened to be newest.
func TestDescendantSessionIDs_ParallelSubAgents_BothVisible(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	conn, q := cmdtest.NewTestDB(t)
	s := coresession.NewService(q, conn)

	parent, err := s.Create(ctx, "parent with two parallel sub-agents")
	require.NoError(t, err)

	childA, err := s.CreateTaskSession(ctx, "msg1$$callA", parent.ID, "sub-agent A")
	require.NoError(t, err)
	childB, err := s.CreateTaskSession(ctx, "msg1$$callB", parent.ID, "sub-agent B")
	require.NoError(t, err)
	// A grandchild: sub-agent A itself delegates further. Only reachable by
	// walking MULTIPLE BFS levels, not just rootID's immediate children.
	grandchild, err := s.CreateTaskSession(ctx, "msgA$$callC", childA.ID, "sub-sub-agent")
	require.NoError(t, err)

	a := &app.App{Sessions: s}

	got := descendantSessionIDs(ctx, a, parent.ID)

	assert.ElementsMatch(t, []string{childA.ID, childB.ID, grandchild.ID}, got,
		"descendantSessionIDs must return EVERY descendant — both parallel siblings AND the "+
			"grandchild — not just whichever one a single-freshest lookup would have picked")

	// rootID itself must never appear in its own descendant list.
	assert.NotContains(t, got, parent.ID)
}

// TestDescendantSessionIDs_DepthCapPreventsCycleHang is the regression test
// for descendantSessionIDs' own defensive maxDepth guard: a live-tail loop
// runs on every poll tick for the lifetime of a `sessions watch` invocation,
// so an unbounded walk over corrupt/cyclic parent_session_id data (a
// child accidentally pointing back at an ancestor) would hang the CLI
// solid, defeating the entire point of a live-tail display. This test
// seeds a genuine cycle (impossible via CreateTaskSession's normal API, so
// forced directly through the session service's update path) and asserts
// the walk terminates and returns a bounded, non-exploding result instead
// of hanging or growing forever.
func TestDescendantSessionIDs_DepthCapPreventsCycleHang(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	conn, q := cmdtest.NewTestDB(t)
	s := coresession.NewService(q, conn)

	root, err := s.Create(ctx, "cycle root")
	require.NoError(t, err)
	// child's parent is root (CreateTaskSession's normal edge) — left
	// untouched below.
	child, err := s.CreateTaskSession(ctx, "msg$$call", root.ID, "cycle child")
	require.NoError(t, err)

	// Force ROOT's own parent to point at CHILD via a raw UPDATE, forming a
	// genuine mutual cycle: root -> child (via child's PRESERVED
	// parent_session_id = root.ID) and child -> root (via root's NEW
	// parent_session_id = child.ID). With a single-parent-per-row model,
	// this is the only construction where BOTH nodes of the cycle stay
	// reachable starting the walk from root: rewriting a DESCENDANT's
	// parent to point back up (the more "natural"-looking corruption)
	// necessarily severs that same descendant's edge FROM its reachable
	// ancestor, which was tried and confirmed to produce an unreachable
	// (hence untested) cycle instead. descendantSessionIDs must not be able
	// to trust application-level invariants alone — its own maxDepth guard
	// (see its doc comment) is the actual safety net a real "walked back
	// into an ancestor" data corruption would depend on.
	_, err = conn.ExecContext(ctx, `UPDATE sessions SET parent_session_id = ? WHERE id = ?`, child.ID, root.ID)
	require.NoError(t, err)

	a := &app.App{Sessions: s}

	done := make(chan []string, 1)
	go func() {
		done <- descendantSessionIDs(ctx, a, root.ID)
	}()

	select {
	case got := <-done:
		// The walk must terminate (proving the depth cap works) — bounded by
		// maxDepth, NOT exploding into an unbounded/duplicate-heavy result
		// despite the cycle (root and child re-discovering each other on
		// every level would otherwise grow linearly with depth forever).
		assert.LessOrEqual(t, len(got), 16,
			"descendantSessionIDs must respect its own maxDepth cap even against cyclic parent data")
		// Proves the walk did genuine traversal (not an empty/error
		// short-circuit that would vacuously satisfy the bound above).
		assert.Contains(t, got, child.ID, "the walk must still discover the real child before the cycle is hit")
	case <-time.After(5 * time.Second):
		t.Fatal("descendantSessionIDs hung on cyclic session data — its maxDepth guard did not terminate the walk")
	}
}

// TestPrintNewMessagesSince_EventDriven_NoRepeatOnUnchangedSession is the
// regression test for the core "real activity, not a timer pulse" contract
// (commit d0e13893 / 55eb2fc5): the OLD sub-agent display printed a
// "sub-agent active: activity Ns ago" line on every poll tick regardless of
// whether the child session had produced anything new, because the note
// embedded a live-updating age string that made the "only when changed"
// throttle never actually fire. printNewMessagesSince replaces that with a
// real diff against the child session's message history: nothing new means
// nothing printed, full stop — no note, no line, no output at all.
//
// This test calls printNewMessagesSince twice in a row with NO new message
// written to the child session in between (simulating multiple poll ticks
// while a sub-agent is between tool calls) and asserts the second call
// writes NOTHING — the defining behavioral difference from the old
// timer-driven pulse, which would have printed an (aging) note on every
// single tick regardless.
func TestPrintNewMessagesSince_EventDriven_NoRepeatOnUnchangedSession(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	conn, q := cmdtest.NewTestDB(t)
	s := coresession.NewService(q, conn)
	m := message.NewService(q)

	parent, err := s.Create(ctx, "parent")
	require.NoError(t, err)
	child, err := s.CreateTaskSession(ctx, "msg$$call", parent.ID, "sub-agent")
	require.NoError(t, err)

	_, err = m.Create(ctx, child.ID, message.CreateMessageParams{
		Role:  message.Assistant,
		Parts: []message.ContentPart{message.TextContent{Text: "doing the task"}, message.Finish{Reason: message.FinishReasonEndTurn}},
	})
	require.NoError(t, err)

	a := &app.App{Sessions: s, Messages: m}
	lastPrinted := map[string]string{}

	var buf1 bytes.Buffer
	printed1 := printNewMessagesSince(&buf1, ctx, a, child.ID, lastPrinted, time.Now())
	assert.True(t, printed1, "first call must backfill the child's existing message history")
	assert.NotEmpty(t, buf1.String())

	// Second call, same session, NO new message written — the "quiet tick"
	// every timer-pulse-driven implementation used to still print a line for.
	var buf2 bytes.Buffer
	printed2 := printNewMessagesSince(&buf2, ctx, a, child.ID, lastPrinted, time.Now())
	assert.False(t, printed2,
		"a tick with no new sub-agent activity must print NOTHING — this is the exact defect the fix "+
			"closed: the old timer-driven note re-rendered a live-updating age string every tick, so "+
			"'only print when changed' never actually throttled anything")
	assert.Empty(t, buf2.String(), "no bytes may be written to the writer on a quiet tick")

	// A THIRD call, after genuine new activity, must print again — proving
	// the quiet result above is because nothing changed, not because the
	// function is broken/stuck.
	//
	// created_at has ONLY second granularity (see message.service.Update's
	// time.Now().Unix() and the messages table's INTEGER column), so within
	// a fast test run this new message routinely lands in the SAME second
	// as the first. This USED to require forcing created_at strictly past
	// the first message's via a direct SQL UPDATE, because the old isAfter
	// fell back to comparing random UUIDs on a same-second tie — a
	// coinflip, not an order. Task #319 replaced that with indexByID, which
	// trusts ListMessagesBySession's own deterministic
	// (created_at ASC, rowid ASC) order instead of re-deriving one, so no
	// workaround is needed here anymore: this is now a same-second tie by
	// construction, run without any created_at manipulation, on purpose.
	_, err = m.Create(ctx, child.ID, message.CreateMessageParams{
		Role:  message.Assistant,
		Parts: []message.ContentPart{message.TextContent{Text: "found the answer"}, message.Finish{Reason: message.FinishReasonEndTurn}},
	})
	require.NoError(t, err)

	var buf3 bytes.Buffer
	printed3 := printNewMessagesSince(&buf3, ctx, a, child.ID, lastPrinted, time.Now())
	assert.True(t, printed3, "genuine new activity after a quiet tick must be printed")
	assert.Contains(t, buf3.String(), "found the answer")
}

func TestWatchDescendantUnfinishedAssistantWaitsForCompletion(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	conn, q := cmdtest.NewTestDB(t)
	s := coresession.NewService(q, conn)
	m := message.NewService(q)
	root, err := s.Create(ctx, "root")
	require.NoError(t, err)
	child, err := s.CreateTaskSession(ctx, "msg$$call", root.ID, "sub-agent")
	require.NoError(t, err)
	msg, err := m.Create(ctx, child.ID, message.CreateMessageParams{
		Role:  message.Assistant,
		Parts: []message.ContentPart{message.TextContent{Text: "partial"}},
	})
	require.NoError(t, err)
	a := &app.App{Sessions: s, Messages: m}
	cursor := map[string]string{}

	var initial bytes.Buffer
	assert.False(t, printNewMessagesSince(&initial, ctx, a, child.ID, cursor, time.Now()))
	assert.Empty(t, initial.String())
	assert.Empty(t, cursor[child.ID], "unfinished assistant ID must not advance the cursor")

	msg.Parts = []message.ContentPart{message.TextContent{Text: "completed answer"}, message.Finish{Reason: message.FinishReasonEndTurn}}
	require.NoError(t, m.Update(ctx, msg))
	var completed bytes.Buffer
	assert.True(t, printNewMessagesSince(&completed, ctx, a, child.ID, cursor, time.Now()))
	assert.Contains(t, completed.String(), "completed answer")
	assert.Equal(t, msg.ID, cursor[child.ID])

	var duplicate bytes.Buffer
	assert.False(t, printNewMessagesSince(&duplicate, ctx, a, child.ID, cursor, time.Now()))
	assert.Empty(t, duplicate.String(), "completed message must print exactly once")
}

func TestRootBackfillAndPollingWaitForAssistantCompletion(t *testing.T) {
	t.Parallel()
	unfinished := message.Message{ID: "assistant", Role: message.Assistant, Parts: []message.ContentPart{message.TextContent{Text: "partial"}}}
	finished := unfinished
	finished.Parts = []message.ContentPart{message.TextContent{Text: "complete"}, message.Finish{Reason: message.FinishReasonEndTurn}}
	callCtx := sessview.BuildToolCallContext(nil)
	lastPrinted := ""

	var backfill bytes.Buffer
	printNewRootMessages(&backfill, []message.Message{unfinished}, &lastPrinted, time.Now(), callCtx)
	assert.Empty(t, backfill.String())
	assert.Empty(t, lastPrinted)

	var poll bytes.Buffer
	printNewRootMessages(&poll, []message.Message{finished}, &lastPrinted, time.Now(), callCtx)
	assert.Contains(t, poll.String(), "complete")
	assert.Equal(t, finished.ID, lastPrinted)
}

// TestSubAgentWriter_PrefixesEveryLine proves the display half of the fix:
// output routed through a child session's writer is visually distinguishable
// from the parent's own stream (every line prefixed with "  [sub-agent
// <hash>] "), which is what lets an operator tell a delegation's live tool
// calls apart from the top-level session's own output in the combined
// stdout stream liveTailSession writes to.
func TestSubAgentWriter_PrefixesEveryLine(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer
	w := subAgentWriter(&buf, "child-session-id")

	n, err := w.Write([]byte("line one\nline two\n"))
	require.NoError(t, err)
	assert.Equal(t, len("line one\nline two\n"), n)

	out := buf.String()
	assert.Contains(t, out, "[sub-agent ")
	lines := splitNonEmptyLines(out)
	require.Len(t, lines, 2)
	for _, line := range lines {
		assert.Contains(t, line, "[sub-agent ", "every line must carry the sub-agent prefix, not just the first")
	}
	assert.Contains(t, lines[0], "line one")
	assert.Contains(t, lines[1], "line two")
}

func splitNonEmptyLines(s string) []string {
	var out []string
	start := 0
	for i := 0; i < len(s); i++ {
		if s[i] == '\n' {
			if line := s[start:i]; line != "" {
				out = append(out, line)
			}
			start = i + 1
		}
	}
	if start < len(s) {
		out = append(out, s[start:])
	}
	return out
}

// Tests for the watch loop's delegation-activity refresh/emit operation.
// They drive the same watchActivityLoop.refresh the liveTailSession loop
// calls, injecting tick times and activity outputs, and assert the loop call
// site itself is wired.
// TestWatchActivityLoop_RefreshCadenceAndTransitions pins the actual loop
// operation: one refresh on attach, at most one per 30s tick, one printed
// line per state/worker/wait-kind transition and never an age-only repeat.
func TestWatchActivityLoop_RefreshCadenceAndTransitions(t *testing.T) {
	t.Parallel()
	start := time.Unix(2_000_000_000, 0)
	mk := func(state sesskit.DelegationActivityState, worker, wait string, age int64) *sesskit.DelegationActivity {
		a := &sesskit.DelegationActivity{
			State:    state,
			Reason:   fmt.Sprintf("%s %ds", state, age),
			WaitKind: wait,
		}
		a.Worker = &sesskit.DelegationActivityWorker{Hash: worker, ActivityAgeS: &age}
		return a
	}
	// One output item per 30s refresh, starting with the attach at t=0.
	outputs := []*sesskit.DelegationActivity{
		mk(sesskit.DelegationActive, "91ad2c07", "tool:read", 6),     // t=0 attach -> line
		mk(sesskit.DelegationActive, "91ad2c07", "tool:read", 36),    // t=30 age only -> silent
		mk(sesskit.DelegationStalled, "91ad2c07", "tool:read", 1200), // t=60 state change -> line
		mk(sesskit.DelegationActive, "deadbeef", "tool:read", 5),     // t=90 worker change -> line
		mk(sesskit.DelegationActive, "deadbeef", "answer", 5),        // t=120 wait-kind change -> line
		mk(sesskit.DelegationStalled, "deadbeef", "answer", 1300),    // t=150 state change -> line
		mk(sesskit.DelegationStalled, "deadbeef", "answer", 1360),    // t=180 age only -> silent
	}
	reads := 0
	read := func() *sesskit.DelegationActivity {
		require.Less(t, reads, len(outputs), "refresh must not read more than once per 30s tick")
		a := outputs[reads]
		reads++
		return a
	}

	var loop watchActivityLoop
	var lines []string
	for tick := 0; tick <= 36; tick++ { // 5s loop ticks over 180s
		now := start.Add(time.Duration(tick) * 5 * time.Second)
		if line := loop.refresh(now, read); line != "" {
			lines = append(lines, line)
		}
		wantReads := 1 + tick*5/30
		if wantReads > len(outputs) {
			wantReads = len(outputs)
		}
		require.Equal(t, wantReads, reads, "tick %d (t=%ds): refresh cadence", tick, tick*5)
	}
	require.Equal(t, len(outputs), reads, "every 30s tick refreshed exactly once")
	require.Len(t, lines, 5, "attach + state + worker + wait-kind + state transitions only")
	require.Contains(t, lines[0], "active:", "attach prints the active line")
	require.Contains(t, lines[1], "stalled?:", "state transition prints stalled?")
	require.Contains(t, lines[4], "stalled?:", "later state transition prints again")
}

// TestLiveTailSession_WiresActivityLoopRefresh pins that the production loop
// in liveTailSession calls watchActivityLoop.refresh with the injected
// activity read and prints the returned line. Deleting that block fails here.
func TestLiveTailSession_WiresActivityLoopRefresh(t *testing.T) {
	t.Parallel()
	src, err := os.ReadFile("sessions_watch.go")
	require.NoError(t, err)
	f, err := parser.ParseFile(token.NewFileSet(), "sessions_watch.go", src, 0)
	require.NoError(t, err)
	var body *ast.BlockStmt
	for _, d := range f.Decls {
		if fn, ok := d.(*ast.FuncDecl); ok && fn.Name.Name == "liveTailSession" {
			body = fn.Body
			break
		}
	}
	require.NotNil(t, body, "liveTailSession must exist in sessions_watch.go")
	var refreshCall, readCall, printLine bool
	ast.Inspect(body, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		if sel, ok := call.Fun.(*ast.SelectorExpr); ok {
			if id, ok := sel.X.(*ast.Ident); ok {
				if id.Name == "activityLoop" && sel.Sel.Name == "refresh" {
					refreshCall = true
				}
				if id.Name == "fmt" && sel.Sel.Name == "Fprint" {
					for _, arg := range call.Args {
						if ident, ok := arg.(*ast.Ident); ok && ident.Name == "line" {
							printLine = true
						}
					}
				}
			}
		}
		if id, ok := call.Fun.(*ast.Ident); ok && id.Name == "watchDelegationActivity" {
			readCall = true
		}
		return true
	})
	require.True(t, refreshCall, "liveTailSession must call activityLoop.refresh")
	require.True(t, readCall, "liveTailSession must pass the activity read to refresh")
	require.True(t, printLine, "liveTailSession must print the refresh line")
}

// TestIsSessionFinished_HonorsConfiguredDataDir is the regression test for
// task #233 finding 3: `sessions watch` used to look for the session lock at
// filepath.Join(cwd, ".rush", "locks"), ignoring --data-dir / a configured
// data_directory. The lock lookup now comes from the app's own configuration
// (App.SessionActivity), so the property is pinned where it lives: an app
// booted with a data directory outside the cwd must see a live lock seeded
// ONLY there, and must not report the session finished although its
// ended_reason is set.
//
// The earlier version of this test drove the whole command and cancelled it
// after 10 s; the watch start grace (watchStartGrace, 15 s) holds a
// finished-looking session open for just as long when the lock is missed, so
// that test also passed with the lock lookup pointed at the wrong directory.
//
// Revert-check: pointing session.InspectSessionLockFact in
// internal/app/app_session_activity.go at another directory makes lockAlive
// false and this test fail.
func TestIsSessionFinished_HonorsConfiguredDataDir(t *testing.T) {
	tmp := cmdtest.IsolateConfigEnvForTests(t)

	workDir := t.TempDir()
	orig, err := os.Getwd()
	require.NoError(t, err)
	require.NoError(t, os.Chdir(workDir))
	t.Cleanup(func() { _ = os.Chdir(orig) })

	// Deliberately outside workDir entirely, so filepath.Join(cwd, ".rush")
	// (the pre-fix hardcoded guess) can never accidentally coincide with it.
	configuredDataDir := filepath.Join(tmp, "elsewhere-data")
	cmd := NewSessionsWatchCmd()
	cmd.Flags().String("data-dir", "", "")
	cmd.Flags().Bool("debug", false, "")
	cmd.Flags().StringP("cwd", "c", "", "")
	require.NoError(t, cmd.Flags().Set("data-dir", configuredDataDir))
	require.NoError(t, cmd.Flags().Set("cwd", ""))

	ctx := context.Background()
	cmd.SetContext(ctx)

	built, err := cmdkit.SetupApp(cmd)
	require.NoError(t, err)
	require.Equal(t, configuredDataDir, built.Config().Options.DataDirectory,
		"test setup assumption: resolved DataDirectory must equal the --data-dir we configured")
	t.Cleanup(func() {
		dataDir := built.Config().Options.DataDirectory
		built.Shutdown()
		_ = db.Release(dataDir)
		waitResetSQLiteHandleRelease(t, dataDir)
	})

	sess, err := built.Sessions.CreateWithID(ctx, "watch-configured-datadir-id", "regression title")
	require.NoError(t, err)
	require.NoError(t, built.Sessions.SetEndedReason(ctx, sess.ID, "max_cost"))

	// Sanity: with no lock anywhere the ended_reason alone ends the watch.
	st, reason := isSessionFinished(ctx, built, sess.ID)
	require.False(t, st.lockAlive)
	require.True(t, st.done, "setup assumption: a set ended_reason without a live lock is finished")
	require.Equal(t, "max_cost", reason)

	// Live-looking lock ONLY at the configured (non-cwd) data dir.
	lockPath := cmdtest.WriteLockFileAt(t, configuredDataDir, sess.ID, os.Getpid())
	now := time.Now()
	require.NoError(t, os.Chtimes(lockPath, now, now))

	// The WRONG (pre-fix) path must not exist.
	wrongPath := filepath.Join(workDir, ".rush", "locks", "session-"+locks.SanitiseSessionIDForFilename(sess.ID)+".lock")
	_, wrongStatErr := os.Stat(wrongPath)
	require.True(t, os.IsNotExist(wrongStatErr))

	st, _ = isSessionFinished(ctx, built, sess.ID)
	require.True(t, st.lockAlive, "the lock at the configured data dir must be seen as alive")
	require.False(t, st.done, "an alive lock at the configured data dir must keep the watch running despite ended_reason")
}
