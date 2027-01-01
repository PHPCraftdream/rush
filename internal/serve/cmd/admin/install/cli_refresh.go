package install

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"github.com/PHPCraftdream/rush/internal/kit/fs/fsext"
	"github.com/PHPCraftdream/rush/internal/serve/cmd/admin/install/targets"
	"github.com/PHPCraftdream/rush/internal/serve/cmd/cli/cmdkit"
	"github.com/spf13/cobra"
)

type cliRefreshTool struct {
	name           string
	resolveDir     func(cwd string, global bool) (string, error)
	init           func(dir string) error
	cleanup        func(dir string) error
	migrationCheck func(dir string) error
	presenceDir    string
}

func cliRefreshTools() []cliRefreshTool {
	return []cliRefreshTool{
		{name: "claude", resolveDir: resolveCommandsDir, init: installClaudeCommands, cleanup: removeLegacyClaudeCommands, migrationCheck: checkClaudeMigration, presenceDir: claudeCommandsDir},
		{name: "codex", resolveDir: targets.ResolveCodexSkillsDir, init: targets.InstallCodexSkills, cleanup: targets.RemoveLegacyCodexSkills, presenceDir: targets.CodexSkillsDir},
		{name: "gemini", resolveDir: targets.ResolveGeminiCommandsDir, init: targets.InstallGeminiCommands, cleanup: targets.RemoveLegacyGeminiCommands, presenceDir: targets.GeminiCommandsDir},
		{name: "grok", resolveDir: targets.ResolveGrokSkillsDir, init: targets.InstallGrokSkills, cleanup: targets.RemoveLegacyGrokSkills, presenceDir: targets.GrokSkillsDir},
		{name: "qwen", resolveDir: targets.ResolveQwenCommandsDir, init: targets.InstallQwenCommands, cleanup: targets.RemoveLegacyQwenCommands, presenceDir: targets.QwenCommandsDir},
	}
}

var cliRefreshCmd = &cobra.Command{
	Use:   "cli-refresh [root]",
	Short: "Refresh all 5 tool integrations' rush slash-commands/Skills (claude/codex/gemini/grok/qwen)",
	Long: `Refresh the rush-branded slash-commands/Skills installed by claude-init,
codex-init, gemini-init, grok-init and qwen-init to the content of this version.
Each tool's init runs first; files of the old name (crush) are removed after it
succeeds. Files that rush did not write are left alone. A failure is reported
with its path, the other tools are still refreshed, and the exit code is 1.

Three mutually exclusive modes:

  1. Local (default, no flag): operate on the resolved cwd (--cwd, if set).
  2. --recursive/-r [root]: walk the directory tree from root (default: cwd).
     Only directories that already contain at least one tool-integration
     directory (.claude/commands, .agents/skills, .gemini/commands,
     .grok/skills, .qwen/commands) are refreshed.
  3. --global: operate on each tool's global scope (the same directories under
     the home directory).

--recursive and --global are mutually exclusive.
A --dry-run reports targeted directories without making changes.`,
	Example: `
# Refresh the local project's installed integrations
rush cli-refresh

# Refresh every project under a directory tree that already has at least
# one tool integration installed
rush cli-refresh --recursive /path/to/workspace

# Refresh all 5 tools' global scope
rush cli-refresh --global

# Preview a recursive refresh without changing anything
rush cli-refresh --recursive --dry-run /path/to/workspace
`,
	Args: cobra.MaximumNArgs(1),
	RunE: runCLIRefresh,
}

func runCLIRefresh(cmd *cobra.Command, args []string) error {
	recursive, _ := cmd.Flags().GetBool("recursive")
	global, _ := cmd.Flags().GetBool("global")
	dryRun, _ := cmd.Flags().GetBool("dry-run")
	if recursive && global {
		return fmt.Errorf("--recursive and --global are mutually exclusive")
	}

	tools := cliRefreshTools()
	var errs []error
	refresh := func(path, scope string, isGlobal bool) {
		for _, tool := range tools {
			dir, err := tool.resolveDir(path, isGlobal)
			if err != nil {
				errs = append(errs, fmt.Errorf("%s %s: %w", tool.name, path, err))
				continue
			}
			if err := refreshOneDir(cmd, tool, dir, scope, dryRun); err != nil {
				errs = append(errs, err)
			}
		}
	}
	if global {
		refresh("", "global", true)
		return errors.Join(errs...)
	}

	var root string
	var err error
	if len(args) != 0 {
		root = args[0]
		if !filepath.IsAbs(root) {
			cwd, err := os.Getwd()
			if err != nil {
				return fmt.Errorf("failed to get current working directory: %w", err)
			}
			root = filepath.Join(cwd, root)
		}
	} else {
		root, err = cmdkit.ResolveCwd(cmd)
		if err != nil {
			return fmt.Errorf("failed to resolve working directory: %w", err)
		}
	}
	root = filepath.Clean(root)
	if !recursive {
		refresh(root, "local", false)
		return errors.Join(errs...)
	}

	matched := 0
	err = filepath.WalkDir(root, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			errs = append(errs, fmt.Errorf("walk %s: %w", path, walkErr))
			return nil
		}
		if !entry.IsDir() {
			return nil
		}
		if path != root && fsext.ShouldExcludeFile(root, path) {
			return filepath.SkipDir
		}
		if !dirHasAnyToolIntegration(path, tools) {
			return nil
		}
		matched++
		refresh(path, "recursive:"+path, false)
		return nil
	})
	if err != nil {
		errs = append(errs, fmt.Errorf("walk %s: %w", root, err))
	}
	if matched == 0 {
		fmt.Fprintf(cmd.OutOrStdout(), "no directories with an existing tool-integration directory found under %s\n", root)
	}
	return errors.Join(errs...)
}

func dirHasAnyToolIntegration(dir string, tools []cliRefreshTool) bool {
	for _, tool := range tools {
		info, err := os.Stat(filepath.Join(dir, tool.presenceDir))
		if err == nil && info.IsDir() {
			return true
		}
	}
	return false
}

func refreshOneDir(cmd *cobra.Command, tool cliRefreshTool, dir, scope string, dryRun bool) error {
	if dryRun {
		fmt.Fprintf(cmd.OutOrStdout(), "[%s] would refresh %s (%s)\n", tool.name, dir, scope)
		return nil
	}
	pathError := func(phase string, err error) error {
		return fmt.Errorf("%s %s (%s): %s: %w", tool.name, dir, scope, phase, err)
	}
	if err := tool.init(dir); err != nil {
		return pathError("init", err)
	}
	if tool.migrationCheck != nil {
		if err := tool.migrationCheck(dir); err != nil {
			return pathError("migration", err)
		}
	}
	if tool.cleanup != nil {
		if err := tool.cleanup(dir); err != nil {
			return pathError("cleanup", err)
		}
	}
	fmt.Fprintf(cmd.OutOrStdout(), "[%s] refreshed %s (%s)\n", tool.name, dir, scope)
	return nil
}

func checkClaudeMigration(dir string) error {
	legacyPath := filepath.Join(dir, "crush.md")
	legacy, err := os.ReadFile(legacyPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("read legacy command %s: %w", legacyPath, err)
	}
	if !targets.IsOwned(string(legacy), targets.ClaudeSlashCommandSentinel) {
		return nil
	}

	rushPath := filepath.Join(dir, "rush.md")
	rush, err := os.ReadFile(rushPath)
	if err != nil {
		return fmt.Errorf("read current command %s: %w", rushPath, err)
	}
	if targets.IsOwned(string(rush), targets.ClaudeSlashCommandSentinel) {
		return nil
	}
	return fmt.Errorf("incomplete migration: owned /crush remains because /rush is owned by someone else at %s", rushPath)
}

var newCliRefreshCmdOnce sync.Once

func NewCliRefreshCmd() *cobra.Command {
	newCliRefreshCmdOnce.Do(func() {
		cliRefreshCmd.Flags().BoolP("recursive", "r", false, "Recursively walk the directory tree, refreshing only directories that already have a tool-integration directory present")
		cliRefreshCmd.Flags().Bool("global", false, "Refresh each tool's global scope instead of a project directory")
		cliRefreshCmd.Flags().Bool("dry-run", false, "Report what would happen without making any changes")
	})
	return cmdkit.DeepFreshCmd(cliRefreshCmd)
}
