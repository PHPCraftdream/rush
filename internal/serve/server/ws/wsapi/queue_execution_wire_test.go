package wsapi_test

// Real app + public socket + fake provider happy path for the web queue
// (branch 5 of docs/plans/2026-12-26-web-server-queue-plan.md, plan §5.2
// "Positive" and §6): enqueue over a REAL WS gate, the pump's scan hook promotes the ready prefix (Phase P), the
// pump executes the durable row through the REAL coordinator, and the
// queuewire Phase E boundary (internal/app/queuewire/wire.go) inserts the
// deterministic joined user row at the owned pre-provider boundary, then
// settles execution_outcome independently of the pump ack. No fake
// executor: every step is the production path (queue admission gate ->
// dispatcher -> pump -> coordinator -> queuewire.Begin/BeginExecution ->
// provider -> queuewire.Settle/SettleExecution).
//
// The provider fake is the WS/HTTP integration harness's in-process SSE
// provider (internal/serve/server/server/api_batch_fixture_test.go): an
// httptest openaicompat server persisted in the workspace rush.json, so a
// config reload (token writes trigger one) cannot lose it. The socket
// plumbing (isolation, listener, token, dial, frame codec) is the
// queue_wire_test.go harness, reused directly.

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"charm.land/catwalk/pkg/catwalk"
	"charm.land/fantasy/providers/openaicompat"
	"github.com/PHPCraftdream/rush/internal/agent"
	"github.com/PHPCraftdream/rush/internal/agent/provider/cliprovider"
	appPkg "github.com/PHPCraftdream/rush/internal/app"
	"github.com/PHPCraftdream/rush/internal/config"
	server "github.com/PHPCraftdream/rush/internal/serve/server/server"
	wire "github.com/PHPCraftdream/rush/internal/serve/server/wire"
	"github.com/PHPCraftdream/rush/internal/session/run/queueplan"
	sessionhosts "github.com/PHPCraftdream/rush/internal/session/state/sessionhosts"
	"github.com/PHPCraftdream/rush/internal/store/db"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
)

// queueWireAttachment mirrors wsapi.queueWireAttachment (unexported in the
// package under test, invisible to this external test package); the JSON
// tags must stay byte-identical to the wire struct.
type queueWireAttachment struct {
	SHA256   string `json:"sha256,omitempty"`
	FileName string `json:"fileName"`
	MimeType string `json:"mimeType"`
	Data     []byte `json:"base64,omitempty"`
}

// queueExecSSEText is the batch harness's one-chunk SSE completion.
func queueExecSSEText(text string) string {
	return fmt.Sprintf("data: %s\n\ndata: %s\n\ndata: [DONE]\n\n",
		fmt.Sprintf(`{"id":"b","object":"chat.completion.chunk","created":1,"model":"probe","choices":[{"index":0,"delta":{"role":"assistant","content":%q},"finish_reason":null}]}`, text),
		`{"id":"b","object":"chat.completion.chunk","created":1,"model":"probe","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":11,"completion_tokens":3,"total_tokens":14}}`)
}

// queueExecBodyLog records non-title provider request bodies so tests can
// pin exactly what the provider saw (joined prompt, legacy attachment
// suffix, materialized path).
type queueExecBodyLog struct {
	mu     sync.Mutex
	bodies []string
}

func (l *queueExecBodyLog) add(body string) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.bodies = append(l.bodies, body)
}

func (l *queueExecBodyLog) containing(substr string) []string {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []string
	for _, b := range l.bodies {
		if strings.Contains(b, substr) {
			out = append(out, b)
		}
	}
	return out
}

// queueExecProvider serves every request as one text completion. Title
// generation (internal/agent/runtime/exec/titlegen/generate.go) fires its
// own request for a session's first message; it carries the fixed title
// prompt, so turnCalls counts only REAL turn traffic and the tests can
// assert "the provider served exactly one execution" independently of the
// async title call.
func queueExecProvider(calls *atomic.Int32, bodies *queueExecBodyLog) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if !strings.Contains(string(body), "Generate a concise title") {
			calls.Add(1)
			bodies.add(string(body))
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, queueExecSSEText("queued reply"))
	}
}

// queueExecFailingProvider fails every request with a plain 500 — the
// transient-provider shape of plan §6's matrix row. The web execution's
// no-repeat gate (coordinator_run.go, plan §2.2) means there is no
// resend, so one request is one failed attempt, settled failed by
// queuewire.Settle.
func queueExecFailingProvider(calls *atomic.Int32) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if !strings.Contains(string(body), "Generate a concise title") {
			calls.Add(1)
		}
		http.Error(w, "boom", http.StatusInternalServerError)
	}
}

// newQueueExecutionWireFixture is newQueueWireFixture with the batch
// harness's provider fake: the app's models point at an httptest
// openaicompat server persisted in the workspace rush.json. Returns the
// standard wire fixture (same fields the frame helpers take) and the
// non-title provider call counter.
func newQueueExecutionWireFixture(t *testing.T, provider func(calls *atomic.Int32) http.HandlerFunc) (*queueWireFixture, *atomic.Int32) {
	t.Helper()
	isolate := t.TempDir()
	t.Setenv("XDG_DATA_HOME", isolate)
	t.Setenv("RUSH_GLOBAL_DATA", isolate)
	configDir := filepath.Join(isolate, "config")
	require.NoError(t, os.MkdirAll(configDir, 0o755))
	t.Setenv("XDG_CONFIG_HOME", configDir)
	t.Setenv("RUSH_GLOBAL_CONFIG", configDir)
	t.Setenv("RUSH_GLOBAL_DIR", t.TempDir())
	t.Setenv("RUSH_HEARTBEAT_DIR", "")
	t.Setenv("RUSH_PROVIDER_CACHE_ONLY", "1")
	t.Setenv("RUSH_SKILLS_DIR", filepath.Join(isolate, "skills"))
	// No ambient local-cli provider: the app must be configured by the
	// in-process provider below alone (batch-harness precedent).
	origAvailable := cliprovider.AvailableFunc
	cliprovider.AvailableFunc = func() []cliprovider.CLISpec { return nil }
	t.Cleanup(func() { cliprovider.AvailableFunc = origAvailable })

	dataDir := t.TempDir()
	var calls atomic.Int32
	provSrv := httptest.NewServer(provider(&calls))
	t.Cleanup(provSrv.Close)
	workspaceCfg, err := json.Marshal(map[string]any{
		"models": map[string]any{
			"smart": map[string]any{"provider": "openaicompat", "model": "probe"},
			"fast":  map[string]any{"provider": "openaicompat", "model": "probe"},
		},
		"providers": map[string]any{"openaicompat": map[string]any{
			"type": openaicompat.Name, "base_url": provSrv.URL, "api_key": "probe",
			"models": []catwalk.Model{{ID: "probe", Name: "probe", ContextWindow: 200000, DefaultMaxTokens: 1000}},
		}},
	})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dataDir, "rush.json"), workspaceCfg, 0o600))

	cfg, err := config.Init(dataDir, dataDir, false)
	require.NoError(t, err)
	require.Contains(t, cfg.Config().Providers.Copy(), "openaicompat")
	cfg.SetupAgents()
	resolvedDataDir := cfg.Config().Options.DataDirectory
	require.NoError(t, os.MkdirAll(resolvedDataDir, 0o700))
	conn, err := db.Connect(t.Context(), resolvedDataDir)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.ReleaseAll(resolvedDataDir) })
	t.Cleanup(func() { sessionhosts.ReleaseRetainedHostLocksForTest() })
	app, err := appPkg.New(t.Context(), conn, cfg)
	require.NoError(t, err)
	require.True(t, app.QueueWired(), "the queuewire execution wiring must exist on a configured app with a data dir")
	t.Cleanup(app.Shutdown)
	original := app.AgentCoordinator
	t.Cleanup(func() {
		if original != nil {
			original.CancelAll()
			if ctrl, ok := original.(agent.WakeScheduleController); ok {
				ctrl.StopWakeScheduler()
			}
		}
	})

	sess, err := app.Sessions.Create(t.Context(), "queue execution wire")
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
	case err = <-errCh:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("server did not become ready")
	}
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
	}, &calls
}

// drainFrames reads until the connection closes, so heartbeats and queue
// broadcasts never block the server while the test polls the durable
// state. Best-effort: every error (including the cleanup-time close) ends
// it, without any t.* calls that could fire after the test completed.
func drainFrames(conn *websocket.Conn) {
	_ = conn.SetReadDeadline(time.Now().Add(30 * time.Second))
	for {
		if _, _, err := conn.ReadMessage(); err != nil {
			return
		}
	}
}

// negotiateAndEnqueue drives the shared wire sequence: v1 probe (mutating
// frames require the negotiation), then one enqueue whose plan-3.1 receipt
// must come back accepted. Starts the background frame drainer on the way
// out so later server broadcasts never block while tests poll the DB.
func negotiateAndEnqueue(t *testing.T, f *queueWireFixture, conn *websocket.Conn, opID, content string, attachments ...queueWireAttachment) {
	t.Helper()
	sendFrame(t, conn, "p1", wire.CmdQueueSnapshot, map[string]any{"sessionID": f.sessionID, "queueProtocol": 1})
	var st queueStatePayload
	payloadOf(t, waitFor(t, conn, "p1", wire.EventQueueState), &st)
	require.True(t, st.Capabilities.CapNormal)
	enqueuePayload := map[string]any{"sessionID": f.sessionID, "clientOpId": opID, "content": content}
	if len(attachments) > 0 {
		enqueuePayload["attachments"] = attachments
	}
	sendFrame(t, conn, "e1", wire.CmdQueueEnqueue, enqueuePayload)
	var r queueReceiptPayload
	payloadOf(t, waitFor(t, conn, "e1", wire.EventQueueReceipt), &r)
	require.Equal(t, "accepted", r.Outcome)
	go drainFrames(conn)
}

// waitQueueExecutionSettled polls the durable state until the promoted
// execution has settled in web_queue_items with state = execution_outcome
// (queuewire.Settle -> executor.SettleExecution, plan §2.2: independent of
// the pump ack), exactly one user
// transcript row exists with the DETERMINISTIC id queueplan.
// WebUserMessageID(executionID) (plan §1.3: user_message_id =
// hash(execution_id), inserted by BeginExecution's ProvidedID). wantState
// is the settled item state: "done" (which additionally requires the
// pump row to be acked away) or "failed".
func waitQueueExecutionSettled(t *testing.T, f *queueWireFixture, content, wantState string) string {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	var pumpRows, userRows, settled int
	var execID string
	for {
		require.NoError(t, f.app.DB().QueryRowContext(t.Context(),
			`SELECT COUNT(*) FROM session_run_queue WHERE session_id = ?`, f.sessionID).Scan(&pumpRows))
		require.NoError(t, f.app.DB().QueryRowContext(t.Context(),
			`SELECT COUNT(*) FROM messages WHERE session_id = ? AND role = 'user'`, f.sessionID).Scan(&userRows))
		require.NoError(t, f.app.DB().QueryRowContext(t.Context(),
			`SELECT COUNT(*) FROM web_queue_items WHERE session_id = ? AND state = ? AND execution_outcome = ?`,
			f.sessionID, wantState, wantState).Scan(&settled))
		if (wantState == "done" || pumpRows == 0) && userRows == 1 && settled == 1 {
			require.NoError(t, f.app.DB().QueryRowContext(t.Context(),
				`SELECT execution_id FROM web_queue_items WHERE session_id = ? AND state = ?`,
				f.sessionID, wantState).Scan(&execID))
			require.NotEmpty(t, execID)
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("execution did not settle %s: pumpRows=%d userRows=%d settled=%d", wantState, pumpRows, userRows, settled)
		}
		time.Sleep(100 * time.Millisecond)
	}
	var rowID, parts string
	require.NoError(t, f.app.DB().QueryRowContext(t.Context(),
		`SELECT id, parts FROM messages WHERE session_id = ? AND role = 'user'`, f.sessionID).Scan(&rowID, &parts))
	require.Contains(t, parts, content, "the single user transcript row must carry the enqueued content")
	require.Equal(t, queueplan.WebUserMessageID(execID), rowID,
		"the user row id must be the deterministic hash of the execution id (plan §1.3)")
	return execID
}

// TestQueueWireExecutionHappyPathEndToEnd: negotiate v1, enqueue over the
// public socket with the env opt-in, and the REAL pump + REAL coordinator
// + queuewire Phase E boundary execute the promoted aggregate exactly
// once — zero pump rows left, one execution identity settled
// done/done, one deterministic transcript row, one provider turn.
// MUTATION (do not run): in internal/app/queuewire/wire.go Wire change the
// pump config field `ScanHook: w.ScanHook` to `ScanHook: nil` (compiles) —
// nothing ever promotes the admitted item, waitQueueExecutionSettled hits
// its deadline with pumpRows=0 userRows=0 settled=0, and this test fails.
func TestQueueWireExecutionHappyPathEndToEnd(t *testing.T) {
	var bodies queueExecBodyLog
	f, calls := newQueueExecutionWireFixture(t, func(calls *atomic.Int32) http.HandlerFunc {
		return queueExecProvider(calls, &bodies)
	})
	tok := f.token(t, "exec", []string{"read", "run", "admin"}, "auto", config.APITokenBinding{})
	conn := dialQueueWire(t, f, tok)

	negotiateAndEnqueue(t, f, conn, "op-exec-1", "queued hello",
		queueWireAttachment{FileName: "probe.png", MimeType: "image/png", Data: queueKillPNG})
	waitQueueExecutionSettled(t, f, "queued hello", "done")
	require.Equal(t, int32(1), calls.Load(), "the provider must serve exactly one turn for the promoted aggregate")

	// Explicit pump-count-zero pin (plan §2.2: the acked-away durable row
	// is gone; the settled outcome stands on its own).
	var pumpRows int
	require.NoError(t, f.app.DB().QueryRowContext(t.Context(),
		`SELECT COUNT(*) FROM session_run_queue WHERE session_id = ?`, f.sessionID).Scan(&pumpRows))
	require.Equal(t, 0, pumpRows, "the acked execution must leave zero pump rows")

	// The provider request carries the actual provider-bound attachment
	// BYTES as the legacy data URI (BinaryContent.String, OpenAI shape),
	// plus the legacy materialized-path suffix; the materialized file
	// carries the exact staged bytes; the transcript row holds a binary
	// part with the same bytes (parts.go partWrapper type "binary").
	pngB64 := base64.StdEncoding.EncodeToString(queueKillPNG)
	pngURI := "data:image/png;base64," + pngB64
	attBodies := bodies.containing(pngURI)
	require.Len(t, attBodies, 1, "the provider request must carry the attachment bytes as the legacy data URI")
	sufBodies := bodies.containing("[Attached file: ")
	require.Len(t, sufBodies, 1, "the provider request must carry exactly one legacy attachment suffix")
	start := strings.Index(sufBodies[0], "[Attached file: ") + len("[Attached file: ")
	end := strings.Index(sufBodies[0][start:], "]") + start
	attPath := strings.ReplaceAll(sufBodies[0][start:end], `\\`, `\`) // JSON-escaped separators
	require.Contains(t, filepath.Base(attPath), "wq_", "the materialized path must be the deterministic server-authored name")
	written, err := os.ReadFile(attPath)
	require.NoError(t, err, "the materialized attachment file must exist at the path the provider saw")
	require.Equal(t, queueKillPNG, written, "the materialized file bytes must equal the staged bytes")
	var parts string
	require.NoError(t, f.app.DB().QueryRowContext(t.Context(),
		`SELECT parts FROM messages WHERE session_id = ? AND role = 'user'`, f.sessionID).Scan(&parts))
	require.Contains(t, parts, `"type":"binary"`, "the transcript row must carry a binary attachment part")
	require.Contains(t, parts, `"MIMEType":"image/png"`)
	require.Contains(t, parts, pngB64, "the transcript binary part must carry the exact staged bytes")

	// Exactly one execution identity was ever created: one item, promoted
	// once, settled once — never re-frozen or re-executed.
	var items, execIDs int64
	require.NoError(t, f.app.DB().QueryRowContext(t.Context(),
		`SELECT COUNT(*), COUNT(DISTINCT execution_id) FROM web_queue_items WHERE session_id = ?`, f.sessionID).Scan(&items, &execIDs))
	require.Equal(t, int64(1), items)
	require.Equal(t, int64(1), execIDs, "a second promotion must never re-execute the accepted item")
}

// TestQueueWireExecutionSingleTranscriptRow pins the §1.3 guarantee on the
// real path: one execution produces exactly one joined user row carrying
// the deterministic per-execution id, and one assistant answer, no matter
// how many times the pump's scan hook runs while the row is in flight.
// MUTATION (do not run): in internal/session/run/queueplan/execution.go
// BeginExecution change `id := WebUserMessageID(executionID)` to
// `id := "wqm-adhoc-" + executionID` (compiles) — the transcript row is
// still created but its id is no longer the deterministic hash, so
// waitQueueExecutionSettled's WebUserMessageID equality fails this test.
func TestQueueWireExecutionSingleTranscriptRow(t *testing.T) {
	var bodies queueExecBodyLog
	f, calls := newQueueExecutionWireFixture(t, func(calls *atomic.Int32) http.HandlerFunc {
		return queueExecProvider(calls, &bodies)
	})
	tok := f.token(t, "exec2", []string{"read", "run", "admin"}, "auto", config.APITokenBinding{})
	conn := dialQueueWire(t, f, tok)

	negotiateAndEnqueue(t, f, conn, "op-exec-2", "single row please")
	waitQueueExecutionSettled(t, f, "single row please", "done")
	var userRows, assistantRows int
	require.NoError(t, f.app.DB().QueryRowContext(t.Context(),
		`SELECT COUNT(*) FROM messages WHERE session_id = ? AND role = 'user'`, f.sessionID).Scan(&userRows))
	require.NoError(t, f.app.DB().QueryRowContext(t.Context(),
		`SELECT COUNT(*) FROM messages WHERE session_id = ? AND role = 'assistant'`, f.sessionID).Scan(&assistantRows))
	require.Equal(t, 1, userRows, "one execution, one joined user row (§1.3)")
	require.Equal(t, 1, assistantRows, "one execution, one assistant answer")
	require.Equal(t, int32(1), calls.Load(), "no second provider turn may run for the same execution")
}

// TestQueueWireExecutionTransientFailureSettlesFailedOnce is the §6
// "transient provider error, web execution" row on the same harness: the
// provider fails every turn request with a plain 5xx, the no-repeat gate
// leaves the budget at zero (one attempt), and queuewire.Settle persists
// state = execution_outcome = 'failed' exactly once — never uncertain
// (the context was not canceled), never a rerun. Settling runs before the
// wait even starts observing, so the happy-path tests above are not
// delayed by this one.
// MUTATION (do not run): in internal/app/queuewire/wire.go Settle change
// the plain-error branch `outcome, lastErr = "failed", err.Error()` to
// `outcome, lastErr = "uncertain", err.Error()` (compiles) — the failed
// attempt then settles uncertain, waitQueueExecutionSettled's
// state='failed' AND execution_outcome='failed' count stays 0, and this
// test fails.
func TestQueueWireExecutionTransientFailureSettlesFailedOnce(t *testing.T) {
	f, calls := newQueueExecutionWireFixture(t, queueExecFailingProvider)
	tok := f.token(t, "exec3", []string{"read", "run", "admin"}, "auto", config.APITokenBinding{})
	conn := dialQueueWire(t, f, tok)

	negotiateAndEnqueue(t, f, conn, "op-exec-3", "transient please")
	waitQueueExecutionSettled(t, f, "transient please", "failed")
	require.Equal(t, int32(1), calls.Load(), "the no-repeat gate must keep the failed attempt at exactly one provider call")
}

// TestQueueWireExecutionBusyProviderCountOnce is the busy-provider count
// pin: the provider answers BUSY (503) twice and only then succeeds; a
// marked web execution issues exactly ONE request (branch 5 §2.2 no-repeat
// zero-retry budget), consumes none of the later successes, and settles
// failed exactly once — the count never climbs and the success is never
// consumed as a retry.
// MUTATION (do not run): in internal/agent/agent_turn_stream.go change
// `maxRetries = 0` to `maxRetries = agentcall.ProviderMaxRetries`
// (compiles) — the retryable 503s get retried, the provider count climbs
// past one and the success attempt flips the settle to done, failing both
// assertions.
func TestQueueWireExecutionBusyProviderCountOnce(t *testing.T) {
	var busy atomic.Int32
	f, calls := newQueueExecutionWireFixture(t, func(calls *atomic.Int32) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			if strings.Contains(string(body), "Generate a concise title") {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, queueExecSSEText("title"))
				return
			}
			calls.Add(1)
			if busy.Add(1) <= 2 {
				http.Error(w, "busy", http.StatusServiceUnavailable)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, queueExecSSEText("queued reply"))
		}
	})
	tok := f.token(t, "exec4", []string{"read", "run", "admin"}, "auto", config.APITokenBinding{})
	conn := dialQueueWire(t, f, tok)

	negotiateAndEnqueue(t, f, conn, "op-exec-4", "busy please")
	waitQueueExecutionSettled(t, f, "busy please", "failed")
	require.Equal(t, int32(1), calls.Load(), "a marked web execution must spend its zero-retry budget on the busy provider: one request, the success never consumed")
}

// TestQueueWireLegacyBusyMailboxHoldsWebQueueCount: a LEGACY turn's fake
// provider request is held open (its owned session mailbox busy) while a
// web queue op is enqueued over a SEPARATE real socket and promoted (kick
// forced pump scan). While the legacy request is held, the pump's mailbox
// ownership check queues the promoted web row instead of executing it —
// no second provider request may fire. On release the legacy turn
// completes, the mailbox frees, and exactly one web request runs to done.
// Socket/channel order: legacy send -> legacyHit (request held) -> socket
// B negotiate -> enqueue -> kick -> held-window assertions -> close
// legacyRelease -> web settle polls.
// MUTATION (do not run): in internal/app/queuewire/wire.go Adapter.Run
// change `if result == nil && err == nil {` to
// `if false && result == nil && err == nil {` (compiles) — a promoted web
// row queued into a busy mailbox (result nil, no error) gets ACKed
// unexecuted instead of requeued, so the web request never fires and the
// webSeen assertion below fails.
func TestQueueWireLegacyBusyMailboxHoldsWebQueueCount(t *testing.T) {
	var legacySeen, webSeen atomic.Int32
	legacyHit := make(chan struct{})
	var legacyHitOnce sync.Once
	legacyRelease := make(chan struct{})
	f, calls := newQueueExecutionWireFixture(t, func(calls *atomic.Int32) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			if strings.Contains(string(body), "Generate a concise title") {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, queueExecSSEText("title"))
				return
			}
			calls.Add(1)
			// The web turn's history carries the legacy prompt: match it first.
			switch {
			case strings.Contains(string(body), "web after legacy"):
				webSeen.Add(1)
			case strings.Contains(string(body), "legacy hold please"):
				legacySeen.Add(1)
				legacyHitOnce.Do(func() { close(legacyHit) })
				<-legacyRelease // cross-request gate: the legacy turn hangs here
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, queueExecSSEText("queued reply"))
		}
	})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(legacyRelease) }) }
	t.Cleanup(release) // LIFO: a failed test must not leave the provider held.
	tok := f.token(t, "exec5", []string{"read", "run", "admin"}, "auto", config.APITokenBinding{})
	legacyConn := dialQueueWire(t, f, tok)
	webConn := dialQueueWire(t, f, tok)

	// Socket A: the legacy turn. Its provider request hangs in the gate
	// above; drain frames so server broadcasts never block.
	sendFrame(t, legacyConn, "s1", wire.CmdSendMessage, map[string]any{"sessionID": f.sessionID, "content": "legacy hold please"})
	go drainFrames(legacyConn)
	select {
	case <-legacyHit:
	case <-time.After(30 * time.Second):
		t.Fatal("the legacy turn never reached the provider")
	}

	// Socket B: negotiate + enqueue the web op while the legacy mailbox is
	// busy, then force the pump scan so promotion happens under the hold.
	negotiateAndEnqueue(t, f, webConn, "op-exec-5", "web after legacy")
	f.app.QueueKick()

	// Wait for the promotion (item leaves pending), then the held window:
	// only the legacy request may have reached the provider.
	promotedDeadline := time.Now().Add(30 * time.Second)
	for {
		var pending int
		require.NoError(t, f.app.DB().QueryRowContext(t.Context(),
			`SELECT COUNT(*) FROM web_queue_items WHERE session_id = ? AND state = 'pending'`, f.sessionID).Scan(&pending))
		if pending == 0 {
			break
		}
		if time.Now().After(promotedDeadline) {
			t.Fatal("the web op was never promoted while the legacy mailbox was held")
		}
		time.Sleep(50 * time.Millisecond)
	}
	heldDeadline := time.Now().Add(3 * time.Second)
	for {
		require.Equal(t, int32(0), webSeen.Load(), "no web provider request may fire while the legacy turn holds the mailbox")
		require.Equal(t, int32(1), calls.Load(), "only the held legacy request may be in flight")
		if time.Now().After(heldDeadline) {
			break
		}
		time.Sleep(300 * time.Millisecond)
	}

	// Release: the legacy turn completes, the mailbox frees, and the web
	// execution runs exactly once to done.
	release()
	settleDeadline := time.Now().Add(45 * time.Second)
	for {
		var settled int
		require.NoError(t, f.app.DB().QueryRowContext(t.Context(),
			`SELECT COUNT(*) FROM web_queue_items WHERE session_id = ? AND state = 'done' AND execution_outcome = 'done'`,
			f.sessionID).Scan(&settled))
		if settled == 1 {
			break
		}
		if time.Now().After(settleDeadline) {
			t.Fatalf("web execution did not settle done: legacySeen=%d webSeen=%d calls=%d",
				legacySeen.Load(), webSeen.Load(), calls.Load())
		}
		time.Sleep(200 * time.Millisecond)
	}
	require.Equal(t, int32(1), legacySeen.Load())
	require.Equal(t, int32(1), webSeen.Load(), "exactly one web request after the mailbox freed")
	require.Equal(t, int32(2), calls.Load(), "one legacy request plus one web request, nothing else")
}

// queueActiveStatePayload is the interrupt tests' authorized queue_state
// mirror (plan 2.3a): branch 6 serves the opaque activeTarget token only
// inside an authorized snapshot.
type queueActiveStatePayload struct {
	SessionID     string `json:"sessionID"`
	QueueProtocol int    `json:"queueProtocol"`
	Capabilities  struct {
		CapNormal bool `json:"capNormal"`
		CapActive bool `json:"capActive"`
	} `json:"capabilities"`
	ActiveTarget string `json:"activeTarget"`
}

// TestQueueWireInterruptEndToEnd is branch 6 (plan §5.3, §2.3a/2.3b) on the
// public-socket fake-provider harness: a LEGACY turn holds the mailbox (its
// provider request parked on a deterministic gate), the test negotiates v1
// on a second real socket, reads the authorized queue_state's activeTarget
// (the RAM-only full token is never serialized), and sends a DRAFT-ONLY
// queue_send{mode: interrupt, targetToken} — no enqueue, no pending race.
// The receipt settles DISPATCHED exactly when the exact-token cancel of the
// held turn is confirmed; cancellation is proven BEFORE the gate release
// via the parked request's context Done, then the gate is released, the
// mailbox frees, the newest prompt runs, and the durable draft item settles
// done — counted only afterwards, exactly once. The gate release runs via
// t.Cleanup registered after the fixture's server-Close registrations, so
// LIFO unblocks the fake before the server stops.
// MUTATION (do not run): in internal/serve/server/ws/wsapi/queue.go
// handleQueueSnapshot change `payload.ActiveTarget, _ = bridge.ActiveTarget(p.SessionID)`
// to `payload.ActiveTarget, _ = bridge.ActiveTarget("")` (compiles) —
// no token is ever served, the interrupt is refused instead of settling
// dispatched, and this test fails.
func TestQueueWireInterruptEndToEnd(t *testing.T) {
	var legacySeen, newestSeen atomic.Int32
	legacyHit := make(chan struct{})
	legacyCanceled := make(chan struct{})
	var legacyHitOnce sync.Once
	legacyRelease := make(chan struct{})
	f, calls := newQueueExecutionWireFixture(t, func(calls *atomic.Int32) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body) // read the body fully before parking
			if strings.Contains(string(body), "Generate a concise title") {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, queueExecSSEText("title"))
				return
			}
			calls.Add(1)
			// The newest turn's history carries the legacy prompt: match the
			// newest prompt FIRST (the legacy body predates it).
			switch {
			case strings.Contains(string(body), "newest interrupt prompt"):
				newestSeen.Add(1)
			case strings.Contains(string(body), "held interrupt target"):
				legacySeen.Add(1)
				legacyHitOnce.Do(func() { close(legacyHit) })
				// The exact-token cancel must surface here as request-context
				// cancellation before the gate is ever released.
				go func() {
					<-r.Context().Done()
					close(legacyCanceled)
				}()
				<-legacyRelease
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, queueExecSSEText("queued reply"))
		}
	})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(legacyRelease) }) }
	t.Cleanup(release) // LIFO, registered after the fixture's server-Close cleanups.
	tok := f.token(t, "intr", []string{"read", "run", "admin"}, "auto", config.APITokenBinding{})
	legacyConn := dialQueueWire(t, f, tok)
	webConn := dialQueueWire(t, f, tok)

	// Socket A: the legacy turn parks its provider request in the gate.
	sendFrame(t, legacyConn, "s1", wire.CmdSendMessage, map[string]any{"sessionID": f.sessionID, "content": "held interrupt target"})
	go drainFrames(legacyConn)
	select {
	case <-legacyHit:
	case <-time.After(30 * time.Second):
		t.Fatal("the legacy turn never reached the provider")
	}

	// Socket B: negotiate v1 and read the authorized snapshot's activeTarget.
	sendFrame(t, webConn, "p1", wire.CmdQueueSnapshot, map[string]any{"sessionID": f.sessionID, "queueProtocol": 1})
	var st queueActiveStatePayload
	payloadOf(t, waitFor(t, webConn, "p1", wire.EventQueueState), &st)
	require.True(t, st.Capabilities.CapNormal)
	require.True(t, st.Capabilities.CapActive, "branch 6 advertises capActive")
	require.NotEmpty(t, st.ActiveTarget, "an authorized queue_state must serve the activeTarget token")

	// DRAFT-ONLY interrupt: the draft is the newest prompt; no itemRefs, no
	// pending item to race.
	sendFrame(t, webConn, "send1", wire.CmdQueueSend, map[string]any{
		"sessionID": f.sessionID, "clientOpId": "op-intr-2", "mode": "interrupt",
		"targetToken": st.ActiveTarget,
		"draft":       map[string]any{"content": "newest interrupt prompt"},
	})
	var r queueReceiptPayload
	payloadOf(t, waitFor(t, webConn, "send1", wire.EventQueueReceipt), &r)
	require.Equal(t, "dispatched", r.Outcome, "the confirmed interrupt settles its receipt dispatched")
	go drainFrames(webConn)

	// Prove the held turn was cancelled BEFORE releasing the fake: the
	// exact-token cancel must reach the parked request's context.
	select {
	case <-legacyCanceled:
	case <-time.After(30 * time.Second):
		t.Fatal("the interrupt never cancelled the held legacy request")
	}

	// Release: the mailbox frees, the newest prompt runs, the durable draft
	// item settles done.
	release()
	settleDeadline := time.Now().Add(45 * time.Second)
	for {
		var done int
		require.NoError(t, f.app.DB().QueryRowContext(t.Context(),
			`SELECT COUNT(*) FROM web_queue_items WHERE session_id = ? AND state = 'done' AND execution_outcome = 'done' AND payload_json LIKE '%newest interrupt prompt%'`,
			f.sessionID).Scan(&done))
		if done >= 1 && newestSeen.Load() >= 1 {
			break
		}
		if time.Now().After(settleDeadline) {
			t.Fatalf("interrupt draft did not settle: done=%d legacySeen=%d newestSeen=%d calls=%d",
				done, legacySeen.Load(), newestSeen.Load(), calls.Load())
		}
		time.Sleep(200 * time.Millisecond)
	}
	require.Equal(t, int32(1), legacySeen.Load())
	require.Equal(t, int32(1), newestSeen.Load(), "exactly one execution of the newest prompt — never a duplicate Replacement")
	require.Equal(t, int32(2), calls.Load(), "one held legacy request plus one newest-prompt request, nothing else")
}

// TestQueueWireStaleTokenInterruptSparesNewerGeneration is the plan-2.3a/2.3b
// stale routing end to end over the public WS: an idle mailbox serves no
// token, a held first generation serves its token, release returns the
// session to a REAL idle (token gone), a held second generation serves a
// different token — and an interrupt presenting the PREVIOUS generation's
// once-valid token routes handler → store intent → bridge exact CAS →
// expired{generation_gone}: no pending/runnable work, the intent row
// canceled with that reason, the newer token still served, the held newer
// turn never cancelled. Stale is proven by generation advance only — no
// classifier, no direct store Expire call.
// MUTATION (do not run): in internal/serve/server/ws/wsapi/queue.go
// queueSendInterrupt change `if outcome == queuewire.InterruptConfirmed {`
// to `if true {` (compiles) — the stale token settles dispatched instead of
// expired{generation_gone} and this test fails.
func TestQueueWireStaleTokenInterruptSparesNewerGeneration(t *testing.T) {
	var seen atomic.Int32
	hitA, hitB := make(chan struct{}), make(chan struct{})
	doneB := make(chan struct{})
	var doneBOnce sync.Once
	var bCanceled atomic.Bool
	var hitAOnce, hitBOnce sync.Once
	gateA, gateB := make(chan struct{}), make(chan struct{})
	f, calls := newQueueExecutionWireFixture(t, func(calls *atomic.Int32) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			if strings.Contains(string(body), "Generate a concise title") {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, queueExecSSEText("title"))
				return
			}
			calls.Add(1)
			switch {
			case strings.Contains(string(body), "second stale target"):
				seen.Add(1)
				hitBOnce.Do(func() { close(hitB) })
				<-gateB
				bCanceled.Store(r.Context().Err() != nil)
			case strings.Contains(string(body), "first stale target"):
				seen.Add(1)
				hitAOnce.Do(func() { close(hitA) })
				<-gateA
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, queueExecSSEText("queued reply"))
			if strings.Contains(string(body), "second stale target") {
				doneBOnce.Do(func() { close(doneB) })
			}
		}
	})
	var onceA, onceB sync.Once
	releaseA := func() { onceA.Do(func() { close(gateA) }) }
	releaseB := func() { onceB.Do(func() { close(gateB) }) }
	// LIFO: both run before the fixture's server-Close cleanups.
	t.Cleanup(releaseA)
	t.Cleanup(releaseB)
	tok := f.token(t, "stale", []string{"read", "run", "admin"}, "auto", config.APITokenBinding{})
	conn := dialQueueWire(t, f, tok)
	// The legacy sends go over their own socket: one reader per connection.
	legacy := dialQueueWire(t, f, tok)

	// REAL idle: the negotiated snapshot of an idle mailbox serves no token.
	sendFrame(t, conn, "p1", wire.CmdQueueSnapshot, map[string]any{"sessionID": f.sessionID, "queueProtocol": 1})
	var idle queueActiveStatePayload
	payloadOf(t, waitFor(t, conn, "p1", wire.EventQueueState), &idle)
	require.True(t, idle.Capabilities.CapActive)
	require.Empty(t, idle.ActiveTarget, "an idle mailbox must serve no token")

	// Generation one: a legacy turn parks on gateA; the snapshot serves its token.
	sendFrame(t, legacy, "sA", wire.CmdSendMessage, map[string]any{"sessionID": f.sessionID, "content": "first stale target"})
	go drainFrames(legacy)
	select {
	case <-hitA:
	case <-time.After(30 * time.Second):
		t.Fatal("the first generation never reached the provider")
	}
	sendFrame(t, conn, "snapA", wire.CmdQueueSnapshot, map[string]any{"sessionID": f.sessionID})
	var stA queueActiveStatePayload
	payloadOf(t, waitFor(t, conn, "snapA", wire.EventQueueState), &stA)
	require.NotEmpty(t, stA.ActiveTarget)
	tokA := stA.ActiveTarget

	// Release generation one and wait for a REAL idle: the poll reads the
	// wire state, no sleeps-driven assertions.
	releaseA()
	idleDeadline := time.Now().Add(30 * time.Second)
	for {
		sendFrame(t, conn, "snapIdle", wire.CmdQueueSnapshot, map[string]any{"sessionID": f.sessionID})
		var stI queueActiveStatePayload
		payloadOf(t, waitFor(t, conn, "snapIdle", wire.EventQueueState), &stI)
		if stI.ActiveTarget == "" {
			break
		}
		if time.Now().After(idleDeadline) {
			t.Fatal("the mailbox never returned to idle after generation one")
		}
		time.Sleep(100 * time.Millisecond)
	}

	// An interrupt on the REAL idle session is expired, never an enqueue.
	sendFrame(t, conn, "sendIdle", wire.CmdQueueSend, map[string]any{
		"sessionID": f.sessionID, "clientOpId": "op-intr-idle", "mode": "interrupt",
		"targetToken": tokA,
		"draft":       map[string]any{"content": "idle interrupt draft"},
	})
	var idleReceipt queueReceiptPayload
	payloadOf(t, waitFor(t, conn, "sendIdle", wire.EventQueueReceipt), &idleReceipt)
	require.Equal(t, "expired", idleReceipt.Outcome)

	// Generation two: another legacy turn parks on gateB and serves a
	// different token — the stale proof is the previous one.
	sendFrame(t, legacy, "sB", wire.CmdSendMessage, map[string]any{"sessionID": f.sessionID, "content": "second stale target"})
	select {
	case <-hitB:
	case <-time.After(30 * time.Second):
		t.Fatal("the second generation never reached the provider")
	}
	sendFrame(t, conn, "snapB", wire.CmdQueueSnapshot, map[string]any{"sessionID": f.sessionID})
	var stB queueActiveStatePayload
	payloadOf(t, waitFor(t, conn, "snapB", wire.EventQueueState), &stB)
	require.NotEmpty(t, stB.ActiveTarget)
	require.NotEqual(t, tokA, stB.ActiveTarget, "the newer generation must rotate the token")

	// Interrupt with the PREVIOUS generation's token: the exact CAS is
	// deterministically stale BEFORE any signal.
	sendFrame(t, conn, "sendStale", wire.CmdQueueSend, map[string]any{
		"sessionID": f.sessionID, "clientOpId": "op-intr-stale", "mode": "interrupt",
		"targetToken": tokA,
		"draft":       map[string]any{"content": "stale interrupt draft"},
	})
	var r queueReceiptPayload
	payloadOf(t, waitFor(t, conn, "sendStale", wire.EventQueueReceipt), &r)
	require.Equal(t, "expired", r.Outcome)
	require.Equal(t, "generation_gone", r.Error)
	var runnable, canceled int
	require.NoError(t, f.app.DB().QueryRowContext(t.Context(),
		`SELECT COUNT(*) FROM web_queue_items WHERE session_id = ? AND state IN ('pending','leased')`,
		f.sessionID).Scan(&runnable))
	require.NoError(t, f.app.DB().QueryRowContext(t.Context(),
		`SELECT COUNT(*) FROM web_queue_items WHERE session_id = ? AND state = 'canceled' AND last_error = 'generation_gone'`,
		f.sessionID).Scan(&canceled))
	require.Equal(t, 0, runnable, "a stale interrupt must leave no pending or leased work")
	require.Equal(t, 2, canceled, "the idle and the stale intents are canceled with generation_gone")
	sendFrame(t, conn, "snapB2", wire.CmdQueueSnapshot, map[string]any{"sessionID": f.sessionID})
	var stB2 queueActiveStatePayload
	payloadOf(t, waitFor(t, conn, "snapB2", wire.EventQueueState), &stB2)
	require.Equal(t, stB.ActiveTarget, stB2.ActiveTarget, "the stale interrupt must not invalidate the newer generation")

	// Release generation two: it completes NORMALLY, context never cancelled.
	releaseB()
	select {
	case <-doneB:
	case <-time.After(30 * time.Second):
		t.Fatal("the held newer generation never completed after release")
	}
	require.False(t, bCanceled.Load(), "the stale interrupt cancelled the held newer generation")
	require.Equal(t, int32(2), seen.Load(), "two provider turns, the stale draft never executed")
	require.Equal(t, int32(2), calls.Load())
}
