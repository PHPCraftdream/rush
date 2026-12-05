package machinelock

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestIdleTrackerProgressAcrossWindow(t *testing.T) {
	started := time.Date(2026, time.December, 5, 0, 0, 0, 0, time.UTC)
	tracker := newIdleTracker(started, 0, 10*time.Second)

	for elapsed := 4 * time.Second; elapsed <= 60*time.Second; elapsed += 4 * time.Second {
		require.False(t, tracker.expired(started.Add(elapsed), uint64(elapsed/time.Second)), "progress every 4s must reset the production idle window")
	}
}

func TestIdleTrackerExactWindowBoundary(t *testing.T) {
	started := time.Date(2026, time.December, 5, 0, 0, 0, 0, time.UTC)
	tracker := newIdleTracker(started, 7, 10*time.Second)

	require.False(t, tracker.expired(started.Add(10*time.Second-time.Nanosecond), 7), "idle expiry must use >= window only at the boundary")
	require.True(t, tracker.expired(started.Add(10*time.Second), 7), "idle expiry must use exact now.Sub(since) >= window")
}

func TestIdleTrackerProgressResetsDeadline(t *testing.T) {
	started := time.Date(2026, time.December, 5, 0, 0, 0, 0, time.UTC)
	tracker := newIdleTracker(started, 3, 10*time.Second)

	require.False(t, tracker.expired(started.Add(9*time.Second), 4), "changed progress must reset the production idle window")
	require.False(t, tracker.expired(started.Add(10*time.Second), 4), "the old deadline must not expire after progress reset")
	require.True(t, tracker.expired(started.Add(19*time.Second), 4), "the reset deadline must expire at its exact >= boundary")
}

func TestIdleTrackerProgressAfterExpiryResets(t *testing.T) {
	started := time.Date(2026, time.December, 5, 0, 0, 0, 0, time.UTC)
	tracker := newIdleTracker(started, 11, 10*time.Second)

	require.True(t, tracker.expired(started.Add(10*time.Second), 11), "idle expiry must be true at the production window boundary")
	require.False(t, tracker.expired(started.Add(11*time.Second), 12), "changed progress after expiry must reset since for the next poll")
}
