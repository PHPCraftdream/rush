package projectctl

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/PHPCraftdream/rush/internal/app/projects"
	"github.com/PHPCraftdream/rush/internal/store/db"
	"github.com/PHPCraftdream/rush/internal/store/treestore"
	"github.com/stretchr/testify/require"
)

// TestProjectsPurgeReadErrors breaks if countOldSessions ignores treestore.IsUnreadable from ListAll.
func TestProjectsPurgeReadErrors(t *testing.T) {
	projectEnv(t)
	root := t.TempDir()
	ctx := t.Context()
	register := func(name, data string) string {
		t.Helper()
		project := filepath.Join(root, name)
		require.NoError(t, projects.Register(project, data))
		return project
	}

	nonDirectory := filepath.Join(root, "not-a-directory")
	require.NoError(t, os.WriteFile(nonDirectory, []byte("file"), 0o600))
	nonDirectoryProject := register("non-directory-project", nonDirectory)
	missingProject := register("missing-project", filepath.Join(root, "missing-store"))
	statErrorProject := register("stat-error-project", filepath.Join(root, "bad\x00store"))

	corruptData := filepath.Join(root, "corrupt-store")
	require.NoError(t, os.MkdirAll(corruptData, 0o700))
	conn, err := db.Connect(ctx, corruptData)
	require.NoError(t, err)
	require.NoError(t, db.ReleaseConn(conn))
	trees := treestore.OpenForLayout(ctx, corruptData, "per_tree")
	require.NotNil(t, trees)
	require.NoError(t, trees.ReserveTreeRoot(ctx, "corrupt-root"))
	require.NoError(t, trees.Close())
	treeDBs, err := filepath.Glob(filepath.Join(corruptData, "trees", "*", "tree.db"))
	require.NoError(t, err)
	require.NotEmpty(t, treeDBs)
	require.NoError(t, os.WriteFile(treeDBs[0], []byte("not a database"), 0o600))
	corruptProject := register("corrupt-project", corruptData)

	run := func(args ...string) (string, error) {
		t.Helper()
		var out, stderr bytes.Buffer
		cmd := NewProjectsCmd()
		cmd.SetOut(&out)
		cmd.SetErr(&stderr)
		cmd.SetArgs(args)
		err := cmd.Execute()
		return out.String() + stderr.String(), err
	}
	compact := func(text string) string { return strings.Join(strings.Fields(text), " ") }

	preview, err := run("purge", "1h")
	require.NoError(t, err)
	preview = compact(preview)
	require.Contains(t, preview, "Count incomplete: could not read 3 project(s)")
	for _, project := range []string{nonDirectoryProject, statErrorProject, corruptProject} {
		require.Contains(t, preview, project)
	}
	require.NotContains(t, preview, missingProject)

	confirmed, err := run("purge", "1h", "--yes")
	require.Error(t, err)
	confirmed = compact(confirmed)
	require.Contains(t, confirmed, "Count incomplete: could not read 3 project(s)")
	for _, project := range []string{nonDirectoryProject, statErrorProject, corruptProject} {
		require.Contains(t, confirmed, project)
	}
	require.NotContains(t, confirmed, missingProject)
}
