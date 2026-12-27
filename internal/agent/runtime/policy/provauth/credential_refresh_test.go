package provauth

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/PHPCraftdream/rush/internal/agent/provider/hyper"
	"github.com/PHPCraftdream/rush/internal/agent/safety/notify"
	"github.com/PHPCraftdream/rush/internal/config"
	"github.com/PHPCraftdream/rush/internal/config/domains/oauth"
	"github.com/PHPCraftdream/rush/internal/kit/sync/csync"
	"github.com/PHPCraftdream/rush/internal/kit/sync/pubsub"
)

var errNotConfigured = errors.New("provider not configured")

type recordingPublisher struct{ got []notify.Notification }

func (p *recordingPublisher) Publish(_ pubsub.EventType, n notify.Notification) {
	p.got = append(p.got, n)
}

// stubRefreshHost is the CredentialRefreshHost fake the component tests drive;
// it mirrors the coordinator adapter member-for-member.
type stubRefreshHost struct {
	snapshot  *config.Config
	providers map[string]config.ProviderConfig
	publisher *recordingPublisher

	unauth      func(error) bool
	refreshHook func(context.Context, config.ProviderConfig) error

	resolvedKey string
	resolveErr  error
	swapOK      bool
	clientErr   error
	withClient  error
	updateErr   error

	refreshed      int
	apiKeySwaps    int
	updated        int
	clientProvider config.ProviderConfig
	clientCfg      *config.Config
	usedClient     *http.Client
}

func (h *stubRefreshHost) Snapshot() (*config.Config, uint64) {
	if h.snapshot == nil {
		providers := h.providers
		if providers == nil {
			providers = map[string]config.ProviderConfig{}
		}
		h.snapshot = &config.Config{Providers: csync.NewMapFrom(providers)}
	}
	return h.snapshot, 1
}

func (h *stubRefreshHost) ResolveCredential(key string) (string, error) {
	return h.resolvedKey, h.resolveErr
}

func (h *stubRefreshHost) RefreshOAuthTokenWithClient(ctx context.Context, providerCfg config.ProviderConfig, client *http.Client) error {
	h.refreshed++
	h.clientProvider = providerCfg
	h.usedClient = client
	return h.withClient
}

func (h *stubRefreshHost) SetProviderRuntimeAPIKeyIfTemplate(providerID, template, expectedAPIKey, apiKey string) bool {
	h.apiKeySwaps++
	return h.swapOK
}

func (h *stubRefreshHost) UpdateModels(ctx context.Context) error {
	h.updated++
	return h.updateErr
}

func (h *stubRefreshHost) Notify() pubsub.Publisher[notify.Notification] {
	if h.publisher == nil {
		return nil
	}
	return h.publisher
}

func (h *stubRefreshHost) DrainRefreshBudget() time.Duration { return time.Minute }

func (h *stubRefreshHost) RefreshOAuth2TokenFn() func(context.Context, config.ProviderConfig) error {
	return h.refreshHook
}

func (h *stubRefreshHost) ErrModelProviderNotConfigured() error { return errNotConfigured }

func (h *stubRefreshHost) IsUnauthorized(err error) bool {
	if h.unauth != nil {
		return h.unauth(err)
	}
	return false
}

func (h *stubRefreshHost) ResolveProviderHTTPClient(cfg *config.Config, providerCfg config.ProviderConfig) (*http.Client, error) {
	h.clientCfg = cfg
	if h.clientErr != nil {
		return nil, h.clientErr
	}
	return http.DefaultClient, nil
}

var _ CredentialRefreshHost = &stubRefreshHost{}

func always401(error) bool { return true }

func okRefresh(context.Context, config.ProviderConfig) error { return nil }

func oauthProvider(id string) config.ProviderConfig {
	return config.ProviderConfig{ID: id, OAuthToken: &oauth.Token{AccessToken: "old"}}
}

func expiredToken() *oauth.Token {
	return &oauth.Token{AccessToken: "old", ExpiresAt: 1}
}

func liveToken() *oauth.Token {
	return &oauth.Token{AccessToken: "live", ExpiresIn: 3600, ExpiresAt: time.Now().Add(time.Hour).Unix()}
}

func TestRunWithUnauthorizedRetryPassesThroughNonUnauthorized(t *testing.T) {
	host := &stubRefreshHost{}
	comp := NewCredentialRefreshComponent(host)
	sentinel := errors.New("boom")
	rebuilt := 0
	err := comp.RunWithUnauthorizedRetry(context.Background(), config.ProviderConfig{}, func() error { return sentinel }, func() error {
		rebuilt++
		return nil
	})
	if !errors.Is(err, sentinel) {
		t.Fatalf("got %v, want the original error", err)
	}
	if host.refreshed != 0 || host.updated != 0 || rebuilt != 0 {
		t.Fatalf("unexpected refresh activity: refreshed=%d updated=%d rebuilt=%d", host.refreshed, host.updated, rebuilt)
	}
}

func TestRunWithUnauthorizedRetryRebuildUnavailable(t *testing.T) {
	host := &stubRefreshHost{unauth: always401, refreshHook: okRefresh}
	comp := NewCredentialRefreshComponent(host)
	calls := 0
	err := comp.RunWithUnauthorizedRetry(context.Background(), oauthProvider("p"), func() error {
		calls++
		return errors.New("401")
	}, nil)
	if !errors.Is(err, ErrUnauthorizedRebuildUnavailable()) {
		t.Fatalf("got %v, want ErrUnauthorizedRebuildUnavailable", err)
	}
	if calls != 1 {
		t.Fatalf("fn called %d times, want 1 (no retry without a rebuild)", calls)
	}
}

func TestRunWithUnauthorizedRetryRebuildsBeforeTheRetry(t *testing.T) {
	host := &stubRefreshHost{unauth: always401, refreshHook: okRefresh}
	comp := NewCredentialRefreshComponent(host)
	var order []string
	err := comp.RunWithUnauthorizedRetry(context.Background(), oauthProvider("p"), func() error {
		order = append(order, "fn")
		if len(order) == 1 {
			return errors.New("401")
		}
		return nil
	}, func() error {
		order = append(order, "rebuild")
		return nil
	})
	if err != nil {
		t.Fatalf("got %v, want nil after rebuild+retry", err)
	}
	if got := len(order); got != 3 || order[0] != "fn" || order[1] != "rebuild" || order[2] != "fn" {
		t.Fatalf("order = %v, want [fn rebuild fn]", order)
	}
	if host.updated != 1 {
		t.Fatalf("UpdateModels called %d times, want 1", host.updated)
	}
}

func TestRunWithUnauthorizedRetryRebuildFailureReplacesTheStale401(t *testing.T) {
	host := &stubRefreshHost{unauth: always401, refreshHook: okRefresh}
	comp := NewCredentialRefreshComponent(host)
	rebuildErr := errors.New("rebuild failed")
	calls := 0
	err := comp.RunWithUnauthorizedRetry(context.Background(), oauthProvider("p"), func() error {
		calls++
		return errors.New("401")
	}, func() error { return rebuildErr })
	if !errors.Is(err, rebuildErr) {
		t.Fatalf("got %v, want the rebuild error", err)
	}
	if calls != 1 {
		t.Fatalf("fn called %d times, want 1 (a failed rebuild must not retry)", calls)
	}
}

func TestRunWithUnauthorizedRetryKeepsOriginalOnRefreshFailure(t *testing.T) {
	host := &stubRefreshHost{unauth: always401}
	comp := NewCredentialRefreshComponent(host)
	original := errors.New("401 original")
	rebuilt := 0
	// No token and no template: the refresh is unavailable, so the original
	// error must surface and the call must not be rebuilt.
	err := comp.RunWithUnauthorizedRetry(context.Background(), config.ProviderConfig{}, func() error { return original }, func() error {
		rebuilt++
		return nil
	})
	if !errors.Is(err, original) {
		t.Fatalf("got %v, want original error preserved", err)
	}
	if rebuilt != 0 {
		t.Fatalf("rebuild ran %d times after a failed refresh", rebuilt)
	}
}

func TestRetryAfterUnauthorizedPicksTheRefreshPath(t *testing.T) {
	t.Run("default sentinel", func(t *testing.T) {
		comp := NewCredentialRefreshComponent(&stubRefreshHost{})
		if err := comp.RetryAfterUnauthorized(context.Background(), config.ProviderConfig{}); !errors.Is(err, ErrUnauthorizedRefreshUnavailable()) {
			t.Fatalf("got %v, want ErrUnauthorizedRefreshUnavailable", err)
		}
	})
	t.Run("a token takes the OAuth path", func(t *testing.T) {
		hooked := 0
		host := &stubRefreshHost{refreshHook: func(context.Context, config.ProviderConfig) error {
			hooked++
			return nil
		}}
		comp := NewCredentialRefreshComponent(host)
		pc := oauthProvider("p")
		pc.APIKeyTemplate = "$KEY"
		if err := comp.RetryAfterUnauthorized(context.Background(), pc); err != nil {
			t.Fatalf("got %v, want nil", err)
		}
		if hooked != 1 || host.apiKeySwaps != 0 {
			t.Fatalf("oauth refreshes=%d key swaps=%d, want 1/0 (the token wins over the template)", hooked, host.apiKeySwaps)
		}
	})
	t.Run("a template takes the key path", func(t *testing.T) {
		host := &stubRefreshHost{resolvedKey: "sk-new", swapOK: true}
		comp := NewCredentialRefreshComponent(host)
		if err := comp.RetryAfterUnauthorized(context.Background(), config.ProviderConfig{ID: "p", APIKeyTemplate: "$KEY"}); err != nil {
			t.Fatalf("got %v, want nil", err)
		}
		if host.apiKeySwaps != 1 || host.refreshed != 0 {
			t.Fatalf("key swaps=%d oauth refreshes=%d, want 1/0", host.apiKeySwaps, host.refreshed)
		}
	})
	t.Run("a literal key has no refresh path", func(t *testing.T) {
		// A host that would accept a key swap: only the missing "$" keeps a
		// literal key off the template path.
		host := &stubRefreshHost{resolvedKey: "sk-new", swapOK: true}
		comp := NewCredentialRefreshComponent(host)
		if err := comp.RetryAfterUnauthorized(context.Background(), config.ProviderConfig{ID: "p", APIKeyTemplate: "sk-literal"}); !errors.Is(err, ErrUnauthorizedRefreshUnavailable()) {
			t.Fatalf("got %v, want ErrUnauthorizedRefreshUnavailable", err)
		}
		if host.apiKeySwaps != 0 {
			t.Fatalf("a literal key reached the template swap %d times, want 0", host.apiKeySwaps)
		}
	})
}

func TestRefreshApiKeyTemplate(t *testing.T) {
	pc := config.ProviderConfig{ID: "p", APIKeyTemplate: "$KEY"}
	t.Run("swaps and updates", func(t *testing.T) {
		host := &stubRefreshHost{resolvedKey: "sk-new", swapOK: true}
		if err := NewCredentialRefreshComponent(host).RefreshApiKeyTemplate(context.Background(), pc); err != nil {
			t.Fatalf("got %v, want nil", err)
		}
		if host.apiKeySwaps != 1 || host.updated != 1 {
			t.Fatalf("swaps=%d updates=%d, want 1/1", host.apiKeySwaps, host.updated)
		}
	})
	t.Run("a refused swap returns the sentinel and rebuilds nothing", func(t *testing.T) {
		host := &stubRefreshHost{resolvedKey: "sk-new", swapOK: false}
		if err := NewCredentialRefreshComponent(host).RefreshApiKeyTemplate(context.Background(), pc); !errors.Is(err, ErrUnauthorizedRefreshUnavailable()) {
			t.Fatalf("got %v, want ErrUnauthorizedRefreshUnavailable", err)
		}
		if host.updated != 0 {
			t.Fatalf("UpdateModels ran %d times after a refused swap", host.updated)
		}
	})
	t.Run("a resolve error swaps nothing", func(t *testing.T) {
		resolveErr := errors.New("vault down")
		host := &stubRefreshHost{resolveErr: resolveErr, swapOK: true}
		if err := NewCredentialRefreshComponent(host).RefreshApiKeyTemplate(context.Background(), pc); !errors.Is(err, resolveErr) {
			t.Fatalf("got %v, want the resolve error", err)
		}
		if host.apiKeySwaps != 0 || host.updated != 0 {
			t.Fatalf("swaps=%d updates=%d after a resolve error, want 0/0", host.apiKeySwaps, host.updated)
		}
	})
	t.Run("an update error is returned", func(t *testing.T) {
		updateErr := errors.New("update failed")
		host := &stubRefreshHost{resolvedKey: "sk-new", swapOK: true, updateErr: updateErr}
		if err := NewCredentialRefreshComponent(host).RefreshApiKeyTemplate(context.Background(), pc); !errors.Is(err, updateErr) {
			t.Fatalf("got %v, want the update error", err)
		}
	})
}

func TestRefreshOAuth2TokenThroughTheHook(t *testing.T) {
	t.Run("success rebuilds the shared agent once", func(t *testing.T) {
		host := &stubRefreshHost{refreshHook: okRefresh}
		if err := NewCredentialRefreshComponent(host).RefreshOAuth2Token(context.Background(), oauthProvider("p")); err != nil {
			t.Fatalf("got %v, want nil", err)
		}
		if host.updated != 1 || host.refreshed != 0 {
			t.Fatalf("updates=%d client refreshes=%d, want 1/0 (the hook replaces the refresh)", host.updated, host.refreshed)
		}
	})
	t.Run("a hook error is returned and rebuilds nothing", func(t *testing.T) {
		hookErr := errors.New("refresh refused")
		host := &stubRefreshHost{refreshHook: func(context.Context, config.ProviderConfig) error { return hookErr }}
		if err := NewCredentialRefreshComponent(host).RefreshOAuth2Token(context.Background(), oauthProvider("p")); !errors.Is(err, hookErr) {
			t.Fatalf("got %v, want the hook error", err)
		}
		if host.updated != 0 {
			t.Fatalf("UpdateModels ran %d times after a failed refresh", host.updated)
		}
	})
	t.Run("an update error is returned", func(t *testing.T) {
		updateErr := errors.New("update failed")
		host := &stubRefreshHost{refreshHook: okRefresh, updateErr: updateErr}
		if err := NewCredentialRefreshComponent(host).RefreshOAuth2Token(context.Background(), oauthProvider("p")); !errors.Is(err, updateErr) {
			t.Fatalf("got %v, want the update error", err)
		}
	})
}

func TestRefreshOAuth2TokenOverThePolicyClient(t *testing.T) {
	t.Run("the fresh entry of the same snapshot is refreshed, not the stale one", func(t *testing.T) {
		host := &stubRefreshHost{providers: map[string]config.ProviderConfig{"p": {ID: "p", APIKey: "fresh"}}}
		stale := config.ProviderConfig{ID: "p", APIKey: "stale"}
		if err := NewCredentialRefreshComponent(host).RefreshOAuth2Token(context.Background(), stale); err != nil {
			t.Fatalf("got %v, want nil", err)
		}
		if host.refreshed != 1 || host.clientProvider.APIKey != "fresh" {
			t.Fatalf("refreshed=%d with entry key %q, want 1 with the fresh entry", host.refreshed, host.clientProvider.APIKey)
		}
		if host.usedClient != http.DefaultClient {
			t.Fatal("the refresh did not use the provider policy client")
		}
		if snap, _ := host.Snapshot(); host.clientCfg != snap {
			t.Fatal("the policy client was resolved against a different snapshot than the entry came from")
		}
		if host.updated != 1 {
			t.Fatalf("UpdateModels ran %d times, want 1", host.updated)
		}
	})
	t.Run("a snapshot without a provider table refuses", func(t *testing.T) {
		host := &stubRefreshHost{snapshot: &config.Config{}}
		if err := NewCredentialRefreshComponent(host).RefreshOAuth2Token(context.Background(), oauthProvider("p")); err == nil {
			t.Fatal("want a refusal when the snapshot has no provider table")
		}
		if host.refreshed != 0 {
			t.Fatalf("refreshed %d times without a provider table", host.refreshed)
		}
	})
	t.Run("a removed provider refuses", func(t *testing.T) {
		host := &stubRefreshHost{}
		if err := NewCredentialRefreshComponent(host).RefreshOAuth2Token(context.Background(), oauthProvider("gone")); err == nil {
			t.Fatal("want a refusal for a provider that is no longer configured")
		}
		if host.refreshed != 0 || host.updated != 0 {
			t.Fatalf("refreshed=%d updated=%d for a removed provider, want 0/0", host.refreshed, host.updated)
		}
	})
	t.Run("a failed policy client is never downgraded to the default route", func(t *testing.T) {
		clientErr := errors.New("proxy build failed")
		host := &stubRefreshHost{providers: map[string]config.ProviderConfig{"p": {ID: "p"}}, clientErr: clientErr}
		err := NewCredentialRefreshComponent(host).RefreshOAuth2Token(context.Background(), oauthProvider("p"))
		if !errors.Is(err, clientErr) {
			t.Fatalf("got %v, want the client error wrapped", err)
		}
		if host.refreshed != 0 || host.updated != 0 {
			t.Fatalf("refreshed=%d updated=%d after a client failure, want 0/0", host.refreshed, host.updated)
		}
	})
	t.Run("a refresh error is returned and rebuilds nothing", func(t *testing.T) {
		refreshErr := errors.New("token endpoint down")
		host := &stubRefreshHost{providers: map[string]config.ProviderConfig{"p": {ID: "p"}}, withClient: refreshErr}
		if err := NewCredentialRefreshComponent(host).RefreshOAuth2Token(context.Background(), oauthProvider("p")); !errors.Is(err, refreshErr) {
			t.Fatalf("got %v, want the refresh error", err)
		}
		if host.updated != 0 {
			t.Fatalf("UpdateModels ran %d times after a failed refresh", host.updated)
		}
	})
}

func TestRefreshExpiredToken(t *testing.T) {
	t.Run("no token", func(t *testing.T) {
		host := &stubRefreshHost{refreshHook: okRefresh}
		refreshed, err := NewCredentialRefreshComponent(host).RefreshExpiredToken(context.Background(), config.ProviderConfig{ID: "p"})
		if refreshed || err != nil || host.updated != 0 {
			t.Fatalf("got refreshed=%v err=%v updates=%d, want false/nil/0", refreshed, err, host.updated)
		}
	})
	t.Run("a live token is left alone", func(t *testing.T) {
		host := &stubRefreshHost{refreshHook: okRefresh}
		pc := config.ProviderConfig{ID: "p", OAuthToken: liveToken()}
		refreshed, err := NewCredentialRefreshComponent(host).RefreshExpiredToken(context.Background(), pc)
		if refreshed || err != nil || host.updated != 0 {
			t.Fatalf("got refreshed=%v err=%v updates=%d, want false/nil/0", refreshed, err, host.updated)
		}
	})
	t.Run("an expired token is refreshed and reported", func(t *testing.T) {
		host := &stubRefreshHost{refreshHook: okRefresh}
		pc := config.ProviderConfig{ID: "p", OAuthToken: expiredToken()}
		refreshed, err := NewCredentialRefreshComponent(host).RefreshExpiredToken(context.Background(), pc)
		if !refreshed || err != nil || host.updated != 1 {
			t.Fatalf("got refreshed=%v err=%v updates=%d, want true/nil/1", refreshed, err, host.updated)
		}
	})
	t.Run("a failed refresh is not reported as refreshed", func(t *testing.T) {
		hookErr := errors.New("refresh refused")
		host := &stubRefreshHost{refreshHook: func(context.Context, config.ProviderConfig) error { return hookErr }}
		pc := config.ProviderConfig{ID: "p", OAuthToken: expiredToken()}
		refreshed, err := NewCredentialRefreshComponent(host).RefreshExpiredToken(context.Background(), pc)
		if refreshed || !errors.Is(err, hookErr) {
			t.Fatalf("got refreshed=%v err=%v, want false and the hook error", refreshed, err)
		}
	})
	t.Run("RefreshTokenIfExpired drops the flag and keeps the error", func(t *testing.T) {
		hookErr := errors.New("refresh refused")
		host := &stubRefreshHost{refreshHook: func(context.Context, config.ProviderConfig) error { return hookErr }}
		pc := config.ProviderConfig{ID: "p", OAuthToken: expiredToken()}
		if err := NewCredentialRefreshComponent(host).RefreshTokenIfExpired(context.Background(), pc); !errors.Is(err, hookErr) {
			t.Fatalf("got %v, want the hook error", err)
		}
	})
}

func TestRebuildInputs(t *testing.T) {
	t.Run("a missing provider returns the root sentinel", func(t *testing.T) {
		_, _, err := NewCredentialRefreshComponent(&stubRefreshHost{}).RebuildInputs("missing")
		if !errors.Is(err, errNotConfigured) {
			t.Fatalf("got %v, want the host's not-configured sentinel", err)
		}
	})
	t.Run("the config and the provider come from the same snapshot", func(t *testing.T) {
		host := &stubRefreshHost{providers: map[string]config.ProviderConfig{"p": {ID: "p", APIKey: "k"}}}
		cfg, pc, err := NewCredentialRefreshComponent(host).RebuildInputs("p")
		if err != nil {
			t.Fatalf("got %v, want nil", err)
		}
		if snap, _ := host.Snapshot(); cfg != snap {
			t.Fatal("RebuildInputs returned a config that is not the snapshot the provider was read from")
		}
		if pc.ID != "p" || pc.APIKey != "k" {
			t.Fatalf("got provider %+v, want the snapshot entry", pc)
		}
	})
}

func TestCurrentProviderConfig(t *testing.T) {
	host := &stubRefreshHost{providers: map[string]config.ProviderConfig{"p": {ID: "p", APIKey: "k"}}}
	comp := NewCredentialRefreshComponent(host)
	pc, err := comp.CurrentProviderConfig("p")
	if err != nil || pc.APIKey != "k" {
		t.Fatalf("got %+v, %v, want the snapshot entry", pc, err)
	}
	if _, err := comp.CurrentProviderConfig("missing"); !errors.Is(err, errNotConfigured) {
		t.Fatalf("got %v, want the host's not-configured sentinel", err)
	}
}

func TestPublishReauthenticate(t *testing.T) {
	t.Run("no publisher is a no-op", func(t *testing.T) {
		NewCredentialRefreshComponent(&stubRefreshHost{}).PublishReauthenticate(hyper.Name)
	})
	t.Run("only the hyper provider has an interactive login", func(t *testing.T) {
		pub := &recordingPublisher{}
		NewCredentialRefreshComponent(&stubRefreshHost{publisher: pub}).PublishReauthenticate("some-other-provider")
		if len(pub.got) != 0 {
			t.Fatalf("published %d notifications for a non-hyper provider, want 0", len(pub.got))
		}
	})
	t.Run("hyper publishes one re-authentication notice", func(t *testing.T) {
		pub := &recordingPublisher{}
		NewCredentialRefreshComponent(&stubRefreshHost{publisher: pub}).PublishReauthenticate(hyper.Name)
		if len(pub.got) != 1 || pub.got[0].Type != notify.TypeReAuthenticate || pub.got[0].ProviderID != hyper.Name {
			t.Fatalf("got %+v, want one re-authenticate notice for %q", pub.got, hyper.Name)
		}
	})
}

func TestRefreshAfterUnauthorized(t *testing.T) {
	known := map[string]config.ProviderConfig{"p": {ID: "p", OAuthToken: &oauth.Token{AccessToken: "old"}}}
	t.Run("a nil component and an empty id are false", func(t *testing.T) {
		var nilComp *CredentialRefreshComponent
		if nilComp.RefreshAfterUnauthorized(context.Background(), "p") {
			t.Fatal("a nil component refreshed")
		}
		if NewCredentialRefreshComponent(&stubRefreshHost{providers: known, refreshHook: okRefresh}).RefreshAfterUnauthorized(context.Background(), "") {
			t.Fatal("an empty provider id refreshed")
		}
	})
	t.Run("a provider missing from the snapshot is false", func(t *testing.T) {
		host := &stubRefreshHost{refreshHook: okRefresh}
		if NewCredentialRefreshComponent(host).RefreshAfterUnauthorized(context.Background(), "missing") {
			t.Fatal("a missing provider refreshed")
		}
		if host.updated != 0 {
			t.Fatalf("UpdateModels ran %d times for a missing provider", host.updated)
		}
	})
	t.Run("a failed refresh leaves the 401 terminal", func(t *testing.T) {
		host := &stubRefreshHost{providers: known, refreshHook: func(context.Context, config.ProviderConfig) error { return errors.New("refused") }}
		if NewCredentialRefreshComponent(host).RefreshAfterUnauthorized(context.Background(), "p") {
			t.Fatal("a failed refresh reported success")
		}
	})
	t.Run("a refresh succeeds on its own budget, detached from the caller", func(t *testing.T) {
		var sawDeadline bool
		var sawErr error
		host := &stubRefreshHost{providers: known, refreshHook: func(ctx context.Context, _ config.ProviderConfig) error {
			_, sawDeadline = ctx.Deadline()
			sawErr = ctx.Err()
			return nil
		}}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if !NewCredentialRefreshComponent(host).RefreshAfterUnauthorized(ctx, "p") {
			t.Fatal("the refresh did not report success")
		}
		if !sawDeadline {
			t.Fatal("the refresh ran without the drain budget deadline")
		}
		if sawErr != nil {
			t.Fatalf("the refresh inherited the caller's cancellation: %v", sawErr)
		}
		if host.updated != 1 {
			t.Fatalf("UpdateModels ran %d times, want 1", host.updated)
		}
	})
}

// A revoked consent stops the 401 refresh before the key template runs again.
func TestRefreshApiKeyTemplateRefusesRevokedConsent(t *testing.T) {
	revoked := errors.New("consent revoked")
	cfg := &config.Config{Providers: csync.NewMap[string, config.ProviderConfig]()}
	cfg.SetProviderConsentGate(func(context.Context, string) error { return revoked }, map[string]bool{"p": true})
	host := &stubRefreshHost{snapshot: cfg, resolvedKey: "new", swapOK: true}

	err := NewCredentialRefreshComponent(host).RefreshApiKeyTemplate(t.Context(),
		config.ProviderConfig{ID: "p", APIKeyTemplate: "$(print-key)"})

	if !errors.Is(err, revoked) {
		t.Fatalf("got %v, want the consent refusal", err)
	}
	if host.apiKeySwaps != 0 || host.updated != 0 {
		t.Fatalf("the refused refresh changed the key: swaps=%d updates=%d", host.apiKeySwaps, host.updated)
	}
}
