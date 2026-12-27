package fsext

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestAtomicRewriteFileMode(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("no Unix permission bits")
	}
	for _, mode := range []os.FileMode{0o755, 0o600, 0o444} {
		path := filepath.Join(t.TempDir(), "f")
		require.NoError(t, os.WriteFile(path, []byte("old"), 0o600))
		require.NoError(t, os.Chmod(path, mode))
		require.NoError(t, AtomicRewriteFile(path, []byte("new"), 0o644))
		info, err := os.Stat(path)
		require.NoError(t, err)
		require.Equal(t, mode, info.Mode().Perm())
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		require.Equal(t, "new", string(data))
	}

	// A new file gets what a plain create gets under this umask.
	dir := t.TempDir()
	plain, created := filepath.Join(dir, "plain"), filepath.Join(dir, "created")
	require.NoError(t, os.WriteFile(plain, nil, 0o777))
	require.NoError(t, AtomicRewriteFile(created, []byte("new"), 0o777))
	want, err := os.Stat(plain)
	require.NoError(t, err)
	got, err := os.Stat(created)
	require.NoError(t, err)
	require.Equal(t, want.Mode().Perm(), got.Mode().Perm())
}
