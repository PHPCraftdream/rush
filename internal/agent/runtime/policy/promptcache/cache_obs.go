package promptcache

import (
	"sync"
	"time"

	"charm.land/fantasy"
)

// A plain fantasy.Usage loses field presence. Only the native Codex decoder
// currently forwards typed evidence that this response actually reported zero.
// Profiles/capability and metadata belonging to another provider prove nothing.
// Providers that can prove an explicit zero implement the interface below on
// their metadata type, so this package needs no provider import and no
// mutable hook.

// explicitZeroEvidence is implemented by a provider's metadata type that can
// prove an explicitly reported zero cache read (Codex UsageMetadata).
type explicitZeroEvidence interface {
	ReportsExplicitZeroCacheRead() bool
}

func ObservedCacheReadTokens(usage fantasy.Usage, estimated bool, provider string, metadata fantasy.ProviderMetadata) *int64 {
	if estimated || usage.CacheReadTokens < 0 {
		return nil
	}
	if usage.CacheReadTokens > 0 {
		value := usage.CacheReadTokens
		return &value
	}
	if observed, ok := metadata[provider].(explicitZeroEvidence); ok && observed.ReportsExplicitZeroCacheRead() {
		zero := int64(0)
		return &zero
	}
	return nil
}

// A request whose provider-reported cache read is below cacheMissRatioPercent of
// its prompt, on a prompt of at least cacheMissMinPromptTokens, is logged once
// as a miss together with what changed since the previous request of the same
// session. The log line answers the one question usage counters cannot: did we
// send a different prefix, or did the provider drop a prefix we kept stable.
const (
	CacheMissMinPromptTokens = 20_000
	CacheMissRatioPercent    = 30
	CacheObsMaxSessions      = 512
)

// CacheRequestObs is what the next request of a session is compared with.
type CacheRequestObs struct {
	Prefix  string
	Tools   string
	Model   string
	Digests []string
	Kinds   []string
	Roles   []string
	// Descriptors are parallel to digests and populated in the diagnostic pass.
	Descriptors []CacheMessageDescriptor
	At          time.Time
}

// NewCacheRequestObs captures a prepared request and the time its usage was observed.
// observedAt is deliberately distinct from the request's preparation time.
func NewCacheRequestObs(d CachePreparedDiagnostic, model string, observedAt time.Time) *CacheRequestObs {
	return &CacheRequestObs{Prefix: d.PrefixFingerprint, Tools: d.ToolsFingerprint, Model: model, Digests: d.MessageDigests, Kinds: d.MessageKinds, Roles: d.MessageRoles, Descriptors: d.MessageDescriptors, At: observedAt}
}

// CacheIdleSeconds reports seconds between the next request's preparation and
// the previous request's usage observation. The bool is false without history.
func CacheIdleSeconds(preparedAt time.Time, prev *CacheRequestObs) (int64, bool) {
	if prev == nil {
		return 0, false
	}
	return int64(preparedAt.Sub(prev.At).Seconds()), true
}

var CacheObs = struct {
	mu   sync.Mutex
	last map[string]*CacheRequestObs
}{last: map[string]*CacheRequestObs{}}

// Causes reported by ClassifyCacheMiss.
const (
	CacheMissFirstRequest    = "first_request_in_process"
	CacheMissModelChanged    = "model_changed"
	CacheMissPrefixChanged   = "system_prefix_changed"
	CacheMissToolsChanged    = "tools_changed"
	CacheMissHistoryChanged  = "history_rewritten"
	CacheMissTailOnlyRewrite = "tail_only_rewrite"
	CacheMissProviderSide    = "prefix_and_history_unchanged_provider_expiry_or_eviction"
)

// CommonPrefixLen is the number of leading equal elements of a and b.
func CommonPrefixLen(a, b []string) int {
	n := min(len(a), len(b))
	i := 0
	for i < n && a[i] == b[i] {
		i++
	}
	return i
}

// ClassifyCacheMiss names the first reason the request cur could not reuse the
// cache of prev, and the number of leading messages the two share. When
// prefix, tools, and model are equal and the differences are confined to the
// last at most two previous-request digest positions — with the current history
// also differing at that position, i.e. not a pure truncation — the cause is
// tail_only_rewrite; truncation and every other history difference stay
// history_rewritten.
func ClassifyCacheMiss(prev, cur *CacheRequestObs) (cause string, common int) {
	if prev == nil {
		return CacheMissFirstRequest, 0
	}
	common = CommonPrefixLen(prev.Digests, cur.Digests)
	switch {
	case prev.Model != cur.Model:
		return CacheMissModelChanged, common
	case prev.Prefix != cur.Prefix:
		return CacheMissPrefixChanged, common
	case prev.Tools != cur.Tools:
		return CacheMissToolsChanged, common
	case common < len(prev.Digests) && common < len(cur.Digests) && len(prev.Digests)-common <= 2:
		// Differences confined to the last one or two previous-request digest
		// positions, where the current history has a message at the first
		// differing position, are the ephemeral rewritten tail — not a rewrite
		// of the shared history and not a truncation of it.
		return CacheMissTailOnlyRewrite, common
	case common < len(prev.Digests):
		return CacheMissHistoryChanged, common
	}
	return CacheMissProviderSide, common
}

// SwapCacheObs stores cur for the session and returns the previous one. The map
// is bounded: past CacheObsMaxSessions the oldest entry goes.
func SwapCacheObs(sessionHash string, cur *CacheRequestObs) *CacheRequestObs {
	CacheObs.mu.Lock()
	defer CacheObs.mu.Unlock()
	prev := CacheObs.last[sessionHash]
	CacheObs.last[sessionHash] = cur
	if len(CacheObs.last) > CacheObsMaxSessions {
		oldestKey := ""
		var oldest time.Time
		for k, v := range CacheObs.last {
			if k == sessionHash {
				continue
			}
			if oldestKey == "" || v.At.Before(oldest) {
				oldestKey, oldest = k, v.At
			}
		}
		delete(CacheObs.last, oldestKey)
	}
	return prev
}

// ResetCacheObsForTest clears the observation map (test seam).
func ResetCacheObsForTest() {
	CacheObs.mu.Lock()
	CacheObs.last = map[string]*CacheRequestObs{}
	CacheObs.mu.Unlock()
}

// CacheObsSessions reports the number of tracked sessions (test seam).
func CacheObsSessions() int {
	CacheObs.mu.Lock()
	defer CacheObs.mu.Unlock()
	return len(CacheObs.last)
}

// MessageCount is the number of message digests of the observation; a nil
// observation (a session's first request) has none.
func (o *CacheRequestObs) MessageCount() int {
	if o == nil {
		return 0
	}
	return len(o.Digests)
}
