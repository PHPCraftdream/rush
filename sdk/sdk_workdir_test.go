package sdk_test

// Regression tests for Open's WorkingDir handling: it stays a required
// parameter (no default/fallback to process cwd or a temp dir), but a
// directory that does not exist yet is created rather than rejected —
// the common case of a host provisioning a fresh per-tenant workspace
// before ever calling Open on it.

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/PHPCraftdream/rush/sdk"
	"github.com/stretchr/testify/require"
)

func isolateGlobalConfigForWorkdirTest(t *testing.T) {
	t.Helper()
	isolationTmp := t.TempDir()
	t.Setenv("XDG_DATA_HOME", isolationTmp)
	t.Setenv("RUSH_GLOBAL_DATA", isolationTmp)
	isolationConfigDir := filepath.Join(isolationTmp, "config")
	require.NoError(t, os.MkdirAll(isolationConfigDir, 0o755))
	t.Setenv("XDG_CONFIG_HOME", isolationConfigDir)
	t.Setenv("RUSH_GLOBAL_CONFIG", isolationConfigDir)
	t.Setenv("RUSH_PROVIDER_CACHE_ONLY", "1")
}

func TestOpen_CreatesWorkingDirWhenMissing(t *testing.T) {
	isolateGlobalConfigForWorkdirTest(t)

	parent := t.TempDir()
	workDir := filepath.Join(parent, "fresh-tenant-workspace")
	if _, err := os.Stat(workDir); !os.IsNotExist(err) {
		t.Fatalf("precondition: %q must not exist yet", workDir)
	}

	client, err := sdk.Open(context.Background(), sdk.Options{WorkingDir: workDir})
	require.NoError(t, err)
	require.NotNil(t, client)
	t.Cleanup(func() { _ = client.Close() })

	info, statErr := os.Stat(workDir)
	require.NoError(t, statErr, "Open must create the missing working directory")
	require.True(t, info.IsDir())
}

func TestOpen_RejectsWorkingDirThatIsAFile(t *testing.T) {
	isolateGlobalConfigForWorkdirTest(t)

	parent := t.TempDir()
	filePath := filepath.Join(parent, "not-a-directory")
	require.NoError(t, os.WriteFile(filePath, []byte("x"), 0o644))

	_, err := sdk.Open(context.Background(), sdk.Options{WorkingDir: filePath})
	require.Error(t, err)
	require.Contains(t, err.Error(), "is not a directory")
}

func TestOpen_RequiresWorkingDir(t *testing.T) {
	isolateGlobalConfigForWorkdirTest(t)

	_, err := sdk.Open(context.Background(), sdk.Options{})
	require.Error(t, err)
	require.Contains(t, err.Error(), "Options.WorkingDir is required")
}

func TestOpen_RefusesBrokenProjectPointer(t *testing.T) {
	isolateGlobalConfigForWorkdirTest(t)
	workDir := t.TempDir()
	t.Setenv("RUSH_PROJECT_STORE", "1")
	t.Setenv("RUSH_PROJECT_DATA_DIR", filepath.Join(t.TempDir(), "projects"))
	target := filepath.Join(t.TempDir(), "missing-store")
	pointer := filepath.Join(workDir, ".rush", "project-store.json")
	require.NoError(t, os.MkdirAll(filepath.Dir(pointer), 0o700))
	require.NoError(t, os.WriteFile(pointer, []byte(target+"\n"), 0o600))

	// Fails if `if err != nil { return nil, fmt.Errorf(...) }` is removed from openApplication.
	_, err := sdk.Open(context.Background(), sdk.Options{WorkingDir: workDir})
	require.Error(t, err)
	require.Contains(t, err.Error(), target)
}

func TestOpen_ExplicitDataDirBypassesBrokenProjectPointer(t *testing.T) {
	isolateGlobalConfigForWorkdirTest(t)
	workDir := t.TempDir()
	t.Setenv("RUSH_PROJECT_STORE", "1")
	t.Setenv("RUSH_PROJECT_DATA_DIR", filepath.Join(t.TempDir(), "projects"))
	target := filepath.Join(t.TempDir(), "missing-store")
	pointer := filepath.Join(workDir, ".rush", "project-store.json")
	require.NoError(t, os.MkdirAll(filepath.Dir(pointer), 0o700))
	require.NoError(t, os.WriteFile(pointer, []byte(target+"\n"), 0o600))
	explicit := filepath.Join(t.TempDir(), "explicit-store")

	// Fails if openApplication changes `config.Init(workDir, o.DataDir, ...)` to pass an empty DataDir.
	client, err := sdk.Open(context.Background(), sdk.Options{WorkingDir: workDir, DataDir: explicit})
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })
	require.FileExists(t, filepath.Join(explicit, "rush_store_v1.db"))
}
