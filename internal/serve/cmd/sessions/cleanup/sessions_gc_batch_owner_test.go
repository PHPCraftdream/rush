package sessclean

import (
	"context"
	"testing"

	sessbatch "github.com/PHPCraftdream/rush/internal/serve/cmd/sessions/report/batch"
	"github.com/PHPCraftdream/rush/internal/session"
	"github.com/PHPCraftdream/rush/internal/store/db"
	"github.com/PHPCraftdream/rush/internal/store/message"
	"github.com/stretchr/testify/require"
)

func TestSessionsGc_KeepsAnOwnerOfFinishedBatchRows(t *testing.T) {
	a, shutdownSeed, cmd, _ := isolatedGcBatchOwnerEnv(t)
	owner := seedGcFinishedBatchOwner(t, a)
	_, err := a.DB().ExecContext(context.Background(), "UPDATE sessions SET message_count=0 WHERE id=?", owner)
	require.NoError(t, err)
	var origin string
	var messageCount int
	require.NoError(t, a.DB().QueryRowContext(context.Background(), "SELECT origin, message_count FROM sessions WHERE id=?", owner).Scan(&origin, &messageCount))
	require.Equal(t, string(message.OriginAPIService), origin, "fixture must persist API-service origin")
	require.Zero(t, messageCount, "fixture must have no messages before GC")
	var actualMessages int
	require.NoError(t, a.DB().QueryRowContext(context.Background(), "SELECT count(*) FROM messages WHERE session_id=?", owner).Scan(&actualMessages))
	require.Zero(t, actualMessages, "no messages may trigger message_count updates")
	owns, err := session.NewBatchStore(a.DB()).BatchOwnsRows(context.Background(), owner)
	require.NoError(t, err)
	require.True(t, owns, "fixture must own batch rows before GC")
	listed, err := a.Sessions.ListAll(context.Background())
	require.NoError(t, err)
	var listedOwnerFound bool
	for _, listedSession := range listed {
		if listedSession.ID == owner {
			listedOwnerFound = true
			require.Equal(t, message.OriginAPIService, listedSession.Origin, "ListAll must preserve API-service origin")
			break
		}
	}
	require.True(t, listedOwnerFound, "ListAll must return the batch owner")
	filtered := sessbatch.GcDropServiceBatchOwners(context.Background(), a, []sessbatch.GcItem{{ID: owner, Title: "gc batch fixture"}}, listed)
	require.Empty(t, filtered, "exact service-owner gate must retain this candidate before command run")
	dataDir := a.Config().Options.DataDirectory
	commandDataDir, err := cmd.Flags().GetString("data-dir")
	require.NoError(t, err)
	require.Equal(t, dataDir, commandDataDir, "GC command must target the seeded data directory")
	persisted, err := db.Connect(context.Background(), dataDir)
	require.NoError(t, err)
	persistedOwns, err := session.NewBatchStore(persisted).BatchOwnsRows(context.Background(), owner)
	require.NoError(t, err)
	require.True(t, persistedOwns, "owner batch rows must persist after seed app shutdown")
	var persistedOrigin string
	require.NoError(t, persisted.QueryRowContext(context.Background(), "SELECT origin FROM sessions WHERE id=?", owner).Scan(&persistedOrigin))
	require.Equal(t, string(message.OriginAPIService), persistedOrigin, "owner origin must persist after seed app shutdown")
	require.NoError(t, db.ReleaseConn(persisted))

	_, stderr := runGcBatchOwnerCommand(t, cmd)
	require.Contains(t, stderr, "kept session", "GC must report retaining the API-service batch owner")
	shutdownSeed()
	conn, err := db.Connect(context.Background(), dataDir)
	require.NoError(t, err)
	defer func() { _ = db.ReleaseConn(conn) }()
	ctx := context.Background()
	var sessions, rows int
	require.NoError(t, conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM sessions WHERE id = ?`, owner).Scan(&sessions))
	require.NoError(t, conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM batch_nodes WHERE owner_session_id = ?`, owner).Scan(&rows))
	require.Equal(t, 1, sessions, "the owner of finished batch rows is kept")
	require.Positive(t, rows, "and so are its batch rows")
}
