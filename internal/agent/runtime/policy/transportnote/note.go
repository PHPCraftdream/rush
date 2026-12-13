// Package transportnote is the bounded per-session side channel through which
// a provider transport leaves the facts of its latest streaming exchange
// (socket reuse, connection age, fallback reason) for the agent's INFO cache
// request line to join with the usage of the same request. It imports only
// the standard library, so transports and the agent can share it without an
// import cycle through the configuration package.
package transportnote

import (
	"sync"
	"time"
)

// MaxSessions bounds the number of tracked sessions, like the cache
// observations of the promptcache package.
const MaxSessions = 512

// Transport names carried by TransportObs and the INFO cache request line.
const (
	TransportWebSocket    = "websocket"
	TransportHTTPFallback = "http_fallback"
	TransportHTTP         = "http"
)

// Frame modes carried by websocket transport notes. They are the actual
// frame choices made by the websocket frame planner.
const (
	FrameModeFull  = "full"
	FrameModeDelta = "delta"
)

// TransportObs is the per-request transport side note a provider leaves while
// handling one exchange, so the agent's cache usage line can join the cache
// outcome with the transport facts of the same request.
type TransportObs struct {
	Transport      string
	ExchangeSeq    int64
	ConnAgeMs      int64
	FallbackReason string
	FrameMode      string
	DeltaItems     int64
	At             time.Time
}

// transportNotes mirrors CacheObs: one mutex, one bounded map keyed by session
// hash, drop-oldest past the cap but never the session being written.
var transportNotes = struct {
	mu    sync.Mutex
	sides map[string]TransportObs
}{sides: map[string]TransportObs{}}

// NoteTransport stores the transport side note for a session. The map is
// bounded: past MaxSessions the oldest entry goes, never the one just
// written.
func NoteTransport(sessionHash string, t TransportObs) {
	transportNotes.mu.Lock()
	defer transportNotes.mu.Unlock()
	transportNotes.sides[sessionHash] = t
	if len(transportNotes.sides) > MaxSessions {
		oldestKey := ""
		var oldest time.Time
		for k, v := range transportNotes.sides {
			if k == sessionHash {
				continue
			}
			if oldestKey == "" || v.At.Before(oldest) {
				oldestKey, oldest = k, v.At
			}
		}
		delete(transportNotes.sides, oldestKey)
	}
}

// TakeTransport consumes the session's transport side note. The second result
// is false when no note was left, and the note is removed either way so a
// later request of the same session cannot inherit these facts.
func TakeTransport(sessionHash string) (TransportObs, bool) {
	transportNotes.mu.Lock()
	defer transportNotes.mu.Unlock()
	t, ok := transportNotes.sides[sessionHash]
	delete(transportNotes.sides, sessionHash)
	return t, ok
}

// ResetTransportNotesForTest clears the side note map (test seam).
func ResetTransportNotesForTest() {
	transportNotes.mu.Lock()
	transportNotes.sides = map[string]TransportObs{}
	transportNotes.mu.Unlock()
}

// TransportNotesSessions reports the number of tracked sessions (test seam).
func TransportNotesSessions() int {
	transportNotes.mu.Lock()
	defer transportNotes.mu.Unlock()
	return len(transportNotes.sides)
}

// FrameCounter reads an integer log attr from a FrameAttrs-style slice. A
// missing key or an unexpected value type reads as zero.
func FrameCounter(attrs []any, key string) int64 {
	for i := 0; i+1 < len(attrs); i += 2 {
		if k, _ := attrs[i].(string); k != key {
			continue
		}
		switch v := attrs[i+1].(type) {
		case int64:
			return v
		case int:
			return int64(v)
		}
	}
	return 0
}

// TransportObsFromFrameAttrs builds the websocket side note from a
// FrameAttrs() slice, extracting exchange_seq, conn_age_ms, actual full/delta
// frame mode, and delta-only item count.
func TransportObsFromFrameAttrs(attrs []any, at time.Time) TransportObs {
	mode := ""
	for i := 0; i+1 < len(attrs); i += 2 {
		key, _ := attrs[i].(string)
		value, _ := attrs[i+1].(string)
		if key == "frame_mode" && (value == FrameModeFull || value == FrameModeDelta) {
			mode = value
			break
		}
	}
	deltaItems := int64(0)
	if mode == FrameModeDelta {
		deltaItems = FrameCounter(attrs, "delta_items")
		if deltaItems == 0 {
			deltaItems = FrameCounter(attrs, "wire_items")
		}
	}
	return TransportObs{
		Transport:   TransportWebSocket,
		ExchangeSeq: FrameCounter(attrs, "exchange_seq"),
		ConnAgeMs:   FrameCounter(attrs, "conn_age_ms"),
		FrameMode:   mode,
		DeltaItems:  deltaItems,
		At:          at,
	}
}
