package history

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

type recordingDBTX struct {
	db.DBTX
	queryContextSQL    []string
	queryRowContextSQL []string
}

func (r *recordingDBTX) QueryContext(ctx context.Context, query string, args ...interface{}) (*sql.Rows, error) {
	r.queryContextSQL = append(r.queryContextSQL, query)
	return r.DBTX.QueryContext(ctx, query, args...)
}

func (r *recordingDBTX) QueryRowContext(ctx context.Context, query string, args ...interface{}) *sql.Row {
	r.queryRowContextSQL = append(r.queryRowContextSQL, query)
	return r.DBTX.QueryRowContext(ctx, query, args...)
}

// newHistoryTestDB returns a migrated database holding the given sessions.
func newHistoryTestDB(t *testing.T, sessionIDs ...string) *sql.DB {
	t.Helper()
	database := dbtest.OpenSingle(t, filepath.Join(t.TempDir(), "history.db"))
	require.NoError(t, migrater.Migrate(context.Background(), database))
	for _, id := range sessionIDs {
		_, err := database.ExecContext(context.Background(),
			`INSERT INTO sessions (id, title, created_at, updated_at) VALUES (?, ?, 1, 1)`, id, id)
		require.NoError(t, err)
	}
	return database
}

func TestListLatestSessionFilesRanksWithinSessionAndPath(t *testing.T) {
	ctx := context.Background()
	database := newHistoryTestDB(t, "requested", "other")
	for _, file := range []struct {
		id, sessionID, content string
		version, createdAt     int64
	}{
		{id: "requested-v2", sessionID: "requested", content: "latest by version", version: 2, createdAt: 100},
		{id: "requested-v1", sessionID: "requested", content: "max timestamp but older version", version: 1, createdAt: 200},
		{id: "other-v3", sessionID: "other", content: "other session", version: 3, createdAt: 300},
	} {
		_, err := database.ExecContext(ctx, `INSERT INTO files VALUES (?, ?, ?, ?, ?, ?, ?)`,
			file.id, file.sessionID, "/shared", file.content, file.version, file.createdAt, file.createdAt)
		require.NoError(t, err)
	}

	files, err := db.New(database).ListLatestSessionFiles(ctx, "requested")
	require.NoError(t, err)
	require.Len(t, files, 1)
	require.Equal(t, "requested-v2", files[0].ID)
	require.Equal(t, "latest by version", files[0].Content)
}

func TestCreateVersionUsesNextPathVersion(t *testing.T) {
	ctx := context.Background()
	database := newHistoryTestDB(t, "prior-session", "new-session")
	recorder := &recordingDBTX{DBTX: database}
	q := db.New(recorder)
	service := NewService(q, database).(*service)

	for _, tc := range []struct {
		name string
		seed []int64
		want int64
	}{
		{name: "empty", want: 0},
		{name: "one", seed: []int64{0}, want: 1},
		{name: "many", seed: []int64{0, 1, 2, 3}, want: 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := database.ExecContext(ctx, `DELETE FROM files`)
			require.NoError(t, err)
			for i, version := range tc.seed {
				_, err := database.ExecContext(ctx, `INSERT INTO files VALUES (?, ?, ?, ?, ?, ?, ?)`,
					string(rune('a'+i)), "prior-session", "/target", "content", version, i, i)
				require.NoError(t, err)
			}

			recorder.queryContextSQL = nil
			recorder.queryRowContextSQL = nil
			file, err := service.CreateVersion(ctx, "new-session", "/target", "new content")
			require.NoError(t, err)
			require.Equal(t, tc.want, file.Version)

			require.Empty(t, recorder.queryContextSQL, "CreateVersion must not fetch a list of file snapshots")
			require.Len(t, recorder.queryRowContextSQL, 1, "CreateVersion should perform one scalar lookup")
			require.Contains(t, recorder.queryRowContextSQL[0], "COALESCE(MAX(version) + 1, 0)")
			require.Contains(t, recorder.queryRowContextSQL[0], "WHERE path = ?")
		})
	}
}
