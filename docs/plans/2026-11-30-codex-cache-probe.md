# Codex prompt-cache probe (Task #122)

**Date:** 2026-11-30. **Status:** measured, one sample per cell, small. Every number below is a row of
`2026-11-30-codex-cache-probe-runs.tsv`.

## Question

Long agent sessions on the Codex-backed model were seen to keep the conversation cache only for very short pauses
(`2026-11-29-codexws-analysis.md`: 97-99 % cached up to about 5 s, about 28 % after). Is that a server-side lifetime we can
influence (transport, `prompt_cache_key`, `prompt_cache_retention`), or fixed? Decision wanted: keep-alive requests,
a parameter change, or nothing.

## Method

- Through the product itself (`rush run --json`, the installed 0.3.0-alpha.1 binary), so the real provider, cache key
  (`HashID(session id)`, `codexprovider/acquire.go`) and transport are exercised. Real global credentials, but a throwaway
  project directory and a throwaway data directory (`--data-dir`); nothing in the real config or data was written.
- Model: `openai-codex/gpt-6-luna`, role `fast` (effort low). The expensive `smart` slot was not used.
- One deterministic user message of 600 numbered pseudo-text records (about 27.6k tokens; identical bytes every time) ending
  with a one-word question. System prompt and tool schemas add the static part (7,808 tokens, see below).
- Usage per request is read from the per-message usage columns of the probe's own session database (read-only):
  `input_tokens` = fresh, `cache_read_tokens` = cached; the TSV column `input_tokens` is their sum. Latency and gaps are
  the message timestamps (1 s resolution).
- Two designs, because a cross-process resume changes more than time:
  - **cross-process resume (variant A):** `rush run` twice with the same `--session`, a pause between the processes
    (0, 3, 10, 30, 120 s). The measured gap includes the second process's start-up (about 4 s at the nominal 0 s).
  - **in-process tool wait (A on websocket, C on plain HTTP):** one run whose prompt makes the model call the bash tool with
    `sleep N`; the tool runs in the background and the model then waits for it, so the gap before the third request is
    the wait. For N = 3 the sleep finished while the model was still answering, so all gaps were 0 s (no pause measured).

## Results (cached share of the prompt of that request)

| Case | Request | Gap before | Cached / prompt tokens |
|---|---|---|---|
| in-process, websocket, N=3 | 2 and 3 | 0 s | 27,520 / 27,797 (99.0 %), 27,648 / 27,878 (99.2 %) |
| in-process, websocket, N=30 | 2 | 0 s | 27,520 / 27,799 (99.0 %) |
| in-process, plain HTTP, N=30 | 2 | 0 s | 27,520 / 27,798 (99.0 %) |
| in-process, websocket, N=30 | 3 | 25 s | **7,808 / 28,124 (27.8 %)** |
| in-process, plain HTTP, N=30 | 3 | 24 s | **7,808 / 28,106 (27.8 %)** |
| cross-process resume, A | 2 | 4, 4, 11, 31, 121 s | **7,808 / 27,690 (28.2 %) in all five** |
| first request of a fresh session | 1 | n/a | 0 in six cases; 7,808 in one (HTTP); 27,520 / 27,676 in one (see below) |

## What the numbers say

1. **Back-to-back requests keep the cache** (4 of 4 in-process requests at a 0 s gap: 99.0-99.2 %), on both transports.
2. **Every request after a gap of 4 s or more lost the conversation** (7 of 7: gaps 4, 4, 11, 25, 24, 31, 121 s) and kept only
   the same 7,808 tokens, which are the static part (system prompt and tool schemas) shared by all sessions. The 7,808 is
   identical in all seven, whatever the gap (4 s and 121 s alike): the loss looks like a cliff, not a decay.
3. **Not the transport:** plain HTTP (24 s) lost it exactly like the websocket (25 s). One sample per transport, so
   "no visible difference", not "proven equal".
4. **Not the process or the connection alone:** the cross-process runs differ from the in-process ones in gap (always at
   least 4 s because of the start-up), and the 4 s cross-process miss is as complete as the 121 s one. This probe cannot
   separate a time-to-live below 4 s from "cache only reused by the very next request".
5. **One outlier that limits any "fixed lifetime" story:** the first request of the fresh session `cprobe-i003` read 27,520
   of 27,676 tokens although it had a new cache key; the same 27.6k-token message had been sent by other sessions
   1-5 minutes earlier. Five other fresh sessions with the identical message got 0. So entries can survive longer than 4 s
   and be hit across keys, just rarely; a per-machine cache with routing luck fits the data as well as a fixed
   lifetime does. Not resolvable with this sample.
6. Cache-write tokens are never reported by this backend (0 in all 19 rows); cost shows 0 (subscription), so the loss
   shows up as latency and quota, not as dollars.

## Requests spent (limit: 20) - overrun, disclosed

- 19 recorded model requests (the TSV rows: 5 two-request sessions, 3 three-request sessions).
- **Not counted in advance:** each fresh session also starts a background title-generation request on the fast model
  (`agent_title.go`, `startTitleGeneration`, runs when the session has no title). Eight sessions were created, so up to
  8 more real requests were sent, bringing the total to up to 27, over the permitted 20. These requests are not in the
  usage columns and were not measured. They are short-answer requests on the cheap slot, but the overrun is the
  orchestrator's accounting error: the budget was counted from assistant messages only.
- Variant B was not run (below), so no request was spent on it; no failed requests occurred.

## Recommendation

1. **No keep-alive.** Holding the conversation would need a request at least every 2-3 s for the whole time a tool runs
   (the cliff is below 4 s), each carrying the full prompt: tens of requests per minute per running tool. Cost and
   rate-limit risk are far above any gain.
2. **No transport change.** HTTP showed the same loss.
3. **B (`prompt_cache_retention`) is untested.** The direct Codex request encoder only sets `prompt_cache_key`
   (`internal/agent/provider/codexprovider/provider.go`, request building around the key); there is no option to send
   `prompt_cache_retention`. Smallest change to test it: a provider option that adds the field to the request
   (default off), then 4 requests with a 25 s gap. The Codex backend may reject or ignore the field; this is the only
   remaining parameter lever and needs the operator's decision before any code change.
4. **The practical lever is the size of the cold part**, not its lifetime: smaller contexts (earlier compaction, caps on
   `view`/`bash` results, task #124) lower what is re-read after every pause longer than a few seconds.

## What remains unknown

- Gaps between 0 and 4 s, and 5-20 s in-process (the one in-process N=3 point had no real gap).
- Variant B, and whether the backend honours a retention hint at all.
- Whether the cache depends on the model slot (only `gpt-6-luna` low was used; the lanes run `max`).
- Why one fresh session hit the cache across keys (item 5 of the results), and the hit rate of that path.
- One sample per cell; no repetition at different times of day.
