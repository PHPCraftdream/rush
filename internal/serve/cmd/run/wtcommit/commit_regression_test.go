package wtcommit

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// wtcCommittedPaths returns exact NUL-delimited paths in HEAD's commit.
func wtcCommittedPaths(t *testing.T, lane string) []string {
	t.Helper()
	out := wtcGitRaw(t, lane, "diff-tree", "--no-commit-id", "--name-only", "-r", "-z", "HEAD")
	trimmed := strings.Trim(out, "\x00")
	if trimmed == "" {
		return nil
	}
	return strings.Split(trimmed, "\x00")
}

// Breaking change: byte-wise glob iteration can stage Unicode-excluded paths.
func TestWorktreeCommitUnicodeExcludeCommittedPaths(t *testing.T) {
	t.Run("literal", func(t *testing.T) {
		main, lane := wtcFixture(t)
		wtcWrite(t, filepath.Join(lane, "черновик.txt"), "draft\n")
		wtcWrite(t, filepath.Join(lane, "черновик2.txt"), "keep\n")
		_, _, err := runCommit(t, main, "task-a", "--all", "--exclude", "черновик.txt", "-m", "literal exclude")
		require.NoError(t, err)
		require.Equal(t, []string{"черновик2.txt"}, wtcCommittedPaths(t, lane))
		status := wtcGitRaw(t, lane, "status", "--porcelain=v1", "-z", "--untracked-files=all")
		require.Contains(t, status, "черновик.txt")
	})
	t.Run("character-class-rune", func(t *testing.T) {
		main, lane := wtcFixture(t)
		wtcWrite(t, filepath.Join(lane, "ч.txt"), "excluded\n")
		wtcWrite(t, filepath.Join(lane, "я.txt"), "included\n")
		_, _, err := runCommit(t, main, "task-a", "--all", "--exclude", "[ч].txt", "-m", "class exclude")
		require.NoError(t, err)
		require.Equal(t, []string{"я.txt"}, wtcCommittedPaths(t, lane))
		status := wtcGitRaw(t, lane, "status", "--porcelain=v1", "-z", "--untracked-files=all")
		require.Contains(t, status, "ч.txt")
	})
}

// Breaking change: slug lookup must ignore a same-named cwd file and use the main-root envelope.
func TestWorktreeCommitFromLastRunUsesMainRootEnvelopeOnly(t *testing.T) {
	main, lane := wtcFixture(t)
	wtcWrite(t, filepath.Join(lane, "a.txt"), "a2\n")
	wtcWrite(t, filepath.Join(lane, "b.txt"), "b2\n")
	canonical := `{"session_id":"task-a","changed_files":[{"path":"a.txt","status":"modified"}]}`
	shadow := `{"session_id":"task-a","changed_files":[{"path":"b.txt","status":"modified"}]}`
	wtcWrite(t, filepath.Join(main, ".rush", "stdin", "task-a.out"), canonical)
	wtcWrite(t, filepath.Join(main, "task-a"), shadow)

	_, _, err := runCommit(t, main, "task-a", "--from-last-run", "-m", "canonical result")
	require.NoError(t, err)
	require.Equal(t, []string{"a.txt"}, wtcCommittedPaths(t, lane))
	require.Equal(t, "b2\n", wtcReadLaneFile(t, lane, "b.txt"))
}

// Breaking change: tag collision must not make branch output ambiguous.
func TestWorktreeCommitBranchReportWithTagCollision(t *testing.T) {
	main, lane := wtcFixture(t)
	wtcGit(t, main, "tag", "task-a", wtcGit(t, lane, "rev-parse", "HEAD"))
	wtcWrite(t, filepath.Join(lane, "a.txt"), "a2\n")
	stdout, _, err := runCommit(t, main, "task-a", "--all", "-m", "tag collision")
	require.NoError(t, err)
	require.Contains(t, strings.Join(strings.Fields(stdout), " "), "branch task-a")
	require.Equal(t, []string{"a.txt"}, wtcCommittedPaths(t, lane))
}
