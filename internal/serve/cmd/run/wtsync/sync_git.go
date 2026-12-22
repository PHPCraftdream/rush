// Git plumbing for the `wtsync` worktree sync feature: listing worktrees,
// resolving the main checkout root, live session probing, and the low-level
// index/staging helpers the conflict strategies use.
package wtsync

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"

	"github.com/PHPCraftdream/rush/internal/kit/sys/platform"
	sessionlock "github.com/PHPCraftdream/rush/internal/session/proc/sessionlock"
)

// WorktreeDirName is the subdirectory of the main checkout holding all
// rush-managed linked worktrees.
const WorktreeDirName = "worktrees"

// SyncConflictExitCode is the exit code the sync command uses when the
// sync cannot proceed because conflicts were left unresolved.
const SyncConflictExitCode = 66

// worktreeSlugRE restricts slugs to single path segments safe on every
// platform: lowercase letters, digits, dots, underscores and hyphens,
// none of them leading.
var worktreeSlugRE = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*$`)

// windowsReservedNames are device names Windows reserves case-
// insensitively, with or without an extension; a slug matching one of
// them would create an unusable (or dangerous) directory.
var windowsReservedNames = map[string]bool{
	"con": true, "prn": true, "aux": true, "nul": true,
	"com1": true, "com2": true, "com3": true, "com4": true, "com5": true,
	"com6": true, "com7": true, "com8": true, "com9": true,
	"lpt1": true, "lpt2": true, "lpt3": true, "lpt4": true, "lpt5": true,
	"lpt6": true, "lpt7": true, "lpt8": true, "lpt9": true,
}

// isWindowsHost reports whether rush is running on Windows.
func isWindowsHost() bool {
	return runtime.GOOS == "windows"
}

// WorktreeEntry is one record of `git worktree list --porcelain`.
type WorktreeEntry struct {
	Path     string // Absolute native-separator cleaned path.
	Head     string // Commit sha, when present.
	Branch   string // Short branch name (no refs/heads/ prefix); "" when detached/bare.
	Bare     bool
	Detached bool
}

// stripHookGitEnv removes the hook-exported git environment variables
// (GIT_DIR, GIT_WORK_TREE, GIT_COMMON_DIR, GIT_INDEX_FILE) from the
// child command's environment. Rush is often launched from inside a git
// hook, and a stale GIT_DIR would redirect every git invocation in this
// package to the wrong repository.
func stripHookGitEnv(cmd *exec.Cmd) {
	stripped := map[string]bool{
		"GIT_DIR": true, "GIT_WORK_TREE": true,
		"GIT_COMMON_DIR": true, "GIT_INDEX_FILE": true,
	}
	env := os.Environ()
	filtered := make([]string, 0, len(env))
	for _, entry := range env {
		if i := strings.IndexByte(entry, '='); i > 0 && stripped[entry[:i]] {
			continue
		}
		filtered = append(filtered, entry)
	}
	cmd.Env = filtered
}

// envWithoutGitHookVars filters the hook-exported git environment
// variables out of env, for commands that take an explicit env slice
// instead of an exec.Cmd.
func envWithoutGitHookVars(env []string) []string {
	stripped := map[string]bool{
		"GIT_DIR": true, "GIT_WORK_TREE": true,
		"GIT_COMMON_DIR": true, "GIT_INDEX_FILE": true,
	}
	filtered := make([]string, 0, len(env))
	for _, entry := range env {
		if i := strings.IndexByte(entry, '='); i > 0 && stripped[entry[:i]] {
			continue
		}
		filtered = append(filtered, entry)
	}
	return filtered
}

// GitIn runs one git command in dir, strips the hook-exported git
// variables from its environment, and returns the trimmed stdout. On
// failure the error names the git arguments and includes stderr.
func GitIn(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := platform.Command(ctx, "git", args...)
	cmd.Dir = dir
	stripHookGitEnv(cmd)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			return "", fmt.Errorf("git %s in %s failed: %s: %w",
				strings.Join(args, " "), dir, msg, err)
		}
		return "", fmt.Errorf("git %s in %s failed: %w",
			strings.Join(args, " "), dir, err)
	}
	return strings.TrimSpace(string(out)), nil
}

// gitCombined runs one git command in dir and returns the trimmed
// combined stdout+stderr. The error keeps the underlying exec error so
// gitExitCode can inspect the exit status.
func gitCombined(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := platform.Command(ctx, "git", args...)
	cmd.Dir = dir
	stripHookGitEnv(cmd)
	out, err := cmd.CombinedOutput()
	outStr := strings.TrimSpace(string(out))
	if err != nil {
		if outStr != "" {
			return "", fmt.Errorf("git %s in %s failed: %s: %w",
				strings.Join(args, " "), dir, outStr, err)
		}
		return "", fmt.Errorf("git %s in %s failed: %w",
			strings.Join(args, " "), dir, err)
	}
	return outStr, nil
}

// gitInBytes runs one git command in dir and returns the RAW (untrimmed)
// stdout bytes. On failure the error names the git arguments and includes
// the trimmed stderr.
func gitInBytes(ctx context.Context, dir string, args ...string) ([]byte, error) {
	cmd := platform.Command(ctx, "git", args...)
	cmd.Dir = dir
	stripHookGitEnv(cmd)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			return nil, fmt.Errorf("git %s in %s failed: %s: %w",
				strings.Join(args, " "), dir, msg, err)
		}
		return nil, fmt.Errorf("git %s in %s failed: %w",
			strings.Join(args, " "), dir, err)
	}
	return out, nil
}

// gitExitCode extracts the exit code of a finished git command. It
// returns ok=false when the process could not be started or the error is
// not an exit-status error.
func gitExitCode(err error) (int, bool) {
	var exitErr *exec.ExitError
	if ok := errors.As(err, &exitErr); !ok {
		return 0, false
	}
	return exitErr.ExitCode(), true
}

// cleanGitPath converts a slash path reported by git into a cleaned
// absolute native path relative to dir.
func cleanGitPath(dir, p string) string {
	if !filepath.IsAbs(p) {
		p = filepath.Join(dir, filepath.FromSlash(p))
	}
	if !filepath.IsAbs(p) {
		p = filepath.Clean(p)
	}
	return filepath.Clean(filepath.FromSlash(p))
}

// ListGitWorktrees parses `git worktree list --porcelain` output.
// Records are separated by blank lines; attribute lines are "worktree
// <path>", "HEAD <sha>", "branch refs/heads/<name>", "detached", "bare",
// and "locked ..." (locked lines are ignored). Git prints forward
// slashes on Windows, so each path is converted to a cleaned absolute
// native path relative to dir.
func ListGitWorktrees(ctx context.Context, dir string) ([]WorktreeEntry, error) {
	out, err := GitIn(ctx, dir, "worktree", "list", "--porcelain")
	if err != nil {
		return nil, err
	}
	var entries []WorktreeEntry
	var cur *WorktreeEntry
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimRight(line, "\r")
		if line == "" {
			cur = nil
			continue
		}
		attr, value, _ := strings.Cut(line, " ")
		switch attr {
		case "worktree":
			entries = append(entries, WorktreeEntry{})
			cur = &entries[len(entries)-1]
			cur.Path = cleanGitPath(dir, value)
		case "HEAD":
			if cur != nil {
				cur.Head = value
			}
		case "branch":
			if cur != nil {
				cur.Branch = strings.TrimPrefix(value, "refs/heads/")
			}
		case "detached":
			if cur != nil {
				cur.Detached = true
			}
		case "bare":
			if cur != nil {
				cur.Bare = true
			}
		}
	}
	if len(entries) == 0 {
		return nil, fmt.Errorf("git worktree list returned no records in %s", dir)
	}
	return entries, nil
}

// MainCheckoutRoot returns the path of the main (first) worktree of the
// repository containing startDir. `git worktree list` always reports the
// main checkout first, so this works when rush itself runs inside a
// linked worktree too. A bare main repository is rejected: rush needs a
// checkout to host the worktrees directory.
func MainCheckoutRoot(ctx context.Context, startDir string) (string, error) {
	entries, err := ListGitWorktrees(ctx, startDir)
	if err != nil {
		return "", fmt.Errorf("not a git repository (git worktree list failed in %s): %w",
			startDir, err)
	}
	main := entries[0]
	if main.Bare {
		return "", fmt.Errorf("main repository at %s is bare; rush needs a non-bare checkout",
			main.Path)
	}
	return main.Path, nil
}

// ValidateWorktreeSlug rejects slugs that cannot name a directory under
// <main>/worktrees: empty values, anything outside the slug regex
// (uppercase, leading punctuation, separators, spaces), any value
// containing "..", and Windows reserved device names with or without an
// extension.
func ValidateWorktreeSlug(slug string) error {
	if slug == "" {
		return fmt.Errorf("worktree slug must not be empty")
	}
	if strings.Contains(slug, "..") {
		return fmt.Errorf("worktree slug %q must not contain %q", slug, "..")
	}
	if !worktreeSlugRE.MatchString(slug) {
		return fmt.Errorf("worktree slug %q must match %s (lowercase letters, "+
			"digits, dots, underscores, hyphens; no leading punctuation, "+
			"separators, spaces or uppercase)", slug, worktreeSlugRE.String())
	}
	base, _, _ := strings.Cut(slug, ".")
	if windowsReservedNames[strings.ToLower(base)] {
		return fmt.Errorf("worktree slug %q uses a Windows reserved device name",
			slug)
	}
	return nil
}

// sameWorktreePath compares two paths after cleaning, folding case only
// on Windows where the filesystem comparison is case-insensitive.
func sameWorktreePath(a, b string) bool {
	a = filepath.Clean(a)
	b = filepath.Clean(b)
	if isWindowsHost() {
		return strings.EqualFold(a, b)
	}
	return a == b
}

// worktreeTargetPath resolves <mainRoot>/worktrees/<slug> for a valid
// slug. The containment check with filepath.Rel is defense in depth: if
// the relative path escapes the worktrees directory the slug filter was
// somehow bypassed and the request is refused.
func worktreeTargetPath(mainRoot, slug string) (string, error) {
	if err := ValidateWorktreeSlug(slug); err != nil {
		return "", err
	}
	target := filepath.Join(mainRoot, WorktreeDirName, slug)
	rel, err := filepath.Rel(filepath.Join(mainRoot, WorktreeDirName), target)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("worktree target %q escapes %q",
			target, filepath.Join(mainRoot, WorktreeDirName))
	}
	return target, nil
}

// syncPlan is the resolved registered worktree to sync.
type syncPlan struct {
	Path   string
	Branch string // "" when detached.
}

// planSyncWorktree resolves the registered worktree to sync for a slug,
// guarding that the target really sits under <mainRoot>/worktrees.
func planSyncWorktree(entries []WorktreeEntry, mainRoot, slug string) (syncPlan, error) {
	target, err := worktreeTargetPath(mainRoot, slug)
	if err != nil {
		return syncPlan{}, err
	}
	for _, entry := range entries {
		if !sameWorktreePath(entry.Path, target) {
			continue
		}
		// Belt and braces over the slug check: the registered path must
		// also be contained in the worktrees directory.
		rel, relErr := filepath.Rel(filepath.Join(mainRoot, WorktreeDirName), entry.Path)
		if relErr != nil || rel == ".." ||
			strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return syncPlan{}, fmt.Errorf(
				"registered worktree %q escapes %q",
				entry.Path, filepath.Join(mainRoot, WorktreeDirName))
		}
		branch := entry.Branch
		if entry.Detached {
			branch = ""
		}
		return syncPlan{Path: entry.Path, Branch: branch}, nil
	}
	return syncPlan{}, fmt.Errorf("%s is not a rush-managed worktree under %s",
		slug, filepath.Join(mainRoot, WorktreeDirName))
}

// syncWorktreeIsDirty reports whether `git status --porcelain` in wtPath
// prints anything.
func syncWorktreeIsDirty(ctx context.Context, wtPath string) (bool, error) {
	out, err := GitIn(ctx, wtPath, "status", "--porcelain")
	if err != nil {
		return false, err
	}
	return out != "", nil
}

// mergeInProgress reports whether a merge is in progress in wtPath, by
// running `git rev-parse --verify --quiet MERGE_HEAD`. Exit 0 means a
// merge is in progress, exit 1 means none, and anything else (including
// a command that could not start) is an error.
func mergeInProgress(ctx context.Context, wtPath string) (bool, error) {
	out, err := gitCombined(ctx, wtPath, "rev-parse", "--verify", "--quiet", "MERGE_HEAD")
	if err == nil {
		return true, nil
	}
	if code, ok := gitExitCode(err); ok {
		if code == 1 {
			return false, nil
		}
		_ = out
		return false, fmt.Errorf("merge-in-progress probe exited %d in %s: %w",
			code, wtPath, err)
	}
	return false, fmt.Errorf("merge-in-progress probe could not start in %s: %w",
		wtPath, err)
}

// isAncestor reports whether commit a is an ancestor of commit b in dir,
// via `git merge-base --is-ancestor`. Exit 0 means yes, exit 1 means no,
// and anything else is an error.
func isAncestor(ctx context.Context, dir, a, b string) (bool, error) {
	if _, err := GitIn(ctx, dir, "merge-base", "--is-ancestor", a, b); err != nil {
		if code, ok := gitExitCode(err); ok && code == 1 {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// readStage reads the blob content of path at the given merge index
// stage (2 = ours, 3 = theirs) in dir. exists=false means the stage has
// no entry; an empty blob is exists=true with empty data.
func readStage(ctx context.Context, dir, path string, stage int) (data []byte, exists bool) {
	data, err := gitInBytes(ctx, dir, "cat-file", "-p",
		fmt.Sprintf(":%d:%s", stage, path))
	if err != nil {
		return nil, false
	}
	return data, true
}

// liveSessionInfo identifies a live session holding a lock for the
// worktree, which store holds that lock, and the exact command an
// operator must run to stop it.
type liveSessionInfo struct {
	SessionID string
	// Store identifies which store holds the lock (shared main,
	// isolated, or legacy local). Shared main and legacy local use
	// the same bare kill command, so this field is the only way to
	// distinguish them.
	Store string
	// KillCommand is the full `rush sessions kill` command line. It
	// carries `--data-dir` only for the worktree's isolated store; the
	// shared main and legacy local stores need no --data-dir.
	KillCommand string
}

// quoteDataPath renders dataDir for pasting into a shell: paths
// containing a space are double-quoted unless they already contain a
// double quote, a dollar sign, or a backtick (no escaping is invented
// for such unsafe paths — they are left plain). Space-free paths keep
// the unquoted form.
func quoteDataPath(dataDir string) string {
	if !strings.Contains(dataDir, " ") {
		return dataDir
	}
	if strings.ContainsAny(dataDir, "`$\"") {
		return dataDir
	}
	return "\"" + dataDir + "\""
}

// syncLiveSession reports info on a session whose OS-level lock is held
// right now for this worktree: the slug-named session in the MAIN
// checkout's shared data directory (<mainRoot>/.rush — a run inside the
// worktree resolves its data directory there), that slug's isolated
// store (<mainRoot>/.rush/agent-dbs/<slug>/.rush when it exists), plus
// EVERY session lock in the worktree's own local <wt>/.rush/locks when
// that legacy-local store exists. Probing is a real OS lock attempt
// (TryAcquireSessionLock): busy means live (the session id is returned);
// a successful acquisition is released immediately (not live); any other
// error is propagated so callers fail closed. Probing never creates
// directories or lock files: each store is probed only when its locks
// directory already exists.
func syncLiveSession(ctx context.Context, wtPath, mainRoot string) (liveSessionInfo, error) {
	_ = ctx // Probing uses no git; ctx is kept for signature symmetry.

	// The default naming of `rush run --worktree <slug>` is a session
	// named after the slug, in the MAIN checkout's shared data dir.
	probeID := filepath.Base(filepath.Clean(wtPath))
	mainData := filepath.Join(mainRoot, ".rush")
	mainHasLocks, err := locksDirExists(mainData)
	if err != nil {
		return liveSessionInfo{}, err
	}
	if mainHasLocks {
		lock, err := sessionlock.TryAcquireSessionLock(mainData, probeID)
		if err != nil {
			var busy *sessionlock.SessionLockBusyError
			if !errors.As(err, &busy) {
				return liveSessionInfo{}, fmt.Errorf("could not probe session lock for %s: %w",
					probeID, err)
			}
			return liveSessionInfo{
				SessionID:   probeID,
				Store:       "shared-main",
				KillCommand: fmt.Sprintf("rush sessions kill %s", probeID),
			}, nil
		}
		if err := lock.Release(); err != nil {
			return liveSessionInfo{}, fmt.Errorf("could not release probe lock for %s: %w",
				probeID, err)
		}
	}

	// Isolated store (`--isolated-store` run): such a run's data dir
	// points at <mainRoot>/.rush/agent-dbs/<slug>/.rush, so its slug
	// lock lives there, not in the shared main store. Only probe when
	// the store already exists — never create one just to probe.
	isoData := filepath.Join(mainRoot, ".rush", "agent-dbs", probeID, ".rush")
	isoHasLocks, err := locksDirExists(isoData)
	if err != nil {
		return liveSessionInfo{}, err
	}
	if isoHasLocks {
		lock, err := sessionlock.TryAcquireSessionLock(isoData, probeID)
		if err != nil {
			var busy *sessionlock.SessionLockBusyError
			if !errors.As(err, &busy) {
				return liveSessionInfo{}, fmt.Errorf("could not probe isolated session "+
					"lock for %s: %w", probeID, err)
			}
			return liveSessionInfo{
				SessionID: probeID,
				Store:     "isolated",
				KillCommand: fmt.Sprintf("rush sessions kill %s --data-dir %s",
					probeID, quoteDataPath(isoData)),
			}, nil
		}
		if err := lock.Release(); err != nil {
			return liveSessionInfo{}, fmt.Errorf("could not release isolated probe lock "+
				"for %s: %w", probeID, err)
		}
	}

	// Legacy-local store: probe EVERY enumerated lock stem there.
	wtData := filepath.Join(wtPath, ".rush")
	stems, err := lockStems(wtData)
	if err != nil {
		return liveSessionInfo{}, err
	}
	for _, stem := range stems {
		lock, err := sessionlock.TryAcquireSessionLock(wtData, stem)
		if err != nil {
			var busy *sessionlock.SessionLockBusyError
			if !errors.As(err, &busy) {
				return liveSessionInfo{}, fmt.Errorf("could not probe session lock %s: %w",
					stem, err)
			}
			return liveSessionInfo{
				SessionID:   stem,
				Store:       "legacy-local",
				KillCommand: fmt.Sprintf("rush sessions kill %s", stem),
			}, nil
		}
		if err := lock.Release(); err != nil {
			return liveSessionInfo{}, fmt.Errorf("could not release probe lock %s: %w",
				stem, err)
		}
	}
	return liveSessionInfo{}, nil
}

// locksDirExists reports whether dataDir already has a locks directory.
// A missing data dir or locks dir is not an error — it just means the
// store was never created and holds no locks.
func locksDirExists(dataDir string) (bool, error) {
	_, err := os.Stat(filepath.Join(dataDir, "locks"))
	switch {
	case err == nil:
		return true, nil
	case os.IsNotExist(err):
		return false, nil
	default:
		return false, fmt.Errorf("could not inspect session locks in %s: %w",
			filepath.Join(dataDir, "locks"), err)
	}
}

// lockStems lists every lock-file stem in dataDir's locks directory. A
// missing data dir or locks dir simply means "no locks"; a data dir copy
// that exists but has no locks is fine too.
func lockStems(dataDir string) ([]string, error) {
	hasLocks, err := locksDirExists(dataDir)
	if err != nil {
		return nil, err
	}
	if !hasLocks {
		return nil, nil
	}
	locksDir := filepath.Join(dataDir, "locks")
	matches, err := filepath.Glob(filepath.Join(locksDir, "session-*.lock"))
	if err != nil {
		return nil, fmt.Errorf("could not glob session locks in %s: %w",
			locksDir, err)
	}
	stems := make([]string, 0, len(matches))
	for _, path := range matches {
		base := filepath.Base(path)
		stem := strings.TrimSuffix(strings.TrimPrefix(base, "session-"), ".lock")
		stems = append(stems, stem)
	}
	return stems, nil
}

// syncNameStatus runs `git diff --name-status <from> <to>` in dir and
// parses each record into a SyncFile. Rename/copy records keep both
// paths as "old -> new". The result is never nil.
func syncNameStatus(ctx context.Context, dir, from, to string) []SyncFile {
	out, err := GitIn(ctx, dir, "diff", "--name-status", from, to)
	if err != nil {
		return []SyncFile{}
	}
	files := make([]SyncFile, 0, 8)
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		fields := strings.Split(line, "\t")
		status := fields[0]
		path := ""
		if len(fields) >= 3 && (strings.HasPrefix(status, "R") || strings.HasPrefix(status, "C")) {
			path = fields[1] + " -> " + fields[2]
		} else if len(fields) >= 2 {
			path = fields[1]
		}
		files = append(files, SyncFile{Path: path, Status: status})
	}
	return files
}

// hasStagedChanges reports whether `git diff --cached --quiet` finds
// staged differences in dir: exit 0 means nothing staged, exit 1 means
// something is staged, and anything else is an error.
func hasStagedChanges(ctx context.Context, dir string) (bool, error) {
	cmd := platform.Command(ctx, "git", "diff", "--cached", "--quiet")
	cmd.Dir = dir
	stripHookGitEnv(cmd)
	_, err := cmd.Output()
	if err == nil {
		return false, nil
	}
	if code, ok := gitExitCode(err); ok {
		if code == 1 {
			return true, nil
		}
		return false, fmt.Errorf("git diff --cached --quiet exited %d in %s", code, dir)
	}
	return false, fmt.Errorf("git diff --cached --quiet could not start in %s: %w", dir, err)
}

// stageGitPaths stages each path in dir with `git add -A -- <path>`.
func stageGitPaths(ctx context.Context, dir string, paths []string) error {
	for _, path := range paths {
		if _, err := GitIn(ctx, dir, "add", "-A", "--", path); err != nil {
			return fmt.Errorf("failed to stage %s in %s: %w", path, dir, err)
		}
	}
	return nil
}

// splitRemoteRef reports whether base is a remote-tracking ref that a
// sync may fetch: it must either start with an explicit
// refs/remotes/<remote>/ prefix (both parts non-empty) or be
// <remote>/<rest> with rest non-empty, and in both cases <remote> must
// name a CONFIGURED remote (git remote in dir). Anything else (a local
// branch with a slash, a tag, refs/heads/..., HEAD, a bare remote name)
// is not a remote ref and ok=false — there is nothing to fetch.
func splitRemoteRef(ctx context.Context, dir, base string) (remote, ref string, ok bool) {
	if rest, hasPrefix := strings.CutPrefix(base, "refs/remotes/"); hasPrefix {
		remote, ref, found := strings.Cut(rest, "/")
		if !found || remote == "" || ref == "" {
			return "", "", false
		}
		if !remoteConfigured(ctx, dir, remote) {
			return "", "", false
		}
		return remote, ref, true
	}
	head, rest, found := strings.Cut(base, "/")
	if !found || head == "" || rest == "" {
		return "", "", false
	}
	if !remoteConfigured(ctx, dir, head) {
		return "", "", false
	}
	return head, rest, true
}

// remoteConfigured reports whether name appears in `git remote` output
// for the repository at dir. On any git failure the remote is reported
// unconfigured so no fetch is attempted.
func remoteConfigured(ctx context.Context, dir, name string) bool {
	out, err := GitIn(ctx, dir, "remote")
	if err != nil {
		return false
	}
	for _, remote := range strings.Split(out, "\n") {
		if remote == name {
			return true
		}
	}
	return false
}

// syncFetchTimeout bounds the `git fetch <remote> <ref>` performed
// before a worktree is synced.
const syncFetchTimeout = 30 * time.Second

// fetchRemoteRef runs exactly `git fetch --no-tags <remote> <ref>` in
// dir (never --all, no --prune, never tags, no bare `git fetch`),
// bounded by syncFetchTimeout. The error names the remote and the ref so
// a failure can never be mistaken for a stale local ref success.
func fetchRemoteRef(ctx context.Context, dir, remote, ref string) error {
	fetchCtx, cancel := context.WithTimeout(ctx, syncFetchTimeout)
	defer cancel()
	if _, err := GitIn(fetchCtx, dir, "fetch", "--no-tags", remote, ref); err != nil {
		return fmt.Errorf("could not fetch ref %s from remote %s before syncing the worktree: %w",
			ref, remote, err)
	}
	return nil
}

// verifyRef checks that ref resolves to a commit in the repository at
// dir; the GitIn error is returned when it does not.
func verifyRef(ctx context.Context, dir, ref string) error {
	_, err := GitIn(ctx, dir, "rev-parse", "--verify", "--quiet", ref+"^{commit}")
	return err
}
