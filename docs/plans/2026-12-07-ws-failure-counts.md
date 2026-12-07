# Task #314 lane perf3 — Responses WebSocket failure counts from the captured `.rush` log corpus

**Date:** 2026-12-07
**Scope:** analysis/documentation only. No production or test code changed, no build/vet/test run, no git write operations. Reads only captured logs under the main checkout's `.rush` tree; the only writes are this document and the worktree script file `docs/plans/2026-12-07-ws-failure-counts.py` (no git write operations; not committed in this task); synthetic fixtures live only in this worktree's `.rush/tmp/` (untracked scratch). Builds on `docs/plans/2026-12-01-ws-receive-failed-analysis.md` (§5/§6, rows M2/W1; candidate task 3 = a reproducible count breakdown over the surviving WARN corpus).

## 1. Corpus and method

Relevant records are JSON log lines; the script classifies and groups **both** record kinds, grouping a completion from its logged `protocol`/`conn_age_ms`/`exchange_ms` fields (emitted by `MarkCompleted`; there is no `since_sent_ms` on completions), and a failure from its logged fields:

- `msg == "responses websocket exchange failed"` at level WARN/ERROR → failure record (emitted at `internal/agent/provider/nettransport/responses_ws.go` `fail`)
- `msg == "responses websocket exchange failed"` at level DEBUG → **exchange-level cancellation**, counted separately (per source, `fail` logs `context.Canceled`/`DeadlineExceeded` at DEBUG without cause); it is never counted as a failure and never classified `no_close_other_error`
- `msg == "responses websocket exchange completed"` (DEBUG)
- text-only lines that merely contain `context canceled`, at any level (the corpus includes title-generation ERROR and `await_tasks` WARN lines, so this is NOT a count of exchange cancellations) — **not joinable**: they carry no `protocol`/session-identifier/`exchange_seq`/timing fields, so no exchange can be classified from them; they are reported separately from the exchange-level cancellation count.

**Age-bucket edges (exact, half-open):** `<5 min` = [0,5), `5–25` = [5,25), `25–30` = [25,30), `30+` = [30,∞) minutes — so a connection age of exactly 30:00.000 belongs in 30+.

Fields used per WARN record: `protocol`, the record's session-identifier field (not reproduced here), `exchange_seq`, `conn_age_ms`, `since_sent_ms`, `idle_before_send_ms`, `send_state`, `close_status`, `closed_locally`, `cause`. **No session id, session hash, message text, or machine path appears in this document or in the script output.**

**Age-at-send basis:** for failures, `age_at_send_ms = conn_age_ms - since_sent_ms` (both sampled at the same failure event; approximate). For completions, the DEBUG record logs `conn_age_ms` and `exchange_ms` only, so age-at-send is **INFERRED** as `conn_age_ms - exchange_ms` — explicitly approximate, since `conn_age_ms` is sampled at completion, not at send; **no direct age-at-send field is logged** for either record kind. Completed records populate the same age/protocol/outcome groups as failures.

**Outcome classification (script logic):** `closed_locally=true` → `locally_closed`; cause containing cancellation → `cancelled`; `close_status=1006` or cause containing `EOF` → `eof_or_close1006` (bare `unexpected EOF` with `close_status=0` is an EOF-form without a close frame, kept in this class); `close_status=1011` → `close_1011`; any other **nonzero** `close_status` (e.g. 1012) → `other_close_status`; `close_status=0` with a non-EOF cause (e.g. provider protocol error, no websocket close frame) → `no_close_other_error`.

## 2. Reproducible commands

The script is at `docs/plans/2026-12-07-ws-failure-counts.py` in this worktree (a worktree file; no git write operations were performed to record it) (317 lines, read-only over the corpus; takes the project path as its first argument):

```
python docs/plans/2026-12-07-ws-failure-counts.py <project>
```

A synthetic one-failure + one-completion fixture (scratch, untracked, under this worktree's `.rush/tmp/`, with no session id/hash fields) is run read-only via `--log-file`; run from the worktree root, with the corpus `<project>` pointing at the main checkout root (the script never prints raw paths):

```
python docs/plans/2026-12-07-ws-failure-counts.py <project> --log-file .rush/tmp/ws_failure_counts_fixture.jsonl
```

Fixture output (observed): `failed records: 1`, `completed records: 1`, both grouped into the same `25-30min` bucket (`close_1011` and `completed`), confirming completions group alongside failures.

All counts in this document come from this single script run against the main checkout's `<project>/.rush` tree on 2026-12-07. The full output is not embedded here; instead, **every count below is reproduced by a named output section of the script** (section names are cited in the text). (A raw `rg` sweep over the whole `<project>/.rush` tree was deliberately **not** used as the counting method: it touches live locked lockfiles and other non-log files and is not reproducible.) The script reads exactly the files enumerated by two read-only corpus-class globs and nothing else:

- `<project>/.rush/agent-dbs/<lane>/.rush/logs/rush.log` (one per captured agent lane)
- `<project>/.rush/logs/*.log` (top-level captured logs, `.log` suffix only)

**Which files lack DEBUG completion lines (acceptance question):** the two globs above enumerate **85 log files** in the corpus (84 lane `rush.log` files under `agent-dbs`, 1 top-level `.rush/logs/*.log`). **All 85 enumerated files lack `responses websocket exchange completed` records** — the script's completion-file count is **0 out of the 85 log files** enumerated by the two globs above (and no file path is printed for completion records; only the aggregate count is reported). No other captured file is claimed either way: the script does not read non-log files (lockfiles, DBs, dumps), so their content is out of scope rather than verified absent.

## 3. Corpus inventory and the denominator problem

| Measure | Value |
|---|---|
| log files scanned (`<project>/.rush/agent-dbs/<lane>/.rush/logs/rush.log`: 84; `<project>/.rush/logs/*.log`: 1) | 85 |
| files containing WARN `exchange failed` records | 17 |
| **files containing DEBUG `exchange completed` records** | **0** |
| WARN `exchange failed` records | 22 |
| DEBUG `exchange completed` records | **0** |
| unmatched text-only `context canceled` lines (not joinable to exchanges) | 314 |
| exchange-level cancellations (DEBUG `exchange failed`, separate count, not failures) | 0 |
| malformed JSON lines skipped | 0 |

**Level-aware failure denominator (explicit):** the failed total of 22 counts only WARN/ERROR `exchange failed` records. **Zero** DEBUG `exchange failed` records (exchange-level cancellations) exist in the corpus, so cancellation did not inflate the failure count here; the 314 text-only cancellation lines remain unassigned (see §8).

**Denominator problem (explicit):** the corpus contains **zero** DEBUG `responses websocket exchange completed` records. **All 85 log files enumerated by the two corpus-class globs (§2) lack completion records** — the script's completion-file count is **0 out of the 85 log files** enumerated by the two corpus-class globs (§2). Successful exchanges therefore cannot be counted anywhere in the enumerated corpus; **no failure rate, no failure share, and no failure-vs-success comparison is computable.** All numbers below are absolute counts of failed exchanges only. (Whether DEBUG completion logging was ever enabled in these runs, or was disabled/rotated away, cannot be determined from the surviving files — a completeness ambiguity, not an observed zero-success fact.)

## 4. Counts — protocol × age-at-send bucket × outcome (failed records only, n=22)

| protocol | age-at-send bucket | outcome | count |
|---|---|---|---|
| codex-responses | <5min | eof_or_close1006 | 14 |
| codex-responses | <5min | close_1011 | 4 |
| codex-responses | <5min | no_close_other_error | 2 |
| codex-responses | 5–25min | eof_or_close1006 | 1 |
| codex-responses | 5–25min | other_close_status | 1 |
| codex-responses | 25–30min age-at-send | (any) | 0 |
| codex-responses | ≥30min age-at-send | (any) | 0 |

Totals: protocol `codex-responses` 22 (only protocol present). Outcome dimensions printed explicitly by the script: `completed` 0, `eof_or_close1006` 15, `close_1011` 4, `other_close_status` **1**, `no_close_other_error` **2**, `locally_closed` 0, `cancelled` 0 (no failure-level record had a cancellation cause; DEBUG-level exchange failures are counted separately as exchange-level cancellations — see §1 and §3, observed count 0). Category meanings follow §1's script rule; the script prints only these category totals, not per-record close-status/cause breakdowns.

Supplementary — `conn_age_ms` at failure (script section "supplementary: conn_age_ms at failure bucket"): `<5min` 10, `5–25min` 2, `25–30min` **10**, `≥30min` **0**. The failure connection-age marginal is 25–30 = 10 and 30+ = 0 in the observed output; no failure line claims 30+ = 10 (an earlier draft's contradiction is corrected here; bucket edges per §1, so 30:00.000 would count as ≥30min and none did). Joint cross-check (script section "cross-tab: conn_age_ms at failure 25-30min x age-at-send bucket"): of the 10 failures on connections 25–30 min old at failure, **9 had age-at-send <5min and 1 had 5–25min; 0 had age-at-send ≥25min** — i.e. all ten were sent on connections younger than 25 min, consistent with the prior conclusion that the ~30 min signal is connection lifetime at failure, not stale-at-send reuse.

## 5. `idle_before_send_ms` and `send_state`

- `idle_before_send_ms` measured (≥0) on 12 of 22 failures: min 83, median 127 (even-sample median, mean of the two middle values; range 83–1785 ms); **12/12 below 5000 ms**. Not measured (`-1`) on 10 — all are first exchanges on fresh connections (`exchange_seq 1`; exact cross-check in §5), where an idle value is structurally undefined, so this is a measurement artifact, not evidence of zero idle time.
- By outcome (script section "idle_before_send_ms availability by outcome"): `eof_or_close1006` 10 measured / 5 not; `close_1011` 1 measured / 3 not; `other_close_status` 1 measured / 0 not; `no_close_other_error` 0 measured / 2 not.
- All 22 records are `send_state` `streaming` (15) or `possibly_sent` (7); no other value appears (script section "send_state totals"). Cross-tab for the 7 `possibly_sent` records (script section "cross-tab: send_state=possibly_sent"): close_status 1006 ×4, 1011 ×3; age-at-send <80 000 ms on **7 of 7**; all 7 fall in the `<5min` age-at-send bucket (grouping table above). By the send-state semantics, `possibly_sent` marks a failure before/at the first receive boundary; "first-receive failure" for all 7 is that state's code meaning, not an independently observed per-record fact.
- Idle sentinel × sequence cross-check (script section "idle sentinel x exchange_seq cross-check"): `idle=-1 & seq==1` 10, `idle≥0 & seq≠1` 12 — the two partitions coincide exactly on all 22 failed records: every `idle_before_send_ms=-1` record has `exchange_seq 1` and vice versa.

## 6. Verdicts

1. **Are near-30-minute failures more frequent than their share of successes? — UNVERIFIED.** Ten of 22 failures occur at `conn_age_ms` in the 25–30 min band at failure (edges per §1: [25,30) minutes; none at ≥30 min), but the corpus has **zero** DEBUG completion records (§3), so the success denominator per age band does not exist. No rate or share is claimed; the success distribution over connection age is unknown, not assumed.
2. **Do failures cluster by protocol or idle-before-send time?** Protocol: all 22 records are `codex-responses`; no other protocol appears in the corpus, so **no cross-protocol comparison is possible — UNVERIFIED (single-protocol corpus).** Idle-before-send: among the 12 records where it is measured, all are <1.8 s, so there is **no observed cluster at long idle-before-send**; however 10 records lack the field and successes are uncountable, so a cluster *cannot be excluded either* — the honest statement is "no evidence of long-idle clustering among measurable failures; comparison against successes unverified."
3. **Server attribution — cannot be settled from client logs.** Close reasons (`1011 keepalive ping timeout`, `1006 abnormal closure`, bare EOF) and ages describe what the client observed; which party (provider, proxy, or local network) terminated the connection, and why, is outside the client's observable boundary. The 2026-12-01 analysis's H5/H6 mechanisms remain inference from client-side evidence only.

## 7. Next step (evidence-based)

**Defer building a read-only breakdown in `internal/serve/cmd/admin/diag/` until a capture containing both outcome records is available.** Evidence basis: all 85 scanned log files contain **zero** DEBUG completion records (§3), so a diagnostic aggregating *current* recorded logs cannot supply the missing success denominators — unavailable data cannot be fixed by querying recorded logs differently. No observed evidence shows current or future captures include DEBUG completion lines; whether they ever will is **UNVERIFIED**. Concretely: first obtain a capture (or enablement of DEBUG completion logging) that includes both `exchange completed` and `exchange failed` records; then a diag breakdown over that capture becomes justified — the WARN record already carries all required fields (§1), so no new transport instrumentation is needed. The diagnostic, when built, must remain read-only and must not expose session identifiers. (No code changed in this task; no diagnostic is proposed as fixing unavailable data.)

## 8. Unverified / open points

- Success denominators per protocol / age band / outcome: **missing data** (zero DEBUG completion records) — root cause of all UNVERIFIED verdicts above.
- **Which captured runs had DEBUG completion logging enabled at all: unknown.** The absence result is precise for the 85 enumerated log files (all lack completion records), but the corpus's completeness is not established: the script reads only those log-file globs, and whether any run had completion logging configured differently is undeterminable from the surviving files.
- Exchange-level cancellations (DEBUG `exchange failed`): counted separately by the script per §1's level-aware rule; the observed count is **0** in this corpus, so no failure record was misclassified as a cancellation or vice versa. Separately, 314 text-only `context canceled` lines carry no ws fields and remain unassigned/unverified — this is not evidence of zero cancellations.
- Party responsible for EOF/1006/1011 closes: outside client logs (§6.3).
- Age-at-send values are differences of event-time samples (§1): failures use `conn_age_ms - since_sent_ms`; completions' `conn_age_ms - exchange_ms` is **INFERRED/approximate** (no direct age-at-send field is logged); sub-second precision should not be trusted.
