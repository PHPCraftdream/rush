package migrater

// Migration 20261214000001_session_status_indexes.sql backs the session-status
// worker reader (docs/plans/2026-12-12-session-status-design.md, "Evidence and
// timing"): page one worker's messages newest-first by
// (session_id, max(created_at, updated_at), rowid), then fetch that worker's
// newest assistant row.
//
// The tests cover a fresh install, an upgrade from the chain without this
// migration, and a reopen, on every SQLite driver this binary ships. The
// query-plan proof deliberately lives in
// internal/serve/cmd/sessions/sesskit: those tests EXPLAIN the reader's exact
// production SQL constants against these two indexes, on both shipped drivers,
// instead of re-declaring a hand-written SQL copy here that could drift from
// production and make the plan assertion vacuous.

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

const (
	sessionStatusMigrationVersion = 20261214000001
	sessionStatusMigrationFile    = "20261214000001_session_status_indexes.sql"
	sessionStatusFreshnessIndex   = "idx_messages_session_freshness"
	sessionStatusAssistantIndex   = "idx_messages_session_assistant_created"
	sessionStatusSession          = "status-s1"
)

// sessionStatusDriver is one shipped SQLite driver: the database/sql name and
// a file DSN. shippedSessionStatusDrivers is defined per driver-build-tag file
// so the package still compiles where only one driver builds.
type sessionStatusDriver struct {
	Driver string
	DSN    func(path string) string
}

// sessionStatusFileDSN builds a file: DSN for a filesystem path, escaping the
// characters the SQLite URI parser treats as separators.
func sessionStatusFileDSN(path, query string) string {
	escaped := strings.NewReplacer("%", "%25", "?", "%3f", "#", "%23").Replace(filepath.ToSlash(path))
	return "file:" + escaped + "?" + query
}

func openSessionStatusDriver(t *testing.T, driver sessionStatusDriver, path string) *sql.DB {
	t.Helper()
	conn, err := sql.Open(driver.Driver, driver.DSN(path))
	require.NoError(t, err)
	conn.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

// TestSessionStatusIndexesFreshInstall applies the whole embedded chain to an
// empty database and proves both indexes are created with the exact shapes.
func TestSessionStatusIndexesFreshInstall(t *testing.T) {
	for _, driver := range shippedSessionStatusDrivers {
		t.Run(driver.Driver, func(t *testing.T) {
			ctx := context.Background()
			dbPath := filepath.Join(t.TempDir(), "fresh.db")
			conn := openSessionStatusDriver(t, driver, dbPath)

			fsys, err := ActiveFS()
			require.NoError(t, err)
			require.NoError(t, ApplyLocked(ctx, conn, dbPath, fsys, MigrateOptions{MayMigrate: true}))

			requireSessionStatusMigrationApplied(t, conn)
			requireSessionStatusIndexObjects(t, conn)
			seedSessionStatusRows(t, conn)
		})
	}
}

// TestSessionStatusIndexesUpgradeFromPreviousVersion builds the chain without
// this migration, records the schema and rows, then applies it and proves the
// change is additive and a reopen keeps both indexes and the rows.
func TestSessionStatusIndexesUpgradeFromPreviousVersion(t *testing.T) {
	for _, driver := range shippedSessionStatusDrivers {
		t.Run(driver.Driver, func(t *testing.T) {
			ctx := context.Background()
			dbPath := filepath.Join(t.TempDir(), "upgrade.db")
			conn := openSessionStatusDriver(t, driver, dbPath)

			previous := embeddedMigrationsFS(t, func(name string) bool {
				return name == sessionStatusMigrationFile
			})
			require.NoError(t, ApplyLocked(ctx, conn, dbPath, previous, MigrateOptions{MayMigrate: true}))
			require.False(t, sessionStatusIndexExists(t, conn, sessionStatusFreshnessIndex))
			require.False(t, sessionStatusIndexExists(t, conn, sessionStatusAssistantIndex))

			seedSessionStatusRows(t, conn)
			schemaBefore := sessionStatusSchemaObjects(t, conn)
			rowsBefore := sessionStatusMessageRows(t, conn)

			fsys, err := ActiveFS()
			require.NoError(t, err)
			require.NoError(t, ApplyLocked(ctx, conn, dbPath, fsys, MigrateOptions{MayMigrate: true}))

			requireSessionStatusMigrationApplied(t, conn)
			requireSessionStatusIndexObjects(t, conn)
			schemaAfter := sessionStatusSchemaObjects(t, conn)
			require.Len(t, schemaAfter, len(schemaBefore)+2,
				"the migration must add exactly the two indexes")
			require.Equal(t, schemaBefore, sessionStatusSchemaWithoutNewIndexes(schemaAfter),
				"every pre-existing table, index, trigger and view must be byte-identical")
			require.Equal(t, rowsBefore, sessionStatusMessageRows(t, conn),
				"the migration must not rewrite message rows")

			require.NoError(t, conn.Close())
			reopened := openSessionStatusDriver(t, driver, dbPath)
			requireSessionStatusMigrationApplied(t, reopened)
			requireSessionStatusIndexObjects(t, reopened)
			require.Equal(t, rowsBefore, sessionStatusMessageRows(t, reopened),
				"a reopen must preserve the rows")
		})
	}
}

// seedSessionStatusRows writes representative message rows so the upgrade and
// reopen preservation checks have data to compare.
func seedSessionStatusRows(t *testing.T, conn *sql.DB) {
	t.Helper()
	_, err := conn.ExecContext(t.Context(),
		`INSERT INTO sessions (id, title, message_count, created_at, updated_at)
		 VALUES (?, 'session status', 0, 100, 100)`, sessionStatusSession)
	require.NoError(t, err)
	for _, row := range []struct {
		id        string
		role      string
		createdAt int64
		updatedAt int64
		finished  any
	}{
		// Oldest row, but edited last: freshness must put it first.
		{"m-updated", "assistant", 100, 900, 901},
		{"m-created", "user", 500, 500, nil},
		// Newest assistant by creation, untouched by a later edit.
		{"m-assistant", "assistant", 700, 700, 701},
		// A non-assistant row newer than every assistant row.
		{"m-newer-user", "user", 800, 800, nil},
	} {
		_, err := conn.ExecContext(t.Context(),
			`INSERT INTO messages (id, session_id, role, parts, created_at, updated_at, finished_at)
			 VALUES (?, ?, ?, '[]', ?, ?, ?)`,
			row.id, sessionStatusSession, row.role, row.createdAt, row.updatedAt, row.finished)
		require.NoError(t, err)
	}
}

func requireSessionStatusMigrationApplied(t *testing.T, conn *sql.DB) {
	t.Helper()
	var count int
	require.NoError(t, conn.QueryRowContext(t.Context(),
		`SELECT COUNT(*) FROM goose_db_version WHERE is_applied = 1 AND version_id = ?`,
		sessionStatusMigrationVersion).Scan(&count))
	require.Equal(t, 1, count, "the session-status migration must be recorded exactly once")
}

func sessionStatusIndexExists(t *testing.T, conn *sql.DB, name string) bool {
	t.Helper()
	var count int
	require.NoError(t, conn.QueryRowContext(t.Context(),
		`SELECT COUNT(*) FROM sqlite_master WHERE type = 'index' AND name = ?`, name).Scan(&count))
	return count == 1
}

// requireSessionStatusIndexObjects pins the exact shapes: an expression index
// on (session_id, max(created_at, updated_at)) with no WHERE, and a partial
// (session_id, created_at) index carrying only role = 'assistant'.
func requireSessionStatusIndexObjects(t *testing.T, conn *sql.DB) {
	t.Helper()
	freshness := sessionStatusIndexSQL(t, conn, sessionStatusFreshnessIndex)
	require.Contains(t, freshness, "max ( created_at , updated_at )")
	require.NotContains(t, freshness, "where",
		"the freshness index must cover every role and state")

	assistant := sessionStatusIndexSQL(t, conn, sessionStatusAssistantIndex)
	require.Contains(t, assistant, "session_id , created_at")
	require.Contains(t, assistant, "where role = 'assistant'",
		"the assistant index must stay partial")
}

func sessionStatusIndexSQL(t *testing.T, conn *sql.DB, name string) string {
	t.Helper()
	var ddl string
	require.NoError(t, conn.QueryRowContext(t.Context(),
		`SELECT sql FROM sqlite_master WHERE type = 'index' AND name = ?`, name).Scan(&ddl),
		"index %s must exist", name)
	return normalizeSchemaSQL(ddl)
}

// sessionStatusSchemaObjects snapshots every schema object except SQLite's
// internal tables and goose's bookkeeping.
func sessionStatusSchemaObjects(t *testing.T, conn *sql.DB) []string {
	t.Helper()
	rows, err := conn.QueryContext(t.Context(),
		`SELECT type || ':' || name || ':' || COALESCE(sql, '')
		 FROM sqlite_master
		 WHERE name NOT LIKE 'sqlite_%' AND name <> 'goose_db_version'
		 ORDER BY 1`)
	require.NoError(t, err)
	defer rows.Close()
	var objects []string
	for rows.Next() {
		var object string
		require.NoError(t, rows.Scan(&object))
		objects = append(objects, object)
	}
	require.NoError(t, rows.Err())
	return objects
}

func sessionStatusSchemaWithoutNewIndexes(objects []string) []string {
	out := make([]string, 0, len(objects))
	for _, object := range objects {
		if strings.HasPrefix(object, "index:"+sessionStatusFreshnessIndex+":") ||
			strings.HasPrefix(object, "index:"+sessionStatusAssistantIndex+":") {
			continue
		}
		out = append(out, object)
	}
	return out
}

func sessionStatusMessageRows(t *testing.T, conn *sql.DB) []string {
	t.Helper()
	rows, err := conn.QueryContext(t.Context(),
		`SELECT id || '|' || role || '|' || created_at || '|' || updated_at || '|' ||
		        COALESCE(finished_at, -1)
		 FROM messages ORDER BY id`)
	require.NoError(t, err)
	defer rows.Close()
	var out []string
	for rows.Next() {
		var row string
		require.NoError(t, rows.Scan(&row))
		out = append(out, row)
	}
	require.NoError(t, rows.Err())
	return out
}
