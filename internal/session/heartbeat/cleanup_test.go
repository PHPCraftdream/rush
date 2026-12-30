package heartbeat

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/PHPCraftdream/rush/internal/kit/fs/filelock"
	"github.com/stretchr/testify/require"
)

const (
	cleanupDeadPID = 111
	cleanupLivePID = 222
)

// cleanupDir returns a snapshot directory; only cleanupLivePID is alive.
func cleanupDir(t *testing.T) string {
	t.Helper()
	dir := setup(t)
	saved := probeFn
	probeFn = func(pid int) (bool, string, bool) { return pid == cleanupLivePID, "", false }
	t.Cleanup(func() { probeFn = saved })
	return dir
}

func writeAged(t *testing.T, dir, name string, age time.Duration, body string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	require.NoError(t, os.WriteFile(path, []byte(body), 0o600))
	at := time.Now().Add(-age)
	require.NoError(t, os.Chtimes(path, at, at))
	return path
}

func snapshotBody(t *testing.T, pid int, age time.Duration) string {
	t.Helper()
	b, err := json.Marshal(Entry{PID: pid, LastBeat: time.Now().Add(-age).UTC().Format(time.RFC3339)})
	require.NoError(t, err)
	return string(b)
}

func cleanupNow(dir string) { automaticCleanup(dir, func() bool { return true }) }

// The first recorded request starts the cleanup.
// Revert-check: do not call startCleanup in ensureWorker.
func TestRecordedRequestStartsCleanup(t *testing.T) {
	dir := cleanupDir(t)
	const age = 8 * 24 * time.Hour
	old := writeAged(t, dir, "old.json", age, snapshotBody(t, cleanupDeadPID, age))
	cleanupEnabled = true
	t.Cleanup(func() { cleanupEnabled = false; QuiesceForTest() })

	RecordRequest(WithContext(context.Background(), Context{SessionID: "s", RootSessionID: "s"}), "p", "m", nil)

	workerCtrl.mu.Lock()
	cleaned := workerCtrl.cleaned
	workerCtrl.mu.Unlock()
	require.NotNil(t, cleaned)
	<-cleaned
	require.NoFileExists(t, old)
}

// Revert-check: use another number of days in automaticCleanup.
func TestCleanupKeepsSevenDays(t *testing.T) {
	dir := cleanupDir(t)
	const day = 24 * time.Hour
	kept := writeAged(t, dir, "kept.json", 7*day-time.Minute, snapshotBody(t, cleanupDeadPID, 7*day-time.Minute))
	old := writeAged(t, dir, "old.json", 7*day+time.Minute, snapshotBody(t, cleanupDeadPID, 7*day+time.Minute))
	broken := writeAged(t, dir, "broken.json", 8*day, "broken")
	huge := writeAged(t, dir, "huge.json", 8*day, strings.Repeat(" ", psScanByteCap)+snapshotBody(t, cleanupLivePID, 0))
	other := writeAged(t, dir, "notes.txt", 8*day, "mine")
	cleanupNow(dir)
	require.FileExists(t, kept)
	require.FileExists(t, other)
	require.NoFileExists(t, old)
	require.NoFileExists(t, broken)
	require.NoFileExists(t, huge, "an oversized file is garbage and is not read whole")
}

// Revert-check: drop the processStatus condition of expiredSnapshot.
func TestCleanupKeepsAnOldFileOfALiveProcess(t *testing.T) {
	dir := cleanupDir(t)
	const age = 30 * 24 * time.Hour
	live := writeAged(t, dir, "live.json", age, snapshotBody(t, cleanupLivePID, age))
	cleanupNow(dir)
	require.FileExists(t, live)
}

// Revert-check: do not call pause between portions.
func TestCleanupPausesBetweenPortionsAndStops(t *testing.T) {
	dir := cleanupDir(t)
	const total = 3 * cleanupPortion
	for i := range total {
		writeAged(t, dir, fmt.Sprintf("old-%03d.json", i), 8*24*time.Hour, "broken")
	}
	pauses := 0
	automaticCleanup(dir, func() bool { pauses++; return false })
	require.Equal(t, 1, pauses)
	left, err := filepath.Glob(filepath.Join(dir, "*.json"))
	require.NoError(t, err)
	require.GreaterOrEqual(t, len(left), total-cleanupPortion, "one portion at most")
	require.Less(t, len(left), total)
}

// The automatic cleanup skips a directory that another process cleans; the
// command that a person runs does not.
// Revert-check: ignore the error of TryAcquireFileLock.
func TestCleanupSkipsWhileAnotherOneRuns(t *testing.T) {
	dir := cleanupDir(t)
	old := writeAged(t, dir, "old.json", 8*24*time.Hour, "broken")
	lock, err := filelock.TryAcquireFileLock(filepath.Join(dir, cleanupLockName))
	require.NoError(t, err)
	t.Cleanup(func() { _ = lock.Release() })
	cleanupNow(dir)
	require.FileExists(t, old)
	n, err := Prune(24 * time.Hour)
	require.NoError(t, err)
	require.Equal(t, 1, n)
	require.NoFileExists(t, old)
}

// Revert-check: drop the second Lstat of pruneCandidate.
func TestCleanupKeepsAFileWrittenAfterTheListing(t *testing.T) {
	dir := cleanupDir(t)
	const age = 8 * 24 * time.Hour
	path := writeAged(t, dir, "busy.json", age, snapshotBody(t, cleanupDeadPID, age))
	probeFn = func(int) (bool, string, bool) {
		writeAged(t, dir, "busy.json", 0, snapshotBody(t, cleanupLivePID, 0)) // the pid was taken again
		return false, "", true
	}
	cleanupNow(dir)
	require.FileExists(t, path)
}
