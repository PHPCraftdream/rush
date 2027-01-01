package wsapi_test

// CI wire tests over REAL sockets through the REAL gate (hub.NewGate +
// handleIncoming via server.NewServeAPI/server.NewWithPolicy/s.Start) for
// branch 4 of docs/plans/2026-12-26-web-server-queue-plan.md. The external
// test package is deliberate: importing internal/serve/server/server from the
// internal test package would be an import cycle, and only the external
// package exercises the production gate end to end.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/PHPCraftdream/rush/internal/agent"
	"github.com/PHPCraftdream/rush/internal/agent/provider/cliprovider"
	appPkg "github.com/PHPCraftdream/rush/internal/app"
	"github.com/PHPCraftdream/rush/internal/config"
	server "github.com/PHPCraftdream/rush/internal/serve/server/server"
	wire "github.com/PHPCraftdream/rush/internal/serve/server/wire"
	sessionhosts "github.com/PHPCraftdream/rush/internal/session/state/sessionhosts"
	"github.com/PHPCraftdream/rush/internal/store/db"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
)

// queueWireFixture is one app + one live WS listener serving dataDir.
type queueWireFixture struct {
	base      string // "ws://127.0.0.1:port"
	app       *appPkg.App
	store     *config.APITokenStore
	sessionID string // a real session owned by the fixture app
	workspace string // the fixture dataDir (for the pinned binding)
}

// newQueueWireFixture builds the production listener over a real App, isolated
// from the host's real global config. Mirrors newBatchFixtureWith
// (server/api_batch_fixture_test.go) and newAttachmentsTestApp
// (wsapi/fixture_test.go). Default (no opts) the App is fully wired, so
// App.QueueWired is true and the production gate serves the queue; pass
// appPkg.SkipAgentSetup for the flag-off fixture: no queuewire wiring ever
// installs and the gate refuses every frame.
func newQueueWireFixture(t *testing.T, opts ...appPkg.Option) *queueWireFixture {
	return newQueueWireFixtureLayout(t, "single", opts...)
}

// newPerTreeQueueWireFixture is newQueueWireFixture under the per_tree store
// layout: the app's sessions service then
// reserves each new root session as a TREE-RESIDENT tree root, so the fixture
// session exercises the queue gate's per-tree refusal for real.
func newPerTreeQueueWireFixture(t *testing.T, opts ...appPkg.Option) *queueWireFixture {
	return newQueueWireFixtureLayout(t, "per_tree", opts...)
}

func newQueueWireFixtureLayout(t *testing.T, layout string, opts ...appPkg.Option) *queueWireFixture {
	t.Helper()
	isolate := t.TempDir()
	t.Setenv("XDG_DATA_HOME", isolate)
	t.Setenv("RUSH_GLOBAL_DATA", isolate)
	configDir := filepath.Join(isolate, "config")
	require.NoError(t, os.MkdirAll(configDir, 0o755))
	t.Setenv("XDG_CONFIG_HOME", configDir)
	t.Setenv("RUSH_GLOBAL_CONFIG", configDir)
	globalDir := t.TempDir()
	t.Setenv("RUSH_GLOBAL_DIR", globalDir)
	// The process-wide heartbeat writer must not inherit a real output dir.
	t.Setenv("RUSH_HEARTBEAT_DIR", "")
	// Provider discovery must not make a real Catwalk network call.
	t.Setenv("RUSH_PROVIDER_CACHE_ONLY", "1")
	t.Setenv("RUSH_SKILLS_DIR", filepath.Join(isolate, "skills"))

	// An ambient claude/gemini on PATH would otherwise synthesize a local-cli
	// provider nondeterministically (see forceLocalCLIProviderForTest).
	origAvailable := cliprovider.AvailableFunc
	cliprovider.AvailableFunc = func() []cliprovider.CLISpec {
		return []cliprovider.CLISpec{cliprovider.All[0]}
	}
	t.Cleanup(func() { cliprovider.AvailableFunc = origAvailable })

	dataDir := t.TempDir()
	cfg, err := config.Init(dataDir, dataDir, false, config.WithCLIModels(cliprovider.AvailableCLIModels))
	require.NoError(t, err)
	if layout != "" {
		cfg.Config().Options.Store.Layout = layout
	}
	cfg.SetupAgents()
	resolvedDataDir := cfg.Config().Options.DataDirectory
	require.NotEmpty(t, resolvedDataDir)
	// Mirrors setupApp's createDotRushDir: db.Connect expects the data
	// directory to already exist.
	require.NoError(t, os.MkdirAll(resolvedDataDir, 0o700))
	conn, err := db.Connect(t.Context(), resolvedDataDir)
	require.NoError(t, err)
	// ReleaseAll, not Release: App.Shutdown's forced path may skip Release, so
	// a paired Release can leave the pool refCount above zero forever
	// (breaking t.TempDir cleanup on Windows) — see newAttachmentsTestApp.
	t.Cleanup(func() { _ = db.ReleaseAll(resolvedDataDir) })
	// Forced shutdown pins host handles; LIFO must release them after
	// Shutdown and before DB/TempDir cleanup.
	t.Cleanup(func() { sessionhosts.ReleaseRetainedHostLocksForTest() })
	app, err := appPkg.New(t.Context(), conn, cfg, opts...)
	require.NoError(t, err)
	if len(opts) == 0 {
		require.True(t, app.QueueWired(), "the positive fixture's app must be actually wired")
	} else {
		require.False(t, app.QueueWired(), "the SkipAgentSetup fixture must stay unwired")
	}
	t.Cleanup(app.Shutdown)
	// Wire tests read admitted rows as admission left them: nothing executes them.
	if app.RunQueuePump != nil {
		app.RunQueuePump.Stop()
	}
	original := app.AgentCoordinator
	// Retain startup ownership even when a test replaces the coordinator.
	t.Cleanup(func() {
		if original != nil {
			original.CancelAll()
			if ctrl, ok := original.(agent.WakeScheduleController); ok {
				ctrl.StopWakeScheduler()
			}
		}
	})

	sess, err := app.Sessions.Create(t.Context(), "queue wire")
	require.NoError(t, err)
	store := config.GlobalAPITokenStore()
	policy := server.ListenerPolicy{
		Address: "127.0.0.1:0", Workspace: dataDir,
		Surfaces: []server.ListenerSurface{server.SurfaceREST, server.SurfaceWS},
		Limits:   server.ListenerLimits{MaxConnsPerToken: 20, RPS: 100000, Burst: 100000},
	}
	api, err := server.NewServeAPI(policy, app, store, nil)
	require.NoError(t, err)
	api.Configure(&policy)
	srv := server.NewWithPolicy(app, policy, nil)
	ctx, cancel := context.WithCancel(t.Context())
	ready := make(chan string, 1)
	errCh := make(chan error, 1)
	go func() { errCh <- srv.Start(ctx, func(addr string) { ready <- addr }) }()
	var addr string
	select {
	case addr = <-ready:
	case err := <-errCh:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("server did not become ready")
	}
	// Registered last: the Start context is cancelled before api.Stop runs.
	t.Cleanup(func() {
		cancel()
		select {
		case e := <-errCh:
			if e != nil {
				t.Errorf("server stopped: %v", e)
			}
		case <-time.After(5 * time.Second):
			t.Error("server did not stop")
		}
	})
	t.Cleanup(func() {
		ctxStop, cancelStop := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancelStop()
		_ = api.Stop(ctxStop)
	})
	return &queueWireFixture{
		base:      "ws://" + addr,
		app:       app,
		store:     store,
		sessionID: sess.ID,
		workspace: dataDir,
	}
}

func (f *queueWireFixture) token(t *testing.T, name string, scopes []string, permission string, binding config.APITokenBinding) string {
	t.Helper()
	tok, _, err := f.store.CreateAPITokenWithBinding(name, scopes, permission, nil, binding)
	require.NoError(t, err)
	return tok
}

func dialQueueWire(t *testing.T, f *queueWireFixture, tok string) *websocket.Conn {
	t.Helper()
	dialer := websocket.Dialer{HandshakeTimeout: 5 * time.Second}
	conn, resp, err := dialer.Dial(f.base+"/ws", http.Header{"Authorization": []string{"Bearer " + tok}})
	require.NoError(t, err, "dial: %v (%v)", err, resp)
	_ = resp.Body.Close()
	t.Cleanup(func() { _ = conn.Close() })
	// The token listener writes its Hello immediately after upgrade: consume
	// it so every later read observes post-hello traffic.
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, helloRaw, helloErr := conn.ReadMessage()
	require.NoError(t, helloErr, "no hello after upgrade")
	var hello wire.WSMessage
	require.NoError(t, json.Unmarshal(helloRaw, &hello))
	require.Equal(t, wire.EventHello, hello.Type)
	return conn
}

func sendFrame(t *testing.T, conn *websocket.Conn, id, typ string, payload any) {
	t.Helper()
	raw, err := json.Marshal(payload)
	require.NoError(t, err)
	encoded, err := json.Marshal(wire.WSMessage{ID: id, Type: typ, Payload: raw})
	require.NoError(t, err)
	_ = conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
	require.NoError(t, conn.WriteMessage(websocket.TextMessage, encoded))
}

func readFrame(t *testing.T, conn *websocket.Conn) (wire.WSMessage, bool) {
	t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, raw, err := conn.ReadMessage()
	if err != nil {
		return wire.WSMessage{}, false
	}
	var msg wire.WSMessage
	require.NoError(t, json.Unmarshal(raw, &msg))
	return msg, true
}

// waitFor reads frames until one matches BOTH id and type; the server hello
// and unrelated broadcasts get skipped.
func waitFor(t *testing.T, conn *websocket.Conn, wantID, wantType string) wire.WSMessage {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !time.Now().After(deadline) {
		msg, ok := readFrame(t, conn)
		require.True(t, ok, "read frame: connection closed or timed out waiting for %s/%s", wantID, wantType)
		if msg.Type != wantType || (wantID != "" && msg.ID != wantID) {
			continue
		}
		return msg
	}
	t.Fatalf("no %s/%s frame within the bound", wantID, wantType)
	return wire.WSMessage{}
}

// expectSilence fails if a matching frame arrives within the window; a read
// timeout is the expected pass.
func expectSilence(t *testing.T, conn *websocket.Conn, wantID, wantType string, within time.Duration) {
	t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(within))
	_, raw, err := conn.ReadMessage()
	if err != nil {
		return // timeout: expected
	}
	var msg wire.WSMessage
	if json.Unmarshal(raw, &msg) == nil && msg.Type == wantType && msg.ID == wantID {
		t.Fatalf("unexpected %s/%s frame: %s", wantID, wantType, raw)
	}
}

// local wire payload mirrors (json tags match wsapi/queue.go exactly).
type queueStatePayload struct {
	SessionID     string `json:"sessionID"`
	QueueProtocol int    `json:"queueProtocol"`
	Capabilities  struct {
		CapNormal bool `json:"capNormal"`
		CapActive bool `json:"capActive"`
	} `json:"capabilities"`
	SnapshotEpoch int64 `json:"snapshotEpoch"`
	QueueRevision int64 `json:"queueRevision"`
	Items         []struct {
		ID         string `json:"id"`
		ClientOpID string `json:"clientOpId"`
		Seq        int64  `json:"seq"`
		Revision   int64  `json:"revision"`
		State      string `json:"state"`
		Content    string `json:"content"`
	} `json:"items"`
	DoneItems []struct {
		ID      string `json:"id"`
		State   string `json:"state"`
		Content string `json:"content"`
	} `json:"doneItems"`
}

type queueReceiptPayload struct {
	SessionID     string `json:"sessionID"`
	ClientOpID    string `json:"clientOpId"`
	ItemID        string `json:"itemId"`
	Outcome       string `json:"outcome"`
	Error         string `json:"error"`
	QueueRevision int64  `json:"queueRevision"`
	QueueProtocol int    `json:"queueProtocol"`
}

type queueHintPayload struct {
	SessionID     string `json:"sessionID"`
	QueueRevision int64  `json:"queueRevision"`
}

func payloadOf(t *testing.T, msg wire.WSMessage, out any) {
	t.Helper()
	require.NoError(t, json.Unmarshal(msg.Payload, out), "payload: %s", msg.Payload)
}

// errorText returns the refusal message; c.Reply carries it in the
// envelope's Error field, not the payload.
func errorText(t *testing.T, msg wire.WSMessage) string {
	t.Helper()
	require.NotEmpty(t, msg.Error, "envelope: %+v payload: %s", msg, msg.Payload)
	return msg.Error
}

func queueWireCounts(t *testing.T, f *queueWireFixture) (items, ops int) {
	t.Helper()
	require.NoError(t, f.app.DB().QueryRowContext(t.Context(),
		`SELECT COUNT(*) FROM web_queue_items WHERE session_id = ?`, f.sessionID).Scan(&items))
	require.NoError(t, f.app.DB().QueryRowContext(t.Context(),
		`SELECT COUNT(*) FROM web_queue_ops WHERE session_id = ?`, f.sessionID).Scan(&ops))
	return items, ops
}

// TestQueueWireHandshakeOverLiveGate drives the plan-2.0 handshake, enqueue,
// hint, sticky snapshot, and status through the live gate.
func TestQueueWireHandshakeOverLiveGate(t *testing.T) {
	f := newQueueWireFixture(t)
	tok := f.token(t, "full", []string{"read", "run", "admin"}, "auto", config.APITokenBinding{})
	conn := dialQueueWire(t, f, tok)

	// 1. Probe: the reply is the plan-2.0 confirmation; the empty queue is
	// reported with the v1 capability set.
	sendFrame(t, conn, "q1", wire.CmdQueueSnapshot, map[string]any{"sessionID": f.sessionID, "queueProtocol": 1})
	var st queueStatePayload
	payloadOf(t, waitFor(t, conn, "q1", wire.EventQueueState), &st)
	require.Equal(t, f.sessionID, st.SessionID)
	require.Equal(t, 1, st.QueueProtocol)
	require.True(t, st.Capabilities.CapNormal)
	require.True(t, st.Capabilities.CapActive)
	require.Empty(t, st.Items)
	require.Equal(t, int64(0), st.QueueRevision)

	// 2. Enqueue is accepted with a wq_-prefixed item id.
	sendFrame(t, conn, "q2", wire.CmdQueueEnqueue, map[string]any{"sessionID": f.sessionID, "clientOpId": "op-1", "content": "hello"})
	var r queueReceiptPayload
	payloadOf(t, waitFor(t, conn, "q2", wire.EventQueueReceipt), &r)
	require.Equal(t, "accepted", r.Outcome)
	require.Equal(t, "op-1", r.ClientOpID)
	require.True(t, strings.HasPrefix(r.ItemID, "wq_"), "itemId %q", r.ItemID)
	require.GreaterOrEqual(t, r.QueueRevision, int64(1))
	require.Equal(t, 1, r.QueueProtocol)
	itemID := r.ItemID

	// 3. A fresh queue_hint announces the new revision.
	var hint queueHintPayload
	payloadOf(t, waitFor(t, conn, "", wire.EventQueueHint), &hint)
	require.Equal(t, f.sessionID, hint.SessionID)
	require.GreaterOrEqual(t, hint.QueueRevision, int64(1))

	// 4. The handshake is sticky (plan 2.0): a snapshot WITHOUT the probe
	// field still answers on this connection.
	sendFrame(t, conn, "q3", wire.CmdQueueSnapshot, map[string]any{"sessionID": f.sessionID})
	var st2 queueStatePayload
	payloadOf(t, waitFor(t, conn, "q3", wire.EventQueueState), &st2)
	require.Len(t, st2.Items, 1)
	item := st2.Items[0]
	require.Equal(t, "hello", item.Content)
	require.Equal(t, "pending", item.State)
	require.Equal(t, int64(1), item.Seq)
	require.Equal(t, int64(1), st2.QueueRevision)
	require.Equal(t, "op-1", item.ClientOpID)

	// 5. Status resolves a known op and stays silent about unknown ids
	// (plan 3.1).
	sendFrame(t, conn, "q4", wire.CmdQueueStatus, map[string]any{"sessionID": f.sessionID, "clientOpIds": []string{"op-1", "op-unknown"}})
	var r4 queueReceiptPayload
	payloadOf(t, waitFor(t, conn, "q4", wire.EventQueueReceipt), &r4)
	require.Equal(t, "op-1", r4.ClientOpID)
	require.Equal(t, "accepted", r4.Outcome)
	require.Equal(t, itemID, r4.ItemID)
	expectSilence(t, conn, "q4", wire.EventQueueReceipt, 600*time.Millisecond)
}

// Breaking change: dispatching queue frames on separate workers can persist Y before X.
func TestQueueWireFramesPersistInConnectionOrder(t *testing.T) {
	f := newQueueWireFixture(t)
	tok := f.token(t, "full", []string{"read", "run", "admin"}, "auto", config.APITokenBinding{})
	conn := dialQueueWire(t, f, tok)
	sendFrame(t, conn, "order-probe", wire.CmdQueueSnapshot, map[string]any{"sessionID": f.sessionID, "queueProtocol": 1})
	var probe queueStatePayload
	payloadOf(t, waitFor(t, conn, "order-probe", wire.EventQueueState), &probe)
	require.Equal(t, f.sessionID, probe.SessionID)
	require.Equal(t, 1, probe.QueueProtocol)

	// A frame with a file takes longer than the plain one behind it.
	const frames = 20
	for i := range frames {
		id := fmt.Sprintf("order-%02d", i)
		body := map[string]any{"sessionID": f.sessionID, "clientOpId": id, "content": id}
		if i%2 == 0 {
			body["attachments"] = []map[string]any{{"fileName": "x.txt", "mimeType": "text/plain", "base64": "aGVsbG8="}}
		}
		sendFrame(t, conn, id, wire.CmdQueueEnqueue, body)
	}
	for i := range frames {
		id := fmt.Sprintf("order-%02d", i)
		var receipt queueReceiptPayload
		payloadOf(t, waitFor(t, conn, id, wire.EventQueueReceipt), &receipt)
		require.Equal(t, "accepted", receipt.Outcome, id)
	}

	sendFrame(t, conn, "order-state", wire.CmdQueueSnapshot, map[string]any{"sessionID": f.sessionID})
	var state queueStatePayload
	payloadOf(t, waitFor(t, conn, "order-state", wire.EventQueueState), &state)
	require.Len(t, state.Items, frames)
	for i, item := range state.Items {
		require.Equal(t, fmt.Sprintf("order-%02d", i), item.Content)
	}
}

// TestQueueWireStatusMissingReceipts: reportMissing answers EVERY requested
// clientOpId of one queue_status request — the known op's real receipt and a
// correlated "missing" receipt for the absent id — each carrying its own
// clientOpId (never relying on reply order). Default (flag omitted) keeps the
// plan-3.1 silence about unknown ids.
//
// MUTATION: deleting the reportMissing branch in handleQueueStatus (keeping
// the default silence) leaves op-absent unanswered and fails the assertions
// below.
func TestQueueWireStatusMissingReceipts(t *testing.T) {
	f := newQueueWireFixture(t)
	tok := f.token(t, "full", []string{"read", "run", "admin"}, "auto", config.APITokenBinding{})
	conn := dialQueueWire(t, f, tok)

	// Handshake first (plan 2.0), mirroring the handshake test's setup.
	sendFrame(t, conn, "s-1", wire.CmdQueueSnapshot, map[string]any{"sessionID": f.sessionID, "queueProtocol": 1})
	payloadOf(t, waitFor(t, conn, "s-1", wire.EventQueueState), &queueStatePayload{})

	sendFrame(t, conn, "s0", wire.CmdQueueEnqueue, map[string]any{"sessionID": f.sessionID, "clientOpId": "op-known", "content": "x"})
	var r0 queueReceiptPayload
	payloadOf(t, waitFor(t, conn, "s0", wire.EventQueueReceipt), &r0)
	require.Equal(t, "accepted", r0.Outcome)

	// Known + missing in the SAME request, missing id FIRST (so any
	// positional-by-request-order answer fails), reportMissing set: two receipts.
	sendFrame(t, conn, "s1", wire.CmdQueueStatus, map[string]any{
		"sessionID": f.sessionID, "clientOpIds": []string{"op-absent", "op-known"}, "reportMissing": true,
	})
	byOp := map[string]queueReceiptPayload{}
	for len(byOp) < 2 {
		var r queueReceiptPayload
		payloadOf(t, waitFor(t, conn, "s1", wire.EventQueueReceipt), &r)
		byOp[r.ClientOpID] = r
	}
	known := byOp["op-known"]
	require.Equal(t, "accepted", known.Outcome)
	require.Equal(t, r0.ItemID, known.ItemID)
	missing := byOp["op-absent"]
	require.Equal(t, "missing", missing.Outcome)
	require.Empty(t, missing.ItemID)
	require.Equal(t, 1, missing.QueueProtocol)

	// Default omission: no reportMissing, an unknown id stays silent.
	sendFrame(t, conn, "s2", wire.CmdQueueStatus, map[string]any{
		"sessionID": f.sessionID, "clientOpIds": []string{"op-known", "op-absent"},
	})
	var r2 queueReceiptPayload
	payloadOf(t, waitFor(t, conn, "s2", wire.EventQueueReceipt), &r2)
	require.Equal(t, "op-known", r2.ClientOpID)
	expectSilence(t, conn, "s2", wire.EventQueueReceipt, 600*time.Millisecond)
}

// TestQueueWireMutationWithoutHandshakeStaysLegacy proves a mutating frame on
// an un-negotiated connection is refused before admission and nothing lands
// in the queue tables.
func TestQueueWireMutationWithoutHandshakeStaysLegacy(t *testing.T) {
	f := newQueueWireFixture(t)
	tok := f.token(t, "full", []string{"read", "run", "admin"}, "auto", config.APITokenBinding{})
	conn := dialQueueWire(t, f, tok)

	// No probe first: the enqueue is refused with the exact plan-2.0 reply.
	sendFrame(t, conn, "m1", wire.CmdQueueEnqueue, map[string]any{"sessionID": f.sessionID, "clientOpId": "op-early", "content": "x"})
	require.Equal(t, "queue protocol not negotiated", errorText(t, waitFor(t, conn, "m1", wire.EventError)))

	// An unmapped command is refused too.
	sendFrame(t, conn, "m2", "definitely_not_a_command", map[string]any{})
	require.Contains(t, errorText(t, waitFor(t, conn, "m2", wire.EventError)), "unknown command")

	// DB proof: nothing was admitted.
	items, ops := queueWireCounts(t, f)
	require.Zero(t, items)
	require.Zero(t, ops)
}

func TestCreateAndForkReturnCorrelatedSessionIDs(t *testing.T) {
	// Break: dropping either requester response or the broadcast capability marker fails.
	f := newQueueWireFixture(t)
	tok := f.token(t, "session correlation", []string{"read", "run", "admin"}, "auto", config.APITokenBinding{})
	conn := dialQueueWire(t, f, tok)

	requestSession := func(requestID, command string, payload any) string {
		t.Helper()
		sendFrame(t, conn, requestID, command, payload)
		var result wire.SessionRequestResult
		marked := make(map[string]bool, 2)
		for result.SessionID == "" || !marked[result.SessionID] {
			msg, ok := readFrame(t, conn)
			require.True(t, ok, "waiting for correlated session response and broadcast")
			if msg.Type == wire.EventResponse && msg.ID == requestID {
				require.NoError(t, json.Unmarshal(msg.Payload, &result))
			} else if msg.Type == wire.EventSessionCreated {
				require.True(t, msg.SessionRequestCorrelation)
				var session struct {
					ID string `json:"ID"`
				}
				require.NoError(t, json.Unmarshal(msg.Payload, &session))
				marked[session.ID] = true
			}
		}
		require.True(t, result.CorrelationSupported)
		require.True(t, marked[result.SessionID], "request response must match its session_created marker")
		return result.SessionID
	}

	created := requestSession("create-request", wire.CmdCreateSession, map[string]any{"title": "correlated create"})
	forked := requestSession("fork-request", wire.CmdForkSession, map[string]any{"sessionID": created, "title": "correlated fork"})
	require.NotEqual(t, created, forked)
}

// TestQueueWireAuthMatrix walks the pinned / scope / permission-mode /
// foreign-session rules over the live gate (plan 2.0.3).
func TestQueueWireAuthMatrix(t *testing.T) {
	f := newQueueWireFixture(t)
	other, err := f.app.Sessions.Create(t.Context(), "other")
	require.NoError(t, err)
	// A session row this process does not own (different workspace_root).
	now := time.Now().Unix()
	_, err = f.app.DB().ExecContext(t.Context(),
		`INSERT INTO sessions(id,title,workspace_root,git_branch,created_at,updated_at) VALUES('queue-wire-foreign','foreign','D:/definitely-not-this-workspace','main',?,?)`,
		now, now)
	require.NoError(t, err)

	// PINNED token. NOTE: a binding cannot carry the admin scope (binding
	// validation), so the pinned token's scopes are read+run and its kind is
	// "session" (the only pin kind the store accepts).
	pinWorkspace, err := config.CanonicalAPIWorkspace(f.workspace)
	require.NoError(t, err)
	pinned := f.token(t, "pinned", []string{"read", "run"}, "ask", config.APITokenBinding{
		Kind: "session", Pin: &config.APITokenPinBinding{Session: f.sessionID, Workspace: pinWorkspace},
	})
	cp := dialQueueWire(t, f, pinned)

	// a. A matching pin READS (plan 2.0.3).
	sendFrame(t, cp, "p1", wire.CmdQueueSnapshot, map[string]any{"sessionID": f.sessionID, "queueProtocol": 1})
	payloadOf(t, waitFor(t, cp, "p1", wire.EventQueueState), &queueStatePayload{})

	// b. ...but never MUTATES: the plan-2.0.3 pre-handler refusal.
	sendFrame(t, cp, "p2", wire.CmdQueueEnqueue, map[string]any{"sessionID": f.sessionID, "clientOpId": "op-pin", "content": "x"})
	require.Equal(t, "forbidden: pinned-token", errorText(t, waitFor(t, cp, "p2", wire.EventError)))

	// c. A session the pin does not name is invisible (404 mapping).
	sendFrame(t, cp, "p3", wire.CmdQueueSnapshot, map[string]any{"sessionID": other.ID, "queueProtocol": 1})
	require.Equal(t, "not found", errorText(t, waitFor(t, cp, "p3", wire.EventError)))

	// READ-ONLY token.
	ro := f.token(t, "reader", []string{"read"}, "readonly", config.APITokenBinding{})
	cr := dialQueueWire(t, f, ro)

	// d. The probe (read scope) succeeds.
	sendFrame(t, cr, "r1", wire.CmdQueueSnapshot, map[string]any{"sessionID": f.sessionID, "queueProtocol": 1})
	payloadOf(t, waitFor(t, cr, "r1", wire.EventQueueState), &queueStatePayload{})

	// e. The mutation is scope-refused.
	sendFrame(t, cr, "r2", wire.CmdQueueEnqueue, map[string]any{"sessionID": f.sessionID, "clientOpId": "op-ro", "content": "x"})
	require.Equal(t, "forbidden: scope", errorText(t, waitFor(t, cr, "r2", wire.EventError)))

	// RUN scope but permission "ask": queue mutations arm auto-approval, so
	// an ask-only token is refused with the agent-work denial.
	ask := f.token(t, "asker", []string{"read", "run"}, "ask", config.APITokenBinding{})
	ca := dialQueueWire(t, f, ask)

	// f. The probe succeeds.
	sendFrame(t, ca, "a1", wire.CmdQueueSnapshot, map[string]any{"sessionID": f.sessionID, "queueProtocol": 1})
	payloadOf(t, waitFor(t, ca, "a1", wire.EventQueueState), &queueStatePayload{})

	// g. The mutation is permission-mode-refused.
	sendFrame(t, ca, "a2", wire.CmdQueueEnqueue, map[string]any{"sessionID": f.sessionID, "clientOpId": "op-ask", "content": "x"})
	require.Equal(t, "forbidden: token permission mode does not allow agent work over WebSocket",
		errorText(t, waitFor(t, ca, "a2", wire.EventError)))

	// FOREIGN session with the full token: RefuseForeignSession for token
	// clients.
	full := f.token(t, "full", []string{"read", "run", "admin"}, "auto", config.APITokenBinding{})
	cf := dialQueueWire(t, f, full)
	sendFrame(t, cf, "f1", wire.CmdQueueSnapshot, map[string]any{"sessionID": "queue-wire-foreign", "queueProtocol": 1})
	require.Equal(t, "session not found", errorText(t, waitFor(t, cf, "f1", wire.EventError)))
}

// TestQueueWireLargeItemStaysReachable: an accepted item larger than the
// default snapshot page is still served to a reconnecting client (plan 4.5).
//
// MUTATION: dropping the budget raise in queuePage answers the second
// connection's probe with the snapshot-too-large error.
func TestQueueWireLargeItemStaysReachable(t *testing.T) {
	f := newQueueWireFixture(t)
	tok := f.token(t, "full", []string{"read", "run", "admin"}, "auto", config.APITokenBinding{})
	first := dialQueueWire(t, f, tok)
	sendFrame(t, first, "l1", wire.CmdQueueSnapshot, map[string]any{"sessionID": f.sessionID, "queueProtocol": 1})
	payloadOf(t, waitFor(t, first, "l1", wire.EventQueueState), &queueStatePayload{})

	big := strings.Repeat("x", 2<<20)
	sendFrame(t, first, "l2", wire.CmdQueueEnqueue, map[string]any{"sessionID": f.sessionID, "clientOpId": "op-large", "content": big})
	var r queueReceiptPayload
	payloadOf(t, waitFor(t, first, "l2", wire.EventQueueReceipt), &r)
	require.Equal(t, "accepted", r.Outcome)

	second := dialQueueWire(t, f, tok)
	sendFrame(t, second, "l3", wire.CmdQueueSnapshot, map[string]any{"sessionID": f.sessionID, "queueProtocol": 1})
	var st queueStatePayload
	payloadOf(t, waitFor(t, second, "l3", wire.EventQueueState), &st)
	require.Len(t, st.Items, 1)
	require.Len(t, st.Items[0].Content, len(big))
}

// TestQueueWireOversizedFrameIsRefused drives the >20 MiB negative of plan
// 5.2: the hub client's maxMessageSize is 20 MiB and gorilla answers an
// over-limit frame by closing, so the gate tears the connection down.
func TestQueueWireOversizedFrameIsRefused(t *testing.T) {
	f := newQueueWireFixture(t)
	tok := f.token(t, "full", []string{"read", "run", "admin"}, "auto", config.APITokenBinding{})
	conn := dialQueueWire(t, f, tok)

	big := bytes.Repeat([]byte("x"), 21*1024*1024)
	inner, err := json.Marshal(map[string]any{"sessionID": f.sessionID, "clientOpId": "op-big", "content": string(big)})
	require.NoError(t, err)
	env, err := json.Marshal(wire.WSMessage{ID: "big", Type: wire.CmdQueueEnqueue, Payload: inner})
	require.NoError(t, err)
	// A write error here is acceptable: the server may already be tearing the
	// connection down.
	_ = conn.SetWriteDeadline(time.Now().Add(30 * time.Second))
	_ = conn.WriteMessage(websocket.TextMessage, env)
	_ = conn.SetReadDeadline(time.Now().Add(15 * time.Second))
	_, _, readErr := conn.ReadMessage()
	require.Error(t, readErr)
	var ne net.Error
	require.False(t, errors.As(readErr, &ne) && ne.Timeout(),
		"read timed out instead of the gate closing the connection: %v", readErr)
}

// TestQueueWireFlagOffRefusesAdmission proves the shipped-off flag refuses
// every queue frame before admission: the fixture's SkipAgentSetup App never
// installs the queuewire wiring (wiredQueue stays nil), so the production
// per-app gate (App.QueueWired) is closed with no global or env override.
func TestQueueWireFlagOffRefusesAdmission(t *testing.T) {
	f := newQueueWireFixture(t, appPkg.SkipAgentSetup())
	require.False(t, f.app.QueueWired(), "the SkipAgentSetup fixture must be actually unwired")
	tok := f.token(t, "full", []string{"read", "run", "admin"}, "auto", config.APITokenBinding{})
	conn := dialQueueWire(t, f, tok)

	sendFrame(t, conn, "o1", wire.CmdQueueSnapshot, map[string]any{"sessionID": f.sessionID, "queueProtocol": 1})
	require.Equal(t, "queue wire disabled", errorText(t, waitFor(t, conn, "o1", wire.EventError)))

	sendFrame(t, conn, "o2", wire.CmdQueueEnqueue, map[string]any{"sessionID": f.sessionID, "clientOpId": "op-off", "content": "x"})
	require.Equal(t, "queue wire disabled", errorText(t, waitFor(t, conn, "o2", wire.EventError)))

	// DB proof: nothing was admitted.
	items, ops := queueWireCounts(t, f)
	require.Zero(t, items)
	require.Zero(t, ops)
}

// TestQueueWireSnapshotStatusPositive pins the admitted queue snapshot and
// status receipts over the live gate.
func TestQueueWireSnapshotStatusPositive(t *testing.T) {
	f := newPerTreeQueueWireFixture(t)
	tok := f.token(t, "full", []string{"read", "run", "admin"}, "auto", config.APITokenBinding{})
	conn := dialQueueWire(t, f, tok)
	sendFrame(t, conn, "probe", wire.CmdQueueSnapshot, map[string]any{"sessionID": f.sessionID, "queueProtocol": 1})
	var snapshot queueStatePayload
	payloadOf(t, waitFor(t, conn, "probe", wire.EventQueueState), &snapshot)
	require.Equal(t, f.sessionID, snapshot.SessionID)
	require.Equal(t, 1, snapshot.QueueProtocol)

	sendFrame(t, conn, "enqueue", wire.CmdQueueEnqueue, map[string]any{"sessionID": f.sessionID, "clientOpId": "op-positive", "content": "snapshot/status hello"})
	var receipt queueReceiptPayload
	payloadOf(t, waitFor(t, conn, "enqueue", wire.EventQueueReceipt), &receipt)
	require.Equal(t, "accepted", receipt.Outcome)
	sendFrame(t, conn, "snapshot", wire.CmdQueueSnapshot, map[string]any{"sessionID": f.sessionID})
	payloadOf(t, waitFor(t, conn, "snapshot", wire.EventQueueState), &snapshot)
	require.Len(t, snapshot.Items, 1)
	require.Equal(t, receipt.ItemID, snapshot.Items[0].ID)
	require.Equal(t, "pending", snapshot.Items[0].State)

	sendFrame(t, conn, "status", wire.CmdQueueStatus, map[string]any{"sessionID": f.sessionID, "clientOpIds": []string{"op-positive"}})
	payloadOf(t, waitFor(t, conn, "status", wire.EventQueueReceipt), &receipt)
	require.Equal(t, "accepted", receipt.Outcome)
	require.Equal(t, "op-positive", receipt.ClientOpID)
}
