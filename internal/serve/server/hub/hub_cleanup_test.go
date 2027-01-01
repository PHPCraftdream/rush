package hub

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
)

func TestReadPumpClosureCannotBeOvertakenByQueuedRegistration(t *testing.T) {
	hub := NewHub()
	connReady := make(chan *websocket.Conn, 1)
	upgrader := websocket.Upgrader{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err == nil {
			connReady <- conn
		}
	}))
	defer srv.Close()

	clientConn, response, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	require.NoError(t, err)
	defer clientConn.Close()
	_ = response.Body.Close()
	var serverConn *websocket.Conn
	select {
	case serverConn = <-connReady:
	case <-time.After(2 * time.Second):
		t.Fatal("server WebSocket was not ready")
	}

	client := newClient(hub, serverConn)
	// Queue the real production registration before readPump can observe the
	// immediate peer close and queue its unregister on the separate channel.
	require.True(t, hub.TryRegister(context.Background(), client))
	readDone := make(chan struct{})
	go func() {
		(&gate{hub: hub}).readPump(context.Background(), client)
		close(readDone)
	}()
	require.NoError(t, clientConn.Close())
	select {
	case <-readDone:
	case <-time.After(2 * time.Second):
		t.Fatal("readPump did not finish after peer close")
	}
	require.True(t, client.closed.Load(), "readPump must publish closure before unregister")
	client.workers.Wait()
	select {
	case got := <-hub.unregister:
		require.Same(t, client, got)
	case <-time.After(time.Second):
		t.Fatal("readPump did not queue unregister")
	}

	// Model Run selecting unregister before the already-buffered register: the
	// unregister has been consumed above, and the real Run loop now handles the
	// still-queued registration.
	// Revert-check: remove Run's closed check on registration and this leaves the client active after unregister was consumed first.
	ctx, cancel := context.WithCancel(t.Context())
	hubDone := make(chan struct{})
	go func() { hub.Run(ctx); close(hubDone) }()
	select {
	case _, ok := <-client.send:
		require.False(t, ok, "closed registration must close its send channel, not activate the client")
	case <-time.After(2 * time.Second):
		cancel()
		<-hubDone
		t.Fatal("closed client was activated after unregister overtook registration")
	}
	cancel()
	<-hubDone
}

func TestReadPumpCleanupReturnsAfterHubStopped(t *testing.T) {
	hub := NewHub()
	runCtx, stopHub := context.WithCancel(context.Background())
	defer stopHub()
	go hub.Run(runCtx)
	g := &gate{hub: hub, onIncoming: func(context.Context, *Client, []byte) {}}

	stopHub()
	select {
	case <-hub.stopped:
	case <-time.After(time.Second):
		t.Fatal("hub did not stop")
	}

	for i := 0; i < cap(hub.unregister); i++ {
		select {
		case hub.unregister <- &Client{}:
		default:
			t.Fatal("could not fill hub unregister channel")
		}
	}

	connReady := make(chan *websocket.Conn, 1)
	upgrader := websocket.Upgrader{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		select {
		case connReady <- conn:
		case <-time.After(time.Second):
			_ = conn.Close()
		}
	}))
	defer srv.Close()

	clientConn, response, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	require.NoError(t, err)
	defer clientConn.Close()
	_ = response.Body.Close()

	var serverConn *websocket.Conn
	select {
	case serverConn = <-connReady:
	case <-time.After(time.Second):
		t.Fatal("server connection was not ready")
	}
	client := newClient(hub, serverConn)
	done := make(chan struct{})
	go func() {
		g.readPump(context.Background(), client)
		close(done)
	}()

	require.NoError(t, clientConn.Close())
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("readPump cleanup blocked after hub stopped")
	}
	require.Len(t, hub.unregister, cap(hub.unregister))
}
