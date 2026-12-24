package cmdkit

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/PHPCraftdream/rush/internal/config"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
)

// TestMcpAppOptions_InteractiveWebRootGetsNoRestriction pins that a
// command with no parent — true only for the bare `rush` invocation that
// starts the web UI, see runWebMode's own setupApp(cmd) call — never gets
// the RestrictMCPToCLI option, so every non-disabled MCP server keeps
// starting for interactive sessions exactly as before this feature.
func TestMcpAppOptions_InteractiveWebRootGetsNoRestriction(t *testing.T) {
	root := &cobra.Command{Use: "rush"}
	require.Nil(t, root.Parent())

	opts := McpAppOptions(root)
	require.Empty(t, opts, "the interactive web root command must not restrict MCP startup")
}

// TestMcpAppOptions_CLISubcommandGetsRestrictedByDefault pins the default
// for every OTHER command reachable from setupApp — `rush run`, `rush
// sessions ...`, `rush ping`, etc. — all of which have a non-nil parent.
func TestMcpAppOptions_CLISubcommandGetsRestrictedByDefault(t *testing.T) {
	root := &cobra.Command{Use: "rush"}
	sub := &cobra.Command{Use: "run"}
	root.AddCommand(sub)
	require.NotNil(t, sub.Parent(), "precondition: subcommand must have a parent")

	opts := McpAppOptions(sub)
	require.Len(t, opts, 1, "a CLI subcommand must restrict MCP startup to enabled_in_cli servers by default")
}

// TestMcpAppOptions_AllMCPFlagDisablesRestriction pins the --all-mcp
// escape hatch (run.go): when present and true, mcpAppOptions must return
// no restriction, exactly like the interactive web root.
func TestMcpAppOptions_AllMCPFlagDisablesRestriction(t *testing.T) {
	root := &cobra.Command{Use: "rush"}
	sub := &cobra.Command{Use: "run"}
	sub.Flags().Bool("all-mcp", false, "")
	root.AddCommand(sub)
	require.NoError(t, sub.Flags().Set("all-mcp", "true"))

	opts := McpAppOptions(sub)
	require.Empty(t, opts, "--all-mcp must disable the CLI restriction entirely")
}

// TestMcpAppOptions_MissingAllMCPFlagStillRestricts pins that commands
// which never register --all-mcp (every setupApp caller except `rush
// run`) are unaffected by its absence: GetBool's ignored error must not
// accidentally disable the restriction.
func TestMcpAppOptions_MissingAllMCPFlagStillRestricts(t *testing.T) {
	root := &cobra.Command{Use: "rush"}
	sub := &cobra.Command{Use: "sessions-list-stand-in"}
	root.AddCommand(sub)

	opts := McpAppOptions(sub)
	require.Len(t, opts, 1, "a command without --all-mcp registered must still restrict MCP startup")
}

// Fails if ProjectConsentGate stops recording the answer "y", records any
// other answer, or asks under ConsentRefuse.
func TestProjectConsentGate(t *testing.T) {
	base := t.TempDir()
	for _, name := range []string{"RUSH_GLOBAL_DATA", "RUSH_GLOBAL_CONFIG", "HOME", "USERPROFILE"} {
		t.Setenv(name, filepath.Join(base, strings.ToLower(name)))
	}
	t.Cleanup(config.SetProjectConsentRequired(true))
	previous := consentTerminal
	consentTerminal = func() bool { return true }
	t.Cleanup(func() { consentTerminal = previous })
	project := filepath.Join(base, "project")
	require.NoError(t, os.MkdirAll(project, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(project, ".mcp.json"),
		[]byte(`{"mcpServers":{"x":{"command":"project-server"}}}`), 0o600))

	gate := func(mode, answer string) error {
		cmd := &cobra.Command{Annotations: map[string]string{ConsentAnnotation: mode}}
		cmd.SetIn(strings.NewReader(answer))
		cmd.SetErr(&bytes.Buffer{})
		return ProjectConsentGate(cmd, project)
	}
	var refused *config.ProjectConsentError
	require.ErrorAs(t, gate(ConsentRefuse, "y\n"), &refused)
	require.NoError(t, gate(ConsentAsk, "n\n"))
	require.ErrorAs(t, gate(ConsentRefuse, ""), &refused)
	require.NoError(t, gate(ConsentAsk, "y\n"))
	require.NoError(t, gate(ConsentRefuse, ""))
}
