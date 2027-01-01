/**
 * What becomes of one outstanding mutation when its receipt arrives. A draft is
 * dropped only once the server has finished with it.
 */

import { retain } from "./retain.ts";
import type { QueueReceiptPayload, QueueRefusal, RejectedDraft, WireAttachment } from "./wire.ts";

/** Draft retained alongside an op. */
export interface Draft {
  content: string;
  attachments: WireAttachment[];
}

/** One outstanding mutation: parked (never delivered) or sent, awaiting its outcome. */
export interface Op {
  type: string;
  payload: Record<string, unknown>;
  opID: string;
  draft?: Draft;
  parked: boolean;
  /** Frame id of the latest successful replay, used to reject stale missing receipts. */
  lastMutationFrame?: number;
  /** An accepted inject or interrupt: open until dispatched, expired or uncertain. */
  accepted?: boolean;
}

/** The slice of session state settlement reads and writes. */
export interface OpState {
  pending: Map<string, Op>;
  rejected: RejectedDraft[];
  refusal?: QueueRefusal;
}

/** What the client should do after one receipt. */
export type ReceiptAction =
  | { kind: "ignored" }
  | { kind: "replay"; op: Op }
  | { kind: "changed" }
  | { kind: "settled"; opID: string };

/** An accepted active-control send is only armed: it can still expire. */
const staysOpen = (op: Op): boolean => op.type === "queue_send" && op.payload.mode !== "idle";

/**
 * Applies one receipt. The op id is the correlation: a receipt for an op that is
 * no longer outstanding changes nothing, whatever order the replies arrive in.
 * An uncertain outcome hands no draft back: the server keeps the row visible.
 *
 * @param state - the session's operations
 * @param p - the receipt payload
 * @returns what the client should do next
 */
export const applyReceipt = (state: OpState, p: QueueReceiptPayload): ReceiptAction => {
  const op = p.clientOpId ? state.pending.get(p.clientOpId) : undefined;
  if (!op) return { kind: "ignored" };
  if (p.outcome === "missing") {
    // A status read can overtake the mutation; the same op id makes the replay safe.
    return op.parked || op.accepted ? { kind: "ignored" } : { kind: "replay", op };
  }
  if (p.outcome === "accepted" && staysOpen(op)) {
    if (op.accepted) return { kind: "ignored" };
    op.accepted = true;
    state.refusal = undefined;
    return { kind: "changed" };
  }
  state.pending.delete(op.opID);
  if (p.outcome === "accepted" || p.outcome === "dispatched") {
    state.refusal = undefined;
  } else if (p.outcome !== "uncertain") {
    const refusal = { outcome: p.outcome, error: p.error ?? p.outcome, itemId: p.itemId };
    state.refusal = refusal;
    retain(state, op, undefined, refusal);
  }
  return { kind: "settled", opID: op.opID };
};
