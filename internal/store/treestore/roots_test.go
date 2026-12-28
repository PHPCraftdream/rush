package treestore

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// A walk cut short by its deadline continues with the next tree. Fails if
// ReadTreesAfter ignores after, or returns it unchanged.
func TestReadTreesAfterContinuesPastTheDeadline(t *testing.T) {
	s := newStore(t, t.TempDir(), 1)
	s.reserve = true
	for _, id := range []string{"a", "b", "c"} {
		require.NoError(t, s.ReserveTreeRoot(context.Background(), id))
	}
	var seen []string
	after := ""
	for range 4 {
		ctx, cancel := context.WithCancel(context.Background())
		var err error
		after, err = s.ReadTreesAfter(ctx, after, func(Conns) error {
			cancel()
			return nil
		})
		require.ErrorIs(t, err, context.Canceled)
		seen = append(seen, after)
	}
	require.Equal(t, []string{"a", "b", "c", "a"}, seen)
}

// Short walks still reach every tree. Fails if ReadTreesInTurn drops the
// assignment of s.turn.
func TestReadTreesInTurnContinuesBetweenCalls(t *testing.T) {
	s := newStore(t, t.TempDir(), 1)
	s.reserve = true
	for _, id := range []string{"a", "b"} {
		require.NoError(t, s.ReserveTreeRoot(context.Background(), id))
	}
	for range 3 {
		ctx, cancel := context.WithCancel(context.Background())
		require.ErrorIs(t, s.ReadTreesInTurn(ctx, 0, func(Conns) error {
			cancel()
			return nil
		}), context.Canceled)
	}
	require.Equal(t, "a", s.turn)
}

// Two live processes let a tree neither uses settle. Fails if ReadTreesAfter
// opens trees that idleElsewhere reports, or if it reports one holding work.
func TestWalksOfTwoProcessesLetATreeSettle(t *testing.T) {
	ctx := context.Background()
	dataDir := newSummarized(t)
	a, b := summaryStore(t, dataDir, titles), summaryStore(t, dataDir, titles)
	walked := func(s *Store) (n int) {
		t.Helper()
		require.NoError(t, s.ReadTrees(ctx, func(Conns) error { n++; return nil }, HasDriver))
		return n
	}
	settle := func(s *Store) {
		t.Helper()
		s.mu.Lock()
		if e := s.entries["root"]; e != nil {
			e.idle = time.Now().Add(-2 * idleSummaryAfter)
		}
		s.mu.Unlock()
		require.NoError(t, s.RepairSummaries(ctx, 0))
	}
	execTree(t, a, "root", `INSERT INTO session_drivers(session_id, host_id, pid, claimed_at) VALUES('root', 'host', 1, 1)`)
	require.Equal(t, 1, walked(b), "work of another process is seen")
	execTree(t, a, "root", `DELETE FROM session_drivers`)

	for range 2 {
		for _, s := range []*Store{a, b} {
			settle(s)
			require.Zero(t, walked(s))
		}
	}
	require.Zero(t, countRows(t, a, "tree_dirty"))
	requireTrusted(t, a, "old")
}

// Fails if SummariesOf or WithShared reads the registry once per id, or Route
// reads it again for a session WithShared found in the shared store.
func TestManySessionsAreLookedUpAtOnce(t *testing.T) {
	ctx := context.Background()
	dataDir := newSummarized(t)
	s := summaryStore(t, dataDir, titles)
	var lookups atomic.Int64
	ctx = CountLookups(ctx, &lookups)
	ids := []string{"root", "shared-1", "shared-2", "root"}

	got, err := s.SummariesOf(ctx, ids)
	require.NoError(t, err)
	require.Len(t, got, 1)
	require.Equal(t, "old", string(got["root"].Row))
	ctx = s.WithShared(ctx, ids)
	require.EqualValues(t, 2, lookups.Load())

	shared := sharedConns(t)
	for _, id := range []string{"shared-1", "shared-2"} {
		conns, release, err := s.Route(ctx, id, shared)
		require.NoError(t, err)
		require.Equal(t, shared, conns)
		release()
	}
	require.EqualValues(t, 2, lookups.Load())
	conns, release, err := s.Route(ctx, "root", shared)
	require.NoError(t, err)
	require.NotEqual(t, shared, conns)
	release()
}
