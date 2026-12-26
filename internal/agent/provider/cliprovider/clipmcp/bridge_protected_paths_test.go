package clipmcp

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/PHPCraftdream/rush/internal/agent/safety/permission"
	"github.com/stretchr/testify/require"
)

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
