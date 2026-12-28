package treestore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/PHPCraftdream/rush/internal/kit/fs/filelock"
)

// WorkKind names a kind of work a tree database may hold. The registry keeps
// one pointer per tree and kind; a tree's work lock orders the writer that sets
// it against the collector that drops it. Take the lock holding no lease.
type WorkKind string

const (
	WorkQueue  WorkKind = "queue"  // session_run_queue
	WorkOutbox WorkKind = "outbox" // orphan_call_outbox
	WorkTurn   WorkKind = "turn"   // unfinished assistant messages
	WorkWake   WorkKind = "wake"   // wake_schedules
)

const (
	workLockName = "work.lock"
	workLockWait = 10 * time.Second
)

// WithWork points at treeID for kind, then runs write, under the work lock.
func (s *Store) WithWork(ctx context.Context, treeID string, kind WorkKind, write func() error) error {
	if s.unavailable != nil {
		return s.unavailable
	}
	unlock, err := s.lockWork(ctx, treeID)
	if err != nil {
		return err
	}
	defer unlock()
	if _, err := s.registry.ExecContext(ctx, `INSERT INTO tree_work(tree_id, kind) VALUES(?, ?) ON CONFLICT(tree_id, kind) DO NOTHING`,
		treeID, string(kind)); err != nil {
		return fmt.Errorf("record %s work of tree %q: %w", kind, treeID, err)
	}
	return write()
}

// SettleWork drops the pointer of treeID for kind unless has finds work left.
func (s *Store) SettleWork(ctx context.Context, treeID string, kind WorkKind, has func(Conns) (bool, error)) error {
	if s.unavailable != nil {
		return s.unavailable
	}
	unlock, err := s.lockWork(ctx, treeID)
	if err != nil {
		return err
	}
	defer unlock()
	conns, release, err := s.Lease(ctx, treeID)
	if err != nil {
		return err
	}
	defer release()
	left, err := has(conns)
	if err != nil || left {
		return err
	}
	_, err = s.registry.ExecContext(ctx, `DELETE FROM tree_work WHERE tree_id = ? AND kind = ?`, treeID, string(kind))
	return err
}

// WorkTrees returns the trees pointed at for kind.
func (s *Store) WorkTrees(ctx context.Context, kind WorkKind) ([]string, error) {
	if s.unavailable != nil {
		return nil, s.unavailable
	}
	rows, err := s.registry.QueryContext(ctx, `SELECT tree_id FROM tree_work WHERE kind = ? ORDER BY tree_id`, string(kind))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var trees []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		trees = append(trees, id)
	}
	return trees, rows.Err()
}

func (s *Store) lockWork(ctx context.Context, treeID string) (func(), error) {
	ctx, cancel := context.WithTimeout(ctx, workLockWait)
	defer cancel()
	lock, err := filelock.AcquireFileLockContext(ctx, filepath.Join(s.treeDir(treeID), workLockName))
	if err != nil {
		return nil, fmt.Errorf("lock work of tree %q: %w", treeID, err)
	}
	return func() {
		if err := lock.Release(); err != nil {
			slog.Warn("Failed to release a tree work lock", "tree_id", treeID, "error", err)
		}
	}, nil
}

// summaryFormat names the meaning of the summary columns, the WorkBits and
// the row encoding; a summary of another format counts as missing.
const summaryFormat = 1

// idleSummaryAfter is how long RepairSummaries leaves an unleased tree pooled.
const idleSummaryAfter = time.Minute

// WorkBits says what unfinished work a summarized tree holds. Persisted.
type WorkBits uint32

const (
	HasDriver    WorkBits = 1 << iota // a session driver marker
	HasDebt                           // an undelivered or unreacted notice
	HasLiveBatch                      // a batch row a background pass may still act on
	HasBatch                          // any batch row, finished ones included
	HasQuestion                       // an open question or an unused answer
	HasWake                           // an active wake schedule
	HasQueue                          // run queue, outbox or pending inject
)

// workBitsSQL has one column per WorkBits bit, in bit order. Each is at least
// as wide as the queries of the fact readers and background passes.
const workBitsSQL = `SELECT
	EXISTS(SELECT 1 FROM session_drivers),
	EXISTS(SELECT 1 FROM batch_nodes WHERE notice_selected = 1 AND delivery != 'void' AND (delivery = 'pending' OR (wake = 1 AND reacted = 0)))
		OR EXISTS(SELECT 1 FROM session_notices WHERE delivery != 'void' AND (delivery = 'pending' OR (wake = 1 AND reacted = 0))),
	EXISTS(SELECT 1 FROM batch_nodes WHERE state IN ('pending', 'starting', 'running', 'cancelling'))
		OR EXISTS(SELECT 1 FROM batch_nodes WHERE node_id = root_id AND announced = 0 AND origin_cli = 0)
		OR EXISTS(SELECT 1 FROM batch_control_requests WHERE status = 'pending')
		OR EXISTS(SELECT 1 FROM batch_adoptions WHERE state IN ('claimed', 'imported')),
	EXISTS(SELECT 1 FROM batch_nodes),
	EXISTS(SELECT 1 FROM batch_questions WHERE phase IN ('waiting_for_answer', 'answered'))
		OR EXISTS(SELECT 1 FROM batch_answers WHERE consumed_message_id IS NULL)
		OR EXISTS(SELECT 1 FROM session_notices WHERE kind = 'child_question' AND delivery != 'void' AND (delivery = 'pending' OR (wake = 1 AND reacted = 0))),
	EXISTS(SELECT 1 FROM wake_schedules WHERE state = 'active'),
	EXISTS(SELECT 1 FROM session_run_queue WHERE status IN ('pending', 'leased'))
		OR EXISTS(SELECT 1 FROM orphan_call_outbox WHERE status IN ('pending', 'processing'))
		OR EXISTS(SELECT 1 FROM pending_injects)`

func readWorkBits(ctx context.Context, conn *sql.DB) (WorkBits, error) {
	var has [7]bool
	if err := conn.QueryRowContext(ctx, workBitsSQL).Scan(&has[0], &has[1], &has[2], &has[3], &has[4], &has[5], &has[6]); err != nil {
		return 0, fmt.Errorf("read tree work: %w", err)
	}
	var bits WorkBits
	for i, set := range has {
		if set {
			bits |= 1 << i
		}
	}
	return bits, nil
}

// SummaryFunc reads the summary rows of one tree: its sessions without parent.
// It must not open trees of the Store.
type SummaryFunc func(context.Context, Conns) ([]SessionSummary, error)

// SetSummarizer makes the Store summarize a tree before closing it. A read-only
// Store never summarizes.
func (s *Store) SetSummarizer(f SummaryFunc) {
	if s.readOnly {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.summarizer = f
}

// writeSummary replaces the summary of a tree and drops the marks of writers,
// in one registry transaction. The caller holds the tree's summary lock and
// knows that writers write no more through handles the read cannot see.
func (s *Store) writeSummary(ctx context.Context, treeID string, conns Conns, summarize SummaryFunc, writers ...string) error {
	work, err := readWorkBits(ctx, conns.Read)
	if err != nil {
		return err
	}
	sessions, err := summarize(ctx, conns)
	if err != nil {
		return fmt.Errorf("summarize tree %q: %w", treeID, err)
	}
	return s.inRegistry(ctx, func(tx *sql.Tx) error {
		if err := dropSummaries(ctx, tx, treeID); err != nil {
			return err
		}
		// A deleted tree and a shared one get no summary.
		var resident bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM trees WHERE tree_id = ? AND residency = ?)`,
			treeID, ResidencyTree).Scan(&resident); err != nil {
			return err
		}
		if resident {
			if _, err := tx.ExecContext(ctx, `INSERT INTO tree_summaries(tree_id, format, work, updated_at) VALUES(?, ?, ?, ?)`,
				treeID, summaryFormat, int64(work), time.Now().Unix()); err != nil {
				return err
			}
			for _, r := range sessions {
				if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO session_summaries(session_id, tree_id, workspace_root, updated_at, active_at, spent, "row") VALUES(?, ?, ?, ?, ?, ?, ?)`,
					r.SessionID, treeID, r.WorkspaceRoot, r.UpdatedAt, r.ActiveAt, r.Spent, r.Row); err != nil {
					return err
				}
			}
		}
		for _, writer := range writers {
			if _, err := tx.ExecContext(ctx, `DELETE FROM tree_dirty WHERE tree_id = ? AND writer_id = ?`, treeID, writer); err != nil {
				return err
			}
		}
		return nil
	})
}

func dropSummaries(ctx context.Context, tx *sql.Tx, treeID string) error {
	for _, query := range []string{
		`DELETE FROM session_summaries WHERE tree_id = ?`,
		`DELETE FROM tree_summaries WHERE tree_id = ?`,
	} {
		if _, err := tx.ExecContext(ctx, query, treeID); err != nil {
			return err
		}
	}
	return nil
}

// RepairSummaries closes the trees this Store has not leased for a while, then
// summarizes the trees marked by a dead writer and those without a summary. It
// goes round the trees over several calls; budget, if positive, bounds one.
// Trees that fail are named in an *UnreadableError.
func (s *Store) RepairSummaries(ctx context.Context, budget time.Duration) error {
	if !s.Reserving() || s.unavailable != nil || s.readOnly {
		return nil
	}
	if s.isClosed() {
		return ErrClosed
	}
	if budget > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, budget)
		defer cancel()
	}
	for _, id := range s.idleTrees(time.Now().Add(-idleSummaryAfter)) {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := s.evict(ctx, id); err != nil {
			slog.Warn("Failed to close an idle tree", "tree_id", id, "error", err)
		}
	}
	s.mu.Lock()
	summarize, after := s.summarizer, s.repairTurn
	s.mu.Unlock()
	if summarize == nil {
		return nil
	}
	trees, err := s.unsettledTrees(ctx)
	if err != nil {
		return err
	}
	start, found := slices.BinarySearch(trees, after)
	if found {
		start++
	}
	var failed []string
	var errs []error
	for i := range trees {
		if err := ctx.Err(); err != nil {
			return err
		}
		id := trees[(start+i)%len(trees)]
		if err := s.repairTree(ctx, id, summarize); err != nil {
			failed, errs = append(failed, id), append(errs, err)
		}
		s.mu.Lock()
		s.repairTurn = id
		s.mu.Unlock()
	}
	if len(failed) == 0 {
		return nil
	}
	return &UnreadableError{Sessions: failed, Err: errors.Join(errs...)}
}

// Reindex restores what the registry lost, rebuilding one that is missing or
// damaged, then drops every summary and summarizes every resident tree, without a
// budget. It removes no live writer's mark: such a tree is counted busy and that
// writer summarizes it. Trees that fail stay unsummarized and are named in an
// *UnreadableError.
func (s *Store) Reindex(ctx context.Context) (summarized, busy int, err error) {
	if !s.Reserving() {
		return 0, 0, nil
	}
	if s.unavailable != nil {
		s.mu.Lock()
		summarize := s.summarizer
		s.mu.Unlock()
		if summarize == nil {
			return 0, 0, s.unavailable
		}
		fresh, unlock, err := s.rebuildRegistry(ctx, summarize)
		if err != nil {
			return 0, 0, err
		}
		// Held to the end: a process that starts meanwhile must not see it half full.
		defer unlock()
		defer fresh.Close() //nolint:errcheck
		return fresh.Reindex(ctx)
	}
	s.mu.Lock()
	summarize, closed := s.summarizer, s.closed
	s.mu.Unlock()
	switch {
	case closed:
		return 0, 0, ErrClosed
	case summarize == nil: // a read-only Store has none
		return 0, 0, errors.New("tree store cannot summarize")
	}
	var failed []string
	var errs []error
	if err := s.inRegistry(ctx, func(tx *sql.Tx) error {
		for _, query := range []string{`DELETE FROM session_summaries`, `DELETE FROM tree_summaries`} {
			if _, err := tx.ExecContext(ctx, query); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return 0, 0, err
	}
	if err := s.restoreTrees(ctx); err != nil {
		var unreadable *UnreadableError
		if errors.As(err, &unreadable) {
			failed = append(failed, unreadable.Sessions...)
			errs = append(errs, unreadable.Err)
		} else {
			return 0, 0, err
		}
	}
	trees, err := s.treeRoots(ctx)
	if err != nil {
		return 0, 0, err
	}
	for _, id := range trees {
		if err := ctx.Err(); err != nil {
			return 0, 0, err
		}
		if slices.Contains(failed, id) {
			continue
		}
		// Our own idle handles go first: their mark is not another writer's.
		if err := s.evict(ctx, id); err != nil {
			slog.Warn("Failed to close an idle tree", "tree_id", id, "error", err)
		}
		if err := s.repairTree(ctx, id, summarize); err != nil {
			// A tree deleted meanwhile is not a failure.
			if _, gone := s.registered(ctx, id); errors.Is(gone, sql.ErrNoRows) {
				continue
			}
			failed, errs = append(failed, id), append(errs, err)
		}
	}
	trusted, open, err := s.Summaries(ctx)
	if err != nil {
		return 0, 0, err
	}
	for _, id := range open {
		if !slices.Contains(failed, id) {
			busy++
		}
	}
	if len(failed) != 0 {
		err = &UnreadableError{Sessions: failed, Err: errors.Join(errs...)}
	}
	return len(trusted), busy, err
}

// unsettledTrees are the resident trees another writer marks or nobody has
// summarized.
func (s *Store) unsettledTrees(ctx context.Context) ([]string, error) {
	return s.registryStrings(ctx, `SELECT tree_id FROM trees t WHERE residency = ? AND (
		EXISTS(SELECT 1 FROM tree_dirty d WHERE d.tree_id = t.tree_id AND d.writer_id != ?)
		OR NOT EXISTS(SELECT 1 FROM tree_summaries m WHERE m.tree_id = t.tree_id AND m.format = ?))
		ORDER BY tree_id`, ResidencyTree, s.writerID, summaryFormat)
}

// registryStrings reads one text column whole, so no query stays open.
func (s *Store) registryStrings(ctx context.Context, query string, args ...any) ([]string, error) {
	rows, err := s.registry.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

func (s *Store) repairTree(ctx context.Context, treeID string, summarize SummaryFunc) error {
	dir := s.treeDir(treeID)
	// A missing database is never recreated here.
	if _, err := os.Stat(filepath.Join(dir, treeDBName)); err != nil {
		return fmt.Errorf("registered tree %q has no database: %w", treeID, err)
	}
	unlock, err := s.lockSummary(ctx, treeID)
	if err != nil {
		return err
	}
	defer unlock()
	writers, err := s.registryStrings(ctx, `SELECT writer_id FROM tree_dirty WHERE tree_id = ?`, treeID)
	if err != nil {
		return err
	}
	// Probed before the read: a writer dead now wrote nothing after it.
	var dead []string
	for _, writer := range writers {
		// Under the summary lock a tree this Store does not pool has no handles
		// of ours, so a mark of ours is stale.
		if writer == s.writerID && !s.pooled(treeID) || writer != s.writerID && s.writerDead(writer) {
			dead = append(dead, writer)
		}
	}
	if len(dead) == 0 {
		// A live writer summarizes when it closes the tree.
		if len(writers) > 0 {
			return nil
		}
		var done bool
		if err := s.registry.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM tree_summaries WHERE tree_id = ? AND format = ?)`,
			treeID, summaryFormat).Scan(&done); err != nil || done {
			return err
		}
	}
	// Outside the pool, so this read does not mark the tree.
	conns, err := openConns(ctx, dir, !s.keepSchema)
	if err != nil {
		return err
	}
	err = s.writeSummary(ctx, treeID, conns, summarize, dead...)
	if err := errors.Join(err, conns.close()); err != nil {
		return err
	}
	for _, writer := range dead {
		if writer != s.writerID { // ours stays locked until Close
			s.dropWriterFile(ctx, writer)
		}
	}
	return nil
}

func (s *Store) pooled(treeID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.entries[treeID] != nil
}

// writerDead reports that no process holds the writer's lock.
func (s *Store) writerDead(writerID string) bool {
	status, err := filelock.ProbeShared(s.writerPath(writerID))
	return err == nil && status == filelock.LockStatusDead
}

// dropWriterFile removes the lock file of a dead writer that marks nothing.
func (s *Store) dropWriterFile(ctx context.Context, writerID string) {
	var marks bool
	err := s.registry.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM tree_dirty WHERE writer_id = ?)`, writerID).Scan(&marks)
	if err == nil && !marks {
		_ = os.Remove(s.writerPath(writerID))
	}
}
