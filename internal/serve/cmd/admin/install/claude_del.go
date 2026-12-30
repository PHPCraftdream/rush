package install

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/PHPCraftdream/rush/internal/kit/fs/fsext"
	"github.com/PHPCraftdream/rush/internal/serve/cmd/admin/install/targets"
	"github.com/PHPCraftdream/rush/internal/serve/cmd/cli/cmdkit"
	"github.com/spf13/cobra"
)

var claudeDelCmd = &cobra.Command{
	Use:   "claude-del",
	Args:  cobra.NoArgs,
	Short: "Remove the /rush, /rush-fallback, /wrush and /wcrush slash-commands and strip legacy CLAUDE.md block",
	Long: `Undo ` + "`rush claude-init`" + `: remove the /rush, /rush-fallback, /wrush and /wcrush
slash-commands and strip any crush-claude-init block from CLAUDE.md.

Only files that carry our sentinel are removed — foreign files with the
same name are left alone with a warning.

This also removes legacy crush.md and crush-fallback.md files from a
pre-rename install (if they contain the legacy sentinel). /wrush and
/wcrush have no pre-rename legacy name, since they did not exist before
the rename.

Default is --global (~/.claude/commands/). Use --local (or --cwd, which
implies it) to target the current project's .claude/commands/ instead.
--global and --local/--cwd are mutually exclusive.

Idempotent: running this twice is a no-op the second time.

For per-model commands, agents and skills, use ` + "`cah uninstall`" + ` from the
cc-arch-hands repo.`,
	Example: `
# Remove globally (from ~/.claude/commands/) — the default
rush claude-del

# Remove from the current project instead
rush claude-del --local

# Scope to another project (implies --local)
rush claude-del --cwd /path/to/project
`,
	RunE: func(cmd *cobra.Command, args []string) error {
		global, _ := cmd.Flags().GetBool("global")
		local, _ := cmd.Flags().GetBool("local")
		hasCwd := cmd.Flags().Changed("cwd")
		localMode := local || hasCwd

		if global && localMode {
			return fmt.Errorf("--global and --local/--cwd are mutually exclusive")
		}

		var cmdDir string
		if localMode {
			cwd, err := cmdkit.ResolveCwd(cmd)
			if err != nil {
				return err
			}
			// Strip CLAUDE.md blocks only in local mode.
			claudeMdPath := filepath.Join(cwd, claudeMdFile)
			if _, err := stripClaudeMdBlocks(claudeMdPath); err != nil {
				return err
			}
			cmdDir = filepath.Join(cwd, claudeCommandsDir)
		} else {
			// Default (no flags), or explicit --global: global mode.
			var err error
			cmdDir, err = resolveCommandsDir("", true)
			if err != nil {
				return err
			}
		}

		return removeSlashCommandFromDir(cmdDir)
	},
}

// runClaudeDel is kept for tests that call it directly (local mode only).
func runClaudeDel(cwd string) error {
	claudeMdPath := filepath.Join(cwd, claudeMdFile)
	if _, err := stripClaudeMdBlocks(claudeMdPath); err != nil {
		return err
	}
	cmdDir := filepath.Join(cwd, claudeCommandsDir)
	return removeSlashCommandFromDir(cmdDir)
}

const (
	legacyClaudeSlashCommandSentinel = "<!-- crush-slash-command:v1 -->"
)

// containsAnySentinel returns true if the data contains either the new
// rush-slash-command sentinel or the legacy crush-slash-command sentinel.
func containsAnySentinel(data string) bool {
	return targets.IsOwned(data, targets.ClaudeSlashCommandSentinel)
}

// removeSlashCommandFromDir removes all current Rush command files and the
// pre-rename rush/fallback files when their markers establish ownership.
func removeSlashCommandFromDir(dir string) error {
	var errs []error
	for _, name := range claudeCommandFiles {
		if err := removeFileIfOurs(dir, name); err != nil {
			errs = append(errs, err)
		}
	}
	if err := removeLegacyClaudeCommands(dir); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// removeLegacyClaudeCommands removes only pre-rename filenames after a
// successful refresh installation.
func removeLegacyClaudeCommands(dir string) error {
	var errs []error
	for _, name := range []string{"crush.md", "crush-fallback.md"} {
		if err := removeFileIfOurs(dir, name); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// removeFileIfOurs deletes dir/name only when its marker establishes ownership.
// Foreign files are left alone with a warning; missing files are a no-op.
func removeFileIfOurs(dir, name string) error {
	path := filepath.Join(dir, name)
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("read %s: %w", path, err)
	}
	if !containsAnySentinel(string(data)) {
		fmt.Fprintf(os.Stderr, "refusing to delete %s — does not look like ours (missing sentinel)\n", path)
		return nil
	}
	if err := os.Remove(path); err != nil {
		return fmt.Errorf("failed to remove %s: %w", path, err)
	}
	fmt.Fprintf(os.Stderr, "removed %s\n", path)
	return nil
}

func stripClaudeMdBlocks(path string) (int, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			fmt.Fprintf(os.Stderr, "no %s found — nothing to do\n", claudeMdFile)
			return 0, nil
		}
		return 0, fmt.Errorf("failed to read %s: %w", path, err)
	}

	body := string(data)
	matches := claudeInitBlockPattern.FindAllString(body, -1)
	if len(matches) == 0 {
		fmt.Fprintf(os.Stderr, "no crush-claude-init block found in %s\n", path)
		return 0, nil
	}

	cleaned := claudeInitBlockPattern.ReplaceAllString(body, "")
	cleaned = strings.TrimRight(cleaned, " \t\n")

	if cleaned == "" {
		if err := os.Remove(path); err != nil {
			return 0, fmt.Errorf("failed to remove %s: %w", path, err)
		}
		fmt.Fprintf(os.Stderr, "removed empty %s\n", claudeMdFile)
		return len(matches), nil
	}

	if err := fsext.AtomicRewriteFile(path, []byte(cleaned+"\n"), 0o644); err != nil {
		return 0, fmt.Errorf("failed to write %s: %w", path, err)
	}
	fmt.Fprintf(os.Stderr, "stripped %d crush-claude-init block(s) from %s\n", len(matches), claudeMdFile)
	return len(matches), nil
}

// NewClaudeDelCmd returns the rush claudeDelCmd command tree, registering its flags and children
// exactly once (former package init body; lane K2 of the sprint0 cmd split
// removed package init registration). The command object itself is a package
// var that only this constructor mutates.
var newClaudeDelCmdOnce sync.Once

func NewClaudeDelCmd() *cobra.Command {
	newClaudeDelCmdOnce.Do(func() {
		claudeDelCmd.Flags().Bool("global", false, "Remove from ~/.claude/commands/. Default when neither --global nor --local is given.")
		claudeDelCmd.Flags().Bool("local", false, "Remove from the current project's .claude/commands/ instead of ~/.claude/commands/.")
	})
	return cmdkit.DeepFreshCmd(claudeDelCmd)
}
