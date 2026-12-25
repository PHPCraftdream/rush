//go:build darwin

package heartbeat

import "golang.org/x/sys/unix"

// parentName reads the parent executable name via sysctl.
func parentName(pid int) string {
	info, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil {
		return ""
	}
	return boundedRunes(unix.ByteSliceToString(info.Proc.P_comm[:]), 128)
}
