package session_test

// End-to-end proof (external test package: production API only, no db-package
// test helpers) that a legacy orphan_call_outbox row stuck in the retired
// pre-P0-4 'processing' claim state survives the legacy import with its
// payload verbatim, is normalized back to 'pending' by the import
// (legacy_import.go:638-641), and is then genuinely drained by the REAL
// session service (DrainOrphanOutboxEntry) into session_run_queue.
//
// Chain under test: legacy 'processing' row -> ImportLegacyStore (processing
// -> pending, call_data preserved) -> session.NewService over the imported
// store_v1 DB -> DrainOrphanOutboxEntry moves the row into session_run_queue
// with call_data unchanged and deletes the outbox row -> idempotent second
// drain reports false.

import (
	"context"
	"database/sql"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/PHPCraftdream/rush/internal/session/run/queueplan"
	session "github.com/PHPCraftdream/rush/internal/session/service"
	"github.com/PHPCraftdream/rush/internal/store/db"
	"github.com/PHPCraftdream/rush/internal/store/db/dbtest"
	"github.com/PHPCraftdream/rush/internal/store/db/migrater"
	"github.com/PHPCraftdream/rush/internal/store/db/storepath"
	"github.com/PHPCraftdream/rush/internal/store/message"
	"github.com/pressly/goose/v3"
	"github.com/stretchr/testify/require"
	_ "modernc.org/sqlite"
)

func openSQLite(t *testing.T, path string) *sql.DB {
	t.Helper()
	conn, err := dbtest.Open(path)
	require.NoError(t, err)
	conn.SetMaxOpenConns(1) // SQLite: one writer
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

func TestLegacyImportNormalizedProcessingOutboxIsDrainedEndToEnd(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()

	// 1. Build a legacy store at the legacy path using the frozen importer-owned chain.
	legacyConn := openSQLite(t, storepath.DataDirPath(dataDir, storepath.LegacyFilename))
	legacyMigrations, err := fs.Sub(os.DirFS(filepath.Join("..", "..", "store", "db", "migrater")), "legacymigrations")
	require.NoError(t, err)
	legacyProvider, err := goose.NewProvider(goose.DialectSQLite3, legacyConn, legacyMigrations, goose.WithLogger(goose.NopLogger()))
	require.NoError(t, err)
	_, err = legacyProvider.Up(ctx)
	require.NoError(t, err)
	_, err = legacyConn.ExecContext(ctx,
		`INSERT INTO sessions (id,title,updated_at,created_at,cancel_requested) VALUES ('s','s',1700000000,1700000000,0)`)
	require.NoError(t, err)
	// The stranded pre-P0-4 claim: 'processing' is NOT scannable by the
	// drain (it only lists 'pending'), so without the import normalization
	// this call would be stranded forever.
	_, err = legacyConn.ExecContext(ctx,
		`INSERT INTO orphan_call_outbox (id,session_id,call_data,status,created_at,updated_at) VALUES ('o-claim','s','{"x":1}','processing',1,2)`)
	require.NoError(t, err)
	require.NoError(t, legacyConn.Close())

	// 2. Import into store_v1. The destination schema is caller-supplied
	// (LegacyImportOptions.Schema, legacy_import.go:32-34); the package-db
	// fixture source is os.DirFS("testdata/store_v1")
	// (store_v1_queries_isolation_test.go:137-139) -- the same read-only
	// directory, addressed relative to THIS package's test CWD.
	result, err := migrater.ImportLegacyStore(ctx, dataDir, migrater.LegacyImportOptions{
		Schema: os.DirFS(filepath.Join("..", "..", "store", "db", "migrater", "testdata", "store_v1")),
	})
	require.NoError(t, err)
	require.Equal(t, migrater.LegacyImportImported, result.Status)

	// 3. The import normalized 'processing' back to 'pending', payload
	// verbatim (the exact rows the package-db test pins at
	// legacy_import_test.go:415-420).
	importedConn := openSQLite(t, storepath.StoreV1Path(dataDir))
	var status, outboxCallData string
	require.NoError(t, importedConn.QueryRowContext(ctx,
		`SELECT status, call_data FROM orphan_call_outbox WHERE id='o-claim'`).Scan(&status, &outboxCallData))
	require.Equal(t, "pending", status, "the import must reset the retired 'processing' claim so the drain can scan it")
	require.Equal(t, `{"x":1}`, outboxCallData, "the payload must survive the import verbatim")

	// 4. The REAL session service over the imported store drains the row:
	// orphan_call_outbox -> session_run_queue, call_data unchanged, outbox
	// row gone.
	svc := session.NewService(db.New(importedConn), importedConn)
	drained, err := svc.DrainOrphanOutboxEntry(ctx, "o-claim")
	require.NoError(t, err)
	require.True(t, drained, "the normalized pending entry must drain")

	var queueCallData string
	require.NoError(t, importedConn.QueryRowContext(ctx,
		`SELECT call_data FROM session_run_queue WHERE id='o-claim'`).Scan(&queueCallData))
	require.Equal(t, `{"x":1}`, queueCallData, "the drained entry must land in the run queue with its payload unchanged")

	var outboxLeft int
	require.NoError(t, importedConn.QueryRowContext(ctx,
		`SELECT count(*) FROM orphan_call_outbox WHERE id='o-claim'`).Scan(&outboxLeft))
	require.Zero(t, outboxLeft, "the drained outbox row must be gone")

	// 5. Idempotence: draining an already-drained id is a no-op.
	drainedAgain, err := svc.DrainOrphanOutboxEntry(ctx, "o-claim")
	require.NoError(t, err)
	require.False(t, drainedAgain, "a second drain of the same id must report nothing to do")
}

// MUTATION: removing r.status = 'leased' marks promoted-but-unclaimed work executing.
func TestPurgeCancelsPromotedPendingWebQueue(t *testing.T) {
	ctx := t.Context()
	conn := openSQLite(t, filepath.Join(t.TempDir(), "promoted-pending.db"))
	require.NoError(t, migrater.Migrate(ctx, conn))
	svc := session.NewService(db.New(conn), conn)
	sess, err := svc.Create(ctx, "promoted but not claimed")
	require.NoError(t, err)
	store := queueplan.NewStore(queueplan.DefaultQuota())
	item, err := store.Admit(ctx, conn, queueplan.Admit{SessionID: sess.ID, ClientOpID: "promoted-op", Content: "not started"})
	require.NoError(t, err)
	dispatch := queueplan.NewDispatcher(store, func(context.Context, string) (*sql.DB, func(), error) {
		return conn, func() {}, nil
	}, nil, nil)
	promotion, promoted, err := dispatch.Promote(ctx, sess.ID)
	require.NoError(t, err)
	require.True(t, promoted)
	require.Equal(t, []string{item.Item.ID}, promotion.ItemIDs)
	var pumpStatus string
	require.NoError(t, conn.QueryRowContext(ctx, `SELECT status FROM session_run_queue WHERE id = ?`, promotion.ExecutionID).Scan(&pumpStatus))
	require.Equal(t, "pending", pumpStatus)
	purged, err := svc.PurgeQueuedWorkForSession(ctx, sess.ID)
	require.NoError(t, err)
	require.Equal(t, int64(1), purged.RunQueue)
	var state, lastError string
	require.NoError(t, conn.QueryRowContext(ctx,
		`SELECT state, last_error FROM web_queue_items WHERE id = ?`, item.Item.ID).Scan(&state, &lastError))
	require.Equal(t, queueplan.StateCanceled, state)
	require.Equal(t, "session_stopped", lastError)
	var outcome string
	require.NoError(t, conn.QueryRowContext(ctx,
		`SELECT outcome FROM web_queue_ops WHERE session_id = ? AND client_op_id = 'promoted-op'`, sess.ID).Scan(&outcome))
	require.Equal(t, string(queueplan.OutcomeCanceled), outcome)
}

// Removing MarkWebQueueStoppedExecutions lets reconciliation requeue the lease.
func TestPurgePreservesAmbiguousOrdinaryLeaseForReconciliation(t *testing.T) {
	ctx := t.Context()
	conn := openSQLite(t, filepath.Join(t.TempDir(), "ambiguous-lease.db"))
	require.NoError(t, migrater.Migrate(ctx, conn))
	svc := session.NewService(db.New(conn), conn)
	sess, err := svc.Create(ctx, "ambiguous ordinary lease")
	require.NoError(t, err)

	store := queueplan.NewStore(queueplan.DefaultQuota())
	handles := func(context.Context, string) (*sql.DB, func(), error) {
		return conn, func() {}, nil
	}
	ordinary, err := store.Admit(ctx, conn, queueplan.Admit{
		SessionID: sess.ID, ClientOpID: "ordinary", Content: "possibly already running",
	})
	require.NoError(t, err)
	dispatch := queueplan.NewDispatcher(store, handles, nil, nil)
	promotion, promoted, err := dispatch.Promote(ctx, sess.ID)
	require.NoError(t, err)
	require.True(t, promoted)
	require.Equal(t, []string{ordinary.Item.ID}, promotion.ItemIDs)

	// The real service lease makes the durable pump row ambiguous: the provider may have started.
	leased, err := svc.LeaseRunQueueEntry(ctx, sess.ID, "pump-owner", time.Minute)
	require.NoError(t, err)
	require.NotNil(t, leased)
	require.Equal(t, promotion.ExecutionID, leased.ID)

	ref, err := store.Admit(ctx, conn, queueplan.Admit{
		SessionID: sess.ID, ClientOpID: "interrupt-ref", Content: "interrupt reference",
	})
	require.NoError(t, err)
	interrupted, err := store.Interrupt(ctx, conn, queueplan.Send{
		SessionID: sess.ID, ClientOpID: "interrupt-op", Mode: "interrupt", TargetToken: "issued-token",
		Refs:  []queueplan.ItemRef{{ItemID: ref.Item.ID, ExpectRevision: ref.Item.Revision}},
		Draft: queueplan.Draft{Content: "priority interrupt"},
	})
	require.NoError(t, err)
	confirmed, err := store.ConfirmInterrupt(ctx, conn, sess.ID, "interrupt-op")
	require.NoError(t, err)
	require.Equal(t, queueplan.OutcomeDispatched, confirmed.Receipt.Outcome)
	require.True(t, confirmed.Item.Payload.Priority)
	require.Equal(t, interrupted.Item.ID, confirmed.Item.ID)

	injectRef, err := store.Admit(ctx, conn, queueplan.Admit{
		SessionID: sess.ID, ClientOpID: "inject-ref", Content: "inject reference",
	})
	require.NoError(t, err)
	injected, err := store.Inject(ctx, conn, queueplan.Send{
		SessionID: sess.ID, ClientOpID: "inject-op", Mode: "inject", TargetToken: "issued-token",
		Refs:  []queueplan.ItemRef{{ItemID: injectRef.Item.ID, ExpectRevision: injectRef.Item.Revision}},
		Draft: queueplan.Draft{Content: "inject draft"},
	})
	require.NoError(t, err)

	liveInterruptRef, err := store.Admit(ctx, conn, queueplan.Admit{
		SessionID: sess.ID, ClientOpID: "live-interrupt-ref", Content: "live interrupt reference",
	})
	require.NoError(t, err)
	liveInterrupt, err := store.Interrupt(ctx, conn, queueplan.Send{
		SessionID: sess.ID, ClientOpID: "live-interrupt-op", Mode: "interrupt", TargetToken: "live-token",
		Refs:  []queueplan.ItemRef{{ItemID: liveInterruptRef.Item.ID, ExpectRevision: liveInterruptRef.Item.Revision}},
		Draft: queueplan.Draft{Content: "unconfirmed interrupt"},
	})
	require.NoError(t, err)
	require.Equal(t, queueplan.StateLeased, liveInterrupt.Item.State)
	require.False(t, liveInterrupt.Item.Payload.Priority)

	purged, err := svc.PurgeQueuedWorkForSession(ctx, sess.ID)
	require.NoError(t, err)
	require.Equal(t, int64(1), purged.RunQueue)
	require.Equal(t, int64(5), purged.WebQueueItems)
	var state, outcome string
	require.NoError(t, conn.QueryRowContext(ctx,
		`SELECT state FROM web_queue_items WHERE id = ?`, ordinary.Item.ID).Scan(&state))
	require.Equal(t, queueplan.StateExecuting, state, "purge must preserve the ambiguous ordinary lease as possibly started")

	exec := queueplan.NewExecutor(store, handles, message.NewService(db.New(conn)), nil)
	injectReconciled, err := exec.ReconcileInjects(ctx, sess.ID, func(token string) bool {
		return token == "live-token"
	})
	require.NoError(t, err)
	require.Zero(t, injectReconciled, "canceled intents cannot be released by reconciliation")
	var injectState, injectError, injectRefState, injectRefError string
	require.NoError(t, conn.QueryRowContext(ctx,
		`SELECT state, last_error FROM web_queue_items WHERE id = ?`, injected.Item.ID).Scan(&injectState, &injectError))
	require.NoError(t, conn.QueryRowContext(ctx,
		`SELECT state, last_error FROM web_queue_items WHERE id = ?`, injectRef.Item.ID).Scan(&injectRefState, &injectRefError))
	require.Equal(t, queueplan.StateCanceled, injectState)
	require.Equal(t, "session_stopped", injectError)
	require.Equal(t, queueplan.StateCanceled, injectRefState)
	require.Equal(t, "session_stopped", injectRefError)

	// A sender that settles its interrupt after the stop brings nothing back.
	late, err := store.ConfirmInterrupt(ctx, conn, sess.ID, "live-interrupt-op")
	require.NoError(t, err)
	require.EqualValues(t, "canceled", late.Receipt.Outcome)
	for _, id := range []string{liveInterrupt.Item.ID, liveInterruptRef.Item.ID} {
		var liveState, liveError string
		require.NoError(t, conn.QueryRowContext(ctx,
			`SELECT state, last_error FROM web_queue_items WHERE id = ?`, id).Scan(&liveState, &liveError))
		require.Equal(t, queueplan.StateCanceled, liveState)
		require.Equal(t, "session_stopped", liveError)
	}

	first, err := exec.Reconcile(ctx, sess.ID)
	require.NoError(t, err)
	require.Equal(t, int64(1), first.Uncertain)
	second, err := exec.Reconcile(ctx, sess.ID)
	require.NoError(t, err)
	require.Zero(t, second.Uncertain, "a second reconciliation must not settle the same execution again")
	require.NoError(t, conn.QueryRowContext(ctx,
		`SELECT state, execution_outcome FROM web_queue_items WHERE id = ?`, ordinary.Item.ID).Scan(&state, &outcome))
	require.Equal(t, queueplan.StateUncertain, state)
	require.Equal(t, queueplan.StateUncertain, outcome)

	var refState, priorityState string
	require.NoError(t, conn.QueryRowContext(ctx,
		`SELECT state FROM web_queue_items WHERE id = ?`, ref.Item.ID).Scan(&refState))
	require.NoError(t, conn.QueryRowContext(ctx,
		`SELECT state FROM web_queue_items WHERE id = ?`, interrupted.Item.ID).Scan(&priorityState))
	require.Equal(t, queueplan.StateCanceled, refState)
	require.Equal(t, queueplan.StateCanceled, priorityState)
}
