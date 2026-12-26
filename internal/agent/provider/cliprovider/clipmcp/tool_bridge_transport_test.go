package clipmcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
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

// bridgeBodyLimit must cap every POST (declared or chunked) at the exact
// boundary; NewRushMCPServer wires it around the whole auth handler.
//
// Mutation: delete the MaxBytesReader line in bridgeBodyLimit — oversized
// and chunked cases then report "ok" instead of MaxBytesError.
func TestBridgeBodyLimitTransportCap(t *testing.T) {
	const capBytes = 64
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, err := io.ReadAll(r.Body)
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			http.Error(w, fmt.Sprintf("too-large %d", tooLarge.Limit), http.StatusRequestEntityTooLarge)
			return
		}
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		fmt.Fprintf(w, "ok")
	})
	server := httptest.NewServer(bridgeBodyLimit(capBytes, next))
	t.Cleanup(server.Close)

	post := func(body string, declared bool) string {
		t.Helper()
		request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL, strings.NewReader(body))
		require.NoError(t, err)
		if declared {
			request.ContentLength = int64(len(body))
		} else {
			request.ContentLength = -1 // transport frames the body as chunked
		}
		response, err := http.DefaultClient.Do(request)
		require.NoError(t, err)
		defer response.Body.Close()
		got, err := io.ReadAll(response.Body)
		require.NoError(t, err)
		return string(got)
	}

	require.Equal(t, "ok", post(strings.Repeat("A", capBytes-1), true), "below the cap passes")
	require.Equal(t, "ok", post(strings.Repeat("A", capBytes), true), "exactly at the cap passes")
	require.Contains(t, post(strings.Repeat("A", capBytes+1), true), "too-large 64", "one byte over the cap hits MaxBytesError")
	require.Contains(t, post(strings.Repeat("A", capBytes+1), false), "too-large 64", "oversized chunked body hits MaxBytesError")
}
