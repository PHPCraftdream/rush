// Self-contained git, worktree and live-session helpers for the
// worktree publish commands (push, pr, land). This package must not
// import wtree: wtree imports wtland for command registration, so the
// needed helpers are duplicated here by design.
package wtland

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

// wtRemoveAttempts is how many times removeGitWorktree retries a
// removal that git refuses (Windows keeps directories locked by
// antivirus scanners and search indexers for a short while).
const wtRemoveAttempts = 5

// wtRemoveRetryDelay spaces out the removal retries.
const wtRemoveRetryDelay = 300 * time.Millisecond

// wtSlugRE restricts slugs to single path segments safe on every
// platform: lowercase letters, digits, dots, underscores and hyphens,
// none of them leading.
var wtSlugRE = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*$`)

// wtWindowsReservedNames are device names Windows reserves
// case-insensitively, with or without an extension.
var wtWindowsReservedNames = map[string]bool{
	"con": true, "prn": true, "aux": true, "nul": true,
	"com1": true, "com2": true, "com3": true, "com4": true, "com5": true,
	"com6": true, "com7": true, "com8": true, "com9": true,
	"lpt1": true, "lpt2": true, "lpt3": true, "lpt4": true, "lpt5": true,
	"lpt6": true, "lpt7": true, "lpt8": true, "lpt9": true,
}

// stripHookGitEnv removes the hook-exported git environment variables
// (GIT_DIR, GIT_WORK_TREE, GIT_COMMON_DIR, GIT_INDEX_FILE) from the
// child command's environment: a stale GIT_DIR from a git hook would
// redirect every git invocation to the wrong repository.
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

// gitIn runs one git command in dir, strips the hook-exported git
// variables from its environment, and returns the trimmed stdout. On
// failure the error names the git arguments and includes stderr.
func gitIn(ctx context.Context, dir string, args ...string) (string, error) {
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

// gitExitCode extracts the exit code of a finished git command. It
// returns ok=false when the process could not be started or the error
// is not an exit-status error.
func gitExitCode(err error) (int, bool) {
	var exitErr *exec.ExitError
	if ok := errors.As(err, &exitErr); !ok {
		return 0, false
	}
	return exitErr.ExitCode(), true
}

// worktreeEntry is one record of `git worktree list --porcelain`.
type worktreeEntry struct {
	Path     string
	Head     string
	Branch   string
	Bare     bool
	Detached bool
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

// listGitWorktrees parses `git worktree list --porcelain` output.
// Records are separated by blank lines; git prints forward slashes on
// Windows, so each path is converted with filepath.FromSlash, made
// absolute relative to dir, and cleaned.
func listGitWorktrees(ctx context.Context, dir string) ([]worktreeEntry, error) {
	out, err := gitIn(ctx, dir, "worktree", "list", "--porcelain")
	if err != nil {
		return nil, err
	}
	var entries []worktreeEntry
	var cur *worktreeEntry
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimRight(line, "\r")
		if line == "" {
			cur = nil
			continue
		}
		attr, value, _ := strings.Cut(line, " ")
		switch attr {
		case "worktree":
			entries = append(entries, worktreeEntry{})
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

// mainCheckoutRoot returns the path of the main (first) worktree of
// the repository containing startDir; a bare main repository is
// rejected because rush needs a checkout to host the worktrees
// directory.
func mainCheckoutRoot(ctx context.Context, startDir string) (string, error) {
	entries, err := listGitWorktrees(ctx, startDir)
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

// validateSlug rejects slugs that cannot name a directory under
// <main>/worktrees: empty values, anything outside the slug regex,
// any value containing "..", and Windows reserved device names.
func validateSlug(slug string) error {
	if slug == "" {
		return fmt.Errorf("worktree slug must not be empty")
	}
	if strings.Contains(slug, "..") {
		return fmt.Errorf("worktree slug %q must not contain %q", slug, "..")
	}
	if !wtSlugRE.MatchString(slug) {
		return fmt.Errorf("worktree slug %q must match %s (lowercase letters, "+
			"digits, dots, underscores, hyphens; no leading punctuation, "+
			"separators, spaces or uppercase)", slug, wtSlugRE.String())
	}
	base, _, _ := strings.Cut(slug, ".")
	if wtWindowsReservedNames[strings.ToLower(base)] {
		return fmt.Errorf("worktree slug %q uses a Windows reserved device name",
			slug)
	}
	return nil
}

// sameWorktreePath compares two paths after cleaning, folding case
// only on Windows where the filesystem comparison is case-insensitive.
func sameWorktreePath(a, b string) bool {
	a = filepath.Clean(a)
	b = filepath.Clean(b)
	if runtime.GOOS == "windows" {
		return strings.EqualFold(a, b)
	}
	return a == b
}

// laneWorktree resolves the registered worktree for a slug at
// <mainRoot>/worktrees/<slug>, refusing slugs that are not
// rush-managed worktrees.
func laneWorktree(
	entries []worktreeEntry, mainRoot, slug string,
) (worktreeEntry, error) {
	if err := validateSlug(slug); err != nil {
		return worktreeEntry{}, err
	}
	target := filepath.Join(mainRoot, "worktrees", slug)
	for _, entry := range entries {
		if sameWorktreePath(entry.Path, target) {
			return entry, nil
		}
	}
	return worktreeEntry{}, fmt.Errorf("%s is not a rush-managed worktree under %s",
		slug, filepath.Join(mainRoot, "worktrees"))
}

// worktreeIsDirty reports whether `git status --porcelain` in wtPath
// prints anything.
func worktreeIsDirty(ctx context.Context, wtPath string) (bool, error) {
	out, err := gitIn(ctx, wtPath, "status", "--porcelain")
	if err != nil {
		return false, err
	}
	return out != "", nil
}

// liveSession identifies a live session holding a lock for the
// worktree and the exact command an operator must run to stop it.
type liveSession struct {
	SessionID   string
	KillCommand string
}

// wtQuoteDataPath renders dataDir for pasting into a shell: paths
// containing a space are double-quoted unless they already contain a
// double quote, a dollar sign, or a backtick (unsafe paths are left
// plain); space-free paths keep the unquoted form.
func wtQuoteDataPath(dataDir string) string {
	if !strings.Contains(dataDir, " ") {
		return dataDir
	}
	if strings.ContainsAny(dataDir, "`$\"") {
		return dataDir
	}
	return "\"" + dataDir + "\""
}

// wtSessionKillCommand builds the operator-facing stop command for a
// session locked in dataDir. Only isolated stores (isolated=true)
// make the kill command name their data dir explicitly.
func wtSessionKillCommand(sessionID, dataDir string, isolated bool) string {
	if isolated {
		return fmt.Sprintf("rush sessions kill %s --data-dir %s",
			sessionID, wtQuoteDataPath(dataDir))
	}
	return fmt.Sprintf("rush sessions kill %s", sessionID)
}

// wtLocksDirExists reports whether dataDir already has a locks
// directory; a missing store simply means "no locks" and is not an
// error.
func wtLocksDirExists(dataDir string) (bool, error) {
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

// wtLockStems lists every lock-file stem in dataDir's locks directory.
// A missing data dir or locks dir simply means "no locks".
func wtLockStems(dataDir string) ([]string, error) {
	locksDir := filepath.Join(dataDir, "locks")
	if _, err := os.Stat(locksDir); err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("could not inspect session locks in %s: %w",
			locksDir, err)
	}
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

// wtProbeLock verifies the locks directory of dataDir is listable
// without creating anything.
func wtProbeLock(dataDir, sessionID string) error {
	locksDir := filepath.Join(dataDir, "locks")
	if _, err := os.Stat(locksDir); err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("could not inspect session locks in %s: %w",
			locksDir, err)
	}
	_ = sessionID
	return nil
}

// wtTryLock attempts one real OS lock probe: busy means live (the
// session id and kill command are returned); a successful acquisition
// is released immediately (not live); any other error is propagated.
func wtTryLock(dataDir, sessionID string, isolated bool) (liveSession, error) {
	if err := wtProbeLock(dataDir, sessionID); err != nil {
		return liveSession{}, err
	}
	lock, err := sessionlock.TryAcquireSessionLock(dataDir, sessionID)
	if err != nil {
		var busy *sessionlock.SessionLockBusyError
		if !errors.As(err, &busy) {
			return liveSession{}, fmt.Errorf("could not probe session lock for %s in %s: %w",
				sessionID, dataDir, err)
		}
		return liveSession{
			SessionID:   sessionID,
			KillCommand: wtSessionKillCommand(sessionID, dataDir, isolated),
		}, nil
	}
	if err := lock.Release(); err != nil {
		return liveSession{}, fmt.Errorf("could not release probe lock for %s in %s: %w",
			sessionID, dataDir, err)
	}
	return liveSession{}, nil
}

// worktreeLiveSession reports a session whose OS-level lock is held
// right now for this worktree: the slug-named session in the main
// checkout's shared data directory, the slug's isolated store when it
// exists, and every lock stem in the worktree's legacy local store.
func worktreeLiveSession(
	ctx context.Context, wtPath, mainRoot string,
) (liveSession, error) {
	_ = ctx
	probeID := filepath.Base(filepath.Clean(wtPath))

	mainData := filepath.Join(mainRoot, ".rush")
	found, err := wtTryLock(mainData, probeID, false)
	if err != nil || found.SessionID != "" {
		return found, err
	}

	isoData := filepath.Join(mainRoot, ".rush", "agent-dbs", probeID, ".rush")
	exists, err := wtLocksDirExists(isoData)
	if err != nil {
		return liveSession{}, err
	}
	if exists {
		found, err := wtTryLock(isoData, probeID, true)
		if err != nil || found.SessionID != "" {
			return found, err
		}
	}

	wtData := filepath.Join(wtPath, ".rush")
	stems, err := wtLockStems(wtData)
	if err != nil {
		return liveSession{}, err
	}
	for _, stem := range stems {
		found, err := wtTryLock(wtData, stem, false)
		if err != nil || found.SessionID != "" {
			return found, err
		}
	}
	return liveSession{}, nil
}

// removeGitWorktree removes a linked worktree at path with
// `git worktree remove` (never --force, never os.RemoveAll), retrying
// up to wtRemoveAttempts times. After a successful removal the
// registration is pruned and the function refuses to claim success if
// the directory is still on disk.
func removeGitWorktree(ctx context.Context, mainRoot, path string) error {
	removeArgs := []string{"worktree", "remove", path}

	var gitErr error
	for attempt := 1; attempt <= wtRemoveAttempts; attempt++ {
		_, err := gitIn(ctx, mainRoot, removeArgs...)
		if err == nil {
			gitErr = nil
			break
		}
		gitErr = err
		if attempt < wtRemoveAttempts {
			time.Sleep(wtRemoveRetryDelay)
		}
	}
	if gitErr != nil {
		// No prune and no filesystem touch: the registration is still
		// valid and the caller must see git's own refusal.
		return gitErr
	}

	if _, err := gitIn(ctx, mainRoot, "worktree", "prune"); err != nil {
		return fmt.Errorf("worktree removed but git worktree prune failed: %w", err)
	}
	if _, err := os.Stat(path); err == nil {
		return fmt.Errorf(
			"worktree directory %s still exists after removal; "+
				"a process is holding it open — close the locking process "+
				"and delete it manually",
			path)
	}
	return nil
}

// localBranchExists reports whether refs/heads/<branch> resolves in
// dir; exit 1 from git means the branch does not exist.
func localBranchExists(ctx context.Context, dir, branch string) (bool, error) {
	cmd := platform.Command(ctx, "git", "show-ref", "--verify", "--quiet",
		"refs/heads/"+branch)
	cmd.Dir = dir
	stripHookGitEnv(cmd)
	_, err := cmd.Output()
	if err == nil {
		return true, nil
	}
	if code, ok := gitExitCode(err); ok {
		if code == 1 {
			return false, nil
		}
		return false, fmt.Errorf("git show-ref exited %d for refs/heads/%s",
			code, branch)
	}
	return false, fmt.Errorf("git show-ref could not start: %w", err)
}

// revParseCommit resolves ref to a commit sha in dir. The `^{commit}`
// suffix is deliberately omitted: every ref the product resolves here
// (HEAD, refs/remotes/<remote>/<branch>) is a commit ref already, and
// the caret would be mangled by a batch wrapper on PATH (cmd.exe eats
// `^` as an escape), turning the suffix into a broken revision.
func revParseCommit(ctx context.Context, dir, ref string) (string, error) {
	return gitIn(ctx, dir, "rev-parse", "--verify", ref)
}

// remoteBranchExists reports whether refs/heads/<branch> exists on
// remote, via `git ls-remote --heads`.
func remoteBranchExists(
	ctx context.Context, mainRoot, remote, branch string,
) (bool, error) {
	out, err := gitIn(ctx, mainRoot, "ls-remote", "--heads", remote,
		"refs/heads/"+branch)
	if err != nil {
		return false, err
	}
	return strings.TrimSpace(out) != "", nil
}

// deleteRemoteBranch deletes refs/heads/<branch> on remote with an
// argv-guarded `git push <remote> --delete refs/heads/<branch>`; it
// reports deleted=false when the branch is already absent.
func deleteRemoteBranch(
	ctx context.Context, mainRoot, remote, branch string,
) (bool, error) {
	exists, err := remoteBranchExists(ctx, mainRoot, remote, branch)
	if err != nil {
		return false, err
	}
	if !exists {
		return false, nil
	}
	argv := []string{remote, "--delete", "refs/heads/" + branch}
	if err := validateDeleteRemoteArgv(argv, remote, branch); err != nil {
		return false, err
	}
	if _, err := gitIn(ctx, mainRoot,
		append([]string{"push"}, argv...)...); err != nil {
		return false, err
	}
	return true, nil
}

// deleteLocalBranch deletes a local branch with an argv-guarded
// `git branch -D` in mainRoot.
func deleteLocalBranch(ctx context.Context, mainRoot, branch string) error {
	if err := validateBranchName(branch); err != nil {
		return err
	}
	argv := []string{"branch", "-D", branch}
	if err := validateDeleteLocalArgv(argv, branch); err != nil {
		return err
	}
	_, err := gitIn(ctx, mainRoot, argv...)
	return err
}
