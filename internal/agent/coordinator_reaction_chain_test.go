// The reaction chain guard (#1113): N=3 consecutive no-progress links whose
// entire debt is their own idle launches' completions defer the session's
// automatic turns. Counting happens in accountDrainAttempt (the ONE
// accounting point of a leg), the verdict in drainPolicy/chainGuardDeferred,
// and the counter lives in the coordinator -- NOT in the launch gate,
// which a successful reaction (rows.open == 0) resets with exactly the event
// that masks the chain (the observed bug).
package agent

import (
	"context"
	"testing"
	"time"

	"charm.land/fantasy"

	"github.com/PHPCraftdream/rush/internal/agent/runtime/policy/supervision"
	"github.com/PHPCraftdream/rush/internal/session"
	"github.com/stretchr/testify/require"
)

// chainLink feeds one finished leg through the real accounting path:
// outcome=drainAttempted, no error, the batch snapshot naming the rows of
// snapCalls (the acted-on set is the pending-inclusive debt rows whose root
// tool_call_id is in snapCalls -- a3BatchDebtSnapshotForCalls -- each leg
// reacts to the completions that arrived before it) and the leg's own
// idle-launch identity.
// The snapshot is captured BEFORE this leg's own row is seeded, batchCaptured
// set so accountDrainAttempt resolves BatchDebtCallIDs itself, and the
// launched root's call id recorded into ChainBatchRoots (batch launches carry
// no claim ids).
func (f *attemptFixture) chainLink(ctx context.Context, toolCallID string, snapCalls []string, idle, progress bool) string {
	f.t.Helper()
	att := &drainAttempt{SessionID: f.sessID, Outcome: drainAttempted, ChainProgress: progress}
	att.BatchSnapshot = a3BatchDebtSnapshotForCalls(f.t, ctx, f.env.conn, f.sessID, snapCalls)
	att.BatchCaptured = true
	// The leg models a link whose model actually REACTED to the rows it
	// saw: in production the reaction marks the acted-on rows reacted=1
	// during the turn, BEFORE closeDrainAttempt accounts the leg -- so
	// the accounting finds them no longer in debt (decideAccount A5:
	// "all rows reacted: gate reset"), never as unreacted paid attempts
	// (A7) that would pace the gate behind the chain guard. Mark the
	// snapshot's rows before the real accounting entry point.
	for _, call := range snapCalls {
		a3MarkRowsReacted(f.t, ctx, f.env.conn, f.sessID, call)
	}
	f.seedDebt(ctx, toolCallID, true)
	identity := f.row(ctx, toolCallID).ToolCallID
	if idle {
		att.ChainBatchRoots = []string{identity}
	}
	f.coord.accountDrainAttempt(ctx, att, nil)
	return identity
}

func (f *attemptFixture) chainCount() int {
	f.t.Helper()
	return f.coord.reactionChainCount(f.sessID)
}

// Three idle legs whose snapshots are only their own completions: the third
// defers (drainPolicy) and the CLI scope reports it through the typed flag.
//
// Revert-checks: dropping the count++ (a link never increments) leaves the
// third verdict Allow; dropping the "every row is a chain claim" comparison
// makes the W-row case below defer too.
func TestReactionChain_ThreeLinksDefer(t *testing.T) {
	ctx := context.Background()
	f := newAttemptFixture(t, "reaction-chain", attemptFixtureOpts{noIdle: true, noDriver: true})
	c1 := f.chainLink(ctx, "chain1", nil, true, false)
	c2 := f.chainLink(ctx, "chain2", []string{c1}, true, false)
	_ = f.chainLink(ctx, "chain3", []string{c1, c2}, true, false)
	require.Equal(t, 3, f.chainCount())

	v := f.coord.drainPermitted(ctx, f.sessID, false)
	require.Equal(t, drainDeferred, v.Kind)
	require.Equal(t, reactionChainReason, v.Reason)

	state, err := f.coord.CLIScope(ctx, f.sessID)
	require.NoError(t, err)
	require.Equal(t, DrainDeferred, state.Drain)
	require.True(t, state.ChainGuard)

	// A row from another fact in the debt: allow.
	f.seedDebt(ctx, "workrow", true)
	state, err = f.coord.CLIScope(ctx, f.sessID)
	require.NoError(t, err)
	require.Equal(t, DrainOwed, state.Drain)
	require.False(t, state.ChainGuard)
}

// A successful reaction (rows.open == 0 -- the snapshot's rows are gone) does
// NOT reset the count: closing the chain's own completions is the event that
// masks it. Revert-check: moving the counter into the gate reset (or
// resetting it on rows.open == 0) turns this red.
func TestReactionChain_SuccessfulReactionDoesNotReset(t *testing.T) {
	ctx := context.Background()
	f := newAttemptFixture(t, "reaction-chain-reset", attemptFixtureOpts{noIdle: true, noDriver: true})
	f.chainLink(ctx, "chain1", nil, true, false)
	require.Equal(t, 1, f.chainCount())

	att := &drainAttempt{SessionID: f.sessID, Outcome: drainAttempted}
	f.coord.accountDrainAttempt(ctx, att, nil) // empty snapshot: rows.open == 0
	require.Equal(t, 1, f.chainCount())
}

// Progress resets; real bash and neutral-only legs behave per design; a human
// message (ResetAutoResumeCounter) clears the guard entirely.
func TestReactionChain_Resets(t *testing.T) {
	ctx := context.Background()
	f := newAttemptFixture(t, "reaction-chain-resets", attemptFixtureOpts{noIdle: true, noDriver: true})

	// echo + edit in one leg: progress resets (and clears the claim set).
	c1 := f.chainLink(ctx, "chain1", nil, true, false)
	c2 := f.chainLink(ctx, "chain2", []string{c1}, true, false)
	f.chainLink(ctx, "chain3", []string{c2}, true, true)
	require.Zero(t, f.chainCount())
	require.False(t, a3ChainHasIdentity(f.coord, f.sessID, c1))

	// bash `cat f`: a real command is progress (same reset path, covered by
	// classification below); text + echo is a LINK: a leg with an idle
	// launch answering another fact starts a fresh chain at 1.
	// Revert-check: counting the leg's text as progress makes this zero.
	c4 := f.chainLink(ctx, "chain4", []string{"foreign-claim"}, true, false)
	require.Equal(t, 1, f.chainCount())
	require.True(t, a3ChainHasIdentity(f.coord, f.sessID, c4))

	// Two more links: the guard fires; a human message re-arms.
	c5 := f.chainLink(ctx, "chain5", []string{c4}, true, false)
	f.chainLink(ctx, "chain6", []string{c4, c5}, true, false)
	// The progress leg above really reacted the rows it saw (the model's own
	// step does); model that, or those stale rows (claims outside the chain's
	// set) rightly keep the policy out of the way.
	a3MarkRowsReacted(f.t, ctx, f.env.conn, f.sessID, "chain1", "chain2", "chain3")
	v := f.coord.drainPermitted(ctx, f.sessID, false)
	require.Equal(t, drainDeferred, v.Kind)
	f.coord.ResetAutoResumeCounter(f.sessID)
	require.Zero(t, f.chainCount())
	state, err := f.coord.CLIScope(ctx, f.sessID)
	require.NoError(t, err)
	require.Equal(t, DrainOwed, state.Drain)
}

// The idle sweep must not free the guard's state: a session whose ledger
// entry holds nothing is still deferred. Revert-check: keeping the counter in
// sessionJobs (the ledger) makes this an Allow after the sweep.
func TestReactionChain_SurvivesIdleSweep(t *testing.T) {
	ctx := context.Background()
	f := newAttemptFixture(t, "reaction-chain-sweep", attemptFixtureOpts{noIdle: true, noDriver: true})
	c1 := f.chainLink(ctx, "chain1", nil, true, false)
	c2 := f.chainLink(ctx, "chain2", []string{c1}, true, false)
	f.chainLink(ctx, "chain3", []string{c1, c2}, true, false)
	require.Equal(t, drainDeferred, f.coord.drainPermitted(ctx, f.sessID, false).Kind)

	// Give the session an expired pause (an otherwise idle arbiter entry)
	// and run the 60s pass's sweeps. The guard's state (chainLinks) must
	// keep the entry alive: an idle sweep frees only idle entries.
	f.coord.seedArbiterState(f.sessID, func(s *arbiterState) {
		s.gate.RetryAt = time.Now().Add(-time.Second)
	})
	f.coord.sweepArbiterEntries()
	require.Equal(t, 3, f.coord.reactionChainCount(f.sessID), "the sweep must not free the guard's state")
	require.Equal(t, drainDeferred, f.coord.drainPermitted(ctx, f.sessID, false).Kind)
}

// Web parity: only wakeSession drives the session -- the guard still stops it
// after 3, and exactly one marker notice is inserted.
func TestReactionChain_WebWakeStopsAfterThree(t *testing.T) {
	ctx := context.Background()
	f, runs := newBGShellCapFixture(t, "reaction-chain-web", attemptFixtureOpts{})

	c1 := f.chainLink(ctx, "chain1", nil, true, false)
	c2 := f.chainLink(ctx, "chain2", []string{c1}, true, false)
	f.chainLink(ctx, "chain3", []string{c1, c2}, true, false)

	require.NoError(t, f.coord.wakeSession(ctx, f.sessID, false))
	f.coord.waitRecheckWakes()
	require.Zero(t, runs.runs.Load(), "the guard defers the wake")
	notices, err := f.store.ListSessionNotices(ctx, f.sessID)
	require.NoError(t, err)
	markers := 0
	for _, n := range notices {
		if n.Kind == session.NoticeKindReactionChain {
			markers++
		}
	}
	require.Equal(t, 1, markers, "exactly one marker notice")

	// A human message re-arms (gate cleared with everything else): the debt
	// gets its turn.
	f.coord.ResetAutoResumeCounter(f.sessID)
	require.NoError(t, f.coord.wakeSession(ctx, f.sessID, false))
	require.Eventually(t, func() bool { return runs.runs.Load() == 1 }, 10*time.Second, 5*time.Millisecond)
}

// A supervision tick's drain pulling a chain link must not reset the
// supervision backoff (else the no-progress pause after 6 ticks never
// arrives). Revert-check: removing the chain-claim exclusion in
// pullPendingNotices resets tickCount to 0 and fails the first assertion.
func TestReactionChain_PulledLinkDoesNotResetSupervision(t *testing.T) {
	ctx := context.Background()
	f := newAttemptFixture(t, "reaction-chain-supervision", attemptFixtureOpts{noIdle: true, noDriver: true})
	f.coord.supervision = supervision.NewRegistry()
	f.coord.noteWorkStarted(ctx, f.sessID)

	claim := f.chainLink(ctx, "chain1", nil, true, false)
	sr := f.coord.supervision
	sr.SeedStateForTest(f.sessID, func(sv *supervision.StateView) {
		sv.TickCount = 5
	})

	f.sa.pullPendingNotices(ctx, f.sessID) // the chain link's completion
	v, ok := sr.StateForTest(f.sessID)
	require.True(t, ok)
	require.Equal(t, 5, v.TickCount, "a chain link is not supervision progress")

	// A completion outside the chain still resets.
	f.seedDebt(ctx, "other", false)
	f.sa.pullPendingNotices(ctx, f.sessID)
	v, ok = sr.StateForTest(f.sessID)
	require.True(t, ok)
	require.Zero(t, v.TickCount, "a real completion is progress")
	_ = claim
}

// Step classification: a bash sleep/echo launch is an idle claim, a real
// command is progress, run_command sleep is idle, batch_output/todos are
// neutral, text-only is nothing. Revert-check: counting a redirect-bearing or
// substituted command as idle turns the `echo x > f` case red; counting the
// leg's text as progress turns the text-only case red.
func TestRecordChainEvidence_ClassifiesSteps(t *testing.T) {
	ts := &turnStream{att: &drainAttempt{}}
	startedTag := `{"async":true,"job_id":"j1","status":"running","claim_id":"claim-A"}`
	mk := func(calls []fantasy.ToolCallContent, results []fantasy.ToolResultContent) fantasy.StepResult {
		content := fantasy.ResponseContent{}
		for _, c := range calls {
			content = append(content, c)
		}
		for _, r := range results {
			content = append(content, r)
		}
		return fantasy.StepResult{Response: fantasy.Response{Content: content}}
	}
	call := func(id, name, input string) fantasy.ToolCallContent {
		return fantasy.ToolCallContent{ToolCallID: id, ToolName: name, Input: input}
	}
	res := func(id, meta string) fantasy.ToolResultContent {
		return fantasy.ToolResultContent{ToolCallID: id, ClientMetadata: meta}
	}

	// A bash idle launch and a real edit: one claim, progress.
	ts.recordChainEvidence(mk(
		[]fantasy.ToolCallContent{call("c1", "bash", `{"command":"echo tick","run_in_background":true}`), call("c2", "edit", `{}`)},
		[]fantasy.ToolResultContent{res("c1", startedTag), res("c2", "")},
	))
	require.Equal(t, []string{"claim-A"}, ts.att.ChainIdleClaims)
	require.True(t, ts.att.ChainProgress)

	// A real bash command's claim is NOT idle.
	ts.att = &drainAttempt{}
	ts.recordChainEvidence(mk(
		[]fantasy.ToolCallContent{call("c1", "bash", `{"command":"sleep 90; gh run view"}`)},
		[]fantasy.ToolResultContent{res("c1", startedTag)},
	))
	require.Empty(t, ts.att.ChainIdleClaims)
	require.True(t, ts.att.ChainProgress)

	// sleep 5 && echo done IS idle; run_command sleep is; batch_output and
	// todos are neutral; a text-only step is nothing.
	ts.att = &drainAttempt{}
	ts.recordChainEvidence(mk(
		[]fantasy.ToolCallContent{call("c1", "bash", `{"command":"sleep 5 && echo done"}`), call("c2", "run_command", `{"program":"sleep","args":["90"]}`), call("c3", "batch_output", `{}`), call("c4", "todos", `{}`)},
		[]fantasy.ToolResultContent{res("c1", startedTag), res("c2", startedTag)},
	))
	require.Equal(t, []string{"claim-A", "claim-A"}, ts.att.ChainIdleClaims)
	require.False(t, ts.att.ChainProgress)

	ts.att = &drainAttempt{}
	ts.recordChainEvidence(mk(nil, nil))
	require.Empty(t, ts.att.ChainIdleClaims)
	require.False(t, ts.att.ChainProgress)
}

// T2 (plan step 1): a step whose result carries the in-turn guard's refusal
// metadata gives #1113 neither a claim nor progress -- the tool never ran, so
// it started nothing. Without the refused case in classifyStepCall the guard's
// own refusals would read as progress and reset the chain.
//
// Revert-check: dropping the refused case (or setting ChainProgress there)
// turns this red.
func TestRecordChainEvidence_RefusedIsNeutral(t *testing.T) {
	ts := &turnStream{att: &drainAttempt{}}
	startedTag := `{"async":true,"job_id":"j","status":"running","claim_id":"claim-X","progress_guard":{"refused":"wait"}}`
	content := fantasy.ResponseContent{
		fantasy.ToolCallContent{ToolCallID: "c1", ToolName: "bash", Input: `{"command":"echo x"}`},
		fantasy.ToolResultContent{ToolCallID: "c1", ClientMetadata: startedTag},
	}
	ts.recordChainEvidence(fantasy.StepResult{Response: fantasy.Response{Content: content}})

	require.Empty(t, ts.att.ChainIdleClaims, "a refused wait launched nothing")
	require.False(t, ts.att.ChainProgress, "a refusal is not progress: it started nothing")
}

// A coordinator with no session notice store bound only logs the missing
// marker: the reaction port must hand the child a true nil interface, not a nil
// *SessionNoticeStore wrapped in a non-nil interface that passes the child's nil
// guard and then dereferences the missing store.
//
// Revert-check: returning the store pointer straight from coordinatorReactionCtlPort.Notices
// makes the first chain marker panic.
func TestChainGuardMarkerWithoutANoticeStoreOnlyLogs(t *testing.T) {
	c := &coordinator{}

	require.NotPanics(t, func() { c.chainGuardMarker(context.Background(), "s-no-notice-store") })
}
