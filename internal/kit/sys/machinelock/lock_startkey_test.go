package machinelock

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/PHPCraftdream/rush/internal/kit/sys/platform"
	"github.com/stretchr/testify/require"
)

func shortenPoll(t *testing.T) {
	t.Helper()
	orig := pollInterval
	pollInterval = 5 * time.Millisecond
	t.Cleanup(func() { pollInterval = orig })
}

func TestRecordAliveStartKey(t *testing.T) {
	self := os.Getpid()
	key, ok := processStartKey(self)
	require.True(t, ok, "the current process must expose its start key")
	cases := []struct {
		name       string
		pid        int
		key        string
		unreadable bool
		want       bool
	}{
		{"dead pid with key", 99999999, "anything", false, false},
		{"dead pid legacy", 99999999, "", false, false},
		{"live pid legacy empty key", self, "", false, true},
		{"live pid matching key", self, key, false, true},
		{"live pid differing key", self, "not-the-key", false, false},
		{"live pid unreadable key", self, key, true, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if c.unreadable {
				orig := startKeyOf
				startKeyOf = func(int) (string, bool) { return "", false }
				t.Cleanup(func() { startKeyOf = orig })
			}
			require.Equal(t, c.want, recordAlive(c.pid, c.key), c.name)
		})
	}
}

func TestAcquireTakeoverByStartKey(t *testing.T) {
	self := os.Getpid()
	key, ok := processStartKey(self)
	require.True(t, ok)
	for _, tc := range []struct {
		name     string
		key      string
		takeOver bool
	}{
		{"wrong key is taken over", "not-the-key", true},
		{"correct key keeps the lock", key, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateLockEnv(t)
			shortenPoll(t)
			name := "startkey-takeover-" + uniqueSuffix(t)
			base := lockDir(name)
			require.NoError(t, os.MkdirAll(base, 0o755))
			holder := Record{PID: self, Token: "fixture", Command: "fixture", StartKey: tc.key}
			require.NoError(t, writeJSONExclusive(filepath.Join(base, "holder.json"), holder))
			if tc.takeOver {
				h, err := Acquire(context.Background(), name, Record{Command: "second"}, 5*time.Second)
				require.NoError(t, err, "a live holder with a mismatched start key must be taken over")
				require.NoError(t, h.Release())
				return
			}
			// A takeover would succeed within a few 5 ms polls; the short wait only bounds the refusal.
			_, err := Acquire(context.Background(), name, Record{Command: "second"}, 300*time.Millisecond)
			require.ErrorContains(t, err, "timed out waiting for lock", "a live holder with the correct start key must keep the lock")
		})
	}
}

// TestAcquireTakeoverStaleEmptyKeyHolder proves that a legacy (empty
// StartKey) holder whose StartedAt is well before this test process's
// creation is taken over by Acquire, and that takeover does not kill the
// (own) PID: processAlive(os.Getpid()) stays true before and after.
func TestAcquireTakeoverStaleEmptyKeyHolder(t *testing.T) {
	self := os.Getpid()
	require.True(t, processAlive(self))
	isolateLockEnv(t)
	shortenPoll(t)
	name := "startkey-stale-legacy-" + uniqueSuffix(t)
	base := lockDir(name)
	require.NoError(t, os.MkdirAll(base, 0o755))
	t.Cleanup(func() { os.RemoveAll(base) })
	holder := Record{PID: self, Token: "stale", Command: "fixture", StartedAt: time.Now().Add(-24 * time.Hour)}
	require.NoError(t, writeJSONExclusive(filepath.Join(base, "holder.json"), holder))

	h, err := Acquire(context.Background(), name, Record{Command: "second"}, 5*time.Second)
	require.NoError(t, err, "a legacy holder started long before this process must be taken over")
	require.NoError(t, h.Release())
	require.True(t, processAlive(self), "takeover must not kill the acquiring process")
}

func TestListFiltersByStartKey(t *testing.T) {
	isolateLockEnv(t)
	self := os.Getpid()
	key, ok := processStartKey(self)
	require.True(t, ok)
	wrongHolder := "list-wrong-holder-" + uniqueSuffix(t)
	require.NoError(t, os.MkdirAll(lockDir(wrongHolder), 0o755))
	require.NoError(t, writeJSONExclusive(filepath.Join(lockDir(wrongHolder), "holder.json"), Record{PID: self, Token: "w", StartKey: "not-the-key"}))
	legacyHolder := "list-legacy-holder-" + uniqueSuffix(t)
	require.NoError(t, os.MkdirAll(lockDir(legacyHolder), 0o755))
	require.NoError(t, writeJSONExclusive(filepath.Join(lockDir(legacyHolder), "holder.json"), Record{PID: self, Token: "l"}))
	matchingHolder := "list-matching-holder-" + uniqueSuffix(t)
	require.NoError(t, os.MkdirAll(lockDir(matchingHolder), 0o755))
	require.NoError(t, writeJSONExclusive(filepath.Join(lockDir(matchingHolder), "holder.json"), Record{PID: self, Token: "m", StartKey: key}))
	wrongWaiter := "list-wrong-waiter-" + uniqueSuffix(t)
	waitDir := filepath.Join(lockDir(wrongWaiter), "waiters")
	require.NoError(t, os.MkdirAll(waitDir, 0o755))
	require.NoError(t, writeJSONExclusive(filepath.Join(waitDir, fmt.Sprintf("%020d-%010d-%d.json", 1, self, 1)), Waiter{PID: self, Since: time.Now(), StartKey: "not-the-key"}))
	legacyWaiter := "list-legacy-waiter-" + uniqueSuffix(t)
	legacyWaitDir := filepath.Join(lockDir(legacyWaiter), "waiters")
	require.NoError(t, os.MkdirAll(legacyWaitDir, 0o755))
	require.NoError(t, writeJSONExclusive(filepath.Join(legacyWaitDir, fmt.Sprintf("%020d-%010d-%d.json", 1, self, 2)), Waiter{PID: self, Since: time.Now()}))
	matchingWaiter := "list-matching-waiter-" + uniqueSuffix(t)
	matchingWaitDir := filepath.Join(lockDir(matchingWaiter), "waiters")
	require.NoError(t, os.MkdirAll(matchingWaitDir, 0o755))
	require.NoError(t, writeJSONExclusive(filepath.Join(matchingWaitDir, fmt.Sprintf("%020d-%010d-%d.json", 1, self, 3)), Waiter{PID: self, Since: time.Now(), StartKey: key}))

	entries, err := List()
	require.NoError(t, err)
	byName := map[string]Entry{}
	for _, e := range entries {
		byName[e.Name] = e
	}
	_, listed := byName[filepath.Base(lockDir(wrongHolder))]
	require.False(t, listed, "a live holder with a wrong start key is not listed")
	legacyEntry, listed := byName[filepath.Base(lockDir(legacyHolder))]
	require.True(t, listed, "a legacy holder is listed")
	require.NotNil(t, legacyEntry.Holder)
	matchingEntry, listed := byName[filepath.Base(lockDir(matchingHolder))]
	require.True(t, listed, "a live holder with the matching start key is listed")
	require.NotNil(t, matchingEntry.Holder)
	require.Equal(t, key, matchingEntry.Holder.StartKey)
	_, listed = byName[filepath.Base(lockDir(wrongWaiter))]
	require.False(t, listed, "a waiter with a wrong start key is not listed")
	legacyWaiterEntry, listed := byName[filepath.Base(lockDir(legacyWaiter))]
	require.True(t, listed, "a legacy waiter is listed")
	require.Len(t, legacyWaiterEntry.Waiters, 1)
	matchingWaiterEntry, listed := byName[filepath.Base(lockDir(matchingWaiter))]
	require.True(t, listed, "a waiter with the matching start key is listed")
	require.Len(t, matchingWaiterEntry.Waiters, 1)
	require.Equal(t, key, matchingWaiterEntry.Waiters[0].StartKey)
}

func TestAcquireRecordsStartKey(t *testing.T) {
	isolateLockEnv(t)
	shortenPoll(t)
	key, ok := processStartKey(os.Getpid())
	require.True(t, ok)
	name := "startkey-json-" + uniqueSuffix(t)
	first, err := Acquire(context.Background(), name, Record{Command: "first"}, time.Second)
	require.NoError(t, err)
	done := make(chan struct{})
	var secondErr error
	// Runs before shortenPoll's restore: a failed assertion must not leave the second Acquire polling.
	t.Cleanup(func() { _ = first.Release(); <-done })
	go func() {
		defer close(done)
		h, acquireErr := Acquire(context.Background(), name, Record{Command: "second"}, 10*time.Second)
		if acquireErr == nil {
			_ = h.Release()
		}
		secondErr = acquireErr
	}()
	var waiterKey string
	require.Eventually(t, func() bool {
		files, readErr := os.ReadDir(filepath.Join(lockDir(name), "waiters"))
		if readErr != nil || len(files) == 0 {
			return false
		}
		raw, readErr := os.ReadFile(filepath.Join(filepath.Join(lockDir(name), "waiters"), files[0].Name()))
		if readErr != nil {
			return false
		}
		var w Waiter
		if json.Unmarshal(raw, &w) != nil {
			return false
		}
		waiterKey = w.StartKey
		return waiterKey != ""
	}, 5*time.Second, 10*time.Millisecond, "a queued waiter record must carry a nonempty start key")
	require.Equal(t, key, waiterKey, "the waiter start key must be the writing process's start key")
	holderRaw, err := os.ReadFile(filepath.Join(lockDir(name), "holder.json"))
	require.NoError(t, err)
	var holder Record
	require.NoError(t, json.Unmarshal(holderRaw, &holder))
	require.Equal(t, key, holder.StartKey, "the holder record must carry a nonempty start key")
	require.NoError(t, first.Release())
	<-done
	require.NoError(t, secondErr)
}

func mustStartKey(t *testing.T, pid int) string {
	t.Helper()
	key, ok := processStartKey(pid)
	require.True(t, ok, "pid %d must expose its start key", pid)
	return key
}

func TestRunWithOptionsStartKeyTracksChild(t *testing.T) {
	isolateLockEnv(t)
	shortenPoll(t)
	name := "startkey-child-" + uniqueSuffix(t)
	// The seam hands the test the exact PID RunWithOptions started: it is the only PID the test ever stops.
	var childPID atomic.Int64
	orig := childStartKey
	childStartKey = func(pid int) (string, bool) {
		childPID.Store(int64(pid))
		return orig(pid)
	}
	finished := make(chan struct{})
	t.Cleanup(func() {
		if pid := int(childPID.Load()); pid > 0 {
			forceStopPID(pid)
		}
		<-finished
		childStartKey = orig
	})
	go func() {
		defer close(finished)
		_, _ = RunWithOptions(context.Background(), name, Record{Command: "sleep fixture"}, Options{Wait: time.Second}, testSleepCommand(""), os.Stdout, os.Stderr)
	}()
	var holder Record
	require.Eventually(t, func() bool {
		pid := int(childPID.Load())
		return pid > 0 && pid != os.Getpid() &&
			readJSON(filepath.Join(lockDir(name), "holder.json"), &holder) == nil &&
			holder.PID == pid && holder.StartKey != ""
	}, 10*time.Second, 20*time.Millisecond, "the record must name the child process with its start key")
	require.Equal(t, mustStartKey(t, holder.PID), holder.StartKey, "the record start key must track the child process")
}

// A waiter whose PID was reused (live process, other start key) must not head the FIFO.
func TestFirstWaiterDropsWrongKeyLiveWaiter(t *testing.T) {
	isolateLockEnv(t)
	self := os.Getpid()
	waitDir := filepath.Join(lockDir("fifo-wrongkey-"+uniqueSuffix(t)), "waiters")
	require.NoError(t, os.MkdirAll(waitDir, 0o755))
	stale := filepath.Join(waitDir, fmt.Sprintf("%020d-%010d-%d.json", 1, self, 1))
	live := filepath.Join(waitDir, fmt.Sprintf("%020d-%010d-%d.json", 2, self, 2))
	require.NoError(t, writeJSONExclusive(stale, Waiter{PID: self, Since: time.Now(), StartKey: "not-the-key"}))
	require.NoError(t, writeJSONExclusive(live, Waiter{PID: self, Since: time.Now(), StartKey: mustStartKey(t, self)}))
	first, err := firstWaiter(waitDir)
	require.NoError(t, err)
	require.Equal(t, live, first, "the wrong-key waiter must be skipped")
	_, statErr := os.Stat(stale)
	require.True(t, os.IsNotExist(statErr), "the wrong-key waiter record must be removed")
}

// A stuck record whose PID was reused is not a live holder: Release removes it.
func TestReleaseStuckRecordByStartKey(t *testing.T) {
	isolateLockEnv(t)
	self := os.Getpid()
	for _, tc := range []struct {
		name    string
		key     string
		removed bool
	}{
		{"wrong key is removed", "not-the-key", true},
		{"matching key stays", mustStartKey(t, self), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := lockDir("release-startkey-" + uniqueSuffix(t))
			require.NoError(t, os.MkdirAll(base, 0o755))
			path := filepath.Join(base, "holder.json")
			require.NoError(t, writeJSONExclusive(path, Record{PID: self, Token: "t", Stuck: true, StartKey: tc.key}))
			require.NoError(t, (&Handle{path: path, token: "t"}).Release())
			_, err := os.Stat(path)
			require.Equal(t, tc.removed, os.IsNotExist(err))
		})
	}
}

func TestListFiltersQuarantineByStartKey(t *testing.T) {
	isolateLockEnv(t)
	self := os.Getpid()
	names := map[string]string{
		"list-quarantine-wrong-" + uniqueSuffix(t):    "not-the-key",
		"list-quarantine-matching-" + uniqueSuffix(t): mustStartKey(t, self),
	}
	for name, key := range names {
		dir := filepath.Join(lockDir(name), "quarantine")
		require.NoError(t, os.MkdirAll(dir, 0o755))
		require.NoError(t, writeJSONExclusive(filepath.Join(dir, "1.json"), Record{PID: self, Token: "q", Quarantined: true, StartKey: key}))
	}
	entries, err := List()
	require.NoError(t, err)
	byName := map[string]Entry{}
	for _, e := range entries {
		byName[e.Name] = e
	}
	for name, key := range names {
		e, listed := byName[filepath.Base(lockDir(name))]
		if key == "not-the-key" {
			require.False(t, listed, "a quarantined record with a wrong start key is not listed")
			continue
		}
		require.True(t, listed, "a quarantined record with the matching start key is listed")
		require.Len(t, e.Quarantined, 1)
	}
}

// Not parallel: it replaces the process seams.
func TestRetargetKeepsLockForEitherProcess(t *testing.T) {
	isolateLockEnv(t)
	h, err := Acquire(context.Background(), "retarget-"+uniqueSuffix(t), Record{Command: "leaf"}, time.Second)
	require.NoError(t, err)
	self := os.Getpid()
	const child = 424242

	origAlive, origKey, origCreation := processAliveOf, childStartKey, processCreationOf
	alive := map[int]bool{}
	processAliveOf = func(pid int) bool { return alive[pid] }
	childStartKey = func(int) (string, bool) { return "", false }
	processCreationOf = func(int) (time.Time, bool) { return time.Time{}, false }
	t.Cleanup(func() { processAliveOf, childStartKey, processCreationOf = origAlive, origKey, origCreation })

	require.NoError(t, h.Retarget(child-1))
	require.NoError(t, h.Retarget(child))
	var r Record
	require.NoError(t, readJSON(h.path, &r))
	require.Equal(t, child, r.PID)
	require.Equal(t, self, r.OwnerPID, "a second retarget must not move the owner")

	for _, tc := range []struct {
		name         string
		owner, child bool
		held         bool
	}{
		{name: "owner died, command runs", child: true, held: true},
		{name: "command exited, owner runs", owner: true, held: true},
		{name: "both gone"},
	} {
		alive[self], alive[child] = tc.owner, tc.child
		require.Equal(t, tc.held, recordAliveFrom(r), tc.name)
	}
}

func TestRecordChildPIDClearsKeyWhenUnreadable(t *testing.T) {
	isolateLockEnv(t)
	name := "startkey-child-unreadable-" + uniqueSuffix(t)
	base := lockDir(name)
	require.NoError(t, os.MkdirAll(base, 0o755))
	require.NoError(t, writeJSONExclusive(filepath.Join(base, "holder.json"), Record{PID: os.Getpid(), Token: "t", Command: "fixture", StartKey: "stale"}))
	h := &Handle{path: filepath.Join(base, "holder.json"), token: "t"}
	orig := childStartKey
	childStartKey = func(int) (string, bool) { return "", false }
	t.Cleanup(func() { childStartKey = orig })
	require.NoError(t, updateRecord(h, func(r *Record) { recordChildPID(r, 424242) }))
	var r Record
	require.NoError(t, readJSON(h.path, &r))
	require.Equal(t, 424242, r.PID)
	require.Empty(t, r.StartKey, "an unreadable child start key must not leave the caller's key on the child record")
}

func TestLegacyRecordWithoutStartKey(t *testing.T) {
	isolateLockEnv(t)
	shortenPoll(t)
	name := "legacy-json-" + uniqueSuffix(t)
	base := lockDir(name)
	require.NoError(t, os.MkdirAll(base, 0o755))
	// StartedAt is "now": the record was written by this live process, so the
	// PID's creation time is NOT later than the record and the legacy holder
	// stays alive (a pre-2026 timestamp would now mean a reused PID).
	raw := fmt.Sprintf(`{"pid":%d,"command":"legacy","started_at":%q,"token":"legacy-token"}`, os.Getpid(), time.Now().UTC().Format(time.RFC3339Nano))
	require.NoError(t, os.WriteFile(filepath.Join(base, "holder.json"), []byte(raw), 0o600))
	var held Record
	require.NoError(t, json.Unmarshal([]byte(raw), &held))
	require.Empty(t, held.StartKey, "old JSON decodes with an empty start key")
	legacyWaiter := "legacy-waiter-json-" + uniqueSuffix(t)
	legacyWaitDir := filepath.Join(lockDir(legacyWaiter), "waiters")
	require.NoError(t, os.MkdirAll(legacyWaitDir, 0o755))
	waiterRaw := fmt.Sprintf(`{"pid":%d,"since":"2026-01-01T00:00:00Z","command":"legacy waiter"}`, os.Getpid())
	require.NoError(t, os.WriteFile(filepath.Join(legacyWaitDir, fmt.Sprintf("%020d-%010d-%d.json", 1, os.Getpid(), 1)), []byte(waiterRaw), 0o600))
	var legacyW Waiter
	require.NoError(t, json.Unmarshal([]byte(waiterRaw), &legacyW))
	require.Empty(t, legacyW.StartKey, "old waiter JSON decodes with an empty start key")
	_, err := Acquire(context.Background(), name, Record{Command: "second"}, time.Second)
	require.Error(t, err, "a legacy live holder keeps the lock")
	entries, err := List()
	require.NoError(t, err)
	found := false
	legacyWaiterListed := false
	for _, e := range entries {
		if e.Name == filepath.Base(base) && e.Holder != nil {
			found = true
		}
		if e.Name == filepath.Base(lockDir(legacyWaiter)) && len(e.Waiters) == 1 {
			legacyWaiterListed = true
		}
	}
	require.True(t, found, "a legacy live holder is listed")
	require.True(t, legacyWaiterListed, "a legacy live waiter is listed")
}

// Breaking mutation: replace h.Retarget with recordChildPID.
func TestRunWithOptionsRetargetKeepsDescendantLockOnCancellation(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix process-group regression")
	}
	isolateLockEnv(t)
	shortenPoll(t)
	name := "startkey-descendant-" + uniqueSuffix(t)
	dir := t.TempDir()
	readyPath := filepath.Join(dir, "ready")
	pidsPath := filepath.Join(dir, "pids")
	gatePath := filepath.Join(dir, "gate")
	orderPath := filepath.Join(dir, "order")
	script := `trap 'exit 0' TERM
mkfifo "$1/gate"
sh -c 'trap "" TERM
: > "$1/ready"
IFS= read -r ignored < "$1/gate"
printf "late\n" >> "$1/order"' sh "$1" &
child=$!
printf "%s %s\n" "$$" "$child" > "$1/pids"
wait "$child"`

	ctx, cancel := context.WithCancel(context.Background())
	firstDone := make(chan struct{})
	var firstCode int
	var firstErr error
	go func() {
		firstCode, firstErr = RunWithOptions(ctx, name, Record{Command: "gated descendant"}, Options{
			Wait: time.Second, Grace: 5 * time.Second,
		}, []string{"sh", "-c", script, "sh", dir}, os.Stdout, os.Stderr)
		close(firstDone)
	}()
	var leaderPID, descendantPID int
	var secondDone chan struct{}
	t.Cleanup(func() {
		cancel()
		timer := time.NewTimer(7 * time.Second)
		defer timer.Stop()
		select {
		case <-firstDone:
		case <-timer.C:
			if leaderPID > 0 {
				forceStopPID(leaderPID)
			}
			<-firstDone
		}
		if secondDone != nil {
			select {
			case <-secondDone:
			case <-time.After(7 * time.Second):
			}
		}
	})
	waitFor := func(timeout time.Duration, condition func() bool, event string) {
		t.Helper()
		timer := time.NewTimer(timeout)
		defer timer.Stop()
		ticker := time.NewTicker(10 * time.Millisecond)
		defer ticker.Stop()
		for {
			if condition() {
				return
			}
			select {
			case <-ticker.C:
			case <-timer.C:
				t.Fatalf("timed out waiting for %s", event)
			}
		}
	}
	waitFor(5*time.Second, func() bool {
		if _, err := os.Stat(readyPath); err != nil {
			return false
		}
		raw, err := os.ReadFile(pidsPath)
		if err != nil {
			return false
		}
		_, err = fmt.Sscanf(string(raw), "%d %d", &leaderPID, &descendantPID)
		return err == nil && leaderPID > 0 && descendantPID > 0
	}, "the descendant ready event")
	require.True(t, processAlive(descendantPID), "the gated descendant must still be alive")

	cancel()
	waitFor(3*time.Second, func() bool { return !processAlive(leaderPID) }, "the cancelled shell leader to exit")

	secondDone = make(chan struct{})
	var secondCode int
	var secondErr error
	go func() {
		secondCode, secondErr = RunWithOptions(context.Background(), name, Record{Command: "second contender"}, Options{Wait: 12 * time.Second},
			[]string{"sh", "-c", `printf "second\n" >> "$1/order"`, "sh", dir}, os.Stdout, os.Stderr)
		close(secondDone)
	}()
	waitFor(2*time.Second, func() bool {
		select {
		case <-secondDone:
			return true
		default:
		}
		entries, listErr := List()
		if listErr != nil {
			return false
		}
		for _, entry := range entries {
			if entry.Name == filepath.Base(lockDir(name)) && entry.Holder != nil && entry.Holder.PID == leaderPID && len(entry.Waiters) > 0 {
				return true
			}
		}
		return false
	}, "the second contender to queue or finish")

	gateWriter := platform.Command(t.Context(), "sh", "-c", `printf "go\n" > "$1"`, "sh", gatePath)
	require.NoError(t, gateWriter.Start())
	gateWriterDone := make(chan error, 1)
	go func() { gateWriterDone <- gateWriter.Wait() }()
	select {
	case err := <-gateWriterDone:
		require.NoError(t, err)
	case <-time.After(3 * time.Second):
		_ = gateWriter.Process.Kill()
		<-gateWriterDone
		t.Fatal("descendant did not open its FIFO gate")
	}
	waitFor(3*time.Second, func() bool {
		contents, readErr := os.ReadFile(orderPath)
		return readErr == nil && strings.HasPrefix(string(contents), "late\n")
	}, "the descendant's late write")
	select {
	case <-firstDone:
	case <-time.After(7 * time.Second):
		t.Fatal("first RunWithOptions did not finish after the descendant exited")
	}
	select {
	case <-secondDone:
	case <-time.After(7 * time.Second):
		t.Fatal("second RunWithOptions did not finish after the lock became free")
	}
	require.Equal(t, 1, firstCode)
	require.ErrorIs(t, firstErr, context.Canceled)
	require.NoError(t, secondErr)
	require.Zero(t, secondCode)
	contents, err := os.ReadFile(orderPath)
	require.NoError(t, err)
	require.Equal(t, "late\nsecond\n", string(contents), "real work must complete in lock order")
}
