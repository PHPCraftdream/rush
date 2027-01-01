package writescope

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

// hashLimit bounds content hashing; a larger file is compared by size and
// modification time.
const hashLimit = 64 << 20

// absentFile is the fingerprint of a path that does not exist.
const absentFile = "absent"

// treeState is every path of a git worktree that differs from HEAD, with a
// fingerprint of its content. Untracked directories are expanded to files.
type treeState struct {
	head        string // full commit; empty for an unborn HEAD
	files       map[string]treeEntry
	ignored     map[string]string // path to stat print; git shows no change of these
	ignoredDirs map[string]bool   // not listed file by file: one may be node_modules
}

type treeEntry struct {
	print string
	added bool
}

// Guard is the after-the-fact half of a write scope: it remembers the
// worktree as it was before the run and reports what changed outside the
// scope since then. Not safe for concurrent use.
type Guard struct {
	scope   *Scope
	root    string
	prefix  string // root's offset below the repository top, "" at the top
	skip    string // root-relative directory never checked (the session store)
	base    treeState
	baseErr error
	started time.Time
	// verified maps a path a verify round changed to its fingerprint after
	// that round: the exclusion ends as soon as anything else changes it.
	verified map[string]string
}

// NewGuard snapshots root before the run. A nil scope yields a nil guard.
// skipDir is the session store, which the run itself writes.
func NewGuard(ctx context.Context, scope *Scope, skipDir string) *Guard {
	if scope == nil {
		return nil
	}
	g := &Guard{scope: scope, root: scope.root, started: time.Now(), verified: map[string]string{}}
	if skipDir != "" {
		if rel, err := filepath.Rel(g.root, skipDir); err == nil && filepath.IsLocal(rel) && rel != "." {
			g.skip = toSlashRel(rel)
		}
	}
	prefix, err := gitRaw(ctx, g.root, "rev-parse", "--show-prefix")
	if err != nil {
		g.baseErr = err
		return g
	}
	g.prefix = strings.TrimSuffix(strings.TrimRight(prefix, "\r\n"), "/")
	g.base, g.baseErr = g.read(ctx)
	return g
}

// Check returns the paths changed outside the scope since NewGuard. An error
// means the worktree could not be compared, not that it is clean.
func (g *Guard) Check(ctx context.Context) ([]Violation, error) {
	if g == nil {
		return nil, nil
	}
	if g.baseErr != nil {
		return nil, g.baseErr
	}
	now, err := g.read(ctx)
	if err != nil {
		return nil, err
	}
	changes, err := g.changes(ctx, g.base, now)
	if err != nil {
		return nil, err
	}
	excluded := make(map[string]bool, len(g.verified))
	for path, print := range g.verified {
		excluded[path] = g.printOf(now, path) == print
	}
	return g.scope.CheckChanges(changes, excluded), nil
}

// AroundVerify runs one verify round and excludes the paths it changed from
// later checks; a deny glob still applies to them.
func (g *Guard) AroundVerify(ctx context.Context, round func()) {
	if g == nil || g.baseErr != nil {
		round()
		return
	}
	pre, preErr := g.read(ctx)
	round()
	post, postErr := g.read(context.WithoutCancel(ctx))
	if preErr != nil || postErr != nil {
		return
	}
	changes, err := g.changes(context.WithoutCancel(ctx), pre, post)
	if err != nil {
		return
	}
	for _, change := range changes {
		g.verified[change.Path] = g.printOf(post, change.Path)
	}
}

// Revert restores violating paths to the commit the run started from.
func (g *Guard) Revert(ctx context.Context, violations []Violation) ([]string, []RevertRefusal) {
	preDirty := make(map[string]bool, len(g.base.files)+len(g.base.ignored))
	for path := range g.base.files {
		preDirty[path] = true
	}
	for path := range g.base.ignored {
		preDirty[path] = true
	}
	uncertain := map[string]bool{}
	for _, violation := range violations {
		path := toSlashRel(violation.Path)
		if g.base.underIgnoredDir(path) {
			uncertain[path] = true
		}
	}
	return revert(ctx, g.root, g.base.head, violations, preDirty, uncertain)
}

func (g *Guard) read(ctx context.Context) (treeState, error) {
	state := treeState{files: map[string]treeEntry{}, ignored: map[string]string{}, ignoredDirs: map[string]bool{}}
	head, err := headCommit(ctx, g.root)
	if err != nil {
		return treeState{}, err
	}
	state.head = head
	out, err := gitRaw(ctx, g.root, "status", "--porcelain=v1", "-z", "--untracked-files=all", "--ignored=matching", "--no-renames")
	if err != nil {
		return treeState{}, err
	}
	for _, record := range strings.Split(out, "\x00") {
		if len(record) < 4 {
			continue
		}
		xy, path := record[:2], g.relative(record[3:])
		if g.skipped(path) {
			continue
		}
		if xy == "!!" {
			if strings.HasSuffix(record, "/") {
				state.ignoredDirs[path] = true
			} else {
				state.ignored[path] = g.statPrint(path)
			}
			continue
		}
		state.files[path] = treeEntry{print: g.fingerprint(path) + xySuffix(g, path, xy), added: xy == "??" || strings.Contains(xy, "A")}
	}
	return state, nil
}

// headCommit returns HEAD's commit, "" only for a proven unborn branch: a
// failed rev-parse alone would turn every tracked file into an added one.
func headCommit(ctx context.Context, root string) (string, error) {
	head, err := gitRaw(ctx, root, "rev-parse", "--verify", "--quiet", "HEAD")
	if err == nil {
		return strings.TrimSpace(head), nil
	}
	ref, refErr := gitRaw(ctx, root, "symbolic-ref", "--quiet", "HEAD")
	if refErr != nil {
		return "", err
	}
	found, listErr := gitRaw(ctx, root, "for-each-ref", "--format=%(objectname)", strings.TrimSpace(ref))
	if listErr != nil || found != "" {
		return "", err
	}
	return "", nil
}

// xySuffix keeps git's own state for a directory (a submodule or a nested
// repository), whose content is not hashed.
func xySuffix(g *Guard, path, xy string) string {
	if info, err := os.Lstat(filepath.Join(g.root, filepath.FromSlash(path))); err == nil && info.IsDir() {
		return xy
	}
	return ""
}

// changes lists what differs between two states of the same worktree,
// including paths that were committed in between.
func (g *Guard) changes(ctx context.Context, before, after treeState) ([]Change, error) {
	status := map[string]string{}
	if before.head != after.head {
		from := before.head
		if from == "" {
			from = emptyTree
		}
		to := after.head
		if to == "" {
			to = emptyTree
		}
		out, err := gitRaw(ctx, g.root, "diff", "--name-status", "-z", "--no-renames", from, to)
		if err != nil {
			return nil, err
		}
		fields := strings.Split(strings.TrimSuffix(out, "\x00"), "\x00")
		for i := 0; i+1 < len(fields); i += 2 {
			if path := g.relative(fields[i+1]); !g.skipped(path) {
				status[path] = "modified"
				if fields[i] == "A" {
					status[path] = "added"
				}
			}
		}
	}
	for path, entry := range after.files {
		if entry.added {
			status[path] = "added"
		} else if status[path] == "" {
			status[path] = "modified"
		}
	}
	for path := range before.files {
		status[path] = "modified" // existed, or was already deleted, before
	}
	changes := make([]Change, 0, len(status))
	for path, kind := range status {
		if was, ignored := before.ignored[path]; ignored && was == g.statPrint(path) {
			continue
		}
		if kind == "added" && before.underIgnoredDir(path) && g.olderThanRun(path) {
			continue // an old file that git only now shows
		}
		if was, dirty := before.files[path]; dirty && was.print == g.printOf(after, path) {
			continue
		}
		if now := g.printOf(after, path); now == absentFile {
			kind = "deleted"
		}
		changes = append(changes, Change{Path: path, Status: kind})
	}
	slices.SortFunc(changes, func(a, b Change) int { return strings.Compare(a.Path, b.Path) })
	return changes, nil
}

// emptyTree is git's well-known empty tree, the parent of a first commit.
const emptyTree = "4b825dc642cb6eb9a060e54bf8d69288fbee4904"

// underIgnoredDir also holds for a guard that stands inside the ignored
// directory, which is then "." or above it.
func (s treeState) underIgnoredDir(path string) bool {
	for dir := range s.ignoredDirs {
		if dir == "." || dir == ".." || strings.HasSuffix(dir, "/..") || path == dir || strings.HasPrefix(path, dir+"/") {
			return true
		}
	}
	return false
}

func (g *Guard) olderThanRun(path string) bool {
	info, err := os.Lstat(filepath.Join(g.root, filepath.FromSlash(path)))
	return err == nil && info.ModTime().Before(g.started)
}

// statPrint is a fingerprint without the content: ignored files are many.
func (g *Guard) statPrint(path string) string {
	return FileFingerprint(filepath.Join(g.root, filepath.FromSlash(path)), -1)
}

func (g *Guard) printOf(state treeState, path string) string {
	if entry, ok := state.files[path]; ok {
		return entry.print
	}
	return g.fingerprint(path)
}

func (g *Guard) fingerprint(rel string) string {
	return FileFingerprint(filepath.Join(g.root, filepath.FromSlash(rel)), hashLimit)
}

// FileFingerprint identifies the file at full: mode, size and content hash, or
// modification time instead of the hash when it is larger than hashMax.
func FileFingerprint(full string, hashMax int64) string {
	info, err := os.Lstat(full)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return absentFile
	case err != nil:
		return "unreadable"
	case info.Mode()&os.ModeSymlink != 0:
		target, _ := os.Readlink(full)
		return "link:" + target
	case info.IsDir():
		return "dir:"
	}
	stat := fmt.Sprintf("%o:%d:", info.Mode().Perm()&0o111, info.Size())
	if info.Size() > hashMax || !info.Mode().IsRegular() {
		return stat + strconv.FormatInt(info.ModTime().UnixNano(), 10)
	}
	file, err := os.Open(full)
	if err != nil {
		return stat + "unreadable"
	}
	defer file.Close()
	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		return stat + "unreadable"
	}
	return stat + hex.EncodeToString(hash.Sum(nil))
}

// relative converts git's repository-relative path to a root-relative one.
func (g *Guard) relative(path string) string {
	path = strings.TrimSuffix(path, "/")
	if g.prefix == "" {
		return path
	}
	rel, err := filepath.Rel(filepath.FromSlash(g.prefix), filepath.FromSlash(path))
	if err != nil {
		return path
	}
	return filepath.ToSlash(rel)
}

func (g *Guard) skipped(path string) bool {
	return g.skip != "" && (path == g.skip || strings.HasPrefix(path, g.skip+"/"))
}
