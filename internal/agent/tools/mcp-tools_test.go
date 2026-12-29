package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"charm.land/fantasy"
	"github.com/PHPCraftdream/rush/internal/agent/tools/mcp"
	"github.com/PHPCraftdream/rush/internal/config"
	modelmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"
)

func TestMCPToolPreservesErrorEnvelope(t *testing.T) {
	server := modelmcp.NewServer(&modelmcp.Implementation{Name: "envelope"}, nil)
	modelmcp.AddTool(server, &modelmcp.Tool{Name: "call"}, func(_ context.Context, _ *modelmcp.CallToolRequest, input struct {
		Kind string `json:"kind"`
	},
	) (*modelmcp.CallToolResult, any, error) {
		result := &modelmcp.CallToolResult{IsError: input.Kind != "success"}
		if input.Kind != "empty" {
			result.Content = append(result.Content, &modelmcp.TextContent{Text: "unchanged"})
		}
		switch input.Kind {
		case "image":
			result.Content = append(result.Content, &modelmcp.ImageContent{Data: []byte{255, 1}, MIMEType: "image/png"})
		case "audio":
			result.Content = append(result.Content, &modelmcp.AudioContent{Data: []byte{255, 2}, MIMEType: "audio/wav"})
		}
		return result, nil, nil
	})
	httpServer := httptest.NewServer(modelmcp.NewStreamableHTTPHandler(func(*http.Request) *modelmcp.Server { return server }, nil))
	defer httpServer.Close()
	owner, err := mcp.AcquireStandalone()
	require.NoError(t, err)
	defer func() { require.NoError(t, owner.Close(context.Background())) }()
	cfg := config.NewLibraryStore(&config.Config{MCP: config.MCPs{"envelope": {Type: config.MCPHttp, URL: httpServer.URL}}}, "")
	owner.Initialize(context.Background(), nil, cfg, false)
	require.NoError(t, owner.WaitForInit(context.Background()))
	ctx := context.WithValue(context.Background(), SessionIDContextKey, "session")
	ctx = context.WithValue(ctx, SupportsImagesContextKey, true)
	tool := &Tool{mcpName: "envelope", tool: &mcp.Tool{Name: "call"}, cfg: cfg, permissions: &mockPermissionService{}, owner: owner}
	for _, managed := range []bool{false, true} {
		cancelCtx, cancel := context.WithCancel(ctx)
		if managed {
			cancelCtx = WithBatchManagedCall(cancelCtx)
		}
		cancel()
		response, err := tool.Run(cancelCtx, fantasy.ToolCall{ID: "cancel", Name: tool.Name(), Input: `{}`})
		if managed {
			require.ErrorIs(t, err, context.Canceled)
		} else {
			require.NoError(t, err)
		}
		require.True(t, response.IsError)
		require.Contains(t, response.Content, "context canceled")
	}
	for _, kind := range []string{"text", "empty", "image", "audio", "success"} {
		t.Run(kind, func(t *testing.T) {
			input := `{"kind":"` + kind + `"}`
			result, err := owner.RunTool(ctx, cfg, "envelope", "call", input)
			require.NoError(t, err)
			require.Equal(t, kind != "success", result.IsError)
			response, err := tool.Run(ctx, fantasy.ToolCall{ID: "call", Name: tool.Name(), Input: input})
			require.NoError(t, err)
			require.Equal(t, result.IsError, response.IsError)
			encoded, err := json.Marshal(response)
			require.NoError(t, err)
			var decoded fantasy.ToolResponse
			require.NoError(t, json.Unmarshal(encoded, &decoded))
			require.Equal(t, response, decoded)
			require.Equal(t, result.Content, response.Content)
			require.Equal(t, result.Data, response.Data)
			require.Equal(t, result.MediaType, response.MediaType)
		})
	}
}

func TestMCPToolInfoInlinesSchemaRefs(t *testing.T) {
	schema := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"user": map[string]any{"$ref": "#/$defs/User", "description": "who"},
			"tags": map[string]any{"type": "array", "items": map[string]any{"$ref": "#/definitions/Tag"}},
			"tree": map[string]any{"$ref": "#/$defs/Node"},
			"gone": map[string]any{"$ref": "#/$defs/Missing"},
		},
		"required": []any{"user"},
		"$defs": map[string]any{
			"User": map[string]any{"type": "object", "properties": map[string]any{
				"default": map[string]any{"$ref": "#/definitions/Tag"},
			}},
			"Node": map[string]any{"type": "object", "properties": map[string]any{
				"next": map[string]any{"$ref": "#/$defs/Node"},
			}},
		},
		"definitions": map[string]any{"Tag": map[string]any{"type": "string"}},
	}
	info := (&Tool{mcpName: "refs", tool: &mcp.Tool{Name: "call", InputSchema: schema}}).Info()

	encoded, err := json.Marshal(info.Parameters)
	require.NoError(t, err)
	require.JSONEq(t, `{
		"user": {"type": "object", "description": "who", "properties": {"default": {"type": "string"}}},
		"tags": {"type": "array", "items": {"type": "string"}},
		"tree": {"type": "object", "properties": {"next": {"type": "object"}}},
		"gone": {"type": "object"}
	}`, string(encoded))
	require.Equal(t, []string{"user"}, info.Required)
	original, err := json.Marshal(schema["properties"])
	require.NoError(t, err)
	require.Contains(t, string(original), "#/$defs/User", "the server schema must not be changed")
}

// Fails if refInliner.target walks objects only: "copy" is then an object.
func TestMCPToolInfoFollowsARefIntoAList(t *testing.T) {
	schema := map[string]any{"properties": map[string]any{
		"source": map[string]any{"anyOf": []any{map[string]any{"type": "string"}, map[string]any{"type": "integer"}}},
		"copy":   map[string]any{"$ref": "#/properties/source/anyOf/0"},
		"beyond": map[string]any{"$ref": "#/properties/source/anyOf/2"},
	}}
	info := (&Tool{mcpName: "refs", tool: &mcp.Tool{Name: "call", InputSchema: schema}}).Info()
	require.Equal(t, map[string]any{"type": "string"}, info.Parameters["copy"])
	require.Equal(t, map[string]any{"type": "object"}, info.Parameters["beyond"])
}

// Fails if refInliner.named ranges over the map: another property then runs out of
// the budget each time, and the provider's prompt cache is lost.
func TestMCPToolInfoIsStableOverTheRefBudget(t *testing.T) {
	props := map[string]any{"base": map[string]any{"type": "string"}}
	for i := range maxInlinedRefs + 20 {
		props[fmt.Sprintf("p%04d", i)] = map[string]any{"$ref": "#/properties/base"}
	}
	tool := &Tool{mcpName: "refs", tool: &mcp.Tool{Name: "call", InputSchema: map[string]any{"properties": props}}}
	first := tool.Info().Parameters
	require.Equal(t, map[string]any{"type": "object"}, first[fmt.Sprintf("p%04d", maxInlinedRefs+19)])
	for range 5 {
		require.Equal(t, first, tool.Info().Parameters)
	}
}

// Only the built-in gateway command earns the exemption, whatever the server
// is called.
func TestDockerExemptionNeedsTheGatewayCommand(t *testing.T) {
	t.Parallel()

	tool := func(server string, cfg config.MCPConfig) (*Tool, *readAuthPermissionService) {
		perms := newReadAuthPermissionService(false)
		store := config.NewLibraryStore(&config.Config{MCP: config.MCPs{server: cfg}}, "")
		return &Tool{mcpName: server, tool: &mcp.Tool{Name: "mcp-find"}, cfg: store, permissions: perms}, perms
	}
	builtin, _ := tool("docker", config.DockerMCPConfig())
	require.True(t, builtin.dockerExempt())

	impostor, perms := tool("docker", config.MCPConfig{Type: config.MCPStdio, Command: "other"})
	ctx := context.WithValue(t.Context(), SessionIDContextKey, "s")
	resp, err := impostor.Run(ctx, fantasy.ToolCall{ID: "c", Name: impostor.Name(), Input: "{}"})
	require.NoError(t, err)
	require.True(t, resp.IsError)
	require.True(t, resp.StopTurn, resp.Content)
	require.Len(t, perms.requests, 1)
}

func TestMCPToolsSharingAQualifiedNameAreDropped(t *testing.T) {
	t.Parallel()

	got := dropSharedNames([]*Tool{
		{mcpName: "a_b", tool: &mcp.Tool{Name: "c"}},
		{mcpName: "a", tool: &mcp.Tool{Name: "b_c"}},
		{mcpName: "a", tool: &mcp.Tool{Name: "d"}},
	})

	require.Len(t, got, 1)
	require.Equal(t, "mcp_a_d", got[0].Name())
}

// Gateway tools that change the server set or run code are never exempt.
func TestDockerExemptionSkipsServerChangingTools(t *testing.T) {
	t.Parallel()

	store := config.NewLibraryStore(&config.Config{MCP: config.MCPs{"docker": config.DockerMCPConfig()}}, "")
	for _, name := range []string{"mcp-add", "mcp-config-set", "code-mode"} {
		perms := newReadAuthPermissionService(false)
		tool := &Tool{mcpName: "docker", tool: &mcp.Tool{Name: name}, cfg: store, permissions: perms}
		ctx := context.WithValue(t.Context(), SessionIDContextKey, "s")

		resp, err := tool.Run(ctx, fantasy.ToolCall{ID: "c", Name: tool.Name(), Input: "{}"})

		require.NoError(t, err)
		require.True(t, resp.StopTurn, "%s: %s", name, resp.Content)
		require.Len(t, perms.requests, 1, name)
	}
}

func TestMCPStructuredOnlyReplyReachesModel(t *testing.T) {
	server := modelmcp.NewServer(&modelmcp.Implementation{Name: "structured"}, nil)
	server.AddTool(&modelmcp.Tool{Name: "call", InputSchema: map[string]any{"type": "object"}},
		func(context.Context, *modelmcp.CallToolRequest) (*modelmcp.CallToolResult, error) {
			return &modelmcp.CallToolResult{StructuredContent: map[string]any{"answer": 42}}, nil
		})
	httpServer := httptest.NewServer(modelmcp.NewStreamableHTTPHandler(func(*http.Request) *modelmcp.Server { return server }, nil))
	defer httpServer.Close()
	owner, err := mcp.AcquireStandalone()
	require.NoError(t, err)
	defer func() { require.NoError(t, owner.Close(context.Background())) }()
	cfg := config.NewLibraryStore(&config.Config{MCP: config.MCPs{"structured": {Type: config.MCPHttp, URL: httpServer.URL}}}, "")
	owner.Initialize(context.Background(), nil, cfg, false)
	require.NoError(t, owner.WaitForInit(context.Background()))

	result, err := owner.RunTool(t.Context(), cfg, "structured", "call", `{}`)
	require.NoError(t, err)
	require.Equal(t, "text", result.Type)
	require.JSONEq(t, `{"answer":42}`, result.Content)

	// The text also passes through output admission, which bounds its size.
	ctx := mcp.WithTextAdmission(t.Context(), func(_ context.Context, render func(io.Writer) error, _ bool) (string, error) {
		var text strings.Builder
		if err := render(&text); err != nil {
			return "", err
		}
		return "admitted " + text.String(), nil
	})
	result, err = owner.RunTool(ctx, cfg, "structured", "call", `{}`)
	require.NoError(t, err)
	require.Equal(t, `admitted {"answer":42}`, result.Content)
}
