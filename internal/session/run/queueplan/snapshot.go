package queueplan

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"

	"github.com/PHPCraftdream/rush/internal/store/db"
)

// Snapshot paging constants (sec.4.5).
const (
	snapshotMaxRows          = 500 // hard row cap per page
	snapshotFetchRows        = 50  // rows fetched per batch inside the read tx
	defaultSnapshotPageBytes = 1 << 20
)

// SnapshotToken pins one logical snapshot across pages (sec.4.5): the
// epoch/revision pair must still match when the next page is read, or the
// reader restarts. The zero token starts a snapshot.
type SnapshotToken struct {
	Epoch            int64 // SnapshotVersion.MaxSeq at page time
	Revision         int64 // SnapshotVersion.SumRevision at page time
	ActionableCursor int64 // last actionable seq served; 0 = first page
	DoneCursor       int64 // last done seq served; 0 = first page
}

// isZeroToken reports whether the token starts a fresh snapshot.
func isZeroToken(t SnapshotToken) bool {
	return t.Epoch == 0 && t.Revision == 0 && t.ActionableCursor == 0 && t.DoneCursor == 0
}

// SnapshotPage is one page of a snapshot read.
type SnapshotPage struct {
	Epoch    int64
	Revision int64
	Items    []Item // nil on Restart
	// Summary counts rows by state over the whole session at page time.
	Summary map[string]int64
	HasMore bool
	// Next pins the page just served; carry it to the next call.
	Next SnapshotToken
	// Restart reports that the caller's pinned pair no longer matches:
	// the queue moved under the paging read and paging must start over.
	Restart bool
}

// SnapshotTooLargeError is the plan-4.5 answer to a page budget that
// cannot carry the next row at all: the encoded page never exceeds the
// budget and the store refuses instead of silently truncating the
// actionable list or serving an oversized page. The byte budget is a
// deploy-time configuration (sec.4.5); raising it lets paging continue.
type SnapshotTooLargeError struct {
	ItemID  string
	Seq     int64
	Encoded int64 // size of the JSON page that would carry this item alone
	Budget  int
}

func (e *SnapshotTooLargeError) Error() string {
	return fmt.Sprintf("queue snapshot: item %s at seq %d needs %d bytes, page budget is %d",
		e.ItemID, e.Seq, e.Encoded, e.Budget)
}

// Snapshot pages the actionable list (every non-done row, oldest first):
// the full actionable list is reachable regardless of pagination depth
// (sec.4.5). byteBudget <= 0 selects the default page budget.
func (s *Store) Snapshot(ctx context.Context, h *sql.DB, sessionID string, token SnapshotToken, byteBudget int) (SnapshotPage, error) {
	return s.snapshotPage(ctx, h, sessionID, token, byteBudget, false)
}

// SnapshotDone pages the done-state history newest first (sec.4.5),
// under the same epoch/revision pinning.
func (s *Store) SnapshotDone(ctx context.Context, h *sql.DB, sessionID string, token SnapshotToken, byteBudget int) (SnapshotPage, error) {
	return s.snapshotPage(ctx, h, sessionID, token, byteBudget, true)
}

// snapshotPage is the shared paging core: everything runs inside one read
// transaction, which is what makes the page consistent with the pinned
// epoch/revision pair (sec.2.1, sec.4.5). A deleted session answers the
// typed not-found refusal instead of an empty page (sec.4.5).
func (s *Store) snapshotPage(ctx context.Context, h *sql.DB, sessionID string, token SnapshotToken, byteBudget int, done bool) (SnapshotPage, error) {
	if sessionID == "" {
		return SnapshotPage{}, errors.New("queue snapshot: empty session id")
	}
	if byteBudget <= 0 {
		byteBudget = defaultSnapshotPageBytes
	}

	tx, err := h.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return SnapshotPage{}, fmt.Errorf("begin read tx: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck
	q := db.New(tx)

	if err := checkSession(ctx, q, sessionID); err != nil {
		return SnapshotPage{}, err
	}

	version, err := q.SnapshotVersion(ctx, sessionID)
	if err != nil {
		return SnapshotPage{}, err
	}

	// A page read under a stale pin answers with a restart instead of
	// serving a mixed page (sec.4.5).
	if !isZeroToken(token) &&
		(token.Epoch != version.MaxSeq || token.Revision != version.SumRevision) {
		summary, err := stateCounts(ctx, q, sessionID)
		if err != nil {
			return SnapshotPage{}, err
		}
		page := SnapshotPage{
			Epoch:    version.MaxSeq,
			Revision: version.SumRevision,
			Summary:  summary,
			HasMore:  true,
			Next:     SnapshotToken{},
			Restart:  true,
		}
		if err := tx.Commit(); err != nil {
			return SnapshotPage{}, fmt.Errorf("commit read tx: %w", err)
		}
		return page, nil
	}

	// Page the rows incrementally inside one read tx: each batch is small,
	// the budget is enforced per row, and a row that cannot fit the budget
	// at all is a typed refusal, never an oversized page (sec.4.5).
	var items []Item
	// The budget is over the JSON encoding of the returned page.
	summary, err := stateCounts(ctx, q, sessionID)
	if err != nil {
		return SnapshotPage{}, err
	}
	taken, err := envelopeSize(version.MaxSeq, version.SumRevision, summary)
	if err != nil {
		return SnapshotPage{}, err
	}
	var lastSeq int64
	exhausted := false
	cutEarly := false
	cursor := token.ActionableCursor
	if done {
		cursor = token.DoneCursor
		if cursor <= 0 {
			cursor = math.MaxInt64
		}
	}
	for len(items) < snapshotMaxRows && !cutEarly {
		batch := snapshotFetchRows
		if remaining := snapshotMaxRows - len(items); remaining < batch {
			batch = remaining
		}
		rows, err := listPage(ctx, q, sessionID, cursor, done, int64(batch))
		if err != nil {
			return SnapshotPage{}, err
		}
		if len(rows) < batch {
			exhausted = true
		}
		for _, row := range rows {
			item, err := itemFromRow(row)
			if err != nil {
				return SnapshotPage{}, err
			}
			encoded, err := json.Marshal(item)
			if err != nil {
				return SnapshotPage{}, err
			}
			size := len(encoded) + 1 // the separating comma
			if taken+size > byteBudget {
				if len(items) == 0 {
					_ = tx.Rollback() //nolint:errcheck
					return SnapshotPage{}, &SnapshotTooLargeError{
						ItemID:  row.ID,
						Seq:     row.Seq,
						Encoded: int64(taken + size),
						Budget:  byteBudget,
					}
				}
				cutEarly = true
				break
			}
			items = append(items, item)
			taken += size
			lastSeq = row.Seq
			cursor = row.Seq
		}
		if exhausted || cutEarly {
			break
		}
	}

	// HasMore/Next: when cutEarly fired, lastSeq is the last SERVED row --
	// the over-budget row was not served, so the next page re-attempts it
	// (after the budget is raised the row is reachable). When nothing was
	// served on the done side, lastSeq stays 0 and the next call restarts
	// from the top.
	next := token
	next.Epoch = version.MaxSeq
	next.Revision = version.SumRevision
	if done {
		next.DoneCursor = lastSeq // 0 when nothing was served
	} else {
		next.ActionableCursor = lastSeq
	}

	page := SnapshotPage{
		Epoch:    version.MaxSeq,
		Revision: version.SumRevision,
		Items:    items,
		Summary:  summary,
		HasMore:  cutEarly || !exhausted,
		Next:     next,
	}
	if err := tx.Commit(); err != nil {
		return SnapshotPage{}, fmt.Errorf("commit read tx: %w", err)
	}
	return page, nil
}

// envelopeSize is the JSON size of a page without items, with the longest
// possible next token.
func envelopeSize(epoch, revision int64, summary map[string]int64) (int, error) {
	encoded, err := json.Marshal(SnapshotPage{
		Epoch:    epoch,
		Revision: revision,
		Items:    []Item{},
		Summary:  summary,
		Next:     SnapshotToken{math.MaxInt64, math.MaxInt64, math.MaxInt64, math.MaxInt64},
	})
	if err != nil {
		return 0, err
	}
	return len(encoded), nil
}

// listPage runs one batch of the pinned page query for one direction:
// actionable forward from the after-cursor, or done backward from the
// before-cursor (the MaxInt64 start translation happened in the caller).
func listPage(ctx context.Context, q *db.Queries, sessionID string, cursor int64, done bool, rowLimit int64) ([]db.WebQueueItem, error) {
	if done {
		return q.ListWebQueueDonePage(ctx, db.ListWebQueueDonePageParams{
			SessionID: sessionID,
			BeforeSeq: cursor,
			RowLimit:  rowLimit,
		})
	}
	return q.ListWebQueueActionablePage(ctx, db.ListWebQueueActionablePageParams{
		SessionID: sessionID,
		AfterSeq:  cursor,
		RowLimit:  rowLimit,
	})
}

// stateCounts builds the whole-session summary carried on every page.
func stateCounts(ctx context.Context, q *db.Queries, sessionID string) (map[string]int64, error) {
	rows, err := q.ListWebQueueStateCounts(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	summary := make(map[string]int64, len(rows))
	for _, r := range rows {
		summary[r.State] = r.N
	}
	return summary, nil
}
