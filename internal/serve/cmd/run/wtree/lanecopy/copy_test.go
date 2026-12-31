package lanecopy

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	cfgmodel "github.com/PHPCraftdream/rush/internal/config/model"
	"github.com/PHPCraftdream/rush/internal/kit/sys/gitcmd"
	"github.com/PHPCraftdream/rush/internal/kit/sys/platform"
)

func initLaneCopyRepo(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := gitcmd.Command(t.Context(), dir, "init", "-q")
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, output)
	}
}

func writeLaneCopyFile(t *testing.T, root, name, content string, mode os.FileMode) string {
	t.Helper()
	file := filepath.Join(root, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
	return file
}

func gitLaneCopy(t *testing.T, root string, args ...string) {
	t.Helper()
	cmd := gitcmd.Command(t.Context(), root, args...)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v: %s", args, err, output)
	}
}

func applyLaneCopy(t *testing.T, main, lane string, patterns []string, stderr *bytes.Buffer) (int, error) {
	t.Helper()
	if stderr == nil {
		stderr = &bytes.Buffer{} // a nil *bytes.Buffer is not a nil io.Writer
	}
	return Apply(context.Background(), main, lane, patterns, stderr)
}

// TestApplyCopiesOnlyEligibleFiles catches removing tracked/secret filtering or exclusive destination checks.
func TestApplyCopiesOnlyEligibleFiles(t *testing.T) {
	main := filepath.Join(t.TempDir(), "main")
	lane := filepath.Join(t.TempDir(), "lane")
	initLaneCopyRepo(t, main)
	initLaneCopyRepo(t, lane)
	writeLaneCopyFile(t, main, "tracked.txt", "tracked source", 0o644)
	gitLaneCopy(t, main, "add", "--", "tracked.txt")
	writeLaneCopyFile(t, main, ".gitignore", "ignored.txt\n", 0o644)
	gitLaneCopy(t, main, "add", "--", ".gitignore")
	writeLaneCopyFile(t, main, "ignored.txt", "ignored but untracked", 0o644)
	writeLaneCopyFile(t, main, "nested/copy.txt", "copied", 0o640)
	writeLaneCopyFile(t, main, "existing.txt", "source version", 0o644)
	writeLaneCopyFile(t, main, "configs/.env", "secret", 0o600)
	writeLaneCopyFile(t, lane, "existing.txt", "keep destination", 0o644)

	var stderr bytes.Buffer
	count, err := applyLaneCopy(t, main, lane, []string{
		"tracked.txt", "ignored.txt", "nested", "nested/*.txt", "nested/copy.txt",
		"existing.txt", "configs/*", "missing.txt",
	}, &stderr)
	if err != nil {
		t.Fatal(err)
	}
	if count != 2 {
		t.Fatalf("Apply copied %d files, want 2", count)
	}
	if !strings.Contains(stderr.String(), "secret file") || !strings.Contains(stderr.String(), "missing.txt") {
		t.Fatalf("expected secret and unmatched warnings, got %q", stderr.String())
	}
	for _, name := range []string{"tracked.txt", "configs/.env"} {
		if _, err := os.Lstat(filepath.Join(lane, filepath.FromSlash(name))); !os.IsNotExist(err) {
			t.Fatalf("unexpected copy of %s (stat error %v)", name, err)
		}
	}
	for _, name := range []string{"ignored.txt", "nested/copy.txt"} {
		if _, err := os.Stat(filepath.Join(lane, filepath.FromSlash(name))); err != nil {
			t.Fatalf("expected copied %s: %v", name, err)
		}
	}
	existing, err := os.ReadFile(filepath.Join(lane, "existing.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if string(existing) != "keep destination" {
		t.Fatalf("existing destination was overwritten: %q", existing)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(filepath.Join(lane, "nested/copy.txt"))
		if err != nil {
			t.Fatal(err)
		}
		if got := info.Mode().Perm(); got != 0o640 {
			t.Fatalf("copied mode is %o, want 640", got)
		}
	}
	copied, err := Copied(context.Background(), lane)
	if err != nil {
		t.Fatal(err)
	}
	if !copied["ignored.txt"] || !copied["nested/copy.txt"] || len(copied) != 2 {
		t.Fatalf("unexpected manifest: %#v", copied)
	}
}

// TestApplyAllowsExplicitSecret catches changing explicit secret paths to always skip.
func TestApplyAllowsExplicitSecret(t *testing.T) {
	main := filepath.Join(t.TempDir(), "main")
	lane := filepath.Join(t.TempDir(), "lane")
	initLaneCopyRepo(t, main)
	initLaneCopyRepo(t, lane)
	writeLaneCopyFile(t, main, "config/.env", "explicit secret", 0o600)

	count, err := applyLaneCopy(t, main, lane, []string{"config/.env"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("Apply copied %d files, want 1", count)
	}
	got, err := os.ReadFile(filepath.Join(lane, "config/.env"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "explicit secret" {
		t.Fatalf("copied secret content is %q", got)
	}
}

// TestApplyRejectsFileLimitBeforeCopy catches moving the 200-file check after copy execution.
func TestApplyRejectsFileLimitBeforeCopy(t *testing.T) {
	main := filepath.Join(t.TempDir(), "main")
	lane := filepath.Join(t.TempDir(), "lane")
	initLaneCopyRepo(t, main)
	initLaneCopyRepo(t, lane)
	for i := 0; i <= maxPlannedFiles; i++ {
		writeLaneCopyFile(t, main, fmt.Sprintf("files/%03d.txt", i), "x", 0o644)
	}
	if count, err := applyLaneCopy(t, main, lane, []string{"files/*.txt"}, nil); err == nil || count != 0 {
		t.Fatalf("Apply returned count=%d err=%v, want file-limit error", count, err)
	}
	if _, err := os.Stat(filepath.Join(lane, "files")); !os.IsNotExist(err) {
		t.Fatalf("limit failure wrote into lane (stat error %v)", err)
	}
}

// TestApplyRejectsByteLimitBeforeCopy catches moving the 50 MB check after copy execution.
func TestApplyRejectsByteLimitBeforeCopy(t *testing.T) {
	main := filepath.Join(t.TempDir(), "main")
	lane := filepath.Join(t.TempDir(), "lane")
	initLaneCopyRepo(t, main)
	initLaneCopyRepo(t, lane)
	large := filepath.Join(main, "large.bin")
	file, err := os.Create(large)
	if err != nil {
		t.Fatal(err)
	}
	if err := file.Truncate(maxPlannedBytes + 1); err != nil {
		_ = file.Close()
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	if count, err := applyLaneCopy(t, main, lane, []string{"large.bin"}, nil); err == nil || !strings.Contains(err.Error(), "50 MB") || count != 0 {
		t.Fatalf("Apply returned count=%d err=%v, want 50 MB limit error", count, err)
	}
	if _, err := os.Stat(filepath.Join(lane, "large.bin")); !os.IsNotExist(err) {
		t.Fatalf("limit failure wrote into lane (stat error %v)", err)
	}
}

// Breaking lines: the exactlyListedPathOrDescendant error in plan (source) and the link check of safeInfo (destination).
func TestApplyRejectsMatchingSourceAndDestinationSymlinks(t *testing.T) {
	for _, side := range []string{"source", "destination"} {
		t.Run(side, func(t *testing.T) {
			main := filepath.Join(t.TempDir(), "main")
			lane := filepath.Join(t.TempDir(), "lane")
			outside := filepath.Join(t.TempDir(), "outside.txt")
			initLaneCopyRepo(t, main)
			initLaneCopyRepo(t, lane)
			if err := os.WriteFile(outside, []byte("outside"), 0o644); err != nil {
				t.Fatal(err)
			}
			linkRoot := main
			if side == "destination" {
				linkRoot = lane
				writeLaneCopyFile(t, main, "link.txt", "source", 0o644)
			}
			if err := os.Symlink(outside, filepath.Join(linkRoot, "link.txt")); err != nil {
				t.Skipf("symlink creation unavailable: %v", err)
			}
			if count, err := applyLaneCopy(t, main, lane, []string{"link.txt"}, nil); err == nil || count != 0 {
				t.Fatalf("Apply returned count=%d err=%v, want symlink error", count, err)
			}
		})
	}
}

// Breaking lines: the link check of checkMainRoot; checking the ancestors of the root as well.
func TestCheckRootsRejectsLinkedMainButAllowsLinkedAncestor(t *testing.T) {
	parent := t.TempDir()
	realParent := filepath.Join(parent, "real")
	if err := os.MkdirAll(realParent, 0o755); err != nil {
		t.Fatal(err)
	}
	main := filepath.Join(realParent, "main")
	if err := os.Mkdir(main, 0o755); err != nil {
		t.Fatal(err)
	}
	lane := filepath.Join(parent, "lane")
	if err := os.Mkdir(lane, 0o755); err != nil {
		t.Fatal(err)
	}
	ancestorLink := filepath.Join(parent, "parent-link")
	if err := makeDirectoryLink(t, ancestorLink, realParent); err != nil {
		t.Skipf("directory link creation unavailable: %v", err)
	}
	if err := CheckRoots(filepath.Join(ancestorLink, "main"), lane); err != nil {
		t.Fatalf("CheckRoots rejected linked main ancestor: %v", err)
	}
	worktrees := filepath.Join(realParent, "worktrees")
	if err := os.Mkdir(worktrees, 0o755); err != nil {
		t.Fatal(err)
	}
	linkedLane := filepath.Join(ancestorLink, "worktrees", "lane")
	if err := os.Mkdir(filepath.Join(worktrees, "lane"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := CheckRoots(main, linkedLane); err != nil {
		t.Fatalf("CheckRoots rejected lane under linked ancestor: %v", err)
	}
	mainLink := filepath.Join(parent, "main-link")
	if err := makeDirectoryLink(t, mainLink, main); err != nil {
		t.Skipf("directory link creation unavailable: %v", err)
	}
	if err := CheckRoots(mainLink, lane); err == nil {
		t.Fatal("CheckRoots accepted a linked main root")
	}
}

// Breaking line: the HasPrefix half of exactlyListedPathOrDescendant.
func TestApplyRejectsExactSourcePathThroughLink(t *testing.T) {
	base := t.TempDir()
	main := filepath.Join(base, "main")
	lane := filepath.Join(base, "lane")
	outside := filepath.Join(base, "outside")
	initLaneCopyRepo(t, main)
	initLaneCopyRepo(t, lane)
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	writeLaneCopyFile(t, outside, "secret.txt", "outside", 0o644)
	if err := makeDirectoryLink(t, filepath.Join(main, "linked"), outside); err != nil {
		t.Skipf("directory link creation unavailable: %v", err)
	}
	if count, err := applyLaneCopy(t, main, lane, []string{"linked/secret.txt"}, nil); err == nil || count != 0 {
		t.Fatalf("Apply returned count=%d err=%v, want exact linked-path error", count, err)
	}
}

// Breaking line: `skipped++; continue` for a link in plan (a junction on Windows).
func TestApplySkipsSourceLinksAndSpecialFilesWithSummary(t *testing.T) {
	base := t.TempDir()
	main := filepath.Join(base, "main")
	lane := filepath.Join(base, "lane")
	outside := filepath.Join(base, "outside")
	initLaneCopyRepo(t, main)
	initLaneCopyRepo(t, lane)
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	writeLaneCopyFile(t, outside, "external.txt", "outside", 0o644)
	writeLaneCopyFile(t, main, "safe.txt", "safe", 0o644)
	if err := makeDirectoryLink(t, filepath.Join(main, "linked"), outside); err != nil {
		t.Skipf("directory link creation unavailable: %v", err)
	}
	want := "warning: skipped 1 link(s)"
	if runtime.GOOS != "windows" {
		want = "warning: skipped 3 link(s)"
		if err := os.Symlink(filepath.Join(outside, "external.txt"), filepath.Join(main, "file-link.txt")); err != nil {
			t.Fatal(err)
		}
		writeLaneCopyFile(t, main, "a:b.txt", "not portable", 0o644)
	}
	var stderr bytes.Buffer
	count, err := applyLaneCopy(t, main, lane, []string{"**/*"}, &stderr)
	if err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("Apply copied %d files, want only safe.txt", count)
	}
	if got := strings.TrimSpace(stderr.String()); !strings.HasPrefix(got, want) {
		t.Fatalf("unexpected skip summary %q", got)
	}
	if _, err := os.Lstat(filepath.Join(lane, "linked")); !os.IsNotExist(err) {
		t.Fatalf("link target was copied (stat error %v)", err)
	}
}

func makeDirectoryLink(t *testing.T, link, target string) error {
	t.Helper()
	if runtime.GOOS != "windows" {
		return os.Symlink(target, link)
	}
	if out, err := platform.Command(t.Context(), "cmd", "/c", "mklink", "/J", link, target).CombinedOutput(); err != nil {
		return fmt.Errorf("mklink /J: %w: %s", err, out)
	}
	return nil
}

// Breaking line: gitcmd.Bytes in gitCachedFiles, which drops the inherited GIT_* variables.
func TestGitCachedFilesUsesGitcmdAndPreservesNULPaths(t *testing.T) {
	root := t.TempDir()
	initLaneCopyRepo(t, root)
	name := "with spaces.txt"
	writeLaneCopyFile(t, root, name, "content", 0o644)
	gitLaneCopy(t, root, "add", "--", name)
	other := filepath.Join(t.TempDir(), "other")
	initLaneCopyRepo(t, other)
	t.Setenv("GIT_DIR", filepath.Join(other, ".git"))
	tracked, err := gitCachedFiles(t.Context(), mustOpenRoot(t, root))
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := tracked[name]; !ok {
		t.Fatalf("NUL-delimited git path missing: %#v", tracked)
	}
}

func mustOpenRoot(t *testing.T, dir string) *os.Root {
	t.Helper()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })
	return root
}

// Breaking line: the .git marker check of a directory in plan.
func TestApplyPrunesNestedRepositories(t *testing.T) {
	base := t.TempDir()
	main := filepath.Join(base, "main")
	lane := filepath.Join(base, "lane")
	initLaneCopyRepo(t, main)
	initLaneCopyRepo(t, lane)
	writeLaneCopyFile(t, main, "nested-repo/secret.txt", "nested", 0o644)
	if err := os.Mkdir(filepath.Join(main, "nested-repo", ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeLaneCopyFile(t, main, "safe.txt", "safe", 0o644)
	if count, err := applyLaneCopy(t, main, lane, []string{"**/*"}, nil); err != nil || count != 1 {
		t.Fatalf("Apply returned count=%d err=%v, want one file outside nested repository", count, err)
	}
	if _, err := os.Lstat(filepath.Join(lane, "nested-repo")); !os.IsNotExist(err) {
		t.Fatalf("nested repository was copied (stat error %v)", err)
	}
}

// Breaking line: path.Match in ValidateWorktreeCopyPattern.
func TestValidateRejectsInvalidGlob(t *testing.T) {
	if err := cfgmodel.ValidateWorktreeCopyPattern("bad/["); err == nil {
		t.Fatal("shared validator accepted malformed glob")
	}
	if err := validate("bad/["); err == nil {
		t.Fatal("lane-copy validator accepted malformed glob")
	}
}

// TestApplyRejectsInvalidAndReservedPaths catches bypassing validation or broad-glob metadata skips.
func TestApplyRejectsInvalidAndReservedPaths(t *testing.T) {
	main := filepath.Join(t.TempDir(), "main")
	lane := filepath.Join(t.TempDir(), "lane")
	initLaneCopyRepo(t, main)
	initLaneCopyRepo(t, lane)
	writeLaneCopyFile(t, main, "safe.txt", "safe", 0o644)
	writeLaneCopyFile(t, main, ".rush/private.txt", "private", 0o644)
	for _, pattern := range []string{"../outside.txt", ".rush/private.txt", "worktrees/*"} {
		if count, err := applyLaneCopy(t, main, lane, []string{pattern}, nil); err == nil || count != 0 {
			t.Errorf("pattern %q returned count=%d err=%v, want validation error", pattern, count, err)
		}
	}
	if count, err := applyLaneCopy(t, main, lane, []string{"**/*"}, nil); err != nil || count != 1 {
		t.Fatalf("broad reserved-path skip returned count=%d err=%v, want one safe file", count, err)
	}
}
