//go:build windows

package machinelock

import (
	"context"
	"io/fs"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// Creating the next holder record while the previous one is being deleted can
// fail on Windows with "Access is denied" (or a sharing violation) instead of
// "already exists". Acquire must treat that as "not yet" and poll again, not
// hand the error to the waiter: the second cause of the
// TestFIFOConcurrentAcquire flake on Windows, where a waiter lost its turn
// with `open holder.json: Access is denied`.
func TestAcquireRetriesTransientHolderCreateError(t *testing.T) {
	isolateLockEnv(t)
	name := "create-denied-" + uniqueSuffix(t)

	var denied atomic.Int32
	original := createHolderRecord
	createHolderRecord = func(path string, v any) error {
		if denied.Add(1) <= 2 {
			return &fs.PathError{Op: "open", Path: path, Err: errAccessDenied}
		}
		return original(path, v)
	}
	t.Cleanup(func() { createHolderRecord = original })

	started := time.Now()
	h, err := Acquire(context.Background(), name, Record{Command: "waiter"}, 10*time.Second)
	require.NoError(t, err, "a transient create error is polled through, not returned")
	require.NoError(t, h.Release())
	require.GreaterOrEqual(t, denied.Load(), int32(3), "the create was retried after both denials")
	require.GreaterOrEqual(t, time.Since(started), pollInterval, "the retry waited for the next poll")
}

// Any other create error still ends Acquire at once.
func TestAcquireReturnsNonTransientHolderCreateError(t *testing.T) {
	isolateLockEnv(t)
	name := "create-broken-" + uniqueSuffix(t)

	original := createHolderRecord
	createHolderRecord = func(path string, v any) error {
		return &fs.PathError{Op: "open", Path: path, Err: syscall.ERROR_PATH_NOT_FOUND}
	}
	t.Cleanup(func() { createHolderRecord = original })

	_, err := Acquire(context.Background(), name, Record{Command: "waiter"}, 10*time.Second)
	require.ErrorIs(t, err, syscall.ERROR_PATH_NOT_FOUND)
}
