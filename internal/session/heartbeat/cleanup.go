package heartbeat

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/PHPCraftdream/rush/internal/kit/fs/filelock"
)

// DefaultRetentionDays is shared by the automatic cleanup and `rush logs prune`.
const DefaultRetentionDays = 7

const (
	cleanupPortion  = 32
	cleanupPause    = 100 * time.Millisecond
	cleanupLockName = ".heartbeat-prune.lock"
)

// cleanupEnabled is off in test binaries: their snapshot directories are
// temporary and may vanish under a running cleanup. Cleanup tests turn it on.
var cleanupEnabled = !testing.Testing()

// startCleanup removes old snapshots in the background. The returned channel
// is closed when it is finished; only tests wait for it.
func startCleanup(dir string, stop <-chan struct{}) <-chan struct{} {
	finished := make(chan struct{})
	if !cleanupEnabled || dir == "" {
		close(finished)
		return finished
	}
	go func() {
		defer close(finished)
		automaticCleanup(dir, func() bool {
			timer := time.NewTimer(cleanupPause)
			defer timer.Stop()
			select {
			case <-stop:
				return false
			case <-timer.C:
				return true
			}
		})
	}()
	return finished
}

// automaticCleanup works in portions and calls pause between them; pause
// returns false to stop. One process cleans a directory, the others skip.
func automaticCleanup(dir string, pause func() bool) {
	if _, err := os.Stat(dir); err != nil {
		return
	}
	lock, err := filelock.TryAcquireFileLock(filepath.Join(dir, cleanupLockName))
	if err != nil {
		return
	}
	defer lock.Release()
	_, _ = pruneDirectory(dir, DefaultRetentionDays*24*time.Hour, pause)
}

func pruneDirectory(dir string, olderThan time.Duration, pause func() bool) (removed int, err error) {
	if dir == "" {
		return 0, nil
	}
	d, err := os.Open(dir)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	defer d.Close()
	cut := now().Add(-olderThan)
	for {
		files, readErr := d.ReadDir(cleanupPortion)
		for _, f := range files {
			if pruneCandidate(dir, f, cut, pause != nil) {
				removed++
			}
		}
		if errors.Is(readErr, io.EOF) {
			return removed, nil
		}
		if readErr != nil {
			return removed, readErr
		}
		if pause != nil && !pause() {
			return removed, nil
		}
	}
}

// pruneCandidate removes one expired file. The automatic cleanup does not even
// open a recently written one.
func pruneCandidate(dir string, f os.DirEntry, cut time.Time, automatic bool) bool {
	temp := ownTempName(f.Name())
	if !temp && !strings.HasSuffix(f.Name(), ".json") {
		return false
	}
	info, err := f.Info()
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	old := info.ModTime().Before(cut)
	if !old && (temp || automatic) {
		return false
	}
	path := filepath.Join(dir, f.Name())
	if !temp && !expiredSnapshot(path, cut, old) {
		return false
	}
	// The writer may have published a new snapshot since the directory was read.
	current, err := os.Lstat(path)
	if err != nil || current.Size() != info.Size() || !current.ModTime().Equal(info.ModTime()) {
		return false
	}
	return os.Remove(path) == nil
}

// expiredSnapshot reports whether a file is old garbage or the old snapshot of
// a process that is gone.
func expiredSnapshot(path string, cut time.Time, old bool) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, psScanByteCap+1))
	if err != nil {
		return false
	}
	var en Entry
	if len(b) > psScanByteCap || json.Unmarshal(b, &en) != nil {
		return old
	}
	if en.PID <= 0 {
		return false
	}
	alive, stale := processStatus(en.PID, en.ProcStart)
	return (!alive || stale) && parseTime(en.LastBeat).Before(cut)
}
