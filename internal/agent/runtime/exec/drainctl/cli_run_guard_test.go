package drainctl

import (
	"context"
	"fmt"
	"testing"

	"github.com/PHPCraftdream/rush/internal/agent/provider/cliprovider/clipspec"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/contract/agentcall"
	"github.com/stretchr/testify/require"
)

type spentBudget float64

func (s spentBudget) SubtreeBudget(context.Context, string) (float64, error) { return float64(s), nil }

func claudeGuard(call agentcall.SessionAgentCall) *clipspec.TurnGuard {
	ctx := WithCLIRunGuard(context.Background(), spentBudget(0.5), call)
	return clipspec.NewTurnGuard(ctx, clipspec.CLISpec{Binary: "claude"})
}

// Revert-check: WithCLIRunGuard: pass call.MaxCost without the spent part.
func TestCLIRunGuardPassesRemainingBudget(t *testing.T) {
	require.Equal(t, []string{"--max-budget-usd", "1.5000"}, claudeGuard(agentcall.SessionAgentCall{MaxCost: 2}).Args(nil))
	require.Empty(t, claudeGuard(agentcall.SessionAgentCall{}).Args(nil))
}

// Revert-check: turn_guard.go add: never call guard.Loop.
func TestCLIRunGuardStopsRepeatedToolCalls(t *testing.T) {
	for _, tc := range []struct {
		name  string
		lines func(i int) []string
		tool  string
	}{
		{"claude", func(i int) []string {
			return []string{
				fmt.Sprintf(`{"type":"assistant","message":{"content":[{"type":"tool_use","id":"t%d","name":"Glob","input":{"pattern":"x"}}]}}`, i),
				fmt.Sprintf(`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"t%d","content":"none"}]}}`, i),
			}
		}, "Glob"},
		{"gemini", func(i int) []string {
			return []string{
				fmt.Sprintf(`{"type":"tool_use","tool_id":"t%d","tool_name":"glob","parameters":{"pattern":"x"}}`, i),
				fmt.Sprintf(`{"type":"tool_result","tool_id":"t%d","status":"success","output":"none"}`, i),
			}
		}, "glob"},
		{"codex", func(int) []string {
			return []string{`{"type":"item.completed","item":{"type":"command_execution","command":"ls","aggregated_output":"a"}}`}
		}, "command_execution"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			guard := claudeGuard(agentcall.SessionAgentCall{})
			stops := 0
			for i := range LoopDetectionWindowSize {
				for _, line := range tc.lines(i) {
					if guard.Line([]byte(line)) {
						stops++
					}
				}
			}
			require.Equal(t, 1, stops)
			loop, ok := clipspec.StreamLoop(guard.Metadata(nil))
			require.True(t, ok)
			require.Equal(t, tc.tool, loop.ToolName)
		})
	}
}
