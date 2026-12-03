package interrupt

import (
	"context"
	"time"

	"github.com/PHPCraftdream/rush/internal/agent/runtime/contract/agentcall"
	"github.com/PHPCraftdream/rush/internal/session"
	coresession "github.com/PHPCraftdream/rush/internal/session/service"
	"github.com/PHPCraftdream/rush/internal/store/message"
)

// Tree is the cancellation port over the coordinator host (see cancel.go).
// Kept to 8 cohesive members; the tick and send halves take Tree alongside
// their own ops port instead of embedding it here (task #114 port-width fix:
// no composite port may fold Tree/Durable into an inflated method set).
type Tree interface {
	// AgentFor resolves the SessionAgent that actually owns sessionID's
	// mailbox (the same choke point wakeSession uses; nil when none).
	AgentFor(sessionID string) agentcall.SessionAgent
	// CurrentAgent is the coordinator's own current SessionAgent (the
	// ClearQueue receiver).
	CurrentAgent() agentcall.SessionAgent
	// BatchCutoverFacts resolves the batch fact source for the delegation
	// tree walk (never nil).
	BatchCutoverFacts() agentcall.BatchCutoverFacts
	// ReactionStore resolves the batch reaction store (nil when unwired).
	ReactionStore() *session.BatchStore
	// StopBatchOwners stops the batch job owners of the stopped tree.
	StopBatchOwners(ids []string)
	// SuspendAutoResume suspends automatic turns after a Stop.
	SuspendAutoResume(sessionID string)
	// ClearSleepAll cancels the session's await_tasks sleep schedules.
	ClearSleepAll(sessionID string)
	// AddToRecheckSet registers a stopped session for the recheck pass.
	AddToRecheckSet(sessionID string)
}

// Durable is the port over the coordinator host's durable-enqueue fencing
// and recovery helpers (see cancel/send/tick use sites). Kept to 5
// cohesive members; the tick and send halves take it alongside their own
// ops port instead of embedding it (task #114 port-width fix).
type Durable interface {
	// HoldDurableContinuationOwner pins the row-keyed Continuation owner
	// for the wait window (false when the binding is already lost).
	HoldDurableContinuationOwner(bindingID, rowKey string) (func(), bool)
	// ReleaseDurableContinuationOwner releases the row-keyed holder.
	ReleaseDurableContinuationOwner(bindingID, rowKey string)
	// RecreatePendingInjectRow recreates a pending_injects row for future
	// retry on the detached-enqueue failure paths.
	RecreatePendingInjectRow(ctx context.Context, call agentcall.SessionAgentCall) error
	// FinalizationOnCancel fires finalization OnCancel for a session.
	FinalizationOnCancel(sessionID string)
	// DiskUnavailable is the host's ErrDiskProviderUnavailable sentinel.
	DiskUnavailable() error
}

// TickOps is the tick-specific port over the coordinator host for the
// interrupt-inject ticker and its tick handling. It is independent of
// Tree/Durable (they are passed separately, at most 3 ports per
// operation) and kept to 9 members (task #114 port-width fix).
type TickOps interface {
	// Sessions is the durable session service (peek/consume/delete of
	// pending_injects rows and queue enqueueing).
	Sessions() coresession.Service
	// Messages is the message store (Get and Notify).
	Messages() message.Service
	// ReadyWait gates the send entry point on coordinator readiness
	// (c.readyWg.Wait).
	ReadyWait() error
	// InjectTick is the interrupt-inject poll interval (the root
	// interruptInjectTick var, read at ticker start).
	InjectTick() time.Duration
	// TickTimeout is the per-tick operation deadline (the root
	// interruptTickOperationTimeout const).
	TickTimeout() time.Duration
	// OwnDeferredCallScope copies trusted per-call options onto a fresh
	// build-resource scope. It returns the owned ctx, the scope's close
	// func, and whether ctx carried per-call options (close nil when not).
	OwnDeferredCallScope(ctx context.Context) (context.Context, func(), bool)
	// PrepareIdleContinuation resolves the idle branch of the tick: it
	// resolves the session's persisted model overrides, builds the call
	// from prompt, and prepares the session's persisted fence, applying
	// it to the returned call. The returned release func must be called
	// on every exit after a successful return.
	PrepareIdleContinuation(ctx context.Context, sessionID, prompt string) (agentcall.SessionAgentCall, func(), error)
	// RestorePendingInjectRow puts back the exact row consumed before a
	// stale delivery.
	RestorePendingInjectRow(ctx context.Context, pi *coresession.PendingInject) error
	// ReconcileInterruptInjectEnqueue removes an undelivered durable
	// candidate and restores the source row.
	ReconcileInterruptInjectEnqueue(ctx context.Context, pi coresession.PendingInject, idempotencyKey string) error
}

// SendOps is the send-specific port over the coordinator host for
// InterruptAndSend and its detached durable enqueue. It is independent of
// Tree/Durable (they are passed separately, at most 3 ports per
// operation) and kept to 4 members (task #114 port-width fix).
type SendOps interface {
	// Sessions is the durable session service (pending_injects delete at
	// detached-enqueue start).
	Sessions() coresession.Service
	// ReadyWait gates the send entry point on coordinator readiness
	// (c.readyWg.Wait).
	ReadyWait() error
	// OwnDeferredCallScope copies trusted per-call options onto a fresh
	// build-resource scope (shared shape with TickOps.OwnDeferredCallScope).
	OwnDeferredCallScope(ctx context.Context) (context.Context, func(), bool)
	// BuildInterruptCall applies explicit model overrides (or resolves the
	// session's persisted ones) and builds the call. The resolve-error
	// label is caller-supplied so both entry points keep their exact
	// historical error text.
	BuildInterruptCall(ctx context.Context, sessionID, prompt string, smart, fast *agentcall.ModelOverride, attachments []message.Attachment, resolveErrLabel string) (agentcall.SessionAgentCall, error)
}
