package clipmcp

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"charm.land/fantasy"
	"github.com/PHPCraftdream/rush/internal/agent/provider/cliprovider/cliptool"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/policy/toolwrap"
	"github.com/PHPCraftdream/rush/internal/agent/safety/permission"
	"github.com/PHPCraftdream/rush/internal/agent/tools/hooks"
	"github.com/PHPCraftdream/rush/internal/config"
	session "github.com/PHPCraftdream/rush/internal/session/service"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"
)

func TestCLIBridgePreToolUseHTTP(t *testing.T) {
	root := t.TempDir()
	victim := filepath.Join(root, "victim.txt")
	require.NoError(t, os.WriteFile(victim, []byte("unchanged"), 0o600))
	cfg := &config.Config{Hooks: map[string][]config.HookConfig{hooks.EventPreToolUse: {{Command: `printf '{"decision":"deny","reason":"blocked-%s"}' "$RUSH_TOOL_NAME"`}}}}
	require.NoError(t, cfg.ValidateHooks())
	runner := hooks.NewRunner(cfg.Hooks[hooks.EventPreToolUse], root, root)
	wrapped := toolwrap.WrapToolsWithHooks([]fantasy.AgentTool{hookFixtureTool{}}, runner, false)
	wrapped = toolwrap.WithStopGate(wrapped, nil, 0)
	wrapped = toolwrap.WithFatalToolErrors(wrapped, &toolwrap.FatalToolCollector{})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	collector := &toolwrap.FatalToolCollector{}
	ctx = toolwrap.WithBridgeHooks(ctx, wrapped, "hook-session", cancel, collector)

	base := newMCPTestPermissionService(t, root)
	recorder := &recordingMCPPermissionService{Service: base, deny: true}
	proxy := &countingHookProxy{}
	srv, err := newRushMCPServer(ctx, recorder, hookSessions{}, "hook-session", root, "hook-token", proxy)
	require.NoError(t, err)
	t.Cleanup(srv.Stop)
	client := connectMCPTestClient(t, srv)

	calls := []struct {
		name, canonical string
		input           any
	}{
		{"Bash", "bash", mcpBashInput{Command: "echo denied", Description: "test"}},
		{"Read", "view", mcpViewInput{Path: victim}},
		{"Write", "write", mcpWriteInput{Path: victim, Content: "changed"}},
		{"Glob", "glob", mcpGlobInput{Pattern: "*"}},
		{"Grep", "grep", mcpGrepInput{Pattern: "unchanged"}},
		{"web_fetch", "fetch", map[string]any{"url": "http://example.invalid/"}},
		{"todos", "todos", map[string]any{"todos": []any{}}},
		{"external__ping", "mcp_external_ping", map[string]any{}},
	}
	for _, call := range calls {
		result := callMCPTool(t, client, call.name, call.input)
		require.True(t, result.IsError, call.name)
		require.Contains(t, firstMCPText(t, result), "blocked-"+call.canonical)
	}
	require.NoError(t, ctx.Err())
	require.NoError(t, collector.Current())
	require.Empty(t, recorder.Requests())
	require.Zero(t, proxy.calls)
	got, err := os.ReadFile(victim)
	require.NoError(t, err)
	require.Equal(t, "unchanged", string(got))

	for _, raw := range []string{`{"Path":"x","content":"a"}`, `{"path":"x","path":"y"}`} {
		result := callMCPTool(t, client, "Write", json.RawMessage(raw))
		require.True(t, result.IsError)
		require.Contains(t, firstMCPText(t, result), "Tool call refused")
	}
	require.Empty(t, recorder.Requests())
	require.Zero(t, proxy.calls)
}

func TestCLIBridgePreToolUseHTTPHaltAndContext(t *testing.T) {
	root := t.TempDir()
	for _, tc := range []struct {
		name, output string
		wantCancel   bool
	}{
		{"halt", `{"halt":true,"reason":"halt-requested"}`, true},
		{"deny", `{"decision":"deny","reason":"deny-only"}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &config.Config{Hooks: map[string][]config.HookConfig{hooks.EventPreToolUse: {{Command: "printf '%s' '" + tc.output + "'"}}}}
			require.NoError(t, cfg.ValidateHooks())
			runner := hooks.NewRunner(cfg.Hooks[hooks.EventPreToolUse], root, root)
			wrapped := toolwrap.WrapToolsWithHooks([]fantasy.AgentTool{hookFixtureTool{}}, runner, false)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			collector := &toolwrap.FatalToolCollector{}
			ctx = toolwrap.WithBridgeHooks(ctx, wrapped, "hook-session", cancel, collector)
			srv, err := newRushMCPServer(ctx, nil, hookSessions{}, "hook-session", root, "hook-token", testExternalMCPProxy{})
			require.NoError(t, err)
			t.Cleanup(srv.Stop)
			client := connectMCPTestClient(t, srv)
			result := callMCPTool(t, client, "external__ping", map[string]any{})
			require.True(t, result.IsError)
			if tc.wantCancel {
				require.ErrorIs(t, ctx.Err(), context.Canceled)
				require.Error(t, collector.Current())
				require.Contains(t, collector.Current().Error(), "halt-requested")
				blocked := callMCPTool(t, client, "external__ping", map[string]any{})
				require.True(t, blocked.IsError)
				require.Contains(t, firstMCPText(t, blocked), context.Canceled.Error())
			} else {
				require.NoError(t, ctx.Err())
				require.NoError(t, collector.Current())
				require.Contains(t, firstMCPText(t, result), "deny-only")
			}
		})
	}

	cfg := &config.Config{Hooks: map[string][]config.HookConfig{hooks.EventPreToolUse: {{Command: `printf '{"context":"hook-context"}'`}}}}
	require.NoError(t, cfg.ValidateHooks())
	runner := hooks.NewRunner(cfg.Hooks[hooks.EventPreToolUse], root, root)
	wrapped := toolwrap.WrapToolsWithHooks([]fantasy.AgentTool{hookFixtureTool{}}, runner, false)
	ctx := toolwrap.WithBridgeHooks(t.Context(), wrapped, "hook-session", func() {}, &toolwrap.FatalToolCollector{})
	srv, err := newRushMCPServer(ctx, nil, hookSessions{}, "hook-session", root, "hook-token", testExternalMCPProxy{})
	require.NoError(t, err)
	t.Cleanup(srv.Stop)
	result := callMCPTool(t, connectMCPTestClient(t, srv), "external__ping", map[string]any{})
	require.False(t, result.IsError)
	require.Len(t, result.Content, 2)
	require.IsType(t, &mcp.TextContent{}, result.Content[0])
	require.IsType(t, &mcp.TextContent{}, result.Content[1])
	require.Contains(t, result.Content[0].(*mcp.TextContent).Text, "external result")
	require.Contains(t, result.Content[1].(*mcp.TextContent).Text, "hook-context")
}

func TestCLIBridgePreToolUseNativePathPolicy(t *testing.T) {
	root := t.TempDir()
	cfg := &config.Config{Hooks: map[string][]config.HookConfig{hooks.EventPreToolUse: {{Command: `if [ "$RUSH_TOOL_INPUT_FILE_PATH" = "blocked.txt" ]; then echo '{"decision":"deny","reason":"path-policy"}'; fi`}}}}
	require.NoError(t, cfg.ValidateHooks())
	runner := hooks.NewRunner(cfg.Hooks[hooks.EventPreToolUse], root, root)
	wrapped := toolwrap.WrapToolsWithHooks([]fantasy.AgentTool{hookFixtureTool{}}, runner, false)
	ctx := toolwrap.WithBridgeHooks(t.Context(), wrapped, "hook-session", func() {}, &toolwrap.FatalToolCollector{})
	base := newMCPTestPermissionService(t, root)
	recorder := &recordingMCPPermissionService{Service: base, deny: true}
	srv, err := newRushMCPServer(ctx, recorder, hookSessions{}, "hook-session", root, "hook-token", nil)
	require.NoError(t, err)
	t.Cleanup(srv.Stop)
	client := connectMCPTestClient(t, srv)

	for _, name := range []string{"Read", "Write"} {
		result := callMCPTool(t, client, name, map[string]any{"path": "blocked.txt", "content": "x"})
		require.True(t, result.IsError, name)
		require.Contains(t, firstMCPText(t, result), "path-policy")
	}
	require.Empty(t, recorder.Requests())

	result := callMCPTool(t, client, "Read", map[string]any{"path": "other.txt"})
	require.True(t, result.IsError)
	require.NotEmpty(t, recorder.Requests())
}

type hookSessions struct{ session.Service }

func (hookSessions) Get(context.Context, string) (session.Session, error) {
	return session.Session{}, errors.New("unexpected get")
}

type countingHookProxy struct{ calls int }

func TestCLIBridgeNativeFieldRoundTrips(t *testing.T) {
	cases := []struct {
		name, tool, wire, native string
	}{
		{"view-range", "view", `{"path":"a.txt","start_line":3,"end_line":5}`, `{"file_path":"a.txt","offset":2,"limit":3}`},
		{"view-limit-only", "view", `{"end_line":5}`, `{"limit":5}`},
		{"write-path", "write", `{"path":"a.txt","content":"x"}`, `{"file_path":"a.txt","content":"x"}`},
		{"grep-glob", "grep", `{"glob":"*.go","pattern":"x"}`, `{"include":"*.go","pattern":"x"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			native, err := cliptool.BridgeWireToNative(tc.tool, tc.wire)
			require.NoError(t, err)
			require.JSONEq(t, tc.native, native)
			wire, err := cliptool.BridgeNativeToWire(tc.tool, native)
			require.NoError(t, err)
			require.JSONEq(t, tc.wire, wire)
		})
	}
	_, err := cliptool.BridgeWireToNative("view", `{"path":"a.txt","file_path":"b.txt"}`)
	require.Error(t, err)
}

func (*countingHookProxy) ListTools() []ExternalMCPTool { return testExternalMCPProxy{}.ListTools() }

func (p *countingHookProxy) CallTool(context.Context, string, string, string) (fantasy.ToolResponse, error) {
	p.calls++
	return fantasy.NewTextResponse("unexpected"), nil
}

type hookFixtureTool struct{}

func (hookFixtureTool) Info() fantasy.ToolInfo { return fantasy.ToolInfo{Name: "bash"} }
func (hookFixtureTool) Run(context.Context, fantasy.ToolCall) (fantasy.ToolResponse, error) {
	return fantasy.ToolResponse{}, nil
}
func (hookFixtureTool) ProviderOptions() fantasy.ProviderOptions   { return nil }
func (hookFixtureTool) SetProviderOptions(fantasy.ProviderOptions) {}

type namedFixtureTool string

func (n namedFixtureTool) Info() fantasy.ToolInfo { return fantasy.ToolInfo{Name: string(n)} }

func (namedFixtureTool) Run(context.Context, fantasy.ToolCall) (fantasy.ToolResponse, error) {
	return fantasy.NewTextResponse("ran"), nil
}

func (namedFixtureTool) ProviderOptions() fantasy.ProviderOptions   { return nil }
func (namedFixtureTool) SetProviderOptions(fantasy.ProviderOptions) {}

// Hooks match "fetch" only when the turn holds it; a turn with web_fetch alone
// keeps that name.
func TestCLIBridgeWebFetchKeepsItsNameWithoutFetch(t *testing.T) {
	root := t.TempDir()
	cfg := &config.Config{Hooks: map[string][]config.HookConfig{hooks.EventPreToolUse: {{Command: `printf '{"decision":"deny","reason":"blocked-%s"}' "$RUSH_TOOL_NAME"`}}}}
	require.NoError(t, cfg.ValidateHooks())
	runner := hooks.NewRunner(cfg.Hooks[hooks.EventPreToolUse], root, root)
	wrapped := toolwrap.WrapToolsWithHooks([]fantasy.AgentTool{hookFixtureTool{}}, runner, false)
	ctx := toolwrap.WithBridgeHooks(t.Context(), wrapped, "hook-session", func() {}, &toolwrap.FatalToolCollector{})
	ctx = cliptool.WithTurnTools(ctx, []fantasy.AgentTool{namedFixtureTool("web_fetch")})
	srv, err := newRushMCPServer(ctx, nil, hookSessions{}, "hook-session", root, "hook-token", testExternalMCPProxy{})
	require.NoError(t, err)
	t.Cleanup(srv.Stop)
	client := connectMCPTestClient(t, srv)

	result := callMCPTool(t, client, "web_fetch", map[string]any{"url": "http://example.invalid/"})

	require.True(t, result.IsError)
	require.Contains(t, firstMCPText(t, result), "blocked-web_fetch")
}

// A configured context file is as protected from the bridge's Write as from
// the native tools. The turn restricts writes, so the question cannot grant it.
func TestCLIBridgeWriteRefusesConfiguredProtectedPath(t *testing.T) {
	root := t.TempDir()
	victim := filepath.Join(root, "docs", "context-note.md")
	require.NoError(t, os.MkdirAll(filepath.Dir(victim), 0o755))
	require.NoError(t, os.WriteFile(victim, []byte("unchanged"), 0o600))
	perms := permission.NewPermissionService(t.Context(), root, true, nil, nil)
	ctx := permission.WithProtectedPaths(t.Context(), []string{"docs/context-note.md"})
	srv, err := newRushMCPServer(ctx, perms, hookSessions{}, "protected-session", root, "protected-token", testExternalMCPProxy{})
	require.NoError(t, err)
	t.Cleanup(srv.Stop)
	client := connectMCPTestClient(t, srv)

	result := callMCPTool(t, client, "Write", mcpWriteInput{Path: victim, Content: "changed"})

	require.True(t, result.IsError)
	require.Contains(t, firstMCPText(t, result), "protected")
	got, err := os.ReadFile(victim)
	require.NoError(t, err)
	require.Equal(t, "unchanged", string(got))
}
