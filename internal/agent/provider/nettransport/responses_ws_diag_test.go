package nettransport

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"charm.land/fantasy"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/policy/promptcache"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/policy/transportnote"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
)

const (
	diagLongTool = `"tools":[{"name":"lookup","description":"A deliberately long tool description keeps the continuation frame strictly shorter than the full request frame.","parameters":{"type":"object"}}]`
	diagFirst    = `{"type":"response.create","model":"m","store":false,` + diagLongTool + `,"input":[{"role":"user","content":"first"}]}`
	diagDone     = `{"type":"response.completed","response":{"id":"resp-diag","status":"completed","output":[{"type":"function_call","id":"fc-1","name":"lookup","arguments":"{}"}]}}`
)

func diagState(t *testing.T) responsesWSDeltaState {
	t.Helper()
	return responsesWSDeltaRegressionSeed(t, diagFirst, diagDone, false)
}

func TestResponsesWSFrameInfoExplainsEveryFullFrameReason(t *testing.T) {
	exact := `{"type":"response.create","model":"m","store":false,` + diagLongTool + `,"input":[{"role":"user","content":"first"},{"type":"function_call","id":"fc-1","name":"lookup","arguments":"{}"},{"role":"user","content":"next"}]}`
	for _, tc := range []struct {
		name       string
		frame      string
		enabled    bool
		seeded     bool
		mode       string
		reason     string
		divergedAt int
		wireItems  int
	}{
		{"exact extension is a delta", exact, true, true, ResponsesWSFrameDelta, "", -1, 1},
		{"disabled", exact, false, true, ResponsesWSFrameFull, ResponsesWSFullDisabled, -1, -1},
		{"no parent", exact, true, false, ResponsesWSFrameFull, ResponsesWSFullNoParent, -1, 3},
		{"options changed", strings.Replace(exact, `"model":"m"`, `"model":"other"`, 1), true, true, ResponsesWSFrameFull, ResponsesWSFullOptionsChanged, -1, 3},
		{"output not replayed verbatim", strings.Replace(exact, `"id":"fc-1",`, "", 1), true, true, ResponsesWSFrameFull, ResponsesWSFullHistoryDiverged, 1, 3},
		{"prefix edited", strings.Replace(exact, `"content":"first"`, `"content":"edited"`, 1), true, true, ResponsesWSFrameFull, ResponsesWSFullHistoryDiverged, 0, 3},
		{"history shrank", `{"type":"response.create","model":"m","store":false,` + diagLongTool + `,"input":[{"role":"user","content":"first"}]}`, true, true, ResponsesWSFrameFull, ResponsesWSFullHistoryDiverged, 1, 1},
		{"server stored mode", strings.Replace(exact, `"store":false`, `"store":true`, 1), true, true, ResponsesWSFrameFull, ResponsesWSFullIneligible, -1, -1},
		{"not json", `{`, true, true, ResponsesWSFrameFull, ResponsesWSFullUnparseable, -1, -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := responsesWSDeltaState{}
			if tc.seeded {
				state = diagState(t)
			}
			wire, _ := state.prepare([]byte(tc.frame), tc.enabled)
			info := state.last
			require.Equal(t, tc.mode, info.Mode)
			require.Equal(t, tc.reason, info.Reason)
			require.Equal(t, tc.divergedAt, info.DivergedAt)
			require.Equal(t, tc.wireItems, info.WireItems)
			require.Equal(t, len(tc.frame), info.FullBytes)
			require.Equal(t, len(wire), info.WireBytes)
			if tc.mode == ResponsesWSFrameDelta {
				require.Less(t, info.WireBytes, info.FullBytes)
			}
		})
	}
}

func TestResponsesWSChainRejectedRecognizesOnlyMissingParentErrors(t *testing.T) {
	for _, tc := range []struct {
		name string
		raw  string
		want bool
	}{
		{"nested error", `{"type":"error","status":400,"error":{"type":"invalid_request_error","code":"previous_response_not_found","param":"previous_response_id"}}`, true},
		{"flat error", `{"type":"error","code":"previous_response_not_found"}`, true},
		{"response failed", `{"type":"response.failed","response":{"error":{"code":"previous_response_not_found"}}}`, true},
		{"other error code", `{"type":"error","error":{"code":"context_length_exceeded"}}`, false},
		{"code on a non-error event", `{"type":"response.output_text.delta","code":"previous_response_not_found"}`, false},
		{"not json", `previous_response_not_found`, false},
		{"empty", ``, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, ResponsesWSChainRejected([]byte(tc.raw)))
		})
	}
}

func diagCapture(t *testing.T) *bytes.Buffer {
	t.Helper()
	var out bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&out, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return &out
}

func TestResponsesWSConnReportsFrameDecisionAndLogsParityFields(t *testing.T) {
	logs := diagCapture(t)
	server := responsesWSTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		conn, err := (&websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
			_ = conn.WriteMessage(websocket.TextMessage, []byte(diagDone))
		}
	})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	options := responsesWSTestOptions(server.URL)
	options.Protocol = "public-openai-responses"
	conn, err := DialResponsesWebSocket(ctx, options)
	require.NoError(t, err)
	defer conn.Close()
	exchange := func(frame string) ResponsesWSFrameInfo {
		require.NoError(t, conn.BeginExchange())
		require.False(t, conn.Chained(), "a new exchange has no frame decision yet")
		wire := []byte(frame)
		sent := append([]byte(nil), wire...)
		require.NoError(t, conn.SendRaw(ctx, wire))
		info := conn.FrameInfo()
		_ = conn.FrameAttrs()
		require.Equal(t, sent, wire, "send and observation preserve the caller's frame bytes")
		_, err := conn.ReceiveRaw(ctx)
		require.NoError(t, err)
		require.NoError(t, conn.MarkCompleted())
		return info
	}
	first := exchange(diagFirst)
	require.Equal(t, ResponsesWSFrameFull, first.Mode)
	require.Equal(t, ResponsesWSFullFirstExchange, first.Reason)
	firstAttrs := conn.FrameAttrs()
	firstNote := transportnote.TransportObsFromFrameAttrs(firstAttrs, time.Now())
	require.Equal(t, transportnote.FrameModeFull, firstNote.FrameMode)
	require.NotContains(t, firstAttrs, "delta_items")
	second := exchange(`{"type":"response.create","model":"m","store":false,` + diagLongTool + `,"input":[{"role":"user","content":"first"},{"type":"function_call","id":"fc-1","name":"lookup","arguments":"{}"},{"role":"user","content":"next"}]}`)
	require.Equal(t, ResponsesWSFrameDelta, second.Mode)
	require.True(t, conn.Chained())
	require.Less(t, second.WireBytes, second.FullBytes)
	attrs := conn.FrameAttrs()
	note := transportnote.TransportObsFromFrameAttrs(attrs, time.Now())
	require.Equal(t, transportnote.FrameModeDelta, note.FrameMode)
	require.EqualValues(t, second.WireItems, note.DeltaItems)

	var sent []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(logs.String()), "\n") {
		var record map[string]any
		require.NoError(t, json.Unmarshal([]byte(line), &record))
		if record["msg"] == "responses websocket frame sent" {
			sent = append(sent, record)
		}
	}
	require.Len(t, sent, 2)
	require.EqualValues(t, 1, sent[0]["exchange_seq"])
	require.Equal(t, ResponsesWSFullFirstExchange, sent[0]["frame_reason"])
	require.EqualValues(t, 2, sent[1]["exchange_seq"])
	require.Equal(t, ResponsesWSFrameDelta, sent[1]["frame_mode"])
	require.EqualValues(t, 1, sent[1]["conn_delta_exchanges"])
	require.EqualValues(t, second.WireBytes, sent[1]["frame_wire_bytes"])
	require.NotContains(t, logs.String(), "responses-test-secret", "diagnostics must never carry credentials")
	require.NotContains(t, logs.String(), "conversation-test", "the session is reported only as a hash")
	require.Contains(t, logs.String(), "responses websocket exchange completed")
}

func TestResponsesWSFailureLogsHiddenCauseAtWarn(t *testing.T) {
	logs := diagCapture(t)
	conn := newResponsesWSTestConn(&responsesWSTestWire{}, 64, 128)
	require.NoError(t, conn.BeginExchange())
	require.NoError(t, conn.SendRaw(context.Background(), []byte(`{}`)))
	_, err := conn.ReceiveRaw(context.Background())
	require.EqualError(t, err, "responses websocket: receive failed (possibly_sent); see Rush log for details", "the returned error keeps hiding the cause")
	var entry map[string]any
	for _, line := range strings.Split(strings.TrimSpace(logs.String()), "\n") {
		var decoded map[string]any
		require.NoError(t, json.Unmarshal([]byte(line), &decoded))
		if decoded["msg"] == "responses websocket exchange failed" {
			entry = decoded
		}
	}
	require.NotNil(t, entry)
	require.Equal(t, "WARN", entry["level"])
	require.Equal(t, "EOF", entry["cause"])
	require.Equal(t, "receive", entry["stage"])
	require.Equal(t, false, entry["closed_locally"])
	require.GreaterOrEqual(t, entry["since_sent_ms"], float64(0))

	logs.Reset()
	canceled := newResponsesWSTestConn(&responsesWSTestWire{}, 64, 128)
	require.NoError(t, canceled.BeginExchange())
	require.NoError(t, canceled.SendRaw(context.Background(), []byte(`{}`)))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = canceled.ReceiveRaw(ctx)
	require.ErrorIs(t, err, context.Canceled)
	require.Contains(t, logs.String(), "responses websocket exchange failed")
	require.NotContains(t, logs.String(), `"level":"WARN"`, "a caller cancellation is not a transport fault")
}

func TestResponsesWSManagerWarnsWhenRetiringALeasedConnection(t *testing.T) {
	logs := diagCapture(t)
	m := &ResponsesWSManager{now: time.Now, entries: make(map[[32]byte]*responsesWSEntry)}
	idle := &responsesWSEntry{conn: newResponsesWSTestConn(&responsesWSTestWire{}, 64, 128), conversation: "c", protocol: "p", created: time.Now()}
	m.entries[[32]byte{1}] = idle
	m.occupancy = 1
	m.InvalidateConversation("c")
	require.NotContains(t, logs.String(), "retired during an active exchange")
	busy := &responsesWSEntry{conn: newResponsesWSTestConn(&responsesWSTestWire{}, 64, 128), conversation: "c", protocol: "p", created: time.Now(), busy: true}
	m.entries[[32]byte{2}] = busy
	m.occupancy = 1
	m.InvalidateConversation("c")
	require.Contains(t, logs.String(), "retired during an active exchange")
	require.Contains(t, logs.String(), `"level":"WARN"`)
}

func TestResponsesWSFailureLogsIdleTimeBeforeSend(t *testing.T) {
	logs := diagCapture(t)
	conn := newResponsesWSTestConn(&responsesWSTestWire{read: [][]byte{[]byte(`{}`)}}, 64, 128)
	require.NoError(t, conn.BeginExchange())
	require.NoError(t, conn.SendRaw(context.Background(), []byte(`{}`)))
	_, err := conn.ReceiveRaw(context.Background())
	require.NoError(t, err)
	require.NoError(t, conn.MarkCompleted())
	time.Sleep(20 * time.Millisecond)
	require.NoError(t, conn.BeginExchange())
	require.NoError(t, conn.SendRaw(context.Background(), []byte(`{}`)))
	_, err = conn.ReceiveRaw(context.Background())
	require.Error(t, err)
	var failed map[string]any
	for _, line := range strings.Split(strings.TrimSpace(logs.String()), "\n") {
		var decoded map[string]any
		require.NoError(t, json.Unmarshal([]byte(line), &decoded))
		if decoded["msg"] == "responses websocket exchange failed" {
			failed = decoded
		}
	}
	require.NotNil(t, failed)
	require.GreaterOrEqual(t, failed["idle_before_send_ms"], float64(20), "the reused connection's idle time is reported")
}

type responsesWSCloseWire struct {
	responsesWSTestWire
	delay  time.Duration
	frames int
}

func (w *responsesWSCloseWire) ReadMessage() (int, []byte, error) {
	if w.frames > 0 {
		w.frames--
		return websocket.TextMessage, []byte(`{}`), nil
	}
	time.Sleep(w.delay)
	return 0, nil, &websocket.CloseError{Code: websocket.CloseAbnormalClosure, Text: "unexpected EOF"}
}

func TestResponsesWSClosedBeforeAnyFrameNeedsAProviderCloseInsideTheWindow(t *testing.T) {
	window := 40 * time.Millisecond
	receiveFailure := func(t *testing.T, wire *responsesWSCloseWire, receives int) *ResponsesWSError {
		conn := newResponsesWSTestConn(wire, 64, 128)
		require.NoError(t, conn.BeginExchange())
		require.NoError(t, conn.SendRaw(context.Background(), []byte(`{}`)))
		var err error
		for range receives {
			_, err = conn.ReceiveRaw(context.Background())
		}
		var failed *ResponsesWSError
		require.ErrorAs(t, err, &failed)
		return failed
	}
	require.True(t, receiveFailure(t, &responsesWSCloseWire{}, 1).ClosedBeforeAnyFrame(window), "an immediate provider close before any frame")
	require.False(t, receiveFailure(t, &responsesWSCloseWire{delay: 4 * window}, 1).ClosedBeforeAnyFrame(window), "a close after the window is not a dead connection found at send time")
	require.False(t, receiveFailure(t, &responsesWSCloseWire{frames: 1}, 2).ClosedBeforeAnyFrame(window), "a close after a frame arrived is never replayable")

	conn := newResponsesWSTestConn(&responsesWSCloseWire{}, 64, 128)
	require.NoError(t, conn.BeginExchange())
	require.NoError(t, conn.SendRaw(context.Background(), []byte(`{}`)))
	require.NoError(t, conn.Close())
	_, err := conn.ReceiveRaw(context.Background())
	var failed *ResponsesWSError
	require.ErrorAs(t, err, &failed)
	require.False(t, failed.ClosedBeforeAnyFrame(window), "a local close is not a provider close")
}

// Test-only recording wrapper around the REAL descriptor pass. When enabled,
// the parity run invokes promptcache.PreparedCacheDiagnostic on the exact
// message slice it is about to serialize — the same alias, never a copy and
// never a replacement slice — mirroring the production seam where the agent
// turn records the diagnostic over prepared.Messages before the provider
// serializes the request. The wrapper records MessageDescriptors,
// MessageKinds, and MessageDigests output.
type responsesWSDiagParityObserver struct {
	invoked     int
	digests     [][]string
	descriptors [][]promptcache.CacheMessageDescriptor
	kinds       [][]string
}

func (o *responsesWSDiagParityObserver) observe(messages []fantasy.Message) {
	o.invoked++
	diagnostic := promptcache.PreparedCacheDiagnostic(messages, nil)
	o.digests = append(o.digests, diagnostic.MessageDigests)
	o.descriptors = append(o.descriptors, diagnostic.MessageDescriptors)
	o.kinds = append(o.kinds, diagnostic.MessageKinds)
}

// responsesWSDiagParityMessages returns the prepared message lists for the
// initial full request and the chained continuation request.
func responsesWSDiagParityMessages() [][]fantasy.Message {
	return [][]fantasy.Message{
		{{Role: fantasy.MessageRoleUser, Content: []fantasy.MessagePart{fantasy.TextPart{Text: "first"}}}},
		{
			{Role: fantasy.MessageRoleUser, Content: []fantasy.MessagePart{fantasy.TextPart{Text: "first"}}},
			{Role: fantasy.MessageRoleAssistant, Content: []fantasy.MessagePart{fantasy.ToolCallPart{ToolCallID: "fc-1", ToolName: "lookup", Input: "{}"}}},
			{Role: fantasy.MessageRoleTool, Content: []fantasy.MessagePart{fantasy.ToolResultPart{ToolCallID: "fc-1", Output: fantasy.ToolResultOutputContentText{Text: "tool result"}}}},
			{Role: fantasy.MessageRoleUser, Content: []fantasy.MessagePart{fantasy.TextPart{Text: "follow-up"}}},
		},
	}
}

// responsesWSDiagParityFrame is the test-only request-producing layer: it
// serializes the exact message slice that the enabled diagnostic pass
// inspected into the raw response.create frame handed to the real websocket
// SendRaw path.
func responsesWSDiagParityFrame(messages []fantasy.Message) []byte {
	input := make([]map[string]any, 0, len(messages))
	for _, m := range messages {
		for _, part := range m.Content {
			switch p := part.(type) {
			case fantasy.TextPart:
				input = append(input, map[string]any{"role": string(m.Role), "content": p.Text})
			case fantasy.ToolCallPart:
				input = append(input, map[string]any{"type": "function_call", "id": p.ToolCallID, "name": p.ToolName, "arguments": p.Input})
			case fantasy.ToolResultPart:
				text := ""
				if out, ok := p.Output.(fantasy.ToolResultOutputContentText); ok {
					text = out.Text
				}
				input = append(input, map[string]any{"type": "function_call_output", "call_id": p.ToolCallID, "output": text})
			}
		}
	}
	frame, err := json.Marshal(map[string]any{
		"type": "response.create", "model": "m", "store": false,
		"tools": []map[string]any{{"name": "lookup", "description": strings.Repeat("A deliberately long tool description keeps the continuation frame shorter than the full request frame.", 2), "parameters": map[string]any{"type": "object"}}},
		"input": input,
	})
	if err != nil {
		panic(err)
	}
	return frame
}

// responsesWSDiagParityRun sends the two requests through the real websocket
// send path against an in-process fake server and returns the raw request
// frames the server received. observer is the optional cache diagnostic pass
// invoked on the exact message slice before frame serialization.
func responsesWSDiagParityRun(t *testing.T, observer *responsesWSDiagParityObserver) [][]byte {
	t.Helper()
	requests := make(chan []byte, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := (&websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		for i := 0; i < 2; i++ {
			_, frame, readErr := conn.ReadMessage()
			if readErr != nil {
				return
			}
			requests <- frame
			if err := conn.WriteMessage(websocket.TextMessage, []byte(diagDone)); err != nil {
				return
			}
		}
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	options := responsesWSTestOptions(server.URL)
	options.Protocol = "public-openai-responses"
	conn, err := DialResponsesWebSocket(ctx, options)
	require.NoError(t, err)
	defer conn.Close()
	received := make([][]byte, 0, 2)
	for _, messages := range responsesWSDiagParityMessages() {
		require.NoError(t, conn.BeginExchange())
		if observer != nil {
			// The real diagnostic pass runs on this exact slice; serialization
			// below uses the same slice, never a copy or replacement.
			observer.observe(messages)
		}
		require.NoError(t, conn.SendRaw(ctx, responsesWSDiagParityFrame(messages)))
		received = append(received, responsesWSDeltaRegressionReceive(t, ctx, requests))
		_, err = conn.ReceiveRaw(ctx)
		require.NoError(t, err)
		require.NoError(t, conn.MarkCompleted())
	}
	return received
}

// TestResponsesWSCacheDiagnosticObserverParity sends the same two requests
// (initial full frame, then a chained delta) through the real websocket send
// path once with the cache diagnostic observer disabled and once enabled, and
// requires the server-received raw frames to stay byte-for-byte identical.
func TestResponsesWSCacheDiagnosticObserverParity(t *testing.T) {
	disabled := responsesWSDiagParityRun(t, nil)
	observer := &responsesWSDiagParityObserver{}
	enabled := responsesWSDiagParityRun(t, observer)
	require.Equal(t, 2, observer.invoked, "recording observer is invoked once per exchange")
	require.Equal(t, disabled, enabled, "cache diagnostic observer is observation-only: server-received frames must be byte-identical with the observer disabled and enabled")
	require.Len(t, observer.digests[0], 1)
	require.Len(t, observer.digests[1], 4)
	require.NotEmpty(t, observer.digests[0][0], "the observer produced a message digest")
	for run, expected := 0, 1; run < 2; run, expected = run+1, 4 {
		require.Len(t, observer.descriptors[run], expected, "run %d: descriptor count matches enabled messages", run)
		require.Len(t, observer.kinds[run], expected, "run %d: kind count matches enabled messages", run)
		for i, d := range observer.descriptors[run] {
			require.Len(t, d, 32, "run %d message %d: descriptor is 32 bytes", run, i)
			require.False(t, d == promptcache.CacheMessageDescriptor{}, "run %d message %d: descriptor was computed, not left zero", run, i)
			require.NotEmpty(t, observer.kinds[run][i], "run %d message %d: kind is non-empty", run, i)
		}
	}
	fullSecond := len(responsesWSDiagParityFrame(responsesWSDiagParityMessages()[1]))
	require.Less(t, len(enabled[1]), fullSecond, "second exchange travels as a chained delta, not a full frame")
}
