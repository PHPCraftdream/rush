// `rush worktree diff <slug> [--stat] [--name-only] [--base <ref>]`:
// a strictly read-only diff of a lane. It runs git with optional locks
// disabled, so it never writes the index, never pages, and is bounded by
// a timeout.
package wtree

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/spf13/cobra"
)

var worktreeDiffCmd = &cobra.Command{
	Use:   "diff <slug> [--stat] [--name-only] [--base <ref>] [-- <paths>...]",
	Short: "Show a lane's read-only git diff",
	Args:  cobra.ArbitraryArgs,
	RunE:  runWorktreeDiff,
	Long: "Show the diff of a rush-managed worktree. The command is " +
		"STRICTLY READ-ONLY: every git invocation runs with optional locks " +
		"disabled (--no-optional-locks, GIT_OPTIONAL_LOCKS=0), so it NEVER " +
		"writes or refreshes the worktree's index, never runs a pager, and " +
		"each git call is bounded by a timeout.\n\n" +

		"Without --base the diff is the working tree against HEAD, " +
		"including staged changes. With --base the diff is the lane " +
		"against the MERGE BASE with that ref (commits made on both sides " +
		"since the fork are not double-counted) PLUS the uncommitted " +
		"changes. Untracked files are listed name-only in --stat and " +
		"--name-only mode; a plain diff shows only the tracked patch. " +
		"Path filters follow the `--` separator and are passed to git " +
		"verbatim.\n\n" +

		"An unknown slug refuses exactly like `rush worktree exec` and " +
		"`rush worktree merge` do (same message, default exit code 1).",
	Example: `  rush worktree diff task-a
  rush worktree diff task-a --stat
  rush worktree diff task-a --name-only --base origin/main
  rush worktree diff task-a --base origin/main -- pkg/a.go`,
}

// runWorktreeDiff implements `rush worktree diff`.
func runWorktreeDiff(cmd *cobra.Command, args []string) error {
	stat, _ := cmd.Flags().GetBool("stat")
	nameOnly, _ := cmd.Flags().GetBool("name-only")
	baseFlag, _ := cmd.Flags().GetString("base")
	if len(args) == 0 {
		return fmt.Errorf("usage: rush worktree diff <slug> [--stat] " +
			"[--name-only] [--base <ref>] [-- <paths>...]")
	}
	slug := args[0]
	paths := args[1:]
	if err := ValidateWorktreeSlug(slug); err != nil {
		return err
	}
	ctx, _, mainRoot, cleanup, err := worktreeReadEnv(cmd)
	if err != nil {
		return err
	}
	defer cleanup()
	wtPath, err := worktreeExecResolveSlug(ctx, mainRoot, slug)
	if err != nil {
		return err
	}

	// REVERT-CHECK: using the base ref itself as the diff target instead
	// of the merge-base sha makes the lane diff against the tip of base,
	// so commits made on base after the fork (e.g. main-only.txt) leak
	// into the lane diff (TestWorktreeDiffWithBaseComparesMergeBasePlusUncommitted
	// fails on the NotContains assertion).
	target := "HEAD"
	if baseFlag != "" {
		if err := verifyReadCommit(ctx, wtPath, baseFlag); err != nil {
			return fmt.Errorf("base ref %q does not resolve to a commit in this repository", baseFlag)
		}
		mb, err := gitReadOnly(ctx, wtPath, "merge-base", baseFlag, "HEAD")
		if err != nil {
			return fmt.Errorf("no merge base between %s and HEAD: %w", baseFlag, err)
		}
		target = strings.TrimSpace(mb)
	}

	diffArgs := []string{
		"-c", "core.quotepath=false", "diff",
		"--no-ext-diff", "--no-textconv", "--no-color",
	}
	if stat {
		diffArgs = append(diffArgs, "--stat")
	}
	if nameOnly {
		diffArgs = append(diffArgs, "--name-only")
	}
	diffArgs = append(diffArgs, target)
	if len(paths) > 0 {
		diffArgs = append(diffArgs, "--")
		diffArgs = append(diffArgs, paths...)
	}
	outText, err := gitReadOnly(ctx, wtPath, diffArgs...)
	if err != nil {
		return err
	}
	out := cmd.OutOrStdout()
	fmt.Fprint(out, outText)

	if stat || nameOnly {
		for _, untracked := range untrackedPaths(ctx, wtPath, paths) {
			fmt.Fprintln(out, untracked)
		}
	}
	return nil
}

// untrackedPaths lists the untracked paths of the worktree (optionally
// restricted to paths), sorted, via a read-only porcelain status. The
// rename/copy second-record skip follows the porcelain -z record shape.
func untrackedPaths(ctx context.Context, wtPath string, paths []string) []string {
	statusArgs := []string{
		"-c", "core.quotepath=false", "status",
		"--porcelain=v1", "-z", "--untracked-files=all",
	}
	if len(paths) > 0 {
		statusArgs = append(statusArgs, "--")
		statusArgs = append(statusArgs, paths...)
	}
	out, err := gitReadOnly(ctx, wtPath, statusArgs...)
	if err != nil {
		return nil
	}
	var untracked []string
	skipNext := false
	for _, rec := range strings.Split(out, "\x00") {
		if skipNext {
			skipNext = false
			continue
		}
		if len(rec) < 3 {
			continue
		}
		xy := rec[:2]
		if xy[0] == 'R' || xy[0] == 'C' || xy[1] == 'R' || xy[1] == 'C' {
			skipNext = true
		}
		if xy == "??" {
			untracked = append(untracked, rec[3:])
		}
	}
	sort.Strings(untracked)
	return untracked
}
