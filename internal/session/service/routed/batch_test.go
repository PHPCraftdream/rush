package routed

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/PHPCraftdream/rush/internal/session/jobbatch"
	coresession "github.com/PHPCraftdream/rush/internal/session/service"
	"github.com/PHPCraftdream/rush/internal/store/db"
	"github.com/PHPCraftdream/rush/internal/store/treestore"
	"github.com/stretchr/testify/require"
)

// Why a sessionbatch.BatchStore method may stay on the shared store.
var sharedBatchMethods = map[string]string{
	// The hook calls these on the store of the root's database.
	"Reserve": "commit hook", "ReserveIdentity": "commit hook", "Project": "commit hook",
	// Rootless or multi-owner maintenance of the shared store (step R3-5).
	"BatchRecoverDeadHost": "R3-5", "BatchRecoverPass": "R3-5", "RecoverHostsOnce": "R3-5",
	"BatchCountExpired": "per tree: PurgeEachTree", "BatchPurgeExpired": "per tree: PurgeEachTree",
	"BatchPurgeExpiredWithin": "per tree: Retention",
	// Reset and rerun pick the database themselves (SessionHandles); the rest
	// are refused or not routed.
	"BatchOwnerDeleteHistory": "R3-6", "BatchHistoryReconcileDelivery": "R3-6",
	"BatchDisposeLegacyBoundNotices": "R3-6", "BatchResetOwnerHistory": "caller routes", "BatchRerunReconcile": "caller routes",
	"BatchHistorySnapshot": "R3-7", "BatchHistoryRootViews": "R3-7",
	"BatchCountJobsOlderThan": "per tree: PurgeEachTree", "BatchPurgeJobsOlderThan": "per tree: PurgeEachTree",
}

func batchStoreMethods(t *testing.T, pattern string) []string {
	t.Helper()
	files, err := filepath.Glob(pattern)
	require.NoError(t, err)
	var out []string
	for _, path := range files {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.SkipObjectResolution)
		require.NoError(t, err)
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Recv == nil || !fn.Name.IsExported() {
				continue
			}
			if star, ok := fn.Recv.List[0].Type.(*ast.StarExpr); ok {
				if ident, ok := star.X.(*ast.Ident); ok && ident.Name == "BatchStore" {
					out = append(out, fn.Name.Name)
				}
			}
		}
	}
	slices.Sort(out)
	return out
}

// Fails if a BatchStore method is added without a routing decision.
func TestEveryBatchStoreMethodHasARoute(t *testing.T) {
	inner := batchStoreMethods(t, filepath.Join("..", "..", "batch", "sessionbatch", "*.go"))
	routedHere := batchStoreMethods(t, "batch*.go")
	require.NotEmpty(t, inner)
	for _, name := range inner {
		_, shared := sharedBatchMethods[name]
		require.NotEqual(t, shared, slices.Contains(routedHere, name), "%s must be routed or listed as shared", name)
	}
	for name := range sharedBatchMethods {
		require.Contains(t, inner, name)
	}
}

// Older builds are shut out before a tree holds a durable root. Fails without
// the FenceOlderWritersSQL call in byTree.
func TestDurableSubmitFencesSharedBeforeTheTreeWrite(t *testing.T) {
	ctx := context.Background()
	data := t.TempDir()
	shared, err := db.Connect(ctx, data)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.ReleaseConn(shared)) })
	tree := treestore.OpenForLayout(ctx, data, "per_tree")
	require.NotNil(t, tree)
	t.Cleanup(func() { require.NoError(t, tree.Close()) })
	require.NoError(t, tree.ReserveTreeRoot(ctx, "owner"))
	store := NewBatchStore(shared, nil).Routed(Trees{Store: tree})
	fenced := func() (n int) {
		t.Helper()
		require.NoError(t, shared.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM goose_db_version WHERE version_id = 99999999999999`).Scan(&n))
		return n
	}
	submit := func(root string, stamp *jobbatch.AdmissionStamp) {
		t.Helper()
		parts, err := store.byTree(ctx, coresession.BatchCommitIdentity{Owner: "owner"}, jobbatch.Transition{
			Event: jobbatch.Event{Type: jobbatch.EventSubmit, Root: jobbatch.ID(root), Stamp: stamp},
		})
		require.NoError(t, err)
		require.Contains(t, parts, "owner")
	}

	submit("plain", nil)
	require.Zero(t, fenced())
	submit("durable", &jobbatch.AdmissionStamp{})
	require.Equal(t, 1, fenced())
}

// A commit survives a passing failure to open its tree. Fails if commit leases
// the tree without leaseToCommit.
func TestCommitRetriesOpeningItsTree(t *testing.T) {
	ctx := context.Background()
	data := t.TempDir()
	shared, err := db.Connect(ctx, data)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.ReleaseConn(shared)) })
	tree := treestore.OpenForLayout(ctx, data, "per_tree")
	require.NotNil(t, tree)
	t.Cleanup(func() { require.NoError(t, tree.Close()) })
	require.NoError(t, tree.ReserveTreeRoot(ctx, "owner"))
	require.NoError(t, tree.AddRoot(ctx, "root", "owner"))
	hook := NewBatchCommitHook(NewBatchStore(shared, nil).Routed(Trees{Store: tree}),
		coresession.BatchCommitIdentity{Host: "host", Runner: "runner", Owner: "owner"})
	transition := jobbatch.Transition{
		Event:   jobbatch.Event{Type: jobbatch.EventStarted, Root: "root"},
		Changed: []jobbatch.NodeView{{ID: "root", Root: "root"}},
	}
	// A folder in place of the lock file fails every open at once.
	found, err := filepath.Glob(filepath.Join(data, "trees", "*", "tree.db"))
	require.NoError(t, err)
	require.Len(t, found, 1)
	lock := filepath.Join(filepath.Dir(found[0]), "summary.lock")
	require.NoError(t, os.RemoveAll(lock))
	require.NoError(t, os.Mkdir(lock, 0o700))
	waits := 0
	wait := commitLeaseWait
	t.Cleanup(func() { commitLeaseWait = wait })
	commitLeaseWait = func(context.Context, time.Duration) error {
		waits++
		if waits == 2 {
			return os.Remove(lock)
		}
		return nil
	}

	var opened []string
	tree.OnOpen(func(id string) { opened = append(opened, id) })
	_ = hook(ctx, transition) // the bare root has no row to update
	require.Equal(t, 2, waits)
	require.Equal(t, []string{"owner"}, opened)

	require.NoError(t, tree.Close())
	_, _, err = leaseToCommit(ctx, tree, "owner")
	require.ErrorIs(t, err, treestore.ErrClosed)
	require.Equal(t, 2, waits)
}
