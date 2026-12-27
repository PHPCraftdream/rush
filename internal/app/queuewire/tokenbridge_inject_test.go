package queuewire

// Branch 7 CI regression for the inject fence on REAL store rows
// (docs/plans/2026-12-26-web-server-queue-plan.md sec.2.3b step 2/3): the
// PrepareStep drain (drainWebInjects) consumes an intent whose token is the
// ISSUED generation token and skips a fenced one, leaving it armed for the
// release path. Build tags mirror queueplan's sqlite fixture (the same
// driver availability). Each test names ONE specific compiling one-line
// production edit whose only effect is to break that test's assertions.

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/PHPCraftdream/rush/internal/session/run/queueplan"
	"github.com/PHPCraftdream/rush/internal/store/db"
	"github.com/PHPCraftdream/rush/internal/store/db/migrater"
	"github.com/PHPCraftdream/rush/internal/store/message"
)

// injectStoreFixture migrates one throwaway queue database, seeds one
// session, and returns the connection plus the bridge's executor over a
// REAL message service, so drainWebInjects runs the REAL fenced consume
// (the transcript row insert) against the REAL store.
func injectStoreFixture(t *testing.T, sessionID string) (*sql.DB, *queueplan.Executor, *queueplan.Store) {
	t.Helper()
	conn := openInjectConn(t, filepath.Join(t.TempDir(), "inject.db"))
	require.NoError(t, migrater.Migrate(t.Context(), conn))
	_, err := conn.ExecContext(t.Context(),
		`INSERT INTO sessions (id, title, created_at, updated_at) VALUES (?, 'queue-test', strftime('%s','now'), strftime('%s','now'))`,
		sessionID)
	require.NoError(t, err)
	store := queueplan.NewStore(queueplan.DefaultQuota())
	handles := func(ctx context.Context, _ string) (*sql.DB, func(), error) {
		return conn, func() {}, nil
	}
	exec := queueplan.NewExecutor(store, handles, message.NewService(db.New(conn)), nil)
	return conn, exec, store
}

// injectAgentAndBridge arms a real mailbox generation for sessionID and wires
// a bridge whose executor serves the fixture store.
func injectAgentAndBridge(t *testing.T, exec *queueplan.Executor, sessionID string) (*Wired, string, uint64) {
	t.Helper()
	w := bridgeWith(t, beginLiveTurn(t, sessionID))
	w.executor = exec
	token := issuedTarget(t, w, sessionID)
	presented, ok := queueplan.ParseActiveTarget(token)
	require.True(t, ok)
	return w, token, presented.Generation
}

// TestInjectDrainConsumesFencedIntentIntoTheRealStore: mutation — in
// tokenbridge.go drainWebInjects delete the fence lines
// `if !known || target.Generation != genID {` … `}` (compiles) — a drain
// called with the WRONG preparing generation still lists and consumes, so
// the mismatched-generation assertion fails.
func TestInjectDrainConsumesFencedIntentIntoTheRealStore(t *testing.T) {
	const sessionID = "sess-inject"
	conn, exec, store := injectStoreFixture(t, sessionID)
	w, token, generation := injectAgentAndBridge(t, exec, sessionID)

	// The intent is committed with the CURRENT token (the wire handler's
	// eager validation passed); the store call is the production Inject.
	res, err := store.Inject(t.Context(), conn, queueplan.Send{
		SessionID: sessionID, ClientOpID: "op-inj", Mode: "inject",
		TargetToken: token, Draft: queueplan.Draft{Content: "injected draft"},
	})
	require.NoError(t, err)

	// The preparing generation's drain consumes it: one transcript row,
	// the deterministic per-intent id.
	msgs, _ := w.drainWebInjects(t.Context(), sessionID, generation+1)
	require.Empty(t, msgs, "another generation's step consumes nothing")
	msgs, confirms := w.drainWebInjects(t.Context(), sessionID, generation)
	require.Len(t, msgs, 1)
	require.Len(t, confirms, 1)
	require.Equal(t, queueplan.WebUserMessageID(res.Item.ID), msgs[0].ID)
	var rows int
	require.NoError(t, conn.QueryRowContext(t.Context(),
		`SELECT COUNT(*) FROM messages WHERE session_id = ? AND role = 'user'`, sessionID).Scan(&rows))
	require.Equal(t, 1, rows)
	again, _ := w.drainWebInjects(t.Context(), sessionID, generation)
	require.Empty(t, again, "a consumed intent never drains twice")

	require.NoError(t, confirms[0]())
	var state string
	require.NoError(t, conn.QueryRowContext(t.Context(),
		`SELECT state FROM web_queue_items WHERE id = ?`, res.Item.ID).Scan(&state))
	require.Equal(t, "done", state, "the confirmation settles the sent intent")
}

// TestInjectDrainSkipsFencedIntentLeavesItForRelease: an intent whose
// token is NOT the issued one (the generation advanced between queue_send
// and the PrepareStep) is skipped by the drain — never spliced — and stays
// leased for the release/reconciliation path (plan 2.3b step 3). Mutation —
// in inject.go ConsumeInject change the fence compare to
// `payload.Inject.TargetToken != ""` (compiles) — every intent with any
// token consumes, so this test's still-leased assertion fails.
func TestInjectDrainSkipsFencedIntentLeavesItForRelease(t *testing.T) {
	const sessionID = "sess-inject"
	conn, exec, store := injectStoreFixture(t, sessionID)
	w, token, generation := injectAgentAndBridge(t, exec, sessionID)

	_, err := store.Inject(t.Context(), conn, queueplan.Send{
		SessionID: sessionID, ClientOpID: "op-inj", Mode: "inject",
		TargetToken: token, Draft: queueplan.Draft{Content: "stale draft"},
	})
	require.NoError(t, err)

	// Force the intent's token stale: rewrite its payload marker to a
	// token the registry never issued (a newer generation's form).
	presented, ok := queueplan.ParseActiveTarget(token)
	require.True(t, ok)
	newer := queueplan.ActiveTarget{BootID: presented.BootID, Epoch: presented.Epoch, Generation: presented.Generation + 1}
	_, err = conn.ExecContext(t.Context(),
		`UPDATE web_queue_items SET payload_json = json_set(payload_json, '$.webQueueInject.targetToken', ?)`,
		newer.String())
	require.NoError(t, err)

	spliced, _ := w.drainWebInjects(t.Context(), sessionID, generation)
	require.Empty(t, spliced, "a fenced intent is never spliced into the live turn")
	var state string
	require.NoError(t, conn.QueryRowContext(t.Context(),
		`SELECT state FROM web_queue_items WHERE payload_json LIKE '%webQueueInject%'`).Scan(&state))
	require.Equal(t, "leased", state, "the fenced intent stays armed for the release path")
	var transcriptRows int
	require.NoError(t, conn.QueryRowContext(t.Context(),
		`SELECT COUNT(*) FROM messages WHERE session_id = ?`, sessionID).Scan(&transcriptRows))
	require.Equal(t, 0, transcriptRows, "no transcript row: the fenced intent was never consumed")
}
