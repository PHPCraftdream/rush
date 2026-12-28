package treestore

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// The routed package owns the real SummaryFunc and tests it; this one reads
// only what the mechanics need.
func titles(ctx context.Context, conns Conns) ([]SessionSummary, error) {
	rows, err := conns.Read.QueryContext(ctx, `SELECT id, title FROM sessions WHERE parent_session_id IS NULL`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SessionSummary
	for rows.Next() {
		var r SessionSummary
		if err := rows.Scan(&r.SessionID, &r.Row); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func summaryStore(t *testing.T, dataDir string, summarize SummaryFunc) *Store {
	t.Helper()
	s := OpenForLayout(context.Background(), dataDir, "per_tree")
	require.NotNil(t, s)
	t.Cleanup(func() { _ = s.Close() })
	if summarize != nil {
		s.SetSummarizer(summarize)
	}
	return s
}

func execTree(t *testing.T, s *Store, treeID string, queries ...string) {
	t.Helper()
	conns, release, err := s.Lease(context.Background(), treeID)
	require.NoError(t, err)
	defer release()
	for _, query := range queries {
		_, err := conns.Write.ExecContext(context.Background(), query)
		require.NoError(t, err, query)
	}
}

const insertRoot = `INSERT INTO sessions(id, title, updated_at, created_at) VALUES('root', 'old', 1, 1)`

// newSummarized is a tree "root" holding session "root", summarized and closed.
func newSummarized(t *testing.T) string {
	t.Helper()
	dataDir := t.TempDir()
	s := summaryStore(t, dataDir, titles)
	require.NoError(t, s.ReserveTreeRoot(context.Background(), "root"))
	execTree(t, s, "root", insertRoot)
	require.NoError(t, s.Close())
	return dataDir
}

func requireTrusted(t *testing.T, s *Store, title string) TreeSummary {
	t.Helper()
	trusted, open, err := s.Summaries(context.Background())
	require.NoError(t, err)
	require.Empty(t, open)
	require.Len(t, trusted, 1)
	require.Len(t, trusted[0].Sessions, 1)
	require.Equal(t, title, string(trusted[0].Sessions[0].Row))
	return trusted[0]
}

func requireUntrusted(t *testing.T, s *Store) {
	t.Helper()
	trusted, open, err := s.Summaries(context.Background())
	require.NoError(t, err)
	require.Empty(t, trusted)
	require.Equal(t, []string{"root"}, open)
}

func countRows(t *testing.T, s *Store, table string) int {
	t.Helper()
	var n int
	require.NoError(t, s.registry.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM `+table).Scan(&n))
	return n
}

// Fails if Open stops marking the tree, or Close stops writing the summary.
func TestOpenDistrustsTheSummaryUntilClose(t *testing.T) {
	ctx := context.Background()
	dataDir := newSummarized(t)
	observer := summaryStore(t, dataDir, nil)
	requireTrusted(t, observer, "old")

	writer := summaryStore(t, dataDir, titles)
	_, err := writer.Open(ctx, "root")
	require.NoError(t, err)
	requireUntrusted(t, observer)
	require.NoError(t, writer.Release("root"))
	execTree(t, writer, "root", `UPDATE sessions SET title = 'new'`)
	requireUntrusted(t, observer)

	require.NoError(t, writer.Close())
	requireTrusted(t, observer, "new")
	require.Zero(t, countRows(t, observer, "tree_dirty"))
}

// Fails if eviction closes a tree without evict (no summary).
func TestEvictionSummarizes(t *testing.T) {
	ctx := context.Background()
	s := summaryStore(t, t.TempDir(), titles)
	s.maxOpen = 1
	require.NoError(t, s.ReserveTreeRoot(ctx, "root"))
	require.NoError(t, s.ReserveTreeRoot(ctx, "other"))
	execTree(t, s, "root", insertRoot)
	execTree(t, s, "other")

	trusted, open, err := s.Summaries(ctx)
	require.NoError(t, err)
	require.Equal(t, []string{"other"}, open)
	require.Len(t, trusted, 1)
	require.Equal(t, "root", trusted[0].TreeID)
}

// Fails if eviction calls the summarizer while another writer is live.
func TestEvictionKeepsSummaryForAnotherLiveWriter(t *testing.T) {
	ctx := context.Background()
	dataDir := newSummarized(t)
	first := summaryStore(t, dataDir, titles)
	calls := 0
	second := summaryStore(t, dataDir, func(ctx context.Context, conns Conns) ([]SessionSummary, error) {
		calls++
		return titles(ctx, conns)
	})
	_, err := first.Open(ctx, "root")
	require.NoError(t, err)
	require.NoError(t, first.Release("root"))
	_, err = second.Open(ctx, "root")
	require.NoError(t, err)
	require.NoError(t, second.Release("root"))

	require.NoError(t, second.evict(ctx, "root"))
	require.Zero(t, calls)
	requireUntrusted(t, first)
	var own, other int
	require.NoError(t, first.registry.QueryRowContext(ctx, `SELECT COUNT(*) FROM tree_dirty WHERE tree_id = 'root' AND writer_id = ?`, second.writerID).Scan(&own))
	require.NoError(t, first.registry.QueryRowContext(ctx, `SELECT COUNT(*) FROM tree_dirty WHERE tree_id = 'root' AND writer_id = ?`, first.writerID).Scan(&other))
	require.Zero(t, own)
	require.Equal(t, 1, other)

	require.NoError(t, first.Close())
	_, err = second.Open(ctx, "root")
	require.NoError(t, err)
	require.NoError(t, second.Release("root"))
	require.NoError(t, second.evict(ctx, "root"))
	require.Equal(t, 1, calls)
}

// Fails if eviction drops marks or summaries without a summarizer.
func TestMarkStaysWithoutASummarizer(t *testing.T) {
	dataDir := newSummarized(t)
	writer := summaryStore(t, dataDir, nil)
	execTree(t, writer, "root", `UPDATE sessions SET title = 'new'`)
	require.NoError(t, writer.Close())

	observer := summaryStore(t, dataDir, nil)
	requireUntrusted(t, observer)
	require.Equal(t, 1, countRows(t, observer, "tree_dirty"))
}

// Fails if repairTree treats the writer of a live Store as dead, or skips a
// tree whose writer is dead.
func TestRepairSummarizesOnlyADeadWritersTree(t *testing.T) {
	ctx := context.Background()
	dataDir := newSummarized(t)
	writer := summaryStore(t, dataDir, nil)
	execTree(t, writer, "root", `UPDATE sessions SET title = 'new'`)

	repairer := summaryStore(t, dataDir, titles)
	require.NoError(t, repairer.RepairSummaries(ctx, 0))
	requireUntrusted(t, repairer)

	require.NoError(t, writer.Close())
	require.NoError(t, repairer.RepairSummaries(ctx, 0))
	requireTrusted(t, repairer, "new")
	require.Zero(t, countRows(t, repairer, "tree_dirty"))
}

// Fails if RepairSummaries stops closing idle trees of its own Store.
func TestRepairClosesIdleTrees(t *testing.T) {
	ctx := context.Background()
	s := summaryStore(t, t.TempDir(), titles)
	require.NoError(t, s.ReserveTreeRoot(ctx, "root"))
	execTree(t, s, "root", insertRoot)

	require.NoError(t, s.RepairSummaries(ctx, 0))
	requireUntrusted(t, s)

	s.mu.Lock()
	s.entries["root"].idle = time.Now().Add(-2 * idleSummaryAfter)
	s.mu.Unlock()
	require.NoError(t, s.RepairSummaries(ctx, 0))
	requireTrusted(t, s, "old")
}

// Fails if CommitDelete keeps a row of any of the three tables.
func TestCommitDeleteLeavesNoSummaryRows(t *testing.T) {
	ctx := context.Background()
	dataDir := newSummarized(t)
	s := summaryStore(t, dataDir, titles)
	_, err := s.Open(ctx, "root")
	require.NoError(t, err)
	tables := []string{"tree_summaries", "session_summaries", "tree_dirty"}
	for _, table := range tables {
		require.Equal(t, 1, countRows(t, s, table), table)
	}

	require.NoError(t, s.CommitDelete(ctx, "root", []string{"root"}, true))
	for _, table := range tables {
		require.Zero(t, countRows(t, s, table), table)
	}
	require.NoError(t, s.Release("root"))
	require.NoError(t, s.Close())
}

// Each case fails if its term is dropped from workBitsSQL.
func TestWorkBits(t *testing.T) {
	ctx := context.Background()
	s := summaryStore(t, t.TempDir(), titles)
	require.NoError(t, s.ReserveTreeRoot(ctx, "root"))
	conns, release, err := s.Lease(ctx, "root")
	require.NoError(t, err)
	defer release()
	// Rows alone are under test, not their parents.
	_, err = conns.Write.ExecContext(ctx, `PRAGMA foreign_keys = OFF`)
	require.NoError(t, err)

	bits, err := readWorkBits(ctx, conns.Read)
	require.NoError(t, err)
	require.Zero(t, bits)

	const notice = `INSERT INTO session_notices(owner, kind, text, wake, created_at, updated_at) VALUES('root', 'KIND', '', 1, 1, 1)`
	for _, c := range []struct {
		table, insert string
		want          WorkBits
	}{
		{"session_drivers", `INSERT INTO session_drivers(session_id, host_id, pid, claimed_at) VALUES('root', 'h', 1, 1)`, HasDriver},
		{"session_notices", strings.Replace(notice, "KIND", "other", 1), HasDebt},
		{"session_notices", strings.Replace(notice, "KIND", "child_question", 1), HasDebt | HasQuestion},
		{"wake_schedules", `INSERT INTO wake_schedules(id, owner_session_id, kind, message, next_run_at, state, created_at, updated_at) VALUES('w', 'root', 'once', '', 1, 'active', 1, 1)`, HasWake},
		{"session_run_queue", `INSERT INTO session_run_queue(id, session_id, call_data, status, created_at, updated_at) VALUES('q', 'root', '', 'pending', 1, 1)`, HasQueue},
		{"orphan_call_outbox", `INSERT INTO orphan_call_outbox(id, session_id, call_data, status, created_at, updated_at) VALUES('o', 'root', '', 'processing', 1, 1)`, HasQueue},
		{"pending_injects", `INSERT INTO pending_injects(id, session_id, message_id, content, created_at) VALUES('i', 'root', 'm', '', 1)`, HasQueue},
	} {
		_, err := conns.Write.ExecContext(ctx, c.insert)
		require.NoError(t, err, c.table)
		bits, err := readWorkBits(ctx, conns.Read)
		require.NoError(t, err)
		require.Equal(t, c.want, bits, c.insert)
		_, err = conns.Write.ExecContext(ctx, `DELETE FROM `+c.table)
		require.NoError(t, err)
	}
}

// Fails if Open keeps the mark it added for a tree it then cannot open.
func TestFailedOpenKeepsTheSummaryTrusted(t *testing.T) {
	ctx := context.Background()
	dataDir := newSummarized(t)
	writer := summaryStore(t, dataDir, titles)
	path := filepath.Join(writer.treeDir("root"), treeDBName)
	for _, side := range []string{"-wal", "-shm"} {
		if err := os.Remove(path + side); err != nil {
			require.ErrorIs(t, err, os.ErrNotExist)
		}
	}
	require.NoError(t, os.WriteFile(path, []byte(strings.Repeat("not a database ", 512)), 0o600))
	_, err := writer.Open(ctx, "root")
	require.Error(t, err)
	requireTrusted(t, writer, "old")
}

// Fails if workRoots ignores only, drops a marked tree (this Store's included)
// or one without a summary.
func TestFilteredWalkSkipsOnlyTrustedTreesWithoutTheBit(t *testing.T) {
	ctx := context.Background()
	s := summaryStore(t, newSummarized(t), titles)
	walked := func(only ...WorkBits) (n int) {
		t.Helper()
		require.NoError(t, s.ReadTrees(ctx, func(Conns) error { n++; return nil }, only...))
		return n
	}
	require.Zero(t, walked(HasDriver))

	_, err := s.Open(ctx, "root")
	require.NoError(t, err)
	require.NoError(t, s.Release("root"))
	require.Equal(t, 1, walked(HasDriver))

	require.NoError(t, s.evict(ctx, "root"))
	require.Zero(t, walked(HasDriver))
	_, err = s.registry.ExecContext(ctx, `DELETE FROM tree_summaries`)
	require.NoError(t, err)
	require.Equal(t, 1, walked(HasDriver))
}

// Fails if readTree releases with used=true (the second repair leaves the tree
// pooled), or a tree a walk opened has no idle time (the first one closes it).
func TestWalksDoNotKeepATreeFromSettling(t *testing.T) {
	ctx := context.Background()
	s := summaryStore(t, newSummarized(t), titles)
	walk := func() {
		t.Helper()
		require.NoError(t, s.ReadTrees(ctx, func(Conns) error { return nil }))
	}

	walk()
	require.NoError(t, s.RepairSummaries(ctx, 0))
	requireUntrusted(t, s)

	s.mu.Lock()
	s.entries["root"].idle = time.Now().Add(-2 * idleSummaryAfter)
	s.mu.Unlock()
	walk()
	require.NoError(t, s.RepairSummaries(ctx, 0))
	requireTrusted(t, s, "old")
}

// Fails if repairTree keeps this Store's mark of a tree it holds no handles of
// (the second Reindex leaves "root" busy), or removes the live writer file.
func TestReindexRetriesATreeThisStoreFailedToSummarize(t *testing.T) {
	ctx := context.Background()
	s := summaryStore(t, newSummarized(t), func(context.Context, Conns) ([]SessionSummary, error) {
		return nil, errors.New("no summary")
	})
	execTree(t, s, "root", `UPDATE sessions SET title = 'new'`)
	_, _, err := s.Reindex(ctx)
	require.True(t, IsUnreadable(err), "%v", err)

	s.SetSummarizer(titles)
	summarized, busy, err := s.Reindex(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, summarized)
	require.Zero(t, busy)
	requireTrusted(t, s, "new")
	require.Zero(t, countRows(t, s, "tree_dirty"))
	require.FileExists(t, s.writerPath(s.writerID))
}

// Fails if restoreTree does not restore session indexes, child sessions, or work pointers.
func TestRestoreTreeRestoresRegistryPointersAndWork(t *testing.T) {
	ctx := context.Background()
	dataDir := newSummarized(t)
	s := summaryStore(t, dataDir, titles)
	execTree(t, s, "root",
		`INSERT INTO sessions(id, parent_session_id, title, updated_at, created_at) VALUES('child', 'root', 'child', 2, 2)`,
		`INSERT INTO messages(id, session_id, role, finished_at, created_at, updated_at) VALUES('unfinished', 'child', 'assistant', NULL, 2, 2)`,
		`INSERT INTO wake_schedules(id, owner_session_id, kind, message, next_run_at, state, created_at, updated_at) VALUES('wake', 'root', 'once', 'wake', 9999999999, 'active', 2, 2)`)
	_, err := s.registry.ExecContext(ctx, `DELETE FROM trees WHERE tree_id = 'root'`)
	require.NoError(t, err)
	_, err = s.registry.ExecContext(ctx, `DELETE FROM session_index`)
	require.NoError(t, err)
	_, err = s.registry.ExecContext(ctx, `INSERT INTO session_index(session_id, tree_id) VALUES('unrelated', 'other')`)
	require.NoError(t, err)

	_, _, err = s.Reindex(ctx)
	require.NoError(t, err)
	for _, id := range []string{"root", "child"} {
		var got string
		require.NoError(t, s.registry.QueryRowContext(ctx, `SELECT tree_id FROM session_index WHERE session_id = ?`, id).Scan(&got))
		require.Equal(t, "root", got)
	}
	for _, kind := range []WorkKind{WorkTurn, WorkWake} {
		var got int
		require.NoError(t, s.registry.QueryRowContext(ctx, `SELECT COUNT(*) FROM tree_work WHERE tree_id = 'root' AND kind = ?`, string(kind)).Scan(&got))
		require.Equal(t, 1, got, kind)
	}
	var unrelated string
	require.NoError(t, s.registry.QueryRowContext(ctx, `SELECT tree_id FROM session_index WHERE session_id = 'unrelated'`).Scan(&unrelated))
	require.Equal(t, "other", unrelated)

	_, err = s.registry.ExecContext(ctx, `DELETE FROM tree_work WHERE tree_id = 'root'`)
	require.NoError(t, err)
	_, err = s.registry.ExecContext(ctx, `INSERT INTO tree_work(tree_id, kind) VALUES('unrelated', 'wake')`)
	require.NoError(t, err)
	_, _, err = s.Reindex(ctx)
	require.NoError(t, err)
	for _, kind := range []WorkKind{WorkTurn, WorkWake} {
		var got int
		require.NoError(t, s.registry.QueryRowContext(ctx, `SELECT COUNT(*) FROM tree_work WHERE tree_id = 'root' AND kind = ?`, string(kind)).Scan(&got))
		require.Equal(t, 1, got, kind)
	}
	var untouched string
	require.NoError(t, s.registry.QueryRowContext(ctx, `SELECT kind FROM tree_work WHERE tree_id = 'unrelated'`).Scan(&untouched))
	require.Equal(t, "wake", untouched)
}

// Fails if restoreTree writes registry rows outside its transaction on a conflict.
func TestRestoreTreeConflictRollsBack(t *testing.T) {
	ctx := context.Background()
	s := summaryStore(t, newSummarized(t), titles)
	_, err := s.registry.ExecContext(ctx, `UPDATE session_index SET tree_id = 'other' WHERE session_id = 'root'`)
	require.NoError(t, err)
	_, err = s.registry.ExecContext(ctx, `DELETE FROM trees WHERE tree_id = 'root'`)
	require.NoError(t, err)
	_, err = s.registry.ExecContext(ctx, `DELETE FROM tree_summaries WHERE tree_id = 'root'`)
	require.NoError(t, err)
	_, _, err = s.Reindex(ctx)
	require.ErrorContains(t, err, `already indexed in tree "other"`)
	require.Zero(t, countRows(t, s, "tree_summaries"))
	var count int
	require.NoError(t, s.registry.QueryRowContext(ctx, `SELECT COUNT(*) FROM trees WHERE tree_id = 'root'`).Scan(&count))
	require.Zero(t, count)
}

// Fails if restoreTrees drops the skip of trees being deleted.
func TestRestoreTreesDoesNotResurrectDeleteMarkers(t *testing.T) {
	for _, table := range []string{"pending_deletes", "tree_drops"} {
		t.Run(table, func(t *testing.T) {
			ctx := context.Background()
			dataDir := newSummarized(t)
			s := summaryStore(t, dataDir, titles)
			_, err := s.registry.ExecContext(ctx, `DELETE FROM trees WHERE tree_id = 'root'`)
			require.NoError(t, err)
			if table == "pending_deletes" {
				_, err = s.registry.ExecContext(ctx, `INSERT INTO pending_deletes(session_id, tree_id) VALUES('root', 'root')`)
			} else {
				_, err = s.registry.ExecContext(ctx, `INSERT INTO tree_drops(tree_id) VALUES('root')`)
			}
			require.NoError(t, err)
			_, _, err = s.Reindex(ctx)
			require.NoError(t, err)
			require.Zero(t, countRows(t, s, "trees"))
		})
	}
}

// Fails if setRegistryAside overwrites or deletes the original corrupt bytes.
func TestSetRegistryAsideKeepsTheBytes(t *testing.T) {
	path := filepath.Join(t.TempDir(), registryName)
	original := []byte("original damaged registry bytes\x00")
	require.NoError(t, os.WriteFile(path, original, 0o600))
	require.NoError(t, setRegistryAside(path))
	require.NoFileExists(t, path)
	backups, err := filepath.Glob(path + ".damaged-*")
	require.NoError(t, err)
	require.Len(t, backups, 1)
	got, err := os.ReadFile(backups[0])
	require.NoError(t, err)
	require.Equal(t, original, got)
}

// Fails if restoreTrees stops checking cancellation before reading tree folders.
func TestRestoreTreesRefusesCancelledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	s := summaryStore(t, newSummarized(t), titles)
	_, _, err := s.Reindex(ctx)
	require.ErrorIs(t, err, context.Canceled)
}

// Fails if: anyWorkSQL forgets web_queue_items; restoreTree takes the id only
// from the root's own row; or it fails on a tree without sessions.
func TestReindexRestoresUnusualTrees(t *testing.T) {
	ctx := context.Background()
	s := summaryStore(t, newSummarized(t), titles)
	require.NoError(t, s.ReserveTreeRoot(ctx, "empty"))
	execTree(t, s, "root",
		`INSERT INTO sessions(id, parent_session_id, title, updated_at, created_at) VALUES('child', 'root', 'child', 2, 2)`,
		`INSERT INTO web_queue_items(id, session_id, client_op_id, seq, state, payload_json, op_digest, created_at, updated_at) VALUES('i', 'child', 'op', 1, 'pending', '{}', 'd', 1, 1)`,
		`DELETE FROM sessions WHERE id = 'root'`)
	require.NoError(t, s.evict(ctx, "root"))
	for _, table := range []string{"trees WHERE tree_id = 'root'", "session_index WHERE tree_id = 'root'", "tree_work"} {
		_, err := s.registry.ExecContext(ctx, `DELETE FROM `+table)
		require.NoError(t, err)
	}

	_, _, err := s.Reindex(ctx)

	require.NoError(t, err)
	requireTree(t, s, "child", "root")
	trees, err := s.WorkTrees(ctx, WorkQueue)
	require.NoError(t, err)
	require.Equal(t, []string{"root"}, trees)
}

// Fails if New does not take lockRebuild, or leaves the files of dead writers.
func TestNewWaitsForARebuildAndDropsDeadWriters(t *testing.T) {
	dataDir := newSummarized(t)
	dir := filepath.Join(dataDir, "trees")
	dead := filepath.Join(dir, "writer-dead.lock")
	require.NoError(t, os.WriteFile(dead, nil, 0o600))
	unlock, err := lockRebuild(context.Background(), dir)
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	_, err = New(ctx, dataDir, 1)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.FileExists(t, dead)
	unlock()

	s := newStore(t, dataDir, 1)
	require.NoFileExists(t, dead)
	require.FileExists(t, s.writerPath(s.writerID))
}
