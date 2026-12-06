# Review backlog (P2/P3), consolidated 2026-12-06

Findings that lane reviews raised and that were NOT fixed in their cycle, by the
review stop rule in `CLAUDE.md` (P0/P1 are fixed in the cycle; P2/P3 wait for a
planned piece of work). This document replaces four task-list entries that had
grown to overlap (#58, #102, #144, #257). Each item keeps its source and its
evidence; an item is closed only by a pull request that names it.

## 1. DM0 / DM5 / DM6 handoff and manifests (was #58)

- `handoff_check.py` requires a defective HEAD; stale operator-gated/DM7-gated
  labels in `execution.tsv`.
- DM5a-2 (2026-11-22): `execution.tsv` row 1038 understates what
  `Scope.PublishQuestion` owns (scope lock, rejecting stopped/closed scopes,
  clearing the hold on publication failure; `childagent/scope.go:48-66`);
  `dm5a-diagnostics.tsv` row 2 attributes the pinned formatter body to
  `coordinator_background.go`, it is `internal/agent/background_component.go:152-179`;
  rows 1400-1401 label two MCP aliases `dm5a_moved` that already existed
  (`installwire/tools.go:140-142`).
- DM5c: `execution.tsv` lines 572 and 604 name `batchNotifyAll` /
  `batchAwaitTerminalState`, live names are `BatchNotifyAll` /
  `BatchAwaitTerminalState` (`batchflow/batch_await.go:40,340`); lines 1667-1668
  point to stale declaration lines (`question_global_context.go:7,8,12`); the gate
  destination at manifest line 4250 lacks `/gate/`. The strict replay reads a
  pinned pre-edit manifest slice: correct the checked-in metadata and re-run it.
- finalgate P3: a later terminal of one owner can overtake a held earlier one by
  design when the seal lands between admissions.
- Retention sweep P2: unbounded, synchronous at every run start, one big purge
  transaction (the first purge of a 10k-root store will be long).
- `Api`-prefixed exported helpers in `admin/serverctl/api/sessions`
  (`ApiFlagString` and others) are non-idiomatic.
- CI Windows steps without an explicit `-timeout` (check `ci-windows-shards.yml`).
- DM6 second review: the strict replay fails open (body mismatch, ambiguous,
  missing or duplicate results do not fail it; changing leaf `DefaultAgentDepth`
  2 to 3 would pass); `internal/agent/drain_bgcap_test.go:499-506` treats a 100 ms
  timeout as proof the gate was held (a missing-lock mutant can pass);
  `execution.tsv:2786-2788` baseline anchors off by two; `dm6-x05` labelled
  mechanical without an anchored proof.

## 2. DM0b / L1 and the 2026-11-24/26 lanes (was #102)

- docs118: `docs/jobbatch-acceptance.md:46-54,251` and
  `docs/plans/2026-11-24-session-scout.md:59-70` still describe runs through
  `heavy.sh`/`golock.sh` (rewrite or mark historical).
- cli-lock: the bash routing test checks only the exit code, not lock ownership;
  child-exit detection on Windows is not implemented (documented, test skipped);
  the progress test depends on time; no always-rules file for the
  `.rush/system-prompts` rule.
- flake-quota2: no test drives a real quotaPhase with an unannounced task that
  finished after the latch.
- Scout plans (session, C1, root map): batch boundaries, lab, service/run type
  boundaries left UNPROVEN; classification of 14 port members of `*coordinator`;
  line budgets (drainctl 4291 against 3600).
- S1 sessionbatch, DM4, DM3: ledger gaps, a gated-model test that no longer goes
  through the provider wrapper (`peak_hours_request_gate_test.go:33-38,50-57`),
  `newKeepAliveAgent` does not reset `RUSH_DISABLE_ANTHROPIC_CACHE`.
- L1: the oracle accepts any short return as a thin adapter; ledger row missing
  for `responsesws/codex_ws_policy.go:33`; DM0b cut simulation does not prove
  sufficiency.

## 3. Lane reviews 2026-11-26 to 2026-12-03 (was #144)

- `batchlife.ErrBatchFactsUnavailable` is an exported mutable variable (P3);
  `scopedCallToolsRequired` depth check duplicated in the root and `modelkit`;
  `ErrEdit*` copies in the root for one test; `APIEventsIdleTimerForTesting` test
  seam in a production package.
- stoprun P2: in `run_stop_inflight_test.go` the 30 s deadline starts only after
  `<-markerSeen`.
- Day-of-2026-12-02 items: compsuper double generation gate; comptools package
  table of worker tool names; batchleaf weak route check; titlegentests goroutine
  leak in a test; titleclose provider counter read without synchronisation;
  turnsteptests and finalizetests doubles that accept unexpected calls;
  statusstep: an unknown driver probe outranks a confirmed live session lock in
  `sessionsStatusProcessBlock` (safe, loses positive evidence).
- Revert-check gaps that need a real provider stream or store: budget bu6, bu11,
  bu16; appbuild ab14; batchglue bg24; awaittasks cp24, cp25, cp25b, cp26.
  Reviewer P2s: ledger provenance of `UpdateSessionUsage`/`RecordMessageUsage`;
  `ReactionPort` 13 methods (port limit about 12); interrupt TickOps does not
  release the `PrepareIdleContinuation` token on a disk/batch-question refusal
  (identical before the move); awaittasks hook-order test.
- Isolated lane logs live in `.rush/agent-dbs/<session>/.rush/logs/rush.log`: do
  not delete them in a cleanup.

## 4. Lane reviews 2026-12-06 (was #257)

- cipolicy2 (#609): the `-z` web-trigger revert check is weak; the guard-step
  and dispatch revert checks are weak; the web job does not run the Playwright
  specs.
- contprompt (#611): the ingress tests call only the normalising helpers
  (deleting the call in sdk `Run`/`RunWithCredentials` or app
  `prepareExecuteRun` would not fail them); ledger wording on dropping a legacy
  row; the lane report counted 36 of 42 build and vet commands.
- wakeseam (#607): the duplicate check reads a channel without blocking and can
  miss a late duplicate callback.
- stalldiag (#610): websocket ping/control frames are not counted; the
  connection age exists only for Codex websocket streams.
- CI: `go install` of golangci-lint failed once on the network; the action has
  no retry.

## 5. Batch survey findings 2026-12-06 (lane batchlogic, orchestrator-verified)

Source: `docs/plans/2026-12-06-batch-logic-survey.md` (audit section). The three
code defects were re-read by the orchestrator; they are P2 and go into the batch
sprint (task #272) as lanes with tests, not into a separate fix round.

- `rush batch add <root-or-parent>` passes the same argument as root and node
  (`internal/serve/cmd/admin/serverctl/queuecmd/batch_cli.go:276`), while
  `appbatch.BatchAdd` requires the first argument to be the exact root
  (`internal/app/appbatch/cli.go:331-333`): nested insertion by one argument is
  refused although the help and `docs/jobbatch.md` describe a parent.
- CLI results conflate unavailable and empty output: expired or never-started
  reads are skipped and `len(chunk.Data) > 0` gates the map
  (`internal/app/appbatch/cli.go:256-273`), so a genuine empty result and a lost
  one render the same. `docs/batch-cli-results.md` says a retrieval failure is
  never silently rendered empty.
- REST: `liveOutputs` drops a successful empty read (`text != ""`,
  `internal/serve/server/rest/apibatch/service.go:439`), then
  `apiBatchNodeDTO` labels a finished task missing from the map
  `output_expired` (`handlers.go:104-113`).
- Delivery risks of the resume path (lane batchresume, orchestrator-verified in
  code; inputs to the resumable-batch design, not separate fixes):
  `answerHeld` resolves the node to its child session and calls
  `BatchAnswerHeld(child, text)` with no question sequence
  (`internal/serve/server/rest/apibatch/service.go:518-552`), so a delayed
  answer to an earlier question can be taken as the answer to a later one; and
  `Scope.DeliverWithCommit` closes the notice rows before the answer bytes reach
  the in-memory channel (`internal/agent/runtime/batch/batchexec/childagent/scope.go:155-168`),
  so a failure between the two leaves an answered-looking question with no
  consumed answer. A host death drops a waiting execution:
  `BatchRecoveryInterrupt` marks live nodes `interrupted`, `host_lost`,
  "execution was not resumed" (`internal/store/db/sql/batch_recovery.sql:18-26`).
- Stale or wrong doc claims: `docs/api/batches.md:55-57` says there are no
  `rush api` batch commands (the command is registered,
  `internal/serve/cmd/admin/serverctl/api/api.go:37`);
  `docs/api/batches.md:31-33` says a parallel batch always takes the binding's
  cap (a smaller positive caller cap is kept,
  `internal/serve/server/rest/apibatch/policy.go:153-161`);
  `docs/batch-cli-results.md:9` says CLI batches always use `NotifyAll` (it is
  only the default, `batchinst/batch_external_spec.go:101-105`).

## 6. Agent core redesign backlog 2026-12-06 (lane ownergaps, orchestrator-verified)

Source: `docs/plans/2026-12-06-agent-core-ownership-gaps.md`, which closes the
four gaps of section 7 of the ownership map. Counts re-read by the
orchestrator: 65 coordinator fields, 27 non-test sources and 528 test files in
`internal/agent`, the allowlist rows `internal/agent 17` and `internal/agent 555`.

- Decision: no extraction lane. All seven candidate cuts (callback fence,
  release and notify groups, recheck, model cache, arbiter with arrival gate,
  session-agent admission, session-agent disk capabilities) fail at least one
  of the four checks of the cutting rules; they are redesign backlog, not lanes.
- First design step, when the redesign is planned: one owner for the model
  cache, its epoch and its invalidation together, and a place with capacity for
  the rest of `contract_bridge.go`. Moving the three cache methods alone does
  not unblock a whole-file lane. Recheck is the worse first cut.
- Shutdown does not join the detached recheck wakes: it waits for the ticker
  producer and the release and notify groups
  (`internal/agent/runtime/interrupt/shutdown.go:80-87`); `waitRecheckWakes` is
  declared but has no non-test caller. Source-level lifetime obligation, no
  failure reproduced; a redesign must name the join owner.
- Tooling defect: `docs/plans/2026-12-06-agent-core-ownership-map-analysis/fields_v3.py`
  (lines 49-51) resolves its root two levels up from the script, which is
  `docs`, so it points at a non-existent `docs/internal/agent`; the stored
  artifacts `fieldscan.sh` and `perfield_v3.txt` are not tracked.
