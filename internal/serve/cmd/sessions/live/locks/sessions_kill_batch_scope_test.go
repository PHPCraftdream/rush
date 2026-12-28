package sesslocks

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/PHPCraftdream/rush/internal/serve/cmd/cli/cmdtest"
	sessionlock "github.com/PHPCraftdream/rush/internal/session/proc/sessionlock"
	coresession "github.com/PHPCraftdream/rush/internal/session/service"
	"github.com/PHPCraftdream/rush/internal/session/service/routed"
	"github.com/PHPCraftdream/rush/internal/store/db"
	"github.com/PHPCraftdream/rush/internal/store/message"
	"github.com/PHPCraftdream/rush/internal/store/treestore"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
)

func TestSessionsKillRejectsEmptyIDBeforeBatchNote(t *testing.T) {
	a, dataDir := stopPurgeEnv(t)
	first, err := a.Sessions.CreateWithID(context.Background(), "kill-empty-id", "first")
	require.NoError(t, err)
	a.Shutdown()

	lockPath := sessionlock.SessionLockPath(dataDir, first.ID)
	emptyLockPath := sessionlock.SessionLockPath(dataDir, "")
	require.NoError(t, os.MkdirAll(filepath.Dir(lockPath), 0o700))
	lockMarker := []byte("99999999\nfull-lock-marker\n")
	require.NoError(t, os.WriteFile(lockPath, lockMarker, 0o600))
	emptyLockMarker := []byte("empty-id-lock-marker\n")
	cmd := &cobra.Command{}
	ensureRootFlagStandIns(cmd, dataDir)
	cmd.Flags().Bool("keep-lock", false, "")
	cmd.Flags().Duration("wait", time.Second, "")
	stopPurgeCmdContext(t, cmd)

	for i, id := range []string{"", "", "   "} {
		if i == 1 {
			require.NoError(t, os.WriteFile(emptyLockPath, emptyLockMarker, 0o600))
		}
		t.Run(fmt.Sprintf("id=%q", id), func(t *testing.T) {
			noteCalled, purgeCalled := false, false
			err := sessionsKillCmdRunWithBatchNote(cmd, []string{id}, func(*cobra.Command, string) { purgeCalled = true }, func(context.Context, string, string) BatchKillScopeState {
				noteCalled = true
				return BatchKillScopeState{}
			})
			require.Error(t, err)
			require.Contains(t, err.Error(), "empty")
			require.False(t, noteCalled)
			require.False(t, purgeCalled)
			contents, readErr := os.ReadFile(lockPath)
			require.NoError(t, readErr)
			require.Equal(t, lockMarker, contents)
			if i > 0 {
				contents, readErr = os.ReadFile(emptyLockPath)
				require.NoError(t, readErr)
				require.Equal(t, emptyLockMarker, contents)
			} else {
				require.NoFileExists(t, emptyLockPath)
			}
		})
	}
}

func TestResolveKillIDUnreadableRowsAndPrefix(t *testing.T) {
	sess := coresession.Session{ID: "kill-prefix-visible"}
	rows := []coresession.Session{sess}
	prefix := coresession.HashID(sess.ID)[:6]

	id, err := resolveKillID(prefix, rows, &treestore.UnreadableError{Err: fmt.Errorf("unreadable tree")})
	require.Error(t, err)
	require.True(t, treestore.IsUnreadable(err))
	require.Empty(t, id)

	id, err = resolveKillID(prefix, rows, nil)
	require.NoError(t, err)
	require.Equal(t, sess.ID, id)
}

func TestResolveKillIDDeduplicatesAndPrefersExactID(t *testing.T) {
	other := coresession.Session{ID: "kill-other-visible"}
	sess := coresession.Session{ID: coresession.HashID(other.ID)[:6]}
	duplicate := []coresession.Session{sess, sess}

	id, err := resolveKillID(sess.ID, duplicate, nil)
	require.Error(t, err)
	require.Empty(t, id)

	id, err = resolveKillID(sess.ID, []coresession.Session{other, sess}, nil)
	require.NoError(t, err)
	require.Equal(t, sess.ID, id)
}

func TestSessionsKillResolvesShortHashAndPurgesExactStaleLock(t *testing.T) {
	a, dataDir := stopPurgeEnv(t)
	first, err := a.Sessions.CreateWithID(context.Background(), "kill-short-hash-a", "first")
	require.NoError(t, err)
	a.Shutdown()

	firstHash := coresession.HashID(first.ID)[:6]
	lockPath := sessionlock.SessionLockPath(dataDir, first.ID)
	require.NoError(t, os.MkdirAll(filepath.Dir(lockPath), 0o700))
	require.NoError(t, os.WriteFile(lockPath, []byte("99999999\n"), 0o600))
	backDateLock(t, lockPath)

	cmd := &cobra.Command{}
	ensureRootFlagStandIns(cmd, dataDir)
	cmd.Flags().Bool("keep-lock", false, "")
	cmd.Flags().Duration("wait", time.Second, "")
	stopPurgeCmdContext(t, cmd)

	var notedID, purgedID string
	readNote := func(_ context.Context, _, id string) BatchKillScopeState {
		notedID = id
		return BatchKillScopeState{Note: "seen full session ID"}
	}
	purge := func(_ *cobra.Command, id string) { purgedID = id }
	stderr := cmdtest.CaptureStderr(t, func() {
		err = sessionsKillCmdRunWithBatchNote(cmd, []string{firstHash}, purge, readNote)
	})
	require.NoError(t, err)
	require.Equal(t, first.ID, notedID)
	require.Equal(t, first.ID, purgedID)
	require.Contains(t, stderr, "seen full session ID")
	_, statErr := os.Stat(lockPath)
	require.True(t, os.IsNotExist(statErr), "the exact stale lock must be removed")
}

func TestSessionsKillShortHashErrorsBeforeBatchNote(t *testing.T) {
	a, dataDir := stopPurgeEnv(t)
	first, err := a.Sessions.CreateWithID(context.Background(), "kill-ambiguous-a", "first")
	require.NoError(t, err)
	prefix := coresession.HashID(first.ID)[:1]
	var collisionID string
	for i := 0; ; i++ {
		candidateID := fmt.Sprintf("kill-ambiguous-%d", i)
		if coresession.HashID(candidateID)[:1] == prefix {
			collisionID = candidateID
			break
		}
	}
	_, err = a.Sessions.CreateWithID(context.Background(), collisionID, "collision")
	require.NoError(t, err)
	a.Shutdown()

	cmd := &cobra.Command{}
	ensureRootFlagStandIns(cmd, dataDir)
	stopPurgeCmdContext(t, cmd)
	for _, tc := range []struct {
		name string
		id   string
	}{{name: "unknown", id: "no-such-session"}, {name: "ambiguous", id: prefix}} {
		t.Run(tc.name, func(t *testing.T) {
			noteCalled := false
			err := sessionsKillCmdRunWithBatchNote(cmd, []string{tc.id}, func(*cobra.Command, string) {}, func(context.Context, string, string) BatchKillScopeState {
				noteCalled = true
				return BatchKillScopeState{}
			})
			require.Error(t, err)
			require.Contains(t, err.Error(), map[string]string{"unknown": "not found", "ambiguous": "ambiguous"}[tc.name])
			require.False(t, noteCalled)
		})
	}
}

func TestSessionsKillNonexistentSlashAlias(t *testing.T) {
	a, dataDir := stopPurgeEnv(t)
	_, err := a.Sessions.CreateWithID(context.Background(), "with_slash", "with_slash")
	require.NoError(t, err)
	a.Shutdown()

	lockPath := sessionlock.SessionLockPath(dataDir, "with_slash")
	lockMarker := []byte("99999999\nshared-lock-marker\n")
	require.NoError(t, os.MkdirAll(filepath.Dir(lockPath), 0o700))
	require.NoError(t, os.WriteFile(lockPath, lockMarker, 0o600))
	cmd := &cobra.Command{}
	ensureRootFlagStandIns(cmd, dataDir)
	cmd.Flags().Bool("keep-lock", false, "")
	cmd.Flags().Duration("wait", time.Second, "")
	stopPurgeCmdContext(t, cmd)

	noteCalled, purgeCalled := false, false
	err = sessionsKillCmdRunWithBatchNote(cmd, []string{"with/slash"}, func(*cobra.Command, string) { purgeCalled = true }, func(context.Context, string, string) BatchKillScopeState {
		noteCalled = true
		return BatchKillScopeState{}
	})
	require.ErrorContains(t, err, "not found")
	require.False(t, noteCalled)
	require.False(t, purgeCalled)
	contents, readErr := os.ReadFile(lockPath)
	require.NoError(t, readErr)
	require.Equal(t, lockMarker, contents)
}

// On a case-insensitive volume the lock of "ProjectA" also answers to
// "projecta", which is nobody's session.
func TestSessionsKillCaseAliasIsNotAnExactLock(t *testing.T) {
	a, dataDir := stopPurgeEnv(t)
	_, err := a.Sessions.CreateWithID(context.Background(), "ProjectA", "ProjectA")
	require.NoError(t, err)
	a.Shutdown()

	lockPath := sessionlock.SessionLockPath(dataDir, "ProjectA")
	lockMarker := []byte("99999999\nshared-lock-marker\n")
	require.NoError(t, os.MkdirAll(filepath.Dir(lockPath), 0o700))
	require.NoError(t, os.WriteFile(lockPath, lockMarker, 0o600))
	cmd := &cobra.Command{}
	ensureRootFlagStandIns(cmd, dataDir)
	cmd.Flags().Bool("keep-lock", false, "")
	cmd.Flags().Duration("wait", time.Second, "")
	stopPurgeCmdContext(t, cmd)

	noteCalled, purgeCalled := false, false
	err = sessionsKillCmdRunWithBatchNote(cmd, []string{"projecta"}, func(*cobra.Command, string) { purgeCalled = true }, func(context.Context, string, string) BatchKillScopeState {
		noteCalled = true
		return BatchKillScopeState{}
	})
	require.ErrorContains(t, err, "not found")
	require.False(t, noteCalled)
	require.False(t, purgeCalled)
	contents, readErr := os.ReadFile(lockPath)
	require.NoError(t, readErr)
	require.Equal(t, lockMarker, contents)
}

func TestSessionsKillSlashIDCollisionsRejectBeforeBatchNote(t *testing.T) {
	a, dataDir := stopPurgeEnv(t)
	for _, id := range []string{"with/slash", "with_slash"} {
		_, err := a.Sessions.CreateWithID(context.Background(), id, id)
		require.NoError(t, err)
	}
	a.Shutdown()

	lockPath := sessionlock.SessionLockPath(dataDir, "with_slash")
	lockMarker := []byte("99999999\nshared-lock-marker\n")
	require.NoError(t, os.MkdirAll(filepath.Dir(lockPath), 0o700))
	require.NoError(t, os.WriteFile(lockPath, lockMarker, 0o600))
	cmd := &cobra.Command{}
	ensureRootFlagStandIns(cmd, dataDir)
	cmd.Flags().Bool("keep-lock", false, "")
	cmd.Flags().Duration("wait", time.Second, "")
	stopPurgeCmdContext(t, cmd)

	for _, id := range []string{"with/slash", "with_slash", coresession.HashID("with/slash")[:6], coresession.HashID("with_slash")[:6]} {
		t.Run(id, func(t *testing.T) {
			noteCalled, purgeCalled := false, false
			err := sessionsKillCmdRunWithBatchNote(cmd, []string{id}, func(*cobra.Command, string) { purgeCalled = true }, func(context.Context, string, string) BatchKillScopeState {
				noteCalled = true
				return BatchKillScopeState{}
			})
			require.Error(t, err)
			require.Contains(t, err.Error(), "ambiguous")
			require.False(t, noteCalled)
			require.False(t, purgeCalled)
			contents, readErr := os.ReadFile(lockPath)
			require.NoError(t, readErr)
			require.Equal(t, lockMarker, contents)
		})
	}
}

func TestSessionsKillFreeTurnLockPreservesLiveBatchQueue(t *testing.T) {
	for _, hasLock := range []bool{false, true} {
		for _, scope := range []BatchKillScopeState{{Note: "live held batch scope", Unconfirmed: true}, {Note: "batch scope is unreadable", Unconfirmed: true}, {Note: "only completion debt remains"}, {}} {
			note := scope.Note
			t.Run(fmt.Sprintf("lock=%v/note=%q", hasLock, note), func(t *testing.T) {
				a, dataDir := stopPurgeEnv(t)
				if a.RunQueuePump != nil {
					a.RunQueuePump.Stop()
				}
				ctx := context.Background()
				sess, err := a.Sessions.CreateWithID(ctx, "between-turn-parent", "parent waits for batch")
				require.NoError(t, err)
				mergeID, interruptID := seedQueuedWorkForStop(t, a, sess.ID)
				a.Shutdown()
				lockPath := sessionlock.SessionLockPath(dataDir, sess.ID)
				require.NoError(t, os.MkdirAll(filepath.Dir(lockPath), 0o700))
				if hasLock {
					require.NoError(t, os.WriteFile(lockPath, nil, 0o600))
				}
				cmd := &cobra.Command{}
				ensureRootFlagStandIns(cmd, dataDir)
				cmd.Flags().Bool("keep-lock", false, "")
				cmd.Flags().Duration("wait", time.Second, "")
				stopPurgeCmdContext(t, cmd)
				bounded := false
				var commandErr error
				stderr := cmdtest.CaptureStderr(t, func() {
					commandErr = sessionsKillCmdRunWithBatchNote(cmd, []string{sess.ID}, purgeQueuedWorkAfterStopForTest, func(ctx context.Context, _ string, id string) BatchKillScopeState {
						_, bounded = ctx.Deadline()
						require.Equal(t, sess.ID, id)
						return scope
					})
				})
				t.Cleanup(func() {
					if t.Failed() {
						if len(stderr) > 2048 {
							stderr = stderr[len(stderr)-2048:]
						}
						t.Logf("free-lock kill: lock=%v note=%q error=%v bounded_read=%v\n%s", hasLock, note, commandErr, bounded, stderr)
					}
				})
				require.True(t, bounded, "rescue metadata read needs a deadline")
				if scope.Unconfirmed {
					require.ErrorIs(t, commandErr, errBatchKillScopeUnconfirmed)
				} else {
					require.NoError(t, commandErr)
				}
				conn, err := db.Connect(ctx, dataDir)
				require.NoError(t, err)
				defer func() { require.NoError(t, db.ReleaseConn(conn)) }()
				// The queued work was seeded through the routed service, so it
				// lives in the session's per_tree database: verify through the
				// tree handles, not the shared conn.
				trees := treestore.OpenForLayout(ctx, dataDir, "per_tree")
				t.Cleanup(func() { _ = trees.Close() })
				write, read, release, err := routed.SessionHandles(ctx, routed.Trees{Store: trees}, sess.ID, conn, conn)
				require.NoError(t, err)
				defer release()
				sessions := coresession.NewService(db.New(read), write)
				pending, err := sessions.PeekInterruptInject(ctx, sess.ID)
				require.NoError(t, err)
				queued, err := sessions.HasOutstandingRunQueueEntriesForSession(ctx, sess.ID)
				require.NoError(t, err)
				preserved := scope.Unconfirmed || !hasLock
				require.Equal(t, preserved, queued, "a free parent lock is not proof that its live batch scope stopped")
				if preserved {
					require.NotNil(t, pending)
					require.Equal(t, interruptID, pending.MessageID)
				} else {
					require.Nil(t, pending)
				}
				messages := message.NewService(db.New(read))
				for _, id := range []string{mergeID, interruptID} {
					_, err := messages.Get(ctx, sess.ID, id)
					require.NoError(t, err, "kill is not delete-history")
				}
			})
		}
	}
}
