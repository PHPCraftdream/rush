package treestore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"sync"
)

// ResidencyTree marks a tree whose session data is in its own database.
const ResidencyTree = "tree"

// ErrNotRouted refuses a write that cannot yet reach a tree database: in the
// shared store it would change nothing and report success.
var ErrNotRouted = errors.New("session data is in its tree database and this write is not supported yet")

// RouteRead is Route for a read: with a registry that cannot be used it stays
// on shared, where an absent row is simply not found.
func (s *Store) RouteRead(ctx context.Context, sessionID string, shared Conns) (Conns, func(), error) {
	if s.Reserving() && s.unavailable != nil {
		return shared, func() {}, nil
	}
	return s.Route(ctx, sessionID, shared)
}

// RefuseResident returns ErrNotRouted if a session's data is in its tree
// database. It never touches shared, so it is safe inside a shared transaction;
// a registry that cannot be used refuses nothing.
func (s *Store) RefuseResident(ctx context.Context, sessionIDs ...string) error {
	if !s.Reserving() || s.unavailable != nil {
		return nil
	}
	for _, id := range sessionIDs {
		resident, err := s.TreeResident(ctx, id)
		if err != nil {
			return err
		}
		if resident {
			return fmt.Errorf("session %q: %w", id, ErrNotRouted)
		}
	}
	return nil
}

// RefuseTree is RefuseResident for a write outside a transaction: with a
// registry that cannot be used, only a session found in shared passes.
func (s *Store) RefuseTree(ctx context.Context, shared Conns, sessionIDs ...string) error {
	if !s.Reserving() || s.unavailable == nil {
		return s.RefuseResident(ctx, sessionIDs...)
	}
	for _, id := range sessionIDs {
		if id == "" {
			continue
		}
		_, release, err := s.Route(ctx, id, shared)
		if err != nil {
			return err
		}
		release()
	}
	return nil
}

type observing struct{}

// Observing marks the leases Route and Lease take with ctx as looks, not use:
// polling a tree does not keep it from settling.
func Observing(ctx context.Context) context.Context {
	return context.WithValue(ctx, observing{}, true)
}

func isUse(ctx context.Context) bool { return ctx.Value(observing{}) == nil }

// Route returns the handles holding a session's data: shared, or a lease on its
// tree database. Call release once done and keep no handle after it. With a
// registry that cannot be used, only a session found in shared is served.
func (s *Store) Route(ctx context.Context, sessionID string, shared Conns) (Conns, func(), error) {
	if !s.Reserving() {
		return shared, func() {}, nil
	}
	if s.unavailable != nil {
		var one int
		err := shared.Read.QueryRowContext(ctx, `SELECT 1 FROM sessions WHERE id = ?`, sessionID).Scan(&one)
		switch {
		case err == nil:
			return shared, func() {}, nil
		case errors.Is(err, sql.ErrNoRows):
			return Conns{}, nil, fmt.Errorf("session %q may be in a tree: %w", sessionID, s.unavailable)
		}
		return Conns{}, nil, fmt.Errorf("look up session %q: %w", sessionID, err)
	}
	treeID, err := s.residentTree(ctx, sessionID)
	if err != nil {
		return Conns{}, nil, err
	}
	if treeID == "" {
		return shared, func() {}, nil
	}
	conns, err := s.Open(ctx, treeID)
	if err != nil {
		return Conns{}, nil, err
	}
	release := sync.OnceFunc(func() {
		if err := s.release(treeID, isUse(ctx)); err != nil {
			slog.Warn("Failed to release a tree database", "session_id", sessionID, "error", err)
		}
	})
	return conns, release, nil
}

// TreeResident reports whether a session's data is in its tree database.
func (s *Store) TreeResident(ctx context.Context, sessionID string) (bool, error) {
	if !s.Reserving() {
		return false, nil
	}
	treeID, err := s.residentTree(ctx, sessionID)
	return treeID != "", err
}

// residentTree returns the tree holding the session's data, or "" for shared.
func (s *Store) residentTree(ctx context.Context, sessionID string) (string, error) {
	if knownShared(ctx, sessionID) {
		return "", nil
	}
	treeID, residency, err := s.locate(ctx, sessionID)
	if errors.Is(err, ErrUnknownSession) || err == nil && residency != ResidencyTree {
		return "", nil
	}
	return treeID, err
}

// AddRoot records the tree of a batch root; call it before writing its rows.
func (s *Store) AddRoot(ctx context.Context, rootID, treeID string) error {
	_, err := s.registry.ExecContext(ctx, `INSERT INTO root_index(root_id, tree_id) VALUES(?, ?) ON CONFLICT(root_id) DO UPDATE SET tree_id = excluded.tree_id`,
		rootID, treeID)
	return err
}

// DropRoot forgets the tree of a root whose rows were deleted.
func (s *Store) DropRoot(ctx context.Context, rootID string) error {
	_, err := s.registry.ExecContext(ctx, `DELETE FROM root_index WHERE root_id = ?`, rootID)
	return err
}

// RootTree returns the tree of a batch root, or "" for the shared store.
func (s *Store) RootTree(ctx context.Context, rootID string) (string, error) {
	if !s.Reserving() || s.unavailable != nil {
		return "", nil
	}
	var treeID string
	err := s.registry.QueryRowContext(ctx, `SELECT tree_id FROM root_index WHERE root_id = ?`, rootID).Scan(&treeID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return treeID, err
}

// ResidentTree returns the tree holding a session's data, or "" for shared.
func (s *Store) ResidentTree(ctx context.Context, sessionID string) (string, error) {
	if !s.Reserving() || s.unavailable != nil {
		return "", nil
	}
	return s.residentTree(ctx, sessionID)
}

// Lease is Open together with its release.
func (s *Store) Lease(ctx context.Context, treeID string) (Conns, func(), error) {
	conns, err := s.Open(ctx, treeID)
	if err != nil {
		return Conns{}, nil, err
	}
	return conns, sync.OnceFunc(func() {
		if err := s.release(treeID, isUse(ctx)); err != nil {
			slog.Warn("Failed to release a tree database", "tree_id", treeID, "error", err)
		}
	}), nil
}
