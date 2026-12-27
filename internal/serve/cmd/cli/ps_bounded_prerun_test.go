// Focused tests of the ps-only bounding hooks exercised by the root
// dispatch: the settingsPasswordPreRun bounded check for the resolved
// `rush ps` command, and the eager --global-dir creation skip.
package cli

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/PHPCraftdream/rush/internal/config"
	"github.com/PHPCraftdream/rush/internal/kit/diag/audit"
	"github.com/PHPCraftdream/rush/internal/serve/cmd/cli/cmdkit"
	"github.com/stretchr/testify/require"
)

// TestSettingsPasswordPreRunBoundedForPs drives the actual pre-run hook
// with a resolved `rush ps` command: a completed check keeps its exact
// error/success semantics, a check that misses the budget fails CLOSED.
func TestSettingsPasswordPreRunBoundedForPs(t *testing.T) {
	root := NewRootCmd()
	ps, _, err := root.Find([]string{"ps"})
	require.NoError(t, err)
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
