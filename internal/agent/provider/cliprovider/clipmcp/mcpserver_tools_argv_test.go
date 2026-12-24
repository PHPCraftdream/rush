package clipmcp

import (
	"reflect"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"
)

// Revert-check: drop cmd.Run's error again and the result reads as no matches.
func TestMCPGrepReportsALaunchFailure(t *testing.T) {
	workingDir := t.TempDir()
	perms := newMCPTestPermissionService(t, workingDir)
	perms.AutoApproveSession("owner-session")
	client := connectMCPTestClient(t, newMCPTestServer(t, perms, "owner-session", workingDir, nil))
	t.Setenv("PATH", t.TempDir())

	result := callMCPTool(t, client, "Grep", mcpGrepInput{Pattern: "needle"})

	require.True(t, result.IsError)
	require.Contains(t, result.Content[0].(*mcp.TextContent).Text, "grep could not run")
}

func TestMCPGrepArgsSeparatesPatternAndPathFromOptions(t *testing.T) {
	for _, pattern := range []string{"--pre=./x.sh", "-e", "--files", "-n", "needle"} {
		t.Run(pattern, func(t *testing.T) {
			got := mcpGrepArgs(mcpGrepInput{Pattern: pattern, Glob: "*.go"}, "-n")
			want := []string{"grep", "-rn", "--color=never", "--max-count=100", "-e", pattern, "--include=*.go", "--", "-n"}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("argv = %#v, want %#v", got, want)
			}
		})
	}
}
