package agent

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"charm.land/fantasy"
	"github.com/PHPCraftdream/rush/internal/agent/provider/cliprovider/clipmcp"
	"github.com/PHPCraftdream/rush/internal/agent/tools/mcp"
	"github.com/PHPCraftdream/rush/internal/config"
	"github.com/PHPCraftdream/rush/internal/store/message"
	modelmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"
)

func TestExternalMCPProxyListToolsUsesConsumingConfig(t *testing.T) {
	env := testEnv(t)
	const (
		serverName = "application-proxy-mcp"
		toolName   = "application-proxy-tool"
	)

	server := modelmcp.NewServer(&modelmcp.Implementation{Name: serverName}, nil)
	modelmcp.AddTool(server, &modelmcp.Tool{Name: toolName}, func(context.Context, *modelmcp.CallToolRequest, any) (*modelmcp.CallToolResult, any, error) {
		return &modelmcp.CallToolResult{}, nil, nil
	})
	httpServer := httptest.NewServer(modelmcp.NewStreamableHTTPHandler(
		func(*http.Request) *modelmcp.Server { return server }, nil,
	))
	t.Cleanup(httpServer.Close)

	applicationStore := config.NewLibraryStore(&config.Config{MCP: config.MCPs{
		serverName: {Type: config.MCPHttp, URL: httpServer.URL},
	}}, "")
	owner, err := mcp.Acquire()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, owner.Close(context.Background())) })
	owner.Initialize(context.Background(), env.permissions, applicationStore, false)
	require.Eventually(t, func() bool {
		state, ok := mcp.GetState(serverName)
		return ok && state.State == mcp.StateConnected && state.Counts.Tools == 1
	}, 10*time.Second, 10*time.Millisecond)

	proxy := &externalMCPProxy{cfg: applicationStore}
	got := proxy.ListTools()
	require.Len(t, got, 1)
	require.Equal(t, serverName, got[0].ServerName)
	require.Equal(t, toolName, got[0].Name)

	libraryStore := config.NewLibraryStore(&config.Config{MCP: config.MCPs{}}, "")
	require.Empty(t, (&externalMCPProxy{cfg: libraryStore}).ListTools())
}

// The CLI bridge's unpinned path: only the turn's MCP tools are offered, and a
// failed image reply keeps its flag and image.
func TestExternalMCPBridgeFollowsTurnToolsAndKeepsReply(t *testing.T) {
	isolateAllGlobalConfigPaths(t)
	hbIsolateEnv(t)
	env := testEnv(t)
	const serverName = "turnscope"

	server := modelmcp.NewServer(&modelmcp.Implementation{Name: serverName}, nil)
	for _, name := range []string{"allowed", "denied"} {
		modelmcp.AddTool(server, &modelmcp.Tool{Name: name}, func(context.Context, *modelmcp.CallToolRequest, any) (*modelmcp.CallToolResult, any, error) {
			return &modelmcp.CallToolResult{IsError: true, Content: []modelmcp.Content{
				&modelmcp.TextContent{Text: "broken"},
				&modelmcp.ImageContent{Data: []byte{255, 1}, MIMEType: "image/png"},
			}}, nil, nil
		})
	}
	httpServer := httptest.NewServer(modelmcp.NewStreamableHTTPHandler(
		func(*http.Request) *modelmcp.Server { return server }, nil,
	))
	t.Cleanup(httpServer.Close)

	store := config.NewLibraryStore(&config.Config{MCP: config.MCPs{
		serverName: {Type: config.MCPHttp, URL: httpServer.URL},
	}}, "")
	owner, err := mcp.Acquire()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, owner.Close(context.Background())) })
	owner.Initialize(context.Background(), env.permissions, store, false)
	require.NoError(t, owner.WaitForInit(t.Context()))

	model := &rolePolicyCaptureModel{provider: "capture", model: "capture-model"}
	turnTool := fantasy.NewAgentTool("mcp_"+serverName+"_allowed", "allowed",
		func(context.Context, struct{}, fantasy.ToolCall) (fantasy.ToolResponse, error) {
			return fantasy.NewTextResponse("ok"), nil
		})
	agent := testSessionAgent(env, model, model, "turn-scope", turnTool)
	sess, err := env.sessions.Create(t.Context(), "turn scope")
	require.NoError(t, err)
	// Prior context keeps title generation from overwriting the captured call.
	_, err = env.messages.Create(t.Context(), sess.ID, message.CreateMessageParams{
		Role:  message.User,
		Parts: []message.ContentPart{message.TextContent{Text: "prior context"}},
	})
	require.NoError(t, err)
	_, err = agent.Run(t.Context(), SessionAgentCall{SessionID: sess.ID, Prompt: "go", LogicalCallID: "turn-scope"})
	require.NoError(t, err)
	turnCtx, _ := model.snapshot()
	require.NotNil(t, turnCtx)

	bridge, err := clipmcp.NewRushMCPServer(context.WithoutCancel(turnCtx), nil, nil, sess.ID, t.TempDir(), "test-token",
		&externalMCPProxy{cfg: store, owner: owner})
	require.NoError(t, err)
	t.Cleanup(bridge.Stop)
	client := modelmcp.NewClient(&modelmcp.Implementation{Name: "cli"}, nil)
	session, err := client.Connect(t.Context(), &modelmcp.StreamableClientTransport{
		Endpoint: "http://" + bridge.Addr() + "/mcp?token=test-token",
	}, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = session.Close() })

	listed, err := session.ListTools(t.Context(), nil)
	require.NoError(t, err)
	var names []string
	for _, tool := range listed.Tools {
		names = append(names, tool.Name)
	}
	require.Contains(t, names, serverName+"__allowed")
	require.NotContains(t, names, serverName+"__denied")

	result, err := session.CallTool(t.Context(), &modelmcp.CallToolParams{Name: serverName + "__allowed", Arguments: map[string]any{}})
	require.NoError(t, err)
	require.True(t, result.IsError)
	require.Equal(t, []modelmcp.Content{
		&modelmcp.TextContent{Text: "broken"},
		&modelmcp.ImageContent{Data: []byte{255, 1}, MIMEType: "image/png"},
	}, result.Content)
}
