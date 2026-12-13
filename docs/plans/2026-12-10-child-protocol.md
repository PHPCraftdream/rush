# Child park/resume protocol: Q1–Q3 analysis (2026-12-10)

Scope: analysis of Q1 (park physical completion / Y), Q2 (C ordering + cursor persistence), Q3 (CHILD vs ADOPT continuation). Read-only; cites relative paths. Draft `docs/plans/2026-12-10-child-edit-plan.md` was not used.

**Opening report (≤8 lines):** SETTLED vs BLOCKED. Q1 protocol SETTLED (park path: leaf outcome → Runner-supplied callback report → CHILD joins the actual child `Turn.Exit`/driver cleanup with zero pins — NOT the Runner Start-return facts, which (`a.startReturned && a.physicalReturn`) were established earlier when `Executor.Start` returned → Y via the exported entry); CHILD integration BLOCKED on: (a) absent `watch` suspend/park branch (only ordinary settlement at `batch_exec_agent.go:339-353`), and (b) childr0's exported `(*Runner).DeliverParkEvent` not present — only private `parkEvent` (`runner.go:490-505`) observed. Q2 ordering SETTLED; implementation BLOCKED on: missing cursor persistence (no cursor column in migrations), the fused history+receipt+cursor single transaction (current `Consume` validates/receipts only, `store.go:571-667`), and stable retry identity (UNVERIFIED requirement). Q3 CHILD/ADOPT boundary SETTLED; host-loss/new-process behavior DEFERRED to ADOPT (#293, joint plan). No implementation work is done; no code changed.

## Q1 — Park physical completion and the Y barrier

### OBSERVED
- `internal/session/jobbatch/runner.go:508-563` — `parkBarrier`: Y requires a tracked attempt, `a.startReturned && a.physicalReturn` (owner-loop Start-return JOIN); nil-handle branch needs `physicalReport && physicalReturn`; non-nil handle needs `physicalReport && handle.terminated && pins==0`. Nil attempt refused. Without report/JOIN/pins evidence the barrier refuses — this refusal behavior is directly observed.
- `internal/session/jobbatch/runner_dispatch.go:145-180` — `Executor.Start` receives the `report` callback; completions enqueue as `runnerCompletion`.
- `internal/session/jobbatch/runner_dispatch.go:286-315` — `runnerCompletion` sets `physicalReport`; when `engine.parkAnswerSuperseded` or `parkTokenStale` holds (297-310), the result is DROPPED (`resultReady=false`) and the handle terminated — never applied as `EventSettled`.
- `internal/session/jobbatch/engine_park.go:534-573` — fences: `parkQuestionLive`, `parkAnswerSuperseded` (W/A, charged-R pre-return containment, charged disposition ⇒ drop+terminate), `parkDispositionCharged`.
- `internal/session/jobbatch/runner_helpers_test.go:279-295` — `parkRetireDriverAndAck` calls `parked.report(Result{State: StateCompleted})` — the report reaches the SAME callback Runner's `Executor.Start` supplied — then asserts the handle terminated. This concrete value is the observed precedent.
- `internal/session/jobbatch/runner_commit_barriers_test.go:467-479,512-518` — real stale completion drives retirement, then Y passes; 556-590: pin fence refuses Y while the containment stop holds its pin; then one Y is accepted and a duplicate Y is refused with `ErrTerminal` (the successful containment Y settles terminal) — this test does NOT demonstrate idempotent exact replay.
- `internal/session/jobbatch/runner.go:490-505` — only the PRIVATE same-owner dispatcher `parkEvent` exists today.
- `internal/agent/batch_exec_agent.go:131-238` — family `Start` creates the child Execution and hands `report` into `watch` at line 237.
- `internal/agent/batch_exec_agent.go:339-353` — current `watch`: `WaitForClosure` → `pscRefreshedTurnResult` → `ScopeResult` → `finish/report` (348-353). These are ORDINARY final settlement; there is NO park branch today.

### DECISION (protocol; implementation UNVERIFIED)
The proposed park-specific watcher branch (UNVERIFIED — unimplemented; only the ordinary settlement branch at `batch_exec_agent.go:339-353` exists, which waits `WaitForClosure`, then calls `pscRefreshedTurnResult`, `ScopeResult`, `finish/report`) RECEIVES the leaf's returned park outcome and directly calls the supplied physical report callback — the callback Runner's `Executor.Start` passed in (`batch_exec_agent.go:237`), NOT one supplied by the leaf itself — with exactly `report(jobbatch.Result{State: jobbatch.StateCompleted})`, bypassing the ordinary settlement path entirely. The payload value is grounded by the observed `parkRetireDriverAndAck` test helper (`runner_helpers_test.go:279-295`); only the branch is UNVERIFIED. Why the ordinary path must NOT run: `pscRefreshedTurnResult`/`ScopeResult`/`finish` compute a ROOT/child final settlement, which would settle or overwrite the parked attempt; the W/A superseded fences drop such results anyway (`runner_dispatch.go:297-310`), so the park branch must not produce one. Temporal facts: Runner's separate Start-returned facts (`a.startReturned && a.physicalReturn`) are already established earlier, when `Executor.Start` returns the Execution; they are NOT the child `Turn.Exit` join. Exact sequence: leaf returns park outcome → watcher receives it and calls `report(jobbatch.Result{State: jobbatch.StateCompleted})` → CHILD joins actual `Turn.Exit`/driver cleanup and confirms the zero-pin condition → Y event through `(*Runner).DeliverParkEvent` (added by lane childr0; UNVERIFIED — only private `parkEvent` at `runner.go:490-505` observed). Before delivering Y, the Runner owner loop must have PROCESSED the report and the handle termination/pins must satisfy `parkBarrier` (`runner.go:508-563`).

### Sequence (Runner's separate Start-returned facts `a.startReturned && a.physicalReturn` were established earlier when `Executor.Start` returned; they are not the Turn.Exit join)
1. Leaf driver hits the ask boundary and RETURNS its park outcome; the watcher's park branch receives it (branch UNVERIFIED/unimplemented).
2. Watcher calls `report(jobbatch.Result{State: jobbatch.StateCompleted})` — the Runner-supplied callback (value grounded by `runner_helpers_test.go:279-295`); Runner owner loop records `physicalReport`; W/A stale fences drop the result value but keep the termination fact (handle terminated).
3. CHILD joins the actual `Turn.Exit`/driver cleanup; containment stop releases pins ⇒ terminated + zero pins confirmed.
4. Caller invokes exported park entry with Y ⇒ `parkBarrier` verifies the owner loop processed the report plus handle termination/pins (Start-returned facts already established) ⇒ engine applies Y, releases the unit.

### Crash recovery (per cut) — strategies where implementation is absent are UNVERIFIED
- Crash before step 1: no `physicalReport`; the barrier refuses Y (observed refusal behavior) — recovery strategy UNVERIFIED (no implementation).
- Crash between report and join: report recorded, pins unresolved; barrier refuses until join/pins evidence exists. Recovery strategy UNVERIFIED.
- Report enqueued but NOT yet processed by the owner loop when Y is attempted: `report` only enqueues — it is NOT a synchronous owner-loop acknowledgement (`runner_dispatch.go:145-155`, `runner.go:192-211`) — so `parkBarrier` refuses (no `physicalReport` yet); Y may be submitted again only AFTER the owner loop records `physicalReport` and the required state is true. This same-process retry strategy is a protocol requirement; implementation UNVERIFIED.
- Crash after join, before Y, two cases: (a) Y NOT yet applied and the same Runner is alive ⇒ submit Y (first application, not a replay); (b) Y WAS applied but the caller's response was ambiguous ⇒ replaying Y on the SAME Runner is a true no-op — OBSERVED CODE guarantee `engine_park.go:163-188` (`parkNoOp`: exact redelivery accepted as no-op, never re-applied); the `runner_commit_barriers_test.go` duplicate refusal is terminal rejection, not this path. If the process was lost ⇒ only ADOPT; not CHILD scope.

### Later batches
- Park branch in `watch`, private suspend outcome, exported park entry: UNVERIFIED until CHILD implements them.
- Host-loss recovery supplying Y: ADOPT.

## Q2 — C ordering, charge, and the missing history cursor

### OBSERVED
- `internal/session/jobbatch/engine_park.go:100-127` — C is an ADMISSION CANDIDATE (`parkResumeCandidate`); never charges or dispatches; competes in the ordinary admit loop.
- `internal/session/jobbatch/engine_park.go:274-327` — C validates as request/pending; `parkResumeCommit` applies `park.InputConsume`/`park.Reacquire` (re-arm under NEW token, charged, quiescence cleared) and appends the R phase delta on the SAME transition as the Start command.
- `internal/session/jobbatch/engine.go:702-742` — ordinary `admit`: increments token and attempt, charges active/group, appends `CommandStartLeaf`; `parkResumeCommit` rides this transition.
- `internal/session/jobbatch/park/park.go:112-192` — `Reacquire` requires `!Charged && Quiesced && token>0`; `Transition` L-table invariants.
- `docs/plans/2026-12-07-batch-resume-design.md:44-45,81-84` — L5/L6: capacity refusal keeps A, no attempt increment; §2 step 3 (C): ONE transaction inserts the exact tool-role result into child history, sets `consumed_message_id`, advances the checkpoint, marks R; publish/wake only after that commit.
- `internal/store/db/migrater/migrations/20261209000001_batch_park_images.sql:12-16,31-55` — NO cursor column: "adoption restores strictly after cursor 0 until the cursor lane lands its own additive migration".
- `internal/store/db/migrater/migrations/20261208000002_batch_resume.sql:80-108,126-144` — `batch_questions.call_position` and `batch_answers.consumed_message_id/consumed_revision` exist; no durable step/history cursor.
- `internal/session/batch/resume/store.go:571-667` — `Consume` VALIDATES an already-existing child history message (session, tool role, exact answer bytes for the tool call), then in one tx appends the `answer_consumed` work event, CAS-sets the receipt (`consumed_message_id IS NULL`), advances phase. It does NOT insert the child-history result; not fused with Runner C.

### DECISION
Missing item: a monotone continuation/history cursor. Smallest additive persistence: additive cursor rows in the resume store keyed by attempt + step (the `batch_resume_steps` proposal at `docs/plans/2026-12-07-batch-resume-design.md:71-84` already carries a history cursor) — a LATER batch, not this migration; respects the no-historical-rewrite rule. Existing `call_position` + committed result do NOT suffice as a complete cursor (equal-position steps and nested asks are not distinguished; UNVERIFIED whether any scheme could). The one-transaction child-history insert + receipt + cursor is a PROTOCOL REQUIREMENT, not current behavior. Stable, deterministic receipt/message identity across retries is an UNVERIFIED REQUIREMENT — today the consumed message ID exists only after a real write; the retry-exact-write rule cannot be honored without it.

### Ordered protocol (explicit; the ENGINE R transition and the CHILD-HISTORY C transaction are DISTINCT)
1. Engine C request accepted (the Engine event/input `park.InputConsume`, not the resume store write): A stays A; no attempt increment; answer bytes immutable.
2. Ordinary capacity award: `admit` increments token/attempt, charges active/group; `parkResumeCommit` writes the R delta + Start command in the SAME commit (engine R transition). At no capacity: A retained, no charge, no dispatch. Order evidence: the capacity charge/R transition is COMMITTED first; the committer dequeues the publication on a successful commit result and then calls `publish(result.item)` (`internal/session/jobbatch/runner.go:251-261`), and `publish` dispatches `CommandStartLeaf` via `r.dispatchStart` only after publication/commit (`internal/session/jobbatch/runner_commit.go:327-383`, dispatch loop at 378-382) — so the charge/commit precedes the Start dispatch, which precedes the history tx.
3. Child-history C transaction (ONE tx): insert the exact tool-role result into child history, set `consumed_message_id`/`consumed_revision`, advance the additive cursor past the ask, commit.
4. First provider call of the resumed step — strictly AFTER step 3's commit. NO provider invocation may precede step 3.

### Crash recovery at every transition
- Before C request: nothing done; A stands; safe, no action needed (observed invariants).
- C request accepted, capacity NOT awarded: A retained, no charge, no attempt increment (observed `engine_park.go:274-327`); later admit retries fairly — on the SAME live Runner only; a NEW process requires ADOPT, not this retry.
- After R/Start commit, BEFORE child tx: R-CHARGED, NO CONSUMED RECEIPT ⇒ retry EXACTLY the same result/receipt/cursor write idempotently BEFORE any provider call (mandated; CAS on `consumed_message_id IS NULL` per `store.go:571-667` is the observed CAS pattern). Exact-retry requires stable deterministic receipt identity — UNVERIFIED requirement.
- Child tx ROLLBACK (mid-transaction failure): nothing committed; identical to the previous cut ⇒ same idempotent retry, no provider call.
- Child tx COMMITTED, before provider: consumed receipt exists; if the Engine C event is absent ⇒ replay the Engine event idempotently (mandated; park deltas verified no-op on exact replay per the `batch_park_images` header convention — replay support UNVERIFIED at the Runner seam). Reachability: in-process unreachable because commit precedes publication; defensive under any writer cut.
- After first provider INTENT/call: external effects are UNVERIFIED; unknown-effect handling belongs to later F/ADOPT batches (design §4 cut table). No assertion made here.

### Later batches
- Additive cursor table/rows — later migration lane.
- Fusing `Consume` with the Runner C path and deterministic receipt identity — CHILD lane (UNVERIFIED).

## Q3 — CHILD (same-process) vs ADOPT (host restart)

### OBSERVED
- `internal/session/jobbatch/runner.go:127-161` — Runner constructor creates `NewEngine` (empty) and fresh attempt maps: a new Runner has NO park state.
- `internal/session/jobbatch/engine.go:38-50` — `NewEngine` returns empty maps; no recovery import.
- `internal/session/batch/sessionbatch/batch_reaction.go:727-795` — current recovery: deletes unannounced roots; interrupts announced live roots; no park-aware restoration.
- `internal/agent/batch_exec_agent.go:131-238` — current generic `Start` reconstructs the request from the payload and starts a NEW execution; NO continuation/resume branch observed in this file.
- `internal/agent/runtime/bground/subagentrun.go:280-305` — the reopen seam: `RunSubAgent` with `SubAgentParams.ResumeSessionID` fetches the existing child session, validates it is a child of the caller, and resumes it; the fresh-session branch is 307-322.
- `internal/agent/agent_tool.go:36-107` — model-facing request set: `ResumeSessionID` field with answer-the-paused-sub-agent semantics.

### DECISION
CHILD (#365 per operator) is strictly same-process: the ANSWER arrives while the Runner/Engine and the child execution runtime are ALIVE. The planned adapter dispatch branch — set `ResumeSessionID` to the parked child session (re-open the existing child under the same live runtime) and restore the step cursor (Q2) instead of starting fresh — does NOT yet exist in `batch_exec_agent.go`; it is UNVERIFIED/planned. Its actual future seam is `SubAgentParams.ResumeSessionID` in `internal/agent/runtime/bground/subagentrun.go:280-305` (resume-existing versus create-new at 307-322). The suspended old driver has already reported/dropped and joined (Q1); Y barrier and C/receipt/cursor ordering (Q2) apply unchanged. Process/goroutine-fault recovery beyond the observed receipt/barrier behaviors is UNVERIFIED and NOT claimed. ADOPT (#293; joint-plan recovery/adoption rows, e.g. row 19 E5, `docs/plans/2026-12-07-batch-joint-plan.md`; `docs/plans/2026-12-07-batch-resume-design.md:112-129`) separately delivers host-loss/new-process adoption: epoch rebind, import, kill/reopen oracles. No host-loss adoption in CHILD.

### CHILD event sequence (same-process, runtime alive)
1. Answer arrives (A1) ⇒ A committed, bytes immutable.
2. C request ⇒ capacity award ⇒ engine R delta + Start on one transition (Q2 order).
3. Child-history result + receipt + cursor in one tx; then first provider call.
4. Adapter branch (planned, UNVERIFIED): continuation present ⇒ `ResumeSessionID` set, existing child session re-opened in-process; cursor restored; NO new child session.
5. Runner continues the resumed leaf under the NEW token; ordinary settlement at the end.

### Cut boundaries
- Same-process, runtime alive: Q1/Q2 recovery steps apply as stated there.
- Process/host loss or goroutine death: OUT OF CHILD SCOPE — same-process fault recovery is UNVERIFIED; all kill/reopen/new-process, two-host CAS/rebind/import, stale-writer and recovery-path promises are testable only under ADOPT and remain UNVERIFIED. CHILD asserts only: old-driver report/drop, Y barrier, C/receipt/cursor ordering, re-open of the existing child session under the same live runtime.

### Later batches
- ADOPT (#293): host-loss adoption, epoch rebind, cursor-lane migration, park-image restoration beyond cursor 0.

## OPERATOR product-semantics decisions (distinct from engineering/protocol invariants)

Engineering/protocol invariants are NOT operator choices and are excluded here: same-bytes idempotent replay / differing-bytes conflict is a protocol rule already fixed in `internal/session/batch/resume/store.go` and the resume design — not a product option.

Open product choices (UNVERIFIED until the operator decides):

1. Pause eligibility: whether an eligible leaf's question pauses (releases execution capacity at Y) or holds its unit — proposed by the resume design, not operator-confirmed.
2. Answer visibility/recipient: who may see an accepted answer before C (accepting actor only vs session-visible) and the recipient route (human inbox, session, token).
3. TTL/retention: default question TTL (`expires_at` column exists), escalation policy, and post-expiry retention/purge behavior.
4. Answer/export product semantics: whether a designated export creates a user-visible branch/artifact and its presentation — only where NOT already settled by the caller/design; remaining aspects UNVERIFIED.

## Engineering decisions (already fixed, for contrast)
Ordering (C request → capacity+Start commit → child C tx → provider call), idempotent retry of the C transaction and Engine event, stable receipt identity requirement, additive cursor persistence in the resume store, physical join/pins before Y, same-bytes/different-bytes protocol rule, and the same-process CHILD vs host-restart ADOPT boundary.

## Orchestrator decisions on top of the analysis (2026-12-10)

The review of this document found two wrong statements and five gaps. Resolutions, to be implemented by the lanes below:

1. **P before the report.** The physical report of the parked driver is dropped as stale only while the leaf holds an unresolved question (`parkAnswerSuperseded`). The park event P must therefore be PROCESSED by the Runner owner loop BEFORE the watcher reports; a report that arrives first is applied as an ordinary settlement and completes the leaf. Order: leaf returns the park outcome (after `Turn.Done`, before `WaitForClosure`, which a held question would keep open) -> P delivered through `DeliverParkEvent` and acknowledged -> the watcher calls `report` -> CHILD joins `Turn.Exit` and the zero-pin condition -> Y through `DeliverParkEvent`. The Runner does not itself wait for the child's `Turn.Exit`; the join before Y is CHILD's own duty.
2. **Cursor is not a CHILD column.** In the same process the resumed step is relaunched on the existing child session (`ResumeSessionID`), and the inserted tool-role result at the tail of that history is the position. The persisted cursor and `batch_resume_steps` rows are needed only to restore after host loss and belong to ADOPT (#293), where the `batch_park_images` header already defers them. CHILD adds no migration and its C transaction writes: the tool-role message, `consumed_message_id` and `consumed_revision`, and the `answer_consumed` work event.
3. **Store transaction content.** The child C transaction checks the question row, the route revision, the stored accepted bytes and `consumed_message_id IS NULL`, inserts the message and sets the receipt in ONE transaction; an exact replay returns the saved message identity (the receipt is the identity, so no deterministic message ID is needed). It does not read the engine phase: the engine C request and the capacity award come BEFORE it (section Q2), so Y is already established.
4. **Recovery cuts.** Distinguish "R committed, Start not yet published" (the Runner publishes it after the commit; nothing to repair in the store), "Start entered, child C not committed" (the continuation repeats the C transaction idempotently before any provider call) and "C committed, continuation not started" (the receipt shows consumed; the continuation starts and skips the write). A genuinely missing engine C on a live Runner is reconciled with the original question token and sequence.
5. **How the ordinary Start finds the continuation.** The Start of the resumed attempt carries the original task. The adapter looks up the parked scope of the node in the process-local registry of held questions (same process only) and, when it finds a consumed-or-consumable continuation, launches with `ResumeSessionID` set to the parked child session; otherwise it starts fresh as today.
6. **Crash cuts.** CHILD asserts in-process only: the old driver's report is dropped, Y is refused before the join and accepted after, the engine C request precedes the history write, no provider call precedes the C commit, a failed C transaction repeats idempotently. Kill-and-reopen and new-process cuts are ADOPT's.
7. **One question number (added after the review of 2026-12-10).** The sequence in the notice marker, in the park events P and Y and in `batch_questions.question_seq` is one number, and the store assigns it: the exact publish builds the marker from the `resume.PublishTx` result inside the same transaction and returns it to the host, and a caller-supplied number that differs is rejected with both writes rolled back. A process-local counter that advances before the publish and survives its failure must not number a durable question. Acceptance condition of RA2a; see section 12 of `docs/plans/2026-12-06-review-backlog.md`.
8. **A mixed step never parks (added after the review of 2026-12-11).** When `ask_question` shares its step with any other tool call, in either order, the real host handler refuses the park: no `ParkOutcome`, no question row, no notice; `ask_question` returns the "call it alone" tool error and the other tool runs as an ordinary tool with its result kept. A test whose fake handler parks unconditionally does not prove this. Acceptance condition of RA2a; see section 13 of `docs/plans/2026-12-06-review-backlog.md`.

Lanes (disjoint file sets, each accepted on its own, nothing public changes):

- **R0** `jobbatch/runner.go`: the exported `DeliverParkEvent` (done in lane childr0).
- **RQ** store side: `resume/{resume,store}.go`, `sessionbatch/batch_control.go`: `PublishTx` and the single publish transaction, the exact consume transaction `ConsumeTx` plus `BatchConsumeChildAnswer`, route-revision checks. Needs neither the engine nor the agent.
- **RA** agent side: `childagent/*`, `agent_turn.go`, `agent_turn_stream.go`, `subagentrun.go`, `turn_failure.go`, `batch_exec_agent.go`: the private park outcome and its escape chain, the whole-step gate before any tool of the step runs, the watcher's park branch in the order of item 1, the continuation branch of Start. Needs R0 and RQ.
- **RE** exact addressing: `coordinator_agent_control.go` (`AnswerBatchQuestionExact`), `childagent/scope.go` (bytes before the notice resolution, exact-Q predicate for live-only). Needs RQ and RA.
- **SETTLEDFAST** (side lane, not part of CHILD, disjoint from it): `jobbatch/{runner,runner_commit,engine_park}.go`. An ordinary event in a tree without park state takes no full Engine checkpoint; PARK rollback unchanged. Lands before EFFECT and in any case before ADOPT, which writes the same Runner files. See section 12 of `docs/plans/2026-12-06-review-backlog.md`.
