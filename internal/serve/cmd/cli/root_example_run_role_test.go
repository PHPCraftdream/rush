package cli

// Task #267 (lane helps, final): `rush run` registers --role as REQUIRED
// (run/run.go:457, usage "REQUIRED. Built-in model slot smart|fast|worker|
// reviewer, ..."), but four of the root Example block's `rush run`
// invocations omitted it (prompt, stdin pipe, timeout/caps, session JSON).
// This test pins that every `rush run` command line demonstrated in the
// root Example carries --role. Revert-check: dropping --role from any of
// those examples turns this red.

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRootExample_RunLinesDemonstrateRequiredRoleFlag(t *testing.T) {
	root := NewRootCmd()
	require.NotEmpty(t, root.Example, "root command has no Example block")
	// Check --role is still registered with the REQUIRED usage on the run
	// command this Example must demonstrate.
	runCmd, _, err := root.Find([]string{"run"})
	require.NoError(t, err)
	flag := runCmd.Flags().Lookup("role")
	require.NotNil(t, flag, "run command no longer registers --role; update this test")
	require.Contains(t, flag.Usage, "REQUIRED",
		"run --role usage no longer marked REQUIRED; revisit this pin")

	lines := strings.Split(root.Example, "\n")
	checked := 0
	for _, line := range lines {
		// Comment lines may mention `rush run --help`; only command lines count.
		if strings.HasPrefix(strings.TrimSpace(line), "#") || !strings.Contains(line, "rush run ") {
			continue
		}
		checked++
		require.Containsf(t, line, "--role",
			"root Example run line omits required --role flag: %q", line)
	}
	require.Positive(t, checked, "root Example block contains no rush run lines; update this test")
	require.Equalf(t, 4, checked,
		"expected 4 rush run example lines, found %d; update this pin to the new count", checked)
}
