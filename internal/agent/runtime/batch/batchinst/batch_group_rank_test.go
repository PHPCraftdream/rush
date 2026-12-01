package batchinst

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// TestBatchGroupRankFixedTable pins the fixed group ranks and the
// "missing group" answer of the accessor that replaced the exported map.
func TestBatchGroupRankFixedTable(t *testing.T) {
	t.Parallel()
	cases := []struct {
		group string
		rank  int
	}{
		{BatchGroupIO, 0},
		{BatchGroupCLIDriver, 1},
		{BatchGroupAgentDriver, 2},
		{BatchGroupDefault, 0},
	}
	for _, tc := range cases {
		rank, ok := BatchGroupRank(tc.group)
		require.True(t, ok, "group %q is ranked", tc.group)
		require.Equal(t, tc.rank, rank, "rank of group %q", tc.group)
	}
	rank, ok := BatchGroupRank("no-such-group")
	require.False(t, ok)
	require.Zero(t, rank)
}

// TestBatchGroupRanksSnapshotIsACopy pins that the snapshot never aliases
// the package table: mutating it changes no later answer.
func TestBatchGroupRanksSnapshotIsACopy(t *testing.T) {
	t.Parallel()
	want := map[string]int{BatchGroupIO: 0, BatchGroupCLIDriver: 1, BatchGroupAgentDriver: 2, BatchGroupDefault: 0}
	snap := BatchGroupRanksSnapshot()
	require.Equal(t, want, snap)

	snap[BatchGroupIO] = 99
	delete(snap, BatchGroupCLIDriver)

	require.Equal(t, want, BatchGroupRanksSnapshot())
	rank, ok := BatchGroupRank(BatchGroupIO)
	require.True(t, ok)
	require.Zero(t, rank)
	rank, ok = BatchGroupRank(BatchGroupCLIDriver)
	require.True(t, ok)
	require.Equal(t, 1, rank)
}
