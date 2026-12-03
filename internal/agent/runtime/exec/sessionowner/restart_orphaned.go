// Orphaned-call recovery: the durable run-queue enqueue producer moved
// from the agent root's agent_ownership.go (task #114 pure move). The
// bodies and their contract docs are preserved verbatim; host accessors
// go through the Host port.
package sessionowner

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/PHPCraftdream/rush/internal/agent/provider/cliprovider"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/batch/batchcore/finalize"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/batch/batchinst"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/batch/batchinst/diskport"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/contract/agentcall"
	mailboxpkg "github.com/PHPCraftdream/rush/internal/agent/runtime/exec/mailbox"
)

// RestartOrphanedWithRetry durably enqueues calls for recovery by the run queue pump
// (task #340, ROUND 3 migration). This replaces the previous in-memory retry approach.
//
// Each call is enqueued to the durable session_run_queue table with an
// idempotency key derived from the session ID and the call's LogicalCallID
// (stable per logical request); a timestamp-based key is used only as a
// warned-about fallback when LogicalCallID is empty — see P2-1 below. The
// pump will retry the call until it
// succeeds or encounters a terminal failure (e.g., ErrCallAlreadyAttempted).
//
// P0-2 fix: made this function SYNCHRONOUS relative to its caller. It now waits for
// all durable enqueues to complete before returning, ensuring that no calls are lost
// between when the caller returns control and when the DB write commits. The caller
// (drainOrReleaseMerged, called from runTurn, called from Run's turn loop) is about to
// return control up its own call stack, possibly all the way out of Run() entirely.
// Durability via the run queue is critical here — the pump lives independently of any
// request/turn and will continue retrying after this function returns. By making the
// enqueue synchronous, we eliminate the data-loss window where a process crash after
// this function returns but before the goroutine's DB write commits would lose the call.
//
// This replaces the old retry loop (5 attempts with backoff) with a single durable
// enqueue operation. The pump's 3-second tick interval handles all retry timing,
// and its lease TTL (30 seconds) handles crash recovery.
//
// Error handling: if any enqueue fails, the call is written to the durable
// orphan outbox as a last-resort record the pump can recover (see the P0-3
// note at the call site — deliberately NOT an in-memory queue, which an
// idle session with no runner would never drain). The function returns an
// error if any enqueue fails, allowing the caller to log this as a critical
// failure. For marshal failures, the call is truly lost — there is no
// recovery path possible.
//
// A call carrying OnQueueResolved (coordinator.runAwaitingAdmission, #1036)
// has a live in-process waiter blocked on that hook — durably enqueuing it
// would serialize it via ToSessionAgentCallData, which has no field for the
// hook (json:"-"), silently stranding the waiter forever (no implicit
// timeout exists anywhere in this chain). SplitCallsWithoutWaiters resolves
// every such call with errQueuedTurnNotRun BEFORE anything below durably
// enqueues the rest, so the waiter's own caller decides whether to retry
// instead of blocking indefinitely.
func (a *Component) RestartOrphanedWithRetry(calls []agentcall.SessionAgentCall) error {
	calls = mailboxpkg.SplitCallsWithoutWaiters(calls, "the sub-agent session's previous turn ended with an error before this queued turn could run; resume it again")
	// Package L round 2: a retained queued call is NOT a waiter (its
	// OnQueueResolved is nil), so splitCallsWithoutWaiters above correctly
	// KEPT it for durable re-enqueue -- the pump rebuilds a fresh call with
	// its own build scope, so the in-process retention must be released at
	// the handoff, exactly once. This is the waiters-classification-preserving
	// release point (round-1 flaw B fixed: the hook is never touched).
	mailboxpkg.ReleaseQueuedCallsBuildOwnership(calls)
	if len(calls) == 0 {
		return nil
	}

	var wg sync.WaitGroup
	callErrs := make([]error, len(calls))

	for i, call := range calls {
		i, call := i, call
		wg.Add(1)
		go func() {
			defer wg.Done()

			// P0-1 fix: do NOT re-enqueue calls that originated from the durable queue.
			// These calls already have a durable row that will be retried by the pump.
			// Re-enqueueing would create a duplicate row (with the same idempotency key
			// if LogicalCallID is present, or a different key if LogicalCallID is lost),
			// leading to potential duplicate execution.
			//
			// When a pump processes a durable call and then fails (e.g., due to replacement
			// or interrupt), the pump will Nack the row back to pending state. The pump
			// (or another pump) will then re-lease and retry the SAME row. No new row
			// needs to be created.
			//
			// Calls with FromDurableQueue=false (e.g., direct web/CLI turns) need enqueue
			// because they don't have a durable row yet.
			if call.FromDurableQueue {
				slog.Debug("agent: skipping durable enqueue for FromDurableQueue call (already has a durable row)",
					"session_id", call.SessionID)
				return
			}

			// Phase-4 step 3 (doc sec.3.4): a Drain call is NEVER persisted
			// to a durable/run queue. It carries no user intent worth
			// surviving a crash -- the next driver's turn-start pull
			// re-derives whatever it would have reacted to, so dropping an
			// orphaned Drain here is always safe.
			if call.IsDrain {
				slog.Debug("agent: dropping an orphaned Drain call (the next driver's turn-start pull re-derives it)",
					"session_id", call.SessionID, "logical_call_id", call.LogicalCallID)
				return
			}

			// Layer 1 (T9 shape, design doc §7.3): refuse outright, BEFORE
			// ToSessionAgentCallData, a call carrying a caller-supplied
			// DiskProvider. It has no serializable form at all, so a
			// durable row rebuilt from it would silently restart on the
			// REAL disk instead of the host's. The finalizer that calls us
			// (AbandonOwnershipWithHandoff) cannot return this error to the
			// original caller either — it only logs — so the call is
			// dropped rather than replayed onto the wrong filesystem: the
			// fail-closed direction, since the host is still in-process
			// and can retry.
			// R12-H2b §2.4: only a live provider WITHOUT an execution
			// requirement envelope is unserializable — a call carrying the
			// envelope is carried forward below with its binding pinned by
			// a row-keyed Continuation owner.
			if diskport.CallCarriesDiskProvider(call) && diskport.RequirementFromCall(call) == nil {
				slog.Error("agent: refusing to durably enqueue a call carrying a caller-supplied disk provider with no execution requirement envelope",
					"session_id", call.SessionID, "logical_call_id", call.LogicalCallID)
				if call.CallOptions.DiskBindingID != "" {
					callErrs[i] = fmt.Errorf("%w: provider-dependent session continuation cannot be durably queued (session=%s)", a.Host.DiskProviderUnavailable(), call.SessionID)
				} else {
					callErrs[i] = fmt.Errorf("%w (session=%s)", diskport.ErrDiskProviderNotDurable, call.SessionID)
				}
				return
			}
			if call.Credentials != nil {
				slog.Error("agent: refusing to durably enqueue a call carrying per-call credentials",
					"session_id", call.SessionID, "logical_call_id", call.LogicalCallID)
				callErrs[i] = fmt.Errorf("%w (session=%s)", diskport.ErrCredentialSetNotDurable, call.SessionID)
				return
			}

			if call.BatchQuestion != nil {
				slog.Error("agent: refusing to durably enqueue a call carrying batch question capability",
					"session_id", call.SessionID, "logical_call_id", call.LogicalCallID)
				callErrs[i] = fmt.Errorf("%w (session=%s)", batchinst.ErrBatchQuestionCapabilityNotDurable, call.SessionID)
				return
			}

			// P2-1: Generate idempotency key from LogicalCallID (stable per logical request)
			// instead of timestamp (which changes on every retry). Fallback to timestamp
			// with warning if LogicalCallID is empty (should not happen in normal flow).
			var idempotencyKey string
			if call.LogicalCallID != "" {
				idempotencyKey = fmt.Sprintf("%s-%s", call.SessionID, call.LogicalCallID)
			} else {
				slog.Warn("agent: LogicalCallID is empty, falling back to timestamp-based idempotency key (non-idempotent retries)",
					"session_id", call.SessionID)
				idempotencyKey = fmt.Sprintf("%s-%d", call.SessionID, time.Now().UnixNano())
			}

			// R12-H2b §2.4: while the durable row waits for the pump, the
			// row-keyed Continuation owner keeps its binding alive. A lost
			// binding means the row could never succeed — refuse here
			// (typed) instead of enqueueing a dead row, mirroring the
			// Layer-1 refusal above.
			var holdRelease func()
			if req := diskport.RequirementFromCall(call); req != nil {
				rel, ok := a.Host.HoldDurableContinuationOwner(req.BindingID, idempotencyKey)
				if !ok {
					slog.Error("agent: refusing to durably enqueue a call whose disk provider binding is already lost",
						"session_id", call.SessionID, "logical_call_id", call.LogicalCallID, "binding_id", req.BindingID)
					callErrs[i] = fmt.Errorf("%w: orphaned call's disk provider binding %s is already lost (session=%s)", a.Host.DiskProviderUnavailable(), req.BindingID, call.SessionID)
					return
				}
				holdRelease = rel
			}

			// Convert to SessionAgentCallData for serialization
			callData := agentcall.ToSessionAgentCallData(call)
			callDataJSON, err := json.Marshal(callData)
			if err != nil {
				slog.Error("agent: failed to serialize call data for durable enqueue",
					"session_id", call.SessionID, "err", err)
				callErrs[i] = fmt.Errorf("failed to serialize call data: %w", err)
				if holdRelease != nil {
					holdRelease()
				}
				return
			}

			// Use a bounded context with timeout for the enqueue operation.
			// We don't inherit the caller's ctx because it may be cancelled (the
			// caller is about to return control up its own call stack). We use
			// context.Background() with a 30-second timeout to ensure the enqueue
			// doesn't hang forever.
			enqueueCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()

			// Durably enqueue the call BEFORE returning control (P0-2 requirement)
			// This ensures the call will eventually be executed even if this goroutine exits
			if enqueueErr := finalize.EnqueueFinalizationCall(enqueueCtx, a.Sessions(), idempotencyKey, call, callDataJSON); enqueueErr != nil {
				// Build safe log fields (SEC-1 fix: never log raw prompt)
				logFields := []any{
					"session_id", call.SessionID,
					"prompt_length", len(call.Prompt),
					"prompt_hash", promptHash(call.Prompt),
					"logical_call_id", call.LogicalCallID,
					"err", enqueueErr,
				}
				// Only add raw prompt in diagnostic mode (opt-in)
				if cliprovider.LogRawPromptEnabled() {
					logFields = append(logFields, "prompt", call.Prompt)
				}

				slog.Error("agent: failed to durably enqueue call for recovery", logFields...)

				// R12-H2b §2.4: the OUTBOX-keyed holder must be acquired
				// BEFORE releasing the original — gh#10e: releasing the
				// original first could prune a sole-owner binding before the
				// replacement exists, leaving the record pinned to a dead
				// provider. Acquire first, then transfer under the OUTBOX id
				// the pump will actually see; if the replacement cannot be
				// acquired, keep the original holder and refuse the fallback.
				// In every other failure path the holders are released so a
				// refused enqueue never leaks the binding pin.

				// P0-3 fix: write to orphan outbox for durability. The outbox provides
				// a minimal durable record that can be recovered by the pump. This
				// is NOT an in-memory execution attempt — we only succeed if we can
				// durably persist the call somewhere.
				//
				// If even the outbox write fails, the call is truly lost and we
				// return an error to the caller (we do NOT mask data loss).
				outboxID := fmt.Sprintf("orphan-%s-%s", call.SessionID, idempotencyKey)
				// P2-2 fix: give the fallback write its OWN fresh 30s budget
				// instead of reusing enqueueCtx. Both tables live in the same
				// database, so a fresh context does not guarantee this write
				// succeeds where the primary one failed -- but reusing
				// enqueueCtx unconditionally guaranteed it could NOT: a
				// primary call that failed by exhausting its own 30s deadline
				// (a hung or locked DB, not a fast constraint/serialization
				// error) handed the fallback an already-expired context, so
				// the very failure class this outbox exists to catch got zero
				// attempt at the fallback. Rooted in context.Background(),
				// matching enqueueCtx's own rationale just above: the caller
				// is about to return control up its own call stack, and this
				// is the last-resort durability net for "we do NOT mask data
				// loss" (see the comment above) -- it must outlive the
				// caller's context the same way the primary enqueue attempt
				// already does, including surviving shutdown of the caller's
				// own request scope. It does NOT need to outlive the pump's
				// entire lifecycle the way run_queue_entry_exec.go's newDBCtx
				// does (see that file's doc for why its outcome writes are
				// even more detached) -- this is a one-shot write on a
				// goroutine that is about to exit either way.
				outboxCtx, outboxCancel := context.WithTimeout(context.Background(), 30*time.Second)
				defer outboxCancel()
				var outboxRelease func()
				if req := diskport.RequirementFromCall(call); req != nil {
					// gh#10e: acquire the OUTBOX-keyed holder BEFORE releasing the
					// original, so a sole-owner binding survives the transfer. If the
					// replacement cannot be acquired, keep the ORIGINAL holder (the
					// primary row id stays the recoverable key) and refuse the fallback
					// instead of persisting a record whose provider is already gone.
					rel, ok := a.Host.HoldDurableContinuationOwner(req.BindingID, outboxID)
					if !ok {
						callErrs[i] = fmt.Errorf("%w: orphan outbox fallback could not retain disk provider binding %s (session=%s); the original row-keyed holder is preserved", a.Host.DiskProviderUnavailable(), req.BindingID, call.SessionID)
						return
					}
					outboxRelease = rel
					if holdRelease != nil {
						holdRelease()
					}
				}
				if outboxErr := a.Sessions().WriteToOrphanOutbox(outboxCtx, outboxID, call.SessionID, callDataJSON); outboxErr != nil {
					logFields := []any{
						"session_id", call.SessionID,
						"prompt_length", len(call.Prompt),
						"prompt_hash", promptHash(call.Prompt),
						"logical_call_id", call.LogicalCallID,
						"outbox_id", outboxID,
						"enqueue_err", enqueueErr,
						"outbox_err", outboxErr,
					}
					if cliprovider.LogRawPromptEnabled() {
						logFields = append(logFields, "prompt", call.Prompt)
					}
					slog.Error("agent: failed to write orphan call to outbox (data loss)", logFields...)
					if outboxRelease != nil {
						outboxRelease()
					}
					callErrs[i] = fmt.Errorf("failed to durably enqueue call and outbox write also failed: %w (enqueue error: %v)", outboxErr, enqueueErr)
					return
				}
				// The outbox write succeeded: its id is now the durable id
				// the pump rebuilds from, so the outbox-keyed holder stays
				// (the pump releases it); the original was released above.
				slog.Warn("agent: call written to orphan outbox for recovery",
					"session_id", call.SessionID,
					"prompt_length", len(call.Prompt),
					"prompt_hash", promptHash(call.Prompt),
					"logical_call_id", call.LogicalCallID,
					"outbox_id", outboxID,
					"enqueue_err", enqueueErr)
				// We still return an error because the primary path failed, but
				// the call is now durably persisted in the outbox and will be
				// recovered by the pump.
				callErrs[i] = fmt.Errorf("failed to durably enqueue call (written to orphan outbox for recovery): %w", enqueueErr)
				return
			}

			slog.Debug("agent: durably enqueued call for pump recovery",
				"session_id", call.SessionID, "idempotency_key", idempotencyKey)
		}()
	}

	// Wait for all enqueues to complete before returning
	wg.Wait()

	// Return first non-nil error, if any
	for _, err := range callErrs {
		if err != nil {
			return err
		}
	}
	return nil
}

// promptHash returns a safe hash of the prompt for logging (never the raw prompt).
// This prevents leaking user data (system prompts, history, secrets) into logs.
// Only used when RUSH_CLIPROVIDER_LOG_RAW_PROMPT is NOT enabled.
//
// Exported as PromptHash (task #114) because the agent root's orphan-outbox
// regression test also reaches it through a thin delegate; the unexported
// promptHash name remains for this package's own call sites.
func promptHash(prompt string) string {
	if prompt == "" {
		return ""
	}
	hash := sha256.Sum256([]byte(prompt))
	return hex.EncodeToString(hash[:])[:16] // First 16 chars of hex hash (enough for collision resistance in logs)
}

// PromptHash is the exported form of promptHash (task #114): the agent
// root's orphan-outbox regression test reaches the safe-log hashing helper
// through its thin package-agent delegate.
func PromptHash(prompt string) string {
	return promptHash(prompt)
}
