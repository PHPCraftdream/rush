package cliptool

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strings"

	"charm.land/fantasy"
)

// BridgeWireToNative translates the CLI bridge wire fields into the native
// tool's input shape. Unknown tool names remain byte-for-byte unchanged.
func BridgeWireToNative(name, input string) (string, error) {
	fields, err := bridgeFields(name, input)
	if err != nil || fields == nil {
		return input, err
	}
	switch name {
	case "view":
		if err := moveBridgeField(fields, "path", "file_path"); err != nil {
			return "", err
		}
		if err := moveBridgeField(fields, "start_line", "offset"); err != nil {
			return "", err
		}
		if raw, ok := fields["offset"]; ok {
			var line int64
			if err := json.Unmarshal(raw, &line); err != nil || line < 0 {
				return "", fmt.Errorf("start_line must be a non-negative integer")
			}
			if line == 0 {
				delete(fields, "offset")
			} else {
				fields["offset"], _ = json.Marshal(line - 1)
			}
		}
		if err := moveBridgeField(fields, "end_line", "limit"); err != nil {
			return "", err
		}
		if raw, ok := fields["limit"]; ok {
			var end int64
			if err := json.Unmarshal(raw, &end); err != nil || end < 0 {
				return "", fmt.Errorf("end_line must be a non-negative integer")
			}
			if end == 0 {
				delete(fields, "limit")
			} else if start, ok := fields["offset"]; ok {
				var off int64
				if err := json.Unmarshal(start, &off); err != nil || end <= off {
					return "", fmt.Errorf("end_line must be after start_line")
				}
				fields["limit"], _ = json.Marshal(end - off)
			} else {
				fields["limit"] = raw
			}
		}
	case "write":
		if err := moveBridgeField(fields, "path", "file_path"); err != nil {
			return "", err
		}
	case "grep":
		if err := moveBridgeField(fields, "glob", "include"); err != nil {
			return "", err
		}
	}
	data, err := json.Marshal(fields)
	return string(data), err
}

// BridgeNativeToWire reverses native field names and ranges after a hook rewrite.
func BridgeNativeToWire(name, input string) (string, error) {
	fields, err := bridgeFields(name, input)
	if err != nil || fields == nil {
		return input, err
	}
	switch name {
	case "view":
		if _, exists := fields["start_line"]; exists {
			return "", fmt.Errorf("start_line conflicts with native view fields")
		}
		if _, exists := fields["end_line"]; exists {
			return "", fmt.Errorf("end_line conflicts with native view fields")
		}
		if raw, ok := fields["offset"]; ok {
			var offset int64
			if err := json.Unmarshal(raw, &offset); err != nil || offset < 0 || offset == math.MaxInt64 {
				return "", fmt.Errorf("offset is invalid")
			}
			fields["start_line"], _ = json.Marshal(offset + 1)
			delete(fields, "offset")
		}
		if err := moveBridgeField(fields, "file_path", "path"); err != nil {
			return "", err
		}
		if raw, ok := fields["limit"]; ok {
			var limit int64
			if err := json.Unmarshal(raw, &limit); err != nil || limit < 1 {
				return "", fmt.Errorf("limit is invalid")
			}
			if start, ok := fields["start_line"]; ok {
				var line int64
				if err := json.Unmarshal(start, &line); err != nil || line < 1 || limit > math.MaxInt64-line+1 {
					return "", fmt.Errorf("line range overflows")
				}
				fields["end_line"], _ = json.Marshal(line + limit - 1)
			} else {
				fields["end_line"], _ = json.Marshal(limit)
			}
			delete(fields, "limit")
		}
	case "write":
		if err := moveBridgeField(fields, "file_path", "path"); err != nil {
			return "", err
		}
	case "grep":
		if err := moveBridgeField(fields, "include", "glob"); err != nil {
			return "", err
		}
	}
	data, err := json.Marshal(fields)
	return string(data), err
}

func bridgeFields(name, input string) (map[string]json.RawMessage, error) {
	if name != "view" && name != "write" && name != "grep" {
		return nil, nil
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal([]byte(input), &fields); err != nil {
		return nil, fmt.Errorf("invalid tool input: %w", err)
	}
	if fields == nil {
		return nil, fmt.Errorf("tool input must be an object")
	}
	for key := range fields {
		for _, known := range []string{"path", "file_path", "offset", "limit", "start_line", "end_line", "glob", "include"} {
			if strings.EqualFold(key, known) && key != known {
				return nil, fmt.Errorf("field %q has incorrect casing", key)
			}
		}
	}
	return fields, nil
}

func moveBridgeField(fields map[string]json.RawMessage, from, to string) error {
	for key := range fields {
		if strings.EqualFold(key, to) && key != to {
			return fmt.Errorf("field %q conflicts with %q", key, to)
		}
	}
	if _, conflict := fields[to]; conflict && from != to {
		return fmt.Errorf("fields %q and %q conflict", from, to)
	}
	value, exists := fields[from]
	if !exists {
		return nil
	}
	fields[to] = value
	delete(fields, from)
	return nil
}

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

type (
	preToolUseKey struct{}
	PreToolUse    func(context.Context, fantasy.ToolCall, map[string]any) (context.Context, fantasy.ToolCall, fantasy.ToolResponse, bool)
)

func WithPreToolUse(ctx context.Context, fn PreToolUse) context.Context {
	return context.WithValue(ctx, preToolUseKey{}, fn)
}

func PreToolUseFrom(ctx context.Context) PreToolUse {
	fn, _ := ctx.Value(preToolUseKey{}).(PreToolUse)
	return fn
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

type turnHaltKey struct{}

// WithTurnHalt carries what ends the turn when a bridged call asks to.
func WithTurnHalt(ctx context.Context, halt func(reason string)) context.Context {
	return context.WithValue(ctx, turnHaltKey{}, halt)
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
	halt, _ := ctx.Value(turnHaltKey{}).(func(string))
	return delegationBridge{tool: tool, halt: halt}
}

type delegationBridge struct {
	tool fantasy.AgentTool
	halt func(reason string)
}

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
	// The MCP result has no field for it, so a hook's halt ends the turn here.
	if response.StopTurn && b.halt != nil {
		b.halt(response.Content)
	}
	// The bridge serves no await_tasks: the batch "started" reply must not ask for it.
	if strings.HasPrefix(response.Content, "batch root ") {
		response.Content = strings.Replace(response.Content, " Call await_tasks to wait for it.", "", 1)
	}
	return response, err
}
