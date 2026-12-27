# Web Server-Side Queue — Design Plan (2026-12-26, rev 3)

Status: design only. No code changed by this document.

Conventions:

- **[TODAY]** — verified by source inspection in this worktree, full repo-relative
  `path:line` given (all line ranges re-verified against HEAD on 2026-12-26;
  corrections from two independent audits are folded in).
- **[PROPOSED]** — new behavior/data introduced by this plan; never described
  with legacy semantics (in particular, never "at-least-once" — that is the
  legacy pump's semantics [TODAY `internal/session/run/sessionrun/run_queue_pump.go:133-146`];
  all proposed recovery is conservative, never auto-retries past
  possibly-started).

Five vertical increments (§5), each independently shippable.

---

## 0. Baseline (verified today)

### 0.1 Client-side queue — the entire durable story is browser RAM

- Per-session in-memory `QueuedMessage{id, content, attachments?,
  failureState?, error?}` table — [TODAY]
  `web/src/state/transcript/QueueCarburetor.ts:14-22`; `WireAttachment`
  at `:6-11`; client-local counter ids `q-<n>` minted in `enqueue` —
  [TODAY] `web/src/state/transcript/QueueCarburetor.ts:84-91`; module-scope singleton — [TODAY]
  `web/src/state/transcript/queue.ts:3-5`. No persistence anywhere in
  `web/src/state/transcript/` [TODAY — absence verified]. A refresh or a
  second tab sees an empty queue.
- Operations [TODAY `web/src/state/transcript/QueueCarburetor.ts`]: `enqueue` :84-91; `dequeueAll`
  (drains sendable only — `rejected|ambiguous` rows are retained) :102-119;
  `remove` :121-125; `updateContent` (clears error, keeps failureState)
  :135-141; `take` (remove + return with original index) :147-155;
  `restoreItem` (reinsert at clamped index with error + state) :169-183;
  `removeSession` :187-192; `queuedSessionIDs`/`hasQueued` :195-205.
- Composer [TODAY `web/src/ui/chat/ChatInput/composer/ChatInput.tsx`]:
  standard send — busy ⇒ enqueue, offline ⇒ offline outbox, :229-270;
  fast-send idle-only :275-294; interrupt folding the whole local queue into
  one `interrupt_and_send` frame :307-336 (parked as `interrupt_and_send`,
  never rewritten, per task #726 :327-334); inject folding the queue and
  choosing `inject_message` only while online, rewriting an offline parked
  inject to `send_message` :346-381. Foreign-owner banner :713; offline +
  unconfirmed banners :727-728; action wiring (ComposerActions props incl.
  `onKey`/`onPaste`/`onDrop` attachment handlers) :741-788. Attachment
  drop/paste :655-699.
- `foldQueuedDraft` includes **all** rows in the fold (no failureState
  filter) — [TODAY]
  `web/src/ui/chat/ChatInput/composer/foldQueuedDraft.ts:36-51` — diverging
  from `dequeueAll`'s sendable-only drain [TODAY
  `web/src/state/transcript/QueueCarburetor.ts:102-119`]. Resolved as a deliberate policy in §4.3.
- Drawer UI [TODAY `web/src/ui/chat/Chat/queue/QueuedMessageItem.tsx`]:
  inline edit (open editor :65-71), per-row send/remove actions, busy-
  conditional strip, position badge + error; per-row position/total passed
  by the section — [TODAY `web/src/ui/chat/Chat/queue/QueueSection.tsx:22-46`].
  Active-session queue rendered in Chat — [TODAY
  `web/src/ui/chat/Chat/Chat.tsx:23,76-79`].
- Per-item sends [TODAY `web/src/actions/queue/`]:
  `web/src/actions/queue/sendQueuedMessageNow.ts:28-45,75-83` (take → `inject_message` wsRequest →
  restore on failure); `web/src/actions/queue/interruptAndSendQueuedMessage.ts:15-33` (40 s client
  timeout above the server's 30 s bound); `sendQueuedMessageDirect.ts:19-26`
  (idle, fire-and-forget; only an unsent frame is restored);
  `web/src/actions/queue/flushQueuedMessagesOnIdle.ts:10-20,28-36` (dequeueAll → one combined send
  → restore on failure).
- Idle flush triggers: `agent_busy=false` handler :567-573 and sessions-list
  turn states (`applyTurnStates`, flush at :322) — [TODAY]
  `web/src/app/useWS.ts:317-324,563-571,688-694`.
- Deletion reconciliation: `reapOfflineDeletions` — [TODAY]
  `web/src/app/useWS.ts:274-282,348`; `removeSession` →
  `removeSessionQueueAndBusy` — [TODAY]
  `web/src/actions/sessions/lifecycle/removeSession.ts:15-25`,
  `web/src/actions/sessions/lifecycle/removeSessionQueueAndBusy.ts:14-16`.
- Transport [TODAY `web/src/backend/ws/WSClient.ts`]: offline outbox ≤ 100
  frames of **any** type (not only user sends), RAM only, :11,20-21 and
  :189-212; reconnect flushes parked user frames **before** the
  `_connected` housekeeping listeners fire :37-43; `send` returns false when
  unwritable :139-154; `sendQueued` parks-or-sends :186-197; per-frame
  `ping` correlation :156-171; backoff 1 s → 30 s :64-73. `DeliveryWatch`:
  pong-like response clears the timer, but only `completed | queued |
  injected` statuses settle a frame — anything else (including a bare
  response) merely clears the timer and leaves the frame pending — [TODAY]
  `web/src/backend/ws/DeliveryWatch.ts:66-81,94-106`; failed/abandoned
  frames are never auto-resent, payload preserved for the operator —
  [TODAY] `:83-106`. The unconfirmed banner offers manual Resend as a plain
  `send_message` or Dismiss — [TODAY]
  `web/src/ui/chat/ChatInput/banners/UnconfirmedBanner.tsx:14-53,75-85`.

### 0.2 Attachment budget

- Client estimator budget 19 MiB — [TODAY]
  `web/src/domain/attachmentLimit/MAX_ATTACHMENT_PAYLOAD_BYTES.ts:2`,
  `web/src/domain/attachmentLimit/isAttachmentPayloadWithinLimit.ts:11-13`,
  `web/src/domain/attachmentLimit/estimateAttachmentPayloadBytes.ts:39`.
- Server hard cap: 20 MiB per WS frame — [TODAY]
  `internal/serve/server/hub/client.go:20`; read limit applied at the gate —
  [TODAY] `internal/serve/server/hub/gate.go:195`.
- Attachments ride inline as base64 `WireAttachment{fileName,mimeType,data}`
  — [TODAY] `web/src/state/transcript/QueueCarburetor.ts:6-11`. Server writes each to
  `<dataDir>/attachments/<ts>_<uuid8>_<name>` and appends
  `[Attached file: <path>]` to the prompt — [TODAY]
  `internal/serve/server/ws/wsapi/agent.go:201-211` (suffix at :211); a
  failed save is a hard error reply — [TODAY] `internal/serve/server/ws/wsapi/agent.go:206-209`.

### 0.3 Server handlers

- Dispatch table: `send_message`, `interrupt_and_send`, `inject_message`,
  `cancel_agent`, … — [TODAY]
  `internal/serve/server/ws/wsapi/dispatch.go:11-24`.
- Real gate order: authorization (`Client.AuthorizeIncoming`,
  `internal/serve/server/hub/scope.go:Client.AuthorizeIncoming`) → `RefuseForeignSession` → `wsapi.Dispatch` → …
  → `CmdPing` answered inline (never queued; a busy worker must not look
  like a dead link) — [TODAY]
  `internal/serve/server/server/dispatch.go:44-63`.
- `handleSendMessage` [TODAY `internal/serve/server/ws/wsapi/agent.go:185-303`]: refuses child runs
  :192-194; hard attachment-save errors :206-209; model overrides payload >
  DB session > defaults; `context.WithoutCancel` decoupling + pre-run busy
  broadcast :266-275; post-run busy derived from live mailbox ownership
  (`IsSessionBusy`) :279-284; reply derived from call error, not actual turn
  completion :286-290.
- `handleInterruptAndSend` — 30 s bounded context, does **not** touch
  `agent_busy` — [TODAY] `internal/serve/server/ws/wsapi/agent.go:305-380` (bound at :369).
  `handleInjectMessage` — persists now, merges next PrepareStep — [TODAY]
  `internal/serve/server/ws/wsapi/agent.go:389-431`. `handleCancelAgent` force-broadcasts busy=false which
  can be premature — [TODAY] `internal/serve/server/ws/wsapi/agent.go:433-445`.
- Inject persistence: `sessionAgent.InjectMessage` creates the user message
  then `InjectIfBusy` under one mailbox mutex hold; idle ⇒ history only —
  [TODAY] `internal/agent/agent_control.go:141-152`. The real transcript
  writer `PromptComponent.CreateUserMessage` accepts **no caller-provided ID
  and has no receipt transaction** — [TODAY]
  `internal/agent/runtime/exec/sessionprompt/prompt_component.go:44-74`.
- Interrupt: the **coordinator caller** invokes `InterruptAndReplace` and
  falls back to `StartDetachedRun` (durable enqueue) when idle — [TODAY]
  `internal/agent/runtime/interrupt/send.go:52-66`; the actual replacement
  recording + in-flight-generation cancel lives in the mailbox — [TODAY]
  `internal/agent/runtime/exec/mailbox/mailbox_flow.go:184-263`;
  serialization refusals (caller disk providers, per-call credentials,
  batch-question capability) at the coordinator — [TODAY]
  `internal/agent/runtime/interrupt/send.go:102-136`; idempotency key from `LogicalCallID`/
  `InjectID` :146-158.
- Mailbox [TODAY
  `internal/agent/runtime/exec/mailbox/mailbox_owner_queue.go`]:
  `Submit` admit/merge :23-67; final release/drain `DrainOrReleaseFinal`
  :230ff. Merge coalesces only `Drain` calls — [TODAY]
  `internal/agent/runtime/exec/mailbox/mailbox_queue_merge.go:1-36`.
- Mailbox active control [TODAY
  `internal/agent/runtime/exec/mailbox/mailbox_flow.go`]:
  `InterruptAndReplaceIfCurrent` — exact Epoch + Generation + call-pointer
  CAS under one `mb.Mu` — :169-182; replacement recording **skips durable
  calls** (`!call.FromDurableQueue`) and overwrites any earlier volatile
  `Replacement`, resolving it `errQueuedTurnNotRun` — :243-263;
  `InjectIfBusy` has **no exact token**, records only `AfterGenID =
  mb.Current.ID` in RAM — :56-67; `DrainInjects(genID)` at the owner's
  PrepareStep — :69-88.
- PrepareStep splice mechanics: mid-turn injects are collected into
  `stepSplices` and carried forward via `carriedSplices` — a step-N splice
  stays visible verbatim at steps N+1… of the same turn; messages are **not**
  naively appended to `prepared.Messages` each step — [TODAY]
  `internal/agent/agent_turn_step.go:77-88,140-148`.
- Provider-error auto-retry: the coordinator retries transient provider
  failures on its own — blind resend of the same prompt when no content was
  produced, otherwise a stamped **continuation** follow-up as a fresh turn —
  with `StreamStallRetries` configuration and per-attempt classification —
  [TODAY] `internal/agent/coordinator_run.go:492-515,527-586`.

### 0.4 Durable run queue (agent calls — not exposed to web today)

- Baseline DDL: `session_run_queue` (pending/leased/acked, leases, attempts,
  terminal_failure) and `orphan_call_outbox` — [TODAY]
  `internal/store/db/migrater/migrations/20261022000001_store_v1_initial.sql:163-193`;
  historical — [TODAY]
  `internal/store/db/migrater/legacymigrations/20260809000001_add_session_run_queue.sql:19-53`.
- Queries [TODAY `internal/store/db/sql/run_queue.sql`]: idempotent insert
  `ON CONFLICT(id) DO NOTHING` :1-19; FIFO lease ordered `created_at, rowid`
  :21-45; terminal outcomes delete :47-113; workspace-scoped pending scan
  :115-134 (the per-id lease query itself is not workspace-scoped — the
  caller's workspace boundary is the scan); lease expiry reset :163-181.
- Pump [TODAY]: intervals/TTL/limits `internal/session/run/sessionrun/run_queue_pump.go:39-69`; the pump
  **never acquires the session OS lock itself** — it drives execution through
  `Coordinator.Run`, which takes the lock via the normal
  `TryAcquireSessionLock` path exactly like any other caller — [TODAY]
  `internal/session/run/sessionrun/run_queue_pump.go:29-35`; **at-least-once** semantics and
  `ErrTurnCommitFailed` ("executed but ack failed — never re-run the
  provider") :133-146; missing row after another process handled it ⇒
  `ErrRowOutcomeUnconfirmed` :149-175; entry exec
  `internal/session/run/sessionrun/run_queue_entry_exec.go:97,200+`; real pump start
  `internal/app/app.go:694-702`; adapter `internal/app/app.go:64-96`
  (`Run` → `RebuildSessionAgentCall` → `RunSessionAgentCall`, with
  `ErrCallQueuedNotExecuted` for queued-not-run); lease/orphan lifecycle
  `internal/session/run/sessionrun/run_queue_lifecycle.go:156-188,210-230`.
  The **owned boundary is under `Run`**: "real mailbox ownership AND
  OS-level process ownership" (§2.2 Phase E) is acquired inside the
  coordinator's `Run`/`RunSessionAgentCall`, never by the pump itself.

### 0.5 Hub, auth, replay

- Frame cap 20 MiB :20; replay buffer 2000 events / 16 MiB / 1 MiB per-event
  storage ceiling — [TODAY]
  `internal/serve/server/hub/client.go:20-23,72-86`; reply helper :355.
  Event classification (`eventClasses`, session-scoped vs global vs
  never-pinned) — [TODAY] `internal/serve/server/hub/pin.go:24-40`.
- **Two listeners** [TODAY `internal/serve/server/server/serve.go:316-346`,
  `internal/serve/server/hub/gate.go:83-125`]:
  1. **UI listener** (`uiAuth`) — cookie/token verified by `Auth.Middleware`
     before the upgrade; the connection gets **no principal**
     (`c.auth == nil`) and `AuthorizeIncoming` returns 0 immediately for it
     [TODAY `internal/serve/server/hub/scope.go:Client.AuthorizeIncoming`]; it alone carries
     `trustedSettingsWrite` [TODAY `internal/serve/server/hub/gate.go:111-117`]. The server sends
     **no** Hello frame on this listener.
  2. **Token (non-UI) listener** — bearer-token auth; the server sends the
     Hello **itself** immediately after upgrade
     (`wire.EventHello` with `TokenID` + `Scopes`, [TODAY
     `internal/serve/server/hub/gate.go:99-112`, actual write `:107`]), then attaches `ClientAuth` with
     `CommandPolicy{AllowAdmin, AllowAutoApprove}` [TODAY
     `internal/serve/server/hub/gate.go:123-125`]. Clients never send a hello frame on either
     listener; a `queueProtocol` declaration must therefore ride on the
     first `queue_*` frame (§2.0), not on a
     client hello.
- Authorization pipeline per frame (token listener): pinned-session
  visibility (`ResolvePinnedCommand`, field match ⇒ 404, deny class ⇒ 403)
  [TODAY `internal/serve/server/apiauth/resolution.go:ResolvePinnedCommand`] → batch-only → scope check
  (`AuthorizeCommand` against `commandScopes`, admin policy) →
  `agentWorkCommands` permission-mode gate (`MayAutoApprove`: principal
  mode `auto` + admin scope or listener `AllowAutoApprove`) — [TODAY
  `internal/serve/server/hub/scope.go:Client.AuthorizeIncoming`].
  **Two independent tables**: the *class* table
  (`sessionResolutionTable`, `work | read | deny` — governs pinned/batch
  visibility) and the *scope* table (`commandScopes`, `run | read | config | admin` —
  governs API-token scopes). They are separate axes and a new command must
  be added to both, plus to `agentWorkCommands` if it can start agent work
  [TODAY `internal/serve/server/hub/scope.go:commandScopes`;
  `internal/serve/server/hub/scope.go:agentWorkCommands`].
- Foreign-session gate: `RefuseForeignSession` refuses a session the
  process does not own (`appOwnsSession`); the built-in UI (no principal)
  is **exempt** — [TODAY
  `internal/serve/server/ws/wsapi/sessions.go:81-100`].

### 0.6 The gap

Everything the web user "queues" is browser-local memory over a
connection-scoped transport: lost on refresh, invisible to a second tab,
unknown to the server until sent, uncounted by server durability [TODAY
§0.1].

---

## 1. Identities and data model [PROPOSED throughout §1]

### 1.1 New tables (single additive SQLite migration)

1. `web_queue_items` — one row per accepted logical user operation:
   - `id` (`wq_` ULID), `session_id` (FK `ON DELETE CASCADE`, pattern of
     [TODAY `internal/store/db/migrater/migrations/20261022000001_store_v1_initial.sql:164-166`]);
   - `client_op_id` — browser-minted UUIDv7, stable across reconnects;
     `UNIQUE(session_id, client_op_id)` = exactly-once admission key;
   - `seq` — stable per-item order (assigned in the admission transaction);
     **distinct from** `revision`, the CAS counter bumped on every row
     mutation (edit/remove state changes); two tabs CAS on `revision`, never
     on `seq`;
   - `state`: `pending | leased | executing | done | failed | uncertain |
     canceled`;
   - `payload_json` — text plus attachment **descriptors** (§4.2) — the
     snapshot serves actual text, never pointers alone;
   - `op_digest` — stable hash of the original accepted payload, so a replay
     can be verified as *the same* operation, not merely the same id (§3.1);
   - `execution_id` — logical execution/batch ID, a **persisted aggregate
     identity allocated exactly once in each promotion/intent
     transaction** (§2.2 Phase P, §2.3b, §3.1);
   - `attempt_fence`, timestamps, `last_error`, `execution_outcome`
     (separate from the op receipt: one execution may cover several ops).
  A done/failed/uncertain row is its own compact receipt and is retained
  for the **session's lifetime**.
2. `web_queue_ops` — receipts keyed `(session_id, client_op_id)`:
   `item_id`, `outcome` (`accepted | dispatched | failed | uncertain |
   canceled | expired | conflict | quota_limited`), `op_digest`,
   `settled_at`. Compact (no payload); retained for the session's lifetime.
3. `web_queue_blobs` — decoded attachment BLOBs (§4.2): `id`, `session_id`,
   `sha256`, `bytes BLOB`, `declared_size`, `state`
   (`staged | committed`), `committed_item_id`.

**Retention policy (non-evicting, lifetime mutation cap)** [PROPOSED —
decided, §7.1]: compact receipts and done-state items are retained for the
session's lifetime. The bound is a **generous, configurable HARD lifetime
limit on accepted mutations** — not a rolling "settled items" count (the
earlier 512-settled-cap idea is withdrawn: it made an old operation's
continued existence depend on recent activity and evicted nothing
coherently). **100,000 accepted mutations per session lifetime**
(configurable at deploy time). When the lifetime budget is exhausted,
admission of *new* ops is refused with a typed `quota_limited` error;
edit/remove operations draw on a **separately reserved capacity** so a
full session can still be cleaned up. Critically, **read, status, and
non-receipted admission failures must never prevent cleanup**: a failed or
timed-out read/admission reply leaves prior rows intact and the operator
can still remove them (`queue_remove` draws on reserved capacity and is
answered even under `quota_limited`). Old op IDs are never evicted, so an
unknown old op ID can never recreate work (admission is
`INSERT ... ON CONFLICT(session_id, client_op_id) DO NOTHING` + receipt
lookup; the canonical digest must match the stored `op_digest`, otherwise
the op is answered `failed{reason: op_mismatch}`). **Receipts cover every
mutation** — enqueue, edit, remove, send, retry — each with its own
`clientOpId` and canonical payload digest; **only accepted changes
persist receipts**: a `conflict` or `quota_limited` outcome is answered
from the in-transaction CAS/quota check and is **unpersisted** — it
writes no receipt row (a definitive admission failure is clearly not a
persisted receipt; a replay of the same op after such a failure is
processed fresh). The edit/remove reserve is **finite and derived**: the
session's outstanding edit/remove budget is bounded (e.g. min(1,000,
2 × live pending items)) and **each live pending item grants one
deletion credit** on removal, so cleanup capacity always exists and can
never be exhausted by prior churn; **duplicates are answered from
the receipt before any CAS or state check** (a replayed edit/remove is
settled by its existing receipt, never re-applied, never a fresh insert).
Session deletion cascades everything.
(Alternative considered and set aside: a temporal namespace with sound
expiration of old identities — rejected unless a provably correct
expiration is implemented; lifetime budget preferred, §7.1.)

### 1.2 Identity dictionary

| Identity | Owner | Stability | Purpose |
|---|---|---|---|
| `clientOpId` | browser UUIDv7 | stable across reconnect/resend | exactly-once admission |
| `opDigest` | server (hash of canonical payload) | frozen at admission | replay is *the same op*, not just the same id |
| WS frame `id` | transport | per-frame | reply routing only; never delivery/dedupe semantics — no text-matching, pong or ack-as-delivery [PROPOSED]; today's per-frame ping is transport keepalive only [TODAY `web/src/backend/ws/WSClient.ts:156-171`] |
| `queue_item.id` | server | stable per accepted op | UI rows |
| `seq` | server | stable per item | order |
| `revision` | server | bumps per mutation | two-tab CAS |
| `execution_id` | server | persisted; allocated once per promotion/intent transaction, never reused (§3.1) | pump idempotency key |
| `attempt_fence` | server | per lease | possibly-started marking |
| `targetToken` (wire) | server | opaque: boot ID + epoch + generation | client-held proof of *which* active turn it aims at (§2.3a) |
| active token (RAM) | server | Epoch + Generation ID + **call pointer** | interrupt CAS — the full `ActiveCallToken` triple, never serialized [TODAY `internal/agent/runtime/exec/mailbox/mailbox_flow.go:169-182`] |

### 1.3 Transcript model [PROPOSED — resolves the pending-row contradiction]

The user transcript row is inserted **once per execution**, at the
owned pre-provider boundary — in the same transaction as the
`attempt_fence`/possibly-started marker — never at enqueue admission, and
**never exposed in the transcript while pending**. Each `execution_id`
produces exactly one joined user message row (deterministic
`user_message_id = hash(execution_id)`), matching today's joined-send
visibility [TODAY `web/src/ui/chat/ChatInput/composer/ChatInput.tsx:249-255` join]. The original op payload
lives in `web_queue_items.payload_json`/`op_digest` (the operation record +
receipt); the execution outcome is separate (`execution_outcome` /
pump outcome). Because rows exist only from dispatch onward, a crash before
that boundary leaves **no transcript residue** and nothing to reconcile
away; a crash after it is covered by fence/marker reconciliation (§3.2).
The `Messages` store gains a "create with provided ID" parameter [PROPOSED —
today `CreateUserMessage` passes none, TODAY
`internal/agent/runtime/exec/sessionprompt/prompt_component.go:44-74`].

---

## 2. Protocol

New commands are added to **both** authorization tables and the work-mode
gate:

- class table (`sessionResolutionTable`): the two read commands
  (`queue_snapshot`, `queue_status`) as `read`, the five mutations
  (`queue_enqueue`, `queue_edit`, `queue_remove`, `queue_send`,
  `queue_retry`) as `work` [PROPOSED additions beside TODAY
  `internal/serve/server/apiauth/resolution.go:sessionResolutionTable`];
- scope table (`commandScopes`): reads ⇒ `read` scope; mutations ⇒ `run`
  scope [PROPOSED additions beside TODAY `internal/serve/server/hub/scope.go:commandScopes`] — the class
  and scope axes stay independent (§0.5), so a token with read-scope can
  snapshot but never mutate, exactly mirroring `list_sessions`/`load_messages`
  vs `send_message` today;
- `agentWorkCommands`: `queue_enqueue`, `queue_edit`, `queue_remove`,
  `queue_send`, `queue_retry` (they can start agent work / write text the
  model will read) — so the existing permission-mode gate
  (`MayAutoApprove`, listener `AllowAutoApprove`) applies unchanged
  [PROPOSED additions to TODAY `internal/serve/server/hub/scope.go:agentWorkCommands`]. **No queue
  auto-dispatch, admission, edit, retry or active-control path bypasses
  this**: WS-originated queue frames traverse the unchanged
  `AuthorizeIncoming` chain [TODAY `internal/serve/server/hub/scope.go:Client.AuthorizeIncoming`], and
  server-originated dispatch (the queue dispatcher promoting accepted
  items) is not a protocol frame at all — it acts only on work that was
  already authorized at admission time (§2.2, §4.6).
- new events `queue_state`, `queue_receipt`, `queue_execution`,
  `queue_hint` are session-scoped in `eventClasses` [PROPOSED additions to
  TODAY `internal/serve/server/hub/pin.go:24-40`]. No global unfiltered broadcast, ever. All v1
  frames traverse the real gate [TODAY
  `internal/serve/server/server/dispatch.go:44-63`].

### 2.0 Listeners and handshake [PROPOSED — resolves finding 3]

There are two real listener paths (§0.5); there is **one exact handshake
on both**, and the existing hello behavior is preserved unchanged:

**Handshake (identical for both listeners).** The client's very first
queue frame is a **`queue_snapshot` with top-level `queueProtocol: 1`
for one authorized session — a read-only probe**. The server replies
with the **correlated `queue_state`** for that session carrying
top-level `queueProtocol` (echoing the negotiated level) and
**capability bits** (`capNormal` for the idle durable path,
`capActive` for inject/interrupt modes). **No mutating `queue_*` frame
may be sent before this confirmation is received**; a client that sends
a mutation first has not negotiated. Once confirmed, negotiation is
sticky for the connection; every subsequent `queue_*` reply carries the
same `queueProtocol` field. If the server build predates v1, the probe is
an unknown command ⇒ typed error ⇒ the **never-negotiated client stays
legacy** — there is no downgrade-fallback path and no re-probing loop.

Hello plumbing is untouched: on the token listener the server still
sends its own `EventHello` immediately after upgrade [TODAY
`internal/serve/server/hub/gate.go:99-112`, actual write at `:107`],
and the UI listener still gets **no** hello; the queue handshake above
is a client-initiated, per-connection exchange layered on top, not a
replacement for either.

1. **Token listener**: existing `EventHello{protocol, tokenID, scopes}`
   [TODAY `internal/serve/server/hub/gate.go:99-112`], then the §2.0 probe/`queue_state`
   handshake on the first `queue_snapshot`.
2. **UI listener**: no server hello exists (§0.5), so the same
   §2.0 probe/`queue_state` handshake is the only negotiation; the
   correlated `queue_state{queueProtocol: 1, capabilities}` is the
   client's confirmation. Old-server unknown command ⇒ stay legacy
   (honest, no fallback).
3. **Pinned-token rules**: pinned tokens may call `queue_snapshot`/
   `queue_status` **only when the payload session equals the pin**
   (`ResolvePinnedCommand` field-match ⇒ 404 otherwise, [TODAY
   `internal/serve/server/apiauth/resolution.go:ResolvePinnedCommand`]); pinned tokens may **never**
   mutate — reads stay read-only for pinned principals by the class
   table. This plan additionally requires a **proposed pre-handler
   rule**: a pinned principal's `queue_*` mutation is refused with 403
   before the handler runs, even though plain `work` commands are
   normally allowed against the pinned session [PROPOSED hardening;
   precedent: batch-only refusal shape, TODAY
   `internal/serve/server/hub/scope.go:Client.AuthorizeIncoming`]. Rationale: queued mutations are durable
   cross-connection state, unlike the one-shot legacy sends the `work`
   class was sized for. **Enforcement timing**: this extra pinned-
   mutating-command refusal is deliberately **deferred to branch 4
   (wire activation)** — branch 2 only adds the classification entries
   so frames resolve through the unchanged authorization gates, with no
   handlers; until branch 4, a matching-session pinned `work`-class
   `queue_*` frame (if one could even be dispatched) would proceed
   exactly as a legacy `work` command does today. The batch-only and
   permission-mode gates themselves are **not** deferred: they already
   run inside `AuthorizeIncoming` before dispatch [TODAY
   `internal/serve/server/hub/scope.go:Client.AuthorizeIncoming`], so the moment the
   class entries land (branch 2) they apply to any `queue_*` frame
   fully, without live dispatch.
4. **Foreign sessions**: `RefuseForeignSession` runs before dispatch for
   every queue frame exactly as for legacy commands [TODAY
   `internal/serve/server/ws/wsapi/sessions.go:81-100`]; the UI is exempt, token clients are refused with
   "session not found" — unchanged.
5. **Read/work vs run scopes**: unchanged rule — reads need the `read`
   API scope, mutations the `run` scope plus the permission-mode gate;
   a `queue_snapshot` never arms auto-approval.

### 2.1 Frames

Requests: mutating commands (`queue_enqueue`, `queue_edit`,
`queue_remove`, `queue_send`, `queue_retry`) all carry `sessionID` and
`clientOpId`; CAS mutations additionally carry `expectRevision`; reads
(`queue_snapshot`, `queue_status`) carry only `sessionID` (+ query
parameters). The first v1 frame on a connection carries top-level
`queueProtocol: 1` (§2.0):

| Command | Payload | Semantics |
|---|---|---|
| `queue_snapshot` | `{sessionID}` (handshake: + `queueProtocol`) | full items list reply is `queue_state` (below) |
| `queue_status` | `{sessionID, clientOpIds[]}` | receipt status by op ID (reconnect settlement without payload replay) |
| `queue_enqueue` | `{sessionID, clientOpId, content, attachments:[{sha256?, fileName, mimeType, base64}]}` | admit one item |
| `queue_edit` | `{sessionID, clientOpId, itemId, expectRevision, content}` | CAS edit — refused `frozen` while the row is `leased/executing` (§3.3) |
| `queue_remove` | `{sessionID, clientOpId, itemId, expectRevision}` | CAS remove — refused `frozen` while the row is `leased/executing` (§3.3) |
| `queue_send` | `{sessionID, clientOpId, itemRefs:[{itemId, expectRevision}], draft:{content, attachments}, mode: idle\|inject\|interrupt, targetToken?}` | **atomic combined mutation**: CAS-validates the referenced items, folds draft + items into the execution (or targets the running generation); there is **no standalone destructive `take` over the wire** and **no fold of failed/ambiguous rows over the wire** — failed/ambiguous rows can only leave the queue via an explicit per-item retry op or remove |
| `queue_retry` | `{sessionID, clientOpId(new), itemId, expectRevision}` | explicit retry of a failed/uncertain item (or a known pre-marker terminal failure, §3.1) as a **separate op** creating a **new item with a fresh execution identity** (§3.1) |

Server → client events:

| Event | Payload |
|---|---|
| `queue_state` | `{sessionID, queueProtocol, capabilities:{capNormal, capActive}, snapshotEpoch, queueRevision, items:[id, seq, revision, state, actual text, attachment descriptors, executionId?, lastError?], activeTarget?}` — the only queue-list carrier and the handshake reply; `activeTarget` present only on **authorized session-scoped** delivery (§2.3a) |
| `queue_receipt` | `{sessionID, clientOpId, itemId, outcome, error?, queueRevision, queueProtocol}` |
| `queue_execution` | `{sessionID, executionId, state, items[], queueRevision}` |
| `queue_hint` | `{sessionID, queueRevision}` |

There are **no synthesized per-item delta events**; the server maintains a
small **monotonic per-session `queueRevision`** served only on that
session's authorized connections [TODAY
`internal/serve/server/apiauth/resolution.go:ResolvePinnedCommand`] attached to `queue_receipt`,
`queue_execution` and the lightweight `queue_hint`. Clients subscribe
implicitly by having an authorized session open; a hint with an unseen
revision ⇒ `queue_snapshot` (epoch check ⇒ full list); on reconnect,
`queue_status` by op IDs then snapshot; a **periodic recovery snapshot**
(low frequency, e.g. 60 s or on reconnect) bounds drift from lost hints.
Read vs work classes per §2 opening; both tables updated [PROPOSED
additions to TODAY `internal/serve/server/apiauth/resolution.go:sessionResolutionTable`;
`internal/serve/server/hub/scope.go:commandScopes`], so pinned views are
read-only; at activation, the §2.0.3 pre-handler rule, not the read/work
classification, refuses `queue_*` mutations with 403.

Concrete correlated examples [PROPOSED]: (0) handshake: client sends
`queue_snapshot{sessionID, queueProtocol: 1}` ⇒ server replies
`queue_state{sessionID, queueProtocol: 1,
capabilities:{capNormal: true, capActive: false}, snapshotEpoch,
queueRevision, items:[…], activeTarget?}` — confirmed, no writes
happened. (1) two tabs on one session: tab B
edits item 7 (`expectRevision 4`); tab A holds revision 4; server CAS
bumps revision to 5, replies `queue_receipt{clientOpId: B, outcome:
accepted, queueRevision: 1187, queueProtocol: 1}` and
`queue_hint{queueRevision: 1187}`; tab A,
seeing revision 1187 ≠ its last (1186), snapshots and re-renders — no
stale editor. (2) tab B sends a stale `queue_edit{expectRevision 3}` ⇒
typed `conflict` + `queue_hint` with the current revision; its editor must
refresh before retry. (3) reconnect: tab sends
`queue_status{opIds:[X,Y]}` ⇒ receipts `dispatched`/`accepted` ⇒ UI
converges without payload replay. Normal vs active capabilities:
`mode: idle` (step 2) vs `mode: inject|interrupt` with `targetToken`
(step 3) are negotiated separately — a v1 client may have normal-path
capability without active-control capability, and the server rejects
active modes when not negotiated. **No legacy matching to v1 accepted work
based on content**: an incoming legacy `send_message` whose text coincides
with a queued v1 item is processed as an independent legacy send — never
deduped, translated, or treated as fulfilling a v1 op; identity is only
ever the op ID + digest. Snapshot-over-delta (vs the hub replay ring
[TODAY `internal/serve/server/hub/client.go:20-23,72-86`], byte-budgeted and 1 MiB event-capped) is
a deliberate choice (§7.3). Attachment bytes never appear in any reply or
broadcast.

Versioning: the client probes with `queue_snapshot` + `queueProtocol: 1`
per §2.0; the correlated `queue_state` confirms and echoes. No
confirmation ⇒ legacy behavior only; an old server's unknown-command
reply means the client was **never negotiated** and stays legacy — there
is no downgrade fallback and no mid-session protocol switch. Step 2 is
opt-in but **usable end to end** by a real negotiating WS client — probe
→ `queue_state` confirmation → admission → receipt → pump dispatch →
execution → receipt settle — never unreachable scaffolding. There is
**no blanket automatic fallback**: it never silently re-routes accepted
work into legacy frames, and unresolved v1 ops are **never translated**
into legacy commands.

### 2.2 Dispatch: reusing the real pump, single producer

[PROPOSED] There is exactly one producer of durable pump rows: the queue
dispatcher, and its scope is exactly the **web-marked rows** — rows
created from accepted v1 `web_queue_items` (each carries a web-source
marker set in the admission transaction); legacy durable rows written by
`StartDetachedRun` and friends are invisible to it and remain driven by
the legacy pump unchanged. Eligibility is decided **by the pump's own
scan/admission path** via a dispatcher hook piggybacking on the pump's
periodic scan [TODAY `internal/session/run/sessionrun/run_queue_pump.go:39-69`]; a transactionally
scheduled typed-kick row is **deferred** (not part of any increment) and
never required for correctness — the scan cadence alone bounds latency.
Eligibility is never decided by websocket busy state, which is not
ownership. **Workspace scope vs
authorization are distinct**: the dispatcher's *eligibility scan* uses the
pump's workspace-scoped pending query pattern [TODAY
`internal/store/db/sql/run_queue.sql:115-134`] — a session is workable only by the process that
owns its workspace (`appOwnsSession`, the same predicate as
`RefuseForeignSession` [TODAY `internal/serve/server/ws/wsapi/sessions.go:81-100`]) — while the *client
authorization* for the frames that created the items was already enforced
at admission under the full gate (§2.0, §4.6). The pump never acquires the
OS session lock itself [TODAY `internal/session/run/sessionrun/run_queue_pump.go:29-35`]; it drives
execution through `Coordinator.Run`, which takes the lock on the normal
path. Mailbox ownership is not the WS's to grant: a session is eligible
when the mailbox is idle, with final eligibility authority at actual
ownership; a releasing mailbox is busy [TODAY
`internal/agent/runtime/exec/mailbox/mailbox_owner_queue.go:23-67`].

Dispatch has **two distinct phases** [PROPOSED]:

**Phase P — promotion (no side effects).** The pump's scan creates a typed
job for the session and **freezes the ready prefix** with one atomic
CAS transition (`pending → leased` guarded on `state = 'pending'` per item,
all-or-nothing across the prefix: if any head item is already mutated by a
racing edit/remove — CAS on `revision` in the same transaction — the prefix
shortens at that item and the rest stay `pending`): items → `leased` with a
fresh `attempt_fence`, a **persisted `execution_id` allocated once in
this transaction** (§3.1), and the pump row inserted with `execution_id` as
the idempotency key [TODAY `internal/store/db/sql/run_queue.sql:1-19`] — **no transcript row and
no possibly-started marker in this phase**. Once such a job is persisted,
the **frozen item set is pinned to it**: a racing edit/remove that cannot
join the prefix is rejected `frozen`; if the promotion transaction itself
conflicts (a head item mutated mid-CAS), the transaction **aborts and
rescans** — the next pass recomputes the ready prefix from the committed
state; the persisted job stays authoritative until the **atomic
unfreeze** (lease expiry/expiry-reset [TODAY
`internal/session/run/sessionrun/run_queue_lifecycle.go:156-188,210-230`] or executor crash before the
start marker) invalidates both the stale lease and its job together,
returning items to `pending` (§3.3). Promotion may happen even when
the mailbox is owned or releasing (`MbOwned`/`MbReleasing` — both land in
`Submit`'s queue branch, [TODAY `internal/agent/runtime/exec/mailbox/mailbox_owner_queue.go:23-67`]) with
**no penalty**: a busy session at promotion time simply runs the job after
the current era ends. Failures before the start marker are **retryable**:
lease lost / promotion tx failed ⇒ items return to `pending` on the next
eligibility pass (pre-marker unfreeze, §3.3), no residue.

**Phase E — execution (after real ownership).** Only after the executor —
via `Coordinator.Run` — holds **real mailbox ownership AND the OS session
lock** (both acquired inside `Run`/`RunSessionAgentCall`, never by the
pump [TODAY `internal/session/run/sessionrun/run_queue_pump.go:29-35`; `internal/app/app.go:64-96`;
`internal/session/run/sessionrun/run_queue_lifecycle.go:156-188,210-230`]) and **attachment
materialization has succeeded** (§4.2) does one atomic transaction: insert
the one joined user transcript row (deterministic `user_message_id`, §1.3),
set the possibly-started marker with the fence, then hand to the provider.
The persisted outcome of a web execution is recorded in
`execution_outcome` and is **independent of the generic pump ack** — a
missing/deleted pump row after the marker never changes a settled outcome,
and an ack failure alone never marks success.

**No-repeat gating of the coordinator's own retry machinery.** Today the
coordinator auto-retries transient provider errors: blind resend of the
same prompt when no content was produced, otherwise a stamped continuation
follow-up, bounded by `stream_stall_retries` [TODAY
`internal/agent/coordinator_run.go:492-515,527-586`]. For a web execution
(`execution_id` present on the call) both paths are **gated off after the
possibly-started marker**: the marker exists ⇒ no resend, no continuation
stamp, no rate-limit re-issue; the turn's outcome is settled once (done /
failed / uncertain) and any further attempt is an explicit user
`queue_retry` with a fresh execution identity (§3.1). Concretely: the
web coordinator path runs with an effective retry budget of zero for
marked executions — implemented as a web-execution branch around the
retry loop, not a global config change; `stream_stall_retries: 0`
remains available as a deploy-time belt for the same effect
(coordinator_run.go reads `opts.StreamStallRetries` [TODAY
`internal/agent/coordinator_run.go:527-537`]). Ordinary legacy semantics — including
drain-call single-attempt behavior [TODAY `internal/agent/coordinator_run.go:536-537`] —
are unchanged for non-web rows.

Web-specific policy is a **no-repeat policy**: once the start marker exists,
nothing ever re-executes — post-marker loss is `uncertain`, surfaced to the
UI, never a silent rerun or automatic retry (this deliberately **tightens**
the legacy pump's at-least-once semantics [TODAY
`internal/session/run/sessionrun/run_queue_pump.go:133-146`], which remain unchanged for non-web rows).

Failure boundaries [PROPOSED]: (i) admission tx fails ⇒ `failed` receipt,
nothing persisted; (ii) promotion/lease lost pre-marker ⇒ items stay
`pending`, retried on next eligibility; (iii) start marker present, lease
lost or turn outcome unrecorded ⇒ `uncertain`, never rerun (mapped from the
pump's own `ErrTurnCommitFailed` [TODAY `internal/session/run/sessionrun/run_queue_pump.go:133-146`]);
(iv) provider/tool crash mid-turn ⇒ outside the exactly-once guarantee
(§3.1), surfaced as `uncertain`. There is no second scheduler and no
storage→mailbox dual write: the mailbox never sees a web item except through
the pump's real handoff [TODAY `internal/agent/runtime/exec/mailbox/mailbox_owner_queue.go:23-67`].

### 2.3a Target tokens: issuance, delivery, invalidation, reconnect [PROPOSED — resolves finding 1]

The active-control token exists in two forms with one authoritative source:

- **In-memory full token** (`ActiveCallToken`: Epoch + Generation ID +
  `Call` pointer) lives **only in the executor's RAM**; the `Call` pointer
  is never serialized [TODAY `internal/agent/runtime/exec/mailbox/mailbox_flow.go:169-182` for the exact CAS;
  `:243-263` for why durable calls are skipped].
- **Opaque wire token** (`targetToken`) = `bootID + epoch + generationID`
  only — no pointer, no capability beyond "aim at this turn". A stale or
  forged wire token can at worst fail the exact CAS; it never grants
  anything.

**Issuance.** The executor that holds ownership publishes the wire token
into a session-scoped, boot-scoped registry (RAM, rebuilt empty on every
boot) **on every ownership transition**: idle→owned, and on every
generation advance within an owned era. From the registry it is served
**only inside an authorized session snapshot/reply**: the `activeTarget`
field of `queue_snapshot` replies and `queue_state` events (§2.1). It is
never broadcast globally, never included in `queue_hint`, never logged.
A client that did not receive a snapshot since the last generation
advance simply has no token and cannot issue active-mode commands —
honest absence, not guessing.

**Validation.** `queue_send{mode: inject|interrupt, targetToken}` is
validated server-side by exact reconstruction: the executor holding the
session runs the full triple CAS (`InterruptAndReplaceIfCurrent`-shaped,
[TODAY `internal/agent/runtime/exec/mailbox/mailbox_flow.go:169-182`]) or the fenced generation consume
(§2.3b); boot ID, epoch, generation **and** the RAM `Call` pointer must
all match. A mismatched token is a precise typed reject — never a
best-effort cancel. **Process honesty:** the server issues tokens only
for generations **live in this process** — a `targetToken` is a
session-bound opaque handle plus a liveness/generation hint (or full
snapshot) valid only against the executor that owns the mailbox **in the
issuing process**; the client must **revalidate on every use** via the
exact CAS. If ownership moved to a different process, the token simply fails the
CAS — there is no magic cross-process delivery; the outcome is
the typed stale-token reject or an `uncertain` reconciliation, never an
implied remote reach.

**Invalidation.** The registry entry is invalidated (and any cached client
token becomes stale) on: generation advance, mailbox release, process
shutdown, and session deletion. There is no expiry timer; staleness is
detectable only by exact CAS, which is the point.

**Reconnect.** After reconnect the client re-snapshots; a new
`activeTarget` (same or advanced generation) is served like any other
snapshot content. Old tokens from the previous connection remain
valid-if-still-current (they are validated by CAS, not by connection), but
the client is told the current one and must use it.

**Separating "gone" from "unknown"** (step 3, §2.3b): a generation
deterministically stale **before** the signal/consume window (CAS refuses:
wrong epoch or generation at signal time) ⇒ `expired`, queue items
**kept**, no transcript row. Absence of durable confirmation **after** the
signal was sent ⇒ `uncertain` on any boot — it never proves the
cancellation/consume did not happen; never auto-run, never auto-retry.

### 2.3b Active-control contracts (step 3)

**Interrupt — durable priority job + exact-token cancellation; never a
duplicate mailbox replacement.** The volatile `Replacement` slot skips
durable calls and silently overwrites earlier replacements [TODAY
`internal/agent/runtime/exec/mailbox/mailbox_flow.go:243-263`]. Contract:

1. One web_queue transaction: the referenced items take a
   **reservation** via the same atomic `pending → leased` freeze CAS as
   §2.2 Phase P — never a terminal `canceled`/`dispatched` state before
   confirmation, which would contradict the §3.3 freeze line — and the
   transaction writes a durable priority **intent** row that is
   **nonrunnable until confirmed**: it carries only the **opaque serialized token** — boot
   ID + epoch + generation ID (§2.3a) — never the `Call` pointer, which
   stays **RAM-only** on the executor that snapshotted it and is never
   serialized to SQLite [PROPOSED; the full triple exists in RAM — TODAY
   `internal/agent/runtime/exec/mailbox/mailbox_flow.go:169-182`]. Record the receipt `accepted`. Commit
   **outside `mb.Mu`** (no locks over IO).
2. After commit, attempt the exact cancel using the RAM-side full token
   (`InterruptAndReplaceIfCurrent`-shaped, [PROPOSED use of TODAY
   `internal/agent/runtime/exec/mailbox/mailbox_flow.go:169-182`]). Only when the exact cancel is
   **confirmed** does the durable intent become **ready** (runnable —
   and it is admitted only then; an unready intent is never run); only
   at that confirmation are the reserved items marked `canceled` (the
   declared §1.1 state — no new `canceled-priority` state is
   introduced), the receipt settles `dispatched`, and the confirmed
   priority job is dispatched later by the dispatcher.
   Deterministically stale before the signal (wrong epoch/generation at
   CAS time) ⇒ precise reject `expired{reason: generation_gone}`, the
   reservation is **released — items restored to their prior states,
   the retained draft stays recoverable** (receipt `expired`) — a
   stale snapshot never cancels a newer turn and never loses the
   work; a lost reply never reinjects.
3. Crash window between intent commit and confirmed cancel (the signal
   window): the intent is **held ambiguous** — reconciliation classifies
   via the (RAM-only, boot-scoped) generation state: same boot and
   generation gone ⇒ the cancel outcome is unknown ⇒ items `uncertain`,
   intent never auto-runs. The absence of durable confirmation after the
   signal window is **uncertain on any boot** — it never proves the
   cancellation did not happen; a generation deterministically stale
   **before** the signal window keeps the items, receipt
   `expired{reason: generation_gone}` (§2.3a).
4. Priority above the mailbox's next call is **decided: next eligible
   durable admission** — the confirmed priority job is admitted as the
   session's next `EnqueueRunQueueEntry` by the dispatcher, without
   preempting an already-admitted call; the drain-ordering alternative is
   dropped. No invisible preemption.

**Inject — per-generation durable reservation recognized by the real
consumer; no durable+volatile duplicate.** `InjectIfBusy` records only
`AfterGenID` in RAM [TODAY `internal/agent/runtime/exec/mailbox/mailbox_flow.go:56-67`]; `CreateUserMessage`
accepts no caller ID [TODAY `internal/agent/runtime/exec/sessionprompt/prompt_component.go:44-74`]. Contract:

1. The handler commits the exact boot/epoch/generation **intent** in one
   transaction with **no transcript row**; the same transaction
   **atomically retains the draft payload and reserves the item refs**
   (the referenced items are marked reserved so the dispatcher cannot
   promote them mid-inject); on any non-consumed release (expired,
   rejected, generation gone) the release restores the reserved items to
   their prior states and drops the reservation. It may record a mailbox
   hint, but the durable intent row remains the authoritative record.
   Commit **outside `mb.Mu`**.
2. The real consumer's `PrepareStep` for the exact generation token
   **transactionally consumes** the intent and **inserts the deterministic
   transcript row plus the possibly-started marker**, then splices the
   message through the **existing step-splice machinery** — collected into
   `stepSplices` at this step's boundary and carried forward via
   `carriedSplices` so it stays visible at every later step of the same
   turn — **never by appending to `prepared.Messages` per step** [TODAY
   `internal/agent/agent_turn_step.go:77-88,140-148`], and never duplicating normal
   history.
3. **Expired before consumption** (generation gone before the fenced
   transaction; §2.3a "gone" case — the same `expired{reason:
   generation_gone}` outcome as a stale interrupt) ⇒ receipt `expired`,
   reserved items **restored**, **no transcript row** — the model is
   explicitly **not guaranteed** to have seen it.
4. **After the marker** with an unknown outcome ⇒ `uncertain`, persisted,
   **never auto-replayed**.

---

## 3. Exactly-once, reconnect, two tabs, restart

### 3.1 Scope of exactly-once [PROPOSED]

Guaranteed: (a) accepted logical mutation (admission, via
`UNIQUE(session_id, client_op_id)` + transaction); (b) queue consumption
(aggregate dispatch, via `execution_id` idempotency + fence); (c) user
transcript insertion (one deterministic row per execution at the owned
pre-provider boundary, §1.3). **Not** guaranteed: external provider/tool
effects across crashes — those are conservative-surfaced (`uncertain`,
explicit user retry as a separate op), never auto-retried.

**Per-mutation digest + replay-before-CAS** [PROPOSED — resolves finding
4]. Every mutating op (`queue_enqueue`, `queue_edit`, `queue_remove`,
`queue_send`, `queue_retry`) computes a **canonical digest** of its
payload (stable field order). Included: **command kind**, the exact
`expectRevision` values (per item), `mode` and `targetToken`, the
**ordered** item refs, text content, and attachment metadata (fileName,
mimeType) with the **decoded, verified sha256** of each attachment.
Excluded: envelope-only fields (`clientOpId`, frame `id`) — but never
an expected revision, which is part of the operation's meaning. Retry
digests are stable and distinct: a `queue_retry`'s digest covers **only
the canonical request fields** (command kind, item ID,
`expectRevision`) — never the item's current mutable payload read back
from the store — and is independent of any `attempt_fence` or
`execution_id`. At admission the digest is
stored in the receipt (`web_queue_ops.op_digest`) and, for enqueues, in
the item. A replayed or retried op is resolved **before any CAS or state
check**: (1) receipt lookup by `(session_id, client_op_id)`; (2) digest
match ⇒ settle from the receipt exactly as the original attempt would
have; (3) digest mismatch ⇒ `failed{reason: op_mismatch}` — the same ID
with different content is never silently accepted (an attacker-or-bug
reusing an op ID cannot mutate a different payload). Only a **new**
`clientOpId` with its own digest can perform new work.

**Retry creates a fresh execution identity** [PROPOSED]. `queue_retry`
takes a **new** `clientOpId` and creates a **new queue item** with a
**fresh `seq`** carrying no old execution identity; the **new**
`execution_id` and **new** `attempt_fence` are allocated in the retry
item's own promotion (or intent) transaction — never derived from, and
never reusing, the failed execution's identity, so a zombie lease from
the old execution can never re-enter a new one; the old `execution_id`
is retired. Aggregate semantics: every aggregate execution's
`execution_id` is a persisted identity allocated once in its promotion
transaction (§2.2 Phase P); a retry re-aggregates under the new
identity. Pre-marker retries (lease lost before the start marker) are
**not** user retries: the dispatcher itself returns items to `pending`
under the *same* accepted items and receipts (nothing user-visible
happened), and the next promotion allocates the fresh identity —
user-facing `queue_retry` exists for `failed|uncertain` post-marker
outcomes **and** for a known pre-marker terminal failure (e.g.
attachment materialization failure, §4.2, which settles the item
`failed` without a possibly-started marker).

Mechanics: admission is `INSERT ... ON CONFLICT DO NOTHING` (pattern proven
[TODAY `internal/store/db/sql/run_queue.sql:1-19`]); a reconnecting client replaying the same
`clientOpId` gets the original item + receipt, never a second item. An op
replayed after its state became `failed`/`uncertain` is answered from the
receipt (`failed`/`uncertain`) — a retry requires `queue_retry` with a
**new** `clientOpId`. Offline pending: the client retains the draft and the
op ID; when payload is known (enqueued or retained locally) it replays the
same op and is settled from the receipt — the replay is **not** reported
`accepted` and is **not** an implicit fresh enqueue. Delivery uses no text
matching, no pong-based ack, no ack-as-delivery; receipts are published
**after** commit (post-commit publish step). The legacy unconfirmed-banner
problem — manual resend-as-`send_message` or dismiss with the risk of
duplicates [TODAY `web/src/ui/chat/ChatInput/banners/UnconfirmedBanner.tsx:14-53,75-85`;
`web/src/backend/ws/DeliveryWatch.ts:66-106`] — disappears for v1 because the receipt, not a
pong, settles state and the op ID makes resend idempotent.

### 3.2 Restart [PROPOSED]

Startup reconciliation per session over `leased` (promoted, phase P)
and `executing`/post-marker items (phase E, §2.2): reconcile
(1) lease/fence, (2) possibly-started marker, (3) transcript row presence
(`user_message_id`), (4) pump row outcome **and the persisted
`execution_outcome` (which wins over the generic pump ack)** — settle to
`done | failed | uncertain | pending`; `pending` (retryable, phase P only)
only if never marked possibly-started.

### 3.3 Frozen rows: the pending→leased freeze line [PROPOSED — resolves finding 2]

An item stops being mutable **at the atomic `pending → leased` CAS**
(§2.2 Phase P), not at admission and not at execution start:

- **Atomic freeze**: the promotion transaction flips the whole ready
  prefix `pending → leased` in one CAS per item plus one all-or-nothing
  commit; a concurrent `queue_edit`/`queue_remove` holding
  `expectRevision` either lands before the freeze (row still `pending`,
  CAS on `revision` wins, prefix re-computed next scan) or after the
  freeze (row `leased` ⇒ typed `frozen` reject + fresh
  `queue_hint`/snapshot; per §1.1 a `conflict` is answered from the
  in-transaction CAS check and **persists no receipt**).
- **Queued-but-frozen UX**: the drawer renders leased/frozen rows as
  visibly locked (dispatching…), still **readable** in snapshots; no
  client may edit, remove, or inject them; a rejected mutation is shown
  with the typed reason, never silently dropped.
- **No edit/remove/inject of leased rows**: the server enforces it —
  mutation handlers check `state ∈ {leased, executing}` first (after the
  receipt/digest resolution of §3.1, which still settles duplicates even
  on frozen rows) and refuse with `frozen`; `queue_send` item refs
  CAS-validate against `pending` only. Inject of a leased-but-not-started
  item is meaningless (it is already inside the aggregate) and is refused.
- **Pre-marker unfreeze**: while no possibly-started marker exists, loss
  of the lease (lease expiry, promotion tx failure, executor crash before
  Phase E) unfreezes deterministically: the old pump job and its fence
  are invalidated together, rows return to `pending` with the old
  `execution_id` retired and `attempt_fence` superseded (§3.1) — the
  same accepted items and receipts are preserved — and
  become editable/removable again on the next eligibility pass — the same
  rule startup reconciliation applies (§3.2). After the start marker the
  row is no longer a queue row in any user-actionable sense: outcomes are
  `done | failed | uncertain`; both `failed` and `uncertain` are
  actionable — `queue_retry` (new identity) or `queue_remove` — and
  only `done` is terminal.

### 3.4 Two tabs and CAS [PROPOSED]

Every mutation carries `expectRevision` (items) — `revision` is the CAS
counter, `seq` the stable order (§1.2); mismatch ⇒ typed `conflict` plus a
fresh `queue_state`; the loser refreshes, never overwrites. Both tabs
authorize identically [TODAY `internal/serve/server/apiauth/resolution.go:109-125`]. Session
deletion cascades `web_queue_items` and emits a final empty `queue_state`
before the client's existing deletion reconciliation [TODAY
`web/src/app/useWS.ts:274-282,348`].

---

## 4. Attachments, limits, fold policy

### 4.1 Budgets [PROPOSED]

Server hard cap stays 20 MiB per frame [TODAY `internal/serve/server/hub/client.go:20`,
`internal/serve/server/hub/gate.go:195`]; browser estimator stays 19 MiB [TODAY
`web/src/domain/attachmentLimit/MAX_ATTACHMENT_PAYLOAD_BYTES.ts:2`]. **The same legal inline base64 frame
shape stays valid throughout step 2** — no new chunk protocol, no divergent
4 MiB/20 MiB regime. Caps: 10 attachments per item; 64 pending items per
session; staged-but-uncommitted blob bytes per session bounded (16 MiB) with
a 10-minute expiry.

### 4.2 Storage [PROPOSED]

Transactional, bounded, **decoded** SQLite BLOBs in `web_queue_blobs`
(no base64 duplication on the server, no filesystem blob store): write
`staged` row + decode within a size-bounded transaction; admission commits
the referenced blobs `staged → committed` and links them into
`payload_json` descriptors in the same transaction. **Blob GC is
reference-aware and bounded** [PROPOSED]: staged rows expire after 10
minutes (sweeper deletes only unreferenced `staged` rows); committed rows
are deleted only when their owning item is **removed/purged** (session
deletion cascades) — never because history aged out; the sweeper never
deletes a committed blob referenced by a live or retryable item
(`pending | leased | executing | failed | uncertain`) or by a receipt-
covered mutation, and never deletes a materialized file while any
history-dependent outcome (a settled receipt or `execution_outcome`)
still needs to be explainable. Committed-blob growth for live items is
bounded by the per-session pending/byte quotas (§4.1) plus
reference-aware GC, not by evicting settled history. On dispatch,
**file materialization** reproduces today's semantics: deterministic
`<dataDir>/attachments/` paths, write-rename, and the prompt path suffix
exactly as [TODAY `internal/serve/server/ws/wsapi/agent.go:201-211`]; materialization failure is
atomic (execution not started; items → `failed` with typed error, matching
today's hard-error behavior [TODAY `internal/serve/server/ws/wsapi/agent.go:206-209`]); materialized files
are cleaned when their items are removed/failed past the drain window.
Attachment identity: `sha256` + fileName + mimeType; same-sha256 blobs are
deduped within a session; byte/order composition preserved; no user paths
from the client; bytes never in replies.

### 4.3 Fold policy (decided) [PROPOSED]

Fold semantics are **eligible rows only**: the combined
`queue_send` fold and the automatic idle aggregate both exclude
`failed | uncertain | canceled` rows — never mixing failed or ambiguous work
into a clean turn. This deliberately corrects today's composer fold, which
includes all rows [TODAY `web/src/ui/chat/ChatInput/composer/foldQueuedDraft.ts:36-51`], aligning it with
`dequeueAll`'s sendable-only drain [TODAY
`web/src/state/transcript/QueueCarburetor.ts:102-119`]. A failed/uncertain row leaves the queue only
via explicit `queue_retry` (new op) or `queue_remove`. There is **no
standalone destructive take over the wire**: taking is folded into the atomic
`queue_send` (item refs + CAS + draft + mode + optional running-generation
target), so a take cannot lose work between CAS and dispatch.

### 4.4 Ready-prefix aggregation [PROPOSED]

The dispatcher picks the consecutive-from-head ready prefix under budget,
preserving first-in order and today's joined text + ordered attachments
[TODAY `web/src/state/transcript/QueueCarburetor.ts:102-119`; `web/src/ui/chat/ChatInput/composer/ChatInput.tsx:249-255`]. One
aggregate = one `execution_id` = one joined transcript row (§1.3), per-item
receipts preserved.

### 4.5 Snapshot size, auth and deletion (cross-cutting) [PROPOSED]

The snapshot is the only queue-list carrier, so its size needs an
explicit budget, not a row count (a row count is not a bound: e.g. 200
rows of maximum-length text exceeds any frame budget). [PROPOSED]: the
snapshot carries a **versioned, byte-capped pagination scheme** —
the
**full actionable list is assembled by paging all queue rows at a
stable revision** (the `snapshotEpoch` + `queueRevision` pair is pinned
across the pages of one logical snapshot; a changed revision invalidates
the page token and the client restarts the paging) — the server never
claims that all rows, an unbounded set, fit one frame. `done`-state
settled rows are paginated newest-first within a configurable byte
budget per page, each page carrying `{pageToken, hasMore}` for cursor
continuation, with a `summary` object (counts by state) alongside;
full history remains `queue_status`-queryable by op ID. The actionable
guarantee — every non-`done` row, plus `failed`/`uncertain` awaiting
retry, is reachable in the paged set — holds regardless of pagination
depth. Snapshot auth: reads are `read`-class/`read`-scope (§2.0.5) and
pinned-session-gated (§2.0.3). Deletion: session deletion cascades items,
receipts and blobs (`ON DELETE CASCADE`, §1.1), emits one final empty
`queue_state` to attached authorized sessions (§3.4); after the
cascade, any queue read or mutation for that session is answered from
the deletion tombstone or a typed `not found` — no outcome (including
for an in-flight execution) is claimed as settled for its items; the
turn already started cannot be un-started (§3.1 non-goal).

### 4.6 Authorization of server-side dispatch [PROPOSED]

The dispatcher and pump are **server-internal actors on already-authorized
work**: they never issue or relay WS frames, so there is no permission-mode
(`AllowAutoApprove`) or scope surface to bypass — the only way work enters
the queue is an authorized WS mutation (§2.0) or an operator/CLI path that
already holds the session. Re-verification at dispatch is the workspace/
ownership predicate (`appOwnsSession`-equivalent, §2.2), not a re-run of
token auth. Admin operators can inspect the queue via the same read-class
commands under their own scopes.

---

## 5. The five increments

### 5.1 Step 1 — UI honesty for local/unaccepted messages (frontend only)

The drawer and composer say plainly that queued messages are tab-local and
unaccepted: offline/failure banner on the drawer, and a `beforeunload`
warning when `queueCarburetor` is non-empty for any session [PROPOSED;
uses TODAY `web/src/state/transcript/QueueCarburetor.ts:195-205`]. No protocol change; all legacy
operations keep stable behavior and stable coverage.

- **Public entry**: drawer render + app-root `beforeunload` hook, driven by
  existing `queueCarburetor` state [TODAY `web/src/state/transcript/queue.ts:3-5`].
- **Failing test before behavior**: real browser, offline, queue a message ⇒
  assert banner + warning exist; fails today (no banner).
- **Mutation oracle**: dismiss the warning and observe the **actual**
  busy→idle run — the queued message really flushes through the legacy idle
  path [TODAY `web/src/app/useWS.ts:567-573`; `web/src/actions/queue/flushQueuedMessagesOnIdle.ts:28-36`] —
  exactly once, at the moment the turn finishes. (Not a simulated refresh
  count; the oracle is the real flush.)
- **Positive**: banner when socket down; warning registered iff queue
  non-empty; drawer actions still call the same actions [TODAY
  `web/src/ui/chat/Chat/queue/QueuedMessageItem.tsx` send/remove actions, per §0.1].
- **Negative**: no wire changes (capture frames: legacy types only); no new
  store.
- **Gate**: real browser + real WS against real app/SQLite; provider
  external-fake gated; no hand-called handler/pump.
- **Release/rollback**: presentation-only; revert commit; no migration.

### 5.2 Step 2 — Opt-in real WS v1 durable normal path (no UI cutover)

Ships: `queue_snapshot`, `queue_enqueue`, `queue_edit`, `queue_remove`,
**`queue_status`, `queue_retry`**, and `queue_send(mode: idle)` + real
execution via §2.2, §1 data model, §3.1–3.3, §4 — **`queue_status` and
`queue_retry` are part of step 2, not later** — the status command is what
makes reconnect settlement (§3.1) testable, and `queue_retry` is what makes
`failed|uncertain` outcomes actionable instead of terminal.

- **Public entry**: seven commands in `Dispatch` [TODAY
  `internal/serve/server/ws/wsapi/dispatch.go:11-24`]; both auth tables + `agentWorkCommands` (§2);
  additive migration (§1).
- **Failing test before behavior**: negotiate v1 → enqueue (`clientOpId X`)
  → SIGKILL server → restart → snapshot returns the item → turn executes
  with the deterministic joined row. Fails pre-feature at negotiation.
- **Duplicate/replay tests (the hard ones)**: (a) **lost ack after commit**:
  server commits admission then the reply is dropped — client replays the
  same op ⇒ same item, one transcript row when executed; (b) **duplicate
  after execution deleted its pump row**: the pump row was acked/deleted
  [TODAY `internal/store/db/sql/run_queue.sql:47-113`], the receipt remains — replay settles from
  the receipt, no second execution, no second pump row; (c) **digest
  mismatch**: same `clientOpId`, different payload ⇒ `failed{reason:
  op_mismatch}`, no row change; (d) **retry identity**: `queue_retry` after
  `failed` ⇒ new `execution_id`/`attempt_fence`, old one retired, exactly
  one new transcript row on execution.
- **Transient-provider no-repeat test**: a web execution whose provider
  call fails with a transient error (stream stall / 5xx) — which today
  triggers the coordinator's resend-or-continuation retry [TODAY
  `internal/agent/coordinator_run.go:492-515,527-586`] — must settle **once** (`failed`
  or `uncertain`, per marker state) with **zero** additional provider
  calls; run the same scenario for a legacy (non-web) call and assert the
  retry still happens, proving the gate is web-scoped. Include a
  `stream_stall_retries` config variant (explicit 0) to show the gate does
  not depend on the config alone.
- **Mutation oracles by disabling**: run the suite twice — once with
  receipts disabled, once with the fence disabled — each run must **fail**
  (duplicate items / duplicate transcript rows / rerun), proving the
  mechanism each guard provides. Also assert **no provider start while
  busy**: a dispatch while the mailbox is owned [TODAY
  `internal/agent/runtime/exec/mailbox/mailbox_owner_queue.go:23-67`] produces zero provider calls.
- **Positive**: duplicate enqueue ⇒ one item, one receipt, one joined row;
  restart reconciliation matrix; CAS edit/remove accepted; `queue_status`
  settles reconnect; work-class auth denies pinned foreign-session ops
  [TODAY `internal/serve/server/apiauth/resolution.go:109-125`]; read commands pass with read-scope
  tokens, mutations refused without `run` scope + permission mode (§2).
- **Negative**: unknown old op ID (post-cap refusal path) cannot recreate
  work; > 20 MiB frame rejected [TODAY `internal/serve/server/hub/client.go:20`]; no `queue_*`
  event crosses sessions; two dispatcher processes race the same prefix ⇒
  exactly one pump row (unique `execution_id`); queued-but-frozen rows
  refuse edit/remove with `frozen` (§3.3).
- **Gate**: real app + SQLite + mailbox + pump; real browser WS for wire
  tests; provider external-fake gated; fault injection on dispatch tx and
  lease loss.
- **Release/rollback**: server flag default off; no negotiation ⇒ legacy;
  rollback = disable **new v1 admission only** — already-accepted items stay
  accessible and drain to completion through the dispatcher; no orphan
  tables; migration additive.

### 5.3 Step 3 — Targeted inject + interrupt (still no UI cutover)

Ships `queue_send(mode: inject|interrupt)` per §2.3a–2.3b exactly:
`targetToken` issued in authorized snapshots/replies, validated by exact
CAS, invalidated on ownership transitions (§2.3a); durable priority job +
exact-token cancellation for interrupt (never a duplicate mailbox
replacement); per-generation durable reservation + fenced consume/insert
drain via the real `stepSplices`/`carriedSplices` path for inject; RAM-only
Call pointer, boot-scoped opaque token; `expired` (items kept) vs
`uncertain` (never repeated) distinctions; durable priority intent recorded
before cancel and runnable only after confirmed cancel.

- **Public entry**: command in the dispatch table; coordinator bridge to the
  mailbox primitives [TODAY `internal/agent/runtime/exec/mailbox/mailbox_flow.go:169-182,56-88`].
- **Failing test**: inject with a stale full-token triple returns
  `expired{reason: generation_gone}` and never merges into the newer turn;
  inject with a valid token splices at the next PrepareStep via the
  carried-splice path.
- **Mutation oracle**: after the frame, exactly one of {target turn's
  prepared messages gained the inject | durable priority job exists} and
  `web_queue_ops.outcome ∈ {dispatched, uncertain, expired}`.
- **Positive**: interrupt with no live token (session idle) is typed-refused
  — **no automatic idle downgrade to a durable enqueue**; serialization
  refusals propagate typed [TODAY `internal/agent/runtime/interrupt/send.go:102-136`]; crash
  between priority record and CAS ⇒ `uncertain`, job survives; token
  advance mid-editor ⇒ next snapshot carries the new `activeTarget`.
- **Negative**: no second mailbox `Replacement` row is ever written for a
  web interrupt [contrast TODAY `internal/agent/runtime/exec/mailbox/mailbox_flow.go:243-263`]; no
  durable+volatile double-splice of an inject; stale token never cancels a
  newer turn; expired injects never re-splice; inject splices appear at
  every later step of the turn exactly once (`carriedSplices` semantics,
  [TODAY `internal/agent/agent_turn_step.go:77-88`]).
- **Gate**: step-2 gate + real concurrency (inject racing turn completion,
  interrupt racing release [TODAY `internal/agent/runtime/exec/mailbox/mailbox_flow.go:230ff`]).
- **Release/rollback**: negotiation-keyed protocol extension; rollback =
  reject the new mode (idle mode unaffected).

### 5.4 Step 4 — Full UI cutover (composer + drawer together), gated on tracked legacy work

Negotiation-gated atomic cutover of composer [TODAY
`web/src/ui/chat/ChatInput/composer/ChatInput.tsx:229-381,713-788`] and drawer [TODAY
`web/src/ui/chat/Chat/queue/QueuedMessageItem.tsx`] to v1; two-tab CAS; reconnect via status+snapshot;
**no idle-drain for server-owned sessions** — the client's
`agent_busy=false` flush trigger is removed for negotiated sessions [TODAY
`web/src/app/useWS.ts:567-573`]; never re-sends accepted v1 mutations as legacy frames;
**the drawer UI is preserved, not deleted** — it re-renders from
`queue_state` instead of `queueCarburetor` (same components, same
positions/errors [TODAY `web/src/ui/chat/Chat/queue/QueueSection.tsx:22-46`]). Fold policy = eligible
rows only (§4.3).

**Tab-local drain rule (pre-cutover safety)** [PROPOSED — resolves the
"also" finding]. Before a session's UI cutover activates, the tab's
held-back legacy state must be drained **safely**:

- **No silent import**: legacy tab-local rows are **never** imported into
  `web_queue_items` automatically. Cutover per session happens only when
  the legacy queue for that session is empty.
- **Drain is drain, not resend-through-a-new-door**: both existing legacy
  idle-flush sites — the `agent_busy=false` handler [TODAY
  `web/src/app/useWS.ts:567-573`] and the sessions-list turn-state flush
  (`applyTurnStates` [TODAY `web/src/app/useWS.ts:317-324`, flush at `:322`]) — are
  allowed to finish their normal combined sends —
  preserving today's reconnect ordering, where parked outbox frames flush
  **before** `_connected` housekeeping [TODAY `web/src/backend/ws/WSClient.ts:37-43`] — and
  the cutover handshake waits for that flush to settle. A row that cannot
  flush (`rejected|ambiguous`, `DeliveryWatch`-unconfirmed, or parked in
  the offline outbox) **blocks cutover** for that session: the UI shows
  "resolve queued/unconfirmed messages to switch", with the existing
  per-row retry/remove actions [TODAY `web/src/ui/chat/ChatInput/banners/UnconfirmedBanner.tsx:14-53`] as
  the resolution path.
- **No resend, no duplication**: cutover never re-issues a legacy frame
  that already left the tab as a v1 op and vice versa; the tracked-legacy
  gate (below) is the mechanism.
- **Tracked legacy work**: the client tracks, per session, the full
  legacy set — **parked** (offline outbox), **in-flight** (sent, awaiting
  settlement), **unconfirmed** (`deliveryCarburetor`; note a pong does
  **not** settle — only `completed | queued | injected` statuses do
  [TODAY `web/src/backend/ws/DeliveryWatch.ts:66-106`]), and **tab-local queued rows**
  (`queueCarburetor`, incl. retained `failureState` rows); cutover is
  offered only when that whole set is empty. Server-side there is no equivalent marker needed — legacy sends
  are independent of v1 by §2.1's no-content-matching rule.
- **Non-negotiated clients**: keep today's behavior byte-identical — no
  new banners, no forced drains, legacy flush ordering untouched.
- **Rollback**: disabling the client flag restores the legacy queue as a
  fully working path (§ compatibility below); any session that never
  cut over is untouched by definition.

- **Public entry**: composer + drawer data-source swap [selection plumbing
  precedent — TODAY `Chat.tsx:76-79`].
- **Failing test (real sockets, two real tabs)**: tab A edits an item, tab B
  sends a stale `expectRevision` mutation over its real socket and observes
  the typed `conflict` + a pending stale reply that settles
  `conflict` (not silently applied) — fails pre-cutover.
- **Mutation oracle**: after a cutover send, `queueCarburetor`'s table for
  the session is empty and `web_queue_items` holds the row — one source of
  truth, verified on both sides.
- **Positive**: busy send ⇒ server receipt; offline enqueue works via
  retained draft + same-op replay on reconnect (§3.1); an interrupt fold
  is **one combined op** (one `queue_send{mode: interrupt}` per fold,
  never one op per row); Enter/IME, attachment pick/drop/paste preserved
  [TODAY `web/src/ui/chat/ChatInput/composer/ChatInput.tsx:655-699,741-788`].
- **Negative**: negotiated sessions never emit legacy idle flushes; legacy
  `send_message` for an accepted op is rejected client-side; unresolved v1
  ops never translated to legacy on downgrade; no blanket auto-fallback;
  cutover refused while parked, in-flight, unconfirmed, or tab-local
  legacy work exists (drain rule).
- **Compatibility/rollback**: legacy commands remain [TODAY
  `internal/serve/server/ws/wsapi/dispatch.go:11-24`]; rollback = client flag off; accepted v1 items stay
  server-side and drain (admission disabled only); the local queue is
  restored as a working legacy workflow.
- **Gate**: real browser ×2 + real WS + real server; forced reconnects;
  provider external-fake.
- **Release gate**: staged per-origin rollout; auto-disable if
  receipt-`uncertain` rate exceeds threshold.

### 5.5 Step 5 — Retire the local queue; harden operability

After the compatibility/drain window: delete
`web/src/state/transcript/QueueCarburetor.ts`, `queue.ts`,
`web/src/actions/queue/*` [TODAY files verified] and the legacy-only drawer
plumbing (UI visual behavior already migrated in 5.4); sessions with
pending legacy items get a one-time forced drain prompt. Legacy wire
commands are **kept** for other clients [TODAY `internal/serve/server/apiauth/resolution.go:68-73`].

- **Public entry**: module deletion + dispatcher stability.
- **Mutation oracle (real handlers)**: **deletion** — session deleted while
  dispatching ⇒ cascade leaves zero `web_queue_items`/blobs rows, the
  in-flight turn settles, the final empty `queue_state` reaches both tabs;
  **pressure** — 100k lifetime cap + 64 pending + blob bounds enforced under
  concurrent load with typed `quota_limited` errors (and `queue_remove`
  still honored on reserved capacity) with no unbounded growth.
- **Positive**: cold-start reconciliation covers all outcome classes;
  quota enforcement typed; legacy client flows byte-identical.
- **Negative**: no legacy frame re-sends a v1 op; the sweeper never deletes
  a committed blob referenced by a live item (§4.2); pump work/run
  priorities unchanged [TODAY `internal/session/run/sessionrun/run_queue_pump.go:39-69`].
- **Gate**: full real-stack e2e; chaos SIGKILL mid-dispatch/mid-commit/
  mid-sweep; deletion + pressure as real-handler tests after cutover.
- **Release/rollback**: ships after one clean release cycle of cutover
  telemetry; rollback = re-add modules (additive, no schema change).

---

## 5bis. Ownership after each step — per operation [PROPOSED matrix]

`legacy` = `queueCarburetor` + composer/drawer frames; `v1` = server
`web_queue_*`. Each row is one operation; the cell names the owning side at
that step (Client = tab-local, Server = `web_queue_*`, Both = server owns
state, client renders).

| Operation | S1 | S2 | S3 | S4 | S5 |
|---|---|---|---|---|---|
| enqueue (composer, busy or offline) | Client | Both (opt-in clients Server) | Both | Server | Server |
| edit item | Client | Both (v1 `queue_edit`; frozen-refusing §3.3) | Both | Server | Server |
| remove item | Client | Both (v1 `queue_remove`) | Both | Server | Server |
| take/fold into send | Client (fold all rows [TODAY `web/src/ui/chat/ChatInput/composer/foldQueuedDraft.ts:36-51`]) | Client (legacy) + Server for opted-in | Both (v1 `queue_send`, eligible-rows-only §4.3) | Server | Server |
| per-item inject | Client (legacy `sendQueuedMessageNow` [TODAY `web/src/actions/queue/sendQueuedMessageNow.ts:28-45`]) | Client legacy only; not in v1 yet | Both | Server | Server |
| per-item interrupt | Client (legacy [TODAY `web/src/actions/queue/interruptAndSendQueuedMessage.ts:15-33`]) | Client legacy only; not in v1 yet | Both | Server | Server |
| idle direct send / idle flush | Client [TODAY `web/src/actions/queue/flushQueuedMessagesOnIdle.ts:28-36`; `web/src/app/useWS.ts:567-573`] | Server for opted-in (§2.2); Client legacy | as S2 | Server (client trigger removed) | Server |
| read (snapshot/status) | — (no read API) | Server (opted-in) | Server | Both (drawer renders `queue_state`) | Server |
| legacy wire `send_message`/`inject_message`/`interrupt_and_send` | Server (unchanged [TODAY `internal/serve/server/ws/wsapi/dispatch.go:11-24`]) | unchanged | unchanged | kept, and independent of v1 (legacy remains a fully working path; sessions may run legacy and v1 side by side without cross-classification) | kept for other clients |
| offline reconcile / resend / dismiss | Client (RAM only) | Server (opted-in: status+snapshot, §3.1) | Both | Server (receipts settle; manual resend = `queue_retry` with new op) | Server |
| session removal / offline deletion | Client (`removeSessionQueueAndBusy` [TODAY `web/src/actions/sessions/lifecycle/removeSession.ts:15-25`]) | Both (cascade + final empty `queue_state`, §3.4) | Both | Server (`ON DELETE CASCADE` §1.1) | Server |
| composer fold + draft retention | Client (fold all rows, incl. unaccepted [TODAY `web/src/ui/chat/ChatInput/composer/foldQueuedDraft.ts:36-51`]; **client retains only unaccepted drafts** — accepted rows become server receipts) | Client (legacy, same) + Server for opted-in (eligible-rows-only §4.3) | Both | Server | Server |

Drawer UI: S1–S3 unchanged; S4 preserved and re-rendered from `queue_state`
[TODAY `web/src/ui/chat/Chat/queue/QueueSection.tsx:22-46`]; S5 preserved (v1-rendered).

---

## 6. Handler e2e matrix (all steps)

Real app boot [TODAY `internal/app/app.go:694-702`], real SQLite, real mailbox, real
pump; real browser via WS to a real server; provider = gated external fake
only; handlers/pump never hand-invoked.

| Scenario | Steps | Focus |
|---|---|---|
| enqueue → replay same op (lost ack) | 2+ | one item/one row |
| duplicate after pump row deleted | 2+ | receipt settles, no rerun |
| SIGKILL before/after dispatch commit | 2+ | pre-marker retryable vs post-marker uncertain (§2.2 phases) |
| restart with leased rows | 2,5 | reconciliation matrix |
| two tabs, real sockets, stale pending reply | 4 | typed conflict |
| session delete mid-dispatch | 5 | cascade + zero rows |
| > 20 MiB frame / budget | 4,5 | transport disconnect; smaller app quota (19 MiB [TODAY `web/src/domain/attachmentLimit/MAX_ATTACHMENT_PAYLOAD_BYTES.ts:2`]) gets typed rejection |
| restart: attachment-only / mixed-text+attachment bytes check | 2,5 | committed blobs re-materialize byte-identical (sha256 dedupe, order preserved, §4.2); joined prompt suffix intact |
| dispatch while busy | 2+ | zero provider starts |
| pinned-token / cross-session ops | 2+ | 404/403 per table [TODAY `internal/serve/server/apiauth/resolution.go:ResolvePinnedCommand`] |
| provider crash mid-turn | 2+ | receipts `uncertain`; explicit retry only |
| transient provider error, web execution | 2+ | single settle, zero coordinator retries [TODAY `internal/agent/coordinator_run.go:492-515,527-586`]; legacy call in same run still retries |
| transient provider error, legacy execution | 2+ | unchanged retry/continuation behavior |
| inject/interrupt races | 3 | §2.3b outcomes |
| stale/valid `targetToken` | 3 | issued only in authorized snapshots; exact-CAS validation (§2.3a) |
| edit/remove vs promotion freeze race | 2+ | `frozen` vs pre-freeze win, never overlap (§3.3) |
| cutover with parked/unconfirmed legacy work | 4 | drain rule blocks cutover (§5.4) |
| legacy client unchanged | 1,2,3,5 | byte-identical legacy frames |

## 7. Decisions (formerly open choices)

All recommended options are **decided**; the body (§1, §2, §3, §4) is
written to match.

1. **Mutation cap** — **decided**: hard non-evicting **lifetime** cap
   100,000 accepted mutations per session with typed `quota_limited`
   refusal and a separate edit/remove reserve (§1.1).
2. **Blob store** — **decided**: decoded bounded SQLite BLOBs with
   reference-aware GC (§4.2).
3. **Consistency carrier** — **decided**: snapshot + epoch + status-by-opId
   + monotonic session-revision hints (§2.1); per-item deltas and the hub
   replay ring [TODAY `internal/serve/server/hub/client.go:20-23,72-86`] are not used for queue
   state.
4. **Priority scope** — **decided**: next-eligible-durable-admission
   (§2.3b.4); the drain-ordering alternative is retired unless a barrier
   can be proven.
5. **Uncertain UX** — **decided**: inline drawer badge + explicit per-item
   retry (`queue_retry`, new identity) (§3.1, §3.3).
6. **Kick mechanism** — **decided**: pump-scan hook **only**; the typed
   kick row is deferred (specified in §2.2 as future work, not part of
   any increment); both would share the same eligibility predicate.

---

## 8. Risks

- **Head-of-line starvation** — a permanently failed ready-prefix head could
  block the FIFO forever; mitigation: the ready-prefix scan skips `failed`/
  `canceled` rows (§4.3, §4.4), and retries are explicit `queue_retry` ops.
- **Edit/claim race** — a `queue_edit` racing dispatcher promotion could
  mutate a leased item; mitigation: `expectRevision` CAS on `revision` in
  the same promotion transaction decides the freeze line atomically (§2.2
  Phase P, §3.3); losers get typed `conflict`/`frozen`, never overwrite.
- **WAL/file pressure** — unbounded blobs/receipts could grow SQLite WAL and
  data files; mitigation: lifetime mutation cap + pending/blob quotas with
  typed `quota_limited` (§1.1, §4.1) and reference-aware GC (sweeper never
  deletes a committed blob referenced by a live item, §4.2).
- **Lost cross-process hints** — `queue_hint` events can be dropped across
  processes/connections; mitigation: clients poll via periodic recovery
  snapshot (60 s / on reconnect, §2.1), and hints are advisory only — the
  snapshot is the truth.
- **Retry-gate regression** — gating the coordinator's retry loop could
  under-serve web turns if misclassified; mitigation: the gate keys on the
  explicit web-execution marker only (§2.2), the legacy path is
  regression-tested in the same suite (§5.2, §6), and operators retain
  `stream_stall_retries` as an independent knob.

---

## Review findings — resolution record

Original findings from the review and where the body resolves them:

- **Target token** — §2.3a: the owning process issues the token in an
  authorized snapshot, invalidates it on generation or ownership changes,
  and the client refetches it on reconnect.
- **Frozen leased rows** — §3.3 (with §2.2 Phase P): interrupt reserves
  items via the same `pending → leased` CAS; `expectRevision` decides
  the freeze line atomically, losers get typed `conflict`/`frozen`, and
  a frozen/conflict reject persists no receipt (§1.1).
- **Handshake and pinned sessions** — §2.0: preserve the non-UI server
  hello and the absence of UI hello; both use a read-only snapshot probe.
  Matching pins can read but cannot mutate through v1; mismatched targets
  are not found.
- **Per-op digest + fresh retry identity** — §3.1/§1.1: every op carries
  a digest over canonical request fields (never read-back mutable
  payload); `queue_retry` creates a new item with a fresh `seq` and no
  old execution identity.
- **Step 2 omissions** — §5.2 ships both `queue_status` and
  `queue_retry` with the opt-in durable path.
- **Legacy drain** — §5.4: no cutover until the tab has no queued,
  parked, in-flight or unconfirmed legacy work; never import or resend it
  automatically.
- **Corrected citations** — abbreviated/secondary citations normalized
  to verified repo-relative paths (re-verified where ranges had
  drifted); wrong secondary citations replaced by §0 refs.

---

## Implementation plan (ordered, branch-sized)

Each item is one branch, shippable in order; tests are future CI
(specified here, **not run**); dependencies noted explicitly.

1. **Branch `queue-step1-ui-honesty`** (frontend only)
   - Files (all existing): `web/src/ui/chat/Chat/queue/QueuedMessageItem.tsx`,
     `web/src/ui/chat/Chat/queue/QueueSection.tsx`,
     `web/src/ui/chat/Chat/Chat.tsx`, `web/src/app/App.tsx` (verified app
     root hosting the `beforeunload` hook; wiring may touch
     `web/src/app/useWS.ts`); no new modules.
   - Work: offline/failure banner on drawer; `beforeunload` warning driven
     by `queueCarburetor` (§5.1).
   - Tests (CI): real-browser banner/warning assertions in **proposed**
     (not yet existing) `web/src/ui/chat/Chat/queue/queueBanner.test.ts`;
     mutation oracle = real legacy idle flush.
   - Depends on: nothing.
2. **Branch `queue-schema-and-auth`** (server, schema + classification
   only — no behavior, no queries, no handlers)
   - Files: **new** `internal/store/db/migrater/migrations/<ts>_web_queue.sql`
     (tables §1.1); **exact hand-added struct/type additions to**
     `internal/store/db/models.go` mirroring the new tables (written to
     match what **sqlc v1.30.0** would generate from the new tables —
     sqlc can emit models from schema alone, no queries needed — but
     the generator is **not run locally on this branch**; the
     hand-written structs are kept exactly matched to it); edits
     (classification entries only):
     `internal/serve/server/apiauth/resolution.go` (class table),
     `internal/serve/server/hub/scope.go` (`commandScopes`,
     `agentWorkCommands`), `internal/serve/server/hub/pin.go`
     (`eventClasses`), `internal/serve/server/wire/protocol.go` (wire
     command/event constants). The query file
     `internal/store/db/sql/web_queue.sql` is **created on branch 3**,
     which already lists it; branch 2 adds no queries.
   - Work: additive migration + auth-table entries so frames are at
     least classified; no queries, no handlers wired, no behavior
     change — matching-session frames (if any) would still pass through
     the unchanged authorization gates, and the §2.0.3 pinned-mutation
     refusal is explicitly **deferred to branch 4** (wire activation).
   - Tests (CI): migration up/down; auth matrix unit tests exercising
     `AuthorizeIncoming` directly — read vs run scope, pinned
     field-match 404, batch-only refusal, permission-mode gate — with
     no live dispatch needed.
   - Depends on: nothing (parallel with 1).
3. **Branch `queue-store-admission`** (depends on 2)
   - Files: **new** `internal/store/db/sql/web_queue.sql` queries wired into
     a **new** `internal/session/run/queueplan/store.go` (admission tx,
     receipts, digests §3.1, freeze rules §3.3, quota/delete-credit §1.1),
     **new** `internal/session/run/queueplan/blobs.go` (blob staging/GC,
    §4.2) and **new** `internal/session/run/queueplan/snapshot.go`
    (snapshot/epoch/revision store, §2.1).
   - Work: data layer only — admit/edit/remove/retry ops and CAS; no wire.
   - Tests (CI): **new** `internal/session/run/queueplan/store_admission_test.go`
     — digest mismatch, replay-before-CAS, freeze race, quota + delete
     credit, conflict-unpersisted receipts.
   - Depends on: 2.
4. **Branch `queue-wire-activation`** (depends on 3)
   - Files: **new** `internal/serve/server/ws/wsapi/queue.go` (handlers
     §2.1/§2.0 incl. handshake + capability bits),
     `internal/serve/server/ws/wsapi/dispatch.go` (route 7 commands),
     **new** `internal/session/run/queueplan/dispatcher.go` (§2.2 Phase P
     promotion + pump-scan hook only) + coordinator retry-gate hook
     (`internal/agent/coordinator_run.go` call site).
   - Work: real WS gate **before opt-in**: probe/`queue_state` handshake
     must work against the live gate; **add the §2.0.3 pre-handler
     denial** — a pinned principal's `queue_*` mutation is refused 403
     before the handler runs (matching-session `work`-class pinned
     frames were until now merely classified); the **wire probe stays disabled
    until branch 5's real execution path lands** — opt-in happens only
    once both the wire and execution paths work end to end;
     `queue_snapshot`/`enqueue`/`edit`/`remove`/`status`/`retry`/
     `queue_send(mode:idle)` end to end.
   - Tests (CI): **new** `internal/serve/server/ws/wsapi/queue_wire_test.go`
     only — real socket handshake against the live gate,
     unknown-command-stays-legacy, auth matrix, >20 MiB frame; all
     runnable pre-execution with admission still off.
   - Depends on: 3.
5. **Branch `queue-execution`** (depends on 4)
   - Files: **new** `internal/session/run/queueplan/execution.go` (Phase E:
     owned marker + joined transcript row, §2.2/§1.3, §3.2 restart
     reconciliation), `internal/app/app.go` pump wiring.
   - Work: post-ownership execution, `execution_outcome` independence from
     pump ack, startup reconciliation.
   - Tests (CI): **new** `internal/session/run/queueplan/dispatch_test.go`
     (§5.2 full transient/integration list: SIGKILL/restart,
     duplicate/replay, retry identity, transient-provider no-repeat,
     frozen race) plus the end-to-end admission guarantee (queued op
     admitted → promoted → executed exactly once), and **new**
     `internal/session/run/queueplan/execution_test.go` — restart
     reconciliation matrix, marker-present-never-rerun, blob
     materialization byte-identity (§6 rows); all before opt-in.
   - Depends on: 4; **the wire probe/opt-in is enabled here**, once
    both the wire path (4) and real execution (5) work end to end.
6. **Branch `queue-token-interrupt`** (depends on 5)
   - Files: **new** `internal/session/run/queueplan/tokenregistry.go` (§2.3a
     RAM registry), coordinator/mailbox bridge touching
     `internal/agent/runtime/exec/mailbox/mailbox_flow.go` call sites only
     (no semantic change), priority intent write/consume in **new**
    `internal/session/run/queueplan/priority_intent.go` (§2.3b
    interrupt).
   - Work: `activeTarget` issuance/serving; `queue_send{mode: interrupt}`.
   - Tests (CI): **new** `internal/session/run/queueplan/interrupt_test.go`
     — stale token `expired{generation_gone}`, signal-window crash ⇒
     `uncertain`, no duplicate `Replacement`, idle refusal (no downgrade).
   - Depends on: 5.
7. **Branch `queue-inject`** (depends on 6)
   - Files: **new** `internal/session/run/queueplan/inject.go` (inject
     intent + fenced consume + item-ref reservation),
     `internal/agent/agent_turn_step.go`
     splice insertion point.
   - Work: `queue_send{mode: inject}` per §2.3b; atomic draft retain +
     ref reserve with release-restore.
   - Tests (CI): **new** `internal/session/run/queueplan/inject_test.go` —
     fenced consume, expired-before-consume restore, carriedSplices
     exactly-once visibility, inject racing turn completion (§5.3).
   - Depends on: 6.
8. **Branch `queue-step4-ui-cutover`** (depends on 5; 6–7 for active modes)
   - Files: `web/src/ui/chat/ChatInput/composer/ChatInput.tsx`,
     `web/src/ui/chat/ChatInput/composer/foldQueuedDraft.ts` (eligible-rows
     semantics for cutover), `web/src/ui/chat/Chat/queue/QueuedMessageItem.tsx`,
     `QueueSection.tsx`, **new** `web/src/state/queue/queueClient.ts` (v1
     client: probe/`queue_state` handshake, snapshots, CAS, tracked-legacy
     gate), `web/src/app/useWS.ts` (both idle-trigger removals for
     negotiated sessions).
   - Work: §5.4 incl. tab-local drain rule (both idle-flush sites).
   - Tests (CI): **new** `web/src/state/queue/queueClient.test.ts` +
     `web/src/state/queue/cutover.test.ts` — §5.4 list, two-tab conflict,
     drain-rule refusal, legacy byte-identity, one-op interrupt fold.
   - Depends on: 5 (idle path); inject/interrupt modes require 7.
9. **Branch `queue-step5-retire-local`** (depends on 8 + one clean release
   cycle of cutover telemetry)
   - Files: delete `web/src/state/transcript/QueueCarburetor.ts`,
     `web/src/state/transcript/queue.ts`, `web/src/actions/queue/*`;
     sweeper/GC hardening (**new**
    `internal/session/run/queueplan/retire.go`, `web_queue_blobs` GC
    §4.2); pressure tests.
   - Tests (CI): **new** `internal/session/run/queueplan/retire_test.go` —
     §5.5 list (deletion cascade, quota pressure, sweeper safety).
   - Depends on: 8.
