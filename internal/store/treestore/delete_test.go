package treestore

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/PHPCraftdream/rush/internal/kit/fs/filelock"
	"github.com/stretchr/testify/require"
)

// Fails if damaged tree deletion proceeds despite a live writer mark.
func TestDeleteDamagedRefusesLiveWriter(t *testing.T) {
	ctx := context.Background()
	s := newStore(t, t.TempDir(), 2)
	require.NoError(t, s.register(ctx, "root", true))
	require.NoError(t, os.WriteFile(filepath.Join(s.treeDir("root"), treeDBName), []byte(strings.Repeat("not a database ", 512)), 0o600))
	marker, err := filelock.AcquireFileLockContext(ctx, s.writerPath("foreign"))
	require.NoError(t, err)
	defer func() { require.NoError(t, marker.Release()) }()
	_, err = s.registry.ExecContext(ctx, `INSERT INTO tree_dirty(tree_id, writer_id) VALUES('root', 'foreign')`)
	require.NoError(t, err)
	unlock, err := s.LockDeletes(ctx)
	require.NoError(t, err)
	defer unlock()
	_, _, err = s.DeleteDamaged(ctx, "root", nil)
	require.ErrorContains(t, err, "live or unknown writer")
}

// Fails if prepare is skipped, or a folder moved by a call cut short stops the next.
func TestDeleteDamagedHonorsTheGuardAndRepeats(t *testing.T) {
	ctx := context.Background()
	s := newStore(t, t.TempDir(), 2)
	require.NoError(t, s.register(ctx, "root", true))
	require.NoError(t, os.WriteFile(filepath.Join(s.treeDir("root"), treeDBName), []byte(strings.Repeat("not a database ", 512)), 0o600))
	unlock, err := s.LockDeletes(ctx)
	require.NoError(t, err)
	defer unlock()
	blocked := errors.New("session lock held")
	_, _, err = s.DeleteDamaged(ctx, "root", func(ids []string) error {
		require.Equal(t, []string{"root"}, ids)
		return blocked
	})
	require.ErrorIs(t, err, blocked)
	requireTree(t, s, "root", "root")
	require.NoError(t, os.Rename(s.treeDir("root"), s.treeDir("root")+asideMark+"cut-short"))
	_, aside, err := s.DeleteDamaged(ctx, "root", nil)
	require.NoError(t, err)
	require.Empty(t, aside)
	requireUnindexed(t, s, "root")
}

// Fails if cancellation is ignored before tree deletion starts.
func TestDeleteDamagedHonorsCancellation(t *testing.T) {
	ctx := context.Background()
	s := newStore(t, t.TempDir(), 1)
	require.NoError(t, s.register(ctx, "root", true))
	require.NoError(t, os.WriteFile(filepath.Join(s.treeDir("root"), treeDBName), []byte(strings.Repeat("not a database ", 512)), 0o600))
	unlock, err := s.LockDeletes(ctx)
	require.NoError(t, err)
	defer unlock()
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	_, _, err = s.DeleteDamaged(cancelled, "root", nil)
	require.ErrorIs(t, err, context.Canceled)
	requireTree(t, s, "root", "root")
}

// Fails if tree deletion leaves stale registry rows or counts the aside folder.
func TestDeleteDamagedCleansRegistryAndAsideIsIgnored(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	s := newStore(t, dataDir, 2)
	require.NoError(t, s.register(ctx, "root", true))
	require.NoError(t, s.AddChild(ctx, "child", "root"))
	require.NoError(t, os.WriteFile(filepath.Join(s.treeDir("root"), treeDBName), []byte(strings.Repeat("not a database ", 512)), 0o600))
	unlock, err := s.LockDeletes(ctx)
	require.NoError(t, err)
	ids, aside, err := s.DeleteDamaged(ctx, "child", nil)
	unlock()
	require.NoError(t, err)
	require.ElementsMatch(t, []string{"root", "child"}, ids)
	require.DirExists(t, aside)
	for _, table := range []string{"trees", "session_index", "root_index", "tree_work", "pending_deletes", "tree_drops", "session_summaries", "tree_summaries", "tree_dirty"} {
		require.Zero(t, countRows(t, s, table))
	}
	require.False(t, hasTreeDirs(filepath.Join(dataDir, "trees")))
	require.NoError(t, s.Close())
}

// Fails if RegistrySessionIDs omits sessions retained only in summaries.
func TestRegistrySessionIDsUnionsSummaryAndIndex(t *testing.T) {
	ctx := context.Background()
	s := newStore(t, t.TempDir(), 1)
	require.NoError(t, s.register(ctx, "root", true))
	_, err := s.registry.ExecContext(ctx, `INSERT INTO session_summaries(session_id, tree_id, workspace_root, updated_at, active_at, spent, "row") VALUES('summary-only', 'root', '', 0, 0, 0, '{}')`)
	require.NoError(t, err)
	ids, err := s.RegistrySessionIDs(ctx)
	require.NoError(t, err)
	require.ElementsMatch(t, []string{"root", "summary-only"}, ids)
}

// Fails if Damaged treats shared, empty, or readable trees as damaged.
func TestDamagedRequiresResidentTree(t *testing.T) {
	ctx := context.Background()
	s := newStore(t, t.TempDir(), 1)
	require.NoError(t, s.register(ctx, "root", true))
	damaged, err := s.Damaged(ctx, "root")
	require.NoError(t, err)
	require.False(t, damaged)
	_, err = s.registry.ExecContext(ctx, `INSERT INTO trees(tree_id, created_at, residency) VALUES('shared', 'now', ?)`, ResidencyShared)
	require.NoError(t, err)
	_, err = s.registry.ExecContext(ctx, `INSERT INTO session_index(session_id, tree_id) VALUES('shared-session', 'shared')`)
	require.NoError(t, err)
	_, err = s.Damaged(ctx, "shared-session")
	require.ErrorIs(t, err, ErrUnknownSession)
	_, err = s.Damaged(ctx, "")
	require.ErrorIs(t, err, ErrUnknownSession)
}

// A pooled handle must follow a tree deleted and made anew by another process.
// Fails on Linux if lease stops comparing the database file.
func TestPooledHandleFollowsARecreatedTree(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	first, err := New(ctx, dir, 4)
	require.NoError(t, err)
	defer func() { require.NoError(t, first.Close()) }()
	second, err := New(ctx, dir, 4)
	require.NoError(t, err)
	defer func() { require.NoError(t, second.Close()) }()

	require.NoError(t, first.Create(ctx, "root"))
	_, release, err := first.Lease(ctx, "root")
	require.NoError(t, err)
	release()

	unlock, err := second.LockDeletes(ctx)
	require.NoError(t, err)
	require.NoError(t, second.CommitDelete(ctx, "root", []string{"root"}, true))
	require.NoError(t, second.DropTrees(ctx))
	unlock()
	require.NoError(t, second.Create(ctx, "root"))

	writer, release, err := second.Lease(ctx, "root")
	require.NoError(t, err)
	_, err = writer.Write.ExecContext(ctx, `CREATE TABLE seen (x INTEGER)`)
	require.NoError(t, err)
	release()

	reader, release, err := first.Lease(ctx, "root")
	require.NoError(t, err)
	defer release()
	var n int
	require.NoError(t, reader.Write.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE name = 'seen'`).Scan(&n))
	require.Equal(t, 1, n)
}

// Damage inside the file lets its own process open and mark it. Fails if
// DeleteDamaged does not evict first or takes its own stale mark for a writer.
func TestDeleteDamagedIgnoresItsOwnMark(t *testing.T) {
	ctx := context.Background()
	s := newStore(t, t.TempDir(), 1)
	require.NoError(t, s.register(ctx, "root", true))
	_, err := s.Open(ctx, "root")
	require.NoError(t, err)
	require.NoError(t, s.Release("root"))
	require.Equal(t, 1, countRows(t, s, "tree_dirty"))
	require.NoError(t, s.evict(ctx, "root"))
	require.Equal(t, 1, countRows(t, s, "tree_dirty"), "no summarizer, so the mark stays")
	require.NoError(t, os.WriteFile(filepath.Join(s.treeDir("root"), treeDBName), []byte(strings.Repeat("not a database ", 512)), 0o600))

	_, aside, err := s.DeleteDamaged(ctx, "root", nil)
	require.NoError(t, err)
	require.DirExists(t, aside)
}

// Fails if CommitDelete drops a tree that still has an indexed session: a child
// created while its parent is deleted would go with the folder.
func TestCommitDeleteKeepsATreeWithANewChild(t *testing.T) {
	ctx := context.Background()
	s := newStore(t, t.TempDir(), 2)
	require.NoError(t, s.register(ctx, "root", true))
	require.NoError(t, s.AddChild(ctx, "child", "root"))
	require.NoError(t, s.CommitDelete(ctx, "root", []string{"root"}, true))
	require.NoError(t, s.DropTrees(ctx))
	requireTree(t, s, "child", "root")
	requireUnindexed(t, s, "root")
	require.FileExists(t, filepath.Join(s.treeDir("root"), treeDBName))

	require.NoError(t, s.CommitDelete(ctx, "root", []string{"child"}, true))
	require.NoError(t, s.DropTrees(ctx))
	require.NoDirExists(t, s.treeDir("root"))
}
