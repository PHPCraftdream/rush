package session

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	_ "modernc.org/sqlite"

	"github.com/PHPCraftdream/rush/internal/store/db"
	"github.com/PHPCraftdream/rush/internal/store/db/dbtest"
	"github.com/PHPCraftdream/rush/internal/store/db/migrater"
)

func TestDeleteTreeGuardRollbackBeforeDelete(t *testing.T) {
	dbConn, q := newTestDB(t)
	svc := NewService(q, dbConn)
	ctx := context.Background()
	_, err := dbConn.ExecContext(ctx, "INSERT INTO sessions(id,title,updated_at,created_at) VALUES('guard-root','root',1,1)")
	require.NoError(t, err)
	guarded, ok := svc.(interface {
		DeleteTreeGuarded(context.Context, []string, func(context.Context, *sql.Tx) error) error
	})
	require.True(t, ok)
	called := false
	sentinel := errors.New("reject guarded deletion")
	err = guarded.DeleteTreeGuarded(ctx, []string{"guard-root"}, func(_ context.Context, tx *sql.Tx) error {
		called = true
		var count int
		if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM sessions WHERE id='guard-root'").Scan(&count); err != nil {
			return err
		}
		return sentinel
	})
	require.ErrorIs(t, err, sentinel)
	require.True(t, called)
	var count int
	require.NoError(t, dbConn.QueryRowContext(ctx, "SELECT COUNT(*) FROM sessions WHERE id='guard-root'").Scan(&count))
	require.Equal(t, 1, count)
}

func TestDeleteTreeRollbackOnFailure(t *testing.T) {
	dbConn, q := newTestDB(t)
	svc := NewService(q, dbConn)
	ctx := context.Background()
	_, err := dbConn.ExecContext(ctx, "INSERT INTO sessions(id,title,updated_at,created_at) VALUES('tree-root','root',1,1),('tree-child','child',1,1)")
	require.NoError(t, err)
	_, err = dbConn.ExecContext(ctx, "CREATE TRIGGER reject_child_delete BEFORE DELETE ON sessions WHEN OLD.id='tree-child' BEGIN SELECT RAISE(ABORT,'injected failure'); END")
	require.NoError(t, err)
	treeDeleter, ok := svc.(interface {
		DeleteTree(context.Context, []string) error
	})
	require.True(t, ok)
	deleteErr := treeDeleter.DeleteTree(ctx, []string{"tree-root", "tree-child"})
	var count int
	require.NoError(t, dbConn.QueryRowContext(ctx, "SELECT COUNT(*) FROM sessions WHERE id IN ('tree-root','tree-child')").Scan(&count))
	require.Equal(t, 2, count)
	require.Error(t, deleteErr, "injected child-delete failure must roll back the complete tree")
}

func newTestDB(t *testing.T) (*sql.DB, *db.Queries) {
	t.Helper()
	// Use file-based database in temp dir to avoid connection pool issues with :memory:
	// Each connection to :memory: creates a separate database; when sql.Open recycles
	// a connection (e.g., after ErrBadConn from context cancellation), data is lost.
	dbPath := filepath.Join(t.TempDir(), "test.DB")
	sqlDB, err := dbtest.Open(dbPath)
	require.NoError(t, err)
	t.Cleanup(func() { sqlDB.Close() })

	require.NoError(t, migrater.Migrate(context.Background(), sqlDB))
	// Tests here pin sessions.updated_at; the trigger would overwrite it.
	_, err = sqlDB.ExecContext(context.Background(), "DROP TRIGGER update_sessions_updated_at")
	require.NoError(t, err)

	return sqlDB, db.New(sqlDB)
}

// seedAdoptionTree inserts the minimal batch_nodes/batch_adoptions rows the
// DeleteTreeGuarded adoption fence reads: root 'adopt-root' owned by
// ownerSession with one delegated child row for childSession ("" = none),
// plus an adoption row in the given state ("" = no row).
func seedAdoptionTree(t *testing.T, dbConn *sql.DB, ownerSession, childSession, state string) {
	t.Helper()
	ctx := context.Background()
	_, err := dbConn.ExecContext(ctx, `INSERT INTO batch_nodes (node_id, root_id, owner_session_id, host_id, ordinal, kind, mode, state, tool_call_id, input_hash, created_at, updated_at)
		VALUES ('adopt-root','adopt-root','`+ownerSession+`','host-old',0,'batch','parallel','running','call','hash',1,1)`)
	require.NoError(t, err)
	if childSession != "" {
		_, err = dbConn.ExecContext(ctx, `INSERT INTO batch_nodes (node_id, root_id, owner_session_id, host_id, parent_id, ordinal, kind, task_kind, state, child_session_id, created_at, updated_at)
			VALUES ('adopt-root.1','adopt-root','`+ownerSession+`','host-old','adopt-root',1,'task','test','running','`+childSession+`',1,1)`)
		require.NoError(t, err)
	}
	if state != "" {
		_, err = dbConn.ExecContext(ctx, `INSERT INTO batch_adoptions (root_id, epoch, claim_host_id, state, created_at, updated_at)
			VALUES ('adopt-root', 1, 'host-new', '`+state+`', 1, 1)`)
		require.NoError(t, err)
	}
}

// TestDeleteTreeGuardedRefusedUnderActiveAdoption (ADOPT-D): an
// all-or-nothing tree deletion is refused, atomically inside its own write
// transaction, when any session of the tree is the owner or a delegated
// child of an actively adopted (claimed/imported) batch root; the error
// wraps ErrSessionHasActiveAdoption and names the root. Released rows and
// trees without an adoption row keep the legacy behavior (deletion proceeds).
func TestDeleteTreeGuardedRefusedUnderActiveAdoption(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name    string
		state   string
		blocked bool
	}{{"no-row", "", false}, {"claimed", "claimed", true}, {"imported", "imported", true}, {"released", "released", false}} {
		t.Run(tc.name, func(t *testing.T) {
			for _, childCase := range []struct {
				label       string
				deleteChild bool
			}{{"owner", false}, {"delegated-child", true}} {
				t.Run(childCase.label, func(t *testing.T) {
					dbConn, q := newTestDB(t)
					svc := NewService(q, dbConn)
					_, err := dbConn.ExecContext(ctx, "INSERT INTO sessions(id,title,updated_at,created_at) VALUES('owner-sess','o',1,1),('child-sess','c',1,1)")
					require.NoError(t, err)
					seedAdoptionTree(t, dbConn, "owner-sess", "child-sess", tc.state)
					target := "owner-sess"
					if childCase.deleteChild {
						target = "child-sess"
					}
					guarded, ok := svc.(interface {
						DeleteTreeGuarded(context.Context, []string, func(context.Context, *sql.Tx) error) error
					})
					require.True(t, ok)
					err = guarded.DeleteTreeGuarded(ctx, []string{target}, nil)
					if !tc.blocked {
						require.NoError(t, err)
						var count int
						require.NoError(t, dbConn.QueryRowContext(ctx, "SELECT count(*) FROM sessions WHERE id=?", target).Scan(&count))
						require.Zero(t, count, "legacy behavior: deletion proceeds")
						return
					}
					require.ErrorIs(t, err, ErrSessionHasActiveAdoption)
					require.ErrorContains(t, err, "adopt-root", "error must name the adoption root")
					var count int
					require.NoError(t, dbConn.QueryRowContext(ctx, "SELECT count(*) FROM sessions WHERE id IN ('owner-sess','child-sess')").Scan(&count))
					require.Equal(t, 2, count, "all-or-nothing: nothing was deleted")
				})
			}
		})
	}
}

// TestDeleteTreeGuardedMixedSetRefusedAtomically (ADOPT-D): a deletion set
// mixing one plain LEGACY session id with the protected adopted owner and its
// delegated child is refused wholesale -- the error wraps
// ErrSessionHasActiveAdoption and even the unprotected legacy row survives
// (all-or-nothing: a partial deletion is never committed).
func TestDeleteTreeGuardedMixedSetRefusedAtomically(t *testing.T) {
	ctx := context.Background()
	dbConn, q := newTestDB(t)
	svc := NewService(q, dbConn)
	_, err := dbConn.ExecContext(ctx,
		"INSERT INTO sessions(id,title,updated_at,created_at) VALUES('legacy-sess','l',1,1),('owner-sess','o',1,1),('child-sess','c',1,1)")
	require.NoError(t, err)
	seedAdoptionTree(t, dbConn, "owner-sess", "child-sess", "claimed")
	guarded, ok := svc.(interface {
		DeleteTreeGuarded(context.Context, []string, func(context.Context, *sql.Tx) error) error
	})
	require.True(t, ok)
	err = guarded.DeleteTreeGuarded(ctx, []string{"legacy-sess", "owner-sess", "child-sess"}, nil)
	require.ErrorIs(t, err, ErrSessionHasActiveAdoption)
	var count int
	require.NoError(t, dbConn.QueryRowContext(ctx,
		"SELECT count(*) FROM sessions WHERE id IN ('legacy-sess','owner-sess','child-sess')").Scan(&count))
	require.Equal(t, 3, count, "all-or-nothing: the legacy id must not be deleted either")
}
