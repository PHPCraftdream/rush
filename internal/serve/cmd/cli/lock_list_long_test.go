package cli

// Task #267 (lane helps, final follow-up): `lock list` previously registered
// only a Short (no Long). Added the smallest useful Long verified against
// the implementation (newLockListCmd RunE): it prints each lock name plus
// its current holder, quarantined stuck holders, and waiters, and never
// modifies a lock. Revert-check: emptying the Long turns the assertions red.

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestLockListLong_DescribesHoldersAndReadOnly(t *testing.T) {
	cmd := newLockListCmd()
	require.NotEmpty(t, cmd.Long)
	long := strings.Join(strings.Fields(cmd.Long), " ")
	require.Contains(t, long, "holder")
	require.Contains(t, long, "quarantined")
	require.Contains(t, long, "waiters")
	require.Contains(t, long, "Read-only")
}
