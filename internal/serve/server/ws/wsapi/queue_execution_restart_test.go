package wsapi_test

// Real-app, real-OS-subprocess kill/restart regression for the web queue's
// plan-3.2 boundary (docs/plans/2026-12-26-web-server-queue-plan.md §3.2,
// §6 matrix rows "executor killed pre-marker" and "executor killed
// post-marker"). The executor is a SEPARATE OS PROCESS — the compiled test
// binary re-entered as a gated helper (RUSH_WQ_KILL_HELPER_MODE) that
// builds a REAL app over the SAME workspace directory, serves a REAL public
// WS listener, enqueues over that socket, and lets the real
// pump->dispatcher->coordinator->queuewire path take the row. The parent
// process SIGKILLs it at a precisely gated point and then boots REAL
// restart apps over the same workspace and pins the two outcomes:
//
//   - pre-marker kill (pump row live-leased, possibly-started marker not
//     yet committed): retryable with a FRESH identity — the ONE restart
//     app boots INSIDE the still-live lease, the lease expires, and the
//     SAME app's runtime reconcile (ScanHook's per-session
//     Executor.Reconcile before every Promote) unfreezes the group (items
//     pending, OLD execution id invalidated and absent) and promotes a
//     NEW execution id whose turn runs exactly once: old id != new id,
//     old id absent, one provider request total. No second boot.
//   - post-marker kill (marker + transcript row committed, provider
//     request already served, lease still live): uncertain — the restart
//     app boots while the lease is STILL LIVE (runtime reconcile must
//     leave the live-lease group untouched), then after expiry the SAME
//     app's runtime reconcile settles execution_outcome=uncertain and
//     nothing ever sends a second provider request. No second boot.
//
// No fake executor: the killed side and the restart side both run the
// production wiring (queuewire.Wire) end to end. Cross-process gates:
// the provider SSE fake lives in the PARENT process (the helper's
// rush.json base_url points at it) and holds the turn request open across
// the kill; the pre-marker gate is the shared SQLite writer lock — the
// parent holds BEGIN IMMEDIATE on ONE dedicated pooled *sql.Conn so the
// helper's marker transaction cannot commit between the observed state
// (read on that same held conn) and the kill (busy_timeout 30s,
// internal/store/db/migrater/migrate_policy.go, keeps the helper's blocked
// writes pending, not errored). All other parent observation runs on a
// DEDICATED reader handle (db.ConnectRead, WAL reader pool) so no single
// pooled writer connection can deadlock against the held lock.
//
// The in-memory no-repeat gate (queueplan.MarkWebExecution) is per
// process; a kill wipes it, which is exactly what the post-marker case
// exercises: only the durable possibly-started marker (BeginExecution's
// fenced CAS) may stand between a crashed executor and a second provider
// request.

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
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
	"github.com/stretchr/testify/require"
)

// queueKillHelperModeEnv gates the re-entered helper process; empty in a
// normal test run so the helper test skips everywhere except under the
// kill tests below.
const queueKillHelperModeEnv = "RUSH_WQ_KILL_HELPER_MODE"

// queueKillPNG is a REAL 1x1 PNG (legacy attachment fixtures use real
// image bytes, not arbitrary text) so the provider-bound data URI and the
// transcript binary part are meaningful byte assertions.
var queueKillPNG = func() []byte {
	b, err := base64.StdEncoding.DecodeString(
		"iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mP8z8BQDwAEhQGAhKmMIQAAAABJRU5ErkJggg==")
	if err != nil {
		panic(err)
	}
	return b
}()

// queueRestartProvider is the parent-side SSE provider and cross-process
// gate. Non-title requests are recorded (count + body) and then, while
// unreleased, held open — the turn hangs inside the killed process. The
// title-generation request (a session's first message, see
// internal/agent/runtime/exec/titlegen/generate.go) is answered
// immediately and never counted, so `calls` stays "real turn traffic".
type queueRestartProvider struct {
	mu      sync.Mutex
	bodies  []string
	calls   atomic.Int32
	hitOnce sync.Once
	hit     chan struct{}
	release chan struct{}
}

func newQueueRestartProvider(released bool) *queueRestartProvider {
	p := &queueRestartProvider{hit: make(chan struct{}), release: make(chan struct{})}
	if released {
		p.releaseNow()
	}
	return p
}

func (p *queueRestartProvider) releaseNow() {
	select {
	case <-p.release:
	default:
		close(p.release)
	}
}

func (p *queueRestartProvider) count() int32 { return p.calls.Load() }

// waitHit blocks until the first real turn request arrives (or the
// deadline passes), proving the helper crossed the pre-provider boundary.
func (p *queueRestartProvider) waitHit(t *testing.T, d time.Duration) {
	t.Helper()
	select {
	case <-p.hit:
	case <-time.After(d):
		t.Fatal("the helper never sent the turn request to the parent's provider")
	}
}

// bodiesWith returns recorded non-title request bodies containing substr.
func (p *queueRestartProvider) bodiesWith(substr string) []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []string
	for _, b := range p.bodies {
		if strings.Contains(b, substr) {
			out = append(out, b)
		}
	}
	return out
}

func (p *queueRestartProvider) handler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		all, _ := io.ReadAll(r.Body)
		body := string(all)
		if strings.Contains(body, "Generate a concise title") {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte(queueExecSSEText("title")))
			return
		}
		p.mu.Lock()
		p.bodies = append(p.bodies, body)
		p.mu.Unlock()
		p.calls.Add(1)
		p.hitOnce.Do(func() { close(p.hit) })
		<-p.release // cross-process gate: the turn hangs here until the parent releases
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(queueExecSSEText("queued reply")))
	}
}

// queueRestartWorkspace prepares the SHARED workspace directory both the
// helper process and the restart apps run over: the provider fake's URL is
// persisted in the workspace rush.json (batch-harness precedent), and the
// parent resolves the database directory the same way the app will
// (config.Init -> Options.DataDirectory) so its durable polling reads the
// helper's writes. Returns the resolved data dir.
func queueRestartWorkspace(t *testing.T, providerURL string) string {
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
	// No ambient local-cli provider: the workspace rush.json below is the
	// only provider source, in this and the helper process.
	origAvailable := cliprovider.AvailableFunc
	cliprovider.AvailableFunc = func() []cliprovider.CLISpec { return nil }
	t.Cleanup(func() { cliprovider.AvailableFunc = origAvailable })

	workspace := t.TempDir()
	workspaceCfg, err := json.Marshal(map[string]any{
		"models": map[string]any{
			"smart": map[string]any{"provider": "openaicompat", "model": "probe"},
			"fast":  map[string]any{"provider": "openaicompat", "model": "probe"},
		},
		"providers": map[string]any{"openaicompat": map[string]any{
			"type": openaicompat.Name, "base_url": providerURL, "api_key": "probe",
			"models": []catwalk.Model{{ID: "probe", Name: "probe", ContextWindow: 200000, DefaultMaxTokens: 1000}},
		}},
	})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(workspace, "rush.json"), workspaceCfg, 0o600))
	cfg, err := config.Init(workspace, workspace, false)
	require.NoError(t, err)
	return cfg.Config().Options.DataDirectory
}

// newQueueExecutionRestartFixture is newQueueExecutionWireFixture pinned to
// a shared workspace dir (the kill tests run apps over it, one of them in
// a killed subprocess) with an optional provider override: providerURL
// non-empty points the app at an already-running provider fake (the
// parent's gated server) instead of standing one up.
func newQueueExecutionRestartFixture(t *testing.T, workspace, providerURL string, provider http.HandlerFunc) *queueWireFixture {
	t.Helper()
	dataDir := workspace
	var provURL string
	if providerURL == "" {
		provSrv := httptest.NewServer(provider)
		t.Cleanup(provSrv.Close)
		provURL = provSrv.URL
	} else {
		provURL = providerURL
	}
	workspaceCfg, err := json.Marshal(map[string]any{
		"models": map[string]any{
			"smart": map[string]any{"provider": "openaicompat", "model": "probe"},
			"fast":  map[string]any{"provider": "openaicompat", "model": "probe"},
		},
		"providers": map[string]any{"openaicompat": map[string]any{
			"type": openaicompat.Name, "base_url": provURL, "api_key": "probe",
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
	sess, err := app.Sessions.Create(t.Context(), "queue execution restart")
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
	case <-time.After(10 * time.Second):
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
	}
}

// TestQueueWebExecutionKillHelper is the executor subprocess body: a real
// app + real public WS socket over the SHARED workspace, one enqueued
// execution, then block forever — the parent SIGKILLs this whole process
// at its gated point. Never runs outside the kill tests (skips elsewhere).
func TestQueueWebExecutionKillHelper(t *testing.T) {
	if os.Getenv(queueKillHelperModeEnv) == "" {
		t.Skip("executor subprocess: only run by the queue kill/restart tests")
	}
	f := newQueueExecutionRestartFixture(t,
		os.Getenv("RUSH_WQ_WORKSPACE"), os.Getenv("RUSH_WQ_PROVIDER_URL"), nil)
	tok := f.token(t, "kill-helper", []string{"read", "run", "admin"}, "auto", config.APITokenBinding{})
	conn := dialQueueWire(t, f, tok)
	negotiateAndEnqueue(t, f, conn, "op-kill-helper", "subprocess kill probe")
	// The parent owns this process's lifetime from here: it gates on the
	// shared database and provider, then SIGKILLs. Nothing to clean up —
	// OS locks and WAL recover on their own after a kill.
	select {}
}

// startQueueKillHelper launches the re-entered test binary as the executor
// subprocess over the shared workspace and registers its kill.
func startQueueKillHelper(t *testing.T, mode, workspace, providerURL string) *exec.Cmd {
	t.Helper()
	cmd := exec.CommandContext(context.Background(), os.Args[0], "-test.run", "^TestQueueWebExecutionKillHelper$", "-test.v")
	cmd.Env = append(os.Environ(),
		queueKillHelperModeEnv+"="+mode,
		"RUSH_WQ_WORKSPACE="+workspace,
		"RUSH_WQ_PROVIDER_URL="+providerURL,
	)
	var out syncBuffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	require.NoError(t, cmd.Start())
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
	})
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("executor subprocess output:\n%s", out.String())
		}
	})
	return cmd
}

type syncBuffer struct {
	mu  sync.Mutex
	buf []byte
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf = append(b.buf, p...)
	return len(p), nil
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return string(b.buf)
}

// queueKillObs is one durable snapshot of the queued session's web queue
// state, read on the dedicated reader handle (never the held writer).
type queueKillObs struct {
	sessionID   string
	state       string
	execID      string
	outcome     sql.NullString
	userRows    int
	pumpStatus  string
	pumpExpiry  sql.NullInt64
	pumpRowSeen bool
}

func queueKillObserve(t *testing.T, reader *sql.DB) (queueKillObs, bool) {
	t.Helper()
	obs := queueKillObs{}
	var execID, outcome sql.NullString
	if err := reader.QueryRowContext(t.Context(), `SELECT session_id FROM web_queue_items ORDER BY seq LIMIT 1`).Scan(&obs.sessionID); err != nil {
		return obs, false
	}
	if err := reader.QueryRowContext(t.Context(), `SELECT state, execution_id, execution_outcome FROM web_queue_items WHERE session_id = ?`, obs.sessionID).
		Scan(&obs.state, &execID, &outcome); err != nil {
		return obs, false
	}
	obs.execID, obs.outcome = execID.String, outcome
	require.NoError(t, reader.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages WHERE session_id = ? AND role = 'user'`, obs.sessionID).Scan(&obs.userRows))
	err := reader.QueryRowContext(t.Context(), `SELECT status, lease_expires_at FROM session_run_queue WHERE id = ?`, obs.execID).
		Scan(&obs.pumpStatus, &obs.pumpExpiry)
	if err != nil {
		obs.pumpRowSeen = false
	} else {
		obs.pumpRowSeen = true
	}
	return obs, true
}

// pumpLeaseLive reports whether the execution's pump row is currently
// leased with an unexpired lease — the executor-side half of plan §2.2's
// ownership proof.
func pumpLeaseLive(obs queueKillObs) bool {
	return obs.pumpRowSeen && obs.pumpStatus == "leased" &&
		obs.pumpExpiry.Valid && obs.pumpExpiry.Int64 > time.Now().Unix()
}

func queueKillWaitLeaseDead(t *testing.T, reader *sql.DB, executionID string, d time.Duration) {
	t.Helper()
	deadline := time.Now().Add(d)
	for {
		obs, ok := queueKillObserve(t, reader)
		if ok && (obs.execID != executionID || !obs.pumpRowSeen || !pumpLeaseLive(obs)) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the dead executor's lease never expired")
		}
		time.Sleep(500 * time.Millisecond)
	}
}

func queueKillUserRowID(t *testing.T, reader *sql.DB, sessionID string) string {
	t.Helper()
	var id string
	require.NoError(t, reader.QueryRowContext(t.Context(), `SELECT id FROM messages WHERE session_id = ? AND role = 'user'`, sessionID).Scan(&id))
	return id
}

// queueKillWaitSettled polls the shared database until an execution with
// state == execution_outcome == wantState exists with one transcript row;
// wantDone additionally requires the pump row acked away.
func queueKillWaitSettled(t *testing.T, reader *sql.DB, sessionID, wantState string, d time.Duration) queueKillObs {
	t.Helper()
	deadline := time.Now().Add(d)
	for {
		var userRows, settled, pumpRows int
		var execID sql.NullString
		require.NoError(t, reader.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages WHERE session_id = ? AND role = 'user'`, sessionID).Scan(&userRows))
		require.NoError(t, reader.QueryRowContext(t.Context(), `SELECT COUNT(*), execution_id FROM web_queue_items WHERE session_id = ? AND state = ? AND execution_outcome = ?`,
			sessionID, wantState, wantState).Scan(&settled, &execID))
		require.NoError(t, reader.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM session_run_queue WHERE session_id = ?`, sessionID).Scan(&pumpRows))
		ackedAway := wantState != "done" || pumpRows == 0
		if userRows == 1 && settled == 1 && ackedAway && execID.Valid && execID.String != "" {
			return queueKillObs{sessionID: sessionID, state: wantState, execID: execID.String, userRows: userRows}
		}
		if time.Now().After(deadline) {
			t.Fatalf("execution did not settle %s: userRows=%d settled=%d pumpRows=%d", wantState, userRows, settled, pumpRows)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// queueKillAssertSingleExecution pins "one execution identity, ever" for
// execID: one item row carrying exactly that id, the deterministic
// transcript row id, and the expected role row counts. oldExecID (when
// non-empty) must be absent from the durable items.
func queueKillAssertSingleExecution(t *testing.T, reader *sql.DB, sessionID, execID, oldExecID string, userRows, assistantRows int) {
	t.Helper()
	var items int
	var onlyID string
	require.NoError(t, reader.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM web_queue_items WHERE session_id = ?`, sessionID).Scan(&items))
	require.NoError(t, reader.QueryRowContext(t.Context(), `SELECT execution_id FROM web_queue_items WHERE session_id = ?`, sessionID).Scan(&onlyID))
	require.Equal(t, 1, items)
	require.Equal(t, execID, onlyID, "exactly one execution identity may exist and it must be the fresh one")
	if oldExecID != "" {
		var old int
		require.NoError(t, reader.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM web_queue_items WHERE session_id = ? AND execution_id = ?`,
			sessionID, oldExecID).Scan(&old))
		require.Equal(t, 0, old, "the killed pre-marker execution id must be invalidated, never reused")
		require.NotEqual(t, oldExecID, execID, "the retry must allocate a FRESH execution id (plan §3.1)")
	}
	require.Equal(t, queueplan.WebUserMessageID(execID), queueKillUserRowID(t, reader, sessionID))
	var users, assistants int
	require.NoError(t, reader.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages WHERE session_id = ? AND role = 'user'`, sessionID).Scan(&users))
	require.NoError(t, reader.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages WHERE session_id = ? AND role = 'assistant'`, sessionID).Scan(&assistants))
	require.Equal(t, userRows, users)
	require.Equal(t, assistantRows, assistants)
}

// queueKillWriterLock owns ONE dedicated pooled writer *sql.Conn held open
// inside BEGIN IMMEDIATE. All gated reads run on this same conn (a
// connection sees its own transaction), so no other pooled writer
// connection is needed while the lock is held; release() rolls back and
// closes exactly once.
type queueKillWriterLock struct {
	mu   sync.Mutex
	conn *sql.Conn
}

func (l *queueKillWriterLock) release() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.conn == nil {
		return
	}
	_, _ = l.conn.ExecContext(context.Background(), "ROLLBACK")
	_ = l.conn.Close()
	l.conn = nil
}

// holdForPreMarkerLeased takes the shared database's single writer (BEGIN
// IMMEDIATE, _txlock=immediate pool) and cycles it so the helper's queued
// promotion CAS commits while the marker transaction never can: between
// any two lock windows the only pending writer is the promotion
// (BeginExecution's marker sits behind the executor's own rebuild +
// materialization work). It returns only when — read ON THE HELD CONN —
// the item is leased AND the pump row is genuinely live-leased
// (status 'leased', unexpired), the executor-side ownership proof of plan
// §2.2, not merely the item-side state.
func (l *queueKillWriterLock) holdForPreMarkerLeased(t *testing.T, writer *sql.DB, sessionID string) bool {
	t.Helper()
	c, err := writer.Conn(t.Context())
	if err != nil {
		return false
	}
	l.conn = c
	deadline := time.Now().Add(30 * time.Second)
	for {
		if _, err := c.ExecContext(t.Context(), "BEGIN IMMEDIATE"); err != nil {
			return false
		}
		var state, pumpStatus string
		var expiry sql.NullInt64
		itemErr := c.QueryRowContext(t.Context(),
			`SELECT state FROM web_queue_items WHERE session_id = ?`, sessionID).Scan(&state)
		pumpErr := c.QueryRowContext(t.Context(),
			`SELECT status, lease_expires_at FROM session_run_queue WHERE session_id = ?`, sessionID).
			Scan(&pumpStatus, &expiry)
		if itemErr == nil && pumpErr == nil && state == "leased" &&
			pumpStatus == "leased" && expiry.Valid && expiry.Int64 > time.Now().Unix() {
			return true // keep the writer lock held until release()
		}
		_, _ = c.ExecContext(t.Context(), "ROLLBACK")
		// A missing pump row (sql.ErrNoRows) just means the promotion has
		// not committed yet — keep cycling; only real errors or the
		// deadline give up.
		if (itemErr != nil && !errors.Is(itemErr, sql.ErrNoRows)) ||
			(pumpErr != nil && !errors.Is(pumpErr, sql.ErrNoRows)) ||
			time.Now().After(deadline) {
			return false
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// TestQueueWebExecutionSubprocessKillPreMarkerRetries: the executor
// subprocess is SIGKILLed while its pump row is LIVE-LEASED and the
// possibly-started marker is NOT committed (the parent's SQLite writer
// lock guarantees the marker cannot commit between observation and kill).
// The ONE restart app boots INSIDE the still-live lease (its runtime
// reconcile must leave the group untouched), the lease expires, and the
// SAME app's ScanHook per-session reconcile unfreezes the group — items
// return to pending with the OLD execution id invalidated — and promotes
// a FRESH execution id whose turn runs exactly once: old id != new id,
// old id absent, exactly ONE provider request ever (the killed process
// never reached the provider).
// MUTATION (do not run): in internal/app/queuewire/wire.go ScanHook change
// `if _, err := w.executor.Reconcile(ctx, sess.ID); err != nil {` to
// `if _, err := error(nil), error(nil); err != nil {` (compiles) — the
// RUNTIME per-scan reconcile is disabled while the startup pass still
// runs, so the expired pre-marker group is never unfrozen and the pump
// re-leases the OLD row; the fresh-id / old-id-absent assertions below
// fail.
func TestQueueWebExecutionSubprocessKillPreMarkerRetries(t *testing.T) {
	prov := newQueueRestartProvider(false) // unreleased: a race-lost marker would hang visibly
	srv := httptest.NewServer(prov.handler())
	t.Cleanup(srv.Close)
	dataDir := queueRestartWorkspace(t, srv.URL)

	cmd := startQueueKillHelper(t, "pre", dataDir, srv.URL)
	writer, err := db.Connect(t.Context(), dataDir)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Release(dataDir) })
	reader, err := db.ConnectRead(t.Context(), dataDir)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Release(dataDir) })

	// Wait for the helper's enqueue to commit (pending row), then gate the
	// leased window under the shared writer lock.
	deadline := time.Now().Add(30 * time.Second)
	var obs queueKillObs
	for {
		var ok bool
		obs, ok = queueKillObserve(t, reader)
		if ok && obs.state == "pending" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("executor never committed the enqueued pending row: %+v ok=%v", obs, ok)
		}
		time.Sleep(2 * time.Millisecond)
	}
	var lock queueKillWriterLock
	require.True(t, lock.holdForPreMarkerLeased(t, writer, obs.sessionID),
		"could not hold the shared writer lock across the live-leased pre-marker window")
	obs, ok := queueKillObserve(t, reader)
	require.True(t, ok)
	oldExecID := obs.execID
	require.Equal(t, int32(0), prov.count(), "a pre-marker executor must not have reached the provider")
	require.Equal(t, 0, obs.userRows, "no possibly-started marker/transcript row may exist pre-marker")
	require.True(t, pumpLeaseLive(obs), "the kill must land while the PUMP ROW lease is live, not merely the item state")

	// Kill, then release the writer lock IMMEDIATELY (no defer past the
	// restart) and ungate the provider.
	require.NoError(t, cmd.Process.Kill())
	_, _ = cmd.Process.Wait()
	lock.release()
	prov.releaseNow()

	// The ONE restart boots INSIDE the still-live lease: its runtime
	// reconcile must leave the live-lease group untouched until expiry.
	newQueueExecutionRestartFixture(t, dataDir, srv.URL, nil)
	liveDeadline := time.Now().Add(3 * time.Second)
	for {
		cur, ok := queueKillObserve(t, reader)
		require.True(t, ok)
		require.Equal(t, "leased", cur.state, "a live-lease pre-marker group must be left alone by the runtime reconcile")
		require.Equal(t, oldExecID, cur.execID, "the live-lease window must not invalidate or promote the group")
		require.Equal(t, int32(0), prov.count(), "the live-lease restart must not have executed anything")
		if time.Now().After(liveDeadline) {
			break
		}
		time.Sleep(300 * time.Millisecond)
	}

	// The SAME restarted app stays running: after expiry its ScanHook
	// per-session reconcile (before Promote) unfreezes and promotes fresh.
	queueKillWaitLeaseDead(t, reader, oldExecID, 60*time.Second)
	settled := queueKillWaitSettled(t, reader, obs.sessionID, "done", 90*time.Second)

	require.Equal(t, int32(1), prov.count(), "the retry must be the FIRST provider request: the killed process pre-marker sent none")
	queueKillAssertSingleExecution(t, reader, obs.sessionID, settled.execID, oldExecID, 1, 1)
}

// TestQueueWebExecutionSubprocessKillPostMarkerSettlesUncertain: the
// executor subprocess commits the marker + deterministic transcript row,
// sends the turn request to the parent's provider (which holds it open —
// the outcome is genuinely unrecorded), and is then SIGKILLed with its
// pump lease still live. The restart app boots INSIDE that still-live
// lease and its runtime reconcile must leave the group untouched (state
// stays executing, outcome unrecorded); after expiry the SAME app's
// ScanHook per-session reconcile settles execution_outcome=uncertain —
// never rerun, never failed — and no second provider request may ever
// arrive, even though the in-RAM no-repeat gate died with the process.
// MUTATION (do not run): in internal/session/run/queueplan/execution.go
// Reconcile's StateExecuting branch change the declaration
// `outcome := StateUncertain` to `outcome := StateFailed` (compiles) —
// the killed post-marker execution settles failed instead of uncertain
// and this test fails.
func TestQueueWebExecutionSubprocessKillPostMarkerSettlesUncertain(t *testing.T) {
	prov := newQueueRestartProvider(false)
	srv := httptest.NewServer(prov.handler())
	t.Cleanup(srv.Close)
	dataDir := queueRestartWorkspace(t, srv.URL)

	cmd := startQueueKillHelper(t, "post", dataDir, srv.URL)
	reader, err := db.ConnectRead(t.Context(), dataDir)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Release(dataDir) })

	// Gate: the turn request arrived (=> the marker committed; the request
	// is strictly after BeginExecution) and the durable row reads
	// executing with a LIVE pump lease. Then SIGKILL mid-turn.
	prov.waitHit(t, 30*time.Second)
	deadline := time.Now().Add(30 * time.Second)
	var obs queueKillObs
	for {
		var ok bool
		obs, ok = queueKillObserve(t, reader)
		if ok && obs.state == "executing" && obs.userRows == 1 && pumpLeaseLive(obs) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("post-marker state never became observable: %+v ok=%v", obs, ok)
		}
		time.Sleep(10 * time.Millisecond)
	}
	execID := obs.execID
	require.NoError(t, cmd.Process.Kill())
	_, _ = cmd.Process.Wait()
	prov.releaseNow()

	// Pre-restart invariants: one marker + one deterministic transcript
	// row, outcome unrecorded, exactly one provider request.
	require.Equal(t, 1, obs.userRows)
	require.False(t, obs.outcome.Valid && obs.outcome.String != "", "the killed executor must leave the outcome unrecorded")
	require.Equal(t, int32(1), prov.count())
	require.Equal(t, queueplan.WebUserMessageID(execID), queueKillUserRowID(t, reader, obs.sessionID),
		"the transcript row id must be the deterministic hash of the execution id (plan §1.3)")

	// The ONE restart boots INSIDE the still-live lease: the runtime
	// reconcile must never race a valid lease (plan §3.2) — the executing
	// group stays untouched, outcome stays unrecorded, and the RAM
	// no-repeat marker is re-armed for this process.
	f1 := newQueueExecutionRestartFixture(t, dataDir, srv.URL, nil)
	stillDeadline := time.Now().Add(3 * time.Second)
	for {
		cur, ok := queueKillObserve(t, reader)
		require.True(t, ok)
		require.Equal(t, "executing", cur.state, "a live-lease group must be left alone by reconcile")
		require.False(t, cur.outcome.Valid && cur.outcome.String != "", "no outcome may be settled under a live lease")
		if time.Now().After(stillDeadline) {
			break
		}
		time.Sleep(300 * time.Millisecond)
	}
	require.Equal(t, int32(1), prov.count(), "the live-lease restart must not have executed anything")

	// The SAME restarted app stays running: after expiry its ScanHook
	// per-session reconcile (before Promote) settles the unrecorded
	// post-marker outcome uncertain.
	queueKillWaitLeaseDead(t, reader, execID, 60*time.Second)
	queueKillWaitSettled(t, reader, obs.sessionID, "uncertain", 30*time.Second)
	// Grace window: even if the pump picks the retained/expired row up and
	// attempts a rerun, BeginExecution's marker refusal aborts it before
	// the provider — no second request may ever arrive.
	time.Sleep(5 * time.Second)
	require.Equal(t, int32(1), prov.count(), "the post-marker no-repeat gate must forbid a second provider request after a process kill")
	// The killed turn had already created its assistant row.
	queueKillAssertSingleExecution(t, reader, obs.sessionID, execID, "", 1, 1)

	// The restarted server's own snapshot shows the item (plan 5.2).
	tok := f1.token(t, "after-restart", []string{"read", "run", "admin"}, "auto", config.APITokenBinding{})
	conn := dialQueueWire(t, f1, tok)
	sendFrame(t, conn, "s1", wire.CmdQueueSnapshot, map[string]any{"sessionID": obs.sessionID, "queueProtocol": 1})
	var st queueStatePayload
	payloadOf(t, waitFor(t, conn, "s1", wire.EventQueueState), &st)
	require.Len(t, st.Items, 1)
	require.Equal(t, "uncertain", st.Items[0].State)
}
