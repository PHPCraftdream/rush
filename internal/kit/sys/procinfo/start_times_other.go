//go:build !windows

package procinfo

import "time"

// StartTimes is not needed where every process tells its start time.
func StartTimes() map[int]time.Time { return nil }
