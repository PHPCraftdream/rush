package datadir

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/PHPCraftdream/rush/internal/kit/sys/gitcmd"
	"github.com/PHPCraftdream/rush/internal/store/db/storepath"
	"github.com/stretchr/testify/require"
)

// Breaks if projectStoreUsable accepts a store with a relink marker.
func TestUserProjectStoreMovesAsideFromRelinkedStore(t *testing.T) {
	projects := t.TempDir()
	t.Setenv("RUSH_PROJECT_DATA_DIR", projects)
	oldRoot := t.TempDir()
	newRoot := t.TempDir()
	oldStore := filepath.Join(projects, ProjectKey(oldRoot))
	require.NoError(t, os.MkdirAll(oldStore, 0o700))
	metadata, err := json.Marshal(projectStoreMetadata{MainRoot: canonicalConfigPath(oldRoot)})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(oldStore, storepath.StoreV1Filename), []byte("preserve sessions"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(oldStore, "project.json"), metadata, 0o600))

	require.NoError(t, RelinkProject(oldRoot, newRoot))
	moved, err := ResolveProjectPointer(newRoot)
	require.NoError(t, err)
	require.Equal(t, oldStore, moved)
	fresh, ok, err := userProjectDataDir(oldRoot, true)
	require.NoError(t, err)
	require.True(t, ok)
	require.NotEqual(t, oldStore, fresh)
	freshPointer, err := ResolveProjectPointer(oldRoot)
	require.NoError(t, err)
	require.Equal(t, fresh, freshPointer)
	require.FileExists(t, filepath.Join(oldStore, relinkedMarker))
	sessions, err := os.ReadFile(filepath.Join(oldStore, storepath.StoreV1Filename))
	require.NoError(t, err)
	require.Equal(t, []byte("preserve sessions"), sessions)
	preserved, err := os.ReadFile(filepath.Join(oldStore, "project.json"))
	require.NoError(t, err)
	require.Equal(t, metadata, preserved)
	freshMetadata, err := os.ReadFile(filepath.Join(fresh, "project.json"))
	require.NoError(t, err)
	require.JSONEq(t, string(metadata), string(freshMetadata))
	err = ValidateCentralStore(oldRoot, oldStore)
	require.ErrorIs(t, err, ErrRelinked)

	require.NoError(t, RelinkProject(oldRoot, newRoot), "a repeated relink is not a conflict with the new store")

	secondRoot := t.TempDir()
	secondPointer := filepath.Join(secondRoot, ".rush", projectStorePointer)
	require.NoError(t, os.MkdirAll(filepath.Dir(secondPointer), 0o700))
	require.NoError(t, os.WriteFile(secondPointer, []byte(oldStore+"\n"), 0o600))
	require.NoError(t, RelinkProject(newRoot, secondRoot))
	second, err := ResolveProjectPointer(secondRoot)
	require.NoError(t, err)
	require.Equal(t, oldStore, second, "relinking again must keep the original live store")
}

// Breaks if projectStoreUsable accepts foreign project ownership.
func TestForeignProjectJSONIsNotOverwritten(t *testing.T) {
	projects := t.TempDir()
	t.Setenv("RUSH_PROJECT_DATA_DIR", projects)
	root := t.TempDir()
	foreignRoot := t.TempDir()
	foreignStore := filepath.Join(projects, ProjectKey(root))
	require.NoError(t, os.MkdirAll(foreignStore, 0o700))
	foreignData := []byte(`{"main_root":"` + strings.ReplaceAll(canonicalConfigPath(foreignRoot), `\`, `\\`) + `"}`)
	require.NoError(t, os.WriteFile(filepath.Join(foreignStore, "project.json"), foreignData, 0o600))

	fresh, ok, err := userProjectDataDir(root, true)
	require.NoError(t, err)
	require.True(t, ok)
	require.NotEqual(t, foreignStore, fresh)
	got, err := os.ReadFile(filepath.Join(foreignStore, "project.json"))
	require.NoError(t, err)
	require.Equal(t, foreignData, got)
}

// Breaks if RelinkProject looks only at the project's first folder name.
func TestRelinkProjectFindsAlternateStoreAfterRepeatMove(t *testing.T) {
	projects := t.TempDir()
	t.Setenv("RUSH_PROJECT_DATA_DIR", projects)
	oldRoot := t.TempDir()
	firstMoved := t.TempDir()
	secondMoved := t.TempDir()
	base := filepath.Join(projects, ProjectKey(oldRoot))
	alternate := filepath.Join(projects, ProjectKey(oldRoot)+"-relinked-1")
	for _, store := range []string{base, alternate} {
		require.NoError(t, os.MkdirAll(store, 0o700))
	}
	metadata, err := json.Marshal(projectStoreMetadata{MainRoot: canonicalConfigPath(oldRoot)})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(base, "project.json"), metadata, 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(alternate, "project.json"), metadata, 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(base, relinkedMarker), []byte("moved"), 0o600))
	for _, target := range []string{firstMoved, secondMoved} {
		pointer := filepath.Join(target, ".rush", projectStorePointer)
		require.NoError(t, os.MkdirAll(filepath.Dir(pointer), 0o700))
		require.NoError(t, os.WriteFile(pointer, []byte(alternate+"\n"), 0o600))
	}
	require.NoError(t, RelinkProject(oldRoot, firstMoved))
	require.NoError(t, RelinkProject(firstMoved, secondMoved))
	got, err := ResolveProjectPointer(secondMoved)
	require.NoError(t, err)
	require.Equal(t, alternate, got)
}

// Breaks if RelinkProject writes before refusing an in-repository subdirectory.
func TestRelinkProjectRefusesGitSubdirectoryBeforeWrites(t *testing.T) {
	projects := t.TempDir()
	t.Setenv("RUSH_PROJECT_DATA_DIR", projects)
	mainRoot := t.TempDir()
	_, err := gitcmd.In(context.Background(), mainRoot, "init", "-q")
	require.NoError(t, err)
	newRoot := filepath.Join(mainRoot, "module")
	require.NoError(t, os.MkdirAll(newRoot, 0o700))
	oldRoot := t.TempDir()
	oldStore := filepath.Join(projects, ProjectKey(oldRoot))
	require.NoError(t, os.MkdirAll(oldStore, 0o700))
	metadata, err := json.Marshal(projectStoreMetadata{MainRoot: canonicalConfigPath(oldRoot)})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(oldStore, "project.json"), metadata, 0o600))

	err = RelinkProject(oldRoot, newRoot)
	require.Error(t, err)
	require.Contains(t, err.Error(), "inside git repository")
	require.Contains(t, err.Error(), "git -C")
	require.NoDirExists(t, filepath.Join(newRoot, ".rush"))
	require.NoFileExists(t, filepath.Join(oldStore, relinkedMarker))
	_, pointerErr := os.Stat(filepath.Join(mainRoot, ".rush", projectStorePointer))
	require.ErrorIs(t, pointerErr, os.ErrNotExist)
}

// Breaks if worktreeRoot returns a cached parent without checking nested .git.
func TestWorktreeRootRefreshesAfterNestedRepositoryCreation(t *testing.T) {
	outer := t.TempDir()
	_, err := gitcmd.In(context.Background(), outer, "init", "-q")
	require.NoError(t, err)
	nested := filepath.Join(outer, "module")
	require.NoError(t, os.MkdirAll(nested, 0o700))
	require.Equal(t, canonicalConfigPath(outer), worktreeRoot(nested))
	_, err = gitcmd.In(context.Background(), nested, "init", "-q")
	require.NoError(t, err)
	require.Equal(t, canonicalConfigPath(nested), worktreeRoot(nested))
}

// Breaks if the folder name stops depending on the disk alone (a random or per-process suffix).
func TestConcurrentProjectStoreCreationUsesOnePath(t *testing.T) {
	projects := t.TempDir()
	t.Setenv("RUSH_PROJECT_DATA_DIR", projects)
	root := t.TempDir()
	occupied := filepath.Join(projects, ProjectKey(root))
	require.NoError(t, os.MkdirAll(occupied, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(occupied, relinkedMarker), []byte("occupied"), 0o600))
	const contenders = 8
	paths := make(chan string, contenders)
	errs := make(chan error, contenders)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < contenders; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			path, ok, err := userProjectDataDir(root, true)
			if err != nil {
				errs <- err
				return
			}
			if !ok {
				errs <- fmt.Errorf("central store unexpectedly disabled")
				return
			}
			paths <- path
		}()
	}
	close(start)
	wg.Wait()
	close(paths)
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
	var first string
	for path := range paths {
		if first == "" {
			first = path
		}
		require.Equal(t, first, path)
	}
	require.NotEmpty(t, first)
	require.NotEqual(t, occupied, first)
	pointer, err := ResolveProjectPointer(root)
	require.NoError(t, err)
	require.Equal(t, first, pointer)
	metadata, err := os.ReadFile(filepath.Join(first, "project.json"))
	require.NoError(t, err)
	var got projectStoreMetadata
	require.NoError(t, json.Unmarshal(metadata, &got))
	require.Equal(t, canonicalConfigPath(root), got.MainRoot)
}

// Breaks if defaultDataDirForWorkspace trusts the cached parent or skips rush.json.
func TestDefaultDataDirRefreshesNestedRepoAndPreservesSettings(t *testing.T) {
	outer := t.TempDir()
	_, err := gitcmd.In(context.Background(), outer, "init", "-q")
	require.NoError(t, err)
	outerStore := t.TempDir()
	nested := filepath.Join(outer, "module")
	source := filepath.Join(nested, "src")
	nestedRush := filepath.Join(nested, ".rush")
	require.NoError(t, os.MkdirAll(source, 0o700))
	require.NoError(t, os.MkdirAll(nestedRush, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(nestedRush, "rush.json"), []byte("{}"), 0o600))
	require.NoError(t, os.MkdirAll(filepath.Join(outer, ".rush"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(outer, ".rush", projectStorePointer), []byte(outerStore+"\n"), 0o600))

	for _, key := range []string{nested, source, outer} {
		worktreeRootCache.Delete(key)
		linkedWorktreeCache.Delete(key)
	}
	t.Cleanup(func() {
		for _, key := range []string{nested, source, outer} {
			worktreeRootCache.Delete(key)
			linkedWorktreeCache.Delete(key)
		}
	})
	first, _, err := defaultDataDirForWorkspace(source, true)
	require.NoError(t, err)
	require.Equal(t, nestedRush, first, "local settings win even while the parent pointer exists")

	require.NoError(t, os.Remove(filepath.Join(nestedRush, "rush.json")))
	_, err = gitcmd.In(context.Background(), nested, "init", "-q")
	require.NoError(t, err)
	nestedStore := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(nestedRush, projectStorePointer), []byte(nestedStore+"\n"), 0o600))
	got, _, err := defaultDataDirForWorkspace(source, true)
	require.NoError(t, err)
	require.Equal(t, nestedStore, got)
}

// Breaks if defaultDataDirForWorkspace lets settings alone keep a linked worktree local.
func TestLinkedWorktreeSettingsKeepTheSharedStore(t *testing.T) {
	mainRoot := t.TempDir()
	worktree := t.TempDir()
	store := t.TempDir()
	for _, root := range []string{mainRoot, worktree} {
		require.NoError(t, os.MkdirAll(filepath.Join(root, ".rush"), 0o700))
	}
	require.NoError(t, os.WriteFile(filepath.Join(mainRoot, ".rush", projectStorePointer), []byte(store+"\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(worktree, ".rush", "rush.json"), []byte("{}"), 0o600))

	t.Cleanup(setDataDirRedirectionOverride(1))
	worktreeRootCache.Store(worktree, worktree)
	linkedWorktreeCache.Store(worktree, &linkedWorktree{mainRoot: mainRoot})
	t.Cleanup(func() {
		worktreeRootCache.Delete(worktree)
		linkedWorktreeCache.Delete(worktree)
	})
	t.Cleanup(setOSExecutablePathForTest(deployedExeForTest(t)))

	got, _, err := defaultDataDirForWorkspace(worktree, true)
	require.NoError(t, err)
	require.Equal(t, store, got)
}

// Breaks if markStoreRelinked skips a store without project.json.
func TestRelinkedStoreWithoutMetadataIsNotReused(t *testing.T) {
	projects := t.TempDir()
	t.Setenv("RUSH_PROJECT_DATA_DIR", projects)
	oldRoot := t.TempDir()
	newRoot := t.TempDir()
	oldStore := filepath.Join(projects, ProjectKey(oldRoot))
	require.NoError(t, os.MkdirAll(oldStore, 0o700))

	require.NoError(t, RelinkProject(oldRoot, newRoot))
	fresh, ok, err := userProjectDataDir(oldRoot, true)
	require.NoError(t, err)
	require.True(t, ok)
	require.NotEqual(t, oldStore, fresh)
}

// Breaks if projectStoreUsable refuses a folder another process is still creating.
func TestUnfinishedAlternateStoreIsShared(t *testing.T) {
	projects := t.TempDir()
	t.Setenv("RUSH_PROJECT_DATA_DIR", projects)
	root := t.TempDir()
	moved := filepath.Join(projects, ProjectKey(root))
	alternate := moved + "-relinked-1"
	for _, dir := range []string{moved, alternate} {
		require.NoError(t, os.MkdirAll(dir, 0o700))
	}
	require.NoError(t, os.WriteFile(filepath.Join(moved, relinkedMarker), []byte("moved"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(alternate, storepath.StoreV1Filename), []byte("sessions"), 0o600))

	got, ok, err := userProjectDataDir(root, true)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, alternate, got)
}

// Breaks if worktreeRoot returns a cached root whose .git is gone.
func TestWorktreeRootRefreshesAfterRepositoryRemoval(t *testing.T) {
	outer := t.TempDir()
	nested := filepath.Join(outer, "module")
	require.NoError(t, os.MkdirAll(nested, 0o700))
	for _, dir := range []string{outer, nested} {
		_, err := gitcmd.In(context.Background(), dir, "init", "-q")
		require.NoError(t, err)
	}
	require.True(t, sameDir(nested, worktreeRoot(nested)))
	require.NoError(t, os.RemoveAll(filepath.Join(nested, ".git")))
	require.True(t, sameDir(outer, worktreeRoot(nested)))
}
