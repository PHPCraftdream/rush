package clie2etest

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/PHPCraftdream/rush/internal/kit/sys/platform"
	"github.com/PHPCraftdream/rush/internal/store/db"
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

// Fails if userStore drops its one-line ResolveProjectPointer error return and silently falls back to <cwd>/.rush.
func TestMissingProjectStorePointerRefusesRunAndKeepsRepairPaths(t *testing.T) {
	base := t.TempDir()
	project := filepath.Join(base, "project with spaces")
	dataRoot := filepath.Join(base, "project data")
	for _, dir := range []string{project, dataRoot} {
		require.NoError(t, os.MkdirAll(dir, 0o700))
	}
	env := map[string]string{
		"RUSH_GLOBAL_DATA":      filepath.Join(base, "global data"),
		"RUSH_GLOBAL_CONFIG":    filepath.Join(base, "global config"),
		"RUSH_PROJECT_DATA_DIR": dataRoot,
		"RUSH_PROJECT_STORE":    "1",
		cliE2EDeployedEnv:       "1",
	}
	call := func(cwd string, args ...string) (string, string, error) {
		t.Helper()
		stdout, stderr, err := runCLIProcess(t, cwd, cliE2EDispatch, args, env)
		return string(stdout), stderr, err
	}
	_, stderr, err := call(project, "sessions", "locks")
	require.NoError(t, err, stderr)
	store, ok := readPointer(filepath.Join(project, ".rush", "project-store.json"))
	require.True(t, ok)
	seedProjectStoreSession(t, store, "old-session")
	pointerPath := filepath.Join(project, ".rush", "project-store.json")
	pointerBefore, err := os.ReadFile(pointerPath)
	require.NoError(t, err)
	backup := filepath.Join(base, "temporarily missing store")
	require.NoError(t, os.Rename(store, backup))
	projectEntries, err := os.ReadDir(filepath.Join(project, ".rush"))
	require.NoError(t, err)
	projectEntryNames := make([]string, len(projectEntries))
	for i, entry := range projectEntries {
		projectEntryNames[i] = entry.Name()
	}

	stdout, stderr, err := call(project, "run", "--role", "smart", "--session", "new-session", "gone")
	require.Error(t, err, "stdout: %s", stdout)
	collapsed := strings.Join(strings.Fields(stderr), "")
	require.Contains(t, collapsed, strings.ReplaceAll(store, " ", ""))
	require.Contains(t, collapsed, "restore")
	require.Contains(t, collapsed, "--data-dir")
	require.Contains(t, collapsed, "rushprojectsstoreproject")
	require.NoFileExists(t, filepath.Join(project, ".rush", "rush_store_v1.db"))
	dataEntries, err := os.ReadDir(dataRoot)
	require.NoError(t, err)
	require.Empty(t, dataEntries)
	projectEntriesAfter, err := os.ReadDir(filepath.Join(project, ".rush"))
	require.NoError(t, err)
	projectEntryNamesAfter := make([]string, len(projectEntriesAfter))
	for i, entry := range projectEntriesAfter {
		projectEntryNamesAfter[i] = entry.Name()
	}
	require.Equal(t, projectEntryNames, projectEntryNamesAfter)
	pointerAfter, err := os.ReadFile(pointerPath)
	require.NoError(t, err)
	require.Equal(t, pointerBefore, pointerAfter)

	stdout, stderr, err = call(project, "projects", "store")
	require.NoError(t, err, stderr)
	require.Contains(t, strings.Join(strings.Fields(stdout), ""), strings.ReplaceAll(store, " ", ""))
	require.Contains(t, strings.Join(strings.Fields(stdout), ""), "Brokenprojectstoretarget")
	stdout, stderr, err = call(project, "--help")
	require.NoError(t, err, stderr)
	require.NotEmpty(t, strings.TrimSpace(stdout+stderr))
	stdout, stderr, err = call(project, "--version")
	require.NoError(t, err, stderr)
	require.NotEmpty(t, strings.TrimSpace(stdout+stderr))

	require.NoError(t, os.Rename(backup, store))
	stdout, stderr, err = call(project, "sessions", "list", "--json")
	require.NoError(t, err, stderr)
	require.Contains(t, strings.Join(strings.Fields(stdout), ""), "\"id\":\"old-session\"")
	stdout, stderr, err = call(project, "projects", "store", "project")
	require.NoError(t, err, stderr)
	require.FileExists(t, filepath.Join(project, ".rush", "store-local"))
	require.Contains(t, strings.Join(strings.Fields(stdout), ""), strings.ReplaceAll(filepath.Join(project, ".rush"), " ", ""))
	_, stderr, err = call(project, "sessions", "locks")
	require.NoError(t, err, stderr)
	require.FileExists(t, filepath.Join(project, ".rush", "rush_store_v1.db"))
	require.FileExists(t, filepath.Join(store, "rush_store_v1.db"))
}

// Fails if storeRun reports the broken target before it resolves --data-dir, or if resolveDataDirectory reads the pointer first.
func TestProjectStoreExplicitAndConfiguredDataDirectoryOverrides(t *testing.T) {
	base := t.TempDir()
	project := filepath.Join(base, "project with spaces")
	dataRoot := filepath.Join(base, "user data")
	for _, dir := range []string{project, dataRoot} {
		require.NoError(t, os.MkdirAll(dir, 0o700))
	}
	env := map[string]string{
		"RUSH_GLOBAL_DATA":      filepath.Join(base, "global data"),
		"RUSH_GLOBAL_CONFIG":    filepath.Join(base, "global config"),
		"RUSH_PROJECT_DATA_DIR": dataRoot,
		"RUSH_PROJECT_STORE":    "1",
		cliE2EDeployedEnv:       "1",
	}
	call := func(args ...string) (string, string, error) {
		t.Helper()
		stdout, stderr, err := runCLIProcess(t, project, cliE2EDispatch, args, env)
		return string(stdout), stderr, err
	}
	missingStore := filepath.Join(base, "missing old store")
	pointer := filepath.Join(project, ".rush", "project-store.json")
	require.NoError(t, os.MkdirAll(filepath.Dir(pointer), 0o700))
	require.NoError(t, os.WriteFile(pointer, []byte(missingStore+"\n"), 0o600))
	pointerBefore, err := os.ReadFile(pointer)
	require.NoError(t, err)

	configured := filepath.Join(base, "configured data")
	configValue, err := json.Marshal(configured)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(project, "rush.json"), []byte(`{"options":{"data_directory":`+string(configValue)+`}}`), 0o600))
	explicit := filepath.Join(base, "explicit data")
	_, stderr, err := call("--data-dir", explicit, "sessions", "locks")
	require.NoError(t, err, stderr)
	require.FileExists(t, filepath.Join(explicit, "rush_store_v1.db"))
	require.NoFileExists(t, filepath.Join(configured, "rush_store_v1.db"))
	require.NoFileExists(t, filepath.Join(project, ".rush", "rush_store_v1.db"))
	after, err := os.ReadFile(pointer)
	require.NoError(t, err)
	require.Equal(t, pointerBefore, after)

	stdout, stderr, err := call("--data-dir", explicit, "projects", "store")
	require.NoError(t, err, stderr)
	require.Equal(t, explicit, strings.TrimSpace(strings.Split(stdout, "\n")[0]))
	require.Contains(t, stdout, "Broken project store target")

	_, stderr, err = call("sessions", "locks")
	require.NoError(t, err, stderr)
	require.FileExists(t, filepath.Join(configured, "rush_store_v1.db"))
	require.NoFileExists(t, filepath.Join(project, ".rush", "rush_store_v1.db"))
	after, err = os.ReadFile(pointer)
	require.NoError(t, err)
	require.Equal(t, pointerBefore, after)
}

// Fails if RelinkProject's one-line old-root lookup ignores B's pointer when moving A through B to C.
func TestProjectStoreRelinkChainAndDistinctTargetConflict(t *testing.T) {
	base := t.TempDir()
	dataRoot := filepath.Join(base, "project data")
	require.NoError(t, os.MkdirAll(dataRoot, 0o700))
	env := map[string]string{
		"RUSH_GLOBAL_DATA":      filepath.Join(base, "global data"),
		"RUSH_GLOBAL_CONFIG":    filepath.Join(base, "global config"),
		"RUSH_PROJECT_DATA_DIR": dataRoot,
		"RUSH_PROJECT_STORE":    "1",
		cliE2EDeployedEnv:       "1",
	}
	call := func(cwd string, args ...string) (string, string, error) {
		t.Helper()
		stdout, stderr, err := runCLIProcess(t, cwd, cliE2EDispatch, args, env)
		return string(stdout), stderr, err
	}
	a, b, c := filepath.Join(base, "A with spaces"), filepath.Join(base, "unused B"), filepath.Join(base, "C with spaces")
	require.NoError(t, os.MkdirAll(a, 0o700))
	_, stderr, err := call(a, "sessions", "locks")
	require.NoError(t, err, stderr)
	storeA, ok := readPointer(filepath.Join(a, ".rush", "project-store.json"))
	require.True(t, ok)
	seedProjectStoreSession(t, storeA, "session-from-A")
	require.NoError(t, os.Rename(a, b))
	_, stderr, err = call(b, "projects", "relink", a, b)
	require.NoError(t, err, stderr)
	storeB, ok := readPointer(filepath.Join(b, ".rush", "project-store.json"))
	require.True(t, ok)
	require.Equal(t, filepath.Clean(storeA), filepath.Clean(storeB))
	require.NoError(t, os.Rename(b, c))
	_, stderr, err = call(c, "projects", "relink", b, c)
	require.NoError(t, err, stderr)
	storeC, ok := readPointer(filepath.Join(c, ".rush", "project-store.json"))
	require.True(t, ok)
	require.Equal(t, filepath.Clean(storeA), filepath.Clean(storeC))
	stdout, stderr, err := call(c, "sessions", "list", "--json")
	require.NoError(t, err, stderr)
	require.Contains(t, strings.Join(strings.Fields(stdout), ""), "\"id\":\"session-from-A\"")
	unusedBStores, err := filepath.Glob(filepath.Join(dataRoot, "unused-B-*"))
	require.NoError(t, err)
	require.Empty(t, unusedBStores)

	conflictA := filepath.Join(base, "conflict A")
	conflictB := filepath.Join(base, "existing B")
	conflictBAside := filepath.Join(base, "existing B aside")
	conflictC := filepath.Join(base, "conflict C")
	for _, dir := range []string{conflictA, conflictB} {
		require.NoError(t, os.MkdirAll(dir, 0o700))
	}
	_, stderr, err = call(conflictA, "sessions", "locks")
	require.NoError(t, err, stderr)
	storeConflictA, ok := readPointer(filepath.Join(conflictA, ".rush", "project-store.json"))
	require.True(t, ok)
	seedProjectStoreSession(t, storeConflictA, "session-from-conflict-A")
	_, stderr, err = call(conflictB, "sessions", "locks")
	require.NoError(t, err, stderr)
	storeConflictB, ok := readPointer(filepath.Join(conflictB, ".rush", "project-store.json"))
	require.True(t, ok)
	seedProjectStoreSession(t, storeConflictB, "session-from-conflict-B")
	require.NoError(t, os.Rename(conflictB, conflictBAside))
	require.NoError(t, os.Rename(conflictA, conflictB))
	_, stderr, err = call(conflictB, "projects", "relink", conflictA, conflictB)
	require.NoError(t, err, stderr)
	require.NoError(t, os.Rename(conflictB, conflictC))
	conflictPointer := filepath.Join(conflictC, ".rush", "project-store.json")
	before, err := os.ReadFile(conflictPointer)
	require.NoError(t, err)
	stdout, stderr, err = call(conflictC, "projects", "relink", conflictB, conflictC)
	require.Error(t, err, "stdout: %s", stdout)
	require.Contains(t, strings.Join(strings.Fields(stderr), ""), "conflict")
	after, err := os.ReadFile(conflictPointer)
	require.NoError(t, err)
	require.Equal(t, before, after)
	require.Equal(t, filepath.Clean(storeConflictA), filepath.Clean(strings.TrimSpace(string(after))))
	stdout, stderr, err = call(conflictC, "sessions", "list", "--json")
	require.NoError(t, err, stderr)
	require.Contains(t, strings.Join(strings.Fields(stdout), ""), "\"id\":\"session-from-conflict-A\"")
	stdout, stderr, err = call(conflictBAside, "sessions", "list", "--json")
	require.NoError(t, err, stderr)
	require.Contains(t, strings.Join(strings.Fields(stdout), ""), "\"id\":\"session-from-conflict-B\"")
	require.NotEqual(t, filepath.Clean(storeConflictA), filepath.Clean(storeConflictB))
}

func seedProjectStoreSession(t *testing.T, dataDir, id string) {
	t.Helper()
	conn, err := db.Connect(context.Background(), dataDir)
	require.NoError(t, err)
	_, err = db.New(conn).CreateSession(context.Background(), db.CreateSessionParams{ID: id, Title: id, Origin: "cli"})
	require.NoError(t, err)
	require.NoError(t, db.ReleaseConn(conn))
}
