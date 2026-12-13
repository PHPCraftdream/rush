package sessscan

// Task #402 lane 1 regressions for `sessions list` on the strictly
// read-only store observer:
//   - a held writer-init lock (the blocking AcquireFileLock setupApp takes
//     on cold start) cannot delay it, and the correct rows still come back;
//   - a relative --cwd resolves once per command and selects the same
//     store as the absolute spelling;
//   - a workspace settings lock refuses a wrong --password read-only, with
//     the same command_denied audit event, and passes with the correct or
//     no password.

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/PHPCraftdream/rush/internal/config"
	"github.com/PHPCraftdream/rush/internal/config/store/settings"
	"github.com/PHPCraftdream/rush/internal/kit/fs/filelock"
	"github.com/PHPCraftdream/rush/internal/serve/cmd/cli/cmdtest"
	"github.com/PHPCraftdream/rush/internal/serve/cmd/sessions/sessobs"
	coresession "github.com/PHPCraftdream/rush/internal/session/service"
	"github.com/PHPCraftdream/rush/internal/store/db"
	"github.com/PHPCraftdream/rush/internal/store/message"
	"github.com/stretchr/testify/require"
)

// runBounded runs fn on its own goroutine so a reverted observer (a path
// that blocks forever in setupApp's writer-init AcquireFileLock) fails the
// test at the bound instead of hanging the whole suite. On timeout the
// worker goroutine cannot be force-killed (it is blocked in a kernel lock
// wait) — the test fails red and reports the bound, which is the point.
func runBounded(t *testing.T, bound time.Duration, name string, fn func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		fn()
	}()
	select {
	case <-done:
	case <-time.After(bound):
		t.Fatalf("%s did not return within %s: the observer path is blocking (reverted to setupApp?)", name, bound)
	}
}

// seedLockedWorkspace plants a workspace-local settings lock (sync_rev) in
// workDir/.rush/rush.json and returns its password.
func seedLockedWorkspace(t *testing.T, workDir, password string) {
	t.Helper()
	doc := `{"providers":{"zai":{"api_key":"k"}},"sync_rev":"` + config.HashPassword(password) + `"}`
	require.NoError(t, os.MkdirAll(filepath.Join(workDir, ".rush"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(workDir, ".rush", "rush.json"), []byte(doc), 0o600))
}

func TestSessionsList_RunE_UnderHeldWriterInitLock(t *testing.T) {
	// Build the command before the seed helper runs: both register the
	// json flag on the shared definition, so the order is load-bearing.
	listCmd := NewSessionsListCmd()

	// Isolate config, seed a real store at a configured data dir via the
	// production setup (the helper the datadir regression uses), then
	// release the seed App before the observer path runs.
	a, _, dataDir := isolatedListEnvWithConfiguredDataDir(t)

	sess, err := a.Sessions.CreateWithID(context.Background(), "observer-writer-init", "row under a held writer-init lock")
	require.NoError(t, err)
	a.Shutdown()

	if listCmd.Flags().Lookup("debug") == nil {
		listCmd.Flags().Bool("debug", false, "")
	}
	if listCmd.Flags().Lookup("data-dir") == nil {
		listCmd.Flags().String("data-dir", "", "")
	}
	require.NoError(t, listCmd.Flags().Set("data-dir", dataDir))

	// Hold the exact lock setupApp blocks on: <dataDir>/writer-init.lock.
	lk, err := filelock.TryAcquireFileLock(filepath.Join(dataDir, "writer-init.lock"))
	require.NoError(t, err, "test must hold the writer-init lock itself")
	defer func() { _ = lk.Release() }()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	listCmd.SetContext(ctx)

	started := time.Now()
	var stdout string
	runBounded(t, 20*time.Second, "sessions list under a held writer-init lock", func() {
		stdout = cmdtest.CaptureStdout(t, func() {
			require.NoError(t, listCmd.RunE(listCmd, nil))
		})
	})
	require.Less(t, time.Since(started), 20*time.Second,
		"the observer path must not wait on the writer-init lock")
	require.True(t, strings.Contains(stdout, sess.ID[:8]),
		"listing under a held writer-init lock must still return the seeded row; got:\n%s", stdout)
}

func TestSessionsList_RunE_RelativeCwdSelectsSameStore(t *testing.T) {
	listCmd := NewSessionsListCmd()

	tmp := cmdtest.IsolateConfigEnvForTests(t)
	base := filepath.Join(tmp, "base")
	ws := filepath.Join(base, "ws")
	require.NoError(t, os.MkdirAll(ws, 0o755))
	dataDir := filepath.Join(tmp, "relative-cwd-data")

	// Seed through a writable handle, then release it.
	ctx := context.Background()
	conn, err := db.Connect(ctx, dataDir)
	require.NoError(t, err)
	svc := coresession.NewService(db.New(conn), conn)
	sess, err := svc.CreateWithID(ctx, "relative-cwd-row", "seeded for the relative cwd run")
	require.NoError(t, err)
	require.NoError(t, db.Release(dataDir))

	if listCmd.Flags().Lookup("debug") == nil {
		listCmd.Flags().Bool("debug", false, "")
	}
	if listCmd.Flags().Lookup("data-dir") == nil {
		listCmd.Flags().String("data-dir", "", "")
	}
	require.NoError(t, listCmd.Flags().Set("data-dir", dataDir))
	if listCmd.Flags().Lookup("cwd") == nil {
		listCmd.Flags().String("cwd", "", "")
	}

	orig, err := os.Getwd()
	require.NoError(t, err)
	require.NoError(t, os.Chdir(base))
	t.Cleanup(func() { _ = os.Chdir(orig) })

	for _, tc := range []struct{ name, cwd string }{
		{"relative cwd", "ws"},
		{"absolute cwd", ws},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.NoError(t, listCmd.Flags().Set("cwd", tc.cwd))
			listCmd.SetContext(context.Background())
			stdout := cmdtest.CaptureStdout(t, func() {
				require.NoError(t, listCmd.RunE(listCmd, nil))
			})
			require.Contains(t, stdout, sess.ID[:8],
				"%s must select the explicit store and list the seeded row; got:\n%s", tc.name, stdout)
			// ResolveCwd moved the process; move back for TempDir cleanup.
			require.NoError(t, os.Chdir(base))
		})
	}
}

func TestSessionsList_RunE_PasswordGateReadOnly(t *testing.T) {
	listCmd := NewSessionsListCmd()

	tmp := cmdtest.IsolateConfigEnvForTests(t)
	ws := filepath.Join(tmp, "ws")
	require.NoError(t, os.MkdirAll(ws, 0o755))
	seedLockedWorkspace(t, ws, "wspass")
	dataDir := filepath.Join(tmp, "pw-data")

	ctx := context.Background()
	conn, err := db.Connect(ctx, dataDir)
	require.NoError(t, err)
	svc := coresession.NewService(db.New(conn), conn)
	sess, err := svc.CreateWithID(ctx, "pw-gate-row", "seeded for the password gate")
	require.NoError(t, err)
	require.NoError(t, db.Release(dataDir))

	for _, flag := range []string{"debug", "data-dir", "cwd", "password"} {
		if listCmd.Flags().Lookup(flag) == nil {
			listCmd.Flags().String(flag, "", "")
		}
	}
	require.NoError(t, listCmd.Flags().Set("data-dir", dataDir))
	require.NoError(t, listCmd.Flags().Set("cwd", ws))

	orig, err := os.Getwd()
	require.NoError(t, err)
	require.NoError(t, os.Chdir(tmp))
	t.Cleanup(func() { _ = os.Chdir(orig) })

	t.Run("wrong local password refused read-only", func(t *testing.T) {
		require.NoError(t, listCmd.Flags().Set("password", "wrong"))
		listCmd.SetContext(context.Background())
		var runErr error
		cmdtest.CaptureStdout(t, func() {
			runErr = listCmd.RunE(listCmd, nil)
		})
		require.Error(t, runErr, "a wrong password must refuse the command")
		require.ErrorIs(t, runErr, settings.ErrWrongPassword,
			"the refusal must be the same ErrWrongPassword the writer path returns")
		// The same command_denied audit event the writer path records,
		// in the isolated global data dir.
		matches, _ := filepath.Glob(filepath.Join(tmp, "global-data", "audit-*.jsonl"))
		require.NotEmpty(t, matches, "the refusal must write the audit event")
		auditBytes, err := os.ReadFile(matches[len(matches)-1])
		require.NoError(t, err)
		require.Contains(t, string(auditBytes), "command_denied")
		require.Contains(t, string(auditBytes), "wrong password")
	})

	t.Run("correct password passes", func(t *testing.T) {
		require.NoError(t, listCmd.Flags().Set("password", "wspass"))
		listCmd.SetContext(context.Background())
		stdout := cmdtest.CaptureStdout(t, func() {
			require.NoError(t, listCmd.RunE(listCmd, nil))
		})
		require.Contains(t, stdout, sess.ID[:8])
	})

	t.Run("no password passes", func(t *testing.T) {
		require.NoError(t, listCmd.Flags().Set("password", ""))
		listCmd.SetContext(context.Background())
		stdout := cmdtest.CaptureStdout(t, func() {
			require.NoError(t, listCmd.RunE(listCmd, nil))
		})
		require.Contains(t, stdout, sess.ID[:8])
	})
}

func TestSessionsList_RunE_DeadHostOrphanChangesNoRows(t *testing.T) {
	listCmd := NewSessionsListCmd()
	tmp := cmdtest.IsolateConfigEnvForTests(t)
	ws := filepath.Join(tmp, "ws")
	require.NoError(t, os.MkdirAll(ws, 0o755))
	dataDir := filepath.Join(tmp, "list-orphan-data")

	ctx := context.Background()
	conn, err := db.Connect(ctx, dataDir)
	require.NoError(t, err)
	q := db.New(conn)
	svc := coresession.NewService(q, conn)
	sess, err := svc.CreateWithID(ctx, "list-orphan-owner", "repairable interrupted work")
	require.NoError(t, err)
	// Repairable interrupted evidence the writer's startup recovery would
	// act on: an unfinished assistant message and a driver marker naming
	// a host whose lock cannot exist.
	_, err = message.NewService(q).Create(ctx, sess.ID, message.CreateMessageParams{
		Role: message.Assistant, Parts: []message.ContentPart{message.TextContent{Text: "half-finished"}},
	})
	require.NoError(t, err)
	_, err = conn.ExecContext(ctx,
		"INSERT INTO session_drivers (session_id, host_id, pid, claimed_at) VALUES ('list-orphan-owner', 'dead-host-list-probe', 999999, 0)")
	require.NoError(t, err)
	require.NoError(t, db.Release(dataDir))

	base, err := sessobs.Open(ctx, dataDir)
	require.NoError(t, err)
	sessionsBefore, err := base.App.Sessions.List(ctx)
	require.NoError(t, err)
	msgsBefore, err := base.App.Messages.List(ctx, sess.ID)
	require.NoError(t, err)
	base.Close()

	for _, flag := range []string{"debug", "data-dir", "cwd"} {
		if listCmd.Flags().Lookup(flag) == nil {
			listCmd.Flags().String(flag, "", "")
		}
	}
	require.NoError(t, listCmd.Flags().Set("data-dir", dataDir))
	if listCmd.Flags().Lookup("cwd") == nil {
		listCmd.Flags().String("cwd", "", "")
	}
	require.NoError(t, listCmd.Flags().Set("cwd", ws))
	listCmd.SetContext(context.Background())

	origDir, err := os.Getwd()
	require.NoError(t, err)
	var stdout string
	runBounded(t, 20*time.Second, "sessions list on repairable orphaned work", func() {
		stdout = cmdtest.CaptureStdout(t, func() {
			require.NoError(t, listCmd.RunE(listCmd, nil))
		})
	})
	// ResolveCwd moved the process into ws; move back so TempDir cleanup
	// can remove the fixture on Windows.
	require.NoError(t, os.Chdir(origDir))
	require.Contains(t, stdout, sess.ID[:8], "the orphaned session must still be listed; got:\n%s", stdout)

	after, err := sessobs.Open(ctx, dataDir)
	require.NoError(t, err)
	defer after.Close()
	sessionsAfter, err := after.App.Sessions.List(ctx)
	require.NoError(t, err)
	msgsAfter, err := after.App.Messages.List(ctx, sess.ID)
	require.NoError(t, err)
	require.Len(t, sessionsAfter, len(sessionsBefore), "list must not change session rows")
	require.Len(t, msgsAfter, len(msgsBefore), "list must not prune or repair message rows")
}

// Task #402 P: with no --data-dir, the store must be selected through the
// project config found under the resolved cwd — resolved exactly once per
// command. A path that resolves --cwd twice (the second time from the
// already-chdir'd directory) reads the project config from
// <ws>/<cwd-flag>/ instead and falls back to the default data dir, where no
// store exists, so the command fails.
func TestSessionsList_RunE_RelativeCwdProjectConfigDataDir(t *testing.T) {
	listCmd := NewSessionsListCmd()

	tmp := cmdtest.IsolateConfigEnvForTests(t)
	base := filepath.Join(tmp, "base")
	ws := filepath.Join(base, "ws")
	require.NoError(t, os.MkdirAll(filepath.Join(ws, ".rush"), 0o755))
	dataDir := filepath.Join(tmp, "pcfg-relative-data")

	ctx := context.Background()
	conn, err := db.Connect(ctx, dataDir)
	require.NoError(t, err)
	svc := coresession.NewService(db.New(conn), conn)
	sess, err := svc.CreateWithID(ctx, "pcfg-relative-row", "seeded for the project-config relative cwd run")
	require.NoError(t, err)
	require.NoError(t, db.Release(dataDir))

	doc := `{"options":{"data_directory":` + strconv.Quote(dataDir) + `}}`
	require.NoError(t, os.WriteFile(filepath.Join(ws, ".rush", "rush.json"), []byte(doc), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(ws, "rush.json"), []byte(doc), 0o600))

	for _, flag := range []string{"debug", "data-dir", "cwd"} {
		if listCmd.Flags().Lookup(flag) == nil {
			listCmd.Flags().String(flag, "", "")
		}
	}
	require.NoError(t, listCmd.Flags().Set("data-dir", ""))

	orig, err := os.Getwd()
	require.NoError(t, err)
	require.NoError(t, os.Chdir(base))
	t.Cleanup(func() { _ = os.Chdir(orig) })

	require.NoError(t, listCmd.Flags().Set("cwd", "ws"))
	listCmd.SetContext(context.Background())
	stdout := cmdtest.CaptureStdout(t, func() {
		require.NoError(t, listCmd.RunE(listCmd, nil),
			"the relative --cwd must resolve once and select the store named by ws's project config")
	})
	require.Contains(t, stdout, sess.ID[:8])
	// ResolveCwd moved the process; move back for TempDir cleanup.
	require.NoError(t, os.Chdir(base))
}
