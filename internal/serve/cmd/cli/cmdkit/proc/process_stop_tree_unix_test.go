//go:build !windows

package cliproc_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/PHPCraftdream/rush/internal/kit/sys/platform"
	"github.com/PHPCraftdream/rush/internal/kit/sys/procinfo"
	"github.com/PHPCraftdream/rush/internal/kit/sys/shell"
	cliproc "github.com/PHPCraftdream/rush/internal/serve/cmd/cli/cmdkit/proc"
	"github.com/PHPCraftdream/rush/internal/serve/cmd/queue"
	"github.com/stretchr/testify/require"
)

// TestProcessStopTreeHelper is a CLI process with one command running through
// the bash tool's interpreter or the queue's child runner.
func TestProcessStopTreeHelper(t *testing.T) {
	mode := os.Getenv("RUSH_STOP_TREE_HELPER")
	if mode == "" {
		return
	}
	stop := cliproc.InstallProcessStop()
	defer stop()
	pidFile := os.Getenv("RUSH_STOP_TREE_PID")
	run := func(script string) {
		_ = shell.Run(context.Background(), shell.RunOptions{
			Command: "sh -c '" + script + "'", Cwd: filepath.Dir(pidFile), Env: os.Environ(),
		})
	}
	switch mode {
	case "waiting":
		run(`sleep 60 & echo $! > "$RUSH_STOP_TREE_PID"; wait`)
	case "left-behind":
		// The command returns first; what it left must still die.
		run(`sleep 60 >/dev/null 2>&1 & echo $! > "$RUSH_STOP_TREE_PID"`)
	case "queue-child":
		_, _ = queue.RunChild(platform.Command(context.Background(), "sh", "-c",
			`echo $$ > "$RUSH_STOP_TREE_PID"; exec sleep 60`))
	}
	<-time.After(time.Hour)
}

func TestFirstSignalStopsBashJobTree_Unix(t *testing.T) {
	for _, tc := range []struct {
		mode string
		sig  syscall.Signal
		code int
	}{
		{"waiting", syscall.SIGTERM, 143},
		{"waiting", syscall.SIGHUP, 129},
		{"left-behind", syscall.SIGINT, 130},
		{"queue-child", syscall.SIGTERM, 143},
	} {
		t.Run(tc.mode+"-"+tc.sig.String(), func(t *testing.T) {
			pidFile := filepath.Join(t.TempDir(), "pid")
			helper := platform.Command(t.Context(), os.Args[0], "-test.run=^TestProcessStopTreeHelper$")
			helper.Env = append(os.Environ(), "RUSH_STOP_TREE_HELPER="+tc.mode, "RUSH_STOP_TREE_PID="+pidFile)
			require.NoError(t, helper.Start())
			t.Cleanup(func() { _ = helper.Process.Kill() })

			pid := 0
			require.Eventually(t, func() bool {
				data, err := os.ReadFile(pidFile)
				if err != nil || !strings.HasSuffix(string(data), "\n") {
					return false
				}
				pid, _ = strconv.Atoi(strings.TrimSpace(string(data)))
				return pid > 0
			}, 30*time.Second, 10*time.Millisecond)
			t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
			if tc.mode == "left-behind" {
				// Let the interpreter's Wait return before the signal.
				time.Sleep(time.Second)
				require.True(t, procinfo.IsProcessAlive(pid))
			}

			require.NoError(t, helper.Process.Signal(tc.sig))
			var exit *exec.ExitError
			err := helper.Wait()
			require.True(t, errors.As(err, &exit), "helper exit: %v", err)
			require.Equal(t, tc.code, exit.ExitCode())
			require.Eventually(t, func() bool { return !procinfo.IsProcessAlive(pid) },
				10*time.Second, 10*time.Millisecond, "the command survived the stop")
		})
	}
}
