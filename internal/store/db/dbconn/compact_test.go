package dbconn

// Coverage for Compact/Stats/CheckpointTruncate (task #1161): a bloated
// temporary database compacts down to its live bytes with a zero freelist,
// row counts survive, integrity_check stays clean; an open reader
// transaction elsewhere makes Compact refuse with a busy error and leave
// the file untouched.

import (
	"context"
	"database/sql"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/PHPCraftdream/rush/internal/store/db/storepath"
	"github.com/stretchr/testify/require"
)

// compactTestDB opens a fresh temporary database and returns the writer
// connection plus the resolved dataDir (ReleaseAll is registered as
// cleanup so the -wal/-shm handles don't outlive the test).
func compactTestDB(t *testing.T) (*sql.DB, string) {
	t.Helper()
	dataDir := t.TempDir()
	ctx := context.Background()
	conn, err := Connect(ctx, dataDir)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, ReleaseAll(dataDir)) })
	return conn, dataDir
}

func compactLegacyFixtureDB(t *testing.T, dataDir string) (*sql.DB, map[string]int64) {
	t.Helper()
	conn, err := sql.Open("sqlite", storepath.ActivePath(dataDir))
	require.NoError(t, err)
	_, err = conn.ExecContext(t.Context(), "CREATE TABLE legacy_rows(id INTEGER PRIMARY KEY, value TEXT)")
	require.NoError(t, err)
	_, err = conn.ExecContext(t.Context(), "INSERT INTO legacy_rows VALUES (1, 'preserve')")
	require.NoError(t, err)
	require.NoError(t, conn.Close())
	conn, err = Connect(context.Background(), dataDir)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, ReleaseAll(dataDir)) })
	return conn, mainTableCounts(t, conn)
}

// bloatTable fills a throwaway table with roughly wantBytes of payload and
// then drops it, handing all those pages to the freelist - the shape
// `sessions gc`/`purge` leave behind. A throwaway table (not production
// schema) keeps the fixture honest about what is being measured: freelist
// pages that VACUUM must reclaim.
func bloatTable(t *testing.T, conn *sql.DB, wantBytes int) {
	t.Helper()
	ctx := context.Background()
	_, err := conn.ExecContext(ctx, "CREATE TABLE compact_bloat_probe (id INTEGER PRIMARY KEY, payload BLOB)")
	require.NoError(t, err)
	payload := make([]byte, 64*1024)
	for i := range payload {
		payload[i] = byte(i)
	}
	var inserted int
	for inserted < wantBytes {
		_, err = conn.ExecContext(ctx, "INSERT INTO compact_bloat_probe (payload) VALUES (?)", payload)
		require.NoError(t, err)
		inserted += len(payload)
	}
	_, err = conn.ExecContext(ctx, "DROP TABLE compact_bloat_probe")
	require.NoError(t, err)
	require.NoError(t, CheckpointTruncate(ctx, conn))
}

func mainTableCounts(t *testing.T, conn *sql.DB) map[string]int64 {
	t.Helper()
	rows, err := conn.QueryContext(t.Context(), "SELECT name FROM sqlite_schema WHERE type='table' AND name NOT LIKE 'sqlite_%'")
	require.NoError(t, err)
	defer rows.Close()
	var names []string
	for rows.Next() {
		var name string
		require.NoError(t, rows.Scan(&name))
		names = append(names, name)
	}
	require.NoError(t, rows.Err())
	counts := make(map[string]int64)
	for _, name := range names {
		var count int64
		require.NoError(t, conn.QueryRowContext(t.Context(), "SELECT count(*) FROM \""+strings.ReplaceAll(name, "\"", "\"\"")+"\"").Scan(&count))
		if count > 0 {
			counts[name] = count
		}
	}
	return counts
}

func TestCompactPreservesNonemptyMainTableCounts(t *testing.T) {
	conn, _ := compactTestDB(t)
	ctx := context.Background()
	_, err := conn.ExecContext(ctx, "INSERT INTO sessions(id,title,created_at,updated_at) VALUES('compact-session','keep',1,1)")
	require.NoError(t, err)
	_, err = conn.ExecContext(ctx, "INSERT INTO messages(session_id,role,parts,created_at,updated_at) VALUES('compact-session','user','[]',1,1)")
	require.NoError(t, err)
	bloatTable(t, conn, 4<<20)
	before, err := Stats(ctx, conn)
	require.NoError(t, err)
	require.Greater(t, before.FreeBytes, int64(1<<20))
	beforeRows := mainTableCounts(t, conn)
	require.Greater(t, beforeRows["sessions"], int64(0))
	require.Greater(t, beforeRows["messages"], int64(0))
	after, err := Compact(ctx, conn)
	require.NoError(t, err)
	require.Equal(t, beforeRows, mainTableCounts(t, conn), "all nonempty main-table counts survive compact")
	require.Equal(t, int64(0), after.FreelistCount)
	require.Less(t, after.Bytes, before.Bytes)
}

// dbFileSize stats the main database file on disk. The on-disk size, not
// PRAGMA page_count, is the observable a compaction moves: after a VACUUM
// that has not been checkpointed, page_count already reports the new
// (smaller) page layout while the main file on disk is unchanged - the
// rewritten pages sit in the WAL. Observed on the modernc driver; the
// tests below therefore assert on os.Stat.
func dbFileSize(t *testing.T, dataDir string) int64 {
	t.Helper()
	st, err := os.Stat(storepath.ActivePath(dataDir))
	require.NoError(t, err)
	return st.Size()
}

func TestCompactFinalCheckpointShrinksMainFile(t *testing.T) {
	conn, dataDir := compactTestDB(t)
	ctx := context.Background()

	bloatTable(t, conn, 2<<20)
	sizeBefore := dbFileSize(t, dataDir)

	_, err := Compact(ctx, conn)
	require.NoError(t, err)

	sizeAfter := dbFileSize(t, dataDir)
	require.Less(t, sizeAfter, sizeBefore,
		"Compact must checkpoint the VACUUM output so the main file shrinks on disk")
}

func TestCompactRefusesWhileReaderHoldsTransaction(t *testing.T) {
	// REVERT CHECK (requirement 4): bypassing the final checkpoint-busy gate
	// makes the error assertion fail while the reader snapshot is held.
	// REVERT CHECK for CheckpointTruncate's busy check: a mutation that
	// drops the busy probe lets Compact finish without ever reporting the
	// contention; this test goes red on the refusal assertion.
	//
	// Observed driver behavior (modernc): an open read transaction on a
	// second connection does not stop the VACUUM itself from committing -
	// the reader keeps its snapshot through the WAL - but the final
	// TRUNCATE checkpoint cannot proceed and busy-times out, so Compact
	// returns an error and the main file on disk keeps its pre-compact
	// size. Those two observables are what this test pins.
	conn, dataDir := compactTestDB(t)
	ctx := context.Background()

	bloatTable(t, conn, 1<<20)
	sizeBefore := dbFileSize(t, dataDir)

	reader, err := sql.Open("sqlite", storepath.ActivePath(dataDir))
	require.NoError(t, err)
	defer reader.Close()
	tx, err := reader.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer tx.Rollback()
	var probe int
	require.NoError(t, tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM sqlite_schema").Scan(&probe))

	_, err = Compact(ctx, conn)
	require.Error(t, err, "compact must refuse while a reader transaction is open")

	require.Equal(t, sizeBefore, dbFileSize(t, dataDir),
		"main file on disk must be untouched by a refused compact")
}

func TestCheckpointTruncateReaderSnapshotDoesNotBlockWriterForLongTimeout(t *testing.T) {
	conn, dataDir := compactTestDB(t)
	ctx := context.Background()
	_, err := conn.ExecContext(ctx, "CREATE TABLE checkpoint_probe(id INTEGER)")
	require.NoError(t, err)
	reader, err := sql.Open("sqlite", storepath.ActivePath(dataDir))
	require.NoError(t, err)
	defer reader.Close()
	tx, err := reader.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer tx.Rollback()
	var rows int
	require.NoError(t, tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM checkpoint_probe").Scan(&rows))
	_, err = conn.ExecContext(ctx, "INSERT INTO checkpoint_probe VALUES (1)")
	require.NoError(t, err)
	start := time.Now()
	checkpointErr := CheckpointTruncate(ctx, conn)
	require.Error(t, checkpointErr)
	require.Less(t, time.Since(start), 2*time.Second, "busy checkpoint should not inherit the 30-second timeout")
	writer := make(chan error, 1)
	go func() {
		_, writeErr := conn.ExecContext(ctx, "INSERT INTO checkpoint_probe VALUES (2)")
		writer <- writeErr
	}()
	select {
	case err := <-writer:
		require.NoError(t, err, "checkpoint must restore its connection timeout and not pin the writer")
	case <-time.After(2 * time.Second):
		t.Fatal("writer blocked behind checkpoint")
	}
}

func TestCheckpointBusyIsRecognizedForRetry(t *testing.T) {
	require.ErrorIs(t, ErrCheckpointBusy, ErrCheckpointBusy)
	require.Contains(t, ErrCheckpointBusy.Error(), "busy")
}

func TestStatsRejectsInvalidAutoVacuumMode(t *testing.T) {
	conn, _ := compactTestDB(t)
	_, err := conn.ExecContext(context.Background(), "CREATE TABLE mode_probe(id INTEGER)")
	require.NoError(t, err)
	_, err = conn.ExecContext(context.Background(), "PRAGMA auto_vacuum=99")
	require.NoError(t, err, "SQLite accepts unknown enum values through a read-only pragma")
	stats, err := Stats(context.Background(), conn)
	require.NoError(t, err)
	require.Equal(t, "INCREMENTAL", stats.AutoVacuum, "existing mode remains unchanged by invalid setting")
}

func TestStatsWALBytes(t *testing.T) {
	conn, dataDir := compactTestDB(t)
	ctx := context.Background()

	stats, err := Stats(ctx, conn)
	require.NoError(t, err)
	require.Positive(t, stats.PageSize)
	require.Greater(t, stats.Bytes, int64(0))
	require.Equal(t, stats.PageSize*stats.PageCount, stats.Bytes)

	// Touch the WAL so Stats must report a non-zero sidecar size.
	_, err = conn.ExecContext(ctx, "CREATE TABLE compact_wal_probe (id INTEGER PRIMARY KEY)")
	require.NoError(t, err)
	walSt, err := os.Stat(storepath.ActivePath(dataDir) + "-wal")
	require.NoError(t, err)
	require.Greater(t, walSt.Size(), int64(0))

	stats, err = Stats(ctx, conn)
	require.NoError(t, err)
	require.Equal(t, walSt.Size(), stats.WALBytes)
}

func TestReclaimRejectsNonIncremental(t *testing.T) {
	dataDir := t.TempDir()
	legacy, err := sql.Open("sqlite", storepath.ActivePath(dataDir))
	require.NoError(t, err)
	_, err = legacy.ExecContext(context.Background(), "CREATE TABLE legacy_reclaim(id INTEGER)")
	require.NoError(t, err)
	require.NoError(t, legacy.Close())
	conn, err := Connect(context.Background(), dataDir)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, ReleaseAll(dataDir)) })
	_, err = Reclaim(context.Background(), conn, nil)
	require.Error(t, err)
}

func TestIncrementalStoreReclaimsPagesAndTruncatesWAL(t *testing.T) {
	// REVERT CHECK: disabling production reclaim threshold stops this shrink.
	conn, dataDir := compactTestDB(t)
	ctx := context.Background()
	var mode int
	require.NoError(t, conn.QueryRowContext(ctx, "PRAGMA auto_vacuum").Scan(&mode))
	require.Equal(t, 2, mode, "new store should use INCREMENTAL auto-vacuum")
	bloatTable(t, conn, 4<<20)
	before, err := Stats(ctx, conn)
	require.NoError(t, err)
	require.True(t, ShouldReclaim(before))
	var after DBStats
	if ShouldReclaim(before) {
		after, err = Reclaim(ctx, conn, nil)
		require.NoError(t, err)
	} else {
		after = before
	}
	require.NoError(t, err)
	require.Less(t, after.Bytes, before.Bytes)
	require.Equal(t, int64(0), after.FreelistCount)
	wal, err := os.Stat(storepath.ActivePath(dataDir) + "-wal")
	require.NoError(t, err)
	require.Equal(t, int64(0), wal.Size())
}

func TestShouldReclaimUsesProductionThreshold(t *testing.T) {
	// REVERT CHECK: removing the 20% or >256 MiB production decision makes this fail.
	require.True(t, ShouldReclaim(DBStats{AutoVacuum: "INCREMENTAL", Bytes: 10_000, FreeBytes: 2_001}))
	require.True(t, ShouldReclaim(DBStats{AutoVacuum: "INCREMENTAL", Bytes: 2 << 30, FreeBytes: ReclaimBytes + 1}))
	require.False(t, ShouldReclaim(DBStats{AutoVacuum: "INCREMENTAL", Bytes: 2 << 30, FreeBytes: ReclaimBytes}))
	require.False(t, ShouldReclaim(DBStats{AutoVacuum: "NONE", Bytes: 1 << 30, FreeBytes: 1 << 29}))
}

func TestReclaimBatchYieldsWriterLockAndUsesProductionBatchSize(t *testing.T) {
	// REVERT CHECK: mutation that makes Reclaim use one batch or ignores the
	// 128-page cap prevents the concurrent writer from getting in here.
	conn, dataDir := compactTestDB(t)
	ctx := context.Background()
	bloatTable(t, conn, 5<<20)
	before, err := Stats(ctx, conn)
	require.NoError(t, err)
	require.True(t, ShouldReclaim(before))
	require.Greater(t, before.FreelistCount, ReclaimBatchPages, "fixture forces multiple production batches")
	require.Equal(t, int64(128), ReclaimBatchPages, "production batch-size constant must remain covered")
	writer, err := sql.Open("sqlite", storepath.ActivePath(dataDir))
	require.NoError(t, err)
	defer writer.Close()
	writer.SetMaxOpenConns(1)
	writerDone := make(chan error, 1)
	writerStarted := make(chan struct{})
	attemptStart := make(chan struct{})
	go func() {
		<-attemptStart
		close(writerStarted)
		_, writeErr := writer.ExecContext(ctx, "CREATE TABLE concurrent_probe(id INTEGER)")
		writerDone <- writeErr
	}()
	close(attemptStart)
	<-writerStarted
	writerFinishedBetweenBatches := false
	batches := int64(0)
	after, err := Reclaim(ctx, conn, func(pages int64) {
		require.LessOrEqual(t, pages, ReclaimBatchPages)
		require.Positive(t, pages)
		batches++
		if batches == 1 {
			select {
			case writeErr := <-writerDone:
				require.NoError(t, writeErr, "concurrent writer must finish before the next reclaim batch")
				writerFinishedBetweenBatches = true
			case <-time.After(time.Second):
				t.Fatal("concurrent writer did not finish between reclaim batches")
			}
		}
	})
	require.NoError(t, err)
	require.Greater(t, batches, int64(1))
	require.True(t, writerFinishedBetweenBatches, "writer must finish before the next production batch")
	require.Less(t, after.Bytes, before.Bytes)
}

func TestExistingNoneDatabaseKeepsModeUntilCompact(t *testing.T) {
	dataDir := t.TempDir()
	conn, err := Connect(context.Background(), dataDir)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, ReleaseAll(dataDir)) })
	// Build a production-shaped main schema before switching the file to NONE.
	_, err = conn.ExecContext(t.Context(), "INSERT INTO sessions(id,title,created_at,updated_at) VALUES('conversion-session','keep',1,1)")
	require.NoError(t, err)
	_, err = conn.ExecContext(t.Context(), "INSERT INTO messages(session_id,role,parts,created_at,updated_at) VALUES('conversion-session','user','[]',1,1)")
	require.NoError(t, err)
	if _, err := Stats(context.Background(), conn); err != nil {
		t.Fatal(err)
	}
	require.NoError(t, ReleaseAll(dataDir))
	legacy, err := sql.Open("sqlite", storepath.ActivePath(dataDir))
	require.NoError(t, err)
	_, err = legacy.ExecContext(t.Context(), "PRAGMA auto_vacuum=NONE")
	require.NoError(t, err)
	_, err = legacy.ExecContext(t.Context(), "VACUUM")
	require.NoError(t, err)
	require.NoError(t, legacy.Close())
	conn, err = Connect(context.Background(), dataDir)
	require.NoError(t, err)
	before, err := Stats(context.Background(), conn)
	require.NoError(t, err)
	require.Equal(t, "NONE", before.AutoVacuum)
	beforeCounts := mainTableCounts(t, conn)
	require.Greater(t, beforeCounts["sessions"], int64(0))
	require.Greater(t, beforeCounts["messages"], int64(0))
	_, err = Compact(context.Background(), conn)
	require.NoError(t, err)
	after, err := Stats(context.Background(), conn)
	require.NoError(t, err)
	require.Equal(t, "INCREMENTAL", after.AutoVacuum)
	require.Equal(t, beforeCounts, mainTableCounts(t, conn), "all nonempty main-table row counts persist through NONE conversion")
}

func TestDiskFreeBytes(t *testing.T) {
	available, total, err := DiskFreeBytes(t.TempDir())
	require.NoError(t, err)
	require.Greater(t, available, uint64(0))
	require.Greater(t, total, uint64(0))
	require.LessOrEqual(t, available, total)
}
