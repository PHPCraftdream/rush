package sessobs

import (
	"context"
	"database/sql"
	"testing"

	"github.com/PHPCraftdream/rush/internal/serve/cmd/cli/cmdtest"
	"github.com/PHPCraftdream/rush/internal/store/db/migrater"
	"github.com/PHPCraftdream/rush/internal/store/db/storepath"
	"github.com/stretchr/testify/require"
)

// An immutable read ignores the WAL, so one that a writer overlapped is
// repeated as an ordinary read.
//
// Revert-check: `return err` unconditionally after read in ReadStable.
func TestReadStable_RereadsWhenAWriterArrives(t *testing.T) {
	t.Parallel()

	dataDir := t.TempDir()
	t.Cleanup(func() { releaseStore(t, dataDir) })
	seedStore(t, dataDir, "stable-1", "before")
	cmdtest.CloseStoreCleanly(t, dataDir)

	var writer *sql.DB
	t.Cleanup(func() {
		if writer != nil {
			_ = writer.Close()
		}
	})
	var modes []bool
	require.NoError(t, ReadStable(storepath.ActivePath(dataDir), func(immutable bool) error {
		modes = append(modes, immutable)
		if writer != nil {
			return nil
		}
		var err error
		if writer, err = migrater.OpenDB(storepath.ActivePath(dataDir)); err != nil {
			return err
		}
		_, err = writer.ExecContext(context.Background(), `UPDATE sessions SET title = 'renamed'`)
		return err
	}))
	require.Equal(t, []bool{true, false}, modes)
}
