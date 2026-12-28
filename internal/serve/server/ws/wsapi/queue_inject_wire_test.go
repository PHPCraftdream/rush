package wsapi_test

// queue_send {mode: inject} over the public WebSocket (branch 7 of
// docs/plans/2026-12-26-web-server-queue-plan.md, section 2.3b).

import (
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/PHPCraftdream/rush/internal/config"
	wire "github.com/PHPCraftdream/rush/internal/serve/server/wire"
	"github.com/PHPCraftdream/rush/internal/session/run/queueplan"
	"github.com/stretchr/testify/require"
)

// queueInjectState is the queue_state subset the inject tests read.
type queueInjectState struct {
	ActiveTarget string `json:"activeTarget"`
	Items        []struct {
		ID       string `json:"id"`
		Revision int64  `json:"revision"`
	} `json:"items"`
}

// queueInjectSSEToolCall asks for a tool the turn does not have: it answers
// with an error result and the turn takes another step.
func queueInjectSSEToolCall(callID string) string {
	return fmt.Sprintf("data: %s\n\ndata: %s\n\ndata: [DONE]\n\n",
		fmt.Sprintf(`{"id":"q","object":"chat.completion.chunk","created":1,"model":"probe","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":%q,"type":"function","function":{"name":"probe_missing","arguments":"{}"}}]},"finish_reason":null}]}`, callID),
		`{"id":"q","object":"chat.completion.chunk","created":1,"model":"probe","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":11,"completion_tokens":3,"total_tokens":14}}`)
}

// ---- branch 7: queue_send {mode: inject} over the public WS -----------------

// TestQueueWireStaleTokenInjectSparesNewerGeneration is the inject twin of
// the stale-interrupt e2e: an idle mailbox inject is expired (typed
// expired{generation_gone}, no transcript row), a NEWER live generation
// keeps its token untouched by an inject presenting the PREVIOUS
// generation's once-valid token — the eager exact reconstruction refuses
// before anything is armed; the reservation releases; the held newer turn
// completes normally.
// MUTATION (do not run): in queue.go queueSendInject change
// `if outcome == queuewire.InterruptStale {` to `if false {` (compiles) —
// a stale-token inject settles accepted, so the runnable-count fails.
func TestQueueWireStaleTokenInjectSparesNewerGeneration(t *testing.T) {
	onBothLayouts(t, testQueueWireStaleTokenInjectSparesNewerGeneration)
}

func testQueueWireStaleTokenInjectSparesNewerGeneration(t *testing.T, layout string) {
	var seen atomic.Int32
	hitA, hitB := make(chan struct{}), make(chan struct{})
	doneB := make(chan struct{})
	var doneBOnce sync.Once
	var bCanceled atomic.Bool
	var hitAOnce, hitBOnce sync.Once
	gateA, gateB := make(chan struct{}), make(chan struct{})
	f, calls := newQueueExecutionWireFixtureLayout(t, layout, func(calls *atomic.Int32) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			if strings.Contains(string(body), "Generate a concise title") {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, queueExecSSEText("title"))
				return
			}
			calls.Add(1)
			switch {
			case strings.Contains(string(body), "second inject target"):
				seen.Add(1)
				hitBOnce.Do(func() { close(hitB) })
				<-gateB
				bCanceled.Store(r.Context().Err() != nil)
			case strings.Contains(string(body), "first inject target"):
				seen.Add(1)
				hitAOnce.Do(func() { close(hitA) })
				<-gateA
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, queueExecSSEText("queued reply"))
			if strings.Contains(string(body), "second inject target") {
				doneBOnce.Do(func() { close(doneB) })
			}
		}
	})
	var onceA, onceB sync.Once
	releaseA := func() { onceA.Do(func() { close(gateA) }) }
	releaseB := func() { onceB.Do(func() { close(gateB) }) }
	// LIFO, registered after the fixture's server-Close cleanups.
	t.Cleanup(releaseA)
	t.Cleanup(releaseB)
	tok := f.token(t, "injstale", []string{"read", "run", "admin"}, "auto", config.APITokenBinding{})
	conn := dialQueueWire(t, f, tok)
	legacy := dialQueueWire(t, f, tok) // one reader per connection
	// Idle inject: no live generation — typed expired, nothing retained.
	sendFrame(t, conn, "snapIdle", wire.CmdQueueSnapshot, map[string]any{"sessionID": f.sessionID, "queueProtocol": 1})
	var idle queueActiveStatePayload
	payloadOf(t, waitFor(t, conn, "snapIdle", wire.EventQueueState), &idle)
	require.Empty(t, idle.ActiveTarget)
	sendFrame(t, conn, "sendIdle", wire.CmdQueueSend, map[string]any{
		"sessionID": f.sessionID, "clientOpId": "op-inj-idle", "mode": "inject",
		"targetToken": "boot-never:1:1",
		"draft":       map[string]any{"content": "idle inject draft"},
	})
	var idleReceipt queueReceiptPayload
	payloadOf(t, waitFor(t, conn, "sendIdle", wire.EventQueueReceipt), &idleReceipt)
	require.Equal(t, "expired", idleReceipt.Outcome)

	// Generation one parks; its token is served.
	sendFrame(t, legacy, "sA", wire.CmdSendMessage, map[string]any{"sessionID": f.sessionID, "content": "first inject target"})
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
	releaseA()
	idleDeadline := time.Now().Add(30 * time.Second)
	for {
		sendFrame(t, conn, "snapIdle2", wire.CmdQueueSnapshot, map[string]any{"sessionID": f.sessionID})
		var stI queueActiveStatePayload
		payloadOf(t, waitFor(t, conn, "snapIdle2", wire.EventQueueState), &stI)
		if stI.ActiveTarget == "" {
			break
		}
		if time.Now().After(idleDeadline) {
			t.Fatal("the mailbox never returned to idle after generation one")
		}
		time.Sleep(100 * time.Millisecond)
	}

	// Generation two parks and rotates the token.
	sendFrame(t, legacy, "sB", wire.CmdSendMessage, map[string]any{"sessionID": f.sessionID, "content": "second inject target"})
	select {
	case <-hitB:
	case <-time.After(30 * time.Second):
		t.Fatal("the second generation never reached the provider")
	}
	sendFrame(t, conn, "snapB", wire.CmdQueueSnapshot, map[string]any{"sessionID": f.sessionID})
	var stB queueActiveStatePayload
	payloadOf(t, waitFor(t, conn, "snapB", wire.EventQueueState), &stB)
	require.NotEqual(t, tokA, stB.ActiveTarget, "the newer generation must rotate the token")

	// Inject with the PREVIOUS generation's token: deterministically stale
	// BEFORE the fenced consume — release-restore, receipt
	// expired{generation_gone}, no transcript row.
	sendFrame(t, conn, "sendStale", wire.CmdQueueSend, map[string]any{
		"sessionID": f.sessionID, "clientOpId": "op-inj-stale", "mode": "inject",
		"targetToken": tokA,
		"draft":       map[string]any{"content": "stale inject draft"},
	})
	var r queueReceiptPayload
	payloadOf(t, waitFor(t, conn, "sendStale", wire.EventQueueReceipt), &r)
	require.Equal(t, "expired", r.Outcome)
	require.Equal(t, "generation_gone", r.Error)
	var runnable, canceled int
	require.NoError(t, perTreeDB(t, f, true).QueryRowContext(t.Context(),
		`SELECT COUNT(*) FROM web_queue_items WHERE session_id = ? AND state IN ('pending','leased')`,
		f.sessionID).Scan(&runnable))
	require.NoError(t, perTreeDB(t, f, true).QueryRowContext(t.Context(),
		`SELECT COUNT(*) FROM web_queue_items WHERE session_id = ? AND state = 'canceled' AND last_error = 'generation_gone'`,
		f.sessionID).Scan(&canceled))
	require.Equal(t, 0, runnable, "a stale inject must leave no pending or leased work")
	require.Equal(t, 2, canceled, "the idle and the stale intents are canceled with generation_gone")
	var userRows int
	require.NoError(t, perTreeDB(t, f, true).QueryRowContext(t.Context(),
		`SELECT COUNT(*) FROM messages WHERE session_id = ? AND role = 'user' AND parts LIKE '%inject draft%'`,
		f.sessionID).Scan(&userRows))
	require.Equal(t, 0, userRows, "an expired inject never writes a transcript row")
	sendFrame(t, conn, "snapB2", wire.CmdQueueSnapshot, map[string]any{"sessionID": f.sessionID})
	var stB2 queueActiveStatePayload
	payloadOf(t, waitFor(t, conn, "snapB2", wire.EventQueueState), &stB2)
	require.Equal(t, stB.ActiveTarget, stB2.ActiveTarget, "the stale inject must not invalidate the newer generation")

	// Release generation two: it completes normally, never cancelled.
	releaseB()
	select {
	case <-doneB:
	case <-time.After(30 * time.Second):
		t.Fatal("the held newer generation never completed after release")
	}
	require.False(t, bCanceled.Load(), "the stale inject cancelled the held newer generation")
	require.Equal(t, int32(2), seen.Load(), "two provider turns, the stale inject draft never executed")
	require.Equal(t, int32(2), calls.Load())
}

// onBothLayouts runs a scenario with the session in the shared store and in its
// own tree database.
func onBothLayouts(t *testing.T, scenario func(*testing.T, string)) {
	t.Helper()
	for _, layout := range []string{"single", "per_tree"} {
		t.Run(layout, func(t *testing.T) { scenario(t, layout) })
	}
}

// TestQueueWireInjectSplicesIntoLiveTurn: a live turn is held at its first
// provider request, an inject with a draft and one queued item is accepted,
// and the turn's later steps each carry the injected text exactly once. The
// intent is dispatched only after the step that carried it was answered.
//
// MUTATION: Mailbox.DrainWebInjects returning nil never splices the row.
func TestQueueWireInjectSplicesIntoLiveTurn(t *testing.T) {
	onBothLayouts(t, testQueueWireInjectSplicesIntoLiveTurn)
}

func testQueueWireInjectSplicesIntoLiveTurn(t *testing.T, layout string) {
	var mu sync.Mutex
	var bodies []string
	stepOne, gate := make(chan struct{}), make(chan struct{})
	var stepOneOnce, gateOnce sync.Once
	release := func() { gateOnce.Do(func() { close(gate) }) }
	f, calls := newQueueExecutionWireFixtureLayout(t, layout, func(calls *atomic.Int32) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			if strings.Contains(string(body), "Generate a concise title") {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, queueExecSSEText("title"))
				return
			}
			n := calls.Add(1)
			mu.Lock()
			bodies = append(bodies, string(body))
			mu.Unlock()
			if n == 1 {
				stepOneOnce.Do(func() { close(stepOne) })
				<-gate
			}
			w.Header().Set("Content-Type", "text/event-stream")
			if n < 3 {
				_, _ = io.WriteString(w, queueInjectSSEToolCall("call_inject_"+strconv.Itoa(int(n))))
				return
			}
			_, _ = io.WriteString(w, queueExecSSEText("injected turn done"))
		}
	})
	t.Cleanup(release) // LIFO: runs before the fixture's server-Close cleanups.
	tok := f.token(t, "injsplice", []string{"read", "run", "admin"}, "auto", config.APITokenBinding{})
	conn := dialQueueWire(t, f, tok)
	legacy := dialQueueWire(t, f, tok) // one reader per connection

	sendFrame(t, legacy, "s1", wire.CmdSendMessage, map[string]any{"sessionID": f.sessionID, "content": "inject turn start"})
	go drainFrames(legacy)
	select {
	case <-stepOne:
	case <-time.After(30 * time.Second):
		t.Fatal("the live turn never reached the provider")
	}
	// Nothing may promote the item the inject is about to reserve.
	f.app.RunQueuePump.Stop()

	sendFrame(t, conn, "p1", wire.CmdQueueSnapshot, map[string]any{"sessionID": f.sessionID, "queueProtocol": 1})
	var st queueInjectState
	payloadOf(t, waitFor(t, conn, "p1", wire.EventQueueState), &st)
	require.NotEmpty(t, st.ActiveTarget, "an authorized queue_state must serve the activeTarget token")
	sendFrame(t, conn, "enq1", wire.CmdQueueEnqueue, map[string]any{
		"sessionID": f.sessionID, "clientOpId": "op-inj-ref", "content": "queued ref work",
	})
	payloadOf(t, waitFor(t, conn, "enq1", wire.EventQueueReceipt), &queueReceiptPayload{})
	sendFrame(t, conn, "snapRef", wire.CmdQueueSnapshot, map[string]any{"sessionID": f.sessionID})
	var stRef queueInjectState
	payloadOf(t, waitFor(t, conn, "snapRef", wire.EventQueueState), &stRef)
	require.Len(t, stRef.Items, 1)

	sendFrame(t, conn, "sendInj", wire.CmdQueueSend, map[string]any{
		"sessionID": f.sessionID, "clientOpId": "op-inj-live", "mode": "inject",
		"targetToken": st.ActiveTarget,
		"itemRefs":    []map[string]any{{"itemId": stRef.Items[0].ID, "expectRevision": stRef.Items[0].Revision}},
		"draft":       map[string]any{"content": "injected splice text"},
	})
	var r queueReceiptPayload
	payloadOf(t, waitFor(t, conn, "sendInj", wire.EventQueueReceipt), &r)
	require.Equal(t, "accepted", r.Outcome, "a current-token inject is accepted and left armed")
	require.NotEmpty(t, r.ItemID)
	release()

	deadline := time.Now().Add(60 * time.Second)
	for {
		var dispatched int
		require.NoError(t, perTreeDB(t, f, true).QueryRowContext(t.Context(),
			`SELECT COUNT(*) FROM web_queue_ops WHERE session_id = ? AND client_op_id = 'op-inj-live' AND outcome = 'dispatched'`,
			f.sessionID).Scan(&dispatched))
		if dispatched == 1 && calls.Load() == 3 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the inject never settled: dispatched=%d calls=%d", dispatched, calls.Load())
		}
		time.Sleep(100 * time.Millisecond)
	}
	mu.Lock()
	defer mu.Unlock()
	require.NotContains(t, bodies[0], "injected splice text", "step 1 ran before the inject existed")
	for _, body := range bodies[1:] {
		require.Equal(t, 1, strings.Count(body, "injected splice text"), "every later step carries it exactly once")
	}
	var rows int
	require.NoError(t, perTreeDB(t, f, true).QueryRowContext(t.Context(),
		`SELECT COUNT(*) FROM messages WHERE session_id = ? AND id = ? AND role = 'user'`,
		f.sessionID, queueplan.WebUserMessageID(r.ItemID)).Scan(&rows))
	require.Equal(t, 1, rows, "one deterministic transcript row")
	var canceled int
	require.NoError(t, perTreeDB(t, f, true).QueryRowContext(t.Context(),
		`SELECT COUNT(*) FROM web_queue_items WHERE session_id = ? AND state = 'canceled'`, f.sessionID).Scan(&canceled))
	require.Equal(t, 1, canceled, "the reserved item is folded into the inject")
}
