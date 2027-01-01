package sessclean

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/PHPCraftdream/rush/internal/app"
	"github.com/PHPCraftdream/rush/internal/serve/cmd/cli/cmdkit"
	"github.com/PHPCraftdream/rush/internal/serve/cmd/cli/cmdtest"
	sessbatch "github.com/PHPCraftdream/rush/internal/serve/cmd/sessions/report/batch"
	"github.com/PHPCraftdream/rush/internal/session"
	sessionservice "github.com/PHPCraftdream/rush/internal/session/service"
	"github.com/PHPCraftdream/rush/internal/session/service/routed"
	sessionhosts "github.com/PHPCraftdream/rush/internal/session/state/sessionhosts"
	"github.com/PHPCraftdream/rush/internal/store/db"
	"github.com/PHPCraftdream/rush/internal/store/db/dbconn"
	"github.com/PHPCraftdream/rush/internal/store/db/storepath"
	"github.com/PHPCraftdream/rush/internal/store/message"
	"github.com/PHPCraftdream/rush/internal/store/treestore"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
)

// gcOwnerWriter is the writer of the database holding owner: its tree's under
// the per_tree default, else shared. The lease lasts until the test ends.
func gcOwnerWriter(t *testing.T, ctx context.Context, sessions any, owner string, shared *sql.DB) *sql.DB {
	t.Helper()
	w, release, err := session.NewBatchStore(shared).Routed(sessions).OwnerWriter(ctx, owner, shared)
	require.NoError(t, err)
	t.Cleanup(release)
	if w == nil {
		return shared
	}
	return w
}

func isolatedGcBatchOwnerEnv(t *testing.T) (a *app.App, shutdownSeed func(), cmd *cobra.Command, setFixtureOwner func(string)) {
	t.Helper()
	tmp := cmdtest.IsolateConfigEnvForTests(t)
	dataDir := filepath.Join(tmp, "gc-jobs-data")
	ctx, cancel := context.WithCancel(context.Background())
	var seeded *app.App
	seedShutdown := false
	fixtureOwner := ""
	setFixtureOwner = func(owner string) { fixtureOwner = owner }
	cmd = NewSessionsGcCmd(func(cmd *cobra.Command) (*app.App, error) {
		jobsAge, err := cmd.Flags().GetString("jobs-older-than")
		require.NoError(t, err)
		t.Logf("GC setup observed --jobs-older-than=%q", jobsAge)
		if seedShutdown {
			// Restore retained fixture rows after ordinary command startup recovery,
			// leaving the command's real RunE and purge implementation untouched.
			// The fixture rows live in the owner's tree database (per_tree default).
			app, err := cmdkit.SetupApp(cmd)
			if err == nil && fixtureOwner != "" {
				dbw := gcOwnerWriter(t, context.Background(), app.Sessions, fixtureOwner, app.DB())
				_, err = dbw.ExecContext(context.Background(), "INSERT INTO batch_nodes SELECT * FROM gc_saved_batch_nodes WHERE owner_session_id=?", fixtureOwner)
				if err == nil {
					_, err = dbw.ExecContext(context.Background(), "DROP TABLE gc_saved_batch_nodes")
				}
			}
			require.NoError(t, err)
			if err == nil {
				count, countErr := session.NewBatchStore(app.DB()).BatchCountJobsOlderThan(context.Background(), 24*time.Hour)
				t.Logf("jobs retention count immediately after command SetupApp: count=%d err=%v", count, countErr)
				var rows []string
				rowsSQL, queryErr := app.DB().QueryContext(context.Background(), `SELECT printf("node=%s state=%s control=%s updated_at=%d notice_selected=%d notice_state=%s delivery=%s wake=%d reacted=%d", node_id, state, control_state, updated_at, notice_selected, notice_state, delivery, wake, reacted) FROM batch_nodes ORDER BY node_id`)
				if queryErr == nil {
					defer rowsSQL.Close()
					for rowsSQL.Next() {
						var row string
						if scanErr := rowsSQL.Scan(&row); scanErr == nil {
							rows = append(rows, row)
						} else {
							t.Logf("command setup row scan error: %v", scanErr)
						}
					}
					t.Logf("all batch rows after command SetupApp: %v; rows_err=%v", rows, rowsSQL.Err())
				} else {
					t.Logf("command setup batch row query error: %v", queryErr)
				}
			}
			return app, err
		}
		return seeded, nil
	})
	ensureRootFlagStandIns(cmd, dataDir)
	cmd.SetContext(ctx)
	for name, value := range map[string]string{"dry-run": "false", "older-than": "7d", "jobs-older-than": "", "max-sessions": "0", "json": "false", "no-reclaim": "false"} {
		require.NoError(t, cmd.Flags().Set(name, value))
	}
	built, err := cmdkit.SetupApp(cmd)
	require.NoError(t, err)
	seeded = built
	var shutdownOnce sync.Once
	shutdownSeed = func() {
		shutdownOnce.Do(func() { seedShutdown = true; built.Shutdown(); _ = db.Release(built.Config().Options.DataDirectory) })
	}
	t.Cleanup(func() { shutdownSeed(); cancel(); waitForSQLiteHandleRelease(t, dataDir) })
	return built, shutdownSeed, cmd, setFixtureOwner
}

func seedGcFinishedBatchOwner(t *testing.T, a *app.App) string {
	t.Helper()
	ctx := context.Background()
	const owner = "gc-batch-finished-owner"
	originCreator, ok := a.Sessions.(sessionservice.OriginCreator)
	require.True(t, ok, "session service must support explicit origins")
	sess, err := originCreator.CreateWithIDAndOrigin(ctx, owner, "gc batch fixture", message.OriginAPIService)
	require.NoError(t, err)
	ownerDB := gcOwnerWriter(t, ctx, a.Sessions, sess.ID, a.DB())
	_, err = ownerDB.ExecContext(ctx, "UPDATE sessions SET created_at=? WHERE id=?", time.Now().Add(-8*24*time.Hour).Unix(), sess.ID)
	require.NoError(t, err)
	hostStore := sessionhosts.NewHostStore(a.DB(), a.Config().Options.DataDirectory, os.Getpid(), "gc-batch-owner-fixture")
	// per_tree: the owner's session and batch rows live in its tree database,
	// so the host row must be reserved there too (batch_nodes host FK).
	hostStore.RouteSessions(session.NewBatchStore(a.DB()).Routed(a.Sessions).TreeWriter)
	t.Cleanup(func() { _ = hostStore.Close(context.Background()) })
	host, err := hostStore.EnsureHost(ctx)
	require.NoError(t, err)
	_, err = session.NewBatchStore(ownerDB).Reserve(ctx, session.BatchReservation{Owner: sess.ID, Host: host, RunnerID: "batch-read-runner", ToolCallID: "batch-read-call", InputHash: "batch-read-hash", Sequence: 1, Root: session.BatchReservationNode{Values: db.ReserveBatchNodeParams{Kind: "batch", Mode: sql.NullString{String: "parallel", Valid: true}, State: "pending", ControlState: "none"}, Children: []session.BatchReservationNode{{Values: db.ReserveBatchNodeParams{Kind: "task", TaskKind: sql.NullString{String: "test", Valid: true}, State: "pending", ControlState: "none"}}}}})
	require.NoError(t, err)
	_, err = ownerDB.ExecContext(ctx, "UPDATE batch_nodes SET state='completed', outcome_state='completed', outcome_code='ok', updated_at=? WHERE owner_session_id=?", time.Now().Add(-30*24*time.Hour).Unix(), sess.ID)
	require.NoError(t, err)
	_, err = ownerDB.ExecContext(ctx, "UPDATE batch_nodes SET notice_selected=1, notice_kind='root', notice_state='completed', notice_cause='', notice_sequence=1, notice_ordinal=0, delivery='void', wake=0, reacted=1 WHERE node_id=root_id AND owner_session_id=?", sess.ID)
	require.NoError(t, err)
	_, err = ownerDB.ExecContext(ctx, "UPDATE sessions SET message_count=1 WHERE id=?", sess.ID)
	require.NoError(t, err)
	require.NoError(t, hostStore.Close(context.Background()))
	return sess.ID
}

func runGcBatchOwnerCommand(t *testing.T, cmd *cobra.Command, args ...string) (string, string) {
	t.Helper()
	for name, value := range map[string]string{"dry-run": "false", "older-than": "7d", "jobs-older-than": "", "max-sessions": "0", "json": "false", "no-reclaim": "false"} {
		require.NoError(t, cmd.Flags().Set(name, value))
	}
	for i := 0; i < len(args); i += 2 {
		require.NoError(t, cmd.Flags().Set(args[i], args[i+1]))
	}
	var runErr error
	stdout, stderr := cmdtest.CaptureStdoutAndStderr(t, func() { runErr = cmd.RunE(cmd, nil) })
	require.NoError(t, runErr)
	return stdout, stderr
}

func TestGCReportsKeptAfterOldEmptyRowChanges(t *testing.T) {
	// Fails if the guard's message-count check is omitted after a real history insert.
	for _, layout := range []string{"shared", "per_tree"} {
		t.Run(layout, func(t *testing.T) {
			seed, _, _, _ := isolatedGcBatchOwnerEnv(t)
			require.Equal(t, "per_tree", seed.Config().Options.Store.EffectiveLayout(), "fixture must use the configured per-tree default")
			const id = "gc-empty-rechecked-history"
			sharedSessions := seed.Sessions
			if layout == "shared" {
				sharedSessions = sessionservice.NewService(db.New(seed.DB()), seed.DB())
			}
			sess, err := sharedSessions.CreateWithID(context.Background(), id, "GC history fixture")
			require.NoError(t, err)
			ownerDB := gcOwnerWriter(t, context.Background(), seed.Sessions, id, seed.DB())
			if layout == "shared" {
				require.Same(t, seed.DB(), ownerDB, "shared session must be routed to the shared database")
			} else {
				require.NotSame(t, seed.DB(), ownerDB, "per-tree session must be routed to its tree database")
			}
			_, err = ownerDB.ExecContext(context.Background(), `UPDATE sessions SET created_at = ?, message_count = 0 WHERE id = ?`, time.Now().Add(-8*24*time.Hour).Unix(), id)
			require.NoError(t, err)
			old, err := seed.Sessions.Get(context.Background(), id)
			require.NoError(t, err)
			reason := classifyForGC(old, 8*24*time.Hour, map[string]struct{}{id: {}}, 7*24*time.Hour)
			require.Equal(t, "empty session older than threshold", reason)
			_, err = message.NewService(db.New(ownerDB)).Create(context.Background(), id, message.CreateMessageParams{Role: message.User})
			require.NoError(t, err)
			_, err = deleteOldEmptyCandidate(context.Background(), seed, sessbatch.GcItem{ID: id, Title: sess.Title, Reason: reason}, time.Now(), 7*24*time.Hour)
			require.ErrorIs(t, err, errOldEmptyGCChanged)
			var actualMessages int
			require.NoError(t, ownerDB.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM messages WHERE session_id = ?`, id).Scan(&actualMessages))
			require.Equal(t, 1, actualMessages, "message history survives recheck refusal")
		})
	}
}

func TestGcJobsOnlyDeletionRunsStoreReclaim(t *testing.T) {
	// REVERT CHECK: dropping batchAffectedTotal from the production reclaim gate
	// leaves this batch-row-only fixture's main database file at its old size.
	a, shutdownSeed, cmd, setFixtureOwner := isolatedGcBatchOwnerEnv(t)
	owner := seedGcFinishedBatchOwner(t, a)
	setFixtureOwner(owner)
	// Retain the session, but make its completed batch rows old enough for jobs-only retention.
	// Keep the API-service owner out of session GC while retention removes only its batch rows.
	ownerDB := gcOwnerWriter(t, context.Background(), a.Sessions, owner, a.DB())
	_, err := ownerDB.ExecContext(context.Background(), "UPDATE sessions SET created_at=?, message_count=1, origin=? WHERE id=?", time.Now().Unix(), string(message.OriginAPIService), owner)
	require.NoError(t, err)
	_, err = ownerDB.ExecContext(context.Background(), "UPDATE batch_nodes SET state='completed', outcome_state='completed', outcome_code='ok', updated_at=? WHERE owner_session_id=?", time.Now().Add(-30*24*time.Hour).Unix(), owner)
	require.NoError(t, err)
	_, err = ownerDB.ExecContext(context.Background(), "UPDATE batch_nodes SET notice_selected=1, notice_kind='root', notice_state='completed', notice_cause='', notice_sequence=1, notice_ordinal=0, delivery='void', wake=0, reacted=1 WHERE node_id=root_id AND owner_session_id=?", owner)
	require.NoError(t, err)
	_, err = ownerDB.ExecContext(context.Background(), "CREATE TABLE gc_saved_batch_nodes AS SELECT * FROM batch_nodes WHERE owner_session_id=?", owner)
	require.NoError(t, err)
	_, err = a.DB().ExecContext(context.Background(), "CREATE TABLE gc_jobs_reclaim_bloat(id INTEGER PRIMARY KEY, payload BLOB)")
	require.NoError(t, err)
	payload := make([]byte, 64*1024)
	for range 128 {
		_, err = a.DB().ExecContext(context.Background(), "INSERT INTO gc_jobs_reclaim_bloat(payload) VALUES (?)", payload)
		require.NoError(t, err)
	}
	_, err = a.DB().ExecContext(context.Background(), "DROP TABLE gc_jobs_reclaim_bloat")
	require.NoError(t, err)
	require.NoError(t, dbconn.CheckpointTruncate(context.Background(), a.DB()))
	before, err := dbconn.Stats(context.Background(), a.DB())
	require.NoError(t, err)
	t.Logf("main DB before GC: mode=%s page_size=%d page_count=%d freelist=%d bytes=%d WAL=%d", before.AutoVacuum, before.PageSize, before.PageCount, before.FreelistCount, before.Bytes, before.WALBytes)
	require.True(t, dbconn.ReclaimThresholdExceeded(before), "seed database must cross reclaim threshold before GC")
	require.Positive(t, before.FreelistCount, "seed database must have reclaimable freelist pages before GC")
	var batchRowsBefore int
	require.NoError(t, ownerDB.QueryRowContext(context.Background(), "SELECT count(*) FROM batch_nodes WHERE owner_session_id=?", owner).Scan(&batchRowsBefore))
	require.Positive(t, batchRowsBefore)
	var rootDiagnostic string
	require.NoError(t, ownerDB.QueryRowContext(context.Background(), `SELECT printf("state=%s outcome=%s notice_selected=%d notice_state=%s delivery=%s wake=%d reacted=%d updated_at=%d", state, outcome_state, notice_selected, notice_state, delivery, wake, reacted, updated_at) FROM batch_nodes WHERE node_id=root_id AND owner_session_id=?`, owner).Scan(&rootDiagnostic))
	t.Logf("fixture root before GC: %s", rootDiagnostic)
	// Mirror the production retention fan-out (shared store + every tree,
	// report/batch.GcBatchRetention): BatchCountJobsOlderThan deliberately
	// stays on the shared store, so the tree part is counted separately.
	countJobs := func(shared *sql.DB, sessions any) int64 {
		total, err := session.NewBatchStore(shared).BatchCountJobsOlderThan(context.Background(), 24*time.Hour)
		require.NoError(t, err)
		n, err := routed.PurgeEachTree(context.Background(), sessions, func(bs *session.BatchStore) (int64, error) {
			return bs.BatchCountJobsOlderThan(context.Background(), 24*time.Hour)
		})
		require.NoError(t, err)
		return total + n
	}
	jobCount := countJobs(a.DB(), a.Sessions)
	require.Positive(t, jobCount, "retention SQL must select at least one fixture node before GC")
	var beforeRows []string
	rows, err := ownerDB.QueryContext(context.Background(), `SELECT printf("node=%s root=%s kind=%s state=%s control=%s updated_at=%d outcome=%s/%s notice_selected=%d notice=%s/%s cause=%s sequence=%d ordinal=%d delivery=%s wake=%d reacted=%d", node_id, root_id, kind, state, control_state, updated_at, outcome_state, outcome_code, notice_selected, notice_kind, notice_state, notice_cause, notice_sequence, notice_ordinal, delivery, wake, reacted) FROM batch_nodes WHERE owner_session_id=? ORDER BY node_id`, owner)
	require.NoError(t, err)
	defer rows.Close()
	for rows.Next() {
		var row string
		require.NoError(t, rows.Scan(&row))
		beforeRows = append(beforeRows, row)
	}
	require.NoError(t, rows.Err())
	t.Logf("jobs retention count immediately before shutdown: %d; owner batch rows: %v", jobCount, beforeRows)
	dataDir := a.Config().Options.DataDirectory
	fileBefore, err := os.Stat(storepath.ActivePath(dataDir))
	require.NoError(t, err)
	fileBeforeSize := fileBefore.Size()
	commandDataDir, err := cmd.Flags().GetString("data-dir")
	require.NoError(t, err)
	require.Equal(t, dataDir, commandDataDir, "GC command must target the seeded data directory")
	shutdownSeed()
	conn, err := db.Connect(context.Background(), dataDir)
	require.NoError(t, err)
	// The owner's rows live in its tree database; open the router the seed
	// app used so post-shutdown reads see them.
	trees := treestore.OpenForLayout(context.Background(), dataDir, "per_tree")
	t.Cleanup(func() { _ = trees.Close() })
	connOwner := gcOwnerWriter(t, context.Background(), routed.Trees{Store: trees}, owner, conn)
	jobCountAfterShutdown := countJobs(conn, routed.Trees{Store: trees})
	var postShutdownRows []string
	rows, err = connOwner.QueryContext(context.Background(), `SELECT printf("node=%s root=%s kind=%s state=%s control=%s updated_at=%d outcome=%s/%s notice_selected=%d notice=%s/%s cause=%s sequence=%d ordinal=%d delivery=%s wake=%d reacted=%d", node_id, root_id, kind, state, control_state, updated_at, outcome_state, outcome_code, notice_selected, notice_kind, notice_state, notice_cause, notice_sequence, notice_ordinal, delivery, wake, reacted) FROM batch_nodes WHERE owner_session_id=? ORDER BY node_id`, owner)
	require.NoError(t, err)
	defer rows.Close()
	for rows.Next() {
		var row string
		require.NoError(t, rows.Scan(&row))
		postShutdownRows = append(postShutdownRows, row)
	}
	require.NoError(t, rows.Err())
	t.Logf("jobs retention count after shutdown before RunE: %d; owner batch rows: %v", jobCountAfterShutdown, postShutdownRows)
	require.Positive(t, jobCountAfterShutdown, "jobs retention must still select rows after seed shutdown")
	require.NoError(t, db.ReleaseConn(conn))
	stdout, stderr := runGcBatchOwnerCommand(t, cmd, "jobs-older-than", "24h", "json", "true")
	t.Logf("GC stdout (JSON includes actual BatchPurgeJobsOlderThan count): %s", stdout)
	t.Logf("GC stderr: %s", stderr)
	require.Regexp(t, `"kind":"batch_retention","dry_run":false,"older_than":"24h","batch_nodes":[1-9][0-9]*`, stdout, "real command RunE must pass jobs retention and report the purge return count")
	require.Regexp(t, `(?s)(reclaiming [0-9]+ free pages|reclaim skipped:|nothing to reclaim)`, stderr, "GC output must report whether reclaim ran or was skipped")
	conn, err = db.Connect(context.Background(), dataDir)
	require.NoError(t, err)
	defer db.ReleaseConn(conn)
	after, err := dbconn.Stats(context.Background(), conn)
	require.NoError(t, err)
	fileAfter, err := os.Stat(storepath.ActivePath(dataDir))
	require.NoError(t, err)
	t.Logf("main DB after GC: mode=%s page_size=%d page_count=%d freelist=%d bytes=%d WAL=%d file_size=%d (before file_size=%d)", after.AutoVacuum, after.PageSize, after.PageCount, after.FreelistCount, after.Bytes, after.WALBytes, fileAfter.Size(), fileBeforeSize)
	require.Less(t, fileAfter.Size(), fileBefore.Size(), "batch-row-only deletion must shrink the production main database file")
	require.Less(t, after.Bytes, before.Bytes)
	require.NotEmpty(t, stdout)
	// The GC command's shutdown closed the pool the pre-run tree lease handed
	// out; open a fresh shared handle and router for the post-run reads.
	treesAfter := treestore.OpenForLayout(context.Background(), dataDir, "per_tree")
	t.Cleanup(func() { _ = treesAfter.Close() })
	connOwner = gcOwnerWriter(t, context.Background(), routed.Trees{Store: treesAfter}, owner, conn)
	var batchRowsAfter int
	require.NoError(t, connOwner.QueryRowContext(t.Context(), "SELECT count(*) FROM batch_nodes WHERE owner_session_id=?", owner).Scan(&batchRowsAfter))
	require.Zero(t, batchRowsAfter, "finished batch rows must be deleted")
	var sessions int
	require.NoError(t, connOwner.QueryRowContext(t.Context(), "SELECT count(*) FROM sessions WHERE id=?", owner).Scan(&sessions))
	require.Equal(t, 1, sessions)
}

var (
	_ = sql.ErrNoRows
	_ sync.Once
)

// Fails if parseDurationDays multiplies without a bound: 213504d wrapped to 25
// minutes and purged fresh work.
func TestParseDurationDaysRefusesAnOverflow(t *testing.T) {
	_, err := parseDurationDays("213504d")
	require.ErrorContains(t, err, "too long")
	age, err := parseDurationDays("36500d")
	require.NoError(t, err)
	require.Equal(t, 36500*24*time.Hour, age)
}

// BREAKING EDIT: removing the pre-multiplication positive-day guard revives wrapped cutoffs.
func TestGcJobsOlderThanRejectsInvalidDayBoundsBeforeSetup(t *testing.T) {
	for _, tt := range []struct {
		age    string
		reason string
	}{
		{age: "-213503d", reason: "must be positive"},
		{age: "-1d", reason: "must be positive"},
		{age: "0d", reason: "must be positive"},
		{age: "106752d", reason: "too long"},
		{age: "213504d", reason: "too long"},
	} {
		t.Run(tt.age, func(t *testing.T) {
			setupCalls := 0
			cmd := NewSessionsGcCmd(func(*cobra.Command) (*app.App, error) {
				setupCalls++
				return nil, errors.New("setup called")
			})
			require.NoError(t, cmd.Flags().Set("jobs-older-than", tt.age))

			err := cmd.RunE(cmd, nil)
			require.Error(t, err)
			collapsed := strings.Join(strings.Fields(err.Error()), " ")
			require.Contains(t, collapsed, "--jobs-older-than:")
			require.Contains(t, collapsed, tt.reason)
			require.Zero(t, setupCalls, "invalid age must be rejected before app/database setup")
		})
	}
}

// BREAKING EDIT: compare the upper bound with >= instead of >.
func TestGcJobsOlderThanAcceptsLargestWholeDayDuration(t *testing.T) {
	setupErr := errors.New("setup called")
	setupCalls := 0
	cmd := NewSessionsGcCmd(func(*cobra.Command) (*app.App, error) {
		setupCalls++
		return nil, setupErr
	})
	require.NoError(t, cmd.Flags().Set("jobs-older-than", "106751d"))

	err := cmd.RunE(cmd, nil)
	require.ErrorIs(t, err, setupErr)
	require.Equal(t, 1, setupCalls, "largest in-range age must pass validation and reach setup")
}
