package provresolve_test

// Regression for the expansion-time consent admission on the provider
// resolution path (plan A.2-5 / A.4-4a0): a deny-all admission check must
// abort ConfigureProvidersWithScope terminally — including where the
// resolved values only feed optional model-cache lookups that would
// otherwise swallow the error — with zero real shell executions, and the
// guard must survive a RUSH_ env overlay rebasing. A non-concrete resolver
// fails closed instead of being rebased unguarded.

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

	"charm.land/catwalk/pkg/catwalk"
	cfgmodel "github.com/PHPCraftdream/rush/internal/config/model"
	envresolve "github.com/PHPCraftdream/rush/internal/config/model/envresolve"
	"github.com/PHPCraftdream/rush/internal/config/providers/provresolve"
	"github.com/PHPCraftdream/rush/internal/kit/sync/csync"
	"github.com/PHPCraftdream/rush/internal/kit/sys/env"
	"github.com/stretchr/testify/require"
)

// isolateProviderResolution isolates datadir (catalog cache, confirmed-model
// cache) and disables network fetches; ConfigureProvidersWithScope must not
// need the network for a configured custom provider.
func isolateProviderResolution(t *testing.T) {
	t.Helper()
	base := t.TempDir()
	for name, value := range map[string]string{
		"RUSH_GLOBAL_DATA": filepath.Join(base, "global-data"), "XDG_DATA_HOME": filepath.Join(base, "global-data"),
		"RUSH_GLOBAL_CONFIG": filepath.Join(base, "global-config"), "XDG_CONFIG_HOME": filepath.Join(base, "global-config"),
		"HOME": base, "USERPROFILE": base,
		"RUSH_PROVIDER_CACHE_ONLY": "1",
	} {
		t.Setenv(name, value)
	}
}

func sentinelConfig(t *testing.T, marker string, overlay bool) (*cfgmodel.Config, env.Env) {
	t.Helper()
	cfg := &cfgmodel.Config{Options: &cfgmodel.Options{DisableProviderAutoUpdate: true}}
	cfg.Providers = csync.NewMapFrom(map[string]cfgmodel.ProviderConfig{
		"myllm": {
			ID:      "myllm",
			Name:    "My LLM",
			Type:    catwalk.TypeOpenAICompat,
			BaseURL: "https://example.invalid/v1",
			APIKey:  "$(printf x >> '" + filepath.ToSlash(marker) + "'; printf key)",
			Models:  []catwalk.Model{{ID: "m", Name: "M"}},
		},
	})
	// RUSH_TEST_OVERLAY lives in the base env when an overlay is wanted:
	// RushEnvOverlay reads the env passed to ConfigureProvidersWithScope,
	// not the process environment.
	baseMap := map[string]string{}
	if overlay {
		baseMap["RUSH_TEST_OVERLAY"] = "1"
	}
	return cfg, env.NewFromMap(baseMap)
}

func TestConfigureProvidersDropsEmptyProviderID(t *testing.T) {
	isolateProviderResolution(t)
	marker := filepath.Join(t.TempDir(), "marker")
	cfg, baseEnv := sentinelConfig(t, marker, false)
	unnamed, ok := cfg.Providers.Get("myllm")
	require.True(t, ok)
	cfg.Providers.Del("myllm")
	unnamed.ID = ""
	cfg.Providers.Set("", unnamed)
	cfg.Options.DisableDefaultProviders = true

	err := provresolve.ConfigureProvidersWithScope(context.Background(), cfg, baseEnv,
		envresolve.NewShellVariableResolver(baseEnv), nil, nil, nil, nil)

	require.ErrorIs(t, err, provresolve.ErrNoProviders)
	require.NoFileExists(t, marker, "an unnamed provider must not be expanded")
}

func TestAdmissionDenialAbortsProviderLoadWithZeroSentinelExecutions(t *testing.T) {
	for _, tc := range []struct {
		name    string
		overlay bool
	}{
		{name: "no overlay", overlay: false},
		{name: "RUSH_ overlay rebase keeps the guard", overlay: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateProviderResolution(t)
			marker := filepath.Join(t.TempDir(), "sentinel")
			cfg, baseEnv := sentinelConfig(t, marker, tc.overlay)
			deny := func(context.Context, envresolve.FieldScope) error { return errors.New("project consent revoked") }
			resolver := envresolve.NewShellVariableResolver(baseEnv, envresolve.WithAdmissionCheck(deny))

			err := provresolve.ConfigureProvidersWithScope(context.Background(), cfg, baseEnv, resolver,
				nil, func(cfgmodel.Scope, string) {}, nil, nil)
			require.ErrorIs(t, err, envresolve.ErrAdmissionDenied)
			require.NoFileExists(t, marker, "the denied substitution must not execute")

			// Positive control: the unguarded resolver expands the sentinel
			// (the configured path is exercised; a provider template may be
			// resolved on more than one code path, so assert the marker exists
			// rather than an exact count) and the provider loads.
			cfg, baseEnv = sentinelConfig(t, marker, tc.overlay)
			unguarded := envresolve.NewShellVariableResolver(baseEnv)
			require.NoError(t, provresolve.ConfigureProvidersWithScope(context.Background(), cfg, baseEnv, unguarded,
				nil, func(cfgmodel.Scope, string) {}, nil, nil))
			data, err := os.ReadFile(marker)
			require.NoError(t, err)
			require.NotEmpty(t, data)
		})
	}
}

// The known-provider path resolves keys before the per-provider loop and
// swallows failures into an optional catalog merge; an admission denial
// there must abort instead of skipping the provider.
func TestAdmissionDenialPropagatesThroughKnownProviderOptionalLookup(t *testing.T) {
	isolateProviderResolution(t)
	marker := filepath.Join(t.TempDir(), "sentinel")
	cfg, baseEnv := sentinelConfig(t, marker, true)
	known := []catwalk.Provider{{
		ID:          "myllm",
		Name:        "My LLM",
		APIKey:      "$MYLLM_API_KEY",
		APIEndpoint: "https://example.invalid/v1",
		Type:        catwalk.TypeOpenAICompat,
		Models:      []catwalk.Model{{ID: "m", Name: "M"}},
	}}
	deny := func(context.Context, envresolve.FieldScope) error { return errors.New("project consent revoked") }
	resolver := envresolve.NewShellVariableResolver(baseEnv, envresolve.WithAdmissionCheck(deny))

	err := provresolve.ConfigureProvidersWithScope(context.Background(), cfg, baseEnv, resolver,
		known, func(cfgmodel.Scope, string) {}, nil, nil)
	require.ErrorIs(t, err, envresolve.ErrAdmissionDenied)
	require.NoFileExists(t, marker)
}

// A non-concrete resolver cannot be inspected for its admission check, so a
// RUSH_ overlay rebasing would produce an unguarded resolver; the fallback
// fails closed instead. The overlay must be non-empty: the fail-closed
// refusal only triggers on an actual rebasing attempt.
func TestAdmissionFallbackFailsClosedOnNonConcreteResolver(t *testing.T) {
	isolateProviderResolution(t)
	marker := filepath.Join(t.TempDir(), "sentinel")
	cfg, baseEnv := sentinelConfig(t, marker, true)

	err := provresolve.ConfigureProvidersWithScope(context.Background(), cfg, baseEnv, envresolve.IdentityResolver(),
		nil, func(cfgmodel.Scope, string) {}, nil, nil)
	require.ErrorIs(t, err, envresolve.ErrAdmissionDenied)
	require.NoFileExists(t, marker)
}

// Production custom-provider DISCOVERY path, mutation-sensitive on the
// provenance map key. The provider is registered under map key "myllm" but
// carries the display alias pc.ID="alias"; discovery is force-enabled
// (AutoDiscoverModels=true) against a local /models endpoint. The gate must
// fire on Field="discovery" AND Provider="myllm" — the config MAP key the
// consent provenance is stamped with. If production keyed the scoped view
// on pc.ID (cmp.Or(pc.ID, id)), the gate would never observe "myllm",
// discovery would hit the endpoint, and the negative assertion of zero
// traffic would fail. Gating ONLY Field="discovery" keeps every other
// expansion (api_key validation, header resolution) ungated, so a pass
// cannot be manufactured by the validation loop — the only way the load
// aborts is the discovery-scoped gate itself.
func TestConfigureProvidersCustomDiscoveryGateKeysOnConfigMapID(t *testing.T) {
	isolateProviderResolution(t)
	var hits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/models" {
			hits.Add(1)
			_, _ = w.Write([]byte(`{"data":[{"id":"m1","object":"model"}]}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	discoveryCfg := func(t *testing.T, marker string) (*cfgmodel.Config, env.Env) {
		t.Helper()
		auto := true
		cfg := &cfgmodel.Config{Options: &cfgmodel.Options{DisableProviderAutoUpdate: true}}
		cfg.Providers = csync.NewMapFrom(map[string]cfgmodel.ProviderConfig{
			"myllm": {
				ID:                 "alias", // display alias != config map key
				Name:               "My LLM",
				Type:               catwalk.TypeOpenAICompat,
				BaseURL:            srv.URL,
				APIKey:             "$(printf x >> '" + filepath.ToSlash(marker) + "'; printf key)",
				Models:             []catwalk.Model{{ID: "m", Name: "M"}},
				AutoDiscoverModels: &auto,
			},
		})
		return cfg, env.NewFromMap(nil)
	}

	// Negative: deny exactly discovery/myllm. Terminal denial, zero traffic,
	// zero sentinel executions (the discovery loop precedes validation, so
	// the api_key command substitution must never run).
	var mu sync.Mutex
	seen := map[string]bool{}
	deny := func(_ context.Context, scope envresolve.FieldScope) error {
		mu.Lock()
		defer mu.Unlock()
		seen[scope.Provider+"/"+scope.Field] = true
		if scope.Provider == "myllm" && scope.Field == "discovery" {
			return errors.New("project consent revoked for myllm")
		}
		return nil
	}
	marker := filepath.Join(t.TempDir(), "sentinel")
	cfg, baseEnv := discoveryCfg(t, marker)
	resolver := envresolve.NewShellVariableResolver(baseEnv, envresolve.WithAdmissionCheck(deny))
	err := provresolve.ConfigureProvidersWithScope(context.Background(), cfg, baseEnv, resolver,
		nil, func(cfgmodel.Scope, string) {}, nil, nil)
	require.ErrorIs(t, err, envresolve.ErrAdmissionDenied)
	require.True(t, seen["myllm/discovery"], "discovery expansion must be attributed to the config map key")
	require.Zero(t, hits.Load(), "denied discovery must not touch the endpoint")
	require.NoFileExists(t, marker, "the denied load must not execute the key sentinel")

	// Positive: an allow-all gate lets discovery proceed — the endpoint is
	// fetched and the key sentinel executes during the ungated validation
	// loop.
	cfg, baseEnv = discoveryCfg(t, marker)
	allow := func(context.Context, envresolve.FieldScope) error { return nil }
	require.NoError(t, provresolve.ConfigureProvidersWithScope(context.Background(), cfg, baseEnv,
		envresolve.NewShellVariableResolver(baseEnv, envresolve.WithAdmissionCheck(allow)),
		nil, func(cfgmodel.Scope, string) {}, nil, nil))
	require.Positive(t, hits.Load(), "allowed discovery must fetch /models")
	require.FileExists(t, marker, "the ungated key sentinel must execute on the allowed load")
}
