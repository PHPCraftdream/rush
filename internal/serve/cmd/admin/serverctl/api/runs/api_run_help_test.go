package apiruns

// Task #267 (lane helps, fix round 1): `rush api run --no-wait` prints only
// the run id in plain text mode (api_run.go RunE: fmt.Fprintln of
// accepted.RunID), while `--json --no-wait` prints the accepted run object
// as one JSON line (apisessions.PrintAPIJSON of the accepted response). The
// old Long said "--no-wait prints the run id only", which contradicted the
// --json path. docs/api/cli.md §rush api run carries the same statement and
// must stay in sync (structural API docs lint: every command keeps its own
// section there). Revert-check: restoring "prints the run id only" turns
// the assertions red.

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestAPIRunLong_DocumentsNoWaitTextAndJSONModes(t *testing.T) {
	long := strings.Join(strings.Fields(NewAPIRunCmd().Long), " ")
	require.NotContains(t, long, "prints the run id only")
	require.Contains(t, long, "returns without waiting")
	require.Contains(t, long, "plain text prints only the run id")
	require.Contains(t, long, "with --json it prints the accepted run object")
}
