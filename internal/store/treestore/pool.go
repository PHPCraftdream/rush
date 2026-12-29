package treestore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"github.com/PHPCraftdream/rush/internal/kit/fs/filelock"
	"github.com/PHPCraftdream/rush/internal/store/db"
	"github.com/PHPCraftdream/rush/internal/store/db/migrater"
)

// Lock order: work lock, summary lock, s.mu. Open reserves an entry under s.mu,
// then opens handles outside it; a writable tree is marked dirty under the
// summary lock before its handles are issued, and the mark goes with its summary.

const (
	summaryLockName = "summary.lock"
	summaryTimeout  = 10 * time.Second
)

// Conns are the handles of one tree database. Write has a single connection;
// Read is a read-only pool, or Write when that pool cannot be opened.
type Conns struct {
	Write *sql.DB
	Read  *sql.DB
}

func (c Conns) close() error {
	var readErr error
	if c.Read != c.Write {
		readErr = c.Read.Close()
	}
	return errors.Join(db.PdaBatchDrop(c.Write), readErr, c.Write.Close())
}

type entry struct {
	conns    Conns
	file     os.FileInfo // of the database when it was opened
	refs     int
	used     uint64
	idle     time.Time     // when the last ordinary lease ended, else when opened
	closing  bool          // being summarized and closed: not leasable
	opening  chan struct{} // reserved in the pool while handles are opened
	closeErr error         // for tests: added to the error of its close
}

func openConns(ctx context.Context, dir string, mayMigrate bool) (Conns, error) {
	writer, err := openTreeDB(ctx, dir, mayMigrate)
	if err != nil {
		return Conns{}, err
	}
	reader, err := migrater.OpenReadDB(filepath.Join(dir, treeDBName))
	if err == nil {
		// The result is cached, so the caller's cancellation must not decide it.
		pingCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
		err = reader.PingContext(pingCtx)
		cancel()
		if err != nil {
			_ = reader.Close()
		}
	}
	if err != nil {
		slog.Warn("Tree read pool is unavailable, reads serialize with writes", "error", err)
		reader = writer
	}
	return Conns{Write: writer, Read: reader}, nil
}

// Open leases the database of a registered tree; pair it with Release. While
// every handle is leased it waits until one is released or ctx ends. A missing
// database is an error and is never recreated here.
func (s *Store) Open(ctx context.Context, treeID string) (Conns, error) {
	if s.unavailable != nil {
		return Conns{}, s.unavailable
	}
	if s.isClosed() {
		return Conns{}, ErrClosed
	}
	marked, err := s.registered(ctx, treeID)
	if err != nil {
		return Conns{}, fmt.Errorf("unknown tree %q: %w", treeID, err)
	}
	var unlock func()
	added := false // this call marked the tree and no handle was issued since
	drop := func() {
		if unlock != nil {
			unlock()
			unlock = nil
		}
	}
	defer drop()
	for {
		conns, next, err := s.lease(ctx, treeID, marked, unlock != nil)
		switch {
		case err != nil:
			// Nothing could write: a tree that fails to open keeps its summary.
			if added && unlock != nil {
				s.unmark(ctx, treeID)
			}
			return Conns{}, err
		case next.mark:
			unlock, added, err = s.markTree(ctx, treeID)
			if err != nil {
				return Conns{}, err
			}
		case next.evict != "":
			drop() // never hold one summary lock while taking another
			if err := s.evict(ctx, next.evict); err != nil {
				slog.Warn("Failed to close an evicted tree", "tree_id", next.evict, "error", err)
			}
		case next.open != nil:
			conns, err := s.openReserved(ctx, treeID, next.open)
			if err != nil {
				if added && unlock != nil {
					s.unmark(ctx, treeID)
				}
				return Conns{}, err
			}
			if s.onOpen != nil {
				s.onOpen(treeID)
			}
			return conns, nil
		case next.wait != nil:
			drop()
			if s.onWait != nil {
				s.onWait()
			}
			select {
			case <-next.wait:
			case <-ctx.Done():
				return Conns{}, ctx.Err()
			}
		default:
			if s.onOpen != nil {
				s.onOpen(treeID)
			}
			return conns, nil
		}
	}
}

// OnOpen calls f with every tree Open leases: a seam for tests of the walks.
// Set it before the Store is shared.
func (s *Store) OnOpen(f func(treeID string)) { s.onOpen = f }

// registered fails for an unknown tree; marked reports this writer's mark.
func (s *Store) registered(ctx context.Context, treeID string) (marked bool, err error) {
	if s.readOnly {
		var id string
		return false, s.registry.QueryRowContext(ctx, `SELECT tree_id FROM trees WHERE tree_id = ?`, treeID).Scan(&id)
	}
	err = s.registry.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM tree_dirty d WHERE d.tree_id = t.tree_id AND d.writer_id = ?)
		FROM trees t WHERE t.tree_id = ?`, s.writerID, treeID).Scan(&marked)
	return marked, err
}

// markTree takes the summary lock and records that this Store may write to the
// tree. The caller releases the lock once it holds the lease. fresh reports that
// the mark was not there before.
func (s *Store) markTree(ctx context.Context, treeID string) (_ func(), fresh bool, _ error) {
	if _, err := os.Stat(filepath.Join(s.treeDir(treeID), treeDBName)); err != nil {
		return nil, false, fmt.Errorf("registered tree %q has no database: %w", treeID, err)
	}
	unlock, err := s.lockSummary(ctx, treeID)
	if err != nil {
		return nil, false, err
	}
	s.mu.Lock()
	err = s.holdWriterLocked()
	s.mu.Unlock()
	var added int64
	if err == nil {
		var result sql.Result
		result, err = s.registry.ExecContext(ctx, `INSERT INTO tree_dirty(tree_id, writer_id) VALUES(?, ?) ON CONFLICT(tree_id, writer_id) DO NOTHING`,
			treeID, s.writerID)
		if err == nil {
			added, err = result.RowsAffected()
		}
	}
	if err != nil {
		unlock()
		return nil, false, fmt.Errorf("mark tree %q: %w", treeID, err)
	}
	return unlock, added > 0, nil
}

// unmark removes this Store's mark of a tree it could not open; the caller holds
// the summary lock.
func (s *Store) unmark(ctx context.Context, treeID string) {
	if _, err := s.registry.ExecContext(context.WithoutCancel(ctx), `DELETE FROM tree_dirty WHERE tree_id = ? AND writer_id = ?`,
		treeID, s.writerID); err != nil {
		slog.Warn("Failed to unmark a tree", "tree_id", treeID, "error", err)
	}
}

func (s *Store) lockSummary(ctx context.Context, treeID string) (func(), error) {
	ctx, cancel := context.WithTimeout(ctx, summaryTimeout)
	defer cancel()
	lock, err := filelock.AcquireFileLockContext(ctx, filepath.Join(s.treeDir(treeID), summaryLockName))
	if err != nil {
		return nil, fmt.Errorf("lock summary of tree %q: %w", treeID, err)
	}
	return func() {
		if err := lock.Release(); err != nil {
			slog.Warn("Failed to release a tree summary lock", "tree_id", treeID, "error", err)
		}
	}, nil
}

// writerPath is a file, not a folder: every folder of trees/ is a tree.
func (s *Store) writerPath(writerID string) string {
	return filepath.Join(s.dir, "writer-"+writerID+".lock")
}

// holdWriterLocked holds the file lock that tells others this writer is alive,
// from New on: a rebuild must see every process that uses the registry.
func (s *Store) holdWriterLocked() error {
	if s.closed {
		return ErrClosed
	}
	if s.writerLock != nil {
		return nil
	}
	lock, err := filelock.TryAcquireFileLock(s.writerPath(s.writerID))
	if err != nil {
		return fmt.Errorf("lock tree writer: %w", err)
	}
	s.writerLock = lock
	return nil
}

// releaseWriterLocked makes the marks this Store left those of a dead writer.
func (s *Store) releaseWriterLocked() error {
	if s.writerLock == nil {
		return nil
	}
	err := s.writerLock.Release()
	s.writerLock = nil
	// A missing lock file also means a dead writer.
	_ = os.Remove(s.writerPath(s.writerID))
	return err
}

// step is what Open has to do before lease can return handles.
type step struct {
	wait  <-chan struct{} // the pool has no free handle
	evict string          // an idle tree to summarize and close
	mark  bool            // lock the summary and mark the tree
	open  *entry          // reserved: open its database
}

// lease takes pooled handles; locked says markTree has run for this call.
func (s *Store) lease(ctx context.Context, treeID string, marked, locked bool) (Conns, step, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return Conns{}, step{}, ErrClosed
	}
	s.clock++
	path := filepath.Join(s.treeDir(treeID), treeDBName)
	if e := s.entries[treeID]; e != nil && e.refs == 0 && !e.closing && e.opening == nil {
		// Another process may have deleted the tree and made it anew.
		if now, err := os.Stat(path); err != nil || !os.SameFile(e.file, now) {
			if err := s.closeIdleLocked(treeID); err != nil {
				slog.Warn("Failed to close a replaced tree", "tree_id", treeID, "error", err)
			}
		}
	}
	e := s.entries[treeID]
	switch {
	case e != nil && e.opening != nil:
		return Conns{}, step{wait: e.opening}, nil
	case e != nil && e.closing:
		return Conns{}, step{wait: s.freedLocked()}, nil
	case e == nil && len(s.entries) >= s.maxOpen:
		if victim := s.idleLocked(); victim != "" {
			return Conns{}, step{evict: victim}, nil
		}
		return Conns{}, step{wait: s.freedLocked()}, nil
	}
	// A new entry always marks: an eviction may have just removed the mark.
	if !s.readOnly && !locked && (e == nil || !marked) {
		return Conns{}, step{mark: true}, nil
	}
	if e != nil {
		e.refs++
		e.used = s.clock
		return e.conns, step{}, nil
	}
	file, err := os.Stat(path)
	if err != nil {
		return Conns{}, step{}, fmt.Errorf("registered tree %q has no database: %w", treeID, err)
	}
	reserved := &entry{file: file, used: s.clock, idle: time.Now(), opening: make(chan struct{})}
	s.entries[treeID] = reserved
	return Conns{}, step{open: reserved}, nil
}

// openReserved opens the tree of the entry lease has reserved, outside s.mu, and
// leases it.
func (s *Store) openReserved(ctx context.Context, treeID string, reserved *entry) (Conns, error) {
	if s.onOpening != nil {
		s.onOpening(treeID)
	}
	var conns Conns
	var err error
	if s.readOnly {
		conns, err = openReadConns(ctx, s.treeDir(treeID))
	} else {
		conns, err = openConns(ctx, s.treeDir(treeID), !s.keepSchema)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	close(reserved.opening)
	reserved.opening = nil
	if err == nil && s.closed { // forced: the lease was not waited for
		err = errors.Join(ErrClosed, conns.close())
	}
	if err != nil {
		delete(s.entries, treeID)
		s.wakeLocked()
		return Conns{}, err
	}
	reserved.conns, reserved.refs = conns, 1
	return conns, nil
}

// evict summarizes and closes a pooled tree nobody leases. A summary that
// cannot be written leaves the mark and does not stop the close.
func (s *Store) evict(ctx context.Context, treeID string) error {
	s.mu.Lock()
	summarize := s.summarizer
	s.mu.Unlock()
	var unlock func()
	if summarize != nil {
		// A deleted tree has nothing to summarize.
		if _, err := os.Stat(filepath.Join(s.treeDir(treeID), treeDBName)); err != nil {
			summarize = nil
		} else {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(context.WithoutCancel(ctx), summaryTimeout)
			defer cancel()
			var err error
			unlock, err = s.lockSummary(ctx, treeID)
			if err != nil {
				slog.Warn("Tree is closed without its summary", "tree_id", treeID, "error", err)
				summarize = nil
			} else {
				defer unlock()
			}
		}
	}

	s.mu.Lock()
	e := s.entries[treeID]
	if s.closed || e == nil || e.refs != 0 || e.closing || e.opening != nil {
		s.mu.Unlock()
		return nil
	}
	e.closing = true
	s.mu.Unlock()

	var dead []string
	otherLive := false
	if summarize != nil {
		writers, err := s.registryStrings(ctx, `SELECT writer_id FROM tree_dirty WHERE tree_id = ?`, treeID)
		if err != nil {
			summarize = nil
		} else {
			for _, writer := range writers {
				if writer == s.writerID {
					continue
				}
				if s.writerDead(writer) {
					dead = append(dead, writer)
				} else {
					otherLive = true
				}
			}
			if otherLive {
				summarize = nil
			}
		}
	}
	if otherLive {
		// Nobody would believe a summary now: the last writer to close writes it.
		s.unmark(ctx, treeID)
	}
	if summarize != nil {
		// A replaced database is not the one these handles read.
		if now, err := os.Stat(filepath.Join(s.treeDir(treeID), treeDBName)); err == nil && os.SameFile(e.file, now) {
			writers := append(dead, s.writerID)
			if err := s.writeSummary(ctx, treeID, e.conns, summarize, writers...); err != nil {
				slog.Warn("Failed to summarize a tree", "tree_id", treeID, "error", err)
			}
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	e.closing = false
	err := s.closeIdleLocked(treeID)
	s.wakeLocked()
	return err
}

// closeIdleLocked drops, without a summary, a pooled tree that nobody leases.
func (s *Store) closeIdleLocked(treeID string) error {
	e := s.entries[treeID]
	if e == nil || e.refs != 0 || e.closing || e.opening != nil {
		return nil
	}
	err := errors.Join(e.conns.close(), e.closeErr)
	delete(s.entries, treeID)
	return err
}

// idleLocked returns the least recently used tree that nobody leases, or "".
func (s *Store) idleLocked() string {
	var victim string
	oldest := ^uint64(0)
	for id, e := range s.entries {
		if e.refs == 0 && e.opening == nil && !e.closing && e.used < oldest {
			victim, oldest = id, e.used
		}
	}
	return victim
}

// idleTrees returns the pooled trees not leased since before.
func (s *Store) idleTrees(before time.Time) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var ids []string
	for id, e := range s.entries {
		if e.refs == 0 && e.opening == nil && !e.closing && !e.idle.After(before) {
			ids = append(ids, id)
		}
	}
	return ids
}

// Release returns one Open lease. After a forced close the last one ends the
// writer; after an ordinary close it does nothing.
func (s *Store) Release(treeID string) error { return s.release(treeID, true) }

// release is Release; a walk or an observer passes used=false, so that a tree
// only they re-read still counts as idle and gets summarized.
func (s *Store) release(treeID string, used bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		if s.owed == 0 {
			return nil
		}
		if s.owed--; s.owed > 0 {
			return nil
		}
		return s.releaseWriterLocked()
	}
	e := s.entries[treeID]
	if e == nil || e.refs == 0 {
		return errors.New("tree store is not leased")
	}
	e.refs--
	if used {
		e.idle = time.Now()
	}
	if e.refs == 0 {
		s.wakeLocked()
	}
	return nil
}

// LastUse is when a pooled tree was last in use; false if it is not open. For
// tests of what counts as use.
func (s *Store) LastUse(treeID string) (time.Time, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e := s.entries[treeID]
	if e == nil {
		return time.Time{}, false
	}
	return e.idle, true
}

func (s *Store) freedLocked() <-chan struct{} {
	if s.freed == nil {
		s.freed = make(chan struct{})
	}
	return s.freed
}

func (s *Store) wakeLocked() {
	if s.freed != nil {
		close(s.freed)
		s.freed = nil
	}
}

func (s *Store) isClosed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closed
}

func (s *Store) leasedLocked() bool {
	for _, e := range s.entries {
		if e.refs != 0 || e.opening != nil {
			return true
		}
	}
	return false
}

// evictIdle summarizes and closes every tree nobody leases.
func (s *Store) evictIdle() error {
	var errs []error
	for _, id := range s.idleTrees(time.Now()) {
		errs = append(errs, s.evict(context.Background(), id))
	}
	return errors.Join(errs...)
}

// Close closes every handle and the registry. It refuses while a lease is
// active. A nil or closed Store has nothing to close.
func (s *Store) Close() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	closed, leased := s.closed, s.leasedLocked()
	s.mu.Unlock()
	switch {
	case closed:
		return nil
	case leased:
		return ErrInUse
	}
	evictErr := s.evictIdle()
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	if s.leasedLocked() {
		s.mu.Unlock()
		return ErrInUse
	}
	err := errors.Join(evictErr, s.closeLocked())
	s.mu.Unlock()
	if s.unhook != nil {
		s.unhook()
	}
	return err
}

// forceClose closes despite leases: the data directory is being released. A
// leased tree keeps its mark, and this writer counts as live until its leases are
// returned: a transaction begun before the close can still commit.
func (s *Store) forceClose() error {
	if s.isClosed() {
		return nil
	}
	evictErr := s.evictIdle()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	return errors.Join(evictErr, s.closeLocked())
}

func (s *Store) closeLocked() error {
	s.closed = true
	var errs []error
	for id, e := range s.entries {
		if e.closing || e.opening != nil {
			continue // its evict or open closes it
		}
		s.owed += e.refs
		if err := e.conns.close(); err != nil {
			errs = append(errs, err)
		}
		delete(s.entries, id)
	}
	if s.registry != nil {
		errs = append(errs, s.registry.Close())
	}
	if s.owed == 0 {
		errs = append(errs, s.releaseWriterLocked()) // after the registry: see holdWriterLocked
	}
	s.wakeLocked()
	return errors.Join(errs...)
}
