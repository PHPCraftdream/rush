//go:build (darwin && (amd64 || arm64)) || (freebsd && (amd64 || arm64)) || (linux && (386 || amd64 || arm || arm64 || loong64 || ppc64le || riscv64 || s390x)) || (windows && (386 || amd64 || arm64))

package sessobs

// Read-only SQLite opener for the session observer, factored out of
// `sessions audit` (whose openAuditRO now delegates here). The build tag is
// the exact one internal/db/connect_modernc.go uses: the split has to stay
// identical so the "sqlite" driver is registered exactly once per build.

import (
	"context"
	"database/sql"
	"fmt"

	_ "modernc.org/sqlite"
)

// OpenRO opens dbPath for reading only.
//
// mode=ro is the load-bearing part: it asks SQLite to refuse writes outright
// (SQLITE_READONLY) rather than silently taking a live writer's place, and
// it applies to every pooled connection. _txlock=deferred is the read-only
// counterpart to the writer's _txlock=immediate — a reader acquires no
// reserved lock up front. _busy_timeout=0 makes every contention surface as
// an immediate SQLITE_BUSY instead of a silent wait. Unlike internal/db's
// openReadDB, no journal_mode pragma is sent: setting it would require a
// write the read-only connection cannot perform.
//
// PRAGMA query_only is defence in depth on top of mode=ro, so the pool is
// capped at one connection: a database/sql pool hands out arbitrary
// connections, and a pragma set on one of them guards only that one.
func OpenRO(ctx context.Context, dbPath string) (*sql.DB, error) {
	return openRO(ctx, fmt.Sprintf("file:%s?mode=ro&_txlock=deferred&_busy_timeout=0", dbPath))
}

// OpenImmutable is OpenRO with immutable=1: no locks, no -wal or -shm. The WAL
// is ignored and concurrent writes are not detected, so the caller must check
// that there is no pending WAL and that the store did not change.
func OpenImmutable(ctx context.Context, dbPath string) (*sql.DB, error) {
	return openRO(ctx, fmt.Sprintf("file:%s?mode=ro&immutable=1&_txlock=deferred&_busy_timeout=0", dbPath))
}

func openRO(ctx context.Context, dsn string) (*sql.DB, error) {
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("failed to open database read-only: %w", err)
	}
	db.SetMaxOpenConns(1)
	// A driver that refuses the pragma still has mode=ro behind it, so a
	// failure here is not fatal and is deliberately ignored.
	if _, err := db.ExecContext(ctx, "PRAGMA query_only = ON;"); err != nil {
		_ = err
	}
	return db, nil
}
