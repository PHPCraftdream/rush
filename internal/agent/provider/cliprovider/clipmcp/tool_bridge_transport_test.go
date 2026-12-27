package clipmcp

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"charm.land/fantasy"
	"github.com/PHPCraftdream/rush/internal/agent/provider/cliprovider/clipspec"
	"github.com/PHPCraftdream/rush/internal/agent/provider/cliprovider/cliptool"
	session "github.com/PHPCraftdream/rush/internal/session/service"
	"github.com/stretchr/testify/require"
)

type bridgeSchemaSessions struct{ session.Service }

func TestToolBridgeExactLegacySchemas(t *testing.T) {
	definitions, err := BuiltinBridgeTools()
	require.NoError(t, err)
	srv, err := newRushMCPServer(WithToolBridge(t.Context(), nil), nil, bridgeSchemaSessions{}, "session", t.TempDir(), "test-token", nil)
	require.NoError(t, err)
	t.Cleanup(srv.Stop)
	client := connectMCPTestClient(t, srv)
	listed, err := client.ListTools(t.Context(), nil)
	require.NoError(t, err)
	require.Len(t, listed.Tools, len(definitions))
	byName := map[string]BridgeTool{}
	for _, definition := range definitions {
		byName[definition.WireName] = definition
	}
	for _, tool := range listed.Tools {
		definition, ok := byName[tool.Name]
		require.True(t, ok)
		require.Equal(t, definition.Description, tool.Description, "Legacy wire description unchanged")
		raw, err := json.Marshal(tool.InputSchema)
		require.NoError(t, err)
		require.JSONEq(t, string(definition.InputSchema), string(raw), "Legacy full wire schema unchanged")
	}
}

func TestToolBridgeTrustedContextValues(t *testing.T) {
	request := context.WithValue(t.Context(), bridgeTrustedKey{}, "untrusted")
	trusted := context.WithValue(t.Context(), bridgeTrustedKey{}, "trusted")
	require.Equal(t, "trusted", cliptool.NewBridgeRequestContext(request, trusted).Value(bridgeTrustedKey{}), "Invocation trust must not use HTTP/global state")
}

func TestToolBridgeMediaEndToEnd(t *testing.T) {
	for _, response := range []fantasy.ToolResponse{
		fantasy.NewImageResponse([]byte{1, 2}, "image/png"),
		fantasy.NewMediaResponse([]byte{3, 4}, "audio/wav"),
		fantasy.NewMediaResponse([]byte{5}, "image/jpeg"),
		fantasy.NewTextErrorResponse("denial"),
	} {
		t.Run(response.Type+response.MediaType, func(t *testing.T) {
			response.IsError = true
			bridge := testToolBridge{tools: []BridgeTool{bridgeTestTool()}, call: func(_ context.Context, _ fantasy.ToolCall) (fantasy.ToolResponse, error) { return response, nil }}
			client := connectMCPTestClient(t, newBridgeTestServer(t, t.Context(), bridge))
			result := callMCPTool(t, client, "Bash", map[string]any{"command": "media"})
			expected, err := bridgeMCPResult(response)
			require.NoError(t, err)
			// go-sdk v1.8 stamps transport metadata (Meta serverInfo, resultType)
			// on every result; the bridge's own contract is content + IsError.
			require.Equal(t, expected.Content, result.Content, "MCP transport preserves media bytes/type")
			require.Equal(t, expected.IsError, result.IsError, "MCP transport preserves IsError")
			require.Equal(t, expected.StructuredContent, result.StructuredContent)
		})
	}
}

// Revert-check: mcpserver.go's trackToolCalls call; without it the bridge call
// runs unreported.
func TestToolBridgeCallIsReportedToTheWatchdog(t *testing.T) {
	var running atomic.Int32
	ctx, tracker := clipspec.TrackTools(clipspec.WithToolActivity(t.Context(), clipspec.ToolActivity{
		Started:  func(string, string) { running.Add(1) },
		Finished: func() { running.Add(-1) },
	}))
	require.NotNil(t, tracker)
	var during atomic.Int32
	bridge := testToolBridge{tools: []BridgeTool{bridgeTestTool()}, call: func(context.Context, fantasy.ToolCall) (fantasy.ToolResponse, error) {
		during.Store(running.Load())
		return fantasy.NewTextResponse("ok"), nil
	}}
	client := connectMCPTestClient(t, newBridgeTestServer(t, ctx, bridge))
	callMCPTool(t, client, "Bash", map[string]any{"command": "x"})
	require.Equal(t, int32(1), during.Load())
	require.Zero(t, running.Load())
}

// rejectOversizedToolArguments must reject any tool call whose encoded
// arguments exceed maxToolArgumentsBytes before the bridge is invoked.
//
// Mutation: delete rejectOversizedToolArguments(srv) in mcpserver.go — the
// oversized call then succeeds and calls becomes 2.
func TestToolBridgeRejectsOversizedArguments(t *testing.T) {
	var calls atomic.Int32
	bridge := testToolBridge{tools: []BridgeTool{bridgeTestTool()}, call: func(context.Context, fantasy.ToolCall) (fantasy.ToolResponse, error) {
		calls.Add(1)
		return fantasy.NewTextResponse("ok"), nil
	}}
	client := connectMCPTestClient(t, newBridgeTestServer(t, t.Context(), bridge))
	require.False(t, callMCPTool(t, client, "Bash", map[string]any{"command": "x"}).IsError)
	require.True(t, callMCPTool(t, client, "Bash", map[string]any{"command": strings.Repeat("x", maxToolArgumentsBytes)}).IsError)
	require.Equal(t, int32(1), calls.Load())
}

// A body between the SDK's 4 MiB default and the bridge's cap is accepted.
func TestBridgeAcceptsBodyAboveSDKDefault(t *testing.T) {
	srv, err := newRushMCPServer(WithToolBridge(t.Context(), nil), nil, bridgeSchemaSessions{}, "session", t.TempDir(), "test-token", nil)
	require.NoError(t, err)
	t.Cleanup(srv.Stop)

	initialize := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"bridge-cap-probe","version":"0.0.1"}}}`
	body := initialize + strings.Repeat(" ", 5<<20)
	request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.mcpURL(), strings.NewReader(body))
	require.NoError(t, err)
	request.Header.Set("Accept", "application/json, text/event-stream")
	request.Header.Set("Content-Type", "application/json")
	response, err := http.DefaultClient.Do(request)
	require.NoError(t, err)
	defer response.Body.Close()
	_, err = io.Copy(io.Discard, response.Body)
	require.NoError(t, err)

	require.Equal(t, http.StatusOK, response.StatusCode)
}

// bridgeBodyLimit must cap every POST (declared or chunked) at the exact
// boundary; NewRushMCPServer wires it around the whole auth handler.
//
// Mutation: delete the MaxBytesReader line in bridgeBodyLimit — oversized
// and chunked cases then return 200 instead of 413.
func TestBridgeBodyLimitTransportCap(t *testing.T) {
	// The SDK caps bodies at 4 MiB by itself: only a lower bound shows that
	// this server's own wrapper is wired in.
	previous := maxBridgeBodyBytes
	maxBridgeBodyBytes = 64 << 10
	t.Cleanup(func() { maxBridgeBodyBytes = previous })
	limit := int(maxBridgeBodyBytes)

	srv, err := newRushMCPServer(WithToolBridge(t.Context(), nil), nil, bridgeSchemaSessions{}, "session", t.TempDir(), "test-token", nil)
	require.NoError(t, err)
	t.Cleanup(srv.Stop)

	initialize := []byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"bridge-cap-probe","version":"0.0.1"}}}`)
	padded := func(total int) string {
		body := make([]byte, 0, total)
		body = append(body, initialize...)
		body = append(body, []byte(strings.Repeat(" ", total-len(initialize)))...)
		return string(body)
	}
	post := func(body string, declared bool) int {
		t.Helper()
		request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.mcpURL(), strings.NewReader(body))
		require.NoError(t, err)
		request.Header.Set("Accept", "application/json, text/event-stream")
		request.Header.Set("Content-Type", "application/json")
		if declared {
			request.ContentLength = int64(len(body))
		} else {
			request.ContentLength = -1 // transport frames the body as chunked
		}
		response, err := http.DefaultClient.Do(request)
		require.NoError(t, err)
		defer response.Body.Close()
		_, err = io.Copy(io.Discard, response.Body)
		require.NoError(t, err)
		return response.StatusCode
	}

	require.Equal(t, http.StatusOK, post(padded(limit), true), "initialize at the exact cap passes (declared)")
	require.Equal(t, http.StatusOK, post(padded(limit), false), "initialize at the exact cap passes (chunked)")
	require.Equal(t, http.StatusRequestEntityTooLarge, post(padded(limit+1), true), "one byte over the cap is rejected (declared)")
	require.Equal(t, http.StatusRequestEntityTooLarge, post(padded(limit+1), false), "one byte over the cap is rejected (chunked)")
}
