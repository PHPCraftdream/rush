// `rush worktree log <slug> [-n N] [--range <a>..<b>] [--base <ref>]`:
// a strictly read-only commit log of a lane. It runs git with optional
// locks disabled, so it never writes the index, never pages, and is
// bounded by a timeout.
package wtree

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/spf13/cobra"
)

var worktreeLogCmd = &cobra.Command{
	Use:   "log <slug>",
	Short: "Show a lane's read-only commit log",
	Args:  cobra.ExactArgs(1),
	RunE:  runWorktreeLog,
	Long: "Show the commits of a rush-managed worktree. The command is " +
		"STRICTLY READ-ONLY: every git invocation runs with optional locks " +
		"disabled (--no-optional-locks, GIT_OPTIONAL_LOCKS=0), so it NEVER " +
		"writes or refreshes the worktree's index, never runs a pager, and " +
		"each git call is bounded by a timeout.\n\n" +

		"By default the commits of the lane branch that are not on the " +
		"base are shown, newest first, N default 20. The base follows the " +
		"same rule as `rush worktree status`: an explicit --base, else the " +
		"configured options.worktree.default_base, else origin/main when " +
		"it exists. With a resolvable base the log range is <base>..HEAD; " +
		"with no base it logs HEAD. `--range <a>..<b>` overrides the range " +
		"entirely. `--json` prints a JSON array (empty commits print []).\n\n" +

		"An unknown slug refuses exactly like `rush worktree exec` and " +
		"`rush worktree merge` do (same message, default exit code 1).",
	Example: `  rush worktree log task-a
  rush worktree log task-a -n 5
  rush worktree log task-a --base origin/main --json
  rush worktree log task-a --range abc123..HEAD`,
}

// worktreeLogCommit is one commit of the log as the command carries it.
type worktreeLogCommit struct {
	SHA        string `json:"sha"`
	ShortSHA   string `json:"short_sha"`
	Subject    string `json:"subject"`
	Author     string `json:"author"`
	AuthorDate string `json:"author_date"`
}

// runWorktreeLog implements `rush worktree log`.
func runWorktreeLog(cmd *cobra.Command, args []string) error {
	n, _ := cmd.Flags().GetInt("n")
	rangeFlag, _ := cmd.Flags().GetString("range")
	baseFlag, _ := cmd.Flags().GetString("base")
	jsonOut, _ := cmd.Flags().GetBool("json")
	if len(args) != 1 {
		return fmt.Errorf("usage: rush worktree log <slug> [-n N] " +
			"[--range <a>..<b>] [--base <ref>] [--json]")
	}
	if n <= 0 {
		return fmt.Errorf("-n must be a positive integer")
	}
	slug := args[0]
	if err := ValidateWorktreeSlug(slug); err != nil {
		return err
	}
	ctx, startDir, mainRoot, cleanup, err := worktreeReadEnv(cmd)
	if err != nil {
		return err
	}
	defer cleanup()
	dataDirFlag := worktreeReadDataDir(cmd)
	wtPath, err := worktreeExecResolveSlug(ctx, mainRoot, slug)
	if err != nil {
		return err
	}

	spec := rangeFlag
	if spec != "" {
		if strings.HasPrefix(spec, "-") {
			return fmt.Errorf("--range must not start with \"-\"")
		}
	} else {
		// REVERT-CHECK: ignoring the resolved base (always logging HEAD)
		// makes the default log show base-only commits too, so the
		// default-limit assertions below see commits that are not the
		// lane's work.
		base, err := resolveReadBase(ctx, startDir, dataDirFlag, wtPath, baseFlag)
		if err != nil {
			return err
		}
		if base != "" {
			if err := verifyReadCommit(ctx, wtPath, base); err != nil {
				return fmt.Errorf("base ref %q does not resolve to a commit in this repository", base)
			}
			spec = base + "..HEAD"
		} else {
			spec = "HEAD"
		}
	}

	out, err := gitReadOnly(ctx, wtPath, "-c", "core.quotepath=false",
		"log", "--no-color", "--format=%H%x00%h%x00%s%x00%an%x00%aI",
		"-n", strconv.Itoa(n), spec)
	if err != nil {
		return err
	}
	commits := parseWorktreeLog(out)

	outw := cmd.OutOrStdout()
	if jsonOut {
		data, err := json.Marshal(commits)
		if err != nil {
			return err
		}
		fmt.Fprintln(outw, string(data))
		return nil
	}
	for _, c := range commits {
		fmt.Fprintf(outw, "%s %s (%s, %s)\n", c.ShortSHA, c.Subject, c.Author, c.AuthorDate)
	}
	return nil
}

// parseWorktreeLog parses the NUL-separated format lines into commits;
// empty output yields an empty (non-nil for JSON) slice.
func parseWorktreeLog(out string) []worktreeLogCommit {
	commits := []worktreeLogCommit{}
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		fields := strings.Split(line, "\x00")
		if len(fields) < 5 {
			continue
		}
		commits = append(commits, worktreeLogCommit{
			SHA: fields[0], ShortSHA: fields[1], Subject: fields[2],
			Author: fields[3], AuthorDate: fields[4],
		})
	}
	return commits
}
