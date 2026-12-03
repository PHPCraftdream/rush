package agent

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"time"

	"charm.land/fantasy"
	"github.com/PHPCraftdream/rush/internal/agent/prompt"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/batch/batchexec/childagent"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/batch/batchinst/installwire"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/bground"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/contract/agentcall"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/exec/turnstep"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/interrupt"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/policy/callbeat"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/policy/toolwrap"
	"github.com/PHPCraftdream/rush/internal/agent/safety/permission"
	"github.com/PHPCraftdream/rush/internal/agent/tools"
	"github.com/PHPCraftdream/rush/internal/session/heartbeat"
	coresession "github.com/PHPCraftdream/rush/internal/session/service"
	"github.com/PHPCraftdream/rush/internal/store/message"
	"github.com/google/uuid"
)

type privateFetchIngressKey struct{}

// privateFetchIngressTool is the root compatibility alias over the moved
// private fetch ingress shell
// (internal/agent/runtime/policy/toolwrap/ingress.go); the ingress
// assertions keep compiling until their files move.
type privateFetchIngressTool = toolwrap.PrivateFetchIngressTool

// newPrivateFetchIngressShell arms one private tool through the moved
// shell: the root-owned pinned registry and the pre-built childagent.PinnedInvoke
// pass through the shell's Registry/Invoke fields — no package-agent
// identifiers cross into toolwrap.
func newPrivateFetchIngressShell(tool fantasy.AgentTool, leaves *toolwrap.PolicyLeafRegistry, invoke childagent.PinnedInvoke) *toolwrap.PrivateFetchIngressTool {
	return &toolwrap.PrivateFetchIngressTool{
		AgentTool: tool,
		Registry:  leaves,
		Invoke: func(ctx context.Context, leaf fantasy.AgentTool, call fantasy.ToolCall) (fantasy.ToolResponse, error) {
			return invoke(ctx, leaf, call)
		},
	}
}

func withPrivateFetchIngress(ctx context.Context, invoke childagent.PinnedInvoke) context.Context {
	return context.WithValue(ctx, privateFetchIngressKey{}, invoke)
}

// buildPrivateFetchTools builds the delegated sub-agent's private toolset.
// R12-H2a round 2: the CALLER owns the build-resource scope and passes it
// explicitly — this function reads nothing from ctx for scoping and has NO
// fallback. A nil scope with an armed ingress fails closed through
// armPrivateFetchIngress.
func buildPrivateFetchTools(ctx context.Context, list []fantasy.AgentTool, authorizer permission.RestrictedRunAuthorizer, scope *buildResourceScope) toolwrap.PolicyToolBuild {
	built := toolwrap.NewPolicyToolBuildForContext(ctx, toolwrap.DecoratePolicyTools(list, authorizer, nil, true))
	// R11F (M3) flag-on: resolve the ONE authority (explicit ctx binding
	// only — the process-global fallback is eliminated, R12-H2 §1.3), pin
	// this build's leaves under a fresh identity and re-arm every private
	// tool through the R7d childagent.PinnedInvoke. No binding leaves the legacy
	// in-process tools.
	ingress := privateFetchIngressFor(ctx)
	if ingress != nil {
		return armPrivateFetchIngress(ctx, built, ingress, scope)
	}
	invoke, _ := ctx.Value(privateFetchIngressKey{}).(childagent.PinnedInvoke)
	if invoke == nil {
		return built
	}
	ingressList := make([]fantasy.AgentTool, len(built.Tools))
	for i, tool := range built.Tools {
		ingressList[i] = newPrivateFetchIngressShell(tool, built.Leaves, invoke)
	}
	built.Tools = ingressList
	return built
}

// privateFetchIngressFor resolves the batch ingress for the private fetch
// build: ONLY an explicitly bound value. R12-H2 §1.3: the provider-bound
// process-global fallback is eliminated — delegation/private-fetch
// resolution never touches processCoordinatorBatchBinding.
func privateFetchIngressFor(ctx context.Context) BatchWorkIngress {
	ingress, _ := ctx.Value(privateFetchIngressKey{}).(BatchWorkIngress)
	return ingress
}

// armPrivateFetchIngress pins the build's leaf registry and wraps every
// private tool so its Run enters the ONE authority. A pin failure fails
// closed: the tools refuse rather than fall back to the old path.
// R11F round-2 (P1-5c): the invocation Policy template carries the pinned
// RegistryID/RestrictedToolset identity; see batchArmingPolicyNote (batch_
// install_policy.go) for the documented contract on FolderScope/RunAllowlist/
// CustomDisk at this arming point.
// R12-H2 §1.2: the pin takes a Construction owner released in the call's
// build-resource scope; a missing manager or scope fails closed.
func armPrivateFetchIngress(ctx context.Context, built toolwrap.PolicyToolBuild, ingress BatchWorkIngress, scope *buildResourceScope) toolwrap.PolicyToolBuild {
	registryID, err := ingress.PinLeafRegistry(built.Leaves)
	if err == nil {
		// Record the pinned identity on the build so owners of the build can
		// observe the CONSTRUCTION they pin (the capability manager deletes
		// the identity index entry when its last owner goes).
		built.RegistryID = registryID
		var caps *diskCapabilityManager
		if bw, ok := ingress.(*batchWorkIngress); ok {
			caps = bw.caps
		}
		switch {
		case caps == nil:
			err = ErrDiskProviderUnavailable
		case scope == nil:
			err = errors.New("agentic fetch: no build-resource scope in the trusted call state")
		default:
			constructionKey := diskOwnerKey{kind: diskOwnerConstruction, instance: uuid.NewString(), registryID: registryID}
			if err = caps.acquireConstruction("", registryID, constructionKey.instance); err == nil {
				scope.Register(func() { caps.release(constructionKey) })
			}
		}
	}
	if err != nil {
		for i, tool := range built.Tools {
			built.Tools[i] = errBatchIngressTool{AgentTool: tool, err: err}
		}
		return built
	}
	tpl := BatchInvocation{
		RegistryID: registryID,
		Origin:     "agentic_fetch",
		// R12-H2a (P1-3): the restricted toolset is the REAL toolset
		// fingerprint of the pinned build (the executor's hasToolset checks
		// the comma-joined leaf names), not the registry ID — a
		// provider-backed private payload must pass hasToolset at the
		// executor without bypassing it.
		Policy: batchLeafPolicyContext{RegistryID: registryID, RestrictedToolset: installwire.ToolsetFingerprint(built.Tools), RoleContract: agentcall.CloneRoleContractForCall(toolwrap.RoleContractForToolBuild(ctx, built.Tools))},
	}
	invoke := batchPinnedInvoke(ingress, tpl)
	ingressList := make([]fantasy.AgentTool, len(built.Tools))
	for i, tool := range built.Tools {
		ingressList[i] = newPrivateFetchIngressShell(tool, built.Leaves, invoke)
	}
	built.Tools = ingressList
	return built
}

func (c *coordinator) agenticFetchTool(_ context.Context, client *http.Client) (fantasy.AgentTool, error) {
	if client == nil {
		// SSRF-guarded by default: agentic_fetch takes a model-controlled
		// URL (and hands it, plus this same client, to the web_fetch/
		// web_search/sourcegraph tools of the spawned sub-agent), so it
		// carries the same loopback/private/metadata exfiltration risk
		// download/fetch were guarded against — see
		// internal/agent/tools/ssrf_guard.go.
		client = tools.NewSSRFGuardedClient(30*time.Second, false)
	}

	return fantasy.NewParallelAgentTool(
		tools.AgenticFetchToolName,
		toolwrap.AgenticFetchToolDescription(),
		func(ctx context.Context, params tools.AgenticFetchParams, call fantasy.ToolCall) (fantasy.ToolResponse, error) {
			remaining, depthErr := MaxAgentDepthFrom(ctx)
			if depthErr != nil {
				return fantasy.ToolResponse{}, depthErr
			}
			if remaining == 0 {
				return fantasy.NewTextErrorResponse(ErrAgentDepthExceeded.Error()), nil
			}
			childCtx, depthErr := WithAgentDepth(ctx, remaining)
			if depthErr != nil {
				return fantasy.ToolResponse{}, depthErr
			}
			// R12-H2a (P1-3): stamp the coordinator's OWN batch binding's
			// ingress into the sub-agent context so the delegated child run
			// (and the leaf invocation context it derives) resolves private
			// fetch dispatch through the ONE per-App authority instead of the
			// eliminated process-global fallback. No binding, no stamp — the
			// private tools keep their legacy in-process behavior.
			if ingress := coordinatorPrivateFetchIngress(c); ingress != nil {
				childCtx = context.WithValue(childCtx, privateFetchIngressKey{}, ingress)
			}
			validationResult, err := toolwrap.ValidateAgenticFetchParams(childCtx, params)
			if err != nil {
				return fantasy.NewTextErrorResponse(err.Error()), nil
			}

			remaining, depthErr = effectiveParentAgentDepth(childCtx, c.sessions, validationResult.SessionID)
			if depthErr != nil {
				return fantasy.ToolResponse{}, depthErr
			}
			if remaining == 0 {
				return fantasy.NewTextErrorResponse(ErrAgentDepthExceeded.Error()), nil
			}
			childCtx, depthErr = WithAgentDepth(childCtx, remaining)
			if depthErr != nil {
				return fantasy.ToolResponse{}, depthErr
			}

			// Determine description based on mode.
			var description string
			if params.URL != "" {
				description = fmt.Sprintf("Fetch and analyze content from URL: %s", params.URL)
			} else {
				description = "Search the web and analyze results"
			}

			p, err := c.permissions.Request(
				ctx,
				permission.CreatePermissionRequest{
					SessionID:   validationResult.SessionID,
					Path:        c.cfg.WorkingDir(),
					ToolCallID:  call.ID,
					ToolName:    tools.AgenticFetchToolName,
					Action:      "fetch",
					Description: description,
					Params:      tools.AgenticFetchPermissionsParams(params),
				},
			)
			if err != nil {
				return fantasy.ToolResponse{}, err
			}
			if !p {
				return tools.NewPermissionDeniedResponse(), nil
			}

			tmpDir, err := os.MkdirTemp(c.cfg.Config().Options.DataDirectory, "rush-fetch-*")
			if err != nil {
				return fantasy.NewTextErrorResponse(fmt.Sprintf("Failed to create temporary directory: %s", err)), nil
			}
			defer os.RemoveAll(tmpDir)

			var fullPrompt string

			if params.URL != "" {
				// URL mode: fetch the URL content first.
				content, err := tools.FetchURLAndConvert(ctx, client, params.URL)
				if err != nil {
					return fantasy.NewTextErrorResponse(fmt.Sprintf("Failed to fetch URL: %s", err)), nil
				}

				hasLargeContent := len(content) > tools.LargeContentThreshold

				if hasLargeContent {
					tempFile, err := os.CreateTemp(tmpDir, "page-*.md")
					if err != nil {
						return fantasy.NewTextErrorResponse(fmt.Sprintf("Failed to create temporary file: %s", err)), nil
					}
					tempFilePath := tempFile.Name()

					if _, err := tempFile.WriteString(content); err != nil {
						tempFile.Close()
						return fantasy.NewTextErrorResponse(fmt.Sprintf("Failed to write content to file: %s", err)), nil
					}
					tempFile.Close()

					fullPrompt = fmt.Sprintf("%s\n\nThe web page from %s has been saved to: %s\n\nUse the view and grep tools to analyze this file and extract the requested information.", params.Prompt, params.URL, tempFilePath)
				} else {
					fullPrompt = fmt.Sprintf("%s\n\nWeb page URL: %s\n\n<webpage_content>\n%s\n</webpage_content>", params.Prompt, params.URL, content)
				}
			} else {
				// Search mode: let the sub-agent search and fetch as needed.
				fullPrompt = fmt.Sprintf("%s\n\nUse the web_search tool to find relevant information. Break down the question into smaller, focused searches if needed. After searching, use web_fetch to get detailed content from the most relevant results.", params.Prompt)
			}

			// Heartbeat attribution: fetch's real call-point role is fast, its
			// model is an explicit per-call build (design pt. 1/3).
			childCtx = callbeat.WithHeartbeat(childCtx, validationResult.SessionID, heartbeat.PurposeFetch, "fast", callbeat.HbSourcePerCall)

			promptOpts := []prompt.Option{
				prompt.WithWorkingDir(tmpDir),
			}

			promptTemplate, err := prompt.NewPrompt("agentic_fetch", string(toolwrap.AgenticFetchPromptTmpl()), promptOpts...)
			if err != nil {
				return fantasy.ToolResponse{}, fmt.Errorf("error creating prompt: %s", err)
			}

			_, fast, err := c.buildAgentModels(ctx, true)
			if err != nil {
				return fantasy.ToolResponse{}, fmt.Errorf("error building models: %s", err)
			}

			// Pinned explicitly: this tool resolves its model just above, and
			// the prompt must come from the same generation.
			systemPrompt, err := promptTemplate.Build(ctx, fast.Model.Provider(), fast.Model.Model(), c.cfg, c.cfg.Config(), false)
			if err != nil {
				return fantasy.ToolResponse{}, fmt.Errorf("error building system prompt: %s", err)
			}

			fastProviderCfg, ok := c.cfg.Config().Providers.Get(fast.ModelCfg.Provider)
			if !ok {
				return fantasy.ToolResponse{}, errors.New("fast model provider not configured")
			}

			webFetchTool := tools.NewWebFetchTool(tmpDir, client)
			webSearchTool := tools.NewWebSearchTool(client)
			// Not wrapped for error logging here: NewSessionAgent wraps
			// whatever it is handed, so this slice is covered by
			// construction rather than by remembering to do it at each
			// site. See logged_tool.go.
			fetchTools := []fantasy.AgentTool{
				webFetchTool,
				webSearchTool,
				tools.NewGlobTool(tmpDir, c.permissions),
				tools.NewGrepTool(tmpDir, c.cfg.Config().Tools.Grep, c.permissions),
				tools.NewSourcegraphTool(client),
				tools.NewViewTool(c.permissions, c.filetracker, nil, tmpDir),
			}

			// R12-H2a round 2: the private build pins its construction in an
			// EXPLICIT scope — the child incarnation's own scope when this
			// runs as a batch agent leaf (the driver stamps one onto the run
			// context), otherwise a handler-local scope closed when the
			// fetch returns (the handler blocks until the delegated child
			// completes). The coordinator's shared scope is no longer a
			// fallback here.
			scope := callBuildScopeFrom(childCtx)
			if scope == nil {
				scope = newBuildResourceScope()
				defer scope.Close()
			}
			fetchBuild := buildPrivateFetchTools(childCtx, fetchTools, toolwrap.RestrictedRunAuthorizer(c.permissions), scope)

			// Sub-agent tools run without hook interception. The top-level
			// `agentic_fetch` call itself is already wrapped from the coder's
			// side; firing hooks again for every inner tool call would run
			// the user's hooks N times per delegated turn.

			agent := NewSessionAgent(SessionAgentOptions{
				SmartModel:           fast, // Use fast model for both (fetch does not need the smart slot)
				FastModel:            fast,
				SystemPromptPrefix:   fastProviderCfg.SystemPromptPrefix,
				SystemPrompt:         systemPrompt,
				DisableAutoSummarize: c.cfg.Config().Options.DisableAutoSummarize,
				IsYolo:               c.permissions.SkipRequests(),
				// IsSubAgent: true — this agent runs via runSubAgent below,
				// so it must be classified as a sub-agent for
				// effectiveToolCleanupGrace() (see agent.go, task #205) to
				// give it NO grace on its own watchdog. Left unset (false)
				// here made this nested delegation invisible to that
				// distinction: it was treated as top-level, so it got the
				// same 90s grace as the actual parent — recreating #200's
				// symmetric-cancel-out bug specifically for the
				// agentic_fetch path. Found by @oh's review.
				IsSubAgent:     true,
				Sessions:       c.sessions,
				Messages:       c.messages,
				Config:         c.cfg,
				Tools:          fetchBuild.Tools,
				RestrictedRuns: toolwrap.RestrictedRunAuthorizer(c.permissions),
			})

			return c.runSubAgent(childCtx, subAgentParams{
				Agent:          agent,
				SessionID:      validationResult.SessionID,
				AgentMessageID: validationResult.AgentMessageID,
				ToolCallID:     call.ID,
				Prompt:         fullPrompt,
				SessionTitle:   "Fetch Analysis",
				SessionSetup: func(sessionID string) {
					c.permissions.AutoApproveSession(sessionID)
				},
			})
		},
	), nil
}

// stepCallClass and its constants alias the leaf classifier's verdict type
// (runtime/exec/turnstep) for the root guard, reaction chain and their tests.
type stepCallClass = turnstep.StepCallClass

const (
	stepCallAct     = turnstep.StepCallAct
	stepCallRead    = turnstep.StepCallRead
	stepCallReread  = turnstep.StepCallReread
	stepCallWait    = turnstep.StepCallWait
	stepCallRefused = turnstep.StepCallRefused
	stepCallNeutral = turnstep.StepCallNeutral
	stepCallNoWrite = turnstep.StepCallNoWrite
)

// readSpan is a half-open line window [start, end); end == math.MaxInt means
// "to the end of the file". Bounds come from the call's own request, so the
// tail past EOF is an acceptable over-estimate.
type readSpan struct{ start, end int }

func toLeafSpan(sp readSpan) turnstep.ReadSpan {
	return turnstep.ReadSpan{Start: sp.start, End: sp.end}
}

func fromLeafSpan(sp turnstep.ReadSpan) readSpan { return readSpan{start: sp.Start, end: sp.End} }

// readCoverage maps a cleaned file path to the line windows already read in
// this turn. A nil map means "coverage is not tracked at all", which makes
// every windowed read a fresh read.
type readCoverage map[string][]readSpan

// covered reports whether sp lies entirely inside the union of the windows
// recorded for path.
func (c readCoverage) covered(path string, sp readSpan) bool {
	if sp.end <= sp.start {
		return true // an empty window reads nothing
	}
	reach := sp.start
	for _, s := range mergeSpans(c[filepath.Clean(path)]) {
		if s.end <= reach {
			continue
		}
		if s.start > reach {
			return false // a gap opens before sp.end
		}
		reach = s.end
		if reach >= sp.end {
			return true
		}
	}
	return false
}

// add records sp for path, keeping that path's windows sorted and merged.
func (c readCoverage) add(path string, sp readSpan) {
	if c == nil || sp.end <= sp.start {
		return
	}
	key := filepath.Clean(path)
	c[key] = mergeSpans(append(c[key], sp))
}

// clear drops every recorded window (an act, a message insert or a trim all
// mean "the file may have changed").
func (c readCoverage) clear() {
	for key := range c {
		delete(c, key)
	}
}

// snapshot deep-copies the coverage for a concurrent reader (a tool wrapper).
func (c readCoverage) snapshot() readCoverage {
	out := make(readCoverage, len(c))
	for key, spans := range c {
		out[key] = append(make([]readSpan, 0, len(spans)), spans...)
	}
	return out
}

// mergeSpans sorts windows by start and merges overlapping or touching ones in
// a single pass. Files are small, so a copy plus sort beats an interval tree.
func mergeSpans(spans []readSpan) []readSpan {
	if len(spans) < 2 {
		return spans
	}
	out := append(make([]readSpan, 0, len(spans)), spans...)
	sort.Slice(out, func(i, j int) bool {
		if out[i].start != out[j].start {
			return out[i].start < out[j].start
		}
		return out[i].end < out[j].end
	})
	merged := out[:1]
	for _, s := range out[1:] {
		last := &merged[len(merged)-1]
		if s.start <= last.end {
			if s.end > last.end {
				last.end = s.end
			}
			continue
		}
		merged = append(merged, s)
	}
	return merged
}

func isWaitOnlyCall(call fantasy.ToolCallContent) bool {
	return turnstep.IsWaitOnlyCall(call)
}

// namedSpan is one read window of one file, taken from a call's own input.
type namedSpan struct {
	path string
	span readSpan
}

// readSpans extracts the line windows a view/fs_read call asked for, one per
// item for fs_read's batch form. Any other tool, an unparsable input, or a
// fs_read item the real tool itself would reject yields no window for it --
// the guard does not punish input it cannot read. The parse itself lives in
// the leaf package (turnstep.ReadSpans).
func readSpans(call fantasy.ToolCallContent) []namedSpan {
	leaf := turnstep.ReadSpans(call)
	out := make([]namedSpan, 0, len(leaf))
	for _, named := range leaf {
		out = append(out, namedSpan{path: named.Path, span: fromLeafSpan(named.Span)})
	}
	return out
}

func asyncCapRefused(result fantasy.ToolResultContent) bool {
	return turnstep.AsyncCapRefused(result)
}

// stepClassifyCtx carries the turn-scoped state a classification may consult.
// A zero ctx (nil seen) is the #1113 configuration: reread detection is off
// and every windowed read counts as a fresh read.
type stepClassifyCtx struct {
	seen readCoverage // nil: reread detection impossible; view/fs_read classify as read
}

// seam hands the coverage and the restricted-action table to the leaf
// classifier through its use-point seams; the coverage callback runs at the
// classifier's original readSpans parse site and reads an untracked map
// (nil seen) as fresh windows.
func (cx stepClassifyCtx) seam() turnstep.StepClassifyCtx {
	return turnstep.StepClassifyCtx{
		RestrictedAction: func(toolName string) string { action, _ := toolwrap.RestrictedToolAction(toolName); return action },
		CoveredWindows: func(call fantasy.ToolCallContent) (int, bool) {
			spans := turnstep.ReadSpans(call)
			if len(spans) == 0 {
				return 0, false
			}
			for _, named := range spans {
				if cx.seen == nil || !cx.seen.covered(named.Path, fromLeafSpan(named.Span)) {
					return len(spans), false
				}
			}
			return len(spans), true
		},
	}
}

// classifyStepCall delegates the verdict to the leaf classifier
// (runtime/exec/turnstep.ClassifyStepCall) against this root ctx's seams.
func classifyStepCall(call fantasy.ToolCallContent, result fantasy.ToolResultContent, cx stepClassifyCtx) stepCallClass {
	return turnstep.ClassifyStepCall(call, result, cx.seam())
}

// Sub-agent delegation, skill discovery, and the subagentsComponent host
// port. The component bodies and their three cohesive child-owned ports
// (SubDispatchPort/SubModelPort/SubPolicyPort) live in
// internal/agent/runtime/bground (subagentrun.go, subagents.go); the
// declarations below — the root subAgentParams alias and the
// child-role-contract loader (delegation_role.go keeps the root-facing
// name), plus one coordinator adapter method — were relocated verbatim out
// of the deleted internal/agent/subagents_component.go into this existing
// file. The thin coordinator delegates and the concrete host adapter's
// exported port methods live in coordinator_tools.go. Driver-registry
// types live in subagent_drivers_component.go.

// subAgentParams aliases the moved child-owned parameter struct: field names
// and types are identical (SessionAgent/RequestedModelRole are agentcall
// aliases), so all root constructors compile unchanged.
type subAgentParams = bground.SubAgentParams

// loadChildRoleContract delegates to the moved body
// (runtime/bground.LoadChildRoleContract), supplying this package's
// ErrAgentRoleUnconfigured sentinel.
func loadChildRoleContract(ctx context.Context, sessions coresession.Service, childID string) (*coresession.RoleContract, error) {
	return bground.LoadChildRoleContract(ctx, sessions, childID, ErrAgentRoleUnconfigured)
}

func (h coordinatorSubAgentHost) knownChildSessionsHint(ctx context.Context, owner string) string {
	return bground.KnownChildSessionsHint(ctx, h.Sessions(), owner)
}

// ---------------------------------------------------------------------------
// Tick and send half of the interrupt extraction (task #114): thin delegates
// and port adapters over *coordinator for the interrupt package's ticker,
// tick handling and send paths (Tree/Durable/TickOps/SendOps ports). Pure code
// move from coordinator_interrupt.go — bodies unchanged except for the
// recorded port substitutions (see docs/plans ledger).

// startInterruptTicker delegates to the interrupt package's ticker loop
// over the coordinator's Tick port.
func (c *coordinator) startInterruptTicker(ctx context.Context, sessionID string) <-chan struct{} {
	return interrupt.StartTicker(c, c, c, ctx, sessionID)
}

func (c *coordinator) handleInterruptTick(ctx context.Context, sessionID string) (bool, error) {
	return interrupt.HandleTick(c, c, c, ctx, sessionID)
}

func (c *coordinator) handleInterruptTickObserved(ctx context.Context, sessionID string, observeDelivery func(string), beforeDelivery func() error) (bool, error) {
	return interrupt.HandleTickObserved(c, c, c, ctx, sessionID, observeDelivery, beforeDelivery)
}

// InterruptAndSend delegates to the interrupt package's send path over the
// coordinator's Tree + Durable + SendOps ports.
func (c *coordinator) InterruptAndSend(ctx context.Context, sessionID, prompt string, smart, fast *ModelOverride, attachments ...message.Attachment) error {
	return interrupt.InterruptAndSend(c, c, c, ctx, sessionID, prompt, smart, fast, attachments...)
}

// startDetachedRun delegates to interrupt.StartDetachedRun over the
// coordinator's Durable + SendOps ports. Retained as a coordinator method
// only because the existing root tests call it directly (release_gate_queue_pump_test.go,
// p0_2_cross_process_test.go, interrupt_generation_test.go,
// holder_abandonment_test.go, batch_question_durable_test.go,
// agent_ownership_disk_provider_test.go); classification and behavior live
// entirely in the interrupt package.
func (c *coordinator) startDetachedRun(ctx context.Context, call SessionAgentCall) error {
	return interrupt.StartDetachedRun(c, c, ctx, call)
}

// interruptTickStopsFor delegates to the interrupt package's exported
// TickStopsFor classification (wrap/errors.Is semantics unchanged) over the
// host's exact sentinels: ErrDiskProviderNotDurable (= diskport's sentinel)
// and the host's ErrDiskProviderUnavailable. Retained as a package-level
// helper because the root tests call it directly (drain_epoch_test.go).
func interruptTickStopsFor(err error) bool {
	return interrupt.TickStopsFor(diskSentinelHost{}, err)
}

// diskSentinelHost satisfies interrupt.Durable for interruptTickStopsFor's
// classification-only delegate: it exposes the host's exact sentinels and
// nothing else.
type diskSentinelHost struct{}

func (diskSentinelHost) DiskUnavailable() error { return ErrDiskProviderUnavailable }

// Sessions adapts c.sessions onto interrupt.TickOps/SendOps.
func (c *coordinator) Sessions() coresession.Service { return c.sessions }

// Messages adapts c.messages onto interrupt.TickOps.
func (c *coordinator) Messages() message.Service { return c.messages }

// ReadyWait adapts c.readyWg.Wait onto interrupt.SendOps.
func (c *coordinator) ReadyWait() error { return c.readyWg.Wait() }

// InjectTick adapts the interruptInjectTick var onto interrupt.TickOps; read
// once at ticker start, matching the pre-move read site.
func (c *coordinator) InjectTick() time.Duration { return interruptInjectTick }

// TickTimeout adapts interruptTickOperationTimeout onto interrupt.TickOps.
func (c *coordinator) TickTimeout() time.Duration { return interruptTickOperationTimeout }

// OwnDeferredCallScope adapts ownDeferredCallScope onto interrupt.TickOps/SendOps;
// the *buildResourceScope close is surfaced as a plain func.
func (c *coordinator) OwnDeferredCallScope(ctx context.Context) (context.Context, func(), bool) {
	ownedCtx, scope := ownDeferredCallScope(ctx)
	if scope == nil {
		return ctx, nil, false
	}
	return ownedCtx, scope.Close, true
}

// PrepareIdleContinuation folds the tick idle branch's resolveSessionModels
// + buildCall + PrepareContinuation + prep.applyTo (the unexported
// resolvedOverrides/preparedContinuation types cannot cross the port); the
// resolve-error label keeps the tick's exact historical text.
func (c *coordinator) PrepareIdleContinuation(ctx context.Context, sessionID, prompt string) (SessionAgentCall, func(), error) {
	resolved, resolveErr := c.resolveSessionModels(ctx, sessionID)
	if resolveErr != nil {
		return SessionAgentCall{}, nil, fmt.Errorf("failed to resolve session models for interrupt tick: %w", resolveErr)
	}
	call, buildErr := c.buildCall(ctx, sessionID, prompt, resolved, nil)
	if buildErr != nil {
		return SessionAgentCall{}, nil, buildErr
	}
	prep, prepErr := c.PrepareContinuation(ctx, sessionID, nil)
	if prepErr != nil {
		return SessionAgentCall{}, nil, prepErr
	}
	prep.applyTo(&call)
	// PrepareContinuation returns a nil preparation for a session without an
	// execution fence (the ordinary idle case); applyTo is nil-safe, the field is not.
	var release func()
	if prep != nil {
		release = prep.release
	}
	return call, release, nil
}

// RestorePendingInjectRow adapts restorePendingInjectRow onto interrupt.TickOps.
func (c *coordinator) RestorePendingInjectRow(ctx context.Context, pi *coresession.PendingInject) error {
	return c.restorePendingInjectRow(ctx, pi)
}

// ReconcileInterruptInjectEnqueue adapts reconcileInterruptInjectEnqueue onto
// interrupt.TickOps.
func (c *coordinator) ReconcileInterruptInjectEnqueue(ctx context.Context, pi coresession.PendingInject, idempotencyKey string) error {
	return c.reconcileInterruptInjectEnqueue(ctx, pi, idempotencyKey)
}

// HoldDurableContinuationOwner adapts holdDurableContinuationOwner(c.diskCaps)
// onto interrupt.Durable.
func (c *coordinator) HoldDurableContinuationOwner(bindingID, rowKey string) (func(), bool) {
	return holdDurableContinuationOwner(c.diskCaps, bindingID, rowKey)
}

// ReleaseDurableContinuationOwner adapts releaseDurableContinuationOwner
// onto interrupt.Durable.
func (c *coordinator) ReleaseDurableContinuationOwner(bindingID, rowKey string) {
	releaseDurableContinuationOwner(c.diskCaps, bindingID, rowKey)
}

// RecreatePendingInjectRow adapts recreatePendingInjectRow onto
// interrupt.Durable.
func (c *coordinator) RecreatePendingInjectRow(ctx context.Context, call SessionAgentCall) error {
	return c.recreatePendingInjectRow(ctx, call)
}

// FinalizationOnCancel adapts finalizationOnCancel onto interrupt.Durable.
func (c *coordinator) FinalizationOnCancel(sessionID string) { c.finalizationOnCancel(sessionID) }

// DiskUnavailable adapts ErrDiskProviderUnavailable (agent-owned sentinel)
// onto interrupt.Durable.
func (c *coordinator) DiskUnavailable() error { return ErrDiskProviderUnavailable }

// BuildInterruptCall folds InterruptAndSend's applyModelOverrides /
// resolveSessionModels + buildCall prefix (the unexported resolvedOverrides
// type cannot cross the port); the caller-supplied label keeps each entry
// point's exact historical resolve-error text.
func (c *coordinator) BuildInterruptCall(ctx context.Context, sessionID, prompt string, smart, fast *ModelOverride, attachments []message.Attachment, resolveErrLabel string) (SessionAgentCall, error) {
	var pinned *resolvedOverrides
	if smart != nil || fast != nil {
		resolved, applyErr := c.applyModelOverrides(ctx, sessionID, smart, fast)
		if applyErr != nil {
			return SessionAgentCall{}, applyErr
		}
		pinned = resolved
	} else {
		// No explicit overrides: resolve from session DB or config defaults.
		// This ensures that an interrupt respects the session's persisted model
		// override (if any) rather than falling back to the shared/global model.
		resolved, resolveErr := c.resolveSessionModels(ctx, sessionID)
		if resolveErr != nil {
			return SessionAgentCall{}, fmt.Errorf("%s %w", resolveErrLabel, resolveErr)
		}
		pinned = resolved
	}
	return c.buildCall(ctx, sessionID, prompt, pinned, attachments)
}
