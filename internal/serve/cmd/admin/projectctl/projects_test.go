package projectctl

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/PHPCraftdream/rush/internal/app/projects"
	"github.com/PHPCraftdream/rush/internal/config/domains/datadir"
	"github.com/PHPCraftdream/rush/internal/kit/fs/filelock"
	"github.com/PHPCraftdream/rush/internal/serve/cmd/sessions/sesskit"
	"github.com/PHPCraftdream/rush/internal/session/proc/sessionlock"
	"github.com/PHPCraftdream/rush/internal/store/db"
	"github.com/stretchr/testify/require"
)

func projectEnv(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("RUSH_GLOBAL_DIR", "")
	t.Setenv("RUSH_GLOBAL_DATA", dir)
	t.Setenv("RUSH_GLOBAL_CONFIG", dir)
}

func captureCommand(t *testing.T, args ...string) string {
	t.Helper()
	read, write, err := os.Pipe()
	require.NoError(t, err)
	old := os.Stdout
	os.Stdout = write
	cmd := NewProjectsCmd()
	cmd.SetArgs(append([]string{}, args...))
	runErr := cmd.Execute()
	os.Stdout = old
	require.NoError(t, write.Close())
	out, readErr := io.ReadAll(read)
	require.NoError(t, readErr)
	require.NoError(t, read.Close())
	require.NoError(t, runErr)
	return string(out)
}

// TestProjectsEmpty breaks if the footer appears with nothing hidden.
func TestProjectsEmpty(t *testing.T) {
	projectEnv(t)
	out := captureCommand(t)
	require.Equal(t, "No projects tracked yet.\n", out)
}

// TestProjectsJSON breaks if JSON drops missing projects or their exists flags.
func TestProjectsJSON(t *testing.T) {
	projectEnv(t)
	root := t.TempDir()
	live := filepath.Join(root, "live")
	require.NoError(t, os.Mkdir(live, 0o700))
	require.NoError(t, projects.Register(filepath.Join(root, "one"), live))
	require.NoError(t, projects.Register(filepath.Join(root, "two"), filepath.Join(root, "gone")))
	for _, args := range [][]string{{"ls", "--json"}, {"--json"}} {
		var got struct {
			Projects []struct {
				Path   string `json:"path"`
				Exists bool   `json:"exists"`
			} `json:"projects"`
		}
		require.NoError(t, json.Unmarshal([]byte(captureCommand(t, args...)), &got))
		require.Len(t, got.Projects, 2)
		seen := map[string]bool{}
		for _, row := range got.Projects {
			seen[row.Path] = row.Exists
		}
		require.True(t, seen[filepath.Join(root, "one")])
		require.False(t, seen[filepath.Join(root, "two")])
	}
}

// TestProjectsListDefaultAndHiddenAllJSON breaks if default/all listing or JSON visibility changes.
func TestProjectsListDefaultAndHiddenAllJSON(t *testing.T) {
	projectEnv(t)
	root := t.TempDir()
	live, missing := filepath.Join(root, "store"), filepath.Join(root, "missing")
	require.NoError(t, os.Mkdir(live, 0o700))
	require.NoError(t, projects.Register(filepath.Join(root, "live"), live))
	require.NoError(t, projects.Register(filepath.Join(root, "gone"), missing))
	out := captureCommand(t, "ls")
	require.Contains(t, out, filepath.Join(root, "live"))
	require.NotContains(t, out, filepath.Join(root, "gone"))
	require.Contains(t, out, "1 project(s) hidden")
	all := captureCommand(t, "ls", "--all")
	require.Contains(t, all, filepath.Join(root, "gone"))
	require.NotContains(t, all, "project(s) hidden")
	for _, args := range [][]string{{"ls", "--all", "--json"}, {"--json"}} {
		var got struct {
			Projects []struct {
				Path   string `json:"path"`
				Exists bool   `json:"exists"`
			} `json:"projects"`
		}
		require.NoError(t, json.Unmarshal([]byte(captureCommand(t, args...)), &got))
		require.Len(t, got.Projects, 2)
		found := false
		for _, row := range got.Projects {
			if row.Path == filepath.Join(root, "gone") && !row.Exists {
				found = true
			}
		}
		require.True(t, found)
	}
}

// TestProjectsDURealTreeStores breaks if store files, sidecars, nested roots, limits, or shared totals are miscounted.
func TestProjectsDURealTreeStores(t *testing.T) {
	projectEnv(t)
	data := filepath.Join(t.TempDir(), "shared")
	require.NoError(t, os.MkdirAll(data, 0o700))
	conn, err := db.Connect(context.Background(), data)
	require.NoError(t, err)
	require.NoError(t, db.ReleaseConn(conn))
	_ = db.Release(data)
	baseline := int64(0)
	for _, name := range []string{"rush_store_v1.db", "rush_store_v1.db-wal", "rush_store_v1.db-shm"} {
		info, statErr := os.Stat(filepath.Join(data, name))
		if statErr == nil {
			baseline += info.Size()
		} else if !os.IsNotExist(statErr) {
			require.NoError(t, statErr)
		}
	}
	for _, name := range []string{"tree.db", "tree.db-wal", "tree.db-shm", "tree_registry.db", "tree_registry.db-wal", "tree_registry.db-shm"} {
		path := filepath.Join(data, "trees", "TreeA", name)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
		require.NoError(t, os.WriteFile(path, []byte("12345"), 0o600))
	}
	root := t.TempDir()
	require.NoError(t, projects.Register(filepath.Join(root, "one"), data))
	require.NoError(t, projects.Register(filepath.Join(root, "two"), data))
	nested := filepath.Join(data, "nested-project")
	require.NoError(t, os.MkdirAll(nested, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(nested, "nested.bin"), []byte("nested"), 0o600))
	require.NoError(t, projects.Register(filepath.Join(root, "nested"), nested))
	logs := filepath.Join(data, "logs", "nested", "entry.log")
	require.NoError(t, os.MkdirAll(filepath.Dir(logs), 0o700))
	require.NoError(t, os.WriteFile(logs, []byte("1234567"), 0o600))
	if runtime.GOOS != "windows" {
		outside := filepath.Join(t.TempDir(), "outside")
		require.NoError(t, os.Mkdir(outside, 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(outside, "ignored"), []byte("x"), 0o600))
		require.NoError(t, os.Symlink(outside, filepath.Join(data, "linked")))
	}
	var limited duReport
	require.NoError(t, json.Unmarshal([]byte(captureCommand(t, "du", "--json", "--limit", "1")), &limited))
	require.Len(t, limited.Rows, 1)
	require.Equal(t, baseline+43, limited.Total)
	require.Equal(t, baseline+30, limited.Rows[0].Sessions)
	require.Equal(t, int64(7), limited.Rows[0].Logs)
	require.Equal(t, 1, limited.Rows[0].Trees)
	require.Equal(t, 2, limited.Rows[0].Shared)
	var unlimited duReport
	require.NoError(t, json.Unmarshal([]byte(captureCommand(t, "du", "--json")), &unlimited))
	require.Len(t, unlimited.Rows, 2)
	require.Equal(t, int64(6), unlimited.Rows[1].Rest)
	require.Equal(t, baseline+43, unlimited.Total)
	text := captureCommand(t, "du")
	lines := strings.Split(strings.TrimSpace(text), "\n")
	require.Len(t, lines, 4, text)
	require.Equal(t, []string{"SIZE", "SESSIONS", "LOGS", "OTHER", "TREES", "LAST", "USED", "PROJECT"}, strings.Fields(lines[0]))
	require.Contains(t, lines[1], sesskit.HumanBytes(baseline+37))
	require.Contains(t, lines[1], "(+1 sharing the directory)")
	require.Contains(t, lines[3], "total of 2 data directories")
}

// Breaks if measure walks the registered directory itself: a link or junction is
// not entered, and the whole store counts as empty.
func TestProjectsDUFollowsALinkedDataDirectory(t *testing.T) {
	projectEnv(t)
	root := t.TempDir()
	target, link := filepath.Join(root, "target"), filepath.Join(root, "link")
	require.NoError(t, os.MkdirAll(filepath.Join(target, "logs"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(target, "logs", "rush.log"), []byte("1234567"), 0o600))
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("no symbolic links here: %v", err)
	}
	require.NoError(t, projects.Register(filepath.Join(root, "project"), link))
	var got duReport
	require.NoError(t, json.Unmarshal([]byte(captureCommand(t, "du", "--json")), &got))
	require.Len(t, got.Rows, 1)
	require.Equal(t, int64(7), got.Total)
}

// TestProjectsTreeIDsCaseSensitive breaks if command output merges distinct POSIX tree IDs.
func TestProjectsTreeIDsCaseSensitive(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("case-insensitive filesystem")
	}
	projectEnv(t)
	root, data := t.TempDir(), t.TempDir()
	for _, id := range []string{"Tree", "tree"} {
		path := filepath.Join(data, "trees", id, "tree.db")
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
		require.NoError(t, os.WriteFile(path, []byte("x"), 0o600))
	}
	require.NoError(t, projects.Register(filepath.Join(root, "project"), data))
	var got duReport
	require.NoError(t, json.Unmarshal([]byte(captureCommand(t, "du", "--json")), &got))
	require.Len(t, got.Rows, 1)
	require.Equal(t, 2, got.Rows[0].Trees)
}

// TestProjectsDUUnreadable breaks if unreadable roots omit their permission note.
func TestProjectsDUUnreadable(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("permission behavior differs on Windows")
	}
	projectEnv(t)
	root := t.TempDir()
	data := filepath.Join(root, "locked")
	require.NoError(t, os.Mkdir(data, 0o700))
	require.NoError(t, os.Chmod(data, 0))
	if _, err := os.ReadDir(data); err == nil {
		_ = os.Chmod(data, 0o700)
		t.Skip("filesystem permits reading chmod-000 directory")
	}
	t.Cleanup(func() { _ = os.Chmod(data, 0o700) })
	require.NoError(t, projects.Register(filepath.Join(root, "project"), data))
	var got duReport
	require.NoError(t, json.Unmarshal([]byte(captureCommand(t, "du", "--json")), &got))
	require.Len(t, got.Rows, 1)
	require.NotEmpty(t, got.Rows[0].Note)
}

// TestProjectsPrunePreviewAndYes breaks if ConfirmedMissing is changed to return false.
func TestProjectsPrunePreviewAndYes(t *testing.T) {
	projectEnv(t)
	root := t.TempDir()
	gone, goneData := filepath.Join(root, "gone"), filepath.Join(root, "gone-data")
	require.NoError(t, os.Mkdir(gone, 0o700))
	require.NoError(t, os.Mkdir(goneData, 0o700))
	require.NoError(t, projects.Register(gone, goneData))
	require.NoError(t, os.RemoveAll(gone))
	require.NoError(t, os.RemoveAll(goneData))
	out := captureCommand(t, "prune")
	compact := func(text string) string { return strings.Join(strings.Fields(text), " ") }
	require.Equal(t, compact("would remove\t"+gone+"\nwould remove 1 of 1 registrations; run with --yes to remove them\n"), compact(out))
	rows, err := projects.List()
	require.NoError(t, err)
	require.Len(t, rows, 1)
	kept, data := filepath.Join(root, "new-live"), filepath.Join(root, "new-data")
	require.NoError(t, os.Mkdir(kept, 0o700))
	require.NoError(t, os.Mkdir(data, 0o700))
	require.NoError(t, projects.Register(kept, data))
	keptMissingData := filepath.Join(root, "new-missing-data")
	require.NoError(t, os.Mkdir(keptMissingData, 0o700))
	require.NoError(t, projects.Register(keptMissingData, filepath.Join(root, "missing-data")))
	removedOut := strings.Join(strings.Fields(captureCommand(t, "prune", "--yes")), " ")
	require.Equal(t, strings.Join(strings.Fields("removed\t"+gone+"\nremoved 1 of 3 registrations\n"), " "), removedOut)
	rows, err = projects.List()
	require.NoError(t, err)
	var keptPaths []string
	for _, row := range rows {
		keptPaths = append(keptPaths, row.Path)
	}
	require.ElementsMatch(t, []string{kept, keptMissingData}, keptPaths)
}

// TestProjectsPruneRemovesCentralStore breaks if preview stops showing central store evidence.
func TestProjectsPruneRemovesCentralStore(t *testing.T) {
	newStore := func(t *testing.T) (string, string) {
		t.Helper()
		projectEnv(t)
		restore := datadir.SetUserStoreDefaultForTest(true)
		t.Cleanup(restore)
		t.Setenv("RUSH_PROJECT_STORE", "1")
		base := t.TempDir()
		t.Setenv("RUSH_PROJECT_DATA_DIR", filepath.Join(base, "project-data"))
		root := filepath.Join(base, "project")
		require.NoError(t, os.Mkdir(root, 0o700))
		store, source, err := datadir.ResolveDataDirectory(root, "", "")
		require.NoError(t, err)
		require.Equal(t, datadir.DataDirSourceUserProject, source)
		conn, err := db.Connect(t.Context(), store)
		require.NoError(t, err)
		require.NoError(t, db.ReleaseConn(conn))
		require.NoError(t, os.WriteFile(filepath.Join(store, "payload"), []byte("project data"), 0o600))
		require.NoError(t, projects.Register(root, store))
		require.NoError(t, os.RemoveAll(root))
		return root, store
	}
	run := func(t *testing.T, args ...string) (string, error) {
		t.Helper()
		var out bytes.Buffer
		cmd := NewProjectsCmd()
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		cmd.SetArgs(args)
		err := cmd.Execute()
		return strings.Join(strings.Fields(out.String()), " "), err
	}
	bytesIn := func(t *testing.T, store string) int64 {
		t.Helper()
		var total int64
		err := filepath.WalkDir(store, func(path string, entry os.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if entry.IsDir() {
				return nil
			}
			info, err := entry.Info()
			if err != nil {
				return err
			}
			total += info.Size()
			return nil
		})
		require.NoError(t, err)
		return total
	}

	// Breaks if default resolution or preview output omits store size or access time.
	t.Run("default resolution and flags", func(t *testing.T) {
		root, store := newStore(t)
		rows, err := projects.List()
		require.NoError(t, err)
		require.Len(t, rows, 1)
		lastAccessed := rows[0].LastAccessed.Format("2006-01-02T15:04:05Z07:00")
		size := bytesIn(t, store)
		for _, args := range [][]string{{"prune"}, {"prune", "--data"}} {
			out, err := run(t, args...)
			require.NoError(t, err)
			require.Contains(t, out, root)
			require.Contains(t, out, store)
			require.Contains(t, out, fmt.Sprintf("%d bytes", size))
			require.Contains(t, out, lastAccessed)
			require.Contains(t, out, "rush projects relink <old> <new>")
			require.DirExists(t, store)
		}
		out, err := run(t, "prune", "--yes")
		require.NoError(t, err)
		require.Contains(t, out, fmt.Sprintf("retained %d bytes of central project data", size))
		require.Contains(t, out, "use --yes --data")
		require.DirExists(t, store)
		rows, err = projects.List()
		require.NoError(t, err)
		require.Len(t, rows, 1)
		out, err = run(t, "prune", "--yes", "--data")
		require.NoError(t, err)
		require.Contains(t, out, root)
		require.Contains(t, out, store)
		require.Contains(t, out, lastAccessed)
		require.NoDirExists(t, store)
		rows, err = projects.List()
		require.NoError(t, err)
		require.Empty(t, rows)
	})

	for _, tc := range []struct {
		name   string
		reason string
		hold   func(*testing.T, string)
	}{
		// Breaks if a held host OS lock is treated as dead.
		{name: "held host lock", reason: "live or unknown host lock", hold: func(t *testing.T, store string) {
			require.NoError(t, os.MkdirAll(filepath.Join(store, "hosts"), 0o700))
			lock, err := filelock.TryAcquireFileLock(filepath.Join(store, "hosts", "busy.lock"))
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, lock.Release()) })
		}},
		// Breaks if a host lock directory is accepted as a file lock.
		{name: "host directory", reason: "unrecognized host entry", hold: func(t *testing.T, store string) {
			require.NoError(t, os.MkdirAll(filepath.Join(store, "hosts", "busy.lock"), 0o700))
		}},
		// Breaks if a held session OS lock is treated as stale.
		{name: "held session lock", reason: "live or unreadable session lock", hold: func(t *testing.T, store string) {
			lock, err := sessionlock.TryAcquireSessionLock(store, "busy-session")
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, lock.Release()) })
		}},
		// Breaks if an actively held root lock is ignored.
		{name: "held root lock", reason: "held root lock", hold: func(t *testing.T, store string) {
			lock, err := filelock.TryAcquireFileLock(filepath.Join(store, "store.lock"))
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, lock.Release()) })
		}},
		// Breaks if an actively held tree lock is ignored.
		{name: "held tree lock", reason: "held tree lock", hold: func(t *testing.T, store string) {
			require.NoError(t, os.MkdirAll(filepath.Join(store, "trees", "TreeA"), 0o700))
			lock, err := filelock.TryAcquireFileLock(filepath.Join(store, "trees", "TreeA", "tree.lock"))
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, lock.Release()) })
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, store := newStore(t)
			tc.hold(t, store)
			out, err := run(t, "prune", "--yes", "--data")
			require.NoError(t, err)
			if tc.name == "held root lock" {
				require.True(t, strings.Contains(out, "held root lock") || strings.Contains(out, "unknown root lock"), out)
			} else {
				require.Contains(t, out, tc.reason)
			}
			require.DirExists(t, store)
			rows, err := projects.List()
			require.NoError(t, err)
			require.Len(t, rows, 1)
			require.Equal(t, root, rows[0].Path)
		})
	}

	// Breaks if one-line change restores metadata-based lock liveness.
	t.Run("session lock kernel state", func(t *testing.T) {
		t.Run("stale metadata with held lock", func(t *testing.T) {
			if runtime.GOOS == "windows" {
				t.Skip("Windows mandatory lock prevents metadata rewrite")
			}
			_, store := newStore(t)
			lock, err := sessionlock.TryAcquireSessionLock(store, "held-stale")
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, lock.Release()) })
			path := sessionlock.SessionLockPath(store, "held-stale")
			require.NoError(t, os.WriteFile(path, []byte("0\n"), 0o600))
			require.NoError(t, os.WriteFile(path+".pid", []byte("0\n"), 0o600))
			old := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
			require.NoError(t, os.Chtimes(path, old, old))
			require.NoError(t, os.Chtimes(path+".pid", old, old))
			out, err := run(t, "prune", "--yes", "--data")
			require.NoError(t, err)
			require.Contains(t, out, "live or unreadable session lock")
			require.DirExists(t, store)
		})

		t.Run("fresh unlocked file", func(t *testing.T) {
			_, store := newStore(t)
			path := sessionlock.SessionLockPath(store, "fresh-free")
			require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
			require.NoError(t, os.WriteFile(path, []byte(fmt.Sprintf("%d\n", os.Getpid())), 0o600))
			out, err := run(t, "prune", "--yes", "--data")
			require.NoError(t, err)
			require.Contains(t, out, "removed 1 of 1 registrations")
			require.NoDirExists(t, store)
		})
	})

	// Breaks if released locks or closed SQLite sidecars block deletion.
	t.Run("free locks and sqlite sidecars", func(t *testing.T) {
		_, store := newStore(t)
		for _, name := range []string{"rush_store_v1.db-wal", "rush_store_v1.db-shm"} {
			require.NoError(t, os.WriteFile(filepath.Join(store, name), []byte("closed sidecar"), 0o600))
		}
		for _, path := range []string{
			filepath.Join(store, "hosts", "free.lock"),
			filepath.Join(store, "store.lock"),
			filepath.Join(store, "trees", "TreeA", "tree.lock"),
		} {
			require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
			lock, err := filelock.TryAcquireFileLock(path)
			require.NoError(t, err)
			require.NoError(t, lock.Release())
		}
		lock, err := sessionlock.TryAcquireSessionLock(store, "free-session")
		require.NoError(t, err)
		require.NoError(t, lock.Release())
		out, err := run(t, "prune", "--yes", "--data")
		require.NoError(t, err)
		require.Contains(t, out, "removed 1 of 1 registrations")
		require.NoDirExists(t, store)
	})

	// Breaks if Windows rename failure loses the registration.
	t.Run("Windows open file blocks rename", func(t *testing.T) {
		if runtime.GOOS != "windows" {
			t.Skip("Windows rename sharing semantics")
		}
		root, store := newStore(t)
		file, err := os.Open(filepath.Join(store, "project.json"))
		require.NoError(t, err)
		defer func() { require.NoError(t, file.Close()) }()
		_, err = run(t, "prune", "--yes", "--data")
		require.Error(t, err)
		require.DirExists(t, store)
		rows, listErr := projects.List()
		require.NoError(t, listErr)
		require.Len(t, rows, 1)
		require.Equal(t, root, rows[0].Path)
	})
}

// TestProjectsPruneUnknownIdentityKeepsRegistration breaks if an empty Unix ID is changed to return true.
func TestProjectsPruneUnknownIdentityKeepsRegistration(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix-only recorded-volume semantics")
	}
	projectEnv(t)
	root := t.TempDir()
	unknown := filepath.Join(root, "never-existed")
	require.NoError(t, projects.Register(unknown, filepath.Join(root, "also-never-existed")))
	preview := strings.Join(strings.Fields(captureCommand(t, "prune")), " ")
	require.Equal(t, "would remove 0 of 1 registrations", preview)
	removed := strings.Join(strings.Fields(captureCommand(t, "prune", "--yes")), " ")
	require.Equal(t, "removed 0 of 1 registrations", removed)
	rows, err := projects.List()
	require.NoError(t, err)
	require.Len(t, rows, 1)
}

// TestProjectsPruneKeepsExistingMountpoint breaks if identity matching returns ok instead of ok && identity == registeredVolumeID.
func TestProjectsPruneKeepsExistingMountpoint(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix-only recorded-volume semantics")
	}
	projectEnv(t)
	root := t.TempDir()
	mountpoint := filepath.Join(root, "mountpoint")
	project := filepath.Join(mountpoint, "project")
	data := filepath.Join(mountpoint, "data")
	require.NoError(t, os.Mkdir(mountpoint, 0o700))
	require.NoError(t, os.Mkdir(project, 0o700))
	require.NoError(t, os.Mkdir(data, 0o700))
	require.NoError(t, projects.Register(project, data))
	rows, err := projects.List()
	require.NoError(t, err)
	rows[0].PathVolumeID = "registered-mounted-volume"
	rows[0].DataVolumeID = "registered-mounted-volume"
	require.NoError(t, projects.Save(&projects.ProjectList{Projects: rows}))
	require.NoError(t, os.RemoveAll(project))
	require.NoError(t, os.RemoveAll(data))
	preview := strings.Join(strings.Fields(captureCommand(t, "prune")), " ")
	require.Equal(t, "would remove 0 of 1 registrations", preview)
	removed := strings.Join(strings.Fields(captureCommand(t, "prune", "--yes")), " ")
	require.Equal(t, "removed 0 of 1 registrations", removed)
	rows, err = projects.List()
	require.NoError(t, err)
	require.Len(t, rows, 1)
}

// TestProjectsPruneUnreachableVolumeKeepsRegistration breaks if Windows prune removes a path after its drive becomes unavailable.
func TestProjectsPruneUnreachableVolumeKeepsRegistration(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows volume semantics")
	}
	projectEnv(t)
	var path string
	for letter := 'Z'; letter >= 'D'; letter-- {
		candidate := fmt.Sprintf("%c:\\", letter)
		if _, err := os.Stat(candidate); os.IsNotExist(err) {
			path = filepath.Join(candidate, "not-present")
			break
		}
	}
	if path == "" {
		t.Skip("no unused drive letter")
	}
	project := filepath.Join(t.TempDir(), "project")
	require.NoError(t, projects.Register(project, path))
	captureCommand(t, "prune", "--yes")
	rows, err := projects.List()
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.True(t, strings.Contains(rows[0].DataDir, path))
}
