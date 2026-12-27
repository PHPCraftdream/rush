// --global-dir flag plumbing: arg scanning, applyGlobalDir (env override +
// eager layout creation), and flag-beats-env precedence.
package cli

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/PHPCraftdream/rush/internal/config"
	"github.com/PHPCraftdream/rush/internal/kit/diag/audit"
	"github.com/PHPCraftdream/rush/internal/serve/cmd/cli/cmdkit"
	"github.com/stretchr/testify/require"
)

func TestGlobalDirFlagFromArgs(t *testing.T) {
	tests := []struct {
		name string
		args []string
		want string
	}{
		{name: "absent", args: []string{"run", "x"}, want: ""},
		{name: "value form", args: []string{"--global-dir", "/tmp/gd", "run"}, want: "/tmp/gd"},
		{name: "equals form", args: []string{"run", "--global-dir=/tmp/gd"}, want: "/tmp/gd"},
		{name: "single dash value form", args: []string{"-global-dir", "/tmp/gd"}, want: "/tmp/gd"},
		{name: "single dash equals form", args: []string{"-global-dir=/tmp/gd"}, want: "/tmp/gd"},
		{name: "after end-of-flags sentinel", args: []string{"run", "--", "--global-dir", "/tmp/gd"}, want: ""},
		{name: "missing value", args: []string{"--global-dir"}, want: ""},
		{name: "value looks like another flag", args: []string{"--global-dir", "--debug"}, want: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, globalDirFlagFromArgs(tt.args))
		})
	}
}

func TestApplyGlobalDir(t *testing.T) {
	// Keep home resolution away from the real user profile.
	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)
	t.Setenv("USERPROFILE", tempHome)
	t.Setenv(config.GlobalDirEnv, "")

	target := filepath.Join(tempHome, "gd-target")
	cmdkit.ApplyGlobalDir(target)

	got := os.Getenv(config.GlobalDirEnv)
	want, err := filepath.Abs(target)
	require.NoError(t, err)
	require.Equal(t, filepath.Clean(want), got)

	for _, dir := range []string{
		got,
		filepath.Join(got, "config"),
		filepath.Join(got, "data"),
		filepath.Join(got, "cache"),
	} {
		info, err := os.Stat(dir)
		require.NoError(t, err)
		require.True(t, info.IsDir())
		if runtime.GOOS != "windows" {
			require.Equal(t, os.FileMode(0o700), info.Mode().Perm())
		}
	}
}

func TestApplyGlobalDirRelativePath(t *testing.T) {
	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)
	t.Setenv("USERPROFILE", tempHome)
	t.Setenv(config.GlobalDirEnv, "")

	t.Chdir(t.TempDir())
	cmdkit.ApplyGlobalDir("relative-gd-root")

	got := os.Getenv(config.GlobalDirEnv)
	require.True(t, filepath.IsAbs(got), "env value must be made absolute: %q", got)
	require.Equal(t, filepath.Clean(got), got)
	_, err := os.Stat(filepath.Join(got, "config"))
	require.NoError(t, err)
}

func TestApplyGlobalDirFlagWinsOverEnv(t *testing.T) {
	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)
	t.Setenv("USERPROFILE", tempHome)
	t.Setenv(config.GlobalDirEnv, "")

	old := filepath.Join(t.TempDir(), "old-root")
	newRoot := filepath.Join(t.TempDir(), "new-root")
	t.Setenv(config.GlobalDirEnv, old)

	cmdkit.ApplyGlobalDir(newRoot)

	want, err := filepath.Abs(newRoot)
	require.NoError(t, err)
	require.Equal(t, filepath.Clean(want), os.Getenv(config.GlobalDirEnv))
	require.NotEqual(t, old, os.Getenv(config.GlobalDirEnv))
}

func TestApplyGlobalDirEmptyIsNoop(t *testing.T) {
	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)
	t.Setenv("USERPROFILE", tempHome)
	t.Setenv(config.GlobalDirEnv, "")

	envValue := filepath.Join(t.TempDir(), "env-only-root")
	t.Setenv(config.GlobalDirEnv, envValue)

	cmdkit.ApplyGlobalDir("")

	require.Equal(t, envValue, os.Getenv(config.GlobalDirEnv))
}

// TestSettingsPasswordPreRunBoundedForPs drives the actual pre-run hook
// with a resolved `rush ps` command: a completed check keeps its exact
// error/success semantics, a check that misses the budget fails CLOSED.
func TestSettingsPasswordPreRunBoundedForPs(t *testing.T) {
	root := NewRootCmd()
	ps, _, err := root.Find([]string{"ps"})
	require.NoError(t, err)
	// The root's persistent flags reach the subcommand only once merged.
	ps.InheritedFlags()
	require.NoError(t, ps.Flags().Set("password", "pw"))

	origCheck, origAudit, origBudget := psPasswordCheckFn, psDenialAuditFn, psPasswordCheckBudget
	defer func() {
		psPasswordCheckFn, psDenialAuditFn, psPasswordCheckBudget = origCheck, origAudit, origBudget
		config.SetProcessPassword("")
	}()

	var denials []audit.Event
	psDenialAuditFn = func(ev audit.Event) error { denials = append(denials, ev); return nil }

	t.Run("timeout fails closed", func(t *testing.T) {
		gate := make(chan struct{})
		psPasswordCheckFn = func(string) error { <-gate; return nil }
		defer close(gate)
		psPasswordCheckBudget = 0
		done := make(chan error, 1)
		go func() { done <- settingsPasswordPreRun(ps, nil) }()
		var runErr error
		select {
		case runErr = <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("bounded password check blocked beyond its budget")
		}
		require.Error(t, runErr)
		require.Contains(t, runErr.Error(), "fail closed")
		require.Len(t, denials, 1)
		require.Equal(t, "command_denied", denials[0]["kind"])
	})

	t.Run("error passthrough keeps denial semantics", func(t *testing.T) {
		sentinel := os.ErrPermission
		psPasswordCheckFn = func(string) error { return sentinel }
		psPasswordCheckBudget = time.Second
		require.ErrorIs(t, settingsPasswordPreRun(ps, nil), sentinel)
		require.Len(t, denials, 2)
		require.Equal(t, "wrong password", denials[1]["reason"])
	})

	t.Run("healthy check succeeds with no denial", func(t *testing.T) {
		psPasswordCheckFn = func(string) error { return nil }
		require.NoError(t, settingsPasswordPreRun(ps, nil))
		require.Len(t, denials, 2)
	})
}

// TestApplyGlobalDirWithoutCreate proves the eager-creation skip the ps
// dispatch relies on: the override is applied to the env, but the layout is
// NOT created.
func TestApplyGlobalDirWithoutCreate(t *testing.T) {
	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)
	t.Setenv("USERPROFILE", tempHome)
	t.Setenv(config.GlobalDirEnv, "")

	target := filepath.Join(tempHome, "gd-nocreate")
	cmdkit.ApplyGlobalDirWithoutCreate(target)

	got := os.Getenv(config.GlobalDirEnv)
	want, err := filepath.Abs(target)
	require.NoError(t, err)
	require.Equal(t, filepath.Clean(want), got)

	_, err = os.Stat(target)
	require.True(t, os.IsNotExist(err))

	cmdkit.ApplyGlobalDirWithoutCreate("")
	require.Equal(t, filepath.Clean(want), os.Getenv(config.GlobalDirEnv))
}
