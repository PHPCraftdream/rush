package diag

// Task #267 (lane helps, fix round 1): `logs path` prints the resolved
// <data-dir>/logs/rush.log path with its size (or "(does not exist)"), and
// writes neither the log file nor the session store. The earlier
// "Strictly read-only." claim was removed: RunE calls config.Load, which
// can migrate the config file on load, so an unconditional read-only claim
// would be wrong. Revert-check: re-adding "Strictly read-only" or dropping
// the no-write sentence turns the assertions red.

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestLogsPathLong_DescribesPathSizeAndMissingFile(t *testing.T) {
	require.NotEmpty(t, logsPathCmd.Long)
	long := strings.Join(strings.Fields(logsPathCmd.Long), " ")
	require.Contains(t, long, "logs/rush.log")
	require.Contains(t, long, "bytes")
	require.Contains(t, long, "does not exist")
}

func TestLogsPathLong_NoStrictReadOnlyClaimButNoWriteClaim(t *testing.T) {
	require.NotContains(t, logsPathCmd.Long, "Strictly read-only")
	long := strings.Join(strings.Fields(logsPathCmd.Long), " ")
	require.Contains(t, long, "does not write to the log file or the session store")
}
