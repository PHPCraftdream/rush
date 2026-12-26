package config

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestConfigStoreReloadUnstableDiskStopsAtRetryBudget(t *testing.T) {
	store, root := isolatedMCPConfigStore(t)
	configPath := filepath.Join(root, "rush.json")
	writeReloadAttemptConfig(t, configPath, 0)
	require.NoError(t, store.ReloadFromDisk(context.Background()))

	oldConfig, oldGeneration := store.Snapshot()
	oldMCP, ok := store.MCPConfig("attempt")
	require.True(t, ok)
	require.Equal(t, "http://attempt-0.example", oldMCP.URL)
	require.False(t, store.ConfigStaleness().Dirty)

	attempts := 0
	*store.ReloadAfterDiskReadForTest() = func() {
		attempts++
		writeReloadAttemptConfig(t, configPath, attempts)
		store.ReloadPendingMuForTest().Lock()
		*store.ReloadPendingForTest() = true
		store.ReloadPendingMuForTest().Unlock()
	}
	err := store.AutoReloadAfterWrite(context.Background())
	require.Error(t, err)
	require.ErrorIs(t, err, ErrConfigReloadUnstable)
	require.ErrorIs(t, err, errReloadDiskChanged)
	require.Contains(t, err.Error(), fmt.Sprintf("after %d attempts", reloadMaxAttempts))
	require.Equal(t, reloadMaxAttempts, attempts)
	require.Same(t, oldConfig, store.Config())
	require.Equal(t, oldGeneration, store.Generation())
	require.True(t, store.ConfigStaleness().Dirty)
	require.True(t, store.ReloadMuForTest().TryLock(), "bounded reload must release reloadMu")
	store.ReloadMuForTest().Unlock()
	store.ReloadPendingMuForTest().Lock()
	require.True(t, *store.ReloadPendingForTest(), "exhaustion must preserve a queued writer")
	store.ReloadPendingMuForTest().Unlock()

	*store.ReloadAfterDiskReadForTest() = nil
	require.NoError(t, store.ReloadFromDisk(context.Background()))
	store.ReloadPendingMuForTest().Lock()
	require.False(t, *store.ReloadPendingForTest(), "the later stable reload must consume the queued writer")
	store.ReloadPendingMuForTest().Unlock()
	latest, ok := store.MCPConfig("attempt")
	require.True(t, ok)
	require.Equal(t, fmt.Sprintf("http://attempt-%d.example", reloadMaxAttempts), latest.URL)
	require.False(t, store.ConfigStaleness().Dirty)
}

// A reload must end where a fresh Load of the same files ends.
func TestLoadAndReloadAgree(t *testing.T) {
	for _, tc := range []struct {
		name    string
		debug   bool
		doc     string
		wantErr string
	}{
		{name: "debug flag", debug: true, doc: `{}`},
		{name: "directory without git", doc: `{}`},
		{name: "plain options", doc: `{"options":{"disabled_tools":["bash"]}}`},
		{name: "store layout", doc: `{"options":{"store":{"layout":"bogus"}}}`, wantErr: "options.store.layout"},
		{name: "auto purge age", doc: `{"options":{"auto_purge_max_age":"1h"}}`, wantErr: "auto_purge_max_age"},
		{name: "max runs", doc: `{"options":{"max_concurrent_runs":-1}}`, wantErr: "max_concurrent_runs"},
		{name: "tool input limit", doc: `{"options":{"stream_tool_input_max_bytes":-1}}`, wantErr: "stream_tool_input_max_bytes"},
		{name: "publish policy", doc: `{"options":{"worktree":{"publish":{"remotes":[]}}}}`, wantErr: "publish.remotes"},
		{name: "project publish", doc: `{"options":{"worktree":{"publish":{"remotes":["origin"],"branch_patterns":["x"]}}}}`, wantErr: "global-only"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateAllGlobalConfigPaths(t)
			t.Setenv("RUSH_DISABLE_PROVIDER_AUTO_UPDATE", "1")
			t.Setenv("RUSH_PROVIDER_CACHE_ONLY", "1")
			work := t.TempDir()
			store, err := Load(work, "", tc.debug)
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(filepath.Join(work, "rush.json"), []byte(tc.doc), 0o600))

			fresh, freshErr := Load(work, "", tc.debug)
			reloadErr := store.ReloadFromDisk(t.Context())
			if tc.wantErr != "" {
				require.ErrorContains(t, freshErr, tc.wantErr)
				require.EqualError(t, reloadErr, freshErr.Error())
				return
			}
			require.NoError(t, freshErr)
			require.NoError(t, reloadErr)
			require.JSONEq(t, string(mustMarshalConfig(fresh.Config())), string(mustMarshalConfig(store.Config())))
			require.Equal(t, tc.debug, store.Config().Options.Debug)
			require.NotNil(t, store.Config().Tools.Ls.MaxDepth, "walk limits outside git")
		})
	}
}

// The --debug flag beats the workspace file, and merging that file must not
// append the project skill directories twice.
func TestWorkspaceMergeKeepsDebugFlagAndUniqueSkillPaths(t *testing.T) {
	isolateAllGlobalConfigPaths(t)
	t.Setenv("RUSH_DISABLE_PROVIDER_AUTO_UPDATE", "1")
	t.Setenv("RUSH_PROVIDER_CACHE_ONLY", "1")
	work := t.TempDir()
	workspace := filepath.Join(work, ".rush", "rush.json")
	require.NoError(t, os.MkdirAll(filepath.Dir(workspace), 0o700))
	require.NoError(t, os.WriteFile(workspace, []byte(`{"options":{"debug":false}}`), 0o600))

	store, err := Load(work, "", true)
	require.NoError(t, err)
	check := func() {
		t.Helper()
		options := store.Config().Options
		require.True(t, options.Debug)
		require.Contains(t, options.SkillsPaths, filepath.Join(work, ".agents", "skills"))
		unique := slices.Clone(options.SkillsPaths)
		slices.Sort(unique)
		require.Len(t, options.SkillsPaths, len(slices.Compact(unique)))
	}
	check()
	require.NoError(t, store.ReloadFromDisk(t.Context()))
	check()
}

func TestConfigStoreReloadExternalMCPInputsAreConsistent(t *testing.T) {
	t.Run("content change", func(t *testing.T) {
		store, root := isolatedMCPConfigStore(t)
		path := filepath.Join(root, ".mcp.json")
		writeExternalMCPServers(t, path, map[string]string{"changed.external": "http://old.example"})
		require.NoError(t, store.ReloadFromDisk(context.Background()))

		runExternalMutationDuringReload(t, store, func() {
			// Keep the replacement the same size so content hashing, rather than
			// timestamp or size luck, is what rejects the stale candidate.
			writeExternalMCPServers(t, path, map[string]string{"changed.external": "http://new.example"})
		})

		mcpConfig, ok := store.MCPConfig("changed.external")
		require.True(t, ok)
		require.Equal(t, "http://new.example", mcpConfig.URL)
		require.Equal(t, MCPSourceExternal, mcpConfig.Source)
		require.False(t, store.ConfigStaleness().Dirty)
	})

	t.Run("file added", func(t *testing.T) {
		store, root := isolatedMCPConfigStore(t)
		path := filepath.Join(root, ".mcp.json")
		require.NoError(t, store.ReloadFromDisk(context.Background()))

		runExternalMutationDuringReload(t, store, func() {
			writeExternalMCPServers(t, path, map[string]string{"added.external": "http://added.example"})
		})

		mcpConfig, ok := store.MCPConfig("added.external")
		require.True(t, ok)
		require.Equal(t, "http://added.example", mcpConfig.URL)
		require.Equal(t, MCPSourceExternal, mcpConfig.Source)
		require.False(t, store.ConfigStaleness().Dirty)
	})

	t.Run("file deleted", func(t *testing.T) {
		store, root := isolatedMCPConfigStore(t)
		path := filepath.Join(root, ".mcp.json")
		writeExternalMCPServers(t, path, map[string]string{"deleted.external": "http://deleted.example"})
		require.NoError(t, store.ReloadFromDisk(context.Background()))

		runExternalMutationDuringReload(t, store, func() {
			require.NoError(t, os.Remove(path))
		})

		_, ok := store.MCPConfig("deleted.external")
		require.False(t, ok)
		require.False(t, store.ConfigStaleness().Dirty)
	})
}

func runExternalMutationDuringReload(t *testing.T, store *ConfigStore, mutate func()) {
	t.Helper()
	read := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	*store.ReloadAfterExternalReadForTest() = func() {
		once.Do(func() {
			close(read)
			<-release
		})
	}

	done := make(chan error, 1)
	go func() {
		done <- store.ReloadFromDisk(context.Background())
	}()
	<-read
	mutate()
	close(release)
	require.NoError(t, <-done)
	*store.ReloadAfterExternalReadForTest() = nil
}

func writeReloadAttemptConfig(t *testing.T, path string, attempt int) {
	t.Helper()
	data, err := json.Marshal(map[string]any{
		"mcp": map[string]any{
			"attempt": MCPConfig{
				Type: MCPHttp,
				URL:  fmt.Sprintf("http://attempt-%d.example", attempt),
			},
		},
	})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, data, 0o600))
}

func writeExternalMCPServers(t *testing.T, path string, servers map[string]string) {
	t.Helper()
	entries := make(map[string]any, len(servers))
	for name, url := range servers {
		entries[name] = map[string]any{"type": "http", "url": url}
	}
	data, err := json.Marshal(map[string]any{"mcpServers": entries})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, data, 0o600))
}
