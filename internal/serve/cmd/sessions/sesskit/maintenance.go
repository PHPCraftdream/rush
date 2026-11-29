package sesskit

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/PHPCraftdream/rush/internal/session"
	sessionlock "github.com/PHPCraftdream/rush/internal/session/proc/sessionlock"
	sessionhosts "github.com/PHPCraftdream/rush/internal/session/state/sessionhosts"
	"github.com/PHPCraftdream/rush/internal/store/db/dbconn"
)

// compactHint prints the conversion command and exact freelist estimate for
// NONE-mode stores when either reclaim threshold is exceeded.
func CompactHint(ctx context.Context, conn *sql.DB) {
	stats, err := dbconn.Stats(ctx, conn)
	if err != nil || stats.AutoVacuum != "NONE" || !dbconn.ReclaimThresholdExceeded(stats) {
		return
	}
	free := stats.FreeBytes
	fmt.Fprintf(os.Stderr, "session store: %d free pages (%s); estimated reclaim %s; run 'rush sessions compact' to reclaim\n",
		stats.FreelistCount, HumanBytes(free), HumanBytes(free))
}

// ReclaimLiveWorkRefusal fails closed if any live or uninspectable host or
// session lock exists. Call only after deletion, immediately before reclaim.
func ReclaimLiveWorkRefusal(dataDir, ownHostID string) error {
	hosts, err := os.ReadDir(sessionhosts.HostsDir(dataDir))
	if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("cannot inspect host locks: %w", err)
	}
	for _, entry := range hosts {
		if entry.IsDir() || filepath.Ext(entry.Name()) != ".lock" {
			continue
		}
		hostID := strings.TrimSuffix(entry.Name(), filepath.Ext(entry.Name()))
		// A command's own app may register a host identity while opening the
		// shared pool. That lock cannot represent concurrent work; foreign
		// process host IDs are never exempted.
		if ownHostID != "" && hostID == ownHostID {
			continue
		}
		status, probeErr := sessionhosts.ProbeHostLockShared(filepath.Join(sessionhosts.HostsDir(dataDir), entry.Name()))
		if probeErr != nil || status != session.HostStatusDead {
			return fmt.Errorf("live or unverifiable host lock %s", entry.Name())
		}
	}

	locksDir := filepath.Join(dataDir, "locks")
	locks, err := os.ReadDir(locksDir)
	if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("cannot inspect session locks: %w", err)
	}
	for _, entry := range locks {
		name := entry.Name()
		if entry.IsDir() || len(name) <= len("session-.lock") || !strings.HasPrefix(name, "session-") || !strings.HasSuffix(name, ".lock") {
			continue
		}
		id := strings.TrimSuffix(strings.TrimPrefix(name, "session-"), ".lock")
		probe, probeErr := sessionlock.TryHoldSessionLockShared(dataDir, id)
		if probeErr != nil {
			var busyErr *sessionlock.SessionLockBusyError
			if errors.As(probeErr, &busyErr) {
				return fmt.Errorf("live session lock %s: %w", id, probeErr)
			}
			return fmt.Errorf("cannot inspect session lock %s: %w", id, probeErr)
		}
		if releaseErr := probe.Release(); releaseErr != nil {
			return fmt.Errorf("cannot release session lock probe %s: %w", id, releaseErr)
		}
	}
	return nil
}

func IsCheckpointBusy(err error) bool { return errors.Is(err, dbconn.ErrCheckpointBusy) }

// NONE databases are deliberately left untouched and receive a compact hint.
func ReclaimStore(ctx context.Context, conn *sql.DB, noReclaim bool, progress func(string, ...any)) error {
	stats, err := dbconn.Stats(ctx, conn)
	if err != nil {
		return err
	}
	if stats.AutoVacuum == "NONE" {
		if !noReclaim && dbconn.ReclaimThresholdExceeded(stats) {
			CompactHint(ctx, conn)
		}
		return nil
	}
	if noReclaim {
		return nil
	}
	if !dbconn.ShouldReclaim(stats) {
		return nil
	}
	if progress != nil {
		progress("reclaiming %d free pages (%s) in short batches\n", stats.FreelistCount, HumanBytes(stats.FreeBytes))
	}
	before := stats
	var reclaimed int64
	after, err := dbconn.Reclaim(ctx, conn, func(pages int64) {
		reclaimed += pages
		if progress != nil {
			progress("reclaimed %d pages (%s) so far\n", reclaimed, HumanBytes(reclaimed*stats.PageSize))
		}
	})
	if err != nil {
		if IsCheckpointBusy(err) {
			if progress != nil {
				progress("free pages were released; the file shrinks at the next WAL checkpoint (a reader holds the WAL now)\n")
			}
			return nil
		}
		return err
	}
	if progress != nil {
		progress("reclaimed %d pages (%s); store is now %s\n", before.FreelistCount-after.FreelistCount, HumanBytes(before.FreeBytes-after.FreeBytes), HumanBytes(after.Bytes))
	}
	return nil
}

func HumanBytes(v int64) string {
	switch {
	case v >= 1<<30:
		return fmt.Sprintf("%.1f GB", float64(v)/(1<<30))
	case v >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(v)/(1<<20))
	case v >= 1024:
		return fmt.Sprintf("%.1f KB", float64(v)/1024)
	default:
		return fmt.Sprintf("%d B", v)
	}
}

func PercentOf(part, total int64) int {
	if total == 0 {
		return 0
	}
	return int(100 * part / total)
}

// auditPlaceholders renders "? , ? , ?" for an IN (...) clause of n ids.
func AuditPlaceholders(n int) string {
	if n <= 0 {
		return ""
	}
	return strings.Repeat("?,", n-1) + "?"
}

// auditQueryChunk caps the IN (...) list of one statement. SQLite's variable
// limit is build-dependent (999 on old builds, 32766 on current ones), and a
// --all over thousands of sessions must not bet on either; 900 sits below the
// smallest of them.
const AuditQueryChunk = 900
