package agentcall

import (
	"errors"
	"fmt"

	"github.com/PHPCraftdream/rush/internal/agent/safety/permission"
	"github.com/PHPCraftdream/rush/internal/agent/tools"
	"github.com/PHPCraftdream/rush/internal/config"
	session "github.com/PHPCraftdream/rush/internal/session/service"
)

// toSessionModelCfg converts config.SelectedModel to session.ModelCfg.
// This is needed because session.ModelCfg is a mirror of config.SelectedModel
// without importing the config package (to avoid import cycles).
func toSessionModelCfg(cfg config.SelectedModel) session.ModelCfg {
	return session.ModelCfg{
		Model:            cfg.Model,
		Provider:         cfg.Provider,
		ReasoningEffort:  cfg.ReasoningEffort,
		Think:            cfg.Think,
		MaxTokens:        cfg.MaxTokens,
		Temperature:      cfg.Temperature,
		TopP:             cfg.TopP,
		TopK:             cfg.TopK,
		FrequencyPenalty: cfg.FrequencyPenalty,
		PresencePenalty:  cfg.PresencePenalty,
		ProviderOptions:  cfg.ProviderOptions,
	}
}

// fromSessionModelCfg converts session.ModelCfg to config.SelectedModel.
// This is the inverse of toSessionModelCfg.
func fromSessionModelCfg(cfg session.ModelCfg) config.SelectedModel {
	return config.SelectedModel{
		Model:            cfg.Model,
		Provider:         cfg.Provider,
		ReasoningEffort:  cfg.ReasoningEffort,
		Think:            cfg.Think,
		MaxTokens:        cfg.MaxTokens,
		Temperature:      cfg.Temperature,
		TopP:             cfg.TopP,
		TopK:             cfg.TopK,
		FrequencyPenalty: cfg.FrequencyPenalty,
		PresencePenalty:  cfg.PresencePenalty,
		ProviderOptions:  cfg.ProviderOptions,
	}
}

func toSessionModelSlotUpdate(update *session.ModelSlotUpdate) *session.ModelSlotUpdate {
	if update == nil {
		return nil
	}
	copy := *update
	return &copy
}

// toSessionRunAllowlistSpec converts permission.RunAllowlistSpec to its
// session.SessionAgentCallData mirror type (session.RunAllowlistSpec). See
// that type's doc for why the mirror exists.
func toSessionRunAllowlistSpec(spec *permission.RunAllowlistSpec) *session.RunAllowlistSpec {
	if spec == nil {
		return nil
	}
	return &session.RunAllowlistSpec{
		Restrict:   spec.Restrict,
		AllowTools: spec.AllowTools,
		AllowBash:  spec.AllowBash,
	}
}

// fromSessionRunAllowlistSpec is the inverse of toSessionRunAllowlistSpec.
func fromSessionRunAllowlistSpec(spec *session.RunAllowlistSpec) *permission.RunAllowlistSpec {
	if spec == nil {
		return nil
	}
	return &permission.RunAllowlistSpec{
		Restrict:   spec.Restrict,
		AllowTools: spec.AllowTools,
		AllowBash:  spec.AllowBash,
	}
}

// toSessionCallOptionsSpec converts the replay-relevant subset of
// agent.CallOptions to its session.SessionAgentCallData mirror type
// (session.CallOptionsSpec), reading directly off the live CallOptions —
// unlike FolderScopeSpec below, none of these fields need a separate
// pre-compilation form carried through the call's context: they are
// already plain primitives in CallOptions itself. See that type's doc
// for the fields deliberately excluded and why (R5-3).
func toSessionCallOptionsSpec(o *CallOptions) *session.CallOptionsSpec {
	if o == nil {
		return nil
	}
	return &session.CallOptionsSpec{
		Version:                  session.CallOptionsSpecVersion,
		DisableSubAgents:         o.DisableSubAgents,
		ModelRole:                string(o.ModelRole),
		TimeoutOptionsSet:        o.TimeoutOptionsSet,
		TimeoutExtendsOnProgress: o.TimeoutExtendsOnProgress,
		TimeoutHardCap:           o.TimeoutHardCap,
		IdleTimeout:              o.IdleTimeout,
		WebTurnOptIn:             o.WebTurnOptIn,
		MaxAgentDepth:            o.MaxAgentDepth,
		AgentDepthSet:            o.AgentDepthSet,
		RoleContract:             CloneRoleContractForCall(o.RoleContract),
		AutomaticReviewerPass:    o.AutomaticReviewerPass,
	}
}

// ErrCallOptionsSpecVersionUnsupported is returned by
// fromSessionCallOptionsSpec when a persisted CallOptionsSpec's Version
// does not match the current session.CallOptionsSpecVersion (R6-4, P2
// security review round 6). CallOptionsSpecVersion existed as write-only
// metadata before this fix: toSessionCallOptionsSpec always stamped it,
// but nothing on the read side ever looked at it — fromSessionCallOptionsSpec
// reconstructed CallOptions from whatever fields happened to decode
// regardless of version. During a rollback or a mixed-version deployment,
// an older binary could accept a newer durable row, silently drop an
// unknown execution-policy field, and run the replayed turn with weaker
// semantics than the row actually declared. There is exactly one accepted
// version 2. Version 1 remains readable only when the v2-only WebTurnOptIn
// marker is absent (false); a v1 row carrying that marker is inconsistent and
// rejected rather than silently dropping policy. Unsupported versions fail closed.
var ErrCallOptionsSpecVersionUnsupported = errors.New("agent: durable CallOptionsSpec has an unsupported schema version")

// fromSessionCallOptionsSpec is the inverse of toSessionCallOptionsSpec. A
// nil spec (no CallOptionsSpec persisted at all — a legacy pre-R5-3 row,
// or a call that carried no CallOptions) returns (nil, nil), preserving
// the historical "fall back to defaults" behavior for that case; it is
// distinct from a non-nil spec with an unrecognized Version, which fails
// closed instead (see ErrCallOptionsSpecVersionUnsupported).
func fromSessionCallOptionsSpec(spec *session.CallOptionsSpec) (*CallOptions, error) {
	if spec == nil {
		return nil, nil
	}
	if spec.Version != session.CallOptionsSpecVersion &&
		!(spec.Version == 2 && spec.RoleContract == nil) &&
		!(spec.Version == 1 && spec.RoleContract == nil && !spec.WebTurnOptIn) {
		return nil, fmt.Errorf("%w: got %d, want %d (or legacy v1/v2 without RoleContract)",
			ErrCallOptionsSpecVersionUnsupported, spec.Version, session.CallOptionsSpecVersion)
	}
	if spec.RoleContract != nil {
		if spec.Version != session.CallOptionsSpecVersion {
			return nil, fmt.Errorf("%w: RoleContract requires version %d", ErrCallOptionsSpecVersionUnsupported, session.CallOptionsSpecVersion)
		}
		if err := spec.RoleContract.Validate(); err != nil {
			return nil, fmt.Errorf("%w: invalid RoleContract: %v", ErrCallOptionsSpecVersionUnsupported, err)
		}
	}
	return &CallOptions{
		DisableSubAgents:         spec.DisableSubAgents,
		ModelRole:                config.SelectedModelType(spec.ModelRole),
		TimeoutOptionsSet:        spec.TimeoutOptionsSet,
		TimeoutExtendsOnProgress: spec.TimeoutExtendsOnProgress,
		TimeoutHardCap:           spec.TimeoutHardCap,
		IdleTimeout:              spec.IdleTimeout,
		WebTurnOptIn:             spec.WebTurnOptIn,
		MaxAgentDepth:            spec.MaxAgentDepth,
		AgentDepthSet:            spec.AgentDepthSet,
		RoleContract:             CloneRoleContractForCall(spec.RoleContract),
		AutomaticReviewerPass:    spec.AutomaticReviewerPass,
	}, nil
}

// toSessionFolderScopeSpec converts permission.FolderScopeSpec to its
// session.SessionAgentCallData mirror type (session.FolderScopeSpec).
// Entries and Ops are copied element-wise because Go cannot convert
// between slices of different named string types in one cast. See the
// mirror type's doc for why it exists.
func toSessionFolderScopeSpec(spec *permission.FolderScopeSpec) *session.FolderScopeSpec {
	if spec == nil {
		return nil
	}
	out := &session.FolderScopeSpec{
		WorkingDir:       spec.WorkingDir,
		KeepCommandTools: spec.KeepCommandTools,
	}
	out.Entries = make([]session.FolderScopeEntry, len(spec.Entries))
	for i, entry := range spec.Entries {
		ops := make([]session.FileOp, len(entry.Ops))
		for j, op := range entry.Ops {
			ops[j] = session.FileOp(op)
		}
		out.Entries[i] = session.FolderScopeEntry{Dir: entry.Dir, Ops: ops}
	}
	return out
}

// fromSessionFolderScopeSpec is the inverse of toSessionFolderScopeSpec.
func fromSessionFolderScopeSpec(spec *session.FolderScopeSpec) *permission.FolderScopeSpec {
	if spec == nil {
		return nil
	}
	out := &permission.FolderScopeSpec{
		WorkingDir:       spec.WorkingDir,
		KeepCommandTools: spec.KeepCommandTools,
	}
	out.Entries = make([]permission.FolderScopeEntry, len(spec.Entries))
	for i, entry := range spec.Entries {
		ops := make([]permission.FileOp, len(entry.Ops))
		for j, op := range entry.Ops {
			ops[j] = permission.FileOp(op)
		}
		out.Entries[i] = permission.FolderScopeEntry{Dir: entry.Dir, Ops: ops}
	}
	return out
}

// diskRequirementForCall resolves the requirement envelope a call
// carries into durable serialization (R12-H2b §2.2): the explicitly
// stamped envelope wins, then the trusted call state's stamped options;
// a call whose options carry a minted binding handle but no envelope
// synthesizes one from that trusted state (binding ID plus the
// serializable policy baseline) — never from a non-nil provider alone.
func diskRequirementForCall(call SessionAgentCall) *session.SessionExecutionRequirement {
	if call.DiskRequirement != nil {
		return call.DiskRequirement
	}
	opts := call.CallOptions
	if opts == nil {
		return nil
	}
	if opts.Requirement != nil {
		return opts.Requirement
	}
	if opts.DiskBindingID == "" || !tools.IsCustomDiskProvider(opts.DiskProvider) {
		return nil
	}
	return &session.SessionExecutionRequirement{
		BindingID:        opts.DiskBindingID,
		FolderScopeSpec:  toSessionFolderScopeSpec(call.FolderScopeSpec),
		RunAllowlistSpec: toSessionRunAllowlistSpec(call.RunAllowlistSpec),
		CallPolicy:       toSessionCallOptionsSpec(opts),
	}
}

// ToSessionAgentCallData converts agent.SessionAgentCall to session.SessionAgentCallData
// for durable queue serialization (task #340, ROUND 3 migration).
//
// We only serialize ModelCfg because:
//   - ModelCfg is the per-session pinned snapshot (task #265, P0-1)
//   - ProviderOptions, Temperature, TopP, TopK, FrequencyPenalty, PresencePenalty
//     are pure functions of (Model, ProviderConfig) computed via mergeCallOptions
//     during pump execution ( ROUND 3 design decision).
//   - The live fantasy.LanguageModel and CatwalkCfg in Model are NOT serializable
//     and will be reconstructed by coordinator.RebuildSessionAgentCall.
//
// RunAllowlistSpec round-trips so a pump-driven restart can recompile and re-arm the caller's declared policy (R4-1/R4-2/R4-3).
// FolderScopeSpec round-trips so a pump-driven restart can recompile the call's folder scope (T12).
// CallOptionsSpec round-trips the rest of the call's replay-relevant CallOptions execution policy (DisableSubAgents, ModelRole, timeout-watchdog policy) so a pump-driven restart reconstructs all of it together instead of just the folder scope (R5-3).
// Explicit model-slot persistence requests round-trip so an admitted ExecuteRun retains its session selection after a durable restart.
//
// LogicalCallID is serialized to ensure the stable idempotency key survives
// the durable serialization boundary (P2-1 fix, P0-1 release blocker).
func ToSessionAgentCallData(call SessionAgentCall) session.SessionAgentCallData {
	var smartModel, fastModel *session.ModelCfg
	if call.SmartModel != nil {
		cfg := toSessionModelCfg(call.SmartModel.ModelCfg)
		smartModel = &cfg
	}
	if call.FastModel != nil {
		cfg := toSessionModelCfg(call.FastModel.ModelCfg)
		fastModel = &cfg
	}
	callOptions := call.CallOptions
	if callOptions != nil && call.RoleContract == nil {
		call.RoleContract = CloneRoleContractForCall(callOptions.RoleContract)
	}
	if call.RoleContract != nil && (callOptions == nil || callOptions.RoleContract == nil) {
		callOptions = withRoleContractCopy(callOptions, call.RoleContract)
	}
	return session.SessionAgentCallData{
		SessionID:               call.SessionID,
		LogicalCallID:           call.LogicalCallID,
		Prompt:                  call.Prompt,
		Attachments:             call.Attachments,
		MaxOutputTokens:         call.MaxOutputTokens,
		NonInteractive:          call.NonInteractive,
		RequestedModelRole:      string(call.RequestedModelRole),
		RequestedModelSource:    call.RequestedModelSource,
		FinalizationRequirement: call.FinalizationAuthorities.Requirement(),
		SystemPromptOverride:    call.SystemPromptOverride,
		MaxCost:                 call.MaxCost,
		MaxTokens:               call.MaxTokens,
		ExistingMessageID:       call.ExistingMessageID,
		InjectID:                call.InjectID,
		SmartModel:              smartModel,
		FastModel:               fastModel,
		PersistSmartModel:       toSessionModelSlotUpdate(call.PersistSmartModel),
		PersistFastModel:        toSessionModelSlotUpdate(call.PersistFastModel),
		SystemPromptPrefix:      call.SystemPromptPrefix,
		SystemPrompt:            call.SystemPrompt,
		Origin:                  call.Origin,
		AutoResumed:             call.AutoResumed,
		BackgroundJobNotice:     call.BackgroundJobNotice,
		RunAllowlistSpec:        toSessionRunAllowlistSpec(call.RunAllowlistSpec),
		FolderScopeSpec:         toSessionFolderScopeSpec(call.FolderScopeSpec),
		CallOptionsSpec:         toSessionCallOptionsSpec(callOptions),
		RoleContract:            CloneRoleContractForCall(call.RoleContract),
		// Layer 2 (belt and braces, design doc §7.3): mark the row so a
		// consumer that somehow receives it (a producer added later, or a
		// row written by a different binary version) still fails closed
		// at RebuildSessionAgentCall instead of failing open. Every
		// current producer already refuses to reach this point at all
		// (Layer 1) when this is true.
		HostDiskProvider: CallCarriesDiskProvider(call),
		DiskRequirement:  diskRequirementForCall(call),
	}
}

// FromSessionAgentCallData converts session.SessionAgentCallData back to agent.SessionAgentCall
// for durable queue deserialization (task #340, ROUND 3 migration).
//
// This function only converts the data that was serialized. The full Model
// (with live fantasy.LanguageModel and CatwalkCfg) will be reconstructed by
// coordinator.RebuildSessionAgentCall.
//
// RunAllowlistSpec round-trips so a pump-driven restart can recompile and re-arm the caller's declared policy (R4-1/R4-2/R4-3).
// FolderScopeSpec round-trips so a pump-driven restart can recompile the call's folder scope (T12).
// CallOptionsSpec round-trips into a ready-to-use CallOptions here directly
// (unlike FolderScope, none of its fields need compilation against the
// coordinator's config/disk, so — unlike FolderScopeSpec above, which only
// restores the pre-compilation spec and leaves compiling it to
// coordinator.RebuildSessionAgentCall — this function can fully restore
// CallOptions on its own) (R5-3).
//
// LogicalCallID is restored to ensure the stable idempotency key survives
// the durable serialization boundary (P2-1 fix, P0-1 release blocker).
// An unsupported CallOptionsSpec version is propagated as an error
// wrapping ErrCallOptionsSpecVersionUnsupported rather than silently
// degrading to a nil CallOptions (R13-1, P2 security review round 13):
// nil is reserved for "no CallOptions was ever set" (a legacy row), and
// a version-mismatched row must not masquerade as that legacy case. A
// nil CallOptionsSpec keeps decoding to a nil CallOptions with no error.
func FromSessionAgentCallData(callData session.SessionAgentCallData) (SessionAgentCall, error) {
	if callData.FinalizationRequirement != nil {
		return SessionAgentCall{}, session.ErrAgentFinalizationChanged
	}
	role := RequestedModelRole(callData.RequestedModelRole)
	if role != "" && !role.Valid() {
		return SessionAgentCall{}, ErrAgentRoleInvalid
	}
	opts, err := fromSessionCallOptionsSpec(callData.CallOptionsSpec)
	if err != nil {
		return SessionAgentCall{}, err
	}
	if callData.RoleContract != nil && (callData.CallOptionsSpec == nil || callData.CallOptionsSpec.Version != session.CallOptionsSpecVersion) {
		return SessionAgentCall{}, fmt.Errorf("%w: RoleContract requires version %d", ErrCallOptionsSpecVersionUnsupported, session.CallOptionsSpecVersion)
	}
	contract := CloneRoleContractForCall(callData.RoleContract)
	if contract != nil {
		if err := contract.Validate(); err != nil {
			return SessionAgentCall{}, fmt.Errorf("invalid durable role contract: %w", err)
		}
		if role != "" && contract.Name != string(role) {
			return SessionAgentCall{}, ErrAgentRoleMismatch
		}
		if opts != nil && opts.RoleContract != nil && !opts.RoleContract.Equal(contract) {
			return SessionAgentCall{}, ErrAgentRoleMismatch
		}
	}
	if contract == nil && opts != nil {
		contract = CloneRoleContractForCall(opts.RoleContract)
	}
	if contract == nil && role != "" && !role.Builtin() {
		return SessionAgentCall{}, ErrAgentRoleUnconfigured
	}
	if contract != nil && (opts == nil || opts.RoleContract == nil) {
		opts = withRoleContractCopy(opts, contract)
	}
	return SessionAgentCall{
		SessionID:            callData.SessionID,
		LogicalCallID:        callData.LogicalCallID,
		Prompt:               callData.Prompt,
		Attachments:          callData.Attachments,
		MaxOutputTokens:      callData.MaxOutputTokens,
		NonInteractive:       callData.NonInteractive,
		RequestedModelRole:   RequestedModelRole(callData.RequestedModelRole),
		RequestedModelSource: callData.RequestedModelSource,
		SystemPromptOverride: callData.SystemPromptOverride,
		MaxCost:              callData.MaxCost,
		MaxTokens:            callData.MaxTokens,
		ExistingMessageID:    callData.ExistingMessageID,
		InjectID:             callData.InjectID,
		SystemPromptPrefix:   callData.SystemPromptPrefix,
		SystemPrompt:         callData.SystemPrompt,
		Origin:               callData.Origin,
		AutoResumed:          callData.AutoResumed,
		BackgroundJobNotice:  callData.BackgroundJobNotice,
		PersistSmartModel:    toSessionModelSlotUpdate(callData.PersistSmartModel),
		PersistFastModel:     toSessionModelSlotUpdate(callData.PersistFastModel),
		RunAllowlistSpec:     fromSessionRunAllowlistSpec(callData.RunAllowlistSpec),
		FolderScopeSpec:      fromSessionFolderScopeSpec(callData.FolderScopeSpec),
		CallOptions:          opts,
		RoleContract:         contract,
		DiskRequirement:      callData.DiskRequirement,
		// SmartModel and FastModel are NOT set here — they will be reconstructed
		// by coordinator.RebuildSessionAgentCall.
	}, nil
}

// BuildSessionExecutionRequirement composes the durable requirement
// envelope one admitted provider-backed invocation establishes (R12-H2b
// §2.2): the minted binding identity, the admitting app/host marker, the
// monotonic requirement epoch, and the serializable policy baseline
// (folder-scope spec, restricted-run spec, call policy). The app stores
// it as the session fence at admission; continuations restore or refuse
// against it. An empty binding id or nil opts returns nil — never a fake
// envelope.
func BuildSessionExecutionRequirement(bindingID, owner string, epoch int64, folderScopeSpec *permission.FolderScopeSpec, runAllowlistSpec permission.RunAllowlistSpec, opts *CallOptions) *session.SessionExecutionRequirement {
	if bindingID == "" || opts == nil {
		return nil
	}
	spec := runAllowlistSpec
	return &session.SessionExecutionRequirement{
		BindingID:        bindingID,
		Owner:            owner,
		Epoch:            epoch,
		FolderScopeSpec:  toSessionFolderScopeSpec(folderScopeSpec),
		RunAllowlistSpec: toSessionRunAllowlistSpec(&spec),
		CallPolicy:       toSessionCallOptionsSpec(opts),
	}
}

// CloneRoleContractForCall returns a detached copy of contract (nil-safe). Single
// source; package agent delegates here.
func CloneRoleContractForCall(contract *session.RoleContract) *session.RoleContract {
	if contract == nil {
		return nil
	}
	return contract.Clone()
}

// withRoleContractCopy returns options with a detached contract, preserving the
// call's resource scope and other execution policy.
func withRoleContractCopy(opts *CallOptions, contract *session.RoleContract) *CallOptions {
	if opts == nil {
		opts = &CallOptions{}
	} else {
		copy := *opts
		opts = &copy
	}
	opts.RoleContract = CloneRoleContractForCall(contract)
	return opts
}

// CallCarriesDiskProvider reports whether call's per-call options carry a
// host-supplied filesystem that must never reach the durable run queue.
func CallCarriesDiskProvider(call SessionAgentCall) bool {
	return call.CallOptions != nil && tools.HasDiskProvider(call.CallOptions.DiskProvider)
}

// ToSessionModelCfg is the exported read side of toSessionModelCfg: staying
// package-agent callers delegate here (design §3.1 contract reads).
func ToSessionModelCfg(cfg config.SelectedModel) session.ModelCfg { return toSessionModelCfg(cfg) }

// FromSessionModelCfg is the exported read side of fromSessionModelCfg: staying
// package-agent callers delegate here (design §3.1 contract reads).
func FromSessionModelCfg(cfg session.ModelCfg) config.SelectedModel { return fromSessionModelCfg(cfg) }

// ToSessionModelSlotUpdate is the exported read side of toSessionModelSlotUpdate: staying
// package-agent callers delegate here (design §3.1 contract reads).
func ToSessionModelSlotUpdate(update *session.ModelSlotUpdate) *session.ModelSlotUpdate {
	return toSessionModelSlotUpdate(update)
}

// ToSessionRunAllowlistSpec is the exported read side of toSessionRunAllowlistSpec: staying
// package-agent callers delegate here (design §3.1 contract reads).
func ToSessionRunAllowlistSpec(spec *permission.RunAllowlistSpec) *session.RunAllowlistSpec {
	return toSessionRunAllowlistSpec(spec)
}

// FromSessionRunAllowlistSpec is the exported read side of fromSessionRunAllowlistSpec: staying
// package-agent callers delegate here (design §3.1 contract reads).
func FromSessionRunAllowlistSpec(spec *session.RunAllowlistSpec) *permission.RunAllowlistSpec {
	return fromSessionRunAllowlistSpec(spec)
}

// ToSessionCallOptionsSpec is the exported read side of toSessionCallOptionsSpec: staying
// package-agent callers delegate here (design §3.1 contract reads).
func ToSessionCallOptionsSpec(o *CallOptions) *session.CallOptionsSpec {
	return toSessionCallOptionsSpec(o)
}

// FromSessionCallOptionsSpec is the exported read side of fromSessionCallOptionsSpec: staying
// package-agent callers delegate here (design §3.1 contract reads).
func FromSessionCallOptionsSpec(spec *session.CallOptionsSpec) (*CallOptions, error) {
	return fromSessionCallOptionsSpec(spec)
}

// ToSessionFolderScopeSpec is the exported read side of toSessionFolderScopeSpec: staying
// package-agent callers delegate here (design §3.1 contract reads).
func ToSessionFolderScopeSpec(spec *permission.FolderScopeSpec) *session.FolderScopeSpec {
	return toSessionFolderScopeSpec(spec)
}

// FromSessionFolderScopeSpec is the exported read side of fromSessionFolderScopeSpec: staying
// package-agent callers delegate here (design §3.1 contract reads).
func FromSessionFolderScopeSpec(spec *session.FolderScopeSpec) *permission.FolderScopeSpec {
	return fromSessionFolderScopeSpec(spec)
}

// DiskRequirementForCall is the exported read side of diskRequirementForCall: staying
// package-agent callers delegate here (design §3.1 contract reads).
func DiskRequirementForCall(call SessionAgentCall) *session.SessionExecutionRequirement {
	return diskRequirementForCall(call)
}
