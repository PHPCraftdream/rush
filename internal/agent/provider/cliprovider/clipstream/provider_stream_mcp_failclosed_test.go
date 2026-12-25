package clipstream

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"charm.land/fantasy"
	"github.com/PHPCraftdream/rush/internal/agent/provider/cliprovider/clipspec"
	"github.com/PHPCraftdream/rush/internal/agent/provider/cliprovider/cliptool"
	"github.com/PHPCraftdream/rush/internal/agent/safety/permission"
	"github.com/PHPCraftdream/rush/internal/kit/sync/csync"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"
)

func TestStartStreamMCPPermissionSetupFailsClosedWithoutSession(t *testing.T) {
	for _, tc := range []struct {
		name string
		set  func(*CLISpec)
	}{
		{"qwen", func(spec *CLISpec) { spec.QwenMCPIntegration = true }},
		{"gemini", func(spec *CLISpec) { spec.GeminiMCPIntegration = true }},
		{"codex", func(spec *CLISpec) { spec.CodexMCPIntegration = true }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateHomeDir(t)
			wd := t.TempDir()
			require.NoError(t, os.MkdirAll(filepath.Join(wd, ".rush"), 0o755))
			tmpDir := t.TempDir()
			t.Setenv("TMPDIR", tmpDir)
			t.Setenv("TMP", tmpDir)
			t.Setenv("TEMP", tmpDir)
			started := false
			const modelID = "test-model"
			spec := CLISpec{ModelID: modelID, Binary: "unused", NoPTY: true, BuildArgs: func(bool) []string { return nil }}
			tc.set(&spec)
			model := &cliModel{
				spec: spec, perms: &recordingMCPPermissionService{}, workingDir: wd,
				streamProcess: func(bool, []string) procHandle {
					started = true
					return procHandle{stdout: strings.NewReader(""), kill: func() {}, wait: func() (string, error) { return "", nil }}
				},
			}
			_, err := model.StartStream(t.Context(), fantasy.Call{})
			require.ErrorContains(t, err, "configured permission MCP server is unavailable for "+modelID)
			require.ErrorContains(t, err, "MCP server requires a session ID when permissions are enabled")
			require.False(t, started, "CLI process must not start when permissions cannot be routed through MCP")
			for _, pattern := range []string{"rush-qwen-mcp-*", "rush-gemini-mcp-*"} {
				matches, err := filepath.Glob(filepath.Join(tmpDir, pattern))
				require.NoError(t, err)
				require.Empty(t, matches, "unexpected MCP artifact matching %s", pattern)
			}
		})
	}
}

func TestStartStreamMCPIntegrationWithoutPermissionsOrBridgeStarts(t *testing.T) {
	for _, tc := range []struct {
		name string
		set  func(*CLISpec)
	}{
		{"qwen", func(spec *CLISpec) { spec.QwenMCPIntegration = true }},
		{"gemini", func(spec *CLISpec) { spec.GeminiMCPIntegration = true }},
		{"codex", func(spec *CLISpec) { spec.CodexMCPIntegration = true }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateHomeDir(t)
			wd := t.TempDir()
			require.NoError(t, os.MkdirAll(filepath.Join(wd, ".rush"), 0o755))
			tmpDir := t.TempDir()
			t.Setenv("TMPDIR", tmpDir)
			t.Setenv("TMP", tmpDir)
			t.Setenv("TEMP", tmpDir)
			started := false
			spec := CLISpec{Binary: "unused", NoPTY: true, BuildArgs: func(bool) []string { return nil }}
			tc.set(&spec)
			model := &cliModel{
				spec: spec, workingDir: wd,
				streamProcess: func(bool, []string) procHandle {
					started = true
					return procHandle{stdout: strings.NewReader(""), kill: func() {}, wait: func() (string, error) { return "", nil }}
				},
			}
			stream, err := model.StartStream(t.Context(), fantasy.Call{})
			require.NoError(t, err)
			require.True(t, started, "CLI process should start when MCP permissions and bridge are not configured")
			stream.Stream()(func(fantasy.StreamPart) bool { return true })
		})
	}
}

// isolateHomeDir is a local copy of the clipmcp test helper
// (clipmcp/mcp_dereg_race_test.go): the MCP registration paths below write
// to ~/.qwen and ~/.gemini, so each test gets an isolated home directory.
func isolateHomeDir(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)        // POSIX
	t.Setenv("USERPROFILE", home) // Windows
	t.Setenv("HOMEDRIVE", "")     // avoid HOMEDRIVE+HOMEPATH overriding USERPROFILE on some Windows Go versions
	t.Setenv("HOMEPATH", "")
	return home
}

func TestStartStreamRunPolicyOnCLI(t *testing.T) {
	const sessionID = "run-policy-session"
	for _, tc := range []struct {
		modelID              string
		restrict, writeScope bool
		refused              bool
	}{
		{modelID: "cli-codex-gpt-5-5", restrict: true, refused: true},
		{modelID: "cli-gemini-pro", restrict: true, refused: true},
		{modelID: "cli-qwen", restrict: true, refused: true},
		{modelID: "cli-codex-gpt-5-5", writeScope: true, refused: true},
		{modelID: "cli-codex-gpt-5-5"},
		{modelID: "cli-claude-sonnet", restrict: true},
		{modelID: "cli-claude-sonnet", writeScope: true},
		{modelID: "cli-claude-sonnet"},
	} {
		name := fmt.Sprintf("%s restrict=%t writeScope=%t", tc.modelID, tc.restrict, tc.writeScope)
		t.Run(name, func(t *testing.T) {
			isolateHomeDir(t)
			i := slices.IndexFunc(clipspec.All, func(s CLISpec) bool { return s.ModelID == tc.modelID })
			require.GreaterOrEqual(t, i, 0)
			wd := t.TempDir()
			perms := permission.NewPermissionService(t.Context(), wd, false, nil, nil)
			if tc.restrict {
				allowlist, err := permission.BuildRunAllowlist(permission.RunAllowlistSpec{Restrict: true})
				require.NoError(t, err)
				perms.(permission.SessionRunAllowlistManager).SetSessionRunAllowlist(sessionID, allowlist)
			}
			var args []string
			started := false
			model := &cliModel{
				spec: clipspec.All[i], perms: perms, workingDir: wd,
				cliSessions: csync.NewMap[string, CLISessionEntry](),
				streamProcess: func(_ bool, got []string) procHandle {
					started, args = true, slices.Clone(got)
					return procHandle{stdout: strings.NewReader(""), kill: func() {}, wait: func() (string, error) { return "", nil }}
				},
			}
			ctx := context.WithValue(t.Context(), SessionIDContextKey, sessionID)
			ctx = context.WithValue(ctx, NonInteractiveContextKey, true)
			if tc.writeScope {
				ctx = cliptool.WithWriteScoped(ctx)
			}
			stream, err := model.StartStream(ctx, fantasy.Call{})
			if tc.refused {
				require.ErrorContains(t, err, "this run's tools are limited")
				require.False(t, started, "the CLI process must not start")
				return
			}
			require.NoError(t, err)
			stream.Stream()(func(fantasy.StreamPart) bool { return true })
			require.True(t, started)
			if tc.modelID != "cli-claude-sonnet" {
				require.Contains(t, args, "--dangerously-bypass-approvals-and-sandbox")
				return
			}
			require.Equal(t, tc.restrict || tc.writeScope, slices.Contains(args, "--strict-mcp-config"))
			toolsAt := slices.Index(args, "--tools")
			require.GreaterOrEqual(t, toolsAt, 0)
			if tc.restrict {
				require.Empty(t, args[toolsAt+1], "no native tool under a restricted run")
			} else {
				require.Contains(t, args[toolsAt+1], "WebSearch")
				require.NotContains(t, args[toolsAt+1], "WebFetch") // claude's own bypasses the SSRF guard
			}
		})
	}
}

type ceilingBridge struct{}

func (ceilingBridge) Tools() []cliptool.BridgeTool {
	return []cliptool.BridgeTool{{WireName: "Read", CanonicalName: "view", InputSchema: json.RawMessage(`{"type":"object"}`)}}
}

func (ceilingBridge) Call(context.Context, fantasy.ToolCall) (fantasy.ToolResponse, error) {
	return fantasy.NewTextResponse("ok"), nil
}

type ceilingProxy struct{}

func (ceilingProxy) ListTools() []cliptool.ExternalMCPTool {
	return []cliptool.ExternalMCPTool{{ServerName: "srv", Name: "ext"}}
}

func (ceilingProxy) CallTool(context.Context, string, string, string) (fantasy.ToolResponse, error) {
	return fantasy.ToolResponse{}, nil
}

// Under Rush's sub-agent ban claude gets none of its own helper tools.
func TestStartStreamSubAgentBanRemovesClaudeHelpers(t *testing.T) {
	isolateHomeDir(t)
	i := slices.IndexFunc(clipspec.All, func(s CLISpec) bool { return s.ModelID == "cli-claude-sonnet" })
	require.GreaterOrEqual(t, i, 0)
	wd := t.TempDir()
	var args []string
	model := &cliModel{
		spec: clipspec.All[i], workingDir: wd,
		perms:       permission.NewPermissionService(t.Context(), wd, false, nil, nil),
		cliSessions: csync.NewMap[string, CLISessionEntry](),
		streamProcess: func(_ bool, got []string) procHandle {
			args = slices.Clone(got)
			return procHandle{stdout: strings.NewReader(""), kill: func() {}, wait: func() (string, error) { return "", nil }}
		},
	}
	ctx := context.WithValue(t.Context(), SessionIDContextKey, "no-helpers-session")
	ctx = context.WithValue(ctx, NonInteractiveContextKey, true)

	stream, err := model.StartStream(cliptool.WithoutNativeAgents(ctx), fantasy.Call{})
	require.NoError(t, err)
	stream.Stream()(func(fantasy.StreamPart) bool { return true })

	values := func(flag string) []string {
		at := slices.Index(args, flag)
		require.GreaterOrEqual(t, at, 0, flag)
		return strings.Split(args[at+1], ",")
	}
	for _, flag := range []string{"--tools", "--allowedTools"} {
		require.NotContains(t, values(flag), "Task", flag)
		require.NotContains(t, values(flag), "Agent", flag)
	}
	require.Subset(t, values("--disallowedTools"), []string{"Task", "Agent", "TodoWrite"})
}

type turnTool struct {
	fantasy.AgentTool
	name string
}

func (t turnTool) Info() fantasy.ToolInfo {
	return fantasy.ToolInfo{Name: t.name, Parameters: map[string]any{}}
}

// claude's bridge and pre-approvals follow the turn's tools. "delegating" fails
// if followTurn or registerMCPTools ignores TurnServes, or the helper ban
// ignores Delegates; "no agent" fails if the ban no longer depends on either.
func TestStartStreamClaudeFollowsTurnTools(t *testing.T) {
	isolateHomeDir(t)
	i := slices.IndexFunc(clipspec.All, func(s CLISpec) bool { return s.ModelID == "cli-claude-sonnet" })
	require.GreaterOrEqual(t, i, 0)
	for _, test := range []struct {
		name            string
		tools           []string
		served, helpers []string
	}{
		{"delegating", []string{"agent", "bash", "view"}, []string{"Bash", "Read", "agent"}, nil},
		{"no agent", []string{"bash", "write"}, []string{"Bash", "Write"}, []string{"Task", "Agent"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			wd := t.TempDir()
			var args, served []string
			var listErr error
			model := &cliModel{
				spec: clipspec.All[i], workingDir: wd,
				perms:       permission.NewPermissionService(t.Context(), wd, false, nil, nil),
				cliSessions: csync.NewMap[string, CLISessionEntry](),
				streamProcess: func(_ bool, got []string) procHandle {
					args = slices.Clone(got)
					served, listErr = listConfiguredMCPTools(t.Context(), got)
					return procHandle{stdout: strings.NewReader(""), kill: func() {}, wait: func() (string, error) { return "", nil }}
				},
			}
			var turn []fantasy.AgentTool
			var offered []fantasy.Tool
			for _, name := range test.tools {
				turn = append(turn, turnTool{name: name})
				offered = append(offered, fantasy.FunctionTool{Name: name})
			}
			ctx := context.WithValue(t.Context(), SessionIDContextKey, "turn-tools-session")
			ctx = context.WithValue(ctx, NonInteractiveContextKey, true)

			stream, err := model.StartStream(cliptool.WithTurnTools(ctx, turn), fantasy.Call{Tools: offered})
			require.NoError(t, err)
			stream.Stream()(func(fantasy.StreamPart) bool { return true })

			require.NoError(t, listErr)
			require.ElementsMatch(t, test.served, served)
			at := slices.Index(args, "--allowedTools")
			require.GreaterOrEqual(t, at, 0)
			want := []string{"WebSearch"}
			want = append(want, test.helpers...)
			for _, name := range test.served {
				want = append(want, "mcp__rush__"+name)
			}
			require.ElementsMatch(t, want, strings.Split(args[at+1], ","))
		})
	}
}

// A CLI that keeps its own tools never starts under a tool ceiling, with or
// without a pinned bridge.
func TestStartStreamToolCeilingRefusesUnconfinableCLI(t *testing.T) {
	for _, modelID := range []string{"cli-qwen", "cli-gemini-pro", "cli-codex-gpt-5-5"} {
		for _, bridged := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s bridged=%t", modelID, bridged), func(t *testing.T) {
				isolateHomeDir(t)
				i := slices.IndexFunc(clipspec.All, func(s CLISpec) bool { return s.ModelID == modelID })
				require.GreaterOrEqual(t, i, 0)
				wd := t.TempDir()
				require.NoError(t, os.MkdirAll(filepath.Join(wd, ".rush"), 0o755))
				started := false
				model := &cliModel{
					spec: clipspec.All[i], workingDir: wd,
					cliSessions: csync.NewMap[string, CLISessionEntry](),
					streamProcess: func(bool, []string) procHandle {
						started = true
						return procHandle{stdout: strings.NewReader(""), kill: func() {}, wait: func() (string, error) { return "", nil }}
					},
				}
				ctx := cliptool.WithToolPolicy(t.Context(), cliptool.ToolPolicy{Allowed: []string{"view"}, Constrained: true})
				if bridged {
					ctx = cliptool.WithToolBridge(ctx, ceilingBridge{})
				}
				_, err := model.StartStream(ctx, fantasy.Call{})
				require.ErrorContains(t, err, "cannot enforce this invocation's restricted tool policy")
				require.False(t, started, "the CLI process must not start")
			})
		}
	}
}

// claude under the reviewer's ceiling: no shell, no write, no external MCP,
// even with external servers configured.
func TestStartStreamToolCeilingConfinesClaude(t *testing.T) {
	isolateHomeDir(t)
	i := slices.IndexFunc(clipspec.All, func(s CLISpec) bool { return s.ModelID == "cli-claude-sonnet" })
	require.GreaterOrEqual(t, i, 0)
	var args, served []string
	var listErr error
	model := &cliModel{
		spec: clipspec.All[i], workingDir: t.TempDir(), mcpProxy: ceilingProxy{},
		cliSessions: csync.NewMap[string, CLISessionEntry](),
		streamProcess: func(_ bool, got []string) procHandle {
			args = slices.Clone(got)
			served, listErr = listConfiguredMCPTools(t.Context(), got)
			return procHandle{stdout: strings.NewReader(""), kill: func() {}, wait: func() (string, error) { return "", nil }}
		},
	}
	ctx := cliptool.WithToolPolicy(t.Context(), cliptool.ToolPolicy{Allowed: []string{"view", "glob", "grep"}, Constrained: true})
	ctx = context.WithValue(ctx, NonInteractiveContextKey, true)

	stream, err := model.StartStream(ctx, fantasy.Call{})
	require.NoError(t, err)
	stream.Stream()(func(fantasy.StreamPart) bool { return true })

	require.NoError(t, listErr)
	require.ElementsMatch(t, []string{"Read", "Glob", "Grep"}, served)
	require.Contains(t, args, "--strict-mcp-config")
	toolsAt := slices.Index(args, "--tools")
	require.GreaterOrEqual(t, toolsAt, 0)
	require.Empty(t, args[toolsAt+1], "no native tool")
	allowedAt := slices.Index(args, "--allowedTools")
	require.GreaterOrEqual(t, allowedAt, 0)
	require.ElementsMatch(t, []string{"mcp__rush__Read", "mcp__rush__Glob", "mcp__rush__Grep"},
		strings.Split(args[allowedAt+1], ","))
}

// listConfiguredMCPTools asks the server named by --mcp-config for its tools,
// as the CLI would.
func listConfiguredMCPTools(ctx context.Context, args []string) ([]string, error) {
	at := slices.Index(args, "--mcp-config")
	if at < 0 || at+1 >= len(args) {
		return nil, errors.New("no --mcp-config argument")
	}
	raw, err := os.ReadFile(args[at+1])
	if err != nil {
		return nil, err
	}
	var cfg struct {
		Servers map[string]struct {
			URL     string            `json:"url"`
			Headers map[string]string `json:"headers"`
		} `json:"mcpServers"`
	}
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return nil, err
	}
	server := cfg.Servers["rush"]
	token := strings.TrimPrefix(server.Headers["Authorization"], "Bearer ")
	client := mcp.NewClient(&mcp.Implementation{Name: "ceiling-test"}, nil)
	session, err := client.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: server.URL + "?token=" + token}, nil)
	if err != nil {
		return nil, err
	}
	defer session.Close()
	listed, err := session.ListTools(ctx, nil)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, tool := range listed.Tools {
		names = append(names, tool.Name)
	}
	return names, nil
}
