package childagent

import (
	"context"
	"testing"
	"time"

	"charm.land/fantasy"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/contract/agentcall"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/policy/toolwrap"
	"github.com/stretchr/testify/require"
)

type capturedTestLeaf struct {
	fantasy.AgentTool
	runErr error
}

func (leaf capturedTestLeaf) Run(context.Context, fantasy.ToolCall) (fantasy.ToolResponse, error) {
	return fantasy.ToolResponse{}, leaf.runErr
}

func TestRunToolPropagatesParkOutcomeAndClosesChannels(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	parkErr := &agentcall.ParkOutcome{Depth: 2, Sequence: 7}
	leaf := capturedTestLeaf{runErr: parkErr}

	turn := RunTool(ctx, cancel, leaf, fantasy.ToolCall{}, func() {}, func() {}, func() {})
	for name, ch := range map[string]<-chan struct{}{"Done": turn.Done(), "Exit": turn.Exit()} {
		select {
		case <-ch:
		case <-time.After(time.Second):
			t.Fatalf("timed out waiting for %s", name)
		}
	}

	require.Same(t, parkErr, turn.Err())
	select {
	case <-turn.Done():
	default:
		t.Fatal("Done channel is not closed")
	}
	select {
	case <-turn.Exit():
	default:
		t.Fatal("Exit channel is not closed")
	}
}

func TestCapturedToolIdentityAndHandoff(t *testing.T) {
	leaf := &capturedTestLeaf{}
	scope := &toolwrap.PctChildToolScope{}
	captured := NewPctCapturedAgentTool(leaf, scope)
	require.Same(t, leaf, captured.PolicyLeafTool())
	require.Same(t, captured, toolwrap.CapturedToolFrom(captured))
	require.Same(t, scope, toolwrap.CapturedScopeFromTool(captured))

	key := "parent\x00call"
	first := &toolwrap.PctDelegationHandoff{}
	replacement := &toolwrap.PctDelegationHandoff{}
	require.True(t, captured.RegisterCapturedHandoff(key, first))
	require.False(t, captured.RegisterCapturedHandoff(key, replacement))
	require.Same(t, first, captured.ClaimCapturedHandoff(key))
	require.Nil(t, captured.ClaimCapturedHandoff(key))
	require.True(t, captured.RegisterCapturedHandoff(key, replacement))
	first.Release()
	require.False(t, captured.RegisterCapturedHandoff(key, &toolwrap.PctDelegationHandoff{}), "old release cannot remove the replacement")
	replacement.Release()
	third := &toolwrap.PctDelegationHandoff{}
	require.True(t, captured.RegisterCapturedHandoff(key, third), "release removes the matching registration")
	require.Same(t, third, captured.ClaimCapturedHandoff(key))
	third.Release()
}
