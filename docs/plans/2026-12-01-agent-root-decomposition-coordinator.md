# Agent-root decomposition — coordinator analysis and staged design, rev C (Tasks #181 / #114)

Design only. **No Go command was run in any session that produced this
document**; every compile/test/guard outcome here is a **prediction marked
UNVERIFIED**. This revision C corrects rev B per an independent audit; where a
number cannot be proven, it says UNVERIFIED rather than publishing a plausible
figure.

**Base snapshot and staleness (read first).** Every source fact in this
document is anchored to **HEAD `9a58bac67a89f56fc02c4d56fb67f2872a250d8d`**
(the base this worktree was cut from). At audit time `origin/main` has already
advanced to **`3e49f1a0c`**, which the title lane's work is merged into.
Nothing in this document is a claim about current `origin/main`; the lane
snapshot (§7) is a **dated snapshot taken 2026-12-01 at base `9a58bac67`** and
is stale by construction. "Today" facts are not asserted anywhere.

## 0. Central question, answered honestly

**"What is the minimum number of root files after decomposition, and is the
10-file target reachable?"**

**Minimum and 10 feasibility are UNRESOLVED.** The only computable number is
the **baseline: 48 non-test root `.go` files** at `9a58bac67` (§2). No
endpoint count is derivable: the candidate stage sequence moves *rows*, not
whole files, for five mixed-family files (§4), the retained root adapters have
never been enumerated, and the destination capacity for two candidate stages
is already exceeded as specified (§6). Rev B's "12 files at the endpoint /
excess 2" figure is **RETRACTED** — it counted two production files as fully
out of the root while `finalization_wiring.go` has a nonempty root remainder
and `finalization_queue_reservation.go` retains `*sessionAgent` methods
(§4). No fictional post-stage count replaces it.

What IS mechanically supported: the baseline, the guard semantics, the
regenerated field graph (§3), the measured destination package sizes (§6), the
importer counts (§8), and a **proposal** sequence (§6) whose per-stage file
arithmetic is explicitly UNVERIFIED.

## 1. Verification status

- Go toolchain: **not used**. `go build`, `go vet`, tests, both dir guards
  (`check_dir_entries.sh`, `check_dir_files.sh`), `check_file_size*.sh` and
  the layers guards: **not executed by any contributing session**. Every
  "passes the guard" statement anywhere below would be a prediction; none is
  made. Compiler/guard results are UNVERIFIED for every stage.
- Git reads, `ls`/`wc -l`, and the two stdlib Python analyses were run; their
  exact commands and outputs are quoted.

## 2. Baseline at `9a58bac67` (verified, base-specific)

- `internal/agent` root: **579 tracked `.go` files** (matches
  `.githooks/dir_files_allowlist.txt:27`), **48 non-test**, **531 `_test.go`**.
  Non-test root total: **30,659 lines** (`wc -l`).
- Dir-entries excess of `internal/agent` at baseline: **38**
  (`48 − 10` non-test files; 6 child code dirs ≤ 10; allowlist
  `.githooks/dir_entries_allowlist.txt:21` = `internal/agent 38`).
- Top root files by lines (`wc -l`): `agent_turn_step.go` 896,
  `coordinator_run.go` 883, `tools_component.go` 882,
  `coordinator_run_queue_call.go` 876, `contract_bridge.go` 876,
  `coordinator_interrupt.go` 873, `agent_turn.go` 861, `coordinator.go` 856.
- **880 is a line count target with no demonstrated instance.** No post-split
  file sizes exist (the splits have not been designed at declaration level,
  let alone executed). **No stage in this plan demonstrates ≤880**; the 880
  convergence is carried as a SEPARATE requirement with status UNKNOWN, not
  attributed to any stage.
- Destination package sizes, measured at base (`ls`):

| package | non-test | test | total |
|---|---|---|---|
| `runtime/modelkit` | 10 | 7 | 17 |
| `runtime/exec/turnstep` | 7 | 3 | 10 |
| `runtime/wakectl` | 8 | 5 | 13 |
| `runtime/batch/batchflow` | 7 | 1 | 8 |
| `runtime/policy/provauth` | exists (rev B's `runtime/exec/provauth` was a typo — corrected) | | |

  Guard limits (§1.3 of rev B, restated): a destination must satisfy **BOTH**
  direct handwritten non-test files ≤ **10** AND all files incl. tests ≤
  **21**. Therefore `runtime/modelkit` (10 non-test) **cannot receive another
  production file at all absent an explicit merge into an existing file**;
  `wakectl` (8+5) has non-test headroom 2 but total headroom 8; `batchflow`
  (7+1) has non-test headroom 3; `turnstep` (7+3) has non-test headroom 3.
  (The w137 lane further grows `turnstep`; §7.)

## 3. Field graph — regenerated this session (mechanical)

`field_access.py` was **corrected** per audit and re-run. Changes:

1. Wrapper discovery is no longer name-based (`coordinator*Host|Adapter`).
   The parser now discovers **ANY struct in the package with a field of type
   `coordinator`/`*coordinator`**, including **grouped declarations**
   (`a, b *coordinator`) and **inline one-line struct bodies**
   (`coordinatorBackgroundHost struct{ coordinator *coordinator }`,
   `background_component.go:70`).
2. **Local aliases** (`c := h.coordinator`) inside a method body are now
   tracked and `alias.field` accesses are attributed to the same method
   (one-hop aliases only).
3. **`decl_line` off-by-one fixed**: field lines now report the real
   declaration line (e.g. `runLimitsMu` = `coordinator.go:186`; rev B's CSV
   said 187).

**Exact reproduction** (file-based script, run from the analysis directory):

```
python -X utf8 -I field_access.py
```

Captured stdout (saved verbatim to
`docs/plans/2026-12-01-agent-root-decomposition-analysis/field_access_run.out`):

```
scanned files:            48
coordinator fields:       65 (internal/agent/coordinator.go)
coordinator methods:      304
wrapper types:            15
wrapper methods:          166 (reaching state: 66)
methods touching fields:  180
fields touched:           63 / 65
occurrences R/W/addr:     349 / 18 / 7
outputs: field_access_methods.csv, field_access_method_sets.csv, field_access_fields.csv,
         field_access_summary.md, field_access_summary.txt
```

Regenerated inventory (`field_access_method_sets.csv`): **470 data rows =
304 coordinator-receiver methods + 166 wrapper methods**, POSIX paths,
including `fields=[]` rows. Previously-missed wrappers now present:
`coordinatorBackgroundHost` (**22 methods** on the receiver, **11 direct
coordinator-field accesses**, summed from its CSV rows) and
`finalizationQueueComponentHostAdapter` (**6 methods, 4 accesses**,
`finalization_queue_reservation.go:507`), plus additional handle-holding
structs (`BatchCLIBuilder` and others) — 15 wrapper types total.

Untouched fields (no parsed-handle access): `agents` (reached by free function
`NewCoordinator` — scanner blind spot 3) and `releaseCallbackHook`
(externally wired hook; stays root-owned).

**Patterns still NOT discovered by this scanner** (explicit, per requirement):
free functions and constructors taking `*coordinator` (`NewCoordinator`);
multi-hop alias chains (`a := b; b := h.coordinator`); aliases created outside
the method that uses them; closures capturing the handle are attributed to the
enclosing method only; method values; embedded/promoted access; reflection;
other packages. The graph is therefore **not complete** in the type-safe
sense; it is a deterministic lower-bound map. It is not labeled complete.

`count_coordinator_field_tests.py` was re-run this session
(`python -X utf8 -I count_coordinator_field_tests.py`): output
**418 of 531** root test files match ≥1 coordinator field name and **97**
contain raw `coordinator{`/`&coordinator{` text
(`count_coordinator_field_tests.out.txt`). Both are **name-match / raw-text
upper bounds**, not proven breakage (§9 R1).

## 4. Mixed-family files — no whole-file move (verified by receiver grep)

These five files mix receiver types or families; **none may be claimed as a
whole-file move**, and rev B's net root-file arithmetic that assumed otherwise
is withdrawn:

1. `finalization_queue_reservation.go` (744): 6 `*coordinator` rows **and 3
   `*sessionAgent` rows** (`restoreFinalizationCallContext:60`,
   `bindFinalizationDriverCall:168`, `startExecution:648`). The retained
   `*sessionAgent` methods keep a root file alive after any C3 move.
2. `finalization_wiring.go` (784): rev B counted it fully out in S2; it has a
   **nonempty root remainder** beyond
   `finalizationOnCancel:752`/`finalizationWiring:779`. Exact remainder not
   enumerated — UNVERIFIED.
3. `supervision.go` (849): supervision host methods, `*coordinator`
   supervision methods, **callback-family rows that stay root**
   (`admitCallback:282`, `callbackContextLocked:286`, `afterRelease:290`,
   `afterReleaseContext:294`, `releaseChildDriverIfScopeClosed:298`), and
   wake-scheduler rows. Rev B's S9 "rows 166–298" **wrongly included the
   callback rows**; corrected range claim: supervision rows only, exact
   member list UNVERIFIED.
4. `background_component.go` (797): shellbg wiring (free functions/closures —
   scanner blind spot), one `*coordinator` method, and `*sessionAgent`
   retention methods (`armQueuedBuildRetention:549`, `stallAbortClosure:614`).
5. `coordinator_providers.go` (774) and `disk_provider_capability.go` (588):
   mixed families/receivers as documented in rev B §2.2; also
   `coordinator_providers.go` rows span session-state, OAuth token refresh,
   peak hours, and **atomic operations around run limits and the peak-hour
   consume/set** that rev B's C1 member list omitted.

**Exact root adapter/wiring files for these five are NOT derived; no net root
file arithmetic is published for any stage that touches them.**

## 5. Candidate components — demoted to candidate clusters (membership UNVERIFIED)

The audit found the rev B member mapping inaccurate for C1, C4, S8/C6 and
S9/C5. All seven components are therefore **candidate clusters**; the "exact
methods" and "ports" below are candidate enumerations, and **no port is
marked guard-valid**. A port is only valid with an exact member list of
≤12 — any cluster whose candidate list exceeds 12 is **not a valid port as
enumerated**.

| cluster | candidate owned fields | candidate members (audit-corrected) | candidate destination | status |
|---|---|---|---|---|
| C1 modelsvc | `activeModelRole*`, `modelCache*`, `runLimitsMu`, `maxCost`, `maxTokens`, `allowPeakHours`, `refreshOAuth2TokenFn`, `responsesWS` | rev B's provider rows **included session-state rows and omitted atomic run-limit ops** (`SetRunLimits`, the compound read-and-reset in `coordinator_run.go:190–193` and `:235–240`, `SetAllowPeakHours:488`, peak-hour consume/set). Corrected member mapping requires reading every body; UNVERIFIED | `runtime/modelkit` | **route NOT guard-valid**: modelkit is at 10 non-test + 7 test (§2); a new production file violates the ≤10 non-test limit unless merged into an existing file. Blocked/unverified |
| C2 caps | `diskCaps`, `execReqs`, `credentialReqs`, `persistentMode`, `rateLimitNotify`, `credentialedRoots*` | `credentials.go` 9 rows; `disk_provider_capability.go` `*coordinator` rows only (file not moved whole) | new `runtime/caps` | capacity arithmetic unproven until test set scoped; UNVERIFIED |
| C3 callgate | `callback*`, `finalization`, `notifyWG` | 2 rows of `finalization_wiring.go` + 6 `*coordinator` rows of `finalization_queue_reservation.go`; `*sessionAgent` rows stay root | new `runtime/callgate` | **capacity not demonstrated** (rev B: 2 source + 24 candidate tests = 26 > 21); blocked/unverified; not guard-valid |
| C4 wake | `recheck*`, `wakeScheduler` | rev B said "17 await rows" — **wrong**: `coordinator_await_tasks.go` lines **236–273 delegate background work to C7** (`newBackgroundComponent(c).…` delegates verified at base). Correct member set not derived — UNVERIFIED | `runtime/wakectl` | candidate port enumerated 13 members → **exceeds ≤12, not a valid port as enumerated**; destination `wakectl` 8+5 has headroom but total depends on moved tests — UNVERIFIED |
| C5 supervise | `supervision`, `timeouts`, `subAgentDrivers` | `supervision.go` supervision rows only (rev B's 166–298 included root-staying callback rows — corrected); exact list UNVERIFIED | new `runtime/supervise` | UNVERIFIED |
| C6 batchglue | `driverHints`, `batchDriverClaimer`, `bgArrival` | **`batch_glue.go` is NOT a whole move.** App-used wiring setters live there and stay root-accessible: `SetCoordinatorDiskCapabilityManager` (`batch_glue.go:257`) and `SetCoordinatorFinalizationWiring` (`batch_glue.go:279`) within the `211–295` block; production caller `internal/app/app_finalization_wiring.go:44`. Rev B omitted both | `runtime/batch/batchflow` | batchflow measured 7+1 (§2): non-test headroom 3; capacity with moved rows/tests UNVERIFIED; cluster demoted |
| C7 bgshell | `background`, `inlineWindowDisabled` | `background_component.go` shellbg wiring + retention seam split; exact root remainder UNVERIFIED | new `runtime/exec/bgshell` | UNVERIFIED |

Field arithmetic over clusters (rev B's "23 root-owned fields") is
**withdrawn**: it depended on the inaccurate member lists.

## 6. Stage plan — PROPOSALS ONLY

Every row is a proposal. `root files`, `excess`, `dir_files` and `max` after
each stage are **UNVERIFIED and not printed** — the moved-test sets overlap
(exact candidate sets for disk_provider and finalization intersect both other
sets and each other; a test moves only if package/test dependencies permit),
so no `≤` bounds are implied. Baseline row is the only measured row.

| stage (proposal) | source file(s) / rows | test-move assumption | destination capacity | dir-entry / dir-files / 880 status |
|---|---|---|---|---|
| baseline (measured at `9a58bac67`) | — | — | — | 48 / excess 38 / dir_files 579 / max 896; **880: not demonstrated** |
| **S1 caps (C2)** — **candidate first stage** | `credentials.go` rows; `disk_provider_capability.go` `*coordinator` rows only (split, receiver rewrite plan required, §4) | 17 name-matched tests are candidates only; sets overlap other stages; movability UNVERIFIED | new `runtime/caps`, starting 0+0; final counts unknown | post-stage numbers UNVERIFIED; 880 unknown |
| S2 callgate (C3) | rows per §5 C3; retained `*sessionAgent` methods keep a root file | 24 candidate tests, most likely unmovable (unexported identifiers) | **blocked as specified** (26 > 21 if all candidates moved) | UNVERIFIED |
| S3 bgshell (C7) | `background_component.go` declaration split | content-based membership — UNVERIFIED | new `runtime/exec/bgshell` | UNVERIFIED |
| S4 subagent (C5) | `subagents_component.go` rows + `coordinatorSubAgentHost` rewrite (`coordinator_run_queue_call.go:789–806`) | 5 name-matched candidates | new `runtime/supervise` | UNVERIFIED |
| S5 modelsvc (C1) | per-declaration routing only (§4 #5); member list must first be re-derived including run-limit/peak-hour atomics | capacity forbids most test moves | **modelkit blocked** at 10 non-test (needs explicit merge into an existing file) | UNVERIFIED |
| S6 size stage | declaration-level splits of the >880 files | parts, not whole files | existing packages | **no stage demonstrates ≤880 — requirement UNKNOWN** |
| S7 wake (C4) | rows per §5 C4 after member re-derivation; port must be re-enumerated ≤12 | none identified | `wakectl` (8+5 measured) | UNVERIFIED |
| S8 batchglue (C6) | rows EXCEPT the two app-used setters (`batch_glue.go:257`, `:279`) and their `211–295` wiring block, which stay root-accessible | likely none | `batchflow` (7+1 measured) | UNVERIFIED |
| S9 supervise remainder | `supervision.go` supervision rows ONLY (callback rows stay root) | 7 name-matched candidates | `runtime/supervise` | UNVERIFIED |
| S10 turn/title wave | `agent_turn*.go`, `agent_title.go`, `agent_options.go`, `agent_codex_recovery.go` → `runtime/exec/turnstep`/titlegen/**`runtime/policy/provauth`** (rev B typo `runtime/exec/provauth` corrected) | depends on merged lanes | turnstep baseline grows with w137 (§7) | UNVERIFIED |
| S11/S12 leaf waves | batch-leaf and tools/misc files | unknown | measured per execution | UNVERIFIED |
| endpoint | **not asserted.** Minimum root file count and 10 feasibility UNRESOLVED (§0) | | | — |

**S1 startability (honest):** S1 is the **safe candidate first stage** — its
source files are leaf-like and its destination is a fresh package. But the
lane snapshot (§7) shows `s0-w132` dirty-deleting exactly
`credentials.go`/`disk_provider_capability.go` at snapshot time; lane status
is stale and no reliable staged-lane status exists. **S1 must not touch
credential/disk files until the s0-w132 owner confirms**; "no wait" is NOT
claimed.

### 6.1 Embedding mechanics and Go limits (retained from rev B, still UNVERIFIED)

- Per-component struct embedded by value; only exported port members promote
  across the package boundary.
- **Composite literals cannot key embedded promoted fields.** Once a field
  moves into an embedded child it stops being a `coordinator` field and
  cannot appear as a literal key: `NewCoordinator` (`coordinator.go`) and
  every fixture literal naming a moved field must be rewritten
  (child constructed explicitly, then assigned). The **97 raw `coordinator{`
  hits (§3) are NOT a count of broken tests** — a literal naming only
  still-root fields compiles; the breaking subset per stage is UNVERIFIED.
- Init ordering: ticker/goroutine starters must run only after every embedded
  field is assigned; `readyWg` ordering preserved. UNVERIFIED.
- `runLimitsMu` risk (specific): it guards `maxCost:187`, `maxTokens:188`,
  `allowPeakHours:193`; `SetRunLimits` (`coordinator.go:471`),
  `SetAllowPeakHours` (`coordinator.go:488`) write under it; **`runInternal`
  holds compound read-and-reset critical sections**
  (`coordinator_run.go:190–193` for `allowPeakHours`, `:235–240` for
  `maxCost`/`maxTokens` — read-and-zero in ONE critical section). If these
  fields move to C1, the compound reset must move atomically with them behind
  a single port call; a port that reads and resets as two calls reintroduces
  the lost-reset race. All critical sections must be enumerated
  (`grep -n runLimitsMu internal/agent/*.go` — 6 non-test sites at base)
  before the mutex moves. UNVERIFIED until a build+`go test -race` run.
- Child-dir budget: `runtime` has 6 code dirs (≤10), `runtime/exec` 6,
  `runtime/batch` 7, `runtime/policy` 7 at base; every new package must keep
  its parent ≤10 child dirs. Per-stage status UNVERIFIED (guards not run).

### 6.2 Per-stage verification requirements (when a code lane executes)

Per stage: `go build ./...`, `go vet`, `go test ./internal/agent/...`,
`go test -race` on the moved component's tests, both dir guards with the new
allowlist values, layers guards — **none executed for this document**; all
UNVERIFIED.

## 7. Lane snapshot — DATED, base `9a58bac67`, 2026-12-01 (STALE)

The facts below were captured at base HEAD `9a58bac67` on 2026-12-01 via
`git branch -vv`, `git diff --name-only origin/main...<b> -- internal/agent`,
and `git -C <worktree> status --porcelain`, and were preserved as snapshot
evidence. **`origin/main` has since advanced to `3e49f1a0c` (title lane
merged); every row is stale and must be re-derived before any scheduling
decision.**

| lane | committed at snapshot | snapshot note |
|---|---|---|
| `s0-w133-agenttitle` | move into `runtime/exec/titlegen` | already merged into `origin/main` by `3e49f1a0c` |
| `s0-w137-agentturn` | extends `runtime/exec/turnstep`; **merge deletes `agent_turn_failure.go` and increases the turnstep file count** | turnstep baseline in §2 will grow |
| `s0-w134-agentretry` | **deletes the retry file** (`coordinator_retry_classify.go`), creates `runtime/policy/retrycls`/`provauth` files; dirty rate-limit/retry test edits | S5/S7/S12 re-base |
| `s0-w132` / `s0-w135` / `s0-w136` | dirty deletions: `credentials.go`+`disk_provider_capability.go`+`delegation_role.go` / `finalization_queue_reservation.go` / `background_component.go`+`coordinator_run_queue_call.go`+`subagents_component.go` (full dirty-file lists are NOT reproduced in rev C — this snapshot-dated pointer is stale and these lists must be re-captured before scheduling) | S1–S4 conflicts as of snapshot; **no reliable staged-lane status exists now** |

Dirty-worktree rows are retained ONLY as a labeled snapshot; they are not
verifiable "today" facts, and no wait/no-wait rule is derived from them
beyond "confirm with the owner first".

## 8. Importer / alias surface — exact commands, base `9a58bac67` (verified this session)

All counts below are **text-hit counts including comments** (distinguished
from proven symbol references); all exclude `^internal/agent/`; all are at
**HEAD `9a58bac67`**, not current `origin/main`.

```
$ git grep -l 'rush/internal/agent' -- '*.go' | grep -v '^internal/agent/' | wc -l
220        # internal/app 127, internal/serve 75, internal/config 1, sdk 17
$ git grep -l 'internal/agent"' -- '*.go' | grep -v '^internal/agent/' | wc -l
157        # internal/* 148, sdk 9
$ git grep -l 'agent.Coordinator'       -- '*.go' | grep -v '^internal/agent/' | wc -l
45
$ git grep -l 'agent.NewCoordinator'    -- '*.go' | grep -v '^internal/agent/' | wc -l
3         # all internal/app
$ git grep -l 'agent.InitializePrompt'  -- '*.go' | grep -v '^internal/agent/' | wc -l
1         # internal/serve
```

Per-symbol code-reference enumeration does not exist (blocker); root aliases
such as `agent.InitializePrompt` must be preserved until it does.

## 9. Risks

1. **R1 literals** — 97 raw `coordinator{` hits are text hits, not breakage
   (§6.1). Fixture updates land per moving stage.
2. **R2 `releaseWG`** — addr-of occurrences; stays root-owned.
3. **R3 mutex/atomicity** — `runLimitsMu` compound read-and-reset
   (`coordinator_run.go:190–193`, `:235–240`) must move as one unit with its
   fields (§6.1). Split-lock or split-reset races are the main behavioral
   risk of S5.
4. **R4 arbiter ordering invariants** — Stop (`stopTree`) and the drain gate
   ordering laws (§10) must survive the S7/S12 row moves; the invariant doc
   anchors are stale and must be updated in the same commits (§10).
5. **R5 mailbox release** — `runtime/exec/mailbox/mailbox_invariant_test.go`
   (exists at base) must stay green through any wake/await row move (S7);
   release-hook ordering (`onSessionIdleHook` → `afterRelease`, supervision
   callback rows that stay root) is load-bearing.
6. **R6 init ordering** — §6.1.
7. **R7 destination capacity** — modelkit (10 non-test) cannot take a
   production file; callgate candidate exceeds 21 as specified. Both
   blocked/unverified.
8. **R8 blind spots** — §3 still-missed list; a lexically-green move can
   still fail to compile.

## 10. Arbiter / mailbox invariant anchors — corrected, no stale paths

Rev B anchored ASYNC-02 to `coordinator_drain_policy.go`,
`turn_arbiter.go` and DUR-9's walk to `work_ledger_delegation.go`. **Those
root paths do not exist at `9a58bac67`** (deleted in earlier waves; the
arbiter core now lives in `runtime/exec/drainctl/turn_arbiter.go`). Rev B's
anchors are RETRACTED. Corrected anchors at this base:

- `readTurnFacts` — **`arbiter_component.go:107–111`** (`*coordinator`
  delegate at :107, `drainComponent` body at :111); the fact computation and
  launch predicate live in **`runtime/exec/drainctl/turn_arbiter.go`**;
  `drainPermitted` call sites: `agent_control.go`, `arbiter_component.go`,
  `drain_component.go`, `reaction_component.go`, `background_component.go`,
  `coordinator_retry_classify.go` (grep, base).
- `stopTree` — **`coordinator_interrupt.go:62–90`** (DUR-9 stop path).
- `docs/async-invariants.md` rows ASYNC-02 and DUR-9 still name the deleted
  paths (`coordinator_drain_policy.go`, `internal/agent/turn_arbiter.go`,
  `work_ledger_delegation.go`); **those rows are stale in the invariant doc
  itself**. Any decomposition stage moving arbiter/stop rows must update
  those rows in the same commit to the corrected anchors above (and to
  wherever the rows land after the move). This document does not edit
  `docs/async-invariants.md` (out of deliverable scope); the requirement is
  recorded here.
- Anchor laws to: `runtime/exec/mailbox/mailbox_invariant_test.go` (mailbox
  release ordering) and the root arbiter tests (`turn_arbiter_test.go`,
  `turn_arbiter_shadow_test.go`, `turn_arbiter_launchers_test.go`,
  `turn_arbiter_foreign_test.go` — present at base). S7/S12 must keep these
  green.

## 11. Estimate (ROUGH, not verified)

| group | rough lane-days |
|---|---|
| S1 (post-owner-confirmation) | 1–2 |
| S2–S4 incl. receiver rewrites and capacity rework | 3–6 |
| S5 member re-derivation + merge-route work | 3–5 |
| S6 size splits (880 outcome unknown) | 2–4 |
| S7–S9 declaration-level extractions | 4–6 |
| S10–S12 waves (lane-gated, re-derived status) | 5–8 |
| per-stage verification overhead | ~1 per stage |
| **total** | **≈18–31 lane-days, ROUGH ESTIMATE — never claim verified** |

## 12. Blockers

1. Compiler/guards not run anywhere in this work (user prohibited Go; prior
   worker did not execute shell guards). First execution step per stage:
   guards + build + tests (§6.2).
2. Minimum/10 unresolved (§0); no endpoint sequence is published.
3. Lane status stale (§7); owner confirmations required for S1–S4 sources.
4. Per-symbol caller enumeration missing (§8).
5. C1/C4/C6/C5 member lists must be re-derived from method bodies before any
   port is written (§5); a port exceeding 12 members is invalid as
   enumerated.

## 13. Doubt

The field graph is a deterministic lower-bound map, not a complete account
(§3 still-missed list). The 418/97 test figures are upper bounds. The
≤10 root-file target and the 880 line target are both undemonstrated; the
honest output of this plan is the partial, UNVERIFIED-marked proposal
sequence above — not a forced endpoint number.
