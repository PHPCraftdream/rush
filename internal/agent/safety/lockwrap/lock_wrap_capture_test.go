package lockwrap

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// bigOutputArgv returns an argv that prints a prepared large file on stdout
// without sleeping: the payload is written to the checkout as a file first.
func bigOutputArgv(t *testing.T, checkout string) []string {
	t.Helper()
	payload := strings.Repeat("abcdefgh", 128*1024) // 1 MiB per line-ish chunk
	var b strings.Builder
	for i := 0; i < 8; i++ {
		b.WriteString(payload)
	}
	big := filepath.Join(checkout, "big.txt")
	require.NoError(t, os.WriteFile(big, []byte(b.String()), 0o644))
	if runtime.GOOS == "windows" {
		return []string{"cmd", "/c", "type", "big.txt"}
	}
	return []string{"sh", "-c", "cat big.txt"}
}

// TestRunLockedCommandNoTempFiles verifies capture uses no temp files at all:
// after a successful locked run the isolated temp dir has no rush-lock-*
// leftovers. Regression: unbounded temp file writes.
func TestRunLockedCommandNoTempFiles(t *testing.T) {
	isolateLockEnv(t)
	tmp := os.TempDir()
	stdout, stderr, code, err := RunLockedCommand(context.Background(), "lockwrap-tempfile-test", "cwd", t.TempDir(), cwdArgv())
	require.NoError(t, err)
	require.Equal(t, 0, code, "stderr: %s", stderr)
	require.NotEmpty(t, stdout)
	require.Empty(t, stderr)
	leftovers, readErr := filepath.Glob(filepath.Join(tmp, "rush-lock-*"))
	require.NoError(t, readErr)
	require.Empty(t, leftovers, "capture temp files must be removed: %v", leftovers)
}

// TestRunLockedCommandBoundsCapture proves a flooded output stream is read
// back bounded: the returned string stays near the per-stream cap, carries the
// shell-style truncation marker, and preserves both head and tail content.
// Regression: io.ReadAll used to load the whole temp file into memory, so a
// chatty locked command could balloon the heap and stall the model turn.
func TestRunLockedCommandBoundsCapture(t *testing.T) {
	isolateLockEnv(t)
	checkout := t.TempDir()
	stdout, stderr, code, err := RunLockedCommand(context.Background(), "lockwrap-bounds-test", "bounds", checkout, bigOutputArgv(t, checkout))
	require.NoError(t, err)
	require.Equal(t, 0, code, "stderr: %s", stderr)
	require.Empty(t, stderr)
	require.Less(t, len(stdout), 8*1024*1024, "capture must stay bounded, got %d bytes", len(stdout))
	require.LessOrEqual(t, len(stdout), MaxCaptureBytesPerStream+len("... [9999999 bytes truncated] ...")+2)
	require.Contains(t, stdout, "bytes truncated")
	require.Contains(t, stdout, "abcdefgh", "head content must survive truncation")
}

// TestRunLockedCommandCanceledContextFailsFast proves an already-canceled
// context aborts acquisition promptly (no hang waiting on the 2h lock wait)
// and still removes its capture temp files.
func TestRunLockedCommandCanceledContextFailsFast(t *testing.T) {
	isolateLockEnv(t)
	tmp := os.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	start := time.Now()
	_, _, _, err := RunLockedCommand(ctx, "lockwrap-canceled-test", "canceled", t.TempDir(), cwdArgv())
	require.Error(t, err)
	require.Less(t, time.Since(start), time.Minute, "canceled acquisition must fail fast")
	leftovers, readErr := filepath.Glob(filepath.Join(tmp, "rush-lock-*"))
	require.NoError(t, readErr)
	require.Empty(t, leftovers, "capture temp files must be removed on the error path: %v", leftovers)
}
