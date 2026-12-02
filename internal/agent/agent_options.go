package agent

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"charm.land/fantasy"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/batch/batchcore/finalize"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/batch/batchinst/gate"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/contract/agentcall"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/exec/drainctl"
	mailboxpkg "github.com/PHPCraftdream/rush/internal/agent/runtime/exec/mailbox"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/exec/titlegen"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/exec/turnstep"
	callbeat "github.com/PHPCraftdream/rush/internal/agent/runtime/policy/callbeat"
	usagepolicy "github.com/PHPCraftdream/rush/internal/agent/runtime/policy/usage"
	"github.com/PHPCraftdream/rush/internal/agent/safety/notify"
	"github.com/PHPCraftdream/rush/internal/agent/safety/permission"
	"github.com/PHPCraftdream/rush/internal/config"
	"github.com/PHPCraftdream/rush/internal/kit/sync/pubsub"
	sessionlock "github.com/PHPCraftdream/rush/internal/session/proc/sessionlock"
	coresession "github.com/PHPCraftdream/rush/internal/session/service"
	"github.com/PHPCraftdream/rush/internal/store/message"
)

type SessionAgentOptions struct {
	StopToolGrace        time.Duration
	SmartModel           Model
	FastModel            Model
	SystemPromptPrefix   string
	SystemPrompt         string
	IsSubAgent           bool
	DisableAutoSummarize bool
	IsYolo               bool
	Sessions             coresession.Service
	Messages             message.Service
	Tools                []fantasy.AgentTool
	// Coord is the owning coordinator (batch facts, reaction store, notice
	// pull route through it). Nil on bare fixtures.
	Coord agentcall.CoordinatorPort
	// OnSessionIdle -- see sessionAgent.onSessionIdle's doc. Nil in every
	// test that builds a bare sessionAgent directly (no coordinator to
	// notify).
	OnSessionIdle func(sessionID string)
	// Config is the MCP ownership scope for this agent. MCP runtime state is
	// process-wide, so every turn filters registry-derived instructions by
	// this consuming ConfigStore.
	Config *config.ConfigStore
	Notify pubsub.Publisher[notify.Notification]
	// StreamIdleTimeout overrides streamIdleTimeoutDefault when > 0.
	// Plumbed from Options.StreamIdleTimeoutSeconds in the coordinator.
	StreamIdleTimeout time.Duration
	// TitleJoinGrace overrides titlegen.JoinGrace (formerly the agent root
	// package's titleJoinGrace const)
	// (10s) when > 0. Test-only seam (task #454) — production callers leave
	// this unset.
	TitleJoinGrace time.Duration
	// CancelAllGrace overrides CancelAll's own 5s runWg.Wait grace period
	// when > 0. Test-only seam (task #454) — production callers leave this
	// unset.
	CancelAllGrace time.Duration
	// DataDirectory is the absolute path to .rush/. Used by Run() to
	// acquire an inter-process file lock per session (prevents two
	// rush processes from accidentally working on the same session
	// id — see internal/session/lock.go).
	DataDirectory string
	// CheckpointInterval controls how often in-progress streaming
	// text is flushed to the DB mid-step. When > 0, a coalescing
	// ticker writes the in-memory Parts to the message row (with
	// finished_at still NULL) at most once per interval — but only
	// when Parts have actually changed since the last flush. This
	// bounds the text lost to a SIGTERM during final composition.
	// 0 (default) disables mid-stream checkpointing entirely.
	// Fork patch: batch 8 — see CHANGELOG.fork.md section 6.
	CheckpointInterval time.Duration
	// TimeoutExtendsOnProgress, when true, makes the stream watchdog
	// reset its deadline every time streaming progress occurs. This
	// prevents killing healthy long compositions. Default: false.
	// Fork patch: batch 8.
	TimeoutExtendsOnProgress bool
	// TimeoutHardCap is the maximum wall-clock time the watchdog will
	// allow even with continuous progress. Default: 0 (no cap, but
	// callers typically set 4x the idle timeout when extending).
	// Fork patch: batch 8.
	TimeoutHardCap time.Duration
	// ToolMaxDuration bounds the watchdog's tool-pause (never-freeze
	// backstop). Past it the watchdog fires with a "tool timeout" reason
	// so the turn ends instead of hanging on a stuck tool. 0 = use the
	// built-in toolExecutionMaxDefault (45m), applied uniformly to every
	// tool including sub-agent delegations. Explicitly set (> 0), this
	// ALWAYS wins over the built-in default — plumbed from
	// Options.StreamToolTimeoutSeconds in the coordinator.
	ToolMaxDuration time.Duration
	// ToolCleanupGrace overrides the resolved grace when > 0 — the buffer
	// added on top of the resolved tool-max-duration before the watchdog
	// force-cancels a tool-in-flight, giving a nested (child) watchdog
	// inside an `agent`-tool delegation a chance to fire on its own cap and
	// unwind cleanly first. See toolCleanupGraceDefault's and
	// effectiveToolCleanupGrace's docs for the full rationale. 0 = no
	// explicit override: the built-in default (toolCleanupGraceDefault)
	// applies only to a top-level (non-sub-agent) session; a sub-agent
	// session gets 0 (no grace) by default, since it can never itself be
	// waiting on a nested delegation (task #205). Primarily exposed for
	// tests that want a short, non-zero grace instead of waiting out the
	// real default.
	ToolCleanupGrace time.Duration
	// SessionPreambleMaxDuration overrides sessionPreambleMaxDurationDefault
	// when > 0 — the bound on Run()'s DB preamble before the stream watchdog
	// starts. See sessionPreambleMaxDurationDefault's doc for the full
	// rationale. 0 = use the built-in default; primarily exposed for tests
	// that want a short bound instead of waiting out the real one.
	SessionPreambleMaxDuration time.Duration
	// diskCaps is the coordinator's App-owned capability manager
	// (R12-H2b §2.4), wired unexported at construction: the durable enqueue
	// producer on this agent (restartOrphanedWithRetry) holds row-keyed
	// Continuation owners through it. Nil on bare fixtures — those never
	// enqueue provider-carrying calls.
	diskCaps *DiskProviderRegistry
	// TitleGenerationMaxDuration overrides titlegen.MaxDurationDefault
	// when > 0 — the bound on the background title-generation goroutine. See
	// titlegen.MaxDurationDefault's doc for the full rationale. 0 = use
	// the built-in default; primarily exposed for tests that want a short
	// bound instead of waiting out the real one.
	TitleGenerationMaxDuration time.Duration
	// StreamWatchdogTick overrides streamWatchdogTick when > 0 — the interval
	// at which the stream watchdog checks for stalls. 0 = use the built-in
	// default (30s); primarily exposed for tests that need fast watchdog
	// behavior (e.g., P2_3 regression tests).
	StreamWatchdogTick time.Duration
	// LockOptions allows tests to inject options into SessionLock acquisition
	// (e.g., WithClearHolderMetadataFn for hung cleanup tests). Passed to
	// session.TryAcquireSessionLockWithOptions when the agent acquires
	// inter-process locks. Primarily exposed for regression tests like
	// TestP0_338_FinalizerReachableDespiteHungCleanup.
	LockOptions []sessionlock.LockOption
	// RunAllowlists, when non-nil, lets the turn loop activate each call's
	// carried restricted-run policy (SessionAgentCall.RunAllowlist) at
	// turn start and clear it at loop end (R3-4). Nil (tests, bare
	// fixtures) disables the mechanism entirely — no session entry is
	// ever armed.
	RunAllowlists permission.SessionRunAllowlistManager
	// RestrictedRuns is the final dispatch gate for per-call tool allowlists.
	RestrictedRuns permission.RestrictedRunAuthorizer
}

const stopToolGraceDefault = 5 * time.Second

func (a *sessionAgent) effectiveStopToolGrace() time.Duration {
	if a.stopToolGrace > 0 {
		return a.stopToolGrace
	}
	return stopToolGraceDefault
}

// Effective timeout and duration resolution: these helpers fold the agent's
// configured overrides (SessionAgentOptions fields, SetTimeoutOptions) onto
// the package-level defaults, one resolved value per Run()/runTurn() call.
// SetTimeoutOptions configures the stream watchdog deadline extension.
// Fork patch: batch 8.
func (a *sessionAgent) SetTimeoutOptions(extendsOnProgress bool, hardCap time.Duration) {
	a.timeoutExtendsOnProgress = extendsOnProgress
	a.timeoutHardCap = hardCap
}

// effectiveToolMaxDuration resolves the stream watchdog's never-freeze
// backstop (the max wall-clock a single tool may run while the watchdog is
// paused between OnToolCall/OnToolResult) for THIS Run() call. One value
// applies to every tool, including a sub-agent delegation via the "agent"
// tool — see toolExecutionMaxDefault's doc for why a plain/orchestrator
// split was removed in favor of a single generous cap. Precedence:
//
//  1. toolExecutionMaxDefault (45m) — the baseline.
//  2. a.toolMaxDuration (> 0) — the EXPLICIT OPERATOR OVERRIDE, from
//     Options.StreamToolTimeoutSeconds. Applied last, unconditionally, so
//     it always wins over (1) in either direction.
func (a *sessionAgent) effectiveToolMaxDuration() time.Duration {
	toolMaxDuration := toolExecutionMaxDefault
	if a.toolMaxDuration > 0 {
		toolMaxDuration = a.toolMaxDuration
	}
	return toolMaxDuration
}

// effectiveToolCleanupGrace resolves the buffer added on top of
// effectiveToolMaxDuration before the stream watchdog force-cancels a
// tool-in-flight. See toolCleanupGraceDefault's doc for why this exists.
// Precedence:
//
//  1. a.toolCleanupGrace (> 0) — an EXPLICIT OPERATOR OVERRIDE (or test
//     override via SessionAgentOptions.ToolCleanupGrace). Checked FIRST and
//     applied unconditionally, so it wins even for a sub-agent that
//     explicitly opts back in.
//  2. Otherwise: toolCleanupGraceDefault (90s) for a top-level (non-sub-agent)
//     session, or 0 (no grace) for a sub-agent session.
//
// Fork patch, task #205 (reopens #200): the grace exists ONLY to let a
// nested (child) sub-agent watchdog fire on its OWN cap and unwind cleanly
// before the PARENT's watchdog (whose clock started earlier — at OnToolCall
// for the `agent`-tool delegation, before the child's own turn has even
// begun executing) force-cancels genCtx out from under it. Giving the
// SAME grace to the sub-agent's own watchdog (task #200's original,
// symmetric fix) defeated that purpose: with identical
// toolMaxDuration+grace on both sides, the 90s cancels out of the
// "child must fire before parent" inequality algebraically, so the
// parent's unconditional head start remained the only deciding factor and
// it still always won the race. A sub-agent can never itself be waiting on
// a nested `agent`-tool delegation — the `agent` tool is excluded from
// workerToolNames for sub-agents (see coordinator.go's
// buildToolsAgentConfig/workerToolNames), so a sub-agent is always the
// deepest watchdog in the chain and never needs runway for a nested one to
// go first. Only a top-level (!isSubAgent) session's watchdog is ever the
// one waiting on a delegation, so only it gets the default grace.
func (a *sessionAgent) effectiveToolCleanupGrace() time.Duration {
	if a.toolCleanupGrace > 0 {
		return a.toolCleanupGrace
	}
	if a.isSubAgent {
		return 0
	}
	return toolCleanupGraceDefault
}

// effectiveSessionPreambleMaxDuration resolves the bound on Run()'s DB
// preamble (sessions.Get, getSessionMessages, createUserMessage) for THIS
// agent. See sessionPreambleMaxDurationDefault's doc for why this exists.
// 0 falls back to the default.
func (a *sessionAgent) effectiveSessionPreambleMaxDuration() time.Duration {
	sessionPreambleMaxDuration := sessionPreambleMaxDurationDefault
	if a.sessionPreambleMaxDuration > 0 {
		sessionPreambleMaxDuration = a.sessionPreambleMaxDuration
	}
	return sessionPreambleMaxDuration
}

// effectiveTitleGenerationMaxDuration resolves the bound on the background
// title-generation goroutine for THIS agent. See
// titlegen.MaxDurationDefault's doc for why this exists. 0 falls back
// to the default.
func (a *sessionAgent) effectiveTitleGenerationMaxDuration() time.Duration {
	titleGenerationMaxDuration := titlegen.MaxDurationDefault
	if a.titleGenerationMaxDuration > 0 {
		titleGenerationMaxDuration = a.titleGenerationMaxDuration
	}
	return titleGenerationMaxDuration
}

// effectiveStreamWatchdogTick resolves the interval at which the stream
// watchdog checks for stalls for THIS agent. 0 falls back to the default
// (streamWatchdogTick, 30s). Primarily exposed for tests that need fast
// watchdog behavior (e.g., P2_3 regression tests).
func (a *sessionAgent) effectiveStreamWatchdogTick() time.Duration {
	tick := streamWatchdogTick
	if a.streamWatchdogTick > 0 {
		tick = a.streamWatchdogTick
	}
	return tick
}

// watchdogTimeoutPolicyForCall resolves the stream watchdog's
// (extendsOnProgress, hardCap) policy for one call: the call's own values
// when it carries a TimeoutOptionsSet CallOptions (even all-zero — a
// deliberate policy, R3-6), otherwise the sessionAgent's shared
// SetTimeoutOptions fields for legacy callers.
func (a *sessionAgent) watchdogTimeoutPolicyForCall(call *CallOptions) (extendsOnProgress bool, hardCap time.Duration) {
	if call != nil && call.TimeoutOptionsSet {
		return call.TimeoutExtendsOnProgress, call.TimeoutHardCap
	}
	return a.timeoutExtendsOnProgress, a.timeoutHardCap
}

// effectiveIdleTimeoutForCall resolves the per-turn stream watchdog's
// idle-stall threshold: the call's own override when positive, otherwise
// the sessionAgent's shared streamIdleTimeout, otherwise
// streamIdleTimeoutDefault. Mirrors watchdogTimeoutPolicyForCall's
// call-wins-over-shared-state precedence.
func (a *sessionAgent) effectiveIdleTimeoutForCall(call *CallOptions) time.Duration {
	if call != nil && call.IdleTimeout > 0 {
		return call.IdleTimeout
	}
	if a.streamIdleTimeout > 0 {
		return a.streamIdleTimeout
	}
	return streamIdleTimeoutDefault
}

// NewFinalizationBindScopeHook builds the driver-start BindScope hook (lane
// L4). The returned hook binds the finalization scope of one logical call
// from an already trusted capability: it resolves the call identity through
// finalizationLogicalIdentity, refuses any conflict with that capability
// (fail-closed), and installs the trusted authorities in the driver registry
// through bindFinalizationDriverCall. A call without bound authorities is
// inert and reports no error, matching the legacy flag-off behavior.
//
// The hook must be invoked in the frozen S1 order: after
// restoreFinalizationCallContext validated the carried capability, and
// before the first provider step. It never duplicates or replaces that
// restore, and it changes identity transport only: frozen policy,
// credentials, tools, budgets and model settings stay untouched.
func NewFinalizationBindScopeHook(agent *sessionAgent) func(context.Context, SessionAgentCall) error {
	return func(ctx context.Context, call SessionAgentCall) error {
		if call.FinalizationAuthorities.Requirement() == nil {
			return nil
		}
		if agent == nil {
			return coresession.ErrAgentFinalizationDriverUnavailable
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		trusted, err := finalize.FinalizationLogicalIdentity(call.FinalizationAuthorities, call.SessionID, call.LogicalCallID)
		if err != nil {
			return err
		}
		if trusted != call.LogicalCallID {
			return coresession.ErrAgentFinalizationChanged
		}
		return agent.bindFinalizationDriverCall(call)
	}
}

// restoreFinalizationCallContext preserves trusted capabilities across mailbox
// handoffs without deriving authority from a session ID or driver generation.
func (a *sessionAgent) restoreFinalizationCallContext(ctx context.Context, call *SessionAgentCall) (context.Context, error) {
	if call == nil {
		return nil, gate.ErrFinalizationFactsUnavailable
	}
	guardCtx, cancel := context.WithTimeout(ctx, a.effectiveSessionPreambleMaxDuration())
	defer cancel()
	validated, err := call.FinalizationAuthorities.RestoreCall(guardCtx, call.SessionID, call.LogicalCallID)
	if err != nil {
		return nil, err
	}
	call.FinalizationAuthorities = coresession.CaptureAgentFinalizationContext(validated)
	// Preserve the caller's lifetime, not the bounded validation context.
	return call.FinalizationAuthorities.Restore(ctx)
}

// bindFinalizationIdentity changes only identity transport, not frozen policy,
// credentials, tools, budgets, model settings or construction owners.
func (a *sessionAgent) bindFinalizationDriverCall(call SessionAgentCall) error {
	requirement := call.FinalizationAuthorities.Requirement()
	if requirement == nil {
		return nil
	}
	for _, identity := range requirement.Authorities {
		if identity.SessionID != call.SessionID {
			continue
		}
		if call.DriverGeneration == 0 {
			if identity.NodeID != "" || call.FinalizationAuthorities.RequiresManagedDriver() || a.isSubAgent {
				return coresession.ErrAgentFinalizationDriverUnavailable
			}
			return nil
		}
		if a.coord == nil {
			return coresession.ErrAgentFinalizationDriverUnavailable
		}
		drivers := a.coord.SubAgentDrivers()
		if drivers == nil {
			return coresession.ErrAgentFinalizationDriverUnavailable
		}
		return drivers.BindFinalizationIdentity(a, call)
	}
	return nil
}

// rootFinalizationGeneration is the durable generation of a root run's
// finalization record: one root incarnation, generation 1.
const rootFinalizationGeneration = 1

// startExecution is the Run entry (agent_run.go): the root bind, then the
// wiring's driver start. A nil wiring (flag off) is the no-op pass-through:
// the context, the call and a no-op cleanup come back unchanged.
func (a *sessionAgent) startExecution(ctx context.Context, call SessionAgentCall) (context.Context, SessionAgentCall, func(), error) {
	return a.finalizationWiring().bindRootFinalization(ctx, a, call)
}

// bindRootFinalization binds the owner's finalization record for a FRESH root
// call: retire stale active incarnations of the session, bind identity
// generation 1, carry the authority in the context and on the call, register
// it in the process registry so runner-side batch commits can admit, then
// run the existing driver start. A call that already carries a requirement
// for its own session (descendants, queue-managed calls), a sub-agent call,
// a driver-bound call, or a session without the finalization service skips
// the bind and passes straight through. Rebinding an identity whose record
// already left the active phases (an accepted rerun) applies no
// finalization and reports no error: the call runs the legacy path. Every
// other bind failure fails closed and refuses the run.
func (w *finalizationWiring) bindRootFinalization(ctx context.Context, a *sessionAgent, call SessionAgentCall) (context.Context, SessionAgentCall, func(), error) {
	if w == nil {
		return ctx, call, func() {}, nil
	}
	if !rootBindEligible(a, call) {
		return passThroughExecution(ctx, w, call)
	}
	svc, ok := a.sessions.(coresession.AgentFinalizationService)
	if !ok {
		return passThroughExecution(ctx, w, call)
	}
	if w.authorities == nil {
		return nil, call, nil, errors.New("finalization wiring: authority registry unavailable")
	}
	if w.store == nil {
		return nil, call, nil, errors.New("finalization wiring: store unavailable")
	}
	if _, err := w.store.RetireStaleActive(ctx, call.SessionID, call.LogicalCallID); err != nil {
		return nil, call, nil, err
	}
	authority, err := svc.BindAgentFinalization(ctx, coresession.AgentFinalizationIdentity{
		SessionID: call.SessionID, LogicalCallID: call.LogicalCallID, Generation: rootFinalizationGeneration,
	})
	if err != nil {
		if errors.Is(err, coresession.ErrAgentFinalizationChanged) {
			// The logical call's record already left the active phases (an
			// accepted rerun): finalization is not applicable, the call
			// goes legacy without an execution.
			return ctx, call, func() {}, nil
		}
		return nil, call, nil, err
	}
	boundCtx, err := coresession.WithAgentFinalizationContext(ctx, authority)
	if err != nil {
		return nil, call, nil, err
	}
	call.FinalizationAuthorities = coresession.CaptureAgentFinalizationContext(boundCtx)
	unregisterAuthority := w.authorities.Register(call.SessionID, authority)
	execCtx, unregisterExecution, err := w.startExecution(boundCtx, call)
	if err != nil {
		unregisterAuthority()
		return nil, call, nil, err
	}
	var once sync.Once
	cleanup := func() {
		once.Do(func() {
			unregisterAuthority()
			if execCtx != nil && execCtx.Err() != nil {
				// The run unwound through cancellation while its record is
				// still active: the incarnation is over, mark it cancelled
				// so the terminal vocabulary and the ticket fencing agree.
				retireCtx, retireCancel := context.WithTimeout(context.WithoutCancel(execCtx), 5*time.Second)
				defer retireCancel()
				if _, retireErr := w.store.RetireCancelledLogical(retireCtx, call.SessionID, call.LogicalCallID); retireErr != nil {
					slog.Warn("Failed to retire the cancelled finalization record",
						"session_id", call.SessionID, "err", retireErr)
				}
			}
			unregisterExecution()
		})
	}
	return execCtx, call, cleanup, nil
}

// rootBindEligible reports whether the call is a fresh root incarnation that
// may bind its own finalization record.
func rootBindEligible(a *sessionAgent, call SessionAgentCall) bool {
	if a == nil || a.isSubAgent || call.DriverGeneration != 0 {
		return false
	}
	if call.SessionID == "" || call.LogicalCallID == "" {
		return false
	}
	if requirement := call.FinalizationAuthorities.Requirement(); requirement != nil {
		for _, identity := range requirement.Authorities {
			if identity.SessionID == call.SessionID {
				return false
			}
		}
	}
	return true
}

// newTurnCheckpointWriter builds the turn's checkpoint writer, adapting the
// sessionAgent-owned collaborators (interval config, runWg accounting,
// message persistence) into the turnstep component's host fields (task
// #114; state and ticker goroutine live in turnstep.TurnCheckpointWriter).
func newTurnCheckpointWriter(a *sessionAgent, sessionID string, genCtx context.Context, sessionLock *sync.Mutex, assistant **message.Message, stall *drainctl.StallClock) *turnCheckpointWriter {
	return &turnCheckpointWriter{
		SessionID: sessionID, GenCtx: genCtx, SessionLock: sessionLock,
		Assistant: assistant, Stall: stall, Interval: a.checkpointInterval,
		RunWgAdd:      func() { a.runWg.Add(1) },
		RunWgDone:     a.runWg.Done,
		UpdateMessage: a.messages.Update,
	}
}

// ErrSummarizeQueued is returned by Summarize when the session is busy and
// the request has been queued for execution after the current task finishes.
var ErrSummarizeQueued = turnstep.SummarizeQueuedError()

var (
	_ turnstep.TurnBudgetPort     = (*sessionAgent)(nil)
	_ turnstep.SummarizeUsagePort = (*sessionAgent)(nil)
	_ turnstep.RecoveryHost       = (*sessionAgent)(nil)
)

// tryAdmitRun atomically admits one unit of work: it returns the matching
// runWg.Done release as a method value alongside the ok flag so the caller
// can `defer done()` at its former defer site without touching runWg
// directly (EX-0H; also the reuse seam for keepalive). ok is false when
// shutdown has already begun and nothing was registered.
func (a *sessionAgent) tryAdmitRun() (done func(), ok bool) {
	if !a.tryAdmitRunWg() {
		return nil, false
	}
	return a.runWg.Done, true
}

func (a *sessionAgent) TryAdmitRun() (func(), bool) { return a.tryAdmitRun() }

func (a *sessionAgent) GetMailbox(sessionID string) *mailboxpkg.Mailbox {
	return a.getMailbox(sessionID)
}

func (a *sessionAgent) AbandonOwnershipWithHandoff(sessionID string, epoch uint64) {
	a.abandonOwnershipWithHandoff(sessionID, epoch)
}

func (a *sessionAgent) EffectiveStreamWatchdogTick() time.Duration {
	return a.effectiveStreamWatchdogTick()
}

func (a *sessionAgent) StreamIdleTimeoutCfg() time.Duration      { return a.streamIdleTimeoutCfg() }
func (a *sessionAgent) TimeoutHardCapCfg() time.Duration         { return a.timeoutHardCapCfg() }
func (a *sessionAgent) TimeoutExtendsOnProgressCfg() bool        { return a.timeoutExtendsOnProgressCfg() }
func (a *sessionAgent) DataDirCfg() string                       { return a.dataDirCfg() }
func (a *sessionAgent) LockOptionsCfg() []sessionlock.LockOption { return a.lockOptionsCfg() }

func (a *sessionAgent) openrouterCost(m fantasy.ProviderMetadata) *float64 {
	return usagepolicy.OpenrouterCost(m)
}

func (a *sessionAgent) updateSessionUsage(model Model, sess *coresession.Session, u fantasy.Usage, overrideCost *float64) float64 {
	return usagepolicy.UpdateSessionUsage(model, sess, u, overrideCost)
}

func (a *sessionAgent) OpenrouterCost(m fantasy.ProviderMetadata) *float64 {
	return usagepolicy.OpenrouterCost(m)
}

func (a *sessionAgent) UpdateSessionUsage(model agentcall.Model, sess *coresession.Session, u fantasy.Usage, overrideCost *float64) float64 {
	return a.updateSessionUsage(model, sess, u, overrideCost)
}

func (a *sessionAgent) recordMessageUsage(ctx context.Context, messageID string, model Model, usageValue fantasy.Usage, costDelta float64, estimated bool) {
	usagepolicy.NewMessageUsageComponent(a).RecordMessageUsage(ctx, messageID, model, usageValue, costDelta, estimated)
}

func (a *sessionAgent) RecordMessageUsage(ctx context.Context, messageID string, model agentcall.Model, usage fantasy.Usage, costDelta float64, estimated bool) {
	a.recordMessageUsage(ctx, messageID, model, usage, costDelta, estimated)
}

func (a *sessionAgent) RecordMessageUsageStore() usagepolicy.MessageUsageStore { return a.messages }

func (a *sessionAgent) CacheKeepAliveSessions() coresession.Service { return a.sessions }
func (a *sessionAgent) CacheKeepAlivePeakHours() callbeat.CacheKeepAlivePeakHoursChecker {
	if a.coord == nil {
		return nil
	}
	return a.coord
}

func (a *sessionAgent) streamIdleTimeoutCfg() time.Duration      { return a.streamIdleTimeout }
func (a *sessionAgent) timeoutHardCapCfg() time.Duration         { return a.timeoutHardCap }
func (a *sessionAgent) timeoutExtendsOnProgressCfg() bool        { return a.timeoutExtendsOnProgress }
func (a *sessionAgent) dataDirCfg() string                       { return a.dataDir }
func (a *sessionAgent) lockOptionsCfg() []sessionlock.LockOption { return a.lockOptions }

func (a *sessionAgent) Summarize(ctx context.Context, sessionID string, snapshot *SummarizeSnapshot) error {
	return a.summarizeRequested(a, a, ctx, sessionID, snapshot)
}

func (a *sessionAgent) SummarizeNow(ctx context.Context, sessionID string, snapshot *SummarizeSnapshot) error {
	return a.summarizeNow(a, a, ctx, sessionID, snapshot)
}

func (a *sessionAgent) summarize(ctx context.Context, sessionID string, snapshot *SummarizeSnapshot, queueWhenBusy bool) error {
	return a.turnBudget.Summarize(a, a, ctx, sessionID, snapshot, queueWhenBusy)
}

func (a *sessionAgent) summarizeRequested(h turnstep.TurnBudgetPort, u turnstep.SummarizeUsagePort, ctx context.Context, sessionID string, snapshot *SummarizeSnapshot) error {
	return a.turnBudget.SummarizeRequested(h, u, ctx, sessionID, snapshot)
}

func (a *sessionAgent) summarizeNow(h turnstep.TurnBudgetPort, u turnstep.SummarizeUsagePort, ctx context.Context, sessionID string, snapshot *SummarizeSnapshot) error {
	return a.turnBudget.SummarizeNow(h, u, ctx, sessionID, snapshot)
}

func (a *sessionAgent) runSummarize(ctx context.Context, genCtx context.Context, sessionID string, snapshot *SummarizeSnapshot, mb *mailboxpkg.Mailbox, epoch uint64, cancel context.CancelFunc, queueOnLockFailure bool) error {
	return a.turnBudget.RunSummarize(a, a, ctx, genCtx, sessionID, snapshot, mb, epoch, cancel, queueOnLockFailure)
}

func (a *sessionAgent) requeueSummarizeSnapshot(sessionID string, snapshot *SummarizeSnapshot) {
	a.turnBudget.RequeueSummarizeSnapshot(sessionID, snapshot)
}

func (a *sessionAgent) SummarizeQueued(sessionID string) bool {
	return a.summarizeQueued(sessionID)
}

func (a *sessionAgent) summarizeQueued(sessionID string) bool {
	return a.turnBudget.SummarizeQueued(sessionID)
}

// testBuildSummarizeSnapshot is a test helper that creates a SummarizeSnapshot
// from the agent's current shared state. Used by tests that call Summarize directly.
func (a *sessionAgent) testBuildSummarizeSnapshot() *SummarizeSnapshot {
	model := a.smartModel.Get()
	prefix := a.systemPromptPrefix.Get()

	// Build minimal provider options (same as getProviderOptions but for tests).
	opts := fantasy.ProviderOptions{}

	return &SummarizeSnapshot{
		Model:           model,
		ProviderOptions: opts,
		PromptPrefix:    prefix,
	}
}

func (a *sessionAgent) TakeSummarizeQueue(sessionID string) (*SummarizeSnapshot, bool) {
	return a.takeSummarizeQueue(sessionID)
}

func (a *sessionAgent) takeSummarizeQueue(sessionID string) (*SummarizeSnapshot, bool) {
	return a.turnBudget.TakeSummarizeQueue(sessionID)
}

func (a *sessionAgent) CancelQueuedSummarize(sessionID string) {
	a.cancelQueuedSummarize(sessionID)
}

func (a *sessionAgent) cancelQueuedSummarize(sessionID string) {
	a.turnBudget.CancelQueuedSummarize(sessionID)
}

func (a *sessionAgent) runSummarizeBody(ctx context.Context, sessionID string, opts fantasy.ProviderOptions, smartModel Model, systemPromptPrefix string) error {
	return a.turnBudget.RunSummarizeBody(a, ctx, sessionID, opts, smartModel, systemPromptPrefix)
}

func (a *sessionAgent) PreparePrompt(msgs []message.Message, todos []coresession.Todo, targetFamily string, attachments ...message.Attachment) ([]fantasy.Message, []fantasy.FilePart) {
	return a.preparePrompt(msgs, todos, targetFamily, attachments...)
}

func (a *sessionAgent) GetSessionMessages(ctx context.Context, sess coresession.Session) ([]message.Message, error) {
	return a.getSessionMessages(ctx, sess)
}

func (a *sessionAgent) CompactionSessions() coresession.Service { return a.sessions }

func (a *sessionAgent) CompactionMessages() message.Service { return a.messages }

func (a *sessionAgent) AccountRecoverySummary(ctx context.Context, sessionID, messageID string, model agentcall.Model, usage fantasy.Usage, cost float64, snapshot coresession.Session) error {
	return a.accountRecoverySummary(ctx, sessionID, messageID, model, usage, cost, snapshot)
}

func (a *sessionAgent) CheckRecoverySummaryInput(ctx context.Context, sessionID string, summary message.Message, tail, pinned []message.Message, todos []coresession.Todo, state *agentcall.CodexRecoveryState) error {
	return a.checkRecoverySummaryInput(ctx, sessionID, summary, tail, pinned, todos, state)
}

func (a *sessionAgent) CheckRecoverySummaryCost(ctx context.Context, sessionID string, maxCost, delta float64) error {
	return a.checkRecoverySummaryCost(ctx, sessionID, maxCost, delta)
}

// runSummarizeSilent compacts the older portion of the session history
// synchronously under the caller's mailbox ownership without any visible
// change in the UI. It retains the recent tail verbatim, summarizes eligible
// older messages, creates a hidden summary, and deletes only the messages it
// summarized. Pinned messages are never deleted.
//
// DESIGN (intentional, not a bug): The sliding window preserves recent
// messages verbatim for continuity while replacing older context with a
// summary. Summarizing everything defeats that purpose. A prior review
// mistook the summary sorting after the retained tail (which hid it from the
// reader) for a design flaw; the summary belongs before the verbatim tail.
func (a *sessionAgent) runSummarizeSilent(ctx context.Context, sessionID string, opts fantasy.ProviderOptions, smartModel Model, systemPromptPrefix string) error {
	return turnstep.NewRecovery(a).RunSummarizeSilent(ctx, sessionID, opts, smartModel, systemPromptPrefix)
}

func (a *sessionAgent) runSummarizeSilentForRecovery(ctx context.Context, sessionID string, opts fantasy.ProviderOptions, smartModel Model, systemPromptPrefix, retainUserID string, maxOutputTokens int64, state *agentcall.CodexRecoveryState) error {
	return turnstep.NewRecovery(a).RunSummarizeSilentForRecovery(ctx, sessionID, opts, smartModel, systemPromptPrefix, retainUserID, maxOutputTokens, state)
}
