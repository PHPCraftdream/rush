//go:build !windows

package platform

import "os/exec"

// SetCommandLine is a no-op: only Windows has a raw command line.
func SetCommandLine(_ *exec.Cmd, _ string) {}

// HideConsoleWindow is a no-op on non-Windows platforms — there is no
// console window concept to suppress.
func HideConsoleWindow(_ *exec.Cmd) {}
