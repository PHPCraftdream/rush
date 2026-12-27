package catalogsrc

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"charm.land/catwalk/pkg/catwalk"
	"charm.land/catwalk/pkg/embedded"
)

// providerCacheTTL is how long a previously-fetched providers.json on
// disk is considered fresh enough to short-circuit the network call.
// Override with RUSH_PROVIDER_CACHE_TTL (e.g. "1h", "0s" to always
// re-fetch). Default chosen so a workstation that runs `rush models
// show` 50 times a day doesn't pay 50× 3s = ~2.5 minutes of latency
// over the day — refreshes happen at most once per 24h.
//
// Fork patch (orchestrator UX): bug 3 from the 2026-05-17 audit
// feedback. See CHANGELOG.fork.md (Section 4.J).
const defaultProviderCacheTTL = 24 * time.Hour

func providerCacheTTL() time.Duration {
	if v := os.Getenv("RUSH_PROVIDER_CACHE_TTL"); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			return d
		}
	}
	return defaultProviderCacheTTL
}

// providerCacheOnly reports whether provider syncers should operate in
// cache-only mode: read the on-disk cache (or fall back to embedded
// providers when no cache exists) and NEVER hit the network or write
// the cache. Opt-in via RUSH_PROVIDER_CACHE_ONLY=1.
//
// Fork patch (orchestrator UX): `rush models list` sets this so a
// read-only listing does not produce "Fetching Hyper provider" /
// "Fetching providers from Catwalk" log lines or provider cache writes
// as a side effect. Use `rush models list --refresh` (which clears
// this and forces RUSH_PROVIDER_CACHE_TTL=0) to force a network
// refresh.
func providerCacheOnly() bool {
	v := os.Getenv("RUSH_PROVIDER_CACHE_ONLY")
	if v == "" {
		return false
	}
	b, _ := strconv.ParseBool(v)
	return b
}

// providerNetworkUpdate reports whether the downloaded provider catalog
// (Catwalk + Hyper) may hit the network at all. OFF by default: without
// it the syncers serve the embedded release catalog (or the on-disk
// cache when one exists from a prior opt-in run). Opt-in via
// RUSH_PROVIDER_NETWORK_UPDATE=1 in the real process environment; the
// config's disable_provider_auto_update stays a hard off that wins.
func providerNetworkUpdate() bool {
	v := os.Getenv("RUSH_PROVIDER_NETWORK_UPDATE")
	if v == "" {
		return false
	}
	b, _ := strconv.ParseBool(v)
	return b
}

type catwalkClient interface {
	GetProviders(context.Context, string) ([]catwalk.Provider, error)
}

var _ syncer[[]catwalk.Provider] = (*catwalkSync)(nil)

type catwalkSync struct {
	once       sync.Once
	result     []catwalk.Provider
	cache      cache[[]catwalk.Provider]
	client     catwalkClient
	autoupdate bool
	init       atomic.Bool
}

func (s *catwalkSync) Init(client catwalkClient, path string, autoupdate bool) {
	s.client = client
	s.cache = NewCache[[]catwalk.Provider](path)
	s.autoupdate = autoupdate
	s.init.Store(true)
}

func (s *catwalkSync) Get(ctx context.Context) ([]catwalk.Provider, error) {
	if !s.init.Load() {
		panic("called Get before Init")
	}

	var throwErr error
	s.once.Do(func() {
		cached, etag, cachedErr := s.cache.Get()
		if len(cached) == 0 || cachedErr != nil {
			// if cached file is empty, default to embedded providers
			cached = embedded.GetAll()
		}

		// Offline mode: without network update (RUSH_PROVIDER_NETWORK_UPDATE
		// unset or RUSH_DISABLE_PROVIDER_AUTO_UPDATE set) or in cache-only
		// mode (RUSH_PROVIDER_CACHE_ONLY), serve the on-disk cache when one
		// exists — including one filled by `rush update-providers` — and
		// never call the network client or rewrite the cache.
		if !s.autoupdate || providerCacheOnly() {
			slog.Debug("Catwalk providers offline mode, skipping fetch", "cached", len(cached))
			s.result = cached
			return
		}

		// Fork patch (orchestrator UX): skip the HTTP call when the
		// on-disk cache is younger than providerCacheTTL. Saves ~1.5s
		// per `rush models show` after the first call of the day.
		if age, ageErr := s.cache.Age(); ageErr == nil && age < providerCacheTTL() && len(cached) > 0 && cachedErr == nil {
			slog.Debug("Catwalk providers cache fresh, skipping fetch", "age", age, "ttl", providerCacheTTL())
			s.result = cached
			return
		}

		slog.Info("Fetching providers from Catwalk")
		result, err := s.client.GetProviders(ctx, etag)
		if errors.Is(err, context.DeadlineExceeded) {
			slog.Warn("Catwalk providers not updated in time")
			s.result = cached
			return
		}
		if errors.Is(err, catwalk.ErrNotModified) {
			slog.Info("Catwalk providers not modified")
			s.result = cached
			return
		}
		if err != nil {
			// On error, fall back to cached (which defaults to embedded if empty).
			s.result = cached
			return
		}
		if len(result) == 0 {
			s.result = cached
			throwErr = errors.New("empty providers list from catwalk")
			return
		}

		s.result = result
		throwErr = s.cache.Store(result)
	})
	return s.result, throwErr
}
