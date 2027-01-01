package machinelock

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestForceSafeCommand(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		argv []string
		want bool
	}{
		"go test":            {[]string{"go", "test", "./..."}, true},
		"go exe path":        {[]string{filepath.Join("opt", "go", "bin", "go.exe"), "build"}, true},
		"capm wrapper":       {[]string{"capm", "2g", "go", "test"}, true},
		"env and capm":       {[]string{"env", "GOMEMLIMIT=700MiB", "capm", "3g", "go", "vet"}, true},
		"golangci-lint":      {[]string{"golangci-lint", "run"}, true},
		"cargo":              {[]string{"capc", "10", "cargo", "clippy"}, true},
		"unknown program":    {[]string{"psql", "-f", "migrate.sql"}, false},
		"shell":              {[]string{"sh", "-c", "go test"}, false},
		"sleep":              {[]string{"sleep", "30"}, false},
		"wrapper only":       {[]string{"capm", "2g"}, false},
		"wrapper size short": {[]string{"capm"}, false},
		"empty":              {nil, false},
	} {
		require.Equal(t, tc.want, forceSafeCommand(tc.argv), name)
	}
}

func TestStuckAutoForcesKnownBuildTool(t *testing.T) {
	isolateLockEnv(t)
	exe, err := os.Executable()
	require.NoError(t, err)
	goName := "go"
	if runtime.GOOS == "windows" {
		goName += ".exe"
	}
	goCopy := filepath.Join(t.TempDir(), goName)
	body, err := os.ReadFile(exe)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(goCopy, body, 0o755))
	stderr, err := os.CreateTemp(t.TempDir(), "stderr-*")
	require.NoError(t, err)
	defer stderr.Close()
	name := "stuck-auto-tool-" + uniqueSuffix(t)
	argv := []string{goCopy, "-test.run=TestMachinelockFixtureIdle$", "-test.timeout=2m"}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_, runErr := RunWithOptions(ctx, name, Record{Command: "go fixture"}, Options{Wait: time.Second, Idle: time.Second, Grace: 200 * time.Millisecond, OnStuck: StuckAuto}, argv, os.Stdout, stderr)
	require.NoError(t, runErr)
	output := readAll(t, stderr)
	require.NotContains(t, output, "Force-kill skipped")
	var holder Record
	require.ErrorIs(t, readJSON(filepath.Join(lockDir(name), "holder.json"), &holder), os.ErrNotExist)
}

func TestStuckAutoKeepsForceRefusedForUnknownCommand(t *testing.T) {
	isolateLockEnv(t)
	name := "stuck-auto-unknown-" + uniqueSuffix(t)
	stderr, err := os.CreateTemp(t.TempDir(), "stderr-*")
	require.NoError(t, err)
	defer stderr.Close()
	argv := []string{"sh", "-c", "trap '' TERM; sleep 30 & wait"}
	if runtime.GOOS == "windows" {
		argv = []string{"cmd", "/c", "waitfor /T 60 " + strings.ReplaceAll(uniqueSuffix(t), "-", "") + " >NUL 2>&1"}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2500*time.Millisecond)
	defer cancel()
	_, runErr := RunWithOptions(ctx, name, Record{Command: "stalled process tree"}, Options{Wait: time.Second, Idle: time.Second, Grace: 100 * time.Millisecond, OnStuck: StuckAuto}, argv, os.Stdout, stderr)
	require.ErrorIs(t, runErr, context.DeadlineExceeded)
	require.Contains(t, readAll(t, stderr), "Force-kill skipped: command class is not declared --force-safe.")
	var holder Record
	require.NoError(t, readJSON(filepath.Join(lockDir(name), "holder.json"), &holder))
	forceStopPID(holder.PID)
	_ = os.Remove(filepath.Join(lockDir(name), "holder.json"))
}

// Breaking line: the awaitGroup call in stoppedExit.
func TestStuckStopHoldsLockUntilUnixDescendantExits(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("Unix process-group regression")
	}
	isolateLockEnv(t)
	shortenPoll(t)
	name := "stuck-stop-descendant-" + uniqueSuffix(t)
	dir := t.TempDir()
	pidsPath := filepath.Join(dir, "pids")
	gatePath := filepath.Join(dir, "gate")
	orderPath := filepath.Join(dir, "order")
	script := `trap 'printf "TEST_LEADER_TERM\n" >&2; exit 0' TERM
mkfifo "$1/gate"
printf '%s ' "$$" > "$1/pids"
sh -c 'trap "" TERM
printf "%s\n" "$$" >> "$1/pids"
: > "$1/ready"
printf "TEST_READY\n" >&2
IFS= read -r ignored < "$1/gate"
printf "late\n" >> "$1/order"' sh "$1" &
wait`
	ctx, cancel := context.WithCancel(context.Background())
	stderrRead, stderrWrite, err := os.Pipe()
	require.NoError(t, err)
	stderrLines := make(chan string, 8)
	go func() {
		reader := bufio.NewReader(stderrRead)
		for {
			line, readErr := reader.ReadString('\n')
			if line != "" && (strings.Contains(line, "TEST_") || strings.Contains(line, "Force-kill skipped:")) {
				stderrLines <- line
			}
			if readErr != nil {
				return
			}
		}
	}()
	firstDone := make(chan struct{})
	var firstCode int
	var firstErr error
	go func() {
		firstCode, firstErr = RunWithOptions(ctx, name, Record{Command: "gated descendant"}, Options{
			Wait: time.Second, Timeout: 2 * time.Second, Grace: 25 * time.Millisecond, OnStuck: StuckStop,
		}, []string{"sh", "-c", script, "sh", dir}, os.Stdout, stderrWrite)
		_ = stderrWrite.Close()
		close(firstDone)
	}()
	var leaderPID, descendantPID int
	var descendantKey string
	t.Cleanup(func() {
		cancel()
		gate, openErr := os.OpenFile(gatePath, os.O_RDWR, 0)
		if openErr == nil {
			_, _ = gate.Write([]byte("go\n"))
			_ = gate.Close()
		}
		select {
		case <-firstDone:
		case <-time.After(5 * time.Second):
			t.Error("first supervisor did not finish during cleanup")
		}
		_ = stderrRead.Close()
		_ = stderrWrite.Close()
	})
	awaitLine := func(want string) {
		t.Helper()
		timer := time.NewTimer(10 * time.Second)
		defer timer.Stop()
		for {
			select {
			case line := <-stderrLines:
				if strings.Contains(line, want) {
					return
				}
			case <-timer.C:
				t.Fatalf("timed out waiting for stderr marker %q", want)
			}
		}
	}
	awaitLine("TEST_READY")
	raw, err := os.ReadFile(pidsPath)
	require.NoError(t, err)
	_, err = fmt.Sscanf(string(raw), "%d %d", &leaderPID, &descendantPID)
	require.NoError(t, err)
	require.Positive(t, leaderPID)
	require.Positive(t, descendantPID)
	var keyOK bool
	descendantKey, keyOK = processStartKey(descendantPID)
	require.True(t, keyOK, "the gated helper must have a readable process start key")
	awaitLine("Force-kill skipped: command class is not declared --force-safe.")
	require.Eventually(t, func() bool { return !processAlive(leaderPID) }, 5*time.Second, 5*time.Millisecond, "the TERM-handling leader must exit")
	require.True(t, processAlive(descendantPID), "the TERM-ignoring descendant must remain alive after grace")
	if key, ok := processStartKey(descendantPID); ok {
		require.Equal(t, descendantKey, key, "the gated child PID must still identify our helper")
	}
	probe, probeErr := Acquire(context.Background(), name, Record{Command: "post-grace contender"}, 500*time.Millisecond)
	if probeErr == nil {
		require.NoError(t, probe.Release())
	}
	require.ErrorContains(t, probeErr, "timed out waiting for lock", "the lock must remain held after grace")
	require.True(t, processAlive(descendantPID), "the post-grace contender must not release the descendant")
	gate, openErr := os.OpenFile(gatePath, os.O_RDWR, 0)
	if openErr == nil {
		_, _ = gate.Write([]byte("go\n"))
		_ = gate.Close()
	}
	select {
	case <-firstDone:
	case <-time.After(5 * time.Second):
		t.Fatal("first supervisor did not finish after descendant exit")
	}
	require.NoError(t, firstErr)
	require.Zero(t, firstCode)
	require.Eventually(t, func() bool { return groupMember(leaderPID) == 0 }, 5*time.Second, 5*time.Millisecond)
	h, err := Acquire(context.Background(), name, Record{Command: "after descendant"}, time.Second)
	require.NoError(t, err, "lock should be available after the helper group is gone")
	require.NoError(t, h.Release())
	order, err := os.ReadFile(orderPath)
	require.NoError(t, err)
	require.Equal(t, "late\n", string(order))
}

// Breaking line: the updateRecord call in awaitGroup; the record then names only
// the leader, which is dead.
func TestStuckStopCanceledLeavesTheLockToALiveDescendant(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the job object ends the tree on Windows")
	}
	isolateLockEnv(t)
	shortenPoll(t)
	name := "stuck-stop-cancel-" + uniqueSuffix(t)
	pidPath := filepath.Join(t.TempDir(), "pid")
	script := `trap 'exit 0' TERM
sh -c 'trap "" TERM; echo $$ > "$1"; exec sleep 60' sh "$1" &
wait`
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, runErr := RunWithOptions(ctx, name, Record{Command: "descendant"}, Options{
		Wait: time.Second, Timeout: 2 * time.Second, Grace: 25 * time.Millisecond, OnStuck: StuckStop,
	}, []string{"sh", "-c", script, "sh", pidPath}, os.Stdout, os.Stderr)
	raw, err := os.ReadFile(pidPath)
	require.NoError(t, err)
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	require.NoError(t, err)
	child, err := os.FindProcess(pid)
	require.NoError(t, err)
	t.Cleanup(func() { _ = child.Kill() })
	require.ErrorIs(t, runErr, context.DeadlineExceeded)
	require.True(t, processAlive(pid), "a command without --force-safe is never killed")
	var held Record
	require.NoError(t, readJSON(filepath.Join(lockDir(name), "holder.json"), &held))
	require.Equal(t, pid, held.PID)
	require.Zero(t, held.OwnerPID)
}

func readAll(t *testing.T, f *os.File) string {
	t.Helper()
	require.NoError(t, f.Sync())
	_, err := f.Seek(0, 0)
	require.NoError(t, err)
	b, err := io.ReadAll(f)
	require.NoError(t, err)
	return string(b)
}
