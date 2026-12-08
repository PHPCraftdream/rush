package queuecmd

// Task #267 (lane helps, rev 3): the `batch` group previously had no Long
// and no Example (Short-only registration). Added a factual Long naming the
// subcommands (run/show/add/stop plus the later validate lane) and their
// real semantics, plus a minimal Example. Revert-check: emptying
// batchCmd.Long or .Example turns the assertions red.

import (
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
)

func TestBatchGroupLong_NamesAllFiveSubcommands(t *testing.T) {
	_ = NewBatchCmd() // registration (flags + subcommands) happens inside NewBatchCmd's sync.Once
	for _, name := range []string{"run", "show", "add", "stop", "validate"} {
		require.Contains(t, batchCmd.Long, name)
	}
	require.Contains(t, batchCmd.Long, `rush api batch run`)
	// validate is actually registered under the batch group, not just
	// named in the help text.
	require.NotNil(t, batchCmdCmd(t, "validate"))
}

func batchCmdCmd(t *testing.T, name string) *cobra.Command {
	t.Helper()
	for _, c := range batchCmd.Commands() {
		if c.Name() == name {
			return c
		}
	}
	return nil
}

func TestBatchGroupHasExample(t *testing.T) {
	require.Contains(t, batchCmd.Example, "rush batch run")
	require.Contains(t, batchCmd.Example, "rush batch show")
}

// Task #267 (lane helps, final follow-up): the four batch subcommands
// previously registered no Short at all (Long-only). Added the smallest
// useful Short for each, matching its Long's first sentence. Revert-check:
// emptying any Short below turns the assertion red.
func TestBatchSubcommandsHaveShort(t *testing.T) {
	require.Equal(t, "Run a batch spec in this process and wait for it", batchRunCmd.Short)
	require.Equal(t, "Show the current node tree for a batch root", batchShowCmd.Short)
	require.Equal(t, "Add items to a batch from inside its owner process", batchAddCmd.Short)
	require.Equal(t, "Queue a stop request for a batch root or node", batchStopCmd.Short)
}

// Revert-check: restoring the old add Long (no root-or-parent sentence) turns
// the assertion red. The assertion runs against RENDERED Cobra help (the
// output of `batch add --help`), normalized to single spaces, not merely the
// Long field.
func TestBatchAddLongNamesRootOrNestedParentTarget(t *testing.T) {
	var buf strings.Builder
	root := NewBatchCmd()
	root.SetOut(&buf)
	root.SetErr(&buf)
	root.SetArgs([]string{"add", "--help"})
	require.NoError(t, root.Execute())
	help := strings.Join(strings.Fields(buf.String()), " ")
	require.Contains(t, help, "root or a nested batch parent")
	require.Contains(t, help, "not a task")
	require.Contains(t, help, "owner-process-only")
	// The rendered help must also carry the add Example (the Examples
	// section), including the --spec invocation shape.
	require.Contains(t, help, "rush batch add <root-or-parent> --spec fragment.json")
	require.Contains(t, help, "rush batch add <root-or-parent> --spec -")
}

func TestBatchAddHasExample(t *testing.T) {
	// Revert-check: emptying batchAddCmd.Example turns the assertion red.
	require.Contains(t, batchAddCmd.Example, "rush batch add")
	require.Contains(t, batchAddCmd.Example, "--spec")
}
