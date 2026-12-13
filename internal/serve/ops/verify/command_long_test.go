package verify

// Task #267 (lane helps, rev 3 accuracy repair): the `verify` ROOT command
// has no RunE (command.go: root is SilenceErrors/SilenceUsage only; only
// `guards` gets a RunE), so its Long must describe the group, not claim that
// running it "runs checks and prints an envelope". Revert-check: restoring
// the old "running its repository guard checks and printing a machine-
// readable envelope" phrasing on the root Long turns the assertions red.

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestVerifyRootLong_DescribesGroupNotGuardsAction(t *testing.T) {
	root := NewCommand()
	require.NotContains(t, root.Long, "running its repository guard checks")
	require.NotContains(t, root.Long, "machine-readable envelope")
	require.Contains(t, root.Long, "Group for worktree verification commands")
	require.Contains(t, root.Long, "guards [path]")
	require.Contains(t, root.Long, "tree <directory>")
}

func TestVerifyRootHasNoRunE(t *testing.T) {
	require.Nil(t, NewCommand().RunE)
	require.NotNil(t, NewCommand().Commands()[0].RunE)
}
