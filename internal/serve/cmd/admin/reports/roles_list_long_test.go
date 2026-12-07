package reports

// Task #267 (lane helps, rev 3 accuracy repair): `roles list` uses
// runCustomRolesRead (roles.go), which by default prints the EFFECTIVE
// MERGED role set with a per-role source of local/global/inherited
// (runCustomRolesRead: source starts as "inherited" and only becomes
// local/global on a DeepEqual match); with an explicit
// --scope/--global/--local it prints only that scope's definitions. The
// Long must not claim it simply prints "every configured custom role …
// and the scope it is effective from". Revert-check: restoring the old
// one-line Long turns the assertions red.

import (
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
)

func rolesListSubcommand(t *testing.T) *cobra.Command {
	t.Helper()
	for _, sub := range NewRolesCmd().Commands() {
		if sub.Name() == "list" {
			return sub
		}
	}
	t.Fatal("roles list subcommand not found")
	return nil
}

func TestRolesListLong_DescribesMergedVsScopedViews(t *testing.T) {
	long := rolesListSubcommand(t).Long
	require.Contains(t, long, "effective merged set")
	require.Contains(t, long, "inherited")
	require.Contains(t, long, "only that scope's definitions")
}
