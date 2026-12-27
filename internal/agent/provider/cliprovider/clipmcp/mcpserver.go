package clipmcp

// rushMCPServer starts an in-process MCP HTTP server that exposes rush's
// core tools (bash, view, write, edit, glob, grep) to an external CLI process
// (e.g. the claude CLI). Each server instance generates a random Bearer token
// so only the CLI process spawned by rush can connect.
//
// Usage:
//  1. Create the server with newRushMCPServer.
//  2. Write mcpConfigFile() to a temp file and pass it to the claude CLI via
//     the --mcp-config flag.
//  3. Call stop() when the CLI process exits to free the port.

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"strings"
	"time"

	"charm.land/fantasy"
	"github.com/PHPCraftdream/rush/internal/agent/provider/cliprovider/clipspec"
	"github.com/PHPCraftdream/rush/internal/agent/provider/cliprovider/cliptool"
	"github.com/PHPCraftdream/rush/internal/agent/safety/permission"
	session "github.com/PHPCraftdream/rush/internal/session/service"
	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// MCPToolEvent is emitted by the MCP server when a tool call starts or ends.
// id is a UUID; name is non-empty for start events, empty for end events.
type MCPToolEvent struct {
	ID    string
	Name  string // non-empty = start event; empty = end event
	Input string // JSON-encoded input (start events only)
}

// rushMCPServer is an in-process MCP HTTP server with token auth.
// The token is accepted via Authorization: Bearer header (Claude CLI)
// or as a ?token= query parameter (Qwen CLI, which cannot set headers).
type RushMCPServer struct {
	addr    string // "127.0.0.1:PORT"
	token   string
	httpSrv *http.Server
	// toolCh receives tool-call notifications from MCP handlers so the
	// Stream scan loop can emit ToolInputStart/Delta/End stream parts.
	toolCh chan MCPToolEvent
	// delegates: the turn's `agent` tool is served.
	delegates bool
}

// Delegates reports that the server offers the turn's `agent` tool.
func (s *RushMCPServer) Delegates() bool { return s != nil && s.delegates }

// Stop shuts down the HTTP server.
func (s *RushMCPServer) Stop() {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := s.httpSrv.Shutdown(ctx); err != nil {
		slog.Debug("cliprovider: MCP server shutdown error", "err", err)
	}
}

// MCPConfigJSON returns the JSON bytes of the MCP server config suitable for
// writing to a temp file and passing to the claude CLI via --mcp-config.
func (s *RushMCPServer) MCPConfigJSON() ([]byte, error) {
	cfg := map[string]any{
		"mcpServers": map[string]any{
			"rush": map[string]any{
				"type": "http",
				"url":  "http://" + s.addr + "/mcp",
				// Also lifts claude's 5-minute idle limit on HTTP servers.
				"timeout": mcpToolTimeoutMS,
				"headers": map[string]string{
					"Authorization": "Bearer " + s.token,
				},
			},
		},
	}
	return json.MarshalIndent(cfg, "", "  ")
}

// mcpURL returns the URL with the token embedded as a query parameter,
// for clients (e.g. qwen CLI) that cannot set custom HTTP headers.
func (s *RushMCPServer) mcpURL() string {
	return "http://" + s.addr + "/mcp?token=" + s.token
}

// newRushMCPServer starts a local MCP HTTP server and returns it.
// The server exposes rush's core tools; each tool call goes through
// perms.Request before execution so rush's permission dialog appears.
// The token is accepted via Authorization: Bearer header OR ?token= query param.
// If token is empty a cryptographically random one is generated.
// sessions and sessionID are used by the todos tool to persist task updates.
func NewRushMCPServer(ctx context.Context, perms permission.Service, sessions session.Service, sessionID string, workingDir string, token string, mcpProxy ExternalMCPProxy) (*RushMCPServer, error) {
	policy, constrained := ToolPolicyFrom(ctx)
	bridge := invocationToolBridge(ctx)
	if bridge == nil && perms != nil && sessionID == "" {
		return nil, fmt.Errorf("cliprovider: MCP server requires a session ID when permissions are enabled")
	}
	// A constrained call without a bridge registers no external tool.
	if bridge == nil && policy.AllowsExternalMCP() && mcpProxy != nil && len(mcpProxy.ListTools()) > 0 {
		return nil, errors.New("cliprovider: constrained external MCP tools are unavailable without a pinned bridge")
	}

	if token == "" {
		// 32-byte random token → 64-char hex string.
		tokenBytes := make([]byte, 32)
		if _, err := rand.Read(tokenBytes); err != nil {
			return nil, fmt.Errorf("cliprovider: generate MCP token: %w", err)
		}
		token = hex.EncodeToString(tokenBytes)
	}

	srv := mcp.NewServer(&mcp.Implementation{
		Name:    "rush",
		Title:   "Rush",
		Version: "1.0",
	}, nil)

	trackToolCalls(srv, clipspec.ToolTrackerFrom(ctx))

	toolCh := make(chan MCPToolEvent, 32)
	emitters := cliptool.BridgeEmitters{
		Start: func(id, name, inputJSON string) { emitToolStart(toolCh, id, name, inputJSON) },
		End:   func(id string) { emitToolEnd(toolCh, id) },
	}
	var delegation ToolBridge
	if bridge != nil {
		if err := cliptool.RegisterBridgeTools(ctx, srv, bridge, emitters); err != nil {
			return nil, err
		}
	} else {
		registerMCPTools(ctx, srv, perms, sessions, sessionID, workingDir, toolCh, policy, constrained)
		var externalTools map[string]cliptool.BridgeTool
		if mcpProxy != nil && !constrained {
			externalTools = make(map[string]cliptool.BridgeTool)
			registerExternalMCPTools(ctx, srv, perms, sessionID, workingDir, mcpProxy, toolCh, externalTools)
		}
		// The bridge observes only native and external calls, never delegation.
		if preToolUse := cliptool.PreToolUseFrom(ctx); preToolUse != nil {
			// Hooks match the name the turn's own tool has.
			fetchName := webFetchToolName
			if cliptool.TurnAllowsTool(ctx, "fetch") {
				fetchName = "fetch"
			}
			if err := installCLIBridgeMiddleware(srv, preToolUse, externalTools, fetchName); err != nil {
				return nil, err
			}
		}
		// A pinned bridge belongs to a sub-agent, which never delegates.
		if delegation = cliptool.TurnDelegation(ctx); delegation != nil {
			if err := cliptool.RegisterBridgeTools(ctx, srv, delegation, emitters); err != nil {
				return nil, err
			}
		}
	}

	rejectOversizedToolArguments(srv)

	rawHandler := mcp.NewStreamableHTTPHandler(
		func(*http.Request) *mcp.Server { return srv },
		&mcp.StreamableHTTPOptions{
			// Stateless mode: each POST creates a temporary session.
			// Simple and sufficient for single-agent CLI use.
			Stateless: true,
			// The SDK's own default is 4 MiB, below the cap this bridge means.
			MaxRequestBodyBytes: maxBridgeBodyBytes,
		},
	)

	// Auth middleware: accept token via Authorization header or ?token= query param.
	bearer := "Bearer " + token
	handler := bridgeBodyLimit(maxBridgeBodyBytes, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != bearer && r.URL.Query().Get("token") != token {
			slog.Debug("cliprovider: MCP request rejected — bad token",
				"remote", r.RemoteAddr, "path", r.URL.Path)
			http.Error(w, "Unauthorized", http.StatusUnauthorized)
			return
		}
		slog.Debug("cliprovider: MCP request", "method", r.Method, "path", r.URL.Path)
		rawHandler.ServeHTTP(w, r)
	}))

	var lc net.ListenConfig
	ln, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("cliprovider: start MCP listener: %w", err)
	}

	httpSrv := &http.Server{Handler: http.StripPrefix("/mcp", handler)}
	go func() {
		if err := httpSrv.Serve(ln); err != nil && err != http.ErrServerClosed {
			slog.Debug("cliprovider: MCP server stopped", "err", err)
		}
	}()

	addr := ln.Addr().String()
	slog.Info("cliprovider: MCP server started", "addr", addr)
	return &RushMCPServer{
		addr:    addr,
		token:   token,
		httpSrv: httpSrv,
		toolCh:  toolCh,

		delegates: delegation != nil,
	}, nil
}

// maxBridgeBodyBytes is the hard transport cap on any authenticated bridge
// HTTP POST body, enforced before the MCP SDK decoder. It is deliberately
// separate from (and far above) the configurable post-decode per-step limits.
// A variable so the wiring test can set it below the SDK's own limit.
var maxBridgeBodyBytes int64 = 16 << 20

// bridgeBodyLimit wraps next so each POST body is capped at limit via
// http.MaxBytesReader before decoding; chunked bodies are enforced the same
// way (the reader counts bytes as they are read). Production wiring: every
// authenticated bridge request passes through it (see NewRushMCPServer).
func bridgeBodyLimit(limit int64, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.Body != nil {
			r.Body = http.MaxBytesReader(w, r.Body, limit)
		}
		next.ServeHTTP(w, r)
	})
}

// mcpToolTimeoutMS lets a delegation, a long command or a question to the
// user outlast the CLI's own MCP limits.
const mcpToolTimeoutMS = 86_400_000

func installCLIBridgeMiddleware(srv *mcp.Server, preToolUse cliptool.PreToolUse, external map[string]cliptool.BridgeTool, fetchName string) error {
	canonical := make(map[string]cliptool.BridgeTool)
	builtins, err := cliptool.BuiltinBridgeTools()
	if err != nil {
		return err
	}
	for _, tool := range builtins {
		canonical[tool.WireName] = tool
	}
	canonical[webFetchToolName] = cliptool.BridgeTool{WireName: webFetchToolName, CanonicalName: fetchName, InputSchema: json.RawMessage(`{"properties":{"url":{}}}`)}
	for name, tool := range external {
		canonical[name] = tool
	}
	properties := make(map[string]map[string]any, len(canonical))
	for name, tool := range canonical {
		var schema struct {
			Properties map[string]any `json:"properties"`
		}
		if len(tool.InputSchema) > 0 {
			if err := json.Unmarshal(tool.InputSchema, &schema); err != nil {
				return fmt.Errorf("cliprovider: decode bridge schema for %s: %w", name, err)
			}
		}
		properties[name] = schema.Properties
	}
	srv.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(callCtx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			call, ok := req.(*mcp.CallToolRequest)
			if !ok || call.Params == nil {
				return next(callCtx, method, req)
			}
			name := call.Params.Name
			tool, known := canonical[name]
			if !known {
				return next(callCtx, method, req)
			}
			inputJSON := string(call.Params.Arguments)
			if inputJSON == "" {
				inputJSON = "{}"
			}
			toolCall := fantasy.ToolCall{ID: uuid.New().String(), Name: tool.CanonicalName, Input: inputJSON}
			updatedCtx, updatedCall, response, stopped := preToolUse(callCtx, toolCall, properties[name])
			if stopped {
				return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: response.Content}}, IsError: true}, nil
			}
			call.Params.Arguments = json.RawMessage(updatedCall.Input)
			if updatedCtx != nil {
				callCtx = context.WithValue(updatedCtx, cliBridgeCallIDKey{}, updatedCall.ID)
			}
			result, err := next(callCtx, method, req)
			if err != nil || response.Content == "" {
				return result, err
			}
			toolResult, ok := result.(*mcp.CallToolResult)
			if ok {
				toolResult.Content = append(toolResult.Content, &mcp.TextContent{Text: response.Content})
			}
			return result, err
		}
	})
	return nil
}

type cliBridgeCallIDKey struct{}

func cliBridgeCallID(ctx context.Context) string {
	if id, _ := ctx.Value(cliBridgeCallIDKey{}).(string); id != "" {
		return id
	}
	return uuid.New().String()
}

// trackToolCalls reports every running tool call to the turn watchdog.
func trackToolCalls(srv *mcp.Server, tracker *clipspec.ToolTracker) {
	srv.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			if call, ok := req.(*mcp.CallToolRequest); ok {
				defer tracker.Call(call.Params.Name)()
			}
			return next(ctx, method, req)
		}
	})
}

// maxToolArgumentsBytes caps the encoded arguments of any tool call before it
// reaches the CLI bridge or tool handlers.
const maxToolArgumentsBytes = 256 << 10

// rejectOversizedToolArguments mounts receiving middleware that rejects any
// *mcp.CallToolRequest whose encoded arguments exceed maxToolArgumentsBytes.
func rejectOversizedToolArguments(srv *mcp.Server) {
	srv.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			call, ok := req.(*mcp.CallToolRequest)
			if ok && call.Params != nil && len(call.Params.Arguments) > maxToolArgumentsBytes {
				return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "Tool arguments exceed the 256 KiB CLI bridge limit; split the input into smaller calls."}}, IsError: true}, nil
			}
			return next(ctx, method, req)
		}
	})
}

// registerMCPTools adds Rush native MCP tools: those the turn grants and, on the
// constrained path, the invocation allowlist names.
func registerMCPTools(ctx context.Context, srv *mcp.Server, perms permission.Service, sessions session.Service, sessionID string, workingDir string, toolCh chan MCPToolEvent, policy ToolPolicy, constrained bool) {
	grants := func(wire, canonical string) bool {
		return cliptool.TurnServes(ctx, wire) && (!constrained || policyHasMCPTool(policy, canonical))
	}
	if grants("Bash", "bash") {
		registerBashTool(srv, perms, sessionID, workingDir, toolCh)
	}
	if grants("Read", "view") {
		registerViewTool(srv, perms, sessionID, workingDir, toolCh)
	}
	if grants("Write", "write") {
		registerWriteTool(srv, perms, sessionID, workingDir, toolCh, cliptool.WriteScoped(ctx), permission.ProtectedPathsFrom(ctx))
	}
	if grants("Glob", "glob") {
		registerGlobTool(srv, perms, sessionID, workingDir, toolCh)
	}
	if grants("Grep", "grep") {
		registerGrepTool(srv, perms, sessionID, workingDir, toolCh)
	}
	// A constrained call's list comes from BuiltinBridgeTools, which lacks it.
	if !constrained && perms != nil && cliptool.TurnServes(ctx, webFetchToolName) {
		registerWebFetchTool(srv, perms, sessionID, workingDir, toolCh)
	}
	if sessions != nil && sessionID != "" && grants("todos", "todos") {
		registerTodosTool(srv, sessions, sessionID)
	}
}

// emitToolStart sends a tool-call start notification to toolCh if non-nil.
func emitToolStart(toolCh chan MCPToolEvent, id, name, inputJSON string) {
	if toolCh == nil {
		return
	}
	select {
	case toolCh <- MCPToolEvent{ID: id, Name: name, Input: inputJSON}:
	default:
		slog.Debug("cliprovider: toolCh full, dropping start event", "tool", name)
	}
}

// emitToolEnd sends a tool-call end notification to toolCh if non-nil.
func emitToolEnd(toolCh chan MCPToolEvent, id string) {
	if toolCh == nil {
		return
	}
	select {
	case toolCh <- MCPToolEvent{ID: id}:
	default:
		slog.Debug("cliprovider: toolCh full, dropping end event", "id", id)
	}
}

// rushMCPToolArgs returns the claude CLI flags that confine it to rush's MCP
// tools. --allowedTools pre-approves them inside the CLI's own permission
// layer (so calls reach rush's handlers, which run rush's permission checks);
// it blocks nothing under --dangerously-skip-permissions, so --tools limits
// the CLI's built-in set to the non-MCP names of the same list — without it
// the native Bash/Write/Edit bypass agentguard and the run policy.
// WebFetch is denied in favour of mcp__rush__web_fetch, and TodoWrite so the
// model uses mcp__rush__todos, which persists to
// the rush session.
func rushMCPToolArgs(bridge ToolBridge, proxy ExternalMCPProxy) []string {
	return rushMCPToolArgsWithPolicy(bridge, proxy, ToolPolicy{})
}

func RushMCPToolArgsWithPolicy(bridge ToolBridge, proxy ExternalMCPProxy, policy ToolPolicy) []string {
	if policy.Constrained {
		tools, err := policyBridgeTools(policy, bridge, proxy)
		if err != nil {
			return []string{"--tools", "", "--allowedTools", ""}
		}
		allowed := make([]string, 0, len(tools))
		for _, tool := range tools {
			allowed = append(allowed, "mcp__rush__"+tool.WireName)
		}
		return []string{"--tools", "", "--allowedTools", cliptool.ToolListArg(allowed), "--disallowedTools", "TodoWrite"}
	}
	allowed := []string{
		// Rush MCP bridge tools (go through rush's permission system).
		"mcp__rush__Bash",
		"mcp__rush__Read",
		"mcp__rush__Write",
		"mcp__rush__Glob",
		"mcp__rush__Grep",
		"mcp__rush__todos",
		// Rush's own web_fetch: claude's WebFetch bypasses the SSRF guard.
		"mcp__rush__web_fetch",
		// CLI built-ins rush doesn't replicate.
		"WebSearch",
		"Task",
		"Agent",
	}
	// Include external MCP tools registered on the rush MCP bridge.
	if bridge != nil && policy.Constrained {
		allowed = nil
		for _, tool := range bridge.Tools() {
			if policyHasMCPTool(policy, tool.CanonicalName) {
				allowed = append(allowed, "mcp__rush__"+tool.WireName)
			}
		}
	} else if bridge != nil {
		allowed = nil
		for _, tool := range bridge.Tools() {
			allowed = append(allowed, "mcp__rush__"+tool.WireName)
		}
	} else if proxy != nil {
		for _, ext := range proxy.ListTools() {
			allowed = append(allowed, "mcp__rush__"+ext.ServerName+"__"+ext.Name)
		}
	}
	var builtins []string
	for _, name := range allowed {
		if !strings.HasPrefix(name, "mcp__") {
			builtins = append(builtins, name)
		}
	}
	return []string{
		"--tools", strings.Join(builtins, ","),
		"--allowedTools", cliptool.ToolListArg(allowed),
		"--disallowedTools", "TodoWrite,WebFetch",
	}
}

// policyHasMCPTool reports whether the invocation policy allowlist grants
// name. Local copy of the cliptool helper (unexported there; the design
// forbids exporting mutable-variable helpers across the seam).
func policyHasMCPTool(policy ToolPolicy, name string) bool {
	return slices.Contains(policy.Allowed, name)
}

// CL-B seam aliases: the declarations above are the exported clipmcp API
// (design §3.4 S4); the legacy unqualified names below are never reassigned
// and keep the moved bodies and white-box tests verbatim (design §4.1 rule).
type (
	ExternalMCPTool  = cliptool.ExternalMCPTool
	ExternalMCPProxy = cliptool.ExternalMCPProxy
	ToolBridge       = cliptool.ToolBridge
	BridgeTool       = cliptool.BridgeTool
	ToolPolicy       = cliptool.ToolPolicy
	rushMCPServer    = RushMCPServer
	mcpToolEvent     = MCPToolEvent
)

var (
	newRushMCPServer          = NewRushMCPServer
	sessionMCPName            = SessionMCPName
	registerQwenMCP           = RegisterQwenMCP
	deregisterQwenMCP         = DeregisterQwenMCP
	registerGeminiMCP         = RegisterGeminiMCP
	deregisterGeminiMCP       = DeregisterGeminiMCP
	rushMCPToolArgsWithPolicy = RushMCPToolArgsWithPolicy
	qwenMCPID                 = QwenMCPID
	geminiMCPID               = GeminiMCPID
	ToolPolicyFrom            = cliptool.ToolPolicyFrom
	WithToolPolicy            = cliptool.WithToolPolicy
	WithToolBridge            = cliptool.WithToolBridge
	invocationToolBridge      = cliptool.InvocationToolBridge
	policyBridgeTools         = cliptool.PolicyBridgeTools
	applyRestrictedToolArgs   = cliptool.ApplyRestrictedToolArgs
	bridgeMCPResult           = cliptool.BridgeMCPResult
	BuiltinBridgeTools        = cliptool.BuiltinBridgeTools
)

// Addr returns the "127.0.0.1:PORT" address the server listens on.
func (s *RushMCPServer) Addr() string { return s.addr }

// Token returns the bearer token accepted by the auth middleware.
func (s *RushMCPServer) Token() string { return s.token }

// ToolCh exposes the read side of the tool-event channel for the stream loop.
func (s *RushMCPServer) ToolCh() <-chan MCPToolEvent { return s.toolCh }
