package cmdtest

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/PHPCraftdream/rush/internal/store/db/migrater"
	"github.com/PHPCraftdream/rush/internal/store/db/storepath"
)

// CloseStoreCleanly leaves dataDir's released store as a WAL database with no
// -wal and no -shm.
func CloseStoreCleanly(t *testing.T, dataDir string) {
	t.Helper()
	path := storepath.ActivePath(dataDir)
	conn, err := migrater.OpenDB(path)
	require.NoError(t, err)
	_, err = conn.ExecContext(context.Background(), "PRAGMA wal_checkpoint(TRUNCATE)")
	require.NoError(t, err)
	require.NoError(t, conn.Close())
	require.NoFileExists(t, path+"-wal")
	require.NoFileExists(t, path+"-shm")
	header, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, []byte{2, 2}, header[18:20], "a WAL database")
}

// FileNames lists every file under dir.
func FileNames(t *testing.T, dir string) []string {
	t.Helper()
	var names []string
	require.NoError(t, filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			names = append(names, path)
		}
		return err
	}))
	return names
}
