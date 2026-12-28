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
	"strconv"
	"strings"
	"time"

	"github.com/PHPCraftdream/rush/internal/kit/fs/filelock"
	"github.com/google/uuid"
)

// rebuildLockWait bounds how long a starting process waits for a rebuild.
const rebuildLockWait = 30 * time.Second

// lockRebuild keeps the registry from being opened for writing while it is
// rebuilt.
func lockRebuild(ctx context.Context, dir string) (func(), error) {
	ctx, cancel := context.WithTimeout(ctx, rebuildLockWait)
	defer cancel()
	lock, err := filelock.AcquireFileLockContext(ctx, filepath.Join(dir, "reindex.lock"))
	if err != nil {
		return nil, fmt.Errorf("lock tree registry: %w", err)
	}
	return func() {
		if err := lock.Release(); err != nil {
			slog.Warn("Failed to release the tree registry lock", "error", err)
		}
	}, nil
}

func writerFiles(dir string) ([]string, error) {
	return filepath.Glob(filepath.Join(dir, "writer-*.lock"))
}

// dropDeadWriters removes the lock files killed processes left: a missing file
// means a dead writer too. The caller holds lockRebuild, as every new writer does.
func dropDeadWriters(dir string) {
	files, _ := writerFiles(dir)
	for _, file := range files {
		if status, err := filelock.ProbeShared(file); err == nil && status == filelock.LockStatusDead {
			_ = os.Remove(file)
		}
	}
}

// rebuildRegistry returns a Store on a new empty registry in place of one that is
// missing or damaged; the damaged files are kept under another name. The caller
// closes the Store, then calls the returned unlock.
func (s *Store) rebuildRegistry(ctx context.Context, summarize SummaryFunc) (_ *Store, _ func(), err error) {
	if s.keepSchema {
		return nil, nil, fmt.Errorf("a development build does not rebuild a shared tree registry: %w", s.unavailable)
	}
	missing := errors.Is(s.unavailable, ErrRegistryMissing)
	if !missing && !damaged(s.unavailable) {
		return nil, nil, s.unavailable
	}
	unlock, err := lockRebuild(ctx, s.dir)
	if err != nil {
		return nil, nil, err
	}
	defer func() {
		if err != nil {
			unlock()
		}
	}()
	writers, err := writerFiles(s.dir)
	if err != nil {
		return nil, nil, err
	}
	for _, file := range writers {
		if status, err := filelock.ProbeShared(file); err != nil || status != filelock.LockStatusDead {
			return nil, nil, fmt.Errorf("the tree registry cannot be rebuilt while a rush process uses it: writer lock %q is live or unknown", filepath.Base(file))
		}
	}
	// Another reindex may have finished before this one got the lock.
	path := filepath.Join(s.dir, registryName)
	if missing == fileMayExist(path) {
		return nil, nil, errors.New("the tree registry changed meanwhile, run the command again")
	}
	if !missing {
		if err := checkRegistry(ctx, path); err == nil {
			return nil, nil, errors.New("the tree registry changed meanwhile, run the command again")
		} else if !damaged(err) {
			return nil, nil, err
		}
	}
	if err := setRegistryAside(path); err != nil {
		return nil, nil, err
	}
	registry, err := openRegistry(ctx, s.dir, true)
	if err != nil {
		return nil, nil, err
	}
	fresh := &Store{
		dir: s.dir, registry: registry, maxOpen: DefaultMaxOpen, entries: make(map[string]*entry),
		reserve: true, writerID: uuid.NewString(), summarizer: summarize,
	}
	fresh.mu.Lock()
	err = fresh.holdWriterLocked()
	fresh.mu.Unlock()
	if err != nil {
		return nil, nil, errors.Join(err, registry.Close())
	}
	return fresh, unlock, nil
}

var errDamaged = errors.New("tree registry fails its integrity check")

// damaged is true only for content SQLite cannot read, never for a passing
// failure such as a busy or forbidden file.
func damaged(err error) bool {
	var coded interface{ Code() int }
	if errors.As(err, &coded) {
		code := coded.Code() & 0xff
		return code == 11 || code == 26 // SQLITE_CORRUPT, SQLITE_NOTADB
	}
	return errors.Is(err, errDamaged)
}

func checkRegistry(ctx context.Context, path string) error {
	conn, err := openReadOnlyDB(ctx, path)
	if err != nil {
		return err
	}
	var verdict string
	err = conn.QueryRowContext(ctx, `PRAGMA quick_check(1)`).Scan(&verdict)
	if err == nil && verdict != "ok" {
		err = fmt.Errorf("%w: %s", errDamaged, verdict)
	}
	return errors.Join(err, conn.Close())
}

// setRegistryAside renames the registry and its sidecars, those present.
func setRegistryAside(path string) error {
	aside := path + ".damaged-" + uuid.NewString()
	for _, suffix := range []string{"", "-wal", "-shm"} {
		if err := os.Rename(path+suffix, aside+suffix); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("keep the damaged tree registry: %w", err)
		}
	}
	return nil
}

// restoreTrees registers the tree folders the registry does not know and adds
// index entries and work pointers it lost. It removes nothing. Folders that fail
// are named in an *UnreadableError.
func (s *Store) restoreTrees(ctx context.Context) error {
	unlock, err := s.LockDeletes(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	known, err := s.dirsOf(ctx, `SELECT tree_id FROM trees`)
	if err != nil {
		return err
	}
	// Being deleted, or never filled: the data of a shared tree is in the shared store.
	skip, err := s.dirsOf(ctx, `SELECT tree_id FROM tree_drops UNION SELECT tree_id FROM pending_deletes
		UNION SELECT tree_id FROM trees WHERE residency = 'shared'`)
	if err != nil {
		return err
	}
	dirs, err := os.ReadDir(s.dir)
	if err != nil {
		return err
	}
	var failed []string
	var errs []error
	for _, dir := range dirs {
		if err := ctx.Err(); err != nil {
			return err
		}
		if strings.Contains(dir.Name(), asideMark) || skip[dir.Name()] != "" || !dir.IsDir() || !fileMayExist(filepath.Join(s.dir, dir.Name(), treeDBName)) {
			continue
		}
		if err := s.restoreTree(ctx, dir.Name(), known[dir.Name()]); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			name := known[dir.Name()]
			if name == "" {
				name = dir.Name()
			}
			failed, errs = append(failed, name), append(errs, err)
		}
	}
	if len(failed) == 0 {
		return nil
	}
	return &UnreadableError{Sessions: failed, Err: errors.Join(errs...)}
}

// dirsOf maps the folder names of the trees query returns to their ids.
func (s *Store) dirsOf(ctx context.Context, query string) (map[string]string, error) {
	ids, err := s.registryStrings(ctx, query)
	if err != nil {
		return nil, err
	}
	out := make(map[string]string, len(ids))
	for _, id := range ids {
		out[filepath.Base(s.treeDir(id))] = id
	}
	return out, nil
}

// restoreTree restores the registry rows of one folder in one transaction;
// treeID is "" for a folder the registry does not know.
func (s *Store) restoreTree(ctx context.Context, dirName, treeID string) error {
	conn, err := openReadOnlyDB(ctx, filepath.Join(s.dir, dirName, treeDBName))
	if err != nil {
		return err
	}
	defer conn.Close() //nolint:errcheck
	sessions, err := readStrings(ctx, conn, `SELECT id FROM sessions`)
	if err != nil || len(sessions) == 0 {
		return err
	}
	if treeID == "" {
		// A root may be deleted while its children stay and still name it.
		ids, err := readStrings(ctx, conn, `SELECT parent_session_id FROM sessions WHERE parent_session_id IS NOT NULL`)
		if err != nil {
			return err
		}
		ids = append(ids, sessions...)
		i := slices.IndexFunc(ids, func(id string) bool { return filepath.Base(s.treeDir(id)) == dirName })
		if i < 0 {
			return errors.New("the folder name matches none of its sessions")
		}
		treeID = ids[i]
	}
	// As any open of the tree does: an older schema lacks tables read below.
	current, err := openTreeDB(ctx, filepath.Join(s.dir, dirName), !s.keepSchema)
	if err != nil {
		return err
	}
	if err := current.Close(); err != nil {
		return err
	}
	roots, err := readStrings(ctx, conn, `SELECT DISTINCT root_id FROM batch_nodes`)
	if err != nil {
		return err
	}
	var kinds []WorkKind
	for kind, query := range anyWorkSQL {
		var has bool
		if err := conn.QueryRowContext(ctx, query).Scan(&has); err != nil {
			return fmt.Errorf("read %s work: %w", kind, err)
		}
		if has {
			kinds = append(kinds, kind)
		}
	}
	return s.inRegistry(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO trees(tree_id, created_at, residency) VALUES(?, ?, ?) ON CONFLICT(tree_id) DO NOTHING`,
			treeID, time.Now().UTC().Format(time.RFC3339Nano), ResidencyTree); err != nil {
			return err
		}
		for _, id := range sessions {
			if err := indexIn(ctx, tx, "session_index", "session_id", id, treeID); err != nil {
				return err
			}
		}
		for _, id := range roots {
			if err := indexIn(ctx, tx, "root_index", "root_id", id, treeID); err != nil {
				return err
			}
		}
		for _, kind := range kinds {
			if _, err := tx.ExecContext(ctx, `INSERT INTO tree_work(tree_id, kind) VALUES(?, ?) ON CONFLICT(tree_id, kind) DO NOTHING`, treeID, string(kind)); err != nil {
				return err
			}
		}
		return nil
	})
}

// anyWorkSQL is at least as wide as what the owner of each pointer looks for: a
// needless pointer goes at the next pass, a missing one loses the work.
var anyWorkSQL = map[WorkKind]string{
	WorkQueue: `SELECT EXISTS(SELECT 1 FROM session_run_queue WHERE status IN ('pending', 'leased'))
		OR EXISTS(SELECT 1 FROM pending_injects) OR EXISTS(SELECT 1 FROM web_queue_items WHERE state NOT IN ('done', 'failed', 'canceled'))`,
	WorkOutbox: `SELECT EXISTS(SELECT 1 FROM orphan_call_outbox WHERE status IN ('pending', 'processing'))`,
	WorkTurn:   `SELECT EXISTS(SELECT 1 FROM messages WHERE role = 'assistant' AND finished_at IS NULL)`,
	WorkWake:   `SELECT EXISTS(SELECT 1 FROM wake_schedules WHERE state = 'active')`,
}

// indexIn adds id to an index, unless it is there under another tree.
func indexIn(ctx context.Context, tx *sql.Tx, table, column, id, treeID string) error {
	if _, err := tx.ExecContext(ctx, `INSERT INTO `+table+`(`+column+`, tree_id) VALUES(?, ?) ON CONFLICT(`+column+`) DO NOTHING`, id, treeID); err != nil {
		return err
	}
	var owner string
	if err := tx.QueryRowContext(ctx, `SELECT tree_id FROM `+table+` WHERE `+column+` = ?`, id).Scan(&owner); err != nil {
		return err
	}
	if owner != treeID {
		return fmt.Errorf("%q is already indexed in tree %q", id, owner)
	}
	return nil
}

// treeDamaged reports a tree database that is missing or that SQLite finds
// damaged. A newer schema and any passing failure are errors, not damage.
func treeDamaged(ctx context.Context, path string) (bool, error) {
	if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
		return true, nil
	} else if err != nil {
		return false, err
	}
	if err := checkRegistry(ctx, path); err != nil {
		if damaged(err) {
			return true, nil
		}
		return false, err
	}
	conn, err := openReadOnlyDB(ctx, path)
	if err != nil {
		return false, err
	}
	defer conn.Close() //nolint:errcheck
	var applied int64
	if err := conn.QueryRowContext(ctx, `SELECT COALESCE(MAX(version_id), 0) FROM goose_db_version WHERE is_applied = 1`).Scan(&applied); err != nil {
		return false, err
	}
	latest, err := latestTreeMigrationVersion()
	if err == nil && applied > latest {
		err = fmt.Errorf("tree database schema version %d is newer than supported version %d", applied, latest)
	}
	return false, err
}

func latestTreeMigrationVersion() (int64, error) {
	entries, err := treeMigrations.ReadDir("tree_migrations")
	if err != nil {
		return 0, err
	}
	var latest int64
	for _, entry := range entries {
		prefix, _, _ := strings.Cut(entry.Name(), "_")
		version, err := strconv.ParseInt(prefix, 10, 64)
		if err != nil {
			return 0, fmt.Errorf("parse tree migration %q: %w", entry.Name(), err)
		}
		latest = max(latest, version)
	}
	return latest, nil
}

// Damaged reports whether the tree holding a session is missing or damaged.
func (s *Store) Damaged(ctx context.Context, sessionID string) (bool, error) {
	if s.unavailable != nil {
		return false, s.unavailable
	}
	treeID, err := s.treeKnownFor(ctx, sessionID)
	if err != nil {
		return false, err
	}
	return treeDamaged(ctx, filepath.Join(s.treeDir(treeID), treeDBName))
}

// treeKnownFor finds the tree of a session by its index entry or its summary.
func (s *Store) treeKnownFor(ctx context.Context, sessionID string) (string, error) {
	ids, err := s.registryStrings(ctx, `SELECT t.tree_id FROM trees t WHERE t.residency = ? AND (
		EXISTS(SELECT 1 FROM session_index i WHERE i.tree_id = t.tree_id AND i.session_id = ?)
		OR EXISTS(SELECT 1 FROM session_summaries r WHERE r.tree_id = t.tree_id AND r.session_id = ?))`,
		ResidencyTree, sessionID, sessionID)
	if err != nil {
		return "", err
	}
	if len(ids) != 1 {
		return "", fmt.Errorf("%w in a tree database: %q", ErrUnknownSession, sessionID)
	}
	return ids[0], nil
}

type querier interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

func readStrings(ctx context.Context, conn querier, query string, args ...any) ([]string, error) {
	rows, err := conn.QueryContext(ctx, query, args...)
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
