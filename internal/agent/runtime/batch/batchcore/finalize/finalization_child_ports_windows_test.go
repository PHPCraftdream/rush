//go:build windows

package finalize

import "os/exec"

// makeProcessGroupLeader is a no-op on Windows: the tracker puts the process
// into a Job Object, which needs no group leadership.
func makeProcessGroupLeader(*exec.Cmd) {}
