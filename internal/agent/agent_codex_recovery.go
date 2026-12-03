package agent

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"charm.land/fantasy"
	"github.com/PHPCraftdream/rush/internal/agent/prompt"
	"github.com/PHPCraftdream/rush/internal/agent/provider/cliprovider"
	"github.com/PHPCraftdream/rush/internal/agent/provider/codexprovider"
	"github.com/PHPCraftdream/rush/internal/agent/provider/nettransport"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/batch/batchinst/diskport"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/contract/agentcall"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/exec/drainctl"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/exec/responsesws"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/modelkit"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/policy/callbeat"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/policy/provauth"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/policy/retrycls"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/policy/supervision"
	toolwrap "github.com/PHPCraftdream/rush/internal/agent/runtime/policy/toolwrap"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/policy/usage"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/wakectl"
	"github.com/PHPCraftdream/rush/internal/agent/tools/mcp"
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

// Published generations fence logout/relogin ABA at the next exchange.
// Unrelated reloads rotate reuse, without revoking an active response.
func (c *coordinator) codexWebSocketOptions() []codexprovider.WebSocketOptions {
	return responsesws.NewCodexWebSocketPolicyManager(coordinatorCodexWebSocketPolicyHost{coordinator: c}).CodexWebSocketOptions()
}

func (c *coordinator) currentCodexWebSocketPolicy() (codexprovider.WebSocketPolicy, config.NetworkConfig, error) {
	return responsesws.NewCodexWebSocketPolicyManager(coordinatorCodexWebSocketPolicyHost{coordinator: c}).CurrentCodexWebSocketPolicy()
}

// coordinatorCodexWebSocketPolicyHost is the root-side port adapter: the
// coordinator surface the codex WebSocket policy manager needs, exported
// only because the destination package has to see it.
type coordinatorCodexWebSocketPolicyHost struct {
	coordinator *coordinator
}

func (h coordinatorCodexWebSocketPolicyHost) ResponsesWSManager() *nettransport.ResponsesWSManager {
	return h.coordinator.responsesWSManager()
}

func (h coordinatorCodexWebSocketPolicyHost) ResponsesWSSnapshot() (*config.Config, uint64) {
	return h.coordinator.responsesWSSnapshot()
}

func (h coordinatorCodexWebSocketPolicyHost) ResponsesWSResolveHTTPClient(cfg *config.Config, providerCfg config.ProviderConfig) (*http.Client, error) {
	return h.coordinator.responsesWSResolveHTTPClient(cfg, providerCfg)
}

func (h coordinatorCodexWebSocketPolicyHost) ResponsesWSFallbackOpenaiProvider(baseURL, apiKey string, headers map[string]string, client *http.Client) (fantasy.Provider, error) {
	return h.coordinator.responsesWSFallbackOpenaiProvider(baseURL, apiKey, headers, client)
}

func (c *coordinator) responsesWSManager() *nettransport.ResponsesWSManager {
	return c.responsesWS
}

func (c *coordinator) responsesWSSnapshot() (*config.Config, uint64) {
	return c.cfg.Snapshot()
}

func (c *coordinator) responsesWSResolveHTTPClient(cfg *config.Config, providerCfg config.ProviderConfig) (*http.Client, error) {
	return modelkit.ResolveProviderHTTPClient(cfg, providerCfg)
}

func (c *coordinator) responsesWSFallbackOpenaiProvider(baseURL, apiKey string, headers map[string]string, client *http.Client) (fantasy.Provider, error) {
	return modelkit.BuildOpenaiProvider(baseURL, apiKey, headers, client)
}

func (c *coordinator) buildPublicResponsesProvider(pc config.ProviderConfig, baseURL, apiKey string, headers map[string]string, client *http.Client) (fantasy.Provider, error) {
	return responsesws.NewCodexWebSocketPolicyManager(coordinatorCodexWebSocketPolicyHost{coordinator: c}).BuildPublicResponsesProvider(pc, baseURL, apiKey, headers, client)
}

// ---- Provider error classification (from coordinator_retry_classify.go,
// lane agentretry): the retryClass partition and its drainctl seam.
// retryClass partitions a turn-terminating failure into "surface it" vs
// "transparently re-run it". See shouldRetryTurn for the policy.
type retryClass = drainctl.RetryClass

const (
	// classTerminal is an operator-actionable failure (quota wall, auth,
	// context overflow, bad request, user cancel) that must surface.
	classTerminal = drainctl.ClassTerminal
	// classTransient is a provider/network hiccup worth a re-run.
	classTransient = drainctl.ClassTransient
	// classRateLimit is a 429 non-quota overload: retryable with its own
	// dedicated wait budget.
	classRateLimit = drainctl.ClassRateLimit
)

// classifyProviderError delegates to the drainctl classifier. The seams
// carry the agent-package predicates: the WS-replay refusal and the hard
// provider-limit check, whose body is the original usage call shape
// (time.Now() and usage.DisplayZoneProvider read at the original point).
func classifyProviderError(err error) retryClass {
	return drainctl.ClassifyProviderError(err, errProviderPeakHours, drainctl.Seams{
		ReplayForbidden: modelkit.ResponsesWSReplayForbidden,
		HardProviderLimit: func(err error) bool {
			return usage.ClassifyHardProviderLimit(err, "", time.Now(), usage.DisplayZoneProvider) == usage.ProviderLimitHard
		},
	})
}

func isProviderClassifiable(err error) bool {
	return drainctl.IsProviderClassifiable(err, errProviderPeakHours)
}

// turnAttemptRefused reports whether err is an admission-shaped refusal:
// the call never started a provider turn, so there is no attempt outcome
// for the retry classifiers to act on. ErrSessionBusy (mailbox busy,
// agent_run.go) and ErrAgentShuttingDown (shutdown admission gate) are
// returned before any provider request begins; the OS session-lock busy
// error (runOwned) refuses after mailbox admission but before the first
// turn. R3-1: a refusal must never be reclassified as a transient turn
// failure — the stale/foreign message rows a concurrent caller left in
// the session are not this call's evidence.
func turnAttemptRefused(err error) bool {
	if errors.Is(err, ErrSessionBusy) || errors.Is(err, ErrAgentShuttingDown) {
		return true
	}
	var lockBusy *sessionlock.SessionLockBusyError
	return errors.As(err, &lockBusy)
}

// SetTurnRetryBackoffForTest shrinks the coordinator's first backoff before it
// retries a transient turn failure (10s in production), for tests in other
// packages that drive a real turn through a failing provider stub
// (`internal/app` cannot reach this package's _test.go files). The returned
// func restores the previous value; call it only after the App built under the
// shrunken value has shut down.
//
// It panics outside a test binary (testing.Testing()), so production code can
// never change the backoff.
func SetTurnRetryBackoffForTest(base time.Duration) (restore func()) {
	if !testing.Testing() {
		panic("agent.SetTurnRetryBackoffForTest called outside a test binary")
	}
	old := modelkit.StreamStallRetryBaseBackoff
	modelkit.StreamStallRetryBaseBackoff = base
	return func() { modelkit.StreamStallRetryBaseBackoff = old }
}

// The per-session system prompt, reconciled with the mode of the call that is
// about to run it (A24, docs/plans/2026-10-01-in-turn-progress-guard.md §4).
//
// A session's system prompt is persisted once and then reused by every later
// turn, while a call's tool set is rebuilt from the live config every turn. In
// the wguard turn (774 steps) the prompt had been saved before the operator
// configured a worker, so it had no rule 7 "Orchestrator mode" — and the turn
// that inherited it had no edit tool to obey, only a saved instruction to use
// one. The two generations disagreed for a whole turn and the model crawled
// files instead of delegating.
//
// A stored prompt records its own mode by carrying (or not carrying) the rule
// 7 marker, and a call states its own mode through resolvedOverrides
// .orchestrator — the same bool that went into prompt.Build for the tool set
// it pinned. One mismatch costs one rebuild-and-re-save per mode change, and
// after that the per-session prompt is a working cache again. The priority
// order of resolveTurnConfig is untouched: this decides what BECOMES the
// per-session prompt, not what wins over a pinned one.

func (c *coordinator) sessionPromptForCall(ctx context.Context, sessionID string, pinned *resolvedOverrides) string {
	return newSessionStateComponent(c).sessionPromptForCall(ctx, sessionID, pinned)
}

// sessionPromptForCall returns the system prompt this call's turn must run on:
// the session's stored prompt when it was built in the same mode as the call's
// tool set, and the call's own pinned.systemPrompt persisted over it when the
// two disagree (one cache miss per mode change). A session that has no stored
// prompt yet, or a pinned snapshot that could not build one, falls back to
// resolveSessionSystemPrompt — the resolve-and-persist path, unchanged.
func (s *sessionStateComponent) sessionPromptForCall(ctx context.Context, sessionID string, pinned *resolvedOverrides) string {
	if pinned != nil {
		sess, err := s.sessions().Get(ctx, sessionID)
		if err != nil {
			return ""
		}
		if sess.SystemPrompt != "" {
			storedMode := strings.Contains(sess.SystemPrompt, prompt.OrchestratorRuleMarker)
			if storedMode == pinned.orchestrator {
				return sess.SystemPrompt
			}
			if pinned.systemPrompt != "" {
				if err := s.sessions().UpdateSystemPrompt(ctx, sessionID, pinned.systemPrompt); err != nil {
					// The turn still runs on the prompt that matches its tool
					// set; a failed save only costs a rebuild next turn.
					slog.Warn("coordinator: failed to re-save system prompt for a mode change", "sessionID", sessionID, "err", err)
				}
				return pinned.systemPrompt
			}
		}
	}
	return s.host.resolveSessionSystemPrompt(ctx, sessionID)
}

// Freeing per-session in-memory state (R3B-8). A long-lived web process meets
// many sessions; the rehomed per-session runtime state (the hint counter and
// external-driver mirror, batch_rehome_coord_runtime.go) and the
// coordinator's auto-turn maps used to live as long as the process. The 60s
// pass (RecheckPass) sweeps what nothing refers to any more. State that means something until a human message (Stop's
// suspension, the bg-shell cap counters) of a session that still exists is NOT
// freed: dropping it would re-arm automatic turns.

type sessionStateHost interface {
	sweepIdleSessions() int
	sweepDeletedSessionState(ctx context.Context)
	sweepArbiterEntries()
	sweepArbiterEntriesAt(now time.Time)
	resolveSessionSystemPrompt(ctx context.Context, sessionID string) string
}

type sessionStateComponent struct {
	host        sessionStateHost
	sessions    func() session.Service
	driverHints func() *batchDriverHints
	arb         func() *arbiter
}

func newSessionStateComponent(c *coordinator) *sessionStateComponent {
	return &sessionStateComponent{
		host:        c,
		sessions:    func() session.Service { return c.sessions },
		driverHints: func() *batchDriverHints { return c.driverHints },
		arb:         func() *arbiter { return &c.arb },
	}
}

func (c *coordinator) sweepIdleSessions() int {
	return newSessionStateComponent(c).sweepIdleSessions()
}

func (c *coordinator) sweepArbiterEntries() {
	newSessionStateComponent(c).sweepArbiterEntries()
}

func (c *coordinator) sweepArbiterEntriesAt(now time.Time) {
	newSessionStateComponent(c).sweepArbiterEntriesAt(now)
}

func (c *coordinator) sweepDeletedSessionState(ctx context.Context) {
	newSessionStateComponent(c).sweepDeletedSessionState(ctx)
}

func (c *coordinator) sweepSessionState(ctx context.Context) {
	newSessionStateComponent(c).sweepSessionState(ctx)
}

// sweepIdleSessions drops the rehomed per-session runtime state that holds
// nothing: no external-driver mirror entry (batch_rehome_coord_runtime.go).
// (The launch gate moved to the arbiter state in R-ARB-2; its idle half is
// swept by sweepArbiterEntries below.) A dropped entry's hint counter starts
// again at zero -- harmless only while the gate is open: while a dormant gate
// records HintSeen, dropping the counter makes gateShut read the reset
// counter as "a newer fact" and reopens the gate with no fact at all. Entries
// whose gate still holds hint state are kept until it does not. The check is
// best effort: a pace that records its hint between the gate check and the
// delete can still lose the counter once (the cost is one extra gate
// evaluation; the next pace re-records the hint).
func (s *sessionStateComponent) sweepIdleSessions() int {
	candidates := s.driverHints().IdleCandidates()
	dropped := 0
	for _, id := range candidates {
		if s.arb().GateHoldsHint(id) {
			continue
		}
		// Re-check under the lock: a driver may have arrived while the
		// arbiter was asked.
		if s.driverHints().DropIfIdle(id) {
			dropped++
		}
	}
	return dropped
}

// sweepArbiterEntries frees arbiter entries whose every field is idle (no
// hold, no suspension, no cap counter, no chain, an expired-or-zero gate):
// such an entry is an open gate, exactly like a zero one. State that means
// something until a human message (a suspension, a spent cap) is kept.
func (s *sessionStateComponent) sweepArbiterEntries() {
	s.host.sweepArbiterEntriesAt(time.Now())
}

func (s *sessionStateComponent) sweepArbiterEntriesAt(now time.Time) {
	for _, id := range s.arb().SessionsWithState() {
		s.arb().DropIfIdle(id, now)
	}
}

// sweepDeletedSessionState drops the arbiter state of sessions that no longer
// exist (deleted): the only moment that state stops meaning anything without
// a human message.
func (s *sessionStateComponent) sweepDeletedSessionState(ctx context.Context) {
	if s.sessions() == nil {
		return
	}
	ids := s.arb().SessionsWithState()
	if len(ids) == 0 {
		return
	}
	readCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	for _, id := range ids {
		if _, err := s.sessions().Get(readCtx, id); !errors.Is(err, sql.ErrNoRows) {
			continue // alive, or unreadable right now: keep it
		}
		s.arb().DropSession(id)
	}
}

// sweepSessionState is the RecheckPass hook: all halves, best effort.
func (s *sessionStateComponent) sweepSessionState(ctx context.Context) {
	s.host.sweepIdleSessions()
	s.host.sweepArbiterEntries()
	s.host.sweepDeletedSessionState(ctx)
}

// continuationPrompt is a dispatch adapter: implementation lives in
// runtime/policy/retrycls (lane agentretry).
func continuationPrompt(prompt string, partial message.Message) string {
	return retrycls.ContinuationPrompt(prompt, partial)
}

// isRateLimitError is a dispatch adapter: implementation lives in
// runtime/policy/retrycls (lane agentretry).
func isRateLimitError(err error) bool { return retrycls.IsRateLimitError(err) }

// rateLimitWaitFor is a dispatch adapter: implementation lives in
// runtime/policy/retrycls (lane agentretry).
func rateLimitWaitFor(err error, prior int) time.Duration {
	return retrycls.RateLimitWaitFor(err, prior)
}

// IsContinuationPrompt is the exported continuation-prompt recognizer
// (implementation: runtime/policy/retrycls.IsContinuationPrompt, lane
// agentretry); kept as the package's public API for internal/app.
func IsContinuationPrompt(text string) bool { return retrycls.IsContinuationPrompt(text) }

// externalMCPProxy implements cliprovider.ExternalMCPProxy by delegating to
// the internal mcp package for tool listing and execution.
type externalMCPProxy struct {
	cfg   *config.ConfigStore
	owner *mcp.Owner
}

func (p *externalMCPProxy) ListTools() []cliprovider.ExternalMCPTool {
	var result []cliprovider.ExternalMCPTool
	// Read path stays on the package wrappers: the registry maps are shared
	// name-keyed state; the IsConfigured cfg filter IS the isolation mechanism.
	for serverName, tools := range mcp.Tools() {
		if !mcp.IsConfigured(p.cfg, serverName) {
			continue
		}
		for _, t := range tools {
			result = append(result, cliprovider.ExternalMCPTool{
				ServerName:  serverName,
				Name:        t.Name,
				Description: t.Description,
				InputSchema: t.InputSchema,
			})
		}
	}
	return result
}

func (p *externalMCPProxy) CallTool(ctx context.Context, serverName, toolName, inputJSON string) (string, error) {
	result, err := p.owner.RunTool(ctx, p.cfg, serverName, toolName, inputJSON)
	if err != nil {
		return "", err
	}
	return result.Content, nil
}
