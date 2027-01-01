package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"charm.land/fang/v2"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/exec/watchdog"
	"github.com/PHPCraftdream/rush/internal/app"
	"github.com/PHPCraftdream/rush/internal/config"
	"github.com/stretchr/testify/require"
)

func TestCommandErrorHandlerSettingsLockHint(t *testing.T) {
	var styles fang.Styles
	var got bytes.Buffer
	path := `C:\Users\user\AppData\Rush\rush.ktav`
	locked := &config.ErrSettingsLockUnrecognized{Path: path}
	commandErrorHandler(&got, styles, locked)
	require.Contains(t, got.String(), path)
	require.Contains(t, got.String(), "remove sync_rev by hand and run rush lock again")

	got.Reset()
	root := t.TempDir()
	for _, key := range []string{"RUSH_GLOBAL_DATA", "XDG_DATA_HOME"} {
		t.Setenv(key, filepath.Join(root, key))
	}
	for _, key := range []string{"RUSH_GLOBAL_CONFIG", "XDG_CONFIG_HOME"} {
		t.Setenv(key, filepath.Join(root, key))
	}
	dataDir := filepath.Join(root, "isolated-global")
	t.Setenv("RUSH_GLOBAL_DATA", dataDir)
	require.NoError(t, os.MkdirAll(dataDir, 0o700))
	lockFile := filepath.Join(dataDir, "rush.json")
	fixture := `{"sync_rev":"` + config.HashPassword("known-password") + `"}`
	require.NoError(t, os.WriteFile(lockFile, []byte(fixture), 0o600))
	wrongPassword := config.CheckPasswordAgainstDisk("not-the-password")
	require.ErrorIs(t, wrongPassword, config.ErrWrongPassword)
	commandErrorHandler(&got, styles, wrongPassword)
	require.NotContains(t, got.String(), "remove sync_rev")
}

// Revert-check: printing "\\n" after a waiter line in newLockListCmd.
func TestLockListEndsWaiterLinesWithNewline(t *testing.T) {
	temp := t.TempDir()
	for _, key := range []string{"TMPDIR", "TMP", "TEMP"} {
		t.Setenv(key, temp)
	}
	waiters := filepath.Join(temp, "rush-locks", "build", "waiters")
	require.NoError(t, os.MkdirAll(waiters, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(waiters, "1.json"),
		[]byte(`{"pid":0,"since":"2026-01-02T03:04:05Z","command":"go test"}`), 0o600))
	broken := filepath.Join(temp, "rush-locks", "broken", "holder.json")
	require.NoError(t, os.MkdirAll(filepath.Dir(broken), 0o700))
	require.NoError(t, os.WriteFile(broken, []byte("{"), 0o600))

	cmd := newLockListCmd()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetArgs([]string{})
	require.NoError(t, cmd.Execute())
	require.Contains(t, out.String(), "command=go test\n")
	// Removing the HolderBroken branch breaks this assertion.
	require.Contains(t, strings.Join(strings.Fields(out.String()), " "), "broken BROKEN: holder record is unreadable")
	require.NotContains(t, out.String(), `\n`)
}

// Revert-check: commandErrorHandler (installed by Execute) pins plain timeout rendering and default delegation.
func TestCommandErrorHandlerTimeoutAndDefault(t *testing.T) {
	var styles fang.Styles
	timeoutErr := &app.RunTimeoutError{Cause: &watchdog.RunTimeoutCause{Duration: time.Second, Source: "--timeout"}, ResumeCommand: "rush run --role fast --session s1"}
	var got bytes.Buffer
	commandErrorHandler(&got, styles, fmt.Errorf("wrapped: %w", timeoutErr))
	require.Equal(t, "rush: run timeout 1s exceeded (source: --timeout); resume: rush run --role fast --session s1; stored work remains in the session (rush sessions show/last)\n", got.String())
	require.NotContains(t, got.String(), "ERROR")
	require.ErrorIs(t, timeoutErr, context.DeadlineExceeded)
	got.Reset()
	var want bytes.Buffer
	generic := errors.New("ordinary failure")
	fang.DefaultErrorHandler(&want, styles, generic)
	commandErrorHandler(&got, styles, generic)
	require.Equal(t, want.String(), got.String())
}
