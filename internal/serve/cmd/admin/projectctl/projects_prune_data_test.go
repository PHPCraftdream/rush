package projectctl

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/PHPCraftdream/rush/internal/app/projects"
	"github.com/PHPCraftdream/rush/internal/config/domains/datadir"
	"github.com/stretchr/testify/require"
)

func pruneTestEnv(t *testing.T) (string, string) {
	t.Helper()
	projectEnv(t)
	base := t.TempDir()
	dataRoot := filepath.Join(base, "project-data")
	require.NoError(t, os.Mkdir(dataRoot, 0o700))
	t.Setenv("RUSH_PROJECT_DATA_DIR", dataRoot)
	return base, dataRoot
}

func pruneMetadata(t *testing.T, root string) []byte {
	t.Helper()
	data, err := json.Marshal(struct {
		MainRoot string `json:"main_root"`
	}{root})
	require.NoError(t, err)
	return data
}

func centralPruneFixture(t *testing.T, parent, dataRoot, name string, metadata []byte) (string, string) {
	t.Helper()
	root := filepath.Join(parent, name)
	require.NoError(t, os.MkdirAll(root, 0o700))
	store := filepath.Join(dataRoot, datadir.ProjectKey(root))
	require.NoError(t, os.Mkdir(store, 0o700))
	if metadata != nil {
		require.NoError(t, os.WriteFile(filepath.Join(store, "project.json"), metadata, 0o600))
	}
	require.NoError(t, os.WriteFile(filepath.Join(store, "payload"), []byte("data"), 0o600))
	require.NoError(t, projects.Register(root, store))
	require.NoError(t, os.RemoveAll(root))
	return root, store
}

func runPruneTestCommand(t *testing.T, out io.Writer, args ...string) error {
	t.Helper()
	cmd := NewProjectsCmd()
	cmd.SilenceUsage = true // as the root command does
	cmd.SetOut(out)
	cmd.SetErr(io.Discard)
	cmd.SetArgs(args)
	return cmd.Execute()
}

func compactPruneOutput(text string) string {
	return strings.Join(strings.Fields(text), " ")
}

// TestProjectsPrunePreviewDataHint breaks if preview omits the --data removal hint.
func TestProjectsPrunePreviewDataHint(t *testing.T) {
	base, dataRoot := pruneTestEnv(t)
	projectParent := filepath.Join(base, "projects")
	require.NoError(t, os.Mkdir(projectParent, 0o700))
	root := filepath.Join(projectParent, "gone")
	centralPruneFixture(t, projectParent, dataRoot, "gone", pruneMetadata(t, root))

	for _, args := range [][]string{{"prune"}, {"prune", "--data"}} {
		out := new(bytes.Buffer)
		require.NoError(t, runPruneTestCommand(t, out, args...))
		require.Contains(t, compactPruneOutput(out.String()), "would remove 1 of 1 registrations; run with --yes --data to remove eligible central stores")
	}
}

// TestProjectsPruneRejectsUnverifiedCentralStores breaks if PreviewCentralStorePrune fails to report invalid metadata as an error.
func TestProjectsPruneRejectsUnverifiedCentralStores(t *testing.T) {
	for _, tc := range []struct {
		name         string
		metadata     func(*testing.T, string) []byte
		linkMetadata bool
		errorText    string
	}{
		{name: "missing", metadata: func(*testing.T, string) []byte { return nil }, errorText: "undecidable central store"},
		{name: "malformed", metadata: func(*testing.T, string) []byte { return []byte("{") }, errorText: "read central store metadata"},
		{name: "mismatched", metadata: func(t *testing.T, _ string) []byte { return pruneMetadata(t, filepath.Join(t.TempDir(), "other")) }, errorText: "mismatched project metadata"},
		{name: "metadata-symlink", metadata: func(t *testing.T, root string) []byte { return pruneMetadata(t, root) }, linkMetadata: true, errorText: "central store metadata"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base, dataRoot := pruneTestEnv(t)
			projectParent := filepath.Join(base, "projects")
			require.NoError(t, os.Mkdir(projectParent, 0o700))
			root := filepath.Join(projectParent, "gone")
			_, store := centralPruneFixture(t, projectParent, dataRoot, "gone", tc.metadata(t, root))
			if tc.linkMetadata {
				metadata := filepath.Join(store, "project.json")
				target := filepath.Join(base, "metadata")
				require.NoError(t, os.WriteFile(target, pruneMetadata(t, root), 0o600))
				require.NoError(t, os.Remove(metadata))
				if err := os.Symlink(target, metadata); err != nil {
					t.Skipf("no symbolic links here: %v", err)
				}
			}
			preview := new(bytes.Buffer)
			err := runPruneTestCommand(t, preview, "prune")
			require.Error(t, err)
			require.ErrorContains(t, err, tc.errorText)
			require.Equal(t, "would remove 0 of 1 registrations", compactPruneOutput(preview.String()))
			removed := new(bytes.Buffer)
			err = runPruneTestCommand(t, removed, "prune", "--yes", "--data")
			require.Error(t, err)
			require.ErrorContains(t, err, tc.errorText)
			require.Equal(t, "removed 0 of 1 registrations", compactPruneOutput(removed.String()))
			require.DirExists(t, store)
			rows, err := projects.List()
			require.NoError(t, err)
			require.Len(t, rows, 1)
		})
	}
}

// TestProjectsPruneRejectsLinksOutsideAndLocalStores breaks if pruneTreeBytes stops rejecting a named symlink in a central store.
func TestProjectsPruneRejectsLinksOutsideAndLocalStores(t *testing.T) {
	t.Run("link", func(t *testing.T) {
		base, dataRoot := pruneTestEnv(t)
		projectParent := filepath.Join(base, "projects")
		require.NoError(t, os.Mkdir(projectParent, 0o700))
		root := filepath.Join(projectParent, "gone")
		_, store := centralPruneFixture(t, projectParent, dataRoot, "gone", pruneMetadata(t, root))
		outside := filepath.Join(base, "outside")
		require.NoError(t, os.WriteFile(outside, []byte("outside"), 0o600))
		link := filepath.Join(store, "linked")
		if err := os.Symlink(outside, link); err != nil {
			t.Skipf("no symbolic links here: %v", err)
		}
		preview := new(bytes.Buffer)
		err := runPruneTestCommand(t, preview, "prune")
		require.Error(t, err)
		require.ErrorContains(t, err, "store contains link")
		require.ErrorContains(t, err, link)
		require.Equal(t, "would remove 0 of 1 registrations", compactPruneOutput(preview.String()))
		removed := new(bytes.Buffer)
		err = runPruneTestCommand(t, removed, "prune", "--yes", "--data")
		require.Error(t, err)
		require.ErrorContains(t, err, "store contains link")
		require.ErrorContains(t, err, link)
		require.Equal(t, "removed 0 of 1 registrations", compactPruneOutput(removed.String()))
		require.FileExists(t, outside)
		require.FileExists(t, link)
		require.DirExists(t, store)
	})

	t.Run("store symlink", func(t *testing.T) {
		base, dataRoot := pruneTestEnv(t)
		projectParent := filepath.Join(base, "projects")
		require.NoError(t, os.Mkdir(projectParent, 0o700))
		root := filepath.Join(projectParent, "gone")
		_, store := centralPruneFixture(t, projectParent, dataRoot, "gone", pruneMetadata(t, root))
		target := filepath.Join(base, "outside-store")
		require.NoError(t, os.Mkdir(target, 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(target, "project.json"), pruneMetadata(t, root), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(target, "payload"), []byte("outside"), 0o600))
		require.NoError(t, os.RemoveAll(store))
		if err := os.Symlink(target, store); err != nil {
			t.Skipf("no symbolic links here: %v", err)
		}
		preview := new(bytes.Buffer)
		previewErr := runPruneTestCommand(t, preview, "prune")
		require.Error(t, previewErr)
		require.ErrorContains(t, previewErr, "central store path contains a link or non-directory")
		require.ErrorContains(t, previewErr, store)
		require.Equal(t, "would remove 0 of 1 registrations", compactPruneOutput(preview.String()))
		removed := new(bytes.Buffer)
		removedErr := runPruneTestCommand(t, removed, "prune", "--yes", "--data")
		require.Error(t, removedErr)
		require.ErrorContains(t, removedErr, "central store path contains a link or non-directory")
		require.ErrorContains(t, removedErr, store)
		require.Equal(t, "removed 0 of 1 registrations", compactPruneOutput(removed.String()))
		info, err := os.Lstat(store)
		require.NoError(t, err)
		require.NotZero(t, info.Mode()&os.ModeSymlink)
		require.FileExists(t, filepath.Join(target, "payload"))
		rows, err := projects.List()
		require.NoError(t, err)
		require.Len(t, rows, 1)
	})

	t.Run("outside-data", func(t *testing.T) {
		base, _ := pruneTestEnv(t)
		root := filepath.Join(base, "project")
		outside := filepath.Join(base, "outside-data")
		require.NoError(t, os.Mkdir(root, 0o700))
		require.NoError(t, os.Mkdir(outside, 0o700))
		payload := filepath.Join(outside, "keep")
		require.NoError(t, os.WriteFile(payload, []byte("data"), 0o600))
		require.NoError(t, projects.Register(root, outside))
		require.NoError(t, os.RemoveAll(root))
		out := new(bytes.Buffer)
		require.NoError(t, runPruneTestCommand(t, out, "prune", "--yes", "--data"))
		require.Equal(t, "removed 0 of 1 registrations", compactPruneOutput(out.String()))
		require.FileExists(t, payload)
		rows, err := projects.List()
		require.NoError(t, err)
		require.Len(t, rows, 1)
	})

	t.Run("local-store", func(t *testing.T) {
		base, dataRoot := pruneTestEnv(t)
		projectParent := filepath.Join(base, "projects")
		require.NoError(t, os.Mkdir(projectParent, 0o700))
		root := filepath.Join(projectParent, "live")
		require.NoError(t, os.Mkdir(root, 0o700))
		require.NoError(t, datadir.SetLocalStoreFlag(root, true))
		store := filepath.Join(dataRoot, datadir.ProjectKey(root))
		require.NoError(t, os.Mkdir(store, 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(store, "project.json"), pruneMetadata(t, root), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(store, "payload"), []byte("data"), 0o600))
		require.NoError(t, projects.Register(root, store))
		out := new(bytes.Buffer)
		require.NoError(t, runPruneTestCommand(t, out, "prune", "--yes", "--data"))
		require.Equal(t, "removed 0 of 1 registrations", compactPruneOutput(out.String()))
		require.DirExists(t, root)
		require.DirExists(t, store)
	})
}

// TestProjectsPrunePlainRegistrationOutput breaks if plain registration output changes.
func TestProjectsPrunePlainRegistrationOutput(t *testing.T) {
	projectEnv(t)
	base := t.TempDir()
	root := filepath.Join(base, "gone")
	data := filepath.Join(base, "gone-data")
	require.NoError(t, os.Mkdir(root, 0o700))
	require.NoError(t, os.Mkdir(data, 0o700))
	require.NoError(t, projects.Register(root, data))
	require.NoError(t, os.RemoveAll(root))
	require.NoError(t, os.RemoveAll(data))

	out := new(bytes.Buffer)
	require.NoError(t, runPruneTestCommand(t, out, "prune", "--yes"))
	require.Equal(t, "removed "+root+" removed 1 of 1 registrations", compactPruneOutput(out.String()))
}

// TestProjectsPrunePreservesSharedAndRelinkedStores breaks if PreviewCentralStorePrune returns an error for a non-sibling relink pointer.
func TestProjectsPrunePreservesSharedAndRelinkedStores(t *testing.T) {
	t.Run("shared-registration", func(t *testing.T) {
		base, dataRoot := pruneTestEnv(t)
		projectParent := filepath.Join(base, "projects")
		require.NoError(t, os.Mkdir(projectParent, 0o700))
		root := filepath.Join(projectParent, "gone")
		_, store := centralPruneFixture(t, projectParent, dataRoot, "gone", pruneMetadata(t, root))
		live := filepath.Join(projectParent, "live")
		require.NoError(t, os.Mkdir(live, 0o700))
		require.NoError(t, projects.Register(live, store))
		out := new(bytes.Buffer)
		require.NoError(t, runPruneTestCommand(t, out, "prune", "--yes", "--data"))
		compact := compactPruneOutput(out.String())
		require.Contains(t, compact, "kept "+root+": store is shared with registration")
		require.Contains(t, compact, "removed 0 of 2 registrations")
		require.DirExists(t, store)
		rows, err := projects.List()
		require.NoError(t, err)
		require.Len(t, rows, 2)
	})

	t.Run("pointer-registration", func(t *testing.T) {
		base, dataRoot := pruneTestEnv(t)
		projectParent := filepath.Join(base, "projects")
		require.NoError(t, os.Mkdir(projectParent, 0o700))
		root := filepath.Join(projectParent, "gone")
		_, store := centralPruneFixture(t, projectParent, dataRoot, "gone", pruneMetadata(t, root))
		pointed := store
		live := filepath.Join(base, "live")
		require.NoError(t, os.Mkdir(live, 0o700))
		liveData := filepath.Join(base, "live-data")
		require.NoError(t, os.Mkdir(liveData, 0o700))
		require.NoError(t, os.Mkdir(filepath.Join(live, ".rush"), 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(live, ".rush", "project-store.json"), []byte(pointed+"\n"), 0o600))
		require.NoError(t, projects.Register(live, liveData))
		out := new(bytes.Buffer)
		require.NoError(t, runPruneTestCommand(t, out, "prune", "--yes", "--data"))
		compact := compactPruneOutput(out.String())
		require.Contains(t, compact, "kept "+root+": store is pointed to by registration")
		require.Contains(t, compact, "removed 0 of 2 registrations")
		require.DirExists(t, store)
		rows, err := projects.List()
		require.NoError(t, err)
		require.Len(t, rows, 2)
	})

	t.Run("relinked-pointer", func(t *testing.T) {
		base, dataRoot := pruneTestEnv(t)
		projectParent := filepath.Join(base, "projects")
		require.NoError(t, os.Mkdir(projectParent, 0o700))
		oldRoot := filepath.Join(projectParent, "old")
		_, store := centralPruneFixture(t, projectParent, dataRoot, "old", pruneMetadata(t, oldRoot))
		newRoot := filepath.Join(base, "moved")
		require.NoError(t, os.Mkdir(newRoot, 0o700))
		require.NoError(t, runPruneTestCommand(t, io.Discard, "relink", oldRoot, newRoot))
		pointed, err := datadir.ResolveProjectPointer(newRoot)
		require.NoError(t, err)
		require.Equal(t, store, pointed)
		out := new(bytes.Buffer)
		require.NoError(t, runPruneTestCommand(t, out, "prune", "--yes", "--data"))
		compact := compactPruneOutput(out.String())
		require.Contains(t, compact, "kept "+oldRoot+": project store was relinked")
		require.Contains(t, compact, "removed 0 of 1 registrations")
		require.DirExists(t, store)
		rows, err := projects.List()
		require.NoError(t, err)
		require.Len(t, rows, 1)
	})

	t.Run("leftover-removing-store", func(t *testing.T) {
		base, dataRoot := pruneTestEnv(t)
		projectParent := filepath.Join(base, "projects")
		require.NoError(t, os.Mkdir(projectParent, 0o700))
		root := filepath.Join(projectParent, "gone")
		_, store := centralPruneFixture(t, projectParent, dataRoot, "gone", pruneMetadata(t, root))
		marker := filepath.Join(dataRoot, ".removing-"+filepath.Base(store))
		require.NoError(t, os.Rename(store, marker))
		preview := new(bytes.Buffer)
		require.NoError(t, runPruneTestCommand(t, preview, "prune"))
		require.Equal(t, "would remove 0 of 1 registrations", compactPruneOutput(preview.String()))
		require.NotContains(t, preview.String(), marker)
		require.DirExists(t, marker)
		kept := new(bytes.Buffer)
		require.NoError(t, runPruneTestCommand(t, kept, "prune", "--yes"))
		require.Equal(t, "removed 0 of 1 registrations", compactPruneOutput(kept.String()))
		require.DirExists(t, marker)
		rows, err := projects.List()
		require.NoError(t, err)
		require.Len(t, rows, 1)
		removed := new(bytes.Buffer)
		require.NoError(t, runPruneTestCommand(t, removed, "prune", "--yes", "--data"))
		require.Equal(t, "removed 1 of 1 registrations", compactPruneOutput(removed.String()))
		require.NoDirExists(t, marker)
		rows, err = projects.List()
		require.NoError(t, err)
		require.Empty(t, rows)
	})
}

// TestProjectsPruneProtectsRegisteredWorkingPath breaks if a registered work path inside the store does not block prune.
func TestProjectsPruneProtectsRegisteredWorkingPath(t *testing.T) {
	for _, late := range []bool{false, true} {
		name := "preview"
		if late {
			name = "recheck"
		}
		t.Run(name, func(t *testing.T) {
			base, dataRoot := pruneTestEnv(t)
			parent := filepath.Join(base, "projects")
			require.NoError(t, os.Mkdir(parent, 0o700))
			root := filepath.Join(parent, "gone")
			_, store := centralPruneFixture(t, parent, dataRoot, "gone", pruneMetadata(t, root))
			nested := filepath.Join(store, "scratch")
			require.NoError(t, os.Mkdir(nested, 0o700))
			payload := filepath.Join(nested, "keep.txt")
			require.NoError(t, os.WriteFile(payload, []byte("working project"), 0o600))
			registerNested := func() error {
				return projects.Register(nested, filepath.Join(base, "nested-data"))
			}
			if !late {
				require.NoError(t, registerNested())
				out := new(bytes.Buffer)
				require.NoError(t, runPruneTestCommand(t, out, "prune", "--yes", "--data"))
				require.Contains(t, compactPruneOutput(out.String()), "store contains registered working path "+nested)
				require.FileExists(t, payload)
				return
			}
			writer := &pruneCheckingActionWriter{action: registerNested}
			require.NoError(t, runPruneTestCommand(t, writer, "prune", "--yes", "--data"))
			compact := compactPruneOutput(writer.output.String())
			require.Contains(t, compact, "kept "+root+": store contains registered working path "+nested)
			require.Contains(t, compact, "removed 0 of 1 registrations")
			require.FileExists(t, payload)
			rows, err := projects.List()
			require.NoError(t, err)
			require.Len(t, rows, 2)
		})
	}
}

// TestProjectsPruneKeepsUncertainVolume breaks if confirmedMissingPath ignores a mismatched registered volume identity.
func TestProjectsPruneKeepsUncertainVolume(t *testing.T) {
	base, dataRoot := pruneTestEnv(t)
	projectParent := filepath.Join(base, "projects")
	require.NoError(t, os.Mkdir(projectParent, 0o700))
	root := filepath.Join(projectParent, "gone")
	_, store := centralPruneFixture(t, projectParent, dataRoot, "gone", pruneMetadata(t, root))
	rows, err := projects.List()
	require.NoError(t, err)
	require.Len(t, rows, 1)
	rows[0].PathVolumeID = "unavailable-recorded-volume"
	require.NoError(t, projects.Save(&projects.ProjectList{Projects: rows}))
	out := new(bytes.Buffer)
	require.NoError(t, runPruneTestCommand(t, out, "prune", "--yes"))
	require.Equal(t, "removed 0 of 1 registrations", compactPruneOutput(out.String()))
	require.DirExists(t, store)
	rows, err = projects.List()
	require.NoError(t, err)
	require.Len(t, rows, 1)
}

type restoringCheckingWriter struct {
	roots  map[string]string
	checks []string
	output bytes.Buffer
}

func (w *restoringCheckingWriter) Write(p []byte) (int, error) {
	text := string(p)
	_, _ = w.output.Write(p)
	if !strings.HasPrefix(text, "checking\t") {
		return len(p), nil
	}
	fields := strings.Split(strings.TrimSpace(text), "\t")
	root, ok := w.roots[fields[1]]
	if !ok {
		return len(p), fmt.Errorf("unknown checking store %q", fields[1])
	}
	if err := os.Mkdir(root, 0o700); err != nil {
		return len(p), err
	}
	w.checks = append(w.checks, root)
	return len(p), fmt.Errorf("injected checking failure for %s", filepath.Base(root))
}

// TestProjectsPruneRechecksAllCandidates breaks if pruneRun skips checking writes before PruneCentralStores.
func TestProjectsPruneRechecksAllCandidates(t *testing.T) {
	base, dataRoot := pruneTestEnv(t)
	projectParent := filepath.Join(base, "projects")
	require.NoError(t, os.Mkdir(projectParent, 0o700))
	roots := make(map[string]string)
	for _, name := range []string{"first", "second"} {
		root := filepath.Join(projectParent, name)
		_, store := centralPruneFixture(t, projectParent, dataRoot, name, pruneMetadata(t, root))
		roots[store] = root
	}
	writer := &restoringCheckingWriter{roots: roots}
	err := runPruneTestCommand(t, writer, "prune", "--yes", "--data")
	require.Error(t, err)
	require.Len(t, writer.checks, 2)
	require.Contains(t, err.Error(), "injected checking failure for first")
	require.Contains(t, err.Error(), "injected checking failure for second")
	require.Equal(t, 2, strings.Count(compactPruneOutput(writer.output.String()), "project path is no longer confirmed missing"))
	require.Equal(t, 2, strings.Count(writer.output.String(), "checking\t"))
	require.Contains(t, compactPruneOutput(writer.output.String()), "removed 0 of 2 registrations")
	for store, root := range roots {
		require.DirExists(t, root)
		require.DirExists(t, store)
	}
	rows, listErr := projects.List()
	require.NoError(t, listErr)
	require.Len(t, rows, 2)
}

type pruneCheckingActionWriter struct {
	action func() error
	output bytes.Buffer
	checks int
}

func (w *pruneCheckingActionWriter) Write(p []byte) (int, error) {
	_, _ = w.output.Write(p)
	if strings.HasPrefix(string(p), "checking\t") {
		w.checks++
		if err := w.action(); err != nil {
			return 0, err
		}
	}
	return len(p), nil
}

// TestProjectsPruneKeepsOverlappingRegistrations breaks if prunePathsOverlap returns true only for equal paths.
func TestProjectsPruneKeepsOverlappingRegistrations(t *testing.T) {
	for _, tc := range []struct {
		name    string
		pointer bool
		nested  bool
	}{
		{name: "data-nested", nested: true},
		{name: "data-ancestor"},
		{name: "pointer-nested", pointer: true, nested: true},
		{name: "pointer-ancestor", pointer: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base, dataRoot := pruneTestEnv(t)
			parent := filepath.Join(base, "projects")
			require.NoError(t, os.Mkdir(parent, 0o700))
			root := filepath.Join(parent, "gone")
			_, store := centralPruneFixture(t, parent, dataRoot, "gone", pruneMetadata(t, root))
			shared := dataRoot
			if tc.nested {
				shared = filepath.Join(store, "nested")
				require.NoError(t, os.Mkdir(shared, 0o700))
			}
			live := filepath.Join(base, "live")
			liveData := filepath.Join(base, "live-data")
			require.NoError(t, os.Mkdir(live, 0o700))
			require.NoError(t, os.Mkdir(liveData, 0o700))
			if tc.pointer {
				require.NoError(t, os.Mkdir(filepath.Join(live, ".rush"), 0o700))
				require.NoError(t, os.WriteFile(filepath.Join(live, ".rush", "project-store.json"), []byte(shared+"\n"), 0o600))
			} else {
				liveData = shared
			}
			require.NoError(t, projects.Register(live, liveData))
			out := new(bytes.Buffer)
			require.NoError(t, runPruneTestCommand(t, out, "prune", "--yes", "--data"))
			reason := "store is shared with registration"
			if tc.pointer {
				reason = "store is pointed to by registration"
			}
			compact := compactPruneOutput(out.String())
			require.Contains(t, compact, "kept "+root+": "+reason)
			require.Contains(t, compact, "removed 0 of 2 registrations")
			require.DirExists(t, store)
			rows, err := projects.List()
			require.NoError(t, err)
			require.Len(t, rows, 2)
		})
	}
}

// TestProjectsPruneRecoversPartialRemovingStores breaks if pruneRun skips candidates with Removing=true.
func TestProjectsPruneRecoversPartialRemovingStores(t *testing.T) {
	for _, empty := range []bool{false, true} {
		name := "metadata-and-residual"
		if empty {
			name = "empty-last-step"
		}
		t.Run(name, func(t *testing.T) {
			base, dataRoot := pruneTestEnv(t)
			parent := filepath.Join(base, "projects")
			require.NoError(t, os.Mkdir(parent, 0o700))
			root := filepath.Join(parent, "gone")
			_, store := centralPruneFixture(t, parent, dataRoot, "gone", pruneMetadata(t, root))
			require.NoError(t, os.WriteFile(filepath.Join(store, "residual"), []byte("leftover"), 0o600))
			marker := filepath.Join(dataRoot, ".removing-"+filepath.Base(store))
			require.NoError(t, os.Rename(store, marker))
			require.NoError(t, os.Remove(filepath.Join(marker, "payload")))
			if empty {
				require.NoError(t, os.Remove(filepath.Join(marker, "residual")))
				require.NoError(t, os.Remove(filepath.Join(marker, "project.json")))
				entries, err := os.ReadDir(marker)
				require.NoError(t, err)
				require.Empty(t, entries)
			} else {
				require.FileExists(t, filepath.Join(marker, "project.json"))
				require.FileExists(t, filepath.Join(marker, "residual"))
			}
			preview := new(bytes.Buffer)
			require.NoError(t, runPruneTestCommand(t, preview, "prune"))
			require.Equal(t, "would remove 0 of 1 registrations", compactPruneOutput(preview.String()))
			out := new(bytes.Buffer)
			require.NoError(t, runPruneTestCommand(t, out, "prune", "--yes", "--data"))
			require.Equal(t, "removed 1 of 1 registrations", compactPruneOutput(out.String()))
			require.NoDirExists(t, marker)
			rows, err := projects.List()
			require.NoError(t, err)
			require.Empty(t, rows)
		})
	}
}

// A failed deletion keeps project.json, so the next run can finish it.
// Revert-check: delete the entries of the store in the order of the directory.
func TestProjectsPruneFailedDeletionIsFinishedByTheNextRun(t *testing.T) {
	base, dataRoot := pruneTestEnv(t)
	parent := filepath.Join(base, "projects")
	root := filepath.Join(parent, "gone")
	_, store := centralPruneFixture(t, parent, dataRoot, "gone", pruneMetadata(t, root))
	marker := filepath.Join(dataRoot, ".removing-"+filepath.Base(store))
	stuck := filepath.Join(store, "zz-stuck")
	require.NoError(t, os.Mkdir(stuck, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(stuck, "file"), []byte("x"), 0o600))
	release := blockDeletion(t, stuck, filepath.Join(marker, "zz-stuck"))

	out := new(bytes.Buffer)
	require.Error(t, runPruneTestCommand(t, out, "prune", "--yes", "--data"))
	rows, err := projects.List()
	require.NoError(t, err)
	require.Len(t, rows, 1, "the registration stays until the data is gone")
	left := marker
	if runtime.GOOS == "windows" {
		left = store // the open file already refuses the rename
	}
	require.FileExists(t, filepath.Join(left, "project.json"))

	release()
	out.Reset()
	require.NoError(t, runPruneTestCommand(t, out, "prune", "--yes", "--data"), out.String())
	require.NoDirExists(t, marker)
	require.NoDirExists(t, store)
}

// blockDeletion makes the content of dir undeletable until release is called:
// an open file on Windows, a read-only folder elsewhere.
func blockDeletion(t *testing.T, dir, renamed string) (release func()) {
	t.Helper()
	if runtime.GOOS == "windows" {
		f, err := os.Open(filepath.Join(dir, "file"))
		require.NoError(t, err)
		return func() { require.NoError(t, f.Close()) }
	}
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	require.NoError(t, os.Chmod(dir, 0o500))
	return func() { require.NoError(t, os.Chmod(renamed, 0o700)) }
}

// The registered path of the nested project goes through a link and no longer
// exists after the rename of an interrupted run.
// Revert-check: use filepath.EvalSymlinks alone in pruneCanonicalPath.
func TestProjectsPruneKeepsNestedDataBehindALinkAfterAnInterruptedRun(t *testing.T) {
	base, dataRoot := pruneTestEnv(t)
	parent := filepath.Join(base, "projects")
	root := filepath.Join(parent, "gone")
	_, store := centralPruneFixture(t, parent, dataRoot, "gone", pruneMetadata(t, root))
	alias := filepath.Join(base, "alias")
	if err := os.Symlink(dataRoot, alias); err != nil {
		t.Skipf("no symbolic links here: %v", err)
	}
	require.NoError(t, os.Mkdir(filepath.Join(store, "nested"), 0o700))
	live := filepath.Join(base, "live")
	require.NoError(t, os.Mkdir(live, 0o700))
	require.NoError(t, projects.Register(live, filepath.Join(alias, filepath.Base(store), "nested")))
	marker := filepath.Join(dataRoot, ".removing-"+filepath.Base(store))
	require.NoError(t, os.Rename(store, marker))

	out := new(bytes.Buffer)
	require.NoError(t, runPruneTestCommand(t, out, "prune", "--yes", "--data"))
	require.Contains(t, compactPruneOutput(out.String()), "store is shared with registration")
	require.DirExists(t, filepath.Join(marker, "nested"))
}

// Revert-check: return every error of ResolveProjectPointer.
func TestProjectsPruneIgnoresABrokenPointerOfAnotherProject(t *testing.T) {
	base, dataRoot := pruneTestEnv(t)
	parent := filepath.Join(base, "projects")
	root := filepath.Join(parent, "gone")
	_, store := centralPruneFixture(t, parent, dataRoot, "gone", pruneMetadata(t, root))
	live := filepath.Join(base, "live")
	require.NoError(t, os.MkdirAll(filepath.Join(live, ".rush"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(live, ".rush", "project-store.json"), []byte(filepath.Join(base, "no-such-store")+"\n"), 0o600))
	require.NoError(t, projects.Register(live, filepath.Join(live, ".rush")))
	out := new(bytes.Buffer)
	require.NoError(t, runPruneTestCommand(t, out, "prune", "--yes", "--data"))
	require.NoDirExists(t, store)
	require.DirExists(t, live)
}

// Revert-check: refuse a link anywhere above the common folder.
func TestProjectsPruneWorksBelowALinkedHome(t *testing.T) {
	base, dataRoot := pruneTestEnv(t)
	alias := filepath.Join(t.TempDir(), "home")
	if err := os.Symlink(base, alias); err != nil {
		t.Skipf("no symbolic links here: %v", err)
	}
	linked := filepath.Join(alias, filepath.Base(dataRoot))
	t.Setenv("RUSH_PROJECT_DATA_DIR", linked)
	parent := filepath.Join(alias, "projects")
	root := filepath.Join(parent, "gone")
	_, store := centralPruneFixture(t, parent, linked, "gone", pruneMetadata(t, filepath.Join(datadir.CanonicalPath(parent), "gone")))
	require.Equal(t, filepath.Join(parent, "gone"), root)
	require.NoError(t, runPruneTestCommand(t, new(bytes.Buffer), "prune", "--yes", "--data"))
	require.NoDirExists(t, store)
}

// TestProjectsPruneRejectsNonemptyRemovingStoreWithoutMetadata breaks if partial stores without metadata are discarded.
func TestProjectsPruneRejectsNonemptyRemovingStoreWithoutMetadata(t *testing.T) {
	base, dataRoot := pruneTestEnv(t)
	parent := filepath.Join(base, "projects")
	require.NoError(t, os.Mkdir(parent, 0o700))
	_, store := centralPruneFixture(t, parent, dataRoot, "gone", nil)
	marker := filepath.Join(dataRoot, ".removing-"+filepath.Base(store))
	require.NoError(t, os.Rename(store, marker))
	payload := filepath.Join(marker, "payload")

	for _, args := range [][]string{{"prune"}, {"prune", "--yes", "--data"}} {
		out := new(bytes.Buffer)
		err := runPruneTestCommand(t, out, args...)
		require.Error(t, err)
		require.ErrorContains(t, err, "undecidable central store")
		require.FileExists(t, payload)
		data, readErr := os.ReadFile(payload)
		require.NoError(t, readErr)
		require.Equal(t, []byte("data"), data)
		require.Contains(t, compactPruneOutput(out.String()), "of 1 registrations")
	}
	rows, err := projects.List()
	require.NoError(t, err)
	require.Len(t, rows, 1)
}

// TestProjectsPruneKeepsLateBusyAndRelink breaks if PruneCentralStores appends a late reason to problems instead of kept.
func TestProjectsPruneKeepsLateBusyAndRelink(t *testing.T) {
	for _, relink := range []bool{false, true} {
		name := "busy"
		if relink {
			name = "relinked"
		}
		t.Run(name, func(t *testing.T) {
			base, dataRoot := pruneTestEnv(t)
			parent := filepath.Join(base, "projects")
			require.NoError(t, os.Mkdir(parent, 0o700))
			root := filepath.Join(parent, "gone")
			_, store := centralPruneFixture(t, parent, dataRoot, "gone", pruneMetadata(t, root))
			writer := &pruneCheckingActionWriter{}
			if relink {
				writer.action = func() error {
					return os.WriteFile(filepath.Join(store, ".project-store-relinked"), []byte("relinked\n"), 0o600)
				}
			} else {
				writer.action = func() error {
					hosts := filepath.Join(store, "hosts")
					if err := os.Mkdir(hosts, 0o700); err != nil {
						return err
					}
					return os.WriteFile(filepath.Join(hosts, "late-entry"), []byte("busy"), 0o600)
				}
			}
			err := runPruneTestCommand(t, writer, "prune", "--yes", "--data")
			require.NoError(t, err)
			require.Equal(t, 1, writer.checks)
			reason := "busy: unrecognized host entry"
			if relink {
				reason = "project store was relinked"
			}
			compact := compactPruneOutput(writer.output.String())
			require.Contains(t, compact, "kept "+root+": "+reason)
			require.Contains(t, compact, "removed 0 of 1 registrations")
			require.DirExists(t, store)
			rows, listErr := projects.List()
			require.NoError(t, listErr)
			require.Len(t, rows, 1)
		})
	}
}

// TestProjectsPruneReportsUnreadableProjectFolders breaks if PreviewCentralStorePrune skips every Lstat error.
func TestProjectsPruneReportsUnreadableProjectFolders(t *testing.T) {
	base, dataRoot := pruneTestEnv(t)
	parent := filepath.Join(base, "parent")
	root := filepath.Join(parent, "gone")
	require.NoError(t, os.Mkdir(parent, 0o700))
	require.NoError(t, os.Mkdir(root, 0o700))
	store := filepath.Join(dataRoot, datadir.ProjectKey(root))
	require.NoError(t, os.Mkdir(store, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(store, "project.json"), pruneMetadata(t, root), 0o600))
	require.NoError(t, projects.Register(root, store))
	require.NoError(t, os.Remove(root))
	require.NoError(t, os.Remove(parent))
	require.NoError(t, os.WriteFile(parent, []byte("not a directory"), 0o600))
	if _, err := os.Lstat(root); errors.Is(err, os.ErrNotExist) {
		t.Skip("platform reports ENOTDIR as not-exist for Lstat")
	}
	for _, args := range [][]string{{"prune"}, {"prune", "--yes", "--data"}} {
		out := new(bytes.Buffer)
		err := runPruneTestCommand(t, out, args...)
		require.Error(t, err)
		require.ErrorContains(t, err, "unreadable project folder "+root)
		require.Contains(t, compactPruneOutput(out.String()), "of 1 registrations")
	}
	rows, err := projects.List()
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.DirExists(t, store)
}
