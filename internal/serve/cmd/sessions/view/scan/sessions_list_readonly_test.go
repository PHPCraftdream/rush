package sessscan

import (
	"context"
	"testing"

	"github.com/PHPCraftdream/rush/internal/serve/cmd/cli/cmdtest"
	coresession "github.com/PHPCraftdream/rush/internal/session/service"
	"github.com/PHPCraftdream/rush/internal/store/db"
	"github.com/PHPCraftdream/rush/internal/store/db/storepath"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
)

// Revert-check: `immutable := false` in sessobs.ReadStable.
func TestSessionsList_CleanStoresGetNoNewFiles(t *testing.T) {
	mainRoot, mainData, isoData, extraData := crossStoreEnv(t)
	seedStoreSession(t, mainData, "clean-main", "main", 1000, "")
	seedStoreSession(t, isoData, "clean-iso", "isolated", 1000, "")
	seedStoreSession(t, extraData, "clean-extra", "extra", 1000, "")
	for _, dir := range []string{mainData, isoData, extraData} {
		cmdtest.CloseStoreCleanly(t, dir)
	}
	before := cmdtest.FileNames(t, mainRoot)

	single := runListCapture(t, mainRoot, func(c *cobra.Command) {
		require.NoError(t, c.Flags().Set("data-dir", mainData))
	})
	require.Contains(t, single, "clean-main")
	require.Equal(t, before, cmdtest.FileNames(t, mainRoot), "single-store list")

	all := runListCapture(t, mainRoot, func(c *cobra.Command) {
		require.NoError(t, c.Flags().Set("data-dir", mainData))
		require.NoError(t, c.Flags().Set("store", extraData))
	})
	for _, id := range []string{"clean-main", "clean-iso", "clean-extra"} {
		require.Contains(t, all, id)
	}
	require.Equal(t, before, cmdtest.FileNames(t, mainRoot), "cross-store list")
}

// Revert-check: `return s.wal` as the body of storeStamp.immutableOnly.
func TestSessionsList_LiveWALShowsNewestRows(t *testing.T) {
	mainRoot, mainData, _, _ := crossStoreEnv(t)
	ctx := context.Background()
	conn, err := db.Connect(ctx, mainData)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Release(mainData) })
	_, err = conn.ExecContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)")
	require.NoError(t, err)
	_, err = coresession.NewService(db.New(conn), conn).CreateWithID(ctx, "only-in-wal", "newest")
	require.NoError(t, err)
	require.FileExists(t, storepath.ActivePath(mainData)+"-wal")

	out := runListCapture(t, mainRoot, func(c *cobra.Command) {
		require.NoError(t, c.Flags().Set("data-dir", mainData))
	})
	require.Contains(t, out, "only-in-wal")
}
