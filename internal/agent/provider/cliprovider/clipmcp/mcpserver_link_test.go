package clipmcp

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/PHPCraftdream/rush/internal/agent/tools/toolcore"
	"github.com/PHPCraftdream/rush/internal/kit/sys/platform"
	"github.com/modelcontextprotocol/go-sdk/mcp"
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

// linkOutside makes workingDir/alias lead to a directory outside workingDir.
func linkOutside(t *testing.T) (workingDir, outside string) {
	t.Helper()
	workingDir, outside = t.TempDir(), t.TempDir()
	link := filepath.Join(workingDir, "alias")
	if runtime.GOOS == "windows" {
		out, err := platform.Command(t.Context(), "cmd", "/c", "mklink", "/J", link, outside).CombinedOutput()
		require.NoError(t, err, string(out))
	} else {
		require.NoError(t, os.Symlink(outside, link))
	}
	return workingDir, outside
}

func TestMCPSearchAndBashQuestionsNameTargetBehindLinkedDirectory(t *testing.T) {
	workingDir, outside := linkOutside(t)
	recorder := &recordingMCPPermissionService{deny: true}
	client := connectMCPTestClient(t, newMCPTestServer(t, recorder, "owner-session", workingDir, nil))

	require.True(t, callMCPTool(t, client, "Glob", mcpGlobInput{Pattern: "*", Path: "alias"}).IsError)
	require.True(t, callMCPTool(t, client, "Glob", mcpGlobInput{Pattern: "alias/*"}).IsError)
	require.True(t, callMCPTool(t, client, "Grep", mcpGrepInput{Pattern: "needle", Path: "alias"}).IsError)
	require.True(t, callMCPTool(t, client, "Bash", mcpBashInput{
		Command:     "echo hi",
		Description: "say hi",
		WorkingDir:  filepath.Join(workingDir, "alias"),
	}).IsError)

	want, err := os.Stat(outside)
	require.NoError(t, err)
	requests := recorder.Requests()
	require.Len(t, requests, 4)
	for _, request := range requests {
		got, err := os.Stat(request.Path)
		require.NoError(t, err)
		require.True(t, os.SameFile(want, got), request.Path)
		// The unresolved spelling also reaches outside: compare the text too.
		require.NotEqual(t, filepath.Join(workingDir, "alias"), request.Path)
		switch params := request.Params.(type) {
		case mcpGlobInput:
			require.Equal(t, request.Path, params.Path)
			require.Contains(t, request.Description, request.Path)
		case mcpGrepInput:
			require.Equal(t, request.Path, params.Path)
			require.Contains(t, request.Description, request.Path)
		case mcpBashInput:
			require.Equal(t, request.Path, params.WorkingDir)
		default:
			t.Fatalf("unexpected params %T", params)
		}
	}
}

func TestMCPGlobOmitsFilesBehindLinksLeavingTheSearchDirectory(t *testing.T) {
	workingDir, outside := linkOutside(t)
	require.NoError(t, os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("s"), 0o600))
	require.NoError(t, os.Mkdir(filepath.Join(workingDir, "b"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(workingDir, "b", "own.txt"), []byte("o"), 0o600))
	perms := newMCPTestPermissionService(t, workingDir)
	perms.AutoApproveSession("owner-session")
	client := connectMCPTestClient(t, newMCPTestServer(t, perms, "owner-session", workingDir, nil))
	glob := func(input mcpGlobInput) string {
		result := callMCPTool(t, client, "Glob", input)
		require.False(t, result.IsError)
		return result.Content[0].(*mcp.TextContent).Text
	}

	require.NotContains(t, glob(mcpGlobInput{Pattern: "*/secret.txt"}), "secret")
	for _, pattern := range []string{"{alias,b}/*", "**/*.txt"} {
		text := glob(mcpGlobInput{Pattern: pattern})
		require.Contains(t, text, "b/own.txt", pattern)
		require.NotContains(t, text, "secret", pattern)
	}
	// A question that names the target answers for it.
	require.Contains(t, glob(mcpGlobInput{Pattern: "alias/*"}), "alias/secret.txt")
	require.Contains(t, glob(mcpGlobInput{Pattern: "*", Path: "alias"}), "secret.txt")
}

func TestMCPGrepSearchesThePathItWasGiven(t *testing.T) {
	workingDir, outside := linkOutside(t)
	// A subdirectory: BSD grep -r may not follow a link that is its argument.
	sub := filepath.Join(outside, "sub")
	require.NoError(t, os.Mkdir(sub, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(sub, "secret.txt"), []byte("needle\n"), 0o600))
	perms := newMCPTestPermissionService(t, workingDir)
	perms.AutoApproveSession("owner-session")
	client := connectMCPTestClient(t, newMCPTestServer(t, perms, "owner-session", workingDir, nil))

	result := callMCPTool(t, client, "Grep", mcpGrepInput{Pattern: "needle", Path: "alias/sub"})

	require.False(t, result.IsError)
	text := result.Content[0].(*mcp.TextContent).Text
	require.Contains(t, text, "secret.txt")
	// The matches are spelled with the given path, not the target.
	require.Contains(t, text, "alias")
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
