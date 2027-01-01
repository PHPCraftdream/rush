package machinelock

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/PHPCraftdream/rush/internal/kit/fs/filelock"
	"github.com/PHPCraftdream/rush/internal/kit/sys/platform"
	"github.com/PHPCraftdream/rush/internal/kit/sys/procinfo"
	"github.com/PHPCraftdream/rush/internal/kit/sys/proctrack"
)

// pollInterval is a variable so tests can shorten the acquisition poll.
var pollInterval = 150 * time.Millisecond

const (
	removeRetryWindow = 2 * time.Second
	removeRetryStep   = 10 * time.Millisecond
	recordGuardWait   = 5 * time.Second
	forceStopWait     = 5 * time.Second
)

// recordGuardPath names the file lock that makes each read-then-write of a
// holder record atomic across processes.
func recordGuardPath(holder string) string { return holder + ".guard" }

func guardRecord(holder string) (*filelock.FileLock, error) {
	ctx, cancel := context.WithTimeout(context.Background(), recordGuardWait)
	defer cancel()
	return filelock.AcquireFileLockContext(ctx, recordGuardPath(holder))
}

// StuckAction controls what a waiter does when a holder is diagnosed as stuck.
type StuckAction string

const (
	StuckWait    StuckAction = "wait"
	StuckRelease StuckAction = "release"
	StuckStop    StuckAction = "stop"
	// StuckAuto stops a stuck holder: graceful first, then force when the
	// command is a known build or test tool (or --force-safe was given).
	StuckAuto StuckAction = "auto"
)

// Record describes a process holding a named machine-wide lock.
type Record struct {
	PID         int       `json:"pid"`
	Command     string    `json:"command"`
	StartedAt   time.Time `json:"started_at"`
	Checkout    string    `json:"checkout"`
	Token       string    `json:"token"`
	StartKey    string    `json:"start_key,omitempty"`
	Stuck       bool      `json:"stuck,omitempty"`
	Snapshot    string    `json:"snapshot,omitempty"`
	Quarantined bool      `json:"quarantined,omitempty"`
	// OwnerPID is set by Retarget: the acquirer also keeps the lock alive.
	OwnerPID      int    `json:"owner_pid,omitempty"`
	OwnerStartKey string `json:"owner_start_key,omitempty"`
}

// Waiter describes a process waiting for a named lock.
type Waiter struct {
	PID      int       `json:"pid"`
	Since    time.Time `json:"since"`
	Command  string    `json:"command"`
	StartKey string    `json:"start_key,omitempty"`
}

// Entry is a lock and its current holder and waiters.
type Entry struct {
	Name         string   `json:"name"`
	Holder       *Record  `json:"holder,omitempty"`
	HolderBroken bool     `json:"holder_broken,omitempty"`
	Quarantined  []Record `json:"quarantined,omitempty"`
	Waiters      []Waiter `json:"waiters,omitempty"`
}

// Options configures command supervision while a lock is held.
type Options struct {
	Wait         time.Duration
	Timeout      time.Duration // Explicit upper bound; invokes stuck handling, never implicit killing.
	Idle         time.Duration
	OnStuck      StuckAction
	ForceSafe    bool
	Grace        time.Duration
	AfterAcquire func() error
}

// Handle owns an acquired lock until Release is called.
type Handle struct{ path, token string }

// Acquire waits up to wait for a named machine-wide lock.
func Acquire(ctx context.Context, name string, record Record, wait time.Duration) (*Handle, error) {
	if strings.TrimSpace(name) == "" {
		return nil, errors.New("lock name must not be empty")
	}
	base := lockDir(name)
	if err := os.MkdirAll(filepath.Join(base, "waiters"), 0o755); err != nil {
		return nil, fmt.Errorf("create lock directory: %w", err)
	}
	waitDir := filepath.Join(base, "waiters")
	now := time.Now()
	startKey, _ := processStartKey(os.Getpid())
	waiter := Waiter{PID: os.Getpid(), Since: now, Command: record.Command, StartKey: startKey}
	wpath := filepath.Join(waitDir, fmt.Sprintf("%020d-%010d-%d.json", now.UnixNano(), os.Getpid(), time.Now().UnixNano()))
	if err := writeWaiterExclusive(wpath, waiter); err != nil {
		return nil, err
	}
	// Retried like the holder record: another waiter's poll reading this file
	// makes a plain remove fail on Windows, and a stale record of a live process
	// would head the FIFO and starve every later waiter.
	defer func() { _ = removeRetry(wpath) }()
	deadline := time.NewTimer(wait)
	defer deadline.Stop()
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		first, err := firstWaiter(waitDir)
		if err != nil {
			return nil, err
		}
		if first == wpath {
			record.PID, record.StartedAt, record.StartKey = os.Getpid(), time.Now(), startKey
			if record.Token == "" {
				record.Token = fmt.Sprintf("%d-%d", record.PID, time.Now().UnixNano())
			}
			if record.Checkout == "" {
				record.Checkout, _ = os.Getwd()
			}
			lockPath := filepath.Join(base, "holder.json")
			taken, err := takeHolder(lockPath, record)
			if err != nil {
				return nil, err
			}
			if taken {
				return &Handle{path: lockPath, token: record.Token}, nil
			}
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-deadline.C:
			return nil, fmt.Errorf("timed out waiting for lock %q", name)
		case <-time.After(pollInterval):
		}
	}
}

// takeHolder creates the holder record, or removes a dead one for the next
// poll. A contended guard also means: poll again.
func takeHolder(path string, record Record) (bool, error) {
	guard, err := filelock.TryAcquireFileLock(recordGuardPath(path))
	var contended *filelock.ErrLockContended
	if errors.As(err, &contended) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer func() { _ = guard.Release() }()
	if err := createHolderRecord(path, record); err == nil {
		return true, nil
	} else if !errors.Is(err, os.ErrExist) && !transientCreateError(err) {
		return false, err
	}
	var held Record
	data, readErr := os.ReadFile(path)
	if readErr == nil {
		decodeErr := json.Unmarshal(data, &held)
		if decodeErr == nil && (held.PID > 0 || held.OwnerPID > 0) {
			if !recordAliveFrom(held) {
				_ = removeRetry(path)
			}
		} else if !brokenRecordAlive(data) && isStaleByAge(path, time.Now(), slotStaleGrace) {
			// Every writer holds the guard we hold, so this record is a crash's
			// leftover; the age gives its command time to be seen and ended.
			_ = removeRetry(path)
		}
	}
	return false, nil
}

// createHolderRecord creates the holder record; a variable so a test can make
// the create fail the way Windows does while the previous record is torn down.
var createHolderRecord = writeJSONExclusive

// Windows errors that mean the holder record is still being torn down.
const (
	errAccessDenied     syscall.Errno = 5
	errSharingViolation syscall.Errno = 32
)

// transientCreateError reports a Windows create failure that only means the
// previous holder record is not gone yet: a file deleted while another handle
// stays open lingers in the delete-pending state, and creating over it fails
// with access denied or a sharing violation instead of "already exists". The
// waiter polls again; any other error still ends Acquire.
func transientCreateError(err error) bool {
	if runtime.GOOS != "windows" {
		return false
	}
	var errno syscall.Errno
	return errors.As(err, &errno) && (errno == errAccessDenied || errno == errSharingViolation)
}

// Release releases the lock if this handle still owns it.
func (h *Handle) Release() error {
	guard, err := guardRecord(h.path)
	if err != nil {
		return err
	}
	defer func() { _ = guard.Release() }()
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
	if r.Stuck && (r.Quarantined || recordAliveFrom(r)) {
		return nil
	}
	return removeRetry(h.path)
}

// removeRetry deletes path. On Windows a concurrent reader of the file (a
// waiter checking the holder record) makes the delete fail with a sharing
// violation, which would leave the lock held by a live process; retry briefly.
func removeRetry(path string) error {
	err := retryShared(func() error { return os.Remove(path) })
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// retryShared repeats a remove or rename that a concurrent reader blocks.
func retryShared(op func() error) error {
	deadline := time.Now().Add(removeRetryWindow)
	for {
		err := op()
		if err == nil || errors.Is(err, os.ErrNotExist) {
			return err
		}
		if runtime.GOOS != "windows" || !time.Now().Before(deadline) {
			return err
		}
		time.Sleep(removeRetryStep)
	}
}

// List returns current machine-wide locks and their waiters.
func List() ([]Entry, error) {
	root := lockRoot()
	dirs, err := os.ReadDir(root)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var entries []Entry
	for _, d := range dirs {
		if !d.IsDir() {
			continue
		}
		var e Entry
		e.Name = d.Name()
		holderPath := filepath.Join(root, d.Name(), "holder.json")
		var h Record
		holderErr := readJSON(holderPath, &h)
		if errors.Is(holderErr, os.ErrNotExist) {
			// No published holder.
		} else if holderErr != nil || (h.PID <= 0 && h.OwnerPID <= 0) {
			e.HolderBroken = true
		} else if recordAliveFrom(h) {
			e.Holder = &h
		}
		files, _ := os.ReadDir(filepath.Join(root, d.Name(), "quarantine"))
		for _, f := range files {
			var r Record
			if readJSON(filepath.Join(root, d.Name(), "quarantine", f.Name()), &r) == nil && recordAliveFrom(r) {
				e.Quarantined = append(e.Quarantined, r)
			}
		}
		files, _ = os.ReadDir(filepath.Join(root, d.Name(), "waiters"))
		for _, f := range files {
			var w Waiter
			if readJSON(filepath.Join(root, d.Name(), "waiters", f.Name()), &w) == nil && (w.PID <= 0 || recordAlive(w.PID, w.StartKey)) {
				e.Waiters = append(e.Waiters, w)
			}
		}
		sort.Slice(e.Waiters, func(i, j int) bool { return e.Waiters[i].Since.Before(e.Waiters[j].Since) })
		if e.Holder != nil || e.HolderBroken || len(e.Waiters) > 0 || len(e.Quarantined) > 0 {
			entries = append(entries, e)
		}
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name < entries[j].Name })
	return entries, nil
}

// Run preserves the original API while using non-destructive stuck handling.
func Run(ctx context.Context, name string, record Record, wait, timeout time.Duration, argv []string, stdout, stderr *os.File) (int, error) {
	return RunWithOptions(ctx, name, record, Options{Wait: wait, Timeout: timeout, Idle: 10 * time.Minute}, argv, stdout, stderr)
}

// RunWithOptions runs argv under the named lock. A stuck tree is left alone under the zero value and StuckWait; StuckStop, StuckRelease and StuckAuto act on it.
func RunWithOptions(ctx context.Context, name string, record Record, options Options, argv []string, stdout, stderr *os.File) (int, error) {
	if len(argv) == 0 {
		return 1, errors.New("command is required")
	}
	if options.Idle <= 0 {
		options.Idle = 10 * time.Minute
	}
	if options.Grace <= 0 {
		options.Grace = 10 * time.Second
	}
	// Metadata keeps the historic value unconditionally; the requested
	// checkout is carried separately only to the child process cwd.
	requestedCheckout := record.Checkout
	record.Checkout, _ = os.Getwd()
	// Acquire bounds the wait itself, after its first attempt. A deadline on
	// ctx would count the setup too and give up on a free lock on a slow disk.
	h, err := Acquire(ctx, name, record, options.Wait)
	if err != nil {
		return 1, err
	}
	clearOwner := false // set once the supervision ends while the command may live on
	defer h.Release()
	defer func() {
		if clearOwner {
			_ = updateRecord(h, func(r *Record) { r.OwnerPID, r.OwnerStartKey = 0, "" })
		}
	}()
	if options.AfterAcquire != nil {
		if err := options.AfterAcquire(); err != nil {
			return 1, err
		}
	}
	if options.OnStuck == StuckAuto {
		options.OnStuck, options.ForceSafe = StuckStop, options.ForceSafe || forceSafeCommand(argv)
	}
	// The lock owns termination, so exec must not kill the command on ctx.
	cmd := platform.Command(context.WithoutCancel(ctx), argv[0], argv[1:]...)
	cmd.Dir = requestedCheckout
	cmd.Stdout, cmd.Stderr, cmd.Stdin = stdout, stderr, os.Stdin
	configureProcess(cmd)
	if err := cmd.Start(); err != nil {
		return 1, err
	}
	defer proctrack.TrackCommandGroup(cmd.Process.Pid)()
	_ = h.Retarget(cmd.Process.Pid)
	started := time.Now()
	result := make(chan error, 1)
	go func() { result <- cmd.Wait() }()
	initialProgress, sampleAvailable := processProgressSample(cmd.Process.Pid)
	idle := newProgressIdleTracker(started, initialProgress, sampleAvailable, options.Idle)
	warned := time.Time{}
	diagnosed := false
	stoppedExit := func(err error) (int, error) {
		if options.OnStuck == StuckStop {
			if waitErr := awaitGroup(ctx, h, cmd.Process.Pid); waitErr != nil {
				return 1, waitErr
			}
		}
		return commandExit(err)
	}
	var timeoutAt time.Time
	if options.Timeout > 0 {
		timeoutAt = started.Add(options.Timeout)
	}
	for {
		select {
		case err := <-result:
			if diagnosed {
				return stoppedExit(err)
			}
			return commandExit(err)
		default:
		}
		progress, available := processProgressSample(cmd.Process.Pid)
		now := time.Now()
		rootAlive := false
		if !available {
			rootAlive = progressRootAlive(cmd.Process.Pid)
		}
		idleExpired := idle.expired(now, progress, available, rootAlive)
		stuck := idleExpired || progressTimedOut(now, timeoutAt)
		if stuck {
			if !diagnosed {
				diagnosed = true
				clearOwner = true
				snapshot := diagnosticSnapshot(cmd.Process.Pid, record, started)
				_ = updateRecord(h, func(r *Record) { r.Stuck, r.Snapshot = true, snapshot })
				fmt.Fprintf(stderr, "Lock holder appears stuck; process evidence follows (exit evidence is lost once anything is killed):\n%s\nUse `rush lock list`; opt in with --on-stuck=release or --on-stuck=stop. You may terminate PID %d yourself.\n", snapshot, cmd.Process.Pid)
				if options.OnStuck == StuckStop {
					terminateProcess(cmd, options.Grace, options.ForceSafe, stderr)
					select {
					case err := <-result:
						return stoppedExit(err)
					case <-time.After(options.Grace + time.Second):
					}
				}
				if options.OnStuck == StuckRelease {
					// The quarantined copy must not name this process: the command outlives it.
					_ = updateRecord(h, func(r *Record) { r.OwnerPID, r.OwnerStartKey = 0, "" })
					// The job lets the tree go only once the queue really moves on.
					if err := quarantineRecord(h); err != nil {
						return 1, err
					}
					if err := releaseProcessJob(stderr); err != nil {
						return 1, err
					}
					return 0, nil
				}
			}
			if time.Since(warned) >= time.Minute {
				fmt.Fprintf(stderr, "Lock remains held by stuck PID %d; run `rush lock list` or opt in to release/stop.\n", cmd.Process.Pid)
				warned = time.Now()
			}
			select {
			case err := <-result:
				return stoppedExit(err)
			case <-ctx.Done():
				return 1, ctx.Err()
			case <-time.After(pollInterval):
			}
			continue
		}
		select {
		case err := <-result:
			return commandExit(err)
		case <-ctx.Done():
			clearOwner = true
			stopCancelled(h, cmd, result, options.Grace)
			return 1, ctx.Err()
		case <-time.After(pollInterval):
		}
	}
}

func commandExit(err error) (int, error) {
	if err == nil {
		return 0, nil
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return exit.ExitCode(), nil
	}
	return 1, err
}

// stopCancelled ends the command before its lock can be released. A command
// that survives the kill keeps the lock.
func stopCancelled(h *Handle, cmd *exec.Cmd, result <-chan error, grace time.Duration) {
	cancelStop(cmd, grace)
	select {
	case <-result:
	case <-time.After(forceStopWait):
		_ = updateRecord(h, func(r *Record) { r.Stuck = true })
	}
}

func quarantineRecord(h *Handle) error {
	guard, err := guardRecord(h.path)
	if err != nil {
		return err
	}
	defer func() { _ = guard.Release() }()
	var r Record
	if err := readJSON(h.path, &r); err != nil {
		return err
	}
	if r.Token != h.token {
		return nil
	}
	dir := filepath.Join(filepath.Dir(h.path), "quarantine")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if err := writeJSONExclusive(filepath.Join(dir, fmt.Sprintf("%d-%s.json", r.PID, r.Token)), r); err != nil {
		return err
	}
	return os.Remove(h.path)
}

func updateRecord(h *Handle, fn func(*Record)) error {
	guard, err := guardRecord(h.path)
	if err != nil {
		return err
	}
	defer func() { _ = guard.Release() }()
	var r Record
	if err := readJSON(h.path, &r); err != nil {
		return err
	}
	if r.Token != h.token {
		return nil
	}
	fn(&r)
	return writeHolderAtomic(h.path, r)
}

var recordPID = regexp.MustCompile(`"(?:owner_)?pid":(\d+)`)

// brokenRecordAlive reports whether a process named by a cut record still runs.
func brokenRecordAlive(data []byte) bool {
	for _, m := range recordPID.FindAllSubmatch(data, -1) {
		if pid, err := strconv.Atoi(string(m[1])); err == nil && pid > 0 && recordAlive(pid, "") {
			return true
		}
	}
	return false
}

func isStaleByAge(path string, now time.Time, grace time.Duration) bool {
	st, err := os.Stat(path)
	return err == nil && now.Sub(st.ModTime()) > grace
}

func lockDir(name string) string {
	sum := sha256.Sum256([]byte(name))
	return filepath.Join(lockRoot(), hex.EncodeToString(sum[:]))
}

var currentUID = os.Getuid // test seam

// lockRoot is shared by every user unless another one already owns it: that
// directory is not writable for us, so locks then become per user.
func lockRoot() string {
	root := filepath.Join(os.TempDir(), "rush-locks")
	if uid := currentUID(); ownedByOtherUser(root, uid) {
		root += "-" + strconv.Itoa(uid)
	}
	return root
}

// readWaiterRecord also reports whether the record is a leftover. A broken one is
// when the process in its name is dead, or when nobody can still be writing it.
func readWaiterRecord(path string) (Waiter, bool) {
	var waiter Waiter
	data, err := os.ReadFile(path)
	name := filepath.Base(path)
	if err != nil {
		return waiter, waiterPIDFromNameDead(name)
	}
	decodeErr := json.Unmarshal(data, &waiter)
	if decodeErr == nil && waiter.PID > 0 {
		return waiter, !recordAlive(waiter.PID, waiter.StartKey)
	}
	return waiter, waiterPIDFromNameDead(name) || isStaleByAge(path, time.Now(), slotStaleGrace)
}

func waiterPIDFromNameDead(name string) bool {
	parts := strings.SplitN(strings.TrimSuffix(name, filepath.Ext(name)), "-", 3)
	if len(parts) < 2 {
		return false
	}
	pid, err := strconv.Atoi(parts[1])
	return err == nil && pid > 0 && !recordAlive(pid, "")
}

func firstWaiter(dir string) (string, error) {
	files, err := os.ReadDir(dir)
	if err != nil {
		return "", err
	}
	for _, f := range files {
		if f.IsDir() {
			continue
		}
		path := filepath.Join(dir, f.Name())
		_, stale := readWaiterRecord(path)
		if stale {
			_ = removeRetry(path)
			continue
		}
		return path, nil
	}
	return "", nil
}

var linkFile = os.Link // test seam

// waiterPublishBeforeLink is a test seam between staging and publication.
var waiterPublishBeforeLink func(tempPath, finalPath string) error

// writeWaiterExclusive publishes a complete record with a hard link: atomic, and
// it never replaces a name. Without hard links it writes in place; firstWaiter
// clears what a crash leaves then.
func writeWaiterExclusive(path string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	queueDir := filepath.Dir(path)
	f, err := os.CreateTemp(filepath.Dir(queueDir), ".rush-waiter-*.tmp")
	if err != nil {
		return err
	}
	tempPath := f.Name()
	defer func() { _ = os.Remove(tempPath) }()
	if _, err := f.Write(b); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if waiterPublishBeforeLink != nil {
		if err := waiterPublishBeforeLink(tempPath, path); err != nil {
			return err
		}
	}
	if err := linkFile(tempPath, path); err == nil || errors.Is(err, os.ErrExist) {
		return err
	}
	return writeJSONExclusive(path, v)
}

// holderReplaceBeforeCommit is a test seam for interruption after a complete
// replacement image is staged but before it replaces the published record.
var holderReplaceBeforeCommit func(tempPath string) error

func writeHolderAtomic(path string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".rush-holder-*.tmp")
	if err != nil {
		return err
	}
	tempPath := f.Name()
	defer func() { _ = os.Remove(tempPath) }()
	if _, err := f.Write(b); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if holderReplaceBeforeCommit != nil {
		if err := holderReplaceBeforeCommit(tempPath); err != nil {
			return err
		}
	}
	return retryShared(func() error { return os.Rename(tempPath, path) })
}

func writeJSONExclusive(path string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, werr := f.Write(b)
	cerr := f.Close()
	if werr != nil {
		_ = os.Remove(path)
		return werr
	}
	return cerr
}

func readJSON(path string, v any) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}

// processProgress reports CPU/I/O activity where supported; unsupported systems return a stable value.
func processProgress(pid int) uint64 { return processCounters(pid) }

func progressTimedOut(now, timeoutAt time.Time) bool {
	return !timeoutAt.IsZero() && now.After(timeoutAt)
}

func progressRootAliveForProbe(alive, known bool) bool {
	return alive || !known
}

func progressRootAlive(pid int) bool {
	alive, _, known := procinfo.Probe(pid)
	return progressRootAliveForProbe(alive, known)
}

// progressIdleTracker is progressTracker that knows about failed samples: they
// never count as idle while the root lives, and a vanished tree gets one window.
type progressIdleTracker struct {
	tracker         progressTracker
	sampleAvailable bool
	goneSince       time.Time
}

func newProgressIdleTracker(started time.Time, initial progressSample, available bool, window time.Duration) progressIdleTracker {
	return progressIdleTracker{
		tracker:         newProgressTracker(started, initial, window),
		sampleAvailable: available,
	}
}

func (tracker *progressIdleTracker) expired(now time.Time, sample progressSample, available, rootAlive bool) bool {
	if available {
		if !tracker.sampleAvailable {
			tracker.tracker = newProgressTracker(now, sample, tracker.tracker.window)
		}
		tracker.sampleAvailable = true
		tracker.goneSince = time.Time{}
		return tracker.tracker.expired(now, sample)
	}

	if rootAlive {
		tracker.sampleAvailable = false
		tracker.tracker.since = now
		tracker.goneSince = time.Time{}
		return false
	}

	if tracker.sampleAvailable {
		tracker.sampleAvailable = false
		tracker.goneSince = now
		return tracker.tracker.expired(now, tracker.tracker.last)
	}
	if tracker.goneSince.IsZero() {
		tracker.tracker.since = now
		tracker.goneSince = now
	}
	return tracker.tracker.expired(now, tracker.tracker.last)
}

func diagnosticSnapshot(pid int, record Record, started time.Time) string {
	return processSnapshot(pid, record, started)
}

func terminateProcess(cmd *exec.Cmd, grace time.Duration, forceSafe bool, stderr *os.File) {
	gracefulStop(cmd)
	if cmd.Process != nil {
		timer := time.NewTimer(grace)
		defer timer.Stop()
		<-timer.C
	}
	if forceSafe {
		forceStop(cmd)
	} else {
		fmt.Fprintln(stderr, "Force-kill skipped: command class is not declared --force-safe.")
	}
}

// awaitGroup holds the lock while a process of the stopped command's group
// lives: its leader may obey the stop before its children do. Canceled, it
// leaves the record on such a process, so the lock outlives this one.
func awaitGroup(ctx context.Context, h *Handle, leader int) error {
	for {
		member := groupMember(leader)
		if member == 0 {
			return nil
		}
		select {
		case <-ctx.Done():
			_ = updateRecord(h, func(r *Record) { recordChildPID(r, member) })
			return ctx.Err()
		case <-time.After(pollInterval):
		}
	}
}

// Seams so tests can fake an unreadable start key.
var (
	startKeyOf    = processStartKey
	childStartKey = processStartKey
)

// recordChildPID retargets a holder record at the supervised child process,
// clearing the caller's start key first so a stale key never survives on the
// child's PID if the child's start time cannot be read.
func recordChildPID(r *Record, pid int) {
	r.PID = pid
	r.StartKey = ""
	if key, ok := childStartKey(pid); ok {
		r.StartKey = key
	}
}

// legacyStartKeyTolerance is how much later than a legacy record's StartedAt a
// live PID may have been created and still count as its holder. StartedAt is
// stamped when the lock is acquired, before AfterAcquire and before the command
// starts, and a retarget to the child never refreshes it, so a genuine child
// can be created a while after the record. A reused PID is created hours or
// days later, so a generous bound loses nothing and never frees a live holder.
const legacyStartKeyTolerance = 5 * time.Minute

// processCreationOf is a seam so tests can inject a PID creation time.
var processCreationOf = procinfo.ProcessStartTime

// processAliveOf is a seam so tests can inject liveness.
var processAliveOf = processAlive

// recordAlive reports whether a record's holder process is still the one
// that wrote the record: alive, and when the record carries a start key, the
// same process start. An empty key is a legacy record; an unreadable start
// key for a live process is treated as alive.
func recordAlive(pid int, key string) bool {
	if !processAlive(pid) {
		return false
	}
	if key == "" {
		return true
	}
	got, ok := startKeyOf(pid)
	if !ok {
		return true
	}
	return got == key
}

// Retarget moves the holder record to pid, the process doing the work, so the
// lock outlives the acquirer while pid runs. The acquirer, while alive, still
// holds it: it may start further processes.
func (h *Handle) Retarget(pid int) error {
	return updateRecord(h, func(r *Record) {
		if r.OwnerPID == 0 {
			r.OwnerPID, r.OwnerStartKey = r.PID, r.StartKey
		}
		recordChildPID(r, pid)
	})
}

// recordAliveFrom is recordAlive over a full record: its PID or its owner.
func recordAliveFrom(r Record) bool {
	return pidAliveFrom(r) || (r.OwnerPID > 0 &&
		pidAliveFrom(Record{PID: r.OwnerPID, StartKey: r.OwnerStartKey, StartedAt: r.StartedAt}))
}

// pidAliveFrom checks r.PID. A legacy record (empty start key) whose live PID
// was created after the record was written is dead: the PID was reused by a
// younger process. A zero StartedAt or unreadable creation info cannot prove
// reuse and stays conservatively alive.
func pidAliveFrom(r Record) bool {
	if !processAliveOf(r.PID) {
		return false
	}
	if r.StartKey != "" {
		got, ok := startKeyOf(r.PID)
		return !ok || got == r.StartKey
	}
	if r.StartedAt.IsZero() {
		return true
	}
	created, ok := processCreationOf(r.PID)
	if !ok {
		return true
	}
	return !created.After(r.StartedAt.Add(legacyStartKeyTolerance))
}

// lockDirPathForTest exposes no additional public surface.
var _ = os.ErrNotExist
