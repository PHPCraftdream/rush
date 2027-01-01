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
	"github.com/PHPCraftdream/rush/internal/agent/tools/toolcore"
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
	// Fails if a model without images gets the note instead of the text.
	for _, kind := range []string{"image", "audio"} {
		t.Run(kind+" for a text model", func(t *testing.T) {
			textCtx := context.WithValue(ctx, SupportsImagesContextKey, false)
			response, err := tool.Run(textCtx, fantasy.ToolCall{ID: "call", Name: tool.Name(), Input: `{"kind":"` + kind + `"}`})
			require.NoError(t, err)
			require.True(t, response.IsError)
			require.Empty(t, response.Data)
			require.Contains(t, response.Content, "unchanged\n")
			require.Contains(t, response.Content, "does not support image data")
		})
	}
}

// Fails if lookup skips one-time URI-fragment unescaping.
func TestMCPToolInfoUnescapesRefFragmentsBeforePointerSplitting(t *testing.T) {
	info := (&Tool{mcpName: "refs", tool: &mcp.Tool{Name: "call", InputSchema: map[string]any{
		"properties": map[string]any{
			"space":          map[string]any{"$ref": "#/$defs/item%20name"},
			"encodedPercent": map[string]any{"$ref": "#/$defs/item%2520name"},
			"plus":           map[string]any{"$ref": "#/$defs/item+name"},
			"slash":          map[string]any{"$ref": "#/$defs/item%2Fname"},
		},
		"$defs": map[string]any{
			"item name":   map[string]any{"type": "string"},
			"item%20name": map[string]any{"type": "integer"},
			"item+name":   map[string]any{"type": "boolean"},
			"item":        map[string]any{"name": map[string]any{"type": "number"}},
		},
	}}}).Info()

	require.Equal(t, map[string]any{"type": "string"}, info.Parameters["space"])
	require.Equal(t, map[string]any{"type": "integer"}, info.Parameters["encodedPercent"])
	require.Equal(t, map[string]any{"type": "boolean"}, info.Parameters["plus"])
	require.Equal(t, map[string]any{"type": "number"}, info.Parameters["slash"])
}

// Fails if kind infers object from properties on a recursive union.
func TestMCPToolInfoKeepsRecursiveUnionKinds(t *testing.T) {
	info := (&Tool{mcpName: "refs", tool: &mcp.Tool{Name: "call", InputSchema: map[string]any{
		"type":       "object",
		"properties": map[string]any{"root": map[string]any{"$ref": "#/$defs/node"}},
		"$defs": map[string]any{"node": map[string]any{
			"anyOf": []any{
				map[string]any{"type": "string"},
				map[string]any{"type": "object"},
			},
			"properties": map[string]any{"child": map[string]any{"$ref": "#/$defs/node"}},
		}},
	}}}).Info()
	require.Equal(t, map[string]any{
		"anyOf":      []any{map[string]any{"type": "string"}, map[string]any{"type": "object"}},
		"properties": map[string]any{"child": map[string]any{}},
	}, info.Parameters["root"])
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

// Fails if the target is not prepended to sibling allOf assertions.
func TestMCPToolInfoConjoinsRefAssertionSiblings(t *testing.T) {
	schema := map[string]any{
		"properties": map[string]any{
			"subject": map[string]any{
				"$ref":                  "#/$defs/Base",
				"type":                  "object",
				"required":              []any{"right"},
				"properties":            map[string]any{"right": map[string]any{"type": "integer"}},
				"unevaluatedProperties": false,
				"description":           "sibling annotation",
				"allOf":                 []any{map[string]any{"minimum": 2}},
			},
			"documented":   map[string]any{"$ref": "#/$defs/Label", "description": "label"},
			"propertyOnly": map[string]any{"$ref": "#/$defs/Props", "properties": map[string]any{"sibling": map[string]any{"type": "boolean"}}},
			"enumOnly":     map[string]any{"$ref": "#/$defs/Label", "enum": []any{"ok", "no"}},
			"formatted":    map[string]any{"$ref": "#/$defs/Label", "format": "date"},
			"plain": map[string]any{
				"type":  "array",
				"items": map[string]any{"type": "string"},
			},
		},
		"$defs": map[string]any{
			"Label": map[string]any{"type": "string", "format": "uuid"},
			"Props": map[string]any{"type": "object", "properties": map[string]any{"base": map[string]any{"type": "string"}}},
			"Base": map[string]any{
				"type":       "object",
				"required":   []any{"left"},
				"properties": map[string]any{"left": map[string]any{"type": "string"}},
			},
		},
	}
	plainBytes, err := json.Marshal(schema["properties"].(map[string]any)["plain"])
	require.NoError(t, err)

	info := (&Tool{mcpName: "refs", tool: &mcp.Tool{Name: "call", InputSchema: schema}}).Info()
	require.Equal(t, map[string]any{
		"type":                  "object",
		"required":              []any{"right"},
		"properties":            map[string]any{"right": map[string]any{"type": "integer"}},
		"unevaluatedProperties": false,
		"description":           "sibling annotation",
		"allOf": []any{
			map[string]any{
				"type":       "object",
				"required":   []any{"left"},
				"properties": map[string]any{"left": map[string]any{"type": "string"}},
			},
			map[string]any{"minimum": 2},
		},
	}, info.Parameters["subject"])
	require.Equal(t, map[string]any{
		"type": "string", "format": "uuid", "description": "label",
	}, info.Parameters["documented"])
	require.Equal(t, map[string]any{
		"allOf":      []any{map[string]any{"type": "object", "properties": map[string]any{"base": map[string]any{"type": "string"}}}},
		"properties": map[string]any{"sibling": map[string]any{"type": "boolean"}},
	}, info.Parameters["propertyOnly"])
	require.Equal(t, map[string]any{
		"type": "string", "format": "uuid", "enum": []any{"ok", "no"},
	}, info.Parameters["enumOnly"])
	require.Equal(t, map[string]any{
		"allOf":  []any{map[string]any{"type": "string", "format": "uuid"}},
		"format": "date",
	}, info.Parameters["formatted"])
	gotPlain, err := json.Marshal(info.Parameters["plain"])
	require.NoError(t, err)
	require.Equal(t, string(plainBytes), string(gotPlain))
}

// Fails if refInliner.kind takes a target that is not an object for a plain object.
func TestMCPToolInfoKeepsSatisfiableRefs(t *testing.T) {
	info := (&Tool{mcpName: "refs", tool: &mcp.Tool{Name: "call", InputSchema: map[string]any{
		"properties": map[string]any{
			"any":     map[string]any{"$ref": "#/$defs/Anything", "type": "string"},
			"never":   map[string]any{"$ref": "#/$defs/Nothing"},
			"missing": map[string]any{"$ref": "#/$defs/Missing", "type": "string"},
			"json":    map[string]any{"$ref": "#/$defs/JSON"},
			"list":    map[string]any{"$ref": "#/$defs/List"},
		},
		"$defs": map[string]any{
			"Anything": true,
			"Nothing":  false,
			"JSON": map[string]any{"anyOf": []any{
				map[string]any{"type": "string"},
				map[string]any{"type": "array", "items": map[string]any{"$ref": "#/$defs/JSON"}},
			}},
			"List": map[string]any{"type": "array", "items": map[string]any{"$ref": "#/$defs/List"}},
		},
	}}}).Info()
	encoded, err := json.Marshal(info.Parameters)
	require.NoError(t, err)
	require.JSONEq(t, `{
		"any": {"type": "string"},
		"never": {"not": {}},
		"missing": {"type": "string"},
		"json": {"anyOf": [{"type": "string"}, {"type": "array", "items": {}}]},
		"list": {"type": "array", "items": {"type": "array", "items": {}}}
	}`, string(encoded))
}

// Fails if refInliner.kind does not follow a reference to another reference.
func TestMCPToolInfoKeepsKindsOverTheRefBudget(t *testing.T) {
	props := map[string]any{}
	for i := range toolcore.MaxInlinedRefs {
		props[fmt.Sprintf("p%04d", i)] = map[string]any{"$ref": "#/$defs/Alias"}
	}
	props["q-list"] = map[string]any{"$ref": "#/$defs/List"}
	props["q-loop"] = map[string]any{"$ref": "#/$defs/Loop"}
	props["q-union"] = map[string]any{"$ref": "#/$defs/Union"}
	info := (&Tool{mcpName: "refs", tool: &mcp.Tool{Name: "call", InputSchema: map[string]any{
		"properties": props,
		"$defs": map[string]any{
			"Alias":  map[string]any{"$ref": "#/$defs/String"},
			"String": map[string]any{"type": "string"},
			"List":   map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
			"Loop":   map[string]any{"$ref": "#/$defs/Loop"},
			"Union":  map[string]any{"anyOf": []any{map[string]any{"type": "string"}, map[string]any{"type": "null"}}},
		},
	}}}).Info()
	for i := range toolcore.MaxInlinedRefs {
		name := fmt.Sprintf("p%04d", i)
		require.Equal(t, map[string]any{"type": "string"}, info.Parameters[name], name)
	}
	require.Equal(t, map[string]any{"type": "array", "items": map[string]any{}}, info.Parameters["q-list"])
	require.Equal(t, map[string]any{}, info.Parameters["q-loop"])
	require.Equal(t, map[string]any{}, info.Parameters["q-union"])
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

// Fails if refInliner.target returns a plain object when the budget is used up.
func TestMCPToolInfoIsStableOverTheRefBudget(t *testing.T) {
	props := make(map[string]any, toolcore.MaxInlinedRefs+1)
	required := make([]any, 0, toolcore.MaxInlinedRefs+1)
	for i := range toolcore.MaxInlinedRefs + 1 {
		name := fmt.Sprintf("p%04d", i)
		props[name] = map[string]any{"$ref": "#/$defs/String"}
		required = append(required, name)
	}
	tool := &Tool{mcpName: "refs", tool: &mcp.Tool{Name: "call", InputSchema: map[string]any{
		"properties": props,
		"required":   required,
		"$defs":      map[string]any{"String": map[string]any{"type": "string", "minLength": 3, "allOf": []any{map[string]any{"pattern": "x"}}}},
	}}}
	first := tool.Info()
	require.Equal(t, map[string]any{
		"type": "string", "minLength": 3,
		"allOf": []any{map[string]any{"pattern": "x"}},
	}, first.Parameters["p0000"])
	require.Equal(t, map[string]any{"type": "string"}, first.Parameters[fmt.Sprintf("p%04d", toolcore.MaxInlinedRefs)])
	require.Len(t, first.Required, toolcore.MaxInlinedRefs+1)
	for _, requiredName := range required {
		name, ok := requiredName.(string)
		require.True(t, ok)
		property, ok := first.Parameters[name].(map[string]any)
		require.True(t, ok, name)
		require.Equal(t, "string", property["type"], name)
	}
	for range 5 {
		require.Equal(t, first, tool.Info())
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
