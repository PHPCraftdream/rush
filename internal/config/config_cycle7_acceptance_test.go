package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/PHPCraftdream/rush/internal/config/store/cfgstore"
	"github.com/PHPCraftdream/rush/internal/kit/fs/fsext"
	"github.com/stretchr/testify/require"
)

func TestCycle7LoadFinalVerifyRejectsProviderPhaseWrite(t *testing.T) {
	pinKtavAutoMigrateOffForLegacyTest(t)
	tests := []struct {
		name    string
		initial string
	}{
		{
			name:    "unconfigured publish",
			initial: `{"options":{"debug":false}}`,
		},
		{
			name: "configured publish",
			initial: `{
				"options":{"debug":false,"disable_provider_auto_update":true},
				"providers":{"custom":{"base_url":"https://example.invalid/v1","api_key":"test-key","models":[{"id":"model","name":"Model"}]}},
				"models":{"smart":{"provider":"custom","model":"model"},"fast":{"provider":"custom","model":"model"}}
			}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			isolateAllGlobalConfigPaths(t)
			root := t.TempDir()
			path := filepath.Join(root, "rush.json")
			updated := strings.Replace(tt.initial, `"debug":false`, `"debug":true`, 1)
			require.NotEqual(t, tt.initial, updated)
			require.NoError(t, os.WriteFile(path, []byte(tt.initial), 0o600))

			var mutated atomic.Bool
			setLoadAfterProviderConfigHook(t, func(workingDir string) {
				if normalizeReloadPath(workingDir) != normalizeReloadPath(root) || !mutated.CompareAndSwap(false, true) {
					return
				}
				require.NoError(t, os.WriteFile(path, []byte(updated), 0o600))
			})

			store, err := Load(root, filepath.Join(root, "data"), false)
			require.NoError(t, err)
			require.True(t, mutated.Load())
			require.True(t, store.Config().Options.Debug)
			var disk Config
			require.NoError(t, json.Unmarshal(mustReadFile(t, path), &disk))
			require.NotNil(t, disk.Options)
			require.True(t, disk.Options.Debug)
			require.False(t, store.ConfigStaleness().Dirty, "retried load must snapshot the bytes it finally published")
		})
	}
}

func TestCycle7DisableNonWritableOriginsFailsClosed(t *testing.T) {
	t.Run("project", func(t *testing.T) {
		isolateAllGlobalConfigPaths(t)
		root := t.TempDir()
		globalPath := filepath.Join(root, "global-data", "rush.json")
		workspacePath := filepath.Join(root, "workspace-data", "rush.json")
		setMCPFile(t, filepath.Join(root, "rush.json"), "server", "http://project.example")
		store := newTestConfigStore(testStoreOpts{
			config:         &Config{},
			globalDataPath: globalPath,
			workspacePath:  workspacePath,
		})
		(*store.WorkingDirForTest()) = root

		_, err := store.PersistMCPDisabledOverrideResult(ScopeGlobal, "server", true)
		require.ErrorIs(t, err, ErrMCPUnwritableOrigin)
		requireNoConfigFile(t, globalPath)
		requireNoConfigFile(t, workspacePath)
	})

	t.Run("system", func(t *testing.T) {
		isolateAllGlobalConfigPaths(t)
		root := t.TempDir()
		globalPath := filepath.Join(root, "global-data", "rush.json")
		workspacePath := filepath.Join(root, "workspace-data", "rush.json")
		systemPath := filepath.Join(root, "system", "rush.json")
		setMCPFile(t, systemPath, "server", "http://system.example")
		systemOwner, ownerErr := fsext.Owner(systemPath)
		require.NoError(t, ownerErr)
		store := newTestConfigStore(testStoreOpts{
			config:         &Config{},
			globalDataPath: globalPath,
			workspacePath:  workspacePath,
		})
		(*store.WorkingDirForTest()) = root
		*store.SystemConfigPathOverrideForTest() = systemPath

		_, err := store.PersistMCPDisabledOverrideResult(ScopeWorkspace, "server", true)
		if systemOwner == systemConfigOwner() {
			require.ErrorIs(t, err, ErrMCPUnwritableOrigin)
		} else {
			require.ErrorIs(t, err, ErrMCPNotFound)
		}
		requireNoConfigFile(t, globalPath)
		requireNoConfigFile(t, workspacePath)
	})
}

// Fails if the load-after-provider-config hook in load.go stops running before
// publishInitialSnapshot re-verifies the consent artefact under its record
// lock (core.go), or if publishInitialSnapshot drops the artefact.publish
// epoch re-check: a consent record revoked after provider configure must
// refuse the whole Load with ErrConsentEpochChanged, and a later startup must
// withhold the now-unapproved project hook.
func TestCycle7LoadRefusesConsentRevokedAfterProviderConfig(t *testing.T) {
	pinKtavAutoMigrateOffForLegacyTest(t)
	isolateAllGlobalConfigPaths(t)
	t.Cleanup(SetProjectConsentRequired(true))
	// Network disabled: no catalog auto-update; default providers are enabled.
	t.Setenv("RUSH_DISABLE_PROVIDER_AUTO_UPDATE", "1")
	t.Setenv("RUSH_PROVIDER_CACHE_ONLY", "1")

	root := t.TempDir()
	dataDir := filepath.Join(root, ".rush")
	path := filepath.Join(root, "rush.json")
	initial := `{
		"options":{"debug":false,"disable_provider_auto_update":true},
		"hooks":{"PreToolUse":[{"matcher":"","command":"echo consent-guard"}]}
	}`
	require.NoError(t, os.WriteFile(path, []byte(initial), 0o600))

	pending, err := PendingProjectCommands(root, dataDir)
	require.NoError(t, err)
	require.Equal(t, []string{"hooks.PreToolUse.[].command"}, pendingProjectFields(pending))
	require.NoError(t, ApproveProjectCommands(root, dataDir, pending))

	var revoked atomic.Bool
	setLoadAfterProviderConfigHook(t, func(workingDir string) {
		if normalizeReloadPath(workingDir) != normalizeReloadPath(root) || !revoked.CompareAndSwap(false, true) {
			return
		}
		removed, revokeErr := RevokeProjectCommands(workingDir, dataDir)
		require.NoError(t, revokeErr)
		require.Equal(t, 1, removed)
	})

	store, loadErr := Load(root, dataDir, false)
	require.Nil(t, store)
	require.ErrorIs(t, loadErr, cfgstore.ErrConsentEpochChanged)
	require.True(t, revoked.Load())

	// Startup again, hook unset: the hook is unapproved now, so the project
	// document is withheld and Load must not expose it.
	setLoadAfterProviderConfigHook(t, nil)
	revoked.Store(false)
	reloaded, reloadErr := Load(root, dataDir, false)
	require.NoError(t, reloadErr)
	require.NotNil(t, reloaded)
	require.Empty(t, reloaded.Config().Hooks["PreToolUse"])
	pending, err = PendingProjectCommands(root, dataDir)
	require.NoError(t, err)
	require.Equal(t, []string{"hooks.PreToolUse.[].command"}, pendingProjectFields(pending))
}

// Fails if publishInitialSnapshot (core.go) skips the same-epoch grant
// re-read: an approved hook whose consent record is rewritten in place (same
// epoch, `projects` emptied) must refuse Load with ErrConsentEpochChanged, and
// an unreadable ledger must fail closed the same way.
func TestCycle7LoadRefusesSameEpochGrantRewriteOrUnreadableLedger(t *testing.T) {
	pinKtavAutoMigrateOffForLegacyTest(t)
	isolateAllGlobalConfigPaths(t)
	t.Cleanup(SetProjectConsentRequired(true))
	t.Setenv("RUSH_DISABLE_PROVIDER_AUTO_UPDATE", "1")
	t.Setenv("RUSH_PROVIDER_CACHE_ONLY", "1")

	tests := []struct {
		name string
		// mutate rewrites the consent ledger after provider configure.
		mutate func(t *testing.T, ledgerPath string)
	}{
		{
			name: "same epoch projects emptied",
			mutate: func(t *testing.T, ledgerPath string) {
				raw, err := os.ReadFile(ledgerPath)
				require.NoError(t, err)
				var doc map[string]json.RawMessage
				require.NoError(t, json.Unmarshal(raw, &doc))
				doc["projects"] = json.RawMessage(`{}`)
				encoded, err := json.Marshal(doc)
				require.NoError(t, err)
				require.NoError(t, os.WriteFile(ledgerPath, encoded, 0o600))
			},
		},
		{
			name: "same epoch epoch bumped",
			mutate: func(t *testing.T, ledgerPath string) {
				raw, err := os.ReadFile(ledgerPath)
				require.NoError(t, err)
				var doc map[string]json.RawMessage
				require.NoError(t, json.Unmarshal(raw, &doc))
				var epochs map[string]int
				require.NoError(t, json.Unmarshal(doc["epochs"], &epochs))
				require.NotEmpty(t, epochs)
				for k, v := range epochs {
					epochs[k] = v + 1
				}
				bumped, err := json.Marshal(epochs)
				require.NoError(t, err)
				doc["epochs"] = bumped
				encoded, err := json.Marshal(doc)
				require.NoError(t, err)
				require.NoError(t, os.WriteFile(ledgerPath, encoded, 0o600))
			},
		},
		{
			name: "unreadable ledger",
			mutate: func(t *testing.T, ledgerPath string) {
				require.NoError(t, os.WriteFile(ledgerPath, []byte(`{`), 0o600))
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			dataDir := filepath.Join(root, ".rush")
			path := filepath.Join(root, "rush.json")
			initial := `{
				"options":{"debug":false,"disable_provider_auto_update":true},
				"hooks":{"PreToolUse":[{"matcher":"","command":"echo consent-guard"}]}
			}`
			require.NoError(t, os.WriteFile(path, []byte(initial), 0o600))

			pending, err := PendingProjectCommands(root, dataDir)
			require.NoError(t, err)
			require.Equal(t, []string{"hooks.PreToolUse.[].command"}, pendingProjectFields(pending))
			require.NoError(t, ApproveProjectCommands(root, dataDir, pending))
			ledgerPath := filepath.Join(filepath.Dir(GlobalConfigData()), "project-consent.json")

			var mutated atomic.Bool
			setLoadAfterProviderConfigHook(t, func(workingDir string) {
				if normalizeReloadPath(workingDir) != normalizeReloadPath(root) || !mutated.CompareAndSwap(false, true) {
					return
				}
				tt.mutate(t, ledgerPath)
			})

			store, loadErr := Load(root, dataDir, false)
			require.Nil(t, store)
			require.ErrorIs(t, loadErr, cfgstore.ErrConsentEpochChanged)
			require.True(t, mutated.Load())
		})
	}
}

func pendingProjectFields(commands []ProjectCommand) []string {
	fields := make([]string, len(commands))
	for i, command := range commands {
		fields[i] = command.Field
	}
	return fields
}

func setLoadAfterProviderConfigHook(t *testing.T, hook func(string)) {
	t.Helper()
	loadAfterProviderConfigTestHook.Lock()
	previous := loadAfterProviderConfigTestHook.fn
	loadAfterProviderConfigTestHook.fn = hook
	loadAfterProviderConfigTestHook.Unlock()
	t.Cleanup(func() {
		loadAfterProviderConfigTestHook.Lock()
		loadAfterProviderConfigTestHook.fn = previous
		loadAfterProviderConfigTestHook.Unlock()
	})
}

func requireNoConfigFile(t *testing.T, path string) {
	t.Helper()
	_, err := os.Stat(path)
	require.ErrorIs(t, err, os.ErrNotExist)
}
