// Package queuewire is the branch-5 app-side wiring of the web server queue
// (docs/plans/2026-12-26-web-server-queue-plan.md): it lives beside app.New
// (which must not grow) and owns the adapter seams the plan gives this
// branch — the dispatcher's piggyback on the real pump's scan (§2.2, no
// second ticker or scheduler), the workspace scoping of §2.2/§4.6, valid
// SessionAgentCallData for the promoted pump rows, the plan-3.2 startup
// reconciliation run BEFORE the wire capability is gated on, and the
// Phase E boundary (Materialize + BeginExecution at the owned pre-provider
// boundary) plus outcome settling independent of the generic pump ack.
// There is deliberately no package-level mutable state: the wired set is
// returned to the App, which exposes the per-app gate (App.QueueWired /
// App.QueueKick), and the per-session tree residency check (App.QueueSessionTreeResident).
package queuewire

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/PHPCraftdream/rush/internal/agent"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/contract/agentcall"
	"github.com/PHPCraftdream/rush/internal/session/run/queueplan"
	runq "github.com/PHPCraftdream/rush/internal/session/run/sessionrun"
	coresession "github.com/PHPCraftdream/rush/internal/session/service"
	"github.com/PHPCraftdream/rush/internal/store/db"
	"github.com/PHPCraftdream/rush/internal/store/message"
)

// WebRowPrefix marks pump rows this package's dispatcher promoted from web
// queue executions (queueplan's executionIDPrefix, mirrored here so the
// adapter can recognize a web row without touching executor internals).
// A web-prefixed row on an App without the wiring FAILS CLOSED.
const WebRowPrefix = "wqe_"

// Params is everything the wiring needs from the App, passed in (never
// imported) so this package stays below app in the layer order.
type Params struct {
	Sessions coresession.Service
	// Coord reads the agent coordinator lazily on every pump Run (P0-1
	// defense-in-depth: the pump is built only after the coordinator is
	// assigned, but the lazy read keeps the adapter order-safe).
	Coord func() agent.Coordinator
	// Finalize is the app's marked-finalization-queue hook, run by the
	// adapter before any rebuild (moved with the adapter from app.go).
	Finalize func(context.Context, agent.Coordinator, coresession.SessionAgentCallData) (bool, *any, error)
	// Messages serves the Phase E transcript inserts; DataDir authors the
	// deterministic attachment paths (plan §4.2); Handles routes a
	// session's own database handle (shared store or per-tree);
	// TreeResident is the app's routing seam (routed.Service.TreeResident):
	// only SHARED-store sessions are runtime-reconciled/promoted by the
	// scan hook, and a web row for a tree-resident session FAILS CLOSED at
	// the adapter (an old durable web row in a tree database was never
	// admitted by this wiring).
	Messages      message.Service
	DataDir       func() string
	Handles       queueplan.HandlesFunc
	TreeResident  func(ctx context.Context, sessionID string) bool
	WorkspaceRoot string
	Home          bool
}

// Wired is one App's queue wiring: the executor, the dispatcher and the
// pump that drives it. The App exposes its gate and kick via accessors.
type Wired struct {
	Pump *runq.RunQueuePump

	sessions      coresession.Service
	workspaceRoot string
	home          bool
	handles       queueplan.HandlesFunc
	treeResident  func(ctx context.Context, sessionID string) bool
	executor      *queueplan.Executor
	dispatcher    *queueplan.Dispatcher
	// tokens is the branch-6 plan-2.3a RAM token registry (boot-scoped,
	// rebuilt empty on every boot; boot id = the pump instance id).
	tokens *queueplan.TokenRegistry
	// agentFor resolves the SessionAgent owning one session's mailbox
	// (branch-6 bridge; derived from the app's lazy coordinator read).
	agentFor func(sessionID string) agentcall.SessionAgent
	kick     func()
	// dataDir locates the session locks the inject reconciliation reads.
	dataDir func() string
	// reconciled turns true only after the plan-3.2 startup pass has run;
	// the scan hook refuses to promote before it (reconcile precedes any
	// runtime promotion). gateOpen carries its result.
	reconciled bool
	// gateOpen is the plan-3.2 "reconcile before enabling" result: the
	// wire capability (App.QueueWired) stays CLOSED when
	// the startup reconciliation could not complete — drain via the
	// dispatcher and the pump still run (already-admitted work is never
	// stranded), but nothing new is admitted against an unreconciled
	// state. Next process boot re-runs the pass.
	gateOpen bool
}

// GateOpen reports whether the startup reconciliation completed cleanly
// (the "reconcile before enabling" result feeding the per-app wire gate).
func (w *Wired) GateOpen() bool { return w != nil && w.gateOpen }

// Wire reconciles first (plan §3.2: reconcile before enabling), builds the
// dispatcher with its valid call data and workspace scope, registers it as
// the pump's scan hook, and returns the pump UNSTARTED. The caller starts
// it after wiring the App's fields; kick registration happens here, before
// any Start.
func Wire(p Params) *Wired {
	w := &Wired{
		sessions:      p.Sessions,
		workspaceRoot: p.WorkspaceRoot,
		home:          p.Home,
		handles:       p.Handles,
		treeResident:  p.TreeResident,
	}
	store := queueplan.NewStore(queueplan.DefaultQuota())
	instance := "pump-" + uuid.NewString()
	w.tokens = queueplan.NewTokenRegistry(instance)
	w.dataDir = p.DataDir
	w.agentFor = agentForFromCoordinator(p.Coord)
	w.executor = queueplan.NewExecutor(store, p.Handles, p.Messages, p.DataDir,
		queueplan.WithPumpInstance(instance))
	w.dispatcher = queueplan.NewDispatcher(store, p.Handles, w.callData, nil,
		queueplan.WithOwns(w.Owns))

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	w.gateOpen = w.reconcile(ctx)
	// Reconcile strictly precedes runtime promotion: the pump is built
	// (and started by the caller) only after this returns, and ScanHook
	// refuses to promote before reconciled is set.
	w.reconciled = true

	w.Pump = runq.NewRunQueuePump(runq.RunQueuePumpConfig{
		Sessions:       p.Sessions,
		Coordinator:    NewAdapter(p.Coord, p.Finalize, w),
		PumpInstanceID: instance,
		ScanHook:       w.ScanHook,
	})
	w.kick = w.Pump.Kick
	return w
}

// Adapter wraps agent.Coordinator to satisfy runq.Coordinator (moved from
// app.go, which must not grow). The coordinator is read lazily on every
// Run — defense-in-depth for the P0-1 ordering fix (the pump is built
// only after App.New's InitCoderAgent has assigned the coordinator).
// wired may be nil: a web-prefixed row on an unwired adapter FAILS CLOSED
// (plan §2.2), and no outcome is settled without the wiring.
type Adapter struct {
	coord    func() agent.Coordinator
	finalize func(context.Context, agent.Coordinator, coresession.SessionAgentCallData) (bool, *any, error)
	wired    *Wired
}

// NewAdapter builds the pump's coordinator adapter over a lazy coordinator
// read, the app's marked-finalization hook and this package's wiring.
func NewAdapter(coord func() agent.Coordinator,
	finalize func(context.Context, agent.Coordinator, coresession.SessionAgentCallData) (bool, *any, error),
	wired *Wired,
) *Adapter {
	return &Adapter{coord: coord, finalize: finalize, wired: wired}
}

// Run executes one durable queue row: finalization-marked rows first, then
// the rebuilt call (the pump stamps the leased row's durable id onto the
// context, R12-H2b §2.4) with the Phase E boundary attached for web rows,
// and settles the persisted execution outcome independent of the pump ack.
func (a *Adapter) Run(ctx context.Context, callData coresession.SessionAgentCallData) (*any, error) {
	coord := a.coord()
	if coord == nil {
		return nil, errors.New("app: coordinator not ready yet")
	}
	if handled, result, err := a.finalize(ctx, coord, callData); handled {
		return result, err
	}
	call, err := coord.RebuildSessionAgentCall(ctx, runq.RunQueueRowIDFrom(ctx), callData)
	if err != nil {
		return nil, fmt.Errorf("failed to rebuild session agent call: %w", err)
	}
	if rowID := runq.RunQueueRowIDFrom(ctx); strings.HasPrefix(rowID, WebRowPrefix) {
		if err := a.wired.Begin(ctx, &call, rowID); err != nil {
			return nil, err
		}
	}
	result, err := coord.RunSessionAgentCall(ctx, call)
	if result == nil && err == nil {
		// The call was queued into an already-owned session's mailbox, not
		// executed here: the pump must not ack durable work that has not
		// actually run (coresession.ErrCallQueuedNotExecuted).
		return nil, coresession.ErrCallQueuedNotExecuted
	}
	// The outcome settles via call.WebExecutionDone exactly once per marked
	// execution (set in Wired.Begin) — no aggregate settle here: a
	// superseded/queued continuation must not double-report.
	var anyResult any
	if result != nil {
		anyResult = result
	}
	return &anyResult, err
}

// Kick requests one coalesced dispatcher scan (the plan-2.2 admission
// kick): the pump's own loop runs the hook plus its pending-entries scan.
func (w *Wired) Kick() {
	if w != nil && w.kick != nil {
		w.kick()
	}
}

// Owns adapts the plan §2.2/§4.6 workspace predicate: the same
// coresession.Owns decision the run paths make. A session whose row cannot
// be read is not owned — never dispatchable.
func (w *Wired) Owns(ctx context.Context, sessionID string) bool {
	sess, err := w.sessions.Get(ctx, sessionID)
	if err != nil {
		return false
	}
	return coresession.Owns(sess.WorkspaceRoot, w.workspaceRoot, w.home)
}

// ScanHook is the dispatcher's piggyback on the pump's periodic scan: one
// pass over this process's sessions, promoting each OWNED session's ready
// prefix. Failures are logged and skipped, never fatal, and the scan never
// touches another checkout's queue rows (WS-1 scope).
func (w *Wired) ScanHook(ctx context.Context) {
	if !w.reconciled {
		// Plan §3.2: no promotion before the startup pass ran.
		return
	}
	sessions, err := w.sessions.ListAll(ctx)
	if err != nil {
		slog.Warn("Web queue session scan failed", "error", err)
	}
	for _, sess := range sessions {
		if ctx.Err() != nil {
			return
		}
		if !coresession.Owns(sess.WorkspaceRoot, w.workspaceRoot, w.home) {
			continue
		}
		// Non-shared sessions are filtered: tree-resident sessions are not
		// runtime-reconciled or promoted by this scan (their queue rows,
		// if any, belong to a per-tree database this wiring never admits
		// into; see Begin's fail-closed mirror).
		if w.treeResident != nil && w.treeResident(ctx, sess.ID) {
			continue
		}
		// Runtime reconcile before EVERY promotion (plan §3.2): settle
		// executing groups from their persisted outcome, unfreeze lease-lost
		// pre-marker groups (expired leases included — Reconcile reads the
		// live lease itself, so the pump's legacy expiry cleanup never has
		// to run first for web rows). A failed reconcile skips the
		// promotion; the next scan retries it.
		if _, err := w.executor.Reconcile(ctx, sess.ID); err != nil {
			slog.Warn("Web queue runtime reconcile failed", "session_id", sess.ID, "error", err)
			continue
		}
		// Branch 6 crash reconciliation (plan 2.3b step 3): durable and
		// cross-process safe — the guarded deadline claim inside
		// ReconcileIntents only ever wins against an ABANDONED intent, so
		// a live sender in any process is never raced. A failure skips
		// only this session's promotion; the next scan retries it.
		if n, ierr := w.executor.ReconcileIntents(ctx, sess.ID); ierr != nil {
			slog.Warn("Web queue intent reconcile failed", "session_id", sess.ID, "error", ierr)
			continue
		} else if n > 0 {
			slog.Info("Web queue interrupt intents reconciled", "session_id", sess.ID, "uncertain", n)
		}
		// Branch 7 (plan 2.3b step 3/4): an intent whose generation ended is
		// released, or settled uncertain once consumed.
		if n, ierr := w.executor.ReconcileInjects(ctx, sess.ID, w.injectLive(sess.ID)); ierr != nil {
			slog.Warn("Web queue inject reconcile failed", "session_id", sess.ID, "error", ierr)
			continue
		} else if n > 0 {
			slog.Info("Web queue inject intents reconciled", "session_id", sess.ID, "expired", n)
		}
		if _, _, err := w.dispatcher.Promote(ctx, sess.ID); err != nil {
			slog.Warn("Web queue promotion failed", "session_id", sess.ID, "error", err)
		}
	}
}

// callData authors a promoted pump row's call data: a VALID
// SessionAgentCallData (the pump JSON-unmarshals it verbatim), with the
// joined prompt, the web origin, the web-turn opt-in policy and the
// execution id as the logical call id. Attachments stay out: Phase P
// persists text only; Phase E materializes and authors the real prompt and
// attachments at the owned boundary.
func (w *Wired) callData(executionID, sessionID, joined string) (string, error) {
	data := coresession.SessionAgentCallData{
		SessionID:     sessionID,
		LogicalCallID: executionID,
		Prompt:        joined,
		Origin:        message.OriginWeb,
		CallOptionsSpec: &coresession.CallOptionsSpec{
			Version:      coresession.CallOptionsSpecVersion,
			WebTurnOptIn: true,
		},
	}
	b, err := json.Marshal(data)
	if err != nil {
		return "", fmt.Errorf("queue dispatch call data: %w", err)
	}
	return string(b), nil
}

// reconcile is the plan-3.2 startup pass over OWNED sessions, run before
// the wire capability is gated on: settle executing groups from their
// persisted outcome, unfreeze lease-lost pre-marker groups. Returns false
// ("keep the gate closed") when the pass could not complete — a failed
// scan or any failed per-session reconcile leaves the persisted queue
// state unverified, so nothing new may be admitted against it.
func (w *Wired) reconcile(ctx context.Context) bool {
	sessions, err := w.sessions.ListAll(ctx)
	if err != nil {
		slog.Warn("Web queue reconcile scan failed", "error", err)
		return false
	}
	ok := true
	for _, sess := range sessions {
		if ctx.Err() != nil {
			return false
		}
		if !coresession.Owns(sess.WorkspaceRoot, w.workspaceRoot, w.home) {
			continue
		}
		rec, err := w.executor.Reconcile(ctx, sess.ID)
		if err != nil {
			slog.Warn("Web queue reconcile failed", "session_id", sess.ID, "error", err)
			ok = false
			continue
		}
		// Branch 6: the startup pass owns the signal-window reconciliation
		// too — an unverified intent backlog keeps the gate closed (the
		// plan-3.2 reconcile-before-enabling rule).
		if n, ierr := w.executor.ReconcileIntents(ctx, sess.ID); ierr != nil {
			slog.Warn("Web queue intent reconcile failed", "session_id", sess.ID, "error", ierr)
			ok = false
			continue
		} else if n > 0 {
			slog.Info("Web queue interrupt intents reconciled", "session_id", sess.ID, "uncertain", n)
		}
		// Branch 7: the startup pass owns the inject release reconciliation
		// too — an unverified inject backlog keeps the gate closed (the
		// plan-3.2 reconcile-before-enabling rule).
		if n, ierr := w.executor.ReconcileInjects(ctx, sess.ID, w.injectLive(sess.ID)); ierr != nil {
			slog.Warn("Web queue inject reconcile failed", "session_id", sess.ID, "error", ierr)
			ok = false
			continue
		} else if n > 0 {
			slog.Info("Web queue inject intents reconciled", "session_id", sess.ID, "expired", n)
		}
		if rec.Unfrozen+rec.Settled+rec.Uncertain > 0 {
			slog.Info("Web queue startup reconciliation", "session_id", sess.ID,
				"unfrozen", rec.Unfrozen, "settled", rec.Settled, "uncertain", rec.Uncertain)
		}
	}
	return ok
}

// Begin rewrites a rebuilt web-row call for real execution and arms the
// RAM web-execution marker (the no-repeat gate also covers rows promoted
// by a previous process). Materialization runs HERE, before Run: the
// materialized prompt (joined text with the legacy attachment suffixes)
// and attachments are written onto the call so the PROVIDER sees them;
// the WebExecutionBegin callback then only inserts the deterministic user
// row AND the possibly-started marker in one transaction at the owned
// pre-provider boundary and returns its id (plan §1.3/§2.2 — the marker
// CAS stays the sole ownership proof, so pre-materializing never starts
// anything). Nil-wired (an unwired App) and a web row without items or
// fence both FAIL CLOSED (plan §2.2).
func (w *Wired) Begin(ctx context.Context, call *agentcall.SessionAgentCall, rowID string) error {
	if w == nil {
		return fmt.Errorf("web queue row %s: queue execution is not wired", rowID)
	}
	// Fail closed on an OLD durable web row for a tree-resident session:
	// this wiring only admits and promotes shared-store sessions (see
	// ScanHook), so a web row in a per-tree database predates the wiring
	// and must never execute here.
	if w.treeResident != nil && w.treeResident(ctx, call.SessionID) {
		return fmt.Errorf("web queue row %s: session %s is tree-resident; old durable web rows never execute", rowID, call.SessionID)
	}
	fence, err := w.executionFence(ctx, call.SessionID, rowID)
	if err != nil {
		return err
	}
	prompt, atts, err := w.executor.Materialize(ctx, call.SessionID, rowID, fence)
	if err != nil {
		return err
	}
	call.Prompt = prompt
	call.Attachments = atts
	queueplan.MarkWebExecution(rowID)
	call.WebExecutionBegin = func(ctx context.Context, c agentcall.SessionAgentCall) (string, error) {
		return w.executor.BeginExecution(ctx, c.SessionID, rowID, fence, prompt, atts)
	}
	// Per-execution outcome settle: runTurn fires WebExecutionDone EXACTLY
	// ONCE per marked execution (only after Begin succeeded, so the
	// possibly-started marker exists) with the named result error on a
	// WithoutCancel context — the aggregate settle after RunSessionAgentCall
	// is deliberately NOT used (a superseded/queued continuation would
	// double-report; the turn's own outcome is authoritative).
	call.WebExecutionDone = func(ctx context.Context, turnErr error) {
		w.settle(ctx, call.SessionID, rowID, turnErr)
	}
	return nil
}

// executionFence reads the stored attempt fence of one execution (the
// pump row id IS the execution id). A lost lease invalidates the fence and
// the rows' execution id together, so a stale read fails the fenced CAS
// typed as ErrWebExecutionLeaseLost inside the executor.
func (w *Wired) executionFence(ctx context.Context, sessionID, executionID string) (int64, error) {
	h, release, err := w.handles(ctx, sessionID)
	if err != nil {
		return 0, fmt.Errorf("queue execution fence: %w", err)
	}
	defer release()
	rows, err := db.New(h).ListWebQueueExecutionItems(ctx, db.ListWebQueueExecutionItemsParams{
		SessionID:   sessionID,
		ExecutionID: sql.NullString{String: executionID, Valid: true},
	})
	if err != nil {
		return 0, err
	}
	for _, row := range rows {
		if row.ExecutionID.Valid && row.AttemptFence.Valid {
			return row.AttemptFence.Int64, nil
		}
	}
	return 0, fmt.Errorf("queue execution fence: no promoted items for %s (session %s)", executionID, sessionID)
}

// settle records the persisted execution outcome for ONE marked execution
// (invoked via call.WebExecutionDone exactly once per execution) —
// independent of the generic pump ack (plan §2.2). Skips (never settle):
// lease loss (pre-marker retry), an already-settled rerun attempt and a
// foreign workspace (the owner process will run it). Canceled/deadline
// turn endings settle UNCERTAIN (plan §2.2: an unrecorded or interrupted
// post-marker outcome must never read as a clean failure or rerun); any
// other turn error settles failed once. The settle runs on a bounded
// WithoutCancel context: the turn's context is typically dead exactly
// when the outcome must persist.
func (w *Wired) settle(ctx context.Context, sessionID, rowID string, turnErr error) {
	switch {
	case turnErr == nil:
	case errors.Is(turnErr, queueplan.ErrWebExecutionLeaseLost),
		errors.Is(turnErr, queueplan.ErrWebExecutionAlreadyStarted),
		errors.Is(turnErr, runq.ErrForeignWorkspace):
		return
	}
	outcome, lastErr := "done", ""
	if turnErr != nil {
		outcome, lastErr = "failed", turnErr.Error()
		if errors.Is(turnErr, context.Canceled) || errors.Is(turnErr, context.DeadlineExceeded) {
			outcome = "uncertain"
		}
	}
	sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	if _, serr := w.executor.SettleExecution(sctx, sessionID, rowID, outcome, lastErr); serr != nil {
		slog.Warn("Web queue outcome settle failed", "execution_id", rowID, "error", serr)
	}
}
