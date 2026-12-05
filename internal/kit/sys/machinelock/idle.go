package machinelock

import "time"

type idleTracker struct {
	last   uint64
	since  time.Time
	window time.Duration
}

func newIdleTracker(started time.Time, progress uint64, window time.Duration) idleTracker {
	return idleTracker{last: progress, since: started, window: window}
}

func (tracker *idleTracker) expired(now time.Time, progress uint64) bool {
	if progress != tracker.last {
		tracker.last, tracker.since = progress, now
	}
	return now.Sub(tracker.since) >= tracker.window
}
