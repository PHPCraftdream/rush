package treestore

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/PHPCraftdream/rush/internal/store/db"
	"github.com/stretchr/testify/require"
)

// fullPool is a one-handle store whose handle is leased by tree "a".
func fullPool(t *testing.T) (*Store, Conns) {
	t.Helper()
	ctx := context.Background()
	s := newStore(t, t.TempDir(), 1)
	require.NoError(t, s.Create(ctx, "a"))
	require.NoError(t, s.Create(ctx, "b"))
	conns, err := s.Open(ctx, "a")
	require.NoError(t, err)
	return s, conns
}

// openInBackground runs Open(treeID), returning once it waits. The goroutine is
// joined before the store closes.
func openInBackground(t *testing.T, s *Store, treeID string) <-chan error {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	waiting := make(chan struct{}, 1)
	s.onWait = func() {
		select {
		case waiting <- struct{}{}:
		default:
		}
	}
	result := make(chan error, 1)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, err := s.Open(ctx, treeID)
		result <- err
	}()
	t.Cleanup(func() {
		cancel()
		wg.Wait()
	})
	select {
	case <-waiting:
	case err := <-result:
		require.FailNow(t, "Open did not wait", "error: %v", err)
	}
	return result
}

// Fails if Release stops calling wakeLocked (the test then hangs).
func TestOpenWaitsForARelease(t *testing.T) {
	s, _ := fullPool(t)
	result := openInBackground(t, s, "b")
	require.NoError(t, s.Release("a"))
	require.NoError(t, <-result)
	require.NoError(t, s.Release("b"))
}

// Fails if s.mu is held during openReserved.
func TestOpenReservationDoesNotBlockUnrelatedPoolWork(t *testing.T) {
	ctx := context.Background()
	s := newStore(t, t.TempDir(), 2)
	for _, id := range []string{"a", "b"} {
		require.NoError(t, s.Create(ctx, id))
	}
	s.mu.Lock()
	require.Empty(t, s.entries, "Create must not cache tree handles")
	s.mu.Unlock()
	entered, unblock := make(chan struct{}), make(chan struct{})
	s.onOpening = func(treeID string) {
		if treeID == "a" {
			close(entered)
			<-unblock
		}
	}
	first := make(chan error, 1)
	go func() {
		_, err := s.Open(ctx, "a")
		first <- err
	}()
	<-entered

	waiting := make(chan struct{}, 1)
	s.onWait = func() { waiting <- struct{}{} }
	second := make(chan error, 1)
	go func() {
		_, err := s.Open(ctx, "a")
		second <- err
	}()
	<-waiting

	_, err := s.Open(ctx, "b")
	require.NoError(t, err)
	require.NoError(t, s.Release("b"))
	require.ErrorIs(t, s.Close(), ErrInUse)

	close(unblock)
	require.NoError(t, <-first)
	require.NoError(t, <-second)
	require.NoError(t, s.Release("a"))
	require.NoError(t, s.Release("a"))
	require.NoError(t, s.Close())
}

// Fails if a close error leaves an evicted entry reserved in the pool.
func TestCloseErrorDoesNotRetainEvictedEntry(t *testing.T) {
	ctx := context.Background()
	s := newStore(t, t.TempDir(), 1)
	for _, id := range []string{"a", "b"} {
		require.NoError(t, s.Create(ctx, id))
	}
	conns, err := s.Open(ctx, "a")
	require.NoError(t, err)
	require.NoError(t, s.Release("a"))
	closeErr := errors.New("injected close error")
	s.mu.Lock()
	s.entries["a"].closeErr = closeErr
	s.mu.Unlock()

	_, err = s.Open(ctx, "b")
	require.NoError(t, err)
	require.Error(t, conns.Write.PingContext(ctx))
	require.NoError(t, s.Release("b"))
	reopened, err := s.Open(ctx, "a")
	require.NoError(t, err)
	require.NotSame(t, conns.Write, reopened.Write)
	require.NoError(t, s.Release("a"))
}

// Fails if Open drops the ctx.Done case (the test then hangs).
func TestOpenWaitEndsWithContext(t *testing.T) {
	s, _ := fullPool(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s.onWait = cancel
	_, err := s.Open(ctx, "b")
	require.ErrorIs(t, err, context.Canceled)
	require.NoError(t, s.Release("a"))
}

// Fails if openConns returns the writer as Read.
func TestReadPoolIsSeparateAndReadOnly(t *testing.T) {
	ctx := context.Background()
	s, conns := fullPool(t)
	_, err := conns.Write.ExecContext(ctx, `CREATE TABLE probe(x INTEGER)`)
	require.NoError(t, err)
	var n int
	require.NoError(t, conns.Read.QueryRowContext(ctx, `SELECT count(*) FROM probe`).Scan(&n))
	_, err = conns.Read.ExecContext(ctx, `INSERT INTO probe VALUES(1)`)
	require.Error(t, err)
	require.NoError(t, s.Release("a"))
}

// Fails if New stops registering forceClose with dbconn.OnClose.
func TestDatabaseReleaseClosesTreeHandles(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	_, err := db.Connect(ctx, dataDir)
	require.NoError(t, err)
	_, err = db.Connect(ctx, dataDir)
	require.NoError(t, err)
	released := 0
	t.Cleanup(func() {
		for ; released < 2; released++ {
			_ = db.Release(dataDir)
		}
	})

	s := newStore(t, dataDir, 1)
	require.NoError(t, s.Create(ctx, "a"))
	require.NoError(t, s.Create(ctx, "b"))
	conns, err := s.Open(ctx, "a")
	require.NoError(t, err)
	require.NoError(t, conns.Write.PingContext(ctx))
	require.NoError(t, conns.Read.PingContext(ctx))
	waiter := openInBackground(t, s, "b")

	require.NoError(t, db.Release(dataDir))
	released++
	require.NoError(t, conns.Write.PingContext(ctx), "closed before the last release")

	require.NoError(t, db.Release(dataDir))
	released++
	require.Error(t, conns.Write.PingContext(ctx), "the writer survived")
	require.Error(t, conns.Read.PingContext(ctx), "the reader survived")
	require.ErrorIs(t, <-waiter, ErrClosed)
	_, err = s.Open(ctx, "a")
	require.ErrorIs(t, err, ErrClosed)
	require.NoError(t, s.Release("a"))
	require.NoError(t, s.Close())
	require.NoError(t, os.RemoveAll(filepath.Join(dataDir, "trees")))
}

// Fails if a forced close releases the writer lock while a lease is out: the tree
// is then summarized before the transaction commits, and the summary is believed.
func TestForcedCloseKeepsTheWriterUntilItsLeaseEnds(t *testing.T) {
	ctx := context.Background()
	dataDir := newSummarized(t)
	writer := summaryStore(t, dataDir, titles)
	conns, err := writer.Open(ctx, "root")
	require.NoError(t, err)
	tx, err := conns.Write.BeginTx(ctx, nil)
	require.NoError(t, err)
	require.NoError(t, writer.forceClose())

	other := summaryStore(t, dataDir, titles)
	require.NoError(t, other.RepairSummaries(ctx, 0))
	requireUntrusted(t, other)

	_, err = tx.ExecContext(ctx, `UPDATE sessions SET title = 'late'`)
	require.NoError(t, err)
	require.NoError(t, tx.Commit())
	require.NoError(t, writer.Release("root"))
	require.NoError(t, other.RepairSummaries(ctx, 0))
	requireTrusted(t, other, "late")
}
