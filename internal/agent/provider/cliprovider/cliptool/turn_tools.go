package cliptool

import (
	"context"
	"encoding/json"
	"slices"
	"strings"

	"charm.land/fantasy"
)

// DelegationToolName is Rush's sub-agent tool, the one tool of a turn the
// bridge serves as the turn holds it.
const DelegationToolName = "agent"

type turnToolsKey struct{}

// WithTurnTools records the tools of the turn, already filtered by the agent's
// AllowedMCP.
func WithTurnTools(ctx context.Context, tools []fantasy.AgentTool) context.Context {
	byName := make(map[string]fantasy.AgentTool, len(tools))
	for _, tool := range tools {
		byName[tool.Info().Name] = tool
	}
	return context.WithValue(ctx, turnToolsKey{}, byName)
}

// TurnAllowsTool reports whether the turn holds the canonical tool. A call made
// outside a turn has no list and allows every tool.
func TurnAllowsTool(ctx context.Context, name string) bool {
	tools, ok := ctx.Value(turnToolsKey{}).(map[string]fantasy.AgentTool)
	return !ok || tools[name] != nil
}

// builtinGrants names, per fixed bridge tool, the turn tools that grant it.
var builtinGrants = map[string][]string{
	"Bash": {"bash"}, "Read": {"view"}, "Write": {"write"}, "Glob": {"glob"}, "Grep": {"grep"},
	"todos": {"todos"}, "web_fetch": {"fetch", "web_fetch"},
}

// TurnServes reports whether the turn grants the bridge tool named wire: an
// API model holding the same tools has that capability. Other names pass.
func TurnServes(ctx context.Context, wire string) bool {
	grants, fixed := builtinGrants[wire]
	return !fixed || slices.ContainsFunc(grants, func(name string) bool { return TurnAllowsTool(ctx, name) })
}

type noDelegationKey struct{}

// ForRequest withholds the turn's delegation tool from a request that does not
// offer it: a title or summary made inside the turn.
func ForRequest(ctx context.Context, offered []fantasy.Tool) context.Context {
	if slices.ContainsFunc(offered, func(tool fantasy.Tool) bool { return tool.GetName() == DelegationToolName }) {
		return ctx
	}
	return context.WithValue(ctx, noDelegationKey{}, true)
}

// TurnDelegation returns a bridge over the turn's own `agent` tool, with the
// hooks, run-allowlist and stop gates an API model's call passes, or nil when
// the turn or the capability ceiling withholds it.
func TurnDelegation(ctx context.Context) ToolBridge {
	tools, _ := ctx.Value(turnToolsKey{}).(map[string]fantasy.AgentTool)
	tool := tools[DelegationToolName]
	if withheld, _ := ctx.Value(noDelegationKey{}).(bool); withheld || tool == nil || !toolPolicyAllows(ctx, DelegationToolName) {
		return nil
	}
	return delegationBridge{tool}
}

type delegationBridge struct{ tool fantasy.AgentTool }

func (b delegationBridge) Tools() []BridgeTool {
	info := b.tool.Info()
	// Parameters holds only the properties; MCP needs the whole object schema.
	schema, err := json.Marshal(map[string]any{"type": "object", "properties": info.Parameters, "required": append([]string{}, info.Required...)})
	if err != nil {
		return nil
	}
	return []BridgeTool{{WireName: DelegationToolName, CanonicalName: DelegationToolName, Description: info.Description, InputSchema: schema}}
}

func (b delegationBridge) Call(ctx context.Context, call fantasy.ToolCall) (fantasy.ToolResponse, error) {
	response, err := b.tool.Run(ctx, call)
	// The bridge serves no await_tasks: the batch "started" reply must not ask for it.
	if strings.HasPrefix(response.Content, "batch root ") {
		response.Content = strings.Replace(response.Content, " Call await_tasks to wait for it.", "", 1)
	}
	return response, err
}
