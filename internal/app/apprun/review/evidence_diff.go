// Git-snapshot evidence: reading the working tree and parsing the
// porcelain status / diff --numstat lines that feed the before/after diff.

package review

import (
	"context"
	"io"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/PHPCraftdream/rush/internal/kit/sys/gitcmd"
)

// ReadGitSnapshot reads the working tree at dir. A missing git binary, a
// directory that is not inside a work tree, or any failure of the status
// command yields GitSnapshot{OK: false} — the evidence then says plainly that
// there is no repository instead of guessing.
func ReadGitSnapshot(ctx context.Context, dir string) GitSnapshot {
	if strings.TrimSpace(dir) == "" {
		return GitSnapshot{}
	}
	out, err := EvidenceGit(ctx, dir, "-c", "core.quotepath=off", "status", "--porcelain=v1", "--branch", "--untracked-files=all")
	if err != nil {
		return GitSnapshot{}
	}
	snap := GitSnapshot{
		OK:      true,
		Status:  make(map[string]string),
		Numstat: make(map[string]string),
		Renames: make(map[string]string),
	}
	for i, line := range strings.Split(out, "\n") {
		line = strings.TrimRight(line, "\r")
		if i == 0 {
			snap.Branch = evidenceStatusBranch(line)
			continue
		}
		if path, xy, ok := evidenceStatusEntry(line); ok {
			snap.Status[path] = xy
			if from, ok := evidenceStatusRename(line); ok {
				snap.Renames[path] = from
			}
		}
	}
	// An empty repository has no HEAD, and `git diff HEAD` fails there; the
	// plain working-tree diff is the best available answer for it.
	numstat, numErr := EvidenceGit(ctx, dir, "-c", "core.quotepath=off", "diff", "--numstat", "HEAD")
	if numErr != nil {
		if numstat, numErr = EvidenceGit(ctx, dir, "-c", "core.quotepath=off", "diff", "--numstat"); numErr != nil {
			numstat = ""
		}
	}
	for _, line := range strings.Split(numstat, "\n") {
		if path, entry, ok := evidenceNumstatEntry(line); ok {
			snap.Numstat[path] = entry
		}
	}
	if head, headErr := EvidenceGit(ctx, dir, "rev-parse", "--short", "HEAD"); headErr == nil {
		snap.Head = strings.TrimSpace(head)
	}
	snap.Root, snap.Untracked = readUntracked(ctx, dir)
	snap.Tracked = readTracked(snap.Root, snap.Status)
	return snap
}

// EvidenceGit runs one bounded, non-locking git command in dir.
func EvidenceGit(ctx context.Context, dir string, args ...string) (string, error) {
	runCtx, cancel := context.WithTimeout(ctx, reviewEvidenceGitTimeout)
	defer cancel()
	cmd := gitcmd.Command(runCtx, dir, args...)
	cmd.Env = evidenceGitEnv(cmd.Env)
	var out strings.Builder
	cmd.Stdout = &out
	// Stderr must not reach the porcelain parser; on failure it stays unsurfaced.
	cmd.Stderr = io.Discard
	if err := cmd.Run(); err != nil {
		return "", err
	}
	return out.String(), nil
}

// evidenceGitEnv returns env and forces
// GIT_OPTIONAL_LOCKS=0 unless the operator already set it: a read-only status
// must not be able to refresh .git/index (and leave an index.lock behind) in
// a tree several agents share. Same reasoning as shell.go's A8 fix.
func evidenceGitEnv(env []string) []string {
	const marker = "GIT_OPTIONAL_LOCKS"
	for _, entry := range env {
		if entry == marker || strings.HasPrefix(entry, marker+"=") {
			return env
		}
	}
	return append(env, marker+"=0")
}

// evidenceStatusBranch parses the `## branch...upstream [ahead N]` header of
// `git status --porcelain=v1 --branch`. An empty repository prints
// "## No commits yet on <branch>" instead.
func evidenceStatusBranch(line string) string {
	rest := strings.TrimPrefix(strings.TrimRight(line, "\r"), "## ")
	if after, ok := strings.CutPrefix(rest, "No commits yet on "); ok {
		return after
	}
	if i := strings.Index(rest, "..."); i > 0 {
		return rest[:i]
	}
	if i := strings.IndexAny(rest, " \t"); i > 0 {
		return rest[:i]
	}
	return rest
}

// evidenceStatusEntry splits one porcelain status line into its two XY
// columns and its path. Rename/copy entries read "XY old -> new", where the
// new path is the one that matters for the diff.
func evidenceStatusEntry(line string) (path, xy string, ok bool) {
	if len(line) < 4 {
		return "", "", false
	}
	xy = line[:2]
	rest := strings.TrimRight(strings.TrimPrefix(line[2:], " "), "\r")
	if rest == "" {
		return "", "", false
	}
	if i := strings.LastIndex(rest, " -> "); i >= 0 {
		rest = rest[i+len(" -> "):]
	}
	if rest == "" {
		return "", "", false
	}
	return UnquoteGitPath(rest), xy, true
}

// evidenceStatusRename reports whether one porcelain status line is a
// rename/copy entry ("XY old -> new") and, if so, returns the old path.
// It reuses the same line[2:] remainder logic as evidenceStatusEntry.
func evidenceStatusRename(line string) (from string, ok bool) {
	if len(line) < 4 {
		return "", false
	}
	rest := strings.TrimRight(strings.TrimPrefix(line[2:], " "), "\r")
	i := strings.LastIndex(rest, " -> ")
	if i <= 0 {
		return "", false
	}
	from = rest[:i]
	if from == "" {
		return "", false
	}
	return UnquoteGitPath(from), true
}

// evidenceNumstatEntry splits one `git diff --numstat` line
// ("<added>\t<deleted>\t<path>") into path and the raw add/delete columns.
// Binary files report "-" for both columns, which is kept verbatim.
func evidenceNumstatEntry(line string) (path, entry string, ok bool) {
	parts := strings.Split(strings.TrimRight(line, "\r"), "\t")
	if len(parts) < 3 {
		return "", "", false
	}
	path = strings.Join(parts[2:], "\t")
	if path == "" {
		return "", "", false
	}
	// Quoting wraps the whole path field, including a rename's
	// `"old" => "new"` pseudo-path, so one unquote of the joined field covers
	// every numstat shape.
	return UnquoteGitPath(path), parts[0] + "\t" + parts[1], true
}

// UnquoteGitPath decodes git's C-style quoted path ("\"a \\\"b\\\" c.txt\"")
// with strconv.Unquote. Only double-quoted strings are unquoted — git quotes
// paths only in this C-quoted form, so a literal path that merely starts with
// a backtick or single quote must pass through untouched.
func UnquoteGitPath(p string) string {
	if !strings.HasPrefix(p, `"`) || !strings.HasSuffix(p, `"`) {
		return p
	}
	if unquoted, err := strconv.Unquote(p); err == nil {
		return unquoted
	}
	return p
}

// UntrackedDuringRun lists the paths the run added as untracked files: status
// "??" now that was not already "??" before it started. Sorted.
func UntrackedDuringRun(before, after GitSnapshot) []string {
	var out []string
	for path, xy := range after.Status {
		if was, known := before.Status[path]; xy == "??" && !(known && was == "??") {
			out = append(out, path)
		}
	}
	slices.Sort(out)
	return out
}

// BoundedUntrackedDiff renders no-index hunks for the shown untracked paths,
// stopping once the section itself reaches runeCap (at most runeCap+1 runes).
// Status paths are relative to the repository root, so the root is resolved
// once (rev-parse --show-toplevel) and each diff runs from that root, so the
// root-relative path is passed as-is; with no matching paths nothing is
// invoked at all.
func BoundedUntrackedDiff(ctx context.Context, dir string, untracked, shown []string, runeCap int) string {
	var targets []string
	for _, p := range untracked {
		if slices.Contains(shown, p) {
			targets = append(targets, p)
		}
	}
	if len(targets) == 0 {
		return ""
	}
	base := dir
	if root, err := EvidenceGit(ctx, dir, "rev-parse", "--show-toplevel"); err == nil {
		if trimmed := strings.TrimRight(root, "\r\n"); trimmed != "" {
			base = trimmed
		}
	}
	var b strings.Builder
	for _, p := range targets {
		// The no-index diff runs with cwd = repository root, so the
		// root-relative status path can be passed as-is; absolute paths
		// would leak into the diff header.
		b.WriteString(EvidenceGitUntrackedDiff(ctx, base, p))
		if utf8.RuneCountInString(b.String()) > runeCap {
			break
		}
	}
	out := b.String()
	if runes := []rune(out); len(runes) > runeCap+1 {
		return string(runes[:runeCap+1])
	}
	return out
}

// EvidenceGitUntrackedDiff returns `git diff --no-index` output for one
// untracked path, so the reviewer's diff block can show a file that is not in
// HEAD yet. The null device stands in for the nonexistent "before" blob.
// The capture is capped by limitedWriter, which discards the overflow mid-run.
func EvidenceGitUntrackedDiff(ctx context.Context, dir, path string) string {
	runCtx, cancel := context.WithTimeout(ctx, reviewEvidenceGitTimeout)
	defer cancel()
	// Git for Windows understands the literal "/dev/null"; os.DevNull ("NUL")
	// would break the no-index comparison there.
	cmd := gitcmd.Command(runCtx, dir, "-c", "core.quotepath=off", "diff", "--no-index", "--", "/dev/null", path)
	cmd.Env = evidenceGitEnv(cmd.Env)
	var out limitedWriter
	cmd.Stdout = &out
	cmd.Stderr = io.Discard
	_ = cmd.Run()
	return out.String()
}

// noIndexRuneCap bounds one untracked-diff capture; overflow is discarded.
const noIndexRuneCap = 100001

// limitedWriter keeps the first noIndexRuneCap runes of what it receives and
// silently discards the rest, so a huge untracked file cannot flood memory.
type limitedWriter struct {
	buf  []rune
	done bool
}

func (l *limitedWriter) Write(p []byte) (int, error) {
	if l.done {
		return len(p), nil
	}
	for _, r := range string(p) {
		if len(l.buf) >= noIndexRuneCap {
			l.done = true
			return len(p), nil
		}
		l.buf = append(l.buf, r)
	}
	return len(p), nil
}

func (l *limitedWriter) String() string { return string(l.buf) }
