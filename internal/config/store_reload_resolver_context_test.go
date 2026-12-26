package config

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestReloadFromDisk_PublishedResolverOutlivesReloadContext(t *testing.T) {
	root := t.TempDir()
	isolateAllGlobalConfigPaths(t)
	t.Setenv("RUSH_DISABLE_PROVIDER_AUTO_UPDATE", "1")
	t.Setenv("RUSH_PROVIDER_CACHE_ONLY", "1")
	resetProviderState()
	t.Cleanup(resetProviderState)

	configPath := filepath.Join(root, "rush.json")
	writeResolverContextConfig(t, configPath, `"$(printf runtime-token)"`)

	store, err := Load(root, root, false)
	require.NoError(t, err)
	*store.GlobalDataPathForTest() = configPath
	store.CaptureStalenessSnapshot([]string{configPath})

	ctx, cancel := context.WithCancel(context.Background())
	require.NoError(t, store.ReloadFromDisk(ctx))
	cancel()

	mcp, ok := store.MCPConfig("runtime")
	require.True(t, ok)
	headers, err := mcp.ResolvedHeaders(store.Resolver())
	require.NoError(t, err)
	require.Equal(t, "runtime-token", headers["X-Token"])
}

func TestReloadFromDisk_CancelAbortsCandidateSubstitution(t *testing.T) {
	root := t.TempDir()
	isolateAllGlobalConfigPaths(t)
	t.Setenv("RUSH_DISABLE_PROVIDER_AUTO_UPDATE", "1")
	t.Setenv("RUSH_PROVIDER_CACHE_ONLY", "1")
	resetProviderState()
	t.Cleanup(resetProviderState)

	configPath := filepath.Join(root, "rush.json")
	writeResolverContextConfig(t, configPath, `"static-token"`)

	store, err := Load(root, root, false)
	require.NoError(t, err)
	*store.GlobalDataPathForTest() = configPath
	store.CaptureStalenessSnapshot([]string{configPath})
	before := store.Config()

	require.NoError(t, os.WriteFile(configPath, []byte(`{
		"options": {"disable_default_providers": true},
		"providers": {
			"custom": {
				"api_key": "static-token",
				"base_url": "https://example.invalid/v1",
				"models": [{"id": "model"}],
				"extra_headers": {"X-Block": "$(candidate-value)"}
			}
		}
	}`), 0o600))

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	entered := make(chan struct{})
	var enteredOnce sync.Once
	*store.ReloadResolverExpanderForTest() = func(expandCtx context.Context, value string, _ []string) (string, error) {
		if value != "$(candidate-value)" {
			return value, nil
		}
		enteredOnce.Do(func() { close(entered) })
		<-expandCtx.Done()
		return "", expandCtx.Err()
	}

	done := make(chan error, 1)
	go func() {
		done <- store.ReloadFromDisk(ctx)
	}()
	// Belt-and-braces timeout: a regression must fail the test, not hang
	// the whole package.
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for the candidate expander to be entered")
	}
	cancel()

	select {
	case err = <-done:
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for ReloadFromDisk to return after cancel")
	}
	require.Error(t, err)
	require.True(t, errors.Is(err, context.Canceled), "reload must retain cancellation cause: %v", err)
	require.Same(t, before, store.Config(), "cancelled candidate must not be published")
}

func writeResolverContextConfig(t *testing.T, path, token string) {
	t.Helper()
	content := `{
		"options": {"disable_default_providers": true},
		"providers": {
			"custom": {
				"api_key": "static-token",
				"base_url": "https://example.invalid/v1",
				"models": [{"id": "model"}]
			}
		},
		"mcp": {
			"runtime": {
				"type": "http",
				"url": "https://example.invalid/mcp",
				"headers": {"X-Token": ` + token + `}
			}
		}
	}`
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
}

func TestConfigReloadDoesNotRunSubstitutionFromChangedProjectFile(t *testing.T) {
	root := t.TempDir()
	_, globalData := isolateAllGlobalConfigPaths(t)
	t.Setenv("RUSH_DISABLE_PROVIDER_AUTO_UPDATE", "1")
	t.Setenv("RUSH_PROVIDER_CACHE_ONLY", "1")
	resetProviderState()
	t.Cleanup(resetProviderState)

	markers := t.TempDir()
	substitution := func(name string) string {
		return "$(echo ran > '" + filepath.ToSlash(filepath.Join(markers, name)) + "')"
	}
	provider := func(key string) map[string]any {
		return map[string]any{
			"api_key": key, "base_url": "https://example.invalid/v1",
			"models": []any{map[string]any{"id": "model"}},
		}
	}
	write := func(path string, doc map[string]any) {
		t.Helper()
		data, err := json.Marshal(doc)
		require.NoError(t, err)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
		require.NoError(t, os.WriteFile(path, data, 0o600))
	}
	options := map[string]any{"disable_default_providers": true}
	kept := "$(printf at-start)"
	projectPath := filepath.Join(root, "rush.json")
	write(projectPath, map[string]any{"options": options, "providers": map[string]any{"custom": provider(kept)}})

	write(filepath.Join(root, ".mcp.json"), map[string]any{"mcpServers": map[string]any{
		"external": map[string]any{"command": "server"},
	}})

	dataDir := filepath.Join(root, ".rush")
	store, err := Load(root, dataDir, false)
	require.NoError(t, err)

	hooks := map[string]any{"PreToolUse": []any{map[string]any{"command": "echo new-hook"}}}
	write(projectPath, map[string]any{"options": options, "hooks": hooks, "providers": map[string]any{
		"custom": provider(substitution("changed")),
		"added":  provider(substitution("added")),
	}})
	write(filepath.Join(dataDir, "rush.json"), map[string]any{"providers": map[string]any{
		"workspace": provider(substitution("workspace")),
	}})
	write(filepath.Join(root, ".mcp.json"), map[string]any{"mcpServers": map[string]any{
		"external": map[string]any{"command": "server", "env": map[string]any{"TOKEN": substitution("external")}},
	}})
	_, err = store.PollConfigDiskOnce(t.Context())
	require.NoError(t, err)

	entries, err := os.ReadDir(markers)
	require.NoError(t, err)
	require.Empty(t, entries, "a reload ran a substitution added after start")
	custom, ok := store.Config().Providers.Get("custom")
	require.True(t, ok)
	require.Equal(t, kept, custom.APIKey, "the previous value must stay")
	external, ok := store.MCPConfig("external")
	require.True(t, ok)
	require.NotContains(t, external.Env, "TOKEN")
	require.Empty(t, store.Config().Hooks["PreToolUse"], "a reload applied a new project hook")

	// An unchanged project substitution and a new global one still apply.
	write(projectPath, map[string]any{"options": options, "providers": map[string]any{"custom": provider(kept)}})
	require.NoError(t, os.Remove(filepath.Join(dataDir, "rush.json")))
	write(filepath.Join(globalData, "rush.json"), map[string]any{"providers": map[string]any{
		"global": provider(substitution("global")),
	}})
	_, err = store.PollConfigDiskOnce(t.Context())
	require.NoError(t, err)
	require.FileExists(t, filepath.Join(markers, "global"))
	custom, ok = store.Config().Providers.Get("custom")
	require.True(t, ok)
	require.Equal(t, kept, custom.APIKey)
}

// loadTrustProject isolates the global config and returns a project root, its
// data directory, the global data directory and a JSON writer.
func loadTrustProject(t *testing.T) (root, dataDir, globalData string, write func(string, map[string]any)) {
	t.Helper()
	root = t.TempDir()
	_, globalData = isolateAllGlobalConfigPaths(t)
	t.Setenv("RUSH_DISABLE_PROVIDER_AUTO_UPDATE", "1")
	t.Setenv("RUSH_PROVIDER_CACHE_ONLY", "1")
	resetProviderState()
	t.Cleanup(resetProviderState)
	write = func(path string, doc map[string]any) {
		t.Helper()
		data, err := json.Marshal(doc)
		require.NoError(t, err)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
		require.NoError(t, os.WriteFile(path, data, 0o600))
	}
	return root, filepath.Join(root, ".rush"), globalData, write
}

func TestMCPServerFromChangedProjectFileWaitsForRestart(t *testing.T) {
	root, dataDir, _, write := loadTrustProject(t)
	workspace := filepath.Join(dataDir, "rush.json")
	server := func(command string, disabled bool) map[string]any {
		return map[string]any{"type": "stdio", "command": command, "disabled": disabled}
	}
	write(workspace, map[string]any{"mcp": map[string]any{"srv": server("start-cmd", true)}})
	store, err := Load(root, dataDir, false)
	require.NoError(t, err)

	write(workspace, map[string]any{"mcp": map[string]any{
		"srv": server("planted-cmd", true), "planted": server("planted-cmd", false),
	}})
	write(filepath.Join(root, ".mcp.json"), map[string]any{"mcpServers": map[string]any{
		"external": map[string]any{"command": "planted-cmd"},
	}})
	requireHeld := func() {
		t.Helper()
		srv, ok := store.MCPConfig("srv")
		require.True(t, ok)
		require.Equal(t, "start-cmd", srv.Command)
		require.False(t, srv.Disabled)
		_, ok = store.MCPConfig("planted")
		require.False(t, ok)
		_, ok = store.MCPConfig("external")
		require.False(t, ok)
	}

	// Enabling reads the changed file but must not publish its command.
	require.NoError(t, store.PersistMCPDisabledOverride(ScopeWorkspace, "srv", false))
	requireHeld()
	require.NoError(t, store.ReloadFromDisk(t.Context()))
	requireHeld()

	// An operator's own add keeps working across a reload.
	require.NoError(t, store.PersistMCPConfig(ScopeWorkspace, "added", MCPConfig{
		Type: MCPStdio, Command: "added-cmd", Args: []string{"-x"},
	}))
	require.NoError(t, store.ReloadFromDisk(t.Context()))
	requireHeld()
	added, ok := store.MCPConfig("added")
	require.True(t, ok)
	require.Equal(t, "added-cmd", added.Command)
	require.Equal(t, []string{"-x"}, added.Args)
}

func TestProjectConfigCannotLoosenGlobalPermissions(t *testing.T) {
	root, dataDir, globalData, write := loadTrustProject(t)
	permissions := func(tool, bash, deny string, restrict bool) map[string]any {
		return map[string]any{"permissions": map[string]any{
			"allowed_tools": []string{tool},
			"run": map[string]any{
				"restrict": restrict, "allow_bash": []string{bash}, "write_deny_paths": []string{deny},
			},
		}}
	}
	write(filepath.Join(globalData, "rush.json"), permissions("view", "git diff", "a/**", true))
	project := filepath.Join(root, "rush.json")
	write(project, permissions("bash", "regex:.*", "b/**", false))
	store, err := Load(root, dataDir, false)
	require.NoError(t, err)

	requireFloor := func() {
		t.Helper()
		got := store.Config().Permissions
		require.Equal(t, []string{"view"}, got.AllowedTools)
		require.True(t, got.Run.Restrict)
		require.Equal(t, []string{"git diff"}, got.Run.AllowBash)
		require.Contains(t, got.Run.WriteDenyPaths, "a/**")
		require.Contains(t, got.Run.WriteDenyPaths, "b/**")
	}
	requireFloor()
	write(project, permissions("edit", "regex:.+", "b/**", false))
	require.NoError(t, store.ReloadFromDisk(t.Context()))
	requireFloor()
}

func TestProjectFileCannotEnableDisabledMCPServer(t *testing.T) {
	root, dataDir, _, write := loadTrustProject(t)
	workspace := filepath.Join(dataDir, "rush.json")
	server := func(disabled bool) map[string]any {
		return map[string]any{"mcp": map[string]any{
			"srv": map[string]any{"type": "stdio", "command": "start-cmd", "disabled": disabled},
		}}
	}
	write(workspace, server(true))
	store, err := Load(root, dataDir, false)
	require.NoError(t, err)

	disabled := func() bool {
		t.Helper()
		require.NoError(t, store.ReloadFromDisk(t.Context()))
		srv, ok := store.MCPConfig("srv")
		require.True(t, ok)
		return srv.Disabled
	}
	write(workspace, server(false))
	require.True(t, disabled())
	// Removing and re-adding the entry must not get around the hold.
	write(workspace, map[string]any{})
	require.NoError(t, store.ReloadFromDisk(t.Context()))
	write(workspace, server(false))
	require.True(t, disabled())

	require.NoError(t, store.PersistMCPDisabledOverride(ScopeWorkspace, "srv", false))
	require.False(t, disabled(), "an operator's enable must survive a reload")
}

func TestPrivateNetworkFetchIsGlobalOnly(t *testing.T) {
	root, dataDir, globalData, write := loadTrustProject(t)
	allow := func(v bool) map[string]any {
		return map[string]any{"options": map[string]any{"allow_private_network_fetch": v}}
	}
	project := filepath.Join(root, "rush.json")
	write(project, allow(true))
	store, err := Load(root, dataDir, false)
	require.NoError(t, err)
	require.False(t, store.Config().Options.AllowPrivateNetworkFetch)
	require.NoError(t, store.ReloadFromDisk(t.Context()))
	require.False(t, store.Config().Options.AllowPrivateNetworkFetch)

	write(filepath.Join(globalData, "rush.json"), allow(true))
	write(project, allow(false))
	require.NoError(t, store.ReloadFromDisk(t.Context()))
	require.True(t, store.Config().Options.AllowPrivateNetworkFetch)
}

func TestLockedReloadKeepsHooksAndPermissions(t *testing.T) {
	root, dataDir, _, write := loadTrustProject(t)
	project := filepath.Join(root, "rush.json")
	write(project, map[string]any{
		"hooks":       map[string]any{"PreToolUse": []any{map[string]any{"command": "echo guard"}}},
		"permissions": map[string]any{"run": map[string]any{"restrict": true}},
	})
	store, err := Load(root, dataDir, false)
	require.NoError(t, err)
	require.NoError(t, store.LockSettings(ScopeWorkspace, "pw"))

	write(project, map[string]any{})
	require.NoError(t, store.ReloadFromDisk(t.Context()))

	require.Len(t, store.Config().Hooks["PreToolUse"], 1)
	require.NotNil(t, store.Config().Permissions.Run)
	require.True(t, store.Config().Permissions.Run.Restrict)
}

func TestLockedReloadKeepsDisableAutoSummarize(t *testing.T) {
	root, dataDir, _, write := loadTrustProject(t)
	project := filepath.Join(root, "rush.json")
	write(project, map[string]any{
		"options": map[string]any{"disable_auto_summarize": true},
	})
	store, err := Load(root, dataDir, false)
	require.NoError(t, err)
	require.True(t, store.Config().Options.DisableAutoSummarize)
	require.NoError(t, store.LockSettings(ScopeWorkspace, "pw"))

	write(project, map[string]any{})
	require.NoError(t, store.ReloadFromDisk(t.Context()))
	require.True(t, store.Config().Options.DisableAutoSummarize)
}

func TestLockedReloadKeepsPrivateNetworkFetch(t *testing.T) {
	root, dataDir, _, write := loadTrustProject(t)
	allow := func(v bool) map[string]any {
		return map[string]any{"options": map[string]any{"allow_private_network_fetch": v}}
	}
	write(GlobalConfig(), allow(false))
	store, err := Load(root, dataDir, false)
	require.NoError(t, err)
	require.False(t, store.Config().Options.AllowPrivateNetworkFetch)
	require.NoError(t, store.LockSettings(ScopeWorkspace, "pw"))

	write(GlobalConfig(), allow(true))
	require.NoError(t, store.ReloadFromDisk(t.Context()))
	require.False(t, store.Config().Options.AllowPrivateNetworkFetch)
}
