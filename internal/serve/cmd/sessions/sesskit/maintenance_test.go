package sesskit

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/PHPCraftdream/rush/internal/kit/fs/filelock"
	sessionlock "github.com/PHPCraftdream/rush/internal/session/proc/sessionlock"
	"github.com/PHPCraftdream/rush/internal/session/state/sessionhosts"
	"github.com/PHPCraftdream/rush/internal/store/db/dbconn"
	"github.com/PHPCraftdream/rush/internal/store/db/storepath"
	"github.com/stretchr/testify/require"
)

func TestReclaimStoreCheckpointBusyReportsRetrySentinel(t *testing.T) {
	dataDir := t.TempDir()
	path := storepath.ActivePath(dataDir)
	writer, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	_, err = writer.ExecContext(t.Context(), "PRAGMA auto_vacuum=INCREMENTAL")
	require.NoError(t, err)
	_, err = writer.ExecContext(t.Context(), "PRAGMA journal_mode=WAL")
	require.NoError(t, err)
	_, err = writer.ExecContext(t.Context(), "CREATE TABLE reclaim_probe(id INTEGER PRIMARY KEY, payload BLOB)")
	require.NoError(t, err)
	payload := make([]byte, 64*1024)
	for range 64 {
		_, err = writer.ExecContext(t.Context(), "INSERT INTO reclaim_probe(payload) VALUES (?)", payload)
		require.NoError(t, err)
	}
	_, err = writer.ExecContext(t.Context(), "DELETE FROM reclaim_probe")
	require.NoError(t, err)
	require.NoError(t, dbconn.CheckpointTruncate(context.Background(), writer))

	reader, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	defer reader.Close()
	tx, err := reader.BeginTx(context.Background(), nil)
	require.NoError(t, err)
	defer tx.Rollback()
	var count int
	require.NoError(t, tx.QueryRowContext(t.Context(), "SELECT count(*) FROM reclaim_probe").Scan(&count))

	var output strings.Builder
	err = ReclaimStore(context.Background(), writer, false, func(format string, args ...any) {
		fmt.Fprintf(&output, format, args...)
	})
	require.NoError(t, err)
	require.Contains(t, output.String(), "the file shrinks at the next WAL checkpoint (a reader holds the WAL now)")
	require.NoError(t, writer.Close())
}

func TestReclaimLiveWorkRefusal(t *testing.T) {
	dataDir := t.TempDir()
	require.NoError(t, ReclaimLiveWorkRefusal(dataDir, ""))

	require.NoError(t, os.MkdirAll(sessionhosts.HostsDir(dataDir), 0o755))
	host, err := filelock.TryAcquireFileLock(sessionhosts.HostLockPath(dataDir, "reclaim-live-host"))
	require.NoError(t, err)
	require.ErrorContains(t, ReclaimLiveWorkRefusal(dataDir, ""), "host lock")
	require.NoError(t, host.Release())

	// Only the explicitly supplied command host is exempt; another live host
	// must still refuse even while that own lock is held.
	ownHost, err := filelock.TryAcquireFileLock(sessionhosts.HostLockPath(dataDir, "reclaim-own-host"))
	require.NoError(t, err)
	foreignHost, err := filelock.TryAcquireFileLock(sessionhosts.HostLockPath(dataDir, "reclaim-foreign-host"))
	require.NoError(t, err)
	require.ErrorContains(t, ReclaimLiveWorkRefusal(dataDir, "reclaim-own-host"), "reclaim-foreign-host")
	require.NoError(t, foreignHost.Release())
	require.NoError(t, ReclaimLiveWorkRefusal(dataDir, "reclaim-own-host"))
	require.NoError(t, ownHost.Release())

	// A recently touched released lock file is not live; only kernel
	// contention from an exclusive session-lock holder refuses reclaim.
	released, err := sessionlock.TryAcquireSessionLock(dataDir, "reclaim-released-session")
	require.NoError(t, err)
	require.NoError(t, released.Release())
	require.NoError(t, ReclaimLiveWorkRefusal(dataDir, ""))

	session, err := sessionlock.TryAcquireSessionLock(dataDir, "reclaim-live-session")
	require.NoError(t, err)
	require.ErrorContains(t, ReclaimLiveWorkRefusal(dataDir, ""), "session lock")
	require.NoError(t, session.Release())
}
