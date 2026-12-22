// Write-scope resolution, violation detection and revert tests. Pure
// unit tests over writescope/apprun helpers plus two real-git-repo cases
// for the baseline snapshot and the revert/refusal paths.
package apprun

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/PHPCraftdream/rush/internal/agent/safety/writescope"
	"github.com/PHPCraftdream/rush/internal/app/apprun/review"
	"github.com/PHPCraftdream/rush/internal/config"
	"github.com/PHPCraftdream/rush/internal/kit/sys/platform"
	"github.com/stretchr/testify/require"
)

func scopeGitRun(t *testing.T, dir string, args ...string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := platform.Command(ctx, "git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_OPTIONAL_LOCKS=0")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "git %v: %s", args, out)
}

// scopeInitRepo creates a real git repo in a temp dir with the given
// tracked files committed on main; core.autocrlf is pinned so snapshots
// are byte-stable across platforms.
func scopeInitRepo(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	scopeGitRun(t, dir, "init", "--initial-branch=main")
	scopeGitRun(t, dir, "config", "user.email", "test@example.com")
	scopeGitRun(t, dir, "config", "user.name", "Test")
	scopeGitRun(t, dir, "config", "core.autocrlf", "false")
	for name, content := range files {
		require.NoError(t, os.MkdirAll(filepath.Join(dir, filepath.Dir(name)), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644))
	}
	scopeGitRun(t, dir, "add", ".")
	scopeGitRun(t, dir, "commit", "-m", "init")
	return dir
}

func TestResolveWriteScope(t *testing.T) {
	t.Parallel()
	root := t.TempDir()

	permsScope := func(paths, deny []string) *config.Permissions {
		return &config.Permissions{Run: &config.RunPermissions{WritePaths: paths, WriteDenyPaths: deny}}
	}

	// Config-only globs compile.
	scope, err := ResolveWriteScope(permsScope([]string{"src/**"}, nil), RunOverrides{}, root)
	require.NoError(t, err)
	require.NotNil(t, scope)
	require.NoError(t, scope.CheckPath("src/a.go"))
	require.Error(t, scope.CheckPath("other.txt"))

	// Override-only globs compile.
	scope, err = ResolveWriteScope(nil, RunOverrides{WriteScope: []string{"docs/**"}}, root)
	require.NoError(t, err)
	require.NotNil(t, scope)
	require.NoError(t, scope.CheckPath("docs/a.md"))
	require.Error(t, scope.CheckPath("src/a.go"))

	// Config and override globs merge.
	scope, err = ResolveWriteScope(
		permsScope([]string{"src/**"}, nil),
		RunOverrides{WriteScope: []string{"docs/**"}},
		root,
	)
	require.NoError(t, err)
	require.NoError(t, scope.CheckPath("src/a.go"))
	require.NoError(t, scope.CheckPath("docs/a.md"))
	require.Error(t, scope.CheckPath("other.txt"))

	// Deny beats scope (config deny and override deny alike).
	scope, err = ResolveWriteScope(
		permsScope([]string{"src/**"}, []string{"src/gen/**"}),
		RunOverrides{WriteScope: []string{"gen/**"}, WriteDeny: []string{"gen/secret.txt"}},
		root,
	)
	require.NoError(t, err)
	require.NoError(t, scope.CheckPath("src/a.go"))
	require.Error(t, scope.CheckPath("src/gen/x.go"))
	require.Error(t, scope.CheckPath("gen/secret.txt"))
	require.NoError(t, scope.CheckPath("gen/other.txt"))

	// Empty configuration resolves to a nil (unrestricted) scope.
	scope, err = ResolveWriteScope(nil, RunOverrides{}, root)
	require.NoError(t, err)
	require.Nil(t, scope)

	// Invalid config globs name their config key.
	_, err = ResolveWriteScope(permsScope([]string{"a**b"}, nil), RunOverrides{}, root)
	require.Error(t, err)
	require.Contains(t, err.Error(), "permissions.run.write_paths")
	_, err = ResolveWriteScope(permsScope(nil, []string{"a**b"}), RunOverrides{}, root)
	require.Error(t, err)
	require.Contains(t, err.Error(), "permissions.run.write_deny_paths")

	// Invalid override globs name their flag.
	_, err = ResolveWriteScope(nil, RunOverrides{WriteScope: []string{"a**b"}}, root)
	require.Error(t, err)
	require.Contains(t, err.Error(), "--write-scope")
	_, err = ResolveWriteScope(nil, RunOverrides{WriteDeny: []string{"a**b"}}, root)
	require.Error(t, err)
	require.Contains(t, err.Error(), "--write-deny")
}

func TestScopeViolationsFromEnvelope(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	scope, err := writescope.Compile(root, []string{"src/**"}, []string{"src/gen/**"})
	require.NoError(t, err)

	changed := []review.ChangedFile{
		{Path: "src/a.go", Status: "modified"},
		{Path: "other.txt", Status: "added"},
		{Path: "src/gen/x.go", Status: "modified"},
	}
	r := &review.RunResult{ChangedFiles: &changed, DeletedFiles: []string{"docs/x.md"}}

	violations := ScopeViolationsFromEnvelope(scope, r, nil)
	require.ElementsMatch(t, []writescope.Violation{
		{Path: "other.txt", Status: "added"},
		{Path: "src/gen/x.go", Status: "modified"},
		{Path: "docs/x.md", Status: "deleted"},
	}, violations)
	for _, v := range violations {
		require.NotEqual(t, "src/a.go", v.Path, "in-scope change must not be a violation")
	}

	// Verify-excluded paths are skipped unless denied.
	violations = ScopeViolationsFromEnvelope(scope, r, map[string]bool{"other.txt": true})
	require.ElementsMatch(t, []writescope.Violation{
		{Path: "src/gen/x.go", Status: "modified"},
		{Path: "docs/x.md", Status: "deleted"},
	}, violations)

	// Deny beats verify exclusion.
	violations = ScopeViolationsFromEnvelope(scope, r, map[string]bool{"src/gen/x.go": true})
	require.Contains(t, violations, writescope.Violation{Path: "src/gen/x.go", Status: "modified"})

	// Nil scope or nil result yields no violations.
	require.Nil(t, ScopeViolationsFromEnvelope(nil, r, nil))
	require.Nil(t, ScopeViolationsFromEnvelope(scope, nil, nil))
}

func TestRunScopeCheckRealGitRepo(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := scopeInitRepo(t, map[string]string{"a.txt": "one\n", "docs/x.md": "doc\n"})
	baseline := review.CaptureChangedFilesBaseline(ctx, dir, nil)

	// The run modifies a tracked file and creates an untracked one.
	require.NoError(t, os.WriteFile(filepath.Join(dir, "a.txt"), []byte("two\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "outside.txt"), []byte("new\n"), 0o644))

	scope, err := writescope.Compile(dir, []string{"a.txt"}, nil)
	require.NoError(t, err)
	violations := RunScopeCheck(ctx, scope, baseline, nil, nil, "", time.Time{}, nil)
	require.Equal(t, []writescope.Violation{{Path: "outside.txt", Status: "added"}}, violations)

	// A `**` scope allows everything: no violations.
	any, err := writescope.Compile(dir, []string{"**"}, nil)
	require.NoError(t, err)
	require.Empty(t, RunScopeCheck(ctx, any, baseline, nil, nil, "", time.Time{}, nil))
}

func TestRevertScopeViolationsPreDirty(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// Clean pre-run state: both violations are reverted.
	dir := scopeInitRepo(t, map[string]string{"a.txt": "one\n"})
	baseline := review.CaptureChangedFilesBaseline(ctx, dir, nil)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "a.txt"), []byte("two\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "new.txt"), []byte("fresh\n"), 0o644))

	reverted, refused := RevertScopeViolations(ctx, baseline, []writescope.Violation{
		{Path: "a.txt", Status: "modified"},
		{Path: "new.txt", Status: "added"},
	})
	content, err := os.ReadFile(filepath.Join(dir, "a.txt"))
	require.NoError(t, err)
	require.Equal(t, "one\n", string(content))
	_, statErr := os.Stat(filepath.Join(dir, "new.txt"))
	require.True(t, os.IsNotExist(statErr), "untracked violation must be removed")
	require.ElementsMatch(t, []string{"a.txt", "new.txt"}, reverted)
	require.Empty(t, refused)

	// Pre-dirty pre-run state: the dirty tracked path is refused untouched.
	dir2 := scopeInitRepo(t, map[string]string{"a.txt": "one\n"})
	require.NoError(t, os.WriteFile(filepath.Join(dir2, "a.txt"), []byte("pre\n"), 0o644))
	baseline2 := review.CaptureChangedFilesBaseline(ctx, dir2, nil)
	require.NoError(t, os.WriteFile(filepath.Join(dir2, "a.txt"), []byte("run\n"), 0o644))

	reverted2, refused2 := RevertScopeViolations(ctx, baseline2, []writescope.Violation{
		{Path: "a.txt", Status: "modified"},
	})
	require.Empty(t, reverted2)
	require.Len(t, refused2, 1)
	require.Equal(t, "a.txt", refused2[0].Path)
	require.True(t, strings.Contains(refused2[0].Reason, "uncommitted changes"),
		"refusal reason must mention uncommitted changes: %q", refused2[0].Reason)
	content2, err := os.ReadFile(filepath.Join(dir2, "a.txt"))
	require.NoError(t, err)
	require.Equal(t, "run\n", string(content2))
}
