package ping

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"charm.land/fantasy"
	"charm.land/fantasy/providers/openaicompat"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/contract/agentcall"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/modelkit"
	"github.com/PHPCraftdream/rush/internal/config"
	"github.com/PHPCraftdream/rush/internal/kit/sync/csync"
	"github.com/PHPCraftdream/rush/internal/kit/sys/env"
	"github.com/PHPCraftdream/rush/internal/kit/sys/machinelock"
	"github.com/stretchr/testify/require"
)

// Revert check: pass 0 instead of limit to requestlimit.NewProvider.
func TestPingProviderTimesOutWhileWaitingForSharedRequestSlot(t *testing.T) {
	t.Setenv("RUSH_GLOBAL_DATA", t.TempDir())
	t.Setenv("RUSH_GLOBAL_CONFIG", t.TempDir())
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusBadGateway)
	}))
	t.Cleanup(server.Close)
	store := config.NewTestStoreWithResolver(&config.Config{
		Options:   &config.Options{MaxConcurrentRequests: map[string]int{"ping-queue-probe": 1}},
		Providers: csync.NewMapFrom(map[string]config.ProviderConfig{}),
	}, config.NewShellVariableResolver(env.NewFromMap(map[string]string{})))
	pc := config.ProviderConfig{ID: "ping-queue-probe", Type: openaicompat.Name, APIKey: "k", BaseURL: server.URL}
	selected := &config.SelectedModel{Provider: pc.ID, Model: "fixture"}
	p, err := buildPingProvider(t.Context(), store, store.Config(), pc, selected, t.TempDir())
	require.NoError(t, err)
	lm, err := p.LanguageModel(t.Context(), selected.Model)
	require.NoError(t, err)
	held, err := machinelock.AcquireRequestSlot(t.Context(), filepath.Dir(config.GlobalConfigData()), pc.ID, 1, nil, nil)
	require.NoError(t, err)
	if held != nil {
		defer held()
	}
	waited := make(chan string, 1)
	ctx, cancel := context.WithTimeout(agentcall.WithRateLimitNotifySink(t.Context(), pingWaitWriter(waited)), time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := lm.Generate(ctx, fantasy.Call{}); done <- err }()
	select {
	case got := <-waited:
		require.Equal(t, "Waiting for provider ping-queue-probe request slot...", strings.Join(strings.Fields(got), " "))
	case <-ctx.Done():
		t.Fatal("ping did not notify while waiting for its shared provider slot")
	}
	select {
	case err := <-done:
		require.ErrorIs(t, err, context.DeadlineExceeded)
	case <-time.After(5 * time.Second):
		t.Fatal("ping did not stop waiting after its context timed out")
	}
	require.Zero(t, requests.Load(), "a ping that times out in the queue must not reach upstream")
}

type pingWaitWriter chan string

func (w pingWaitWriter) Write(p []byte) (int, error) {
	select {
	case w <- string(p):
	default:
	}
	return len(p), nil
}

// REVERT-CHECK: dropping WithOpenCodeSessionHeader in buildPingProviderRaw
// must fail this test (the gateway rejects a request without the header).
func TestPingProviderSendsOpenCodeSessionHeader(t *testing.T) {
	t.Setenv("RUSH_GLOBAL_DATA", t.TempDir())
	t.Setenv("RUSH_GLOBAL_CONFIG", t.TempDir())
	var mu sync.Mutex
	var sessions []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		sessions = append(sessions, r.Header.Get(modelkit.OpenCodeSessionHeader))
		mu.Unlock()
		w.WriteHeader(http.StatusBadRequest)
	}))
	t.Cleanup(server.Close)

	store := config.NewTestStoreWithResolver(&config.Config{
		Options:   &config.Options{},
		Providers: csync.NewMapFrom(map[string]config.ProviderConfig{}),
	}, config.NewShellVariableResolver(env.NewFromMap(map[string]string{})))
	providerCfg := config.ProviderConfig{ID: "opencode-go", Type: openaicompat.Name, APIKey: "k", BaseURL: server.URL}
	modelCfg := &config.SelectedModel{Provider: "opencode-go", Model: "deepseek-v4.1-flash"}

	p, err := buildPingProviderRaw(t.Context(), store, providerCfg, modelCfg, t.TempDir())
	require.NoError(t, err)
	lm, err := p.LanguageModel(t.Context(), "deepseek-v4.1-flash")
	require.NoError(t, err)
	_, err = lm.Generate(t.Context(), fantasy.Call{Prompt: fantasy.Prompt{fantasy.NewUserMessage("ping")}})
	require.Error(t, err)

	mu.Lock()
	defer mu.Unlock()
	require.NotEmpty(t, sessions, "the ping must reach the server")
	for _, s := range sessions {
		require.Equal(t, modelkit.OpenCodeProcessSessionID(), s)
	}
}

// Reusing a model must not reuse the authority to dispatch it.
func TestPingRechecksConsentOnReusedModel(t *testing.T) {
	t.Setenv("RUSH_GLOBAL_DATA", t.TempDir())
	t.Setenv("RUSH_GLOBAL_CONFIG", t.TempDir())
	t.Setenv("RUSH_PROVIDER_CACHE_ONLY", "1")
	t.Cleanup(config.SetProjectConsentRequired(true))
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusBadRequest)
	}))
	t.Cleanup(server.Close)
	root, dataDir := t.TempDir(), t.TempDir()
	doc := fmt.Sprintf(`{"disable_default_providers":true,"providers":{"proj":{
		"id":"proj","type":"openai-compat","base_url":%q,"api_key":"k","discover_models":false,
		"models":[{"id":"ping-model","context_window":200000,"default_max_tokens":1000}]
	}}}`, server.URL)
	require.NoError(t, os.WriteFile(filepath.Join(root, "rush.json"), []byte(doc), 0o600))
	pending, err := config.PendingProjectCommands(root, dataDir)
	require.NoError(t, err)
	require.NotEmpty(t, pending)
	require.NoError(t, config.ApproveProjectCommands(root, dataDir, pending))
	store, err := config.Load(root, dataDir, false)
	require.NoError(t, err)
	cfg := store.Config()
	pc, ok := cfg.Providers.Get("proj")
	require.True(t, ok)
	require.NotNil(t, cfg.ProviderAdmission(pc.ID))
	ctx := t.Context()
	selected := &config.SelectedModel{Provider: pc.ID, Model: "ping-model"}
	p, err := buildPingProvider(ctx, store, cfg, pc, selected, root)
	require.NoError(t, err)
	lm, err := p.LanguageModel(ctx, selected.Model)
	require.NoError(t, err)
	call := fantasy.Call{Prompt: fantasy.Prompt{fantasy.NewUserMessage("ping")}}
	_, err = lm.Generate(ctx, call)
	require.Error(t, err, "the fixture rejects the approved request at the server")
	before := requests.Load()
	require.Positive(t, before)

	removed, err := config.RevokeProjectCommands(root, dataDir)
	require.NoError(t, err)
	require.Positive(t, removed)
	_, err = lm.Stream(ctx, call)
	require.True(t, modelkit.IsProviderAdmissionDenied(err), "reused model must deny before dispatch: %v", err)
	_, err = buildPingProvider(ctx, store, cfg, pc, selected, root)
	require.True(t, modelkit.IsProviderAdmissionDenied(err), "rebuild must also deny: %v", err)
	require.Equal(t, before, requests.Load())
}
