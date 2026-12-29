package config

import (
	"context"
	"errors"
	"net/http"
	"os"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/PHPCraftdream/rush/internal/config/domains/oauth"
	"github.com/PHPCraftdream/rush/internal/config/store/oauthjournal"
	"github.com/PHPCraftdream/rush/internal/kit/fs/filelock"

	"github.com/stretchr/testify/require"
)

// The real worker must replace an invalid WAL after storage repair.
func TestOAuthRound7_P1_1_InvalidWALWorkerRepair(t *testing.T) {
	f := newCodexRefreshFixture(t)
	journal := oauthJournalPath(f.path, f.used.ID)
	invalid := []byte("{invalid-active-wal")
	require.NoError(t, os.WriteFile(journal, invalid, 0o600))
	oldWrite, oldBudget := oauthjournal.OAuthJournalAtomicWrite, oauthjournal.OAuthJournalWriteBudget
	oldRename, oldCopy := oauthjournal.OAuthJournalQuarantineRename, oauthjournal.OAuthJournalQuarantineCopy
	oldBefore, oldWait := oauthjournal.OAuthJournalBeforeWorker, oauthjournal.OAuthJournalWorkerWait
	var failing atomic.Bool
	failing.Store(true)
	var writes, quarantines atomic.Int32
	oauthjournal.OAuthJournalWriteBudget = 10 * time.Millisecond
	oauthjournal.OAuthJournalAtomicWrite = func(path string, data []byte, mode os.FileMode) error {
		if path == journal {
			writes.Add(1)
			if failing.Load() {
				return errors.New("injected journal write failure")
			}
		}
		return oldWrite(path, data, mode)
	}
	oauthjournal.OAuthJournalQuarantineRename = func(string, string) error {
		quarantines.Add(1)
		return os.ErrPermission
	}
	oauthjournal.OAuthJournalQuarantineCopy = func(string, string) error { return os.ErrPermission }
	start, permits := make(chan struct{}), make(chan struct{})
	attempts := make(chan struct{}, 1)
	oauthjournal.OAuthJournalBeforeWorker = func(ctx context.Context) {
		select {
		case <-start:
		case <-ctx.Done():
		}
	}
	oauthjournal.OAuthJournalWorkerWait = func(ctx context.Context, _ time.Duration) error {
		select {
		case attempts <- struct{}{}:
		case <-ctx.Done():
			return ctx.Err()
		}
		select {
		case <-permits:
			return ctx.Err()
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	t.Cleanup(func() {
		f.store.StopOAuthJournalWorkers()
		oauthjournal.OAuthJournalAtomicWrite, oauthjournal.OAuthJournalWriteBudget = oldWrite, oldBudget
		oauthjournal.OAuthJournalQuarantineRename, oauthjournal.OAuthJournalQuarantineCopy = oldRename, oldCopy
		oauthjournal.OAuthJournalBeforeWorker, oauthjournal.OAuthJournalWorkerWait = oldBefore, oldWait
	})
	calls := 0
	stubCodexRefresh(t, func(_ context.Context, _ *http.Client, token string) (*oauth.Token, error) {
		calls++
		require.Equal(t, f.used.OAuthToken.RefreshToken, token)
		return f.next, nil
	})
	idle := hookOAuthJournalIdle(t, f.store)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	require.NoError(t, f.store.RefreshOAuthTokenWithClient(ctx, ScopeGlobal, f.used, nil))
	require.Equal(t, 1, calls)
	require.Positive(t, writes.Load())
	require.Positive(t, quarantines.Load())
	entry := f.store.OAuthOutboxCurrent(f.path, f.used.ID)
	require.NotNil(t, entry)
	require.Equal(t, f.next, entry.Record.Token)
	actual, err := os.ReadFile(journal)
	require.NoError(t, err)
	require.Equal(t, invalid, actual)
	assertCodexRefreshTokens(t, f, f.next, f.used.OAuthToken)
	requireOAuthRound7Released(t, f)
	close(start)
	awaitCodexSignal(t, attempts)
	require.Same(t, entry, f.store.OAuthOutboxCurrent(f.path, f.used.ID))
	failing.Store(false)
	// The attempt may wait this long for a lock, and over a second for a busy
	// file: a shorter limit fails on a slow disk.
	watchdog := max(configWriteLockTimeout, *codexRefreshLockWait) + 5*time.Second
	stuck := func(what string, attempt int, since time.Time) {
		stacks := make([]byte, 1<<20)
		t.Fatalf("%s: attempt=%d waited=%s journal writes=%d\n%s", what, attempt, time.Since(since),
			writes.Load(), stacks[:runtime.Stack(stacks, true)])
	}
	// Three bounded real-worker attempts cover write, commit and removal.
	for attempt := range 3 {
		began := time.Now()
		select {
		case permits <- struct{}{}:
		case <-time.After(watchdog):
			stuck("worker did not accept repair permit", attempt, began)
		}
		select {
		case <-idle:
			f.store.StopOAuthJournalWorkers()
			assertCodexRefreshTokens(t, f, f.next, f.next)
			require.Nil(t, f.store.OAuthOutboxCurrent(f.path, f.used.ID))
			_, err := os.Stat(journal)
			require.True(t, os.IsNotExist(err))
			return
		case <-attempts:
		case <-time.After(watchdog):
			stuck("worker repair attempt did not finish", attempt, began)
		}
	}
	f.store.StopOAuthJournalWorkers()
	disk, err := readOAuthJournalDiskToken(f.path, f.used.ID)
	require.NoError(t, err)
	require.Equal(t, f.next, disk, "repaired worker must persist owned B despite invalid active WAL")
	t.Fatal("worker did not finish journal removal within three repair attempts")
}

// Equal config bytes cannot suppress a required exchange during sync uncertainty.
func TestOAuthRound7_P1_2_EqualConfigOutboxUncertainty(t *testing.T) {
	for _, name := range []string{"caller-used-B", "expired-B"} {
		t.Run(name, func(t *testing.T) {
			f := newOAuthJournalRefreshRecoveryFixture(t)
			b := *f.next
			if name == "expired-B" {
				b.ExpiresAt = time.Now().Add(-time.Minute).Unix()
			}
			d := b
			d.AccessToken, d.RefreshToken = "fixture-D-access", "fixture-D-refresh"
			d.ExpiresAt = time.Now().Add(2 * time.Hour).Unix()
			record := &oauthJournalRecord{PredecessorRefreshTokenSHA256: oauthRefreshTokenSHA256(f.used.OAuthToken), Token: &b}
			entry := f.store.InstallOAuthOutbox(f.path, ScopeGlobal, f.used.ID, record)
			require.NoError(t, f.store.ApplyOAuthTokenWithPendingPredecessor(f.used.ID, f.used.OAuthToken, &b, f.used.OAuthToken, true))
			writeCodexPendingDisk(t, f, &b)
			before, err := os.ReadFile(f.path)
			require.NoError(t, err)
			configTestHooks.Lock()
			oldSync := configTestHooks.syncParent
			configTestHooks.syncParent = func(string) error { return errors.New("injected parent sync failure") }
			configTestHooks.Unlock()
			oldBudget := oauthjournal.OAuthJournalWriteBudget
			oauthjournal.OAuthJournalWriteBudget = 10 * time.Millisecond
			t.Cleanup(func() {
				f.store.StopOAuthJournalWorkers()
				oauthjournal.OAuthJournalWriteBudget = oldBudget
				configTestHooks.Lock()
				configTestHooks.syncParent = oldSync
				configTestHooks.Unlock()
			})
			calls := 0
			client := &http.Client{}
			stubCodexRefresh(t, func(_ context.Context, actual *http.Client, token string) (*oauth.Token, error) {
				calls++
				require.Same(t, client, actual)
				require.Equal(t, b.RefreshToken, token)
				return &d, nil
			})
			used := f.used
			if name == "caller-used-B" {
				used.OAuthToken = &b
			}
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			err = f.store.RefreshOAuthTokenWithClient(ctx, ScopeGlobal, used, client)
			f.store.StopOAuthJournalWorkers()
			requireOAuthRound7Released(t, f)
			after, readErr := os.ReadFile(f.path)
			require.NoError(t, readErr)
			require.Equal(t, before, after, "uncertain config and unrelated data must remain intact")
			if calls == 0 {
				require.Same(t, entry, f.store.OAuthOutboxCurrent(f.path, f.used.ID), "failed refresh must preserve owned B")
				assertCodexRefreshTokens(t, f, &b, &b)
			}
			require.Equal(t, 1, calls, "equal config with unverified durability must exchange B exactly once to D")
			require.NoError(t, err)
			assertCodexRefreshTokens(t, f, &d, &b)
			owned := f.store.OAuthOutboxCurrent(f.path, f.used.ID)
			if owned != nil {
				require.Equal(t, &d, owned.Record.Token)
				require.Equal(t, oauthRefreshTokenSHA256(&b), owned.Record.PredecessorRefreshTokenSHA256)
			} else {
				wal, readErr := readOAuthJournal(oauthJournalPath(f.path, f.used.ID))
				require.NoError(t, readErr)
				require.NotNil(t, wal)
				require.Equal(t, &d, wal.Token)
				require.Equal(t, oauthRefreshTokenSHA256(&b), wal.PredecessorRefreshTokenSHA256)
			}
		})
	}
}

func requireOAuthRound7Released(t *testing.T, f codexRefreshFixture) {
	t.Helper()
	path := oauthRefreshLockPath(f.path, f.used.ID)
	lock, err := filelock.TryAcquireFileLock(path)
	require.NoError(t, err)
	require.NoError(t, releaseConfigFileLock(path, lock))
	active := f.store.OAuthCredStore().CodexRefreshActiveForTest(f.used.ID)
	require.False(t, active)
}
