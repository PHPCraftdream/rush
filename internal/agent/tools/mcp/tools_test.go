package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/PHPCraftdream/rush/internal/agent/tools/mcp/textadmission"
	"github.com/PHPCraftdream/rush/internal/config"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"
)

// isolateTempDir redirects temp files to a per-test directory and cleans up
// any artifacts left there.
func isolateTempDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("TMP", dir)
	t.Setenv("TEMP", dir)
	t.Setenv("TMPDIR", dir)
	t.Cleanup(func() { os.RemoveAll(dir) })
	return dir
}

func extractPointerPath(t *testing.T, text, prefix string) string {
	t.Helper()
	start := strings.Index(text, prefix) + len(prefix)
	end := strings.Index(text[start:], " (")
	require.NotEqual(t, -1, end, "pointer text must carry a path: %q", text)
	return text[start : start+end]
}

func TestEnsureRawBytes(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		input    []byte
		mimeType string
		wantData []byte
	}{
		{
			name:     "already base64 encoded image",
			input:    []byte("iVBORw0KGgo="),
			mimeType: "image/png",
			wantData: []byte("\x89PNG\r\n\x1a\n"),
		},
		{
			name:     "base64 encoded image with matching MIME",
			input:    []byte("iVBORw0KGgo="),
			mimeType: "image/png; charset=binary",
			wantData: []byte("\x89PNG\r\n\x1a\n"),
		},
		{
			name:     "raw binary data (PNG header)",
			input:    []byte{0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A},
			mimeType: "image/png",
			wantData: []byte{0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A},
		},
		{
			name:     "raw binary with high bytes",
			input:    []byte{0xFF, 0xD8, 0xFF, 0xE0},
			mimeType: "image/jpeg",
			wantData: []byte{0xFF, 0xD8, 0xFF, 0xE0},
		},
		{
			name:     "base64-like unknown media stays unchanged",
			input:    []byte("YQ=="),
			mimeType: "application/octet-stream",
			wantData: []byte("YQ=="),
		},
		{
			name:     "raw PCM that resembles base64",
			input:    bytes.Repeat([]byte{0x41}, 300_000),
			mimeType: "audio/L16;rate=16000;channels=1",
			wantData: bytes.Repeat([]byte{0x41}, 300_000),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			result := ensureRawBytes(tt.input, tt.mimeType)
			require.Equal(t, tt.wantData, result)
		})
	}
}

func TestFilterTools(t *testing.T) {
	t.Parallel()

	tools := []*Tool{
		{Name: "tool_a"},
		{Name: "tool_b"},
		{Name: "tool_c"},
	}

	t.Run("no filters returns all tools", func(t *testing.T) {
		t.Parallel()
		result := filterTools(config.MCPConfig{}, tools)
		require.Len(t, result, 3)
	})

	t.Run("disabled tools filters deny list", func(t *testing.T) {
		t.Parallel()
		result := filterTools(config.MCPConfig{DisabledTools: []string{"tool_a"}}, tools)
		require.Len(t, result, 2)
		require.Equal(t, "tool_b", result[0].Name)
		require.Equal(t, "tool_c", result[1].Name)
	})

	t.Run("enabled tools acts as allow list", func(t *testing.T) {
		t.Parallel()
		result := filterTools(config.MCPConfig{EnabledTools: []string{"tool_b"}}, tools)
		require.Len(t, result, 1)
		require.Equal(t, "tool_b", result[0].Name)
	})

	t.Run("enabled and disabled both apply", func(t *testing.T) {
		t.Parallel()
		result := filterTools(config.MCPConfig{
			EnabledTools:  []string{"tool_a", "tool_b"},
			DisabledTools: []string{"tool_b"},
		}, tools)
		require.Len(t, result, 1)
		require.Equal(t, "tool_a", result[0].Name)
	})

	t.Run("enabled with non-existent tool returns empty", func(t *testing.T) {
		t.Parallel()
		result := filterTools(config.MCPConfig{EnabledTools: []string{"non_existent"}}, tools)
		require.Len(t, result, 0)
	})
}

// capturingAdmission renders through the render chain and records what it
// streamed.
func capturingAdmission(record *strings.Builder) textadmission.TextAdmission {
	return func(_ context.Context, render func(io.Writer) error, isError bool) (string, error) {
		var b strings.Builder
		if _, err := fmt.Fprintf(&b, "[admitted isError=%v]", isError); err != nil {
			return "", err
		}
		if err := render(&b); err != nil {
			return "", err
		}
		record.WriteString(b.String())
		return b.String(), nil
	}
}

// Fails if args is decoded into map[string]any.
func TestRunToolPreservesExactNumericArguments(t *testing.T) {
	server := mcp.NewServer(&mcp.Implementation{Name: "numeric-arguments"}, nil)
	received := make(chan json.RawMessage, 1)
	server.AddTool(&mcp.Tool{
		Name: "inspect",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"amount": map[string]any{"type": "integer"},
				"items": map[string]any{
					"type": "array",
					"items": map[string]any{
						"type": "object",
						"properties": map[string]any{
							"amount": map[string]any{"type": "integer"},
						},
					},
				},
			},
		},
	}, func(_ context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		received <- req.Params.Arguments
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "ok"}}}, nil
	})
	httpServer := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, nil))
	cleanupTestMCPServer(t, server, httpServer)

	const name = "numeric-arguments"
	store := persistedMCPStore(t, name, httpServer.URL, false)
	owner, err := Acquire()
	require.NoError(t, err)
	defer func() { require.NoError(t, owner.Close(context.Background())) }()
	owner.Initialize(context.Background(), nil, store, false)
	require.NoError(t, owner.WaitForInit(context.Background()))
	require.Equal(t, StateConnected, mustState(t, name).State)

	result, err := owner.RunTool(context.Background(), store, name, "inspect", `{"amount":9007199254740993,"items":[{"amount":9007199254740993}]}`)
	require.NoError(t, err)
	require.Equal(t, "text", result.Type)
	require.Equal(t, "ok", result.Content)

	select {
	case args := <-received:
		var got struct {
			Amount int64 `json:"amount"`
			Items  []struct {
				Amount int64 `json:"amount"`
			} `json:"items"`
		}
		require.NoError(t, json.Unmarshal(args, &got))
		require.Equal(t, int64(9007199254740993), got.Amount)
		require.Equal(t, []struct {
			Amount int64 `json:"amount"`
		}{{Amount: 9007199254740993}}, got.Items)
	case <-time.After(5 * time.Second):
		t.Fatal("MCP server did not receive the tool call")
	}

	for _, input := range []string{"{", `{} {}`} {
		_, err := owner.RunTool(context.Background(), store, name, "inspect", input)
		require.ErrorContains(t, err, "error parsing parameters")
	}
}

// One-line break: returning data instead of decoded leaves the Docker base64 envelope encoded.
func TestRunToolDecodesDockerBase64Media(t *testing.T) {
	const name = "docker-base64-image"
	server := mcp.NewServer(&mcp.Implementation{Name: name}, nil)
	server.AddTool(&mcp.Tool{Name: "image", InputSchema: map[string]any{"type": "object"}}, func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return &mcp.CallToolResult{Content: []mcp.Content{
			&mcp.ImageContent{Data: []byte("iVBORw0KGgo="), MIMEType: "image/png"},
		}}, nil
	})
	httpServer := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, nil))
	cleanupTestMCPServer(t, server, httpServer)
	store := persistedMCPStore(t, name, httpServer.URL, false)
	owner, err := Acquire()
	require.NoError(t, err)
	defer func() { require.NoError(t, owner.Close(context.Background())) }()
	require.NoError(t, owner.InitializeSingle(context.Background(), name, store))

	result, err := owner.RunTool(context.Background(), store, name, "image", "{}")
	require.NoError(t, err)
	require.Equal(t, "image", result.Type)
	require.Equal(t, []byte("\x89PNG\r\n\x1a\n"), result.Data)
}

// One-line break: removing MIME-and-magic validation corrupts SDK-decoded PCM.
func TestRunToolSpillsRawPCMWithoutRedecoding(t *testing.T) {
	isolateTempDir(t)
	const name = "raw-pcm-spill"
	raw := bytes.Repeat([]byte{0x41}, 300_000)
	server := mcp.NewServer(&mcp.Implementation{Name: name}, nil)
	server.AddTool(&mcp.Tool{Name: "audio", InputSchema: map[string]any{"type": "object"}}, func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return &mcp.CallToolResult{Content: []mcp.Content{
			&mcp.AudioContent{Data: raw, MIMEType: "audio/L16;rate=16000;channels=1"},
		}}, nil
	})
	httpServer := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, nil))
	cleanupTestMCPServer(t, server, httpServer)
	store := persistedMCPStore(t, name, httpServer.URL, false)
	owner, err := Acquire()
	require.NoError(t, err)
	defer func() { require.NoError(t, owner.Close(context.Background())) }()
	require.NoError(t, owner.InitializeSingle(context.Background(), name, store))

	result, err := owner.RunTool(context.Background(), store, name, "audio", "{}")
	require.NoError(t, err)
	require.Equal(t, "text", result.Type)
	require.Contains(t, result.Content, "audio saved to file:")
	path := extractPointerPath(t, result.Content, "file: ")
	t.Cleanup(func() { os.Remove(path) })
	spilled, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, raw, spilled)
}

func TestSpillOversizedMediaReplacesWithPointer(t *testing.T) {
	isolateTempDir(t)
	raw := make([]byte, oversizedMediaLimit+10)
	for i := range raw {
		raw[i] = byte(i)
	}
	result := &mcp.CallToolResult{
		Content: []mcp.Content{
			&mcp.TextContent{Text: "hello"},
			&mcp.ImageContent{Data: raw, MIMEType: "image/png"},
			&mcp.ImageContent{Data: []byte{1, 2, 3}, MIMEType: "image/jpeg"},
		},
	}

	require.NoError(t, spillOversizedMedia(result))

	require.IsType(t, &mcp.TextContent{}, result.Content[0], "text part must be untouched")

	pointer, ok := result.Content[1].(*mcp.TextContent)
	require.True(t, ok, "oversized image must become TextContent")
	require.Contains(t, pointer.Text, "image saved to file: ")
	require.Contains(t, pointer.Text, "image/png")

	path := extractPointerPath(t, pointer.Text, "file: ")
	t.Cleanup(func() { os.Remove(path) })
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, raw, data, "spilled file must hold the exact raw bytes")

	small, ok := result.Content[2].(*mcp.ImageContent)
	require.True(t, ok, "small image must be preserved")
	require.Equal(t, []byte{1, 2, 3}, small.Data)
}

func TestSpillOversizedAudio(t *testing.T) {
	isolateTempDir(t)
	raw := make([]byte, oversizedMediaLimit+1)
	result := &mcp.CallToolResult{
		Content: []mcp.Content{&mcp.AudioContent{Data: raw, MIMEType: "audio/wav"}},
	}

	require.NoError(t, spillOversizedMedia(result))

	pointer, ok := result.Content[0].(*mcp.TextContent)
	require.True(t, ok, "oversized audio must become TextContent")
	require.Contains(t, pointer.Text, "audio saved to file: ")
	require.Contains(t, pointer.Text, "audio/wav")
	path := extractPointerPath(t, pointer.Text, "file: ")
	t.Cleanup(func() { os.Remove(path) })
}

// Regression: structured+text results must stream the structured companion
// through admission instead of silently dropping the structured content.
func TestConvertStructuredTextStreamsCompanion(t *testing.T) {
	structured := map[string]any{"answer": 42, "big": strings.Repeat("x", 300_000)}
	result := &mcp.CallToolResult{
		Content:           []mcp.Content{&mcp.TextContent{Text: "hello"}},
		StructuredContent: structured,
	}

	var streamed strings.Builder
	ctx := textadmission.WithTextAdmission(context.Background(), capturingAdmission(&streamed))

	res, err := convertToolResult(ctx, result)
	require.NoError(t, err)
	require.Equal(t, "text", res.Type)
	require.Contains(t, res.Content, "hello")
	require.Contains(t, streamed.String(), "[admitted isError=false]")
	require.Contains(t, streamed.String(), `"answer":42`, "structured companion not streamed")
	require.Contains(t, res.Content, `"answer":42`)

	// The model gets what admission returns, never the raw payload beside it.
	bounded := textadmission.WithTextAdmission(context.Background(), func(_ context.Context, render func(io.Writer) error, _ bool) (string, error) {
		return "[bounded]", render(io.Discard)
	})
	res, err = convertToolResult(bounded, result)
	require.NoError(t, err)
	require.Contains(t, res.Content, "[bounded]")
	require.Less(t, len(res.Content), 1000)
}

// Regression: mixed media results keep small media and stream the companion
// (including oversized-media pointers) through admission.
func TestConvertMixedMediaPreservesSmallMediaAndStreamsPointers(t *testing.T) {
	isolateTempDir(t)
	raw := make([]byte, oversizedMediaLimit+5)
	result := &mcp.CallToolResult{
		Content: []mcp.Content{
			&mcp.TextContent{Text: "before"},
			&mcp.ImageContent{Data: raw, MIMEType: "image/png"},
			&mcp.ImageContent{Data: []byte{9, 8, 7}, MIMEType: "image/jpeg"},
			&mcp.TextContent{Text: "after"},
		},
	}
	require.NoError(t, spillOversizedMedia(result))

	var streamed strings.Builder
	ctx := textadmission.WithTextAdmission(context.Background(), capturingAdmission(&streamed))

	res, err := convertToolResult(ctx, result)
	require.NoError(t, err)

	require.Equal(t, "image", res.Type)
	require.Equal(t, "image/jpeg", res.MediaType)
	require.Equal(t, []byte{9, 8, 7}, res.Data, "small image data must be preserved")
	require.Contains(t, res.Content, "before")
	require.Contains(t, res.Content, "after")
	require.Contains(t, res.Content, "image saved to file: ", "oversized media pointer lost")
	require.Contains(t, streamed.String(), "image saved to file: ", "pointer not streamed")
	path := extractPointerPath(t, res.Content, "file: ")
	t.Cleanup(func() { os.Remove(path) })
}

// Without an admission callback the join fallback must be used, preserving the
// previous conversion semantics for media results.
func TestConvertNoAdmissionFallsBackToJoin(t *testing.T) {
	result := &mcp.CallToolResult{
		Content: []mcp.Content{
			&mcp.TextContent{Text: "a"},
			&mcp.ImageContent{Data: []byte{1}, MIMEType: "image/png"},
			&mcp.TextContent{Text: "b"},
		},
	}

	res, err := convertToolResult(context.Background(), result)
	require.NoError(t, err)
	require.Equal(t, "image", res.Type)
	require.Equal(t, "a\nb", res.Content)
	require.Equal(t, []byte{1}, res.Data)
}

// Without admission, oversized text output (including the structured
// companion) must be saved to a temp file exactly, replaced by a pointer.
func TestConvertNoAdmissionSpillsOversizedText(t *testing.T) {
	isolateTempDir(t)
	big := strings.Repeat("y", oversizedTextLimit+1)
	structured := map[string]any{"tail": "z"}
	result := &mcp.CallToolResult{
		Content:           []mcp.Content{&mcp.TextContent{Text: big}},
		StructuredContent: structured,
	}

	res, err := convertToolResult(context.Background(), result)
	require.NoError(t, err)
	require.Equal(t, "text", res.Type)

	want := big + "\n" + `{"tail":"z"}`
	require.Less(t, len(res.Content), oversizedTextLimit)
	require.Contains(t, res.Content, "output saved to file: ")
	require.Contains(t, res.Content, fmt.Sprintf("(%d bytes)", len(want)))

	path := extractPointerPath(t, res.Content, "file: ")
	t.Cleanup(func() { os.Remove(path) })
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, want, string(data), "spilled output must hold the exact joined text incl structured")
}

// Small unadmitted text is joined as before, never spilled.
func TestConvertNoAdmissionSmallTextJoined(t *testing.T) {
	structured := map[string]any{"a": 1}
	result := &mcp.CallToolResult{
		Content:           []mcp.Content{&mcp.TextContent{Text: "hi"}},
		StructuredContent: structured,
	}

	res, err := convertToolResult(context.Background(), result)
	require.NoError(t, err)
	require.Equal(t, "text", res.Type)
	require.Equal(t, "hi\n{\"a\":1}", res.Content)
}
