// Focused test of the Register chained pre-run hook: the resolved `rush ps`
// command skips the notice/state write; a sibling command keeps it.
package whatsnew

import (
	"bytes"
	"os"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
)

func isolateWhatsnewGlobal(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("RUSH_GLOBAL_DATA", dir)
	t.Setenv("RUSH_GLOBAL_CONFIG", dir)
	t.Setenv("RUSH_GLOBAL_DIR", "")
	t.Setenv("RUSH", "")
	t.Setenv("AGENT", "")
	t.Setenv("AI_AGENT", "")
}

func TestRegisterPreRunSkipsNoticeForPs(t *testing.T) {
	isolateWhatsnewGlobal(t)
	root := &cobra.Command{Use: "rush"}
	root.AddCommand(&cobra.Command{Use: "ps"})
	root.AddCommand(&cobra.Command{Use: "run", RunE: func(*cobra.Command, []string) error { return nil }})
	Register(root)

	require.NoError(t, os.WriteFile(StatePath(), []byte("0.0.0\n"), 0o600))

	ps, _, err := root.Find([]string{"ps"})
	require.NoError(t, err)
	require.NoError(t, root.PersistentPreRunE(ps, nil))
	stored, err := os.ReadFile(StatePath())
	require.NoError(t, err)
	require.Equal(t, "0.0.0\n", string(stored), "ps must skip the notice state write")

	run, _, err := root.Find([]string{"run"})
	require.NoError(t, err)
	var stderr bytes.Buffer
	run.SetErr(&stderr)
	require.NoError(t, root.PersistentPreRunE(run, nil))
	require.Contains(t, stderr.String(), "rush was updated")
}
