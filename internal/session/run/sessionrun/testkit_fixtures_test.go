package sessionrun

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/PHPCraftdream/rush/internal/store/db"
	"github.com/PHPCraftdream/rush/internal/store/db/dbtest"
	"github.com/PHPCraftdream/rush/internal/store/db/migrater"
	"github.com/stretchr/testify/require"
)

// newTestDB returns a database with the production migrations applied.
func newTestDB(t *testing.T) (*sql.DB, *db.Queries) {
	t.Helper()
	// Use file-based database in temp dir to avoid connection pool issues with :memory:
	// Each connection to :memory: creates a separate database; when sql.Open recycles
	// a connection (e.g., after ErrBadConn from context cancellation), data is lost.
	dbPath := filepath.Join(t.TempDir(), "test.db")
	sqlDB, err := dbtest.Open(dbPath)
	require.NoError(t, err)
	t.Cleanup(func() { sqlDB.Close() })

	require.NoError(t, migrater.Migrate(context.Background(), sqlDB))

	return sqlDB, db.New(sqlDB)
}
