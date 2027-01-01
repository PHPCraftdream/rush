package wsconfig

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/PHPCraftdream/rush/internal/app"
	"github.com/PHPCraftdream/rush/internal/config"
	wirePkg "github.com/PHPCraftdream/rush/internal/serve/server/wire"
	"github.com/stretchr/testify/require"
)

func TestSkillsPathPersistenceFailuresDoNotMutateMemory(t *testing.T) {
	for _, tc := range []struct {
		name string
		run  func(*app.App, *Client)
	}{
		{"add", func(a *app.App, c *Client) {
			p, _ := json.Marshal(AddSkillsPathPayload{Path: "extra-skills"})
			handleAddSkillsPath(a, c, WSMessage{ID: "skills", Payload: p})
		}},
		{"remove", func(a *app.App, c *Client) {
			p, _ := json.Marshal(RemoveSkillsPathPayload{Path: "kept-skills"})
			handleRemoveSkillsPath(a, c, WSMessage{ID: "skills", Payload: p})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newAttachmentsTestApp(t, t.TempDir(), t.TempDir())
			store := a.Store()
			paths := []string{"kept-skills"}
			require.NoError(t, store.SetConfigField(config.ScopeGlobal, "options.skills_paths", paths))
			paths = append([]string(nil), store.Config().Options.SkillsPaths...)
			blockConfigWrites(t, store)
			c := newTestClient()
			tc.run(a, c)
			reply := readTestReply(t, c)
			require.Equal(t, EventError, reply.Type)
			require.Equal(t, config.ErrSettingsLocked.Error(), reply.Error)
			require.Equal(t, paths, store.Config().Options.SkillsPaths)
			assertNoConfigBroadcast(t, c)
		})
	}
}

// Breaks when readGlobalSkillsPaths returns store.Config().Options.SkillsPaths.
func TestSkillsPathAddRemoveThroughWSRouter(t *testing.T) {
	project := t.TempDir()
	projectPath := filepath.Join(project, ".agents", "skills")
	otherProjectPath := filepath.Join(t.TempDir(), ".rush", "skills")
	addedPath := filepath.Join(t.TempDir(), "added-skills")
	for _, path := range []string{projectPath, otherProjectPath, addedPath} {
		require.NoError(t, os.MkdirAll(path, 0o700))
	}
	for _, skill := range []struct{ base, name string }{{projectPath, "only-a"}, {addedPath, "added-skill"}} {
		dir := filepath.Join(skill.base, skill.name)
		require.NoError(t, os.MkdirAll(dir, 0o700))
		doc := "---\nname: " + skill.name + "\ndescription: regression skill\n---\nbody\n"
		require.NoError(t, os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte(doc), 0o600))
	}
	a := newAttachmentsTestApp(t, project, t.TempDir())
	store := a.Store()
	require.NoError(t, store.SetConfigField(config.ScopeGlobal, "options.skills_paths", []string{otherProjectPath}))
	configPath, err := store.ConfigPath(config.ScopeGlobal)
	require.NoError(t, err)
	client := newTestClient()

	add, err := json.Marshal(AddSkillsPathPayload{Path: addedPath})
	require.NoError(t, err)
	dispatchSkillsPathCommand(t, a, client, wirePkg.CmdAddSkillsPath, add)
	configWire, ok := BuildConfigWire(a)
	require.True(t, ok)
	require.Equal(t, []string{otherProjectPath, addedPath}, configWire.SkillsPaths)
	snapshot := getSkillsThroughWSRouter(t, a)
	require.Contains(t, skillNames(snapshot), "only-a")
	require.Contains(t, skillNames(snapshot), "added-skill")

	removeDiscovered, err := json.Marshal(RemoveSkillsPathPayload{Path: projectPath})
	require.NoError(t, err)
	dispatchSkillsPathCommand(t, a, client, wirePkg.CmdRemoveSkillsPath, removeDiscovered)
	require.Equal(t, []string{otherProjectPath, addedPath}, readPersistedSkillsPaths(t, configPath))

	removeAdded, err := json.Marshal(RemoveSkillsPathPayload{Path: addedPath})
	require.NoError(t, err)
	dispatchSkillsPathCommand(t, a, client, wirePkg.CmdRemoveSkillsPath, removeAdded)
	require.Equal(t, []string{otherProjectPath}, readPersistedSkillsPaths(t, configPath))
	require.Contains(t, store.Config().Options.SkillsPaths, projectPath)
	snapshot = getSkillsThroughWSRouter(t, a)
	require.Contains(t, skillNames(snapshot), "only-a")
	require.NotContains(t, skillNames(snapshot), "added-skill")

	removeOtherProject, err := json.Marshal(RemoveSkillsPathPayload{Path: otherProjectPath})
	require.NoError(t, err)
	dispatchSkillsPathCommand(t, a, client, wirePkg.CmdRemoveSkillsPath, removeOtherProject)
	require.Empty(t, readPersistedSkillsPaths(t, configPath))
	require.Contains(t, store.Config().Options.SkillsPaths, projectPath)
}

// Breaks when readGlobalSkillsPaths decodes an empty file.
func TestGlobalSkillsPathsOfAnEmptyFileAreEmpty(t *testing.T) {
	a := newAttachmentsTestApp(t, t.TempDir(), t.TempDir())
	configPath, err := a.Store().ConfigPath(config.ScopeGlobal)
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Dir(configPath), 0o700))
	require.NoError(t, os.WriteFile(configPath, []byte("\n"), 0o600))
	paths, err := readGlobalSkillsPaths(a.Store())
	require.NoError(t, err)
	require.Empty(t, paths)
}

// Breaks when Dispatch runs get_skills with run instead of runSkills.
func TestSkillsCommandsWaitForTheEarlierOne(t *testing.T) {
	a := newAttachmentsTestApp(t, t.TempDir(), t.TempDir())
	client := newTestClient()
	release := make(chan struct{})
	client.DispatchOrdered("earlier", "", "config:skills", func() { <-release })
	require.True(t, Dispatch(context.Background(), a, client, wirePkg.WSMessage{ID: "later", Type: wirePkg.CmdGetSkills}))
	select {
	case raw := <-client.SendChan():
		close(release)
		t.Fatalf("answered before the earlier command: %s", raw)
	case <-time.After(2 * time.Second):
	}
	close(release)
	require.Equal(t, "later", awaitTestReply(t, client).ID)
}

func dispatchSkillsPathCommand(t *testing.T, a *app.App, client *Client, command string, payload []byte) {
	t.Helper()
	id := "skills-path-command"
	require.True(t, Dispatch(context.Background(), a, client, wirePkg.WSMessage{ID: id, Type: command, Payload: payload}))
	reply := awaitTestReply(t, client)
	require.Equal(t, id, reply.ID)
	require.Equal(t, EventResponse, reply.Type)
}

func getSkillsThroughWSRouter(t *testing.T, a *app.App) wirePkg.SkillsSnapshot {
	t.Helper()
	client := newTestClient()
	require.True(t, Dispatch(context.Background(), a, client, wirePkg.WSMessage{ID: "get-skills", Type: wirePkg.CmdGetSkills}))
	reply := awaitTestReply(t, client)
	require.Equal(t, wirePkg.EventSkills, reply.Type)
	var snapshot wirePkg.SkillsSnapshot
	require.NoError(t, json.Unmarshal(reply.Payload, &snapshot))
	return snapshot
}

// awaitTestReply waits for a handler that runs on a worker.
func awaitTestReply(t *testing.T, c *Client) WSMessage {
	t.Helper()
	select {
	case raw := <-c.SendChan():
		var reply WSMessage
		require.NoError(t, json.Unmarshal(raw, &reply))
		return reply
	case <-time.After(30 * time.Second):
		t.Fatal("handler did not reply")
		return WSMessage{}
	}
}

func skillNames(snapshot wirePkg.SkillsSnapshot) []string {
	names := make([]string, 0, len(snapshot.Skills))
	for _, skill := range snapshot.Skills {
		names = append(names, skill.Name)
	}
	return names
}

func readPersistedSkillsPaths(t *testing.T, configPath string) []string {
	t.Helper()
	data, err := config.ReadConfigDocumentLight(configPath)
	require.NoError(t, err)
	var document struct {
		Options struct {
			SkillsPaths []string `json:"skills_paths"`
		} `json:"options"`
	}
	require.NoError(t, json.Unmarshal(data, &document))
	return document.Options.SkillsPaths
}

func TestCustomProviderPersistenceFailuresDoNotMutateMemory(t *testing.T) {
	t.Run("add", func(t *testing.T) {
		a := newAttachmentsTestApp(t, t.TempDir(), t.TempDir())
		store := a.Store()
		blockConfigWrites(t, store)
		payload, err := json.Marshal(AddCustomProviderPayload{ID: "failed-custom", BaseURL: "https://example.invalid/v1", Type: "openai-compat", Models: []CustomModelPayload{{ID: "m", Name: "Model"}}})
		require.NoError(t, err)
		c := newTestClient()
		handleAddCustomProvider(a, c, WSMessage{ID: "provider", Payload: payload})
		reply := readTestReply(t, c)
		require.Equal(t, EventError, reply.Type)
		require.Equal(t, config.ErrSettingsLocked.Error(), reply.Error)
		_, exists := store.Config().Providers.Get("failed-custom")
		require.False(t, exists)
		assertNoConfigBroadcast(t, c)
	})

	t.Run("rename rejects existing target without overwriting it", func(t *testing.T) {
		a := newAttachmentsTestApp(t, t.TempDir(), t.TempDir())
		store := a.Store()
		for _, provider := range []config.ProviderConfig{
			{ID: "before", Name: "Before", BaseURL: "https://before.example.invalid/v1"},
			{ID: "after", Name: "Existing", BaseURL: "https://existing.example.invalid/v1"},
		} {
			payload, err := json.Marshal(AddCustomProviderPayload{ID: provider.ID, Name: provider.Name, BaseURL: provider.BaseURL, Type: "openai-compat", Models: []CustomModelPayload{{ID: "m", Name: "Model"}}})
			require.NoError(t, err)
			seedClient := newTestClient()
			handleAddCustomProvider(a, seedClient, WSMessage{ID: "seed", Payload: payload})
			require.Equal(t, EventResponse, readTestReply(t, seedClient).Type)
		}

		payload, err := json.Marshal(UpdateCustomProviderPayload{OldID: "before", ID: "after", Name: "Replacement", BaseURL: "https://replacement.example.invalid/v1", Type: "openai-compat"})
		require.NoError(t, err)
		c := newTestClient()
		handleUpdateCustomProvider(a, c, WSMessage{ID: "rename", Payload: payload})

		reply := readTestReply(t, c)
		require.Equal(t, EventError, reply.Type)
		require.Contains(t, reply.Error, `provider "after" already exists`)
		before, exists := store.Config().Providers.Get("before")
		require.True(t, exists)
		require.Equal(t, "Before", before.Name)
		after, exists := store.Config().Providers.Get("after")
		require.True(t, exists)
		require.Equal(t, "Existing", after.Name)
		assertNoConfigBroadcast(t, c)
	})

	t.Run("update rename preserves old key", func(t *testing.T) {
		a := newAttachmentsTestApp(t, t.TempDir(), t.TempDir())
		store := a.Store()
		oldProvider := config.ProviderConfig{ID: "before", Name: "Before", BaseURL: "https://before.example.invalid/v1"}
		seed, err := json.Marshal(AddCustomProviderPayload{ID: oldProvider.ID, Name: oldProvider.Name, BaseURL: oldProvider.BaseURL, Type: "openai-compat", Models: []CustomModelPayload{{ID: "m", Name: "Model"}}})
		require.NoError(t, err)
		seedClient := newTestClient()
		handleAddCustomProvider(a, seedClient, WSMessage{ID: "seed", Payload: seed})
		require.Equal(t, EventResponse, readTestReply(t, seedClient).Type)
		oldProvider, exists := store.Config().Providers.Get("before")
		require.True(t, exists)
		blockConfigWrites(t, store)
		payload, err := json.Marshal(UpdateCustomProviderPayload{OldID: "before", ID: "after", Name: "After", BaseURL: "https://after.example.invalid/v1", Type: "openai-compat"})
		require.NoError(t, err)
		c := newTestClient()
		handleUpdateCustomProvider(a, c, WSMessage{ID: "provider", Payload: payload})
		reply := readTestReply(t, c)
		require.Equal(t, EventError, reply.Type)
		require.Equal(t, config.ErrSettingsLocked.Error(), reply.Error)
		got, exists := store.Config().Providers.Get("before")
		require.True(t, exists, "failed rename must preserve the old provider key")
		require.Equal(t, oldProvider.ID, got.ID)
		require.Equal(t, oldProvider.Name, got.Name)
		_, exists = store.Config().Providers.Get("after")
		require.False(t, exists, "failed rename must not add the new provider key")
		assertNoConfigBroadcast(t, c)
	})

	t.Run("remove preserves provider", func(t *testing.T) {
		a := newAttachmentsTestApp(t, t.TempDir(), t.TempDir())
		store := a.Store()
		provider := config.ProviderConfig{ID: "kept", Name: "Kept", BaseURL: "https://kept.example.invalid/v1"}
		seed, err := json.Marshal(AddCustomProviderPayload{ID: provider.ID, Name: provider.Name, BaseURL: provider.BaseURL, Type: "openai-compat", Models: []CustomModelPayload{{ID: "m", Name: "Model"}}})
		require.NoError(t, err)
		seedClient := newTestClient()
		handleAddCustomProvider(a, seedClient, WSMessage{ID: "seed", Payload: seed})
		require.Equal(t, EventResponse, readTestReply(t, seedClient).Type)
		provider, exists := store.Config().Providers.Get("kept")
		require.True(t, exists)
		blockConfigWrites(t, store)
		payload, err := json.Marshal(RemoveCustomProviderPayload{ID: "kept", Scope: "global"})
		require.NoError(t, err)
		c := newTestClient()
		handleRemoveCustomProvider(a, c, WSMessage{ID: "provider", Payload: payload})
		reply := readTestReply(t, c)
		require.Equal(t, EventError, reply.Type)
		require.Equal(t, config.ErrSettingsLocked.Error(), reply.Error)
		got, exists := store.Config().Providers.Get("kept")
		require.True(t, exists, "failed removal must preserve the provider")
		require.Equal(t, provider.ID, got.ID)
		require.Equal(t, provider.Name, got.Name)
		assertNoConfigBroadcast(t, c)
	})
}

func TestRemoveCustomProviderWithoutOverrideSucceeds(t *testing.T) {
	a := newAttachmentsTestApp(t, t.TempDir(), t.TempDir())
	store := a.Store()
	require.NoError(t, store.SetConfigField(config.ScopeGlobal, "options.debug", true))
	c := newTestClient()
	payload, err := json.Marshal(RemoveCustomProviderPayload{ID: "local-cli", Scope: "global"})
	require.NoError(t, err)

	handleRemoveCustomProvider(a, c, WSMessage{ID: "remove", Payload: payload})

	reply := readTestReply(t, c)
	require.Equal(t, EventResponse, reply.Type)
	require.Empty(t, reply.Error)
	_, exists := store.Config().Providers.Get("local-cli")
	require.False(t, exists, "successful removal must delete the provider from the live config")
	select {
	case <-c.Hub().ConfigBroadcastChan():
	default:
		t.Fatal("expected config broadcast after successful removal")
	}
	select {
	case raw := <-c.Hub().BroadcastChan():
		t.Fatalf("unexpected broadcast: %s", raw)
	default:
	}
}

func assertNoConfigBroadcast(t *testing.T, c *Client) {
	t.Helper()
	select {
	case <-c.Hub().ConfigBroadcastChan():
		t.Fatal("unexpected config broadcast")
	default:
	}
	select {
	case raw := <-c.Hub().BroadcastChan():
		t.Fatalf("unexpected broadcast: %s", raw)
	default:
	}
}

func blockConfigWrites(t *testing.T, store *config.ConfigStore) {
	t.Helper()
	require.NoError(t, store.LockSettings(config.ScopeGlobal, "test lock"))
}

func readTestReply(t *testing.T, c *Client) WSMessage {
	t.Helper()
	select {
	case raw := <-c.SendChan():
		var reply WSMessage
		require.NoError(t, json.Unmarshal(raw, &reply))
		return reply
	default:
		t.Fatal("handler did not reply")
		return WSMessage{}
	}
}
