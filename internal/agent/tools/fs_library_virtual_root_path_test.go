package tools

import (
	"path/filepath"
	"testing"

	"github.com/PHPCraftdream/rush/internal/agent/tools/fs"

	"github.com/stretchr/testify/require"
)

func TestRejectRealDiskUnderLibraryVirtualRootBoundaries(t *testing.T) {
	root := LibraryVirtualRoot

	require.Error(t, fs.RejectRealDiskUnderLibraryVirtualRoot(OSDisk(), root))
	require.Error(t, fs.RejectRealDiskUnderLibraryVirtualRoot(OSDisk(), filepath.Join(root, "child")))
	require.NoError(t, fs.RejectRealDiskUnderLibraryVirtualRoot(OSDisk(), root+"-sibling"))

	// The real-disk sentinel guard must not alter a caller-owned provider.
	require.NoError(t, fs.RejectRealDiskUnderLibraryVirtualRoot(&fakeDisk{}, filepath.Join(root, "child")))
}

// External callers and the SDK fixture assign LibraryVirtualRoot directly:
// the fs guard must follow that assignment, not its own package copy.
func TestRejectRealDiskUnderLibraryVirtualRootFollowsRootAssignment(t *testing.T) {
	previous := LibraryVirtualRoot
	root := t.TempDir()
	LibraryVirtualRoot = root
	t.Cleanup(func() { LibraryVirtualRoot = previous })

	require.Error(t, fs.RejectRealDiskUnderLibraryVirtualRoot(OSDisk(), filepath.Join(root, "child")))
	require.NoError(t, fs.RejectRealDiskUnderLibraryVirtualRoot(OSDisk(), previous))
}
