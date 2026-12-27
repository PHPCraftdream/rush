# Consent revocation & integrity — design plan (issues #794, #824)

Scope: this document only. Anchors are repo-relative `path:line`, read in
this worktree.

---

## Item A (#794) — live web/serve revoke

### A.1 Current behavior (verified anchors)

Ledger (`internal/config/store/cfgstore/consent.go`):

- `consentRecord` (projects → hashes) `consent.go:50-52`; file
  `project-consent.json` next to the global data file `consent.go:54-56`;
  project identity = canonical root with linked-worktree folding
  `consent.go:59-67`; hash `consent.go:69-71`; read `consent.go:74-86`;
  `approvedCommands` reads fresh and fails closed `consent.go:88-99`.
- Password gate `CheckGrantAllowed` `consent.go:103-111`; single locked
  writer `updateConsentRecord` (file lock + `cfgcommit.AtomicWriteFile`)
  `consent.go:114-139`; grant `approveCommands` `consent.go:142-150`;
  revoke `RevokeProjectCommands` (password re-check inside the mutation)
  `consent.go:154-172`; `addApprovals` `consent.go:174-184`.
- Startup screen `NewConsentScreen` builds a strict store with `approved`
  from `approvedCommands` `consent.go:190-204` (`strict: true`, :196);
  `Documents` :207-213, `Tolerates` :215-217, `Document` :220.
- Listing/approval API: `PendingProjectCommands` `consent.go:228-259`,
  `ApproveProjectCommands` :261-267, `ProjectConsentError` :270-287,
  `ListProjectCommands` :289-296, `describeCommand` :298-330.

Startup vs serve refusal:

- CLI turns the gate on globally `internal/serve/cmd/cli/execute.go:114`;
  per-command startup gate (refuse/ask modes, terminal prompt seam)
  `internal/serve/cmd/cli/cmdkit/consent.go:29-45`, invoked before
  `config.Init` from `internal/serve/cmd/cli/cmdkit/appopen.go:109`; the
  web prompt is the `ConsentAsk` interactive branch of the same gate. The
  strict startup screening itself is `NewConsentScreen` at
  `internal/config/load.go:126`, passed into assembly and
  `ConfigureCandidate` (`load.go:181-207`, `ConfigureCandidate` at :199,
  publish at :207) plus reload (`internal/config/store/cfgstore/reload.go:181-182`).
- `rush trust` is a CLI command (cobra `NewTrustCmd`), package
  `settingsctl` in `internal/serve/cmd/admin/settings/trust.go:13`, revoke
  branch :57-67, grant branch :68-94 — it is **not** a serve/web endpoint.

Reload trust seeding (important nuance):

- On reload, `trusted()` consults the startup-seeded `substAllowed` set
  (built by `startSubstitutions` `internal/config/store/cfgstore/config_trust.go:435-449`,
  recorded via `recordTrust`/`walkCommands` :457-489, stored by `trust`
  :491-495) whenever `approved` is nil: `trusted` :497-506.
  `NewConsentScreen.approved` is only wired at initial load; the running
  process's reload hold trusts what start-up accepted (`newReloadHold`
  config_trust.go:58-70), so today a revoke cannot reach it.
- Hold/screening: `substitutionHold` struct config_trust.go:40-56;
  `holdSections` (locked carry-forward of providers/MCP blocks) :95-133;
  `documents` :139-149; `document` :151-169; `screen` :171-222;
  `screenServer` :224-242; `globalConfigFile` (global exemption) :30-38.
- Reload pipeline: hold rebuild reload.go:181-182; section-mismatch refusal
  reload.go:199-212; locked-policy carry-forward `keepLockedPolicy`
  reload.go:218; live-provider drop rejection reload.go:236-239; atomic
  generation-checked publication reload.go:278-296. App-side reload
  boundary `internal/app/app_accessors.go:401-411`.
- Trust-command mutations and the trusted-UI durable persist both go
  through `approveCommands` (password enforced; failure logged
  best-effort), `config_trust.go:516-542`. In addition there is a separate
  **in-process explicit UI admission** (start-up-accepted values recorded
  into `substAllowed`): durable persistence and ephemeral admission are
  distinct effects — see A.2-7.
- Documented restart contract: `README.md:1992-1994` ("A rush process that
  is already running keeps what it loaded; restart it.").

### A.2 Chosen design: canonical project epoch, admission at use time

State: add `Epochs map[string]uint64` to `consentRecord`
(consent.go:50-52), keyed by `consentProject`; every mutation (grant,
revoke, migration) bumps the project epoch inside the same locked rewrite
(`updateConsentRecord` consent.go:114-139) — one file, one fsync.

1. **Capture before assembly.** Epoch + grants are captured once per
   candidate build: `Load` (load.go:126-207) and
   `buildAndPublishReload` (reload.go:171-182) read them into the screen /
   hold before `AssembleCandidate`; the captured pair is carried on the
   candidate snapshot (next to `projectDocs`/`unsignedSections`,
   reload.go:246-259).
2. **Check before publication.** In the publish closures
   (reload.go:278-296, load.go:207) re-read the record under the consent
   lock and compare **both captured epoch and the captured grant sets**;
   any difference fails the candidate (`ErrConsentEpochChanged`, new).
   A read error counts as changed and fails closed. Never re-stamp a stale
   artefact with the current epoch: the comparison is against what the
   candidate was actually built from.
3. **Use-time admission with a shared consent lock.** `consent.Authorize`
   takes the same short cross-process file lock (consent.go:114-139's
   lock, shared with the revoker) only around a fresh read + admission
   registration (`(project, hash, epoch)` stamped with the freshly read
   epoch and grants), then releases it; it is never held across requests,
   streams or builds. The shared lock **serializes commit against
   admission**: an admission before the revoker's fresh read is in-flight
   (best-effort cancel), one after is denied. Admissions compare the full
   captured artefact (epoch + grants) — never merge a stale artefact with
   a current epoch.
4. **Revoke observation is an independent bounded watcher/poll.** The
   existing reload path is **not** cancellation plumbing; do not hang
   revoke detection on store publication or the disk-sync poller
   (app_accessors.go:401-411). A small independent watcher polls the
   authority (the record under the consent lock) on a short bounded
   interval and signals cancellation/rebuild of stale providers, MCP
   servers, hooks and CLI providers. Notifications are advisory only:
   correctness comes from dispatch freshness (A.2-3), so a missed poll
   tick cannot allow new effects.
5. **Dispatch sites — gate at the request boundary, not only construction.**
   A construction-time gate alone misses already-built clients; gate at:
   - the ordinary Generate/Stream entry points:
     `internal/agent/provider/cliprovider/clipstream/provider_stream.go:37`
     (`StartStream`) and
     `internal/agent/provider/cliprovider/clipstream/provider_stream_session.go:412/454`
     (`Generate`/`Stream`);
   - the actual network actions: HTTP terminal RoundTrip before send, WS
     dial `internal/agent/provider/nettransport/responses_ws.go:285` and
     pooled WS request-frame write `:467`; the Responses-WS model methods
     `internal/agent/runtime/exec/responsesws/public_responses_websocket.go:148-190`;
     retries and redirects re-admit before each new dial;
   - cached sessions replaying against a previously built client: the
     cached client is re-admitted per request via the same gate, so a
     revoke stops new traffic to the old endpoint even though the object
     is alive;
   - provider build/expansion (`internal/agent/credentials.go:617-655`
     `buildProvider*` family — check at the single wrapping entry
     `buildProviderWithValuesAndAuth`; `internal/agent/runtime/exec/responsesws/provider_build.go:116`;
     Codex WS used-policy revalidation
     `internal/agent/runtime/exec/responsesws/codex_ws_policy.go:60-125`,
     which gains an epoch-equality term in its `used`-policy closure);
   - hooks: PreToolUse hooks are captured at component build
     (`internal/agent/runtime/exec/toolset/component.go:561`) — the
     runner carries the project tier + admitted artefact and re-admits at
     fire time; MCP launch/substitution re-launch (`screenServer`,
     config_trust.go:224-242) — **no MCP consent gate ships anywhere in
     this branch: not at launch-time substitutions, not at Connect, not
     funnel-only.** Why MCP is intentionally deferred: its mutation
     paths are copy-on-write publication, not a `Load`/reload —
     `internal/config/store/mcpstore/store_mcp_transaction.go:787-788`
     reassigns a same-name/old-name definition independently of any
     reload (the replace fallback `cfg.MCP[result.OldName] =
     cloneMCPConfig(result.FallbackConfig)`), which can reveal a
     previously shadowed project `.mcp.json` entry (shadowing there is
     merge precedence across tiers, not `screenServer`'s prev/cur diff),
     and the startup/retire fallback path
     `internal/agent/tools/mcp/mutation_fallback.go`
     (`startFallbackAfterRetirement` :14, fallback assignment :44-45,
     serving `:198`) re-launches from that same captured config.
     Future work (design gap to close per A.4): pin the effective
     launch provenance and the consent artefact to the exact mutation
     snapshot (revision, not name map) taken when the mutation was
     prepared, and gate both each launch-time substitution and the
     final `client.Connect` (`internal/agent/tools/mcp/session.go:767`)
     on the shared funnel, preserving global servers and lifecycle; transport proxy: the merge
     (`internal/agent/provider/nettransport/config.go:43`) is pure, so the
     gate sits at the callers of the provider-bound client factory
     (`client.go:240-246`), not inside it (the config package cannot
     import the agent package).
   These checks are independent of config reload: a revoke lands and the
   next dispatch is denied even while the loaded snapshot still carries
   the old documents. Startup strict screening (consent.go:190-204) and
   the serve/web refuse/ask gate (cmdkit/consent.go:29-45) are preserved
   unchanged.
   **Candidate resolver is consent-aware; the post-configure callback is
   too late.** The existing `admit` hook on `ConfigureCandidate`
   (`internal/config/store/cfgstore/assemble.go:273-298`, invoked at
   reload.go:236-241 and load.go:199) runs only **after**
   `provresolve.ConfigureProvidersWithScope`
   (`internal/config/providers/provresolve/load_providers.go:33`) has
   already expanded some project-derived values: API key/endpoint at
   :158-162, provider headers at :176-179, and the same resolver
   expansions on the **custom provider path** (:519-535, plus
   :366-367) — by the time the hook runs, such commands may already have
   executed. The actual shell resolver used is the **candidate
   resolver** (`reload.go:226-230`, `WithContext(ctx)`; the published
   runtime resolver at :231 stays for post-reload use) threaded through
   ConfigureCandidate → ConfigureProvidersWithScope, whose underlying
   expansion is `r.expand` (`internal/config/model/envresolve/resolve.go:214`)
   reached from `ResolveValue`. Fix: carry the captured epoch +
   originating field/key/provenance into the candidate resolver itself
   (a consent-aware wrapper around `NewShellVariableResolver`), and
   require shared-authority admission **immediately before each
   project-derived expansion / actual shell launch** — never as a
   one-time pre-configure hook, never as a bare string comparison of
   resolver output, and never re-stamping stale input with a fresh
   epoch. The global path (config_trust.go:30-38 exemption) is
   unaffected. A terminal `ProjectConsentError` (consent.go:270-287)
   from an expansion must be **propagated as terminal** even where the
   current caller ignores resolution errors for optional model-cache
   lookups (load_providers.go:158-162 and :531-535 swallow
   `keyErr`/`endpointErr` today); startup and reload go through the same
   wrapper (both construct their resolver on the shared path,
   load.go:179 and reload.go:230).
   **Rebasing must keep the guard.** When a `RUSH_` overlay is present,
   `load_providers.go:44-55` rebases the resolver, and
   `RebaseShellResolverEnv` (`envresolve/resolve.go:295-300`) accepts only
   the concrete `*shellVariableResolver`: a wrapper is replaced by a fresh,
   unguarded resolver. Therefore admission is not a wrapper type. It is an
   option of the concrete shell resolver (a check run inside it immediately
   before each expansion), and `RebaseShellResolverEnv` carries that option
   together with the expander and the context. The fallback at
   `load_providers.go:53` must pass the same option or fail closed; it may
   not build a resolver without it. Regression test: with a non-empty
   `RUSH_` overlay, a revoke between capture and expansion causes zero shell
   executions; it fails when the rebase drops the option.
6. **In-flight semantics.** In-flight streams finish emitting already
   generated tokens; no new upstream request (retry, redirect, next turn,
   WS frame :467, new dial :285) without fresh admission — including
   retries/redirects on an already-open, reused HTTP connection: the
   recheck is per **HTTP attempt** even when no new dial is needed
   (connection reuse), gated at the terminal RoundTrip on both the
   default and the configured HTTP client paths
   (`internal/agent/provider/nettransport/client.go:46-58`, built via
   BuildHTTPClient/BuildTransport; cached transports :65-66 must not
   become an exemption); the WS dial/frame gates stay separate. **Deterministic same-call subcases
   (A.4-4e):** (i) allow the first real upstream request, hold a barrier
   after the first attempt is recorded and before the retryable/redirect
   response is returned (retry decision site:
   `internal/agent/runtime/exec/responsesws/opencode_retry.go:98-128,138-164`,
   `shouldRetryOpenCode` :220-224; for HTTP the follow-up attempt is
   driven by net/http through the Client/Transport of client.go:46-58,
   with the admission gate at the terminal RoundTrip before the next
   attempt), commit a revoke, suppress the watcher,
   observer notifications, cancellation and reload (no new top-level
   entry), release the barrier, and assert **no second upstream request**
   even on the reused connection; (ii) the mutation oracle removes only
   the per-attempt check, leaving the entry check — both subcases would
   then observe a second request, failing. Positive controls with no
   revoke see the second request for both retry and redirect, proving the
   configured paths are exercised. Provenance propagates
   through dependent combined objects (merged provider config, resolved
   network/client, assembled headers/environment), not just leaf entries:
   any object containing a project-tier contribution is gated as a whole. Cancellation is
   issued by the watcher (A.2-4); draining uses per-request context, not
   reload machinery.
7. **Global untainted; trusted-UI correction.** `globalConfigFile`
   (config_trust.go:30-38) keeps global files exempt; merged
   provider/environment entries are tagged with source tier, and the epoch
   gate applies only to project-tier entries; a global-only trusted
   baseline (providers/hooks/proxy/values from global alone) is prepared
   while the config is healthy and kept as a snapshot — never re-read from
   a broken config or from edited settings mid-incident. The trusted-UI
   durable persist (config_trust.go:516-542) calls `approveCommands` and
   logs failure — it is a real password-authorized grant, not a bypass.
   The separate **in-process explicit UI admission** (`substAllowed`,
   config_trust.go:435-506) must be invalidated by revocation. Decision
   for zero durable grants: an explicit runtime revoke of a project always
   password-authorizes and bumps the epoch (even with `removed == 0`),
   and the watcher clears the project's in-process admissions — so the
   "nothing to revoke" path still fences ephemeral admissions.
8. **Carry-forward fencing.** `holdSections` (config_trust.go:95-133) and
   `keepLockedPolicy` (reload.go:218) store restored sections together
   with the epoch they were admitted under; if the live artefact no longer
   approves them, the carry-forward keeps the screened-out version (blocks
   dropped) instead of resurrecting revoked values, and use-time admission
   raises `ProjectConsentError` (consent.go:270-287).

### A.3 Rejected alternatives (one line each)

- Hold the consent lock across requests: deadlocks the revoker and
  serializes the whole process; only fresh-read+register may hold it.
- Detect revokes via store publication / reload refusal: reload is not
  cancellation plumbing and can itself fail; use the independent watcher.
- Gate only at provider construction: already-built clients, cached
  sessions, retries and redirects keep using the old endpoint.
- Re-read the consent file inside `trusted()` without an epoch: loses
  capture/check symmetry and races the writer.
- Broadcast revoke on the web/serve bus: misses other processes; bus loss
  would resurrect approvals.
- Keep README's "restart it" (`README.md:1992-1994`): the bug being fixed.
- Disable the startup consent screen/prompt to simplify revocation: loses
  the operator's review moment; startup screening (consent.go:190-204) and
  the refuse/ask gate (cmdkit/consent.go:29-45) must stay.
- Drop merged global hooks/proxies when revoking project grants: breaks
  global trusted effects; keep the healthy-baseline global-only snapshot
  (A.2-7) instead.
- Delete the whole consent file on revoke: destroys other projects'
  entries; `RevokeProjectCommands` (consent.go:154-172) already scopes it.

### A.4 Ordered implementation with regression tests and oracles

1. Epoch in `consentRecord`, bumped in every `updateConsentRecord`
   mutation; `readConsentArtefact(project)` (epoch + grants) helper.
   - Tests: monotonic epochs under concurrent grant/revoke; legacy record
     (no `Epochs`) loads with epoch 0.
   - Oracle: remove epoch handling → monotonic test fails.
2. Capture artefact before assembly (load.go:126-207, reload.go:171-182);
   carry on snapshot (reload.go:246-259).
   - Oracle: remove capture → publication-check test fails.
3. Publication re-check comparing epoch AND grants, fail closed
   (reload.go:278-296, load.go:207).
   - Served regression test: start serve, revoke between capture and
     publish, edit config → reload fails closed, previously approved
     commands stay denied, startup screening still strict.
   - Oracle: drop the re-read → the stale candidate publishes and the
     test's fail-closed assertion fails.
4. Use-time `Authorize` admission at all A.2-5 sites.
   - Served regression tests:
     (a0) **deterministic barrier at candidate expansion**: a project
     provider key uses a known shell sentinel whose underlying command
     handler has an **observable execution counter** (a real side
     effect — e.g. appending to a file or a test handler that
     increments a counter — not merely observable echo output). The
     expansion site is the candidate resolver's `r.expand`
     `internal/config/model/envresolve/resolve.go:214`, reached via
     `shell.ExpandValue` :162-166 and invoked from
     load_providers.go:158-159/:176-179 and the merge path
     (load_providers_merge.go:159-160). Install a barrier immediately
     **before the expansion-time admission** (before the admission
     decision that precedes the expansion — not inside an
     already-admitted expander) **while the config is healthy and the
     candidate is approved**; capture the healthy approved candidate;
     commit a revoke
     from another process; resume and assert **zero new sentinel
     executions**, and that the stale candidate is not published. The
     positive control with no revoke sees the sentinel expand (the
     configured path is exercised). **Removal oracle:** removing only
     the expansion-time admission while the publication fence
     (A.2-2/A.4-3) stays intact makes the sentinel fire again and the
     zero-execution assertion fail — proving the fence alone is
     insufficient. This applies equally to the other expansion sites
     (load_providers.go:531-532, :601-616) and the caller-selected
     workspace inputs (internal/config/init.go:534-568).
     (a) **already-built provider**: approve + start a session, revoke,
     send a turn → the old endpoint receives **no new traffic** (assert
     the test transport saw no new request/dial/frame); a
     **global-only** provider keeps working throughout.
     (b) **failed reload**: corrupt a config file after revoke → reload
     fails, but dispatch is still denied (freshness independent of
     reload) and global works.
     (c) **independent cancellation**: suppress the watcher and
     notifications → a new dispatch is still denied by admission; with
     the watcher live, in-flight streams drain and stale providers are
     cancelled.
     (d) **web startup approval prompt / decline + strict serve refusal**:
     start `rush web` on a project with pending commands → the consent
     prompt appears exactly as today (`internal/serve/cmd/cli/cmdkit/consent.go:29-45`);
     answering decline → process starts without the commands; starting
     `rush serve` on the same project unapproved → strict refusal names
     the commands (`internal/serve/cmd/cli/cmdkit/appopen.go:109`, strict
     screening consent.go:190-204).
     (e) **same-call retry/redirect**: exactly the deterministic subcases
     of A.2-6 (first attempt admitted, revoke committed mid-call behind a
     barrier, admission re-required before the retry attempt or before
     returning/following the redirect; watcher/observer/cancellation/
     reload suppressed, no new top-level session entry; no second
     upstream request on the reused connection; positive controls
     without revoke see the second request; per-attempt-check removal
     oracle fails both).
   - Oracle: removing **only** the per-attempt retry/redirect admission
     while the entry gate stays intact → (e) fails (both subcases see a
     second request); (a)/(c) still pass, which is exactly why the
     per-attempt gate must not be dropped. Remove the `ConsentAsk`
     branch or the strict screen → (d) fails.
5. Watcher (bounded poll of the authority under the consent lock) + epoch
   carry in hooks (component.go:561) and carry-forward fencing
   (config_trust.go:95-133, reload.go:218).
   - Served regression tests: locked project → revoke → global locked
     hooks still fire and the **global proxy** still applies (assert the
     proxy transport serves global providers), while the project's
     providers/MCP blocks are dropped, not carried forward; the global
     baseline was prepared while healthy and is not re-read from the
     broken or edited config.
   - Oracle: removing epoch from carry-forward → blocks resurrect, test
     fails.
6. Trusted-UI correction: durable persist unchanged
   (config_trust.go:516-542); explicit runtime revoke always
   password-authorizes + bumps epoch even at zero durable grants, watcher
   clears ephemeral admissions.
   - Test: runtime revoke with zero durable grants fences a live
     ephemeral admission.
   - Oracle: skip the zero-count bump → test fails.
7. README update: replace the restart contract at `README.md:1992-1994`
   with live-revoke semantics (startup prompt and `--password` flows
   unchanged).
   - Oracle: grep for "restart it" — present means incomplete.

Known limitation: a child process spawned before the revoke lands cannot
be un-spawned; the gate is at dispatch.

---

## Item B (#824) — authoritative consent ledger in OS-backed credential storage

**Declined by the operator on 2026-12-27; not to be built. Kept for the record.**

### B.1 Current behavior (verified anchors)

- Plaintext `project-consent.json` (`consent.go:54-56`) written 0600 by
  the single writer (`consent.go:114-139`); anyone who can edit or restore
  that file controls grants.
- Settings lock sources/precedence: `CheckProcessPasswordReadOnly`
  (`internal/config/store/settings/settings_integrity_readonly.go:91-120`,
  defined :96 — globals take precedence, else locals, fail closed on read
  errors) and `CheckGrantPassword` :123-150 (adds the project-root
  `rush.json` source). `lockExistsForPaths` :29-58 enumerates the full
  source list (global data, store global data, canonical global,
  workspace, natural workspace, `rush.json`). `collectSettingsSourceHashes`
  (`settings_lock_sources.go:34-56`) keeps every non-empty hash;
  `canonicalGlobalDataPath` `settings_lock_sources.go:14-26` (OS-resolved,
  `--global-dir` routed); `naturalWorkspaceSettingsPath` :64-73.
  **Helper coverage mismatch:** `AnyLockExists`
  (`internal/config/store/settings/settings_models_integrity.go:15`) uses
  the full list, but `LockConfirmed` (`settings_models_integrity.go:25`)
  checks only global data, workspace and natural workspace — no canonical
  global, no `rush.json`.
- Revoke re-checks the password inside the mutation (consent.go:154-172);
  grants via `CheckGrantAllowed` (consent.go:103-111) and the trust CLI
  (`internal/serve/cmd/admin/settings/trust.go:57-94`).

### B.2 Chosen design: vault-backed single authority

When a profile is **enrolled**, the authoritative consent state is one
versioned revision item in the OS-backed credential store (stable
canonical Rush profile namespace, `--global-dir`-isolated like
`canonicalGlobalDataPath`, settings_lock_sources.go:14-26):

1. **One atomic authority item.** The item holds — together, not as
   separate writes — the **enrollment marker**, the **active rows**
   (approved hash sets + epochs + tombstones per project) and the **frozen
   untrusted legacy staging** (the imported plaintext snapshot, retained
   bit-for-bit for review). Single-item storage is required so there is
   exactly one write point.
2. **No native-CAS claims without evidence.** Do not assume the OS store
   provides compare-and-swap, transactions, or noninteractive availability,
   and do not assume an existing kit in this repo already provides vault
   storage. The design uses: a shared cross-process authority lock (same
   filelock pattern as consent.go:114-139, one per profile) around every
   read-modify-write, a **single-item atomic replace**, revision/epoch
   validation, and a **readback after write**: on ambiguous failure the
   item is re-read and the transaction retried or failed closed — no
   blind success. Prerequisites to test per platform before rollout:
   single-item atomic replace semantics, item size limits, and
   noninteractive (headless/service) availability; document results per
   platform.
   - Oracle: an incompatible or undersized backend must **block
     enrollment** (fail the probe), not degrade to a weaker mode.
3. **Fail closed while locked.** If the backend is absent or incompatible
   while the profile is locked/enrolled, project approvals are **denied**;
   the plaintext file is never promoted back as an authority. A usable
   noninteractive backend and a recovery procedure are rollout/owner
   points, not silent fallbacks.
4. **Scoped threat model (explicit).** Enrollment protects editing or
   restoring the ordinary consent JSON alone. An unrestricted same-user
   process can access or replace vault data and the runtime; the OS vault
   is **not** claimed as a same-user security boundary. Established-vault
   missing vs genuinely unenrolled: a live process remembers established
   state for its lifetime; vault deletion/replacement is out of scope; if
   the state cannot be identified, do not auto-import — deny project
   permissions.
5. **No fallback once enrolled; one authority with A.** Ledger reads and
   all mutations dispatch to the vault item when enrolled; the plaintext
   file is **ignored** for authorization, and its frozen reference is the
   staging copy inside the vault item (1), not the on-disk file, so
   rolling back or editing `project-consent.json` cannot resurrect.
   A's epoch/admission machinery reads the same authority.
6. **No new unlocked→locked plaintext window; chosen ordering.** Enroll
   the protected authority **before** publishing the new settings lock,
   under the documented lock ordering: consent authority lock → lock-slot
   lock, stated once and followed everywhere (this replaces any
   "coordinated fence" alternative). A crash after enrollment but before
   the lock commit leaves the profile enrolled — plaintext already
   ignored, so it is safe and the lock commit is simply retryable. Unlock
   never reverts enrollment. With this ordering no process can observe
   "locked" with plaintext still authoritative; a re-read guarantee alone
   is not sufficient for lock-slot races.
7. **Migration, per-project, no blind enroll.** The password-authorized
   migration/review surface is `rush trust --migrate` (reusing the
   existing trust command, `internal/serve/cmd/admin/settings/trust.go:13`,
   with its existing `--password` flow — real edits request/require the
   password exactly as today; do not assume an interactive prompt), run
   at upgrade / first relevant protected operation. One-time review and
   adoption is distinguished from re-grant: adoption imports staged rows
   verbatim and never touches the grant flow. Per-project state flags in
   the active rows: **Pending** (staged, not yet reviewed/adopted),
   **Adopted**, **Revoked** — a staged grant marked Revoked can never be
   reimported after a later adoption pass. Rules:
   - Accessing one project must **not** enroll every unlocked profile
     wholesale: other projects may have locks. Import happens per project
     after that project's lock policy allows + a frozen-import review of
     its staged snapshot; a batch import is allowed only after every
     affected project's tier validates (global tier genuinely authorizes
     all, per settings_integrity_readonly.go:123-150; otherwise the safe
     per-project procedure).
   - All legacy bits (entries, epochs, tombstone-relevant state) are
     preserved in frozen staging before any import; grants on disk are
     preserved but **withheld until adoption** while locked (fail closed
     for project permissions).
   - Pre-adoption plaintext edits are indistinguishable from legitimate
     ones — documented as impossible to detect; hence adoption never
     bootstraps from a quiet allow/read with no password while locked.
8. **Lock record untouched.** No verifier in the settings lock record; no
   remove/re-set locks; no re-grant. Enrollment marker lives in the vault
   item only. Unified helper coverage: re-point `LockConfirmed` at the
   **shared source resolver** while keeping its semantics — a *confirmed*
   lock actually read (vs a read failure, which it does not count); a
   source whose tier cannot be classified is reported as **unknown** and
   handled explicitly, never silently dropped.
9. **One freshly resolved lock-source policy and one shared consent row
   (main + linked worktrees).** The shared consent key already folds
   linked worktrees onto the canonical main root (consent.go:59-67) and
   the data-dir layer classifies linked worktrees against the main root
   (`internal/config/domains/datadir/datadir.go:174-185`, membership via
   `linkedWorktreeInfo` :244-261). The shared row policy is concrete:
   - **Effective tier:** global precedence with **every** applicable
     global hash, else **all** applicable local lock hashes across the
     canonical main root and **all** linked worktrees, regardless of
     invocation site — the caller-selected slot plus each member's
     natural/configured/project-root slots and any alternate selected
     slot previously registered by Rush (including
     `--data-dir`-selected settings; the selected workspace resolution
     is init.go:534-568, the configured data-dir selection is
     read-only load.go:243-259). **Previously undiscoverable data-dir
     slots:** a one-time inventory/reconciliation of the legacy family
     is **required before activation** — successful Git enumeration
     alone cannot mark it complete; until inventoried, the tier fails
     closed, and no settings passwords are stored with the slot
     inventory.
   - **Authoritative membership is read-only Git worktree metadata**
     (`internal/kit/sys/gitcmd/query.go:19-61` lists members), deduped
     against the canonical main root; a member whose metadata cannot be
     resolved or read fails closed (excluded from the effective set and
     the whole tier refuses to classify as satisfied). No attempt is
     made to infer arbitrary historical flags — only slots Rush itself
     registered or that resolve today count. Lock mutation and
     registered alternate slots follow the existing authority→slot
     ordering; registering or discovering a pre-existing
     non-discoverable override happens **before activation** or that
     member is withheld until reconciled.
   - **Passwords:** one existing `--password` must verify against
     **every** hash in the effective tier (today `CheckGrantPassword`
     verifies all checks, settings_integrity_readonly.go:123-150 — the
     same loop, fed the shared-row tier); conflicting local passwords
     (two member hashes no single password opens) fail closed until the
     policies are reconciled; global precedence is unchanged; the same
     policy applies to grant, adopt and revoke, including zero-durable
     revocation, and there is no staging/import route that bypasses it.
   - Tests: see ordered step B.4-4 (the same policy is exercised and
     asserted there).

### B.3 Rejected alternatives (one line each)

- Native per-item CAS without evidence: platform behavior differs and is
  untested here; the authority-lock + readback design avoids depending
  on unverified primitives.
- Multiple vault items (marker/rows/staging split): cross-item torn state
  after a crash; single item keeps one write point.
- Hash-chain the plaintext file with a verifier in the lock record:
  couples consent into lock hashes; invites remove/re-set/re-grant.
- In-memory signed ledger: dies with the process; cannot revoke across
  web/serve/CLI.
- Trust the OS vault as a same-user boundary: false; see B.2-4.

### B.4 Ordered implementation with regression tests and oracles

1. Vault authority package: profile namespace, single versioned item
   (marker + active rows + frozen staging), authority lock,
   revision/epoch validation, readback on ambiguous failure.
   - Tests: crash between write and readback → retry/fail-closed; two
     concurrent writers under the authority lock → serialized, no lost
     update; namespace isolated under `--global-dir`.
   - Oracle: remove readback → the ambiguous-failure test fails.
2. Platform prerequisite probes: atomic-replace behavior, size limits,
   noninteractive availability — recorded as a rollout gate.
   - Tests: an incompatible or undersized backend **blocks enrollment**
     (probe fails, profile stays unenrolled, plaintext rules unchanged).
   - Oracle: a probe that silently degrades to a weaker mode or enrolls
     anyway → this test fails.
3. Dispatch in `readConsentRecord`/`updateConsentRecord` (consent.go:74-86,
   114-139) to the vault when enrolled; plaintext ignored for
   authorization once enrolled; locked + absent backend denies project
   approvals, never plaintext.
   - Tests: enrolled profile with a **restored pre-revoke plaintext
     ledger** → still denied; **edited hashes under lock** → no effect;
     backend outage while locked → project permissions denied, global
     hooks/proxy still work.
   - Oracle: any plaintext fallback → the first two tests fail.
4. Unified lock-source policy resolver; re-point
   `CheckProcessPasswordReadOnly` (:91-120), `CheckGrantPassword`
   (:123-150), `lockExistsForPaths` consumers and `LockConfirmed`
   (settings_models_integrity.go:25, semantics preserved: confirmed lock
   vs read failure, plus explicit "unknown" classification) at it.
   - Tests: **multi-source matrix** (global-only, local-only, both,
     `rush.json` fallback, KTAV alias) — global tier present means every
     global hash checked; read error fails closed; recheck inside a
     mutation catches a concurrent lock. **Shared-row tests (from
     B.2-9):** matrix main-unlocked/linked-locked and the converse;
     **consent mutations attempted** through **both** checkouts for all
     three actions (grant/adopt/revoke); denied no/wrong password leaves
     state and epoch unchanged; correct password succeeds with the
     shared row — including an independently selected data dir / KTAV
     slot member — plus conflicting-password fail-closed cases; the
     one-time legacy-slot inventory gate fails closed until inventoried.
   - Oracles: dropping the recheck → concurrent-lock case fails;
     **caller-only lock resolution incorrectly allows the unlocked
     sibling in all mutations** (grant, adopt and revoke each succeed
     from one checkout while the other's lock hash is ignored) → the
     both-checkouts mutation test fails.
5. Migration: `rush trust --migrate` (password-authorized) with per-project
   Pending→Adopted/Revoked flags, frozen review, no re-grant; batch import
   only after all affected projects validate; legacy bits preserved in
   staging; epochs carried; no blind enroll-all; **enroll authority before
   publishing the lock** under the documented lock ordering
   (consent authority lock → lock-slot lock).
   - Tests: a staged grant marked Revoked is never reimported by a later
     adoption pass; crash after enrollment but before the lock commit →
     enrolled-safety (plaintext denied) and lock commit retryable; unlock
     does not revert enrollment.
   - Tests: local-lock project A's password cannot adopt locked project
     B's entries; accessing one unlocked project does not enroll another
     locked one; **approvals preserved with a fresh passwordless process
     after migration** (a new process, no `--password`, sees the migrated
     grants); already-migrated migration is a no-op; locked + no password
     → migration refused, plaintext withheld.
   - Oracle: skipping per-project validation → the cross-project test
     fails; a plaintext window → the new-lock race test fails.
6. Docs: threat model (B.2-4), platform prerequisites (B.4-2), older
   binaries unprotected until upgraded and restarted once, limitations —
   in `docs/settings-lock.md` and the README consent section.
   - Oracle: search docs for an unrestricted same-user protection claim —
     present means step 6 incomplete.

### Known limitations / owner points

- Headless Linux without a Secret Service: enrollment unavailable → stays
  unenrolled; while locked, project approvals deny (fail closed) until a
  usable noninteractive backend ships (rollout point).
- **Owner recommendation (headless choice):** require a provisioned
  **noninteractive** vault under the Rush service identity for
  enrollment — preferably a session-independent Secret Service if the
  platform probes validate it (B.4-2), not a desktop/login-session-only
  store and never plaintext. If no such vault is available, keep
  enrollment **blocked** and locked-project commands **withheld** while
  globals continue to work; a dedicated service backend (e.g. a
  Rush-managed daemon) should be built only if headless deployments
  actually need it and only after it validates against the same
  atomicity requirements (single-item atomic replace, readback,
  authority lock — B.2-2).
- Same-user malware out of scope (B.2-4).
- Pre-adoption plaintext edits undetectable (B.2-7).
- Older binaries bypass the vault until upgraded + restarted once.
- Every new dispatch site must call `Authorize` (A) — review-owner point.

---

## Cross-cutting

- A and B share one authority when enrolled (B.2-5); A.4-1..4 precede
  B.4-3.
- No settings lock record changes, no remove/re-set locks, no re-grants.
