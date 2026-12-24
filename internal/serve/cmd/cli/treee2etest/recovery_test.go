package treee2etest

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	sessionhosts "github.com/PHPCraftdream/rush/internal/session/state/sessionhosts"
	"github.com/PHPCraftdream/rush/internal/store/db/migrater"
	"github.com/PHPCraftdream/rush/internal/store/treestore"
	"github.com/stretchr/testify/require"
)

// A batch of a killed run is interrupted in its tree by the next rush of any
// session, and only once its host is known to be dead. Fails without the
// EachTreeWriterAfter recovery walk in BatchMaintenancePass (the nodes stay
// live); if that walk's probe answers dead for every host (the live run's nodes
// are interrupted); or if it answers dead on a probe error (the unprobeable
// host's nodes are). The next run of the session is told once; fails if
// BatchPullNotices stays on the shared store.
func TestKilledRunBatchIsRecoveredInTree(t *testing.T) {
	f := newFixture(t)
	dir := t.TempDir()
	started, release := filepath.Join(dir, "started"), filepath.Join(dir, "release")
	f.model.scripts["live"] = []step{func([]string) toolCall {
		return batchRun(f.program("outlast", started, release))
	}}
	held, unblock := make(chan struct{}, 1), make(chan struct{})
	var requests int // guarded by f.model.mu
	f.model.hold = func(users string) bool {
		if !strings.Contains(users, "CALL-live") {
			return false
		}
		f.model.mu.Lock()
		requests++
		second := requests == 2
		f.model.mu.Unlock()
		if !second {
			return false
		}
		held <- struct{}{}
		<-unblock
		return true
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	t.Cleanup(cancel)
	cmd, stdout, stderr := f.command(t, ctx, "run", "--role", "smart", "--json", "--session", "moved", "--timeout", "60s", "CALL-live")
	require.NoError(t, cmd.Start())
	exited := make(chan struct{})
	go func() { _ = cmd.Wait(); close(exited) }()
	// Runs before the server's Close, which waits for held requests.
	t.Cleanup(func() {
		close(unblock)
		_ = os.WriteFile(release, nil, 0o600)
		_ = cmd.Process.Kill()
		<-exited
		time.Sleep(500 * time.Millisecond)
	})
	select {
	case <-held:
	case <-exited:
		t.Fatalf("run exited before batch_run answered: %s\n%s", stdout, stderr)
	case <-time.After(30 * time.Second):
		t.Fatal("no request after batch_run")
	}
	require.Eventually(t, func() bool {
		_, err := os.Stat(started)
		return err == nil
	}, 20*time.Second, 50*time.Millisecond, "the program did not start")

	const (
		live        = `SELECT COUNT(*) FROM batch_nodes WHERE state IN ('pending', 'starting', 'running', 'cancelling')`
		interrupted = `SELECT COUNT(*) FROM batch_nodes WHERE state = 'interrupted'`
	)
	untouched := func() {
		t.Helper()
		f.inTree(t, "moved", func(count func(string) int) {
			require.Equal(t, 2, count(live))
			require.Zero(t, count(interrupted))
		})
	}
	f.run(t, "peer", "PEER-TEXT")
	untouched()

	require.NoError(t, cmd.Process.Kill())
	<-exited

	// A directory in place of the lock file: the host's state cannot be told.
	host := f.treeText(t, "moved", `SELECT DISTINCT host_id FROM batch_nodes`)
	lock := sessionhosts.HostLockPath(f.data, host)
	if err := os.Remove(lock); !os.IsNotExist(err) {
		require.NoError(t, err)
	}
	require.NoError(t, os.Mkdir(lock, 0o700))
	f.run(t, "unsure", "UNSURE-TEXT")
	untouched()

	require.NoError(t, os.Remove(lock))
	f.run(t, "later", "LATER-TEXT")
	f.inTree(t, "moved", func(count func(string) int) {
		require.Zero(t, count(live))
		require.Equal(t, 2, count(interrupted))
	})

	// The session hears of the interruption, once.
	const told = `SELECT COUNT(*) FROM messages WHERE session_id = 'moved' AND parts LIKE '%was interrupted: its host process ended%'`
	f.run(t, "moved", "AFTER-TEXT")
	first := 0
	f.inTree(t, "moved", func(count func(string) int) { first = count(told) })
	require.Positive(t, first)
	f.run(t, "moved", "AGAIN-TEXT")
	f.inTree(t, "moved", func(count func(string) int) { require.Equal(t, first, count(told)) })
	f.requireNothingShared(t)
}

// A run killed while its sub-agent's question waits leaves no live step after the
// next rush, and the session runs again. A CLI run keeps such a question as a
// notice, not a batch_questions row. Fails without the tree recovery walk in
// BatchMaintenancePass (the step stays live).
func TestKilledRunAskingChildIsSettledInTree(t *testing.T) {
	f := newFixture(t)
	f.model.scripts["ask"] = []step{func([]string) toolCall {
		return toolCall{"agent", map[string]any{"prompt": "CALL-child"}}
	}}
	f.model.scripts["child"] = []step{func([]string) toolCall {
		return toolCall{"ask_question", map[string]any{"question": "Which port?"}}
	}}
	held, unblock := make(chan struct{}), make(chan struct{})
	var seen atomic.Bool
	f.model.hold = func(users string) bool {
		// The owner's first request with the question; the restarted run passes.
		if !strings.Contains(users, "SUB-AGENT QUESTION: Which port?") || !seen.CompareAndSwap(false, true) {
			return false
		}
		close(held)
		<-unblock
		return true
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	t.Cleanup(cancel)
	cmd, stdout, stderr := f.command(t, ctx, "run", "--role", "smart", "--json", "--session", "t", "--timeout", "60s", "CALL-ask")
	require.NoError(t, cmd.Start())
	exited := make(chan struct{})
	go func() { _ = cmd.Wait(); close(exited) }()
	// Runs before the server's Close, which waits for held requests.
	t.Cleanup(func() {
		close(unblock)
		_ = cmd.Process.Kill()
		<-exited
		time.Sleep(500 * time.Millisecond)
	})
	select {
	case <-held:
	case <-exited:
		t.Fatalf("run exited before the question: %s\n%s", stdout, stderr)
	case <-time.After(45 * time.Second):
		t.Fatal("the question did not reach the owner")
	}
	require.NoError(t, cmd.Process.Kill())
	<-exited

	const (
		stored = `SELECT COUNT(*) FROM batch_questions`
		live   = `SELECT COUNT(*) FROM batch_nodes WHERE state IN ('pending', 'starting', 'running', 'cancelling')`
	)
	f.inTree(t, "t", func(count func(string) int) {
		require.Zero(t, count(stored))
		require.Positive(t, count(live))
	})

	f.run(t, "later", "LATER-TEXT")

	f.inTree(t, "t", func(count func(string) int) { require.Zero(t, count(live)) })
	f.run(t, "t", "AFTER-TEXT")
	f.requireNothingShared(t)
}

// A durable question outlives its process and the next rush's upkeep, and is
// still answered and resumed. Fails if openSettledSQL stops requiring a settled
// node (the upkeep closes the parked step's question).
func TestDurableQuestionStaysAnswerableInTree(t *testing.T) {
	f := newFixture(t)
	paused := f.pausedBatch(t)

	f.run(t, "later", "LATER-TEXT")
	f.inTree(t, paused.Owner, func(count func(string) int) {
		require.Equal(t, 1, count(`SELECT COUNT(*) FROM batch_questions WHERE phase = 'waiting_for_answer'`))
	})

	q := paused.Questions[0]
	code, stdout, stderr := f.exit(t, "8080", "batch", "answer", paused.Root, q.Node,
		"--token", q.Token, "--sequence", q.Sequence, "--route-revision", q.Revision, "--stdin")
	require.Equal(t, 0, code, "stdout: %s\nstderr: %s", stdout, stderr)
	code, stdout, stderr = f.exit(t, "", "batch", "resume", paused.Root, "--json")
	require.Equal(t, 0, code, "stdout: %s\nstderr: %s", stdout, stderr)
	var done batchJSON
	require.NoError(t, json.Unmarshal([]byte(stdout), &done), stdout)
	require.Equal(t, "completed", done.State)
	f.requireNothingShared(t)
}

// A run killed after its answer leaves an older summary of its tree behind: the
// list and --continue see the answer. Fails if Summaries or SummaryOf believe a
// marked tree's summary ("moved" is listed second with its old message count),
// or RepairSummaries is no longer called (the dead writer's mark stays).
func TestKilledRunAnswerIsListedAndContinued(t *testing.T) {
	f := newFixture(t)
	// updated_at has one second resolution.
	f.run(t, "moved", "CALL-plain")
	time.Sleep(1100 * time.Millisecond)
	f.run(t, "other", "CALL-plain")
	time.Sleep(1100 * time.Millisecond)

	// Why a killed run leaves a tree marked: print the registry on the way.
	logRegistry := func(when string) {
		conn, err := migrater.OpenReadDB(filepath.Join(f.data, "trees", "tree_registry.db"))
		require.NoError(t, err)
		defer func() { require.NoError(t, conn.Close()) }()
		t.Log(when)
		for _, table := range []string{"tree_summaries", "tree_dirty", "tree_work"} {
			logRows(t, conn, table)
		}
	}
	logRegistry("before the killed run")
	// The detached job keeps the run alive after its answer.
	dir := t.TempDir()
	release := filepath.Join(dir, "release")
	f.model.scripts["job"] = []step{func([]string) toolCall {
		return batchRun(f.program("outlast", filepath.Join(dir, "started"), release))
	}}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	t.Cleanup(cancel)
	cmd, stdout, stderr := f.command(t, ctx, "run", "--role", "smart", "--json", "--session", "moved", "--timeout", "60s", "CALL-job")
	require.NoError(t, cmd.Start())
	exited := make(chan struct{})
	go func() { _ = cmd.Wait(); close(exited) }()
	t.Cleanup(func() {
		_ = os.WriteFile(release, nil, 0o600)
		_ = cmd.Process.Kill()
		<-exited
		time.Sleep(500 * time.Millisecond)
	})
	require.Eventually(t, func() bool { return f.storedAnswers("moved") > 0 }, 45*time.Second, 200*time.Millisecond,
		"no stored answer")
	select {
	case <-exited:
		t.Fatalf("the run ended by itself: %s\n%s", stdout, stderr)
	default:
	}
	require.NoError(t, cmd.Process.Kill())
	<-exited
	require.NoError(t, os.WriteFile(release, nil, 0o600))
	logRegistry("after the kill")
	require.Equal(t, []string{"moved"}, f.unsummarized(t))

	type item struct {
		ID       string `json:"id"`
		Messages int64  `json:"message_count"`
	}
	lines := strings.Split(strings.TrimSpace(f.rush(t, "sessions", "list", "--json")), "\n")
	require.Len(t, lines, 2)
	first := decode[item](t, lines[0])
	require.Equal(t, "moved", first.ID)
	f.inTree(t, "moved", func(count func(string) int) {
		require.EqualValues(t, count(`SELECT message_count FROM sessions WHERE id = 'moved'`), first.Messages)
	})
	require.Contains(t, f.rush(t, "sessions", "show", "moved", "--with-messages"), "answered: ")

	f.rush(t, "run", "--role", "smart", "--json", "--continue", "--timeout", "45s", "CALL-plain CONTINUED")
	f.inTree(t, "moved", func(count func(string) int) {
		require.Positive(t, count(`SELECT COUNT(*) FROM messages WHERE session_id = 'moved' AND parts LIKE '%CONTINUED%'`))
	})
	// inTree left marks of its own dead writer; the runs' repair removes them.
	f.settle(t)
	f.requireNothingShared(t)
}

// storedAnswers counts the finished answers to tool results of the session,
// reading beside a live run without marking its tree.
func (f *fixture) storedAnswers(session string) (n int) {
	ctx := context.Background()
	store := treestore.OpenReadOnly(ctx, f.data)
	if store == nil {
		return 0
	}
	defer func() { _ = store.Close() }()
	treeID, err := store.Resolve(ctx, session)
	if err != nil {
		return 0
	}
	conns, err := store.Open(ctx, treeID)
	if err != nil {
		return 0
	}
	defer func() { _ = store.Release(treeID) }()
	_ = conns.Read.QueryRowContext(ctx, `SELECT COUNT(*) FROM messages
		WHERE session_id = ? AND role = 'assistant' AND finished_at IS NOT NULL AND parts LIKE '%answered: %'`, session).Scan(&n)
	return n
}

// treeText reads one text value from the tree database of the session.
func (f *fixture) treeText(t *testing.T, session, query string) (out string) {
	t.Helper()
	ctx := context.Background()
	store, err := treestore.New(ctx, f.data, 1)
	require.NoError(t, err)
	defer func() { require.NoError(t, store.Close()) }()
	treeID, err := store.Resolve(ctx, session)
	require.NoError(t, err)
	conns, release, err := store.Lease(ctx, treeID)
	require.NoError(t, err)
	defer release()
	require.NoError(t, conns.Write.QueryRowContext(ctx, query).Scan(&out), query)
	return out
}
