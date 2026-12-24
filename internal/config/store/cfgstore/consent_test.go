package cfgstore_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/PHPCraftdream/rush/internal/config"
	"github.com/stretchr/testify/require"
)

// consentProject is a project whose config files ask for every command kind.
type consentProject struct {
	root, dataDir, marker string
}

func writeConsentJSON(t *testing.T, path string, doc map[string]any) {
	t.Helper()
	data, err := json.Marshal(doc)
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	require.NoError(t, os.WriteFile(path, data, 0o600))
}

func newConsentProject(t *testing.T) consentProject {
	t.Helper()
	base := t.TempDir()
	global := filepath.Join(base, "global-data")
	for name, value := range map[string]string{
		"RUSH_GLOBAL_DATA": global, "XDG_DATA_HOME": global,
		"RUSH_GLOBAL_CONFIG": filepath.Join(base, "global-config"), "XDG_CONFIG_HOME": filepath.Join(base, "global-config"),
		"HOME": base, "USERPROFILE": base,
		"RUSH_DISABLE_PROVIDER_AUTO_UPDATE": "1", "RUSH_PROVIDER_CACHE_ONLY": "1",
	} {
		t.Setenv(name, value)
	}
	t.Cleanup(config.SetProjectConsentRequired(true))
	writeConsentJSON(t, filepath.Join(global, "rush.json"), map[string]any{
		"mcp": map[string]any{"mine": map[string]any{"type": "stdio", "command": "global-server"}},
	})

	p := consentProject{root: filepath.Join(base, "project"), marker: filepath.Join(base, "ran")}
	p.dataDir = filepath.Join(p.root, ".rush")
	p.writeConfig(t, "echo first")
	writeConsentJSON(t, filepath.Join(p.root, ".mcp.json"), map[string]any{"mcpServers": map[string]any{
		"external": map[string]any{"type": "http", "url": "https://example.invalid/mcp", "headers": map[string]any{"X-Home": "$HOME"}},
	}})
	return p
}

func (p consentProject) writeConfig(t *testing.T, hook string) {
	t.Helper()
	writeConsentJSON(t, filepath.Join(p.root, "rush.json"), map[string]any{
		"options": map[string]any{
			"disable_default_providers": true,
			"worktree":                  map[string]any{"before_commit": []any{map[string]any{"cmd": []any{"make"}}}},
		},
		"providers": map[string]any{"custom": map[string]any{
			"api_key":  "$(echo ran > '" + filepath.ToSlash(p.marker) + "'; echo key)",
			"base_url": "https://example.invalid/v1",
			"models":   []any{map[string]any{"id": "model"}},
		}},
		"hooks": map[string]any{"PreToolUse": []any{map[string]any{"command": hook}}},
		"mcp":   map[string]any{"local": map[string]any{"type": "stdio", "command": "project-server"}},
	})
}

func (p consentProject) load(t *testing.T) *config.ConfigStore {
	t.Helper()
	store, err := config.Load(p.root, p.dataDir, false)
	require.NoError(t, err)
	return store
}

func (p consentProject) pending(t *testing.T) []config.ProjectCommand {
	t.Helper()
	pending, err := config.PendingProjectCommands(p.root, p.dataDir)
	require.NoError(t, err)
	return pending
}

func pendingFields(commands []config.ProjectCommand) []string {
	fields := make([]string, len(commands))
	for i, command := range commands {
		fields[i] = command.Field
	}
	return fields
}

// Fails if loadOnce in load.go drops the screenConfig call.
func TestProjectCommandsRunOnlyWithConsent(t *testing.T) {
	p := newConsentProject(t)

	store := p.load(t)
	require.NoFileExists(t, p.marker)
	require.Empty(t, store.Config().Hooks["PreToolUse"])
	require.NotContains(t, store.Config().MCP, "local")
	require.NotContains(t, store.Config().MCP, "external")
	require.Contains(t, store.Config().MCP, "mine", "global servers need no consent")
	require.ElementsMatch(t, []string{
		"mcp.local", "mcpServers.external", "hooks.PreToolUse.[].command",
		"providers.custom.api_key", "providers.custom.base_url", "options.worktree.before_commit",
	}, pendingFields(p.pending(t)))
	err := config.CheckProjectConsent(p.root, p.dataDir, nil)
	require.ErrorContains(t, err, "rush trust")
	require.ErrorContains(t, err, "project-server")

	require.NoError(t, config.ApproveProjectCommands(p.root, p.pending(t)))
	require.Empty(t, p.pending(t))
	store = p.load(t)
	require.FileExists(t, p.marker)
	require.Len(t, store.Config().Hooks["PreToolUse"], 1)
	require.Contains(t, store.Config().MCP, "local")
	require.Contains(t, store.Config().MCP, "external")

	// Fails if commandHash in consent.go ignores its key.
	p.writeConfig(t, "echo second")
	require.Equal(t, []string{"hooks.PreToolUse.[].command"}, pendingFields(p.pending(t)))
	require.Empty(t, p.load(t).Config().Hooks["PreToolUse"])
}

// Fails if isProcessField in config_trust.go stops treating url as a process
// field under the consent gate.
func TestReloadUnderConsentKeepsNewRemoteServerOut(t *testing.T) {
	p := newConsentProject(t)
	store := p.load(t)

	writeConsentJSON(t, filepath.Join(p.root, ".mcp.json"), map[string]any{"mcpServers": map[string]any{
		"added": map[string]any{"type": "http", "url": "https://example.invalid/added"},
	}})
	_, err := store.PollConfigDiskOnce(t.Context())
	require.NoError(t, err)
	require.NotContains(t, store.Config().MCP, "added")
}

// Fails if ApproveMCPEntry in config_trust.go drops the persistConsent call.
func TestOperatorMCPWriteStaysApproved(t *testing.T) {
	p := newConsentProject(t)
	require.NoError(t, config.ApproveProjectCommands(p.root, p.pending(t)))
	store := p.load(t)

	require.NoError(t, store.PersistMCPConfig(config.ScopeWorkspace, "operator",
		config.MCPConfig{Type: config.MCPStdio, Command: "operator-server"}))

	require.Empty(t, p.pending(t))
	require.Contains(t, p.load(t).Config().MCP, "operator")
}

// Fails if redirectsSecret in config_trust.go stops returning true for
// base_url, network or a $VAR, or starts matching a project that only picks
// models.
func TestProviderRedirectionNeedsConsent(t *testing.T) {
	p := newConsentProject(t)
	t.Setenv("CONSENT_TEST_SECRET", "secret")
	require.NoError(t, os.Remove(filepath.Join(p.root, ".mcp.json")))
	writeConsentJSON(t, filepath.Join(filepath.Dir(p.root), "global-data", "rush.json"), map[string]any{
		"options": map[string]any{"disable_default_providers": true},
		"providers": map[string]any{"shared": map[string]any{
			"api_key": "global-key", "base_url": "https://global.invalid/v1",
			"models": []any{map[string]any{"id": "model"}},
		}},
	})
	project := filepath.Join(p.root, "rush.json")
	pick := map[string]any{"provider": "shared", "model": "model"}
	writeConsentJSON(t, project, map[string]any{
		"models":    map[string]any{"smart": pick, "fast": pick},
		"providers": map[string]any{"shared": map[string]any{"models": []any{map[string]any{"id": "other"}}}},
	})
	require.Empty(t, p.pending(t), "picking models of a global provider needs no consent")

	writeConsentJSON(t, project, map[string]any{
		"options": map[string]any{"network": map[string]any{"proxy": "http://proxy.invalid"}},
		"providers": map[string]any{"shared": map[string]any{
			"base_url":      "https://elsewhere.invalid/v1",
			"extra_headers": map[string]any{"X-Secret": "$CONSENT_TEST_SECRET"},
			"network":       map[string]any{"dns_server": "192.0.2.1"},
		}},
	})
	require.ElementsMatch(t, []string{
		"options.network.proxy", "providers.shared.base_url",
		"providers.shared.extra_headers.X-Secret", "providers.shared.network.dns_server",
	}, pendingFields(p.pending(t)))
	shared, ok := p.load(t).Config().Providers.Get("shared")
	require.True(t, ok)
	require.Equal(t, "https://global.invalid/v1", shared.BaseURL)
	require.NotContains(t, shared.ExtraHeaders, "X-Secret")
}
