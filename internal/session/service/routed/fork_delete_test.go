package routed_test

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"

	coresession "github.com/PHPCraftdream/rush/internal/session/service"
	"github.com/PHPCraftdream/rush/internal/session/service/routed"
	"github.com/PHPCraftdream/rush/internal/store/db/migrater"
	"github.com/PHPCraftdream/rush/internal/store/treestore"
	"github.com/stretchr/testify/require"
)

func seedSharedRows(t *testing.T, conn *sql.DB) {
	t.Helper()
	ctx := context.Background()
	_, err := conn.ExecContext(ctx, `INSERT INTO session_permissions (id, session_id, tool_name, action, path) VALUES ('p', 'resident', 'bash', 'execute', '/')`)
	require.NoError(t, err)
	_, err = conn.ExecContext(ctx, `INSERT INTO queue_tasks (id, session_id, prompt, status, created_at) VALUES ('q', 'resident', 'p', 'pending', 1)`)
	require.NoError(t, err)
}

func sharedRows(t *testing.T, conn *sql.DB) (n int) {
	t.Helper()
	require.NoError(t, conn.QueryRowContext(context.Background(),
		`SELECT (SELECT COUNT(*) FROM session_permissions) + (SELECT COUNT(*) FROM queue_tasks)`).Scan(&n))
	return n
}

// Fails if ForkSession stops calling PublishCreated.
func TestForkSessionOfTreeSessionPublishes(t *testing.T) {
	f := newFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	events := f.sessions.Subscribe(ctx)

	fork, err := f.sessions.ForkSession(ctx, "resident", "copy")
	require.NoError(t, err)
	require.Equal(t, fork.ID, (<-events).Payload.ID)
	messages, err := f.messages.List(ctx, fork.ID)
	require.NoError(t, err)
	require.Len(t, messages, 1)
}

// Fails if requireUnused skips the shared lookup: the shared session is
// reserved into a tree and no longer found.
func TestForkDoesNotTakeASharedID(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	_, err := f.base.CreateWithID(ctx, "taken", "kept")
	require.NoError(t, err)

	_, _, err = f.sessions.ForkSessionTx(ctx, "resident", coresession.ForkOptions{NewID: "taken"})
	require.ErrorContains(t, err, "already exists")
	got, err := f.sessions.Get(ctx, "taken")
	require.NoError(t, err)
	require.Equal(t, "kept", got.Title)
}

// Failed guarded deletions preserve shared rows and can be retried.
func TestDeleteFailureKeepsSharedRowsAndCanRetry(t *testing.T) {
	for _, name := range []string{"intent", "tree"} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			ctx := context.Background()
			seedSharedRows(t, f.shared)
			_, err := f.shared.ExecContext(ctx, `UPDATE queue_tasks SET status = 'done'`)
			require.NoError(t, err)
			pass := func(context.Context, *sql.Tx) error { return nil }
			var triggerDB *sql.DB
			var drop string
			if name == "intent" {
				triggerDB, err = migrater.OpenWriter(ctx, filepath.Join(f.dataDir, "trees", "tree_registry.db"))
				require.NoError(t, err)
				defer triggerDB.Close()
				_, err = triggerDB.ExecContext(ctx, `CREATE TRIGGER reject_intent BEFORE INSERT ON pending_deletes BEGIN SELECT RAISE(ABORT, 'intent rejected'); END`)
				drop = `DROP TRIGGER reject_intent`
			} else {
				conns, release, leaseErr := f.sessions.(*routed.Service).Trees().Lease(ctx, "resident")
				require.NoError(t, leaseErr)
				defer release()
				triggerDB = conns.Write
				_, err = triggerDB.ExecContext(ctx, `CREATE TRIGGER reject_session BEFORE DELETE ON sessions BEGIN SELECT RAISE(ABORT, 'tree rejected'); END`)
				drop = `DROP TRIGGER reject_session`
			}
			require.NoError(t, err)
			require.ErrorContains(t, f.sessions.(*routed.Service).DeleteResidentGuarded(ctx, []string{"resident"}, pass), name+" rejected")
			_, err = f.sessions.Get(ctx, "resident")
			require.NoError(t, err)
			require.Equal(t, 2, sharedRows(t, f.shared))
			_, err = triggerDB.ExecContext(ctx, drop)
			require.NoError(t, err)
			require.NoError(t, f.sessions.(*routed.Service).DeleteResidentGuarded(ctx, []string{"resident"}, pass))
			_, err = f.sessions.Get(ctx, "resident")
			require.ErrorIs(t, err, sql.ErrNoRows)
			require.Zero(t, sharedRows(t, f.shared))
		})
	}
}

// Recovery removes permissions and finished tasks but preserves new queued work.
func TestDeleteRecoveryCleansSharedRowsAfterTreeCommit(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	seedSharedRows(t, f.shared)
	_, err := f.shared.ExecContext(ctx, `UPDATE queue_tasks SET status = 'done'`)
	require.NoError(t, err)
	_, err = f.shared.ExecContext(ctx, `CREATE TRIGGER reject_permissions BEFORE DELETE ON session_permissions BEGIN SELECT RAISE(ABORT, 'permissions rejected'); END`)
	require.NoError(t, err)
	pass := func(context.Context, *sql.Tx) error { return nil }
	service := f.sessions.(*routed.Service)
	require.ErrorContains(t, service.DeleteResidentGuarded(ctx, []string{"resident"}, pass), "permissions rejected")
	_, err = f.sessions.Get(ctx, "resident")
	require.ErrorIs(t, err, sql.ErrNoRows)
	require.Equal(t, 2, sharedRows(t, f.shared))
	pending, err := service.Trees().PendingDeletes(ctx)
	require.NoError(t, err)
	require.True(t, pending["resident"] != nil)
	guarded, err := service.Trees().GuardedDeletes(ctx)
	require.NoError(t, err)
	require.True(t, guarded["resident"])
	_, err = f.shared.ExecContext(ctx, `DROP TRIGGER reject_permissions`)
	require.NoError(t, err)
	_, err = f.shared.ExecContext(ctx, `INSERT INTO queue_tasks (id, session_id, prompt, status, created_at) VALUES ('new', 'resident', 'p', 'pending', 2)`)
	require.NoError(t, err)

	wrapped := routed.Wrap(f.base, service.Trees())
	pending, err = service.Trees().PendingDeletes(ctx)
	require.NoError(t, err)
	require.Empty(t, pending)
	_, err = wrapped.Get(ctx, "resident")
	require.ErrorIs(t, err, sql.ErrNoRows)

	var permissions, finished, queued int
	require.NoError(t, f.shared.QueryRowContext(ctx, `SELECT
		(SELECT COUNT(*) FROM session_permissions WHERE session_id = 'resident'),
		(SELECT COUNT(*) FROM queue_tasks WHERE session_id = 'resident' AND status = 'done'),
		(SELECT COUNT(*) FROM queue_tasks WHERE session_id = 'resident' AND status = 'pending')`).Scan(&permissions, &finished, &queued))
	require.Zero(t, permissions)
	require.Zero(t, finished)
	require.Equal(t, 1, queued)
}

func TestDeleteOfTreeSessionRemovesSharedRows(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	seedSharedRows(t, f.shared)

	require.NoError(t, f.sessions.Delete(ctx, "resident"))
	require.Zero(t, sharedRows(t, f.shared))
	_, err := f.sessions.Get(ctx, "resident")
	require.ErrorIs(t, err, sql.ErrNoRows)
	// The child keeps the tree.
	_, err = f.sessions.Get(ctx, "child")
	require.NoError(t, err)
	require.NoError(t, f.sessions.Delete(ctx, "child"))
	trees := f.sessions.(*routed.Service).Trees()
	_, err = trees.Resolve(ctx, "child")
	require.ErrorIs(t, err, treestore.ErrUnknownSession)
}

// A process died after recording the deletion. Fails if Wrap drops
// finishDeletes.
func TestRecordedDeleteIsFinishedByTheNextProcess(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	seedSharedRows(t, f.shared)
	trees := f.sessions.(*routed.Service).Trees()
	require.NoError(t, trees.AddDelete(ctx, "resident", []string{"resident"}))

	next := routed.Wrap(f.base, trees)

	require.Zero(t, sharedRows(t, f.shared))
	_, err := next.Get(ctx, "resident")
	require.ErrorIs(t, err, sql.ErrNoRows)
	pending, err := trees.PendingDeletes(ctx)
	require.NoError(t, err)
	require.Empty(t, pending)
}

// A refusing guard and a queued task both leave everything in place.
func TestGuardedDeleteOfResidentSession(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	seedSharedRows(t, f.shared)
	service := f.sessions.(*routed.Service)
	trees := service.Trees()
	intents := -1

	// Fails if the guard is not run in the tree transaction, or the intent is
	// recorded before it passes.
	refused := errors.New("refused")
	err := service.DeleteResidentGuarded(ctx, []string{"resident"}, func(ctx context.Context, _ *sql.Tx) error {
		pending, err := trees.PendingDeletes(ctx)
		intents = len(pending)
		return errors.Join(refused, err)
	})
	require.ErrorIs(t, err, refused)
	require.Zero(t, intents)

	// Fails if deleteSharedRows drops keepQueued.
	pass := func(context.Context, *sql.Tx) error { return nil }
	require.ErrorContains(t, service.DeleteResidentGuarded(ctx, []string{"resident"}, pass), "queued task")
	require.Equal(t, 2, sharedRows(t, f.shared))
	_, err = f.sessions.Get(ctx, "resident")
	require.NoError(t, err)
	pending, err := trees.PendingDeletes(ctx)
	require.NoError(t, err)
	require.Empty(t, pending)

	_, err = f.shared.ExecContext(ctx, `UPDATE queue_tasks SET status = 'done'`)
	require.NoError(t, err)
	require.NoError(t, service.DeleteResidentGuarded(ctx, []string{"resident"}, pass))
	_, err = f.sessions.Get(ctx, "resident")
	require.ErrorIs(t, err, sql.ErrNoRows)
	require.Zero(t, sharedRows(t, f.shared))
}

// Fails if finishDelete records a guarded deletion with AddDelete.
func TestGuardedDeleteRecordsAGuardedIntent(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	registry, err := migrater.OpenWriter(ctx, filepath.Join(f.dataDir, "trees", "tree_registry.db"))
	require.NoError(t, err)
	defer func() { require.NoError(t, registry.Close()) }()
	for _, query := range []string{
		`CREATE TABLE seen (session_id TEXT, guarded INTEGER)`,
		`CREATE TRIGGER see AFTER INSERT ON pending_deletes BEGIN INSERT INTO seen VALUES (NEW.session_id, NEW.guarded); END`,
	} {
		_, err := registry.ExecContext(ctx, query)
		require.NoError(t, err)
	}
	pass := func(context.Context, *sql.Tx) error { return nil }

	require.NoError(t, f.sessions.(*routed.Service).DeleteResidentGuarded(ctx, []string{"child"}, pass))
	require.NoError(t, f.sessions.Delete(ctx, "resident"))

	var child, resident int
	require.NoError(t, registry.QueryRowContext(ctx, `SELECT
		(SELECT guarded FROM seen WHERE session_id = 'child'),
		(SELECT guarded FROM seen WHERE session_id = 'resident')`).Scan(&child, &resident))
	require.Equal(t, 1, child)
	require.Zero(t, resident)
}

// A process died between the guard and the tree commit: the session stays.
// Fails if replayDelete stops calling cancelGuarded. The second half fails if
// addDelete lets a guarded intent overwrite an unguarded one.
func TestGuardedIntentIsCancelledByTheNextProcess(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	trees := f.sessions.(*routed.Service).Trees()
	require.NoError(t, trees.AddGuardedDelete(ctx, "resident", []string{"resident"}))

	next := routed.Wrap(f.base, trees)

	_, err := next.Get(ctx, "resident")
	require.NoError(t, err)
	pending, err := trees.PendingDeletes(ctx)
	require.NoError(t, err)
	require.Empty(t, pending)

	require.NoError(t, trees.AddDelete(ctx, "resident", []string{"resident"}))
	require.NoError(t, trees.AddGuardedDelete(ctx, "resident", []string{"resident"}))
	next = routed.Wrap(f.base, trees)
	_, err = next.Get(ctx, "resident")
	require.ErrorIs(t, err, sql.ErrNoRows)
}

// The tree commit is done, the registry is not: the replay completes it. Fails
// if cancelGuarded cancels without looking for the session.
func TestCommittedGuardedDeleteIsCompleted(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	trees := f.sessions.(*routed.Service).Trees()
	conns, release, err := trees.Lease(ctx, "resident")
	require.NoError(t, err)
	_, err = conns.Write.ExecContext(ctx, `DELETE FROM sessions WHERE id = 'child'`)
	release()
	require.NoError(t, err)
	require.NoError(t, trees.AddGuardedDelete(ctx, "resident", []string{"child"}))

	routed.Wrap(f.base, trees)

	_, err = trees.Resolve(ctx, "child")
	require.ErrorIs(t, err, treestore.ErrUnknownSession)
	pending, err := trees.PendingDeletes(ctx)
	require.NoError(t, err)
	require.Empty(t, pending)
}
