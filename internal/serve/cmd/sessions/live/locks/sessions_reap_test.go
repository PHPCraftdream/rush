package sesslocks

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/PHPCraftdream/rush/internal/app"
	"github.com/PHPCraftdream/rush/internal/kit/text/ktavcodec"
	"github.com/PHPCraftdream/rush/internal/serve/cmd/cli/cmdkit"
	"github.com/PHPCraftdream/rush/internal/store/db/storepath"
	"github.com/spf13/cobra"

	"github.com/PHPCraftdream/rush/internal/serve/cmd/cli/cmdtest"

	sessionlock "github.com/PHPCraftdream/rush/internal/session/proc/sessionlock"
	"github.com/stretchr/testify/require"
)

// TestSessionsReapCmdRun_HonorsConfiguredDataDir is the regression test for
// task #233 finding 2: sessionsReapCmdRun used to compute locksDir as
// filepath.Join(ResolveCwd(cmd), ".rush", "locks"), completely ignoring
// --data-dir / a configured data_directory. Unlike sessions kill/list/watch,
// this command is purely filesystem-based (no DB), so the fix uses the
// lightweight config.ResolveDataDirectory helper (task #224) exactly like
// sessions_kill.go does, rather than pulling in setupApp.
//
// This points --data-dir at a directory deliberately outside --cwd, seeds a
// lock file there for an orphaned (PID guaranteed dead) session, ages it past
// the 10s heartbeat threshold, and runs the real sessionsReapCmd.RunE. Before
// the fix this would print "(no locks directory)" (having looked in the
// wrong, cwd-based directory); after the fix it must find and remove the
// orphan lock at the configured location.
func TestSessionsReapCmdRun_HonorsConfiguredDataDir(t *testing.T) {
	// sessionsReapCmdRun now resolves the data directory via
	// config.ResolveDataDirectory, which — like config.Load/config.Init —
	// reads real config paths from the environment unless isolated. See
	// isolateConfigEnvForTests's doc comment (task #224 finding 3).
	tmp := isolateConfigEnvForTests(t)

	workDir := t.TempDir()
	orig, err := os.Getwd()
	require.NoError(t, err)
	require.NoError(t, os.Chdir(workDir))
	t.Cleanup(func() { _ = os.Chdir(orig) })

	// Deliberately outside workDir entirely, so filepath.Join(cwd, ".rush")
	// can never accidentally coincide with this path.
	configuredDataDir := filepath.Join(tmp, "elsewhere-data")

	ensureRootFlagStandIns(sessionsReapCmd, configuredDataDir)
	if f := sessionsReapCmd.Flags().Lookup("cwd"); f == nil {
		sessionsReapCmd.Flags().StringP("cwd", "c", "", "")
	}
	require.NoError(t, sessionsReapCmd.Flags().Set("cwd", ""))
	require.NoError(t, sessionsReapCmd.Flags().Set("dry-run", "false"))
	require.NoError(t, sessionsReapCmd.Flags().Set("all", "false"))
	sessionsReapCmd.SetContext(context.Background())

	const sessionID = "configured-datadir-reap-id"
	lockDir := filepath.Join(configuredDataDir, "locks")
	require.NoError(t, os.MkdirAll(lockDir, 0o755))
	lockPath := filepath.Join(lockDir, "session-"+SanitiseSessionIDForFilename(sessionID)+".lock")
	// PID 999999 is guaranteed not to be a live process on any platform.
	require.NoError(t, os.WriteFile(lockPath, []byte(fmt.Sprintf("%d\n", 999999)), 0o644))
	// Age it past the 10s heartbeat threshold so reap treats it as eligible
	// rather than "skip-young".
	old := time.Now().Add(-time.Minute)
	require.NoError(t, os.Chtimes(lockPath, old, old))

	// Sanity: the WRONG (pre-fix) path must not exist, so a false pass via
	// "(no locks directory)" being silently treated as success is impossible
	// to confuse with the real assertion below.
	wrongPath := filepath.Join(workDir, ".rush", "locks", "session-"+SanitiseSessionIDForFilename(sessionID)+".lock")
	_, wrongStatErr := os.Stat(wrongPath)
	require.True(t, os.IsNotExist(wrongStatErr))

	stderr := cmdtest.CaptureStderr(t, func() {
		runErr := sessionsReapCmd.RunE(sessionsReapCmd, nil)
		require.NoError(t, runErr)
	})
	t.Logf("sessions reap stderr:\n%s", stderr)

	require.NotContains(t, stderr, "(no locks directory)",
		"fix must find the locks dir at the --data-dir-configured location, not report it missing")
	require.Contains(t, stderr, "reclaimed 1 lock",
		"fix must reap the orphan lock seeded at the configured data dir")

	_, statErr := os.Stat(lockPath)
	require.True(t, os.IsNotExist(statErr), "orphan lock file at the configured data dir must be removed")
}

func TestAcquireUnixReapProbePreservesHolderMetadata(t *testing.T) {
	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "data")
	const sessionID = "reap-probe-holder-metadata"
	path := filepath.Join(dataDir, "locks", "session-"+sessionID+".lock")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte("placeholder\n"), 0o644))

	// Exercise the exact Unix production acquisition policy, including on
	// Windows, where the Unix unlink/release ordering cannot otherwise run.
	probe, err := acquireUnixReapProbe(dataDir, sessionID)
	require.NoError(t, err)
	require.NoError(t, probe.Release())

	// Release performs metadata cleanup asynchronously. Wait for its normal
	// handoff window before checking that the production no-cleanup option
	// preserved the acquired lock's metadata. This also works on Windows,
	// where the OS lock prevents reading the file while the probe is held.
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if _, statErr := os.Stat(path + ".gen"); statErr == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	got, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, fmt.Sprintf("%d\n", os.Getpid()), string(got))
	pidAfter, err := os.ReadFile(path + ".pid")
	require.NoError(t, err)
	require.Equal(t, fmt.Sprintf("%d\n", os.Getpid()), string(pidAfter))
	_, err = os.Stat(path + ".gen")
	require.NoError(t, err)
}

func TestSessionsReap_ReleaseAfterUnlinkDoesNotTouchReplacement(t *testing.T) {
	tmp := isolateConfigEnvForTests(t)
	dataDir := filepath.Join(tmp, "reap-release-replacement")
	ensureRootFlagStandIns(sessionsReapCmd, dataDir)
	if f := sessionsReapCmd.Flags().Lookup("cwd"); f == nil {
		sessionsReapCmd.Flags().StringP("cwd", "c", "", "")
	}
	require.NoError(t, sessionsReapCmd.Flags().Set("cwd", ""))
	require.NoError(t, sessionsReapCmd.Flags().Set("dry-run", "false"))
	require.NoError(t, sessionsReapCmd.Flags().Set("all", "false"))
	sessionsReapCmd.SetContext(context.Background())
	path := writeLockFileAt(t, dataDir, "reap-release-replacement", 999999)
	ageLock(t, path, time.Minute)

	oldHook := reapAfterUnlinkHook
	var replacement *sessionlock.SessionLock
	reapAfterUnlinkHook = func(string) {
		var err error
		replacement, err = sessionlock.TryAcquireSessionLock(dataDir, "reap-release-replacement")
		require.NoError(t, err, "new owner can acquire recreated path after unlink")
	}
	t.Cleanup(func() { reapAfterUnlinkHook = oldHook })
	stderr := cmdtest.CaptureStderr(t, func() { require.NoError(t, sessionsReapCmd.RunE(sessionsReapCmd, nil)) })
	require.NotNil(t, replacement)
	t.Cleanup(func() { _ = replacement.Release() })
	require.FileExists(t, path)
	_, err := sessionlock.TryAcquireSessionLock(dataDir, "reap-release-replacement")
	var busyErr *sessionlock.SessionLockBusyError
	require.ErrorAs(t, err, &busyErr, "replacement's OS lock remains held")
	replacementPID, err := os.ReadFile(path + ".pid")
	require.NoError(t, err, "replacement PID sidecar survives stale probe cleanup")
	require.Equal(t, fmt.Sprintf("%d\n", os.Getpid()), string(replacementPID))
	require.FileExists(t, path+".gen", "replacement generation sidecar survives stale probe cleanup")
	require.Contains(t, stderr, "reclaimed 1 lock(s)")
}

func TestSessionsReap_UnlinkWhileProbeLockHeld(t *testing.T) {
	tmp := isolateConfigEnvForTests(t)
	dataDir := filepath.Join(tmp, "reap-unlink-held")
	ensureRootFlagStandIns(sessionsReapCmd, dataDir)
	if f := sessionsReapCmd.Flags().Lookup("cwd"); f == nil {
		sessionsReapCmd.Flags().StringP("cwd", "c", "", "")
	}
	require.NoError(t, sessionsReapCmd.Flags().Set("cwd", ""))
	require.NoError(t, sessionsReapCmd.Flags().Set("dry-run", "false"))
	require.NoError(t, sessionsReapCmd.Flags().Set("all", "false"))
	sessionsReapCmd.SetContext(context.Background())
	path := writeLockFileAt(t, dataDir, "reap-unlink-race", 999999)
	ageLock(t, path, time.Minute)

	var owner *sessionlock.SessionLock
	oldHook := reapAfterProbeHook
	hookCalls := 0
	reapAfterProbeHook = func(string) {
		hookCalls++
		if hookCalls != 1 {
			return
		}
		var err error
		if runtime.GOOS == "windows" {
			deadline := time.Now().Add(10 * time.Second)
			for {
				owner, err = sessionlock.TryAcquireSessionLock(dataDir, "reap-unlink-race")
				if err == nil || time.Now().After(deadline) {
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
			require.NoError(t, err, "owner must acquire after probe release and before fresh probe")
		} else {
			owner, err = sessionlock.TryAcquireSessionLock(dataDir, "reap-unlink-race")
			var busyErr *sessionlock.SessionLockBusyError
			require.ErrorAs(t, err, &busyErr, "the probe's held flock must prevent a competing owner")
		}
	}
	t.Cleanup(func() { reapAfterProbeHook = oldHook })

	stderr := cmdtest.CaptureStderr(t, func() { require.NoError(t, sessionsReapCmd.RunE(sessionsReapCmd, nil)) })
	require.Equal(t, 1, hookCalls, "probe hook must run exactly once")
	if runtime.GOOS == "windows" {
		require.NotNil(t, owner, "owner acquired in release-to-fresh-probe window must survive")
		t.Cleanup(func() { _ = owner.Release() })
		require.Contains(t, stderr, "kept   live lock")
		require.FileExists(t, path, "live owner's lock path must not be removed")
	} else {
		require.Nil(t, owner)
		require.Contains(t, stderr, "reclaimed 1 lock(s)")
		_, err := os.Stat(path)
		require.True(t, os.IsNotExist(err), "uncontended stale lock is removed after safe unlink")
	}
}

// R8C-5: an aged EMPTY lock file is the leftover of a clean release (a live
// `rush run` loop between turns, a web session between turns). Probing it
// takes the lock the owner needs for its next turn and unlinks a path it will
// reuse, so reap keeps it and reports "removed orphan ... provably dead" for
// nothing that died. A lock recording a PID (a crash leaves one) is still
// probed and reclaimed.
//
// Revert-check: dropping the PID-less skip makes the released lock read
// "would remove orphan lock" (and, without --dry-run, unlinks it).
func TestSessionsReap_ReleasedLockIsKeptCrashLockIsReaped(t *testing.T) {
	tmp := isolateConfigEnvForTests(t)
	workDir := t.TempDir()
	orig, err := os.Getwd()
	require.NoError(t, err)
	require.NoError(t, os.Chdir(workDir))
	t.Cleanup(func() { _ = os.Chdir(orig) })

	dataDir := filepath.Join(tmp, "reap-released-data")
	ensureRootFlagStandIns(sessionsReapCmd, dataDir)
	if f := sessionsReapCmd.Flags().Lookup("cwd"); f == nil {
		sessionsReapCmd.Flags().StringP("cwd", "c", "", "")
	}
	require.NoError(t, sessionsReapCmd.Flags().Set("cwd", ""))
	require.NoError(t, sessionsReapCmd.Flags().Set("all", "false"))
	sessionsReapCmd.SetContext(context.Background())

	releasedLockPath := releasedLock(t, dataDir, "reap-released-loop")
	ageLock(t, releasedLockPath, 2*time.Minute)
	crashPath := writeLockFileAt(t, dataDir, "reap-crashed", 999999)
	ageLock(t, crashPath, 2*time.Minute)
	held, err := sessionlock.TryAcquireSessionLock(dataDir, "reap-held")
	require.NoError(t, err)
	t.Cleanup(func() { _ = held.Release() })
	heldPath := filepath.Join(dataDir, "locks", "session-reap-held.lock")
	ageLock(t, heldPath, 2*time.Minute)
	heldBefore, err := os.Stat(heldPath)
	require.NoError(t, err)
	before, err := os.Stat(releasedLockPath)
	require.NoError(t, err)

	crashBefore, err := os.Stat(crashPath)
	require.NoError(t, err)
	beforePID := sessionlock.ReadLockPID(crashPath)

	require.NoError(t, sessionsReapCmd.Flags().Set("dry-run", "true"))
	stderr := cmdtest.CaptureStderr(t, func() { require.NoError(t, sessionsReapCmd.RunE(sessionsReapCmd, nil)) })
	require.Contains(t, stderr, "would probe lock session-reap-crashed.lock (aged PID recorded; candidate")
	require.Contains(t, stderr, "would probe lock session-reap-held.lock (aged PID recorded; candidate")
	require.NotContains(t, stderr, "session-reap-crashed.lock (holder provably dead",
		"dry-run has not probed the lock")
	require.NotContains(t, stderr, "session-reap-released-loop.lock (holder provably dead",
		"a clean-release leftover is not an orphan")
	require.Contains(t, stderr, "kept   released lock session-reap-released-loop.lock")
	require.Contains(t, stderr, "(dry-run; 2 lock(s) would be probed)")

	afterDryRun, err := os.Stat(crashPath)
	require.NoError(t, err)
	require.True(t, crashBefore.ModTime().Equal(afterDryRun.ModTime()), "dry-run must leave lock mtime unchanged")
	require.Equal(t, beforePID, sessionlock.ReadLockPID(crashPath), "dry-run must leave lock PID unchanged")
	heldAfterDryRun, err := os.Stat(heldPath)
	require.NoError(t, err)
	require.True(t, heldBefore.ModTime().Equal(heldAfterDryRun.ModTime()), "dry-run must not probe a live held lock")

	require.NoError(t, sessionsReapCmd.Flags().Set("dry-run", "false"))
	stderr = cmdtest.CaptureStderr(t, func() { require.NoError(t, sessionsReapCmd.RunE(sessionsReapCmd, nil)) })
	require.Contains(t, stderr, "reclaimed 1 lock(s)")
	require.FileExists(t, releasedLockPath, "the loop's lock file stays in place")
	after, err := os.Stat(releasedLockPath)
	require.NoError(t, err)
	require.True(t, before.ModTime().Equal(after.ModTime()), "not probed: the probe freshens the mtime")
	_, err = os.Stat(crashPath)
	require.True(t, os.IsNotExist(err), "the crash-orphan is reclaimed as before")
}

func TestExpirePolicyKeepsTreeForRecentMessageActivity(t *testing.T) {
	a, ctx := expireTestApp(t, "expire-recent-message")
	old := time.Now().Add(-60 * 24 * time.Hour).Unix()
	recent := time.Now().Add(-time.Hour).Unix()
	_, err := a.DB().ExecContext(ctx, "DROP TRIGGER update_sessions_updated_at")
	require.NoError(t, err)
	_, err = a.DB().ExecContext(ctx, "INSERT INTO sessions(id,title,created_at,updated_at) VALUES('recent-message-root','old',?,?)", old, old)
	require.NoError(t, err)
	_, err = a.DB().ExecContext(ctx, `INSERT INTO messages(id,session_id,role,parts,created_at,updated_at,finished_at) VALUES('recent-message','recent-message-root','user','[]',?,?,?)`, recent, recent, recent)
	require.NoError(t, err)
	_, err = a.DB().ExecContext(ctx, "UPDATE sessions SET updated_at=? WHERE id='recent-message-root'", old)
	require.NoError(t, err)
	candidates, err := discoverExpireCandidates(ctx, a.DB(), a.Config().Options.DataDirectory, 30*24*time.Hour, time.Now())
	require.NoError(t, err)
	require.Empty(t, candidates, "recent message activity must prevent candidate discovery")
	var count int
	require.NoError(t, a.DB().QueryRowContext(ctx, "SELECT COUNT(*) FROM sessions WHERE id='recent-message-root'").Scan(&count))
	require.Equal(t, 1, count, "recent message activity must preserve an otherwise-expired session")
}

func TestExpireWorkReferenceActivePredicates(t *testing.T) {
	a, ctx := expireTestApp(t, "expire-work-predicates")
	_, err := a.DB().ExecContext(ctx, "INSERT INTO sessions(id,title,created_at,updated_at) VALUES('classification-active','old',1,1)")
	require.NoError(t, err)
	for table, active := range map[string]string{
		"session_run_queue":      "status IN ('pending','leased')",
		"queue_tasks":            "status IN ('pending','running')",
		"orphan_call_outbox":     "status IN ('pending','processing')",
		"session_notices":        "delivery='pending' OR (wake=1 AND reacted=0 AND delivery!='void') OR reacted_failed=1",
		"batch_nodes":            "state IN ('pending','starting','running','cancelling') OR notice_pending>0 OR notice_active>0 OR (notice_selected=1 AND delivery='pending') OR (notice_selected=1 AND wake=1 AND reacted=0 AND delivery!='void') OR reacted_failed=1 OR control_state='pending' OR control_pending=1",
		"batch_control_requests": "status='pending'",
	} {
		classification, err := classifySessionRefTable(table)
		require.NoError(t, err)
		require.Equal(t, "WORK", classification.class, table)
		require.Equal(t, active, classification.active, table)
	}
	assertWork := func(want bool) {
		t.Helper()
		count, err := countSessionWorkReferences(ctx, a.DB(), "classification-active")
		require.NoError(t, err)
		require.Equal(t, want, count > 0)
	}
	for _, fixture := range []struct {
		name, insert, settle string
	}{
		{"run queue", `INSERT INTO session_run_queue(id,session_id,call_data,status,created_at,updated_at) VALUES('ref-run-queue','classification-active','{}','leased',1,1)`, `UPDATE session_run_queue SET status='acked' WHERE id='ref-run-queue'`},
		{"queue task", `INSERT INTO queue_tasks(id,session_id,prompt,status,created_at) VALUES('ref-queue-task','classification-active','work','running',1)`, `UPDATE queue_tasks SET status='done' WHERE id='ref-queue-task'`},
		{"outbox", `INSERT INTO orphan_call_outbox(id,session_id,call_data,status,created_at,updated_at) VALUES('ref-outbox','classification-active','{}','processing',1,1)`, `UPDATE orphan_call_outbox SET status='done' WHERE id='ref-outbox'`},
		{"notice", `INSERT INTO session_notices(owner,kind,text,delivery,created_at,updated_at) VALUES('classification-active','test','notice','pending',1,1)`, `UPDATE session_notices SET delivery='done' WHERE owner='classification-active'`},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			_, err := a.DB().ExecContext(ctx, fixture.insert)
			require.NoError(t, err)
			assertWork(true)
			_, err = a.DB().ExecContext(ctx, fixture.settle)
			require.NoError(t, err)
			assertWork(false)
		})
	}
	_, err = a.DB().ExecContext(ctx, `INSERT INTO batch_nodes(node_id,root_id,owner_session_id,host_id,ordinal,kind,tool_call_id,input_hash,mode,state,created_at,updated_at) VALUES('ref-batch','ref-batch','classification-active','test-host',0,'batch','call','hash','parallel','running',1,1)`)
	require.NoError(t, err)
	assertWork(true)
	_, err = a.DB().ExecContext(ctx, `UPDATE batch_nodes SET state='completed' WHERE node_id='ref-batch'`)
	require.NoError(t, err)
	assertWork(false)
	_, err = a.DB().ExecContext(ctx, `INSERT INTO batch_control_requests(request_id,owner_session_id,root_id,node_id,host_id,created_at) VALUES('ref-control','classification-active','ref-batch','ref-batch','test-host',1)`)
	require.NoError(t, err)
	assertWork(true)
	_, err = a.DB().ExecContext(ctx, `UPDATE batch_control_requests SET status='answered',answer_code='ok',answer_sequence=1,answered_at=2 WHERE request_id='ref-control'`)
	require.NoError(t, err)
	assertWork(false)
}

func TestExpireAppPastDeadlinePreservesEligibleRow(t *testing.T) {
	a, ctx := expireTestApp(t, "expire-past-deadline")
	old := time.Now().Add(-60 * 24 * time.Hour).Unix()
	_, err := a.DB().ExecContext(ctx, "INSERT INTO sessions(id,title,created_at,updated_at) VALUES('deadline-expire','old',?,?)", old, old)
	require.NoError(t, err)
	past, cancel := context.WithDeadline(ctx, time.Now().Add(-time.Second))
	defer cancel()
	require.Error(t, expireApp(past, a, 30*24*time.Hour, time.Now(), "", 0, false, true))
	var count int
	require.NoError(t, a.DB().QueryRowContext(ctx, "SELECT COUNT(*) FROM sessions WHERE id='deadline-expire'").Scan(&count))
	require.Equal(t, 1, count, "expired deadline must not delete eligible row")
}

func TestExpireCommandRunEDeletionAndDryRun(t *testing.T) {
	a, ctx := expireTestApp(t, "expire-command-rune")
	old := time.Now().Add(-60 * 24 * time.Hour).Unix()
	_, err := a.DB().ExecContext(ctx, "INSERT INTO sessions(id,title,updated_at,created_at) VALUES('command-root','old',?,?)", old, old)
	require.NoError(t, err)
	dataDir := a.Config().Options.DataDirectory
	cwd, err := os.Getwd()
	require.NoError(t, err)
	buildCmd := func(dryRun, yes bool) *cobra.Command {
		cmd := NewSessionsExpireCmd()
		ensureRootFlagStandIns(cmd, dataDir)
		if cmd.Flags().Lookup("cwd") == nil {
			cmd.Flags().String("cwd", "", "")
		}
		_ = cmd.Flags().Set("cwd", cwd)
		if dryRun {
			_ = cmd.Flags().Set("dry-run", "true")
		}
		if yes {
			_ = cmd.Flags().Set("yes", "true")
		}
		cmd.SetArgs([]string{"--age", "30d"})
		cmd.SetContext(ctx)
		return cmd
	}
	preview := buildCmd(true, false)
	preview.SetErr(io.Discard)
	require.NoError(t, preview.Execute())
	var count int
	require.NoError(t, a.DB().QueryRowContext(ctx, "SELECT COUNT(*) FROM sessions WHERE id='command-root'").Scan(&count))
	require.Equal(t, 1, count)
	deletion := buildCmd(false, true)
	deletion.SetErr(io.Discard)
	require.NoError(t, deletion.Execute())
	require.NoError(t, a.DB().QueryRowContext(ctx, "SELECT COUNT(*) FROM sessions WHERE id='command-root'").Scan(&count))
	require.Zero(t, count)
}

func TestExpireDryRunUsesConfiguredAgeJSONAndKTAV(t *testing.T) {
	tmp := cmdtest.IsolateConfigEnvForTests(t)
	cmdtest.RestoreWorkingDir(t)
	for _, format := range []string{"json", "ktav"} {
		t.Run(format, func(t *testing.T) {
			project := filepath.Join(tmp, "project-"+format)
			dataDir := filepath.Join(tmp, "data-"+format)
			require.NoError(t, os.MkdirAll(project, 0o755))
			path := filepath.Join(project, "rush.json")
			if format == "ktav" {
				path = filepath.Join(project, "rush.ktav")
			}
			writeAgeConfig := func(age string) {
				body := []byte(`{"options":{"auto_purge_max_age":"` + age + `"}}`)
				if format == "ktav" {
					encoded, err := ktavcodec.ConvertJSONToKtav(body)
					require.NoError(t, err)
					body = encoded
				}
				require.NoError(t, os.WriteFile(path, body, 0o600))
			}
			writeAgeConfig("45d")

			setupCmd := &cobra.Command{}
			ensureRootFlagStandIns(setupCmd, dataDir)
			setupCmd.Flags().String("cwd", "", "")
			require.NoError(t, setupCmd.Flags().Set("cwd", project))
			setupCmd.SetContext(context.Background())
			appInstance, err := cmdkit.SetupAppLite(setupCmd)
			require.NoError(t, err)
			old := time.Now().Add(-40 * 24 * time.Hour).Unix()
			_, err = appInstance.DB().ExecContext(setupCmd.Context(), "INSERT INTO sessions(id,title,created_at,updated_at) VALUES('configured-dry-run','old',?,?)", old, old)
			require.NoError(t, err)
			appInstance.Shutdown()

			preview := NewSessionsExpireCmd()
			ensureRootFlagStandIns(preview, dataDir)
			preview.Flags().String("cwd", "", "")
			require.NoError(t, preview.Flags().Set("cwd", project))
			require.NoError(t, preview.Flags().Set("dry-run", "true"))
			preview.SetContext(context.Background())
			output := cmdtest.CaptureStderr(t, func() { require.NoError(t, preview.Execute()) })
			require.NotContains(t, output, "would expire", "40-day-old session must be kept by configured age 45d loaded from %s", format)
			writeAgeConfig("30d")
			preview30 := NewSessionsExpireCmd()
			ensureRootFlagStandIns(preview30, dataDir)
			preview30.Flags().String("cwd", "", "")
			require.NoError(t, preview30.Flags().Set("cwd", project))
			require.NoError(t, preview30.Flags().Set("dry-run", "true"))
			preview30.SetContext(context.Background())
			output = cmdtest.CaptureStderr(t, func() { require.NoError(t, preview30.Execute()) })
			require.Contains(t, output, "would expire", "40-day-old session must be selected by configured age 30d loaded from %s", format)

			deletion := NewSessionsExpireCmd()
			ensureRootFlagStandIns(deletion, dataDir)
			deletion.Flags().String("cwd", "", "")
			require.NoError(t, deletion.Flags().Set("cwd", project))
			require.NoError(t, deletion.Flags().Set("yes", "true"))
			deletion.SetContext(context.Background())
			cmdtest.CaptureStderr(t, func() { require.NoError(t, deletion.Execute()) })
			checkCmd := &cobra.Command{}
			ensureRootFlagStandIns(checkCmd, dataDir)
			checkCmd.Flags().String("cwd", "", "")
			require.NoError(t, checkCmd.Flags().Set("cwd", project))
			checkCmd.SetContext(context.Background())
			verify, err := cmdkit.SetupAppLite(checkCmd)
			require.NoError(t, err)
			defer verify.Shutdown()
			var remaining int
			require.NoError(t, verify.DB().QueryRowContext(checkCmd.Context(), "SELECT COUNT(*) FROM sessions WHERE id='configured-dry-run'").Scan(&remaining))
			require.Zero(t, remaining, "actual --yes command must delete the selected 40-day session using configured 30d age from %s", format)
		})
	}
}

func TestExpireAgeTrimAndWhitespaceValidation(t *testing.T) {
	age, err := parseAge(" 45d ")
	require.NoError(t, err)
	require.Equal(t, 45*24*time.Hour, age)
	_, err = parseAge("   ")
	require.Error(t, err)
	age, err = parseAge("1h30m")
	require.NoError(t, err)
	require.Equal(t, 90*time.Minute, age)
}

func TestSessionsExpireMissingStoreReportsNoChanges(t *testing.T) {
	tmp := isolateConfigEnvForTests(t)
	workspace := filepath.Join(tmp, "workspace")
	require.NoError(t, os.MkdirAll(workspace, 0o755))
	dataDir := filepath.Join(tmp, "missing-store")
	require.NoError(t, os.MkdirAll(dataDir, 0o755))
	originalCwd, err := os.Getwd()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, os.Chdir(originalCwd)) })

	for _, dryRun := range []bool{true, false} {
		t.Run(map[bool]string{true: "dry-run", false: "delete"}[dryRun], func(t *testing.T) {
			cmd := NewSessionsExpireCmd()
			ensureRootFlagStandIns(cmd, dataDir)
			cmd.Flags().String("cwd", "", "")
			require.NoError(t, cmd.Flags().Set("cwd", workspace))
			if dryRun {
				require.NoError(t, cmd.Flags().Set("dry-run", "true"))
			} else {
				require.NoError(t, cmd.Flags().Set("yes", "true"))
			}
			cmd.SetContext(context.Background())

			var runErr error
			output := cmdtest.CaptureStdout(t, func() { runErr = cmd.Execute() })
			require.NoError(t, runErr, "a missing store is a successful notice, matching sessions audit")
			require.Contains(t, output, "no session store found in "+dataDir+"; nothing was created or changed")
			_, err := os.Stat(dataDir)
			require.NoError(t, err, "existing data directory must not be removed")
			dirEntries, err := os.ReadDir(dataDir)
			require.NoError(t, err)
			require.Empty(t, dirEntries, "missing session store must not be created")
			workspaceEntries, err := os.ReadDir(workspace)
			require.NoError(t, err)
			require.Empty(t, workspaceEntries, "no fallback store or other files may be created in the command cwd")
		})
	}
}

func TestAutoPurgeAgeFloor(t *testing.T) {
	for _, age := range []string{"30d", "1d", "24h"} {
		d, err := parseAge(age)
		require.NoError(t, err)
		require.GreaterOrEqual(t, d, 24*time.Hour)
	}
	for _, age := range []string{"23h", "garbage"} {
		d, err := parseAge(age)
		if err != nil || d < 24*time.Hour {
			continue
		}
		t.Fatalf("invalid expiry age accepted: %s", age)
	}
}

// seedExpiredSession seeds one 60-day-old session row through an app opened
// with the given (possibly relative) root-flag/cwd combination, so the store
// genuinely belongs to the flags' resolved directory.
func seedExpiredSession(t *testing.T, dataDirFlag, cwd, sessionID string) context.Context {
	t.Helper()
	setup := &cobra.Command{}
	ensureRootFlagStandIns(setup, dataDirFlag)
	setup.Flags().String("cwd", "", "")
	require.NoError(t, setup.Flags().Set("cwd", cwd))
	ctx := context.Background()
	setup.SetContext(ctx)
	a, err := cmdkit.SetupAppLite(setup)
	require.NoError(t, err)
	old := time.Now().Add(-60 * 24 * time.Hour).Unix()
	_, err = a.DB().ExecContext(ctx, "INSERT INTO sessions(id,title,created_at,updated_at) VALUES(?, 'old', ?, ?)", sessionID, old, old)
	require.NoError(t, err)
	a.Shutdown()
	return ctx
}

// newRelativeExpireCmd builds the expire command under test: stand-in root
// flags, RELATIVE --cwd, 30d age.
func newRelativeExpireCmd(t *testing.T, dataDirFlag, cwd string) *cobra.Command {
	t.Helper()
	expire := NewSessionsExpireCmd()
	ensureRootFlagStandIns(expire, dataDirFlag)
	expire.Flags().String("cwd", "", "")
	require.NoError(t, expire.Flags().Set("cwd", cwd))
	expire.SetArgs([]string{"--age", "30d"})
	expire.SetContext(context.Background())
	return expire
}

// requireSessionDeletedViaCheckApp opens a fresh app with an ABSOLUTE cwd,
// asserts the seeded session row was deleted, and returns the app for
// same-file checks.
func requireSessionDeletedViaCheckApp(t *testing.T, dataDirFlag, cwd, sessionID string) *app.App {
	t.Helper()
	check := &cobra.Command{}
	ensureRootFlagStandIns(check, dataDirFlag)
	check.Flags().String("cwd", "", "")
	require.NoError(t, check.Flags().Set("cwd", cwd))
	ctx := context.Background()
	check.SetContext(ctx)
	a, err := cmdkit.SetupAppLite(check)
	require.NoError(t, err)
	t.Cleanup(a.Shutdown)
	var count int
	require.NoError(t, a.DB().QueryRowContext(ctx, "SELECT COUNT(*) FROM sessions WHERE id='"+sessionID+"'").Scan(&count))
	require.Zero(t, count, "confirmed mode must delete the seeded session from the resolved store DB")
	return a
}

// relativeCwdExpireEnv isolates config env, creates base/project, chdirs to
// base via t.Chdir, and seeds an expired session in the store at dataDir
// (inside the project child, so it truly belongs to `project`). Returns the
// expire command with a deliberately RELATIVE --cwd project flag.
func relativeCwdExpireEnv(t *testing.T, sessionID string) (base, dataDir string, expire *cobra.Command, ctx context.Context) {
	t.Helper()
	isolateConfigEnvForTests(t) // env isolation only; dataDir lives inside project
	base = t.TempDir()
	project := filepath.Join(base, "project")
	require.NoError(t, os.MkdirAll(project, 0o755))
	t.Chdir(base)
	dataDir = filepath.Join(project, ".rush")
	seedExpiredSession(t, dataDir, project, sessionID)
	t.Chdir(base)

	expire = newRelativeExpireCmd(t, dataDir, "project")
	ctx = context.Background()
	return base, dataDir, expire, ctx
}

func requireNoDoubledProjectDir(t *testing.T, base string) {
	t.Helper()
	_, err := os.Stat(filepath.Join(base, "project", "project"))
	require.True(t, os.IsNotExist(err), "relative --cwd must not resolve to project/project")
}

// Regression for the P1 relative --cwd double-resolution finding: preflight
// and dry-run both call ResolveCwd, so the flag must be canonicalized once.
func TestExpireRelativeCwdDryRunFindsProjectSessions(t *testing.T) {
	base, _, expire, _ := relativeCwdExpireEnv(t, "relative-cwd-dry-run")
	expire.Flags().Set("dry-run", "true")
	output := cmdtest.CaptureStderr(t, func() { require.NoError(t, expire.Execute()) })
	require.Contains(t, output, "would expire", "dry-run must find the expired session in project via relative --cwd, not project/project")
	requireNoDoubledProjectDir(t, base)
}

func TestExpireRelativeCwdConfirmedDeletesProjectSessions(t *testing.T) {
	base, dataDir, expire, _ := relativeCwdExpireEnv(t, "relative-cwd-confirmed")
	expire.Flags().Set("yes", "true")
	cmdtest.CaptureStderr(t, func() { require.NoError(t, expire.Execute()) })
	requireNoDoubledProjectDir(t, base)
	requireSessionDeletedViaCheckApp(t, dataDir, filepath.Join(base, "project"), "relative-cwd-confirmed")
}

func TestExpireRelativeCwdMissingStoreDryRunNoticesWithoutCreating(t *testing.T) {
	isolateConfigEnvForTests(t) // env isolation only
	base := t.TempDir()
	// ResolveCwd chdirs into the resolved --cwd, so the project child must
	// exist first or the command would fail there, not hit the missing store.
	require.NoError(t, os.MkdirAll(filepath.Join(base, "project"), 0o755))
	t.Chdir(base)
	dataDir := filepath.Join(base, "project", ".rush")
	expire := newRelativeExpireCmd(t, dataDir, "project")
	expire.Flags().Set("dry-run", "true")
	output, _ := cmdtest.CaptureStdoutAndStderr(t, func() { require.NoError(t, expire.Execute()) })
	require.Contains(t, output, "no session store found", "dry-run on a missing store must print a clear notice")
	_, err := os.Stat(storepath.ActivePath(dataDir))
	require.True(t, os.IsNotExist(err), "dry-run on a missing store must create nothing")
}

func TestExpireRelativeCwdMissingStoreConfirmedNoticesWithoutCreating(t *testing.T) {
	isolateConfigEnvForTests(t) // env isolation only
	base := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(base, "project"), 0o755))
	t.Chdir(base)
	dataDir := filepath.Join(base, "project", ".rush")
	expire := newRelativeExpireCmd(t, dataDir, "project")
	expire.Flags().Set("yes", "true")
	output, _ := cmdtest.CaptureStdoutAndStderr(t, func() { require.NoError(t, expire.Execute()) })
	require.Contains(t, output, "no session store found", "confirmed mode on a missing store must print a clear notice")
	_, err := os.Stat(storepath.ActivePath(dataDir))
	require.True(t, os.IsNotExist(err), "confirmed mode on a missing store must create nothing")
}

// relativeCwdOutsideStoreExpireEnv builds the task #173 round-3 scenario: the
// process cwd is `base`, the project at base/project exists, the store lives
// OUTSIDE the project at base/store/.rush, and the expire command carries
// RELATIVE --cwd project plus RELATIVE --data-dir ../store. The RunE must
// canonicalize --cwd once and KEEP the canonical absolute value: clearing it
// to empty makes SetupAppLite fall back to os.Getwd and mis-resolve ../store.
func relativeCwdOutsideStoreExpireEnv(t *testing.T, withStore bool, sessionID string) (base, storeDir string, expire *cobra.Command, ctx context.Context) {
	t.Helper()
	isolateConfigEnvForTests(t) // sets RUSH_GLOBAL_DATA and RUSH_GLOBAL_CONFIG
	base = t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(base, "project"), 0o755))
	storeDir = filepath.Join(base, "store")
	t.Chdir(base)

	if withStore {
		require.NoError(t, os.MkdirAll(storeDir, 0o755))
		seedExpiredSession(t, "../store", "project", sessionID)
		// seedExpiredSession -> SetupAppLite resolves cwd "project" and moves
		// the process cwd to base/project; restore base so the relative
		// --cwd project / --data-dir ../store below resolve from base.
		t.Chdir(base)
	}
	expire = newRelativeExpireCmd(t, "../store", "project")
	ctx = context.Background()
	return base, storeDir, expire, ctx
}

// requireOutsideStoreUntouched asserts no doubled project/project directory,
// no stray project/store data dir, and (if mustNotExist) no storeDir.
func requireOutsideStoreUntouched(t *testing.T, base, storeDir string, mustNotExist bool) {
	t.Helper()
	_, err := os.Stat(filepath.Join(base, "project", "project"))
	require.True(t, os.IsNotExist(err), "relative --cwd must not resolve to project/project")
	_, err = os.Stat(filepath.Join(base, "project", "store"))
	require.True(t, os.IsNotExist(err), "relative --data-dir must not resolve under the project")
	if mustNotExist {
		_, err = os.Stat(storeDir)
		require.True(t, os.IsNotExist(err), "the store directory must not be created")
	}
}

func TestExpireRelativeCwdOutsideStoreDryRunSeesSeededSession(t *testing.T) {
	base, storeDir, expire, _ := relativeCwdOutsideStoreExpireEnv(t, true, "outside-store-dry-run")
	require.NoError(t, expire.Flags().Set("dry-run", "true"))
	output := cmdtest.CaptureStderr(t, func() { require.NoError(t, expire.Execute()) })
	require.Contains(t, output, "would expire",
		"dry-run must see the seeded expired session via --cwd project --data-dir ../store")
	_, err := os.Stat(storeDir)
	require.NoError(t, err, "the resolved store directory must be the seeded base/store")
	requireOutsideStoreUntouched(t, base, storeDir, false)
}

func TestExpireRelativeCwdOutsideStoreConfirmedDeletesSeededSession(t *testing.T) {
	base, storeDir, expire, _ := relativeCwdOutsideStoreExpireEnv(t, true, "outside-store-confirmed")
	require.NoError(t, expire.Flags().Set("yes", "true"))
	cmdtest.CaptureStderr(t, func() { require.NoError(t, expire.Execute()) })
	requireOutsideStoreUntouched(t, base, storeDir, false)
	// The confirmed RunE must keep the canonicalized absolute project path in
	// the --cwd flag: a clear-to-empty revert mis-resolves ../store.
	require.Equal(t, filepath.Join(base, "project"), expire.Flags().Lookup("cwd").Value.String(),
		"the confirmed expire run must leave the canonical absolute project path in the --cwd flag; an empty flag means the clear-to-empty revert happened")
	// Same-file identity: the app's DB is the very store seeded above (works
	// for temp paths on Windows too).
	a := requireSessionDeletedViaCheckApp(t, "../store", filepath.Join(base, "project"), "outside-store-confirmed")
	seeded, err := os.Stat(storepath.ActivePath(storeDir))
	require.NoError(t, err)
	opened, err := os.Stat(storepath.ActivePath(a.Config().Options.DataDirectory))
	require.NoError(t, err)
	require.True(t, os.SameFile(seeded, opened), "the app must have opened the seeded base/store database, not a second store")
}

func TestExpireRelativeCwdOutsideStoreMissingStoreDryRunNoticesWithoutCreating(t *testing.T) {
	base, storeDir, expire, _ := relativeCwdOutsideStoreExpireEnv(t, false, "")
	require.NoError(t, expire.Flags().Set("dry-run", "true"))
	output, _ := cmdtest.CaptureStdoutAndStderr(t, func() { require.NoError(t, expire.Execute()) })
	require.Contains(t, output, "no session store found in "+storeDir,
		"the missing-store notice must name the actually resolved base/store directory")
	requireOutsideStoreUntouched(t, base, storeDir, true)
}

func TestExpireRelativeCwdOutsideStoreMissingStoreConfirmedNoticesWithoutCreating(t *testing.T) {
	base, storeDir, expire, _ := relativeCwdOutsideStoreExpireEnv(t, false, "")
	require.NoError(t, expire.Flags().Set("yes", "true"))
	output, _ := cmdtest.CaptureStdoutAndStderr(t, func() { require.NoError(t, expire.Execute()) })
	require.Contains(t, output, "no session store found in "+storeDir,
		"the missing-store notice must name the actually resolved base/store directory")
	requireOutsideStoreUntouched(t, base, storeDir, true)
}

// relativeSymlinkOutsideStoreExpireEnv mirrors relativeCwdOutsideStoreExpireEnv
// (task #173 round-3), but exposes the project through a symlink in a
// DIFFERENT parent directory: base/link-alias/rush-project -> base/project,
// with RELATIVE --cwd link-alias/rush-project and --data-dir ../store and
// process cwd `base`. Production's single canonicalization preserves the
// symlink spelling so ../store resolves to base/link-alias/store, while a
// clear-to-empty revert would fall back to os.Getwd (the PHYSICAL path on
// some platforms) and mis-resolve. Returns the canonical project path and
// store base/link-alias/store.
func relativeSymlinkOutsideStoreExpireEnv(t *testing.T, sessionID string) (base, canonicalProject, storeDir string, expire *cobra.Command, ctx context.Context) {
	t.Helper()
	isolateConfigEnvForTests(t) // sets RUSH_GLOBAL_DATA and RUSH_GLOBAL_CONFIG
	base = t.TempDir()
	physicalProject := filepath.Join(base, "project")
	require.NoError(t, os.MkdirAll(physicalProject, 0o755))
	aliasParent := filepath.Join(base, "link-alias")
	require.NoError(t, os.MkdirAll(aliasParent, 0o755))
	link := filepath.Join(aliasParent, "rush-project")
	if err := os.Symlink(physicalProject, link); err != nil {
		if runtime.GOOS == "windows" {
			t.Skipf("symlink creation unavailable on this platform (%v)", err)
		}
		require.NoError(t, err, "symlink creation must succeed on this platform")
	}
	canonicalProject = link
	storeDir = filepath.Join(aliasParent, "store")
	t.Chdir(base)
	if sessionID != "" {
		// Seed via the SAME relative flags under test, so the store genuinely
		// lives at the canonical base/link-alias/store.
		seedExpiredSession(t, "../store", "link-alias/rush-project", sessionID)
		// seedExpiredSession's SetupAppLite chdirs through the relative
		// symlink, so restore the parent cwd before any further resolution.
		t.Chdir(base)
		_, err := os.Stat(storepath.ActivePath(storeDir))
		require.NoError(t, err, "seeding must create the store at the canonical base/link-alias/store")
		_, err = os.Stat(filepath.Join(base, "store"))
		require.True(t, os.IsNotExist(err), "seeding via the symlink cwd must not touch the physical-resolution base/store")
	}
	expire = newRelativeExpireCmd(t, "../store", "link-alias/rush-project")
	ctx = context.Background()
	return base, canonicalProject, storeDir, expire, ctx
}

// requirePhysicalStoreUntouched asserts base/store (the store a
// physically-resolved os.Getwd would pick) was never created.
func requirePhysicalStoreUntouched(t *testing.T, base string) {
	t.Helper()
	_, err := os.Stat(filepath.Join(base, "store"))
	require.True(t, os.IsNotExist(err),
		"base/store (the physically-resolved ../store) must never exist; its creation means the cwd spelling diverged")
}

// TestExpireRelativeSymlinkCwdOutsideStoreConfirmedKeepsCanonicalResolution
// is the production-revert check for the canonical-flag fix: with the project
// reached through a symlink in a different parent directory, the confirmed
// expire run must operate on the CANONICAL (symlink-spelled) store. The
// helper's only skip is os.Symlink being refused.
func TestExpireRelativeSymlinkCwdOutsideStoreConfirmedKeepsCanonicalResolution(t *testing.T) {
	base, canonicalProject, storeDir, expire, _ := relativeSymlinkOutsideStoreExpireEnv(t, "symlink-outside-store-confirmed")
	require.NoError(t, expire.Flags().Set("yes", "true"))
	cmdtest.CaptureStderr(t, func() { require.NoError(t, expire.Execute()) })
	// The confirmed RunE must have kept the canonical (symlink-spelled) path
	// in the --cwd flag; an empty flag means the clear-to-empty revert
	// happened (caught even when OS resolution lands on the same file).
	require.Equal(t, canonicalProject, expire.Flags().Lookup("cwd").Value.String(),
		"the confirmed expire run must leave the canonical (symlink-spelled) absolute project path in the --cwd flag; an empty flag means the clear-to-empty revert happened")
	// The physical-resolution store (base/store) must never be created.
	requirePhysicalStoreUntouched(t, base)
	// Same-file check: the opened data directory must be absolute and the
	// SAME file as the seeded canonical store, with the seeded session gone.
	a := requireSessionDeletedViaCheckApp(t, "../store", canonicalProject, "symlink-outside-store-confirmed")
	require.True(t, filepath.IsAbs(a.Config().Options.DataDirectory), "the opened data directory must be absolute")
	seeded, err := os.Stat(storepath.ActivePath(storeDir))
	require.NoError(t, err)
	opened, err := os.Stat(storepath.ActivePath(a.Config().Options.DataDirectory))
	require.NoError(t, err)
	require.True(t, os.SameFile(seeded, opened), "the check app must open the seeded base/link-alias/store database, not a second store")
}

func TestExpireRelativeSymlinkCwdOutsideStoreDryRunSeesSeededSession(t *testing.T) {
	base, _, storeDir, expire, _ := relativeSymlinkOutsideStoreExpireEnv(t, "symlink-outside-store-dry-run")
	require.NoError(t, expire.Flags().Set("dry-run", "true"))
	output := cmdtest.CaptureStderr(t, func() { require.NoError(t, expire.Execute()) })
	require.Contains(t, output, "would expire",
		"dry-run must see the seeded session via the canonical symlink-spelled cwd")
	requirePhysicalStoreUntouched(t, base)
	_, err := os.Stat(storeDir)
	require.NoError(t, err, "the canonical store directory must exist")
}

func TestExpireRelativeSymlinkCwdOutsideStoreMissingStoreNoticesCanonicalPath(t *testing.T) {
	base, _, storeDir, expire, _ := relativeSymlinkOutsideStoreExpireEnv(t, "")
	require.NoError(t, expire.Flags().Set("dry-run", "true"))
	output, _ := cmdtest.CaptureStdoutAndStderr(t, func() { require.NoError(t, expire.Execute()) })
	require.Contains(t, output, "no session store found in "+storeDir,
		"the missing-store notice must name the canonical (symlink-spelled) store directory")
	requirePhysicalStoreUntouched(t, base)
	_, err := os.Stat(storeDir)
	require.True(t, os.IsNotExist(err), "missing-store dry-run must create nothing")
}
