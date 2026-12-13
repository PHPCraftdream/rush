package promptcache

import (
	"log/slog"
	"time"

	"charm.land/fantasy"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/policy/transportnote"
)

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
	Transport    transportnote.TransportObs
	HasTransport bool
	PromptTokens int64
	CachedTokens int64
	Evidence     string
}

// LogCacheRequest emits one structured INFO `agent: cache request` line. It
// carries no prompt or message content: session hash, model, idle seconds when
// known, transport facts, and the provider-reported token counters.
func LogCacheRequest(l CacheRequestLog) {
	transport := transportnote.TransportHTTP
	attrs := []any{"session_hash", l.SessionHash, "model", l.Model}
	if idle, ok := CacheIdleSeconds(l.PreparedAt, l.Prev); ok {
		attrs = append(attrs, "idle_s", idle)
	}
	if l.HasTransport && l.Transport.Transport != "" {
		transport = l.Transport.Transport
	}
	attrs = append(attrs, "transport", transport)
	if l.HasTransport && l.Transport.Transport == transportnote.TransportWebSocket {
		fieldMode := l.Transport.FrameMode
		if fieldMode == transportnote.FrameModeFull || fieldMode == transportnote.FrameModeDelta {
			attrs = append(attrs, "frame_mode", fieldMode)
		}
		if fieldMode == transportnote.FrameModeDelta {
			attrs = append(attrs, "delta_items", l.Transport.DeltaItems)
		}
	}
	if l.HasTransport {
		// exchange_seq and conn_age_ms locate the request within the websocket
		// session; the first exchange is sequence 1 and a brand-new connection
		// reports conn_age_ms near zero — facts, not missing values.
		if l.Transport.Transport == transportnote.TransportWebSocket {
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

// CacheMissLog is one below-threshold cache read for the INFO miss line. For
// history-difference causes (history_rewritten or tail_only_rewrite), when both
// the prev and current descriptors exist for the differing index, the emitted
// record extends the legacy locator attrs with descriptor-derived fields
// described below; if either descriptor is absent, only the legacy fields are
// emitted, and for the non-history cause the record is intentionally
// byte-identical to the legacy base record.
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
	// Cur and Prev carry the observation pair; when the cause is a history
	// difference (history_rewritten or tail_only_rewrite), rewrite_depth
	// (previous message count minus the common prefix) and first_diff_idx are
	// always emitted — for truncation (cur shorter than prev) those two are the
	// only ones — while otherwise first_diff_role and first_diff_kind complete
	// the legacy four locator attrs, plus, when both message descriptors exist
	// for the differing position, optional descriptor-derived first_diff_field /
	// first_diff_old / first_diff_new attrs. They never carry content.
	Cur, Prev *CacheRequestObs
}

// cacheMissHistoryAttrs builds the history first-difference attributes.
// Truncation emits only rewrite_depth and first_diff_idx. If both message descriptors
// exist, the CLOSED first_diff_field set is the constants above and the old/new
// shapes are strictly descriptor-derived (never message content or IDs).
func cacheMissHistoryAttrs(cause string, cur, prev *CacheRequestObs, common int) []any {
	if cause != CacheMissHistoryChanged && cause != CacheMissTailOnlyRewrite {
		return nil
	}
	if prev == nil || cur == nil || common >= len(prev.Digests) {
		return nil
	}
	if common >= len(cur.Digests) {
		return []any{"rewrite_depth", len(prev.Digests) - common, "first_diff_idx", common}
	}
	role, kind := "", "unknown"
	if common < len(cur.Roles) {
		role = cur.Roles[common]
	}
	if common < len(cur.Kinds) {
		kind = cur.Kinds[common]
	}
	attrs := []any{"rewrite_depth", len(prev.Digests) - common, "first_diff_idx", common, "first_diff_role", role, "first_diff_kind", kind}
	if common < len(prev.Descriptors) && common < len(cur.Descriptors) {
		field, oldShape, newShape := cacheFirstDescriptorDiff(prev.Descriptors[common], cur.Descriptors[common])
		attrs = append(attrs, "first_diff_field", field, "first_diff_old", oldShape, "first_diff_new", newShape)
	}
	return attrs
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
	attrs = append(attrs, cacheMissHistoryAttrs(l.Cause, l.Cur, l.Prev, l.Common)...)
	slog.Info("agent: prompt cache miss", attrs...)
}
