package treee2etest

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/PHPCraftdream/rush/internal/serve/cmd/sessions/sessobs"
	wire "github.com/PHPCraftdream/rush/internal/serve/server/wire"
	coresession "github.com/PHPCraftdream/rush/internal/session/service"
	"github.com/PHPCraftdream/rush/internal/session/service/routed"
	sessionfacts "github.com/PHPCraftdream/rush/internal/session/state/sessionfacts"
	"github.com/PHPCraftdream/rush/internal/store/db"
	"github.com/PHPCraftdream/rush/internal/store/treestore"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
)

type webSocket struct{ conn *websocket.Conn }

// serveWeb starts `rush serve` and connects the web socket the UI uses.
func (f *fixture) serveWeb(t *testing.T) (restAPI, webSocket) {
	t.Helper()
	// Agent work over WebSocket needs a token that may auto-approve.
	api := f.serve(t, strings.TrimSpace(f.rush(t, "tokens", "create", "--name", "web", "--scope", "admin,read,run", "--permission", "auto")))
	dialer := websocket.Dialer{HandshakeTimeout: 10 * time.Second, Subprotocols: []string{"rush.v1", "rush.bearer." + api.token}}
	conn, _, err := dialer.Dial("ws"+strings.TrimPrefix(api.base, "http")+"/ws", nil) //nolint:bodyclose // gorilla upgrade responses carry no body
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	return api, webSocket{conn}
}

func (s webSocket) send(t *testing.T, command string, payload any) {
	t.Helper()
	raw, err := json.Marshal(payload)
	require.NoError(t, err)
	require.NoError(t, s.conn.WriteJSON(wire.WSMessage{ID: command, Type: command, Payload: raw}))
}

// request sends command and decodes its reply, skipping broadcast events.
func (s webSocket) request(t *testing.T, command string, payload any, want string, into any) {
	t.Helper()
	s.send(t, command, payload)
	require.NoError(t, s.conn.SetReadDeadline(time.Now().Add(30*time.Second)))
	for {
		var reply wire.WSMessage
		require.NoError(t, s.conn.ReadJSON(&reply), command)
		if reply.ID != command {
			continue
		}
		require.Equal(t, want, reply.Type, reply.Error)
		require.NoError(t, json.Unmarshal(reply.Payload, into))
		return
	}
}

// The web list and "delete others" go past a broken tree. Fails if
// handleListSessions or handleDeleteOtherSessions returns the unreadable error.
func TestWebSocketListSkipsUnreadableTree(t *testing.T) {
	f := mixedStore(t)
	_, ws := f.serveWeb(t)

	var listed []struct{ ID string }
	ws.request(t, "list_sessions", map[string]any{}, wire.EventSessionsList, &listed)
	var ids []string
	for _, s := range listed {
		ids = append(ids, s.ID)
	}
	require.ElementsMatch(t, []string{"s", "t", "w"}, ids)

	var deleted wire.DeleteOtherSessionsResult
	ws.request(t, wire.CmdDeleteOtherSessions, wire.DeleteOtherSessionsPayload{KeepID: "s"}, wire.EventResponse, &deleted)
	require.ElementsMatch(t, []string{"t", "w"}, deleted.DeletedIDs)
	require.Empty(t, deleted.FailedIDs)
}

// The web Stop reaches the batch of a tree session. Fails if BatchStopOwners
// stays on the shared store (the root keeps running).
func TestWebSocketStopReachesTreeBatch(t *testing.T) {
	f := newFixture(t)
	dir := t.TempDir()
	started, release := filepath.Join(dir, "started"), filepath.Join(dir, "release")
	// Ends the program even when the stop did not.
	t.Cleanup(func() { _ = os.WriteFile(release, nil, 0o600) })
	f.model.scripts["stop"] = []step{func([]string) toolCall { return batchRun(f.program("held", started, release)) }}
	api, ws := f.serveWeb(t)

	var session, run struct {
		ID string `json:"id"`
	}
	api.call(t, http.MethodPost, "/sessions", `{"title":"stop"}`, &session)
	api.call(t, http.MethodPost, "/sessions/"+session.ID+"/runs", `{"prompt":"CALL-stop"}`, &run)
	require.Eventually(t, func() bool {
		_, err := os.Stat(started)
		return err == nil
	}, 30*time.Second, 100*time.Millisecond)

	ws.send(t, "cancel_agent", wire.CancelAgentPayload{SessionID: session.ID})

	require.Eventually(t, func() bool {
		cancelled := 0
		f.inTree(t, session.ID, func(count func(string) int) {
			cancelled = count(`SELECT COUNT(*) FROM batch_nodes WHERE node_id = root_id AND state = 'cancelled'`)
		})
		return cancelled == 1
	}, 30*time.Second, 200*time.Millisecond)
	f.requireNothingShared(t)
}

// The web panel reads and cancels the wake schedule of a tree session. Fails if
// wakeScheduleStoreFor builds a store over the shared database.
func TestWebSocketCancelsTreeWake(t *testing.T) {
	f := newFixture(t)
	f.killWithWake(t, 3600)
	_, ws := f.serveWeb(t)

	var snap wire.SessionWakeSchedulesPayload
	ws.request(t, "get_session_wake_schedules", map[string]any{"sessionID": "moved"}, wire.EventSessionWakeSchedules, &snap)
	require.Len(t, snap.Schedules, 1)
	require.Equal(t, "active", snap.Schedules[0].State)

	ws.request(t, "cancel_wake_schedule", wire.CancelWakeSchedulePayload{SessionID: "moved", ScheduleID: snap.Schedules[0].ID},
		wire.EventSessionWakeSchedules, &snap)
	require.Len(t, snap.Schedules, 1)
	require.Equal(t, "cancelled", snap.Schedules[0].State)
	f.inTree(t, "moved", func(count func(string) int) { require.Zero(t, count(activeWakes)) })
}

// listStatuses reads the STATUS of every row of `sessions list --json`.
func (f *fixture) listStatuses(t *testing.T) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(f.rush(t, "sessions", "list", "--json")), "\n") {
		item := decode[struct {
			ID     string `json:"id"`
			Status string `json:"status"`
		}](t, line)
		out[item.ID] = item.Status
	}
	return out
}

// The observer sees the open wake of a tree session. Fails if sessobs.Open does
// not route the wake-schedule store: the killed run then reads "crashed".
func TestSessionsListSeesWakeOfTreeSession(t *testing.T) {
	f := newFixture(t)
	f.killWithWake(t, 3600)

	status := f.listStatuses(t)["moved"]
	require.True(t, strings.HasPrefix(status, "running"), "status %q", status)
}

// A calm tree answers from its summary: it is not opened, so the broken file
// does not show. Fails if ReadableSessions or BatchRuntimeFacts opens a calm
// tree (the status is no longer "done"), or SessionEndReasonRows drops the
// summary's ended_reason.
func TestCalmTreeIsListedFromItsSummary(t *testing.T) {
	f := newFixture(t)
	f.run(t, "t", "CALL-plain FIRST-TEXT")
	f.breakTree(t, "t")
	_, ws := f.serveWeb(t)

	var listed []struct {
		ID          string
		EndedReason string
	}
	ws.request(t, "list_sessions", map[string]any{}, wire.EventSessionsList, &listed)
	require.Len(t, listed, 1)
	require.Equal(t, "t", listed[0].ID)
	require.NotEmpty(t, listed[0].EndedReason)

	require.Equal(t, map[string]string{"t": "done"}, f.listStatuses(t))
	facts := f.activityFacts(t, "t")
	require.Empty(t, facts.Unreadable)
	require.False(t, facts.EndUnreadable)
	require.Equal(t, listed[0].EndedReason, facts.EndedReason)
}

func (f *fixture) activityFacts(t *testing.T, session string) sessionfacts.ActivityFacts {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	obs, err := sessobs.Open(ctx, f.data)
	require.NoError(t, err)
	defer func() { require.NoError(t, obs.Close()) }()
	batch, err := obs.App.SessionActivityBatch(ctx, []string{session})
	require.NoError(t, err)
	return batch.ByID[session].Facts
}

// seedTree runs query on the tree of the session and closes it summarized, so
// that readers believe the registry.
func (f *fixture) seedTree(t *testing.T, session, query string, want treestore.WorkBits) {
	t.Helper()
	ctx := context.Background()
	shared, err := db.Connect(ctx, f.data)
	require.NoError(t, err)
	defer func() { require.NoError(t, db.ReleaseConn(shared)) }()
	tree := treestore.OpenForLayout(ctx, f.data, "per_tree")
	require.NotNil(t, tree)
	// Gives the store its summarizer.
	routed.Wrap(coresession.NewServiceWithWorkspace(db.New(shared), shared, nil, nil, "", "", true, coresession.WithTreeStore(tree)), tree)
	treeID, err := tree.Resolve(ctx, session)
	require.NoError(t, err)
	conns, err := tree.Open(ctx, treeID)
	require.NoError(t, err)
	_, err = conns.Write.ExecContext(ctx, query)
	require.NoError(t, err, query)
	require.NoError(t, tree.Release(treeID))
	require.NoError(t, tree.Close())

	observer := treestore.OpenReadOnly(ctx, f.data)
	require.NotNil(t, observer)
	defer func() { require.NoError(t, observer.Close()) }()
	summary, ok := observer.SummaryOf(ctx, session)
	require.True(t, ok, "%s: the summary is not trusted", session)
	require.NotZero(t, summary.Work&want, session)
}

// A tree with work of one kind reads the same from a trusted summary as from a
// direct read. Each case fails if workBitsSQL no longer sets its bit; "debt",
// "wake" and "batch" also if factWork drops it ("question" only without both
// HasDebt and HasQuestion).
func TestSummarizedWorkReadsAsDirectly(t *testing.T) {
	f := newFixture(t)
	cases := []struct {
		session, query string
		bit            treestore.WorkBits
	}{
		{"driver", `INSERT INTO session_drivers(session_id, host_id, pid, claimed_at) VALUES('driver', 'host', 1, 1)`, treestore.HasDriver},
		{"debt", `INSERT INTO session_notices(owner, kind, text, wake, delivery, reacted, created_at, updated_at)
			VALUES('debt', 'wake_failed', 'owed', 1, 'done', 0, 1, 1)`, treestore.HasDebt},
		{"question", `INSERT INTO session_notices(owner, kind, text, wake, delivery, reacted, created_at, updated_at)
			VALUES('question', 'child_question', '[batch-question node=n token=1 sequence=1 depth=1 child=c]
SUB-AGENT QUESTION: Which port?
Answer it.', 1, 'pending', 0, 1, 1)`, treestore.HasQuestion},
		{"wake", `INSERT INTO wake_schedules(id, owner_session_id, kind, message, next_run_at, state, created_at, updated_at)
			VALUES('wake-1', 'wake', 'once', 'tea', 4000000000, 'active', 1, 1)`, treestore.HasWake},
		{"batch", `INSERT INTO batch_nodes (node_id, root_id, owner_session_id, host_id, ordinal, kind, tool_call_id, input_hash, mode, origin_cli, state, created_at, updated_at)
			VALUES ('batch-root', 'batch-root', 'batch', 'host', 0, 'batch', 'call', 'hash', 'parallel', 1, 'running', 1, 1)`, treestore.HasLiveBatch},
	}
	for _, c := range cases {
		f.run(t, c.session, "CALL-plain")
	}
	// After the last run: a run's background passes settle seeded work.
	for _, c := range cases {
		f.seedTree(t, c.session, c.query, c.bit)
	}

	calm := f.listStatuses(t)
	require.True(t, f.activityFacts(t, "debt").DriverOwes)
	for _, c := range cases {
		f.markTree(t, c.session)
	}
	direct := f.listStatuses(t)

	require.Equal(t, direct, calm)
	require.NotEqual(t, "done", direct["driver"])
	require.Contains(t, direct["question"], "awaiting answer")
	require.True(t, strings.HasPrefix(direct["wake"], "running"), direct["wake"])
	require.Contains(t, direct["batch"], "(batch live)")
}

// A finished tree session reads "done", and a broken tree asked for together
// with others marks only itself. Fails if sessionEndReasons reads shared only,
// or SessionActivityBatch reads the facts of all ids instead of the readable ones.
func TestActivityBatchSkipsUnreadableTree(t *testing.T) {
	f := mixedStore(t)
	statuses := f.listStatuses(t)
	require.Equal(t, "done", statuses["s"])
	require.Equal(t, "done", statuses["t"])

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	obs, err := sessobs.Open(ctx, f.data)
	require.NoError(t, err)
	defer func() { require.NoError(t, obs.Close()) }()
	batch, err := obs.App.SessionActivityBatch(ctx, []string{"s", "t", "gone"})
	require.NoError(t, err)

	for _, id := range []string{"s", "t"} {
		require.Empty(t, batch.ByID[id].Facts.Unreadable, id)
		require.NotEmpty(t, batch.ByID[id].Facts.EndedReason, id)
	}
	require.Equal(t, []string{"the session's tree database"}, batch.ByID["gone"].Facts.Unreadable)
}

// A deadline of await_tasks in a tree session is a wake schedule of the tree; it
// fires in the waiting run. Takes the 60s minimum. Fails if await_tasks refuses
// max_wait_seconds in a tree session, or ClaimDue skips the trees.
func TestAwaitTasksDeadlineFiresInTreeSession(t *testing.T) {
	const elapsed = "await_tasks max_wait elapsed"
	f := newFixture(t)
	dir := t.TempDir()
	release := filepath.Join(dir, "release")
	free := func() { _ = os.WriteFile(release, nil, 0o600) }
	t.Cleanup(free)
	f.model.scripts["late"] = []step{
		func([]string) toolCall {
			return batchRun(f.program("outlast", filepath.Join(dir, "started"), release))
		},
		func([]string) toolCall {
			return toolCall{"await_tasks", map[string]any{"until": "all", "max_wait_seconds": 60}}
		},
	}
	// The job ends only once the model has seen the deadline.
	f.model.hold = func(users string) bool {
		if strings.Contains(users, elapsed) {
			free()
		}
		return false
	}

	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
	defer cancel()
	cmd, stdout, stderr := f.command(t, ctx, "run", "--role", "smart", "--json", "--session", "t", "--timeout", "150s", "CALL-late")
	require.NoError(t, cmd.Run(), "stdout: %s\nstderr: %s", stdout, stderr)

	f.inTree(t, "t", func(count func(string) int) {
		require.Equal(t, 1, count(`SELECT COUNT(*) FROM wake_schedules WHERE state = 'done'`))
		require.Equal(t, 1, count(wakeNotices+` AND delivery = 'done'`))
		require.Equal(t, 1, count(`SELECT COUNT(*) FROM messages WHERE role = 'user' AND parts LIKE '%`+elapsed+`%'`))
		require.Equal(t, 1, count(`SELECT COUNT(*) FROM messages WHERE role = 'tool' AND parts LIKE '%Sleeping (all)%'`))
	})
	require.Empty(t, f.wakePointers(t))
	f.requireNothingShared(t)
}

// Rerun cuts the history and the batch delivery of a tree session in its tree
// and answers again. Fails if handleRerunMessage passes a.DB() to
// batchRerunReconcile (the reply is an error).
func TestWebSocketRerunsTreeSession(t *testing.T) {
	const orphaned = `SELECT COUNT(*) FROM batch_nodes WHERE delivery = 'done' AND notice_message_id NOT IN (SELECT id FROM messages)`
	f := newFixture(t)
	f.model.scripts["wait"] = []step{
		func([]string) toolCall { return batchRun(f.program("one", "sleep")) },
		func([]string) toolCall { return toolCall{"await_tasks", map[string]any{"until": "all"}} },
	}
	f.run(t, "t", "CALL-plain FIRST-TEXT")
	f.run(t, "t", "CALL-wait SECOND-TEXT")
	f.run(t, "t", "CALL-plain THIRD-TEXT")
	f.inTree(t, "t", func(count func(string) int) {
		require.Positive(t, count(`SELECT COUNT(*) FROM batch_nodes WHERE delivery = 'done'`))
	})
	target := f.treeText(t, "t", `SELECT id FROM messages WHERE role = 'user' AND parts LIKE '%SECOND-TEXT%'`)
	// The replacement turn answers without launching the batch again.
	f.model.mu.Lock()
	delete(f.model.scripts, "wait")
	f.model.mu.Unlock()
	_, ws := f.serveWeb(t)

	var reply struct {
		Status string `json:"status"`
	}
	ws.request(t, wire.CmdRerunMessage, wire.RerunMessagePayload{SessionID: "t", MessageID: target}, wire.EventResponse, &reply)

	f.inTree(t, "t", func(count func(string) int) {
		require.Zero(t, count(`SELECT COUNT(*) FROM messages WHERE id = '`+target+`'`))
		require.Equal(t, 1, count(`SELECT COUNT(*) FROM messages WHERE role = 'user' AND parts LIKE '%FIRST-TEXT%'`))
		require.Equal(t, 1, count(`SELECT COUNT(*) FROM messages WHERE role = 'user' AND parts LIKE '%SECOND-TEXT%'`))
		require.Zero(t, count(`SELECT COUNT(*) FROM messages WHERE parts LIKE '%THIRD-TEXT%'`))
		require.Zero(t, count(orphaned))
	})
	f.requireNothingShared(t)
}

// The web fork and delete reach a tree session. Fails if handleForkSession's
// ForkSession or handleDeleteSession's Delete stays on the shared store.
func TestWebSocketForksAndDeletesTreeSession(t *testing.T) {
	f := newFixture(t)
	f.run(t, "t", "FIRST-TEXT")
	_, ws := f.serveWeb(t)

	ws.send(t, wire.CmdForkSession, wire.ForkSessionPayload{SessionID: "t", Title: "copy"})
	require.NoError(t, ws.conn.SetReadDeadline(time.Now().Add(30*time.Second)))
	var fork struct{ ID string }
	for fork.ID == "" {
		var reply wire.WSMessage
		require.NoError(t, ws.conn.ReadJSON(&reply))
		require.NotEqual(t, wire.EventError, reply.Type, reply.Error)
		if reply.Type == wire.EventSessionCreated {
			require.NoError(t, json.Unmarshal(reply.Payload, &fork))
		}
	}
	f.inTree(t, fork.ID, func(count func(string) int) {
		require.Equal(t, 1, count(`SELECT COUNT(*) FROM messages WHERE role = 'user' AND parts LIKE '%FIRST-TEXT%'`))
	})

	var deleted map[string]string
	ws.request(t, wire.CmdDeleteSession, wire.DeleteSessionPayload{SessionID: "t"}, wire.EventResponse, &deleted)

	listed := f.rush(t, "sessions", "list", "--json")
	require.NotContains(t, listed, `"id":"t"`)
	require.Contains(t, listed, `"id":"`+fork.ID+`"`)
	f.requireUnregistered(t, "t")
	f.requireNothingShared(t)
}
