// The run-queue row id travels to the coordinator through the execution
// context (R12-H2b §2.4): the pump leases a row and hands only its
// serialized call data across the Coordinator.Run boundary, but a durable
// continuation's rebuild must be able to release the row-keyed
// Continuation holder the enqueue producer took — and that release is
// keyed by the ROW's durable id, which only the pump knows.
package sessionrun

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	session "github.com/PHPCraftdream/rush/internal/session/service"
)

// RunQueuePump is a background goroutine that scans the durable run queue
// for pending or stale-leased entries and attempts to execute them.
//
// It lives independently of any specific request/turn, surviving process
// restarts and ensuring that once a call is enqueued (durable), it will
// eventually be executed by some process.
//
// Design principles (from task #340, P0-2 review):
//   - Independent of request/turn lifecycle (not a child goroutine of Run())
//   - One pump per process (or per dataDir - resolved to "per process" here)
//   - Never acquires the session OS lock itself — it drives execution
//     through Coordinator.Run, which goes through the normal
//     TryAcquireSessionLock path exactly like any other caller (a
//     SessionLockBusyError from ordinary lock contention is handled by
//     executeEntry's NackRunQueueEntryNoAttemptPenalty path, see below —
//     the pump does not pre-check or avoid contention, it just doesn't
//     let contention drain the durable queue).
//   - Respects ErrCallAlreadyAttempted as terminal (no retry)
//   - Graceful shutdown via context cancellation
//
// Pump interval: 3 seconds (fast enough to pick up orphaned work quickly,
// but not so fast as to cause excessive lock contention or DB polling).
const RunQueuePumpInterval = 3 * time.Second

// Orphan outbox drain interval: 15 seconds (fallback path for when main
// queue was temporarily unavailable. Longer than main tick since this is
// for rare recovery scenarios, not normal operation).
const OrphanOutboxDrainInterval = 15 * time.Second

// Lease TTL: 30 seconds. A pump that crashes while holding a lease will
// release it within this window, allowing another pump instance to pick it up.
const RunQueueLeaseTTL = 30 * time.Second

// MaxAttempts: 10 retries before giving up (transient errors only).
// ErrCallAlreadyAttempted-type errors respect terminal_failure flag and
// are removed immediately regardless of attempts count.
const RunQueueMaxAttempts = 10

// MaxConcurrentExecutions: maximum number of executeEntry goroutines that
// can run simultaneously across all sessions. Without this limit, a process
// crash followed by a large backlog would spawn one goroutine per pending
// entry in a single tick, potentially creating hundreds of concurrent
// provider streams, DB connections, and subprocesses — indistinguishable
// from a hang and prone to rate-limit/retry storms.
// 10 is a reasonable default for typical resource constraints: one turn
// can hold ~1-2 HTTP connections (LLM request + tools) plus a few SQLite
// writers, so 10 concurrent turns stay within practical limits for a
// single-process Rush instance. Each session still has its own inFlight
// guard, so multiple entries for the same session never run concurrently
// even if the pool is not full.
const RunQueueMaxConcurrentExecutions = 10

// LeaseWatchdogSafetyMargin: the safety margin before lease expiry at which
// the watchdog cancels execution. This margin accounts for:
//   - Scheduling delays between watchdog timer firing and execCtx cancellation
//   - Time for cancellation to propagate through Coordinator.Run to actual LLM/tool calls
//   - Time for provider/tool code to respect cancellation (in-flight requests may complete)
//
// Production: 5 seconds means we cancel at least 5s before the lease actually expires.
// A separate pump instance therefore cannot legitimately take ownership until at least
// 5s after this executor has stopped, providing a strong bound against double-execution.
// The comment about "bounded to one TTL residual window" (P1-2 original fix) was too
// optimistic: with a fixed 30s DB timeout per renewal, an executor could continue up to
// 40s (TTL + full timeout) after the lease expired. The watchdog closes this gap.
const LeaseWatchdogSafetyMargin = 5 * time.Second

// Coordinator interface is a minimal subset for executing queued calls.
// We use this instead of importing the full agent.Coordinator to avoid
// import cycles (session → agent → session). The real app's AgentCoordinator
// implements this interface.
type Coordinator interface {
	// Run executes a call for the given session using the full call data.
	// Returns the result or an error. Implementations MUST return
	// session.ErrCallQueuedNotExecuted (not a nil error) if the call was merely
	// appended to an already-owned session's in-process queue rather than
	// actually executed by this call — see that error's doc.
	Run(ctx context.Context, call session.SessionAgentCallData) (*any, error)
}

// session.ErrCallQueuedNotExecuted is returned by Coordinator.Run when the target
// session was already owned by a live, in-process turn at the moment of the
// call: the call was appended to that owner's own mailbox queue to be run
// as a later turn, not executed by this call. This is NOT a failure of the
// call and NOT a signal that the current owner is a stale/foreign process —
// it can legitimately be this same pump instance's OWN prior execution of a
// different (or the same, self-raced) entry for that session; see the
// RunQueuePump.inFlight field's doc, which prevents the pump from ever
// causing this itself. What remains, once inFlight closes the self-inflicted
// paths, is a genuinely external live owner (e.g. a web/CLI request running
// concurrently in this same process outside pump control).
//
// executeEntry treats this specially (see there): it must NOT be handled
// like an ordinary success (would Ack/delete a durable row for work that
// has not actually run yet — the queued-mailbox copy is only as durable as
// the owning process staying alive long enough to drain it) and must NOT be
// retried on every tick like an ordinary failure either (mailbox.submit
// unconditionally appends on every call, so nacking-and-retrying every tick
// would append a new duplicate of the same call on every attempt, all of
// which the owner eventually runs when it drains its queue).
//
// Fixed by the fourth @oh review pass over #337-349: an earlier version of
// this doc (and the code) left the entry exactly as leased and untouched,
// relying on RunQueueLeaseTTL's natural expiry (via CleanupExpiredLeases) as
// the only recovery path — but that cleanup unconditionally counts an
// attempt on every recovery, so a session that stayed externally busy for a
// few lease windows would have its accepted, never-actually-failed work
// silently dead-lettered. The entry is instead released immediately via
// NackRunQueueEntryNoAttemptPenalty (never counts an attempt) paired with a
// local RunQueuePump.busyBackoffUntil deadline that stops THIS pump instance
// specifically from re-attempting the same session before a full lease
// window has passed — see that field's doc for the full rationale,
// including why a naive lease-renewal-based backoff was tried first and
// found not to work.

// ErrTurnCommitFailed is returned by executeEntrySync when the turn itself
// succeeded but its terminal commit — the Ack that deletes the row — did
// not. It is a distinct outcome from both "the turn failed" and "the turn
// committed", and conflating it with either is what P0-3 of the 2026-08-18
// release-readiness review found: the ack error was logged and nil returned,
// so callers were told a turn had terminally committed when the row was
// still sitting there leased, waiting to be recovered and run again.
//
// Callers must NOT re-run the provider on seeing this. The side effects of
// the turn already landed; only the bookkeeping is missing. The durable
// queue is at-least-once by construction (see the SEMANTICS note in
// executeEntrySync), so a duplicate execution after lease expiry remains
// possible — this error exists so that possibility is reported rather than
// hidden behind a success.
var ErrTurnCommitFailed = errors.New("run_queue_pump: turn executed but its terminal commit failed")

// ErrRowOutcomeUnconfirmed is returned by DrainSessionNow's re-check (task
// #578/P2-1 of the 2026-08-19 release-readiness review) when a row this
// call previously Nacked for an ordinary retryable failure is found, on
// re-check, to be GONE (deleted) — by a genuinely different process, since
// this call's own admission map already ruled out same-process.
//
// Deliberately conservative, not a confirmed diagnosis: AckRunQueueEntry
// and TerminalFailRunQueueEntry are both a plain `DELETE ... RETURNING id`
// against session_run_queue (see sql/run_queue.sql) — a row that is gone
// could equally be a genuine commit (Ack) or a permanent terminal-fail
// (AlreadyAttempted, or the other process's own RunQueueMaxAttempts
// exhaustion). Nothing in this schema survives to tell the two apart after
// the fact (the terminal_failure COLUMN exists, but no query ever sets it
// to 1 on a surviving row — TerminalFailRunQueueEntry deletes outright,
// exactly like Ack). Reporting (true, nil) for an outcome that MIGHT be a
// permanent loss of accepted work would tell the operator their run
// finished when it may not have — the false-success class task #575
// (commit 638bc777) closed, reopened through this re-check path instead of
// the admission-wait path #575 fixed. ErrRowOutcomeUnconfirmed is the
// conservative resolution of that ambiguity: a false "still might have
// failed" costs the operator an unnecessary retry; a false "succeeded"
// silently loses their work, which is the worse of the two failure modes.
// Distinct from a bare retryable failure (which at least implies another
// attempt may still happen) and from errLeaseLost (which means "someone
// else currently holds it and the outcome is not yet known", not "the row
// is already gone and its outcome cannot be recovered").
var ErrRowOutcomeUnconfirmed = errors.New("run_queue_pump: row is gone after being handled by another process; outcome cannot be confirmed as a success")

// errLeaseLost is returned by executeEntrySync when the entry's lease was
// reassigned to a different owner during the renewal loop (see leaseLost's
// doc there). It carries no outcome for the row itself — the new owner
// writes the eventual Ack/Nack/TerminalFail — callers just need to know
// nothing further can be learned from this particular execution attempt.
var errLeaseLost = errors.New("run_queue_pump: lost lease ownership mid-execution")

// errNoExecutionAttempted is the outcome an admitSession release closure
// must publish when the admitted caller held the session's admission slot
// but never actually called executeEntrySync — e.g. processEntry's
// early-return paths (busy-backoff, worker-pool-full, a lease attempt that
// raced away to another pump instance, an attempts-exhausted terminal-fail,
// or no-coordinator scan mode), and DrainSessionNow's own "nothing pending"
// bottom path and pre-execution failure paths (a failed lease attempt, ctx
// ending before an execution slot was available, or an attempts-exhausted
// terminal-fail it performs directly).
//
// DrainSessionNow's OWN shutdown-in-progress path is NOT one of these
// cases: when p.stopping is observed true after a successful lease (see
// that branch below), it releases with session.ErrCallQueuedNotExecuted, not this
// sentinel — matching processEntry's own stopping-gate behavior, which
// also never reaches this file's early-return paths for that case.
//
// Found by the coordinator's review of task #575 (2026-08-19
// release-readiness review): admitSession's release closure takes an
// outcome error, and a nil outcome is classified by
// classifyBackgroundOutcome as a CLEAN COMMIT — the same nil
// executeEntrySync itself returns on success. Every early-return path in
// processEntry passed nil for "nothing executed" (see the comment that used
// to sit above processEntry's deferred release, which stated this
// requirement correctly while the code did the opposite), which a
// concurrent DrainSessionNow waiting on that admission would then read as
// "a continuation completed here" — reproducing the exact class of false
// success task #575 was written to close, just reached through admission's
// early-return paths instead of executeEntrySync's outcome paths.
//
// classifyBackgroundOutcome maps this sentinel to (drained=false, nil,
// stopNow=false): the waiter learns nothing happened and falls through to
// retrying admission itself, rather than being handed a fabricated outcome
// — exactly the behavior the pre-existing (but previously false) comment on
// processEntry's deferred release already promised.
var errNoExecutionAttempted = errors.New("run_queue_pump: admission was held but no execution was attempted")

// ErrDrainIncomplete is returned by DrainSessionNow when this call stops
// because the session became busy/contended (a genuinely different live
// owner, or a foreign session lock) AFTER at least one earlier row in the
// SAME call already executed and committed cleanly, with no other row in
// the same call left in a failed/unconfirmed state (see rowLedger's own
// doc in run_queue_drain_session.go for why a failed row instead produces
// DrainFailed, not DrainPartial, regardless of what any other row did).
// Task #588/P0-2 of the 2026-08-19 release-readiness follow-up review found
// DrainSessionNow's stopNow branches collapsing this case to
// (drained=true, err=nil) -- indistinguishable from "the whole continuation
// finished" to app_run.go's RunNonInteractive, which converts exactly that
// pair into exit code 0 with a success envelope (see app_run.go's `finish`
// closure). With stacked durable rows, a session lock or mailbox owner can
// legitimately change hands BETWEEN two rows in the same DrainSessionNow
// call -- row A genuinely executes, then row B finds the session busy
// before this call gets to it. Reporting unconditional success in that case
// tells the operator their run finished when a real, still-pending row (B)
// was left completely untouched.
//
// DrainSessionNow's DrainResult is DrainPartial (not DrainComplete) in
// exactly this case, and err is this sentinel, so app_run.go can no longer
// treat this outcome as a clean continuation -- see that file's own
// consumption of DrainSessionNow for how it distinguishes DrainNoWork
// ("genuinely nothing left to drain", err=nil, unaffected by this
// sentinel) from DrainPartial ("some rows ran and all of THOSE committed
// cleanly, but the queue was not fully drained", err=ErrDrainIncomplete)
// from DrainFailed ("at least one row ended in a failure or unconfirmed
// outcome this call cannot vouch for", a DIFFERENT, non-nil err -- see
// rowLedger.verdict, which checks for any surviving failure BEFORE it ever
// considers contention, so DrainFailed always wins over DrainPartial when
// both are true of the same call).
//
// Deliberately NOT returned when nothing has executed yet at the point
// stopNow fires: a session that was busy from the very first row this call
// looked at has nothing more to say than the pre-existing DrainNoWork/nil
// "nothing happened here" contract already covers -- that case is not new
// and every existing caller/test already depends on it staying
// (DrainNoWork, nil).
var (
	ErrDrainIncomplete         = errors.New("run_queue_pump: session became busy/contended after only part of its pending run-queue work was drained")
	ErrDrainFailureUnspecified = errors.New("drain failure recorded without an underlying error")
)

// ErrOutstandingRunQueueEntry is returned by DrainSessionNow's terminal
// "nothing pending" check (task #610, P0 -- the seventh form of this
// contract's recurring defect, and the first reachable under a live,
// non-cancelled ctx) when HasOutstandingRunQueueEntriesForSession finds a
// durable row for the session that this call never leased, Ack'd, Nacked,
// or terminal-failed itself -- most commonly a row leased by a genuinely
// different owner (another process, or another pump instance in this same
// process racing this call) that GetOldestPendingRunQueueEntryForSession's
// pending-only lookup cannot see at all, since it only ever looks at
// status = 'pending'.
//
// Distinct from ErrRowOutcomeUnconfirmed (which means a SPECIFIC row THIS
// call previously touched is now gone, and its fate is ambiguous between
// Ack and terminal-fail) and from errLeaseLost (which means THIS call's own
// execution lost a lease it once held mid-turn): this sentinel means a row
// this call never held at all is still outstanding, full stop -- there is
// no "last known local outcome" for it to fall back on, because this call
// never observed one.
//
// Deliberately conservative in the same direction as both of those: a false
// "still might be outstanding" costs the operator an unnecessary retry; a
// false DrainComplete over a row whose actual fate is unknown silently
// tells them their run finished when durable, unconfirmed work may still be
// sitting in the queue -- exactly the false-success class task #575 (commit
// 638bc777) first closed, reopened here through a seventh, previously
// unreachable-under-live-ctx path.
var ErrOutstandingRunQueueEntry = errors.New("run_queue_pump: session still has an outstanding run-queue entry this call never resolved")

// ErrOutstandingCheckUnconfirmed is returned by DrainSessionNow's terminal
// "nothing pending" check (task #610's own review follow-up, P0 -- the
// eighth form of this contract's recurring defect) when the
// HasOutstandingRunQueueEntriesForSession call ITSELF fails -- e.g. a
// SELECT EXISTS query returning SQLITE_BUSY under exactly the contention a
// genuinely different live owner holding a row for this session would
// produce.
//
// Deliberately a DISTINCT meaning from ErrOutstandingRunQueueEntry, not a
// shared one: ErrOutstandingRunQueueEntry means "the question was asked and
// answered yes, a row is outstanding". This sentinel means "the question
// was never answered at all". Conflating the two would let a caller that
// matches on ErrOutstandingRunQueueEntry specifically (to distinguish a
// confirmed outstanding row from every other DrainFailed cause) silently
// misread "unknown" as "confirmed outstanding", which is a smaller but
// real version of the same false-precision mistake this whole file exists
// to avoid.
//
// Critically, this is NOT the same shape as the pre-existing lastRowID
// re-check's "degrade to last known local outcome" pattern a few dozen
// lines above (the recheckErr != nil case): that re-check is asking about
// a SPECIFIC row THIS call itself leased and already has a ledger entry
// for -- degrading to "report what we already knew" is sound there because
// there IS a last known outcome to fall back on. Here there is no such
// thing: this call never touched the row(s) HasOutstandingRunQueueEntriesForSession
// would have found, so it has no prior local knowledge to degrade to, and
// silently falling through to ledger.verdict(false) with a ledger that
// holds nothing but an earlier row's clean success reproduces the exact
// false-DrainComplete defect task #610 exists to close, just through the
// confirmation query's OWN failure path instead of its query result. "I
// could not confirm the queue is empty" and "the queue is empty" are not
// the same claim, and reporting the former as if it were the latter is
// wrong regardless of why the confirmation attempt failed.
//
// Wraps the underlying DB error via %w (in addition to sessionID) so a
// caller can distinguish this from ErrOutstandingRunQueueEntry via
// errors.Is while still recovering the root cause from the error chain.
var ErrOutstandingCheckUnconfirmed = errors.New("run_queue_pump: could not confirm whether the session's run queue is fully drained")

// RunQueuePumpConfig configures a RunQueuePump instance.
type RunQueuePumpConfig struct {
	// Sessions is the session service for enqueue/lease/ack operations.
	Sessions session.Service

	// Coordinator is the agent coordinator that will execute leased calls.
	// Set to nil for pump instances that only scan/cleanup (no execution).
	Coordinator Coordinator

	// ScanHook, when set, runs INSIDE every pump tick — after the
	// expired-lease cleanup, BEFORE the pending-entries scan/admission —
	// and on every coalesced Kick's tick. This is the dispatcher's
	// piggyback on the pump's periodic scan (branch 5 of
	// docs/plans/2026-12-26-web-server-queue-plan.md §2.2):
	// the hook reconciles and promotes web queue ready prefixes; their
	// pump rows are picked up by the NEXT tick's own scan. The hook shares
	// the pump scan's deadline-bound context. nil = no hook (the channel
	// and Kick are inert). The hook is the ONLY producer-side extension
	// point: there is deliberately no second ticker or scheduler.
	ScanHook func(ctx context.Context)

	// PumpInstanceID is a unique identifier for this pump instance (used for leased_by).
	// Defaults to a generated UUID if empty.
	PumpInstanceID string

	// TestTick is a test seam for overriding the pump interval.
	// nil = use production RunQueuePumpInterval.
	TestTick func() time.Duration

	// TestStopGrace is a test seam for overriding Stop's 5s grace window, so a
	// test of the bounded-shutdown contract does not measure wall-clock
	// jitter against the production constant. nil = production 5s.
	TestStopGrace func() time.Duration

	// TestLeaseTTL is a test seam for overriding RunQueueLeaseTTL. 0 = use
	// the production constant. RunQueueLeaseTTL (30s) is not itself
	// test-overridable, which made the lease-renewal-during-a-long-turn
	// scenario (see executeEntry's renewal loop) impossible to exercise
	// deterministically and quickly — a real test would need to block a
	// fake Coordinator.Run call for 30+ real seconds to observe the race
	// this seam exists to close. Found needed by the fourth @oh review
	// pass over #337-349, which noted the existing tests could not
	// exercise post-expiry behavior at all.
	TestLeaseTTL time.Duration

	// TestClock is a test seam replacing the real clock for every time read
	// and ticker in the pump's lease logic (tick cadence, CleanupExpiredLeases'
	// cutoff, renewal, watchdog, busy-backoff). nil = real clock (production
	// default). Two real-clock dependencies remain: the session service
	// stamps a fresh lease with time.Now(), and each renewal's DB timeout is
	// a real timer sized from clock time (so a fake-clock test uses a TTL
	// large enough that it can never expire in real time).
	TestClock PumpClock

	// TestMaxConcurrentExecutions is a test seam for overriding
	// RunQueueMaxConcurrentExecutions. 0 = use the production constant.
	// Allows regression tests to force an artificially small pool size
	// to verify the bounded-concurrency guarantee holds even under
	// extreme backlog pressure.
	TestMaxConcurrentExecutions int

	// TestDBWriteTimeout is a test seam for overriding the 30s budget
	// newDBCtx() gives each individual outcome/renewal DB write in
	// executeEntry. 0 = use the production 30s. Added to deterministically
	// and quickly reproduce a real regression found in the closing review
	// of the release-readiness round: a single dbCtx created once at
	// executeEntry's entry, before Coordinator.Run, was reused for the
	// post-Run outcome write too — so any turn longer than 30s hit an
	// already-expired context on its Ack/Nack/TerminalFail call. Without
	// this seam, exercising that bug needs a real Coordinator.Run call that
	// blocks for 30+ real seconds.
	TestDBWriteTimeout time.Duration

	// TestLeaseWatchdogSafetyMargin is a test seam for overriding
	// LeaseWatchdogSafetyMargin. 0 = use the production 5s. Allows tests
	// to verify the watchdog fires at the right time even with very short
	// TTLs (where a fixed 5s margin would be longer than the TTL itself).
	TestLeaseWatchdogSafetyMargin time.Duration

	// TestDrainTick is a test seam for overriding the orphan outbox drain interval.
	// nil = use production OrphanOutboxDrainInterval.
	TestDrainTick func() time.Duration

	// TestAfterAdmissionRefusal is a test seam invoked by DrainSessionNow
	// exactly once per loop iteration in which admitSession refuses
	// admission — called with the sessionID, AFTER admitSession has
	// returned but BEFORE the wait on otherEntry.done begins. nil = no-op
	// (production default).
	//
	// Exists to deterministically provoke the ABA race task #587/P0-1
	// closed: a test can use this hook to release the entry that caused
	// the refusal and admit a REPLACEMENT entry for the same session
	// before DrainSessionNow proceeds to wait, proving DrainSessionNow
	// still waits on (and reports the outcome of) the ORIGINAL entry it
	// was atomically handed, not whatever now happens to occupy
	// p.inFlight[sessionID]. Without this hook, provoking that exact
	// interleaving would require a wall-clock sleep sized to guess when
	// DrainSessionNow is "between" the refusal and the wait — inherently
	// racy and either flaky or too slow to run routinely.
	TestAfterAdmissionRefusal func(sessionID string)

	// TestOnWatchdogDeadlineStored is a test seam invoked by
	// executeEntrySync's renewal loop synchronously, immediately after each
	// successful RenewRunQueueLease call stores a new value into its
	// internal watchdogDeadlineAtomic (see that variable's own doc in
	// run_queue_entry_exec.go for the full history). nil = no-op
	// (production default).
	//
	// It reports THREE independent values from the exact same renewal tick:
	//   - stored: what was actually placed in watchdogDeadlineAtomic
	//     (production: trueNewExpiresAt, the sub-second-precision,
	//     pre-rounding deadline).
	//   - trueDeadline: the sub-second-precision intended deadline computed
	//     from time.Now().Add(TTL) BEFORE the DB round-trip — the value the
	//     watchdog SHOULD be anchored to.
	//   - roundedDeadline: session.CeilUnixSeconds(trueDeadline) — the whole-second,
	//     ceiling-rounded value actually persisted to the DB column. This is
	//     the value task #604 found being mistakenly re-used to seed the
	//     watchdog atomic, silently donating up to ~1s of the safety margin
	//     to the executor (see run_queue_entry_exec.go's watchdogDeadlineAtomic
	//     doc for the measured 97ms-930ms magnitude on real hardware).
	//
	// Exists (task #611) to let a test assert the "gift" — the gap between
	// what got stored and the true deadline — as a direct value comparison
	// (stored == trueDeadline, stored != roundedDeadline whenever rounding
	// actually changed anything) instead of inferring it from a broad
	// wall-clock elapsed-time window. A window wide enough to absorb normal
	// scheduling jitter is also wide enough to absorb the ~1s regression
	// this hook exists to catch, which is exactly how the #604 regression
	// escaped TestP1_1_WatchdogCancelsAtTTLMinusMargin's own 6-9s bounds.
	TestOnWatchdogDeadlineStored func(stored, trueDeadline, roundedDeadline time.Time)

	// TestOnCancelCause is a test seam invoked once by executeEntrySync,
	// synchronously, right after both the renewal and watchdog goroutines
	// have fully joined (i.e. after their outcome, if any, is final and
	// stable to read). nil = no-op (production default).
	//
	// Reports which of the two independent cancellation mechanisms —
	// deadline-based watchdog, or the renewal loop's own `!ok` branch —
	// actually cancelled this execution, or cancelCauseNone if neither did.
	// See cancelCause's own doc in run_queue_entry_exec.go for why this
	// matters (task #611): the two mechanisms produce an identical
	// externally-visible effect (execCtx cancelled, outcome write skipped),
	// so a test that only observes that effect cannot prove the `!ok`
	// branch — the one P1-2 was actually written for — is what performed
	// the cancellation, rather than the watchdog racing ahead of it for an
	// unrelated reason (e.g. a short TestLeaseTTL).
	TestOnCancelCause func(cause cancelCause)
}

// leaseTTL returns the effective lease TTL for this pump instance —
// cfg.TestLeaseTTL if set, otherwise the production RunQueueLeaseTTL.
func (p *RunQueuePump) leaseTTL() time.Duration {
	if p.cfg.TestLeaseTTL > 0 {
		return p.cfg.TestLeaseTTL
	}
	return RunQueueLeaseTTL
}

// maxConcurrentExecutions returns the effective maximum concurrent
// executions for this pump instance — cfg.TestMaxConcurrentExecutions
// if non-zero, otherwise the production RunQueueMaxConcurrentExecutions.
func (p *RunQueuePump) maxConcurrentExecutions() int {
	if p.cfg.TestMaxConcurrentExecutions > 0 {
		return p.cfg.TestMaxConcurrentExecutions
	}
	return RunQueueMaxConcurrentExecutions
}

// dbWriteTimeout returns the effective per-write DB context budget —
// cfg.TestDBWriteTimeout if set, otherwise the production 30 seconds.
func (p *RunQueuePump) dbWriteTimeout() time.Duration {
	if p.cfg.TestDBWriteTimeout > 0 {
		return p.cfg.TestDBWriteTimeout
	}
	return 30 * time.Second
}

// leaseWatchdogSafetyMargin returns the effective safety margin for the
// lease watchdog — cfg.TestLeaseWatchdogSafetyMargin if set, otherwise
// the production LeaseWatchdogSafetyMargin (5s).
//
// The effective margin is clamped to at most TTL/2 to prevent the watchdog
// from firing immediately in test configs where the margin would be larger
// than the TTL itself.
func (p *RunQueuePump) leaseWatchdogSafetyMargin() time.Duration {
	margin := LeaseWatchdogSafetyMargin
	if p.cfg.TestLeaseWatchdogSafetyMargin > 0 {
		margin = p.cfg.TestLeaseWatchdogSafetyMargin
	}
	// Clamp margin to at most TTL/2 to prevent immediate firing
	ttl := p.leaseTTL()
	if margin > ttl/2 {
		margin = ttl / 2
	}
	return margin
}

// RunQueuePump is a background pump for the durable run queue.
type RunQueuePump struct {
	cfg     RunQueuePumpConfig
	ctx     context.Context
	cancel  context.CancelFunc
	wg      sync.WaitGroup
	started bool
	startMu sync.Mutex

	// queueKick coalesces Kick requests into one extra scan: capacity 1
	// collapses a burst of admission kicks into a single hook run. Built
	// only when cfg.ScanHook != nil; a nil channel makes the run loop's
	// kick case never fire (nil channel receive blocks forever, which is
	// exactly the inert semantics wanted).
	queueKick chan struct{}

	// workerWg tracks all executeEntry goroutines, ensuring Stop() waits
	// for them to finish before returning. Critical for P0-3: without this,
	// Stop() can return while workers are still writing Ack/Nack/TerminalFail
	// to the database, causing rows to remain leased/pending after restart.
	// Pattern documented for reuse in P0-4 (agent.Summarize) and P1-1.
	workerWg sync.WaitGroup

	// admitMu/stopping form the admission gate that closes a real "Add
	// concurrently with Wait" race an earlier version of this fix
	// introduced: processEntry checked p.ctx.Err() and then called
	// workerWg.Add(1) as two separate, unsynchronized steps. Between the
	// check and the Add, Stop() could cancel p.ctx and start its
	// workerWg.Wait() goroutine while the counter was still 0 — Wait()
	// could then return (nothing to wait for) and Stop() could report
	// "stopped gracefully" a moment before the Add(1) actually landed,
	// which either panics ("Add called concurrently with Wait", per the
	// sync.WaitGroup contract: "calls with a positive delta that start
	// when the counter is zero must happen before a Wait") or, if it
	// doesn't panic, lets a brand-new worker start after Stop() has
	// already told the caller (App.Shutdown) it is safe to close the DB —
	// reintroducing the exact class of bug P0-3 exists to close, just one
	// level down.
	//
	// The fix: stopping is only ever flipped false->true, and every read
	// (processEntry) and the one write (Stop) happen under admitMu. So
	// either processEntry's critical section runs entirely before Stop's
	// (stopping was still false: Add(1) is guaranteed to complete, and
	// complete-before, Stop's subsequent cancel()+Wait()-spawn), or it
	// runs entirely after (stopping is already true: processEntry bails
	// out and never calls Add at all). There is no interleaving left where
	// Add and Wait can race.
	admitMu  sync.Mutex
	stopping bool

	// inFlight tracks session IDs with an executeEntry goroutine currently
	// running, guarded by inFlightMu. Found by the third @oh review pass
	// over #337-349 (in-range for #340's original design): Coordinator.Run
	// returns (nil, nil) when the target session is already owned
	// in-process — the call was merely appended to the current owner's
	// mailbox queue (mailbox.submit), not actually executed. executeEntry
	// treated err == nil as unconditional success and Acked (deleted) the
	// durable row regardless, so a second concurrent dispatch for the same
	// session could delete a row whose only remaining copy of the work now
	// lives purely in an in-memory mailbox queue — lost for good if that
	// process crashes before draining it, or silently re-run as a
	// duplicate turn once it does drain.
	//
	// This is reachable two ways:
	//   1. Same-tick, no lease-expiry involved: tick() leases and dispatches
	//      entries one at a time in a single pass, so two distinct
	//      durably-queued entries for the same session — e.g. two calls
	//      queued while a process was down — could be leased and
	//      `go executeEntry`-dispatched back to back within the same tick,
	//      before either had run long enough to matter.
	//   2. Sequential, via lease expiry: RunQueueLeaseTTL (30s) is far
	//      shorter than a real LLM turn can take. Without the lease-renewal
	//      loop in executeEntry (added in the fourth @oh review pass, see
	//      that function's own doc), CleanupExpiredLeases could return an
	//      entry to pending while the goroutine executing it was still
	//      genuinely running, and the next tick would then lease and
	//      dispatch a SECOND, sequential (not concurrent) goroutine for the
	//      same session.
	//
	// inFlight closes path 1 at the source: processEntry refuses to lease
	// a pending entry whose session already has an executeEntry goroutine
	// running FROM THIS PUMP INSTANCE, so this pump can never concurrently
	// dispatch two entries for the same session. It does NOT, by itself,
	// close path 2 — an inFlight session that loses its lease to
	// CleanupExpiredLeases still shows as busy in this map (the goroutine
	// is still running), so a same-tick duplicate is still prevented, but
	// nothing stopped the durable row from flipping to pending underneath
	// it and being picked up by a LATER tick once execution (wrongly)
	// looked done to a stale reader. Path 2 is closed by executeEntry's
	// lease-renewal loop keeping the row genuinely 'leased' for the whole
	// duration of a long turn, not by inFlight. See executeEntry's own
	// Run()-result handling for the narrower residual case neither
	// mechanism covers: a genuinely external, non-pump owner (e.g. a live
	// user-facing process) holding the session when the pump attempts it.
	//
	// ONLY admitSession may write this map. It used to be read and written
	// directly from both dispatch paths, and the two disagreed about what
	// the marker meant (P1-1 of the 2026-08-18 release-readiness review):
	// processEntry checked-then-marked around a lease, which is safe only
	// because tick() is single-threaded, while DrainSessionNow leased FIRST
	// and then assigned the same key unconditionally. Two executions for one
	// session could therefore both believe one boolean represented them, and
	// whichever finished first deleted it — leaving the other running while
	// the session looked free to the next tick or drain. See admitSession.
	inFlight   map[string]*admissionEntry
	inFlightMu sync.Mutex

	// busyBackoffUntil tracks, per session ID, a local deadline before
	// which this pump instance will not attempt to lease a pending entry
	// for that session again — guarded by busyBackoffMu. Used exclusively
	// for the session.ErrCallQueuedNotExecuted outcome (see executeEntry): an
	// EARLIER fix tried achieving backoff purely via RenewRunQueueLease,
	// but that call happens almost instantly after the original lease was
	// taken (Coordinator.Run returns near-immediately for this outcome),
	// so it barely extends lease_expires_at beyond what leasing already
	// set — CleanupExpiredLeases still reaped the row (and incremented
	// attempts) after essentially one ordinary TTL window, no different
	// from doing nothing. Confirmed by a failing test before this design
	// was adopted: attempts still reached RunQueueMaxAttempts in the
	// expected ~10 TTL windows, not the "far more than 10" the fix was
	// supposed to guarantee.
	//
	// This map is the actual fix: on session.ErrCallQueuedNotExecuted, the entry
	// is immediately released via NackRunQueueEntryNoAttemptPenalty
	// (status flips straight to 'pending', attempts untouched — cleanup
	// never even sees a 'leased' row to charge an attempt against), and
	// this pump additionally records a LOCAL backoff deadline so its own
	// processEntry does not immediately re-lease and re-dispatch the same
	// entry into the same busy owner's mailbox on the very next tick
	// (mailbox.submit has no dedup — a tight retry loop would append a
	// new duplicate call on every attempt). A DIFFERENT pump instance (a
	// separate process) is free to attempt the row immediately — its
	// in-process mailbox ownership is independent of this one's, so there
	// is no reason to block it just because this process happens to be
	// busy.
	busyBackoffUntil map[string]time.Time
	busyBackoffMu    sync.Mutex

	// execSem is a bounded semaphore that limits total concurrent
	// executeEntry goroutines across all sessions. Unlike inFlight
	// (which is per-session), this prevents unbounded fan-out after
	// a process crash with a large backlog — without it, a single
	// tick would spawn one goroutine per pending entry, potentially
	// creating hundreds of concurrent provider streams, DB connections,
	// and subprocesses. P1-4 fix (docs/reviews/2026-08-11).
	execSem chan struct{}

	// Test seam for waiting for a tick in tests
	tickCh chan struct{}
}

// NewRunQueuePump creates a new RunQueuePump instance.
func NewRunQueuePump(cfg RunQueuePumpConfig) *RunQueuePump {
	if cfg.PumpInstanceID == "" {
		cfg.PumpInstanceID = fmt.Sprintf("pump-%d", time.Now().UnixNano())
	}
	ctx, cancel := context.WithCancel(context.Background())
	p := &RunQueuePump{
		cfg:              cfg,
		ctx:              ctx,
		cancel:           cancel,
		inFlight:         make(map[string]*admissionEntry),
		busyBackoffUntil: make(map[string]time.Time),
		tickCh:           make(chan struct{}, 1),
	}
	// execSem must be initialized after p is constructed, so maxConcurrentExecutions() works
	p.execSem = make(chan struct{}, p.maxConcurrentExecutions())
	if cfg.ScanHook != nil {
		p.queueKick = make(chan struct{}, 1)
	}
	return p
}

// Kick requests one coalesced extra scan: the buffered channel collapses
// concurrent admission kicks (branch 5 WS handlers, plan 2.2) into a single
// ScanHook run on the pump's own loop — there is no second goroutine, ticker
// or scheduler. Inert before Start and after Stop (the loop is gone; the
// buffered send is simply dropped by later kicks), and inert without a
// ScanHook.

// Time source for the run-queue pump's lease logic.

// PumpClock is the time source the pump's lease, renewal, watchdog, expiry
// and busy-backoff logic reads. Production always uses the real clock
// (RunQueuePumpConfig.TestClock == nil); a test injects a fake to advance
// across many TTL windows without any wall-clock scheduling dependence.
type PumpClock interface {
	Now() time.Time
	NewTicker(d time.Duration) PumpTicker
}

// PumpTicker is the subset of *time.Ticker the pump uses.
type PumpTicker interface {
	C() <-chan time.Time
	Stop()
}

type realPumpClock struct{}

func (realPumpClock) Now() time.Time { return time.Now() }

func (realPumpClock) NewTicker(d time.Duration) PumpTicker {
	return realPumpTicker{t: time.NewTicker(d)}
}

type realPumpTicker struct{ t *time.Ticker }

func (r realPumpTicker) C() <-chan time.Time { return r.t.C }
func (r realPumpTicker) Stop()               { r.t.Stop() }

// clock returns the injected clock, or the real one.
func (p *RunQueuePump) clock() PumpClock {
	if p.cfg.TestClock != nil {
		return p.cfg.TestClock
	}
	return realPumpClock{}
}

// now reads the pump's clock.
func (p *RunQueuePump) now() time.Time { return p.clock().Now() }

// runQueueRowIDContextKey carries the leased run-queue entry's id.
type runQueueRowIDContextKey struct{}

// WithRunQueueRowID stamps the leased row's durable id onto the
// execution context the pump hands to Coordinator.Run.
func WithRunQueueRowID(ctx context.Context, rowID string) context.Context {
	return context.WithValue(ctx, runQueueRowIDContextKey{}, rowID)
}

// RunQueueRowIDFrom returns the leased row id the pump stamped (or "" for
// callers outside the pump path — a rebuild that cannot know the row id
// simply skips the row-keyed holder release, which is safe when absent).
func RunQueueRowIDFrom(ctx context.Context) string {
	id, _ := ctx.Value(runQueueRowIDContextKey{}).(string)
	return id
}

// LiveRunQueueDispatchesForTest reports the number of worker slots currently
// held by dispatched run-queue workers. Tests must first observe Stop's
// false barrier; this count supplements that barrier and is not itself a join.
func (p *RunQueuePump) LiveRunQueueDispatchesForTest() int {
	return len(p.execSem)
}
