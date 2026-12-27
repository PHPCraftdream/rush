// Tests for git path unquoting (quoted spaces / non-ASCII / `"` in names) and
// the reviewer untracked-diff helpers. Real-repository tests need no sleeps;
// the quoted-name one skips Windows, which cannot create a name with `"`.

package review

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"
)

// strconv.Unquote decodes git's quoted paths (\" \\ \t and octal escapes);
// plain paths and malformed quoting pass through unchanged.
func TestUnquoteGitPath(t *testing.T) {
	cases := []struct{ in, want string }{
		{"plain.txt", "plain.txt"},
		{"unterminated", "unterminated"},
		{`"tab\there"`, "tab\there"},
		{`"we \"ird\\name.txt"`, `we "ird\name.txt`},
		{`"bad \q escape"`, `"bad \q escape"`},
		// Only double-quoted git paths are unquoted: a literal path that
		// starts with a backtick or a single quote must survive verbatim.
		{"`tick`.txt", "`tick`.txt"},
		{"`literal`", "`literal`"},
		{"'sq'.txt", "'sq'.txt"},
		{"'x'", "'x'"},
		{"`single `quoted` backtick`", "`single `quoted` backtick`"},
		{"'single quoted string'", "'single quoted string'"},
	}
	for _, tc := range cases {
		require.Equal(t, tc.want, UnquoteGitPath(tc.in), "input %q", tc.in)
	}
}

func TestEvidenceStatusEntry_QuotedPath(t *testing.T) {
	path, xy, ok := evidenceStatusEntry(`?? "my \"quoted\" name.txt"`)
	require.True(t, ok)
	require.Equal(t, `my "quoted" name.txt`, path)
	require.Equal(t, "??", xy)
}

func TestEvidenceStatusRename_QuotedPaths(t *testing.T) {
	line := `R  "old \"x\" name.txt" -> "new name.txt"`
	from, ok := evidenceStatusRename(line)
	require.True(t, ok)
	require.Equal(t, `old "x" name.txt`, from)
	path, xy, ok2 := evidenceStatusEntry(line)
	require.True(t, ok2)
	require.Equal(t, "new name.txt", path)
	require.Equal(t, "R ", xy)
}

func TestEvidenceNumstatEntry_QuotedPath(t *testing.T) {
	path, entry, ok := evidenceNumstatEntry("3\t1\t\"sp ace \\\"q\\\" name.txt\"")
	require.True(t, ok)
	require.Equal(t, `sp ace "q" name.txt`, path)
	require.Equal(t, "3\t1", entry)
}

// UntrackedDuringRun names only the files THIS run left untracked: an
// untracked file inherited from before is excluded, tracked edits are not
// untracked at all.
func TestUntrackedDuringRun(t *testing.T) {
	before := GitSnapshot{OK: true, Status: map[string]string{"old.txt": "??", "kept.txt": "??"}}
	after := GitSnapshot{OK: true, Status: map[string]string{"kept.txt": "??", "new.txt": "??", "edited.txt": "M"}}
	require.Equal(t, []string{"new.txt"}, UntrackedDuringRun(before, after))
}

// BoundedUntrackedDiff keeps only shown paths and stops near the rune cap.
func TestBoundedUntrackedDiff(t *testing.T) {
	dir := initGitRepo(t)
	for _, name := range []string{"a.txt", "b.txt", "c.txt"} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte("hunk body line\n"), 0o644))
	}
	out := BoundedUntrackedDiff(context.Background(), dir, []string{"a.txt", "b.txt", "c.txt"}, []string{"a.txt"}, 10000)
	require.Contains(t, out, "a.txt")
	require.NotContains(t, out, "b.txt")
	short := BoundedUntrackedDiff(context.Background(), dir, []string{"a.txt", "b.txt"}, []string{"a.txt", "b.txt"}, 40)
	require.Less(t, len([]rune(short)), 80)
}

// End to end: a non-ASCII file name survives the snapshot on every platform.
func TestReadGitSnapshot_NonASCIIName(t *testing.T) {
	dir := initGitRepo(t)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "café naïve.txt"), []byte("x\n"), 0o644))
	snap := ReadGitSnapshot(context.Background(), dir)
	require.True(t, snap.OK)
	require.Equal(t, "??", snap.Status["café naïve.txt"])
}

// Linux only: Windows cannot create a file name containing `"` and this is
// the one case `core.quotepath=off` still C-quotes.
func TestReadGitSnapshot_QuotedName(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows forbids double quotes in file names")
	}
	dir := initGitRepo(t)
	name := `we"ird name.txt`
	require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte("x\n"), 0o644))
	snap := ReadGitSnapshot(context.Background(), dir)
	require.True(t, snap.OK)
	require.Equal(t, "??", snap.Status[name], "the quoted name must be decoded, not kept C-quoted")
}

// Untracked paths are repository-root-relative: resolving them from a
// subdirectory working dir still finds the file, via one --show-toplevel call.
func TestBoundedUntrackedDiff_SubdirRoot(t *testing.T) {
	dir := initGitRepo(t)
	sub := filepath.Join(dir, "nested", "deep")
	require.NoError(t, os.MkdirAll(sub, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(sub, "fresh.txt"), []byte("untracked hunk line\n"), 0o644))
	out := BoundedUntrackedDiff(context.Background(), sub, []string{"nested/deep/fresh.txt"}, []string{"nested/deep/fresh.txt"}, 10000)
	require.Contains(t, out, "untracked hunk line")
	// An empty matching list invokes nothing and returns nothing.
	require.Empty(t, BoundedUntrackedDiff(context.Background(), sub, []string{"nested/deep/fresh.txt"}, nil, 10000))
}

// Untracked files get real diff hunks via --no-index against the null device.
func TestEvidenceGitUntrackedDiff(t *testing.T) {
	dir := initGitRepo(t)
	path := "fresh.txt"
	require.NoError(t, os.WriteFile(filepath.Join(dir, path), []byte("untracked hunk line\n"), 0o644))
	out := EvidenceGitUntrackedDiff(context.Background(), dir, path)
	require.Contains(t, out, "untracked hunk line")
	require.Contains(t, out, "new file")
}
