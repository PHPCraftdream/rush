package agent

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"charm.land/catwalk/pkg/catwalk"
	"charm.land/fantasy"
	"charm.land/fantasy/providers/openai"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/contract/agentcall"
	"github.com/PHPCraftdream/rush/internal/config"
	"github.com/PHPCraftdream/rush/internal/kit/sync/csync"
	"github.com/PHPCraftdream/rush/internal/kit/sys/env"
	"github.com/PHPCraftdream/rush/internal/kit/sys/machinelock"
	"github.com/stretchr/testify/require"
)

type credentialLiteralProbe struct {
	calls atomic.Int64
}

type credentialWaitSink chan struct{}

func (s credentialWaitSink) Write(p []byte) (int, error) {
	select {
	case s <- struct{}{}:
	default:
	}
	return len(p), nil
}

func (p *credentialLiteralProbe) resolver() config.VariableResolver {
	return config.NewShellVariableResolver(env.NewFromMap(map[string]string{
		"HOST_VALUE": "host-value",
	}), config.WithExpander(func(_ context.Context, value string, _ []string) (string, error) {
		p.calls.Add(1)
		if value == "configured-$HOST_VALUE" {
			return "resolved-configured-key", nil
		}
		if strings.Contains(value, "$") {
			return "expanded-host-value", nil
		}
		return value, nil
	}))
}

func credentialLiteralStore(probe *credentialLiteralProbe) *config.ConfigStore {
	return config.NewTestStoreWithResolver(&config.Config{
		Options: &config.Options{},
		Providers: csync.NewMapFrom(map[string]config.ProviderConfig{
			"operator": {
				ID:     "operator",
				Type:   openai.Name,
				APIKey: "configured-$HOST_VALUE",
			},
		}),
	}, probe.resolver())
}

func TestResolveCredentialsModelsKeepsTenantCustomRoleModel(t *testing.T) {
	t.Setenv("RUSH_GLOBAL_DATA", t.TempDir())
	t.Setenv("RUSH_GLOBAL_CONFIG", t.TempDir())
	testEnvironment := testEnv(t)
	coord := newWorkerToolTestCoordinator(t, testEnvironment, false)
	coord.cfg = config.NewLibraryStore(&config.Config{
		Options: &config.Options{Attribution: coord.cfg.Config().Options.Attribution},
		Agents: map[string]config.Agent{
			config.AgentCoder: {AllowedTools: []string{"view"}},
		},
		Providers: csync.NewMapFrom(map[string]config.ProviderConfig{
			"operator": {ID: "operator", Type: openai.Name, APIKey: "operator-key", Models: []catwalk.Model{{ID: "operator-model"}, {ID: "fast-model"}}},
		}),
		Roles: map[string]config.CustomRole{
			"analyst": {SelectedModel: config.SelectedModel{Provider: "operator", Model: "operator-model"}},
		},
		Models: map[config.SelectedModelType]config.SelectedModel{
			config.SelectedModelTypeSmart: {Provider: "operator", Model: "operator-model"},
			config.SelectedModelTypeFast:  {Provider: "operator", Model: "fast-model"},
		},
	}, t.TempDir())
	creds := &CredentialSet{
		Credentials: []Credential{{Provider: "tenant", Type: ProviderTypeOpenAI, APIKey: "tenant-key"}},
		Models: map[Role]ModelChoice{
			RoleSmart:       {Provider: "tenant", Model: "tenant-smart"},
			RoleFast:        {Provider: "tenant", Model: "tenant-fast"},
			Role("analyst"): {Provider: "tenant", Model: "tenant-analyst"},
		},
	}
	contract, err := ResolveRoleContract(coord.cfg.Config(), "analyst", nil)
	require.NoError(t, err)
	ctx := withCallCredentials(WithCallOptions(t.Context(), &CallOptions{RoleContract: contract}), creds)
	resolved, err := coord.resolveCredentialsModels(ctx, "", creds)
	require.NoError(t, err)
	require.Equal(t, "tenant-analyst", resolved.smart.ModelCfg.Model,
		"a covered custom tenant slot must not be overwritten by the operator snapshot")
	require.Len(t, resolved.tools, 1, "the custom-role call must build its own admitted toolset")
	require.Equal(t, "view", resolved.tools[0].Info().Name)
}

func TestResolveCredentialsModelsUsesInvocationEffortWithoutSessionInheritance(t *testing.T) {
	probe := &credentialLiteralProbe{}
	coord := &coordinator{cfg: credentialLiteralStore(probe)}
	creds := &CredentialSet{
		Credentials: []Credential{{Provider: "tenant", Type: ProviderTypeOpenAI, APIKey: "key"}},
		Models: map[Role]ModelChoice{
			RoleSmart: {Provider: "tenant", Model: "tenant-smart", ReasoningEffort: "low"},
			RoleFast:  {Provider: "tenant", Model: "tenant-fast", ReasoningEffort: "low"},
		},
	}
	ctx := WithRoleReasoningEffort(t.Context(), "high")
	resolved, err := coord.resolveCredentialsModels(ctx, "", creds)
	require.NoError(t, err)
	require.Equal(t, "high", resolved.smart.ModelCfg.ReasoningEffort)
	require.Equal(t, "low", resolved.fast.ModelCfg.ReasoningEffort)

	ctx = WithModelOverrides(ctx, nil, &ModelOverride{Provider: "tenant", Model: "tenant-fast-override"})
	resolved, err = coord.resolveCredentialsModels(ctx, "", creds)
	require.NoError(t, err)
	require.Equal(t, "high", resolved.smart.ModelCfg.ReasoningEffort)
	require.Empty(t, resolved.fast.ModelCfg.ReasoningEffort, "an explicit model switch must not inherit credential model effort")

	// Fast-only model overrides do not change the selected turn slot:
	// smart/empty role runs apply explicit effort to the smart choice.
	// A role run also builds a per-call toolset, which this bare coordinator
	// cannot, so the role mapping is checked on the helper the resolve uses.
	smart, fast := ModelChoice{ReasoningEffort: "low"}, ModelChoice{ReasoningEffort: "low"}
	applyInvocationEffort(WithCallOptions(ctx, &CallOptions{ModelRole: config.SelectedModelTypeSmart}), &smart, &fast)
	require.Equal(t, "high", smart.ReasoningEffort)
	require.Equal(t, "low", fast.ReasoningEffort)

	smart, fast = ModelChoice{ReasoningEffort: "low"}, ModelChoice{ReasoningEffort: "low"}
	applyInvocationEffort(WithCallOptions(ctx, &CallOptions{ModelRole: config.SelectedModelTypeFast}), &smart, &fast)
	require.Equal(t, "low", smart.ReasoningEffort)
	require.Equal(t, "high", fast.ReasoningEffort)

	ctx = WithModelOverrides(ctx, &ModelOverride{Provider: "tenant", Model: "tenant-override"}, nil)
	resolved, err = coord.resolveCredentialsModels(ctx, "", creds)
	require.NoError(t, err)
	require.Equal(t, "high", resolved.smart.ModelCfg.ReasoningEffort)
}

func TestBuildCredentialModelUsesLiteralCredentialValues(t *testing.T) {
	// Breaking change pinned: an embedder's original provider ID must survive
	// per-call credential model construction for provider request admission.
	root := t.TempDir()
	t.Setenv("RUSH_GLOBAL_DATA", root)
	t.Setenv("RUSH_TESTGUARD_ROOT", t.TempDir())
	probe := &credentialLiteralProbe{}
	store := credentialLiteralStore(probe)
	if store.Config().Options == nil {
		store.Config().Options = &config.Options{}
	}
	store.Config().Options.MaxConcurrentRequests = map[string]int{"tenant": 1}
	coord := &coordinator{cfg: store}

	const apiKey = "tenant-$HOST_VALUE-$(printf literal)"
	var gotAuth, gotPath string
	requestSeen := make(chan struct{}, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotPath = r.URL.Path
		requestSeen <- struct{}{}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"id":"credential-limit","object":"chat.completion","created":1,"model":"tenant-model","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`)
	}))
	t.Cleanup(server.Close)
	baseURL := server.URL + "/api/$HOST_VALUE/$(printf literal)"
	held, err := machinelock.AcquireRequestSlot(t.Context(), filepath.Dir(config.GlobalConfigData()), "tenant", 1, nil, nil)
	require.NoError(t, err)
	t.Cleanup(held)

	creds := &CredentialSet{
		Credentials: []Credential{{
			Provider: "tenant",
			Type:     ProviderTypeOpenAI,
			APIKey:   apiKey,
			BaseURL:  baseURL,
		}},
		Models: map[Role]ModelChoice{
			RoleSmart: {Provider: "tenant", Model: "tenant-model"},
		},
	}
	model, providerCfg, err := coord.BuildCredentialModel(t.Context(), coord.cfg.Config(), creds, creds.Models[RoleSmart])
	require.NoError(t, err)
	require.Equal(t, "tenant", providerCfg.ID, "literal-credential construction retains the caller's original provider id for per-call gating")
	require.Equal(t, apiKey, providerCfg.APIKey)
	require.Equal(t, baseURL, providerCfg.BaseURL)

	languageModel := model.Model
	waited := make(chan struct{}, 1)
	ctx, cancel := context.WithTimeout(agentcall.WithRateLimitNotifySink(t.Context(), credentialWaitSink(waited)), 5*time.Second)
	defer cancel()
	generated := make(chan error, 1)
	go func() {
		_, generateErr := languageModel.Generate(ctx, fantasy.Call{})
		generated <- generateErr
	}()
	select {
	case <-waited:
	case <-ctx.Done():
		t.Fatal("the per-call provider did not wait on the tenant provider's real request slot")
	}
	select {
	case <-requestSeen:
		t.Fatal("the real provider request passed the held tenant slot")
	default:
	}
	held()
	select {
	case generateErr := <-generated:
		require.NoError(t, generateErr)
	case <-ctx.Done():
		t.Fatal("the per-call provider did not resume after the holder released the tenant slot")
	}
	require.Equal(t, "Bearer "+apiKey, gotAuth)
	require.Equal(t, "/api/$HOST_VALUE/$(printf literal)/chat/completions", gotPath)
	require.Equal(t, int64(0), probe.calls.Load(), "tenant credential construction must not invoke the config resolver")
}

func TestBuildCredentialModelRejectsEmptyBedrockKey(t *testing.T) {
	t.Setenv("AWS_BEARER_TOKEN_BEDROCK", "ambient-token")
	coord := &coordinator{cfg: config.NewLibraryStore(&config.Config{Options: &config.Options{}}, t.TempDir())}
	providerCfg := credentialProviderConfig(Credential{Provider: "tenant-bedrock", Type: ProviderTypeBedrock})
	provider, err := coord.buildProviderWithLiteralCredentials(coord.cfg.Config(), providerCfg, config.SelectedModel{}, false)
	require.ErrorContains(t, err, "api_key is required")
	require.Nil(t, provider)
}

func TestBuildProviderStillResolvesConfiguredValues(t *testing.T) {
	probe := &credentialLiteralProbe{}
	coord := &coordinator{cfg: credentialLiteralStore(probe)}
	var gotAuth string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(server.Close)
	providerCfg := config.ProviderConfig{
		ID:      "operator",
		Type:    openai.Name,
		APIKey:  "configured-$HOST_VALUE",
		BaseURL: server.URL,
	}

	provider, err := coord.buildProvider(coord.cfg.Config(), providerCfg, config.SelectedModel{}, false)
	require.NoError(t, err)
	languageModel, err := provider.LanguageModel(t.Context(), "configured-model")
	require.NoError(t, err)
	_, _ = languageModel.Generate(t.Context(), fantasy.Call{})
	require.Equal(t, "Bearer resolved-configured-key", gotAuth)
	require.Equal(t, int64(2), probe.calls.Load(), "configured provider fields must retain shell resolution")
}

func TestRunWithCredentialsUsesLiteralCredentialValues(t *testing.T) {
	probe := &credentialLiteralProbe{}
	store := credentialLiteralStore(probe)
	coord := &coordinator{cfg: store}

	const apiKey = "tenant-$HOST_VALUE-$(printf literal)"
	var requests atomic.Int64
	var gotAuth, gotPath string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotPath = r.URL.Path
		requests.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(server.Close)
	baseURL := server.URL + "/api/$HOST_VALUE/$(printf literal)"

	testEnvironment := testEnv(t)
	session, err := testEnvironment.sessions.Create(t.Context(), "credential literals")
	require.NoError(t, err)
	coord.sessions = testEnvironment.sessions
	coord.messages = testEnvironment.messages
	var observedCredentials *CredentialSet
	var observedCall SessionAgentCall
	coord.currentAgent = &mockSessionAgent{
		runFunc: func(ctx context.Context, call SessionAgentCall) (*fantasy.AgentResult, error) {
			observedCredentials = call.Credentials
			observedCall = call
			_, _ = call.SmartModel.Model.Generate(ctx, fantasy.Call{})
			call.Credentials.Credentials[0].APIKey = "mutated-in-run"
			return agentResultWithText("done"), nil
		},
	}

	creds := &CredentialSet{
		Credentials: []Credential{{
			Provider: "tenant",
			Type:     ProviderTypeOpenAI,
			APIKey:   apiKey,
			BaseURL:  baseURL,
		}},
		Models: map[Role]ModelChoice{
			RoleSmart: {Provider: "tenant", Model: "tenant-smart"},
			RoleFast:  {Provider: "tenant", Model: "tenant-fast"},
		},
	}
	_, err = coord.RunWithCredentials(t.Context(), session.ID, "prompt", creds)
	require.NoError(t, err)
	require.Equal(t, int64(1), requests.Load())
	require.Equal(t, "Bearer "+apiKey, gotAuth)
	require.Equal(t, "/api/$HOST_VALUE/$(printf literal)/chat/completions", gotPath)
	require.Equal(t, int64(0), probe.calls.Load(), "RunWithCredentials must not invoke the config resolver for tenant fields")
	require.NotSame(t, creds, observedCredentials)
	require.Equal(t, "tenant-smart", observedCall.SmartModel.ModelCfg.Model)
	require.Equal(t, "tenant-fast", observedCall.FastModel.ModelCfg.Model)
	require.Equal(t, apiKey, creds.Credentials[0].APIKey, "RunWithCredentials must isolate its cloned credentials")
}
