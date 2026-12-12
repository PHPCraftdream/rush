package sesslocks

import (
	"database/sql"
	"testing"
	"time"

	"github.com/PHPCraftdream/rush/internal/store/db/storepath"
	"github.com/stretchr/testify/require"
)

// TestExpireSecondConnectionLateChildCannotOrphan exercises the guarded
// expiry flow against a concurrent writer on a SECOND, independent
// database connection (not a handle owned by the app under test).
//
// Deterministic barrier: the existing expireBeforeProbeTestHook seam in
// expireApp blocks expiry until the writer goroutine has fully committed
// the child on its own connection. The hook seam inside the guarded
// transaction (expireGuardTestHook) cannot host a second-connection
// write: DeleteTreeGuarded begins its transaction with _txlock=immediate,
// so any second-connection write there would only fail after the SQLite
// busy timeout. Committing just before the guarded transaction begins is
// still interleaved mid-expiry (after candidate discovery, before the
// guarded delete), and the guard's tree-changed verification re-reads
// the live tree inside the transaction, so it must observe the late
// child and reject the whole tree without any partial deletion.
//
// Acceptance: no committed orphan-child outcome -- either the child
// creation fails or expiry skips/rolls back -- so the surviving child
// must still have its parent row present.
func TestExpireSecondConnectionLateChildCannotOrphan(t *testing.T) {
	a, ctx := expireTestApp(t, "expire-concurrent-child")
	old := time.Now().Add(-60 * 24 * time.Hour).Unix()
	_, err := a.DB().ExecContext(ctx, "INSERT INTO sessions(id,title,updated_at,created_at) VALUES('conc-root','root',?,?)", old, old)
	require.NoError(t, err)

	// writerStart releases the writer only once expiry has already passed
	// candidate discovery (the hook is the barrier), so the child can only
	// appear between discovery and the guarded delete -- never before it.
	writerStart := make(chan struct{})
	writerDone := make(chan error, 1)
	expireBeforeProbeTestHook = func() error {
		close(writerStart)
		return <-writerDone
	}
	t.Cleanup(func() { expireBeforeProbeTestHook = nil })
	go func() {
		<-writerStart
		writer, werr := sql.Open("sqlite", storepath.ActivePath(a.Config().Options.DataDirectory))
		if werr != nil {
			writerDone <- werr
			return
		}
		_, werr = writer.ExecContext(ctx, "INSERT INTO sessions(id,title,parent_session_id,updated_at,created_at) VALUES('conc-child','child','conc-root',?,?)", old, old)
		if werr != nil {
			_ = writer.Close()
			writerDone <- werr
			return
		}
		writerDone <- writer.Close()
	}()

	err = expireApp(ctx, a, 30*24*time.Hour, time.Now(), "", 0, false, true)
	// The orphan-child invariant is asserted FIRST: even when the guard's
	// tree-changed verification is disabled, this must be the failing
	// assertion, because expiry would delete the root and leave the
	// second-connection child with a dangling parent_session_id.
	var parentPresent int
	require.NoError(t, a.DB().QueryRowContext(ctx, "SELECT COUNT(*) FROM sessions WHERE id=(SELECT parent_session_id FROM sessions WHERE id='conc-child')").Scan(&parentPresent))
	require.Equal(t, 1, parentPresent, "no committed orphan-child outcome: the surviving child's parent row must exist")
	require.ErrorContains(t, err, "session tree changed while expiring", "guard must reject the tree after the second-connection writer commits a late child")
	require.Equal(t, 1, expireTreeCount(t, ctx, a, "SELECT COUNT(*) FROM sessions WHERE id='conc-root'"), "guarded expiry must skip/roll back the whole tree without partial deletion")
	require.Equal(t, 1, expireTreeCount(t, ctx, a, "SELECT COUNT(*) FROM sessions WHERE id='conc-child'"), "the writer's committed child must survive")
}
