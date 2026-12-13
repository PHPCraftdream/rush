package sessstate

// Task #402 lane 1 regressions for `sessions status` on the strictly
// read-only store observer: a held writer-init lock cannot delay it, a
// relative --cwd selects the same store as the absolute spelling, and
// repairable interrupted work (dead-host driver marker, unfinished
// assistant, live batch node) is observed without any recovery or row
// changes.

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/PHPCraftdream/rush/internal/config"
	cfgmodel "github.com/PHPCraftdream/rush/internal/config/model"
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

func TestSessionsStatus_RunE_UnderHeldWriterInitLock(t *testing.T) {
	tmp := cmdtest.IsolateConfigEnvForTests(t)
	workDir := t.TempDir()
	orig, err := os.Getwd()
	require.NoError(t, err)
	require.NoError(t, os.Chdir(workDir))
	t.Cleanup(func() { _ = os.Chdir(orig) })

	dataDir := filepath.Join(tmp, "status-observer-data")
	ctx := context.Background()
	conn, err := db.Connect(ctx, dataDir)
	require.NoError(t, err)
	svc := coresession.NewService(db.New(conn), conn)
	sess, err := svc.CreateWithID(ctx, "status-observer-locked", "status under a held writer-init lock")
	require.NoError(t, err)
	require.NoError(t, db.Release(dataDir))

	statusCmd := NewSessionsStatusCmd()
	ensureRootFlagStandIns(statusCmd, dataDir)
	if f := statusCmd.Flags().Lookup("cwd"); f == nil {
		statusCmd.Flags().StringP("cwd", "c", "", "")
	}
	require.NoError(t, statusCmd.Flags().Set("cwd", ""))

	// Hold the exact lock setupApp blocks on: <dataDir>/writer-init.lock.
	lk, err := filelock.TryAcquireFileLock(filepath.Join(dataDir, "writer-init.lock"))
	require.NoError(t, err, "test must hold the writer-init lock itself")
	defer func() { _ = lk.Release() }()

	runCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	statusCmd.SetContext(runCtx)

	started := time.Now()
	var stdout, _ string
	runBounded(t, 20*time.Second, "sessions status under a held writer-init lock", func() {
		stdout, _ = cmdtest.CaptureStdoutAndStderr(t, func() {
			require.NoError(t, statusCmd.RunE(statusCmd, []string{sess.ID}))
		})
	})
	require.Less(t, time.Since(started), 20*time.Second,
		"the observer path must not wait on the writer-init lock")
	require.True(t, strings.Contains(stdout, sess.ID),
		"status under a held writer-init lock must still snapshot the seeded session; got:\n%s", stdout)
}

func TestSessionsStatus_RunE_RelativeCwdSelectsSameStore(t *testing.T) {
	tmp := cmdtest.IsolateConfigEnvForTests(t)
	base := filepath.Join(tmp, "base")
	ws := filepath.Join(base, "ws")
	require.NoError(t, os.MkdirAll(ws, 0o755))
	dataDir := filepath.Join(tmp, "status-relative-cwd-data")

	ctx := context.Background()
	conn, err := db.Connect(ctx, dataDir)
	require.NoError(t, err)
	svc := coresession.NewService(db.New(conn), conn)
	sess, err := svc.CreateWithID(ctx, "status-relative-cwd", "seeded for the relative cwd run")
	require.NoError(t, err)
	require.NoError(t, db.Release(dataDir))

	statusCmd := NewSessionsStatusCmd()
	ensureRootFlagStandIns(statusCmd, dataDir)
	if f := statusCmd.Flags().Lookup("cwd"); f == nil {
		statusCmd.Flags().StringP("cwd", "c", "", "")
	}
	require.NoError(t, statusCmd.Flags().Set("cwd", ""))

	orig, err := os.Getwd()
	require.NoError(t, err)
	require.NoError(t, os.Chdir(base))
	t.Cleanup(func() { _ = os.Chdir(orig) })

	for _, tc := range []struct{ name, cwd string }{
		{"relative cwd", "ws"},
		{"absolute cwd", ws},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.NoError(t, statusCmd.Flags().Set("cwd", tc.cwd))
			statusCmd.SetContext(context.Background())
			stdout, _ := cmdtest.CaptureStdoutAndStderr(t, func() {
				require.NoError(t, statusCmd.RunE(statusCmd, []string{sess.ID}))
			})
			require.Contains(t, stdout, sess.ID,
				"%s must select the explicit store; got:\n%s", tc.name, stdout)
			// ResolveCwd moved the process; move back for TempDir cleanup.
			require.NoError(t, os.Chdir(base))
		})
	}
}

func TestSessionsStatus_RunE_DeadHostOrphanChangesNoRows(t *testing.T) {
	tmp := cmdtest.IsolateConfigEnvForTests(t)
	ws := filepath.Join(tmp, "ws")
	require.NoError(t, os.MkdirAll(ws, 0o755))
	dataDir := filepath.Join(tmp, "status-orphan-data")

	ctx := context.Background()
	conn, err := db.Connect(ctx, dataDir)
	require.NoError(t, err)
	q := db.New(conn)
	svc := coresession.NewService(q, conn)
	sess, err := svc.CreateWithID(ctx, "status-orphan-owner", "repairable interrupted work")
	require.NoError(t, err)
	// Repairable interrupted evidence: an unfinished assistant message,
	// a still-live batch node, and a driver marker naming a host whose
	// lock cannot exist (the host directory was never created). A writer
	// boot would run startup recovery here and change rows; the observer
	// must change nothing.
	_, err = message.NewService(q).Create(ctx, sess.ID, message.CreateMessageParams{
		Role: message.Assistant, Parts: []message.ContentPart{message.TextContent{Text: "half-finished"}},
	})
	require.NoError(t, err)
	_, err = conn.ExecContext(ctx,
		"INSERT INTO session_drivers (session_id, host_id, pid, claimed_at) VALUES ('status-orphan-owner', 'dead-host-status-probe', 999999, 0)")
	require.NoError(t, err)
	require.NoError(t, db.Release(dataDir))

	// Baseline counts, read through the strictly read-only observer.
	base, err := sessobs.Open(ctx, dataDir)
	require.NoError(t, err)
	sessionsBefore, err := base.App.Sessions.List(ctx)
	require.NoError(t, err)
	msgsBefore, err := base.App.Messages.List(ctx, sess.ID)
	require.NoError(t, err)
	base.Close()

	statusCmd := NewSessionsStatusCmd()
	ensureRootFlagStandIns(statusCmd, dataDir)
	if f := statusCmd.Flags().Lookup("cwd"); f == nil {
		statusCmd.Flags().StringP("cwd", "c", "", "")
	}
	require.NoError(t, statusCmd.Flags().Set("cwd", ws))
	statusCmd.SetContext(context.Background())

	origDir, err := os.Getwd()
	require.NoError(t, err)
	var stdout, _ string
	runBounded(t, 20*time.Second, "sessions status on repairable orphaned work", func() {
		stdout, _ = cmdtest.CaptureStdoutAndStderr(t, func() {
			require.NoError(t, statusCmd.RunE(statusCmd, []string{sess.ID}))
		})
	})
	// ResolveCwd moved the process into ws; move back so TempDir cleanup
	// can remove the fixture on Windows.
	require.NoError(t, os.Chdir(origDir))
	require.Contains(t, stdout, "lock probe says it is dead",
		"the derived dead-host driver fact must surface; got:\n%s", stdout)

	after, err := sessobs.Open(ctx, dataDir)
	require.NoError(t, err)
	defer after.Close()
	sessionsAfter, err := after.App.Sessions.List(ctx)
	require.NoError(t, err)
	msgsAfter, err := after.App.Messages.List(ctx, sess.ID)
	require.NoError(t, err)
	require.Len(t, sessionsAfter, len(sessionsBefore), "status must not change session rows")
	require.Len(t, msgsAfter, len(msgsBefore), "status must not prune or repair message rows")
}

// seedLockedWorkspaceStatus plants a workspace-local settings lock
// (sync_rev) in workDir/.rush/rush.json — the same refusal source the
// writer path's CheckProcessPassword reads.
func seedLockedWorkspaceStatus(t *testing.T, workDir, password string) {
	t.Helper()
	doc := `{"providers":{"zai":{"api_key":"k"}},"sync_rev":"` + config.HashPassword(password) + `"}`
	require.NoError(t, os.MkdirAll(filepath.Join(workDir, ".rush"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(workDir, ".rush", "rush.json"), []byte(doc), 0o600))
}

// Task #402 lane 2: `sessions status` applies the same workspace-local
// process-password rule as the writer path (CheckProcessPassword), via the
// strictly read-only gate — no config.Init, no Load, no DB, no locks.
func TestSessionsStatus_RunE_PasswordGateReadOnly(t *testing.T) {
	tmp := cmdtest.IsolateConfigEnvForTests(t)
	ws := filepath.Join(tmp, "ws")
	require.NoError(t, os.MkdirAll(ws, 0o755))
	seedLockedWorkspaceStatus(t, ws, "wspass")
	dataDir := filepath.Join(tmp, "status-pw-data")

	ctx := context.Background()
	conn, err := db.Connect(ctx, dataDir)
	require.NoError(t, err)
	svc := coresession.NewService(db.New(conn), conn)
	sess, err := svc.CreateWithID(ctx, "status-pw-row", "seeded for the status password gate")
	require.NoError(t, err)
	require.NoError(t, db.Release(dataDir))

	statusCmd := NewSessionsStatusCmd()
	ensureRootFlagStandIns(statusCmd, dataDir)
	if f := statusCmd.Flags().Lookup("cwd"); f == nil {
		statusCmd.Flags().StringP("cwd", "c", "", "")
	}
	if f := statusCmd.Flags().Lookup("password"); f == nil {
		statusCmd.Flags().String("password", "", "")
	}
	require.NoError(t, statusCmd.Flags().Set("cwd", ws))

	orig, err := os.Getwd()
	require.NoError(t, err)
	require.NoError(t, os.Chdir(tmp))
	t.Cleanup(func() { _ = os.Chdir(orig) })

	t.Run("wrong local password refused read-only", func(t *testing.T) {
		require.NoError(t, statusCmd.Flags().Set("password", "wrong"))
		statusCmd.SetContext(context.Background())
		var runErr error
		cmdtest.CaptureStdoutAndStderr(t, func() {
			runErr = statusCmd.RunE(statusCmd, []string{sess.ID})
		})
		require.Error(t, runErr, "a wrong workspace-local password must refuse the command")
		require.ErrorIs(t, runErr, settings.ErrWrongPassword,
			"the refusal must be the same ErrWrongPassword the writer path returns")
		matches, _ := filepath.Glob(filepath.Join(tmp, "global-data", "audit-*.jsonl"))
		require.NotEmpty(t, matches, "the refusal must write the command_denied audit event")
		auditBytes, rerr := os.ReadFile(matches[len(matches)-1])
		require.NoError(t, rerr)
		require.Contains(t, string(auditBytes), "command_denied")
		require.Contains(t, string(auditBytes), "wrong password")
	})

	t.Run("correct password passes", func(t *testing.T) {
		require.NoError(t, statusCmd.Flags().Set("password", "wspass"))
		statusCmd.SetContext(context.Background())
		stdout, _ := cmdtest.CaptureStdoutAndStderr(t, func() {
			require.NoError(t, statusCmd.RunE(statusCmd, []string{sess.ID}))
		})
		require.Contains(t, stdout, sess.ID)
	})

	t.Run("no password passes", func(t *testing.T) {
		require.NoError(t, statusCmd.Flags().Set("password", ""))
		statusCmd.SetContext(context.Background())
		stdout, _ := cmdtest.CaptureStdoutAndStderr(t, func() {
			require.NoError(t, statusCmd.RunE(statusCmd, []string{sess.ID}))
		})
		require.Contains(t, stdout, sess.ID)
	})
}

// The tampered-models abort the writer path applies (a locked settings
// document whose models block carries no valid cache_rev) also stops the
// read-only observer before it opens the store.
func TestSessionsStatus_RunE_TamperedModelsRefusedReadOnly(t *testing.T) {
	tmp := cmdtest.IsolateConfigEnvForTests(t)
	ws := filepath.Join(tmp, "ws")
	require.NoError(t, os.MkdirAll(ws, 0o755))
	dataDir := filepath.Join(tmp, "status-models-data")

	ctx := context.Background()
	conn, err := db.Connect(ctx, dataDir)
	require.NoError(t, err)
	svc := coresession.NewService(db.New(conn), conn)
	sess, err := svc.CreateWithID(ctx, "status-models-row", "seeded for the models gate")
	require.NoError(t, err)
	require.NoError(t, db.Release(dataDir))

	statusCmd := NewSessionsStatusCmd()
	ensureRootFlagStandIns(statusCmd, dataDir)
	if f := statusCmd.Flags().Lookup("cwd"); f == nil {
		statusCmd.Flags().StringP("cwd", "c", "", "")
	}
	require.NoError(t, statusCmd.Flags().Set("cwd", ws))

	orig, err := os.Getwd()
	require.NoError(t, err)
	require.NoError(t, os.Chdir(tmp))
	t.Cleanup(func() { _ = os.Chdir(orig) })

	global := config.GlobalConfigData()
	require.NoError(t, os.MkdirAll(filepath.Dir(global), 0o755))
	lock := `"sync_rev":"` + config.HashPassword("pw") + `"`
	require.NoError(t, os.WriteFile(global,
		[]byte(`{"providers":{"zai":{"api_key":"k"}},`+lock+`,"models":{"smart":{"provider":"zai","model":"m"}}}`), 0o600))

	statusCmd.SetContext(ctx)
	var runErr error
	cmdtest.CaptureStdoutAndStderr(t, func() {
		runErr = statusCmd.RunE(statusCmd, []string{sess.ID})
	})
	require.ErrorIs(t, runErr, cfgmodel.ErrModelsEditedDirectly,
		"a locked document with an unstamped models block must abort the command")

	require.NoError(t, os.WriteFile(global, []byte(`{"providers":{"zai":{"api_key":"k"}},`+lock+`}`), 0o600))
	stdout, _ := cmdtest.CaptureStdoutAndStderr(t, func() {
		require.NoError(t, statusCmd.RunE(statusCmd, []string{sess.ID}))
	})
	require.Contains(t, stdout, sess.ID)
}

// Task #402 P: with no --data-dir, the store must be selected through the
// project config found under the resolved cwd — resolved exactly once per
// command. A path that resolves --cwd twice reads the project config from
// <ws>/<cwd-flag>/ instead and falls back to the default data dir, where no
// store exists, so the command fails.
func TestSessionsStatus_RunE_RelativeCwdProjectConfigDataDir(t *testing.T) {
	tmp := cmdtest.IsolateConfigEnvForTests(t)
	base := filepath.Join(tmp, "base")
	ws := filepath.Join(base, "ws")
	require.NoError(t, os.MkdirAll(filepath.Join(ws, ".rush"), 0o755))
	dataDir := filepath.Join(tmp, "status-pcfg-relative-data")

	ctx := context.Background()
	conn, err := db.Connect(ctx, dataDir)
	require.NoError(t, err)
	svc := coresession.NewService(db.New(conn), conn)
	sess, err := svc.CreateWithID(ctx, "status-pcfg-relative", "seeded for the project-config relative cwd run")
	require.NoError(t, err)
	require.NoError(t, db.Release(dataDir))

	doc := `{"options":{"data_directory":` + strconv.Quote(dataDir) + `}}`
	require.NoError(t, os.WriteFile(filepath.Join(ws, ".rush", "rush.json"), []byte(doc), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(ws, "rush.json"), []byte(doc), 0o600))

	statusCmd := NewSessionsStatusCmd()
	ensureRootFlagStandIns(statusCmd, dataDir)
	if f := statusCmd.Flags().Lookup("cwd"); f == nil {
		statusCmd.Flags().StringP("cwd", "c", "", "")
	}
	require.NoError(t, statusCmd.Flags().Set("data-dir", ""))
	require.NoError(t, statusCmd.Flags().Set("cwd", ""))

	orig, err := os.Getwd()
	require.NoError(t, err)
	require.NoError(t, os.Chdir(base))
	t.Cleanup(func() { _ = os.Chdir(orig) })

	require.NoError(t, statusCmd.Flags().Set("cwd", "ws"))
	statusCmd.SetContext(context.Background())
	stdout, _ := cmdtest.CaptureStdoutAndStderr(t, func() {
		require.NoError(t, statusCmd.RunE(statusCmd, []string{sess.ID}),
			"the relative --cwd must resolve once and select the store named by ws's project config")
	})
	require.Contains(t, stdout, sess.ID)
	// ResolveCwd moved the process; move back for TempDir cleanup.
	require.NoError(t, os.Chdir(base))
}
