package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/PHPCraftdream/rush/internal/agent/runtime/policy/clibridge"

	"charm.land/catwalk/pkg/catwalk"
	"charm.land/fantasy"
	"github.com/PHPCraftdream/rush/internal/agent/prompt/skills"
	"github.com/PHPCraftdream/rush/internal/agent/provider/cliprovider"
	"github.com/PHPCraftdream/rush/internal/agent/provider/codexprovider"
	"github.com/PHPCraftdream/rush/internal/agent/provider/nettransport"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/exec/responsesws"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/modelkit"
	"github.com/PHPCraftdream/rush/internal/config"
	"github.com/PHPCraftdream/rush/internal/config/domains/oauth"
	envresolve "github.com/PHPCraftdream/rush/internal/config/model/envresolve"
	"github.com/PHPCraftdream/rush/internal/kit/sync/csync"
	"github.com/PHPCraftdream/rush/internal/store/message"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
)

const codexWSOverflowBodyLimit = 60000

// codexWSLocalManager redirects the fixed Codex endpoint to a local peer.
// afterAcquire, when non-nil, fires once the real inner Acquire succeeded —
// the phase pin for the consent regressions below (the used snapshot is
// armed exactly between lease acquisition and the post-acquire revalidation).
type codexWSLocalManager struct {
	codexprovider.WebSocketManager
	endpoint     string
	afterAcquire func()
}

func (m codexWSLocalManager) Acquire(ctx context.Context, request codexprovider.WebSocketRequest) (codexprovider.WebSocketLease, error) {
	request.Endpoint = m.endpoint
	lease, err := m.WebSocketManager.Acquire(ctx, request)
	if err == nil && m.afterAcquire != nil {
		m.afterAcquire()
	}
	return lease, err
}

type codexWSStaticSource struct{}

func (codexWSStaticSource) Current() (oauth.Token, bool) {
	return oauth.Token{AccessToken: "local-fixture-token", AccountID: "local-account"}, true
}

func (codexWSStaticSource) Refresh(context.Context, oauth.Token) error { return nil }

type codexWSPeer struct {
	server   *httptest.Server
	mu       sync.Mutex
	frames   [][]byte
	upgrades atomic.Int32
	requests atomic.Int32
	http     atomic.Int32
}

func (p *codexWSPeer) frame(i int) []byte {
	p.mu.Lock()
	defer p.mu.Unlock()
	if i >= len(p.frames) {
		return nil
	}
	return p.frames[i]
}

// newCodexWSPeer replies to a frame via respond(frame, n); n is the 1-based
// request number across all connections, bounded at four requests.
func newCodexWSPeer(t *testing.T, respond func(frame []byte, n int) []string) *codexWSPeer {
	t.Helper()
	peer := &codexWSPeer{}
	peer.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !websocket.IsWebSocketUpgrade(r) {
			peer.http.Add(1)
			http.Error(w, "unexpected HTTP inference", http.StatusBadGateway)
			return
		}
		peer.upgrades.Add(1)
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		for {
			_, frame, readErr := conn.ReadMessage()
			if readErr != nil {
				return
			}
			n := int(peer.requests.Add(1))
			peer.mu.Lock()
			peer.frames = append(peer.frames, append([]byte(nil), frame...))
			peer.mu.Unlock()
			events := respond(frame, n)
			if n > 4 {
				events = []string{`{"type":"error","error":{"code":"fixture_unexpected_extra_request","message":"bounded fixture ceiling"}}`}
			}
			for _, event := range events {
				if conn.WriteMessage(websocket.TextMessage, []byte(event)) != nil {
					return
				}
			}
		}
	}))
	t.Cleanup(peer.server.Close)
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("codex ws peer: upgrades=%d requests=%d http=%d", peer.upgrades.Load(), peer.requests.Load(), peer.http.Load())
		}
	})
	return peer
}

func (p *codexWSPeer) model(t *testing.T) fantasy.LanguageModel {
	t.Helper()
	manager := nettransport.NewResponsesWSManager(t.Context(), 2)
	t.Cleanup(func() { _ = manager.Close() })
	policy := codexprovider.WebSocketPolicy{Transport: codexprovider.WebSocketTransportAuto}
	network := nettransport.ResolveNetworkConfig(nil, &config.NetworkConfig{Proxy: config.ProxyNone})
	transport := responsesws.NewCodexTransport(manager, func() (codexprovider.WebSocketPolicy, config.NetworkConfig, error) {
		return policy, network, nil
	})
	failHTTP := roundTripFunc(func(*http.Request) (*http.Response, error) {
		p.http.Add(1)
		return nil, fmt.Errorf("unexpected HTTP inference")
	})
	provider, err := codexprovider.NewWithSource(&http.Client{Transport: failHTTP}, codexWSStaticSource{}, codexprovider.WebSocketOptions{
		Manager:     codexWSLocalManager{WebSocketManager: transport, endpoint: strings.Replace(p.server.URL, "http://", "ws://", 1)},
		Current:     func() (codexprovider.WebSocketPolicy, error) { return policy, nil },
		EncodeFrame: nettransport.ResponsesWSCodexFullFrame,
	})
	require.NoError(t, err)
	model, err := provider.LanguageModel(t.Context(), "gpt-5-codex")
	require.NoError(t, err)
	return model
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func codexWSReply(text string) []string {
	payload, _ := json.Marshal(map[string]any{"type": "response.output_text.delta", "delta": text})
	return []string{string(payload), `{"type":"response.completed","response":{"id":"resp-ok","status":"completed","output":[{"type":"message","content":[{"type":"output_text","text":"continued after persisted summary"}]}],"usage":{"input_tokens":20,"output_tokens":8,"total_tokens":28}}}`}
}

const codexWSLifecycle = `{"type":"response.in_progress","response":{"id":"resp-overflow","object":"response","status":"in_progress","output":[],"usage":null}}`

var codexWSRejections = []struct{ name, event string }{
	{"response.failed nested response error", `{"type":"response.failed","response":{"id":"resp-overflow","status":"failed","output":[],"usage":null,"error":{"code":"context_length_exceeded","message":"request exceeds context"}}}`},
	{"error nested error", `{"type":"error","error":{"code":"context_length_exceeded","message":"request exceeds context"}}`},
	{"error flat fields", `{"type":"error","code":"context_length_exceeded","message":"request exceeds context"}`},
}

// runCodexWSOverflow drives one oversized Codex WebSocket turn through the
// real coordinator and returns the run error plus the worker request count.
func runCodexWSOverflow(t *testing.T, peer *codexWSPeer) (workers int32, runErr error) {
	t.Helper()
	f, _, _ := newCodexOverflowRun(t, "codex-ws-overflow", nil, func(int) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "unused legacy handler", http.StatusTeapot)
		}
	})
	f.sa.disableAutoSummarize = false
	var workerCount atomic.Int32
	workerServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, io.LimitReader(r.Body, 1<<20))
		workerCount.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"id\":\"s\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"worker\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"Persisted summary of earlier context.\"},\"finish_reason\":null}]}\n\n")
		_, _ = io.WriteString(w, "data: {\"id\":\"s\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"worker\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":100,\"completion_tokens\":12,\"total_tokens\":112}}\n\n")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	t.Cleanup(workerServer.Close)

	store := config.NewTestStoreWithResolver(&config.Config{
		Options:   &config.Options{DataDirectory: t.TempDir()},
		Providers: csync.NewMap[string, config.ProviderConfig](),
		Models:    make(map[config.SelectedModelType]config.SelectedModel),
	}, config.IdentityResolver())
	codexCfg := config.ProviderConfig{ID: "openai-codex", Type: "openai-compat", OAuthToken: &oauth.Token{AccessToken: "local-fixture-token"}, Models: []catwalk.Model{{ID: "gpt-5-codex", ContextWindow: 200000, DefaultMaxTokens: 1000}}}
	workerCfg := config.ProviderConfig{ID: "overflow-worker", Type: "openai-compat", BaseURL: workerServer.URL + "/v1", APIKey: "worker-fixture-token", Network: &config.NetworkConfig{Proxy: config.ProxyNone}, Models: []catwalk.Model{{ID: "default-worker", ContextWindow: 200000, DefaultMaxTokens: 1000}}}
	store.Config().Providers.Set(codexCfg.ID, codexCfg)
	store.Config().Providers.Set(workerCfg.ID, workerCfg)
	store.Config().Models[config.SelectedModelTypeSmart] = config.SelectedModel{Provider: codexCfg.ID, Model: "gpt-5-codex"}
	store.Config().Models[config.SelectedModelTypeFast] = config.SelectedModel{Provider: codexCfg.ID, Model: "gpt-5-codex"}
	store.Config().Models[config.SelectedModelTypeWorker] = config.SelectedModel{Provider: workerCfg.ID, Model: "default-worker"}
	store.Config().SetupAgents()
	f.coord.cfg, f.sa.config = store, store
	f.coord.skillTracker = skills.NewTracker(nil)
	f.coord.currentAgent = f.sa
	model := Model{Model: peer.model(t), CatwalkCfg: codexCfg.Models[0], ModelCfg: store.Config().Models[config.SelectedModelTypeSmart]}
	f.sa.SetModels(model, model)
	pinned := &resolvedOverrides{smart: model, fast: model, providerCfg: codexCfg}

	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	ctx = WithCallOptions(ctx, &CallOptions{WebTurnOptIn: true})
	rows, err := f.env.messages.List(ctx, f.sessID)
	require.NoError(t, err)
	var pinID string
	for _, row := range rows {
		if strings.Contains(row.FullText(), "pinned authority: preserve this scope") {
			pinID = row.ID
		}
	}
	require.NotEmpty(t, pinID)
	for i := 0; i < 42; i++ {
		old := fmt.Sprintf("old persisted context %02d %s", i, strings.Repeat("historical-context-", 55))
		_, err = f.env.messages.Create(ctx, f.sessID, message.CreateMessageParams{Role: message.User, Parts: []message.ContentPart{message.TextContent{Text: old}}})
		require.NoError(t, err)
		_, err = f.env.messages.Create(ctx, f.sessID, message.CreateMessageParams{Role: message.Assistant, Parts: []message.ContentPart{message.TextContent{Text: "historical answer " + strings.Repeat("answer-context-", 30)}}})
		require.NoError(t, err)
	}
	require.NoError(t, f.env.messages.SetPinned(ctx, f.sessID, pinID, true))
	_, runErr = f.coord.runInternal(ctx, f.sessID, "Summarize the useful details and continue the current task.", pinned)
	return workerCount.Load(), runErr
}

func TestCodexWebSocketContextRejectionRecoversOnceWithFullFrame(t *testing.T) {
	for _, rejection := range codexWSRejections {
		t.Run(rejection.name, func(t *testing.T) {
			peer := newCodexWSPeer(t, func(frame []byte, _ int) []string {
				if len(frame) > codexWSOverflowBodyLimit {
					return []string{codexWSLifecycle, rejection.event}
				}
				return codexWSReply("continued after persisted summary")
			})
			workers, runErr := runCodexWSOverflow(t, peer)
			require.NoError(t, runErr, "ws requests=%d upgrades=%d workers=%d", peer.requests.Load(), peer.upgrades.Load(), workers)
			require.EqualValues(t, 1, workers, "automatic recovery must run exactly once")
			require.EqualValues(t, 2, peer.requests.Load(), "oversized request plus one continuation")
			require.EqualValues(t, 2, peer.upgrades.Load(), "the rejected connection must be retired")
			require.Zero(t, peer.http.Load())
			rejected, continuation := peer.frame(0), peer.frame(1)
			require.Greater(t, len(rejected), codexWSOverflowBodyLimit)
			require.Less(t, len(continuation), codexWSOverflowBodyLimit)
			require.NotContains(t, string(continuation), "previous_response_id", "the continuation must be a full frame")
			require.Contains(t, string(continuation), "Persisted summary of earlier context")
		})
	}
}

func TestCodexWebSocketContextRejectionAfterOutputDoesNotRecover(t *testing.T) {
	peer := newCodexWSPeer(t, func(frame []byte, _ int) []string {
		if len(frame) > codexWSOverflowBodyLimit {
			return []string{`{"type":"response.output_text.delta","delta":"partial accepted text"}`, codexWSRejections[1].event}
		}
		return codexWSReply("must not be reached")
	})
	workers, runErr := runCodexWSOverflow(t, peer)
	require.Error(t, runErr)
	require.Zero(t, workers, "a post-output rejection must not trigger summarization")
	require.EqualValues(t, 1, peer.requests.Load(), "a post-output rejection must not be replayed")
	require.EqualValues(t, 1, peer.upgrades.Load())
	require.Zero(t, peer.http.Load())
}

func TestCodexWebSocketProviderFailureClassifiesLikeSSE(t *testing.T) {
	isolateAllGlobalConfigPaths(t)
	for _, tc := range []struct {
		name  string
		event string
		hard  bool
	}{
		{"usage limit reached", `{"type":"error","error":{"type":"usage_limit_reached","message":"The usage limit has been reached"}}`, true},
		{"rate limit", `{"type":"response.failed","response":{"error":{"code":"rate_limit_exceeded","message":"Rate limit reached"}}}`, false},
		{"server overloaded", `{"type":"response.failed","response":{"error":{"code":"server_is_overloaded","message":"busy"}}}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			peer := newCodexWSPeer(t, func([]byte, int) []string { return []string{tc.event} })
			ctx, cancel := context.WithTimeout(context.WithValue(t.Context(), cliprovider.SessionIDContextKey, "ws-classify"), 5*time.Second)
			defer cancel()
			call := fantasy.Call{Prompt: fantasy.Prompt{fantasy.NewUserMessage("question")}}
			_, wsErr := peer.model(t).Generate(ctx, call)
			require.Error(t, wsErr)

			sse := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = fmt.Fprintf(w, "data: %s\n\n", tc.event)
			}))
			t.Cleanup(sse.Close)
			target, err := url.Parse(sse.URL)
			require.NoError(t, err)
			base := http.DefaultTransport.(*http.Transport).Clone()
			base.Proxy = nil
			provider, err := codexprovider.New(&http.Client{Transport: overflowRecoveryRT{target: target, base: base}, Timeout: 3 * time.Second}, &oauth.Token{AccessToken: "local-fixture-token"})
			require.NoError(t, err)
			sseModel, err := provider.LanguageModel(t.Context(), "gpt-5-codex")
			require.NoError(t, err)
			_, sseErr := sseModel.Generate(ctx, call)
			require.Error(t, sseErr)

			var wsProvider, sseProvider *fantasy.ProviderError
			require.ErrorAs(t, wsErr, &wsProvider)
			require.ErrorAs(t, sseErr, &sseProvider)
			require.Equal(t, tc.hard, clibridge.IsHardQuotaLimit(sseErr), "SSE reference classification")
			require.Equal(t, clibridge.IsHardQuotaLimit(sseErr), clibridge.IsHardQuotaLimit(wsErr), "WebSocket must classify a hard limit like SSE")
			require.Equal(t, sseProvider.IsContextTooLarge(), wsProvider.IsContextTooLarge())
			if tc.hard {
				require.True(t, modelkit.ResponsesWSReplayForbidden(wsErr), "a sent WebSocket request must stay non-replayable")
				require.Equal(t, classTerminal, classifyProviderError(wsErr))
			} else {
				// Refused before any output: retried like over SSE.
				require.False(t, modelkit.ResponsesWSReplayForbidden(wsErr))
				require.Equal(t, classifyProviderError(sseErr), classifyProviderError(wsErr))
			}
			require.EqualValues(t, 1, peer.requests.Load())
			require.Zero(t, peer.http.Load())
		})
	}
}

// ---- Codex websocket consent admission regressions (plan s486) ----
//
// The pinned config consent admission rides CurrentWithAdmission: the gate
// captured with the USED policy is revalidated just after the real lease
// acquisition, before the send and before the freshness fallback. These
// tests drive the production path (real CodexWebSocketPolicyManager over a
// real manager/config, endpoint-only adapter) without the outer
// AdmitAndWrapProvider entry gate, so a green run can only come from the
// provider-path enforcement.

// codexWSConsentGate is the pinned SetProviderConsentGate closure; the
// armed one-shot denial denies exactly the first dispatch after arming.
type codexWSConsentGate struct {
	granted atomic.Bool
	armed   atomic.Bool
	calls   atomic.Int64
	denial  error
}

func (g *codexWSConsentGate) admit(_ context.Context, _ string) error {
	g.calls.Add(1)
	if g.armed.CompareAndSwap(true, false) {
		return g.denial
	}
	if !g.granted.Load() {
		return g.denial
	}
	return nil
}

// codexWSConsentHost is the root-side port adapter for the policy manager.
type codexWSConsentHost struct {
	manager  *nettransport.ResponsesWSManager
	snapshot func() (*config.Config, uint64)
	client   *http.Client
}

func (h codexWSConsentHost) ResponsesWSManager() *nettransport.ResponsesWSManager { return h.manager }
func (h codexWSConsentHost) ResponsesWSSnapshot() (*config.Config, uint64)        { return h.snapshot() }
func (h codexWSConsentHost) ResponsesWSResolveHTTPClient(*config.Config, config.ProviderConfig) (*http.Client, error) {
	return h.client, nil
}

func (h codexWSConsentHost) ResponsesWSFallbackOpenaiProvider(baseURL, apiKey string, headers map[string]string, client *http.Client) (fantasy.Provider, error) {
	return modelkit.BuildOpenaiProvider(baseURL, apiKey, headers, client)
}

// newCodexConsentModel builds the production codex websocket model against
// peer with the given pinned config.
func newCodexConsentModel(t *testing.T, peer *codexWSPeer, cfg *config.Config, revision *atomic.Uint64) (fantasy.LanguageModel, *codexWSPhaseTrigger, *atomic.Int32) {
	t.Helper()
	manager := nettransport.NewResponsesWSManager(t.Context(), 2)
	t.Cleanup(func() { _ = manager.Close() })
	return newCodexConsentModelOn(t, peer, func() (*config.Config, uint64) { return cfg, revision.Load() }, manager)
}

// newCodexConsentModelSnapshot builds the production codex websocket model
// against peer on a fresh manager driven by a per-read snapshot closure.
func newCodexConsentModelSnapshot(t *testing.T, peer *codexWSPeer, snapshot func() (*config.Config, uint64)) (fantasy.LanguageModel, *codexWSPhaseTrigger, *atomic.Int32) {
	t.Helper()
	manager := nettransport.NewResponsesWSManager(t.Context(), 2)
	t.Cleanup(func() { _ = manager.Close() })
	return newCodexConsentModelOn(t, peer, snapshot, manager)
}

// newCodexConsentModelOn builds the production codex websocket model against
// peer on the caller-supplied shared manager; snapshot supplies the pinned
// config and revision per read.
func newCodexConsentModelOn(t *testing.T, peer *codexWSPeer, snapshot func() (*config.Config, uint64), manager *nettransport.ResponsesWSManager) (fantasy.LanguageModel, *codexWSPhaseTrigger, *atomic.Int32) {
	t.Helper()
	httpHits := &atomic.Int32{}
	failClient := &http.Client{
		Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			httpHits.Add(1)
			return nil, fmt.Errorf("unexpected HTTP inference")
		}),
		Timeout: 3 * time.Second,
	}
	host := codexWSConsentHost{
		manager:  manager,
		snapshot: snapshot,
		client:   failClient,
	}
	trigger := &codexWSPhaseTrigger{}
	options := responsesws.NewCodexWebSocketPolicyManager(host).CodexWebSocketOptions()
	require.NotEmpty(t, options)
	options[0].Manager = codexWSLocalManager{
		WebSocketManager: options[0].Manager,
		endpoint:         strings.Replace(peer.server.URL, "http://", "ws://", 1),
		afterAcquire:     trigger.fire,
	}
	provider, err := codexprovider.NewWithSource(failClient, codexWSStaticSource{}, options...)
	require.NoError(t, err)
	model, err := provider.LanguageModel(t.Context(), "gpt-5-codex")
	require.NoError(t, err)
	return model, trigger, httpHits
}

// codexWSPhaseTrigger arms a callback inside the endpoint adapter right
// after each successful real lease acquisition.
type codexWSPhaseTrigger struct {
	mu sync.Mutex
	fn func()
}

func (p *codexWSPhaseTrigger) set(fn func()) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.fn = fn
}

func (p *codexWSPhaseTrigger) fire() {
	p.mu.Lock()
	fn := p.fn
	p.mu.Unlock()
	if fn != nil {
		fn()
	}
}

func newCodexConsentConfig(gate func(context.Context, string) error, projectScoped map[string]bool) *config.Config {
	cfg := &config.Config{Providers: csync.NewMap[string, config.ProviderConfig]()}
	cfg.Providers.Set("openai-codex", config.ProviderConfig{
		ID: "openai-codex", Type: "openai-compat",
		OAuthToken: &oauth.Token{AccessToken: "local-fixture-token", AccountID: "local-account"},
		Network:    &config.NetworkConfig{Proxy: config.ProxyNone},
	})
	cfg.SetProviderConsentGate(gate, projectScoped)
	return cfg
}

// TestCodexWebSocketUsedPolicyRevalidationDeniesTypedWithoutFallback: the
// used-snapshot gate revalidated after the lease acquisition denies the
// second exchange with the terminal typed denial — no frame, no HTTP
// fallback, no refresh/retry, no replacement dial, gate dispatched once.
// The post-acquire barrier rotates BOTH the snapshot (an entirely different
// cfg bound to a separate, always-allowing gate callback) and the revision;
// the denial must still come from the gate captured with the used policy:
// the new gate is never consulted and the old gate denies exactly once.
// Removal oracle: replacing the post-acquire
// `revalidateUsedAdmission(ctx, usedAdmit)` with `ctx.Err()` sends the call
// down the stale-policy HTTP fallback (the snapshot revision rotates inside
// the lease-acquired barrier), so the error loses its typed denial and the
// recording HTTP transport is hit.
func TestCodexWebSocketUsedPolicyRevalidationDeniesTypedWithoutFallback(t *testing.T) {
	peer := newCodexWSPeer(t, func([]byte, int) []string { return codexWSReply("approved exchange") })
	gateA := &codexWSConsentGate{denial: fmt.Errorf("consent revoked: %w", envresolve.ErrAdmissionDenied)}
	gateA.granted.Store(true)
	gateB := &codexWSConsentGate{denial: fmt.Errorf("replacement gate denial: %w", envresolve.ErrAdmissionDenied)}
	gateB.granted.Store(true)
	cfgA := newCodexConsentConfig(gateA.admit, map[string]bool{"openai-codex": true})
	require.NotNil(t, cfgA.ProviderAdmission("openai-codex"), "fixture must gate the project-scoped codex provider")
	cfgB := newCodexConsentConfig(gateB.admit, map[string]bool{"openai-codex": true})
	require.NotNil(t, cfgB.ProviderAdmission("openai-codex"))
	var cfg atomic.Pointer[config.Config]
	cfg.Store(cfgA)
	var revision atomic.Uint64
	revision.Store(7)
	model, trigger, httpHits := newCodexConsentModelSnapshot(t, peer, func() (*config.Config, uint64) { return cfg.Load(), revision.Load() })
	ctx, cancel := context.WithTimeout(context.WithValue(t.Context(), cliprovider.SessionIDContextKey, "codex-consent"), 8*time.Second)
	defer cancel()
	call := fantasy.Call{Prompt: fantasy.Prompt{fantasy.NewUserMessage("question")}}

	// Approved first exchange: one frame on one dialed connection, under
	// gate A (the only gate dispatched so far).
	_, err := model.Generate(ctx, call)
	require.NoError(t, err, "the approved exchange must complete: http=%d", httpHits.Load())
	require.EqualValues(t, 1, peer.requests.Load())
	require.EqualValues(t, 1, peer.upgrades.Load())
	require.NotZero(t, gateA.calls.Load(), "the approved exchange must have run gate A")
	require.Zero(t, gateB.calls.Load(), "gate B must not run before the rotation")
	before := gateA.calls.Load()

	// Inside the lease-acquired barrier: rotate to an entirely different
	// cfg/gate (gate B allows) AND bump the revision, then arm the one-shot
	// denial on the OLD gate — the gate captured with the used policy.
	trigger.set(func() {
		revision.Add(1)
		cfg.Store(cfgB)
		gateA.armed.Store(true)
	})
	_, err = model.Generate(ctx, call)
	require.Error(t, err)
	var denial *modelkit.ProviderAdmissionError
	require.ErrorAs(t, err, &denial, "the denial must surface terminal and typed: %v", err)
	require.ErrorIs(t, err, envresolve.ErrAdmissionDenied)
	require.EqualValues(t, before+1, gateA.calls.Load(),
		"the denied exchange must dispatch the used snapshot's gate exactly once (the post-acquire revalidation)")
	require.Zero(t, gateB.calls.Load(), "the rotated snapshot's gate must never be consulted")
	require.EqualValues(t, 1, peer.requests.Load(), "the denied exchange must emit no frame")
	require.EqualValues(t, 1, peer.upgrades.Load(), "the denial must not dial a replacement websocket")
	require.Zero(t, peer.http.Load(), "the peer must see no plain HTTP inference")
	require.Zero(t, httpHits.Load(), "the typed denial must precede the stale-policy HTTP fallback")
}

// TestCodexWebSocketConsentDialDenialTerminalBeforeHandshake: the denial is
// armed before the FIRST exchange, so the gate runs at the wire dial and
// Acquire fails before any handshake — proving the real Admit plumbing
// (request.Admit through the coordinator transport into the dial) and the
// terminal typed Acquire branch: no upgrade, no frame, no refresh, no
// fallback, exactly one gate dispatch.
// Mutations: omitting `Admit: request.Admit` in the coordinator transport
// lets the handshake be counted; disabling the `isAdmissionDenied(err)`
// branch around Acquire reruns the (now allowed) gate and takes the HTTP
// fallback — either way this test fails.
func TestCodexWebSocketConsentDialDenialTerminalBeforeHandshake(t *testing.T) {
	peer := newCodexWSPeer(t, func([]byte, int) []string { return codexWSReply("unused reply") })
	gate := &codexWSConsentGate{denial: fmt.Errorf("consent revoked: %w", envresolve.ErrAdmissionDenied)}
	gate.granted.Store(true)
	gate.armed.Store(true) // only the first dispatch (the dial gate) denies
	cfg := newCodexConsentConfig(gate.admit, map[string]bool{"openai-codex": true})
	require.NotNil(t, cfg.ProviderAdmission("openai-codex"))
	var revision atomic.Uint64
	revision.Store(11)
	model, _, httpHits := newCodexConsentModel(t, peer, cfg, &revision)
	ctx, cancel := context.WithTimeout(context.WithValue(t.Context(), cliprovider.SessionIDContextKey, "codex-consent-dial"), 8*time.Second)
	defer cancel()
	call := fantasy.Call{Prompt: fantasy.Prompt{fantasy.NewUserMessage("question")}}

	_, err := model.Generate(ctx, call)
	require.Error(t, err)
	var typed *modelkit.ProviderAdmissionError
	require.ErrorAs(t, err, &typed, "denial must be terminal and typed: %v", err)
	require.ErrorIs(t, err, envresolve.ErrAdmissionDenied)
	require.EqualValues(t, 1, gate.calls.Load(), "exactly one gate dispatch: the dial-time admission")
	require.Zero(t, peer.upgrades.Load(), "the denial must precede the handshake")
	require.Zero(t, peer.requests.Load(), "the denied exchange must emit no frame")
	require.Zero(t, peer.http.Load())
	require.Zero(t, httpHits.Load(), "the typed denial must not take the HTTP fallback")
}

// ---- Codex denial isolation on the SHARED manager (plan s486 follow-up) ----
//
// The codex and public-openai-responses transports share one
// nettransport.ResponsesWSManager. A project codex consent denial must stay
// scoped to the denied codex lease: a BUSY, mid-exchange public connection
// for the same conversation id (different protocol) must keep its pending
// exchange running. Mutation oracle: restoring the broad
// `options.Manager.InvalidateConversation(conversation)` on the codex dial
// denial path removes every entry matching the conversation id alone,
// closing the busy public connection mid-exchange, so its pending frames
// never arrive.

// codexWSSharedPeerReply answers public frames by echoing the request input
// as the delta text; codex frames (stream:true) get a fixed reply.
func codexWSSharedPeerReply(frame []byte) []string {
	if bytes.Contains(frame, []byte(`"stream":true`)) {
		return codexWSReply("codex shared approved exchange")
	}
	var parsed struct {
		Input string `json:"input"`
	}
	_ = json.Unmarshal(frame, &parsed)
	delta, _ := json.Marshal(map[string]any{"type": "response.output_text.delta", "delta": parsed.Input})
	return []string{string(delta), `{"type":"response.completed","response":{"id":"resp-shared","status":"completed","output":[],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}`}
}

// publicWSFrame builds a public-openai-responses full frame (stream deleted).
func publicWSFrame(t *testing.T, text string) []byte {
	t.Helper()
	// The encoder requires stream:true and removes it from the public frame.
	payload, err := json.Marshal(map[string]any{"model": "gpt-5", "input": "say " + text, "stream": true})
	require.NoError(t, err)
	frame, err := nettransport.ResponsesWSFullFrame(payload)
	require.NoError(t, err)
	return frame
}

// beginPublicWSExchange sends the frame; the exchange stays in flight until
// finishPublicWSExchange reads its pending response.
func beginPublicWSExchange(t *testing.T, conn *nettransport.ResponsesWSConn, ctx context.Context, text string) {
	t.Helper()
	require.NoError(t, conn.BeginExchange())
	require.NoError(t, conn.SendRaw(ctx, publicWSFrame(t, text)))
}

// finishPublicWSExchange reads the pending delta (echoing text) and the
// completed response, then completes the exchange.
func finishPublicWSExchange(t *testing.T, conn *nettransport.ResponsesWSConn, ctx context.Context, text string) {
	t.Helper()
	delta, err := conn.ReceiveRaw(ctx)
	require.NoError(t, err, "the busy public connection must keep delivering its pending frames")
	require.Contains(t, string(delta), text)
	done, err := conn.ReceiveRaw(ctx)
	require.NoError(t, err)
	require.Contains(t, string(done), `"status":"completed"`)
	require.NoError(t, conn.MarkCompleted())
}

// runPublicWSExchange drives one full exchange on the public connection.
func runPublicWSExchange(t *testing.T, conn *nettransport.ResponsesWSConn, ctx context.Context, text string) {
	t.Helper()
	beginPublicWSExchange(t, conn, ctx, text)
	finishPublicWSExchange(t, conn, ctx, text)
}

// dialPublicBusyLease leases a public-openai-responses connection on manager
// for the conversation and leaves a recorded exchange IN FLIGHT: the entry
// stays BUSY with its response pending while the codex denial runs.
func dialPublicBusyLease(t *testing.T, manager *nettransport.ResponsesWSManager, peer *codexWSPeer, conversation string, ctx context.Context) (*nettransport.ResponsesWSLease, *nettransport.ResponsesWSConn) {
	t.Helper()
	lease, err := manager.Acquire(ctx, publicWSOptions(peer, conversation), nettransport.ResponsesWSPlannedMaxAge)
	require.NoError(t, err)
	conn := lease.Conn()
	beginPublicWSExchange(t, conn, ctx, "public exchange in flight")
	return lease, conn
}

// publicWSOptions builds the public-openai-responses Acquire options for the
// conversation; identical options must reacquire the same pooled connection.
func publicWSOptions(peer *codexWSPeer, conversation string) nettransport.ResponsesWSOptions {
	return nettransport.ResponsesWSOptions{
		Protocol: "public-openai-responses", Endpoint: strings.Replace(peer.server.URL, "http://", "ws://", 1),
		AuthToken: "public-fixture-token",
		Owner:     nettransport.ResponsesWSOwner{AccountID: "public-fixture", AuthRevision: "public-fixture:1", ConversationID: conversation},
	}
}

// TestCodexWebSocketDenialKeepsBusySharedPublicConnectionAlive: with the
// real shared manager, a deterministically BUSY public-openai-responses
// connection on the same conversation survives both project codex denial
// paths — the wire-dial gate and the post-acquire used-policy revalidation —
// and completes a further recorded exchange afterward; no HTTP fallback.
// The idle-at-capacity case pins the LRU protocol protection: at capacity,
// a gated Acquire must not evict another protocol's idle entry before its
// dial admission — the capacity miss leads to the used-gate recheck, and
// the idle public entry must still reacquire to the SAME connection.
func TestCodexWebSocketDenialKeepsBusySharedPublicConnectionAlive(t *testing.T) {
	for _, tc := range []struct {
		name         string
		usedPolicy   bool
		idleCapacity bool
	}{
		{"dial denial", false, false},
		{"used-policy denial", true, false},
		{"idle at capacity", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			peer := newCodexWSPeer(t, func(frame []byte, _ int) []string { return codexWSSharedPeerReply(frame) })
			limit := 4
			if tc.idleCapacity {
				limit = 1
			}
			manager := nettransport.NewResponsesWSManager(t.Context(), limit)
			t.Cleanup(func() { _ = manager.Close() })
			ctx, cancel := context.WithTimeout(context.WithValue(t.Context(), cliprovider.SessionIDContextKey, "shared-conv"), 8*time.Second)
			defer cancel()
			var lease *nettransport.ResponsesWSLease
			var conn *nettransport.ResponsesWSConn
			if tc.idleCapacity {
				// A finished, idle public connection sits in the pool at
				// full capacity before the denied codex call.
				idle, err := manager.Acquire(ctx, publicWSOptions(peer, "shared-conv"), nettransport.ResponsesWSPlannedMaxAge)
				require.NoError(t, err)
				conn = idle.Conn()
				runPublicWSExchange(t, conn, ctx, "public idle at capacity")
				idle.Release()
			} else {
				lease, conn = dialPublicBusyLease(t, manager, peer, "shared-conv", ctx)
				defer lease.Release()
			}

			gate := &codexWSConsentGate{denial: fmt.Errorf("consent revoked: %w", envresolve.ErrAdmissionDenied)}
			if !tc.idleCapacity {
				gate.granted.Store(true)
			} // else: granted stays false — a persistent denial on every dispatch
			cfg := newCodexConsentConfig(gate.admit, map[string]bool{"openai-codex": true})
			var revision atomic.Uint64
			revision.Store(3)
			model, trigger, httpHits := newCodexConsentModelOn(t, peer, func() (*config.Config, uint64) { return cfg, revision.Load() }, manager)
			call := fantasy.Call{Prompt: fantasy.Prompt{fantasy.NewUserMessage("question")}}

			beforeUpgrades := peer.upgrades.Load()
			if tc.usedPolicy {
				// Approved codex exchange first, then arm the used-policy
				// denial inside the post-acquire barrier.
				_, err := model.Generate(ctx, call)
				require.NoError(t, err, "the approved codex exchange must complete: http=%d", httpHits.Load())
				require.EqualValues(t, beforeUpgrades+1, peer.upgrades.Load())
				trigger.set(func() { gate.armed.Store(true) })
			} else {
				gate.armed.Store(true) // the codex wire dial denies
			}
			_, err := model.Generate(ctx, call)
			require.Error(t, err)
			var denial *modelkit.ProviderAdmissionError
			require.ErrorAs(t, err, &denial, "the codex denial must be terminal and typed: %v", err)
			require.ErrorIs(t, err, envresolve.ErrAdmissionDenied)
			require.Zero(t, httpHits.Load(), "the codex denial must not take the HTTP fallback")
			require.Zero(t, peer.http.Load())
			if tc.usedPolicy {
				require.EqualValues(t, beforeUpgrades+1, peer.upgrades.Load(), "the used-policy denial must not dial a replacement websocket")
			} else {
				require.EqualValues(t, beforeUpgrades, peer.upgrades.Load(), "the denial must precede the codex handshake")
			}

			if tc.idleCapacity {
				// The idle public entry must have survived the capacity miss:
				// identical options reacquire the SAME connection and a full
				// exchange completes on it.
				reacquired, reacquireErr := manager.Acquire(ctx, publicWSOptions(peer, "shared-conv"), nettransport.ResponsesWSPlannedMaxAge)
				require.NoError(t, reacquireErr, "the idle public entry must survive the gated capacity miss")
				require.Same(t, conn, reacquired.Conn())
				runPublicWSExchange(t, reacquired.Conn(), ctx, "public reuse after capacity denial")
				reacquired.Release()
				return
			}
			// The public connection was mid-exchange before the denial; its
			// pending response must still arrive, and a further full exchange
			// must complete on the same surviving connection.
			finishPublicWSExchange(t, conn, ctx, "public exchange in flight")
			runPublicWSExchange(t, conn, ctx, "public reuse after denial")
		})
	}
}
