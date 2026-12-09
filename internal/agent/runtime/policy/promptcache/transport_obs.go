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
	if l.HasTransport {
		// A websocket note always carries both counters: a known zero (first
		// exchange, brand-new connection) is a fact, not a missing one.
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
	// Cur and Prev carry the observation pair; when the cause is a history
	// difference (history_rewritten or tail_only_rewrite), four attributes locate
	// the first difference: rewrite_depth (previous message count minus the
	// common prefix), first_diff_idx, first_diff_role, and first_diff_kind. They
	// never carry content.
	Cur, Prev *CacheRequestObs
}

// cacheMissHistoryAttrs builds the four first-difference attributes for a
// history-difference cause (history_rewritten or tail_only_rewrite); nil for
// any other cause or when the history does not actually differ (no previous
// request, the previous request's digests are a pure prefix of the current
// ones). A truncated current history keeps depth and index but never invents a
// role or kind.
func cacheMissHistoryAttrs(cause string, cur, prev *CacheRequestObs, common int) []any {
	if cause != CacheMissHistoryChanged && cause != CacheMissTailOnlyRewrite {
		return nil
	}
	if prev == nil || cur == nil || common >= len(prev.Digests) {
		return nil
	}
	if common >= len(cur.Digests) {
		// Truncation (for example compaction): depth and index are known, the
		// current message at the index does not exist.
		return []any{"rewrite_depth", len(prev.Digests) - common, "first_diff_idx", common}
	}
	role, kind := "", "unknown"
	if common < len(cur.Roles) {
		role = cur.Roles[common]
	}
	if common < len(cur.Kinds) {
		kind = cur.Kinds[common]
	}
	return []any{
		"rewrite_depth", len(prev.Digests) - common,
		"first_diff_idx", common,
		"first_diff_role", role,
		"first_diff_kind", kind,
	}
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
