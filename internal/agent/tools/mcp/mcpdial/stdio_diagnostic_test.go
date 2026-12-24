package mcpdial

import (
	"bufio"
	"context"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/PHPCraftdream/rush/internal/config"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"
)

const (
	stdioDiagnosticHelperEnv = "RUSH_MCP_STDIO_DIAGNOSTIC_HELPER"
	stdioDiagnosticStartsEnv = "RUSH_MCP_STDIO_DIAGNOSTIC_STARTS"
)

// The helper records its start, reads the initialize request so that the client
// sees EOF rather than a failed write, then dies.
func TestMCPStdioDiagnosticHelper(t *testing.T) {
	if os.Getenv(stdioDiagnosticHelperEnv) != "failure" {
		return
	}
	starts, err := os.OpenFile(os.Getenv(stdioDiagnosticStartsEnv), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		os.Exit(2)
	}
	_, _ = starts.WriteString("start\n")
	_ = starts.Close()
	_, _ = bufio.NewReader(os.Stdin).ReadString('\n')
	_, _ = os.Stderr.WriteString("MCPDIAG failure\n")
	os.Exit(1)
}

func TestMaybeStdioErrReportsStderrWithoutRerun(t *testing.T) {
	t.Parallel()

	startsPath := t.TempDir() + "/starts"
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	transport, err := CreateTransport(ctx, config.MCPConfig{
		Type:    config.MCPStdio,
		Command: os.Args[0],
		Args:    []string{"-test.run=^TestMCPStdioDiagnosticHelper$"},
		Env: map[string]string{
			stdioDiagnosticHelperEnv: "failure",
			stdioDiagnosticStartsEnv: startsPath,
		},
	}, config.IdentityResolver())
	require.NoError(t, err)

	client := mcp.NewClient(&mcp.Implementation{Name: "diagnostic"}, nil)
	_, err = client.Connect(ctx, transport, nil)
	require.ErrorIs(t, err, mcp.ErrConnectionClosed)

	got := MaybeStdioErr(err, transport)
	require.ErrorIs(t, got, mcp.ErrConnectionClosed)
	require.Contains(t, got.Error(), "MCPDIAG failure")

	starts, err := os.ReadFile(startsPath)
	require.NoError(t, err)
	require.Equal(t, "start\n", string(starts), "the server command must run once")
}

func TestStderrCaptureBounds(t *testing.T) {
	t.Parallel()

	t.Run("exact limit", func(t *testing.T) {
		t.Parallel()
		capture := &stderrCapture{}
		n, err := capture.Write([]byte(strings.Repeat("x", stdioStderrLimit)))
		require.NoError(t, err)
		require.Equal(t, stdioStderrLimit, n)
		require.Equal(t, strings.Repeat("x", stdioStderrLimit), capture.String())
	})

	t.Run("past the limit writes still succeed", func(t *testing.T) {
		t.Parallel()
		capture := &stderrCapture{}
		for range 2 {
			n, err := capture.Write([]byte(strings.Repeat("x", stdioStderrLimit+1)))
			require.NoError(t, err)
			require.Equal(t, stdioStderrLimit+1, n)
		}
		require.Equal(t, strings.Repeat("x", stdioStderrLimit)+" [truncated]", capture.String())
	})

	t.Run("control bytes are replaced", func(t *testing.T) {
		t.Parallel()
		capture := &stderrCapture{}
		_, err := capture.Write([]byte("a\x1b[31m\x00\tb\n"))
		require.NoError(t, err)
		require.Equal(t, "a?[31m?\tb\n", capture.String())
	})

	t.Run("concurrent writes", func(t *testing.T) {
		t.Parallel()
		capture := &stderrCapture{}
		var wg sync.WaitGroup
		for range 8 {
			wg.Go(func() {
				for range 64 {
					_, _ = capture.Write([]byte("e"))
				}
			})
		}
		wg.Wait()
		require.Len(t, capture.String(), 8*64)
	})
}
