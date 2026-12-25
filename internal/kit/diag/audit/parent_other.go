//go:build !windows && !linux && !darwin

package audit

// parentProcessName has no lookup on this platform.
func parentProcessName(int) string { return "" }
