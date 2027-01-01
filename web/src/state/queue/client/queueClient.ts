import { QUEUE_ROLLBACK } from "../rollback.ts";
import { failOp } from "./failOp.ts";
import { applyReceipt } from "./settle.ts";
import type { Draft, Op } from "./settle.ts";
import { SnapshotPager } from "./snapshots.ts";
import { Recovery } from "./recovery.ts";
import type { PageAction, PageBuffer, PageCorr } from "./snapshots.ts";
import type {
  QueueExecutionPayload,
  QueueHintPayload,
  QueueItem,
  QueueReceiptPayload,
  QueueRefusal,
  QueueSendMode,
  QueueStatePayload,
  QueueView,
  RejectedDraft,
  WireAttachment,
} from "./wire.ts";
import type { AttachmentDescriptor } from "./wire.ts";
import { isAttachmentCountWithinLimit } from "../../../domain/attachmentLimit/isAttachmentCountWithinLimit.ts";

export type {
  AttachmentDescriptor,
  QueueExecutionPayload,
  QueueHintPayload,
  QueueItem,
  QueueReceiptPayload,
  QueueRefusal,
  QueueSendMode,
  QueueStatePayload,
  QueueView,
  RejectedDraft,
  WireAttachment,
} from "./wire.ts";
// QUEUE_ROLLBACK is a value export from ./rollback.ts (one runtime export
// per file house rule); snapshot paging lives in ./snapshots.ts.

/** Transport write: returns false when the frame could not be handed off. */
export type SendFn = (type: string, payload: Record<string, unknown>, id: string) => boolean;

/** True while the session's UI is blocked from queue work (legacy gate). */
export type BlockedFn = (sessionID: string) => boolean;

/** Change notification for view owners. */
export type ChangedFn = () => void;

/** An immutable item reference for CAS mutations. */
export interface ItemRef {
  id: string;
  revision: number;
}

/** Per-session client state. */
interface SessionState {
  negotiated: boolean;
  /** Active-control capability echoed by the granting probe. */
  capActive: boolean;
  /** The last probe failed: an owned session retries it after a growing delay. */
  probeFailed: boolean;
  /** Recovery ticks since the failure. */
  probeRetryTicks: number;
  /** Ticks to wait before the next probe. */
  probeRetryDelay: number;
  /** A definitive server response says this connection cannot use queue v1. */
  probeUnsupported: boolean;
  /** A valid probe arrived while the legacy gate blocked: confirmed waiting. */
  confirmedWaiting: boolean;
  items: QueueItem[];
  sessionStoppedCount: number;
  revision: number;
  epoch: number;
  activeTarget?: string;
  error?: string;
  refusal?: QueueRefusal;
  rejected: RejectedDraft[];
  restoredDraft?: RejectedDraft;
  pending: Map<string, Op>;
  recovery: Recovery;
  probeID?: string;
  page?: PageBuffer;
  /** Per-session paging correlation; head replies bump its generation. */
  pager: SnapshotPager;
}

/** What an outstanding frame id was for, for correlated error handling. */
type FrameKind = "probe" | "snapshot" | "status" | "mutation";
/** One registered outstanding frame, for correlated replies and errors. */
interface FrameReg {
  sessionID: string;
  kind: FrameKind;
  opID?: string;
  /** Snapshot correlation: generation plus expected continuation token. */
  page?: PageCorr;
  sentAt?: number;
}

const PROTOCOL = 1;
const SNAPSHOT_PATIENCE_MS = 15_000;

/**
 * Converts a composer attachment to the wire descriptor: the legacy `data`
 * base64 becomes `base64` only at this send edge.
 *
 * @param a - the composer attachment
 * @returns the wire descriptor
 */
const toWire = (a: WireAttachment): AttachmentDescriptor => ({
  fileName: a.fileName,
  mimeType: a.mimeType,
  base64: a.data,
});

const toWireAll = (attachments: readonly WireAttachment[]): AttachmentDescriptor[] => attachments.map(toWire);

const copyInput = (a: WireAttachment): WireAttachment => ({ fileName: a.fileName, mimeType: a.mimeType, data: a.data });

/** A foldable row: eligible rows only (plan §4.3). */
const isSendable = (item: QueueItem): boolean => item.state === "pending";

const addAttachments = (sum: number, row: QueueItem): number => sum + (row.attachments?.length ?? 0);

/** The server counts the attachments of the folded rows and of the draft as one message. */
const fitsTogether = (rows: readonly QueueItem[], attachments: readonly WireAttachment[]): boolean =>
  isAttachmentCountWithinLimit(rows.reduce(addAttachments, attachments.length));

const toRef = (item: QueueItem): { itemId: string; expectRevision: number } => ({
  itemId: item.id,
  expectRevision: item.revision,
});

/**
 * Casts an unknown event payload to a typed one; shapes are trusted from the
 * server (the transport authenticated the connection).
 *
 * @param payload - the raw payload
 * @returns the typed payload
 */
const asPayload = <T>(payload: unknown): T => payload as T;

/**
 * The v1 queue client core (plan §5.4, §2, §3): probe handshake, snapshots
 * with validated paged accumulation, CAS mutations, retained drafts.
 *
 * Ownership is granted per session when the correlated probe reply
 * (`queueProtocol: 1`, `capNormal`, matching id and session) arrives and the
 * session is not blocked, then stays sticky across disconnects. Rollback
 * disables probes and therefore ownership entirely. After a reconnect sent ops
 * wait for their status; missing and parked ops then go out in the user's order
 * with their stored payload and op id. Accepted ops are never replayed and
 * never translated to legacy frames.
 */
export class QueueClient {
  private readonly send: SendFn;
  private readonly blockedFn: BlockedFn;
  private readonly changed: ChangedFn;
  private readonly sessions = new Map<string, SessionState>();
  private readonly owned = new Set<string>();
  private readonly frames = new Map<string, FrameReg>();
  private selected?: string;
  private counter = 0;

  /** Creates a client over transport, gate and change callbacks. */
  public constructor(send: SendFn, blocked: BlockedFn, changed: ChangedFn) {
    this.send = send;
    this.blockedFn = blocked;
    this.changed = changed;
  }

  /**
   * Reconnects by probing the selected session and owned sessions with pending
   * work, then polls sent operations. Parked replay waits for each handshake;
   * idle owned sessions are not probed. Rollback disables queue traffic.
   */
  public connect(): void {
    if (QUEUE_ROLLBACK) return;
    for (const state of this.sessions.values()) {
      state.recovery.reset(state.pending);
      state.negotiated = false;
      state.probeID = undefined;
      state.page = undefined;
      state.activeTarget = undefined;
      state.capActive = false;
      state.probeRetryTicks = 0;
      state.probeUnsupported = false;
    }
    this.frames.clear();
    for (const sessionID of this.owned) {
      if (sessionID === this.selected || this.sessions.get(sessionID)?.pending.size) this.probe(sessionID);
    }
    if (this.selected && !this.owned.has(this.selected)) this.probe(this.selected);
    this.pollStatus();
    this.changed();
  }

  /**
   * Drops the connection-scoped negotiation and probe/snapshot correlation;
   * ownership is sticky and survives, blocked sessions re-probe via refresh.
   */
  public disconnect(): void {
    for (const state of this.sessions.values()) {
      state.negotiated = false;
      state.probeID = undefined;
      state.page = undefined;
      state.activeTarget = undefined;
      state.capActive = false;
      state.probeRetryTicks = 0;
    }
    this.frames.clear();
    this.changed();
  }

  /** Selects and refreshes one session. */
  public select(sessionID: string): void {
    this.selected = sessionID;
    // An explicit selection retries a failed probe at once. An owned session on an
    // unsupported server waits for a reconnect: enqueue must go on refusing.
    const state = this.sessions.get(sessionID);
    if (state) {
      state.probeFailed = false;
      if (!this.owned.has(sessionID)) state.probeUnsupported = false;
    }
    this.refresh(sessionID);
  }

  /**
   * Refreshes a negotiated session's snapshot and drains eligible parked ops.
   * Unnegotiated sessions are probed, subject to unsupported-server and retry
   * backoff rules; successful negotiation drains parked work.
   *
   * @param sessionID - the session to refresh
   */
  public refresh(sessionID: string): void {
    if (QUEUE_ROLLBACK) return;
    const state = this.sessions.get(sessionID);
    // Owned but unnegotiated (e.g. not selected during reconnect) re-probes.
    if (!this.owned.has(sessionID) || !state?.negotiated) {
      if (state?.probeUnsupported) return;
      if (state?.probeFailed) {
        if (!this.owned.has(sessionID)) return;
        state.probeRetryTicks += 1;
        if (state.probeRetryTicks < state.probeRetryDelay) return;
        state.probeFailed = false;
        state.probeRetryTicks = 0;
      }
      this.probe(sessionID);
      this.changed();
      return;
    }
    const live = state;
    this.replayParked(sessionID);
    // A fresh head always recovers a dropped continuation buffer.
    this.requestHead(sessionID, live);
    this.changed();
  }

  /**
   * Asks status (reportMissing) for every SENT pending op of every session;
   * parked ops never appear — they replay after the probe handshake.
   */
  private pollStatus(): void {
    if (QUEUE_ROLLBACK) return;
    for (const [sid, state] of this.sessions) {
      const sent: string[] = [];
      for (const [opID, op] of state.pending) if (!op.parked) sent.push(opID);
      if (!sent.length) continue;
      // Replies are matched by op id, so an older poll's registration can go.
      for (const [fid, reg] of this.frames) if (reg.sessionID === sid && reg.kind === "status") this.frames.delete(fid);
      this.sendFrame("status", sid, "queue_status", {
        sessionID: sid,
        clientOpIds: sent,
        reportMissing: true,
      });
    }
  }

  /**
   * Consumes one transport message; every queue frame is consumed, plus any
   * correlated error reply.
   *
   * @param msg - the decoded frame
   * @returns true when the frame belongs to the queue client
   */
  public receive(msg: { type: string; id?: string; payload?: unknown; error?: string }): boolean {
    switch (msg.type) {
      case "queue_state":
        this.onState(asPayload<QueueStatePayload>(msg.payload), msg.id);
        return true;
      case "queue_receipt":
        this.onReceipt(asPayload<QueueReceiptPayload>(msg.payload), msg.id);
        return true;
      case "queue_hint":
        this.onHint(asPayload<QueueHintPayload>(msg.payload));
        return true;
      case "queue_execution":
        this.onExecution(asPayload<QueueExecutionPayload>(msg.payload));
        return true;
      default:
        return this.onError(msg);
    }
  }

  /** Returns sticky ownership for a session. */
  public owns(sessionID: string): boolean {
    return this.owned.has(sessionID);
  }

  /**
   * The renderable queue view of one session; `blocked` is true only for a
   * session confirmed waiting by a valid probe under the legacy gate — not
   * merely for an owned one.
   *
   * @param sessionID - the session to view
   * @returns the current view
   */
  public view(sessionID: string): QueueView {
    const state = this.sessions.get(sessionID);
    return {
      owned: this.owns(sessionID),
      blocked: this.blockedFn(sessionID) && state?.confirmedWaiting === true,
      items: state ? [...state.items] : [],
      sessionStoppedCount: state?.sessionStoppedCount ?? 0,
      error: state?.error ?? state?.recovery.error(),
      refusal: state?.refusal,
      activeTarget: state?.activeTarget,
      pending: state ? state.pending.size : 0,
      rejected: state ? [...state.rejected] : [],
    };
  }

  /**
   * Admits one item. True means the draft is accounted for — in flight or
   * parked with its exact payload and op id — even when offline or later
   * refused. False only when the client cannot take the draft at all.
   *
   * @param sessionID - target session
   * @param content - message text
   * @param attachments - composer attachments (legacy shape)
   * @returns whether the client took the draft
   */
  public enqueue(sessionID: string, content: string, attachments: readonly WireAttachment[]): boolean {
    if (!isAttachmentCountWithinLimit(attachments.length)) return false;
    if (QUEUE_ROLLBACK || !this.owns(sessionID) || this.sessions.get(sessionID)?.probeUnsupported) return false;
    const state = this.session(sessionID);
    const opID = this.opID();
    const payload: Record<string, unknown> = {
      sessionID,
      clientOpId: opID,
      content,
      attachments: toWireAll(attachments),
    };
    const draft: Draft = { content, attachments: attachments.map(copyInput) };
    const parked = this.parkedCount(sessionID) > 0;
    const ok = parked ? false : this.sendFrame("mutation", sessionID, "queue_enqueue", payload, opID);
    state.pending.set(opID, { type: "queue_enqueue", payload, opID, draft, parked: !ok });
    this.changed();
    return true;
  }

  /**
   * Folds the eligible rows plus a new draft into ONE combined `queue_send`
   * op (one op per fold, never one per row); without a live token the draft
   * is retained, never guessed at.
   *
   * @param sessionID - target session
   * @param mode - inject or interrupt (both active-control)
   * @param content - the new draft text
   * @param attachments - the new draft attachments
   * @returns true when the fold was sent or its draft retained
   */
  public fold(
    sessionID: string,
    mode: QueueSendMode,
    content: string,
    attachments: readonly WireAttachment[],
  ): boolean {
    if (!isAttachmentCountWithinLimit(attachments.length)) return false;
    if (QUEUE_ROLLBACK || !this.owns(sessionID) || this.sessions.get(sessionID)?.probeUnsupported) return false;
    const state = this.session(sessionID);
    const target = state.activeTarget;
    if (!target) {
      state.rejected = [
        ...state.rejected,
        { id: this.opID(), content, attachments: attachments.map(copyInput) },
      ];
      this.changed();
      return true;
    }
    const rows = state.items.filter(isSendable);
    if (!fitsTogether(rows, attachments)) return false;
    const refs = rows.map(toRef);
    const draft: Draft = { content, attachments: attachments.map(copyInput) };
    return this.sendFold(sessionID, mode, refs, draft, target, state);
  }

  /**
   * Applies one user action to a server item by CAS; idle needs no token,
   * active modes do, and edits carry content plus attachments.
   *
   * @param sessionID - target session
   * @param item - the item reference (id + revision to CAS on)
   * @param action - edit | remove | retry | idle | inject | interrupt
   * @param content - the new text, for edit and active modes
   * @param attachments - the new attachments, for edit
   * @returns true when the frame was written
   */
  public act(
    sessionID: string,
    item: Readonly<ItemRef>,
    action: "edit" | "remove" | "retry" | "idle" | "inject" | "interrupt",
    content?: string,
    attachments: readonly WireAttachment[] = [],
  ): boolean {
    if (QUEUE_ROLLBACK || !this.owns(sessionID) || this.sessions.get(sessionID)?.probeUnsupported) return false;
    const state = this.session(sessionID);
    const clientOpId = this.opID();
    if (action === "edit") {
      if (!isAttachmentCountWithinLimit(attachments.length)) return false;
      const payload: Record<string, unknown> = {
        sessionID,
        clientOpId,
        itemId: item.id,
        expectRevision: item.revision,
        content,
        attachments: toWireAll(attachments),
      };
      // An unsent edit is not parked: the editor keeps the text, and cancelling it must cancel the edit.
      if (!this.sendFrame("mutation", sessionID, "queue_edit", payload, clientOpId)) return false;
      const draft: Draft = { content: content ?? "", attachments: attachments.map(copyInput) };
      state.pending.set(clientOpId, { type: "queue_edit", payload, opID: clientOpId, draft, parked: false });
      this.changed();
      return true;
    }
    if (action === "remove" || action === "retry") {
      const payload: Record<string, unknown> = {
        sessionID,
        clientOpId,
        itemId: item.id,
        expectRevision: item.revision,
      };
      const type = action === "remove" ? "queue_remove" : "queue_retry";
      const ok = this.sendFrame("mutation", sessionID, type, payload, clientOpId);
      state.pending.set(clientOpId, { type, payload, opID: clientOpId, parked: !ok });
      this.changed();
      return ok;
    }
    const payload: Record<string, unknown> = {
      sessionID,
      clientOpId,
      itemRefs: [{ itemId: item.id, expectRevision: item.revision }],
      mode: action,
    };
    if (action !== "idle") {
      if (!fitsTogether(state.items.filter((row) => row.id === item.id), attachments)) return false;
      // Active modes need a live token; honest absence, never a guess.
      if (!state.activeTarget) return false;
      if (!state.capActive) return false;
      payload.targetToken = state.activeTarget;
      payload.draft = { content: content ?? "", attachments: toWireAll(attachments) };
    }
    const ok = this.sendFrame("mutation", sessionID, "queue_send", payload, clientOpId);
    const draft: Draft = { content: content ?? "", attachments: attachments.map(copyInput) };
    state.pending.set(clientOpId, { type: "queue_send", payload, opID: clientOpId, draft, parked: !ok });
    this.changed();
    return ok;
  }

  /** Whether this client holds local drafts or pending operations. */
  public hasWork(): boolean {
    for (const state of this.sessions.values()) {
      if (state.rejected.length) return true;
      if (state.pending.size) return true;
    }
    return false;
  }

  /** Counts the ops waiting for a connection, in one session or in all. */
  public parkedCount(sessionID?: string): number {
    let count = 0;
    for (const [sid, state] of this.sessions) {
      if (sessionID && sid !== sessionID) continue;
      for (const op of state.pending.values()) if (op.parked) count += 1;
    }
    return count;
  }

  /** True while an answer to the last snapshot of a session may still come. */
  private snapshotRecent(sessionID: string): boolean {
    const since = Date.now() - SNAPSHOT_PATIENCE_MS;
    for (const { sessionID: owner, sentAt } of this.frames.values()) {
      if (owner === sessionID && sentAt !== undefined && sentAt > since) return true;
    }
    return false;
  }

  /**
   * Periodically polls every sent op and refreshes the active session and owned
   * sessions with work. A recent snapshot is left alone: asking again supersedes
   * it, and with slow answers none would ever arrive.
   *
   * @param activeID - the active session, if any
   */
  public recoverOwned(activeID?: string | null): void {
    if (QUEUE_ROLLBACK) return;
    if (activeID && !this.snapshotRecent(activeID)) this.refresh(activeID);
    for (const sessionID of this.owned) {
      if (sessionID === activeID) continue;
      const state = this.sessions.get(sessionID);
      if ((state?.pending.size || state?.probeFailed) && !this.snapshotRecent(sessionID)) this.refresh(sessionID);
    }
    this.pollStatus();
    this.changed();
  }

  /**
   * Drops one retained draft.
   *
   * @param sessionID - the session holding the draft
   * @param id - the draft op id
   */
  public dismiss(sessionID: string, id: string): void {
    const state = this.sessions.get(sessionID);
    if (!state) return;
    const next = state.rejected.filter((draft) => draft.id !== id);
    if (next.length === state.rejected.length) return;
    state.rejected = next;
    this.changed();
  }

  /** Hands a rejected draft back to the composer of its session. */
  public restoreDraft(sessionID: string, id: string): boolean {
    const state = this.sessions.get(sessionID);
    if (!state || state.restoredDraft) return false;
    const draft = state.rejected.find((entry) => entry.id === id);
    if (!draft) return false;
    state.rejected = state.rejected.filter((entry) => entry.id !== id);
    state.restoredDraft = { ...draft, attachments: draft.attachments.map(copyInput) };
    this.changed();
    return true;
  }

  /** Takes a restored draft once the session's composer is active. */
  public takeRestoredDraft(sessionID: string): RejectedDraft | undefined {
    const state = this.sessions.get(sessionID);
    const draft = state?.restoredDraft;
    if (state) state.restoredDraft = undefined;
    return draft;
  }

  /** Sends the initial ownership probe. */
  private probe(sessionID: string): void {
    const state = this.session(sessionID);
    if (state.recovery.probing(state.probeID)) return;
    const id = this.frameID();
    state.probeID = id;
    const corr = state.pager.head();
    if (!this.send("queue_snapshot", { sessionID, queueProtocol: PROTOCOL }, id)) {
      state.probeID = undefined;
      return;
    }
    state.recovery.probeAt = Date.now();
    this.frames.set(id, { sessionID, kind: "probe", page: corr, sentAt: Date.now() });
    this.supersedeStalePages(sessionID, id);
  }

  /**
   * Drops older outstanding snapshot/probe registrations of one session, so a
   * stale reply can neither commit nor answer with a typed error.
   *
   * @param sessionID - the session whose stale frames go away
   * @param keep - the frame id of the new head to preserve
   */
  private supersedeStalePages(sessionID: string, keep: string): void {
    for (const [fid, reg] of this.frames) {
      if (fid !== keep && reg.sessionID === sessionID && (reg.kind === "snapshot" || reg.kind === "probe")) {
        this.frames.delete(fid);
      }
    }
  }

  /** Sends one combined active-control operation. */
  private sendFold(
    sessionID: string,
    mode: string,
    refs: { itemId: string; expectRevision: number }[],
    draft: Draft,
    target: string,
    state: SessionState,
  ): boolean {
    const opID = this.opID();
    const payload: Record<string, unknown> = {
      sessionID,
      clientOpId: opID,
      itemRefs: refs,
      draft: { content: draft.content, attachments: draft.attachments.map(toWire) },
      mode,
      targetToken: target,
    };
    const ok = this.sendFrame("mutation", sessionID, "queue_send", payload, opID);
    state.pending.set(opID, { type: "queue_send", payload, opID, draft, parked: !ok });
    this.changed();
    return true;
  }

  /**
   * Applies a `queue_state` reply.
   *
   * A probe reply grants ownership only on the full correlation (id, session,
   * protocol echo, capNormal) without the blocked gate; pages are validated
   * against the pinned revision and accumulate until the list is complete.
   * Nothing replays on the snapshot itself: unsettled sent ops wait for their
   * explicit status release (an accepted receipt settles, a missing one
   * replays), so a lost-ack op never goes out before its outcome is known.
   *
   * @param p - the snapshot payload
   * @param id - the correlated frame id, if any
   */
  private onState(p: QueueStatePayload, id?: string): void {
    const sessionID = p.sessionID;
    const state = this.session(sessionID);
    // Consume only correlated replies for this session.
    const reg = id ? this.frames.get(id) : undefined;
    if (!reg || reg.sessionID !== sessionID) return;
    this.frames.delete(id ?? "");
    // Apply snapshot/probe replies only for the current head generation.
    if ((reg.kind === "snapshot" || reg.kind === "probe") &&
        (!reg.page || reg.page.generation !== state.pager.current)) {
      return;
    }
    if (reg.kind === "probe") {
      state.probeID = undefined;
      const capable = p.queueProtocol === PROTOCOL && p.capabilities?.capNormal === true;
      if (!capable) {
        // Unsupported servers never take ownership or receive queue mutations.
        state.probeUnsupported = true;
        state.probeFailed = false;
        this.changed();
        return;
      }
      if (!this.owned.has(sessionID) && this.blockedFn(sessionID)) {
        // Valid probe while the legacy gate blocks: confirmed waiting. Only
        // NEW ownership is gated — sticky-owned sessions stay owned, so a
        // fast legacy send can't strand a negotiated session on reconnect.
        state.confirmedWaiting = true;
        this.changed();
        return;
      }
      this.owned.add(sessionID);
      state.confirmedWaiting = false;
      state.probeFailed = false;
      state.negotiated = true;
      state.capActive = p.capabilities?.capActive === true;
      state.probeUnsupported = false;
      state.probeRetryTicks = 0;
      state.probeRetryDelay = 1;
      this.replayParked(sessionID);
    } else if (!this.owned.has(sessionID)) {
      return;
    }
    if (reg.kind === "snapshot" && reg.page) {
      this.runPageAction(sessionID, state, state.pager.apply(state, p, reg.page));
    } else if (reg.kind === "probe" && reg.page) {
      this.runPageAction(sessionID, state, state.pager.apply(state, p, reg.page));
    }
    this.changed();
  }

  /**
   * Sends a fresh head snapshot request, dropping any open page buffer.
   *
   * @param sessionID - the session
   * @param state - its state, when already loaded
   */
  private requestHead(sessionID: string, state?: SessionState): void {
    if (!state) return;
    state.page = undefined;
    // A fresh head supersedes every older snapshot/probe registration.
    const keep = this.frameID();
    const corr = state.pager.head();
    const ok = this.send("queue_snapshot", { sessionID }, keep);
    if (ok) {
      this.frames.set(keep, { sessionID, kind: "snapshot", page: corr, sentAt: Date.now() });
      this.supersedeStalePages(sessionID, keep);
    }
  }

  /**
   * Acts on a page decision: commits a settled buffer, restarts from the head
   * on a moved or tokenless snapshot, or asks the pinned continuation.
   *
   * @param sessionID - the session
   * @param state - its state
   * @param action - the pager decision
   */
  private runPageAction(sessionID: string, state: SessionState, action: PageAction): void {
    if (action.kind === "settled") {
      state.items = action.items;
      state.sessionStoppedCount = action.sessionStoppedCount;
      state.revision = action.revision;
      state.epoch = action.epoch;
      // The active token exists only where the server exercises active control.
      state.activeTarget = state.capActive ? action.activeTarget : undefined;
      state.error = undefined;
      state.page = undefined;
      return;
    }
    if (action.kind === "restart") this.requestHead(sessionID, state);
    if (action.kind !== "continue") return;
    const page = state.page;
    if (!page?.pageToken) return;
    const corr = state.pager.continuation(page);
    this.sendFrame("snapshot", sessionID, "queue_snapshot", {
      sessionID,
      pageToken: page.pageToken,
      donePageToken: page.donePageToken,
    }, undefined, corr);
  }

  /**
   * Applies a receipt (see settle.ts). The snapshot revision never advances
   * here: a refresh re-fetches instead.
   *
   * @param p - the receipt payload
   */
  private onReceipt(p: QueueReceiptPayload, id?: string): void {
    const state = this.session(p.sessionID);
    const op = p.clientOpId ? state.pending.get(p.clientOpId) : undefined;
    if (p.outcome === "missing" && state.recovery.isStaleMissing(op, id)) return;
    const action = applyReceipt(state, p);
    if (action.kind === "ignored") return;
    if (p.clientOpId) state.recovery.release(p.clientOpId);
    if (action.kind === "replay") {
      action.op.parked = true;
      if (state.negotiated) this.replayParked(p.sessionID);
    } else {
      if (action.kind === "settled") {
        for (const [fid, fr] of this.frames) if (fr.opID === action.opID) this.frames.delete(fid);
      }
      if (this.owned.has(p.sessionID)) this.refresh(p.sessionID);
    }
    this.changed();
  }

  /**
   * Refreshes a confirmed session on a hint with an unseen revision; stale
   * hints and unconfirmed sessions are ignored.
   *
   * @param p - the hint payload
   */
  private onHint(p: QueueHintPayload): void {
    const state = this.sessions.get(p.sessionID);
    if (!state || !this.owned.has(p.sessionID) || p.queueRevision <= state.revision) return;
    this.refresh(p.sessionID);
  }

  /**
   * Refreshes a confirmed session after an execution event moved it forward.
   *
   * @param p - the execution payload
   */
  private onExecution(p: QueueExecutionPayload): void {
    if (!this.owned.has(p.sessionID)) return;
    this.refresh(p.sessionID);
  }

  /**
   * Handles correlated error replies: probe errors leave the session
   * unowned with the typed error; mutation errors record the typed refusal
   * and retain the draft; unknown ids are not consumed.
   *
   * @param msg - the error frame
   * @returns true when the error was this client's outstanding frame
   */
  private onError(msg: { type: string; id?: string; error?: string }): boolean {
    if (msg.type !== "error") return false;
    const reg = msg.id ? this.frames.get(msg.id) : undefined;
    if (!reg) return false;
    this.frames.delete(msg.id ?? "");
    const state = this.session(reg.sessionID);
    const error = msg.error ?? "queue wire error";
    if (reg.kind === "probe") {
      state.probeID = undefined;
      state.probeUnsupported =
        error === "queue wire disabled" ||
        error === "queue protocol not negotiated" ||
        error === "unsupported queue protocol";
      state.probeFailed = !state.probeUnsupported;
      state.probeRetryTicks = 0;
      if (state.probeFailed) state.probeRetryDelay = Math.min(8, Math.max(2, state.probeRetryDelay * 2));
      state.error = error;
    } else if (reg.kind === "mutation") {
      if (reg.opID) state.recovery.release(reg.opID);
      failOp(state, reg.opID, error);
      if (state.negotiated) this.replayParked(reg.sessionID);
    } else if (reg.kind === "snapshot") {
      state.error = error;
      state.page = undefined;
    }
    this.changed();
    return true;
  }

  /**
   * Drains parked operations in insertion order after negotiation, preserving
   * their exact payload and op id. A failed transport write leaves that op and
   * all later parked operations in place for a subsequent recovery attempt.
   *
   * @param sessionID - the session to replay
   */
  private replayParked(sessionID: string): void {
    const state = this.session(sessionID);
    if (!state.negotiated) return;
    state.recovery.replayParked(state.pending, (op) => {
      if (!this.sendFrame("mutation", sessionID, op.type, op.payload, op.opID)) return undefined;
      return this.counter;
    });
  }

  /**
   * Returns the per-session state, creating an empty one on first sight.
   *
   * @param sessionID - the session key
   * @returns the session state
   */
  private session(sessionID: string): SessionState {
    let state = this.sessions.get(sessionID);
    if (!state) {
      state = {
        negotiated: false,
        capActive: false,
        probeFailed: false,
        probeRetryTicks: 0,
        probeRetryDelay: 1,
        probeUnsupported: false,
        confirmedWaiting: false,
        items: [],
        sessionStoppedCount: 0,
        revision: 0,
        epoch: 0,
        rejected: [],
        restoredDraft: undefined,
        pending: new Map(),
        recovery: new Recovery(),
        pager: new SnapshotPager(),
      };
      this.sessions.set(sessionID, state);
    }
    return state;
  }

  /**
   * Mints the next transport frame id.
   *
   * @returns a fresh frame id
   */
  private frameID(): string {
    this.counter += 1;
    return `qf-${this.counter}`;
  }

  /**
   * Sends one frame and registers its id for correlated error handling.
   *
   * @param kind - what the frame is for
   * @param sessionID - the session it targets
   * @param type - the frame type
   * @param payload - the frame payload
   * @param opID - the mutation op id, when the frame carries one
   * @returns the transport result
   */
  private sendFrame(
    kind: FrameKind,
    sessionID: string,
    type: string,
    payload: Record<string, unknown>,
    opID?: string,
    corr?: PageCorr,
  ): boolean {
    if (kind === "mutation") {
      const state = this.sessions.get(sessionID);
      if (!state?.negotiated || state.recovery.blocked(state.pending, opID)) return false;
    }
    const id = this.frameID();
    const ok = this.send(type, payload, id);
    if (ok) this.frames.set(id, { sessionID, kind, opID, page: corr, sentAt: corr ? Date.now() : undefined });
    return ok;
  }

  /**
   * Mints a browser-side op id; the server's exactly-once key.
   *
   * @returns a fresh op id
   */
  private opID(): string {
    this.counter += 1;
    return `wqop-${this.counter}-${crypto.randomUUID()}`;
  }
}
