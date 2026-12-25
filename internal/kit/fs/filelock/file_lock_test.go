package filelock

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestIsContentionErrorDetectsTypedError is a regression test for the
// switch away from substring matching ("file lock contended" in err.Error())
// to a typed *ErrLockContended + errors.As check. Before the fix, renaming
// the message text inside TryAcquireFileLock (an innocuous refactor) would
// silently break isContentionError's classification with nothing catching
// the mismatch — a genuine lock-contention error would stop being retried
// and instead fail AcquireFileLockContext immediately.
func TestIsContentionErrorDetectsTypedError(t *testing.T) {
	dir := t.TempDir()
	lockPath := filepath.Join(dir, "test.lock")

	holder, err := TryAcquireFileLock(lockPath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = holder.Release() })

	_, err = TryAcquireFileLock(lockPath)
	require.Error(t, err, "second acquire on an already-held lock must fail")

	var contended *ErrLockContended
	assert.True(t, errors.As(err, &contended),
		"TryAcquireFileLock's contention error must be detectable via errors.As(*ErrLockContended), got: %v", err)
	assert.True(t, isContentionError(err), "isContentionError must classify a real contention error as retryable")
	assert.Equal(t, lockPath, contended.Path)
}

// TestIsContentionErrorRejectsNonContentionErrors proves isContentionError
// does not misclassify unrelated errors (e.g. a plain wrapped error, or nil)
// as retryable contention — only genuine *ErrLockContended must retry.
func TestIsContentionErrorRejectsNonContentionErrors(t *testing.T) {
	assert.False(t, isContentionError(nil))
	assert.False(t, isContentionError(errors.New("some unrelated failure")))
	assert.False(t, isContentionError(os.ErrPermission))
}

// TestErrLockContendedMessageChangeDoesNotBreakClassification is the direct
// regression scenario the fix targets: if a future refactor changes the
// wording TryAcquireFileLock uses for its contention error (previously a
// "file lock contended" substring elsewhere in the message would have been
// required for isContentionError's old strings.Contains check to work),
// classification must still work because it is now driven by the error's
// TYPE, not its text.
func TestErrLockContendedMessageChangeDoesNotBreakClassification(t *testing.T) {
	// Simulate an arbitrarily-worded wrap around ErrLockContended, as if
	// TryAcquireFileLock's message had been reworded away from any
	// "contended" substring.
	reworded := &ErrLockContended{Path: "/some/path"}
	wrapped := errAs(reworded)

	assert.True(t, isContentionError(wrapped),
		"classification must survive an arbitrary error message as long as the type is *ErrLockContended")
}

// TestTryAcquireFileLockDoesNotWrapNonContentionErrorAsContended is a
// regression test for the classification fix in TryAcquireFileLock (doc
// docs/plans/2026-09-28-async-phase4-durable-core.md sec.3.6, host-lock
// module prerequisite): before the fix, EVERY tryLockFile failure -- not
// just genuine contention (EWOULDBLOCK/ERROR_LOCK_VIOLATION) -- was
// blanket-wrapped in *ErrLockContended, so a real, non-retryable failure
// (permission denied, a filesystem without lock support, a bad fd) was
// indistinguishable from ordinary contention and would be retried by
// AcquireFileLockContext all the way to the caller's timeout instead of
// surfacing immediately.
//
// Reproduces a genuine non-contention flock/LockFileEx failure (EBADF /
// ERROR_INVALID_HANDLE from locking an already-closed fd) deterministically
// cross-platform via classifyAndLock, the internal helper TryAcquireFileLock
// itself calls -- exercising the real production code path, not a
// reimplementation of it.
func TestTryAcquireFileLockDoesNotWrapNonContentionErrorAsContended(t *testing.T) {
	dir := t.TempDir()
	lockPath := filepath.Join(dir, "test.lock")

	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o644)
	require.NoError(t, err)
	require.NoError(t, f.Close()) // fd now invalid: flock/LockFileEx on it must fail with EBADF / ERROR_INVALID_HANDLE, not contention

	_, err = classifyAndLock(f, lockPath)
	require.Error(t, err)

	var contended *ErrLockContended
	assert.False(t, errors.As(err, &contended),
		"a non-contention lock failure (bad fd) must NOT be classified as *ErrLockContended, got: %v", err)
	assert.False(t, isContentionError(err),
		"isContentionError must not treat a genuine non-contention failure as retryable")
}

// errAs wraps err in a differently-worded error using the standard %w verb,
// simulating a future TryAcquireFileLock whose message text no longer
// contains any particular substring.
func errAs(err error) error {
	return &wrappedErr{msg: "totally different wording, no magic substring here", err: err}
}

type wrappedErr struct {
	msg string
	err error
}

func (w *wrappedErr) Error() string { return w.msg }
func (w *wrappedErr) Unwrap() error { return w.err }

// TestAcquireFileLockContextRetriesOnContentionAndTimesOut is a behavioral
// regression test: AcquireFileLockContext must keep retrying (not fail
// immediately) while the lock is held by another holder, and must return
// the context error once its deadline passes — proving isContentionError's
// classification is actually wired into the retry loop, not just unit-tested
// in isolation.
func TestAcquireFileLockContextRetriesOnContentionAndTimesOut(t *testing.T) {
	dir := t.TempDir()
	lockPath := filepath.Join(dir, "test.lock")

	holder, err := TryAcquireFileLock(lockPath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = holder.Release() })

	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()

	start := time.Now()
	_, err = AcquireFileLockContext(ctx, lockPath)
	elapsed := time.Since(start)

	require.Error(t, err)
	assert.ErrorIs(t, err, context.DeadlineExceeded)
	// Must have actually retried (backoff starts at 25ms) rather than
	// bailing out on the first contention error.
	assert.GreaterOrEqual(t, elapsed, 100*time.Millisecond,
		"AcquireFileLockContext returned too quickly — contention error was likely misclassified as fatal instead of retried")
}

// Breaks when AcquireFileLockContext sleeps the same time in every waiter:
// they wake together and the last one waits many backoff rounds.
func TestAcquireFileLockContextServesManyWaiters(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "many.lock")
	held, err := AcquireFileLock(path)
	require.NoError(t, err)

	const waiters = 24
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	errs := make(chan error, waiters)
	for range waiters {
		go func() {
			lock, err := AcquireFileLockContext(ctx, path)
			if err == nil {
				time.Sleep(5 * time.Millisecond)
				err = lock.Release()
			}
			errs <- err
		}()
	}
	require.NoError(t, held.Release())
	for range waiters {
		require.NoError(t, <-errs)
	}
}
