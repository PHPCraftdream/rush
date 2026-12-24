package sessaudit

// Fixture and read-only guarantees of `rush sessions audit`.
//
// The read-only contract is the whole point of the command, so it is proved
// the way an operator would notice the difference: nothing in the data
// directory changes, byte for byte and name for name, not even while a
// WAL is pending.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/PHPCraftdream/rush/internal/store/db/migrater"
	"github.com/PHPCraftdream/rush/internal/store/db/storepath"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
)

// migrateAuditStore applies the production migrations over a one-connection
// handle, in WAL mode as production stores are.
func migrateAuditStore(t *testing.T, db *sql.DB) {
	t.Helper()
	_, err := db.ExecContext(context.Background(), `PRAGMA journal_mode=WAL`)
	require.NoError(t, err)
	require.NoError(t, migrater.Migrate(context.Background(), db))
	_, err = db.ExecContext(context.Background(), `PRAGMA foreign_keys = ON`)
	require.NoError(t, err)
}

// seedAuditFixtureDB writes a Rush-shaped session store into dataDir and
// returns its path. dataDir must be a t.TempDir(): the audit command is
// pointed at it, and the whole test asserts nothing else touches it.
func seedAuditFixtureDB(t *testing.T, dataDir string) string {
	t.Helper()

	dbPath := storepath.ActivePath(dataDir)
	db, err := sql.Open("sqlite", dbPath)
	require.NoError(t, err)
	db.SetMaxOpenConns(1)
	// Close exactly once: a leaked handle would keep Windows from cleaning
	// the temp dir up, which later tests would see as a spurious failure.
	closed := false
	t.Cleanup(func() {
		if !closed {
			_ = db.Close()
		}
	})

	migrateAuditStore(t, db)

	// Beta is older: sessions are listed newest first, and the message
	// triggers bump alpha's updated_at.
	now := timeNowUnix()
	_, err = db.ExecContext(context.Background(), `INSERT INTO sessions (id, title, created_at, updated_at, message_count) VALUES
		('audit-alpha-1', 'alpha session', ?, ?, 4),
		('audit-beta-2', 'beta session', ?, ?, 1)`,
		now, now, now-60, now-60)
	require.NoError(t, err)
	_, err = db.ExecContext(context.Background(), `INSERT INTO messages (id, session_id, role, parts, created_at, updated_at, notice_kind) VALUES
		('m1', 'audit-alpha-1', 'user', '[]', ?, ?, ''),
		('m2', 'audit-alpha-1', 'assistant', '[]', ?, ?, '')`,
		now, now, now, now)
	require.NoError(t, err)
	// A clean close is what leaves the database with no journal file at all.
	require.NoError(t, db.Close())
	closed = true
	return dbPath
}

// runAuditCmd executes the real `rush sessions audit` command with both output streams captured.
func runAuditCmd(t *testing.T, args ...string) (stdout, stderr string, runErr error) {
	root := &cobra.Command{Use: "rush"}
	root.PersistentFlags().String("data-dir", "", "")
	root.PersistentFlags().String("cwd", "", "")
	root.AddCommand(NewSessionsAuditCmd())
	t.Helper()

	var out, errOut bytes.Buffer
	root.SetOut(&out)
	root.SetErr(&errOut)
	resetAuditCmdFlags(t)
	root.SetArgs(append([]string{"audit"}, args...))
	// The command tree's flags are shared; restore their defaults so no later
	// test inherits this invocation's values.
	t.Cleanup(func() {
		root.SetOut(nil)
		root.SetErr(nil)
		root.SetArgs(nil)
		resetAuditCmdFlags(t)
	})

	runErr = root.Execute()
	return out.String(), errOut.String(), runErr
}

// resetAuditCmdFlags zeroes every flag the audit reads. Cobra keeps the
// previous value of any flag absent from an invocation's argument list, and
// these commands are package-level vars shared by the whole test binary —
// without this, a `--all` left set by one test silently applies to the next.
func resetAuditCmdFlags(t *testing.T) {
	t.Helper()

	for name, zero := range map[string]string{
		"all":       "false",
		"json":      "false",
		"since":     "",
		"worktrees": "false",
	} {
		_ = sessionsAuditCmd.Flags().Set(name, zero)
	}
}

// auditFileSHA256 is the before/after fingerprint of one file.
func auditFileSHA256(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	return fmt.Sprintf("%x", sha256.Sum256(data))
}

// auditDirNames lists a directory's entry names, sorted, so two listings can
// be compared for "nothing appeared, nothing vanished".
func auditDirNames(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	sort.Strings(names)
	return names
}

// TestSessionsAudit_IsStrictlyReadOnly is the command's core guarantee:
// running it against a data directory changes NOTHING in it — not a byte of
// the store file, not the file list (no -wal/-shm/journal/migrate.lock appears).
//
// The store is a cleanly closed WAL database, where a plain mode=ro open
// creates -wal and -shm. The run is repeated once to catch a write that a first
// pass merely left open, and the output must still contain the seeded session
// (otherwise an empty run would pass vacuously).
//
// Revert-check: `immutable := false` in auditReadStable.
func TestSessionsAudit_IsStrictlyReadOnly(t *testing.T) {
	isolateConfigEnvForTests(t)

	dataDir := t.TempDir()
	dbPath := seedAuditFixtureDB(t, dataDir)

	require.Equal(t, []string{storeBaseName()}, auditDirNames(t, dataDir),
		"precondition: the fixture must leave a clean, sidecar-free database")
	header, err := os.ReadFile(dbPath)
	require.NoError(t, err)
	require.Equal(t, []byte{2, 2}, header[18:20], "precondition: a WAL database")
	beforeHash := auditFileSHA256(t, dbPath)

	for pass := 1; pass <= 2; pass++ {
		stdout, stderr, err := runAuditCmd(t, "--data-dir", dataDir, "--all")
		require.NoError(t, err, "audit pass %d stderr: %s", pass, stderr)

		require.Equal(t, beforeHash, auditFileSHA256(t, dbPath),
			"audit pass %d modified the session store", pass)
		require.Equal(t, []string{storeBaseName()}, auditDirNames(t, dataDir),
			"audit pass %d created or removed a file in the data directory", pass)
		require.Contains(t, stdout, "audit-alpha-1",
			"audit pass %d must actually report the seeded session", pass)
		require.Contains(t, stdout, "db health:",
			"audit pass %d must report DB health", pass)
	}
}

// TestSessionsAudit_ReadOnlyWithPendingWAL is the revert-resistant version
// of the read-only guarantee. A live Rush data directory is in WAL mode with
// a pending -wal, which is exactly the case that distinguishes mode=ro from
// a plain open: a read-only connection cannot checkpoint, so the sidecars
// stay exactly as they were, while a writable one checkpoints and removes
// them on close.
//
// Revert-check (performed): dropping mode=ro from openAuditRO's DSN — i.e.
// "file:<path>?_txlock=deferred" — made this test fail with the directory
// listing going from three entries to one:
//
//	audit created or removed a file in the data directory
//	    expected: [<store> <store>-shm <store>-wal]
//	    actual  : [<store>]
//
// which is precisely the damage the read-only contract forbids.
func TestSessionsAudit_ReadOnlyWithPendingWAL(t *testing.T) {
	isolateConfigEnvForTests(t)

	dataDir := t.TempDir()
	dbPath := seedAuditWALFixtureDB(t, dataDir)

	require.FileExists(t, dbPath+"-wal", "precondition: the fixture must leave a pending WAL")
	beforeFiles := auditDirNames(t, dataDir)
	require.Len(t, beforeFiles, 3, "precondition: store file with WAL sidecars")
	beforeHash := auditFileSHA256(t, dbPath)

	stdout, stderr, err := runAuditCmd(t, "--data-dir", dataDir, "--all")
	require.NoError(t, err, "audit stderr: %s", stderr)

	require.Equal(t, beforeHash, auditFileSHA256(t, dbPath),
		"audit must not checkpoint a pending WAL into the store file")
	require.Equal(t, beforeFiles, auditDirNames(t, dataDir),
		"a read-only connection must not checkpoint and remove the WAL sidecars")
	require.Contains(t, stdout, "wal", "the health block must report the WAL size")
	require.Contains(t, stdout, "audit-alpha-1", "the WAL reader must still see the seeded session")
}

// seedAuditWALFixtureDB seeds the same schema but leaves the database the way
// a live Rush leaves it: WAL mode with a pending -wal/-shm pair. Making the
// sidecars undeletable for the duration of the writer's final close is what
// preserves them, because that close would otherwise checkpoint and remove
// them (which is also what a writable audit connection would do).
func seedAuditWALFixtureDB(t *testing.T, dataDir string) string {
	t.Helper()

	dbPath := storepath.ActivePath(dataDir)
	db, err := sql.Open("sqlite", dbPath)
	require.NoError(t, err)
	db.SetMaxOpenConns(1)
	closed := false
	t.Cleanup(func() {
		if !closed {
			_ = db.Close()
		}
	})

	migrateAuditStore(t, db)

	now := timeNowUnix()
	_, err = db.ExecContext(context.Background(), `INSERT INTO sessions (id, title, created_at, updated_at, message_count) VALUES
		('audit-alpha-1', 'alpha session', ?, ?, 4)`, now, now)
	require.NoError(t, err)

	releaseSidecars := holdAuditSidecars(t, dataDir)
	require.NoError(t, db.Close())
	closed = true
	releaseSidecars()

	if _, err := os.Stat(dbPath + "-wal"); err != nil {
		t.Skipf("could not preserve a pending WAL on %s (%v); the sidecar-blocking mechanism is platform-specific", runtime.GOOS, err)
	}
	return dbPath
}

// TestAuditReadStable_RereadsWhenAWriterArrives: an immutable read ignores the
// WAL, so one that a writer overlapped is repeated as an ordinary read.
//
// Revert-check: `return err` unconditionally after read in auditReadStable.
func TestAuditReadStable_RereadsWhenAWriterArrives(t *testing.T) {
	t.Parallel()

	dbPath := seedAuditFixtureDB(t, t.TempDir())
	var writer *sql.DB
	t.Cleanup(func() {
		if writer != nil {
			_ = writer.Close()
		}
	})

	var modes []bool
	require.NoError(t, auditReadStable(dbPath, func(immutable bool) error {
		modes = append(modes, immutable)
		if writer != nil {
			return nil
		}
		var err error
		if writer, err = sql.Open("sqlite", dbPath); err != nil {
			return err
		}
		_, err = writer.ExecContext(context.Background(), `UPDATE sessions SET title = 'renamed'`)
		return err
	}))
	require.Equal(t, []bool{true, false}, modes)
}

// TestSessionsAudit_EqualTimesAreOrderedByID: updated_at has one-second
// granularity, so ties are broken by id.
//
// Revert-check: drop ", id" from either ORDER BY in auditMatchSessions.
func TestSessionsAudit_EqualTimesAreOrderedByID(t *testing.T) {
	isolateConfigEnvForTests(t)

	dataDir := t.TempDir()
	db, err := sql.Open("sqlite", storepath.ActivePath(dataDir))
	require.NoError(t, err)
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })
	migrateAuditStore(t, db)
	// Neither insertion order nor its reverse is the id order.
	_, err = db.ExecContext(context.Background(), `INSERT INTO sessions (id, title, created_at, updated_at) VALUES
		('tie-b', 'b', 100, 100), ('tie-c', 'c', 100, 100), ('tie-a', 'a', 100, 100)`)
	require.NoError(t, err)
	require.NoError(t, db.Close())

	stdout, stderr, err := runAuditCmd(t, "--data-dir", dataDir, "--all", "--json")
	require.NoError(t, err, "stderr: %s", stderr)
	var reports []auditDBReport
	require.NoError(t, json.Unmarshal([]byte(stdout), &reports))
	require.Len(t, reports, 1)
	var ids []string
	for _, row := range reports[0].Sessions {
		ids = append(ids, row.ID)
	}
	require.Equal(t, []string{"tie-a", "tie-b", "tie-c"}, ids)

	// The ambiguous-prefix list comes from the other query.
	stdout, stderr, err = runAuditCmd(t, "--data-dir", dataDir, "tie-")
	require.NoError(t, err, "stderr: %s", stderr)
	a, b, c := strings.Index(stdout, "tie-a"), strings.Index(stdout, "tie-b"), strings.Index(stdout, "tie-c")
	require.True(t, a >= 0 && a < b && b < c, "prefix matches must be listed by id:\n%s", stdout)
}

// holdAuditSidecars makes it impossible to delete the WAL sidecars for as
// long as the returned release function is not called, so a closing writer
// has to leave them behind.
func holdAuditSidecars(t *testing.T, dataDir string) func() {
	t.Helper()

	var release []func()
	if runtime.GOOS == "windows" {
		// Windows refuses to delete a file that still has an open handle
		// without FILE_SHARE_DELETE, which os.OpenFile does not request.
		for _, name := range []string{storeBaseName() + "-wal", storeBaseName() + "-shm"} {
			file, err := os.OpenFile(filepath.Join(dataDir, name), os.O_RDONLY, 0)
			if err != nil {
				continue
			}
			held := file
			release = append(release, func() { _ = held.Close() })
		}
	} else {
		// POSIX: a directory without the write bit cannot lose entries.
		if err := os.Chmod(dataDir, 0o500); err == nil {
			release = append(release, func() { _ = os.Chmod(dataDir, 0o700) })
		}
	}
	return func() {
		for _, undo := range release {
			undo()
		}
	}
}

// TestOpenAuditRO_RefusesWrites pins the driver layer's half of the
// read-only contract: the handle the audit uses cannot write through, so a
// later phase that adds a rule cannot quietly start mutating a live
// database.
func TestOpenAuditRO_RefusesWrites(t *testing.T) {
	t.Parallel()

	dataDir := t.TempDir()
	dbPath := seedAuditFixtureDB(t, dataDir)
	before := auditFileSHA256(t, dbPath)

	db, err := openAuditRO(dbPath)
	require.NoError(t, err)
	defer db.Close()

	_, err = db.ExecContext(context.Background(),
		`INSERT INTO sessions (id, title, created_at, updated_at, message_count) VALUES ('nope', 'x', 1, 2, 0)`)
	require.Error(t, err, "the audit handle must refuse writes")
	require.Equal(t, before, auditFileSHA256(t, dbPath), "a refused write must not modify the file")
}

// TestSessionsAudit_UnrecognizedSchemaIsReportedNotFatal: a store file that
// is not a Rush session database (a foreign one, or one far too old) is
// reported and left completely alone — audit exits 0 and writes nothing.
func TestSessionsAudit_UnrecognizedSchemaIsReportedNotFatal(t *testing.T) {
	isolateConfigEnvForTests(t)

	dataDir := t.TempDir()
	dbPath := storepath.ActivePath(dataDir)
	db, err := sql.Open("sqlite", dbPath)
	require.NoError(t, err)
	db.SetMaxOpenConns(1)
	_, err = db.ExecContext(context.Background(), `CREATE TABLE sessions (id TEXT PRIMARY KEY, note TEXT);
CREATE TABLE something_else (x INTEGER);`)
	require.NoError(t, err)
	require.NoError(t, db.Close())

	beforeHash := auditFileSHA256(t, dbPath)
	files := auditDirNames(t, dataDir)

	stdout, stderr, err := runAuditCmd(t, "--data-dir", dataDir, "--all")
	require.NoError(t, err, "a foreign schema is reported, not failed on: %s", stderr)

	require.Contains(t, stdout, "unrecognized schema")
	require.Contains(t, stdout, "missing sessions.title")
	require.Contains(t, stdout, "changed nothing")
	require.Equal(t, beforeHash, auditFileSHA256(t, dbPath))
	require.Equal(t, files, auditDirNames(t, dataDir))
}

// TestSessionsAudit_MissingDatabaseSaysSoAndCreatesNothing: a data
// directory without a session store is a message, not an empty directory the
// command goes on to create.
func TestSessionsAudit_MissingDatabaseSaysSoAndCreatesNothing(t *testing.T) {
	isolateConfigEnvForTests(t)

	dataDir := t.TempDir()

	stdout, stderr, err := runAuditCmd(t, "--data-dir", dataDir, "--all")
	require.NoError(t, err, "stderr: %s", stderr)

	require.Contains(t, stdout, "no session store found in "+dataDir)
	require.Contains(t, stdout, "does not create anything")
	require.Empty(t, auditDirNames(t, dataDir), "audit must not create the data directory's contents")
}

// TestSessionsAudit_RequiresSelection: without <id> and without --all there
// is nothing to audit, and the usage error says exactly that.
func TestSessionsAudit_RequiresSelection(t *testing.T) {
	isolateConfigEnvForTests(t)

	dataDir := t.TempDir()
	seedAuditFixtureDB(t, dataDir)

	_, _, err := runAuditCmd(t, "--data-dir", dataDir)
	require.Error(t, err)
	require.Contains(t, err.Error(), "--all")
	require.Contains(t, err.Error(), "session id")
}

// TestSessionsAudit_PrefixSelection: an exact id is audited on its own, and
// an ambiguous prefix is refused with a list to choose from.
func TestSessionsAudit_PrefixSelection(t *testing.T) {
	isolateConfigEnvForTests(t)

	dataDir := t.TempDir()
	seedAuditFixtureDB(t, dataDir)

	stdout, stderr, err := runAuditCmd(t, "--data-dir", dataDir, "audit-alpha-1")
	require.NoError(t, err, "stderr: %s", stderr)
	require.Contains(t, stdout, "audit-alpha-1")
	require.NotContains(t, stdout, "audit-beta-2")

	stdout, _, err = runAuditCmd(t, "--data-dir", dataDir, "audit-")
	require.NoError(t, err)
	require.Contains(t, stdout, "matches 2 sessions")
	require.Contains(t, stdout, "audit-alpha-1")
	require.Contains(t, stdout, "audit-beta-2")
	require.NotContains(t, stdout, "sessions (", "an ambiguous prefix must not audit anything")
}

// storeBaseName is the fixture's store file name (the active store filename).
func storeBaseName() string { return storepath.ActiveFilename }

// timeNowUnix keeps the fixture's timestamps in Unix seconds, the unit the
// real schema stores (a millisecond fixture is how #1162 shipped with 1970
// dates and an empty --since window).
func timeNowUnix() int64 {
	return time.Now().Unix()
}

// TestSessionsAudit_InvalidSinceIsRefused: --since reuses the shared
// duration parser, so a bad value must fail before anything is opened.
func TestSessionsAudit_InvalidSinceIsRefused(t *testing.T) {
	isolateConfigEnvForTests(t)

	dataDir := t.TempDir()
	seedAuditFixtureDB(t, dataDir)

	_, _, err := runAuditCmd(t, "--data-dir", dataDir, "--all", "--since", "nonsense")
	require.Error(t, err)
	require.Contains(t, err.Error(), "--since")
}

// TestSessionsAudit_JSONOutput: --json emits one object per scanned
// database, carrying the same health and summary numbers the text output
// shows.
func TestSessionsAudit_JSONOutput(t *testing.T) {
	isolateConfigEnvForTests(t)

	dataDir := t.TempDir()
	seedAuditFixtureDB(t, dataDir)

	stdout, stderr, err := runAuditCmd(t, "--data-dir", dataDir, "--all", "--json")
	require.NoError(t, err, "stderr: %s", stderr)

	var reports []auditDBReport
	require.NoError(t, json.Unmarshal([]byte(stdout), &reports))
	require.Len(t, reports, 1)
	require.Equal(t, dataDir, reports[0].DataDir)
	require.Equal(t, storepath.ActivePath(dataDir), reports[0].DBPath)
	require.NotNil(t, reports[0].Health, "the health block must be in the JSON output")
	require.Greater(t, reports[0].Health.PageSize, int64(0))
	require.Greater(t, reports[0].Health.PageCount, int64(0))
	require.GreaterOrEqual(t, reports[0].Health.FreePercent, float64(0))
	require.Len(t, reports[0].Sessions, 2)
	require.Equal(t, "audit-alpha-1", reports[0].Sessions[0].ID)
}
