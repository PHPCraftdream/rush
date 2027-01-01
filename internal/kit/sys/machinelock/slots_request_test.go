package machinelock

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/PHPCraftdream/rush/internal/kit/fs/filelock"
)

// Breaks if waiter publication exposes a partial final file before its complete JSON is ready.
func TestSlotWaiterPublicationIsAtomic(t *testing.T) {
	gate := t.TempDir()
	waitersDir := slotWaitersDir(gate)
	if err := os.MkdirAll(waitersDir, 0o755); err != nil {
		t.Fatal(err)
	}
	injected := errors.New("simulated interruption before publication")
	previous := waiterPublishBeforeLink
	waiterPublishBeforeLink = func(tempPath, finalPath string) error {
		if _, err := os.Stat(finalPath); !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("final waiter visible before commit: %v", err)
		}
		data, err := os.ReadFile(tempPath)
		if err != nil || !strings.Contains(string(data), `"pid"`) {
			return fmt.Errorf("staged waiter is incomplete: %q, %v", data, err)
		}
		return injected
	}
	defer func() { waiterPublishBeforeLink = previous }()
	_, err := createSlotWaiter(context.Background(), gate, waitersDir, Waiter{PID: os.Getpid(), Command: "publication"}, time.Now)
	if !errors.Is(err, injected) {
		t.Fatalf("create waiter err = %v, want injected interruption", err)
	}
	entries, err := os.ReadDir(waitersDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("published queue entries = %v, want none after interruption", entries)
	}
}

// Breaks if malformed recovery drops a fresh legacy writer or retains an aged record.
func TestSlotMalformedWaiterRecoveryPreservesFreshLegacyWriter(t *testing.T) {
	gate := t.TempDir()
	waitersDir := slotWaitersDir(gate)
	if err := os.MkdirAll(waitersDir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(waitersDir, fmt.Sprintf("%020d-%010d-%d.json", 1, os.Getpid(), 1))
	if err := os.WriteFile(path, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if first, err := firstWaiter(waitersDir); err != nil || first != path {
		t.Fatalf("fresh legacy waiter first=%q err=%v, want preserved %q", first, err, path)
	}
	old := time.Now().Add(-slotStaleGrace - time.Second)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	if first, err := firstWaiter(waitersDir); err != nil || first != "" {
		t.Fatalf("aged malformed waiter first=%q err=%v, want cleared", first, err)
	}
}

// Breaks if waiter publication replaces an existing final filename on collision.
func TestSlotWaiterPublicationDoesNotReplaceCollision(t *testing.T) {
	waitersDir := filepath.Join(t.TempDir(), "waiters")
	if err := os.MkdirAll(waitersDir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(waitersDir, "committed.json")
	if err := os.WriteFile(path, []byte("original"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := writeWaiterExclusive(path, Waiter{PID: os.Getpid(), Command: "replacement"}); !errors.Is(err, os.ErrExist) {
		t.Fatalf("write collision err = %v, want os.ErrExist", err)
	}
	data, err := os.ReadFile(path)
	if err != nil || string(data) != "original" {
		t.Fatalf("existing waiter = %q, %v; want unchanged original", data, err)
	}
}

// Breaking line: early `limit <= 0` must return without gate writes.
func TestAcquireRequestSlotUnlimitedDoesNotResolveOrCreateDirectory(t *testing.T) {
	root := t.TempDir()
	release, err := AcquireRequestSlot(context.Background(), root, "provider", 0, nil, nil)
	if err != nil {
		t.Fatalf("AcquireRequestSlot error = %v, want nil", err)
	}
	if release != nil {
		t.Fatal("AcquireRequestSlot returned a release function for an unlimited request")
	}
	if _, err := os.Stat(filepath.Join(root, "provider-slots")); !os.IsNotExist(err) {
		t.Fatalf("provider slots directory stat error = %v, want not-exist", err)
	}
}

// Breaking line: per-provider gates must be distinct hashed siblings.
func TestAcquireRequestSlotUsesDistinctProviderDirectories(t *testing.T) {
	root := t.TempDir()
	releaseA, err := AcquireRequestSlot(context.Background(), root, "provider-a", 1, nil, nil)
	if err != nil {
		t.Fatalf("acquire provider-a: %v", err)
	}
	defer releaseA()
	releaseB, err := AcquireRequestSlot(context.Background(), root, "provider-b", 1, nil, nil)
	if err != nil {
		t.Fatalf("acquire provider-b: %v", err)
	}
	defer releaseB()

	gateA, gateB := requestSlotGateDir(root, "provider-a"), requestSlotGateDir(root, "provider-b")
	wantParent := filepath.Join(root, "provider-slots")
	if gateA == gateB || filepath.Dir(gateA) != wantParent || filepath.Dir(gateB) != wantParent {
		t.Fatalf("provider gates = %q and %q, want distinct children of %q", gateA, gateB, wantParent)
	}
	for _, gate := range []string{gateA, gateB} {
		if _, err := os.Stat(filepath.Join(gate, "holders", "slot-0.json")); err != nil {
			t.Fatalf("provider gate holder missing at %q: %v", gate, err)
		}
	}
}

// Breaking line: the one-minute throttle in AcquireRequestSlot, and the
// deferred removal of the waiter record after cancellation.
func TestAcquireRequestSlotReportsImmediatelyThrottlesAndCleansCancellation(t *testing.T) {
	root := t.TempDir()
	oldNow, oldPollC := requestSlotNow, requestSlotPollC
	t.Cleanup(func() { requestSlotNow, requestSlotPollC = oldNow, oldPollC })
	// Written only while the waiter is parked in its select: the channel
	// operations order every access.
	fakeNow := time.Unix(1_700_000_000, 0)
	requestSlotNow = func() time.Time { return fakeNow }
	pollC := make(chan time.Time)
	requestSlotPollC = func() <-chan time.Time { return pollC }

	gate := requestSlotGateDir(root, "provider")
	holder, _, err := AcquireSlot(t.Context(), SlotOptions{GateDir: gate, Limit: 1})
	if err != nil {
		t.Fatalf("seed holder: %v", err)
	}
	defer func() { _ = holder.Release() }()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	waits := 0
	polled := make(chan int)
	done := make(chan error, 1)
	go func() {
		_, err := AcquireRequestSlot(ctx, root, "provider", 1, func() { waits++ }, func() { polled <- waits })
		done <- err
	}()
	if n := <-polled; n != 1 {
		t.Fatalf("wait reports after the first refusal = %d, want 1", n)
	}
	if n := slotCountRecords(t, filepath.Join(gate, "waiters")); n != 1 {
		t.Fatalf("waiter records = %d, want 1", n)
	}
	if got := RequestWaiters(root)[os.Getpid()]; len(got) != 1 || got[0] != "provider" {
		t.Fatalf("RequestWaiters()[%d] = %v, want [provider]", os.Getpid(), got)
	}
	for _, step := range []struct {
		advance time.Duration
		want    int
	}{{59 * time.Second, 1}, {time.Second, 2}, {time.Second, 2}} {
		fakeNow = fakeNow.Add(step.advance)
		pollC <- fakeNow
		if n := <-polled; n != step.want {
			t.Fatalf("wait reports %s later = %d, want %d", step.advance, n, step.want)
		}
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("acquire error = %v, want context.Canceled", err)
	}
	if n := slotCountRecords(t, filepath.Join(gate, "waiters")); n != 0 {
		t.Fatalf("waiter records after cancellation = %d, want 0", n)
	}
}

// Breaking line: lockCtx in AcquireSlot. With the caller's ctx instead, a gate
// lock held by a hung process keeps --slot-wait from ever expiring.
func TestSlotWaitExpiresWhileTheGateLockIsHeld(t *testing.T) {
	oldSnapshotWait := slotTimeoutSnapshotWait
	slotTimeoutSnapshotWait = 10 * time.Millisecond
	t.Cleanup(func() { slotTimeoutSnapshotWait = oldSnapshotWait })
	gate := t.TempDir()
	guard, err := filelock.TryAcquireFileLock(slotWaiterLockPath(gate))
	if err != nil {
		t.Fatalf("hold the gate lock: %v", err)
	}
	defer func() { _ = guard.Release() }()

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	_, _, err = AcquireSlot(ctx, SlotOptions{GateDir: gate, Limit: 1, Wait: 50 * time.Millisecond})
	if !errors.Is(err, ErrSlotWaitTimeout) {
		t.Fatalf("acquire error = %v, want ErrSlotWaitTimeout", err)
	}
	if n := slotCountRecords(t, slotWaitersDir(gate)); n != 0 {
		t.Fatalf("waiter records after the timeout = %d, want 0", n)
	}
}

// Breaking line: two requests queue in registration order even when fake time ties or moves backwards.
func TestSlotWaiterRegistrationUsesMonotonicFIFOSequence(t *testing.T) {
	gate := t.TempDir()
	holder, _, err := AcquireSlot(context.Background(), SlotOptions{GateDir: gate, Limit: 1})
	if err != nil {
		t.Fatalf("seed holder: %v", err)
	}
	defer holder.Release()

	base := time.Unix(1_700_000_000, 0)
	times := []time.Time{base, base, base.Add(-time.Second)}
	registered := make(chan int, len(times))
	cancel := make([]context.CancelFunc, len(times))
	done := make(chan error, len(times))
	for i, stamp := range times {
		ctx, stop := context.WithCancel(context.Background())
		cancel[i] = stop
		go func(i int, stamp time.Time) {
			_, _, acquireErr := AcquireSlot(ctx, SlotOptions{
				GateDir: gate, Limit: 1, Command: fmt.Sprintf("waiter-%d", i),
				Now:          func() time.Time { return stamp },
				onRegistered: func() { registered <- i },
			})
			done <- acquireErr
		}(i, stamp)
		if got := <-registered; got != i {
			t.Fatalf("registration callback = %d, want %d", got, i)
		}
	}

	entries, err := os.ReadDir(filepath.Join(gate, "waiters"))
	if err != nil {
		t.Fatalf("read waiter records: %v", err)
	}
	if len(entries) != len(times) {
		t.Fatalf("waiter records = %d, want %d", len(entries), len(times))
	}
	for i, entry := range entries {
		var waiter Waiter
		if err := readJSON(filepath.Join(gate, "waiters", entry.Name()), &waiter); err != nil {
			t.Fatalf("read waiter %q: %v", entry.Name(), err)
		}
		if want := fmt.Sprintf("waiter-%d", i); waiter.Command != want {
			t.Fatalf("FIFO waiter %d command = %q, want %q", i, waiter.Command, want)
		}
	}
	for _, stop := range cancel {
		stop()
	}
	for range times {
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Fatalf("waiter exit = %v, want context.Canceled", err)
		}
	}
}

// Breaking line: liveSlotHolders prunes the dead holder; the gate lock is held
// while a slot is claimed; the second request waits for the first to finish.
func TestSlotTwoAcquirersPruneDeadHolderUnderTheGateLock(t *testing.T) {
	gate := t.TempDir()
	holdersDir := filepath.Join(gate, "holders")
	if err := os.MkdirAll(holdersDir, 0o755); err != nil {
		t.Fatalf("mkdir holders: %v", err)
	}
	if err := writeJSONExclusive(filepath.Join(holdersDir, "slot-0.json"), Record{
		PID: slotDeadPID, Token: "dead", StartedAt: time.Unix(1, 0),
	}); err != nil {
		t.Fatalf("seed dead holder: %v", err)
	}
	live, err := claimSlotNumber(holdersDir, 1, SlotOptions{GateDir: gate, Command: "live"}, time.Now, "")
	if err != nil {
		t.Fatalf("seed live holder: %v", err)
	}
	defer live.Release()

	oldBeforeAdmit := slotBeforeAdmit
	firstAtAdmission := make(chan struct{})
	allowFirstClaim := make(chan struct{})
	var blockOnce atomic.Bool
	slotBeforeAdmit = func() {
		if blockOnce.CompareAndSwap(false, true) {
			lock, lockErr := filelock.TryAcquireFileLock(slotWaiterLockPath(gate))
			if lockErr == nil {
				_ = lock.Release()
				t.Error("admission seam did not hold the waiter registration lock")
			} else {
				var contended *filelock.ErrLockContended
				if !errors.As(lockErr, &contended) {
					t.Errorf("nonblocking waiter lock attempt = %v, want contention", lockErr)
				}
			}
			close(firstAtAdmission)
			<-allowFirstClaim
		}
	}
	t.Cleanup(func() { slotBeforeAdmit = oldBeforeAdmit })

	firstRegistered := make(chan struct{}, 1)
	firstDone := make(chan slotOutcome, 1)
	go func() {
		h, waited, acquireErr := AcquireSlot(context.Background(), SlotOptions{
			GateDir: gate, Limit: 2, Command: "first", onRegistered: func() { firstRegistered <- struct{}{} },
		})
		firstDone <- slotOutcome{h: h, waited: waited, err: acquireErr}
	}()
	<-firstRegistered
	<-firstAtAdmission

	secondBlocked := make(chan struct{}, 1)
	secondDone := make(chan slotOutcome, 1)
	go func() {
		h, waited, acquireErr := AcquireSlot(context.Background(), SlotOptions{
			GateDir: gate, Limit: 2, Command: "second",
			onBlocked: func() {
				select {
				case secondBlocked <- struct{}{}:
				default:
				}
			},
		})
		secondDone <- slotOutcome{h: h, waited: waited, err: acquireErr}
	}()
	close(allowFirstClaim)
	first := <-firstDone
	if first.err != nil || first.h == nil {
		t.Fatalf("first acquire = %+v", first)
	}
	<-secondBlocked
	if _, err := os.Stat(filepath.Join(holdersDir, "slot-0.json")); err != nil {
		t.Fatalf("dead numbered holder was not pruned/reclaimed: %v", err)
	}
	select {
	case second := <-secondDone:
		t.Fatalf("second acquired while first still held slot: %+v", second)
	default:
	}
	if err := first.h.Release(); err != nil {
		t.Fatalf("release first: %v", err)
	}
	second := <-secondDone
	if second.err != nil || second.h == nil || !second.waited {
		t.Fatalf("second acquire = %+v", second)
	}
	if err := second.h.Release(); err != nil {
		t.Fatalf("release second: %v", err)
	}
}

// Breaking line: diagnostics returns sorted unique live providers and leaves stale waiter records untouched.
func TestRequestWaitersListsDistinctLiveProviders(t *testing.T) {
	root := t.TempDir()
	pid := os.Getpid()
	startKey, ok := processStartKey(pid)
	if !ok {
		t.Fatal("read current process start key")
	}
	for i, provider := range []string{"zeta", "alpha", "alpha"} {
		gate := requestSlotGateDir(root, provider)
		waiters := filepath.Join(gate, "waiters")
		if err := os.MkdirAll(waiters, 0o755); err != nil {
			t.Fatalf("mkdir waiters: %v", err)
		}
		name := fmt.Sprintf("%020d-%010d-%d-%s.json", time.Now().UnixNano(), pid, i, provider)
		if err := writeJSONExclusive(filepath.Join(waiters, name), Waiter{PID: pid, Command: provider, StartKey: startKey}); err != nil {
			t.Fatalf("write %s waiter: %v", provider, err)
		}
	}
	deadDir := filepath.Join(requestSlotGateDir(root, "dead"), "waiters")
	if err := os.MkdirAll(deadDir, 0o755); err != nil {
		t.Fatalf("mkdir dead waiters: %v", err)
	}
	wrong := filepath.Join(deadDir, fmt.Sprintf("%020d-%010d-dead.json", time.Now().UnixNano(), pid))
	if err := writeJSONExclusive(wrong, Waiter{PID: pid, Command: "dead", StartKey: "wrong-start-key"}); err != nil {
		t.Fatalf("write dead waiter: %v", err)
	}

	got := RequestWaiters(root)[pid]
	if len(got) != 2 || got[0] != "alpha" || got[1] != "zeta" {
		t.Fatalf("RequestWaiters()[%d] = %v, want [alpha zeta]", pid, got)
	}
	if _, err := os.Stat(wrong); err != nil {
		t.Fatalf("read-only RequestWaiters removed stale waiter: %v", err)
	}
}

// Breaking line: every dead numbered slot is reclaimed before a live request claims it.
func TestSlotDeadProcessReclaimsMultipleSlotsOwnedByOnePID(t *testing.T) {
	gate := t.TempDir()
	holdersDir := filepath.Join(gate, "holders")
	if err := os.MkdirAll(holdersDir, 0o755); err != nil {
		t.Fatalf("mkdir holders: %v", err)
	}
	for i := 0; i < 2; i++ {
		record := Record{PID: slotDeadPID, Token: "dead", StartedAt: time.Now().Add(-time.Hour)}
		path := filepath.Join(holdersDir, fmt.Sprintf("slot-%d.json", i))
		if err := writeJSONExclusive(path, record); err != nil {
			t.Fatalf("seed dead slot %d: %v", i, err)
		}
	}
	handles := make([]*SlotHandle, 0, 2)
	for i := 0; i < 2; i++ {
		h, _, err := AcquireSlot(context.Background(), SlotOptions{GateDir: gate, Limit: 2})
		if err != nil {
			t.Fatalf("reclaim slot %d: %v", i, err)
		}
		handles = append(handles, h)
	}
	defer func() {
		for _, h := range handles {
			_ = h.Release()
		}
	}()
	if n := slotCountRecords(t, holdersDir); n != 2 {
		t.Fatalf("live slots after reclaim = %d, want 2", n)
	}
	for _, h := range handles {
		var record Record
		if err := readJSON(h.path, &record); err != nil {
			t.Fatalf("read reclaimed slot: %v", err)
		}
		if record.PID != os.Getpid() {
			t.Fatalf("reclaimed slot PID = %d, want %d", record.PID, os.Getpid())
		}
	}
}
