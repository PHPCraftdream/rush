package treee2etest

import (
	"context"
	"testing"

	"github.com/PHPCraftdream/rush/internal/store/treestore"
	"github.com/stretchr/testify/require"
)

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
	t.Setenv(treestore.SwitchEnv, "1")
	ctx := context.Background()
	store := treestore.OpenForLayout(ctx, f.data, "per_tree")
	require.NotNil(t, store)
	defer func() { require.NoError(t, store.Close()) }()
	treeID, err := store.RootTree(ctx, root)
	require.NoError(t, err)
	return treeID
}
