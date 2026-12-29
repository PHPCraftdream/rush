package sessscan

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/PHPCraftdream/rush/internal/app"
	"github.com/PHPCraftdream/rush/internal/app/projects"
	"github.com/PHPCraftdream/rush/internal/serve/cmd/cli/cmdkit"
	"github.com/PHPCraftdream/rush/internal/serve/cmd/cli/cmdtest"
	sessionfacts "github.com/PHPCraftdream/rush/internal/session/state/sessionfacts"
	"github.com/PHPCraftdream/rush/internal/store/db"
	"github.com/PHPCraftdream/rush/internal/store/message"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
)

// waitForSQLiteHandleRelease byte-copied from the root cmd package
// (sessions_reset_test.go): on Windows a still-open SQLite handle blocks
// t.TempDir() cleanup, so the real removal is retried for a budget.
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

// isolatedListEnvWithConfiguredDataDir mirrors
// isolatedResetEnvWithConfiguredDataDir (sessions_reset_test.go) but wires up
// sessionsListCmd instead: stands up a real app via cmdkit.SetupApp against a data
// directory that is deliberately NOT <cwd>/.rush, so a fix that reads
// a.Config().Options.DataDirectory can be told apart from a pre-fix
// cwd-based guess.
func isolatedListEnvWithConfiguredDataDir(t *testing.T) (a *app.App, workDir, dataDir string) {
	t.Helper()
	tmp := cmdtest.IsolateConfigEnvForTests(t)

	workDir = t.TempDir()
	orig, err := os.Getwd()
	require.NoError(t, err)
	require.NoError(t, os.Chdir(workDir))

	// Deliberately outside workDir entirely, so filepath.Join(cwd, ".rush")
	// (the pre-fix hardcoded guess) can never accidentally coincide with it.
	dataDir = filepath.Join(tmp, "configured-elsewhere-data")

	ctx, cancel := context.WithCancel(context.Background())

	if sessionsListCmd.Flags().Lookup("debug") == nil {
		sessionsListCmd.Flags().Bool("debug", false, "")
	}
	if sessionsListCmd.Flags().Lookup("data-dir") == nil {
		sessionsListCmd.Flags().String("data-dir", "", "")
	}
	require.NoError(t, sessionsListCmd.Flags().Set("data-dir", dataDir))
	if f := sessionsListCmd.Flags().Lookup("json"); f == nil {
		sessionsListCmd.Flags().Bool("json", false, "")
	}
	require.NoError(t, sessionsListCmd.Flags().Set("json", "false"))
	sessionsListCmd.SetContext(ctx)

	built, err := cmdkit.SetupApp(sessionsListCmd)
	require.NoError(t, err)
	require.Equal(t, dataDir, built.Config().Options.DataDirectory,
		"test setup assumption: resolved DataDirectory must equal the --data-dir we configured")

	t.Cleanup(func() {
		builtDataDir := built.Config().Options.DataDirectory
		built.Shutdown()
		_ = os.Chdir(orig)
		cancel()
		_ = db.Release(builtDataDir)
		waitForSQLiteHandleRelease(t, builtDataDir)
		waitForSQLiteHandleRelease(t, workDir)
	})

	return built, workDir, dataDir
}

// TestSessionsListAllProjects_ReadOnlyRegisteredStores proves registered data dirs are deduplicated and read-only.
func TestSessionsListAllProjects_ReadOnlyRegisteredStores(t *testing.T) {
	// Breaks if duplicate dirs, newest-project selection, or filters change.
	global := cmdtest.IsolateConfigEnvForTests(t)
	t.Setenv("RUSH_GLOBAL_DIR", "")
	t.Setenv("RUSH_GLOBAL_DATA", filepath.Join(global, "data"))
	t.Setenv("RUSH_GLOBAL_CONFIG", filepath.Join(global, "config"))
	root := filepath.Join(global, "projects")
	first, second := filepath.Join(root, "first"), filepath.Join(root, "second")
	for _, dir := range []string{first, second} {
		require.NoError(t, os.MkdirAll(dir, 0o755))
	}
	now := time.Now().Unix()
	seedStoreSession(t, first, "project-first", "first", now-3600, "")
	seedStoreSession(t, second, "project-second", "second", now-120, "")
	list, err := projects.Load()
	require.NoError(t, err)
	list.Projects = append(list.Projects, projects.Project{Path: filepath.Join(root, "older"), DataDir: first, LastAccessed: time.Unix(1, 0)}, projects.Project{Path: filepath.Join(root, "newer"), DataDir: first, LastAccessed: time.Unix(2, 0)}, projects.Project{Path: filepath.Join(root, "second"), DataDir: second, LastAccessed: time.Unix(3, 0)})
	require.NoError(t, projects.Save(list))
	before1, before2 := storeFingerprint(t, first), storeFingerprint(t, second)
	out := runListCapture(t, root, func(cmd *cobra.Command) { require.NoError(t, cmd.Flags().Set("all-projects", "true")) })
	require.Equal(t, 3, len(strings.Split(strings.TrimSpace(out), "\n")))
	require.Contains(t, tableRowFor(out, "project-first"), filepath.Join(root, "newer"))
	require.Equal(t, before1, storeFingerprint(t, first))
	require.Equal(t, before2, storeFingerprint(t, second))
	jsonOut := runListCapture(t, root, func(cmd *cobra.Command) {
		require.NoError(t, cmd.Flags().Set("all-projects", "true"))
		require.NoError(t, cmd.Flags().Set("json", "true"))
		require.NoError(t, cmd.Flags().Set("since", "15m"))
		require.NoError(t, cmd.Flags().Set("state", "finished"))
	})
	lines := strings.Split(strings.TrimSpace(jsonOut), "\n")
	require.Len(t, lines, 1, "both since and state must exclude rows")
	var row struct {
		Project string `json:"project"`
	}
	require.NoError(t, json.Unmarshal([]byte(lines[0]), &row))
	require.Equal(t, filepath.Join(root, "second"), row.Project)
	filtered := runListCapture(t, root, func(cmd *cobra.Command) {
		require.NoError(t, cmd.Flags().Set("all-projects", "true"))
		require.NoError(t, cmd.Flags().Set("json", "true"))
		require.NoError(t, cmd.Flags().Set("state", "running"))
	})
	require.Empty(t, filtered, "--state running must exclude both finished projects")
}

// TestSessionsListAllProjectsRejectsAllStores guards against combining enumeration modes.
func TestSessionsListAllProjectsRejectsAllStores(t *testing.T) {
	// Breaks if --all-projects permits --all-stores.
	global := cmdtest.IsolateConfigEnvForTests(t)
	t.Setenv("RUSH_GLOBAL_DIR", "")
	t.Setenv("RUSH_GLOBAL_DATA", filepath.Join(global, "data"))
	t.Setenv("RUSH_GLOBAL_CONFIG", filepath.Join(global, "config"))
	list := NewSessionsListCmd()
	require.NoError(t, list.Flags().Set("all-projects", "true"))
	require.NoError(t, list.Flags().Set("all-stores", "true"))
	require.ErrorContains(t, list.RunE(list, nil), "cannot be combined")
}

// TestSessionsListAllProjectsUnreadable ensures one corrupt store contributes one row.
func TestSessionsListAllProjectsUnreadable(t *testing.T) {
	// Breaks if unreadable stores abort or produce more than one error row.
	global := cmdtest.IsolateConfigEnvForTests(t)
	t.Setenv("RUSH_GLOBAL_DIR", "")
	t.Setenv("RUSH_GLOBAL_DATA", filepath.Join(global, "data"))
	t.Setenv("RUSH_GLOBAL_CONFIG", filepath.Join(global, "config"))
	bad, root := filepath.Join(global, "bad"), filepath.Join(global, "project")
	require.NoError(t, os.MkdirAll(bad, 0o755))
	require.NoError(t, os.MkdirAll(root, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(bad, "rush_store_v1.db"), []byte("broken"), 0o644))
	require.NoError(t, projects.Register(root, bad))
	out := runListCapture(t, global, func(cmd *cobra.Command) { require.NoError(t, cmd.Flags().Set("all-projects", "true")) })
	require.Equal(t, 1, strings.Count(out, "unreadable:"))
}

// TestSessionsListAllProjectsSkipsMissingAndNonDirectoriesAndOmitsProjectJSON ensures absent registered stores never yield rows.
func TestSessionsListAllProjectsSkipsMissingAndNonDirectoriesAndOmitsProjectJSON(t *testing.T) {
	// Breaks if missing or non-directory stores appear in table or JSON output.
	global := cmdtest.IsolateConfigEnvForTests(t)
	t.Setenv("RUSH_GLOBAL_DIR", "")
	t.Setenv("RUSH_GLOBAL_DATA", filepath.Join(global, "data"))
	t.Setenv("RUSH_GLOBAL_CONFIG", filepath.Join(global, "config"))
	root := filepath.Join(global, "projects")
	require.NoError(t, os.MkdirAll(root, 0o755))
	missing := filepath.Join(global, "missing-data")
	file := filepath.Join(global, "not-a-directory")
	require.NoError(t, os.WriteFile(file, []byte("x"), 0o600))
	list, err := projects.Load()
	require.NoError(t, err)
	list.Projects = append(list.Projects, projects.Project{Path: filepath.Join(root, "missing"), DataDir: missing}, projects.Project{Path: filepath.Join(root, "file"), DataDir: file})
	require.NoError(t, projects.Save(list))

	table := runListCapture(t, root, func(cmd *cobra.Command) { require.NoError(t, cmd.Flags().Set("all-projects", "true")) })
	require.Equal(t, 1, len(strings.Split(strings.TrimSpace(table), "\n")))
	jsonOut := runListCapture(t, root, func(cmd *cobra.Command) {
		require.NoError(t, cmd.Flags().Set("all-projects", "true"))
		require.NoError(t, cmd.Flags().Set("json", "true"))
	})
	require.Empty(t, jsonOut)
}

// TestSessionsListCmdRun_StatusHonorsConfiguredDataDir is the regression test
// for task #233 finding 1: the status computation (backing `sessions list`'s
// STATUS column) used to compute locksDir as
// filepath.Join(ResolveCwd(cmd), ".rush", "locks"), completely ignoring
// --data-dir / a configured data_directory, even though sessionsListCmd's
// RunE had already resolved the correct value onto `a` via setupApp. This is
// the same bug class already fixed for `sessions kill` / `sessions reset
// --force` (task #219/#224) and `sessions locks` (task #231).
//
// This creates a real session, writes a lock file at the path the FIX
// computes (<configured-data-dir>/locks/session-<id>.lock) naming this test
// process's own live PID, runs the real sessionsListCmd.RunE, and asserts
// the STATUS column reports "running" for that session — not blank, which is
// what the pre-fix code would show since it was looking in the wrong,
// cwd-based directory that has no lock file at all.
func TestSessionsListCmdRun_StatusHonorsConfiguredDataDir(t *testing.T) {
	a, workDir, dataDir := isolatedListEnvWithConfiguredDataDir(t)

	ctx := context.Background()
	sess, err := a.Sessions.CreateWithID(ctx, "list-status-configured-datadir", "regression title")
	require.NoError(t, err)

	cmdtest.WriteLockFileAt(t, dataDir, sess.ID, os.Getpid())

	// Sanity: the WRONG (pre-fix) path must not exist, so a blank STATUS
	// column can never be confused with a real find.
	wrongPath := filepath.Join(workDir, ".rush", "locks", "session-"+sessionfacts.SessionLockStem(sess.ID)+".lock")
	_, wrongStatErr := os.Stat(wrongPath)
	require.True(t, os.IsNotExist(wrongStatErr))

	// SessionsListCmd.RunE creates its own full App. Release the seed App's
	// process-wide MCP owner before invoking the command so the lifetimes do
	// not overlap.
	a.Shutdown()

	stdout := cmdtest.CaptureStdout(t, func() {
		runErr := sessionsListCmd.RunE(sessionsListCmd, nil)
		require.NoError(t, runErr)
	})
	t.Logf("sessions list stdout:\n%s", stdout)

	require.Contains(t, stdout, sess.ID[:8],
		"listing must include the seeded session")

	// Find the row for our session and assert its STATUS column says
	// "running" (our own PID is alive) rather than being blank/dash, which
	// is what the pre-fix cwd-based lookup would produce since it never
	// finds the lock file seeded at the configured data dir.
	found := false
	for _, line := range strings.Split(stdout, "\n") {
		if !strings.Contains(line, sess.ID[:8]) {
			continue
		}
		found = true
		require.Contains(t, line, "running",
			"STATUS column must show running — fix must look up the lock at the configured data dir, not a cwd-based guess")
	}
	require.True(t, found, "expected to find the seeded session's row in the table output")
}

// NOTE (M7 move): TestSessionLockFact_AgedLockWithLivePIDIsHeld left this
// file with the locks lane (internal/serve/cmd/sessions/live/locks) and keeps
// its assertion unchanged there: an alive recorded PID reads held ("running")
// whatever the lock's age (D10 -- the #241 MaxPidFallbackAge bound is gone).
// The list route's own held-lock STATUS assertion stays above.
//
// TestSessionsListCmdRun_LiveDescendantIsDelegatingNotDone is the regression
// test for the observed production bug: `rush sessions list` classified the
// parent/root session as done merely because its per-turn session lock was
// released (stale lock) — while an implementation sub-agent session was
// still working and the outer `rush run` process was still alive waiting on
// it.
//
// The fixture mirrors that sequence exactly:
//   - a parent session whose lock file is stale (names a dead PID, aged
//     past LockStaleDuration) and whose last assistant message finished
//     with end_turn — the shape the pre-classifier reclassification turned into "done";
//   - a REAL live batch delegation (owner=parent, the task child carrying
//     the child-session link), reserved through the production BatchStore
//     APIs -- the durable-state descendant walk (child_session_id, not
//     parent_session_id).
//
// Pre-fix the parent's STATUS column read "done". With the cross-process
// descendant walk it must read "delegating" instead — and fall back once
// the delegation root is terminal.
func TestSessionsListCmdRun_LiveDescendantIsDelegatingNotDone(t *testing.T) {
	a, _, dataDir := isolatedListEnvWithConfiguredDataDir(t)

	ctx := context.Background()
	parent, err := a.Sessions.CreateWithID(ctx, "list-desc-parent", "parent waiting on sub-agent")
	require.NoError(t, err)
	child, err := a.Sessions.CreateTaskSession(ctx, "list-desc-child", parent.ID, "implementation sub-agent")
	require.NoError(t, err)

	// The parent's per-turn lock: stale (dead PID, aged heartbeat) with a
	// clean end_turn finish — the pre-classifier "done" shape.
	parentLock := cmdtest.WriteLockFileAt(t, dataDir, parent.ID, 999999)
	cmdtest.BackDateLock(t, parentLock)

	cmdtest.AddFinishedAssistant(t, a.Messages, parent.ID, message.FinishReasonEndTurn)

	// A REAL live delegation fact: a live batch root whose task child
	// carries the child-session link -- exactly like a sub-agent still
	// working in another process. The delegation shape is the lane's
	// constraint-valid Reserve seed (root + task child with the
	// ChildSessionID in the reservation Values); a bare root has no task
	// row to carry the link.
	cmdtest.ClaimDelegation(t, a, parent.ID, "delegate-1", child.ID)

	// SessionsListCmd.RunE creates its own full App. Release the seed App's
	// process-wide MCP owner before invoking the command so the lifetimes
	// do not overlap. The delegation's host lock stays held: the seed
	// HostStore from claimDelegation stays open until cleanup, so the
	// command's host probe reads the host alive (no second acquire:
	// holdSeedHost would contend with the held lock).
	a.Shutdown()

	runList := func() string {
		stdout := cmdtest.CaptureStdout(t, func() {
			runErr := sessionsListCmd.RunE(sessionsListCmd, nil)
			require.NoError(t, runErr)
		})
		return stdout
	}
	// statusRowFor returns the table row for the given session ID prefix.
	statusRowFor := func(stdout, idPrefix string) string {
		for _, line := range strings.Split(stdout, "\n") {
			if strings.Contains(line, idPrefix) {
				return line
			}
		}
		return ""
	}

	// Phase 1: delegation row running (host alive) → parent must NOT read done.
	phase1 := runList()
	t.Logf("sessions list (delegation row running):\n%s", phase1)

	parentRow := statusRowFor(phase1, parent.ID[:8])
	require.NotEmpty(t, parentRow, "the parent session must be listed")
	require.Contains(t, parentRow, "delegating",
		"a parent with a live delegation must show delegating, never done — the observed bug")
	require.NotContains(t, parentRow, "done",
		"nothing may report done while a descendant session has live work")
	require.NotContains(t, parentRow, "crashed",
		"the stale-lock + clean-finish parent is not a crash; it is waiting on its sub-agent")
	// The sub-agent session itself is not a top-level row. Assert the CHILD's
	// full id: its 8-char prefix ("list-desc") is also a prefix of the
	// PARENT's id ("list-desc-parent"), so the parent row would trip a
	// prefix-scoped NotContains even though no child row leaked.
	require.NotContains(t, phase1, child.ID,
		"child sessions are filtered out of sessions list")

	// Phase 2: the delegation root reaches a terminal state → the parent's
	// status falls back. The seed app is shut down, so write through a fresh
	// connection (the settle UPDATE needs no host identity, unlike Project).
	freshConn, err := cmdtest.DBConnectForTest(t, dataDir)
	require.NoError(t, err)
	ownerDB := cmdtest.FreshOwnerDB(t, dataDir, freshConn, parent.ID)
	res, err := ownerDB.ExecContext(ctx,
		`UPDATE batch_nodes SET state = 'completed', control_state = 'none', updated_at = ?
		 WHERE owner_session_id = ? AND (tool_call_id = ? OR root_id IN
			 (SELECT root_id FROM batch_nodes WHERE owner_session_id = ? AND tool_call_id = ?))`,
		time.Now().Unix(), parent.ID, "delegate-1", parent.ID, "delegate-1")
	require.NoError(t, err)
	rows, err := res.RowsAffected()
	require.NoError(t, err)
	// Exactly 2 rows: the root row (tool_call_id = 'delegate-1') and its one
	// task child (tool_call_id NULL, root_id = the root, so it matches the
	// root_id IN (...) arm). Reserve writes tool_call_id/input_hash on the
	// ROOT only (batch_store.go batchInsertTree: children get NULL), so no
	// other row of the owner can match.
	require.EqualValues(t, 2, rows,
		"the settle UPDATE must touch exactly the delegation root and its single task child")

	phase2 := runList()
	t.Logf("sessions list (delegation row terminal):\n%s", phase2)
	parentRow = statusRowFor(phase2, parent.ID[:8])
	require.NotEmpty(t, parentRow)
	// CHANGED VERDICT (R-ACT-2, D3): with the delegation terminal the parent
	// has a recorded dead lock PID and no live work -- a crash, whatever the
	// end_turn finish of a previous turn. The old expectation ("done", via
	// the finish-based reclassification) is gone.
	require.Contains(t, parentRow, "crashed",
		"with no live descendant the recorded dead PID is the parent's own crash")
	require.NotContains(t, parentRow, "delegating",
		"delegating must be driven by LIVE work, not by the mere existence of a past delegation")
}
