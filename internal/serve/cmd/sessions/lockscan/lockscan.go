// Package lockscan provides read-only liveness checks for store lock files.
package lockscan

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/PHPCraftdream/rush/internal/session"
	"github.com/PHPCraftdream/rush/internal/session/proc/sessionlock"
	"github.com/PHPCraftdream/rush/internal/session/state/sessionhosts"
)

// LiveHosts probes every hosts/*.lock with the shared, non-acquiring probe and
// reports the alive and the unknown ones: an unverifiable host could be
// mid-write. The caller's own App may hold ownHostID; foreign hosts are never
// exempted.
func LiveHosts(dataDir string, ownHostID ...string) ([]string, error) {
	self := ""
	if len(ownHostID) > 0 {
		self = ownHostID[0]
	}
	entries, err := os.ReadDir(sessionhosts.HostsDir(dataDir))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var offenders []string
	for _, entry := range entries {
		if entry.IsDir() || filepath.Ext(entry.Name()) != ".lock" {
			continue
		}
		path := filepath.Join(sessionhosts.HostsDir(dataDir), entry.Name())
		hostID := strings.TrimSuffix(entry.Name(), filepath.Ext(entry.Name()))
		if self != "" && hostID == self {
			continue
		}
		status, err := sessionhosts.ProbeHostLockShared(path)
		if err != nil {
			offenders = append(offenders, fmt.Sprintf("%s (probe error: %v)", entry.Name(), err))
			continue
		}
		if status != session.HostStatusDead {
			offenders = append(offenders, entry.Name())
		}
	}
	return offenders, nil
}

// LiveSessionLocks inspects every locks/session-*.lock like `sessions locks`
// does (InspectSessionLock, with its bounded PID fallback).
func LiveSessionLocks(dataDir string) ([]string, error) {
	entries, err := os.ReadDir(filepath.Join(dataDir, "locks"))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var offenders []string
	for _, entry := range entries {
		if entry.IsDir() || !fileStemMatches(entry.Name(), "session-", ".lock") {
			continue
		}
		id := trimAffixes(entry.Name(), "session-", ".lock")
		state := sessionlock.InspectSessionLock(dataDir, id, sessionlock.LockStaleDuration)
		if state.StatErr != nil {
			offenders = append(offenders, fmt.Sprintf("%s (stat error: %v)", id, state.StatErr))
			continue
		}
		if state.Live {
			offenders = append(offenders, fmt.Sprintf("%s (pid %d)", id, state.PID))
		}
	}
	return offenders, nil
}

// LiveSessionLocksKernel reports session lock files held or uncertain by the OS probe.
func LiveSessionLocksKernel(dataDir string) ([]string, error) {
	entries, err := os.ReadDir(filepath.Join(dataDir, "locks"))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var offenders []string
	for _, entry := range entries {
		if entry.IsDir() || !fileStemMatches(entry.Name(), "session-", ".lock") {
			continue
		}
		id := trimAffixes(entry.Name(), "session-", ".lock")
		probe, err := sessionlock.TryHoldExistingSessionLockShared(dataDir, id)
		if err != nil {
			offenders = append(offenders, id)
			continue
		}
		if probe != nil && probe.Release() != nil {
			offenders = append(offenders, id)
		}
	}
	return offenders, nil
}

func fileStemMatches(name, prefix, suffix string) bool {
	return len(name) > len(prefix)+len(suffix) &&
		name[:len(prefix)] == prefix &&
		name[len(name)-len(suffix):] == suffix
}

func trimAffixes(name, prefix, suffix string) string {
	return name[len(prefix) : len(name)-len(suffix)]
}
