package sesslive

// Task #1153: `sessions inject <id> --interrupt` followed by `sessions kill
// <id>` used to leave the durable queued-work rows (session_run_queue,
// pending_injects, orphan_call_outbox) behind. The RunQueuePump of the NEXT
// rush process on the same data directory picked them up and kept driving the
// session the operator had just stopped. These tests pin the purge wiring in
// the three stop commands (kill, reset --force, cancel).
//
// Revert-check: dropping the purgeQueuedWorkAfterStop call from any stop
// command leaves its legacy queued work behind; the helper is covered directly
// by TestPurgeQueuedWorkAfterStop_RemovesQueuedWork.

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/PHPCraftdream/rush/internal/app/queuewire"
	"github.com/PHPCraftdream/rush/internal/config"
	"github.com/PHPCraftdream/rush/internal/serve/cmd/cli/cmdkit"
	"github.com/PHPCraftdream/rush/internal/serve/cmd/cli/cmdtest"
	sessclean "github.com/PHPCraftdream/rush/internal/serve/cmd/sessions/cleanup"

	"github.com/PHPCraftdream/rush/internal/app"
	"github.com/PHPCraftdream/rush/internal/session/run/queueplan"
	session "github.com/PHPCraftdream/rush/internal/session/service"
	"github.com/PHPCraftdream/rush/internal/store/db"
	"github.com/PHPCraftdream/rush/internal/store/message"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
)

// stopPurgeCmdContext gives cmd an uncancelled context for the duration of
// the test. The stop commands read cmd.Context() — setupApp passes it to
// db.Connect (which panics on a nil context) and purgeQueuedWorkAfterStop
// passes it to the purge transaction — and calling RunE directly leaves
// cobra's internal ctx nil. Each command therefore gets its own fresh
// context; a cancelled one would be as fatal as a nil one.
func stopPurgeCmdContext(t *testing.T, cmd *cobra.Command) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	cmd.SetContext(ctx)
}

// stopPurgeEnv stands up an isolated app (same isolation
// isolateConfigEnvForTests mandates) with a configured --data-dir, so the
// command under test resolves the very directory the seed app wrote to.
func stopPurgeEnv(t *testing.T) (a *app.App, dataDir string, cmd *cobra.Command) {
	return stopPurgeEnvLayout(t, "")
}

func stopPurgeEnvLayout(t *testing.T, layout string) (a *app.App, dataDir string, cmd *cobra.Command) {
	t.Helper()
	tmp := cmdtest.IsolateConfigEnvForTests(t)

	workDir := t.TempDir()
	dataDir = filepath.Join(tmp, "stop-purge-data")
	require.NoError(t, os.MkdirAll(dataDir, 0o755))

	orig, err := os.Getwd()
	require.NoError(t, err)
	require.NoError(t, os.Chdir(workDir))
	setup := cmdkit.SetupApp
	if layout != "" {
		// A configured agent: only then does an ordinary start run the queue pump.
		seed := `{"options":{"store":{"layout":"` + layout + `"}},"providers":{"local":{"name":"Local","type":"openai-compat",` +
			`"base_url":"http://127.0.0.1:1","api_key":"k","discover_models":false,"models":[{"id":"m","name":"M"}]}},` +
			`"models":{"smart":{"provider":"local","model":"m"},"fast":{"provider":"local","model":"m"}}}`
		require.NoError(t, os.WriteFile(config.GlobalConfigData(), []byte(seed), 0o600))
		setup = cmdkit.SetupAppForStop
	}

	cmd = NewSessionsCancelCmd()

	// The debug/data-dir stand-ins and the context must live on
	// cmd itself, not a carrier command: both SetupApp (here
	// and inside assertNoQueuedWork) and PurgeQueuedWorkAfterStop read them
	// off the very cobra.Command they are handed.
	ensureResetRootFlags(cmd, dataDir)
	stopPurgeCmdContext(t, cmd)

	built, err := setup(cmd)
	require.NoError(t, err)
	if layout != "" {
		require.True(t, built.Config().IsConfigured())
		require.Nil(t, built.RunQueuePump)
	}
	require.Equal(t, dataDir, built.Config().Options.DataDirectory,
		"test setup assumption: the command must resolve the configured data dir")
	wantLayout := layout
	if wantLayout == "" {
		wantLayout = "per_tree"
	}
	require.Equal(t, wantLayout, built.Config().Options.Store.EffectiveLayout())

	t.Cleanup(func() {
		builtDataDir := built.Config().Options.DataDirectory
		built.Shutdown()
		_ = os.Chdir(orig)
		_ = db.Release(builtDataDir)
		waitResetSQLiteHandleRelease(t, builtDataDir)
		waitResetSQLiteHandleRelease(t, workDir)
	})

	return built, dataDir, cmd
}

// seedQueuedWorkForStop leaves behind exactly what a stopped `sessions inject
// --interrupt` holder leaves: a durable run-queue row, one merge and one
// interrupt pending inject, and an orphan-call outbox row. The inject rows
// reference real message rows (pending_injects.message_id is a foreign key to
// messages), which also lets the caller assert that a purge is not a
// delete-history. Returns the two message ids.
func seedQueuedWorkForStop(t *testing.T, a *app.App, sessionID string) (mergeMsgID, interruptMsgID string) {
	t.Helper()
	ctx := context.Background()
	require.NoError(t, a.Sessions.EnqueueRunQueueEntry(ctx, "rq-x", sessionID, []byte(`{}`)))
	mergeMsg, err := a.Messages.Create(ctx, sessionID, message.CreateMessageParams{
		Role:  message.User,
		Parts: []message.ContentPart{message.TextContent{Text: "merge me"}},
	})
	require.NoError(t, err)
	interruptMsg, err := a.Messages.Create(ctx, sessionID, message.CreateMessageParams{
		Role:  message.User,
		Parts: []message.ContentPart{message.TextContent{Text: "interrupt me"}},
	})
	require.NoError(t, err)
	require.NoError(t, a.Sessions.CreatePendingInject(ctx, session.PendingInject{SessionID: sessionID, MessageID: mergeMsg.ID}))
	require.NoError(t, a.Sessions.CreatePendingInject(ctx, session.PendingInject{SessionID: sessionID, MessageID: interruptMsg.ID, Interrupt: true}))
	require.NoError(t, a.Sessions.WriteToOrphanOutbox(ctx, "ob-x", sessionID, []byte(`{}`)))
	return mergeMsg.ID, interruptMsg.ID
}

// assertNoQueuedWork verifies through a SECOND app on the same data dir that
// nothing is left for the next process's RunQueuePump to pick up, and shuts
// that app down again before returning: the MCP owner is process-wide, so a
// caller opening yet another app (to read the cancel flag, say) would
// otherwise fail with "application owner is already active".
//
// wantMsgIDs are message ids the purge must have left alone. `sessions reset
// --force` wipes history on purpose, so its test passes none.
func assertNoQueuedWork(t *testing.T, cmd *cobra.Command, dataDir, sessionID string, wantMsgIDs ...string) {
	t.Helper()
	ctx := context.Background()
	stopPurgeCmdContext(t, cmd)
	verify, err := cmdkit.SetupApp(cmd)
	require.NoError(t, err)
	defer verify.Shutdown()

	has, err := verify.Sessions.HasOutstandingRunQueueEntriesForSession(ctx, sessionID)
	require.NoError(t, err)
	require.False(t, has, "no run-queue row of the stopped session may survive")

	merge, hasInterrupt, err := verify.Sessions.DrainPendingInjects(ctx, sessionID)
	require.NoError(t, err)
	require.Empty(t, merge, "no pending merge inject may survive")
	require.False(t, hasInterrupt, "no pending interrupt inject may survive")

	orphanRows, err := verify.Sessions.ListPendingOrphanOutboxEntries(ctx)
	require.NoError(t, err)
	for _, e := range orphanRows {
		require.NotEqual(t, sessionID, e.SessionID, "no orphan-outbox row may survive")
	}

	if len(wantMsgIDs) > 0 {
		remaining, err := verify.Messages.List(ctx, sessionID)
		require.NoError(t, err)
		survived := make(map[string]bool, len(remaining))
		for _, m := range remaining {
			survived[m.ID] = true
		}
		for _, id := range wantMsgIDs {
			require.True(t, survived[id], "message %s must survive the purge: kill is not delete-history", id)
		}
	}
}

// The helper itself: opening the DB with setupAppLite must purge the session's
// durable queued work and must NOT start a RunQueuePump that would drain it.
func TestPurgeQueuedWorkAfterStop_RemovesQueuedWork(t *testing.T) {
	a, dataDir, cmd := stopPurgeEnv(t)
	ctx := context.Background()
	sess, err := a.Sessions.CreateWithID(ctx, "purge-stop-helper", "stop purge")
	require.NoError(t, err)
	mergeMsgID, interruptMsgID := seedQueuedWorkForStop(t, a, sess.ID)
	a.Shutdown()

	cmdtest.CaptureStderr(t, func() {
		sessclean.PurgeQueuedWorkAfterStop(cmd, sess.ID)
	})

	assertNoQueuedWork(t, cmd, dataDir, sess.ID, mergeMsgID, interruptMsgID)
}

// `sessions reset --force` proved the previous holder dead; its queued work
// must not survive the reset either.
func TestSessionsReset_ForcePurgesQueuedWork(t *testing.T) {
	a, dataDir, _ := stopPurgeEnv(t)
	ctx := context.Background()
	sess, err := a.Sessions.CreateWithID(ctx, "purge-stop-reset", "reset purge")
	require.NoError(t, err)
	seedQueuedWorkForStop(t, a, sess.ID)
	a.Shutdown()

	resetCmd := NewSessionsResetCmd()
	require.NoError(t, resetCmd.Flags().Set("force", "true"))
	ensureResetRootFlags(resetCmd, dataDir)
	stopPurgeCmdContext(t, resetCmd)
	cmdtest.CaptureStderr(t, func() {
		require.NoError(t, resetCmd.RunE(resetCmd, []string{sess.ID}))
	})

	assertNoQueuedWork(t, resetCmd, dataDir, sess.ID)
}

// `sessions cancel <id>` is an explicit stop request by name: the queued work
// goes away, but the cancel flag stays set (cancel ≠ purge-only).
func TestSessionsCancel_PurgesQueuedWork(t *testing.T) {
	a, dataDir, cmd := stopPurgeEnv(t)
	ctx := context.Background()
	sess, err := a.Sessions.CreateWithID(ctx, "purge-stop-cancel", "cancel purge")
	require.NoError(t, err)
	mergeMsgID, interruptMsgID := seedQueuedWorkForStop(t, a, sess.ID)
	a.Shutdown()

	cmdtest.CaptureStderr(t, func() {
		require.NoError(t, cmd.RunE(cmd, []string{sess.ID}))
	})

	assertNoQueuedWork(t, cmd, dataDir, sess.ID, mergeMsgID, interruptMsgID)

	stopPurgeCmdContext(t, cmd)
	verify, err := cmdkit.SetupApp(cmd)
	require.NoError(t, err)
	t.Cleanup(verify.Shutdown)
	cancelled, err := verify.Sessions.IsCancelRequested(ctx, sess.ID)
	require.NoError(t, err)
	require.True(t, cancelled, "cancel must still set the cancel flag it is documented to set")
}

// Opening reset or cancel with SetupApp lets its pump start the request first; deleting any stop
// path's purgeQueuedWorkAfterStop call leaves this web item pending for owner promotion.
func TestSessionsStopPurgesWebQueueBeforeOwnerScan(t *testing.T) {
	for _, layout := range []string{"single", "per_tree"} {
		for _, stopPath := range []string{"kill", "reset-force", "cancel"} {
			t.Run(layout+"/"+stopPath, func(t *testing.T) {
				a, dataDir, cancelCmd := stopPurgeEnvLayout(t, layout)
				ctx := context.Background()
				stopped, err := a.Sessions.CreateWithID(ctx, "stopped-"+stopPath, "stopped web queue")
				require.NoError(t, err)
				neighbor, err := a.Sessions.CreateWithID(ctx, "neighbor-"+stopPath, "neighbor web queue")
				require.NoError(t, err)

				webStore := queueplan.NewStore(queueplan.DefaultQuota())
				admit := func(sessionID, opID, content string) {
					t.Helper()
					err := a.QueueWithWork(ctx, sessionID, func() error {
						writer, release, err := a.BatchOwnerDB(ctx, sessionID, false)
						if err != nil {
							return err
						}
						defer release()
						_, err = webStore.Admit(ctx, writer, queueplan.Admit{SessionID: sessionID, ClientOpID: opID, Content: content})
						return err
					})
					require.NoError(t, err)
				}
				admit(stopped.ID, "stop-op", "stop this")
				admit(neighbor.ID, "neighbor-op", "neighbor work")

				var stopCmd *cobra.Command
				if stopPath == "kill" {
					// A current live holder lets kill prove death and reach its purge callback.
					holder := spawnKillTestLockHolder(t, dataDir, stopped.ID, true)
					t.Cleanup(func() { holder.stop(t) })
				}
				switch stopPath {
				case "kill":
					stopCmd = newResetTestKillCmd(t, dataDir, "")
				case "reset-force":
					stopCmd = NewSessionsResetCmd()
					require.NoError(t, stopCmd.Flags().Set("force", "true"))
					ensureResetRootFlags(stopCmd, dataDir)
					stopPurgeCmdContext(t, stopCmd)
				case "cancel":
					stopCmd = cancelCmd
				}
				a.Shutdown()
				stderr := cmdtest.CaptureStderr(t, func() {
					require.NoError(t, stopCmd.RunE(stopCmd, []string{stopped.ID}))
				})
				compactStderr := strings.Join(strings.Fields(stderr), " ")
				require.Contains(t, compactStderr, "purged queued work")
				require.Contains(t, compactStderr, "web_queue_items=1 (canceled)")

				stopPurgeCmdContext(t, stopCmd)
				lite, err := cmdkit.SetupAppLite(stopCmd)
				require.NoError(t, err)
				t.Cleanup(lite.Shutdown)
				owner, err := lite.Sessions.Get(ctx, neighbor.ID)
				require.NoError(t, err)
				newWire := func() *queuewire.Wired {
					return queuewire.Wire(queuewire.Params{
						Sessions:      lite.Sessions,
						WorkspaceRoot: owner.WorkspaceRoot,
						Home:          true,
						Handles: func(ctx context.Context, sessionID string) (*sql.DB, func(), error) {
							return lite.BatchOwnerDB(ctx, sessionID, false)
						},
					})
				}
				wired := newWire()
				wired.ScanHook(ctx)
				hasStopped, err := lite.Sessions.HasOutstandingRunQueueEntriesForSession(ctx, stopped.ID)
				require.NoError(t, err)
				require.False(t, hasStopped)
				wired = newWire()
				wired.ScanHook(ctx)
				hasStopped, err = lite.Sessions.HasOutstandingRunQueueEntriesForSession(ctx, stopped.ID)
				require.NoError(t, err)
				require.False(t, hasStopped)

				stoppedDB, releaseStopped, err := lite.BatchOwnerDB(ctx, stopped.ID, false)
				require.NoError(t, err)
				t.Cleanup(releaseStopped)
				var stoppedCount int
				require.NoError(t, stoppedDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM web_queue_items WHERE session_id=? AND state='canceled' AND last_error='session_stopped'`, stopped.ID).Scan(&stoppedCount))
				require.Equal(t, 1, stoppedCount)

				neighborDB, releaseNeighbor, err := lite.BatchOwnerDB(ctx, neighbor.ID, false)
				require.NoError(t, err)
				t.Cleanup(releaseNeighbor)
				var neighborQueueRows int
				require.NoError(t, neighborDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM web_queue_items WHERE session_id=? AND state IN ('pending','leased')`, neighbor.ID).Scan(&neighborQueueRows))
				require.Equal(t, 1, neighborQueueRows)
				var neighborRuns int
				require.NoError(t, neighborDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM session_run_queue WHERE session_id=? AND status IN ('pending','leased')`, neighbor.ID).Scan(&neighborRuns))
				require.Equal(t, 1, neighborRuns)
			})
		}
	}
}
