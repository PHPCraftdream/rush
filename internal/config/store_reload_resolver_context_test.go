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
