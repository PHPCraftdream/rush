package routed_test

import (
	"context"
	"encoding/json"
	"testing"

	coresession "github.com/PHPCraftdream/rush/internal/session/service"
	"github.com/PHPCraftdream/rush/internal/session/service/routed"
	"github.com/PHPCraftdream/rush/internal/store/db"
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
