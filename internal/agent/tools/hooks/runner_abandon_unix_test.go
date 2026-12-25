//go:build !windows

package hooks

import (
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/PHPCraftdream/rush/internal/config"
	"github.com/PHPCraftdream/rush/internal/kit/sys/platform"
	"github.com/stretchr/testify/require"
)

// The hard kill must reach the group after its leader has exited and been reaped.
func TestHardKillAbandoned_KillsGroupOfDeadLeader(t *testing.T) {
	cmd := platform.Command(t.Context(), "sh", "-c", "sleep 47.31 >/dev/null 2>&1 & echo $!")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	out, err := cmd.Output()
	require.NoError(t, err)
	child, err := strconv.Atoi(strings.TrimSpace(string(out)))
	require.NoError(t, err)
	t.Cleanup(func() { _ = syscall.Kill(child, syscall.SIGKILL) })
	require.NoError(t, syscall.Kill(child, 0), "the grandchild must outlive the leader")

	wt := &workerTracker{finished: true}
	wt.register(cmd.Process.Pid)
	hardKillAbandoned(wt, config.HookConfig{Command: "leftover"})

	require.Eventually(t, func() bool { return syscall.Kill(child, 0) != nil },
		10*time.Second, 20*time.Millisecond, "the group of the dead leader was not killed")
}
