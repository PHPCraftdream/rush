package agent

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"charm.land/catwalk/pkg/catwalk"
	"charm.land/fantasy"
	"charm.land/fantasy/providers/openaicompat"
	"github.com/PHPCraftdream/rush/internal/config"
	"github.com/PHPCraftdream/rush/internal/store/message"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestActiveRequests_HoldsLiveCancelDuringTurn is the regression test for
// BUG-4 (full-project reviewer audit, 2026-08-11): the max-cost / max-tokens
// abort paths in OnStepFinish (agent.go ~2578-2604) — and the peak-hours and
// DB-cancel paths alongside them — stop the turn ONLY by calling the
// cancelFunc looked up from activeRequests. Returning an error from
// OnStepFinish alone does NOT break fantasy's loop (see the peak-hours
// comment at agent.go ~2632: "returning an error from OnStepFinish alone
// doesn't stop it"). If activeRequests.Get returned ok=false at that point,
// the cancel would be skipped and the agent would keep burning tokens/cost
// past the cap with no effect on the running turn.
//
// That is only safe today because of two non-obvious invariants:
//  1. runTurn stores the turn's genCtx cancel via activeRequests.Set before
//     the agent.Stream call whose OnStepFinish callback looks it up — so the
//     entry is always present by the time OnStepFinish can fire.
//  2. Nothing ever calls activeRequests.Del for the plain sessionID key
//     (releaseSessionReservation now routes through the mailbox and no
//     longer touches activeRequests — see IsBusy's doc in agent.go).
//     Entries live forever as already-fired, inert cancelFuncs.
//
// Should any future change reclaim an activeRequests entry before the turn
// ends (e.g. a later mailbox-migration stage), this test fails — preventing
// the budget-cap enforcement from silently degrading into a no-op.
func TestActiveRequests_HoldsLiveCancelDuringTurn(t *testing.T) {
	env := testEnv(t)
	dataDir := t.TempDir()

	sess, err := env.sessions.Create(t.Context(), "activeRequests BUG-4 test")
	require.NoError(t, err)

	requestStarted := make(chan struct{}, 1)
	proceed := make(chan struct{})
	var proceedOnce sync.Once
	releaseProceed := func() { proceedOnce.Do(func() { close(proceed) }) }

	srv := requestStartedSSEServer(nil, requestStarted, proceed)
	t.Cleanup(srv.Close)
	// Register releaseProceed AFTER srv.Close so that (LIFO) it runs BEFORE
	// srv.Close — otherwise the test server handler stays blocked on
	// <-proceed and srv.Close hangs.
	t.Cleanup(releaseProceed)
	provider, err := openaicompat.New(
		openaicompat.WithBaseURL(srv.URL),
		openaicompat.WithAPIKey("probe"),
	)
	require.NoError(t, err)
	lm, err := provider.LanguageModel(context.Background(), "probe")
	require.NoError(t, err)

	titleSrv := singleTurnSSEServer(nil)
	t.Cleanup(titleSrv.Close)
	titleProvider, err := openaicompat.New(
		openaicompat.WithBaseURL(titleSrv.URL),
		openaicompat.WithAPIKey("probe"),
	)
	require.NoError(t, err)
	titleLM, err := titleProvider.LanguageModel(context.Background(), "probe")
	require.NoError(t, err)

	agentIface := NewSessionAgent(SessionAgentOptions{
		SmartModel:           Model{Model: lm, CatwalkCfg: catwalk.Model{ContextWindow: 200000, DefaultMaxTokens: 1000}},
		FastModel:            Model{Model: titleLM, CatwalkCfg: catwalk.Model{ContextWindow: 200000, DefaultMaxTokens: 1000}},
		SystemPrompt:         "you are a probe",
		IsYolo:               true,
		Sessions:             env.sessions,
		Messages:             env.messages,
		Tools:                []fantasy.AgentTool{},
		DisableAutoSummarize: true,
		DataDirectory:        dataDir,
	})
	sa := agentIface.(*sessionAgent)

	runDone := make(chan error, 1)
	go func() {
		_, runErr := agentIface.Run(t.Context(), SessionAgentCall{
			SessionID:       sess.ID,
			Prompt:          "hello",
			MaxOutputTokens: 1000,
		})
		runDone <- runErr
	}()

	// Wait until the generation is genuinely in flight — the server has
	// streamed its first delta and is now blocked holding the response
	// open. This is the window that contains every OnStepFinish invocation
	// for this turn.
	select {
	case <-requestStarted:
	case <-time.After(10 * time.Second):
		t.Fatal("turn never reached the provider")
	}

	// BUG-4 invariant: activeRequests MUST hold a non-nil cancel for this
	// session throughout the turn. ok=false here is exactly the silent
	// bypass the reviewer flagged — the budget-cap abort paths would skip
	// the cancelFn() call and only return an error, which fantasy ignores.
	cancelFn, ok := sa.activeRequests.Get(sess.ID)
	require.True(t, ok,
		"activeRequests must hold an entry for the in-flight session — "+
			"BUG-4: if ok is false, OnStepFinish's max-cost/max-tokens/peak-hours "+
			"abort paths silently no-op (return an error fantasy ignores) and the "+
			"turn runs past the cap")
	require.NotNil(t, cancelFn, "activeRequests cancel must be non-nil")

	// The entry must be THIS turn's live genCtx cancel, not a stale
	// already-fired one left over from a previous turn: invoking it must
	// actually interrupt the in-flight generation. If it were inert,
	// agent.Stream would stay blocked on the server's next chunk (which
	// only arrives after `proceed` is closed) and Run would NOT return on
	// its own within the timeout below.
	cancelFn()

	select {
	case <-runDone:
		// Run returned because the live cancel killed genCtx mid-stream —
		// the budget-cap abort path can in fact stop the turn.
	case <-time.After(10 * time.Second):
		t.Fatal("calling the activeRequests cancel did not interrupt the in-flight " +
			"turn within 10s — BUG-4 invariant violated: the stored cancel is " +
			"stale/inert (a no-op), so the budget-cap abort paths would fail to " +
			"stop the turn even though ok was true")
	}

	// Run has returned; release the server handler so httptest.Server.Close
	// (registered via t.Cleanup above) does not block on the handler still
	// waiting on <-proceed.
	releaseProceed()

	// The turn must have cleaned up after itself — mailbox back to idle,
	// matching every other turn-lifecycle test in this package.
	assert.False(t, sa.IsBusy(), "IsBusy must be false once the aborted turn has returned")
}

// REVERT-CHECKS: removing the consent filter cancels the global-only turn
// and fails the successful Run assertion.
func TestDrainLiveTurnsLeavesGlobalTurnAlone(t *testing.T) {
	agent, coord, release, run, started, revoked := newConsentDrainFixture(t, false)
	done := run("hello")
	waitConsentDrainRequest(t, started)
	revoked.Store(true)
	coord.RevokeConsentEffects(t.Context())
	release()
	require.NoError(t, waitConsentDrainRun(t, done))
	require.False(t, agent.ShuttingDown())
}

// REVERT-CHECKS: omitting the revoke drain (or skipping gated mailboxes)
// leaves Run blocked. HardStop instead of generation cancel prevents the
// fresh turn on the same session from completing.
func TestRevokeConsentEffectsDrainsProjectTurnAndKeepsServing(t *testing.T) {
	agent, coord, release, run, started, revoked := newConsentDrainFixture(t, true)
	done := run("hello")
	waitConsentDrainRequest(t, started)
	var ctrl ConsentRevokeController = coord
	revoked.Store(true)
	ctrl.RevokeConsentEffects(t.Context())
	_ = waitConsentDrainRun(t, done) // The server is still blocked; Run must return before release.
	require.False(t, agent.ShuttingDown())
	release()
	revoked.Store(false)
	require.NoError(t, waitConsentDrainRun(t, run("again")))
	require.False(t, agent.IsBusy())
}

// REVERT-CHECKS: a gate's presence is not a stale-admission verdict.
func TestDrainLiveTurnsKeepsAdmittedProjectStream(t *testing.T) {
	agent, coord, release, run, started, _ := newConsentDrainFixture(t, true)
	done := run("hello")
	waitConsentDrainRequest(t, started)
	coord.RevokeConsentEffects(t.Context())
	release()
	require.NoError(t, waitConsentDrainRun(t, done))
	require.False(t, agent.ShuttingDown())
}

// TestRevokeConsentEffectsStopsCompaction: the compaction stream of a gated
// model is cancelled like a turn's.
//
// MUTATION: handing runSummarizeBody the ungated model leaves Summarize blocked
// on the provider after the revoke.
func TestRevokeConsentEffectsStopsCompaction(t *testing.T) {
	agent, coord, _, _, started, revoked := newConsentDrainFixture(t, true)
	sess, err := agent.sessions.Create(t.Context(), "consent compaction")
	require.NoError(t, err)
	_, err = agent.messages.Create(t.Context(), sess.ID, message.CreateMessageParams{
		Role:  message.User,
		Parts: []message.ContentPart{message.TextContent{Text: "history"}},
	})
	require.NoError(t, err)
	done := make(chan error, 1)
	go func() { done <- agent.Summarize(t.Context(), sess.ID, agent.testBuildSummarizeSnapshot()) }()
	waitConsentDrainRequest(t, started)
	revoked.Store(true)
	coord.RevokeConsentEffects(t.Context())
	_ = waitConsentDrainRun(t, done) // The server is still blocked.
	require.False(t, agent.ShuttingDown())
}

func newConsentDrainFixture(t *testing.T, gated bool) (*sessionAgent, *coordinator, func(), func(string) <-chan error, <-chan struct{}, *atomic.Bool) {
	t.Helper()
	env := testEnv(t)
	sess, err := env.sessions.Create(t.Context(), "consent revoke drain test")
	require.NoError(t, err)

	started := make(chan struct{}, 1)
	proceed := make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(proceed) }) }
	srv := requestStartedSSEServer(nil, started, proceed)
	t.Cleanup(srv.Close)
	t.Cleanup(release) // LIFO: unblock the handler before closing the server.

	coord := &coordinator{cfg: credentialLiteralStore(&credentialLiteralProbe{}), permissions: env.permissions}
	var revoked atomic.Bool
	cfg := coord.cfg.Config()
	cfg.SetProviderConsentGate(func(context.Context, string) error {
		if revoked.Load() {
			return &config.ProjectConsentError{WorkingDir: "consent-revoke-test"}
		}
		return nil
	}, map[string]bool{"proj-provider": true})
	build := func(url string, project bool) fantasy.LanguageModel {
		t.Helper()
		id := "global-provider"
		if project {
			id = "proj-provider"
		}
		pc := config.ProviderConfig{ID: id, Type: openaicompat.Name, APIKey: "k", BaseURL: url}
		provider, err := coord.buildProvider(cfg, pc, config.SelectedModel{}, false)
		require.NoError(t, err)
		lm, err := provider.LanguageModel(t.Context(), "wire-model")
		require.NoError(t, err)
		return lm
	}
	lm := build(srv.URL, gated)
	titleSrv := singleTurnSSEServer(nil)
	t.Cleanup(titleSrv.Close)
	// In the global-stream case the unused fast slot is gated and stale.
	// BackgroundJobNotice suppresses title generation for both cases.
	titleLM := build(titleSrv.URL, !gated)

	coord.currentAgent = NewSessionAgent(SessionAgentOptions{
		SmartModel:           Model{Model: lm, CatwalkCfg: catwalk.Model{ContextWindow: 200000, DefaultMaxTokens: 1000}},
		FastModel:            Model{Model: titleLM, CatwalkCfg: catwalk.Model{ContextWindow: 200000, DefaultMaxTokens: 1000}},
		SystemPrompt:         "you are a probe",
		IsYolo:               true,
		Sessions:             env.sessions,
		Messages:             env.messages,
		Tools:                []fantasy.AgentTool{},
		DisableAutoSummarize: true,
		DataDirectory:        t.TempDir(),
	})
	agent := coord.currentAgent.(*sessionAgent)
	run := func(prompt string) <-chan error {
		done := make(chan error, 1)
		go func() {
			_, runErr := agent.Run(t.Context(), SessionAgentCall{SessionID: sess.ID, Prompt: prompt, MaxOutputTokens: 1000, BackgroundJobNotice: true})
			done <- runErr
		}()
		return done
	}
	return agent, coord, release, run, started, &revoked
}

func waitConsentDrainRequest(t *testing.T, started <-chan struct{}) {
	t.Helper()
	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("turn never reached the provider")
	}
}

func waitConsentDrainRun(t *testing.T, done <-chan error) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not return within 10s")
		return nil
	}
}
