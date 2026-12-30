package sdk_test

// The task #923 acceptance oracle: two application-mode Clients in one
// process get independent MCP registries. The first Open takes the
// process-wide owner exactly as before; the second must NOT fail with
// ErrOwnerBusy — it reserves a standalone owner (mcp.AcquireStandalone,
// routed through app.WithMCPOwner) — and a server configured in the first
// client must stay invisible to the second client's model-facing surfaces
// (tool schemas and rush_info output), while each client's own server
// stays visible. Closing the second client must not disturb the first
// client's live registry.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	internalmcp "github.com/PHPCraftdream/rush/internal/agent/tools/mcp"
	"github.com/PHPCraftdream/rush/internal/session/heartbeat"
	"github.com/PHPCraftdream/rush/sdk"
	modelmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"
)

func TestTwoApplicationClientsCoexistWithIndependentMCPRegistries(t *testing.T) {
	isolateGlobalConfigForWorkdirTest(t)

	const (
		serverA     = "two-app-mcp-a"
		toolA       = "two-app-tool-a"
		markerA     = "TWO_APP_CLIENT_A_OK"
		callIDA     = "two-app-rush-info-a"
		serverB     = "two-app-mcp-b"
		toolB       = "two-app-tool-b"
		markerB     = "TWO_APP_CLIENT_B_OK"
		callIDB     = "two-app-rush-info-b"
		initTimeout = 10 * time.Second
	)

	newISOLATEDMCPServer := func(serverName, toolName string) *httptest.Server {
		server := modelmcp.NewServer(
			&modelmcp.Implementation{Name: serverName},
			&modelmcp.ServerOptions{},
		)
		modelmcp.AddTool(server, &modelmcp.Tool{Name: toolName},
			func(context.Context, *modelmcp.CallToolRequest, any) (*modelmcp.CallToolResult, any, error) {
				return &modelmcp.CallToolResult{}, nil, nil
			})
		httpServer := httptest.NewServer(modelmcp.NewStreamableHTTPHandler(
			func(*http.Request) *modelmcp.Server { return server }, nil,
		))
		t.Cleanup(httpServer.Close)
		return httpServer
	}

	mcpA := newISOLATEDMCPServer(serverA, toolA)
	mcpB := newISOLATEDMCPServer(serverB, toolB)
	providerA := newR17MCPIsolationProvider(t, markerA, callIDA)
	providerB := newR17MCPIsolationProvider(t, markerB, callIDB)

	writeApplicationConfig := func(dir, serverName, mcpURL string, providerURL string) {
		t.Helper()
		config := map[string]any{
			"disable_default_providers": true,
			"providers": map[string]any{
				"probe": map[string]any{
					"id": "probe", "name": "probe", "type": "openai-compat",
					"base_url": providerURL, "api_key": "probe", "discover_models": false,
					"models": []any{map[string]any{
						"id": "probe", "name": "probe", "context_window": 200000,
						"default_max_tokens": 1000,
					}},
				},
			},
			"models": map[string]any{
				"smart": map[string]string{"provider": "probe", "model": "probe"},
				"fast":  map[string]string{"provider": "probe", "model": "probe"},
			},
			"mcp": map[string]any{
				serverName: map[string]any{
					"type": "http", "url": mcpURL, "enabled_in_cli": true,
				},
			},
		}
		configData, err := json.Marshal(config)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(dir, "rush.json"), configData, 0o600))
	}

	dirA := t.TempDir()
	writeApplicationConfig(dirA, serverA, mcpA.URL, providerA.URL)
	dirB := t.TempDir()
	writeApplicationConfig(dirB, serverB, mcpB.URL, providerB.URL)

	// First client: the process-wide MCP owner, exactly the pre-#923 path.
	clientA, err := sdk.Open(context.Background(), sdk.Options{
		WorkingDir: dirA,
		MCP:        sdk.MCPAll,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = clientA.Close() })

	require.Eventually(t, func() bool {
		state, ok := internalmcp.GetState(serverA)
		return ok && state.State == internalmcp.StateConnected && state.Counts.Tools == 1
	}, initTimeout, 10*time.Millisecond, "client A's MCP server must connect")

	// THE acceptance point: the second application-mode Open must not fail
	// with ErrOwnerBusy while client A is live. It reserves a standalone
	// owner via sdk's AcquireStandalone fallback and app.WithMCPOwner.
	clientB, err := sdk.Open(context.Background(), sdk.Options{
		WorkingDir: dirB,
		MCP:        sdk.MCPAll,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = clientB.Close() })

	require.Eventually(t, func() bool {
		state, ok := internalmcp.GetState(serverB)
		return ok && state.State == internalmcp.StateConnected && state.Counts.Tools == 1
	}, initTimeout, 10*time.Millisecond, "client B's MCP server must connect alongside client A's")

	// Client A's surfaces see only client A's server.
	runA, err := clientA.Run(context.Background(), sdk.RunRequest{
		Prompt:      "Inspect rush_info and finish with the marker.",
		Mode:        sdk.RunModeJSON,
		Stdout:      io.Discard,
		HideSpinner: true,
	})
	require.NoError(t, err)
	require.Equal(t, markerA, runA.FinalText)
	firstA, secondA := providerA.mainBodies(t)
	toolNamesA := r14ToolNamesFromBody(firstA)
	require.Contains(t, toolNamesA, "mcp_"+serverA+"_"+toolA)
	require.NotContains(t, toolNamesA, "mcp_"+serverB+"_"+toolB)
	require.Contains(t, string(secondA), serverA)
	require.NotContains(t, string(secondA), serverB)
	require.NotContains(t, string(secondA), toolB)

	// Client B's surfaces see only client B's server: client A's configured
	// server must not leak into B's tool schemas or rush_info output.
	runB, err := clientB.Run(context.Background(), sdk.RunRequest{
		Prompt:      "Inspect rush_info and finish with the marker.",
		Mode:        sdk.RunModeJSON,
		Stdout:      io.Discard,
		HideSpinner: true,
	})
	require.NoError(t, err)
	require.Equal(t, markerB, runB.FinalText)
	firstB, secondB := providerB.mainBodies(t)
	toolNamesB := r14ToolNamesFromBody(firstB)
	require.Contains(t, toolNamesB, "mcp_"+serverB+"_"+toolB)
	require.NotContains(t, toolNamesB, "mcp_"+serverA+"_"+toolA)
	require.Contains(t, string(secondB), serverB)
	require.NotContains(t, string(secondB), serverA)
	require.NotContains(t, string(secondB), toolA)

	// Closing the second client tears down only its own registry entries:
	// client B's server disappears while client A's stays connected.
	closeResult := clientB.Close()
	require.False(t, closeResult.Forced, "client B's shutdown must not go forced: it would leave its MCP close in flight")
	require.Eventually(t, func() bool {
		_, ok := internalmcp.GetState(serverB)
		return !ok
	}, initTimeout, 10*time.Millisecond, "client B's registry entries must be cleaned up on Close")
	require.Never(t, func() bool {
		state, ok := internalmcp.GetState(serverA)
		return !ok || state.State != internalmcp.StateConnected
	}, 300*time.Millisecond, 20*time.Millisecond, "client B's Close must not disturb client A's MCP session")
}

// TestTwoApplicationClientsBatchQuestionIsolation (SDK-Q-1): two
// application-mode Clients on ONE data directory. Client B, holding its
// own scope, sees nothing of A's seeded question; after A is closed, a
// reopened Client with A's scope lists A's question, replays A's exact
// answer, and a DIFFERENT byte sequence for the same reference is a typed
// conflict. Seeding uses the real store primitives on a second
// connection — never raw SQL.
func TestTwoApplicationClientsBatchQuestionIsolation(t *testing.T) {
	isolateGlobalConfig(t)
	workDir := evalTempDir(t)
	clientA, err := sdk.Open(context.Background(), sdk.Options{WorkingDir: workDir})
	require.NoError(t, err)
	clientB, err := sdk.Open(context.Background(), sdk.Options{WorkingDir: workDir})
	require.NoError(t, err)
	t.Cleanup(func() { _ = clientB.Close() })
	conn := openQuestionSeedConn(t, workDir)

	a := seedBatchQuestion(t, conn, "two-app-bq-root", "two-app-bq-node", "owner-a", "child-a",
		"call-two-app", "Which HOST?", []string{"h1"})
	scopeA := batchQuestionScope("owner-a")
	scopeB := batchQuestionScope("owner-b")

	// Client B with its own scope sees nothing of A's root or question.
	foreign, _, err := clientB.ListBatchQuestions(context.Background(), scopeB, a.RootID)
	require.NoError(t, err)
	require.Empty(t, foreign)
	_, err = clientB.AnswerBatchQuestion(context.Background(), scopeB, sdk.BatchQuestionRef{
		RootID: a.RootID, NodeID: a.NodeID, Token: a.Token, Sequence: a.Sequence, RouteRevision: a.RouteRevision,
	}, "h2")
	require.ErrorIs(t, err, sdk.ErrBatchQuestionNotFound)

	// Client A answers exactly once.
	first, err := clientA.AnswerBatchQuestion(context.Background(), scopeA, sdk.BatchQuestionRef{
		RootID: a.RootID, NodeID: a.NodeID, Token: a.Token, Sequence: a.Sequence, RouteRevision: a.RouteRevision,
	}, "h1")
	require.NoError(t, err)
	require.False(t, first.Replayed)
	closeResult := clientA.Close()
	require.False(t, closeResult.Forced)
	require.Empty(t, closeResult.CleanupErrors)

	// A reopened Client with A's scope lists A's question and replays the
	// exact same bytes; different bytes for the same reference are a typed
	// conflict.
	clientC, err := sdk.Open(context.Background(), sdk.Options{WorkingDir: workDir})
	require.NoError(t, err)
	t.Cleanup(func() { _ = clientC.Close() })
	replayList, _, err := clientC.ListBatchQuestions(context.Background(), scopeA, a.RootID)
	require.NoError(t, err)
	require.Len(t, replayList, 1)
	replay, err := clientC.AnswerBatchQuestion(context.Background(), scopeA, sdk.BatchQuestionRef{
		RootID: a.RootID, NodeID: a.NodeID, Token: a.Token, Sequence: a.Sequence, RouteRevision: a.RouteRevision,
	}, "h1")
	require.NoError(t, err)
	require.True(t, replay.Replayed, "byte-identical replay of the accepted answer must be classified as replayed")
	_, err = clientC.AnswerBatchQuestion(context.Background(), scopeA, sdk.BatchQuestionRef{
		RootID: a.RootID, NodeID: a.NodeID, Token: a.Token, Sequence: a.Sequence, RouteRevision: a.RouteRevision,
	}, "DIFFERENT")
	require.ErrorIs(t, err, sdk.ErrBatchQuestionConflict)
}

// Regression coverage for heartbeat ownership through the public SDK Open/Run/Close path.
type heartbeatSnapshot struct {
	Workspace string            `json:"workspace"`
	Session   string            `json:"session"`
	State     string            `json:"state"`
	Slots     map[string]string `json:"slots_at_start"`
}

func heartbeatSnapshots(t *testing.T, dir string) map[string]heartbeatSnapshot {
	t.Helper()
	heartbeat.FlushForTest()
	files, err := os.ReadDir(dir)
	require.NoError(t, err)
	out := make(map[string]heartbeatSnapshot, len(files))
	for _, file := range files {
		if file.IsDir() || filepath.Ext(file.Name()) != ".json" {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, file.Name()))
		require.NoError(t, err)
		var snapshot heartbeatSnapshot
		require.NoError(t, json.Unmarshal(data, &snapshot))
		out[snapshot.Session] = snapshot
	}
	return out
}

func writeHeartbeatProbeConfig(t *testing.T, workDir, baseURL, model string) {
	t.Helper()
	config := fmt.Sprintf(`{
  "disable_default_providers": true,
  "providers": {"probe": {
    "id": "probe", "name": "probe", "type": "openai-compat",
    "base_url": %q, "api_key": "probe", "discover_models": false,
    "models": [
      {"id": "probe-a", "name": "probe-a", "context_window": 200000, "default_max_tokens": 1000},
      {"id": "probe-b", "name": "probe-b", "context_window": 200000, "default_max_tokens": 1000}
    ]
  }},
  "models": {
    "smart": {"provider": "probe", "model": %q},
    "fast": {"provider": "probe", "model": %q}
  }
}`, baseURL, model, model)
	require.NoError(t, os.WriteFile(filepath.Join(workDir, "rush.json"), []byte(config), 0o600))
}

func gatedHeartbeatProvider(t *testing.T, started, release chan struct{}) *httptest.Server {
	t.Helper()
	var once sync.Once
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		once.Do(func() { close(started) })
		<-release
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		fmt.Fprint(w, `data: {"id":"heartbeat","object":"chat.completion.chunk","created":1,"model":"probe","choices":[{"index":0,"delta":{"role":"assistant","content":"HEARTBEAT_OK"},"finish_reason":null}]}`+"\n\n")
		if flusher != nil {
			flusher.Flush()
		}
		fmt.Fprint(w, `data: {"id":"heartbeat","object":"chat.completion.chunk","created":1,"model":"probe","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":17,"completion_tokens":5,"total_tokens":22}}`+"\n\ndata: [DONE]\n\n")
		if flusher != nil {
			flusher.Flush()
		}
	}))
	t.Cleanup(server.Close)
	return server
}

type heartbeatRun struct {
	result *sdk.RunResult
	err    error
}

func runHeartbeatClient(client *sdk.Client, sessionID string) <-chan heartbeatRun {
	done := make(chan heartbeatRun, 1)
	go func() {
		result, err := client.Run(context.Background(), sdk.RunRequest{
			Prompt:            "reply with the marker",
			Mode:              sdk.RunModeJSON,
			ContinueSessionID: sessionID,
			Stdout:            io.Discard,
			HideSpinner:       true,
		})
		done <- heartbeatRun{result: result, err: err}
	}()
	return done
}

// Regression: app.OwnHeartbeat(false) instead of ephemeral true would publish this library session snapshot.
func TestSDKHeartbeatEphemeralLibraryDoesNotPublishBesideApplicationClient(t *testing.T) {
	isolateGlobalConfigForWorkdirTest(t)
	heartbeatDir := t.TempDir()
	t.Setenv("RUSH_HEARTBEAT_DIR", heartbeatDir)

	started, release := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	defer unblock()
	libraryProvider := gatedHeartbeatProvider(t, started, release)
	library, err := sdk.Open(context.Background(), sdk.Options{
		Mode:          sdk.ModeLibrary,
		LibraryConfig: libraryConfigFor(libraryProvider.URL, "sk-library-secret"),
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = library.Close() })

	startedApp, releaseApp := make(chan struct{}), make(chan struct{})
	var releaseAppOnce sync.Once
	unblockApp := func() { releaseAppOnce.Do(func() { close(releaseApp) }) }
	defer unblockApp()
	provider := gatedHeartbeatProvider(t, startedApp, releaseApp)
	workDir := t.TempDir()
	dataDir := filepath.Join(workDir, ".rush")
	writeHeartbeatProbeConfig(t, workDir, provider.URL, "probe-a")
	seedTenantSession(t, workDir, "heartbeat-normal-sibling")
	application, err := sdk.Open(context.Background(), sdk.Options{WorkingDir: workDir, DataDir: dataDir})
	require.NoError(t, err)
	t.Cleanup(func() { _ = application.Close() })

	const librarySession = "heartbeat-ephemeral-library"
	libraryRun := runHeartbeatClient(library, librarySession)
	select {
	case <-started:
	case <-time.After(30 * time.Second):
		t.Fatal("ephemeral library run did not reach the HTTP fixture")
	}
	appRun := runHeartbeatClient(application, "heartbeat-normal-sibling")
	select {
	case <-startedApp:
	case <-time.After(30 * time.Second):
		t.Fatal("application run did not reach the HTTP fixture")
	}

	rows := heartbeatSnapshots(t, heartbeatDir)
	require.NotContains(t, rows, librarySession, "ephemeral library runs must not write snapshots")
	require.Equal(t, "running", rows["heartbeat-normal-sibling"].State)

	unblock()
	select {
	case done := <-libraryRun:
		require.NoError(t, done.err)
		require.Equal(t, "HEARTBEAT_OK", done.result.FinalText)
	case <-time.After(30 * time.Second):
		t.Fatal("library run did not finish after releasing the HTTP fixture")
	}
	unblockApp()
	select {
	case done := <-appRun:
		require.NoError(t, done.err)
		require.Equal(t, "HEARTBEAT_OK", done.result.FinalText)
	case <-time.After(30 * time.Second):
		t.Fatal("application run did not finish after releasing the HTTP fixture")
	}
	rows = heartbeatSnapshots(t, heartbeatDir)
	require.NotContains(t, rows, librarySession)
	require.Equal(t, "running", rows["heartbeat-normal-sibling"].State)

	require.False(t, library.Close().Forced)
	rows = heartbeatSnapshots(t, heartbeatDir)
	require.NotContains(t, rows, librarySession, "ephemeral heartbeat row must remain absent after library Close")
	require.Equal(t, "running", rows["heartbeat-normal-sibling"].State, "closing ephemeral library client must not stop its normal sibling")
	require.False(t, application.Close().Forced)
	require.Equal(t, "stopped", heartbeatSnapshots(t, heartbeatDir)["heartbeat-normal-sibling"].State)
}

// Regression: removing shutdownOwner's ownerID filter must not stop the other live SDK owner's row.
func TestSDKHeartbeatApplicationOwnersShutdownIndependently(t *testing.T) {
	for _, firstClose := range []string{"a", "b"} {
		t.Run("close-"+firstClose+"-first", func(t *testing.T) {
			isolateGlobalConfigForWorkdirTest(t)
			heartbeatDir := t.TempDir()
			t.Setenv("RUSH_HEARTBEAT_DIR", heartbeatDir)

			startedA, releaseA := make(chan struct{}), make(chan struct{})
			startedB, releaseB := make(chan struct{}), make(chan struct{})
			var releaseAOnce, releaseBOnce sync.Once
			unblockA := func() { releaseAOnce.Do(func() { close(releaseA) }) }
			unblockB := func() { releaseBOnce.Do(func() { close(releaseB) }) }
			defer unblockA()
			defer unblockB()
			providerA := gatedHeartbeatProvider(t, startedA, releaseA)
			providerB := gatedHeartbeatProvider(t, startedB, releaseB)
			workA, workB := t.TempDir(), t.TempDir()
			writeHeartbeatProbeConfig(t, workA, providerA.URL, "probe-a")
			writeHeartbeatProbeConfig(t, workB, providerB.URL, "probe-b")
			const sessionA, sessionB = "heartbeat-owner-a", "heartbeat-owner-b"
			seedTenantSession(t, workA, sessionA)
			seedTenantSession(t, workB, sessionB)
			clientA, err := sdk.Open(context.Background(), sdk.Options{WorkingDir: workA, DataDir: filepath.Join(workA, ".rush")})
			require.NoError(t, err)
			t.Cleanup(func() { _ = clientA.Close() })

			runA := runHeartbeatClient(clientA, sessionA)
			select {
			case <-startedA:
			case <-time.After(30 * time.Second):
				t.Fatal("client A run did not reach the HTTP fixture")
			}
			rows := heartbeatSnapshots(t, heartbeatDir)
			require.Equal(t, "running", rows[sessionA].State)
			require.Equal(t, workA, rows[sessionA].Workspace)
			require.Equal(t, "probe/probe-a", rows[sessionA].Slots["smart"])

			// Opening client B now exercises App.Init after A already published its row.
			clientB, err := sdk.Open(context.Background(), sdk.Options{WorkingDir: workB, DataDir: filepath.Join(workB, ".rush")})
			require.NoError(t, err)
			t.Cleanup(func() { _ = clientB.Close() })
			runB := runHeartbeatClient(clientB, sessionB)
			select {
			case <-startedB:
			case <-time.After(30 * time.Second):
				t.Fatal("client B run did not reach the HTTP fixture")
			}
			rows = heartbeatSnapshots(t, heartbeatDir)
			require.Equal(t, "running", rows[sessionA].State)
			require.Equal(t, "running", rows[sessionB].State)
			require.Equal(t, workA, rows[sessionA].Workspace)
			require.Equal(t, workB, rows[sessionB].Workspace)
			require.Equal(t, "probe/probe-a", rows[sessionA].Slots["smart"])
			require.Equal(t, "probe/probe-b", rows[sessionB].Slots["smart"])

			unblockA()
			unblockB()
			for _, done := range []<-chan heartbeatRun{runA, runB} {
				select {
				case outcome := <-done:
					require.NoError(t, outcome.err)
					require.Equal(t, "HEARTBEAT_OK", outcome.result.FinalText)
				case <-time.After(30 * time.Second):
					t.Fatal("SDK run did not finish after releasing its HTTP fixture")
				}
			}
			rows = heartbeatSnapshots(t, heartbeatDir)
			require.Equal(t, "running", rows[sessionA].State)
			require.Equal(t, "running", rows[sessionB].State)

			first, second := clientA, clientB
			firstSession, secondSession := sessionA, sessionB
			if firstClose == "b" {
				first, second = clientB, clientA
				firstSession, secondSession = sessionB, sessionA
			}
			require.False(t, first.Close().Forced)
			rows = heartbeatSnapshots(t, heartbeatDir)
			require.Equal(t, "stopped", rows[firstSession].State)
			require.Equal(t, "running", rows[secondSession].State, "closing one SDK owner must leave its sibling running")
			require.Equal(t, workA, rows[sessionA].Workspace)
			require.Equal(t, workB, rows[sessionB].Workspace)
			require.Equal(t, "probe/probe-a", rows[sessionA].Slots["smart"])
			require.Equal(t, "probe/probe-b", rows[sessionB].Slots["smart"])
			require.False(t, second.Close().Forced)
			rows = heartbeatSnapshots(t, heartbeatDir)
			require.Equal(t, "stopped", rows[sessionA].State)
			require.Equal(t, "stopped", rows[sessionB].State)
			require.Equal(t, workA, rows[sessionA].Workspace)
			require.Equal(t, workB, rows[sessionB].Workspace)
			require.Equal(t, "probe/probe-a", rows[sessionA].Slots["smart"])
			require.Equal(t, "probe/probe-b", rows[sessionB].Slots["smart"])
		})
	}
}

// Regression: drop HeartbeatOwner in BuildSessionAgent. The sub-agent and the turn that wakes the
// parent run on detached contexts: their rows then have no folder and stay running after Close.
func TestSDKHeartbeatDelegatedCallBelongsToItsClient(t *testing.T) {
	isolateGlobalConfigForWorkdirTest(t)
	heartbeatDir := t.TempDir()
	t.Setenv("RUSH_HEARTBEAT_DIR", heartbeatDir)

	childSeen, parentAnswered, parentWoken := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var parentCalls atomic.Int32
	var child sync.Once
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		names := r14ToolNamesFromBody(body)
		if containsName(names, "agent") {
			switch parentCalls.Add(1) {
			case 1:
				sseChunks(t, w, []map[string]any{
					toolCallChunkNamed("probe-a", "call_delegate", "agent", map[string]any{"prompt": "reply with the marker"}),
					finishChunk("probe-a", "tool_calls"),
				})
				return
			case 2:
				defer close(parentAnswered)
			case 3:
				defer close(parentWoken)
			}
		} else if len(names) > 0 {
			child.Do(func() { close(childSeen) })
			// The sub-agent ends after the parent's turn, so its result wakes the parent.
			select {
			case <-parentAnswered:
			case <-r.Context().Done():
				return
			}
		}
		sseChunks(t, w, []map[string]any{textChunk("probe-a", "HEARTBEAT_OK"), finishChunk("probe-a", "stop")})
	}))
	t.Cleanup(server.Close)

	workDir := t.TempDir()
	writeHeartbeatProbeConfig(t, workDir, server.URL, "probe-a")
	const sessionID = "heartbeat-delegating"
	seedTenantSession(t, workDir, sessionID)
	client, err := sdk.Open(context.Background(), sdk.Options{WorkingDir: workDir, DataDir: filepath.Join(workDir, ".rush")})
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })

	select {
	case done := <-runHeartbeatClient(client, sessionID):
		require.NoError(t, done.err)
	case <-time.After(2 * time.Minute):
		t.Fatal("delegating run did not finish")
	}
	for name, seen := range map[string]chan struct{}{"sub-agent": childSeen, "woken parent": parentWoken} {
		select {
		case <-seen:
		case <-time.After(time.Minute):
			t.Fatalf("the %s never called the provider", name)
		}
	}
	require.False(t, client.Close().Forced)
	rows := heartbeatSnapshots(t, heartbeatDir)
	require.Contains(t, rows, sessionID)
	for session, row := range rows {
		require.Equal(t, workDir, row.Workspace, "row %s", session)
		require.Equal(t, "stopped", row.State, "row %s", session)
	}
}
