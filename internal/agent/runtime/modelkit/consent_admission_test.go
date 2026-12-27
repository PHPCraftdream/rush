package modelkit

// Real-fixture regression for the per-attempt HTTP admission gate wired
// by ResolveProviderHTTPClient (plan A.4-4): a strict consent-gated
// config.Load fixture, the REAL RevokeProjectCommands API committed
// mid-call behind a barrier (no reload), one client.Do whose redirect
// hop is a distinct admitted attempt. Removal oracle: deleting the
// admission call in admissionRoundTripper (nettransport/client.go)
// makes the redirect hop land on /final and the zero-hit assertion fail.

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"charm.land/fantasy"
	"github.com/PHPCraftdream/rush/internal/agent/provider/nettransport"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/contract/agentcall"
	"github.com/PHPCraftdream/rush/internal/config"
	"github.com/stretchr/testify/require"
)

// firstHopBarrier: the handler closes signal exactly once after draining
// the request body (keeping the connection reusable), then blocks until
// unblock closes release.
type firstHopBarrier struct {
	signal      chan struct{}
	release     chan struct{}
	signalOnce  sync.Once
	releaseOnce sync.Once
}

func newFirstHopBarrier(t *testing.T) *firstHopBarrier {
	t.Helper()
	return &firstHopBarrier{signal: make(chan struct{}), release: make(chan struct{})}
}

func (b *firstHopBarrier) hold() {
	b.signalOnce.Do(func() { close(b.signal) })
	<-b.release
}

// unblock is idempotent; callers also defer it AFTER srv.Close so it runs
// before the server shutdown releases blocked handlers.
func (b *firstHopBarrier) unblock() {
	b.releaseOnce.Do(func() { close(b.release) })
}

func (b *firstHopBarrier) waitEntered(t *testing.T) {
	t.Helper()
	select {
	case <-b.signal:
	case <-time.After(30 * time.Second):
		t.Fatal("timed out waiting for the first upstream hop")
	}
}

func readBody(r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	_ = r.Body.Close()
	_ = body
}

type admissionFixture struct {
	root, dataDir string
	cfg           *config.Config
}

func writeAdmissionDoc(t *testing.T, path string, doc map[string]any) {
	t.Helper()
	data, err := json.Marshal(doc)
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	require.NoError(t, os.WriteFile(path, data, 0o600))
}

func newAdmissionFixture(t *testing.T, srvURL string) *admissionFixture {
	t.Helper()
	return newAdmissionFixtureWithNetwork(t, srvURL, nil)
}

// newAdmissionFixtureWithNetwork is newAdmissionFixture with an extra
// project-tier options.network document (so BuildHTTPClient constructs a
// REAL configured transport instead of returning nil).
func newAdmissionFixtureWithNetwork(t *testing.T, srvURL string, projectNetwork map[string]any) *admissionFixture {
	t.Helper()
	base := t.TempDir()
	globalData := filepath.Join(base, "global-data")
	for name, value := range map[string]string{
		"RUSH_GLOBAL_DATA": globalData, "XDG_DATA_HOME": globalData,
		"RUSH_GLOBAL_CONFIG": filepath.Join(base, "global-config"), "XDG_CONFIG_HOME": filepath.Join(base, "global-config"),
		"HOME": base, "USERPROFILE": base,
		"RUSH_DISABLE_PROVIDER_AUTO_UPDATE": "1", "RUSH_PROVIDER_CACHE_ONLY": "1",
	} {
		t.Setenv(name, value)
	}
	t.Cleanup(config.SetProjectConsentRequired(true))
	t.Cleanup(config.SetKtavAutoMigrateForTest(false))
	writeAdmissionDoc(t, filepath.Join(globalData, "rush.json"), map[string]any{
		"options": map[string]any{"disable_default_providers": true},
	})
	root := filepath.Join(base, "project")
	dataDir := filepath.Join(root, ".rush")
	projectOptions := map[string]any{"disable_default_providers": true}
	if projectNetwork != nil {
		projectOptions["network"] = projectNetwork
	}
	writeAdmissionDoc(t, filepath.Join(root, "rush.json"), map[string]any{
		"options": projectOptions,
		"providers": map[string]any{"custom": map[string]any{
			"type": "openai", "api_key": "k", "base_url": srvURL + "/v1",
			"models": []any{map[string]any{"id": "m1"}},
		}},
	})
	pending, err := config.PendingProjectCommands(root, dataDir)
	require.NoError(t, err)
	if len(pending) > 0 {
		require.NoError(t, config.ApproveProjectCommands(root, dataDir, pending))
	}
	store, err := config.Load(root, dataDir, false)
	require.NoError(t, err)
	return &admissionFixture{root: root, dataDir: dataDir, cfg: store.Config()}
}

// One client.Do: hop 1 (/v1/chat/completions) is admitted and lands; the
// revoke lands behind the barrier; the redirect hop to /final is denied
// BEFORE send. Terminal denial surfaces from the transport unwrapped.
// The SAME-CALL revoke evidence runs twice: once on the DEFAULT transport
// (no network policy, client built around http.DefaultTransport) and once
// on a CONFIGURED transport (project options.network DNS override), so the
// per-attempt gate is proven on both assembly paths.
func TestResolveProviderHTTPClientGatesRedirectHopAfterRevoke(t *testing.T) {
	for name, configured := range map[string]bool{"default_transport": false, "configured_transport": true} {
		t.Run(name, func(t *testing.T) {
			testRedirectHopDenial(t, configured)
		})
	}
}

func testRedirectHopDenial(t *testing.T, configured bool) {
	var chatHits, finalHits atomic.Int64
	barrier := newFirstHopBarrier(t)
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		readBody(r)
		chatHits.Add(1)
		barrier.hold()
		http.Redirect(w, r, "http://"+r.Host+"/final", http.StatusFound)
	})
	mux.HandleFunc("/final", func(w http.ResponseWriter, r *http.Request) {
		readBody(r)
		finalHits.Add(1)
		w.WriteHeader(http.StatusOK)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	defer barrier.unblock() // registered after srv.Close: runs BEFORE shutdown

	var f *admissionFixture
	if configured {
		f = newAdmissionFixtureWithNetwork(t, srv.URL, map[string]any{"dns_server": "127.0.0.1:9"})
	} else {
		f = newAdmissionFixture(t, srv.URL)
	}
	pc, ok := f.cfg.Providers.Get("custom")
	require.True(t, ok)
	require.NotNil(t, f.cfg.ProviderAdmission("custom"), "project provider must carry the consent gate")

	client, err := ResolveProviderHTTPClient(f.cfg, pc)
	require.NoError(t, err)
	require.NotNil(t, client)

	req, reqErr := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL+"/v1/chat/completions", nil)
	require.NoError(t, reqErr)
	doCtx, doCancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer doCancel()
	doErr := make(chan error, 1)
	go func() {
		resp, err := client.Do(req.WithContext(doCtx))
		if resp != nil {
			_ = resp.Body.Close()
		}
		doErr <- err
	}()
	barrier.waitEntered(t)
	removed, err := config.RevokeProjectCommands(f.root, f.dataDir)
	require.NoError(t, err)
	require.NotEmpty(t, removed)
	barrier.unblock()

	err = <-doErr
	require.Error(t, err)
	var denial *ProviderAdmissionError
	require.ErrorAs(t, err, &denial)
	require.EqualValues(t, 1, chatHits.Load())
	require.Zero(t, finalHits.Load())
}

// Positive control: consent intact, the same client.Do follows the
// redirect and both hops land on the real server.
func TestResolveProviderHTTPClientRedirectFollowsWhenConsented(t *testing.T) {
	var chatHits, finalHits atomic.Int64
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		readBody(r)
		chatHits.Add(1)
		http.Redirect(w, r, "http://"+r.Host+"/final", http.StatusFound)
	})
	mux.HandleFunc("/final", func(w http.ResponseWriter, r *http.Request) {
		readBody(r)
		finalHits.Add(1)
		w.WriteHeader(http.StatusOK)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	f := newAdmissionFixture(t, srv.URL)
	pc, ok := f.cfg.Providers.Get("custom")
	require.True(t, ok)
	client, err := ResolveProviderHTTPClient(f.cfg, pc)
	require.NoError(t, err)
	req, reqErr := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL+"/v1/chat/completions", nil)
	require.NoError(t, reqErr)
	doCtx, doCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer doCancel()
	resp, err := client.Do(req.WithContext(doCtx))
	require.NoError(t, err)
	_ = resp.Body.Close()
	require.EqualValues(t, 1, chatHits.Load())
	require.EqualValues(t, 1, finalHits.Load())
}

// Production nil-gate semantics through the real config API: a
// global-tier provider (here: the empty-ID literal path, which the
// config API treats as not project-scoped) resolves NO gate, so the
// client stays nil when no network policy is configured — byte-identical
// to the pre-gate contract.
func TestResolveProviderHTTPClientNilGateKeepsNilContract(t *testing.T) {
	f := newAdmissionFixture(t, "http://127.0.0.1:1")
	require.Nil(t, f.cfg.ProviderAdmission(""), "empty provider ID resolves no gate")
	client, err := ResolveProviderHTTPClient(f.cfg, config.ProviderConfig{ID: ""})
	require.NoError(t, err)
	require.Nil(t, client)
}

// TestResolveProviderHTTPClientConfiguredTransportRedirectReusesConnection:
// POSITIVE control over a CONFIGURED transport (project options.network DNS
// override makes BuildHTTPClient build a real *http.Transport, not nil): with
// consent intact ONE client.Do follows the redirect and the redirect hop
// lands on the SAME keep-alive connection (httptrace.GotConn Reused=true).
// Same-call evidence: both hops happen inside a single client.Do, so the
// observed reuse proves the gate wrap does not break transport-level
// connection pooling. Removal oracle: deleting the NewAdmissionRoundTripper
// install in ResolveProviderHTTPClientWithAdmission leaves the raw
// configured transport; the test then no longer proves the gate rides ON a
// configured transport (the deny-side redirect test above covers the gate
// itself).
func TestResolveProviderHTTPClientConfiguredTransportRedirectReusesConnection(t *testing.T) {
	var chatHits, finalHits atomic.Int64
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		readBody(r)
		chatHits.Add(1)
		http.Redirect(w, r, "http://"+r.Host+"/final", http.StatusFound)
	})
	mux.HandleFunc("/final", func(w http.ResponseWriter, r *http.Request) {
		readBody(r)
		finalHits.Add(1)
		w.WriteHeader(http.StatusOK)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	// DNS override configured but never queried: the target host is the
	// 127.0.0.1 IP literal (nettransport's dial skips resolution for IP
	// literals), so the fixture never touches the network resolver.
	f := newAdmissionFixtureWithNetwork(t, srv.URL, map[string]any{
		"dns_server": "127.0.0.1:9",
	})
	pc, ok := f.cfg.Providers.Get("custom")
	require.True(t, ok)
	client, err := ResolveProviderHTTPClient(f.cfg, pc)
	require.NoError(t, err)
	require.NotNil(t, client)
	require.NotNil(t, client.Transport, "a configured network policy must build a real transport")
	// Independent (client-free) proof that this network config yields a
	// REAL configured transport: the same production builder constructs
	// one outside the client, so the assertion holds on its own rather
	// than via an invalid NotSame against a non-pointer wrapper.
	independent, err := nettransport.BuildTransport(config.NetworkConfig{DNSServer: "127.0.0.1:9"})
	require.NoError(t, err)
	require.NotNil(t, independent, "BuildTransport must construct a real configured transport for this network config")

	var connMu sync.Mutex
	var conns []httptrace.GotConnInfo
	doCtx, doCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer doCancel()
	doCtx = httptrace.WithClientTrace(doCtx,
		&httptrace.ClientTrace{GotConn: func(info httptrace.GotConnInfo) {
			connMu.Lock()
			defer connMu.Unlock()
			conns = append(conns, info)
		}})
	req, reqErr := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL+"/v1/chat/completions", nil)
	require.NoError(t, reqErr)
	resp, err := client.Do(req.WithContext(doCtx))
	require.NoError(t, err)
	_ = resp.Body.Close()
	require.EqualValues(t, 1, chatHits.Load())
	require.EqualValues(t, 1, finalHits.Load())

	connMu.Lock()
	defer connMu.Unlock()
	require.Len(t, conns, 2, "one connection per hop inside the SAME client.Do")
	require.False(t, conns[0].Reused, "the first hop opens the connection")
	require.True(t, conns[1].Reused, "the redirect hop must reuse the keep-alive connection")
	require.NotNil(t, conns[0].Conn)
	require.Same(t, conns[0].Conn, conns[1].Conn, "both hops of the SAME client.Do ride the identical socket")
}

// Only the model state port is used by DropConsentStaleCache.
type consentCacheHost struct {
	Host
	state ModelState
}

func (h consentCacheHost) ModelState() ModelState { return h.state }

type consentCacheModel struct {
	fantasy.LanguageModel
	admit func(context.Context) error
}

func (m consentCacheModel) PinnedConsentAdmission() func(context.Context) error { return m.admit }

// REVERT-CHECKS: classification by key or gate presence loses the global or
// still-admitted entries. Ignoring the fast model leaves the stale entry.
func TestDropConsentStaleCacheUsesPinnedModelValues(t *testing.T) {
	cache := NewBoundedModelPairCache(8)
	proj := config.SelectedModel{Provider: "proj", Model: "m"}
	glob := config.SelectedModel{Provider: "glob", Model: "g"}
	staleKey := NewModelPairCacheKey(1, glob, glob)
	globalKey := NewModelPairCacheKey(1, proj, glob)
	admittedKey := NewModelPairCacheKey(2, proj, glob)
	var revoked atomic.Bool
	stale := agentcall.Model{Model: consentCacheModel{admit: func(context.Context) error {
		if revoked.Load() {
			return &config.ProjectConsentError{WorkingDir: "stale-cache"}
		}
		return nil
	}}}
	admitted := agentcall.Model{Model: consentCacheModel{admit: func(context.Context) error { return nil }}}
	cache.Set(staleKey, CachedModelPair{Fast: stale})
	cache.Set(globalKey, CachedModelPair{})
	cache.Set(admittedKey, CachedModelPair{Smart: admitted})

	var mu sync.Mutex
	var epoch uint64 = 1
	var pairCache ModelPairCache = cache
	host := consentCacheHost{state: ModelState{CacheMu: &mu, Epoch: &epoch, Cache: &pairCache}}
	before := *host.ModelState().Epoch
	ctx, cancel := context.WithCancel(t.Context())
	cancelledKey := NewModelPairCacheKey(3, proj, glob)
	cache.Set(cancelledKey, CachedModelPair{Smart: agentcall.Model{Model: consentCacheModel{admit: func(ctx context.Context) error {
		cancel()
		return ctx.Err()
	}}}})
	NewModelsComponent(host).DropConsentStaleCacheContext(ctx)
	_, cancelledOK := cache.Get(cancelledKey)
	require.True(t, cancelledOK, "a cancelled admission read is not a stale verdict")
	revoked.Store(true)
	NewModelsComponent(host).DropConsentStaleCache()
	_, staleOK := cache.Get(staleKey)
	_, globalOK := cache.Get(globalKey)
	_, admittedOK := cache.Get(admittedKey)
	require.False(t, staleOK, "stale pinned admission must evict the pair")
	require.True(t, globalOK, "global-only pair must stay cached")
	require.True(t, admittedOK, "still-admitted project pair must stay cached")
	require.Equal(t, before, *host.ModelState().Epoch, "consent eviction must not fence global builds")
}

func TestConsentSweepFencesOnlyGatedPublications(t *testing.T) {
	cache := NewBoundedModelPairCache(4)
	projectKey := ModelPairCacheKey{generation: 1}
	globalKey := ModelPairCacheKey{generation: 2}
	gatedPair := CachedModelPair{Smart: agentcall.Model{Model: consentCacheModel{admit: func(context.Context) error { return nil }}}}
	publishProject := cache.ConsentPublication(t.Context(), projectKey, gatedPair)
	publishGlobal := cache.ConsentPublication(t.Context(), globalKey, CachedModelPair{})
	cache.RetainWhere(func(CachedModelPair) bool { return true })
	publishProject()
	publishGlobal()
	_, projectOK := cache.Get(projectKey)
	_, globalOK := cache.Get(globalKey)
	require.False(t, projectOK, "a gated publication must not cross a sweep")
	require.True(t, globalOK, "a global publication can cross the same sweep")
}
