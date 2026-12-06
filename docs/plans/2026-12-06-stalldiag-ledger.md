# Task #251 Phase 1 — Turn-Stall Diagnostics Ledger (PRE-EDIT)

Status: ledger creation only. No source or test files have been modified at the
time of writing. No Go commands (build/vet/test) have been run — all
test/build/vet commands below are UNVERIFIED at this pre-edit phase.

## Scope — exact planned files (do not add/remove)

1. `internal/agent/runtime/exec/drainctl/turn_stall.go`
2. `internal/agent/runtime/exec/drainctl/turn_stall_test.go`
3. `internal/agent/agent_turn.go`
4. `internal/agent/agent_turn_stream.go`
5. `internal/agent/agent_turn_step.go`
6. `docs/plans/2026-12-06-stalldiag-ledger.md` (this ledger)

No other files will be touched. No moved files, conversions, old/new file
names, or exports are planned to date. Note: two new exported StallClock
methods will be added; they have no old unexported equivalent (pure addition,
no rename).

## Findings observed so far

- The actual turn-stall warning is `slog.Warn` in `drainctl.stallSamplerCheck`
  (`internal/agent/runtime/exec/drainctl/turn_stall.go`).
- `StallClock` already uses atomics and tracks progress/bytes/reasoning.
- `turnStream` callbacks are wired in `agent_turn_stream.go` and
  `agent_turn_step.go`.
- Provider attempt starts immediately before `agent.Stream` in
  `agent_turn.go`.
- The stream watchdog is the `watchdog` package, with callbacks supplied by
  `turnStream`.
- Responses WS parses actual Events in
  `responsesws/public_responses_websocket.go`; `nettransport` records
  connection creation time, but low-level ping frames are not exposed through
  the turn callbacks (out of scope for this change).

## Design plan

- Add fixed atomic per-turn counters and last-seen timestamps to `StallClock`.
- Stamp start-age immediately before each `agent.Stream` attempt in
  `agent_turn.go`.
- Count existing callback categories: `text_delta`, `reasoning_delta`,
  `tool_call`, `tool_result`, `usage`, plus an aggregate bucket for all other
  callbacks.
- Extend the stall warning with structured fields: per-category counts,
  ages, and last-seen ages.

## Test plan

- Drive known event kinds and a synthetic time through `StallClock`; assert
  the captured `slog.Warn` record includes the counts and ages.
- Commands (UNVERIFIED — not run at this phase):
  - `go build ./...`
  - `go vet ./internal/agent/...`
  - `go test ./internal/agent/runtime/exec/drainctl/...`

## Intended revert check (DO NOT RUN during this phase)

- Remove or disable `RecordStreamEvent` updates → the new structured warning
  test's `stream_text_delta_count` / `tool_call_count` assertions must fail.
- Separately omit `MarkStreamOpened` → the `stream_age_ms` assertion must fail.

## Constraints

- No machine paths preserved in this ledger.
- No Go build/vet/test execution in Phase 1.

---

# Task #251 Phase 1 — IMPLEMENTATION REPORT (post-edit)

The PRE-EDIT scope section above is preserved verbatim and unchanged.

## Per-file reason

- `internal/agent/runtime/exec/drainctl/turn_stall.go`: added fixed-size
  atomic per-turn event counters + last-seen stamps
  (`streamEventCounts`/`streamEventLastNanos`, 14 slots), `streamOpenedNanos`,
  the bounded string-switch `RecordStreamEvent` and `MarkStreamOpened`
  methods, `stallStreamEventIndex`, `stallAgeMillisSince`, and structured
  per-kind `stream_<kind>_count` / `stream_<kind>_since_ms` plus
  `stream_age_ms` attrs on the stall warning (ages from the sampler's `now`,
  -1 = never observed/not opened). No locks, no per-frame allocations.
  Threshold note (evidence-based, source-verified): in `stallSamplerCheck`
  the warning's observed threshold is `StreamIdleTimeoutDefault`, defined as
  `10 * time.Minute`; `TurnStallTimeout` feeds only the abort policy
  (`clock.abortTimeout`), not the warning threshold.
- `internal/agent/runtime/exec/drainctl/turn_stall_test.go`: added
  `TestTurnStallWarningCarriesStreamEventCounters` (fake clock, real JSON
  slog capture, exact counts/ages, `StallWaitDumps` cleanup, existing
  log-dir support). All pre-existing tests preserved unchanged.
- `internal/agent/agent_turn.go`: `stall.MarkStreamOpened()` immediately
  before each `agent.Stream` attempt (stall retries included; counters stay
  turn-total).
- `internal/agent/agent_turn_stream.go`: one `RecordStreamEvent` call per
  actual callback handler (reasoning_start/delta/end, text_delta,
  tool_input_start/delta/end, tool_call, tool_result, retry,
  provider_warning); all existing behavior and comments preserved.
- `internal/agent/agent_turn_step.go`: `RecordStreamEvent("step_finish")` in
  `onStepFinish`, plus `"usage"` only when any `stepResult.Usage` field is
  non-zero (via `usagepolicy.UsageIsZero`, including TotalTokens and
  ReasoningTokens; corrected in the first follow-up).

Kind → slot mapping is by the names the fantasy callback layer actually
distinguishes: text_delta, reasoning_start, reasoning_delta, reasoning_end,
tool_input_start, tool_input_delta, tool_input_end, tool_call, tool_result,
step_finish, retry, provider_warning, usage; unknown kinds aggregate into
`other`.

## Test name / revert assertion (UNVERIFIED — no tests run)

`TestTurnStallWarningCarriesStreamEventCounters`. CORRECTED (follow-up): the
test drives `StallClock.RecordStreamEvent` and `MarkStreamOpened` directly, so
removing production callback hook call-sites or omitting the `MarkStreamOpened`
call-site in agent_turn.go will NOT make it fail. Real intended revert checks
(DO NOT RUN): remove the counter Add / last-seen stamp Store inside
`RecordStreamEvent` → the count / last-seen assertions fail; remove the
streamOpenedNanos Store inside `MarkStreamOpened` → the
`provider_stream_age_ms` assertion fails (attr renamed from the old
`stream_age_ms` in follow-up 2; the old name no longer exists).

## Exports added

`(*drainctl.StallClock).RecordStreamEvent(kind string)` and
`(*drainctl.StallClock).MarkStreamOpened()` — pure additions; no old
unexported equivalents, no renames, no moved blocks, no new exported
variables. Moves/conversions/rename candidates: N/A, no candidate.

## Counts (re-observed zero-trust, via ls / wc -l / git diff --stat;
SUPERSEDED by the follow-up-2 counts below — kept for phase history)

- Direct files in `internal/agent/runtime/exec/drainctl` (visible `ls`):
  15 entries, all files, 0 directories.
- Direct entries in `internal/agent` (visible `ls`): 563 entries
  = 555 files + 8 child directories.
- wc -l, observed at initial implementation (all <= 880): turn_stall.go
  693; turn_stall_test.go 479; agent_turn.go 870; agent_turn_stream.go
  876; agent_turn_step.go 872.
- git diff --stat at initial implementation (read-only
  `git diff --stat`): 5 files changed, 205 insertions(+), 4 deletions(-):
  agent_turn.go +3; agent_turn_step.go +7; agent_turn_stream.go +11;
  drainctl/turn_stall.go +120; drainctl/turn_stall_test.go +68.
  (the 4 deletions are the old warning-attr literal replaced by the
  attrs-slice build in stallSamplerCheck)

## Commands invoked and exit codes

- gofumpt -w (all 5 changed .go files): OK (exit 0).
- goimports -l (all 5 changed .go files): printed nothing, exit 0.
- Via the golock shim (`bash <repo-external shim> env
  GOMEMLIMIT=700MiB [GOOS=<os>] go <cmd>`), one package per command,
  never concurrent:
  - drainctl build linux/darwin/windows: 0/0/0; drainctl vet
    linux/darwin/windows: 0/0/0.
  - internal/agent build linux/darwin/windows: 0/0/0; internal/agent vet
    linux/darwin/windows: 0/0/0.
- Native `go vet` (same shim, no GOOS) over every distinct importing
  package found with `git grep -l` (testdata skipped; the two touched
  packages excluded as already vetted) — all exit 0:
  internal/agent/runtime/batch/batchflow, internal/agent/runtime/batch/batchlife,
  internal/agent/runtime/bground, internal/agent/runtime/contract/agentcall,
  internal/agent/runtime/exec/turnstep, internal/agent/runtime/policy/supervision,
  internal/agent/runtime/wakectl, internal/serve/server/wire,
  internal/session/batch/sessionbatch, internal/app, internal/app/appbatch,
  internal/app/apprun, internal/app/apprun/review,
  internal/serve/cmd/admin/serverctl/queuecmd,
  internal/serve/cmd/sessions/cleanup, internal/serve/server/rest/api,
  internal/serve/server/rest/apibatch, internal/serve/server/server,
  internal/serve/server/ws/wsapi, sdk.
- No `go test` and no test execution: UNVERIFIED.

## Caveats / limitations

- ResponsesWS low-level ping/control frames are not exposed through the
  turn callbacks, so they are NOT counted or age-tracked (deliberately not
  inferred); stream_age_ms reflects attempt-open time, not wire liveness.
- The regression test tolerates the process-wide sampler firing first (it
  accepts whichever warning record for the session carries the counter
  attrs); no `t.Parallel`, so intra-package ordering is sequential.
- `stream_*_count` values are turn totals: fantasy retry re-runs on the
  same callbacks, so retries inflate the counters by design.
- `MarkStreamOpened` re-stamps per attempt (stall retries), so
  `stream_age_ms` reflects the LIVE attempt, not the whole turn.

---

# Task #251 Follow-up — zero-trust review corrections

## Correction 1 — usage detection in agent_turn_step.go

`onStepFinish` now uses `usagepolicy.UsageIsZero(stepResult.Usage)` (import
already present) instead of the Input/Output/CacheRead/CacheCreation sum, so
any non-zero field — including `TotalTokens` and `ReasoningTokens` — counts
as usage.

## Correction 2 — revert-check claim corrected

Test comment in `turn_stall_test.go` and the ledger revert-assertion section
above corrected: the test calls `StallClock` methods directly, so production
call-site removal is NOT a revert check; the real checks are the counter
Add / stamp Store inside `RecordStreamEvent` and the Store inside
`MarkStreamOpened`. PRE-EDIT scope section preserved verbatim.

## Follow-up command rows (exit codes same line)

- gofumpt -w (5 changed .go files): OK (exit 0).
- goimports -l (5 changed .go files): printed nothing, exit 0.
- Via the user shim (`bash <repo-external shim> env
  GOMEMLIMIT=700MiB [GOOS=<os>] go <cmd>`), one Go command at a time:
  - internal/agent build linux/darwin/windows: 0/0/0
  - internal/agent vet linux/darwin/windows: 0/0/0
- No importer vets re-run (package API unchanged); no go test.

---

# Task #251 Follow-up 2 — provider-stream age, turn age, Codex lifecycle diagnostics

The original PRE-EDIT scope section above is preserved verbatim and unchanged.

## Follow-up 2 scope (exact files)

1. `internal/agent/agent_turn.go` (existing)
2. `internal/agent/agent_turn_stall_retry_test.go` (existing)
3. `internal/agent/runtime/exec/drainctl/turn_stall.go` (existing)
4. `internal/agent/runtime/exec/drainctl/turn_stall_test.go` (existing)
5. `internal/agent/provider/codexprovider/provider_websocket.go` (existing)
6. `internal/agent/provider/codexprovider/provider_stream.go` (existing)
7. `internal/agent/provider/codexprovider/provider_test.go` (existing)
8. `docs/plans/2026-12-06-stalldiag-ledger.md` (this ledger)

Read-only (no edits): `internal/agent/provider/nettransport/responses_ws.go`.
No new test files; no new packages.

## Per-file reason

- `agent_turn.go`: added `providerStreamModel`, a `fantasy.LanguageModel`
  decorator wrapping the model passed to `fantasy.NewAgent`; its `Stream`
  stamps the stall clock immediately before delegating (so the stamp now
  lands on each REAL provider Stream invocation — one per fantasy step after
  PrepareStep, and each stall retry — not on the outer `agent.Stream`), and
  installs the Codex diagnostics callbacks on the call context via
  `codexprovider.WithStreamDiagnostics(ctx, clock.RecordStreamEvent,
  clock.RecordWebSocketConnectionAge)`. The old outer `MarkStreamOpened`
  call and comment in the `RunStallRetried` body were removed (the old
  outer stamp preceded step preparation and measured preparation, not the
  provider request). No dependency direction is reversed: the root already
  imported codexprovider; codexprovider imports nothing from the root.
- `drainctl/turn_stall.go`: added `turnOpenedNanos` stamped by the new
  exported `(*StallClock).MarkTurnOpened()` which `ArmTurnStall` calls
  (warning attr `turn_age_ms`); the per-provider-stream
  stamp (`streamOpenedNanos`, set by `MarkStreamOpened` from the
  decorator) is now reported as `provider_stream_age_ms` (the old
  `stream_age_ms` attr name is gone); added
  `webSocketConnAgeNanos` + `RecordWebSocketConnectionAge(time.Duration)`
  reported as `websocket_connection_age_ms` (-1 = never reported); added
  three fixed kinds to `streamEventKindNames` / the enum:
  `provider_response_created`, `provider_response_in_progress`,
  `provider_response_queued` (before `other`), so the warning emits
  `stream_provider_response_*_count/_since_ms`.
- `codexprovider/provider_websocket.go`: added exported
  `WithStreamDiagnostics(ctx, onEvent func(string),
  onWebSocketConnectionAge func(time.Duration)) context.Context` with a
  private key/state struct (`streamDiagnostics`), the private loader, and
  `reportWebSocketConnectionAge` which reads the EXISTING optional
  `FrameAttrs() []any` interface on the connection, extracts `conn_age_ms`,
  and reports it through the callback once per stream. `nettransport` was
  NOT touched and no new nettransport API was added. The websocket stream
  path initializes `streamState`'s observer from ctx.
- `codexprovider/provider_stream.go`: `streamState` gained a private
  `diagnostics` field, `observeDiagnostics(ctx)` and
  `notifyLifecycleEvent(kind)`; `consume` reports exactly
  `provider_response_created` / `provider_response_in_progress` /
  `provider_response_queued` for the three lifecycle events inside the
  existing `rush.stream_error`/lifecycle case, with the
  accepted-output/lifecycle semantics unchanged. The HTTP/SSE path
  initializes the observer from ctx too, so both transports are covered.
- `drainctl/turn_stall_test.go`: `TestTurnStallWarningCarriesStreamEventCounters`
  determinized — the clock is no longer registered in the armed map; a
  standalone `StallClock` with initial `MarkProgress`/`MarkByte`/`SetPhase`
  is driven by a direct, synchronous `StallSamplerCheck`, the slog capture
  is replaced before it and read only after `StallWaitDumps` returns, and a
  fresh standalone clock can never be skipped by a `lastWarnNanos` value
  set by the process-wide sampler; the clock's turn-open stamp is set via
  the new `MarkTurnOpened`. Assertions renamed
  `stream_age_ms` → `provider_stream_age_ms`, plus `turn_age_ms`,
  `websocket_connection_age_ms == -1`, and
  `stream_provider_response_in_progress_count == 2` (created 1, queued 1).
  Comment revert-check updated accordingly.
- `drainctl/turn_stall_test.go` (final correction): added
  `TestTurnStallWebSocketConnectionAgeZeroVsUnreported` — two standalone
  unregistered clocks driven by direct synchronous `StallSamplerCheck`
  calls: one with no `RecordWebSocketConnectionAge` must warn -1, one with
  a reported `0` (sub-millisecond) age must warn 0, distinguishing
  never-reported from reported-zero. The counters warning test keeps its
  unreported `-1` assertion and its comment gained the matching revert
  check.
- `drainctl/turn_stall.go` (final correction): `RecordWebSocketConnectionAge`
  now also sets a new `webSocketConnAgeObserved atomic.Bool` so a reported
  0-age connection is no longer indistinguishable from the 0-sentinel
  ("never reported"); `webSocketConnAgeMillis` reads the observed flag and
  reports -1 only when never reported. Diagnostics-only change.
- `agent_turn_stall_retry_test.go`: added
  `TestProviderStreamDecoratorStampsPerStreamCall` (standalone
  `&drainctl.StallClock{}` with `MarkProgress`/`MarkByte`/`SetPhase`/
  `MarkTurnOpened`; never registered, so the process sampler cannot see
  it).- `codexprovider/provider_test.go`: added
  `TestStreamStateReportsLifecycleEventsToDiagnostics` (+ `sync` import).

## Methods / exports added (pure additions, no renames, no moved blocks)

- `codexprovider.WithStreamDiagnostics` (exported func) — pure addition.
- `(*drainctl.StallClock).RecordWebSocketConnectionAge(time.Duration)` and
  `(*drainctl.StallClock).MarkTurnOpened()` — pure additions;
  `ArmTurnStall` now calls `MarkTurnOpened` instead of storing the stamp
  inline. `MarkStreamOpened` / `RecordStreamEvent` keep their names
  and signatures (comment/doc updates only).
- Unexported additions: `providerStreamModel` + its `Stream` (agent root),
  `streamDiagnostics` + key + loader + `reportWebSocketConnectionAge`
  (codexprovider), `streamState.observeDiagnostics` /
  `notifyLifecycleEvent` / `diagnostics` field (codexprovider),
  `turnOpenedNanos` / `webSocketConnAgeNanos` fields,
  `webSocketConnAgeMillis` helper (drainctl).
- Removed: the old outer `stall.MarkStreamOpened()` call-site and its
  two-line comment inside runTurn's `RunStallRetried` closure.
- Old warning attr name removed: `stream_age_ms` (renamed to
  `provider_stream_age_ms`); no other attr names changed.

## Connection API evidence (read-only)

`internal/agent/provider/nettransport/responses_ws.go`
`(*ResponsesWSConn).FrameAttrs() []any` returns, among others,
`"conn_age_ms", time.Since(c.created).Milliseconds()` — already surfaced by
the provider's existing dynamic optional-interface check
`conn.(interface{ FrameAttrs() []any })` used for `transportObservation`.
The new `reportWebSocketConnectionAge` reuses exactly that interface; no
nettransport change was needed, so no limitation applies.

## Tests added (all UNVERIFIED — no tests run) and precise revert assertions

- `TestProviderStreamDecoratorStampsPerStreamCall` (existing
  `agent_turn_stall_retry_test.go`): under `InstallFakeStallNow`, builds a
  standalone, NEVER-registered `&drainctl.StallClock{}` and stamps
  turn-open at t0 via the new `MarkTurnOpened` (plus `MarkProgress`,
  `MarkByte`, `SetPhase`); no Arm/Disarm, so the clock is never exposed to
  the process-wide sampler; calls the decorator's `Stream` twice (t0,
  t0+5m) against the existing fixture's title path; one `MarkStreamOpened`
  at t0 simulates the old outer stamp; a direct synchronous
  `StallSamplerCheck` at t0+11m must yield
  `provider_stream_age_ms == 6m` (from the LAST decorator stamp at t0+5m)
  and `turn_age_ms == 11m` (from the `MarkTurnOpened` stamp at t0).
  Revert checks (DO NOT RUN): omit the decorator's per-Stream
  `MarkStreamOpened` → `provider_stream_age_ms` falls back to the outer
  t0 stamp, i.e. 11m instead of 6m — the exact assertion fails; omit
  `MarkTurnOpened` → `turn_age_ms` is -1 (never opened) instead of 11m.
- `TestTurnStallWebSocketConnectionAgeZeroVsUnreported` (existing
  `turn_stall_test.go`, final correction): two standalone unregistered
  clocks, direct synchronous `StallSamplerCheck` each — no
  `RecordWebSocketConnectionAge` must warn `websocket_connection_age_ms`
  == -1; a reported `0` (sub-millisecond) age must warn 0.
  Revert check (DO NOT RUN): remove the `webSocketConnAgeObserved` flag
  Store inside `RecordWebSocketConnectionAge` (encoding a report back
  into the nanos-only 0-sentinel) → the reported-zero half fails (-1
  instead of 0); the never-reported -1 half stays valid.
- `TestStreamStateReportsLifecycleEventsToDiagnostics` (existing
  `codexprovider/provider_test.go`): drives `streamState.consume` with the
  three lifecycle event JSONs under `WithStreamDiagnostics` and asserts the
  callback received exactly `["provider_response_created",
  "provider_response_in_progress", "provider_response_queued"]` in order.
  Revert check (DO NOT RUN): removing `consume`'s
  `notifyLifecycleEvent` observer notifications fails that exact slice
  assertion (callback receives nothing).
- Behavior unchanged for all pre-existing tests: `consume`'s
  accepted-output/lifecycle semantics untouched; the determinized drainctl
  test asserts the same counters as before plus the new fields.

## Counts (fresh, via wc -l and direct ls)

- wc -l (all <= 880): agent_turn.go 880; agent_turn_stall_retry_test.go
  213; turn_stall.go 746; turn_stall_test.go 559;
  provider_websocket.go 566; provider_stream.go 592; provider_test.go 468.
- Direct `ls` counts: `internal/agent` 563 entries (unchanged);
  `internal/agent/runtime/exec/drainctl` 15 files (unchanged);
  `internal/agent/provider/codexprovider` 21 entries (unchanged — no new
  files).
- git diff --stat (cumulative for the whole Task #251 worktree state):
  9 files changed, 476 insertions(+), 5 deletions(-).
## Formatter commands

- gofumpt -w over all 7 changed .go files: OK (exit 0).
- goimports -l over all 7 changed .go files: printed nothing, exit 0.

## Build / vet exit codes — touched packages (exact shim, one Go command
at a time; shim placeholder `<shim>` = the user-provided lock wrapper;
never concurrent)

- internal/agent build linux/darwin/windows: 0/0/0; vet
  linux/darwin/windows: 0/0/0.
- internal/agent/runtime/exec/drainctl build linux/darwin/windows: 0/0/0;
  vet linux/darwin/windows: 0/0/0.
- internal/agent/provider/codexprovider build linux/darwin/windows: 0/0/0;
  vet linux/darwin/windows: 0/0/0.
  (Re-run after the MarkTurnOpened corrections: all 18 exit 0. Re-run
  AGAIN after the websocket-age observed-flag correction — drainctl
  changed — together with all 27 importer vets: all 45 invocations
  exit 0, one Go command at a time through the exact shim.)

## Importer vets (fresh `git grep -l` over the three touched packages,
testdata skipped; distinct union of packages directly importing any of
internal/agent, drainctl, codexprovider, touched packages excluded —
EXACTLY 27 packages; the earlier subgroup lists overlap because
internal/agent/runtime/exec/turnstep imports both drainctl and
codexprovider, so subgroup counts 5+6+16 are per-group new packages, not
a deduplicated total. Native go vet, one go invocation per package,
exit codes same line — ALL 27 exit 0.)

- Importers of drainctl: internal/agent/runtime/batch/batchflow,
  internal/agent/runtime/batch/batchlife, internal/agent/runtime/bground,
  internal/agent/runtime/exec/turnstep, internal/agent/runtime/wakectl —
  0/0/0/0/0.
- Importers of codexprovider: internal/agent/runtime/exec/responsesws,
  internal/agent/runtime/policy/callbeat,
  internal/agent/runtime/policy/promptcache,
  internal/agent/runtime/policy/provauth, internal/config,
  internal/serve/cmd/modelctl/ping — 0/0/0/0/0/0.
- Importers of internal/agent: internal/app, internal/app/appbatch,
  internal/app/apprun, internal/app/apprun/review, internal/app/itest,
  internal/serve/cmd/admin/serverctl/queuecmd,
  internal/serve/cmd/cli/batchclitest, internal/serve/cmd/cli,
  internal/serve/cmd/run/finish, internal/serve/cmd/sessions/cleanup,
  internal/serve/server/rest/apibatch, internal/serve/server/rest/api,
  internal/serve/server/server, internal/serve/server/ws/wsapi,
  internal/serve/server/ws/wsconfig, sdk — all 0.

## Exclusions still in force

- Low-level ping/control frames are still NOT exposed through the turn
  callbacks and remain uncounted/untracked; `provider_stream_age_ms`
  reflects the LIVE provider Stream invocation, `turn_age_ms` the
  turn-open stamp taken by `MarkTurnOpened` at arm time, and
  `websocket_connection_age_ms` the Codex
  websocket connection's FrameAttrs age at stream open (-1 when the
  transport was HTTP or the age was never reported).
- No `go test` and no test execution: all tests above UNVERIFIED.
- `check_layers` not run.

## Final re-observation of counts and facts (this session, VERIFIED)

- Observed current `wc -l` (all <= 880): agent_turn.go 880;
  agent_turn_stall_retry_test.go 213; turn_stall.go 741;
  turn_stall_test.go 498; provider_websocket.go 566; provider_stream.go
  592; provider_test.go 468. Unchanged from the initial implementation:
  agent_turn_stream.go 876; agent_turn_step.go 872.
- Changed paths: 9 tracked source/test files modified (agent_turn.go,
  agent_turn_stall_retry_test.go, agent_turn_step.go,
  agent_turn_stream.go, drainctl/turn_stall.go,
  drainctl/turn_stall_test.go, codexprovider/provider_websocket.go,
  provider_stream.go, provider_test.go) plus the new untracked ledger
  = 10 total changed paths.
- Observed `git diff --stat`: 9 files changed, 542 insertions(+), 5
  deletions(-). Semantics: read-only `git diff --stat` covers TRACKED
  files only and therefore excludes the untracked ledger; the "9 files"
  count is tracked source/test files, not the 10 total changed paths.
- Observed visible `ls` counts: drainctl 15 entries; internal/agent 563
  entries; codexprovider 21 entries. No new files were added to any
  touched package.
- Threshold finding, source-verified (read-only `rg`, no code change):
  in `stallSamplerCheck` (`drainctl/turn_stall.go`), the stall warning
  fires on `threshold := StreamIdleTimeoutDefault` (defined as
  `10 * time.Minute`); `TurnStallTimeout` sets only the abort timeout
  (`clock.abortTimeout`) and does not affect the warning threshold.
- Importer-vet set: exactly 27 distinct direct importer packages after
  excluding the 3 touched package directories (internal/agent, drainctl,
  codexprovider). The subgroup lists (5 + 6 + 16) total 27 DISTINCT
  packages; `internal/agent/runtime/exec/turnstep` appears only once — in
  the drainctl subgroup — even though it imports both touched
  dependencies. All 27 native vet invocations exited 0, one go invocation
  per package.
- Low-level visibility: responses-WS low-level ping/control frames are
  NOT exposed through the turn callbacks or the provider stream events,
  so they are not counted, age-tracked, or reported in any warning attr;
  only `conn_age_ms` from the existing `FrameAttrs` exchange-open
  snapshot reaches `websocket_connection_age_ms`.
- Go tests: NOT run, UNVERIFIED. The build/vet rows in the follow-up-2
  section were executed this session through the exact lock wrapper
  (18 build/vet + 27 importer vet invocations after the final
  websocket-age observed-flag correction — drainctl changed — all exit
  0); gofumpt and goimports -l also ran with exit 0. No `go test` at any
  point.
- PRE-EDIT scope section above preserved verbatim; no machine paths
  retained (shim paths replaced with a neutral placeholder).
