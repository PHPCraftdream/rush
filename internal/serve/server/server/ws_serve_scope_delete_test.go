package server

import (
	"encoding/json"
	"path/filepath"
	"testing"

	session "github.com/PHPCraftdream/rush/internal/session/service"
	"github.com/PHPCraftdream/rush/internal/store/db"
	"github.com/stretchr/testify/require"
)

func deletePayload(id string) json.RawMessage {
	raw, _ := json.Marshal(DeleteSessionPayload{SessionID: id})
	return raw
}

// TestServeWSDeleteSessionOwnership: a serve client may delete this
// workspace's own sessions, but a session bound to another checkout of a
// shared data directory is reported as not found and survives (design 17.5).
func TestServeWSDeleteSessionOwnership(t *testing.T) {
	f := newServeWSScopeFixture(t, false, map[string][]string{"run": {"run"}})
	ctx := t.Context()
	own, err := f.app.Sessions.Create(ctx, "own")
	require.NoError(t, err)
	foreignRoot := filepath.Join(t.TempDir(), "other-checkout")
	foreignSvc := session.NewServiceWithWorkspace(db.New(f.app.DB()), f.app.DB(), nil, nil, foreignRoot, foreignRoot, false)
	foreign, err := foreignSvc.Create(ctx, "foreign")
	require.NoError(t, err)

	conn := f.dial(t, "run")

	reply, _ := exchange(t, conn, WSMessage{ID: "del-foreign", Type: CmdDeleteSession, Payload: deletePayload(foreign.ID)})
	require.Equal(t, EventError, reply.Type)
	require.Equal(t, "session not found", reply.Error)
	_, err = f.app.Sessions.Get(ctx, foreign.ID)
	require.NoError(t, err, "a foreign session must survive")

	reply, _ = exchange(t, conn, WSMessage{ID: "del-missing", Type: CmdDeleteSession, Payload: deletePayload("no-such-session")})
	require.Equal(t, EventError, reply.Type)
	require.Equal(t, "session not found", reply.Error)

	reply, _ = exchange(t, conn, WSMessage{ID: "del-own", Type: CmdDeleteSession, Payload: deletePayload(own.ID)})
	require.Equal(t, EventResponse, reply.Type, "own session deletion: %+v", reply)
	require.Empty(t, reply.Error)
	_, err = f.app.Sessions.Get(ctx, own.ID)
	require.Error(t, err, "the own session must be gone")
}

// TestServeWSForeignSessionIsNotReachable: a serve client can neither read nor
// change another checkout's session, and does not see it in the list.
func TestServeWSForeignSessionIsNotReachable(t *testing.T) {
	f := newServeWSScopeFixture(t, false, map[string][]string{"run": {"run"}})
	ctx := t.Context()
	own, err := f.app.Sessions.Create(ctx, "own")
	require.NoError(t, err)
	foreignRoot := filepath.Join(t.TempDir(), "other-checkout")
	foreignSvc := session.NewServiceWithWorkspace(db.New(f.app.DB()), f.app.DB(), nil, nil, foreignRoot, foreignRoot, false)
	foreign, err := foreignSvc.Create(ctx, "foreign")
	require.NoError(t, err)

	conn := f.dial(t, "run")
	payload, err := json.Marshal(map[string]string{"sessionID": foreign.ID, "title": "taken", "messageID": "m"})
	require.NoError(t, err)
	for _, command := range []string{CmdLoadMessages, CmdRenameSession, CmdForkSession, CmdDeleteMessage} {
		reply, _ := exchange(t, conn, WSMessage{ID: command, Type: command, Payload: payload})
		require.Equal(t, EventError, reply.Type, command)
		require.Equal(t, "session not found", reply.Error, command)
	}
	// Model-visible edits are refused for an ask token before the ownership check.
	edited, _ := exchange(t, conn, WSMessage{ID: CmdUpdateMessageContent, Type: CmdUpdateMessageContent, Payload: payload})
	require.Equal(t, EventError, edited.Type)
	kept, err := f.app.Sessions.Get(ctx, foreign.ID)
	require.NoError(t, err)
	require.Equal(t, "foreign", kept.Title)

	reply, _ := exchange(t, conn, WSMessage{ID: "list", Type: CmdListSessions})
	require.Equal(t, EventSessionsList, reply.Type)
	require.Contains(t, string(reply.Payload), own.ID)
	require.NotContains(t, string(reply.Payload), foreign.ID)

	reply, _ = exchange(t, conn, WSMessage{ID: "load-own", Type: CmdLoadMessages, Payload: deletePayload(own.ID)})
	require.Equal(t, EventMessagesList, reply.Type, "own session stays readable: %+v", reply)
}

// TestUIDeleteSessionKeepsLegacyBehaviour documents that the loopback UI
// path (client without a serve identity) is deliberately unchanged by the
// serve-only ownership check: it still deletes whatever id it is given.
func TestUIDeleteSessionKeepsLegacyBehaviour(t *testing.T) {
	ctx := t.Context()
	a := newAttachmentsTestApp(t, t.TempDir(), t.TempDir())
	foreignRoot := filepath.Join(t.TempDir(), "other-checkout")
	foreignSvc := session.NewServiceWithWorkspace(db.New(a.DB()), a.DB(), nil, nil, foreignRoot, foreignRoot, false)
	foreign, err := foreignSvc.Create(ctx, "foreign")
	require.NoError(t, err)

	hub := newHub()
	go hub.Run(ctx)
	client := newClient(hub, nil)
	client.ResizeSendChan(16)
	hub.Register(client)

	handleDeleteSession(ctx, a, client, WSMessage{ID: "ui-del", Type: CmdDeleteSession, Payload: deletePayload(foreign.ID)})
	reply := replyByID(t, client, "ui-del")
	require.Equal(t, EventResponse, reply.Type)
	_, err = a.Sessions.Get(ctx, foreign.ID)
	require.Error(t, err, "legacy UI behaviour changed: the foreign session is still there")
}
