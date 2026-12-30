package targets

import (
	"os"
	"path/filepath"
	"testing"
)

// Breaking edit: accept any line between the delimiters in IsOwned, or search the whole text.
func TestIsOwnedReleasedLayouts(t *testing.T) {
	for _, tt := range []struct {
		name, data, sentinel string
		want                 bool
	}{
		{"md-first", ClaudeSlashCommandSentinel + "\r\nbody", ClaudeSlashCommandSentinel, true},
		{"md-frontmatter", "---\r\nname: rush\r\n---\r\n" + ClaudeSlashCommandSentinel + "\r\n", ClaudeSlashCommandSentinel, true},
		{"md-legacy", "<!-- crush-slash-command:v1 -->\n", ClaudeSlashCommandSentinel, true},
		{"md-fenced", "---\nname: rush\n---\n```\n" + ClaudeSlashCommandSentinel + "\n```\n", ClaudeSlashCommandSentinel, false},
		{"md-example", "---\n# Examples\n\n```markdown\n---\n" + ClaudeSlashCommandSentinel + "\n```\n", ClaudeSlashCommandSentinel, false},
		{"md-unclosed", "---\nname: rush\n" + ClaudeSlashCommandSentinel + "\n", ClaudeSlashCommandSentinel, false},
		{"md-same-line", ClaudeSlashCommandSentinel + " is the marker\n", ClaudeSlashCommandSentinel, false},
		{"empty", "", ClaudeSlashCommandSentinel, false},
		{"md-quoted", "description: \"" + ClaudeSlashCommandSentinel + "\"\n", ClaudeSlashCommandSentinel, false},
		{"gemini-first", "# rush-slash-command:v1\r\n", geminiSlashCommandSentinel, true},
		{"gemini-legacy", "# crush-slash-command:v1\n", geminiSlashCommandSentinel, true},
		{"gemini-fenced", "```\n# rush-slash-command:v1\n```\n", geminiSlashCommandSentinel, false},
		{"gemini-quoted", "description = \"rush-slash-command:v1\"\n", geminiSlashCommandSentinel, false},
		{"no-cross-format", "# rush-slash-command:v1\n", ClaudeSlashCommandSentinel, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := IsOwned(tt.data, tt.sentinel); got != tt.want {
				t.Fatalf("IsOwned() = %v, want %v", got, tt.want)
			}
		})
	}
}

// Breaking edit: replace IsOwned with strings.Contains in a remover.
func TestInstallerRemovalOwnershipLayouts(t *testing.T) {
	for _, target := range []struct {
		name, sentinel, legacy string
		path                   func(string) string
		remove                 func(string) error
		gemini                 bool
	}{
		{"codex", ClaudeSlashCommandSentinel, "<!-- crush-slash-command:v1 -->", func(root string) string { return filepath.Join(root, "rush", "SKILL.md") }, RemoveCodexSkills, false},
		{"grok", ClaudeSlashCommandSentinel, "<!-- crush-slash-command:v1 -->", func(root string) string { return filepath.Join(root, "rush", "SKILL.md") }, RemoveGrokSkills, false},
		{"gemini", geminiSlashCommandSentinel, "crush-slash-command:v1", func(root string) string { return filepath.Join(root, "rush.toml") }, RemoveGeminiCommands, true},
		{"qwen", ClaudeSlashCommandSentinel, "<!-- crush-slash-command:v1 -->", func(root string) string { return filepath.Join(root, "rush.md") }, RemoveQwenCommands, false},
		{"opencode", ClaudeSlashCommandSentinel, "<!-- crush-slash-command:v1 -->", func(root string) string { return filepath.Join(root, "rush.md") }, removeMarkdownCommands, false},
		{"omp", ClaudeSlashCommandSentinel, "<!-- crush-slash-command:v1 -->", func(root string) string { return filepath.Join(root, "rush.md") }, removeMarkdownCommands, false},
	} {
		for _, marker := range []string{target.sentinel, target.legacy} {
			for _, fenced := range []bool{false, true} {
				mode := "owned"
				if fenced {
					mode = "fenced"
				}
				t.Run(target.name+"/"+mode+"/"+marker, func(t *testing.T) {
					root := t.TempDir()
					path := target.path(root)
					if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
						t.Fatal(err)
					}
					line := marker
					if target.gemini {
						line = "# " + marker
					}
					content := line + "\r\nbody\r\n"
					if fenced {
						content = "---\nname: rush\n---\n```\n" + line + "\n```\n"
						if target.gemini {
							content = "description = \"quoted\"\n```\n" + line + "\n```\n"
						}
					}
					if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
						t.Fatal(err)
					}
					if err := target.remove(root); err != nil {
						t.Fatal(err)
					}
					_, err := os.Stat(path)
					if fenced && err != nil {
						t.Fatalf("fenced marker was removed: %v", err)
					}
					if !fenced && !os.IsNotExist(err) {
						t.Fatalf("owned marker remains or stat failed: %v", err)
					}
				})
			}
		}
	}
}

// Breaking edit: call the full remover from a RemoveLegacy function.
func TestLegacyOnlyRemoversPreserveRushFiles(t *testing.T) {
	for _, tool := range []struct {
		name, legacyMarker, rushMarker string
		remove                         func(string) error
		legacy, rush                   func(string) string
	}{
		{"codex", "<!-- crush-slash-command:v1 -->", ClaudeSlashCommandSentinel, RemoveLegacyCodexSkills, func(dir string) string { return filepath.Join(dir, "crush", "SKILL.md") }, func(dir string) string { return filepath.Join(dir, "rush", "SKILL.md") }},
		{"gemini", "# crush-slash-command:v1", "# rush-slash-command:v1", RemoveLegacyGeminiCommands, func(dir string) string { return filepath.Join(dir, "crush.toml") }, func(dir string) string { return filepath.Join(dir, "rush.toml") }},
		{"grok", "<!-- crush-slash-command:v1 -->", ClaudeSlashCommandSentinel, RemoveLegacyGrokSkills, func(dir string) string { return filepath.Join(dir, "crush", "SKILL.md") }, func(dir string) string { return filepath.Join(dir, "rush", "SKILL.md") }},
		{"qwen", "<!-- crush-slash-command:v1 -->", ClaudeSlashCommandSentinel, RemoveLegacyQwenCommands, func(dir string) string { return filepath.Join(dir, "crush.md") }, func(dir string) string { return filepath.Join(dir, "rush.md") }},
	} {
		t.Run(tool.name, func(t *testing.T) {
			dir := t.TempDir()
			legacy, rush := tool.legacy(dir), tool.rush(dir)
			for _, path := range []string{legacy, rush} {
				if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			for path, marker := range map[string]string{legacy: tool.legacyMarker, rush: tool.rushMarker} {
				if err := os.WriteFile(path, []byte(marker+"\nbody\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			if err := tool.remove(dir); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(legacy); !os.IsNotExist(err) {
				t.Fatalf("legacy file remains: %v", err)
			}
			if _, err := os.Stat(rush); err != nil {
				t.Fatalf("Rush file should remain: %v", err)
			}
		})
	}
}

// Breaking edit: replace IsOwned with strings.Contains in writeSentinelledFile, or drop its comparison with content.
func TestSentinelledWriteOwnershipAndNoop(t *testing.T) {
	path := filepath.Join(t.TempDir(), "commands", "rush.md")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	foreign := "description: \"" + ClaudeSlashCommandSentinel + "\"\n"
	if err := os.WriteFile(path, []byte(foreign), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := writeSentinelledFile(path, ClaudeSlashCommandSentinel, "replacement"); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil || string(data) != foreign {
		t.Fatalf("foreign marker file changed: data=%q err=%v", data, err)
	}
	owned := ClaudeSlashCommandSentinel + "\ncontent\n"
	if err := os.WriteFile(path, []byte(owned), 0o600); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := writeSentinelledFile(path, ClaudeSlashCommandSentinel, owned); err != nil {
		t.Fatal(err)
	}
	after, err := os.Stat(path)
	if err != nil || !os.SameFile(before, after) {
		t.Fatalf("identical write replaced file: err=%v", err)
	}
}
