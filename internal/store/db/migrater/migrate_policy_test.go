package migrater

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"io/fs"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/PHPCraftdream/rush/internal/kit/fs/filelock"
	"github.com/pressly/goose/v3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The "pending migration" fixtures are built on the inline gate-probe seam
// from migrate_live_hosts_test.go: a database fully migrated through the
// EMBEDDED set (applied = the store-v1 initial migration) plus a synthetic
// test-only migration file (r12aGateProbeFile, version r12aSyntheticVersion,
// creating table r12a_gate_probe) that is never embedded and never applied
// outside these tests. Every subtest therefore has a genuinely pending
// migration: applied=set(initial), pending={probe}.
//
// NOTE: unlike the old "one ALTER behind" fixture, the pending version here
// is NEWER than the single applied version, not older -- the decision matrix
// under test (unknown vs pending vs neither) does not depend on relative
// ordering, only on set membership, so every scenario keeps its outcome.

// embeddedMigrationsFS copies the embedded migration set into a MapFS,
// optionally dropping files skipFn rejects. It is how a database that does
// not match this binary's set is produced.
func embeddedMigrationsFS(t *testing.T, skipFn func(name string) bool) fstest.MapFS {
	t.Helper()
	fsys, err := ActiveFS()
	require.NoError(t, err)
	entries, err := fs.ReadDir(fsys, ".")
	require.NoError(t, err)
	out := fstest.MapFS{}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".sql") {
			continue
		}
		if skipFn != nil && skipFn(entry.Name()) {
			continue
		}
		data, err := fs.ReadFile(fsys, entry.Name())
		require.NoError(t, err)
		out[entry.Name()] = &fstest.MapFile{Data: data}
	}
	require.NotEmpty(t, out)
	return out
}

// applyFS runs an arbitrary migration set against conn, which is how the
// fixtures build databases that do not match the embedded set.
func applyFS(t *testing.T, conn *sql.DB, fsys fs.FS) {
	t.Helper()
	provider, err := goose.NewProvider(goose.DialectSQLite3, conn, fsys,
		goose.WithLogger(goose.NopLogger()))
	require.NoError(t, err)
	_, err = provider.Up(context.Background())
	require.NoError(t, err)
}

// openTestDB opens an independent connection to dbPath with a single pooled
// connection, mirroring what connect hands to migrate.
func openTestDB(t *testing.T, dbPath string) *sql.DB {
	t.Helper()
	conn, err := OpenDB(dbPath)
	require.NoError(t, err)
	conn.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

// requireTableExists asserts the named table's presence in sqlite_master.
func requireTableExists(t *testing.T, ctx context.Context, conn *sql.DB, name string, want bool) {
	t.Helper()
	var count int
	err := conn.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = ?`, name,
	).Scan(&count)
	require.NoError(t, err)
	if want {
		assert.Equal(t, 1, count, "expected table %s to exist", name)
	} else {
		assert.Equal(t, 0, count, "expected table %s to be dropped", name)
	}
}

// newPendingProbeDB builds a database fully migrated through the embedded
// set: applied=set(initial), pending={} -- the probe migration is injected
// per test via r12aSyntheticFS, making it the pending version.
func newPendingProbeDB(t *testing.T) (string, *sql.DB) {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "rush.db")
	conn := openTestDB(t, dbPath)
	require.NoError(t, Migrate(context.Background(), conn))
	return dbPath, conn
}

// dbVersionSet returns the real migration versions recorded in the database,
// excluding goose's version-0 sentinel row.
func dbVersionSet(t *testing.T, conn *sql.DB) map[int64]bool {
	t.Helper()
	rows, err := conn.QueryContext(context.Background(),
		"SELECT version_id FROM goose_db_version WHERE is_applied = 1 AND version_id > 0")
	require.NoError(t, err)
	defer rows.Close()
	out := map[int64]bool{}
	for rows.Next() {
		var v int64
		require.NoError(t, rows.Scan(&v))
		out[v] = true
	}
	require.NoError(t, rows.Err())
	return out
}

// recordUnknownVersion marks version as applied in the database without any
// file backing it, which is exactly what an older/newer binary leaves behind.
func recordUnknownVersion(t *testing.T, conn *sql.DB, version int64) {
	t.Helper()
	_, err := conn.ExecContext(context.Background(),
		"INSERT INTO goose_db_version (version_id, is_applied) VALUES (?, 1)", version)
	require.NoError(t, err)
}

// TestMigrate_LockSerializesConcurrentMigrations proves the contract that
// makes a shared data directory safe after a deploy: while one process holds
// <dataDir>/migrate.lock, another cannot read the version table, so it cannot
// decide the same pending migration is still unapplied.
//
// The revert check is checked in manually: with the lock acquisition removed,
// both processes see the same pending probe migration, both apply it, and
// the second fails on the already-created table.
func TestMigrate_LockSerializesConcurrentMigrations(t *testing.T) {
	dbPath, first := newPendingProbeDB(t)
	fsys := r12aSyntheticFS(t)
	lockPath := filepath.Join(filepath.Dir(dbPath), "migrate.lock")
	second := openTestDB(t, dbPath)
	opts := MigrateOptions{MayMigrate: true, MigrationLockPath: lockPath}

	versionsRead := make(chan struct{})
	release := make(chan struct{})
	firstDone := make(chan error, 1)
	secondDone := make(chan error, 1)
	var once sync.Once
	prev := onVersionsRead
	onVersionsRead = func(path string) {
		if path != dbPath {
			return
		}
		once.Do(func() {
			close(versionsRead)
			select {
			case <-release:
			case <-time.After(30 * time.Second):
			}
		})
	}
	t.Cleanup(func() { onVersionsRead = prev })

	// Process A takes migrate.lock, reads the versions, and parks at the
	// seam while still holding it.
	go func() { firstDone <- ApplyLocked(context.Background(), first, dbPath, fsys, opts) }()

	select {
	case <-versionsRead:
	case <-time.After(30 * time.Second):
		t.Fatal("timed out waiting for the first migrate to read versions")
	}

	// Process B must not be able to get anywhere: it is serialized behind
	// the lock A still holds.
	go func() { secondDone <- ApplyLocked(context.Background(), second, dbPath, fsys, opts) }()
	select {
	case err := <-secondDone:
		t.Fatalf("second migrate completed while the first still held migrate.lock: %v", err)
	case <-time.After(500 * time.Millisecond):
	}

	close(release)
	select {
	case err := <-firstDone:
		require.NoError(t, err)
	case <-time.After(30 * time.Second):
		t.Fatal("timed out waiting for the first migrate")
	}
	select {
	case err := <-secondDone:
		require.NoError(t, err, "the second migrate must succeed once the lock is free")
	case <-time.After(30 * time.Second):
		t.Fatal("timed out waiting for the second migrate")
	}

	// The pending probe migration must have been applied exactly once: the
	// table exists and the version is recorded.
	requireTableExists(t, context.Background(), first, "r12a_gate_probe", true)
	require.True(t, dbVersionSet(t, first)[r12aSyntheticVersion])
}

// TestMigrate_VersionSetRules covers the decision matrix: which combination
// of unknown (applied but not embedded) and pending (embedded but not
// applied) versions opens the database, applies migrations, or refuses.
func TestMigrate_VersionSetRules(t *testing.T) {
	full := embeddedMigrationsFS(t, nil)

	t.Run("unknown_and_pending_diverges", func(t *testing.T) {
		dbPath, conn := newPendingProbeDB(t)
		recordUnknownVersion(t, conn, 29990101000000)

		before := dbVersionSet(t, conn)

		var diverged *SchemaDivergedError
		err := migrate(context.Background(), conn, dbPath, r12aSyntheticFS(t), MigrateOptions{MayMigrate: true})
		require.ErrorAs(t, err, &diverged)
		require.Contains(t, diverged.Unknown, int64(29990101000000))
		require.Contains(t, diverged.Pending, r12aSyntheticVersion)

		requireTableExists(t, context.Background(), conn, "r12a_gate_probe", false)
		require.Equal(t, before, dbVersionSet(t, conn), "a diverged schema must not be touched")
	})

	t.Run("unknown_only_opens_without_migrating", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "rush.db")
		conn := openTestDB(t, dbPath)
		applyFS(t, conn, full)
		recordUnknownVersion(t, conn, 29990101000000)

		before := dbVersionSet(t, conn)

		require.NoError(t, migrate(context.Background(), conn, dbPath, full,
			MigrateOptions{MayMigrate: true}))
		require.Equal(t, before, dbVersionSet(t, conn),
			"a database ahead of this binary must keep its versions")
	})

	t.Run("pending_applies", func(t *testing.T) {
		dbPath, conn := newPendingProbeDB(t)

		require.NoError(t, migrate(context.Background(), conn, dbPath, r12aSyntheticFS(t),
			MigrateOptions{MayMigrate: true}))

		requireTableExists(t, context.Background(), conn, "r12a_gate_probe", true)
		require.True(t, dbVersionSet(t, conn)[r12aSyntheticVersion],
			"the pending probe migration's version must be recorded")
	})

	t.Run("up_to_date_is_a_noop", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "rush.db")
		conn := openTestDB(t, dbPath)
		applyFS(t, conn, full)

		before := dbVersionSet(t, conn)

		require.NoError(t, migrate(context.Background(), conn, dbPath, full,
			MigrateOptions{MayMigrate: true}))
		require.Equal(t, before, dbVersionSet(t, conn))
	})
}

// TestMigrate_NotAllowedRefusesPending proves a caller that opts out of
// migration gets a typed error and an untouched schema, so a dev build can be
// pointed at a shared data directory without writing to it.
func TestMigrate_NotAllowedRefusesPending(t *testing.T) {
	dbPath, conn := newPendingProbeDB(t)

	var notAllowed *SchemaMigrationNotAllowedError
	err := migrate(context.Background(), conn, dbPath, r12aSyntheticFS(t),
		MigrateOptions{MayMigrate: false})
	require.ErrorAs(t, err, &notAllowed)
	require.Contains(t, notAllowed.Pending, r12aSyntheticVersion)

	requireTableExists(t, context.Background(), conn, "r12a_gate_probe", false)
	require.Len(t, dbVersionSet(t, conn), len(mustEmbeddedVersions(t)))
}

// Not parallel: swaps slog.Default.
func TestRetrySQLiteBusyTransaction_LogsOnlyFailures(t *testing.T) {
	conn := openTestDB(t, filepath.Join(t.TempDir(), "rush.db"))
	var out bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&out, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	run := func(bodyErr error) error {
		_, err := RetrySQLiteBusyTransaction(context.Background(), SQLiteBusyRetryPolicy{Attempts: 1},
			func() (*sql.Tx, error) { return conn.BeginTx(context.Background(), nil) },
			func(*sql.Tx) error { return bodyErr })
		return err
	}

	require.NoError(t, run(nil))
	require.Empty(t, out.String())

	require.Error(t, run(errors.New("body broke")))
	require.Contains(t, out.String(), "outcome=failed")
	require.Contains(t, out.String(), "body broke")
}

func mustEmbeddedVersions(t *testing.T) []int64 {
	t.Helper()
	v, err := embeddedVersions(embeddedMigrationsFS(t, nil))
	require.NoError(t, err)
	return v
}

// Breaks when acquireStoreLock drops the notice, or waits without ctx.
func TestStoreLockWaitIsAnnouncedAndCancellable(t *testing.T) {
	path := filepath.Join(t.TempDir(), "migrate.lock")
	held, err := filelock.AcquireFileLock(path)
	require.NoError(t, err)
	var release sync.Once
	unlock := func() { release.Do(func() { require.NoError(t, held.Release()) }) }
	defer unlock()

	var notice bytes.Buffer
	previousAfter, previousOut := storeLockNoticeAfter, storeLockNotice
	storeLockNoticeAfter, storeLockNotice = 50*time.Millisecond, &notice
	defer func() { storeLockNoticeAfter, storeLockNotice = previousAfter, previousOut }()

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- ApplyLocked(ctx, nil, "", nil, MigrateOptions{MigrationLockPath: path})
	}()
	select {
	case err := <-done:
		require.ErrorIs(t, err, context.DeadlineExceeded)
	case <-time.After(20 * time.Second):
		unlock()
		t.Fatal("the lock wait ignored its context")
	}
	require.Contains(t, notice.String(), path)
}
