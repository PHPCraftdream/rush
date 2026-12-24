import type { Session } from "../../domain/types";
import { ws } from "./client";

/** How long a request waits for its session_created. */
const PENDING_TTL_MS = 30000;
/** The title the server gives a session created without one. */
const DEFAULT_TITLE = "New Session";

/** A sent create_session/fork_session still waiting for its session. */
interface IPendingSession {
  id: string;
  title: string;
  expiresAt: number;
}

/**
 * The sessions this tab asked for: only they may take over the view.
 *
 * session_created is a broadcast (other tabs, replay after a reconnect) with no
 * correlation id, so it is matched to a pending request by title, once per session.
 */
export class OwnSessionRequests {
  private pending: IPendingSession[] = [];
  private readonly claimed = new Set<string>();

  /** Asks the server for a new session. */
  public create(): void {
    this.request("create_session", undefined, DEFAULT_TITLE);
  }

  /**
   * Asks the server to fork a session.
   *
   * @param sessionID - source session
   * @param title - non-blank title of the fork
   */
  public fork(sessionID: string, title: string): void {
    this.request("fork_session", { sessionID, title }, title);
  }

  /**
   * True once for a session this tab is waiting for.
   *
   * @param session - a session_created payload
   */
  public claim(session: Session): boolean {
    if (this.claimed.has(session.ID)) return false;
    const now = Date.now();
    this.pending = this.pending.filter((p) => p.expiresAt > now);
    const index = this.pending.findIndex((p) => p.title === session.Title);
    if (index < 0) return false;
    this.pending.splice(index, 1);
    this.claimed.add(session.ID);
    return true;
  }

  /**
   * Forgets a request the server refused.
   *
   * @param requestID - correlation id of the error reply
   */
  public refuse(requestID: string | undefined): void {
    this.pending = this.pending.filter((p) => p.id !== requestID);
  }

  /** Forgets every pending request: after a disconnect only replays can match. */
  public clear(): void {
    this.pending = [];
  }

  /**
   * Sends a request and remembers it if it left the socket.
   *
   * @param type - frame type
   * @param payload - frame payload
   * @param title - expected title of the session
   */
  private request(type: string, payload: unknown, title: string): void {
    const id = crypto.randomUUID();
    if (ws.send(type, payload, id)) {
      this.pending.push({ id, title, expiresAt: Date.now() + PENDING_TTL_MS });
    }
  }
}
