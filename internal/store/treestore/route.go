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
		if err := s.Release(treeID); err != nil {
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
	treeID, residency, err := s.locate(ctx, sessionID)
	if errors.Is(err, ErrUnknownSession) || err == nil && residency != ResidencyTree {
		return "", nil
	}
	return treeID, err
}
