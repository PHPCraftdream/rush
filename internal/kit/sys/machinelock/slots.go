package machinelock

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/PHPCraftdream/rush/internal/kit/fs/filelock"
)

// ErrSlotWaitTimeout is returned (wrapped by *SlotTimeoutError) when
// --slot-wait expires before a slot is granted.
var ErrSlotWaitTimeout = errors.New("timed out waiting for a run slot")

// slotStatusInterval is the bounded default cadence for wait status reports;
// a waiter never spins reporting faster than once a minute in production.
var slotStatusInterval = time.Minute

// slotStaleGrace bounds how long an unreadable numbered holder record stays
// conservatively live: the create-to-write window is microseconds in normal
// operation, the grace protects a concurrent writer.
var slotStaleGrace = 30 * time.Second

// slotClaimCreate creates one numbered slot record atomically; a package
// seam so tests can inject transient create failures.
var slotClaimCreate = writeJSONExclusive

// slotTimeoutSnapshotWait bounds the wait for the gate lock when an expired
// --slot-wait lists the holders it waited for.
var slotTimeoutSnapshotWait = time.Second

// slotTokenCounter disambiguates two acquisitions in the same process that
// land on the same nanosecond timestamp, so holder tokens never collide.
var slotTokenCounter atomic.Int64

// slotBeforeAdmit, when non-nil, is called by AcquireSlot on the head-waiter
// path exactly once per admission attempt, immediately before the numbered
// slot claim loop. It is nil in production; same-package tests use it to
// inject competing commits between the liveness read and the claim.
var slotBeforeAdmit func()

// SlotPollInterval returns the bounded acquisition poll cadence (the wait
// between admission attempts, default 150ms), so callers can align their own
// reporting (e.g. slot_wait_ms) with waits the gate actually observed.
func SlotPollInterval() time.Duration { return pollInterval }

// SlotStatus is a snapshot of the gate at one instant.
type SlotStatus struct {
	Limit         int
	Holders       []Record // Live holders, oldest first (StartedAt ascending).
	HolderCount   int
	OldestPID     int
	OldestAge     time.Duration
	QueuePosition int // 1-based position among live waiters; 0 if not waiting.
}

// SlotTimeoutError reports a wait that hit its bound.
type SlotTimeoutError struct {
	Wait   time.Duration
	Status SlotStatus
}

// Error names the wait duration and every live holder blocking the line.
func (e *SlotTimeoutError) Error() string {
	var b strings.Builder
	fmt.Fprintf(&b, "timed out waiting for a run slot after %s", e.Wait)
	if len(e.Status.Holders) == 0 {
		b.WriteString("; no live holders recorded")
		return b.String()
	}
	b.WriteString("; live holders:")
	for _, h := range e.Status.Holders {
		fmt.Fprintf(&b, " pid=%d age=%s cmd=%q;", h.PID, time.Since(h.StartedAt).Round(time.Second), h.Command)
	}
	return b.String()
}

// Unwrap returns ErrSlotWaitTimeout so callers can match it with errors.Is.
func (e *SlotTimeoutError) Unwrap() error { return ErrSlotWaitTimeout }

// SlotOptions configures AcquireSlot.
type SlotOptions struct {
	GateDir        string        // Required; e.g. <global-data-dir>/run-slots.
	Limit          int           // Required; > 0.
	Wait           time.Duration // 0 = no bound.
	Command        string
	Checkout       string
	StatusInterval time.Duration // 0 = time.Minute (bounded status cadence).
	Poll           time.Duration // 0 = pollInterval (bounded poll, default 150ms).
	OnWait         func(SlotStatus)
	Now            func() time.Time // Nil = time.Now; test/fake clock seam.

	// Test seams (same-package tests drive waits/ticks with channels).
	waitC   <-chan time.Time
	statusC <-chan time.Time
	pollC   <-chan time.Time

	// onRegistered fires after the waiter record is committed and the registration lock is released.
	onRegistered func()

	// onBlocked fires after every failed admission check, the first included.
	onBlocked func()
}

// SlotHandle owns one acquired slot until Release.
type SlotHandle struct{ path, token, gateDir string }

// Release removes this handle's holder record. It is nil-safe and
// idempotent: a crashed holder leaves a dead record that the next poller
// takes over, so a missing or foreign record is a no-op, never an error.
func (h *SlotHandle) Release() error {
	if h == nil || h.path == "" {
		return nil
	}
	var r Record
	if err := readJSON(h.path, &r); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if r.Token != h.token {
		return nil
	}
	return removeRetry(h.path)
}

func slotHoldersDir(gate string) string     { return filepath.Join(gate, "holders") }
func slotWaitersDir(gate string) string     { return filepath.Join(gate, "waiters") }
func slotWaiterLockPath(gate string) string { return filepath.Join(gate, ".waiters.lock") }

// requestSlotGateDir stores each hashed provider gate alongside run-slots.
func requestSlotGateDir(root, provider string) string {
	sum := sha256.Sum256([]byte(provider))
	return filepath.Join(root, "provider-slots", hex.EncodeToString(sum[:]))
}

// Test seams of AcquireRequestSlot; production keeps the defaults.
var (
	requestSlotNow   = time.Now
	requestSlotPollC func() <-chan time.Time
)

// AcquireRequestSlot acquires one provider request slot under root, the
// directory of the global data file; a non-positive limit never touches the
// gate. While the request waits, onWait fires at once and then at most once a
// minute, and onPoll fires on every poll; both may be nil.
func AcquireRequestSlot(ctx context.Context, root, provider string, limit int, onWait, onPoll func()) (func(), error) {
	if limit <= 0 {
		return nil, nil
	}
	if strings.TrimSpace(provider) == "" {
		return nil, errors.New("provider must not be empty")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var reported time.Time
	opts := SlotOptions{
		GateDir: requestSlotGateDir(root, provider),
		Limit:   limit,
		Command: provider,
		onBlocked: func() {
			if now := requestSlotNow(); onWait != nil && (reported.IsZero() || now.Sub(reported) >= time.Minute) {
				reported = now
				onWait()
			}
			if onPoll != nil {
				onPoll()
			}
		},
	}
	if requestSlotPollC != nil {
		opts.pollC = requestSlotPollC()
	}
	h, _, err := AcquireSlot(ctx, opts)
	if err != nil {
		return nil, err
	}
	return func() { _ = h.Release() }, nil
}

// RequestWaiters returns distinct provider names for each live waiter PID.
// It is read-only: stale waiter records are ignored but never removed.
func RequestWaiters(root string) map[int][]string {
	result := make(map[int][]string)
	seen := make(map[int]map[string]struct{})
	providerRoot := filepath.Join(root, "provider-slots")
	providers, err := os.ReadDir(providerRoot)
	if err != nil {
		return result
	}
	for _, provider := range providers {
		if !provider.IsDir() {
			continue
		}
		waitersDir := filepath.Join(providerRoot, provider.Name(), "waiters")
		entries, err := os.ReadDir(waitersDir)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			if entry.IsDir() {
				continue
			}
			var waiter Waiter
			if readJSON(filepath.Join(waitersDir, entry.Name()), &waiter) != nil || waiter.PID <= 0 {
				continue
			}
			if !recordAlive(waiter.PID, waiter.StartKey) {
				continue
			}
			if seen[waiter.PID] == nil {
				seen[waiter.PID] = make(map[string]struct{})
			}
			if _, ok := seen[waiter.PID][waiter.Command]; ok {
				continue
			}
			seen[waiter.PID][waiter.Command] = struct{}{}
			result[waiter.PID] = append(result[waiter.PID], waiter.Command)
		}
	}
	for pid := range result {
		sort.Strings(result[pid])
	}
	return result
}

// slotPIDFromName parses the PID prefix of a holder filename; holder tokens
// always start with the owning PID so unreadable records stay attributable.
func slotPIDFromName(name string) (int, bool) {
	prefix, _, _ := strings.Cut(name, "-")
	pid, err := strconv.Atoi(prefix)
	return pid, err == nil && pid > 0
}

// liveSlotHolders lists live holder records oldest first, pruning dead ones
// on the way. A dead holder never blocks the line: pruning here means the
// head waiter acquires on its next poll. An unreadable record is judged by
// the PID in its filename and otherwise counted conservatively as live, so
// a half-written record never over-admits a second holder.
func liveSlotHolders(gate string, now func() time.Time) ([]Record, error) {
	dir := slotHoldersDir(gate)
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var live []Record
	for _, e := range entries {
		if e.IsDir() || strings.HasPrefix(e.Name(), ".tmp-") {
			continue
		}
		path := filepath.Join(dir, e.Name())
		var r Record
		if err := readJSON(path, &r); err != nil || r.PID <= 0 {
			pid, _ := slotPIDFromName(e.Name())
			if pid > 0 && !processAlive(pid) {
				_ = removeRetry(path)
				continue
			}
			// A crash between the O_EXCL create and the JSON write leaves an
			// empty or unparseable numbered record: prune it once it outlives
			// the grace instead of counting a live PID:0 holder forever.
			if st, serr := os.Stat(path); serr == nil && now().Sub(st.ModTime()) > slotStaleGrace {
				_ = removeRetry(path)
				continue
			}
			live = append(live, Record{PID: pid, StartedAt: now()})
			continue
		}
		if !recordAliveFrom(r) {
			_ = removeRetry(path)
			continue
		}
		live = append(live, r)
	}
	sort.Slice(live, func(i, j int) bool { return live[i].StartedAt.Before(live[j].StartedAt) })
	return live, nil
}

// slotWaiterEntry pairs a live waiter record with its queue file path.
type slotWaiterEntry struct {
	path   string
	waiter Waiter
}

// liveSlotWaiters lists live waiter records in FIFO order (filenames carry a
// monotonic nanosecond stamp), pruning dead waiters so a killed waiter
// blocks nobody. An unreadable record is treated as alive and kept, matching
// firstWaiter semantics.
func liveSlotWaiters(gate string) ([]slotWaiterEntry, error) {
	dir := slotWaitersDir(gate)
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		if !e.IsDir() {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	var live []slotWaiterEntry
	for _, name := range names {
		path := filepath.Join(dir, name)
		var w Waiter
		if readJSON(path, &w) == nil && w.PID > 0 && !recordAlive(w.PID, w.StartKey) {
			_ = removeRetry(path)
			continue
		}
		live = append(live, slotWaiterEntry{path: path, waiter: w})
	}
	return live, nil
}

// slotSnapshot prunes and reads both sides of the gate at one instant.
func slotSnapshot(ctx context.Context, opts SlotOptions, now func() time.Time, wpath string) (SlotStatus, error) {
	guard, err := filelock.AcquireFileLockContext(ctx, slotWaiterLockPath(opts.GateDir))
	if err != nil {
		return SlotStatus{}, err
	}
	defer func() { _ = guard.Release() }()

	holders, err := liveSlotHolders(opts.GateDir, now)
	if err != nil {
		return SlotStatus{}, err
	}
	waiters, err := liveSlotWaiters(opts.GateDir)
	if err != nil {
		return SlotStatus{}, err
	}
	st := SlotStatus{Limit: opts.Limit, Holders: holders, HolderCount: len(holders)}
	if len(holders) > 0 {
		oldest := holders[0]
		st.OldestPID = oldest.PID
		st.OldestAge = now().Sub(oldest.StartedAt)
	}
	for i, e := range waiters {
		if e.path == wpath {
			st.QueuePosition = i + 1
			break
		}
	}
	return st, nil
}

// claimSlotNumber commits one numbered slot file atomically via
// slotClaimCreate (O_EXCL): ErrExist means that slot number is already
// taken and the caller must try the next number. The exclusive create is
// the whole commit — no temp file, no rename — so two waiters racing on the
// same number can never both become holders, and with only Limit distinct
// numbered files the live holder count can never exceed the limit in any
// interleaving. The token embeds pid, timestamp and a process-local
// counter, letting Release remove only this acquisition's file.
func claimSlotNumber(dir string, i int, opts SlotOptions, now func() time.Time, startKey string) (*SlotHandle, error) {
	ts := now()
	pid := os.Getpid()
	seq := slotTokenCounter.Add(1)
	token := fmt.Sprintf("%d-%d-%d", pid, ts.UnixNano(), seq)
	// Checkout (cwd) is recorded for diagnostics only; nothing branches on it.
	rec := Record{
		PID:       pid,
		Command:   opts.Command,
		StartedAt: ts,
		Checkout:  opts.Checkout,
		Token:     token,
		StartKey:  startKey,
	}
	if rec.Checkout == "" {
		rec.Checkout, _ = os.Getwd()
	}
	final := filepath.Join(dir, fmt.Sprintf("slot-%d.json", i))
	if err := slotClaimCreate(final, rec); err != nil {
		return nil, err
	}
	return &SlotHandle{path: final, token: token, gateDir: opts.GateDir}, nil
}

// createSlotWaiter assigns serialized FIFO order under the short gate lock.
// Its stamp advances beyond the newest entry, including equal/backwards clocks.
func createSlotWaiter(ctx context.Context, gate, waitersDir string, waiter Waiter, now func() time.Time) (string, error) {
	guard, err := filelock.AcquireFileLockContext(ctx, slotWaiterLockPath(gate))
	if err != nil {
		return "", err
	}
	defer func() { _ = guard.Release() }()

	var latest int64
	entries, err := os.ReadDir(waitersDir)
	if err != nil {
		return "", err
	}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		stamp, _, _ := strings.Cut(entry.Name(), "-")
		seq, parseErr := strconv.ParseInt(stamp, 10, 64)
		if parseErr == nil && seq > latest {
			latest = seq
		}
	}
	seq := now().UnixNano()
	if seq < 0 {
		seq = 0
	}
	if seq <= latest {
		seq = latest + 1
	}
	waiter.Since = time.Unix(0, seq)
	name := fmt.Sprintf("%020d-%010d-%d.json", seq, waiter.PID, slotTokenCounter.Add(1))
	path := filepath.Join(waitersDir, name)
	if err := writeJSONExclusive(path, waiter); err != nil {
		return "", err
	}
	return path, nil
}

// admitSlot serializes queue inspection and numbered-slot claim with waiter
// registration. The lock is released before the caller snapshots or waits. A
// nil handle without an error means the caller has to keep waiting.
func admitSlot(ctx context.Context, opts SlotOptions, holdersDir, waitersDir, wpath string, now func() time.Time, startKey string, timerC <-chan time.Time) (h *SlotHandle, expired bool, err error) {
	guard, err := filelock.AcquireFileLockContext(ctx, slotWaiterLockPath(opts.GateDir))
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = guard.Release() }()

	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	select {
	case <-timerC:
		return nil, true, nil
	default:
	}

	holders, err := liveSlotHolders(opts.GateDir, now)
	if err != nil {
		return nil, false, err
	}
	if len(holders) >= opts.Limit {
		return nil, false, nil
	}
	head, err := firstWaiter(waitersDir)
	if err != nil {
		return nil, false, err
	}
	if head != wpath {
		return nil, false, nil
	}
	if slotBeforeAdmit != nil {
		slotBeforeAdmit()
	}
	for i := 0; i < opts.Limit; i++ {
		select {
		case <-timerC:
			return nil, true, nil
		default:
		}
		h, claimErr := claimSlotNumber(holdersDir, i, opts, now, startKey)
		if claimErr == nil {
			_ = removeRetry(wpath)
			return h, false, nil
		}
		if errors.Is(claimErr, os.ErrExist) || transientCreateError(claimErr) {
			continue // Taken, or Windows delete-pending: try the next number.
		}
		return nil, false, claimErr
	}
	return nil, false, nil
}

// AcquireSlot blocks until this process holds one of opts.Limit slots, ctx is
// done, or opts.Wait expires. Only the FIFO head may claim a numbered slot
// file (fairness), and the claim itself is an atomic exclusive create, so
// with only Limit distinct numbered files the holder count never exceeds the
// limit in any interleaving. The poll interval is bounded at 150ms (package
// pollInterval) and status reporting at one minute, so waiting costs are
// bounded without a daemon.
func AcquireSlot(ctx context.Context, opts SlotOptions) (*SlotHandle, bool, error) {
	if opts.Limit <= 0 {
		return nil, false, errors.New("slot limit must be greater than zero")
	}
	if strings.TrimSpace(opts.GateDir) == "" {
		return nil, false, errors.New("slot gate directory must not be empty")
	}
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	poll := opts.Poll
	if poll <= 0 {
		poll = pollInterval
	}
	statusEvery := opts.StatusInterval
	if statusEvery <= 0 {
		statusEvery = slotStatusInterval
	}
	holdersDir, waitersDir := slotHoldersDir(opts.GateDir), slotWaitersDir(opts.GateDir)
	if err := os.MkdirAll(holdersDir, 0o755); err != nil {
		return nil, false, fmt.Errorf("create slot holders directory: %w", err)
	}
	if err := os.MkdirAll(waitersDir, 0o755); err != nil {
		return nil, false, fmt.Errorf("create slot waiters directory: %w", err)
	}

	// The bound covers the waits for the gate lock too, registration included.
	var timerC <-chan time.Time
	lockCtx := ctx
	if opts.waitC != nil {
		timerC = opts.waitC
	} else if opts.Wait > 0 {
		timer := time.NewTimer(opts.Wait)
		defer timer.Stop()
		timerC = timer.C
		var cancel context.CancelFunc
		lockCtx, cancel = context.WithTimeout(ctx, opts.Wait)
		defer cancel()
	}
	wpath := ""
	timedOut := func() error {
		// The snapshot only describes the holders: a held lock may not extend the bound.
		snapCtx, cancel := context.WithTimeout(ctx, slotTimeoutSnapshotWait)
		defer cancel()
		st, err := slotSnapshot(snapCtx, opts, now, wpath)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if !errors.Is(err, context.DeadlineExceeded) {
				return err
			}
			st = SlotStatus{Limit: opts.Limit}
		}
		return &SlotTimeoutError{Wait: opts.Wait, Status: st}
	}
	lockExpired := func(err error) bool {
		return ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded)
	}

	pid := os.Getpid()
	startKey, _ := processStartKey(pid)
	waiter := Waiter{PID: pid, Command: opts.Command, StartKey: startKey}
	wpath, err := createSlotWaiter(lockCtx, opts.GateDir, waitersDir, waiter, now)
	if err != nil {
		if lockExpired(err) {
			return nil, false, timedOut()
		}
		return nil, false, err
	}
	if opts.onRegistered != nil {
		opts.onRegistered()
	}
	// Retried like Acquire: a concurrent poller reading this file makes a
	// plain remove fail on Windows, and a stale record would head the FIFO.
	defer func() { _ = removeRetry(wpath) }()

	var statusC <-chan time.Time
	if opts.statusC != nil {
		statusC = opts.statusC
	} else {
		ticker := time.NewTicker(statusEvery)
		defer ticker.Stop()
		statusC = ticker.C
	}

	first := true
	reportPending := opts.OnWait != nil
	for {
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
		h, expired, admitErr := admitSlot(lockCtx, opts, holdersDir, waitersDir, wpath, now, startKey, timerC)
		if admitErr != nil && !lockExpired(admitErr) {
			return nil, false, admitErr
		}
		if expired || admitErr != nil {
			return nil, false, timedOut()
		}
		if h != nil {
			return h, !first, nil
		}
		if opts.onBlocked != nil {
			opts.onBlocked()
		}
		first = false
		pollC := opts.pollC
		if pollC == nil {
			pollC = time.After(poll)
		}
		select {
		case <-ctx.Done():
			return nil, false, ctx.Err()
		case <-timerC:
			return nil, false, timedOut()
		case <-statusC:
			// A tick that lands after cancellation must not report.
			if err := ctx.Err(); err != nil {
				return nil, false, err
			}
			if opts.OnWait != nil {
				st, serr := slotSnapshot(lockCtx, opts, now, wpath)
				if serr != nil && lockExpired(serr) {
					return nil, false, timedOut()
				}
				if serr != nil {
					return nil, false, serr
				}
				opts.OnWait(st)
			}
		case <-pollC:
			// The first OnWait fires here, not on the failed attempt, so a
			// reported wait has always lasted at least one poll interval.
			if reportPending {
				reportPending = false
				st, serr := slotSnapshot(lockCtx, opts, now, wpath)
				if serr != nil && lockExpired(serr) {
					return nil, false, timedOut()
				}
				if serr != nil {
					return nil, false, serr
				}
				opts.OnWait(st)
			}
		}
	}
}
