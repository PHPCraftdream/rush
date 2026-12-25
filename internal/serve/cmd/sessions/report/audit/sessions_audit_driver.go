package sessaudit

// The read-only open itself lives in the shared session observer
// (internal/serve/cmd/sessions/sessobs), whose driver split carries the
// same build tags as internal/db so the "sqlite" driver is registered
// exactly once per build. Audit is its first consumer; `sessions list`,
// `status` and `watch` reuse the same opener.

import (
	"context"
	"database/sql"

	"github.com/PHPCraftdream/rush/internal/serve/cmd/sessions/sessobs"
)

// openAuditRO opens dbPath for reading only: mode=ro, _txlock=deferred,
// PRAGMA query_only, one pooled connection, zero busy wait — no writes, no
// journal_mode pragma. On a cleanly closed WAL database it creates -wal and
// -shm; see sessobs.ReadStable.
func openAuditRO(dbPath string) (*sql.DB, error) {
	return sessobs.OpenRO(context.Background(), dbPath)
}
