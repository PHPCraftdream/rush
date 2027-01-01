/**
 * Wire and view types for the v1 queue client, mirroring the server shapes in
 * internal/serve/server/ws/wsapi/queue.go. Input attachments keep the legacy
 * transcript shape; the base64 conversion happens only at the send edge.
 */

import type { WireAttachment } from "../../transcript/QueueCarburetor.ts";

export type { WireAttachment };

/** One attachment descriptor as it rides the v1 frames (base64, never file paths). */
export interface AttachmentDescriptor {
  fileName: string;
  mimeType: string;
  base64?: string;
  sha256?: string;
}

/** One queue item as served in `queue_state`. */
export interface QueueItem {
  id: string;
  clientOpId: string;
  seq: number;
  revision: number;
  state: string;
  content: string;
  attachments?: AttachmentDescriptor[];
  executionId?: string;
  lastError?: string;
}

/** The `queue_state` reply: the only queue-list carrier. */
export interface QueueStatePayload {
  sessionID: string;
  queueProtocol: number;
  capabilities: { capNormal: boolean; capActive: boolean };
  snapshotEpoch: number;
  queueRevision: number;
  items: QueueItem[];
  summary: Record<string, number>;
  hasMore: boolean;
  pageToken?: string;
  doneItems: QueueItem[];
  doneHasMore: boolean;
  donePageToken?: string;
  /** Present only inside an authorized session-scoped reply. */
  activeTarget?: string;
}

/** The `queue_receipt` reply settling one mutation by client op id. */
export interface QueueReceiptPayload {
  sessionID: string;
  clientOpId?: string;
  itemId?: string;
  outcome: string;
  error?: string;
  queueRevision: number;
  queueProtocol: number;
}

/** The `queue_hint` event: monotonic revision nudge. */
export interface QueueHintPayload {
  sessionID: string;
  queueRevision: number;
}

/** The `queue_execution` event: one aggregate execution changed state. */
export interface QueueExecutionPayload {
  sessionID: string;
  executionId: string;
  state: string;
  items: string[];
  queueRevision: number;
}

/** A typed, persistent refusal surfaced until the next accepted mutation. */
export interface QueueRefusal {
  outcome: string;
  error: string;
  itemId?: string;
}

/** A draft the client retained locally after an offline send or a refusal. */
export interface RejectedDraft {
  /** The op id the draft would have ridden on. */
  id: string;
  content: string;
  attachments: WireAttachment[];
  /** Why the server refused it, when it did. */
  refusal?: QueueRefusal;
  /** True when the op's outcome was unknown: retrying may duplicate it. */
  uncertain?: boolean;
}

/** A refusal that the same draft meets again every time; anything else may pass on a retry. */
export const isPermanentRefusal = (refusal?: { readonly error: string }): boolean =>
  !!refusal?.error.includes("attachment_cap");

/** What the composer renders for one session. */
export interface QueueView {
  owned: boolean;
  blocked: boolean;
  items: QueueItem[];
  /** Count of filtered rows canceled specifically by a session stop. */
  sessionStoppedCount: number;
  error?: string;
  refusal?: QueueRefusal;
  activeTarget?: string;
  /** Mutations sent or parked but not yet settled by a receipt. */
  pending: number;
  rejected: RejectedDraft[];
}

/** Active-control fold modes; both require a negotiated `capActive` token. */
export type QueueSendMode = "inject" | "interrupt";
