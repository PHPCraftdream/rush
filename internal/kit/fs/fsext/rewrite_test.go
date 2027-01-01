package fsext

import (
	"errors"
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

// Mutation: replacing os.Link with os.Rename overwrites the pre-existing destination instead of returning ErrExist.
func TestAtomicCreateFileRefusesExistingDestination(t *testing.T) {
	path := filepath.Join(t.TempDir(), "created.txt")
	const existing = "user version"
	require.NoError(t, os.WriteFile(path, []byte(existing), 0o600))

	err := AtomicCreateFile(path, []byte("approved version"), 0o644)
	require.ErrorIs(t, err, os.ErrExist)
	content, readErr := os.ReadFile(path)
	require.NoError(t, readErr)
	require.Equal(t, existing, string(content))
}

// Mutation: returning the link error instead of calling createDirectly.
func TestAtomicCreateFileWithoutHardLinks(t *testing.T) {
	previous := linkFile
	linkFile = func(string, string) error { return errors.New("hard links are not supported") }
	t.Cleanup(func() { linkFile = previous })
	dir := t.TempDir()
	path := filepath.Join(dir, "created.txt")
	require.NoError(t, AtomicCreateFile(path, []byte("new"), 0o644))
	require.ErrorIs(t, AtomicCreateFile(path, []byte("newer"), 0o644), os.ErrExist)
	content, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "new", string(content))
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Len(t, entries, 1, "no temp file stays")
}
