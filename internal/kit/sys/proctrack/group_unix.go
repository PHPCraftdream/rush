//go:build !windows

package proctrack

import (
	"errors"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// commandStopGrace lets a nested rush stop its own commands before SIGKILL.
// It must stay below the CLI's forced-exit budget.
const commandStopGrace = 150 * time.Millisecond

// Writers hold commandMu; the stop path reads snapshots and never waits on it.
var (
	commandMu      sync.Mutex
	commandGroups  = make(map[int]struct{})
	childRuns      = make(map[int]struct{})
	groupsSnapshot atomic.Pointer[[]int]
	runsSnapshot   atomic.Pointer[[]int]
)

// TrackCommandGroup records the group led by a just-started command. release
// forgets it only once the group is empty: what a command leaves running
// behind still dies with rush.
func TrackCommandGroup(pid int) (release func()) {
	commandMu.Lock()
	defer commandMu.Unlock()
	if processTreesStopping.Load() {
		_ = syscall.Kill(-pid, syscall.SIGKILL)
		return func() {}
	}
	for group := range commandGroups {
		if groupGone(group) {
			delete(commandGroups, group)
		}
	}
	commandGroups[pid] = struct{}{}
	publishPids(&groupsSnapshot, commandGroups)
	return func() {
		commandMu.Lock()
		defer commandMu.Unlock()
		if groupGone(pid) {
			delete(commandGroups, pid)
			publishPids(&groupsSnapshot, commandGroups)
		}
	}
}

// TrackChildRun records a child rush, which a stop asks (SIGTERM) to stop its
// own commands. Call release after Wait.
func TrackChildRun(pid int) (release func()) {
	commandMu.Lock()
	defer commandMu.Unlock()
	if processTreesStopping.Load() {
		_ = syscall.Kill(pid, syscall.SIGTERM)
		return func() {}
	}
	childRuns[pid] = struct{}{}
	publishPids(&runsSnapshot, childRuns)
	return func() {
		commandMu.Lock()
		defer commandMu.Unlock()
		delete(childRuns, pid)
		publishPids(&runsSnapshot, childRuns)
	}
}

func publishPids(snapshot *atomic.Pointer[[]int], set map[int]struct{}) {
	pids := make([]int, 0, len(set))
	for pid := range set {
		pids = append(pids, pid)
	}
	snapshot.Store(&pids)
}

func groupGone(pid int) bool { return errors.Is(syscall.Kill(-pid, 0), syscall.ESRCH) }

func stopCommandGroups() {
	if runs := runsSnapshot.Load(); runs != nil {
		for _, pid := range *runs {
			_ = syscall.Kill(pid, syscall.SIGTERM)
		}
	}
	snapshot := groupsSnapshot.Load()
	if snapshot == nil {
		return
	}
	var live []int
	for _, pid := range *snapshot {
		if syscall.Kill(-pid, syscall.SIGTERM) == nil {
			live = append(live, pid)
		}
	}
	for deadline := time.Now().Add(commandStopGrace); len(live) > 0 && time.Now().Before(deadline); {
		time.Sleep(5 * time.Millisecond)
		remaining := live[:0]
		for _, pid := range live {
			if !groupGone(pid) {
				remaining = append(remaining, pid)
			}
		}
		live = remaining
	}
	for _, pid := range live {
		_ = syscall.Kill(-pid, syscall.SIGKILL)
	}
}
