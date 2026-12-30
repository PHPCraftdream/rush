package codexprovider

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"

	"github.com/PHPCraftdream/rush/internal/agent/provider/cliprovider"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/policy/transportnote"
	session "github.com/PHPCraftdream/rush/internal/session/service"
	"github.com/stretchr/testify/require"
)

var wsChainRejections = []struct{ name, event string }{
	{"nested error with status", `{"type":"error","status":400,"error":{"type":"invalid_request_error","code":"previous_response_not_found","param":"previous_response_id","message":"The specified previous_response_id was not found."}}`},
	{"flat error", `{"type":"error","code":"previous_response_not_found","message":"missing parent"}`},
	{"response failed", `{"type":"response.failed","response":{"error":{"code":"previous_response_not_found","message":"missing parent"}}}`},
}

func TestCodexWebSocketRejectedChainRecoversWithFullFrameOnFreshConnection(t *testing.T) {
	for _, rejection := range wsChainRejections {
		for _, lifecycle := range []bool{false, true} {
			name := rejection.name
			if lifecycle {
				name += " after lifecycle event"
			}
			t.Run(name, func(t *testing.T) {
				server, peer := newWSFailurePeer(t, func(n int) []string {
					if n == 2 {
						if lifecycle {
							return []string{wsFailureLifecycle, rejection.event}
						}
						return []string{rejection.event}
					}
					return []string{wsFailureCompleted}
				})
				model := websocketCodexModel(t, server, newTestSource())
				ctx := wsFailureContext(t)
				_, err := model.Generate(ctx, wsFailureCall())
				require.NoError(t, err)
				_, err = model.Generate(ctx, wsFailureCall("next"))
				require.NoError(t, err, "a missing parent must be recovered, not surfaced")
				_, err = model.Generate(ctx, wsFailureCall("next", "again"))
				require.NoError(t, err)

				require.NotContains(t, peer.frame(t), "previous_response_id")
				require.Equal(t, "resp-1", peer.frame(t)["previous_response_id"], "the second request is the chained frame the server rejected")
				recovered := peer.frame(t)
				require.NotContains(t, recovered, "previous_response_id", "the recovery must be a full frame")
				require.Len(t, recovered["input"], 2, "the recovery carries the complete history")
				peer.frame(t) // the request after recovery
				require.EqualValues(t, 4, peer.requests.Load())
				require.EqualValues(t, 2, peer.upgrades.Load(), "the rejected connection must be retired and replaced once")
				require.Zero(t, peer.httpRequests.Load(), "recovery stays on WebSocket")
			})
		}
	}
}

func TestCodexWebSocketChainRejectionIsNotRecoveredAfterOutputOrOnFullFrames(t *testing.T) {
	const rejection = `{"type":"error","status":400,"error":{"type":"invalid_request_error","code":"previous_response_not_found","param":"previous_response_id"}}`
	t.Run("after output", func(t *testing.T) {
		server, peer := newWSFailurePeer(t, func(n int) []string {
			if n == 2 {
				return []string{`{"type":"response.output_text.delta","delta":"partial"}`, rejection}
			}
			return []string{wsFailureCompleted}
		})
		model := websocketCodexModel(t, server, newTestSource())
		ctx := wsFailureContext(t)
		_, err := model.Generate(ctx, wsFailureCall())
		require.NoError(t, err)
		err = wsFailureRetry(ctx, model, wsFailureCall("next"))
		requireNoReplayWithoutMarker(t, err)
		require.EqualValues(t, 2, peer.requests.Load(), "output was already delivered, so the request must not be replayed")
	})
	t.Run("a full frame is never recovered", func(t *testing.T) {
		server, peer := newWSFailurePeer(t, func(int) []string { return []string{rejection} })
		model := websocketCodexModel(t, server, newTestSource())
		err := wsFailureRetry(wsFailureContext(t), model, wsFailureCall())
		requireNoReplayWithoutMarker(t, err)
		require.EqualValues(t, 1, peer.requests.Load())
	})
	// Breaking edit: drop !PolicyRefusalEvent from the chain recovery.
	t.Run("a policy refusal is not repeated", func(t *testing.T) {
		server, peer := newWSFailurePeer(t, func(n int) []string {
			if n == 2 {
				return []string{`{"type":"error","error":{"code":"previous_response_not_found","message":"Request blocked."}}`}
			}
			return []string{wsFailureCompleted}
		})
		model := websocketCodexModel(t, server, newTestSource())
		ctx := wsFailureContext(t)
		_, err := model.Generate(ctx, wsFailureCall())
		require.NoError(t, err)
		err = wsFailureRetry(ctx, model, wsFailureCall("next"))
		requireNoReplayWithoutMarker(t, err)
		require.ErrorContains(t, err, "Request blocked.")
		require.EqualValues(t, 2, peer.requests.Load())
	})
	t.Run("recovery is attempted once", func(t *testing.T) {
		server, peer := newWSFailurePeer(t, func(n int) []string {
			if n == 1 {
				return []string{wsFailureCompleted}
			}
			return []string{rejection}
		})
		model := websocketCodexModel(t, server, newTestSource())
		ctx := wsFailureContext(t)
		_, err := model.Generate(ctx, wsFailureCall())
		require.NoError(t, err)
		err = wsFailureRetry(ctx, model, wsFailureCall("next"))
		requireNoReplayWithoutMarker(t, err)
		require.EqualValues(t, 3, peer.requests.Load(), "first, chained, one full recovery, and nothing more")
	})
}

func TestCodexTransportRecordMakesWebSocketAndHTTPTurnsComparable(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })

	server, _ := newWSFailurePeer(t, func(n int) []string {
		if n == 2 {
			return []string{wsChainRejections[0].event}
		}
		return []string{wsFailureCompleted}
	})
	model := websocketCodexModel(t, server, newTestSource())
	ctx := wsFailureContext(t)
	_, err := model.Generate(ctx, wsFailureCall())
	require.NoError(t, err)
	_, err = model.Generate(ctx, wsFailureCall("next"))
	require.NoError(t, err)

	var records []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(logs.String()), "\n") {
		var record map[string]any
		require.NoError(t, json.Unmarshal([]byte(line), &record))
		if record["msg"] == "responses transport exchange" {
			records = append(records, record)
		}
	}
	require.Len(t, records, 2)
	for _, record := range records {
		require.Equal(t, "websocket", record["transport"])
		require.Equal(t, "finished", record["outcome"])
		require.Equal(t, "openai-codex", record["provider"])
		require.NotEmpty(t, record["session_hash"])
		require.NotEqual(t, "codex-ws-session", record["session_hash"], "only the hash of the session is logged")
		require.Contains(t, record, "frame_mode")
		require.Contains(t, record, "frame_wire_bytes")
	}
	require.EqualValues(t, 0, records[0]["chain_recoveries"])
	require.EqualValues(t, 1, records[1]["chain_recoveries"])
	require.Equal(t, "full", records[1]["frame_mode"], "the recovered exchange is reported as the full frame that completed it")
	require.EqualValues(t, 1, records[1]["exchange_seq"], "it ran on the fresh connection")
}

// obsFrameConn doubles a websocket connection carrying FrameAttrs.
type obsFrameConn struct{ attrs []any }

func (c *obsFrameConn) BeginExchange() error                       { return nil }
func (c *obsFrameConn) SendRaw(context.Context, []byte) error      { return nil }
func (c *obsFrameConn) ReceiveRaw(context.Context) ([]byte, error) { return nil, nil }
func (c *obsFrameConn) MarkCompleted() error                       { return nil }
func (c *obsFrameConn) Abort(error) error                          { return nil }
func (c *obsFrameConn) Close() error                               { return nil }
func (c *obsFrameConn) FrameAttrs() []any                          { return c.attrs }

type obsStubConnNoAttrs struct{}

func (obsStubConnNoAttrs) BeginExchange() error                       { return nil }
func (obsStubConnNoAttrs) SendRaw(context.Context, []byte) error      { return nil }
func (obsStubConnNoAttrs) ReceiveRaw(context.Context) ([]byte, error) { return nil, nil }
func (obsStubConnNoAttrs) MarkCompleted() error                       { return nil }
func (obsStubConnNoAttrs) Abort(error) error                          { return nil }
func (obsStubConnNoAttrs) Close() error                               { return nil }

func obsContext(conversation string) context.Context {
	return context.WithValue(context.Background(), cliprovider.SessionIDContextKey, conversation)
}

// Hand trace: with DEBUG disabled, log() still leaves the side note derived
// from the connection's FrameAttrs (websocket, exchange_seq 3, conn_age_ms).
// Mutation revert check: moving the NoteTransport call after the
// `slog.Default().Enabled(ctx, slog.LevelDebug)` early return makes
// `require.True(t, ok)` on TakeTransport fail first.
func TestTransportObservation_NotesSideChannelWithDebugDisabled(t *testing.T) {
	transportnote.ResetTransportNotesForTest()
	t.Cleanup(transportnote.ResetTransportNotesForTest)
	var output bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&output, &slog.HandlerOptions{Level: slog.LevelInfo})))
	t.Cleanup(func() { slog.SetDefault(previous) })
	obs := newTransportObservation("m")
	obs.useWebSocket(&obsFrameConn{attrs: []any{"exchange_seq", 3, "conn_age_ms", int64(12_000)}})
	require.NotContains(t, output.String(), "responses transport exchange", "DEBUG is off, no record")
	obs.log(obsContext("conv-a"))
	note, ok := transportnote.TakeTransport(session.HashID("conv-a"))
	require.True(t, ok, "the side note must be left even with DEBUG disabled")
	require.Equal(t, transportnote.TransportWebSocket, note.Transport)
	require.EqualValues(t, 3, note.ExchangeSeq)
	require.EqualValues(t, 12_000, note.ConnAgeMs)
	require.Empty(t, note.FallbackReason)
	// The websocket attrs come from FrameAttrs: a connection without them
	// leaves no exchange facts.
	obs = newTransportObservation("m")
	obs.useWebSocket(obsStubConnNoAttrs{})
	obs.log(obsContext("conv-a"))
	note, ok = transportnote.TakeTransport(session.HashID("conv-a"))
	require.True(t, ok)
	require.Equal(t, transportnote.TransportWebSocket, note.Transport)
	require.Zero(t, note.ExchangeSeq)
	require.Zero(t, note.ConnAgeMs)
}

// Hand trace: with DEBUG enabled the DEBUG record and the side note carry
// identical transport facts (websocket and http_fallback variants).
// Mutation revert check: if the side note's transport derivation diverges
// from the DEBUG record's (e.g. fallback reason dropped), the
// `require.Equal(t, record["http_fallback_reason"], ...)` comparison below
// fails first.
func TestTransportObservation_SideNoteMatchesDebugRecord(t *testing.T) {
	transportnote.ResetTransportNotesForTest()
	t.Cleanup(transportnote.ResetTransportNotesForTest)
	var output bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&output, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })
	debugRecord := func() map[string]any {
		for _, line := range strings.Split(strings.TrimSpace(output.String()), "\n") {
			var row map[string]any
			require.NoError(t, json.Unmarshal([]byte(line), &row))
			if row["msg"] == "responses transport exchange" {
				return row
			}
		}
		return nil
	}

	obs := newTransportObservation("m")
	obs.useWebSocket(&obsFrameConn{attrs: []any{"exchange_seq", 5, "conn_age_ms", int64(45_000)}})
	obs.log(obsContext("conv-b"))
	record := debugRecord()
	require.NotNil(t, record)
	note, ok := transportnote.TakeTransport(session.HashID("conv-b"))
	require.True(t, ok)
	require.Equal(t, record["transport"], note.Transport)
	require.Equal(t, record["session_hash"], session.HashID("conv-b"))
	require.EqualValues(t, record["exchange_seq"], note.ExchangeSeq)
	require.EqualValues(t, record["conn_age_ms"], note.ConnAgeMs)

	output.Reset()
	obs = newTransportObservation("m")
	obs.useHTTP(fallbackAcquire)
	obs.log(obsContext("conv-c"))
	record = debugRecord()
	require.NotNil(t, record)
	note, ok = transportnote.TakeTransport(session.HashID("conv-c"))
	require.True(t, ok)
	require.Equal(t, transportnote.TransportHTTPFallback, note.Transport)
	require.Equal(t, record["http_fallback_reason"], note.FallbackReason)
	require.Equal(t, "acquire_failed", note.FallbackReason)
	require.Zero(t, note.ExchangeSeq)

	// Plain HTTP without a fallback reason stays "http".
	output.Reset()
	obs = newTransportObservation("m")
	obs.log(obsContext("conv-d"))
	record = debugRecord()
	require.NotNil(t, record)
	note, ok = transportnote.TakeTransport(session.HashID("conv-d"))
	require.True(t, ok)
	require.Equal(t, transportnote.TransportHTTP, note.Transport)
	require.Empty(t, note.FallbackReason)
}

// Hand trace (title pollution): titlegen's PrepareStep marks the call ctx
// with cliprovider.TitleGenerationContextKey; the codex websocket path is
// already disabled for it (streamWebSocketOnce), so the observation stays
// plain HTTP — and log() used to publish that HTTP note for the SAME
// session hash the real turn uses, clobbering its websocket note. The fix
// skips only noteTransport for title ctx; the DEBUG record is unchanged.
//
// Mutation revert check: deleting the TitleGenerationContextKey guard in
// transportObservation.log (i.e. restoring the unconditional
// `o.noteTransport(sessionHash)`) makes this test's FIRST assertion
// `require.False(t, ok)` (the title-context log must leave no note) fail —
// the later normal-turn assertion still passes, so the failing line points
// at the guard, not the fixture.
func TestTransportObservation_TitleContextLeavesNoSideNoteNormalTurnStillDoes(t *testing.T) {
	transportnote.ResetTransportNotesForTest()
	t.Cleanup(transportnote.ResetTransportNotesForTest)
	var output bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&output, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })
	debugRecordPresent := func() bool {
		for _, line := range strings.Split(strings.TrimSpace(output.String()), "\n") {
			var row map[string]any
			require.NoError(t, json.Unmarshal([]byte(line), &row))
			if row["msg"] == "responses transport exchange" {
				return true
			}
		}
		return false
	}

	// A title-context call: no note, but the DEBUG record is preserved exactly.
	output.Reset()
	titleObs := newTransportObservation("m")
	titleCtx := context.WithValue(obsContext("conv-title"), cliprovider.TitleGenerationContextKey, true)
	titleObs.log(titleCtx)
	_, ok := transportnote.TakeTransport(session.HashID("conv-title"))
	require.False(t, ok, "a title-context obs.log must not publish a transport note for the session")
	require.True(t, debugRecordPresent(), "the DEBUG record must still be emitted for title context")

	// A normal turn context on the same session hash still publishes its note.
	output.Reset()
	turnObs := newTransportObservation("m")
	turnObs.useWebSocket(&obsFrameConn{attrs: []any{"exchange_seq", 2}})
	turnObs.log(obsContext("conv-title"))
	note, ok := transportnote.TakeTransport(session.HashID("conv-title"))
	require.True(t, ok, "a normal turn context must still leave the transport note")
	require.Equal(t, transportnote.TransportWebSocket, note.Transport)
	require.True(t, debugRecordPresent())
}
