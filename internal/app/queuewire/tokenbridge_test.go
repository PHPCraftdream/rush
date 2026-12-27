package queuewire

// Branch 6 CI regression for the exact-token mailbox bridge (docs/plans/
// 2026-12-26-web-server-queue-plan.md sec.2.3a/2.3b, sec.5.3). The tests
// drive a REAL mailbox.Mailbox through its real ownership transitions
// (Submit, BeginGeneration, SetCurrentCall, ClearCurrentCall, BeginRelease,
// HardStop) and its real InterruptAndReplaceIfCurrent CAS — no pump, no
// coordinator, no wall clock, no globals (the Wired is hand-built with its
// registry and agentFor seam, both instance fields). Each test names the
// one-line mutation that breaks it.

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/PHPCraftdream/rush/internal/agent/runtime/contract/agentcall"
	mailbox "github.com/PHPCraftdream/rush/internal/agent/runtime/exec/mailbox"
	"github.com/PHPCraftdream/rush/internal/session/proc/sessionlock"
	"github.com/PHPCraftdream/rush/internal/session/run/queueplan"
)

// realMailboxAgent is the executor seam: an agentcall.SessionAgent whose
// token paths delegate to a REAL mailbox (real transitions, real CAS).
type realMailboxAgent struct {
	agentcall.SessionAgent // embedded contract; only the token paths below are exercised
	sessionID              string
	mb                     *mailbox.Mailbox
}

func (a *realMailboxAgent) ActiveCallStateWithToken(string) (agentcall.SessionAgentCall, mailbox.ActiveCallToken, bool, bool) {
	return a.mb.CurrentCallStateWithToken()
}

// InterruptAndCancelIfCurrent mirrors sessionAgent's strict wrapper: the
// REAL mailbox CAS (with its FromDurableQueue no-Replacement guard) must
// match AND a live generation cancel must be found and invoked.
func (a *realMailboxAgent) InterruptAndCancelIfCurrent(_ string, call agentcall.SessionAgentCall, token mailbox.ActiveCallToken) bool {
	cancelFn, matched := a.mb.InterruptAndReplaceIfCurrent(token, call)
	if !matched || cancelFn == nil {
		return false
	}
	cancelFn()
	return true
}

// InstallTokenObserver mirrors sessionAgent: the session's callback is
// stamped onto the REAL mailbox, whose SetTokenHook publishes the current
// state synchronously under mb.Mu.
func (a *realMailboxAgent) InstallTokenObserver(sessionID string, callback mailbox.TokenTransitionFunc) {
	if sessionID != a.sessionID {
		return
	}
	a.mb.SetTokenHook(callback)
}

// beginLiveTurn drives a real mailbox into the owned+published state of a
// first generation and returns the agent wired into a shared bridge.
func beginLiveTurn(t *testing.T, sessionID string) *realMailboxAgent {
	t.Helper()
	call := agentcall.SessionAgentCall{SessionID: sessionID}
	mb := &mailbox.Mailbox{}
	becomeOwner, _ := mb.Submit(call, nil)
	require.True(t, becomeOwner)
	mb.BeginGeneration(func() {})
	mb.SetCurrentCall(call)
	return &realMailboxAgent{sessionID: sessionID, mb: mb}
}

// bridgeWith builds ONE Wired whose registry serves all agents (the
// session-keyed map is the agentFor seam).
func bridgeWith(t *testing.T, agents ...*realMailboxAgent) *Wired {
	t.Helper()
	bySession := map[string]*realMailboxAgent{}
	for _, agent := range agents {
		bySession[agent.sessionID] = agent
	}
	w := &Wired{tokens: queueplan.NewTokenRegistry("boot-A")}
	w.agentFor = func(sessionID string) agentcall.SessionAgent { return bySession[sessionID] }
	return w
}

// issuedTarget serves the session's token through the authorized snapshot
// path (the only issuance channel) and returns it.
func issuedTarget(t *testing.T, w *Wired, sessionID string) string {
	t.Helper()
	target, ok := w.ActiveTarget(sessionID)
	require.True(t, ok)
	return target
}

// TestUnarmedGenerationIsNeverServedNorConfirmed: mutation — dropping
// `|| cancelFn == nil` from sessionAgent.InterruptAndCancelIfCurrent
// (internal/agent/agent_control.go) confirms an UNARMED generation: a
// Submit-before-BeginGeneration mailbox owns a call with NO live cancel;
// the exact CAS matches but nothing is cancelled. Such a generation is
// never served a token (the hook reports it non-live), and the strict
// cancel refuses it (plan 2.3b P1).
func TestUnarmedGenerationIsNeverServedNorConfirmed(t *testing.T) {
	call := agentcall.SessionAgentCall{SessionID: "sess-1"}
	mb := &mailbox.Mailbox{}
	becomeOwner, _ := mb.Submit(call, nil)
	require.True(t, becomeOwner) // NO BeginGeneration: generation 0, cancel nil
	agent := &realMailboxAgent{sessionID: "sess-1", mb: mb}
	w := bridgeWith(t, agent)

	// Never served: the mailbox reports the unarmed generation non-live.
	_, ok := w.ActiveTarget("sess-1")
	require.False(t, ok)
	_, _, issued := w.tokens.Issued("sess-1")
	require.False(t, issued)

	// The real CAS on this mailbox WOULD match (same epoch, generation 0,
	// same call pointer) but the strict cancel refuses: nothing to invoke.
	_, token, owned, published := mb.CurrentCallStateWithToken()
	require.True(t, owned && published)
	require.False(t, agent.InterruptAndCancelIfCurrent("sess-1",
		agentcall.SessionAgentCall{SessionID: "sess-1", FromDurableQueue: true}, token))
}

// TestTransitionsBeforeAnySnapshotArePublished: mutation — removing the
// synchronous `mb.fireTokenHook(...)` inside Mailbox.SetTokenHook
// (internal/agent/runtime/exec/mailbox/mailbox_core.go) means generation
// advances made BEFORE the first authorized snapshot are never published:
// the first serve must still reflect the CURRENT live generation (the
// eager install publishes it under the mailbox lock), and interrupting
// with that token confirms through the real CAS.
func TestTransitionsBeforeAnySnapshotArePublished(t *testing.T) {
	agent := beginLiveTurn(t, "sess-1")
	mb := agent.mb
	gen2 := mb.BeginGeneration(func() {})
	rearmed := agentcall.SessionAgentCall{SessionID: "sess-1"}
	mb.SetCurrentCall(rearmed)

	// FIRST contact: no snapshot ever served before this point.
	w := bridgeWith(t, agent)
	token := issuedTarget(t, w, "sess-1")
	parsed, ok := queueplan.ParseActiveTarget(token)
	require.True(t, ok)
	require.Equal(t, gen2, parsed.Generation, "the live generation, not the stale first one")
	_, issuedCall, _ := w.tokens.Issued("sess-1")
	_, liveToken, _, _ := mb.CurrentCallStateWithToken()
	require.Same(t, liveToken.Call, issuedCall.(*agentcall.SessionAgentCall))

	// And it interrupts the real live generation.
	outcome, err := w.InterruptIfCurrent("sess-1", token)
	require.NoError(t, err)
	require.Equal(t, InterruptConfirmed, outcome)
}

// TestTransitionPublicationIsMailboxOwnedNotReadDriven: mutation — dropping
// the `mb.fireTokenHook` call in Mailbox.BeginGeneration (internal/agent/
// runtime/exec/mailbox/mailbox_core.go) means a generation advance AFTER
// the hook install never reaches the registry: BeginGeneration alone (no
// pointer change) must publish the new generation under the mailbox lock,
// the pointer replacement rotates the issued pointer, and a release
// invalidates — with no read-side top-up.
func TestTransitionPublicationIsMailboxOwnedNotReadDriven(t *testing.T) {
	agent := beginLiveTurn(t, "sess-1")
	w := bridgeWith(t, agent)
	_ = issuedTarget(t, w, "sess-1") // first contact installs the hook

	mb := agent.mb
	gen2 := mb.BeginGeneration(func() {})

	// Assert IMMEDIATELY after BeginGeneration, before any pointer change:
	// the advance alone published the new generation.
	got, ok := w.tokens.Get("sess-1")
	require.True(t, ok, "the transition published without any snapshot read")
	require.Equal(t, gen2, got.Generation)
	_, issuedBefore, _ := w.tokens.Issued("sess-1")

	// Pointer replacement under the (unchanged) generation id rotates the
	// issued pointer — the new binding is the re-armed live pointer.
	rearmed := agentcall.SessionAgentCall{SessionID: "sess-1"}
	mb.SetCurrentCall(rearmed)
	_, issuedAfter, _ := w.tokens.Issued("sess-1")
	_, liveToken, owned, published := mb.CurrentCallStateWithToken()
	require.True(t, owned && published)
	require.NotSame(t, issuedBefore, issuedAfter, "the pointer replacement rotated the binding")
	require.Same(t, liveToken.Call, issuedAfter.(*agentcall.SessionAgentCall))

	// Release of the active call invalidates (the mailbox's own transition).
	mb.ClearCurrentCall(mb.Epoch)
	_, ok = w.tokens.Get("sess-1")
	require.False(t, ok, "the mailbox's release transition invalidated the entry")
}

// TestActiveTargetServesOnlyALivePublishedGeneration: mutation
// `mb.State == MbOwned && !mb.Stopped && mb.CurrentCall != nil` ->
// `mb.State == MbOwned` in Mailbox.SetTokenHook (or `!owned || !published`
// -> `owned` in ActiveTarget) serves a token during the admission window
// (owned, unpublished) — the token must be served only for a live
// published generation; an idle session has none (honest absence, 2.3a).
func TestActiveTargetServesOnlyALivePublishedGeneration(t *testing.T) {
	agent := beginLiveTurn(t, "sess-1")
	w := bridgeWith(t, agent)
	token := issuedTarget(t, w, "sess-1")
	require.NotEmpty(t, token)
	parsed, ok := queueplan.ParseActiveTarget(token)
	require.True(t, ok)
	require.Equal(t, token, parsed.String())
	require.Equal(t, "boot-A", w.tokens.BootID())

	// A re-fired identical transition must NOT rotate: a second snapshot
	// (and each interrupt-path reinstall) keeps serving the SAME token.
	require.Equal(t, token, issuedTarget(t, w, "sess-1"))

	// An owned mailbox whose call was released serves no token.
	agent.mb.ClearCurrentCall(agent.mb.Epoch)
	_, ok = w.ActiveTarget("sess-1")
	require.False(t, ok)

	// A fresh idle mailbox serves nothing.
	idle := &realMailboxAgent{sessionID: "sess-2", mb: &mailbox.Mailbox{}}
	w2 := bridgeWith(t, idle)
	_, ok = w2.ActiveTarget("sess-2")
	require.False(t, ok)
}

// TestInterruptRequiresTheTokenIssuedForThatSession: mutation
// `!known || !isCall || issuedTarget != presented` ->
// `issuedTarget == presented` in InterruptIfCurrent (flip ONLY the !=,
// leaving `!known || !isCall` intact) lets any live-equal
// string drive the cancel. ONE registry serves both sessions; BOTH tokens
// are issued BEFORE any cross use. Two sessions whose mailboxes carry the
// SAME epoch/generation get different rotating scopes, so sess-1's token
// is stale on sess-2 and cancels nothing — and a token never issued at all
// is stale even against a live turn.
func TestInterruptRequiresTheTokenIssuedForThatSession(t *testing.T) {
	agent1 := beginLiveTurn(t, "sess-1")
	agent2 := beginLiveTurn(t, "sess-2")
	w := bridgeWith(t, agent1, agent2)
	_, tok1, _, _ := agent1.mb.CurrentCallStateWithToken()
	_, live2, _, _ := agent2.mb.CurrentCallStateWithToken()
	require.Equal(t, tok1.Epoch, live2.Epoch, "fixture: both sessions share the epoch")
	require.Equal(t, tok1.Generation, live2.Generation, "fixture: both sessions share the generation")

	// Issue BOTH first, through the one shared registry.
	token1 := issuedTarget(t, w, "sess-1")
	token2 := issuedTarget(t, w, "sess-2")
	require.NotEqual(t, token1, token2, "identical generations still get distinct rotating scopes")

	// Sess-1's handle on sess-2: stale, no cancel.
	outcome, err := w.InterruptIfCurrent("sess-2", token1)
	require.NoError(t, err)
	require.Equal(t, InterruptStale, outcome)
	// Sess-2's own issued token drives the exact CAS.
	outcome, err = w.InterruptIfCurrent("sess-2", token2)
	require.NoError(t, err)
	require.Equal(t, InterruptConfirmed, outcome)

	// Forged and never-issued tokens are stale without touching the mailbox.
	for _, stale := range []string{"boot-B:5:7", "boot-A:4:7", "boot-A:5", "", token1} {
		agent3 := beginLiveTurn(t, "sess-3")
		w3 := bridgeWith(t, agent3)
		outcome, err = w3.InterruptIfCurrent("sess-3", stale)
		require.NoError(t, err)
		require.Equal(t, InterruptStale, outcome, "token %q must be stale", stale)
	}
}

// TestInterruptConfirmedRecordsNoReplacementAndInvalidates: mutation
// `FromDurableQueue: true` -> `false` in InterruptIfCurrent's cancel call
// makes the real interruptAndReplaceLocked record a second mailbox
// Replacement — the durable priority intent is the only record (plan 5.3
// negative: no duplicate Replacement row for a web interrupt). A confirmed
// cancel invalidates the issued entry conditionally: a newer published
// target would survive (mutation `InvalidateIf` -> `Invalidate` in
// InterruptIfCurrent's confirmed branch deletes it).
func TestInterruptConfirmedRecordsNoReplacementAndInvalidates(t *testing.T) {
	agent := beginLiveTurn(t, "sess-1")
	w := bridgeWith(t, agent)
	token := issuedTarget(t, w, "sess-1")
	outcome, err := w.InterruptIfCurrent("sess-1", token)
	require.NoError(t, err)
	require.Equal(t, InterruptConfirmed, outcome)

	// The REAL mailbox holds no Replacement for the durable cancel call:
	// ReclaimReplacementOrKeep would hand back a recorded Replacement (with
	// ReplacementHandoff set); with none recorded it returns the probe
	// unchanged.
	probe := agentcall.SessionAgentCall{SessionID: "sess-1", Prompt: "probe"}
	kept := agent.mb.ReclaimReplacementOrKeep(probe)
	require.False(t, kept.ReplacementHandoff,
		"a web interrupt never records a mailbox Replacement (plan 2.3b)")
	require.Equal(t, probe, kept)

	_, ok := w.tokens.Get("sess-1")
	require.False(t, ok, "a confirmed cancel invalidates the issued entry")
}

// TestInterruptLostCASRaceIsStale: mutation — removing the negation in
// `!replacer.InterruptAndReplaceIfCurrent(...)` (i.e.
// `replacer.InterruptAndReplaceIfCurrent(...)`) in InterruptIfCurrent
// reports a confirmed cancel although the REAL exact CAS lost the race
// (the mailbox entered MbReleasing between the read and the CAS): the
// bridge must answer a precise typed stale reject, never a best-effort
// cancel (plan 2.3a process honesty).
func TestInterruptLostCASRaceIsStale(t *testing.T) {
	agent := beginLiveTurn(t, "sess-1")
	w := bridgeWith(t, agent)
	token := issuedTarget(t, w, "sess-1")
	// Race loser: the mailbox releases right before the real CAS runs.
	racer := &racingAgent{realMailboxAgent: *agent}
	w.agentFor = func(string) agentcall.SessionAgent { return racer }
	outcome, err := w.InterruptIfCurrent("sess-1", token)
	require.NoError(t, err)
	require.Equal(t, InterruptStale, outcome)
	_, ok := w.tokens.Get("sess-1")
	require.False(t, ok, "a lost CAS invalidates the stale entry")
}

// racingAgent releases its mailbox's ownership immediately before the
// exact CAS, so the real mailbox compare fails (the lost-race shape).
type racingAgent struct {
	realMailboxAgent
}

func (a *racingAgent) InterruptAndCancelIfCurrent(sessionID string, call agentcall.SessionAgentCall, token mailbox.ActiveCallToken) bool {
	a.mb.BeginRelease(a.mb.Epoch)
	return a.realMailboxAgent.InterruptAndCancelIfCurrent(sessionID, call, token)
}

// ---- branch 7: the inject validation walk ----------------------------------

// TestInjectIfCurrentValidatesByExactReconstruction: mutation — in
// tokenbridge.go InjectIfCurrent change
// `if _, _, ok := w.targetForSendIfCurrent(sessionID, targetToken); !ok {`
// to `if false {` (compiles) — ANY token, including a forged or
// another-session one, answers confirmed, failing both stale assertions.
func TestInjectIfCurrentValidatesByExactReconstruction(t *testing.T) {
	agent := beginLiveTurn(t, "sess-inject")
	w := bridgeWith(t, agent)

	token := issuedTarget(t, w, "sess-inject")
	outcome, err := w.InjectIfCurrent("sess-inject", token)
	require.NoError(t, err)
	require.Equal(t, InterruptConfirmed, outcome, "the issued token is exactly current")

	outcome, err = w.InjectIfCurrent("sess-inject", "boot-B:1:1")
	require.NoError(t, err)
	require.Equal(t, InterruptStale, outcome, "a foreign boot scope is deterministically stale")

	other := beginLiveTurn(t, "sess-other")
	w2 := bridgeWith(t, agent, other)
	otherToken := issuedTarget(t, w2, "sess-other")
	outcome, err = w2.InjectIfCurrent("sess-inject", otherToken)
	require.NoError(t, err)
	require.Equal(t, InterruptStale, outcome, "another session's token never validates across sessions")
}

// An intent of another process stays while some process holds the session,
// and is released once nobody does. Mutation: in tokenbridge.go injectLive
// change `if ok && w.tokens != nil &&` to `if false && ok && w.tokens != nil &&`
// (compiles) - the held intent of another process answers not live.
func TestInjectLiveLeavesAnotherProcessToItsSessionLock(t *testing.T) {
	const sessionID = "sess-inject"
	const foreign = "boot-Z.1:1:1"
	dir := t.TempDir()
	w := bridgeWith(t, beginLiveTurn(t, sessionID))
	w.dataDir = func() string { return dir }
	own := issuedTarget(t, w, sessionID)
	live := w.injectLive(sessionID)

	require.True(t, live(own), "this process's current generation")
	require.False(t, live(foreign), "nobody holds the session")

	lock, err := sessionlock.TryAcquireSessionLock(dir, sessionID)
	require.NoError(t, err)
	t.Cleanup(func() { _ = lock.Release() })
	require.True(t, live(foreign), "its owner may still consume it")
	require.False(t, live("boot-A.1:99:99"), "a lock does not revive a stale token of this process")
}
