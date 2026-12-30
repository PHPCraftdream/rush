package projectctl

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/PHPCraftdream/rush/internal/config"
	"github.com/stretchr/testify/require"
)

// Fails if storeRun sets the flag before it checks the settings lock: the
// locked workspace settings would no longer be the ones in use.
func TestProjectsStoreRespectsTheSettingsLock(t *testing.T) {
	projectEnv(t)
	project := t.TempDir()
	t.Chdir(project)
	dir := filepath.Join(project, ".rush")
	require.NoError(t, os.MkdirAll(dir, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "rush.json"), []byte(`{"sync_rev":"`+config.HashPassword("secret")+`"}`), 0o600))
	config.SetProcessPassword("")
	t.Cleanup(func() { config.SetProcessPassword("") })
	flag := filepath.Join(dir, "store-local")

	cmd := NewProjectsCmd()
	cmd.SetArgs([]string{"store", "project"})
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	require.ErrorIs(t, cmd.Execute(), config.ErrSettingsLocked)
	require.NoFileExists(t, flag)

	config.SetProcessPassword("secret")
	require.Contains(t, captureCommand(t, "store", "project"), ".rush")
	require.FileExists(t, flag)
}
