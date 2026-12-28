package wsapi

// Batch seeding fake for the rerun cancel-window/hold tests (task #630 /
// R2C-4): the handler's committed truncation is session.BatchRerunReconcile
// over batch_nodes rows, and its post-commit stop goes to the optional
// agent.BatchRerunStopper on a detached goroutine; batchStopCoordinator
// records the stop.

import (
	"context"
	"database/sql"
	"sync"
	"testing"

	"github.com/PHPCraftdream/rush/internal/serve/server/hub"
	"github.com/PHPCraftdream/rush/internal/serve/server/wire"
	"github.com/PHPCraftdream/rush/internal/session"
	"github.com/PHPCraftdream/rush/internal/store/db"
	"github.com/PHPCraftdream/rush/internal/store/treestore"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
)

// rerunBatchFxHost is the host id seedRerunBatchRoot reserves its root
// incarnation under; it comes back verbatim in the reconcile's Voided set.
const rerunBatchFxHost = "rerun-handler-fx-host"

// seedRerunBatchRoot reserves one live batch root incarnation for the
// fixture's owner/tool call (root kind=batch, mode parallel, state running,
// ControlState none, never acked) and records its id on the fixture so
// jobDelivery reads that row's delivery column. The fixture seeds exactly
// one live batch root incarnation, standing in for the rerunCallID job;
// tests that assert exact voided sets read it from f.batchSnap.
func seedRerunBatchRoot(t *testing.T, f *rerunHandlerFx) session.BatchSnapshot {
	t.Helper()
	ctx := context.Background()
	store := session.NewBatchStore(rerunOwnerDB(t, f, f.sessionID))
	res, err := store.Reserve(ctx, session.BatchReservation{
		Owner: f.sessionID, Host: rerunBatchFxHost, RunnerID: "rerun-handler-test",
		ToolCallID: rerunCallID, InputHash: "hash-" + rerunCallID, Sequence: 1,
		Root: session.BatchReservationNode{Values: db.ReserveBatchNodeParams{
			Kind: "batch", Mode: sql.NullString{String: "parallel", Valid: true},
			State: "running", ControlState: "none",
		}},
	})
	require.NoError(t, err)
	if routed, ok := f.a.Sessions.(interface{ Trees() *treestore.Store }); ok {
		treeID, err := routed.Trees().ResidentTree(ctx, f.sessionID)
		require.NoError(t, err)
		if treeID != "" {
			require.NoError(t, routed.Trees().AddRoot(ctx, res.Snapshot.Root.RootID, treeID))
		}
	}
	f.batchRootID = res.Snapshot.Root.RootID
	return res.Snapshot
}

// rerunOwnerDB is the writer for the database holding sessionID. Keep its
// routed tree lease alive for the fixture lifetime.
func rerunOwnerDB(t *testing.T, f *rerunHandlerFx, sessionID string) *sql.DB {
	t.Helper()
	writer, release, err := session.NewBatchStore(f.a.DB()).Routed(f.a.Sessions).
		OwnerWriter(context.Background(), sessionID, f.a.DB())
	require.NoError(t, err)
	t.Cleanup(release)
	return writer
}

// batchStopCoordinator wraps cancellableHoldCoordinator with the optional
// agent.BatchRerunStopper surface: it records every detached
// BatchRerunStopVoided call plus the exact voided incarnations, and closes
// joined when the call returns so a test can join the handler's detached
// goroutine through a channel instead of a sleep.
type batchStopCoordinator struct {
	cancellableHoldCoordinator

	mu     sync.Mutex
	calls  int
	voided []session.BatchRerunVoidedNode
	joined chan struct{}
}

// BatchRerunStopVoided implements agent.BatchRerunStopper.
func (m *batchStopCoordinator) BatchRerunStopVoided(_ context.Context, _ string, voided []session.BatchRerunVoidedNode) {
	m.mu.Lock()
	m.calls++
	m.voided = append(m.voided, voided...)
	m.mu.Unlock()
	if m.joined != nil {
		close(m.joined)
	}
}

// stopVoided returns the recorded call count and a copy of the voided set.
func (m *batchStopCoordinator) stopVoided() (int, []session.BatchRerunVoidedNode) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.calls, append([]session.BatchRerunVoidedNode(nil), m.voided...)
}

// Aliases and constructors of the former server hub fixtures.
type (
	AgentBusyPayload           = wire.AgentBusyPayload
	ModelOverrideWire          = wire.ModelOverrideWire
	SendMessagePayload         = wire.SendMessagePayload
	DeleteMessagePartPayload   = wire.DeleteMessagePartPayload
	DeleteMessagePayload       = wire.DeleteMessagePayload
	DeleteMessagesPayload      = wire.DeleteMessagesPayload
	DeleteOtherSessionsPayload = wire.DeleteOtherSessionsPayload
	DeleteOtherSessionsResult  = wire.DeleteOtherSessionsResult
	RenameSessionPayload       = wire.RenameSessionPayload
	RerunMessagePayload        = wire.RerunMessagePayload
	SetSessionModelsPayload    = wire.SetSessionModelsPayload
	UpdateMessagePartPayload   = wire.UpdateMessagePartPayload
	WSMessage                  = wire.WSMessage
	Client                     = hub.Client
)

const (
	EventAgentBusy         = wire.EventAgentBusy
	EventError             = wire.EventError
	EventResponse          = wire.EventResponse
	EventSessionUpdated    = wire.EventSessionUpdated
	EventSessionsList      = wire.EventSessionsList
	CmdDeleteMessage       = wire.CmdDeleteMessage
	CmdDeleteMessagePart   = wire.CmdDeleteMessagePart
	CmdDeleteMessages      = wire.CmdDeleteMessages
	CmdDeleteOtherSessions = wire.CmdDeleteOtherSessions
	CmdListSessions        = wire.CmdListSessions
	CmdRenameSession       = wire.CmdRenameSession
	CmdRerunMessage        = wire.CmdRerunMessage
	CmdSendMessage         = wire.CmdSendMessage
	CmdSetSessionModels    = wire.CmdSetSessionModels
	CmdUpdateMessagePart   = wire.CmdUpdateMessagePart
)

// Package-local test constructors matching the former server hub fixtures.
func newHub() *hub.Hub                                       { return hub.NewHub() }
func newClient(h *hub.Hub, conn *websocket.Conn) *hub.Client { return hub.NewClient(h, conn) }
func newTitleCache() *hub.TitleCache                         { return hub.NewTitleCache() }
func newDetachedTestClient(sendBuf int) *hub.Client {
	return hub.NewDetachedClient(hub.NewHub(), sendBuf)
}

// newTestClient builds a Client detached from any real connection. Both
// c.reply and hub.Broadcast are non-blocking (select/default), so no hub
// event loop needs to be running for a handler to complete.
func newTestClient() *Client {
	c := newClient(newHub(), nil)
	c.ResizeSendChan(8)
	return c
}
