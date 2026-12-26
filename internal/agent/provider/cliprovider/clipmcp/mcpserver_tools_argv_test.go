package clipmcp

import (
	"reflect"
	"strconv"
	"strings"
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

// Regression for legacy Read(start_line=10,end_line=20): end_line is absolute,
// inclusive, rather than a count applied after slicing from start_line.
// REVERT CHECK: change sliceLines to slice from start and then take end lines;
// this test returns lines 10-29 (or fails its expected value) instead of 10-20.
func TestSliceLinesUsesAbsoluteEndLine(t *testing.T) {
	lines := make([]string, 30)
	for i := range lines {
		lines[i] = strconv.Itoa(i + 1)
	}
	got := sliceLines(strings.Join(lines, "\n"), 10, 20)
	want := strings.Join(lines[9:20], "\n")
	if got != want {
		t.Fatalf("sliceLines(start=10,end=20) = %q, want %q", got, want)
	}
}
