package sessclean

// Real-DB coverage for `rush sessions compact` (task #1161): a bloated
// database compacts to its live size with consistent JSON accounting; live
// host locks and live session locks refuse the run (and only those two
// gates --force bypasses); a held migrate.lock refuses even with --force;
// --dry-run leaves the file byte-for-byte untouched; a short-disk refusal
// All thresholds are package-var seams substituted per test so fixtures stay
// in the multi-MB range.

import (
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/PHPCraftdream/rush/internal/app"
	"github.com/PHPCraftdream/rush/internal/kit/fs/filelock"
	"github.com/PHPCraftdream/rush/internal/serve/cmd/cli/cmdkit"
	"github.com/PHPCraftdream/rush/internal/serve/cmd/cli/cmdtest"
	sessionlock "github.com/PHPCraftdream/rush/internal/session/proc/sessionlock"
	sessionhosts "github.com/PHPCraftdream/rush/internal/session/state/sessionhosts"
	"github.com/PHPCraftdream/rush/internal/store/db"
	"github.com/PHPCraftdream/rush/internal/store/db/dbconn"
	"github.com/PHPCraftdream/rush/internal/store/db/storepath"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
)

var (
	compactTestCmd = NewSessionsCompactCmd()
	gcTestCmd      = NewSessionsGcCmd(cmdkit.SetupApp)
)

func setupAppLite(cmd *cobra.Command) (*app.App, error) {
	return cmdkit.SetupAppLite(cmd)
}

func isolateConfigEnvForTests(t *testing.T) string {
	return cmdtest.IsolateConfigEnvForTests(t)
}

func ensureRootFlagStandIns(cmd *cobra.Command, dataDir string) {
	if cmd.Flags().Lookup("debug") == nil {
		cmd.Flags().Bool("debug", false, "")
	}
	if cmd.Flags().Lookup("data-dir") == nil {
		cmd.Flags().String("data-dir", "", "")
	}
	_ = cmd.Flags().Set("data-dir", dataDir)
}

func waitForSQLiteHandleRelease(t *testing.T, dataDir string) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	var lastErr error
	for time.Now().Before(deadline) {
		if err := os.RemoveAll(dataDir); err == nil {
			return
		} else {
			lastErr = err
		}
		time.Sleep(25 * time.Millisecond)
	}
	if lastErr != nil {
		t.Logf("waitForSQLiteHandleRelease: %s still not removable after budget (%v); proceeding anyway", dataDir, lastErr)
	}
}

func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }

// isolatedCompactEnv stands up the `sessions compact` command against an
// isolated data directory and returns (dataDir, run). The seed app is
// built with setupAppLite and kept ALIVE across run() on purpose: its
// pooled DB entry means the command's own setupApp reuses the pool and
// never runs migrations, so a test can hold migrate.lock (test d) without
// deadlocking connect()'s blocking AcquireFileLock. The seed's host lock
// is explicitly closed; its DB pool remains alive as the migration guard.
func isolatedCompactEnv(t *testing.T) (string, *app.App, func(t *testing.T, args ...string) (string, string, error)) {
	t.Helper()
	tmp := isolateConfigEnvForTests(t)
	dataDir := filepath.Join(tmp, "compact-data")

	ctx, cancel := context.WithCancel(context.Background())
	ensureRootFlagStandIns(compactTestCmd, dataDir)
	compactTestCmd.SetContext(ctx)

	built, err := setupAppLite(compactTestCmd)
	require.NoError(t, err)
	if built.BatchHostStore() != nil {
		require.NoError(t, built.BatchHostStore().Close(context.Background()))
	}

	var once sync.Once
	t.Cleanup(func() {
		once.Do(func() {
			built.Shutdown()
			_ = db.Release(dataDir)
			cancel()
			waitForSQLiteHandleRelease(t, dataDir)
		})
	})

	run := func(t *testing.T, args ...string) (string, string, error) {
		t.Helper()
		require.NoError(t, compactTestCmd.Flags().Set("dry-run", "false"))
		require.NoError(t, compactTestCmd.Flags().Set("force", "false"))
		require.NoError(t, compactTestCmd.Flags().Set("json", "false"))
		require.NoError(t, compactTestCmd.ParseFlags(args))

		var outBuf, errBuf strings.Builder
		outR, outW, err := os.Pipe()
		require.NoError(t, err)
		errR, errW, err := os.Pipe()
		require.NoError(t, err)
		oldOut, oldErr := os.Stdout, os.Stderr
		os.Stdout, os.Stderr = outW, errW
		var wg sync.WaitGroup
		wg.Add(2)
		go func() { defer wg.Done(); _, _ = io.Copy(&outBuf, outR) }()
		go func() { defer wg.Done(); _, _ = io.Copy(&errBuf, errR) }()

		runErr := compactTestCmd.RunE(compactTestCmd, nil)

		os.Stdout, os.Stderr = oldOut, oldErr
		_ = outW.Close()
		_ = errW.Close()
		wg.Wait()
		_ = outR.Close()
		_ = errR.Close()
		return outBuf.String(), errBuf.String(), runErr
	}
	return dataDir, built, run
}

// bloatCompactDBConn hands ~wantBytes to the freelist of the given
// connection: a throwaway table filled and dropped, then a WAL checkpoint
// so the freelist is visible in the main file's page accounting.
func bloatCompactDBConn(t *testing.T, conn *sql.DB, wantBytes int) {
	t.Helper()
	ctx := context.Background()
	_, err := conn.ExecContext(ctx, "CREATE TABLE compact_cmd_bloat (id INTEGER PRIMARY KEY, payload BLOB)")
	require.NoError(t, err)
	payload := make([]byte, 64*1024)
	var inserted int
	for inserted < wantBytes {
		_, err = conn.ExecContext(ctx, "INSERT INTO compact_cmd_bloat (payload) VALUES (?)", payload)
		require.NoError(t, err)
		inserted += len(payload)
	}
	_, err = conn.ExecContext(ctx, "DROP TABLE compact_cmd_bloat")
	require.NoError(t, err)
	require.NoError(t, dbconn.CheckpointTruncate(ctx, conn))
}

// dbFileSizeAndMtime snapshots the main database file for the
// untouched-file assertions.
func dbFileSizeAndMtime(t *testing.T, dataDir string) (int64, int64) {
	t.Helper()
	st, err := os.Stat(storepath.ActivePath(dataDir))
	require.NoError(t, err)
	return st.Size(), st.ModTime().UnixNano()
}

func TestSessionsCompactCmdRun_CompactsBloatedDB(t *testing.T) {
	dataDir, seed, run := isolatedCompactEnv(t)

	bloatCompactDBConn(t, seed.DB(), 4<<20)

	out, _, err := run(t)
	require.NoError(t, err)
	require.Contains(t, out, "database: "+storepath.ActivePath(dataDir))
	require.Contains(t, out, "before: ")
	require.Contains(t, out, "after: ")
	require.Contains(t, out, "reclaimed ")

	// A second run against the now-compacted database has nothing to do.
	out, _, err = run(t)
	require.NoError(t, err)
	require.Contains(t, out, "nothing to reclaim")
}

func TestSessionsCompactCmdRun_JSONFieldsConsistent(t *testing.T) {
	_, seed, run := isolatedCompactEnv(t)

	bloatCompactDBConn(t, seed.DB(), 3<<20)

	out, _, err := run(t, "--json")
	require.NoError(t, err)

	var result compactResult
	require.NoError(t, json.Unmarshal([]byte(strings.TrimSpace(out)), &result))
	require.False(t, result.DryRun)
	require.Greater(t, result.BeforeFree, int64(1<<20), "fixture must leave freelist pages")
	require.Greater(t, result.ReclaimedBytes, int64(0))
	require.Equal(t, result.BeforeBytes-result.AfterBytes, result.ReclaimedBytes,
		"before - after must equal reclaimed")
	require.Less(t, result.AfterFree, result.BeforeFree, "compaction must release freelist bytes")
	require.Less(t, result.AfterBytes, result.BeforeBytes)
}

func TestSessionsCompactCmdRun_ConvertsLowFreelistLegacyStore(t *testing.T) {
	_, seed, run := isolatedCompactEnv(t)
	_, err := seed.DB().ExecContext(t.Context(), "PRAGMA auto_vacuum=NONE")
	require.NoError(t, err)
	_, err = seed.DB().ExecContext(t.Context(), "VACUUM")
	require.NoError(t, err)
	before, err := dbconn.Stats(context.Background(), seed.DB())
	require.NoError(t, err)
	require.Equal(t, "NONE", before.AutoVacuum)
	require.Less(t, before.FreeBytes, compactMinReclaimBytes)
	_, _, err = run(t)
	require.NoError(t, err)
	after, err := dbconn.Stats(context.Background(), seed.DB())
	require.NoError(t, err)
	require.Equal(t, "INCREMENTAL", after.AutoVacuum)
}

func TestSessionsCompactCmdRun_ForceCannotConvertLegacyWithLiveSessionLock(t *testing.T) {
	// REVERT CHECK (requirement 2): allowing --force to bypass live-work
	// protection permits unsafe legacy conversion and violates the mode assertion.
	dataDir, seed, run := isolatedCompactEnv(t)
	_, err := seed.DB().ExecContext(t.Context(), "PRAGMA auto_vacuum=NONE")
	require.NoError(t, err)
	_, err = seed.DB().ExecContext(t.Context(), "VACUUM")
	require.NoError(t, err)
	holder, err := sessionlock.TryAcquireSessionLock(dataDir, "legacy-convert-live-session")
	require.NoError(t, err)
	defer holder.Release()
	_, _, err = run(t, "--force")
	require.Error(t, err)
	require.Contains(t, err.Error(), "cannot bypass live-work checks")
	stats, err := dbconn.Stats(context.Background(), seed.DB())
	require.NoError(t, err)
	require.Equal(t, "NONE", stats.AutoVacuum)
}

func TestSessionsCompactCmdRun_LegacyLiveHostCannotForceConversion(t *testing.T) {
	dataDir, seed, run := isolatedCompactEnv(t)
	_, err := seed.DB().ExecContext(t.Context(), "PRAGMA auto_vacuum=NONE")
	require.NoError(t, err)
	_, err = seed.DB().ExecContext(t.Context(), "VACUUM")
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(sessionhosts.HostsDir(dataDir), 0o755))
	holder, err := filelock.TryAcquireFileLock(sessionhosts.HostLockPath(dataDir, "legacy-convert-live-host"))
	require.NoError(t, err)
	defer holder.Release()
	_, _, err = run(t, "--force")
	require.Error(t, err)
	require.Contains(t, err.Error(), "cannot bypass live-work checks")
	stats, err := dbconn.Stats(context.Background(), seed.DB())
	require.NoError(t, err)
	require.Equal(t, "NONE", stats.AutoVacuum)
}

func TestSessionsCompactCmdRun_LiveHostLockRefuses(t *testing.T) {
	dataDir, seed, run := isolatedCompactEnv(t)
	bloatCompactDBConn(t, seed.DB(), 2<<20)
	require.NoError(t, os.MkdirAll(sessionhosts.HostsDir(dataDir), 0o755))
	holder, err := filelock.TryAcquireFileLock(sessionhosts.HostLockPath(dataDir, "compact-live-host"))
	require.NoError(t, err)
	defer holder.Release()
	_, _, err = run(t)
	require.Error(t, err)
	require.Contains(t, err.Error(), "refusing to compact")
	require.Contains(t, err.Error(), "live rush host")
	_, _, err = run(t, "--force")
	require.NoError(t, err, "--force retains existing incremental-store host gate semantics")
}

func TestSessionsCompactCmdRun_LiveSessionLockRefusesWithID(t *testing.T) {
	dataDir, seed, run := isolatedCompactEnv(t)
	bloatCompactDBConn(t, seed.DB(), 2<<20)
	holder, err := sessionlock.TryAcquireSessionLock(dataDir, "compact-live-session")
	require.NoError(t, err)
	defer holder.Release()
	_, _, err = run(t)
	require.Error(t, err)
	require.Contains(t, err.Error(), "compact-live-session")
	require.Contains(t, err.Error(), "--force")
	_, _, err = run(t, "--force")
	require.NoError(t, err, "--force retains existing incremental session-lock gate semantics")
}

func TestSessionsCompactCmdRun_MigrateLockRefusedEvenWithForce(t *testing.T) {
	// REVERT CHECK: a mutation that lets --force bypass the migrate.lock gate turns this red.
	dataDir, seed, run := isolatedCompactEnv(t)

	bloatCompactDBConn(t, seed.DB(), 2<<20)

	holder, err := filelock.TryAcquireFileLock(filepath.Join(dataDir, "migrate.lock"))
	require.NoError(t, err)
	defer holder.Release()

	_, _, err = run(t, "--force")
	require.Error(t, err)
	require.Contains(t, err.Error(), "migrate.lock")
}

func TestSessionsCompactCmdRun_DryRunLeavesFileUntouched(t *testing.T) {
	// REVERT CHECK: a mutation that runs VACUUM in --dry-run mode turns
	// this test red on the size assertion.
	dataDir, seed, run := isolatedCompactEnv(t)

	bloatCompactDBConn(t, seed.DB(), 2<<20)

	sizeBefore, mtimeBefore := dbFileSizeAndMtime(t, dataDir)
	out, _, err := run(t, "--dry-run")
	require.NoError(t, err)

	require.Contains(t, out, "before: ")
	require.Contains(t, out, "after (estimated): ")
	require.Contains(t, out, "disk space needed: ")
	require.Contains(t, out, "gates: hosts clear; session locks clear; wal checkpoint clear")

	sizeAfter, mtimeAfter := dbFileSizeAndMtime(t, dataDir)
	require.Equal(t, sizeBefore, sizeAfter, "dry run must not change the file size")
	require.Equal(t, mtimeBefore, mtimeAfter, "dry run must not change the file mtime")
}

func TestSessionsCompactCmdRun_LowDiskSpaceRefusesWithNumbers(t *testing.T) {
	_, seed, run := isolatedCompactEnv(t)

	bloatCompactDBConn(t, seed.DB(), 1<<20)

	origProbe := compactDiskFreeBytes
	compactDiskFreeBytes = func(string) (uint64, uint64, error) { return 1, 2, nil }
	t.Cleanup(func() { compactDiskFreeBytes = origProbe })

	origReserve := compactReserveBytes
	compactReserveBytes = func(liveBytes, walBytes int64) int64 { return 1 << 50 }
	t.Cleanup(func() { compactReserveBytes = origReserve })

	_, _, err := run(t)
	require.Error(t, err)
	require.Contains(t, err.Error(), "not enough free disk space")
	require.Contains(t, err.Error(), "free 1 B")
}

func TestSessionsCompactHelp_DocumentsTheContract(t *testing.T) {
	t.Parallel()

	long := oneLine(compactTestCmd.Long)
	require.Contains(t, long, "VACUUM", "the mechanism must be named")
	require.Contains(t, long, "Rebuild the session store")
	require.Contains(t, long, "force skips ONLY these two checks")
	require.Contains(t, long, "SQLITE_BUSY", "the --force consequence must be in the help")
	require.Contains(t, long, "free disk space", "the space reservation must be in the help")
	require.Contains(t, long, "blind spot", "the idle-web-server blind spot must be in the help")
	require.Contains(t, long, "cannot bypass the live-work checks needed for legacy conversion")
	require.Contains(t, long, "With a session ID, compact its conversation history instead.")
	require.Contains(t, long, "The default role is worker")
	require.Contains(t, long, "Each requested role resolves from the session's matching role override first")
	require.Contains(t, long, "Only direct providers are supported")
	require.Contains(t, long, "no fallback")
	require.Contains(t, long, "Live or unreadable ownership state is refused")
	require.Contains(t, long, "busy admission does not queue a later compaction")
	require.Contains(t, long, "--dry-run, --force and --json are database-only options")
	require.Contains(t, long, "Summary input capacity is not guaranteed")

	require.Equal(t, "compact [session]", compactTestCmd.Use)
	require.Equal(t, "worker", compactTestCmd.Flags().Lookup("role").DefValue)
	for _, name := range []string{"dry-run", "force", "json"} {
		require.NotNilf(t, compactTestCmd.Flags().Lookup(name), "flag --%s is missing", name)
	}
	example := oneLine(compactTestCmd.Example)
	require.Contains(t, example, "--dry-run")
	require.Contains(t, example, "--json")
	require.Contains(t, example, "rush sessions compact my-session")
	require.Contains(t, example, "rush sessions compact my-session --role reviewer")
}

// gcHintEnv mirrors isolatedCompactEnv but wires gcTestCmd, and seeds
// one old empty session (gc's rule 1) plus freelist pages, so a real gc
// run exercises the compact hint end to end. The pool remains open while
// its host lock is released so it does not look like an external worker.
func gcHintEnv(t *testing.T) (string, func(t *testing.T, args ...string) (string, string, error)) {
	t.Helper()
	tmp := isolateConfigEnvForTests(t)
	dataDir := filepath.Join(tmp, "gc-hint-data")

	ctx, cancel := context.WithCancel(context.Background())
	ensureRootFlagStandIns(gcTestCmd, dataDir)
	gcTestCmd.SetContext(ctx)

	seed, err := setupAppLite(gcTestCmd)
	require.NoError(t, err)
	if seed.BatchHostStore() != nil {
		require.NoError(t, seed.BatchHostStore().Close(context.Background()))
	}

	seedCtx := context.Background()
	_, err = seed.DB().ExecContext(seedCtx,
		"INSERT INTO sessions (id, title, created_at, updated_at) VALUES ('gc-hint-old-sess', 'old', ?, ?)",
		time.Now().Add(-8*24*time.Hour).Unix(), time.Now().Add(-8*24*time.Hour).Unix())
	require.NoError(t, err)
	bloatCompactDBConn(t, seed.DB(), 2<<20)

	t.Cleanup(func() {
		seed.Shutdown()
		_ = db.Release(dataDir)
		cancel()
		waitForSQLiteHandleRelease(t, dataDir)
	})

	run := func(t *testing.T, args ...string) (string, string, error) {
		t.Helper()
		require.NoError(t, gcTestCmd.Flags().Set("dry-run", "false"))
		require.NoError(t, gcTestCmd.Flags().Set("older-than", "7d"))
		require.NoError(t, gcTestCmd.Flags().Set("jobs-older-than", ""))
		require.NoError(t, gcTestCmd.Flags().Set("max-sessions", "0"))
		require.NoError(t, gcTestCmd.Flags().Set("json", "false"))
		require.NoError(t, gcTestCmd.Flags().Set("no-reclaim", "false"))
		require.NoError(t, gcTestCmd.ParseFlags(args))

		var outBuf, errBuf strings.Builder
		outR, outW, err := os.Pipe()
		require.NoError(t, err)
		errR, errW, err := os.Pipe()
		require.NoError(t, err)
		oldOut, oldErr := os.Stdout, os.Stderr
		os.Stdout, os.Stderr = outW, errW
		var wg sync.WaitGroup
		wg.Add(2)
		go func() { defer wg.Done(); _, _ = io.Copy(&outBuf, outR) }()
		go func() { defer wg.Done(); _, _ = io.Copy(&errBuf, errR) }()

		runErr := gcTestCmd.RunE(gcTestCmd, nil)

		os.Stdout, os.Stderr = oldOut, oldErr
		_ = outW.Close()
		_ = errW.Close()
		wg.Wait()
		_ = outR.Close()
		_ = errR.Close()
		return outBuf.String(), errBuf.String(), runErr
	}
	return dataDir, run
}

func TestNoReclaimSkipsEligibleStoreReclaim(t *testing.T) {
	// REVERT CHECK: omitting the flag decision reclaims the eligible fixture.
	dataDir, run := gcHintEnv(t)
	conn, err := dbconn.Connect(context.Background(), dataDir)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, dbconn.ReleaseAll(dataDir)) })
	before, err := dbconn.Stats(context.Background(), conn)
	require.NoError(t, err)
	require.True(t, dbconn.ShouldReclaim(before))
	_, _, err = run(t, "--no-reclaim")
	require.NoError(t, err)
	after, err := dbconn.Stats(context.Background(), conn)
	require.NoError(t, err)
	require.Equal(t, before.FreelistCount, after.FreelistCount)
}

func TestCompactLiveHostsExemptsOnlyExplicitOwnHost(t *testing.T) {
	dataDir := t.TempDir()
	require.NoError(t, os.MkdirAll(sessionhosts.HostsDir(dataDir), 0o755))
	own, err := filelock.TryAcquireFileLock(sessionhosts.HostLockPath(dataDir, "compact-own-host"))
	require.NoError(t, err)
	defer own.Release()
	foreign, err := filelock.TryAcquireFileLock(sessionhosts.HostLockPath(dataDir, "compact-foreign-host"))
	require.NoError(t, err)
	defer foreign.Release()
	offenders, err := compactLiveHosts(dataDir, "compact-own-host")
	require.NoError(t, err)
	require.Equal(t, []string{"compact-foreign-host.lock"}, offenders)
}

func TestCompactDiskProbeRefusalUsesInjectedFreeSpace(t *testing.T) {
	// The real command's refusal must report the injected available-space value.
	_, seed, run := isolatedCompactEnv(t)
	bloatCompactDBConn(t, seed.DB(), 2<<20)
	origProbe := compactDiskFreeBytes
	origReserve := compactReserveBytes
	compactDiskFreeBytes = func(string) (uint64, uint64, error) { return 1, 4, nil }
	compactReserveBytes = func(int64, int64) int64 { return 2 }
	t.Cleanup(func() { compactDiskFreeBytes, compactReserveBytes = origProbe, origReserve })
	_, _, err := run(t)
	require.Error(t, err)
	require.Contains(t, err.Error(), "need ~2 B")
	require.Contains(t, err.Error(), "free 1 B")
}

func TestCompactSpaceRefusalShowsExactNeedAndFree(t *testing.T) {
	err := compactSpaceRefusal(nil, 2<<20, 1<<20, 8<<20)
	require.Error(t, err)
	require.Contains(t, err.Error(), "need ~2.0 MB")
	require.Contains(t, err.Error(), "free 1.0 MB")
}

func TestGCReclaimsIncrementalStoreAfterDeletion(t *testing.T) {
	_, run := gcHintEnv(t)
	_, stderr, err := run(t)
	require.NoError(t, err)
	require.Contains(t, stderr, "reclaiming eligible free pages:")
	require.Contains(t, stderr, "reclaimed ")
	require.Contains(t, stderr, "pages (")
	require.Contains(t, stderr, "; store is now ")
	require.NotContains(t, stderr, "rush sessions compact")
}

func TestGCSkipsReclaimAndLegacyHintWithForeignLiveSession(t *testing.T) {
	dataDir, run := gcHintEnv(t)
	lock, err := sessionlock.TryAcquireSessionLock(dataDir, "foreign-live-session")
	require.NoError(t, err)
	defer lock.Release()

	_, stderr, err := run(t)
	require.NoError(t, err)
	require.Contains(t, stderr, "reclaim skipped: live work")
	require.NotContains(t, stderr, "rush sessions compact")
}

func TestGCSuppressesCompactHint(t *testing.T) {
	_, run := gcHintEnv(t)
	_, stderr, err := run(t, "--dry-run")
	require.NoError(t, err)
	require.NotContains(t, stderr, "rush sessions compact")
}

func TestGCNoCompactHintBelowBothThresholds(t *testing.T) {
	_, run := gcHintEnv(t)
	_, stderr, err := run(t)
	require.NoError(t, err)
	require.NotContains(t, stderr, "rush sessions compact")
}
