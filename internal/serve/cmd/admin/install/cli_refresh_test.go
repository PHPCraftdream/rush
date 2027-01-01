package install

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/PHPCraftdream/rush/internal/serve/cmd/admin/install/targets"
	"github.com/PHPCraftdream/rush/internal/serve/cmd/cli/cmdtest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// ---------------------------------------------------------------------------
// helpers
// ---------------------------------------------------------------------------

// runCLIRefreshCmd constructs and executes the public cli-refresh command with its real flag parsing.
func runCLIRefreshCmd(t *testing.T, args ...string) error {
	t.Helper()
	orig, err := os.Getwd()
	if err != nil {
		return err
	}
	cmd := NewCliRefreshCmd()
	cmd.Flags().String("cwd", "", "")
	cmd.SilenceErrors = true
	cmd.SilenceUsage = true
	cmd.SetArgs(args)
	err = cmd.Execute()
	if restoreErr := os.Chdir(orig); restoreErr != nil {
		return restoreErr
	}
	return err
}

// ---------------------------------------------------------------------------
// local mode
// ---------------------------------------------------------------------------

func TestCLIRefresh_LocalReplacesLegacyClaudeAndCodexFiles(t *testing.T) {
	dir := t.TempDir()

	// Seed a legacy (crush-named) Claude slash-command carrying the legacy
	// sentinel, the way a pre-rename claude-init would have left it.
	claudeLegacy := filepath.Join(dir, ".claude", "commands", "crush.md")
	require.NoError(t, os.MkdirAll(filepath.Dir(claudeLegacy), 0o755))
	require.NoError(t, os.WriteFile(claudeLegacy, []byte(legacyClaudeSlashCommandSentinel+"\nold claude content\n"), 0o644))

	// Seed a legacy (crush-named) Codex Skill carrying the legacy sentinel.
	codexLegacy := filepath.Join(dir, ".agents", "skills", "crush", "SKILL.md")
	require.NoError(t, os.MkdirAll(filepath.Dir(codexLegacy), 0o755))
	// legacyCodexSlashCommandSentinel fixture literal (targets-owned, unexported).
	require.NoError(t, os.WriteFile(codexLegacy, []byte("<!-- crush-slash-command:v1 -->\nold codex content\n"), 0o644))

	require.NoError(t, runCLIRefreshCmd(t, "--cwd", dir))

	// Legacy files are gone (del recognized the legacy sentinel).
	_, err := os.Stat(claudeLegacy)
	assert.True(t, os.IsNotExist(err), "legacy claude crush.md should have been removed")
	_, err = os.Stat(codexLegacy)
	assert.True(t, os.IsNotExist(err), "legacy codex crush SKILL.md should have been removed")

	// New rush-named files exist with current content.
	claudeNew := filepath.Join(dir, ".claude", "commands", "rush.md")
	bts, err := os.ReadFile(claudeNew)
	require.NoError(t, err)
	assert.Contains(t, string(bts), targets.ClaudeSlashCommandSentinel)

	codexNew := filepath.Join(dir, ".agents", "skills", "rush", "SKILL.md")
	bts, err = os.ReadFile(codexNew)
	require.NoError(t, err)
	assert.Contains(t, string(bts), targets.ClaudeSlashCommandSentinel)

	// The fallback commands/skills are installed too (unconditional
	// del+init for both rush and rush-fallback per tool).
	_, err = os.Stat(filepath.Join(dir, ".claude", "commands", "rush-fallback.md"))
	require.NoError(t, err)
	_, err = os.Stat(filepath.Join(dir, ".agents", "skills", "rush-fallback", "SKILL.md"))
	require.NoError(t, err)
	_, err = os.Stat(filepath.Join(dir, ".agents", "skills", "wrush", "SKILL.md"))
	require.NoError(t, err)
	wrushSkill, err := os.ReadFile(filepath.Join(dir, ".agents", "skills", "wrush", "SKILL.md"))
	require.NoError(t, err)
	assert.Contains(t, string(wrushSkill), "dedicated git worktree")

	_, err = os.Stat(filepath.Join(dir, ".agents", "skills", "wcrush", "SKILL.md"))
	require.NoError(t, err)
	wcrushSkill, err := os.ReadFile(filepath.Join(dir, ".agents", "skills", "wcrush", "SKILL.md"))
	require.NoError(t, err)
	assert.Contains(t, string(wcrushSkill), "sibling `../wrush/SKILL.md` file")

	// Gemini/grok/qwen also got installed (all 5 run unconditionally).
	_, err = os.Stat(filepath.Join(dir, ".gemini", "commands", "rush.toml"))
	require.NoError(t, err)
	_, err = os.Stat(filepath.Join(dir, ".grok", "skills", "rush", "SKILL.md"))
	require.NoError(t, err)
	_, err = os.Stat(filepath.Join(dir, ".qwen", "commands", "rush.md"))
	require.NoError(t, err)
}

// TestCLIRefresh_LocalNoLegacyNoExisting covers the case where the target
// directory qualifies (it has no gate to pass in local mode — local mode
// always targets the resolved cwd regardless of presence) but has neither
// old nor new files yet. Since there is no content-detection gate, del is a
// no-op (nothing to remove) and init still creates the current files.
func TestCLIRefresh_LocalNoLegacyNoExisting(t *testing.T) {
	dir := t.TempDir()

	require.NoError(t, runCLIRefreshCmd(t, "--cwd", dir))

	claudeNew := filepath.Join(dir, ".claude", "commands", "rush.md")
	_, err := os.Stat(claudeNew)
	require.NoError(t, err, "init should create rush.md even with no pre-existing legacy or current file")

	codexNew := filepath.Join(dir, ".agents", "skills", "rush", "SKILL.md")
	_, err = os.Stat(codexNew)
	require.NoError(t, err)
}

// ---------------------------------------------------------------------------
// global mode
// ---------------------------------------------------------------------------

func TestCLIRefresh_GlobalMode(t *testing.T) {
	configDir, dataDir := t.TempDir(), t.TempDir()
	t.Setenv("RUSH_GLOBAL_CONFIG", configDir)
	t.Setenv("XDG_CONFIG_HOME", configDir)
	t.Setenv("RUSH_GLOBAL_DATA", dataDir)
	t.Setenv("XDG_DATA_HOME", dataDir)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	require.NoError(t, runCLIRefreshCmd(t, "--global"))

	claudeNew := filepath.Join(home, ".claude", "commands", "rush.md")
	_, err := os.Stat(claudeNew)
	require.NoError(t, err)

	qwenNew := filepath.Join(home, ".qwen", "commands", "rush.md")
	_, err = os.Stat(qwenNew)
	require.NoError(t, err)

	for _, name := range []string{"rush", "rush-fallback", "wrush", "wcrush"} {
		_, err = os.Stat(filepath.Join(home, ".agents", "skills", name, "SKILL.md"))
		require.NoError(t, err, "global Codex %s Skill should be refreshed", name)
	}
}

func TestCLIRefresh_RecursiveAndGlobalMutuallyExclusive(t *testing.T) {
	err := runCLIRefreshCmd(t, "--recursive", "--global")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "mutually exclusive")
}

// ---------------------------------------------------------------------------
// recursive mode
// ---------------------------------------------------------------------------

func TestCLIRefresh_RecursiveFindsNestedProjectSkipsBare(t *testing.T) {
	root := t.TempDir()

	// A nested "project" directory that already has a .claude/commands dir
	// (simulating a prior claude-init run there) — should be refreshed.
	project := filepath.Join(root, "workspace", "my-project")
	claudeDir := filepath.Join(project, ".claude", "commands")
	require.NoError(t, os.MkdirAll(claudeDir, 0o755))

	// A sibling directory with no tool-integration directory at all —
	// should be skipped entirely (no files created there).
	bare := filepath.Join(root, "workspace", "bare-dir")
	require.NoError(t, os.MkdirAll(bare, 0o755))

	require.NoError(t, runCLIRefreshCmd(t, "--recursive", root))

	// The nested project got refreshed: rush.md now exists.
	_, err := os.Stat(filepath.Join(claudeDir, "rush.md"))
	require.NoError(t, err, "nested project with existing .claude/commands should have been refreshed")

	// The bare directory was skipped: no .claude dir was created there.
	_, err = os.Stat(filepath.Join(bare, ".claude"))
	assert.True(t, os.IsNotExist(err), "bare directory with no tool-integration dir should not have been touched")

	// The root itself has no tool-integration dir either — should also be
	// skipped.
	_, err = os.Stat(filepath.Join(root, ".claude"))
	assert.True(t, os.IsNotExist(err), "root with no tool-integration dir should not have been touched")
}

func TestCLIRefresh_RecursiveGatesOnAnyOfTheFiveDirs(t *testing.T) {
	root := t.TempDir()

	// Only a codex .agents/skills dir present — should still be gated in
	// (any one of the 5 tool dirs qualifies), and all 5 tools refreshed.
	project := filepath.Join(root, "codex-only")
	require.NoError(t, os.MkdirAll(filepath.Join(project, ".agents", "skills"), 0o755))

	require.NoError(t, runCLIRefreshCmd(t, "--recursive", root))

	_, err := os.Stat(filepath.Join(project, ".agents", "skills", "rush", "SKILL.md"))
	require.NoError(t, err)
	_, err = os.Stat(filepath.Join(project, ".agents", "skills", "wrush", "SKILL.md"))
	require.NoError(t, err)
	_, err = os.Stat(filepath.Join(project, ".agents", "skills", "wcrush", "SKILL.md"))
	require.NoError(t, err)
	// Claude wasn't previously installed here, but since the directory
	// qualified via the codex gate, all 5 tools run unconditionally.
	_, err = os.Stat(filepath.Join(project, ".claude", "commands", "rush.md"))
	require.NoError(t, err)
}

// ---------------------------------------------------------------------------
// dry-run
// ---------------------------------------------------------------------------

func TestCLIRefresh_DryRunMakesNoChanges(t *testing.T) {
	dir := t.TempDir()

	// Seed a legacy file to make sure dry-run doesn't touch it either.
	claudeLegacy := filepath.Join(dir, ".claude", "commands", "crush.md")
	require.NoError(t, os.MkdirAll(filepath.Dir(claudeLegacy), 0o755))
	require.NoError(t, os.WriteFile(claudeLegacy, []byte(legacyClaudeSlashCommandSentinel+"\nold content\n"), 0o644))

	require.NoError(t, runCLIRefreshCmd(t, "--cwd", dir, "--dry-run"))

	// Legacy file untouched.
	bts, err := os.ReadFile(claudeLegacy)
	require.NoError(t, err)
	assert.Contains(t, string(bts), "old content")

	// No new rush-named file created anywhere.
	_, err = os.Stat(filepath.Join(dir, ".claude", "commands", "rush.md"))
	assert.True(t, os.IsNotExist(err), "dry-run must not create files")
	_, err = os.Stat(filepath.Join(dir, ".agents"))
	assert.True(t, os.IsNotExist(err), "dry-run must not create any tool directories")
	_, err = os.Stat(filepath.Join(dir, ".gemini"))
	assert.True(t, os.IsNotExist(err))
	_, err = os.Stat(filepath.Join(dir, ".grok"))
	assert.True(t, os.IsNotExist(err))
	_, err = os.Stat(filepath.Join(dir, ".qwen"))
	assert.True(t, os.IsNotExist(err))
}

// Breaking edit: remove migration checking before cleanup in refreshOneDir.
func TestCLIRefreshPreservesLegacyCommandWhenRushNameIsForeignAndRetries(t *testing.T) {
	root := t.TempDir()
	commands := filepath.Join(root, ".claude", "commands")
	require.NoError(t, os.MkdirAll(commands, 0o755))
	foreign := []byte("User-owned /rush command\n")
	foreignPath := filepath.Join(commands, "rush.md")
	legacy := []byte(legacyClaudeSlashCommandSentinel + "\nprevious working /crush command\n")
	legacyPath := filepath.Join(commands, "crush.md")
	require.NoError(t, os.WriteFile(foreignPath, foreign, 0o644))
	require.NoError(t, os.WriteFile(legacyPath, legacy, 0o644))

	var err error
	var stdout, stderr string
	stdout, stderr = cmdtest.CaptureStdoutAndStderr(t, func() {
		err = runCLIRefreshCmd(t, "--cwd", root)
	})
	require.Error(t, err)
	require.Contains(t, strings.Join(strings.Fields(err.Error()), " "), "incomplete migration")
	require.Contains(t, strings.Join(strings.Fields(stderr), " "), "skipping")
	assert.NotContains(t, strings.Join(strings.Fields(stdout), " "), "[claude] refreshed")
	got, readErr := os.ReadFile(foreignPath)
	require.NoError(t, readErr)
	require.Equal(t, foreign, got)
	got, readErr = os.ReadFile(legacyPath)
	require.NoError(t, readErr)
	require.Equal(t, legacy, got)

	require.NoError(t, os.Remove(foreignPath))
	stdout, stderr = cmdtest.CaptureStdoutAndStderr(t, func() {
		err = runCLIRefreshCmd(t, "--cwd", root)
	})
	require.NoError(t, err)
	assert.Contains(t, strings.Join(strings.Fields(stdout), " "), "[claude] refreshed")
	assert.NotContains(t, strings.Join(strings.Fields(stderr), " "), "skipping")
	if _, statErr := os.Stat(legacyPath); !os.IsNotExist(statErr) {
		t.Fatalf("legacy /crush command remains after successful retry: %v", statErr)
	}
	if _, statErr := os.Stat(foreignPath); statErr != nil {
		t.Fatalf("new /rush command was not installed after conflict resolution: %v", statErr)
	}
}

// Breaking edit: remove a name from claudeCommandFiles, or plan a write for identical bytes.
func TestCLIRefreshClaudeMatchesCleanInstallInAllScopes(t *testing.T) {
	commandNames := []string{"rush-fallback.md", "wrush.md", "wcrush.md", "rush.md"}
	cleanDir := t.TempDir()
	runClaudeInitInDir(t, cleanDir)
	clean := make(map[string][]byte, len(commandNames))
	for _, name := range commandNames {
		data, err := os.ReadFile(filepath.Join(cleanDir, ".claude", "commands", name))
		require.NoError(t, err)
		clean[name] = data
	}

	for _, scope := range []string{"local", "global", "recursive"} {
		for _, state := range []string{"missing", "stale"} {
			t.Run(scope+"/"+state, func(t *testing.T) {
				root := t.TempDir()
				commands := filepath.Join(root, ".claude", "commands")
				if scope == "recursive" || state == "stale" {
					require.NoError(t, os.MkdirAll(commands, 0o755))
				}
				if state == "stale" {
					for _, name := range commandNames {
						require.NoError(t, os.WriteFile(filepath.Join(commands, name), []byte(targets.ClaudeSlashCommandSentinel+"\nold content\n"), 0o644))
					}
				}
				args := []string{"--cwd", root}
				switch scope {
				case "global":
					t.Setenv("HOME", root)
					t.Setenv("USERPROFILE", root)
					args = []string{"--global"}
				case "recursive":
					args = []string{"--recursive", root}
				}
				require.NoError(t, runCLIRefreshCmd(t, args...))
				for pass := 0; pass < 2; pass++ {
					for _, name := range commandNames {
						data, err := os.ReadFile(filepath.Join(commands, name))
						require.NoError(t, err)
						require.Equal(t, clean[name], data, "%s differs on pass %d", name, pass+1)
					}
					if pass == 0 {
						oldTime := time.Unix(946684800, 0)
						before := make(map[string]time.Time, len(commandNames))
						for _, name := range commandNames {
							path := filepath.Join(commands, name)
							require.NoError(t, os.Chtimes(path, oldTime, oldTime))
							info, err := os.Stat(path)
							require.NoError(t, err)
							before[name] = info.ModTime()
						}
						require.NoError(t, runCLIRefreshCmd(t, args...))
						for _, name := range commandNames {
							info, err := os.Stat(filepath.Join(commands, name))
							require.NoError(t, err)
							require.Equal(t, before[name], info.ModTime(), "%s was rewritten on the second refresh", name)
						}
					}
				}
			})
		}
	}
}

// Breaking edit: drop the preflight errors in installClaudeCommands, or return on the first error in refresh.
func TestCLIRefreshClaudeObstructionPreservesAndRetries(t *testing.T) {
	root := t.TempDir()
	commands := filepath.Join(root, ".claude", "commands")
	require.NoError(t, os.MkdirAll(commands, 0o755))
	oldRush := []byte(targets.ClaudeSlashCommandSentinel + "\nprevious rush bytes\n")
	require.NoError(t, os.WriteFile(filepath.Join(commands, "rush.md"), oldRush, 0o600))
	obstruction := filepath.Join(commands, "rush-fallback.md")
	require.NoError(t, os.Mkdir(obstruction, 0o755))
	legacy := filepath.Join(commands, "crush.md")
	require.NoError(t, os.WriteFile(legacy, []byte(legacyClaudeSlashCommandSentinel+"\nold legacy\n"), 0o644))

	err := runCLIRefreshCmd(t, "--cwd", root)
	require.Error(t, err)
	require.Contains(t, strings.Join(strings.Fields(err.Error()), " "), obstruction)
	got, err := os.ReadFile(filepath.Join(commands, "rush.md"))
	require.NoError(t, err)
	require.Equal(t, oldRush, got)
	if _, err := os.Stat(legacy); err != nil {
		t.Fatalf("legacy file removed after failed init: %v", err)
	}
	for _, path := range []string{
		filepath.Join(root, ".agents", "skills", "rush", "SKILL.md"),
		filepath.Join(root, ".gemini", "commands", "rush.toml"),
		filepath.Join(root, ".grok", "skills", "rush", "SKILL.md"),
		filepath.Join(root, ".qwen", "commands", "rush.md"),
	} {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("other integration did not continue at %s: %v", path, err)
		}
	}

	require.NoError(t, os.Remove(obstruction))
	require.NoError(t, runCLIRefreshCmd(t, "--cwd", root))
	if _, err := os.Stat(legacy); !os.IsNotExist(err) {
		t.Fatalf("legacy file remains after retry: %v", err)
	}
	first, err := os.ReadFile(filepath.Join(commands, "rush.md"))
	require.NoError(t, err)
	require.NoError(t, runCLIRefreshCmd(t, "--cwd", root))
	second, err := os.ReadFile(filepath.Join(commands, "rush.md"))
	require.NoError(t, err)
	require.Equal(t, first, second)
}

// Breaking edit: replace IsOwned with strings.Contains in claude_init.go or claude_del.go.
func TestClaudeMarkerTextInProseAndFencesStaysForeign(t *testing.T) {
	commandNames := []string{"rush-fallback.md", "wrush.md", "wcrush.md", "rush.md"}
	root := t.TempDir()
	commands := filepath.Join(root, ".claude", "commands")
	require.NoError(t, os.MkdirAll(commands, 0o755))
	quoted := []byte(`description: "<!-- rush-slash-command:v1 -->"
prose <!-- crush-slash-command:v1 --> remains foreign
~~~
<!-- rush-slash-command:v1 -->
<!-- crush-slash-command:v1 -->
~~~
`)
	for _, name := range commandNames {
		require.NoError(t, os.WriteFile(filepath.Join(commands, name), quoted, 0o600))
	}
	runClaudeInitInDir(t, root)
	require.NoError(t, runCLIRefreshCmd(t, "--cwd", root))
	runClaudeDelInDir(t, root)
	for _, name := range commandNames {
		data, err := os.ReadFile(filepath.Join(commands, name))
		require.NoError(t, err)
		require.Equal(t, quoted, data)
	}
}

func TestCLIRefresh_DryRunRecursiveMakesNoChanges(t *testing.T) {
	root := t.TempDir()
	project := filepath.Join(root, "proj")
	require.NoError(t, os.MkdirAll(filepath.Join(project, ".claude", "commands"), 0o755))

	require.NoError(t, runCLIRefreshCmd(t, "--recursive", "--dry-run", root))

	_, err := os.Stat(filepath.Join(project, ".claude", "commands", "rush.md"))
	assert.True(t, os.IsNotExist(err), "dry-run recursive must not create files")
}
