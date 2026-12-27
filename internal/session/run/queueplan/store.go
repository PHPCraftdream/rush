// Package queueplan is the durable data layer of the web server queue
// (branch 3 of docs/plans/2026-12-26-web-server-queue-plan.md): admission
// with receipts, canonical digests, revision CAS, the pending-freeze rule,
// quotas and snapshots. Nothing is wired: no handlers, no dispatcher, no
// execution.
package queueplan

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/PHPCraftdream/rush/internal/store/db"
)

// OpKind is the canonical command kind that opens every op digest (sec.3.1).
type OpKind string

const (
	OpEnqueue OpKind = "queue_enqueue"
	OpEdit    OpKind = "queue_edit"
	OpRemove  OpKind = "queue_remove"
	OpRetry   OpKind = "queue_retry"
	OpSend    OpKind = "queue_send"
)

// Item states (web_queue_items.state vocabulary).
const (
	StatePending   = "pending"
	StateLeased    = "leased"
	StateExecuting = "executing"
	StateDone      = "done"
	StateFailed    = "failed"
	StateUncertain = "uncertain"
	StateCanceled  = "canceled"
)

// Outcome is web_queue_ops.outcome vocabulary.
type Outcome string

const (
	OutcomeAccepted     Outcome = "accepted"
	OutcomeDispatched   Outcome = "dispatched"
	OutcomeFailed       Outcome = "failed"
	OutcomeUncertain    Outcome = "uncertain"
	OutcomeCanceled     Outcome = "canceled"
	OutcomeExpired      Outcome = "expired"
	OutcomeConflict     Outcome = "conflict"
	OutcomeQuotaLimited Outcome = "quota_limited"
)

// RefusalCode is the family of a refused mutation. Every refusal changes
// nothing and writes no receipt.
type RefusalCode string

const (
	RefusalConflict   RefusalCode = "conflict"
	RefusalQuota      RefusalCode = "quota_limited"
	RefusalOpMismatch RefusalCode = "op_mismatch"
	RefusalNotFound   RefusalCode = "not_found"
	RefusalInvalid    RefusalCode = "invalid"
)

// Refusal reasons.
const (
	ReasonRevisionMismatch = "revision_mismatch"     // CAS lost to another writer (sec.3.4)
	ReasonFrozen           = "frozen"                // row is leased/executing (sec.3.3)
	ReasonNotRetryable     = "not_retryable"         // retry source is not failed/uncertain
	ReasonLifetimeCap      = "lifetime_cap"          // accepted-mutation lifetime cap (sec.1.1)
	ReasonPendingCap       = "pending_cap"           // 64 pending items (sec.4.1)
	ReasonAttachmentCap    = "attachment_cap"        // 10 attachments per item (sec.4.1)
	ReasonStagingBudget    = "staging_budget"        // staged blob bytes per session (sec.4.1)
	ReasonEditBudget       = "edit_budget"           // edit/remove reserve exhausted (sec.1.1)
	ReasonDigestMismatch   = "digest_mismatch"       // same clientOpId, other payload (sec.3.1)
	ReasonBlobNotStaged    = "blob_not_staged"       // pre-staged sha256 has no blob row
	ReasonBlobSHAMismatch  = "blob_sha_mismatch"     // inline bytes contradict the given sha256
	ReasonNotEditable      = "not_editable"          // row is past the pending-edit line (sec.3.3)
	ReasonNotRemovable     = "not_removable"         // row is done or already canceled (sec.3.3)
	ReasonSessionNotFound  = "session_not_found"     // the session row is gone (sec.4.5)
	ReasonEmptySend        = "empty_send"            // send with no refs and no draft (plan 4.3)
	ReasonNotFoldable      = "not_foldable"          // send ref is failed/uncertain/canceled (plan 3.3)
	ReasonTokenRequired    = "target_token_required" // active-mode send without a target token (plan 2.3a)
)

// Refusal is a typed, non-persisted answer for a refused queue operation
// (sec.1.1, sec.4.5): a refusal never writes a receipt and never mutates a
// row.
type Refusal struct {
	Code            RefusalCode
	Reason          string
	CurrentRevision int64  // the row's current revision for conflict/frozen, else 0
	ItemID          string // the row the refusal is about, "" when none
}

func (e *Refusal) Error() string {
	if e.ItemID == "" {
		return fmt.Sprintf("queue op refused: %s (%s)", e.Code, e.Reason)
	}
	if e.CurrentRevision != 0 {
		return fmt.Sprintf("queue op refused: %s (%s), item %s at revision %d",
			e.Code, e.Reason, e.ItemID, e.CurrentRevision)
	}
	return fmt.Sprintf("queue op refused: %s (%s), item %s", e.Code, e.Reason, e.ItemID)
}

// RefusalOf reports err as a *Refusal (errors.As).
func RefusalOf(err error) (*Refusal, bool) {
	var r *Refusal
	if errors.As(err, &r) {
		return r, true
	}
	return nil, false
}

// refuse builds a refusal (the plan requires typed answers, never receipts).
func refuse(code RefusalCode, reason string, itemID string, currentRevision int64) *Refusal {
	return &Refusal{Code: code, Reason: reason, ItemID: itemID, CurrentRevision: currentRevision}
}

// AttachmentDescriptor names one attachment in payload_json; its bytes
// live in web_queue_blobs keyed by SHA256 (sec.4.2).
type AttachmentDescriptor struct {
	FileName string `json:"fileName"`
	MimeType string `json:"mimeType"`
	SHA256   string `json:"sha256"`
	Size     int64  `json:"size"`
}

// Payload is web_queue_items.payload_json: the actual text plus attachment
// descriptors -- never pointers alone (sec.1.1).
type Payload struct {
	Content     string                 `json:"content"`
	Attachments []AttachmentDescriptor `json:"attachments,omitempty"`
	// Interrupt is the plan-2.3b intent marker while the priority intent
	// sits in its nonrunnable leased hold (branch 6); nil elsewhere. The
	// serialized token is the plan-2.3a opaque wire triple -- never the
	// RAM Call pointer.
	Interrupt *InterruptIntent `json:"webQueueInterrupt,omitempty"`
	// Inject is the plan-2.3b inject intent marker while the inject intent
	// sits in its nonrunnable reserved hold (branch 7); nil elsewhere (the
	// marker leaves the payload at the fenced consume, so the retained
	// history row reads as an ordinary fold). The serialized token is the
	// plan-2.3a opaque wire triple -- never the RAM Call pointer.
	Inject *InjectIntent `json:"webQueueInject,omitempty"`
	// Priority marks a CONFIRMED intent (the marker swap at confirmation,
	// branch 6): durable, survives restarts, and makes the item the
	// dispatcher's oldest-priority-first admission (plan 2.3b step 4).
	Priority bool `json:"webQueuePriority,omitempty"`
}

// Attachment is one attachment of an enqueue. Data != nil: inline decoded
// bytes (SHA256 optional, verified when given). Data == nil: reference a
// blob staged earlier by SHA256 (sec.4.2).
type Attachment struct {
	FileName string
	MimeType string
	SHA256   string
	Data     []byte
}

// Admit is a queue_enqueue request.
type Admit struct {
	SessionID   string
	ClientOpID  string
	Content     string
	Attachments []Attachment
}

// Edit is a queue_edit request (CAS on ExpectRevision).
type Edit struct {
	SessionID      string
	ClientOpID     string
	ItemID         string
	ExpectRevision int64
	Content        string
}

// Remove is a queue_remove request (CAS on ExpectRevision).
type Remove struct {
	SessionID      string
	ClientOpID     string
	ItemID         string
	ExpectRevision int64
}

// Retry is a queue_retry request (CAS on ExpectRevision of the source).
type Retry struct {
	SessionID      string
	ClientOpID     string
	ItemID         string
	ExpectRevision int64
}

// Receipt settles one mutation (sec.1.1: receipts cover every mutation).
type Receipt struct {
	SessionID  string
	ClientOpID string
	ItemID     string
	Outcome    Outcome
	OpDigest   string
	SettledAt  time.Time
}

// Item is the caller's view of web_queue_items; timestamps UTC.
type Item struct {
	ID               string
	SessionID        string
	ClientOpID       string
	Seq              int64
	Revision         int64
	State            string
	Payload          Payload
	OpDigest         string
	ExecutionID      string // "" when null
	AttemptFence     int64  // 0 when null
	CreatedAt        time.Time
	UpdatedAt        time.Time
	LastError        string // "" when null
	ExecutionOutcome string // "" when null
}

// Result is an accepted mutation: the item after the change and its receipt.
// Fresh is true only when THIS call committed new state (Interrupt only);
// a replay settles from the durable receipt and must bypass the signal.
type Result struct {
	Item    Item
	Receipt Receipt
	Fresh   bool
}

// Quota is the per-session budget (sec.1.1, sec.4.1). Zero/negative fields fall
// back to the documented default; the plan makes them deploy-time values.
type Quota struct {
	LifetimeMutations int64         // default 100000
	PendingItems      int64         // default 64
	EditRemoveReserve int64         // default 1000
	StagingBytes      int64         // default 16 << 20
	MaxAttachments    int           // default 10
	StagedBlobExpiry  time.Duration // default 10 * time.Minute
}

// Default quota values (sec.1.1, sec.4.1).
const (
	defaultLifetimeMutations = int64(100000)
	defaultPendingItems      = int64(64)
	defaultEditRemoveReserve = int64(1000)
	defaultStagingBytes      = int64(16) << 20
	defaultMaxAttachments    = 10
	defaultStagedBlobExpiry  = 10 * time.Minute
)

// normalizeQuota substitutes defaults for unset fields.
func normalizeQuota(q Quota) Quota {
	if q.LifetimeMutations <= 0 {
		q.LifetimeMutations = defaultLifetimeMutations
	}
	if q.PendingItems <= 0 {
		q.PendingItems = defaultPendingItems
	}
	if q.EditRemoveReserve <= 0 {
		q.EditRemoveReserve = defaultEditRemoveReserve
	}
	if q.StagingBytes <= 0 {
		q.StagingBytes = defaultStagingBytes
	}
	if q.MaxAttachments <= 0 {
		q.MaxAttachments = defaultMaxAttachments
	}
	if q.StagedBlobExpiry <= 0 {
		q.StagedBlobExpiry = defaultStagedBlobExpiry
	}
	return q
}

// DefaultQuota returns the documented defaults (sec.1.1, sec.4.1).
func DefaultQuota() Quota {
	return Quota{
		LifetimeMutations: defaultLifetimeMutations,
		PendingItems:      defaultPendingItems,
		EditRemoveReserve: defaultEditRemoveReserve,
		StagingBytes:      defaultStagingBytes,
		MaxAttachments:    defaultMaxAttachments,
		StagedBlobExpiry:  defaultStagedBlobExpiry,
	}
}

// Store applies the queue rules. Store carries only policy: every
// operation takes the database handle of its session, so it serves a
// session in the shared store and in a per-tree database alike. The
// handle for the mutating operations must be the session's writer handle.
type Store struct {
	quota Quota
	clock func() time.Time
}

// NewStore builds a Store with the documented defaults filled in.
func NewStore(quota Quota) *Store {
	return &Store{quota: normalizeQuota(quota), clock: time.Now}
}

// NewStoreWithClock builds a Store with an injectable clock (tests).
func NewStoreWithClock(quota Quota, clock func() time.Time) *Store {
	if clock == nil {
		clock = time.Now
	}
	return &Store{quota: normalizeQuota(quota), clock: clock}
}

func (s *Store) now() int64 { return s.clock().Unix() }

func validateOp(sessionID, clientOpID, itemID string) error {
	if sessionID == "" {
		return errors.New("queue op: empty session id")
	}
	if clientOpID == "" {
		return errors.New("queue op: empty client op id")
	}
	if itemID == "" {
		return errors.New("queue op: empty item id")
	}
	return nil
}

func isNoRows(err error) bool { return errors.Is(err, sql.ErrNoRows) }

// resolveReceipt returns the stored receipt for (sessionID, clientOpID),
// sql.ErrNoRows when absent.
func resolveReceipt(ctx context.Context, q *db.Queries, sessionID, clientOpID string) (db.WebQueueOp, error) {
	return q.GetWebQueueOpReceipt(ctx, db.GetWebQueueOpReceiptParams{
		SessionID:  sessionID,
		ClientOpID: clientOpID,
	})
}

// checkSession answers the typed not-found of plan 4.5: after the delete
// cascade the queue tables hold nothing, and an absent session row must
// never read as an empty queue.
func checkSession(ctx context.Context, q *db.Queries, sessionID string) error {
	if _, err := q.CheckWebQueueSession(ctx, sessionID); isNoRows(err) {
		return refuse(RefusalNotFound, ReasonSessionNotFound, "", 0)
	} else if err != nil {
		return err
	}
	return nil
}
