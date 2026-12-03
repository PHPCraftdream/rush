// The drainComponent host slice, moved from package agent
// (drain_component.go): the drain attempt accounting, the admission-refusal
// handler, the ordinary-turn failure pacing, the durable delegation-child
// identity check and the bg-shell-only debt check, all running over the
// child-owned DrainPort. The ROOT keeps the *coordinator delegates, the
// root-implemented host adapter (the old coordinatorDrainHost surface) and
// the policy half (drainPolicy/drainDecision/arbiterVerdict), which reads
// root-owned readTurnFacts and executes the reaction chain guard's marker.
// No root types appear here: every member of DrainPort is satisfied
// structurally by the root's coordinatorDrainCtlPort adapter.

package drainctl

import (
	"context"
	"time"

	"github.com/PHPCraftdream/rush/internal/agent/runtime/contract/agentcall"
	"github.com/PHPCraftdream/rush/internal/session"
	coresession "github.com/PHPCraftdream/rush/internal/session/service"
)

// DrainPort is the narrow surface the drain component needs (the wake
// component's host pattern): 11 cohesive members -- identity, the arbiter,
// the session service, the batch facts, the recheck set, the driver-hint
// predicates, the 401 predicates and URL redaction. It is implemented by the
// ROOT's coordinatorDrainCtlPort adapter; the component never holds the raw
// coordinator.
type DrainPort interface {
	// CoordinatorIsNil guards the detached-ctx accounting path.
	CoordinatorIsNil() bool
	// Arbiter is the launch gate (Now/Pace/ChainLink/ResetGate).
	Arbiter() *Arbiter
	// SessionsService reads session rows (the durable delegation identity).
	SessionsService() coresession.Service
	// BatchCutoverFacts is the batch-node facts surface.
	BatchCutoverFacts() agentcall.BatchCutoverFacts
	// AddToRecheckSet queues the session for a re-check tick.
	AddToRecheckSet(sessionID string)
	// IsExternalDriver reports whether the session's drain launches are
	// driven by this process's own `rush run` loop.
	IsExternalDriver(sessionID string) bool
	// HintSeqOf reads the current driver-hint counter.
	HintSeqOf(sessionID string) uint64
	// IsUnauthorized reports a 401-shaped provider error.
	IsUnauthorized(err error) bool
	// RefreshAfterUnauthorized refreshes providerID's credentials.
	RefreshAfterUnauthorized(ctx context.Context, providerID string) bool
	// PublishReauthenticate asks the operator to re-authenticate.
	PublishReauthenticate(providerID string)
}

// DrainComponent hosts the moved drain-slice implementations over DrainPort.
// RedactURLs is the root-injected URL-redaction callback (R2-5; modelkit
// lives above this package, so it cannot be a port member).
type DrainComponent struct {
	Port       DrainPort
	RedactURLs func(s string) string
}

// AccountAttempt is THE accounting function of a Drain leg; it projects the
// attempt record onto AttemptRecord (attemptRecord), adapts the port onto
// AttemptGovernor (drainCompGovernor) and delegates to AccountAttempt's
// package implementation. failureTerminal is the root's use-time
// failure-classification callback, passed through unchanged.
func (w *DrainComponent) AccountAttempt(ctx context.Context, att *DrainAttempt, turnErr error, failureTerminal func(error, bool) bool) {
	if w.Port.CoordinatorIsNil() || att == nil {
		return
	}
	AccountAttempt(ctx, drainCompGovernor{c: w, att: att}, attemptRecord(att), turnErr, failureTerminal)
}

// NoteDrainRefused is the one handler of an admission refusal; the
// implementation is the package's NoteDrainRefused.
func (w *DrainComponent) NoteDrainRefused(sessionID string, cause error) {
	if w.Port.CoordinatorIsNil() || sessionID == "" {
		return
	}
	NoteDrainRefused(drainCompGovernor{c: w}, sessionID, cause)
}

// NoteTurnFailed paces the gate after an ordinary (non-Drain) turn ended in a
// provider failure: no paid reaction turn right behind a failed user turn.
// Nothing is counted; a newer fact does not open the gate early.
func (w *DrainComponent) NoteTurnFailed(sessionID string) {
	if w.Port.CoordinatorIsNil() || sessionID == "" {
		return
	}
	w.Port.Arbiter().Pace(sessionID, 0, RetryAfter(), false, PaceUncounted)
}

// IsDurableDelegationChild reports whether sessionID was EVER created as a
// delegation target (session.CreateTaskSession sets ParentSessionID at
// creation, durably, unlike the in-memory toolwrap.Registry which
// releaseDriverIfScopeClosed tears down the instant scope closes).
//
// B3/C6 follow-up fix (docs/reviews/2026-09-29-async-phase4-round1.md, item
// 8): ParentSessionID alone is ambiguous -- `sessions fork --child` (the
// review's "sessions fork --parent" is the same knob under its CLI-flag
// name) sets the identical field on a session that was never a delegation
// target at all, for a wholly unrelated purpose (core.ForkOptions.
// ParentID). A forked child was, before this fix, refused Drain turns by
// the SAME branch a real released delegation child hits.
//
// The real signal doesn't need a schema change: every delegation claims an
// async_jobs row with Owner=ParentSessionID and ChildSessionID=the exact
// child session's id, independent of whether the job is still running -- the
// row outlives the delegation ending, until retention purges it. The Kind is
// deliberately NOT matched: runSubAgent claims JobKindAgent, agentic_fetch
// claims JobKindFetch, and any future kind that names a child session is a
// delegation target just the same. A plain fork never claims any async job
// at all, so no row naming it as ChildSessionID ever exists. This reuses
// the pre-existing ListAsyncJobsForOwner (the same query `sessions jobs`/
// `sessions why` already use -- no new SQL) instead of the coarser
// ParentSessionID-only check.
//
// Retention keeps the row while the child still has a running row or
// unreacted debt (R2A-10), so the signal outlives the child's work; a
// finished delegation's child past that window is an ordinary session again.
// An unreadable answer is not "not a child": drainPolicy fails closed.
func (w *DrainComponent) IsDurableDelegationChild(ctx context.Context, sessionID string) (bool, error) {
	if w.Port.SessionsService() == nil {
		return false, nil
	}
	sess, err := w.Port.SessionsService().Get(ctx, sessionID)
	if err != nil {
		return false, err
	}
	if sess.ParentSessionID == "" {
		return false, nil
	}
	// Delegation identity composes the parent's live tree scan with the
	// ALL-roots history read -- a node under the parent naming this child,
	// live or historical. The historical half preserves the released-child
	// rule 7: the identity outlives the delegation's completion. An
	// unreadable read fails closed as delegated.
	return w.Port.BatchCutoverFacts().DelegationChildEver(ctx, sess.ParentSessionID, sessionID)
}

// SessionDebtIsBGShellOnly reports whether sessionID's ENTIRE current
// reaction debt (doc sec.3.4's predicate: wake=1/reacted=0/delivery<>'void',
// PENDING-INCLUSIVE -- same scope as ReactionDebtExists, deliberately NOT
// captureDebtSnapshot's delivery='done'-only scope, see below) consists of
// bg-shell-done notices (session.NoticeKindBGShellDone) and nothing else --
// no outstanding async-job debt, no other notice kind. Used by
// drainPolicy's B-dev6 fix (item 7) to re-apply the "Background
// shell: only with AutoResumeOnJobDone" policy-table row at release-recheck/
// 60s-pass time, which (unlike the direct hint-time call) has no ctx-carried
// signal of the debt's origin. false when there is no debt at all (nothing
// to gate) or on any job-id debt or mixed/non-bg-shell notice kind.
//
// W-DRAIN task A regression (found via the full internal/agent suite after
// narrowing captureDebtSnapshot to delivery='done' for C18/B-dev1): this
// used to read captureDebtSnapshot directly, which is CORRECT for settle-
// by-failure (only ever act on rows the failed/stuck turn actually saw) but
// WRONG here -- a release-recheck's own bg-shell notice is typically still
// delivery='pending' (not yet pulled by any turn) at the moment this policy
// check runs, so the done-only snapshot reported it as no debt at all,
// silently skipping the refusal gate and letting AutoResumeOnJobDone=off
// sessions get a Drain turn anyway. Reads the two tables directly instead,
// at the SAME pending-inclusive scope ReactionDebtExists uses.
func (w *DrainComponent) SessionDebtIsBGShellOnly(ctx context.Context, sessionID string) (bgOnly bool, err error) {
	// The debt summary comes from batch node reads; the kind constants are
	// the same session_notices vocabulary.
	hasJobDebt, noticeKinds, err := w.Port.BatchCutoverFacts().PendingInclusiveDebtSummary(ctx, sessionID)
	if err != nil {
		return false, err
	}
	if hasJobDebt || len(noticeKinds) == 0 {
		// Any outstanding async-job debt at all disqualifies -- this gate
		// only ever applies to a session whose ENTIRE debt is bg-shell
		// notices. No debt at all (nothing to gate) also disqualifies.
		return false, nil
	}
	for _, k := range noticeKinds {
		if k != session.NoticeKindBGShellDone {
			return false, nil
		}
	}
	return true, nil
}

// drainCompGovernor adapts the DrainPort onto the leaf accounting's
// AttemptGovernor: the arbiter state's writers (R-ARB-2) and the 401
// predicates, with the attempt record carried for the chain guard.
type drainCompGovernor struct {
	c   *DrainComponent
	att *DrainAttempt
}

func (g drainCompGovernor) AccountFacts() AttemptPort {
	return drainCompFacts{facts: g.c.Port.BatchCutoverFacts()}
}

func (g drainCompGovernor) Now() time.Time { return g.c.Port.Arbiter().Now() }

func (g drainCompGovernor) Pace(sid string, hintAt uint64, wait time.Duration, hintOpens bool, kind Pace) (becameDormant bool) {
	return g.c.Port.Arbiter().Pace(sid, hintAt, wait, hintOpens, kind)
}

func (g drainCompGovernor) ChainLink(sid string, snap session.BatchDebtSnapshot) {
	g.c.Port.Arbiter().ChainLink(sid, g.att.ChainProgress, g.att.ChainIdleClaims, g.att.ChainBatchRoots, g.att.BatchDebtCallIDs, g.att.BatchSnapshot)
}

func (g drainCompGovernor) ResetGate(sid string)       { g.c.Port.Arbiter().ResetGate(sid) }
func (g drainCompGovernor) AddToRecheckSet(sid string) { g.c.Port.AddToRecheckSet(sid) }

func (g drainCompGovernor) IsExternalDriver(sid string) bool {
	return g.c.Port.IsExternalDriver(sid)
}

func (g drainCompGovernor) HintSeqOf(sid string) uint64 {
	return g.c.Port.HintSeqOf(sid)
}

func (g drainCompGovernor) IsUnauthorized(err error) bool { return g.c.Port.IsUnauthorized(err) }

func (g drainCompGovernor) RefreshAfterUnauthorized(ctx context.Context, providerID string) bool {
	return g.c.Port.RefreshAfterUnauthorized(ctx, providerID)
}

func (g drainCompGovernor) PublishReauthenticate(providerID string) {
	g.c.Port.PublishReauthenticate(providerID)
}

func (g drainCompGovernor) RedactURLs(s string) string {
	if g.c.RedactURLs == nil {
		return s
	}
	return g.c.RedactURLs(s)
}

// drainCompFacts projects the root BatchCutoverFacts onto the leaf
// accounting's narrow AttemptPort (only AttemptRows' shape differs).
type drainCompFacts struct{ facts agentcall.BatchCutoverFacts }

func (p drainCompFacts) DebtToolCallIDs(ctx context.Context, snap session.BatchDebtSnapshot) []string {
	return p.facts.DebtToolCallIDs(ctx, snap)
}

func (p drainCompFacts) IncrementWakeAttempts(ctx context.Context, owner string, snap session.BatchDebtSnapshot) error {
	return p.facts.IncrementWakeAttempts(ctx, owner, snap)
}

func (p drainCompFacts) AttemptRows(ctx context.Context, owner string, snap session.BatchDebtSnapshot, atK int) (AttemptRows, error) {
	r, err := p.facts.AttemptRows(ctx, owner, snap, atK)
	return AttemptRows{Open: r.Open, Max: r.Max, AtK: r.AtK, UnmappedAtK: r.UnmappedAtK}, err
}

func (p drainCompFacts) SettleReactedFailedWithMarker(ctx context.Context, owner string, snap session.BatchDebtSnapshot, text string) (int64, error) {
	return p.facts.SettleReactedFailedWithMarker(ctx, owner, snap, text)
}

// attemptRecord projects the private DrainAttempt record onto the leaf
// accounting's AttemptRecord: atomics are read through the record's own Load
// methods at use time, and the BatchDebtCallIDs assignment goes back to the
// same field (the accounting sets it BEFORE the reaction chain guard).
func attemptRecord(att *DrainAttempt) AttemptRecord {
	return AttemptRecord{
		SessionID:       att.SessionID,
		HintAt:          att.HintAt,
		Outcome:         att.Outcome,
		PendingLeft:     att.PendingLeft,
		CommitNoRecheck: att.CommitNo.Recheck,
		StreamErr:       att.StreamErr,
		Stalled:         att.Stalled.Load,
		CapAbort:        att.CapAbort.Load,
		TurnCtxDone:     att.TurnCtxDone.Load,
		Provider:        att.Provider,
		Credentialed:    att.Credentialed,
		BatchSnapshot:   att.BatchSnapshot,
		BatchCaptured:   att.BatchCaptured,
		SetBatchDebtCallIDs: func(ids []string) {
			att.BatchDebtCallIDs = ids
		},
	}
}
