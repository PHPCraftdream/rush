package ping

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	journal "github.com/PHPCraftdream/rush/internal/serve/cmd/cli/cmdkit/journal"
	"github.com/PHPCraftdream/rush/internal/serve/cmd/cli/cmdtest"
	"github.com/stretchr/testify/require"
)

// runPingJSON runs `ping --json` against a fake provider whose completion
// endpoint is chat, and returns the decoded result and the exit codes.
func runPingJSON(t *testing.T, chat http.HandlerFunc, args ...string) (PingResult, []int) {
	t.Helper()
	isolatePingEnv(t)
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "chat/completions") {
			_, _ = io.Copy(io.Discard, r.Body)
			chat(w, r.WithContext(contextUntil(r.Context(), release)))
			return
		}
		http.NotFound(w, r)
	}))
	// Cleanups run last-first: release blocked handlers, then close.
	t.Cleanup(server.Close)
	t.Cleanup(func() { close(release) })

	originalCwd, err := os.Getwd()
	require.NoError(t, err)
	workDir := t.TempDir()
	t.Cleanup(func() { require.NoError(t, os.Chdir(originalCwd)) })
	dataDir := filepath.Join(workDir, ".rush")
	require.NoError(t, os.MkdirAll(dataDir, 0o755))
	fixture := `{"options":{"disable_default_providers":true},"providers":{"openai":{"id":"openai","name":"Local OpenAI","type":"openai-compat","base_url":"` + server.URL + `","api_key":"test-key","discover_models":false,"models":[{"id":"gpt-4o","context_window":128000,"default_max_tokens":1024}]}},"models":{"smart":{"provider":"openai","model":"gpt-4o"}}}`
	require.NoError(t, os.WriteFile(filepath.Join(dataDir, "rush.json"), []byte(fixture), 0o600))

	root := newPingTestRoot()
	var codes []int
	oldExit := journal.ExitFunc()
	journal.SetExitFunc(func(code int) { codes = append(codes, code) })
	t.Cleanup(func() { journal.SetExitFunc(oldExit) })
	journal.UseJournalRoot(root)

	root.SetArgs(append([]string{"--cwd", workDir, "--data-dir", dataDir, "ping", "--json"}, args...))
	root.SetContext(t.Context())
	var runErr error
	stdout := cmdtest.CaptureStdout(t, func() { runErr = root.Execute() })
	require.NoError(t, runErr)

	var result PingResult
	require.NoError(t, json.Unmarshal([]byte(stdout), &result), "stdout: %q", stdout)
	return result, codes
}

// contextUntil returns a context that ends with parent or when done closes.
func contextUntil(parent context.Context, done <-chan struct{}) context.Context {
	ctx, cancel := context.WithCancel(parent)
	go func() {
		defer cancel()
		select {
		case <-done:
		case <-ctx.Done():
		}
	}()
	return ctx
}

func pingReply(text string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		chunk := `data: {"id":"c","object":"chat.completion.chunk","created":1,"model":"gpt-4o","choices":[{"index":0,"delta":{"role":"assistant","content":"` + text + `"},"finish_reason":null}]}` + "\n\n"
		stop := `data: {"id":"c","object":"chat.completion.chunk","created":1,"model":"gpt-4o","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}` + "\n\n"
		_, _ = w.Write([]byte(chunk + stop + "data: [DONE]\n\n"))
	}
}

func TestPingCmd_JSONExitCodes(t *testing.T) {
	t.Run("ok does not exit", func(t *testing.T) {
		result, codes := runPingJSON(t, pingReply("OK"))
		require.Equal(t, "ok", result.Status)
		require.Empty(t, codes)
	})

	t.Run("auth error exits 1", func(t *testing.T) {
		result, codes := runPingJSON(t, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"message":"bad key","type":"authentication_error"}}`))
		})
		require.Equal(t, "error", result.Status)
		require.NotNil(t, result.Error)
		require.Equal(t, []int{1}, codes)
	})

	t.Run("timeout exits 2", func(t *testing.T) {
		result, codes := runPingJSON(t, func(_ http.ResponseWriter, r *http.Request) {
			<-r.Context().Done()
		}, "--timeout", "500ms")
		require.Equal(t, "timeout", result.Status)
		require.Equal(t, []int{2}, codes)
	})

	t.Run("degraded exits 3", func(t *testing.T) {
		result, codes := runPingJSON(t, pingReply("nope"))
		require.Equal(t, "degraded", result.Status)
		require.Equal(t, []int{3}, codes)
	})

	t.Run("wrong case is degraded", func(t *testing.T) {
		result, codes := runPingJSON(t, pingReply("ok"))
		require.Equal(t, "degraded", result.Status)
		require.Equal(t, []int{3}, codes)
	})

	t.Run("unconfigured slot exits 1", func(t *testing.T) {
		result, codes := runPingJSON(t, pingReply("OK"), "--role", "reviewer")
		require.Equal(t, "error", result.Status)
		require.Equal(t, []int{1}, codes)
	})
}
