// Retention of what dead hosts and delivered notices leave behind.
package sessionhosts

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"strings"

	"github.com/PHPCraftdream/rush/internal/store/db"
)

// PurgeRetention removes dead hosts' driver markers, rows and lock files, and
// the delivered notices older than cutoff. At most limit host rows and limit
// orphan files go per call; the next call takes the rest.
func (s *HostStore) PurgeRetention(ctx context.Context, cutoff int64, limit int) error {
	return errors.Join(
		s.PurgeRetentionRows(ctx, s.sqlDB, cutoff),
		s.purgeEmptyDeadHosts(ctx, limit),
		s.purgeOrphanHostLockFiles(ctx, limit),
	)
}

// PurgeRetentionRows is PurgeRetention's row half for one database, the
// shared store or a tree.
func (s *HostStore) PurgeRetentionRows(ctx context.Context, conn *sql.DB, cutoff int64) error {
	q := db.New(conn)
	driversErr := s.purgeDeadSessionDriversIn(ctx, q)
	if _, err := q.PurgeSessionNoticesOlderThan(ctx, cutoff); err != nil {
		return errors.Join(driversErr, fmt.Errorf("purge session notices: %w", err))
	}
	return driversErr
}

// purgeEmptyDeadHosts removes the row and lock file of a dead host that owns
// no live node. The row goes first, so the host probes dead throughout.
func (s *HostStore) purgeEmptyDeadHosts(ctx context.Context, limit int) error {
	hosts, err := s.q.ListAsyncHostsWithNoNodes(ctx)
	if err != nil {
		return fmt.Errorf("list hosts with no nodes: %w", err)
	}
	for _, h := range hosts {
		if limit <= 0 || ctx.Err() != nil {
			break
		}
		if h.ID == "" || IsOwnHostID(h.ID) {
			continue
		}
		if status, err := ProbeHostShared(s.dataDir, h.ID); err != nil || status != HostStatusDead {
			continue
		}
		n, err := s.q.DeleteAsyncHostIfNoNodes(ctx, h.ID)
		if err != nil {
			return fmt.Errorf("delete dead host %s: %w", h.ID, err)
		}
		if n > 0 {
			limit--
			s.removeDeadHostLockFile(h.ID)
		}
	}
	return ctx.Err()
}

// purgeOrphanHostLockFiles removes lock files that have no host row: a failed
// registration, or a removal interrupted between the row and the file.
func (s *HostStore) purgeOrphanHostLockFiles(ctx context.Context, limit int) error {
	entries, err := os.ReadDir(HostsDir(s.dataDir))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read hosts dir: %w", err)
	}
	for _, entry := range entries {
		if limit <= 0 || ctx.Err() != nil {
			break
		}
		hostID, ok := strings.CutSuffix(entry.Name(), ".lock")
		if !ok || hostID == "" || entry.IsDir() || IsOwnHostID(hostID) {
			continue
		}
		_, err := s.q.GetAsyncHostRow(ctx, hostID)
		if err == nil {
			continue
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("read host %s: %w", hostID, err)
		}
		if s.removeDeadHostLockFile(hostID) {
			limit--
		}
	}
	return ctx.Err()
}

// removeDeadHostLockFile unlinks hostID's lock file if this call wins its lock.
func (s *HostStore) removeDeadHostLockFile(hostID string) bool {
	status, lock, err := ProbeHost(s.dataDir, hostID)
	if err != nil || status != HostStatusDead || lock == nil {
		if lock != nil {
			_ = lock.Release()
		}
		return false
	}
	if err := RemoveDeadHostFile(HostLockPath(s.dataDir, hostID), lock); err != nil {
		slog.Warn("Failed to remove dead host lock file", "host_id", hostID, "err", err)
		return false
	}
	return true
}
