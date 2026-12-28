// Phase E execution (branch 5 of
// docs/plans/2026-12-26-web-server-queue-plan.md): the owned pre-provider
// boundary — deterministic joined transcript row (plan 1.3) inserted in the
// SAME transaction as the possibly-started marker (plan 2.2), the persisted
// execution_outcome independent of the generic pump ack, and the plan-3.2
// restart reconciliation. Callers must hold the workspace-ownership
// predicate (plan 2.2/4.6): the executor never checks it itself.
package queueplan

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	runq "github.com/PHPCraftdream/rush/internal/session/run/sessionrun"
	"github.com/PHPCraftdream/rush/internal/store/db"
	"github.com/PHPCraftdream/rush/internal/store/message"
)

// Sentinel outcomes of BeginExecution. Both abort the turn BEFORE the
// provider (plan 2.2: once the marker exists nothing ever re-executes); a
// crashed executor's unrecorded outcome is settled uncertain by restart
// reconciliation (plan 3.2), never by the rerun attempt.
var (
	// ErrWebExecutionLeaseLost: the attempt fence was superseded (lease
	// expired and rows returned to pending, or the execution retired).
	// Nothing was marked; the pump may retry the row and a later promotion
	// allocates a fresh identity (plan 3.1 pre-marker retry).
	ErrWebExecutionLeaseLost = errors.New("queue execution: attempt fence superseded; execution not started")
	// ErrWebExecutionAlreadyStarted: the possibly-started marker already
	// exists with the same fence — a post-marker rerun attempt. Refused
	// WITHOUT settling: the first executor, if still live, owns the
	// outcome; the caller must abort before the provider.
	ErrWebExecutionAlreadyStarted = errors.New("queue execution: possibly-started marker already present; rerun refused")
)

// ReasonMaterializationFailed names the typed pre-marker terminal failure
// of attachment materialization (plan 4.2: the execution never starts).
const ReasonMaterializationFailed = "materialization_failed"

// Executor runs Phase E for promoted web executions. It carries only
// policy; every operation takes the session's own database handle, so it
// serves the shared store and a per-tree database alike.
type Executor struct {
	store        *Store
	handles      HandlesFunc
	messages     message.Service
	dataDir      func() string
	pumpInstance string
	clock        func() time.Time
}

// ExecutorOption customizes an Executor (variadic, so existing positional
// call sites stay valid).
type ExecutorOption func(*Executor)

// WithPumpInstance sets this process's run-queue pump instance id. When
// set, BeginExecution verifies the pump row's actual lease owner (status
// 'leased', lease unexpired, leased_by = this instance) IN the marker
// transaction — the fence alone proves queue-side state, the row proves
// executor-side ownership (plan 2.2: real mailbox ownership AND the OS
// session lock). Production wiring always sets it.
func WithPumpInstance(id string) ExecutorOption { return func(e *Executor) { e.pumpInstance = id } }

// WithClock overrides the executor's clock (the branch-6 intent
// reconciliation reads it for the durable reservation deadline; tests
// inject a deterministic clock, never sleeps).
func WithClock(clock func() time.Time) ExecutorOption {
	return func(e *Executor) { e.clock = clock }
}

// NewExecutor builds an Executor. Nil dataDir falls back to "" (then
// materialization fails typed, never silently). Nil clock falls back to
// time.Now.
func NewExecutor(store *Store, handles HandlesFunc, messages message.Service, dataDir func() string, opts ...ExecutorOption) *Executor {
	e := &Executor{store: store, handles: handles, messages: messages, dataDir: dataDir, clock: time.Now}
	for _, opt := range opts {
		opt(e)
	}
	return e
}

// WebUserMessageID is the deterministic per-execution transcript row id
// (plan 1.3: user_message_id = hash(execution_id)).
func WebUserMessageID(executionID string) string {
	sum := sha256.Sum256([]byte("web-queue-execution:" + executionID))
	return "wqm" + hex.EncodeToString(sum[:])[:32]
}

// attachmentPath is the deterministic materialization path (plan 4.2: no
// user paths from the client; the base name survives, the directory and
// prefix are the server's).
func attachmentPath(dataDir, executionID string, index int, fileName string) string {
	return filepath.Join(dataDir, "attachments",
		fmt.Sprintf("wq_%s_%03d_%s", executionID, index, filepath.Base(fileName)))
}

// writeRename writes data to path via a same-directory temp file and a
// rename, the plan-4.2 atomic write.
func writeRename(path string, data []byte) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return fmt.Errorf("write attachment: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp) //nolint:errcheck
		return fmt.Errorf("rename attachment: %w", err)
	}
	return nil
}

// Materialize reproduces today's dispatch semantics (plan 4.2): every
// committed blob of the execution's frozen prefix is written to a
// deterministic <dataDir>/attachments path (write-rename), and the prompt
// becomes the joined prefix text with one legacy suffix per attachment —
// exactly "\n[Attached file: " + savedPath + "]" (the saveAttachmentToDisk
// consumer shape, wsapi agent.go). Only the file NAME is deterministic
// instead of timestamp+uuid; suffix and directory semantics are identical.
//
// Failure is atomic (plan 3.1): the items settle failed WITHOUT a
// possibly-started marker, the pump row is removed so the legacy pump never
// runs the orphaned execution, and a typed refusal is returned. The caller
// must abort — this is a known pre-marker terminal failure, user-actionable
// via queue_retry (plan 3.1).
func (e *Executor) Materialize(ctx context.Context, sessionID, executionID string, attemptFence int64) (string, []message.Attachment, error) {
	h, release, err := e.handles(ctx, sessionID)
	if err != nil {
		return "", nil, fmt.Errorf("queue execution handles: %w", err)
	}
	defer release()
	q := db.New(h)
	rows, err := q.ListWebQueueExecutionItems(ctx, db.ListWebQueueExecutionItemsParams{
		SessionID: sessionID, ExecutionID: sql.NullString{String: executionID, Valid: true},
	})
	if err != nil {
		return "", nil, err
	}
	dataDir := ""
	if e.dataDir != nil {
		dataDir = e.dataDir()
	}
	if dataDir == "" {
		return "", nil, e.failPreMarker(ctx, h, sessionID, executionID, attemptFence, "data directory not configured")
	}
	if err := os.MkdirAll(filepath.Join(dataDir, "attachments"), 0o700); err != nil {
		return "", nil, e.failPreMarker(ctx, h, sessionID, executionID, attemptFence, "create attachments dir: "+err.Error())
	}
	// Joined text FIRST (plan 4.4: strings.Join over the prefix contents,
	// separator only between items), then the legacy suffix per ordered
	// attachment — never interleaved, never a separator for a leading empty.
	contents := make([]string, 0, len(rows))
	descs := []AttachmentDescriptor{}
	for _, row := range rows {
		payload, err := unmarshalPayload(row.PayloadJson)
		if err != nil {
			return "", nil, e.failPreMarker(ctx, h, sessionID, executionID, attemptFence, err.Error())
		}
		contents = append(contents, payload.Content)
		descs = append(descs, payload.Attachments...)
	}
	prompt := strings.Join(contents, "\n\n")
	atts := []message.Attachment{}
	for i, desc := range descs {
		blob, err := q.GetWebQueueBlob(ctx, db.GetWebQueueBlobParams{
			SessionID: sessionID, Sha256: desc.SHA256,
		})
		if err != nil {
			return "", nil, e.failPreMarker(ctx, h, sessionID, executionID, attemptFence,
				"attachment blob "+desc.SHA256+": "+err.Error())
		}
		path := attachmentPath(dataDir, executionID, i, desc.FileName)
		if err := writeRename(path, blob.Bytes); err != nil {
			return "", nil, e.failPreMarker(ctx, h, sessionID, executionID, attemptFence, err.Error())
		}
		// Legacy suffix semantics, byte-identical to wsapi dispatch.
		prompt += "\n[Attached file: " + path + "]"
		atts = append(atts, message.Attachment{
			FilePath: path, FileName: desc.FileName, MimeType: desc.MimeType,
			// The transcript writer (prompt_component.CreateUserMessage) sets
			// BinaryContent.Data from Attachment.Content, exactly like wsapi
			// dispatch; the bytes ride so the joined row is byte-identical to
			// a legacy dispatch (plan 4.2).
			Content: blob.Bytes,
		})
	}
	return prompt, atts, nil
}

// failPreMarker settles the execution failed without a marker (plan 3.1),
// guarded on the attempt fence, and — only when the CAS actually landed —
// removes the pump row so it can never run as a legacy orphan. Returns the
// typed refusal.
func (e *Executor) failPreMarker(ctx context.Context, h *sql.DB, sessionID, executionID string, attemptFence int64, reason string) error {
	tx, err := h.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin tx: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck
	q := db.New(tx)
	// Actual lease owner, same transaction: only this executor's own live
	// (or already dead) lease may be failed pre-marker. Another owner's live
	// lease is untouched — it will hit the same deterministic failure on its
	// own materialization and settle it itself.
	if e.pumpInstance != "" {
		entry, err := q.GetRunQueueEntry(ctx, executionID)
		if err != nil && !isNoRows(err) {
			return err
		}
		if err == nil && entry.Status == "leased" && entry.LeaseExpiresAt.Valid && entry.LeaseExpiresAt.Int64 > e.clock().Unix() &&
			(!entry.LeasedBy.Valid || entry.LeasedBy.String != e.pumpInstance) {
			_ = tx.Rollback() //nolint:errcheck
			return refuse(RefusalInvalid, ReasonMaterializationFailed, "", 0)
		}
	}
	n, err := q.FailWebQueueExecutionPreMarker(ctx, db.FailWebQueueExecutionPreMarkerParams{
		LastError:    sql.NullString{String: reason, Valid: true},
		UpdatedAt:    e.clock().Unix(),
		SessionID:    sessionID,
		ExecutionID:  sql.NullString{String: executionID, Valid: true},
		AttemptFence: sql.NullInt64{Int64: attemptFence, Valid: true},
	})
	if err != nil {
		return err
	}
	if n > 0 {
		// The fence still matched: this caller owns the lease and retires its
		// pump row with it. A 0-row CAS means a racing unfreeze/other owner
		// already moved the rows; their pump row is theirs to settle.
		if _, err := tx.ExecContext(ctx, `DELETE FROM session_run_queue WHERE id = ? AND session_id = ?`, executionID, sessionID); err != nil {
			return err
		}
		// The receipts project the terminal failure (plan 1.1/2.2): a replay
		// or queue_status settles from the durable receipt.
		if _, err := q.UpdateWebQueueOpsOutcomeForExecution(ctx, db.UpdateWebQueueOpsOutcomeForExecutionParams{
			Outcome:     string(OutcomeFailed),
			SettledAt:   e.clock().Unix(),
			ExecutionID: sql.NullString{String: executionID, Valid: true},
		}); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit: %w", err)
	}
	return refuse(RefusalInvalid, ReasonMaterializationFailed, "", 0)
}

// failedAttempt reports a pump row waiting for its next try after an execution
// that returned an error; an expired lease is a lost executor instead.
func failedAttempt(entry db.SessionRunQueue) bool {
	return entry.Status == "pending" && entry.Attempts > 0 && entry.LastError.String != "lease_expired"
}

// beforeMarkerSeam, when set, runs before the marker transaction.
var beforeMarkerSeam atomic.Pointer[func()]

// SetBeforeMarkerSeamForTest runs hook before BeginExecution's marker
// transaction, so a kill test can hold an executor in the pre-marker window.
func SetBeforeMarkerSeamForTest(hook func()) (restore func()) {
	prev := beforeMarkerSeam.Swap(&hook)
	return func() { beforeMarkerSeam.Store(prev) }
}

// BeginExecution is Phase E (plan 2.2): ONE transaction inserts the joined
// user transcript row (deterministic id, plan 1.3) and flips the frozen
// prefix leased -> executing guarded on the attempt fence — the
// possibly-started marker. The fence AND the pump row's actual lease owner
// are verified IN the marker transaction: the fence proves the queue-side
// lease belongs to this execution, the row proves a live executor owns it
// (status 'leased', unexpired, leased_by this process's pump instance —
// WithPumpInstance).
//
// Returns the deterministic row id on success. A superseded fence returns
// ErrWebExecutionLeaseLost (nothing marked; retryable pre-marker). A
// present marker with the same fence returns ErrWebExecutionAlreadyStarted
// — the caller must abort BEFORE the provider and must NOT settle (the
// first executor, if still live, owns the outcome; a crashed one is
// settled uncertain by restart reconciliation, plan 3.2).
func (e *Executor) BeginExecution(ctx context.Context, sessionID, executionID string, attemptFence int64, prompt string, attachments []message.Attachment) (string, error) {
	if e.messages == nil {
		return "", errors.New("queue execution: message store not wired")
	}
	h, release, err := e.handles(ctx, sessionID)
	if err != nil {
		return "", fmt.Errorf("queue execution handles: %w", err)
	}
	defer release()

	if seam := beforeMarkerSeam.Load(); seam != nil {
		(*seam)()
	}
	tx, err := h.BeginTx(ctx, nil)
	if err != nil {
		return "", fmt.Errorf("begin tx: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck
	q := db.New(tx)
	// Fence + actual pump lease owner, read in the SAME transaction as the
	// marker CAS: the fence proves the queue-side lease is this execution's;
	// the pump row proves an executor still owns it (status 'leased', lease
	// unexpired, leased_by this instance when known). A stale/expired/foreign
	// row aborts BEFORE the marker — the turn never starts (plan 2.2).
	if entry, err := q.GetRunQueueEntry(ctx, executionID); isNoRows(err) {
		return "", fmt.Errorf("%w: pump row gone", ErrWebExecutionLeaseLost)
	} else if err != nil {
		return "", err
	} else if entry.Status != "leased" || !entry.LeaseExpiresAt.Valid || entry.LeaseExpiresAt.Int64 <= e.clock().Unix() ||
		(e.pumpInstance != "" && (!entry.LeasedBy.Valid || entry.LeasedBy.String != e.pumpInstance)) {
		return "", fmt.Errorf("%w: pump lease not held by this executor (status %q)", ErrWebExecutionLeaseLost, entry.Status)
	}
	marked, err := q.MarkWebQueueExecutionStarted(ctx, db.MarkWebQueueExecutionStartedParams{
		UpdatedAt:    e.clock().Unix(),
		SessionID:    sessionID,
		ExecutionID:  sql.NullString{String: executionID, Valid: true},
		AttemptFence: sql.NullInt64{Int64: attemptFence, Valid: true},
	})
	if err != nil {
		return "", err
	}
	id := WebUserMessageID(executionID)
	if marked == 0 {
		// Classify from committed state: a marker with the same fence means
		// a post-marker rerun attempt (plan 2.2 no-repeat) — refuse WITHOUT
		// settling: the first executor may still be live and owns the
		// outcome. Anything else means the fence is stale (pre-marker
		// retryable; plan 3.1).
		rows, rerr := q.ListWebQueueExecutionItems(ctx, db.ListWebQueueExecutionItemsParams{
			SessionID: sessionID, ExecutionID: sql.NullString{String: executionID, Valid: true},
		})
		if rerr != nil {
			return "", rerr
		}
		for _, row := range rows {
			if row.State == StateExecuting && row.AttemptFence.Valid && row.AttemptFence.Int64 == attemptFence {
				return "", ErrWebExecutionAlreadyStarted
			}
		}
		return "", ErrWebExecutionLeaseLost
	}
	parts := []message.ContentPart{message.TextContent{Text: prompt}}
	for _, att := range attachments {
		parts = append(parts, message.BinaryContent{Path: att.FilePath, MIMEType: att.MimeType, Data: att.Content})
	}
	msg, err := message.OnHandles(e.messages, h, h).CreateTx(ctx, tx, sessionID, message.CreateMessageParams{
		Role:       message.User,
		Parts:      parts,
		Origin:     message.OriginWeb,
		ProvidedID: id,
	})
	if err != nil {
		return "", fmt.Errorf("queue execution transcript row: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return "", fmt.Errorf("commit: %w", err)
	}
	// Post-commit publish step (plan 3.1: receipts/state publish after
	// commit); CreateTx deliberately does not publish.
	e.messages.PublishCreated(msg)
	return id, nil
}

// receiptOutcome maps an item outcome to the durable receipt vocabulary
// (plan 1.1): failed/uncertain project onto their receipts so replays and
// queue_status read the terminal outcome; done keeps the accepted receipt.
// An empty NullString means "leave the receipts alone".
func receiptOutcome(outcome string) sql.NullString {
	switch outcome {
	case StateFailed:
		return sql.NullString{String: string(OutcomeFailed), Valid: true}
	case StateUncertain:
		return sql.NullString{String: string(OutcomeUncertain), Valid: true}
	}
	return sql.NullString{}
}

// SettleExecution persists execution_outcome on every post-marker item of
// the execution (plan 2.2: independent of the generic pump ack — a missing
// pump row never changes a settled outcome, and an ack failure alone never
// marks success). Outcome is the item state vocabulary
// done|failed|uncertain. Only rows in state 'executing' settle: a leased
// (pre-marker) row stays retryable under the pump. The item settle and the
// durable receipt projection (plan 1.1: accepted receipts of failed or
// uncertain items read the terminal outcome) land in ONE transaction.
func (e *Executor) SettleExecution(ctx context.Context, sessionID, executionID, outcome, lastError string) (int64, error) {
	h, release, err := e.handles(ctx, sessionID)
	if err != nil {
		return 0, fmt.Errorf("queue execution handles: %w", err)
	}
	defer release()
	tx, err := h.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("begin tx: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck
	q := db.New(tx)
	n, err := q.SettleWebQueueExecution(ctx, db.SettleWebQueueExecutionParams{
		OutcomeState: outcome,
		Outcome:      sql.NullString{String: outcome, Valid: true},
		LastError:    sql.NullString{String: lastError, Valid: lastError != ""},
		UpdatedAt:    e.clock().Unix(),
		SessionID:    sessionID,
		ExecutionID:  sql.NullString{String: executionID, Valid: true},
	})
	if err != nil {
		return 0, err
	}
	if n > 0 {
		if proj := receiptOutcome(outcome); proj.Valid {
			if _, err := q.UpdateWebQueueOpsOutcomeForExecution(ctx, db.UpdateWebQueueOpsOutcomeForExecutionParams{
				Outcome:     proj.String,
				SettledAt:   e.clock().Unix(),
				ExecutionID: sql.NullString{String: executionID, Valid: true},
			}); err != nil {
				return 0, err
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("commit: %w", err)
	}
	return n, nil
}

// Reconciliation counts the plan-3.2 restart decisions for one session.
type Reconciliation struct {
	Unfrozen  int64 // leased groups returned to pending (pre-marker, retryable)
	Settled   int64 // executing groups settled from their persisted outcome
	Uncertain int64 // executing groups with no recorded outcome -> uncertain
}

// Reconcile is the plan-3.2 startup reconciliation for ONE owned session
// (the caller filters by the workspace predicate — never all tree DBs
// blindly). Per execution group: (1) a leased group with a pump row that
// no live lease still holds (row gone, expired, or pending) unfreezes —
// rows return to pending, fence and execution id invalidated together, the
// stale pump row removed, receipts preserved; a group whose pump row is
// actively leased (live, unexpired lease) is left alone — another
// executor's valid lease is never invalidated here. (2) An executing group
// with a persisted outcome settles to it (the outcome wins over the pump
// ack). (3) An executing group with no outcome is uncertain — never rerun.
// Executing groups are re-marked web executions so the coordinator's
// no-repeat gate survives the restart.
func (e *Executor) Reconcile(ctx context.Context, sessionID string) (Reconciliation, error) {
	h, release, err := e.handles(ctx, sessionID)
	if err != nil {
		return Reconciliation{}, fmt.Errorf("queue reconciliation handles: %w", err)
	}
	defer release()
	now := e.clock().Unix()
	q := db.New(h)
	rows, err := q.ListWebQueueUnfinishedItems(ctx)
	if err != nil {
		return Reconciliation{}, err
	}
	var rec Reconciliation
	seen := map[string]bool{} // one decision per execution group
	for _, row := range rows {
		if row.SessionID != sessionID || !row.ExecutionID.Valid || seen[row.ExecutionID.String] {
			continue
		}
		executionID := row.ExecutionID.String
		fence := row.AttemptFence.Int64
		if row.AttemptFence.Valid && fence == interruptIntentFence {
			// Branch-6 reservation fence (plan 2.3b): fence 0 marks
			// interrupt-reserved refs; only ReconcileIntents may move them
			// — a generic unfreeze here would release a live reservation.
			continue
		}
		switch row.State {
		case StateLeased:
			seen[executionID] = true
			// Read, unfreeze and pump-row removal happen in ONE transaction:
			// the live-lease check and the fenced CAS decide together, so a
			// lease that expires between the read and the CAS cannot be
			// deleted by this caller (the CAS misses and the whole group is
			// skipped).
			tx, err := h.BeginTx(ctx, nil)
			if err != nil {
				return rec, fmt.Errorf("begin tx: %w", err)
			}
			tq := db.New(tx)
			entry, err := tq.GetRunQueueEntry(ctx, executionID)
			if err != nil && !isNoRows(err) {
				_ = tx.Rollback() //nolint:errcheck
				return rec, err
			}
			if err == nil && entry.Status == "leased" && entry.LeaseExpiresAt.Valid && entry.LeaseExpiresAt.Int64 > now {
				// A live, unexpired lease held by any instance is
				// authoritative: leave the group untouched (plan 3.2 never
				// races a valid lease).
				_ = tx.Rollback() //nolint:errcheck
				continue
			}
			if err == nil && failedAttempt(entry) {
				// The pump retries this row and counts; a fresh execution would
				// start the count again and never give up.
				_ = tx.Rollback() //nolint:errcheck
				if entry.Attempts < runq.RunQueueMaxAttempts {
					continue
				}
				ferr := e.failPreMarker(ctx, h, sessionID, executionID, fence, entry.LastError.String)
				if _, refused := RefusalOf(ferr); !refused {
					return rec, ferr
				}
				rec.Settled++
				continue
			}
			n, err := tq.UnfreezeWebQueueExecution(ctx, db.UnfreezeWebQueueExecutionParams{
				UpdatedAt:    now,
				SessionID:    sessionID,
				ExecutionID:  sql.NullString{String: executionID, Valid: true},
				AttemptFence: sql.NullInt64{Int64: fence, Valid: true},
			})
			if err != nil {
				_ = tx.Rollback() //nolint:errcheck
				return rec, err
			}
			if n == 0 {
				// Fence already superseded by a racing writer; its pump row
				// is that writer's to settle.
				_ = tx.Rollback() //nolint:errcheck
				continue
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM session_run_queue WHERE id = ? AND session_id = ?`, executionID, sessionID); err != nil {
				_ = tx.Rollback() //nolint:errcheck
				return rec, err
			}
			if err := tx.Commit(); err != nil {
				return rec, fmt.Errorf("commit: %w", err)
			}
			rec.Unfrozen++
		case StateExecuting:
			seen[executionID] = true
			// ONE writer transaction: live-lease check, fresh state/outcome
			// re-read and the settle CAS together. A live, unexpired lease
			// held by any instance is authoritative — its outcome belongs to
			// that owner and is never overwritten here (plan 3.2 never races
			// a valid lease); a settle that already landed is never redone.
			// The stale pump row is deliberately retained: post-marker it can
			// never rerun (BeginExecution's marker refuses) and the plan
			// settles the execution instead of re-running it.
			tx, err := h.BeginTx(ctx, nil)
			if err != nil {
				return rec, fmt.Errorf("begin tx: %w", err)
			}
			tq := db.New(tx)
			entry, err := tq.GetRunQueueEntry(ctx, executionID)
			if err != nil && !isNoRows(err) {
				_ = tx.Rollback() //nolint:errcheck
				return rec, err
			}
			if err == nil && entry.Status == "leased" && entry.LeaseExpiresAt.Valid && entry.LeaseExpiresAt.Int64 > now {
				_ = tx.Rollback() //nolint:errcheck
				MarkWebExecution(executionID)
				continue
			}
			fresh, err := tq.ListWebQueueExecutionItems(ctx, db.ListWebQueueExecutionItemsParams{
				SessionID: sessionID, ExecutionID: sql.NullString{String: executionID, Valid: true},
			})
			if err != nil {
				_ = tx.Rollback() //nolint:errcheck
				return rec, err
			}
			var freshOutcome sql.NullString
			executing := false
			for _, r := range fresh {
				if r.State == StateExecuting {
					executing = true
					freshOutcome = r.ExecutionOutcome
					break
				}
			}
			if !executing {
				_ = tx.Rollback() //nolint:errcheck
				continue          // already settled by a racing writer
			}
			outcome := StateUncertain
			reason := "restart: turn outcome unrecorded"
			if freshOutcome.Valid && freshOutcome.String != "" {
				// The persisted outcome wins over the generic pump ack (plan
				// 2.2); persist it to the item state too, so state and
				// execution_outcome agree after the restart.
				outcome = freshOutcome.String
				reason = ""
			}
			n, err := tq.SettleWebQueueExecution(ctx, db.SettleWebQueueExecutionParams{
				OutcomeState: outcome,
				Outcome:      sql.NullString{String: outcome, Valid: true},
				LastError:    sql.NullString{String: reason, Valid: reason != ""},
				UpdatedAt:    now,
				SessionID:    sessionID,
				ExecutionID:  sql.NullString{String: executionID, Valid: true},
			})
			if err != nil {
				_ = tx.Rollback() //nolint:errcheck
				return rec, err
			}
			if n > 0 {
				// Same-transaction receipt projection (plan 1.1): the durable
				// receipts read the terminal outcome after the restart.
				if proj := receiptOutcome(outcome); proj.Valid {
					if _, err := tq.UpdateWebQueueOpsOutcomeForExecution(ctx, db.UpdateWebQueueOpsOutcomeForExecutionParams{
						Outcome:     proj.String,
						SettledAt:   now,
						ExecutionID: sql.NullString{String: executionID, Valid: true},
					}); err != nil {
						_ = tx.Rollback() //nolint:errcheck
						return rec, err
					}
				}
			}
			if n == 0 {
				_ = tx.Rollback() //nolint:errcheck
				continue
			}
			if err := tx.Commit(); err != nil {
				return rec, fmt.Errorf("commit: %w", err)
			}
			if outcome == StateUncertain {
				rec.Uncertain++
			} else {
				rec.Settled++
			}
			MarkWebExecution(executionID)
		}
	}
	return rec, nil
}

// UnfinishedSessions lists the candidate sessions (leased or executing
// rows) in one database. The CALLER filters by the workspace ownership
// predicate before reconciling — owned sessions only (plan 2.2/4.6).
func UnfinishedSessions(ctx context.Context, h *sql.DB) ([]string, error) {
	return db.New(h).ListWebQueueUnfinishedSessions(ctx)
}
