package sesslocks

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/PHPCraftdream/rush/internal/app"
	"github.com/PHPCraftdream/rush/internal/serve/cmd/cli/cmdkit"
	cliout "github.com/PHPCraftdream/rush/internal/serve/cmd/cli/cmdkit/out"
	"github.com/PHPCraftdream/rush/internal/serve/cmd/cli/cmdtest"
	"github.com/PHPCraftdream/rush/internal/serve/cmd/sessions/sesskit"
	"github.com/PHPCraftdream/rush/internal/session/proc/sessionlock"
	session "github.com/PHPCraftdream/rush/internal/session/service"
	"github.com/PHPCraftdream/rush/internal/store/db/dbconn"
	"github.com/PHPCraftdream/rush/internal/store/db/storepath"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
)

func TestExpireDryRunRunEAndYesDeletionParity(t *testing.T) {
	a, ctx := expireTestApp(t, "expire-command-parity")
	now := time.Now().UTC().Truncate(time.Second)
	old := now.Add(-60 * 24 * time.Hour).Unix()
	recent := now.Add(-24 * time.Hour).Unix()
	_, err := a.DB().ExecContext(ctx, `INSERT INTO sessions(id,title,parent_session_id,updated_at,created_at) VALUES
		('parity-parent','parent',NULL,?,?),('parity-active-child','active','parity-parent',?,?),
		('parity-batch-owner','batch owner',NULL,?,?),('parity-batch-child','batch child',NULL,?,?),
		('parity-finished','finished',NULL,?,?),('parity-recent','recent',NULL,?,?),
		('parity-wake','wake',NULL,?,?),('parity-locked','locked',NULL,?,?)`, old, old, recent, old, old, old, old, old, old, old, recent, old, old, old, old, old)
	require.NoError(t, err)
	_, err = a.DB().ExecContext(ctx, `INSERT INTO batch_nodes(node_id,root_id,owner_session_id,host_id,ordinal,kind,tool_call_id,input_hash,mode,state,created_at,updated_at,child_session_id) VALUES('parity-batch-node','parity-batch-node','parity-batch-owner','test-host',0,'batch','call','hash','parallel','completed',?,?,'parity-batch-child')`, old, old)
	require.NoError(t, err)
	_, err = a.DB().ExecContext(ctx, `INSERT INTO wake_schedules(id,owner_session_id,kind,message,next_run_at,state,created_at,updated_at) VALUES('parity-queued-wake','parity-wake','once','wake',?,'active',?,?)`, old, old, old)
	require.NoError(t, err)
	locked, err := sessionlock.TryAcquireSessionLock(a.Config().Options.DataDirectory, "parity-locked")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, locked.Release()) })
	cwd, err := os.Getwd()
	require.NoError(t, err)
	build := func(dryRun bool) *cobra.Command {
		cmd := NewSessionsExpireCmd()
		ensureRootFlagStandIns(cmd, a.Config().Options.DataDirectory)
		cmd.Flags().String("cwd", "", "")
		_ = cmd.Flags().Set("cwd", cwd)
		_ = cmd.Flags().Set("age", "30d")
		if dryRun {
			_ = cmd.Flags().Set("dry-run", "true")
		} else {
			_ = cmd.Flags().Set("yes", "true")
		}
		cmd.SetContext(ctx)
		return cmd
	}
	capture := func(cmd *cobra.Command) string {
		return cmdtest.CaptureStderr(t, func() { require.NoError(t, cmd.Execute()) })
	}
	dryOutput := capture(build(true))
	deleteOutput := capture(build(false))
	for _, root := range []string{"parity-parent", "parity-recent", "parity-wake", "parity-locked"} {
		var count int
		require.NoError(t, a.DB().QueryRowContext(ctx, "SELECT COUNT(*) FROM sessions WHERE id=?", root).Scan(&count))
		require.Equal(t, 1, count, "%s must survive", root)
	}
	dryRoots := expireReportedRootHashes(dryOutput, "would expire")
	deleteRoots := expireReportedRootHashes(deleteOutput, "expire")
	var deletedRoots []string
	for _, root := range []string{"parity-batch-owner", "parity-finished"} {
		var count int
		require.NoError(t, a.DB().QueryRowContext(ctx, "SELECT COUNT(*) FROM sessions WHERE id=?", root).Scan(&count))
		require.Zero(t, count, "%s must be deleted", root)
		deletedRoots = append(deletedRoots, cliout.Short(session.HashID(root)))
	}
	require.ElementsMatch(t, dryRoots, deleteRoots, "actual dry-run and --yes candidate output must have exact root parity")
	require.ElementsMatch(t, deletedRoots, deleteRoots, "--yes reported roots must exactly equal roots confirmed deleted in the database")
	var childCount int
	require.NoError(t, a.DB().QueryRowContext(ctx, "SELECT COUNT(*) FROM sessions WHERE id='parity-batch-child'").Scan(&childCount))
	require.Zero(t, childCount, "batch-owned child outside parent chain is deleted with owner")
}

// expireTreeCount is the shared single-scalar COUNT probe of the expire suite.
func expireTreeCount(t *testing.T, ctx context.Context, a *app.App, query string) int {
	t.Helper()
	var n int
	require.NoError(t, a.DB().QueryRowContext(ctx, query).Scan(&n))
	return n
}

func expireReportedRootHashes(output, action string) []string {
	var roots []string
	for _, line := range strings.Split(output, "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 3 && strings.Join(fields[:2], " ") == action && fields[2] == "tree" && len(fields) >= 4 {
			roots = append(roots, fields[3])
		} else if len(fields) >= 3 && fields[0] == action && fields[1] == "tree" {
			roots = append(roots, fields[2])
		}
	}
	return roots
}

func TestExpireProbeBusySkipsWholeTree(t *testing.T) {
	a, ctx := expireTestApp(t, "expire-probe-busy")
	old := time.Now().Add(-60 * 24 * time.Hour).Unix()
	_, err := a.DB().ExecContext(ctx, "INSERT INTO sessions(id,title,parent_session_id,updated_at,created_at) VALUES('probe-root','root',NULL,?,?),('probe-child','child','probe-root',?,?)", old, old, old, old)
	require.NoError(t, err)
	var locked *sessionlock.SessionLock
	expireBeforeProbeTestHook = func() error {
		var e error
		locked, e = sessionlock.TryAcquireSessionLock(a.Config().Options.DataDirectory, "probe-child")
		return e
	}
	t.Cleanup(func() {
		expireBeforeProbeTestHook = nil
		if locked != nil {
			_ = locked.Release()
		}
	})
	output := cmdtest.CaptureStderr(t, func() { require.NoError(t, expireApp(ctx, a, 30*24*time.Hour, time.Now(), "", 0, false, true)) })
	require.Contains(t, output, "session lock unavailable", "delete-mode busy probe must report the reason to stderr")
	require.Equal(t, 2, expireTreeCount(t, ctx, a, "SELECT COUNT(*) FROM sessions WHERE id IN ('probe-root','probe-child')"), "busy probe must leave every tree row intact")
}

func TestExpireHoldsSharedProbesThroughCommit(t *testing.T) {
	a, ctx := expireTestApp(t, "expire-probe-held")
	old := time.Now().Add(-60 * 24 * time.Hour).Unix()
	_, err := a.DB().ExecContext(ctx, "INSERT INTO sessions(id,title,parent_session_id,updated_at,created_at) VALUES('held-root','root',NULL,?,?),('held-child','child','held-root',?,?)", old, old, old, old)
	require.NoError(t, err)
	var acquireErr error
	expireGuardTestHook = func(context.Context, *sql.Tx) error {
		_, acquireErr = sessionlock.TryAcquireSessionLock(a.Config().Options.DataDirectory, "held-child")
		return nil
	}
	t.Cleanup(func() { expireGuardTestHook = nil })
	require.NoError(t, expireApp(ctx, a, 30*24*time.Hour, time.Now(), "", 0, false, true))
	var busy *sessionlock.SessionLockBusyError
	require.ErrorAs(t, acquireErr, &busy, "exclusive acquire must fail while shared probes span transaction")
	require.Zero(t, expireTreeCount(t, ctx, a, "SELECT COUNT(*) FROM sessions WHERE id IN ('held-root','held-child')"))
}

func TestExpirePreviewAbsentLockProbeDoesNotCreateDirectory(t *testing.T) {
	dataDir := filepath.Join(t.TempDir(), "missing-data")
	probe, err := tryExpirePreviewLockProbe(dataDir, "absent-session")
	require.NoError(t, err)
	require.Nil(t, probe)
	_, err = os.Stat(filepath.Join(dataDir, "locks"))
	require.ErrorIs(t, err, os.ErrNotExist)
}

func TestExpirePreviewKernelProbeOverridesStaleLockMetadata(t *testing.T) {
	a, ctx := expireTestApp(t, "expire-stale-lock-preview")
	old := time.Now().Add(-60 * 24 * time.Hour).Unix()
	_, err := a.DB().ExecContext(ctx, "INSERT INTO sessions(id,title,updated_at,created_at) VALUES('stale-lock-root','old',?,?)", old, old)
	require.NoError(t, err)
	lock, err := sessionlock.TryAcquireSessionLock(a.Config().Options.DataDirectory, "stale-lock-root")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, lock.Release()) })
	lockPath := sessionlock.SessionLockPath(a.Config().Options.DataDirectory, "stale-lock-root")
	require.NoError(t, os.Chtimes(lockPath, time.Now().Add(-2*time.Hour), time.Now().Add(-2*time.Hour)))
	cwd, err := os.Getwd()
	require.NoError(t, err)
	cmd := NewSessionsExpireCmd()
	ensureRootFlagStandIns(cmd, a.Config().Options.DataDirectory)
	cmd.Flags().String("cwd", "", "")
	require.NoError(t, cmd.Flags().Set("cwd", cwd))
	require.NoError(t, cmd.Flags().Set("age", "30d"))
	require.NoError(t, cmd.Flags().Set("dry-run", "true"))
	cmd.SetContext(ctx)
	output := cmdtest.CaptureStderr(t, func() { require.NoError(t, cmd.Execute()) })
	require.NotContains(t, output, "would expire", "an existing exclusive OS lock must keep the candidate even when its heartbeat and PID heuristic look stale")
}

func TestExpirePreviewIncludesOldLockActivityInCutoff(t *testing.T) {
	a, ctx := expireTestApp(t, "expire-stale-lock-activity")
	old := time.Now().Add(-60 * 24 * time.Hour).Unix()
	_, err := a.DB().ExecContext(ctx, "INSERT INTO sessions(id,title,updated_at,created_at) VALUES('stale-lock-activity','old',?,?)", old, old)
	require.NoError(t, err)
	lockPath := sessionlock.SessionLockPath(a.Config().Options.DataDirectory, "stale-lock-activity")
	require.NoError(t, os.MkdirAll(filepath.Dir(lockPath), 0o755))
	require.NoError(t, os.WriteFile(lockPath, []byte(""), 0o600))
	lockTime := time.Now().Add(-10 * 24 * time.Hour).Truncate(time.Second)
	require.NoError(t, os.Chtimes(lockPath, lockTime, lockTime))
	candidates, err := discoverExpireCandidates(ctx, a.DB(), a.Config().Options.DataDirectory, 30*24*time.Hour, time.Now())
	require.NoError(t, err)
	require.Empty(t, candidates, "free but recent lock-file activity must be included in the expiration cutoff")
}

func TestExpirePreviewKeepsReasonWhenReadOnlyProbeFails(t *testing.T) {
	a, ctx := expireTestApp(t, "expire-lock-preview-error")
	old := time.Now().Add(-60 * 24 * time.Hour).Unix()
	_, err := a.DB().ExecContext(ctx, "INSERT INTO sessions(id,title,updated_at,created_at) VALUES('probe-error-root','old',?,?)", old, old)
	require.NoError(t, err)
	expireReadOnlyProbeTestHook = func(string, string) error { return fmt.Errorf("injected read-only probe failure") }
	t.Cleanup(func() { expireReadOnlyProbeTestHook = nil })
	cwd, err := os.Getwd()
	require.NoError(t, err)
	cmd := NewSessionsExpireCmd()
	ensureRootFlagStandIns(cmd, a.Config().Options.DataDirectory)
	cmd.Flags().String("cwd", "", "")
	require.NoError(t, cmd.Flags().Set("cwd", cwd))
	require.NoError(t, cmd.Flags().Set("age", "30d"))
	require.NoError(t, cmd.Flags().Set("dry-run", "true"))
	cmd.SetContext(ctx)
	output := cmdtest.CaptureStderr(t, func() { require.NoError(t, cmd.Execute()) })
	require.Contains(t, output, "session lock probe unavailable")
	require.Contains(t, output, "injected read-only probe failure")
	require.NotContains(t, output, "would expire")
}

func TestExpireDryRunReadOnlyRejectsWrites(t *testing.T) {
	a, ctx := expireTestApp(t, "expire-readonly")
	old := time.Now().Add(-60 * 24 * time.Hour).Unix()
	_, err := a.DB().ExecContext(ctx, "INSERT INTO sessions(id,title,updated_at,created_at) VALUES('readonly-root','old',?,?)", old, old)
	require.NoError(t, err)
	dataDir := a.Config().Options.DataDirectory
	cwd, err := os.Getwd()
	require.NoError(t, err)
	cmd := NewSessionsExpireCmd()
	ensureRootFlagStandIns(cmd, dataDir)
	if cmd.Flags().Lookup("cwd") == nil {
		cmd.Flags().String("cwd", "", "")
	}
	require.NoError(t, cmd.Flags().Set("cwd", cwd))
	require.NoError(t, cmd.Flags().Set("dry-run", "true"))
	require.NoError(t, cmd.Flags().Set("age", "30d"))
	cmd.SetContext(ctx)
	cmd.SetErr(io.Discard)
	before := storepath.ActivePath(dataDir)
	infoBefore, err := os.Stat(before)
	require.NoError(t, err)
	contents, err := os.ReadFile(before)
	require.NoError(t, err)
	beforeHash := sha256.Sum256(contents)
	beforeMtime := infoBefore.ModTime()
	walPath := before + "-wal"
	walInfoBefore, walErr := os.Stat(walPath)
	var walHashBefore [32]byte
	if walErr == nil {
		walBytes, readErr := os.ReadFile(walPath)
		require.NoError(t, readErr)
		walHashBefore = sha256.Sum256(walBytes)
	}
	lockDir := filepath.Join(dataDir, "locks")
	require.NoError(t, os.MkdirAll(lockDir, 0o755))
	sentinel := filepath.Join(lockDir, "sentinel.keep")
	require.NoError(t, os.WriteFile(sentinel, []byte("unchanged"), 0o600))
	lockEntriesBefore, err := os.ReadDir(lockDir)
	require.NoError(t, err)
	candidateLockPath := sessionlock.SessionLockPath(dataDir, "readonly-root")
	_, err = os.Stat(candidateLockPath)
	require.True(t, os.IsNotExist(err), "candidate lock should not exist before preview")
	require.NoError(t, cmd.Execute(), "actual command RunE uses a mode=ro/query_only connection")
	infoAfter, err := os.Stat(before)
	require.NoError(t, err)
	require.Equal(t, infoBefore.Size(), infoAfter.Size(), "dry-run must not change the session store file")
	require.Equal(t, beforeMtime, infoAfter.ModTime(), "dry-run must not change store mtime")
	afterBytes, err := os.ReadFile(before)
	require.NoError(t, err)
	require.Equal(t, beforeHash, sha256.Sum256(afterBytes), "dry-run must not change store bytes")
	walInfoAfter, walErrAfter := os.Stat(walPath)
	if walErr == nil {
		require.NoError(t, walErrAfter)
		require.Equal(t, walInfoBefore.Size(), walInfoAfter.Size(), "dry-run must not change WAL size")
		require.Equal(t, walInfoBefore.ModTime(), walInfoAfter.ModTime(), "dry-run must not change WAL mtime")
		afterWAL, readErr := os.ReadFile(walPath)
		require.NoError(t, readErr)
		require.Equal(t, walHashBefore, sha256.Sum256(afterWAL), "dry-run must not change WAL bytes")
	} else {
		require.True(t, os.IsNotExist(walErr))
		require.True(t, os.IsNotExist(walErrAfter), "dry-run must not create a WAL")
	}
	lockEntriesAfter, err := os.ReadDir(lockDir)
	require.NoError(t, err)
	require.Len(t, lockEntriesAfter, len(lockEntriesBefore), "dry-run must not add or remove lock-directory entries")
	for i, entry := range lockEntriesBefore {
		require.Equal(t, entry.Name(), lockEntriesAfter[i].Name())
	}
	sentinelBytes, err := os.ReadFile(sentinel)
	require.NoError(t, err)
	require.Equal(t, "unchanged", string(sentinelBytes), "dry-run must not change lock-directory contents")
	_, err = os.Stat(candidateLockPath)
	require.True(t, os.IsNotExist(err), "read-only preview must not create the candidate lock file")
	require.Equal(t, 1, expireTreeCount(t, ctx, a, "SELECT COUNT(*) FROM sessions WHERE id='readonly-root'"), "actual dry-run command must preserve the candidate row")
}

func TestExpireWorkReferenceClassificationIsExhaustive(t *testing.T) {
	a, ctx := expireTestApp(t, "expire-classification")
	tables, err := DiscoverSessionReferenceTables(ctx, a.DB())
	require.NoError(t, err)
	require.NotEmpty(t, tables)
	workPredicates := map[string]string{
		"session_agent_finalizations":              "phase IN ('executing','waiting_work','composing')",
		"session_agent_finalization_tickets":       "released=0",
		"session_agent_finalization_continuations": "consumed=0",
		"pending_injects":                          "1=1",
		"orphan_call_outbox":                       "status IN ('pending','processing')",
		"session_run_queue":                        "status IN ('pending','leased')",
		"queue_tasks":                              "status IN ('pending','running')",
		"batch_control_requests":                   "status='pending'",
		"wake_schedules":                           "state='active'",
		"session_notices":                          "delivery='pending' OR (wake=1 AND reacted=0 AND delivery!='void') OR reacted_failed=1",
		"batch_nodes":                              "state IN ('pending','starting','running','cancelling') OR notice_pending>0 OR notice_active>0 OR (notice_selected=1 AND delivery='pending') OR (notice_selected=1 AND wake=1 AND reacted=0 AND delivery!='void') OR reacted_failed=1 OR control_state='pending' OR control_pending=1",
		"session_drivers":                          "1=1",
		"web_queue_items":                          "state IN ('pending','leased','executing','uncertain')",
	}
	for table, refs := range tables {
		require.NotEmpty(t, refs, "discovered session-reference table %s must list reference columns", table)
		_, explicit := sessionRefClasses[table]
		require.True(t, explicit, "session-reference table %s missing from the classification mapping", table)
		classification, err := classifySessionRefTable(table)
		require.NoError(t, err)
		if classification.class == "HISTORY" {
			require.Empty(t, classification.active, "history table %s must not have an active predicate", table)
		} else {
			require.Equal(t, "WORK", classification.class, "session-reference table %s must be WORK or HISTORY", table)
			require.Contains(t, workPredicates, table, "work table %s must have an expected active predicate", table)
			require.Equal(t, workPredicates[table], classification.active, table)
		}
	}
	for table := range workPredicates {
		require.Contains(t, tables, table, "work table %s must be discovered from schema", table)
	}
	_, err = classifySessionRefTable("future_session_reference_table")
	require.ErrorContains(t, err, "no expiry classification")
}

func TestExpireFinalizationWorkStatesBlockAndSettledRowsAllow(t *testing.T) {
	a, ctx := expireTestApp(t, "expire-finalization-work")
	old := time.Now().Add(-60 * 24 * time.Hour).Unix()
	_, err := a.DB().ExecContext(ctx, "INSERT INTO sessions(id,title,created_at,updated_at) VALUES('finalization-work','old',?,?)", old, old)
	require.NoError(t, err)
	_, err = a.DB().ExecContext(ctx, `INSERT INTO session_agent_finalizations(session_id,logical_call_id,generation,phase) VALUES('finalization-work','call',1,'executing')`)
	require.NoError(t, err)
	assertWork := func(want bool) {
		t.Helper()
		count, err := countSessionWorkReferences(ctx, a.DB(), "finalization-work")
		require.NoError(t, err)
		require.Equal(t, want, count > 0)
	}
	assertWork(true)
	_, err = a.DB().ExecContext(ctx, "UPDATE session_agent_finalizations SET phase='accepted' WHERE session_id='finalization-work'")
	require.NoError(t, err)
	_, err = a.DB().ExecContext(ctx, `INSERT INTO session_agent_finalization_tickets(session_id,logical_call_id,generation,ticket_id,released) VALUES('finalization-work','call',1,'ticket',0)`)
	require.NoError(t, err)
	assertWork(true)
	_, err = a.DB().ExecContext(ctx, "UPDATE session_agent_finalization_tickets SET released=1 WHERE session_id='finalization-work'")
	require.NoError(t, err)
	_, err = a.DB().ExecContext(ctx, `INSERT INTO session_agent_finalization_continuations(row_id,session_id,logical_call_id,payload_hash,identities,ancestry,consumed) VALUES('continuation','finalization-work','call','hash','[]','[]',0)`)
	require.NoError(t, err)
	assertWork(true)
	_, err = a.DB().ExecContext(ctx, "UPDATE session_agent_finalization_continuations SET consumed=1 WHERE session_id='finalization-work'")
	require.NoError(t, err)
	assertWork(false)
}

func TestExpireUnknownSessionReferenceTableFailsClosed(t *testing.T) {
	a, ctx := expireTestApp(t, "expire-unknown-classification")
	_, err := a.DB().ExecContext(ctx, `CREATE TABLE future_session_reference_table (session_id TEXT)`)
	require.NoError(t, err)
	_, err = countSessionWorkReferences(ctx, a.DB(), "unknown")
	require.ErrorContains(t, err, "no expiry classification")
}

func TestExpireDynamicReferenceInventoryFindsForeignKeysAndNamedColumns(t *testing.T) {
	a, ctx := expireTestApp(t, "expire-dynamic-columns")
	_, err := a.DB().ExecContext(ctx, `CREATE TABLE custom_session_refs (foreign_name TEXT REFERENCES sessions(id), owner TEXT, parent_session_id TEXT)`)
	require.NoError(t, err)
	tables, err := DiscoverSessionReferenceTables(ctx, a.DB())
	require.NoError(t, err)
	require.ElementsMatch(t, []string{"foreign_name", "owner", "parent_session_id"}, tables["custom_session_refs"])
	_, err = countSessionWorkReferences(ctx, a.DB(), "unknown")
	require.ErrorContains(t, err, "custom_session_refs")
}

func TestExpireOrphanOutboxBlocksPreviewAndDeletion(t *testing.T) {
	a, ctx := expireTestApp(t, "expire-orphan-outbox")
	old := time.Now().Add(-60 * 24 * time.Hour).Unix()
	_, err := a.DB().ExecContext(ctx, "INSERT INTO sessions(id,title,created_at,updated_at) VALUES('outbox-root','old',?,?)", old, old)
	require.NoError(t, err)
	_, err = a.DB().ExecContext(ctx, `INSERT INTO orphan_call_outbox(id,session_id,call_data,status,created_at,updated_at) VALUES('outbox-pending','outbox-root','{}','pending',?,?)`, old, old)
	require.NoError(t, err)
	before := map[string]int{}
	for table, query := range map[string]string{"sessions": "SELECT COUNT(*) FROM sessions WHERE id='outbox-root'", "orphan_call_outbox": "SELECT COUNT(*) FROM orphan_call_outbox WHERE id='outbox-pending'"} {
		var count int
		require.NoError(t, a.DB().QueryRowContext(ctx, query).Scan(&count))
		before[table] = count
		require.Equal(t, 1, before[table])
	}
	candidates, err := discoverExpireCandidates(ctx, a.DB(), a.Config().Options.DataDirectory, 30*24*time.Hour, time.Now())
	require.NoError(t, err)
	require.Empty(t, candidates, "orphan outbox-only work must block preview")
	require.NoError(t, expireApp(ctx, a, 30*24*time.Hour, time.Now(), "", 0, false, true))
	for table, query := range map[string]string{"sessions": "SELECT COUNT(*) FROM sessions WHERE id='outbox-root'", "orphan_call_outbox": "SELECT COUNT(*) FROM orphan_call_outbox WHERE id='outbox-pending'"} {
		var after int
		require.NoError(t, a.DB().QueryRowContext(ctx, query).Scan(&after))
		require.Equal(t, before[table], after, "%s row count changed", table)
	}
}

func TestExpireTreeIncludesBatchOwnedChildOutsideParentChain(t *testing.T) {
	a, ctx := expireTestApp(t, "expire-batch-owner")
	old := time.Now().Add(-60 * 24 * time.Hour).Unix()
	_, err := a.DB().ExecContext(ctx, "INSERT INTO sessions(id,title,updated_at,created_at) VALUES('batch-owner','owner',?,?),('batch-child','child',?,?)", old, old, old, old)
	require.NoError(t, err)
	_, err = a.DB().ExecContext(ctx, `INSERT INTO batch_nodes(node_id,root_id,owner_session_id,host_id,ordinal,kind,tool_call_id,input_hash,mode,state,created_at,updated_at,child_session_id) VALUES('batch-root','batch-root','batch-owner','test-host',0,'batch','call','hash','parallel','completed',?,?,'batch-child')`, old, old)
	require.NoError(t, err)
	tx, err := a.DB().BeginTx(ctx, nil)
	require.NoError(t, err)
	members, err := expireTreeMembers(ctx, tx, "batch-owner")
	require.NoError(t, err)
	require.True(t, sameSessionIDs([]string{"batch-owner", "batch-child"}, members))
	require.NoError(t, tx.Rollback())
	if err := expireApp(ctx, a, 30*24*time.Hour, time.Now(), "", 0, false, true); err != nil {
		t.Fatal(err)
	}
	require.Zero(t, expireTreeCount(t, ctx, a, "SELECT COUNT(*) FROM sessions WHERE id IN ('batch-owner','batch-child')"), "batch owner and out-of-chain child must be removed together")
}

func TestExpireDeletesEntireOldTreeAndPreservesUnrelatedTree(t *testing.T) {
	a, ctx := expireTestApp(t, "expire-old-tree-counts")
	// Message writes fire the session activity trigger; fix old activity afterward.
	now := time.Now().UTC().Add(60 * 24 * time.Hour).Truncate(time.Second)
	old := now.Add(-60 * 24 * time.Hour).Unix()
	_, err := a.DB().ExecContext(ctx, `INSERT INTO sessions(id,title,parent_session_id,updated_at,created_at) VALUES
		('old-root','root',NULL,?,?),('old-child','child','old-root',?,?),('old-grandchild','grandchild','old-child',?,?),
		('unrelated-root','unrelated',NULL,?,?)`, old, old, old, old, old, old, now.Add(-24*time.Hour).Unix(), old)
	require.NoError(t, err)
	_, err = a.DB().ExecContext(ctx, `INSERT INTO messages(id,session_id,role,parts,created_at,updated_at,finished_at) VALUES
		('old-message-root','old-root','user','[]',?,?,?),('old-message-child','old-child','user','[]',?,?,?)`, old, old, old, old, old, old)
	require.NoError(t, err)
	_, err = a.DB().ExecContext(ctx, `INSERT INTO files(id,session_id,path,content,version,created_at,updated_at) VALUES
		('old-file-root','old-root','/root','x',0,?,?),('old-file-child','old-child','/child','x',0,?,?)`, old, old, old, old)
	require.NoError(t, err)
	_, err = a.DB().ExecContext(ctx, `INSERT INTO wake_schedules(id,owner_session_id,kind,message,next_run_at,state,created_at,updated_at)
		VALUES('old-wake','old-root','once','wake',?,'done',?,?)`, old, old, old)
	require.NoError(t, err)
	_, err = a.DB().ExecContext(ctx, `INSERT INTO session_permissions(id,session_id,tool_name,action,path,created_at) VALUES('old-permission','old-child','bash','allow','/',?)`, old)
	require.NoError(t, err)
	_, err = a.DB().ExecContext(ctx, `INSERT INTO queue_tasks(id,session_id,prompt,status,created_at) VALUES('old-queue-task','old-root','queued history','done',?)`, old)
	require.NoError(t, err)
	// Message inserts update sessions; reset intended old activity after fixtures.
	_, err = a.DB().ExecContext(ctx, "UPDATE sessions SET updated_at=? WHERE id IN ('old-root','old-child','old-grandchild')", old)
	require.NoError(t, err)
	for _, id := range []string{"old-root", "old-child", "old-grandchild"} {
		var updated, messageAt int64
		require.NoError(t, a.DB().QueryRowContext(ctx, "SELECT updated_at FROM sessions WHERE id=?", id).Scan(&updated))
		require.NoError(t, a.DB().QueryRowContext(ctx, "SELECT COALESCE(MAX(updated_at),0) FROM messages WHERE session_id=?", id).Scan(&messageAt))
		require.Less(t, updated, now.Add(-30*24*time.Hour).Unix(), "%s session activity must be expired", id)
		require.Less(t, messageAt, now.Add(-30*24*time.Hour).Unix(), "%s message activity must be expired", id)
	}
	require.NoError(t, expireApp(ctx, a, 30*24*time.Hour, now, "", 0, false, true))
	for _, table := range []string{"sessions", "messages", "files", "wake_schedules", "session_permissions", "queue_tasks"} {
		var count int
		query := fmt.Sprintf("SELECT COUNT(*) FROM %s WHERE ", table)
		switch table {
		case "sessions":
			query += "id IN ('old-root','old-child','old-grandchild')"
		case "messages", "files", "session_permissions", "queue_tasks":
			query += "session_id IN ('old-root','old-child','old-grandchild')"
		case "wake_schedules":
			query += "id='old-wake'"
		}
		require.NoError(t, a.DB().QueryRowContext(ctx, query).Scan(&count))
		require.Zero(t, count, "old-tree %s rows must be removed", table)
	}
	require.Equal(t, 1, expireTreeCount(t, ctx, a, "SELECT COUNT(*) FROM sessions WHERE id='unrelated-root'"), "unrelated rooted tree must remain")
}

func TestExpireAutoTriggerBoundNotApplicable(t *testing.T) {
	// N/A: automatic triggering was intentionally omitted, so a per-run bound cannot be behaviorally tested until a trigger exists.
}

func TestExpireKeepsLockedTree(t *testing.T) {
	a, ctx := expireTestApp(t, "expire-locked-tree")
	old := time.Now().Add(-60 * 24 * time.Hour).Unix()
	_, err := a.DB().ExecContext(ctx, "INSERT INTO sessions(id,title,updated_at,created_at) VALUES('locked-root','root',?,?)", old, old)
	require.NoError(t, err)
	lock, err := sessionlock.TryAcquireSessionLock(a.Config().Options.DataDirectory, "locked-root")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, lock.Release()) })
	require.NoError(t, expireApp(ctx, a, 30*24*time.Hour, time.Now(), "", 0, false, true))
	require.Equal(t, 1, expireTreeCount(t, ctx, a, "SELECT COUNT(*) FROM sessions WHERE id='locked-root'"))
}

func TestExpireKeepsTreeWithUnfinishedBatch(t *testing.T) {
	a, ctx := expireTestApp(t, "expire-unfinished-batch")
	old := time.Now().Add(-60 * 24 * time.Hour).Unix()
	_, err := a.DB().ExecContext(ctx, "INSERT INTO sessions(id,title,updated_at,created_at) VALUES('batch-active-root','root',?,?)", old, old)
	require.NoError(t, err)
	_, err = a.DB().ExecContext(ctx, `INSERT INTO batch_nodes(node_id,root_id,owner_session_id,host_id,ordinal,kind,tool_call_id,input_hash,mode,state,created_at,updated_at) VALUES('active-node','active-node','batch-active-root','test-host',0,'batch','call','hash','parallel','running',?,?)`, old, old)
	require.NoError(t, err)
	require.NoError(t, expireApp(ctx, a, 30*24*time.Hour, time.Now(), "", 0, false, true))
	require.Equal(t, 1, expireTreeCount(t, ctx, a, "SELECT COUNT(*) FROM sessions WHERE id='batch-active-root'"))
}

func TestExpireKeepsTreeForPendingBatchNoticeSummary(t *testing.T) {
	a, ctx := expireTestApp(t, "expire-batch-notice-summary")
	old := time.Now().Add(-60 * 24 * time.Hour).Unix()
	_, err := a.DB().ExecContext(ctx, "INSERT INTO sessions(id,title,created_at,updated_at) VALUES('notice-summary-owner','old',?,?)", old, old)
	require.NoError(t, err)
	_, err = a.DB().ExecContext(ctx, `INSERT INTO batch_nodes(node_id,root_id,owner_session_id,host_id,ordinal,kind,tool_call_id,input_hash,mode,state,notice_selected,notice_kind,notice_state,notice_cause,notice_sequence,notice_ordinal,notice_pending,delivery,created_at,updated_at) VALUES('notice-summary-node','notice-summary-node','notice-summary-owner','test-host',0,'batch','call','hash','parallel','completed',1,'batch','completed','',1,0,1,'done',?,?)`, old, old)
	require.NoError(t, err)
	count, err := countSessionWorkReferences(ctx, a.DB(), "notice-summary-owner")
	require.NoError(t, err)
	require.Greater(t, count, int64(0))
	require.NoError(t, expireApp(ctx, a, 30*24*time.Hour, time.Now(), "", 0, false, true))
	var remaining int
	require.NoError(t, a.DB().QueryRowContext(ctx, "SELECT COUNT(*) FROM sessions WHERE id='notice-summary-owner'").Scan(&remaining))
	require.Equal(t, 1, remaining)
}

func TestExpireExcludesCallerTree(t *testing.T) {
	a, ctx := expireTestApp(t, "expire-caller-tree")
	old := time.Now().Add(-60 * 24 * time.Hour).Unix()
	_, err := a.DB().ExecContext(ctx, `INSERT INTO sessions(id,title,parent_session_id,updated_at,created_at) VALUES('caller-root','root',NULL,?,?),('caller-child','child','caller-root',?,?)`, old, old, old, old)
	require.NoError(t, err)
	require.ErrorContains(t, expireApp(ctx, a, 30*24*time.Hour, time.Now(), "caller-child", 0, false, true), "caller is in session tree")
	require.Equal(t, 2, expireTreeCount(t, ctx, a, "SELECT COUNT(*) FROM sessions WHERE id IN ('caller-root','caller-child')"), "caller member excludes the complete tree")
}

func TestExpireGuardRejectsLateChildWithoutPartialDelete(t *testing.T) {
	a, ctx := expireTestApp(t, "expire-late-child")
	old := time.Now().Add(-60 * 24 * time.Hour).Unix()
	_, err := a.DB().ExecContext(ctx, "INSERT INTO sessions(id,title,updated_at,created_at) VALUES('late-root','root',?,?)", old, old)
	require.NoError(t, err)
	expireGuardTestHook = func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "INSERT INTO sessions(id,title,parent_session_id,updated_at,created_at) VALUES('late-child','child','late-root',?,?)", old, old)
		return err
	}
	t.Cleanup(func() { expireGuardTestHook = nil })
	err = expireApp(ctx, a, 30*24*time.Hour, time.Now(), "", 0, false, true)
	require.ErrorContains(t, err, "tree changed")
	require.Equal(t, 1, expireTreeCount(t, ctx, a, "SELECT COUNT(*) FROM sessions WHERE id='late-root'"))
	require.Zero(t, expireTreeCount(t, ctx, a, "SELECT COUNT(*) FROM sessions WHERE id='late-child'"))
}

func TestExpirePolicyKeepsTreeForRecentDescendantActivity(t *testing.T) {
	tmp := cmdtest.IsolateConfigEnvForTests(t)
	dataDir := filepath.Join(tmp, "expire-data")
	cmd := &cobra.Command{}
	ensureRootFlagStandIns(cmd, dataDir)
	if cmd.Flags().Lookup("cwd") == nil {
		cmd.Flags().String("cwd", "", "")
	}
	cwd, err := os.Getwd()
	require.NoError(t, err)
	require.NoError(t, cmd.Flags().Set("cwd", cwd))
	require.NoError(t, cmd.ParseFlags([]string{"--data-dir", dataDir, "--cwd", cwd}))
	cmd.SetContext(context.Background())
	a, err := cmdkit.SetupAppLite(cmd)
	require.NoError(t, err)
	defer a.Shutdown()
	old := time.Now().Add(-60 * 24 * time.Hour).Unix()
	_, err = a.DB().ExecContext(cmd.Context(), "INSERT INTO sessions(id,title,parent_session_id,updated_at,created_at) VALUES('expire-root','root',NULL,?,?),( 'expire-child','child','expire-root',?,?)", old, old, time.Now().Add(-24*time.Hour).Unix(), old)
	require.NoError(t, err)
	var members int
	require.NoError(t, expireApp(cmd.Context(), a, 30*24*time.Hour, time.Now(), "", 0, false, true))
	require.NoError(t, a.DB().QueryRowContext(cmd.Context(), "SELECT COUNT(*) FROM sessions WHERE id IN ('expire-root','expire-child')").Scan(&members))
	require.Equal(t, 2, members)
}

func TestExpireGuardRejectsLateWakeWithoutPartialDelete(t *testing.T) {
	a, ctx := expireTestApp(t, "expire-late-wake")
	old := time.Now().Add(-60 * 24 * time.Hour).Unix()
	_, err := a.DB().ExecContext(ctx, "INSERT INTO sessions(id,title,updated_at,created_at) VALUES('wake-root','root',?,?)", old, old)
	require.NoError(t, err)
	expireGuardTestHook = func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO wake_schedules(id,owner_session_id,kind,message,next_run_at,state,created_at,updated_at) VALUES('late-wake','wake-root','once','wake',?, 'active',?,?)`, old, old, old)
		return err
	}
	t.Cleanup(func() { expireGuardTestHook = nil })
	err = expireApp(ctx, a, 30*24*time.Hour, time.Now(), "", 0, false, true)
	require.ErrorContains(t, err, "pending work")
	require.Equal(t, 1, expireTreeCount(t, ctx, a, "SELECT COUNT(*) FROM sessions WHERE id='wake-root'"), "eligible root must survive the rejected transaction")
	require.Zero(t, expireTreeCount(t, ctx, a, "SELECT COUNT(*) FROM wake_schedules WHERE id='late-wake'"), "test-only in-transaction wake insertion must roll back")
}

func expireTestApp(t *testing.T, dir string) (*app.App, context.Context) {
	t.Helper()
	tmp := cmdtest.IsolateConfigEnvForTests(t)
	dataDir := filepath.Join(tmp, dir)
	cmd := &cobra.Command{}
	ensureRootFlagStandIns(cmd, dataDir)
	if cmd.Flags().Lookup("cwd") == nil {
		cmd.Flags().String("cwd", "", "")
	}
	cwd, err := os.Getwd()
	require.NoError(t, err)
	require.NoError(t, cmd.Flags().Set("cwd", cwd))
	require.NoError(t, cmd.ParseFlags([]string{"--data-dir", dataDir, "--cwd", cwd}))
	ctx := context.Background()
	cmd.SetContext(ctx)
	a, err := cmdkit.SetupAppLite(cmd)
	require.NoError(t, err)
	t.Cleanup(a.Shutdown)
	return a, ctx
}

func TestExpireUsesConfiguredAgeWhenOmitted(t *testing.T) {
	tmp := cmdtest.IsolateConfigEnvForTests(t)
	dataDir := filepath.Join(tmp, "expire-config-age")
	cmd := &cobra.Command{}
	ensureRootFlagStandIns(cmd, dataDir)
	if cmd.Flags().Lookup("cwd") == nil {
		cmd.Flags().String("cwd", "", "")
	}
	cwd, err := os.Getwd()
	require.NoError(t, err)
	require.NoError(t, cmd.Flags().Set("cwd", cwd))
	require.NoError(t, cmd.ParseFlags([]string{"--data-dir", dataDir, "--cwd", cwd}))
	cmd.SetContext(context.Background())
	old := time.Now().Add(-40 * 24 * time.Hour).Unix()
	setup := func(cmd *cobra.Command) (*app.App, error) {
		a, err := cmdkit.SetupAppLite(cmd)
		if err == nil {
			a.Config().Options.AutoPurgeMaxAge = "45d"
			_, err = a.DB().ExecContext(cmd.Context(), "INSERT INTO sessions(id,title,created_at,updated_at) VALUES('configured-age','old',?,?)", old, old)
		}
		return a, err
	}
	require.NoError(t, expireSessionsAt(cmd, 0, false, true, time.Now, setup))
	a, err := cmdkit.SetupAppLite(cmd)
	require.NoError(t, err)
	defer a.Shutdown()
	var count int
	require.NoError(t, a.DB().QueryRowContext(cmd.Context(), "SELECT COUNT(*) FROM sessions WHERE id='configured-age'").Scan(&count))
	require.Equal(t, 1, count, "configured 45d age must preserve a 40d-old session")
}

func TestParseAge_Valid(t *testing.T) {
	cases := []struct {
		in   string
		want time.Duration
	}{{"30s", 30 * time.Second}, {"30sec", 30 * time.Second}, {"15min", 15 * time.Minute}, {"3h", 3 * time.Hour}, {"3d", 3 * 24 * time.Hour}, {"2w", 14 * 24 * time.Hour}, {"1m", 30 * 24 * time.Hour}, {"1mo", 30 * 24 * time.Hour}, {"1mon", 30 * 24 * time.Hour}, {"1y", 365 * 24 * time.Hour}, {"0.5h", 30 * time.Minute}, {"  3d  ", 3 * 24 * time.Hour}, {"1M", 30 * 24 * time.Hour}}
	for _, c := range cases {
		got, err := parseAge(c.in)
		require.NoError(t, err)
		require.Equal(t, c.want, got)
	}
}

func TestParseAge_Invalid(t *testing.T) {
	for _, in := range []string{"", "   ", "abc", "3", "3x", "d3", "-1h", "0h", "1minute"} {
		t.Run(in, func(t *testing.T) { _, err := parseAge(in); require.Error(t, err) })
	}
}

func TestCompactHintORThresholdReportsExactEstimate(t *testing.T) {
	dataDir := t.TempDir()
	legacy, err := sql.Open("sqlite", storepath.ActivePath(dataDir))
	require.NoError(t, err)
	_, err = legacy.ExecContext(t.Context(), "CREATE TABLE vacuum_probe(id INTEGER PRIMARY KEY,payload BLOB)")
	require.NoError(t, err)
	payload := make([]byte, 64*1024)
	for i := 0; i < 128; i++ {
		_, err = legacy.ExecContext(t.Context(), "INSERT INTO vacuum_probe(payload) VALUES (?)", payload)
		require.NoError(t, err)
	}
	_, err = legacy.ExecContext(t.Context(), "DROP TABLE vacuum_probe")
	require.NoError(t, err)
	require.NoError(t, legacy.Close())
	conn, err := dbconn.Connect(context.Background(), dataDir)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, dbconn.ReleaseAll(dataDir)) })
	before, err := dbconn.Stats(context.Background(), conn)
	require.NoError(t, err)
	fileBefore, err := os.Stat(storepath.ActivePath(dataDir))
	require.NoError(t, err)
	old := os.Stderr
	reader, writer, err := os.Pipe()
	require.NoError(t, err)
	os.Stderr = writer
	err = sesskit.ReclaimStore(context.Background(), conn, false, func(f string, a ...any) { fmt.Fprintf(os.Stderr, f, a...) })
	os.Stderr = old
	writer.Close()
	output, readErr := io.ReadAll(reader)
	reader.Close()
	require.NoError(t, readErr)
	require.NoError(t, err)
	fileAfter, err := os.Stat(storepath.ActivePath(dataDir))
	require.NoError(t, err)
	require.Equal(t, fileBefore.Size(), fileAfter.Size())
	require.Contains(t, string(output), "rush sessions compact")
	require.Contains(t, string(output), fmt.Sprintf("%d free pages", before.FreelistCount))
	require.Contains(t, string(output), sesskit.HumanBytes(before.FreeBytes))
}

func TestPurgeNoneHintDecision(t *testing.T) {
	require.True(t, dbconn.ReclaimThresholdExceeded(dbconn.DBStats{AutoVacuum: "NONE", Bytes: 1000, FreeBytes: 201}))
	require.False(t, dbconn.ReclaimThresholdExceeded(dbconn.DBStats{AutoVacuum: "NONE", Bytes: 1000, FreeBytes: 200}))
}

func TestCompactHintHonorsNoReclaimForNONE(t *testing.T) {
	dataDir := t.TempDir()
	legacy, err := sql.Open("sqlite", storepath.ActivePath(dataDir))
	require.NoError(t, err)
	_, err = legacy.ExecContext(t.Context(), "CREATE TABLE legacy_hint(id INTEGER PRIMARY KEY,payload BLOB)")
	require.NoError(t, err)
	payload := make([]byte, 64*1024)
	for i := 0; i < 128; i++ {
		_, err = legacy.ExecContext(t.Context(), "INSERT INTO legacy_hint(payload) VALUES (?)", payload)
		require.NoError(t, err)
	}
	_, err = legacy.ExecContext(t.Context(), "DROP TABLE legacy_hint")
	require.NoError(t, err)
	require.NoError(t, legacy.Close())
	conn, err := dbconn.Connect(context.Background(), dataDir)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, dbconn.ReleaseAll(dataDir)) })
	before, err := dbconn.Stats(context.Background(), conn)
	require.NoError(t, err)
	require.Equal(t, "NONE", before.AutoVacuum)
	var out strings.Builder
	require.NoError(t, sesskit.ReclaimStore(context.Background(), conn, true, func(f string, a ...any) { fmt.Fprintf(&out, f, a...) }))
	require.Empty(t, out.String())
}

func TestPurgeCommandLegacyHintAndNoReclaim(t *testing.T) {
	tmp := cmdtest.IsolateConfigEnvForTests(t)
	dataDir := filepath.Join(tmp, "purge-data")
	cmd := NewSessionsPurgeCmd()
	ensureRootFlagStandIns(cmd, dataDir)
	if cmd.Flags().Lookup("cwd") == nil {
		cmd.Flags().String("cwd", "", "")
	}
	cwd, err := os.Getwd()
	require.NoError(t, err)
	require.NoError(t, cmd.Flags().Set("cwd", cwd))
	require.NoError(t, cmd.ParseFlags([]string{"--data-dir", dataDir, "--cwd", cwd}))
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(time.Hour))
	defer cancel()
	cmd.SetContext(ctx)
	seed, err := cmdkit.SetupAppLite(cmd)
	require.NoError(t, err)
	require.Equal(t, dataDir, seed.Config().Options.DataDirectory, "explicit --data-dir must select the seeded store")
	if seed.BatchHostStore() != nil {
		require.NoError(t, seed.BatchHostStore().Close(context.Background()))
	}
	defer seed.Shutdown()
	_, err = seed.DB().ExecContext(ctx, "PRAGMA auto_vacuum=NONE")
	require.NoError(t, err)
	_, err = seed.DB().ExecContext(ctx, "VACUUM")
	require.NoError(t, err)
	old := time.Now().Add(-40 * 24 * time.Hour).Unix()
	_, err = seed.DB().ExecContext(ctx, "INSERT INTO sessions(id,title,created_at,updated_at) VALUES('purge-old-none','old',?,?)", old, old)
	require.NoError(t, err)
	payload := make([]byte, 64*1024)
	_, err = seed.DB().ExecContext(ctx, "CREATE TABLE purge_bloat(id INTEGER PRIMARY KEY,payload BLOB)")
	require.NoError(t, err)
	for range 128 {
		_, err = seed.DB().ExecContext(ctx, "INSERT INTO purge_bloat(payload) VALUES(?)", payload)
		require.NoError(t, err)
	}
	_, err = seed.DB().ExecContext(ctx, "DROP TABLE purge_bloat")
	require.NoError(t, err)
	require.NoError(t, dbconn.CheckpointTruncate(ctx, seed.DB()))
	before, err := os.Stat(storepath.ActivePath(dataDir))
	require.NoError(t, err)
	require.NoError(t, cmd.Flags().Set("yes", "true"))
	require.NoError(t, cmd.Flags().Set("no-reclaim", "false"))
	require.NoError(t, cmd.ParseFlags([]string{"--data-dir", dataDir, "--cwd", cwd, "30d"}))
	var runErr error
	_, stderr := cmdtest.CaptureStdoutAndStderr(t, func() { runErr = cmd.RunE(cmd, []string{"30d"}) })
	require.NoError(t, runErr)
	after, err := os.Stat(storepath.ActivePath(dataDir))
	require.NoError(t, err)
	require.Equal(t, before.Size(), after.Size())
	require.Contains(t, stderr, "estimated reclaim")
	require.Contains(t, stderr, "session store: ")
	require.Contains(t, stderr, fmt.Sprintf("run 'rush sessions compact --data-dir %q --cwd %q'", dataDir, cwd))

	// Re-run on a fresh eligible legacy fixture path with --no-reclaim; the command must delete the target but
	// emit neither a hint nor reclaim work.
	old = time.Now().Add(-40 * 24 * time.Hour).Unix()
	_, err = seed.DB().ExecContext(ctx, "INSERT INTO sessions(id,title,created_at,updated_at) VALUES('purge-old-none-no-reclaim','old',?,?)", old, old)
	require.NoError(t, err)
	before, err = os.Stat(storepath.ActivePath(dataDir))
	require.NoError(t, err)
	require.NoError(t, cmd.Flags().Set("no-reclaim", "true"))
	_, stderr = cmdtest.CaptureStdoutAndStderr(t, func() { runErr = cmd.RunE(cmd, []string{"30d"}) })
	require.NoError(t, runErr)
	after, err = os.Stat(storepath.ActivePath(dataDir))
	require.NoError(t, err)
	require.Equal(t, before.Size(), after.Size())
	require.NotContains(t, stderr, "rush sessions compact")
}

func TestPurgeCommandIncrementalShrinkAndNoReclaim(t *testing.T) {
	tmp := cmdtest.IsolateConfigEnvForTests(t)
	dataDir := filepath.Join(tmp, "purge-incremental")
	cmd := NewSessionsPurgeCmd()
	ensureRootFlagStandIns(cmd, dataDir)
	if cmd.Flags().Lookup("cwd") == nil {
		cmd.Flags().String("cwd", "", "")
	}
	cwd, err := os.Getwd()
	require.NoError(t, err)
	require.NoError(t, cmd.Flags().Set("cwd", cwd))
	require.NoError(t, cmd.ParseFlags([]string{"--data-dir", dataDir, "--cwd", cwd}))
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(time.Hour))
	defer cancel()
	cmd.SetContext(ctx)
	seed, err := cmdkit.SetupAppLite(cmd)
	require.NoError(t, err)
	require.Equal(t, dataDir, seed.Config().Options.DataDirectory, "explicit --data-dir must select the seeded store")
	if seed.BatchHostStore() != nil {
		require.NoError(t, seed.BatchHostStore().Close(context.Background()))
	}
	defer seed.Shutdown()
	insertOld := func(id string) {
		old := time.Now().Add(-40 * 24 * time.Hour).Unix()
		_, e := seed.DB().ExecContext(ctx, "INSERT INTO sessions(id,title,created_at,updated_at) VALUES(?,?,?,?)", id, "old", old, old)
		require.NoError(t, e)
	}
	payload := make([]byte, 64*1024)
	_, err = seed.DB().ExecContext(ctx, "CREATE TABLE purge_bloat(id INTEGER PRIMARY KEY,payload BLOB)")
	require.NoError(t, err)
	for range 128 {
		_, err = seed.DB().ExecContext(ctx, "INSERT INTO purge_bloat(payload) VALUES(?)", payload)
		require.NoError(t, err)
	}
	_, err = seed.DB().ExecContext(ctx, "DROP TABLE purge_bloat")
	require.NoError(t, err)
	require.NoError(t, dbconn.CheckpointTruncate(ctx, seed.DB()))
	insertOld("purge-old-incr")
	require.NoError(t, cmd.Flags().Set("yes", "true"))
	require.NoError(t, cmd.Flags().Set("no-reclaim", "true"))
	require.NoError(t, cmd.ParseFlags([]string{"--data-dir", dataDir, "--cwd", cwd, "30d"}))
	before := purgeMainFileSize(t, dataDir)
	var runErr error
	_, _ = cmdtest.CaptureStdoutAndStderr(t, func() { runErr = cmd.RunE(cmd, []string{"30d"}) })
	require.NoError(t, runErr)
	require.Equal(t, before, purgeMainFileSize(t, dataDir), "--no-reclaim must suppress production reclaim")
	insertOld("purge-old-incr-2")
	require.NoError(t, cmd.Flags().Set("no-reclaim", "false"))
	before = purgeMainFileSize(t, dataDir)
	_, _ = cmdtest.CaptureStdoutAndStderr(t, func() { runErr = cmd.RunE(cmd, []string{"30d"}) })
	require.NoError(t, runErr)
	require.Less(t, purgeMainFileSize(t, dataDir), before, "production purge reclaim must shrink main file")
}

func purgeMainFileSize(t *testing.T, dataDir string) int64 {
	t.Helper()
	st, err := os.Stat(storepath.ActivePath(dataDir))
	require.NoError(t, err)
	return st.Size()
}

// batch_park_images is HISTORY, same family as the receipts tables: park rows never block session expiry, a
// live batch node still does, and park rows cascade with their node when the expired tree is deleted.
func TestExpireParkImagesAreHistoryAndCascadeWithTree(t *testing.T) {
	a, ctx := expireTestApp(t, "expire-park-images")
	old := time.Now().Add(-60 * 24 * time.Hour).Unix()
	_, err := a.DB().ExecContext(ctx, "INSERT INTO sessions(id,title,updated_at,created_at) VALUES('park-old','old',?,?),('park-live','live',?,?)", old, old, old, old)
	require.NoError(t, err)
	_, err = a.DB().ExecContext(ctx, fmt.Sprintf(`INSERT INTO batch_nodes(node_id,root_id,owner_session_id,host_id,ordinal,kind,tool_call_id,input_hash,mode,state,created_at,updated_at) VALUES('park-node-old','park-node-old','park-old','test-host',0,'batch','call','hash','parallel','completed',%d,%d)`, old, old))
	require.NoError(t, err)
	_, err = a.DB().ExecContext(ctx, `INSERT INTO batch_park_images(root_id,node_id,owner_session_id,logical_token,question_seq,kind,phase,question_token,charged,quiesced,projection_sequence,created_at) VALUES('park-node-old','park-node-old','park-old',5,1,'park_published','waiting_for_answer',5,1,0,10,?)`, old)
	require.NoError(t, err)
	count, err := countSessionWorkReferences(ctx, a.DB(), "park-old")
	require.NoError(t, err)
	require.Zero(t, count, "a parked image alone must not block session expiry (HISTORY family)")
	_, err = a.DB().ExecContext(ctx, fmt.Sprintf(`INSERT INTO batch_nodes(node_id,root_id,owner_session_id,host_id,ordinal,kind,tool_call_id,input_hash,mode,state,created_at,updated_at) VALUES('park-node-live','park-node-live','park-live','test-host',0,'batch','call','hash','parallel','pending',%d,%d)`, old, old))
	require.NoError(t, err)
	count, err = countSessionWorkReferences(ctx, a.DB(), "park-live")
	require.NoError(t, err)
	require.NotZero(t, count, "a live batch node still blocks expiry")
	require.NoError(t, expireApp(ctx, a, 30*24*time.Hour, time.Now(), "", 0, false, true))
	require.Zero(t, expireTreeCount(t, ctx, a, "SELECT COUNT(*) FROM sessions WHERE id='park-old'"), "the expired tree is removed")
	require.Zero(t, expireTreeCount(t, ctx, a, "SELECT COUNT(*) FROM batch_park_images WHERE owner_session_id='park-old'"), "park rows cascade with the deleted tree's nodes")
	require.Equal(t, 1, expireTreeCount(t, ctx, a, "SELECT COUNT(*) FROM sessions WHERE id='park-live'"), "the live batch node keeps the tree")
}
