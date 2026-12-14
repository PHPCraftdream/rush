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
  (`installwire/tools.go:140-142`). [closed: evidence: `docs/plans/2026-11-16-sprint0-agent-execution.tsv:1042,1404-1405`; `docs/plans/2026-11-16-sprint0-agent-dm5a-diagnostics.tsv:2`; `internal/agent/runtime/batch/batchexec/childagent/scope.go:48-66`; `internal/agent/runtime/batch/batchmeta/notice_glue.go:13-17,48-54`; `internal/agent/runtime/batch/batchinst/installwire/tools.go:141-142`]
- DM5c: `execution.tsv` lines 572 and 604 name `batchNotifyAll` /
  `batchAwaitTerminalState`, live names are `BatchNotifyAll` /
  `BatchAwaitTerminalState` (`batchflow/batch_await.go:40,340`); lines 1667-1668
  point to stale declaration lines (`question_global_context.go:7,8,12`); the gate
  destination at manifest line 4250 lacks `/gate/`. The strict replay reads a
  pinned pre-edit manifest slice: correct the checked-in metadata and re-run it.
  [partly closed: metadata corrected by `9dc9d723d` (`docs/plans/2026-11-16-sprint0-agent-execution.tsv:576,608` carry the live names in `target_symbol`, row 4239 has `/gate/`); the strict replay was not re-run]
- finalgate P3: a later terminal of one owner can overtake a held earlier one by
  design when the seal lands between admissions.
- Retention sweep P2: unbounded, synchronous at every run start, one big purge
  transaction (the first purge of a 10k-root store will be long).
- `Api`-prefixed exported helpers in `admin/serverctl/api/sessions`
  (`ApiFlagString` and others) are non-idiomatic. [closed: pull request #707,
  merge `051506a38`: the nine `sessions` exports and `runs.ApiSignalContext` now
  use API casing, e.g. `APIFlagString` in `api/sessions/api_sessions.go`]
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
  `heavy.sh`/`golock.sh` (rewrite or mark historical). [closed: evidence: `docs/jobbatch-acceptance.md:51-56`; `docs/plans/2026-11-24-session-scout.md:62-76`]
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
  seam in a production package [closed for the seam: pull request #707, merge
  `051506a38`: the exported mutable hook is gone; the idle exit is tested with a
  fake timer injected through the unexported `newAPIEventsCmd`, and the serve
  replay test ends on the SSE `closed` frame under `--follow`, so it no longer
  depends on the real idle timer].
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
  `ReactionPort` 13 methods (port limit about 12) [closed: pull request #706,
  merge `e6032708a`: 12 methods]; interrupt TickOps does not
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
  only the default, `batchinst/batch_external_spec.go:101-105`). [closed: evidence: `docs/api/batches.md:53,78`; `docs/batch-cli-results.md:9`; `internal/serve/cmd/admin/serverctl/api/api.go:37`; `internal/serve/server/rest/apibatch/policy.go:168-170`; `internal/agent/runtime/batch/batchinst/batch_external_spec.go:109-112`]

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
  artifacts `fieldscan.sh` and `perfield_v3.txt` are not tracked. [partly closed: the root is fixed in the script (`fields_v3.py:49-51`); the two artifacts are still not tracked]

## 7. README refresh review 2026-12-06 (lane readme, P2 open)

The review of the README refresh returned two P1 findings (login root and the
`--on-finish` shell claim), fixed in a second round on the same session, and
four P2 findings left open by the stop rule. Each was checked against the code
by the reviewer; the two P1 findings were also re-read by the orchestrator.

- `README.md` (worktree and result sections) says `--data-dir` is rejected with
  `--worktree`; it is accepted and takes precedence over `--isolated-store`
  (`internal/serve/cmd/run/run_worktree.go:22-57`); empty stdout leaves the
  previous result in place (`:187-199`); the result section omits `--history`
  (`internal/serve/cmd/admin/reports/result.go:64-92`). [closed: evidence: `README.md:328-395,358-364,568-606`; `internal/serve/cmd/run/run_worktree.go:22-57,184-199`; `internal/serve/cmd/admin/reports/result.go:64-92`]
- A second application-mode SDK open falls back to a standalone MCP owner, not
  `ErrOwnerBusy` (`sdk/client.go:197-214`), contrary to the README SDK section. [closed: evidence: `README.md:1028-1035`; `sdk/client.go:197-214`]
- The "WebSocket only" claim for the web server contradicts the mounted REST API
  (`internal/serve/server/server/serve.go:345-355`). [closed: evidence: `README.md:93,947`; `internal/serve/server/server/serve.go:345-355`; `internal/serve/cmd/admin/serverctl/serve/serve.go:191,211-212`; `internal/serve/server/server/serve.go:133-137`]
- The source-install recipe omits building the web assets (`web/dist` holds only
  `.gitkeep` in the tree; `web/embed.go:3-14` embeds it); the upgrade section
  omits Codex's fourth refreshed skill `wcrush`
  (`internal/serve/cmd/admin/install/cli_refresh.go:145`). [closed: evidence: `README.md:988-1008,1246-1256`; `web/embed.go:3-14`; `build.go:32-84`; `internal/serve/cmd/admin/install/cli_refresh.go:145`]
- Ledger scope: `docs/plans/2026-12-06-readme-ledger.md` counts labels, not a
  complete inventory of README claims; catalog entries, relative links and
  remote URLs are not individually checked.
- Second README review (after the P1 fixes) found no P0/P1; its one "blocking"
  remark is a documentation edge, recorded as P2 by the stop rule: the README
  says the agent's `bash` tool always runs through the embedded interpreter with
  the full guard policy, but a foreground command matching
  `permissions.run.lock_wrap` passes the preflight guards and is then launched
  as literal argv without the interpreter (`internal/app/app.go:402-405`,
  `internal/agent/tools/bash.go:139-162,219-238`,
  `internal/kit/sys/machinelock/lock.go:268-274`). Soften "always" when the
  README is next touched. The ledger's SDK row should read "falls back to a
  standalone MCP owner" and its open-P2 list should carry the reviewer's source
  citations (`docs/plans/2026-12-06-readme-ledger.md:574-579`). [closed: evidence: `README.md:154-178`; `internal/agent/tools/bash.go:139-162,219-238`; `internal/kit/sys/machinelock/lock.go:268-274`]
- Terminology: `README.md` lines 54, 902 and 937 call `charmbracelet/crush`
  "upstream". Operator rule of 2026-12-06: upstream is our own repository and
  `charmbracelet/crush` is forgotten; reword those mentions (for example "the
  original project this one was forked from") in the next README touch. [closed: evidence: `README.md:53-57,944`; current repo search found no root `README.md` occurrence of "upstream"; `CLAUDE.md:1-4`]

## 8. Second-pass lane reviews 2026-12-07 (lanes docfix, texts2, readme2, lockdup; P2/P3 open)

The four lanes closed what they were given; their reviews returned no P0/P1.
The items below are what the reviewers still found and the stop rule leaves
open. Each was read against the source by the reviewer.

Ledgers and plan documents (lane docfix):

- `docs/plans/2026-11-16-sprint0-agent-execution.tsv` rows 2767-2771 and
  2775-2778 record DM6 baseline lines `11-15,146,153,155,159`; at
  `dceee3de8c^` the declarations stand in `internal/agent/delegation_role_models.go`
  at `13-17,148,155,157,161`. Re-anchor or date them.
- `docs/plans/2026-11-16-sprint0-agent-dm5a-diagnostics.tsv` row 2 mixes
  historical and live evidence: it still says "verbatim" in the present tense,
  gives `:51` for the builder now at `batchmeta/notice_glue.go:54`, and names a
  caller now at `internal/agent/agent_options.go:292`. Date the historical
  evidence instead of rewriting its hashes.
- `docs/plans/2026-11-24-session-scout.md:558` still tells later lanes to use
  "the lock wrapper".

Help and skill texts (lane texts2):

- `claude_crush_fallback_command.yaml:79` promises an RFC3339 timestamp although
  `:83` handles `unknown`; `:105` says only `clear` ends hard-limit fallback
  while `:120` also permits operator direction; the `testdata` mirror repeats
  both contradictions and the pins allow them.
- `claude_slash_command.yaml:38` names `batch_add` but still leads with the
  standalone command, which cannot add to a batch owned by another process;
  lead with the owner's tool.
- `docs/plans/2026-12-06-helps-ledger.md` lines 448, 501-506 and 560 present
  superseded wording as current, line 955 points at the wrong assertions, and
  the ledger grew to 962 lines.
- Runtime text, not a help string: `internal/agent/runtime/policy/usage/quota_peak_hours.go:139-143`
  appends a scheduling instruction unconditionally although `:120` says not to
  schedule a timed resume when the time is unknown.

README (lane readme2):

- `README.md` (`cli-refresh`, near the "all 10" sentence) reads as equivalent to
  running the ten standalone commands; the Claude path leaves `/wrush` and
  `/wcrush` alone and its delete step also removes owned legacy `crush` and
  `crush-fallback` entries (`internal/serve/cmd/admin/install/cli_refresh.go:55-117`).
- `--history` lists archive metadata, not envelope contents, and can return
  success while every matching archive is unreadable (`README.md` result section,
  `internal/serve/cmd/admin/reports/result.go:149-175`).
- `docs/plans/2026-12-06-readme-ledger.md` lines 564-565, 603-610, 633-635 and
  714-719 keep the old SDK wording ("a second application-mode open") and the
  false deploy-as-release description in a row that is marked closed.
- Code, inferred from source and not run: the lock-wrapped `bash` path checks
  permissions with the requested working directory but passes it only as lock
  metadata; the child starts without `cmd.Dir` and inherits Rush's directory
  (`internal/agent/tools/bash.go:164-186,230`,
  `internal/agent/safety/lockwrap/lock_wrap.go:54`,
  `internal/kit/sys/machinelock/lock.go:255-274`).

Root `lock` (lane lockdup):

- A settings-lock password spelled `run` or `list` selects the machine
  subcommand before the settings argument validation
  (`internal/serve/cmd/admin/settings/lock.go:24-41`); an unescaped password
  needs `--` or another spelling. Pre-existing, now visible in one place.

## 9. Closure notes and what stays open (2026-12-07, lanes docs2, bk8exec, bk8small)

Closed by those lanes: the sprint-0 ledger re-anchoring and the scout wording
(lane docs2), the README `cli-refresh` and `--history` wording (lane docs2,
with the ordinary-read exit rule kept apart from the `--history` rule), the
lock-wrapped command working directory (lane bk8exec: `machinelock` now starts
the child in the requested checkout) and the two small code items of section 8
(lane bk8small: peak-hours guidance without a known reopen time, the `--`
separator for settings-lock passwords).

Still open after the reviews of those lanes (P2/P3, not fixed in that cycle):

- `docs/plans/2026-11-16-sprint0-agent-dm5a-diagnostics.tsv` row 2 keeps the
  historical hashes but should date the November 22 hashes and the "pure
  qualifier" parity claim separately from the current anchors (`7fa673be1`
  added `ChildSessionID` to the builder).
- `docs/plans/2026-12-06-readme-ledger.md` near line 569 says there is no
  second application-mode open; the second SDK caller does open in application
  mode and the fallback changes only its MCP owner (`sdk/client.go:101,204`).
- `docs/plans/2026-12-06-helps-ledger.md` is now about 970 lines; a split by
  command family would make it maintainable.

## 10. Review 2026-12-08 (confirmed findings)

- The CI planner treats a file that only a test reads as production input and
  then expands its selection to every importer of the Go package whose test
  reads it (task #338; see
  `.github/scripts/ci_plan/selector.py:153-162,403-405`).
- Jobbatch decision queues remove the head of the ready list and shift slices
  in drain, removeReady and dequeue, so a queue with N ready leaves performs
  quadratic moves; correctness is unaffected (task #340, after PLAN-TX; see
  `internal/session/jobbatch/engine_logic.go:357-366,381-388,429-445`).
- The session status note contradicted itself about process liveness when the
  host lock probe was unknown but a held lock proved the holder alive; the
  note now separates the probe state from process liveness (task #339; see
  `internal/serve/cmd/sessions/state/sessions_status.go:442-475`).

## 11. Lane reviews 2026-12-10 (lanes thagent, thrun, docssweep; P2/P3 open)

- thagent (#684): `internal/agent/peak_hours_request_gate_test.go` builds the
  provider through `buildProviderWithLiteralCredentials`, which clears the
  provider ID (`internal/agent/credentials.go:623-632`), so it takes the inline
  policy branch and not the configured-provider lookup that real requests use
  (`internal/agent/runtime/policy/usage/quota_peak_hours.go:221-234`). A
  regression confined to the configured constructor would not fail it (P2).
- thrun (lane rejected, no change merged): the wakeseam duplicate-callback
  item was already fixed by `de4238b04` (`Stop()` joins `dispatchWG` before the
  non-blocking read); the stoprun waits were already bounded (30 s handoff and
  30 s poll), only the failing worst case is 60 s instead of 30 s; the titleclose
  counter is atomic and the finalization fake panics on unexpected calls.
  Still open (P3): `TestGenerateTitle_AbandonedFallbackDoesNotClobberLaterTitle`
  (`internal/agent/generate_title_late_fallback_test.go`, near lines 131-162)
  joins its goroutine only on the success path; the queue fake counts `Run` but
  the confirmed-handoff test (`internal/agent/runtime/batch/batchcore/finalize/queue_test.go`,
  near lines 374-398) never checks the count.
- docssweep: the L1 ledger has no row for `NewCodexWebSocketPolicyManager`
  (`internal/agent/runtime/exec/responsesws/codex_ws_policy.go:33`,
  `docs/plans/2026-11-22-dm0b-l1-ledger.tsv:80-89`): still open. The
  `handoff_check.py` item of section 1 could not be checked (the script is not in
  the tree). The section 4 count claim about build and vet commands stays
  unverified.

## 12. External review 2026-12-10 (range #593..#686; orchestrator-verified; two P2, one P3)

The review found no P0/P1. Each finding below was checked against the code at
`2e722d1aa`; dispositions follow the Review Stop Rule.

- **P2, ordinary batch pays a full Engine copy per settled leaf (confirmed).**
  With a commit hook installed (the production install sets one:
  `internal/agent/batch_install_adapters.go:474-489`), `Runner.apply` takes
  `engine.checkpoint()` under the Runner mutex whenever `parkCheckpointEvent`
  holds (`internal/session/jobbatch/runner.go:331-334`). That predicate first
  walks every node (`parkResumePending`, `engine_park.go:525-532`) and then
  returns true for `Settled`, `StartRejected`, `StopRequested`,
  `DeadlineExpired`, `CapacityAvailable`, `Release` and `HostClosing`
  unconditionally (`runner.go:463-473`), although its own comment limits the
  need to events on a parked or resume-pending leaf. The checkpoint copies all
  roots with descendants, maps and queues (`runner_commit.go:696-`), so a batch
  of N independent leaves with no question makes N full copies: quadratic.
  Before PARK only `Add` carried an undo (`failCommit`, `runner_commit.go:405-410`).
  Disposition: planned lane **SETTLEDFAST** (`jobbatch/{runner,runner_commit,engine_park}.go`),
  disjoint from the CHILD lanes, to land before EFFECT and in any case before
  ADOPT, which writes the same Runner files. Acceptance: an ordinary `Settled`
  in a tree without park state takes no checkpoint; a `Settled` of an ordinary
  leaf next to a parked sibling still does; the existing PARK commit-fault
  tests stay green; observed reverts fail. Not in scope, measure only:
  `applyDurable` takes a `Snapshot` of every known non-terminal batch on every
  transition (`runner_commit.go:146-172`).
- **P2, the notice marker and the stored question can carry different
  sequence numbers (confirmed; reachable once RA2a wires the exact publish).**
  `BatchPublishQuestionExact` checks owner, node and token of the caller's
  marker against the ask but not the sequence
  (`internal/session/batch/sessionbatch/batch_control.go:476-521`), while
  `resume.PublishTx` assigns `question_seq = last + 1` itself
  (`internal/session/batch/resume/store.go:302-304`); the test helper
  `publishExactOn` reads the stored number without comparing it
  (`batch_control_test.go:221-245`). In the RA2a lane the host numbers
  questions in `Scope.PublishQuestion`, increments before publishing and does
  not roll back on failure, and sends the same number to the park events P and
  Y; a retried publish or an earlier live question in the same scope therefore
  diverges from the stored row. Disposition: an acceptance condition of RA2a
  (task #369), recorded as item 7 of the orchestrator decisions in
  `docs/plans/2026-12-10-child-protocol.md`.
- **P3, `docs/ci-speed.md` explained the two-hour run with a full plan that
  the selector no longer chooses (confirmed).** Under the exact-full contract a
  production change under `internal/session/` or `internal/store/db/` keeps
  the normal selection (`.github/scripts/ci_plan/selector.py:431-438`;
  `core_prefixes` in `.github/ci-policy.toml` is documentation only). The note
  is corrected in the same change as this section.
- **Next decomposition step (recorded for #377).** Choose the cut by measured
  CI selection and time of typical edits (changed package, selected packages,
  reason, duration), not by the number of names left in `internal/agent`.
- **Not a defect, recorded so it is not re-read as a claim:** recovery after
  an answer inside a live process (CHILD) and continuation after a process
  crash (ADOPT, #293) are different guarantees; the production question
  publisher still uses the marker-only path until RA2a lands.

## 13. External review 2026-12-11 (range #687..#692; orchestrator-verified; two P2)

The review found no P0/P1. Both findings were checked against the code at
`bec83fa6a`.

- **P2, a credential rotation seen during an exchange was forgotten before
  Release (confirmed, fixed in lane WSREUSE).** `sweepLocked` skipped a busy
  entry whose credential was no longer current without recording it
  (`internal/agent/provider/nettransport/responses_ws_manager.go`), and
  `Release` re-asked the credential. A source that went A -> B -> A before
  Release kept the old connection in the pool, against the stated rule
  "a rotation seen during an exchange retires the connection at Release".
  Fix: the sweep latches `reuse = false` on the busy entry without failing the
  exchange; test `TestResponsesWSManagerObservedRotationRetiresAfterCredentialReverts`.
- **P2, the mixed-step test does not prove that a mixed step refuses to park
  (confirmed; acceptance gap before the park handler is wired).**
  `TestBatchChildAskStepSnapshotUsesRealToolCalls`
  (`internal/agent/agent_turn_failure_test.go`) checks `Calls` and `Alone` of
  the step snapshot, but its fake `Ask` returns `ParkOutcome` unconditionally
  and the test requires the mixed step (`bash` + `ask_question`, both orders)
  to park. The wrapper (`childagent/question.go`) passes the snapshot to the
  host and maps `ErrParkStepNotAlone`, but does not decide by itself, so the
  green test is also compatible with a neighbour tool that already acted while
  the step was declared parked. Disposition: acceptance condition of RA2a
  (task #369), recorded as item 8 of the orchestrator decisions in
  `docs/plans/2026-12-10-child-protocol.md`: for both orders, with the REAL
  host handler, no `ParkOutcome`, no question row and no notice written, the
  `ask_question` call answered with the "call it alone" tool error, and the
  neighbour tool run as an ordinary tool whose result is kept in history (a
  counter of its action equals 1, never an action under a declared park).
  The review asked for that counter to stay zero; that holds only if the gate
  refuses the whole step, which the protocol does not require: a refused park
  leaves the step an ordinary one.

## 14. Follow-up 2026-12-12 (ledger-docs closure: §11 item f, §8 item e; docs-only)

- Closed (§11 item f): ledger row `L1-047` records `NewCodexWebSocketPolicyManager`
  — introduced (not moved) by `e24d12b28` replacing the inline
  `&codexWebSocketPolicyManager{host: c}` literal; current source
  `internal/agent/runtime/exec/responsesws/codex_ws_policy.go:33-35`.
- Closed (§8 item e): helps-ledger pointers are now current, including the
  updated assertions in `providers_grep_test.go` and `root_help_datadir_test.go`;
  commit `e582d69df` added 13 test files and commit `3aeecedc2` deleted 5 of
  them; the source of the ledger's "12" figure was not located, so that note
  remains open. A helps-ledger split was declined (it
  carries 44 internal `§` cross-references; sections 8/9/11 are historical).
  No code, tests, workflows, goldens or Go command were touched.
- Closed by a second documents-only batch (same day): the lane playbook no
  longer prescribes the fork sequence (`2026-12-07-lane-tool-design.md`), the
  budget ledger separates the receiver-method renames from earlier usage
  exports (`2026-12-01-budget-ledger.tsv`, 3.4b), the continuation ledger
  separates filtering a row from meeting a boundary
  (`2026-12-06-contprompt-ledger.md`, 4.2b), and the L4 ledger reconciles its
  field rows with the pinned baseline (`2026-11-22-dm0b-l4-ledger.tsv`, X5).
- Still open, two lane rounds did not close them without leaving a
  contradiction, so their edits were dropped (P2, documents only):
  - X6, `2026-11-26-rush-verify-design.md`: the design asks for a unique
    dispatch request ID (near lines 95-111) while the workflow input is only
    `full`; near line 294 it still requires replacing the manual procedure and
    recovering the workflow toggles although dispatch stays operator-owned; the
    landing notes (near lines 391-396) dropped the original guards-envelope
    caveat while the shell example near line 155 still depends on it.
  - 2.6c, `2026-11-22-dm0b-scc-cut.md`: the cycle simulation (near line 178)
    deletes every `agentrun -> coord` edge before counting zero cycles, i.e.
    assumes its result; the proposed `ShuttingDown` assertion belongs to
    section 3.2, not 3.3; the command cited near lines 22-23 scans only the
    root package and cannot show the absence of an edge between the extracted
    packages; `batchcore/finalize/queue.go` (near lines 162 and 183) already
    calls `ShuttingDown()` while near lines 334-335 the plan still describes
    the old assertions as current.

## 15. RA2a follow-up 2026-12-13 (pull request #709; orchestrator-verified; P2/P3 open)

CHILD host half A merged dormant (`deps.Park` stays unwired). It took four lane
rounds; the review series ends here by the Review Stop Rule: nothing below is a
P0/P1 with a reproducible scenario.

- Closed in the rounds: the exact publish compares the caller tuple (owner,
  node, token) with the marker and the ask before any write; a park event P
  refused before `EventStarted` (the watcher runs inside `Start`, the Runner
  applies `EventStarted` after it returns) no longer strands the node: P shares
  the bounded retry of Y, and a permanent refusal resolves the published
  question and settles the node Failed through the lease-owning wrapper;
  permanent resolution failure releases the hold and settles Failed; the
  `sessionbatch` directory stays at its 49-file ratchet (the exact-publish code
  was folded into `batch_history.go`).
- Open P2, test oracles (the lane reviewer's reading; the orchestrator
  confirmed the P1 above and the ratchet itself, and did not re-verify each
  gap line by line; line numbers are approximate):
  - D1: the store retry test in `sessionbatch/batch_control_test.go` (near line
    418) calls the store directly, and the depth-2 test (near line 569) publishes
    an exact ask; neither proves a failed host publish retried through the real
    host with marker, P and stored row carrying one number, nor a LIVE marker
    followed by a durable P accepted by the real strict engine.
  - D3/D4: the real Runner test (`agent_turn_failure_test.go`) timestamps P, the
    quiet read and Y without gating or observing `Turn.Exit`; the mixed-step
    fixture runs `sa.Run` directly without a bound park-capable child or the
    watcher; some host receives have no deadline.
  - P tests: the transient fake returns a generic error, not
    `jobbatch.ErrInvalidEvent`, and does not gate Exit; the permanent test never
    checks for a second report after disposal; no real-Runner test forces P
    before `EventStarted` (`newBatchInventoryEnvWithExecutor` in
    `batch_install_inventory_test.go` can gate the return of `Start`).
  - B1/B2: the wrapper Dispose test never enables Park (the park-path mutant is
    caught by `TestBatchAgentParkWatcherReportsThroughLifecycle` instead); the
    ordinary resolution receives a nil wait (the default timer); the
    delayed-owner test opens its gate on the first Y refusal, not when the owner
    has processed the report.
- Open P2, inferred from code and not reproduced: if `Stop` cancels the watcher
  context while the first durable resolution fails, the bounded retry exits at
  once and the hold is released without resolving the question row
  (`batch_exec_agent.go` `parkOrResolveImpl`, `childagent/park.go`
  `ParkOrResolve`).
- Process note: the lane reflowed unrelated block comments in
  `batch_exec_agent.go` to stay under 880 lines (behaviour unchanged); the
  lanes' own `golangci-lint` cannot start (built with an older Go), so the
  orchestrator ran the linter and applied three formatter-level fixes.

## 16. RA2b follow-up 2026-12-13 (pull request #711; P2/P3 open)

CHILD host half B merged dormant: a process-local registry of parked scopes
and the resumed `Start` through an internal tool-tail continuation, gated on
`deps.Park` and `deps.ParkRegistry` (both nil in production). It took three
lane rounds after a gate round that found the continuation needs a seam; by
the Review Stop Rule the series ends here.

- Closed in the rounds (orchestrator-verified by reading): the empty prompt was
  refused at two places before the turn and the user row was created at a
  third, so the continuation got a dedicated internal flag (the public `agent`
  tool keeps refusing an empty prompt); and on the real launch path the
  durable payload still carried the ORIGINAL task prompt, which
  `agent_turn_stream.go` `streamCall` passed on and `fantasy` v0.48.2
  `createPrompt` appends as a final user message, so the first provider request
  ended with the task text after the answer; `RunSubAgent` now builds the
  continuation call with an empty prompt and no attachments, proven by a test
  through the real wiring with a non-empty payload prompt.
- Open P2, confirmed by reading: the registry entry lifecycle for a parked node
  that never resumes. `parkResume` is set only for a RESUMED Start, so the
  parking incarnation's `finish`, `Stop` and `Dispose` have no removal handle;
  a node that is stopped, expires or becomes terminal without a resume leaves
  its entry, and the held scope it references, until the process exits. The
  `Dispose` of the first incarnation can fire while the node is still parked,
  so it is not a cleanup signal. The lane stopped without editing
  `internal/session/jobbatch/**`; a reviewer pointer, UNVERIFIED: the
  install-side commit hook (`batch_install_adapters.go`, near line 473) receives
  terminal node changes and `Release` events, and a quiesced cancellation
  bypasses execution `Stop` (`engine.go`, near line 595). A small lane before
  `Park` is wired, or ADOPT (#293), closes it; `resume_registry.go` documents
  what removes entries and what does not.
- Open P2, test quality (reviewer): the nil-turn `Stop` removal test starts with
  an empty registry, so its zero-length assertion cannot fail; the real-wiring
  test installs a descendant reader that always reports incomplete and leaves
  its scope watcher polling until the cleanup `Stop`; the answer text is
  matched by substring, not by exact content.
- Open P3: the child history tail is validated once in `RunSubAgent` while the
  turn pulls pending notices before reloading history, so a `wake_only` notice
  may follow the answer (the request stays well-formed); `ResumeRegistry.Resolve`
  accepts any token once the entry is consumed instead of only a newer one
  (engine tokens are monotonic, so this is defense in depth).
- Process note: the continuation needed a lane round of its own to find the
  prompt defect, which only a test through the real launch path could show; the
  lane's direct-seam test with an empty prompt passed throughout.

## 17. RE-A and statusobs follow-up 2026-12-13 (pull requests #714 and #716; orchestrator-verified; P2/P3 open)

Two lanes merged in this stretch, both after a rejected first round and a second
round the orchestrator completed with its own tests. By the Review Stop Rule the
series ends here; the items below are inputs to planned work, not to another
round.

**RE-A (exact acceptance of an answer to a parked question, store half, dormant).**

- Closed in the rounds (orchestrator-verified by reading and by compilable
  reverts that fail at an assertion): a node in `cancelling`, with any cause or
  with `control_pending` still accepted a new answer; the park image was read
  as the historical image of the question instead of the LATEST one; a replay
  with the marker row gone returned a false conflict; the disarm `UPDATE` row
  count was unchecked; the stale-question fallback did not filter by child; the
  `Accept` wrapper validated after `BeginTx`. Four fences of the new store entry
  had no assertion at all (`control_pending`, the persisted park `cancel` delta,
  charged/quiesced of the latest image, the node token against the publishing
  token); the orchestrator added the cases to the fence test and re-ran the
  reverts.
- Open P2 (ROUTE #291, stop order): `BatchRequestStop` commits a control request
  row and the pump applies it later; the new live fence reads node state, cause
  and `control_pending` but not a PENDING request row, so an answer can be
  accepted between the durable request and its application. The order "answer,
  then stop" is a legal interleaving and nothing becomes inconsistent (the
  node is then cancelled with a frozen unconsumed answer), but the receipt
  tells the caller "accepted" after a stop was already requested. The fence
  also reports `cancelling` as the stale-incarnation sentinel, not as a stopped
  or terminal error. ROUTE decides the order and the error taxonomy.
- Open P2/P3, strictness of the marker disarm (reviewer, orchestrator-judged not
  reproducible): a replay conflicts on a marker in a state no production path
  creates (`void` with `wake=1`, `pending` with `wake=0`, duplicate canonical
  headers). `insertBatchQuestionMarker` deduplicates and every resolver writes
  `void`+`wake=0`, so only hand-made rows reach it; revisit if a path ever
  produces such a row.
- Open P3, test text: one comment in `batch_control_races_test.go` says a missing
  marker "must fail closed on replay" while the assertion (correctly) expects
  success; the replay-conflict case keeps its byte-conflict and duplicate-header
  checks in one test function.

**statusobs (read-only store observer for `sessions list`, `status`, `watch`).**

- Closed in the rounds: `--cwd` was resolved twice (a relative path pointed at
  the wrong project config); the workspace-password refusal and its
  `command_denied` audit event were lost; the schema check named only three
  tables (it now also names the columns the queries read, with the migration
  hint); three new files broke the `internal/app`, `internal/config` and
  `sessions/live` directory ratchets (the observer now lives in `sessobs`, the
  integrity rules in `config/store/settings`). Reverts that first passed (the
  models-integrity gate in the command, `mode=ro` apart from `query_only`, the
  relative-`--cwd` regression, the password gate) got new assertions; one
  Windows-only test cleanup (the process left standing in a deleted workspace)
  was fixed with the chdir-and-restore pattern.
- Open P3: `requiredColumns` in `sessobs.go` is a hand-kept list of what the
  queries read; lanes 2 and 3 (#403, #404) add reads and must extend it, or
  derive it from the generated queries. The explicit store-file `Stat` before the
  open is behaviorally redundant (a missing file fails the schema check as
  unavailable); it only supplies the clearer message and the tests do not
  assert the text.
- Open P3, test quality (the lane's own report): the bounded lock tests can
  leave a blocked goroutine behind when they fail (the worker cannot be killed
  out of the kernel lock wait); `sessions list` does not assert the derived
  driver flag in its output. The statusobs reviewer pass ended with a stream
  error, so this lane had no independent review; the acceptance was the
  orchestrator's reading plus 15 compilable reverts.
- Process note: both lanes again passed their own tests with assertions that
  could not fail (a fence nobody tested, a `--cwd` regression the fixture
  satisfied either way); compilable reverts caught every one, which is why the
  procedure keeps them mandatory.
- Flake found by the statusobs CI run and fixed in #715: `StartAPIEventFeeder`
  took its pubsub subscriptions inside its own goroutine, so a message created
  right after start could be published before the subscription existed (the
  pubsub keeps no replay) and `TestServeAPIEventsProductionListenerRunReplayAndStop`
  waited ten seconds for an event that never came. Both subscriptions are now
  taken before the goroutine starts; the new test fails on the old code with zero
  subscribers. The statusobs run was rerun for the failed job on the same head
  (the branch did not touch that package).

## 18. RE-B, fence fix and flake follow-up 2026-12-14 (pull requests #718, #719 and #720; orchestrator-verified; P2/P3 open)

By the Review Stop Rule the series ends here; the items below are inputs to
planned work, not to another round.

**Fence fix (#718), a mistake of the RE-A acceptance.** The orchestrator's own
RE-A acceptance had accepted a wrong live fence ("charged and not quiesced") and
even a test for it; the RE-B lane found it. The store now needs only phase
`waiting` of the latest park image, like the park machine's A1 edge, so the exact
answer is accepted before and after Y. `ConsumedMessageID` stays the only proof
of consumption.

**RE-B (host half of the exact answer to a parked question, dormant, #720).**

- Closed in the rounds and by the orchestrator: the replay abort proof (the
  images are read on every replay, not only on a mismatch), the replay actor
  check, the refusal while a Stop is pending, and the trusted host passed to the
  stop probe; 15 compilable reverts fail at an assertion.
- Open P2: no end-to-end test goes through the real commit hook. The lane stopped
  at `jobbatch: commit failed`, then at a park-image UNIQUE violation, and the
  Runner test inserts the P, Y, A1 and R images by hand. The state machine is
  proven edge by edge, the wiring through the hook is not.
- Open P2 (ROUTE #291): the pending-Stop order is decided there; RE-B only
  refuses while a request is pending.
- Open P3: `requiredColumns` of the statusobs observer must grow with lanes 2 and
  3 (#403, #404).

**Flakes (#719, failure-only diagnostics).**

- `TestServeAPIEventsProductionListenerRunReplayAndStop`: the run handler
  publishes "running" only after it started the backend, so the message event can
  arrive first. The 362 streamed bytes equal exactly the run frame plus the
  message frame; a 300 ms pause in the test reproduced it (message frame at
  +2 ms, run frame at +303 ms). The test now waits order-independently. The #715
  subscription change was harmless but was not the cause.
- `TestExecuteRunModelOverrideSurvivesFreshAppContinuation` (#385): the mechanism
  is unproven. The test now carries a failure-only report (`modelOverrideDiag`);
  the next failure must name the mechanism from it.
