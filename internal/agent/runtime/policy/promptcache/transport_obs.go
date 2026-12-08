package promptcache

import (
	"log/slog"
	"sync"
	"time"

	"charm.land/fantasy"
)

// Transport names carried by TransportObs and the INFO cache request line.
const (
	TransportWebSocket    = "websocket"
	TransportHTTPFallback = "http_fallback"
	TransportHTTP         = "http"
)

// TransportObs is the per-request transport side note a provider leaves while
// handling one exchange, so the agent's cache usage line can join the cache
// outcome with the transport facts of the same request.
type TransportObs struct {
	Transport      string
	ExchangeSeq    int64
	ConnAgeMs      int64
	FallbackReason string
	At             time.Time
}

// transportNotes mirrors CacheObs: one mutex, one bounded map keyed by session
// hash, drop-oldest past the cap but never the session being written.
var transportNotes = struct {
	mu    sync.Mutex
	sides map[string]TransportObs
}{sides: map[string]TransportObs{}}

// NoteTransport stores the transport side note for a session. The map is
// bounded: past CacheObsMaxSessions the oldest entry goes, never the one just
// written.
func NoteTransport(sessionHash string, t TransportObs) {
	transportNotes.mu.Lock()
	defer transportNotes.mu.Unlock()
	transportNotes.sides[sessionHash] = t
	if len(transportNotes.sides) > CacheObsMaxSessions {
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
// FrameAttrs() slice, extracting exchange_seq and conn_age_ms.
func TransportObsFromFrameAttrs(attrs []any, at time.Time) TransportObs {
	return TransportObs{
		Transport:   TransportWebSocket,
		ExchangeSeq: FrameCounter(attrs, "exchange_seq"),
		ConnAgeMs:   FrameCounter(attrs, "conn_age_ms"),
		At:          at,
	}
}

// Cache evidence labels for the INFO cache request line: a positive provider-
// reported cache read is "reported"; a zero read proven explicit by the
// provider's metadata is "explicit_zero"; any other zero read (the field was
// omitted or no native evidence exists) is "unreported_zero".
const (
	CacheEvidenceReported       = "reported"
	CacheEvidenceExplicitZero   = "explicit_zero"
	CacheEvidenceUnreportedZero = "unreported_zero"
)

// CacheEvidence classifies one usage observation for the cache request line:
// the evidence label and the cached token count the line may report. Estimated
// usage proves nothing and gets an empty label, so the caller stays silent.
func CacheEvidence(usage fantasy.Usage, estimated bool, provider string, metadata fantasy.ProviderMetadata) (string, int64) {
	if estimated {
		return "", 0
	}
	if observed := ObservedCacheReadTokens(usage, false, provider, metadata); observed != nil {
		if *observed > 0 {
			return CacheEvidenceReported, *observed
		}
		return CacheEvidenceExplicitZero, 0
	}
	return CacheEvidenceUnreportedZero, 0
}

// ProviderName reports a model's provider id; a nil model has none.
func ProviderName(model fantasy.LanguageModel) string {
	if model == nil {
		return ""
	}
	return model.Provider()
}

// CacheRequestLog is one provider-reported cache usage observation joined with
// the transport facts of the same request, for the INFO cache request line.
// PreparedAt/Prev feed idle_s; both stay zero when no cache-miss bookkeeping
// exists (empty diagnostic), and then idle_s is omitted.
type CacheRequestLog struct {
	SessionHash  string
	Model        string
	PreparedAt   time.Time
	Prev         *CacheRequestObs
	Transport    TransportObs
	HasTransport bool
	PromptTokens int64
	CachedTokens int64
	Evidence     string
}

// LogCacheRequest emits one structured INFO `agent: cache request` line. It
// carries no prompt or message content: session hash, model, idle seconds when
// known, transport facts, and the provider-reported token counters.
func LogCacheRequest(l CacheRequestLog) {
	transport := TransportHTTP
	attrs := []any{"session_hash", l.SessionHash, "model", l.Model}
	if idle, ok := CacheIdleSeconds(l.PreparedAt, l.Prev); ok {
		attrs = append(attrs, "idle_s", idle)
	}
	if l.HasTransport && l.Transport.Transport != "" {
		transport = l.Transport.Transport
	}
	attrs = append(attrs, "transport", transport)
	if l.HasTransport {
		// A websocket note always carries both counters: a known zero (first
		// exchange, brand-new connection) is a fact, not a missing one.
		if l.Transport.Transport == TransportWebSocket {
			attrs = append(attrs, "exchange_seq", l.Transport.ExchangeSeq, "conn_age_ms", l.Transport.ConnAgeMs)
		}
		if l.Transport.FallbackReason != "" {
			attrs = append(attrs, "fallback_reason", l.Transport.FallbackReason)
		}
	}
	cachedPct := int64(0)
	if l.PromptTokens > 0 {
		cachedPct = l.CachedTokens * 100 / l.PromptTokens
	}
	attrs = append(attrs, "cache_evidence", l.Evidence,
		"prompt_tokens", l.PromptTokens, "cached_tokens", l.CachedTokens, "cached_pct", cachedPct)
	slog.Info("agent: cache request", attrs...)
}

// CacheMissLog is one below-threshold cache read for the INFO miss line; the
// emitted record is identical to the one the agent emitted before transport
// facts were joined into a separate line.
type CacheMissLog struct {
	SessionHash  string
	Model        string
	PromptTokens int64
	CachedTokens int64
	Cause        string
	Messages     int
	Common       int
	Idle         int64
	IdleKnown    bool
	PrevMessages int
}

// LogCacheMiss emits the INFO `agent: prompt cache miss` record.
func LogCacheMiss(l CacheMissLog) {
	attrs := []any{
		"session_hash", l.SessionHash, "model", l.Model,
		"prompt_tokens", l.PromptTokens, "cached_tokens", l.CachedTokens,
		"cause", l.Cause, "messages", l.Messages, "common_prefix_messages", l.Common,
	}
	if l.IdleKnown {
		attrs = append(attrs, "idle_s", l.Idle, "prev_messages", l.PrevMessages)
	}
	slog.Info("agent: prompt cache miss", attrs...)
}
