import type { WSMessage } from "../../domain/types";
import { deliveryCarburetor } from "../../state/link/delivery";

/** Frames that carry something the operator wrote. */
const USER_FRAMES = new Set(["send_message", "interrupt_and_send", "inject_message"]);

/** How long the server has to answer the ping sent after a frame. */
const CONFIRM_MS = 15000;

/** Assumed worst upload rate: a large attachment needs longer to arrive. */
const BYTES_PER_MS = 50;

/**
 * Session a pending frame acted on.
 *
 * @param entry - the pending record
 */
const sessionOfPending = (entry: IPending): string => String(entry.payload.sessionID ?? "");

/** A written frame awaiting confirmation. */
interface IPending {
  payload: Record<string, unknown>;
  timer: ReturnType<typeof setTimeout> | undefined;
}

/**
 * Confirms that sent messages reached the server.
 *
 * A socket can be dead while it still reads as open, so a successful write
 * proves nothing. Each message is followed by a ping with the same id; the
 * server reads frames in order, so the answer proves the message arrived.
 */
export class DeliveryWatch {
  private pending = new Map<string, IPending>();
  private counter = 0;

  /**
   * The id to tag a frame with, or undefined when the frame is not watched.
   *
   * A caller that passes its own id already handles the reply.
   *
   * @param type - frame type
   * @param id - the caller's correlation id
   */
  public idFor(type: string, id?: string): string | undefined {
    if (id !== undefined || !USER_FRAMES.has(type)) return undefined;
    this.counter += 1;
    return `deliver-${Date.now()}-${this.counter}`;
  }

  /**
   * Starts waiting for the confirmation of a written frame.
   *
   * @param id - the frame id
   * @param payload - the frame payload
   * @param size - serialized frame length
   * @param onDead - called when no answer came in time
   */
  public track(id: string, payload: Record<string, unknown>, size: number, onDead: () => void): void {
    const timer = setTimeout(onDead, CONFIRM_MS + size / BYTES_PER_MS);
    this.pending.set(id, { payload, timer });
  }

  /**
   * Reads an incoming frame: a response confirms, an error refuses.
   *
   * @param msg - the frame
   */
  public observe(msg: WSMessage): void {
    const entry = msg.id ? this.pending.get(msg.id) : undefined;
    if (!msg.id || !entry) return;
    if (msg.type === "error") {
      if (msg.payload && typeof msg.payload === "object") {
        const payload = msg.payload as Record<string, unknown>;
        msg.payload = payload.sessionID === undefined ? { ...payload, sessionID: entry.payload.sessionID } : payload;
      } else {
        msg.payload = { sessionID: entry.payload.sessionID };
      }
      this.fail(msg.id, entry);
    } else if (msg.type === "response") {
      const status = (msg.payload as { status?: string } | undefined)?.status;
      if (status === "completed" || status === "queued" || status === "injected") {
        this.settle(msg.id, entry);
      } else {
        clearTimeout(entry.timer);
      }
    }
  }

  /** The link dropped: nothing still pending can be confirmed any more. */
  public failAll(): void {
    this.pending.forEach((entry, id) => this.fail(id, entry));
  }

  /**
   * Sessions of the frames still awaiting settlement (plan §5.4 tracked
   * legacy: in-flight work). A frame without a session payload counts as "".
   */
  public pendingSessionIDs(): string[] {
    return [...this.pending.values()].map(sessionOfPending);
  }

  /**
   * Stops waiting for a frame.
   *
   * @param id - the frame id
   * @param entry - its record
   */
  private settle(id: string, entry: IPending): void {
    clearTimeout(entry.timer);
    this.pending.delete(id);
  }

  /**
   * Hands a frame over to the operator. Never resent on its own: it may have arrived.
   *
   * @param id - the frame id
   * @param entry - its record
   */
  private fail(id: string, entry: IPending): void {
    this.settle(id, entry);
    deliveryCarburetor.add({ id, sessionID: String(entry.payload.sessionID ?? ""), payload: entry.payload });
  }
}
