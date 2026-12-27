// Credential refresh and 401-retry policy moved verbatim from
// internal/agent/coordinator_providers.go (task #226 lane providers). Package
// agent keeps thin delegates to these so existing callers and tests are
// untouched. Bodies are unchanged apart from the documented port accessors in
// the ledger (docs/plans/2026-12-02-providers-ledger.tsv). The pinned-model
// rebuild trio (rebuildPinnedModel, rebuildOnCurrentCredentials) stays in
// package agent: it is typed on agent.Model, which this package cannot
// import (cycle via modelkit -> usage -> provauth).
package provauth

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/PHPCraftdream/rush/internal/agent/provider/hyper"
	"github.com/PHPCraftdream/rush/internal/agent/safety/notify"
	"github.com/PHPCraftdream/rush/internal/config"
	"github.com/PHPCraftdream/rush/internal/kit/sync/pubsub"
)

// errUnauthorizedRefreshUnavailable mirrors the root sentinel: no refresh
// path exists for the provider (moved from agent.errUnauthorizedRefreshUnavailable).
// Private + exported accessor: exported error vars are mutable state.
var errUnauthorizedRefreshUnavailable = errors.New("credential refresh is unavailable")

// ErrUnauthorizedRefreshUnavailable returns the sentinel returned when a
// provider has no credential refresh path (callers must use errors.Is).
func ErrUnauthorizedRefreshUnavailable() error { return errUnauthorizedRefreshUnavailable }

// errUnauthorizedRebuildUnavailable mirrors the root sentinel: a 401 retry
// cannot rebuild the call (moved from agent.errUnauthorizedRebuildUnavailable).
var errUnauthorizedRebuildUnavailable = errors.New("cannot retry unauthorized request without a call rebuild")

// ErrUnauthorizedRebuildUnavailable returns the sentinel returned when a 401
// retry has no call rebuild (callers must use errors.Is).
func ErrUnauthorizedRebuildUnavailable() error { return errUnauthorizedRebuildUnavailable }

// CredentialRefreshHost is the child-owned port the credential refresh
// component needs from the agent coordinator. Exported only because the
// component has to be wired from package agent.
type CredentialRefreshHost interface {
	// Snapshot returns the config store's atomic (config, generation) pair.
	Snapshot() (*config.Config, uint64)
	// ResolveCredential resolves a `$`-template config value.
	ResolveCredential(key string) (string, error)
	// RefreshOAuthTokenWithClient refreshes the provider's OAuth token over
	// the given client (global scope is fixed by the root adapter).
	RefreshOAuthTokenWithClient(ctx context.Context, providerCfg config.ProviderConfig, client *http.Client) error
	// SetProviderRuntimeAPIKeyIfTemplate swaps a template-resolved runtime
	// API key if the template still matches.
	SetProviderRuntimeAPIKeyIfTemplate(providerID, template, expectedAPIKey, apiKey string) bool
	// UpdateModels rebuilds the shared agent with fresh credentials.
	UpdateModels(ctx context.Context) error
	// Notify is the re-authentication notification publisher (nil when
	// notifications are not wired).
	Notify() pubsub.Publisher[notify.Notification]
	// DrainRefreshBudget is the detached 401-refresh budget (R4B-3).
	DrainRefreshBudget() time.Duration
	// RefreshOAuth2TokenFn is the test hook overriding OAuth refresh; nil
	// in production.
	RefreshOAuth2TokenFn() func(context.Context, config.ProviderConfig) error
	// ErrModelProviderNotConfigured is the root sentinel for a provider
	// missing from the current snapshot.
	ErrModelProviderNotConfigured() error
	// IsUnauthorized reports whether err is an HTTP 401 from the provider.
	IsUnauthorized(err error) bool
	// ResolveProviderHTTPClient builds the provider's policy HTTP client
	// (modelkit seam; modelkit cannot be imported here: cycle).
	ResolveProviderHTTPClient(cfg *config.Config, providerCfg config.ProviderConfig) (*http.Client, error)
}

// CredentialRefreshComponent owns proactive and 401-driven credential
// refresh, and the config input pairing the pinned-model rebuild consumes.
type CredentialRefreshComponent struct {
	host CredentialRefreshHost
}

// NewCredentialRefreshComponent wires the refresh component to its port.
func NewCredentialRefreshComponent(host CredentialRefreshHost) *CredentialRefreshComponent {
	return &CredentialRefreshComponent{host: host}
}

// RefreshTokenIfExpired proactively refreshes the OAuth token if it has expired.
func (c *CredentialRefreshComponent) RefreshTokenIfExpired(ctx context.Context, providerCfg config.ProviderConfig) error {
	_, err := c.RefreshExpiredToken(ctx, providerCfg)
	return err
}

// RefreshExpiredToken is RefreshTokenIfExpired that also says whether a
// refresh really happened: a caller that resolved its model BEFORE the refresh
// holds a client built on the old token and must rebuild it.
func (c *CredentialRefreshComponent) RefreshExpiredToken(ctx context.Context, providerCfg config.ProviderConfig) (bool, error) {
	if providerCfg.OAuthToken == nil || !providerCfg.OAuthToken.IsExpired() {
		return false, nil
	}
	slog.Debug("Token needs to be refreshed", "provider", providerCfg.ID)
	if err := c.RefreshOAuth2Token(ctx, providerCfg); err != nil {
		return false, err
	}
	return true, nil
}

// RebuildInputs returns the config snapshot and the named provider's config
// FROM THAT SAME snapshot, for the pinned-model rebuild paths (sub-agent
// refresh, summarize refresh). Fetching both from one store read is the
// whole point (round-9 F6 residual): the previous flow read providerCfg via
// currentProviderConfig's snapshot and let rebuildPinnedModel take a
// second, separately-timed snapshot for the globals, so a reload landing
// between the two reads handed the rebuild a mixed cross-generation pair.
func (c *CredentialRefreshComponent) RebuildInputs(providerID string) (*config.Config, config.ProviderConfig, error) {
	cfg, _ := c.host.Snapshot()
	providerCfg, ok := cfg.Providers.Get(providerID)
	if !ok {
		return nil, config.ProviderConfig{}, c.host.ErrModelProviderNotConfigured()
	}
	return cfg, providerCfg, nil
}

// CurrentProviderConfig returns the named provider's config from the current
// snapshot (moved verbatim from agent.currentProviderConfig).
func (c *CredentialRefreshComponent) CurrentProviderConfig(providerID string) (config.ProviderConfig, error) {
	cfg, _ := c.host.Snapshot()
	providerCfg, ok := cfg.Providers.Get(providerID)
	if !ok {
		return config.ProviderConfig{}, c.host.ErrModelProviderNotConfigured()
	}
	return providerCfg, nil
}

// PublishReauthenticate asks the operator to re-authenticate with providerID
// when it is the hyper provider (the only one with an interactive login flow
// behind the notification).
func (c *CredentialRefreshComponent) PublishReauthenticate(providerID string) {
	publisher := c.host.Notify()
	if publisher == nil || providerID != hyper.Name {
		return
	}
	publisher.Publish(pubsub.CreatedEvent, notify.Notification{
		Type:       notify.TypeReAuthenticate,
		ProviderID: providerID,
	})
}

// RefreshAfterUnauthorized refreshes providerID's credentials after a Drain
// attempt got a 401. It is the ONE place a Drain's 401 refreshes them: the turn
// loop that accounts the attempt calls it before the verdict, because a
// launcher (web wake, delegated child) never sees the error in time and the
// CLI's runInternal returns after the accounting. True means the credentials
// were refreshed (OAuth token or API-key template), so the next attempt can
// succeed and the 401 is a transient failure; false means there is no refresh
// path or it failed, and the 401 stays terminal.
func (c *CredentialRefreshComponent) RefreshAfterUnauthorized(ctx context.Context, providerID string) bool {
	if c == nil || providerID == "" {
		return false
	}
	_, providerCfg, err := c.RebuildInputs(providerID)
	if err != nil {
		return false
	}
	// The refresh has its own budget, detached from ctx: a slow auth endpoint
	// must not eat what the settle after it needs (R4B-3).
	refreshCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), c.host.DrainRefreshBudget())
	defer cancel()
	if err := c.RetryAfterUnauthorized(refreshCtx, providerCfg); err != nil {
		slog.Warn("401 on a Drain: credential refresh skipped", "provider", providerID, "error", err)
		return false
	}
	return true
}

// RunWithUnauthorizedRetry executes fn. If fn returns a 401 error, it
// attempts to refresh credentials and rebuilds the call before retrying.
// Returns the final error: from the retry if a retry was attempted, otherwise
// from the original run. Callers that need to notify the user on persistent
// failure should check isUnauthorized on the returned error.
//
// After credential refresh, rebuildCall is invoked to reconstruct the call
// with fresh credentials, ensuring the retry uses a new provider client
// rather than the stale pinned client from the original attempt (task #341,
// P1-2). A rebuild failure replaces the stale 401 so callers classify the
// terminal local failure correctly.
func (c *CredentialRefreshComponent) RunWithUnauthorizedRetry(ctx context.Context, providerCfg config.ProviderConfig, fn func() error, rebuildCall func() error) error {
	err := fn()
	if err != nil && c.host.IsUnauthorized(err) {
		retryErr := c.RetryAfterUnauthorized(ctx, providerCfg)
		if retryErr != nil {
			slog.Warn("401 retry skipped: credential refresh failed", "provider", providerCfg.ID, "error", retryErr)
			return err
		}
		// Rebuild with the refreshed provider client before retrying.
		if rebuildCall == nil {
			return errUnauthorizedRebuildUnavailable
		}
		if rebuildErr := rebuildCall(); rebuildErr != nil {
			return rebuildErr
		}
		return fn()
	}
	return err
}

// RetryAfterUnauthorized attempts to refresh credentials after receiving a 401
// and returns nil if retry should be attempted. This calls UpdateModels which
// clears the model cache and rebuilds the shared agent with fresh credentials
// (task #341, P1-3).
func (c *CredentialRefreshComponent) RetryAfterUnauthorized(ctx context.Context, providerCfg config.ProviderConfig) error {
	switch {
	case providerCfg.OAuthToken != nil:
		slog.Debug("Received 401. Refreshing token and retrying", "provider", providerCfg.ID)
		return c.RefreshOAuth2Token(ctx, providerCfg)
	case strings.Contains(providerCfg.APIKeyTemplate, "$"):
		slog.Debug("Received 401. Refreshing API Key template and retrying", "provider", providerCfg.ID)
		return c.RefreshApiKeyTemplate(ctx, providerCfg)
	default:
		return errUnauthorizedRefreshUnavailable
	}
}

// RefreshOAuth2Token refreshes the provider's OAuth token and rebuilds the
// shared agent. The nil-check/assignment split on RefreshOAuth2TokenFn (the
// root test hook) is the ledger-recorded conversion of
// `if c.refreshOAuth2TokenFn != nil` to a port accessor read.
func (c *CredentialRefreshComponent) RefreshOAuth2Token(ctx context.Context, providerCfg config.ProviderConfig) error {
	var err error
	if fn := c.host.RefreshOAuth2TokenFn(); fn != nil {
		err = fn(ctx, providerCfg)
	} else {
		// R5-2: refresh rides the SAME provider network policy (proxy/DNS
		// transport) inference uses, so an auth endpoint reachable only
		// through the configured route cannot split inference (works)
		// from refresh (fails). resolveProviderHTTPClient
		// returns (nil, nil) when NEITHER a proxy/DNS/DoH override NOR
		// debug logging is configured at all — that nil legitimately
		// means "no policy to enforce", and the helpers' historical
		// default-route client is correct for it. A non-nil clientErr is
		// different: policy WAS configured and its build failed, so
		// silently falling back to the default route here would perform
		// the token exchange over an unconfigured route the operator
		// explicitly meant to require (R5-2 residual, 2026-09-22 round-8
		// audit — the earlier "log and fall back" version of this code
		// did exactly that). Refuse instead of downgrading silently.
		// Pair a fresh same-generation provider entry with cfg. A removed
		// provider has no valid network/token pair to refresh.
		cfg, _ := c.host.Snapshot()
		if cfg == nil || cfg.Providers == nil {
			return fmt.Errorf("resolve provider network client for OAuth refresh: provider %s is no longer configured; refusing refresh", providerCfg.ID)
		}
		freshProviderCfg, ok := cfg.Providers.Get(providerCfg.ID)
		if !ok {
			return fmt.Errorf("resolve provider network client for OAuth refresh: provider %s is no longer configured; refusing refresh", providerCfg.ID)
		}
		providerCfg = freshProviderCfg
		httpClient, clientErr := c.host.ResolveProviderHTTPClient(cfg, providerCfg)
		if clientErr != nil {
			return fmt.Errorf("resolve provider network client for OAuth refresh: %w", clientErr)
		}
		// F6 round-12: hand the SAME providerCfg entry the client was
		// built from to the store, so the token it refreshes comes from
		// the exact generation the client came from instead of a fresh,
		// independently-timed store read.
		err = c.host.RefreshOAuthTokenWithClient(ctx, providerCfg, httpClient)
	}
	if err != nil {
		slog.Error("Failed to refresh OAuth token after 401 error", "provider", providerCfg.ID, "error", err)
		return err
	}
	if err := c.host.UpdateModels(ctx); err != nil {
		return err
	}
	return nil
}

// RefreshApiKeyTemplate re-resolves the API key from its `$` template and
// swaps the runtime key so the retry picks it up.
func (c *CredentialRefreshComponent) RefreshApiKeyTemplate(ctx context.Context, providerCfg config.ProviderConfig) error {
	// The template may come from the project: it needs consent again before
	// the shell runs it.
	if cfg, _ := c.host.Snapshot(); cfg != nil {
		if admit := cfg.ProviderAdmission(providerCfg.ID); admit != nil {
			if err := admit(ctx); err != nil {
				return err
			}
		}
	}
	newAPIKey, err := c.host.ResolveCredential(providerCfg.APIKeyTemplate)
	if err != nil {
		slog.Error("Failed to re-resolve API key after 401 error", "provider", providerCfg.ID, "error", err)
		return err
	}

	if !c.host.SetProviderRuntimeAPIKeyIfTemplate(providerCfg.ID, providerCfg.APIKeyTemplate, providerCfg.APIKey, newAPIKey) {
		return errUnauthorizedRefreshUnavailable
	}

	if err := c.host.UpdateModels(ctx); err != nil {
		return err
	}
	return nil
}
