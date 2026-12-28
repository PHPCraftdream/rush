package treestore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"time"
)

// UnreadableError reports tree sessions missing from a cross-tree read.
type UnreadableError struct {
	Sessions []string // empty when the registry itself cannot be used
	Err      error
}

func (e *UnreadableError) Error() string {
	if len(e.Sessions) == 0 {
		return fmt.Sprintf("tree sessions cannot be listed: %v", e.Err)
	}
	return fmt.Sprintf("tree session(s) %s cannot be read: %v", strings.Join(e.Sessions, ", "), e.Err)
}

func (e *UnreadableError) Unwrap() error { return e.Err }

// IsUnreadable reports that a result lacks only the trees named by err.
func IsUnreadable(err error) bool {
	var unreadable *UnreadableError
	return errors.As(err, &unreadable)
}

// ReadTrees calls read for every tree holding session data, one lease at a
// time. It reads past a tree that fails and reports it in an *UnreadableError.
// With only, it skips a tree whose trusted summary has none of those bits.
func (s *Store) ReadTrees(ctx context.Context, read func(Conns) error, only ...WorkBits) error {
	_, err := s.ReadTreesAfter(ctx, "", read, only...)
	return err
}

// ReadTreesAfter is ReadTrees starting past the tree after and wrapping around,
// so callers with a deadline reach every tree over several calls. next is the
// last tree visited, or after if none was.
func (s *Store) ReadTreesAfter(ctx context.Context, after string, read func(Conns) error, only ...WorkBits) (next string, err error) {
	return s.walk(ctx, after, 0, read, only)
}

// walk is ReadTreesAfter over the trees registered before the Unix time
// createdBefore; 0 means all.
func (s *Store) walk(ctx context.Context, after string, createdBefore int64, read func(Conns) error, only []WorkBits) (next string, err error) {
	if !s.Reserving() {
		return after, nil
	}
	if s.unavailable != nil {
		return after, &UnreadableError{Err: s.unavailable}
	}
	mask := maskOf(only)
	roots, err := s.workRoots(ctx, mask)
	if err != nil {
		return after, &UnreadableError{Err: err}
	}
	if createdBefore != 0 {
		old, err := s.registryStrings(ctx, `SELECT tree_id FROM trees WHERE created_at < ? ORDER BY tree_id`,
			time.Unix(createdBefore, 0).UTC().Format(time.RFC3339Nano))
		if err != nil {
			return after, &UnreadableError{Err: err}
		}
		roots = slices.DeleteFunc(roots, func(id string) bool {
			_, found := slices.BinarySearch(old, id)
			return !found
		})
	}
	start, found := slices.BinarySearch(roots, after)
	if found {
		start++
	}
	next = after
	var failed []string
	var errs []error
	for i := range roots {
		if err := ctx.Err(); err != nil {
			return next, err
		}
		id := roots[(start+i)%len(roots)]
		if mask != 0 && s.idleElsewhere(ctx, id, mask) {
			next = id
			continue
		}
		err := s.readTree(ctx, id, read)
		next = id
		if err != nil {
			if ctx.Err() != nil {
				return next, ctx.Err()
			}
			failed, errs = append(failed, id), append(errs, err)
		}
	}
	if len(failed) == 0 {
		return next, nil
	}
	return next, &UnreadableError{Sessions: failed, Err: errors.Join(errs...)}
}

// ReadNamed is ReadTrees over the given trees only.
func (s *Store) ReadNamed(ctx context.Context, treeIDs []string, read func(string, Conns) error) error {
	var failed []string
	var errs []error
	for _, id := range treeIDs {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := s.readTree(ctx, id, func(conns Conns) error { return read(id, conns) }); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			failed, errs = append(failed, id), append(errs, err)
		}
	}
	if len(failed) == 0 {
		return nil
	}
	return &UnreadableError{Sessions: failed, Err: errors.Join(errs...)}
}

type lookupsKey struct{}

// CountLookups makes the registry reads by session id done with ctx add to n: a
// seam for tests of their number.
func CountLookups(ctx context.Context, n *atomic.Int64) context.Context {
	return context.WithValue(ctx, lookupsKey{}, n)
}

func countLookup(ctx context.Context) {
	if n, ok := ctx.Value(lookupsKey{}).(*atomic.Int64); ok {
		n.Add(1)
	}
}

// inList is "?,?" and the arguments for ids, after first.
func inList(ids []string, first ...any) (string, []any) {
	for _, id := range ids {
		first = append(first, id)
	}
	return strings.TrimSuffix(strings.Repeat("?,", len(ids)), ","), first
}

type sharedKey struct{}

// WithShared reads once where the data of ids lives: with the returned context
// Route finds those in the shared store without another registry read.
func (s *Store) WithShared(ctx context.Context, ids []string) context.Context {
	if !s.Reserving() || s.unavailable != nil || len(ids) == 0 {
		return ctx
	}
	countLookup(ctx)
	marks, args := inList(ids, ResidencyTree)
	resident, err := s.registryStrings(ctx, `SELECT i.session_id FROM session_index i JOIN trees t ON t.tree_id = i.tree_id
		WHERE t.residency = ? AND i.session_id IN (`+marks+`)`, args...)
	if err != nil {
		return ctx // each Route reads for itself and reports it
	}
	shared := make(map[string]bool, len(ids))
	for _, id := range ids {
		shared[id] = true
	}
	for _, id := range resident {
		delete(shared, id)
	}
	return context.WithValue(ctx, sharedKey{}, shared)
}

func knownShared(ctx context.Context, id string) bool {
	shared, _ := ctx.Value(sharedKey{}).(map[string]bool)
	return shared[id]
}

// SummariesOf is SummaryOf for many sessions in one query; those without a
// summary that can be believed are left out.
func (s *Store) SummariesOf(ctx context.Context, ids []string) (map[string]SessionSummary, error) {
	if !s.Reserving() || s.unavailable != nil || len(ids) == 0 {
		return nil, nil
	}
	countLookup(ctx)
	marks, args := inList(ids, summaryFormat, ResidencyTree)
	rows, err := s.registry.QueryContext(ctx, `SELECT r.session_id, r.workspace_root, r.updated_at, r.active_at, r.spent, r."row", m.work
		FROM session_summaries r
		JOIN tree_summaries m ON m.tree_id = r.tree_id AND m.format = ?
		JOIN trees t ON t.tree_id = r.tree_id AND t.residency = ?
		WHERE r.session_id IN (`+marks+`) AND NOT EXISTS(SELECT 1 FROM tree_dirty d WHERE d.tree_id = r.tree_id)`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]SessionSummary, len(ids))
	for rows.Next() {
		var row SessionSummary
		if err := rows.Scan(&row.SessionID, &row.WorkspaceRoot, &row.UpdatedAt, &row.ActiveAt, &row.Spent, &row.Row, &row.Work); err != nil {
			return nil, err
		}
		out[row.SessionID] = row
	}
	return out, rows.Err()
}

// SummaryOf returns the summary of a session without parent, with the work of
// its tree, if it has one that can be believed.
func (s *Store) SummaryOf(ctx context.Context, sessionID string) (SessionSummary, bool) {
	// Any error, a registry without the tables included, means "read the tree".
	rows, err := s.SummariesOf(ctx, []string{sessionID})
	row, ok := rows[sessionID]
	return row, err == nil && ok
}

// ReadTreesInTurn is ReadTreesAfter continuing where the previous call of this
// Store stopped, over the trees registered before the Unix time createdBefore.
func (s *Store) ReadTreesInTurn(ctx context.Context, createdBefore int64, read func(Conns) error, only ...WorkBits) error {
	s.mu.Lock()
	after := s.turn
	s.mu.Unlock()
	next, err := s.walk(ctx, after, createdBefore, read, only)
	s.mu.Lock()
	s.turn = next
	s.mu.Unlock()
	return err
}

func (s *Store) readTree(ctx context.Context, treeID string, read func(Conns) error) error {
	conns, err := s.Open(ctx, treeID)
	if err != nil {
		return err
	}
	return errors.Join(read(conns), s.release(treeID, false))
}

// treeRoots returns the roots whose session data is in their tree database.
func (s *Store) treeRoots(ctx context.Context) ([]string, error) {
	rows, err := s.registry.QueryContext(ctx, `SELECT tree_id FROM trees WHERE residency = ? ORDER BY tree_id`, ResidencyTree)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var roots []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		roots = append(roots, id)
	}
	return roots, rows.Err()
}

func maskOf(only []WorkBits) (mask WorkBits) {
	for _, bits := range only {
		mask |= bits
	}
	return mask
}

// idleElsewhere reports that a tree another writer marks holds none of the mask
// work. It reads past the pool: Open would mark the tree too, and two live
// processes whose walks answer each other's marks never let it settle.
func (s *Store) idleElsewhere(ctx context.Context, treeID string, mask WorkBits) bool {
	if s.readOnly || s.pooled(treeID) {
		return false
	}
	var marked bool
	if err := s.registry.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM tree_dirty WHERE tree_id = ? AND writer_id != ?)`,
		treeID, s.writerID).Scan(&marked); err != nil || !marked {
		return false
	}
	// Any failure is left to Open, which reports it.
	conn, err := openReadOnlyDB(ctx, filepath.Join(s.treeDir(treeID), treeDBName))
	if err != nil {
		return false
	}
	bits, err := readWorkBits(ctx, conn)
	return errors.Join(err, conn.Close()) == nil && bits&mask == 0
}

// workRoots are the trees that may hold work of mask: all of treeRoots but
// those whose trusted summary has none of the bits.
func (s *Store) workRoots(ctx context.Context, mask WorkBits) ([]string, error) {
	if mask == 0 {
		return s.treeRoots(ctx)
	}
	if ok, err := s.hasSummaryTables(ctx); err != nil || !ok {
		if err != nil {
			return nil, err
		}
		return s.treeRoots(ctx)
	}
	// One statement, so marks and bits belong to the same moment.
	return s.registryStrings(ctx, `SELECT tree_id FROM trees t WHERE residency = ? AND (
		EXISTS(SELECT 1 FROM tree_dirty d WHERE d.tree_id = t.tree_id)
		OR NOT EXISTS(SELECT 1 FROM tree_summaries m WHERE m.tree_id = t.tree_id AND m.format = ? AND m.work & ? = 0))
		ORDER BY tree_id`, ResidencyTree, summaryFormat, int64(mask))
}

// hasSummaryTables is false only for an observer of an older registry, which it
// does not migrate.
func (s *Store) hasSummaryTables(ctx context.Context) (bool, error) {
	if !s.readOnly {
		return true, nil
	}
	var tables int
	err := s.registry.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'table'
		AND name IN ('tree_summaries', 'session_summaries', 'tree_dirty')`).Scan(&tables)
	return tables == 3, err
}

// HasTrees reports, from the registry alone, a tree holding session data.
func (s *Store) HasTrees(ctx context.Context) (bool, error) {
	if !s.Reserving() {
		return false, nil
	}
	if s.unavailable != nil {
		return false, s.unavailable
	}
	roots, err := s.treeRoots(ctx)
	return len(roots) > 0, err
}

// SessionSummary is the registry copy of a session without parent.
type SessionSummary struct {
	SessionID     string
	WorkspaceRoot string
	UpdatedAt     int64
	ActiveAt      int64    // newest update of the delegation subtree
	Spent         float64  // own cost summed over that subtree
	Row           []byte   // the session, encoded by the SummaryFunc
	Work          WorkBits // of the whole tree; set by SummaryOf
}

// TreeSummary is a summary that can be believed: no writer marks the tree.
type TreeSummary struct {
	TreeID   string
	Work     WorkBits
	Sessions []SessionSummary
}

// Summaries returns the trusted summaries of the resident trees and the trees
// that have to be opened instead.
func (s *Store) Summaries(ctx context.Context) (trusted []TreeSummary, open []string, err error) {
	if !s.Reserving() {
		return nil, nil, nil
	}
	if s.unavailable != nil {
		return nil, nil, s.unavailable
	}
	if ok, err := s.hasSummaryTables(ctx); err != nil {
		return nil, nil, err
	} else if !ok {
		open, err = s.treeRoots(ctx)
		return nil, open, err
	}
	// One statement, so marks and rows belong to the same moment.
	rows, err := s.registry.QueryContext(ctx, `SELECT t.tree_id, m.work,
			EXISTS(SELECT 1 FROM tree_dirty d WHERE d.tree_id = t.tree_id),
			r.session_id, r.workspace_root, r.updated_at, r.active_at, r.spent, r."row"
		FROM trees t
		LEFT JOIN tree_summaries m ON m.tree_id = t.tree_id AND m.format = ?
		LEFT JOIN session_summaries r ON r.tree_id = m.tree_id
		WHERE t.residency = ? ORDER BY t.tree_id, r.session_id`, summaryFormat, ResidencyTree)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	last := ""
	for rows.Next() {
		var treeID string
		var work, updated, active sql.NullInt64
		var dirty bool
		var id, workspace sql.NullString
		var spent sql.NullFloat64
		var row []byte
		if err := rows.Scan(&treeID, &work, &dirty, &id, &workspace, &updated, &active, &spent, &row); err != nil {
			return nil, nil, err
		}
		first := treeID != last
		last = treeID
		if dirty || !work.Valid {
			if first {
				open = append(open, treeID)
			}
			continue
		}
		if first {
			trusted = append(trusted, TreeSummary{TreeID: treeID, Work: WorkBits(work.Int64)})
		}
		if id.Valid {
			tree := &trusted[len(trusted)-1]
			tree.Sessions = append(tree.Sessions, SessionSummary{
				SessionID: id.String, WorkspaceRoot: workspace.String,
				UpdatedAt: updated.Int64, ActiveAt: active.Int64, Spent: spent.Float64, Row: row,
			})
		}
	}
	return trusted, open, rows.Err()
}
