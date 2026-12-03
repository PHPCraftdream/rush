package agent

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"charm.land/fantasy"
	"github.com/PHPCraftdream/rush/internal/agent/provider/cliprovider"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/batch/batchinst/diskport"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/contract/agentcall"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/exec/drainctl"
	mailboxpkg "github.com/PHPCraftdream/rush/internal/agent/runtime/exec/mailbox"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/exec/turnstep"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/modelkit"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/policy/callbeat"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/policy/provauth"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/policy/supervision"
	toolwrap "github.com/PHPCraftdream/rush/internal/agent/runtime/policy/toolwrap"
	usagepolicy "github.com/PHPCraftdream/rush/internal/agent/runtime/policy/usage"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/wakectl"
	"github.com/PHPCraftdream/rush/internal/config"
	sessionstate "github.com/PHPCraftdream/rush/internal/session"
	sessionlock "github.com/PHPCraftdream/rush/internal/session/proc/sessionlock"
	session "github.com/PHPCraftdream/rush/internal/session/service"
	sessionwake "github.com/PHPCraftdream/rush/internal/session/state/sessionwake"
	"github.com/PHPCraftdream/rush/internal/store/message"
)

const codexRecoveryNudge = "Continue the original request using the conversation above. Do not repeat completed work."

// Codex-context-rejection helpers moved to provauth (recovery.go, lane
// agentretry); these thin delegates keep the existing agent-package call
// sites.

func codexContextRejectedBeforeOutput(err error) bool {
	return provauth.CodexContextRejectedBeforeOutput(err)
}

func cloneRecoveryAttachments(attachments []message.Attachment) []message.Attachment {
	return provauth.CloneRecoveryAttachments(attachments)
}

func retainHistoryBoundary(msgs []message.Message, userID string) (int, bool) {
	return provauth.RetainHistoryBoundary(msgs, userID)
}

func (a *sessionAgent) snapshotCodexRecovery(call SessionAgentCall, sess session.Session) *codexRecoveryState {
	if a.coord == nil || a.coord.Cfg() == nil {
		return nil
	}
	cfg, _ := a.coord.Cfg().Snapshot()
	creds := call.Credentials
	if creds != nil {
		copy := creds.Clone()
		creds = &copy
	}
	return &codexRecoveryState{
		Cfg: cfg, Session: sess, Creds: creds, UserID: call.ExistingMessageID,
		MaxTokens: call.MaxTokens, MaxCost: call.MaxCost, TargetMaxOutput: call.MaxOutputTokens,
	}
}

func (a *sessionAgent) recoveryWorker(ctx context.Context, state *codexRecoveryState) (*SummarizeSnapshot, error) {
	if state == nil || state.Cfg == nil || a.coord == nil || a.coord.Cfg() == nil {
		return nil, errors.New("automatic context recovery has no pinned worker configuration")
	}
	var model Model
	var providerCfg config.ProviderConfig
	if state.Creds != nil {
		choice, covered := state.Creds.Models[RoleWorker]
		if covered {
			var err error
			model, providerCfg, err = a.coord.BuildCredentialModel(ctx, state.Cfg, state.Creds, choice)
			if err != nil {
				return nil, fmt.Errorf("pinned credential worker is unavailable: %w", err)
			}
		} else if !state.Creds.AllowConfiguredRoleFallback {
			return nil, errors.New("pinned credential set does not cover the worker role")
		} else {
			selected, _, err := requestedRoleSlot(state.Cfg, state.Session, RequestedModelRole(config.SelectedModelTypeWorker))
			if err != nil {
				return nil, fmt.Errorf("pinned worker role is unavailable: %w", err)
			}
			var ok bool
			providerCfg, ok = state.Cfg.Providers.Get(selected.Provider)
			if !ok {
				return nil, fmt.Errorf("pinned worker provider %q is unavailable", selected.Provider)
			}
			if providerCfg.Type == cliprovider.ProviderType {
				return nil, fmt.Errorf("automatic context recovery cannot use CLI worker provider %q", selected.Provider)
			}
			model, _, err = a.coord.BuildModelsFromCfg(ctx, state.Cfg, selected, selected, false)
			if err != nil {
				return nil, fmt.Errorf("pinned worker model is unavailable: %w", err)
			}
		}
	} else {
		if a.coord.DrainCredentialBoundary(ctx, state.Session.ID) {
			return nil, diskport.ErrCredentialBindingUnavailable
		}
		selected, _, err := requestedRoleSlot(state.Cfg, state.Session, RequestedModelRole(config.SelectedModelTypeWorker))
		if err != nil {
			return nil, fmt.Errorf("pinned worker role is unavailable: %w", err)
		}
		var ok bool
		providerCfg, ok = state.Cfg.Providers.Get(selected.Provider)
		if !ok {
			return nil, fmt.Errorf("pinned worker provider %q is unavailable", selected.Provider)
		}
		if providerCfg.Type == cliprovider.ProviderType {
			return nil, fmt.Errorf("automatic context recovery cannot use CLI worker provider %q", selected.Provider)
		}
		model, _, err = a.coord.BuildModelsFromCfg(ctx, state.Cfg, selected, selected, false)
		if err != nil {
			return nil, fmt.Errorf("pinned worker model is unavailable: %w", err)
		}
	}
	if err := checkPeakHours(providerCfg); err != nil {
		return nil, err
	}
	return &SummarizeSnapshot{
		Model: model, ProviderOptions: modelkit.GetProviderOptions(state.Session.ID, model, providerCfg),
		PromptPrefix: providerCfg.SystemPromptPrefix, ProviderCfg: providerCfg,
	}, nil
}

func (a *sessionAgent) recoverCodexContext(ctx context.Context, call SessionAgentCall, model Model, prefix string, state *codexRecoveryState) (SessionAgentCall, bool, error) {
	if state == nil || state.Attempted.Swap(true) {
		return SessionAgentCall{}, false, errors.New("automatic context recovery budget exhausted")
	}
	if err := ctx.Err(); err != nil {
		return SessionAgentCall{}, false, err
	}
	if state.UserID == "" {
		return SessionAgentCall{}, false, errors.New("automatic context recovery cannot identify the original user message")
	}
	if state.TargetModel.Model == nil {
		state.TargetModel = model
	}
	if state.TargetPrefix == "" {
		state.TargetPrefix = prefix
	}
	if state.TargetModel.Model == nil || state.TargetModel.ModelCfg.Model == "" {
		return SessionAgentCall{}, false, errors.New("automatic context recovery has no captured target model")
	}
	worker, err := a.recoveryWorker(ctx, state)
	if err != nil {
		return SessionAgentCall{}, false, err
	}
	if worker.Model.CatwalkCfg.ContextWindow <= 0 {
		return SessionAgentCall{}, false, errors.New("automatic context recovery requires known worker context metadata")
	}
	workerMaxOutput := provauth.EffectiveMaxOutputTokens(worker.Model, 0)
	if workerMaxOutput <= 0 || workerMaxOutput >= int64(worker.Model.CatwalkCfg.ContextWindow) {
		return SessionAgentCall{}, false, errors.New("automatic context recovery requires known worker output reserve")
	}
	if state.MaxCost > 0 {
		budget, budgetErr := a.sessions.SubtreeBudget(ctx, call.SessionID)
		if budgetErr != nil {
			return SessionAgentCall{}, false, fmt.Errorf("automatic context recovery cannot read cost budget: %w", budgetErr)
		}
		if budget >= state.MaxCost {
			return SessionAgentCall{}, false, errors.New("automatic context recovery exhausted the call cost cap")
		}
	}
	if state.MaxTokens > 0 && state.MaxTokens-state.Spent.Load() <= 0 {
		return SessionAgentCall{}, false, errors.New("automatic context recovery exhausted the call token cap")
	}
	if err := ctx.Err(); err != nil {
		return SessionAgentCall{}, false, err
	}
	if err := a.runSummarizeSilentForRecovery(ctx, call.SessionID, worker.ProviderOptions, worker.Model, worker.PromptPrefix, state.UserID, workerMaxOutput, state); err != nil {
		return SessionAgentCall{}, false, fmt.Errorf("automatic context recovery summary failed: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return SessionAgentCall{}, false, err
	}
	updated, err := a.sessions.Get(ctx, call.SessionID)
	if err != nil {
		return SessionAgentCall{}, false, fmt.Errorf("reload session after automatic summary: %w", err)
	}
	persisted, err := a.getSessionMessages(ctx, updated)
	if err != nil {
		return SessionAgentCall{}, false, fmt.Errorf("reload history after automatic summary: %w", err)
	}
	if updated.SummaryMessageID == "" || len(persisted) == 0 {
		return SessionAgentCall{}, false, errors.New("automatic context recovery did not persist a usable summary")
	}
	continuation := call
	continuation.Prompt = codexRecoveryNudge
	continuation.Attachments = cloneRecoveryAttachments(state.TargetAttachments)
	continuation.Tools = append([]fantasy.AgentTool(nil), state.TargetTools...)
	continuation.SmartModel = &state.TargetModel
	pinnedPrefix := state.TargetPrefix
	continuation.SystemPromptPrefix = &pinnedPrefix
	continuation.ExistingMessageID = state.UserID
	continuation.MaxOutputTokens = state.TargetMaxOutput
	continuation.RecoveryContinuation = true
	continuation.CompactionContinuation = true
	continuation.Recovery = state
	continuation.RecoverySpentTokens = state.Spent.Load()
	return continuation, true, nil
}

func addRecoveryUsage(state *codexRecoveryState, usage fantasy.Usage) {
	if state != nil {
		state.Spent.Add(provauth.AddStepUsageTokens(0, usage))
	}
}

// cleanupUncommittedSummary, recoveryInputCapacity and
// recoverySummarySystemMessages moved to provauth (recovery.go /
// summary_budget.go) as CleanupUncommittedSummary, RecoveryInputCapacity and
// RecoverySummarySystemMessages (DM3 chunk E).

func (a *sessionAgent) checkRecoverySummaryInput(ctx context.Context, sessionID string, summary message.Message, tail, pinned []message.Message, todos []session.Todo, state *codexRecoveryState) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if _, err := a.sessions.Get(ctx, sessionID); err != nil {
		return errors.New("automatic context recovery cannot reload target session")
	}
	candidate := make([]message.Message, 0, 1+len(tail)+len(pinned))
	candidate = append(candidate, pinned...)
	visibleSummary := summary.Clone()
	visibleSummary.Role = message.User
	candidate = append(candidate, visibleSummary)
	candidate = append(candidate, tail...)
	prepared, files := a.preparePrompt(candidate, todos, state.TargetModel.Model.Provider(), state.TargetAttachments...)
	prepared = a.workaroundProviderMediaLimitations(prepared, state.TargetModel)
	prepared = append(prepared, fantasy.NewUserMessage(codexRecoveryNudge))
	prepared = append([]fantasy.Message{fantasy.NewSystemMessage(state.TargetSystem)}, prepared...)
	return provauth.RecoveryInputCapacity(state.TargetModel, state.TargetMaxOutput, state.TargetPrefix, prepared, files, state.TargetTools)
}

func (a *sessionAgent) accountRecoverySummary(ctx context.Context, sessionID, messageID string, model Model, usage fantasy.Usage, cost float64, snapshot session.Session) error {
	var errs []error
	if cost != 0 {
		if _, err := a.sessions.IncrementCost(ctx, sessionID, cost); err != nil {
			errs = append(errs, err)
		}
	}
	if snapshot.ID != "" {
		if err := a.sessions.SetUsage(ctx, sessionID, snapshot.PromptTokens, snapshot.CompletionTokens); err != nil {
			errs = append(errs, err)
		}
	}
	callbeat.AddHeartbeatUsage(ctx, model.Model.Provider(), model.Model.Model(), usage, cost)
	a.recordMessageUsage(ctx, messageID, model, usage, cost, false)
	return errors.Join(errs...)
}

func (a *sessionAgent) checkRecoverySummaryCost(ctx context.Context, sessionID string, maxCost, delta float64) error {
	if maxCost <= 0 {
		return nil
	}
	spent, err := a.sessions.SubtreeBudget(ctx, sessionID)
	if err != nil {
		return errors.New("automatic context recovery cannot verify the call cost cap")
	}
	if spent+delta > maxCost {
		return errors.New("automatic context recovery summary would exceed the call cost cap")
	}
	return nil
}

// ---- supervision (moved from supervision.go) and wake-scheduler adapters
// (moved from supervision.go's tail): thin root coordinator adapters over
// the supervision component (internal/agent/runtime/policy/supervision) and
// wakectl. No new root file; folded here.

// recheckDebtCheckBudget bounds ONLY the launch-decision reads in wakeSession
// (B1 fix): a var, not a const, so a test can shrink it to reproduce "the
// debt check's own budget must never bound the Drain turn it triggers" at
// test timescale instead of a real 30s wait.
var recheckDebtCheckBudget = 30 * time.Second

func (c *coordinator) supervisionForCall() *supervision.Registry {
	if c == nil {
		return nil
	}
	return c.supervision
}

func (c *coordinator) resolveSupervisionConfig(ctx context.Context) supervision.Config {
	return c.supervisionForCall().ResolveConfig(ctx, c.supervisionPorts())
}

func (c *coordinator) noteWorkStarted(ctx context.Context, sessionID string) {
	c.supervisionForCall().NoteWorkStarted(ctx, sessionID, c.supervisionPorts())
}

func (c *coordinator) recordProgress(sessionID string) {
	c.supervisionForCall().RecordProgress(sessionID, c.supervisionPorts())
}

func (c *coordinator) pushDeadlineOnTurnEnd(sessionID string) {
	c.supervisionForCall().PushDeadlineOnTurnEnd(sessionID, c.supervisionPorts())
}

func (c *coordinator) clearSupervisionIfPresent(sessionID string) {
	c.supervisionForCall().ClearIfPresent(sessionID)
}

func (c *coordinator) supervisionWorkOpen(sessionID string) bool {
	return c.supervisionForCall().WorkOpen(sessionID, c.supervisionPorts())
}

func (c *coordinator) handleSupervisionDeadline(rootSessionID string, generation uint64) {
	c.supervisionForCall().HandleDeadline(rootSessionID, generation, c.supervisionPorts(), c.wakeSession)
}

func (c *coordinator) buildSupervisionSummaryAt(now time.Time, rootSessionID string, tickNum int, interval time.Duration, paused bool) string {
	return c.supervisionForCall().BuildSummaryAt(now, rootSessionID, tickNum, interval, paused, c.supervisionPorts())
}

func (c *coordinator) onSessionIdleHook(sessionID string) {
	c.supervisionForCall().OnSessionIdleHook(sessionID, c.supervisionReleasePorts(), &c.releaseWG)
}

func (c *coordinator) admitCallback(wg *sync.WaitGroup) (context.Context, bool) {
	return c.supervisionForCall().AdmitCallback(wg, c.supervisionCallbackState())
}

func (c *coordinator) callbackContextLocked() context.Context {
	return c.supervisionCallbackState().EnsureContext()
}

func (c *coordinator) afterRelease(sessionID string) {
	c.supervisionForCall().AfterRelease(sessionID, c.supervisionPorts(), c.supervisionReleasePorts(), &c.releaseWG)
}

func (c *coordinator) afterReleaseContext(ctx context.Context, sessionID string) {
	c.supervisionForCall().AfterReleaseContext(ctx, sessionID, c.supervisionPorts(), c.supervisionReleasePorts(), c.wakeSession)
}

func (c *coordinator) releaseChildDriverIfScopeClosed(ctx context.Context, sessionID string) {
	c.supervisionForCall().ReleaseChildDriverIfScopeClosed(ctx, sessionID, c.supervisionPorts())
}

func (c *coordinator) supervisionCallbackState() supervision.CallbackState {
	return supervision.CallbackState{Mu: &c.callbackMu, Closing: &c.callbackClosing, Ctx: &c.callbackCtx, Cancel: &c.callbackCancel}
}

// supervisionPorts is the core supervision.Ports over this coordinator.
func (c *coordinator) supervisionPorts() supervision.Ports {
	return coordinatorSupervisionHost{c}
}

// supervisionReleasePorts is the release supervision.ReleasePorts over this
// coordinator.
func (c *coordinator) supervisionReleasePorts() supervision.ReleasePorts {
	return coordinatorSupervisionHost{c}
}

// coordinatorSupervisionHost implements both supervision.Ports and
// supervision.ReleasePorts over the coordinator; unexported because only
// this package constructs it.
type coordinatorSupervisionHost struct{ coordinator *coordinator }

func (h coordinatorSupervisionHost) ConfigStore() *config.ConfigStore {
	return h.coordinator.cfg
}

func (h coordinatorSupervisionHost) LookupDriver(sessionID string) (toolwrap.Driver, bool) {
	return h.coordinator.subAgentDrivers.Get(sessionID)
}

func (h coordinatorSupervisionHost) ArmSupervisionDeadline(deadline time.Time, fire func()) {
	h.coordinator.timeouts.ArmFunc(deadline, fire)
}

func (h coordinatorSupervisionHost) HandleSupervisionDeadline(sessionID string, generation uint64) {
	h.coordinator.handleSupervisionDeadline(sessionID, generation)
}

func (h coordinatorSupervisionHost) BatchCutoverFacts() agentcall.BatchCutoverFacts {
	return coordinatorBatchCutoverFacts(h.coordinator)
}

func (h coordinatorSupervisionHost) AgentFor(sessionID string) SessionAgent {
	return h.coordinator.agentFor(sessionID)
}

func (h coordinatorSupervisionHost) SessionNoticeStore() *sessionstate.SessionNoticeStore {
	return h.coordinator.sessionNoticeStore()
}

func (h coordinatorSupervisionHost) AdmitCallback(wg *sync.WaitGroup) (context.Context, bool) {
	return h.coordinator.admitCallback(wg)
}

func (h coordinatorSupervisionHost) AfterReleaseContext(ctx context.Context, sessionID string) {
	h.coordinator.afterReleaseContext(ctx, sessionID)
}

func (h coordinatorSupervisionHost) RunReleaseCallbackHook(ctx context.Context) {
	c := h.coordinator
	if c.releaseCallbackHook != nil {
		c.releaseCallbackHook(ctx)
	}
}

func (h coordinatorSupervisionHost) NoteSubAgentChildRunEnded(sessionID string) {
	h.coordinator.noteSubAgentChildRunEnded(sessionID)
}

func (h coordinatorSupervisionHost) SessionService() session.Service {
	if h.coordinator == nil {
		return nil
	}
	return h.coordinator.sessions
}

func (h coordinatorSupervisionHost) AutoResumeSuspended(sessionID string) bool {
	return h.coordinator.autoResumeSuspended(sessionID)
}

func (h coordinatorSupervisionHost) ReleaseDriverGeneration(sessionID string, generation uint64) {
	h.coordinator.releaseDriverGeneration(sessionID, generation)
}

type wakeScheduleWorker = wakectl.Scheduler

func (c *coordinator) wakeWorker() *wakeScheduleWorker {
	if c == nil {
		return nil
	}
	return c.wakeScheduler
}

func (c *coordinator) wakeBuildErrorPorts() wakectl.BuildErrorPorts {
	return wakectl.BuildErrorPorts{
		IsProcessDependencyUnavailable: func(err error) bool {
			return errors.Is(err, ErrDiskProviderUnavailable) || errors.Is(err, diskport.ErrCredentialBindingUnavailable)
		},
		ClearFromRecheckSet: c.clearFromRecheckSet,
		NoteDrainRefused:    c.noteDrainRefused,
	}
}

func (c *coordinator) wakeLaunchPorts() wakectl.LaunchPorts {
	return wakectl.LaunchPorts{
		BuildErrorPorts:  c.wakeBuildErrorPorts(),
		BumpHint:         func(id string) { c.driverHints.BumpHint(id) },
		IsExternalDriver: func(id string) bool { return c.driverHints.IsExternalDriver(id) },
		DecisionBudget:   func() time.Duration { return recheckDebtCheckBudget },
		Decide: func(ctx context.Context, id string, fact bool) (bool, drainctl.DrainVerdict, error) {
			debt, verdict, err := c.drainDecision(ctx, id, fact)
			return debt, drainctl.DrainVerdict{Kind: verdict.Kind, Recheck: verdict.Recheck}, err
		},
		AddToRecheckSet: c.addToRecheckSet,
		PrepareDrain: func(ctx context.Context, id string) (func(context.Context) error, func(), error) {
			call, prep, err := c.drainCallFor(ctx, id)
			if err != nil {
				return nil, nil, err
			}
			var release func()
			if prep != nil {
				release = func() { prep.release() }
			}
			return func(ctx context.Context) error {
				_, err := c.agentFor(id).Run(ctx, call)
				return err
			}, release, nil
		},
	}
}

// wakeScheduler is the cancellation-only view the await-timer cleanup holds;
// the type itself lives in wakectl.
type wakeScheduler = wakectl.CancellationView

func (c *coordinator) wakeSchedulerFor() (*wakeScheduler, error) {
	s, err := c.wakeWorker().RequireScheduler()
	if err != nil {
		return nil, err
	}
	return wakectl.NewCancellationView(s), nil
}

// WakeScheduleController is the optional interface the App asserts the
// Coordinator to when wiring the stage-4b wake-schedule worker
// (internal/app). Deliberately NOT part of the Coordinator interface
// itself: every test fake implementing Coordinator would have to grow the
// two methods for nothing (same reasoning as
// coordinator_work_scope.go's own not-on-the-interface note).
type WakeScheduleController = wakectl.WakeScheduleController

func (c *coordinator) SetWakeScheduleStore(store *sessionwake.WakeScheduleStore) {
	if c != nil {
		wakectl.SetWakeScheduleStore(&c.wakeScheduler, store, c)
	}
}

func (c *coordinator) StopWakeScheduler() { c.wakeWorker().Stop() }

func (c *coordinator) WakeSchedulerNotify() { c.wakeWorker().Notify() }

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

func (a *sessionAgent) updateSessionUsage(model Model, sess *session.Session, u fantasy.Usage, overrideCost *float64) float64 {
	return usagepolicy.UpdateSessionUsage(model, sess, u, overrideCost)
}

func (a *sessionAgent) OpenrouterCost(m fantasy.ProviderMetadata) *float64 {
	return usagepolicy.OpenrouterCost(m)
}

func (a *sessionAgent) UpdateSessionUsage(model agentcall.Model, sess *session.Session, u fantasy.Usage, overrideCost *float64) float64 {
	return a.updateSessionUsage(model, sess, u, overrideCost)
}

func (a *sessionAgent) recordMessageUsage(ctx context.Context, messageID string, model Model, usageValue fantasy.Usage, costDelta float64, estimated bool) {
	usagepolicy.NewMessageUsageComponent(a).RecordMessageUsage(ctx, messageID, model, usageValue, costDelta, estimated)
}

func (a *sessionAgent) RecordMessageUsage(ctx context.Context, messageID string, model agentcall.Model, usage fantasy.Usage, costDelta float64, estimated bool) {
	a.recordMessageUsage(ctx, messageID, model, usage, costDelta, estimated)
}

func (a *sessionAgent) RecordMessageUsageStore() usagepolicy.MessageUsageStore { return a.messages }

func (a *sessionAgent) CacheKeepAliveSessions() session.Service { return a.sessions }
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

func (a *sessionAgent) PreparePrompt(msgs []message.Message, todos []session.Todo, targetFamily string, attachments ...message.Attachment) ([]fantasy.Message, []fantasy.FilePart) {
	return a.preparePrompt(msgs, todos, targetFamily, attachments...)
}

func (a *sessionAgent) GetSessionMessages(ctx context.Context, sess session.Session) ([]message.Message, error) {
	return a.getSessionMessages(ctx, sess)
}

func (a *sessionAgent) CompactionSessions() session.Service { return a.sessions }

func (a *sessionAgent) CompactionMessages() message.Service { return a.messages }

func (a *sessionAgent) AccountRecoverySummary(ctx context.Context, sessionID, messageID string, model agentcall.Model, usage fantasy.Usage, cost float64, snapshot session.Session) error {
	return a.accountRecoverySummary(ctx, sessionID, messageID, model, usage, cost, snapshot)
}

func (a *sessionAgent) CheckRecoverySummaryInput(ctx context.Context, sessionID string, summary message.Message, tail, pinned []message.Message, todos []session.Todo, state *agentcall.CodexRecoveryState) error {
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
