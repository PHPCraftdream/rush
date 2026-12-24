package sessaudit

// The read-only open itself lives in the shared session observer
// (internal/serve/cmd/sessions/sessobs), whose driver split carries the
// same build tags as internal/db so the "sqlite" driver is registered
// exactly once per build. Audit is its first consumer; `sessions list`,
// `status` and `watch` reuse the same opener.

import (
	"context"
	"database/sql"
	"fmt"
	"os"

	"github.com/PHPCraftdream/rush/internal/serve/cmd/sessions/sessobs"
)

// openAuditRO opens dbPath for reading only: mode=ro, _txlock=deferred,
// PRAGMA query_only, one pooled connection, zero busy wait — no writes, no
// journal_mode pragma. On a cleanly closed WAL database it creates -wal and
// -shm; see auditReadStable.
func openAuditRO(dbPath string) (*sql.DB, error) {
	return sessobs.OpenRO(context.Background(), dbPath)
}

const auditStableAttempts = 3

// auditStamp is the on-disk state that decides how a store may be read.
type auditStamp struct {
	wal     bool // the header says WAL mode
	size    int64
	mtime   int64
	walSize int64 // -1: no -wal
	shm     bool
}

// immutableOnly reports that mode=ro would create a sidecar while the main
// file alone holds all the data.
func (s auditStamp) immutableOnly() bool {
	return s.wal && (s.walSize < 0 || (s.walSize == 0 && !s.shm))
}

func auditStampOf(dbPath string) auditStamp {
	stamp := auditStamp{walSize: -1}
	if file, err := os.Open(dbPath); err == nil {
		// Bytes 18 and 19 are the write and read format versions; 2 is WAL.
		var versions [2]byte
		if _, err := file.ReadAt(versions[:], 18); err == nil {
			stamp.wal = versions[1] == 2
		}
		if info, err := file.Stat(); err == nil {
			stamp.size, stamp.mtime = info.Size(), info.ModTime().UnixNano()
		}
		_ = file.Close()
	}
	if info, err := os.Stat(dbPath + "-wal"); err == nil {
		stamp.walSize = info.Size()
	}
	_, err := os.Stat(dbPath + "-shm")
	stamp.shm = err == nil
	return stamp
}

// auditReadStable calls read with immutable set when an ordinary read-only
// open would create sidecar files. An immutable read takes no locks, so its
// result stands only if the store did not change meanwhile.
func auditReadStable(dbPath string, read func(immutable bool) error) error {
	for range auditStableAttempts {
		before := auditStampOf(dbPath)
		immutable := before.immutableOnly()
		err := read(immutable)
		if !immutable || auditStampOf(dbPath) == before {
			return err
		}
	}
	return fmt.Errorf("%s kept changing while being read; run the audit again", dbPath)
}
