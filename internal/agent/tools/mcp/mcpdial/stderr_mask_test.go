package mcpdial

import (
	"bufio"
	"context"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/PHPCraftdream/rush/internal/config"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"
)

const stderrLeakHelperEnv = "RUSH_MCP_STDERR_LEAK_HELPER"

// The helper prints what it was given, then dies.
func TestMCPStderrLeakHelper(t *testing.T) {
	if os.Getenv(stderrLeakHelperEnv) != "leak" {
		return
	}
	_, _ = bufio.NewReader(os.Stdin).ReadString('\n')
	_, _ = os.Stderr.WriteString("env " + os.Getenv("LEAK_PLAIN") + " " + os.Getenv("LEAK_SUB") + "\n")
	if dsn, err := url.Parse(os.Getenv("LEAK_DSN")); err == nil {
		password, _ := dsn.User.Password()
		_, _ = os.Stderr.WriteString("url password " + password + "\n")
	}
	_, _ = os.Stderr.WriteString("args " + strings.Join(os.Args[1:], " ") + "\n")
	_, _ = os.Stderr.WriteString("MCPDIAG end\n")
	os.Exit(1)
}

func TestMaybeStdioErrMasksConfigSecrets(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	transport, err := CreateTransport(ctx, config.MCPConfig{
		Type:    config.MCPStdio,
		Command: "$LEAK_BINARY",
		Args: []string{
			"-test.run=^TestMCPStderrLeakHelper$",
			"--",
			"--token", "literal-flag-secret",
			"--dsn", "postgres://bob:dsn-password-arg@db/app",
			"--dir=prefix-$LEAK_ARG",
			"$(echo substituted-by-command)",
		},
		Env: map[string]string{
			stderrLeakHelperEnv: "leak",
			"LEAK_PLAIN":        "literal-env-secret",
			"LEAK_SUB":          "Bearer ${LEAK_SOURCE}",
			"LEAK_DSN":          "redis://:dsn-password-env@cache",
		},
	}, shellResolverWithPath(t, map[string]string{
		// A variable keeps Windows backslashes out of the template.
		"LEAK_BINARY": os.Args[0],
		"LEAK_SOURCE": "resolved-env-secret",
		"LEAK_ARG":    "resolved-arg-secret",
	}))
	require.NoError(t, err)

	client := mcp.NewClient(&mcp.Implementation{Name: "diagnostic"}, nil)
	_, err = client.Connect(ctx, transport, nil)
	require.ErrorIs(t, err, mcp.ErrConnectionClosed)

	got := MaybeStdioErr(err, transport).Error()
	require.Contains(t, got, "MCPDIAG end")
	require.Contains(t, got, "env **** ****")
	require.Contains(t, got, "--dir=prefix-****")
	for _, secret := range []string{
		"literal-env-secret",
		"resolved-env-secret",
		"literal-flag-secret",
		"dsn-password-arg",
		"dsn-password-env",
		"resolved-arg-secret",
		"substituted-by-command",
	} {
		require.NotContains(t, got, secret)
	}
}

func TestStderrCaptureMasks(t *testing.T) {
	t.Parallel()

	capture := func(written string, secrets ...string) string {
		var s secretSet
		for _, secret := range secrets {
			s.add(secret)
		}
		c := &stderrCapture{secrets: s}
		_, err := c.Write([]byte(written))
		require.NoError(t, err)
		return c.String()
	}

	t.Run("secret cut by the bound", func(t *testing.T) {
		t.Parallel()
		head := strings.Repeat(".", stdioStderrLimit-7)
		require.Equal(t, head+"**** [truncated]", capture(head+"cut-secret-value", "cut-secret-value"))
	})

	t.Run("short and empty values are kept", func(t *testing.T) {
		t.Parallel()
		require.Equal(t, "a true 1 debug", capture("a true 1 debug", "", "a", "1", "true", "debug"))
	})

	t.Run("a plain word is a secret only under a secret's name", func(t *testing.T) {
		t.Parallel()
		secrets := stdioSecrets(config.MCPConfig{}, nil, []string{
			"MODE=production",
			"ADMIN_PASSWORD=swordfish",
			"REGION=abc-123-def",
		})
		require.ElementsMatch(t, secretSet{"swordfish", "abc-123-def"}, secrets)
	})

	t.Run("overlapping secrets", func(t *testing.T) {
		t.Parallel()
		require.Equal(t, "<****>", capture("<abcdefghij>", "abcdefg", "defghij"))
	})

	t.Run("multiline secret with CRLF", func(t *testing.T) {
		t.Parallel()
		require.Equal(t, "****\r\n****", capture("line-one\r\nline-two", "line-one\nline-two"))
	})
}
