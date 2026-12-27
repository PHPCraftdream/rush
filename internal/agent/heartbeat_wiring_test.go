// REVERT-CHECK: returning the unwrapped provider from buildProviderWithValues
// must fail TestHbCoordinatorProvidersAreRecorded.
package agent

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"charm.land/fantasy"
	"charm.land/fantasy/providers/openai"
	"github.com/PHPCraftdream/rush/internal/agent/provider/cliprovider"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/modelkit"
	"github.com/PHPCraftdream/rush/internal/config"
	envresolve "github.com/PHPCraftdream/rush/internal/config/model/envresolve"
	"github.com/stretchr/testify/require"
)

func TestHbCoordinatorProvidersAreRecorded(t *testing.T) {
	hbIsolate(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(server.Close)
	coord := &coordinator{cfg: credentialLiteralStore(&credentialLiteralProbe{})}
	providerCfg := config.ProviderConfig{ID: "hb-wire", Type: openai.Name, APIKey: "k", BaseURL: server.URL}

	provider, err := coord.buildProvider(coord.cfg.Config(), providerCfg, config.SelectedModel{}, false)
	require.NoError(t, err)
	ctx := hbAttributed("hb-wire")
	lm, err := provider.LanguageModel(ctx, "wire-model")
	require.NoError(t, err)
	_, err = lm.Generate(ctx, fantasy.Call{Prompt: fantasy.Prompt{fantasy.NewUserMessage("hi")}})
	require.Error(t, err)

	entry := hbFindEntry(t, hbShutdownFlush(t), "hb-wire")
	require.NotNil(t, entry, "a coordinator-built provider must record its model calls")
	require.EqualValues(t, 1, entry.Totals.Requests)
	require.EqualValues(t, 1, entry.Totals.Errors)
}

// TestHbCoordinatorInstallsConsentAdmissionGate is the coordinator
// production-install mutation oracle for the consent admission gates: it
// arms the REAL config admission authority (SetProviderConsentGate) and
// exercises ONLY production wiring — coord.buildProvider
// (internal/agent/credentials.go) — with NO manual wrapper in the test.
// Removal oracles (each deletion fails exactly one assertion):
//   - deleting ANY of the three build-time AdmitProviderBuild calls (two
//     per-resolution calls in coordinator.buildProvider + one in the
//     BuildProviderWithValuesInner constructor) drops the post-build
//     count from EXACTLY 3;
//   - deleting the AdmitAndWrapProvider entry wrap OR the
//     NewAdmissionRoundTripper HTTP install drops the EXACT delta of 2
//     admission calls (entry gate + HTTP gate) on an ALLOWED Generate
//     to 1; a network observer cannot distinguish those two installs,
//     the exact delta can.
func TestHbCoordinatorInstallsConsentAdmissionGate(t *testing.T) {
	hbIsolate(t)
	var revoked atomic.Bool
	var admissionCalls, upstreamHits atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		upstreamHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"c1","object":"chat.completion","created":1,"model":"wire-model","choices":[{"index":0,"message":{"role":"assistant","content":"hi"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`))
	}))
	t.Cleanup(server.Close)
	coord := &coordinator{cfg: credentialLiteralStore(&credentialLiteralProbe{})}
	cfg := coord.cfg.Config()
	cfg.SetProviderConsentGate(func(_ context.Context, providerID string) error {
		if providerID != "hb-consent" {
			return nil
		}
		admissionCalls.Add(1)
		if revoked.Load() {
			return &config.ProjectConsentError{WorkingDir: "hb-consent"}
		}
		return nil
	}, map[string]bool{"hb-consent": true})

	providerCfg := config.ProviderConfig{ID: "hb-consent", Type: openai.Name, APIKey: "k", BaseURL: server.URL}
	provider, err := coord.buildProvider(cfg, providerCfg, config.SelectedModel{}, false)
	require.NoError(t, err)
	// Build-time production oracle: coordinator.buildProvider admits
	// TWICE per resolution (before the codex branch and before its own
	// Resolve) and the ONLY construction surface admits ONCE in its
	// constructor — EXACTLY 3 before any request. No >, no <.
	require.EqualValues(t, 3, admissionCalls.Load(),
		"build-time admission must run exactly 3 times (2x buildProvider per-resolution + 1x constructor)")

	ctx := hbAttributed("hb-consent")
	lm, err := provider.LanguageModel(ctx, "wire-model")
	require.NoError(t, err)
	beforeAllowed := admissionCalls.Load()
	_, err = lm.Generate(ctx, fantasy.Call{Prompt: fantasy.Prompt{fantasy.NewUserMessage("hi")}})
	require.NoError(t, err)
	require.EqualValues(t, int64(1), upstreamHits.Load())
	// Request-time production oracle on an ALLOWED Generate: EXACT delta
	// of 2 — the entry wrap (AdmitAndWrapProvider install) plus the HTTP
	// RoundTripper gate (NewAdmissionRoundTripper install). Either
	// deletion collapses the delta to 1.
	require.EqualValues(t, 2, admissionCalls.Load()-beforeAllowed,
		"an allowed Generate must be admitted exactly twice: entry wrap + HTTP gate")

	revoked.Store(true)
	beforeDenied := admissionCalls.Load()
	_, err = lm.Generate(ctx, fantasy.Call{Prompt: fantasy.Prompt{fantasy.NewUserMessage("hi")}})
	require.Error(t, err)
	var denial *modelkit.ProviderAdmissionError
	require.ErrorAs(t, err, &denial, "the denial surfaces as the terminal admission error")
	// The denial fires at the FIRST production gate it meets (the entry
	// wrap), so exactly 1 new admission call and zero upstream traffic:
	// a bare upstream-hit count alone cannot distinguish the installs,
	// the EXACT deltas above are the oracle.
	require.EqualValues(t, 1, admissionCalls.Load()-beforeDenied,
		"the denied Generate is admitted once at the entry gate and denied before the HTTP gate")
	require.EqualValues(t, int64(1), upstreamHits.Load(),
		"the revoked request must be denied at the production-installed entry gate: it never reaches the upstream")
}

// MUTATION ORACLE: deleting the AdmitAndWrapProvider line in
// buildProviderWithValuesAndAuth (credentials.go:665) lets Stream reach the
// CLI spawn path (cliModel.Stream → new claude/codex/gemini/qwen process)
// and this test's admission-denial assertions fail (the spawn path surfaces
// a CLI/exec error, never the terminal *modelkit.ProviderAdmissionError).
//
// The ALLOW path (consent intact) is exercised by the existing heartbeat
// wiring tests above and the responsesws consent tests
// (public_responses_websocket_consent_test.go); this test pins the REAL CLI
// provider wiring only: a project-scoped cli provider built through the
// coordinator production entry (coord.buildProvider, NOT
// BuildProviderWithValuesInner directly) whose Stream is denied by the
// wrapped per-request admission BEFORE any CLI process spawn. The model id
// is from clipspec.All (internal/agent/provider/cliprovider/clipspec).
func TestConsentRevokedCLIProviderStreamDeniedBeforeSpawn(t *testing.T) {
	hbIsolate(t)
	env := testEnv(t)
	var granted atomic.Bool
	granted.Store(true)
	deny := func(_ context.Context, providerID string) error {
		if providerID != "cli-consent" {
			return nil
		}
		if granted.Load() {
			return nil
		}
		return fmt.Errorf("consent revoked: %w", envresolve.ErrAdmissionDenied)
	}
	// Permissions must be wired: the cli build branch hands
	// Permissions().SkipRequests to cliprovider.New at construction.
	coord := &coordinator{cfg: credentialLiteralStore(&credentialLiteralProbe{}), permissions: env.permissions}
	cfg := coord.cfg.Config()
	cfg.SetProviderConsentGate(deny, map[string]bool{"cli-consent": true})

	providerCfg := config.ProviderConfig{ID: "cli-consent", Type: cliprovider.ProviderType}
	provider, err := coord.buildProvider(cfg, providerCfg, config.SelectedModel{}, false)
	require.NoError(t, err)
	ctx := hbAttributed("cli-consent")
	lm, err := provider.LanguageModel(ctx, "cli-claude-sonnet")
	require.NoError(t, err)

	// Only the DENY path is exercised against the production wiring: with
	// consent revoked, Stream must return the terminal admission denial and
	// NEVER reach the CLI spawn. A denial of this type can only come from
	// the AdmitAndWrapProvider wrap.
	granted.Store(false)
	_, err = lm.Stream(ctx, fantasy.Call{Prompt: fantasy.Prompt{fantasy.NewUserMessage("hi")}})
	require.Error(t, err)
	var denial *modelkit.ProviderAdmissionError
	require.ErrorAs(t, err, &denial,
		"the revoked CLI Stream must surface the terminal admission denial from the entry wrap")
	require.ErrorIs(t, err, envresolve.ErrAdmissionDenied,
		"the denial must wrap envresolve.ErrAdmissionDenied")
	require.Equal(t, "cli-consent", denial.ProviderID,
		"the denial must name the project-scoped CLI provider")
}
