package cfgstore_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/PHPCraftdream/rush/internal/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestPreferredModelScopeSurvivesGlobalWriteAndReload checks that global writes and recent-history persistence preserve workspace authority.
// Revert-check: returning false after successful reload makes the post-reload fallback overwrite the workspace model.
func TestPreferredModelScopeSurvivesGlobalWriteAndReload(t *testing.T) {
	p := newConsentProject(t)
	globalPath := filepath.Join(filepath.Dir(p.root), "global-data", "rush.json")
	historyModel := config.SelectedModel{Provider: "custom", Model: "history-model"}
	writeConsentJSON(t, globalPath, map[string]any{
		"options": map[string]any{"disable_default_providers": true},
		"providers": map[string]any{"custom": map[string]any{
			"api_key": "key", "base_url": "https://example.invalid/v1",
			"models": []any{
				map[string]any{"id": "global-model"},
				map[string]any{"id": "workspace-model"},
				map[string]any{"id": "history-model"},
			},
		}},
		"models": map[string]any{"smart": map[string]any{"provider": "custom", "model": "history-model"}},
		"recent_models": map[string]any{"smart": []any{
			map[string]any{"provider": historyModel.Provider, "model": historyModel.Model},
		}},
	})
	// The workspace slot is seeded on disk: UpdatePreferredModel would also record
	// recent history at its scope.
	writeConsentJSON(t, filepath.Join(p.dataDir, "rush.json"), map[string]any{
		"options": map[string]any{"disable_default_providers": true},
		"models":  map[string]any{"smart": map[string]any{"provider": "custom", "model": "workspace-model"}},
	})
	store := p.load(t)
	workspaceModel := config.SelectedModel{Provider: "custom", Model: "workspace-model"}
	globalModel := config.SelectedModel{Provider: "custom", Model: "global-model"}
	assertModel := func(got, want config.SelectedModel) {
		t.Helper()
		require.Equal(t, want.Provider, got.Provider)
		require.Equal(t, want.Model, got.Model)
	}
	assertHistory := func(got []config.SelectedModel, want ...config.SelectedModel) {
		t.Helper()
		require.Len(t, got, len(want))
		for i := range want {
			assertModel(got[i], want[i])
		}
	}
	assertWorkspace := func() {
		t.Helper()
		assertModel(store.Config().Models[config.SelectedModelTypeSmart], workspaceModel)
		own, err := store.ReadAllModelsAtScope(config.ScopeWorkspace)
		require.NoError(t, err)
		require.NotNil(t, own[config.SelectedModelTypeSmart], "the workspace scope has its own model")
		assertModel(*own[config.SelectedModelTypeSmart], workspaceModel)
	}
	readGlobalDisk := func() (config.SelectedModel, []config.SelectedModel) {
		t.Helper()
		data, err := os.ReadFile(globalPath)
		require.NoError(t, err)
		var doc struct {
			Models       map[config.SelectedModelType]config.SelectedModel   `json:"models"`
			RecentModels map[config.SelectedModelType][]config.SelectedModel `json:"recent_models"`
		}
		require.NoError(t, json.Unmarshal(data, &doc))
		return doc.Models[config.SelectedModelTypeSmart], doc.RecentModels[config.SelectedModelTypeSmart]
	}

	assertWorkspace()
	assertHistory(store.Config().RecentModels[config.SelectedModelTypeSmart], historyModel)
	// First global write changes global history; it must not change the effective workspace selection.
	require.NoError(t, store.UpdatePreferredModel(config.ScopeGlobal, config.SelectedModelTypeSmart, globalModel))
	assertWorkspace()
	globalHistory := []config.SelectedModel{globalModel, historyModel}
	assertHistory(store.Config().RecentModels[config.SelectedModelTypeSmart], globalHistory...)
	diskModel, diskHistory := readGlobalDisk()
	assertModel(diskModel, globalModel)
	assertHistory(diskHistory, globalHistory...)

	require.NoError(t, store.ReloadFromDisk(t.Context()))
	assertWorkspace()
	assertHistory(store.Config().RecentModels[config.SelectedModelTypeSmart], globalHistory...)
	// Repeating the write leaves global recent history unchanged and preserves workspace authority.
	require.NoError(t, store.UpdatePreferredModel(config.ScopeGlobal, config.SelectedModelTypeSmart, globalModel))
	assertWorkspace()
	assertHistory(store.Config().RecentModels[config.SelectedModelTypeSmart], globalHistory...)
	diskModel, diskHistory = readGlobalDisk()
	assertModel(diskModel, globalModel)
	assertHistory(diskHistory, globalHistory...)

	require.NoError(t, store.ReloadFromDisk(t.Context()))
	assertWorkspace()
	assertHistory(store.Config().RecentModels[config.SelectedModelTypeSmart], globalHistory...)
}

// Breaking mutation: suppressing the auto-reload error lets the global fallback replace workspace model B.
func TestPreferredModelReloadFailurePreservesEffectiveWorkspaceModel(t *testing.T) {
	p := newConsentProject(t)
	globalPath := filepath.Join(filepath.Dir(p.root), "global-data", "rush.json")
	workspacePath := filepath.Join(p.dataDir, "rush.json")
	writeConsentJSON(t, filepath.Join(p.root, "rush.json"), map[string]any{
		"options": map[string]any{"disable_default_providers": true},
	})
	writeConsentJSON(t, globalPath, map[string]any{
		"options": map[string]any{"disable_default_providers": true},
		"providers": map[string]any{"custom": map[string]any{
			"api_key": "key", "base_url": "https://example.invalid/v1",
			"models": []any{map[string]any{"id": "global-model"}, map[string]any{"id": "workspace-model"}},
		}},
		"models": map[string]any{"smart": map[string]any{
			"provider": "custom", "model": "global-model", "reasoning_effort": "high",
		}},
		"recent_models": map[string]any{"smart": []any{
			map[string]any{"provider": "custom", "model": "global-model"},
		}},
	})
	writeConsentJSON(t, workspacePath, map[string]any{
		"options": map[string]any{"disable_default_providers": true},
		"models":  map[string]any{"smart": map[string]any{"provider": "custom", "model": "workspace-model"}},
	})
	store := p.load(t)
	workspaceModel := config.SelectedModel{Provider: "custom", Model: "workspace-model"}
	require.Equal(t, workspaceModel.Provider, store.Config().Models[config.SelectedModelTypeSmart].Provider)
	require.Equal(t, workspaceModel.Model, store.Config().Models[config.SelectedModelTypeSmart].Model)
	writeConsentJSON(t, workspacePath, map[string]any{
		"options":         map[string]any{"disable_default_providers": true},
		"models":          map[string]any{"smart": map[string]any{"provider": "custom", "model": "workspace-model"}},
		"context_windows": map[string]any{"custom/workspace-model": "bad"},
	})
	err := store.UpdatePreferredModel(config.ScopeGlobal, config.SelectedModelTypeSmart, config.SelectedModel{
		Provider: "custom", Model: "global-model", ReasoningEffort: "low",
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "failed to reload in-memory state")
	// The write was committed even though the invalid workspace document prevented applying it.
	data, readErr := os.ReadFile(globalPath)
	require.NoError(t, readErr)
	var saved struct {
		Models map[config.SelectedModelType]config.SelectedModel `json:"models"`
	}
	require.NoError(t, json.Unmarshal(data, &saved))
	require.Equal(t, "low", saved.Models[config.SelectedModelTypeSmart].ReasoningEffort)
	require.Equal(t, workspaceModel.Provider, store.Config().Models[config.SelectedModelTypeSmart].Provider)
	require.Equal(t, workspaceModel.Model, store.Config().Models[config.SelectedModelTypeSmart].Model)
	writeConsentJSON(t, workspacePath, map[string]any{
		"options": map[string]any{"disable_default_providers": true},
		"models":  map[string]any{"smart": map[string]any{"provider": "custom", "model": "workspace-model"}},
	})
	require.NoError(t, store.ReloadFromDisk(t.Context()))
	require.Equal(t, workspaceModel.Provider, store.Config().Models[config.SelectedModelTypeSmart].Provider)
	require.Equal(t, workspaceModel.Model, store.Config().Models[config.SelectedModelTypeSmart].Model)
}

// Breaking mutation: reading merged history instead of the target document copies global entries into workspace history.
func TestRecentModelWritesStayInTheirScope(t *testing.T) {
	p := newConsentProject(t)
	globalPath := filepath.Join(filepath.Dir(p.root), "global-data", "rush.json")
	workspacePath := filepath.Join(p.dataDir, "rush.json")
	writeConsentJSON(t, filepath.Join(p.root, "rush.json"), map[string]any{
		"options": map[string]any{"disable_default_providers": true},
	})
	globalModel := config.SelectedModel{Provider: "custom", Model: "global-model"}
	workspaceModel := config.SelectedModel{Provider: "custom", Model: "workspace-model"}
	writeConsentJSON(t, globalPath, map[string]any{
		"options": map[string]any{"disable_default_providers": true},
		"providers": map[string]any{"custom": map[string]any{
			"api_key": "key", "base_url": "https://example.invalid/v1",
			"models": []any{map[string]any{"id": globalModel.Model}, map[string]any{"id": workspaceModel.Model}},
		}},
		"recent_models": map[string]any{"smart": []any{
			map[string]any{"provider": globalModel.Provider, "model": globalModel.Model},
		}},
	})
	writeConsentJSON(t, workspacePath, map[string]any{
		"options": map[string]any{"disable_default_providers": true},
	})
	store := p.load(t)
	readHistory := func(path string) []config.SelectedModel {
		t.Helper()
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		var doc struct {
			RecentModels map[config.SelectedModelType][]config.SelectedModel `json:"recent_models"`
		}
		require.NoError(t, json.Unmarshal(data, &doc))
		return doc.RecentModels[config.SelectedModelTypeSmart]
	}
	require.NoError(t, store.RecordRecentModel(config.ScopeWorkspace, config.SelectedModelTypeSmart, workspaceModel))
	assert.Equal(t, []config.SelectedModel{globalModel}, readHistory(globalPath))
	assert.Equal(t, []config.SelectedModel{workspaceModel}, readHistory(workspacePath))
	require.NoError(t, store.ReloadFromDisk(t.Context()))
	merged := store.Config().RecentModels[config.SelectedModelTypeSmart]
	require.Len(t, merged, 2)
	assert.ElementsMatch(t, []config.SelectedModel{globalModel, workspaceModel}, merged)
	require.NoError(t, store.RemoveRecentModel(config.ScopeWorkspace, config.SelectedModelTypeSmart, workspaceModel))
	assert.Equal(t, []config.SelectedModel{globalModel}, readHistory(globalPath))
	assert.Empty(t, readHistory(workspacePath))
	require.NoError(t, store.ReloadFromDisk(t.Context()))
	assert.Equal(t, []config.SelectedModel{globalModel}, store.Config().RecentModels[config.SelectedModelTypeSmart])
}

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
	// A migrated rush.ktav would shadow the rush.json the tests rewrite.
	t.Cleanup(config.SetKtavAutoMigrateForTest(false))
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

// Fails if loadOnce in load.go drops the screenConfig call, or stops
// tolerating the provider setup error: the project's only provider is withheld.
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

	require.NoError(t, config.ApproveProjectCommands(p.root, p.dataDir, p.pending(t)))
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
// field under the consent gate, or if reload.go stops tolerating the provider
// setup error.
func TestReloadUnderConsentKeepsNewRemoteServerOut(t *testing.T) {
	p := newConsentProject(t)
	store := p.load(t)

	writeConsentJSON(t, filepath.Join(p.root, ".mcp.json"), map[string]any{"mcpServers": map[string]any{
		"added": map[string]any{"type": "http", "url": "https://example.invalid/added"},
	}})
	require.NoError(t, store.ReloadFromDisk(t.Context()))
	require.NotContains(t, store.Config().MCP, "added")
}

// Fails if ApproveMCPEntry in config_trust.go drops the persistConsent call.
func TestOperatorMCPWriteStaysApproved(t *testing.T) {
	p := newConsentProject(t)
	require.NoError(t, config.ApproveProjectCommands(p.root, p.dataDir, p.pending(t)))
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

// lockSettings sets the settings lock in the settings file at path.
func lockSettings(t *testing.T, path, password string) {
	t.Helper()
	t.Cleanup(config.SetSettingsPasswordIterationsForTest(1000))
	config.SetProcessPassword("")
	t.Cleanup(func() { config.SetProcessPassword("") })
	doc := map[string]any{}
	if data, err := os.ReadFile(path); err == nil {
		require.NoError(t, json.Unmarshal(data, &doc))
	}
	doc["sync_rev"] = config.HashPassword(password)
	writeConsentJSON(t, path, doc)
}

// Fails if approveCommands in consent.go drops the CheckGrantAllowed call; the
// data directory case also fails if CheckGrantPassword ignores workspacePath.
func TestConsentUnderSettingsLockNeedsPassword(t *testing.T) {
	for _, scope := range []string{"global", "data directory"} {
		t.Run(scope, func(t *testing.T) {
			p := newConsentProject(t)
			lockFile := filepath.Join(filepath.Dir(p.root), "global-data", "rush.json")
			if scope == "data directory" {
				p.dataDir = filepath.Join(filepath.Dir(p.root), "state")
				lockFile = filepath.Join(p.dataDir, "rush.json")
			}
			lockSettings(t, lockFile, "pw")
			pending := p.pending(t)

			err := config.ApproveProjectCommands(p.root, p.dataDir, pending)
			require.ErrorIs(t, err, config.ErrSettingsLocked)
			require.ErrorContains(t, err, "--password")
			config.SetProcessPassword("wrong")
			require.ErrorIs(t, config.ApproveProjectCommands(p.root, p.dataDir, pending), config.ErrWrongPassword)
			require.Len(t, p.pending(t), len(pending))
			require.ErrorContains(t, config.CheckProjectConsent(p.root, p.dataDir, nil), "rush trust --password")

			config.SetProcessPassword("pw")
			require.NoError(t, config.ApproveProjectCommands(p.root, p.dataDir, pending))
			require.Empty(t, p.pending(t))
		})
	}
}

// Fails if approveCommands drops the gate (the web UI half) or if
// approveMCPFields in store_mcp_transaction.go drops the GuardWrite check (the
// refused field edit half).
func TestMCPWritesUnderSettingsLockGrantNothing(t *testing.T) {
	p := newConsentProject(t)
	workspace := filepath.Join(p.dataDir, "rush.json")
	server := func(command string) map[string]any {
		return map[string]any{"mcp": map[string]any{"ws": map[string]any{"type": "stdio", "command": command}}}
	}
	writeConsentJSON(t, workspace, server("first"))
	require.NoError(t, config.ApproveProjectCommands(p.root, p.dataDir, p.pending(t)))
	lockSettings(t, filepath.Join(filepath.Dir(p.root), "global-data", "rush.json"), "pw")
	store := p.load(t)

	require.Error(t, store.PersistMCPFields(config.ScopeWorkspace, "ws", map[string]any{"command": "edited"}))
	saved, err := os.ReadFile(workspace)
	require.NoError(t, err)
	writeConsentJSON(t, workspace, server("edited"))
	// The lock may refuse the direct edit outright; either way it does not run.
	if err := store.ReloadFromDisk(t.Context()); err != nil {
		require.ErrorContains(t, err, "settings are locked")
	}
	require.Equal(t, "first", store.Config().MCP["ws"].Command)
	require.NoError(t, os.WriteFile(workspace, saved, 0o600))

	// The trusted web UI may write under the lock, but records no consent.
	_, err = store.PersistMCPConfigResultWithAuthority(config.ScopeWorkspace, "ui",
		config.MCPConfig{Type: config.MCPStdio, Command: "ui-server"}, config.SettingsAuthorityTrustedUI)
	require.NoError(t, err)
	require.Contains(t, pendingFields(p.pending(t)), "mcp.ui")
}

// Fails if RevokeProjectCommands in consent.go drops the delete call; the
// other project's half fails if it clears record.Projects instead.
func TestRevokeWithholdsOnlyThisProject(t *testing.T) {
	p := newConsentProject(t)
	other := consentProject{root: filepath.Join(filepath.Dir(p.root), "other")}
	other.dataDir = filepath.Join(other.root, ".rush")
	other.writeConfig(t, "echo other")

	removed, err := config.RevokeProjectCommands(p.root, p.dataDir)
	require.NoError(t, err)
	require.Zero(t, removed, "nothing was approved")

	all := len(p.pending(t))
	require.NoError(t, config.ApproveProjectCommands(p.root, p.dataDir, p.pending(t)))
	require.NoError(t, config.ApproveProjectCommands(other.root, other.dataDir, other.pending(t)))

	removed, err = config.RevokeProjectCommands(p.root, p.dataDir)
	require.NoError(t, err)
	require.Equal(t, all, removed)
	require.Len(t, p.pending(t), all)
	require.Empty(t, p.load(t).Config().Hooks["PreToolUse"])
	require.Empty(t, other.pending(t))
}

// Fails if RevokeProjectCommands drops the CheckGrantPassword call.
func TestRevokeUnderSettingsLockNeedsPassword(t *testing.T) {
	p := newConsentProject(t)
	require.NoError(t, config.ApproveProjectCommands(p.root, p.dataDir, p.pending(t)))
	lockSettings(t, filepath.Join(filepath.Dir(p.root), "global-data", "rush.json"), "pw")

	_, err := config.RevokeProjectCommands(p.root, p.dataDir)
	require.ErrorIs(t, err, config.ErrSettingsLocked)
	require.ErrorContains(t, err, "--password")
	config.SetProcessPassword("wrong")
	_, err = config.RevokeProjectCommands(p.root, p.dataDir)
	require.ErrorIs(t, err, config.ErrWrongPassword)
	require.Empty(t, p.pending(t))

	config.SetProcessPassword("pw")
	removed, err := config.RevokeProjectCommands(p.root, p.dataDir)
	require.NoError(t, err)
	require.Positive(t, removed)
	require.NotEmpty(t, p.pending(t))
}

// Fails if updateConsentRecord ignores the readConsentRecord error.
func TestRevokeLeavesDamagedRecordAlone(t *testing.T) {
	p := newConsentProject(t)
	record := filepath.Join(filepath.Dir(p.root), "global-data", "project-consent.json")
	require.NoError(t, os.MkdirAll(filepath.Dir(record), 0o700))
	require.NoError(t, os.WriteFile(record, []byte("{damaged"), 0o600))

	_, err := config.RevokeProjectCommands(p.root, p.dataDir)
	require.ErrorContains(t, err, "project-consent.json")
	data, err := os.ReadFile(record)
	require.NoError(t, err)
	require.Equal(t, "{damaged", string(data))
}

// encoding/json matches "\u017f" to "s", so the screen must too. Each pending
// field fails if the named function in config_trust.go goes back to ToLower.
func TestConsentMatchesFoldedKeysLikeDecoder(t *testing.T) {
	p := newConsentProject(t)
	global := filepath.Join(filepath.Dir(p.root), "global-data", "rush.json")
	writeConsentJSON(t, global, map[string]any{
		"options": map[string]any{"disable_default_providers": true},
		"providers": map[string]any{"shared": map[string]any{
			"api_key": "global-key", "base_url": "https://global.invalid/v1",
			"models": []any{map[string]any{"id": "model"}},
		}},
	})
	project := filepath.Join(p.root, "rush.json")
	external := filepath.Join(p.root, ".mcp.json")
	local := map[string]any{"type": "stdio", "command": "project-server"}
	remote := map[string]any{"type": "http", "url": "https://example.invalid/mcp"}
	writeConsentJSON(t, project, map[string]any{"mcp": map[string]any{"local": local}})
	writeConsentJSON(t, external, map[string]any{"mcpServers": map[string]any{"external": remote}})
	require.NoError(t, config.ApproveProjectCommands(p.root, p.dataDir, p.pending(t)))
	require.Empty(t, p.pending(t))

	local["arg\u017f"] = []any{"--other"}                   // isProcessField
	remote["header\u017f"] = map[string]any{"X-Extra": "1"} // isProcessField
	writeConsentJSON(t, project, map[string]any{
		"mcp": map[string]any{"local": local},
		// isSubstitution, top name.
		"hook\u017f": map[string]any{"PreToolUse": []any{map[string]any{"command": "echo hook"}}},
		// redirectsSecret.
		"providers": map[string]any{"shared": map[string]any{"ba\u017fe_url": "https://elsewhere.invalid/v1"}},
		"options": map[string]any{
			// isSubstitution, option name.
			"context_path\u017f": []any{"$(echo path)"},
		},
	})
	writeConsentJSON(t, external, map[string]any{"mcpServers": map[string]any{"external": remote}})

	require.ElementsMatch(t, []string{
		"mcp.local", "mcpServers.external", "hook\u017f.PreToolUse.[].command",
		"providers.shared.ba\u017fe_url", "options.context_path\u017f.[]",
	}, pendingFields(p.pending(t)))

	cfg := p.load(t).Config()
	require.Empty(t, cfg.Hooks["PreToolUse"])
	require.NotContains(t, cfg.MCP, "local")
	require.NotContains(t, cfg.MCP, "external")
	require.NotContains(t, cfg.Options.ContextPaths, "$(echo path)")
	shared, ok := cfg.Providers.Get("shared")
	require.True(t, ok)
	require.Equal(t, "https://global.invalid/v1", shared.BaseURL)
}

func TestWorktreeCopyNeedsProjectConsent(t *testing.T) {
	// Breaking change: copy patterns must use the same list trust semantics as worktree hooks.
	p := newConsentProject(t)
	writeConsentJSON(t, filepath.Join(p.root, "rush.json"), map[string]any{
		"options": map[string]any{"worktree": map[string]any{"copy": []any{".env.local", "certs/*.pem"}}},
	})
	err := config.CheckProjectConsent(p.root, p.dataDir, func(command config.ProjectCommand) bool {
		return strings.EqualFold(command.Field, "options.worktree.copy")
	})
	var pending *config.ProjectConsentError
	require.ErrorAs(t, err, &pending)
	require.ElementsMatch(t, []string{"options.worktree.copy", "options.worktree.copy"}, pendingFields(pending.Commands))
}

// Fails if IsWorktreeHookCommand in init.go goes back to ToLower: the commit
// flow would not ask about the withheld hook.
func TestFoldedWorktreeHookNeedsConsent(t *testing.T) {
	p := newConsentProject(t)
	writeConsentJSON(t, filepath.Join(p.root, "rush.json"), map[string]any{
		"option\u017f": map[string]any{"worktree": map[string]any{
			"before_commit": []any{map[string]any{"cmd": []any{"make"}}},
		}},
	})
	err := config.CheckProjectConsent(p.root, p.dataDir, config.IsWorktreeHookCommand)
	require.ErrorContains(t, err, "before_commit")
}

// Display only, no lock logic: what rush trust shows for two unapproved MCP
// servers — nonsecret literals visible, secrets and URL credentials masked.
func TestConsentDisplayShowsEnvValuesAndMasksSecrets(t *testing.T) {
	p := newConsentProject(t)
	writeConsentJSON(t, filepath.Join(p.root, "rush.json"), map[string]any{
		"options": map[string]any{"disable_default_providers": true},
		"mcp": map[string]any{
			"runner": map[string]any{
				"type": "stdio", "command": "run",
				"args": []any{"--token", "hushhushsecret", "--mode", "fast"},
				"env": map[string]any{
					"API_KEY":      "supersecretvalue",
					"API_KEY_REF":  "$VAULT_KEY",
					"DSN":          "postgres://alice:hush456@db.invalid/app",
					"MIXED_SECRET": "pre$fix",
					"NODE_OPTIONS": "--require ./x.js",
					"PATH":         "./bin",
					"SHORT_TOKEN":  "ab",
					"SUBST":        "`cat keyfile`",
					"WITH_DOLLAR":  "literal $ 100",
				},
			},
			"remote": map[string]any{
				"type":    "http",
				"url":     "https://alice:sesame123@example.invalid/mcp?token=q9w8e7",
				"headers": map[string]any{"Authorization": "Bearer tok-abcdef", "X-Home": "$HOME", "X-Mode": "fast"},
			},
		},
	})
	text := config.ListProjectCommands(p.pending(t))
	// All nonsecret literals shown ($ included, DSN credentials masked);
	// secret values fully masked even with $ or a substitution inside, pure
	// refs and substitutions visible unexpanded.
	require.Contains(t, text, "env={API_KEY=****, API_KEY_REF=$VAULT_KEY, DSN=postgres://****:****@db.invalid/app, MIXED_SECRET=****, NODE_OPTIONS=--require ./x.js, PATH=./bin, SHORT_TOKEN=****, SUBST=`cat keyfile`, WITH_DOLLAR=literal $ 100}")
	require.NotContains(t, text, "supersecretvalue")
	require.Contains(t, text, `args=["--token" "****" "--mode" "fast"]`)
	require.NotContains(t, text, "hushhushsecret")
	require.Contains(t, text, "url=https://****:****@example.invalid/mcp?token=****")
	require.NotContains(t, text, "sesame123")
	require.Contains(t, text, "headers={Authorization=****, X-Home=$HOME, X-Mode=fast}")
	require.NotContains(t, text, "tok-abcdef")
	require.NotContains(t, text, "hush456")
}

// Display only: nested MCP env, header and arg values that mix literal
// secrets with command substitutions show the substitution as written and
// never the secret literal, in any listed row.
func TestConsentNestedSubstitutionsMaskSecrets(t *testing.T) {
	p := newConsentProject(t)
	writeConsentJSON(t, filepath.Join(p.root, "rush.json"), map[string]any{
		"options": map[string]any{"disable_default_providers": true},
		"mcp": map[string]any{"nested": map[string]any{
			"type":    "stdio",
			"command": "server",
			"env":     map[string]any{"API_TOKEN": "env-private$(echo envcmd)"},
			"headers": map[string]any{"Authorization": "header-private$(echo headcmd)"},
			"args":    []any{"--token", "arg-private$(echo argcmd)"},
		}},
	})

	text := config.ListProjectCommands(p.pending(t))
	require.Contains(t, text, "env={API_TOKEN=$(echo envcmd)}")
	require.Contains(t, text, "headers={Authorization=$(echo headcmd)}")
	require.Contains(t, text, `args=["--token" "$(echo argcmd)"]`)
	for _, secret := range []string{"env-private", "header-private", "arg-private"} {
		for _, row := range strings.Split(text, "\n") {
			require.NotContains(t, row, secret)
		}
	}
}

// consentRecordPath is the shared consent ledger for a consentProject.
func consentRecordPath(p consentProject) string {
	return filepath.Join(filepath.Dir(p.root), "global-data", "project-consent.json")
}

// readConsentLedger decodes the ledger with encoding/json for direct checks.
func readConsentLedger(t *testing.T, path string) map[string]json.RawMessage {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	doc := map[string]json.RawMessage{}
	require.NoError(t, json.Unmarshal(data, &doc))
	return doc
}

// ledgerEpochs decodes the ledger's epochs map.
func ledgerEpochs(t *testing.T, doc map[string]json.RawMessage) map[string]uint64 {
	t.Helper()
	epochs := map[string]uint64{}
	if raw, ok := doc["epochs"]; ok {
		require.NoError(t, json.Unmarshal(raw, &epochs))
	}
	return epochs
}

// ledgerProjects decodes the ledger's grants by project.
func ledgerProjects(t *testing.T, doc map[string]json.RawMessage) map[string][]string {
	t.Helper()
	projects := map[string][]string{}
	if raw, ok := doc["projects"]; ok {
		require.NoError(t, json.Unmarshal(raw, &projects))
	}
	return projects
}

// consentKeyFor finds the ledger's key for root: the canonical folded path.
func consentKeyFor(t *testing.T, projects map[string][]string, root string) string {
	t.Helper()
	resolved, err := filepath.EvalSymlinks(root)
	require.NoError(t, err)
	for key := range projects {
		if strings.EqualFold(key, resolved) {
			return key
		}
	}
	t.Fatalf("no consent record key for %s in %v", root, projects)
	return ""
}

// stripLedgerEpochs rewrites the ledger without its epochs map, as a legacy
// pre-epoch record written by an older rush would look.
func stripLedgerEpochs(t *testing.T, path string) {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	doc := map[string]json.RawMessage{}
	require.NoError(t, json.Unmarshal(data, &doc))
	require.Contains(t, doc, "epochs", "the fixture should have epochs first")
	delete(doc, "epochs")
	legacy, err := json.Marshal(doc)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, legacy, 0o600))
}

// A pre-epoch legacy record (no epochs map) still grants: strict Load keeps
// the approved commands, and the first revoke after it writes epoch 1 while
// leaving the grants row removed.
func TestConsentLegacyRecordWithoutEpochsStillGrants(t *testing.T) {
	p := newConsentProject(t)
	pending := p.pending(t)
	require.NoError(t, config.ApproveProjectCommands(p.root, p.dataDir, pending))
	record := consentRecordPath(p)
	doc := readConsentLedger(t, record)
	require.NotEmpty(t, ledgerProjects(t, doc))

	stripLedgerEpochs(t, record)

	// Strict Load (consent required) respects the legacy grants.
	store := p.load(t)
	require.Len(t, store.Config().Hooks["PreToolUse"], 1)
	require.Contains(t, store.Config().MCP, "local")
	require.Contains(t, store.Config().MCP, "external")
	require.Empty(t, p.pending(t))

	removed, err := config.RevokeProjectCommands(p.root, p.dataDir)
	require.NoError(t, err)
	require.Len(t, pending, removed)

	doc = readConsentLedger(t, record)
	epochs := ledgerEpochs(t, doc)
	require.Len(t, epochs, 1, "the first revoke writes exactly one epoch entry")
	for _, epoch := range epochs {
		require.Equal(t, uint64(1), epoch)
	}
	require.Empty(t, ledgerProjects(t, doc))
	require.NotEmpty(t, p.pending(t))
	require.Empty(t, p.load(t).Config().Hooks["PreToolUse"])
}

// Concurrent mixed grants and revokes each bump the project's epoch exactly
// once per locked write, and the other project's grants and epoch stay
// untouched; one final revoke after the mixed phase bumps the epoch again.
func TestConsentConcurrentGrantsAndRevokesBumpEpochOnceEach(t *testing.T) {
	p := newConsentProject(t)
	other := consentProject{root: filepath.Join(filepath.Dir(p.root), "other")}
	other.dataDir = filepath.Join(other.root, ".rush")
	other.writeConfig(t, "echo other")
	pending := p.pending(t)
	require.NoError(t, config.ApproveProjectCommands(p.root, p.dataDir, pending))
	require.NoError(t, config.ApproveProjectCommands(other.root, other.dataDir, other.pending(t)))

	record := consentRecordPath(p)
	doc := readConsentLedger(t, record)
	key := consentKeyFor(t, ledgerProjects(t, doc), p.root)
	otherKey := consentKeyFor(t, ledgerProjects(t, doc), other.root)
	otherGrants := ledgerProjects(t, doc)[otherKey]

	// Grants and revokes overlap: five goroutines alternate approving the
	// precomputed pending set and revoking, all released by a shared barrier
	// so the locked writes genuinely interleave. Every locked write bumps
	// the project's epoch exactly once, so five goroutines add five bumps.
	barrier := make(chan struct{})
	errs := make(chan error, 5)
	var wg sync.WaitGroup
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func(grant bool) {
			defer wg.Done()
			<-barrier
			if grant {
				errs <- config.ApproveProjectCommands(p.root, p.dataDir, pending)
				return
			}
			_, err := config.RevokeProjectCommands(p.root, p.dataDir)
			errs <- err
		}(i%2 == 1)
	}
	close(barrier)
	wg.Wait()
	close(errs)
	for err := range errs {
		assert.NoError(t, err)
	}

	doc = readConsentLedger(t, record)
	epochs := ledgerEpochs(t, doc)
	require.Equal(t, uint64(6), epochs[key], "the initial grant plus five mixed writes bump the epoch once each")
	require.Equal(t, uint64(1), epochs[otherKey])
	require.Equal(t, otherGrants, ledgerProjects(t, doc)[otherKey], "the other row is preserved")

	// The interleaving may leave the grants empty or nonempty; exactly one
	// final revoke after the mixed phase bumps the epoch to 7 either way.
	_, err := config.RevokeProjectCommands(p.root, p.dataDir)
	require.NoError(t, err)
	doc = readConsentLedger(t, record)
	epochs = ledgerEpochs(t, doc)
	require.Equal(t, uint64(7), epochs[key], "the final revoke bumps the epoch to 7")
	require.Len(t, p.pending(t), len(pending))
}

// A present but empty or whitespace-only config file must load exactly like
// an empty one: the blank bytes must never reach the hook-consent tag
// decoder or the JSON merge, while the raw fingerprint and document
// registration keep recording the file. Regression coverage for the blank
// guards ahead of the consent tagger in the candidate assembly: the
// discovery path (tagHookConsentDocuments via the decoded-document
// normalization in loadConfigCandidateStableForWorkingDir) and the
// workspace path (mergeWorkspace's tag of the workspace document).
func TestBlankConfigFilesLoadLikeEmptyFiles(t *testing.T) {
	for _, tc := range []struct {
		site, name, blank string
	}{
		{"discovery", "empty", ""},
		{"discovery", "whitespace", " \n\t "},
		{"workspace", "empty", ""},
		{"workspace", "whitespace", " \n\t "},
	} {
		t.Run(tc.site+"/"+tc.name, func(t *testing.T) {
			p := newConsentProject(t)
			blankPath := filepath.Join(p.root, "rush.json")
			otherPath := filepath.Join(p.dataDir, "rush.json")
			if tc.site == "workspace" {
				blankPath, otherPath = otherPath, blankPath
			}
			// The offline custom provider lives in the GLOBAL config, not in
			// a project/workspace document: a strict consent screen withholds
			// a project provider's base_url unless approved, which would
			// defeat the load-succeeds assertion.
			writeConsentJSON(t, filepath.Join(filepath.Dir(p.root), "global-data", "rush.json"), map[string]any{
				"options":   map[string]any{"disable_default_providers": true},
				"providers": map[string]any{"custom": map[string]any{"api_key": "key", "base_url": "https://example.invalid/v1", "models": []any{map[string]any{"id": "model"}}}},
			})
			require.NoError(t, os.MkdirAll(filepath.Dir(blankPath), 0o700))
			require.NoError(t, os.MkdirAll(filepath.Dir(otherPath), 0o700))
			require.NoError(t, os.WriteFile(blankPath, []byte(tc.blank), 0o600))
			writeConsentJSON(t, otherPath, map[string]any{})

			store, err := config.Load(p.root, p.dataDir, false)
			require.NoError(t, err, "a present blank config file must load like an empty one")
			_, err = config.PendingProjectCommands(p.root, p.dataDir)
			require.NoError(t, err, "the consent preflight must accept it as well")
			provider, ok := store.Config().Providers.Get("custom")
			require.True(t, ok, "the offline custom provider from the global config must be configured")
			require.Equal(t, "https://example.invalid/v1", provider.BaseURL)
		})
	}
}
