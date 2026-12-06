# MCP Events and webhooks: research (tasks MCP-R1..R4)

Status: MCP-R1 done (this file, section 1). R2-R4 are appended below as they are finished.
Date of the facts: 2026-11-21. Everything marked "claimed" was read on a secondary page only.

## 1. MCP-R1: what the new MCP version brings (facts)

### 1.1 Core spec revision 2026-07-28 (verified: primary blog post)

- Stateless core: `initialize`/`initialized` and the `Mcp-Session-Id` header are gone; every request carries protocol version, client identity and capabilities in `_meta`.
- Streamable HTTP requests must carry `Mcp-Method` and `Mcp-Name` headers.
- Server-initiated requests (elicitation, sampling, roots) are redesigned as Multi Round-Trip Requests (the server returns an input-required result, the client retries with `inputResponses`).
- Change notifications move from the old HTTP GET endpoint to one `subscriptions/listen` stream that the client opts into per notification type.
- Tasks moved into the extension `io.modelcontextprotocol/tasks`.
- Roots, Sampling, Logging deprecated (kept at least 12 months); legacy HTTP+SSE transport deprecated; Dynamic Client Registration deprecated in favour of Client ID Metadata Documents; clients must validate the `iss` parameter (RFC 9207).
- The Go SDK is one of four Tier 1 SDKs that speak 2026-07-28 since its release date.

### 1.2 Events extension `io.modelcontextprotocol/events` (verified: official overview page)

- SEP-3415 is **Final**, the extension is in **Beta**; maintained by the Tasks and Events working group in the repository `modelcontextprotocol/ext-events` (graduated from the incubator `experimental-ext-triggers-events`). Requires protocol revision 2026-07-28 or later and explicit opt-in from client and server.
- Why not the existing notifications: they have no arguments or payload, need a live `subscriptions/listen` connection, and have no resume cursor.
- Methods: `events/list`, `events/poll`, `events/stream`, `events/subscribe`, `events/unsubscribe`; notifications under `notifications/events/` (including `list_changed`); five new error codes; one optional field on the `subscriptions/listen` filter.
- Capability negotiation: the server advertises `io.modelcontextprotocol/events` in `server/discover` capabilities; the client declares it in `_meta` `io.modelcontextprotocol/clientCapabilities` `extensions`. A client must not send `events/*` to a server that did not advertise it.
- Each event type (from `events/list`) has `name`, `inputSchema` (subscription arguments), `payloadSchema` and the supported `delivery` modes (any non-empty subset of three). An occurrence is `{eventId, name, timestamp, data, cursor}`.
- Delivery modes:
  - poll (`events/poll`): client asks at the server's `nextPollMs`; server keeps no per-client state;
  - push (`events/stream`): long-lived request; on stdio the events arrive as notifications on stdout; on Streamable HTTP on the response stream;
  - webhook (`events/subscribe`): client registers an `https` callback URL, the server POSTs signed events under a renewable TTL.
- Resume and guarantees: opaque cursor stored durably by the client; `null` cursor means "from now"; `truncated: true` signals a gap; replay is optional per event type; `maxAgeMs` bounds replay; at-least-once when the upstream is durable; dedupe by `eventId`; poll and push are ordered within a subscription, webhook ordering is best-effort (use `timestamp`). The client owns its subscription list (no server method lists them).
- Security: payloads are untrusted (prompt-injection risk, treat like tool results); servers should send minimal payloads; authorization at subscribe and at delivery; receiving an event never authorizes the agent to act. Webhooks: Standard Webhooks HMAC signatures, `https` only, the server verifies the endpoint before delivering, validates destination IPs (SSRF). Claimed (secondary page): extra header `X-MCP-Subscription-Id`, dual-signing during secret rotation, a `webhook-id` reused on retries.
- Client support: a conformance suite and a TypeScript SDK implementation exist as pull requests (claimed, secondary pages); one client matrix row lists partial webhook-only support in ChatGPT; the matrix is blank for Claude (claimed).

### 1.3 Go SDK (verified: GitHub releases and issues)

- rush pins `github.com/modelcontextprotocol/go-sdk v1.8.0` (go.mod), the latest stable (2026-09-14). The 1.9.0 pre-release (2026-11-17) states that 2026-07-28 remains the newest revision the SDK negotiates, so rush already speaks the revision that Events requires.
- No typed Events API in the SDK. Issue #1325 (open, P3): `events/list`, `events/subscribe`, `events/unsubscribe` are already implementable through `AddReceivingCustomMethod`; the only missing piece for a **server** is advertising the capability (`mcp.ServerCapabilities` has no field for it). Issue #1474 (closed): explicit `subscriptions/listen` calls through `CallCustomMethod` work.
- Consequence for rush as a **client**: sending custom `events/*` requests and the `_meta` client capability is possible without waiting for the SDK; typed support, retry and cursor handling would be ours. As a **server** the capability advertisement is blocked on the SDK (or a workaround).

### 1.4 Wire details read from the normative spec file (verified: `ext-events` `specification/beta/events/events.mdx`, 852 lines)

- `events/subscribe` params: `name`, `arguments`, `delivery {mode:"webhook", url, secret}`, `cursor` (null = from now), `maxAgeMs`, `ttlMs` (suggestion; omitted = server default; null = request no expiry). Result: `{resultType:"complete", id, refreshBefore, cursor, truncated}` (`deliveryStatus` on refresh). Subscribe is idempotent per `(principal, url, name, arguments)` key; the client must re-subscribe before `refreshBefore` (refresh also advances the cursor during quiet periods); explicit `events/unsubscribe {name, arguments, delivery:{url}}`, otherwise stop refreshing and the TTL expires.
- `delivery.secret` is required, supplied by the **client** (`whsec_` + base64 of 24-64 random bytes, Standard Webhooks); the server never generates it.
- The callback does not need to be the client itself: the spec names a forward-proxy deployment (server POSTs to the proxy; the client reads from it by poll or push). Reserved names: method prefix `events/`, notification prefix `notifications/events/`, header `X-MCP-Subscription-Id`, well-known path `/.well-known/mcp-webhook-receiver.json`, filter field `eventsListChanged`.
- Error codes (general-purpose, reusable outside events): `InvalidParams` -32602 (also non-https callback or bad secret), `NotFound` -32023, `Forbidden` -32024, `ResourceExhausted` -32025, `Unsupported` -32026, `CallbackEndpointError` -32027 (callback failed verification or unreachable; `data.reason` = connection_refused, timeout, tls_error, ...).
- Practical reading for a CLI client behind NAT: webhook mode needs a reachable https endpoint (a deployed `rush serve` or a relay); push (`events/stream`, notifications on stdout for stdio servers) and poll (`events/poll`, `nextPollMs`) need no inbound listener.

### 1.5 Unknown / not verified

- Whether any MCP server that rush users actually run implements the extension today.
- When the Go SDK will add typed support (issue #1325 is open, P3); the 1.9.0 pre-release does not mention it.
- Exact payload shapes of poll/push (`events/poll`, `events/stream`) beyond the sequence diagram; read lines 222-375 of the spec file before any design.

## 2. MCP-R2: the current MCP subsystem of rush (map, read-only)

Verification level: file names were read from `origin/main` (go-sdk v1.8.0 client in `internal/agent/tools/mcp`); the invariant ids are from `docs/mcp-invariants.md` (25 invariants) and were NOT re-checked against the code in this pass.

| Extension point | Where | What exists today | Invariants it stresses |
|---|---|---|---|
| MCP client creation and handlers | `internal/agent/tools/mcp/session.go` (`mcp.NewClient`, `ClientOptions`) | only `ToolListChanged`, `PromptListChanged`, `ResourceListChanged` and (deprecated) `LoggingMessage` handlers; no resource-updated, sampling or elicitation handler; a generic hook for custom notifications was not found (to verify in the SDK: needed for `notifications/events/*`) | INV-01 (transport outlives the creating contexts), INV-03 (work dies with owner/epoch change) |
| Transports | `internal/agent/tools/mcp/transport.go` | stdio (`CommandTransport`), Streamable HTTP, legacy SSE | INV-01 |
| Refresh/notification worker | `internal/agent/tools/mcp/refresh.go` (`notifyListChanged`, refresh workers) | list-changed notifications trigger a guarded refresh; worker lifetime is admission-scoped and joined at shutdown | INV-03, INV-04 (shutdown joins every admitted worker), INV-05/06/07 (lock order, leases) |
| State events bus | `Event`, `EventStateChanged`, `publishEvent` in the same package | subscribers already see connect/disable/remove as one linearized stream | INV-08 |
| Wake machinery | `internal/agent/runtime/wakectl` (`WakeSession`, `Scheduler`, `SessionWakeDispatcher`), `WakeScheduleStore` in the session layer | a session waiting on a wake schedule is resumed by the scheduler; open wake schedules do not count as work for `await_tasks` | not MCP invariants; the delivery target for an external event |
| Inbound HTTP | `internal/serve/server` (`/api/v1/` behind bearer/fingerprint auth, `/api/v1/health`), `api_events_handler.go` (SSE with `Last-Event-ID`), `Idempotency-Key` in batch handlers, listeners in `internal/config/domains/listeners` | an authenticated API exists; the SSE handler and the idempotency key are precedents for cursors and dedupe | n/a (no webhook route exists) |
| Config | MCP server definitions in the settings store (writes honor the operator's settings lock) | per-server definitions; no events section | INV-12/13/14 (durable write ordering, uncertainty fence) apply to any new persisted state |

Findings: (1) the subsystem is a client only; there is no MCP server mode and no inbound webhook route. (2) A new long-lived per-server worker must follow the admission/epoch discipline (INV-03/04) exactly like the refresh worker. (3) The two decisions in CLAUDE.md stand: globals do not migrate to Owner; multi-App isolation is an API problem.

## 3. MCP-R3: what rush can implement (options, cost, risk)

Value test: the fork is agent-tooling for orchestrators and unattended `rush run` sessions; an event that wakes a waiting session instead of polling tool results is the direct fit.

| Option | What | Value | Cost (lane-sized) | Risk | Verdict |
|---|---|---|---|---|---|
| A1 poll client | rush calls `events/list`, then `events/poll` at the server's `nextPollMs` for opted-in subscriptions, dedupes by `eventId`, persists cursors, wakes the owning session | high; works for stdio and HTTP servers, no inbound listener, no SDK notification plumbing | 4-5 | medium: a new per-server worker inside the guarded lifecycle; mitigated by a separate leaf package bound to the existing state events | **recommended first** |
| A2 push client | `events/stream` (long request; on stdio, notifications on stdout) | high for local servers, lower latency | 3 on top of A1 | higher: needs a custom-notification receive path in go-sdk (unverified), long-lived streams inside INV-01/03/04 | phase 2, after a spike |
| B webhook receiver | inbound `https` endpoint in `rush serve`, Standard Webhooks signature check, subscription refresh loop, `X-MCP-Subscription-Id` routing | only for a publicly reachable `rush serve`; not for `rush run` or a laptop behind NAT | 5-6 | high: new public surface, secret storage, replay window, abuse limits | defer; revisit only if a deployed `rush serve` is wanted |
| C rush as events server | expose session/run events to MCP clients | orchestrators could subscribe instead of polling `rush sessions watch`; but Claude is blank in the client matrix (claimed) | 4-5 | medium; the server capability advertisement is blocked in go-sdk (#1325 open) | defer |
| D wait | nothing until servers and the Go SDK mature | zero cost | 0 | low: the extension is Beta and no known server of ours emits events | acceptable fallback |

Security rules for any option (from the spec, verified): payloads are untrusted data and go through the same path as tool results (framing, size caps, no auto-action); minimal payloads; subscribe only with an authenticated principal; `https`-only callbacks and a client-generated `whsec_` secret for webhooks; an event never authorizes a follow-up tool call.

Non-goals of the first slice: replay from before the subscription, webhook mode, server mode, new transports, any change to the MCP globals.

## 4. MCP-R4: recommendation and plan (not started; waits for the operator)

Recommendation: do **A1** as a small opt-in feature, preceded by a no-production spike; keep A2 as phase 2; defer B and C. A1 gives the wake-instead-of-poll value with the least new surface, needs no inbound listener and no SDK feature, and its worker can live outside the defect-dense package.

Proposed tasks (NOT registered in the TaskList on purpose, so no cron picks them up before the decision):

1. E0 spike, no production code: against a reference events server (the TypeScript SDK or the conformance server) verify with go-sdk v1.8.0: `CallCustomMethod` for `events/list` and `events/poll`, the `_meta` client capability, and whether custom `notifications/events/*` can be received. Acceptance: recorded wire fixtures plus a one-page findings note; revert-check: the fixtures fail if the capability is not declared.
2. E1 `eventsclient` leaf package (new, at most 7 files, at most 900 lines, no imports from `tools/mcp` internals): types, per-subscription cursor store, poll loop with `nextPollMs`, backoff, `eventId` dedupe, `truncated` handling. Acceptance: table tests with a fake server; revert-check: a duplicate `eventId` delivered twice makes the dedupe test fail.
3. E2 wiring: per-server opt-in config (event name plus arguments), capability declaration, worker lifetime bound to the existing connected/disabled/removed state events (admission/epoch rules of INV-03/04). Acceptance: lifecycle tests, including disable during an in-flight poll; honors the settings lock.
4. E3 delivery: an event becomes a wake of the owning session carrying a size-capped, clearly framed untrusted payload. Acceptance: a waiting session resumes exactly once per `eventId`; an injection-framing test.
5. E4 observability: `rush mcp events list/status`, log lines for gaps (`truncated`), refresh and backoff.
6. E5 (optional) push over stdio after the spike; E6 (optional, later) webhook receiver in `rush serve`.

Operator decisions needed:
- Is A1 (poll first) the right slice, or push first, or the webhook receiver?
- Which MCP servers do you run that already emit events (it decides whether this is worth doing now)?
- Wake semantics: wake the session that configured the subscription, or any session of the project?
- Where cursors may live (session store vs config store) and whether subscriptions may be configured under the settings lock.
- Should the sprint's file and directory limits apply to the new package from day one (recommended: yes)?
- The MCP SDK version needs no bump for this; the 1.9.0 pre-release adds nothing for events.

Sources: modelcontextprotocol.io/extensions/events/overview, modelcontextprotocol.io/seps/3415-events-extension, blog.modelcontextprotocol.io/posts/2026-07-28, github.com/modelcontextprotocol/ext-events, github.com/modelcontextprotocol/go-sdk (releases v1.8.0, v1.9.0-pre.1; issues 1325, 1474).
