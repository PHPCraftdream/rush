package treestore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
)

const registryName = "tree_registry.db"

// ErrRegistryMissing marks a registry absent while per-tree folders remain.
var ErrRegistryMissing = errors.New("tree registry is missing but tree folders exist")

// ResidencyShared marks a tree whose session data is in the shared store.
const ResidencyShared = "shared"

// OpenForLayout returns the router of the data directory, nil when every session
// is in the shared store. An existing registry is opened whatever the layout
// says; only per_tree creates one and puts new roots in trees. A registry that
// cannot be opened, or is missing while tree folders exist, is reported by
// Unavailable instead of being ignored.
func OpenForLayout(ctx context.Context, dataDir, layout string, opts ...Option) *Store {
	return openForLayout(ctx, dataDir, layout, slices.Contains(opts, KeepSchema))
}

// Option narrows OpenForLayout.
type Option int

// KeepSchema is for a process that may not migrate the shared store of the data
// directory: it migrates no registry and no tree, and makes none, since a tree of
// its own schema would be closed to the installed build.
const KeepSchema Option = 1

func openForLayout(ctx context.Context, dataDir, layout string, keepSchema bool) *Store {
	perTree := layout == "per_tree" && !keepSchema
	if dataDir == "" {
		return nil
	}
	dir := filepath.Join(dataDir, "trees")
	path := filepath.Join(dir, registryName)
	// Folders first: the registry is created before any tree folder.
	orphans := hasTreeDirs(dir)
	if !fileMayExist(path) {
		// Where the data is depends on the folders, not on this process's layout.
		if orphans {
			s := unavailableStore(dir, fmt.Errorf("%w: %s", ErrRegistryMissing, path))
			s.keepSchema = keepSchema
			return s
		}
		if !perTree {
			return nil
		}
	}
	s, err := newWritable(ctx, dataDir, DefaultMaxOpen, keepSchema)
	if err == nil {
		s.reserve, s.sharedRoots = true, !perTree
		return s
	}
	if !fileMayExist(path) {
		slog.Warn("Per-tree registry is unavailable, sessions stay unindexed", "error", err)
		return nil
	}
	s = unavailableStore(dir, fmt.Errorf("tree registry %s cannot be opened: %w", path, err))
	s.keepSchema = keepSchema
	return s
}

// unavailableStore stands for a registry that must exist and cannot be used.
func unavailableStore(dir string, cause error) *Store {
	slog.Warn("Tree registry is unavailable", "error", cause)
	if errors.Is(cause, ErrRegistryMissing) || damaged(cause) {
		cause = fmt.Errorf("%w; run `rush sessions reindex` to rebuild it", cause)
	}
	return &Store{dir: dir, entries: make(map[string]*entry), reserve: true, unavailable: cause}
}

// hasTreeDirs reports whether dir holds a tree database.
func hasTreeDirs(dir string) bool {
	// A missing or non-directory dir holds none.
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if e.IsDir() && !strings.Contains(e.Name(), asideMark) && fileMayExist(filepath.Join(dir, e.Name(), treeDBName)) {
			return true
		}
	}
	return false
}

func fileMayExist(path string) bool {
	_, err := os.Stat(path)
	return err == nil || !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR)
}

// Reserving reports that sessions are indexed before their row is inserted.
func (s *Store) Reserving() bool { return s != nil && s.reserve }

// NewRootsInTrees reports that a new root session's data goes to its own tree.
func (s *Store) NewRootsInTrees() bool {
	return s.Reserving() && !s.sharedRoots && s.unavailable == nil
}

// Unavailable is why the registry cannot be used, or nil.
func (s *Store) Unavailable() error { return s.unavailable }

// RegistrySessionIDs are the sessions the registry knows, by index or summary.
func (s *Store) RegistrySessionIDs(ctx context.Context) ([]string, error) {
	if s.unavailable != nil {
		return nil, s.unavailable
	}
	return s.registryStrings(ctx, `SELECT session_id FROM session_index UNION SELECT session_id FROM session_summaries ORDER BY session_id`)
}

// Residency returns where the data of a session's tree lives.
func (s *Store) Residency(ctx context.Context, sessionID string) (string, error) {
	_, residency, err := s.locate(ctx, sessionID)
	return residency, err
}

func (s *Store) locate(ctx context.Context, sessionID string) (treeID, residency string, err error) {
	if s.unavailable != nil {
		return "", "", s.unavailable
	}
	countLookup(ctx)
	err = s.registry.QueryRowContext(ctx, `SELECT t.tree_id, t.residency FROM session_index i JOIN trees t ON t.tree_id = i.tree_id WHERE i.session_id = ?`,
		sessionID).Scan(&treeID, &residency)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", fmt.Errorf("%w: %q", ErrUnknownSession, sessionID)
	}
	return treeID, residency, err
}

// forget drops what a deleted session of the same id may have left.
func (s *Store) forget(ctx context.Context, sessionID string) error {
	_, err := s.registry.ExecContext(ctx, `DELETE FROM session_index WHERE session_id = ?`, sessionID)
	return err
}
