package clipmcp

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"charm.land/fantasy"
	"github.com/PHPCraftdream/rush/internal/agent/provider/cliprovider/cliptool"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"
)

type delegationProbeKey struct{}

type delegationParams struct {
	Prompt string `json:"prompt"`
}

func delegationProbe(seen *[]string) fantasy.AgentTool {
	return fantasy.NewAgentTool("agent", "delegate", func(ctx context.Context, p delegationParams, _ fantasy.ToolCall) (fantasy.ToolResponse, error) {
		value, _ := ctx.Value(delegationProbeKey{}).(string)
		*seen = append(*seen, value+":"+p.Prompt)
		return fantasy.NewTextResponse("delegated"), nil
	})
}

func servedTools(t *testing.T, ctx context.Context) (*RushMCPServer, *mcp.ClientSession, []string) {
	t.Helper()
	srv, err := newRushMCPServer(ctx, nil, nil, "", t.TempDir(), "test-token", nil)
	require.NoError(t, err)
	t.Cleanup(srv.Stop)
	client := connectMCPTestClient(t, srv)
	listed, err := client.ListTools(t.Context(), nil)
	require.NoError(t, err)
	var names []string
	for _, tool := range listed.Tools {
		names = append(names, tool.Name)
	}
	return srv, client, names
}

// The turn's own `agent` tool runs under the invocation's values. Fails if
// NewRushMCPServer stops registering cliptool.TurnDelegation.
func TestDelegationServedFromTurnTools(t *testing.T) {
	var seen []string
	ctx := context.WithValue(t.Context(), delegationProbeKey{}, "turn")
	ctx = cliptool.WithTurnTools(ctx, []fantasy.AgentTool{delegationProbe(&seen)})

	srv, client, names := servedTools(t, ctx)

	require.True(t, srv.Delegates())
	require.Contains(t, names, "agent")
	result := callMCPTool(t, client, "agent", map[string]any{"prompt": "go"})
	require.False(t, result.IsError, result.Content)
	require.Equal(t, []string{"turn:go"}, seen)
}

// Each case fails if the named condition of cliptool.TurnDelegation is removed.
func TestDelegationWithheld(t *testing.T) {
	var seen []string
	turn := cliptool.WithTurnTools(t.Context(), []fantasy.AgentTool{delegationProbe(&seen)})
	offer := []fantasy.Tool{fantasy.FunctionTool{Name: "agent"}}
	for name, ctx := range map[string]context.Context{
		// tool == nil: a sub-agent, a reviewer, a spent depth or `--agents single`.
		"turn without the tool": cliptool.WithTurnTools(t.Context(), nil),
		// toolPolicyAllows: the capability ceiling.
		"ceiling without the tool": WithToolPolicy(turn, ToolPolicy{Allowed: []string{"view"}, Constrained: true}),
		// noDelegationKey: a title or summary made inside the turn.
		"request without the tool": cliptool.ForRequest(turn, nil),
	} {
		t.Run(name, func(t *testing.T) {
			srv, _, names := servedTools(t, ctx)
			require.False(t, srv.Delegates())
			require.NotContains(t, names, "agent")
		})
	}
	t.Run("offered and allowed", func(t *testing.T) {
		ctx := WithToolPolicy(cliptool.ForRequest(turn, offer), ToolPolicy{Allowed: []string{"agent"}, Constrained: true})
		_, _, names := servedTools(t, ctx)
		require.Equal(t, []string{"agent"}, names)
	})
}

// Fails if MCPConfigJSON or a settings registration drops "timeout".
func TestMCPToolTimeoutIsSet(t *testing.T) {
	raw, err := (&RushMCPServer{addr: "127.0.0.1:5001", token: "token"}).MCPConfigJSON()
	require.NoError(t, err)
	require.Contains(t, string(raw), `"timeout": 86400000`)

	for dir, register := range map[string]func(string, string, string) error{
		".qwen": RegisterQwenMCP, ".gemini": RegisterGeminiMCP,
	} {
		home := isolateHomeDir(t)
		require.NoError(t, register("rush-x", "127.0.0.1:5001", "token"))
		written, err := os.ReadFile(filepath.Join(home, dir, "settings.json"))
		require.NoError(t, err)
		require.Contains(t, string(written), `"timeout": 86400000`)
	}
}
