//go:build darwin

package audit

import "golang.org/x/sys/unix"

// parentProcessName returns the parent's command name, or "" when unavailable.
func parentProcessName(ppid int) string {
	info, err := unix.SysctlKinfoProc("kern.proc.pid", ppid)
	if err != nil {
		return ""
	}
	return unix.ByteSliceToString(info.Proc.P_comm[:])
}
