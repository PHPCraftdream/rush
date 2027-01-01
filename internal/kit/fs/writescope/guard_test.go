package writescope

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
	"time"

	"github.com/PHPCraftdream/rush/internal/kit/sys/platform"
	"github.com/stretchr/testify/require"
)

// realGitEnv turns this test binary into a `git` whose HEAD lookup fails.
const realGitEnv = "WRITESCOPE_TEST_REAL_GIT"

func TestMain(m *testing.M) {
	target := os.Getenv(realGitEnv)
	if target == "" {
		os.Exit(m.Run())
	}
	args := os.Args[1:]
	if slices.Contains(args, "rev-parse") && slices.Contains(args, "--verify") {
		os.Exit(128)
	}
	cmd := platform.Command(context.Background(), target, args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		os.Exit(1)
	}
	os.Exit(0)
}

// A failed HEAD lookup must not read as an empty repository: every tracked
// file would look added by the run, and a revert would delete it.
func TestGuardRefusesAFailedHeadLookup(t *testing.T) {
	root := initRepo(t, t.TempDir())
	realGit, err := exec.LookPath("git")
	require.NoError(t, err)
	self, err := os.Executable()
	require.NoError(t, err)
	binary, err := os.ReadFile(self)
	require.NoError(t, err)
	shim := t.TempDir()
	name := "git"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	require.NoError(t, os.WriteFile(filepath.Join(shim, name), binary, 0o755))
	t.Setenv(realGitEnv, realGit)
	t.Setenv("PATH", shim+string(os.PathListSeparator)+os.Getenv("PATH"))

	g := newGuard(t, root, "", []string{"src/**"}, nil)
	_, err = g.Check(t.Context())

	require.ErrorContains(t, err, "rev-parse")
}

func TestGuardAcceptsAnUnbornHead(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	git(t, root, "init", "--initial-branch=main")
	g := newGuard(t, root, "", []string{"src/**"}, nil)
	put(t, root, "src/a.go", "a")
	require.Empty(t, check(t, g))
}

func put(t *testing.T, root, rel, content string) {
	t.Helper()
	full := filepath.Join(root, filepath.FromSlash(rel))
	require.NoError(t, os.MkdirAll(filepath.Dir(full), 0o755))
	require.NoError(t, os.WriteFile(full, []byte(content), 0o600))
}

func git(t *testing.T, root string, args ...string) {
	t.Helper()
	cmd := platform.Command(t.Context(), "git", args...)
	cmd.Dir = root
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "git %v: %s", args, out)
}

func newGuard(t *testing.T, root, skip string, allow, deny []string) *Guard {
	t.Helper()
	scope, err := Compile(root, allow, deny)
	require.NoError(t, err)
	return NewGuard(t.Context(), scope, skip)
}

func check(t *testing.T, g *Guard) []Violation {
	t.Helper()
	violations, err := g.Check(t.Context())
	require.NoError(t, err)
	return violations
}

// Files that were dirty or untracked before the run and are still the same are
// not the run's changes; touching one of them is.
func TestGuardIgnoresUntouchedDirtyFiles(t *testing.T) {
	t.Parallel()
	root := initRepo(t, t.TempDir())
	put(t, root, "tracked.txt", "dirty\n")
	put(t, root, "notes/old.txt", "old\n")
	g := newGuard(t, root, "", []string{"src/**"}, nil)
	put(t, root, "src/a.go", "a")
	require.Empty(t, check(t, g))

	put(t, root, "notes/old.txt", "new\n")
	require.NoError(t, os.Remove(filepath.Join(root, "tracked.txt")))
	require.Equal(t, []Violation{
		{Path: "notes/old.txt", Status: "modified"},
		{Path: "tracked.txt", Status: "deleted"},
	}, check(t, g))
}

func TestGuardIgnoredFileBecomingVisibleUnchangedIsNotViolation(t *testing.T) {
	// Mutation: removing the matching fingerprint check misreports an unchanged ignored draft.
	t.Parallel()
	root := initRepo(t, t.TempDir())
	put(t, root, ".gitignore", "/draft.txt\n")
	git(t, root, "add", ".gitignore")
	git(t, root, "commit", "-m", "ignore draft")
	put(t, root, "draft.txt", "existing local draft\n")
	g := newGuard(t, root, "", []string{".gitignore"}, nil)
	put(t, root, ".gitignore", "")
	require.Empty(t, check(t, g))
}

func TestGuardIgnoredFileModifiedAfterBecomingVisibleRefusesRevert(t *testing.T) {
	// Mutation: dropping base.ignored from preDirty deletes the changed pre-existing draft.
	t.Parallel()
	root := initRepo(t, t.TempDir())
	put(t, root, ".gitignore", "/draft.txt\n")
	git(t, root, "add", ".gitignore")
	git(t, root, "commit", "-m", "ignore draft")
	put(t, root, "draft.txt", "existing local draft\n")
	g := newGuard(t, root, "", []string{".gitignore"}, nil)
	put(t, root, ".gitignore", "")
	put(t, root, "draft.txt", "changed local draft\n")
	violations := check(t, g)
	require.Equal(t, []Violation{{Path: "draft.txt", Status: "added"}}, violations)
	reverted, refused := g.Revert(t.Context(), violations)
	require.Empty(t, reverted)
	require.Len(t, refused, 1)
	require.Contains(t, refused[0].Reason, "before the run started")
	require.FileExists(t, filepath.Join(root, "draft.txt"))
}

func TestGuardIgnoredDirectoryCollapsesAndRefusesUncertainDescendant(t *testing.T) {
	// Mutation: enumerating a collapsed ignored directory or removing the descendant refusal destroys old files.
	t.Parallel()
	root := initRepo(t, t.TempDir())
	put(t, root, ".gitignore", "/cache/\n")
	git(t, root, "add", ".gitignore")
	git(t, root, "commit", "-m", "ignore cache")
	put(t, root, "cache/old.txt", "old local file\n")
	old := time.Now().Add(-time.Hour)
	require.NoError(t, os.Chtimes(filepath.Join(root, "cache", "old.txt"), old, old))
	g := newGuard(t, root, "", []string{".gitignore"}, nil)
	put(t, root, ".gitignore", "")
	put(t, root, "cache/new.txt", "new local file\n")
	violations := check(t, g)
	require.Equal(t, []Violation{{Path: "cache/new.txt", Status: "added"}}, violations, "the old file did not change")
	reverted, refused := g.Revert(t.Context(), violations)
	require.Empty(t, reverted)
	require.NotEmpty(t, refused)
	require.Contains(t, refused[0].Reason, "ignored directory")
	require.FileExists(t, filepath.Join(root, "cache", "old.txt"))
	require.FileExists(t, filepath.Join(root, "cache", "new.txt"))
}

func TestGuardInsideAnIgnoredDirectoryRevertsNothing(t *testing.T) {
	// Mutation: dropping the "." and ".." cases of underIgnoredDir deletes the old file.
	t.Parallel()
	for _, sub := range []string{"cache", "cache/deep"} {
		root := initRepo(t, t.TempDir())
		put(t, root, ".gitignore", "/cache/\n")
		git(t, root, "add", ".gitignore")
		git(t, root, "commit", "-m", "ignore cache")
		put(t, root, "cache/deep/old.txt", "old\n")
		put(t, root, "cache/old.txt", "old\n")
		g := newGuard(t, filepath.Join(root, filepath.FromSlash(sub)), "", []string{"allowed/**"}, nil)
		put(t, root, ".gitignore", "")
		put(t, root, sub+"/old.txt", "changed\n")
		reverted, refused := g.Revert(t.Context(), check(t, g))
		require.Empty(t, reverted)
		require.NotEmpty(t, refused)
		require.FileExists(t, filepath.Join(root, filepath.FromSlash(sub), "old.txt"))
	}
}

func TestGuardRevertsProvenNewUntrackedFile(t *testing.T) {
	// Mutation: refusing proven-new paths breaks removal of a newly created violation.
	t.Parallel()
	root := initRepo(t, t.TempDir())
	g := newGuard(t, root, "", []string{"allowed/**"}, nil)
	put(t, root, "new.txt", "new\n")
	violations := check(t, g)
	require.Equal(t, []Violation{{Path: "new.txt", Status: "added"}}, violations)
	reverted, refused := g.Revert(t.Context(), violations)
	require.Empty(t, refused)
	require.Equal(t, []string{"new.txt"}, reverted)
	require.NoFileExists(t, filepath.Join(root, "new.txt"))
}

// Git folds a new directory into one line; the globs need its files.
func TestGuardExpandsNewDirectories(t *testing.T) {
	t.Parallel()
	root := initRepo(t, t.TempDir())
	g := newGuard(t, root, "", []string{"docs/new/*.md"}, nil)
	put(t, root, "docs/new/a.md", "a")
	require.Empty(t, check(t, g))

	deny := newGuard(t, root, "", nil, []string{"pkg/gen/**"})
	put(t, root, "pkg/a.go", "a")
	put(t, root, "pkg/gen/b.go", "b")
	require.Equal(t, []Violation{{Path: "pkg/gen/b.go", Status: "added"}}, check(t, deny))
}

func TestGuardSeesCommittedChangesAndRevertsToTheBase(t *testing.T) {
	t.Parallel()
	root := initRepo(t, t.TempDir())
	g := newGuard(t, root, "", []string{"src/**"}, nil)
	put(t, root, "tracked.txt", "changed\n")
	put(t, root, "extra.txt", "x")
	git(t, root, "add", "-A")
	git(t, root, "commit", "-m", "run")

	violations := check(t, g)
	require.Equal(t, []Violation{
		{Path: "extra.txt", Status: "added"},
		{Path: "tracked.txt", Status: "modified"},
	}, violations)

	reverted, refused := g.Revert(t.Context(), violations)
	require.Empty(t, refused)
	require.ElementsMatch(t, []string{"extra.txt", "tracked.txt"}, reverted)
	content, err := os.ReadFile(filepath.Join(root, "tracked.txt"))
	require.NoError(t, err)
	require.Equal(t, "original\n", string(content))
	require.NoFileExists(t, filepath.Join(root, "extra.txt"))
}

// From a subdirectory a tracked file must be restored, never deleted.
func TestGuardWorksFromASubdirectory(t *testing.T) {
	t.Parallel()
	root := initRepo(t, t.TempDir())
	put(t, root, "sub/[a].txt", "one\n")
	put(t, root, "sub/a.txt", "one\n")
	git(t, root, "add", "-A")
	git(t, root, "commit", "-m", "sub")

	sub := filepath.Join(root, "sub")
	g := newGuard(t, sub, "", []string{"ok/**"}, nil)
	put(t, sub, "[a].txt", "two\n")
	put(t, sub, "ok/new.txt", "x")
	violations := check(t, g)
	require.Equal(t, []Violation{{Path: "[a].txt", Status: "modified"}}, violations)

	put(t, sub, "a.txt", "mine\n")
	reverted, refused := g.Revert(t.Context(), violations)
	require.Empty(t, refused)
	require.Equal(t, []string{"[a].txt"}, reverted)
	content, err := os.ReadFile(filepath.Join(sub, "[a].txt"))
	require.NoError(t, err)
	require.Equal(t, "one\n", string(content))
	content, err = os.ReadFile(filepath.Join(sub, "a.txt"))
	require.NoError(t, err)
	require.Equal(t, "mine\n", string(content), "a file name is not a glob")

	put(t, root, "top.txt", "x")
	require.Contains(t, check(t, g), Violation{Path: "../top.txt", Status: "added"})
}

func TestGuardVerifyExclusionEndsWithTheNextChange(t *testing.T) {
	t.Parallel()
	root := initRepo(t, t.TempDir())
	g := newGuard(t, root, "", []string{"src/**"}, []string{"denied.txt"})
	g.AroundVerify(t.Context(), func() {
		put(t, root, "Cargo.lock", "verify")
		put(t, root, "denied.txt", "verify")
	})
	require.Equal(t, []Violation{{Path: "denied.txt", Status: "added"}}, check(t, g))
	put(t, root, "Cargo.lock", "agent")
	require.Contains(t, check(t, g), Violation{Path: "Cargo.lock", Status: "added"})
}

func TestGuardSkipsTheSessionStore(t *testing.T) {
	t.Parallel()
	root := initRepo(t, t.TempDir())
	g := newGuard(t, root, filepath.Join(root, ".rush"), []string{"src/**"}, nil)
	put(t, root, ".rush/rush.db", "x")
	put(t, root, ".rushrc", "x")
	require.Equal(t, []Violation{{Path: ".rushrc", Status: "added"}}, check(t, g))
}

func TestGuardOutsideGitIsAnErrorNotAPass(t *testing.T) {
	root := t.TempDir()
	t.Setenv("GIT_CEILING_DIRECTORIES", filepath.Dir(root))
	_, err := newGuard(t, root, "", []string{"src/**"}, nil).Check(t.Context())
	require.Error(t, err)

	var none *Guard
	violations, err := none.Check(t.Context())
	require.NoError(t, err)
	require.Empty(t, violations)
}

func TestRevertGitFailureNeverDeletes(t *testing.T) {
	t.Parallel()
	root := initRepo(t, t.TempDir())
	reverted, refused := Revert(t.Context(), root, "no-such-commit", []Violation{{Path: "tracked.txt", Status: "modified"}}, nil)
	require.Empty(t, reverted)
	require.Len(t, refused, 1)
	require.FileExists(t, filepath.Join(root, "tracked.txt"))
}
