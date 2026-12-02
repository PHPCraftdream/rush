package agent

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/PHPCraftdream/rush/internal/agent/runtime/batch/batchexec/batchdispatch"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/batch/batchflow"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/batch/batchlife"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/batch/batchmeta"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/contract/agentcall"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/exec/drainctl"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/modelkit"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/policy/retrycls"
	"github.com/PHPCraftdream/rush/internal/agent/tools"
	"github.com/PHPCraftdream/rush/internal/kit/sys/shell/shellbg"
	"github.com/PHPCraftdream/rush/internal/session"
	"github.com/PHPCraftdream/rush/internal/session/jobbatch"
	core "github.com/PHPCraftdream/rush/internal/session/service"
	coresession "github.com/PHPCraftdream/rush/internal/session/service"
	sessionwake "github.com/PHPCraftdream/rush/internal/session/state/sessionwake"
	"github.com/PHPCraftdream/rush/internal/store/db"
	"github.com/PHPCraftdream/rush/internal/store/message"
	"github.com/google/uuid"
)

// Coordinator-side implementation of tools.AwaitControl — the await_tasks
// tool (#1270): the top-level agent's way to fall asleep while it has live
// work. The tool layer is thin (await_tasks.go); this file owns the state:
// the "until: all" sleep flag in the arbiter (rule 4b of the turn arbiter),
// the optional max_wait once schedule (an uncancelled schedule keeps
// OnceWakeOpen set and would hold the run open, so the pending schedule id
// is remembered and cancelled on every clear path), and the live-work read,
// which reads the batch live reader (batch_nodes only).

var _ tools.AwaitControl = (*coordinator)(nil)

// awaitTasksMaxWaitBounds are await_tasks' max_wait_seconds bounds: a floor
// high enough to be useful and a ceiling of six hours.
const (
	awaitTasksMinWaitSeconds = 60
	awaitTasksMaxWaitSeconds = 21600
)

// workerAwaitBlockCap bounds every worker in-tool wait, with or without
// max_wait: it must stay under the 45m single-tool watchdog (agent.go
// toolExecutionMaxDefault). A var so tests can shrink it.
var workerAwaitBlockCap = 40 * time.Minute

// awaitTasksWorkerPollInterval is the worker path's live-work re-read cadence;
// a package var so tests can shrink it.
var awaitTasksWorkerPollInterval = time.Second

// awaitTasksWorkerSnapshotHook is a test-only synchronization seam. Production
// leaves it nil; callbacks run after each complete legacy snapshot.
var awaitTasksWorkerSnapshotHook atomic.Pointer[func(string, string)]

var (
	awaitTasksWorkerBatchPollIntervalOverride time.Duration
	awaitTasksWorkerBatchWaitCapOverride      time.Duration
	awaitTasksWorkerBatchMinWaitOverride      int
	awaitTasksWorkerBatchMaxWaitOverride      int
)

// Root-private test overrides for the values awaitTasksForBatchWorker injects
// into batchflow.BatchAwaitParams (poll interval, wait cap, min bound, max
// bound). Production leaves them all zero: zero PollInterval/WaitCap falls
// back to the lower batchAwaitPollInterval/batchAwaitWorkerCap defaults, and
// zero MinWaitSeconds/MaxWaitBounds keeps the lower 60..21600 validation
// defaults. Tests set them to shrink timing without exporting any test-only
// production symbol in batchflow.

// Тестовый барьер после первого чтения held-вопросов, не до него.
var awaitTasksWorkerQuestionReadHook atomic.Pointer[func(string, string)]

// AwaitTasks implements tools.AwaitControl. Refuses with a model-safe error
// when nothing is running (open wake schedules do NOT count as work);
// otherwise reports the live rows and, for "all", arms the arbiter's
// sleepAll flag so the launch decision defers turns until the work finishes.
func (c *coordinator) AwaitTasks(ctx context.Context, sessionID, mode string, maxWaitSeconds int) (tools.AwaitTasksResult, error) {
	if bind := coordinatorBatchBindingFor(c); bind == nil || bind.live == nil {
		return tools.AwaitTasksResult{}, errors.New("batch live reader unavailable")
	}
	if maxWaitSeconds != 0 && (maxWaitSeconds < awaitTasksMinWaitSeconds || maxWaitSeconds > awaitTasksMaxWaitSeconds) {
		return tools.AwaitTasksResult{}, fmt.Errorf(
			"max_wait_seconds must be between %d and %d, or omitted",
			awaitTasksMinWaitSeconds, awaitTasksMaxWaitSeconds)
	}
	// A delegated child gets BLOCKING semantics: its turn runs synchronously
	// inside the orchestrator's agent tool call, so a StopTurn-shaped result
	// would falsely report the delegation as finished. Workers block inside
	// the tool call instead; the arbiter is not involved.
	if c.sessions != nil {
		isWorker, err := c.isDurableDelegationChild(ctx, sessionID)
		if err != nil {
			return tools.AwaitTasksResult{}, err
		}
		if isWorker {
			return c.awaitTasksForBatchWorker(ctx, sessionID, mode, maxWaitSeconds)
		}
	}
	bind := coordinatorBatchBindingFor(c)
	waiting := make([]tools.AwaitTaskRef, 0)
	reader := bind.live
	captured := reader.BatchCaptured(ctx, []string{sessionID})
	if !captured.Complete() {
		return tools.AwaitTasksResult{}, errors.New("batch live-work capture incomplete")
	}
	for _, ref := range captured.Refs() {
		level := reader.BatchLevel(ctx, ref, ref.RootID)
		if !level.Complete || level.Disappeared {
			return tools.AwaitTasksResult{}, errors.New("batch level read incomplete")
		}
		for _, node := range level.Subtree {
			if node.Kind != "task" || batchflow.BatchAwaitTerminalState(node.State) {
				continue
			}
			waiting = append(waiting, tools.AwaitTaskRef{ToolName: node.TaskKind, ToolCallID: level.Node.ToolCallID, AgeSeconds: int64(time.Since(node.StartedAt).Seconds()), BatchRootID: ref.RootID, BatchNodeID: node.NodeID})
		}
	}

	// A held child question refuses BOTH modes before any sleep/timer is
	// armed: the parent must answer (inject_agent) rather than sleep past
	// its own child. The tool layer (internal/agent/tools/await_tasks.go)
	// turns any error into NewTextErrorResponse WITHOUT the StopTurn flag,
	// so the refusal stays a model-visible turn-continuing message.
	if refusal := c.heldQuestionAwaitRefusal(ctx, sessionID); refusal != nil {
		return tools.AwaitTasksResult{}, refusal
	}

	if len(waiting) == 0 {
		return tools.AwaitTasksResult{}, errors.New("nothing is running; continue or finish")
	}
	res := tools.AwaitTasksResult{Mode: mode, WaitingFor: waiting}
	var create func() (string, error)
	if maxWaitSeconds > 0 {
		create = func() (string, error) {
			view, err := c.ScheduleWakeOnceDelay(ctx, sessionID, int64(maxWaitSeconds),
				fmt.Sprintf(sessionwake.AwaitTasksMaxWaitPrefix+" %d task(s) may still be running: %s",
					len(waiting), batchlife.AwaitTaskSummary(waiting)))
			return view.ScheduleID, err
		}
	}
	id, err := c.armAwait(ctx, sessionID, mode == "all", create)
	if err != nil {
		return tools.AwaitTasksResult{}, err
	}
	res.MaxWaitScheduleID = id
	return res, nil
}

func batchAwaitNotifyModes(levels session.BatchCapturedLevels) map[session.BatchLiveRef]string {
	modes := make(map[session.BatchLiveRef]string, len(levels.Roots))
	for _, root := range levels.Roots {
		mode := root.Node.Notify.String
		if !root.Node.Notify.Valid || mode == "" {
			mode = batchflow.BatchNotifyAll
		}
		modes[root.Ref] = mode
	}
	return modes
}

func (c *coordinator) awaitTasksForBatchWorker(ctx context.Context, sessionID, mode string, maxWaitSeconds int) (tools.AwaitTasksResult, error) {
	bind := coordinatorBatchBindingFor(c)
	if bind == nil || bind.live == nil {
		return tools.AwaitTasksResult{}, errors.New("batch live reader unavailable")
	}
	var captured session.BatchCapturedRoots
	capturedHook := false
	questionHook := false
	notifyByRef := make(map[session.BatchLiveRef]string)
	result, err := batchflow.BatchAwaitWorker(ctx, batchflow.BatchAwaitParams{
		Mode: mode, MaxWaitSeconds: maxWaitSeconds,
		Capture: func(ctx context.Context) session.BatchCapturedRoots {
			captured = bind.live.BatchCaptured(ctx, []string{sessionID})
			levels := bind.live.BatchCapturedLevel(ctx, captured)
			if !capturedHook {
				capturedHook = true
				if hook := awaitTasksWorkerSnapshotHook.Load(); hook != nil {
					(*hook)(sessionID, mode)
				}
			}
			notifyByRef = batchAwaitNotifyModes(levels)
			return captured
		},
		Levels: func(ctx context.Context) session.BatchCapturedLevels {
			return bind.live.BatchCapturedLevel(ctx, captured)
		},
		NotifyModeOf: func(ref session.BatchLiveRef) string { return notifyByRef[ref] },
		Hints:        func() (<-chan struct{}, func()) { return c.driverHints.Subscribe(sessionID) },
		// Zero overrides fall back to the lower defaults; see the override
		// var block above.
		PollInterval:   awaitTasksWorkerBatchPollIntervalOverride,
		WaitCap:        awaitTasksWorkerBatchWaitCapOverride,
		MinWaitSeconds: awaitTasksWorkerBatchMinWaitOverride,
		MaxWaitBounds:  awaitTasksWorkerBatchMaxWaitOverride,
		// Reaction-independent held-question gate: an unanswered child
		// question (even one marked reacted by the owner's reaction flow)
		// breaks the wait instead of blocking in-tool for up to the 40m cap.
		// unknown facts (capability absent) never gate: nil, nil.
		HeldQuestions: func(ctx context.Context) ([]batchlife.BatchHeldQuestionRoute, error) {
			src, ok := coordinatorBatchCutoverFacts(c).(batchlife.BatchHeldQuestionSource)
			if !ok {
				return nil, nil
			}
			routes, err := src.ActionableHeldQuestions(ctx, sessionID)
			if !questionHook {
				questionHook = true
				if hook := awaitTasksWorkerQuestionReadHook.Load(); hook != nil {
					(*hook)(sessionID, mode)
				}
			}
			return routes, err
		},
	})
	if err != nil {
		return tools.AwaitTasksResult{}, err
	}
	refs := make([]tools.AwaitTaskRef, 0, len(result.Remaining))
	for _, unit := range result.Remaining {
		levels := bind.live.BatchCapturedLevel(ctx, captured)
		for _, root := range levels.Roots {
			if root.Ref == unit.Ref {
				for _, node := range root.Children {
					if node.Kind == "task" && !batchflow.BatchAwaitTerminalState(node.State) {
						refs = append(refs, tools.AwaitTaskRef{ToolName: node.TaskKind, ToolCallID: unit.ToolCallID, AgeSeconds: int64(time.Since(node.StartedAt).Seconds()), BatchRootID: unit.Ref.RootID, BatchNodeID: node.NodeID})
					}
				}
			}
		}
	}
	return tools.AwaitTasksResult{Mode: mode, Blocked: true, TimedOut: result.TimedOut, FinishedCount: result.FinishedCount, WaitingFor: refs}, nil
}

// Background-job completion notices, Phase-4 autonomous idle-resume, and
// busy-state queries: bodies moved to background_component.go (the
// backgroundComponent host pattern); this file keeps the thin coordinator
// delegates.

func (c *coordinator) notifyAsyncCompletion(completion batchdispatch.AsyncCompletion) {
	newBackgroundComponent(c).notifyAsyncCompletion(completion)
}

func (c *coordinator) notifyBackgroundJobDone(sessionID string, sh *shellbg.BackgroundShell) {
	newBackgroundComponent(c).notifyBackgroundJobDone(sessionID, sh)
}

func (c *coordinator) IsBusy() bool {
	return newBackgroundComponent(c).isBusy()
}

func (c *coordinator) IsSessionBusy(sessionID string) bool {
	return newBackgroundComponent(c).isSessionBusy(sessionID)
}

func (c *coordinator) delegatedChildDriven(ctx context.Context, sessionID string) (bool, error) {
	return newBackgroundComponent(c).delegatedChildDriven(ctx, sessionID)
}

func (c *coordinator) notifyOnBackgroundJobDone() bool {
	return newBackgroundComponent(c).notifyOnBackgroundJobDone()
}

func (c *coordinator) persistBGShellCompletion(sessionID, shellID, summary string) (claimed bool) {
	return newBackgroundComponent(c).persistBGShellCompletion(sessionID, shellID, summary)
}

func (c *coordinator) pruneBGShellOverCap(sessionID string) {
	newBackgroundComponent(c).pruneBGShellOverCap(sessionID)
}

func (c *coordinator) bgShellOverCapCount(sessionID string) int {
	return newBackgroundComponent(c).bgShellOverCapCount(sessionID)
}

// stopBatchOwners durably fences local batch roots before issuing best-effort
// executor stops. The fence is authoritative even when cancellation fails.
func (c *coordinator) stopBatchOwners(ids []string) {
	store := batchCutoverReactionStore(c)
	if store == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	targets, err := store.BatchStopOwners(ctx, ids)
	cancel()
	if err != nil {
		slog.Error("coordinator.Cancel: failed to fence batch roots", "owners", ids, "err", err)
		return
	}
	if len(targets) == 0 {
		return
	}
	runtimeRunner, localHost, _ := batchRerunRuntime(c)
	if runtimeRunner == nil {
		return
	}
	stopCtx, stopCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer stopCancel()
	for _, target := range targets {
		if target.Host != "" && (localHost == "" || target.Host != localHost) {
			continue
		}
		if out := batchmeta.CancelCall(stopCtx, runtimeRunner, jobbatch.ID(target.Root)); out.Err != nil {
			// A failed cancellation must leave the durable request pending for retry.
			slog.Error("coordinator.Cancel: batch stop failed", "owner", target.Owner, "root", target.Root, "err", out.Err)
			continue
		}
		answerCtx, answerCancel := context.WithTimeout(context.Background(), 10*time.Second)
		if err := store.BatchAnswerOwnerStop(answerCtx, target); err != nil {
			slog.Error("coordinator.Cancel: failed to answer batch stop", "owner", target.Owner, "root", target.Root, "request_id", target.RequestID, "err", err)
		}
		answerCancel()
	}
}

// Per-invocation call-result identity reporting for internal/app's terminal
// reconciliation (R8-3, round-8 audit).
//
// Terminal reconciliation used to accept ANY assistant row newer than its
// baseline snapshot as this call's own result. A committed A can release
// its session, then a legitimately later B claims it and finishes its OWN
// turn before A's event loop gets around to reconciling -- baseline alone
// cannot tell A's own row apart from B's, since both are "new" relative to
// A's snapshot taken before A's turn started. Scoping reconciliation to the
// assistant message ID THIS runInternal invocation actually produced closes
// that window; the caller's baseline stays an additional filter; this
// closes a different window than R3-1/R7-1's own-ID fixes, which protect
// retry classification inside runInternal, not the app-layer consumer of
// its result.

// CallResultRecorder captures the assistant message ID that ONE runInternal
// invocation (Run/RunWithOverrides/RunWithCredentials, they all funnel
// through it) ultimately produced. Exported because internal/app -- the
// only intended caller -- arms one per ExecuteRun phase and reads it after
// the phase's turn goroutine has returned.
type CallResultRecorder struct {
	mu         sync.Mutex
	id         string
	ids        map[string]struct{}
	generation uint64
	sealed     bool
}

// NewCallResultRecorder returns a recorder that has not yet captured an ID.
func NewCallResultRecorder() *CallResultRecorder { return &CallResultRecorder{} }

// BeginCall clears identity accumulated by an earlier call using the same
// context, as can happen when a durable drain executes several queue rows.
func (r *CallResultRecorder) BeginCall() {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.id = ""
	r.ids = nil
	r.generation++
	r.sealed = false
	r.mu.Unlock()
}

// Seal rejects callbacks that arrive after this call has completed.
func (r *CallResultRecorder) Seal() {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.sealed = true
	r.mu.Unlock()
}

// Capture returns a callback restricted to the current call generation.
func (r *CallResultRecorder) Capture() func(string) {
	if r == nil {
		return func(string) {}
	}
	r.mu.Lock()
	generation := r.generation
	r.mu.Unlock()
	return func(id string) {
		r.mu.Lock()
		defer r.mu.Unlock()
		if id == "" || r.generation != generation || r.sealed {
			return
		}
		r.id = id
		if r.ids == nil {
			r.ids = make(map[string]struct{})
		}
		r.ids[id] = struct{}{}
	}
}

// Owns reports whether id was created by this recorded call.
func (r *CallResultRecorder) Owns(id string) bool {
	if r == nil || id == "" {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	_, ok := r.ids[id]
	return ok
}

// IDs returns the assistant rows created by the current call.
func (r *CallResultRecorder) IDs() map[string]struct{} {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	ids := make(map[string]struct{}, len(r.ids))
	for id := range r.ids {
		ids[id] = struct{}{}
	}
	return ids
}

// RecordConfirmed adopts an identity confirmed by a durable queue execution.
func (r *CallResultRecorder) RecordConfirmed(id string) {
	if r == nil || id == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.ids == nil {
		r.ids = make(map[string]struct{})
	}
	r.id = id
	r.ids[id] = struct{}{}
}

// Resolve reads the captured ID ("" if runInternal never reached the point
// of recording one, e.g. an early refusal before any message was created).
// internal/app calls this only after the turn goroutine that was handed
// this recorder's ctx has returned -- the channel send that reports that
// completion is itself a happens-before edge, so no additional
// synchronization beyond the mutex is required.
func (r *CallResultRecorder) Resolve() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.id
}

type callResultRecorderCtxKey struct{}

// WithCallResultRecorder arms rec as the call-result recorder for the
// DIRECT runInternal invocation ctx is handed to. internal/app is the only
// intended caller.
func WithCallResultRecorder(ctx context.Context, rec *CallResultRecorder) context.Context {
	return context.WithValue(ctx, callResultRecorderCtxKey{}, rec)
}

// callResultRecorderFrom returns the recorder armed on ctx, or nil when the
// caller did not arm one (every non-ExecuteRun caller: interrupt replay,
// compaction, sub-agent delegation).
func callResultRecorderFrom(ctx context.Context) *CallResultRecorder {
	rec, _ := ctx.Value(callResultRecorderCtxKey{}).(*CallResultRecorder)
	return rec
}

// withoutCallResultRecorder detaches any recorder from ctx so a nested
// runInternal reached through this turn's tools (a sub-agent's child
// session shares ctx) observes nil and cannot overwrite the top-level
// caller's own captured ID with a child session's unrelated message.
func withoutCallResultRecorder(ctx context.Context) context.Context {
	return context.WithValue(ctx, callResultRecorderCtxKey{}, (*CallResultRecorder)(nil))
}

// ExternalInterruptSource обслуживает interrupt между ходами CLI-драйвера.
type ExternalInterruptSource interface {
	PollExternalInterrupt(context.Context, string, func() error) (string, error)
}

func (c *coordinator) PollExternalInterrupt(ctx context.Context, sessionID string, beforeDelivery func() error) (string, error) {
	if !c.driverHints.IsExternalDriver(sessionID) || c.IsSessionBusy(sessionID) {
		return "", nil
	}
	tickCtx, cancel := context.WithTimeout(ctx, interruptTickOperationTimeout)
	defer cancel()
	var messageID string
	// Существующий atomic consume/enqueue сохраняет generation и policy fences.
	fired, err := c.handleInterruptTickObserved(tickCtx, sessionID, func(id string) { messageID = id }, beforeDelivery)
	if fired {
		c.clearSleepAll(sessionID)
		c.driverHints.BumpHint(sessionID)
	}
	return messageID, err
}

// recreatePendingInjectRow recreates a pending_injects row for future retry
// (helper for startDetachedRun error path, P0-2 fix). Uses a bounded context
// (WithoutCancel + timeout) to ensure recovery writes have a chance even if
// the calling context is being canceled.
//
// Returns the error from recreation (or nil on success) so the caller can surface it.
func (c *coordinator) recreatePendingInjectRow(originalCtx context.Context, call SessionAgentCall) error {
	// Bounded context: disconnect from caller cancellation but enforce a timeout
	recoveryCtx, cancel := context.WithTimeout(context.WithoutCancel(originalCtx), 10*time.Second)
	defer cancel()

	slog.Debug("coordinator: attempting to recreate pending_injects row",
		"inject_id", call.InjectID, "session_id", call.SessionID, "message_id", call.ExistingMessageID)
	// Get the message content to recreate the row.
	msg, getErr := c.messages.Get(recoveryCtx, call.ExistingMessageID)
	if getErr != nil {
		slog.Error("coordinator: failed to recreate pending_injects row (could not get message)",
			"inject_id", call.InjectID, "message_id", call.ExistingMessageID, "err", getErr)
		return fmt.Errorf("could not get message for recreation: %w", getErr)
	}
	inject := core.PendingInject{
		ID:        uuid.New().String(), // Generate new ID to avoid UNIQUE constraint
		SessionID: call.SessionID,
		MessageID: call.ExistingMessageID,
		Content:   msg.FullText(),
		Interrupt: true,
	}
	createErr := c.sessions.CreatePendingInject(recoveryCtx, inject)
	if createErr != nil {
		slog.Error("coordinator: failed to recreate pending_injects row",
			"inject_id", call.InjectID, "err", createErr)
		return fmt.Errorf("failed to recreate pending_injects row: %w", createErr)
	}
	slog.Info("coordinator: successfully recreated pending_injects row for future retry",
		"new_inject_id", inject.ID, "old_inject_id", call.InjectID)
	return nil
}

// restorePendingInjectRow puts back the exact row consumed before a stale
// snapshot was rejected. Retaining its ID and creation time makes a retry
// idempotent and preserves FIFO ordering; a competing consumer is detected by
// DeleteInterruptInject returning sql.ErrNoRows before this function runs.
func (c *coordinator) restorePendingInjectRow(originalCtx context.Context, pi *core.PendingInject) error {
	recoveryCtx, cancel := context.WithTimeout(context.WithoutCancel(originalCtx), 10*time.Second)
	defer cancel()
	if err := c.sessions.CreatePendingInject(recoveryCtx, *pi); err != nil {
		return fmt.Errorf("failed to restore pending_injects row %q: %w", pi.ID, err)
	}
	return nil
}

// reconcileInterruptInjectEnqueue uses a bounded recovery context because the
// ticker's context can be canceled immediately after a generation loses the
// delivery race. The candidate and source row must still be reconciled then.
func (c *coordinator) reconcileInterruptInjectEnqueue(originalCtx context.Context, pi core.PendingInject, idempotencyKey string) error {
	recoveryCtx, cancel := context.WithTimeout(context.WithoutCancel(originalCtx), 10*time.Second)
	defer cancel()
	if err := c.sessions.ReconcileInterruptInjectEnqueue(recoveryCtx, pi, idempotencyKey); err != nil {
		return err
	}
	return nil
}

// InjectMessage — see Coordinator interface.
func (c *coordinator) InjectMessage(ctx context.Context, sessionID, prompt string, attachments ...message.Attachment) (message.Message, error) {
	if err := c.readyWg.Wait(); err != nil {
		return message.Message{}, err
	}

	// Resolve the session's model configuration before building the call.
	pinned, err := c.resolveSessionModels(ctx, sessionID)
	if err != nil {
		return message.Message{}, fmt.Errorf("failed to resolve session models for inject: %w", err)
	}

	call, err := c.buildCall(ctx, sessionID, prompt, pinned, attachments)
	if err != nil {
		return message.Message{}, err
	}
	// Task #1054: see Cancel's identical reasoning above -- a delegated
	// child session's injectIfBusy merge must land on the mailbox its own
	// driver actually owns.
	return c.agentFor(sessionID).InjectMessage(ctx, call)
}

// ---- Coordinator rate-limit wait budget (from coordinator_retry_classify.go,
// lane agentretry). The wait schedule (base/max) moved to
// runtime/policy/retrycls; only budget consumption stays at the root.
// Rate-limit (429 non-quota) wait budget for the coordinator retry loop.

var errRateLimitBudgetExhausted = errors.New("coordinator: rate limit retry budget exhausted")

// Budget consumption for waitRateLimit stays at the root; the wait schedule
// (base/max) moved to retrycls (guarded SetRateLimitScheduleForTest).
var (
	rateLimitBudget   = 30 * time.Minute
	rateLimitWaitTick = 500 * time.Millisecond
)

// waitRateLimit sleeps out wait in tick-sized steps, returning early on ctx
// cancellation. While live tree work exists the budget does not consume;
// once it stops, remaining budget below rateLimitBudget is all that's left,
// and exhausting it fails with errRateLimitBudgetExhausted.
func (c *coordinator) waitRateLimit(ctx context.Context, sessionID string, wait time.Duration, spent *time.Duration) error {
	remaining := wait
	for remaining > 0 {
		live := c.hasLiveTreeWork(sessionID)
		if !live && *spent >= rateLimitBudget {
			return errRateLimitBudgetExhausted
		}
		step := rateLimitWaitTick
		if step > remaining {
			step = remaining
		}
		if !live && rateLimitBudget-*spent < step {
			step = rateLimitBudget - *spent
		}
		timer := time.NewTimer(step)
		if observe, ok := retrycls.RateLimitWaitObservationFrom(ctx); ok {
			observe()
		}
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
		if !live {
			*spent += step
		}
		remaining -= step
	}
	return nil
}

// RateLimitNotifier is the optional coordinator extension the app installs
// to surface each provider rate-limit wait to the operator.
type RateLimitNotifier interface {
	SetRateLimitNotify(f func(sessionID string, until time.Time, attempt int))
}

// SetRateLimitNotify installs the per-wait callback.
func (c *coordinator) SetRateLimitNotify(f func(sessionID string, until time.Time, attempt int)) {
	if f == nil {
		return
	}
	c.rateLimitNotify.Store(&f)
}

// notifyRateLimitWait invokes the installed callback, if any.
func (c *coordinator) notifyRateLimitWait(sessionID string, until time.Time, attempt int) {
	if f := c.rateLimitNotify.Load(); f != nil {
		(*f)(sessionID, until, attempt)
	}
}

// notifyRateLimitWaitContext reports one provider rate-limit wait to the
// run's own sink when it has one, falling back to the legacy app-installed
// callback otherwise. Same line format the removed app-wide callback wrote.
func (c *coordinator) notifyRateLimitWaitContext(ctx context.Context, sessionID string, until time.Time, attempt int) {
	if w := RateLimitNotifySinkFrom(ctx); w != nil {
		fmt.Fprintf(w, "rush run: session %q waiting for provider rate limit until %s (attempt %d)\n",
			sessionID, until.Format("15:04"), attempt)
		return
	}
	c.notifyRateLimitWait(sessionID, until, attempt)
}

// ---- moved from root drain_component.go (file removed; bodies and comments verbatim; db/modelkit/drainctl imports added; service-package alias spelled `session` per this file's imports) ----

// drainHost is the narrow coordinator surface the drain/reaction/arbiter
// component needs (the wakeComponent pattern: the component never holds the
// raw *coordinator, only this host).
type drainHost interface {
	coordinatorIsNil() bool
	arbiter() *arbiter
	driverHints() *batchDriverHints
	sessionNoticeStore() *session.SessionNoticeStore
	driverMarkerStore() batchflow.BatchDriverClaimer
	sessionsService() coresession.Service
	persistentMode() bool
	backgroundPendingCompletions(sessionID string) bool
	// chainGuardMarker executes the reaction-chain guard's marker half, moved
	// to the child reaction component (#114).
	chainGuardMarker(ctx context.Context, sessionID string)
	openOnceWakeSchedules(ctx context.Context, sessionID string) ([]db.WakeSchedule, error)
	startRecheckTicker()
	batchCutoverFacts() BatchCutoverFacts
	batchCutoverReactionStore() *session.BatchStore
	readTurnFactsBatch(ctx context.Context, facts BatchCutoverFacts, sessionID string, f TurnFacts) (TurnFacts, error)
	recoverBatchScopeDeadCandidates(ctx context.Context, sessionID string)
	clearSleepAll(sessionID string)
	addToRecheckSet(sessionID string)
	isUnauthorized(err error) bool
	refreshAfterUnauthorized(ctx context.Context, providerID string) bool
	publishReauthenticate(providerID string)
}

type (
	drainComponent       struct{ host drainHost }
	coordinatorDrainHost struct{ coordinator *coordinator }
)

func newDrainComponent(c *coordinator) *drainComponent {
	return &drainComponent{host: coordinatorDrainHost{coordinator: c}}
}

func (h coordinatorDrainHost) coordinatorIsNil() bool { return h.coordinator == nil }
func (h coordinatorDrainHost) arbiter() *arbiter      { return &h.coordinator.arb }
func (h coordinatorDrainHost) driverHints() *batchDriverHints {
	return h.coordinator.driverHints
}

func (h coordinatorDrainHost) sessionNoticeStore() *session.SessionNoticeStore {
	return h.coordinator.sessionNoticeStore()
}

func (h coordinatorDrainHost) driverMarkerStore() batchflow.BatchDriverClaimer {
	return newBatchCutoverGlueComponent(h.coordinator).driverMarkerStore()
}

func (h coordinatorDrainHost) sessionsService() coresession.Service { return h.coordinator.sessions }

func (h coordinatorDrainHost) persistentMode() bool { return h.coordinator.persistentMode.Load() }

func (h coordinatorDrainHost) backgroundPendingCompletions(sessionID string) bool {
	return h.coordinator.background != nil && h.coordinator.background.PendingCompletionsOwned(sessionID) > 0
}

func (h coordinatorDrainHost) openOnceWakeSchedules(ctx context.Context, sessionID string) ([]db.WakeSchedule, error) {
	return h.coordinator.openOnceWakeSchedules(ctx, sessionID)
}
func (h coordinatorDrainHost) startRecheckTicker() { h.coordinator.StartRecheckTicker() }
func (h coordinatorDrainHost) chainGuardMarker(ctx context.Context, sessionID string) {
	newReactionComponent(h.coordinator).ChainGuardMarker(ctx, sessionID)
}

func (h coordinatorDrainHost) batchCutoverFacts() BatchCutoverFacts {
	return coordinatorBatchCutoverFacts(h.coordinator)
}

func (h coordinatorDrainHost) batchCutoverReactionStore() *session.BatchStore {
	return batchCutoverReactionStore(h.coordinator)
}

func (h coordinatorDrainHost) readTurnFactsBatch(ctx context.Context, facts BatchCutoverFacts, sessionID string, f TurnFacts) (TurnFacts, error) {
	return h.coordinator.readTurnFactsBatch(ctx, facts, sessionID, f)
}

func (h coordinatorDrainHost) recoverBatchScopeDeadCandidates(ctx context.Context, sessionID string) {
	recoverBatchScopeDeadCandidates(ctx, h.coordinator, sessionID)
}

func (h coordinatorDrainHost) clearSleepAll(sessionID string) { h.coordinator.clearSleepAll(sessionID) }

func (h coordinatorDrainHost) addToRecheckSet(sessionID string) {
	h.coordinator.addToRecheckSet(sessionID)
}

func (h coordinatorDrainHost) isUnauthorized(err error) bool {
	return modelkit.IsUnauthorized(err)
}

func (h coordinatorDrainHost) refreshAfterUnauthorized(ctx context.Context, providerID string) bool {
	return h.coordinator.refreshAfterUnauthorized(ctx, providerID)
}

func (h coordinatorDrainHost) publishReauthenticate(providerID string) {
	h.coordinator.publishReauthenticate(providerID)
}

// drainAttemptExempt and the account/verdict/terminal/pacing bodies moved to
// drainctl (AccountAttempt, ExecuteAccountVerdict, AttemptTerminal,
// NoteDrainRefused, PaceUnreacted), and the drainComponent's accounting /
// refusal / pacing / delegation / bg-shell methods moved to the child
// drainctl.DrainComponent over the child-owned DrainPort; what stays here
// are the record-level sessionAgent epilogue, the coordinator delegates and
// the root-implemented port adapter below.

// coordinatorDrainCtlPort is the root-implemented adapter: the unexported
// drainHost surface, spelled with the child DrainPort's exported member
// names, folded here (no new root file, no shim package). It satisfies
// drainctl.DrainPort structurally.
type coordinatorDrainCtlPort struct{ host drainHost }

func (h coordinatorDrainCtlPort) CoordinatorIsNil() bool { return h.host.coordinatorIsNil() }
func (h coordinatorDrainCtlPort) Arbiter() *drainctl.Arbiter {
	return h.host.arbiter()
}

func (h coordinatorDrainCtlPort) SessionsService() coresession.Service {
	return h.host.sessionsService()
}

func (h coordinatorDrainCtlPort) BatchCutoverFacts() agentcall.BatchCutoverFacts {
	return h.host.batchCutoverFacts()
}

func (h coordinatorDrainCtlPort) AddToRecheckSet(sessionID string) {
	h.host.addToRecheckSet(sessionID)
}

func (h coordinatorDrainCtlPort) IsExternalDriver(sessionID string) bool {
	return h.host.driverHints().IsExternalDriver(sessionID)
}

func (h coordinatorDrainCtlPort) HintSeqOf(sessionID string) uint64 {
	return h.host.driverHints().HintSeqOf(sessionID)
}

func (h coordinatorDrainCtlPort) IsUnauthorized(err error) bool {
	return h.host.isUnauthorized(err)
}

func (h coordinatorDrainCtlPort) RefreshAfterUnauthorized(ctx context.Context, providerID string) bool {
	return h.host.refreshAfterUnauthorized(ctx, providerID)
}

func (h coordinatorDrainCtlPort) PublishReauthenticate(providerID string) {
	h.host.publishReauthenticate(providerID)
}

func (h coordinatorDrainCtlPort) RedactURLs(s string) string { return modelkit.RedactNetworkURLs(s) }

// newDrainCtlComponentFromHost builds the child drain component over the
// root host adapter; RedactURLs is injected because modelkit sits above the
// drainctl package (drainctl -> modelkit -> batchflow -> batchlife ->
// drainctl would be an import cycle).
func newDrainCtlComponentFromHost(h drainHost) *drainctl.DrainComponent {
	return &drainctl.DrainComponent{Port: coordinatorDrainCtlPort{host: h}, RedactURLs: modelkit.RedactNetworkURLs}
}
