package apprun

import (
	"bytes"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// leftoverDir is a temp dir whose removal tolerates a process still exiting in it.
func leftoverDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "leftover")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

// delayedWriter returns a shell command of a child process that holds the
// output and creates marker after about delay seconds.
func delayedWriter(t *testing.T, dir, marker string, delay int) string {
	t.Helper()
	if runtime.GOOS != "windows" {
		return fmt.Sprintf("bash -c 'sleep %d; echo x > %s'", delay, marker)
	}
	// A batch file: cmd /c cannot take the quoting inline.
	script := filepath.Join(dir, "child.cmd")
	body := fmt.Sprintf("@ping -n %d 127.0.0.1\r\n@echo x> %s\r\n@exit\r\n", delay+1, marker)
	require.NoError(t, os.WriteFile(script, []byte(body), 0o755))
	return "cmd /c " + script
}

func TestRunOnFinishHook_QuotedPathWithSpaces(t *testing.T) {
	dir := filepath.Join(leftoverDir(t), "with space")
	require.NoError(t, os.Mkdir(dir, 0o755))
	marker := filepath.Join(dir, "ran")

	RunOnFinishHook(`echo x > "`+marker+`"`, "s", "stop", 0, 0, 0)
	require.FileExists(t, marker)
}

func TestRunOnFinishHook_TimeoutKillsGrandchild(t *testing.T) {
	prev := onFinishHookTimeout
	onFinishHookTimeout = 2 * time.Second
	t.Cleanup(func() { onFinishHookTimeout = prev })
	dir := leftoverDir(t)
	marker := filepath.Join(dir, "survived")
	// The trailing command keeps the hook shell from exec-ing into the child.
	hook := delayedWriter(t, dir, marker, 10) + "&& echo done"

	start := time.Now()
	RunOnFinishHook(hook, "s", "stop", 0, 0, 0)
	require.Less(t, time.Since(start), 6*time.Second)
	// Past the child's own deadline: a survivor would have written by now.
	time.Sleep(time.Until(start.Add(14 * time.Second)))
	require.NoFileExists(t, marker)
}

func TestRunOnFinishHook_BackgroundChildHoldingOutputDoesNotBlock(t *testing.T) {
	dir := leftoverDir(t)
	marker := filepath.Join(dir, "survived")
	child := delayedWriter(t, dir, marker, 15)
	hook := child + " &"
	if runtime.GOOS == "windows" {
		hook = "start /b " + child
	}

	start := time.Now()
	RunOnFinishHook(hook, "s", "stop", 0, 0, 0)
	require.Less(t, time.Since(start), 12*time.Second)
	require.NoFileExists(t, marker, "the child must still be holding the output when the hook returns")
	// The background child is not killed on normal completion.
	require.Eventually(t, func() bool {
		_, err := os.Stat(marker)
		return err == nil
	}, 30*time.Second, 200*time.Millisecond)
}

// TestRunOnFinishHook_CaptureBounded exercises the public RunOnFinishHook
// path with output over the cap: the logged output is exactly the retained
// prefix and the rest is reported as dropped_bytes. Mutation caught
// (one line, capture.go): `keep := len(p)` would report dropped == 0 and
// fail the dropped check.
func TestRunOnFinishHook_CaptureBounded(t *testing.T) {
	prev := onFinishCaptureCap
	onFinishCaptureCap = 8
	t.Cleanup(func() { onFinishCaptureCap = prev })

	prevLogger := slog.Default()
	logOutput := &bytes.Buffer{}
	slog.SetDefault(slog.New(slog.NewTextHandler(logOutput, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prevLogger) })

	// Fixed payload: 200 'A' bytes plus one EOL (\n, or \r\n on Windows).
	line := make([]byte, 200)
	for i := range line {
		line[i] = 'A'
	}
	text := string(line)
	eol := "\n"
	if runtime.GOOS == "windows" {
		eol = "\r\n"
	}

	RunOnFinishHook("echo "+text, "s", "stop", 0, 0, 0)

	logs := logOutput.String()
	require.Contains(t, logs, `output=AAAAAAAA`, "logged output must be exactly the retained prefix")
	require.NotContains(t, logs, "output=AAAAAAAAA", "output field must end exactly at the cap")
	require.Contains(t, logs, "dropped_bytes="+strconv.Itoa(len(text)+len(eol)-8), "dropped must count exactly the bytes past the cap")
}
