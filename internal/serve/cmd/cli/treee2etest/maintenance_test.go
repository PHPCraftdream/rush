package treee2etest

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/PHPCraftdream/rush/internal/kit/fs/filelock"
	session "github.com/PHPCraftdream/rush/internal/session/service"
	"github.com/PHPCraftdream/rush/internal/store/db/migrater"
	"github.com/PHPCraftdream/rush/internal/store/treestore"
	"github.com/stretchr/testify/require"
)

// An unconsumed inject is unfinished work kept in the tree database: purge and
// gc keep such a session and delete the idle one. Fails if
// TreeSessionProtection stops counting the tree's rows.
func TestPurgeAndGcOfTreeSessions(t *testing.T) {
	f := newFixture(t)
	f.run(t, "ping-busy", "BUSY-TEXT")
	f.run(t, "ping-idle", "IDLE-TEXT")
	f.run(t, "old-idle", "OLD-TEXT")
	f.rush(t, "sessions", "inject", "ping-busy", "-m", "PENDING-TEXT")
	for _, id := range []string{"ping-busy", "ping-idle"} {
		f.ageTree(t, id, `UPDATE sessions SET created_at = created_at - 7200`)
	}

	// Fails if gc lists a session it did not check.
	preview := f.rush(t, "sessions", "gc", "--dry-run", "--json")
	require.Contains(t, preview, "ping-idle")
	require.NotContains(t, preview, "ping-busy")

	// Fails if gc leaves tree sessions.
	f.rush(t, "sessions", "gc")
	f.requireFailure(t, "sessions", "show", "ping-idle")
	f.requireUnregistered(t, "ping-idle")
	require.Contains(t, f.rush(t, "sessions", "show", "ping-busy", "--with-messages"), "BUSY-TEXT")

	// Fails if purge leaves tree sessions, or deletes one with unfinished work.
	f.ageTree(t, "old-idle", `UPDATE sessions SET created_at = created_at - 7200`)
	f.rush(t, "sessions", "purge", "1h", "--yes")
	f.requireFailure(t, "sessions", "show", "old-idle")
	require.Contains(t, f.rush(t, "sessions", "show", "ping-busy", "--with-messages"), "BUSY-TEXT")
	require.Len(t, f.treeDatabases(t), 1)
}

// One damaged tree does not stop cleaning the others. Fails if gc or purge drops
// sesskit.TolerateUnreadable.
func TestPurgeAndGcSkipADamagedTree(t *testing.T) {
	f := newFixture(t)
	for _, id := range []string{"ping-idle", "old-idle", "ping-gone"} {
		f.run(t, id, "SOME-TEXT")
		f.ageTree(t, id, `UPDATE sessions SET created_at = created_at - 7200`)
	}
	f.breakTree(t, "ping-gone")
	f.markTree(t, "ping-gone")

	_, stderr := f.output(t, "sessions", "gc")
	require.Contains(t, stderr, "ping-gone cannot be read")
	f.requireUnregistered(t, "ping-idle")

	_, stderr = f.output(t, "sessions", "purge", "1h", "--yes")
	require.Contains(t, stderr, "ping-gone cannot be read")
	f.requireUnregistered(t, "old-idle")
	require.Len(t, f.treeDatabases(t), 1)
}

// A queued task lives in the shared store and still protects its tree session.
// Fails if TreeSessionProtection stops counting shared rows.
func TestPurgeKeepsTreeSessionWithQueuedTask(t *testing.T) {
	f := newFixture(t)
	f.run(t, "queued", "QUEUED-SESSION")
	prompt := filepath.Join(t.TempDir(), "prompt.txt")
	require.NoError(t, os.WriteFile(prompt, []byte("LATER"), 0o600))
	f.rush(t, "queue", "add", "--session", "queued", "--prompt-file", prompt)
	f.ageTree(t, "queued", `UPDATE sessions SET created_at = created_at - 7200`)

	f.rush(t, "sessions", "purge", "1h", "--yes")

	require.Contains(t, f.rush(t, "sessions", "show", "queued", "--with-messages"), "QUEUED-SESSION")
	require.Equal(t, 1, f.sharedCount(t, `SELECT COUNT(*) FROM queue_tasks`))
}

// expire deletes an old idle tree and keeps a fresh one and one with work.
// Fails if expireApp or evaluateExpireDryRun drops the tree candidates, or
// discoverExpireCandidates' work check is skipped for trees.
func TestExpireOfTreeSessions(t *testing.T) {
	f := newFixture(t)
	f.run(t, "stale", "STALE-TEXT")
	f.run(t, "busy", "BUSY-TEXT")
	f.run(t, "fresh", "FRESH-TEXT")
	f.rush(t, "sessions", "inject", "busy", "-m", "PENDING-TEXT")
	f.backdate(t, "stale")
	f.backdate(t, "busy")

	f.rush(t, "sessions", "expire", "--dry-run", "--age", "1d")
	require.Len(t, f.treeDatabases(t), 3, "a dry run deletes nothing")
	f.rush(t, "sessions", "expire", "--age", "1d", "--yes")

	f.requireFailure(t, "sessions", "show", "stale")
	f.requireUnregistered(t, "stale")
	require.Contains(t, f.rush(t, "sessions", "show", "busy", "--with-messages"), "BUSY-TEXT")
	require.Contains(t, f.rush(t, "sessions", "show", "fresh", "--with-messages"), "FRESH-TEXT")
	require.Len(t, f.treeDatabases(t), 2)
}

// Database compaction says what it leaves; conversation compaction works on a
// tree session. Fails if the note is dropped, or SetSummaryAndUsage is not
// routed to the tree.
func TestCompactWithTreeSessions(t *testing.T) {
	f := newFixture(t)
	f.run(t, "moved", "FIRST-TEXT")

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd, stdout, stderr := f.command(t, ctx, "sessions", "compact", "--dry-run")
	require.NoError(t, cmd.Run(), "stdout: %s\nstderr: %s", stdout, stderr)
	require.Contains(t, stderr.String(), "tree session databases are not compacted")

	f.rush(t, "sessions", "compact", "moved")
	f.inTree(t, "moved", func(count func(string) int) {
		require.Equal(t, 1, count(`SELECT COUNT(*) FROM sessions WHERE id = 'moved' AND summary_message_id != ''`))
	})
	f.requireNothingShared(t)
}

// unsummarized are the trees a reader has to open.
func (f *fixture) unsummarized(t *testing.T) []string {
	t.Helper()
	ctx := context.Background()
	store := treestore.OpenReadOnly(ctx, f.data)
	require.NotNil(t, store)
	defer func() { require.NoError(t, store.Close()) }()
	_, open, err := store.Summaries(ctx)
	require.NoError(t, err)
	return open
}

// settle starts runs until their maintenance has summarized every tree; a pass
// has a time budget, so one may not be enough.
func (f *fixture) settle(t *testing.T) {
	t.Helper()
	for i := range 3 {
		f.run(t, fmt.Sprintf("pass-%d", i), "CALL-plain")
		if len(f.unsummarized(t)) == 0 {
			return
		}
	}
	require.Empty(t, f.unsummarized(t))
}

// registryCount runs a count query on the registry without migrating it.
func (f *fixture) registryCount(t *testing.T, query string) int {
	t.Helper()
	conn, err := migrater.OpenReadDB(filepath.Join(f.data, "trees", "tree_registry.db"))
	require.NoError(t, err)
	defer func() { require.NoError(t, conn.Close()) }()
	return counter(t, conn)(query)
}

// A data directory whose registry has no summary tables, as a build without them
// left it: a read-only command lists every session and migrates nothing, and the
// next run summarizes the trees. Fails if Summaries or SummaryOf treat the
// missing tables as an error or as "no sessions" for a read-only Store, or if
// neither the walks nor the repair of a run summarizes an old tree.
func TestRegistryWithoutSummaries(t *testing.T) {
	f := newFixture(t)
	f.run(t, "one", "CALL-plain")
	f.run(t, "two", "CALL-plain")

	ctx := context.Background()
	conn, err := migrater.OpenWriter(ctx, filepath.Join(f.data, "trees", "tree_registry.db"))
	require.NoError(t, err)
	for _, query := range []string{
		`DROP TABLE tree_dirty`, `DROP TABLE session_summaries`, `DROP TABLE tree_summaries`,
		`DELETE FROM goose_db_version WHERE version_id = 20261224000001`,
	} {
		_, err = conn.ExecContext(ctx, query)
		require.NoError(t, err, query)
	}
	require.NoError(t, conn.Close())

	stdout, stderr := f.output(t, "sessions", "list", "--json")
	require.NotContains(t, stderr, "the list is incomplete")
	require.Contains(t, stdout, `"id":"one"`)
	require.Contains(t, stdout, `"id":"two"`)
	require.Zero(t, f.registryCount(t, `SELECT COUNT(*) FROM sqlite_master WHERE name = 'tree_summaries'`),
		"a read-only command migrated the registry")

	f.settle(t)
	require.Equal(t, 1, f.registryCount(t, `SELECT COUNT(*) FROM session_summaries WHERE session_id = 'one'`))
	require.Equal(t, 1, f.registryCount(t, `SELECT COUNT(*) FROM session_summaries WHERE session_id = 'two'`))
}

// reindex reads every tree again, names a broken one and leaves a running
// writer's mark. Fails if Reindex keeps the old summaries (it succeeds and
// "broken" stays summarized), drops the marks of live writers, or the command
// is not registered or swallows the UnreadableError.
func TestSessionsReindex(t *testing.T) {
	f := newFixture(t)
	for _, id := range []string{"ok", "held", "broken"} {
		f.run(t, id, "CALL-plain")
	}
	require.Empty(t, f.unsummarized(t))
	f.breakTree(t, "broken")

	// This process is the running writer of "held".
	ctx := context.Background()
	holder := treestore.OpenForLayout(ctx, f.data, "per_tree")
	require.NotNil(t, holder)
	defer func() { require.NoError(t, holder.Close()) }()
	_, err := holder.Open(ctx, "held")
	require.NoError(t, err)
	defer func() { require.NoError(t, holder.Release("held")) }()

	code, stdout, stderr := f.exit(t, "", "sessions", "reindex")
	require.NotZero(t, code, "stdout: %s\nstderr: %s", stdout, stderr)
	require.Contains(t, stderr, "summarized 1 session tree(s)")
	require.Contains(t, stderr, "left 1 session tree(s) to a running rush process")
	require.Contains(t, stderr, "broken cannot be read")
	require.ElementsMatch(t, []string{"broken", "held"}, f.unsummarized(t))
	require.Equal(t, 1, f.registryCount(t, `SELECT COUNT(*) FROM tree_dirty WHERE tree_id = 'held'`))

	stdout, stderr = f.output(t, "sessions", "list", "--json")
	require.Contains(t, stderr, "the list is incomplete")
	require.Equal(t, 2, len(strings.Split(strings.TrimSpace(stdout), "\n")), stdout)
}

// reindexRegistryFile returns the registry path in an isolated E2E fixture.
func reindexRegistryFile(f *fixture) string {
	return filepath.Join(f.data, "trees", "tree_registry.db")
}

func (f *fixture) removeReindexRegistry(t *testing.T) {
	t.Helper()
	path := reindexRegistryFile(f)
	for _, suffix := range []string{"", "-wal", "-shm"} {
		if err := os.Remove(path + suffix); err != nil {
			require.ErrorIs(t, err, os.ErrNotExist)
		}
	}
}

// Fails if the missing-registry recovery branch is removed.
func TestSessionsReindexRecoversDeletedRegistry(t *testing.T) {
	reindexBothSessions(t, false)
}

// Fails if SQLITE_NOTADB is rejected instead of recovering a garbage registry.
func TestSessionsReindexRecoversGarbageRegistry(t *testing.T) {
	reindexBothSessions(t, true)
}

func reindexBothSessions(t *testing.T, garbage bool) {
	t.Helper()
	f := newFixture(t)
	f.run(t, "first", "FIRST-SESSION")
	f.run(t, "second", "SECOND-SESSION")
	f.treeDB(t, "first", func(conn *sql.DB) {
		_, err := conn.ExecContext(context.Background(), `INSERT INTO wake_schedules(id, owner_session_id, kind, message, next_run_at, state, created_at, updated_at) VALUES('reindex-wake', 'first', 'once', 'KEEP-WAKE', 9999999999, 'active', 1, 1)`)
		require.NoError(t, err)
	})
	path := reindexRegistryFile(f)
	if garbage {
		for _, suffix := range []string{"-wal", "-shm"} {
			require.NoError(t, os.WriteFile(path+suffix, []byte("sidecar"), 0o600))
		}
		require.NoError(t, os.WriteFile(path, []byte(strings.Repeat("garbage ", 64)), 0o600))
	} else {
		f.removeReindexRegistry(t)
	}
	f.rush(t, "sessions", "reindex")
	listed := f.rush(t, "sessions", "list", "--json")
	require.Contains(t, listed, `"id":"first"`)
	require.Contains(t, listed, `"id":"second"`)
	require.Equal(t, []string{"first"}, f.wakePointers(t))
	// A run waits for its wake.
	f.ageTree(t, "first", `DELETE FROM wake_schedules`)
	require.Contains(t, f.rush(t, "sessions", "show", "first", "--with-messages"), "FIRST-SESSION")
	f.rush(t, "run", "--role", "smart", "--json", "--session", "first", "--timeout", "45s", "CONTINUE-FIRST")
	require.Contains(t, f.rush(t, "sessions", "show", "first", "--with-messages"), "CONTINUE-FIRST")
	listed = f.rush(t, "sessions", "list", "--json")
	require.Contains(t, listed, `"id":"first"`)
	require.Contains(t, listed, `"id":"second"`)
	require.Contains(t, f.rush(t, "sessions", "show", "second", "--with-messages"), "SECOND-SESSION")
	f.rush(t, "run", "--role", "smart", "--json", "--session", "second", "--timeout", "45s", "CONTINUE-SECOND")
	require.Contains(t, f.rush(t, "sessions", "show", "second", "--with-messages"), "CONTINUE-SECOND")
	listed = f.rush(t, "sessions", "list", "--json")
	require.Contains(t, listed, `"id":"first"`)
	require.Contains(t, listed, `"id":"second"`)
}

// Fails if the treeDir hash comparison is removed.
func TestSessionsReindexLeavesMismatchedTreeUntouched(t *testing.T) {
	f := newFixture(t)
	f.run(t, "named", "NAMED-SESSION")
	store, err := treestore.New(context.Background(), f.data, 1)
	require.NoError(t, err)
	treeID, err := store.Resolve(context.Background(), "named")
	require.NoError(t, err)
	require.NoError(t, store.Close())
	sum := sha256.Sum256([]byte(treeID))
	source := filepath.Join(f.data, "trees", hex.EncodeToString(sum[:16]), "tree.db")
	unknownDir := filepath.Join(f.data, "trees", "wrong-hash-folder")
	require.NoError(t, os.MkdirAll(unknownDir, 0o700))
	unknownPath := filepath.Join(unknownDir, "tree.db")
	data, err := os.ReadFile(source)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(unknownPath, data, 0o600))
	f.removeReindexRegistry(t)
	code, _, stderr := f.exit(t, "", "sessions", "reindex")
	require.NotZero(t, code)
	require.Contains(t, stderr, "wrong-hash-folder")
	got, err := os.ReadFile(unknownPath)
	require.NoError(t, err)
	require.Equal(t, data, got)
}

// Fails if RegistrySessionIDs depends on summaries for damaged-tree lookup.
func TestDeleteDamagedWithoutSummary(t *testing.T) {
	f := newFixture(t)
	f.run(t, "unsummarized", "NO-SUMMARY")
	conn, err := migrater.OpenWriter(context.Background(), reindexRegistryFile(f))
	require.NoError(t, err)
	_, err = conn.ExecContext(context.Background(), `DELETE FROM session_summaries WHERE session_id = 'unsummarized'`)
	require.NoError(t, err)
	require.NoError(t, conn.Close())
	f.breakTree(t, "unsummarized")
	f.rush(t, "sessions", "delete", session.HashID("unsummarized")[:8], "--damaged")
	f.requireUnregistered(t, "unsummarized")
}

// Fails if refuseRegistryWriters is skipped.
func TestSessionsReindexRefusesHeldWriterLock(t *testing.T) {
	f := newFixture(t)
	f.run(t, "live", "LIVE-SESSION")
	lock, err := filelock.AcquireFileLock(filepath.Join(f.data, "trees", "writer-xx.lock"))
	require.NoError(t, err)
	defer func() { require.NoError(t, lock.Release()) }()
	f.removeReindexRegistry(t)
	code, _, stderr := f.exit(t, "", "sessions", "reindex")
	require.NotZero(t, code)
	// The error report wraps lines.
	require.Contains(t, strings.Join(strings.Fields(stderr), " "), "while a rush process uses it")
}

// backdate makes the session, its messages and its lock three days old. The
// update triggers would reset updated_at, so they are lifted for the edit.
func (f *fixture) backdate(t *testing.T, session string) {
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
	tx, err := conns.Write.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer tx.Rollback() //nolint:errcheck
	for _, table := range []string{"sessions", "messages"} {
		trigger := "update_" + table + "_updated_at"
		var definition string
		require.NoError(t, tx.QueryRowContext(ctx, `SELECT sql FROM sqlite_master WHERE type = 'trigger' AND name = ?`, trigger).Scan(&definition))
		for _, query := range []string{
			"DROP TRIGGER " + trigger,
			"UPDATE " + table + " SET created_at = created_at - 259200, updated_at = updated_at - 259200",
			definition,
		} {
			_, err := tx.ExecContext(ctx, query)
			require.NoError(t, err, query)
		}
	}
	require.NoError(t, tx.Commit())
	old := time.Now().Add(-72 * time.Hour)
	err = os.Chtimes(filepath.Join(f.data, "locks", "session-"+session+".lock"), old, old)
	if !os.IsNotExist(err) {
		require.NoError(t, err)
	}
}

// The pass at the start of a `rush run` purges week-old finished batch work of
// trees and its index entry. Fails: with routed.Retention removed from
// RunMaintenanceSweep (the old root stays); without DropRoot in purgeTree (its
// entry stays); with a cutoff of time.Now() in RunMaintenanceSweep (the
// two-day-old root goes); with EachTreeWriter instead of PurgeEachTree in
// GcBatchRetention (gc leaves the second entry).
func TestRetentionPurgesFinishedBatchOfTreeSession(t *testing.T) {
	f := newFixture(t)
	f.model.scripts["wait"] = []step{
		func([]string) toolCall { return batchRun(f.program("one", "sleep")) },
		func([]string) toolCall { return toolCall{"await_tasks", map[string]any{"until": "all"}} },
	}
	f.run(t, "old", "CALL-wait")
	f.run(t, "recent", "CALL-wait")
	old, recent := f.batchRoot(t, "old"), f.batchRoot(t, "recent")
	require.Equal(t, "old", f.indexedTree(t, old))
	require.Equal(t, "recent", f.indexedTree(t, recent))
	f.ageTree(t, "old", `UPDATE batch_nodes SET updated_at = updated_at - 691200`)
	f.ageTree(t, "recent", `UPDATE batch_nodes SET updated_at = updated_at - 172800`)
	// A young tree is not looked into.
	registry, err := migrater.OpenWriter(context.Background(), filepath.Join(f.data, "trees", "tree_registry.db"))
	require.NoError(t, err)
	_, err = registry.ExecContext(context.Background(), `UPDATE trees SET created_at = '2020-01-01T00:00:00Z'`)
	require.NoError(t, errors.Join(err, registry.Close()))

	f.run(t, "later", "LATER-TEXT")

	f.inTree(t, "old", func(count func(string) int) {
		require.Zero(t, count(`SELECT COUNT(*) FROM batch_nodes`))
		require.Zero(t, count(`SELECT COUNT(*) FROM batch_runner_checkpoints`))
		require.Positive(t, count(`SELECT COUNT(*) FROM messages`))
	})
	require.Empty(t, f.indexedTree(t, old))
	f.inTree(t, "recent", func(count func(string) int) {
		require.Positive(t, count(`SELECT COUNT(*) FROM batch_nodes`))
	})
	require.Equal(t, "recent", f.indexedTree(t, recent))

	f.rush(t, "sessions", "gc", "--jobs-older-than", "24h")
	require.Empty(t, f.indexedTree(t, recent))
}

// batchRoot is the only batch root of the session's tree.
func (f *fixture) batchRoot(t *testing.T, session string) (root string) {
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
	require.NoError(t, conns.Read.QueryRowContext(ctx, `SELECT root_id FROM batch_nodes WHERE node_id = root_id`).Scan(&root))
	return root
}

// indexedTree is the registry's tree of a batch root, "" without an entry.
func (f *fixture) indexedTree(t *testing.T, root string) string {
	t.Helper()
	ctx := context.Background()
	store := treestore.OpenForLayout(ctx, f.data, "per_tree")
	require.NotNil(t, store)
	defer func() { require.NoError(t, store.Close()) }()
	treeID, err := store.RootTree(ctx, root)
	require.NoError(t, err)
	return treeID
}

// Purging all projects counts first, then deletes in each what "sessions purge"
// would. Fails if storesWithOldSessions reads one store only, purgeRun deletes
// without --yes, or purgeOne leaves out the project's own --cwd or --data-dir.
func TestProjectsPurgeCleansEveryProject(t *testing.T) {
	first := newFixture(t)
	second := *first
	second.cwd = filepath.Join(filepath.Dir(first.cwd), "second")
	second.data = filepath.Join(second.cwd, ".rush")
	require.NoError(t, os.MkdirAll(second.cwd, 0o700))
	config, err := os.ReadFile(filepath.Join(first.cwd, "rush.json"))
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(second.cwd, "rush.json"), config, 0o600))
	for _, f := range []*fixture{first, &second} {
		for _, id := range []string{"old", "busy", "fresh"} {
			f.run(t, id, "SOME-TEXT")
		}
		f.rush(t, "sessions", "inject", "busy", "-m", "PENDING-TEXT")
		for _, id := range []string{"old", "busy"} {
			f.ageTree(t, id, `UPDATE sessions SET created_at = created_at - 7200`)
		}
	}
	outside := *first
	outside.cwd = t.TempDir()

	preview := outside.rush(t, "projects", "purge", "1h")
	require.Contains(t, preview, "4 session(s) older than 1h in 2 project(s)")
	require.Len(t, first.treeDatabases(t), 3)
	require.Len(t, second.treeDatabases(t), 3)

	outside.rush(t, "projects", "purge", "1h", "--yes")
	for _, f := range []*fixture{first, &second} {
		f.requireUnregistered(t, "old")
		require.Len(t, f.treeDatabases(t), 2)
	}
}
