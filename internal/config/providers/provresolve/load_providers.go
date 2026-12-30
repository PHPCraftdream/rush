// Provider and model resolution: merging catwalk's known providers with
// user config (plus local CLI providers and custom-provider model
// discovery), and computing the effective smart/fast model selection
// written back into cfg.Models.
package provresolve

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"charm.land/catwalk/pkg/catwalk"
	cfgmodel "github.com/PHPCraftdream/rush/internal/config/model"
	envresolve "github.com/PHPCraftdream/rush/internal/config/model/envresolve"
	"github.com/PHPCraftdream/rush/internal/config/providers/catalog"
	"github.com/PHPCraftdream/rush/internal/config/providers/catalogsrc"
	"github.com/PHPCraftdream/rush/internal/config/providers/discover"
	"github.com/PHPCraftdream/rush/internal/kit/sys/env"
)

var (
	ignoredRequestLimits  sync.Map
	DiscoverZAIEffortDocs = discover.DiscoverZAIEffortDocs
)

func warnIgnoredRequestLimits(cfg *cfgmodel.Config) {
	if cfg == nil || cfg.Options == nil {
		return
	}
	for id := range cfg.Options.MaxConcurrentRequests {
		provider, ok := cfg.Providers.Get(id)
		reason := "unknown provider"
		if ok {
			if cfgmodel.IsLocalCLIProvider(id, string(provider.Type)) {
				reason = "CLI provider"
			} else {
				continue
			}
		}
		if _, loaded := ignoredRequestLimits.LoadOrStore(id, struct{}{}); !loaded {
			slog.Warn("Ignoring options.max_concurrent_requests entry", "provider", id, "reason", reason)
		}
	}
}

// scoped resolves value as field of providerID through a per-field view of
// resolver; the view shares the concrete resolver (its admission option
// survives rebasing) instead of replacing it with a wrapper.
func scoped(resolver envresolve.VariableResolver, providerID, field, value string) (string, error) {
	return envresolve.WithFieldScope(resolver, providerID, field).ResolveValue(value)
}

// ErrNoProviders means the defaults are disabled and no custom provider is left.
var ErrNoProviders = errors.New("default providers are disabled and there are no custom providers are configured")

func ConfigureProvidersWithScope(ctx context.Context, cfg *cfgmodel.Config, baseEnv env.Env, resolver envresolve.VariableResolver, knownProviders []catwalk.Provider, dropField func(cfgmodel.Scope, string), cliModels func() []catalog.LocalCLIModel, discoveryScope map[string]bool) error {
	// Reset the endpoint-drop record from any previous run (see
	// endpointDroppedProviders): this call's drops must not be confused with
	// an earlier run's.
	cfg.ResetEndpointDroppedProviders()
	knownProviderNames := make(map[string]bool)
	// An empty key is not a provider id, and the resolver reads it as "no
	// provider", which consent admission does not gate.
	if _, ok := cfg.Providers.Get(""); ok {
		slog.Warn("Skipping a provider with an empty id")
		cfg.Providers.Del("")
	}

	// Overlay RUSH_X -> X explicitly for both env.Get lookups below and
	// the resolver, rather than mutating the process environment (see
	// RushEnvOverlay's doc comment for why). The overlay is scoped to
	// this call: no global state changes, so concurrent reloads/resolves
	// never see or clobber each other's overlay.
	overlay := RushEnvOverlay(baseEnv)
	env := env.NewOverlay(baseEnv, overlay)
	if len(overlay) > 0 {
		if rebased := envresolve.RebaseShellResolverEnv(resolver, env); rebased != nil {
			// Preserve the caller's expander override (tests), the bound ctx
			// and the consent admission check (WithAdmissionCheck) — only the
			// env changes here, not the resolver's other behaviour.
			resolver = rebased
		} else {
			// Fail closed when preservation cannot be established: a
			// non-concrete resolver cannot be inspected for its admission
			// check, so rebasing would produce an unguarded resolver. A
			// concrete shell resolver without an admission check is the
			// historical unguarded baseline and keeps its (absent) gate.
			admission, ok := envresolve.ShellResolverAdmission(resolver)
			if resolver != nil && !ok {
				return fmt.Errorf("RUSH_ env overlay rebasing refused: variable resolver does not carry the consent admission gate: %w", envresolve.ErrAdmissionDenied)
			}
			opts := []envresolve.ShellResolverOption{envresolve.WithContext(ctx)}
			if admission != nil {
				opts = append(opts, envresolve.WithAdmissionCheck(admission))
			}
			resolver = envresolve.NewShellVariableResolver(env, opts...)
		}
	}

	// With default providers disabled, omit catalog entries. An explicitly
	// authenticated ChatGPT Codex provider remains registered; other user
	// providers continue through custom-provider validation.
	if cfg.Options.DisableDefaultProviders {
		knownProviders = nil
		if provider, ok := cfg.Providers.Get("openai-codex"); ok && provider.OAuthToken != nil {
			knownProviders = append(knownProviders, catalogsrc.CodexProvider())
		}
	}
	knownProviders = catalogsrc.MergeSupplementalCatalogModels(knownProviders)
	// A terminal admission denial (consent revoked since capture) aborts the
	// whole provider load even though this is an optional catalog merge.
	knownProviders, err := catalogsrc.MergeConfirmedCatalogModels(knownProviders, cfg, resolver)
	if err != nil {
		return err
	}

	// Model metadata the user configured explicitly (ContextWindow > 0 /
	// DefaultMaxTokens > 0 in rush.json). The facts overlay never touches
	// these fields, not even to raise them to the documented floor; a zero
	// in the config (e.g. a `rush providers update` dump) is unknown, not a
	// user value, and so is a positive value that exactly equals the
	// catalog's raw number for the same model -- that is the dump itself
	// (ForgetDumpedUserSet below and in the Codex branch).
	userSet := make(map[string]map[string]discover.UserModelFacts)
	for id, pc := range cfg.Providers.Seq2() {
		for _, model := range pc.Models {
			if model.ContextWindow == 0 && model.DefaultMaxTokens == 0 {
				continue
			}
			set := userSet[id]
			if set == nil {
				set = make(map[string]discover.UserModelFacts)
				userSet[id] = set
			}
			set[model.ID] = discover.UserModelFacts{
				ContextWindow:    model.ContextWindow > 0,
				DefaultMaxTokens: model.DefaultMaxTokens > 0,
			}
		}
	}
	// The catalog every known provider ships with is available right here.
	for _, p := range knownProviders {
		if pc, ok := cfg.Providers.Get(string(p.ID)); ok {
			ForgetDumpedUserSet(userSet, string(p.ID), pc.Models, p.Models)
		}
	}

	for _, p := range knownProviders {
		// Catalog providers may expose shared model slices; never mutate them
		// while preparing provider-specific overrides.
		p.Models = slices.Clone(p.Models)
		knownProviderNames[string(p.ID)] = true
		config, configExists := cfg.Providers.Get(string(p.ID))
		// if the user configured a known provider we need to allow it to override a couple of parameters
		if configExists {
			if config.BaseURL != "" {
				p.APIEndpoint = config.BaseURL
			}
			if config.APIKey != "" {
				p.APIKey = config.APIKey
			}
			if len(config.Models) > 0 {
				models := []catwalk.Model{}
				seen := make(map[string]bool)
				catalog := make(map[string]catwalk.Model, len(p.Models))
				for _, model := range p.Models {
					catalog[model.ID] = model
				}

				for _, model := range config.Models {
					if seen[model.ID] {
						continue
					}
					seen[model.ID] = true
					if model.Name == "" {
						model.Name = model.ID
					}
					// A zero is unknown, not a value: a dump written by
					// `rush providers update` carries zeros that must not
					// shadow what the catalog knows about the same model.
					if base, ok := catalog[model.ID]; ok {
						if model.ContextWindow == 0 {
							model.ContextWindow = base.ContextWindow
						}
						if model.DefaultMaxTokens == 0 {
							model.DefaultMaxTokens = base.DefaultMaxTokens
						}
					}
					models = append(models, model)
				}
				for _, model := range p.Models {
					if seen[model.ID] {
						continue
					}
					seen[model.ID] = true
					if model.Name == "" {
						model.Name = model.ID
					}
					models = append(models, model)
				}

				p.Models = models
			}
		}
		key, keyErr := scoped(resolver, string(p.ID), "api_key", p.APIKey)
		endpoint, endpointErr := scoped(resolver, string(p.ID), "base_url", p.APIEndpoint)
		// A terminal admission denial aborts the load even where the values
		// only feed an optional model-cache lookup: never swallow consent.
		if denied := envresolve.AdmissionDenied(keyErr); denied != nil {
			return denied
		}
		if denied := envresolve.AdmissionDenied(endpointErr); denied != nil {
			return denied
		}
		if keyErr == nil && endpointErr == nil && key != "" && endpoint != "" {
			p.Models = catalogsrc.MergeConfirmedModels(p.Models, catalogsrc.ReadFreshConfirmedModels(string(p.ID), strings.TrimSpace(endpoint), key))
		}

		headers := map[string]string{}
		if len(p.DefaultHeaders) > 0 {
			maps.Copy(headers, p.DefaultHeaders)
		}
		if len(config.ExtraHeaders) > 0 {
			maps.Copy(headers, config.ExtraHeaders)
		}
		// Provider headers use the same error contract as MCP headers:
		// a failing $(...) aborts the provider load with a clear
		// message, and a header that resolves to the empty string
		// (unset bare $VAR under lenient nounset, $(echo), or literal
		// "") is dropped from the outgoing request.
		for k, v := range headers {
			resolved, err := scoped(resolver, string(p.ID), "header."+k, v)
			if err != nil {
				return fmt.Errorf("resolving provider %s header %q: %w", p.ID, k, err)
			}
			if resolved == "" {
				delete(headers, k)
				continue
			}
			headers[k] = resolved
		}
		prepared := cfgmodel.ProviderConfig{
			ID:                 string(p.ID),
			Name:               p.Name,
			BaseURL:            p.APIEndpoint,
			APIKey:             p.APIKey,
			APIKeyTemplate:     p.APIKey, // Store original template for re-resolution
			OAuthToken:         config.OAuthToken,
			Type:               p.Type,
			Disable:            config.Disable,
			SystemPromptPrefix: config.SystemPromptPrefix,
			ExtraHeaders:       headers,
			ExtraBody:          config.ExtraBody,
			ExtraParams:        make(map[string]string),
			Models:             p.Models,
			PeakHours:          config.PeakHours,
			Network:            config.Network, // provider-level network override must survive the rebuild
			ResponsesTransport: config.ResponsesTransport,
		}

		switch {
		case p.ID == catwalk.InferenceProviderAnthropic && config.OAuthToken != nil:
			// Claude Code subscription is not supported anymore. Remove to show onboarding.
			// removeConfigFieldBestEffort persists the deletion to disk under a
			// short, internal-only timeout (NOT RemoveConfigField's full 30s):
			// this call runs inside Load/reloadFromDiskLocked while publishMu is
			// held for the whole call, so a stall waiting on a contended or
			// wedged sibling process's sidecar lock would freeze the entire
			// config subsystem (including app startup) rather than just this
			// cleanup. See internalConfigWriteLockTimeout. Its auto-reload is a
			// no-op here regardless (the caller already holds publishMu). The
			// in-memory state stays consistent via Providers.Del below, and any
			// racing reload — or a future successful call to this same cleanup —
			// re-reads/retries the removal from disk.
			dropField(cfgmodel.ScopeGlobal, "providers.anthropic")
			cfg.Providers.Del(string(p.ID))
			continue
		case p.ID == catwalk.InferenceProviderCopilot && config.OAuthToken != nil:
			prepared.SetupGitHubCopilot()
		}

		switch p.ID {
		// Handle specific providers that require additional configuration
		// Fork patch: Codex uses account OAuth and an account-scoped model catalog.
		// See CHANGELOG.fork.md (Section 4.M).
		case catwalk.InferenceProvider("openai-codex"):
			if config.OAuthToken == nil {
				if configExists {
					slog.Warn("Skipping OpenAI Codex provider because no OAuth login is configured")
					cfg.Providers.Del(string(p.ID))
				}
				continue
			}
			prepared.BaseURL = discover.ApplyCodexConfig(config.ExtraHeaders)
			if !prepared.Disable && discoveryEnabled(discoveryScope, prepared.ID) {
				discoverCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
				providerClient, err := cfg.ProviderHTTPClient(prepared)
				var models []catwalk.Model
				if err == nil {
					models, err = catalogsrc.CachedProviderModels(discoverCtx, prepared.ID, prepared.BaseURL,
						discover.CodexCatalogIdentity(config.OAuthToken.AccountID, config.OAuthToken.AccessToken),
						func(ctx context.Context) ([]catwalk.Model, error) {
							return discover.DiscoverCodexModels(ctx, providerClient, config.OAuthToken.AccessToken, config.OAuthToken.AccountID)
						})
				}
				cancel()
				if err != nil {
					slog.Warn("OpenAI Codex model discovery failed", "provider", p.ID, "error", err)
				} else {
					// The account catalog is only known now: a dump of its
					// raw numbers in rush.json must not stay user-set.
					ForgetDumpedUserSet(userSet, string(p.ID), config.Models, models)
					prepared.Models = MergeCodexModels(prepared.Models, models)
					prepared.LiveEfforts = liveEffortsFromModels(models)
				}
			}
			cfg.Providers.Set(string(p.ID), prepared)
			continue

		case catwalk.InferenceProviderVertexAI:
			var (
				project  = env.Get("VERTEXAI_PROJECT")
				location = env.Get("VERTEXAI_LOCATION")
			)
			if project == "" || location == "" {
				if configExists {
					slog.Warn("Skipping Vertex AI provider due to missing credentials")
					cfg.Providers.Del(string(p.ID))
				}
				continue
			}
			prepared.ExtraParams["project"] = project
			prepared.ExtraParams["location"] = location
		case catwalk.InferenceProviderAzure:
			endpoint, err := scoped(resolver, string(p.ID), "base_url", p.APIEndpoint)
			if denied := envresolve.AdmissionDenied(err); denied != nil {
				return denied
			}
			if err != nil || endpoint == "" {
				if configExists {
					slog.Warn("Skipping Azure provider due to missing API endpoint", "provider", p.ID, "error", err)
					cfg.Providers.Del(string(p.ID))
				}
				continue
			}
			prepared.BaseURL = endpoint
			prepared.ExtraParams["apiVersion"] = env.Get("AZURE_OPENAI_API_VERSION")
		case catwalk.InferenceProviderBedrock:
			if p.APIKey == "" && !hasAWSCredentials(env) {
				if configExists {
					slog.Warn("Skipping Bedrock provider due to missing AWS credentials")
					cfg.Providers.Del(string(p.ID))
				}
				continue
			}
		case catwalk.InferenceProvider("hyper"):
			if apiKey := env.Get("HYPER_API_KEY"); apiKey != "" {
				prepared.APIKey = apiKey
				prepared.APIKeyTemplate = apiKey
			} else {
				v, err := scoped(resolver, string(p.ID), "api_key", p.APIKey)
				if denied := envresolve.AdmissionDenied(err); denied != nil {
					return denied
				}
				if v == "" || err != nil {
					if configExists {
						slog.Warn("Skipping Hyper provider due to missing API key", "provider", p.ID)
						cfg.Providers.Del(string(p.ID))
					}
					continue
				}
			}
		case catwalk.InferenceProviderZAI:
			// Fork patch (orchestrator UX): ZAI_API_KEY (the primary) is
			// resolved through the configured template, which is either an
			// explicit providers.zai.api_key override or the embedded
			// "$ZAI_API_KEY" default. ZHIPU_API_KEY is accepted as a
			// fallback so users coming from Zhipu AI's own tooling, which
			// documents that variable name, don't need to set a second
			// variable. It's only consulted when the primary resolves
			// CLEANLY to empty, so ZAI_API_KEY always wins. Both names
			// honour the RUSH_ prefix via the overlay built above.
			v, err := scoped(resolver, string(p.ID), "api_key", p.APIKey)
			if denied := envresolve.AdmissionDenied(err); denied != nil {
				return denied
			}
			switch {
			case err != nil:
				// An explicitly configured api_key (e.g. a "$(...)" command)
				// that FAILED to resolve is a real misconfiguration. Warn and
				// skip like the default case rather than silently masking the
				// failure with the ZHIPU fallback and then sending requests
				// with the wrong/rotated key.
				if configExists {
					slog.Warn("Skipping Z.AI provider due to API key resolution error", "provider", p.ID, "error", err)
					cfg.Providers.Del(string(p.ID))
				}
				continue
			case v == "":
				// Primary resolved cleanly to empty (ZAI_API_KEY unset). Fall
				// back to ZHIPU_API_KEY if present, else warn+skip.
				if apiKey := env.Get("ZHIPU_API_KEY"); apiKey != "" {
					prepared.APIKey = apiKey
					prepared.APIKeyTemplate = apiKey
				} else {
					if configExists {
						slog.Warn("Skipping Z.AI provider due to missing API key", "provider", p.ID)
						cfg.Providers.Del(string(p.ID))
					}
					continue
				}
			}
			// v != "" && err == nil: the primary key resolved — keep the
			// template unchanged so ZAI_API_KEY wins.

		default:
			// if the provider api or endpoint are missing we skip them
			v, err := scoped(resolver, string(p.ID), "api_key", p.APIKey)
			if denied := envresolve.AdmissionDenied(err); denied != nil {
				return denied
			}
			if v == "" || err != nil {
				if configExists {
					slog.Warn("Skipping provider due to missing API key", "provider", p.ID)
					cfg.Providers.Del(string(p.ID))
				}
				continue
			}
		}
		if (p.ID == catwalk.InferenceProvider("stepfun") || p.ID == catwalk.InferenceProviderZAI) &&
			!prepared.Disable && (config.AutoDiscoverModels == nil || *config.AutoDiscoverModels) &&
			discoveryEnabled(discoveryScope, prepared.ID) {
			key, keyErr := scoped(resolver, string(prepared.ID), "api_key", prepared.APIKey)
			endpoint, endpointErr := scoped(resolver, string(prepared.ID), "base_url", prepared.BaseURL)
			if denied := envresolve.AdmissionDenied(keyErr); denied != nil {
				return denied
			}
			if denied := envresolve.AdmissionDenied(endpointErr); denied != nil {
				return denied
			}
			if keyErr == nil && endpointErr == nil && key != "" && endpoint != "" {
				discoverCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
				providerClient, discoverErr := cfg.ProviderHTTPClient(prepared)
				var live []catwalk.Model
				if discoverErr == nil {
					live, discoverErr = catalogsrc.CachedProviderModels(discoverCtx, prepared.ID, endpoint, key,
						func(ctx context.Context) ([]catwalk.Model, error) {
							// Nested discovery resolves through the same
							// per-provider scoped view; a denial propagates.
							return discover.DiscoverProviderCatalog(ctx, discover.Config{
								ID: prepared.ID, BaseURL: endpoint, APIKey: key, ExtraHeaders: prepared.ExtraHeaders,
								HTTPClient: providerClient,
							}, envresolve.WithFieldScope(resolver, string(prepared.ID), "discovery"))
						})
				}
				cancel()
				// A terminal admission denial aborts the load instead of
				// being logged as a per-provider warning.
				if denied := envresolve.AdmissionDenied(discoverErr); denied != nil {
					return denied
				}
				if discoverErr != nil {
					slog.Warn("Provider model discovery failed; retaining configured catalog",
						"provider", prepared.ID, "error", discoverErr)
				} else {
					prepared.LiveEfforts = liveEffortsFromModels(live)
					if p.ID == catwalk.InferenceProvider("stepfun") && len(config.Models) == 0 {
						prepared.Models = live
					} else {
						prepared.Models = MergeProviderModels(prepared.Models, live)
					}
				}
			}
		}
		if p.ID == catwalk.InferenceProviderZAI && !prepared.Disable && prepared.BaseURL != "" && discoveryEnabled(discoveryScope, string(p.ID)) {
			documentCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			documented, docsErr := catalogsrc.CachedProviderModels(documentCtx, "zai-docs",
				discover.ZAIEffortDocsURL, "public", DiscoverZAIEffortDocs)
			cancel()
			if docsErr != nil {
				slog.Warn("Z.AI effort documentation unavailable; omitting unverified effort controls",
					"error", docsErr)
			} else {
				byID := make(map[string]*catwalk.Model, len(documented))
				for i := range documented {
					byID[documented[i].ID] = &documented[i]
				}
				for i := range prepared.Models {
					id := prepared.Models[i].ID
					if _, live := prepared.LiveEfforts[id]; live {
						continue
					}
					if model := byID[id]; model != nil {
						if prepared.LiveEfforts == nil {
							prepared.LiveEfforts = make(map[string]cfgmodel.ModelEffortInfo)
						}
						prepared.LiveEfforts[id] = cfgmodel.ModelEffortInfo{Levels: model.ReasoningLevels}
						prepared.Models[i].ReasoningLevels = model.ReasoningLevels
						prepared.Models[i].DefaultReasoningEffort = ""
						prepared.Models[i].CanReason = true
					}
				}
			}
		}
		cfg.Providers.Set(string(p.ID), prepared)
	}

	// Add locally available CLI models (claude, gemini, etc.) as a built-in provider.
	// This runs after catwalk providers so CLI models appear alongside API models.
	if cliModels != nil {
		if specs := cliModels(); len(specs) > 0 {
			models := make([]catwalk.Model, 0, len(specs))
			for _, spec := range specs {
				models = append(models, catwalk.Model{
					ID:               spec.ID,
					Name:             spec.Name,
					ContextWindow:    spec.ContextWindow,
					DefaultMaxTokens: 32768,
				})
			}
			// Start from whatever is already in c.Providers for this ID (loaded
			// from rush.json on this same pass) rather than a bare literal, so
			// user-set fields — peak_hours, disable, a custom display name,
			// system_prompt_prefix, etc. — survive being re-synthesized here on
			// every config load/reload. Only ID/Type/Models are ever
			// auto-derived; everything else is user-owned and must round-trip.
			// This block used to always overwrite with a fresh literal, which
			// silently discarded peak_hours (and any other custom field) for
			// this provider on every single load.
			provider, existed := cfg.Providers.Get(catalog.LocalCLIProviderID)
			if !existed {
				provider = cfgmodel.ProviderConfig{Name: "Local CLI"}
			}
			provider.ID = catalog.LocalCLIProviderID
			provider.Type = catalog.LocalCLIProviderType
			provider.Models = models
			cfg.Providers.Set(catalog.LocalCLIProviderID, provider)
			knownProviderNames[catalog.LocalCLIProviderID] = true // skip custom-provider validation
		}
	}

	// Discover models concurrently for custom providers that need it.
	// A provider needs discovery when discover_models is explicitly true,
	// or when the models list is empty (auto-trigger, unless opted out).
	type discoveryResult struct {
		models []catwalk.Model
		err    error
	}

	discoveryResults := make(map[string]discoveryResult)
	var discoverMu sync.Mutex
	var discoverWg sync.WaitGroup

	discoverCtx, discoverCancel := context.WithTimeout(ctx, 3*time.Second)
	for id, pc := range cfg.Providers.Seq2() {
		if knownProviderNames[id] {
			continue
		}
		if pc.Disable || pc.BaseURL == "" {
			continue
		}
		wantsDiscovery := pc.AutoDiscoverModels != nil && *pc.AutoDiscoverModels
		autoTrigger := len(pc.Models) == 0 && (pc.AutoDiscoverModels == nil || *pc.AutoDiscoverModels)
		if !wantsDiscovery && !autoTrigger {
			continue
		}
		providerID := cmp.Or(pc.ID, id)
		providerClient, clientErr := cfg.ProviderHTTPClient(pc)
		if clientErr != nil {
			discoverMu.Lock()
			discoveryResults[id] = discoveryResult{err: fmt.Errorf("provider %s: network settings: %w", providerID, clientErr)}
			discoverMu.Unlock()
			continue
		}
		dcfg := discover.Config{
			ID:             providerID,
			BaseURL:        pc.BaseURL,
			APIKey:         pc.APIKey,
			ExtraHeaders:   pc.ExtraHeaders,
			ExistingModels: pc.Models,
			HTTPClient:     providerClient,
		}
		providerType := cmp.Or(pc.Type, catwalk.TypeOpenAICompat)
		// Nested discovery adapters resolve provider-derived fields through a
		// per-provider scoped view, so their expansions stay gated. The
		// provenance key is the MAP key id (the identity the consent
		// provenance metadata and cfgstore scoping are stamped with), never
		// the display id from pc.ID: an alias in pc.ID must not launder the
		// expansion out of the provider's project-tier gate.
		discoveryResolver := envresolve.WithFieldScope(resolver, id, "discovery")
		discoverWg.Go(func() {
			models, err := discover.DiscoverModels(discoverCtx, dcfg, discoveryResolver)
			if err == nil && len(models) > 0 {
				if enricher := discover.GetEnricher(string(providerType)); enricher != nil {
					// The enrichment error is otherwise ignored, but a
					// terminal admission denial must reach discoveryResults
					// and abort the load.
					enriched, enrichErr := enricher.EnrichModels(discoverCtx, dcfg, discoveryResolver, models)
					models = enriched
					if denied := envresolve.AdmissionDenied(enrichErr); denied != nil {
						err = denied
					}
				}
			}
			discoverMu.Lock()
			discoveryResults[id] = discoveryResult{models: models, err: err}
			discoverMu.Unlock()
		})
	}
	discoverWg.Wait()
	discoverCancel()
	// A terminal admission denial inside any discovery goroutine aborts the
	// whole provider load instead of being logged as a per-provider warning.
	for _, result := range discoveryResults {
		if denied := envresolve.AdmissionDenied(result.err); denied != nil {
			return denied
		}
	}

	// validate the custom providers
	for id, providerConfig := range cfg.Providers.Seq2() {
		if knownProviderNames[id] {
			continue
		}

		// Make sure the provider ID is set
		providerConfig.ID = id
		providerConfig.Name = cmp.Or(providerConfig.Name, id) // Use ID as name if not set
		// default to OpenAI if not set
		providerConfig.Type = cmp.Or(providerConfig.Type, catwalk.TypeOpenAICompat)
		if catalogsrc.SupportsModelVerification(string(providerConfig.Type)) {
			key, keyErr := scoped(resolver, id, "api_key", providerConfig.APIKey)
			endpoint, endpointErr := scoped(resolver, id, "base_url", providerConfig.BaseURL)
			if denied := envresolve.AdmissionDenied(keyErr); denied != nil {
				return denied
			}
			if denied := envresolve.AdmissionDenied(endpointErr); denied != nil {
				return denied
			}
			if keyErr == nil && endpointErr == nil && key != "" && endpoint != "" {
				confirmed := catalogsrc.ReadFreshConfirmedModels(id, strings.TrimSpace(endpoint), key)
				seen := make(map[string]struct{}, len(providerConfig.Models)+len(confirmed))
				for _, model := range providerConfig.Models {
					seen[model.ID] = struct{}{}
				}
				for _, model := range confirmed {
					if _, exists := seen[model.ID]; !exists {
						providerConfig.Models = append(providerConfig.Models, model)
						seen[model.ID] = struct{}{}
					}
				}
			}
		}
		if !slices.Contains(catwalk.KnownProviderTypes(), providerConfig.Type) &&
			providerConfig.Type != catalog.HyperName &&
			!discover.IsKnownCustomProvider(string(providerConfig.Type)) {
			slog.Warn("Skipping custom provider due to unsupported provider type", "provider", id)
			cfg.Providers.Del(id)
			continue
		}

		if providerConfig.Disable {
			slog.Debug("Skipping custom provider due to disable flag", "provider", id)
			cfg.Providers.Del(id)
			continue
		}
		// A ChatGPT Codex account authenticated by an OAuth token is a built-in
		// provider, not a custom one: it has no API key and its endpoint is fixed
		// in code, so "missing API key/endpoint" says nothing about it. It only
		// reaches this loop when the known-provider list was not built (the
		// custom-providers-only load); the entry is dropped here as before, just
		// without the misleading warnings.
		if id == "openai-codex" && providerConfig.OAuthToken != nil {
			slog.Debug("Skipping OAuth-authenticated Codex provider in custom-provider validation", "provider", id)
			cfg.Providers.Del(id)
			continue
		}
		if providerConfig.APIKey == "" {
			slog.Warn("Provider is missing API key, this might be OK for local providers", "provider", id)
		}
		if providerConfig.BaseURL == "" {
			slog.Warn("Skipping custom provider due to missing API endpoint", "provider", id)
			cfg.NoteEndpointDroppedProvider(id)
			cfg.Providers.Del(id)
			continue
		}

		// Apply discovery results if available.
		if result, ok := discoveryResults[id]; ok {
			if result.err != nil {
				slog.Warn("Model discovery failed", "provider", id, "error", result.err)
				if len(providerConfig.Models) == 0 {
					slog.Warn("Skipping provider with no models after failed discovery", "provider", id)
					cfg.Providers.Del(id)
					continue
				}
			} else if len(result.models) > 0 {
				providerConfig.Models = result.models
				slog.Info("Discovered models for provider", "provider", id, "count", len(result.models))
			}
		}

		if len(providerConfig.Models) == 0 {
			slog.Warn("Skipping custom provider because the provider has no models", "provider", id)
			cfg.Providers.Del(id)
			continue
		}
		apiKey, err := scoped(resolver, id, "api_key", providerConfig.APIKey)
		if denied := envresolve.AdmissionDenied(err); denied != nil {
			return denied
		}
		if apiKey == "" || err != nil {
			slog.Warn("Provider is missing API key, this might be OK for local providers", "provider", id)
		}
		baseURL, err := scoped(resolver, id, "base_url", providerConfig.BaseURL)
		if denied := envresolve.AdmissionDenied(err); denied != nil {
			return denied
		}
		if baseURL == "" || err != nil {
			slog.Warn("Skipping custom provider due to missing API endpoint", "provider", id, "error", err)
			cfg.NoteEndpointDroppedProvider(id)
			cfg.Providers.Del(id)
			continue
		}

		// Custom-provider headers share the MCP error contract; see
		// the known-provider loop above.
		for k, v := range providerConfig.ExtraHeaders {
			resolved, err := scoped(resolver, id, "header."+k, v)
			if err != nil {
				return fmt.Errorf("resolving provider %s header %q: %w", id, k, err)
			}
			if resolved == "" {
				delete(providerConfig.ExtraHeaders, k)
				continue
			}
			providerConfig.ExtraHeaders[k] = resolved
		}

		cfg.Providers.Set(id, providerConfig)
	}

	if cfg.Providers.Len() == 0 && cfg.Options.DisableDefaultProviders {
		return ErrNoProviders
	}

	// Model metadata overlay: the single point where the documented facts
	// table (discover.ApplyModelFacts) is applied, including the zai
	// GLM-5.3 ensure-present template. It runs LAST -- after the known-,
	// local-cli- and custom-provider branches above -- so it has the final
	// word on ContextWindow/DefaultMaxTokens, and the provider-discovered and
	// explicit context_windows layers are resolved right after it.
	for id, pc := range cfg.Providers.Seq2() {
		pc.Models = discover.ApplyModelFacts(id, pc.Models, userSet[id])
		discovery, discoveryErr := providerContextDiscovery(resolver, id, pc, nil)
		if denied := envresolve.AdmissionDenied(discoveryErr); denied != nil {
			return denied
		}
		pc.Models = cfgmodel.ApplyContextWindowLayers(id, string(pc.Type), pc.Models, discovery.Windows, cfg.ContextWindows)
		cfg.Providers.Set(id, pc)
	}

	// Validate peak_hours for every configured provider (known, custom,
	// and CLI) in either form: the legacy single window's HH:MM strings
	// or the weekly policy's timezone, windows, and pause stamp. A
	// malformed value is a hard config-load error, not a silent skip.
	for id, pc := range cfg.Providers.Seq2() {
		if pc.PeakHours == nil {
			continue
		}
		if err := pc.PeakHours.Validate(); err != nil {
			return fmt.Errorf("provider %s: %w", id, err)
		}
	}

	warnIgnoredRequestLimits(cfg)
	return nil
}
