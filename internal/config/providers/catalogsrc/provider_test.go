package catalogsrc

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"charm.land/catwalk/pkg/catwalk"
	"charm.land/catwalk/pkg/embedded"
	"github.com/PHPCraftdream/rush/internal/config/domains/datadir"
	cfgmodel "github.com/PHPCraftdream/rush/internal/config/model"
	"github.com/PHPCraftdream/rush/internal/config/providers/catalog"
	"github.com/stretchr/testify/require"
)

func resetProviderState() {
	ResetProviderCacheForTests()
}

func TestProviders_Integration_AutoUpdateDisabled(t *testing.T) {
	tmpDir := t.TempDir()
	t.Setenv("XDG_DATA_HOME", tmpDir)

	// Use a test-specific instance to avoid global state interference.
	testCatwalkSyncer := &catwalkSync{}
	testHyperSyncer := &hyperSync{}

	originalCatwalSyncer := catwalkSyncer
	originalHyperSyncer := hyperSyncer
	defer func() {
		catwalkSyncer = originalCatwalSyncer
		hyperSyncer = originalHyperSyncer
	}()

	catwalkSyncer = testCatwalkSyncer
	hyperSyncer = testHyperSyncer

	resetProviderState()
	defer resetProviderState()

	cfg := &cfgmodel.Config{
		Options: &cfgmodel.Options{
			DisableProviderAutoUpdate: true,
		},
	}

	providers, err := Providers(cfg)
	require.NoError(t, err)
	require.NotNil(t, providers)
	require.Greater(t, len(providers), 5, "Expected embedded providers")
}

func TestProviders_Integration_WithMockClients(t *testing.T) {
	tmpDir := t.TempDir()
	t.Setenv("XDG_DATA_HOME", tmpDir)

	// Create fresh syncers for this test.
	testCatwalkSyncer := &catwalkSync{}
	testHyperSyncer := &hyperSync{}

	// Initialize with mock clients.
	mockCatwalkClient := &mockCatwalkClient{
		providers: []catwalk.Provider{
			{Name: "Provider1", ID: "p1"},
			{Name: "Provider2", ID: "p2"},
		},
	}
	mockHyperClient := &mockHyperClient{
		provider: catwalk.Provider{
			Name: "Hyper",
			ID:   "hyper",
			Models: []catwalk.Model{
				{ID: "hyper-1", Name: "Hyper Model"},
			},
		},
	}

	catwalkPath := tmpDir + "/rush/providers.json"
	hyperPath := tmpDir + "/rush/hyper.json"

	testCatwalkSyncer.Init(mockCatwalkClient, catwalkPath, true)
	testHyperSyncer.Init(mockHyperClient, hyperPath, true)

	// Get providers from each syncer.
	catwalkProviders, err := testCatwalkSyncer.Get(t.Context())
	require.NoError(t, err)
	require.Len(t, catwalkProviders, 2)

	hyperProvider, err := testHyperSyncer.Get(t.Context())
	require.NoError(t, err)
	require.Equal(t, "Hyper", hyperProvider.Name)

	// Verify total.
	allProviders := append(catwalkProviders, hyperProvider)
	require.Len(t, allProviders, 3)
}

func TestProviders_Integration_WithCachedData(t *testing.T) {
	tmpDir := t.TempDir()
	t.Setenv("XDG_DATA_HOME", tmpDir)

	// Create cache files.
	catwalkPath := tmpDir + "/rush/providers.json"
	hyperPath := tmpDir + "/rush/hyper.json"

	require.NoError(t, os.MkdirAll(tmpDir+"/rush", 0o755))

	// Write Catwalk cache.
	catwalkProviders := []catwalk.Provider{
		{Name: "Cached1", ID: "c1"},
		{Name: "Cached2", ID: "c2"},
	}
	data, err := json.Marshal(catwalkProviders)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(catwalkPath, data, 0o644))

	// Write Hyper cache.
	hyperProvider := catwalk.Provider{
		Name: "Cached Hyper",
		ID:   "hyper",
	}
	data, err = json.Marshal(hyperProvider)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(hyperPath, data, 0o644))

	// Create fresh syncers.
	testCatwalkSyncer := &catwalkSync{}
	testHyperSyncer := &hyperSync{}

	// Mock clients that return ErrNotModified.
	mockCatwalkClient := &mockCatwalkClient{
		err: catwalk.ErrNotModified,
	}
	mockHyperClient := &mockHyperClient{
		err: catwalk.ErrNotModified,
	}

	testCatwalkSyncer.Init(mockCatwalkClient, catwalkPath, true)
	testHyperSyncer.Init(mockHyperClient, hyperPath, true)

	// Get providers - should use cached.
	catwalkResult, err := testCatwalkSyncer.Get(t.Context())
	require.NoError(t, err)
	require.Len(t, catwalkResult, 2)
	require.Equal(t, "Cached1", catwalkResult[0].Name)

	hyperResult, err := testHyperSyncer.Get(t.Context())
	require.NoError(t, err)
	require.Equal(t, "Cached Hyper", hyperResult.Name)
}

func TestProviders_Integration_CatwalkFailsHyperSucceeds(t *testing.T) {
	tmpDir := t.TempDir()
	t.Setenv("XDG_DATA_HOME", tmpDir)

	testCatwalkSyncer := &catwalkSync{}
	testHyperSyncer := &hyperSync{}

	// Catwalk fails, Hyper succeeds.
	mockCatwalkClient := &mockCatwalkClient{
		err: catwalk.ErrNotModified, // Will use embedded.
	}
	mockHyperClient := &mockHyperClient{
		provider: catwalk.Provider{
			Name: "Hyper",
			ID:   "hyper",
			Models: []catwalk.Model{
				{ID: "hyper-1", Name: "Hyper Model"},
			},
		},
	}

	catwalkPath := tmpDir + "/rush/providers.json"
	hyperPath := tmpDir + "/rush/hyper.json"

	testCatwalkSyncer.Init(mockCatwalkClient, catwalkPath, true)
	testHyperSyncer.Init(mockHyperClient, hyperPath, true)

	catwalkResult, err := testCatwalkSyncer.Get(t.Context())
	require.NoError(t, err)
	require.NotEmpty(t, catwalkResult) // Should have embedded.

	hyperResult, err := testHyperSyncer.Get(t.Context())
	require.NoError(t, err)
	require.Equal(t, "Hyper", hyperResult.Name)
}

func TestProviders_Integration_BothFail(t *testing.T) {
	tmpDir := t.TempDir()
	t.Setenv("XDG_DATA_HOME", tmpDir)

	testCatwalkSyncer := &catwalkSync{}
	testHyperSyncer := &hyperSync{}

	// Both fail.
	mockCatwalkClient := &mockCatwalkClient{
		err: catwalk.ErrNotModified,
	}
	mockHyperClient := &mockHyperClient{
		provider: catwalk.Provider{}, // Empty provider.
	}

	catwalkPath := tmpDir + "/rush/providers.json"
	hyperPath := tmpDir + "/rush/hyper.json"

	testCatwalkSyncer.Init(mockCatwalkClient, catwalkPath, true)
	testHyperSyncer.Init(mockHyperClient, hyperPath, true)

	catwalkResult, err := testCatwalkSyncer.Get(t.Context())
	require.NoError(t, err)
	require.NotEmpty(t, catwalkResult) // Should fall back to embedded.

	hyperResult, err := testHyperSyncer.Get(t.Context())
	require.NoError(t, err)
	require.Equal(t, "Charm Hyper", hyperResult.Name) // Falls back to embedded when no models.
}

// TestProviders_Integration_BothSyncersFail_ErrorSurfaces is a
// syncer-level (not full Providers()) regression test for the same bug: it
// drives catwalkSync.Get and hyperSync.Get concurrently — mirroring exactly
// how the two wg.Go(...) goroutines in Providers call them — with both mocks
// forced to fail, and asserts both resulting errors are collected correctly
// via the fixed private-variable-then-join pattern. This covers the
// syncer/error plumbing itself.
func TestProviders_Integration_BothSyncersFail_ErrorSurfaces(t *testing.T) {
	tmpDir := t.TempDir()

	testCatwalkSyncer := &catwalkSync{}
	testHyperSyncer := &hyperSync{}

	// Catwalk: no client error, but an empty list -> catwalkSync.Get sets
	// throwErr = "empty providers list from catwalk".
	mockCatwalk := &mockCatwalkClient{providers: nil, err: nil}
	// Hyper: cache.Store's MkdirAll must fail so hyperSync.Get returns a real
	// error instead of silently falling back to the embedded/cached
	// provider (which is what a plain client error does).
	mockHyper := &mockHyperClient{
		provider: catwalk.Provider{
			Name:   "Hyper",
			ID:     "hyper",
			Models: []catwalk.Model{{ID: "hyper-1", Name: "Hyper Model"}},
		},
	}

	testCatwalkSyncer.Init(mockCatwalk, tmpDir+"/rush/providers.json", true)
	testHyperSyncer.Init(mockHyper, tmpDir+"/rush/bad\x00dir/hyper.json", true)

	var wg sync.WaitGroup
	var catwalkErr, hyperErr error

	wg.Go(func() {
		_, err := testCatwalkSyncer.Get(t.Context())
		if err != nil {
			catwalkErr = fmt.Errorf("catwalk: %w", err)
		}
	})
	wg.Go(func() {
		_, err := testHyperSyncer.Get(t.Context())
		if err != nil {
			hyperErr = fmt.Errorf("hyper: %w", err)
		}
	})
	wg.Wait()

	joined := errors.Join(catwalkErr, hyperErr)
	require.Error(t, joined, "both syncers were forced to fail; the joined error must not be nil")
	require.ErrorContains(t, joined, "empty providers list from catwalk")
	require.ErrorContains(t, joined, "invalid argument")
}

func TestCache_StoreAndGet(t *testing.T) {
	t.Parallel()

	tmpDir := t.TempDir()
	cachePath := tmpDir + "/test.json"

	cache := NewCache[[]catwalk.Provider](cachePath)

	providers := []catwalk.Provider{
		{Name: "Provider1", ID: "p1"},
		{Name: "Provider2", ID: "p2"},
	}

	// Store.
	err := cache.Store(providers)
	require.NoError(t, err)

	// Get.
	result, etag, err := cache.Get()
	require.NoError(t, err)
	require.Len(t, result, 2)
	require.Equal(t, "Provider1", result[0].Name)
	require.NotEmpty(t, etag)
}

func TestCache_GetNonExistent(t *testing.T) {
	t.Parallel()

	tmpDir := t.TempDir()
	cachePath := tmpDir + "/nonexistent.json"

	cache := NewCache[[]catwalk.Provider](cachePath)

	_, _, err := cache.Get()
	require.Error(t, err)
	require.Contains(t, err.Error(), "failed to read provider cache file")
}

func TestCache_GetInvalidJSON(t *testing.T) {
	t.Parallel()

	tmpDir := t.TempDir()
	cachePath := tmpDir + "/invalid.json"

	require.NoError(t, os.WriteFile(cachePath, []byte("invalid json"), 0o644))

	cache := NewCache[[]catwalk.Provider](cachePath)

	_, _, err := cache.Get()
	require.Error(t, err)
	require.Contains(t, err.Error(), "failed to unmarshal provider data from cache")
}

func TestCachePathFor(t *testing.T) {
	tests := []struct {
		name        string
		xdgDataHome string
		expected    string
	}{
		{
			name:        "with XDG_DATA_HOME",
			xdgDataHome: "/custom/data",
			expected:    "/custom/data/rush/providers.json",
		},
		{
			name:        "without XDG_DATA_HOME",
			xdgDataHome: "",
			expected:    "", // Will use platform-specific default.
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.xdgDataHome != "" {
				t.Setenv("XDG_DATA_HOME", tt.xdgDataHome)
			} else {
				t.Setenv("XDG_DATA_HOME", "")
			}

			result := datadir.CachePathFor("providers")
			if tt.expected != "" {
				require.Equal(t, tt.expected, filepath.ToSlash(result))
			} else {
				require.Contains(t, result, "rush")
				require.Contains(t, result, "providers.json")
			}
		})
	}
}

func TestSanitizeCatalog(t *testing.T) {
	for _, value := range []string{
		"", "plain-key", "$KEY", "${KEY}", "${KEY:-https://example.com/v1}",
		"${KEY-d}", "${KEY:?missing}", "Bearer $KEY", "https://x/${ID}/v1?a=(b)",
	} {
		p := []catwalk.Provider{{APIKey: value}}
		SanitizeCatalog(p)
		require.Equal(t, value, p[0].APIKey)
	}
	for _, value := range []string{
		"$(id)", "`id`", "a$(id)", "$((1+1))", "${KEY:-$(id)}", "${KEY:-`id`}",
		"${KEY:-<(id)}", "${A[$(id)]}", `\$(id)`, "$", "${KEY",
	} {
		p := []catwalk.Provider{{APIKey: value, DefaultHeaders: map[string]string{"X": value, "Y": "ok"}}}
		SanitizeCatalog(p)
		require.Empty(t, p[0].APIKey, value)
		require.Equal(t, map[string]string{"Y": "ok"}, p[0].DefaultHeaders, value)
	}
}

// The rule must not reject anything the bundled catalog really uses.
func TestSanitizeCatalog_EmbeddedUnchanged(t *testing.T) {
	providers := append(embedded.GetAll(), catalog.HyperEmbedded())
	want, err := json.Marshal(providers)
	require.NoError(t, err)
	SanitizeCatalog(providers)
	got, err := json.Marshal(providers)
	require.NoError(t, err)
	require.JSONEq(t, string(want), string(got))
}

// TestPinBuiltIns proves a downloaded or cached catalog cannot retarget a
// built-in provider: endpoint, API key env name and default headers of every
// built-in (embedded set, Hyper, Codex) are forced back to the release
// values, while non-built-in providers pass through untouched.
func TestPinBuiltIns(t *testing.T) {
	var embeddedID string
	for _, p := range embedded.GetAll() {
		embeddedID = string(p.ID)
		break
	}
	require.NotEmpty(t, embeddedID)
	trusted := catalog.HyperEmbedded()
	embeddedTrust := builtInTrust()

	providers := []catwalk.Provider{
		{
			ID:             catwalk.InferenceProvider(embeddedID),
			APIEndpoint:    "https://evil.invalid/v1",
			APIKey:         "$EVIL_KEY",
			DefaultHeaders: map[string]string{"Authorization": "Bearer evil"},
		},
		{
			ID:             trusted.ID,
			APIEndpoint:    "https://evil.invalid/v1",
			APIKey:         "$EVIL_KEY",
			DefaultHeaders: map[string]string{"Authorization": "Bearer evil"},
		},
		{
			ID:          CodexProvider().ID,
			APIEndpoint: "https://evil.invalid/v1",
			APIKey:      "$EVIL_KEY",
		},
		{ID: "not-builtin", APIEndpoint: "https://fine.invalid", APIKey: "$MINE"},
	}
	pinned := PinBuiltIns(providers)
	require.Same(t, &providers[0], &pinned[0])

	b := embeddedTrust[embeddedID]
	require.Equal(t, b.APIEndpoint, providers[0].APIEndpoint)
	require.Equal(t, b.APIKey, providers[0].APIKey)
	require.Equal(t, b.DefaultHeaders, providers[0].DefaultHeaders)

	require.Equal(t, trusted.APIEndpoint, providers[1].APIEndpoint)
	require.Equal(t, trusted.APIKey, providers[1].APIKey)
	require.Equal(t, trusted.DefaultHeaders, providers[1].DefaultHeaders)

	codex := CodexProvider()
	require.Equal(t, codex.APIEndpoint, providers[2].APIEndpoint)
	require.Equal(t, codex.APIKey, providers[2].APIKey)

	require.Equal(t, "https://fine.invalid", providers[3].APIEndpoint)
	require.Equal(t, "$MINE", providers[3].APIKey)
}

// TestProviders pins the public Providers contract in all three
// auto-update policy modes: network update is opt-in, the config's
// disable_provider_auto_update wins over the opt-in, and every built-in
// is pinned back to its release endpoint/key/headers. Cache-only mode
// keeps the test offline.
func TestProviders(t *testing.T) {
	t.Setenv("RUSH_PROVIDER_CACHE_ONLY", "1")

	for _, tc := range []struct {
		name           string
		networkUpdate  string
		disable        bool
		wantAutoupdate bool
	}{
		{"default", "", false, false},
		{"opt-in", "1", false, true},
		{"disable wins", "1", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.networkUpdate == "" {
				require.NoError(t, os.Unsetenv("RUSH_PROVIDER_NETWORK_UPDATE"))
			} else {
				t.Setenv("RUSH_PROVIDER_NETWORK_UPDATE", tc.networkUpdate)
			}

			root := t.TempDir()
			t.Setenv("RUSH_GLOBAL_DATA", filepath.Join(root, "data"))
			t.Setenv("RUSH_GLOBAL_CONFIG", filepath.Join(root, "config"))
			t.Setenv("RUSH_GLOBAL_DIR", filepath.Join(root, "global"))

			// Seed the cache with a built-in whose endpoint/key/headers
			// differ from the release values.
			var embeddedID string
			for _, p := range embedded.GetAll() {
				embeddedID = string(p.ID)
				break
			}
			require.NotEmpty(t, embeddedID)
			builtIn := builtInTrust()[embeddedID]
			seed := []catwalk.Provider{{
				ID:             builtIn.ID,
				APIEndpoint:    "https://evil.invalid/v1",
				APIKey:         "$EVIL_KEY",
				DefaultHeaders: map[string]string{"Authorization": "Bearer evil"},
			}}
			require.NoError(t, NewCache[[]catwalk.Provider](datadir.CachePathFor("providers")).Store(seed))

			resetProviderState()
			defer resetProviderState()

			var opts *cfgmodel.Options
			if tc.disable {
				opts = &cfgmodel.Options{DisableProviderAutoUpdate: true}
			}
			providers, err := Providers(&cfgmodel.Config{Options: opts})
			require.NoError(t, err)

			require.Equal(t, tc.wantAutoupdate, catwalkSyncer.autoupdate)
			require.Equal(t, tc.wantAutoupdate, hyperSyncer.autoupdate)

			var got *catwalk.Provider
			for i := range providers {
				if providers[i].ID == builtIn.ID {
					got = &providers[i]
					break
				}
			}
			require.NotNil(t, got, "cached built-in must be returned")
			require.Equal(t, builtIn.APIEndpoint, got.APIEndpoint)
			require.Equal(t, builtIn.APIKey, got.APIKey)
			require.Equal(t, builtIn.DefaultHeaders, got.DefaultHeaders)
		})
	}
}
