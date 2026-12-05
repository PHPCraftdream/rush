//go:build !windows

package finalize

import (
	"os/exec"
	"syscall"
)

// makeProcessGroupLeader makes the child its own process-group leader: the
// process tracker records only group leaders, so a plain child would leave the
// tracked-holds count at baseline.
func makeProcessGroupLeader(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}
