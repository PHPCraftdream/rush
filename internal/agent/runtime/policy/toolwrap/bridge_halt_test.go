package toolwrap

import (
	"context"
	"testing"

	"charm.land/fantasy"
	"github.com/PHPCraftdream/rush/internal/agent/provider/cliprovider/cliptool"
	"github.com/stretchr/testify/require"
)

// The halt WithBridgeHooks carries is what ends a CLI turn when the
// delegation call asks to stop.
func TestBridgeHooksDelegationHaltCancelsTheTurn(t *testing.T) {
	t.Parallel()
	resp := fantasy.NewTextErrorResponse("blocked")
	resp.StopTurn = true
	delegation := &fakeTool{name: cliptool.DelegationToolName, resp: resp}
	hooked := newHookedTool(&fakeTool{name: "view"}, newRunner(t, `echo '{"decision":"allow"}'`))

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	collector := &FatalToolCollector{}
	ctx = WithBridgeHooks(ctx, []fantasy.AgentTool{hooked}, "halt-session", cancel, collector)
	ctx = cliptool.WithTurnTools(ctx, []fantasy.AgentTool{delegation})

	bridge := cliptool.TurnDelegation(ctx)
	require.NotNil(t, bridge)
	_, err := bridge.Call(ctx, fantasy.ToolCall{Name: cliptool.DelegationToolName})

	require.NoError(t, err)
	require.ErrorIs(t, ctx.Err(), context.Canceled)
	require.ErrorContains(t, collector.Current(), "turn halted by hook")
}
