package queueplan

// Blob staging, commit, reference-aware collection and expiry tests
// (sec.4.1, sec.4.2).

import (
	"regexp"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// mutation: drop the whole `AND NOT EXISTS (...)` clause from CollectWebQueueBlobsOfRemovedItems in internal/store/db/sql/web_queue.sql (then sqlc generate) -- the referenced committed blob would be deleted at the first remove and this test fails.
func TestBlobStagingAndCollection(t *testing.T) {
	ctx := t.Context()
	clk := newQueueClock()
	quota := Quota{
		LifetimeMutations: 1000,
		PendingItems:      64,
		EditRemoveReserve: 1000,
		StagingBytes:      1 << 20,
		MaxAttachments:    10,
		StagedBlobExpiry:  10 * time.Minute,
	}
	s, a, _, sessionID, _ := newQueueFixtureAt(t, quota, clk)

	shaHex := regexp.MustCompile(`^[0-9a-f]{64}$`)

	data1 := []byte("attachment-bytes-1")
	desc1, err := s.StageBlob(ctx, a, sessionID, Attachment{FileName: "f.txt", MimeType: "text/plain", Data: data1})
	require.NoError(t, err)
	require.Regexp(t, shaHex, desc1.SHA256)
	require.Equal(t, int64(len(data1)), desc1.Size)
	require.Equal(t, int64(1), blobCount(t, a, sessionID))

	// Dedupe: the same bytes stage to the same sha and reuse the row.
	desc1b, err := s.StageBlob(ctx, a, sessionID, Attachment{FileName: "f.txt", MimeType: "text/plain", Data: data1})
	require.NoError(t, err)
	require.Equal(t, desc1.SHA256, desc1b.SHA256)
	require.Equal(t, int64(1), blobCount(t, a, sessionID))

	// Admitting with the staged ref commits the blob to the item.
	item1 := admitOK(t, s, a, sessionID, "blob-item-1", "one", Attachment{FileName: "f.txt", MimeType: "text/plain", SHA256: desc1.SHA256})
	state, committed, ok := blobRow(t, a, sessionID, desc1.SHA256)
	require.True(t, ok)
	require.Equal(t, "committed", state)
	require.True(t, committed.Valid)
	require.Equal(t, item1.Item.ID, committed.String)

	// A second item referencing the same sha (inline this time) dedupes:
	// still exactly one blob row.
	item2 := admitOK(t, s, a, sessionID, "blob-item-2", "two", Attachment{FileName: "f.txt", MimeType: "text/plain", Data: data1})
	require.Equal(t, int64(1), blobCount(t, a, sessionID))

	// Removing item1 collects nothing: item2 still references the blob.
	removeOK(t, s, a, Remove{SessionID: sessionID, ClientOpID: "blob-rm-1", ItemID: item1.Item.ID, ExpectRevision: 1})
	c, err := s.Collect(ctx, a, sessionID)
	require.NoError(t, err)
	require.Equal(t, int64(0), c.RemovedCommitted)
	_, _, ok = blobRow(t, a, sessionID, desc1.SHA256)
	require.True(t, ok, "a committed blob a live item references must survive the sweep")

	// A done row is its own retained receipt: it protects its blob too, so
	// collecting after item2 settles removes nothing (sec.4.2).
	doneItem(t, a, item2.Item.ID)
	c, err = s.Collect(ctx, a, sessionID)
	require.NoError(t, err)
	require.Equal(t, int64(0), c.RemovedCommitted)
	_, _, ok = blobRow(t, a, sessionID, desc1.SHA256)
	require.True(t, ok, "a committed blob a done row references must survive the sweep")

	// And done is terminal: not removable -- both sides of the removal
	// contract are covered; the refusal changes nothing (sec.3.3).
	_, err = s.Remove(t.Context(), a, Remove{SessionID: sessionID, ClientOpID: "blob-rm-done", ItemID: item2.Item.ID, ExpectRevision: 1})
	requireRefusal(t, err, RefusalConflict, ReasonNotRemovable)
	_, _, ok = blobRow(t, a, sessionID, desc1.SHA256)
	require.True(t, ok, "the refused remove must not touch the blob")

	// Deletion half with a fresh pair: two items share one blob (dedupe,
	// owner item4); removing both leaves nothing that protects it, and the
	// sweep deletes exactly that one committed row.
	data4 := []byte("attachment-bytes-4")
	item4 := admitOK(t, s, a, sessionID, "blob-item-4", "four", Attachment{FileName: "f4.txt", MimeType: "text/plain", Data: data4})
	item5 := admitOK(t, s, a, sessionID, "blob-item-5", "five", Attachment{FileName: "f5.txt", MimeType: "text/plain", Data: data4})
	require.Len(t, item4.Item.Payload.Attachments, 1)
	sha4 := item4.Item.Payload.Attachments[0].SHA256
	_, committed, ok = blobRow(t, a, sessionID, sha4)
	require.True(t, ok, "the second admit deduped onto the same blob row")
	require.Equal(t, item4.Item.ID, committed.String)
	require.Equal(t, int64(2), blobCount(t, a, sessionID))

	removeOK(t, s, a, Remove{SessionID: sessionID, ClientOpID: "blob-rm-4", ItemID: item4.Item.ID, ExpectRevision: 1})
	removeOK(t, s, a, Remove{SessionID: sessionID, ClientOpID: "blob-rm-5", ItemID: item5.Item.ID, ExpectRevision: 1})
	c, err = s.Collect(ctx, a, sessionID)
	require.NoError(t, err)
	require.Equal(t, int64(1), c.RemovedCommitted)
	_, _, ok = blobRow(t, a, sessionID, sha4)
	require.False(t, ok, "the unreferenced committed blob is collected")

	// Staged expiry: a staged (never admitted) blob dies past the expiry
	// cutoff, driven by the controllable clock. data2 is staged at T0;
	// after 11 minutes the cutoff is T0+1min, so data2 expires while
	// everything committed survives.
	data2 := []byte("attachment-bytes-2")
	desc2, err := s.StageBlob(ctx, a, sessionID, Attachment{FileName: "g.txt", MimeType: "text/plain", Data: data2})
	require.NoError(t, err)
	_, _, ok = blobRow(t, a, sessionID, desc2.SHA256)
	require.True(t, ok)
	clk.now = clk.now.Add(11 * time.Minute)
	c, err = s.Collect(ctx, a, sessionID)
	require.NoError(t, err)
	require.Equal(t, int64(1), c.ExpiredStaged)
	_, _, ok = blobRow(t, a, sessionID, desc2.SHA256)
	require.False(t, ok)
	_, _, ok = blobRow(t, a, sessionID, desc1.SHA256)
	require.True(t, ok, "the done row keeps protecting its blob past the staged sweep")

	// Staging budget: 10 bytes against an 8-byte budget refuses and writes
	// no row.
	tight := NewStore(Quota{StagingBytes: 8})
	_, err = tight.StageBlob(ctx, a, sessionID, Attachment{FileName: "h.txt", MimeType: "text/plain", Data: []byte("0123456789")})
	requireRefusal(t, err, RefusalQuota, ReasonStagingBudget)
	// data2 expired; sha4 was collected; sha1 survives, protected by the
	// done row, until the session cascade.
	require.Equal(t, int64(1), blobCount(t, a, sessionID))
}

// mutation: in internal/store/db/sql/web_queue.sql change DeleteExpiredStagedWebQueueBlobs's `AND state = 'staged'` to `AND (state = 'staged' OR state = state)` and re-run sqlc generate -- the sweep would delete the just-committed blob in the admit-first order and the committed-row assertion fails.
func TestCollectRacesAdmission(t *testing.T) {
	// The admit-first order, without the race.
	admitClock := newQueueClock()
	as, ah, _, asid, _ := newQueueFixtureAt(t, DefaultQuota(), admitClock)
	staged, err := as.StageBlob(t.Context(), ah, asid, Attachment{FileName: "a.txt", MimeType: "text/plain", Data: []byte("admit-first")})
	require.NoError(t, err)
	admitOK(t, as, ah, asid, "admit-first", "x", Attachment{FileName: "a.txt", MimeType: "text/plain", SHA256: staged.SHA256})
	admitClock.now = admitClock.now.Add(11 * time.Minute)
	swept, err := as.Collect(t.Context(), ah, asid)
	require.NoError(t, err)
	require.Equal(t, int64(0), swept.ExpiredStaged)
	require.Equal(t, int64(1), blobCount(t, ah, asid))

	// The expired-staged sweep races an admission that commits the same
	// staged blob. Both orders are safe (sec.4.2): the sweep deletes the
	// staged row, or the admission commits it first and the sweep never
	// touches committed rows.
	clk := newQueueClock()
	s, a, b, sessionID, _ := newQueueFixtureAt(t, DefaultQuota(), clk)
	desc, err := s.StageBlob(t.Context(), a, sessionID, Attachment{FileName: "r.txt", MimeType: "text/plain", Data: []byte("race-bytes")})
	require.NoError(t, err)
	clk.now = clk.now.Add(11 * time.Minute)

	var admitted Result
	var admitErr error
	var collected Collected
	var collectErr error
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		collected, collectErr = s.Collect(t.Context(), a, sessionID)
	}()
	go func() {
		defer wg.Done()
		admitted, admitErr = s.Admit(t.Context(), b, Admit{
			SessionID:   sessionID,
			ClientOpID:  "race-blob",
			Content:     "x",
			Attachments: []Attachment{{FileName: "r.txt", MimeType: "text/plain", SHA256: desc.SHA256}},
		})
	}()
	wg.Wait()
	require.NoError(t, collectErr)

	if admitErr == nil {
		require.Equal(t, int64(0), collected.ExpiredStaged)
		require.Equal(t, int64(0), collected.RemovedCommitted)
		state, committed, ok := blobRow(t, a, sessionID, desc.SHA256)
		require.True(t, ok)
		require.Equal(t, "committed", state)
		require.True(t, committed.Valid)
		require.Equal(t, admitted.Item.ID, committed.String)
	} else {
		requireRefusal(t, admitErr, RefusalInvalid, ReasonBlobNotStaged)
		require.Equal(t, int64(0), blobCount(t, a, sessionID))
		require.Equal(t, int64(0), receiptCount(t, a, sessionID))
		require.Equal(t, int64(0), itemCount(t, a, sessionID, StatePending))
	}
}
