package apiruns

// Task #267 (lane helps, fix round 1): `rush api run --no-wait` prints the
// run ID in plain text mode (api_run.go RunE: fmt.Fprintln of
// accepted.RunID), while `--json --no-wait` prints the accepted run object
// as one JSON line (apisessions.PrintAPIJSON of the accepted response). The
// old Long said "--no-wait prints the run id only", which contradicted the
// --json path; the --no-wait flag usage and the Long must both state the
// plain text run ID vs accepted run object split. docs/api/cli.md §rush api
// run carries the same statement and is unchanged here. Revert-check:
// restoring "prints the run id only" or the old "Print the run id without
// waiting" usage turns the assertions red.

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestAPIRunLong_DocumentsNoWaitTextAndJSONModes(t *testing.T) {
	long := strings.Join(strings.Fields(NewAPIRunCmd().Long), " ")
	require.NotContains(t, long, "prints the run id only")
	require.Contains(t, long, "returns without waiting")
	require.Contains(t, long, "plain text prints the run ID")
	require.NotContains(t, long, "plain text prints the plain-text run ID")
	require.Contains(t, long, "with --json it prints the accepted run object")
}

func TestAPIRunNoWaitUsage_PinsTextAndJSONModes(t *testing.T) {
	usage := NewAPIRunCmd().Flags().Lookup("no-wait").Usage
	require.Contains(t, usage, "plain text prints the run ID")
	require.NotContains(t, usage, "plain-text run ID")
	require.Contains(t, usage, "--json prints the accepted run object")
	require.NotContains(t, strings.ToLower(usage), "print the run id")
}
