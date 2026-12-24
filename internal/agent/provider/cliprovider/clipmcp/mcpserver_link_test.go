package clipmcp

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/PHPCraftdream/rush/internal/agent/tools/toolcore"
	"github.com/PHPCraftdream/rush/internal/kit/sys/platform"
	"github.com/stretchr/testify/require"
)

func TestMCPReadAndWriteQuestionsNameTargetBehindLinkedDirectory(t *testing.T) {
	workingDir, outside := t.TempDir(), t.TempDir()
	link := filepath.Join(workingDir, "alias")
	if runtime.GOOS == "windows" {
		out, err := platform.Command(t.Context(), "cmd", "/c", "mklink", "/J", link, outside).CombinedOutput()
		require.NoError(t, err, string(out))
	} else {
		require.NoError(t, os.Symlink(outside, link))
	}
	recorder := &recordingMCPPermissionService{deny: true}
	client := connectMCPTestClient(t, newMCPTestServer(t, recorder, "owner-session", workingDir, nil))
	file := filepath.Join("alias", "new.txt")

	require.True(t, callMCPTool(t, client, "Read", mcpViewInput{Path: file}).IsError)
	require.True(t, callMCPTool(t, client, "Write", mcpWriteInput{Path: file, Content: "x"}).IsError)

	want, err := os.Stat(outside)
	require.NoError(t, err)
	requests := recorder.Requests()
	require.Len(t, requests, 2)
	for _, request := range requests {
		got, err := os.Stat(filepath.Dir(request.Path))
		require.NoError(t, err)
		require.True(t, os.SameFile(want, got), request.Path)
		// The unresolved spelling also reaches outside: compare the text too.
		require.NotEqual(t, filepath.Join(workingDir, file), request.Path)
		require.Contains(t, request.Description, request.Path)
	}
}

func TestMCPWriteRefusesForbiddenPath(t *testing.T) {
	workingDir := t.TempDir()
	blocked := filepath.Join(workingDir, "blocked.txt")
	t.Setenv(toolcore.ForbiddenWritesEnv, blocked)
	recorder := &recordingMCPPermissionService{deny: true}
	client := connectMCPTestClient(t, newMCPTestServer(t, recorder, "owner-session", workingDir, nil))

	result := callMCPTool(t, client, "Write", mcpWriteInput{Path: "blocked.txt", Content: "x"})

	require.True(t, result.IsError)
	require.Empty(t, recorder.Requests())
	require.NoFileExists(t, blocked)
}
