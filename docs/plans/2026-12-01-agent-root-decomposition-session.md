# Agent root decomposition — session/turn/ownership/budget/options (tasks #181 / #114)

## 0. What this document is

Design + measurement only. **No source edits, no Go command, no git writes, and
no guard script was run for this deliverable.** Every compile/test/guard-green
statement below is a *predicted, unverified acceptance criterion for a future
stage*, not a result observed here. Verified vs predicted is labeled per stage
in §5.

- Base commit (observed): `9a58bac67a89f56fc02c4d56fb67f2872a250d8d`
- Supporting artifacts, all in
  `docs/plans/2026-12-01-agent-root-decomposition-analysis-session/`:
  - `survey_receiver_fields.py` — per-method receiver-field R/W/ADDR survey (fixed and rerun this session; §1)
  - `survey_output.txt` — verbatim output of the exact file run (**333 lines**)
  - `analysis.md` — anchor ledger (only anchors read this session), counts, exact commands
- **In-flight lanes are dependencies, not claims.** Nothing here is verified
  against any tree other than base HEAD; "expected post-inflight" numbers are
  operator-provided expectations, marked UNVERIFIED.

## 1. Method: per-method receiver field R/W/ADDR survey

For each named method on the target receivers (`*sessionAgent`/`a`,
`*turnStream`/`ts`, `*turnBudget`/`t`, `*sessionOwnership`/`so`,
`*reservedOwnership`/`r`) in non-test `internal/agent/*.go`, the script finds
every direct selector `recv.<ident>` and reports a kind SET per field:

- **R** — read; **W** — assignment / compound (now incl. `&^=`) / inc-dec /
  interior write; **ADDR** — `&recv.f`, reported **separately, not conflated
  with W** (address-taking is not itself a mutation).
- A field read AND written in the same method reports **both** marks
  (`phase:R+W`, `currentAssistant:R+ADDR`). The previous `mark = W else R`
  collapsed this and lost reads — fixed.
- **Erratum in the preserved output:** the printed limitation 3 ("x := recv.f
  then x.y = 1 counts as one WRITE of f") mischaracterizes the code — the
  script sees the direct `recv.f` as a READ (`f:R`) and never sees the `x.y`
  write. The printed sentence is left byte-identical with
  `survey_output.txt`; the script docstring and this doc are corrected.
- Marks print as `R+W` (e.g. `phase:R+W`); the `R/W` spelling in older drafts
  is retired.
- `recv.Ident(...)` is a callee selector (method, not field), excluded and
  printed per method.
- `ts.a.<host member>` accesses reported in a separate R/W/M table; its summary
  counts **distinct methods with ≥1 occurrence** (the output's `#methods` metric),
  not raw occurrences.
- **Syntactic heuristic, not mechanical exact truth:** classification happens per
  `recv.field` text occurrence by what immediately follows it. It can mark a
  field R when the value is only an argument handed to a callee that writes it,
  and it misses indirect writes via aliases (`x := recv.f; x.y = 1` records the
  direct `recv.f` as R; the write through `x` is invisible). Compile + write
  barrier is authoritative.

Exact run command (file-arg driven, no stdin, from repo root):

```
python -X utf8 -I docs/plans/2026-12-01-agent-root-decomposition-analysis-session/survey_receiver_fields.py .
```

**Limitations (accurate; also printed in the output):** no helper-method effect
traversal (a write inside a callee is not attributed to the caller); no
closure/method-value tracing beyond closure literals in the body; no alias
resolution — a direct `recv.f` is classified as R, and a later write through an
alias (`x := recv.f; x.y = 1`) is **invisible to the script** (the `x.y` write
is not attributed to `f`, and neither are later `x` reads); no promoted-field
knowledge (marked `(?)`); callee selectors excluded; ADDR does not resolve
whether the pointed-to value is later mutated; brace matching can shift on
pathological raw strings. A compile is the authoritative check.

## 2. Survey results (rerun at base HEAD)

### 2.1 Struct inventories (anchors verified at HEAD this session)

| type | anchor | fields |
|---|---|---|
| `sessionAgent` | internal/agent/agent.go:226 | 40 (per script inventory) |
| `turnStream` | internal/agent/agent_turn_stream.go:211 | 51 |
| `turnBudget` | internal/agent/agent_compaction.go:56 | 1 (`summarizeQueue`) |
| `sessionOwnership` | internal/agent/agent_ownership.go:34 | 5 |
| `reservedOwnership` | internal/agent/agent_ownership.go:806 | 5 |

### 2.2 Cluster membership by current file (from survey_output.txt; BASE measurement only)

The table below is the **base-HEAD shape**; several files it lists are owned by
in-flight lanes and are NOT post-flight targets (§2.2.1 turnrun exclusions, §6.5).
Base-only: it includes current `agent_turn_failure.go` receiver members, which
the failure lane is expected to move; current cluster line counts therefore must
not be reused as post-flight budgets. Expected post-flight owner shapes are
operator-provided and **UNVERIFIED** — not read in any tree here.

| cluster | file | members |
|---|---|---|
| turn step | agent_turn_step.go (896 ln) | 12 `*turnStream` methods (applyStepUsage, armProgressGuard, enforceRunawayCaps, onStepFinish, persistStepFinish, prepareStep, recordChainEvidence, recordStepFinish, recordStepHistory, recordStepProgress, stopConditions, stopStepTicker) |
| turn stream | agent_turn_stream.go (780 ln) | 20 `*turnStream` methods incl. streamCall, on*Delta/Tool*, takeToolReceipt |
| turn failure | agent_turn_failure.go (830 ln) | `handleStreamFailure`, `persistFailureFinish` (`*turnStream`); `drainDueInjects`/`handleWatchdogFire` flagged by the regex on both `*sessionAgent` and `*turnBudget` — **parse-artifact risk, hand-verify before any move** |
| turn orchestrator | agent_turn.go (861 ln) | `runTurn` (reads 9 root fields incl. `coord:R+ADDR`, `notify:R+ADDR`; 24 distinct root callee selectors — fan-out hub) |
| finalization | finalization_queue_reservation.go | `*turnStream`: beginFinalizationStep, markFinalizationStep, persistFinalizationCandidate; root: bindFinalizationDriverCall, restoreFinalizationCallContext, startExecution |
| compaction + budget | agent_compaction.go (818 ln) | 11 `*turnBudget` methods + root forwarders + `*Cfg` getters |
| ownership / reservation | agent_ownership.go (855 ln) | 9 `*sessionOwnership` methods + `reservedOwnership` + root forwarders; `RunWithReservedOwnership`/`runPreReservedOwnership` live in agent_run.go |
| options/config | agent_options.go (274 ln) | 9 root methods (SetTimeoutOptions + 8 resolvers) |

### 2.2.1 Exact candidate membership (design; every count cross-checked against survey_output.txt)

This is the requested exact partition. Members are named from the survey output
and read source; anything not readable from those anchors is marked UNVERIFIED.

#### A. turnrun (step + stream + finalization engine) — target criteria per operator

**Assigned methods (exact, by source file):**

- `agent_turn_step.go` — 12 `*turnStream` methods: applyStepUsage,
  armProgressGuard, enforceRunawayCaps, onStepFinish, persistStepFinish,
  prepareStep, recordChainEvidence, recordStepFinish, recordStepHistory,
  recordStepProgress, stopConditions, stopStepTicker.
- `agent_turn_stream.go` — 20 `*turnStream` methods: beginAssistantStep,
  logCacheStepUsage, noteCacheRequest, onReasoningDelta, onReasoningEnd,
  onReasoningStart, onRetry, onTextDelta, onToolCall, onToolInputDelta,
  onToolInputEnd, onToolInputStart, onToolResult, onWarnings,
  persistTruncatedRetrySnap, prepareStepWithToolReceipts,
  recordToolReceiptError, streamCall, takeToolReceipt,
  truncateStaleRetryContentLocked.
- `finalization_queue_reservation.go` — 3 `*turnStream` finalization methods:
  beginFinalizationStep, markFinalizationStep, persistFinalizationCandidate.
  (Its ROOT methods bindFinalizationDriverCall, restoreFinalizationCallContext,
  startExecution stay root.)
- **Excluded from post-flight turnrun membership (in-flight lanes):** the
  `*turnStream` failure pair handleStreamFailure / persistFailureFinish
  (`agent_turn_failure.go`, failure lane) and all in-flight title/queue code.
  Arithmetic check: 12 + 20 + 3 + 2 excluded = 37 `*turnStream` methods, which
  matches the survey receiver count.
- **Root keeps:** `runTurn` (`agent_turn.go`; reads 9 sessionAgent fields incl.
  `coord:R+ADDR`, `notify:R+ADDR`; 24 distinct callee selectors) and the
  agentcall interface surface. Root-only.

**`turnStream` type and fields:** the type and ALL of its 51 private fields stay
declared in the root package (`agent_turn_stream.go:211`) — a child cannot
declare methods on it, so the child owns NEW engine type(s); which fields are
replicated into the child struct vs passed per call, and which fields are
root-referenced after the move (e.g. by tests — 29 files touch `ts.<field>`,
39 construct `&sessionAgent{`, 22 construct `turnStream{}`, union 53, §2.4), is
**UNVERIFIED** until designed. The 7 closure fields (bumpActivity, toolStarted,
toolFinished, startCheckpoint, stopCheckpoint, notifyUI, drainPendingUI) are
natural constructor-injected port members.

**Child-owned port members (≤12 each; signatures UNVERIFIED unless noted):**

- `turnData` (6): host field accessors mirroring the `ts.a` field reads used by
  step/stream methods — Messages, Sessions, Coord, ActiveRequests, Tools,
  DisableAutoSummarize (exact Go types: UNVERIFIED).
- `turnServices` (12): host method values used by step/stream/finalization
  methods — drainDueInjects, pullPendingNoticesForStep, getCacheControlOptions,
  effectiveStopToolGrace, workaroundProviderMediaLimitations, openrouterCost,
  recordMessageUsage, updateSessionUsage, ScheduleCacheKeepAliveFromCtx,
  ownWorkBatch, augmentUnknownToolResult, convertToToolResult (names from
  survey callee/pass-through tables; signatures UNVERIFIED — not read).
- `turnKeepalive` (7): the closure fields above, constructor-injected (types
  read from the struct: `func()`, `func() error`, etc.; exact set UNVERIFIED).

**Port constraint:** no port member may reference a root-owned private type
(`sessionAgent`, `turnStream`, `compositionPhase`, `turnProgress`, `loopDetail`,
`activeStallClock`, `drainAttempt`, `codexRecoveryState`, ...). Child-independent
contracts only: value types defined in the child (precedent read at
`runtime/exec/turnstep/turn_budget.go`: `SummarizeAdmission` with
`agentcall.SummarizeSnapshot`) or in `runtime/contract/agentcall`, or root-side
translations of `*sessionAgent`/`*turnStream`-typed signatures. Which existing
signatures need such translations: UNVERIFIED.

**Root adapter/delegate surface:** root keeps a small constructor/adapter that
builds the child engine per turn from root state (translating the port members
above) and keeps the agentcall-facing methods; the child calls back only through
the ports. Root adapter line count: UNVERIFIED.

#### B. turnpolicy (options/config) — exactly 9 methods, `agent_options.go` (274 ln)

| method | kind | receiver fields touched (survey) |
|---|---|---|
| SetTimeoutOptions | **interface-required** (`agentcall.SessionAgent` member, session_call.go:316–406) | `timeoutExtendsOnProgress:W`, `timeoutHardCap:W` — the only writes in the file |
| effectiveIdleTimeoutForCall | pure resolver | `streamIdleTimeout:R` |
| effectiveSessionPreambleMaxDuration | pure resolver | `sessionPreambleMaxDuration:R` |
| effectiveStopToolGrace | pure resolver | `stopToolGrace:R` |
| effectiveStreamWatchdogTick | pure resolver | `streamWatchdogTick:R` |
| effectiveTitleGenerationMaxDuration | pure resolver | `titleGenerationMaxDuration:R` |
| effectiveToolCleanupGrace | pure resolver | `isSubAgent:R toolCleanupGrace:R` |
| effectiveToolMaxDuration | pure resolver | `toolMaxDuration:R` |
| watchdogTimeoutPolicyForCall | pure resolver | `timeoutExtendsOnProgress:R timeoutHardCap:R` |

Assignment: the 8 pure resolvers move to a child `Policy` resolver type (fields
arrive as parameters — all are pure reads, per survey); root keeps
`SetTimeoutOptions` as the interface-fulfilling method (it cannot move: it
writes `sessionAgent` fields) and keeps thin resolver forwarders/method-values
for call sites (24 in runTurn etc.). agentcall interface delegation is
root-only; the child never satisfies the interface.

#### C. budget (compaction / summarizeQueue)

- True `*turnBudget` receiver methods (11, survey): agent_compaction.go —
  cancelQueuedSummarize, requeueSummarizeSnapshot, runSummarize, runSummarizeBody,
  summarize, summarizeNow, summarizeQueued, summarizeRequested,
  takeSummarizeQueue; agent_turn_failure.go — drainDueInjects, handleWatchdogFire
  (double-receiver regex flags, hand-verify before moving).
- Root **wrappers** (callee-only, no direct receiver access): Summarize,
  SummarizeQueued, TakeSummarizeQueue, CancelQueuedSummarize are
  `agentcall.SessionAgent` interface members (session_call.go:316–406) → stay
  root as forwarders; **`TryAdmitRun` is NOT an interface member** — it is a
  root-side wrapper (`tryAdmitRun` appears as a `contextBudgetHost` signature,
  agent_compaction.go, not in `agentcall.SessionAgent`); `SummarizeNow` is
  likewise a root wrapper, not interface-required.
- Fields: `turnBudget` has 1 field, `summarizeQueue` (R=6 W=0 outside
  construction). Precedent port: `SummarizeAdmission` (read anchor,
  turnstep/turn_budget.go).
- Root-side host interface read this session: `contextBudgetHost`
  (agent_compaction.go:35–52) = embedded `compactionHost`
  (agent_compaction.go:334–337: `compactionSessions() session.Service`,
  `compactionMessages() message.Service`) plus 15 own signatures:
  `tryAdmitRun() (func(), bool)`, `getMailbox(string)
  *mailboxpkg.Mailbox`, `Run(ctx, SessionAgentCall) (*fantasy.AgentResult,
  error)`, `abandonOwnershipWithHandoff(string, uint64)`,
  `effectiveStreamWatchdogTick() time.Duration`, `preparePrompt(...)`,
  `getSessionMessages(ctx, session.Session) (...)`, `openrouterCost(...)`,
  `updateSessionUsage(...)`, `recordMessageUsage(...)`,
  `streamIdleTimeoutCfg()`, `timeoutHardCapCfg()`, `timeoutExtendsOnProgressCfg()`,
  `dataDirCfg()`, `lockOptionsCfg()`. This is the existing root interface,
  listed exactly as read. Whether `*turnBudget` methods can move as-is depends
  on receiver conversion (`*turnBudget` methods are already on the budget type,
  but the moved code calls these host members via a receiver field) — the
  dependency closure of the moved bodies and the exact child-owned port shape
  are **UNVERIFIED**; the root adapter/host interface is retained in this
  design. No incomplete interface is claimed as exact.

#### D. ownership / reservation

- True `*sessionOwnership` methods (9, agent_ownership.go):
  abandonOwnershipWithHandoff, drainOrReleaseMerged, getMailbox,
  releaseExclusive, releaseSessionReservation, reserveExclusive, restartOrphaned,
  restartOrphanedWithRetry, tryReserveSession. Fields: 5, `host:R=3`.
- `reservedOwnership` type (agent_ownership.go:806, 5 fields; `claim`: claimed:R
  only — the CAS is inside an untraversed callee) moves as a child value type.
- Root **wrappers**: ReserveExclusive, ReleaseExclusive (agent_ownership.go)
  and RunWithReservedOwnership (agent_run.go) ARE `agentcall.SessionAgent`
  interface members → stay root as forwarders; **`runPreReservedOwnership`
  (agent_run.go) is unexported and is NOT an interface member** — it stays root
  as a private helper, not as an interface-fulfilling forwarder.
- Exact child port (`ownershipHost`) membership: the root-side host interface is
  now **read** (agent_ownership.go:27–32): it embeds `SessionAgent` and adds
  `restartOrphanedWithRetry(calls []SessionAgentCall) error`,
  `diskCapsRef() *DiskProviderRegistry`, `onOwnershipSessionIdle(sessionID
  string)`. Candidate child port members from current usage are therefore:
  `host.SessionAgent`, `restartOrphanedWithRetry([]SessionAgentCall) error`,
  `diskCapsRef() *DiskProviderRegistry`, `onOwnershipSessionIdle(string)`;
  plus the four closure **fields on `sessionOwnership` as read**
  (agent_ownership.go:36–39): `mailboxes`, `sessions`, `hasSummarizeQueue`,
  `armQueuedBuildRetention`. **Caveat:** embedding `SessionAgent` pulls root
  types (`sessionAgent`-satisfying interface, `SessionAgentCall`,
  `DiskProviderRegistry`); a child cannot reference a `SessionAgent` interface
  defined in the root package unless an alias/contract copy is made — the
  verbatim interface is NOT asserted usable in a child. The exact child-owned
  port shape (member grouping, closure promotion) is **UNVERIFIED**.

#### E. Stays root (not in any candidate)

`runTurn`; the `sessionAgent` struct + constructor; the capsMu/diskCaps pair
(bindDiskCaps/diskCapsRef, agent.go:460/467); the methods fulfilling the 26-member `agentcall.SessionAgent` interface (exact
member list in analysis.md; note `runPreReservedOwnership`, `TryAdmitRun`,
`SummarizeNow` are root wrappers NOT in that interface — whether every one of
the 26 is a literal forwarder vs promoted/directly implemented is UNVERIFIED) — read anchor,
agent_control.go:170: latches `admitMu`/`shuttingDown`, sweeps `mailboxes`,
reads `cancelAllGrace`/`runWg`/`titleGens`/`CacheKeepAliveComponent` per
survey); agent.go / agent_control.go / agent_run.go / agent_tool.go /
agent_title.go / agent_codex_recovery.go / drain_component.go /
background_component.go / finalization_wiring.go content.

### 2.3 Highlights (full table in survey_output.txt)

- `*sessionAgent`: 110 methods. Plain writes: `diskCaps` W=1 (bindDiskCaps),
  `timeoutHardCap`/`timeoutExtendsOnProgress` W=1 each (SetTimeoutOptions).
  ADDR: `coord` ADDR=1 and `notify` ADDR=1 (both in `runTurn` — address-taken,
  not writes). The previous output's `config:W` in `processWorkspace` was a
  false positive; the rerun shows `config` R=2 W=0.
- `*turnStream`: 37 methods; writes: `phase` W=5, `retryStale` W=3,
  `currentAssistant` W=1 (+ADDR=1), `progress` ADDR=2, ~15 single-write
  bookkeeping fields; `a` R=17 ADDR=2 (`&ts.a`).
- `ts.a` pass-through (metric = # distinct host methods touched, per the
  output's `-- ts.a summary`): reads messages(12), coord(5), sessions(4),
  disableAutoSummarize(2), activeRequests(1), tools(1); **no direct writes
  through `ts.a` observed**. (Earlier drafts' 19/12/8/3 were not this metric
  and are withdrawn.)
- `*turnBudget`: `summarizeQueue` R=6, W=0 outside construction.
- `*sessionOwnership`: only `host` R=3. `*reservedOwnership`: `claimed` R=1;
  the CAS itself is inside a callee the regex does not traverse.

### 2.4 Tests touching private fields (recomputed per category, exact commands in analysis.md)

| category | command | measured |
|---|---|---|
| files referencing `ts.<field>` | `git grep -l -E "\bts\.[a-z][A-Za-z0-9_]*" -- 'internal/agent/*_test.go' \| wc -l` | **29** |
| files constructing `&sessionAgent{` | `git grep -l "&sessionAgent{" ...` | **39** |
| files constructing `turnStream{` | `git grep -l "turnStream{" ...` | **22** |
| union of the three | `sort -u \| wc -l` | **53** (categories overlap; the earlier "54" was not a measurement) |
| files using root coord fields | explicit regex, analysis.md | **20** |
| files referencing `SessionAgent` in agent tests | `git grep -l SessionAgent` | **267** (earlier "14 test files" was wrong) |
| package test files | `git ls-files ... \| grep -c _test.go` | **867** (earlier "531" was not computed) |

Field exposure verified by reading an example: cache_diagnostics_test.go:80–93
sets `ts.promptPrefix`, calls `ts.prepareStep`, asserts on `ts.stepMessages`.
Consequence: field renames/retypes in these clusters are test-visible; stages
renaming fields must carry their test edits in the same stage.

## 3. Root file arithmetic (base HEAD)

| claim | value | evidence |
|---|---|---|
| internal/agent root, production (non-test) `.go` files | **48** (main-stage base) | `ls internal/agent/*.go \| grep -v _test \| wc -l`; script banner agrees |
| dir-entries excess of root | **38** (= 48 − 10) | guard formula; ratchet row `internal/agent 38` agrees |
| non-test `agent*.go` files | **14 files, 8,930 lines** (explicit list in analysis.md; includes agentic_fetch_tool.go — tool-cluster, not session) | per-file `wc -l` |
| **invalid figure** | `wc -l internal/agent/agent*.go` = 15,450 is a **45-file sum including tests**; must never be labeled a 14-source-file sum | measured |
| package-wide (all subdirs) | 1,217 tracked `.go`: 867 test, 350 production | `git ls-files` counts |
| `func (a *sessionAgent)` dispersion | 16 files | `git grep -l` |
| `func (ts *turnStream)` dispersion | 4 files | `git grep -l` |
| budget/ownership receiver dispersion | 3 files | `git grep -l` |
| **dispersion ≠ minimum** | the 16 files are where `*sessionAgent` methods live today; they do not bound the post-move root minimum | clarification, not a count |
| post-inflight root file count | **UNVERIFIED** (operator expectation ~40; base 48 is the only measured value, kept as measurement only) | other lanes not merged into this worktree |

**Interface anchor (read, counted):** `agentcall.SessionAgent`,
internal/agent/runtime/contract/agentcall/session_call.go:316–406, **26
methods** (exact list in analysis.md), including `SetTimeoutOptions` and
`Model`. External importers of the interface type outside internal/agent:
**zero Go files observed** (`git grep -l "agentcall\.SessionAgent"` outside
internal/agent and docs → none; internal/app tests use the
`agentcall.ProviderMaxRetries` constant, not the interface). Whether outside
packages constrain this interface is therefore **UNVERIFIED / unsubstantiated**.

### 3.1 What can and cannot be consolidated

- Go forbids methods on `*sessionAgent`/`*turnStream` in another package:
  decomposition is *type-extraction*, not file-moving. Children own NEW types;
  the root keeps forwarding/adapters.
- **Self-contained import viability (explicit):** child packages under
  `internal/agent/runtime/exec` **cannot import the root agent package** (import
  cycle and layering). The observed viable pattern (turnstep/turn_budget.go)
  is: children import `internal/agent/runtime/contract/agentcall` and sibling
  exec packages only; every host value arrives as a parameter or narrow port.
  Moving a root-defined type signature out requires a child-independent
  contract (interface/value types defined in the child or in agentcall) or a
  root-side translation; signatures that reference `*sessionAgent` cannot move
  as-is.
- **Root file minimum: none proved — requested proof, stated exactly.** The
  previous "≥4 root session-cluster files" proof is **withdrawn**: Go allows
  declarations/adapters to share files; nothing in the language forces
  struct/constructor/interface-impl/admission-latch/disk-caps-pair into
  distinct source files, so no force-separate filenames exist and none are
  fabricated. (b) The only arithmetic bound from explicitly measured lines:
  the session-cluster sums are **13 files excl. agentic_fetch_tool.go = 8,566
  lines; 14 incl. tool = 8,930 lines** (any other pairing is a misquote), so
  packing under the 880-line target needs at least ⌈8566/880⌉ = **10 files**
  (11 incl. the tool file) — a theoretical line-cap lower bound on this
  membership, NOT a proven achievable packing. Scope of this bound: it holds
  ONLY IF that full BASE 13-file code remains in the root; it is **not** a
  lower bound on the post-decomposition root, because this decomposition moves
  most of that code into child components, so the post-move root can be
  smaller. It must not be represented as a proof of a few-file root minimum. (c) git-grep evidence
  (commands in analysis.md): external importers of `agentcall.SessionAgent` —
  **observed zero** Go files, so the exact root minimum stays **UNVERIFIED**;
  construction dispersion: 39 test files build `&sessionAgent{`, 22 build
  `turnStream{}`; receiver dispersion 16/4/3 is observed, NOT a minimum and
  must not be confused with one. (d) **"Few files" answer:** ≈10–12 root files
  is plausible from the line arithmetic alone; whether the named root-only
  adapter/interface/constructor surface fits under the cap with it is
  UNVERIFIED (its line count was not summed).
- **File-size model:** base `agent_turn_step.go` is already 896 lines, i.e.
  the **880 operator target is already exceeded at base**. The 880 goal is
  modeled separately from the actual guards: `check_file_size.sh` MAX_LINES=
  1000 and `check_file_size_900.sh` MAX_LINES=900, both ratcheted; stages
  below track the 880 goal as a separate objective, never as a passing guard.
- Guard reality (read, not run): `check_dir_entries.sh` is **10 files / 10
  child dirs** with a growth-ratchet allowlist (root row `38`); legacy
  `check_dir_files.sh` `MAX_FILES=21` (row `579`); `check_file_size.sh`
  `MAX_LINES=1000` and `check_file_size_900.sh` `MAX_LINES=900`, both with
  ratchets. **880 lines is the operator target, not a current guard value.**

## 4. Candidate destinations (operator-provided requirements; not designed freely)

Post-inflight numbers are **operator-provided and UNVERIFIED in this tree**;
current HEAD is observed: runtime/exec has **6 child dirs** (drainctl, mailbox,
responsesws, sessionprompt, turnstep, watchdog) and turnstep has **7
production files** today. The operator states: after the failure move,
`runtime/exec/turnstep` has **9 production source files** — **at most one
additional turnstep source file exists**; after the title move, `runtime/exec`
has **7 child dirs** — so only **3 new child dirs** fit (limit 10), for **four**
candidate components. Hence exactly three candidates can get a new child dir
and the fourth cannot; no new package may be created directly under
`internal/agent`, and turnrun must not be designed into a folder that is new
at `internal/agent`.

**turnrun slot caveat (explicit):** using turnstep's single remaining source
file for turnrun works ONLY if the complete turnrun component fits in ONE file
≤880 lines (the moved step/stream/finalization bodies alone are 896 + 780 +
~part of 830+ lines at base, so a full verbatim move does NOT fit one ≤880
file); the operator notes append/merge into existing turnstep files is the
alternative — multi-file room is NOT assumed. If neither fits, turnrun has no
compliant destination in this arithmetic and must wait or redesign.

| candidate | destination | status |
|---|---|---|
| turnpolicy (options/config) | NEW child `internal/agent/runtime/exec/…` (e.g. `turnpolicy`) | new-dir slot 1 of 3 |
| budget (compaction/summarizeQueue) | NEW child `internal/agent/runtime/exec/budget` | new-dir slot 2 of 3 |
| ownership/reservation | NEW child `internal/agent/runtime/exec/ownership` | new-dir slot 3 of 3 |
| turnrun (step/stream/finalization) | turnstep's 1 remaining source slot (only if the whole component fits one ≤880-line file) or merge into existing turnstep files, or wait | **constrained / UNVERIFIED fit** |

Post-flight expected owner shapes (which child ends up owning titles/failure/
finalization files) are operator-provided dependencies and **UNVERIFIED — not
read in any tree here**; absence of the current `agent_turn_failure.go` /
title files by name is NOT claimed as a post-flight fact.

Import viability for all four: children cannot import the root agent package;
each must define child-independent contracts (ports/value types in the child or
in `runtime/contract/agentcall`) or rely on root-side translation of
`*sessionAgent`-typed signatures. Root-defined method signatures cannot move
verbatim (receiver rule); only types/ports can.

Port surfaces sketched (exact membership per §2.2.1; ≤12 members each) are
design candidates, not measurements: turnData/turnServices/turnKeepalive
(turnrun), ownershipHost (ownership), pure `Policy` (turnpolicy). No port
member references a root-owned private type; root translations or
child-independent contracts (§2.2.1) close that gap. These boundaries are the
possible cut lines; their adequacy is UNVERIFIED until a child compiles
against them.

## 5. Staged route to a clean root (≤10 root production files); design candidates, NOT a validated execution sequence; verified vs predicted labeled

**Honesty first: the requested complete stage plan was NOT delivered as a
validated route — the stages below are design candidates, not a proven
execution sequence. No stage below was built, compiled, tested, or guard-run
here. No stage is proven independently buildable + guard-clean from this desk. Exact
reasons: (1) methods cannot leave package `internal/agent` without new child
types wired through every call site across 48 root production files and 867
test files; (2) the post-inflight tree (titlegen + failure lanes) does not
exist in this worktree, so destination arithmetic is operator-supplied; (3) Go
commands are excluded from this docs-only deliverable. Every guard status in
the tables is explicitly **predicted / UNVERIFIED**. The smallest realistically
startable stage (S0) produces proof only and reduces no root count.**

Per-stage gate (future, exact commands — none run here):

```
go build ./... && go test ./internal/agent/...
bash .githooks/check_dir_entries.sh   # 10 files / 10 dirs, ratchet
python -X utf8 -I docs/plans/2026-12-01-agent-root-decomposition-analysis-session/survey_receiver_fields.py .   # drift diff (must stay byte-identical)
# legacy guards also in force: check_dir_files.sh (21, tests incl., row 579),
# check_file_size.sh (1000) and check_file_size_900.sh (900), both ratcheted;
# 880 is the operator TARGET — modeled separately below, never a passing guard
```

### 5.1 Component stages (S0–S5)

| stage | content | root files deleted | root files added | root production files after | allowlist excess after (files−10) | guard status |
|---|---|---|---|---|---|---|
| **S0 (smallest startable; proof only)** | create new child under runtime/exec with a pure `Policy` type + resolvers as NEW API; root untouched; rerun survey + build child only | 0 | 0 (child files only) | **48** (base, measured) | 38 (row must stay 38) | **predicted / UNVERIFIED** (exec dirs 7 after titlegen ≤10 — operator-provided) |
| S1 | root resolvers delegate to Policy; `agent_options.go` deleted; `SetTimeoutOptions` forwarder + residual absorbed into `agent.go` | 1 (agent_options.go) | 0 | 47 | 37 | **predicted / UNVERIFIED**; depends on resolver call sites (24 in runTurn etc.) |
| S2 | budget child: `Budget` type + the 9 compaction-file receiver methods move; root keeps interface forwarders (Summarize, SummarizeQueued, TakeSummarizeQueue, CancelQueuedSummarize ARE interface members; TryAdmitRun/SummarizeNow are root wrappers NOT in the interface) | 1 (agent_compaction.go) | 0 (forwarders absorbed) | 46 | 36 | **predicted / UNVERIFIED**; double-receiver `drainDueInjects`/`handleWatchdogFire` hand-resolved first |
| S3 | ownership child: `Ownership`/`Reservation` + 9 receiver methods; root keeps ReserveExclusive/ReleaseExclusive/RunWithReservedOwnership/runPreReservedOwnership forwarders | 1 (agent_ownership.go) | 0 (absorbed) | 45 | 35 | **predicted / UNVERIFIED** |
| S4 | turnrun: 12 step + 20 stream + 3 finalization methods onto new child engine type(s) in turnstep's single slot (only if the whole component fits one ≤880-line file) or merged into existing turnstep files (§4); failure/title methods NOT in membership (§2.2.1); `turnStream` type+fields stay root — hence `agent_turn_stream.go` REMAINS (it declares the type/constructor); `agent_turn_step.go` is deleted ONLY IF all its other top-level declarations (free functions/types beyond the 12 surveyed methods — NOT enumerated by the script) are moved/absorbed (UNVERIFIED closure), else it is kept; `finalization_queue_reservation.go` REMAINS (its 3 root methods stay root until S5) | 1 if agent_turn_step.go deletable, else 0 | 1 (root adapter/constructor file) | **46 if agent_turn_step.go is kept (45−0+1), 45 if deleted (45−1+1)** — conditional; the free-declaration closure is UNVERIFIED, so the deterministic 45 count is withdrawn | excess row = count − 10 (**36 if kept, 35 if deleted**) | **predicted / UNVERIFIED**; destination itself depends on the post-inflight tree |
| S5 | delete `finalization_queue_reservation.go` after its 3 root methods (bindFinalizationDriverCall, restoreFinalizationCallContext, startExecution) are absorbed; deletable ONLY IF every remaining root function in that file has a destination/absorption (UNVERIFIED — if any function has none, name it and it stays) | 1 (conditional on full absorption) | 0 | **44 if finalization fully absorbed AND S4 deleted agent_turn_step.go; 45 if finalization absorbed but step kept; 45 if finalization retained and step deleted; 46 if both retained** (conditional on the S4 outcome, itself UNVERIFIED) | excess rows = count − 10 (34/35/35/36 in the four cases) | **predicted / UNVERIFIED** |

### 5.2 Coverage to ≤10 after S5 — DESIGN GAP, not a route

**This is explicitly NOT a staged route to a clean root.** After S5 the derived
root production count depends on the S4/S5 conditionals: **44 / 45 / 45 / 46**
(full finalization absorption × agent_turn_step.go deletion — both UNVERIFIED),
so reaching ≤10 requires **count − 10** additional root file deletions (formula:
required deletions = count − 10; each intermediate stage's allowlist row =
count − 10, since the row is files−10) — i.e. 34, 35, 35, or 36 respectively. **Blocker: no stage-by-stage file mapping can be specified from
evidence.** The 48 base root production files are inventoried by name only for
the 14 `agent*.go` files (analysis.md); the remaining ~34 non-`agent*.go` root
files were never enumerated, so no exact merge/delete schedule exists. The
arbitrary 4-file-jump table that previously occupied this slot (S6–S11
"merges") was **withdrawn** as an unexplained, unevidenced route.

Candid coverage table (arithmetic only; every value is count − 10 by formula):

| milestone | root production files | required cumulative deletions from post-S5 | allowlist row (files−10) | guard status |
|---|---|---|---|---|
| post-S5 (derived, conditional) | 44/45/45/46 (UNVERIFIED) | 0 | count − 10 (34–36) | not run / UNVERIFIED |
| interim | k (any k from the post-S5 conditional count down to 10) | count − k | k − 10 | **NOT ESTABLISHED** |
| target | 10 | count − 10 (34–36) | 0 (row deletable) | **NOT ESTABLISHED** |

Which merges are feasible, in what order, and which files pair together can
only be decided at execution time against actual line counts (merges must stay
≤880 target / ≤900 / ≤1000 guard caps; Go imposes no filename constraints,
§3.1).

**Explicit honesty statement:** the requested guarantee that **every stage
independently compiles and passes every guard is NOT established in this
docs-only pass** — nothing was built, compiled, tested, or guard-run here. The
root-clean decision remains **unmet / unproven**. Note also that "the allowlist
row must lower" is only the ratchet's monotonicity property; it does NOT prove
guards pass: the guard suite also includes other ratchets and limits not
re-derived here — legacy `check_dir_files.sh` (MAX_FILES=21, tests included,
row `internal/agent 579`) and the two line-count guards
(`check_file_size.sh` MAX_LINES=1000, `check_file_size_900.sh` MAX_LINES=900,
each with its own ratchet allowlist) — all of which must independently pass at
every stage, and none of which is proven for any stage below.

### 5.3 The 880-line goal (separate from guards)

At base, `agent_turn_step.go` is **896 lines** — the 880 target is already
exceeded before any move, while the 900/1000 guards still pass. The 880 goal is
tracked as its own objective (e.g. during S4's turnstep landing or a dedicated
split), never claimed as a guard pass. No stage here is claimed to satisfy it.

**No stage below was built/tested/guard-run in this deliverable. All "after"
numbers are design claims about a proposed layout.**

## 5.4 Rough lane-day estimate (estimate only — UNVERIFIED, no source work done)

This is a rough, uncalibrated range, not a commitment and not a calibrated
fact. No stage was built, compiled, tested, or guard-run in this deliverable,
and the clean-root route (§5.2) is unproven, so the estimate itself is
**UNVERIFIED**.

- **S0–S5 component work**: ~8–14 lane-days. Basis: 6 staged moves of the
  13 session-cluster production files (8,566 lines, §3) into the §2.2.1
  candidate clusters, each stage needing compile + review + the full guard
  suite; the wide range reflects that receiver-field adjacency (§2) reduces
  but does not eliminate per-file breakage risk.
- **Test migration/review**: ~3–6 lane-days. Basis: the measured union of 53
  test files touching private fields (§2.4), plus 20 files reaching root
  fields directly — fixtures must move in-stage or constructors must stay
  compatible (§6 risk 3).
- **Guard-stage overhead** (ratchet re-ratcheting, review, reverts): already
  folded into the per-stage ranges above; if a stage fails to land cleanly,
  add ~1–2 lane-days per failed attempt.

**Rough total for S0–S5: ~11–20 lane-days.** This estimate **excludes** the
~34 never-enumerated non-`agent*.go` root production file consolidation
(§5.2 design gap): that work is unscoped, so no defensible range exists for
it; it could plausibly add a comparable amount again, but that is speculation,
not an estimate. Treat all figures here as order-of-magnitude only.

## 6. Risks

1. **Writer order**: `onTextDelta` writes `phase` (R+W) and takes
   `&currentAssistant` (ADDR), calls `startCheckpoint`; `stopStepTicker` writes
   `phase` and calls `stopCheckpoint` (survey rows). Any move reordering
   ticker-stop vs checkpoint-stop changes crash-persistence. Kept in one stage.
2. **Injected mailbox drain**: `drainDueInjects`/`handleWatchdogFire` flagged on
   both `*sessionAgent` and `*turnBudget` (regex artifact risk) — hand-verify
   before S2.
3. **Tests on private fields**: 29/39/22 (union 53) per §2.4 — S4/S5 must move
   fixtures in-stage or keep constructor compatibility.
4. **Epoch/ownership perimeter**: `reservedOwnership.claim` is a one-shot era
   token (struct read at agent_ownership.go:806); S3 must not reorder claim
   ordering. Exact seam-test anchors: UNVERIFIED (not re-read).
5. **Lane-owned files (do not design against current shapes)**: title, failure,
   checkpoint, and finalization files/methods are owned by in-flight lanes.
   Their *current* methods/files at base HEAD are excluded from post-inflight
   target membership; their *future* child destinations (titlegen under
   runtime/exec; failure into turnstep) are operator-provided and **UNVERIFIED
   — future state not read here**. Base HEAD is used for measurement only.
6. **Turn-engine callback sequencing / lock ownership** (source read this
   session, internal/agent/agent_turn_stream.go:179–210): fantasy invokes every
   `turnStream` callback for one `agent.Stream` call **sequentially from a
   single loop, never concurrently with each other** (agent_turn_stream.go:
   189–195). Field-sharing invariants documented at that anchor: (a)
   `currentAssistant` is shared with this turn's ticker goroutines
   (turnCheckpointWriter, turnUINotifier, peakHoursWatcher) and is therefore
   **always touched under `mu`** (agent_turn_stream.go:196–198); (b)
   `stepMessages`/`stepTools` are written under `mu` in `prepareStep` but read
   without `mu` in `onStepFinish`'s `applyStepUsage` — investigated as task
   #941 and **not a real race** only because those callbacks never run
   concurrently with each other and no ticker goroutine reads either field
   directly (agent_turn_stream.go:199–210); the surrounding `mu.Lock` is
   vestigial, kept deliberately. Consequence for any move of these receiver
   methods onto child engine types: the move must preserve the sequential
   callback invocation assumptions (no child design may introduce concurrent
   callback entry points, extra worker goroutines into the callback path, or
   deferred/queued callback dispatch) and must preserve the existing lock
   ownership split exactly — `currentAssistant` stays under `mu` wherever it
   lands; the asymmetric `stepMessages`/`stepTools` locking may not be
   "regularized" (e.g. by adding or removing locks) as part of a move, since
   its safety rests on the sequential-invocation guarantee, not on the lock.
   This is distinct from risk 1 (checkpoint/watchdog stop ordering) and risk 2
   (injected mailbox drain / `drainDueInjects`/`handleWatchdogFire` double
   receiver): those address ordering and parse-artifact questions; this risk is
   about concurrency/sequencing invariants of the callback engine itself.

## 7. Dependencies

S0 first (proof only). S1 before S2/S3 (resolvers consumed by summarize path).
S2 ∥ S3. S4/S5 last: consume budget + ownership ports and depend on the
post-inflight turnstep slot arithmetic (§4), which is UNVERIFIED. The coverage
to ≤10 (§5.2) is a design gap: no post-S5 merge route can be specified from
evidence until the ~34 non-`agent*.go` root production files are enumerated,
and no stage there is claimed to compile or pass guards.

## 8. Remaining doubt / unverified register

- Exact minimum root-side file count: **UNVERIFIED**; previous ≥4 bound withdrawn;
  only the ⌈8566/880⌉ = 10-file line-cap bound is arithmetic — and it bounds the
  packing of the BASE 13-file membership ONLY IF that full code remains in the
  root; it is NOT a lower bound on the post-decomposition root (code moves to
  child components) and must not be read as a proof of a few-file root minimum.
- Post-inflight root file count (~40), turnstep 9 prod files, exec 7 child dirs,
  titlegen/failure lane destinations: **operator-provided, UNVERIFIED**.
- turnrun-in-one-turnstep-file fit (whole component ≤880 lines): does NOT hold
  for a verbatim move at base line counts (896+780+…); append/merge outcome
  UNVERIFIED.
- Signatures for turnData/turnServices/turnKeepalive port members: UNVERIFIED
  (names from survey output; sources not read this session).
- Exact child-owned ownership port shape: UNVERIFIED. The root
  `ownershipHost` interface and the four `sessionOwnership` closure fields
  (`mailboxes`, `sessions`, `hasSummarizeQueue`, `armQueuedBuildRetention`)
  are read (§2.2.1 D), but the member grouping an actual child port needs, and
  whether the embedded `SessionAgent` interface can be reused verbatim (it
  pulls root types), are not established.
- Budget port dependency closure: the root `contextBudgetHost` interface is
  read and listed exactly (§2.2.1 C), but the receiver conversion and the
  dependency closure of the moved bodies are UNVERIFIED; the root adapter is
  retained.
- The ~34 non-`agent*.go` root production file names: not inventoried, so the
  post-S5 coverage to ≤10 is a design gap (§5.2); no stage-by-stage route and
  no per-stage compile/guard guarantee exists — the root-clean decision is
  unmet/unproven.
- Survey counts are a syntactic heuristic (per-occurrence); indirect writes and
  callee effects are not exact. Printed output limitation 3 erratum: see §1.
- External (outside internal/agent) consumers of `agentcall.SessionAgent`: none
  observed in Go code; constraint strength UNVERIFIED.
- Whether the four port sketches (§4) are sufficient for each child to compile:
  UNVERIFIED.
- `dir_files_allowlist.txt` row 579 semantics: quoted, not re-derived.
- SetTimeoutOptions-vs-Run race semantics: not re-read this session.
- Mailbox design doc: cited from prior session, not reopened.
- Double-receiver `drainDueInjects`/`handleWatchdogFire`: flagged, unresolved.
- Every compile/test/guard-green statement in §5: predicted, unverified. The
  §5.2 coverage table is arithmetic only; per-stage compile + all-guard pass is
  NOT established, and "row must lower" (ratchet monotonicity) is not proof
  guards pass — the guard suite includes other ratchets (dir_files 579,
  file_size 1000/900) not re-derived here.
- Anchors not listed in analysis.md's read-this-session table: UNVERIFIED.
