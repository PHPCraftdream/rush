//go:build linux || darwin || freebsd || netbsd || openbsd || dragonfly || solaris

package regularopen

import (
	"context"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"
)

// Revert-check: dropping both IsRegular checks of OpenRegularOSFile opens the
// FIFO and fails this test.
func TestOpenRegularFileRejectsUnixFIFOWithoutBlocking(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "pipe")
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Skipf("FIFO unavailable: %v", err)
	}
	_, err := OpenRegularOSFile(context.Background(), path)
	require.Error(t, err)
	require.False(t, os.IsNotExist(err), "FIFO should be rejected as nonregular")
}
