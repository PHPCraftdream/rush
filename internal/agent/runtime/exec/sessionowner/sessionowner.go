// Package sessionowner owns the session ownership lifecycle: mailbox
// reservation, drain-and-release, and abandonment (tryReserveSession and
// friends), orphaned-call recovery via the durable run queue, and the
// exclusivity hold used by serving-side rerun/compact callers.
//
// Pure move (task #114) from the agent root package's agent_ownership.go:
// the implementation bodies and their contract docs moved here verbatim;
// the agent root keeps unavoidable *sessionAgent delegates, the provauth
// notify/watchdog context delegates, and the reservedOwnership context
// token (whose unexported fields are consumed inside the root's Run path).
// All host dependencies are reached through the child-owned Host port
// below.
package sessionowner

import (
	"context"
	"errors"
	"log/slog"

	"github.com/PHPCraftdream/rush/internal/agent/runtime/contract/agentcall"
	mailboxpkg "github.com/PHPCraftdream/rush/internal/agent/runtime/exec/mailbox"
	"github.com/PHPCraftdream/rush/internal/kit/sync/csync"
	sessionlock "github.com/PHPCraftdream/rush/internal/session/proc/sessionlock"
	coresession "github.com/PHPCraftdream/rush/internal/session/service"
)

// Host is the child-owned port the ownership component needs from its
// sessionAgent host. Implemented by *sessionAgent in the agent root.
// Kept cohesive at seven members.
type Host interface {
	// RestartOrphanedWithRetry durably enqueues orphaned calls for pump
	// recovery (the agent root's durable-enqueue producer; the component's
	// own RestartOrphanedWithRetry body is reached back through it, the
	// same self-route the pre-move ownershipHost interface used).
	RestartOrphanedWithRetry(calls []agentcall.SessionAgentCall) error
	// OnOwnershipSessionIdle fires the phase-3 by-construction
	// session-idle trigger after a genuine mailbox release.
	OnOwnershipSessionIdle(sessionID string)
	// TakeSummarizeQueue atomically removes and returns the pending
	// summarise snapshot for the session (if any).
	TakeSummarizeQueue(sessionID string) (*agentcall.SummarizeSnapshot, bool)
	// Summarize compresses the session history (used to drain a queued
	// summarise after the session becomes idle).
	Summarize(ctx context.Context, sessionID string, snapshot *agentcall.SummarizeSnapshot) error
	// HoldDurableContinuationOwner pins a row-keyed Continuation owner so a
	// queued provider-backed call's disk binding cannot be pruned before
	// the pump rebuilds it.
	HoldDurableContinuationOwner(bindingID, rowKey string) (func(), bool)
	// DiskProviderUnavailable returns the root-owned disk-provider
	// availability sentinel, preserving errors.Is identity.
	DiskProviderUnavailable() error
	// SummarizeQueuedError returns the root-owned queued-summarize sentinel,
	// preserving errors.Is identity.
	SummarizeQueuedError() error
}

// Component is the session-ownership component (formerly the agent root's
// unexported sessionOwnership struct). Its function fields mirror the
// pre-move struct's host-bound accessors one-to-one; the agent root's
// sessionOwnershipComponent constructs it per call, unchanged.
type Component struct {
	Host                    Host
	Mailboxes               func() *csync.Map[string, *mailboxpkg.Mailbox]
	Sessions                func() coresession.Service
	HasSummarizeQueue       func() bool
	ArmQueuedBuildRetention func() func(*agentcall.SessionAgentCall)
}

// GetMailbox returns the per-session mailbox for sessionID, creating it
// lazily on first touch. Mirrors activeRequests' "one map, lazily
// populated, entries live forever" lifetime — see mailbox.go and
// docs/plans/2026-08-04-session-owner-mailbox-design.md §1.
func (a *Component) GetMailbox(sessionID string) *mailboxpkg.Mailbox {
	return a.Mailboxes().GetOrSet(sessionID, func() *mailboxpkg.Mailbox {
		return &mailboxpkg.Mailbox{ArmQueuedBuild: a.ArmQueuedBuildRetention()}
	})
}

// TryReserveSession is now a thin wrapper around mailbox.Submit (design §3,
// stage 2 step 1 of the migration — see
// docs/plans/2026-08-04-session-owner-mailbox-design.md §7). Historically
// this used sessionStartMu + activeRequests directly; that had a real
// P0-3 lost-wakeup defect at the OTHER end of the reservation's lifetime
// (see ReleaseSessionReservation's doc below) even though the reserve side
// itself was already atomic. Routing through the mailbox's own mutex keeps
// the reserve and release sides of the reservation on the same lock, which
// is what closes that window.
//
// call must be the REAL call Run() received, not a placeholder: when the
// mailbox is already owned, submit appends call verbatim to mb.Submitted for
// the current owner's end-of-turn drain to pick up as the next turn's
// SessionAgentCall — a placeholder with an empty Prompt would silently
// replace the caller's actual prompt with an empty one once drained.
//
// When becomeOwner is true, epoch is this ownership era's id (round 9
// review, BLOCKER-2) — the caller MUST present it to every subsequent
// ReleaseSessionReservation/DrainOrReleaseMerged/AbandonOwnershipWithHandoff call it
// makes for the lifetime of this Run() call, so a stale/duplicate release
// (Run's cleanup defer firing after the era already legitimately ended) can
// never be mistaken for "release MY still-current ownership" and clobber a
// different, later owner's state. See mailbox.Epoch's doc for the full
// rationale.
func (a *Component) TryReserveSession(call agentcall.SessionAgentCall, reserveCancel context.CancelFunc) (becomeOwner bool, epoch uint64) {
	return a.GetMailbox(call.SessionID).Submit(call, reserveCancel)
}

// ReserveExclusive atomically claims exclusive ownership of sessionID's
// mailbox WITHOUT starting a turn — the same atomic mbIdle->mbOwned
// check-and-set beginCompact already provides for manual /compact (#268/
// P0-4), reused here for any caller that needs to hold ownership across a
// span of serving-side work (task #614: handleRerunMessage must cancel the
// old turn, delete the message tail, and delete the target message, all
// while guaranteed no concurrent Send/Rerun can become owner and write a
// new streaming message into the middle of that deletion).
//
// This is a single atomic operation, not "check IsSessionBusy, then
// reserve": the check and the mbIdle->mbOwned transition happen inside one
// mailbox.Mu critical section (mailbox.beginCompact), so there is no window
// between "observed idle" and "became owner" for a concurrent submit() to
// slip through. Returns ok=false (fail closed) if the session is already
// owned (a turn or compaction in progress) or the mailbox has been
// hard-stopped — callers MUST treat that as "cannot proceed", not silently
// retry with a weaker check.
//
// On success the caller holds the reservation until it calls EITHER
// ReleaseExclusive (to drop ownership without running anything — e.g. the
// caller hit an error partway through its held work and wants any mailbox
// work that raced in during the hold handed off safely) OR
// RunWithReservedOwnership (to hand ownership straight into a turn loop
// with no gap). Exactly one of the two must be called, exactly once, or the
// session is stuck reporting busy forever (mirrors every other
// beginCompact/tryReserveSession caller's contract). If the
// caller's own held work fails partway through, ReleaseExclusive still
// safely hands off anything that raced into the mailbox during the hold —
// see its own doc.
//
// CORRECTED (findings review, task #614 defect 2): the returned cancel is now a
// REAL cancellation signal that the caller can observe. The function returns
// holdCtx (the derived context created via context.WithCancel(ctx)) as the
// first return value, and holdCancel (the CancelFunc for that context) as the
// third. Cancel(sessionID)/CancelAll landing during the hold now cancel
// holdCtx, so the holder can select on it and abort its held work when a
// cancellation arrives. Concretely: a Cancel(sessionID) that lands while
// handleRerunMessage is mid-deletion DOES interrupt that deletion loop — the
// handler checks holdCtx.Err() after each failing operation (or once before
// the deletes) and bails out if it's non-nil, replying with an error and
// releasing the reservation via its armed defer.
//
// When RunWithReservedOwnership takes over, it rebinds the mailbox FIRST
// (via mailbox.rebindDispatcher, same epoch) to a fresh CancelFunc scoped
// to the turn loop's own runCtx, which IS wired to something meaningful
// (the turn's actual provider calls) — and only AFTER that rebind succeeds
// does it invoke this cancel, purely to release the now-superseded
// placeholder context (a context.WithCancel leak — go vet's lostcancel-
// style leak, not a functional signal). The rebind must win the epoch
// check before anything of the old era is torn down — see
// rebindDispatcher's own doc for why the swap is necessary and why it does
// not reopen any gap (rebindDispatcher never changes mb.Epoch/state, only
// which CancelFunc is live for the still-continuous era).
func (s *Component) ReserveExclusive(ctx context.Context, sessionID string) (holdCtx context.Context, epoch uint64, cancel context.CancelFunc, ok bool) {
	holdCtx, holdCancel := context.WithCancel(ctx)
	mb := s.GetMailbox(sessionID)
	epoch, ok = mb.BeginCompact(holdCancel)
	if !ok {
		holdCancel()
		return nil, 0, nil, false
	}
	return holdCtx, epoch, holdCancel, true
}

// ReleaseExclusive drops a reservation taken by ReserveExclusive WITHOUT
// running a turn — used on every "cannot proceed" bail-out path so the
// session does not stay stuck reporting busy. Mirrors
// AbandonOwnershipWithHandoff's contract (same function Run's cleanup defer
// uses): any work that raced into the mailbox's submitted/replacement
// queues during the hold (a concurrent submit() or InterruptAndReplace,
// both of which see mbOwned and queue rather than become owner) is handed
// to a fresh detached run rather than silently dropped.
func (s *Component) ReleaseExclusive(sessionID string, epoch uint64, cancel context.CancelFunc) {
	if cancel != nil {
		cancel()
	}
	s.AbandonOwnershipWithHandoff(sessionID, epoch)
}

// ReleaseSessionReservation clears the busy slot claimed by
// TryReserveSession, atomically checking for and returning any call queued
// in the meantime via mailbox.DrainOrRelease (design §3). Before this, the
// old activeRequests.Del(sessionID) was strictly a release with no way to
// observe a concurrent submit that raced into the gap between the caller's
// own final "nothing queued" check and this release running — that gap is
// exactly the P0-3 lost-wakeup window. Any call handed back here (which can
// only happen when a concurrent submit lands between this release and the
// caller's own preceding drain check) is a genuine hasNext case; callers
// that cannot start another turn synchronously (e.g. Run's pre-loop bail-out
// paths) must not discard it silently — see those call sites for how it is
// handled.
//
// epoch must be the era id TryReserveSession (or a prior DrainOrRelease
// call within the same era) returned. See mailbox.DrainOrRelease's doc for
// what a mismatch means.
//
// Not used by runTurn's own end-of-turn drain any more (see
// DrainOrReleaseMerged, round 11 review HIGH-1) since it
// releases nothing but the in-process reservation — callers that also need
// the OS-level session lock released atomically with the mbIdle flip must go
// through DrainOrReleaseMerged instead. Kept as a thin wrapper for direct
// mailbox-level testing and any future caller with no OS lock in play.
func (a *Component) ReleaseSessionReservation(sessionID string, epoch uint64) (agentcall.SessionAgentCall, bool) {
	return a.GetMailbox(sessionID).DrainOrRelease(epoch)
}

// DrainOrReleaseMerged is runTurn's end-of-turn drain, folding in the OS-level
// session lock release (round 11 review, HIGH-1).
//
// Before this, the mailbox flipped to mbIdle — making IsSessionBusy/
// IsBusy/submit(), all same-process, in-memory reads under mb.Mu, observe
// "not busy" — strictly BEFORE lk (the OS-level inter-process session lock)
// was actually released: that only happened much later, once runTurn
// returned, its own deferred wg.Wait() (title generation, up to several
// seconds) finished, control returned to Run's loop, and Run itself decided
// to return, running ITS deferred lk.Release(). A same-process caller that
// saw "not busy" in that window and tried to become the new owner via
// submit() + TryAcquireSessionLock got a spurious SessionLockBusyError from
// its own prior turn — and since tryReserveSession's "someone already owns
// it" branch never re-queues on that error path, the message was silently
// dropped, not just delayed.
//
// lk is the SAME *session.SessionLock Run() acquired once for the whole
// call (nil when a.dataDir == ""), and runCancel is Run's own whole-call
// CancelFunc (design §4 / round 11 review MEDIUM-1): dispatcherCancel must
// keep pointing at something live (runCancel, exactly what tryReserveSession/
// submit() already stores there for the "no live generation yet" window)
// rather than being left nil until the reclaimed turn's own beginGeneration
// call — otherwise a Cancel()/InterruptAndReplace() landing in that narrow
// window would silently no-op (Cancel) or falsely report success while
// cancelling nothing (InterruptAndReplace).
//
// The whole operation is one mailbox.DrainOrReleaseFinal call, with exactly
// FOUR possible outcomes (corrected here — #297 review: an earlier version
// of this doc claimed only three cases and asserted "lk is simply never
// released for [a same-era reclaim] handoff" as the invariant covering
// every hasNext==true return, which #296/P1-C's first draft violated by
// adding a hand-back that returned hasNext==true AFTER lk had already been
// released):
//  1. mb.Replacement (checked first — matching drainAfterCancel's priority,
//     see mailbox_interrupt.go) or mb.Submitted is non-empty at the
//     time of the call, BEFORE any release attempt: pop and return it;
//     state stays mbOwned; lk is NOT touched (still held for the reclaimed
//     turn). The caller's loop runs it as the next turn under the SAME lk.
//  2. Both empty: this is the end-of-turn handoff — proceed to case 3.
//  3. Both mb.Submitted and mb.Replacement are empty: release lk (if non-nil) — now OUTSIDE mb.Mu (#296/
//     P1-C: mb.State == mbReleasing stands in for the mutex so a hung
//     filesystem cannot stall the control plane) — then flip mb.State to
//     mbIdle. No same-process observer can see "not busy" until the OS lock
//     genuinely is gone (mbReleasing reads as busy throughout), closing the
//     HIGH-1 window described above.
//  4. Work (a submit()/interruptAndReplace()) races into mb.Submitted/
//     mb.Replacement WHILE case 3's release() is running, OR a hardStop
//     landed during that window. This is the ONLY case where
//     drainOrReleaseFinal itself CANNOT decide "keep this turn loop running"
//     — by the time it notices, release() has ALREADY run and lk is gone
//     (or its fate unknown, on error/panic), OR hardStop has latched and
//     the process is shutting down. It therefore drains that work out as
//     `orphaned` and — critically — still ends at mbIdle with
//     hasNext==false, exactly like case 3. For the hardStop case, this is
//     a durable enqueue (session_run_queue row) rather than starting a
//     provider turn — see drainOrReleaseFinal's finalize step doc. hasNext==true
//     now means, and only means, "lk is still held, keep the current turn
//     loop going on it" — cases 1 and 2 exclusively. `orphaned` is a
//     DIFFERENT signal: "this work has no lock and no turn loop; someone
//     must start a fresh one for it", handled below exactly like
//     coordinator.startDetachedRun's existing P0-B idle-session contract
//     (mailbox.InterruptAndReplace's own doc: "the caller should instead
//     start a fresh Run() with call directly" — case 4 is that same
//     contract, reached via a different door). Never treat orphaned as a
//     queue the CURRENT lk can serve.
//
// lk is released only when no work is available to run next, avoiding the
// HIGH-1 window where "not busy" appears true while the OS lock is still
// held by a previous turn. This keeps the in-process and inter-process
// busy states in sync.
//
// ONLY safe to call from a live turn loop that will actually run the
// returned call as its next turn (runTurn's own end-of-turn drain). Run's
// cleanup defer, which has no turn loop left to hand a "yes, keep going"
// answer to, uses AbandonOwnershipWithHandoff instead (BLOCKER-2a) — calling THIS
// from there could reclaim the legacy queue into a brand new turn that
// then never runs, AND would release lk from the wrong place (Run's own
// deferred lk.Release() already owns that responsibility on that path).
func (a *Component) DrainOrReleaseMerged(sessionID string, epoch uint64, lk *sessionlock.SessionLock, runCancel context.CancelFunc) (agentcall.SessionAgentCall, bool) {
	var release func() error
	if lk != nil {
		release = lk.Release
	}
	next, hasNext, orphaned, releaseErr := a.GetMailbox(sessionID).DrainOrReleaseFinal(epoch, release)
	if releaseErr != nil {
		slog.Debug("agent.drainOrReleaseMerged: release session lock failed", "session_id", sessionID, "err", releaseErr)
	}
	// Case 4 (see doc above): work raced in during release() and cannot be
	// handed to the current (now lock-less) turn loop. Each orphaned call
	// gets its own independent, detached restart — the SAME mechanism
	// coordinator.startDetachedRun already uses for InterruptAndSend/
	// idle-session interrupt case, since that is
	// exactly what this now is: from orphaned's perspective the session is
	// idle (mbIdle, no lk held) the instant drainOrReleaseFinal returned.
	if err := a.RestartOrphaned(orphaned); err != nil {
		slog.Error("agent.Run: failed to restart orphaned calls during ownership handoff",
			"session_id", sessionID,
			"num_calls", len(orphaned),
			"err", err)
	}
	if !hasNext {
		return agentcall.SessionAgentCall{}, false
	}
	return next, true
}

// AbandonOwnershipWithHandoff releases mailbox ownership and starts detached
// runs for any work left in the mailbox. This is the correct finalizer for
// error paths that exit ownership without a live turn loop, ensuring that
// queued calls are not stranded without a runner.
//
// P2-1 fix: also drains summarizeQueue when the session becomes idle, ensuring
// that pending summarise requests execute even when ownership transitions via
// non-web paths (CLI, detached runs, etc.). Previously, only the web handler's
// tail drained this queue, leaving summarise stranded if the session became idle
// through any other entry point.
//
// P2-5 fix: uses the atomic mb.AbandonOwnershipAndPopSubmitted method instead
// of separately calling mb.AbandonOwnership(epoch) followed by
// mb.PopAllSubmitted(). The two-call sequence had a race window where a new
// owner could submit() (transitioning mbIdle -> mbOwned with a new epoch) and
// then queue() work, which popAllSubmitted would incorrectly hand off to
// RestartOrphanedWithRetry instead of leaving it for the new owner's own drain.
// The atomic version closes this gap by checking the epoch and popping the
// submitted queue in a single critical section.
//
// It must be called with lk (if any) already released — the caller releases
// the OS lock first to avoid the HIGH-1 window where mbIdle becomes true
// while the lock is still held.
func (a *Component) AbandonOwnershipWithHandoff(sessionID string, epoch uint64) {
	mb := a.GetMailbox(sessionID)
	popped := mb.AbandonOwnershipAndPopSubmitted(epoch)
	// Phase 3's by-construction release trigger (sessionAgent.onSessionIdle's
	// doc): this is the single point every Run()/RunWithReservedOwnership/
	// ReleaseExclusive exit funnels through, so it fires regardless of which
	// higher-level caller (coordinator.runInternal, wakeSession's direct
	// agent.Run, manual compaction) reached it. Fired AFTER
	// abandonOwnershipAndPopSubmitted, not before: the callback's own gate
	// (childScopeDrained -> IsSessionBusy) reads the mailbox's CURRENT
	// state, which must already show mbIdle by the time it runs, or a
	// perfectly real release would be misread as "still busy" and deferred.
	// Called unconditionally regardless of epoch match: even a stale call (a
	// later owner already re-claimed the mailbox) is a safe, cheap no-op for
	// the callback -- see its own doc.
	a.Host.OnOwnershipSessionIdle(sessionID)
	if popped != nil {
		// Expected handoff, not a failure: a call (most often a completion
		// Drain) raced into the mailbox while this Run was already exiting.
		// Nothing is lost or duplicated — non-Drain calls are durably
		// enqueued once below (idempotency key, ON CONFLICT), and a Drain is
		// deliberately dropped (doc sec.3.4): the next driver's turn-start
		// pull re-derives whatever it would have reacted to, and the
		// coordinator's recheck pass re-issues a paced Drain.
		slog.Info(
			"agent.Run: calls were pending when ownership was abandoned — handing them to the durable orphan restart path",
			"session_id", sessionID,
			"num_calls", len(popped),
		)
		// Start detached runs for all work left in the mailbox.
		// abandonOwnershipAndPopSubmitted already folded replacement into
		// submitted, cleared current.cancel/dispatcherCancel, and left the
		// mailbox at mbIdle atomically, so the work we have here is exactly
		// what belonged to this era and nothing from a later one.
		//
		// P0-3 fix: check and surface the error from RestartOrphanedWithRetry
		// instead of silently discarding it. The finalizer cannot return
		// the error to the original caller (Run's defer is already unwinding),
		// so we log it at ERROR level with full context to make failures
		// visible to operators.
		if err := a.Host.RestartOrphanedWithRetry(popped); err != nil {
			slog.Error("agent.Run: failed to restart orphaned calls during ownership handoff",
				"session_id", sessionID,
				"num_calls", len(popped),
				"err", err)
		}
	}

	// P2-1 fix: drain summarizeQueue after ownership is released and the session
	// is idle. This ensures that pending summarise requests execute even when the
	// session became idle through a non-web path (CLI, detached runs, etc.).
	// We run this in a detached goroutine with a fresh context.Background() to
	// avoid any dependencies on the current owner's request context.
	if a.HasSummarizeQueue() {
		if opts, queued := a.Host.TakeSummarizeQueue(sessionID); queued {
			go func() {
				if err := a.Host.Summarize(context.Background(), sessionID, opts); err != nil {
					if errors.Is(err, a.Host.SummarizeQueuedError()) {
						// Re-queuing due to ownership contention is expected and self-healing,
						// not an error. Log at debug level to avoid confusing operators.
						slog.Debug("agent: queued summarize re-queued due to ownership contention during ownership transition",
							"session_id", sessionID)
					} else {
						slog.Error("agent: queued summarize failed after ownership transition",
							"session_id", sessionID, "err", err)
					}
				}
			}()
		}
	}
}

// ErrSummarizeQueued remains defined in the agent package; this component
// obtains that identity through Host.SummarizeQueuedError() when checking a
// queued summarize result.

// RestartOrphaned starts one detached goroutine per entry in calls — the
// sessionAgent-level equivalent of coordinator.startDetachedRun (P0-B),
// needed here because drainOrReleaseMerged/drainOrReleaseFinal have no
// access to a *coordinator (agent and coordinator are separate layers;
// coordinator wraps sessionAgent, not the other way around).
//
// Task #340, ROUND 3 migration made this byte-identical to
// RestartOrphanedWithRetry (both now durably enqueue via the run queue
// pump instead of the old direct-retry-loop design that originally
// distinguished them) — kept as a separate name for existing call sites
// and tests rather than a blanket rename, but implemented as a thin alias
// so the actual enqueue logic has exactly one copy. See
// RestartOrphanedWithRetry's doc comment for the full design rationale.
//
// P0-3 fix: now propagates the error instead of silently discarding it.
func (a *Component) RestartOrphaned(calls []agentcall.SessionAgentCall) error {
	return a.Host.RestartOrphanedWithRetry(calls)
}
