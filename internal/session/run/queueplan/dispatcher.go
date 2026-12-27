package queueplan

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"github.com/PHPCraftdream/rush/internal/store/db"
)

// wireEnabled is the explicit wire override for the queue v1 protocol:
// branch 4 shipped it as the master gate, but branch 5 moved the production
// gate per app (App.QueueWired — reconcile-before-enabling) and
// removed it from the dispatcher so an already-admitted backlog keeps
// draining after opt-in is withdrawn (plan §5.2 rollback). Tests set it
// directly to exercise the wire against unwired fixture apps.
var wireEnabled atomic.Bool

// WireEnabled reports whether the queue wire and dispatcher are activated.
func WireEnabled() bool { return wireEnabled.Load() }

// SetWireEnabled activates or deactivates the queue wire and dispatcher.
// TEST-ONLY INJECTION: production never calls it — the production gate is
// per-app (App.QueueWired, wsapi/queue.go); the global
// exists so standalone wire tests can enable the protocol against fixture
// apps without setting the opt-in env.
func SetWireEnabled(on bool) { wireEnabled.Store(on) }

// webExecutions records promoted web executions for the coordinator's
// no-repeat gate (plan 2.2). RAM only, boot-scoped.
var webExecutions sync.Map // execution id -> struct{}{}

// MarkWebExecution records a promoted web execution for the coordinator's
// no-repeat gate (plan 2.2). RAM only, boot-scoped.
func MarkWebExecution(executionID string) {
	webExecutions.Store(executionID, struct{}{})
}

// IsWebExecution reports whether rowID is a pump row this process promoted
// from a web queue execution.
func IsWebExecution(rowID string) bool {
	_, ok := webExecutions.Load(rowID)
	return ok
}

const (
	executionIDPrefix = "wqe_"
	promotionScanRows = 256
)

// Dispatcher promotes ready prefixes of web_queue_items into durable pump
// rows (plan 2.2 Phase P). It is server-internal: it acts only on work
// already authorized at admission and never issues WS frames.
type Dispatcher struct {
	store    *Store
	handles  HandlesFunc
	callData CallDataFunc
	eachDB   EachDBFunc
	owns     OwnsFunc
	clock    func() time.Time

	lastFence atomic.Int64
}

// HandlesFunc resolves a session's own writer handle (shared store or
// per-tree database). Call release once done.
type HandlesFunc func(ctx context.Context, sessionID string) (*sql.DB, func(), error)

// CallDataFunc authors the pump row's call_data for one execution: the
// joined prompt text of the frozen prefix. Branch 5's execution layer owns
// attachment materialization; Phase P persists text only.
type CallDataFunc func(executionID, sessionID, joined string) (string, error)

// EachDBFunc yields the shared store writer and then every readable tree
// writer, one at a time.
type EachDBFunc func(ctx context.Context, f func(h *sql.DB) error) error

// OwnsFunc is the workspace-ownership predicate scoping dispatch (plan
// 2.2/4.6): a session is dispatchable only by the process that owns its
// workspace — in production coresession.Owns over the app's workspace root
// and home flag. A failed session read reports false. App-owned: passed via
// WithOwns; no package-level state.
type OwnsFunc func(ctx context.Context, sessionID string) bool

// DispatcherOption customizes a Dispatcher (variadic, so existing
// positional call sites stay valid).
type DispatcherOption func(*Dispatcher)

// WithOwns sets the workspace-ownership predicate (plan 2.2/4.6). Nil (the
// default) promotes every candidate; production wiring always sets it.
func WithOwns(owns OwnsFunc) DispatcherOption { return func(d *Dispatcher) { d.owns = owns } }

// NewDispatcher builds a Dispatcher. Nil callData falls back to the plain
// joined text; nil clock falls back to time.Now.
func NewDispatcher(store *Store, handles HandlesFunc, callData CallDataFunc, eachDB EachDBFunc, opts ...DispatcherOption) *Dispatcher {
	d := &Dispatcher{store: store, handles: handles, callData: callData, eachDB: eachDB, clock: time.Now}
	for _, opt := range opts {
		opt(d)
	}
	return d
}

// Promotion is one committed Phase P freeze.
type Promotion struct {
	SessionID    string
	ExecutionID  string
	AttemptFence int64
	ItemIDs      []string
	Joined       string
	// Priority: the prefix was a single confirmed interrupt intent
	// (branch 6, plan 2.3b step 4).
	Priority bool
}

// Promote freezes the ready prefix of one session into one execution
// (plan 2.2 Phase P): all-or-nothing pending->leased CAS across the prefix,
// a fresh execution id and attempt fence allocated once in this
// transaction, and the pump row inserted with the execution id as its
// idempotency key. No transcript row and no possibly-started marker here.
// promoted=false means nothing was eligible. A mid-CAS conflict aborts the
// whole transaction and returns the refusal; the next scan recomputes the
// prefix from committed state.
func (d *Dispatcher) Promote(ctx context.Context, sessionID string) (Promotion, bool, error) {
	// No wire-flag gate here by design (plan 5.2 release/rollback: rollback
	// disables NEW admission only; already-accepted items still drain to
	// completion through the dispatcher). Admission itself stays gated by
	// the wsapi queue handlers (queueplan.WireEnabled).
	h, release, err := d.handles(ctx, sessionID)
	if err != nil {
		return Promotion{}, false, fmt.Errorf("queue dispatch handles: %w", err)
	}
	defer release()

	tx, err := h.BeginTx(ctx, nil)
	if err != nil {
		return Promotion{}, false, fmt.Errorf("begin tx: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck
	q := db.New(tx)

	// Branch 6 (plan 2.3b step 4): the oldest confirmed priority intent
	// (the durable webQueuePriority marker survives restarts) is admitted
	// ALONE, ahead of any normal pending prefix — next-durable-admission
	// priority, no invisible preemption of an already-admitted call.
	priorityRows, err := q.ListWebQueuePriorityItem(ctx, sessionID)
	if err != nil {
		return Promotion{}, false, err
	}
	priority := len(priorityRows) > 0
	var prefix []db.WebQueueItem
	if priority {
		prefix = append(prefix, priorityRows[0])
	}
	// Normal ready prefix: pending rows in seq order; a leased/executing
	// row stops the scan -- the prefix shortens at that item and the rest
	// stay pending (plan 2.2); failed/uncertain/canceled rows are skipped,
	// eligible rows only (plan 4.3/8). The scan pages through every
	// actionable row, so a backlog of terminal rows never strands a
	// pending item behind it.
	if !priority {
		after := int64(0)
		for {
			rows, err := q.ListWebQueueActionablePage(ctx, db.ListWebQueueActionablePageParams{
				SessionID: sessionID,
				AfterSeq:  after,
				RowLimit:  promotionScanRows,
			})
			if err != nil {
				return Promotion{}, false, err
			}
			if len(rows) == 0 {
				break
			}
			stopped := false
		page:
			for _, row := range rows {
				switch row.State {
				case StatePending:
					prefix = append(prefix, row)
				case StateLeased, StateExecuting:
					stopped = true
					break page
				}
			}
			if stopped || len(rows) < promotionScanRows {
				break
			}
			after = rows[len(rows)-1].Seq
		}
	}
	if len(prefix) == 0 {
		return Promotion{}, false, nil
	}

	executionID := executionIDPrefix + uuid.NewString()
	fence := d.nextFence()
	now := d.clock().Unix()

	// Join the payload text; callData is built BEFORE any write so a
	// callData error aborts before the CAS loop.
	contents := make([]string, 0, len(prefix))
	for _, item := range prefix {
		payload, err := unmarshalPayload(item.PayloadJson)
		if err != nil {
			return Promotion{}, false, fmt.Errorf("queue item %s: %w", item.ID, err)
		}
		contents = append(contents, payload.Content)
	}
	joined := strings.Join(contents, "\n\n")
	callData := joined
	if d.callData != nil {
		callData, err = d.callData(executionID, sessionID, joined)
		if err != nil {
			return Promotion{}, false, fmt.Errorf("queue dispatch call data: %w", err)
		}
	}

	ids := make([]string, 0, len(prefix))
	for _, item := range prefix {
		n, err := q.PromoteWebQueueItemCAS(ctx, db.PromoteWebQueueItemCASParams{
			ExecutionID:  sql.NullString{String: executionID, Valid: true},
			AttemptFence: sql.NullInt64{Int64: fence, Valid: true},
			UpdatedAt:    now,
			SessionID:    sessionID,
			ID:           item.ID,
			Revision:     item.Revision,
		})
		if err != nil {
			return Promotion{}, false, err
		}
		if n == 0 {
			// The plan's abort-and-rescan: the next pass recomputes the
			// prefix from committed state.
			return Promotion{}, false, refuse(RefusalConflict, ReasonRevisionMismatch, item.ID, item.Revision)
		}
		ids = append(ids, item.ID)
	}

	// The legacy pump already scans every pending session_run_queue row;
	// admission (the wire gate) is what keeps rows out of web tables while
	// the queue is not opted in (branch 5 per-app gate, plan §5.2 rollback:
	// already-admitted work keeps draining after opt-in is withdrawn).
	if _, err := q.EnqueueRunQueueEntry(ctx, db.EnqueueRunQueueEntryParams{
		ID:        executionID,
		SessionID: sessionID,
		CallData:  callData,
		CreatedAt: now,
		UpdatedAt: now,
	}); err != nil {
		if isNoRows(err) {
			return Promotion{}, false, fmt.Errorf("queue dispatch: pump row already exists: %w", err)
		}
		return Promotion{}, false, err
	}

	if err := tx.Commit(); err != nil {
		return Promotion{}, false, fmt.Errorf("commit: %w", err)
	}
	MarkWebExecution(executionID)
	return Promotion{
		SessionID:    sessionID,
		ExecutionID:  executionID,
		AttemptFence: fence,
		ItemIDs:      ids,
		Joined:       joined,
		Priority:     priority,
	}, true, nil
}

// PumpScanHook is the dispatcher's piggyback on the run-queue pump's
// periodic scan (plan 2.2, decision 6 in section 7): one pass over the
// shared store and every readable tree, promoting each session's ready
// prefix. Failures are logged and skipped, never fatal.
func (d *Dispatcher) PumpScanHook(ctx context.Context) {
	if d.handles == nil || d.eachDB == nil {
		slog.Debug("Web queue dispatcher is not wired")
		return
	}
	_ = d.eachDB(ctx, func(h *sql.DB) error {
		sessions, err := distinctPendingWebQueueSessions(ctx, h)
		if err != nil {
			slog.Warn("Web queue session scan failed", "error", err)
			return nil
		}
		for _, id := range sessions {
			if d.owns != nil && !d.owns(ctx, id) {
				// Workspace scope (plan 2.2/4.6): only the process that owns
				// the session's workspace promotes its prefix.
				continue
			}
			if _, _, err := d.Promote(ctx, id); err != nil {
				slog.Warn("Web queue promotion failed", "session_id", id, "error", err)
			}
		}
		return nil
	})
}

// distinctPendingWebQueueSessions lists the sessions with pending items in
// one database.
func distinctPendingWebQueueSessions(ctx context.Context, h *sql.DB) ([]string, error) {
	// Raw SQL: the generated query file is frozen.
	rows, err := h.QueryContext(ctx, `SELECT DISTINCT session_id FROM web_queue_items WHERE state = 'pending'`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// nextFence is the clock's reading, forced past the previous fence: a coarse
// clock (Windows) repeats a reading, and a fence must supersede the last one.
func (d *Dispatcher) nextFence() int64 {
	for {
		last := d.lastFence.Load()
		next := max(d.clock().UnixNano(), last+1)
		if d.lastFence.CompareAndSwap(last, next) {
			return next
		}
	}
}
