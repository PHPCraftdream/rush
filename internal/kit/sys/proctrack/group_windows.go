//go:build windows

package proctrack

// The CLI's kill-on-close root Job already ends every command with rush.

// TrackCommandGroup is a no-op on Windows.
func TrackCommandGroup(int) (release func()) { return func() {} }

// TrackChildRun is a no-op on Windows.
func TrackChildRun(int) (release func()) { return func() {} }
