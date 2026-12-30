import type { Op } from "./settle.ts";

/**
 * Per-session recovery bookkeeping for probes and outstanding operations.
 * Sent ops stay behind a status barrier until their result is known; parked
 * ops drain in insertion order after negotiation. The helpers here keep stale
 * missing receipts from undoing a newer replay and expose a delayed warning
 * for operations whose outcome remains unresolved.
 */
export class Recovery {
  /** Start time of the current connection's last successfully sent probe. */
  public probeAt = 0;
  private waiting = new Map<string, number>();

  /**
   * Starts recovery tracking for sent, unresolved operations while preserving
   * their original wait time across connection resets.
   *
   * @param pending - this session's outstanding operations
   */
  public reset(pending: Map<string, Op>): void {
    const now = Date.now();
    const previous = this.waiting;
    this.waiting = new Map();
    for (const [id, op] of pending) {
      if (!op.parked && !op.accepted) this.waiting.set(id, previous.get(id) ?? now);
    }
  }

  /**
   * Stops tracking one op after a receipt/error resolves its recovery barrier.
   *
   * @param id - the op id to release
   */
  public release(id: string): void {
    this.waiting.delete(id);
  }

  /**
   * Reports whether a different unresolved or parked op blocks this send.
   *
   * @param pending - this session's outstanding operations
   * @param until - the op being considered, which does not block itself
   * @returns true when an earlier operation must be resolved first
   */
  public blocked(pending: Map<string, Op>, until?: string): boolean {
    for (const [id, op] of pending) {
      if (id === until) return false;
      if (op.parked || this.waiting.has(id)) return true;
    }
    return false;
  }

  /**
   * Returns the warning once any sent op has remained unresolved for 30s.
   *
   * @returns the recovery warning, if due
   */
  public error(): string | undefined {
    const now = Date.now();
    for (const since of this.waiting.values()) {
      if (now - since >= 30_000) return "Queue recovery is taking longer than expected.";
    }
    return undefined;
  }

  /**
   * Detects a missing receipt from a frame older than the op's latest replay.
   * Such a response cannot mark the newly sent copy missing.
   *
   * @param op - the outstanding operation, if still present
   * @param receiptFrameID - the correlated receipt frame id
   * @returns true when the missing receipt is stale
   */
  public isStaleMissing(op: Op | undefined, receiptFrameID?: string): boolean {
    if (op?.lastMutationFrame === undefined) return false;
    const frame = receiptFrameID?.match(/^qf-(\d+)$/);
    return Boolean(frame && Number(frame[1]) <= op.lastMutationFrame);
  }

  /**
   * Replays parked operations in insertion order; stops at the first failed
   * send so neither that op nor any later one can leapfrog it.
   *
   * @param pending - this session's ordered pending operations
   * @param send - sends one op and returns its frame number, or undefined on failure
   */
  public replayParked(pending: Map<string, Op>, send: (op: Op) => number | undefined): void {
    for (const op of pending.values()) {
      if (!op.parked) continue;
      const frame = send(op);
      if (frame === undefined) {
        op.parked = true;
        break;
      }
      op.parked = false;
      op.lastMutationFrame = frame;
    }
  }

  /**
   * Whether another probe should be attempted after the most recent one.
   *
   * @param id - the current probe frame id, if one is outstanding
   * @returns true while the probe is younger than the 15s timeout
   */
  public probing(id?: string): boolean {
    return Boolean(id) && Date.now() - this.probeAt < 15_000;
  }
}
