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
	"time"

	"github.com/PHPCraftdream/rush/internal/kit/fs/filelock"
	"github.com/google/uuid"
)

// Session deletion spans the tree, the shared store and the registry. The
// intent row is the decision; whoever finds one finishes it under LockDeletes.
// Lock order: delete lock, lease, tree transaction, registry.

const deleteLockWait = 10 * time.Second

// asideMark is in the name of a folder DeleteDamaged keeps: no tree any more.
const asideMark = ".damaged-"

// DeleteDamaged forgets a tree whose database is missing or damaged and moves its
// folder aside; the caller holds LockDeletes. ids are its sessions the registry
// knew. prepare runs once the tree is known to be damaged and unused, before
// anything changes; everything may be repeated after a failure or a crash.
func (s *Store) DeleteDamaged(ctx context.Context, sessionID string, prepare func(ids []string) error) (ids []string, aside string, err error) {
	if s.unavailable != nil {
		return nil, "", s.unavailable
	}
	treeID, err := s.treeKnownFor(ctx, sessionID)
	if err != nil {
		return nil, "", err
	}
	// Damage inside the file lets this process open it: our handles go first.
	if err := s.evict(ctx, treeID); err != nil {
		slog.Warn("Failed to close a damaged tree", "tree_id", treeID, "error", err)
	}
	ids, err = s.registryStrings(ctx, `SELECT session_id FROM session_index WHERE tree_id = ? UNION SELECT session_id FROM session_summaries WHERE tree_id = ?`, treeID, treeID)
	if err != nil {
		return nil, "", err
	}
	unused := func(writers []string) error {
		for _, writer := range writers {
			// Without pooled handles a mark of ours is stale.
			if writer == s.writerID && !s.pooled(treeID) || writer != s.writerID && s.writerDead(writer) {
				continue
			}
			return fmt.Errorf("tree %q has a live or unknown writer: stop the rush process that uses it", treeID)
		}
		return nil
	}
	const marks = `SELECT writer_id FROM tree_dirty WHERE tree_id = ?`
	writers, err := s.registryStrings(ctx, marks, treeID)
	if err == nil {
		err = unused(writers)
	}
	if err != nil {
		return nil, "", err
	}
	dir := s.treeDir(treeID)
	if broken, err := treeDamaged(ctx, filepath.Join(dir, treeDBName)); err != nil {
		return nil, "", err
	} else if !broken {
		return nil, "", errors.New("its tree database is readable: delete it without --damaged")
	}
	if prepare != nil {
		if err := prepare(ids); err != nil {
			return nil, "", err
		}
	}
	aside = dir + asideMark + uuid.NewString()
	switch err := os.Rename(dir, aside); {
	case errors.Is(err, fs.ErrNotExist):
		aside = "" // gone, or moved by a call that was cut short
	case err != nil:
		return nil, "", fmt.Errorf("move the damaged tree aside: %w", err)
	}
	err = s.inRegistry(ctx, func(tx *sql.Tx) error {
		writers, err := readStrings(ctx, tx, marks, treeID)
		if err == nil {
			err = unused(writers)
		}
		if err != nil {
			return err
		}
		return forgetTree(ctx, tx, treeID)
	})
	if err != nil {
		if aside != "" {
			err = errors.Join(err, os.Rename(aside, dir))
		}
		return nil, "", err
	}
	return ids, aside, nil
}

// forgetTree removes every registry row of a tree.
func forgetTree(ctx context.Context, tx *sql.Tx, treeID string) error {
	for _, table := range []string{
		"session_index", "root_index", "tree_work", "pending_deletes",
		"session_summaries", "tree_summaries", "tree_dirty", "trees",
	} {
		if _, err := tx.ExecContext(ctx, `DELETE FROM `+table+` WHERE tree_id = ?`, treeID); err != nil {
			return err
		}
	}
	return nil
}

// LockDeletes serializes deletions and folder removals across processes.
func (s *Store) LockDeletes(ctx context.Context) (func(), error) {
	if s.unavailable != nil {
		return nil, s.unavailable
	}
	ctx, cancel := context.WithTimeout(ctx, deleteLockWait)
	defer cancel()
	lock, err := filelock.AcquireFileLockContext(ctx, filepath.Join(s.dir, "delete.lock"))
	if err != nil {
		return nil, fmt.Errorf("lock session deletion: %w", err)
	}
	return func() {
		if err := lock.Release(); err != nil {
			slog.Warn("Failed to release the session deletion lock", "error", err)
		}
	}, nil
}

// HasUnfinishedDeletes reports an intent or a tree folder left behind.
func (s *Store) HasUnfinishedDeletes(ctx context.Context) (left bool, err error) {
	if !s.Reserving() || s.unavailable != nil || s.readOnly {
		return false, nil
	}
	err = s.registry.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pending_deletes) OR EXISTS(SELECT 1 FROM tree_drops)`).Scan(&left)
	return left, err
}

// AddDelete records that sessions of treeID are to be deleted.
func (s *Store) AddDelete(ctx context.Context, treeID string, sessionIDs []string) error {
	return s.addDelete(ctx, treeID, sessionIDs, false)
}

// AddGuardedDelete records a deletion a guard allowed: it must not be replayed.
func (s *Store) AddGuardedDelete(ctx context.Context, treeID string, sessionIDs []string) error {
	return s.addDelete(ctx, treeID, sessionIDs, true)
}

// An unguarded intent already recorded stays unguarded.
func (s *Store) addDelete(ctx context.Context, treeID string, sessionIDs []string, guarded bool) error {
	return s.inRegistry(ctx, func(tx *sql.Tx) error {
		for _, id := range sessionIDs {
			if _, err := tx.ExecContext(ctx, `INSERT INTO pending_deletes(session_id, tree_id, guarded) VALUES(?, ?, ?)
				ON CONFLICT(session_id) DO UPDATE SET tree_id = excluded.tree_id, guarded = MIN(guarded, excluded.guarded)`,
				id, treeID, guarded); err != nil {
				return err
			}
		}
		return nil
	})
}

// GuardedDeletes returns the sessions whose intent is guarded.
func (s *Store) GuardedDeletes(ctx context.Context) (map[string]bool, error) {
	rows, err := s.registry.QueryContext(ctx, `SELECT session_id FROM pending_deletes WHERE guarded != 0`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out[id] = true
	}
	return out, rows.Err()
}

// CancelDelete drops intents of a deletion that changed nothing.
func (s *Store) CancelDelete(ctx context.Context, sessionIDs []string) error {
	return s.inRegistry(ctx, func(tx *sql.Tx) error {
		for _, id := range sessionIDs {
			if _, err := tx.ExecContext(ctx, `DELETE FROM pending_deletes WHERE session_id = ?`, id); err != nil {
				return err
			}
		}
		return nil
	})
}

// PendingDeletes returns the recorded intents by tree.
func (s *Store) PendingDeletes(ctx context.Context) (map[string][]string, error) {
	rows, err := s.registry.QueryContext(ctx, `SELECT tree_id, session_id FROM pending_deletes ORDER BY tree_id, session_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string][]string{}
	for rows.Next() {
		var treeID, id string
		if err := rows.Scan(&treeID, &id); err != nil {
			return nil, err
		}
		out[treeID] = append(out[treeID], id)
	}
	return out, rows.Err()
}

// CommitDelete removes the registry entries of deleted sessions; with empty the
// whole tree goes and its folder is left to DropTrees, unless another session is
// indexed in it: a child is indexed before its row is written.
func (s *Store) CommitDelete(ctx context.Context, treeID string, sessionIDs []string, empty bool) error {
	return s.inRegistry(ctx, func(tx *sql.Tx) error {
		for _, id := range sessionIDs {
			if _, err := tx.ExecContext(ctx, `DELETE FROM session_index WHERE session_id = ? AND tree_id = ?`, id, treeID); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM pending_deletes WHERE session_id = ?`, id); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM session_summaries WHERE session_id = ? AND tree_id = ?`, id, treeID); err != nil {
				return err
			}
		}
		// The rest of the summary counted the deleted sessions.
		if _, err := tx.ExecContext(ctx, `DELETE FROM tree_summaries WHERE tree_id = ?`, treeID); err != nil {
			return err
		}
		var others bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM session_index WHERE tree_id = ?)`, treeID).Scan(&others); err != nil {
			return err
		}
		if !empty || others {
			return nil
		}
		if err := forgetTree(ctx, tx, treeID); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO tree_drops(tree_id) VALUES(?)`, treeID)
		return err
	})
}

// DropTrees removes the folders of deleted trees; call under LockDeletes with no
// lease on them. A folder another process holds open stays for a later call.
func (s *Store) DropTrees(ctx context.Context) error {
	ids, err := s.droppedTrees(ctx)
	if err != nil {
		return err
	}
	for _, id := range ids {
		if err := s.removeTreeDir(id); err != nil {
			slog.Warn("Tree folder is in use, it will be removed later", "tree_id", id, "error", err)
			continue
		}
		if _, err := s.registry.ExecContext(ctx, `DELETE FROM tree_drops WHERE tree_id = ?`, id); err != nil {
			return err
		}
	}
	return nil
}

// droppedTrees is read whole, so no query is open while the registry is written.
func (s *Store) droppedTrees(ctx context.Context) ([]string, error) {
	rows, err := s.registry.QueryContext(ctx, `SELECT tree_id FROM tree_drops WHERE tree_id NOT IN (SELECT tree_id FROM trees)`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// keepDir runs before a tree folder is made: it finishes, if it can, and then
// cancels a removal left for the same id.
func (s *Store) keepDir(ctx context.Context, treeID string) error {
	var one int
	err := s.registry.QueryRowContext(ctx, `SELECT 1 FROM tree_drops WHERE tree_id = ?`, treeID).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	unlock, err := s.LockDeletes(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	// Still open elsewhere: the database stays and is used again.
	if err := s.removeTreeDir(treeID); err != nil {
		slog.Warn("Reusing a tree folder that is still open", "tree_id", treeID, "error", err)
	}
	_, err = s.registry.ExecContext(ctx, `DELETE FROM tree_drops WHERE tree_id = ?`, treeID)
	return err
}

func (s *Store) removeTreeDir(treeID string) error {
	s.mu.Lock()
	err := s.closeIdleLocked(treeID)
	s.mu.Unlock()
	if err != nil {
		return err
	}
	return os.RemoveAll(s.treeDir(treeID))
}

func (s *Store) inRegistry(ctx context.Context, f func(*sql.Tx) error) error {
	tx, err := s.registry.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck
	if err := f(tx); err != nil {
		return err
	}
	return tx.Commit()
}
