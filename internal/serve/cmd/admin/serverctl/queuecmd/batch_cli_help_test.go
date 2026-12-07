package queuecmd

// Task #267 (lane helps, rev 3): the `batch` group previously had no Long
// and no Example (Short-only registration). Added a factual Long naming the
// four subcommands (run/show/add/stop) and their real semantics, plus a
// minimal Example. Revert-check: emptying batchCmd.Long or .Example turns
// the assertions red.

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestBatchGroupLong_NamesAllFourSubcommands(t *testing.T) {
	for _, name := range []string{"run", "show", "add", "stop"} {
		require.Contains(t, batchCmd.Long, name)
	}
	require.Contains(t, batchCmd.Long, `rush api batch run`)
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
