package queueplan

// Snapshot consistency tests: pinning, reachability under concurrency, byte
// budget and per-page accounting (sec.4.5).

import (
	"encoding/json"
	"errors"
	"strconv"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
)

// mutation: in snapshot.go snapshotPage change `!isZeroToken(token) &&` to `false &&` -- the stale pin would serve a page with Restart == false and test (b) fails.
// mutation: in snapshot.go snapshotPage change `if taken+size > byteBudget {` to `if false {` -- the budget is never enforced: the oversized row is served and the pages overflow, failing (e), (d) and (f).
func TestSnapshotConsistency(t *testing.T) {
	ctx := t.Context()

	// (a) coherence on a quiet session.
	s, a, _, sessionID := newQueueFixture(t, DefaultQuota())
	i1 := admitOK(t, s, a, sessionID, "s-1", "one")
	i2 := admitOK(t, s, a, sessionID, "s-2", "two")
	i3 := admitOK(t, s, a, sessionID, "s-3", "three")
	editOK(t, s, a, Edit{SessionID: sessionID, ClientOpID: "s-edit", ItemID: i2.Item.ID, ExpectRevision: 1, Content: "two!"})

	page, err := s.Snapshot(ctx, a, sessionID, SnapshotToken{}, 0)
	require.NoError(t, err)
	require.False(t, page.Restart)
	require.Equal(t, int64(3), page.Epoch)
	require.Equal(t, int64(4), page.Revision)
	require.Equal(t, int64(3), summaryTotal(page.Summary))
	require.False(t, page.HasMore)
	require.Len(t, page.Items, 3)
	for i := 1; i < len(page.Items); i++ {
		require.Greater(t, page.Items[i].Seq, page.Items[i-1].Seq)
	}

	// (b) pinning: a stale pinned token answers a restart, not a mixed page.
	pinned := page.Next
	editOK(t, s, a, Edit{SessionID: sessionID, ClientOpID: "s-edit2", ItemID: i3.Item.ID, ExpectRevision: 1, Content: "three!"})
	page, err = s.Snapshot(ctx, a, sessionID, pinned, 0)
	require.NoError(t, err)
	require.True(t, page.Restart)
	require.Nil(t, page.Items)
	require.True(t, page.HasMore)
	require.Equal(t, SnapshotToken{}, page.Next)
	require.Equal(t, int64(5), page.Revision)
	require.Equal(t, int64(3), page.Epoch)
	_ = i1

	// (c) whole-list reachability under concurrent writers + a reader.
	quota := DefaultQuota()
	s2, wa, wb, sessionID2, path := newQueueFixtureAt(t, quota, nil)
	reader := openQueueWriter(t, path)

	admitted := make([][]Result, 2)
	writeErrs := make([][]error, 2)
	var writers sync.WaitGroup
	writers.Add(2)
	for w := 0; w < 2; w++ {
		w := w
		handle := wa
		if w == 1 {
			handle = wb
		}
		go func() {
			defer writers.Done()
			admitted[w] = make([]Result, 20)
			writeErrs[w] = make([]error, 20)
			for i := 0; i < 20; i++ {
				prefix := "w-a"
				if w == 1 {
					prefix = "w-b"
				}
				admitted[w][i], writeErrs[w][i] = s2.Admit(ctx, handle, Admit{
					SessionID:  sessionID2,
					ClientOpID: prefix + "-" + strconv.Itoa(i),
					Content:    string(rune('a'+w)) + "-" + strconv.Itoa(i),
				})
			}
		}()
	}

	var lastRevision int64
	for call := 0; call < 25; call++ {
		p, err := s2.Snapshot(ctx, reader, sessionID2, SnapshotToken{}, 0)
		require.NoError(t, err)
		require.False(t, p.Restart)
		require.GreaterOrEqual(t, p.Revision, summaryTotal(p.Summary))
		require.GreaterOrEqual(t, p.Epoch, maxSeq(p.Items))
		if call > 0 {
			require.GreaterOrEqual(t, p.Revision, lastRevision, "revision never decreases across sequential calls")
		}
		lastRevision = p.Revision
	}
	writers.Wait()
	for w := 0; w < 2; w++ {
		for i := 0; i < 20; i++ {
			require.NoError(t, writeErrs[w][i])
		}
	}

	want := make(map[string]bool, 40)
	for w := 0; w < 2; w++ {
		for i := 0; i < 20; i++ {
			want[admitted[w][i].Item.ID] = true
		}
	}
	seen := make(map[string]bool, 40)
	var prevSeq int64
	token := SnapshotToken{}
	for {
		p, err := s2.Snapshot(ctx, reader, sessionID2, token, 0)
		require.NoError(t, err)
		require.False(t, p.Restart)
		for _, it := range p.Items {
			require.Greater(t, it.Seq, prevSeq)
			prevSeq = it.Seq
			require.False(t, seen[it.ID], "duplicate item across pages")
			seen[it.ID] = true
		}
		if !p.HasMore {
			break
		}
		token = p.Next
	}
	require.Len(t, seen, 40)
	for id := range want {
		require.True(t, seen[id], "admitted item %s unreachable through paging", id)
	}

	// (d) byte budget: small budgets still make progress and reach all rows.
	s3, ha, _, sessionID3 := newQueueFixture(t, DefaultQuota())
	budget := make([]string, 30)
	for i := 0; i < 30; i++ {
		content := make([]byte, 2048)
		for j := range content {
			content[j] = byte('x')
		}
		budget[i] = string(content)
		admitOK(t, s3, ha, sessionID3, "bb-"+strconv.Itoa(i), budget[i])
	}

	var budgetPages []SnapshotPage
	token = SnapshotToken{}
	budgetSeen := make(map[string]bool, 30)
	pages := 0
	for {
		p, err := s3.Snapshot(ctx, ha, sessionID3, token, 5000)
		require.NoError(t, err)
		require.False(t, p.Restart)
		require.GreaterOrEqual(t, len(p.Items), 1, "every page makes progress")
		pages++
		budgetPages = append(budgetPages, p)
		for _, it := range p.Items {
			require.False(t, budgetSeen[it.ID], "item appears on two pages")
			budgetSeen[it.ID] = true
		}
		if !p.HasMore {
			break
		}
		token = p.Next
	}
	require.Greater(t, pages, 1, "the 5000-byte budget must split 30 x 2KiB items")
	require.Len(t, budgetSeen, 30)

	// (f) every encoded page fits the budget.
	for _, p := range budgetPages {
		b, err := json.Marshal(p)
		require.NoError(t, err)
		require.LessOrEqual(t, len(b), 5000)
	}

	// (e) oversized row: a single row that cannot fit the budget at all is
	// the typed SnapshotTooLargeError, never a silently oversized page
	// (sec.4.5); raising the budget lets paging continue.
	s4, h4, _, sessionID4 := newQueueFixture(t, DefaultQuota())
	bigBytes := make([]byte, 2<<20)
	for j := range bigBytes {
		bigBytes[j] = byte('x')
	}
	big := string(bigBytes) // 2 MiB of 'x': no JSON escaping, len == cap
	oversized := admitOK(t, s4, h4, sessionID4, "big-1", big)

	_, err = s4.Snapshot(ctx, h4, sessionID4, SnapshotToken{}, 1<<20)
	var too *SnapshotTooLargeError
	require.True(t, errors.As(err, &too))
	require.Equal(t, oversized.Item.ID, too.ItemID)
	require.Equal(t, oversized.Item.Seq, too.Seq)
	require.Equal(t, 1<<20, too.Budget)
	require.Greater(t, too.Encoded, int64(1<<20))

	page, err = s4.Snapshot(ctx, h4, sessionID4, SnapshotToken{}, 4<<20)
	require.NoError(t, err)
	require.False(t, page.Restart)
	require.Len(t, page.Items, 1)
	require.Equal(t, oversized.Item.ID, page.Items[0].ID)
}
