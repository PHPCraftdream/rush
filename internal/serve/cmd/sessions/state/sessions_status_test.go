package sessstate

// Tests for `rush sessions status`: the one-shot machine truth snapshot.
// They drive the testable core (sessionsStatusSnapshot) directly with
// hand-built Apps, the same way tests drive explainWhy, and assert on the
// sessionStatusReport struct — including the honesty rule: unreadable or
// absent evidence is the literal "unknown", and a recorded ended_reason is
// never misreported as proof of physical process exit.

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/PHPCraftdream/rush/internal/app"
	"github.com/PHPCraftdream/rush/internal/serve/cmd/cli/cmdtest"
	"github.com/PHPCraftdream/rush/internal/serve/cmd/sessions/sesskit"
	"github.com/PHPCraftdream/rush/internal/serve/cmd/sessions/sessobs"
	coresession "github.com/PHPCraftdream/rush/internal/session/service"
	"github.com/PHPCraftdream/rush/internal/session/state/sessionfacts"
	"github.com/PHPCraftdream/rush/internal/session/state/sessionhosts"
	"github.com/PHPCraftdream/rush/internal/store/message"
	"github.com/stretchr/testify/require"
)

// sessionsStatusTestApp wires a hand-built App over the shared facts-test
// database the other sessions_* tests use, pointing the lock reader at
// dataDir.
func sessionsStatusTestApp(t *testing.T, dataDir string) (*app.App, coresession.Service) {
	t.Helper()
	conn, q := cmdtest.NewSessionFactsTestDB(t)
	s := coresession.NewService(q, conn)
	m := message.NewService(q)
	a := &app.App{Messages: m, Sessions: s, DB: func() *sql.DB { return conn }}
	a.SetDataDirForTest(dataDir)
	return a, s
}

// TestSessionsStatus_TurnHeldLock: a session lock held by a provably live
// PID (our own) is phase "turn" with process.alive exactly true from the
// real OS liveness probe, no driver PID, and — with a complete batch read
// and no roots at all — batch.terminal exactly true.
//
// Revert-check: treating a held lock as unknown, or consuming absent/ended
// evidence as death, fails the Alive, phase and sources assertions.
func TestSessionsStatus_TurnHeldLock(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	dataDir := t.TempDir()
	a, s := sessionsStatusTestApp(t, dataDir)
	sess, err := s.Create(ctx, "status held lock")
	require.NoError(t, err)

	cmdtest.WriteLockFileAt(t, dataDir, sess.ID, os.Getpid())

	rep, err := sessionsStatusSnapshot(ctx, a, dataDir, sess.ID, time.Now())
	require.NoError(t, err)
	require.Equal(t, "turn", rep.Phase)
	require.Equal(t, true, rep.Process.Alive)
	require.Nil(t, rep.Process.DriverPID)
	require.Contains(t, rep.Process.Evidence, "OS liveness probe")
	require.Contains(t, rep.Sources, "session_lock")
	require.Contains(t, rep.Sources, "session_db")
	require.Equal(t, true, rep.Batch.Terminal,
		"a complete read with zero roots is terminal: nothing pending")
	require.Empty(t, rep.Batch.Roots)
}

// TestSessionsStatus_EndedReasonIsNotProcessExit: a session whose only end
// evidence is a recorded ended_reason (no lock file, no driver marker,
// empty session) is phase "finished" with the exit reason carried, but
// process.alive MUST stay the literal string "unknown": a database fact is
// not proof a process exited.
//
// Revert-check: deriving Alive=false from ended_reason or lock absence
// alone — the exact misreport this command exists to prevent — fails the
// Alive and evidence assertions.
func TestSessionsStatus_EndedReasonIsNotProcessExit(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	dataDir := t.TempDir() // no locks dir: no lock file, no driver marker
	a, s := sessionsStatusTestApp(t, dataDir)
	sess, err := s.Create(ctx, "status ended reason")
	require.NoError(t, err)
	require.NoError(t, s.SetEndedReason(ctx, sess.ID, "end_turn"))

	rep, err := sessionsStatusSnapshot(ctx, a, dataDir, sess.ID, time.Now())
	require.NoError(t, err)
	require.Equal(t, "finished", rep.Phase)
	require.Equal(t, "end_turn", rep.ExitReason)
	require.Equal(t, "unknown", rep.Process.Alive,
		"a recorded ended_reason is a database fact, not proof of physical exit")
	require.NotEqual(t, false, rep.Process.Alive)
	require.NotEqual(t, true, rep.Process.Alive)
	require.Contains(t, rep.Process.Evidence, "not proof")
}

// TestSessionsStatus_CrashedDeadPIDIsProvenFalse: a lock recording a
// provably dead PID (999999) is a REAL probe result: phase "crashed" and
// process.alive exactly false, with the evidence naming the PID and saying
// the process is not alive.
//
// Revert-check: reporting a probed-dead holder as alive or as mere unknown
// fails the Alive and evidence assertions.
func TestSessionsStatus_CrashedDeadPIDIsProvenFalse(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	dataDir := t.TempDir()
	a, s := sessionsStatusTestApp(t, dataDir)
	sess, err := s.Create(ctx, "status dead pid")
	require.NoError(t, err)

	cmdtest.WriteLockFileAt(t, dataDir, sess.ID, 999999)
	a.SetDataDirForTest(dataDir)

	rep, err := sessionsStatusSnapshot(ctx, a, dataDir, sess.ID, time.Now())
	require.NoError(t, err)
	require.Equal(t, "crashed", rep.Phase)
	require.Equal(t, false, rep.Process.Alive)
	require.Nil(t, rep.Process.DriverPID)
	require.Contains(t, rep.Process.Evidence, "999999")
	require.Contains(t, rep.Process.Evidence, "not alive")
}

// TestSessionsStatus_LiveDelegationWaiting: a live batch delegation with a
// linked child session is phase "waiting" with the delegation counted as a
// live child, the sub-session walk seeing the child, and the held root
// making the batch verdict nonterminal.
//
// Revert-check: unwiring the batch live read (Terminal would flip to true)
// or the sub-session walk (Total would go nil or miss the child) fails
// these assertions.
func TestSessionsStatus_LiveDelegationWaiting(t *testing.T) {
	t.Parallel()

	a, _, _, _, dataDir := cmdtest.NewWhyDescendantTestApp(t)
	ctx := context.Background()
	parent, err := a.Sessions.Create(ctx, "status delegation root")
	require.NoError(t, err)
	child, err := a.Sessions.CreateTaskSession(ctx, "status-delegation-child", parent.ID, "worker")
	require.NoError(t, err)
	cmdtest.SeedCmdBatchDelegation(t, a.DB(), parent.ID, "status-fixture-host", "status-delegate-1", child.ID)

	rep, err := sessionsStatusSnapshot(ctx, a, dataDir, parent.ID, time.Now())
	require.NoError(t, err)
	require.Equal(t, "waiting", rep.Phase,
		"a live sub-agent delegation is the waiting phase")
	require.GreaterOrEqual(t, rep.Children.Live, 1)
	require.NotNil(t, rep.Children.Total)
	require.GreaterOrEqual(t, *rep.Children.Total, 1,
		"the sub-session walk must see the linked child session")
	require.Equal(t, false, rep.Batch.Terminal)
	require.GreaterOrEqual(t, len(rep.Batch.Roots), 1)
	require.True(t, rep.Batch.Roots[0].Held)
	require.Contains(t, rep.Sources, "batch_nodes")
	require.Contains(t, rep.Sources, "sub_sessions")
}

// TestSessionsStatus_HeldQuestionCounted: a pending child_question notice
// on a live delegation is counted in held_questions as exactly 1.
//
// Revert-check: dropping the PendingChildQuestions read silently zeroes the
// count (or nils it) and fails the assertion.
func TestSessionsStatus_HeldQuestionCounted(t *testing.T) {
	t.Parallel()

	a, _, _, store, dataDir := cmdtest.NewWhyDescendantTestApp(t)
	ctx := context.Background()
	parent, err := a.Sessions.Create(ctx, "status question root")
	require.NoError(t, err)
	child, err := a.Sessions.CreateTaskSession(ctx, "status-question-child", parent.ID, "worker")
	require.NoError(t, err)
	cmdtest.SeedCmdBatchDelegation(t, a.DB(), parent.ID, "status-fixture-host", "status-delegate-1", child.ID)
	insertChildQuestionNotice(t, store, parent.ID, child.ID, "status-delegate-1", "A or B?")

	rep, err := sessionsStatusSnapshot(ctx, a, dataDir, parent.ID, time.Now())
	require.NoError(t, err)
	require.NotNil(t, rep.Children.HeldQuestions,
		"a successful notice read is a count (possibly zero), never nil")
	require.Equal(t, 1, *rep.Children.HeldQuestions)
}

// TestSessionsStatus_HonestUnknownOnNoEvidence: a fresh session with no
// lock, no messages and no ended reason reads phase "idle",
// process.alive "unknown", nil activity age, nil last tool — and children
// total exactly 0: the walk SUCCEEDED and found nothing, which is not the
// same as the walk having failed.
//
// Revert-check: defaulting Alive to false (claiming exit without evidence)
// or Total to nil fails these assertions.
func TestSessionsStatus_HonestUnknownOnNoEvidence(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	dataDir := t.TempDir() // no locks dir: no heartbeat pulse either
	a, s := sessionsStatusTestApp(t, dataDir)
	sess, err := s.Create(ctx, "status fresh idle")
	require.NoError(t, err)

	rep, err := sessionsStatusSnapshot(ctx, a, dataDir, sess.ID, time.Now())
	require.NoError(t, err)
	require.Equal(t, "idle", rep.Phase)
	require.Equal(t, "unknown", rep.Process.Alive,
		"an absent lock and no driver prove nothing about the process")
	require.Nil(t, rep.SecondsSinceActivity)
	require.Nil(t, rep.LastTool)
	require.NotNil(t, rep.Children.Total)
	require.Equal(t, 0, *rep.Children.Total,
		"a succeeded walk over zero children is a real 0, not a failed nil")
}

// TestSessionsStatus_ConfiglessAppBatchUnknown: a configless App (no DB, no
// Messages, no Sessions) must degrade to unknowns with notes — never panic
// and never produce a definitive terminal answer for unreadable batch
// evidence.
//
// Revert-check: letting a configless read degrade to a definitive
// terminal/idle answer instead of unknown fails the batch assertions.
func TestSessionsStatus_ConfiglessAppBatchUnknown(t *testing.T) {
	t.Parallel()

	a := &app.App{}
	dataDir := t.TempDir()
	a.SetDataDirForTest(dataDir)

	rep, err := sessionsStatusSnapshot(context.Background(), a, dataDir, "configless-id", time.Now())
	require.NoError(t, err)
	require.Equal(t, "unknown", rep.Batch.Terminal)
	require.Empty(t, rep.Batch.Roots)
	require.Equal(t, "idle", rep.Phase, "an absent lock classifies idle, not dead")
	require.Equal(t, "unknown", rep.Process.Alive)
	mentionsDB := false
	for _, n := range rep.Notes {
		if strings.Contains(n, "no database handle") {
			mentionsDB = true
		}
	}
	require.True(t, mentionsDB, "a note must name the missing database handle; notes: %v", rep.Notes)
}

// TestSessionsStatus_TextRender: the text renderer surfaces the process and
// batch lines (the fields humans rely on) plus the phase, children and
// sources lines of the held-lock fixture.
//
// Revert-check: the renderer dropping the process or batch lines fails the
// containment assertions.
func TestSessionsStatus_TextRender(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	dataDir := t.TempDir()
	a, s := sessionsStatusTestApp(t, dataDir)
	sess, err := s.Create(ctx, "status text render")
	require.NoError(t, err)
	cmdtest.WriteLockFileAt(t, dataDir, sess.ID, os.Getpid())

	rep, err := sessionsStatusSnapshot(ctx, a, dataDir, sess.ID, time.Now())
	require.NoError(t, err)

	var buf bytes.Buffer
	renderSessionsStatusReport(&buf, rep)
	out := buf.String()
	require.Contains(t, out, "phase: turn")
	require.Contains(t, out, "process: alive")
	require.Contains(t, out, "children: live")
	require.Contains(t, out, "batch: terminal")
	require.Contains(t, out, "sources:")
}

// TestSessionsStatus_JSONRoundTrip: the report marshals to the documented
// wire shape (snake_case keys, tri-state booleans intact) and round-trips
// into the generic map an orchestrator script consumes.
//
// Revert-check: a JSON tag rename breaking the documented wire contract
// fails the key and value assertions.
func TestSessionsStatus_JSONRoundTrip(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	dataDir := t.TempDir()
	a, s := sessionsStatusTestApp(t, dataDir)
	sess, err := s.Create(ctx, "status json roundtrip")
	require.NoError(t, err)
	cmdtest.WriteLockFileAt(t, dataDir, sess.ID, os.Getpid())

	rep, err := sessionsStatusSnapshot(ctx, a, dataDir, sess.ID, time.Now())
	require.NoError(t, err)

	raw, err := json.Marshal(rep)
	require.NoError(t, err)
	var doc map[string]any
	require.NoError(t, json.Unmarshal(raw, &doc))
	require.Contains(t, doc, "session_id")
	require.Equal(t, sess.ID, doc["session_id"])
	require.Equal(t, "turn", doc["phase"])
	process, ok := doc["process"].(map[string]any)
	require.True(t, ok)
	require.Equal(t, true, process["alive"],
		"process.alive must marshal as a JSON boolean, not a string")
	batch, ok := doc["batch"].(map[string]any)
	require.True(t, ok)
	require.Equal(t, true, batch["terminal"],
		"batch.terminal must marshal as a JSON boolean, not a string")
	require.Contains(t, doc, "seconds_since_activity")
}

// TestSessionsStatus_ModelStepUsesProcessFacts checks actual report wiring from process facts.
// Revert-check: bypassing Process.Alive fails the interrupted/unknown State assertions.
func TestSessionsStatus_ModelStepUsesProcessFacts(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name      string
		deadPID   bool
		wantAlive any
		wantState string
	}{
		{name: "dead process", deadPID: true, wantAlive: false, wantState: "interrupted"},
		{name: "unknown process", wantAlive: "unknown", wantState: "unknown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			dataDir := t.TempDir()
			a, s := sessionsStatusTestApp(t, dataDir)
			sess, err := s.Create(ctx, "status model step process facts")
			require.NoError(t, err)
			if tc.deadPID {
				cmdtest.WriteLockFileAt(t, dataDir, sess.ID, 999999)
			}
			_, err = a.Messages.Create(ctx, sess.ID, message.CreateMessageParams{
				Role: message.Assistant,
				Parts: []message.ContentPart{
					message.ReasoningContent{Thinking: "unfinished", StartedAt: time.Now().Unix() - 600},
				},
			})
			require.NoError(t, err)

			rep, err := sessionsStatusSnapshot(ctx, a, dataDir, sess.ID, time.Now())
			require.NoError(t, err)
			require.Equal(t, tc.wantAlive, rep.Process.Alive)
			require.NotNil(t, rep.ModelStep)
			require.Equal(t, tc.wantState, rep.ModelStep.State)
			if tc.wantState == "unknown" {
				var output bytes.Buffer
				renderSessionsStatusReport(&output, rep)
				require.Contains(t, output.String(), "model step: unknown")
				require.NotContains(t, output.String(), "model step: waiting")
			}
		})
	}
}

// TestSessionsStatus_UnknownDriverProbeDoesNotClaimAlive: an unfinished
// assistant record plus a foreign driver row whose host lock path is a
// directory must keep process and model-step liveness unknown. The row is
// seeded directly with a foreign id (not registered by this process), so the
// shared host probe reaches the directory and reports HostStatusUnknown.
//
// Revert-check: treating any driver marker as alive makes process.alive true
// and model_step reasoning; assertions pin unknown evidence/note and ensure
// the renderer never claims reasoning or writing.
func TestSessionsStatus_UnknownDriverProbeDoesNotClaimAlive(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	dataDir := t.TempDir()
	a, s := sessionsStatusTestApp(t, dataDir)
	sess, err := s.Create(ctx, "status unknown driver probe")
	require.NoError(t, err)

	_, err = a.Messages.Create(ctx, sess.ID, message.CreateMessageParams{
		Role: message.Assistant,
		Parts: []message.ContentPart{
			message.ReasoningContent{Thinking: "unfinished", StartedAt: time.Now().Unix() - 600},
		},
	})
	require.NoError(t, err)

	const foreignHostID = "unkprobe"
	_, err = a.DB().ExecContext(ctx,
		`INSERT INTO session_drivers (session_id, host_id, pid, claimed_at) VALUES (?, ?, ?, ?)`,
		sess.ID, foreignHostID, int64(os.Getpid()), time.Now().Unix())
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(sessionhosts.HostLockPath(dataDir, foreignHostID), 0o755))

	rep, err := sessionsStatusSnapshot(ctx, a, dataDir, sess.ID, time.Now())
	require.NoError(t, err)
	require.Equal(t, "unknown", rep.Process.Alive)
	require.Contains(t, rep.Process.Evidence, "host lock probe is unknown")
	require.NotNil(t, rep.ModelStep)
	require.Equal(t, "unknown", rep.ModelStep.State)
	var foundProbeNote bool
	for _, note := range rep.Notes {
		if strings.Contains(note, "host lock probe unknown") && strings.Contains(note, foreignHostID) {
			foundProbeNote = true
			break
		}
	}
	require.True(t, foundProbeNote, "notes must name the failed host probe: %v", rep.Notes)
	var output bytes.Buffer
	renderSessionsStatusReport(&output, rep)
	require.Contains(t, output.String(), "model step: unknown")
	require.NotContains(t, output.String(), "reasoning for")
	require.NotContains(t, output.String(), "writing the answer")
}

// TestSessionsStatus_ProcessBlockFollowsDriverProbeStatus pins the process
// block of a driver marker for each host probe status. The activity reader
// drops dead-host markers before the report, so only a direct call reaches
// the dead and the unrecognized branches.
//
// Revert-check: reporting a dead, unknown or unrecognized probe as alive fails
// the Alive assertions; dropping the probe note fails the note assertion.
//
// Production change caught by each case (first failing assertion):
//   - alive+held / dead+held: alive and dead driver statuses keep precedence
//     over a held lock; treating the lock as first would fail the dead case's
//     require.Equal(t, false, p.Alive).
//   - unknown+held / unrecognized+held: unknown/unrecognized probes fall back
//     to Alive=true only under a held lock; reverting the fallback fails the
//     require.Equal(t, true, p.Alive) first.
//   - unknown+held / unrecognized+held notes: the liveness note is split by
//     the lock state. Appending the old note unconditionally again (always
//     saying "process liveness could not be established" even with a held
//     lock) first fails the complete notes require.Equal for unknown+held,
//     and dropping the note fails the same assertion.
//   - unknown+dead / unknown+no-lock: a held-lock fallback applied to other
//     lock kinds (or their absence) would fail require.Equal(t, "unknown",
//     p.Alive) first; the zero-value lock explicitly represents no lock.
//   - alive+held: replacing probe evidence with lock evidence would fail the
//     require.Contains(t, p.Evidence, ...) first.
func TestSessionsStatus_ProcessBlockFollowsDriverProbeStatus(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name      string
		status    sessionhosts.HostLockStatus
		lockKind  sessionfacts.LockFactKind
		lockPID   int
		wantAlive any
		evidence  []string
		wantNotes []string
	}{
		{name: "alive", status: sessionhosts.HostStatusAlive, wantAlive: true, evidence: []string{"says the host is alive"}},
		{name: "dead", status: sessionhosts.HostStatusDead, wantAlive: false, evidence: []string{"says the host is dead"}},
		{
			name: "unknown+no-lock", status: sessionhosts.HostStatusUnknown, wantAlive: "unknown", evidence: []string{"probe is unknown"},
			wantNotes: []string{"host lock probe unknown for driver host hostxx; process liveness could not be established"},
		},
		{
			name: "unrecognized", status: sessionhosts.HostLockStatus(99), wantAlive: "unknown", evidence: []string{"unrecognized status"},
			wantNotes: []string{"host lock probe returned an unrecognized status for driver host hostxx; process liveness could not be established"},
		},
		{name: "alive+held", status: sessionhosts.HostStatusAlive, lockKind: sessionfacts.LockHeld, lockPID: 7, wantAlive: true, evidence: []string{"says the host is alive"}},
		{name: "dead+held", status: sessionhosts.HostStatusDead, lockKind: sessionfacts.LockHeld, lockPID: 7, wantAlive: false, evidence: []string{"says the host is dead"}},
		{
			name: "unknown+held", status: sessionhosts.HostStatusUnknown, lockKind: sessionfacts.LockHeld, lockPID: 7, wantAlive: true, evidence: []string{"rush run driver marker", "probe is unknown", "session lock held by PID 7"},
			wantNotes: []string{"host lock probe unknown for driver host hostxx"},
		},
		{
			name: "unrecognized+held", status: sessionhosts.HostLockStatus(99), lockKind: sessionfacts.LockHeld, lockPID: 7, wantAlive: true, evidence: []string{"rush run driver marker", "unrecognized status", "session lock held by PID 7"},
			wantNotes: []string{"host lock probe returned an unrecognized status for driver host hostxx"},
		},
		{
			name: "unknown+dead", status: sessionhosts.HostStatusUnknown, lockKind: sessionfacts.LockDead, lockPID: 7, wantAlive: "unknown", evidence: []string{"probe is unknown"},
			wantNotes: []string{"host lock probe unknown for driver host hostxx; process liveness could not be established"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var notes []string
			p := sessionsStatusProcessBlock(sessionfacts.ActivityFacts{
				Driver: &sessionhosts.SessionDriver{SessionID: "s", HostID: "hostxx", PID: 4242, Status: tc.status},
				Lock:   sessionfacts.LockFact{Kind: tc.lockKind, PID: tc.lockPID},
			}, &notes)
			require.Equal(t, tc.wantAlive, p.Alive)
			for _, ev := range tc.evidence {
				require.Contains(t, p.Evidence, ev)
			}
			require.NotNil(t, p.DriverPID)
			require.Equal(t, int64(4242), *p.DriverPID)
			require.Equal(t, tc.wantNotes, notes, "notes: %v", notes)
		})
	}
}

// TestSessionsStatus_ModelStepPartOrderAndProcessFacts pins cases (a)-(g).
// Revert-check: text-first precedence fails a/b State; using the first rather than final reasoning block's StartedAt fails strengthened a's age (and g's age when two unfinished blocks follow each other); skipping process liveness fails d/e State/age; len-vs-rune-count fails f character counts.
func TestSessionsStatus_ModelStepPartOrderAndProcessFacts(t *testing.T) {
	t.Parallel()

	now := time.Unix(3_000_000, 0)
	base := message.Message{Role: message.Assistant, CreatedAt: now.Unix() - 120}
	tests := []struct {
		name      string
		msg       message.Message
		alive     any
		state     string
		seconds   int64
		reasoning int
		text      int
		tool      string
	}{
		{
			name: "a text then second unfinished reasoning",
			msg: message.Message{Role: message.Assistant, CreatedAt: now.Unix() - 120, Parts: []message.ContentPart{
				message.ReasoningContent{Thinking: "older", StartedAt: now.Unix() - 80},
				message.TextContent{Text: "Earlier answer"},
				message.ReasoningContent{Thinking: "checking", StartedAt: now.Unix() - 17},
			}},
			alive: true, state: "reasoning", seconds: 17, reasoning: len("older\n\nchecking"), text: len("Earlier answer"),
		},
		{
			name: "b reasoning then text",
			msg: message.Message{Role: message.Assistant, CreatedAt: now.Unix() - 23, Parts: []message.ContentPart{
				message.ReasoningContent{Thinking: "thinking", StartedAt: now.Unix() - 100},
				message.TextContent{Text: "Final answer"},
			}},
			alive: true, state: "writing", seconds: 23, reasoning: len("thinking"), text: len("Final answer"),
		},
		{
			name: "c streaming tool call",
			msg: message.Message{Role: message.Assistant, CreatedAt: now.Unix() - 9, Parts: []message.ContentPart{
				message.ToolCall{ID: "c1", Name: "agent", Input: "{"},
			}},
			alive: true, state: "tool_input", seconds: 9, tool: "agent",
		},
		{
			name: "d dead process interrupts at latest record time",
			msg: message.Message{Role: message.Assistant, CreatedAt: now.Unix() - 120, UpdatedAt: now.Unix() - 31, Parts: []message.ContentPart{
				message.ReasoningContent{Thinking: "unfinished", StartedAt: now.Unix() - 100},
			}},
			alive: false, state: "interrupted", seconds: 31, reasoning: len("unfinished"),
		},
		{
			name: "e unknown process facts do not claim current work",
			msg: message.Message{Role: message.Assistant, CreatedAt: now.Unix() - 41, Parts: []message.ContentPart{
				message.ReasoningContent{Thinking: "unfinished", StartedAt: now.Unix() - 100},
			}},
			alive: "unknown", state: "unknown", seconds: 41, reasoning: len("unfinished"),
		},
		{
			name: "e unavailable process facts do not claim current work",
			msg:  base, alive: nil, state: "unknown", seconds: 120,
		},
		{
			name: "f Cyrillic rune counts",
			msg: message.Message{Role: message.Assistant, CreatedAt: now.Unix() - 5, Parts: []message.ContentPart{
				message.ReasoningContent{Thinking: "ёж", StartedAt: now.Unix() - 4},
				message.TextContent{Text: "Привет"},
			}},
			alive: true, state: "writing", seconds: 5, reasoning: 2, text: 6,
		},
		{
			name: "g consecutive unfinished reasoning blocks count from the last",
			msg: message.Message{Role: message.Assistant, CreatedAt: now.Unix() - 120, Parts: []message.ContentPart{
				message.ReasoningContent{Thinking: "first", StartedAt: now.Unix() - 90},
				message.ReasoningContent{Thinking: "second", StartedAt: now.Unix() - 13},
			}},
			alive: true, state: "reasoning", seconds: 13, reasoning: len("first\n\nsecond"),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			step := sessionsStatusModelStep([]message.Message{tt.msg}, now, tt.alive)
			require.NotNil(t, step)
			require.Equal(t, tt.state, step.State)
			require.Equal(t, tt.seconds, step.Seconds)
			require.Equal(t, tt.reasoning, step.ReasoningChars)
			require.Equal(t, tt.text, step.TextChars)
			require.Equal(t, tt.tool, step.Tool)
			line := modelStepLine(step)
			if tt.state == "reasoning" && tt.text > 0 {
				require.Contains(t, line, "after ")
				require.Contains(t, line, "text chars")
				require.NotContains(t, line, "no answer or tool call yet")
			}
			if tt.state == "interrupted" || tt.state == "unknown" {
				require.Contains(t, line, tt.state)
				require.NotContains(t, line, "waiting for the first output")
			}
		})
	}
}

// TestSessionsStatus_ModelStepInFlight: an unfinished newest assistant message
// reads as the model working on a step (the p386 case: twenty minutes of
// reasoning that an orchestrator mistook for waiting on dead workers), and a
// finished one reads as no step in flight.
//
// Revert-check: skipping the reasoning state, counting from message
// creation instead of the reasoning start, or reporting a finished step
// fails these assertions.
func TestSessionsStatus_ModelStepInFlight(t *testing.T) {
	t.Parallel()

	now := time.Unix(1_000_000, 0)
	user := message.Message{Role: message.User, CreatedAt: now.Unix() - 1300}
	reasoning := message.Message{
		Role:      message.Assistant,
		CreatedAt: now.Unix() - 1200,
		Parts: []message.ContentPart{message.ReasoningContent{
			Thinking: "**Checking ratio calculations**", StartedAt: now.Unix() - 1190,
		}},
	}

	step := sessionsStatusModelStep([]message.Message{user, reasoning}, now, true)
	require.NotNil(t, step)
	require.Equal(t, "reasoning", step.State)
	require.Equal(t, int64(1190), step.Seconds, "the age counts from the reasoning start")
	require.Equal(t, len("**Checking ratio calculations**"), step.ReasoningChars)
	require.Contains(t, modelStepLine(step), "reasoning for 19m")

	streaming := reasoning
	streaming.Parts = append(append([]message.ContentPart{}, reasoning.Parts...),
		message.ToolCall{ID: "c1", Name: "agent"})
	step = sessionsStatusModelStep([]message.Message{user, streaming}, now, true)
	require.Equal(t, "tool_input", step.State)
	require.Equal(t, "agent", step.Tool)

	writing := message.Message{
		Role: message.Assistant, CreatedAt: now.Unix() - 30,
		Parts: []message.ContentPart{message.TextContent{Text: "Report: done"}},
	}
	step = sessionsStatusModelStep([]message.Message{user, writing}, now, true)
	require.Equal(t, "writing", step.State)
	require.Equal(t, int64(30), step.Seconds)

	waiting := message.Message{Role: message.Assistant, CreatedAt: now.Unix() - 5}
	step = sessionsStatusModelStep([]message.Message{user, waiting}, now, true)
	require.Equal(t, "waiting", step.State)

	finished := writing
	finished.Parts = append(append([]message.ContentPart{}, writing.Parts...),
		message.Finish{Reason: message.FinishReasonEndTurn})
	require.Nil(t, sessionsStatusModelStep([]message.Message{user, finished}, now, true))
	require.Nil(t, sessionsStatusModelStep([]message.Message{user}, now, true), "no assistant message, no step")
	require.Equal(t, "(none in flight)", modelStepLine(nil))
}

// TestSessionsStatus_LastToolFromCanceledStep: a tool call whose step was
// canceled never ran, and the status says so instead of presenting it as
// the session's last action.
//
// Revert-check: dropping the canceled flag or its rendered suffix fails
// these assertions.
func TestSessionsStatus_LastToolFromCanceledStep(t *testing.T) {
	t.Parallel()

	now := time.Unix(2_000_000, 0)
	canceled := message.Message{
		Role: message.Assistant, CreatedAt: now.Unix() - 600,
		Parts: []message.ContentPart{
			message.ToolCall{ID: "c1", Name: "agent", Input: "{}", Finished: true},
			message.Finish{Reason: message.FinishReasonCanceled},
		},
	}
	last := sessionsStatusLastTool([]message.Message{canceled}, now)
	require.NotNil(t, last)
	require.Equal(t, "agent", last.Name)
	require.True(t, last.StepCanceled)

	var buf bytes.Buffer
	renderSessionsStatusReport(&buf, sessionStatusReport{SessionID: "s", LastTool: last})
	require.Contains(t, buf.String(), "last tool: agent 10m0s ago (its step was canceled; the call never ran)")

	ran := canceled
	ran.Parts = []message.ContentPart{
		message.ToolCall{ID: "c1", Name: "bash", Input: "{}", Finished: true},
		message.Finish{Reason: message.FinishReasonToolUse},
	}
	last = sessionsStatusLastTool([]message.Message{canceled, ran}, now)
	require.Equal(t, "bash", last.Name)
	require.False(t, last.StepCanceled)
}

func statusIntPtr(v int) *int       { return &v }
func statusInt64Ptr(v int64) *int64 { return &v }

// TestRenderDelegationActivity_Goldens pins the three operator-facing text
// blocks from the design: active, reading and stalled?. Each golden is the
// exact output of the status renderer.
func TestRenderDelegationActivity_Goldens(t *testing.T) {
	t.Parallel()

	active := &sesskit.DelegationActivity{
		State: sesskit.DelegationActive, Reason: "worker active (edit 27s ago)",
		Complete: true, Live: statusIntPtr(1), Total: statusIntPtr(1),
		Worker: &sesskit.DelegationActivityWorker{
			ID: "demo$$call_A", Hash: "91ad2c07", Phase: "turn", Alive: true,
			ActivityAgeS: statusInt64Ptr(6),
			LastTool:     &sesskit.DelegationToolRef{Name: "edit", AgeS: 27, Basis: "issued"},
			ModelStep:    &sesskit.DelegationModelStep{State: "reasoning", Seconds: 8},
		},
		Messages10m: statusIntPtr(12), Messages60m: statusIntPtr(84),
		Calls60m:    &sesskit.DelegationCallMix{Read: 30, Write: 8, Command: 2},
		LastGap30mS: statusInt64Ptr(12), MaxGap30mS: statusInt64Ptr(24),
	}
	reading := &sesskit.DelegationActivity{
		State: sesskit.DelegationReading, Reason: "worker reading only (73 read calls, 0 write calls in last 60m)",
		Complete: true, Live: statusIntPtr(1), Total: statusIntPtr(1),
		Worker: &sesskit.DelegationActivityWorker{
			ID: "demo$$call_A", Hash: "91ad2c07", Phase: "turn", Alive: true,
			ActivityAgeS: statusInt64Ptr(20),
			LastTool:     &sesskit.DelegationToolRef{Name: "grep", AgeS: 20, Basis: "issued"},
		},
		Messages10m: statusIntPtr(14), Messages60m: statusIntPtr(152),
		Calls60m:    &sesskit.DelegationCallMix{Read: 73},
		LastGap30mS: statusInt64Ptr(120), MaxGap30mS: statusInt64Ptr(250),
	}
	unknown := &sesskit.DelegationActivity{
		State: sesskit.DelegationUnknown, Reason: "evidence incomplete: message_rows", Complete: false, Live: statusIntPtr(1),
		Worker:        &sesskit.DelegationActivityWorker{ID: "demo$$call_A", Hash: "91ad2c07", Phase: "unknown", Alive: "unknown"},
		UnknownFields: []string{"message_rows", "gap_30m"},
	}
	stalled := &sesskit.DelegationActivity{
		State: sesskit.DelegationStalled, Reason: "no recorded worker activity for 20m; process alive",
		Complete: true, Live: statusIntPtr(1), Total: statusIntPtr(1),
		Worker: &sesskit.DelegationActivityWorker{
			ID: "demo$$call_A", Hash: "91ad2c07", Phase: "turn", Alive: true,
			ActivityAgeS: statusInt64Ptr(1200),
			LastTool:     &sesskit.DelegationToolRef{Name: "grep", AgeS: 1205, Basis: "issued"},
			ModelStep:    &sesskit.DelegationModelStep{State: "waiting", Seconds: 1200},
		},
		Messages10m: statusIntPtr(0), Messages60m: statusIntPtr(68),
		Calls60m:    &sesskit.DelegationCallMix{Read: 30, Write: 2},
		LastGap30mS: statusInt64Ptr(18), MaxGap30mS: statusInt64Ptr(45),
	}
	tests := []struct {
		name string
		act  *sesskit.DelegationActivity
		want string
	}{
		{
			name: "active",
			act:  active,
			want: "waiting: worker active (edit 27s ago)\n" +
				"worker 91ad2c07: turn, process alive; activity 6s ago; model step reasoning 8s\n" +
				"descendants: 1 live / 1 total; messages 10m/60m: 12/84; calls 60m: 30 read, 8 write, 2 command, 0 delegation, 0 other; gap 30m last/max: 12s/24s\n",
		},
		{
			name: "reading",
			act:  reading,
			want: "waiting: worker reading only (73 read calls, 0 write calls in last 60m)\n" +
				"worker 91ad2c07: turn, process alive; activity 20s ago; last tool grep 20s ago; no model step in flight\n" +
				"descendants: 1 live / 1 total; messages 10m/60m: 14/152; calls 60m: 73 read, 0 write, 0 command, 0 delegation, 0 other; gap 30m last/max: 2m/4m10s\n",
		},
		{
			name: "unknown",
			act:  unknown,
			want: "unknown: evidence incomplete: message_rows\n" +
				"worker 91ad2c07: unknown, process unknown; activity unknown; no model step in flight\n" +
				"descendants: 1 live / (unknown) total; messages 10m/60m: unknown/unknown; calls 60m: unknown; gap 30m last/max: unknown/unknown\n",
		},
		{
			name: "stalled",
			act:  stalled,
			want: "stalled?: no recorded worker activity for 20m; process alive\n" +
				"worker 91ad2c07: turn, process alive; activity 20m ago; last tool grep 20m5s ago; model step waiting 20m\n" +
				"descendants: 1 live / 1 total; messages 10m/60m: 0/68; calls 60m: 30 read, 2 write, 0 command, 0 delegation, 0 other; gap 30m last/max: 18s/45s\n",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var buf bytes.Buffer
			renderDelegationActivity(&buf, tc.act)
			require.Equal(t, tc.want, buf.String())
		})
	}
}

// TestSessionsStatus_ObservedDelegationActivity wires the reducer to the
// read-only observer handle: a delegating parent with a recent child row gets
// an active summary, and a nil handle leaves the object absent.
func TestSessionsStatus_ObservedDelegationActivity(t *testing.T) {
	t.Parallel()

	a, _, m, _, dataDir := cmdtest.NewWhyDescendantTestApp(t)
	ctx := t.Context()
	parent, err := a.Sessions.Create(ctx, "status activity root")
	require.NoError(t, err)
	child, err := a.Sessions.CreateTaskSession(ctx, "status-activity-child", parent.ID, "worker")
	require.NoError(t, err)
	cmdtest.SeedCmdBatchDelegation(t, a.DB(), parent.ID, "status-activity-host", "status-activity-1", child.ID)
	cmdtest.AddFinishedAssistant(t, m, child.ID, message.FinishReasonEndTurn)

	obs, err := sessobs.Open(ctx, dataDir)
	require.NoError(t, err)
	defer obs.Close()

	rep, err := sessionsStatusSnapshotObserved(ctx, a, dataDir, parent.ID, time.Now(), obs)
	require.NoError(t, err)
	require.NotNil(t, rep.DelegationActivity, "the read-only observer must feed the delegating summary")
	require.Equal(t, sesskit.DelegationActive, rep.DelegationActivity.State)
	require.Equal(t, statusIntPtr(1), rep.DelegationActivity.Live)
	require.NotNil(t, rep.DelegationActivity.Worker)
	require.Equal(t, child.ID, rep.DelegationActivity.Worker.ID)
	require.Equal(t, "unknown", rep.DelegationActivity.Worker.Alive,
		"the child has no lock fact: alive is unknown, never guessed")
	require.Contains(t, rep.Sources, "delegation_evidence")
	var rendered bytes.Buffer
	renderSessionsStatusReport(&rendered, rep)
	require.Contains(t, rendered.String(), "waiting: worker active",
		"status text must print the new delegation lines")

	plain, err := sessionsStatusSnapshot(ctx, a, dataDir, parent.ID, time.Now())
	require.NoError(t, err)
	require.Nil(t, plain.DelegationActivity, "a nil observer keeps the old snapshot shape")
}
