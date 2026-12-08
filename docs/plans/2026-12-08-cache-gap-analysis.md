# Prompt cache after idle gaps: what is measured and what is not (Task #343)

**2026-12-08.** Evidence convention: OBSERVED = read-only SQL over the project session store (`messages`, assistant rows with provider usage) or source/tests inspected; INFERRED = a conclusion drawn from observed facts; UNVERIFIED = not measured. Only aggregate numbers appear here: no session ids, no message text, no machine paths. Nothing was written to the store and no provider request was made.

## 1. Measured: the cache survives steps, not pauses (OBSERVED)

Gap = this assistant row's `created_at` minus the previous assistant row's `finished_at` in the same session. Hit = `cache_read / (input + cache_read + cache_creation)`.

| Gap | gpt-6.1-sol (Codex) | glm-5.3-flash | claude-sonnet-5-5 |
|---|---|---|---|
| under 15 s | 94.8% (785 steps) | 95.9% (10,402) | 91.5% (403) |
| 15-30 s | 70.4% | 81.9% | 38.6% (6) |
| 30-60 s | 28.3% | 66.7% | no steps |
| 60-90 s | 5.3% | 55.1% | no steps |
| 2-3 min | 4.9% | 48.2% | no steps |
| 5-10 min | 5.1% | 40.4% | 8.7% (4) |
| over 10 min | 5.2% | 31.2% | 11.9% (6) |

- Codex: gaps of 30 s and more hold about 84% of its uncached prompt tokens. glm: gaps of 15 s and more hold about 69%.
- The first message of a new session is a separate cost: glm 1.0% (325 sessions), gpt-6.1-sol 8.5%, gpt-6-luna 41%, sonnet 62%. The cause found for that is the layout of the system prompt (volatile `<env>` block near the top), tracked as task #342.
- About 1.6% of glm steps with a gap under 15 s still hit below 50% (prefix change by compaction, tool-set change or an injected notice); not classified, the stored rows do not carry the cause.

## 2. What the code says about the two possible causes

1. **Our transport (OBSERVED, Codex only).** `internal/agent/provider/nettransport/responses_ws_manager.go` retires a WebSocket that has been idle 15 s or more since release; the next request dials a new socket and sends the whole prepared input with no `previous_response_id`. The 15 s limit was chosen on purpose (an idle socket is not read, so provider pings go unanswered and the provider closes it). The Codex `prompt_cache_key` is built from the session id, not from the socket (`provider/codexprovider/acquire.go`, with a test that pins the same key on consecutive bodies of one session), so a new socket alone should not change the key.
2. **Provider cache lifetime (INFERRED).** The Codex hit falls from 94.8% to 5% between 15 s and 60 s, which is also where our socket rule acts, so the two causes coincide and cannot be told apart from stored usage. `PromptCacheTTL` is 0 for Codex and OpenAI (no documented lifetime), so a provider-side limit is UNVERIFIED either way.
3. **glm does NOT use this WebSocket manager.** The configured glm provider is the OpenAI-compatible HTTP path, so its smooth decay (95.9% to 31.2% over ten minutes) is not caused by the 15 s socket rule; it points to a provider-side lifetime. Any socket-reuse experiment applies to Codex only.
4. **Keep-alive never arms for these providers (OBSERVED).** The replay keep-alive is opt-in (`RUSH_CACHE_KEEPALIVE=true`), restricted to the explicit-cache profiles (Anthropic, Bedrock, Vercel) and armed only when cache creation tokens are positive; Codex and glm report 0 creation tokens.

## 3. What cannot be answered yet (UNVERIFIED)

- Whether the Codex cliff is our 15 s rule or a provider lifetime: in the existing historical capture the only per-request transport record (`responses transport exchange`, with `exchange_seq` and `conn_age_ms`) is written at DEBUG level and is not joined to any INFO usage row, and the `agent: prompt cache miss` log line has a 20k-token and under-30% threshold with only 1 such line in the project log — so the old corpus cannot answer the question; the newly added INFO `agent: cache request` line (joined transport and usage facts, section 4) collects this evidence going forward.
- The hit of reused versus fresh sockets for 30-120 s gaps, the cause split of the glm 1.6%, and the first-step cost of sub-agent sessions.
- Break-even of a keep-alive: needs the provider lifetime and, for flat-rate Codex, how the quota counts a replay (tokens or requests).

## 4. Recommendation

- **Now: no transport or keep-alive change.** A wrong guess either wastes quota (keep-alive replays) or risks the socket-liveness behavior the 15 s rule protects.
- **Next (task #344): telemetry first — shipped.** Each non-estimated provider usage with a positive prompt now emits one INFO line `agent: cache request` with `session_hash`, `model`, `idle_s` (only when the previous in-process observation exists), `transport` (`websocket`, `http_fallback` with `fallback_reason`, or plain `http`), `exchange_seq` (reused when above 1) and `conn_age_ms` (when the side channel has them), `cache_evidence` (`reported` / `explicit_zero` / `unreported_zero`, so zero-read rows are retained and labeled rather than dropped), `prompt_tokens`, `cached_tokens`, `cached_pct` (integer, 0 on an empty prompt). Estimated usage and a non-positive prompt stay silent. The DEBUG `responses transport exchange` records are unchanged, and the INFO `agent: prompt cache miss` line keeps its 20k/30% thresholds. Providers leave a bounded per-session transport note (`transportnote.NoteTransport`, cap 512 like the cache observations, drop-oldest, the written session never evicted, consumed on use) that the agent joins with the usage at INFO; only a turn's own streaming exchange may write it — title generation shares the session id and never does.
- **What this telemetry can answer:** cache outcome per `idle_s` bucket, split by fresh versus reused socket (`exchange_seq` 1 vs above 1), by `transport`, and by provider/`model` — including zero-read rows, which survive as `cache_evidence=unreported_zero` / `explicit_zero` instead of vanishing. Reading it: open the project's JSONL log in any JSON-aware viewer or assistant session and group `agent: cache request` rows by `idle_s` bucket (0–15, 15–30, 30–60, 60+ s) × `exchange_seq` × `transport` × `model`; a throwaway `go run` snippet with `encoding/json` does the same without a database.
- **What it cannot separate:** at step gaps above 15 s a socket is normally fresh — the socket policy retires a socket idle 15 s or more since its lease was released, and `idle_s` is the gap BETWEEN STEPS (one request's preparation minus the previous request's usage observation), not the socket's lease-idle time (an intervening request such as a summary can refresh that timer, so a rare reused sample above 15 s can exist) — so above 15 s reused-socket samples are rare or absent, and the observed cliff there conflates a provider-side cache lifetime with our own loss of `previous_response_id` chaining on the fresh socket. A lack of reused samples at long gaps is a property of our policy, not evidence against provider expiry.
- **Separation needs the next task:** a default-preserving WebSocket idle-window A/B (the current window as control, a longer window as treatment), compared across all assigned steps, so reused-socket and fresh-socket outcomes exist at the same `idle_s` buckets. **Then, only if reused sockets also fall off after 30 s:** the cliff is provider-side and a bounded keep-alive for implicit-cache providers is worth designing (cadence below the cliff, hard cap per wait, no replays while no human or lane waits).
