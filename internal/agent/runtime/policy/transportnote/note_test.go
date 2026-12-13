package transportnote

import (
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// Table test for the side-channel behavioral contract. Each case's first
// failing assertion and revert-check mutation are named in its entry.
// Hand trace (note/take): NoteTransport stores; TakeTransport returns the
// value and clears the entry, so the second Take reports false.
// Hand trace (eviction): fill to the cap, then note one new session; exactly
// one oldest other entry is evicted and the cap holds.
// Hand trace (survivor): at the cap, re-noting an existing session with a
// newer At keeps that session and evicts the oldest other one.
// Hand trace (reset): after Reset the map is empty; a Take reports false.
func TestTransportNotes_BehaviorTable(t *testing.T) {
	for _, tc := range []struct {
		name string
		run  func(t *testing.T)
	}{
		{
			// Mutation revert check: if TakeTransport stops deleting, the
			// second `require.False` below fails first.
			name: "note take clears, unknown misses",
			run: func(t *testing.T) {
				note := TransportObs{Transport: TransportWebSocket, ExchangeSeq: 3, ConnAgeMs: 12_000, At: time.Unix(5, 0)}
				_, ok := TakeTransport("missing")
				require.False(t, ok, "an unknown session has no side note")
				NoteTransport("s", note)
				got, ok := TakeTransport("s")
				require.True(t, ok)
				require.Equal(t, note, got)
				_, ok = TakeTransport("s")
				require.False(t, ok, "a consumed note must not be handed to a later request")
			},
		},
		{
			// Mutation revert check: removing the eviction branch in
			// NoteTransport makes `require.LessOrEqual(sessions, cap)` fail
			// first.
			name: "bounded eviction drops the oldest other entry",
			run: func(t *testing.T) {
				for i := 0; i < MaxSessions; i++ {
					NoteTransport("k"+strconv.Itoa(i), TransportObs{At: time.Unix(int64(i), 0)})
				}
				NoteTransport("fresh", TransportObs{At: time.Unix(10_000, 0)})
				require.LessOrEqual(t, TransportNotesSessions(), MaxSessions, "the map must stay capped")
				got, ok := TakeTransport("fresh")
				require.True(t, ok, "the session being written is never the eviction victim")
				require.Equal(t, TransportObs{At: time.Unix(10_000, 0)}, got)
				_, ok = TakeTransport("k0")
				require.False(t, ok, "the oldest prior entry was evicted")
			},
		},
		{
			// Mutation revert check: if the eviction loop stops skipping the
			// written session (drops `if k == sessionHash`), "survivor" is
			// evicted and `require.True(t, ok)` on its Take fails first.
			name: "session being written survives eviction",
			run: func(t *testing.T) {
				// The map is full, so writing a NEW key triggers the eviction
				// pass; the written session carries the oldest At of all, so
				// only the skip of the written key keeps it alive.
				for i := 0; i < MaxSessions; i++ {
					NoteTransport("k"+strconv.Itoa(i), TransportObs{At: time.Unix(int64(i+2), 0)})
				}
				NoteTransport("survivor", TransportObs{Transport: TransportWebSocket, ExchangeSeq: 7, At: time.Unix(1, 0)})
				got, ok := TakeTransport("survivor")
				require.True(t, ok, "the session just written must survive the eviction pass")
				require.EqualValues(t, 7, got.ExchangeSeq)
				_, ok = TakeTransport("k0")
				require.False(t, ok, "the oldest other entry went instead")
				require.Equal(t, MaxSessions-1, TransportNotesSessions())
			},
		},
		{
			// Mutation revert check: if ResetTransportNotesForTest stops
			// reassigning the map, `require.False` after reset fails first
			// (a leftover note is still returned).
			name: "reset seam clears every note",
			run: func(t *testing.T) {
				NoteTransport("left", TransportObs{})
				ResetTransportNotesForTest()
				_, ok := TakeTransport("left")
				require.False(t, ok, "reset must clear every side note")
				require.Equal(t, 0, TransportNotesSessions())
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ResetTransportNotesForTest()
			t.Cleanup(ResetTransportNotesForTest)
			tc.run(t)
		})
	}
}

// Hand trace: many goroutines note and take distinct keys plus one shared
// key; the run must complete without a race or a lost cap. Mutation revert
// check: removing the mutex (unguarded map) fails `go test -race` in this
// test first (concurrent map write detection), before any value assertion.
func TestTransportNotes_ConcurrentNoteTakeSafe(t *testing.T) {
	ResetTransportNotesForTest()
	t.Cleanup(ResetTransportNotesForTest)
	var wg sync.WaitGroup
	for w := 0; w < 8; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < 200; i++ {
				key := "w" + strconv.Itoa(w) + "-" + strconv.Itoa(i)
				NoteTransport(key, TransportObs{Transport: TransportHTTP, At: time.Unix(int64(i), 0)})
				if _, ok := TakeTransport(key); !ok {
					t.Errorf("note must be visible to the immediate take of the same goroutine")
					return
				}
				NoteTransport("shared", TransportObs{ExchangeSeq: int64(i)})
				TakeTransport("shared")
			}
		}(w)
	}
	wg.Wait()
	require.LessOrEqual(t, TransportNotesSessions(), MaxSessions)
}

// Hand trace: after Reset the map is empty; a Take reports false. Mutation
// revert check: if ResetTransportNotesForTest stops reassigning the map, the
// require.False after reset fails first (a leftover note is still returned).
// (Covered by the "reset seam clears every note" table case above.)

// Hand trace: FrameCounter reads int and int64 values by key and zero for a
// missing key or wrong type; TransportObsFromFrameAttrs picks exchange_seq
// and conn_age_ms with the websocket transport. Mutation revert check: if
// TransportObsFromFrameAttrs stops reading conn_age_ms, the
// `require.EqualValues(t, 12000, note.ConnAgeMs)` assertion fails first.
func TestTransportObsFromFrameAttrs(t *testing.T) {
	attrs := []any{"exchange_seq", 3, "conn_age_ms", int64(12_000), "frame_mode", "full"}
	full := TransportObsFromFrameAttrs(attrs, time.Unix(2, 0))
	require.Equal(t, TransportWebSocket, full.Transport)
	require.EqualValues(t, 3, full.ExchangeSeq)
	require.EqualValues(t, 12_000, full.ConnAgeMs)
	require.Equal(t, FrameModeFull, full.FrameMode)
	require.Equal(t, time.Unix(2, 0), full.At)
	require.Zero(t, FrameCounter(attrs, "absent"))
	require.Zero(t, FrameCounter([]any{"exchange_seq", "3"}, "exchange_seq"), "a non-numeric value reads as zero")
	require.Zero(t, FrameCounter([]any{"exchange_seq"}, "exchange_seq"), "a dangling key reads as zero")
	require.Zero(t, full.DeltaItems)
	delta := TransportObsFromFrameAttrs([]any{"frame_mode", "delta", "wire_items", 2}, time.Unix(3, 0))
	require.Equal(t, FrameModeDelta, delta.FrameMode)
	require.EqualValues(t, 2, delta.DeltaItems)
	fallback := TransportObs{Transport: TransportHTTPFallback, FrameMode: FrameModeDelta, DeltaItems: 2}
	require.Equal(t, TransportHTTPFallback, fallback.Transport)
	// Unknown websocket attrs do not open the vocabulary; the mode is absent.
	unknown := TransportObsFromFrameAttrs([]any{"frame_mode", "reconnect"}, time.Unix(4, 0))
	require.Empty(t, unknown.FrameMode)
}
