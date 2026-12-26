package fs

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"unsafe"

	"github.com/PHPCraftdream/rush/internal/agent/safety/permission"
	"github.com/stretchr/testify/require"
)

// The 8.3 short-name spelling of an in-tree path must still delete in-tree
// (Windows only: the file name carries the constraint).
func TestDeleteFilesWindowsShortNameSpelling(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(dir, "sub"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "sub", "file.txt"), []byte("x"), 0o644))

	kernel32 := syscall.NewLazyDLL("kernel32.dll")
	getShort := kernel32.NewProc("GetShortPathNameW")
	long, err := syscall.UTF16PtrFromString(dir)
	require.NoError(t, err)
	buf := make([]uint16, 512)
	n, _, _ := getShort.Call(uintptr(unsafe.Pointer(long)), uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)))
	short := syscall.UTF16ToString(buf[:n])
	if n == 0 || strings.EqualFold(short, dir) {
		t.Skipf("skipping: 8.3 short names disabled on this volume (GetShortPathName returned %q)", short)
	}

	shortAbs := filepath.Join(short, "sub", "file.txt")
	tool := NewDeleteFilesTool(&deleteFilesAllowService{}, dir, "")
	resp, err := deleteFilesRun(t, tool, DeleteFilesParams{Paths: []string{shortAbs}})
	require.NoError(t, err)
	require.False(t, resp.IsError, "short-name spelling must still delete in-tree: %s", resp.Content)

	_, statErr := os.Stat(filepath.Join(dir, "sub", "file.txt"))
	require.True(t, os.IsNotExist(statErr))
	require.Equal(t, []string{"sub/file.txt"}, deleteFilesMeta(t, resp).DeletedFiles)
}

// shortSpelling returns the 8.3 spelling of dir, or skips the test on a volume
// without short names.
func shortSpelling(t *testing.T, dir string) string {
	t.Helper()
	getShort := syscall.NewLazyDLL("kernel32.dll").NewProc("GetShortPathNameW")
	long, err := syscall.UTF16PtrFromString(dir)
	require.NoError(t, err)
	buf := make([]uint16, 512)
	n, _, _ := getShort.Call(uintptr(unsafe.Pointer(long)), uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)))
	short := syscall.UTF16ToString(buf[:n])
	if n == 0 || strings.EqualFold(short, dir) {
		t.Skipf("skipping: 8.3 short names disabled on this volume (GetShortPathName returned %q)", short)
	}
	return short
}

// A configured protected path holds when the working directory is spelled with
// its 8.3 alias while the walk resolves the long name.
func TestDeleteRecursiveRefusesConfiguredDescendantsUnderShortName(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "a-rather-long-directory-name")
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "docs"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "docs", "context-note.md"), []byte("keep"), 0o644))
	short := shortSpelling(t, dir)
	ctx := permission.WithProtectedPaths(deleteFilesCtx(), []string{"docs/context-note.md"})

	targets, refusals, err := resolveDeleteTargets(ctx, short, "", []string{"docs"}, true)

	require.NoError(t, err)
	require.Empty(t, targets)
	require.Len(t, refusals, 1)
	require.Equal(t, "protected", refusals[0].Reason)
}

// A write destination takes the long name whether the file exists or not, so
// scope rules compare one spelling.
func TestResolveWriteDestinationExpandsShortNames(t *testing.T) {
	dir := filepath.Join(longTempDir(t), "a-rather-long-directory-name")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "old.txt"), []byte("x"), 0o644))
	short := shortSpelling(t, dir)

	for _, name := range []string{"old.txt", "new.txt"} {
		got, err := resolveWriteDestination(filepath.Join(short, name))
		require.NoError(t, err, name)
		require.Equal(t, filepath.Join(dir, name), got, name)
	}
}
