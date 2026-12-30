package mcp

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"log/slog"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/PHPCraftdream/rush/internal/agent/tools/mcp/textadmission"
	"github.com/PHPCraftdream/rush/internal/config"
	"github.com/PHPCraftdream/rush/internal/kit/sync/csync"
	"github.com/PHPCraftdream/rush/internal/kit/sync/pubsub"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type Tool = mcp.Tool

// ToolResult represents the result of running an MCP tool.
type ToolResult = textadmission.ToolResult

// TextAdmission streams decoded text into the caller's pre-persistence owner,
// bounding additional renderer capture (not the SDK's allocated result or
// transport JSON); media and structured content use the companion streaming.
type TextAdmission = textadmission.TextAdmission

// WithTextAdmission attaches text admission to ctx.
func WithTextAdmission(ctx context.Context, admission TextAdmission) context.Context {
	return textadmission.WithTextAdmission(ctx, admission)
}

var allTools = csync.NewMap[string, []*Tool]()

// Tools returns all available MCP tools.
func Tools() iter.Seq2[string, []*Tool] {
	return allTools.Seq2()
}

// Tools returns all available MCP tools.
// A nil receiver resolves the process-current owner exactly like the
// package-level Tools function, so callers holding an optional owner can call
// the method unconditionally.
func (o *Owner) Tools() iter.Seq2[string, []*Tool] {
	if o == nil {
		return Tools()
	}
	// The registry data is shared name-keyed state; owner-scoping of reads
	// happens through IsConfigured filtering at consumers.
	return Tools()
}

// GetServerToolNames returns the names of all tools registered for the given server.
func GetServerToolNames(name string) []string {
	tools, ok := allTools.Get(name)
	if !ok {
		return nil
	}
	names := make([]string, 0, len(tools))
	for _, t := range tools {
		names = append(names, t.Name)
	}
	return names
}

// GetServerToolNames returns the names of all tools registered for the given
// server.
// A nil receiver resolves the process-current owner exactly like the
// package-level GetServerToolNames function, so callers holding an optional
// owner can call the method unconditionally.
func (o *Owner) GetServerToolNames(name string) []string {
	if o == nil {
		return GetServerToolNames(name)
	}
	// The registry data is shared name-keyed state; owner-scoping of reads
	// happens through IsConfigured filtering at consumers.
	return GetServerToolNames(name)
}

// RunTool runs an MCP tool with the given input parameters.
func RunTool(ctx context.Context, cfg *config.ConfigStore, name, toolName string, input string) (ToolResult, error) {
	return runTool(ctx, currentOwner(), cfg, name, toolName, input)
}

func runTool(ctx context.Context, o *Owner, cfg *config.ConfigStore, name, toolName, input string) (ToolResult, error) {
	var args map[string]json.RawMessage
	if err := json.Unmarshal([]byte(input), &args); err != nil {
		return ToolResult{}, fmt.Errorf("error parsing parameters: %s", err)
	}

	lease, err := getOrRenewClientForOwner(o, ctx, cfg, name)
	if err != nil {
		return ToolResult{}, err
	}
	defer lease.close()
	result, err := lease.session.CallTool(lease.ctx, &mcp.CallToolParams{
		Name:      toolName,
		Arguments: args,
	})
	if err != nil {
		return ToolResult{}, err
	}

	// A structured-only reply becomes text, so admission bounds it too.
	if len(result.Content) == 0 && result.StructuredContent != nil {
		data, err := json.Marshal(result.StructuredContent)
		if err != nil {
			return ToolResult{}, fmt.Errorf("encoding structured content: %w", err)
		}
		result.Content = []mcp.Content{&mcp.TextContent{Text: string(data)}}
		result.StructuredContent = nil
	}

	// Spill oversized media to temp files, replacing each with a text pointer.
	if err := spillOversizedMedia(result); err != nil {
		return ToolResult{}, err
	}

	if admitted, handled, err := textadmission.AdmitToolText(ctx, result); handled {
		return admitted, err
	}
	if len(result.Content) == 0 {
		return ToolResult{Type: "text", Content: "", IsError: result.IsError}, nil
	}
	return convertToolResult(ctx, result)
}

// convertToolResult converts a non-empty CallToolResult into a ToolResult.
// The textual companion streams through admission when present; otherwise
// oversized text is spilled to a temp file with a pointer, not joined.
func convertToolResult(ctx context.Context, result *mcp.CallToolResult) (ToolResult, error) {
	var textParts []string
	var filtered []mcp.Content
	var imageData []byte
	var imageMimeType string
	var audioData []byte
	var audioMimeType string

	for _, v := range result.Content {
		switch content := v.(type) {
		case *mcp.TextContent:
			textParts = append(textParts, content.Text)
			filtered = append(filtered, content)
		case *mcp.ImageContent:
			if imageData == nil {
				imageData = content.Data
				imageMimeType = content.MIMEType
			}
		case *mcp.AudioContent:
			if audioData == nil {
				audioData = content.Data
				audioMimeType = content.MIMEType
			}
		default:
			text := fmt.Sprintf("%v", v)
			textParts = append(textParts, text)
			filtered = append(filtered, &mcp.TextContent{Text: text})
		}
	}

	var structuredText string
	if result.StructuredContent != nil {
		data, err := json.Marshal(result.StructuredContent)
		if err != nil {
			return ToolResult{}, fmt.Errorf("encoding structured content: %w", err)
		}
		structuredText = string(data)
	}

	companion := &mcp.CallToolResult{IsError: result.IsError, Content: filtered}
	if structuredText != "" {
		companion.Content = append(slices.Clone(filtered), &mcp.TextContent{Text: structuredText})
	}

	var textContent string
	if admitted, handled, err := textadmission.AdmitToolText(ctx, companion); handled {
		if err != nil {
			return ToolResult{}, err
		}
		textContent = admitted.Content
	} else {
		parts := textParts
		if structuredText != "" {
			parts = append(slices.Clone(textParts), structuredText)
		}
		total := -1
		for _, part := range parts {
			total += len(part) + 1
		}
		if total > oversizedTextLimit {
			if textContent, err = spillOversizedText(parts); err != nil {
				return ToolResult{}, err
			}
		} else {
			textContent = strings.Join(parts, "\n")
		}
	}

	// We need to make sure the data is base64
	// when using something like docker + playwright the data was not returned correctly.
	if imageData != nil {
		return ToolResult{
			IsError:   result.IsError,
			Type:      "image",
			Content:   textContent,
			Data:      ensureRawBytes(imageData),
			MediaType: imageMimeType,
		}, nil
	}

	if audioData != nil {
		return ToolResult{
			IsError:   result.IsError,
			Type:      "media",
			Content:   textContent,
			Data:      ensureRawBytes(audioData),
			MediaType: audioMimeType,
		}, nil
	}

	return ToolResult{
		IsError: result.IsError,
		Type:    "text",
		Content: textContent,
	}, nil
}

// RunTool runs an MCP tool with the given input parameters.
// A nil receiver resolves the process-current owner exactly like the
// package-level RunTool function, so callers holding an optional owner can
// call the method unconditionally.
func (o *Owner) RunTool(ctx context.Context, cfg *config.ConfigStore, name, toolName string, input string) (ToolResult, error) {
	if o == nil {
		return RunTool(ctx, cfg, name, toolName, input)
	}
	return runTool(ctx, o, cfg, name, toolName, input)
}

// RefreshTools gets the updated list of tools from the MCP and updates the
// global state.
func RefreshTools(ctx context.Context, cfg *config.ConfigStore, name string) {
	lease, err := currentClientLease(ctx, name, cfg)
	if err != nil {
		slog.Warn("Refresh tools: no session", "name", name)
		return
	}
	defer lease.close()

	tools, err := getTools(lease.ctx, lease.session)
	if err != nil {
		var counts Counts
		lease.publishIfCurrent(lease.ctx, func() {
			previous, _ := states.Get(name)
			counts = previous.Counts
			setState(name, StateError, err, lease.session, counts)
		}, func() {
			publishStateEvent(name, StateError, err, counts)
		})
		return
	}

	var counts Counts
	lease.publishIfCurrent(lease.ctx, func() {
		toolCount := updateTools(cfg, name, tools)
		prev, _ := states.Get(name)
		prev.Counts.Tools = toolCount
		counts = prev.Counts
		setState(name, StateConnected, nil, lease.session, counts)
	}, func() {
		publishStateEvent(name, StateConnected, nil, counts)
	})
}

// RefreshTools gets the updated list of tools from the MCP and updates the
// global state.
// A nil receiver resolves the process-current owner exactly like the
// package-level RefreshTools function, so callers holding an optional owner
// can call the method unconditionally.
func (o *Owner) RefreshTools(ctx context.Context, cfg *config.ConfigStore, name string) {
	if o == nil {
		RefreshTools(ctx, cfg, name)
		return
	}
	lease, err := currentClientLeaseForOwner(o, ctx, name, cfg)
	if err != nil {
		slog.Warn("Refresh tools: no session", "name", name)
		return
	}
	defer lease.close()

	tools, err := getTools(lease.ctx, lease.session)
	if err != nil {
		var counts Counts
		lease.publishIfCurrent(lease.ctx, func() {
			previous, _ := states.Get(name)
			counts = previous.Counts
			setState(name, StateError, err, lease.session, counts)
		}, func() {
			publishStateEvent(name, StateError, err, counts)
		})
		return
	}

	var counts Counts
	lease.publishIfCurrent(lease.ctx, func() {
		toolCount := updateTools(cfg, name, tools)
		prev, _ := states.Get(name)
		prev.Counts.Tools = toolCount
		counts = prev.Counts
		setState(name, StateConnected, nil, lease.session, counts)
	}, func() {
		publishStateEvent(name, StateConnected, nil, counts)
	})
}

func refreshTools(ctx context.Context, cfg *config.ConfigStore, name string, admission *serverAdmission) {
	lease, err := currentClientLeaseFor(ctx, name, admission)
	if err != nil {
		return
	}
	defer lease.close()

	tools, err := getTools(lease.ctx, lease.session)
	if err != nil {
		var counts Counts
		lease.publishIfCurrent(lease.ctx, func() {
			previous, _ := states.Get(name)
			counts = previous.Counts
			setState(name, StateError, err, lease.session, counts)
		}, func() {
			publishStateEvent(name, StateError, err, counts)
		})
		return
	}
	var counts Counts
	lease.publishIfCurrent(lease.ctx, func() {
		toolCount := updateTools(cfg, name, tools)
		prev, _ := states.Get(name)
		prev.Counts.Tools = toolCount
		counts = prev.Counts
		setState(name, StateConnected, nil, lease.session, counts)
	}, func() {
		broker.Publish(pubsub.UpdatedEvent, Event{
			Type: EventStateChanged, Name: name, State: StateConnected, Counts: counts,
		})
	})
}

func getTools(ctx context.Context, session *ClientSession) ([]*Tool, error) {
	// Always call ListTools to get the actual available tools.
	// The InitializeResult Capabilities.Tools field may be an empty object {},
	// which is valid per MCP spec, but we still need to call ListTools to discover tools.
	var tools []*Tool
	for tool, err := range session.Tools(ctx, &mcp.ListToolsParams{}) {
		if err != nil {
			return nil, err
		}
		tools = append(tools, tool)
	}
	return tools, nil
}

func updateTools(cfg *config.ConfigStore, name string, tools []*Tool) int {
	mcpCfg, ok := cfg.MCPConfig(name)
	if ok {
		tools = filterTools(mcpCfg, tools)
	}
	if len(tools) == 0 {
		allTools.Del(name)
		return 0
	}
	allTools.Set(name, tools)
	return len(tools)
}

// filterTools filters tools based on enabled_tools (allow list) and
// disabled_tools (deny list) from the MCP config.
func filterTools(mcpCfg config.MCPConfig, tools []*Tool) []*Tool {
	if len(mcpCfg.EnabledTools) > 0 {
		filtered := make([]*Tool, 0, len(mcpCfg.EnabledTools))
		for _, tool := range tools {
			if slices.Contains(mcpCfg.EnabledTools, tool.Name) {
				filtered = append(filtered, tool)
			}
		}
		tools = filtered
	}

	if len(mcpCfg.DisabledTools) > 0 {
		filtered := make([]*Tool, 0, len(tools))
		for _, tool := range tools {
			if !slices.Contains(mcpCfg.DisabledTools, tool.Name) {
				filtered = append(filtered, tool)
			}
		}
		tools = filtered
	}

	return tools
}

// ensureRawBytes normalizes MCP media data into raw binary bytes.
//
// The MCP Go SDK's json.Unmarshal normally base64-decodes
// ImageContent.Data into raw bytes automatically. However, some MCP
// transports (notably Docker over stdio) can deliver data in
// unexpected formats. This function handles both cases:
//
//   - If data looks like a valid base64 string (ASCII-only, decodable)
//     it is decoded and the raw bytes are returned.
//   - If data is already raw binary (contains bytes > 127) it is
//     returned as-is.
func ensureRawBytes(data []byte) []byte {
	if len(data) == 0 {
		return data
	}

	normalized := normalizeBase64Input(data)
	if decoded, ok := decodeBase64(normalized); ok {
		return decoded
	}

	// Already raw binary — return unchanged.
	return data
}

func normalizeBase64Input(data []byte) []byte {
	normalized := strings.Join(strings.Fields(string(data)), "")
	return []byte(normalized)
}

func decodeBase64(data []byte) ([]byte, bool) {
	if len(data) == 0 {
		return data, true
	}

	for _, b := range data {
		if b > 127 {
			return nil, false
		}
	}

	s := string(data)
	decoded, err := base64.StdEncoding.DecodeString(s)
	if err == nil {
		return decoded, true
	}
	decoded, err = base64.RawStdEncoding.DecodeString(s)
	if err == nil {
		return decoded, true
	}
	return nil, false
}

type Resource = mcp.Resource

type ResourceContents = mcp.ResourceContents

var allResources = csync.NewMap[string, []*Resource]()

var resourcesBeforePublishHook struct {
	sync.Mutex
	fn func()
}

func runResourcesBeforePublishHook() {
	resourcesBeforePublishHook.Lock()
	hook := resourcesBeforePublishHook.fn
	resourcesBeforePublishHook.Unlock()
	if hook != nil {
		hook()
	}
}

// Resources returns all available MCP resources.
func Resources() iter.Seq2[string, []*Resource] {
	return allResources.Seq2()
}

// Resources returns all available MCP resources.
// A nil receiver resolves the process-current owner exactly like the
// package-level Resources function, so callers holding an optional owner can
// call the method unconditionally.
func (o *Owner) Resources() iter.Seq2[string, []*Resource] {
	if o == nil {
		return Resources()
	}
	// The registry data is shared name-keyed state; owner-scoping of reads
	// happens through IsConfigured filtering at consumers.
	return Resources()
}

// ListResources returns the current resources for an MCP server.
func ListResources(ctx context.Context, cfg *config.ConfigStore, name string) ([]*Resource, error) {
	lease, err := getOrRenewClient(ctx, cfg, name)
	if err != nil {
		return nil, err
	}
	defer lease.close()

	resources, err := getResources(lease.ctx, lease.session)
	if err != nil {
		return nil, err
	}

	var counts Counts
	lease.publishIfCurrent(lease.ctx, func() {
		resourceCount := updateResources(name, resources)
		prev, _ := states.Get(name)
		prev.Counts.Resources = resourceCount
		counts = prev.Counts
		setState(name, StateConnected, nil, lease.session, counts)
	}, func() {
		publishStateEvent(name, StateConnected, nil, counts)
	})
	return resources, nil
}

// ListResources returns the current resources for an MCP server.
// A nil receiver resolves the process-current owner exactly like the
// package-level ListResources function, so callers holding an optional owner
// can call the method unconditionally.
func (o *Owner) ListResources(ctx context.Context, cfg *config.ConfigStore, name string) ([]*Resource, error) {
	if o == nil {
		return ListResources(ctx, cfg, name)
	}
	lease, err := getOrRenewClientForOwner(o, ctx, cfg, name)
	if err != nil {
		return nil, err
	}
	defer lease.close()

	resources, err := getResources(lease.ctx, lease.session)
	if err != nil {
		return nil, err
	}

	var counts Counts
	lease.publishIfCurrent(lease.ctx, func() {
		resourceCount := updateResources(name, resources)
		prev, _ := states.Get(name)
		prev.Counts.Resources = resourceCount
		counts = prev.Counts
		setState(name, StateConnected, nil, lease.session, counts)
	}, func() {
		publishStateEvent(name, StateConnected, nil, counts)
	})
	return resources, nil
}

// ReadResource reads the contents of a resource from an MCP server.
func ReadResource(ctx context.Context, cfg *config.ConfigStore, name, uri string) ([]*ResourceContents, error) {
	lease, err := getOrRenewClient(ctx, cfg, name)
	if err != nil {
		return nil, err
	}
	defer lease.close()
	result, err := lease.session.ReadResource(lease.ctx, &mcp.ReadResourceParams{URI: uri})
	if err != nil {
		return nil, err
	}
	return result.Contents, nil
}

// ReadResource reads the contents of a resource from an MCP server.
// A nil receiver resolves the process-current owner exactly like the
// package-level ReadResource function, so callers holding an optional owner
// can call the method unconditionally.
func (o *Owner) ReadResource(ctx context.Context, cfg *config.ConfigStore, name, uri string) ([]*ResourceContents, error) {
	if o == nil {
		return ReadResource(ctx, cfg, name, uri)
	}
	lease, err := getOrRenewClientForOwner(o, ctx, cfg, name)
	if err != nil {
		return nil, err
	}
	defer lease.close()
	result, err := lease.session.ReadResource(lease.ctx, &mcp.ReadResourceParams{URI: uri})
	if err != nil {
		return nil, err
	}
	return result.Contents, nil
}

// RefreshResources gets the updated list of resources from the MCP and updates the
// global state.
func RefreshResources(ctx context.Context, name string) {
	lease, err := currentClientLease(ctx, name)
	if err != nil {
		slog.Warn("Refresh resources: no session", "name", name)
		return
	}
	defer lease.close()

	resources, err := getResources(lease.ctx, lease.session)
	if err != nil {
		var counts Counts
		lease.publishIfCurrent(lease.ctx, func() {
			previous, _ := states.Get(name)
			counts = previous.Counts
			setState(name, StateError, err, lease.session, counts)
		}, func() {
			publishStateEvent(name, StateError, err, counts)
		})
		return
	}

	runResourcesBeforePublishHook()
	var counts Counts
	lease.publishIfCurrent(lease.ctx, func() {
		resourceCount := updateResources(name, resources)
		prev, _ := states.Get(name)
		prev.Counts.Resources = resourceCount
		counts = prev.Counts
		setState(name, StateConnected, nil, lease.session, counts)
	}, func() {
		publishStateEvent(name, StateConnected, nil, counts)
	})
}

// RefreshResources gets the updated list of resources from the MCP and updates
// the global state.
// A nil receiver resolves the process-current owner exactly like the
// package-level RefreshResources function, so callers holding an optional
// owner can call the method unconditionally.
func (o *Owner) RefreshResources(ctx context.Context, name string) {
	if o == nil {
		RefreshResources(ctx, name)
		return
	}
	lease, err := currentClientLeaseForOwner(o, ctx, name)
	if err != nil {
		slog.Warn("Refresh resources: no session", "name", name)
		return
	}
	defer lease.close()

	resources, err := getResources(lease.ctx, lease.session)
	if err != nil {
		var counts Counts
		lease.publishIfCurrent(lease.ctx, func() {
			previous, _ := states.Get(name)
			counts = previous.Counts
			setState(name, StateError, err, lease.session, counts)
		}, func() {
			publishStateEvent(name, StateError, err, counts)
		})
		return
	}

	runResourcesBeforePublishHook()
	var counts Counts
	lease.publishIfCurrent(lease.ctx, func() {
		resourceCount := updateResources(name, resources)
		prev, _ := states.Get(name)
		prev.Counts.Resources = resourceCount
		counts = prev.Counts
		setState(name, StateConnected, nil, lease.session, counts)
	}, func() {
		publishStateEvent(name, StateConnected, nil, counts)
	})
}

func refreshResources(name string, admission *serverAdmission) {
	lease, err := currentClientLeaseFor(admission.ctx, name, admission)
	if err != nil {
		return
	}
	defer lease.close()
	resources, err := getResources(lease.ctx, lease.session)
	if err != nil {
		lease.publishIfCurrent(lease.ctx, func() {
			previous, _ := states.Get(name)
			setState(name, StateError, err, lease.session, previous.Counts)
		}, func() {
			previous, _ := states.Get(name)
			publishStateEvent(name, StateError, err, previous.Counts)
		})
		return
	}
	var counts Counts
	lease.publishIfCurrent(lease.ctx, func() {
		resourceCount := updateResources(name, resources)
		prev, _ := states.Get(name)
		prev.Counts.Resources = resourceCount
		counts = prev.Counts
		setState(name, StateConnected, nil, lease.session, counts)
	}, func() {
		broker.Publish(pubsub.UpdatedEvent, Event{
			Type: EventStateChanged, Name: name, State: StateConnected, Counts: counts,
		})
	})
}

func getResources(ctx context.Context, c *ClientSession) ([]*Resource, error) {
	if c.InitializeResult().Capabilities.Resources == nil {
		return nil, nil
	}
	var resources []*Resource
	for resource, err := range c.Resources(ctx, &mcp.ListResourcesParams{}) {
		if err != nil {
			// Handle "Method not found" errors from MCP servers that don't support resources/list.
			if isMethodNotFoundError(err) {
				slog.Warn("MCP server does not support resources/list", "error", err)
				return nil, nil
			}
			return nil, err
		}
		resources = append(resources, resource)
	}
	return resources, nil
}

// isMethodNotFoundError checks if the error is a JSON-RPC "Method not found" error.
func isMethodNotFoundError(err error) bool {
	var rpcErr *jsonrpc.Error
	return errors.As(err, &rpcErr) && rpcErr != nil && rpcErr.Code == jsonrpc.CodeMethodNotFound
}

func updateResources(name string, resources []*Resource) int {
	if len(resources) == 0 {
		allResources.Del(name)
		return 0
	}
	allResources.Set(name, resources)
	return len(resources)
}

var (
	errNoSession = errors.New("not available")
	errTimedOut  = errors.New("timed out")
)

// reconnectPause spaces attempts to restore a server that has no session.
const reconnectPause = 10 * time.Second

type reconnectAttempt struct {
	done     chan struct{}
	finished time.Time
}

// countCall counts a lease in s.calls until the returned release runs.
func (s *ClientSession) countCall(release func()) func() {
	s.calls.Add(1)
	return func() {
		s.calls.Add(-1)
		release()
	}
}

// busyUnanswered reports a ping that got no answer while calls are running,
// which does not mean the server is dead.
func (s *ClientSession) busyUnanswered(pingErr error) bool {
	return errors.Is(pingErr, errTimedOut) && s.calls.Load() > 0
}

// reconnect initializes a failed server that has no session, one attempt at a
// time per name. It reports whether the caller should look for a session again.
func (o *Owner) reconnect(ctx context.Context, cfg *config.ConfigStore, name string) bool {
	if o == nil {
		return false
	}
	lifecycleMu.Lock()
	attempt := o.reconnects[name]
	if attempt != nil {
		select {
		case <-attempt.done:
		default:
			lifecycleMu.Unlock()
			select {
			case <-attempt.done:
				return true
			case <-ctx.Done():
				return false
			}
		}
	}
	info, _ := states.Get(name)
	if info.State != StateError || (attempt != nil && time.Since(attempt.finished) < reconnectPause) {
		lifecycleMu.Unlock()
		return false
	}
	attempt = &reconnectAttempt{done: make(chan struct{})}
	if o.reconnects == nil {
		o.reconnects = make(map[string]*reconnectAttempt)
	}
	o.reconnects[name] = attempt
	lifecycleMu.Unlock()

	err := initializeSingleForOwner(o, ctx, name, cfg)

	lifecycleMu.Lock()
	// A canceled caller says nothing about the server, so it starts no pause.
	if ctx.Err() == nil {
		attempt.finished = time.Now()
	}
	close(attempt.done)
	lifecycleMu.Unlock()
	if err != nil {
		slog.Warn("MCP reconnect failed", "name", name, "error", err)
	}
	return err == nil
}

const oversizedMediaLimit = 200 * 1024

const oversizedTextLimit = 30000

func spillOversizedMedia(result *mcp.CallToolResult) error {
	for i, v := range result.Content {
		var data []byte
		var mime, kind string
		switch content := v.(type) {
		case *mcp.ImageContent:
			data, mime, kind = ensureRawBytes(content.Data), content.MIMEType, "image"
		case *mcp.AudioContent:
			data, mime, kind = ensureRawBytes(content.Data), content.MIMEType, "audio"
		default:
			continue
		}
		if len(data) <= oversizedMediaLimit {
			continue
		}
		path, _, err := writeTempFile("mcp-media-*.bin", bytes.NewReader(data))
		if err != nil {
			return fmt.Errorf("saving oversized %s: %w", kind, err)
		}
		result.Content[i] = &mcp.TextContent{
			Text: fmt.Sprintf("[%s saved to file: %s (type: %s, %d bytes)]", kind, path, mime, len(data)),
		}
	}
	return nil
}

func spillOversizedText(parts []string) (string, error) {
	readers := make([]io.Reader, 0, 2*len(parts)-1)
	for i, part := range parts {
		if i > 0 {
			readers = append(readers, strings.NewReader("\n"))
		}
		readers = append(readers, strings.NewReader(part))
	}
	path, total, err := writeTempFile("mcp-output-*.txt", io.MultiReader(readers...))
	if err != nil {
		return "", fmt.Errorf("saving oversized output: %w", err)
	}
	return fmt.Sprintf("[output saved to file: %s (%d bytes)]", path, total), nil
}

func writeTempFile(pattern string, src io.Reader) (string, int64, error) {
	f, err := os.CreateTemp("", pattern)
	if err != nil {
		return "", 0, err
	}
	path, total := f.Name(), int64(0)
	fail := func(err error) (string, int64, error) {
		f.Close()
		os.Remove(path)
		return "", 0, err
	}
	n, err := io.Copy(f, src)
	total += n
	if err != nil {
		return fail(err)
	}
	if err := f.Close(); err != nil {
		return fail(err)
	}
	return path, total, nil
}
