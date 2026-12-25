//go:build darwin

package sessioncgroup

import (
	"fmt"

	"golang.org/x/sys/unix"
)

// startTimeToken is the process start time from sysctl(KERN_PROC_PID).
func startTimeToken(pid int) (string, bool) {
	info, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil || int(info.Proc.P_pid) != pid {
		return "", false
	}
	start := info.Proc.P_starttime
	return fmt.Sprintf("%d.%06d", start.Sec, start.Usec), true
}

// groupMemberPIDs returns the current non-leader members of the group pgid.
func groupMemberPIDs(pgid int) []int {
	infos, err := unix.SysctlKinfoProcSlice("kern.proc.pgrp", pgid)
	if err != nil {
		return nil
	}
	var members []int
	for _, info := range infos {
		if pid := int(info.Proc.P_pid); pid > 0 && pid != pgid {
			members = append(members, pid)
		}
	}
	return members
}
