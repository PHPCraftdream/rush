// Model-list merge helpers for provider configuration: reconciling
// configured, catalog and live-discovered model rows.
package provresolve

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"charm.land/catwalk/pkg/catwalk"
	"github.com/PHPCraftdream/rush/internal/config/domains/datadir"
	"github.com/PHPCraftdream/rush/internal/config/io/slots"
	cfgmodel "github.com/PHPCraftdream/rush/internal/config/model"
	envresolve "github.com/PHPCraftdream/rush/internal/config/model/envresolve"
	"github.com/PHPCraftdream/rush/internal/config/providers/catalogsrc"
	"github.com/PHPCraftdream/rush/internal/config/providers/discover"
)

// ForgetDumpedUserSet clears the user-set flags of config rows whose values
// equal the catalog's raw numbers -- a `rush providers update` dump of a
// catalog that is only fetched later (the Codex account catalog, inside the
// provider loop) must not block the facts overlay. Rows absent from the
// catalog keep their flags, and the entry vanishes once nothing is set.
func ForgetDumpedUserSet(userSet map[string]map[string]discover.UserModelFacts, providerID string, configModels, catalog []catwalk.Model) {
	if len(catalog) == 0 {
		return
	}
	byID := make(map[string]catwalk.Model, len(catalog))
	for _, model := range catalog {
		byID[model.ID] = model
	}
	set := userSet[providerID]
	for _, model := range configModels {
		entry, tracked := set[model.ID]
		if !tracked {
			continue
		}
		base, inCatalog := byID[model.ID]
		if !inCatalog {
			continue
		}
		if model.ContextWindow == base.ContextWindow {
			entry.ContextWindow = false
		}
		if model.DefaultMaxTokens == base.DefaultMaxTokens {
			entry.DefaultMaxTokens = false
		}
		if !entry.ContextWindow && !entry.DefaultMaxTokens {
			delete(set, model.ID)
			continue
		}
		set[model.ID] = entry
	}
}

func MergeCodexModels(configured, discovered []catwalk.Model) []catwalk.Model {
	models := make([]catwalk.Model, 0, len(configured))
	seen := make(map[string]struct{}, len(configured))
	for _, model := range configured {
		if _, exists := seen[model.ID]; exists {
			continue
		}
		seen[model.ID] = struct{}{}
		models = append(models, model)
	}
	for _, model := range discovered {
		if _, exists := seen[model.ID]; exists {
			continue
		}
		seen[model.ID] = struct{}{}
		models = append(models, model)
	}
	return models
}

func liveEffortsFromModels(models []catwalk.Model) map[string]cfgmodel.ModelEffortInfo {
	var efforts map[string]cfgmodel.ModelEffortInfo
	for i := range models {
		if len(models[i].ReasoningLevels) == 0 {
			continue
		}
		if efforts == nil {
			efforts = make(map[string]cfgmodel.ModelEffortInfo)
		}
		efforts[models[i].ID] = cfgmodel.ModelEffortInfo{
			Levels: models[i].ReasoningLevels, Default: models[i].DefaultReasoningEffort,
		}
	}
	return efforts
}

func MergeProviderModels(configured, live []catwalk.Model) []catwalk.Model {
	result := make([]catwalk.Model, len(configured))
	copy(result, configured)
	indices := make(map[string]int, len(configured))
	for i := range result {
		indices[result[i].ID] = i
	}
	for i := range live {
		model := &live[i]
		if index, exists := indices[model.ID]; exists {
			if model.ContextWindow > 0 {
				result[index].ContextWindow = model.ContextWindow
			}
			if model.Name != model.ID {
				result[index].Name = model.Name
			}
			if len(model.ReasoningLevels) > 0 {
				result[index].CanReason = true
				result[index].ReasoningLevels = model.ReasoningLevels
				result[index].DefaultReasoningEffort = model.DefaultReasoningEffort
			}
			continue
		}
		indices[model.ID] = len(result)
		result = append(result, *model)
	}
	return result
}

// ContextDiscovery is the provider-reported context-window layer read from a
// confirmed-models cache entry.
type ContextDiscovery struct {
	Windows   map[string]int64
	FetchedAt time.Time
}

// ReadContextDiscovery reads positive provider-reported context windows from
// the confirmed-models-<provider> cache when its fingerprint matches.
func ReadContextDiscovery(providerID, endpoint, identity string) ContextDiscovery {
	if providerID == "" || endpoint == "" || identity == "" {
		return ContextDiscovery{}
	}
	data, err := slots.ReadCacheDocument(datadir.CachePathFor("confirmed-models-" + providerID))
	if err != nil {
		return ContextDiscovery{}
	}
	var entry catalogsrc.ConfirmedModels
	if json.Unmarshal(data, &entry) != nil || entry.Fingerprint != catalogsrc.ModelCatalogFingerprint(providerID, endpoint, identity) {
		return ContextDiscovery{}
	}
	windows := make(map[string]int64, len(entry.Models))
	for _, model := range entry.Models {
		if model.ContextWindow > 0 {
			windows[model.ID] = model.ContextWindow
		}
	}
	return ContextDiscovery{Windows: windows, FetchedAt: entry.FetchedAt}
}

// providerContextDiscovery reads the confirmed-models context layer. A
// terminal admission denial is returned, not swallowed into an empty
// discovery. admission is an optional use-time consent gate (e.g.
// (*cfgmodel.Config).ProviderAdmission(providerID) from the runtime caller);
// when nil the field-scoped resolver is the only guard, which is correct for
// candidate builds that already resolve through a consent-aware resolver.
// The gate is checked immediately BEFORE each ResolveValue (key, then base
// URL), after the cheap cache-existence probe, so a revoked consent never
// expands anything — the check runs even when the template is a bare $VAR,
// without depending on the resolver being this package's concrete shell
// resolver (a non-concrete wrapper would otherwise strip the gate).
func providerContextDiscovery(resolver envresolve.VariableResolver, providerID string, pc cfgmodel.ProviderConfig, admission func(context.Context) error) (ContextDiscovery, error) {
	if resolver == nil {
		return ContextDiscovery{}, nil
	}
	// No cache entry, nothing to read: skip resolving key commands again.
	if !slots.CacheDocumentExists(datadir.CachePathFor("confirmed-models-" + providerID)) {
		return ContextDiscovery{}, nil
	}
	// The exported lookup is not context-based; admission gates are short,
	// lock-protected consent reads, so a background context suffices. Every
	// non-nil gate error is a denial: return it directly — the gate decides
	// consent, and no caller of this helper can resolve without its verdict.
	ctx := context.Background()
	if admission != nil {
		if err := admission(ctx); err != nil {
			return ContextDiscovery{}, err
		}
	}
	key, keyErr := scoped(resolver, providerID, "api_key", pc.APIKey)
	if denied := envresolve.AdmissionDenied(keyErr); denied != nil {
		return ContextDiscovery{}, denied
	}
	if admission != nil {
		if err := admission(ctx); err != nil {
			return ContextDiscovery{}, err
		}
	}
	endpoint, endpointErr := scoped(resolver, providerID, "base_url", pc.BaseURL)
	if denied := envresolve.AdmissionDenied(endpointErr); denied != nil {
		return ContextDiscovery{}, denied
	}
	if keyErr != nil || endpointErr != nil || key == "" || strings.TrimSpace(endpoint) == "" {
		return ContextDiscovery{}, nil
	}
	return ReadContextDiscovery(providerID, strings.TrimSpace(endpoint), key), nil
}

// ResolveModelContextWindow resolves one model's effective window using the
// same precedence as config load: overrides, provider discovery, catalog.
//
// The fourth return carries a terminal admission denial: when the provider's
// use-time consent gate ((*cfgmodel.Config).ProviderAdmission) or the scoped
// resolver denies a resolution, callers must propagate the error instead of
// applying a context window resolved without admission.
func ResolveModelContextWindow(cfg *cfgmodel.Config, resolver envresolve.VariableResolver, providerID, modelID string, globalOverrides, localOverrides map[string]int64) (int64, string, time.Time, error) {
	providerType := ""
	pc, configured := cfgmodel.ProviderConfig{}, false
	if cfg != nil && cfg.Providers != nil {
		pc, configured = cfg.Providers.Get(providerID)
		if configured {
			providerType = string(pc.Type)
		}
	}
	baseWindow := int64(0)
	if cfg != nil && cfg.Providers != nil {
		if model := cfg.GetModel(providerID, modelID); model != nil {
			baseWindow = model.ContextWindow
		}
	}
	discovery := ContextDiscovery{}
	if configured {
		// The use-time consent gate travels with the provider's provenance
		// metadata (cfg.ProviderAdmission), not with the resolver: a runtime
		// caller may pass a non-concrete resolver wrapper that the scoped
		// view cannot gate. A denial propagates; it is never folded into an
		// empty discovery that would silently default the window.
		found, err := providerContextDiscovery(resolver, providerID, pc, cfg.ProviderAdmission(providerID))
		if err != nil {
			return 0, "", time.Time{}, err
		}
		discovery = found
	}
	key := cfgmodel.ModelContextWindowKey(providerID, modelID)
	discoveredWindow := discovery.Windows[modelID]
	window, source := cfgmodel.ResolveContextWindowLayers(providerID, providerType, modelID, baseWindow, discoveredWindow, globalOverrides[key], localOverrides[key])
	var fetchedAt time.Time
	if discoveredWindow > 0 {
		fetchedAt = discovery.FetchedAt
	}
	return window, source, fetchedAt, nil
}
