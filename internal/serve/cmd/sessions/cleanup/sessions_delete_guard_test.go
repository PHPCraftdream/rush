package sessclean

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/PHPCraftdream/rush/internal/serve/cmd/cli/cmdkit"
	"github.com/PHPCraftdream/rush/internal/serve/cmd/cli/cmdtest"
	sesslocks "github.com/PHPCraftdream/rush/internal/serve/cmd/sessions/live/locks"
	"github.com/PHPCraftdream/rush/internal/serve/cmd/sessions/sessobs"
	"github.com/PHPCraftdream/rush/internal/session"
	"github.com/PHPCraftdream/rush/internal/session/proc/sessionlock"
	coresession "github.com/PHPCraftdream/rush/internal/session/service"
	"github.com/PHPCraftdream/rush/internal/session/state/sessionhosts"
	"github.com/PHPCraftdream/rush/internal/store/db"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
)

func runDeleteSelector(t *testing.T, cmd *cobra.Command, id string) (string, error) {
	t.Helper()
	cmd.SetArgs([]string{id})
	var runErr error
	_, stderr := cmdtest.CaptureStdoutAndStderr(t, func() { runErr = cmd.Execute() })
	return strings.Join(strings.Fields(stderr), " "), runErr
}

func requireSelectorHistory(t *testing.T, dataDir, id, text string) {
	t.Helper()
	obs, err := sessobs.Open(context.Background(), dataDir)
	require.NoError(t, err)
	defer obs.Close()
	rows, err := obs.App.Messages.List(context.Background(), id)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, text, rows[0].FullText())
}

// Breaking one-line change: remove ordinary delete's acquireSessionLocks guard.
func TestSessionsDeleteRefusesHeldSessionLock(t *testing.T) {
	cmd, seed, dataDir := newDeleteSelectorCLI(t)
	sess, err := seed.Sessions.CreateWithID(t.Context(), "delete-held-session-lock", "held session")
	require.NoError(t, err)
	seedSelectorMessage(t, seed, sess.ID, "keep held-lock history")
	seed.Shutdown()

	holder, err := sessionlock.TryAcquireSessionLock(dataDir, sess.ID)
	require.NoError(t, err)
	defer holder.Release()

	stderr, runErr := runDeleteSelector(t, cmd, sess.ID)
	require.ErrorContains(t, runErr, "refusing to delete")
	output := strings.Join(strings.Fields(runErr.Error()+" "+stderr), " ")
	require.Contains(t, output, "wait for it to finish")
	require.Contains(t, output, "rush sessions kill "+sess.ID)
	requireSelectorHistory(t, dataDir, sess.ID, "keep held-lock history")
}

// Breaking one-line change: omit the live run-driver check after lock acquisition.
func TestSessionsDeleteRefusesLiveRunDriver(t *testing.T) {
	cmd, seed, dataDir := newDeleteSelectorCLI(t)
	sess, err := seed.Sessions.CreateWithID(t.Context(), "delete-live-run-driver", "driven session")
	require.NoError(t, err)
	seedSelectorMessage(t, seed, sess.ID, "keep driver history")

	driverHost := sessionhosts.NewHostStore(seed.DB(), dataDir, os.Getpid(), "delete-driver-fixture")
	driverHost.RouteSessions(session.NewBatchStore(seed.DB()).Routed(seed.Sessions).TreeWriter)
	driverHostID, err := driverHost.EnsureHost(t.Context())
	require.NoError(t, err)
	require.NoError(t, driverHost.ClaimSessionDriver(t.Context(), sess.ID))
	driverHost.CloseKeepLock()
	t.Cleanup(func() { sessionhosts.ReleaseRetainedHostLocksForTest(driverHostID) })
	seed.Shutdown()

	stderr, runErr := runDeleteSelector(t, cmd, sess.ID)
	require.ErrorContains(t, runErr, "a live `rush run` loop still drives it")
	output := strings.Join(strings.Fields(runErr.Error()+" "+stderr), " ")
	require.Contains(t, output, "wait for it to finish")
	require.Contains(t, output, "rush sessions kill "+sess.ID)
	requireSelectorHistory(t, dataDir, sess.ID, "keep driver history")
}

// Breaking one-line change: call a.Sessions.Delete in deleteSessionByIDOrHash or
// drop the host probe in DeleteUndriven: a run that claims the session after the
// first check loses its history.
func TestSessionsDeleteRefusesAClaimInsideTheTransaction(t *testing.T) {
	for _, layout := range []string{"shared", "per_tree"} {
		t.Run(layout, func(t *testing.T) {
			_, seed, dataDir := newDeleteSelectorCLI(t)
			sessions := seed.Sessions
			if layout == "shared" {
				sessions = coresession.NewService(db.New(seed.DB()), seed.DB())
			}
			sess, err := sessions.CreateWithID(t.Context(), "delete-late-claim", "claimed late")
			require.NoError(t, err)
			driverHost := sessionhosts.NewHostStore(seed.DB(), dataDir, os.Getpid(), "late-claim-fixture")
			driverHost.RouteSessions(session.NewBatchStore(seed.DB()).Routed(seed.Sessions).TreeWriter)
			hostID, err := driverHost.EnsureHost(t.Context())
			require.NoError(t, err)
			require.NoError(t, driverHost.ClaimSessionDriver(t.Context(), sess.ID))

			require.ErrorContains(t, sesslocks.DeleteUndriven(t.Context(), seed, sess.ID), "claimed it")
			_, err = seed.Sessions.Get(t.Context(), sess.ID)
			require.NoError(t, err)

			driverHost.CloseKeepLock()
			sessionhosts.ReleaseRetainedHostLocksForTest(hostID)
			require.NoError(t, sesslocks.DeleteUndriven(t.Context(), seed, sess.ID), "the marker of a dead run does not protect")
			_, err = seed.Sessions.Get(t.Context(), sess.ID)
			require.Error(t, err)
		})
	}
}

// Breaking one-line change: make ordinary delete recursively remove children.
func TestSessionsDeleteKeepsChildSessions(t *testing.T) {
	cmd, seed, dataDir := newDeleteSelectorCLI(t)
	parent, err := seed.Sessions.CreateWithID(t.Context(), "delete-parent-with-child", "parent")
	require.NoError(t, err)
	child, err := seed.Sessions.CreateTaskSession(t.Context(), "delete-parent-child", parent.ID, "sub-agent")
	require.NoError(t, err)
	seed.Shutdown()

	_, runErr := runDeleteSelector(t, cmd, parent.ID)
	require.NoError(t, runErr)
	obs, err := sessobs.Open(context.Background(), dataDir)
	require.NoError(t, err)
	defer obs.Close()
	_, err = obs.App.Sessions.Get(context.Background(), child.ID)
	require.NoError(t, err, "parent_session_id has no cascading foreign key; ordinary delete leaves children alone")
	_, err = obs.App.Sessions.Get(context.Background(), parent.ID)
	require.Error(t, err)
}

// Breaking one-line change: remove the refusal and recovery instructions from delete help.
func TestSessionsDeleteHelpDocumentsLiveOwnerRefusal(t *testing.T) {
	cmd := cmdkit.DeepFreshCmd(sessionsDeleteCmd)
	long := strings.Join(strings.Fields(cmd.Long), " ")
	require.Contains(t, long, "a turn holds the session lock")
	require.Contains(t, long, "a live run driver")
	require.Contains(t, long, "rush sessions kill <id>")
}
