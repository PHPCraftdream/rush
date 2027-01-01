package projectctl_test

import (
	"bytes"
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/PHPCraftdream/rush/internal/app/projects"
	"github.com/PHPCraftdream/rush/internal/kit/sys/platform"
	"github.com/PHPCraftdream/rush/internal/serve/cmd/admin/projectctl"
	"github.com/PHPCraftdream/rush/internal/serve/cmd/cli"
	"github.com/PHPCraftdream/rush/internal/serve/cmd/cli/cmdtest"
	"github.com/PHPCraftdream/rush/internal/store/db"
	"github.com/stretchr/testify/require"
)

const purgeChildGlobalDirEnv = "RUSH_TEST_PROJECTS_PURGE_GLOBAL_DIR"

// TestProjectsPurgeDeletedProject breaks if SetupAppWithOptions drops the isProjectsPurgeChild check,
// or if purgeRun returns before the readable projects are purged.
func TestProjectsPurgeDeletedProject(t *testing.T) {
	for _, parentRegistered := range []bool{false, true} {
		name := "parent-not-registered"
		if parentRegistered {
			name = "parent-registered"
		}
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			cwd := filepath.Join(root, "cwd")
			parent := filepath.Join(root, "parent")
			data := filepath.Join(parent, "deleted-data")
			require.NoError(t, os.MkdirAll(cwd, 0o700))
			require.NoError(t, os.MkdirAll(parent, 0o700))
			t.Chdir(cwd)

			global := filepath.Join(root, "global")
			for _, dir := range []string{
				global,
				filepath.Join(global, "data"),
				filepath.Join(global, "config"),
				filepath.Join(global, "cache"),
			} {
				require.NoError(t, os.MkdirAll(dir, 0o700))
			}
			t.Setenv("RUSH_GLOBAL_DIR", global)
			t.Setenv("RUSH_GLOBAL_DATA", filepath.Join(global, "data"))
			t.Setenv("RUSH_GLOBAL_CONFIG", filepath.Join(global, "config"))
			t.Setenv("RUSH_CACHE_DIR", filepath.Join(global, "cache"))
			t.Setenv(purgeChildGlobalDirEnv, global)

			deletedProject := filepath.Join(parent, "deleted")
			require.NoError(t, os.MkdirAll(deletedProject, 0o700))
			require.NoError(t, os.MkdirAll(data, 0o700))
			ctx := t.Context()
			conn, err := db.Connect(ctx, data)
			require.NoError(t, err)
			_, err = conn.ExecContext(ctx, "INSERT INTO sessions(id,title,updated_at,created_at) VALUES('old','old',1,1)")
			require.NoError(t, err)
			require.NoError(t, db.ReleaseConn(conn))

			if parentRegistered {
				require.NoError(t, projects.Register(parent, filepath.Join(root, "parent-data")))
			}
			require.NoError(t, projects.Register(deletedProject, data))
			require.NoError(t, os.RemoveAll(deletedProject))
			unreadable := filepath.Join(root, "a-unreadable")
			notDir := filepath.Join(root, "not-a-directory")
			require.NoError(t, os.WriteFile(notDir, []byte("file"), 0o600))
			require.NoError(t, projects.Register(unreadable, notDir))
			before, err := projects.List()
			require.NoError(t, err)

			compact := func(text string) string { return strings.Join(strings.Fields(text), " ") }
			run := func(args ...string) (string, error) {
				t.Helper()
				var out, stderr bytes.Buffer
				cmd := projectctl.NewProjectsCmd()
				cmd.SetOut(&out)
				cmd.SetErr(&stderr)
				cmd.SetArgs(args)
				err := cmd.Execute()
				return compact(out.String() + stderr.String()), err
			}

			preview, err := run("purge", "1h")
			require.NoError(t, err, preview)
			require.Contains(t, preview, "1 session(s) older than 1h in 1 project(s)")
			require.Contains(t, preview, deletedProject)
			require.Contains(t, preview, "Count incomplete: could not read 1 project(s)")

			oldSelfCommand := projectctl.SelfCommand
			projectctl.SelfCommand = func(ctx context.Context, args ...string) (*exec.Cmd, error) {
				childArgs := append([]string{"-test.run=^TestPurgeChild$", "--"}, args...)
				return platform.Command(ctx, os.Args[0], childArgs...), nil
			}
			t.Cleanup(func() { projectctl.SelfCommand = oldSelfCommand })
			purged, err := run("purge", "1h", "--yes")
			require.ErrorContains(t, err, "1 project(s) could not be purged", purged)

			after, err := projects.List()
			require.NoError(t, err)
			require.Equal(t, before, after)
			afterPreview, err := run("purge", "1h")
			require.NoError(t, err, afterPreview)
			require.Contains(t, afterPreview, "0 session(s) older than 1h in 0 project(s)")
		})
	}
}

// TestProjectsPurgeLegacyRelativeDataDir breaks if legacy relative data is read against the caller cwd.
func TestProjectsPurgeLegacyRelativeDataDir(t *testing.T) {
	root := t.TempDir()
	cwd := filepath.Join(root, "caller")
	project := filepath.Join(root, "project")
	dataDir := filepath.Join(project, "state")
	decoy := filepath.Join(cwd, "state")
	for _, dir := range []string{cwd, project, dataDir, decoy} {
		require.NoError(t, os.MkdirAll(dir, 0o700))
	}
	t.Chdir(cwd)
	global := filepath.Join(root, "global")
	for _, dir := range []string{global, filepath.Join(global, "data"), filepath.Join(global, "config"), filepath.Join(global, "cache")} {
		require.NoError(t, os.MkdirAll(dir, 0o700))
	}
	t.Setenv("RUSH_GLOBAL_DIR", global)
	t.Setenv("RUSH_GLOBAL_DATA", filepath.Join(global, "data"))
	t.Setenv("RUSH_GLOBAL_CONFIG", filepath.Join(global, "config"))
	t.Setenv("RUSH_CACHE_DIR", filepath.Join(global, "cache"))
	t.Setenv(purgeChildGlobalDirEnv, global)
	conn, err := db.Connect(t.Context(), dataDir)
	require.NoError(t, err)
	_, err = conn.ExecContext(t.Context(), "INSERT INTO sessions(id,title,updated_at,created_at) VALUES('legacy-old','legacy-old',1,1)")
	require.NoError(t, err)
	require.NoError(t, db.ReleaseConn(conn))
	conn, err = db.Connect(t.Context(), decoy)
	require.NoError(t, err)
	require.NoError(t, db.ReleaseConn(conn))
	require.NoError(t, projects.Save(&projects.ProjectList{Projects: []projects.Project{{Path: project, DataDir: "state"}}}))
	registered, err := projects.List()
	require.NoError(t, err)
	require.Len(t, registered, 1)
	require.Equal(t, dataDir, registered[0].DataDir)
	oldSelfCommand := projectctl.SelfCommand
	projectctl.SelfCommand = func(ctx context.Context, args ...string) (*exec.Cmd, error) {
		childArgs := append([]string{"-test.run=^TestPurgeChild$", "--"}, args...)
		return platform.Command(ctx, os.Args[0], childArgs...), nil
	}
	t.Cleanup(func() { projectctl.SelfCommand = oldSelfCommand })
	cmd := projectctl.NewProjectsCmd()
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	cmd.SetArgs([]string{"purge", "1h", "--yes"})
	require.NoError(t, cmd.Execute())
	conn, err = db.Connect(t.Context(), dataDir)
	require.NoError(t, err)
	var remaining int
	require.NoError(t, conn.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM sessions WHERE id = 'legacy-old'").Scan(&remaining))
	require.NoError(t, db.ReleaseConn(conn))
	require.Zero(t, remaining)
}

// TestPurgeChild is only invoked with the isolated test global-dir marker.
func TestPurgeChild(t *testing.T) {
	global := os.Getenv(purgeChildGlobalDirEnv)
	if global == "" {
		return
	}
	for key, value := range map[string]string{
		"RUSH_GLOBAL_DIR":    global,
		"RUSH_GLOBAL_DATA":   filepath.Join(global, "data"),
		"RUSH_GLOBAL_CONFIG": filepath.Join(global, "config"),
		"RUSH_CACHE_DIR":     filepath.Join(global, "cache"),
	} {
		t.Setenv(key, value)
	}

	separator := -1
	for i, arg := range os.Args {
		if arg == "--" {
			separator = i
			break
		}
	}
	require.NotEqual(t, -1, separator)
	args := os.Args[separator+1:]
	require.NoError(t, cmdtest.TrustProject(args))

	var dataDir string
	for i, arg := range args {
		if arg == "--data-dir" && i+1 < len(args) {
			dataDir = args[i+1]
			break
		}
	}
	require.NotEmpty(t, dataDir)
	registered, err := projects.List()
	require.NoError(t, err)
	shared := false
	for _, project := range registered {
		if filepath.Clean(project.DataDir) == filepath.Clean(dataDir) {
			shared = true
			break
		}
	}
	require.True(t, shared, "child must see the project registration created by the parent")

	os.Args = append([]string{"rush"}, args...)
	cli.Execute()
}
