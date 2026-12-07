# Retained-context sizing vs the compaction headroom heuristic (Task #315, lane perf4)

**Date:** 2026-12-07. **Checkout:** `f40481b05` (worktree `s7-w220-perf4`, branch `s7-w220-perf4-20261207`).
**Question (survey §5, follow-up rank 4):** does the byte-based headroom estimator
(`internal/agent/runtime/exec/sessionprompt/agent_prompt.go:204–258`) materially undercount the
retained context of real pre-compaction sessions, and does the undercount depend on session composition?

**Verdict: material undercount measured: insufficient data** (for the live headroom gate; a stored-history
proxy diagnostic is reported below, and it is not the gate the production code evaluates — see §2 and §3).

The production headroom gate is not a whole-history ÷4 estimate: `internal/agent/agent_turn_step.go:153–170`
sets `usedTokens = currentSession.CompletionTokens + PromptTokens` (the provider's own reported numbers)
and subtracts only `provauth.UnreportedTailTokens(prepared.Messages, EstimateMsgChars)`;
`internal/agent/runtime/policy/provauth/summary_budget.go:115–136` estimates only the messages after the
last assistant, at 3 bytes/token with ceil; `internal/agent/runtime/exec/sessionprompt/agent_prompt.go:238–258`
is a separate trimming estimator. The store does **not** persist `prepared.Messages` or the
`currentSession` token snapshot at each gate evaluation, so the exact gate inputs cannot be reconstructed
from SQL here and no headroom-gate undercount is claimed.

## Scope and evidence convention

OBSERVED means produced by the read-only script listed under *Reproducibility* against the project's own
session database, opened with `mode=ro` and `PRAGMA query_only=ON` (no copy was made; nothing was written
to the store or to any configuration). Interpretation of mechanism cites source files; those citations
describe code, not a passing run. **UNVERIFIED** items are listed at the end. Aggregate rows only: no
message text, tool output, raw session IDs (sequential aliases `H1…H20`, assigned globally per script run) or
machine paths appear in this document, the script, or its output. The `rush sessions cache` diagnostics
**and** the step diagnostics were **not** run for this document; every number comes from the script's SQL.

## Selection rule and cohort

- **Rule:** rank sessions whose `summary_message_id` is **currently NULL** (pointer state only; this does
  NOT establish that compaction never ran, since pointer resets may clear or empty it), with
  `is_summary_message=0` rows only, by total retained stored part-JSON bytes; inspect the **top 10**.
  Stored part JSON wraps every part as `{"type":…,"data":{…}}`
  (`internal/store/message/parts.go:100–160`); sizes below are stored JSON bytes.
- **Cohort (OBSERVED, script §0):** 507 such sessions, 222,852,786 retained stored part bytes.
- **Compacted population:** exactly **1** session in the whole store currently has a summary pointer
  (script §6) — pointer state only, not lifetime compaction history.

## 1. Retained sizes by kind, top 10 (OBSERVED, script §2b; per-session rows in §2)

Aggregate over the selected 10 sessions — 31,245,541 stored part bytes total:

| Role | Kind | Parts | Bytes | Share | Media payload (`data.data`) |
|---|---|---:|---:|---:|---|
| tool | tool_result | 2,742 | 22,072,980 | 70.6% | **0 parts / 0 bytes** |
| assistant | reasoning | 999 | 3,938,692 | 12.6% | — |
| assistant | tool_call | 2,743 | 2,768,023 | 8.9% | — |
| user | text | 1,065 | 1,628,776 | 5.2% | — |
| assistant | text | 353 | 524,742 | 1.7% | — |
| tool | finish | 2,742 | 139,842 | 0.4% | — |
| assistant | finish | 1,787 | 118,171 | 0.4% | — |
| user | finish | 1,065 | 54,315 | 0.2% | — |

Media is **measured zero, not unexamined**: §2b explicitly counts tool-result parts carrying a nonempty
media payload (`data.data`) — 0 parts, 0 bytes across the top 10 — plus a store-wide image-MIME check
(script §8, all sessions, all rows: parts with an image MIME type in any payload, or `binary`/`image_url`
part types): **0 parts across 0 sessions**, so a
*media-heavy* contrast does not exist in this data. Two composition profiles appear (script §3, §7):
**tool-heavy** (codex sessions: reasoning ≤1.2% of bytes, tool results ≥77%) and **reasoning-heavy**
(glm/claude sessions: reasoning 26–35% of bytes).

## 2. Stored-history estimator proxy vs provider-reported prompt tokens (diagnostic, NOT the live gate)

This section is a **stored-history diagnostic, not a measurement of the production headroom gate**. The
live gate uses provider-reported tokens plus a tail-only estimate (`agent_turn_step.go:153–170`,
`summary_budget.go:115–136`); the ÷4 whole-history estimate below reproduces the *trimming* estimator
(`agent_prompt.go:204–258`) over the stored rows, which is a different quantity. Its value is
descriptive: it shows how stored-byte composition diverges from provider-reported prompt sizes. It is
**not proof of a headroom-gate undercount**, and no gate input can be reconstructed exactly from SQL.

Proxy reproduced in SQL as documented (see §3 for the deliberate approximations): counted kinds only,
64-char floor applied only when a message's counted total is zero, 1 token ≈ 4 chars. Reported prompt =
`input_tokens + cache_read_tokens + cache_creation_tokens` of the same step's assistant row
(`usage_estimated=0` only). Signed error = proxy estimate − reported (tokens; negative = underestimate).
Cumulative boundary: message rows inserted (rowid) strictly before the step's own assistant row;
`internal/store/db/sql/messages.sql:10–18` pins rowid as the deterministic insertion-order tie-breaker
because `created_at` is second-resolution. Per-step rows with a NULL estimate or non-positive reported
denominator are excluded from the count, so the counts match AVG/MIN/MAX.

**Last step, one row per selected session (script §5):**

| Session | Model | Est. tokens | Reported prompt | Signed error (tokens) | Signed error (%) | Cached |
|---|---|---:|---:|---:|---:|---:|
| H1 | gpt-6-luna | 263,721 | 315,254 | −51,533 | −16.3% | 314,752 |
| H2 | gpt-6-luna | 208,819 | 251,006 | −42,187 | −16.8% | 239,232 |
| H3 | glm-5.3-flash | 508,759 | 686,791 | −178,032 | −25.9% | 686,592 |
| H4 | gpt-6-luna | 266,066 | 285,010 | −18,944 | −6.6% | 278,784 |
| H5 | glm-5.3-flash | 507,116 | 631,831 | −124,715 | −19.7% | 631,680 |
| H6 | glm-5.3-flash | 352,373 | 577,549 | −225,176 | −39.0% | 565,824 |
| H7 | glm-5.3-flash | 245,018 | 488,418 | −243,400 | −49.8% | 472,256 |
| H8 | glm-5.3-flash | 324,851 | 393,814 | −68,963 | −17.5% | 360,448 |
| H9 | glm-5.3-flash | 217,908 | 418,323 | −200,415 | −47.9% | 414,784 |
| H10 | glm-5.3-flash | 214,592 | 420,209 | −205,617 | −48.9% | 418,432 |

H1/H2/H4/H6–H10 are the top-10 sessions in §1's byte order; H3 and H5 are the glm members of that top 10.
Pairing note: the last-step assistant row is the last row with recorded, non-estimated prompt tokens; the
estimate boundary excludes that row itself but may exclude rows spliced at the same insertion position
(see limitations).

**Per-step means over all contributing recorded steps of the top 10 — 1,755 paired steps (script §4):**
mean signed error −10.7% to −21.5% for the codex tool-heavy sessions, −22.0% to −27.6% for the glm
text/tool-heavy sessions, and **−45.2% to −47.6% for the four reasoning-heavy sessions**. Every one of
the 1,755 contributing steps has a negative (undercounting) proxy error: the per-session maximum error is
negative in all ten sessions (−21,690 to −5,189 tokens).

**Attribution (inference from OBSERVED rows, mechanism per source):** the estimator ignores reasoning
parts entirely (`EstimateMsgChars` has no `ReasoningPart` case) and the non-text tool-result output paths
(`fantasy.ToolResultOutputContentMedia` / the `data` payload path in
`internal/store/message/content.go:786–806`); reasoning is 12.6% of stored bytes here overall and 26–35%
in the reasoning-heavy sessions, where reasoning bytes ÷ 4 (~172k–224k tokens) accounts for the bulk of
the −39% to −50% last-step gaps. Delta composition confirms logical history is not what is sent for
reasoning (native codex omits reasoning history entirely,
`internal/agent/provider/codexprovider/provider_websocket_delta_composition_test.go:256–284`), so for
codex the reasoning share of the *request* is lower than the stored share; the proxy divergence is
against provider-reported totals. Because the live gate consumes those reported tokens directly, this
diagnostic cannot by itself establish a gate undercount.
Cached share at these last steps was 91.5–99.97% (script §5), consistent with the probe's zero-gap
behavior; the heuristic error is therefore an error against nearly the full retained history, not against
fresh tokens alone.

## 3. Estimate limitations (what the paired numbers are and are not)

The comparison is a **documented approximation, not an exact reconstruction** of the in-memory estimate:

- The estimator's `charsPerToken=4` operates on Go `len()` **bytes**; the script measures bytes via
  `length(CAST(x AS BLOB))` to match. Measured divergence (script §3b, the same counted fields over the
  top-10 sessions): SQLite TEXT `length()` totals 11,936,390 characters vs 12,550,221 bytes — character
  counting would underestimate the byte footprint by ~4.9%, tilting the measured error further negative.
- The real estimate covers only the loaded message list. The static system prompt and tool schemas are
  sent with every request but are not message rows, so they are **absent from both the estimate and this
  reproduction**; per the codex probe fixture they contribute ~7.8k tokens
  (`docs/plans/2026-11-30-codex-cache-probe.md`), widening every measured undercount by roughly that much.
- The script reproduces the source's floor semantics: 64 chars only when a message's counted total is zero.
- Stored part JSON carries ~30 bytes of wrapper keys per part that the in-memory estimator never sees;
  this inflates the estimate slightly (opposite sign to the undercount).
- The live gate is a different quantity from this proxy: `usedTokens = last reported prompt (incl. cached)
  + last completion` minus a tail-only estimate over `prepared.Messages` at 3 bytes/token
  (`agent_turn_step.go:153–170`; `summary_budget.go:115–136`). The store records neither the
  `prepared.Messages` snapshot nor the `currentSession` token values at each gate evaluation, so the
  exact gate inputs cannot be reconstructed here and the proxy's signed errors cannot be mapped onto the
  gate's decision boundary.

## 4. Budget comparability (acceptance point, stated candidly)

The request asks for text/tool-heavy vs media/reasoning-heavy contrast **at the same budget**. That
contrast was **NOT possible here**: the store carries **no context-window or compaction-budget column**
(`sessions.budget_max_tokens`/`budget_max_cost` are delegation cost budgets,
`internal/store/db/sql/sessions.sql:197`), and window/output-reserve values live in model configuration
outside the store (`runtime/policy/provauth/context_policy.go:26–39`), which was not read. Equal
configured budgets are therefore unavailable, and **same model or similar reported prompt size is not the
same budget** — no such equivalence is claimed. The §2/§7 tables are therefore composition diagnostics
over same-model cohorts only (glm-5.3-flash contains both classes; gpt-6-luna is tool-heavy only in this
store), without any assertion about their budgets.

## 5. Summary-row usage (OBSERVED, n = 1; not lifetime compaction history)

Script §6 sees only the row currently linked by `summary_message_id`: **365,412 fresh input + 0 cached
read + 0 cache write + 12,567 output + 7,994 reasoning tokens; stored `cost_usd` 0.0000**. This is one
currently-linked row, not lifetime compaction history: earlier summaries and deleted rows are invisible
(`turn_budget.go:485–515` deletes snapshotted non-pinned rows together with their usage), and the stored
cost figure must not be read as an actual price — zero stored cost reflects the backend's accounting, not
verified free compaction. No pre/post token comparison is possible from this store.

## 6. Verdict and next step

**material undercount measured: insufficient data** — for the live headroom gate specifically. The gate's
inputs (`prepared.Messages`, the `currentSession` prompt/completion snapshots, the unreported-tail
delta) are not persisted, so SQL cannot measure the gate's estimate error; a targeted instrumented test
or added diagnostics would be required. What IS measured (as a stored-history proxy, §2): 1,755 paired
steps across the top-10 selected sessions, all with negative proxy error — −6.6% to −25.9% at the last
step for text/tool-heavy sessions and −39.0% to −49.8% for reasoning-heavy ones, with reasoning parts
(12.6% of stored bytes overall; 26–35% in the reasoning-heavy sessions) contributing 0 to the proxy.
The divergence is composition-dependent (same model, glm-5.3-flash, shows both −17% to −26% and −39% to
−50% sessions), which motivates checking the trimming estimator — but it is **not** evidence that the
production gate undercounts.

**Next step (bounded):** (a) add the ignored part kinds to `EstimateMsgChars` — reasoning part bytes and
non-text tool-result output (media/`data` payload) — then guard with targeted headroom/compaction tests
(`context_headroom_test.go`, `agent_compaction_regression_test.go`) asserting estimate-vs-prompt-token
totals for one text/tool fixture and one reasoning-heavy fixture; (b) to measure the actual gate,
record the gate's `usedTokens`, tail estimate and target at evaluation time in step diagnostics, then
re-run this cohort comparison. No store or schema change; threshold values unchanged until the refined
estimator lands.

**Explicitly UNVERIFIED (no matched workload, no provider run):** the live headroom gate's estimate error
(gate inputs not persisted); equality of configured compaction budgets across the contrasted sessions and
the same-budget contrast itself (§4); net production token/cost savings from any estimator or threshold
change; the exact server-side tokenization of reasoning, media and tool-schema bytes; quality loss from
earlier or later compaction; whether the stored-byte/token ratios measured here on
`gpt-6-luna`/`glm-5.3-flash`/`claude-opus-5-5` hold for other models or effort levels; compaction cost
beyond the single currently-linked summary row (deleted summary rows are invisible). The
provider-reported numbers used as ground truth are themselves provider claims recorded at send time.

## Reproducibility

Script: `docs/plans/2026-12-07-retained-context-sizing.sh` (334 lines; takes the store URI as its only
argument; every query is `-readonly` + `query_only`; replaces session ids with sequential aliases
`H1…H20` in memory, with no raw-ID temp files; any failing SQLite call makes the script exit nonzero;
writes nothing).

```sh
bash docs/plans/2026-12-07-retained-context-sizing.sh 'file:<PROJECT_DATA_DIR>/rush_store_v1.db?mode=ro'
```

Every number above is an aggregate row of that output (§0 cohort; §1 selection; §2 per-session kinds;
§2b aggregate kinds + media check; §3 counted-vs-ignored bytes; §4 per-step paired errors; §5 last-step
rows; §6 summary-row usage; §7 class contrast; §3b byte-vs-character divergence; §8 store-wide image-MIME
check). Observed final run on the real corpus: **exit 0, 163 output lines**; a bad-store URI invocation
(`file:<PROJECT_DATA_DIR>/nonexistent.db?mode=ro`) exits **nonzero** as required. No copied database
remains: the store was read in place read-only; `.rush/tmp/` contains no leftover artifact from this task
(the script lives in `docs/plans/`). The `rush sessions cache` diagnostics **and** the step diagnostics
were **not** run. Go status: **no Go changes** (no build, no vet, no tests run).
