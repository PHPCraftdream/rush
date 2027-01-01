package agent

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"charm.land/catwalk/pkg/catwalk"
	"charm.land/fantasy"
	"charm.land/fantasy/providers/openai"
	"github.com/PHPCraftdream/rush/internal/agent/prompt/skills"
	"github.com/PHPCraftdream/rush/internal/agent/provider/hyper"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/contract/agentcall"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/exec/sessionprompt"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/modelkit"
	"github.com/PHPCraftdream/rush/internal/agent/safety/notify"
	"github.com/PHPCraftdream/rush/internal/config"
	"github.com/PHPCraftdream/rush/internal/config/domains/oauth"
	"github.com/PHPCraftdream/rush/internal/kit/sync/pubsub"
	"github.com/stretchr/testify/require"
)

type c6IdentityModel struct {
	fantasy.LanguageModel
	tag string
}

func (m *c6IdentityModel) Provider() string { return "c6-test" }
func (m *c6IdentityModel) Model() string    { return m.tag }

type c6NotificationRecorder struct {
	notifications []notify.Notification
}

func (r *c6NotificationRecorder) Publish(_ pubsub.EventType, notification notify.Notification) {
	r.notifications = append(r.notifications, notification)
}

func c6ConfigureProvider(t *testing.T, coord *coordinator, providerID, modelID, apiKey string, token *oauth.Token) {
	t.Helper()
	coord.cfg.SetProviderRuntimeConfig(providerID, config.ProviderConfig{
		ID:         providerID,
		Type:       openai.Name,
		APIKey:     apiKey,
		OAuthToken: token,
		Models:     []catwalk.Model{{ID: modelID, DefaultMaxTokens: 321}},
	})
	coord.cfg.Config().Models[config.SelectedModelTypeSmart] = config.SelectedModel{
		Provider: providerID,
		Model:    modelID,
	}
	coord.cfg.Config().Models[config.SelectedModelTypeFast] = config.SelectedModel{
		Provider: providerID,
		Model:    modelID,
	}
}

func c6BuildModel(t *testing.T, coord *coordinator, isSubAgent bool) Model {
	t.Helper()
	cfg, _ := coord.cfg.Snapshot()
	smartCfg := cfg.Models[config.SelectedModelTypeSmart]
	fastCfg := cfg.Models[config.SelectedModelTypeFast]
	smart, _, err := coord.buildModelsFromCfg(t.Context(), cfg, smartCfg, fastCfg, isSubAgent)
	require.NoError(t, err)
	return smart
}

func c6SuccessResult() *fantasy.AgentResult {
	return agentResultWithText("fresh client succeeded")
}

func c6Unauthorized() error {
	return &fantasy.ProviderError{StatusCode: http.StatusUnauthorized, Message: "stale client"}
}

func TestRunSubAgent_401RebuildsPinnedSharedClient(t *testing.T) {
	env := testEnv(t)
	coord := newWorkerToolTestCoordinator(t, env, false)
	t.Setenv("C6_SUBAGENT_KEY", "new-key")
	providerID := "smart-provider"
	c6ConfigureProvider(t, coord, providerID, "pinned-model", "old-key", nil)
	providerCfg, ok := coord.cfg.Config().Providers.Get("fast-provider")
	require.True(t, ok)
	providerCfg.APIKey = "old-key"
	providerCfg.APIKeyTemplate = "$C6_SUBAGENT_KEY"
	coord.cfg.SetProviderRuntimeConfig("fast-provider", providerCfg)
	providerCfg, ok = coord.cfg.Config().Providers.Get(providerID)
	require.True(t, ok)
	providerCfg.APIKeyTemplate = "$C6_SUBAGENT_KEY"
	coord.cfg.SetProviderRuntimeConfig(providerID, providerCfg)

	oldModel := c6BuildModel(t, coord, true)
	oldClient := &c6IdentityModel{tag: "old-client"}
	oldModel.Model = oldClient
	parent, err := env.sessions.Create(t.Context(), "sub-agent auth retry")
	require.NoError(t, err)

	var calls []SessionAgentCall
	agent := &mockSessionAgent{model: oldModel}
	agent.runFunc = func(_ context.Context, call SessionAgentCall) (*fantasy.AgentResult, error) {
		calls = append(calls, call)
		if call.SmartModel == nil {
			return nil, c6Unauthorized()
		}
		if _, old := call.SmartModel.Model.(*c6IdentityModel); old {
			c6ConfigureProvider(t, coord, "replacement-provider", "replacement-model", "replacement-key", nil)
			return nil, c6Unauthorized()
		}
		return c6SuccessResult(), nil
	}
	coord.currentAgent = agent

	response, err := coord.runSubAgent(t.Context(), subAgentParams{
		Agent:          agent,
		SessionID:      parent.ID,
		AgentMessageID: "message",
		ToolCallID:     "tool",
		Prompt:         "run with the refreshed client",
		SessionTitle:   "auth retry child",
	})
	require.NoError(t, err)
	require.False(t, response.IsError)
	require.Len(t, calls, 2)
	firstClient, firstOld := calls[0].SmartModel.Model.(*c6IdentityModel)
	_, secondOld := calls[1].SmartModel.Model.(*c6IdentityModel)
	require.True(t, firstOld, "first client type: %T", calls[0].SmartModel.Model)
	require.Same(t, oldClient, firstClient)
	require.False(t, secondOld)
	require.Equal(t, "pinned-model", calls[1].SmartModel.ModelCfg.Model)
	require.Equal(t, "smart-provider", calls[1].SmartModel.ModelCfg.Provider)
	require.Equal(t, "replacement-provider", coord.cfg.Config().Models[config.SelectedModelTypeSmart].Provider)
	require.Equal(t, "replacement-model", coord.cfg.Config().Models[config.SelectedModelTypeSmart].Model)
}

func TestRuntimeAPIKeyRefreshPreservesReloadedProviderConfig(t *testing.T) {
	env := testEnv(t)
	coord := newWorkerToolTestCoordinator(t, env, false)
	t.Setenv("C6_REFRESHED_KEY", "fresh-key")
	const providerID = "smart-provider"
	c6ConfigureProvider(t, coord, providerID, "pinned-model", "stale-key", nil)

	stale, ok := coord.cfg.Config().Providers.Get(providerID)
	require.True(t, ok)
	stale.APIKeyTemplate = "$C6_REFRESHED_KEY"
	coord.cfg.SetProviderRuntimeConfig(providerID, stale)

	// Simulate a reload after the retry captured its provider snapshot.
	current, ok := coord.cfg.Config().Providers.Get(providerID)
	require.True(t, ok)
	current.BaseURL = "https://reloaded.example/v1"
	current.Disable = true
	current.Network = &config.NetworkConfig{Proxy: "http://proxy.example:8080"}
	current.Models = []catwalk.Model{{ID: "reloaded-model", DefaultMaxTokens: 456}}
	coord.cfg.SetProviderRuntimeConfig(providerID, current)

	require.True(t, coord.cfg.SetProviderRuntimeAPIKeyIfTemplate(providerID, stale.APIKeyTemplate, stale.APIKey, "fresh-key"))

	got, ok := coord.cfg.Config().Providers.Get(providerID)
	require.True(t, ok)
	require.Equal(t, "fresh-key", got.APIKey)
	require.Equal(t, current.BaseURL, got.BaseURL)
	require.Equal(t, current.Disable, got.Disable)
	require.Equal(t, current.Network, got.Network)
	require.Equal(t, current.Models, got.Models)
}

func TestRuntimeAPIKeyRefreshDoesNotOverwriteNewResolvedKey(t *testing.T) {
	env := testEnv(t)
	coord := newWorkerToolTestCoordinator(t, env, false)
	const providerID = "smart-provider"
	c6ConfigureProvider(t, coord, providerID, "pinned-model", "stale-key", nil)
	stale, ok := coord.cfg.Config().Providers.Get(providerID)
	require.True(t, ok)
	stale.APIKeyTemplate = "$KEY_TEMPLATE"
	coord.cfg.SetProviderRuntimeConfig(providerID, stale)

	current := stale
	current.APIKey = "newer-resolved-key"
	coord.cfg.SetProviderRuntimeConfig(providerID, current)

	require.False(t, coord.cfg.SetProviderRuntimeAPIKeyIfTemplate(providerID, stale.APIKeyTemplate, stale.APIKey, "late-key"))
	got, ok := coord.cfg.Config().Providers.Get(providerID)
	require.True(t, ok)
	require.Equal(t, "newer-resolved-key", got.APIKey)
}

func TestRunWithUnauthorizedRetry_RebuildFailuresAreTerminal(t *testing.T) {
	rebuildErr := errors.New("local rebuild failed")
	tests := []struct {
		name    string
		rebuild func() error
		want    error
	}{
		{name: "missing rebuild", want: errUnauthorizedRebuildUnavailable},
		{name: "failed rebuild", rebuild: func() error { return rebuildErr }, want: rebuildErr},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			env := testEnv(t)
			coord := newWorkerToolTestCoordinator(t, env, false)
			t.Setenv("C6_REBUILD_KEY", "new-key")
			c6ConfigureProvider(t, coord, "smart-provider", "retry-model", "old-key", nil)
			providerCfg, ok := coord.cfg.Config().Providers.Get("smart-provider")
			require.True(t, ok)
			providerCfg.APIKeyTemplate = "$C6_REBUILD_KEY"
			coord.cfg.SetProviderRuntimeConfig("smart-provider", providerCfg)
			coord.currentAgent = &mockSessionAgent{}

			calls := 0
			err := coord.runWithUnauthorizedRetry(t.Context(), providerCfg, func() error {
				calls++
				return c6Unauthorized()
			}, tc.rebuild)

			require.ErrorIs(t, err, tc.want)
			require.False(t, modelkit.IsUnauthorized(err))
			require.Equal(t, 1, calls)
		})
	}
}

func TestRunSubAgent_401CredentialedCallFailsClosed(t *testing.T) {
	env := testEnv(t)
	coord := newWorkerToolTestCoordinator(t, env, false)
	c6ConfigureProvider(t, coord, "operator-provider", "operator-model", "operator-key", nil)
	t.Setenv("C6_OPERATOR_KEY", "operator-new-key")
	operatorCfg, ok := coord.cfg.Config().Providers.Get("operator-provider")
	require.True(t, ok)
	operatorCfg.APIKeyTemplate = "$C6_OPERATOR_KEY"
	coord.cfg.SetProviderRuntimeConfig("operator-provider", operatorCfg)

	creds := &CredentialSet{
		Credentials: []Credential{{Provider: "tenant-provider", Type: ProviderTypeOpenAI, APIKey: "tenant-old"}},
		Models: map[Role]ModelChoice{
			RoleSmart: {Provider: "tenant-provider", Model: "tenant-model"},
		},
	}
	tenantModel, tenantProvider, err := coord.buildCredentialModel(t.Context(), coord.cfg.Config(), creds, creds.Models[RoleSmart])
	require.NoError(t, err)
	require.Equal(t, "tenant-provider", tenantProvider.ID)
	parent, err := env.sessions.Create(t.Context(), "credentialed auth retry")
	require.NoError(t, err)

	var calls int
	agent := &mockSessionAgent{model: tenantModel}
	agent.runFunc = func(_ context.Context, call SessionAgentCall) (*fantasy.AgentResult, error) {
		calls++
		require.Same(t, creds, call.Credentials)
		return nil, c6Unauthorized()
	}
	coord.currentAgent = agent

	response, err := coord.runSubAgent(withCallCredentials(t.Context(), creds), subAgentParams{
		Agent:          agent,
		SessionID:      parent.ID,
		AgentMessageID: "message",
		ToolCallID:     "tool",
		Prompt:         "do not cross the tenant boundary",
		SessionTitle:   "credentialed auth retry child",
	})
	require.NoError(t, err)
	require.True(t, response.IsError)
	require.Equal(t, 1, calls)
}

func TestSummarize_ProactiveRefreshRebuildsImmutableSnapshot(t *testing.T) {
	env := testEnv(t)
	coord := newWorkerToolTestCoordinator(t, env, false)
	oldToken := &oauth.Token{AccessToken: "old-token", ExpiresAt: time.Now().Add(-time.Hour).Unix()}
	c6ConfigureProvider(t, coord, "smart-provider", "summary-model", "old-key", oldToken)
	session, err := env.sessions.Create(t.Context(), "proactive summarize")
	require.NoError(t, err)
	snapshot, err := coord.buildSummarizeSnapshot(t.Context(), session.ID)
	require.NoError(t, err)
	snapshot.Model.Model = &c6IdentityModel{tag: "old-client"}
	oldClient := snapshot.Model.Model

	coord.refreshOAuth2TokenFn = func(_ context.Context, _ config.ProviderConfig) error {
		fresh := config.ProviderConfig{
			ID:         "smart-provider",
			Type:       openai.Name,
			APIKey:     "new-key",
			OAuthToken: &oauth.Token{AccessToken: "new-token", ExpiresAt: time.Now().Add(time.Hour).Unix()},
			Models:     []catwalk.Model{{ID: "summary-model", DefaultMaxTokens: 321}},
		}
		coord.cfg.SetProviderRuntimeConfig("smart-provider", fresh)
		return nil
	}
	var calls int
	agent := &mockSessionAgent{model: snapshot.Model}
	agent.summarizeFunc = func(_ context.Context, _ string, got *SummarizeSnapshot) error {
		calls++
		_, old := got.Model.Model.(*c6IdentityModel)
		require.False(t, old)
		return nil
	}
	coord.currentAgent = agent

	require.NoError(t, coord.Summarize(t.Context(), session.ID, snapshot))
	require.Equal(t, 1, calls)
	originalClient, originalOld := snapshot.Model.Model.(*c6IdentityModel)
	require.True(t, originalOld)
	require.Same(t, oldClient, originalClient)
}

func TestSummarize_401RebuildsPinnedClient(t *testing.T) {
	env := testEnv(t)
	coord := newWorkerToolTestCoordinator(t, env, false)
	oldToken := &oauth.Token{AccessToken: "old-token", ExpiresAt: time.Now().Add(time.Hour).Unix()}
	c6ConfigureProvider(t, coord, "smart-provider", "summary-model", "old-key", oldToken)
	session, err := env.sessions.Create(t.Context(), "401 summarize")
	require.NoError(t, err)
	snapshot, err := coord.buildSummarizeSnapshot(t.Context(), session.ID)
	require.NoError(t, err)
	oldClient := &c6IdentityModel{tag: "old-client"}
	snapshot.Model.Model = oldClient
	coord.refreshOAuth2TokenFn = func(_ context.Context, _ config.ProviderConfig) error {
		c6ConfigureProvider(t, coord, "replacement-provider", "replacement-model", "replacement-key", nil)
		fresh := config.ProviderConfig{
			ID:         "smart-provider",
			Type:       openai.Name,
			APIKey:     "new-key",
			OAuthToken: &oauth.Token{AccessToken: "new-token", ExpiresAt: time.Now().Add(time.Hour).Unix()},
			Models:     []catwalk.Model{{ID: "summary-model", DefaultMaxTokens: 321}},
		}
		coord.cfg.SetProviderRuntimeConfig("smart-provider", fresh)
		return nil
	}
	var calls []fantasy.LanguageModel
	var selections []config.SelectedModel
	agent := &mockSessionAgent{model: snapshot.Model}
	agent.summarizeFunc = func(_ context.Context, _ string, got *SummarizeSnapshot) error {
		calls = append(calls, got.Model.Model)
		selections = append(selections, got.Model.ModelCfg)
		if _, old := got.Model.Model.(*c6IdentityModel); old {
			return c6Unauthorized()
		}
		return nil
	}
	coord.currentAgent = agent

	require.NoError(t, coord.Summarize(t.Context(), session.ID, snapshot))
	require.Len(t, calls, 2)
	firstClient, firstOld := calls[0].(*c6IdentityModel)
	_, secondOld := calls[1].(*c6IdentityModel)
	require.True(t, firstOld)
	require.Same(t, oldClient, firstClient)
	require.False(t, secondOld)
	require.Len(t, selections, 2)
	for _, selection := range selections {
		require.Equal(t, "smart-provider", selection.Provider)
		require.Equal(t, "summary-model", selection.Model)
	}
	require.Equal(t, "replacement-provider", coord.cfg.Config().Models[config.SelectedModelTypeSmart].Provider)
	require.Equal(t, "replacement-model", coord.cfg.Config().Models[config.SelectedModelTypeSmart].Model)
	originalClient, originalOld := snapshot.Model.Model.(*c6IdentityModel)
	require.True(t, originalOld)
	require.Same(t, oldClient, originalClient)
}

func TestSummarize_RefreshRebuildFailureDoesNotRetry(t *testing.T) {
	env := testEnv(t)
	coord := newWorkerToolTestCoordinator(t, env, false)
	oldToken := &oauth.Token{AccessToken: "old-token", ExpiresAt: time.Now().Add(time.Hour).Unix()}
	c6ConfigureProvider(t, coord, "smart-provider", "summary-model", "old-key", oldToken)
	session, err := env.sessions.Create(t.Context(), "failed summarize rebuild")
	require.NoError(t, err)
	snapshot, err := coord.buildSummarizeSnapshot(t.Context(), session.ID)
	require.NoError(t, err)
	coord.refreshOAuth2TokenFn = func(_ context.Context, _ config.ProviderConfig) error {
		c6ConfigureProvider(t, coord, "replacement-provider", "replacement-model", "replacement-key", nil)
		coord.cfg.SetProviderRuntimeConfig("smart-provider", config.ProviderConfig{
			ID:         "smart-provider",
			Type:       catwalk.Type("unsupported-test-provider"),
			APIKey:     "new-key",
			OAuthToken: &oauth.Token{AccessToken: "new-token", ExpiresAt: time.Now().Add(time.Hour).Unix()},
			Models:     []catwalk.Model{{ID: "summary-model"}},
		})
		return nil
	}
	calls := 0
	agent := &mockSessionAgent{model: snapshot.Model}
	agent.summarizeFunc = func(context.Context, string, *SummarizeSnapshot) error {
		calls++
		return c6Unauthorized()
	}
	coord.currentAgent = agent

	err = coord.Summarize(t.Context(), session.ID, snapshot)
	require.Error(t, err)
	require.False(t, modelkit.IsUnauthorized(err))
	require.Contains(t, err.Error(), "failed to rebuild summarize model")
	require.Equal(t, 1, calls)
}

func TestRunInternal_HyperRetryPublishesTerminalUnauthorized(t *testing.T) {
	// Break: call attemptOnce instead of attemptRefreshing in the retry loop.
	prevRetries := agentcall.ProviderMaxRetries
	agentcall.ProviderMaxRetries = 0
	t.Cleanup(func() { agentcall.ProviderMaxRetries = prevRetries })

	var mu sync.Mutex
	var requests int
	var authHeaders []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		status := http.StatusUnauthorized
		if requests == 0 {
			status = http.StatusServiceUnavailable
		}
		requests++
		authHeaders = append(authHeaders, r.Header.Get("Authorization"))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{"error":{"message":"provider failure","type":"server_error","code":"provider_error"}}`))
	}))
	t.Cleanup(server.Close)
	previousBaseURL := hyper.BaseURL
	hyper.BaseURL = func() string { return server.URL }
	t.Cleanup(func() { hyper.BaseURL = previousBaseURL })
	t.Setenv("HYPER_RETRY_KEY", "fresh-key")

	env := testEnv(t)
	coord := newWorkerToolTestCoordinator(t, env, false)
	c6ConfigureProvider(t, coord, hyper.Name, "hyper-model", "stale-key", nil)
	providerCfg, ok := coord.cfg.Config().Providers.Get(hyper.Name)
	require.True(t, ok)
	providerCfg.Type = catwalk.Type(hyper.Name)
	providerCfg.APIKeyTemplate = "$HYPER_RETRY_KEY"
	coord.cfg.SetProviderRuntimeConfig(hyper.Name, providerCfg)

	model := c6BuildModel(t, coord, false)
	session, err := env.sessions.Create(t.Context(), "hyper retry notification")
	require.NoError(t, err)
	agent := NewSessionAgent(SessionAgentOptions{
		SmartModel:   model,
		FastModel:    model,
		SystemPrompt: "You are a test agent.",
		IsYolo:       true,
		Sessions:     env.sessions,
		Messages:     env.messages,
		Tools:        []fantasy.AgentTool{},
		Config:       coord.cfg,
	})
	coord.currentAgent = agent
	coord.skillTracker = skills.NewTracker(nil)
	one := 1
	coord.cfg.Config().Options.StreamStallRetries = &one
	recorder := new(c6NotificationRecorder)
	coord.notify = recorder
	backoffs := 0
	coord.retryBackoffTimer = func(time.Duration) <-chan time.Time {
		backoffs++
		ready := make(chan time.Time, 1)
		ready <- time.Time{}
		return ready
	}
	pinned, err := coord.resolveSessionModels(sessionprompt.WithBackgroundJobNotice(t.Context()), session.ID)
	require.NoError(t, err)
	_, err = coord.runInternal(sessionprompt.WithBackgroundJobNotice(t.Context()), session.ID, "run the request", pinned)
	require.Error(t, err)
	require.True(t, modelkit.IsUnauthorized(err))
	require.Equal(t, 1, backoffs, "the second request is the coordinator's own retry")
	mu.Lock()
	require.Equal(t, 3, requests)
	require.Equal(t, []string{"Bearer stale-key", "Bearer stale-key", "Bearer fresh-key"}, authHeaders)
	mu.Unlock()
	require.Equal(t, []notify.Notification{{Type: notify.TypeReAuthenticate, ProviderID: hyper.Name}}, recorder.notifications)
}

func TestRunSubAgent_HyperRebuildFailureDoesNotNotifyReauthentication(t *testing.T) {
	env := testEnv(t)
	coord := newWorkerToolTestCoordinator(t, env, false)
	oldToken := &oauth.Token{AccessToken: "old-token", ExpiresAt: time.Now().Add(time.Hour).Unix()}
	c6ConfigureProvider(t, coord, hyper.Name, "hyper-model", "old-key", oldToken)
	oldModel := c6BuildModel(t, coord, true)
	oldModel.Model = &c6IdentityModel{tag: "old-client"}
	parent, err := env.sessions.Create(t.Context(), "hyper rebuild failure")
	require.NoError(t, err)

	recorder := new(c6NotificationRecorder)
	coord.notify = recorder
	calls, retryRefreshes := 0, 0
	coord.refreshOAuth2TokenFn = func(_ context.Context, _ config.ProviderConfig) error {
		// Keep preflight valid; fail the rebuild only after the first 401.
		if calls == 0 {
			return nil
		}
		retryRefreshes++
		c6ConfigureProvider(t, coord, "replacement-provider", "replacement-model", "replacement-key", nil)
		coord.cfg.SetProviderRuntimeConfig(hyper.Name, config.ProviderConfig{
			ID:         hyper.Name,
			Type:       catwalk.Type("unsupported-test-provider"),
			APIKey:     "new-key",
			OAuthToken: &oauth.Token{AccessToken: "new-token", ExpiresAt: time.Now().Add(time.Hour).Unix()},
			Models:     []catwalk.Model{{ID: "hyper-model"}},
		})
		return nil
	}
	agent := &mockSessionAgent{model: oldModel}
	agent.runFunc = func(context.Context, SessionAgentCall) (*fantasy.AgentResult, error) {
		calls++
		return nil, c6Unauthorized()
	}
	coord.currentAgent = agent

	response, err := coord.runSubAgent(t.Context(), subAgentParams{
		Agent:          agent,
		SessionID:      parent.ID,
		AgentMessageID: "message",
		ToolCallID:     "tool",
		Prompt:         "fail the refreshed client rebuild",
		SessionTitle:   "hyper auth retry child",
	})

	require.NoError(t, err)
	require.True(t, response.IsError)
	require.Contains(t, response.Content, `failed to rebuild sub-agent model: provider type not supported: "unsupported-test-provider"`)
	require.NotContains(t, response.Content, "stale client")
	require.Equal(t, 1, calls)
	require.Equal(t, 1, retryRefreshes)
	require.Empty(t, recorder.notifications)
}
