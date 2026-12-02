package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"charm.land/fantasy"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/batch/batchcore"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/batch/batchcore/modelcontrol"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/batch/batchexec/batchdispatch"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/batch/batchinst"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/batch/batchmeta"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/exec/sessionprompt"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/modelkit"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/policy/toolwrap"
	"github.com/PHPCraftdream/rush/internal/agent/tools"
	"github.com/PHPCraftdream/rush/internal/session/jobbatch"
	session "github.com/PHPCraftdream/rush/internal/session/service"
	"github.com/PHPCraftdream/rush/internal/store/message"
	"github.com/google/uuid"
)

type (
	batchModelControl = modelcontrol.Control[BatchInvocation]
)

func modelInvocationAtCall(ctx context.Context, inv BatchInvocation, call fantasy.ToolCall) (BatchInvocation, error) {
	inv.SessionID = tools.GetSessionFromContext(ctx)
	inv.MessageID = tools.GetMessageFromContext(ctx)
	inv.CallID = call.ID
	inv.Policy.MessageID = inv.MessageID
	inv.Policy.SupportsImages = tools.GetSupportsImagesFromContext(ctx)
	inv.Policy.ModelName = tools.GetModelNameFromContext(ctx)
	inv.Policy.RoleContract = parentRoleContractFrom(ctx)
	if inv.Policy.RoleContract != nil {
		inv.Policy.RoleContract = inv.Policy.RoleContract.Clone()
	}
	if opts := callOptionsFrom(ctx); opts != nil {
		if opts.AgentDepthSet {
			if inv.AgentDepthSet && opts.MaxAgentDepth > inv.AgentDepth {
				return BatchInvocation{}, errors.New("agent depth cannot be increased")
			}
			inv.AgentDepth = opts.MaxAgentDepth
			inv.AgentDepthSet = true
		} else if !inv.AgentDepthSet {
			inv.AgentDepth = DefaultAgentDepth
			inv.AgentDepthSet = true
		}
		if inv.Policy.DiskBindingID == "" && tools.IsCustomDiskProvider(opts.DiskProvider) {
			if opts.DiskBindingID == "" {
				return BatchInvocation{}, fmt.Errorf("%w: a custom disk provider must carry its binding handle before the call options are shared", ErrDiskProviderUnavailable)
			}
			inv.Policy.DiskBindingID = opts.DiskBindingID
		}
		inv.Policy.DiskProvider = inv.Policy.DiskBindingID != ""
	}
	inv.Policy.FolderScope = folderScopeSpecFrom(ctx)
	inv.Policy.RunAllowlist = runAllowlistSpecFrom(ctx)
	// The calling session's own answer route: absent marker = a
	// top-level session whose operator/UI/orchestrator surface is the
	// established route; present marker = a batch incarnation
	// inheriting its durable payload value. A no-route caller therefore
	// mints only no-route agent leaves.
	inv.QuestionRoute = true
	if route, ok := batchmeta.BatchQuestionRouteFrom(ctx); ok {
		inv.QuestionRoute = route
	}
	// A template-pinned DiskBindingID propagates verbatim: nested batches
	// and Add inherit the binding, never re-resolving to another provider.
	return inv, nil
}

func newBatchModelTools(c batchModelControl, inv BatchInvocation, reg *toolwrap.PolicyLeafRegistry) []fantasy.AgentTool {
	return modelcontrol.NewTools(c, reg, func(ctx context.Context, call fantasy.ToolCall) (BatchInvocation, string, error) {
		bound, err := modelInvocationAtCall(ctx, inv, call)
		return bound, bound.SessionID, err
	}, inv.WorkerStopScope)
}

func modelBatchSpec(raw modelcontrol.Spec, inv BatchInvocation, reg *toolwrap.PolicyLeafRegistry) (jobbatch.Spec, error) {
	return buildModelBatchSpec(raw, inv, reg, nil, false)
}

func modelBatchSpecForAdmission(raw modelcontrol.Spec, inv BatchInvocation, reg *toolwrap.PolicyLeafRegistry, resolver batchinst.MCPCapabilityResolver) (jobbatch.Spec, error) {
	return buildModelBatchSpec(raw, inv, reg, resolver, true)
}

func buildModelBatchSpec(raw modelcontrol.Spec, inv BatchInvocation, reg *toolwrap.PolicyLeafRegistry, resolver batchinst.MCPCapabilityResolver, admission bool) (jobbatch.Spec, error) {
	depth := inv.AgentDepth
	if !inv.AgentDepthSet {
		depth = DefaultAgentDepth
	}
	return modelcontrol.BuildSpec(raw, depth, modelcontrol.SpecDeps{
		HasRegistry: reg != nil, MaxDepth: batchcore.DefaultMaxDepth, MaxNodes: batchcore.DefaultMaxNodes,
		Measure: measureModelBatchSpecs,
		BuildLeaf: func(it modelcontrol.Item, path string, leafCap int) (*jobbatch.TaskSpec, error) {
			return buildModelBatchLeaf(it, path, leafCap, inv, reg, resolver, admission)
		},
	})
}

func measureModelBatchSpecs(specs []jobbatch.Spec) (int, int, error) {
	depth, nodes, _, err := batchinst.SpecNodes(specs, batchAdmissionTool)
	return depth, nodes, err
}

func batchModelSpecNodes(items []modelcontrol.Item, inv BatchInvocation, reg *toolwrap.PolicyLeafRegistry, resolver batchinst.MCPCapabilityResolver) ([]jobbatch.Spec, error) {
	return modelcontrol.BuildAddNodes(items, inv.AgentDepth, inv.CallID, func(raw modelcontrol.Spec, depth int) (jobbatch.Spec, error) {
		wrapped := inv
		wrapped.AgentDepth = depth
		return modelBatchSpecForAdmission(raw, wrapped, reg, resolver)
	}, rewriteModelBatchLeaf)
}

// Keep the executor's full payload encoding so retry hashes stay byte-identical.
func rewriteModelBatchLeaf(task *jobbatch.TaskSpec, callID string, maxDepth *int) error {
	var payload batchLeafPayload
	if err := json.Unmarshal(task.Payload, &payload); err != nil {
		return err
	}
	if maxDepth != nil && (payload.Tool == modelkit.AgentToolName || payload.Tool == tools.AgenticFetchToolName) &&
		(payload.AgentDepth == nil || *payload.AgentDepth > *maxDepth) {
		return errors.New("batch_add agent leaf exceeds trusted depth")
	}
	payload.ToolCallID = callID
	raw, err := json.Marshal(payload)
	if err == nil {
		task.Payload = raw
	}
	return err
}

func buildModelBatchLeaf(it modelcontrol.Item, callPath string, leafCap int, inv BatchInvocation, reg *toolwrap.PolicyLeafRegistry, resolver batchinst.MCPCapabilityResolver, admission bool) (*jobbatch.TaskSpec, error) {
	if batchControlTarget(it.Tool) {
		return nil, fmt.Errorf("control-plane tool %q cannot be a batch leaf", it.Tool)
	}
	leaf, e := reg.ResolveForContext(toolwrap.WithRoleToolContract(context.Background(), inv.Policy.RoleContract), it.Tool)
	if e != nil || leaf == nil {
		return nil, fmt.Errorf("tool %q unavailable in calling pinned toolset", it.Tool)
	}
	input, e := batchCanonicalInput(string(it.Input))
	if e != nil {
		return nil, fmt.Errorf("tool %q input: %w", it.Tool, e)
	}
	var selectedRoleContract *session.RoleContract
	if it.Tool == modelkit.AgentToolName {
		if err := validateAgentRoleInput(input); err != nil {
			return nil, err
		}
		var selected struct {
			Role RequestedModelRole `json:"role"`
		}
		if err := json.Unmarshal(input, &selected); err != nil {
			return nil, err
		}
		if selected.Role != "" && !selected.Role.Builtin() {
			cfg, cfgErr := configForBatchInvocation(inv)
			if cfgErr != nil {
				return nil, cfgErr
			}
			selectedRoleContract, e = ResolveRoleContract(cfg, string(selected.Role), inv.Policy.RoleContract)
			if e != nil {
				return nil, e
			}
		}
	}
	// Normalize the leaf's own tool-input timeout intent once, at
	// ingress, exactly like the direct path: a terminate intent feeds
	// the SAME timeout variable the explicit string form fills, a
	// wake_only intent rides durably in the payload.
	intent, e := batchinst.ParseTimeoutParam(it.Tool, string(input))
	if e != nil {
		return nil, e
	}
	if it.Timeout != "" && intent != nil {
		// An item deadline and a nested tool-input timeout are two
		// unresolvable authorities on one leaf: refuse rather than
		// silently prefer one.
		return nil, errors.New("item timeout and the leaf tool input's timeout are ambiguous; provide at most one")
	}
	leafPayload := batchLeafPayload{Tool: it.Tool, ToolCallID: fmt.Sprintf("%s-item-%s", inv.CallID, callPath), SessionID: inv.SessionID, Input: input, RegistryID: inv.RegistryID, Policy: &inv.Policy, QuestionRoute: inv.QuestionRoute, SelectedRoleContract: cloneRoleContractForCall(selectedRoleContract)}
	if it.Tool == modelkit.AgentToolName || it.Tool == tools.AgenticFetchToolName {
		leafPayload.AgentDepth = &leafCap
	}
	timeout := time.Duration(0)
	if it.Timeout != "" {
		timeout, e = time.ParseDuration(it.Timeout)
		if e != nil || timeout <= 0 {
			return nil, errors.New("timeout must be a positive duration")
		}
	} else if intent != nil {
		if intent.Kind == batchinst.TimeoutTerminateAndWake {
			timeout = intent.Duration
		} else {
			leafPayload.Timeout = &batchLeafTimeoutSpec{
				Kind:    batchinst.TimeoutWakeOnly,
				Seconds: intent.Seconds,
			}
		}
	}
	payload, e := json.Marshal(leafPayload)
	if e != nil {
		return nil, e
	}
	kind := batchLeafKind(it.Tool)
	group := ""
	if kind == batchdispatch.KindMCP {
		if resolver != nil {
			mcp, ok := resolver(kind, it.Tool)
			if !ok {
				return nil, fmt.Errorf("%w: %q", batchinst.ErrBatchMCPCapabilityUnknown, it.Tool)
			}
			group, _, e = batchinst.ClassifyLeaf(kind, it.Tool, mcp, batchAdmissionPolicy())
			if e != nil {
				return nil, e
			}
		} else if admission {
			return nil, fmt.Errorf("%w: %q", batchinst.ErrBatchMCPCapabilityUnknown, it.Tool)
		}
	} else {
		group, _, e = batchinst.ClassifyLeaf(kind, it.Tool, batchinst.MCPCapability{}, batchAdmissionPolicy())
		if e != nil {
			return nil, e
		}
	}
	return &jobbatch.TaskSpec{Kind: kind, Group: group, Payload: payload, Timeout: timeout}, nil
}

// Batch group names. The set is closed; "" is the explicit default group.
// The batch group/profile model moved to batchinst (batch_profile.go,
// 2026-11-30 lane agentbatch); these root aliases keep the anchored root
// callers and tests identical.
const (
	batchGroupIO          = batchinst.BatchGroupIO
	batchGroupCLIDriver   = batchinst.BatchGroupCLIDriver
	batchGroupAgentDriver = batchinst.BatchGroupAgentDriver
	batchGroupDefault     = batchinst.BatchGroupDefault
)

// batchGroupRankOf is the read-only rank lookup replacing the former
// root rank map (batchinst owns the table unexported; 2026-11-30 review
// correction: no exported mutable map).
func batchGroupRankOf(group string) int {
	rank, _ := batchinst.BatchGroupRank(group)
	return rank
}

var (
	errBatchCapInvalid       = batchinst.ErrBatchCapInvalid
	errBatchGlobalTooSmall   = batchinst.ErrBatchGlobalTooSmall
	errBatchMissingGroup     = batchinst.ErrBatchMissingGroup
	errBatchUnknownGroupName = batchinst.ErrBatchUnknownGroupName
	errBatchRankConflict     = batchinst.ErrBatchRankConflict
)

type BatchProfileCaps = batchinst.BatchProfileCaps

type BatchProfile = batchinst.BatchProfile

func validateBatchRanks(ranks map[string]int) error { return batchinst.ValidateBatchRanks(ranks) }

func NewBatchProfile(caps BatchProfileCaps) (*BatchProfile, error) {
	return batchinst.NewBatchProfile(caps)
}

func NewBatchProfileFromMap(groups map[string]int, global int) (*BatchProfile, error) {
	return batchinst.NewBatchProfileFromMap(groups, global)
}

func NewBatchProfileDefault() (*BatchProfile, error) { return batchinst.NewBatchProfileDefault() }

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
