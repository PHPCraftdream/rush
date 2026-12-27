package hooks

// Production-path regression for use-time project hook consent (plan
// A.2-5 hooks): the REAL hooks.Runner, constructed exactly the way the
// production component builds it (NewRunner over the cfg a real
// config.Load of a consent-gated project published), re-admits a
// project-tier PreToolUse entry at the ACTUAL firing through the entry's
// own pinned consent admission (HookConfig.HookConsentGate). A revoke
// committed after the load denies the project entry's next firing (fail
// closed, operator-visible warning, non-blocking — the run and the turn
// continue) while the genuine global hook keeps firing, including under
// command dedup: the admission filter runs before the Run-level dedup, so
// a denied project entry can never consume a trusted entry's dedup slot.
// Mutation oracle: removing the admission filter in Run (the
// `if gate := h.HookConsentGate(); gate != nil { if err := gate(ctx); err
// != nil { skip } }` block) makes the revoked project command execute
// again — the project marker reappears and the zero-execution assertion
// below fails, while the positive control proves both commands run when
// consented.
//
// The approval and the revoke happen under a test-only settings lock
// (sync_rev in the global config data file): a passwordless revoke must fail
// with ErrSettingsLocked (explicit evidence the lock is active), then the
// process password authorizes the grant and the revoke and is cleared
// before any runner Run. The strict reload after the revoke rejects the
// changed epoch (ErrConsentEpochChanged) while the gate still denies the
// project entry at the firing.

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/PHPCraftdream/rush/internal/config"
	"github.com/PHPCraftdream/rush/internal/config/store/cfgstore"
	"github.com/PHPCraftdream/rush/internal/kit/dev/testguard"
	"github.com/stretchr/testify/require"
)

// TestMain mirrors the neighboring packages' testmain: this package now
// reaches config.Load, whose store engine resolves machine-global paths
// through datadir, whose testguard only protects when Main is installed.
func TestMain(m *testing.M) {
	testguard.Main(m)
}

func TestProjectHookConsentAtRealRunner(t *testing.T) {
	base := t.TempDir()
	globalData := filepath.Join(base, "global-data")
	globalConfig := filepath.Join(base, "global-config")
	for name, value := range map[string]string{
		"RUSH_GLOBAL_DATA": globalData, "XDG_DATA_HOME": globalData,
		"RUSH_GLOBAL_CONFIG": globalConfig, "XDG_CONFIG_HOME": globalConfig,
		"HOME": base, "USERPROFILE": base,
		"RUSH_DISABLE_PROVIDER_AUTO_UPDATE": "1", "RUSH_PROVIDER_CACHE_ONLY": "1",
	} {
		t.Setenv(name, value)
	}
	t.Cleanup(config.SetProjectConsentRequired(true))
	t.Cleanup(config.SetSettingsPasswordIterationsForTest(1000))
	t.Cleanup(config.SetKtavAutoMigrateForTest(false))

	project := filepath.Join(base, "project")
	dataDir := filepath.Join(project, ".rush")
	projectMarker := filepath.Join(base, "project-ran.txt")
	globalMarker := filepath.Join(base, "global-ran.txt")
	projectCmd := "printf p >> '" + filepath.ToSlash(projectMarker) + "'"
	globalCmd := "printf g >> '" + filepath.ToSlash(globalMarker) + "'"

	// A genuine global hook (exempt from project consent) and a project hook
	// that needs it, in real config files on disk. With default providers
	// disabled, an offline custom provider in the GLOBAL config keeps Load
	// from failing with ErrNoProviders; it needs no project consent, so the
	// pending count stays at one.
	writeRushJSON(t, filepath.Join(globalConfig, "rush.json"), map[string]any{
		"hooks": map[string]any{"PreToolUse": []any{map[string]any{"command": globalCmd}}},
	})
	writeRushJSON(t, filepath.Join(globalData, "rush.json"), map[string]any{
		"providers": map[string]any{"shared": map[string]any{
			"api_key":  "k",
			"base_url": "https://example.invalid/v1",
			"models":   []any{map[string]any{"id": "model"}},
		}},
		// Test-only settings lock: approval and revocation need the password.
		"sync_rev": config.HashPassword("pw"),
	})
	writeRushJSON(t, filepath.Join(project, "rush.json"), map[string]any{
		"options": map[string]any{"disable_default_providers": true},
		"hooks":   map[string]any{"PreToolUse": []any{map[string]any{"command": projectCmd}}},
	})

	pending, err := config.PendingProjectCommands(project, dataDir)
	require.NoError(t, err)
	require.Len(t, pending, 1, "only the project hook needs consent")

	// The settings lock is real and active: without the password no consent
	// grant (or revoke) is possible.
	_, err = config.RevokeProjectCommands(project, dataDir)
	require.ErrorIs(t, err, config.ErrSettingsLocked)

	config.SetProcessPassword("pw")
	require.NoError(t, config.ApproveProjectCommands(project, dataDir, pending))

	// The real Load: startup screening keeps the approved hooks and pins the
	// use-time admission on the published cfg.
	store, err := config.Load(project, dataDir, false)
	require.NoError(t, err)
	cfg := store.Config()
	require.Len(t, cfg.Hooks["PreToolUse"], 2, "both hooks survive screening when consented")
	var gated, exempt *config.HookConfig
	for i := range cfg.Hooks["PreToolUse"] {
		h := &cfg.Hooks["PreToolUse"][i]
		if h.HookConsentGate() != nil {
			gated = h
		} else {
			exempt = h
		}
	}
	require.NotNil(t, gated, "the approved project entry must carry the pinned admission")
	require.NotNil(t, exempt, "the global entry must stay exempt")

	// The runner is built exactly like the production component builds it;
	// each entry carries its own pinned admission from the real Load.
	runner := NewRunner(cfg.Hooks["PreToolUse"], project, project)

	// The password is only for the settings-locked grant/revoke; clear it
	// before the runner fires.
	config.SetProcessPassword("")

	// Positive control: with consent intact both commands really execute.
	ctx := context.Background()
	_, err = runner.Run(ctx, EventPreToolUse, "session", "bash", "{}")
	require.NoError(t, err)
	require.FileExists(t, projectMarker, "the consented project hook must fire")
	require.FileExists(t, globalMarker, "the global hook must fire")
	require.NoError(t, os.Remove(projectMarker))
	require.NoError(t, os.Remove(globalMarker))

	// Revoke from "another process": under the still-active settings lock the
	// password is needed again; the captured artefact goes stale and the next
	// firing must be denied without any reload.
	config.SetProcessPassword("pw")
	removed, err := config.RevokeProjectCommands(project, dataDir)
	require.NoError(t, err)
	require.NotEmpty(t, removed)
	config.SetProcessPassword("")

	// The strict reload under the active lock rejects the changed consent
	// epoch (fail closed) — a failed reload denies just like the gate does.
	require.ErrorIs(t, store.ReloadFromDisk(ctx), cfgstore.ErrConsentEpochChanged)

	agg, err := runner.Run(ctx, EventPreToolUse, "session", "bash", "{}")
	require.NoError(t, err, "a consent denial must not crash the turn")
	require.NoFileExists(t, projectMarker, "the revoked project hook must not execute at the real firing")
	require.FileExists(t, globalMarker, "the global hook must keep firing after the project revoke")
	require.Len(t, agg.Hooks, 1, "only the surviving global hook runs")
	require.Equal(t, globalCmd, agg.Hooks[0].Name, "DisplayName falls back to the command")

	// The pins are per entry, fresh against the consent record: the project
	// gate denies, the global entry has no gate at all.
	gate := gated.HookConsentGate()
	require.ErrorIs(t, gate(ctx), cfgstore.ErrConsentEpochChanged)
	require.Nil(t, exempt.HookConsentGate(), "the global hook stays exempt")
}

func writeRushJSON(t *testing.T, path string, doc map[string]any) {
	t.Helper()
	data, err := json.Marshal(doc)
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	require.NoError(t, os.WriteFile(path, data, 0o600))
}
