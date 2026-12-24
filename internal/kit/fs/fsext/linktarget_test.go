package fsext

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestIsNetworkPath(t *testing.T) {
	t.Parallel()

	if runtime.GOOS != "windows" {
		require.False(t, IsNetworkPath(`//host/share/f`))
		return
	}
	for path, want := range map[string]bool{
		`\\host\share\f`:        true,
		`//host/share/f`:        true,
		`\\?\UNC\host\share\f`:  true,
		`\\?\C:\Windows`:        false,
		`C:\Windows`:            false,
		`relative\f`:            false,
		`\rooted-without-drive`: false,
	} {
		require.Equal(t, want, IsNetworkPath(path), path)
	}
}

func TestLinkTargetFollowsAChainOfLinks(t *testing.T) {
	t.Parallel()

	dest, links := t.TempDir(), t.TempDir()
	first, second := filepath.Join(links, "first"), filepath.Join(links, "second")
	if err := os.Symlink(dest, first); err != nil {
		t.Skipf("symlinks are unavailable: %v", err)
	}
	require.NoError(t, os.Symlink("first", second))

	target, network := LinkTarget(links, filepath.Join(second, "missing", "f"))

	require.False(t, network)
	require.Equal(t, filepath.Base(dest), filepath.Base(filepath.Dir(filepath.Dir(target))))
	require.False(t, HasPrefix(target, links), target)
}

func TestLinkTargetStopsAtALinkToAForeignHost(t *testing.T) {
	t.Parallel()

	if runtime.GOOS != "windows" {
		t.Skip("UNC paths exist on Windows only")
	}
	workspace := t.TempDir()
	link := filepath.Join(workspace, "remote")
	if err := os.Symlink(`\\rush-test.invalid\share`, link); err != nil {
		t.Skipf("symlinks are unavailable: %v", err)
	}

	target, network := LinkTarget(workspace, filepath.Join(link, "f"))

	require.True(t, network)
	require.Equal(t, `\\rush-test.invalid\share\f`, target)
}
