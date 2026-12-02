# Analysis notes — agent root decomposition (session), tasks #181 / #114

Evidence file for `docs/plans/2026-12-01-agent-root-decomposition-session.md`.
Base commit: `9a58bac67a89f56fc02c4d56fb67f2872a250d8d` (worktree clean at this
commit; only the two deliverable docs paths changed). **No source edits, no Go
command, no git writes, no guard run were performed for this deliverable.**

## Anchors actually read this session (verified by grep/read at HEAD)

| item | anchor |
|---|---|
| `sessionAgent` struct | internal/agent/agent.go:226 (`type sessionAgent struct`) |
| `bindDiskCaps` / `diskCapsRef` mutex pair | internal/agent/agent.go:460 / :467 |
| `turnStream` struct | internal/agent/agent_turn_stream.go:211 |
| `turnStream` callback-invocation/locking doc comment (risk 6 evidence) | internal/agent/agent_turn_stream.go:179–210 — fantasy invokes all callbacks sequentially from one loop, never concurrently (:189–195); `currentAssistant` shared with ticker goroutines, always under `mu` (:196–198); `stepMessages`/`stepTools` asymmetric mu-lock investigated as task #941, safe only via the sequential-invocation guarantee (:199–210) |
| `contextBudgetHost` interface | internal/agent/agent_compaction.go:35 |
| `turnBudget` struct (1 field) | internal/agent/agent_compaction.go:56 |
| `sessionOwnership` struct | internal/agent/agent_ownership.go:34 (fields incl. closure fields mailboxes/sessions/hasSummarizeQueue/armQueuedBuildRetention at :36–39) |
| `ownershipHost` interface | internal/agent/agent_ownership.go:27–32 (embeds `SessionAgent`; adds restartOrphanedWithRetry, diskCapsRef, onOwnershipSessionIdle) |
| `contextBudgetHost` interface | internal/agent/agent_compaction.go:35 (17 signatures incl. embedded `compactionHost`, read in full) |
| `compactionHost` interface | internal/agent/agent_compaction.go:334–337 (compactionSessions, compactionMessages) |
| `reservedOwnership` struct | internal/agent/agent_ownership.go:806 |
| `agentcall.SessionAgent` interface — **26 methods counted from source** (list in §Interface) | internal/agent/runtime/contract/agentcall/session_call.go:316–406 |
| `SetTimeoutOptions` root method | internal/agent/agent_options.go:150 |
| Guard scripts (read, semantics quoted below) | .githooks/check_dir_entries.sh, check_dir_files.sh, check_file_size.sh (`MAX_LINES=1000`), check_file_size_900.sh (`MAX_LINES=900`) |
| Ratchet rows | .githooks/dir_entries_allowlist.txt `internal/agent 38`; .githooks/dir_files_allowlist.txt `internal/agent 579` |
| Child-import viability example | internal/agent/runtime/exec/turnstep/turn_budget.go imports `runtime/contract/agentcall` + `runtime/exec/watchdog`, NOT the root agent package |
| S4/S5 layout re-check (this session, docs-only) | agent_turn_stream.go retains `turnStream` type/constructor; agent_turn_step.go deletability NOT established by the survey (only the 12 moved receiver methods were surveyed in it — free functions/types were not enumerated); finalization_queue_reservation.go keeps its 3 root methods until S5 |
| Field-exposure test example | internal/agent/cache_diagnostics_test.go:80–93 (`ts.promptPrefix = ...`, `ts.prepareStep(...)`, `ts.stepMessages`) |

All other line references below are UNVERIFIED unless listed in this table.

## Preserved command output

Command (run from repo root, file-arg driven, no stdin):

```
python -X utf8 -I docs/plans/2026-12-01-agent-root-decomposition-analysis-session/survey_receiver_fields.py .
```

Output preserved verbatim in `survey_output.txt` (**333 lines**, rerun this
session after the script fixes below; rerun after this session's docstring edit
must remain byte-identical — the docstring is not printed). Marks per field:
`R`, `W`, `R+W` (both in
the same method — the previous `mark = W else R` collapsed this and lost reads,
e.g. `onTextDelta` `phase:R+W` was previously reported W-only), and `ADDR`
reported separately (`f:ADDR` / `f:R+ADDR`) — address-taking is no longer
conflated with write.

**Notation note:** the output's per-method marks join with `+` (`phase:R+W`,
`coord:R+ADDR`); this doc and the main doc use the same `R+W` spelling. The
older `R/W` spelling in prior drafts is retired.

**Classification caveat (syntactic heuristic, not exact truth):** every count
below is per **occurrence of `recv.field` text**, classified by what immediately
follows it. This can (a) mark a field R when it is only an argument to a callee
that actually writes it (limitation 1), and (b) miss indirect writes via an
alias (`x := recv.f; x.y = 1` records `recv.f` as R and never sees the write).
So the tables are a syntactic heuristic; a compile + write-barrier check is the
authoritative truth.

**Preserved-output erratum (kept verbatim intentionally):** the printed
limitation "3. No alias resolution: x := recv.f then x.y = 1 counts as one
WRITE of f" **mischaracterizes the code**: `classify_occurrences` inspects only
text after the `recv.f` token and marks it R; the `x.y = 1` write is invisible.
The sentence stays in the printed output so reruns remain byte-identical with
`survey_output.txt`; it is corrected in the script docstring and here.

Script fixes made this session (A):
- per-field kinds are a SET; a field read and written in one method reports both
  marks (e.g. `currentAssistant:R+ADDR`, `phase:R+W`);
- `&recv.f` is now `ADDR`, not `W` — taking an address is not itself a write;
  old `W&` marks are gone (`runTurn`'s `coord`/`notify` are now `R+ADDR`);
- `WRITE_OPS` is now actually used to build the operator regex, the invalid Go
  token `&&=` was removed, and `&^=` (AND-NOT) was added;
- limitation text updated accordingly (limitations 7 and 8 in the output).

Corrected headline counts (from the rerun output):

| receiver | methods | notable (R / W / ADDR #methods) |
|---|---|---|
| `*sessionAgent` | 110 | `coord` R=13 ADDR=1 (no plain W), `sessions` R=11, `messages` R=6, `runWg` R=5; plain writes: `diskCaps` W=1, `timeoutExtendsOnProgress`/`timeoutHardCap` W=1 each; ADDR: `coord` 1, `notify` 1 (`runTurn`). NOTE: the previous output's `config:W` in `processWorkspace` was a false positive (package-qualified `config.WorkspaceHome()` misparsed); the rerun shows `config` R=2 W=0. |
| `*turnStream` | 37 | `call` R=17, `mu` R=16, `a` R=17 ADDR=2, `currentAssistant` R=15 W=1 ADDR=1; `phase` R=1 W=5, `retryStale` R=1 W=3; `progress` R=5 ADDR=2; ~15 single-write bookkeeping fields |
| `*turnBudget` | 11 | `summarizeQueue` R=6 W=0 |
| `*sessionOwnership` | 9 | `host` R=3 |
| `*reservedOwnership` | 1 | `claimed` R=1 |

`ts.a` pass-through (metric = **# distinct methods with at least one occurrence**,
the output's `-- ts.a summary` line, NOT raw occurrence counts): reads
messages(12), coord(5), sessions(4), disableAutoSummarize(2), activeRequests(1),
tools(1); no direct writes observed. (Earlier drafts quoted per-occurrence-style
numbers 19/12/8/3 — those were not this output's metric and are withdrawn.)

## git grep / count evidence (base HEAD, exact commands)

```
git grep -l "func (a \*sessionAgent)" -- internal/agent   # 16 files (13 agent*.go + background_component.go, drain_component.go, finalization_queue_reservation.go, finalization_wiring.go)
git grep -l "func (ts \*turnStream)" -- internal/agent    # 4 files (agent_turn_failure/step/stream.go, finalization_queue_reservation.go)
git grep -lE "func \(t \*turnBudget\)|func \(so \*sessionOwnership\)|func \(r \*reservedOwnership\)" -- internal/agent   # 3 files (agent_compaction.go, agent_ownership.go, agent_turn_failure.go)

# External importers of the SessionAgent interface TYPE (minimum-proof evidence):
git grep -l "agentcall\.SessionAgent" -- '*.go' ':!internal/agent' ':!docs'   # 0 files (observed zero; internal/app tests hit agentcall.ProviderMaxRetries, a constant)
# Current adapter/construction dispersion (observed, NOT a file-count minimum):
git grep -l "&sessionAgent{" -- 'internal/agent'                             # production+test construction sites (39 test files per test section)
git grep -l "turnStream{"     -- 'internal/agent'                             # turnStream construction sites (22 test files per test section)

# Production-file arithmetic (explicit list, not a wildcard sum):
ls internal/agent/*.go | grep -v _test | wc -l   # 48  <- MAIN STAGE BASE: 48 direct production files at internal/agent root
# of which the 14 non-test agent*.go files (explicit list incl. agentic_fetch_tool.go, which is
# tool-cluster, not session) total 8,930 lines:
#   agent.go 598, agent_codex_recovery.go 322, agent_compaction.go 818, agent_control.go 634,
#   agent_options.go 274, agent_ownership.go 855, agent_run.go 855, agent_title.go 580,
#   agent_tool.go 263, agent_turn.go 861, agent_turn_failure.go 830, agent_turn_step.go 896,
#   agent_turn_stream.go 780, agentic_fetch_tool.go 364
# WARNING: `wc -l internal/agent/agent*.go` = 15,450 is a 45-file sum INCLUDING tests and
# agentic_fetch_tool.go; it is NOT a 14-source-file sum. Do not quote it as one.

git ls-files -- 'internal/agent/*.go' 'internal/agent/**/*.go' | wc -l              # 1217 tracked .go in package (all subdirs)
git ls-files -- 'internal/agent/*.go' 'internal/agent/**/*.go' | grep -c "_test.go" # 867 test files
git ls-files -- 'internal/agent/*.go' 'internal/agent/**/*.go' | grep -vc "_test.go"# 350 production files
```

## Directory evidence (base HEAD, observed)

```
ls internal/agent/runtime/exec
# drainctl mailbox responsesws sessionprompt turnstep watchdog  -> 6 child dirs now
ls internal/agent/runtime/exec/turnstep   # 7 production files + 3 test files = 10 files today
ls internal/agent | sort                  # child dirs today: agentresult prompt provider runtime safety templates testdata tools
```

Post-inflight expectation (operator-provided, UNVERIFIED in this tree): a
titlegen child dir appears under runtime/exec → 7 child dirs; the failure lane
moves files into turnstep → turnstep reaches **9 production files**, leaving
**one** source-file slot against the 10-file limit. Arithmetic: with 7 child
dirs after titlegen, only **3** more new child directories fit under the 10-dir
limit; the four decomposition candidates (§4 of the main doc) therefore cannot
each get their own new child dir — at most three can; the fourth must reuse
turnstep's single remaining file slot, wait, or use another approach. **No new
component package is placed directly under `internal/agent`.**

## Guard semantics (read from the scripts this session — not run)

- `.githooks/check_dir_entries.sh`: `MAX_FILES=10`, `MAX_DIRS=10` (relaxed
  2026-11-30 from a 7-element sum); test files do NOT count by default; excess
  = max(0, files−10) + max(0, dirs−10); ratchet allowlist
  `dir_entries_allowlist.txt` fails on GROWTH and demands removal once a listed
  dir is within limits. Current observed rows: `internal/agent 38`,
  `internal/agent/tools/mcp 5`, `internal/app 4`. Root excess 38 = 48 root
  production files − 10. 880 lines is an operator TARGET, not a current guard.
- `.githooks/check_dir_files.sh`: legacy `MAX_FILES=21`, tests included; ratchet
  row `internal/agent 579` (row semantics quoted, not re-derived).
- `.githooks/check_file_size.sh`: `MAX_LINES=1000` with ratchet
  (`file_size_allowlist.txt`); `.githooks/check_file_size_900.sh`:
  `MAX_LINES=900` with its own ratchet (`file_size_900_allowlist.txt`). No
  internal/agent session files appear in either list (only mcp files observed).

## Interface (counted from read source)

`agentcall.SessionAgent`, internal/agent/runtime/contract/agentcall/session_call.go:316–406,
**26 methods** (counted, not estimated): Run, ReserveExclusive, ReleaseExclusive,
RunWithReservedOwnership, SetModels, SetTools, SetSystemPrompt,
SetSystemPromptPrefix, SystemPrompt, Cancel, CancelAll, ShuttingDown,
IsSessionBusy, IsBusy, QueuedPrompts, QueuedPromptsList, ClearQueue,
QueueMessage, InterruptAndReplace, InjectMessage, Summarize, SummarizeQueued,
TakeSummarizeQueue, CancelQueuedSummarize, SetTimeoutOptions, Model.

- `SessionAgent` method names/signatures that ARE interface-required include
  `SetTimeoutOptions` and `Model` (contrary to an earlier draft that called
  SessionAgent methods "interface-bound" loosely — the earlier draft also wrongly
  implied more members were interface-mandated).
- External importers of the `agentcall.SessionAgent` TYPE:
  `git grep -l "agentcall\.SessionAgent" -- '*.go' ':!internal/agent' ':!docs'`
  → **zero Go files**. The 7 internal/app test hits reference
  `agentcall.ProviderMaxRetries` (a constant), not the interface. So the claim
  that outside packages pin this interface is **UNVERIFIED / not substantiated**;
  the interface is consumed within internal/agent (root satisfies it, contract
  children import it).
- Root-side dispersion (observed, NOT a minimum): `func (a *sessionAgent)` in
  16 files; `func (ts *turnStream)` in 4; budget/ownership receivers in 3.

## Root-file minimum: WITHDRAWN

The previous "proven ≥4 root session-cluster files" claim is **withdrawn**.
Go permits many declarations/adapters in one file; nothing in the Go language
forces the struct, constructor, interface impl, admission latch, and disk-caps
pair into distinct files, so no exact minimum can be proved by name alone.
`git grep -l` counts above are **observed current dispersion only**. The exact
minimum is **UNVERIFIED**. What CAN be bounded arithmetically from measured
lines: the 13 session-cluster production files total 8,566 lines (8,930 incl.
agentic_fetch_tool.go). Against the 880-line operator target, any packing into
files of ≤880 lines needs at least ⌈8566/880⌉ = **10 files** (⌈8930/880⌉ = 11
incl. the tool file) — a theoretical line-cap lower bound on THIS membership,
not a proof that any particular packing exists, and not a Go-language minimum.
Scope: this bound applies ONLY IF that full BASE 13-file code remains in the
root; it is NOT a lower bound on the post-decomposition root file count,
because the decomposition moves most of that code into child components, so
the post-move root can be (and is expected to be) smaller. It must not be
represented as a proof of a few-file root minimum.
Whether "few files" (≈10–12) are plausible depends on whether the root-only
adapter/interface/constructor surface plus residual methods can be packed under
the cap; the measured line counts of that named surface (agentcall-fulfilling
forwarders, struct+constructor, capsMu/diskCaps pair) have NOT been summed
here, so the achievable minimum stays **UNVERIFIED**. Feasibility should be
assessed against the 880-line operator target; which artifacts can actually
live together (e.g. capsMu/diskCaps pair + struct + constructor in one file)
is a design question resolved only by doing the work — UNVERIFIED.
Note also: base `agent_turn_step.go` is already 896 lines, i.e. the 880 target
is exceeded at base even before any move; 880 is modeled separately from the
actual 900/1000 guard limits.

## Tests touching private fields (recomputed per category, exact commands)

```
git grep -l -E "\bts\.[a-z][A-Za-z0-9_]*" -- 'internal/agent/*_test.go' | wc -l   # 29
git grep -l "&sessionAgent{" -- 'internal/agent/*_test.go' | wc -l                # 39
git grep -l "turnStream{" -- 'internal/agent/*_test.go' | wc -l                   # 22
{ ...union of the three queries... } | sort -u | wc -l                            # 53
git grep -lE "\ba\.(coord|sessions|messages|runWg|mailboxes|titleGens|admitMu|shuttingDown)\b" -- 'internal/agent/*_test.go' | wc -l   # 20
git grep -l "SessionAgent" -- 'internal/agent/*_test.go'                          # 267 files
```

The earlier draft's "analysis command union gives 54" / separate 29-39-22
framing was wrong: the three categories overlap; the measured union is **53**,
and the per-category counts are 29 / 39 / 22 (measured separately, commands
above). Field exposure verified by reading an example
(cache_diagnostics_test.go:80–93 sets `ts.promptPrefix`, calls
`ts.prepareStep`, asserts on `ts.stepMessages` — direct private-field and
method use). The earlier "package has 531 test files" claim was not computed;
the computed value is **867 tracked `_test.go` files** in internal/agent
(all subdirs), 350 production files.

## Honest verdicts

- No stage was built, compiled, tested, or guard-run in this deliverable. Every
  per-stage guard outcome in the main doc is **predicted/unverified**.
- The "≥4 root file minimum" is withdrawn (see above). The achievable root
  minimum is UNVERIFIED; the only proved figure is the ⌈8566/880⌉ = 10-file
  line-cap arithmetic lower bound for the current 13-file membership — and
  only under the condition that the full base membership code remains in the
  root; it is not a lower bound on the post-decomposition root (code moves to
  child components) and not a proof of a few-file root minimum.
- Risk-evidence read (main doc §6 risk 6): the `turnStream` doc comment at
  internal/agent/agent_turn_stream.go:179–210 was read in full this session;
  it documents sequential fantasy callback invocation (:189–195),
  `currentAssistant` always under `mu` because it is shared with ticker
  goroutines (:196–198), and the `stepMessages`/`stepTools` asymmetric lock
  ruled a non-race (task #941) solely by the sequential-invocation guarantee
  (:199–210). Any move of these receiver methods must preserve that sequencing
  and the lock-ownership split; the checkpoint/watchdog ordering risk (main
  doc risk 1) and the mailbox/inject drain double-receiver risk (risk 2)
  remain distinct from it.
- Stage table S0–S5 in the main doc holds design candidates, not a validated
  execution sequence; per-stage root file counts and guard outcomes are claims
  about a proposed layout, with the S4+ turns explicitly conditional on the
  post-inflight tree. S4 arithmetic on the stated layout is CONDITIONAL:
  S3's 45 − 1 (agent_turn_step.go, only if all its non-surveyed top-level
  declarations are moved/absorbed — UNVERIFIED) + 1 (root adapter file) =
  **45 if deleted, 46 if kept**; agent_turn_stream.go is retained
  (type/constructor), finalization_queue_reservation.go retained (root
  methods). S5 = 44 only under full absorption of that file's remaining root
  functions AND the S4 step-file deletion; 45/45/46 in the other three cases;
  excess rows = count − 10.
- The former S6–S11 merge table is **withdrawn as a route**: it was an
  unexplained sequence of arbitrary 4-file jumps over ~34 never-enumerated
  non-`agent*.go` root production files. The main doc §5.2 now carries a
  coverage table only (required deletions = count − 10; allowlist row =
  count − 10) plus the blocker that no stage-by-stage file mapping can be
  specified from evidence. The guarantee that every stage independently
  compiles and passes every guard is **NOT established** in this docs-only
  pass; the root-clean decision remains **unmet/unproven**. "Row must lower"
  is ratchet monotonicity, not proof guards pass — the preexisting guard
  scripts also include other ratchets (dir_files row 579, file_size 1000/900
  allowlists).
- Ownership/budget ports: the root `ownershipHost` interface
  (agent_ownership.go:27–32, embedding `SessionAgent`) and
  `contextBudgetHost` (agent_compaction.go:35, 15 own + 2 embedded
  `compactionHost` signatures) were read in full this session and are listed
  exactly in the main doc §2.2.1. The exact child-owned port shapes, the
  usability of the root `SessionAgent` embedding in a child, and the moved
  bodies' dependency closures remain UNVERIFIED; the root adapter is retained.
- Lane-day estimate (main doc §5.4): the ~11–20 lane-day range for S0–S5 is
  an **estimate only, UNVERIFIED** — no source work was done this session and
  the clean-root route is unproven, so there is no basis for calibration.
  Basis given: 6 guard-gated component stages over 13 files / 8,566 lines,
  plus the measured 53-file private-field test union (§2.4 commands above).
  It explicitly excludes the ~34 never-enumerated non-`agent*.go` root
  production files (§5.2 design gap), which are unscoped; any figure for that
  portion would be speculation. All numbers are order-of-magnitude, not
  commitments.
