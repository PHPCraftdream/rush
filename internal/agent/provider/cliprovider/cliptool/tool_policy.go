package cliptool

import (
	"context"
	"slices"
	"strings"
)

// ToolPolicy is a call-scoped capability ceiling for CLI-backed providers.
// Allowed contains canonical Rush tool names actually present in the turn's
// pruned Fantasy registry; it never grants a provider-native capability.
type ToolPolicy struct {
	Allowed     []string
	Constrained bool
}

// AllowsExternalMCP reports a capped policy that grants an external MCP tool.
func (p ToolPolicy) AllowsExternalMCP() bool {
	return p.Constrained && slices.ContainsFunc(p.Allowed, func(name string) bool {
		return strings.HasPrefix(name, "mcp_")
	})
}

type toolPolicyContextKey struct{}

// WithToolPolicy attaches an immutable capability snapshot to one invocation.
func WithToolPolicy(ctx context.Context, policy ToolPolicy) context.Context {
	policy.Allowed = slices.Clone(policy.Allowed)
	return context.WithValue(ctx, toolPolicyContextKey{}, policy)
}

// ToolPolicyFrom returns the invocation's trusted CLI capability ceiling.
func ToolPolicyFrom(ctx context.Context) (ToolPolicy, bool) {
	if ctx == nil {
		return ToolPolicy{}, false
	}
	policy, ok := ctx.Value(toolPolicyContextKey{}).(ToolPolicy)
	policy.Allowed = slices.Clone(policy.Allowed)
	return policy, ok
}

type writeScopedContextKey struct{}

// WithWriteScoped marks an invocation whose file writes are limited to a scope.
func WithWriteScoped(ctx context.Context) context.Context {
	return context.WithValue(ctx, writeScopedContextKey{}, true)
}

// WriteScoped reports the WithWriteScoped mark.
func WriteScoped(ctx context.Context) bool {
	scoped, _ := ctx.Value(writeScopedContextKey{}).(bool)
	return scoped
}

type noNativeAgentsContextKey struct{}

// WithoutNativeAgents marks an invocation under Rush's sub-agent ban: the CLI
// must not start helpers of its own.
func WithoutNativeAgents(ctx context.Context) context.Context {
	return context.WithValue(ctx, noNativeAgentsContextKey{}, true)
}

// NativeAgentsBanned reports the WithoutNativeAgents mark.
func NativeAgentsBanned(ctx context.Context) bool {
	banned, _ := ctx.Value(noNativeAgentsContextKey{}).(bool)
	return banned
}

func toolPolicyAllows(ctx context.Context, name string) bool {
	policy, ok := ToolPolicyFrom(ctx)
	return !ok || !policy.Constrained || slices.Contains(policy.Allowed, name)
}

func policyHasMCPTool(policy ToolPolicy, name string) bool {
	return slices.Contains(policy.Allowed, name)
}
