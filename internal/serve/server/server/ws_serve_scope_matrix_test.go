package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"charm.land/fantasy"
	"github.com/PHPCraftdream/rush/internal/agent/safety/permission"
	appPkg "github.com/PHPCraftdream/rush/internal/app"
	"github.com/PHPCraftdream/rush/internal/config"
	session "github.com/PHPCraftdream/rush/internal/session/service"
	"github.com/PHPCraftdream/rush/internal/store/message"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
)

const (
	wsDeniedScope = "forbidden: scope"
	wsDeniedAdmin = "forbidden: admin commands are disabled on this listener"
	wsDeniedUnmap = "forbidden: unknown command"
)

var wsScopeLevels = []string{"read", "run", "config", "admin"}

func scopeLevel(scope string) int {
	for i, level := range wsScopeLevels {
		if scope == level {
			return i
		}
	}
	return -1
}

// expectedWSDenial restates the documented rule (design section 5) without
// calling AuthorizeCommand, so a wrong guard cannot agree with itself.
func expectedWSDenial(command, tokenScope string, allowAdmin bool) string {
	needed, ok := commandScopes[command]
	switch {
	case !ok:
		return wsDeniedUnmap
	case needed == "admin" && !allowAdmin:
		return wsDeniedAdmin
	case scopeLevel(tokenScope) < scopeLevel(needed):
		return wsDeniedScope
	}
	return ""
}

func sortedCommands() []string {
	commands := make([]string, 0, len(commandScopes))
	for command := range commandScopes {
		commands = append(commands, command)
	}
	sort.Strings(commands)
	return commands
}

func isForbiddenReply(reply WSMessage) bool {
	return reply.Type == EventError && (reply.Error == wsDeniedScope || reply.Error == wsDeniedAdmin || reply.Error == wsDeniedUnmap)
}

// TestServeWSCommandScopeMatrix sends EVERY command in commandScopes, as a
// token of each scope level, to a serve listener with and without
// allow_admin. Denied commands must produce the exact error envelope with the
// request id echoed, keep the connection usable and have no side effect.
// Allowed commands are executed only when they are side-effect safe here (the
// others are listed in skipExec; their denied side is still covered).
func TestServeWSCommandScopeMatrix(t *testing.T) {
	skipExec := map[string]bool{}
	execSafe := map[string]bool{CmdListSessions: true, CmdGetConfig: true, CmdGetLogs: true, CmdCreateSession: true}
	for _, command := range sortedCommands() {
		if !execSafe[command] {
			skipExec[command] = true
		}
	}
	for _, allowAdmin := range []bool{true, false} {
		t.Run(fmt.Sprintf("allowAdmin=%t", allowAdmin), func(t *testing.T) {
			f := newServeWSScopeFixture(t, allowAdmin, map[string][]string{
				"read": {"read"}, "run": {"run"}, "config": {"config"}, "admin": {"admin"},
			})
			victim, err := f.app.Sessions.Create(t.Context(), "must-survive")
			require.NoError(t, err)
			logPath := f.app.Store().LogPath()
			require.NoError(t, os.MkdirAll(filepath.Dir(logPath), 0o700))
			require.NoError(t, os.WriteFile(logPath, []byte("line one\nline two\n"), 0o600))
			created := 0
			for _, tokenScope := range wsScopeLevels {
				conn := f.dial(t, tokenScope)
				for _, command := range sortedCommands() {
					wantDenial := expectedWSDenial(command, tokenScope, allowAdmin)
					if wantDenial == "" && skipExec[command] {
						continue
					}
					message := WSMessage{ID: tokenScope + "/" + command, Type: command}
					if command == CmdGetLogs {
						message.Payload = json.RawMessage(`{}`)
					}
					if command == CmdDeleteSession {
						message.Payload = json.RawMessage(`{"sessionID":"` + victim.ID + `"}`)
					}
					if wantDenial == "" && command == CmdCreateSession {
						// Success is announced by a session_created broadcast, not by a correlated reply.
						sendCommand(t, conn, message)
						awaitType(t, conn, EventSessionCreated)
						created++
						continue
					}
					reply, _ := exchange(t, conn, message)
					if wantDenial != "" {
						if reply.Type != EventError || reply.ID != message.ID || reply.Error != wantDenial {
							t.Fatalf("%s as %s: reply %+v, want error %q", command, tokenScope, reply, wantDenial)
						}
						continue
					}
					if isForbiddenReply(reply) {
						t.Fatalf("%s as %s must be allowed, got %+v", command, tokenScope, reply)
					}
					if command == CmdGetLogs && reply.Type == EventError {
						t.Fatalf("get_logs for an admin token failed: %+v", reply)
					}
				}
				// Liveness after every denial burst: the connection still works.
				if list, _ := exchange(t, conn, WSMessage{ID: "alive-" + tokenScope, Type: CmdListSessions}); list.Type != EventSessionsList {
					t.Fatalf("list after %s burst = %+v", tokenScope, list)
				}
			}
			// No denied command had a side effect: the victim exists and the
			// only new sessions are the explicitly allowed create_session calls.
			_, err = f.app.Sessions.Get(t.Context(), victim.ID)
			require.NoError(t, err, "a denied delete_session removed the session")
			// A late broadcast of an earlier create may answer for a later one.
			var all []session.Session
			require.Eventually(t, func() bool {
				all, err = f.app.Sessions.List(t.Context())
				return err == nil && len(all) >= 1+created
			}, 10*time.Second, 20*time.Millisecond, "sessions after the matrix")
			require.Len(t, all, 1+created, "sessions after the matrix")
		})
	}
}

// TestServeWSUnmappedCommandDeniedForAdmin pins fail-closed behaviour: a
// command with no table entry is refused even for an admin token on a listener
// that allows admin commands.
func TestServeWSUnmappedCommandDeniedForAdmin(t *testing.T) {
	f := newServeWSScopeFixture(t, true, map[string][]string{"admin": {"admin"}})
	conn := f.dial(t, "admin")
	reply, _ := exchange(t, conn, WSMessage{ID: "unknown", Type: "definitely_not_a_command"})
	if reply.Type != EventError || reply.ID != "unknown" || reply.Error != wsDeniedUnmap {
		t.Fatalf("reply = %+v", reply)
	}
}

// TestServeWSControlPlaneIsGuarded covers the commands that bypass the normal
// worker queue: a read token must be refused before any control action runs
// and the server must keep serving.
func TestServeWSControlPlaneIsGuarded(t *testing.T) {
	f := newServeWSScopeFixture(t, true, map[string][]string{"read": {"read"}})
	conn := f.dial(t, "read")
	sess, err := f.app.Sessions.Create(t.Context(), "control-victim")
	require.NoError(t, err)
	payload := json.RawMessage(`{"sessionID":"` + sess.ID + `"}`)
	for _, command := range []string{CmdCancelAgent, CmdInterruptAndSend, CmdShutdownServer} {
		reply, _ := exchange(t, conn, WSMessage{ID: "control-" + command, Type: command, Payload: payload})
		if reply.Type != EventError || reply.ID != "control-"+command || reply.Error != wsDeniedScope {
			t.Fatalf("%s reply = %+v", command, reply)
		}
	}
	if list, _ := exchange(t, conn, WSMessage{ID: "still-alive", Type: CmdListSessions}); list.Type != EventSessionsList {
		t.Fatalf("server stopped serving after a refused shutdown_server: %+v", list)
	}
}

// wsToolCoordinator runs one "tool call" per turn and reports the decision.
type wsToolCoordinator struct {
	*apiPermissionListenerCoordinator
}

func (c wsToolCoordinator) Run(_ context.Context, sessionID, _ string, _ ...message.Attachment) (*fantasy.AgentResult, error) {
	c.results <- wsToolGranted(c.app, sessionID)
	return nil, nil
}

func (wsToolCoordinator) BuildSystemPromptForSession(context.Context, string) (string, error) {
	return "", nil
}

// wsToolGranted asks for a tool call nobody answers: nil only if auto-approved.
func wsToolGranted(a *appPkg.App, sessionID string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	granted, err := a.Permissions.Request(ctx, permission.CreatePermissionRequest{
		SessionID: sessionID, ToolCallID: "ws-mode-" + sessionID, ToolName: "edit", Action: "write", Description: "write",
	})
	if err == nil && !granted {
		err = errors.New("tool permission denied")
	}
	return err
}

func newWSToolApp(t *testing.T) (*appPkg.App, chan error) {
	t.Helper()
	isolateAPIGlobals(t)
	app := newAttachmentsTestApp(t, t.TempDir(), t.TempDir())
	results := make(chan error, 8)
	app.AgentCoordinator = wsToolCoordinator{&apiPermissionListenerCoordinator{Coordinator: app.AgentCoordinator, app: app, results: results}}
	return app, results
}

// wsCreatedSession sends create_session or fork_session and returns the new id.
func wsCreatedSession(t *testing.T, a *appPkg.App, conn *websocket.Conn, msg WSMessage) string {
	t.Helper()
	known := map[string]bool{}
	before, err := a.Sessions.List(t.Context())
	require.NoError(t, err)
	for _, s := range before {
		known[s.ID] = true
	}
	sendCommand(t, conn, msg)
	// Each new session is announced twice (event relay and handler), so a
	// frame left over from the previous one may come first. awaitType fails the
	// test when no further frame arrives.
	for {
		awaitType(t, conn, EventSessionCreated)
		after, err := a.Sessions.List(t.Context())
		require.NoError(t, err)
		for _, s := range after {
			if !known[s.ID] {
				return s.ID
			}
		}
	}
}

// requireWSArmsAndRuns is the unchanged path: create, fork and send auto-approve.
func requireWSArmsAndRuns(t *testing.T, a *appPkg.App, results chan error, conn *websocket.Conn) {
	t.Helper()
	// The relayed session_created can arrive before the handler arms the new
	// session, so the first permission request may still be left waiting.
	armed := func(id, what string) {
		require.Eventually(t, func() bool { return wsToolGranted(a, id) == nil }, 15*time.Second, 10*time.Millisecond, what)
	}
	created := wsCreatedSession(t, a, conn, WSMessage{ID: "create", Type: CmdCreateSession})
	armed(created, "create_session must auto-approve")
	forked := wsCreatedSession(t, a, conn, WSMessage{ID: "fork", Type: CmdForkSession, Payload: json.RawMessage(`{"sessionID":"` + created + `"}`)})
	armed(forked, "fork_session must auto-approve")
	sess, err := a.Sessions.Create(t.Context(), "send target")
	require.NoError(t, err)
	sendCommand(t, conn, WSMessage{ID: "send", Type: CmdSendMessage, Payload: json.RawMessage(`{"sessionID":"` + sess.ID + `","content":"go"}`)})
	select {
	case got := <-results:
		require.NoError(t, got, "send_message must run auto-approved")
	case <-time.After(10 * time.Second):
		t.Fatal("send_message did not reach the agent")
	}
}

func serveWSModeConn(t *testing.T, app *appPkg.App, scopes []string, mode string) *websocket.Conn {
	t.Helper()
	store := config.GlobalAPITokenStore()
	token, _, err := store.CreateAPIToken("ws mode "+mode, scopes, mode, nil)
	require.NoError(t, err)
	policy := ListenerPolicy{
		Address: "127.0.0.1:0", Surfaces: []ListenerSurface{SurfaceREST, SurfaceWS}, AllowAdmin: true,
		Limits: ListenerLimits{MaxConnsPerToken: 10, RPS: 100000, Burst: 100000},
	}
	api, err := NewServeAPI(policy, app, store, nil)
	require.NoError(t, err)
	api.Configure(&policy)
	base := startPolicyServer(t, NewWithPolicy(app, policy, nil))
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		require.NoError(t, api.Stop(ctx))
	})
	f := &scopeFixture{endpoint: "ws" + strings.TrimPrefix(base, "http"), tokens: map[string]string{mode: token}}
	return f.dial(t, mode)
}

func TestServeWSRefusesAgentWorkWithoutAutoApprove(t *testing.T) {
	for _, mode := range []string{"ask", "readonly"} {
		t.Run(mode, func(t *testing.T) {
			app, results := newWSToolApp(t)
			// admin scope: only the permission mode can refuse.
			conn := serveWSModeConn(t, app, []string{"admin"}, mode)
			created := wsCreatedSession(t, app, conn, WSMessage{ID: "create", Type: CmdCreateSession})
			require.Error(t, wsToolGranted(app, created), "create_session armed auto-approval")
			forked := wsCreatedSession(t, app, conn, WSMessage{ID: "fork", Type: CmdForkSession, Payload: json.RawMessage(`{"sessionID":"` + created + `"}`)})
			require.Error(t, wsToolGranted(app, forked), "fork_session armed auto-approval")

			payload := json.RawMessage(`{"sessionID":"` + created + `","content":"go"}`)
			for _, command := range []string{
				"send_message", "interrupt_and_send", "inject_message", "rerun_message", "summarize_session",
				"initialize_project", "batch_add", "batch_answer", "batch_drain", "update_todos",
				"set_system_prompt", "update_message_content", "update_message_thinking", "update_message_part",
			} {
				reply, _ := exchange(t, conn, WSMessage{ID: command, Type: command, Payload: payload})
				require.Equal(t, EventError, reply.Type, command)
				require.Equal(t, "forbidden: token permission mode does not allow agent work over WebSocket", reply.Error, command)
			}
			require.Empty(t, results, "a refused command reached the agent")
			require.Error(t, wsToolGranted(app, created), "a refused command armed auto-approval")
		})
	}
}

func TestServeWSAutoTokenStillRunsAutoApproved(t *testing.T) {
	app, results := newWSToolApp(t)
	requireWSArmsAndRuns(t, app, results, serveWSModeConn(t, app, []string{"admin"}, "auto"))
}

// The built-in web UI has no principal.
func TestWebUIWSStillRunsAutoApproved(t *testing.T) {
	app, results := newWSToolApp(t)
	srv := New(app, "127.0.0.1:0", nil)
	srv.updateNotice = func(context.Context, *Hub) {}
	base := startPolicyServer(t, srv)
	conn, _, err := dialServeWS(t, "ws"+strings.TrimPrefix(base, "http"), srv.Token()) //nolint:bodyclose // gorilla upgrade responses carry no body
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	requireWSArmsAndRuns(t, app, results, conn)
}
