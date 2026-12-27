package responsesws

// Real-fixture consent admission regression (plan A.4-4): strict
// consent-gated config.Load fixture, the REAL RevokeProjectCommands API
// committed mid-call behind a bounded barrier (no reload), the REAL
// ProviderBuildComponent wiring (its HTTP client resolves through
// modelkit.ResolveProviderHTTPClient, where the per-attempt gate is
// installed), and httptest upstreams. Removal oracles are named per test.

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"charm.land/fantasy"
	"charm.land/fantasy/providers/openaicompat"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/modelkit"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/modelkit/apimode"
	"github.com/PHPCraftdream/rush/internal/config"
	"github.com/stretchr/testify/require"
)

// consentFixture isolates global config paths, turns the strict consent
// gate on and loads a project config with the given provider entries.
// Providers in the GLOBAL document are the global-exemption control.
type consentFixture struct {
	root, dataDir string
	store         *config.ConfigStore
	cfg           *config.Config
}

func writeJSONDoc(t *testing.T, path string, doc map[string]any) {
	t.Helper()
	data, err := json.Marshal(doc)
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	require.NoError(t, os.WriteFile(path, data, 0o600))
}

func newConsentFixture(t *testing.T, projectProviders, globalProviders map[string]any) *consentFixture {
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
	global := map[string]any{"options": map[string]any{"disable_default_providers": true}}
	if len(globalProviders) > 0 {
		global["providers"] = globalProviders
	}
	writeJSONDoc(t, filepath.Join(globalData, "rush.json"), global)
	root := filepath.Join(base, "project")
	dataDir := filepath.Join(root, ".rush")
	writeJSONDoc(t, filepath.Join(root, "rush.json"), map[string]any{
		"options":   map[string]any{"disable_default_providers": true},
		"providers": projectProviders,
	})
	pending, err := config.PendingProjectCommands(root, dataDir)
	require.NoError(t, err)
	if len(pending) > 0 {
		require.NoError(t, config.ApproveProjectCommands(root, dataDir, pending))
	}
	store, err := config.Load(root, dataDir, false)
	require.NoError(t, err)
	return &consentFixture{root: root, dataDir: dataDir, store: store, cfg: store.Config()}
}

func providerEntry(srvURL string) map[string]any {
	return map[string]any{
		"type":     "openai",
		"api_key":  "k",
		"base_url": srvURL + "/v1",
		"models":   []any{map[string]any{"id": "m1"}},
	}
}

func openCodeProviderEntry(srvURL string) map[string]any {
	return map[string]any{
		"type":     openaicompat.Name,
		"api_key":  "k",
		"base_url": srvURL + "/v1",
		"models":   []any{map[string]any{"id": "m1"}},
	}
}

// buildConsentModel runs the REAL provider build against the consent cfg
// (whose ResolveProviderHTTPClient installs the per-attempt gate) and
// applies the production entry wrap (AdmitAndWrapProvider, as
// buildProviderWithValuesAndAuth does).
func buildConsentModel(t *testing.T, f *consentFixture, providerID string) fantasy.LanguageModel {
	t.Helper()
	pc, ok := f.cfg.Providers.Get(providerID)
	require.True(t, ok, "provider %q missing from loaded config", providerID)
	provider, err := NewProviderBuildComponent(&recordingDeps{apiStore: apimode.Open(t.TempDir())}).
		BuildProviderWithValuesInner(f.cfg, pc, config.SelectedModel{Provider: providerID, Model: "m1"}, false, "k", pc.BaseURL, false)
	require.NoError(t, err)
	wrapped := AdmitAndWrapProvider(provider, f.cfg, pc)
	lm, err := wrapped.LanguageModel(t.Context(), "m1")
	require.NoError(t, err)
	return lm
}

// buildOpenCodeConsentModel is the shared production wiring for BOTH
// OpenCode tests: real Inner build (which arms the one-shot Responses
// retry) + real entry wrap.
func buildOpenCodeConsentModel(t *testing.T, f *consentFixture) fantasy.LanguageModel {
	t.Helper()
	pc, ok := f.cfg.Providers.Get("opencode-go")
	require.True(t, ok)
	provider, err := NewProviderBuildComponent(&recordingDeps{apiStore: apimode.Open(t.TempDir())}).
		BuildProviderWithValuesInner(f.cfg, pc, config.SelectedModel{Provider: "opencode-go", Model: "m1"}, false, "k", pc.BaseURL, false)
	require.NoError(t, err)
	lm, err := AdmitAndWrapProvider(provider, f.cfg, pc).LanguageModel(t.Context(), "m1")
	require.NoError(t, err)
	return lm
}

func userPrompt() fantasy.Prompt {
	return fantasy.Prompt{fantasy.NewUserMessage("hi")}
}

// firstHopBarrier is the deterministic mid-call barrier: the handler
// closes signal exactly once after reading the request body (so the
// connection stays reusable), then blocks until unblock closes release.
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

// readBody drains and closes the request body (keeping the keep-alive
// connection reusable) and reports whether it asked for streaming.
func readBody(r *http.Request) bool {
	body, _ := io.ReadAll(r.Body)
	_ = r.Body.Close()
	return bytes.Contains(body, []byte(`"stream":true`))
}

// entryFakeModel/entryFakeProvider make the ENTRY gate observable
// independently of the HTTP gate: no network is involved, so removing
// the AdmitAndWrapProvider wrap fails the zero-inner-call assertion even
// if the HTTP transport gate is intact. The gate is the REAL config
// admission captured at build and revoked with the REAL API.
type entryFakeModel struct{ calls atomic.Int64 }

func (m *entryFakeModel) Generate(context.Context, fantasy.Call) (*fantasy.Response, error) {
	m.calls.Add(1)
	return &fantasy.Response{}, nil
}

func (m *entryFakeModel) Stream(context.Context, fantasy.Call) (fantasy.StreamResponse, error) {
	m.calls.Add(1)
	return nil, nil
}

func (m *entryFakeModel) GenerateObject(context.Context, fantasy.ObjectCall) (*fantasy.ObjectResponse, error) {
	m.calls.Add(1)
	return &fantasy.ObjectResponse{}, nil
}

func (m *entryFakeModel) StreamObject(context.Context, fantasy.ObjectCall) (fantasy.ObjectStreamResponse, error) {
	m.calls.Add(1)
	return nil, nil
}

func (m *entryFakeModel) Provider() string { return "entry-fake" }
func (m *entryFakeModel) Model() string    { return "entry-fake-model" }

type entryFakeProvider struct{ model *entryFakeModel }

func (*entryFakeProvider) Name() string { return "entry-fake" }

func (p *entryFakeProvider) LanguageModel(context.Context, string) (fantasy.LanguageModel, error) {
	return p.model, nil
}

// TestConsentEntryGateDeniesBeforeDelegate: with a real grant captured at
// build the wrap lets the delegate run; after a real RevokeProjectCommands
// both Generate and Stream are denied at the ENTRY gate with the terminal
// error and the delegate sees zero new calls.
// Removal oracle: changing the entry wrapper itself (AdmitAndWrapProvider
// / admissionRequestModel; this test does not call the coordinator) lets
// the delegate run (calls grow) even though the HTTP gate never fired
// here.
func TestConsentEntryGateDeniesBeforeDelegate(t *testing.T) {
	f := newConsentFixture(t, map[string]any{"custom": providerEntry("http://127.0.0.1:1")}, nil)
	require.NotNil(t, f.cfg.ProviderAdmission("custom"))
	pc, ok := f.cfg.Providers.Get("custom")
	require.True(t, ok)

	model := &entryFakeModel{}
	inner := &entryFakeProvider{model: model}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// Positive: grant intact, entry gate admits.
	wrapped := AdmitAndWrapProvider(inner, f.cfg, pc)
	lm, err := wrapped.LanguageModel(ctx, "m1")
	require.NoError(t, err)
	_, err = lm.Generate(ctx, fantasy.Call{Prompt: userPrompt()})
	require.NoError(t, err)
	require.EqualValues(t, 1, model.calls.Load())

	// Revoke with the real API; no reload, no network.
	_, err = config.RevokeProjectCommands(f.root, f.dataDir)
	require.NoError(t, err)

	_, err = lm.Generate(ctx, fantasy.Call{Prompt: userPrompt()})
	require.Error(t, err)
	var denial *modelkit.ProviderAdmissionError
	require.ErrorAs(t, err, &denial)
	require.EqualValues(t, 1, model.calls.Load(), "delegate must not run after revoke")

	_, err = lm.Stream(ctx, fantasy.Call{Prompt: userPrompt()})
	require.Error(t, err)
	require.ErrorAs(t, err, &denial)
	require.EqualValues(t, 1, model.calls.Load())
}

// TestConsentRevokeStopsOpenCodeExplicitRetry: the OpenCode chat 400
// triggers the EXPLICIT Responses retry inside the SAME Generate call;
// the revoke lands behind the barrier between the attempts and the retry
// is denied before send (zero /responses hits) with the terminal denial
// propagated instead of the original 400.
// Removal oracle: dropping the alternate-attempt denial propagation in
// openCodeRetryModel.Generate masks the denial with the original 400.
func TestConsentRevokeStopsOpenCodeExplicitRetry(t *testing.T) {
	var chatHits, responsesHits atomic.Int64
	barrier := newFirstHopBarrier(t)
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		_ = readBody(r)
		chatHits.Add(1)
		barrier.hold()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(openCodeSignatureBody))
	})
	mux.HandleFunc("/v1/responses", func(w http.ResponseWriter, r *http.Request) {
		readBody(r)
		responsesHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(responsesJSONBody))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	defer barrier.unblock() // registered after srv.Close: runs BEFORE shutdown

	f := newConsentFixture(t, map[string]any{"opencode-go": openCodeProviderEntry(srv.URL)}, nil)
	require.NotNil(t, f.cfg.ProviderAdmission("opencode-go"))
	lm := buildOpenCodeConsentModel(t, f)

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	genErr := make(chan error, 1)
	go func() {
		_, err := lm.Generate(ctx, fantasy.Call{Prompt: toolResultPrompt()})
		genErr <- err
	}()
	barrier.waitEntered(t)
	removed, err := config.RevokeProjectCommands(f.root, f.dataDir)
	require.NoError(t, err)
	require.NotEmpty(t, removed)
	barrier.unblock()

	err = <-genErr
	require.Error(t, err)
	var denial *modelkit.ProviderAdmissionError
	require.ErrorAs(t, err, &denial)
	require.EqualValues(t, 1, chatHits.Load())
	require.Zero(t, responsesHits.Load(), "the explicit retry must be denied before send")
}

// Positive control through the SAME production wrapper: consent intact,
// the explicit retry succeeds and the Responses mode is learned.
func TestConsentIntactOpenCodeRetrySucceeds(t *testing.T) {
	var chatHits, responsesHits atomic.Int64
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		_ = readBody(r)
		chatHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(openCodeSignatureBody))
	})
	mux.HandleFunc("/v1/responses", func(w http.ResponseWriter, r *http.Request) {
		stream := readBody(r)
		responsesHits.Add(1)
		if stream {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte(responsesSSEBody))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(responsesJSONBody))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	f := newConsentFixture(t, map[string]any{"opencode-go": openCodeProviderEntry(srv.URL)}, nil)
	lm := buildOpenCodeConsentModel(t, f)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	resp, err := lm.Generate(ctx, fantasy.Call{Prompt: toolResultPrompt()})
	require.NoError(t, err)
	require.NotNil(t, resp)
	require.EqualValues(t, 1, chatHits.Load())
	require.EqualValues(t, 1, responsesHits.Load())
}

// TestStaleAfterFailedReloadAndGlobalExemption: an already-built project
// provider stays denied after a revoke even when the REAL
// store.ReloadFromDisk FAILS on a corrupt project rush.json; the
// global-tier provider keeps working (global exemption).
func TestStaleAfterFailedReloadAndGlobalExemption(t *testing.T) {
	var projectHits, globalHits atomic.Int64
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		_ = readBody(r)
		projectHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(healthyChatBody))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	globalSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = readBody(r)
		globalHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(healthyChatBody))
	}))
	defer globalSrv.Close()

	f := newConsentFixture(t,
		map[string]any{"custom": providerEntry(srv.URL)},
		map[string]any{"globalp": providerEntry(globalSrv.URL)})
	require.NotNil(t, f.cfg.ProviderAdmission("custom"))
	require.Nil(t, f.cfg.ProviderAdmission("globalp"), "global-only provider must be exempt")
	projectLM := buildConsentModel(t, f, "custom")
	globalLM := buildConsentModel(t, f, "globalp")

	_, err := config.RevokeProjectCommands(f.root, f.dataDir)
	require.NoError(t, err)
	// Corrupt the project config so the REAL reload fails; dispatch
	// freshness must not depend on reload.
	writeRaw(t, filepath.Join(f.root, "rush.json"), "{invalid")
	require.Error(t, f.store.ReloadFromDisk(context.Background()))

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_, err = projectLM.Generate(ctx, fantasy.Call{Prompt: userPrompt()})
	require.Error(t, err)
	var denial *modelkit.ProviderAdmissionError
	require.ErrorAs(t, err, &denial)
	require.Zero(t, projectHits.Load(), "revoked project provider receives no traffic")

	resp, err := globalLM.Generate(ctx, fantasy.Call{Prompt: userPrompt()})
	require.NoError(t, err)
	require.NotNil(t, resp)
	require.EqualValues(t, 1, globalHits.Load(), "global provider keeps working through the revoke")
}

func writeRaw(t *testing.T, path, data string) {
	t.Helper()
	require.NoError(t, os.WriteFile(path, []byte(data), 0o600))
}

// TestConsentStrictReloadSucceedsThenRevokeDeniesDispatch: the REAL
// store.ReloadFromDisk SUCCEEDS on an intact project document (strict
// consent still on), the provider is dispatched through the production
// build + wrap before the revoke, and after the REAL
// RevokeProjectCommands the SAME already-built model is denied before
// send. Dispatch freshness must hold with a successful reload, not only
// with a failed one (see TestStaleAfterFailedReloadAndGlobalExemption).
// Removal oracle: removing the admission install in
// ResolveProviderHTTPClientWithAdmission / AdmitAndWrapProvider lets the
// second dispatch hit the upstream (projectHits grows past 1).
func TestConsentStrictReloadSucceedsThenRevokeDeniesDispatch(t *testing.T) {
	var projectHits atomic.Int64
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		_ = readBody(r)
		projectHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(healthyChatBody))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	f := newConsentFixture(t, map[string]any{"custom": providerEntry(srv.URL)}, nil)
	require.NotNil(t, f.cfg.ProviderAdmission("custom"))

	// The strict reload itself must SUCCEED on the intact document
	// BEFORE the model is built: the provider under test is built from
	// the POST-reload store snapshot, so the revoke that follows is the
	// only state change. A strict:false fixture mutant leaves the gate
	// nil, the wrap and HTTP gate vanish, and the final dispatch lands
	// (projectHits reaches 2), failing the equality below.
	require.NoError(t, f.store.ReloadFromDisk(context.Background()))
	f.cfg = f.store.Config()

	lm := buildConsentModel(t, f, "custom")

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	resp, err := lm.Generate(ctx, fantasy.Call{Prompt: userPrompt()})
	require.NoError(t, err)
	require.NotNil(t, resp)
	require.EqualValues(t, 1, projectHits.Load(), "consent intact after the successful strict reload: the first dispatch lands")

	_, err = config.RevokeProjectCommands(f.root, f.dataDir)
	require.NoError(t, err)

	_, err = lm.Generate(ctx, fantasy.Call{Prompt: userPrompt()})
	require.Error(t, err)
	var denial *modelkit.ProviderAdmissionError
	require.ErrorAs(t, err, &denial)
	require.EqualValues(t, 1, projectHits.Load(), "revoked dispatch is denied before send")
}
