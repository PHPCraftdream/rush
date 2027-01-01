// Fork patch: `claude-init` installs the four Rush delegation slash-commands and
// strips any legacy crush-claude-init block from CLAUDE.md. Per-model commands,
// slash-commands, per-model sub-agents and model-registry / agent-clause /
// sentinel code have been extracted to a separate repo (`cc-arch-hands`);
// use `cah install` from there for the rest.
//
// On invocation we still STRIP any pre-existing crush-claude-init block
// from CLAUDE.md (any version) so users upgrading from an older rush
// get a clean workspace. If the strip leaves CLAUDE.md empty, the file
// is removed (mirrors `claude-del`'s behaviour).
package install

import (
	_ "embed"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/PHPCraftdream/rush/internal/serve/cmd/admin/install/targets"
	"github.com/PHPCraftdream/rush/internal/serve/cmd/cli/cmdkit"

	"github.com/PHPCraftdream/rush/internal/kit/fs/fsext"
	"github.com/spf13/cobra"
)

// claudeWrushCommandTemplate is the canonical /wrush slash-command body minus
// the sentinel marker. /wrush is /rush with one added hard rule: every
// delegation runs inside a dedicated git worktree, never the primary
// checkout — see the template's own "Mandatory: an isolated worktree, every
// time" section. Same rationale as the other two templates: kept in a
// sibling .md file, reuses the shared targets.ClaudeSlashCommandSentinel (ownership
// checks are scoped per filename, wrush.md here).
//
//go:embed claude_wrush_command.md
var claudeWrushCommandTemplate string

// claudeWcrushCommandTemplate is the canonical /wcrush slash-command body
// minus the sentinel marker. /wcrush is /wrush with one added hard rule:
// the sub-agent never runs the tests — phase 1 writes and statically
// verifies, phase 2 runs the suites on the orchestrator's explicit
// permission in the same session. Everything else is inherited by pointing
// at wrush.md in the same directory. Same rationale as the other
// templates: kept in a sibling .md file, reuses the shared
// targets.ClaudeSlashCommandSentinel (ownership checks are scoped per filename,
// wcrush.md here).
//
//go:embed claude_wcrush_command.md
var claudeWcrushCommandTemplate string

// Removes complete legacy CLAUDE.md blocks only when both marker lines are standalone and outside Markdown fences.
const (
	claudeInitStartMarker = "<!-- crush-claude-init:v"
	claudeInitEndMarker   = "<!-- /crush-claude-init -->"
)

const (
	claudeMdFile            = "CLAUDE.md"
	claudeSlashCommandPath  = ".claude/commands/rush.md"
	claudeCommandsDir       = ".claude/commands"
	claudeGlobalCommandsDir = ".claude/commands" // relative to $HOME
)

// resolveCommandsDir returns the directory where slash commands should be
// written. When global is true it returns ~/.claude/commands; otherwise it
// returns <cwd>/.claude/commands.
func resolveCommandsDir(cwd string, global bool) (string, error) {
	if global {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("cannot determine home directory: %w", err)
		}
		return filepath.Join(home, claudeGlobalCommandsDir), nil
	}
	return filepath.Join(cwd, claudeCommandsDir), nil
}

var claudeInitCmd = &cobra.Command{
	Use:   "claude-init",
	Args:  cobra.NoArgs,
	Short: "Install the /rush, /rush-fallback, /wrush and /wcrush slash-commands and strip legacy CLAUDE.md block",
	Long: `Set up rush's ` + "`/rush`" + `, ` + "`/rush-fallback`" + `, ` + "`/wrush`" + ` and ` + "`/wcrush`" + ` slash-commands in
Claude Code.

The slash-command files are written to ` + "`~/.claude/commands/`" + ` by default
(the GLOBAL scope, available in every project). Use --local (or --cwd,
which implies it) to scope them to the current project's
` + "`.claude/commands/`" + ` instead.

Concretely:

  1. Write ` + "`.claude/commands/rush.md`" + ` — the ` + "`/rush`" + ` delegation command.
  2. Write ` + "`.claude/commands/rush-fallback.md`" + ` — the ` + "`/rush-fallback`" + `
     hard-limit reroute command.
  3. Write ` + "`.claude/commands/wrush.md`" + ` — ` + "`/wrush`" + `, identical to
     ` + "`/rush`" + ` except it always runs the delegation inside a dedicated
     git worktree instead of the primary checkout, cleaning up (or
     merging back) once the work is verified.
  4. Write ` + "`.claude/commands/wcrush.md`" + ` — ` + "`/wcrush`" + `, identical to
     ` + "`/wrush`" + ` except the sub-agent never runs the tests: phase 1
     writes and statically verifies, phase 2 runs the suites on the
     orchestrator's explicit permission.

     Each file is skipped (with a warning) if it exists without our
     sentinel — we never overwrite a file we don't own.

  5. In local mode only: strip any pre-existing crush-claude-init block
     from ` + "`CLAUDE.md`" + ` (any version v1..vN). If the file becomes empty
     it is removed.

` + "`claude-init`" + ` no longer writes anything into ` + "`CLAUDE.md`" + `. Delegation is
explicit-only — invoke ` + "`/rush <task>`" + `, ` + "`/wrush <task>`" + ` or ` + "`/wcrush <task>`" + ` when you want it.
The installed slash command is Markdown; its embedded source may be Markdown
or structured YAML with Claude-specific blocks.

For per-model commands, agents and skills, use ` + "`cah install`" + ` from the
cc-arch-hands repo.`,
	Example: `
# Install / refresh the /rush, /rush-fallback, /wrush and /wcrush slash-commands globally — the default
rush claude-init

# Install into the current project instead
rush claude-init --local

# Scope to another project (implies --local)
rush claude-init --cwd /path/to/project
`,
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := validateClaudeInitSources(skillSourceFiles); err != nil {
			return err
		}
		global, _ := cmd.Flags().GetBool("global")
		local, _ := cmd.Flags().GetBool("local")
		hasCwd := cmd.Flags().Changed("cwd")
		localMode := local || hasCwd

		if global && localMode {
			return fmt.Errorf("--global and --local/--cwd are mutually exclusive")
		}

		var cmdDir string
		var cwd string
		if localMode {
			var err error
			cwd, err = cmdkit.ResolveCwd(cmd)
			if err != nil {
				return err
			}
			if err := stripLegacyBlockFromCLAUDEMd(cwd); err != nil {
				return err
			}
			cmdDir = filepath.Join(cwd, claudeCommandsDir)
		} else {
			var err error
			cmdDir, err = resolveCommandsDir("", true)
			if err != nil {
				return err
			}
		}
		return installClaudeCommands(cmdDir)
	},
}

// stripLegacyBlockFromCLAUDEMd removes every crush-claude-init block from
// the workspace's CLAUDE.md. If the file becomes empty, it is deleted.
// Missing file is a no-op.
func stripLegacyBlockFromCLAUDEMd(cwd string) error {
	path := filepath.Join(cwd, claudeMdFile)
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("failed to read %s: %w", path, err)
	}
	body := string(data)
	stripped, count := stripLegacyClaudeInitBlocks(body)
	if count == 0 {
		return nil
	}
	if strings.TrimSpace(stripped) == "" {
		if err := os.Remove(path); err != nil {
			return fmt.Errorf("failed to remove now-empty %s: %w", path, err)
		}
		fmt.Fprintf(os.Stderr, "stripped %d legacy crush-claude-init block(s) and removed now-empty %s\n", count, path)
		return nil
	}
	if err := fsext.AtomicRewriteFile(path, []byte(stripped), 0o644); err != nil {
		return fmt.Errorf("failed to write %s: %w", path, err)
	}
	fmt.Fprintf(os.Stderr, "stripped %d legacy crush-claude-init block(s) from %s\n", count, path)
	return nil
}

// stripLegacyClaudeInitBlocks removes complete legacy blocks bounded by
// standalone marker lines outside fenced Markdown examples. Bytes outside the
// matched lines are retained verbatim.
func stripLegacyClaudeInitBlocks(body string) (string, int) {
	type byteRange struct{ start, end int }
	var removed []byteRange
	blockStart := -1
	fenceChar := byte(0)
	fenceLength := 0

	for lineStart := 0; lineStart < len(body); {
		lineEnd := strings.IndexByte(body[lineStart:], '\n')
		contentEnd := len(body)
		end := len(body)
		if lineEnd >= 0 {
			contentEnd = lineStart + lineEnd
			end = contentEnd + 1
		}
		line := body[lineStart:contentEnd]
		line = strings.TrimSuffix(line, "\r")

		if fenceChar != 0 {
			if isClosingMarkdownFence(line, fenceChar, fenceLength) {
				fenceChar, fenceLength = 0, 0
			}
			lineStart = end
			continue
		}
		if char, length, ok := openingMarkdownFence(line); ok {
			fenceChar, fenceLength = char, length
			lineStart = end
			continue
		}

		if blockStart < 0 && isClaudeInitStartMarker(line) {
			blockStart = lineStart
		} else if blockStart >= 0 && line == claudeInitEndMarker {
			removed = append(removed, byteRange{start: blockStart, end: end})
			blockStart = -1
		}
		lineStart = end
	}

	if len(removed) == 0 {
		return body, 0
	}
	var cleaned strings.Builder
	cleaned.Grow(len(body))
	cursor := 0
	for _, span := range removed {
		cleaned.WriteString(body[cursor:span.start])
		cursor = span.end
	}
	cleaned.WriteString(body[cursor:])
	return cleaned.String(), len(removed)
}

func isClaudeInitStartMarker(line string) bool {
	if !strings.HasPrefix(line, claudeInitStartMarker) || !strings.HasSuffix(line, " -->") {
		return false
	}
	version := strings.TrimSuffix(strings.TrimPrefix(line, claudeInitStartMarker), " -->")
	if version == "" {
		return false
	}
	for _, digit := range version {
		if digit < '0' || digit > '9' {
			return false
		}
	}
	return true
}

func openingMarkdownFence(line string) (byte, int, bool) {
	trimmed := strings.TrimLeft(line, " ")
	indent := len(line) - len(trimmed)
	if indent > 3 || len(trimmed) < 3 || (trimmed[0] != '`' && trimmed[0] != '~') {
		return 0, 0, false
	}
	char := trimmed[0]
	length := 0
	for length < len(trimmed) && trimmed[length] == char {
		length++
	}
	if length < 3 || (char == '`' && strings.Contains(trimmed[length:], "`")) {
		return 0, 0, false
	}
	return char, length, true
}

func isClosingMarkdownFence(line string, char byte, minimumLength int) bool {
	trimmed := strings.TrimLeft(line, " ")
	indent := len(line) - len(trimmed)
	if indent > 3 {
		return false
	}
	length := 0
	for length < len(trimmed) && trimmed[length] == char {
		length++
	}
	return length >= minimumLength && strings.TrimSpace(trimmed[length:]) == ""
}

// claudeCommandFiles is the one list of init, del and refresh. rush.md is written
// last, so that a failure before it leaves the installed one.
var claudeCommandFiles = []string{"rush-fallback.md", "wrush.md", "wcrush.md", "rush.md"}

func installClaudeCommands(dir string) error {
	contents := make(map[string]string, len(claudeCommandFiles))
	rush, err := claudeSlashCommandContent()
	if err != nil {
		return fmt.Errorf("prepare %s: %w", filepath.Join(dir, "rush.md"), err)
	}
	fallback, err := claudeFallbackCommandContent()
	if err != nil {
		return fmt.Errorf("prepare %s: %w", filepath.Join(dir, "rush-fallback.md"), err)
	}
	contents["rush.md"] = rush
	contents["rush-fallback.md"] = fallback
	contents["wrush.md"] = claudeWrushCommandContent()
	contents["wcrush.md"] = claudeWcrushCommandContent()

	plan := make(map[string]bool, len(claudeCommandFiles))
	var errs []error
	for _, name := range claudeCommandFiles {
		path := filepath.Join(dir, name)
		old, err := os.ReadFile(path)
		switch {
		case err == nil && !targets.IsOwned(string(old), targets.ClaudeSlashCommandSentinel):
			fmt.Fprintf(os.Stderr, "warning: %s exists but does not contain our sentinel — skipping (someone else owns that file)\n", path)
		case err == nil:
			plan[name] = string(old) != contents[name]
		case os.IsNotExist(err):
			plan[name] = true
		default:
			errs = append(errs, fmt.Errorf("preflight %s: %w", path, err))
		}
	}
	if err := errors.Join(errs...); err != nil {
		return err
	}
	for _, name := range claudeCommandFiles {
		if plan[name] {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return fmt.Errorf("mkdir %s: %w", dir, err)
			}
			break
		}
	}
	for _, name := range claudeCommandFiles {
		if !plan[name] {
			continue
		}
		path := filepath.Join(dir, name)
		if err := fsext.AtomicRewriteFile(path, []byte(contents[name]), 0o644); err != nil {
			return fmt.Errorf("write %s: %w", path, err)
		}
		fmt.Fprintf(os.Stderr, "wrote %s\n", path)
	}
	return nil
}

// claudeSlashCommandContent returns the current /rush file bytes.
func claudeSlashCommandContent() (string, error) {
	description, body, err := targets.LoadSkillSource("claude_slash_command", targets.SkillTargetClaude)
	if err != nil {
		return "", fmt.Errorf("load /rush source: %w", err)
	}
	return targets.RenderFrontMatterMD(targets.ClaudeSlashCommandSentinel, description, body, "$ARGUMENTS") + "\n", nil
}

// claudeFallbackCommandContent returns the current fallback file bytes.
func claudeFallbackCommandContent() (string, error) {
	description, body, err := targets.LoadSkillSource("claude_crush_fallback_command", targets.SkillTargetClaude)
	if err != nil {
		return "", fmt.Errorf("load /rush-fallback source: %w", err)
	}
	return targets.RenderFrontMatterMD(targets.ClaudeSlashCommandSentinel, description, body, "$ARGUMENTS") + "\n", nil
}

func claudeWrushCommandContent() string {
	return targets.ClaudeSlashCommandSentinel + "\n" + claudeWrushCommandTemplate
}

func claudeWcrushCommandContent() string {
	return targets.ClaudeSlashCommandSentinel + "\n" + claudeWcrushCommandTemplate
}

// NewClaudeInitCmd returns the rush claudeInitCmd command tree, registering its flags and children
// exactly once (former package init body; lane K2 of the sprint0 cmd split
// removed package init registration). The command object itself is a package
// var that only this constructor mutates.
var newClaudeInitCmdOnce sync.Once

func NewClaudeInitCmd() *cobra.Command {
	newClaudeInitCmdOnce.Do(func() {
		claudeInitCmd.Flags().Bool("global", false, "Install into ~/.claude/commands/ (available in every project). Default when neither --global nor --local is given.")
		claudeInitCmd.Flags().Bool("local", false, "Install into the current project's .claude/commands/ instead of ~/.claude/commands/.")
	})
	return cmdkit.DeepFreshCmd(claudeInitCmd)
}
