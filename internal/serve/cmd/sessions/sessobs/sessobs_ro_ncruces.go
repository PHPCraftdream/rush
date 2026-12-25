//go:build !((darwin && (amd64 || arm64)) || (freebsd && (amd64 || arm64)) || (linux && (386 || amd64 || arm || arm64 || loong64 || ppc64le || riscv64 || s390x)) || (windows && (386 || amd64 || arm64)))

package sessobs

// Read-only SQLite opener for the session observer on platforms whose
// internal/db build uses the ncruces driver. The build tag is the exact
// complement of the one internal/db/connect_modernc.go uses, so the two
// drivers are never both compiled (and therefore never both registered as
// "sqlite") in one binary.

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/ncruces/go-sqlite3"
	"github.com/ncruces/go-sqlite3/driver"
)

// OpenRO opens dbPath for reading only. Same contract as the modernc twin
// in sessobs_ro_modernc.go: mode=ro makes SQLite refuse writes outright,
// _txlock=deferred acquires no reserved lock up front, and the busy timeout
// is pinned to zero so contention surfaces immediately instead of waiting.
// No journal_mode pragma is set here either — it would need a write the
// read-only connection cannot perform.
func OpenRO(_ context.Context, dbPath string) (*sql.DB, error) {
	return openRO(fmt.Sprintf("file:%s?_txlock=deferred&mode=ro&_busy_timeout=0", dbPath))
}

// OpenImmutable is OpenRO with immutable=1; same caller duties as the modernc
// twin.
func OpenImmutable(_ context.Context, dbPath string) (*sql.DB, error) {
	return openRO(fmt.Sprintf("file:%s?_txlock=deferred&mode=ro&immutable=1&_busy_timeout=0", dbPath))
}

func openRO(dsn string) (*sql.DB, error) {
	db, err := driver.Open(dsn, func(c *sqlite3.Conn) error {
		// query_only is defence in depth on top of mode=ro, set per
		// connection because ncruces opens one per pool slot.
		if err := c.Exec("PRAGMA query_only = ON;"); err != nil {
			// A driver that refuses the pragma still has mode=ro behind
			// it, so a failure here is not fatal.
			return nil
		}
		if err := c.Exec("PRAGMA busy_timeout = 0;"); err != nil {
			return nil
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("failed to open database read-only: %w", err)
	}
	db.SetMaxOpenConns(1)
	return db, nil
}
