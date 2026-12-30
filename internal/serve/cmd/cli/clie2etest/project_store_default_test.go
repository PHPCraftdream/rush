package clie2etest

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/PHPCraftdream/rush/internal/kit/sys/platform"
	"github.com/stretchr/testify/require"
)

// The real default: no switch, a binary that is not a test one. Fails if
// userStoreDefault, the flag check in userStore or HasLocalStore is dropped.
func TestProjectDataGoesToTheUserFolderByDefault(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "project-data")
	env := map[string]string{
		"RUSH_GLOBAL_DATA": filepath.Join(base, "global-data"), "RUSH_GLOBAL_CONFIG": filepath.Join(base, "global-config"),
		"RUSH_PROJECT_DATA_DIR": root, "RUSH_PROJECT_STORE": "", cliE2EDeployedEnv: "1",
	}
	rush := func(dir string, args ...string) string {
		t.Helper()
		require.NoError(t, os.MkdirAll(dir, 0o700))
		stdout, stderr, err := runCLIProcess(t, dir, cliE2EDispatch, args, env)
		require.NoError(t, err, stderr)
		return string(stdout)
	}
	db := func(dir string) string { return filepath.Join(dir, "rush_store_v1.db") }

	fresh := filepath.Join(base, "fresh")
	rush(fresh, "sessions", "locks")
	store, ok := readPointer(filepath.Join(fresh, ".rush", "project-store.json"))
	require.True(t, ok)
	require.Equal(t, filepath.Clean(root), filepath.Dir(store))
	require.FileExists(t, db(store))
	require.NoFileExists(t, db(filepath.Join(fresh, ".rush")))
	ignore, err := os.ReadFile(filepath.Join(fresh, ".rush", ".gitignore"))
	require.NoError(t, err)
	require.Contains(t, string(ignore), "\n*\n")

	// The flag moves new data into the project and names what stays behind.
	require.Contains(t, rush(fresh, "projects", "store", "project"), store)
	rush(fresh, "sessions", "locks")
	require.FileExists(t, db(filepath.Join(fresh, ".rush")))
	require.Contains(t, rush(fresh, "projects", "store", "user"), store)
	require.Contains(t, rush(fresh, "projects", "store"), store)

	// A flag set before the first run leaves the user folder alone.
	flagged := filepath.Join(base, "flagged")
	rush(flagged, "projects", "store", "project")
	rush(flagged, "sessions", "locks")
	require.FileExists(t, db(filepath.Join(flagged, ".rush")))
	require.NoFileExists(t, filepath.Join(flagged, ".rush", "project-store.json"))

	// Projects that already have sessions, or only settings, stay as they are.
	settled, configured := filepath.Join(base, "settled"), filepath.Join(base, "configured")
	env["RUSH_PROJECT_STORE"] = "0"
	rush(settled, "sessions", "locks")
	env["RUSH_PROJECT_STORE"] = ""
	require.NoError(t, os.MkdirAll(filepath.Join(configured, ".rush"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(configured, ".rush", "rush.json"), []byte("{}"), 0o600))
	for _, dir := range []string{settled, configured} {
		rush(dir, "sessions", "locks")
		require.FileExists(t, db(filepath.Join(dir, ".rush")))
		require.NoFileExists(t, filepath.Join(dir, ".rush", "project-store.json"))
	}
}

// The flag of the main checkout decides for its linked worktrees, wherever the
// command is given. Fails if SetLocalStoreFlag writes into the worktree itself.
func TestLinkedWorktreeFollowsTheMainStoreFlag(t *testing.T) {
	base := t.TempDir()
	main, worktree := filepath.Join(base, "main"), filepath.Join(base, "linked")
	require.NoError(t, os.MkdirAll(main, 0o700))
	for _, args := range [][]string{
		{"init"},
		{"-c", "user.name=E2E", "-c", "user.email=e2e@example.invalid", "commit", "--allow-empty", "-m", "root"},
		{"worktree", "add", "-b", "linked", worktree},
	} {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		cmd := platform.Command(ctx, "git", args...)
		cmd.Dir = main
		out, err := cmd.CombinedOutput()
		cancel()
		require.NoError(t, err, string(out))
	}
	env := map[string]string{
		"RUSH_GLOBAL_DATA": filepath.Join(base, "global-data"), "RUSH_GLOBAL_CONFIG": filepath.Join(base, "global-config"),
		"RUSH_PROJECT_DATA_DIR": filepath.Join(base, "project-data"), "RUSH_PROJECT_STORE": "", cliE2EDeployedEnv: "1",
	}
	for _, args := range [][]string{{"projects", "store", "project"}, {"sessions", "locks"}} {
		_, stderr, err := runCLIProcess(t, worktree, cliE2EDispatch, args, env)
		require.NoError(t, err, stderr)
	}
	require.FileExists(t, filepath.Join(main, ".rush", "rush_store_v1.db"))
	require.NoDirExists(t, filepath.Join(worktree, ".rush"))
	require.NoDirExists(t, filepath.Join(base, "project-data"))
}

// Runs that start together in a new project use one store. Fails if a lost
// rename of project.json or of the pointer falls back to <project>/.rush.
func TestConcurrentFirstRunsShareOneStore(t *testing.T) {
	base := t.TempDir()
	project := filepath.Join(base, "project")
	require.NoError(t, os.MkdirAll(project, 0o700))
	env := map[string]string{
		"RUSH_GLOBAL_DATA": filepath.Join(base, "global-data"), "RUSH_GLOBAL_CONFIG": filepath.Join(base, "global-config"),
		"RUSH_PROJECT_DATA_DIR": filepath.Join(base, "project-data"), "RUSH_PROJECT_STORE": "", cliE2EDeployedEnv: "1",
	}
	failures := make(chan string, 6)
	for range cap(failures) {
		go func() {
			_, stderr, err := runCLIProcess(t, project, cliE2EDispatch, []string{"sessions", "locks"}, env)
			if err == nil {
				stderr = ""
			}
			failures <- stderr
		}()
	}
	for range cap(failures) {
		require.Empty(t, <-failures)
	}
	require.NoFileExists(t, filepath.Join(project, ".rush", "rush_store_v1.db"))
	stores, err := filepath.Glob(filepath.Join(base, "project-data", "*", "rush_store_v1.db"))
	require.NoError(t, err)
	require.Len(t, stores, 1)
}
