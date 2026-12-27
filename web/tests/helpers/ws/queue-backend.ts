import type { Page } from "@playwright/test";

/**
 * Opt-in v1 queue mock backend (plan 2026-12-26 §5.4).
 *
 * A Node-side deterministic stand-in for
 * internal/serve/server/ws/wsapi/queue.go backed by the SAME row model as
 * internal/store/db/sql/web_queue.sql: every mutation is one aggregate
 * web_queue_items row whose revision bumps exactly once per mutation, the
 * session revision is the SUM of row revisions (SnapshotVersion), canceled
 * rows stay IN the actionable items list (only state 'done' leaves it), and
 * queue_state / queue_receipt / queue_hint replies carry the wsapi wire
 * shapes. It lives on the Node side so the state survives page.reload() and
 * is shared across tabs. Off unless a spec opts in via attachQueueV1Mock;
 * every gate and seam is released by reset() in afterEach.
 */

/** One queue item row on the wire (queueItemWire, descriptors only). */
export interface QueueBackendItem {
  id: string;
  clientOpId: string;
  seq: number;
  revision: number;
  state: string;
  content: string;
  lastError?: string;
}

/** One client→server or server→client frame (loose payload, wire-shaped). */
interface QueueFrame {
  id?: string;
  type: string;
  payload?: Record<string, unknown>;
  error?: string;
}

/** Per-session server state: the row map IS the aggregate. */
interface QueueSession {
  items: Map<string, QueueBackendItem>;
  seq: number;
}

/** The stored outcome of one admitted op, replayed by id and by status. */
interface StoredOp {
  itemId: string;
  outcome: string;
  error?: string;
  /** Refs reserved leased by an accepted inject, restored when it expires. */
  refs?: QueueBackendItem[];
  /** The inject intent row id, canceled on expiry (release-restore). */
  intentID?: string;
}

/** Mutation frame types the dropNextMutation seam can swallow. */
const MUTATION_TYPES = new Set(["queue_enqueue", "queue_edit", "queue_remove", "queue_retry", "queue_send"]);

/** Rows past the freeze line: the server refuses everything for them. */
const FROZEN_STATES = new Set(["leased", "executing"]);

/** The actionable snapshot serves every row except terminal done rows. */
const isActionable = (item: QueueBackendItem): boolean => item.state !== "done";

/** The content field of a row. */
const rowContent = (i: QueueBackendItem): string => i.content;

/** True while a content line is kept in a combined fold. */
const keptLine = (c: string): boolean => c !== "";

/** True when a row is canceled history. */
const isCanceled = (i: QueueBackendItem): boolean => i.state === "canceled";

/** True when a row is terminal done history. */
const isDone = (i: QueueBackendItem): boolean => i.state === "done";

/** True when a row is still live work (assertions and the items helper). */
const isLive = (i: QueueBackendItem): boolean => !isCanceled(i) && !isDone(i);

/** Counts rows by state for the snapshot summary. */
function countState(acc: Record<string, number>, item: QueueBackendItem): Record<string, number> {
  acc[item.state] = (acc[item.state] ?? 0) + 1;
  return acc;
}

/** Merges the reserved rows' content and the draft into one combined message. */
function combinedContent(refs: readonly QueueBackendItem[], draft: string): string {
  return [...refs.map(rowContent), draft].filter(keptLine).join("\n\n");
}

/** Deterministic seams and the test-facing surface. All released by reset(). */
export interface QueueBackend {
  /** Mirrors wsapi queueGate's App.QueueWired wiring gate. */
  gates: { wired: boolean };
  /** Swallow the next queue_receipt (and its hint): the lost-ack window. */
  dropNextReceipt: boolean;
  /** Swallow the next client→server mutation frame: the server never saw it. */
  dropNextMutation: boolean;
  /** Hold every queue_state reply until releaseProbes (probe-gate seam). */
  holdProbes: boolean;
  /** Hold every queue_status receipt until releaseStatuses (status-gate seam). */
  holdStatuses: boolean;
  /** Flushes held snapshots and stops holding new ones. */
  releaseProbes(): void;
  /** Flushes held status receipts and stops holding new ones. */
  releaseStatuses(): void;
  /** Staleness seam: bump every row's revision, as another tab's edit would. */
  bumpRevision(sessionID: string): void;
  /** Serves (or clears) the session's opaque activeTarget token, with a hint. */
  setActiveTarget(sessionID: string, token: string): void;
  /** Moves one actionable row to an arbitrary state (frozen/failed seeding). */
  setItemState(sessionID: string, itemID: string, state: string): void;
  /** Expires an accepted inject: refs restored, intent canceled, hint only. */
  expireInject(sessionID: string, clientOpID: string): void;
  /** Non-canceled rows, oldest first (assertions on live work). */
  items(sessionID: string): QueueBackendItem[];
  /** Canceled history rows, oldest first (assertions on removed/folded work). */
  history(sessionID: string): QueueBackendItem[];
  /** Wire a page's server→client dispatcher (used by attachQueueV1Mock). */
  attach(page: Page, dispatch: (json: string) => Promise<unknown>): void;
  /** Entry point for client→server frames (used by attachQueueV1Mock). */
  receive(page: Page, json: string): Promise<void>;
  /** Release all gates and state; dispatchers stay registered. */
  reset(): void;
}

/** Read-or-create the session's state. */
function sessionOf(sessions: Map<string, QueueSession>, sessionID: string): QueueSession {
  let s = sessions.get(sessionID);
  if (!s) {
    s = { items: new Map(), seq: 0 };
    sessions.set(sessionID, s);
  }
  return s;
}

/** SnapshotVersion: sum_revision is the sum of every row's revision. */
function revisionOf(s: QueueSession): number {
  let sum = 0;
  for (const item of s.items.values()) sum += item.revision;
  return sum;
}

/** Read the clientOpId off a wire payload (both spellings tolerated). */
function opIDOf(p: Record<string, unknown>): string {
  return String(p.clientOpID ?? p.clientOpId ?? "");
}

/**
 * Inserts one fresh pending row (admission and retry share this insert).
 *
 * @param s - the session state
 * @param clientOpID - the owning op id
 * @param content - the row content
 * @returns the inserted row
 */
function insertRow(s: QueueSession, clientOpID: string, content: string): QueueBackendItem {
  s.seq += 1;
  const item: QueueBackendItem = {
    id: `qi-${s.seq}`,
    clientOpId: clientOpID,
    seq: s.seq,
    revision: 1,
    state: "pending",
    content,
  };
  s.items.set(item.id, item);
  return item;
}

/**
 * Creates the backend. Exactly-once is the ops map: a replayed clientOpId
 * gets its original receipt back without a second admission (plan 3.1), by
 * id and through queue_status, per session.
 */
export function createQueueBackend(): QueueBackend {
  const sessions = new Map<string, QueueSession>();
  const ops = new Map<string, StoredOp>();
  const negotiated = new Set<Page>();
  const dispatchers = new Map<Page, (json: string) => Promise<unknown>>();
  const gates = { wired: true };
  const held: QueueFrame[] = [];
  const heldStatuses: QueueFrame[] = [];
  const activeTargets = new Map<string, string>();
  const state = {
    dropNextReceipt: false,
    dropNextMutation: false,
    ackLost: false,
    holdProbes: false,
    holdStatuses: false,
    snapshotEpoch: 1,
  };

  /** Delivers one frame to a page; consumes the lost-ack seam on receipts. */
  function deliver(page: Page, frame: QueueFrame, statusReply = false) {
    // Probe-gate seam: a held snapshot never negotiates the client, so the
    // tab keeps using the legacy path until releaseProbes().
    if (state.holdProbes && frame.type === "queue_state") {
      held.push(frame);
      return;
    }
    // Status-gate seam: held status receipts keep their ops unsettled —
    // nothing replays until releaseStatuses() explicitly releases them.
    if (state.holdStatuses && statusReply) {
      heldStatuses.push(frame);
      return;
    }
    if (state.dropNextReceipt && frame.type === "queue_receipt") {
      state.dropNextReceipt = false;
      state.ackLost = true;
      return;
    }
    const d = dispatchers.get(page);
    if (d) void d(JSON.stringify(frame)).catch(ignoreDelivery);
  }

  /** Releases held snapshots: the probes negotiate, the drawers render. */
  function releaseProbes() {
    state.holdProbes = false;
    while (held.length > 0) {
      const frame = held.shift() as QueueFrame;
      for (const p of dispatchers.keys()) {
        const d = dispatchers.get(p) as (json: string) => Promise<unknown>;
        void d(JSON.stringify(frame)).catch(ignoreDelivery);
      }
    }
  }

  /** Releases held status receipts: the ops settle (or replay) from them. */
  function releaseStatuses() {
    state.holdStatuses = false;
    while (heldStatuses.length > 0) {
      const frame = heldStatuses.shift() as QueueFrame;
      for (const p of dispatchers.keys()) {
        const d = dispatchers.get(p) as (json: string) => Promise<unknown>;
        void d(JSON.stringify(frame)).catch(ignoreDelivery);
      }
    }
  }

  /** Sends one queue_receipt reply for a request. */
  function receipt(
    page: Page,
    req: QueueFrame,
    sessionID: string,
    clientOpID: string,
    itemId: string,
    outcome: string,
    revision: number,
    error?: string,
    statusReply = false,
  ) {
    deliver(
      page,
      {
        id: req.id,
        type: "queue_receipt",
        payload: {
          sessionID,
          clientOpId: clientOpID,
          itemId,
          outcome,
          error,
          queueRevision: revision,
          queueProtocol: 1,
        },
      },
      statusReply,
    );
  }

  /** Broadcasts one queue_hint to every attached page. */
  function hint(sessionID: string, revision: number) {
    if (state.ackLost) {
      state.ackLost = false;
      return;
    }
    for (const p of dispatchers.keys()) {
      deliver(p, { type: "queue_hint", payload: { sessionID, queueRevision: revision } });
    }
  }

  /** Answers a queue_snapshot with the full queue_state payload. */
  function stateReply(page: Page, req: QueueFrame, sessionID: string) {
    const s = sessionOf(sessions, sessionID);
    const all = [...s.items.values()];
    const token = activeTargets.get(sessionID) ?? "";
    deliver(page, {
      id: req.id,
      type: "queue_state",
      payload: {
        sessionID,
        queueProtocol: 1,
        // queueCapabilitiesV1: capActive ships with branch 6.
        capabilities: { capNormal: true, capActive: true },
        snapshotEpoch: state.snapshotEpoch,
        queueRevision: revisionOf(s),
        // Canceled history rides IN the actionable list; only done leaves it.
        items: all.filter(isActionable),
        summary: all.reduce(countState, {}),
        hasMore: false,
        // Honest absence: the token is served only while a turn is live.
        ...(token ? { activeTarget: token } : {}),
        doneItems: all.filter(isDone),
        doneHasMore: false,
      },
    });
  }

  /** Mirrors wsapi queueGate: wiring gate + per-connection negotiation. */
  function gated(page: Page, req: QueueFrame, sessionID: string, mutate: boolean): boolean {
    if (!gates.wired) {
      deliver(page, { id: req.id, type: "error", payload: { sessionID }, error: "queue wire disabled" });
      return true;
    }
    if (mutate && !negotiated.has(page)) {
      deliver(page, {
        id: req.id,
        type: "error",
        payload: { sessionID },
        error: "queue protocol not negotiated",
      });
      return true;
    }
    return false;
  }

  /** Admits one enqueue (exactly-once by clientOpId). */
  function enqueue(page: Page, req: QueueFrame, p: Record<string, unknown>, sessionID: string, clientOpID: string) {
    const key = `${sessionID}\n${clientOpID}`;
    const seen = ops.get(key);
    const s = sessionOf(sessions, sessionID);
    if (seen) {
      receipt(page, req, sessionID, clientOpID, seen.itemId, seen.outcome, revisionOf(s), seen.error);
      return;
    }
    const item = insertRow(s, clientOpID, String(p.content ?? ""));
    ops.set(key, { itemId: item.id, outcome: "accepted" });
    receipt(page, req, sessionID, clientOpID, item.id, "accepted", revisionOf(s));
    hint(sessionID, revisionOf(s));
  }

  /** Applies one edit/remove under the expectRevision CAS (web_queue.sql). */
  function applyCasMutation(
    page: Page,
    req: QueueFrame,
    p: Record<string, unknown>,
    sessionID: string,
    clientOpID: string,
  ) {
    const key = `${sessionID}\n${clientOpID}`;
    const itemID = String(p.itemId ?? "");
    const s = sessionOf(sessions, sessionID);
    const item = s.items.get(itemID);
    if (!item) {
      receipt(page, req, sessionID, clientOpID, itemID, "failed", revisionOf(s), "not_found");
      return;
    }
    // Rows past the freeze line refuse everything (0 rows on the CAS).
    if (FROZEN_STATES.has(item.state)) {
      receipt(page, req, sessionID, clientOpID, itemID, "frozen", revisionOf(s), "past the freeze line");
      return;
    }
    if (Number(p.expectRevision) !== item.revision) {
      receipt(page, req, sessionID, clientOpID, itemID, "conflict", revisionOf(s), "revision mismatch");
      hint(sessionID, revisionOf(s));
      return;
    }
    if (req.type === "queue_edit") {
      // Edit CAS: only a pending row changes (UpdateWebQueueItemEditCAS).
      if (item.state !== "pending") {
        receipt(page, req, sessionID, clientOpID, itemID, "failed", revisionOf(s), "not_editable");
        return;
      }
      item.content = String(p.content ?? "");
      item.revision += 1;
      ops.set(key, { itemId: itemID, outcome: "accepted" });
      receipt(page, req, sessionID, clientOpID, itemID, "accepted", revisionOf(s));
      hint(sessionID, revisionOf(s));
      return;
    }
    // Remove CAS: pending/failed/uncertain become canceled IN PLACE — the
    // row is retained as canceled history and STAYS in the items list
    // (UpdateWebQueueItemRemoveCAS); done rows are not removable.
    if (item.state === "done" || item.state === "canceled") {
      receipt(page, req, sessionID, clientOpID, itemID, "failed", revisionOf(s), "not_removable");
      return;
    }
    item.state = "canceled";
    item.revision += 1;
    ops.set(key, { itemId: itemID, outcome: "accepted" });
    receipt(page, req, sessionID, clientOpID, itemID, "accepted", revisionOf(s));
    hint(sessionID, revisionOf(s));
  }

  /** Retry: bump the failed/uncertain source, keep it, insert a fresh row. */
  function retry(page: Page, req: QueueFrame, p: Record<string, unknown>, sessionID: string, clientOpID: string) {
    const key = `${sessionID}\n${clientOpID}`;
    const itemID = String(p.itemId ?? "");
    const s = sessionOf(sessions, sessionID);
    const source = s.items.get(itemID);
    if (!source) {
      receipt(page, req, sessionID, clientOpID, itemID, "failed", revisionOf(s), "not_found");
      return;
    }
    if (FROZEN_STATES.has(source.state)) {
      receipt(page, req, sessionID, clientOpID, itemID, "frozen", revisionOf(s), "past the freeze line");
      return;
    }
    if (source.state !== "failed" && source.state !== "uncertain") {
      receipt(page, req, sessionID, clientOpID, itemID, "failed", revisionOf(s), "not_retryable");
      return;
    }
    if (Number(p.expectRevision) !== source.revision) {
      receipt(page, req, sessionID, clientOpID, itemID, "conflict", revisionOf(s), "revision mismatch");
      hint(sessionID, revisionOf(s));
      return;
    }
    // BumpWebQueueItemRetryCAS: the source keeps its state, only its revision
    // serializes; the fresh pending row carries the same content with no old
    // execution identity, keyed by the retry op's own clientOpId.
    source.revision += 1;
    const fresh = insertRow(s, clientOpID, source.content);
    ops.set(key, { itemId: fresh.id, outcome: "accepted" });
    receipt(page, req, sessionID, clientOpID, fresh.id, "accepted", revisionOf(s));
    hint(sessionID, revisionOf(s));
  }

  /** Validates and reserves one fold's refs: pending rows at their revision. */
  function reserveRefs(
    page: Page,
    req: QueueFrame,
    p: Record<string, unknown>,
    sessionID: string,
    clientOpID: string,
  ): QueueBackendItem[] | undefined {
    const s = sessionOf(sessions, sessionID);
    const refs = (p.itemRefs ?? []) as { itemId: string; expectRevision: number }[];
    for (const ref of refs) {
      const item = s.items.get(ref.itemId);
      if (!item) {
        receipt(page, req, sessionID, clientOpID, ref.itemId, "failed", revisionOf(s), "not_found");
        return undefined;
      }
      if (FROZEN_STATES.has(item.state)) {
        receipt(page, req, sessionID, clientOpID, ref.itemId, "frozen", revisionOf(s), "past the freeze line");
        return undefined;
      }
      if (item.state !== "pending") {
        receipt(page, req, sessionID, clientOpID, ref.itemId, "failed", revisionOf(s), "not_foldable");
        return undefined;
      }
      if (Number(ref.expectRevision) !== item.revision) {
        receipt(page, req, sessionID, clientOpID, ref.itemId, "conflict", revisionOf(s), "revision mismatch");
        hint(sessionID, revisionOf(s));
        return undefined;
      }
    }
    // PromoteWebQueueItemCAS per ref: pending -> leased, revision bump.
    const taken: QueueBackendItem[] = [];
    for (const ref of refs) {
      const item = s.items.get(ref.itemId) as QueueBackendItem;
      item.state = "leased";
      item.revision += 1;
      taken.push(item);
    }
    return taken;
  }

  /** Applies one queue_send (idle fold, inject or interrupt). */
  function send(page: Page, req: QueueFrame, p: Record<string, unknown>, sessionID: string, clientOpID: string) {
    const key = `${sessionID}\n${clientOpID}`;
    const seen = ops.get(key);
    const s = sessionOf(sessions, sessionID);
    if (seen) {
      receipt(page, req, sessionID, clientOpID, seen.itemId, seen.outcome, revisionOf(s), seen.error);
      return;
    }
    const mode = String(p.mode ?? "");
    if (mode !== "idle") {
      // A missing active-mode targetToken is the store's typed invalid refusal
      // (invalid{target_token_required}); a stale one is expired{generation_gone}.
      const token = String(p.targetToken ?? "");
      if (!token) {
        ops.set(key, { itemId: "", outcome: "failed", error: "target_token_required" });
        receipt(page, req, sessionID, clientOpID, "", "failed", revisionOf(s), "target_token_required");
        return;
      }
      if (token !== (activeTargets.get(sessionID) ?? "")) {
        ops.set(key, { itemId: "", outcome: "expired", error: "generation_gone" });
        receipt(page, req, sessionID, clientOpID, "", "expired", revisionOf(s), "generation_gone");
        return;
      }
    }
    const refs = reserveRefs(page, req, p, sessionID, clientOpID);
    if (!refs) return;
    const draft = p.draft as { content?: string } | undefined;
    const content = combinedContent(refs, String(draft?.content ?? ""));
    // The intent row IS the aggregate row, inserted into the nonrunnable
    // 'leased' hold carrying the combined fold payload.
    const intent = insertRow(s, clientOpID, content);
    intent.state = "leased";
    if (mode === "interrupt") {
      // Confirmed exact-token cancel: the intent leaves the hold as ordinary
      // pending work (ConfirmWebQueueInterruptIntent) and the reserved refs
      // take the declared canceled state (FoldWebQueueReservedItems). The
      // receipt projection settles accepted -> dispatched.
      intent.state = "pending";
      intent.revision += 1;
      for (const ref of refs) {
        ref.state = "canceled";
        ref.revision += 1;
      }
      ops.set(key, { itemId: intent.id, outcome: "dispatched" });
      receipt(page, req, sessionID, clientOpID, intent.id, "dispatched", revisionOf(s));
      hint(sessionID, revisionOf(s));
      return;
    }
    if (mode === "inject") {
      // Inject intent: stays leased (reserved, never auto-run); its receipt
      // stays accepted until the consume/expiry projection moves it. The
      // refs' reservation identity is the intent id, remembered for expiry.
      ops.set(key, { itemId: intent.id, outcome: "accepted", refs, intentID: intent.id });
      receipt(page, req, sessionID, clientOpID, intent.id, "accepted", revisionOf(s));
      hint(sessionID, revisionOf(s));
      return;
    }
    // Idle fold: the combined row becomes ordinary pending work and the
    // consumed refs are canceled history (they rode into the fold).
    intent.state = "pending";
    intent.revision += 1;
    for (const ref of refs) {
      ref.state = "canceled";
      ref.revision += 1;
    }
    ops.set(key, { itemId: intent.id, outcome: "accepted" });
    receipt(page, req, sessionID, clientOpID, intent.id, "accepted", revisionOf(s));
    hint(sessionID, revisionOf(s));
  }

  /** Answers queue_status with the settled receipts for the listed op ids. */
  function status(page: Page, req: QueueFrame, p: Record<string, unknown>, sessionID: string) {
    const ids = (p.clientOpIds ?? []) as string[];
    const s = sessionOf(sessions, sessionID);
    const reportMissing = p.reportMissing === true;
    for (const op of ids) {
      const seen = ops.get(`${sessionID}\n${op}`);
      if (!seen) {
        // Unknown ids stay silent unless reportMissing opts in: each one then
        // answers itself as missing — the client's explicit replay release.
        // Status receipts carry no error field.
        if (reportMissing) {
          receipt(page, req, sessionID, op, "", "missing", revisionOf(s), undefined, true);
        }
        continue;
      }
      receipt(page, req, sessionID, op, seen.itemId, seen.outcome, revisionOf(s), undefined, true);
    }
  }

  return {
    gates,
    get dropNextReceipt() {
      return state.dropNextReceipt;
    },
    set dropNextReceipt(v: boolean) {
      state.dropNextReceipt = v;
    },
    get dropNextMutation() {
      return state.dropNextMutation;
    },
    set dropNextMutation(v: boolean) {
      state.dropNextMutation = v;
    },
    get holdProbes() {
      return state.holdProbes;
    },
    set holdProbes(v: boolean) {
      state.holdProbes = v;
    },
    get holdStatuses() {
      return state.holdStatuses;
    },
    set holdStatuses(v: boolean) {
      state.holdStatuses = v;
    },
    releaseProbes,
    releaseStatuses,
    bumpRevision(sessionID: string) {
      for (const it of sessionOf(sessions, sessionID).items.values()) it.revision += 1;
    },
    setActiveTarget(sessionID: string, token: string) {
      activeTargets.set(sessionID, token);
      hint(sessionID, revisionOf(sessionOf(sessions, sessionID)) + 1);
    },
    setItemState(sessionID: string, itemID: string, stateName: string) {
      const s = sessionOf(sessions, sessionID);
      const item = s.items.get(itemID);
      if (!item) return;
      item.state = stateName;
      item.revision += 1;
      hint(sessionID, revisionOf(s));
    },
    expireInject(sessionID: string, clientOpID: string) {
      const key = `${sessionID}\n${clientOpID}`;
      const op = ops.get(key);
      const s = sessionOf(sessions, sessionID);
      if (!op || op.outcome !== "accepted" || !op.intentID) return;
      // ReleaseWebQueueInjectIntent: the intent leaves the hold as canceled
      // history carrying the typed reason; the draft stays recoverable in it.
      const intent = s.items.get(op.intentID);
      if (intent && intent.state === "leased") {
        intent.state = "canceled";
        intent.lastError = "generation_gone";
        intent.revision += 1;
      }
      // The reserved refs leave the hold: restored to pending (revision bump).
      for (const ref of op.refs ?? []) {
        if (ref.state !== "leased") continue;
        ref.state = "pending";
        ref.revision += 1;
      }
      // Receipt projection by id (SetWebQueueOpsOutcomeForInjectItem): the
      // stored receipt moves accepted -> expired, so a later replay or
      // status answers the settled outcome. NO unsolicited receipt frame:
      // the hint alone tells clients to resnapshot.
      ops.set(key, { ...op, outcome: "expired", error: "generation_gone" });
      hint(sessionID, revisionOf(s));
    },
    items(sessionID: string): QueueBackendItem[] {
      return [...sessionOf(sessions, sessionID).items.values()].filter(isLive);
    },
    history(sessionID: string): QueueBackendItem[] {
      return [...sessionOf(sessions, sessionID).items.values()].filter(isCanceled);
    },
    attach(page: Page, dispatch: (json: string) => Promise<unknown>) {
      dispatchers.set(page, dispatch);
    },
    async receive(page: Page, json: string) {
      const req = JSON.parse(json) as QueueFrame;
      const p = (req.payload ?? {}) as Record<string, unknown>;
      const sessionID = String(p.sessionID ?? "");
      if (req.type === "__reopen") {
        negotiated.delete(page);
        return;
      }
      // Deterministic seam: swallow the next mutation frame entirely — the
      // client sent it but the server never saw it (an op the status must
      // later report missing).
      if (state.dropNextMutation && MUTATION_TYPES.has(req.type)) {
        state.dropNextMutation = false;
        return;
      }
      if (req.type === "queue_snapshot") {
        if (!gates.wired) {
          gated(page, req, sessionID, false);
          return;
        }
        negotiated.add(page);
        stateReply(page, req, sessionID);
        return;
      }
      const clientOpID = opIDOf(p);
      if (req.type === "queue_enqueue" && !gated(page, req, sessionID, true)) {
        enqueue(page, req, p, sessionID, clientOpID);
        return;
      }
      if ((req.type === "queue_edit" || req.type === "queue_remove") && !gated(page, req, sessionID, true)) {
        applyCasMutation(page, req, p, sessionID, clientOpID);
        return;
      }
      if (req.type === "queue_retry" && !gated(page, req, sessionID, true)) {
        retry(page, req, p, sessionID, clientOpID);
        return;
      }
      if (req.type === "queue_send" && !gated(page, req, sessionID, true)) {
        send(page, req, p, sessionID, clientOpID);
        return;
      }
      if (req.type === "queue_status") status(page, req, p, sessionID);
    },
    reset() {
      sessions.clear();
      ops.clear();
      negotiated.clear();
      held.length = 0;
      heldStatuses.length = 0;
      activeTargets.clear();
      gates.wired = true;
      state.dropNextReceipt = false;
      state.dropNextMutation = false;
      state.ackLost = false;
      state.holdProbes = false;
      state.holdStatuses = false;
    },
  };
}

/** Swallows a dispatch that raced the socket teardown. */
function ignoreDelivery() {
  /* the reply raced a reload; the reconnected client re-pulls a snapshot */
}
