/**
 * Snapshot paging for the v1 queue client: every head and continuation
 * request id is correlated to a generation plus the expected continuation
 * token, so superseded replies, older revisions and invalid pages can never
 * commit. A fresh head bumps the generation, which both drops stale replies
 * and lets a lost page buffer recover from the head.
 */

import type { QueueItem, QueueStatePayload } from "./wire.ts";

/** In-flight snapshot page buffer; validated against the pinned revision. */
export interface PageBuffer {
  /** The head generation this buffer belongs to. */
  generation: number;
  revision: number;
  epoch: number;
  items: QueueItem[];
  /** Appended item ids, so a repeated page never appends twice. */
  seen: Set<string>;
  /** Canceled queue rows specifically retired by a session stop. */
  sessionStoppedCount: number;
  pageToken?: string;
  donePageToken?: string;
}

/** Correlation carried on every head or continuation snapshot frame. */
export interface PageCorr {
  generation: number;
  /** The pinned token; the empty string is the head sentinel. */
  expectedToken?: string;
}

/** What the client should do after one correlated snapshot reply. */
export type PageAction =
  | { kind: "ignored" }
  | { kind: "restart" }
  | { kind: "continue" }
  | {
      kind: "settled";
      items: QueueItem[];
      revision: number;
      epoch: number;
      sessionStoppedCount: number;
      activeTarget?: string;
    };

/** The slice of session state the pager reads and mutates. */
export interface PagedTarget {
  page?: PageBuffer;
  revision: number;
}

export class SnapshotPager {
  private generation = 0;

  /** The current head generation. */
  public get current(): number {
    return this.generation;
  }

  /**
   * A fresh head: bumps the generation so every earlier reply is superseded.
   *
   * @returns the correlation to ride on the head frame (empty-token sentinel)
   */
  public head(): PageCorr {
    this.generation += 1;
    return { generation: this.generation, expectedToken: "" };
  }

  /**
   * A head correlation at the current generation, without bumping it; used
   * when another request (e.g. the barrier) already opened this generation.
   *
   * @returns the correlation
   */
  public at(): PageCorr {
    return { generation: this.generation, expectedToken: "" };
  }

  /**
   * A continuation pinned to the open buffer's generation and token.
   *
   * @param page - the open page buffer
   * @returns the correlation to ride on the continuation frame
   */
  public continuation(page: PageBuffer): PageCorr {
    return { generation: page.generation, expectedToken: page.pageToken };
  }

  /**
   * Opens a fresh buffer at a head generation.
   *
   * @param corr - the head correlation
   * @param p - the head reply
   * @returns the opened buffer
   */
  public openBuffer(corr: PageCorr, p: QueueStatePayload): PageBuffer {
    return {
      generation: corr.generation,
      revision: p.queueRevision,
      epoch: p.snapshotEpoch,
      items: [],
      seen: new Set<string>(),
      sessionStoppedCount: 0,
    };
  }

  /**
   * Applies one correlated snapshot reply and returns the follow-up.
   *
   * Head replies (no expected token) must match the current generation and
   * never move the session backwards; continuations validate against the
   * pinned revision and epoch. Canceled rows are filtered and item ids are
   * deduped, so a repeated page never appends twice.
   *
   * @param target - the session slice (page buffer and committed revision)
   * @param p - the snapshot reply
   * @param corr - the reply's correlation
   * @returns the follow-up action
   */
  public apply(target: PagedTarget, p: QueueStatePayload, corr: PageCorr): PageAction {
    if (corr.expectedToken === "") return this.applyHead(target, p, corr);
    const page = target.page;
    // Superseded, bufferless, or wrong-token continuation: dropped.
    if (!page || corr.generation !== page.generation) return { kind: "ignored" };
    if (corr.expectedToken !== page.pageToken) return { kind: "ignored" };
    // An older revision is dropped; only a moved-forward snapshot restarts.
    if (p.queueRevision < page.revision) return { kind: "ignored" };
    if (p.queueRevision !== page.revision || p.snapshotEpoch !== page.epoch) {
      target.page = undefined;
      return { kind: "restart" };
    }
    this.append(page, p.items);
    if (p.hasMore) {
      // A server that promises more without a token cannot be continued.
      if (!p.pageToken) {
        target.page = undefined;
        return { kind: "restart" };
      }
      page.pageToken = p.pageToken;
      page.donePageToken = p.donePageToken;
      return { kind: "continue" };
    }
    return {
      kind: "settled",
      items: page.items,
      revision: page.revision,
      epoch: page.epoch,
      sessionStoppedCount: page.sessionStoppedCount,
      activeTarget: p.activeTarget,
    };
  }

  /**
   * Applies a head reply: superseded generations and revisions older than the
   * committed one are dropped; otherwise a fresh buffer opens in place of any
   * dropped one (recovery from a lost page).
   *
   * @param target - the session slice
   * @param p - the head reply
   * @param corr - the head correlation
   * @returns the follow-up action
   */
  private applyHead(target: PagedTarget, p: QueueStatePayload, corr: PageCorr): PageAction {
    if (corr.generation !== this.generation) return { kind: "ignored" };
    if (p.queueRevision < target.revision) return { kind: "ignored" };
    target.page = this.openBuffer(corr, p);
    // The head itself validates trivially: it opened the buffer.
    return this.apply(target, p, { generation: corr.generation, expectedToken: undefined });
  }

  /**
   * Appends one page's rows, counting session-stop cancellations while filtering
   * all canceled rows and deduping item ids.
   *
   * @param page - the open buffer
   * @param items - the page rows
   */
  private append(page: PageBuffer, items: readonly QueueItem[]): void {
    for (const item of items ?? []) {
      if (page.seen.has(item.id)) continue;
      page.seen.add(item.id);
      if (item.state === "canceled") {
        if (item.lastError === "session_stopped") page.sessionStoppedCount += 1;
        continue;
      }
      page.items.push(item);
    }
  }
}
