package responsesws

// Public Responses WS provider-path consent regressions (plan s486): the
// consent admission rides PublicResponsesPolicy.Admit — extracted by the
// REAL production policy builder (publicResponsesCurrentPolicy) from the
// snapshot that produced the credentials — and nettransport runs it at dial
// and at every established write. A revoke between exchanges on the SAME
// pooled connection denies the second exchange with the terminal typed
// denial (*modelkit.ProviderAdmissionError wrapping envresolve.ErrAdmissionDenied):
// no frame, no HTTP fallback, no extra gate/SDK dispatch; the low-level deny
// closes the transport and Release evicts it, so the next approved exchange
// dials a fresh one. No entry wrap (AdmitAndWrapProvider) is involved.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"charm.land/fantasy"
	"github.com/PHPCraftdream/rush/internal/agent/provider/nettransport"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/modelkit"
	"github.com/PHPCraftdream/rush/internal/config"
	envresolve "github.com/PHPCraftdream/rush/internal/config/model/envresolve"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
)

// consentWSServer: frame-recording websocket upstream; separate counters for
// handshakes, frames and HTTP fallback hits.
type consentWSServer struct {
	upgrades atomic.Int32
	httpHits atomic.Int32
	frames   chan []byte
	closed   chan struct{}
	srv      *httptest.Server
}

func newConsentWSServer(t *testing.T) *consentWSServer {
	t.Helper()
	rec := &consentWSServer{frames: make(chan []byte, 8), closed: make(chan struct{}, 8)}
	rec.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !websocket.IsWebSocketUpgrade(r) {
			rec.httpHits.Add(1)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		rec.upgrades.Add(1)
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer func() { _ = conn.Close(); rec.closed <- struct{}{} }()
		for {
			_, raw, err := conn.ReadMessage()
			if err != nil {
				return
			}
			select {
			case rec.frames <- raw:
			default:
				t.Error("frame channel overflow")
				return
			}
			for _, event := range publicResponsesTestEvents {
				if err = conn.WriteMessage(websocket.TextMessage, []byte(event)); err != nil {
					return
				}
			}
		}
	}))
	t.Cleanup(rec.srv.Close)
	return rec
}

func (rec *consentWSServer) waitFrame(t *testing.T, ctx context.Context) {
	t.Helper()
	select {
	case <-rec.frames:
	case <-ctx.Done():
		t.Fatalf("waiting for a recorded frame: %v", ctx.Err())
	}
}

func (rec *consentWSServer) waitClosed(t *testing.T) {
	t.Helper()
	// Wait as the happens-before edge: the low-level deny closes the conn
	// before its lease release evicts it from the pool.
	select {
	case <-rec.closed:
	case <-time.After(2 * time.Second):
		t.Fatal("denied connection was not closed")
	}
}

// consentPolicyHost is the minimal CodexWebSocketPolicyHost backing the
// REAL production policy builder (publicResponsesCurrentPolicy); its HTTP
// client is the local recorder's loopback client.
type consentPolicyHost struct {
	cfg    *config.Config
	client *http.Client
}

func (h *consentPolicyHost) ResponsesWSManager() *nettransport.ResponsesWSManager { return nil }
func (h *consentPolicyHost) ResponsesWSSnapshot() (*config.Config, uint64)        { return h.cfg, 7 }

func (h *consentPolicyHost) ResponsesWSResolveHTTPClient(*config.Config, config.ProviderConfig) (*http.Client, error) {
	return h.client, nil
}

func (*consentPolicyHost) ResponsesWSFallbackOpenaiProvider(string, string, map[string]string, *http.Client) (fantasy.Provider, error) {
	return nil, errors.New("unexpected fallback")
}

// consentCountingCurrent decorates the production current callback: every
// resolved policy's Admit is wrapped to COUNT dispatches, delegating to the
// builder's gate unchanged.
func consentCountingCurrent(current func(context.Context) (PublicResponsesPolicy, error), gateCalls *atomic.Int64) func(context.Context) (PublicResponsesPolicy, error) {
	return func(ctx context.Context) (PublicResponsesPolicy, error) {
		policy, err := current(ctx)
		if err == nil && policy.Admit != nil {
			gate := policy.Admit
			policy.Admit = func(ctx context.Context) error {
				gateCalls.Add(1)
				return gate(ctx)
			}
		}
		return policy, err
	}
}

// consentPinnedPolicy is the SetProviderConsentGate variant of the current
// callback (toggleable admission for the pool-eviction test).
func consentPinnedPolicy(cfg *config.Config, providerID string, server *httptest.Server, gateCalls *atomic.Int64) func(context.Context) (PublicResponsesPolicy, error) {
	gate := modelkit.ProviderAdmissionFromConfig(cfg, providerID)
	return func(context.Context) (PublicResponsesPolicy, error) {
		policy := PublicResponsesPolicy{APIKey: "consent-test-key", Client: publicResponsesLocalClient(server)}
		if gate != nil {
			policy.Admit = func(ctx context.Context) error {
				gateCalls.Add(1)
				return gate(ctx)
			}
		}
		return policy, nil
	}
}

// TestPublicResponsesConsentRevokeDeniesSecondExchangeOnSameConnection:
// genuine revoke (REAL RevokeProjectCommands against the strict consent
// fixture, mid-connection), the model built through the REAL production
// policy builder (publicResponsesCurrentPolicy, fixture provider pinned to
// the allowed https://api.openai.com/v1 base URL, loopback via the host's
// local recorder client). First exchange succeeds; the revoked second
// exchange on the SAME connection is denied before send with the terminal
// typed denial, emits no frame, takes no HTTP fallback and dispatches the
// gate exactly once more.
// Mutation oracle (one line): delete `Admit: modelkit.ProviderAdmissionFromConfig(snapshot, pc.ID),`
// in publicResponsesCurrentPolicy — policy.Admit is nil, no denial surfaces,
// and the second frame lands (frames reaches 2), failing below.
// Transport mutation: delete `lease.Release()` in the denied SendRaw
// handling — the pool entry stays busy and the follow-up Acquire fails.
func TestPublicResponsesConsentRevokeDeniesSecondExchangeOnSameConnection(t *testing.T) {
	rec := newConsentWSServer(t)
	f := newConsentFixture(t, map[string]any{"custom": providerEntry("https://api.openai.com")}, nil)
	require.NotNil(t, f.cfg.ProviderAdmission("custom"), "fixture must gate the project provider")
	pc, ok := f.cfg.Providers.Get("custom")
	require.True(t, ok)
	var gateCalls atomic.Int64
	current := consentCountingCurrent(
		NewCodexWebSocketPolicyManager(&consentPolicyHost{cfg: f.cfg, client: publicResponsesLocalClient(rec.srv)}).
			publicResponsesCurrentPolicy(pc), &gateCalls)
	model := publicResponsesTestModel(t, rec.srv, current)
	ctx, cancel := context.WithTimeout(publicResponsesTestContext(t), 10*time.Second)
	defer cancel()
	call := fantasy.Call{Prompt: userPrompt()}

	_, err := collectPublicResponsesStream(ctx, model, call)
	require.NoError(t, err)
	rec.waitFrame(t, ctx)
	afterFirst := gateCalls.Load()

	_, err = config.RevokeProjectCommands(f.root, f.dataDir)
	require.NoError(t, err)

	_, err = collectPublicResponsesStream(ctx, model, call)
	require.Error(t, err)
	var denial *modelkit.ProviderAdmissionError
	require.ErrorAs(t, err, &denial)
	require.ErrorIs(t, err, envresolve.ErrAdmissionDenied)
	rec.waitClosed(t)
	require.EqualValues(t, 1, rec.upgrades.Load(), "denial must not dial a replacement websocket")
	require.Zero(t, rec.httpHits.Load(), "denial must not fall back to HTTP")
	require.EqualValues(t, afterFirst+1, gateCalls.Load(),
		"the denied request must dispatch the gate exactly once — no additional gate/SDK dispatch")
	require.Len(t, rec.frames, 0, "the revoked exchange must emit no frame")
}

// TestPublicResponsesConsentDenialRemovedFromPoolFreshApprovedCall: pinned
// Config.SetProviderConsentGate variant with a toggleable admission. After
// the denial (low-level deny closes the conn; Release evicts it) the later
// approved exchange MUST dial a fresh websocket; the no-gate control stays
// flowing while the same admission denies.
// Mutation probe (one line): in publicResponsesClient.Do's denied SendRaw
// handling, delete `lease.Release()` — the pool entry then stays busy, the
// approved third request fails Acquire with "conversation connection busy"
// and falls back to HTTP, so require.NoError (and httpHits) fail. The test
// relies only on that release (no extra invalidation), so it is not inert.
func TestPublicResponsesConsentDenialRemovedFromPoolFreshApprovedCall(t *testing.T) {
	rec := newConsentWSServer(t)
	var granted atomic.Bool
	granted.Store(true)
	deny := func(_ context.Context, _ string) error {
		if granted.Load() {
			return nil
		}
		return fmt.Errorf("consent revoked: %w", envresolve.ErrAdmissionDenied)
	}
	cfg := &config.Config{}
	cfg.SetProviderConsentGate(deny, map[string]bool{"custom": true})
	var gateCalls atomic.Int64
	model := publicResponsesTestModel(t, rec.srv, consentPinnedPolicy(cfg, "custom", rec.srv, &gateCalls))
	ctx, cancel := context.WithTimeout(publicResponsesTestContext(t), 10*time.Second)
	defer cancel()
	call := fantasy.Call{Prompt: userPrompt()}

	_, err := collectPublicResponsesStream(ctx, model, call)
	require.NoError(t, err)
	rec.waitFrame(t, ctx)

	granted.Store(false)
	_, err = collectPublicResponsesStream(ctx, model, call)
	require.Error(t, err)
	var denial *modelkit.ProviderAdmissionError
	require.ErrorAs(t, err, &denial)
	require.ErrorIs(t, err, envresolve.ErrAdmissionDenied)
	rec.waitClosed(t)
	require.Len(t, rec.frames, 0, "the denied exchange must emit no frame")
	require.Zero(t, rec.httpHits.Load())

	granted.Store(true)
	_, err = collectPublicResponsesStream(ctx, model, call)
	require.NoError(t, err)
	rec.waitFrame(t, ctx)
	require.EqualValues(t, 2, rec.upgrades.Load(), "the approved call must dial a fresh websocket, not the denied one")

	// No-gate control: with no project-scoped provenance the config
	// resolves NO admission; the same deny is never consulted.
	globalCfg := &config.Config{}
	globalCfg.SetProviderConsentGate(deny, nil)
	require.Nil(t, globalCfg.ProviderAdmission("custom"), "a non-project-scoped provider must stay exempt")
	var globalGateCalls atomic.Int64
	granted.Store(false)
	globalModel := publicResponsesTestModel(t, rec.srv, consentPinnedPolicy(globalCfg, "custom", rec.srv, &globalGateCalls))
	_, err = collectPublicResponsesStream(ctx, globalModel, call)
	require.NoError(t, err)
	rec.waitFrame(t, ctx)
	require.Zero(t, globalGateCalls.Load(), "the exempt provider must never dispatch the gate")
	require.EqualValues(t, 3, rec.upgrades.Load())
	require.Zero(t, rec.httpHits.Load())
}
