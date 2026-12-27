package cfgstore_test

// Hook-side consent provenance (plan A.2-5 hooks): the config store pins the
// use-time admission on exactly the PreToolUse hook entries the candidate's
// project-tier documents configured — per concrete entry, proven by the
// ephemeral marker riding the REAL merge stages and wire ordering. Command
// text and tuple equality prove nothing: an EXACT global twin (identical
// name/matcher/command/timeout) stays exempt while the project entry beside
// it is gated, and a project entry configured under a non-canonical event
// spelling ("pre_tool_use") is still pinned.

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/PHPCraftdream/rush/internal/config"
	"github.com/PHPCraftdream/rush/internal/config/store/cfgstore"
	"github.com/stretchr/testify/require"
)

// hooksFixtureProject writes a global config whose PreToolUse block is an
// EXACT tuple twin of a project hook entry plus an unrelated global hook,
// and a project config using the non-canonical "pre_tool_use" spelling.
func hooksFixtureProject(t *testing.T) consentProject {
	t.Helper()
	p := newConsentProject(t)
	writeConsentJSON(t, filepath.Join(filepath.Dir(p.root), "global-data", "rush.json"), map[string]any{
		// The project disables default providers; this offline global custom
		// provider keeps Load from failing with ErrNoProviders before consent
		// and needs no project consent, so the pending count is hooks-only.
		"mcp": map[string]any{"mine": map[string]any{"type": "stdio", "command": "global-server"}},
		"providers": map[string]any{"shared": map[string]any{
			"api_key":  "k",
			"base_url": "https://example.invalid/v1",
			"models":   []any{map[string]any{"id": "model"}},
		}},
		"hooks": map[string]any{"PreToolUse": []any{
			map[string]any{"command": "echo twin"},
			map[string]any{"command": "echo global-only"},
			// Spoofed case-fold alias of the marker on a GLOBAL entry:
			// encoding/json decodes it into the typed ConsentProvenance
			// field, so the tagger must strip every case-fold alias and
			// append the authoritative false instead.
			map[string]any{"command": "echo spoof", "__RUSH_CONSENT_PROJECT": true},
		}},
	})
	writeConsentJSON(t, filepath.Join(p.root, "rush.json"), map[string]any{
		"options": map[string]any{
			"disable_default_providers": true,
			"worktree":                  map[string]any{"before_commit": []any{map[string]any{"cmd": []any{"make"}}}},
		},
		"hooks": map[string]any{"pre_tool_use": []any{
			map[string]any{"command": "echo twin"},
			map[string]any{"matcher": "^bash$", "command": "echo project-only"},
		}},
	})
	return p
}

// Under a settings lock a runtime revoke with ZERO durable grants still
// bumps the epoch and fences a live ephemeral admission pinned by the REAL
// production Load (plan A.4-6): the project doc contributes only the
// non-command "name" field of a global custom provider, so the published
// Config pins ProviderAdmission on it with zero pending commands and zero
// durable grants. No or wrong password leaves the record untouched so the
// pinned gate still passes; the correct password returns zero removed yet
// denies the gate. Mutation oracle: returning `removed > 0` from the
// RevokeProjectCommands callback instead of always true makes the epoch
// skip the zero-count write and this test fails.
func TestRevokeZeroGrantsUnderLockFencesLiveEphemeralAdmission(t *testing.T) {
	p := newConsentProject(t)
	// newConsentProject seeds .mcp.json with a pending external MCP server;
	// this test needs ZERO pending commands, so replace it with empty
	// explicit servers (writeConsentJSON overwrites the whole document).
	writeConsentJSON(t, filepath.Join(p.root, ".mcp.json"), map[string]any{
		"mcpServers": map[string]any{},
	})
	// Healthy offline global custom provider, literal credentials: nothing
	// pending; the project doc adds only the display "name" — enough for
	// projectScopedProviders to tag "shared", not enough for consent.
	writeConsentJSON(t, filepath.Join(filepath.Dir(p.root), "global-data", "rush.json"), map[string]any{
		"providers": map[string]any{"shared": map[string]any{
			"type":     "openai",
			"api_key":  "literal-key",
			"base_url": "https://example.invalid/v1",
			"models":   []any{map[string]any{"id": "model", "name": "Model"}},
		}},
	})
	writeConsentJSON(t, filepath.Join(p.root, "rush.json"), map[string]any{
		"providers": map[string]any{"shared": map[string]any{"name": "Renamed by project"}},
	})
	require.Empty(t, p.pending(t), "a non-command provider field must ask for no consent")
	lockSettings(t, filepath.Join(filepath.Dir(p.root), "global-data", "rush.json"), "pw")

	store := p.load(t)
	gate := store.Config().ProviderAdmission("shared")
	require.NotNil(t, gate, "the production Load must pin the ephemeral admission on the project-touched provider")
	require.NoError(t, gate(context.Background()), "positive control: the empty admitted artefact passes before any revoke")

	_, err := config.RevokeProjectCommands(p.root, p.dataDir)
	require.ErrorIs(t, err, config.ErrSettingsLocked)
	require.NoError(t, gate(context.Background()), "denied revoke with no password must not fence")

	config.SetProcessPassword("wrong")
	_, err = config.RevokeProjectCommands(p.root, p.dataDir)
	require.ErrorIs(t, err, config.ErrWrongPassword)
	require.NoError(t, gate(context.Background()), "denied revoke with a wrong password must not fence")

	config.SetProcessPassword("pw")
	removed, err := config.RevokeProjectCommands(p.root, p.dataDir)
	require.NoError(t, err)
	require.Zero(t, removed, "nothing was approved")
	require.ErrorIs(t, gate(context.Background()), cfgstore.ErrConsentEpochChanged,
		"the zero-grant revoke must fence the live ephemeral admission")
	require.NotEmpty(t, ledgerEpochs(t, readConsentLedger(t, consentRecordPath(p))),
		"the zero-grant revoke must still bump the epoch")
}

// The real Load pins the admission per entry: of the two EXACT-twin
// entries (identical name/matcher/command/timeout) exactly the project one
// is gated and the global twin stays exempt, as does the unrelated global
// hook; the second project entry (different matcher) is pinned too; the
// worktree hook is never pinned. After a revoke the pinned gates deny
// through the captured artefact while the exempt entries stay nil.
func TestHookConsentPinnedPerEntryThroughLoad(t *testing.T) {
	p := hooksFixtureProject(t)
	pending := p.pending(t)
	require.NotEmpty(t, pending)
	require.NoError(t, config.ApproveProjectCommands(p.root, p.dataDir, pending))
	store := p.load(t)

	hooks := store.Config().Hooks["PreToolUse"]
	require.Len(t, hooks, 5, "global twin + global-only + global spoof + project twin + project-only survive screening")
	gatedCommands := []string{}
	for _, h := range hooks {
		if h.HookConsentGate() != nil {
			gatedCommands = append(gatedCommands, h.Command)
		}
	}
	require.Equal(t, []string{"echo twin", "echo project-only"}, gatedCommands,
		"exactly the two project entries are pinned — including one exact global twin whose sibling stays exempt")
	require.Len(t, gatedCommands, 2)

	removed, err := config.RevokeProjectCommands(p.root, p.dataDir)
	require.NoError(t, err)
	require.NotEmpty(t, removed)
	for _, h := range store.Config().Hooks["PreToolUse"] {
		gate := h.HookConsentGate()
		if gate == nil {
			continue
		}
		require.ErrorIs(t, gate(context.Background()), cfgstore.ErrConsentEpochChanged)
	}
}
