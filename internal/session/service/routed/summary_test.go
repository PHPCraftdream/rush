package routed_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	coresession "github.com/PHPCraftdream/rush/internal/session/service"
	"github.com/PHPCraftdream/rush/internal/session/service/routed"
	"github.com/PHPCraftdream/rush/internal/store/db"
	"github.com/PHPCraftdream/rush/internal/store/db/migrater"
	"github.com/PHPCraftdream/rush/internal/store/treestore"
	"github.com/stretchr/testify/require"
)

// Fails if Wrap stops handing the tree store its SummaryFunc, or summarize
// takes the root's own cost instead of the subtree's.
func TestCloseSummarizesARoutedTree(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	conn, err := db.Connect(ctx, dataDir)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.ReleaseConn(conn)) })
	tree := treestore.OpenForLayout(ctx, dataDir, "per_tree")
	require.NotNil(t, tree)
	t.Cleanup(func() { require.NoError(t, tree.Close()) })
	base := coresession.NewServiceWithWorkspace(db.New(conn), conn, nil, nil, "", "", true, coresession.WithTreeStore(tree))
	sessions := routed.Wrap(base, tree)

	root, err := sessions.Create(ctx, "summarized")
	require.NoError(t, err)
	_, err = sessions.CreateTaskSession(ctx, "summary-child", root.ID, "child")
	require.NoError(t, err)
	_, err = sessions.IncrementCost(ctx, "summary-child", 2)
	require.NoError(t, err)
	require.NoError(t, tree.Close())

	observer := treestore.OpenForLayout(ctx, dataDir, "per_tree")
	require.NotNil(t, observer)
	defer func() { require.NoError(t, observer.Close()) }()
	trusted, open, err := observer.Summaries(ctx)
	require.NoError(t, err)
	require.Empty(t, open)
	require.Len(t, trusted, 1)
	require.Zero(t, trusted[0].Work)
	require.Len(t, trusted[0].Sessions, 1)
	summary := trusted[0].Sessions[0]
	require.Equal(t, root.ID, summary.SessionID)
	require.InDelta(t, 2, summary.Spent, 1e-9)
	var row coresession.Session
	require.NoError(t, json.Unmarshal(summary.Row, &row))
	require.Equal(t, "summarized", row.Title)
}

// Fails if List, GetLast or the subtree reads open a tree whose summary is
// trusted, or SubtreeBudget ignores cost_base; then, once a writer marks the
// tree, if Summaries or SummaryOf believe the summary.
func TestSummaryIsReadOnlyWhileTheTreeIsUnmarked(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	conn, err := db.Connect(ctx, dataDir)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.ReleaseConn(conn)) })
	open := func() (*treestore.Store, coresession.Service) {
		tree := treestore.OpenForLayout(ctx, dataDir, "per_tree")
		require.NotNil(t, tree)
		t.Cleanup(func() { require.NoError(t, tree.Close()) })
		base := coresession.NewServiceWithWorkspace(db.New(conn), conn, nil, nil, "", "", true, coresession.WithTreeStore(tree))
		return tree, routed.Wrap(base, tree)
	}
	tree, sessions := open()
	root, err := sessions.Create(ctx, "before")
	require.NoError(t, err)
	_, err = sessions.CreateTaskSession(ctx, "budget-child", root.ID, "child")
	require.NoError(t, err)
	_, err = sessions.IncrementCost(ctx, "budget-child", 2)
	require.NoError(t, err)
	require.NoError(t, sessions.ResetCostBase(ctx, root.ID))
	_, err = sessions.IncrementCost(ctx, "budget-child", 3)
	require.NoError(t, err)
	treeID, err := tree.Resolve(ctx, root.ID)
	require.NoError(t, err)
	require.NoError(t, tree.Close())

	observer, observed := open()
	requireRead := func(title string, budget float64) {
		t.Helper()
		listed, err := observed.List(ctx)
		require.NoError(t, err)
		require.Len(t, listed, 1)
		require.Equal(t, title, listed[0].Title)
		last, err := observed.GetLast(ctx)
		require.NoError(t, err)
		require.Equal(t, title, last.Title)
		got, err := observed.SubtreeBudget(ctx, root.ID)
		require.NoError(t, err)
		require.InDelta(t, budget, got, 1e-9)
	}
	requireRead("before", 3)
	trusted, unsettled, err := observer.Summaries(ctx)
	require.NoError(t, err)
	require.Len(t, trusted, 1)
	require.Empty(t, unsettled, "reading a trusted tree opened and marked it")

	writer, _ := open()
	conns, err := writer.Open(ctx, treeID)
	require.NoError(t, err)
	defer func() { require.NoError(t, writer.Release(treeID)) }()
	inTree := coresession.NewService(db.New(conns.Write), conns.Write)
	require.NoError(t, inTree.Rename(ctx, root.ID, "after"))
	_, err = inTree.IncrementCost(ctx, "budget-child", 4)
	require.NoError(t, err)

	requireRead("after", 7)
}

// Another process marks a broken tree only while it fails to open it. Fails if
// List drops the tree instead of asking for its summary again.
func TestListKeepsATreeMarkedOnlyDuringAFailedOpen(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	conn, err := db.Connect(ctx, dataDir)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.ReleaseConn(conn)) })
	open := func() (*treestore.Store, coresession.Service) {
		tree := treestore.OpenForLayout(ctx, dataDir, "per_tree")
		require.NotNil(t, tree)
		t.Cleanup(func() { require.NoError(t, tree.Close()) })
		base := coresession.NewServiceWithWorkspace(db.New(conn), conn, nil, nil, "", "", true, coresession.WithTreeStore(tree))
		return tree, routed.Wrap(base, tree)
	}
	tree, sessions := open()
	root, err := sessions.Create(ctx, "calm")
	require.NoError(t, err)
	treeID, err := tree.Resolve(ctx, root.ID)
	require.NoError(t, err)
	require.NoError(t, tree.Close())
	files, err := filepath.Glob(filepath.Join(dataDir, "trees", "*", "tree.db"))
	require.NoError(t, err)
	require.Len(t, files, 1)
	require.NoError(t, os.WriteFile(files[0], []byte("not a database, whatever opens it"), 0o600))

	registry, err := migrater.OpenWriter(ctx, filepath.Join(dataDir, "trees", "tree_registry.db"))
	require.NoError(t, err)
	defer func() { require.NoError(t, registry.Close()) }()
	_, err = registry.ExecContext(ctx, `INSERT INTO tree_dirty(tree_id, writer_id) VALUES(?, 'other')`, treeID)
	require.NoError(t, err)

	_, observed := open()
	listed, err := observed.List(ctx)
	require.True(t, treestore.IsUnreadable(err), "a mark that stays hides the summary: %v", err)
	require.Empty(t, listed)

	// The other open ends once this one has marked the tree itself.
	_, err = registry.ExecContext(ctx, `CREATE TRIGGER other_ends AFTER INSERT ON tree_dirty BEGIN DELETE FROM tree_dirty WHERE writer_id = 'other'; END`)
	require.NoError(t, err)
	listed, err = observed.List(ctx)
	require.NoError(t, err)
	require.Len(t, listed, 1)
	require.Equal(t, "calm", listed[0].Title)
}
