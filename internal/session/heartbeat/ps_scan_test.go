package heartbeat

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func scanSnapshotName(label string, pid int) string {
	return fmt.Sprintf("dir-12345678--%s-12345678--%d.json", label, pid)
}

func writeScanSnapshot(t *testing.T, dir, name string, mod time.Time, body string) {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, mod, mod); err != nil {
		t.Fatal(err)
	}
}

// TestScanForPSNewestAndDeadReadBudget catches reading an old proven-dead PID file before newer live rows.
func TestScanForPSNewestAndDeadReadBudget(t *testing.T) {
	dir := setup(t)
	base := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	setNow(func() time.Time { return base })
	t.Cleanup(func() { setNow(time.Now) })
	originalProbe := probeFn
	probeFn = func(pid int) (bool, string, bool) {
		return pid >= 222 && pid <= 224, "", false
	}
	t.Cleanup(func() { probeFn = originalProbe })
	stubStartTimes(t, nil)

	old := base.Add(-time.Hour)
	for i := 0; i < 2000; i++ {
		body := `{"pid":111}`
		if i%100 == 0 {
			body = "{"
		}
		writeScanSnapshot(t, dir, scanSnapshotName(fmt.Sprintf("old-%04d", i), 111), old, body)
	}
	writeScanSnapshot(t, dir, scanSnapshotName("recent-new", 222), base.Add(-time.Minute), `{"pid":222,"last_beat":"2026-12-30T11:59:00Z"}`)
	writeScanSnapshot(t, dir, scanSnapshotName("recent-old", 223), base.Add(-2*time.Minute), `{"pid":223,"last_beat":"2026-12-30T11:58:00Z"}`)
	writeScanSnapshot(t, dir, scanSnapshotName("old-live", 224), old, `{"pid":224,"last_beat":"2026-12-30T11:00:00Z"}`)

	originalOpen := psOpenEntryFile
	reads := 0
	psOpenEntryFile = func(path string) (*os.File, error) {
		reads++
		return os.Open(path)
	}
	t.Cleanup(func() { psOpenEntryFile = originalOpen })

	var names []string
	uninspected, skips := 0, 0
	err := ScanForPS(context.Background(), dir, false, func(e Entry) {
		names = append(names, e.File)
	}, func() { skips++ }, func() { uninspected++ })
	if err != nil {
		t.Fatal(err)
	}
	if reads != 3 || uninspected != 2000 || skips != 0 {
		t.Fatalf("reads=%d unopened=%d skipped=%d; want 3 reads, 2000 old files unopened, and no skipped files", reads, uninspected, skips)
	}
	want := []string{scanSnapshotName("recent-new", 222), scanSnapshotName("recent-old", 223), scanSnapshotName("old-live", 224)}
	if fmt.Sprint(names) != fmt.Sprint(want) {
		t.Fatalf("visit order=%v; want %v", names, want)
	}

	reads = 0
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	names = nil
	visited := 0
	err = ScanForPS(ctx, dir, true, func(e Entry) {
		names = append(names, e.File)
		visited++
		if visited == 2 {
			cancel()
		}
	}, nil, nil)
	if err != context.Canceled || reads != 2 || fmt.Sprint(names) != fmt.Sprint(want[:2]) {
		t.Fatalf("--all cancellation: err=%v reads=%d first rows=%v; want 2 newest files", err, reads, names)
	}
}

// TestScanForPSAllReadsOldDeadFiles catches skipping old snapshots when --all is enabled.
func TestScanForPSAllReadsOldDeadFiles(t *testing.T) {
	dir := setup(t)
	base := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	setNow(func() time.Time { return base })
	t.Cleanup(func() { setNow(time.Now) })
	originalProbe := probeFn
	probeFn = func(int) (bool, string, bool) { return false, "", true }
	t.Cleanup(func() { probeFn = originalProbe })
	writeScanSnapshot(t, dir, scanSnapshotName("oldest-dead", 111), base.Add(-2*time.Hour), `{"pid":111}`)
	writeScanSnapshot(t, dir, scanSnapshotName("old-dead", 111), base.Add(-time.Hour), `{"pid":111}`)
	originalOpen := psOpenEntryFile
	reads := 0
	psOpenEntryFile = func(path string) (*os.File, error) {
		reads++
		return os.Open(path)
	}
	t.Cleanup(func() { psOpenEntryFile = originalOpen })

	visited := 0
	names := make([]string, 0, 2)
	hidden := 0
	err := ScanForPS(context.Background(), dir, true, func(e Entry) {
		visited++
		names = append(names, e.File)
	}, nil, func() { hidden++ })
	if err != nil || visited != 2 || hidden != 0 || reads != 2 {
		t.Fatalf("err=%v visited=%d hidden=%d reads=%d; want both old rows opened under --all", err, visited, hidden, reads)
	}
	if fmt.Sprint(names) != fmt.Sprint([]string{scanSnapshotName("old-dead", 111), scanSnapshotName("oldest-dead", 111)}) {
		t.Fatalf("--all visit order=%v", names)
	}
}

// TestScanForPSCancellationKeepsLowerBound catches cancellation dropping one counted unopened row.
func TestScanForPSCancellationKeepsLowerBound(t *testing.T) {
	dir := setup(t)
	base := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	setNow(func() time.Time { return base })
	t.Cleanup(func() { setNow(time.Now) })
	originalProbe := probeFn
	probeFn = func(pid int) (bool, string, bool) { return pid == 222, "", false }
	t.Cleanup(func() { probeFn = originalProbe })
	stubStartTimes(t, nil)
	writeScanSnapshot(t, dir, scanSnapshotName("a-old-dead", 111), base.Add(-time.Hour), `{"pid":111}`)
	writeScanSnapshot(t, dir, scanSnapshotName("b-old-live", 222), base.Add(-time.Hour), `{"pid":222}`)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	uninspected, visited := 0, 0
	err := ScanForPS(ctx, dir, false, func(Entry) {
		visited++
		cancel()
	}, nil, func() { uninspected++ })
	if err != context.Canceled || uninspected != 1 || visited != 1 {
		t.Fatalf("err=%v uninspected=%d visited=%d; want cancellation with a one-file lower-bound count and one partial row", err, uninspected, visited)
	}
}

// stubStartTimes replaces the start times of processes; a missing pid is unknown.
func stubStartTimes(t *testing.T, started map[int]time.Time) {
	t.Helper()
	original, originalAll := startTimeFn, startTimesFn
	startTimeFn = func(pid int) (time.Time, bool) { at, ok := started[pid]; return at, ok }
	startTimesFn = func() map[int]time.Time { return nil }
	t.Cleanup(func() { startTimeFn, startTimesFn = original, originalAll })
}

// Breaking line: the started half of cannotHaveWritten; without it every old
// file whose pid was given to another process is opened.
func TestScanForPSDoesNotOpenFilesOfReusedPIDs(t *testing.T) {
	dir := setup(t)
	base := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	setNow(func() time.Time { return base })
	t.Cleanup(func() { setNow(time.Now) })
	originalProbe := probeFn
	probeFn = func(int) (bool, string, bool) { return true, "", false }
	t.Cleanup(func() { probeFn = originalProbe })
	written := base.Add(-time.Hour)
	stubStartTimes(t, map[int]time.Time{
		301: written.Add(30 * time.Minute), // reused
		302: written.Add(-time.Minute),     // the writer itself, idle since
		303: written.Add(30 * time.Second), // within the clock tolerance
	})
	for pid := 301; pid <= 304; pid++ { // 304: start time unknown
		writeScanSnapshot(t, dir, scanSnapshotName(fmt.Sprintf("p%d", pid), pid), written, fmt.Sprintf(`{"pid":%d}`, pid))
	}
	var pids []int
	unopened := 0
	err := ScanForPS(t.Context(), dir, false, func(e Entry) { pids = append(pids, e.PID) }, nil, func() { unopened++ })
	if err != nil || unopened != 1 || fmt.Sprint(pids) != "[302 303 304]" {
		t.Fatalf("err=%v unopened=%d opened=%v; want only the file of the reused pid 301 left unopened", err, unopened, pids)
	}
}

// Breaking line: `started = allStarts()[pid]` in psOwnerOf; without it every
// old file with the pid of a protected system process is opened.
func TestScanForPSAsksTheSystemAboutProcessesItMayNotOpen(t *testing.T) {
	dir := setup(t)
	base := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	setNow(func() time.Time { return base })
	t.Cleanup(func() { setNow(time.Now) })
	originalProbe := probeFn
	probeFn = func(int) (bool, string, bool) { return true, "", false }
	t.Cleanup(func() { probeFn = originalProbe })
	written := base.Add(-time.Hour)
	stubStartTimes(t, nil)
	asked := 0
	startTimesFn = func() map[int]time.Time {
		asked++
		return map[int]time.Time{401: written.Add(30 * time.Minute), 402: written.Add(-time.Minute)}
	}
	for pid := 401; pid <= 403; pid++ { // 403: unknown to the system as well
		writeScanSnapshot(t, dir, scanSnapshotName(fmt.Sprintf("p%d", pid), pid), written, fmt.Sprintf(`{"pid":%d}`, pid))
	}
	var pids []int
	unopened := 0
	err := ScanForPS(t.Context(), dir, false, func(e Entry) { pids = append(pids, e.PID) }, nil, func() { unopened++ })
	if err != nil || unopened != 1 || asked != 1 || fmt.Sprint(pids) != "[402 403]" {
		t.Fatalf("err=%v unopened=%d asked=%d opened=%v; want only 401 unopened and one query", err, unopened, asked, pids)
	}
}
