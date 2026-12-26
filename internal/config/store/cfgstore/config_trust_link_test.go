package cfgstore

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/PHPCraftdream/rush/internal/kit/sys/platform"
	"github.com/stretchr/testify/require"
)

// A config file that does not exist yet is recognized through a junction
// (a symlink outside Windows).
func TestIsConfigFileThroughLinkedDirectory(t *testing.T) {
	workspace := t.TempDir()
	link := filepath.Join(t.TempDir(), "alias")
	if runtime.GOOS == "windows" {
		out, err := platform.Command(t.Context(), "cmd", "/c", "mklink", "/J", link, workspace).CombinedOutput()
		require.NoError(t, err, string(out))
	} else {
		require.NoError(t, os.Symlink(workspace, link))
	}
	store := NewLibraryStore(&Config{}, workspace)

	require.True(t, store.IsConfigFile(filepath.Join(link, ".mcp.json")))
}

// uncLink makes link point at another host without opening it: os.Symlink
// would stat the target.
func uncLink(t *testing.T, link, file string) {
	t.Helper()
	if runtime.GOOS != "windows" {
		t.Skip("UNC paths are Windows-specific")
	}
	target := `\\rush-test.invalid\share\` + file
	if out, err := platform.Command(t.Context(), "cmd", "/c", "mklink", link, target).CombinedOutput(); err != nil {
		t.Skipf("skipping: symlink creation unavailable: %s", out)
	}
}

// The guard runs before the write is authorized, so a config candidate linked
// to another host is never opened.
func TestIsConfigFileNeverOpensNetworkLinkedCandidate(t *testing.T) {
	workspace, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	link := filepath.Join(workspace, ".mcp.json")
	uncLink(t, link, "servers.json")
	local := filepath.Join(workspace, "rush.json")
	require.NoError(t, os.WriteFile(local, []byte("{}"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(workspace, "notes.txt"), []byte("x"), 0o600))
	store := NewLibraryStore(&Config{}, workspace)
	var opened []string
	store.statFile = func(path string) (os.FileInfo, error) {
		opened = append(opened, strings.ToLower(path))
		return os.Stat(path)
	}

	require.False(t, store.IsConfigFile("notes.txt"))
	require.Contains(t, opened, strings.ToLower(local))
	require.NotContains(t, opened, strings.ToLower(link))
}
