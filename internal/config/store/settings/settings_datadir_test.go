package settings

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/PHPCraftdream/rush/internal/config/domains/datadir"
	"github.com/stretchr/testify/require"
)

// Fails if naturalWorkspaceSettingsPath changes its create argument from false to true.
func TestNaturalWorkspaceSettingsPathUsesProjectStoreWithoutCreatingIt(t *testing.T) {
	root := lockSourceIsolate(t)
	projects := filepath.Join(root, "projects")
	work := canonicalTempDir(t)
	t.Setenv("RUSH_PROJECT_STORE", "1")
	t.Setenv("RUSH_PROJECT_DATA_DIR", projects)
	store := filepath.Join(projects, datadir.ProjectKey(work))

	path := naturalWorkspaceSettingsPath(work)
	require.Equal(t, filepath.Join(store, "rush.json"), path)
	_, err := os.Stat(store)
	require.ErrorIs(t, err, os.ErrNotExist, "resolving the natural settings path must not create the user store")
	_, err = os.Stat(filepath.Join(work, ".rush", "project-store.json"))
	require.ErrorIs(t, err, os.ErrNotExist, "read-only lock path resolution must not install a project pointer")

	// A persisted project pointer is the actual settings store, including its Ktav slot.
	require.NoError(t, os.MkdirAll(store, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(store, "rush.ktav"), []byte("k: settings\n"), 0o600))
	pointer := filepath.Join(work, ".rush", "project-store.json")
	require.NoError(t, os.MkdirAll(filepath.Dir(pointer), 0o700))
	require.NoError(t, os.WriteFile(pointer, []byte(store+"\n"), 0o600))
	path = naturalWorkspaceSettingsPath(work)
	require.Equal(t, filepath.Join(store, "rush.ktav"), path)
}

// Fails if naturalWorkspaceSettingsPath changes `if err != nil { return "", "", err }` to fallback.
func TestNaturalWorkspaceSettingsPathFailsClosedOnBrokenPointer(t *testing.T) {
	root := lockSourceIsolate(t)
	work := canonicalTempDir(t)
	t.Setenv("RUSH_PROJECT_STORE", "1")
	t.Setenv("RUSH_PROJECT_DATA_DIR", filepath.Join(root, "projects"))
	pointer := filepath.Join(work, ".rush", "project-store.json")
	target := filepath.Join(root, "missing-store")
	require.NoError(t, os.MkdirAll(filepath.Dir(pointer), 0o700))
	require.NoError(t, os.WriteFile(pointer, []byte(target+"\n"), 0o600))

	path := naturalWorkspaceSettingsPath(work)
	require.Empty(t, path, "unavailable natural stores must not become a relative workspace settings path")
	_, statErr := os.Stat(target)
	require.ErrorIs(t, statErr, os.ErrNotExist)
}
