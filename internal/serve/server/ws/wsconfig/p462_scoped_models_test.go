package wsconfig

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"

	appPkg "github.com/PHPCraftdream/rush/internal/app"
	"github.com/PHPCraftdream/rush/internal/config"
	"github.com/PHPCraftdream/rush/internal/serve/server/wire"
	"github.com/stretchr/testify/require"
)

// Task #462 — the scoped-models WS API (get_scoped_models / set_scoped_model
// / clear_scoped_model) that the System/Folder/Session modal (task #463)
// reads and writes. Distinct from set_session_models: these commands only
// ever touch config.ScopeGlobal ("system") and config.ScopeWorkspace
// ("folder"), never the session DB.
//
// Every test seeds a REAL custom provider (via handleAddCustomProvider)
// before writing a scoped model that references it. config's own self-heal
// (internal/config/load.go's configureSelectedModels, invoked on reload)
// silently replaces any models.<slot> selection that names a provider/model
// pair config.GetModel can't resolve — an early version of this file used a
// bare fictitious "acme"/"some-model" pair and every assertion about WHICH
// value survived was actually observing the self-heal fallback, not the
// scoped-write logic under test.
func addTestProvider(t *testing.T, a *appPkg.App) {
	t.Helper()
	payload, err := json.Marshal(AddCustomProviderPayload{
		ID:      "acme",
		BaseURL: "https://acme.example.invalid/v1",
		Type:    "openai-compat",
		Models: []CustomModelPayload{
			{ID: "acme-large-v1", Name: "Acme Large v1", ContextWindow: 128000},
			{ID: "small-global", Name: "Small Global", ContextWindow: 32000},
			{ID: "small-workspace", Name: "Small Workspace", ContextWindow: 32000},
			{ID: "large-global", Name: "Large Global", ContextWindow: 128000},
			{ID: "large-workspace", Name: "Large Workspace", ContextWindow: 128000},
		},
	})
	require.NoError(t, err)
	client := newTestClient()
	handleAddCustomProvider(a, client, WSMessage{ID: "seed", Type: CmdAddCustomProvider, Payload: payload})
}

func TestSetScopedModel_WritesGlobalAndIsReflectedInGet(t *testing.T) {
	a := newAttachmentsTestApp(t, t.TempDir(), t.TempDir())
	store := a.Store()
	addTestProvider(t, a)

	setPayload, err := json.Marshal(SetScopedModelPayload{
		Scope:    "global",
		Slot:     "smart",
		Provider: "acme",
		Model:    "acme-large-v1",
	})
	require.NoError(t, err)
	handleSetScopedModel(a, newTestClient(), WSMessage{ID: "c1", Type: CmdSetScopedModel, Payload: setPayload})

	// On-disk, at the scope actually written.
	onDisk, err := store.ReadAllModelsAtScope(config.ScopeGlobal)
	require.NoError(t, err)
	require.NotNil(t, onDisk[config.SelectedModelTypeSmart])
	require.Equal(t, "acme", onDisk[config.SelectedModelTypeSmart].Provider)
	require.Equal(t, "acme-large-v1", onDisk[config.SelectedModelTypeSmart].Model)

	// The read API reports it as both the global value AND the effective
	// value (nothing at workspace to shadow it).
	wire, err := buildScopedModelsWire(a)
	require.NoError(t, err)
	require.NotNil(t, wire.Smart.Global)
	require.Equal(t, "acme", wire.Smart.Global.Provider)
	require.Equal(t, "acme-large-v1", wire.Smart.Global.Model)
	require.Nil(t, wire.Smart.Workspace)
	require.NotNil(t, wire.Smart.Effective)
	require.Equal(t, "acme-large-v1", wire.Smart.Effective.Model)
	require.Equal(t, "global", wire.Smart.EffectiveScope)
}

func TestSetScopedModel_WorkspaceShadowsGlobal(t *testing.T) {
	dataDir := t.TempDir()
	workingDir := t.TempDir()
	a := newAttachmentsTestApp(t, workingDir, dataDir)
	store := a.Store()
	require.True(t, store.HasWorkspaceConfig(), "test app must resolve a workspace config path")
	addTestProvider(t, a)

	globalPayload, err := json.Marshal(SetScopedModelPayload{
		Scope: "global", Slot: "fast", Provider: "acme", Model: "small-global",
	})
	require.NoError(t, err)
	handleSetScopedModel(a, newTestClient(), WSMessage{ID: "c1", Type: CmdSetScopedModel, Payload: globalPayload})

	workspacePayload, err := json.Marshal(SetScopedModelPayload{
		Scope: "workspace", Slot: "fast", Provider: "acme", Model: "small-workspace",
	})
	require.NoError(t, err)
	handleSetScopedModel(a, newTestClient(), WSMessage{ID: "c2", Type: CmdSetScopedModel, Payload: workspacePayload})

	wire, err := buildScopedModelsWire(a)
	require.NoError(t, err)
	require.NotNil(t, wire.Fast.Global)
	require.Equal(t, "small-global", wire.Fast.Global.Model)
	require.NotNil(t, wire.Fast.Workspace)
	require.Equal(t, "small-workspace", wire.Fast.Workspace.Model)
	require.NotNil(t, wire.Fast.Effective)
	require.Equal(t, "small-workspace", wire.Fast.Effective.Model, "workspace must win over global")
	require.Equal(t, "workspace", wire.Fast.EffectiveScope)
}

func TestClearScopedModel_FallsBackToOtherScope(t *testing.T) {
	a := newAttachmentsTestApp(t, t.TempDir(), t.TempDir())
	addTestProvider(t, a)

	globalPayload, err := json.Marshal(SetScopedModelPayload{
		Scope: "global", Slot: "smart", Provider: "acme", Model: "large-global",
	})
	require.NoError(t, err)
	handleSetScopedModel(a, newTestClient(), WSMessage{ID: "c1", Type: CmdSetScopedModel, Payload: globalPayload})

	workspacePayload, err := json.Marshal(SetScopedModelPayload{
		Scope: "workspace", Slot: "smart", Provider: "acme", Model: "large-workspace",
	})
	require.NoError(t, err)
	handleSetScopedModel(a, newTestClient(), WSMessage{ID: "c2", Type: CmdSetScopedModel, Payload: workspacePayload})

	before, err := buildScopedModelsWire(a)
	require.NoError(t, err)
	require.Equal(t, "large-workspace", before.Smart.Effective.Model)

	clearPayload, err := json.Marshal(ClearScopedModelPayload{Scope: "workspace", Slot: "smart"})
	require.NoError(t, err)
	handleClearScopedModel(a, newTestClient(), WSMessage{ID: "c3", Type: CmdClearScopedModel, Payload: clearPayload})

	after, err := buildScopedModelsWire(a)
	require.NoError(t, err)
	require.Nil(t, after.Smart.Workspace, "workspace override must be gone")
	require.NotNil(t, after.Smart.Global, "global value must be untouched")
	require.Equal(t, "large-global", after.Smart.Global.Model)
	require.NotNil(t, after.Smart.Effective)
	require.Equal(t, "large-global", after.Smart.Effective.Model, "must fall back to global once workspace is cleared")
	require.Equal(t, "global", after.Smart.EffectiveScope)
}

func TestClearScopedModel_MissingKeyIsNoOp(t *testing.T) {
	a := newAttachmentsTestApp(t, t.TempDir(), t.TempDir())

	clearPayload, err := json.Marshal(ClearScopedModelPayload{Scope: "workspace", Slot: "reviewer"})
	require.NoError(t, err)

	client := newTestClient()
	handleClearScopedModel(a, client, WSMessage{ID: "c1", Type: CmdClearScopedModel, Payload: clearPayload})

	select {
	case raw := <-client.SendChan():
		var resp WSMessage
		require.NoError(t, json.Unmarshal(raw, &resp))
		require.Empty(t, resp.Error, "clearing an already-unset slot must succeed, not error")
	default:
		t.Fatal("expected a reply on the client's send channel")
	}
}

func TestSetScopedModel_PreservesOptionsOnlyForSameProviderModel(t *testing.T) {
	a := newAttachmentsTestApp(t, t.TempDir(), t.TempDir())
	addTestProvider(t, a)

	temperature, topP, frequencyPenalty, presencePenalty := 0.4, 0.8, 0.2, -0.1
	topK := int64(12)
	original := config.SelectedModel{
		Provider: "acme", Model: "acme-large-v1", ReasoningEffort: "low",
		ServiceTier: "fast", Think: true, MaxTokens: 4096,
		Temperature: &temperature, TopP: &topP, TopK: &topK,
		FrequencyPenalty: &frequencyPenalty, PresencePenalty: &presencePenalty,
		ProviderOptions: map[string]any{"reasoning": map[string]any{"budget": float64(3000)}},
	}
	require.NoError(t, a.Store().UpdatePreferredModel(config.ScopeGlobal, config.SelectedModelTypeSmart, original))

	set := func(model, effort string) {
		t.Helper()
		payload, err := json.Marshal(SetScopedModelPayload{
			Scope: "global", Slot: "smart", Provider: "acme", Model: model, ReasoningEffort: effort,
		})
		require.NoError(t, err)
		handleSetScopedModel(a, newTestClient(), WSMessage{ID: "set", Type: CmdSetScopedModel, Payload: payload})
	}

	// Breaking mutation: omitting the same-provider/model copy drops service tier and provider options.
	set(original.Model, "high")
	models, err := a.Store().ReadAllModelsAtScope(config.ScopeGlobal)
	require.NoError(t, err)
	expected := original
	expected.ReasoningEffort = "high"
	require.Equal(t, expected, *models[config.SelectedModelTypeSmart])

	set("small-global", "medium")
	models, err = a.Store().ReadAllModelsAtScope(config.ScopeGlobal)
	require.NoError(t, err)
	require.Equal(t, config.SelectedModel{
		Provider: "acme", Model: "small-global", ReasoningEffort: "medium",
	}, *models[config.SelectedModelTypeSmart], "switching models must not inherit the old model's options")
}

// Breaking mutation: removing from ScopeGlobal alone leaves the workspace entry; dropping the blank check in
// ReadAllModelsAtScope or readRecentModelsAtScope fails the first write.
func TestRemoveRecentModel_LeavesBothScopes(t *testing.T) {
	dataDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dataDir, "rush.json"), []byte(" \n"), 0o600))
	t.Cleanup(config.SetKtavAutoMigrateForTest(false))
	a := newAttachmentsTestApp(t, t.TempDir(), dataDir)
	addTestProvider(t, a)
	for _, scope := range []string{"workspace", "global"} {
		payload, err := json.Marshal(SetScopedModelPayload{Scope: scope, Slot: "smart", Provider: "acme", Model: "shared"})
		require.NoError(t, err)
		client := newTestClient()
		handleSetScopedModel(a, client, WSMessage{ID: "set", Type: CmdSetScopedModel, Payload: payload})
		var reply WSMessage
		require.NoError(t, json.Unmarshal(<-client.SendChan(), &reply))
		require.NotEqual(t, EventError, reply.Type, reply.Error)
	}
	shown := func() bool {
		return slices.ContainsFunc(a.Store().Config().RecentModels[config.SelectedModelTypeSmart], func(m config.SelectedModel) bool {
			return m.Model == "shared"
		})
	}
	require.True(t, shown())

	payload, err := json.Marshal(wire.RemoveRecentModelPayload{ModelType: "smart", Provider: "acme", Model: "shared"})
	require.NoError(t, err)
	handleRemoveRecentModel(a, newTestClient(), WSMessage{ID: "remove", Type: wire.CmdRemoveRecentModel, Payload: payload})
	require.False(t, shown())
}

func TestSetScopedModel_ReloadFailureReturnsErrorAfterGlobalWrite(t *testing.T) {
	workingDir := t.TempDir()
	dataDir := t.TempDir()
	workspacePath := filepath.Join(dataDir, "rush.json")
	require.NoError(t, os.WriteFile(workspacePath, []byte(`{}`), 0o600))
	t.Cleanup(config.SetKtavAutoMigrateForTest(false))
	a := newAttachmentsTestApp(t, workingDir, dataDir)
	store := a.Store()
	addTestProvider(t, a)

	for _, selection := range []SetScopedModelPayload{
		{Scope: "global", Slot: "smart", Provider: "acme", Model: "large-global", ReasoningEffort: "low"},
		{Scope: "workspace", Slot: "smart", Provider: "acme", Model: "large-workspace"},
	} {
		payload, err := json.Marshal(selection)
		require.NoError(t, err)
		handleSetScopedModel(a, newTestClient(), WSMessage{ID: "seed", Type: CmdSetScopedModel, Payload: payload})
	}
	require.Equal(t, "large-workspace", store.Config().Models[config.SelectedModelTypeSmart].Model, "workspace model must be effective before the failed reload")

	workspaceBytes, err := os.ReadFile(workspacePath)
	require.NoError(t, err)
	var workspaceConfig map[string]any
	require.NoError(t, json.Unmarshal(workspaceBytes, &workspaceConfig))
	workspaceConfig["context_windows"] = map[string]any{"acme/large-workspace": "bad"}
	workspaceBytes, err = json.Marshal(workspaceConfig)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(workspacePath, workspaceBytes, 0o600))

	client := newTestClient()
	payload, err := json.Marshal(SetScopedModelPayload{
		Scope: "global", Slot: "smart", Provider: "acme", Model: "large-global", ReasoningEffort: "high",
	})
	require.NoError(t, err)
	handleSetScopedModel(a, client, WSMessage{ID: "failed-reload", Type: CmdSetScopedModel, Payload: payload})

	var response WSMessage
	require.NoError(t, json.Unmarshal(<-client.SendChan(), &response))
	// Breaking mutation: discarding the failed reload error returns success after only committing the global write.
	require.Equal(t, EventError, response.Type)
	require.Contains(t, response.Error, "failed to reload in-memory state")
	globalModels, err := store.ReadAllModelsAtScope(config.ScopeGlobal)
	require.NoError(t, err)
	require.Equal(t, "high", globalModels[config.SelectedModelTypeSmart].ReasoningEffort, "global write must be committed despite reload failure")
	require.Equal(t, "large-workspace", store.Config().Models[config.SelectedModelTypeSmart].Model, "failed reload must preserve the effective workspace selection")

	clearClient := newTestClient()
	clearPayload, err := json.Marshal(ClearScopedModelPayload{Scope: "global", Slot: "smart"})
	require.NoError(t, err)
	handleClearScopedModel(a, clearClient, WSMessage{ID: "failed-clear-reload", Type: CmdClearScopedModel, Payload: clearPayload})

	var clearResponse WSMessage
	require.NoError(t, json.Unmarshal(<-clearClient.SendChan(), &clearResponse))
	// Breaking mutation: swallowing a failed reload after removing a models key reports success.
	require.Equal(t, EventError, clearResponse.Type)
	require.Contains(t, clearResponse.Error, "failed to reload in-memory state")
	globalModels, err = store.ReadAllModelsAtScope(config.ScopeGlobal)
	require.NoError(t, err)
	require.Nil(t, globalModels[config.SelectedModelTypeSmart], "global model must be absent on disk despite the failed reload")
	require.Equal(t, "large-workspace", store.Config().Models[config.SelectedModelTypeSmart].Model, "failed clear reload must preserve the effective workspace selection")
}

func TestSetScopedModel_RejectsUnknownScope(t *testing.T) {
	a := newAttachmentsTestApp(t, t.TempDir(), t.TempDir())

	payload, err := json.Marshal(SetScopedModelPayload{
		Scope: "not-a-real-scope", Slot: "smart", Provider: "acme", Model: "m",
	})
	require.NoError(t, err)

	client := newTestClient()
	handleSetScopedModel(a, client, WSMessage{ID: "c1", Type: CmdSetScopedModel, Payload: payload})

	raw := <-client.SendChan()
	var resp WSMessage
	require.NoError(t, json.Unmarshal(raw, &resp))
	require.Equal(t, EventError, resp.Type)
	require.NotEmpty(t, resp.Error)
}
