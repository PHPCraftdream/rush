package datadir

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// Fails if `return path, fmt.Errorf(...)` is changed to `return path, nil`.
func TestResolveProjectPointerReportsBrokenTarget(t *testing.T) {
	root := t.TempDir()
	pointer := filepath.Join(root, ".rush", projectStorePointer)
	target := filepath.Join(t.TempDir(), "removed-store")
	require.NoError(t, os.MkdirAll(filepath.Dir(pointer), 0o700))
	require.NoError(t, os.WriteFile(pointer, []byte(target+"\n"), 0o600))

	got, err := ResolveProjectPointer(root)
	require.Error(t, err)
	require.Equal(t, target, got)
	require.Contains(t, err.Error(), target)
	require.Contains(t, err.Error(), "restore the store")
	require.Contains(t, err.Error(), "--data-dir")
	require.Contains(t, err.Error(), "rush projects store project")
}

// Fails if `if err != nil { return "", "", err }` is changed to a fallback.
func TestResolveDataDirectoryPropagatesBrokenPointerBeforeCreation(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(t.TempDir(), "missing-store")
	pointer := filepath.Join(root, ".rush", projectStorePointer)
	require.NoError(t, os.MkdirAll(filepath.Dir(pointer), 0o700))
	require.NoError(t, os.WriteFile(pointer, []byte(target+"\n"), 0o600))

	_, _, err := resolveDataDirectory(root, "", "")
	require.Error(t, err)
	require.Contains(t, err.Error(), target)
	_, statErr := os.Stat(target)
	require.ErrorIs(t, statErr, os.ErrNotExist)
}

// Fails if `if err != nil { return nil, err }` is removed from MainDataDirs.
func TestMainDataDirsPropagatesBrokenPointer(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(t.TempDir(), "not-a-store")
	pointer := filepath.Join(root, ".rush", projectStorePointer)
	require.NoError(t, os.MkdirAll(filepath.Dir(pointer), 0o700))
	require.NoError(t, os.WriteFile(pointer, []byte(target+"\n"), 0o600))

	dirs, err := MainDataDirs(root)
	require.Error(t, err)
	require.Nil(t, dirs)
	require.Contains(t, err.Error(), target)

	// Fails if the flag does not end the refusal: worktrees could never be removed again.
	require.NoError(t, SetLocalStoreFlag(root, true))
	dirs, err = MainDataDirs(root)
	require.NoError(t, err)
	require.Equal(t, []string{filepath.Join(root, ".rush")}, dirs)
}

// Fails if RelinkProject's `return nil` is changed to rewrite the pointer.
func TestRelinkProjectUsesMovedPointerWhenOldStoreIsAbsent(t *testing.T) {
	projects := t.TempDir()
	t.Setenv("RUSH_PROJECT_DATA_DIR", projects)
	oldRoot := filepath.Join(t.TempDir(), "old-project")
	newRoot := t.TempDir()
	movedStore := t.TempDir()
	pointer := filepath.Join(newRoot, ".rush", projectStorePointer)
	require.NoError(t, os.MkdirAll(filepath.Dir(pointer), 0o700))
	require.NoError(t, os.WriteFile(pointer, []byte(movedStore+"\n"), 0o600))

	require.NoError(t, RelinkProject(oldRoot, newRoot))
	got, err := ResolveProjectPointer(newRoot)
	require.NoError(t, err)
	require.Equal(t, movedStore, got)
	data, readErr := os.ReadFile(pointer)
	require.NoError(t, readErr)
	require.Equal(t, []byte(movedStore+"\n"), data, "relink must leave the valid moved pointer untouched")
}

// Fails if `if !sameDir(pointed, oldData)` is removed from RelinkProject.
func TestRelinkProjectRefusesDistinctExistingStoresWithoutChangingPointer(t *testing.T) {
	projects := t.TempDir()
	t.Setenv("RUSH_PROJECT_DATA_DIR", projects)
	oldRoot := filepath.Join(t.TempDir(), "old-project")
	oldStore := filepath.Join(projects, ProjectKey(projectRoot(oldRoot)))
	movedStore := t.TempDir()
	newRoot := t.TempDir()
	pointer := filepath.Join(newRoot, ".rush", projectStorePointer)
	require.NoError(t, os.MkdirAll(oldStore, 0o700))
	require.NoError(t, os.MkdirAll(filepath.Dir(pointer), 0o700))
	before := []byte(movedStore + "\n")
	require.NoError(t, os.WriteFile(pointer, before, 0o600))

	err := RelinkProject(oldRoot, newRoot)
	require.Error(t, err)
	require.True(t, strings.Contains(err.Error(), oldStore) && strings.Contains(err.Error(), movedStore))
	after, readErr := os.ReadFile(pointer)
	require.NoError(t, readErr)
	require.Equal(t, before, after)
}

// Fails if RelinkProject's no-pointer branch no longer writes oldData.
func TestRelinkProjectKeepsNoPointerFallback(t *testing.T) {
	projects := t.TempDir()
	t.Setenv("RUSH_PROJECT_DATA_DIR", projects)
	oldRoot := filepath.Join(t.TempDir(), "old-project")
	oldStore := filepath.Join(projects, ProjectKey(projectRoot(oldRoot)))
	newRoot := t.TempDir()
	require.NoError(t, os.MkdirAll(oldStore, 0o700))

	require.NoError(t, RelinkProject(oldRoot, newRoot))
	got, err := ResolveProjectPointer(newRoot)
	require.NoError(t, err)
	require.Equal(t, oldStore, got)
}

// deployedExeForTest is a path outside the temp folder and any git checkout.
func deployedExeForTest(t *testing.T) string {
	t.Helper()
	return filepath.Join(filepath.VolumeName(t.TempDir())+string(filepath.Separator), "deployed-rush", "rush.exe")
}

// Fails if linked-worktree resolution changes its pointer-error return to fallback.
func TestLinkedWorktreeResolutionPropagatesBrokenMainPointer(t *testing.T) {
	mainRoot := t.TempDir()
	worktree := t.TempDir()
	projects := t.TempDir()
	t.Setenv("RUSH_PROJECT_DATA_DIR", projects)
	target := filepath.Join(t.TempDir(), "unavailable-main-store")
	pointer := filepath.Join(mainRoot, ".rush", projectStorePointer)
	require.NoError(t, os.MkdirAll(filepath.Dir(pointer), 0o700))
	require.NoError(t, os.WriteFile(pointer, []byte(target+"\n"), 0o600))

	restoreRedirect := setDataDirRedirectionOverride(1)
	defer restoreRedirect()
	worktreeRootCache.Store(worktree, worktree)
	defer worktreeRootCache.Delete(worktree)
	linkedWorktreeCache.Store(worktree, &linkedWorktree{mainRoot: mainRoot})
	defer linkedWorktreeCache.Delete(worktree)
	// A dev build keeps its own data in the worktree and needs no pointer.
	t.Cleanup(setOSExecutablePathForTest(deployedExeForTest(t)))

	_, _, err := defaultDataDirForWorkspace(worktree, true)
	require.Error(t, err)
	require.Contains(t, err.Error(), target)
	entries, readErr := os.ReadDir(projects)
	require.NoError(t, readErr)
	require.Empty(t, entries, "resolution must not create the user-folder store")
}

// Fails if `return "", false, fmt.Errorf(...)` becomes a success return.
func TestUserFolderCreationErrorDoesNotFallBackToLocalStore(t *testing.T) {
	root := t.TempDir()
	projectsFile := filepath.Join(t.TempDir(), "projects-is-a-file")
	require.NoError(t, os.WriteFile(projectsFile, []byte("not a directory"), 0o600))
	t.Setenv("RUSH_PROJECT_DATA_DIR", projectsFile)
	t.Setenv("RUSH_PROJECT_STORE", "1")

	dataDir, _, err := resolveDataDirectory(root, "", "")
	require.Error(t, err)
	require.Contains(t, err.Error(), filepath.Join(projectsFile, ProjectKey(projectRoot(root))))
	require.Empty(t, dataDir)
	_, statErr := os.Stat(filepath.Join(root, ".rush"))
	require.ErrorIs(t, statErr, os.ErrNotExist)
}

// Fails if `os.ErrNotExist` changes from `return "", nil` to an error.
func TestResolveProjectPointerAbsent(t *testing.T) {
	got, err := ResolveProjectPointer(t.TempDir())
	require.NoError(t, err)
	require.Empty(t, got)
}
