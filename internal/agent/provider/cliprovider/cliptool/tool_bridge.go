package cliptool

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync/atomic"

	"charm.land/fantasy"
	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// BridgeTool describes a wire tool and its pinned canonical target. InputSchema
// is the complete MCP input schema, not just the properties map.
type BridgeTool struct {
	WireName      string
	CanonicalName string
	Description   string
	InputSchema   json.RawMessage
}

// ToolBridge belongs to one enclosing invocation. Call owns policy and ingress;
// the provider never adds permission checks or dispatches a legacy substitute.
type ToolBridge interface {
	Tools() []BridgeTool
	Call(context.Context, fantasy.ToolCall) (fantasy.ToolResponse, error)
}

type toolBridgeKey struct{}

// WithToolBridge binds an optional bridge to a trusted invocation context.
// Nothing is read from HTTP headers or arguments to establish this binding.
// A nil bridge preserves the legacy path.
func WithToolBridge(ctx context.Context, bridge ToolBridge) context.Context {
	return context.WithValue(ctx, toolBridgeKey{}, bridge)
}

// bridgeFallback is the R11F (M3) flag-on seam, set ONLY by the agent
// package's batch binding: a stream whose invocation context carries no
// explicit bridge consults it (the batch wiring returns nil when the batch
// runtime is not bound, preserving the legacy no-bridge behaviour).
//
// Atomic: every batch bind stores it (several Apps per process, parallel
// tests) while streams of other Apps read it.
var bridgeFallback atomic.Pointer[func(ctx context.Context) ToolBridge]

// SetBridgeFallback installs the fallback (nil clears it). Production sets it
// from the batch binding; hosts must never set it.
func SetBridgeFallback(f func(ctx context.Context) ToolBridge) {
	if f == nil {
		bridgeFallback.Store(nil)
		return
	}
	bridgeFallback.Store(&f)
}

var webFetch atomic.Pointer[func() fantasy.AgentTool]

// SetWebFetch installs rush's guarded web_fetch for the bridge server. The
// tools package sets it: importing that package from here closes a cycle.
func SetWebFetch(f func() fantasy.AgentTool) { webFetch.Store(&f) }

// WebFetch returns a new web_fetch tool, or nil when none is installed.
func WebFetch() fantasy.AgentTool {
	if f := webFetch.Load(); f != nil {
		return (*f)()
	}
	return nil
}

func InvocationToolBridge(ctx context.Context) ToolBridge {
	if bridge, _ := ctx.Value(toolBridgeKey{}).(ToolBridge); bridge != nil {
		return bridge
	}
	if fallback := bridgeFallback.Load(); fallback != nil {
		return (*fallback)(ctx)
	}
	return nil
}

// bridgeRequestContext keeps request cancellation but only trusted invocation
// values. In particular HTTP middleware cannot supply owner or policy identity.
type bridgeRequestContext struct {
	context.Context
	invocation context.Context
}

func (c bridgeRequestContext) Value(key any) any { return c.invocation.Value(key) }

// NewBridgeRequestContext builds the invocation-trusted request context used
// by bridge tool callbacks: request cancellation is kept, HTTP/transport
// values are not forwarded. Exported for the white-box tests of the MCP host
// package (clipmcp); production code only constructs it via RegisterBridgeTools.
func NewBridgeRequestContext(request, invocation context.Context) context.Context {
	return bridgeRequestContext{Context: request, invocation: invocation}
}

// BridgeEmitters decouples bridge tool registration from the MCP host's
// event channel: the host package (clipmcp) owns mcpToolEvent and its
// emit helpers, cliptool only needs to forward start/end notifications.
type BridgeEmitters struct {
	Start func(id, name, inputJSON string)
	End   func(id string)
}

func RegisterBridgeTools(invocation context.Context, srv *mcp.Server, bridge ToolBridge, emitters BridgeEmitters) error {
	// A bridge that could not be built fails the server start.
	if refused, ok := bridge.(interface{ Refusal() error }); ok {
		return fmt.Errorf("cliprovider: tool bridge refused: %w", refused.Refusal())
	}
	tools := bridge.Tools()
	seen := make(map[string]bool, len(tools))
	// Validate the whole advertisement before registering any callbacks.
	for _, tool := range tools {
		if tool.WireName == "" || tool.CanonicalName == "" || seen[tool.WireName] {
			return fmt.Errorf("cliprovider: invalid or duplicate bridge tool %q", tool.WireName)
		}
		var schema map[string]any
		if err := json.Unmarshal(tool.InputSchema, &schema); err != nil || schema["type"] != "object" {
			return fmt.Errorf("cliprovider: bridge tool %q requires a full object schema", tool.WireName)
		}
		seen[tool.WireName] = true
	}
	for _, tool := range tools {
		schema := append(json.RawMessage(nil), tool.InputSchema...)
		srv.AddTool(&mcp.Tool{Name: tool.WireName, Description: tool.Description, InputSchema: schema},
			func(request context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				ctx, cancel := context.WithCancel(bridgeRequestContext{Context: request, invocation: invocation})
				stop := context.AfterFunc(invocation, cancel)
				defer stop()
				defer cancel()
				if err := invocation.Err(); err != nil {
					return nil, err
				}
				id := uuid.New().String()
				input := string(req.Params.Arguments)
				emitters.Start(id, tool.WireName, input)
				defer emitters.End(id)
				response, err := bridge.Call(ctx, fantasy.ToolCall{ID: id, Name: tool.CanonicalName, Input: input})
				if err != nil {
					return nil, err
				}
				return BridgeMCPResult(response)
			})
	}
	return nil
}

func BridgeMCPResult(response fantasy.ToolResponse) (*mcp.CallToolResult, error) {
	result := &mcp.CallToolResult{IsError: response.IsError}
	switch response.Type {
	case "text":
		result.Content = []mcp.Content{&mcp.TextContent{Text: response.Content}}
	case "image", "media":
		if strings.HasPrefix(response.MediaType, "image/") {
			result.Content = []mcp.Content{&mcp.ImageContent{Data: append([]byte(nil), response.Data...), MIMEType: response.MediaType}}
		} else if response.Type == "media" && strings.HasPrefix(response.MediaType, "audio/") {
			result.Content = []mcp.Content{&mcp.AudioContent{Data: append([]byte(nil), response.Data...), MIMEType: response.MediaType}}
		} else {
			return nil, fmt.Errorf("cliprovider: unsupported bridge media %q (%s)", response.MediaType, response.Type)
		}
		if response.Content != "" {
			result.Content = append([]mcp.Content{&mcp.TextContent{Text: response.Content}}, result.Content...)
		}
	default:
		return nil, fmt.Errorf("cliprovider: unsupported bridge response type %q", response.Type)
	}
	return result, nil
}
