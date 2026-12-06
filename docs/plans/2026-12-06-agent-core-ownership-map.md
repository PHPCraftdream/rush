# Agent Core Ownership Map — 2026-12-06 (Task #244 follow-up, scanner-revision 3)

Scope of this document: **this one file only** (`docs/plans/2026-12-06-agent-core-ownership-map.md`).
No source edits, no test or build runs, no git writes, no Go tooling.
Evidence this pass: `ls` listings, direct `view`/`sed` source reads, the
checked-in guard scripts (`.githooks/check_dir_entries.sh`,
`.githooks/check_dir_files.sh`, `CLAUDE.md`), and a **new stored scanner**
`docs/plans/2026-12-06-agent-core-ownership-map-analysis/fields_v3.py` (Python; replaces the unsound `fieldscan.sh`, which
is retained untouched alongside its old outputs as prior-artifact only).
the v1/v2 scratch artifacts (not kept) were **analysis
artifacts, not part of any deliverable**, and are left untouched.

Conventions:

- **OBSERVED** — read directly from tool output this pass.
- **UNVERIFIED** — not confirmed in tool output this pass; lead only.
- **PROPOSED / INFERRED** — design reasoning; no observational weight.
- Paths relative to repo root, except that all `runtime/…` paths below
  are shorthand for `internal/agent/runtime/…` (verified by `ls` this
  pass). Agent root package = `internal/agent`;
  "root file" = one of its 27 non-test `.go` files.
- Scan classes (v3): **READ** (selector read), **WRITE** (`x.f = v`,
  `+=`, `++`/`--`), **INDEXWRITE** (indexed map/slice write `x.f[k] = v`;
  a bare `x.f[k]` is a READ), **CALL** (method call on the field's value,
  e.g. `c.recheckMu.Lock()`, `cache.Set(...)` — method semantics are **not
  inferable lexically**, so these are marked ambiguous rather than counted
  as R or W), **ADDR** (`&` escape of exactly this selector; `&&`
  comparisons no longer trigger it).
- **Scanner caveats (accurate statement of what the scan can and cannot
  prove):**
  - Comments (`//`, `/* */`), string literals (`"…"`, `'…'`, `` `…` ``) are
    blanked before matching, so **comment/prose hits are structurally
    impossible** (this fixes the v2 `cfg`-comment and similar false rows).
  - Enclosing-method attribution is by `func (r T) Name` line ranges
    (multiline signatures handled); comments cannot attach hits to a prior
    function (fixes the v2 tracker flaw). Package-level selectors are
    attributed `(package-level)` — none occurred for these receiver forms.
  - Receiver forms scanned: `c.` / `h.coordinator.` / `o.c.` / `co.` /
    `cc.` (coordinator) and `a.` / `ts.a.` / `h.a.` (sessionAgent).
    Receivers whose static type is `installedBatchModelControl` or
    `cliActiveWorkHostAdapter` are dropped structurally (v2's LEXICAL-FP
    sources); both exclusions re-verified by direct source read
    (batch_runtime.go:220 selects `installedBatchModelControl.sessions`
    declared at batch_runtime.go:130; agent_tool.go:242–274 selects
    `cliActiveWorkHostAdapter.coord` declared at agent_tool.go:239).
  - Only declared field names of the two structs are credited; `c.buildX(…)`
    style **method** hits on the coordinator itself are excluded (v2
    counted them, inflating coordinator numbers).
  - Still **lexical/static only — no type checker**: a locally-typed
    `*coordinator` / `*sessionAgent` variable other than the known receiver
    forms is invisible; mutation of pointed-to objects through escaped
    pointers (map/slice contents, csync wrappers, sync primitives reached
    via ADDR, `titleGenHost` hand-outs) is visible only where the selector
    itself appears and is flagged per row below as an object operation, not
    as an explicit ADDR.
  - Constructor keyed-literal initializers are reported **separately**
    (key `ident:` inside the composite literal), never mixed into runtime
    hits.
  - **Receiver-type coverage is NOT general, and the scan is line-based
    over function bodies only.** Only the two exclusion cases named above
    are proven by direct source read. The scanner pattern-matches selector
    forms; it cannot prove a receiver's static type in general, and any
    selector reached through a *local variable or alias* of these struct
    types (`b.coord`, `bind.coord`, `a.c`, `cc`/`co` held in a local, or
    any other non-receiver name) is invisible to it — the `inlineWindowDisabled`
    production read via `bind.coord` (agent_options.go:331) is a case the
    scan alone would have missed; it is credited only because of a direct
    source read. Adapter accessors that select `h.coordinator.f` /
    `h.a.f` ARE credited (the intermediate field is a
    `*coordinator`/`*sessionAgent`, verified per cited row below);
    ordinary same-named fields on other named receiver types are not
    credited, but only the two named exclusions are proven. Initializer
    extraction is lexical (keyed `ident:` inside literal line ranges).
  - **Access coverage is UNVERIFIED.** Because of the alias blind spot and
    the absence of type checking, per-field occurrence counts are scanner
    outputs, not proven totals; **no exact per-field reader/writer set is
    claimed anywhere.** Rows whose every cited line was source-checked by
    direct read this pass are labelled; count-only rows and uncited lines
    are UNVERIFIED.
    Method-body classification of CALL lines is not resolvable lexically
    and is stated as such wherever it matters.

---

## Corrections (delta vs. the previous draft of this document)

1. **Scanner replaced.** `fieldscan.sh` v2 was not a sound complete source
   of field R/W: it scanned comments/strings, classed one class per
   selector line, suppressed ADDR whenever `&&` appeared anywhere on the
   line, missed indexed map writes and `Set`/`SetSlice`-style pointed
   mutations, keyed `NOHIT` by bare field name, and its method tracker
   could attach hits to a prior function. All of its §1/§2 rows were
   re-derived from `fields_v3.py`; rows that change are listed below.
2. **False associations removed (rerun):**
   - `responsesWS` "CloseTimeouts" — false: `CloseTimeouts` selects
     `c.timeouts` (batch_runtime.go:840, `c.timeouts.Close()`),
     not `c.responsesWS`. `responsesWS` reads are batch_runtime.go:844–845
     (`CloseResponsesWS`) and delegation_role.go:472 only.
   - `releaseWG` "RecheckDone" — false: `RecheckDone` selects
     `c.recheckDone` (batch_runtime.go:867). `releaseWG` has **ADDR-only**
     touches (3 lines, §1).
   - `callbackAfterWaitHook` "NotifyWG nil-check" — false: the read is in
     the `CallbackAfterWaitHook` accessor (batch_runtime.go:876), not in
     `NotifyWG` (:873, which selects only `c.notifyWG`).
   - `cfg` comment/prose hits — removed (v2's READ=41 included comment
     lines; v3 READ=19 + CALL=27, all real selectors).
3. **§3 port counts corrected again (effective method sets, embedded
   interfaces included):** `turnstep.RecoveryHost` 8 → **10**
   (embeds `CompactionHost` = 2 + 8 own, summarize_flow.go:76);
   `toolset.Host` 0 → **30** (= `AgentBuildPort` 11 + `ToolAssemblyPort` 12
   + `CallPolicyPort` 7, component.go:151, declared as exactly that
   three-port composition); `drainctl.ReactionPort` 0 → **13**
   (= `ReactionHintsPort` 3 + `ReactionSessionPort` 5 + `ReactionFactsPort`
   5, reaction_component.go:111); `agentcall.CoordinatorPort` 28 → **31**
   effective (28 own + `CoordinatorBatchFacts` 1 +
   `CoordinatorBatchReactionStore` 1 + `CoordinatorBatchScopeRecovery` 1,
   coordinator_contract.go:731). The previous claim "**every** counted
   `runtime/*` owner port is ≤ 12" is **retracted**: `toolset.Host` = 30
   and `drainctl.ReactionPort` = 13 are receiving-package owner-facing
   composites above 12 (OBSERVED), and the contract-package interfaces
   (`agentcall.Coordinator` 34, `CoordinatorPort` 31 effective,
   `SessionAgent` 26, `BatchCutoverFacts` 19 — all recounted OBSERVED)
   exceed 12 as before.
4. **Capacity rules now source-grounded.** The ceilings are no longer
   ledger-carried UNVERIFIED: `.githooks/check_dir_entries.sh` enforces
   **≤ 10 source files AND ≤ 10 direct child code directories per code
   directory** (MAX_FILES=10 / MAX_DIRS=10, tests excluded by default);
   `.githooks/check_dir_files.sh` enforces **≤ 21 hand-written code files
   per directory, tests included** (MAX_FILES=21). Both are read directly
   this pass (VERIFIED as checked-in rules; the ledgers are consistent
   with them but are no longer the evidence).
5. **Recheck cluster capacity verdict reversed.** A new `runtime/recheck`
   child dir takes `runtime/` from its observed 8 children to 9, leaving
   **one** free slot — below the two-slot reserve required by check (3)
   — so the proposed `runtime/recheck` lane **fails check (3)**, where the
   previous draft passed it by reading the cap as a bare ≤ 10 without the
   ≥ 2 free slots rule.
6. **Constructor inventory finalized:** `NewCoordinator` spans
   coordinator.go:307–440; the keyed composite literal is :335–351
   (15 keys, listed in §1); post-literal selector writes are :356–396
   (`driverHints` :356, `supervision` :357, `timeouts` :358,
   `subAgentDrivers` :359, `responsesWS` :389, `currentAgent` :395, and
   the **map-entry write** `c.agents[config.AgentCoder] = agent` :396 —
   INDEXWRITE, a genuine runtime write the v2 scan classed READ). A
   **second, partial** coordinator composite literal exists at
   coordinator_summarize.go:495 (`&coordinator{cfg: s.cfg, sessions:
   s.sessions, messages: s.messages}`), initializing only those three
   fields for a standalone compaction path. `NewSessionAgent` spans
   agent.go:507–550 (36 keyed initializers, agent.go:510–547) plus the
   post-literal write `a.titleGen = titlegen.NewGen(titleGenHost{a: a})`
   :548, and the embedded field initializer
   `CacheKeepAliveComponent: callbeat.NewComponent()` :528.
7. **Class re-distinctions (rerun):** the earlier "WRITE" rows for
   `coord` (9), `cfg`, `sessions`, `messages`, `prompt`, `background`,
   `config` were `==`/`!=` comparison false positives; all are gone. The
   `agents` map write (:396), `credentialedRoots[root] = …`
   (credentials.go:144), `recheckSet[sessionID] = …`
   (coordinator_summarize.go:139) and `recheckWakeInFlight[sessID] = …`
   (:214) are now INDEXWRITE. `SetModels` operates via `.Set`-style method
   calls on the pointed csync values (agent.go:564–565, CALL class), not
   `.Store` field writes; `tools` mutation is the csync.Slice `SetSlice`
   family (CALL, agent.go:572 `SetTools`); `titleGens` pointer hand-out
   (agent.go:561) and the `turnBudget` summarize-queue mutations
   (10 CALL hits, batch_install_bridge.go:373–433) are **object
   operations**, not explicit ADDR escapes.
8. **Required exact confirmations re-verified by direct read:**
   `onSessionIdle` read/call agent.go:498–501 (nil-check :499, invoke
   :500; keyed init :522); `&h.a.runWg` agent.go:560; `modelPairBuilder`
   `o.c.` selectors contract_bridge.go:763–767 (nil-check :764, call :765,
   fallback `buildModelsFromCfg` :767); `ReleaseWG` yields
   `&c.releaseWG` batch_runtime.go:870; `NotifyWG` yields `&c.notifyWG`
   :873; `recheckWakes` escape batch_install_ingress.go:509–510; external
   consumption `runtime/bground/background.go:202–211`
   (`c.Wake.RecheckWakes().Add(1)` / deferred `.Done()`); the callback
   fence bundle agent_codex_recovery.go:347; `supervision.Ports` = 10 and
   `supervision.ReleasePorts` = 4 (ports.go:19/:34).
9. **NOHIT unchanged:** `sessionAgent.isYolo` remains the only field with
   no selector hit anywhere in the 27 root non-test files (keyed init
   agent.go:523 only). Every other field of both structs has at least one
   scan hit or a constructor-block citation.
10. **v4 audit corrections (this pass; every entry source-verified by
   direct read before editing):**
   - `readyWg`: a review claim of "9 `.Wait()` sites; bridge :548/:675
     comment-only" was checked at source and **rejected** —
     batch_install_bridge.go:548 is `_ = cc.readyWg.Wait() // first build…`
     and :675 `_ = co.readyWg.Wait() // in-flight…`, both genuine calls
     with trailing comments. Count stays **11 call lines** (full list in
     the §1 row); comments are excluded by construction and by read.
   - `persistentMode` / `rateLimitNotify`: atomic `.Store` is a mutation
     (write), `.Load` a read — reclassified from the previous "no runtime
     write" framing. `persistentMode.Store` coordinator.go:500; Loads
     :564, batch_install_bridge.go:761, batch_install_ingress.go:554;
     `rateLimitNotify.Store` agent_codex_recovery.go:566, Load :571.
   - `modelCache`: root `cache.Set(key, pair)` at contract_bridge.go:799
     and :805 (on the type-asserted locals) is an **object mutation in root
     files**; and the `ModelState` address escape does not make root
     updates external-only — runtime/modelkit/models_port.go:234 bumps
     through the escaped epoch pointer (`*h.port.ModelState().Epoch++`)
     and models_build.go:227/:265 call `ClearModelCache` (both directions
     OBSERVED).
   - `bgArrival`: CALLs batch_install_ingress.go:546/:548 live in
     `coordinatorBackgroundHost.BgArrivalLock/BgArrivalUnlock` and the
     ADDR agent_codex_recovery.go:621 in `coordinatorBatchGlueHost.
     BGArrival()` — adapter receivers selecting `h.coordinator.bgArrival`
     (the selector receiver differs from `c.`; intermediate field is
     `*coordinator`, verified).
   - `subAgentDrivers`: the "local rebind write coordinator.go:759" claim
     was **false** — :759 opens `parkedParentSessions`, which only reads
     (nil-guard :761, `ChildSessions()` :766). Registry Get/AllDriverAgents
     calls are object operations, not reads.
   - `inlineWindowDisabled`: the "no production read" claim was **false**
     — agent_options.go:331 reads it in production via
     `bind.coord.inlineWindowDisabled.Load()` in `inlineWindowDisabledFor`
     (:306–334 read-verified); the field is read through a binding deref,
     not a plain `c.` selector.
   - `sessionAgent.diskCaps`: `capsMu` gives mutual exclusion only;
     nothing proves bind-once globally — relabelled **late-bound /
     replaceable**.
   - `sessionAgent.activeRequests`: the only direct writes are
     `a.activeRequests.Set` at agent_run.go:743 and agent_turn.go:427;
     every alleged `Del` is a comment (verified); `.Get` at
     agent_turn_step.go:695/:716/:740 are object operations. Listed as
     call sites, not R/W guesses.
   - `sessionAgent.runWg`: agent_tool.go:722–723 and
     batch_install_bridge.go:301 are **method-value handoffs**
     (`RunWgAdd` closure, `a.runWg.Done` as a value returned from
     `tryAdmitRun`), not immediate Add/Done at those lines;
     `titleGenHost.RunWg` returns `&h.a.runWg` (ADDR, agent.go:560);
     `titleGens.Registry()` hands out a pointer (agent.go:561).
   - `tools`: added batch_install_ingress.go:724 `sa.tools.Copy()` (caller
     `coordinatorSubAgentHost.BatchChildTools`; receiver `sa` is the
     `*sessionAgent` from the type assertion, source-verified) alongside
     the `SetTools` `.SetSlice`-family op (agent.go:572) and the direct
     runTurn/prepareStep/augmentUnknownToolResult reads.

---

## 0. Current tree state (OBSERVED)

- Root production files in `internal/agent`: **27** non-test `.go`; root
  test files: **528** (both by `ls`). Non-test list (27): `agent.go`,
  `agent_codex_recovery.go`, `agent_control.go`, `agent_options.go`,
  `agent_run.go`, `agent_tool.go`, `agent_turn.go`, `agent_turn_step.go`,
  `agent_turn_stream.go`, `agentic_fetch_tool.go`, `batch_cli.go`,
  `batch_exec_agent.go`, `batch_install_adapters.go`,
  `batch_install_bridge.go`, `batch_install_ingress.go`,
  `batch_model_tools.go`, `batch_runtime.go`, `contract_bridge.go`,
  `coordinator.go`, `coordinator_agent_control.go`, `coordinator_run.go`,
  `coordinator_summarize.go`, `coordinator_tools.go`, `credentials.go`,
  `delegation_role.go`, `disk_provider_capability.go`,
  `reaction_component.go`.
- Struct anchors: `coordinator` coordinator.go:75; `sessionAgent`
  agent.go:234 (the embedded `*callbeat.CacheKeepAliveComponent` is
  declared agent.go:450 — it **is** a field and is inventoried in §2).
- Field counts (script-extracted): **65** coordinator fields
  (`docs/plans/2026-12-06-agent-core-ownership-map-analysis/coord_fields.tsv`, re-derived by v3), **42** named
  sessionAgent fields plus the embedded component.
- Child-dir counts (all OBSERVED by `ls`): `runtime/` = **8** (`batch`,
  `bground`, `contract`, `exec`, `interrupt`, `modelkit`, `policy`,
  `wakectl`); `runtime/exec` = **9** (`drainctl`, `mailbox`, `responsesws`,
  `sessionowner`, `sessionprompt`, `titlegen`, `toolset`, `turnstep`,
  `watchdog`); `runtime/batch` = **8**; `runtime/policy` = **9**.
- **Rules (VERIFIED, checked-in source):** `.githooks/check_dir_entries.sh`
  — ≤ 10 source files and ≤ 10 direct child code directories per code
  directory (tests not counted by default; generated files skipped);
  `.githooks/check_dir_files.sh` — ≤ 21 hand-written code files per
  directory, tests always counted. Ratchet allowlists
  (`.githooks/dir_entries_allowlist.txt`, `dir_files_allowlist.txt`) hold
  only live debt. `CLAUDE.md` records the same Sprint 0 structure rule.
- Arithmetic used in §4 (OBSERVED counts, UNVERIFIED-arithmetic labels
  where computed): a new direct child under `runtime/` (8) leaves **1**
  slot after addition — below the 2-slot reserve; under `runtime/exec`
  (9) or `runtime/policy` (9) it leaves **0**.

---

## 1. Coordinator field inventory (v3 rerun)

**65 fields** (`docs/plans/2026-12-06-agent-core-ownership-map-analysis/coord_fields.tsv`, OBSERVED). Everything below
comes from `fields_v3.py` → `docs/plans/2026-12-06-agent-core-ownership-map-analysis/sel_v3.tsv` /
`perfield_v3.txt` / `field_report_v3.txt` plus direct reads for the
constructor block. "Keyed init" = `NewCoordinator` literal
(coordinator.go:335–351, 15 keys) unless noted; "ctor write" = post-literal
selector write inside `NewCoordinator` (:356–396). Counts are per class;
only representative lines are cited (full set in `sel_v3.tsv`).
**Count caveat (this pass):** per-class numbers are scanner outputs only —
the v3 alias coverage is incomplete (see the scanner caveats), so **no
count is presented as a proven total**; rows whose every cited line was
read this pass are reliable; count-only rows are **UNVERIFIED at total
level** and carry no pass/fail weight. The same applies to §2.

| Field | Keyed init / ctor write | Runtime writes | Reads / CALLs | ADDR escapes / object ops |
|---|---|---|---|---|
| `cfg` | keyed :336 (param) | — | READ=19, CALL=27 across 15 files (agentic_fetch_tool, credentials ×15, coordinator_tools, coordinator_run, coordinator_summarize, delegation_role, agent.go:825, agent_options:565, agent_tool:53/57, batch_cli:716–717, batch_install_ingress, contract_bridge:417–418/:823, coordinator.go:513, agent_control:559, agent_codex_recovery:367/636) | **none — no ADDR selector for `c.cfg`/`cc.cfg` anywhere in the root non-test files (grep re-run this pass; the previous "ADDR ×2" was wrong)**: batch_cli.go:716–717 is `cc.cfg != nil` + `cc.cfg.Snapshot()` (nil-check + reads, no `&`), and contract_bridge.go:417–418 are `c.cfg != nil` + Snapshot/`Config()` reads |
| `sessions` | keyed :337 | — | READ=30, CALL=10 across 14 files (delegation_role ×8, coordinator_run ×6, coordinator_tools, credentials, contract_bridge:824, agentic_fetch_tool ×4, batch_install_bridge:759, batch_install_ingress ×3, batch_exec_agent:819, batch_model_tools:650, coordinator.go:455/766–767, coordinator_agent_control ×3, coordinator_summarize:324, agent.go:757, agent_codex_recovery ×3, agent_control:370/385) | no ADDR; **LEXICAL-FP source**: batch_runtime.go:220 is `installedBatchModelControl.sessions` (:130), excluded by receiver-type resolution |
| `messages` | keyed :338 | — | READ=9, CALL=4 (coordinator.go:661/666/712/717, coordinator_agent_control:96, coordinator_tools:526, agent_control:466/492/673/676, agent_tool:232, agentic_fetch_tool:355, batch_model_tools:653) | — |
| `permissions` | keyed :339 | — | READ=13, CALL=4 (agentic_fetch_tool ×7, coordinator_tools:426/523/628/748, credentials:782, batch_install_ingress:646, agent.go:781–782, agent_control:403) | — |
| `history` | keyed :340 | — | READ=1 (coordinator_tools.go:589) | — |
| `filetracker` | keyed :341 | — | READ=2 (agentic_fetch_tool.go:315, coordinator_tools.go:591) | — |
| `prompt` | keyed :342 = `prompt.CoderPrompt(...)` | — | READ=3 (contract_bridge.go:825, coordinator_summarize.go:280/:303), CALL=1 (:296) | — |
| `notify` | keyed :343 | — | READ=4 (coordinator_run.go:531, coordinator_tools.go:528, credentials.go:826, batch_install_ingress.go:666), CALL=1 (:532) | — |
| `background` | keyed :344 (param or `shellbg.NewBackgroundShellManager()`) | — | READ=7, CALL=5 (agent_tool.go:229, agent_codex_recovery n/a, batch_install_bridge.go:764, batch_runtime.go:386, coordinator_agent_control.go:84, coordinator_tools.go:318/321/598) | — ; batch_install_bridge.go:764 is a `!=`/`&&` comparison, **not** an ADDR (v2 wrongly listed it as escape) |
| `responsesWS` | **ctor write** :389 `= nettransport.NewResponsesWSManager(ctx, 16)` | :389 | READ=2 (batch_runtime.go:844, delegation_role.go:472); CALL=8 (batch_runtime.go:845 `CloseResponsesWS`; NewCoordinator error-path `c.responsesWS.Close()` :392/:400 region — **Close calls are ops on the field's value, not field-write evidence**) | — ; "CloseTimeouts" belongs to `timeouts`, not here (corrected) |
| `inlineWindowDisabled` | zero | atomic **Store (write)** agent_options.go:323 (`setInlineWindowForTest`; seam `SetInlineWindowForTest` :307–313) | **production READ exists**: agent_options.go:331 `bind.coord.inlineWindowDisabled.Load()` in `inlineWindowDisabledFor` (:326–333 read-verified — binding deref reaches the coordinator field; invisible to the receiver-form scan, credited by direct read) | — |
| `notifyWG` | zero | none in root | — | **ADDR ×2**: batch_runtime.go:873 (`ReleaseWG`-family accessor `NotifyWG`), batch_install_ingress.go:504. All Add/Done via escaped pointer (external, invisible to scan) |
| `callbackMu` | zero | — | CALL=2 (batch_runtime.go:852/:856 `BeginCallbackShutdown` Lock/Unlock) | **ADDR**: agent_codex_recovery.go:347 (`CallbackState{Mu: &c.callbackMu,…}`) |
| `callbackClosing` | zero | WRITE :853 (batch_runtime.go `BeginCallbackShutdown`) | — | **ADDR**: agent_codex_recovery.go:347 |
| `callbackCtx` | zero | none in root (set via escaped pointer, supervision side) | — | **ADDR**: agent_codex_recovery.go:347 — sole touch |
| `callbackCancel` | zero | none in root | READ=1 (batch_runtime.go:855) | **ADDR**: agent_codex_recovery.go:347 |
| `releaseWG` | zero | none in root | — | **ADDR ×3 (all touches)**: batch_runtime.go:870, agent_codex_recovery.go:323 (`onSessionIdleHook`), :335 (`afterRelease`). Add/Done/Wait only via pointers. Root tests bind it: drain_attempt_fixture_test.go:185 (`waitReleases`), drain_launch_gate_test.go:149 (helper call) |
| `releaseCallbackHook` | zero | — | READ=1 + CALL=1 (agent_codex_recovery.go:404–405) | — |
| `notifyCallbackHook` | zero | — | READ=1 (batch_install_ingress.go:506) | — |
| `callbackAfterWaitHook` | zero | — | READ=1 (batch_runtime.go:876, `CallbackAfterWaitHook` accessor — **not** NotifyWG, corrected) | — |
| `callbackJoinTimeout` | zero | — | READ=1 (batch_runtime.go:879) | — |
| `driverHints` | **ctor write** :356 | :356 | READ=4 (batch_install_bridge.go:748, coordinator_tools.go:314, delegation_role.go:640, agent_codex_recovery.go:647), CALL=3 (agent_codex_recovery.go:450–451, agentic_fetch_tool.go:668) | — |
| `supervision` | **ctor write** :357 | :357 | READ=1 (agent_codex_recovery.go:287) | — |
| `timeouts` | **ctor write** :358 | :358 | CALL=2 (agent_codex_recovery.go:375 `ArmSupervisionDeadline`; batch_runtime.go:840 `CloseTimeouts` — this is where CloseTimeouts lives) | — |
| `noticeStore` | zero; installer write `co.noticeStore = s` batch_install_bridge.go:590 (via `SetCoordinatorSessionNoticeStore`, coordinator.go:399 region) | :590 | READ=1 (batch_runtime.go:299 `boundSessionNoticeStore`) | — |
| `subAgentDrivers` | **ctor write** :359 (pointer registry) | :359 only — the coordinator.go:759 "rebind" was a false positive | `parkedParentSessions` (coordinator.go:758–770) **READS** `c.subAgentDrivers` only: nil-guard :759–760, `ChildSessions()` :765, `c.sessions.Get` :768 — reads, not writes. `Get`/`DriverAgents`/`AllDriverAgents` are **CALL/object ops, not field reads/writes**: agent_control:368/393/396, agent_codex_recovery:371, batch_runtime:864, coordinator_agent_control:333, batch_install_ingress:493/674, batch_exec_agent:827, coordinator_tools:325 | — |
| `batchDriverClaimer` | zero | WRITE batch_install_bridge.go:492 (`co.` receiver) | READ=2 (agent_codex_recovery.go:617, batch_runtime.go:288 type-assert) | — |
| `diskCaps` (coordinator field) | zero | WRITE ×2: batch_install_bridge.go:549 (`cc.diskCaps = diskBindings`), :676 (`co.diskCaps = caps`) | READ=9 (agent_options:492/517/542/752/763, batch_model_tools:716/722, coordinator_tools:545, disk_provider_capability.go:481) | — |
| `execReqs` | zero | WRITE batch_install_bridge.go:649 (`co.`) | READ=2 (disk_provider_capability.go:477–478) | — |
| `credentialReqs` | zero | WRITE batch_install_bridge.go:631 (`co.`) | READ=3, CALL=2 (coordinator_agent_control:263/274–275, credentials.go:124–125) | — |
| `wakeScheduler` | zero; set via escaped pointer `wakectl.SetWakeScheduleStore(&c.wakeScheduler, …)` | — | READ=1 (agent_codex_recovery.go:434) | **ADDR**: agent_codex_recovery.go:497 |
| `sharedBuildScopeMu` | zero | — | — | **ADDR**: coordinator_tools.go:478 (`SharedBuildScopeMu()`) |
| `sharedBuildScope` | zero | WRITE coordinator_tools.go:486 (`SetSharedBuildScope`) | READ=1 (:482) | — |
| `mcpOwner` | keyed :345 | — | READ=2 (coordinator_tools.go:586, credentials.go:790), CALL=1 (credentials.go:714) | — |
| `credentialedRootsMu` | zero | — | CALL=4 (credentials.go:140/145/149/150 Lock/Unlock ×2 fns) | — |
| `credentialedRoots` | zero (nil; made lazily) | WRITE :142 (`= make`), INDEXWRITE :144 (`[sessionID] = struct{}{}`) — credentials.go `markCredentialedRoot` | READ=2 (:141, :151) | map mutated in place; map itself never escapes |
| `finalization` | zero | WRITE batch_install_bridge.go:701 (`co.`) | READ=3 (batch_model_tools.go:840, coordinator_tools.go:329/:332) | — |
| `currentAgent` | **ctor write** :395 | :395 | READ=7 (batch_exec_agent:823, batch_install_bridge:556–557/677, batch_install_ingress:650, batch_runtime:828, contract_bridge:826), CALL=19 (coordinator_run ×7, coordinator_summarize ×7, batch_install_ingress:497/:501, batch_runtime:861, coordinator.go:583) — CancelAll etc. are method calls on the interface value, not field mutation | — |
| `agents` | keyed :346 `make(map[string]SessionAgent)` | **INDEXWRITE** :396 `c.agents[config.AgentCoder] = agent` (runtime write; v2 classed READ — corrected) | no other selector hit | map mutated in place; never escapes |
| `allSkills` | keyed :347 | — | READ=1 (coordinator_tools.go:594) | — |
| `activeSkills` | keyed :348 | — | READ=2 (coordinator_run.go:525, coordinator_tools.go:594) | slice contents read; no write observed |
| `skillTracker` | keyed :349 | — | READ=2 (coordinator_run.go:525, coordinator_tools.go:594), CALL=1 (coordinator_run.go:484) | — |
| `modelCache` | keyed :350 = `modelkit.NewBoundedModelPairCache(modelCacheMaxEntries)` | **object mutations in root**: contract_bridge.go:799 `cache.Set(key, pair)` and :805 `cache.Set(modelkit.LegacyModelPairCacheKey(key), pair)` on the type-asserted locals (interface-value object ops, not field writes; both lines read-verified) | READ=6 (contract_bridge.go:774–802: nil-checks and type-asserts in `GetCachedModelPair`/`SetCachedModelPairIfCurrent`) | **ADDR**: contract_bridge.go:840. The `ModelState` escape does NOT make root updates external-only: runtime/modelkit/models_port.go:234 bumps the escaped epoch pointer; models_build.go:227/:265 `ClearModelCache` — bidirectional external state use (OBSERVED) |
| `modelCacheMu` | zero | — | CALL=4 (contract_bridge.go:771–772/:792–793 Lock/Unlock) | **ADDR**: contract_bridge.go:838 |
| `modelCacheEpoch` | zero | none in root (incremented inside modelkit via escaped pointer) | READ=2 (contract_bridge.go:774, :795 compare) | **ADDR**: contract_bridge.go:839 |
| `modelPairBuilder` | zero — **never written in root non-test files** (v3 W=0; direct grep: declaration coordinator.go:264 only) | — | READ=1 (contract_bridge.go:764 nil-check), CALL=1 (:765 invoke; fallback `o.c.buildModelsFromCfg` :767). Nil in production ⇒ fallback always taken unless injected | — |
| `refreshOAuth2TokenFn` | zero (nil; comment coordinator.go:266–268 "nil in production") | — | READ=1 (credentials.go:834 accessor) | — |
| `readyWg` | **zero value** — NOT initialized by `NewCoordinator` (no ctor touch; the keyed-literal scan finds no `readyWg` key and no ctor write) | — | **11 actual `.Wait()` call lines, each source-verified** (the two bridge lines a review flagged as comment-only are real calls; Corrections 10): agent.go:713, batch_exec_agent.go:839, batch_install_ingress.go:637, batch_model_tools.go:656, batch_install_bridge.go:548/:675, coordinator.go:452, coordinator_agent_control.go:855, coordinator_run.go:701/:826, credentials.go:98 | **ADDR**: coordinator_tools.go:532 (`ReadyGate`) |
| `runLimitsMu` | zero | — | CALL=8 (coordinator.go:474/477/491/493 SetRunLimits/SetAllowPeakHours; coordinator_run.go:190/193/235/240 runInternal) | — |
| `maxCost` | zero | WRITE ×2: coordinator.go:475 (`SetRunLimits`), coordinator_run.go:237 (**runInternal reset**) | READ=1 (coordinator_run.go:236) | — |
| `maxTokens` | zero | WRITE ×2: coordinator.go:476, coordinator_run.go:239 (**runInternal reset**) | READ=1 (:238) | — |
| `allowPeakHours` | zero | WRITE ×2: coordinator.go:492 (`SetAllowPeakHours`), coordinator_run.go:192 (**runInternal reset**) | READ=1 (:191) | — |
| `activeModelRoleMu` | zero | — | CALL=2 (coordinator.go:483/:485 `SetActiveModelRole`) | **ADDR**: contract_bridge.go:836 |
| `activeModelRole` | zero | WRITE coordinator.go:484 | — (reads only via escaped pointer) | **ADDR**: contract_bridge.go:837 |
| `rateLimitNotify` | zero | **atomic Store (write)** agent_codex_recovery.go:566 | atomic Load read :571 (CALL class; fn target escapes via `&f` into the atomic) | — |
| `persistentMode` | zero | **atomic Store (write)** coordinator.go:500 (`SetPersistentMode`) | atomic **Load reads**: coordinator.go:564 (`autoResumeEligible`), batch_install_bridge.go:761 (`coordinatorDrainHost.persistentMode`), batch_install_ingress.go:554 (all source-verified) | — |
| `arb` | zero | none (its methods mutate their own state; all `c.arb.Method(...)` lines are CALL) | CALL=15 (contract_bridge.go:35/45/51/55 armAwait; coordinator.go:521/529/545/553/577; coordinator_agent_control:844/850; agent_codex_recovery:643; batch_install_ingress:588/592; batch_runtime:382) | **ADDR ×2, receiver types source-verified**: batch_install_bridge.go:746 `&h.coordinator.arb` under `coordinatorDrainHost.arbiter()` (adapter receiver); delegation_role.go:641 `&c.arb` captured in a closure (proper address escape) |
| `bgArrival` | zero | — | CALL=2 in **`coordinatorBackgroundHost.BgArrivalLock/BgArrivalUnlock`** (batch_install_ingress.go:545–548; receiver `h.coordinator.bgArrival`, adapter, source-verified) | **ADDR**: agent_codex_recovery.go:621 in `coordinatorBatchGlueHost.BGArrival()` (source-verified). Method calls (`Lock/Unlock`) are object operations on the mutex value |
| `recheckMu` | zero | — | CALL=11 (coordinator_summarize.go:136/:140, :155/:157, :162/:163/:171, :207/:209/:216/:219/:221) — protects `recheckSet` and `recheckWakeInFlight` | — |
| `recheckSet` | zero (nil) | WRITE :137 (`= make`, alloc), INDEXWRITE :139 (`[sessionID] = struct{}{}`) in `addToRecheckSet`; INDEX-DELETE :156 (`clearFromRecheckSet`); WRITE :172 (**nil reset** after drain, `drainRecheckSet`) — all under `recheckMu` (direct reads verified) | READ=5 (:136 nil-check, :152 empty-check, :160/:163 range over, :172 len) | map mutated in place; never escapes |
| `recheckOnce` | zero | — | CALL=1 (coordinator_summarize.go:242 `.Do`) | — |
| `recheckStop` | zero | WRITE :244 (`StartRecheckTicker` assigns cancel) | READ=1 + CALL=1 (:266/:267 `StopRecheckTicker`) | — |
| `recheckDone` | zero | WRITE :246 (`StartRecheckTicker` make+assign) | READ=1 (batch_runtime.go:867 `RecheckDone()` returns it by value) | channel hand-off; chan returned by value |
| `recheckWakeInFlight` | zero (nil) | WRITE :213 (`= make`), INDEXWRITE :214 (`[sessID] = struct{}{}`), INDEX-DELETE :220 (`launchRecheckWake`) | READ=4 (:208 ×2, :212, :219) | map mutated under `recheckMu`; never escapes |
| `recheckWakes` | zero | none in root | CALL=3 (coordinator_summarize.go:215/:218 `launchRecheckWake` Add/Done; :235 `waitRecheckWakes` Wait) | **ADDR**: batch_install_ingress.go:509–510 (`RecheckWakes()`); consumed externally at runtime/bground/background.go:202–211 via `Wake.RecheckWakes().Add/Done` — **the same coordinator-owned WaitGroup, not a detached copy** (see §5) |

Constructor-keyed list (15 keys, coordinator.go:335–351, OBSERVED): cfg,
sessions, messages, permissions, history, filetracker, prompt, notify,
background, mcpOwner, agents, allSkills, activeSkills, skillTracker,
modelCache. Post-literal ctor writes (7): driverHints :356, supervision
:357, timeouts :358, subAgentDrivers :359, responsesWS :389, currentAgent
:395, agents INDEXWRITE :396.

---

## 2. sessionAgent field inventory (v3 rerun)

**42 named fields** + embedded `*callbeat.CacheKeepAliveComponent`
(agent.go:450, keyed init :528). Constructor literal agent.go:510–547
(36 keyed initializers per the v3 ctor scan, `docs/plans/2026-12-06-agent-core-ownership-map-analysis/field_report_v3.txt`);
post-literal write `a.titleGen = …` :548. Receiver forms `a.` / `ts.a.` /
`h.a.`.

| Field | Keyed init / ctor write | Runtime writes | Reads / CALLs | ADDR escapes / object ops |
|---|---|---|---|---|
| `smartModel` | :511 `csync.NewValue(opts.SmartModel)` | **object mutation**: :564 `a.smartModel.Set(smart)` (SetModels) | CALL=4 — all object ops on the csync value: agent.go:209 `resolveTurnConfig` `.Get`; :564 `Set`; :588 `Model()` read-call; batch_install_bridge.go:403 | — |
| `fastModel` | :512 | **object mutation**: :565 setter call | CALL=2 (agent.go:210 `.Get`, :565) | — |
| `systemPromptPrefix` | :513 | **object mutation**: :580 setter call | CALL=3 (agent.go:212 `.Get`, :580 setter, batch_install_bridge.go:404) | — |
| `systemPrompt` | :514 | **object mutation** candidate: :576 setter call | CALL=3 (agent.go:211 `.Get`, :576, :584) | — |
| `tools` | :520 `csync.NewSliceFrom(toolwrap.DecorateSessionTools(...))` | — | CALL=5 (agent.go:572 `SetTools` — csync **SetSlice-family object op**; direct reads agent_turn.go:86 `runTurn`, agent_turn_step.go:66 `prepareStep`, augmentUnknownToolResult site; **batch_install_ingress.go:724 `sa.tools.Copy()`** in `coordinatorSubAgentHost.BatchChildTools` — receiver `sa` is the `*sessionAgent` from the type assertion, source-verified; agent_turn_stream.go:79) | contents mutate only through the wrapper |
| `coord` | :521 `opts.Coord` | — (all 10 v2 "WRITE"s were `==`/`!=` comparisons; v3 finds **zero writes**) | READ=26, CALL=20 across 9 files (agent_codex_recovery ×7 CALL-heavy, agent_tool.go:139/142/597/600, agent_turn.go:194/213/234, agent_turn_step ×7 incl. `ts.a.` forms, agent_turn_stream.go:810, batch_install_bridge.go:352/:355, batch_model_tools.go:818/:821, coordinator_summarize ×11) | **no ADDR**; the agent_tool.go:242–274 `a.coord` block (9 v2 hits) is `cliActiveWorkHostAdapter.coord` (:239) and is structurally excluded |
| `config` | :515 | — | READ=2, CALL=2 (agent_control.go:629–639 `processWorkspace`; agent_turn.go:147) | — |
| `wsHomeOverride` | **not** ctor-set (zero nil; comment agent.go:247, WS-1 test seam) | none in root (write path UNVERIFIED) | READ=2 (agent_control.go:629–630 nil-check + deref) | deref read of pointed bool |
| `onSessionIdle` | keyed :522 `opts.OnSessionIdle` | **none** — read/call field | READ=1 + CALL=1: agent.go:499 nil-check, :500 invoke (in `OnOwnershipSessionIdle`, agent.go:498–501, direct read) | — |
| `runWg` | zero | — | **Method-value handoffs and CALLs; the whole set is CALL/handoff plus exactly three immediate runtime sites, each read-verified**: immediate **Add** agent_control.go:166 (`tryAdmitRunWg`, under `admitMu`); immediate **defer Done** agent_run.go:91 (`Run`) and :305 (`RunWithReservedOwnership`) — both read-verified as `defer a.runWg.Done()`; immediate **Wait** agent_control.go:239 (the `CancelAll` grace goroutine) — handoffs/closures: agent_tool.go:722–723 (checkpoint `RunWgAdd` closure / `RunWgDone: a.runWg.Done` method value), batch_install_bridge.go:301 (`tryAdmitRun` returns the `Done` method value); titlegen host escape (ADDR, agent.go:560) | **ADDR**: agent.go:560 (`titleGenHost.RunWg` returns `&h.a.runWg`) — the only sessionAgent ADDR |
| `shuttingDown` | zero | none (atomic Store is CALL) | CALL=3 (agent_control.go:163 Load `tryAdmitRunWg`; :173 `ShuttingDown`; :184 Store(true) `CancelAll`) | no escape |
| `admitMu` | zero | — | CALL=4 (agent_control.go:161–162 `tryAdmitRunWg`; :183/:185 `CancelAll`) | — |
| `isSubAgent` | :516 | — | READ=6 (agent.go:604, agent_options.go:221, agent_run.go:563/:690, agent_tool.go:592/:698) | — |
| `sessions` | :517 | — | READ=14, CALL=15 across 9 files (agent.go:492/:558, agent_run ×7, agent_turn.go:171, agent_turn_step ×7, agent_codex_recovery ×6, agent_tool ×5, batch_install_bridge.go:350/:444) | — |
| `messages` | :518 | — | READ=12, CALL=12 (agent.go:600/:608, agent_turn.go:655, agent_turn_step ×5, agent_turn_stream ×8, agent_tool ×5, batch_install_bridge.go:348/:446, coordinator_summarize.go:731/:739 `pullPendingNotices` — sessionAgent receiver verified) | `a.messages.Update(...)` (agent_tool.go:724) is a pointed-object op |
| `disableAutoSummarize` | :519 | — | READ=2 (agent_turn_step.go:156/:806) | — |
| `isYolo` | keyed :523 | — | **NONE — no production read; the only NOHIT field** (confirmed by v3) | — |
| `notify` | :524 | — | READ=1 + CALL=1 (agent_turn.go:835–836) | — |
| `streamIdleTimeout` | :529 | — | READ=3 (agent_options.go:284–285, batch_install_bridge.go:358) | — |
| `streamWatchdogTick` | :530 | — | READ=2 (agent_options.go:257–258) | — |
| `titleJoinGrace` | :531 | — | READ=1 (agent_turn.go:553) | — |
| `cancelAllGrace` | :532 | — | READ=2 (agent_control.go:234–235) | — |
| `titleGens` | keyed :545 `titlegen.NewRegistry()` | — | READ=1 (agent.go:561 — `titleGenHost.Registry()` **returns the Registry pointer**: a pointer-return handoff, not ADDR syntax), CALL=1 (agent_control.go:226 `CancelAll` — pointed-Registry object op) | no explicit ADDR |
| `titleGen` | **post-literal write** :548 (not a keyed literal) | :548 | CALL=1 (agent_turn.go:443 `Start`) | — |
| `dataDir` | :533 | — | READ=4 (agent_run.go:478/:480, agent_turn.go:69, batch_install_bridge.go:361) | — |
| `stopToolGrace` | :534 | — | READ=2 (agent_options.go:153–154) | — |
| `lockOptions` | :535 | — | READ=2 (agent_run.go:480, batch_install_bridge.go:362) | — |
| `testReserveRebindSeam` | zero (nil; test wiring only) | — | READ=1 + CALL=1 (agent_run.go:311–312) | — |
| `checkpointInterval` | keyed :536 | — | READ=1 (agent_tool.go:721) | — |
| `timeoutExtendsOnProgress` | :537 | WRITE agent_options.go:165 (`SetTimeoutOptions`) | READ=2 (agent_options.go:272, batch_install_bridge.go:360) | — |
| `timeoutHardCap` | :538 | WRITE agent_options.go:166 | READ=2 (agent_options.go:272, batch_install_bridge.go:359) | — |
| `toolMaxDuration` | :539 | — | READ=2 (agent_options.go:182–183, `effectiveToolMaxDuration` getter only — **no writer**; `SetTimeoutOptions` touches only `timeoutExtendsOnProgress`/`timeoutHardCap`) | — |
| `toolCleanupGrace` | :540 | — | READ=2 (agent_options.go:218–219) | — |
| `sessionPreambleMaxDuration` | :543 | — | READ=4 (agent_options.go:233–234, agent_run.go:382/:384) | — |
| `titleGenerationMaxDuration` | :544 | — | READ=2 (agent_options.go:245–246, getter only — **no writer**) | — |
| `activeRequests` | :525 `csync.NewMap[string, context.CancelFunc]()` | — | **Exact call sites (not an R/W guess):** writes/object mutations — `a.activeRequests.Set` agent_run.go:743, agent_turn.go:427 (both source-verified); object ops — `.Get` agent_turn_step.go:695/:716/:740; **every alleged `Del` in root non-test code is a comment** (agent_turn.go:426/:556/:561, agent_control.go:256–299, agent_turn_step.go:666–672 — all comment lines, verified) | map pointer never escapes |
| `turnBudget` | keyed :526 `turnstep.NewTurnBudget()` | — | CALL=10 (agent.go:493; batch_install_bridge.go:373/377/381/385/389/397/421/429/433 — the summarize-queue family). **Ambiguous**: `turnBudget` is a value field, but the queue methods have pointer receivers (auto-addressing), so these calls are **object-mutation candidates**, not proven writes from the name alone — bodies not inspected line-by-line (UNVERIFIED) | value struct passed by value into TurnBudgetPort calls |
| `mailboxes` | :527 `csync.NewMap[string, *mailboxpkg.Mailbox]()` | — | READ=1 (agent.go:491), CALL=2 (agent_control.go:204 `CancelAll` sweep, :282 `IsBusy` via `Seq2`) | contents mutated via csync.Map ops elsewhere; pointer not observed escaping |
| `runAllowlists` | :541 | — | READ=1 + CALL=2 (agent_run.go:586/:729/:730) | — |
| `restrictedRuns` | :542 | — | READ=1 (agent.go:572) | — |
| `diskCaps` (sessionAgent field) | keyed :546 `opts.diskCaps` | WRITE agent.go:478 (`bindDiskCaps`, under `capsMu` — **late-bound/replaceable, NOT proven bind-once**: the mutex guarantees exclusion only; no source evidence of exactly-one global write) | READ=1 (agent.go:485 `diskCapsRef`) | — |
| `capsMu` | zero | — | CALL=4 (agent.go:476–477 `bindDiskCaps`; :483–484 `diskCapsRef`) | — |
| `CacheKeepAliveComponent` (embedded, `*callbeat.CacheKeepAliveComponent`, agent.go:450) | keyed :528 `callbeat.NewComponent()` | — | **Promoted operations (selected through the outer receiver, promoted method set):** agent_control.go:218 `a.CacheKeepAliveComponent.CancelAll()`; agent_turn.go:74 `a.CancelCacheKeepAlive(...)` (promoted); agent_turn_step.go:656 `ts.a.ScheduleCacheKeepAliveFromCtx(...)` (promoted); plus the `CacheKeepAliveSessions`/`CacheKeepAlivePeakHours` host adapters in batch_install_bridge.go:348–355 region. The embedded field is explicitly included per the §2 heading; its promoted mutations are component-internal (object operations). | — |

**Address escapes on sessionAgent:** exactly one, `&h.a.runWg`
(agent.go:560). The `titleGenHost.Registry()` pointer-return handoff
(agent.go:561) and the `turnBudget` queue-method calls (pointer receivers,
auto-addressed; mutation candidates, UNVERIFIED) are object operations,
not explicit ADDR (corrected framing).

**Write-only fields:** `sessionAgent.isYolo` (ctor write, no read). The
previous listing of `coordinator.inlineWindowDisabled` as CALL-only with
no production read was **wrong** — see its §1 row and Corrections 10
(agent_options.go:331 production read via the binding deref).

---

## 3. Receiving packages: ratchet counts and port method counts

All file counts re-verified by `ls` this pass (src = non-test `.go`, tests
= `_test.go`, total incl. tests):

| Package | src | tests | total | | Package | src | tests | total |
|---|---|---|---|---|---|---|---|---|
| `runtime/exec/turnstep` | 10 | 6 | 16 | | `runtime/policy/provauth` | 8 | 12 | 20 |
| `runtime/wakectl` | 8 | 5 | 13 | | `runtime/bground` | 6 | 4 | 10 |
| `runtime/batch/batchflow` | 8 | 3 | 11 | | `runtime/exec/drainctl` | 9 | 6 | 15 |
| `runtime/policy/supervision` | 2 | 1 | 3 | | `runtime/exec/responsesws` | 4 | 6 | 10 |
| `runtime/modelkit` | 10 | 7 | 17 | | `runtime/exec/toolset` | 2 | 2 | 4 |
| `runtime/interrupt` | 6 | 4 | 10 | | `runtime/exec/titlegen` | 3 | 2 | 5 |
| `runtime/exec/sessionowner` | 2 | 4 | 6 | | `runtime/exec/mailbox` | 7 | 6 | 13 |
| `runtime/exec/sessionprompt` | 4 | 1 | 5 | | `runtime/exec/watchdog` | 5 | 7 | 12 |
| `runtime/policy/callbeat` | 5 (incl. `language_model_testsupport.go`, no `_test.go` suffix) | 2 | 7 | | | | | |

All satisfy ≤ 10 src and ≤ 21 total **per the `ls` counts above, taken per
class (src vs tests)** — the checked-in scripts are the rule source
(`check_dir_entries.sh` ≤ 10 src / ≤ 10 child dirs; `check_dir_files.sh`
≤ 21 total incl. tests); the table is an `ls`-derived snapshot consistent
with them, not a script run. `modelkit` is **at the src ceiling
(10)**: zero source headroom; 17 total leaves four total-file slots but the
source cap blocks any new source file. `turnstep` likewise has **zero
source headroom** (10 src).

Port counts: rows labelled OBSERVED were re-read this pass by direct
interface-body read (member count incl. embedded interfaces) — this pass
those are: `interrupt.Shutdown` (12), `interrupt.TickOps` (9),
`turnstep.CompactionHost` (2) / `RecoveryHost` (10), `toolset.Host`
composition (30 = its three embedded child ports, child component.go:151),
`drainctl.ReactionPort` composition (13 = the three embedded reaction
ports, drainctl reaction_component.go:111–115), `agentcall.CoordinatorPort`
embedding (:731–734), and `bground.WakePort`/`ShellPort`/`PolicyPort`
(background.go:45–80). **Every other carried count is UNVERIFIED — it was
not re-read this pass and cannot support a pass verdict.**

| Port | Members | Basis (OBSERVED) |
|---|---|---|
| `supervision.Ports` | 10 | ports.go:19 (carried; UNVERIFIED this pass — not re-read; 10 own, no embeds claimed) |
| `supervision.ReleasePorts` | 4 | ports.go:34 (carried; UNVERIFIED this pass). Note stands: it has **no WaitGroup accessors** — the WG is received as a parameter (`AdmitCallback(*sync.WaitGroup)`; framing verified earlier, member list not re-counted this pass) |
| `turnstep.TurnBudgetPort` | 10 | carried (UNVERIFIED this pass — not re-read) |
| `turnstep.SummarizeUsagePort` | 7 | carried OBSERVED-count from prior pass (not recounted; UNVERIFIED this pass) |
| `turnstep.CompactionHost` | 2 | summarize_flow.go:70 |
| `turnstep.RecoveryHost` | **10** | :76 — embeds `CompactionHost` (2) + 8 own (was 8: corrected) |
| `wakectl.WakeHost` | 5 | prior recount retained (UNVERIFIED this pass) |
| `wakectl.SessionWakeDispatcher` | 1 | UNVERIFIED this pass |
| `wakectl.WakeScheduleController` | 2 | UNVERIFIED this pass |
| `batchflow.BatchDriverClaimer` | 2 | UNVERIFIED this pass |
| `batchflow.BatchCutoverGlueHost` | 8 | UNVERIFIED this pass |
| `batchflow.BatchCutoverGlueRuntimeHost` | 5 | UNVERIFIED this pass |
| `responsesws.ProviderDeps` | 7 | UNVERIFIED this pass |
| `responsesws.CodexWebSocketPolicyHost` | 4 | UNVERIFIED this pass |
| `modelkit.ModelPairCache` | 1 | model_cache.go (UNVERIFIED member detail this pass) |
| `modelkit.CacheOps` | 3 | models_port.go (UNVERIFIED member detail this pass) |
| `modelkit.Host` | 12 | UNVERIFIED this pass (at cap) |
| `interrupt.Shutdown` | **12** | shutdown.go:13–43 (OBSERVED; 12 members counted in the body): StopRecheckTicker, StopWakeScheduler, CloseTimeouts, CloseResponsesWS, BeginCallbackShutdown, CancelCurrentAgentAll, DriverAgents, RecheckDone, ReleaseWG, NotifyWG, CallbackAfterWaitHook, CallbackJoinTimeout |
| `interrupt.TickOps` | **9** | ports.go:62–93 (OBSERVED; interface comment states "kept to 9 members"): Sessions, Messages, ReadyWait, InjectTick, TickTimeout, OwnDeferredCallScope, PrepareIdleContinuation, RestorePendingInjectRow, ReconcileInterruptInjectEnqueue |
| `interrupt.Tree` | **8** | ports.go:17–39 (carried; UNVERIFIED this pass — not re-read) |
| `interrupt.Durable` / `interrupt.SendOps` | 5 / 4 | prior recount (UNVERIFIED this pass) |
| `sessionowner.Host` | 7 | sessionowner.go:30 (carried; UNVERIFIED this pass) |
| `callbeat.CacheKeepAliveHost` | 4 | UNVERIFIED this pass |
| `callbeat.CacheKeepAlivePeakHoursChecker` | 1 | UNVERIFIED this pass |
| `provauth.CredentialRefreshHost` | 11 | UNVERIFIED this pass |
| `titlegen.Host` | 4 | UNVERIFIED this pass |
| `toolset.AgentBuildPort` | 11 | carried (UNVERIFIED this pass; composition inside `Host` OBSERVED) |
| `toolset.ToolAssemblyPort` | 12 | carried (UNVERIFIED this pass; composition inside `Host` OBSERVED) |
| `toolset.CallPolicyPort` | 7 | carried (UNVERIFIED this pass; composition inside `Host` OBSERVED) |
| `toolset.Host` | **30** | component.go:151 — re-read this pass: declared as exactly `AgentBuildPort` + `ToolAssemblyPort` + `CallPolicyPort`; 30 = the carried child counts 11+12+7 (child bodies not re-counted) |
| `drainctl.ReactionPort` | **13** | reaction_component.go:111 — `ReactionHintsPort` (3) + `ReactionSessionPort` (5) + `ReactionFactsPort` (5) (was "0/empty": corrected) |
| `drainctl.AttemptPort` 4 / `AttemptGovernor` 12 / `DrainPort` 10 / `ReactionHintsPort` 3 / `ReactionHints` 4 / `ReactionSessionPort` 5 / `ReactionMarkerStore` 2 / `ReactionNoticeStore` 1 / `ReactionFactsPort` 5 / `ReactionDebtSource` 5 | as listed | prior recount (UNVERIFIED this pass) |
| `bground.WakePort` | **12** | background.go:45–58 (OBSERVED; includes `NotifyWG`, `RecheckWakes`, `AddToRecheckSet`, `AdmitCallback(*sync.WaitGroup)`) |
| `bground.ShellPort` | **12** | background.go:60–73 (OBSERVED; includes `BgArrivalLock/BgArrivalUnlock` :62–63) |
| `bground.PolicyPort` | **4** | background.go:75–80 (OBSERVED) |
| `bground.SubDispatchPort` | **10** | carried (UNVERIFIED this pass — subagentrun.go not re-read) |
| `bground.SubModelPort` | **11** | carried (UNVERIFIED this pass) |
| `bground.SubPolicyPort` | **12** | carried (UNVERIFIED this pass) |
| `agentcall.Coordinator` | 34 | carried (UNVERIFIED this pass) |
| `agentcall.CoordinatorPort` | **31 effective** (28 own + 3 embedded) | coordinator_contract.go:731–734 re-read this pass: embeds `CoordinatorBatchFacts` + `CoordinatorBatchReactionStore` + `CoordinatorBatchScopeRecovery`; the 28-own-member count is carried (UNVERIFIED this pass) |
| `agentcall.SessionAgent` | 26 | carried (UNVERIFIED this pass) |
| `agentcall.BatchCutoverFacts` | 19 | carried (UNVERIFIED this pass) |
| `agentcall.CoordinatorArbiter` | 2 | carried (UNVERIFIED this pass) |

**Ceiling statement (corrected):** it is NOT true that every
receiving-package owner port is ≤ 12. Above 12 among owner-facing
composites: `toolset.Host` (30), `drainctl.ReactionPort` (13); and the
contract-package types `agentcall.Coordinator` (34),
`CoordinatorPort` (31 effective), `SessionAgent` (26),
`BatchCutoverFacts` (19). Whether the contract types fall under the ≤ 12
rule is a design question (PROPOSED), but `toolset.Host` and
`drainctl.ReactionPort` are receiving-package ports plain and simple.

---

## 4. Shared-core coupling clusters — all seven, four checks each

Checks (per `CLAUDE.md` cutting rule #2): **(1)** does any other ROOT file
directly select the candidate state (exact files/lines, state — not merely
a root reference); **(2)** named candidate port members and count ≤ 12
(exact list, or UNVERIFIED/fail); **(3)** receiving-package src and total
headroom against 10/21 plus parent direct-child-dir count against ≤ 10
with ≥ 2 free after addition (receiving-package child dirs included when a
new lane is proposed); **(4)** which whole root source file(s) disappear,
or the exact retained declarations and why no full file leaves. File-hit
alias evidence is not used to claim root files are multi-cluster.

**1. Callback fence bundle (`callbackMu`, `callbackClosing`, `callbackCtx`,
`callbackCancel`, hooks).**
- (1) YES — beyond the escape bundle agent_codex_recovery.go:347,
  batch_runtime.go:852–855 selects `c.callbackMu.Lock/Unlock`,
  `c.callbackClosing = true`, `c.callbackCancel` directly (OBSERVED);
  accessors batch_runtime.go:876/:879.
- (2) **UNVERIFIED** — `interrupt.Shutdown` (12, OBSERVED) covers the
  fence's own shutdown ops (BeginCallbackShutdown/CallbackJoinTimeout),
  but a callback-fence candidate port also needs **callback admission**
  (the `AdmitCallback`/`NotifyWG` pair lives on `bground.WakePort`,
  background.go:46–47, and on `supervision.ReleasePorts` as a WG
  parameter); no fence-specific candidate port with a verified ≤ 12
  member list is designed in this tree, so this check cannot be scored
  PASS.
- (3) MIXED — `policy/supervision` has headroom (2 src / 3 total) and
  needs no new child dir if folded into the existing supervision package;
  a NEW child under `runtime/policy` (9 children) would leave 0 slots and
  fail.
- (4) FAIL — agent_codex_recovery.go also carries `cfg`, `sessions`,
  `driverHints`, `supervision`, `timeouts`, `wakeScheduler`, `releaseWG`,
  `arb`, `rateLimitNotify`; batch_runtime.go carries `subAgentDrivers`,
  `recheckDone`, `releaseWG`, `notifyWG`, `timeouts`, `background`,
  `batchDriverClaimer` reads and the batch adapters. No whole file leaves;
  exact remainder = every other §1 entry attributed to those two files.
- Outcome: fail at (2) UNVERIFIED, (4).

**2. Release/wait WGs (`releaseWG`, `notifyWG`).**
- (1) YES — `&c.releaseWG` batch_runtime.go:870,
  agent_codex_recovery.go:323/:335; `&c.notifyWG` batch_runtime.go:873;
  `&h.coordinator.notifyWG` batch_install_ingress.go:504 (all OBSERVED).
  Root tests bind `coord.releaseWG` directly:
  drain_attempt_fixture_test.go:185 (`waitReleases`) and
  drain_launch_gate_test.go:149 (calls that helper).
- (2) PASS (with corrected mechanism) — `supervision.ReleasePorts` = 4
  named members (`AdmitCallback(*sync.WaitGroup)`, `AfterReleaseContext`,
  `RunReleaseCallbackHook`, `NoteSubAgentChildRunEnded`; ports.go:34–39,
  OBSERVED) — it has **no WaitGroup accessors; it receives the WG as a
  parameter**. The WGs themselves are exposed as accessors on other
  verified ports: `interrupt.Shutdown` members `ReleaseWG`/`NotifyWG`
  (shutdown.go:36–37) and `bground.WakePort` members `NotifyWG` /
  `RecheckWakes` / `AddToRecheckSet` (background.go:47/:51/:53) — all ≤ 12.
- (3) PASS — supervision 2 src / 3 total; no new child dir required;
  parent slot arithmetic untouched.
- (4) FAIL — same files as cluster 1 carry unrelated obligations;
  additionally any `releaseWG` move must migrate the two root tests (or
  the fixture helper stays root and keeps the field coupled). No whole
  file leaves.
- Outcome: fail at (4).

**3. Recheck cluster (`recheckMu`, `recheckSet`, `recheckOnce`,
`recheckStop`, `recheckDone`, `recheckWakeInFlight`, `recheckWakes`).**
- (1) YES — bulk in coordinator_summarize.go (all CALL/WRITE lines cited
  §1), but batch_runtime.go:867 reads `c.recheckDone`;
  batch_install_ingress.go:509–510 escapes `&h.coordinator.recheckWakes`;
  the extracted package runtime/bground/background.go:202–211 consumes the
  root-held WaitGroup across the boundary via
  `c.Wake.RecheckWakes().Add(1)` / deferred `.Done()` plus
  `NoteSubAgentChildRunEnded` and `WakeSession` (all OBSERVED direct
  reads). Root tests reach recheck internals directly:
  drain_attempt_fixture_test.go:187–195 (`f.coord.waitRecheckWakes()`,
  `f.coord.recheckMu`, `f.coord.recheckWakeInFlight`),
  drain_launch_gate_test.go:274–276, drain_gate_streaks_test.go:145–147
  (`f.coord.recheckMu` / `f.coord.recheckSet`),
  drain_attempt_test.go:330–332 — all OBSERVED.
- (2) UNVERIFIED-by-design / fail-if-required —
  docs/plans/2026-12-01-recheck-ledger.tsv row `recheck_host_port` names a
  7-member `recheck.Host` (RunMaintenanceSweep, SweepSessionState,
  WakeSession, RecheckPassIntervalNS, RecheckWakeAdd, RecheckWakeDone,
  WaitRecheckWakes) with the shared `recheckWakes` WaitGroup REMAINING on
  the coordinator; that port is a sibling-lane design, and **no
  `runtime/recheck` package exists in this tree**, so check (2) is
  UNVERIFIED (7 ≤ 12 numerically, but the port is not designed/verified
  here — per rule it cannot be scored PASS). Reconciling note: the ledger
  says the shared coordinator-owned WaitGroup REMAINS on the coordinator,
  and the current tree agrees in substance — runtime/bground/background.go:202–211
  reaches the **same** WG through `Wake.RecheckWakes().Add/Done` (accessor
  batch_install_ingress.go:509–510), i.e. the WG is coordinator-owned and
  exposed by accessor; a lane that detaches the WG must redesign that
  bridge. It cannot be claimed detached from the current state.
- (3) **FAIL (corrected)** — a new `runtime/recheck` child dir takes
  `runtime/` from 8 observed children to 9: one slot left after addition,
  below the ≥ 2 free-slot minimum. The package itself would start empty
  (no src ratchet issue), but the parent rule fails.
- (4) FAIL — coordinator_summarize.go does not disappear, but the recheck
  method bodies (addToRecheckSet/clearFromRecheckSet/drainRecheckSet,
  launchRecheckWake, waitRecheckWakes, StartRecheckTicker,
  StopRecheckTicker) are PROPOSED REMOVAL and are **not** claimed as
  retained. The exact retained remainder in that file (all read-verified
  this pass): the `attemptEvidence` type (:52) and its helpers
  `newAttemptEvidence` :59 / `record` :69 / `resolve` :82 (ends :87); the
  `drainctlPacingVar` type :106 with the `recheckPassIntervalNS` wrapper
  var :116, the `maxConcurrentRecheckWakes` const :121 and the test seam
  `recheckPassSweepSeam` :127 (the pacing trio is recheck-adjacent —
  retained only if the pacing seam stays root); the
  prompt/summarize/drain method declarations from :275 onward
  (`GetSystemPrompt`, `BuildSystemPrompt`, the Summarize family,
  `decideDrainTurn`, `closeDrainAttempt`, `newDrainAttempt`,
  `noteRefusal`, `afterTurn`, `pullPendingNotices` — `c.prompt`
  :286/:296/:303, `c.sessions` :324, `c.currentAgent` calls through
  :439); and the second partial coordinator literal at :495
  (`&coordinator{cfg:…, sessions:…, messages:…}`). Direct other-root
  recheck hits remain: batch_runtime.go:867 (`recheckDone`),
  batch_install_ingress.go:509–510 (`recheckWakes` escape).
  Root-test coupling for recheck exact (all read-verified this pass):
  the fixture helper `waitDrainIdle`
  (drain_attempt_fixture_test.go:187–195) reads the recheck wait and map
  directly (`f.coord.waitRecheckWakes()` :189/:191,
  `f.coord.recheckMu` / `f.coord.recheckWakeInFlight` :192–194); direct
  reads also at drain_launch_gate_test.go:274–276
  (`recheckMu`/`recheckSet`), drain_gate_streaks_test.go:145–147, and
  drain_attempt_test.go:330–332 (`recheckMu` + `delete(recheckSet,…)`),
  plus coordinator_wake_reaction_debt_test.go (:84–86, :120–122,
  :283). Note separately: the fixture's `waitReleases` helper
  (:185) reads `coord.releaseWG`, NOT recheck state — it belongs to the
  WG candidate (cluster 2); but it lives in the SAME fixture file, so a
  recheck move forces a fixture/test move decision that also touches the
  releaseWG helper's home. Either the fixture stays root — keeping a
  root-file reference to moved recheck state and defeating the cut — or
  the fixture and its dependent tests move with the fields; either way
  coordinator_summarize.go is only partially emptied and at least one
  root file (the fixture, if retained) still selects the state.
- Outcome: fail at (2), (3), (4). Closest cluster to passable, but no
  lane.

**4. Model-cache bundle (`modelCache`, `modelCacheMu`, `modelCacheEpoch`,
`modelPairBuilder`).**
- (1) PASS (root-only, verified this pass by grep over the 27 root
  non-test files) — every direct selector for all four fields is in
  contract_bridge.go only (:764–:767 builder; :771–:805 cache ops
  including the `cache.Set` object mutations :799/:805; :838–840
  escapes) plus the declarations/ctor in coordinator.go (:261–264,
  keyed init :350). No OTHER root file reads this state — but this is a
  root-file statement only: the receiver package `runtime/modelkit`
  itself holds pointers to the cached objects and performs its own
  operations on that state (models_port.go:234 epoch bump via the
  escaped pointer; models_build.go `ClearModelCache` calls); the cluster
  is not self-contained across the root/modelkit boundary, and selector
  (root local) must be distinguished from consumption (modelkit reads
  the same state through the escaped pointers).
- (2) UNVERIFIED — the existing surfaces `modelkit.ModelPairCache` (1),
  `modelkit.CacheOps` (3), `modelkit.Host` (12, at cap) are OBSERVED to
  exist, but the **exact proposed extraction port** for this cluster is
  not designed in this tree, so per the rule this check cannot be scored
  PASS.
- (3) **FAIL** — `runtime/modelkit` is at the src ceiling (10 src, 17
  total): zero source headroom; only folding into the 10 existing files is
  admissible; total-file headroom (4) does not unlock source additions.
- (4) FAIL — contract_bridge.go retains its other adapters
  (`o.c.cfg`/`sessions`/`currentAgent`/`prompt` :823–:826, `armAwait`,
  `resolveBackgroundJobDefaultTimeout`, `buildModelsFromCfg` plumbing).
  Remainder non-empty.
- Outcome: fail at (2) UNVERIFIED, (3), (4).

**5. Arbiter / bgArrival (`arb`, `bgArrival`).**
- (1) YES — `arb` selected in agent_codex_recovery.go:643,
  batch_install_ingress.go:588/:592, batch_runtime.go:382,
  contract_bridge.go:35–55, coordinator.go:521–577,
  coordinator_agent_control.go:844/:850, delegation_role.go:641,
  batch_install_bridge.go:746 (9 root files, OBSERVED); escapes
  `&c.arb` batch_install_bridge.go:746 (under `coordinatorDrainHost.arbiter()`,
  adapter receiver) and delegation_role.go:641 (closure);
  `&h.coordinator.bgArrival` agent_codex_recovery.go:621
  (`coordinatorBatchGlueHost.BGArrival()`). `bgArrival` is additionally
  reached through the adapter accessors
  `coordinatorBackgroundHost.BgArrivalLock/BgArrivalUnlock`
  (batch_install_ingress.go:545–548), which surface as `bground.ShellPort`
  members `BgArrivalLock/BgArrivalUnlock` (background.go:62–63,
  read-verified this pass). Method calls on `arb`/`bgArrival` are object
  operations, not plain reads/writes.
- (2) UNVERIFIED/fail — the arbiter surface in the current tree is spread
  over several verified ports, none of which is a designed arbiter port:
  `bground.ShellPort` (12, incl. `BgArrivalLock/BgArrivalUnlock`,
  background.go:60–73), `bground.WakePort` (12), the batch cutover glue
  host (`batchflow.BatchCutoverGlueHost`, count UNVERIFIED this pass),
  and the drain reaction adapter (`coordinatorReactionCtlPort` fronting
  `drainctl.ReactionPort` = 13, reaction_component.go:100–125, OBSERVED).
  `agentcall.CoordinatorArbiter` = 2 (OBSERVED) is a contract type whose
  ceiling applicability is PROPOSED. No named arbiter-port member list
  exists here → this check is UNVERIFIED/fail (`bground.PolicyPort` = 4
  and `WakePort` = 12 alone do **not** form the arbiter port).
- (3) PASS — `runtime/bground` has headroom (6 src / 10 total) and no new
  child dir is required if folded into bground; `runtime/` parent keeps
  its 2 free slots.
- (4) FAIL — spread over ≥ 9 root files; no whole file is arbiter-only.
- Outcome: fail at (2) UNVERIFIED, (4).

**6. sessionAgent admission gate (`admitMu`, `shuttingDown`, `runWg`).**
- (1) SPLIT — `admitMu`/`shuttingDown` are selected only in
  agent_control.go (agent_control.go:161–162/:163/:173/:183–185,
  OBSERVED); `runWg` additionally spans agent.go (escape :560),
  agent_run.go (:91/:305 plus reads), agent_tool.go (:722–723),
  batch_install_bridge.go (:301) — all OBSERVED.
- (2) FAIL/UNVERIFIED — no admission port exists in this tree; a named
  exact member list cannot be produced, so per the rule this check is
  fail/UNVERIFIED. (`bground.SubDispatchPort` = 10 and
  `sessionowner.Host` = 7 are OBSERVED to exist but are unrelated — they
  are **not** cited as a pass.)
- (3) MIXED — `exec/sessionowner` has headroom (2 src / 6 total), so the
  folding variant has room IF the field owner is coherent (the WG/mutex
  group moves with the admission logic); but a NEW child under
  `runtime/exec` (9 child dirs) leaves 0 slots and fails the two-free-slots
  rule.
- (4) FAIL — no whole file disappears: agent.go remains (it IS the struct
  anchor — sessionAgent at :234, constructor :507–550, plus many other
  methods), agent_control.go retains `mailboxes` Cancel-sweep,
  `cancelAllGrace`, `titleGens.CancelAll`, `config`/`wsHomeOverride`
  (`processWorkspace`); agent_run.go and agent_tool.go retain their turn
  and checkpoint bodies. Exact remainder non-empty in every touched file.
- Outcome: fail at (2), (4); (3) fails for the new-dir variant.

**7. sessionAgent `diskCaps` / `capsMu` — late-bound (NOT bind-once).**
- (1) YES for the direct selectors, root-local — the sessionAgent
  `diskCaps`/`capsMu` selectors are only in agent.go (`bindDiskCaps`
  :475–479, `diskCapsRef` :482–486; read-verified). **Selector vs
  consumption must be distinguished:** other root files never select the
  fields, but they CONSUME the caps through the method/host bridge
  (`a.diskCapsRef()` at batch_model_tools.go:490; coordinator-side
  `c.diskCaps` host adapters :713–722 — the coordinator `diskCaps` field
  being a separate §1 field with its own cross-file readers in
  agent_options and disk_provider_capability.go). The pair is
  **late-bound/replaceable** under `capsMu`: the mutex guarantees mutual
  exclusion only; binding overwrites an existing value under the lock,
  and nothing in the source proves exactly-one global write, so
  bind-once is not claimable. No blanket "no exclusive group across root
  files" claim is made — the consuming host adapters are exact, cited
  files.
- (2) N/A — no port required while the bind stays in-package; any port
  would be new (UNVERIFIED).
- (3) N/A — fields stay in the root package; no receiving package.
- (4) FAIL — agent.go cannot disappear: it retains the struct definition
  (sessionAgent at :234), the constructor (:507–550, incl. the
  `diskCaps` keyed init :546 and `capsMu` zero value), and many other
  methods (`onSessionIdle` :498–501, the `titleGenHost` escape :560,
  turn-config setters). The consuming adapters in batch_model_tools.go
  also survive. No whole file leaves.
- Outcome: fail at (4).

**Lane sequence: EMPTY.** No cluster passes all four checks. Each fails
precisely at the checks named in its own subsection: cluster 1 fails (2)
UNVERIFIED and (4); cluster 2 fails (4); cluster 3 fails (2) UNVERIFIED,
(3) (`runtime/` 8→9 leaves one slot, below the two-slot reserve) and (4);
cluster 4 fails (2) UNVERIFIED, (3) (modelkit src ceiling) and (4);
cluster 5 fails (2) UNVERIFIED and (4); cluster 6 fails (2) and (4), with
the new-dir variant of (3) also failing; cluster 7 fails (4). The root
non-test file count after every proposed lane is **none proposed**; it
remains the observed **27**.

Stop criterion unchanged in substance: a lane may be proposed only with
(1) a completed method-body direct-read audit for every field (the v3
scan is still lexical; CALL-class bodies were not read wholesale),
(2) a written port with an evidenced ≤ 12 count, (3) demonstrated
headroom under both ratchets and the ≥ 2 free child-slot rule, and (4)
root files whose entire contents belong to the group — with root test
fixtures and helpers counted as part of check (4).

---

## 5. Lock & init order (source-grounded; only observed operations)

No universal/global lock order is claimed — only the orderings visible in
the read code.

- **Coordinator recheck:** `recheckMu` protects `recheckSet` and
  `recheckWakeInFlight`. `launchRecheckWake` (coordinator_summarize.go:206–224,
  OBSERVED): `recheckMu.Lock()` :207 → map check/insert (`recheckWakeInFlight`
  :208–214) → `recheckWakes.Add(1)` :215 → `Unlock()` :216; the spawned
  goroutine `defer c.recheckWakes.Done()` :218 and re-locks `recheckMu`
  :219–221 to delete the in-flight entry. The bground wake calls the
  **same coordinator-owned** `recheckWakes` Add/Done **through the port
  accessor, not under `recheckMu`** (runtime/bground/background.go:202–211,
  via `RecheckWakes()` batch_install_ingress.go:509–510) — an Add/Done
  concurrent with `recheckMu`-protected map updates by design, per the
  in-code comment ("waitRecheckWakes covers this detached wake too").
  The WaitGroup itself is NOT detached: it stays a coordinator field
  exposed by accessor; moving it requires redesigning that bridge. Risk:
  any change must preserve WaitGroup Add-before-goroutine semantics.
- **bgArrival (local orders only):** `readTurnFacts` takes `bgArrival`
  BEFORE the DB debt-rows read and spans the in-process arbiter-snapshot
  half (reaction_component.go:540–573 doc comment, OBSERVED), matching
  the completion side. `PersistBGShellCompletion`
  (runtime/bground/background.go:276–304, OBSERVED) holds `bgArrival`
  (via `BgArrivalLock/BgArrivalUnlock` :283–284) across the cancelled-row
  check, the session-notice insert (:293–296) and the `ClaimAutoResumeSlot`
  decision (:304) — the completion notice insert + slot claim happen
  under the same gate. No cross-lock ordering with `recheckMu` or
  `admitMu` is claimed or observed.
- **Coordinator shutdown:** `interrupt.CancelAll`
  (runtime/interrupt/shutdown.go:49–74, OBSERVED): StopRecheckTicker →
  StopWakeScheduler → CloseTimeouts → CloseResponsesWS →
  BeginCallbackShutdown (which locks `callbackMu`, flips `callbackClosing`,
  returns the callback cancel — batch_runtime.go:852–856) → cancels own
  agent (`CancelCurrentAgentAll`) → cancels each delegated driver
  (`DriverAgents` → `driver.CancelAll()`); join
  (`joinShutdownCallbacks`, :77–100) waits `RecheckDone` (chan closed when
  the recheck goroutine returns) → `ReleaseWG().Wait()` (:87) → `NotifyWG().Wait()`
  → optional `CallbackAfterWaitHook`, all under one shared grace timer
  (`agentcall.DefaultCancelAllGrace` or `CallbackJoinTimeout()`).
- **sessionAgent admission:** `tryAdmitRunWg` (agent_control.go:160–168,
  OBSERVED): `admitMu.Lock()` → `shuttingDown.Load()` → `runWg.Add(1)`
  (:166, read-verified) → Unlock; the matching Done is a
  `defer a.runWg.Done()` at agent_run.go:91 (`Run`) and :305
  (`RunWithReservedOwnership`). `CancelAll` (:179–248, OBSERVED order): `admitMu.Lock()` →
  `shuttingDown.Store(true)` → Unlock (gate latch :181–185) → mailbox
  HardStop sweep (`mailboxes` Seq2, :195–212) → `CacheKeepAliveComponent.
  CancelAll()` :218 (callbeat; read-verified) → `titleGens.CancelAll()`
  :226 (title registry; read-verified) → then an **asynchronous**
  `runWg.Wait()` in a goroutine :239
  with a grace select (:244–248 region) — no nested-lock claim is made;
  the Wait is deliberately outside `admitMu`.
- **capsMu** is a separate lock around `bindDiskCaps`/`diskCapsRef`
  (agent.go:476–485); **no combined ordering with `admitMu` was observed**
  in root non-test code.
- **Init order (observed):** `NewCoordinator` (coordinator.go:307–440)
  builds the keyed literal :335–351, applies post-literal field writes
  :356–396 (incl. `responsesWS` :389, `currentAgent` :395, the `agents`
  map entry :396), then installs the optional batch stores via
  `SetCoordinatorSessionNoticeStore` (:399 region) /
  `SetCoordinator*` family (:397 onward — `SetCoordinatorSessionNoticeStore`
  called at coordinator.go:399, then the exec/cred/… setters;
  batch_install_bridge.go:492/549/590/631/649/676/701). These setters
  bind the store fields only — **none of them installs `readyWg`**
  (no readyWg touch anywhere in the ctor/setter block, read-verified)
  **before** the coordinator is published.
  `NewSessionAgent` (agent.go:507–550) initializes the literal (incl.
  `CacheKeepAliveComponent` :528) and then sets `a.titleGen` with the
  `titleGenHost` adapter :548 (the host needs the back-reference, hence
  post-literal). Zero-value fields (`admitMu`, `shuttingDown`, `runWg`,
  `wsHomeOverride`, `testReserveRebindSeam`, `capsMu`) are deliberately
  **not** keyed literal entries — the zero value IS the initialization
  (the mailbox map and the WGs start empty/zero and are safe to use
  as-is).
- **`readyWg` note:** it is a **zero-value** field — `NewCoordinator` does
  not initialize it (no ctor touch; OBSERVED by the ctor scan and direct
  read of :335–396). Its `readyGate` semantics (waiters parked in
  `.Wait()` while later re-registration happens, e.g. around
  `UpdateModels`) are a concurrency property of that type; the semantic
  claim is UNVERIFIED here — only the zero-value init, the `ReadyGate`
  escape (coordinator_tools.go:532) and the Wait call sites are
  OBSERVED; the "11 Wait lines" count was re-verified by grep this pass
  and the eleven exact source paths are listed in the §1 `readyWg` row
  (coordinator.go:452, coordinator_run.go:701/:826, credentials.go:98,
  batch_model_tools.go:656, batch_install_ingress.go:637,
  coordinator_agent_control.go:855, batch_install_bridge.go:548/:675,
  agent.go:713, batch_exec_agent.go:839) — the stable evidence is the
  path list, not the count. Risk: any extraction must not change the
  zero-value-init contract, and any field move must migrate or re-home
  those eleven root call sites plus the root test helpers that reach
  recheck/releaseWG internals directly (`waitDrainIdle`,
  drain_attempt_fixture_test.go:187–195; `waitReleases`, :185).

---

## 6. Evidence vs. proposal summary

  OBSERVED: 27 root non-test / 528 root test files (`ls`); struct anchors
  coordinator.go:75, agent.go:234, embedded keepalive agent.go:450;
  65 + 42 named fields (v3 extraction); **the per-field rows in §1/§2 —
  as scanner outputs, NOT exhaustive class inventories** (the v3 alias
  coverage is incomplete and receiver static types are not generally
  provable, so count-level access coverage stays UNVERIFIED; only the
  individually cited lines are OBSERVED)
  (stored `fields_v3.py` scan, artifacts
  `docs/plans/2026-12-06-agent-core-ownership-map-analysis/sel_v3.tsv`, `perfield_v3.txt`, `field_report_v3.txt`,
  `coord_fields.tsv`, `sa_fields.tsv`, machine-diffed against the v2
  tables); all ADDR lines (coordinator: activeModelRole,
  activeModelRoleMu, arb ×2, bgArrival, callbackCancel, callbackClosing,
  callbackCtx, callbackMu, notifyWG ×2, modelCache, modelCacheEpoch,
  modelCacheMu, readyWg, recheckWakes,
  releaseWG ×3, sharedBuildScopeMu, wakeScheduler; sessionAgent: runWg
  exactly once); constructor keyed lists + ctor writes; §3 ports re-read
  THIS PASS: interrupt Shutdown (12) / TickOps (9),
  turnstep.CompactionHost (2) / RecoveryHost (10), toolset.Host
  composition, drainctl.ReactionPort composition (13),
  agentcall.CoordinatorPort embedding, bground
  WakePort/ShellPort/PolicyPort (background.go:45–80) — all other §3
  rows are carried UNVERIFIED (see the §3 table); bground
  background.go:45–80 read this pass; runtime/batch/exec/policy
  child-dir counts (`ls`);
  interrupt/shutdown.go:13–104; agent_control.go:158–248;
  coordinator_summarize.go:495; drain fixture/test lines; the two guard
  scripts and CLAUDE.md rule text.
- UNVERIFIED: the port counts marked UNVERIFIED in the §3 table (carried
  prior recount, not redone this pass — including supervision.Ports/
  ReleasePorts, turnstep TurnBudgetPort/SummarizeUsagePort/Tree,
  sessionowner.Host, toolset child ports, modelkit trio, agentcall
  quintet, bground sub-ports); receiving-package file-count table (prior
  `ls`, not re-run this pass); `readyWg`/readyGate re-register
  semantics; the sibling recheck lane's `recheck.Host` design and any
  `runtime/recheck` package (absent here); `wsHomeOverride` write path;
  callbeat/`provauth`/`responsesws`/`titlegen`/`wakectl`/`batchflow`
  (incl. `BatchCutoverGlueHost`)/`drainctl`-remaining counts; any
  arithmetic labelled as computed (8→9 leaves 1; 9→10 leaves 0) — the
  inputs are OBSERVED, the subtraction is trivial arithmetic and labelled
  UNVERIFIED per convention; per-field occurrence totals (§1/§2 counts
  are scanner outputs — see the scanner caveats: alias receivers and
  receiver static types are not generally provable, so access coverage is
  UNVERIFIED at count level); any method-body semantics behind CALL rows
  not individually read.
- PROPOSED: cluster groupings, ceiling applicability to contract types,
  owner-first precondition, empty lane sequence, risk notes in §5.
- **Final report (v4 — document-only; every entry source-verified):**
  (1) `readyWg` stays **11** Wait lines; the "9 / comment-only bridge
  :548/:675" review claim was rejected at source. (2) `persistentMode` /
  `rateLimitNotify` Stores → writes, Loads → reads; `modelCache` root
  object mutations (contract_bridge.go:799/:805) + modelkit state
  use via escaped pointers recorded. (4) `bgArrival`/`arb` adapter
  receivers/closures named with verified types. (5) removed the false
  `subAgentDrivers` :759 write and the false "no production read" for
  `inlineWindowDisabled`; `diskCaps` relabelled late-bound. (6)
  `activeRequests`/`tools`/`runWg`/`titleGens`/`smartModel` rows restated
  as exact call sites / handoffs; `turnBudget` ambiguous. (7) scanner
  caveat: exhaustive R/W sets NOT claimed. No code/test/git changes;
  report artifacts untouched.
## 7. Known gaps after the second review (2026-12-06) — NOT closed

Two lane rounds produced this map; the second lane review still returned FAIL
with four P1 findings. They are recorded here instead of a third round (review
stop rule: the conclusion below does not depend on them, and a code lane must
not start from this map until they are closed). Each was checked against the
tree by the reviewer.

1. **Field inventory is incomplete.** The scanner omits coordinator reads through
   `b.coord.cfg` (`internal/agent/batch_cli.go` around lines 75 and 266) and
   `a.c.arb` (`internal/agent/coordinator_tools.go` around line 349), and
   misses the embedded-field selector at `internal/agent/agent_control.go`
   around line 218; it attributes the `arbiter` accessor to `coordinatorIsNil`
   (`sel_v3.tsv` line 14; `internal/agent/batch_install_bridge.go` around
   lines 745-746). The per-method reader and writer sets are therefore not
   established; treat every "no other file reads this field" statement as a
   lead, not a proof.
2. **Capacity and port checks are incomplete.** Confirmed: `Shutdown` 12
   methods, `TickOps` 9, eight `runtime/` children, ten `modelkit` production
   files. Missing: child-directory counts of the receiving directories, and
   member lists for most candidate ports (existing interfaces do not establish
   an extraction port). Counts in this document are partly fresh and partly
   carried forward from earlier ledgers; recount with `ls` before a lane.
3. **Lock and initialization order is incomplete.** The debt reader takes
   `bgArrival` before the DB read and then `Arbiter.mu` for the snapshot
   (`internal/agent/runtime/batch/batchflow/batch_glue.go` around lines 102 and
   170; `internal/agent/runtime/exec/drainctl/turn_arbiter_state.go` around
   lines 161-163). `bgArrival` initializes lazily on its first `Lock`
   (`internal/agent/runtime/batch/batchadapter/subagents/context_mutex.go`
   around lines 15-19). The shared recheck wait group is correctly identified,
   but shutdown joins the ticker channel and the release and notify groups, NOT
   the detached recheck wakes (`internal/agent/runtime/interrupt/shutdown.go`
   around lines 80-88): a redesign must state who joins them.
4. **The retained-test ledger is incomplete.** `waitDrainIdle` also holds
   `internal/agent/drain_transport_timeout_test.go` (around line 71) and
   `internal/agent/batch_reaction_persist_test.go` (around line 85) to the root
   fixture; for admission, the shared `testSessionAgent` helper registers
   `runWg.Wait` directly (`internal/agent/common_test.go` around lines
   147-174). Each lane must say what stays in the root and how its coverage is
   preserved.

What the map does establish (observed by the lane and confirmed by the review):
the three selector errors of the first review are corrected; the root holds 27
non-test files; and no candidate cluster was shown to pass all four checks of
the cutting rules, so no extraction lane can start now. That agrees with the
decision of the sprint plan section 10.4: further reduction of the agent root
is a redesign by state ownership, to be planned from a corrected inventory
(close gaps 1 to 4 first), not a mechanical move.
