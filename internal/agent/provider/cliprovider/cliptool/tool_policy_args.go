package cliptool

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"charm.land/fantasy"
	"github.com/PHPCraftdream/rush/internal/agent/provider/cliprovider/clipspec"
)

// applyRestrictedToolArgs keeps Claude's native tool surface empty and
// advertises only role-approved Rush bridge tools. Claude's --tools flag is
// significant under bypass mode; --allowedTools alone is not a capability
// boundary there.
func PolicyBridgeTools(policy ToolPolicy, bridge ToolBridge, proxy ExternalMCPProxy) ([]BridgeTool, error) {
	if bridge != nil {
		var allowed []BridgeTool
		for _, tool := range bridge.Tools() {
			if policyHasMCPTool(policy, tool.CanonicalName) {
				allowed = append(allowed, tool)
			}
		}
		return allowed, nil
	}
	if policy.AllowsExternalMCP() && proxy != nil && len(proxy.ListTools()) > 0 {
		return nil, fmt.Errorf("constrained external MCP tools require an invocation-pinned bridge")
	}
	var allowed []BridgeTool
	builtins, err := BuiltinBridgeTools()
	if err != nil {
		return nil, err
	}
	for _, tool := range builtins {
		if policyHasMCPTool(policy, tool.CanonicalName) {
			allowed = append(allowed, tool)
		}
	}
	if proxy != nil {
		for _, external := range proxy.ListTools() {
			canonical := "mcp_" + external.ServerName + "_" + external.Name
			if policyHasMCPTool(policy, canonical) {
				allowed = append(allowed, BridgeTool{WireName: external.ServerName + "__" + external.Name, CanonicalName: canonical})
			}
		}
	}
	return allowed, nil
}

func ApplyRestrictedToolArgs(args []string, spec clipspec.CLISpec, bridge ToolBridge, proxy ExternalMCPProxy, policy ToolPolicy) ([]string, error) {
	if !spec.SupportsRestrictedTools {
		return nil, fmt.Errorf("cliprovider: %s cannot enforce this invocation's native-tool capability ceiling", spec.ModelID)
	}
	tools, err := PolicyBridgeTools(policy, bridge, proxy)
	if err != nil {
		return nil, err
	}
	switch spec.Binary {
	case "claude":
		allowed := make([]string, 0, len(tools))
		for _, tool := range tools {
			allowed = append(allowed, "mcp__rush__"+tool.WireName)
		}
		args = removeCLIFlags(args, "--tools", "--allowedTools", "--allowed-tools", "--disallowedTools")
		return append(args, "--tools", "", "--allowedTools", ToolListArg(allowed), "--disallowedTools", "TodoWrite"), nil
	default:
		return nil, fmt.Errorf("cliprovider: %s has no supported native-tool restriction interface", spec.ModelID)
	}
}

// ToolListArg joins tool names into one CLI argument. Names come from MCP
// servers and may reach cmd.exe, so anything but [A-Za-z0-9_.-] becomes "_".
func ToolListArg(names []string) string {
	safe := make([]string, len(names))
	for i, name := range names {
		safe[i] = strings.Map(func(r rune) rune {
			if r == '_' || r == '-' || r == '.' || '0' <= r && r <= '9' || 'a' <= r && r <= 'z' || 'A' <= r && r <= 'Z' {
				return r
			}
			return '_'
		}, name)
	}
	return strings.Join(safe, ",")
}

func removeCLIFlags(args []string, flags ...string) []string {
	blocked := make(map[string]struct{}, len(flags))
	for _, flag := range flags {
		blocked[flag] = struct{}{}
	}
	out := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		if _, ok := blocked[args[i]]; ok {
			i++ // all supported policy flags in BuildArgs take one value
			continue
		}
		out = append(out, args[i])
	}
	return out
}

func cliPolicyAllows(policy ToolPolicy, name string) bool {
	return !policy.Constrained || slices.Contains(policy.Allowed, name)
}

// ExternalMCPTool describes an external MCP tool to expose through the rush MCP bridge.
type ExternalMCPTool struct {
	ServerName  string
	Name        string
	Description string
	InputSchema any // JSON schema
}

// ExternalMCPProxy provides access to external MCP tools and the ability
// to call them. Implemented by the coordinator to avoid circular imports.
type ExternalMCPProxy interface {
	// ListTools returns all enabled external MCP tools.
	ListTools() []ExternalMCPTool
	// CallTool invokes a tool on the named MCP server; the response keeps the
	// error flag and any image or audio.
	CallTool(ctx context.Context, serverName, toolName, inputJSON string) (fantasy.ToolResponse, error)
}
