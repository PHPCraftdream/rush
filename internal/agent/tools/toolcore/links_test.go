package toolcore

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/PHPCraftdream/rush/internal/kit/dev/testguard"
	"github.com/PHPCraftdream/rush/internal/kit/fs/fsext"
	"github.com/PHPCraftdream/rush/internal/kit/sys/platform"
	"github.com/stretchr/testify/require"
)

func TestMain(m *testing.M) { testguard.Main(m) }

// linkToDir makes a junction on Windows, a symlink elsewhere.
func linkToDir(t *testing.T, target, link string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		out, err := platform.Command(t.Context(), "cmd", "/c", "mklink", "/J", link, target).CombinedOutput()
		require.NoError(t, err, string(out))
		return
	}
	require.NoError(t, os.Symlink(target, link))
}

func TestForbiddenWriteHoldsThroughLinkedDirectory(t *testing.T) {
	workspace := t.TempDir()
	realDir := filepath.Join(workspace, "real")
	require.NoError(t, os.Mkdir(realDir, 0o755))
	linkToDir(t, realDir, filepath.Join(workspace, "alias"))
	t.Setenv(ForbiddenWritesEnv, filepath.Join(realDir, "new.txt"))

	err := CheckForbiddenWriteResolved(filepath.Join(workspace, "alias", "new.txt"))

	require.ErrorContains(t, err, "forbidden by")
}

func TestIsSafeReadOnlyInFollowsJunctionOutOfRoot(t *testing.T) {
	t.Parallel()

	workspace, outside := t.TempDir(), t.TempDir()
	linkToDir(t, outside, filepath.Join(workspace, "alias"))

	require.False(t, IsSafeReadOnlyIn("git status "+filepath.ToSlash(filepath.Join(workspace, "alias", "x")), workspace, workspace),
		"a read through a junction leaving the root needs a permission")
	require.True(t, IsSafeReadOnlyIn("git status "+filepath.ToSlash(filepath.Join(workspace, "real", "x")), workspace, workspace))
}

func TestCanonicalizePathFollowsLinkedDirectory(t *testing.T) {
	t.Parallel()

	workspace, outside := t.TempDir(), t.TempDir()
	linkToDir(t, outside, filepath.Join(workspace, "alias"))
	root, err := CanonicalizePath(workspace)
	require.NoError(t, err)

	for _, path := range []string{"alias", filepath.Join("alias", "new.txt")} {
		got, err := CanonicalizePath(filepath.Join(workspace, path))
		require.NoError(t, err)
		require.False(t, fsext.HasPrefix(got, root), got)
	}
}
