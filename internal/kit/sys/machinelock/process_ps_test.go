package machinelock

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// A lock directory created by another user must not break ours.
func TestAcquireWithForeignLockDirectory(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the temp directory is per user on Windows")
	}
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	shared := filepath.Join(tmp, "rush-locks")
	require.NoError(t, os.Mkdir(shared, 0o755))
	other := os.Getuid() + 1
	previous := currentUID
	currentUID = func() int { return other }
	t.Cleanup(func() { currentUID = previous })

	h, err := Acquire(context.Background(), "foreign", Record{Command: "x"}, 5*time.Second)
	require.NoError(t, err)
	t.Cleanup(func() { _ = h.Release() })

	entries, err := List()
	require.NoError(t, err)
	require.Len(t, entries, 1)
	require.DirExists(t, shared+"-"+strconv.Itoa(other))
	left, err := os.ReadDir(shared)
	require.NoError(t, err)
	require.Empty(t, left)
}

func TestParsePSCPU(t *testing.T) {
	t.Parallel()
	cases := []struct {
		in   string
		want uint64
	}{
		{"0:01.23", 123},         // MM:SS.cc with fraction
		{"12:34.56", 75456},      // MM:SS.cc above one minute
		{"1:02:03.45", 372345},   // HH:MM:SS.cc
		{"2-03:04:05", 18384500}, // DD-HH:MM:SS day form
		{"0:01", 100},            // no fraction
		{"0:00.9", 90},           // single fraction digit -> tenths
		{"0:00.123", 12},         // extra precision truncated to centiseconds
		{" 0:10.5 ", 1050},       // surrounding whitespace tolerated
		{"", 0},                  // empty
		{"junk", 0},              // malformed
		{"x-01:02", 0},           // malformed day prefix
		{"1:2:3:4", 0},           // too many fields
		{"1:2:3.4:5", 0},         // fraction in the wrong field
	}
	for _, c := range cases {
		if got := parsePSCPU(c.in); got != c.want {
			t.Errorf("parsePSCPU(%q) = %d, want %d", c.in, got, c.want)
		}
	}
}
