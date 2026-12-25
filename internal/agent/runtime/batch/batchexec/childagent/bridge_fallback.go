package childagent

import (
	"context"

	"charm.land/fantasy"
	"github.com/PHPCraftdream/rush/internal/agent/provider/cliprovider"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/contract/agentcall"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/policy/toolwrap"
	session "github.com/PHPCraftdream/rush/internal/session/service"
)

// BridgeInvocation is the trusted registry and depth metadata needed by the fallback.
type BridgeInvocation struct {
	RegistryID    string
	AgentDepth    int
	AgentDepthSet bool
}

// refusedBridge fails the CLI call: a nil bridge would hand the child the
// legacy toolset instead of its pinned one.
type refusedBridge struct{ err error }

func (b refusedBridge) Refusal() error { return b.err }

func (refusedBridge) Tools() []cliprovider.BridgeTool { return nil }

func (b refusedBridge) Call(context.Context, fantasy.ToolCall) (fantasy.ToolResponse, error) {
	return fantasy.ToolResponse{}, b.err
}

// CoordinatorBridgeFallback resolves the registry and pin factory from one
// provider. A nil factory means no coordinator binding is available; an error
// yields a bridge that refuses the call.
func CoordinatorBridgeFallback(
	ctx context.Context,
	invocationFrom func(context.Context) (BridgeInvocation, bool),
	provider func(BridgeInvocation) (*toolwrap.PolicyLeafRegistry, func(*session.RoleContract) PinnedInvoke, error),
) cliprovider.ToolBridge {
	if ctx == nil {
		return nil
	}
	inv, ok := invocationFrom(ctx)
	if !ok {
		return nil
	}
	registry, pin, err := provider(inv)
	if err != nil {
		return refusedBridge{err}
	}
	if pin == nil {
		return nil
	}
	roleContract := agentcall.CloneRoleContractForCall(toolwrap.RoleContractFromContext(ctx))
	if roleContract != nil {
		ctx = toolwrap.WithRoleToolContract(ctx, roleContract)
	}
	bridge, err := NewCLIBridge(ctx, registry, pin(roleContract), nil)
	if err != nil {
		return refusedBridge{err}
	}
	return bridge
}
