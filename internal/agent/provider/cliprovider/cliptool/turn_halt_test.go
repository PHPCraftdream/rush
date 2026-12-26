package cliptool

import (
	"context"
	"testing"

	"charm.land/fantasy"
	"github.com/stretchr/testify/require"
)

type haltingAgentTool struct{ fantasy.AgentTool }

func (haltingAgentTool) Info() fantasy.ToolInfo { return fantasy.ToolInfo{Name: DelegationToolName} }

func (haltingAgentTool) Run(context.Context, fantasy.ToolCall) (fantasy.ToolResponse, error) {
	response := fantasy.NewTextErrorResponse("blocked by hook")
	response.StopTurn = true
	return response, nil
}

// A hook halt on the delegation call ends the CLI turn, not just the call.
func TestTurnDelegationHaltEndsTheTurn(t *testing.T) {
	var reason string
	ctx := WithTurnTools(t.Context(), []fantasy.AgentTool{haltingAgentTool{}})
	ctx = WithTurnHalt(ctx, func(r string) { reason = r })

	bridge := TurnDelegation(ctx)
	require.NotNil(t, bridge)
	_, err := bridge.Call(ctx, fantasy.ToolCall{Name: DelegationToolName})

	require.NoError(t, err)
	require.Equal(t, "blocked by hook", reason)
}
