// Package treestore is the router of the per-tree store layout: the registry of
// session trees, the session-to-tree index and a bounded pool of tree database
// handles. A tree's residency says whether its session data is in its own
// database or in the shared store.
package treestore

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/PHPCraftdream/rush/internal/kit/fs/filelock"
	"github.com/PHPCraftdream/rush/internal/store/db/dbconn"
	"github.com/google/uuid"
)

// DefaultMaxOpen bounds the tree databases held open at once.
const DefaultMaxOpen = 32

var (
	ErrInUse          = errors.New("tree store is in use")
	ErrUnknownSession = errors.New("session is not registered in the tree store")
	ErrClosed         = errors.New("tree store is closed")
)

// Store owns the registry connection and an LRU of tree database handles.
// Opened handles are leased until Release; a leased handle is never evicted.
// Releasing the shared database of the data directory closes everything.
type Store struct {
	dir      string
	registry *sql.DB

	mu      sync.Mutex
	maxOpen int
	entries map[string]*entry
	clock   uint64
	freed   chan struct{} // closed when a lease ends or the store closes
	closed  bool
	turn    string // last tree ReadTreesInTurn reached

	writerID   string             // names this Store in tree_dirty
	writerLock *filelock.FileLock // held from the first mark until Close
	summarizer SummaryFunc        // nil: marks are never removed
	repairTurn string             // last tree RepairSummaries reached

	unhook    func()              // drops the release hook
	onWait    func()              // test seam: Open is about to wait
	onOpen    func(treeID string) // test seam: Open returns a lease
	onOpening func(treeID string) // for tests: before a database is opened, outside mu

	// Set by OpenForLayout and OpenReadOnly; a bare New store only indexes.
	reserve     bool
	sharedRoots bool // the layout is not per_tree: new roots join no tree
	unavailable error
	readOnly    bool // OpenReadOnly: nothing is created or migrated
	keepSchema  bool // KeepSchema: writes, but migrates nothing
	owed        int  // leases a forced close left with their holders
}

// New opens <dataDir>/trees and its registry.
func New(ctx context.Context, dataDir string, maxOpen int) (*Store, error) {
	return newWritable(ctx, dataDir, maxOpen, false)
}

func newWritable(ctx context.Context, dataDir string, maxOpen int, keepSchema bool) (*Store, error) {
	if dataDir == "" {
		return nil, errors.New("empty data directory")
	}
	if maxOpen <= 0 {
		maxOpen = DefaultMaxOpen
	}
	dir := filepath.Join(dataDir, "trees")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	unlock, err := lockRebuild(ctx, dir)
	if err != nil {
		return nil, err
	}
	defer unlock()
	dropDeadWriters(dir)
	registry, err := openRegistry(ctx, dir, !keepSchema)
	if err != nil {
		return nil, err
	}
	s := &Store{dir: dir, registry: registry, maxOpen: maxOpen, entries: make(map[string]*entry), writerID: uuid.NewString(), keepSchema: keepSchema}
	s.mu.Lock()
	err = s.holdWriterLocked()
	s.mu.Unlock()
	if err != nil {
		return nil, errors.Join(err, registry.Close())
	}
	s.unhook = dbconn.OnClose(dataDir, s.forceClose)
	return s, nil
}

// treeDir hashes the id: ids are caller-supplied, and Windows forbids some
// characters and names and ignores case.
func (s *Store) treeDir(treeID string) string {
	sum := sha256.Sum256([]byte(treeID))
	return filepath.Join(s.dir, hex.EncodeToString(sum[:16]))
}

// Create makes the tree of a new root session. It is idempotent.
func (s *Store) Create(ctx context.Context, rootID string) error {
	if rootID == "" {
		return errors.New("empty root session id")
	}
	if s.unavailable != nil {
		return s.unavailable
	}
	if s.isClosed() {
		return ErrClosed
	}
	if s.readOnly {
		return errors.New("tree store is read-only")
	}
	if s.sharedRoots {
		return s.forget(ctx, rootID)
	}
	return s.register(ctx, rootID, false)
}

// ReserveTreeRoot registers a new root whose session data is in its own
// database. The caller has checked that no store holds rootID. Idempotent.
// before runs once the tree database exists and ahead of the registry entry; its
// error leaves the tree unregistered.
func (s *Store) ReserveTreeRoot(ctx context.Context, rootID string, before ...func(context.Context) error) error {
	if rootID == "" {
		return errors.New("empty root session id")
	}
	if !s.NewRootsInTrees() || s.readOnly {
		return errors.New("tree store does not take new tree roots")
	}
	return s.register(ctx, rootID, true, before...)
}

// register makes the tree of rootID; resident moves its data to the tree.
func (s *Store) register(ctx context.Context, rootID string, resident bool, before ...func(context.Context) error) error {
	if err := s.keepDir(ctx, rootID); err != nil {
		return err
	}
	// The database comes first, so a registered tree always has one.
	dir := s.treeDir(rootID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	conn, err := openTreeDB(ctx, dir, !s.keepSchema)
	if err != nil {
		return err
	}
	if err := conn.Close(); err != nil {
		return err
	}
	for _, f := range before {
		if err := f(ctx); err != nil {
			return err
		}
	}
	tx, err := s.registry.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck
	if _, err := tx.ExecContext(ctx, `INSERT INTO trees(tree_id, created_at) VALUES(?, ?) ON CONFLICT(tree_id) DO NOTHING`,
		rootID, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
		return err
	}
	if resident {
		// Sessions left from a shared tree of this id have their rows in shared.
		if _, err := tx.ExecContext(ctx, `DELETE FROM session_index WHERE tree_id = ? AND session_id != ? AND EXISTS (SELECT 1 FROM trees WHERE tree_id = ? AND residency != ?)`,
			rootID, rootID, rootID, ResidencyTree); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE trees SET residency = ? WHERE tree_id = ?`, ResidencyTree, rootID); err != nil {
			return err
		}
	}
	// A summary left from an earlier tree of this id is stale.
	if err := dropSummaries(ctx, tx, rootID); err != nil {
		return err
	}
	// The caller has just inserted the session, so an older entry is stale.
	if _, err := tx.ExecContext(ctx, `INSERT INTO session_index(session_id, tree_id) VALUES(?, ?) ON CONFLICT(session_id) DO UPDATE SET tree_id = excluded.tree_id`,
		rootID, rootID); err != nil {
		return err
	}
	return tx.Commit()
}

// AddChild indexes a new child session into the tree of its parent. A child of
// an unindexed parent stays unindexed.
func (s *Store) AddChild(ctx context.Context, sessionID, parentID string) error {
	if s.unavailable != nil {
		return s.unavailable
	}
	tx, err := s.registry.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck
	// Drop what a deleted session of the same id may have left.
	if _, err := tx.ExecContext(ctx, `DELETE FROM session_index WHERE session_id = ?`, sessionID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO session_index(session_id, tree_id) SELECT ?, tree_id FROM session_index WHERE session_id = ?`,
		sessionID, parentID); err != nil {
		return err
	}
	return tx.Commit()
}

// Resolve returns the tree of a session.
func (s *Store) Resolve(ctx context.Context, sessionID string) (string, error) {
	if s.unavailable != nil {
		return "", s.unavailable
	}
	var treeID string
	err := s.registry.QueryRowContext(ctx, `SELECT tree_id FROM session_index WHERE session_id = ?`, sessionID).Scan(&treeID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("%w: %q", ErrUnknownSession, sessionID)
	}
	return treeID, err
}
