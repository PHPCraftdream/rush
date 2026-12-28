package treee2etest

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/PHPCraftdream/rush/internal/session/proc/sessionlock"
	session "github.com/PHPCraftdream/rush/internal/session/service"
	"github.com/PHPCraftdream/rush/internal/store/db"
	"github.com/PHPCraftdream/rush/internal/store/treestore"
	"github.com/stretchr/testify/require"
)

// A fork of a tree session is a tree session of its own with the full history.
// Fails if routed.ForkSessionTx refuses a tree source, or writes the fork to
// the shared store.
func TestForkOfTreeSessionKeepsHistory(t *testing.T) {
	f := newFixture(t)
	f.run(t, "moved", "FIRST-TEXT")
	f.run(t, "moved", "SECOND-TEXT")

	f.rush(t, "sessions", "fork", "moved", "--session", "copy")

	shown := f.rush(t, "sessions", "show", "copy", "--with-messages")
	require.Contains(t, shown, "FIRST-TEXT")
	require.Contains(t, shown, "SECOND-TEXT")
	var source int
	f.inTree(t, "moved", func(count func(string) int) {
		source = count(`SELECT COUNT(*) FROM messages WHERE session_id = 'moved'`)
	})
	f.inTree(t, "copy", func(count func(string) int) {
		require.Equal(t, source, count(`SELECT COUNT(*) FROM messages WHERE session_id = 'copy'`))
		require.Equal(t, 1, count(`SELECT COUNT(*) FROM sessions`), "the fork has its own tree")
	})
	require.Len(t, f.treeDatabases(t), 2)
	f.run(t, "copy", "THIRD-TEXT")
	require.NotContains(t, f.rush(t, "sessions", "show", "moved", "--with-messages"), "THIRD-TEXT")

	// Fails if requireUnused is dropped: the id of a live tree moves.
	f.rush(t, "sessions", "fork", "moved", "--session", "kid", "--child", "--at", "1")
	f.requireFailure(t, "sessions", "fork", "moved", "--session", "kid")
	f.inTree(t, "moved", func(count func(string) int) {
		require.Equal(t, 1, count(`SELECT COUNT(*) FROM messages WHERE session_id = 'kid'`))
		require.Equal(t, 1, count(`SELECT COUNT(*) FROM sessions WHERE id = 'kid' AND parent_session_id = 'moved'`))
	})
	f.requireNothingShared(t)
}

// Fails if damaged-tree cleanup skips child registry entries.
func TestDeleteDamagedTree(t *testing.T) {
	f := newFixture(t)
	f.run(t, "broken-root", "FIRST")
	f.rush(t, "sessions", "fork", "broken-root", "--session", "broken-child", "--child")
	prompt := filepath.Join(t.TempDir(), "damaged-prompt.txt")
	require.NoError(t, os.WriteFile(prompt, []byte("later"), 0o600))
	f.rush(t, "queue", "add", "--session", "broken-root", "--prompt-file", prompt)
	f.breakTree(t, "broken-root")
	out, stderr := f.output(t, "sessions", "delete", "broken-root", "--damaged")
	flat := strings.Join(strings.Fields(out+stderr), " ")
	require.Contains(t, flat, "2 session(s)")
	require.Contains(t, flat, ".damaged-")
	require.Zero(t, f.sharedCount(t, `SELECT COUNT(*) FROM queue_tasks`))
	f.requireUnregistered(t, "broken-root")
	f.requireUnregistered(t, "broken-child")
}

// Fails if the damaged option accepts a readable database.
func TestDeleteDamagedRefusesReadableTree(t *testing.T) {
	f := newFixture(t)
	f.run(t, "readable", "KEEP")
	_, stderr := f.failureOutput(t, "sessions", "delete", "readable", "--damaged")
	require.Contains(t, strings.Join(strings.Fields(stderr), " "), "without --damaged")
	require.Contains(t, f.rush(t, "sessions", "show", "readable", "--with-messages"), "KEEP")
}

// Fails if the normal delete path omits its damage hint.
func TestDeleteDamagedHintForCorruptTree(t *testing.T) {
	f := newFixture(t)
	f.run(t, "hint", "HINT")
	f.breakTree(t, "hint")
	_, stderr := f.failureOutput(t, "sessions", "delete", "hint")
	require.Contains(t, strings.Join(strings.Fields(stderr), " "), "retry with --damaged")
}

// Fails if deletion output hides the renamed damaged folder.
func TestDeleteDamagedPrintsAside(t *testing.T) {
	f := newFixture(t)
	f.run(t, "aside", "ASIDE")
	f.breakTree(t, "aside")
	out, stderr := f.output(t, "sessions", "delete", "aside", "--damaged")
	require.Contains(t, strings.Join(strings.Fields(out+stderr), " "), ".damaged-")
	f.rush(t, "sessions", "reindex")
	asideDirs, err := filepath.Glob(filepath.Join(f.data, "trees", "*damaged-*"))
	require.NoError(t, err)
	require.Len(t, asideDirs, 1)
}

// Fails if a missing tree database is not classified as damage.
func TestDeleteDamagedMissingTree(t *testing.T) {
	f := newFixture(t)
	f.run(t, "missing", "MISSING")
	store, err := treestore.New(context.Background(), f.data, 1)
	require.NoError(t, err)
	_, err = store.Resolve(context.Background(), "missing")
	require.NoError(t, err)
	require.NoError(t, store.Close())
	dbs := f.treeDatabases(t)
	require.Len(t, dbs, 1)
	require.NoError(t, os.Remove(dbs[0]))
	f.rush(t, "sessions", "delete", "missing", "--damaged")
	f.requireUnregistered(t, "missing")
}

// Fails if hash lookup opens the damaged database instead of using the registry.
func TestDeleteDamagedHashWithoutSummary(t *testing.T) {
	f := newFixture(t)
	f.run(t, "hash-damaged", "HASHED")
	f.breakTree(t, "hash-damaged")
	f.rush(t, "sessions", "delete", session.HashID("hash-damaged")[:8], "--damaged")
	f.requireUnregistered(t, "hash-damaged")
}

// Fails if DeleteDamaged ignores held session locks.
func TestDeleteDamagedRefusesHeldSessionLock(t *testing.T) {
	f := newFixture(t)
	f.run(t, "locked", "LOCKED")
	f.breakTree(t, "locked")
	lock, err := sessionlock.TryAcquireSessionLock(f.data, "locked")
	require.NoError(t, err)
	defer func() { require.NoError(t, lock.Release()) }()
	_, stderr := f.failureOutput(t, "sessions", "delete", "locked", "--damaged")
	flat := strings.Join(strings.Fields(stderr), " ")
	require.Contains(t, flat, "lock is held or unknown")
	require.NoError(t, lock.Release())
	f.rush(t, "sessions", "delete", "locked", "--damaged")
	f.requireUnregistered(t, "locked")
}

// delete removes the session, its queued work, registry entries and, with the
// last session, the tree folder. Fails if routed.DeleteTreeGuarded refuses a
// tree session, skips deleteSharedRows or never calls DropTrees.
func TestDeleteOfTreeSession(t *testing.T) {
	f := newFixture(t)
	f.run(t, "moved", "FIRST-TEXT")
	f.rush(t, "sessions", "fork", "moved", "--session", "kid", "--child")
	f.rush(t, "sessions", "inject", "moved", "-m", "PENDING-TEXT")
	prompt := filepath.Join(t.TempDir(), "prompt.txt")
	require.NoError(t, os.WriteFile(prompt, []byte("QUEUED-TEXT"), 0o600))
	f.rush(t, "queue", "add", "--session", "moved", "--prompt-file", prompt)
	require.Equal(t, 1, f.sharedCount(t, `SELECT COUNT(*) FROM queue_tasks`))

	// A child goes alone. Fails if CommitDelete ignores empty.
	f.rush(t, "sessions", "delete", "kid")
	f.requireFailure(t, "sessions", "show", "kid")
	require.Len(t, f.treeDatabases(t), 1)
	require.Equal(t, 1, f.sharedCount(t, `SELECT COUNT(*) FROM queue_tasks`))

	f.rush(t, "sessions", "delete", "moved")

	f.requireFailure(t, "sessions", "show", "moved")
	require.Zero(t, f.sharedCount(t, `SELECT COUNT(*) FROM queue_tasks`))
	require.Empty(t, f.treeDatabases(t))
	f.requireUnregistered(t, "moved")

	f.run(t, "moved", "AGAIN-TEXT")
	require.NotContains(t, f.rush(t, "sessions", "show", "moved", "--with-messages"), "FIRST-TEXT")
}

// Another process holds the tree open: the rows go at once, the folder at the
// latest with the next command after it lets go (Windows cannot remove it
// before). Fails if a failed removal forgets the tree_drops row.
func TestDeleteWhileTreeIsOpen(t *testing.T) {
	f := newFixture(t)
	f.run(t, "moved", "FIRST-TEXT")
	ctx := context.Background()
	store, err := treestore.New(ctx, f.data, 1)
	require.NoError(t, err)
	treeID, err := store.Resolve(ctx, "moved")
	require.NoError(t, err)
	_, err = store.Open(ctx, treeID)
	require.NoError(t, err)
	closed := false
	closeStore := func() {
		if !closed {
			closed = true
			require.NoError(t, store.Release(treeID))
			require.NoError(t, store.Close())
		}
	}
	t.Cleanup(closeStore)

	f.rush(t, "sessions", "delete", "moved")
	f.requireFailure(t, "sessions", "show", "moved")

	closeStore()
	f.run(t, "other", "NEXT-TEXT")
	require.Len(t, f.treeDatabases(t), 1)
}

func (f *fixture) failureOutput(t *testing.T, args ...string) (string, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd, stdout, stderr := f.command(t, ctx, args...)
	require.Error(t, cmd.Run(), "stdout: %s\nstderr: %s", stdout, stderr)
	return stdout.String(), stderr.String()
}

// ageTree runs an update on the tree database of the session.
func (f *fixture) ageTree(t *testing.T, session, query string) {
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
	_, err = conns.Write.ExecContext(ctx, query)
	require.NoError(t, err)
}

func (f *fixture) requireFailure(t *testing.T, args ...string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd, stdout, stderr := f.command(t, ctx, args...)
	require.Error(t, cmd.Run(), "stdout: %s\nstderr: %s", stdout, stderr)
}

func (f *fixture) treeDatabases(t *testing.T) []string {
	t.Helper()
	found, err := filepath.Glob(filepath.Join(f.data, "trees", "*", "tree.db"))
	require.NoError(t, err)
	return found
}

func (f *fixture) sharedCount(t *testing.T, query string) int {
	t.Helper()
	conn, err := db.Connect(context.Background(), f.data)
	require.NoError(t, err)
	defer func() { require.NoError(t, db.ReleaseConn(conn)) }()
	return counter(t, conn)(query)
}

func (f *fixture) requireUnregistered(t *testing.T, session string) {
	t.Helper()
	ctx := context.Background()
	store, err := treestore.New(ctx, f.data, 1)
	require.NoError(t, err)
	defer func() { require.NoError(t, store.Close()) }()
	_, err = store.Resolve(ctx, session)
	require.ErrorIs(t, err, treestore.ErrUnknownSession)
}
