package hub_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	appPkg "github.com/PHPCraftdream/rush/internal/app"
	"github.com/PHPCraftdream/rush/internal/config"
	"github.com/PHPCraftdream/rush/internal/serve/server/server"
	"github.com/PHPCraftdream/rush/internal/store/db"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
)

func TestServerInitialMCPStateSurvivesReplayTail(t *testing.T) {
	globalDir := t.TempDir()
	t.Setenv("RUSH_GLOBAL_CONFIG", filepath.Join(globalDir, "config"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(globalDir, "config"))
	t.Setenv("RUSH_GLOBAL_DATA", filepath.Join(globalDir, "data"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(globalDir, "data"))
	t.Setenv("RUSH_PROVIDER_CACHE_ONLY", "1")
	t.Setenv("RUSH_SKILLS_DIR", filepath.Join(globalDir, "skills"))

	workDir, dataDir := t.TempDir(), t.TempDir()
	require.NoError(t, os.MkdirAll(dataDir, 0o700))
	store, err := config.Init(workDir, dataDir, false)
	require.NoError(t, err)
	require.NoError(t, store.PersistMCPConfig(config.ScopeGlobal, "snapshot-server", config.MCPConfig{Type: config.MCPStdio, Command: "echo"}))
	conn, err := db.Connect(t.Context(), dataDir)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.ReleaseAll(dataDir) })
	application, err := appPkg.New(t.Context(), conn, store, appPkg.SkipAgentSetup())
	require.NoError(t, err)
	t.Cleanup(application.Shutdown)
	sess, err := application.Sessions.Create(t.Context(), "initial MCP snapshot regression")
	require.NoError(t, err)

	srv := server.New(application, "127.0.0.1:0", nil)
	ctx, cancel := context.WithCancel(context.Background())
	ready := make(chan string, 1)
	serveDone := make(chan error, 1)
	go func() { serveDone <- srv.Start(ctx, func(addr string) { ready <- addr }) }()
	var addr string
	select {
	case addr = <-ready:
	case err := <-serveDone:
		require.NoError(t, err)
		t.Fatal("server stopped before becoming ready")
	case <-time.After(5 * time.Second):
		cancel()
		<-serveDone
		t.Fatal("server did not become ready")
	}
	t.Cleanup(func() {
		cancel()
		select {
		case <-serveDone:
		case <-time.After(5 * time.Second):
			t.Error("server did not stop")
		}
	})

	dial := func() *websocket.Conn {
		t.Helper()
		endpoint := "ws://" + addr + "/ws?token=" + url.QueryEscape(srv.Token())
		ws, response, dialErr := websocket.DefaultDialer.Dial(endpoint, nil)
		require.NoError(t, dialErr)
		if response != nil && response.Body != nil {
			_ = response.Body.Close()
		}
		t.Cleanup(func() { _ = ws.Close() })
		return ws
	}
	readType := func(ws *websocket.Conn, want string) server.WSMessage {
		t.Helper()
		_ = ws.SetReadDeadline(time.Now().Add(5 * time.Second))
		for {
			_, raw, readErr := ws.ReadMessage()
			require.NoError(t, readErr, "waiting for %s", want)
			var event server.WSMessage
			require.NoError(t, json.Unmarshal(raw, &event))
			if event.Type == want {
				return event
			}
		}
	}

	// stateOf reads snapshots until one names the server.
	stateOf := func(ws *websocket.Conn) string {
		t.Helper()
		for {
			var snapshot server.MCPSnapshot
			require.NoError(t, json.Unmarshal(readType(ws, server.EventMCPState).Payload, &snapshot))
			for _, info := range snapshot.Servers {
				if info.Name == "snapshot-server" {
					return info.Status
				}
			}
		}
	}

	first := dial()
	readType(first, server.EventMCPState)
	require.NoError(t, application.MCPOwner().DisableSingle(store, "snapshot-server"))
	require.Equal(t, "disabled", stateOf(first))
	for i := 0; i < 448; i++ {
		require.NoError(t, application.Sessions.Rename(t.Context(), sess.ID, fmt.Sprintf("snapshot replay %d", i)))
		readType(first, server.EventSessionUpdated)
	}

	// Breaks when either BroadcastSticky of mcp_state is a plain Broadcast: 448 later events push it out of the replay.
	late := dial()
	require.Equal(t, "disabled", stateOf(late))
}
