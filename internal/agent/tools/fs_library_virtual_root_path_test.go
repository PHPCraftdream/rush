package tools

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"charm.land/fantasy"
	"github.com/PHPCraftdream/rush/internal/agent/safety/permission"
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

func TestVirtualWritesIgnoreHostAliases(t *testing.T) {
	root := t.TempDir()
	data := t.TempDir()
	t.Setenv("RUSH_GLOBAL_DATA", data)

	realFile := filepath.Join(data, "api-tokens.ktav")
	require.NoError(t, os.WriteFile(realFile, []byte("secret"), 0o600))
	alias := filepath.Join(root, "note.txt")
	if err := os.Link(realFile, alias); err != nil {
		t.Skipf("hard links unsupported: %v", err)
	}

	disk := newFakeDisk()
	disk.putDir(root)
	disk.putFile(filepath.Join(root, "note.txt"), "old")
	scope, err := permission.BuildFolderScope(permission.FolderScopeSpec{
		WorkingDir: root,
		Entries: []permission.FolderScopeEntry{{Dir: ".", Ops: []permission.FileOp{
			permission.FileOpOverwrite,
			permission.FileOpCreate,
			permission.FileOpDelete,
		}}},
	})
	require.NoError(t, err)
	ctx := context.WithValue(t.Context(), SessionIDContextKey, "virtual")

	writeTool := NewFSWriteTool(scope, &mockPermissionService{}, &mockHistoryService{}, mockFileTrackerService{}, root, disk)
	resp, err := fsWriteRun(t, ctx, writeTool, FSWriteParams{Items: []FSWriteItem{{Path: "note.txt", Content: "new"}}})
	require.NoError(t, err)
	require.False(t, resp.IsError)
	require.Equal(t, "new", disk.FileContent(filepath.Join(root, "note.txt")))

	deleteTool := NewFSDeleteTool(scope, &mockPermissionService{}, root, disk)
	resp, err = deleteTool.Run(ctx, fantasy.ToolCall{ID: "del", Name: FSDeleteToolName, Input: `{"items":[{"path":"note.txt"}]}`})
	require.NoError(t, err)
	require.False(t, resp.IsError)
	require.False(t, disk.HasFile(filepath.Join(root, "note.txt")))
	contents, err := os.ReadFile(realFile)
	require.NoError(t, err)
	require.Equal(t, "secret", string(contents))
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
