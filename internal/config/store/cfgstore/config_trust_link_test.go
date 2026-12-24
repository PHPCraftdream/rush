package cfgstore

import (
	"os"
	"path/filepath"
	"runtime"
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
