# `internal/app` Run-Cluster Decomposition Design — 2026-12-01 (rev 9, final)

Status: DESIGN ONLY. No source, tests, builds, or git state were modified.
Every file:line claim was re-read against the current worktree this session;
anything not read line-by-line is UNVERIFIED. **No compile target below has
been run; every build/test check is PLANNED and UNVERIFIED until executed.**

## 0. Scope, counts, conventions

- Root package `internal/app`: exactly **14 non-test Go sources** (`app.go`,
  `app_accessors.go`, `app_bridge.go`, `app_finalization_wiring.go`,
  `app_lifecycle.go`, `app_run.go`, `app_run_async.go`, `app_run_async_fsm.go`,
  `app_run_async_wait.go`, `app_run_gates.go`, `app_run_request.go`,
  `app_run_reviewer.go`, `app_run_reviewer_outcome.go`, `app_run_setup.go`).
- Limits: root ≤ 10 non-test files, ≤ 10 source files per directory
  (`apprun` ends at exactly 10 — cap met), ≤ 10 direct child directories,
  files ≤ 880
  target / ≤ 900 hard, imports downward only (children never import
  `internal/app`; `apprun/review` never imports `apprun`).
- Direct children of `internal/app` (6): `appbatch` (code), `apprecovery`
  (code), `apprun` (code; nested `apprun/review`), `itest` (**test-only**:
  `doc.go` + tests, no production code), `projects` (**child code dir** —
  `projects.go` is production code), `testdata` (fixtures, not a package).
  Nested code dirs: `appbatch`, `apprecovery`, `apprun`, `apprun/review` = 4.
  No new directory is created; the component below lives in the existing
  `apprun` package.
- Child non-test counts at baseline: `appbatch` 7, `apprecovery` 1, `apprun`
  1 (`run_on_finish.go`), `apprun/review` 5 (`errors.go` 259, `evidence.go`
  **883 — violates the 880 target** (within the 900 hard cap) until C0's
  split lands and its planned compile passes; review is **not** compliant
  before C0), `outcome.go` 353, `results.go` 573, `strip_json.go` 364.
- Importers: `git grep -l 'rush/internal/app' -- '*.go'` = **211 files**;
  narrower `git grep -l 'internal/app"' -- '*.go'` = 179. Per-symbol impact
  is not proven by the count; §6 lists per-stage evidence.
- External pins (read this session): `sdk/sdk.go:65-69` aliases
  `RunRequest`/`RunResult`/`RunOverrides`/`RunMode`;
  `internal/serve/cmd/cli/execute.go:78` `app.RunTimeoutError`;
  `internal/serve/cmd/sessions/sesskit/status.go:111`
  `app.SessionActivityBatchResult`; `app.RunResult` at
  `internal/serve/cmd/admin/reports/result.go:187`,
  `internal/serve/cmd/cli/cmdkit/out/envelope.go:119,132`,
  `internal/serve/cmd/run/finish/run_finalization.go:77-79`,
  `run_finalization_gate.go:46-55`.

## 0.1 First-lane estimate and the chosen design

- **First actual code lane**: **0 whole-file moves** before prep. After the
  prep stages land, six whole-file deletions become available (M1, C5, C7,
  C8, C10a, C10b), each in its own compilable commit, UNVERIFIED pending
  the planned builds. It is **not** claimed the files are safely removable
  today.
- **Single-file rule (revised rev 8)**: every physical move below is exactly
  one root file deleted/created per commit; other root files in the same
  commit are *edited* (call-site retargets, method excisions, forwarders),
  never moved. The ratchet (§5.1) shows root excess never grows.
- **Chosen target (operator-selected, not debt)**: complete the deeper
  **RunCore component-with-port** extraction (§4) so the remaining files can
  be cut over and deleted in compilable commits. This design IS the deeper
  change: package `apprun` becomes the run-core component owning request
  types, setup, the loop receiver family, and reviewer logic; root keeps a
  facade of `App` wrappers and the `cliLoop` family; all root↔child edges
  are the child-owned ports of §3.
- **Honest sequencing statement**: no accepted physical single-file move
  order exists from current evidence until the component+port extraction is
  built. The sequence in §5 has preparatory port/API stages (each compiles;
  each moves at most one physical file; other same-commit root changes are
  edits — retargets, excisions, forwarders — listed per stage). Compile acceptance of every
  stage is UNVERIFIED until the planned compilers run; this document
  designs, it does not guarantee builds.
- End state if the plan completes: **root 8**, `apprun` **10**,
  `apprun/review` 6 (after C0), `appbatch` 7, `apprecovery` 1.

## 1. Inventory and why these four files

### 1.0 Selection rationale

The four candidates (`app_run_gates.go` 499, `app_run_request.go` 551,
`app_run_setup.go` 814, `app_run_reviewer_outcome.go` 867) over the other
10 root files:

1. **Seam concentration**: their external surface is consumed through two
   root seams — the App wrapper block `app_bridge.go:70-131` and `LoopHost`
   `app_bridge.go:457-470` (12 methods) — plus direct calls from
   `app_run.go`/`app_run_async*` (exact lines §1.5). The other files are
   pinned elsewhere: `app_run_async*.go` (880/790/817) are the `cliLoop`
   receiver family (staying root by design); `app_accessors.go` holds
   constructors/public wrappers (`ExecuteRun` :148, `runEnv` :98-141);
   `app_bridge.go` is the alias/adapter hub; `app.go`/`app_lifecycle.go`/
   `app_finalization_wiring.go` are lifecycle/finalization concerns
   (spot-read only; UNVERIFIED at symbol level).
2. **Sizes** 499-867 fit the caps without forced splits (only pre-extracted
   blocks move first).
3. **Receiver load**: only gates carries receiver methods (2), regroupable
   in-root (P2a); the async family's ~50+ `cliLoop` methods cap out any
   port.
4. Per-file inventories (receivers / free functions / exported names /
   users) are §1.1-§1.5. `app_run_setup.go` declares the **exported**
   `RunEnv` (:608) — the only exported run-cluster type among the four.

### 1.1 `app_run_gates.go` (499)

Free funcs/vars/consts: `subAgentToolNames` (var :34; read :47,
`app_run_setup.go:295`), `disableSubAgentToolsInConfig` :46,
`disableToolsInConfig` :66, `shouldBypassSubAgentBan` :111,
`captureReviewBasis` :125, `shouldRunReviewerPass` :145,
`reviewerPassScopeOpenRetries` (const :161), `reviewerPassBlocked` :175,
`runAllowlistSpecFromConfig` :214, `fsToolsForScope` :235, `processHome`
:272 (private `app.home` :276-278; caller `app_accessors.go:173-175`),
`refuseForeign` :291, `owns` :300, `resolveSession` :308, `resolveRunSession`
:407, `drainPendingMaxAttempts` (const :414), `drainPendingAfterAttemptSeam`
(var :416), `drainPendingBeforeRun` :419, `waitLocalOwnerReleased` :484.
Receiver methods: `(*cliLoop).retryTransientRead` :245 (callers
`app_run_async.go:811,830`), `(*executeRunLoop).usageBySession` :264 (caller
`app_run_reviewer.go:767`). Exported names: **none**.

**M1 direct-caller enumeration (grep-verified; each is retargeted or served
by a root forwarder inside M1's compile):**
`app_run.go:89` `resolveRunSession` → `apprun.ResolveRunSession(p, …)`;
`:117` `drainPendingBeforeRun` → `apprun.DrainPendingBeforeRun(p, …)`;
`:540` `captureReviewBasis` → `apprun.CaptureReviewBasis(p, …)`; `:640`
`shouldRunReviewerPass` → `apprun.ShouldRunReviewerPass(...)` (pure, no
port); `:643` `reviewerPassBlocked` → `apprun.ReviewerPassBlocked(p, …)`;
`app_run_async.go:215` `resolveSession` → `apprun.ResolveSession(p, …)`;
`:245` `captureReviewBasis` → `apprun.CaptureReviewBasis(p, …)`;
`app_run_async_wait.go:48` `shouldRunReviewerPass`; `:507/:510/:578` are
host-mediated (unchanged); `app_run_async_fsm.go:624`
`shouldRunReviewerPass`; `app_run_setup.go:295` `subAgentToolNames` →
root-local copy (kept in setup). Test direct callers (grep-verified) get
root-private forwarders: `shouldBypassSubAgentBan`
(`run_subagent_bypass_test.go:84,106`), `runAllowlistSpecFromConfig`
(`run_allowlist_test.go` :39-219), `shouldRunReviewerPass`
(`run_reviewer_pass_gate_test.go:93`), `fsToolsForScope`
(`app_run_folder_scope_test.go` :52-84), `owns`
(`app_run_workspace_test.go:85,153`). `refuseForeign` has **no** direct test
caller (grep over `*_test.go` returned none this session); no forwarder.
Env-taking helpers are reached via existing `App` methods
(`run_subagent_bypass_test.go:162` etc.).

### 1.2 `app_run_request.go` (551)

Exported: `RunMode` :20 (+consts :22-38), `RunOverrides` :41 (**private
`roleContract *session.RoleContract` :55**), `RunRequest` :204 (**12 private
controls** :218-260: `onSessionResolved`, `captureResult`, `loopTurn`,
`drainTurn`, `reviewerTurn`, `nudgeTurn`, `reportTurn`, `deferReviewer`,
`reviewerConfig`, `reviewerReport`, `reviewBasis`, `onTurnSubmitted`).
Private: `(*RunRequest).mutationFree` :294; `terminalReconciliation` type
:298-318 (**5 lowercase fields**: `message`, `toolCalls`, `toolCallByID`,
`toolCallsNoID`, `combinedText`); `reconcileTerminalMessage` :332; pure
`continuationChainText` :472, `joinContinuationText` :535, `isRunMessage`
:539. Field access outside the file: `app_run.go` (:104-105, :263, :363,
:442, :447, :526-548, :574-591, :637-640), `app_run_async.go:287-303,358-386`
+ `:175-177`, `app_run_async_wait.go:430`, `app_run_reviewer_outcome.go:280,
303`, `app_run_setup.go:132,138,220-223,459`. Root tests touching privates:
§3.3-E (grep-verified). **A root type alias never grants unexported
field/method access** — hence the C3 exported-control API and C4 move.

### 1.3 `app_run_setup.go` (814)

`prepareAdmittedRun` :39; `runExecSetup` :61-86 (fields verbatim §3.7);
`sessionExecutionProviderIntent` :89-95;
`explicitSessionExecutionProviderIntent` :97; **exported `RunEnv`** :608-652
(field `SessionActivity` :636 → root type `app_accessors.go:507`; batch
result :516); `(*executeRunLoop).resetForReviewerPass` :655-693 (end brace
:693; ≈39 lines; receiver-pinned — excised into `apprun/reviewer_methods.go`
at C7); `buildReviewerPassTurn`
:731; `reviewerCallOptions` :764. `prepareExecuteRun` :127 production
callers: `app_run.go:60,377`; `App.prepareExecuteRun` wrapper
`app_bridge.go:129-131` — no non-test caller found by grep (UNVERIFIED
beyond grep).

### 1.4 `app_run_reviewer_outcome.go` (867)

Exported names declared here: **none**. `SubAgentOutput` =
`apprun/review/results.go:140` (alias `app_bridge.go:569`); `RunResult`
`results.go:23` (alias :560). Decls: `reviewVerdictPattern` (var :61),
`parseReviewVerdict` :71, `reviewerTurnPrompt` :92, `reviewerSessionMode`
:112, `runFreshReviewerTurn` :126, `reviewResultSessionID` :166 (callers:
`app_run.go:694,718,732`, `app_run_async.go:430,492`,
`app_run_async_fsm.go:634,666`), `runFreshReviewerAttempt` :173,
`reviewerPackageTokenTarget` (const :196), `runFreshReviewerPhase` :199,
`reviewerPackageParts` :329, `boundedReviewerPackage` :334, pure text
shapers :391-546, `attachReview` :554, `reviewerToolCallCount` :593,
`reviewFailureKeepsPrimary` :616, `recordReviewFailure` :628,
`reviewVerdictStderr` :641, `messageText` :647, `drainCompletion` :655-667,
`cloneAssistantIDSet` :669-678, `recordDrainAssistantIDs` :680-714,
`(*executeRunLoop).adoptDrainIdentity` :716-754, `maxSubAgentTextChars`
(const :784), `collectSubAgentOutputs` :796, `lastAssistantText` :831,
`subAgentSummaryStats` :849. Root-private deps: `roleContract` write :280,
private `RunRequest` literal :303, root `executeRun` :303,
`setReviewerResumeSession` (`app_run_async_fsm.go:324`) + `runRoleName`
(`app_run.go:813`), bridges (:143,183,212,297,619,621).

### 1.5 Supporting files

- `app_run_reviewer.go` (862): `executeRunLoop` struct :84-156; methods
  `runTurnPhase` :163, `handleMessageEvent` :386, `drainMessageEvents` :455,
  `mergeReconciledToolCalls` :484-496 (lowercase
  `terminalReconciliation` field reads), `foldLiveToolCallCounts` :515,
  `ensureInvocationToolInventory` :523, `flushTerseOutput` :541, `finish`
  :555 (:576-580 whole-struct copy `*s.cachedTerminal`); out-of-file methods
  `usageBySession`, `resetForReviewerPass`, `adoptDrainIdentity`;
  `drainCompletion` produced :202,283,370, consumed :301; host
  `findOrphanPartial` call :773.
- `app_run.go` (900): `cleanupTimeout` :23; seams :30/:35/:39; `executeRun`
  :46 (builds `executeRunLoop` :542-545; `prepareExecuteRun` :60;
  `prepareAdmittedRun` :377; `reviewResultSessionID` :694,718,732);
  `resolveRunRole` :775, `runRoleName` :813, `shellQuoteRunRole` :821,
  `RunTimeoutError` :841-848, `runResumeRole` :850, `classifyRunTimeout`
  :860, `runTimeoutCommitted` :897. Gates callers :89,:117,:540,:640,:643.
- `app_bridge.go` (634): `LoopHost` :457-470; `loopHost` adapter :472-533;
  `turnRunFunc` :539; `findOrphanPartial` :330 (wrapper :320); review
  aliases :556-634; App run wrappers :70-131.
- `cliLoop` family (stays root): `app_run_async.go` 880 (`:168` entry;
  `:172` `resolveRunRole`; `:175-177` roleContract; `:215` `resolveSession`;
  `:245` `captureReviewBasis`; literals :195/:287/:358/:375; `newLoopHost`
  :240; `reviewResultSessionID` :430,492; `runTimeoutCommitted` :428;
  `retryTransientRead` :811,830), `app_run_async_fsm.go` 790 
  (`setReviewerResumeSession` :324-332; `mergeReviewerWarnings` :334;
  `classifyRunTimeout` :593; `reviewResultSessionID` :634,666;
  `shouldRunReviewerPass` :624), `app_run_async_wait.go` 817 (nudge literal
  :430; `runResumeRole(runRoleName(…))` :804; `shouldRunReviewerPass` :48;
  host calls :507,:510,:578).

## 2. RunCore component, dual interfaces, call flow

**RunCore = package `apprun`.** It owns: `Env`
(+`SessionActivity`/`SessionActivityBatchResult`, moved with `RunEnv`
because its field signature at :636 needs them), `RunMode`, `RunRequest`,
`RunOverrides` (+ the exported control API, §3.3), `runExecSetup`/`ExecSetup`
field API, `executeRunLoop` + its complete method set (`runTurnPhase`,
`handleMessageEvent`, `drainMessageEvents`, `mergeReconciledToolCalls`,
`foldLiveToolCallCounts`, `ensureInvocationToolInventory`,
`flushTerseOutput`, `finish`, `usageBySession`, `resetForReviewerPass`,
`adoptDrainIdentity`) + `drainCompletion` + `cloneAssistantIDSet` +
`recordDrainAssistantIDs` — **one receiver family, one component** — and the
reviewer logic (`runFreshReviewerTurn/Attempt/Phase`, `attachReview`, text
shapers, `parseReviewVerdict`), plus `executeRun`/`runExecute`, the timeout
cluster, gates helpers, and `apprun.LoopHost`. Root keeps: `App` facade
wrappers, `cliLoop` family + root lowercase `LoopHost`, `runEnv()`
constructor (needs `*App` private fields — construction stays root, type
child-owned), alias block.

**Cycle resolution (executeRun ↔ runFreshReviewerPhase).** Chosen (rev 8):
a **child-owned re-entry port**, so executeRun and the reviewer cluster can
move in two separate single-file commits. The only illegal child→root edge
is `runExecute → runFreshReviewerPhase` (`app_run.go` reviewer-attempt
region, today reaching `runFreshReviewerPhase` at
`app_run_reviewer_outcome.go:199`). The reverse edge
(`runFreshReviewerPhase:303 → executeRun`) is legal at any time because
root code may call exported `apprun` functions and child code calls its own
package-local `runExecute`. Port (10 members, ≤ 12; see the annotated interface below):

```go
type ReviewerPort interface { // child-owned, apprun/request.go — 10 members, ≤ 12
    // old edge: executeRun's reviewer attempt → runFreshReviewerPhase
    RunReviewerPhase(ctx context.Context, req RunRequest,
        attempt int, stderr io.Writer) (*RunResult, error)
    // old: executeRun's reviewerPassBlocked pre-check (:631-643 region)
    ReviewerPassBlocked(ctx context.Context, sessionID string,
        stderr io.Writer) bool
    // old: reviewResultSessionID result bookkeeping on the phase outcome
    ReviewResultSessionID(result *RunResult, sessionID string) string
    // rev 9 additions — every remaining reviewer symbol referenced by
    // executeRun (`app_run.go:575-577,656-661,665-759`, grep census):
    // old: reviewerSessionMode (outcome :112; pure config read)
    ReviewerSessionMode(cfg *config.Config) string
    // old: runFreshReviewerTurn (outcome :126; :576 region)
    RunFreshReviewerTurn(ctx context.Context, parentID string,
        basis *review.ReviewBasis, report string, overrides RunOverrides,
        failIfBusy bool, stderr io.Writer) (*RunResult, error)
    // old: runFreshReviewerAttempt (outcome :173; :659)
    RunFreshReviewerAttempt(ctx context.Context, parentID string,
        basis *review.ReviewBasis, finalText string, attempt int,
        overrides RunOverrides, failIfBusy bool,
        stderr io.Writer) (*RunResult, error)
    // old: retryStalledReviewerPass (root alias app_bridge.go:633 =
    // review.RetryStalledReviewerPass; :663)
    RetryStalledReviewerPass(fn func() (*RunResult, error)) (*RunResult, error)
    // old: attachReview (outcome :554; :700,:733,:742) — same name as the
    // LoopHost member but a distinct interface; the root port impl is a
    // separate struct (not `loopHost`), so no double-implementation clash
    AttachReview(ctx context.Context, final *RunResult, sessionID,
        reviewText string, stderr io.Writer)
    // old: recordReviewFailure (outcome :628; :676,:719,:744,:757)
    RecordReviewFailure(final *RunResult, stderr io.Writer, err error)
    // old: reviewFailureKeepsPrimary (outcome :616; :752)
    ReviewFailureKeepsPrimary(runCtx context.Context, err error) bool
}
```

**Not port members — reached directly through the legal `apprun` →
`apprun/review` import** (child executes these as package-`review` symbols;
no root dependency): `ErrRunQueued` (= `review.ErrRunQueued`, root alias
`app_bridge.go:609`) → child `execute_run.go` uses `review.ErrRunQueued`;
`ErrReviewerUnresponsive` (root alias :612 = `review.ErrReviewerUnresponsive`)
→ `review.ErrReviewerUnresponsive`; `turnRefusedByOwner` (root alias :630 =
`review.TurnRefusedByOwner`) → `review.TurnRefusedByOwner` — aliases themselves
are NOT moved to the child, and no `apprun` alias for them is required by any
verified pin (grep: `ErrRunQueued`/`turnRefusedByOwner` external use none
found this session — UNVERIFIED beyond grep; root keeps its alias vars for
root files until C10b deletes their last root caller).

Port collapse: at C10b the reviewer outcome cluster moves into `apprun` and
all ten members become package-local calls; members 4-10 are droppable in the
optional C11 cleanup, restoring the 3-member permanent core. Root facade
functions remain on root types (`RunEnv`-taking signatures are satisfied via
`Env`, which embeds root-built closures — construction stays root, §2).
Root impl at C10a: ten forwarders ≈80 lines in `app_bridge.go`
(634 → ≈714, still under the 880 target) forwarding to the still-root
`runFreshReviewerPhase`/`reviewerPassBlocked`/`reviewResultSessionID`/
`reviewerSessionMode`/`runFreshReviewerTurn`/`runFreshReviewerAttempt`/
`attachReview`/`recordReviewFailure`/`reviewFailureKeepsPrimary` and
`review.RetryStalledReviewerPass`.

`Env` gains one member `Reviewer ReviewerPort`, set by root `runEnv()`
(construction stays root — §2 below). Interim (C10a, executeRun already
child, reviewer cluster still root): the root impl in `app_bridge.go`
(forwarders listed above) calls the still-root reviewer functions;
`runFreshReviewerPhase:303` re-entry calls
exported `apprun.ExecuteRunNested` — root→child, legal, and the runtime
re-entry is the same recursion that exists today (bounded by
`reviewerPassScopeOpenRetries` semantics). Final (C10b, reviewer cluster
child): child `execute_run.go` uses `env.Reviewer` if non-nil (root impl
now forwards to exported `apprun.RunReviewerPhase`), else the
package-local implementation; no import cycle either way. The port is
permanent (not debt): it is the dependency inversion that keeps
`apprun` free of a root import.

Rejected alternative, recorded: co-locating both in one component cutover
(one multi-file commit) — rejected because the code-lane contract requires
one physical file moved per compilable commit.

**Dual interfaces (D).** (1) The **root-private** `LoopHost` (lowercase
methods, `app_bridge.go:457-470`) stays root unchanged — `cliLoop` keeps
lowercase calls, and test hosts like `reportRecoveryHost`
(`app_run_async_ended_retry_test.go:122-177`: embeds `LoopHost`, overrides
lowercase `executeRun`, drives `&cliLoop{host: host}` and
`host.executeRun(ctx, RunRequest{drainTurn: true})` :214) keep custom
override dispatch with zero edits. (2) The **child-owned** `apprun.LoopHost`
with 12 exported methods (§3.1). Root adapter `loopHost` implements **both**
method sets (lowercase + exported are distinct methods, no conflict).
`executeRunLoop`'s field is retyped to `apprun.LoopHost` at the C7 cutover;
`cliLoop`'s field keeps the root interface. **No interface alias is claimed
anywhere.**

**Call flow after the cutover** (no child→root import, no recursion):

- `func (apprun) ExecuteRun(env Env, host LoopHost, ctx context.Context,
  req RunRequest) (*RunResult, error)`; `host == nil` selects the
  child-local `defaultLoopHost{env}`; `ExecuteRunNested(env, ctx, req)` =
  `ExecuteRun(env, nil, ctx, req)` (today's fresh-`newLoopHost` re-entry,
  `app_run.go:542-545`). The moved `executeRun` body is unexported
  `runExecute(env, host, ctx, req)`; the reviewer re-entry
  (`runFreshReviewerPhase` :303) calls package-local `runExecute(env, nil, …)`
  — never through the root adapter, so no self-host recursion.
- Root `App.ExecuteRun` (`app_accessors.go:148-150`) becomes
  `return apprun.ExecuteRun(app.runEnv(), app.loopHost(), ctx, req)`.
- Root adapter exported-set `ExecuteRun` member forwards to
  `apprun.ExecuteRunNested`.
- `app_run_async.go:195` calls `executeRun(env, ctx, RunRequest{…})` with
  the function-local `env` — after the cutover:
  `apprun.ExecuteRun(env, nil, ctx, req)`. Loop literals keep
  `l.host.executeRun(...)` via the root adapter — the host flows from
  `cliLoop` through the adapter, never from root into the child.

Construction ownership: `App.runEnv()` (root) builds `apprun.Env`;
`PrepareExecuteRun` (apprun) builds `runExecSetup`; `runExecute` (apprun)
builds `executeRunLoop` with the host argument; root `cliLoop` builds
`RunRequest` only via §3.3 builders; root `loopHost()` builds the adapter;
GateParams values are built at `App` wrapper entry and inside the root
adapter (§3.2).

## 3. Ports and child-owned API (exact signatures)

### 3.1 `apprun.LoopHost` — 12 exported methods (≤ 12)

```go
type LoopHost interface {
    ExecuteRun(ctx context.Context, req RunRequest) (*RunResult, error)
    DrainPendingBeforeRun(ctx context.Context, sessionID string) error
    WaitLocalOwnerReleased(ctx context.Context, sessionID string) error
    CaptureReviewBasis(ctx context.Context, role config.SelectedModelType,
        prompt string, start time.Time) *review.ReviewBasis
    AttachReview(ctx context.Context, final *RunResult, sessionID,
        reviewText string, stderr io.Writer)
    ReconcileTerminalMessage(ctx context.Context, sessionID string,
        baselineIDs map[string]struct{}, baselineKnown bool,
        runStart time.Time, ownID string, ownIDs map[string]struct{},
    ) (TerminalReconciliation, error)
    CollectSubAgentOutputs(ctx context.Context, parentSessionID string,
    ) []review.SubAgentOutput
    SubAgentSummaryStats(ctx context.Context, parentSessionID string,
    ) (count int, totalChars int)
    FindOrphanPartial(ctx context.Context, sessionID string,
    ) *review.RecoveredPartial
    BatchCutoverWriter() *sql.DB
    BatchCutoverReader(writer *sql.DB) *sql.DB
    BatchFinishedWork(ctx context.Context, sessionID string,
    ) ([]appbatch.QuotaWorkRow, bool, error)
}
```

Root adapter `loopHost` implements both sets; per-member impl: (1)
`apprun.ExecuteRunNested(h.env, ctx, req)`; (2)-(9) forward to the matching
`apprun` export with `h.env`; (10)-(12) call `h.env.*` closures unchanged.
`turnRunFunc` (`app_bridge.go:539`) moves at C6. The root adapter keeps both
sets from C6; trimming in C11 (renamed cleanup stage, counts unchanged) is
optional and moves dependent tests.

### 3.2 `apprun.GateParams` — the port actually threaded through calls

```go
type GateParams struct {            // 6 members ≤ 12
    Env                                  // embedded apprun.Env
    AfterDrainAttempt func(string)       // root impl closes over the root seam var :416
    SubAgentToolNames func() []string    // root impl: fresh-slice child fn; never an exported mutable var
    // Retry capability for reviewerPassBlocked (app_run_gates.go:202):
    // the child reads NO root globals — pause, sleep and retry bound all
    // arrive through the port, built fresh at each root wrapper entry.
    RetryPause            time.Duration // old root var cliDBRetryPause (app_run_async.go:32, 500ms)
    SleepOrCtxDone        func(context.Context, time.Duration) bool // old app_run_async_wait.go:27; nil ⇒ child default copy
    ReviewerScopeOpenRetries int         // old const reviewerPassScopeOpenRetries (app_run_gates.go:161, 3)
}

// port-taking (seam needed):
func (apprun) DisableSubAgentToolsInConfig(p GateParams)
func (apprun) DisableToolsInConfig(p GateParams, toolNames []string)
func (apprun) CaptureReviewBasis(p GateParams, ctx context.Context,
    role config.SelectedModelType, prompt string, start time.Time) *review.ReviewBasis
func (apprun) ReviewerPassBlocked(p GateParams, ctx context.Context,
    source agent.ReactionDebtSource, sessionID string, stderr io.Writer) bool
// child body keeps the :175-211 loop verbatim but reads
// p.RetryPause / p.ReviewerScopeOpenRetries / p.SleepOrCtxDone (or the
// child's own sleepOrCtxDone copy) instead of the root globals — so the
// child never imports or reads a root var.
func (apprun) ResolveSession(p GateParams, ctx context.Context,
    continueSessionID string, useLast bool) (coresession.Session, error)
func (apprun) ResolveRunSession(p GateParams, ctx context.Context,
    drainTurn bool, continueSessionID string, useLast bool) (coresession.Session, error)
func (apprun) DrainPendingBeforeRun(p GateParams, ctx context.Context,
    sessionID string) error
func (apprun) WaitLocalOwnerReleased(p GateParams, ctx context.Context,
    sessionID string) error

// pure — no port, plain exported funcs:
func (apprun) ShouldBypassSubAgentBan(role config.SelectedModelType,
    cfg *config.Config) bool
func (apprun) ShouldRunReviewerPass(role config.SelectedModelType,
    cfg *config.Config) bool
func (apprun) RunAllowlistSpecFromConfig(p *config.Permissions) permission.RunAllowlistSpec
func (apprun) FsToolsForScope(scope *permission.FolderScope) []string
func (apprun) RefuseForeign(sess coresession.Session) error
func (apprun) Owns(sess coresession.Session, workspaceRoot string, home bool) bool
```

Root construction: `App` wrappers (`app_bridge.go:70-127`) and the root
`loopHost` adapter build `GateParams` once per entry — e.g.
`apprun.GateParams{Env: app.runEnv(), AfterDrainAttempt: drainSeamForward,
SubAgentToolNames: apprunSubAgentToolNames, RetryPause: cliDBRetryPause,
SleepOrCtxDone: sleepOrCtxDoneForward, ReviewerScopeOpenRetries:
apprun.ReviewerScopeOpenRetries}` where
`drainSeamForward` closes over the root seam var (`app_run_gates.go:416`,
stays root-private, never exported), `apprunSubAgentToolNames` is a
root-side closure returning a fresh copy equal to the child's list, and
`sleepOrCtxDoneForward` closes over the root func `sleepOrCtxDone`
(`app_run_async_wait.go:27`, stays root). **The `App` wrapper
`(*App).reviewerPassBlocked` (`app_bridge.go:101-102`) supplies this
closure at every call**, so the pause-sleep behavior the scope-retry tests
exercise is the root function per call, not the child fallback. The
`SleepOrCtxDone == nil` fallback is nevertheless specified exactly: the
child's `gates.go` keeps a verbatim copy of the :27-33 body (timer +
`ctx.Done()` select, returning false on ctx done), used only when the field
is nil — no root path relies on it because the wrapper always passes the
closure. Because `RetryPause:
cliDBRetryPause` reads the root var **at wrapper-entry time** (it is a
`var`, `app_run_async.go:32`), the existing pause-shrink tests keep working
unchanged through the `App` wrapper (`app_bridge.go:101`
`(*App).reviewerPassBlocked` → builds a fresh `GateParams` per call →
`apprun.ReviewerPassBlocked(p, …)`): the per-call construction is exactly
what makes the test's `cliDBRetryPause` mutations (:77-79, :90-92)
observable, so the wrapper must never cache a `GateParams` value.
`reviewerPassScopeOpenRetries` is read by root test
`app_run_reviewer_scope_retry_test.go:96`; root keeps an untyped const
forwarder `const reviewerPassScopeOpenRetries =
apprun.ReviewerScopeOpenRetries` (M1) so the test line compiles unchanged;
alternative migration is rewriting :96 to `apprun.ReviewerScopeOpenRetries`
if the test moves. The scope-retry test file itself **stays root**: it
drives `(&App{}).reviewerPassBlocked` (root wrapper, :77) with a test-local
`scriptedScopeSource`, mutates the root var `cliDBRetryPause` (:90, :96
region, restore via `t.Cleanup`), and needs no child-package test.
`processHome` is deleted (§3.2 of
rev 6 semantics): callers use `p.Env.ProcessHome()`; nil-guard :275-277
inlines into `(*App).ProcessHome` (`app_accessors.go:173-175`).
`subAgentToolNames` is **never exported**: the child owns an unexported var
used by its own funcs; root's `app_run_setup.go:295` keeps a root-local
unexported copy whose declaration moves from `app_run_gates.go` at M1; drift
is guarded by `run_subagent_bypass_test.go`, not by a shim.

M1 direct-caller enumeration with signatures is §1.1 (all retargeted or
forwarded inside M1's compile). Test forwarders (grep-verified callers):
`shouldBypassSubAgentBan` (`run_subagent_bypass_test.go:84,106`),
`runAllowlistSpecFromConfig` (`run_allowlist_test.go` :39-219),
`shouldRunReviewerPass` (`run_reviewer_pass_gate_test.go:93`),
`fsToolsForScope` (`app_run_folder_scope_test.go` :52-84), `owns`
(`app_run_workspace_test.go:85,153`). `refuseForeign`: no direct test
caller (grep returned none) — no forwarder.

### 3.3 `RunRequest`/`RunOverrides` private-control API (C3→C4)

**C3 (root-internal; planned compile of source AND tests):**

```go
type RunLoopControls struct { // exactly the 12 private controls, ≤12 members
    OnSessionResolved func(string) error   // old onSessionResolved
    CaptureResult bool                     // old captureResult
    LoopTurn bool                          // old loopTurn
    DrainTurn bool                         // old drainTurn
    ReviewerTurn bool                      // old reviewerTurn
    NudgeTurn bool                         // old nudgeTurn
    ReportTurn bool                        // old reportTurn
    DeferReviewer bool                     // old deferReviewer
    ReviewerConfig bool                    // old reviewerConfig
    ReviewerReport string                  // old reviewerReport
    ReviewBasis *review.ReviewBasis        // old reviewBasis
    OnTurnSubmitted func()                 // old onTurnSubmitted
}
func (r RunRequest) LoopControls() RunLoopControls
func (r *RunRequest) SetLoopControls(c RunLoopControls)
func (r RunRequest) MutationFree() bool          // replaces mutationFree :294
func (o RunOverrides) RoleContract() *session.RoleContract        // old roleContract read
func (o *RunOverrides) SetRoleContract(c *session.RoleContract)   // old write (:280)
func (o *RunOverrides) PrepareRoleContract()     // clone + DisableSubAgents, :175-178 semantics
```

All 12 private request fields and `roleContract` are covered 1:1 by this
API; after C4 **no root code touches child-private members** (alias gives
exported surface only). C3 rewrites (grep-verified): `app_run.go` reads
(:104-105, :263, :363, :442, :447, :526-548, :574-591, :637-640) →
`LoopControls()`; literals `app_run_async.go:287-303`, `:358-386`,
`app_run_async_wait.go:430` → public-key literal + `SetLoopControls`;
`app_run_async.go:175-177` → `PrepareRoleContract()`; 
`app_run_setup.go:132,138,220-223,459` → `RoleContract()`/
`PrepareRoleContract()`; `app_run_reviewer_outcome.go:280,303` →
`SetRoleContract(nil)` + public literal + `SetLoopControls`;
**`resolveRunRole` roleContract privates (re-read this session,
`app_run.go:794,808`)**: `:794` `if overrides.roleContract != nil {`
+ `:796-798` `overrides.roleContract.Validate()` /
`.Name != overrides.RequestedRole` → `if rc :=
overrides.RoleContract(); rc != nil { rc.Validate() … }`; `:808`
`overrides.roleContract = contract.Clone()` →
`overrides.SetRoleContract(contract.Clone())`. Same rewrites apply when
the function itself moves to `apprun/execute_run.go` at C10a (the child
type's own private field would also work there, but the exported calls
are kept for one consistent style; no alias-private access anywhere).

**C4** moves the type cluster (:20-296 + methods + builders) to
`apprun/request.go`; root compiles via aliases + exported API.

**Builders** (in `apprun/request.go` at C4): `NewLoopTurnRequest
(LoopTurnSpec, LoopTurnHooks)`, `NewReportTurnRequest(ReportTurnSpec)`,
`NewReviewerTurnRequest(ReviewerTurnSpec)`, `NewNudgeTurnRequest
(NudgeTurnSpec)` — specs ≤12 members, old→new 1:1 with the literals at
`app_run_async.go:287-303`, `:358-366`, `:375-389`,
`app_run_async_wait.go:427-433`. The `:195-200` literal has only exported
keys and stays a root literal. Root `cliLoop` state stays in root; only the
request values are built child-side.

**E — root test dispositions (grep-verified; all stay root; edits in C4's
compile):** `app_run_timeout_boundaries_test.go:67` (`reviewerTurn:` →
`SetLoopControls`); `app_run_loop_round3_test.go:117-125`
(`captureResult:`/`drainTurn:`); `app_run_nudge_mutation_free_test.go:93`
(`nudgeTurn`/`mutationFree` → `SetLoopControls` + `MutationFree()`); 
`app_run_reviewer_pass_test.go:275,439,509`; 
`app_run_async_ended_retry_test.go:125-170,214` (controls; custom host
untouched); `app_run_custom_role_test.go:47-77` (`RoleContract()`).

### 3.4 `TerminalReconciliation` (C5) — child type, exact field mapping

`apprun.TerminalReconciliation` with **exported** fields, old→new:
`message`→`Message`, `toolCalls`→`ToolCalls`, `toolCallByID`→`ToolCallByID`,
`toolCallsNoID`→`ToolCallsNoID`, `combinedText`→`CombinedText` (:298-318).
Root alias `type terminalReconciliation = apprun.TerminalReconciliation`
gives root full field access (the fields were private, so exported child
fields are required — rev 4/5's "no private deps" framing was wrong).

**C5 same-step renames (complete list; re-read this session):**
`app_run_reviewer.go:486` (`reconciled.toolCallByID` →
`.ToolCallByID`), `:493` (`reconciled.toolCallsNoID` →
`.ToolCallsNoID`), `:601` (`reconciled.message` → `.Message`, payload
of the replayed `handleMessageEvent`), `:611-612`
(`reconciled.combinedText` → `.CombinedText`, twice), `:629`
(`reconciled.message.ID` → `.Message.ID`, the ownership check).
`finish` :579-580 is a whole-struct copy (`reconciled =
*s.cachedTerminal`) — no field rename; the `cachedTerminal`
*field* belongs to `executeRunLoop` (:145, nil-ed at
`app_run_setup.go:673-677`), no rename. Root `LoopHost` member 6
returns the alias — no signature text change. Tests: 
`app_run_reviewer_tool_inventory_test.go:93-95,:125-127` rename (file splits
at C7), `app_run_reviewer_cancel_gate_test.go:97` renames then moves at C7.

### 3.5 Other exported helpers and forwarders

`apprun` exports: `ExecuteRun`(:46)/`ExecuteRunNested`/`runExecute`
(unexported body), `ResolveRunRole`(:775), `RunRoleName`(:813),
`ShellQuoteRunRole`(:821), `RunTimeoutError`(:841), `ClassifyRunTimeout`
(:860), `RunTimeoutCommitted`(:897), `RunResumeRole`(:850),
`SetReviewerResumeSession`(moves from `app_run_async_fsm.go:324`),
`FindOrphanPartial`(`app_bridge.go:330`), `PrepareAdmittedRun`(:39),
`PrepareExecuteRun`(:127), `ReviewerTurnPrompt`(:92), `AttachReview`(:554),
`ReconcileTerminalMessage`(:332), `CollectSubAgentOutputs`(:796),
`SubAgentSummaryStats`(:849), `ReviewerCallOptions`(:764),
`BuildReviewerPassTurn`(:731), `ReviewResultSessionID`(:166). Root-private
forwarders by stage: M1 set (§3.2); C8: `reviewerCallOptions` (child at
C8; root test caller `app_run_loop_round5_test.go:94` — root forwarder in
that compile, or rewrite the test line to `apprun.ReviewerCallOptions`);
C9: `classifyRunTimeout`,
`runTimeoutCommitted`, `runResumeRole`, `runRoleName`, and
`setReviewerResumeSession` (excised from `app_run_async_fsm.go:324-332`
into the moved cluster as `apprun.SetReviewerResumeSession`; fsm's own
callers retarget in the same compile); C10a (port
forwarders, §2): `runReviewerPhaseForward`, `reviewerPassBlockedForward`,
`reviewResultSessionIDForward` in `app_bridge.go`; C10b:
`reviewResultSessionID` (covers `app_run_async.go:430,492`,
`app_run_async_fsm.go:634,666` — retargeted to
`apprun.ReviewResultSessionID`), `recordReviewFailure`,
`reviewFailureKeepsPrimary`, `apprun.ReviewerSessionMode`), C10a port forwarders (§2),
`parseReviewVerdict`
(`app_run_reviewer_verdict_test.go`,
`app_run_reviewer_verdict_formats_test.go`). Also C10b: `async.go:497`
(`reviewResultSessionID` attach call) and the `incompleteExitReason`
helper — helper's home file UNVERIFIED (grep at C10b is the detector).
Seams after C6.5: exported
apprun vars `MessageEventsClosedSeam`, `ExecuteRunBeforeTurnLaunchSeam`,
`ExecuteRunDoneCaseSeam` (from `app_run.go:30,35,39`); root test assigners
retarget at C6.5 (`app_run_cycle6_test.go`, `app_run_reviewer_pass_test.go`,
`app_run_timeout_committed_test.go:47-51`; `app_run_cycle7_test.go` moves at
C7). Root keeps `mergeReviewerWarnings`, `drainPendingAfterAttemptSeam`,
`cliLoop*` seams.

### 3.6 Root identity aliases (exact type identity; never a claim of private access)

P1: `RunEnv`, `SessionActivity`, `SessionActivityBatchResult`. C4: `RunMode`,
`RunRequest`, `RunOverrides`, **and the mode constants in `app_bridge.go`**:
`const RunModeTerse = apprun.RunModeTerse`, `RunModeStream`, `RunModeJSON`
— required because `sdk/sdk.go:195-197` pins `app.RunModeTerse/Stream/JSON`
and `internal/serve/cmd/run/run.go:357-362` uses `app.RunModeTerse/JSON/
Stream`; type alias alone would not carry the constants. C5:
`terminalReconciliation`, `drainCompletion` (P2b). C9:
`RunTimeoutError` (keeps `app.RunTimeoutError` for
`serve/cmd/cli/execute.go:78`). No interface alias (§2 D). Root wrappers
unchanged in signature: `App.ExecuteRun` :148, `RunNonInteractive` :156,
`RunNonInteractiveWithResult` :163, `App.prepareExecuteRun`
(`app_bridge.go:129`), `App.findOrphanPartial` (:320), gate wrappers
:70-127.

### 3.7 `ExecSetup` — exact child-owned field API (C8)

`runExecSetup` fields read verbatim (:61-86). Child type keeps the name
`runExecSetup` in `apprun/setup.go` with **exported fields** (alias = same
struct identity), old→new:

| old (private, :61-86) | new (exported) |
|---|---|
| `stdout`, `stderr` | `Stdout`, `Stderr io.Writer` |
| `credsRunner` | `CredsRunner credentialsRunner` (= review alias type) |
| `smartOverride`, `fastOverride` | `SmartOverride`, `FastOverride *agent.ModelOverride` |
| `modelOverrideRequested` | `ModelOverrideRequested bool` |
| `spinner`, `stopSpinner` | `Spinner *format.Spinner`, `StopSpinner func()` |
| `stderrTTY`, `progress` | `StderrTTY`, `Progress bool` |
| `runSpec` | `RunSpec permission.RunAllowlistSpec` |
| `folderScope`, `folderScopeSpec` | `FolderScope *permission.FolderScope`, `FolderScopeSpec *permission.FolderScopeSpec` |
| `failIfSessionBusy` | `FailIfSessionBusy bool` |
| `callOpts` | `CallOpts *agent.CallOptions` |
| `providerIntent` | `ProviderIntent sessionExecutionProviderIntent` (= appbatch alias) |
| `callBindingRelease` | `CallBindingRelease func()` |

Ownership/mutation order: every field written exactly once inside
`PrepareExecuteRun` (:62-66 comment). Root `executeRun` reads the fields and
mutates **`CallOpts.MaxAgentDepth`/`CallOpts.AgentDepthSet`** and reads
**`CallOpts.Requirement`** — pointer mutation/read through the exported
field, not a struct-field write, so the once-written invariant holds.
**Selector list caveat**: the fields above are read verbatim (:61-86); the
individual `app_run.go` selector occurrences (which field is read at which
line) are taken from the reviewer's list (callBindingRelease, stdout, stderr,
credsRunner, smartOverride, fastOverride, modelOverrideRequested, stopSpinner,
stderrTTY, progress, runSpec, folderScopeSpec, failIfSessionBusy, callOpts,
providerIntent, `callOpts.Requirement`) and are **UNVERIFIED per-line** —
C8's planned compile is the detector. `CallBindingRelease` keeps the
root-supplied closure semantics (:83-86; cancel contract :113-126 verbatim).
Root selector sites re-read: `app_run.go:77-78`
(`smartOverride := setup.smartOverride` / `fastOverride :=`) →
`.SmartOverride`/`.FastOverride` in C8's compile.
After C10 the fields may be demoted to unexported (optional cleanup).

### 3.8 Child-owned loop construction and phase API (introduced at C7)

Root `executeRun` builds `executeRunLoop` with a private-field literal
(`app_run.go:542-560`) and reads private phase state afterward
(`:639-641` `loop.canceledAfterCommit`, `loop.ctx.Err()`; `:650`
`loop.finalText` — re-read this session). Once the struct lives in
`apprun` (C7), root can no longer do either, so the same C7 commit —
inside `apprun/run_loop.go`, which is where the struct lands — defines:

```go
type RunConstruction struct { // 1:1 with the :542-560 literal fields
    Env; Host LoopHost; Sess coresession.Session; Ctx context.Context
    Mode RunMode; CaptureResult bool; Overrides *RunOverrides
    Stdout, Stderr io.Writer; StderrTTY, Progress bool
    StopSpinner func(); HookExitReason *string
    RetryPause time.Duration // from root cliDBRetryPause at build time
}
func NewRunLoop(c RunConstruction) *RunLoop        // child ctor
func (l *RunLoop) PhaseSnapshot() RunPhaseSnapshot // old private reads
func (l *RunLoop) CtxErr() error                   // old loop.ctx.Err()
type RunPhaseSnapshot struct { FinalText string; CanceledAfterCommit bool }
```

**Complete C7 exported phase/method API (old→new, grep census re-read this
session; every root caller retargeted in C7's compile):**

| old (root, `app_run.go`) | new (child, `apprun/run_loop.go`) | root callers retargeted at C7 |
|---|---|---|
| `loop.runTurnPhase(prompt, fn)` | `loop.RunTurnPhase(prompt, fn)` | :586, :593, :661 |
| `loop.resetForReviewerPass(ctx)` | `loop.ResetForReviewerPass(ctx)` (excised from setup :655-693 into `reviewer_methods.go`) | :582, :660 |
| `loop.flushTerseOutput()` | `loop.FlushTerseOutput()` | :587, :768 |
| `loop.canceledAfterCommit`, `loop.ctx.Err()` (:639) | `snap := loop.PhaseSnapshot()`; `!snap.CanceledAfterCommit && loop.CtxErr() == nil` | :639 |
| `loop.finalText` read | `loop.PhaseSnapshot().FinalText` | :650, **:728 (`reviewText := loop.finalText` — additional read, found this census)** |
| `loop.finalText = primaryFinalText` (write) | `loop.SetFinalText(primaryFinalText)` | :667, :681, :705, :734, :746, :760 |

**Snapshot freshness**: `PhaseSnapshot()` copies `finalText`/`canceledAfterCommit`
by value at call time; because `SetFinalText` writes at :667…:760 occur after
the :650 read and before the :728 read, root code **re-calls `PhaseSnapshot()`
after each `SetFinalText`** — the snapshot is never cached across a write.
`SetFinalText` is a plain field write on the child struct (child-private field,
exported setter), so values survive exactly as the old in-place writes did.

**`setup.CallOpts` handoff**: the reviewer pass builds its turn from the call
options — `buildReviewerPassTurn(env, ctx, setup.callOpts)` at :583 and :662.
At C7 `app_run_setup.go` is still root, so `setup.callOpts` compiles as-is;
at C8 the same two sites retarget to `setup.CallOpts` (§3.7) in C8's compile.
`CallOpts` is a `*agent.CallOptions` written once inside `PrepareExecuteRun`;
the pointer flows into `RunConstruction`/`buildReviewerPassTurn` unchanged, so
`MaxAgentDepth`/`AgentDepthSet` mutations and the `Requirement` read (§3.7)
are visible to every consumer through the same pointer — no snapshot copies
the call options.

(Exact `RunConstruction` member set is trimmed/extended 1:1 to the literal's
full field list at implementation; the per-line selector census above is
grep-verified this session; remaining per-line census between :542 and :560
is UNVERIFIED beyond the lines re-read — C7's planned compile is the
detector.) Root `executeRun` then uses the exported API above instead of
private fields/methods. Because
the struct cannot exist in two packages, this API **cannot be introduced
before C7**; it is defined in the C7 commit itself, with `app_run.go`
retargeted in the same compilable commit (an edit, not a move).

### 3.9 `DrainCompletion` — exact child field mapping and same-step rewrites (P2b)

Child `apprun/drain_identity.go` declares `type DrainCompletion struct` with
**exported** fields; old→new (type at `app_run_reviewer_outcome.go:655-667`,
re-read this session):

| old (private) | new (exported) |
|---|---|
| `result runq.DrainResult` | `Result runq.DrainResult` |
| `err error` | `Err error` |
| `recorder *agent.CallResultRecorder` | `Recorder *agent.CallResultRecorder` |
| `originalOwner *agent.CallResultRecorder` | `OriginalOwner *agent.CallResultRecorder` |
| `assistantIDs map[string]struct{}` | `AssistantIDs map[string]struct{}` |
| `terminalAssistantID string` | `TerminalAssistantID string` |

Root keeps `type drainCompletion = apprun.DrainCompletion` (identity alias) —
but a root alias grants **no** access to the child's (now exported-named)
fields under their old lowercase names, so the same-commit rewrites are:

- **Selector/literal rewrites in `app_run_reviewer.go`** (grep census):
  - literals at **:283** and **:370**: every key renamed
    `result:`→`Result:`, `err:`→`Err:`, `recorder:`→`Recorder:`,
    `originalOwner:`→`OriginalOwner:`, `assistantIDs:`→`AssistantIDs:`,
    `terminalAssistantID:`→`TerminalAssistantID:` (local variable *names*
    unchanged — only the composite-literal keys);
  - the `drainDone` channel decl :202 keeps the alias (no edit);
  - consumption sites (`.result`, `.err`, `.recorder`, `.originalOwner`,
    `.assistantIDs`, `.terminalAssistantID` selectors, incl. inside
    `adoptDrainIdentity`'s caller region and `finish`'s cached-terminal copy
    :579-580 which does **not** touch drain fields) renamed to the exported
    forms in the same commit.
- **`adoptDrainIdentity`** (outcome :716-754) takes `drainCompletion` today;
  at P2b its parameter type is rewritten to `apprun.DrainCompletion` and its
  body's field reads renamed — it stays root until C7's excision (§4.1), so
  this is an *edit* in `app_run_reviewer_outcome.go`.
- **`recordDrainAssistantIDs` moves child-side as exported
  `apprun.RecordDrainAssistantIDs`** (signature unchanged, still package-free
  plain/agent params). Root callers `app_run_reviewer.go:272` and **:359**
  retarget to `apprun.RecordDrainAssistantIDs(...)` in the same commit.
- **Root tests before C7** (`app_run_cycle7_test.go`, grep census):
  `recordDrainAssistantIDs` at **:498** and **:512** →
  `apprun.RecordDrainAssistantIDs(...)`; the `drainCompletion{…}` literals at
  :356, :364, :370, :382, :404, :410, :421, :485, :504, :515 rename their
  field keys to the exported names (same-package test, direct child-symbol
  use is legal). The whole file moves into `apprun` at C7 (§5), where these
  become the child's own spellings. **No root-private forwarding helper and
  no new root source file is added** — the retargets are pure edits, keeping
  the §5.1 ratchet intact.

## 4. Why the preparatory APIs are unavoidable (exact blockers)

1. **Receiver family**: `executeRunLoop` struct + methods spread over
   `app_run_reviewer.go` (:163-555), `app_run_gates.go` (:264, regrouped
   P2a), `app_run_setup.go` (:655), `app_run_reviewer_outcome.go` (:716).
   Go requires the whole method set in the struct's package, so at C7 the
   methods parked in setup/outcome are excised into
   `apprun/reviewer_methods.go` **in the same commit that moves the struct
   file** — one root file deleted (the move), two root files edited
   (excisions), app_run.go retargeted to `NewRunLoop` (§3.8). Every state
   in between never exists as a compiled commit.
2. **RunRequest private controls**: readers/writers in `app_run.go`,
   `app_run_async*.go`, `app_run_setup.go`, `app_run_reviewer_outcome.go`
   (§1.2). After C3/C4 only builders/methods touch them, so the *types* can
   move single-file — this is why C3 precedes everything.
3. **`executeRun` ↔ `runFreshReviewerPhase`**: mutual call (:576 region ↔
   :303) broken by the child-owned `ReviewerPort` (§2), so C10a (executeRun
   file) and C10b (reviewer outcome file) are two separate single-file
   moves, each compiling.
4. **Lowercase LoopHost**: root interface stays for `cliLoop`/test hosts;
   child interface introduced alongside (C6) so the loop struct can retype.
5. **TerminalReconciliation fields**: private → exported child fields (C5)
   before the interface and loop can reference them.

## 5. Staged sequence, counts

Counts: non-test Go files (root/apprun/review/appbatch/apprecovery). Each
stage moves at most **one** physical root file (deleted into `apprun`);
same-commit root changes are edits (retargets, excisions, forwarders) and
are named. Each stage ends at a PLANNED compile of source AND tests (its
listed test edits are part of it). ≈ figures are estimates from read block
bounds; C9's line total is arithmetic from read spans (:813-899 ≈87 + fsm
:324-332 ≈10) and is marked ≈ UNVERIFIED until the file is split. **All
compilability UNVERIFIED until run.** Note: P2b no longer creates a root
file (rev 7's 15-file transient violated the ratchet — §5.1); it moves the
package-free drain-identity cluster into `apprun` instead.

| Stage | Action | Root | apprun | review | appbatch | apprecovery |
|---|---|---|---|---|---|---|
| Baseline | — | 14 | 1 | 5 | 7 | 1 |
| C0 | split `apprun/review/evidence.go` (883>880) → `evidence.go`+`evidence_diff.go`; boundary UNVERIFIED | 14 | 1 | **6** | 7 | 1 |
| P1 | `RunEnv`+`SessionActivity`+`SessionActivityBatchResult` → `apprun/env.go`; 3 aliases | 14 | 2 | 6 | 7 | 1 |
| P2a | regroup in-root: `usageBySession` → `app_run_reviewer.go` (≈877); `retryTransientRead` → `app_run_async_wait.go` (≈835); inline `processHome` into `(*App).ProcessHome` | 14 | 2 | 6 | 7 | 1 |
| P2b | **no root growth**: `drainCompletion` type + `cloneAssistantIDSet` + `recordDrainAssistantIDs` (outcome :659-714, ≈56 — package-free, verified: plain/agent params only) → `apprun/drain_identity.go` with exported `DrainCompletion` fields and exported `RecordDrainAssistantIDs`; root alias + §3.9 field-key/selector renames and `recordDrainAssistantIDs` → `apprun.RecordDrainAssistantIDs` retargets (reviewer.go :272,:283,:359,:370; cycle7 test :356-:515 literals; :498,:512); `adoptDrainIdentity` param type edit (outcome :716); outcome → ≈792. No forwarding helper, no root file. Per-line field-access census UNVERIFIED beyond these (compile detector) | 14 | 3 | 6 | 7 | 1 |
| M1 | gates body → `apprun/gates.go` under `GateParams` incl. retry capability (§3.2); §1.1 callers retargeted; scope-retry test kept root (§3.2); `subAgentToolNames` decl → `app_run_setup.go` (~734); `app_run_gates.go` **deleted** | **13** | 4 | 6 | 7 | 1 |
| C3 | exported control API (§3.3) on still-root types; rewrites incl. `resolveRunRole` :794,808 | 13 | 4 | 6 | 7 | 1 |
| C4 | type cluster (:20-296 + methods + builders) → `apprun/request.go`; type + **const** aliases (§3.6); E rewrites same compile | 13 | 5 | 6 | 7 | 1 |
| C5 | remaining cluster (:298-551 ≈254) → appended to `apprun/request.go` (~1015 — over 880: instead land as `apprun/reconcile.go`); §3.4 renames; root source emptied and **deleted** | **12** | 6 | 6 | 7 | 1 |
| C6 | `apprun.LoopHost` + `turnRunFunc` + `defaultLoopHost` **appended to `apprun/request.go`** (761+85=846 ✓ — no new file, preserves the C10b budget) | 12 | 6 | 6 | 7 | 1 |
| C6.5 | seams (`app_run.go:30,35,39`) → exported apprun vars appended to `request.go`; root invoke sites + test assigners retarget (§3.5) | 12 | 6 | 6 | 7 | 1 |
| C7 | struct file **`app_run_reviewer.go` → `apprun/run_loop.go`** (~877; `host` retyped `apprun.LoopHost`; lowercase→exported renames §3.1; `NewRunLoop`+`PhaseSnapshot` §3.8 introduced here) + same-commit excisions: setup `resetForReviewerPass` :655-693 and outcome `adoptDrainIdentity` :716-754 → `apprun/reviewer_methods.go` (~140, inside the apprun 10-file budget); `app_run.go` :542-560/:639-650 retargeted. Test moves/excisions same compile: `app_run_cancel_json_round13_test.go` (:30), `app_run_cycle7_test.go`, `app_run_guard_stop_test.go` (:53), `app_run_reviewer_cancel_gate_test.go` (:94,97), `app_run_reviewer_tool_inventory_test.go` **split** (unit :88-139 moves; public :34-70 stays root), `r12_1_drain_cancel_authoritative_test.go` (:69,130) | **11** | 8 | 6 | 7 | 1 |
| C8 | **`app_run_setup.go` → `apprun/setup.go`** (~736 after C7 excision); `executeRun`'s `prepareExecuteRun` call (:60) retargets; §3.7 exported fields incl. `app_run.go:77-78`; test rewrites same compile: `app_run_model_effort_test.go:77` (`setup.smartOverride, setup.fastOverride` →
`.SmartOverride, .FastOverride`). **Correction (rev 9): the effort test is NOT
the only root test touching `runExecSetup` fields.** Grep census this session
adds these C8 rewrites to the exported fields of §3.7 (dispositions: all stay
root, edited in C8's compile):

- `app_run_ephemeral_disk_binding_test.go:134`
  `setup.callOpts.DiskBindingID` → `setup.CallOpts.DiskBindingID`; **:146**
  `setup.callBindingRelease()` → `setup.CallBindingRelease()` (the :95
  mention is a comment — no compile impact).
- `app_run_custom_role_test.go:27-32`: six `setup.callOpts.*` selectors
  (`ModelRole`, `DisableSubAgents`, `RoleContract.Name/.Model.Model/.Think/
  .ReasoningEffort`) → `setup.CallOpts.*`.
- `app_run_credential_role_admission_test.go:99-105`:
  `setup.credsRunner` (:99) → `setup.CredsRunner`; `setup.callOpts` ×4
  (:101,:102,:104,:105) → `setup.CallOpts`.

No other root-test selectors on `runExecSetup` were found by grep; the
compile is the detector for any stragglers. | **10** | 9 | 6 | 7 | 1 |
| C8→C8 commit | **root hits 10 ⇒ excess 0 ⇒ allowlist line `internal/app 4` must be deleted in THIS commit** (§5.1; hook-scope coordination with operator — this doc does not edit hooks) | 10 | 9 | 6 | 7 | 1 |
| C9 | timeout cluster (app_run.go :813-899 ≈87 + fsm `setReviewerResumeSession` :324-332 ≈10) → **`apprun/gates.go`** (455+100=555 ✓ — no new apprun file); root `app_run.go` ≈716; fsm callers retarget `apprun.ClassifyRunTimeout`/`RunTimeoutCommitted`/`SetReviewerResumeSession`; timeout tests stay root via exports | 10 | 9 | 6 | 7 | 1 |
| C10a | **`app_run.go` remainder (≈716) → `apprun/execute_run.go`** — **deleted**; `ReviewerPort` live (§2, 10 members incl. all executeRun reviewer deps): root impl (10 forwarders ≈80 lines) added to `app_bridge.go` (634→≈714, ≤880 ✓) in the same commit; `runFreshReviewerPhase` (still root) re-enters via `apprun.ExecuteRunNested`; `ErrRunQueued`/`ErrReviewerUnresponsive`/`turnRefusedByOwner` reached as `review.*` inside the child (§2); async.go:195 `executeRun(...)` → `apprun.ExecuteRun(env, ctx, req)` | **9** | 9 | 6 | 7 | 1 |
| C10b | **`app_run_reviewer_outcome.go` (≈792) → `apprun/reviewer_outcome.go`** — **deleted**; reviewer cluster now package-local to `runExecute`; C10b retargets §3.5 (async :430,442,492,497; fsm :634,666; verdict tests) | **8** | **10** | 6 | 7 | 1 |

apprun arithmetic (row-checked, **recomputed this session (rev 9)**: baseline
1 → P1 **2** → P2b **3** (drain_identity.go is a new child file on top of
P1's env.go — the row and this chain both show 3) → M1 **4** → C4 **5** → C5
**6** (`reconcile.go`) → 0 (C6 append, `loop_host` merged into
`request.go` 761+85=846 ✓) → 0 (C6.5 append) → +2 (C7: `run_loop.go` +
`reviewer_methods.go`) → +1 (C8) → 0 (C9 append to `gates.go` 555 ✓) → +1
(C10a) → +1 (C10b) = **exactly 10** ✓ (C10b row checked: apprun 10, cap met;
no further apprun file may be created after C10b). Final `apprun`: `env.go` ~60,
`gates.go` ~555, `request.go` ~846, `setup.go` ~736, `run_loop.go` ~877,
`reconcile.go` ~254, `reviewer_methods.go` ~140, `reviewer_outcome.go`
~792, `execute_run.go` ≈716, `run_on_finish.go` 23. Largest 877 ≤ 880
target; if implementation growth pushes `run_loop.go` or
`reviewer_outcome.go` past 880 (hard 900), the pre-agreed same-stage split
is `run_loop_finish.go` resp. `reviewer_outcome_text.go` — but apprun is
then at its 10 cap, so the split must re-merge `reconcile.go` into
`request.go` (846+254 — over 900 ✗) — instead re-merge `reviewer_methods.go`
(~140) into `setup.go` (736+140=876 ✓) to restore 10.

Root arithmetic (row-checked): 14; P2b 0; M1 −1=13; C3/C4 0; C5 −1=12;
C6/C6.5 0; C7 −1=11; C8 −1=10; C9 0; C10a −1=9; C10b −1=**8**. Root final
**8**: `app.go`, `app_accessors.go`, `app_bridge.go`,
`app_finalization_wiring.go`, `app_lifecycle.go`, `app_run_async.go`,
`app_run_async_fsm.go`, `app_run_async_wait.go`. Root never exceeds 14 and
never exceeds 10 after C8.

### 5.1 Ratchet (`.githooks/check_dir_entries.sh:175-194`, re-read)

`.githooks/dir_entries_allowlist.txt:23` records `internal/app 4` — the
ratchet allows `internal/app` an excess of **4** over the 10-file limit,
i.e. up to **14** root files. Consequences, now enforced by the table:

- **No stage may grow root above 14.** Rev 7's P2b (root 15, excess 5)
  was a ratchet violation and has been removed; no stage now creates a
  new root file (C8.5 was deleted for the same reason — it grew root
  10→11 *after* the allowlist line would have been removed, which the hook
  rejects as excess growth).
- Excess path per commit: 4 (baseline..P2b) → 3 (M1) → 3 (C3/C4) → 2 (C5)
  → 2 (C6/C6.5) → 1 (C7) → **0 (C8)** → 0 onward. Excess only falls.
- When root reaches 10 (C8), the hook's RATCHET-CLEANUP branch demands the
  `internal/app 4` line be removed from the allowlist **in that same
  commit**. **Rev 9: this is one explicit coordinated commit operation** —
  the CODE lane commit contains both the `app_run_setup.go` deletion (root
  11→10) and the single-line `.githooks/dir_entries_allowlist.txt` edit
  (`internal/app 4` line removed); they land atomically so no commit ever
  shows root at 10 with the line still present (cleanup violation) and no
  commit shows a root-file deletion without the line removal. The hook edit
  itself is CODE-lane scope, not this DESIGN edit (this doc does not touch
  hooks); no stage may land with root at 10 while the
  line remains, and no later stage may push root back
  above 10 (no re-growth possible). No step grows root to 15.

## 6. Verification (planned; no production instrumentation)

Per-stage planned checks — **every staging commit runs all four checks**:
(1) `go build ./internal/app/...` plus the pinned-importer build matrix
`go build ./sdk/... ./internal/serve/cmd/cli/... ./internal/serve/cmd/run/...
./internal/serve/cmd/sessions/... ./internal/serve/cmd/admin/...` (the §0
external pins); a full `go build ./...`/`go test ./...` sweep is run once at
C10b, not per stage (per-stage scope keeps the compile detector local; the
per-stage importer matrix covers every recorded external pin). (2)
`go vet` on the same per-stage package set. (3) guard suites (§6 table) on
linux/amd64, darwin/arm64, windows/amd64. Test compile is part of each
stage's planned compile (edits listed §3.2, §3.3-E, §3.4, §3.7, §3.9, C6.5,
C7, C9). (4) **`.githooks/check_dir_entries.sh` at every stage**, with the
exact expected `internal/app` excess: 4 (baseline..P2b) → 3 (M1..C4) → 2
(C5..C6.5) → 1 (C7) → 0 (C8 onward, allowlist line removed in the C8
commit, §5.1) — a run reporting any other excess fails the stage. **Nothing
compiled or run; all planned, UNVERIFIED — no Go command, test, or hook was
executed in this design pass.**

**Production revert check**: exclusively via public-path tests — the
refusal revert-check is `app_run_workspace_test.go:88-106`
(`TestResolveSession_ForeignSessionIsRefusedBeforeAnyWrite`, asserting
`runq.ErrForeignWorkspace` through the public entry), per the §6 guard
table; no debug logging, no startup asserts, no live-state shims.

`git grep` evidence recorded per stage: after P1 `git grep -n 'type RunEnv'`
→ child + alias; after M1 `git grep -n 'func resolveSession'` →
`apprun/gates.go` + forwarder/wrapper, `git grep -n 'subAgentToolNames'` →
child copy + `app_run_setup.go` copy; after C4 `git grep -n 'roleContract'
-- 'internal/app/*.go'` → only `apprun/request.go` + getters; after C5
`git grep -n 'terminalReconciliation{'` → child + renamed tests; after C7
`git grep -n 'executeRunLoop{'` → only package-`apprun` tests; after C10
`git grep -n 'captureResult\|loopTurn' -- 'internal/app/*.go'` → only
`apprun`.

Guards — all test-only via public `App.ExecuteRun`/`RunNonInteractive`; no
debug logging, no startup asserts, no live-state shims (comment-level reads;
dispositions reflect moves):

| Guard | Pins | Reverted behavior that fails it | Disposition |
|---|---|---|---|
| `app_run_timeout_test.go` (:19) | timeout ownership via public entry | reviewer inherits primary deadline | stays root (C9 forwarders) |
| `app_run_timeout_boundaries_test.go` | deadline boundaries | boundary shift | stays root; :67 C4 rewrite |
| `app_run_timeout_committed_test.go` (:47-51; :90,102-108) | done-case seam; committed classification | seam ignored; wrong verdict | stays root; seam retarget C6.5; forwarders C9 |
| `app_run_reviewer_tool_inventory_test.go` (:34-70 public; :88-139 unit) | F8 inventory; merge/fold dedup | reset zeroes tool_calls; dup counting | **split at C7** |
| `app_run_loop_round3_test.go` (:109,117-125,134-160) | drain/reviewer controls | review inside a Drain | stays root; C4 rewrites |
| `app_run_cycle7_test.go` (:326-329,:347-522) | reconciliation + drain identity | stale terminal IDs | **moves C7** |
| `app_run_reviewer_verdict_formats_test.go` (:19-23) | verdict regex RU/EN/`\r\n` | strict regex fails RU rows | stays root (C10 forwarder) |
| `run_subagent_bypass_test.go` (:84,106,162) | ban/bypass/allowlist + copy drift | divergent name copies | stays root (M1 forwarders) |
| `app_run_workspace_test.go` (:88-106, re-read this session: `TestResolveSession_ForeignSessionIsRefusedBeforeAnyWrite` — asserts `runq.ErrForeignWorkspace`, names the owning root/branch, and reverts the refusal) | WS-1 foreign-workspace refusal | foreign session returned | stays root (`resolveSession`/`owns` forwarders, M1); **this test, not `resolve_session_test.go` (:382-400, which only covers new/existing-ID success), is the refusal revert-check** |
| `app_run_workspace_test.go` (:85,153) | `Owns`/`Env.ProcessHome()` | flipped ownership | stays root (`owns` forwarder) |
| `app_run_async_ended_retry_test.go` (:122-177,214) | report-recovery host override dispatch | override ignored | stays root; root lowercase `LoopHost` unchanged |
| `app_run_reviewer_scope_retry_test.go` (:77,:90,:96, re-read) | reviewer-pass scope retry budget: no-retry-when-answered, pause shrink via `cliDBRetryPause`, bounded retries via `reviewerPassScopeOpenRetries` | first read error silently skips review; unbounded retries | stays root; wrapper builds `GateParams{RetryPause: cliDBRetryPause, …}` per call (M1); const forwarder §3.2 |
| `app_run_model_effort_test.go` (:77, re-read) | effort rides `smartOverride`/`fastOverride` | effort dropped | stays root; C8 rewrite `.SmartOverride`/`.FastOverride` |

## 7. Risks

1. **Each physical move is one root file per commit** (M1, C5, C7, C8,
   C10a, C10b); same-commit root changes are named edits (retargets,
   excisions, forwarders). The closures that once forced multi-file
   cutovers are resolved by the §3.8 construction/phase API (C7) and the
   §2 `ReviewerPort` (C10a/b); compile acceptance of every stage is
   UNVERIFIED until the planned compilers run.
2. **Ratchet**: §5.1 — no root growth past 14 (rev 7's 15-file P2b and
   post-C8-growth C8.5 removed); allowlist line removal coordinated with
   the operator at C8 (hook-scope, not this doc's scope).
3. **`run_loop.go`/`reviewer_outcome.go` near the 880 target** — pre-agreed
   same-stage splits with the count restoration named (§5).
4. **C0 boundary UNVERIFIED**; review compliance conditional on C0.
5. **Forwarder policy**: each root forwarder lists its test dependents;
   removal = moving those tests (C11 cleanup).
6. **Exported surface widening** (C3 controls, §3.7 fields, C6.5 seams) is
   deliberate so root never needs private access; demotion after writers
   move is optional cleanup, not claimed.
7. External pins preserved via aliases (§0); serve/SDK unaffected by any
   stage.

## 8. Session verification record

- Read this session (rev 8 additions): `app_run_gates.go` :156-211
  (`reviewerPassScopeOpenRetries` :161, `reviewerPassBlocked` :175-211,
  `cliDBRetryPause`/`sleepOrCtxDone` uses :202, :254),
  `app_run_async.go:28-33` (`cliDBRetryPause` var),
  `app_run_async_wait.go:26-32` (`sleepOrCtxDone`),
  `app_run_reviewer_scope_retry_test.go:60-105`, `app_run.go:775-812`
  (`resolveRunRole` roleContract :794-808), `app_run.go:530-560/:630-655`
  (loop literal :542-560, private reads :639-650),
  `app_run_reviewer.go:595-635` (`reconciled.message` :601,
  `.combinedText` :611-612, `.message.ID` :629) and :486/:493,
  `app_run_reviewer_outcome.go:655-754` (drain-identity cluster, package
  free), `app_run_model_effort_test.go:71-77`, `sdk/sdk.go:190-198`,
  `internal/serve/cmd/run/run.go:350-366`,
  `.githooks/dir_entries_allowlist.txt` (`internal/app 4`),
  `.githooks/check_dir_entries.sh:170-200` (ratchet branches),
  `app_run_workspace_test.go:85-110` (foreign-workspace refusal test),
  `app_run_async.go:420-500` (C10 root references:
  `runTimeoutCommitted` :428, `reviewResultSessionID` :430/:442/:492/:497,
  `reviewerSessionMode`, `recordReviewFailure`,
  `reviewFailureKeepsPrimary`), `app_run_loop_round5_test.go:94`
  (`reviewerCallOptions`).
- Read in earlier revisions (still current): `runExecSetup` fields :61-86 verbatim, `app_run.go` gates-call lines
  :89,:117,:540,:631-643, `app_run_async.go` :150-200/:285-305/:355-392/
  :420-500, fsm :320-345/:590-670, wait :25-50/:425-435/:500-580,
  `app_bridge.go` :55-135/:320-360/:440-634, `app_accessors.go` :90-175
  (`ProcessHome` :173), tests in §6 plus 
  `r12_1_drain_cancel_authoritative_test.go`, 
  `app_run_async_ended_retry_test.go`; `refuseForeign` test grep returned
  no direct callers.
- Per-line `app_run.go` selectors for `runExecSetup` fields are from the
  reviewer's list and are UNVERIFIED per-line (§3.7); C9's ≈100-line total
  is arithmetic from read spans, marked ≈ UNVERIFIED; C0 split boundary
  UNVERIFIED.
- Changes vs rev 7 (rev 8): `GateParams` gained the retry capability
  (`RetryPause`, `SleepOrCtxDone`, `ReviewerScopeOpenRetries`) so the child
  never reads root globals, with the scope-retry test migration named
  (§3.2); `resolveRunRole` roleContract privates (:794,808) routed through
  the C3 API (§3.3); C4 added the `RunMode*` const aliases for the sdk/run
  pins (§3.6); C5's rename list corrected from a re-read of
  `app_run_reviewer.go` (:486,493,601,611-612,629; `cachedTerminal` is the
  loop field, no rename) (§3.4); C8 gained the effort-test rewrite
  (:77, only selector found) and `app_run.go:77-78` (§3.7); C10 root
  references enumerated (`runTimeoutCommitted` :428, `reviewResultSessionID`
  :430/:442/:492/:497, `reviewerSessionMode`/`recordReviewFailure`/
  `reviewFailureKeepsPrimary`, `reviewerCallOptions` at C8) (§3.5); C7
  preceded by the child-owned `NewRunLoop`/`PhaseSnapshot` API (§3.8) and
  the C7/C10 cutovers replaced by single-file moves over the §2
  `ReviewerPort`; P2b redefined with no root growth and C8.5 deleted
  (§5, §5.1 ratchet analysis incl. same-commit allowlist-line removal at
  C8); refusal revert-check corrected to
  `app_run_workspace_test.go:88-106` (§6).
- Changes vs rev 6: RunCore component design delivered (§2: ownership of
  request types/setup/loop family/reviewer logic; all receiver-family
  members named into one component); `GateParams` given real signatures and
  root construction sites, `subAgentToolNames` kept non-exported with the
  root-local copy named (§3.2); dual-interface and host-flow spelled with
  signatures (§2, §3.1); "not designed here" replaced by the chosen
  component target (§0.1); stale "S1" phrasing removed (grep-confirmed
  absent); root end 8 consistent everywhere. Superseded rev-7 statements
  (co-location cycle resolution, "C7/C10 explicitly not single-file") are
  replaced by rev 8 above.
- No Go commands, builds, tests, or git writes were used.

### 8.1 M1 execution record (2026-12-01, this session)

- M1 landed per §3.2: gate bodies moved verbatim into
  `internal/app/apprun/gates.go` (511 lines < 880) behind `GateParams`
  (`Env RunEnv`, `AfterDrainAttempt`, `SubAgentToolNames`,
  `RetryPause`, `SleepOrCtxDone`, `ReviewerScopeOpenRetries`);
  `app_run_gates.go` deleted — root non-test Go files now **13**.
- Root-side half lives in `app_run_setup.go` (830 lines < 880): the
  root-local `subAgentToolNames` copy (declaration moved from gates),
  the fresh-copy closure `apprunSubAgentToolNames`, the per-entry
  `runGateParams(env)` builder (reads `cliDBRetryPause` and the root
  seam at call time; never cached), root seam var
  `drainPendingAfterAttemptSeam` (kept root-private, tests assign it),
  const forwarder `reviewerPassScopeOpenRetries =
  apprun.ReviewerScopeOpenRetries`, and the grep-verified test
  forwarders (`shouldBypassSubAgentBan`, `shouldRunReviewerPass`,
  `runAllowlistSpecFromConfig`, `fsToolsForScope`). `refuseForeign`
  and `owns` have no callers left in root (grep-verified) — no
  forwarders.
- Production retargets (fresh `GateParams` per call): `app_run.go`
  :89/:117/:540/:640/:643; `app_run_async.go` :215/:245;
  `app_run_async_fsm.go` :624; `app_run_async_wait.go` :66;
  `app_bridge.go` `App` wrappers (+ new `(*App).gateParams()` —
  wrappers construct params freshly each call, so the pause-shrink
  tests' `cliDBRetryPause` mutations stay observable) and `loopHost`
  drain/wait/captureReviewBasis methods. No test edits were needed.
- Design corrections forced by compiler/grep (recorded):
  1. §3.2 wrote `Env` as "embedded apprun.Env"; the child type is
     `apprun.RunEnv`, so `GateParams` carries a named field
     `Env RunEnv` (same member name, same semantics).
  2. The child's `resolveSession` used the root var
     `isSessionsIDConstraintError` (assigned in `app_bridge.go:625`);
     the child may not read root vars, so `apprun/gates.go` calls
     `review.IsSessionsIDConstraintError` directly — the same
     function value the root var aliases.
  3. §1.1 listed `owns` test callers at
     `app_run_workspace_test.go:85,153`; grep this session shows both
     are comments/revert-check prose, no call sites — no `owns`
     forwarder (§1.1 forwarder list corrected to four).
- Verification run this session (no tests, per scope): gofumpt +
  goimports on changed files; `go build ./internal/app/...` native;
  `go vet` on `internal/app/apprun`, `internal/app`, and all 36
  non-testdata packages importing `internal/app`/`internal/app/apprun`
  (git grep -l, forward slashes); linux/amd64 + darwin/arm64 +
  windows/amd64 build and vet of `./internal/app/...` one command at a
  time — all green.
- Guard scripts (with the M1 move reflected in a temp
  `GIT_INDEX_FILE` preview index, since this lane may not run
  `git add`): `check_dir_entries.sh` PASS (3 code dir(s)
  allowlisted, total excess 49 — unchanged rows) and
  `check_dir_files.sh` PASS (20 allowlisted rows over 21, max 21).
  On the real index the guards report
  "cannot read tracked file internal/app/app_run_gates.go" until the
  orchestrator stages the move; exact remediation command:
  `git add -A internal/app`.
