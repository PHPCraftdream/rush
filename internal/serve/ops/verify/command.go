package verify

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"

	"github.com/spf13/cobra"
)

type ExitError struct {
	Code    int
	Message string
}

func (e *ExitError) Error() string { return e.Message }
func (e *ExitError) ExitCode() int { return e.Code }

func recorded(value *int) string {
	if value == nil {
		return "none"
	}
	return fmt.Sprint(*value)
}

func NewCommand() *cobra.Command {
	root := &cobra.Command{
		Use: "verify", Short: "Verify a worktree", SilenceErrors: true, SilenceUsage: true,
		Long: `Group for worktree verification commands.

Subcommands: guards [path] — runs the repository's guard checks against a
directory and prints the guard envelope (see "rush verify guards --help");
tree <directory> — reports tracked directory capacity, ratchet state and
file allowances (see "rush verify tree --help").`,
	}
	guards := &cobra.Command{
		Use: "guards [path]", Short: "Check repository guard rules", Args: cobra.MaximumNArgs(1),
		Long: `Run the repository's guard rules against the target directory (default:
the current directory) and print the guard envelope; --json emits it as
machine-readable JSON. Exit codes: 0 pass, 2 bad target, 3 guard input
error, and a nonzero guard-code exit when guards report violations.`,
	}
	jsonOutput := false
	guards.Flags().BoolVar(&jsonOutput, "json", false, "Emit machine-readable JSON")
	guards.RunE = func(cmd *cobra.Command, args []string) error {
		target := "."
		if len(args) > 0 {
			target = args[0]
		}
		countTests := os.Getenv("DIR_ENTRIES_COUNT_TESTS") == "1"
		env, code, err := Run(cmd.Context(), target, countTests)
		if err != nil {
			exit := 3
			if errors.Is(err, errTarget) {
				exit = 2
			}
			if jsonOutput {
				failure := failureEnvelope(target, err, exit)
				b, _ := Encode(failure)
				_, _ = fmt.Fprintln(cmd.OutOrStdout(), string(b))
			}
			return &ExitError{Code: exit, Message: err.Error()}
		}
		if jsonOutput {
			b, e := Encode(env)
			if e != nil {
				return &ExitError{Code: 3, Message: e.Error()}
			}
			_, _ = fmt.Fprintln(cmd.OutOrStdout(), string(b))
		} else {
			for _, s := range env.Stages {
				_, _ = fmt.Fprintf(cmd.OutOrStdout(), "%s: %s (%s)\n", s.Name, s.Status, s.Summary)
				for _, g := range s.Guards {
					_, _ = fmt.Fprintf(cmd.OutOrStdout(), "  %s: %s (%s)\n", g.Name, g.Status, g.Summary)
					if g.Excerpt != "" {
						_, _ = fmt.Fprintln(cmd.OutOrStdout(), "  "+g.Excerpt)
					}
				}
			}
		}
		if code != 0 {
			return &ExitError{Code: code, Message: "verify guards failed"}
		}
		return nil
	}
	root.AddCommand(guards)
	tree := &cobra.Command{
		Use: "tree <directory>", Short: "Report tracked directory capacity",
		Args: cobra.ExactArgs(1),
		Long: `Report tracked direct sources, files, child code directories, ratchet capacity and line counts. Inventory comes from git ls-files; working-tree bytes are read for those paths only. Untracked files are excluded and need headroom if later tracked.`,
	}
	treeJSON := false
	tree.Flags().BoolVar(&treeJSON, "json", false, "Emit machine-readable JSON")
	tree.RunE = func(cmd *cobra.Command, args []string) error {
		result, err := RunTree(cmd.Context(), args[0])
		if err != nil {
			return &ExitError{Code: 2, Message: err.Error()}
		}
		if treeJSON {
			b, e := json.MarshalIndent(result, "", "  ")
			if e != nil {
				return &ExitError{Code: 3, Message: e.Error()}
			}
			_, _ = fmt.Fprintln(cmd.OutOrStdout(), string(b))
			return nil
		}
		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "%s (index membership; working-tree contents)\nSources %d/%d (%s; %d slots); files incl. tests %d/%d (%s; %d slots); child code dirs %d/%d (%s; %d slots)\nEntry allowance: %s (current excess %d; recorded %s); file allowance: %s (current debt %d; recorded %s)\nUntracked files excluded; require headroom if later tracked. Planning margin: %d lines.\n", result.Directory, result.Sources.Current, result.Sources.Limit, result.Sources.State, result.Sources.Remaining, result.Files.Current, result.Files.Limit, result.Files.State, result.Files.Remaining, result.ChildCodeDirectories.Current, result.ChildCodeDirectories.Limit, result.ChildCodeDirectories.State, result.ChildCodeDirectories.Remaining, result.EntryState, result.EntryDebt, recorded(result.EntryRecorded), result.FileState, result.FileDebt, recorded(result.Files.Recorded), result.PlanningLineLimit)
		for _, f := range result.FilesByLineCount {
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "%d lines (880 margin %d): %s generated=%t\n", f.Lines, f.Margin, f.Path, f.Generated)
		}
		return nil
	}
	root.AddCommand(tree)
	return root
}
