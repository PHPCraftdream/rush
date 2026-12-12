# Task #219 ledger — continuation-prompt recognition (lane contprompt, rev 2)

## Change (reviewer-directed: structural Origin, not text)
`IsContinuationPrompt` previously matched two English prefixes; a user message
opening with the same words was misclassified as a harness continuation (#219).
Fix keys recognition on the durable structural field `message.Message.Origin`,
which only the harness sets:

- `internal/store/message/content.go`: new export
  `OriginContinuation Origin = "continuation"` (export old->new: none renamed;
  one new export, listed). Free-form persisted column (`origin`, existing);
  no migration. Human channels are cli/web/sdk/api; only the retry loop sets
  this value.
- `internal/agent/coordinator_run.go` (producer, continuation branch ~line 611):
  after `ExistingMessageID = ""`, calls the unexported helper
  `stampContinuationFollowup(trackCall, prompt, partial)` (declared in
  internal/agent/delegation_role.go next to the continuationPrompt adapter);
  the helper sets `call.Prompt = continuationPrompt(prompt, partial)` and
  `call.Origin = message.OriginContinuation` — the durable origin stamp;
  `CreateUserMessage`
  (internal/agent/runtime/exec/sessionprompt/prompt_component.go, UNCHANGED)
  persists it on the new user row; `rebuildCall` copies `Origin` (verified).
- `retrycls.IsContinuationPrompt`: signature `string` -> `message.Message`;
  body `return msg.Origin == message.OriginContinuation`. Rev-1 text-suffix
  marker (`ContinuationPromptMarker`, appended prompt text) fully REVERTED —
  user-visible and forgeable; export deleted.
- `internal/agent/delegation_role.go`: adapter `IsContinuationPrompt` param
  `string` -> `message.Message` (same export name, all callers updated).
  No text-only compatibility function kept: any text-only predicate is either
  forgeable (prefix) or cannot see Origin (always-false); grep shows zero
  remaining text-based call sites (apapprun reconcile.go 111, 211 updated to
  pass `msg`; admission/evidence tests updated to pass `m`).
- `ContinuationPrompt` producer bodies restored byte-identical to pre-task
  HEAD; `ContinuationPromptPrefixPartialText/NoText` unchanged.

## Legacy stored rows (documented)
Pre-stamping rows carry `OriginUnspecified`, indistinguishable by text from
user content with the same opening; NO prefix fallback (would reintroduce the
bug). Stated precisely: an unmarked user row passed directly to
`ContinuationChainText` stops that backward walk (conservative miss: no text
combined across it, never a false continuation); in `ReconcileTerminalMessage`
that same row is filtered out at the runMessages collection filter before the
later walk, so it never reaches `ContinuationChainText` — and that filtering
itself does not establish a turn boundary; see the P3 note below.

## Stays / blocking names / helper move (rev 4, file-ratchet)
The production stamping moved verbatim (comment included, not shortened) from
coordinator_run.go's continuation branch into unexported helper
`stampContinuationFollowup(call *SessionAgentCall, prompt string,
partial message.Message)` in `internal/agent/delegation_role.go`, next to the
`continuationPrompt` adapter it wraps (sets `call.Prompt` via that adapter and
`call.Origin = message.OriginContinuation`). coordinator_run.go's branch keeps
its existing comment and `ExistingMessageID = ""` and now calls the helper
once. UNEXPORTED (no new export); sole caller: coordinator_run.go
continuation branch (blocking name: `stampContinuationFollowup` — that file).
coordinator_run.go back to 883 lines == HEAD (`git show HEAD:... | wc -l`),
net zero growth; delegation_role.go 808 (<880; includes the restored
byte-verbatim four-line comment inside the helper body).
No declarations moved otherwise. `OriginContinuation` stays in
`internal/store/message/content.go` next to the `Origin` enum (blocking:
persistence mapping message_crud.go:219/645 and CreateUserMessage param).
`IsContinuationPrompt` stays in retrycls + delegation_role adapter (blocking:
`agent.IsContinuationPrompt` — internal/app/apprun/reconcile.go:111,211).

## Exports
Renamed: none. Added: `message.OriginContinuation`. Removed (rev-1): never
committed to main; `retrycls.ContinuationPromptMarker` deleted in this rev.
Signature changes: `IsContinuationPrompt(string)` ->
`IsContinuationPrompt(message.Message)` (retrycls + agent adapter).

## Tests (existing files only; NONE run — phase rule)
- retry_classify_test.go: stamped OriginContinuation user rows (producer's
  two shapes) are true; prefix-opening rows with OriginCLI /
  OriginUnspecified and a plain user row are false (#219).
- coordinator_retry_admission_test.go:117,
  coordinator_retry_evidence_test.go:498: `assert.False(IsContinuationPrompt(m))`
  (plain-origin rows) — unchanged strength, updated call shape.
- coordinator_retry_test.go TestRunInternal_ContinuationRetry_PreservesPartialContent
  (existing test, only additions): the continuation mock branch asserts the
  producer-stamped `call.Origin == message.OriginContinuation` and persists the
  follow-up row through the REAL `sessionprompt.PromptComponent.CreateUserMessage`;
  after `runInternal` the persisted second user row is asserted to carry
  `OriginContinuation` and satisfy `IsContinuationPrompt(row)` true, the
  original user row false. All prior assertions unchanged. This covers the real
  retry stamping path (producer call -> persistence -> recognizer), not a
  hand-built row.

## Commands / exit codes (all `capm 2g bash .rush/tmp/golock.sh env GOMEMLIMIT=700MiB go ...`, one package per command, sequential, no rush lock)
- gofumpt -w (8 changed Go files at that point; 9 total over the whole task
  once coordinator_retry_test.go joined) exit=0; goimports -w exit=0; goimports -l
  after: no output, exit=0 (re-run on coordinator_run.go after trim: fumpt=0,
  -l empty, exit=0).
- Native go vet, every direct importer of internal/store/message (git grep,
  no testdata, 54 packages per the orchestrator's independently captured
  IMPORTERS output; my own sweep listed 47 non-test dirs — the difference is
  test-only importer packages such as batchclitest/servertest and
  sessionowner): ALL exit=0 (includes retrycls, internal/agent,
  internal/app, internal/app/appbatch, internal/app/apprun,
  internal/app/apprun/review, sessionprompt, wsapi, wswork, sdk, ...).
- Post-rev-3 (coordinator_retry_test.go extension): gofumpt -w exit=0,
  goimports -l no output exit=0; GOOS=linux/darwin/windows build+vet of
  ./internal/agent: all 6 invocations exit=0.
- Post-rev-4 (helper move): gofumpt -w coordinator_run.go + delegation_role.go
  exit=0; goimports -l both: no output, exit=0; GOOS=linux/darwin/windows
  build+vet ./internal/agent all 6 exit=0; native vet of the direct importer
  packages of internal/agent — 17 direct importing package directories
  (git grep, including test-only importers where found; my sweep captured 11
  non-test dirs: internal/app, internal/app/appbatch, internal/app/apprun,
  internal/app/apprun/review, queuecmd, cleanup, rest/api, rest/apibatch,
  server, wsapi, sdk) — all 17 vet commands exit=0 in the captured output.
- 3-OS matrix GOOS=linux/darwin/windows, build then vet, one package per
  command, for ./internal/store/message, ./internal/agent/runtime/policy/retrycls,
  ./internal/agent, ./internal/app/apprun: all 24 invocations exit=0.
- Post-trim rebuild GOOS=linux ./internal/agent build exit=0.

## Counts (observed wc -l / ls)
content.go 756; retry_classify.go 237; retry_classify_test.go 91;
delegation_role.go 808; reconcile.go 269; admission_test.go 120;
evidence_test.go 723; coordinator_retry_test.go 612 (import block + mock
branch + tail assertions added; all pre-existing assertions unchanged).
coordinator_run.go 883 == HEAD (`git show HEAD:... | wc -l` observed) —
net zero growth after the rev-4 helper move.
ls (observed via ls -F, final tree): retrycls dir 2 files / 0 subdirs;
internal/store/message 26 files / 0 subdirs; internal/app/apprun 13 files,
1 subdirectory (review); internal/agent root 555 files / 8 subdirectories.

## Revert check (stated intent, NOT run)
Break: change `IsContinuationPrompt` body back to the two English-prefix
`strings.HasPrefix` match on `msg.FullText()`. Must fail:
`TestContinuationPromptShapesAndRecognizer` assertions
`require.False(t, IsContinuationPrompt(...OriginCLI...PrefixPartialText+"fix the login bug please"))`
and the `OriginUnspecified`/`PrefixNoText+" by my ISP..."` variant (prefix
user text would be true again), plus the admission/evidence
`assert.False(t, IsContinuationPrompt(m), "no continuation prompt may be persisted...")`
guards if the false-positive row were quoted.

## Not run / unverified
No `go test` anywhere (phase rule); all test-behavior statements above are by
inspection. Nothing else unverified.

## Rev 5 — durable TextContent part marker, transient origin signal (#219 follow-up)
Review FAIL on rev 4/variant: bare OriginContinuation overwrote entry-channel
provenance; the interim `continuation:<channel>` persisted variant required
touching every OriginWeb-special reader and still altered wire.go
isHumanTyped. Rev 5 selects the durable PART-BOOL marker:

- `internal/store/message/content.go`: `TextContent` gains
  `ContinuationPrompt bool json:"continuation_prompt,omitempty"` — durable
  via the EXISTING generic parts codec (textType; no migration, parts.go
  UNCHANGED). Ignored by ToAIMessageFor (user conversion reads
  Content().Text only), FullText, and wire toPartWire (.Text only). The
  origin helpers stay but are now the TRANSIENT SessionAgentCall-only
  signal: OriginContinuation ("continuation"), OriginContinuationPrefix,
  OriginIsContinuation, ContinuationOriginFrom ("continuation:<channel>"
  variant, never persisted), OriginContinuationBase (strips back to the
  true channel). REJECTED alternatives (recorded): persisted
  `continuation:<channel>` origin — needs modifying every OriginWeb reader
  and changes web composer human-typed classification; new ContentPart kind
  — requires marshal/unmarshal arms in parts.go (outside file allowance);
  TextContent sentinel TEXT — user-visible in FullText/UI and forgeable via
  attachments.
- `internal/agent/delegation_role.go` `stampContinuationFollowup`:
  unchanged from interim — `call.Origin =
  message.ContinuationOriginFrom(call.Origin)` — but documented as
  transient-only.
- `internal/agent/runtime/exec/sessionprompt/prompt_component.go`
  CreateUserMessage: detects `message.OriginIsContinuation(call.Origin)`,
  stamps `TextContent{..., ContinuationPrompt: isContinuation}`, persists
  `Origin: message.OriginContinuationBase(call.Origin)` — the original
  web/cli/sdk origin BYTE-IDENTICAL, never a marker.
- `retrycls.IsContinuationPrompt(msg)` now scans
  `msg.Parts` for `TextContent.ContinuationPrompt`; ORIGIN IS NOT A SIGNAL
  (even the bare transient marker on a row is false).
- drainctl/drain_call.go and agent_control.go: UNCHANGED (restored to HEAD);
  wire.go residual eliminated — a continuation row retains OriginWeb, so
  Drain's web model preference and isHumanTyped are untouched by
  construction.
- Ingress guards RETAINED (they gate the transient signal): sdk/client.go
  `normalizeRunOrigin` (Run + RunWithCredentials; unspecified ->
  OriginSDK; any OriginIsContinuation origin -> OriginSDK);
  internal/app/app_run_setup.go `normalizeAppRunOrigin` (any continuation
  origin -> OriginUnspecified) before WithCallOrigin. SDK/app request types
  carry strings/origin only — no ContentPart — so the part marker itself is
  unreachable externally.

### Tests (existing files only; NONE run — phase rule)
- retry_classify_test.go TestContinuationPromptShapesAndRecognizer:
  marker-bearing rows (origins web AND unspecified) are true; prefix-opening
  plain rows (OriginCLI/OriginUnspecified) false; origin alone — even the
  bare transient marker — false; transient-derivation round trip
  (ContinuationOriginFrom/OriginContinuationBase) asserted.
- coordinator_retry_test.go TestRunInternal_ContinuationRetry_PreservesPartialContent
  (extended, nothing weakened): runInternal now runs under
  `sessionprompt.WithCallOrigin(ctx, message.OriginWeb)`; the mock's
  follow-up branch asserts the transient stamp
  `call.Origin == ContinuationOriginFrom(OriginWeb)` and persists via the
  REAL PromptComponent; tail asserts the persisted follow-up row has
  `Origin == OriginWeb` exactly, carries the ContinuationPrompt part
  (manual part scan + IsContinuationPrompt true), the original user row
  false, AND `drainctl.LastUserMessageOrigin(ctx, env.messages, sess.ID)`
  returns `(OriginWeb, true)` — the seam agent_control.go's
  `origin == message.OriginWeb` checks use for Drain's web model preference
  (identical to a session that never needed a retry).
- app_run_continuation_final_text_test.go: both `contPrompt` builders
  (~384/~497) set `TextContent{Text: ..., ContinuationPrompt: true}`
  (harness row), plain Origin; text/tables/expectations unchanged.
- Ingress tests kept: TestNormalizeRunOriginReservedContinuation
  (sdk_writer_internal_test.go), TestNormalizeAppRunOriginRejectsContinuationMarker
  (app_run_continuation_final_text_test.go).
- drain_web_model_policy_test.go: interim additions REVERTED to HEAD.

### P3 (predicate asymmetry, stated precisely)
An UNMARKED user row passed DIRECTLY to ContinuationChainText stops its loop
(`IsContinuationPrompt` false -> `break collect`, `reconcile.go:212-220`):
the walk ends there and no later rows are combined. This is a different
mechanism from filtering, not a shared outcome. In the ReconcileTerminalMessage
path that same unmarked user row is filtered out earlier, at
`reconcile.go:110-115` (`case message.User:` appends only when the predicate
is true), so it is absent from the list the walk sees: its filtering does not
itself create a boundary, and it gives no evidence that a later backward walk
would stop at that row — the two behaviors (walk-stop vs pre-walk filter)
must not be conflated or described as having the same end result. Both are
documented in reconcile.go's ContinuationChainText doc.

### Revert checks (stated intent, NOT run)
- PREDICATE revert (back to English-prefix HasPrefix on FullText): fails
  TestContinuationPromptShapesAndRecognizer — `OriginCLI` row with
  PrefixPartialText+"fix the login bug please" and the `OriginUnspecified`/
  PrefixNoText+" by my ISP..." row become true; admission/evidence
  `assert.False(IsContinuationPrompt(m))` guards fail on quoted rows.
- PRODUCER revert (PromptComponent stops stamping ContinuationPrompt, or
  stampContinuationFollowup stops setting the transient origin): fails
  TestRunInternal_ContinuationRetry_PreservesPartialContent — the transient
  `assert.Equal(ContinuationOriginFrom(OriginWeb), call.Origin)`, the
  persisted `assert.Equal(OriginWeb, m.Origin)` (would become unspecified),
  the manual marker scan `assert.True(marked)`, `assert.True(IsContinuationPrompt(m))`,
  the final-text contPrompt fixture chains (recognizer false -> chains
  return ""), and `drainctl.LastUserMessageOrigin` no longer sees a marked
  continuation.
- INGRESS revert (remove normalizeRunOrigin/normalizeAppRunOrigin): fails
  TestNormalizeRunOriginReservedContinuation and
  TestNormalizeAppRunOriginRejectsContinuationMarker (a caller-supplied
  "continuation:web" origin would make CreateUserMessage stamp the marker
  part).

## Rev 5 files touched
content.go, retry_classify.go(+test), delegation_role.go, coordinator_run.go
(unchanged since rev 4), coordinator_retry_admission/evidence/retry tests,
reconcile.go, prompt_component.go, sdk/client.go,
sdk_writer_internal_test.go, app_run_setup.go,
app_run_continuation_final_text_test.go, ledger.

## Rev 6 — multi-retry variant preservation + README signal clarification
- Provenance bug fixed: `ContinuationOriginFrom` previously collapsed an
  already-continuation base to the bare marker, so a SECOND interrupted
  continuation re-stamped "continuation:web" -> "continuation" and the next
  persisted row degraded to OriginUnspecified (changing a later Drain
  decision). Now: unknown/service base -> bare marker; already-continuation
  base -> UNCHANGED (bare stays bare, "continuation:web" stays
  "continuation:web").
- retry_classify_test.go: idempotence assertion replaced —
  `ContinuationOriginFrom(ContinuationOriginFrom(OriginWeb)) ==
  Origin("continuation:web")` and `ContinuationOriginFrom(bare) == bare`.
- coordinator_retry_test.go (same existing test, extended): the mock adds a
  SECOND interrupted continuation (call 2 fails again with context.Canceled
  after an error-finish row; call 3 succeeds) — budget: default
  stream_stall_retries=2 covers both. Call 2 asserts the transient
  `continuation:web` variant AND persists ITS follow-up user row through the
  real PromptComponent BEFORE simulating the second failure (captured row's
  Origin asserted OriginWeb); call 3 persists its row the same way. BOTH
  persisted follow-up rows (user rows 2 and 3 of 3) are asserted to carry
  TextContent.ContinuationPrompt == true AND Origin == OriginWeb exactly;
  assistant rows 3 (both partials preserved); Drain seam still OriginWeb.
- Signal taxonomy (comments/docs updated; sdk/README.md Origin section
  extended): `OriginContinuation` / the `continuation:<channel>` variant are
  the RESERVED TRANSIENT SessionAgentCall creation signal (never persisted;
  ingress-normalized at sdk/client.go + app_run_setup.go);
  `TextContent.ContinuationPrompt` is the DURABLE persisted signal. The
  interim rev (persisted `continuation:<channel>` row origins + drainctl
  origin mapping) is SUPERSEDED — no row ever stores a continuation origin;
  drainctl/agent_control/wire.go are untouched (diff vs HEAD = 0).
- Rev-check delta: a producer revert that re-collapses the variant fails
  the new second-continuation assertions (`call.Origin` variant check on
  call 2, both follow-up rows' `Origin == OriginWeb` + marker scans) and
  the retry_classify_test round-trip assertions.
