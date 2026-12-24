package clipmcp

import (
	"context"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"charm.land/fantasy"
	"github.com/PHPCraftdream/rush/internal/agent/safety/permission"
	_ "github.com/PHPCraftdream/rush/internal/agent/tools" // installs web_fetch, as in production
	"github.com/PHPCraftdream/rush/internal/store/db"
	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"
)

type recordingMCPPermissionService struct {
	permission.Service
	mu       sync.Mutex
	requests []permission.CreatePermissionRequest
	deny     bool
}

func TestMCPBashRuntimeBlockFuncsIncludeAgentGuard(t *testing.T) {
	found := false
	for _, blocker := range mcpBashBlockFuncs() {
		if blocker([]string{"claude"}) {
			found = true
			break
		}
	}
	require.True(t, found, "MCP Bash must include the agent runtime blocker")
}

func (s *recordingMCPPermissionService) Request(ctx context.Context, opts permission.CreatePermissionRequest) (bool, error) {
	s.mu.Lock()
	s.requests = append(s.requests, opts)
	deny := s.deny
	s.mu.Unlock()
	if deny {
		return false, nil
	}
	return s.Service.Request(ctx, opts)
}

func (s *recordingMCPPermissionService) Requests() []permission.CreatePermissionRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]permission.CreatePermissionRequest(nil), s.requests...)
}

type testExternalMCPProxy struct{}

func (testExternalMCPProxy) ListTools() []ExternalMCPTool {
	return []ExternalMCPTool{{
		ServerName:  "external",
		Name:        "ping",
		Description: "Test external tool",
	}}
}

func (testExternalMCPProxy) CallTool(context.Context, string, string, string) (fantasy.ToolResponse, error) {
	return fantasy.NewTextResponse("external result"), nil
}

func newMCPTestPermissionService(t *testing.T, workingDir string) permission.Service {
	t.Helper()
	dbDir := t.TempDir()
	conn, err := db.Connect(t.Context(), dbDir)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Release(dbDir)) })
	return permission.NewPermissionService(t.Context(), workingDir, false, nil, db.New(conn))
}

func newMCPTestServer(t *testing.T, perms permission.Service, sessionID, workingDir string, proxy ExternalMCPProxy) *rushMCPServer {
	t.Helper()
	srv, err := newRushMCPServer(t.Context(), perms, nil, sessionID, workingDir, "test-token", proxy)
	require.NoError(t, err)
	t.Cleanup(srv.Stop)
	return srv
}

func connectMCPTestClient(t *testing.T, srv *rushMCPServer) *mcp.ClientSession {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	client := mcp.NewClient(&mcp.Implementation{Name: "cliprovider-session-test"}, nil)
	sess, err := client.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: srv.mcpURL()}, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sess.Close()) })
	return sess
}

func callMCPTool(t *testing.T, client *mcp.ClientSession, name string, input any) *mcp.CallToolResult {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	result, err := client.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: input})
	require.NoError(t, err)
	return result
}

func TestMCPServerPermissionRequestsUseOwningSessionForAllTools(t *testing.T) {
	workingDir := t.TempDir()
	base := newMCPTestPermissionService(t, workingDir)
	recorder := &recordingMCPPermissionService{Service: base, deny: true}
	srv := newMCPTestServer(t, recorder, "owner-session", workingDir, testExternalMCPProxy{})
	client := connectMCPTestClient(t, srv)

	calls := []struct {
		name  string
		input any
		tool  string
	}{
		{"Bash", mcpBashInput{Command: "echo denied", Description: "test"}, "bash"},
		{"Read", mcpViewInput{Path: "missing.txt"}, "view"},
		{"Write", mcpWriteInput{Path: "written.txt", Content: "nope"}, "write"},
		{"Glob", mcpGlobInput{Pattern: "*.go"}, "glob"},
		{"Grep", mcpGrepInput{Pattern: "needle"}, "grep"},
		{"web_fetch", map[string]any{"url": "http://example.invalid/"}, "web_fetch"},
		{"external__ping", map[string]any{}, "mcp_external__ping"},
	}
	for _, call := range calls {
		result := callMCPTool(t, client, call.name, call.input)
		require.True(t, result.IsError, "permission denial must stop %s", call.name)
	}

	requests := recorder.Requests()
	require.Len(t, requests, len(calls))
	for i, request := range requests {
		require.Equal(t, "owner-session", request.SessionID)
		require.Equal(t, calls[i].tool, request.ToolName)
	}
}

func TestMCPServerAutoApproveUsesOwningSession(t *testing.T) {
	workingDir := t.TempDir()
	path := filepath.Join(workingDir, "read.txt")
	require.NoError(t, os.WriteFile(path, []byte("read through MCP"), 0o644))

	perms := newMCPTestPermissionService(t, workingDir)
	perms.AutoApproveSession("owner-session")
	client := connectMCPTestClient(t, newMCPTestServer(t, perms, "owner-session", workingDir, nil))

	result := callMCPTool(t, client, "Read", map[string]any{"path": path})
	require.False(t, result.IsError)
	require.Len(t, result.Content, 1)
	require.Equal(t, "read through MCP", result.Content[0].(*mcp.TextContent).Text)
}

func TestMCPServerAutoApproveCannotOverrideCanonicalBashDeny(t *testing.T) {
	workingDir := t.TempDir()
	sentinel := filepath.Join(workingDir, "sentinel")
	missingCurl := filepath.ToSlash(filepath.Join(workingDir, "curl"))
	missingClaude := filepath.ToSlash(filepath.Join(workingDir, "claude"))
	perms := newMCPTestPermissionService(t, workingDir)
	perms.AutoApproveSession("owner-session")
	client := connectMCPTestClient(t, newMCPTestServer(t, perms, "owner-session", workingDir, nil))

	result := callMCPTool(t, client, "Bash", mcpBashInput{
		Command:     "/usr/bin/curl > " + sentinel,
		Description: "blocked command",
	})
	require.True(t, result.IsError)
	require.Contains(t, result.Content[0].(*mcp.TextContent).Text, "not allowed")
	require.NoFileExists(t, sentinel, "permission auto-approval must not override a hard ban")

	nested := callMCPTool(t, client, "Bash", mcpBashInput{
		Command:     "bash -lc 'curl > " + sentinel + "'",
		Description: "nested blocked command",
	})
	require.True(t, nested.IsError)
	require.Contains(t, nested.Content[0].(*mcp.TextContent).Text, "not allowed")
	require.NoFileExists(t, sentinel)

	callOperator := callMCPTool(t, client, "Bash", mcpBashInput{
		Command:     "powershell -Command \"& '" + missingCurl + "'\"",
		Description: "PowerShell call operator curl",
	})
	require.True(t, callOperator.IsError)
	require.Contains(t, callOperator.Content[0].(*mcp.TextContent).Text, "not allowed")
	require.NoFileExists(t, sentinel)

	dynamic := callMCPTool(t, client, "Bash", mcpBashInput{
		Command:     "blocked='" + missingCurl + "'; $blocked",
		Description: "runtime-expanded blocked command",
	})
	require.True(t, dynamic.IsError)
	require.Contains(t, dynamic.Content[0].(*mcp.TextContent).Text, "not allowed")

	agent := callMCPTool(t, client, "Bash", mcpBashInput{
		Command:     "blocked='" + missingClaude + "'; $blocked",
		Description: "runtime-expanded agent command",
	})
	require.True(t, agent.IsError)
	agentText := agent.Content[0].(*mcp.TextContent).Text
	require.True(t, strings.Contains(agentText, "agentguard") || strings.Contains(agentText, "not allowed"), agentText)

	nestedAgent := callMCPTool(t, client, "Bash", mcpBashInput{
		Command:     "bash -lc '" + missingClaude + "'",
		Description: "nested missing agent command",
	})
	require.True(t, nestedAgent.IsError)
	require.Contains(t, nestedAgent.Content[0].(*mcp.TextContent).Text, "agentguard")

	encoded := callMCPTool(t, client, "Bash", mcpBashInput{
		Command:     "powershell -EncodedCommand " + encodeMCPPowerShellPayload("& '"+missingClaude+"'"),
		Description: "encoded agent command",
	})
	require.True(t, encoded.IsError)
	require.Contains(t, encoded.Content[0].(*mcp.TextContent).Text, "agentguard")
}

func encodeMCPPowerShellPayload(value string) string {
	raw := make([]byte, 0, len(value)*2)
	for _, r := range value {
		raw = append(raw, byte(r), byte(r>>8))
	}
	return base64.StdEncoding.EncodeToString(raw)
}

func TestMCPServerWriteRefusesConfigFileInLimitedRun(t *testing.T) {
	workingDir := t.TempDir()
	dbDir := t.TempDir()
	conn, err := db.Connect(t.Context(), dbDir)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Release(dbDir)) })
	perms := permission.NewPermissionService(t.Context(), workingDir, false, nil, db.New(conn),
		permission.WithConfigFiles(func(path string) bool { return filepath.Base(path) == "rush.json" }))
	perms.AutoApproveSession("owner-session")
	allowlist, err := permission.BuildRunAllowlist(permission.RunAllowlistSpec{
		Restrict:   true,
		AllowTools: []string{"write:write"},
	})
	require.NoError(t, err)
	manager, ok := perms.(permission.SessionRunAllowlistManager)
	require.True(t, ok)
	manager.SetSessionRunAllowlist("owner-session", allowlist)

	client := connectMCPTestClient(t, newMCPTestServer(t, perms, "owner-session", workingDir, nil))
	allowed := callMCPTool(t, client, "Write", mcpWriteInput{Path: "notes.txt", Content: "ok"})
	require.False(t, allowed.IsError)
	refused := callMCPTool(t, client, "Write", mcpWriteInput{Path: "rush.json", Content: "{}"})
	require.True(t, refused.IsError)
	require.Contains(t, refused.Content[0].(*mcp.TextContent).Text, "Rush config file")
	require.NoFileExists(t, filepath.Join(workingDir, "rush.json"))
}

func TestMCPWriteHonoursForbiddenWrites(t *testing.T) {
	workingDir := t.TempDir()
	t.Setenv("RUSH_FORBID_WRITES", filepath.Join(workingDir, "out.json"))
	perms := newMCPTestPermissionService(t, workingDir)
	perms.AutoApproveSession("owner-session")
	client := connectMCPTestClient(t, newMCPTestServer(t, perms, "owner-session", workingDir, nil))

	denied := callMCPTool(t, client, "Write", mcpWriteInput{Path: "out.json", Content: "nope"})
	require.True(t, denied.IsError)
	require.NoFileExists(t, filepath.Join(workingDir, "out.json"))
	allowed := callMCPTool(t, client, "Write", mcpWriteInput{Path: "other.json", Content: "ok"})
	require.False(t, allowed.IsError)
}

func TestMCPServerRestrictedSessionAllowlistUsesBashInput(t *testing.T) {
	workingDir := t.TempDir()
	path := filepath.Join(workingDir, "read.txt")
	require.NoError(t, os.WriteFile(path, []byte("allowed read"), 0o644))

	base := newMCPTestPermissionService(t, workingDir)
	perms := &recordingMCPPermissionService{Service: base}
	perms.AutoApproveSession("owner-session")
	allowlist, err := permission.BuildRunAllowlist(permission.RunAllowlistSpec{
		Restrict:   true,
		AllowTools: []string{"view:read"},
		AllowBash:  []string{"echo"},
	})
	require.NoError(t, err)
	allowlistManager, ok := base.(permission.SessionRunAllowlistManager)
	require.True(t, ok)
	ownerCallID := "mcp-test-" + uuid.NewString()
	allowlistManager.SetSessionRunAllowlistForCall("owner-session", allowlist, ownerCallID)
	t.Cleanup(func() {
		allowlistManager.ClearSessionRunAllowlistForCall("owner-session", ownerCallID)
	})

	client := connectMCPTestClient(t, newMCPTestServer(t, perms, "owner-session", workingDir, nil))
	readResult := callMCPTool(t, client, "Read", map[string]any{"path": path})
	require.False(t, readResult.IsError)
	bashResult := callMCPTool(t, client, "Bash", mcpBashInput{Command: "echo allowed", Description: "allowed command"})
	require.False(t, bashResult.IsError)
	deniedCommand := callMCPTool(t, client, "Bash", mcpBashInput{Command: "whoami", Description: "denied command"})
	require.True(t, deniedCommand.IsError)
	deniedTool := callMCPTool(t, client, "Write", mcpWriteInput{Path: "denied.txt", Content: "nope"})
	require.True(t, deniedTool.IsError)
	require.NoFileExists(t, filepath.Join(workingDir, "denied.txt"))

	requests := perms.Requests()
	require.Len(t, requests, 4)
	for _, request := range requests {
		require.Equal(t, "owner-session", request.SessionID)
	}
	var sawBash bool
	for _, request := range requests {
		if request.ToolName != "bash" {
			continue
		}
		input, ok := request.Params.(mcpBashInput)
		require.True(t, ok, "bash permission params must retain mcpBashInput")
		sawBash = sawBash || input.Command == "echo allowed"
	}
	require.True(t, sawBash)
}

func TestMCPServerAutoApproveDoesNotCrossSession(t *testing.T) {
	workingDir := t.TempDir()
	path := filepath.Join(workingDir, "read.txt")
	require.NoError(t, os.WriteFile(path, []byte("session A"), 0o644))

	base := newMCPTestPermissionService(t, workingDir)
	perms := &recordingMCPPermissionService{Service: base}
	perms.AutoApproveSession("session-A")
	clientA := connectMCPTestClient(t, newMCPTestServer(t, perms, "session-A", workingDir, nil))
	clientB := connectMCPTestClient(t, newMCPTestServer(t, perms, "session-B", workingDir, nil))

	allowed := callMCPTool(t, clientA, "Read", map[string]any{"path": path})
	require.False(t, allowed.IsError)

	permissionCtx, permissionCancel := context.WithCancel(t.Context())
	defer permissionCancel()
	permissionEvents := base.Subscribe(permissionCtx)
	callCtx, callCancel := context.WithCancel(t.Context())
	defer callCancel()
	type callResult struct {
		result *mcp.CallToolResult
		err    error
	}
	callDone := make(chan callResult, 1)
	go func() {
		result, err := clientB.CallTool(callCtx, &mcp.CallToolParams{
			Name:      "Read",
			Arguments: map[string]any{"path": path},
		})
		callDone <- callResult{result: result, err: err}
	}()

	var requested permission.PermissionRequest
	deadlockFence := time.NewTimer(5 * time.Second)
	defer deadlockFence.Stop()
	for {
		select {
		case event := <-permissionEvents:
			if event.Payload.SessionID != "session-B" {
				continue
			}
			requested = event.Payload
			base.Deny(requested)
			goto denied
		case <-deadlockFence.C:
			t.Fatal("session-B permission request was not published")
		}
	}

denied:
	select {
	case outcome := <-callDone:
		require.NoError(t, outcome.err)
		require.NotNil(t, outcome.result)
		require.True(t, outcome.result.IsError)
		require.Len(t, outcome.result.Content, 1)
		require.Equal(t, "read denied", outcome.result.Content[0].(*mcp.TextContent).Text)
	case <-deadlockFence.C:
		t.Fatal("session-B MCP call did not finish after its exact permission request was denied")
	}
	require.Equal(t, "session-B", requested.SessionID)
	requests := perms.Requests()
	require.Len(t, requests, 2)
	require.Equal(t, "session-A", requests[0].SessionID)
	require.Equal(t, "session-B", requests[1].SessionID)
	require.Equal(t, requested.ToolCallID, requests[1].ToolCallID)
}

func TestNewRushMCPServerRejectsMissingSessionWithPermissions(t *testing.T) {
	workingDir := t.TempDir()
	perms := newMCPTestPermissionService(t, workingDir)

	srv, err := newRushMCPServer(t.Context(), perms, nil, "", workingDir, "", nil)
	require.Error(t, err)
	require.Nil(t, srv)
}

func TestNewRushMCPServerAllowsMissingSessionWithoutPermissions(t *testing.T) {
	srv, err := newRushMCPServer(t.Context(), nil, nil, "", t.TempDir(), "test-token", nil)
	require.NoError(t, err)
	srv.Stop()
}

func TestMCPServerExternalPermissionRequestCarriesSessionID(t *testing.T) {
	workingDir := t.TempDir()
	base := newMCPTestPermissionService(t, workingDir)
	perms := &recordingMCPPermissionService{Service: base, deny: true}
	srv := newMCPTestServer(t, perms, "external-owner", workingDir, testExternalMCPProxy{})
	client := connectMCPTestClient(t, srv)

	result := callMCPTool(t, client, "external__ping", map[string]any{"value": "x"})
	require.True(t, result.IsError)
	requests := perms.Requests()
	require.Len(t, requests, 1)
	require.Equal(t, "external-owner", requests[0].SessionID)
	require.Equal(t, "mcp_external__ping", requests[0].ToolName)
}

// Revert-check: registerWebFetchTool: pass NewWebFetchTool an unguarded client.
func TestMCPWebFetchRefusesLoopback(t *testing.T) {
	var hits atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
	t.Cleanup(target.Close)
	workingDir := t.TempDir()
	perms := newMCPTestPermissionService(t, workingDir)
	perms.AutoApproveSession("owner-session")
	client := connectMCPTestClient(t, newMCPTestServer(t, perms, "owner-session", workingDir, nil))

	result := callMCPTool(t, client, "web_fetch", map[string]any{"url": target.URL})

	require.True(t, result.IsError)
	require.Contains(t, result.Content[0].(*mcp.TextContent).Text, "Failed to fetch URL")
	require.Zero(t, hits.Load())
}
