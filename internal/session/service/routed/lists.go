package routed

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"

	coresession "github.com/PHPCraftdream/rush/internal/session/service"
	"github.com/PHPCraftdream/rush/internal/store/db"
	"github.com/PHPCraftdream/rush/internal/store/treestore"
)

// List merges shared and tree roots. With a tree that cannot be read and has no
// trusted summary it returns the rest together with a *treestore.UnreadableError.
func (s *Service) List(ctx context.Context) ([]coresession.Session, error) {
	out, err := s.store.List(ctx)
	if err != nil {
		return nil, err
	}
	trees, err := s.treeRoots(ctx, func(t store) ([]treeRoot, error) {
		sessions, err := t.List(ctx)
		roots := make([]treeRoot, len(sessions))
		for i, session := range sessions {
			roots[i] = treeRoot{session: session}
		}
		return roots, err
	})
	if err != nil && !treestore.IsUnreadable(err) {
		return nil, err
	}
	// Tree order, so equal timestamps keep their places.
	for _, id := range slices.Sorted(maps.Keys(trees)) {
		for _, root := range trees[id] {
			out = append(out, root.session)
		}
	}
	sortNewestFirst(out)
	return out, err
}

// ListAll is List plus the child sessions.
func (s *Service) ListAll(ctx context.Context) ([]coresession.Session, error) {
	shared, err := s.store.ListAll(ctx)
	if err != nil {
		return nil, err
	}
	return s.addTrees(ctx, shared, store.ListAll)
}

// GetLast picks the most recently active root anywhere. An unreadable tree
// without a trusted summary fails it: that tree may hold the newest one.
func (s *Service) GetLast(ctx context.Context) (coresession.Session, error) {
	var last treeRoot
	found := false
	consider := func(root treeRoot) {
		if !found || root.active > last.active {
			last, found = root, true
		}
	}
	newest := func(svc store) ([]treeRoot, error) {
		candidate, err := svc.GetLast(ctx)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		at, err := svc.SubtreeUpdatedAt(ctx, candidate.ID)
		if err != nil {
			return nil, err
		}
		return []treeRoot{{session: candidate, active: at}}, nil
	}
	shared, err := newest(s.store)
	if err != nil {
		return coresession.Session{}, err
	}
	for _, root := range shared {
		consider(root)
	}
	trees, err := s.treeRoots(ctx, newest)
	if err != nil {
		return coresession.Session{}, err
	}
	workspaceRoot, home := coresession.OwnershipArgs(s.store)
	for _, id := range slices.Sorted(maps.Keys(trees)) {
		for _, root := range trees[id] {
			// A summary holds every root; a tree read returned an owned one.
			if coresession.Owns(root.session.WorkspaceRoot, workspaceRoot, home) {
				consider(root)
			}
		}
	}
	if !found {
		return coresession.Session{}, sql.ErrNoRows
	}
	return last.session, nil
}

// treeRoot is a session without parent of one tree.
type treeRoot struct {
	session coresession.Session
	active  int64 // newest update of its delegation subtree
}

// treeRoots returns the roots of every tree by tree id: from the registry where
// its summary can be believed, else by running read on the tree.
func (s *Service) treeRoots(ctx context.Context, read func(store) ([]treeRoot, error)) (map[string][]treeRoot, error) {
	out := map[string][]treeRoot{}
	fromTree := func(treeID string, conns treestore.Conns) error {
		roots, err := read(coresession.OnHandles(s.store, conns.Write, conns.Read).(store))
		if err == nil {
			out[treeID] = roots
		}
		return err
	}
	trusted, open, err := s.tree.Summaries(ctx)
	if err != nil {
		// Without the registry rows every tree is read, which reports its state.
		slog.Warn("Tree summaries cannot be read", "error", err)
		// Keys in read order, which is tree order.
		n := 0
		return out, s.tree.ReadTrees(ctx, func(conns treestore.Conns) error {
			n++
			return fromTree(fmt.Sprintf("%08d", n), conns)
		})
	}
	for _, tree := range trusted {
		roots, err := decodeRoots(tree.Sessions)
		if err != nil {
			slog.Warn("Tree summary cannot be decoded", "tree_id", tree.TreeID, "error", err)
			open = append(open, tree.TreeID)
			continue
		}
		out[tree.TreeID] = roots
	}
	return out, s.settledSince(ctx, out, s.tree.ReadNamed(ctx, open, fromTree))
}

// settledSince adds to out the trees err names whose summary can be believed by
// now: another writer's mark stands while its own failed open is in progress.
func (s *Service) settledSince(ctx context.Context, out map[string][]treeRoot, err error) error {
	var unreadable *treestore.UnreadableError
	if !errors.As(err, &unreadable) || len(unreadable.Sessions) == 0 {
		return err
	}
	trusted, _, readErr := s.tree.Summaries(ctx)
	if readErr != nil {
		return err
	}
	left := slices.Clone(unreadable.Sessions)
	for _, tree := range trusted {
		i := slices.Index(left, tree.TreeID)
		if i < 0 {
			continue
		}
		if roots, err := decodeRoots(tree.Sessions); err == nil {
			out[tree.TreeID] = roots
			left = slices.Delete(left, i, i+1)
		}
	}
	if len(left) == 0 {
		return nil
	}
	return &treestore.UnreadableError{Sessions: left, Err: unreadable.Err}
}

func decodeRoots(summaries []treestore.SessionSummary) ([]treeRoot, error) {
	roots := make([]treeRoot, len(summaries))
	for i, summary := range summaries {
		if err := json.Unmarshal(summary.Row, &roots[i].session); err != nil {
			return nil, fmt.Errorf("decode session %q: %w", summary.SessionID, err)
		}
		roots[i].active = summary.ActiveAt
	}
	return roots, nil
}

func sortNewestFirst(sessions []coresession.Session) {
	slices.SortStableFunc(sessions, func(a, b coresession.Session) int { return cmp.Compare(b.UpdatedAt, a.UpdatedAt) })
}

func (s *Service) eachTree(ctx context.Context, f func(store) error) error {
	return s.tree.ReadTrees(ctx, func(conns treestore.Conns) error {
		return f(coresession.OnHandles(s.store, conns.Write, conns.Read).(store))
	})
}

func (s *Service) addTrees(ctx context.Context, out []coresession.Session, list func(store, context.Context) ([]coresession.Session, error)) ([]coresession.Session, error) {
	err := s.eachTree(ctx, func(t store) error {
		part, err := list(t, ctx)
		out = append(out, part...)
		return err
	})
	if err != nil && !treestore.IsUnreadable(err) {
		return nil, err
	}
	sortNewestFirst(out)
	return out, err
}

// summarize builds the registry rows of one tree for the tree store.
func (s *Service) summarize(ctx context.Context, conns treestore.Conns) ([]treestore.SessionSummary, error) {
	t := coresession.OnHandles(s.store, conns.Write, conns.Read).(store)
	roots, err := t.List(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]treestore.SessionSummary, 0, len(roots))
	for _, root := range roots {
		active, err := t.SubtreeUpdatedAt(ctx, root.ID)
		if err != nil {
			return nil, err
		}
		spent, err := t.SubtreeSpent(ctx, root.ID)
		if err != nil {
			return nil, err
		}
		row, err := json.Marshal(root)
		if err != nil {
			return nil, fmt.Errorf("encode session %q: %w", root.ID, err)
		}
		out = append(out, treestore.SessionSummary{
			SessionID: root.ID, WorkspaceRoot: root.WorkspaceRoot,
			UpdatedAt: root.UpdatedAt, ActiveAt: active, Spent: spent, Row: row,
		})
	}
	return out, nil
}

// factWork is the work the activity, question, wake and batch facts can read.
const factWork = treestore.HasDriver | treestore.HasDebt | treestore.HasLiveBatch | treestore.HasQuestion | treestore.HasWake

// CalmSession returns a tree session without parent from the registry, if its
// summary can be believed and holds no factWork: those facts of it are empty.
func CalmSession(ctx context.Context, tree *treestore.Store, id string) (coresession.Session, bool) {
	if known, ok := ctx.Value(calmKey{}).(map[string]*coresession.Session); ok {
		if session, asked := known[id]; asked {
			if session == nil {
				return coresession.Session{}, false
			}
			return *session, true
		}
	}
	summary, ok := tree.SummaryOf(ctx, id)
	if !ok {
		return coresession.Session{}, false
	}
	session := calmOf(summary)
	if session == nil {
		return coresession.Session{}, false
	}
	return *session, true
}

func calmOf(summary treestore.SessionSummary) *coresession.Session {
	if summary.Work&factWork != 0 {
		return nil
	}
	roots, err := decodeRoots([]treestore.SessionSummary{summary})
	if err != nil {
		slog.Warn("Tree summary cannot be decoded", "session_id", summary.SessionID, "error", err)
		return nil
	}
	return &roots[0].session
}

type calmKey struct{}

// Polling prepares one read of the facts of ids: with its context their summaries
// and whereabouts are read from the registry once, not at every step, and their
// trees are looked at, not used. sessions is a Service.
func Polling(ctx context.Context, sessions any, ids []string) context.Context {
	ctx = treestore.Observing(ctx)
	tree := treesOf(sessions)
	if tree == nil || tree.Unavailable() != nil {
		return ctx
	}
	summaries, err := tree.SummariesOf(ctx, ids)
	if err != nil {
		return ctx
	}
	calm := make(map[string]*coresession.Session, len(ids))
	for _, id := range ids {
		calm[id] = nil
		if summary, ok := summaries[id]; ok {
			calm[id] = calmOf(summary)
		}
	}
	return tree.WithShared(context.WithValue(ctx, calmKey{}, calm), ids)
}

// ReadableSessions returns the ids whose facts have to be read: not the calm
// tree sessions (CalmSession), nor those whose database cannot be read, which
// it names; sessions is a Service.
func ReadableSessions(ctx context.Context, sessions any, ids []string) ([]string, map[string]bool) {
	tree := treesOf(sessions)
	if tree == nil || tree.Unavailable() != nil {
		return ids, nil
	}
	readable := make([]string, 0, len(ids))
	broken := map[string]bool{}
	for _, id := range ids {
		if _, calm := CalmSession(ctx, tree, id); calm {
			continue
		}
		if err := readSession(ctx, tree, id); err != nil {
			slog.Warn("Tree session cannot be read", "session_id", id, "error", err)
			broken[id] = true
			continue
		}
		readable = append(readable, id)
	}
	return readable, broken
}

// Separately is read(ids). If that fails it reads every id on its own and names
// those that fail: one damaged tree must not spoil the answer for the others.
func Separately[T any](ctx context.Context, ids []string, read func(context.Context, []string) (map[string]T, error)) (map[string]T, map[string]bool) {
	all, err := read(ctx, ids)
	if err == nil {
		return all, nil
	}
	out, failed := map[string]T{}, map[string]bool{}
	for _, id := range ids {
		if len(ids) > 1 && ctx.Err() == nil {
			one, oneErr := read(ctx, []string{id})
			if oneErr == nil {
				maps.Copy(out, one)
				continue
			}
			err = oneErr
		}
		failed[id] = true
	}
	slog.Warn("Session facts cannot be read", "sessions", len(failed), "error", err)
	return out, failed
}

// readSession queries the tree of a tree session: opening alone may read nothing.
func readSession(ctx context.Context, tree *treestore.Store, id string) error {
	// The zero shared handles come back for a shared session.
	conns, release, err := tree.Route(ctx, id, treestore.Conns{})
	if err != nil {
		return err
	}
	defer release()
	if conns.Read == nil {
		return nil
	}
	var found bool
	return conns.Read.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sessions WHERE id = ?)`, id).Scan(&found)
}

// SessionEndReasonRows reads ended_reason of ids from the databases holding
// them, or from the summary of a calm one; sessions is a Service.
func SessionEndReasonRows(ctx context.Context, sessions any, shared *db.Queries, ids []string) ([]db.ListSessionEndReasonsForIDsRow, error) {
	rows, err := shared.ListSessionEndReasonsForIDs(ctx, ids)
	if err != nil || treesOf(sessions) == nil {
		return rows, err
	}
	for _, id := range ids {
		if session, calm := CalmSession(ctx, treesOf(sessions), id); calm {
			rows = append(rows, db.ListSessionEndReasonsForIDsRow{ID: id, EndedReason: session.EndedReason})
			continue
		}
		// A nil fallback leaves q nil for a shared session, already read above.
		q, release, err := BatchQueries(ctx, sessions, id, nil)
		if err != nil {
			return nil, err
		}
		if q != nil {
			var part []db.ListSessionEndReasonsForIDsRow
			part, err = q.ListSessionEndReasonsForIDs(ctx, []string{id})
			rows = append(rows, part...)
		}
		release()
		if err != nil {
			return nil, err
		}
	}
	return rows, nil
}
