package agent

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"

	"charm.land/fantasy"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/batch/batchexec/childagent/state"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/batch/batchflow"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/batch/batchmeta"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/contract/agentcall"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/exec/sessionprompt"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/modelkit"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/policy/toolwrap"
	"github.com/PHPCraftdream/rush/internal/agent/safety/notify"
	"github.com/PHPCraftdream/rush/internal/agent/safety/permission"
	"github.com/PHPCraftdream/rush/internal/agent/tools"
	"github.com/PHPCraftdream/rush/internal/config"
	"github.com/PHPCraftdream/rush/internal/kit/sync/pubsub"
	runq "github.com/PHPCraftdream/rush/internal/session/run/sessionrun"
	coresession "github.com/PHPCraftdream/rush/internal/session/service"
	"github.com/PHPCraftdream/rush/internal/store/message"
	"github.com/google/uuid"
)

// A rebuilt delegation has no live answer binding.
func (c *coordinator) rebuiltChildQuestionState(ctx context.Context, sessionID string) (*batchChildQuestionState, error) {
	delegated, err := batchflow.RebuiltChildQuestionState(ctx, sessionID, c.isDurableDelegationChild)
	if err != nil {
		return nil, err
	}
	if !delegated {
		return nil, nil
	}
	return &batchChildQuestionState{Route: false}, nil
}

// Durable run-queue call rebuild and execution for the RunQueuePump.
// Extracted from coordinator_interrupt.go — pure code move, bodies unchanged.

// RebuildSessionAgentCall reconstructs a full SessionAgentCall from SessionAgentCallData
// for run queue pump execution (task #340, ROUND 3 migration).
//
// It reconstructs the live Model objects (with fantasy.LanguageModel and CatwalkCfg)
// from the serialized ModelCfg using the coordinator's provider configs and catwalk registry.
// ProviderOptions/Temperature/TopP/TopK/FrequencyPenalty/PresencePenalty are NOT
// reconstructed here — they are pure functions of (Model, ProviderConfig) computed
// via mergeCallOptions during normal execution path.
//
// R12-H2b §2.2 fence transfer: rowID is the leased run-queue entry's durable
// id ("" for callers without one — the row-keyed Continuation holder release
// then becomes a no-op). A row carrying a DiskRequirement resolves/acquires
// its fence BEFORE scope canonicalization or any other step; a legacy row
// marked HostDiskProvider with NO envelope fails closed terminal. A row
// with neither envelope nor HostDiskProvider mark still consults the fence
// with a nil source: a newly originated session-level continuation gets its
// baseline from the persisted session metadata (§2.2), so a fenced session
// cannot be restarted on the OS disk by an unmarked row. On success
// the Continuation owner transfers to a fresh Call owner registered on the
// rebuilt call's build scope; on ANY failure after acquisition both the prep
// token and the row-keyed holder are released, so a refused row never leaks
// the binding pin.
func (c *coordinator) RebuildSessionAgentCall(ctx context.Context, rowID string, data coresession.SessionAgentCallData) (SessionAgentCall, error) {
	authorities, authorityErr := c.restoreFinalizationQueuedCall(ctx, rowID, data)
	if authorityErr != nil {
		if data.DiskRequirement != nil {
			releaseDurableContinuationOwner(c.diskCaps, data.DiskRequirement.BindingID, rowID)
		}
		return SessionAgentCall{}, &ErrCallAlreadyAttempted{Err: authorityErr}
	}
	// R12-H2b §2.2: a legacy row says a provider rode the call, but the
	// envelope that names it does not exist — rebuilding could only mean
	// OS disk. Terminal, so the pump never retries a row that can never
	// succeed differently.
	if data.DiskRequirement == nil && data.HostDiskProvider {
		slog.Error("agent: refusing to rebuild a durable row marked host-disk-provider but carrying no resolvable execution requirement; rebuilding it would silently restart the turn on the real disk",
			"session_id", data.SessionID, "logical_call_id", data.LogicalCallID)
		return SessionAgentCall{}, &ErrCallAlreadyAttempted{
			Err: fmt.Errorf("%w: durable row is marked host-disk-provider but carries no resolvable execution requirement (session=%s)", ErrDiskProviderUnavailable, data.SessionID),
		}
	}

	// R12-H2b §2.2: resolve and acquire the fence FIRST, before scope
	// canonicalization or model/tool work, so the binding cannot be pruned
	// under the rebuild. The row-keyed Continuation holder (held by the
	// durable producer since enqueue) is released here in BOTH outcomes —
	// transfer-to-call below, or any refusal after this point.
	var prep *preparedContinuation
	if data.DiskRequirement != nil {
		resolved, prepErr := c.PrepareContinuation(ctx, data.SessionID, data.DiskRequirement)
		if prepErr != nil {
			releaseDurableContinuationOwner(c.diskCaps, data.DiskRequirement.BindingID, rowID)
			return SessionAgentCall{}, &ErrCallAlreadyAttempted{
				Err: fmt.Errorf("%w: durable row's disk provider is unavailable (session=%s): %s", ErrDiskProviderUnavailable, data.SessionID, prepErr),
			}
		}
		prep = resolved
	} else if !data.HostDiskProvider {
		// R12-H2b §2.2 / acceptance 14: a provider-less unmarked continuation
		// is fenced by the persisted session metadata. An unfenced session
		// resolves (nil, nil) and leaves prep nil, so the rebuild is unchanged
		// beyond one PK SELECT.
		resolved, prepErr := c.PrepareContinuation(ctx, data.SessionID, nil)
		if prepErr != nil {
			return SessionAgentCall{}, &ErrCallAlreadyAttempted{
				Err: fmt.Errorf("%w: unmarked continuation of a fenced session cannot resolve its provider (session=%s): %s", ErrDiskProviderUnavailable, data.SessionID, prepErr),
			}
		}
		prep = resolved
	}
	releasePrep := func() {
		if prep == nil {
			return
		}
		bindingID := prep.requirement.BindingID
		prep.release()
		releaseDurableContinuationOwner(c.diskCaps, bindingID, rowID)
	}

	var rebuiltCallOptions *CallOptions
	defer func() {
		if value := recover(); value != nil {
			releasePrep()
			if rebuiltCallOptions != nil {
				rebuiltCallOptions.BuildScope.Close()
			}
			panic(value)
		}
	}()

	if role := RequestedModelRole(data.RequestedModelRole); role != "" && !role.Valid() {
		releasePrep()
		return SessionAgentCall{}, &ErrCallAlreadyAttempted{Err: ErrAgentRoleInvalid}
	}

	var smartModel, fastModel Model
	var err error

	// Determine which models to rebuild using a single atomic snapshot.
	cfg, _ := c.cfg.Snapshot()
	var smartCfg, fastCfg config.SelectedModel
	if data.SmartModel != nil {
		smartCfg = fromSessionModelCfg(*data.SmartModel)
	} else {
		// Use default config for smart model
		smartCfg = cfg.Models[config.SelectedModelTypeSmart]
	}

	if data.FastModel != nil {
		fastCfg = fromSessionModelCfg(*data.FastModel)
	} else {
		// Use default config for fast model
		fastCfg = cfg.Models[config.SelectedModelTypeFast]
	}

	// Build both models (buildModelsFromCfg requires both)
	smartModel, fastModel, err = c.buildModelsFromCfg(ctx, cfg, smartCfg, fastCfg, false)
	if err != nil {
		releasePrep()
		return SessionAgentCall{}, fmt.Errorf("failed to rebuild models from config: %w", err)
	}

	// cfg here is the SAME atomic snapshot captured above (line ~437) for the
	// smart/fast model rebuild -- NOT a fresh c.cfg.Config() read. A reload
	// landing between the model rebuild above and this provider-options lookup
	// used to be able to hand back provider options from a DIFFERENT config
	// generation than the model itself was built from (task #577/P1-2) -- the
	// entire point of durable recovery is that replaying a call reproduces
	// exactly what was queued, which requires reading provider options from
	// the same generation the model came from.
	//
	// sessionAgent.Run reads ProviderOptions/Temperature/TopP/TopK/FrequencyPenalty/
	// PresencePenalty directly off the call (agent.go's fantasy.AgentStreamCall
	// construction) -- it does NOT recompute them from SmartModel itself. Every
	// other call-site populates these via mergeCallOptions before the call ever
	// reaches Run, so we must do the same here or every durably-recovered call
	// silently loses its provider options and sampling knobs.
	smartProviderCfg, _ := cfg.Providers.Get(smartModel.ModelCfg.Provider)
	providerOptions, temp, topP, topK, freqPenalty, presPenalty := mergeCallOptions(data.SessionID, smartModel, smartProviderCfg)

	// R4-1/R4-2/R4-3: recompile and rebind the call's OWN restricted-run
	// policy from the spec serialized on the durable row. This is what
	// makes the R3-4 per-call arming in runOwned (SetSessionRunAllowlistForCall,
	// keyed by this call's LogicalCallID) apply to durable restarts: each
	// rebuilt call is judged by the policy ITS caller declared, never by a
	// session-wide last-writer-wins baseline, and its sub-agents inherit
	// both auto-approval and the restriction (runSubAgent →
	// InheritSessionRunAllowlist). A nil spec — rows persisted before the
	// spec field existed, or rows queued by non-ExecuteRun callers — arms
	// nothing: such a turn keeps the historical fallback chain (session
	// baseline if one is armed in this process, else the process-wide
	// gate). That is deliberately NOT a synthetic deny-all: web-origin
	// durable calls belong to interactive sessions whose permission
	// requests must still reach the UI, and the gate is only consulted on
	// the auto-approve path anyway. BuildRunAllowlist drops unparseable
	// patterns and reports them; the compiled allowlist stays restricted
	// even then, so a corrupted spec fails closed per pattern.
	var rebuiltRunAllowlist *permission.RunAllowlist
	if data.RunAllowlistSpec != nil {
		compiledRebuilt, compileErr := permission.BuildRunAllowlist(permission.RunAllowlistSpec{
			Restrict:   data.RunAllowlistSpec.Restrict,
			AllowTools: data.RunAllowlistSpec.AllowTools,
			AllowBash:  data.RunAllowlistSpec.AllowBash,
		})
		if compileErr != nil {
			slog.Warn("RebuildSessionAgentCall: dropped invalid restricted-run patterns from the durable row's policy spec",
				"session_id", data.SessionID, "err", compileErr)
		}
		rebuiltRunAllowlist = &compiledRebuilt
	}

	// T12: recompile and rebind the call's OWN folder scope from the spec
	// serialized on the durable row. CallOptions is json:"-" and never
	// survives the queue handoff, so without this a rebuilt scoped call
	// would carry no FolderScope at all and fall back to the shared
	// unscoped toolset — the silent restart promotion T12 exists to
	// prevent. A nil spec arms nothing: unscoped calls, web-origin rows
	// (never folder-scoped today), and pre-migration rows keep the
	// historical fallback unchanged. A spec that FAILS to canonicalize or
	// recompile keeps the zero FolderScope — which denies every operation
	// on every path — so a corrupted or unresolvable row fails CLOSED (a
	// file-blind turn that can still talk) rather than open (an unscoped
	// one with the full legacy file surface). That is the same direction
	// as the run-allowlist handling above, where dropped patterns leave
	// the compiled matcher restricted.
	//
	// R5-2 (P0 security review): the persisted spec is raw (never
	// canonicalized before persisting, see ExecuteRun), so it is
	// canonicalized here with the SAME resolveScopedPath algorithm every
	// REQUESTED item path goes through, exactly like the initial in-process
	// compile does.
	//
	// R12-H2b §2.2: a rebuilt call that carries a fence canonicalizes its
	// scope WITH the resolved provider, not against the real disk — the
	// nil disk argument was only correct while no provider could survive
	// the queue. prep was acquired at the top, so the provider is live
	// here; the OS-disk (nil) argument stays for every unfenced row.
	//
	// R5-3 (P0 security review): this used to be the ONLY thing
	// rebuiltCallOptions ever carried — a rebuilt call's DisableSubAgents,
	// ModelRole and timeout-watchdog policy were silently dropped even
	// though CallOptionsSpec now persists them, because this block never
	// looked at that field at all. Reconstruct the primitive fields FIRST
	// (fromSessionCallOptionsSpec needs no compilation, unlike FolderScope
	// below) and layer the compiled scope on top when the row also
	// declares one, so every replay-relevant field lands on the SAME
	// CallOptions value together. A row carrying neither spec still
	// leaves rebuiltCallOptions nil, exactly as before this fix.
	//
	// R6-4 (P2 security review round 6): fromSessionCallOptionsSpec now
	// refuses a non-nil spec whose Version does not match the current
	// coresession.CallOptionsSpecVersion instead of partially decoding it —
	// propagate that refusal here rather than swallowing it, so a row
	// written by a newer/older binary's incompatible schema fails the
	// whole restart closed instead of silently running with whatever
	// subset of fields happened to decode.
	if data.CallOptionsSpec != nil || data.FolderScopeSpec != nil {
		var err error
		rebuiltCallOptions, err = fromSessionCallOptionsSpec(data.CallOptionsSpec)
		if err != nil {
			releasePrep()
			return SessionAgentCall{}, fmt.Errorf(
				"RebuildSessionAgentCall: refusing durable row with an incompatible CallOptionsSpec: %w", err)
		}
		if rebuiltCallOptions == nil {
			rebuiltCallOptions = &CallOptions{}
		}
		if rebuiltCallOptions.BuildScope == nil {
			EnsureCallBuildScope(rebuiltCallOptions)
		}
	}
	if data.FolderScopeSpec != nil {
		var compiledScope permission.FolderScope
		var canonDisk tools.DiskProvider
		if prep != nil {
			canonDisk = prep.provider
		}
		canonSpec, canonErr := tools.CanonicalizeFolderScopeSpec(
			ctx, canonDisk, *fromSessionFolderScopeSpec(data.FolderScopeSpec))
		if canonErr != nil {
			slog.Error("RebuildSessionAgentCall: the durable row's folder-scope spec failed to canonicalize; scoping the rebuilt turn to deny-everything",
				"session_id", data.SessionID, "err", canonErr)
		} else {
			var scopeErr error
			compiledScope, scopeErr = permission.BuildFolderScope(canonSpec)
			if scopeErr != nil {
				slog.Error("RebuildSessionAgentCall: the durable row's folder-scope spec failed to recompile; scoping the rebuilt turn to deny-everything",
					"session_id", data.SessionID, "err", scopeErr)
			}
		}
		rebuiltCallOptions.FolderScope = &compiledScope
	}
	if rebuiltCallOptions != nil && rebuiltCallOptions.FolderScope != nil {
		replayCtx := WithCallOptions(ctx, rebuiltCallOptions)
		if err := c.rejectScopedCallOnCLIProvider(replayCtx, "smart", smartProviderCfg); err != nil {
			releasePrep()
			return SessionAgentCall{}, err
		}
		if workerModelCfg, ok := cfg.Models[config.SelectedModelTypeWorker]; ok && workerModelCfg.Model != "" {
			if workerProviderCfg, ok := cfg.Providers.Get(workerModelCfg.Provider); ok {
				if err := c.rejectScopedCallOnCLIProvider(replayCtx, "worker", workerProviderCfg); err != nil {
					releasePrep()
					return SessionAgentCall{}, err
				}
			}
		}
	}

	questionState, err := c.rebuiltChildQuestionState(ctx, data.SessionID)
	if err != nil {
		releasePrep()
		return SessionAgentCall{}, err
	}

	// R12-H2b §2.2 fence transfer: every fallible rebuild step has passed.
	// Bind a fresh Call owner to the fence's live binding, register its
	// release on the rebuilt call's build scope (closed by
	// RunSessionAgentCall when the call's execution ends or fails), stamp
	// the requirement, and release both the prep token and the row-keyed
	// holder — the transfer is complete.
	if prep != nil {
		if rebuiltCallOptions == nil {
			rebuiltCallOptions = &CallOptions{}
		}
		EnsureCallBuildScope(rebuiltCallOptions)
		requirement := prep.requirement
		opts, callRelease, bindErr := bindExistingCallDiskBinding(c.diskCaps, requirement.BindingID, uuid.NewString(), rebuiltCallOptions)
		if bindErr != nil {
			releasePrep()
			return SessionAgentCall{}, &ErrCallAlreadyAttempted{
				Err: fmt.Errorf("%w: durable row's disk provider could not be re-bound (session=%s): %s", ErrDiskProviderUnavailable, data.SessionID, bindErr),
			}
		}
		opts.Requirement = &requirement
		opts.BuildScope.Register(callRelease)
		rebuiltCallOptions = opts
		prep.release()
		releaseDurableContinuationOwner(c.diskCaps, requirement.BindingID, rowID)
	}

	contract := agentcall.CloneRoleContractForCall(data.RoleContract)
	if contract != nil {
		if err := contract.Validate(); err != nil {
			releasePrep()
			return SessionAgentCall{}, fmt.Errorf("RebuildSessionAgentCall: invalid durable role contract: %w", err)
		}
		if rebuiltCallOptions != nil && rebuiltCallOptions.RoleContract != nil && !rebuiltCallOptions.RoleContract.Equal(contract) {
			releasePrep()
			return SessionAgentCall{}, ErrAgentRoleMismatch
		}
	}
	if contract == nil && rebuiltCallOptions != nil {
		contract = agentcall.CloneRoleContractForCall(rebuiltCallOptions.RoleContract)
	}
	if contract != nil && data.RequestedModelRole != "" && contract.Name != data.RequestedModelRole {
		releasePrep()
		return SessionAgentCall{}, ErrAgentRoleMismatch
	}
	if contract == nil && data.RequestedModelRole != "" && !RequestedModelRole(data.RequestedModelRole).Builtin() {
		releasePrep()
		return SessionAgentCall{}, ErrAgentRoleUnconfigured
	}
	if contract != nil && (rebuiltCallOptions == nil || rebuiltCallOptions.RoleContract == nil) {
		rebuiltCallOptions = WithRoleContractCopy(rebuiltCallOptions, contract)
	}
	call := SessionAgentCall{
		FinalizationAuthorities: authorities,
		SessionID:               data.SessionID,
		LogicalCallID:           data.LogicalCallID, // P2-1 fix: restore stable ID
		Prompt:                  data.Prompt,
		Attachments:             data.Attachments,
		ProviderOptions:         providerOptions,
		MaxOutputTokens:         data.MaxOutputTokens,
		Temperature:             temp,
		TopP:                    topP,
		TopK:                    topK,
		FrequencyPenalty:        freqPenalty,
		PresencePenalty:         presPenalty,
		NonInteractive:          data.NonInteractive,
		RequestedModelRole:      RequestedModelRole(data.RequestedModelRole),
		RequestedModelSource:    data.RequestedModelSource,
		// recompiled from the durable row's spec (R4-1).
		RunAllowlist: rebuiltRunAllowlist,
		// Keep the spec on the rebuilt call so a re-queued copy re-serializes it.
		RunAllowlistSpec: fromSessionRunAllowlistSpec(data.RunAllowlistSpec),
		FolderScopeSpec:  fromSessionFolderScopeSpec(data.FolderScopeSpec),
		// The recompiled scope rides in CallOptions (json:"-",
		// process-local); RunSessionAgentCall rebinds the toolset from it.
		CallOptions:          rebuiltCallOptions,
		RoleContract:         contract,
		SystemPromptOverride: data.SystemPromptOverride,
		MaxCost:              data.MaxCost,
		MaxTokens:            data.MaxTokens,
		ExistingMessageID:    data.ExistingMessageID,
		InjectID:             data.InjectID,
		SmartModel:           &smartModel,
		FastModel:            &fastModel,
		PersistSmartModel:    data.PersistSmartModel,
		PersistFastModel:     data.PersistFastModel,
		SystemPromptPrefix:   data.SystemPromptPrefix,
		SystemPrompt:         data.SystemPrompt,
		// R5-7 (P2 security review): restore the persisted entry-channel
		// origin. Both ToSessionAgentCallData/FromSessionAgentCallData
		// already round-trip Origin, but this rebuild path constructs its
		// own SessionAgentCall literal from `data` directly rather than
		// calling FromSessionAgentCallData, so it must copy the field
		// itself or a replayed call silently reverts to
		// message.OriginUnspecified despite the durable row carrying the
		// real value — disagreeing with the audit/transport metadata of
		// the request that actually entered the queue.
		Origin:              data.Origin,
		AutoResumed:         data.AutoResumed,
		BackgroundJobNotice: data.BackgroundJobNotice,
		// Mark as originating from the durable queue so mailbox.submit can
		// skip mb.submitted for this call (P0-1: avoid double-execution).
		// See agent.SessionAgentCall.FromDurableQueue documentation.
		FromDurableQueue: true,
		BatchQuestion:    questionState,
	}
	if call.RoleContract != nil {
		if call.CallOptions == nil {
			call.CallOptions = &CallOptions{}
		}
		call.CallOptions.RoleContract = agentcall.CloneRoleContractForCall(call.RoleContract)
	}
	return call, nil
}

// RunSessionAgentCall executes a SessionAgentCall directly for run queue pump execution
// (task #340, ROUND 3 migration). This bypasses the normal buildCall path since the
// call is already fully reconstructed with all necessary data.
func (c *coordinator) RunSessionAgentCall(ctx context.Context, call SessionAgentCall) (*fantasy.AgentResult, error) {
	sessionID := call.SessionID
	// gh#10d: claim scope ownership at ENTRY, BEFORE the ready gate — the
	// gate's sticky failure is one of this method's return paths, and on the
	// old code the scope-close defer sat after it, so a rebuilt Call owner
	// transferred by RebuildSessionAgentCall leaked whenever the gate
	// failed. queued-call-owned scopes are still NOT closed here: they are
	// closed by the call resolution hook when rejected, superseded, or
	// completed. close is nil-receiver safe, and idempotent.
	ownsScope := call.CallOptions != nil && call.OnQueueResolved == nil
	if ownsScope {
		defer call.CallOptions.BuildScope.Close()
	}
	if err := c.readyWg.Wait(); err != nil {
		return nil, err
	}
	runAgent, driverErr := c.finalizationQueueDriverForRun(ctx, call)
	if driverErr != nil {
		return nil, &ErrCallAlreadyAttempted{Err: driverErr}
	}
	if call.BatchQuestion == nil {
		state, err := c.rebuiltChildQuestionState(ctx, sessionID)
		if err != nil {
			return nil, err
		}
		call.BatchQuestion = state
	}
	ctx = batchmeta.ArmBatchQuestionTurnContext(ctx, call, state.WithQuestionContext, withBatchAgentQuestionBinding)
	// Durable calls bypass runInternal, so wire both result identities here.
	// The session callback is also required when a background pump execution is
	// later observed by DrainSessionNow.
	originalOnAssistantMessageCreated := call.OnAssistantMessageCreated
	if recorder := callResultRecorderFrom(ctx); recorder != nil {
		recorder.BeginCall()
		record := recorder.Capture()
		call.OnAssistantMessageCreated = func(id string) {
			record(id)
			runq.RecordExecutionAssistantIdentity(ctx, id)
			if originalOnAssistantMessageCreated != nil {
				originalOnAssistantMessageCreated(id)
			}
		}
	} else {
		call.OnAssistantMessageCreated = func(id string) {
			runq.RecordExecutionAssistantIdentity(ctx, id)
			if originalOnAssistantMessageCreated != nil {
				originalOnAssistantMessageCreated(id)
			}
		}
	}

	ctx = sessionprompt.WithCallOrigin(ctx, call.Origin)
	var roleErr error
	call, roleErr = c.restoreRequestedDelegationCall(ctx, call)
	if roleErr != nil {
		return nil, roleErr
	}
	ctx, remainingDepth, err := withPersistedCallAgentDepth(ctx, c.sessions, &call)
	if err != nil {
		return nil, fmt.Errorf("resolve queued session agent depth: %w", err)
	}

	// R4-3: after a REAL process restart the permission service's
	// autoApproveSessions map is empty (it is in-memory only, like
	// everything else the pump used to lose), so the first
	// permission-requiring tool call of a rebuilt non-interactive turn
	// would enter the interactive path and hang on a UI responder a
	// detached pump run does not have. A rebuilt call that carries a
	// policy spec is by construction an ExecuteRun-lineage call — only
	// ExecuteRun attaches WithRunAllowlistSpec, and it always
	// auto-approves its session — so its presence is the durable marker
	// that THIS session was being driven non-interactively. Re-arm it.
	// Idempotent for the in-process pump case (ExecuteRun already armed
	// it). Calls with no spec (web-origin durable calls, pre-migration
	// rows) are left exactly as before: interactive sessions must keep
	// reaching the UI, and a legacy row restarts with the pre-R4-3 status
	// quo. SessionAgentCall.NonInteractive would be the more direct
	// signal, but it is only set for sub-agent calls today and stamping it
	// on top-level runs would also change desktop-notify behavior
	// (agent_turn's `!call.NonInteractive` notification gate), which this
	// fix deliberately does not touch.
	if call.RunAllowlistSpec != nil && c.permissions != nil {
		c.permissions.AutoApproveSession(sessionID)
	}

	// T12: rebind the rebuilt call's scoped filesystem toolset. The turn
	// consumes call.Tools (runTurn), which is json:"-" and nil for every
	// pump-rebuilt call — and that nil falls back to the SHARED agent
	// toolset, which is unscoped. With the recompiled CallOptions from
	// RebuildSessionAgentCall, rebuild the per-call toolset exactly like
	// resolveSessionModels does for an in-process scoped call: attach the
	// options to THIS turn's context (buildTools and every sub-agent
	// build it spawns read CallOptions from ctx) and pin the freshly
	// built slice onto the call. A nil slice from pinCallTools must fail
	// the turn, NOT fall back to the shared toolset: for a call we KNOW
	// was scoped, the shared toolset IS the unrestricted restart T12
	// exists to prevent, so a build failure refuses the row (the pump
	// retries it) — the fail-closed direction.
	//
	// R5-3 (P0 security review): the trigger used to be FolderScope alone.
	// DisableSubAgents and ModelRole ALSO decide the pinned toolset
	// (applyCallDisableSubAgents, coordinator_tools.go reads both off the
	// ctx-carried CallOptions), so a rebuilt --agents single call with no
	// folder scope used to skip this block entirely, leave call.Tools nil,
	// and silently fall back to the shared toolset — regaining the
	// delegation tools (agent/agentic_fetch) it was declared not to have.
	// Widen the trigger to any of the three.
	//
	// R6-3 (P1 security review, round 6): the fail-closed refusal below
	// USED to be scoped to only scopedCallToolsRequired(ctx) — which, at
	// the time, only covered FolderScope/DiskProvider — so a
	// DisableSubAgents/ModelRole-only build failure fell all the way
	// through this if/else to the untouched, still-nil call.Tools, which
	// resolves to the shared unscoped toolset at turn start
	// (agent_turn.go). That is precisely the fail-open widening this
	// block exists to prevent, just for a different pair of fields than
	// the ones it originally guarded. scopedCallOptionsRequireDistinctTools
	// (coordinator_models.go) now agrees with this block's own trigger
	// condition — FolderScope, DiskProvider, DisableSubAgents, or a
	// non-empty ModelRole — so pinCallTools itself returns a non-nil error
	// in every case this outer `if` is entered and the build fails; there
	// is no longer a live "fall back to shared toolset" branch inside this
	// block at all.
	if scopedCallOptionsRequireDistinctTools(call.CallOptions) || remainingDepth == 0 {
		ctx = WithCallOptions(ctx, call.CallOptions)
		cfg, _ := c.cfg.Snapshot()
		scopedTools, err := c.pinCallTools(ctx, cfg)
		if err == nil && scopedTools == nil && remainingDepth == 0 {
			err = errors.New("exhausted agent depth requires a pinned toolset")
		}
		if err != nil {
			// Assembly error: the build scope closes here, releasing this
			// call's construction owners (R12-H2 §1.2).
			if call.CallOptions != nil {
				call.CallOptions.BuildScope.Close()
			}
			return nil, fmt.Errorf(
				"failed to build the rebuilt call's tool-shaping toolset; refusing to restart the turn on the shared unscoped toolset: %w", err)
		}
		call.Tools = scopedTools
	}

	// Interrupt-inject ticker: watches pending_injects for interrupt=true rows
	// written by `rush sessions inject --interrupt` in another process, and
	// (on the first hit) cancels the running turn and requeues the referenced
	// message so it picks up immediately. Bound to this turn's lifetime via
	// tickerCtx — stopped by the defer as soon as run() returns, so no
	// idle-process polling. The defer ensures the ticker goroutine has joined
	// before RunSessionAgentCall returns.
	tickerCtx, stopTicker := context.WithCancel(ctx)
	tickerDone := c.startInterruptTicker(tickerCtx, sessionID)
	// defers run LIFO: stopTicker (cancel tickerCtx) must fire before we
	// wait on tickerDone, or the join blocks forever waiting for a
	// goroutine that's still parked on <-ctx.Done().
	defer func() {
		stopTicker()
		<-tickerDone
	}()

	// gh#10d: the queued-call-owned-scope distinction and the durable scope
	// close now live in the ENTRY defer at the top of this method.

	return runAgent.Run(ctx, call)
}

// runAwaitingAdmission: a blocking helper for callers that need the REAL
// outcome of a Run() call even when the mailbox was busy and this specific
// invocation only queued it (#1036).

// runAwaitingAdmission runs call on agent and, if THIS invocation queues the
// call instead of executing it (mailbox busy, non-fail-fast), blocks
// (bounded by ctx) until the queued call's own eventual turn -- run by
// whichever goroutine drains the mailbox -- resolves, and returns THAT
// turn's outcome instead of (nil, nil). Blocking (not a returned future) is
// deliberate: every existing caller that needs this (runSubAgent) already
// calls Run synchronously and immediately consumes *fantasy.AgentResult, so
// a blocking helper needs no restructuring of that code, and per the design
// doc's own structured-concurrency principle, waiting on live work is
// correct behavior here, not a hang -- the queued turn WILL end.
//
// queued reports whether this call's own turn was admitted immediately
// (false) or had to wait behind another owner (true) -- callers that only
// need OBSERVABILITY (wakeSession's failure-visibility bookkeeping) read
// this without blocking by NOT calling this helper at all: they call
// agent.Run directly with a turnAdmission armed on ctx and check
// wasQueued() themselves -- queued is an EXPECTED, non-failure outcome for a
// wake (the notice is already durable), so there is nothing to await there.
func (c *coordinator) runAwaitingAdmission(ctx context.Context, agent SessionAgent, call SessionAgentCall) (result *fantasy.AgentResult, err error, queued bool) {
	type outcome struct {
		result *fantasy.AgentResult
		err    error
	}
	done := make(chan outcome, 1)
	// resolveOnce guards the hook itself, independent of the channel's own
	// buffering: this call's outcome must be delivered exactly once even if
	// something upstream (a future call site, not any today) ever invokes
	// OnQueueResolved more than once for the same call.
	var resolveOnce sync.Once
	call.OnQueueResolved = func(r *fantasy.AgentResult, e error) {
		resolveOnce.Do(func() {
			select {
			case done <- outcome{r, e}:
			default:
			}
		})
	}
	admission := agentcall.NewTurnAdmission()
	result, err = agent.Run(agentcall.WithTurnAdmission(ctx, admission), call)
	if !(result == nil && err == nil && admission.WasQueued()) {
		return result, err, false
	}
	select {
	case o := <-done:
		return o.result, o.err, true
	case <-ctx.Done():
		return nil, ctx.Err(), true
	}
}

// buildCall assembles the SessionAgentCall for the current agent + model
// state. Extracted so InterruptAndSend can queue a call shaped exactly like
// runInternal would.
//
// pinned is ALWAYS non-nil: every caller resolves from the session DB or
// config defaults before calling buildCall. This ensures session-scoped model
// overrides are respected even on cross-process paths (e.g., interrupt requeue).
func (c *coordinator) buildCall(ctx context.Context, sessionID, prompt string, pinned *resolvedOverrides, attachments []message.Attachment) (SessionAgentCall, error) {
	if pinned == nil {
		return SessionAgentCall{}, errors.New("buildCall: pinned is required; caller must resolve session models first")
	}

	model := pinned.smart

	maxTokens := model.CatwalkCfg.DefaultMaxTokens
	if model.ModelCfg.MaxTokens != 0 {
		maxTokens = model.ModelCfg.MaxTokens
	}

	if !model.CatwalkCfg.SupportsImages && attachments != nil {
		filteredAttachments := make([]message.Attachment, 0, len(attachments))
		for _, att := range attachments {
			if att.IsText() {
				filteredAttachments = append(filteredAttachments, att)
			}
		}
		attachments = filteredAttachments
	}

	// pinned.providerCfg was resolved from the SAME snapshot pinned.smart
	// came from (task #341/P1-1) -- a live c.cfg.Config() read here would
	// reintroduce the torn-read this whole `pinned` threading exists to
	// close, since buildCall may run well after resolveSessionModels did
	// (e.g. for a queued replacement call, per the comment below).
	providerCfg := pinned.providerCfg
	if providerCfg.ID == "" {
		return SessionAgentCall{}, errModelProviderNotConfigured
	}
	// A per-call --allow-peak-hours waives the window here too.
	if opts := callOptionsFrom(ctx); opts == nil || !opts.AllowPeakHours {
		if err := checkPeakHours(providerCfg); err != nil {
			return SessionAgentCall{}, err
		}
	}

	mergedOptions, temp, topP, topK, freqPenalty, presPenalty := mergeCallOptions(sessionID, model, providerCfg)
	sessionSystemPrompt := c.sessionPromptForCall(ctx, sessionID, pinned)

	pinnedSmart := model
	// R1-1: carry whatever per-call options the arming context holds so a
	// queued replacement (InterruptAndSend) keeps its own policy when it
	// eventually starts, however long the queue delay is.
	callOpts := callOptionsFrom(ctx)
	if callOpts != nil {
		EnsureCallBuildScope(callOpts)
	}
	autoResumed, backgroundJobNotice := sessionprompt.NoticeFlagsFrom(ctx)

	call := SessionAgentCall{
		SessionID:            sessionID,
		Prompt:               prompt,
		Attachments:          attachments,
		MaxOutputTokens:      maxTokens,
		ProviderOptions:      mergedOptions,
		Temperature:          temp,
		TopP:                 topP,
		TopK:                 topK,
		FrequencyPenalty:     freqPenalty,
		PresencePenalty:      presPenalty,
		SystemPromptOverride: sessionSystemPrompt,
		// Preserve the accepted call's policy when this run is queued as a
		// mailbox follow-up and later executed under the owner's context.
		CallOptions:  callOpts,
		RoleContract: modelkit.CloneRoleContractFromCallOptions(callOpts),
		// R3-4: this call's restricted-run policy, armed at turn start; the
		// uncompiled spec travels too so the durable queue can persist it.
		RunAllowlist:        runAllowlistFrom(ctx),
		RunAllowlistSpec:    runAllowlistSpecFrom(ctx),
		FolderScopeSpec:     folderScopeSpecFrom(ctx),
		SmartModel:          &pinnedSmart,
		LogicalCallID:       uuid.New().String(), // P2-1: generate stable ID once
		AutoResumed:         autoResumed,
		BackgroundJobNotice: backgroundJobNotice,
		IsDrain:             sessionprompt.IsDrainCallFrom(ctx),
	}
	// Stamp the entry-channel origin at BUILD time, not message-creation
	// time: the call may be queued as an InterruptAndSend replacement and
	// drained much later under a DIFFERENT turn's context, so the sender's
	// origin must travel on the call struct itself.
	call.Origin = sessionprompt.CallOriginFrom(ctx)
	// R12-H2b §2.2: a run armed with an execution requirement envelope
	// stamps it onto the built call so durable producers can persist and
	// carry it (diskRequirementForCall reads this field first).
	if callOpts != nil && callOpts.Requirement != nil {
		call.DiskRequirement = callOpts.Requirement
	}
	// Pinning matters more here than in runInternal: this call is QUEUED as a
	// replacement and may not start for a while, so the gap between "options
	// computed" and "turn starts" is unbounded rather than a few lines.
	pinned.pin(&call)
	// A batch delegation child's freshly built call (interrupt replacement,
	// interrupt tick, InterruptAndSend) must carry the delegation's frozen
	// question capability and its shaped child toolset — buildCall resolves
	// from the caller's context and cannot know them.
	if err := c.inheritBatchQuestionState(ctx, sessionID, &call); err != nil {
		return SessionAgentCall{}, err
	}
	return call, nil
}

// inheritSessionEffort fills an override slot's empty reasoning effort from
// the session's durable effort, but only when the slot names the session's
// own model: the effort was recorded for that model, and applyModelOverrides
// deliberately clears the effort whenever the model differs.
func inheritSessionEffort(smart, fast *ModelOverride, sess coresession.Session) {
	if smart != nil && smart.ReasoningEffort == "" && sess.SmartModelReasoningEffort != "" &&
		smart.Model == sess.SmartModelID && smart.Provider == sess.SmartModelProvider {
		smart.ReasoningEffort = sess.SmartModelReasoningEffort
	}
	if fast != nil && fast.ReasoningEffort == "" && sess.FastModelReasoningEffort != "" &&
		fast.Model == sess.FastModelID && fast.Provider == sess.FastModelProvider {
		fast.ReasoningEffort = sess.FastModelReasoningEffort
	}
}

// The concrete host adapter the subagentsComponent runs over (the
// subagentsComponent host pattern; the thin coordinator delegates live in
// subagents_component.go).

type coordinatorSubAgentHost struct{ coordinator *coordinator }

func newSubagentsComponent(c *coordinator) *subagentsComponent {
	return &subagentsComponent{host: coordinatorSubAgentHost{coordinator: c}}
}

func (h coordinatorSubAgentHost) readyWg() *readyGate { return &h.coordinator.readyWg }
func (h coordinatorSubAgentHost) sessions() coresession.Service {
	return h.coordinator.sessions
}
func (h coordinatorSubAgentHost) cfg() *config.ConfigStore { return h.coordinator.cfg }
func (h coordinatorSubAgentHost) permissions() permission.Service {
	return h.coordinator.permissions
}

func (h coordinatorSubAgentHost) notify() pubsub.Publisher[notify.Notification] {
	return h.coordinator.notify
}

func (h coordinatorSubAgentHost) subAgentDrivers() *toolwrap.Registry {
	return h.coordinator.subAgentDrivers
}

func (h coordinatorSubAgentHost) currentAgent() SessionAgent {
	return h.coordinator.currentAgent
}

func (h coordinatorSubAgentHost) resolveRequestedDelegationModel(ctx context.Context, cfg *config.Config, parentID string, role RequestedModelRole) (delegationRoleModel, error) {
	return h.coordinator.resolveRequestedDelegationModel(ctx, cfg, parentID, role)
}

func (h coordinatorSubAgentHost) batchHeldQuestionResumeHint(ctx context.Context, owner string) string {
	return h.coordinator.batchHeldQuestionResumeHint(ctx, owner)
}

func (h coordinatorSubAgentHost) batchHeldQuestionResumeRefusal(ctx context.Context, owner, child string) string {
	return h.coordinator.batchHeldQuestionResumeRefusal(ctx, owner, child)
}

func (h coordinatorSubAgentHost) resetConsecutiveResume(sessionID string) {
	h.coordinator.resetConsecutiveResume(sessionID)
}

func (h coordinatorSubAgentHost) buildModelsFromCfg(ctx context.Context, cfg *config.Config, smartModelCfg, fastModelCfg config.SelectedModel, isSubAgent bool) (Model, Model, error) {
	return h.coordinator.buildModelsFromCfg(ctx, cfg, smartModelCfg, fastModelCfg, isSubAgent)
}

func (h coordinatorSubAgentHost) buildCredentialModel(ctx context.Context, cfg *config.Config, creds *CredentialSet, choice ModelChoice) (Model, config.ProviderConfig, error) {
	return h.coordinator.buildCredentialModel(ctx, cfg, creds, choice)
}

func (h coordinatorSubAgentHost) resolveSubAgentModelOverride(ctx context.Context, sessionID string) (*Model, error) {
	return h.coordinator.resolveSubAgentModelOverride(ctx, sessionID)
}

func (h coordinatorSubAgentHost) workerSubAgentActiveForCall(ctx context.Context, cfg *config.Config) bool {
	return h.coordinator.workerSubAgentActiveForCall(ctx, cfg)
}

func (h coordinatorSubAgentHost) refreshSubAgentSlotModel(ctx context.Context, cfg *config.Config, role config.SelectedModelType, model Model) (Model, bool) {
	return h.coordinator.refreshSubAgentSlotModel(ctx, cfg, role, model)
}

func (h coordinatorSubAgentHost) rebuildInputs(providerID string) (*config.Config, config.ProviderConfig, error) {
	return h.coordinator.rebuildInputs(providerID)
}

func (h coordinatorSubAgentHost) rebuildPinnedModel(ctx context.Context, cfg *config.Config, model Model, providerCfg config.ProviderConfig, isSubAgent bool) (Model, error) {
	return h.coordinator.rebuildPinnedModel(ctx, cfg, model, providerCfg, isSubAgent)
}

func (h coordinatorSubAgentHost) refreshOAuth2Token(ctx context.Context, providerCfg config.ProviderConfig) error {
	return h.coordinator.refreshOAuth2Token(ctx, providerCfg)
}

func (h coordinatorSubAgentHost) runAwaitingAdmission(ctx context.Context, agent SessionAgent, call SessionAgentCall) (result *fantasy.AgentResult, err error, queued bool) {
	return h.coordinator.runAwaitingAdmission(ctx, agent, call)
}

func (h coordinatorSubAgentHost) runWithUnauthorizedRetry(ctx context.Context, providerCfg config.ProviderConfig, fn func() error, rebuildCall func() error) error {
	return h.coordinator.runWithUnauthorizedRetry(ctx, providerCfg, fn, rebuildCall)
}

func (h coordinatorSubAgentHost) isUnauthorized(err error) bool {
	return modelkit.IsUnauthorized(err)
}

func (h coordinatorSubAgentHost) childQuestionPreamble(childSessionID string) string {
	return h.coordinator.childQuestionPreamble(childSessionID)
}

func (h coordinatorSubAgentHost) rebuiltChildQuestionState(ctx context.Context, sessionID string) (*batchChildQuestionState, error) {
	return h.coordinator.rebuiltChildQuestionState(ctx, sessionID)
}
