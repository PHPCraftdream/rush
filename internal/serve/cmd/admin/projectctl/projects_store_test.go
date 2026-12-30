package projectctl

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/PHPCraftdream/rush/internal/config"
	"github.com/PHPCraftdream/rush/internal/config/domains/datadir"
	"github.com/stretchr/testify/require"
)

func TestProjectsStoreReportsBrokenPointerAndAllowsLocalSwitch(t *testing.T) {
	// Revert-check: hide the broken pointer and store inspection disguises the unresolved target.
	projectEnv(t)
	project := t.TempDir()
	t.Chdir(project)
	t.Setenv("RUSH_PROJECT_DATA_DIR", t.TempDir())
	pointer := filepath.Join(project, ".rush", "project-store.json")
	broken := filepath.Join(t.TempDir(), "gone-store")
	require.NoError(t, os.MkdirAll(filepath.Dir(pointer), 0o700))
	require.NoError(t, os.WriteFile(pointer, []byte(broken+"\n"), 0o600))

	show := NewProjectsCmd()
	show.SetArgs([]string{"store"})
	show.SilenceErrors, show.SilenceUsage = true, true
	var out strings.Builder
	show.SetOut(&out)
	require.NoError(t, show.Execute())
	require.Contains(t, out.String(), broken)
	require.Contains(t, out.String(), "Broken project store target")

	flag := filepath.Join(project, ".rush", "store-local")
	require.NoError(t, datadir.SetLocalStoreFlag(project, true))
	showLocal := NewProjectsCmd()
	showLocal.SetArgs([]string{"store"})
	showLocal.SilenceErrors, showLocal.SilenceUsage = true, true
	var localOut strings.Builder
	showLocal.SetOut(&localOut)
	require.NoError(t, showLocal.Execute())
	require.Contains(t, localOut.String(), filepath.Join(project, ".rush"))
	require.Contains(t, localOut.String(), broken)
	require.NoError(t, os.Remove(flag))

	switchStore := NewProjectsCmd()
	switchStore.SetArgs([]string{"store", "project"})
	switchStore.SilenceErrors, switchStore.SilenceUsage = true, true
	require.NoError(t, switchStore.Execute())
	require.FileExists(t, flag)
	data, err := os.ReadFile(pointer)
	require.NoError(t, err)
	require.Equal(t, broken+"\n", string(data))

	userStore := NewProjectsCmd()
	userStore.SetArgs([]string{"store", "user"})
	userStore.SilenceErrors, userStore.SilenceUsage = true, true
	require.Error(t, userStore.Execute())
	require.FileExists(t, flag)
}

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
