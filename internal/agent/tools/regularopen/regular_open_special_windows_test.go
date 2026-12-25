//go:build windows

package regularopen

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// Revert-check: dropping both IsRegular checks of OpenRegularOSFile opens the
// directory and fails this test.
func TestOpenRegularFileRejectsWindowsNonregularPath(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	_, err := OpenRegularOSFile(context.Background(), filepath.Join(dir, "missing-parent", "file"))
	require.Error(t, err)
	_, err = OpenRegularOSFile(context.Background(), dir)
	require.Error(t, err)
	_, err = OpenRegularOSFile(context.Background(), "NUL")
	require.Error(t, err, "reserved device paths must fail closed before any read")
}
